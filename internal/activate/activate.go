package activate

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"time"

	"github.com/noon-at-cgn/geforce-sriov/internal/config"
	"github.com/noon-at-cgn/geforce-sriov/internal/devices"
	"github.com/noon-at-cgn/geforce-sriov/internal/driver"
	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
)

// Process exit codes matching cmd/geforce-sriov contract.
const (
	ExitOK        = 0
	ExitFail      = 1
	ExitUsage     = 2
	ExitRefused   = 3
	ExitBusy      = 4
	ExitColdCycle = 5
)

// ExitError carries a specific CLI exit code alongside a human-readable message.
type ExitError struct {
	Code int
	Msg  string
	Err  error
}

func (e *ExitError) Error() string {
	if e.Err != nil && e.Msg != "" {
		return fmt.Sprintf("%s: %v", e.Msg, e.Err)
	}
	if e.Msg != "" {
		return e.Msg
	}
	if e.Err != nil {
		return e.Err.Error()
	}
	return fmt.Sprintf("exit status %d", e.Code)
}

func (e *ExitError) Unwrap() error { return e.Err }

func exitErr(code int, format string, args ...any) error {
	return &ExitError{Code: code, Msg: fmt.Sprintf(format, args...)}
}

// Stage selects which slice of the activation pipeline Run executes.
type Stage int

const (
	StageFull          Stage = iota // Complete activation (manual / setup)
	StageBeforeDaemons              // Boot phase 1: livepatch, PCI, driver, VFs, drop-in, type table
	StageAfterDaemons               // Boot phase 2: VF power/types/FRL/scheduler, display/CUDA, finish
)

// Options controls activation, livepatch, and dry-run behavior.
type Options struct {
	DryRun     bool
	Force      bool
	Stage      Stage
	StopDM     bool
	ClearLock  bool
	LoadDriver bool // Used by RunLivepatch (--load-driver)
	Out        io.Writer
	ErrOut     io.Writer

	BinDir   string // Defaults to /usr/local/bin
	HookPath string // Defaults to /usr/local/lib/geforce-sriov/libgeforce_sriov.so

	// Optional callback wired by caller to regenerate scaled vgpuConfig.xml before daemons.
	GenerateTypeTable func(ctx context.Context) error

	// Optional callback wired by caller to run boot auto-rebuild right before loading nvidia.
	BeforeLoadDriver func(ctx context.Context)

	// Bounded wait durations (zero uses production defaults; FakeHost.Sleep is instant).
	PollInterval    time.Duration
	TransitionWait  time.Duration
	RescanWait      time.Duration
	EnableRetryWait time.Duration
	VFSettleWait    time.Duration
	VFBindWait      time.Duration
	VFTypesWait     time.Duration
	VFActiveWait    time.Duration
}

func (o Options) withDefaults() Options {
	if o.Out == nil {
		o.Out = io.Discard
	}
	if o.ErrOut == nil {
		o.ErrOut = o.Out
	}
	if o.BinDir == "" {
		o.BinDir = "/usr/local/bin"
	}
	if o.HookPath == "" {
		o.HookPath = "/usr/local/lib/geforce-sriov/libgeforce_sriov.so"
	}
	if o.PollInterval <= 0 {
		o.PollInterval = 250 * time.Millisecond
	}
	if o.TransitionWait <= 0 {
		o.TransitionWait = 10 * time.Second
	}
	if o.RescanWait <= 0 {
		o.RescanWait = 5 * time.Second
	}
	if o.EnableRetryWait <= 0 {
		o.EnableRetryWait = 30 * time.Second
	}
	if o.VFSettleWait == 0 {
		o.VFSettleWait = 500 * time.Millisecond
	} else if o.VFSettleWait < 0 {
		o.VFSettleWait = 0
	}
	if o.VFBindWait <= 0 {
		o.VFBindWait = 15 * time.Second
	}
	if o.VFTypesWait <= 0 {
		o.VFTypesWait = 15 * time.Second
	}
	if o.VFActiveWait <= 0 {
		o.VFActiveWait = 5 * time.Second
	}
	return o
}

