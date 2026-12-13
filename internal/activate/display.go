package activate

import (
	"context"
	"fmt"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/noon-at-cgn/geforce-sriov/internal/config"
	"github.com/noon-at-cgn/geforce-sriov/internal/devices"
	"github.com/noon-at-cgn/geforce-sriov/internal/driver"
	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
)

const nvidiaUVMDisableHMMParam = "uvm_disable_hmm=1"

// RMGPUID computes NVIDIA's 32-bit RM GPU ID (gpuGenerate32BitId) used by the
// gpu_allow parameter of nvidia_modeset and nvidia_drm.
func RMGPUID(pf devices.BDF) uint32 {
	return ((pf.Domain & 0xffff) << 16) | (uint32(pf.Bus) << 8) | uint32(pf.Slot)
}

// isUnselectedDisplayNVIDIA reports whether c is a host NVIDIA PF that is NOT
// selected for vGPU and NOT bound to vfio-pci. Such GPUs are outside
// geforce-sriov's vGPU ownership and must never be blocked by gpu-allow.patch
// even when boot_vga=0 and nvidia_drm has not loaded yet to expose DRM connectors.
func isUnselectedDisplayNVIDIA(cfg config.Config, c CardInfo) bool {
	if cfg.HasCard(c.BDF) || c.IsVF || c.BDF.Func != 0 {
		return false
	}
	if c.Vendor != 0 && c.Vendor != devices.VendorNVIDIA {
		return false
	}
	if c.Driver == "vfio-pci" {
		return false
	}
	return true
}

// BuildGPUAllow returns a comma-separated list of RM GPU IDs for nvidia_modeset
// and nvidia_drm's gpu_allow parameter.
//
// Selection rules:
//   - host_display=off (headless): never allows selected vGPU-only cards, while
//     preserving any unselected nvidia-bound NVIDIA GPU with boot_vga=1 or a
//     connected monitor so gpu-allow never blocks an unselected primary display.
//   - Explicit host_display_gpu: allows every configured BDF plus any unselected
//     boot/display NVIDIA GPU.
//   - host_display=console (auto): allows boot_vga=1 NVIDIA GPUs (selected or
//     unselected) without grabbing non-boot headless vGPU cards.
//   - host_display=desktop (auto): allows boot_vga=1 NVIDIA GPUs, unselected
//     boot/display NVIDIA GPUs, and secondary NVIDIA GPUs with monitors attached.
//     On hybrid iGPU (boot_vga=1 Intel/AMD) + NVIDIA dGPU (boot_vga=0) hosts
//     where no NVIDIA GPU has boot_vga=1, allows the selected NVIDIA PF(s)
//     eligible for PRIME offload / desktop display.
func BuildGPUAllow(cfg config.Config, cards []CardInfo) string {
	seen := make(map[uint32]bool, len(cards)+len(cfg.HostDisplayGPU))
	var ids []string
	add := func(bdf devices.BDF) {
		rmID := RMGPUID(bdf)
		if seen[rmID] {
			return
		}
		seen[rmID] = true
		ids = append(ids, fmt.Sprintf("0x%x", rmID))
	}

	if !cfg.KeepBootDisplay() {
		for _, c := range cards {
			if isUnselectedDisplayNVIDIA(cfg, c) && c.Driver == "nvidia" {
				add(c.BDF)
			}
		}
		return strings.Join(ids, ",")
	}

	if len(cfg.HostDisplayGPU) > 0 {
		for _, bdf := range cfg.HostDisplayGPU {
			add(bdf)
		}
		for _, c := range cards {
			if isUnselectedDisplayNVIDIA(cfg, c) {
				add(c.BDF)
			}
		}
		return strings.Join(ids, ",")
	}

	if cfg.HostDisplay == config.HostDisplayConsole {
		for _, c := range cards {
			if (c.BootVGA && cfg.HasCard(c.BDF)) || isUnselectedDisplayNVIDIA(cfg, c) {
				add(c.BDF)
			}
		}
		return strings.Join(ids, ",")
	}

	// host_display=desktop with host_display_gpu=auto:
	for _, c := range cards {
		if cfg.HasCard(c.BDF) && (c.BootVGA || c.HasConnectedDisplay) {
			add(c.BDF)
		} else if isUnselectedDisplayNVIDIA(cfg, c) {
			add(c.BDF)
		}
	}
	if len(ids) == 0 {
		// Hybrid iGPU (boot_vga=1 Intel/AMD) + NVIDIA dGPU (boot_vga=0) PRIME offload:
		// allow selected NVIDIA PF(s) that do not have mixed-size vf_types conflicts.
		for _, c := range cards {
			if !c.IsVF && (len(cfg.BDFs) == 0 || cfg.HasCard(c.BDF)) && len(cfg.VFTypesFor(c.BDF)) == 0 {
				add(c.BDF)
			}
		}
	}
	return strings.Join(ids, ",")
}

