package setup

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	geforcesriov "github.com/noon-at-cgn/geforce-sriov"
	"github.com/noon-at-cgn/geforce-sriov/internal/activate"
	"github.com/noon-at-cgn/geforce-sriov/internal/booter"
	"github.com/noon-at-cgn/geforce-sriov/internal/bundle"
	"github.com/noon-at-cgn/geforce-sriov/internal/config"
	"github.com/noon-at-cgn/geforce-sriov/internal/devices"
	"github.com/noon-at-cgn/geforce-sriov/internal/driver"
	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
	"github.com/noon-at-cgn/geforce-sriov/internal/unraid"
	"github.com/noon-at-cgn/geforce-sriov/internal/vm"
)

const (
	defaultBinDir   = "/usr/local/bin"
	defaultHookPath = "/usr/local/lib/geforce-sriov/libgeforce_sriov.so"
	systemdDir      = "/etc/systemd/system"
)

type runtimeOpts struct {
	downloadOpts       bundle.DownloadOptions
	booterDownloadOpts booter.DownloadOptions
	binDir             string
	hookPath           string
	srcRoot            string
}

// Run executes `geforce-sriov setup [args...]`.
// Returns CLI exit code (0=ok, 1=failed, 2=usage, 3=refused/precondition, 4=busy, 5=cold-cycle-needed).
func Run(ctx context.Context, h sys.Host, patcher driver.Patcher, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	return runWithOpts(ctx, h, patcher, args, stdin, stdout, stderr, runtimeOpts{})
}

func runWithOpts(ctx context.Context, h sys.Host, patcher driver.Patcher, args []string, stdin io.Reader, stdout, stderr io.Writer, rt runtimeOpts) int {
	if stdout == nil {
		stdout = io.Discard
	}
	if stderr == nil {
		stderr = stdout
	}

	flags, err := ParseFlags(h, args)
	if err != nil {
		fmt.Fprintf(stderr, "geforce-sriov setup: %v\n", err)
		return ExitUsage
	}
	if flags.Help {
		PrintHelp(stdout)
		return ExitOK
	}

	snap := detectHost(ctx, h, flags)
	plan, err := buildInitialPlan(h, snap, flags)
	if err != nil {
		fmt.Fprintf(stderr, "geforce-sriov setup: %v\n", err)
		return ExitRefused
	}

	interactive := !plan.Yes
	if interactive {
		if !h.IsTTY(0) {
			printPlan(stdout, snap, plan)
			fmt.Fprintln(stdout)
			fmt.Fprintln(stderr, "Not running on an interactive terminal; nothing changed. Re-run with --yes (-y) to apply.")
			return ExitRefused
		}
		if stdin == nil {
			fmt.Fprintln(stderr, "No interactive input stream available; re-run with --yes (-y).")
			return ExitRefused
		}
		reader := bufio.NewReader(stdin)
		proceed, code := runInteractiveWizard(h, snap, plan, reader, stdout, stderr)
		if !proceed {
			return code
		}
	} else {
		printPlan(stdout, snap, plan)
		fmt.Fprintln(stdout)
		proceed, code := finalizePreApplySteps(h, snap, plan, nil, stdout, stderr)
		if !proceed {
			return code
		}
	}

	return applyPlan(ctx, h, patcher, snap, plan, stdout, stderr, rt)
}

func resolveRuntimePaths(h sys.Host, rt runtimeOpts) (binDir, hookPath, srcRoot string) {
	binDir = rt.binDir
	if binDir == "" {
		binDir = h.Getenv("GEFORCE_SRIOV_BINDIR")
	}
	if binDir == "" {
		binDir = defaultBinDir
	}

	hookPath = rt.hookPath
	if hookPath == "" {
		hookPath = h.Getenv("GEFORCE_SRIOV_HOOK")
	}
	if hookPath == "" {
		hookPath = defaultHookPath
	}

	srcRoot = rt.srcRoot
	if srcRoot == "" {
		srcRoot = h.Getenv("GEFORCE_SRIOV_SRC_ROOT")
	}
	if srcRoot == "" {
		srcRoot = vm.FindShareDir(h)
	}
	return binDir, hookPath, srcRoot
}

