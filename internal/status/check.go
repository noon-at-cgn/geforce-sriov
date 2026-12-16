// SPDX-License-Identifier: MIT

package status

import (
	"context"
	"flag"
	"fmt"
	"io"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/noon-at-cgn/geforce-sriov/internal/activate"
	"github.com/noon-at-cgn/geforce-sriov/internal/config"
	"github.com/noon-at-cgn/geforce-sriov/internal/devices"
	"github.com/noon-at-cgn/geforce-sriov/internal/driver"
	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
	"github.com/noon-at-cgn/geforce-sriov/internal/vm"
)

// CheckOptions configures EvaluateCheck and RunCheck.
type CheckOptions struct {
	GPU         string
	DaemonReady bool
	ConfigPath  string
}

// CheckItem describes one individual host or VF readiness check.
type CheckItem struct {
	OK      bool
	Warn    bool
	Subject string
	Detail  string
	Fix     string
}

// CheckResult is the structured result of EvaluateCheck.
type CheckResult struct {
	Ready    bool
	ExitCode int
	Items    []CheckItem
}

// RunCheckArgs parses CLI flags for `geforce-sriov check` and runs RunCheck.
func RunCheckArgs(ctx context.Context, h sys.Host, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("check", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var opts CheckOptions
	fs.StringVar(&opts.GPU, "gpu", "", "check only one GPU PCI address")
	fs.BoolVar(&opts.DaemonReady, "daemon-ready", false, "verify pre-daemon VF readiness (for nvidia-vgpud ExecStartPre)")
	fs.StringVar(&opts.ConfigPath, "config", "", "override config file path")

	if err := fs.Parse(reorderFlags(args, map[string]bool{
		"--gpu":    true,
		"--config": true,
	})); err != nil {
		if err == flag.ErrHelp {
			return ExitOK
		}
		return ExitUsage
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "geforce-sriov check: unexpected argument %q\n", fs.Arg(0))
		fmt.Fprintln(stderr, "Usage: geforce-sriov check [--gpu ADDR] [--daemon-ready]")
		return ExitUsage
	}
	return RunCheck(ctx, h, opts, stdout, stderr)
}

// RunCheck runs read-only readiness checks (no root, no lock).
// Exit codes: 0 ready, 1 not ready, 2 usage error, 3 config error.
func RunCheck(ctx context.Context, h sys.Host, opts CheckOptions, stdout, stderr io.Writer) int {
	return renderCheckResult(EvaluateCheck(ctx, h, opts), opts, stdout, stderr)
}

func renderCheckResult(res CheckResult, opts CheckOptions, stdout, stderr io.Writer) int {
	if res.ExitCode == ExitUsage {
		for _, item := range res.Items {
			if !item.OK {
				fmt.Fprintf(stderr, "geforce-sriov check: %s: %s\n", item.Subject, item.Detail)
			}
		}
		return ExitUsage
	}

	for _, item := range res.Items {
		tag := "OK  "
		if !item.OK {
			if item.Warn {
				tag = "WARN"
			} else {
				tag = "FAIL"
			}
		}
		fmt.Fprintf(stdout, "[%s] %s: %s\n", tag, item.Subject, item.Detail)
		if !item.OK && item.Fix != "" {
			fmt.Fprintf(stdout, "       Fix: %s\n", item.Fix)
		}
	}

	if res.Ready {
		if opts.DaemonReady {
			fmt.Fprintln(stdout, "READY (daemon-ready)")
		} else {
			// UX6 fix: always show VM placeholder so copy-paste does not fail with exit 2.
			fmt.Fprintln(stdout, "READY. Run 'geforce-sriov vm check <VM>' to verify a guest VM's attachment.")
		}
	} else {
		fmt.Fprintln(stdout, "NOT READY")
	}
	return res.ExitCode
}