// BuildGPUAllowForHost merges caller-supplied selected cards with all NVIDIA
// GPUs visible in sysfs (including unselected boot/display NVIDIA GPUs) before
// computing the gpu_allow list.
func BuildGPUAllowForHost(host sys.Host, cfg config.Config, cards []CardInfo) string {
	if host == nil {
		return BuildGPUAllow(cfg, cards)
	}
	merged := make([]CardInfo, 0, len(cards))
	present := make(map[devices.BDF]bool, len(cards))
	for _, c := range cards {
		merged = append(merged, c)
		present[c.BDF] = true
	}
	for _, hostCard := range ScanNVIDIAGPUs(host) {
		if !present[hostCard.BDF] {
			merged = append(merged, hostCard)
			present[hostCard.BDF] = true
		}
	}
	// Before nvidia_drm loads at boot, secondary (boot_vga=0) NVIDIA GPUs have
	// no /sys/class/drm/cardN connectors yet. In desktop auto mode, honor any
	// selected display GPU previously persisted in /etc/modprobe.d/geforce-sriov.conf
	// (written while nvidia_drm was loaded) so CLI modprobe gpu_allow= does not
	// override modprobe.d and black out secondary monitors on reboot.
	if cfg.HostDisplay == config.HostDisplayDesktop && len(cfg.HostDisplayGPU) == 0 && !moduleLoaded(host, "nvidia_drm") {
		if persisted := driver.ParsePersistedGPUAllow(host); len(persisted) > 0 {
			for i := range merged {
				c := &merged[i]
				if cfg.HasCard(c.BDF) && !c.IsVF && len(cfg.VFTypesFor(c.BDF)) == 0 && persisted[RMGPUID(c.BDF)] {
					c.HasConnectedDisplay = true
				}
			}
		}
	}
	return BuildGPUAllow(cfg, merged)
}

// loadDriverForActivation stops the display manager (only if permitted and not
// already stopped), hands off firmware framebuffers, and loads nvidia.
func loadDriverForActivation(ctx context.Context, host sys.Host, cfg config.Config, cards []CardInfo, opts Options) (dmStoppedUnit string, err error) {
	return loadDriverForActivationWithDM(ctx, host, cfg, cards, "", opts)
}