func applyPlan(ctx context.Context, h sys.Host, patcher driver.Patcher, snap HostSnapshot, plan *SetupPlan, stdout, stderr io.Writer, rt runtimeOpts) int {
	binDir, hookPath, srcRoot := resolveRuntimePaths(h, rt)
	driverCards := toDriverCards(snap, plan.Config)

	// Snapshot loaded nvidia.ko state BEFORE driver.Prepare() runs so a
	// mid-install unload by nvidia-installer cannot bypass the reboot gate.
	initNV := initialNvidiaState{
		Loaded:  snap.InitialNvidiaLoaded,
		Version: snap.InitialNvidiaVersion,
	}
	if !initNV.Loaded {
		initNV = snapshotInitialNvidiaState(h)
	} else if initNV.Version == "" {
		initNV.Version = readLoadedNvidiaVersion(h)
	}

	// Dry-run path: show every action including major-matched NVKMS resolution without mutating.
	if plan.DryRun {
		return runDryPlan(ctx, h, snap, plan, stdout, stderr, binDir)
	}

	// Hard safety refusal: mutating setup requires root.
	if h.Geteuid() != 0 {
		fmt.Fprintln(stderr, "geforce-sriov setup requires root privileges (run with sudo).")
		return ExitRefused
	}

	// Serialize mutating setup against concurrent kernel hooks, rebuild, and activate.
	unlock, lockErr := sys.RunLock(h)
	if lockErr != nil {
		if errors.Is(lockErr, sys.ErrBusy) {
			fmt.Fprintln(stderr, "geforce-sriov setup: another geforce-sriov operation is already running")
			return ExitBusy
		}
		fmt.Fprintf(stderr, "geforce-sriov setup: failed to acquire lock: %v\n", lockErr)
		return ExitFail
	}
	lockHeld := true
	releaseLock := func() {
		if lockHeld {
			lockHeld = false
			unlock()
		}
	}
	defer releaseLock()

	selectedCards := selectedActivateCards(snap, plan.Config)
	lpPlan := activate.PlanLivepatch(plan.Config, selectedCards)

	var prepRes *driver.PrepareResult
	var modprobeChanged []string
	var removedHostMods []string
	var isoLoc *vm.GuestISOLocation
	targetDriverVer := snap.InstalledDriver
	var extractedLinuxRun string
	var extractedWinExe string
	var linuxGuestVer string
	var libsLinuxRun string
	var libsLinuxVer string
	var nvkmsPath string

	// 0. Validate and extract any explicit --booter-source PATH BEFORE Steps 1-3
	//    mutate /etc/geforce-sriov/config, systemd/init units, kernel hooks, or host libs.
	if err := preflightExplicitBooterSource(h, snap, plan, stdout); err != nil {
		fmt.Fprintf(stderr, "geforce-sriov setup: %v\n", err)
		return ExitFail
	}

	// 1. When building/preparing the host driver, run bundle extraction, NVKMS resolution,
	//    and driver.Prepare preflight/build BEFORE overwriting /etc/geforce-sriov/config
	//    or enabling systemd boot units so a failed preflight/build never leaves the host
	//    in a half-configured state.
	if !plan.SkipDriver {
		var hostRunPath string
		if plan.Bundle != nil {
			targetDriverVer = plan.Bundle.Host.Version
			linuxGuestVer = plan.Bundle.LinuxGuest.Version
			extractDir := hostPath(h, filepath.Join(config.StateDir, "nvidia"))

			if plan.NeedsHostInstall {
				hostRunPath = filepath.Join(extractDir, plan.Bundle.Host.BaseName())
				if err := bundle.ExtractMember(h, plan.Bundle, bundle.PartHost, hostRunPath); err != nil {
					fmt.Fprintf(stderr, "geforce-sriov setup: extract host driver failed: %v\n", err)
					return ExitFail
				}
				_ = h.Chmod(hostRunPath, 0o755)
			}

			needLinuxGuest := plan.Config.KeepBootDisplay() ||
				plan.Config.HostCUDA || plan.Config.GuestTools
			if needLinuxGuest {
				extractedLinuxRun = filepath.Join(extractDir, plan.Bundle.LinuxGuest.BaseName())
				if err := bundle.ExtractMember(h, plan.Bundle, bundle.PartLinuxGuest, extractedLinuxRun); err != nil {
					fmt.Fprintf(stderr, "geforce-sriov setup: extract Linux guest driver failed: %v\n", err)
					return ExitFail
				}
				_ = h.Chmod(extractedLinuxRun, 0o755)
				kept, _ := bundle.ReadKeptInputs(h, "")
				kept.CompanionPath = extractedLinuxRun
				kept.CompanionVersion = linuxGuestVer
				_ = bundle.WriteKeptInputs(h, "", kept)
			}

			if plan.Config.GuestTools {
				extractedWinExe = filepath.Join(extractDir, plan.Bundle.WindowsGuest.BaseName())
				if err := bundle.ExtractMember(h, plan.Bundle, bundle.PartWindowsGuest, extractedWinExe); err != nil {
					fmt.Fprintf(stderr, "geforce-sriov setup: extract Windows guest driver failed: %v\n", err)
					return ExitFail
				}
			}
		}

		// B1-safe major-matched NVKMS resolution ONLY when host display is enabled
		// (Host CUDA only needs nvidia-uvm from extractedLinuxRun, never open-gpu-kernel-modules).
		var nvkmsVer string
		if plan.Config.KeepBootDisplay() {
			hasLinuxGuest := extractedLinuxRun != ""
			if !hasLinuxGuest && targetDriverVer != "" {
				if p, _ := driver.DiscoverLinuxGuestRun(h, devices.VersionMajor(targetDriverVer)); p != "" {
					hasLinuxGuest = true
				}
			}
			dlOpts := rt.downloadOpts
			if dlOpts.ProxyURL == "" && plan.Proxy != "" {
				dlOpts.ProxyURL = plan.Proxy
			}
			var code int
			nvkmsPath, nvkmsVer, code = resolveNVKMSSource(ctx, h, plan, targetDriverVer, linuxGuestVer, hasLinuxGuest, stdout, stderr, dlOpts)
			if code != ExitOK {
				return code
			}
		}

		prepOpts := driver.PrepareOptions{
			Config:            plan.Config,
			Cards:             driverCards,
			Kernel:            snap.KernelRelease,
			DriverVersion:     targetDriverVer,
			HostRunPath:       hostRunPath,
			LinuxGuestRunPath: extractedLinuxRun,
			LinuxGuestVersion: linuxGuestVer,
			NVKMSSourcePath:   nvkmsPath,
			NVKMSVersion:      nvkmsVer,
			Patcher:           patcher,
			Force:             plan.Force,
			Rebuild:           plan.Force,
		}
		var err error
		prepRes, err = driver.Prepare(ctx, h, prepOpts)
		if err != nil {
			fmt.Fprintf(stderr, "geforce-sriov setup: driver preparation failed: %v\n", err)
			return classifyDriverError(err)
		}
		targetDriverVer = prepRes.DriverVersion
		if prepRes.AlreadyPrepared {
			fmt.Fprintf(stdout, "Host driver %s for kernel %s is already prepared.\n", prepRes.DriverVersion, prepRes.Kernel)
		} else {
			fmt.Fprintf(stdout, "Prepared patched host driver %s for kernel %s.\n", prepRes.DriverVersion, prepRes.Kernel)
		}
		for _, w := range prepRes.Warnings {
			fmt.Fprintf(stdout, "Warning: %s\n", w)
		}
		if len(prepRes.RemovedHostModules) > 0 {
			fmt.Fprintf(stdout, "Removed %d unneeded host-only kernel module(s).\n", len(prepRes.RemovedHostModules))
		}
		if prepRes.Modprobe != nil {
			modprobeChanged = append(modprobeChanged, prepRes.Modprobe.Changed...)
			modprobeChanged = append(modprobeChanged, prepRes.Modprobe.Removed...)
		}

		// Install PCI helper and (when Ampere/Ada needs ARI, VF-BAR1, or Tensor-FP32) SEC2 PLM helper
		// BEFORE writing /etc/geforce-sriov/config or enabling systemd boot units so a build failure
		// never leaves the host half-configured. On non-systemd / Unraid hosts where prebuilt helper
		// modules are already installed in /lib/modules/<kver>/, reuse them directly.
		if srcRoot != "" {
			if rc := installHelperModules(ctx, h, snap, plan, selectedCards, srcRoot, stdout, stderr); rc != ExitOK {
				return rc
			}
		}

		libsLinuxRun = extractedLinuxRun
		libsLinuxVer = linuxGuestVer
		if libsLinuxRun == "" && prepRes != nil {
			libsLinuxRun = prepRes.Record.LinuxPkgPath
			if libsLinuxVer == "" {
				libsLinuxVer = prepRes.Record.LinuxPkgVersion
			}
		}

		// Preflight Unraid host CUDA/desktop libraries BEFORE Step 2 writes
		// /etc/geforce-sriov/config or init files so a missing-library refusal
		// never leaves RAM config mutated and out of sync with USB flash.
		if sys.IsUnraid(h) && (plan.Config.HostCUDA || plan.Config.WantHostDesktop()) {
			hasLocalRun := false
			if libsLinuxRun != "" {
				if _, statErr := h.Stat(libsLinuxRun); statErr == nil {
					hasLocalRun = true
				}
			}
			if !hasLocalRun && !hasPrebundledUnraidHostLibs(h, plan.Config, libsLinuxVer) {
				fmt.Fprintln(stderr, "geforce-sriov setup: host CUDA/desktop libraries are not present in this Unraid bundle; rebuild with 'geforce-sriov unraid build --bundle PATH --host-cuda on' or pass --bundle PATH to setup.")
				return ExitFail
			}
		}
	}

	// 2. Write /etc/geforce-sriov/config atomically (backing up modified existing config to .bak)
	//    and install init integration (+ libvirt hook if present) now that driver and helper builds passed.
	if err := writeConfigWithBackup(h, snap, plan.Config, stdout); err != nil {
		fmt.Fprintf(stderr, "geforce-sriov setup: write config failed: %v\n", err)
		return ExitFail
	}
	if sys.HasSystemd(h) {
		if err := installSystemdUnits(ctx, h, snap, plan.Config, lpPlan, binDir, hookPath, stdout); err != nil {
			fmt.Fprintf(stderr, "geforce-sriov setup: install systemd units failed: %v\n", err)
			return ExitFail
		}
	} else {
		if err := installNonSystemdInit(ctx, h, plan.Config, lpPlan, binDir, hookPath, stdout); err != nil {
			fmt.Fprintf(stderr, "geforce-sriov setup: install init integration failed: %v\n", err)
			return ExitFail
		}
	}
	if err := installLibvirtQEMUHook(h, binDir, stdout); err != nil {
		fmt.Fprintf(stderr, "geforce-sriov setup: install libvirt QEMU hook failed: %v\n", err)
		return ExitFail
	}

	// 3. Remaining post-prepare steps: kernel hooks, host libs, guest ISO.
	if !plan.SkipDriver {
		// Install multi-distro kernel update hooks (not applicable on Unraid RAM-rootfs).
		if !sys.IsUnraid(h) {
			if khRes, err := driver.InstallKernelHooks(h, binDir); err != nil {
				fmt.Fprintf(stderr, "geforce-sriov setup: kernel hook install failed: %v\n", err)
				return ExitFail
			} else if len(khRes.Installed) > 0 {
				fmt.Fprintf(stdout, "Installed kernel upgrade hooks (%d files).\n", len(khRes.Installed))
			}
		}

		// Revert any active host libcuda cross-generation P2P patch BEFORE syncing/restoring
		// host libraries when cross-gen P2P or host CUDA is disabled, OR when the active
		// backup belongs to a different libcuda.so.<oldver> than the target driver version,
		// so SyncHostLibs / RestoreHostLibs cleanly removes/restores the old stock file and
		// syncLibCUDACrossP2P always targets the current version.
		if driver.HasActiveLibCUDACrossP2PBackup(h, "") {
			needRevert := len(plan.Config.BDFs) < 2 || plan.Config.P2PMode() != config.P2PCross || !plan.Config.HostCUDA
			wantVer := targetDriverVer
			if wantVer == "" {
				wantVer = libsLinuxVer
			}
			if !needRevert && wantVer != "" {
				if activeTarget := driver.ActiveLibCUDACrossP2PTarget(h, ""); activeTarget != "" &&
					filepath.Base(activeTarget) != "libcuda.so."+wantVer &&
					(libsLinuxVer == "" || filepath.Base(activeTarget) != "libcuda.so."+libsLinuxVer) {
					needRevert = true
				}
			}
			if needRevert {
				revertLibCUDACrossP2P(h, stdout)
			}
		}

		// Sync host CUDA / desktop libraries (or restore if previously installed and now disabled).
		// On Unraid headerless imports, the .run installer is excluded from flash bundles while
		// companion host CUDA libraries are pre-staged from the bundle, so do not fail trying to
		// re-extract a nonexistent Docker-build linux_pkg_path, and preserve pre-bundled CUDA
		// libraries on host_cuda=off (matching hostmods.go preserving nvidia-uvm.ko) so toggling
		// host_cuda=off -> on later works without wiping flash libraries.
		if plan.Config.HostCUDA || plan.Config.WantHostDesktop() || hasNVLibsManifest(h) {
			runSync := true
			if sys.IsUnraid(h) {
				hasLocalRun := false
				if libsLinuxRun != "" {
					if _, statErr := h.Stat(libsLinuxRun); statErr == nil {
						hasLocalRun = true
					}
				}
				if !plan.Config.HostCUDA && !plan.Config.WantHostDesktop() {
					// Preserve pre-bundled CUDA libraries on Unraid; only prune desktop libs if present.
					if hasNVLibsManifest(h) {
						var nvRes driver.NVLibsResult
						if err := driver.PruneDesktopHostLibs(ctx, h, &nvRes); err != nil {
							fmt.Fprintf(stderr, "geforce-sriov setup: host library cleanup failed: %v\n", err)
							return ExitFail
						}
						for _, w := range nvRes.Warnings {
							fmt.Fprintf(stdout, "Warning: %s\n", w)
						}
						if len(nvRes.Restored) > 0 {
							fmt.Fprintf(stdout, "Restored %d host library file(s).\n", len(nvRes.Restored))
						}
					}
					runSync = false
				} else if !hasLocalRun {
					if hasPrebundledUnraidHostLibs(h, plan.Config, libsLinuxVer) {
						if !plan.Config.WantHostDesktop() && hasNVLibsManifest(h) {
							var nvRes driver.NVLibsResult
							if err := driver.PruneDesktopHostLibs(ctx, h, &nvRes); err != nil {
								fmt.Fprintf(stderr, "geforce-sriov setup: host library cleanup failed: %v\n", err)
								return ExitFail
							}
							for _, w := range nvRes.Warnings {
								fmt.Fprintf(stdout, "Warning: %s\n", w)
							}
							if len(nvRes.Restored) > 0 {
								fmt.Fprintf(stdout, "Restored %d host library file(s).\n", len(nvRes.Restored))
							}
						}
						fmt.Fprintln(stdout, "Using pre-bundled Unraid host CUDA/desktop libraries (already staged from Unraid bundle).")
						runSync = false
					} else {
						fmt.Fprintln(stderr, "geforce-sriov setup: host CUDA/desktop libraries are not present in this Unraid bundle; rebuild with 'geforce-sriov unraid build --bundle PATH --host-cuda on' or pass --bundle PATH to setup.")
						return ExitFail
					}
				}
			}
			if runSync {
				nvRes, err := driver.SyncHostLibs(ctx, h, driver.NVLibsOptions{
					HostCUDA:          plan.Config.HostCUDA,
					HostDesktop:       plan.Config.WantHostDesktop(),
					LinuxGuestRun:     libsLinuxRun,
					DriverVersion:     libsLinuxVer,
					HostDriverVersion: targetDriverVer,
					OutputClass:       buildOutputClassOptions(h, plan.Config, snap),
				})
				if err != nil {
					fmt.Fprintf(stderr, "geforce-sriov setup: host library sync failed: %v\n", err)
					return ExitFail
				}
				for _, w := range nvRes.Warnings {
					fmt.Fprintf(stdout, "Warning: %s\n", w)
				}
				if len(nvRes.Installed) > 0 && len(nvRes.Restored) > 0 {
					fmt.Fprintf(stdout, "Installed %d host CUDA/desktop library file(s) and removed %d stale file(s) from the previous driver.\n", len(nvRes.Installed), len(nvRes.Restored))
				} else if len(nvRes.Installed) > 0 {
					fmt.Fprintf(stdout, "Installed %d host CUDA/desktop library file(s).\n", len(nvRes.Installed))
				} else if len(nvRes.Restored) > 0 {
					fmt.Fprintf(stdout, "Restored %d host library file(s).\n", len(nvRes.Restored))
				}
			}
		}

		// Sync host libcuda cross-gen P2P patch (or revert if disabled/same-gen).
		if rc := syncLibCUDACrossP2P(ctx, h, plan.Config, libsLinuxVer, stdout, stderr); rc != ExitOK {
			return rc
		}

		// Build combined guest-tools ISO when enabled and guest-tools source directory is available.
		if plan.Config.GuestTools {
			isoLoc = tryBuildGuestISO(ctx, h, snap, plan, srcRoot, extractedLinuxRun, linuxGuestVer, extractedWinExe, stdout)
		}
	} else {
		// Even with --skip-driver, always keep modprobe.d consistent with config!
		mpRes, err := driver.SyncModprobe(h, plan.Config, driverCards...)
		if err != nil {
			fmt.Fprintf(stderr, "geforce-sriov setup: modprobe sync failed: %v\n", err)
			return ExitFail
		}
		modprobeChanged = append(modprobeChanged, mpRes.Changed...)
		modprobeChanged = append(modprobeChanged, mpRes.Removed...)
		for _, w := range mpRes.Warnings {
			fmt.Fprintf(stdout, "Warning: %s\n", w)
		}
		skipPreferredLibVer := ""
		if snap.ExistingBuild != nil {
			skipPreferredLibVer = snap.ExistingBuild.LinuxPkgVersion
		}
		// Revert any active libcuda cross-gen P2P patch BEFORE restoring host libs
		// when cross-gen P2P or host CUDA is disabled so RestoreHostLibs sees stock SHA-256.
		if driver.HasActiveLibCUDACrossP2PBackup(h, "") &&
			(len(plan.Config.BDFs) < 2 || plan.Config.P2PMode() != config.P2PCross || !plan.Config.HostCUDA) {
			revertLibCUDACrossP2P(h, stdout)
		}
		// Clean up host CUDA / desktop libraries and host-only kernel modules when
		// disabled under --skip-driver so stale Vulkan/EGL/Xorg configs or modules
		// are never left behind. When host_display=desktop is active on a non-Unraid
		// host and a matching Linux guest .run is already cached, re-sync host
		// desktop/32-bit compatibility libraries cleanly (CF-16 / U-05).
		skipSyncedDesktop := false
		if plan.Config.WantHostDesktop() && !sys.IsUnraid(h) {
			skipRun, skipVer := discoverCachedLinuxGuestRunForSkipDriver(h, snap, plan, targetDriverVer)
			if skipRun != "" {
				if !plan.Config.HostCUDA && hasNVLibsManifest(h) {
					var pruneRes driver.NVLibsResult
					if err := driver.PruneCUDAHostLibs(ctx, h, &pruneRes); err != nil {
						fmt.Fprintf(stderr, "geforce-sriov setup: host library cleanup failed: %v\n", err)
						return ExitFail
					}
					for _, w := range pruneRes.Warnings {
						fmt.Fprintf(stdout, "Warning: %s\n", w)
					}
					if len(pruneRes.Restored) > 0 {
						fmt.Fprintf(stdout, "Restored %d host library file(s).\n", len(pruneRes.Restored))
					}
				}
				nvRes, nvErr := driver.SyncHostLibs(ctx, h, driver.NVLibsOptions{
					HostCUDA:          plan.Config.HostCUDA,
					HostDesktop:       true,
					LinuxGuestRun:     skipRun,
					DriverVersion:     skipVer,
					HostDriverVersion: targetDriverVer,
					OutputClass:       buildOutputClassOptions(h, plan.Config, snap),
				})
				if nvErr != nil {
					fmt.Fprintf(stderr, "geforce-sriov setup: host library sync failed: %v\n", nvErr)
					return ExitFail
				}
				for _, w := range nvRes.Warnings {
					fmt.Fprintf(stdout, "Warning: %s\n", w)
				}
				if len(nvRes.Installed) > 0 {
					fmt.Fprintf(stdout, "Synced %d host desktop/32-bit compatibility library file(s).\n", len(nvRes.Installed))
				}
				skipSyncedDesktop = true
			}
		}
		if !skipSyncedDesktop && hasNVLibsManifest(h) {
			var nvRes driver.NVLibsResult
			var nvErr error
			switch {
			case !plan.Config.HostCUDA && !plan.Config.WantHostDesktop():
				if sys.IsUnraid(h) {
					nvErr = driver.PruneDesktopHostLibs(ctx, h, &nvRes)
				} else {
					nvErr = driver.RestoreHostLibs(ctx, h, &nvRes)
				}
			case !plan.Config.WantHostDesktop():
				nvErr = driver.PruneDesktopHostLibs(ctx, h, &nvRes)
			case !plan.Config.HostCUDA:
				if !sys.IsUnraid(h) {
					nvErr = driver.PruneCUDAHostLibs(ctx, h, &nvRes)
				}
			}
			if nvErr != nil {
				fmt.Fprintf(stderr, "geforce-sriov setup: host library cleanup failed: %v\n", nvErr)
				return ExitFail
			}
			for _, w := range nvRes.Warnings {
				fmt.Fprintf(stdout, "Warning: %s\n", w)
			}
			if len(nvRes.Restored) > 0 {
				fmt.Fprintf(stdout, "Restored %d host library file(s).\n", len(nvRes.Restored))
			}
		}
		if snap.KernelRelease != "" {
			if hmRes, hmErr := driver.PruneHostModules(ctx, h, snap.KernelRelease, plan.Config, true); hmErr == nil {
				removedHostMods = append(removedHostMods, hmRes.Removed...)
				for _, w := range hmRes.Warnings {
					fmt.Fprintf(stdout, "Warning: %s\n", w)
				}
				if len(hmRes.Removed) > 0 {
					fmt.Fprintf(stdout, "Removed %d unneeded host-only kernel module(s).\n", len(hmRes.Removed))
				}
			} else {
				fmt.Fprintf(stdout, "Warning: host module prune warning: %v\n", hmErr)
			}
		}
		if rc := syncLibCUDACrossP2P(ctx, h, plan.Config, skipPreferredLibVer, stdout, stderr); rc != ExitOK {
			return rc
		}
		if plan.Config.GuestTools {
			if plan.Bundle != nil {
				extractDir := hostPath(h, filepath.Join(config.StateDir, "nvidia"))
				if plan.Bundle.LinuxGuest.Name != "" {
					extractedLinuxRun = filepath.Join(extractDir, plan.Bundle.LinuxGuest.BaseName())
					if err := bundle.ExtractMember(h, plan.Bundle, bundle.PartLinuxGuest, extractedLinuxRun); err != nil {
						fmt.Fprintf(stderr, "geforce-sriov setup: extract Linux guest driver failed: %v\n", err)
						return ExitFail
					}
					_ = h.Chmod(extractedLinuxRun, 0o755)
					linuxGuestVer = plan.Bundle.LinuxGuest.Version
				}
				if plan.Bundle.WindowsGuest.Name != "" {
					extractedWinExe = filepath.Join(extractDir, plan.Bundle.WindowsGuest.BaseName())
					if err := bundle.ExtractMember(h, plan.Bundle, bundle.PartWindowsGuest, extractedWinExe); err != nil {
						fmt.Fprintf(stderr, "geforce-sriov setup: extract Windows guest driver failed: %v\n", err)
						return ExitFail
					}
				}
			}
			isoLoc = tryBuildGuestISO(ctx, h, snap, plan, srcRoot, extractedLinuxRun, linuxGuestVer, extractedWinExe, stdout)
		}
	}

	// 3b. Extract, download (when --download=on), or hint ARI booter firmware for Ada/Ampere.
	// Explicit --booter-source was already validated and extracted in Step 0 before config/unit writes.
	if strings.TrimSpace(plan.BooterSource) == "" {
		if err := ensureBooterFirmware(ctx, h, snap, plan, nvkmsPath, stdout, rt); err != nil {
			fmt.Fprintf(stderr, "geforce-sriov setup: %v\n", err)
			return ExitFail
		}
	}

	// 3c. Omit NVIDIA modules from early-KMS initramfs configs and refresh initramfs
	//     when early-KMS or modprobe settings changed so nvidia.ko never loads before
	//     PCI/SR-IOV activation on reboot (CF-23 / S6-C1, S6-M1).
	if !sys.IsUnraid(h) {
		ensureInitramfsOmitAndRefresh(h, snap, modprobeChanged, stdout)
	}

	// 4. Determine whether a reboot is needed before activating.
	rebootNeeded, rebootReason := checkRebootNeededForSetup(h, plan.Config, snap.ExistingCfg, snap.ExistingConfig, snap.CardsByBDF, lpPlan, prepRes, modprobeChanged, removedHostMods, initNV)
	if rebootNeeded {
		// Best-effort scaled type table generation if stock XML is present and nvidia is loaded.
		if _, err := h.Stat(hostPath(h, config.StockVGPUConfigXML)); err == nil {
			_, _ = driver.GenerateTypeTable(ctx, h, plan.Config, driverCards, targetDriverVer)
		}
		if sys.IsUnraid(h) {
			syncUnraidFlashAfterApply(ctx, h, binDir, snap.KernelRelease, stdout)
		}

		fmt.Fprintln(stdout)
		fmt.Fprintf(stdout, "Reboot required before activation: %s\n", rebootReason)
		// UX5: ALWAYS print closing warnings (including pve-nvidia-sriov@ warning!) and next steps on reboot exit.
		printClosing(stdout, snap, plan, isoLoc, true)
		return ExitOK
	}

	// 5. Release RunLock before activating in-process (activate.Run acquires RunLock itself).
	releaseLock()
	actOpts := activate.Options{
		Force:    plan.Force,
		Stage:    activate.StageFull,
		StopDM:   plan.StopDM,
		Out:      stdout,
		ErrOut:   stderr,
		BinDir:   binDir,
		HookPath: hookPath,
	}
	if _, err := h.Stat(hostPath(h, config.StockVGPUConfigXML)); err == nil {
		actOpts.GenerateTypeTable = buildImmediateGenerateTypeTable(h, plan.Config, driverCards, targetDriverVer)
	}

	if err := activate.Run(ctx, h, plan.Config, actOpts); err != nil {
		var exitErr *activate.ExitError
		if errors.As(err, &exitErr) {
			fmt.Fprintf(stderr, "geforce-sriov setup: %v\n", exitErr)
			return exitErr.Code
		}
		fmt.Fprintf(stderr, "geforce-sriov setup: activation failed: %v\n", err)
		return ExitFail
	}

	if sys.IsUnraid(h) {
		syncUnraidFlashAfterApply(ctx, h, binDir, snap.KernelRelease, stdout)
	}

	fmt.Fprintln(stdout)
	fmt.Fprintln(stdout, "Setup complete: SR-IOV vGPU is active.")
	printClosing(stdout, snap, plan, isoLoc, false)
	return ExitOK
}