func (o Options) logf(format string, args ...any) {
	fmt.Fprintf(o.Out, format+"\n", args...)
}

func (o Options) warnf(format string, args ...any) {
	fmt.Fprintf(o.ErrOut, "geforce-sriov: warning: "+format+"\n", args...)
}

// Run executes sequential, idempotent SR-IOV activation for all GPUs selected in cfg.
func Run(ctx context.Context, host sys.Host, cfg config.Config, opts Options) (retErr error) {
	opts = opts.withDefaults()

	if opts.Stage == StageBeforeDaemons && opts.StopDM {
		return exitErr(ExitUsage, "--stop-display-manager cannot be combined with --before-daemons (display manager would not be restarted until --after-daemons)")
	}
	if hasKernelSkip(host) {
		opts.logf("geforce_sriov.skip is set on the kernel command line; skipping activation")
		return nil
	}
	if len(cfg.BDFs) == 0 {
		return exitErr(ExitRefused, "no GPUs selected in configuration")
	}

	if !opts.DryRun {
		release, err := sys.RunLock(host)
		if err != nil {
			if errors.Is(err, sys.ErrBusy) {
				return &ExitError{Code: ExitBusy, Msg: "another geforce-sriov process is running", Err: err}
			}
			return &ExitError{Code: ExitFail, Msg: "failed to acquire lock", Err: err}
		}
		defer release()
	}

	prevAttemptReason, err := checkPrepareAttempt(host, opts)
	if err != nil {
		return err
	}
	if err := checkPinnedPLMModule(ctx, host, prevAttemptReason, opts); err != nil {
		return err
	}
	if err := checkGSPOff(host); err != nil {
		return err
	}
	warnBuildRecordDrift(host, opts)

	cards := make([]CardInfo, len(cfg.BDFs))
	for i, bdf := range cfg.BDFs {
		cards[i] = InspectCard(host, bdf)
		if !cards[i].Present {
			return exitErr(ExitRefused, "%s: PCI device not found in sysfs", bdf)
		}
		if cards[i].Vendor != devices.VendorNVIDIA {
			return exitErr(ExitRefused, "%s: vendor 0x%04x is not NVIDIA (0x10de)", bdf, cards[i].Vendor)
		}
	}

	activatingPath := rootRel(host, config.ActivatingPath)
	if !opts.DryRun && opts.Stage != StageAfterDaemons {
		if err := host.MkdirAll(filepath.Dir(activatingPath), 0o755); err == nil {
			_ = host.AtomicWriteFile(activatingPath, []byte(fmt.Sprintf("stage=%d\n", opts.Stage)), 0o644)
		}
	}

	dmStoppedUnit := ""
	if !opts.DryRun {
		defer func() {
			if !(opts.Stage == StageBeforeDaemons && retErr == nil) {
				_ = host.Remove(activatingPath)
			}
			if dmStoppedUnit != "" && retErr != nil && sys.HasSystemd(host) {
				if _, err := host.Stat(rootRel(host, config.PrepareAttemptPath)); err != nil {
					opts.logf("restarting %s after activation failure", dmStoppedUnit)
					_, _ = host.Run(ctx, "systemctl", "start", dmStoppedUnit)
				}
			}
		}()
	}

	restoreBridges := func() {}
	defer func() { restoreBridges() }()

	forceRescan := make(map[devices.BDF]bool)

	if opts.Stage == StageFull || opts.Stage == StageBeforeDaemons {
		extendTimeout(host, opts.TransitionWait+opts.RescanWait)

		for i := range cards {
			if err := CheckBAR0Assigned(cards[i]); err != nil {
				return err
			}
		}

		// Refuse (or stop, when --stop-display-manager was passed) an active display
		// manager BEFORE armCardsPreLoadCtx / PLM FLR / PCI rescan / driver load can
		// unbind a live framebuffer or desktop on a selected boot GPU.
		if needsDisplayManagerGuard(cfg, cards) {
			var err error
			dmStoppedUnit, err = stopActiveDisplayManager(ctx, host, opts)
			if err != nil {
				return err
			}
		}

		// D152: Write the host-display-off SSH/WebGUI notice to /dev/tty0 BEFORE
		// armCardsPreLoad, because geforce_sriov_plm calls
		// aperture_remove_conflicting_pci_devices() and tears down efifb/simplefb early.
		// P0-2: Guard laptop GPUs (and d3cold_off hosts) against D3cold/D3hot BEFORE
		// armCardsPreLoad touches BAR0 MMIO (PMC_BOOT_42) or invokes geforce_sriov_plm.
		for i := range cards {
			if !cfg.KeepBootDisplay() && cards[i].BootVGA && hasActiveFirmwareFB(host, cards[i]) {
				writeBootDisplayOffScreenNote(host, cards[i], opts)
			}
			ensureLaptopD3ColdGuard(host, cfg, cards[i], opts)
		}

		// Optional boot auto-rebuild guard BEFORE armCardsPreLoadCtx (modprobe geforce_sriov_plm)
		// and ensureLivepatch (modprobe geforce_sriov), so a freshly booted non-DKMS kernel heals
		// missing helper modules alongside nvidia.ko before attempting to modprobe them.
		if !opts.DryRun && opts.BeforeLoadDriver != nil {
			opts.BeforeLoadDriver(ctx)
		}

		// Pre-load PF BAR1 resize (Ampere/Ada/Blackwell), ARI L0 arming (Ada/Ampere),
		// and VF ReBAR sizing (Ada/Ampere/Blackwell) on unbound PFs before planning
		// geforce_sriov so Ada routes to vfcount_bdfs= and Ampere <=16 VFs skips
		// geforce_sriov.ko completely.
		var (
			rebarRescan map[devices.BDF]bool
			err         error
		)
		rebarRescan, restoreBridges, err = armCardsPreLoadCtx(ctx, host, cfg, cards, opts)
		if err != nil {
			return err
		}
		for bdf, need := range rebarRescan {
			if need {
				forceRescan[bdf] = true
			}
		}
	}

	lpPlan := PlanLivepatch(cfg, cards)

	vgpudConfigChanged := false
	if opts.Stage == StageFull || opts.Stage == StageBeforeDaemons {
		reloaded, err := ensureLivepatch(ctx, host, cards, lpPlan, opts)
		if err != nil {
			return err
		}
		if reloaded {
			for _, c := range cards {
				if c.NumVFs == 0 {
					forceRescan[c.BDF] = true
				}
			}
		}

		// Inspect and prepare PCI state (BAR0, laptop D3cold, Arm B awake empty-bus rescan,
		// and post-rescan PF BAR1 preservation/re-application before nvidia.ko binds).
		if err := prepareCardsPCIWithRescan(ctx, host, cfg, cards, lpPlan, forceRescan, opts); err != nil {
			return err
		}
		restoreBridges()

		// Sync multi-GPU static-BAR1 modprobe reservation (RMIncreaseRsvdMemorySizeMB)
		// after PF BAR1 resize and BAR0 VRAM reads, right BEFORE modprobe nvidia loads
		// on Boot 1 (for hosts where setup ran before PF BAR1 was resized from 256 MiB).
		syncPreLoadModprobe(host, cfg, cards, opts)

		// Handle firmware framebuffer handoff & load nvidia kernel driver.
		dmStoppedUnit, err = loadDriverForActivationWithDM(ctx, host, cfg, cards, dmStoppedUnit, opts)
		if err != nil {
			return err
		}

		// Best-effort release of unselected non-table NVIDIA GPUs before VFs exist.
		releaseUnselectedGPUs(ctx, host, cfg, opts)

		// Enable VFs via sriov-manage -e (never -d!) and load nvidia_vgpu_vfio.
		if err := enableCardsVFs(ctx, host, cfg, cards, lpPlan, opts); err != nil {
			return err
		}

		vgpudBefore := snapshotVGPUDConfigState(host)

		// Generate scaled vgpuConfig.xml before installing the nvidia-vgpud drop-in so
		// InstallVGPUDDropIn detects any GEFORCE_SRIOV_SUBSYSTEM_* / NV_VGPU_CFG_FILE
		// entries and keeps LD_PRELOAD active even on native target PCI ID cards.
		if opts.GenerateTypeTable != nil {
			if opts.DryRun {
				opts.logf("[dry-run] would generate scaled vgpuConfig.xml type table")
			} else {
				if err := opts.GenerateTypeTable(ctx); err != nil {
					return &ExitError{Code: ExitFail, Msg: "failed to generate vGPU type table", Err: err}
				}
				stampTypeTableBoot(host)
			}
		}

		// Install nvidia-vgpud drop-in (enabling LD_PRELOAD whenever any card needs identity
		// rewrite OR scaled vgpuConfig.xml / GEFORCE_SRIOV_SUBSYSTEM_* overrides are present).
		if err := InstallVGPUDDropIn(ctx, host, len(cfg.BDFs) > 0, lpPlan.NeedsVGPUDHook(host), opts); err != nil {
			return err
		}

		if !opts.DryRun {
			vgpudConfigChanged = !vgpudConfigStateEqual(vgpudBefore, snapshotVGPUDConfigState(host))
		}

		if opts.Stage == StageBeforeDaemons {
			opts.logf("before-daemons activation complete; waiting for vGPU daemons")
			return nil
		}
	}

	if opts.Stage == StageFull {
		if err := ensureDaemonsWithRefresh(ctx, host, cards, vgpudConfigChanged, opts); err != nil {
			return err
		}
	}

	// StageFull or StageAfterDaemons: configure VFs, scheduler, FRL, display/CUDA, finish.
	if err := configureCardsVFs(ctx, host, cfg, cards, opts); err != nil {
		return err
	}
	if err := finishDisplayAndCUDA(ctx, host, cfg, cards, dmStoppedUnit, opts); err != nil {
		return err
	}

	if !opts.DryRun {
		_ = host.Remove(activatingPath)
	}
	opts.logf("activation complete (%d GPU(s) ready)", len(cards))
	return nil
}

