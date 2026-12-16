package activate

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/noon-at-cgn/geforce-sriov/internal/config"
	"github.com/noon-at-cgn/geforce-sriov/internal/devices"
	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
)

// LivepatchPlan holds the exact geforce_sriov module parameters derived from
// hardware capabilities and D194 per-card eligibility (devices.PlanMechs).
type LivepatchPlan struct {
	BDFs          []devices.BDF
	VFs           int
	BlackwellBDFs []devices.BDF
	BlackwellVFs  int
	PFVFs         []string
	ARI           bool
	MSIX          bool
	AnyLivepatch  bool
	AnyIdentity   bool
	CardPlans     map[devices.BDF]devices.MechPlan
}

// PlanLivepatch computes D194 mechanism plans for every selected card and derives
// the minimal geforce_sriov livepatch module parameters (including B2 blackwell_vfs=1..32).
func PlanLivepatch(cfg config.Config, cards []CardInfo) LivepatchPlan {
	lp := LivepatchPlan{
		ARI:       cfg.ARI,
		MSIX:      cfg.MSIX,
		CardPlans: make(map[devices.BDF]devices.MechPlan, len(cards)),
	}

	var hiddenVFs []int
	var bwVFs []int

	for _, c := range cards {
		want := cfg.VFsFor(c.BDF)
		force := cfg.ForceFor(c.BDF)
		mp := devices.PlanMechs(c.CardCaps(), want, force)
		lp.CardPlans[c.BDF] = mp

		if mp.UseIdentity {
			lp.AnyIdentity = true
		}
		if mp.UseLivepatch {
			lp.BDFs = append(lp.BDFs, c.BDF)
			hiddenVFs = append(hiddenVFs, mp.LivepatchVFs)
		} else if mp.UseVFCount {
			lp.BlackwellBDFs = append(lp.BlackwellBDFs, c.BDF)
			bwVFs = append(bwVFs, mp.LivepatchVFs)
		}
	}

	if len(lp.BDFs) > 0 {
		lp.VFs = hiddenVFs[0]
		for i, n := range hiddenVFs {
			if n != lp.VFs {
				lp.PFVFs = append(lp.PFVFs, fmt.Sprintf("%s=%d", lp.BDFs[i], n))
			}
		}
	}
	if len(lp.BlackwellBDFs) > 0 {
		// B2 fix: allow 1..32 uniformly (including blackwell_vfs=1).
		lp.BlackwellVFs = bwVFs[0]
		for i, n := range bwVFs {
			if n != lp.BlackwellVFs {
				lp.PFVFs = append(lp.PFVFs, fmt.Sprintf("%s=%d", lp.BlackwellBDFs[i], n))
			}
		}
	}
	sort.Strings(lp.PFVFs)
	lp.AnyLivepatch = len(lp.BDFs) > 0 || len(lp.BlackwellBDFs) > 0
	return lp
}

// NeedsVGPUDHook reports whether nvidia-vgpud requires LD_PRELOAD=libgeforce_sriov.so:
// either because at least one selected card needs PCI device-ID spoofing (AnyIdentity),
// or because the scaled vgpuConfig.xml / vgpud-type-table.env uses synthetic subsystem
// ID overrides (GEFORCE_SRIOV_SUBSYSTEM_<addr>) that hook/gs_hook.c presents even for
// native target PCI ID cards (0x2230, 0x26b1, 0x2bb5).
func (p LivepatchPlan) NeedsVGPUDHook(host sys.Host) bool {
	return p.AnyIdentity || vgpudTypeTableNeedsHook(host)
}

// ModprobeArgs formats the exact kernel parameter list for `modprobe geforce_sriov`.
// Standard-chain VF-count PFs are emitted via vfcount_bdfs=/vfcount_vfs= (never
// alongside the legacy blackwell_* aliases, which geforce_sriov.c rejects with -EINVAL).
func (p LivepatchPlan) ModprobeArgs() []string {
	args := []string{"geforce_sriov"}
	if len(p.BDFs) > 0 {
		args = append(args, "bdfs="+joinBDFs(p.BDFs))
		args = append(args, fmt.Sprintf("vfs=%d", p.VFs))
	}
	if len(p.BlackwellBDFs) > 0 {
		args = append(args, "vfcount_bdfs="+joinBDFs(p.BlackwellBDFs))
		args = append(args, fmt.Sprintf("vfcount_vfs=%d", p.BlackwellVFs))
	}
	if len(p.BDFs) > 0 || len(p.BlackwellBDFs) > 0 {
		args = append(args, fmt.Sprintf("ari=%d", boolInt(p.ARI)))
		args = append(args, fmt.Sprintf("msix=%d", boolInt(p.MSIX)))
	}
	if len(p.PFVFs) > 0 {
		args = append(args, "pf_vfs="+strings.Join(p.PFVFs, ","))
	}
	return args
}