func runDryPlan(ctx context.Context, h sys.Host, snap HostSnapshot, plan *SetupPlan, stdout, stderr io.Writer, binDir string) int {
	if explicitSource := strings.TrimSpace(plan.BooterSource); explicitSource != "" {
		if _, err := h.Stat(explicitSource); err != nil {
			fmt.Fprintf(stderr, "geforce-sriov setup: --booter-source %s cannot be read: %v\n", explicitSource, err)
			return ExitFail
		}
		fmt.Fprintf(stdout, "[dry-run] Would extract ARI booter firmware from %s.\n", explicitSource)
	}
	fmt.Fprintln(stdout, "[dry-run] No files or host state will be modified.")
	if snap.ExistingConfig {
		fmt.Fprintf(stdout, "[dry-run] Would back up existing %s to %s.bak (if changed) and write updated config.\n",
			config.DefaultConfigPath, config.DefaultConfigPath)
	} else {
		fmt.Fprintf(stdout, "[dry-run] Would write %s.\n", config.DefaultConfigPath)
	}
	if sys.HasSystemd(h) {
		fmt.Fprintf(stdout, "[dry-run] Would install and enable systemd units in %s (binary dir %s).\n", systemdDir, binDir)
	} else {
		fmt.Fprintf(stdout, "[dry-run] Would install %s and %s (binary dir %s).\n", unraid.RCScriptPath, config.VGPUDLaunchEnvPath, binDir)
		if sys.IsUnraid(h) {
			fmt.Fprintf(stdout, "[dry-run] Would sync Unraid USB flash persistence under %s and update %s.\n", unraid.FlashPluginDir, unraid.GoScriptPath)
		}
	}
	if fi, err := h.Stat(hostPath(h, "/etc/libvirt")); err == nil && fi.IsDir() {
		fmt.Fprintln(stdout, "[dry-run] Would install managed libvirt QEMU prepare hook under /etc/libvirt/hooks (preserving any custom user hook).")
	}

	if !plan.SkipDriver {
		hostVer := snap.InstalledDriver
		linuxVer := ""
		if plan.Bundle != nil {
			hostVer = plan.Bundle.Host.Version
			linuxVer = plan.Bundle.LinuxGuest.Version
			fmt.Fprintf(stdout, "[dry-run] Would prepare host driver %s from bundle %s.\n", hostVer, plan.Bundle.Path)
		} else if hostVer != "" {
			fmt.Fprintf(stdout, "[dry-run] Would prepare installed host driver %s.\n", hostVer)
		}
		if plan.Config.KeepBootDisplay() && hostVer != "" {
			if plan.NVKMSSource != "" {
				fmt.Fprintf(stdout, "[dry-run] Would use local NVKMS source %s.\n", plan.NVKMSSource)
			} else if keptPath, ok := bundle.HasKeptNVKMS(h, devices.VersionMajor(hostVer)); ok {
				fmt.Fprintf(stdout, "[dry-run] Would reuse kept major-matched NVKMS source %s.\n", keptPath)
			} else if urlStr, err := bundle.ResolveNVKMSURL(hostVer, linuxVer); err == nil {
				hasGuest := plan.Bundle != nil
				if !hasGuest {
					if p, _ := driver.DiscoverLinuxGuestRun(h, devices.VersionMajor(hostVer)); p != "" {
						hasGuest = true
					}
				}
				if plan.Download {
					fmt.Fprintf(stdout, "[dry-run] Would resolve major-matched NVKMS source from %s (falling back to Linux guest package if unavailable).\n", urlStr)
				} else if hasGuest {
					fmt.Fprintln(stdout, "[dry-run] Download is off; would use nvidia-modeset and nvidia-drm from the Linux guest driver package.")
				} else {
					fmt.Fprintf(stderr, "[dry-run] Would require --nvkms-source or --bundle (download is off; matching URL: %s).\n", urlStr)
					return ExitRefused
				}
			}
		}
	} else {
		fmt.Fprintln(stdout, "[dry-run] Driver preparation skipped (--skip-driver); would sync /etc/modprobe.d.")
	}

	if regContent, regWarns := driver.PreviewRegistryModprobe(h, plan.Config, toDriverCards(snap, plan.Config)...); regContent != "" || len(regWarns) > 0 {
		for _, ln := range strings.Split(strings.TrimSpace(regContent), "\n") {
			ln = strings.TrimSpace(ln)
			if ln != "" {
				fmt.Fprintf(stdout, "[dry-run] Would write %s: %s\n", driver.ModprobeRegistryPath, ln)
			}
		}
		for _, w := range regWarns {
			fmt.Fprintf(stdout, "[dry-run] Warning: %s\n", w)
		}
	}

	if len(plan.Config.BDFs) >= 2 && plan.Config.P2PMode() == config.P2PCross {
		fmt.Fprintln(stdout, "[dry-run] Would patch host libcuda.so.* for cross-generation P2P (with verified backup).")
	} else if driver.HasActiveLibCUDACrossP2PBackup(h, "") {
		fmt.Fprintln(stdout, "[dry-run] Would revert active host libcuda.so.* cross-generation P2P patch from backup.")
	}

	if plan.Config.GuestTools {
		storageOverride := ""
		if snap.Hypervisor == vm.HypervisorProxmox {
			storageOverride = plan.Config.GuestToolsStorage
		}
		if loc, err := vm.LocateGuestISO(ctx, h, plan.Config, storageOverride); err == nil {
			if shouldPreserveExistingGuestISO(h, plan, loc.Path) {
				fmt.Fprintf(stdout, "[dry-run] Would keep existing guest-tools ISO at %s (--skip-driver without --bundle).\n", loc.Path)
			} else {
				fmt.Fprintf(stdout, "[dry-run] Would build combined guest-tools ISO at %s.\n", loc.Path)
			}
		}
	}
	fmt.Fprintln(stdout, "[dry-run] Would activate SR-IOV VFs (or prompt for reboot if nvidia is already loaded).")
	printClosing(stdout, snap, plan, nil, false)
	return ExitOK
}

// writeConfigWithBackup writes /etc/geforce-sriov/config atomically.
// D192 / Bloat #3: never refuses on hand-edited configs; saves .bak before overwriting.
func writeConfigWithBackup(h sys.Host, snap HostSnapshot, cfg config.Config, stdout io.Writer) error {
	formatted, err := config.Format(cfg)
	if err != nil {
		return err
	}
	cfgPath := hostPath(h, config.DefaultConfigPath)
	if err := h.MkdirAll(filepath.Dir(cfgPath), 0o755); err != nil {
		return fmt.Errorf("create %s: %w", filepath.Dir(cfgPath), err)
	}

	if snap.ExistingConfig && !bytes.Equal(snap.ExistingCfgRaw, formatted) {
		bakPath := cfgPath + ".bak"
		if err := h.AtomicWriteFile(bakPath, snap.ExistingCfgRaw, 0o644); err != nil {
			return fmt.Errorf("write backup %s: %w", bakPath, err)
		}
		fmt.Fprintf(stdout, "Saved previous config to %s.bak.\n", config.DefaultConfigPath)
	}

	if err := h.AtomicWriteFile(cfgPath, formatted, 0o644); err != nil {
		return fmt.Errorf("write %s: %w", cfgPath, err)
	}
	fmt.Fprintf(stdout, "Wrote %s.\n", config.DefaultConfigPath)
	return nil
}

