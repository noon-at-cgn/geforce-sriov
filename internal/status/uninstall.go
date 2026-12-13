// SPDX-License-Identifier: MIT

package status

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/noon-at-cgn/geforce-sriov/internal/activate"
	"github.com/noon-at-cgn/geforce-sriov/internal/booter"
	"github.com/noon-at-cgn/geforce-sriov/internal/config"
	"github.com/noon-at-cgn/geforce-sriov/internal/devices"
	"github.com/noon-at-cgn/geforce-sriov/internal/driver"
	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
	"github.com/noon-at-cgn/geforce-sriov/internal/unraid"
	"github.com/noon-at-cgn/geforce-sriov/internal/vm"
)

// UninstallOptions configures RunUninstall.
type UninstallOptions struct {
	Unload             bool
	StopDisplayManager bool
	DryRun             bool
	ConfigPath         string
}

var systemdUnitsToRemove = []string{
	"geforce-sriov-retype.path",
	"geforce-sriov-retype.service",
	"geforce-sriov-activate-finish.service",
	"geforce-sriov-activate.service",
	"geforce-sriov-livepatch.service",
}

var systemdDropInsToRemove = []string{
	"/etc/systemd/system/nvidia-vgpud.service.d/geforce-sriov.conf",
	"/etc/systemd/system/nvidia-vgpu-mgr.service.d/geforce-sriov.conf",
	"/etc/systemd/system/nvidia-xid-logd.service.d/geforce-sriov.conf",
	"/etc/systemd/system/display-manager.service.d/geforce-sriov.conf",
	"/etc/systemd/system/sddm.service.d/geforce-sriov.conf",
	"/etc/systemd/system/gdm.service.d/geforce-sriov.conf",
	"/etc/systemd/system/gdm3.service.d/geforce-sriov.conf",
	"/etc/systemd/system/lightdm.service.d/geforce-sriov.conf",
	"/etc/systemd/system/greetd.service.d/geforce-sriov.conf",
	"/etc/systemd/system/ly.service.d/geforce-sriov.conf",
	"/etc/systemd/system/cosmic-greeter.service.d/geforce-sriov.conf",
	"/etc/systemd/system/lemurs.service.d/geforce-sriov.conf",
	"/etc/systemd/system/pve-guests.service.d/geforce-sriov.conf",
	"/etc/systemd/system/libvirt-guests.service.d/geforce-sriov.conf",
}

var kernelHooksToRemove = []string{
	"/usr/local/bin/" + driver.KernelHookBinName,
	driver.PostinstHookPath,
	driver.HeaderPostinstPath,
	driver.AptConfHookPath,
	driver.KernelInstallHook,
	driver.LegacyKernelInstallHook,
	driver.PacmanHookPath,
	driver.LegacyPacmanHookPath,
	driver.ZypperCommitHookPath,
}

var cliAliasNames = []string{"gs", "gsriov"}

// RunUninstallArgs parses CLI flags for `geforce-sriov uninstall` and runs RunUninstall.
func RunUninstallArgs(ctx context.Context, h sys.Host, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("uninstall", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var opts UninstallOptions
	fs.BoolVar(&opts.Unload, "unload", false, "unload geforce_sriov and geforce_sriov_plm helpers cleanly when sriov_numvfs=0 (never tears down active VFs live; reboot if VFs exist)")
	fs.BoolVar(&opts.StopDisplayManager, "stop-display-manager", false, "legacy no-op with --unload (geforce_sriov helpers unload without stopping display-manager.service; reboot to unload nvidia)")
	fs.BoolVar(&opts.DryRun, "dry-run", false, "print what uninstall would remove without changing the host")
	fs.StringVar(&opts.ConfigPath, "config", "", "override config file path")

	if err := fs.Parse(reorderFlags(args, map[string]bool{
		"--config": true,
	})); err != nil {
		if err == flag.ErrHelp {
			return ExitOK
		}
		return ExitUsage
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "geforce-sriov uninstall: unexpected argument %q\n", fs.Arg(0))
		fmt.Fprintln(stderr, "Usage: sudo geforce-sriov uninstall [--unload [--stop-display-manager]] [--dry-run]")
		return ExitUsage
	}
	return RunUninstall(ctx, h, opts, stdout, stderr)
}