func loadDriverForActivationWithDM(ctx context.Context, host sys.Host, cfg config.Config, cards []CardInfo, alreadyStoppedDM string, opts Options) (dmStoppedUnit string, err error) {
	dmStoppedUnit = alreadyStoppedDM
	if dmStoppedUnit == "" && needsDisplayManagerGuard(cfg, cards) {
		dmStoppedUnit, err = stopActiveDisplayManager(ctx, host, opts)
		if err != nil {
			return "", err
		}
	}
	if cfg.KeepBootDisplay() {
		for _, c := range cards {
			if c.BootVGA {
				_ = handoffFirmwareFB(host, cfg, c, opts)
			}
		}
	} else {
		// D152: If a boot GPU still has a firmware framebuffer bound when host_display=off
		// (for example when no PCI remove/rescan ran before driver load), leave a final notice
		// on /dev/tty0 before loading nvidia freezes or blanks the monitor.
		for _, c := range cards {
			if c.BootVGA && len(boundFirmwareFBs(host, c)) > 0 {
				writeBootDisplayOffScreenNote(host, c, opts)
			}
		}
	}

	if err := loadKernelModule(ctx, host, "nvidia", nil, opts); err != nil {
		return dmStoppedUnit, err
	}
	if err := checkGSPOff(host); err != nil {
		return dmStoppedUnit, err
	}

	// Re-inspect cards now that nvidia may have bound them.
	if !opts.DryRun {
		for i := range cards {
			cards[i] = InspectCard(host, cards[i].BDF)
		}
	}
	return dmStoppedUnit, nil
}

// finishDisplayAndCUDA loads nvidia_uvm (if host_cuda=on), loads nvidia_modeset/nvidia_drm
// with gpu_allow (if host_display is console or desktop), and restarts the display manager if activation stopped it.
func finishDisplayAndCUDA(ctx context.Context, host sys.Host, cfg config.Config, cards []CardInfo, dmStoppedUnit string, opts Options) error {
	if cfg.HostCUDA {
		if err := loadKernelModule(ctx, host, "nvidia_uvm", []string{nvidiaUVMDisableHMMParam}, opts); err != nil {
			return err
		}
	}

	if cfg.KeepBootDisplay() {
		allow := BuildGPUAllowForHost(host, cfg, cards)
		if allow == "" {
			opts.warnf("host_display=%s is configured, but no eligible display GPU was found; skipping display modules", cfg.HostDisplay)
		} else {
			if err := loadDisplayModules(ctx, host, allow, cfg.WantHostFBDev(), opts); err != nil {
				return err
			}
		}
	} else if allow := BuildGPUAllowForHost(host, cfg, cards); allow != "" {
		// Unselected NVIDIA GPU is the host's primary/connected display while selected
		// GPU(s) run headless vGPU: load display modules for the unselected GPU only if
		// companion nvidia_modeset is installed on this host.
		if hostHasDisplayModules(ctx, host) {
			if err := loadDisplayModules(ctx, host, allow, cfg.WantHostFBDev(), opts); err != nil {
				opts.warnf("loading display modules for unselected display GPU(s) (%s) failed: %v", allow, err)
			}
		}
	}

	ensureDeviceNodes(ctx, host, cfg, opts)

	if dmStoppedUnit != "" && sys.HasSystemd(host) {
		if cfg.KeepBootDisplay() {
			if opts.DryRun {
				opts.logf("[dry-run] systemctl start %s", dmStoppedUnit)
			} else {
				opts.logf("restarting %s", dmStoppedUnit)
				_, _ = host.Run(ctx, "systemctl", "start", dmStoppedUnit)
			}
		} else {
			opts.logf("leaving %s stopped (host_display=off)", dmStoppedUnit)
		}
	}
	return nil
}

var knownDisplayManagerUnits = []string{
	"display-manager.service",
	"sddm.service",
	"gdm.service",
	"gdm3.service",
	"lightdm.service",
	"greetd.service",
	"ly.service",
	"cosmic-greeter.service",
	"lemurs.service",
}

func findActiveDisplayManager(ctx context.Context, host sys.Host) string {
	if !sys.HasSystemd(host) {
		return ""
	}
	for _, unit := range knownDisplayManagerUnits {
		if active, err := host.IsUnitActive(ctx, unit); err == nil && active {
			return unit
		}
	}
	return ""
}

func needsDisplayManagerGuard(cfg config.Config, cards []CardInfo) bool {
	if cfg.KeepBootDisplay() {
		return true
	}
	for _, c := range cards {
		if c.BootVGA {
			return true
		}
	}
	return false
}