// installSystemdUnits renders and installs all embedded systemd units and drop-ins,
// reloads systemd, and enables boot activation units.
func installSystemdUnits(ctx context.Context, h sys.Host, snap HostSnapshot, cfg config.Config, lpPlan activate.LivepatchPlan, binDir, hookPath string, stdout io.Writer) error {
	startTimeout := 900
	if calc := 300 + len(cfg.BDFs)*180; calc > startTimeout {
		startTimeout = calc
	}
	repl := strings.NewReplacer(
		"@VERSION@", devices.Version,
		"@BINDIR@", binDir,
		"@HOOK@", hookPath,
		"@STATE@", config.StateDir,
		"@START_TIMEOUT@", strconv.Itoa(startTimeout),
	)

	installTemplate := func(tmplPath, destLogical string) error {
		raw, err := geforcesriov.SystemdUnits.ReadFile(tmplPath)
		if err != nil {
			return fmt.Errorf("read embedded template %s: %w", tmplPath, err)
		}
		rendered := []byte(repl.Replace(string(raw)))
		destFull := hostPath(h, destLogical)
		if err := h.MkdirAll(filepath.Dir(destFull), 0o755); err != nil {
			return fmt.Errorf("create dir for %s: %w", destLogical, err)
		}
		if err := h.AtomicWriteFile(destFull, rendered, 0o644); err != nil {
			return fmt.Errorf("write %s: %w", destLogical, err)
		}
		return nil
	}

	removeIfPresent := func(destLogical string) {
		destFull := hostPath(h, destLogical)
		if _, err := h.Lstat(destFull); err == nil {
			_ = h.Remove(destFull)
		}
	}

	// Core boot units.
	coreUnits := []struct {
		tmpl string
		dest string
	}{
		{"systemd/geforce-sriov-livepatch.service.in", systemdDir + "/geforce-sriov-livepatch.service"},
		{"systemd/geforce-sriov-activate.service.in", systemdDir + "/geforce-sriov-activate.service"},
		{"systemd/geforce-sriov-activate-finish.service.in", systemdDir + "/geforce-sriov-activate-finish.service"},
	}
	for _, u := range coreUnits {
		if err := installTemplate(u.tmpl, u.dest); err != nil {
			return err
		}
	}

	// Retype/capkeeper units only when explicit VF types are configured
	// (type=<id> or vf_types.<bdf>=...). Per-PF default vgpu_params are
	// applied directly by nvidia-vgpu-vfio.ko at VF creation for type=auto cards.
	if cfg.HasAnyExplicitVFTypes() {
		if err := installTemplate("systemd/geforce-sriov-retype.path.in", systemdDir+"/geforce-sriov-retype.path"); err != nil {
			return err
		}
		if err := installTemplate("systemd/geforce-sriov-retype.service.in", systemdDir+"/geforce-sriov-retype.service"); err != nil {
			return err
		}
	} else {
		_, _ = h.Run(ctx, "systemctl", "stop", "geforce-sriov-retype.path")
		removeIfPresent(systemdDir + "/geforce-sriov-retype.path")
		removeIfPresent(systemdDir + "/geforce-sriov-retype.service")
	}

	// Display-manager drop-in when host display on boot GPU is enabled:
	// install for display-manager.service AND every enabled non-alias greeter/DM unit
	// (greetd, ly, cosmic-greeter, lemurs, sddm, gdm, gdm3, lightdm) per CF-12.
	dmDropIn := systemdDir + "/display-manager.service.d/geforce-sriov.conf"
	if cfg.KeepBootDisplay() {
		if err := installTemplate("systemd/geforce-sriov-display-manager.conf.in", dmDropIn); err != nil {
			return err
		}
		for _, unit := range nonAliasDisplayManagerUnits {
			if isDMUnitEnabled(ctx, h, unit) {
				unitDropIn := systemdDir + "/" + unit + ".d/geforce-sriov.conf"
				if err := installTemplate("systemd/geforce-sriov-display-manager.conf.in", unitDropIn); err != nil {
					return err
				}
			}
		}
	} else {
		removeIfPresent(dmDropIn)
		for _, unit := range nonAliasDisplayManagerUnits {
			removeIfPresent(systemdDir + "/" + unit + ".d/geforce-sriov.conf")
		}
	}

	// VM autostart check drop-ins for Proxmox / libvirt.
	if snap.Hypervisor == vm.HypervisorProxmox {
		if err := installTemplate("systemd/geforce-sriov-vm-autostart.conf.in", systemdDir+"/pve-guests.service.d/geforce-sriov.conf"); err != nil {
			return err
		}
	}
	if snap.Hypervisor == vm.HypervisorLibvirt {
		if err := installTemplate("systemd/geforce-sriov-vm-autostart.conf.in", systemdDir+"/libvirt-guests.service.d/geforce-sriov.conf"); err != nil {
			return err
		}
	}

	// nvidia-vgpud drop-in: always installed when GPUs are selected; LD_PRELOAD is
	// required whenever any card needs PCI device-ID spoofing OR scaled
	// vgpuConfig.xml synthetic subsystemId rewriting (all selected GPUs, including
	// native target PCI IDs such as RTX A6000 0x2230, RTX 6000 Ada 0x26b1, and
	// RTX PRO 6000 Blackwell 0x2bb5).
	needHook := lpPlan.AnyIdentity || len(cfg.BDFs) > 0
	if err := activate.InstallVGPUDDropIn(ctx, h, len(cfg.BDFs) > 0, needHook, activate.Options{
		BinDir:   binDir,
		HookPath: hookPath,
		Out:      stdout,
	}); err != nil {
		return err
	}

	// Remove any legacy multi-user.target.wants symlink from earlier 0.6.x installs
	// before re-enabling geforce-sriov-activate.service under sysinit.target.
	removeIfPresent(systemdDir + "/multi-user.target.wants/geforce-sriov-activate.service")

	if res, err := h.Run(ctx, "systemctl", "daemon-reload"); err != nil || res.ExitCode != 0 {
		return fmt.Errorf("systemctl daemon-reload failed: %v (%s)", err, strings.TrimSpace(res.Stderr))
	}

	enableUnits := []string{"geforce-sriov-activate.service"}
	if lpPlan.AnyLivepatch {
		enableUnits = append([]string{"geforce-sriov-livepatch.service"}, enableUnits...)
	} else {
		_, _ = h.Run(ctx, "systemctl", "disable", "geforce-sriov-livepatch.service")
	}
	for _, unit := range enableUnits {
		if res, err := h.Run(ctx, "systemctl", "reenable", unit); err != nil || res.ExitCode != 0 {
			return fmt.Errorf("systemctl reenable %s failed: %v (%s)", unit, err, strings.TrimSpace(res.Stderr))
		}
	}

	fmt.Fprintf(stdout, "Installed and enabled systemd units (%s).\n", strings.Join(enableUnits, ", "))
	if cfg.HasAnyExplicitVFTypes() {
		fmt.Fprintln(stdout, "Installed static watch unit geforce-sriov-retype.path (started by activation).")
	}
	return nil
}

func installNonSystemdInit(ctx context.Context, h sys.Host, cfg config.Config, lpPlan activate.LivepatchPlan, binDir, hookPath string, stdout io.Writer) error {
	needHook := lpPlan.AnyIdentity || len(cfg.BDFs) > 0
	if err := activate.InstallVGPUDDropIn(ctx, h, len(cfg.BDFs) > 0, needHook, activate.Options{
		BinDir:   binDir,
		HookPath: hookPath,
		Out:      stdout,
	}); err != nil {
		return err
	}
	if _, err := unraid.InstallRCScript(h, binDir); err != nil {
		return err
	}
	fmt.Fprintf(stdout, "Installed %s.\n", unraid.RCScriptPath)
	if sys.IsUnraid(h) {
		if _, err := unraid.InstallEmhttpStartedHook(h, binDir); err != nil {
			return err
		}
	}
	return nil
}

func syncUnraidFlashAfterApply(ctx context.Context, h sys.Host, binDir, kver string, stdout io.Writer) {
	if fi, err := h.Stat(hostPath(h, "/boot/config")); err != nil || !fi.IsDir() {
		return
	}
	res, err := unraid.Sync(ctx, h, unraid.SyncOptions{
		Kernel: kver,
		BinDir: binDir,
		Out:    stdout,
	})
	if err != nil {
		fmt.Fprintf(stdout, "Warning: Unraid flash sync failed: %v\n", err)
		return
	}
	if res.BundleWritten {
		fmt.Fprintf(stdout, "Synced Unraid flash bundle %s (%d files).\n", res.BundlePath, res.FileCount)
	} else {
		fmt.Fprintf(stdout, "Unraid flash persistence is up to date (%s).\n", res.BundlePath)
	}
}

// isUnraidEtcLibvirtMounted reports whether /etc/libvirt exists and is backed
// by a mounted non-rootfs/non-tmpfs filesystem in /proc/mounts (matching
// internal/unraid/rc.go's isEtcLibvirtMounted for Unraid's libvirt.img mount).
func isUnraidEtcLibvirtMounted(h sys.Host) (mounted bool, checkedMounts bool) {
	etcLibvirt := hostPath(h, "/etc/libvirt")
	fi, err := h.Stat(etcLibvirt)
	if err != nil || !fi.IsDir() {
		return false, false
	}
	raw, err := h.ReadFile(h.ProcPath("mounts"))
	if err != nil {
		if _, isFake := h.(*sys.FakeHost); isFake {
			return true, false
		}
		return false, false
	}
	for _, line := range strings.Split(string(raw), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 3 {
			continue
		}
		if fields[1] == "/etc/libvirt" && fields[2] != "rootfs" && fields[2] != "tmpfs" {
			return true, true
		}
	}
	return false, true
}

// installLibvirtQEMUHook installs a managed libvirt QEMU prepare hook when /etc/libvirt
// is present so libvirt domains with <geforce-sriov:vgpu> metadata have their VF types
// applied automatically before QEMU starts. Never clobbers an existing custom user hook.
// On Unraid, verifies /etc/libvirt is backed by a mounted filesystem (not unmounted
// rootfs/tmpfs) before writing so setup never writes into tmpfs before array start.
func installLibvirtQEMUHook(h sys.Host, binDir string, stdout io.Writer) error {
	if sys.IsUnraid(h) {
		mounted, checkedMounts := isUnraidEtcLibvirtMounted(h)
		if !mounted {
			if checkedMounts {
				fmt.Fprintln(stdout, "Note: /etc/libvirt is not mounted yet (rootfs/tmpfs); skipping libvirt hook install; the emhttp started hook will install it once the array mounts libvirt.img.")
			}
			return nil
		}
		return unraid.InstallLibvirtHook(h, binDir, stdout)
	}
	etcLibvirt := hostPath(h, "/etc/libvirt")
	fi, err := h.Stat(etcLibvirt)
	if err != nil || !fi.IsDir() {
		return nil
	}

	content := []byte(vm.RenderLibvirtQEMUHook(binDir))
	binPath := filepath.Join(binDir, "geforce-sriov")
	if strings.TrimSpace(binDir) == "" {
		binPath = "/usr/local/bin/geforce-sriov"
	}

	dropInDir := hostPath(h, vm.LibvirtHookDropInDir)
	if dfi, err := h.Stat(dropInDir); err == nil && dfi.IsDir() {
		dest := hostPath(h, vm.LibvirtHookDropIn)
		if err := h.AtomicWriteFile(dest, content, 0o755); err != nil {
			return fmt.Errorf("write %s: %w", vm.LibvirtHookDropIn, err)
		}
		_ = h.Chmod(dest, 0o755)
		labelLibvirtHookForSELinux(h, dest, stdout)
		installAppArmorLibvirtLocal(h, binDir, stdout)
		fmt.Fprintf(stdout, "Installed libvirt QEMU prepare hook at %s.\n", vm.LibvirtHookDropIn)
		return nil
	}

	mainHook := hostPath(h, vm.LibvirtHookMainPath)
	if existing, err := h.ReadFile(mainHook); err == nil {
		if !strings.Contains(string(existing), vm.LibvirtHookMarker) {
			fmt.Fprintf(stdout, "Note: custom %s exists and was not modified; add: [ \"$2\" = \"prepare\" ] && [ \"$3\" = \"begin\" ] && %s vm prepare-libvirt \"$1\"\n",
				vm.LibvirtHookMainPath, binPath)
			installAppArmorLibvirtLocal(h, binDir, stdout)
			return nil
		}
		if err := h.AtomicWriteFile(mainHook, content, 0o755); err != nil {
			return fmt.Errorf("update %s: %w", vm.LibvirtHookMainPath, err)
		}
		_ = h.Chmod(mainHook, 0o755)
		labelLibvirtHookForSELinux(h, mainHook, stdout)
		installAppArmorLibvirtLocal(h, binDir, stdout)
		fmt.Fprintf(stdout, "Updated libvirt QEMU prepare hook at %s.\n", vm.LibvirtHookMainPath)
		return nil
	}

	if err := h.MkdirAll(filepath.Dir(mainHook), 0o755); err != nil {
		return fmt.Errorf("create %s: %w", filepath.Dir(vm.LibvirtHookMainPath), err)
	}
	if err := h.AtomicWriteFile(mainHook, content, 0o755); err != nil {
		return fmt.Errorf("write %s: %w", vm.LibvirtHookMainPath, err)
	}
	_ = h.Chmod(mainHook, 0o755)
	labelLibvirtHookForSELinux(h, mainHook, stdout)
	installAppArmorLibvirtLocal(h, binDir, stdout)
	fmt.Fprintf(stdout, "Installed libvirt QEMU prepare hook at %s.\n", vm.LibvirtHookMainPath)
	return nil
}