// EvaluateCheck performs every read-only check without side effects or locks.
func EvaluateCheck(ctx context.Context, h sys.Host, opts CheckOptions) CheckResult {
	ctx = withNvidiaSMITimeoutTracker(ctx)
	var items []CheckItem
	add := func(ok bool, subject, detail, fix string) {
		items = append(items, CheckItem{OK: ok, Subject: subject, Detail: detail, Fix: fix})
	}

	var filterBDF *devices.BDF
	if opts.GPU != "" {
		b, err := devices.ParseBDF(opts.GPU)
		if err != nil {
			add(false, "gpu", fmt.Sprintf("invalid PCI address %q: %v", opts.GPU, err), "")
			return CheckResult{Ready: false, ExitCode: ExitUsage, Items: items}
		}
		filterBDF = &b
	}

	// 1. Kernel skip flag.
	if hasKernelSkip(h) {
		add(false, "boot", "geforce_sriov.skip is set on the kernel command line",
			"reboot without geforce_sriov.skip on the kernel command line")
		return CheckResult{Ready: false, ExitCode: ExitFail, Items: items}
	}
	add(true, "boot", "geforce_sriov.skip is not set", "")

	// 2. Configuration validity (exit 3 on config error).
	cfg, hasCfg, _, cfgErr := loadConfig(h, opts.ConfigPath)
	if cfgErr != nil {
		add(false, "config", cfgErr.Error(), "sudo geforce-sriov setup")
		return CheckResult{Ready: false, ExitCode: ExitRefused, Items: items}
	}
	if !hasCfg || len(cfg.BDFs) == 0 {
		add(false, "config", "no GPUs configured in /etc/geforce-sriov/config", "sudo geforce-sriov setup")
		return CheckResult{Ready: false, ExitCode: ExitRefused, Items: items}
	}
	if filterBDF != nil && !cfg.HasCard(*filterBDF) {
		add(false, "config", fmt.Sprintf("%s is not in selected bdfs", filterBDF.String()),
			fmt.Sprintf("run 'sudo geforce-sriov setup' interactively to add %s, or pass all desired GPUs with '--gpu <ADDR1>,<ADDR2>'", filterBDF.String()))
		return CheckResult{Ready: false, ExitCode: ExitRefused, Items: items}
	}
	bootBDFs := make(map[devices.BDF]bool)
	drvCards := make([]driver.CardInfo, 0, len(cfg.BDFs))
	for _, pf := range cfg.BDFs {
		if card := activate.InspectCard(h, pf); card.Present {
			if card.BootVGA {
				bootBDFs[pf] = true
			}
			drvCards = append(drvCards, driver.CardInfo{
				BDF:       pf,
				Device:    card.Device,
				IsBootGPU: card.BootVGA,
			})
		}
	}
	if err := cfg.ValidateForHost(bootBDFs); err != nil {
		add(false, "config", err.Error(), "sudo geforce-sriov setup")
		return CheckResult{Ready: false, ExitCode: ExitRefused, Items: items}
	}
	add(true, "config", fmt.Sprintf("%d selected GPU(s)", len(cfg.BDFs)), "")

	failed := false
	fail := func(subject, detail, fix string) {
		failed = true
		add(false, subject, detail, fix)
	}

	// 3. prepare-attempt lock (same boot) and pinned geforce_sriov_plm guard.
	if active, reason := sameBootPrepareAttempt(h); active {
		fix := "cold power cycle the host, or clear after inspection with 'sudo geforce-sriov activate --clear-lock'"
		if config.IsPLMPinnedReason(reason) || moduleLoaded(h, "geforce_sriov_plm") {
			fix = "cold power cycle the host"
		}
		fail("prepare-attempt", fmt.Sprintf("activation lock set from this boot (%s)", reason), fix)
	} else if moduleLoaded(h, "geforce_sriov_plm") {
		fail("plm-module", "geforce_sriov_plm is currently loaded in the kernel (if pinned, firmware/DMA may remain unquiesced)",
			"cold power cycle the host")
	} else {
		add(true, "prepare-attempt", "no same-boot activation lock", "")
	}

	// 4. /run/geforce-sriov/activating marker.
	// In --daemon-ready mode, nvidia-vgpud starts between --before-daemons and --after-daemons,
	// so activating is expected and must not block daemon start.
	if !opts.DaemonReady {
		if pathExists(h, rootRel(h, config.ActivatingPath)) {
			fail("activating", fmt.Sprintf("%s exists (activation running or did not finish)", config.ActivatingPath),
				"sudo geforce-sriov activate")
		} else {
			add(true, "activating", "no activation in progress", "")
		}
	}

	// 5. CPU-RM invariant: NVreg_EnableGpuFirmware=0.
	nvidiaLoaded, gspOff, gspRaw := readGSPState(h)
	if !gspOff {
		detail := "NVreg_EnableGpuFirmware=0 is not configured"
		if nvidiaLoaded && gspRaw != "" {
			detail = fmt.Sprintf("NVreg_EnableGpuFirmware=%s (CPU-RM requires 0)", gspRaw)
		}
		fail("cpu-rm", detail, "sudo geforce-sriov rebuild and reboot")
	} else {
		add(true, "cpu-rm", "NVreg_EnableGpuFirmware=0 (CPU-RM active)", "")
	}

	// 5b. Defensive UVM HMM check when nvidia_uvm is loaded on the host.
	if !opts.DaemonReady {
		checkUVMDisableHMM(h, &items)
	}

	// 6. Installed vs recorded nvidia.ko SHA-256 (catches dkms autoinstall overwrite)
	// and live-vs-installed ELF build-id (catches pending reboot after rebuild).
	kver, _ := h.KernelRelease()
	rec, hasRec := loadBuildRecord(h, kver)
	drifted, reason := detectModuleDrift(h, kver, rec, hasRec)
	stalePatches := false
	staleReason := ""
	if !drifted && hasRec && !opts.DaemonReady {
		stalePatches, staleReason = driver.CheckBuildRecordPatchStaleness(rec)
	}
	if drifted {
		fail("driver-module", reason, "sudo geforce-sriov rebuild")
	} else if nvidiaLoaded && hasRec && rec.ModuleBuildID != "" {
		if liveID := driver.ReadLiveModuleBuildID(h, "nvidia"); liveID != "" && !strings.EqualFold(liveID, rec.ModuleBuildID) {
			fail("driver-module", "loaded nvidia.ko build-id differs from the installed patched driver (reboot required)", "sudo reboot")
		} else if stalePatches {
			items = append(items, CheckItem{
				OK:      false,
				Warn:    true,
				Subject: "driver-module",
				Detail:  staleReason,
				Fix:     "sudo geforce-sriov rebuild",
			})
		} else {
			add(true, "driver-module", fmt.Sprintf("nvidia.ko matches build record for %s", kver), "")
		}
	} else if hasRec {
		if stalePatches {
			items = append(items, CheckItem{
				OK:      false,
				Warn:    true,
				Subject: "driver-module",
				Detail:  staleReason,
				Fix:     "sudo geforce-sriov rebuild",
			})
		} else {
			add(true, "driver-module", fmt.Sprintf("nvidia.ko matches build record for %s", kver), "")
		}
	} else {
		add(true, "driver-module", "no build record present", "")
	}

	// 6b. Installed-kernel visibility: warn if any installed kernel with headers lacks
	// a matching patched nvidia.ko (surfaces in both `check` and `status --verbose`).
	if !opts.DaemonReady && hasRec {
		var needRebuild []string
		for _, k := range driver.ListInstalledKernels(h) {
			if !k.HasHeaders {
				continue
			}
			if k.Release == kver && !drifted {
				continue
			}
			if k.ModulePath == "" {
				needRebuild = append(needRebuild, k.Release+" (no nvidia.ko)")
			} else if !k.RecordMatches {
				needRebuild = append(needRebuild, k.Release+" (build record mismatch)")
			}
		}
		if len(needRebuild) > 0 {
			items = append(items, CheckItem{
				OK:      false,
				Warn:    true,
				Subject: "kernels",
				Detail:  fmt.Sprintf("installed kernel(s) with headers need patched nvidia.ko: %s", strings.Join(needRebuild, ", ")),
				Fix:     "sudo geforce-sriov rebuild --all",
			})
		}
	}

	// 7. Scaled type-table record verification.
	checkTypeTable(h, &items, &failed)

	// 7b. P2P prerequisites (ReBAR >= 1 GiB, upstream PCIe ACS disabled).
	// Under D-DEFAULT-DC-WS, default p2p=on is silent on 1-GPU hosts; still check
	// prerequisites whenever 2+ GPUs are configured or p2p=cross is explicitly selected.
	if !opts.DaemonReady && cfg.P2PEnabled() && (len(cfg.BDFs) >= 2 || cfg.P2PMode() == config.P2PCross) {
		checkP2PPrerequisites(h, cfg, &items)
	}

	// 7c. Laptop host power safeguards (sleep target masking and NVreg_DynamicPowerManagement=0).
	if !opts.DaemonReady {
		items = append(items, evaluateLaptopPowerChecks(ctx, h, cfg, nil)...)
		checkEarlyKMS(h, &items, &failed)
		checkConflictingDistroNvidiaPackages(h, &items)
		checkSecureBootAndLockdown(h, &items, &failed)
		checkAppArmorLibvirt(h, &items, &failed)
		checkLegacyVGPUDDropIns(h, &items)
	}

	// 8. Per-GPU and per-VF checks.
	targetBDFs := cfg.BDFs
	if filterBDF != nil {
		targetBDFs = []devices.BDF{*filterBDF}
	}

	var displayAllowed map[devices.BDF]bool
	if !opts.DaemonReady {
		displayAllowed = driver.ResolveDisplayAllowedGPUs(h, cfg, drvCards)
		checkIOMMUAndACS(h, targetBDFs, &items, &failed)
		checkSingleGPUReBAR(h, cfg, targetBDFs, &items)
		if nvidiaLoaded {
			checkHeadlessCHIDSuppression(h, cfg, targetBDFs, displayAllowed, &items)
		}
	}

	for _, pf := range targetBDFs {
		card := activate.InspectCard(h, pf)
		if !card.Present {
			fail(pf.String(), "GPU PCI device not found in sysfs", "check PCIe seating or run 'sudo geforce-sriov setup'")
			continue
		}

		// D177 / D182: detect equal-share or fixed-share on GPUs with host display or host CUDA.
		if !opts.DaemonReady && cfg.HostUseOn(pf, card.BootVGA) {
			cfgPol := cfg.SchedulerFor(pf)
			livePol := readLiveScheduler(ctx, h, pf)
			var badPol config.SchedulerPolicy
			var source string
			switch {
			case isShareScheduler(livePol):
				badPol = livePol
				source = "active"
			case isShareScheduler(cfgPol):
				badPol = cfgPol
				source = "configured"
			}
			if badPol != "" {
				fix := fmt.Sprintf("sudo geforce-sriov setup --scheduler %s=best-effort", pf)
				if cfg.HostDisplayOn(pf, card.BootVGA) {
					role := "boot display GPU"
					if !card.BootVGA {
						role = "host display GPU"
					}
					fail(pf.String(),
						fmt.Sprintf("%s has %s %s scheduler (NVIDIA display channels fail to schedule under equal-share/fixed-share)", role, source, badPol),
						fix)
				} else {
					items = append(items, CheckItem{
						OK:      false,
						Warn:    true,
						Subject: pf.String(),
						Detail:  fmt.Sprintf("host CUDA GPU has %s %s scheduler (NVIDIA refuses host CUDA contexts with error 401 under equal-share/fixed-share)", source, badPol),
						Fix:     fix,
					})
				}
			}
		}
		vfs := activate.ListVFs(h, pf)
		wantVFs := cfg.VFsFor(pf)
		if len(vfs) == 0 {
			fail(pf.String(), fmt.Sprintf("0 of %d configured VFs present", wantVFs), "sudo geforce-sriov activate")
			continue
		}
		if len(vfs) < wantVFs {
			if opts.DaemonReady {
				items = append(items, CheckItem{
					OK:      false,
					Warn:    true,
					Subject: pf.String(),
					Detail:  fmt.Sprintf("%d of %d configured VFs present (continuing with available VFs)", len(vfs), wantVFs),
					Fix:     fmt.Sprintf("check 'geforce-sriov status --verbose' or lower vfs.%s=%d", pf, len(vfs)),
				})
			} else {
				fail(pf.String(), fmt.Sprintf("%d of %d configured VFs present", len(vfs), wantVFs), "sudo geforce-sriov activate")
			}
		} else {
			add(true, pf.String(), fmt.Sprintf("%d/%d VFs present", len(vfs), wantVFs), "")
		}

		mixedTypes := cfg.VFTypesFor(pf)
		cardType := cfg.TypeFor(pf)

		if !opts.DaemonReady {
			checkHostUseCHIDContention(h, cfg, pf, card.Device, vfs, wantVFs, mixedTypes, cardType, displayAllowed, &items)
		}

		// Verify vGPU heterogeneous mixed-size mode (via nvidia-smi -q first) is active when vf_types is configured.
		if !opts.DaemonReady && len(mixedTypes) > 0 && nvidiaLoaded {
			if ghm, ok := readLiveHeterogeneousMode(ctx, h, pf); ok {
				if strings.EqualFold(ghm, "Enabled") {
					add(true, pf.String()+"-mixed-size", "vGPU heterogeneous mode is Enabled", "")
				} else {
					fail(pf.String()+"-mixed-size",
						fmt.Sprintf("vf_types configured but vGPU heterogeneous mode is %q (expected Enabled)", ghm),
						"sudo geforce-sriov activate")
				}
			}
		}

		for idx, vf := range vfs {
			vfAddr := vf.String()
			drv := vm.ReadVFDriver(h, vf)
			if !opts.DaemonReady && (drv == "vfio-pci" || drv == "nvidia-vgpu-vfio") {
				if active, _ := activate.IsVFActiveInVM(h, vf); active {
					add(true, vfAddr, fmt.Sprintf("driver=%s (in use by VM)", drv), "")
					continue
				}
			}
			if drv != "nvidia" {
				fail(vfAddr, fmt.Sprintf("driver is %q (expected nvidia)", drv), "sudo geforce-sriov activate")
				continue
			}

			if opts.DaemonReady {
				add(true, vfAddr, "bound to nvidia", "")
				continue
			}

			pwr := vm.ReadVFPowerControl(h, vf)
			if pwr != "on" {
				fail(vfAddr, fmt.Sprintf("power/control is %q (expected on)", pwr),
					fmt.Sprintf("sudo geforce-sriov retype %s", vfAddr))
				continue
			}

			rt := readVFRuntimeStatus(h, vf)
			if rt != "" && rt != "active" {
				fail(vfAddr, fmt.Sprintf("power/runtime_status is %q (expected active)", rt),
					fmt.Sprintf("sudo geforce-sriov retype %s", vfAddr))
				continue
			}

			wantType := cardType
			if idx < len(mixedTypes) && mixedTypes[idx] > 0 {
				wantType = mixedTypes[idx]
			}
			curType := vm.ReadVFCurrentType(h, vf)

			// Validate configured type against supported_vgpu_types first (falling back
			// to creatable_vgpu_types only when supported_vgpu_types is absent). NVIDIA
			// narrows creatable_vgpu_types dynamically as sibling VFs consume VRAM or
			// hold a different profile, so an already-active or supported type must not
			// fail as "not offered" (UX18).
			if wantType > 0 {
				supported := readSupportedTypes(h, pf, vf)
				creatable := readCreatableTypes(h, vf)
				offered := supported
				if len(offered) == 0 {
					offered = creatable
				}
				if curType != wantType && len(offered) > 0 && !offered[wantType] && !creatable[wantType] {
					suggested := firstCreatableType(offered)
					fixCmd := fmt.Sprintf("sudo geforce-sriov setup --type %s=%d", pf, suggested)
					if len(mixedTypes) > 0 {
						fixCmd = fmt.Sprintf("sudo geforce-sriov setup --vf-types %s=<TYPE0,TYPE1,...>", pf)
					}
					fail(vfAddr,
						fmt.Sprintf("configured vGPU type %d is not offered on %s", wantType, pf),
						fixCmd)
					continue
				}
				if curType != 0 && curType != wantType {
					fail(vfAddr,
						fmt.Sprintf("current_vgpu_type is %d (expected %d)", curType, wantType),
						fmt.Sprintf("sudo geforce-sriov retype %s", vfAddr))
					continue
				}
				if curType == 0 {
					detail := fmt.Sprintf("current_vgpu_type is 0 (configured type is %d)", wantType)
					if len(supported) > 0 && supported[wantType] && len(creatable) > 0 && !creatable[wantType] {
						detail = fmt.Sprintf("current_vgpu_type is 0 (configured type %d is supported on %s but not currently creatable while sibling VFs hold VRAM/profile)", wantType, pf)
					}
					items = append(items, CheckItem{
						OK:      false,
						Warn:    true,
						Subject: vfAddr,
						Detail:  detail,
						Fix:     fmt.Sprintf("sudo geforce-sriov retype %s", vfAddr),
					})
					continue
				}
			}

			detail := "driver=nvidia, power=on"
			if rt != "" {
				detail += ", runtime=" + rt
			}
			if curType > 0 {
				detail += fmt.Sprintf(", type=%d", curType)
			}
			add(true, vfAddr, detail, "")
		}
	}

	_ = ctx
	if failed {
		return CheckResult{Ready: false, ExitCode: ExitFail, Items: items}
	}
	return CheckResult{Ready: true, ExitCode: ExitOK, Items: items}
}