// syncPreLoadModprobe updates /etc/modprobe.d/geforce-sriov-registry.conf right
// before modprobe nvidia runs so stale registry options (such as per-device
// headless PF CHID suppression on upgrade or post-resize PF BAR1 P2P settings)
// self-heal before the driver probes.
func syncPreLoadModprobe(host sys.Host, cfg config.Config, cards []CardInfo, opts Options) {
	if opts.DryRun || len(cfg.BDFs) == 0 || moduleLoaded(host, "nvidia") {
		return
	}
	if fi, err := host.Stat(rootRel(host, driver.ModprobeDir)); err != nil || !fi.IsDir() {
		return
	}
	drvCards := make([]driver.CardInfo, 0, len(cards))
	for _, c := range cards {
		drvCards = append(drvCards, driver.CardInfo{
			BDF:        c.BDF,
			Device:     c.Device,
			IsBootGPU:  c.BootVGA,
			FBTotalMiB: c.FBTotalMiB,
			BAR1Size:   c.BAR1Size,
			HWTotalVFs: c.HWTotalVFs,
		})
	}
	driver.PopulateCardsFBTotalMiB(nil, host, drvCards)
	res, err := driver.SyncRegistryModprobe(host, cfg, drvCards...)
	if err != nil {
		opts.warnf("pre-load registry modprobe sync failed: %v", err)
		return
	}
	if res != nil {
		for _, w := range res.Warnings {
			opts.warnf("pre-load registry modprobe sync: %s", w)
		}
		if len(res.Changed) > 0 {
			opts.logf("updated %s before loading nvidia", strings.Join(res.Changed, ", "))
		}
	}
}