// RunUninstall removes geforce-sriov cleanly: optional live unload, ISO eject,
// stock nvidia.ko & plugin restore, modprobe/systemd/DKMS/hook removal, host
// CUDA/desktop rollback, and manifest-owned file cleanup.
func RunUninstall(ctx context.Context, h sys.Host, opts UninstallOptions, stdout, stderr io.Writer) int {
	// UX15 fix: reject --stop-display-manager without --unload.
	if opts.StopDisplayManager && !opts.Unload {
		fmt.Fprintln(stderr, "geforce-sriov uninstall: --stop-display-manager only applies with --unload")
		return ExitUsage
	}

	if !opts.DryRun && h.Geteuid() != 0 {
		fmt.Fprintln(stderr, "geforce-sriov uninstall: root privileges required (run with sudo)")
		return ExitRefused
	}

	if !opts.DryRun {
		release, err := sys.RunLock(h)
		if err != nil {
			if errors.Is(err, sys.ErrBusy) {
				fmt.Fprintln(stderr, "geforce-sriov uninstall: another geforce-sriov process is running")
				return ExitBusy
			}
			fmt.Fprintf(stderr, "geforce-sriov uninstall: failed to acquire lock: %v\n", err)
			return ExitFail
		}
		defer release()
	}

	cfg, _, _, _ := loadConfig(h, opts.ConfigPath)
	kver, _ := h.KernelRelease()
	rec, hasRec := loadBuildRecord(h, kver)

	// 1. Optional live unload (--unload): refuse if ANY running VM holds a VF.
	deferredUnload := false
	probeFailedUnload := false
	if opts.Unload {
		var rc int
		rc, deferredUnload, probeFailedUnload = unloadLiveSRIOV(ctx, h, cfg, opts, stdout, stderr)
		if rc != ExitOK {
			return rc
		}
	}

	// 2. Eject guest-tools ISOs from all VMs, then remove unreferenced ISO files and record.
	var vmBackend vm.Backend
	if b, err := vm.DetectBackend(h, ""); err == nil {
		vmBackend = b
		if b.Kind() != vm.HypervisorGenericKVM {
			if opts.DryRun {
				fmt.Fprintf(stdout, "[dry-run] would eject guest-tools ISO from %s VMs\n", b.Kind())
			} else {
				ejected, warns := vm.EjectAllGuestToolsISOs(ctx, b)
				if ejected > 0 {
					fmt.Fprintf(stdout, "Ejected guest-tools ISO from %d VM(s).\n", ejected)
				}
				for _, w := range warns {
					fmt.Fprintf(stderr, "geforce-sriov uninstall: warning: %s\n", w)
				}
			}
		}
	}
	removeGuestToolsISOAndRecord(ctx, h, vmBackend, opts.DryRun, stdout, stderr)

	// 3. Restore stock nvidia.ko for every recorded kernel. Never abort mid-uninstall
	//    on a per-kernel restore error: record it, finish removing modprobe/systemd/DKMS/hooks,
	//    and return ExitFail at the end so the host is never left half-uninstalled.
	driverVer := detectDriverVersion(h, rec, hasRec)
	restoredKernels, stockErr := restoreStockModules(ctx, h, driverVer, opts.DryRun, stdout, stderr)
	if stockErr != nil {
		fmt.Fprintf(stderr, "geforce-sriov uninstall: error restoring stock modules: %v\n", stockErr)
	}

	// 3b. Remove geforce-sriov-installed host-only kernel modules (nvidia-uvm,
	//     nvidia-modeset, nvidia-drm, nvidia-peermem). Pre-existing/stock and
	//     externally modified modules are never deleted.
	var removedHostModKernels []string
	if hmRes, hmErr := driver.RemoveInstalledHostModules(ctx, h, opts.DryRun); hmErr != nil {
		fmt.Fprintf(stderr, "geforce-sriov uninstall: warning: remove host-only kernel modules: %v\n", hmErr)
	} else if hmRes != nil {
		removedHostModKernels = hmRes.Kernels
		for _, w := range hmRes.Warnings {
			fmt.Fprintf(stderr, "geforce-sriov uninstall: warning: %s\n", w)
		}
		if opts.DryRun {
			for _, p := range hmRes.Removed {
				fmt.Fprintf(stdout, "[dry-run] would remove host-only kernel module %s\n", p)
			}
		} else if len(hmRes.Removed) > 0 {
			fmt.Fprintf(stdout, "Removed %d geforce-sriov host-only kernel module(s).\n", len(hmRes.Removed))
		}
	}

	// 4. Restore stock libnvidia-vgpu.so symlink and remove .geforce-sriov copy.
	if opts.DryRun {
		fmt.Fprintln(stdout, "[dry-run] would restore stock libnvidia-vgpu.so and remove .geforce-sriov copies")
	} else {
		restorePluginSafe(h, driverVer)
	}

	// 5. Remove geforce-sriov modprobe files (including /etc/modprobe.d/geforce-sriov.conf)
	//    and restore any early-KMS initramfs omit/backup files (CF-23, CF-28).
	for _, p := range []string{
		driver.ModprobeNvidiaPath,
		driver.ModprobeRegistryPath,
		driver.ModprobeAutoloadPath,
		driver.ModprobeDisplayPath,
	} {
		removeIfPresent(h, rootRel(h, p), opts.DryRun, stdout)
	}
	removeInitramfsOmitForUninstall(h, opts.DryRun, stdout, stderr)

	// 6. Stop, disable, and remove systemd units & drop-ins (systemd hosts only),
	//    and clean up Unraid flash / RC / emhttp integration on Unraid hosts.
	if sys.HasSystemd(h) {
		for _, unit := range systemdUnitsToRemove {
			unitFile := rootRel(h, filepath.Join("/etc/systemd/system", unit))
			if opts.DryRun {
				if pathExists(h, unitFile) {
					fmt.Fprintf(stdout, "[dry-run] would stop, disable, and remove %s\n", unit)
				}
				continue
			}
			_, _ = h.Run(ctx, "systemctl", "stop", unit)
			_, _ = h.Run(ctx, "systemctl", "disable", unit)
			_ = h.Remove(unitFile)
		}
		if !opts.DryRun {
			for _, staleWant := range []string{
				"/etc/systemd/system/multi-user.target.wants/geforce-sriov-activate.service",
				"/etc/systemd/system/sysinit.target.wants/geforce-sriov-activate.service",
				"/etc/systemd/system/sysinit.target.wants/geforce-sriov-livepatch.service",
			} {
				_ = h.Remove(rootRel(h, staleWant))
			}
		}
		for _, dropIn := range systemdDropInsToRemove {
			fullDropIn := rootRel(h, dropIn)
			removeIfPresent(h, fullDropIn, opts.DryRun, stdout)
			if !opts.DryRun {
				// Best-effort removal of now-empty *.service.d drop-in directory.
				_ = h.Remove(filepath.Dir(fullDropIn))
			}
		}
	}
	if sys.IsUnraid(h) {
		_ = unraid.Uninstall(ctx, h, unraid.UninstallOptions{
			DryRun: opts.DryRun,
			Out:    stdout,
			ErrOut: stderr,
		})
	} else if !sys.HasSystemd(h) {
		removeIfPresent(h, rootRel(h, unraid.RCScriptPath), opts.DryRun, stdout)
	}

	// 7. Remove all installed DKMS PCI helper and SEC2 PLM helper module versions and /usr/src trees.
	dkmsVersFor := func(modName string) []string {
		vers := driver.InstalledDKMSVersions(h, modName)
		hasCur := false
		for _, v := range vers {
			if v == devices.Version {
				hasCur = true
				break
			}
		}
		if !hasCur {
			vers = append(vers, devices.Version)
		}
		return vers
	}
	pciDKMSVers := dkmsVersFor(driver.DKMSModuleName)
	plmDKMSVers := dkmsVersFor(driver.DKMSPLMModuleName)
	_, dkmsErr := h.LookPath("dkms")
	hasDKMS := dkmsErr == nil && !sys.IsUnraid(h)
	if opts.DryRun {
		if hasDKMS {
			for _, v := range pciDKMSVers {
				fmt.Fprintf(stdout, "[dry-run] would run dkms remove %s/%s --all\n", driver.DKMSModuleName, v)
			}
			for _, v := range plmDKMSVers {
				fmt.Fprintf(stdout, "[dry-run] would run dkms remove %s/%s --all\n", driver.DKMSPLMModuleName, v)
			}
		}
		for _, v := range pciDKMSVers {
			srcTree := filepath.Join("/usr/src", driver.DKMSModuleName+"-"+v)
			if pathExists(h, rootRel(h, srcTree)) {
				fmt.Fprintf(stdout, "[dry-run] would remove %s\n", srcTree)
			}
		}
		for _, v := range plmDKMSVers {
			srcTree := filepath.Join("/usr/src", driver.DKMSPLMModuleName+"-"+v)
			if pathExists(h, rootRel(h, srcTree)) {
				fmt.Fprintf(stdout, "[dry-run] would remove %s\n", srcTree)
			}
		}
	} else {
		if hasDKMS {
			for _, v := range pciDKMSVers {
				_, _ = h.Run(ctx, "dkms", "remove", driver.DKMSModuleName+"/"+v, "--all")
			}
		}
		for _, v := range pciDKMSVers {
			_ = h.RemoveAll(rootRel(h, filepath.Join("/usr/src", driver.DKMSModuleName+"-"+v)))
		}
		if hasDKMS {
			_ = driver.RemoveDKMSPLMHelper(ctx, h)
		} else {
			for _, v := range plmDKMSVers {
				_ = h.RemoveAll(rootRel(h, filepath.Join("/usr/src", driver.DKMSPLMModuleName+"-"+v)))
			}
		}
	}

	// 7a. Remove direct-kbuild (and any leftover) helper modules under /lib/modules/*/extra/
	//     so non-DKMS hosts uninstall cleanly with zero orphaned helper modules.
	removedDirectHelperKernels := removeDirectHelperModules(h, hasDKMS, opts.DryRun, stdout, stderr)

	// 7b. Remove derived ARI booter firmware directory if present.
	booterDir := rootRel(h, booter.FirmwareDir)
	if pathExists(h, booterDir) {
		if opts.DryRun {
			fmt.Fprintf(stdout, "[dry-run] would remove %s\n", booter.FirmwareDir)
		} else {
			if err := h.RemoveAll(booterDir); err != nil {
				fmt.Fprintf(stderr, "geforce-sriov uninstall: warning: remove %s: %v\n", booter.FirmwareDir, err)
			}
		}
	}

	// 8. Remove kernel hooks (including custom PREFIX / GEFORCE_SRIOV_BINDIR),
	//    managed libvirt QEMU hooks, and managed AppArmor libvirtd local rules.
	for _, hp := range collectKernelHooksToRemove(h) {
		removeIfPresent(h, rootRel(h, hp), opts.DryRun, stdout)
	}
	removeManagedLibvirtHooks(ctx, h, opts.DryRun, stdout, stderr)
	removeManagedAppArmorLibvirtLocal(ctx, h, opts.DryRun, stdout, stderr)

	// 8b. Revert any active host libcuda cross-generation P2P patch BEFORE restoring host libs
	// so RestoreHostLibs sees the original stock SHA-256 cleanly.
	if driver.HasActiveLibCUDACrossP2PBackup(h, "") {
		if opts.DryRun {
			fmt.Fprintln(stdout, "[dry-run] would revert host libcuda.so.* cross-generation P2P patch from backup")
		} else {
			revRes, revErr := driver.RevertLibCUDACrossP2P(h, "")
			if revErr != nil {
				fmt.Fprintf(stderr, "geforce-sriov uninstall: warning: revert host libcuda P2P patch: %v\n", revErr)
			} else if revRes.Changed {
				fmt.Fprintf(stdout, "Reverted host %s to stock SHA-256 %s.\n", revRes.TargetPath, revRes.OriginalSHA256)
			}
		}
	}

	// 9. Restore host CUDA/desktop diversions and backups.
	if opts.DryRun {
		fmt.Fprintln(stdout, "[dry-run] would restore host CUDA/desktop library diversions and backups")
	} else {
		var nvRes driver.NVLibsResult
		if err := driver.RestoreHostLibs(ctx, h, &nvRes); err != nil {
			fmt.Fprintf(stderr, "geforce-sriov uninstall: warning: restore host libs: %v\n", err)
		}
		for _, w := range nvRes.Warnings {
			fmt.Fprintf(stderr, "geforce-sriov uninstall: warning: %s\n", w)
		}
		if len(nvRes.Restored) > 0 {
			fmt.Fprintf(stdout, "Restored %d host library entry/entries.\n", len(nvRes.Restored))
		}
	}

	// 10. Delete unchanged manifest-owned files (/var/lib/geforce-sriov/installed-files).
	removeManifestOwnedFiles(h, opts.DryRun, stdout, stderr)

	// 10b. Remove CLI alias symlinks (gs, gsriov) only when they point to geforce-sriov.
	removeCLIAliasSymlinks(h, opts.DryRun, stdout, stderr)

	// 11. Remove runtime and transient state files (preserving vm-backups, nvidia, inputs).
	transientState := []string{
		config.DriverBuildPath,
		config.DriverBuildsDir,
		config.TypeTableXMLPath,
		config.TypeTableRecordPath,
		config.VGPUDEnvPath,
		config.VGPUDLaunchEnvPath,
		config.VGPUDOKPath,
		config.VGPUMgrPIDPath,
		config.InstalledFilesPath,
		config.ActivatingPath,
		config.PrepareAttemptPath,
		config.TypeTableBootPath,
		config.FormatVersionPath,
		config.SelectionPath,
		filepath.Join(config.StateDir, "build"),
		activate.TensorFP32StatePath,
		config.KernelHookLogsDir,
		filepath.Join(config.StateDir, "kernel-hook-failed"),
	}
	for _, p := range transientState {
		if opts.DryRun {
			continue
		}
		_ = h.RemoveAll(rootRel(h, p))
	}

	// 12. Refresh module deps, initramfs, dynamic linker cache, and systemd daemon.
	depmodKernels := mergeUniqueSortedStrings(restoredKernels, removedHostModKernels, removedDirectHelperKernels)
	initramfsKernels := mergeUniqueSortedStrings(depmodKernels, nonEmptySlice(kver))
	if !opts.DryRun {
		if len(depmodKernels) == 0 {
			_, _ = h.Run(ctx, "depmod", "-a")
		} else {
			for _, rk := range depmodKernels {
				_, _ = h.Run(ctx, "depmod", "-a", rk)
			}
			_, _ = h.Run(ctx, "depmod", "-a")
		}
	}
	refreshInitramfs(ctx, h, initramfsKernels, opts.DryRun, stdout, stderr)
	if !opts.DryRun {
		_, _ = h.Run(ctx, "ldconfig")
		if sys.HasSystemd(h) {
			_, _ = h.Run(ctx, "systemctl", "daemon-reload")
		}
	}

	sudoPrefix := "sudo "
	if sys.IsUnraid(h) {
		sudoPrefix = ""
	}
	if stockErr != nil {
		fmt.Fprintln(stdout, "Uninstall finished with errors (see stderr above).")
		return ExitFail
	}
	fmt.Fprintln(stdout, "Uninstall complete.")
	if !opts.DryRun && probeFailedUnload {
		fmt.Fprintln(stdout, "Note: a GPU failed probe-time initialization (RmInitAdapter/-EIO) on this boot; live module unload was skipped to prevent a kernel Oops. Perform a cold reboot to finish returning to the stock driver.")
	} else if !opts.DryRun {
		if opts.Unload {
			if deferredUnload {
				fmt.Fprintf(stdout, "Note: live unload was deferred and patched nvidia.ko or geforce_sriov helpers remain loaded in memory; run '%sreboot' to finish returning to the stock driver (and before running nvidia-uninstall).\n", sudoPrefix)
			} else if moduleLoaded(h, "nvidia") {
				fmt.Fprintf(stdout, "Note: geforce_sriov helpers were unloaded, but patched nvidia.ko is still loaded in memory; run '%sreboot' to finish returning to the stock driver (and before running nvidia-uninstall).\n", sudoPrefix)
			}
		} else if moduleLoaded(h, "nvidia") || moduleLoaded(h, "geforce_sriov") || moduleLoaded(h, "geforce_sriov_plm") {
			fmt.Fprintf(stdout, "Note: nvidia is still loaded; run '%sreboot' to finish returning to the stock driver (and before running nvidia-uninstall).\n", sudoPrefix)
		}
	}
	if !opts.DryRun && cfg.WantHostDesktop() {
		printDesktopPostUninstallWarning(sudoPrefix, stdout)
	}
	if isLaptopHost(h, cfg, nil) {
		printLaptopPostUninstallReminder(ctx, h, sudoPrefix, stdout)
	}
	fmt.Fprintf(stdout, "Preserved %s, %s, and %s.\n",
		config.VMBackupsDir, filepath.Join(config.StateDir, "nvidia"), config.InputsDir)
	fmt.Fprintf(stdout, "To remove preserved state and config too, run: %srm -r %s %s\n",
		sudoPrefix, config.StateDir, filepath.Dir(config.DefaultConfigPath))
	return ExitOK
}