func checkUVMDisableHMM(h sys.Host, items *[]CheckItem) {
	if !moduleLoaded(h, "nvidia_uvm") {
		return
	}
	val, err := sys.ReadTrimmed(h, h.SysfsPath("module", "nvidia_uvm", "parameters", "uvm_disable_hmm"))
	if err != nil || val == "" {
		return
	}
	if strings.EqualFold(val, "Y") || val == "1" {
		*items = append(*items, CheckItem{
			OK:      true,
			Subject: "nvidia-uvm",
			Detail:  fmt.Sprintf("uvm_disable_hmm=%s (HMM disabled)", val),
		})
		return
	}
	*items = append(*items, CheckItem{
		OK:      false,
		Warn:    true,
		Subject: "nvidia-uvm",
		Detail:  fmt.Sprintf("uvm_disable_hmm=%s (HMM enabled; recommended uvm_disable_hmm=1 for host CUDA stability with SR-IOV)", val),
		Fix:     "run 'sudo geforce-sriov setup --skip-driver' and reboot (or reload nvidia_uvm)",
	})
}

func checkTypeTable(h sys.Host, items *[]CheckItem, failed *bool) {
	recPath := rootRel(h, config.TypeTableRecordPath)
	data, err := h.ReadFile(recPath)
	if err != nil {
		*items = append(*items, CheckItem{OK: true, Subject: "type-table", Detail: "using stock vGPU type table"})
		return
	}
	rec, err := config.ParseTypeTableRecord(data)
	if err != nil {
		*failed = true
		*items = append(*items, CheckItem{
			OK:      false,
			Subject: "type-table",
			Detail:  fmt.Sprintf("invalid %s: %v", config.TypeTableRecordPath, err),
			Fix:     "sudo geforce-sriov activate",
		})
		return
	}
	xmlPath := rootRel(h, config.TypeTableXMLPath)
	if !pathExists(h, xmlPath) {
		*failed = true
		*items = append(*items, CheckItem{
			OK:      false,
			Subject: "type-table",
			Detail:  fmt.Sprintf("scaled %s is missing", config.TypeTableXMLPath),
			Fix:     "sudo geforce-sriov activate",
		})
		return
	}
	if rec.OutputSHA256 != "" {
		got, shaErr := sys.FileSHA256(h, xmlPath)
		if shaErr != nil || got != rec.OutputSHA256 {
			*failed = true
			*items = append(*items, CheckItem{
				OK:      false,
				Subject: "type-table",
				Detail:  fmt.Sprintf("%s SHA-256 differs from %s", config.TypeTableXMLPath, config.TypeTableRecordPath),
				Fix:     "sudo geforce-sriov activate",
			})
			return
		}
	}
	*items = append(*items, CheckItem{OK: true, Subject: "type-table", Detail: "scaled vgpuConfig.xml matches type-table record"})
}