// hasKernelSkip reports whether geforce_sriov.skip appears as a standalone parameter in /proc/cmdline.
func hasKernelSkip(host sys.Host) bool {
	cmdline, err := host.Cmdline()
	if err != nil {
		return false
	}
	for _, tok := range strings.Fields(cmdline) {
		if tok == "geforce_sriov.skip" || strings.HasPrefix(tok, "geforce_sriov.skip=") {
			return true
		}
	}
	return false
}

// checkPrepareAttempt handles /var/lib/geforce-sriov/prepare-attempt.
// Auto-ignores records from earlier boots; refuses on same-boot lock unless --force or --clear-lock.
// Returns any same-boot reason that was present prior to clearing so callers
// (notably checkPinnedPLMModule) can preserve a plm-pinned lock if the kernel
// module is still pinned.
func checkPrepareAttempt(host sys.Host, opts Options) (string, error) {
	attemptPath := rootRel(host, config.PrepareAttemptPath)
	activatingPath := rootRel(host, config.ActivatingPath)

	var prevSameBootReason string
	if data, err := host.ReadFile(attemptPath); err == nil {
		rec := config.ParsePrepareAttempt(data)
		curBoot, bootErr := host.BootID()
		if bootErr != nil || rec.BootID == "" || rec.BootID == curBoot {
			prevSameBootReason = rec.Reason
		}
	}

	if opts.ClearLock {
		if opts.DryRun {
			opts.logf("[dry-run] would clear activation lock files")
			return prevSameBootReason, nil
		}
		_ = host.Remove(attemptPath)
		_ = host.Remove(activatingPath)
		opts.logf("cleared activation lock files")
		return prevSameBootReason, nil
	}

	data, err := host.ReadFile(attemptPath)
	if err != nil {
		return "", nil // no stale lock
	}
	rec := config.ParsePrepareAttempt(data)
	curBoot, bootErr := host.BootID()
	if bootErr == nil && rec.BootID != "" && rec.BootID != curBoot {
		if !opts.DryRun {
			_ = host.Remove(attemptPath)
		}
		opts.logf("ignoring prepare-attempt from previous boot (%s)", rec.BootID)
		return "", nil
	}

	if opts.Force {
		opts.warnf("prepare-attempt lock from this boot (%s) overridden by --force", rec.Reason)
		if !opts.DryRun {
			_ = host.Remove(attemptPath)
		}
		return rec.Reason, nil
	}

	if config.IsPLMPinnedReason(rec.Reason) {
		return "", exitErr(ExitColdCycle,
			"activation lock %s is set from this boot (%s); a cold power cycle is required",
			attemptPath, rec.Reason)
	}

	return "", exitErr(ExitColdCycle,
		"activation lock %s is set from this boot (%s); a cold power cycle may be required, or pass --clear-lock / --force",
		attemptPath, rec.Reason)
}