// DetectFailedNVIDIAProbe inspects the current boot's kernel ring buffer (dmesg,
// with journalctl -k -b fallback) for probe-time RmInitAdapter or NVIDIA -EIO GPU
// initialization failures while nvidia is loaded. Unloading nvidia after a failed
// probe dereferences unmapped adapter memory inside nv_shutdown_adapter and
// triggers a kernel page-fault Oops.
func DetectFailedNVIDIAProbe(ctx context.Context, h sys.Host) (bool, string) {
	if !moduleLoaded(h, "nvidia") {
		return false, ""
	}
	var logOut string
	if res, err := runWithTimeout(ctx, h, diagCmdTimeout, "dmesg"); err == nil && res.ExitCode == 0 && strings.TrimSpace(res.Stdout) != "" {
		logOut = res.Stdout
	} else if sys.HasSystemd(h) {
		if res, err := runWithTimeout(ctx, h, diagCmdTimeout, "journalctl", "-k", "-b", "--no-pager"); err == nil && res.ExitCode == 0 {
			logOut = res.Stdout
		}
	}
	if strings.TrimSpace(logOut) == "" {
		return false, ""
	}
	for _, raw := range strings.Split(logOut, "\n") {
		line := strings.TrimSpace(raw)
		if line == "" {
			continue
		}
		if strings.Contains(line, "RmInitAdapter failed") ||
			strings.Contains(line, "GPU failed probe-time init") {
			return true, line
		}
		if strings.Contains(line, "open returning -EIO") {
			low := strings.ToLower(line)
			if strings.Contains(low, "nvidia") || strings.Contains(low, "nvrm") {
				return true, line
			}
		}
	}
	return false, ""
}