// installAppArmorLibvirtLocal installs or updates the managed # BEGIN geforce-sriov ..
// # END geforce-sriov local AppArmor drop-ins for monolithic libvirtd
// (/etc/apparmor.d/local/usr.sbin.libvirtd) and modular virtqemud
// (/etc/apparmor.d/local/usr.sbin.virtqemud) whenever their matching profiles
// exist, and reloads them via apparmor_parser -r only when AppArmor is active
// in the running kernel.
func installAppArmorLibvirtLocal(h sys.Host, binDir string, stdout io.Writer) {
	block := vm.RenderAppArmorLibvirtLocalBlock(binDir)
	aaActive := vm.IsAppArmorActive(h)
	_, hasParser := h.LookPath("apparmor_parser")
	for _, target := range vm.AppArmorLibvirtTargets {
		profilePath := hostPath(h, target.ProfilePath)
		if _, err := h.Stat(profilePath); err != nil {
			continue
		}
		localPath := hostPath(h, target.LocalPath)
		existingBytes, _ := h.ReadFile(localPath)
		updated, changed := vm.UpsertAppArmorManagedBlock(string(existingBytes), block)
		if changed {
			if err := h.MkdirAll(filepath.Dir(localPath), 0o755); err != nil {
				if stdout != nil {
					fmt.Fprintf(stdout, "Warning: could not create %s for %s AppArmor drop-in: %v\n", filepath.Dir(target.LocalPath), target.Name, err)
				}
				continue
			}
			if err := h.AtomicWriteFile(localPath, []byte(updated), 0o644); err != nil {
				if stdout != nil {
					fmt.Fprintf(stdout, "Warning: could not write %s: %v\n", target.LocalPath, err)
				}
				continue
			}
			if stdout != nil {
				fmt.Fprintf(stdout, "Updated AppArmor local rules in %s.\n", target.LocalPath)
			}
		}
		if aaActive && hasParser == nil {
			if res, runErr := h.Run(context.Background(), "apparmor_parser", "-r", target.ProfilePath); runErr != nil || res.ExitCode != 0 {
				if stdout != nil {
					detail := strings.TrimSpace(res.Stderr)
					if detail == "" && runErr != nil {
						detail = runErr.Error()
					}
					fmt.Fprintf(stdout, "Warning: apparmor_parser -r %s failed (%s); reload AppArmor manually if libvirt hook execution is denied.\n", target.ProfilePath, detail)
				}
			}
		}
	}
}

// labelLibvirtHookForSELinux labels an installed libvirt QEMU hook script with
// SELinux type bin_t so confined virtqemud_t can execute it without AVC denials
// on SELinux Enforcing hosts (Fedora, RHEL, Rocky, AlmaLinux).
// Prefers persistent semanage fcontext + restorecon so policy updates do not
// revert the label, falling back to chcon -t bin_t when semanage is unavailable.
// Silent no-op when SELinux is absent; warns only if SELinux is enforcing and
// labeling fails.
func labelLibvirtHookForSELinux(h sys.Host, path string, stdout io.Writer) {
	enforce, err := sys.ReadTrimmed(h, h.SysfsPath("fs", "selinux", "enforce"))
	if err != nil {
		return
	}
	enforcing := enforce == "1"
	ctx := context.Background()

	// Prefer persistent semanage fcontext (-a, or -m fallback) + restorecon.
	// Only run restorecon when semanage actually registered/updated the rule;
	// otherwise restorecon -F would reset the file to the default wrong context
	// and mask the semanage failure.
	if _, smErr := h.LookPath("semanage"); smErr == nil {
		if _, rcErr := h.LookPath("restorecon"); rcErr == nil {
			fctxPattern := regexp.QuoteMeta(path)
			res, runErr := h.Run(ctx, "semanage", "fcontext", "-a", "-t", "bin_t", fctxPattern)
			semanageOK := runErr == nil && res.ExitCode == 0
			if !semanageOK {
				mres, merr := h.Run(ctx, "semanage", "fcontext", "-m", "-t", "bin_t", fctxPattern)
				semanageOK = merr == nil && mres.ExitCode == 0
			}
			if semanageOK {
				if rres, rerr := h.Run(ctx, "restorecon", "-F", path); rerr == nil && rres.ExitCode == 0 {
					return
				}
			}
		}
	}

	if _, lpErr := h.LookPath("chcon"); lpErr != nil {
		if enforcing && stdout != nil {
			fmt.Fprintf(stdout, "Warning: SELinux is enforcing and chcon was not found; run 'chcon -t bin_t %s' so virtqemud can execute the libvirt hook.\n", path)
		}
		return
	}
	res, runErr := h.Run(ctx, "chcon", "-t", "bin_t", path)
	if enforcing && (runErr != nil || res.ExitCode != 0) && stdout != nil {
		detail := strings.TrimSpace(res.Stderr)
		if detail == "" && runErr != nil {
			detail = runErr.Error()
		}
		if detail == "" {
			detail = fmt.Sprintf("exit %d", res.ExitCode)
		}
		fmt.Fprintf(stdout, "Warning: failed to set SELinux bin_t context on %s (%s); run 'chcon -t bin_t %s' if virtqemud denies hook execution.\n", path, detail, path)
	}
}

// resolveNVKMSSource resolves a major-matched open-gpu-kernel-modules source (B1-safe).
// Never reuses a kept tarball from a different major and never falls back to rows[0].
// When open-gpu-kernel-modules is unavailable (e.g. R620 or --download=off) and a
// Linux guest driver package is available, falls back cleanly to using the guest
// package's matching nvidia-modeset and nvidia-drm modules directly.
func resolveNVKMSSource(ctx context.Context, h sys.Host, plan *SetupPlan, hostVer, linuxGuestVer string, hasLinuxGuest bool, stdout, stderr io.Writer, dlOpts bundle.DownloadOptions) (path string, ver string, exitCode int) {
	if hostVer == "" {
		return "", "", ExitOK
	}
	targetMajor := devices.VersionMajor(hostVer)
	wantVer, err := bundle.ResolveNVKMSVersion(hostVer, linuxGuestVer)
	if err != nil {
		fmt.Fprintf(stderr, "geforce-sriov setup: %v\n", err)
		return "", "", ExitRefused
	}

	if plan.NVKMSSource != "" {
		if _, statErr := h.Stat(plan.NVKMSSource); statErr != nil {
			fmt.Fprintf(stderr, "geforce-sriov setup: --nvkms-source %s cannot be read: %v\n", plan.NVKMSSource, statErr)
			return "", "", ExitRefused
		}
		return plan.NVKMSSource, wantVer, ExitOK
	}

	// B1 invariant: HasKeptNVKMS ignores any kept source whose major != targetMajor.
	if keptPath, ok := bundle.HasKeptNVKMS(h, targetMajor); ok {
		kept, _ := bundle.ReadKeptInputs(h, "")
		fmt.Fprintf(stdout, "Reusing kept open-gpu-kernel-modules %s (%s).\n", kept.NVKMSVersion, keptPath)
		return keptPath, kept.NVKMSVersion, ExitOK
	}

	wantURL, err := bundle.ResolveNVKMSURL(hostVer, linuxGuestVer)
	if err != nil {
		fmt.Fprintf(stderr, "geforce-sriov setup: %v\n", err)
		return "", "", ExitRefused
	}

	if !plan.Download {
		if hasLinuxGuest {
			fmt.Fprintln(stdout, "Download is off; using matching nvidia-modeset and nvidia-drm from the Linux guest driver package.")
			return "", "", ExitOK
		}
		fmt.Fprintf(stderr, "Host display requires open-gpu-kernel-modules %s or a Linux guest driver bundle, but --download=off is set.\n", wantVer)
		fmt.Fprintf(stderr, "Download it from %s and re-run with --nvkms-source PATH, or pass --bundle PATH.\n", wantURL)
		return "", "", ExitRefused
	}

	destPath := hostPath(h, filepath.Join(config.InputsDir, "open-gpu-kernel-modules-"+wantVer+".tar.gz"))
	fmt.Fprintf(stdout, "Downloading open-gpu-kernel-modules %s (%s)...\n", wantVer, wantURL)
	_, gotVer, err := bundle.DownloadNVKMS(ctx, h, hostVer, linuxGuestVer, destPath, dlOpts)
	if err != nil {
		if hasLinuxGuest {
			fmt.Fprintf(stdout, "Note: open-gpu-kernel-modules %s is not available (%v); using matching nvidia-modeset and nvidia-drm from the Linux guest driver package.\n", wantVer, err)
			return "", "", ExitOK
		}
		fmt.Fprintf(stderr, "geforce-sriov setup: download NVKMS source failed: %v\n", err)
		return "", "", ExitFail
	}

	kept, _ := bundle.ReadKeptInputs(h, "")
	kept.NVKMSPath = destPath
	kept.NVKMSVersion = gotVer
	_ = bundle.WriteKeptInputs(h, "", kept)

	return destPath, gotVer, ExitOK
}

// shouldPreserveExistingGuestISO reports whether setup should keep an existing
// guest-tools ISO untouched rather than overwriting a combined driver+tools ISO
// with a driverless base ISO when --skip-driver is passed without --bundle.
func shouldPreserveExistingGuestISO(h sys.Host, plan *SetupPlan, isoPath string) bool {
	if !plan.SkipDriver || plan.Bundle != nil || plan.BundlePath != "" {
		return false
	}
	fi, err := h.Stat(isoPath)
	return err == nil && !fi.IsDir() && fi.Size() > 0
}

func tryBuildGuestISO(ctx context.Context, h sys.Host, snap HostSnapshot, plan *SetupPlan, srcRoot, linuxRun, linuxVer, winExe string, stdout io.Writer) *vm.GuestISOLocation {
	storageOverride := ""
	if snap.Hypervisor == vm.HypervisorProxmox {
		storageOverride = plan.Config.GuestToolsStorage
	}

	if plan.SkipDriver && plan.Bundle == nil && plan.BundlePath == "" {
		if loc, err := vm.LocateGuestISO(ctx, h, plan.Config, storageOverride); err == nil && shouldPreserveExistingGuestISO(h, plan, loc.Path) {
			fmt.Fprintf(stdout, "Kept existing guest-tools ISO at %s (--skip-driver without --bundle).\n", loc.Path)
			return &loc
		}
	}

	gtDir := ""
	if srcRoot != "" {
		cand := filepath.Join(srcRoot, "guest-tools")
		if fi, err := h.Stat(cand); err == nil && fi.IsDir() {
			gtDir = cand
		}
	}
	if gtDir == "" {
		gtDir = vm.FindGuestToolsDir(h)
	}
	if gtDir == "" {
		return nil
	}

	opts := vm.BuildISOOpts{
		GuestToolsDir: gtDir,
		Storage:       storageOverride,
	}
	if linuxRun != "" {
		opts.LinuxDriver = &vm.GuestDriverFile{Path: linuxRun, Version: linuxVer}
	}
	if winExe != "" {
		ver := ""
		if plan.Bundle != nil {
			ver = plan.Bundle.WindowsGuest.Version
		}
		opts.WindowsDriver = &vm.GuestDriverFile{Path: winExe, Version: ver}
	}

	res, err := vm.BuildGuestISO(ctx, h, plan.Config, opts)
	if err != nil {
		if prebuilt := vm.FindPrebuiltGuestISO(h); prebuilt != "" {
			if loc, lerr := vm.LocateGuestISO(ctx, h, plan.Config, storageOverride); lerr == nil {
				canStage := !sys.IsUnraid(h)
				if !canStage {
					if fi, serr := h.Stat(filepath.Dir(loc.Path)); serr == nil && fi.IsDir() {
						canStage = true
					}
				}
				if canStage {
					if pres, perr := vm.InstallPrebuiltGuestISO(h, prebuilt, loc); perr == nil {
						fmt.Fprintf(stdout, "Installed prebuilt guest-tools ISO (tools only) at %s.\n", pres.Location.Path)
						return &pres.Location
					}
				}
			}
		}
		fmt.Fprintf(stdout, "Warning: skipped guest-tools ISO build: %v\n", err)
		return nil
	}
	if res.Tool == "prebuilt" {
		fmt.Fprintf(stdout, "Installed prebuilt guest-tools ISO at %s.\n", res.Location.Path)
	} else {
		fmt.Fprintf(stdout, "Built combined guest-tools ISO at %s.\n", res.Location.Path)
	}
	return &res.Location
}

// initialNvidiaState records whether nvidia.ko was loaded (and its version)
// when setup began, before driver.Prepare() may invoke nvidia-installer.
type initialNvidiaState struct {
	Loaded  bool
	Version string
}

func snapshotInitialNvidiaState(h sys.Host) initialNvidiaState {
	if !isModuleLoaded(h, "nvidia") {
		return initialNvidiaState{}
	}
	return initialNvidiaState{
		Loaded:  true,
		Version: readLoadedNvidiaVersion(h),
	}
}

func readLoadedNvidiaVersion(h sys.Host) string {
	if v, err := sys.ReadTrimmed(h, h.SysfsPath("module", "nvidia", "version")); err == nil && v != "" {
		return v
	}
	if raw, err := h.ReadFile(h.ProcPath("driver", "nvidia", "version")); err == nil {
		for _, line := range strings.Split(string(raw), "\n") {
			if idx := strings.Index(line, "Kernel Module"); idx >= 0 {
				fields := strings.Fields(line[idx+len("Kernel Module"):])
				if len(fields) > 0 && devices.VersionMajor(fields[0]) > 0 {
					return fields[0]
				}
			}
		}
	}
	return ""
}

// checkRebootNeeded reports whether the host must reboot before activation can run safely.
func checkRebootNeeded(h sys.Host, lpPlan activate.LivepatchPlan, prepRes *driver.PrepareResult, modprobeChanged []string, initNV initialNvidiaState) (bool, string) {
	return checkRebootNeededForConfig(h, config.Config{}, lpPlan, prepRes, modprobeChanged, nil, initNV)
}

func checkRebootNeededForConfig(h sys.Host, cfg config.Config, lpPlan activate.LivepatchPlan, prepRes *driver.PrepareResult, modprobeChanged []string, removedHostMods []string, initNV initialNvidiaState) (bool, string) {
	return checkRebootNeededForSetup(h, cfg, config.Config{}, false, nil, lpPlan, prepRes, modprobeChanged, removedHostMods, initNV)
}