// checkPinnedPLMModule is a top-level, non-bypassable safety guard (never
// skipped by --clear-lock or --force): if geforce_sriov_plm is currently loaded
// and cannot be unloaded cleanly, firmware/DMA remains pinned in the kernel and
// activation MUST abort immediately with ExitColdCycle before any BAR0 access,
// PF BAR1 resize, livepatch reload, PCI rescan, or nvidia module load.
func checkPinnedPLMModule(ctx context.Context, host sys.Host, prevReason string, opts Options) error {
	if !moduleLoaded(host, "geforce_sriov_plm") {
		return nil
	}
	if opts.DryRun {
		return &ExitError{
			Code: ExitColdCycle,
			Msg:  "geforce_sriov_plm is currently loaded in the kernel; if pinned (unquiesced firmware/DMA), a cold power cycle is required before touching GPUs",
			Err:  errPLMModulePinned,
		}
	}
	if ctx == nil {
		ctx = context.Background()
	}
	rmRes, rmErr := host.Run(ctx, "modprobe", "-r", "geforce_sriov_plm")
	unloadFailed := rmErr != nil || rmRes.ExitCode != 0
	if !moduleLoaded(host, "geforce_sriov_plm") && !unloadFailed {
		opts.logf("unloaded leftover geforce_sriov_plm module")
		return nil
	}
	reason := prevReason
	if !config.IsPLMPinnedReason(reason) {
		reason = config.PLMPinnedReasonPrefix + " geforce_sriov_plm pinned in kernel (unquiesced firmware/DMA); cold power cycle required"
	}
	writePrepareAttemptReason(host, reason)
	return plmPinnedError(devices.BDF{}, rmRes, rmErr, true)
}