func unloadLiveSRIOV(ctx context.Context, h sys.Host, cfg config.Config, opts UninstallOptions, stdout, stderr io.Writer) (int, bool, bool) {
	// Collect every PF with active VFs (selected or discovered).
	pfsMap := make(map[devices.BDF]bool)
	for _, b := range cfg.BDFs {
		pfsMap[b] = true
	}
	for _, c := range activate.ScanNVIDIAGPUs(h) {
		if c.NumVFs > 0 {
			pfsMap[c.BDF] = true
		}
	}
	var pfs []devices.BDF
	for b := range pfsMap {
		pfs = append(pfs, b)
	}
	sort.Slice(pfs, func(i, j int) bool { return pfs[i].Compare(pfs[j]) < 0 })

	// Safety check: refuse if ANY running VM holds a VF.
	for _, pf := range pfs {
		for _, vf := range activate.ListVFs(h, pf) {
			if active, reason := activate.IsVFActiveInVM(h, vf); active {
				fmt.Fprintf(stderr, "geforce-sriov uninstall: refused (--unload): %s; stop running VMs first\n", reason)
				return ExitRefused, false, false
			}
		}
	}

	// Safety check: if any bound GPU failed probe-time RmInitAdapter (-EIO) on
	// this boot, refuse live module unload to avoid a kernel Oops in
	// nv_shutdown_adapter, complete safe on-disk restore, and prompt a cold reboot.
	if !opts.DryRun {
		if failed, detail := DetectFailedNVIDIAProbe(ctx, h); failed {
			fmt.Fprintf(stderr, "geforce-sriov uninstall: warning: detected failed NVIDIA GPU probe on this boot (%s); refusing live rmmod/modprobe -r to prevent a kernel Oops (completing safe on-disk restore; cold reboot required)\n", detail)
			return ExitOK, true, true
		}
	}

	// Never lower sriov_numvfs (never run sriov-manage -d) while nvidia.ko is
	// bound: lowering sriov_numvfs without .sriov_configure is a known kernel
	// crash path. Check active VFs before taking any live unload action, and
	// never stop display-manager.service because unloadLiveSRIOV only unloads
	// geforce_sriov and geforce_sriov_plm (never nvidia or nvidia_drm).
	var activeVFPFs []string
	for _, pf := range pfs {
		card := activate.InspectCard(h, pf)
		vfs := activate.ListVFs(h, pf)
		if card.NumVFs > 0 || len(vfs) > 0 {
			count := card.NumVFs
			if len(vfs) > count {
				count = len(vfs)
			}
			activeVFPFs = append(activeVFPFs, fmt.Sprintf("%s (%d VF(s))", pf, count))
		}
	}

	if opts.StopDisplayManager {
		fmt.Fprintln(stdout, "Note: uninstall --unload only unloads geforce_sriov and geforce_sriov_plm (never nvidia or nvidia_drm); leaving display-manager.service running.")
	}

	deferredUnload := false
	if len(activeVFPFs) > 0 {
		deferredUnload = true
		if opts.DryRun {
			fmt.Fprintf(stdout, "[dry-run] active SR-IOV VFs present on %s; would NOT tear down VFs live or unload geforce_sriov (reboot required to complete unloading)\n",
				strings.Join(activeVFPFs, ", "))
		} else {
			fmt.Fprintf(stderr, "geforce-sriov uninstall: warning: active SR-IOV VFs present on %s; VFs cannot be torn down live while nvidia is bound (skipping geforce_sriov unload; reboot is required to complete unloading)\n",
				strings.Join(activeVFPFs, ", "))
		}
	} else {
		if sys.IsUnraid(h) && !opts.DryRun {
			_ = activate.StopVGPUMgrDirect(ctx, h, activate.Options{Out: stdout, ErrOut: stderr})
		} else if sys.HasSystemd(h) {
			for _, unit := range []string{"nvidia-vgpud.service", "nvidia-vgpu-mgr.service"} {
				if active, _ := h.IsUnitActive(ctx, unit); active {
					if opts.DryRun {
						fmt.Fprintf(stdout, "[dry-run] would stop %s\n", unit)
					} else {
						_, _ = h.Run(ctx, "systemctl", "stop", unit)
					}
				}
			}
		}
		if moduleLoaded(h, "geforce_sriov") {
			if opts.DryRun {
				fmt.Fprintln(stdout, "[dry-run] would unload geforce_sriov PCI helper module cleanly (sriov_numvfs=0)")
			} else {
				// geforce_sriov uses pci_bus_set_ops() and unloads cleanly without a reboot
				// once all selected PFs have sriov_numvfs == 0.
				if res, err := h.Run(ctx, "modprobe", "-r", "geforce_sriov"); err != nil || res.ExitCode != 0 {
					deferredUnload = true
					fmt.Fprintf(stderr, "geforce-sriov uninstall: warning: could not unload geforce_sriov (ensure all VFs are disabled with sriov_numvfs=0, or reboot): %s\n",
						strings.TrimSpace(res.Stderr))
				}
			}
		}
	}
	if moduleLoaded(h, "geforce_sriov_plm") {
		if opts.DryRun {
			fmt.Fprintln(stdout, "[dry-run] would unload geforce_sriov_plm SEC2 PLM helper module")
		} else {
			if res, err := h.Run(ctx, "modprobe", "-r", "geforce_sriov_plm"); err != nil || res.ExitCode != 0 {
				deferredUnload = true
				fmt.Fprintf(stderr, "geforce-sriov uninstall: warning: could not unload geforce_sriov_plm: %s\n",
					strings.TrimSpace(res.Stderr))
			}
		}
	}
	return ExitOK, deferredUnload, false
}