func checkActiveDisplayManagerRefusal(ctx context.Context, host sys.Host, cfg config.Config, cards []CardInfo, opts Options) error {
	if !needsDisplayManagerGuard(cfg, cards) || opts.StopDM {
		return nil
	}
	if activeUnit := findActiveDisplayManager(ctx, host); activeUnit != "" {
		return exitErr(ExitRefused,
			"%s is active; re-run with --stop-display-manager to stop it during activation", activeUnit)
	}
	return nil
}

func stopDisplayManagerIfNeeded(ctx context.Context, host sys.Host, opts Options) (bool, error) {
	unit, err := stopActiveDisplayManager(ctx, host, opts)
	return unit != "", err
}

func stopActiveDisplayManager(ctx context.Context, host sys.Host, opts Options) (string, error) {
	activeUnit := findActiveDisplayManager(ctx, host)
	if activeUnit == "" {
		return "", nil
	}
	if !opts.StopDM {
		return "", exitErr(ExitRefused,
			"%s is active; re-run with --stop-display-manager to stop it during activation", activeUnit)
	}
	if opts.DryRun {
		opts.logf("[dry-run] systemctl stop %s", activeUnit)
		return activeUnit, nil
	}
	opts.logf("stopping %s", activeUnit)
	res, err := host.Run(ctx, "systemctl", "stop", activeUnit)
	if err != nil || res.ExitCode != 0 {
		return "", exitErr(ExitFail, "failed to stop %s (exit %d): %s",
			activeUnit, res.ExitCode, strings.TrimSpace(res.Stderr))
	}
	return activeUnit, nil
}

func loadDisplayModules(ctx context.Context, host sys.Host, gpuAllow string, fbdev bool, opts Options) error {
	if gpuAllow == "" {
		return exitErr(ExitRefused, "refusing to load nvidia_modeset/nvidia_drm with empty gpu_allow")
	}
	if err := loadKernelModule(ctx, host, "nvidia_modeset", []string{"gpu_allow=" + gpuAllow}, opts); err != nil {
		return err
	}
	// Desktop mode uses fbdev=0: nvidia-drm's fbdev console is known to hang
	// VT switches / Xorg on some kernels, and the desktop itself provides the
	// display. Console mode keeps fbdev=1 so the text TTY stays visible.
	fbdevArg := "fbdev=0"
	wantFBDev := "N"
	if fbdev {
		fbdevArg = "fbdev=1"
		wantFBDev = "Y"
	}
	if moduleLoaded(host, "nvidia_drm") {
		if curFBDev, err := sys.ReadTrimmed(host, host.SysfsPath("module", "nvidia_drm", "parameters", "fbdev")); err == nil && curFBDev != "" {
			curOn := curFBDev == "Y" || curFBDev == "1"
			if curOn != fbdev {
				opts.warnf("nvidia_drm is already loaded with fbdev=%s (want %s for %s); reboot to apply the new fbdev mode",
					curFBDev, wantFBDev, fbdevArg)
			}
		}
		if curModeset, err := sys.ReadTrimmed(host, host.SysfsPath("module", "nvidia_drm", "parameters", "modeset")); err == nil && curModeset != "" && curModeset != "Y" && curModeset != "1" {
			opts.warnf("nvidia_drm is already loaded with modeset=%s (want Y); reboot to apply modeset=1", curModeset)
		}
	}
	return loadKernelModule(ctx, host, "nvidia_drm", []string{"modeset=1", fbdevArg, "gpu_allow=" + gpuAllow}, opts)
}

func hostHasDisplayModules(ctx context.Context, host sys.Host) bool {
	if moduleLoaded(host, "nvidia_modeset") {
		return true
	}
	res, err := host.Run(ctx, "modinfo", "nvidia_modeset")
	return err == nil && res.ExitCode == 0
}