func checkP2PPrerequisites(h sys.Host, cfg config.Config, items *[]CheckItem) {
	warned := false
	if len(cfg.BDFs) < 2 {
		warned = true
		*items = append(*items, CheckItem{
			OK:      false,
			Warn:    true,
			Subject: "p2p",
			Detail:  fmt.Sprintf("p2p=%s is enabled, but only %d GPU is configured (requires at least 2 GPUs)", cfg.P2PMode(), len(cfg.BDFs)),
			Fix:     "select at least 2 GPUs or disable with 'sudo geforce-sriov setup --p2p off'",
		})
	}
	for _, pf := range cfg.BDFs {
		card := activate.InspectCard(h, pf)
		if !card.Present {
			continue
		}
		if card.BAR1Known && card.BAR1Size < (uint64(1)<<30) {
			warned = true
			*items = append(*items, CheckItem{
				OK:      false,
				Warn:    true,
				Subject: "p2p-rebar",
				Detail:  fmt.Sprintf("GPU %s has BAR1 %d MiB (< 1 GiB; Resizable BAR disabled)", pf, card.BAR1Size/(1024*1024)),
				Fix:     "enable Resizable BAR (ReBAR) and Above 4G Decoding in BIOS",
			})
		}
	}
	if !warned {
		*items = append(*items, CheckItem{
			OK:      true,
			Subject: "p2p",
			Detail:  fmt.Sprintf("mode=%s (ReBAR prerequisites ok)", cfg.P2PMode()),
		})
	}
}