// removeDirectHelperModules removes direct-kbuild (and any leftover) geforce_sriov
// and geforce_sriov_plm helper modules under /lib/modules/*/{extra,updates/dkms}/
// and returns the sorted list of affected kernel releases for depmod.
func removeDirectHelperModules(h sys.Host, hasDKMS bool, dryRun bool, stdout, stderr io.Writer) []string {
	modsRoot := rootRel(h, "/lib/modules")
	entries, err := h.ReadDir(modsRoot)
	if err != nil {
		return nil
	}
	subDirs := []string{"extra"}
	if !hasDKMS || !dryRun {
		subDirs = append(subDirs, filepath.Join("updates", "dkms"))
	}
	modNames := []string{"geforce_sriov", "geforce_sriov_plm"}

	affectedSet := make(map[string]bool)
	var affected []string
	for _, de := range entries {
		if !de.IsDir() || strings.HasPrefix(de.Name(), ".") {
			continue
		}
		kver := de.Name()
		for _, sub := range subDirs {
			dir := filepath.Join(modsRoot, kver, sub)
			for _, modName := range modNames {
				for _, ext := range driver.ModuleExtensions {
					full := filepath.Join(dir, modName+ext)
					if !pathExists(h, full) {
						continue
					}
					if dryRun {
						fmt.Fprintf(stdout, "[dry-run] would remove helper kernel module %s\n", full)
						if !affectedSet[kver] {
							affectedSet[kver] = true
							affected = append(affected, kver)
						}
						continue
					}
					if err := h.Remove(full); err != nil {
						fmt.Fprintf(stderr, "geforce-sriov uninstall: warning: remove %s: %v\n", full, err)
						continue
					}
					fmt.Fprintf(stdout, "Removed helper kernel module %s.\n", full)
					if !affectedSet[kver] {
						affectedSet[kver] = true
						affected = append(affected, kver)
					}
				}
			}
		}
	}
	sort.Strings(affected)
	return affected
}

func nonEmptySlice(s string) []string {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	return []string{strings.TrimSpace(s)}
}

func mergeUniqueSortedStrings(lists ...[]string) []string {
	seen := make(map[string]bool)
	var out []string
	for _, list := range lists {
		for _, item := range list {
			item = strings.TrimSpace(item)
			if item == "" || seen[item] {
				continue
			}
			seen[item] = true
			out = append(out, item)
		}
	}
	sort.Strings(out)
	return out
}

func refreshInitramfs(ctx context.Context, h sys.Host, kernels []string, dryRun bool, stdout, stderr io.Writer) {
	if sys.IsUnraid(h) {
		return
	}
	res, err := driver.RefreshInitramfsForKernels(ctx, h, kernels, dryRun)
	if err != nil {
		fmt.Fprintf(stderr, "geforce-sriov uninstall: warning: initramfs refresh failed: %v\n", err)
		return
	}
	if res == nil {
		return
	}
	for _, w := range res.Warnings {
		fmt.Fprintf(stderr, "geforce-sriov uninstall: warning: %s\n", w)
	}
	if dryRun {
		for _, cmd := range res.Commands {
			fmt.Fprintf(stdout, "[dry-run] would run %s\n", cmd)
		}
		return
	}
	if len(res.Warnings) == 0 {
		for _, cmd := range res.Commands {
			fmt.Fprintf(stdout, "Refreshed initramfs (%s).\n", cmd)
		}
	}
}

func removeInitramfsOmitForUninstall(h sys.Host, dryRun bool, stdout, stderr io.Writer) {
	if sys.IsUnraid(h) {
		return
	}
	if dryRun {
		if pathExists(h, rootRel(h, driver.DracutOmitConfigPath)) {
			fmt.Fprintf(stdout, "[dry-run] would remove %s\n", driver.DracutOmitConfigPath)
		}
		if pathExists(h, rootRel(h, driver.InitramfsBackupDir)) {
			fmt.Fprintf(stdout, "[dry-run] would restore early-KMS initramfs backups from %s\n", driver.InitramfsBackupDir)
		}
		return
	}
	res, err := driver.RemoveInitramfsOmitNVIDIA(h)
	if err != nil {
		fmt.Fprintf(stderr, "geforce-sriov uninstall: warning: restore initramfs omit config: %v\n", err)
		return
	}
	if res != nil {
		for _, w := range res.Warnings {
			fmt.Fprintf(stderr, "geforce-sriov uninstall: warning: %s\n", w)
		}
	}
}

func removeManagedAppArmorLibvirtLocal(ctx context.Context, h sys.Host, dryRun bool, stdout, stderr io.Writer) {
	if sys.IsUnraid(h) {
		return
	}
	aaActive := vm.IsAppArmorActive(h)
	_, hasParser := h.LookPath("apparmor_parser")
	for _, target := range vm.AppArmorLibvirtTargets {
		localFull := rootRel(h, target.LocalPath)
		raw, err := h.ReadFile(localFull)
		if err != nil {
			continue
		}
		updated, removed := vm.StripAppArmorManagedBlock(string(raw))
		if !removed {
			continue
		}
		if dryRun {
			fmt.Fprintf(stdout, "[dry-run] would strip geforce-sriov rules from %s\n", target.LocalPath)
			continue
		}
		if err := h.AtomicWriteFile(localFull, []byte(updated), 0o644); err != nil {
			fmt.Fprintf(stderr, "geforce-sriov uninstall: warning: update %s: %v\n", target.LocalPath, err)
			continue
		}
		if aaActive && hasParser == nil && pathExists(h, rootRel(h, target.ProfilePath)) {
			if res, rerr := h.Run(ctx, "apparmor_parser", "-r", target.ProfilePath); rerr != nil || res.ExitCode != 0 {
				fmt.Fprintf(stderr, "geforce-sriov uninstall: warning: apparmor_parser -r %s failed: %s\n", target.ProfilePath, strings.TrimSpace(res.Stderr))
			}
		}
	}
}

func printDesktopPostUninstallWarning(sudoPrefix string, stdout io.Writer) {
	fmt.Fprintln(stdout)
	fmt.Fprintln(stdout, "WARNING: host_display=desktop was enabled. Uninstalling geforce-sriov removed")
	fmt.Fprintln(stdout, "the host display modules (nvidia-modeset, nvidia-drm) and desktop graphics")
	fmt.Fprintln(stdout, "libraries, and reverted nvidia.ko to the headless vgpu-kvm host driver.")
	fmt.Fprintln(stdout, "Rebooting now will leave the local display black until you remove NVIDIA's")
	fmt.Fprintln(stdout, "vgpu-kvm host driver and reinstall your desktop graphics driver:")
	fmt.Fprintln(stdout, "  1. Reboot (or switch to a TTY / connect over SSH).")
	fmt.Fprintf(stdout, "  2. Remove the vgpu-kvm host driver: %snvidia-uninstall\n", sudoPrefix)
	fmt.Fprintln(stdout, "  3. Reinstall your distribution's desktop NVIDIA driver (or reboot to nouveau / iGPU).")
	fmt.Fprintln(stdout)
}