// nvidiaCapabilityProcPaths lists /proc/driver/nvidia/capabilities/* entries
// whose /dev/nvidia-caps/nvidia-cap* nodes should be provisioned non-fatally
// via nvidia-modprobe -f when exposed by the loaded driver.
var nvidiaCapabilityProcPaths = []string{
	"mig/config",
	"mig/monitor",
	"profiler-device",
	"profiler-context",
	"fabric-imex-mgmt",
}

// nvidiaGPUDeviceMinors returns sorted unique NVIDIA GPU minor numbers (0..254)
// parsed from /proc/driver/nvidia/gpus/*/information.
func nvidiaGPUDeviceMinors(host sys.Host) []int {
	gpusDir := host.ProcPath("driver", "nvidia", "gpus")
	entries, err := host.ReadDir(gpusDir)
	if err != nil {
		return nil
	}
	seen := make(map[int]bool, len(entries))
	var minors []int
	for _, de := range entries {
		data, err := host.ReadFile(filepath.Join(gpusDir, de.Name(), "information"))
		if err != nil {
			continue
		}
		for _, line := range strings.Split(string(data), "\n") {
			k, v, ok := strings.Cut(line, ":")
			if !ok || strings.TrimSpace(k) != "Device Minor" {
				continue
			}
			n, err := strconv.Atoi(strings.TrimSpace(v))
			if err == nil && n >= 0 && n < 255 && !seen[n] {
				seen[n] = true
				minors = append(minors, n)
			}
			break
		}
	}
	sort.Ints(minors)
	return minors
}

// parseCapDeviceFileMinor extracts DeviceFileMinor from a /proc/driver/nvidia/capabilities/*
// file, returning (minor, true) if present and valid.
func parseCapDeviceFileMinor(data []byte) (int, bool) {
	for _, line := range strings.Split(string(data), "\n") {
		k, v, ok := strings.Cut(line, ":")
		if !ok || strings.TrimSpace(k) != "DeviceFileMinor" {
			continue
		}
		n, err := strconv.Atoi(strings.TrimSpace(v))
		if err == nil && n >= 0 {
			return n, true
		}
	}
	return 0, false
}