func readVGPUListFile(h sys.Host, path string) map[int]bool {
	raw, err := h.ReadFile(path)
	if err != nil {
		return nil
	}
	out := make(map[int]bool)
	for _, line := range strings.Split(string(raw), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		if id, err := strconv.Atoi(fields[0]); err == nil && id > 0 {
			out[id] = true
		}
	}
	return out
}

func readSupportedTypes(h sys.Host, pf, vf devices.BDF) map[int]bool {
	out := make(map[int]bool)
	for _, p := range []string{
		h.SysfsPath("bus", "pci", "devices", vf.String(), "nvidia", "supported_vgpu_types"),
		h.SysfsPath("bus", "pci", "devices", pf.String(), "nvidia", "supported_vgpu_types"),
	} {
		for id := range readVGPUListFile(h, p) {
			out[id] = true
		}
	}
	if entries, err := h.ReadDir(h.SysfsPath("bus", "pci", "devices", vf.String(), "mdev_supported_types")); err == nil {
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), "nvidia-") {
				if id, err := strconv.Atoi(strings.TrimPrefix(e.Name(), "nvidia-")); err == nil && id > 0 {
					out[id] = true
				}
			}
		}
	}
	return out
}

func readCreatableTypes(h sys.Host, vf devices.BDF) map[int]bool {
	return readVGPUListFile(h, h.SysfsPath("bus", "pci", "devices", vf.String(), "nvidia", "creatable_vgpu_types"))
}

func firstCreatableType(m map[int]bool) int {
	best := 0
	for id := range m {
		if best == 0 || id < best {
			best = id
		}
	}
	return best
}

func isShareScheduler(p config.SchedulerPolicy) bool {
	return p == config.SchedEqualShare || p == config.SchedFixedShare
}

func readLiveScheduler(ctx context.Context, h sys.Host, pf devices.BDF) config.SchedulerPolicy {
	res, err := runNvidiaSMI(ctx, h, "vgpu", "-i", pf.String(), "-ss")
	if err != nil || res.ExitCode != 0 {
		return ""
	}
	for _, line := range strings.Split(res.Stdout, "\n") {
		if strings.Contains(line, "Scheduler Policy") {
			_, after, ok := strings.Cut(line, ":")
			if !ok {
				continue
			}
			switch strings.ToLower(strings.TrimSpace(after)) {
			case "equal share", "equal-share":
				return config.SchedEqualShare
			case "fixed share", "fixed-share":
				return config.SchedFixedShare
			case "best effort", "best-effort":
				return config.SchedBestEffort
			}
		}
	}
	return ""
}

func checkEarlyKMS(h sys.Host, items *[]CheckItem, failed *bool) {
	scan := driver.ScanEarlyKMS(h)
	if scan == nil {
		return
	}
	if len(scan.ImageEntries) > 0 {
		var parts []string
		for _, e := range scan.ImageEntries {
			parts = append(parts, fmt.Sprintf("%s (%s)", e.Path, strings.Join(e.Modules, ", ")))
		}
		*failed = true
		*items = append(*items, CheckItem{
			OK:      false,
			Subject: "initramfs",
			Detail:  fmt.Sprintf("active boot initramfs embeds NVIDIA module(s): %s (early KMS races PCI/SR-IOV activation)", strings.Join(parts, "; ")),
			Fix:     "run 'sudo geforce-sriov setup --skip-driver' to omit NVIDIA from initramfs and rebuild the boot image, then reboot",
		})
		return
	}
	if len(scan.ForceDriversWarnings) > 0 {
		*items = append(*items, CheckItem{
			OK:      false,
			Warn:    true,
			Subject: "early-kms",
			Detail:  strings.Join(scan.ForceDriversWarnings, "; "),
			Fix:     "remove NVIDIA modules from force_drivers in /etc/dracut.conf.d/ and rebuild initramfs",
		})
	}
	var cfgOffenders []string
	for _, e := range scan.Entries {
		if e.Source == "initramfs-image" {
			continue
		}
		if e.Source == "dracut" && scan.DracutOmitActive && !strings.HasPrefix(strings.TrimSpace(e.Snippet), "force_drivers") {
			continue
		}
		loc := e.Path
		if e.Line > 0 {
			loc = fmt.Sprintf("%s:%d", e.Path, e.Line)
		}
		cfgOffenders = append(cfgOffenders, fmt.Sprintf("%s (%s)", loc, strings.Join(e.Modules, ", ")))
	}
	if len(cfgOffenders) > 0 {
		*items = append(*items, CheckItem{
			OK:      false,
			Warn:    true,
			Subject: "early-kms",
			Detail:  fmt.Sprintf("early-KMS / early-load config references NVIDIA module(s): %s", strings.Join(cfgOffenders, "; ")),
			Fix:     "run 'sudo geforce-sriov setup --skip-driver' to strip early-KMS entries and refresh initramfs",
		})
	}
}

func checkConflictingDistroNvidiaPackages(h sys.Host, items *[]CheckItem) {
	pkgs := driver.DetectConflictingDistroNvidiaPackages(h)
	if len(pkgs) == 0 {
		return
	}
	*items = append(*items, CheckItem{
		OK:      false,
		Warn:    true,
		Subject: "distro-nvidia",
		Detail:  fmt.Sprintf("conflicting distro NVIDIA package(s) installed (%s); package upgrades may overwrite the vGPU host driver", strings.Join(pkgs, ", ")),
		Fix:     driver.DistroNvidiaRemoveHint(h, pkgs),
	})
}