func checkRebootNeededForSetup(h sys.Host, cfg config.Config, existingCfg config.Config, hasExistingCfg bool, cardsByBDF map[devices.BDF]activate.CardInfo, lpPlan activate.LivepatchPlan, prepRes *driver.PrepareResult, modprobeChanged []string, removedHostMods []string, initNV initialNvidiaState) (bool, string) {
	nvidiaLoaded := isModuleLoaded(h, "nvidia")
	nvidiaWasOrIsLoaded := nvidiaLoaded || initNV.Loaded

	// If a different NVIDIA driver version was loaded at the start of setup,
	// always require a clean reboot even if nvidia-installer unloaded the prior
	// kernel module mid-flight during userspace installation.
	if initNV.Loaded && initNV.Version != "" && prepRes != nil && prepRes.DriverVersion != "" && initNV.Version != prepRes.DriverVersion {
		return true, fmt.Sprintf("host switched NVIDIA driver versions (%s -> %s) while nvidia.ko was loaded", initNV.Version, prepRes.DriverVersion)
	}

	if nvidiaWasOrIsLoaded {
		if prepRes != nil && !prepRes.AlreadyPrepared {
			if !nvidiaLoaded && initNV.Loaded {
				return true, "nvidia.ko was loaded when setup started (unloaded during driver installation) and a newly patched driver was installed"
			}
			return true, "nvidia.ko is already loaded and a newly patched driver was installed"
		}
		if (prepRes != nil && len(prepRes.RemovedHostModules) > 0) || len(removedHostMods) > 0 {
			return true, "nvidia.ko is already loaded and host-only kernel modules were removed"
		}
		for _, p := range modprobeChanged {
			if p == driver.ModprobeNvidiaPath || p == driver.ModprobeRegistryPath {
				return true, fmt.Sprintf("nvidia.ko is already loaded and %s changed", p)
			}
		}
		if nvidiaLoaded && prepRes != nil && prepRes.Record.ModuleBuildID != "" {
			if liveID := driver.ReadLiveModuleBuildID(h, "nvidia"); liveID != "" && !strings.EqualFold(liveID, prepRes.Record.ModuleBuildID) {
				return true, "the loaded nvidia.ko build-id differs from the installed driver"
			}
		}
	}

	// Changing /etc/modprobe.d/geforce-sriov.conf (gpu_allow / modeset / fbdev)
	// while nvidia_modeset or nvidia_drm is already loaded cannot take effect
	// until the display modules are reloaded on reboot.
	for _, p := range modprobeChanged {
		if p == driver.ModprobeDisplayPath && (isModuleLoaded(h, "nvidia_modeset") || isModuleLoaded(h, "nvidia_drm")) {
			return true, fmt.Sprintf("nvidia_modeset/nvidia_drm is already loaded and %s changed", p)
		}
	}

	// Switching host_display / host_fbdev between fbdev=0 and fbdev=1 while
	// nvidia_drm is already loaded cannot take effect without reloading nvidia_drm.
	if cfg.KeepBootDisplay() && isModuleLoaded(h, "nvidia_drm") {
		if rawFBDev, err := sys.ReadTrimmed(h, h.SysfsPath("module", "nvidia_drm", "parameters", "fbdev")); err == nil && rawFBDev != "" {
			liveFBDev, ok := parseSysfsBoolParam(rawFBDev)
			wantFBDev := cfg.WantHostFBDev()
			if ok && liveFBDev != wantFBDev {
				wantVal := "0"
				if wantFBDev {
					wantVal = "1"
				}
				return true, fmt.Sprintf("nvidia_drm is already loaded with fbdev=%s while host_display=%s requires fbdev=%s", rawFBDev, cfg.HostDisplay, wantVal)
			}
		}
	}

	if isModuleLoaded(h, "geforce_sriov") {
		if ok, reason := activate.VerifyLivepatchParams(h, lpPlan); !ok {
			if hasVFs, bdf, n := anyHostPFHasActiveVFs(h, lpPlan); hasVFs {
				return true, fmt.Sprintf("geforce_sriov PCI helper is loaded with different parameters (%s) and %s has %d active VF(s)", reason, bdf, n)
			}
		}
	}

	// Changing the VF count on any selected PF that already has active VFs
	// requires a reboot even when geforce_sriov.ko is not loaded (for example
	// ARI Ampere <= 16 VFs or native Pro Ada/Ampere cards), because activate
	// skips VF re-enablement once sriov_numvfs > 0.
	if len(cfg.BDFs) > 0 {
		sortedBDFs := append([]devices.BDF(nil), cfg.BDFs...)
		sort.Slice(sortedBDFs, func(i, j int) bool { return sortedBDFs[i].Compare(sortedBDFs[j]) < 0 })
		for _, bdf := range sortedBDFs {
			raw, err := sys.ReadTrimmed(h, h.SysfsPath("bus", "pci", "devices", bdf.String(), "sriov_numvfs"))
			if err != nil {
				continue
			}
			liveVFs, convErr := strconv.Atoi(raw)
			if convErr != nil || liveVFs <= 0 {
				continue
			}
			wantVFs := cfg.VFsFor(bdf)
			if mp, ok := lpPlan.CardPlans[bdf]; ok && mp.MaxVFs > 0 && wantVFs > mp.MaxVFs {
				wantVFs = mp.MaxVFs
			}
			if wantVFs > 0 && liveVFs != wantVFs {
				return true, fmt.Sprintf("%s already has %d active VF(s) while configuration requests %d VF(s)", bdf, liveVFs, wantVFs)
			}
		}
	}

	// Pre-load-only hardware settings (vf_bar1, tensor_fp32, ari) only execute
	// before nvidia.ko binds to the PF; changing them while nvidia.ko is already
	// loaded or bound requires a reboot.
	if hasExistingCfg && len(cfg.BDFs) > 0 && (nvidiaWasOrIsLoaded || anySelectedPFBoundToNvidia(h, cfg.BDFs)) {
		sortedBDFs := append([]devices.BDF(nil), cfg.BDFs...)
		sort.Slice(sortedBDFs, func(i, j int) bool { return sortedBDFs[i].Compare(sortedBDFs[j]) < 0 })
		hasAmpereOrAda := false
		for _, bdf := range sortedBDFs {
			if cfg.VFBAR1For(bdf) != existingCfg.VFBAR1For(bdf) {
				return true, fmt.Sprintf("nvidia.ko is already loaded and vf_bar1 for %s changed (%s -> %s)", bdf, existingCfg.VFBAR1For(bdf), cfg.VFBAR1For(bdf))
			}
			if len(cardsByBDF) == 0 {
				hasAmpereOrAda = true
			} else if card, ok := cardsByBDF[bdf]; !ok || card.Device.Generation != devices.GenBlackwell {
				hasAmpereOrAda = true
			}
		}
		if hasAmpereOrAda && cfg.TensorFP32 != existingCfg.TensorFP32 {
			return true, fmt.Sprintf("nvidia.ko is already loaded and tensor_fp32 changed (%s -> %s)", onOffWord(existingCfg.TensorFP32), onOffWord(cfg.TensorFP32))
		}
		if hasAmpereOrAda && cfg.ARI != existingCfg.ARI {
			return true, fmt.Sprintf("nvidia.ko is already loaded and ari changed (%s -> %s)", onOffWord(existingCfg.ARI), onOffWord(cfg.ARI))
		}
	}

	if isModuleBlacklistedInCmdline(h, "nvidia") {
		return true, "the nvidia module is blacklisted in /proc/cmdline (module_blacklist)"
	}

	return false, ""
}

func anySelectedPFBoundToNvidia(h sys.Host, bdfs []devices.BDF) bool {
	if h == nil {
		return false
	}
	for _, bdf := range bdfs {
		target, err := h.Readlink(h.SysfsPath("bus", "pci", "devices", bdf.String(), "driver"))
		if err == nil && filepath.Base(target) == "nvidia" {
			return true
		}
	}
	return false
}

func parseSysfsBoolParam(raw string) (bool, bool) {
	switch strings.ToUpper(strings.TrimSpace(raw)) {
	case "Y", "1", "TRUE":
		return true, true
	case "N", "0", "FALSE":
		return false, true
	default:
		return false, false
	}
}

func anyHostPFHasActiveVFs(h sys.Host, lpPlan activate.LivepatchPlan) (bool, devices.BDF, int) {
	var extra []devices.BDF
	for b := range lpPlan.CardPlans {
		extra = append(extra, b)
	}
	extra = append(extra, lpPlan.BDFs...)
	extra = append(extra, lpPlan.BlackwellBDFs...)
	return activate.AnyHostPFHasActiveVFs(h, nil, extra...)
}

func anySelectedVFBAR1Enabled(cfg config.Config) bool {
	for _, bdf := range cfg.BDFs {
		if cfg.VFBAR1Enabled(bdf) {
			return true
		}
	}
	return false
}

func installHelperModules(ctx context.Context, h sys.Host, snap HostSnapshot, plan *SetupPlan, selectedCards []activate.CardInfo, srcRoot string, stdout, stderr io.Writer) int {
	hasSystemd := sys.HasSystemd(h)
	_, dkmsErr := h.LookPath("dkms")
	buildLabel := "DKMS"
	if dkmsErr != nil {
		buildLabel = "direct kbuild"
	}

	if !hasSystemd {
		if p, _ := driver.FindInstalledModule(h, snap.KernelRelease, "geforce_sriov"); p != "" {
			fmt.Fprintf(stdout, "Using prebuilt geforce_sriov PCI helper for kernel %s.\n", snap.KernelRelease)
		} else if _, statErr := h.Stat(filepath.Join(srcRoot, "kernel", "geforce_sriov.c")); statErr == nil {
			if err := driver.InstallDKMSLivepatch(ctx, h, srcRoot, snap.KernelRelease, plan.Force); err != nil {
				fmt.Fprintf(stderr, "geforce-sriov setup: PCI helper install failed: %v\n", err)
				return ExitFail
			}
			fmt.Fprintf(stdout, "Installed geforce_sriov PCI helper (%s) for kernel %s.\n", buildLabel, snap.KernelRelease)
		}
		if needsPLMHelper(selectedCards, plan.Config) {
			if p, _ := driver.FindInstalledModule(h, snap.KernelRelease, "geforce_sriov_plm"); p != "" {
				fmt.Fprintf(stdout, "Using prebuilt geforce_sriov_plm SEC2 PLM helper for kernel %s.\n", snap.KernelRelease)
			} else if _, statErr := h.Stat(filepath.Join(srcRoot, "kernel-plm", "main.c")); statErr == nil {
				if err := driver.InstallDKMSPLMHelper(ctx, h, srcRoot, snap.KernelRelease, plan.Force); err != nil {
					fmt.Fprintf(stderr, "geforce-sriov setup: SEC2 PLM helper install failed: %v\n", err)
					return ExitFail
				}
				fmt.Fprintf(stdout, "Installed geforce_sriov_plm SEC2 PLM helper (%s) for kernel %s.\n", buildLabel, snap.KernelRelease)
			}
		}
		return ExitOK
	}

	if _, statErr := h.Stat(filepath.Join(srcRoot, "kernel", "geforce_sriov.c")); statErr == nil {
		if err := driver.InstallDKMSLivepatch(ctx, h, srcRoot, snap.KernelRelease, plan.Force); err != nil {
			fmt.Fprintf(stderr, "geforce-sriov setup: PCI helper install failed: %v\n", err)
			return ExitFail
		}
		fmt.Fprintf(stdout, "Installed geforce_sriov PCI helper (%s) for kernel %s.\n", buildLabel, snap.KernelRelease)
	}
	if needsPLMHelper(selectedCards, plan.Config) {
		if _, statErr := h.Stat(filepath.Join(srcRoot, "kernel-plm", "main.c")); statErr == nil {
			if err := driver.InstallDKMSPLMHelper(ctx, h, srcRoot, snap.KernelRelease, plan.Force); err != nil {
				fmt.Fprintf(stderr, "geforce-sriov setup: SEC2 PLM helper install failed: %v\n", err)
				return ExitFail
			}
			fmt.Fprintf(stdout, "Installed geforce_sriov_plm SEC2 PLM helper (%s) for kernel %s.\n", buildLabel, snap.KernelRelease)
		}
	}
	return ExitOK
}

func hasPrebundledUnraidCompanion(h sys.Host, snap HostSnapshot, cfg config.Config) bool {
	if !sys.IsUnraid(h) {
		return false
	}
	if cfg.HostCUDA {
		if p, _ := driver.FindInstalledModule(h, snap.KernelRelease, "nvidia-uvm"); p == "" {
			return false
		}
	}
	if cfg.KeepBootDisplay() {
		if p, _ := driver.FindInstalledModule(h, snap.KernelRelease, "nvidia-modeset"); p == "" {
			return false
		}
		if p, _ := driver.FindInstalledModule(h, snap.KernelRelease, "nvidia-drm"); p == "" {
			return false
		}
	}
	linuxVer := ""
	if snap.ExistingBuild != nil {
		linuxVer = snap.ExistingBuild.LinuxPkgVersion
	}
	if cfg.HostCUDA || cfg.WantHostDesktop() {
		return hasPrebundledUnraidHostLibs(h, cfg, linuxVer)
	}
	return true
}