func printLaptopPostUninstallReminder(ctx context.Context, h sys.Host, sudoPrefix string, stdout io.Writer) {
	var masked []string
	if sys.HasSystemd(h) {
		for _, target := range laptopSleepTargets {
			if isSystemdUnitMasked(ctx, h, target) {
				masked = append(masked, target)
			}
		}
	}
	hasNoD3 := pathExists(h, rootRel(h, "/etc/modprobe.d/nvidia-no-d3.conf"))
	fmt.Fprintln(stdout, "Laptop reminder: to restore normal sleep and D3cold battery power saving:")
	if len(masked) > 0 {
		fmt.Fprintf(stdout, "  %ssystemctl unmask %s\n", sudoPrefix, strings.Join(masked, " "))
	} else {
		fmt.Fprintf(stdout, "  %ssystemctl unmask sleep.target suspend.target hibernate.target hybrid-sleep.target\n", sudoPrefix)
	}
	if hasNoD3 {
		fmt.Fprintf(stdout, "  %srm -f /etc/modprobe.d/nvidia-no-d3.conf\n", sudoPrefix)
	}
}

func restoreStockModules(ctx context.Context, h sys.Host, defaultDriverVer string, dryRun bool, stdout, stderr io.Writer) ([]string, error) {
	stockRoot := rootRel(h, config.StockDir)
	entries, err := h.ReadDir(stockRoot)
	if err != nil {
		return nil, nil
	}

	var restored []string
	var errs []error
	for _, de := range entries {
		if !de.IsDir() || strings.HasPrefix(de.Name(), ".") {
			continue
		}
		kver := de.Name()
		wantDriverVer := defaultDriverVer
		if kRec, hasKRec := loadBuildRecord(h, kver); hasKRec && kRec.Kernel == kver && kRec.DriverVersion != "" {
			wantDriverVer = kRec.DriverVersion
		}

		kStockDir := filepath.Join(stockRoot, kver)
		kernelRestored := false
		hadMismatch := false
		hadErr := false

		backupPath, mismatchVer := selectStockModuleBackupForKernel(h, kStockDir, wantDriverVer, "nvidia")
		installedPath, ext := driver.FindInstalledModule(h, kver, "nvidia")
		if installedPath == "" {
			installedPath = h.RootPath("lib", "modules", kver, "updates", "dkms", "nvidia.ko")
			ext = ".ko"
		}
		if backupPath != "" {
			if dryRun {
				fmt.Fprintf(stdout, "[dry-run] would restore stock nvidia.ko for kernel %s -> %s\n", kver, installedPath)
				kernelRestored = true
			} else {
				compressedKO, err := driver.CompressModuleForExt(ctx, h, backupPath, ext)
				if err != nil {
					errs = append(errs, fmt.Errorf("prepare stock nvidia.ko for %s: %w", kver, err))
					hadErr = true
				} else if err := h.MkdirAll(filepath.Dir(installedPath), 0o755); err != nil {
					errs = append(errs, fmt.Errorf("create dir for %s: %w", installedPath, err))
					hadErr = true
				} else if err := h.AtomicWriteFile(installedPath, compressedKO, 0o644); err != nil {
					errs = append(errs, fmt.Errorf("restore stock module %s: %w", installedPath, err))
					hadErr = true
				} else {
					fmt.Fprintf(stdout, "Restored stock nvidia module for kernel %s (%s).\n", kver, installedPath)
					kernelRestored = true
				}
			}
		} else if mismatchVer != "" {
			hadMismatch = true
			fmt.Fprintf(stderr,
				"geforce-sriov uninstall: warning: stock backup for kernel %s belongs to driver %s, not %s; skipping nvidia.ko restore (reinstall the host driver or run 'dkms autoinstall' to restore the stock module)\n",
				kver, mismatchVer, wantDriverVer)
		}

		// Also restore stock nvidia-vgpu-vfio.ko when backed up for this kernel/driver.
		vfioBackup, vfioMismatch := selectStockModuleBackupForKernel(h, kStockDir, wantDriverVer, "nvidia-vgpu-vfio")
		if vfioBackup != "" {
			vfioInstalled, vfioExt := driver.FindInstalledModule(h, kver, "nvidia-vgpu-vfio")
			if vfioInstalled == "" {
				vfioInstalled = filepath.Join(filepath.Dir(installedPath), "nvidia-vgpu-vfio"+ext)
				vfioExt = ext
			}
			if dryRun {
				fmt.Fprintf(stdout, "[dry-run] would restore stock nvidia-vgpu-vfio.ko for kernel %s -> %s\n", kver, vfioInstalled)
				kernelRestored = true
			} else {
				compressedKO, err := driver.CompressModuleForExt(ctx, h, vfioBackup, vfioExt)
				if err != nil {
					errs = append(errs, fmt.Errorf("prepare stock nvidia-vgpu-vfio.ko for %s: %w", kver, err))
					hadErr = true
				} else if err := h.MkdirAll(filepath.Dir(vfioInstalled), 0o755); err != nil {
					errs = append(errs, fmt.Errorf("create dir for %s: %w", vfioInstalled, err))
					hadErr = true
				} else if err := h.AtomicWriteFile(vfioInstalled, compressedKO, 0o644); err != nil {
					errs = append(errs, fmt.Errorf("restore stock module %s: %w", vfioInstalled, err))
					hadErr = true
				} else {
					fmt.Fprintf(stdout, "Restored stock nvidia-vgpu-vfio module for kernel %s (%s).\n", kver, vfioInstalled)
					kernelRestored = true
				}
			}
		} else if vfioMismatch != "" {
			hadMismatch = true
			fmt.Fprintf(stderr,
				"geforce-sriov uninstall: warning: stock nvidia-vgpu-vfio backup for kernel %s belongs to driver %s, not %s; skipping nvidia-vgpu-vfio.ko restore\n",
				kver, vfioMismatch, wantDriverVer)
		}

		// Never delete stock backup when restore was skipped due to mismatch or failed.
		if kernelRestored && !hadMismatch && !hadErr && !dryRun {
			_ = h.RemoveAll(kStockDir)
		}
		if kernelRestored {
			restored = append(restored, kver)
		}
	}
	return restored, errors.Join(errs...)
}