func checkSecureBootAndLockdown(h sys.Host, items *[]CheckItem, failed *bool) {
	sb := driver.CheckSecureBootAndLockdown(h)
	if sb.SecureBootEnabled && !sb.HasMOKKeys {
		*failed = true
		*items = append(*items, CheckItem{
			OK:      false,
			Subject: "secure-boot",
			Detail:  sb.Diagnostic(),
			Fix:     "disable Secure Boot in UEFI BIOS or enroll a MOK key (mokutil --import) and run 'sudo geforce-sriov rebuild'",
		})
		return
	}
	if sb.LockdownActive {
		*items = append(*items, CheckItem{
			OK:      false,
			Warn:    true,
			Subject: "lockdown",
			Detail:  sb.LockdownDiagnostic(),
			Fix:     "disable Secure Boot in UEFI BIOS or boot without kernel lockdown",
		})
	} else if sb.SecureBootEnabled && sb.HasMOKKeys {
		*items = append(*items, CheckItem{
			OK:      true,
			Subject: "secure-boot",
			Detail:  fmt.Sprintf("UEFI Secure Boot enabled with local MOK signing key (%s)", sb.MOKPrivKey),
		})
	}
}

func checkAppArmorLibvirt(h sys.Host, items *[]CheckItem, failed *bool) {
	if sys.IsUnraid(h) {
		return
	}
	if !pathExists(h, rootRel(h, "/etc/libvirt")) {
		return
	}
	var present []vm.AppArmorProfileTarget
	for _, target := range vm.AppArmorLibvirtTargets {
		if pathExists(h, rootRel(h, target.ProfilePath)) {
			present = append(present, target)
		}
	}
	if len(present) == 0 || !vm.IsAppArmorActive(h) {
		return
	}
	for _, target := range present {
		data, err := h.ReadFile(rootRel(h, target.LocalPath))
		if err != nil || !strings.Contains(string(data), vm.AppArmorBeginMarker) || !strings.Contains(string(data), vm.AppArmorEndMarker) {
			*failed = true
			*items = append(*items, CheckItem{
				OK:      false,
				Subject: "apparmor",
				Detail:  fmt.Sprintf("AppArmor is active for %s, but %s is missing geforce-sriov hook rules", target.Name, target.LocalPath),
				Fix:     "sudo geforce-sriov setup --skip-driver",
			})
			continue
		}
		*items = append(*items, CheckItem{
			OK:      true,
			Subject: "apparmor",
			Detail:  fmt.Sprintf("%s contains geforce-sriov hook rules", target.LocalPath),
		})
	}
}

func checkIOMMUAndACS(h sys.Host, targetBDFs []devices.BDF, items *[]CheckItem, failed *bool) {
	iommuDir := h.SysfsPath("kernel", "iommu_groups")
	groups, err := h.ReadDir(iommuDir)
	if err != nil {
		if _, isFake := h.(*sys.FakeHost); !isFake {
			*failed = true
			*items = append(*items, CheckItem{
				OK:      false,
				Subject: "iommu",
				Detail:  "/sys/kernel/iommu_groups is unavailable (IOMMU is disabled)",
				Fix:     "enable VT-d (Intel) or AMD-Vi / SVM (AMD) in BIOS and boot with intel_iommu=on iommu=pt or amd_iommu=on iommu=pt",
			})
		}
		return
	}
	if len(groups) == 0 {
		*failed = true
		*items = append(*items, CheckItem{
			OK:      false,
			Subject: "iommu",
			Detail:  "/sys/kernel/iommu_groups is empty (IOMMU is not active)",
			Fix:     "enable VT-d (Intel) or AMD-Vi / SVM (AMD) in BIOS and boot with intel_iommu=on iommu=pt or amd_iommu=on iommu=pt",
		})
		return
	}

	var missingGroup []string
	for _, pf := range targetBDFs {
		if _, lerr := h.Readlink(h.SysfsPath("bus", "pci", "devices", pf.String(), "iommu_group")); lerr != nil {
			if pathExists(h, h.SysfsPath("bus", "pci", "devices", pf.String())) {
				missingGroup = append(missingGroup, pf.String())
			}
		}
	}
	if len(missingGroup) > 0 {
		*items = append(*items, CheckItem{
			OK:      false,
			Warn:    true,
			Subject: "iommu",
			Detail:  fmt.Sprintf("selected GPU(s) have no iommu_group symlink: %s", strings.Join(missingGroup, ", ")),
			Fix:     "verify VT-d / AMD-Vi is enabled in BIOS and IOMMU is active on the kernel command line",
		})
	} else {
		*items = append(*items, CheckItem{
			OK:      true,
			Subject: "iommu",
			Detail:  fmt.Sprintf("IOMMU active (%d group(s))", len(groups)),
		})
	}

	// Verify per-VF IOMMU group isolation (PCIe ACS).
	for _, pf := range targetBDFs {
		for _, vf := range activate.ListVFs(h, pf) {
			vfAddr := vf.String()
			devEntries, derr := h.ReadDir(h.SysfsPath("bus", "pci", "devices", vfAddr, "iommu_group", "devices"))
			if derr != nil || len(devEntries) <= 1 {
				continue
			}
			var peers []string
			for _, de := range devEntries {
				if de.Name() != vfAddr {
					peers = append(peers, de.Name())
				}
			}
			if len(peers) == 0 {
				continue
			}
			sort.Strings(peers)
			*items = append(*items, CheckItem{
				OK:      false,
				Warn:    true,
				Subject: "iommu-group",
				Detail:  fmt.Sprintf("VF %s shares its IOMMU group with %s (PCIe slot lacks ACS isolation; VFIO may refuse VM startup)", vfAddr, strings.Join(peers, ", ")),
				Fix:     "move the GPU to the CPU-direct primary PCIe x16 slot or enable PCIe ACS in BIOS",
			})
		}
	}
}