// ensureDeviceNodes creates missing /dev/nvidia* device nodes (including
// /dev/nvidiactl, /dev/nvidia<minor>, /dev/nvidia-modeset, /dev/nvidia-uvm*,
// and /dev/nvidia-caps/nvidia-cap*) using NVIDIA's nvidia-modprobe. Kernel
// modules do not create class devices for UVM, modeset, or capability nodes,
// so running nvidia-modprobe after loading them ensures host CUDA, MIG,
// profiling, and containers find the nodes on boot. Non-fatal on failure.
func ensureDeviceNodes(ctx context.Context, host sys.Host, cfg config.Config, opts Options) {
	nvidiaLoaded := moduleLoaded(host, "nvidia")
	modesetActive := moduleLoaded(host, "nvidia_modeset")
	if !nvidiaLoaded && !cfg.HostCUDA && !cfg.KeepBootDisplay() && !modesetActive {
		return
	}
	if opts.DryRun {
		if cfg.KeepBootDisplay() || modesetActive {
			opts.logf("[dry-run] nvidia-modprobe -c 255 -m")
		} else if nvidiaLoaded {
			opts.logf("[dry-run] nvidia-modprobe -c 255")
		}
		if cfg.HostCUDA {
			opts.logf("[dry-run] nvidia-modprobe -u -c 0")
		}
		return
	}

	nodeMissing := func(logical string) bool {
		_, err := host.Stat(rootRel(host, logical))
		return err != nil
	}

	_, modprobeErr := host.LookPath("nvidia-modprobe")
	hasModprobe := modprobeErr == nil

	var coreArgs []string
	if moduleLoaded(host, "nvidia") && nodeMissing("/dev/nvidiactl") {
		coreArgs = append(coreArgs, "-c", "255")
	}
	if (cfg.KeepBootDisplay() || modesetActive) && modesetActive && nodeMissing("/dev/nvidia-modeset") {
		coreArgs = append(coreArgs, "-m")
	}
	if len(coreArgs) > 0 && hasModprobe {
		res, err := host.Run(ctx, "nvidia-modprobe", coreArgs...)
		if err != nil || res.ExitCode != 0 {
			opts.warnf("nvidia-modprobe %s failed (exit %d): %s",
				strings.Join(coreArgs, " "), res.ExitCode, strings.TrimSpace(res.Stderr))
		}
	}

	// Provision per-GPU /dev/nvidia<minor> nodes when nvidia is loaded.
	if moduleLoaded(host, "nvidia") && hasModprobe {
		for _, minor := range nvidiaGPUDeviceMinors(host) {
			devPath := fmt.Sprintf("/dev/nvidia%d", minor)
			if !nodeMissing(devPath) {
				continue
			}
			res, err := host.Run(ctx, "nvidia-modprobe", "-c", strconv.Itoa(minor))
			if err != nil || res.ExitCode != 0 {
				opts.warnf("nvidia-modprobe -c %d failed (exit %d): %s",
					minor, res.ExitCode, strings.TrimSpace(res.Stderr))
			}
		}

		// Provision /dev/nvidia-caps/nvidia-cap* nodes for MIG config/monitor,
		// non-root profiling, and IMEX when exposed in /proc/driver/nvidia/capabilities.
		for _, rel := range nvidiaCapabilityProcPaths {
			procHostPath := host.ProcPath("driver", "nvidia", "capabilities", rel)
			data, err := host.ReadFile(procHostPath)
			if err != nil {
				continue
			}
			if capMinor, ok := parseCapDeviceFileMinor(data); ok {
				if !nodeMissing(fmt.Sprintf("/dev/nvidia-caps/nvidia-cap%d", capMinor)) {
					continue
				}
			} else if !nodeMissing("/dev/nvidia-caps") {
				continue
			}
			procArg := "/proc/driver/nvidia/capabilities/" + rel
			res, err := host.Run(ctx, "nvidia-modprobe", "-f", procArg)
			if err != nil || res.ExitCode != 0 {
				opts.warnf("nvidia-modprobe -f %s failed (exit %d): %s",
					procArg, res.ExitCode, strings.TrimSpace(res.Stderr))
			}
		}
	}

	if cfg.HostCUDA && (nodeMissing("/dev/nvidia-uvm") || nodeMissing("/dev/nvidia-uvm-tools")) {
		if hasModprobe {
			res, err := host.Run(ctx, "nvidia-modprobe", "-u", "-c", "0")
			if err != nil || res.ExitCode != 0 {
				opts.warnf("nvidia-modprobe -u -c 0 failed (exit %d): %s",
					res.ExitCode, strings.TrimSpace(res.Stderr))
			}
		} else {
			opts.warnf("nvidia-modprobe not found; /dev/nvidia-uvm was not created automatically")
		}
	}
}

func isProxmoxHost(host sys.Host) bool {
	if _, err := host.Stat(rootRel(host, "/usr/share/perl5/PVE/QemuServer.pm")); err == nil {
		return true
	}
	if _, err := host.Stat(rootRel(host, "/etc/pve/qemu-server")); err == nil {
		return true
	}
	return false
}

// writeBootDisplayOffScreenNote writes the final notice to /dev/tty0 before a boot GPU's
// firmware framebuffer is released or taken over with host_display=off (D152).
// Best effort: missing or unwritable /dev/tty0 never aborts activation or creates a bogus file.
func writeBootDisplayOffScreenNote(host sys.Host, card CardInfo, opts Options) {
	reach := "Reach this host over SSH."
	if isProxmoxHost(host) {
		reach = "Reach this host over SSH or the Proxmox VE web interface (https://<this host's address>:8006)."
	} else if sys.IsUnraid(host) {
		reach = "Reach this host over SSH or the Unraid WebGUI."
	}
	note := fmt.Sprintf(
		"\n\ngeforce-sriov: GPU %s now runs virtual machines, so the host display is off.\n%s\nTo keep the screen on this GPU: sudo geforce-sriov setup --host-display console (or desktop).\n",
		card.BDF, reach,
	)
	if opts.DryRun {
		opts.logf("[dry-run] %s: would write host-display-off notice to /dev/tty0 before releasing framebuffer", card.BDF)
		return
	}
	tty0 := rootRel(host, "/dev/tty0")
	if _, err := host.Stat(tty0); err != nil {
		opts.logf("%s: skipping /dev/tty0 screen notice (%v); activation continues", card.BDF, err)
		return
	}
	if err := host.WriteFile(tty0, []byte(note), 0o600); err != nil {
		opts.warnf("%s: could not write host-display-off notice to /dev/tty0 (%v); activation continues", card.BDF, err)
	}
}