func hasPrebundledUnraidHostLibs(h sys.Host, cfg config.Config, driverVer string) bool {
	if !cfg.HostCUDA && !cfg.WantHostDesktop() {
		return true
	}

	var manifestPaths []string
	if data, err := h.ReadFile(hostPath(h, "/var/lib/geforce-sriov/nvlibs-manifest")); err == nil {
		for _, raw := range strings.Split(string(data), "\n") {
			line := strings.TrimSpace(raw)
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			parts := strings.SplitN(line, " ", 3)
			if len(parts) != 3 || (parts[0] != "f" && parts[0] != "l") {
				continue
			}
			p := strings.TrimSpace(parts[2])
			if p == "" {
				continue
			}
			if _, serr := h.Lstat(hostPath(h, p)); serr == nil {
				manifestPaths = append(manifestPaths, p)
			}
		}
	}

	if cfg.HostCUDA {
		hasCUDA := false
		for _, p := range manifestPaths {
			base := filepath.Base(p)
			if base == "libcuda.so.1" || strings.HasPrefix(base, "libcuda.so.") {
				hasCUDA = true
				break
			}
		}
		if !hasCUDA {
			libDirs := []string{
				"/usr/lib64",
				"/usr/lib",
				"/usr/local/lib/geforce-sriov/cuda",
			}
			names := []string{"libcuda.so.1"}
			if driverVer != "" {
				names = append([]string{"libcuda.so." + driverVer}, names...)
			}
			for _, dir := range libDirs {
				for _, name := range names {
					if _, err := h.Stat(hostPath(h, filepath.Join(dir, name))); err == nil {
						hasCUDA = true
						break
					}
				}
				if hasCUDA {
					break
				}
			}
		}
		if !hasCUDA {
			return false
		}
	}

	if cfg.WantHostDesktop() {
		hasEGL := false
		hasGLX := false
		for _, p := range manifestPaths {
			base := filepath.Base(p)
			if base == "libEGL_nvidia.so.0" || strings.HasPrefix(base, "libEGL_nvidia.so.") {
				hasEGL = true
			}
			if base == "libGLX_nvidia.so.0" || strings.HasPrefix(base, "libGLX_nvidia.so.") {
				hasGLX = true
			}
		}
		if !hasEGL || !hasGLX {
			libDirs := []string{"/usr/lib64", "/usr/lib"}
			eglNames := []string{"libEGL_nvidia.so.0"}
			glxNames := []string{"libGLX_nvidia.so.0"}
			if driverVer != "" {
				eglNames = append([]string{"libEGL_nvidia.so." + driverVer}, eglNames...)
				glxNames = append([]string{"libGLX_nvidia.so." + driverVer}, glxNames...)
			}
			for _, dir := range libDirs {
				if !hasEGL {
					for _, name := range eglNames {
						if _, err := h.Stat(hostPath(h, filepath.Join(dir, name))); err == nil {
							hasEGL = true
							break
						}
					}
				}
				if !hasGLX {
					for _, name := range glxNames {
						if _, err := h.Stat(hostPath(h, filepath.Join(dir, name))); err == nil {
							hasGLX = true
							break
						}
					}
				}
			}
		}
		if !hasEGL || !hasGLX {
			return false
		}
	}

	return true
}