// RunLivepatch implements `geforce-sriov livepatch [--load-driver]`.
func RunLivepatch(ctx context.Context, host sys.Host, cfg config.Config, opts Options) error {
	opts = opts.withDefaults()

	if hasKernelSkip(host) {
		opts.logf("geforce_sriov.skip is set on the kernel command line; skipping livepatch")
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

	if opts.LoadDriver && !opts.DryRun && opts.BeforeLoadDriver != nil {
		opts.BeforeLoadDriver(ctx)
	}

	cards := make([]CardInfo, len(cfg.BDFs))
	for i, bdf := range cfg.BDFs {
		cards[i] = InspectCard(host, bdf)
	}
	plan := PlanLivepatch(cfg, cards)

	if _, err := ensureLivepatch(ctx, host, cards, plan, opts); err != nil {
		return err
	}

	if opts.LoadDriver {
		syncPreLoadModprobe(host, cfg, cards, opts)
		if err := loadKernelModule(ctx, host, "nvidia", nil, opts); err != nil {
			return err
		}
		if err := checkGSPOff(host); err != nil {
			return err
		}
		if err := loadKernelModule(ctx, host, "nvidia_vgpu_vfio", nil, opts); err != nil {
			return err
		}
		if cfg.HostCUDA {
			if err := loadKernelModule(ctx, host, "nvidia_uvm", []string{nvidiaUVMDisableHMMParam}, opts); err != nil {
				return err
			}
		}
	}
	return nil
}

// AnyHostPFHasActiveVFs reports whether ANY NVIDIA PF on the host — across
// extraCards, extraBDFs, all PCI GPUs discovered via ScanNVIDIAGPUs, and any
// BDF currently listed in /sys/module/geforce_sriov/parameters/{bdfs,vfcount_bdfs,
// blackwell_bdfs,vf_bdfs} — currently has sriov_numvfs > 0.
// Unloading or reloading geforce_sriov while any GPU has active VFs would strip
// PCI config-space virtualization out from under live VFs even when that GPU is
// no longer selected in config.
func AnyHostPFHasActiveVFs(host sys.Host, extraCards []CardInfo, extraBDFs ...devices.BDF) (bool, devices.BDF, int) {
	seen := make(map[devices.BDF]bool)
	knownNumVFs := make(map[devices.BDF]int)
	var bdfs []devices.BDF
	addBDF := func(b devices.BDF, numVFs int) {
		if b == (devices.BDF{}) {
			return
		}
		if numVFs > knownNumVFs[b] {
			knownNumVFs[b] = numVFs
		}
		if !seen[b] {
			seen[b] = true
			bdfs = append(bdfs, b)
		}
	}

	for _, c := range extraCards {
		addBDF(c.BDF, c.NumVFs)
	}
	for _, b := range extraBDFs {
		addBDF(b, 0)
	}
	for _, c := range ScanNVIDIAGPUs(host) {
		addBDF(c.BDF, c.NumVFs)
	}
	for _, param := range []string{"bdfs", "vfcount_bdfs", "blackwell_bdfs", "vf_bdfs"} {
		raw, err := sys.ReadTrimmed(host, host.SysfsPath("module", "geforce_sriov", "parameters", param))
		if err != nil || raw == "" {
			continue
		}
		for _, tok := range strings.Split(raw, ",") {
			tok = strings.TrimSpace(tok)
			if tok == "" {
				continue
			}
			if b, err := devices.ParseBDF(tok); err == nil {
				addBDF(b, 0)
			}
		}
	}

	sort.Slice(bdfs, func(i, j int) bool { return bdfs[i].Compare(bdfs[j]) < 0 })
	for _, b := range bdfs {
		if n := knownNumVFs[b]; n > 0 {
			return true, b, n
		}
		devDir := host.SysfsPath("bus", "pci", "devices", b.String())
		if nv, ok := readUintAttr(host, devDir, "sriov_numvfs"); ok && nv > 0 {
			return true, b, int(nv)
		}
	}
	return false, devices.BDF{}, 0
}

func allHostPFsZeroVFs(host sys.Host, cards []CardInfo) (bool, devices.BDF, int) {
	if busy, bdf, n := AnyHostPFHasActiveVFs(host, cards); busy {
		return false, bdf, n
	}
	return true, devices.BDF{}, 0
}

func ensureLivepatch(ctx context.Context, host sys.Host, cards []CardInfo, plan LivepatchPlan, opts Options) (bool, error) {
	if !plan.AnyLivepatch {
		if !moduleLoaded(host, "geforce_sriov") {
			opts.logf("no selected GPU needs the geforce_sriov helper; skipping modprobe")
			return false, nil
		}
		if idle, busyBDF, numVFs := allHostPFsZeroVFs(host, cards); !idle {
			opts.warnf("geforce_sriov is loaded while no longer needed, but %s has %d active VF(s); unload applies at the next reboot", busyBDF, numVFs)
			return false, nil
		}
		if opts.DryRun {
			opts.logf("[dry-run] modprobe -r geforce_sriov")
			return false, nil
		}
		opts.logf("modprobe -r geforce_sriov")
		res, err := host.Run(ctx, "modprobe", "-r", "geforce_sriov")
		if err != nil || res.ExitCode != 0 {
			opts.warnf("modprobe -r geforce_sriov failed (exit %d: %s); unload applies at the next reboot",
				res.ExitCode, strings.TrimSpace(res.Stderr))
			return false, nil
		}
		opts.logf("unloaded geforce_sriov (no selected GPU needs it)")
		return true, nil
	}

	reloaded := false
	if moduleLoaded(host, "geforce_sriov") {
		if ok, diff := VerifyLivepatchParams(host, plan); ok {
			opts.logf("geforce_sriov helper already loaded with matching parameters")
			return false, nil
		} else {
			idle, busyBDF, numVFs := allHostPFsZeroVFs(host, cards)
			if !idle {
				opts.warnf("geforce_sriov is already loaded with different parameters (%s) while %s has %d VF(s) enabled; new settings apply at the next reboot",
					diff, busyBDF, numVFs)
				return false, nil
			}
			if opts.DryRun {
				opts.logf("[dry-run] modprobe -r geforce_sriov && modprobe %s", strings.Join(plan.ModprobeArgs(), " "))
				return false, nil
			}
			opts.logf("geforce_sriov parameters changed (%s); reloading cleanly (all host NVIDIA PFs have sriov_numvfs=0)", diff)
			res, err := host.Run(ctx, "modprobe", "-r", "geforce_sriov")
			if err != nil || res.ExitCode != 0 {
				opts.warnf("geforce_sriov is already loaded with different parameters (%s) and modprobe -r failed (exit %d: %s); new settings apply at the next reboot",
					diff, res.ExitCode, strings.TrimSpace(res.Stderr))
				return false, nil
			}
			reloaded = true
		}
	}

	args := plan.ModprobeArgs()
	if opts.DryRun {
		opts.logf("[dry-run] modprobe %s", strings.Join(args, " "))
		return false, nil
	}

	extendTimeout(host, opts.TransitionWait)
	opts.logf("modprobe %s", strings.Join(args, " "))
	res, err := host.Run(ctx, "modprobe", args...)
	if err != nil || res.ExitCode != 0 {
		return reloaded, exitErr(ExitFail, "modprobe %s failed (exit %d): %s",
			strings.Join(args, " "), res.ExitCode, strings.TrimSpace(res.Stderr))
	}

	if err := waitLivepatchTransition(host, opts); err != nil {
		return reloaded, err
	}
	if ok, diff := VerifyLivepatchParams(host, plan); !ok {
		return reloaded, exitErr(ExitFail, "geforce_sriov loaded with unexpected parameters (%s)", diff)
	}
	return reloaded, nil
}

func waitLivepatchTransition(host sys.Host, opts Options) error {
	transPath := host.SysfsPath("kernel", "livepatch", "geforce_sriov", "transition")
	if _, err := host.Stat(transPath); err != nil {
		return nil // livepatch transition attr absent (e.g. non-klp test stub)
	}
	deadline := host.Now().Add(opts.TransitionWait)
	for {
		val, err := sys.ReadTrimmed(host, transPath)
		if err == nil && val == "0" {
			return nil
		}
		if !host.Now().Before(deadline) {
			return exitErr(ExitFail, "geforce_sriov livepatch transition did not finish within %s (last=%q)",
				opts.TransitionWait, val)
		}
		host.Sleep(opts.PollInterval)
	}
}

// VerifyLivepatchParams checks /sys/module/geforce_sriov/parameters/* against plan.
func VerifyLivepatchParams(host sys.Host, plan LivepatchPlan) (bool, string) {
	readParam := func(name string) string {
		v, err := sys.ReadTrimmed(host, host.SysfsPath("module", "geforce_sriov", "parameters", name))
		if err != nil {
			return ""
		}
		return v
	}

	var diffs []string
	checkStr := func(name, want string) {
		got := readParam(name)
		if got != want {
			diffs = append(diffs, fmt.Sprintf("%s=%q want %q", name, got, want))
		}
	}
	checkInt := func(name string, want int) {
		got := readParam(name)
		if got != strconv.Itoa(want) {
			diffs = append(diffs, fmt.Sprintf("%s=%q want %d", name, got, want))
		}
	}
	checkBool := func(name string, want bool) {
		got := strings.ToUpper(readParam(name))
		wantY := "N"
		if want {
			wantY = "Y"
		}
		if got != wantY && got != strconv.Itoa(boolInt(want)) {
			diffs = append(diffs, fmt.Sprintf("%s=%q want %s", name, got, wantY))
		}
	}

	if len(plan.BDFs) > 0 {
		checkStr("bdfs", joinBDFs(plan.BDFs))
		checkInt("vfs", plan.VFs)
	} else {
		checkStr("bdfs", "")
	}
	if len(plan.BlackwellBDFs) > 0 {
		wantBDFs := joinBDFs(plan.BlackwellBDFs)
		vfBDFs := readParam("vfcount_bdfs")
		bwBDFs := readParam("blackwell_bdfs")
		switch {
		case vfBDFs != "" && bwBDFs != "":
			diffs = append(diffs, fmt.Sprintf("both vfcount_bdfs=%q and blackwell_bdfs=%q set", vfBDFs, bwBDFs))
		case vfBDFs == wantBDFs || bwBDFs == wantBDFs:
			// matched either generalized vfcount_bdfs or legacy alias blackwell_bdfs
		default:
			got := vfBDFs
			if got == "" {
				got = bwBDFs
			}
			diffs = append(diffs, fmt.Sprintf("vfcount_bdfs=%q want %q", got, wantBDFs))
		}

		wantVFs := strconv.Itoa(plan.BlackwellVFs)
		vfVFs := readParam("vfcount_vfs")
		bwVFs := readParam("blackwell_vfs")
		switch {
		case vfVFs != "" && vfVFs != "0" && bwVFs != "" && bwVFs != "0":
			diffs = append(diffs, fmt.Sprintf("both vfcount_vfs=%q and blackwell_vfs=%q set", vfVFs, bwVFs))
		case vfVFs == wantVFs || bwVFs == wantVFs:
			// matched either generalized vfcount_vfs or legacy alias blackwell_vfs
		default:
			got := vfVFs
			if got == "" || (got == "0" && bwVFs != "") {
				got = bwVFs
			}
			diffs = append(diffs, fmt.Sprintf("vfcount_vfs=%q want %d", got, plan.BlackwellVFs))
		}
	} else {
		checkStr("vfcount_bdfs", "")
		checkStr("blackwell_bdfs", "")
	}
	if len(plan.BDFs) > 0 || len(plan.BlackwellBDFs) > 0 {
		checkBool("ari", plan.ARI)
		checkBool("msix", plan.MSIX)
	}
	if len(plan.PFVFs) > 0 {
		checkStr("pf_vfs", strings.Join(plan.PFVFs, ","))
	} else {
		checkStr("pf_vfs", "")
	}

	if len(diffs) > 0 {
		return false, strings.Join(diffs, "; ")
	}
	return true, ""
}

func loadKernelModule(ctx context.Context, host sys.Host, name string, params []string, opts Options) error {
	if moduleLoaded(host, name) {
		return nil
	}
	args := append([]string{name}, params...)
	if opts.DryRun {
		opts.logf("[dry-run] modprobe %s", strings.Join(args, " "))
		return nil
	}
	opts.logf("modprobe %s", strings.Join(args, " "))
	res, err := host.Run(ctx, "modprobe", args...)
	if err != nil || res.ExitCode != 0 {
		return exitErr(ExitFail, "modprobe %s failed (exit %d): %s",
			strings.Join(args, " "), res.ExitCode, strings.TrimSpace(res.Stderr))
	}
	return nil
}

func joinBDFs(bdfs []devices.BDF) string {
	parts := make([]string, len(bdfs))
	for i, b := range bdfs {
		parts[i] = b.String()
	}
	return strings.Join(parts, ",")
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