func checkSingleGPUReBAR(h sys.Host, cfg config.Config, targetBDFs []devices.BDF, items *[]CheckItem) {
	// Skip cards already evaluated by checkP2PPrerequisites to avoid duplicate warnings.
	if cfg.P2PEnabled() && (len(cfg.BDFs) >= 2 || cfg.P2PMode() == config.P2PCross) {
		return
	}
	const minReBARBytes = uint64(256) << 20
	for _, pf := range targetBDFs {
		card := activate.InspectCard(h, pf)
		if !card.Present || !card.BAR1Known {
			continue
		}
		if card.BAR1Size <= minReBARBytes {
			*items = append(*items, CheckItem{
				OK:      false,
				Warn:    true,
				Subject: "rebar",
				Detail:  fmt.Sprintf("GPU %s has BAR1 %d MiB (Resizable BAR / Above 4G Decoding appears disabled in BIOS)", pf, card.BAR1Size/(1024*1024)),
				Fix:     "enable Above 4G Decoding and Resizable BAR (ReBAR) in UEFI BIOS",
			})
		}
	}
}

func checkLegacyVGPUDDropIns(h sys.Host, items *[]CheckItem) {
	if !sys.HasSystemd(h) {
		return
	}
	dropInDirs := []string{
		"/etc/systemd/system/nvidia-vgpud.service.d",
		"/etc/systemd/system/nvidia-vgpu-mgr.service.d",
	}
	for _, logicalDir := range dropInDirs {
		fullDir := rootRel(h, logicalDir)
		entries, err := h.ReadDir(fullDir)
		if err != nil {
			continue
		}
		var names []string
		for _, de := range entries {
			if !de.IsDir() && strings.HasSuffix(de.Name(), ".conf") && de.Name() != "geforce-sriov.conf" {
				names = append(names, de.Name())
			}
		}
		sort.Strings(names)
		for _, name := range names {
			logicalPath := filepath.Join(logicalDir, name)
			data, rerr := h.ReadFile(filepath.Join(fullDir, name))
			if rerr != nil {
				continue
			}
			text := string(data)
			if strings.Contains(text, "LD_PRELOAD") && !strings.Contains(text, "libgeforce_sriov.so") {
				*items = append(*items, CheckItem{
					OK:      false,
					Warn:    true,
					Subject: "vgpu-daemon-dropin",
					Detail:  fmt.Sprintf("third-party systemd drop-in %s sets LD_PRELOAD and can conflict with geforce-sriov's libgeforce_sriov.so hook", logicalPath),
					Fix:     fmt.Sprintf("remove %s and run 'sudo systemctl daemon-reload'", logicalPath),
				})
			}
		}
	}
}

func checkHeadlessCHIDSuppression(h sys.Host, cfg config.Config, targetBDFs []devices.BDF, displayAllowed map[devices.BDF]bool, items *[]CheckItem) {
	globalRaw, perDevRaw, available := readLiveNvidiaRegistryDwords(h)
	if !available {
		return
	}
	globalDwords := parseRegistryDwordMap(globalRaw)
	perDevDwords := parsePerDeviceRegistryDwords(perDevRaw)

	fix := "run 'sudo geforce-sriov setup --skip-driver' and reboot"
	if sys.IsUnraid(h) {
		fix = "run 'geforce-sriov setup --skip-driver && geforce-sriov unraid sync' and reboot"
	}

	effectiveDword := func(pf devices.BDF, key string) (uint64, bool) {
		lk := strings.ToLower(key)
		if m, ok := perDevDwords[pf]; ok {
			if v, ok := m[lk]; ok {
				return v, true
			}
		}
		v, ok := globalDwords[lk]
		return v, ok
	}

	for _, pf := range targetBDFs {
		if !driver.ShouldSuppressHostPFChannels(pf, cfg, displayAllowed) {
			continue
		}
		rcVal, rcSet := effectiveDword(pf, "RmRcWatchdog")
		scrubVal, scrubSet := effectiveDword(pf, "RMDisableScrubOnFree")
		if rcSet && rcVal == 0 && scrubSet && scrubVal != 0 {
			continue
		}
		*items = append(*items, CheckItem{
			OK:      false,
			Warn:    true,
			Subject: pf.String() + "-chid",
			Detail:  "headless vGPU PF is missing live RmRcWatchdog=0 and/or RMDisableScrubOnFree=1 in /proc/driver/nvidia/params (host RM channels can exhaust CHIDs with NV_ERR_NO_MEMORY 0x51 on full-capacity or mixed-size layouts)",
			Fix:     fix,
		})
	}
}

func readLiveNvidiaRegistryDwords(h sys.Host) (globalRaw, perDevRaw string, available bool) {
	sawPerDev := false
	if raw, err := h.ReadFile(h.ProcPath("driver", "nvidia", "params")); err == nil {
		for _, line := range strings.Split(string(raw), "\n") {
			trimmed := strings.TrimSpace(line)
			if val, ok := strings.CutPrefix(trimmed, "RegistryDwordsPerDevice:"); ok {
				available = true
				sawPerDev = true
				perDevRaw = unquoteNvidiaParamValue(val)
			} else if val, ok := strings.CutPrefix(trimmed, "RegistryDwords:"); ok {
				available = true
				globalRaw = unquoteNvidiaParamValue(val)
			}
		}
	}
	if !sawPerDev {
		if val, err := sys.ReadTrimmed(h, h.SysfsPath("module", "nvidia", "parameters", "NVreg_RegistryDwordsPerDevice")); err == nil {
			available = true
			perDevRaw = unquoteNvidiaParamValue(val)
		}
	}
	if globalRaw == "" {
		if val, err := sys.ReadTrimmed(h, h.SysfsPath("module", "nvidia", "parameters", "NVreg_RegistryDwords")); err == nil {
			available = true
			globalRaw = unquoteNvidiaParamValue(val)
		}
	}
	return globalRaw, perDevRaw, available
}

func unquoteNvidiaParamValue(v string) string {
	v = strings.TrimSpace(v)
	if len(v) >= 2 && v[0] == '"' && v[len(v)-1] == '"' {
		return v[1 : len(v)-1]
	}
	return v
}

func stripRegistrySpaces(s string) string {
	return strings.Map(func(r rune) rune {
		switch r {
		case ' ', '\t', '\r', '\n':
			return -1
		default:
			return r
		}
	}, s)
}