func readModuleHWTotalVFs(h sys.Host) map[devices.BDF]int {
	if h == nil {
		return nil
	}
	raw, err := sys.ReadTrimmed(h, h.SysfsPath("module", "geforce_sriov", "parameters", "hw_totalvfs"))
	if err != nil || raw == "" {
		return nil
	}
	out := make(map[devices.BDF]int)
	for _, entry := range strings.Split(raw, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		lhs, rhs, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		bdf, err := devices.ParsePF(strings.TrimSpace(lhs))
		if err != nil {
			continue
		}
		n, err := strconv.Atoi(strings.TrimSpace(rhs))
		if err != nil || n < 0 {
			continue
		}
		out[bdf] = n
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func buildImmediateGenerateTypeTable(h sys.Host, cfg config.Config, fallbackCards []driver.CardInfo, targetDriverVer string) func(context.Context) error {
	return func(tctx context.Context) error {
		hwMap := readModuleHWTotalVFs(h)
		liveActCards := activate.ScanNVIDIAGPUs(h)
		liveCards := make([]driver.CardInfo, 0, len(liveActCards))
		for _, c := range liveActCards {
			hwTotal := c.HWTotalVFs
			if mVal, ok := hwMap[c.BDF]; ok && mVal > 0 {
				hwTotal = mVal
			}
			if hwTotal == 0 && c.HasSRIOV && !c.Device.Generation.HiddenCaps() {
				hwTotal = c.TotalVFs
			}
			liveCards = append(liveCards, driver.CardInfo{
				BDF:        c.BDF,
				Device:     c.Device,
				IsBootGPU:  c.BootVGA,
				FBTotalMiB: 0, // always query live post-load nvidia-smi VRAM
				BAR1Size:   c.BAR1Size,
				HWTotalVFs: hwTotal,
			})
		}
		if len(liveCards) == 0 {
			liveCards = make([]driver.CardInfo, len(fallbackCards))
			copy(liveCards, fallbackCards)
			for i := range liveCards {
				liveCards[i].FBTotalMiB = 0
				if mVal, ok := hwMap[liveCards[i].BDF]; ok && mVal > 0 {
					liveCards[i].HWTotalVFs = mVal
				}
			}
		}
		driver.PopulateCardsFBTotalMiB(tctx, h, liveCards)
		if _, err := driver.GenerateTypeTable(tctx, h, cfg, liveCards, targetDriverVer); err != nil {
			return err
		}
		// Keep modprobe static-BAR1 reservations consistent after discovering live VRAM
		// on first activation (no-op if geforce-sriov-registry.conf already matches).
		if cfg.P2PEnabled() && len(cfg.BDFs) >= 2 {
			regPath := hostPath(h, driver.ModprobeRegistryPath)
			if _, statErr := h.Stat(regPath); statErr == nil {
				_, _ = driver.SyncModprobe(h, cfg, liveCards...)
			}
		}
		return nil
	}
}

func preflightExplicitBooterSource(h sys.Host, snap HostSnapshot, plan *SetupPlan, stdout io.Writer) error {
	explicitSource := strings.TrimSpace(plan.BooterSource)
	if explicitSource == "" {
		return nil
	}
	if _, err := h.Stat(explicitSource); err != nil {
		return fmt.Errorf("--booter-source %s cannot be read: %w", explicitSource, err)
	}
	if !plan.Config.ARI && !plan.Config.TensorFP32 && !anySelectedVFBAR1Enabled(plan.Config) {
		return nil
	}
	fwDir := hostPath(h, booter.FirmwareDir)
	checked := make(map[booter.ChipFamily]bool)
	for _, bdf := range plan.Config.BDFs {
		c, ok := snap.CardsByBDF[bdf]
		if !ok {
			continue
		}
		fam, needed := booter.ChipFamilyForGeneration(c.Device.Generation)
		if !needed || checked[fam] {
			continue
		}
		checked[fam] = true
		assets, err := booter.ExtractWithHost(h, explicitSource, fwDir, fam)
		if err != nil {
			return fmt.Errorf("--booter-source %s failed for %s: %w", explicitSource, c.Device.Generation, err)
		}
		fmt.Fprintf(stdout, "Installed %s ARI booter firmware (%d files) into %s from %s.\n",
			c.Device.Generation, len(assets), booter.FirmwareDir, explicitSource)
	}
	return nil
}

func ensureBooterFirmware(ctx context.Context, h sys.Host, snap HostSnapshot, plan *SetupPlan, nvkmsPath string, stdout io.Writer, rt runtimeOpts) error {
	explicitSource := strings.TrimSpace(plan.BooterSource)
	if explicitSource != "" {
		if _, err := h.Stat(explicitSource); err != nil {
			return fmt.Errorf("--booter-source %s cannot be read: %w", explicitSource, err)
		}
	}
	if !plan.Config.ARI && !plan.Config.TensorFP32 && !anySelectedVFBAR1Enabled(plan.Config) {
		return nil
	}
	fwDir := hostPath(h, booter.FirmwareDir)
	cachedTarball := hostPath(h, filepath.Join(config.InputsDir, booter.PinnedTarballName))

	var candidates []string
	seenCand := make(map[string]bool)
	addCand := func(p string) {
		p = strings.TrimSpace(p)
		if p == "" || seenCand[p] {
			return
		}
		seenCand[p] = true
		candidates = append(candidates, p)
	}
	addCand(cachedTarball)
	addCand(nvkmsPath)
	addCand(plan.NVKMSSource)
	if kept, err := bundle.ReadKeptInputs(h, ""); err == nil {
		addCand(kept.NVKMSPath)
	}

	_, isFake := h.(*sys.FakeHost)
	allowDownload := plan.Download && (!isFake || rt.booterDownloadOpts.Client != nil || rt.booterDownloadOpts.URL != "" || rt.booterDownloadOpts.ProxyURL != "" || plan.Proxy != "" || rt.downloadOpts.Client != nil)
	downloadAttempted := false
	downloadOK := false

	checked := make(map[booter.ChipFamily]bool)
	for _, bdf := range plan.Config.BDFs {
		c, ok := snap.CardsByBDF[bdf]
		if !ok {
			continue
		}
		fam, needed := booter.ChipFamilyForGeneration(c.Device.Generation)
		if !needed || checked[fam] {
			continue
		}
		checked[fam] = true

		if explicitSource != "" {
			assets, err := booter.ExtractWithHost(h, explicitSource, fwDir, fam)
			if err != nil {
				return fmt.Errorf("--booter-source %s failed for %s: %w", explicitSource, c.Device.Generation, err)
			}
			fmt.Fprintf(stdout, "Installed %s ARI booter firmware (%d files) into %s from %s.\n",
				c.Device.Generation, len(assets), booter.FirmwareDir, explicitSource)
			continue
		}

		if err := booter.VerifyInstalledWithHost(h, fwDir, fam); err == nil {
			continue
		}

		extracted := false
		for _, cand := range candidates {
			assets, err := booter.ExtractWithHost(h, cand, fwDir, fam)
			if err == nil {
				fmt.Fprintf(stdout, "Installed %s ARI booter firmware (%d files) into %s from %s.\n",
					c.Device.Generation, len(assets), booter.FirmwareDir, cand)
				extracted = true
				break
			}
		}

		if !extracted && allowDownload {
			if !downloadAttempted {
				downloadAttempted = true
				dlOpts := rt.booterDownloadOpts
				if dlOpts.Client == nil && rt.downloadOpts.Client != nil {
					dlOpts.Client = rt.downloadOpts.Client
				}
				if dlOpts.ProxyURL == "" && plan.Proxy != "" {
					dlOpts.ProxyURL = plan.Proxy
				}
				dlURL := dlOpts.URL
				if dlURL == "" {
					dlURL = booter.PinnedTarballURL
				}
				fmt.Fprintf(stdout, "Downloading %s ARI booter firmware source (%s)...\n",
					booter.PinnedSourceVersion, dlURL)
				if dlErr := booter.DownloadPinnedTarball(ctx, h, cachedTarball, dlOpts); dlErr != nil {
					fmt.Fprintf(stdout, "Note: failed to download booter firmware source (%v).\n", dlErr)
				} else {
					downloadOK = true
				}
			}
			if downloadOK {
				assets, err := booter.ExtractWithHost(h, cachedTarball, fwDir, fam)
				if err == nil {
					fmt.Fprintf(stdout, "Installed %s ARI booter firmware (%d files) into %s from %s.\n",
						c.Device.Generation, len(assets), booter.FirmwareDir, cachedTarball)
					extracted = true
				}
			}
		}

		if !extracted {
			fmt.Fprintf(stdout,
				"Note: %s ARI booter firmware is not installed in %s. %s cards fall back cleanly to 4 VFs until compatible booter firmware (%s / %s) is installed into %s (place %s in %s or pass --booter-source PATH to setup).\n",
				c.Device.Generation, booter.FirmwareDir, c.Device.Generation,
				booter.PinnedSourceVersion, booter.PinnedTarballName, booter.FirmwareDir,
				booter.PinnedTarballName, config.InputsDir)
		}
	}
	return nil
}

func readKernelCmdline(h sys.Host) string {
	if cmdline, err := h.Cmdline(); err == nil && strings.TrimSpace(cmdline) != "" {
		return cmdline
	}
	if raw, err := h.ReadFile(h.ProcPath("cmdline")); err == nil {
		return strings.TrimSpace(string(raw))
	}
	return ""
}

func normalizeModuleName(name string) string {
	return strings.ReplaceAll(strings.TrimSpace(name), "-", "_")
}

// isModuleBlacklistedInCmdline reports whether mod appears in any
// module_blacklist=... kernel command-line parameter in /proc/cmdline.
func isModuleBlacklistedInCmdline(h sys.Host, mod string) bool {
	target := normalizeModuleName(mod)
	if target == "" {
		return false
	}
	cmdline := readKernelCmdline(h)
	if cmdline == "" {
		return false
	}
	for _, tok := range strings.Fields(cmdline) {
		key, val, ok := strings.Cut(tok, "=")
		if !ok {
			continue
		}
		if normalizeModuleName(key) != "module_blacklist" {
			continue
		}
		val = strings.Trim(val, "\"'")
		for _, entry := range strings.Split(val, ",") {
			if normalizeModuleName(entry) == target {
				return true
			}
		}
	}
	return false
}

func parseELFBuildIDNote(raw []byte) string {
	return driver.ParseELFBuildIDNote(raw)
}

// printClosing prints post-setup warnings (including UX5 pve-nvidia-sriov@ check
// on BOTH reboot-needed and immediate-activation paths!), next steps, and
// the reproducible non-interactive command.
func printClosing(w io.Writer, snap HostSnapshot, plan *SetupPlan, isoLoc *vm.GuestISOLocation, rebootNeeded bool) {
	// UX5: Warn about enabled pve-nvidia-sriov@ units BEFORE rebooting so they do not break next boot!
	if len(snap.PVESRIOVUnits) > 0 {
		fmt.Fprintln(w)
		fmt.Fprintf(w, "WARN Proxmox unit %s is enabled and conflicts with geforce-sriov boot activation.\n",
			strings.Join(snap.PVESRIOVUnits, ", "))
		fmt.Fprintf(w, "Disable it before rebooting:\n  sudo systemctl disable --now %s\n",
			strings.Join(snap.PVESRIOVUnits, " "))
	}

	fmt.Fprintln(w)
	fmt.Fprintln(w, "Next steps:")
	step := 1
	if rebootNeeded {
		fmt.Fprintf(w, "  %d. Reboot the host: sudo reboot\n", step)
		step++
		fmt.Fprintf(w, "  %d. Verify SR-IOV status after boot: geforce-sriov status\n", step)
		step++
	} else {
		fmt.Fprintf(w, "  %d. Verify SR-IOV status: geforce-sriov status\n", step)
		step++
	}

	switch snap.Hypervisor {
	case vm.HypervisorProxmox:
		fmt.Fprintf(w, "  %d. Attach a vGPU VF to a stopped q35/OVMF VM: sudo geforce-sriov vm attach <VMID>\n", step)
	case vm.HypervisorLibvirt:
		fmt.Fprintf(w, "  %d. Attach a vGPU VF to a stopped q35/OVMF domain: sudo geforce-sriov vm attach <DOMAIN>\n", step)
	default:
		fmt.Fprintf(w, "  %d. Print the QEMU VF snippet for a q35/OVMF VM: geforce-sriov vm attach --print\n", step)
	}
	step++

	if isoLoc != nil {
		fmt.Fprintf(w, "  %d. Mount guest-tools ISO (%s) inside each VM and run the Linux or Windows installer.\n", step, isoLoc.VMRef())
	} else if plan.Config.GuestTools {
		fmt.Fprintf(w, "  %d. Attach the guest-tools ISO to each VM with: sudo geforce-sriov vm iso <VM>\n", step)
	}

	if snap.IsUnraid && snap.UnraidRescueHint != "" {
		fmt.Fprintln(w)
		fmt.Fprintln(w, snap.UnraidRescueHint)
	}

	fmt.Fprintln(w)
	fmt.Fprintln(w, "Reproducible command:")
	fmt.Fprintf(w, "  %s\n", FormatReproducibleCommand(plan))
}

func isModuleLoaded(h sys.Host, name string) bool {
	data, err := h.ReadFile(h.ProcPath("modules"))
	if err != nil {
		return false
	}
	for _, raw := range strings.Split(string(data), "\n") {
		fields := strings.Fields(raw)
		if len(fields) > 0 && fields[0] == name {
			return true
		}
	}
	return false
}

func hasNVLibsManifest(h sys.Host) bool {
	_, err := h.Stat(hostPath(h, "/var/lib/geforce-sriov/nvlibs-manifest"))
	return err == nil
}

func selectedActivateCards(snap HostSnapshot, cfg config.Config) []activate.CardInfo {
	out := make([]activate.CardInfo, 0, len(cfg.BDFs))
	for _, bdf := range cfg.BDFs {
		if c, ok := snap.CardsByBDF[bdf]; ok {
			out = append(out, c)
		}
	}
	return out
}

func needsPLMHelper(selectedCards []activate.CardInfo, cfg config.Config) bool {
	if !cfg.ARI && !cfg.TensorFP32 && !anySelectedVFBAR1Enabled(cfg) {
		return false
	}
	for _, c := range selectedCards {
		if c.Device.Generation == devices.GenAmpere || c.Device.Generation == devices.GenAda {
			if cfg.ARI || cfg.TensorFP32 || cfg.VFBAR1Enabled(c.BDF) {
				return true
			}
		}
	}
	return false
}

func toDriverCards(snap HostSnapshot, cfg config.Config) []driver.CardInfo {
	out := make([]driver.CardInfo, 0, len(snap.Cards))
	for _, c := range snap.Cards {
		hwTotal := c.HWTotalVFs
		if hwTotal == 0 && c.HasSRIOV && !c.Device.Generation.HiddenCaps() {
			hwTotal = c.TotalVFs
		}
		out = append(out, driver.CardInfo{
			BDF:        c.BDF,
			Device:     c.Device,
			IsBootGPU:  c.BootVGA,
			FBTotalMiB: snap.CardFBTotalMiB[c.BDF],
			BAR1Size:   c.BAR1Size,
			HWTotalVFs: hwTotal,
		})
	}
	return out
}

func syncLibCUDACrossP2P(ctx context.Context, h sys.Host, cfg config.Config, preferredVer string, stdout, stderr io.Writer) int {
	if len(cfg.BDFs) >= 2 && cfg.P2PMode() == config.P2PCross {
		libPath, err := driver.FindHostLibCUDAForVersion(ctx, h, preferredVer)
		if err != nil {
			fmt.Fprintf(stdout, "Warning: p2p=cross: host libcuda.so was not found (%v); enable --host-cuda on or install host CUDA libraries for cross-generation CUDA P2P.\n", err)
			return ExitOK
		}
		if preferredVer != "" {
			so1 := filepath.Join(filepath.Dir(libPath), "libcuda.so.1")
			if resolved, ok := driver.ResolveHostLibCUDASoname(h, so1); ok && filepath.Clean(resolved) != filepath.Clean(libPath) {
				fmt.Fprintf(stdout, "Warning: p2p=cross: %s resolves to %s instead of %s; remove leftover older/newer NVIDIA libraries and run ldconfig.\n",
					so1, resolved, libPath)
			}
		}
		res, err := driver.PatchLibCUDAForCrossP2P(h, libPath, "")
		if err != nil {
			fmt.Fprintf(stderr, "geforce-sriov setup: patch host libcuda for cross-generation P2P failed: %v\n", err)
			return ExitFail
		}
		if res.Changed {
			fmt.Fprintf(stdout, "Patched %s for cross-generation P2P (backup saved at %s).\n", res.TargetPath, res.BackupPath)
		} else if res.AlreadyPatched {
			fmt.Fprintf(stdout, "Host %s is already patched for cross-generation P2P.\n", res.TargetPath)
		}
		return ExitOK
	}

	if driver.HasActiveLibCUDACrossP2PBackup(h, "") {
		revertLibCUDACrossP2P(h, stdout)
	}
	return ExitOK
}

func revertLibCUDACrossP2P(h sys.Host, stdout io.Writer) {
	res, err := driver.RevertLibCUDACrossP2P(h, "")
	if err != nil {
		fmt.Fprintf(stdout, "Warning: could not revert host libcuda cross-generation P2P patch: %v\n", err)
		return
	}
	if res.Changed {
		fmt.Fprintf(stdout, "Reverted host %s to stock SHA-256 %s.\n", res.TargetPath, res.OriginalSHA256)
	}
}

func classifyDriverError(err error) int {
	msg := strings.ToLower(err.Error())
	if strings.Contains(msg, "headers") ||
		strings.Contains(msg, "nouveau") ||
		strings.Contains(msg, "nova") ||
		strings.Contains(msg, "open flavor") ||
		strings.Contains(msg, "secure boot") ||
		strings.Contains(msg, "mok") ||
		strings.Contains(msg, "active vf") ||
		strings.Contains(msg, "using vgpus") ||
		strings.Contains(msg, "outside admitted majors") ||
		strings.Contains(msg, "requires host driver r580+") ||
		strings.Contains(msg, "requires host driver r620+") {
		return ExitRefused
	}
	return ExitFail
}

var nonAliasDisplayManagerUnits = []string{
	"sddm.service",
	"gdm.service",
	"gdm3.service",
	"lightdm.service",
	"greetd.service",
	"ly.service",
	"cosmic-greeter.service",
	"lemurs.service",
}

func isDMUnitEnabled(ctx context.Context, h sys.Host, unit string) bool {
	if ok, err := h.IsUnitEnabled(ctx, unit); err == nil && ok {
		return true
	}
	for _, target := range []string{"graphical.target.wants", "multi-user.target.wants"} {
		if _, err := h.Lstat(hostPath(h, filepath.Join(systemdDir, target, unit))); err == nil {
			return true
		}
	}
	return false
}

func buildOutputClassOptions(h sys.Host, cfg config.Config, snap HostSnapshot) *driver.OutputClassOptions {
	opts := driver.OutputClassOptions{}
	if h != nil {
		if entries, err := h.ReadDir(h.SysfsPath("bus", "pci", "devices")); err == nil {
			hasNonNVIDIABootVGA := false
			for _, de := range entries {
				devDir := h.SysfsPath("bus", "pci", "devices", de.Name())
				cls, err := sys.ReadTrimmed(h, filepath.Join(devDir, "class"))
				if err != nil || !strings.HasPrefix(strings.ToLower(cls), "0x03") {
					continue
				}
				vend, err := sys.ReadTrimmed(h, filepath.Join(devDir, "vendor"))
				if err != nil || strings.EqualFold(vend, "0x10de") {
					continue
				}
				if bv, err := sys.ReadTrimmed(h, filepath.Join(devDir, "boot_vga")); err == nil && bv == "1" {
					hasNonNVIDIABootVGA = true
					break
				}
			}
			if hasNonNVIDIABootVGA && len(snap.Cards) > 0 {
				opts.HybridIGPU = true
			}
		}
	}

	if len(cfg.HostDisplayGPU) > 0 {
		for _, bdf := range cfg.HostDisplayGPU {
			opts.DisplayGPUBDFs = append(opts.DisplayGPUBDFs, bdf.String())
			if c, ok := snap.CardsByBDF[bdf]; ok && !c.BootVGA {
				opts.MultiGPUDisplay = true
			}
		}
		if len(cfg.HostDisplayGPU) > 1 {
			opts.MultiGPUDisplay = true
		}
	} else {
		var dispBDFs []string
		for _, c := range snap.Cards {
			if c.BootVGA || c.HasConnectedDisplay {
				dispBDFs = append(dispBDFs, c.BDF.String())
				if !c.BootVGA && c.HasConnectedDisplay {
					opts.MultiGPUDisplay = true
				}
			}
		}
		if len(dispBDFs) > 1 {
			opts.MultiGPUDisplay = true
			opts.DisplayGPUBDFs = dispBDFs
		}
	}
	return &opts
}

func discoverCachedLinuxGuestRunForSkipDriver(h sys.Host, snap HostSnapshot, plan *SetupPlan, targetDriverVer string) (string, string) {
	if snap.ExistingBuild != nil && snap.ExistingBuild.LinuxPkgPath != "" {
		if fi, err := h.Stat(snap.ExistingBuild.LinuxPkgPath); err == nil && fi.Mode().IsRegular() {
			return snap.ExistingBuild.LinuxPkgPath, snap.ExistingBuild.LinuxPkgVersion
		}
	}
	major := 0
	if targetDriverVer != "" {
		major = devices.VersionMajor(targetDriverVer)
	}
	if p, ver := driver.DiscoverLinuxGuestRun(h, major); p != "" {
		if fi, err := h.Stat(p); err == nil && fi.Mode().IsRegular() {
			return p, ver
		}
	}
	if plan.Bundle != nil && plan.Bundle.LinuxGuest.Name != "" {
		cand := hostPath(h, filepath.Join(config.StateDir, "nvidia", plan.Bundle.LinuxGuest.BaseName()))
		if fi, err := h.Stat(cand); err == nil && fi.Mode().IsRegular() {
			return cand, plan.Bundle.LinuxGuest.Version
		}
	}
	return "", ""
}

func ensureInitramfsOmitAndRefresh(h sys.Host, snap HostSnapshot, modprobeChanged []string, stdout io.Writer) {
	omitRes, err := driver.EnsureInitramfsOmitNVIDIA(h)
	if err != nil {
		if stdout != nil {
			fmt.Fprintf(stdout, "Warning: could not update early-KMS initramfs omit configuration: %v\n", err)
		}
		return
	}
	if omitRes != nil {
		for _, w := range omitRes.Warnings {
			if stdout != nil {
				fmt.Fprintf(stdout, "Warning: %s\n", w)
			}
		}
		if len(omitRes.Changed) > 0 && stdout != nil {
			fmt.Fprintf(stdout, "Updated initramfs early-KMS configuration (%s).\n", strings.Join(omitRes.Changed, ", "))
		}
	}

	needRefresh := (omitRes != nil && len(omitRes.Changed) > 0) ||
		len(modprobeChanged) > 0 ||
		(snap.EarlyKMS != nil && snap.EarlyKMS.HasEarlyKMS)
	if !needRefresh {
		return
	}
	refRes, refErr := driver.RefreshInitramfs(h)
	if refErr != nil {
		if stdout != nil {
			fmt.Fprintf(stdout, "Warning: initramfs refresh failed: %v\n", refErr)
		}
		return
	}
	if refRes != nil {
		for _, w := range refRes.Warnings {
			if stdout != nil {
				fmt.Fprintf(stdout, "Warning: initramfs refresh: %s\n", w)
			}
		}
		if refRes.Tool != "" && len(refRes.Commands) > 0 && stdout != nil {
			fmt.Fprintf(stdout, "Refreshed initramfs via %s.\n", refRes.Tool)
		}
	}
}