// restorePluginSafe ensures libnvidia-vgpu.so is never left as a dangling symlink
// even when driverVer could not be detected from a loaded module or build record.
func restorePluginSafe(h sys.Host, driverVer string) {
	pluginDirs := []string{
		"/usr/lib/x86_64-linux-gnu",
		"/usr/lib64",
		"/usr/lib",
	}
	const suffix = ".geforce-sriov"
	const prefix = "libnvidia-vgpu.so."

	// Inspect existing libnvidia-vgpu.so symlinks BEFORE driver.RestorePlugin removes
	// .geforce-sriov copies so we can infer driverVer and repoint to stock cleanly.
	type repairTarget struct {
		linkPath  string
		stockBase string
	}
	var repairs []repairTarget
	for _, relDir := range pluginDirs {
		dir := rootRel(h, relDir)
		linkPath := filepath.Join(dir, "libnvidia-vgpu.so")
		target, err := h.Readlink(linkPath)
		if err != nil {
			continue
		}
		base := filepath.Base(target)
		if strings.HasPrefix(base, prefix) && strings.HasSuffix(base, suffix) {
			stockBase := strings.TrimSuffix(base, suffix)
			if driverVer == "" {
				driverVer = strings.TrimPrefix(stockBase, prefix)
			}
			if pathExists(h, filepath.Join(dir, stockBase)) {
				repairs = append(repairs, repairTarget{linkPath: linkPath, stockBase: stockBase})
			}
		}
	}

	_ = driver.RestorePlugin(h, driverVer)

	for _, r := range repairs {
		cur, err := h.Readlink(r.linkPath)
		if err != nil || strings.HasSuffix(cur, suffix) {
			_ = h.Remove(r.linkPath)
			_ = h.Symlink(r.stockBase, r.linkPath)
		}
	}
}