func parseRegistryDwordMap(raw string) map[string]uint64 {
	clean := stripRegistrySpaces(raw)
	if clean == "" {
		return nil
	}
	out := make(map[string]uint64)
	for _, tok := range strings.Split(clean, ";") {
		k, v, ok := strings.Cut(tok, "=")
		if !ok || k == "" || v == "" || strings.Contains(v, "=") {
			continue
		}
		if n, err := strconv.ParseUint(v, 0, 64); err == nil {
			out[strings.ToLower(k)] = n
		}
	}
	return out
}

func parsePerDeviceRegistryDwords(raw string) map[devices.BDF]map[string]uint64 {
	clean := stripRegistrySpaces(raw)
	if clean == "" {
		return nil
	}
	out := make(map[devices.BDF]map[string]uint64)
	var curBDF *devices.BDF
	for _, tok := range strings.Split(clean, ";") {
		k, v, ok := strings.Cut(tok, "=")
		if !ok || k == "" || v == "" || strings.Contains(v, "=") {
			continue
		}
		if strings.EqualFold(k, "pci") {
			if bdf, valid := parseNvidiaPerDevicePCI(v); valid {
				b := bdf
				curBDF = &b
			} else {
				curBDF = nil
			}
			continue
		}
		if curBDF == nil {
			continue
		}
		if n, err := strconv.ParseUint(v, 0, 64); err == nil {
			m := out[*curBDF]
			if m == nil {
				m = make(map[string]uint64)
				out[*curBDF] = m
			}
			m[strings.ToLower(k)] = n
		}
	}
	return out
}

func parseNvidiaPerDevicePCI(s string) (devices.BDF, bool) {
	parts := strings.Split(s, ":")
	var domStr, busStr, slotFunc string
	switch len(parts) {
	case 2:
		domStr = "0"
		busStr = parts[0]
		slotFunc = parts[1]
	case 3:
		domStr = parts[0]
		busStr = parts[1]
		slotFunc = parts[2]
	default:
		return devices.BDF{}, false
	}
	slotStr := slotFunc
	funcStr := "0"
	if sl, fn, hasDot := strings.Cut(slotFunc, "."); hasDot {
		slotStr = sl
		funcStr = fn
	}
	dom, err := strconv.ParseUint(domStr, 16, 32)
	if err != nil || dom > 0xffff {
		return devices.BDF{}, false
	}
	bus, err := strconv.ParseUint(busStr, 16, 8)
	if err != nil {
		return devices.BDF{}, false
	}
	slot, err := strconv.ParseUint(slotStr, 16, 8)
	if err != nil || slot > 0x1f {
		return devices.BDF{}, false
	}
	fn, err := strconv.ParseUint(funcStr, 16, 8)
	if err != nil || fn > 0x7 {
		return devices.BDF{}, false
	}
	return devices.BDF{
		Domain: uint32(dom),
		Bus:    uint8(bus),
		Slot:   uint8(slot),
		Func:   uint8(fn),
	}, true
}

func checkHostUseCHIDContention(h sys.Host, cfg config.Config, pf devices.BDF, dev devices.Device, vfs []devices.BDF, wantVFs int, mixedTypes []int, cardType int, displayAllowed map[devices.BDF]bool, items *[]CheckItem) {
	if driver.ShouldSuppressHostPFChannels(pf, cfg, displayAllowed) || len(mixedTypes) > 0 || wantVFs <= 0 {
		return
	}
	if cardType <= 0 {
		cardType = firstActiveVFType(h, pf)
	}
	if cardType <= 0 {
		return
	}
	maxInst := readVGPUMaxInstances(h, cfg, pf, dev, vfs, cardType)
	if maxInst <= 0 || (maxInst&(maxInst-1)) != 0 || wantVFs < maxInst {
		return
	}
	fix := "leave 1 VF unused, select a non-power-of-2 profile, or disable host display/CUDA on this GPU ('--host-display off --host-cuda off')"
	if maxInst == 1 {
		fix = "set host_display=off and host_cuda=off ('--host-display off --host-cuda off') on this GPU"
	}
	*items = append(*items, CheckItem{
		OK:      false,
		Warn:    true,
		Subject: pf.String() + "-chid",
		Detail:  fmt.Sprintf("host display/CUDA is active on %s with full-capacity power-of-2 profile type %d (%d/%d VFs); host channels occupy CHID 0 and can cause the last VM to fail with NV_ERR_NO_MEMORY (0x51)", pf, cardType, wantVFs, maxInst),
		Fix:     fix,
	})
}

func readVGPUMaxInstances(h sys.Host, cfg config.Config, pf devices.BDF, dev devices.Device, vfs []devices.BDF, typeID int) int {
	typeDir := "nvidia-" + strconv.Itoa(typeID)
	candidates := make([]devices.BDF, 0, 1+len(vfs))
	candidates = append(candidates, pf)
	candidates = append(candidates, vfs...)
	for _, d := range candidates {
		p := h.SysfsPath("bus", "pci", "devices", d.String(), "mdev_supported_types", typeDir, "description")
		if raw, err := h.ReadFile(p); err == nil {
			if n := parseMaxInstancesFromDesc(string(raw)); n > 0 {
				return n
			}
		}
	}
	// Fallback for VFIO-v2 / R620 hosts without legacy mdev_supported_types:
	// resolve max_instance from vgpuConfig.xml (with per-card subsystem matching).
	if n := vm.LookupVGPUMaxInstancesFromXML(h, pf, dev, typeID); n > 0 {
		return n
	}
	for _, offer := range vm.ListOfferedTypes(h, cfg, vm.CardVFs{PF: pf, Device: dev, VFs: vfs}) {
		if offer.ID == typeID && offer.MaxPerCard > 0 {
			return offer.MaxPerCard
		}
	}
	return 0
}

func parseMaxInstancesFromDesc(desc string) int {
	for _, tok := range strings.FieldsFunc(desc, func(r rune) bool { return r == ',' || r == ' ' || r == '\t' || r == '\n' }) {
		k, v, ok := strings.Cut(tok, "=")
		if !ok || strings.ToLower(k) != "max_instance" {
			continue
		}
		if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil {
			return n
		}
	}
	return 0
}