// checkGSPOff enforces Hard Safety Refusal #4: CPU-RM requires NVreg_EnableGpuFirmware == 0.
func checkGSPOff(host sys.Host) error {
	// Check /proc/driver/nvidia/params when nvidia is loaded.
	if data, err := host.ReadFile(host.ProcPath("driver", "nvidia", "params")); err == nil {
		for _, line := range strings.Split(string(data), "\n") {
			if strings.HasPrefix(line, "EnableGpuFirmware:") {
				val := strings.TrimSpace(strings.TrimPrefix(line, "EnableGpuFirmware:"))
				if val != "0" {
					return exitErr(ExitRefused,
						"NVIDIA driver is loaded with EnableGpuFirmware=%s; CPU-RM requires NVreg_EnableGpuFirmware=0 (GSP off)",
						val)
				}
				return nil
			}
		}
	}
	// Fallback check: /sys/module/nvidia/parameters/NVreg_EnableGpuFirmware.
	if val, err := sys.ReadTrimmed(host, host.SysfsPath("module", "nvidia", "parameters", "NVreg_EnableGpuFirmware")); err == nil {
		if val != "" && val != "0" {
			return exitErr(ExitRefused,
				"NVIDIA driver parameter NVreg_EnableGpuFirmware=%s; CPU-RM requires NVreg_EnableGpuFirmware=0 (GSP off)",
				val)
		}
	}
	return nil
}

// warnBuildRecordDrift checks driver-build metadata and emits non-fatal warnings (Bloat #8 & #9).
func warnBuildRecordDrift(host sys.Host, opts Options) {
	kver, kerr := host.KernelRelease()
	recPath := config.DriverBuildPath
	var data []byte
	var err error
	if kerr == nil && kver != "" {
		perKernel := config.DriverBuildPathForKernel(kver)
		if d, rerr := host.ReadFile(rootRel(host, perKernel)); rerr == nil {
			data = d
			recPath = perKernel
		}
	}
	if data == nil {
		data, err = host.ReadFile(rootRel(host, config.DriverBuildPath))
		if err != nil {
			return
		}
	}
	rec, err := config.ParseBuildRecord(data)
	if err != nil {
		opts.warnf("could not parse %s: %v", recPath, err)
		return
	}
	if kerr == nil && rec.Kernel != "" && rec.Kernel != kver {
		opts.warnf("driver-build record is for kernel %s, running %s (run `sudo geforce-sriov rebuild` if needed)", rec.Kernel, kver)
	}
	if rec.PluginPath != "" && rec.PluginSHA256 != "" {
		if sha, err := sys.FileSHA256(host, rootRel(host, rec.PluginPath)); err == nil && sha != rec.PluginSHA256 {
			opts.warnf("vGPU plugin %s digest differs from driver-build record; proceeding anyway", rec.PluginPath)
		}
	}
}

func extendTimeout(host sys.Host, d time.Duration) {
	const margin = 30 * time.Second
	usec := (d + margin).Microseconds()
	if usec > 0 {
		_ = host.SystemdNotify(fmt.Sprintf("EXTEND_TIMEOUT_USEC=%d", usec))
	}
}

func stampTypeTableBoot(host sys.Host) {
	bootID, err := host.BootID()
	if err != nil {
		return
	}
	p := rootRel(host, config.TypeTableBootPath)
	_ = host.MkdirAll(filepath.Dir(p), 0o755)
	_ = host.AtomicWriteFile(p, []byte(bootID+"\n"), 0o644)
}

// rootRel maps an absolute canonical path (e.g. "/var/lib/geforce-sriov/foo")
// through host.RootPath so FakeHost / custom RootDir work seamlessly.
func rootRel(host sys.Host, absPath string) string {
	trimmed := strings.TrimPrefix(absPath, "/")
	if trimmed == "" {
		return host.RootPath()
	}
	return host.RootPath(trimmed)
}

func moduleLoaded(host sys.Host, name string) bool {
	_, err := host.Stat(host.SysfsPath("module", name))
	return err == nil
}