func collectKernelHooksToRemove(h sys.Host) []string {
	seen := make(map[string]bool)
	var out []string
	add := func(p string) {
		p = strings.TrimSpace(p)
		if p == "" {
			return
		}
		p = filepath.Clean(p)
		if !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	if binDir := strings.TrimSpace(h.Getenv("GEFORCE_SRIOV_BINDIR")); binDir != "" {
		add(filepath.Join(binDir, driver.KernelHookBinName))
	}
	if exe, err := h.Readlink(h.ProcPath("self", "exe")); err == nil && exe != "" {
		exe = strings.TrimSuffix(exe, " (deleted)")
		if filepath.IsAbs(exe) {
			add(filepath.Join(filepath.Dir(exe), driver.KernelHookBinName))
		}
	}
	add(filepath.Join("/usr/bin", driver.KernelHookBinName))
	for _, hp := range kernelHooksToRemove {
		add(hp)
	}
	return out
}

// selectStockBackupForKernel resolves the stock nvidia.ko backup inside
// stock/<kernel>/ for wantDriverVer, handling both versioned
// (<driverVer>/nvidia.ko) and legacy unversioned (nvidia.ko) layouts while
// refusing to restore a backup whose driver version conflicts with wantDriverVer.
func selectStockBackupForKernel(h sys.Host, kernelStockDir, wantDriverVer string) (backupPath, mismatchVer string) {
	return selectStockModuleBackupForKernel(h, kernelStockDir, wantDriverVer, "nvidia")
}

func selectStockModuleBackupForKernel(h sys.Host, kernelStockDir, wantDriverVer, modName string) (backupPath, mismatchVer string) {
	fileName := modName + ".ko"

	// 1. Exact versioned backup: stock/<kernel>/<driverVer>/<modName>.ko.
	if wantDriverVer != "" {
		cand := filepath.Join(kernelStockDir, wantDriverVer, fileName)
		if pathExists(h, cand) {
			return cand, ""
		}
	}

	// 2. Kernel-level path: stock/<kernel>/<modName>.ko (symlink or legacy regular file).
	legacyPath := filepath.Join(kernelStockDir, fileName)
	if pathExists(h, legacyPath) {
		if wantDriverVer != "" {
			if target, err := h.Readlink(legacyPath); err == nil {
				linkedVer := filepath.Dir(target)
				if linkedVer != "" && linkedVer != "." && linkedVer != wantDriverVer {
					return "", linkedVer
				}
			} else if raw, err := h.ReadFile(legacyPath); err == nil {
				if modVer := driver.ReadModuleVersionFromELF(raw); modVer != "" && modVer != wantDriverVer {
					return "", modVer
				}
			}
		}
		return legacyPath, ""
	}

	// 3. Versioned subdirectories without a symlink.
	subEntries, err := h.ReadDir(kernelStockDir)
	if err != nil {
		return "", ""
	}
	var versioned []struct {
		ver  string
		path string
	}
	for _, sub := range subEntries {
		if !sub.IsDir() || strings.HasPrefix(sub.Name(), ".") {
			continue
		}
		cand := filepath.Join(kernelStockDir, sub.Name(), fileName)
		if pathExists(h, cand) {
			versioned = append(versioned, struct {
				ver  string
				path string
			}{ver: sub.Name(), path: cand})
		}
	}
	if len(versioned) == 0 {
		return "", ""
	}
	if wantDriverVer == "" {
		if len(versioned) == 1 {
			return versioned[0].path, ""
		}
		return "", ""
	}
	return "", versioned[0].ver
}

func removeManifestOwnedFiles(h sys.Host, dryRun bool, stdout, stderr io.Writer) {
	mPath := rootRel(h, config.InstalledFilesPath)
	data, err := h.ReadFile(mPath)
	if err != nil {
		return
	}
	m, err := config.ParseManifest(data)
	if err != nil {
		fmt.Fprintf(stderr, "geforce-sriov uninstall: warning: could not parse %s: %v\n", config.InstalledFilesPath, err)
		return
	}
	for _, entry := range m.Entries {
		full := rootRel(h, entry.Path)
		if !pathExists(h, full) {
			continue
		}
		if wantTarget, isLink := strings.CutPrefix(entry.SHA256, "link:"); isLink {
			gotTarget, err := h.Readlink(full)
			if err != nil {
				continue
			}
			if gotTarget != wantTarget {
				fmt.Fprintf(stdout, "Kept %s (modified since install).\n", entry.Path)
				continue
			}
		} else {
			sum, err := sys.FileSHA256(h, full)
			if err != nil {
				continue
			}
			if sum != entry.SHA256 {
				fmt.Fprintf(stdout, "Kept %s (modified since install).\n", entry.Path)
				continue
			}
		}
		if dryRun {
			fmt.Fprintf(stdout, "[dry-run] would remove %s\n", entry.Path)
			continue
		}
		if err := h.Remove(full); err != nil {
			fmt.Fprintf(stderr, "geforce-sriov uninstall: warning: remove %s: %v\n", entry.Path, err)
		}
	}
}

func removeCLIAliasSymlinks(h sys.Host, dryRun bool, stdout, stderr io.Writer) {
	var dirs []string
	seen := make(map[string]bool)
	addDir := func(d string) {
		d = strings.TrimSpace(d)
		if d == "" {
			return
		}
		d = filepath.Clean(d)
		if !seen[d] {
			seen[d] = true
			dirs = append(dirs, d)
		}
	}
	addDir(h.Getenv("GEFORCE_SRIOV_BINDIR"))
	if exe, err := h.Readlink(h.ProcPath("self", "exe")); err == nil && exe != "" {
		exe = strings.TrimSuffix(exe, " (deleted)")
		if filepath.IsAbs(exe) {
			addDir(filepath.Dir(exe))
		}
	}
	addDir("/usr/local/bin")
	addDir("/usr/bin")

	for _, dir := range dirs {
		for _, alias := range cliAliasNames {
			aliasPath := filepath.Join(dir, alias)
			fullPath := rootRel(h, aliasPath)
			fi, err := h.Lstat(fullPath)
			if err != nil || fi.Mode()&fs.ModeSymlink == 0 {
				continue
			}
			target, err := h.Readlink(fullPath)
			if err != nil || filepath.Base(target) != "geforce-sriov" {
				continue
			}
			if dryRun {
				fmt.Fprintf(stdout, "[dry-run] would remove %s\n", fullPath)
				continue
			}
			if err := h.Remove(fullPath); err != nil {
				fmt.Fprintf(stderr, "geforce-sriov uninstall: warning: remove %s: %v\n", aliasPath, err)
			}
		}
	}
}

func removeIfPresent(h sys.Host, fullPath string, dryRun bool, stdout io.Writer) {
	if !pathExists(h, fullPath) {
		return
	}
	if dryRun {
		fmt.Fprintf(stdout, "[dry-run] would remove %s\n", fullPath)
		return
	}
	_ = h.Remove(fullPath)
}

// removeSELinuxFcontext removes any persistent semanage fcontext rule registered
// for path (trying the regex-escaped exact pattern first and falling back to
// the legacy unescaped path for clean upgrades). Best-effort no-op when SELinux
// or semanage is absent.
func removeSELinuxFcontext(ctx context.Context, h sys.Host, path string) {
	if _, err := sys.ReadTrimmed(h, h.SysfsPath("fs", "selinux", "enforce")); err != nil {
		return
	}
	if _, err := h.LookPath("semanage"); err != nil {
		return
	}
	escaped := regexp.QuoteMeta(path)
	res, err := h.Run(ctx, "semanage", "fcontext", "-d", escaped)
	if (err != nil || res.ExitCode != 0) && escaped != path {
		_, _ = h.Run(ctx, "semanage", "fcontext", "-d", path)
	}
}

func removeManagedLibvirtHooks(ctx context.Context, h sys.Host, dryRun bool, stdout, stderr io.Writer) {
	for _, hookPath := range []string{vm.LibvirtHookDropIn, vm.LibvirtHookMainPath} {
		fullPath := rootRel(h, hookPath)
		data, err := h.ReadFile(fullPath)
		if err != nil {
			continue
		}
		if !strings.Contains(string(data), vm.LibvirtHookMarker) {
			continue
		}
		if dryRun {
			fmt.Fprintf(stdout, "[dry-run] would remove %s\n", fullPath)
			continue
		}
		if err := h.Remove(fullPath); err != nil {
			fmt.Fprintf(stderr, "geforce-sriov uninstall: warning: remove %s: %v\n", hookPath, err)
			continue
		}
		removeSELinuxFcontext(ctx, h, fullPath)
	}
}

func removeGuestToolsISOAndRecord(ctx context.Context, h sys.Host, backend vm.Backend, dryRun bool, stdout, stderr io.Writer) {
	type isoTarget struct {
		volID string
		path  string
	}
	var targets []isoTarget
	seenPaths := make(map[string]bool)
	addTarget := func(volID, p string) {
		p = strings.TrimSpace(p)
		if p == "" || seenPaths[p] {
			return
		}
		seenPaths[p] = true
		targets = append(targets, isoTarget{volID: volID, path: p})
	}
	recVolID, recISOPath, hasRec := vm.ReadGuestToolsRecord(h)
	if hasRec && recISOPath != "" {
		addTarget(recVolID, recISOPath)
	}
	addTarget("", vm.DefaultGuestISOPath)
	if sys.IsUnraid(h) {
		addTarget("", filepath.Join(unraid.ReadDomainMediaDir(h), vm.GuestToolsISOName))
	}

	keptRecordedISO := false
	for _, t := range targets {
		fullPath := rootRel(h, t.path)
		if !pathExists(h, fullPath) {
			continue
		}
		if dryRun {
			fmt.Fprintf(stdout, "[dry-run] would remove %s\n", fullPath)
			continue
		}
		if refVM := findVMReferencingISO(ctx, h, backend, t.volID, t.path); refVM != "" {
			fmt.Fprintf(stderr, "geforce-sriov uninstall: warning: keeping guest-tools ISO %s (still referenced by VM %s)\n", t.path, refVM)
			if hasRec && t.path == recISOPath {
				keptRecordedISO = true
			}
			continue
		}
		if err := h.Remove(fullPath); err != nil {
			fmt.Fprintf(stderr, "geforce-sriov uninstall: warning: remove %s: %v\n", t.path, err)
			if hasRec && t.path == recISOPath {
				keptRecordedISO = true
			}
			continue
		}
		removeSELinuxFcontext(ctx, h, fullPath)
	}

	if !keptRecordedISO {
		removeIfPresent(h, rootRel(h, vm.GuestToolsRecordFile), dryRun, stdout)
	}
}

func findVMReferencingISO(ctx context.Context, h sys.Host, backend vm.Backend, volID, isoPath string) string {
	if backend != nil {
		if vms, err := backend.ListVMs(ctx); err == nil {
			for _, v := range vms {
				if v.ISOAttached && isoRefMatches(v.ISOPath, volID, isoPath) {
					return v.ID
				}
			}
		}
	}

	// Also inspect Proxmox VM configs directly on disk so an un-ejected or
	// pending config reference (or a Proxmox host without qm on PATH) never
	// loses its backing ISO file.
	pveConfDir := h.RootPath("etc", "pve", "qemu-server")
	if entries, err := h.ReadDir(pveConfDir); err == nil {
		sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
		for _, de := range entries {
			name := de.Name()
			if !strings.HasSuffix(name, ".conf") {
				continue
			}
			vmid := strings.TrimSuffix(name, ".conf")
			raw, err := h.ReadFile(filepath.Join(pveConfDir, name))
			if err != nil {
				continue
			}
			text := string(raw)
			if detail := vm.ParseProxmoxConfig(vmid, text); detail.ISOAttached && isoRefMatches(detail.ISOPath, volID, isoPath) {
				return vmid
			}
			if (volID != "" && strings.Contains(text, volID)) || (isoPath != "" && strings.Contains(text, isoPath)) {
				return vmid
			}
		}
	}

	// Inspect libvirt XML definitions on disk for direct ISO path references.
	libvirtDir := h.RootPath("etc", "libvirt", "qemu")
	if entries, err := h.ReadDir(libvirtDir); err == nil && isoPath != "" {
		sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
		for _, de := range entries {
			name := de.Name()
			if !strings.HasSuffix(name, ".xml") {
				continue
			}
			raw, err := h.ReadFile(filepath.Join(libvirtDir, name))
			if err != nil {
				continue
			}
			if strings.Contains(string(raw), isoPath) {
				return strings.TrimSuffix(name, ".xml")
			}
		}
	}

	return ""
}

func isoRefMatches(vmISOPath, volID, isoPath string) bool {
	ref := strings.TrimSpace(vmISOPath)
	if ref == "" {
		return false
	}
	if volID != "" && ref == volID {
		return true
	}
	if isoPath != "" && ref == isoPath {
		return true
	}
	if isoPath != "" && vm.IsGuestToolsISO(ref) {
		base := filepath.Base(isoPath)
		if ref == base || strings.HasSuffix(ref, "/"+base) || strings.HasSuffix(ref, ":"+base) {
			return true
		}
	}
	return false
}