// hasActiveFirmwareFB reports whether a firmware framebuffer (simplefb/efifb)
// is active on card and not yet replaced by nvidia-drm.
func hasActiveFirmwareFB(host sys.Host, card CardInfo) bool {
	if len(boundFirmwareFBs(host, card)) > 0 {
		return true
	}
	if name, err := sys.ReadTrimmed(host, host.SysfsPath("class", "graphics", "fb0", "name")); err == nil && name != "" {
		if !strings.HasPrefix(name, "nvidia-drmdrmfb") {
			return true
		}
	}
	return false
}

// boundFirmwareFBs returns bound simple-framebuffer.* / efi-framebuffer.* platform device names
// attached directly to card's PCI device, or nil if nvidia-drm already owns fb0 or none are bound.
func boundFirmwareFBs(host sys.Host, card CardInfo) []string {
	if name, err := sys.ReadTrimmed(host, host.SysfsPath("class", "graphics", "fb0", "name")); err == nil {
		if strings.HasPrefix(name, "nvidia-drmdrmfb") {
			return nil // nvidia-drm already owns fb0
		}
	}

	pfReal, err := host.Realpath(host.SysfsPath("bus", "pci", "devices", card.BDF.String()))
	if err != nil {
		return nil
	}
	platDir := host.SysfsPath("bus", "platform", "devices")
	entries, err := host.ReadDir(platDir)
	if err != nil {
		return nil
	}
	var out []string
	for _, de := range entries {
		name := de.Name()
		if !strings.HasPrefix(name, "simple-framebuffer.") && !strings.HasPrefix(name, "efi-framebuffer.") {
			continue
		}
		real, err := host.Realpath(filepath.Join(platDir, name))
		if err != nil || filepath.Dir(real) != pfReal {
			continue
		}
		drvLink := filepath.Join(platDir, name, "driver")
		if _, err := host.Readlink(drvLink); err != nil {
			continue // already unbound
		}
		out = append(out, name)
	}
	return out
}

// handoffFirmwareFB releases a simple-framebuffer platform device bound to card's PCI device
// before removing/rescanning the boot display GPU. When host_display=off, it writes a final
// notice to /dev/tty0 first so the frozen monitor explains how to reach the host (D152).
func handoffFirmwareFB(host sys.Host, cfg config.Config, card CardInfo, opts Options) error {
	fbs := boundFirmwareFBs(host, card)
	if len(fbs) == 0 {
		return nil
	}
	if !cfg.KeepBootDisplay() {
		writeBootDisplayOffScreenNote(host, card, opts)
	}
	platDir := host.SysfsPath("bus", "platform", "devices")
	for _, name := range fbs {
		if opts.DryRun {
			opts.logf("[dry-run] %s: would release firmware framebuffer %s", card.BDF, name)
			return nil
		}
		unbind := filepath.Join(platDir, name, "driver", "unbind")
		opts.logf("%s: releasing firmware framebuffer %s", card.BDF, name)
		if err := host.WriteFile(unbind, []byte(name), 0o644); err != nil {
			opts.warnf("%s: releasing firmware framebuffer %s failed: %v", card.BDF, name, err)
		}
	}
	return nil
}
