// SPDX-License-Identifier: MIT

package setup

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"

	"github.com/noon-at-cgn/geforce-sriov/internal/activate"
	"github.com/noon-at-cgn/geforce-sriov/internal/config"
	"github.com/noon-at-cgn/geforce-sriov/internal/devices"
	"github.com/noon-at-cgn/geforce-sriov/internal/driver"
	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
)

func TestAudit064_P0_1_DetectHostCatalogVRAMFallbackOnFreshHost(t *testing.T) {
	h := sys.NewFakeHost()
	// Fresh 2-GPU host: nvidia not loaded, no type-table, no vgpud.env, BIOS ReBAR 16G.
	res16G := "0x00000000f6000000 0x00000000f6ffffff 0x0000000000040200\n0x0000003800000000 0x0000003bffffffff 0x000000000014220c\n"
	h.AddFile("/sys/bus/pci/devices/0000:03:00.0/vendor", "0x10de\n")
	h.AddFile("/sys/bus/pci/devices/0000:03:00.0/device", "0x2783\n")
	h.AddFile("/sys/bus/pci/devices/0000:03:00.0/class", "0x030000\n")
	h.AddFile("/sys/bus/pci/devices/0000:03:00.0/resource", res16G)

	h.AddFile("/sys/bus/pci/devices/0000:04:00.0/vendor", "0x10de\n")
	h.AddFile("/sys/bus/pci/devices/0000:04:00.0/device", "0x2d04\n")
	h.AddFile("/sys/bus/pci/devices/0000:04:00.0/class", "0x030000\n")
	h.AddFile("/sys/bus/pci/devices/0000:04:00.0/resource", res16G)

	snap := detectHost(context.Background(), h, Flags{})
	bwBDF, _ := devices.ParsePF("0000:04:00.0")
	adaBDF, _ := devices.ParsePF("0000:03:00.0")
	if got := snap.CardFBTotalMiB[bwBDF]; got != 16384 {
		t.Fatalf("fresh host RTX 5060 Ti CardFBTotalMiB = %d, want 16384", got)
	}
	if got := snap.CardFBTotalMiB[adaBDF]; got != 12288 {
		t.Fatalf("fresh host RTX 4070 SUPER CardFBTotalMiB = %d, want 12288", got)
	}

	cfg := config.Default()
	cfg.BDFs = []devices.BDF{adaBDF, bwBDF}
	cfg.P2P = config.P2POn
	drvCards := toDriverCards(snap, cfg)
	if _, err := driver.SyncModprobe(h, cfg, drvCards...); err != nil {
		t.Fatalf("SyncModprobe: %v", err)
	}
	reg, _ := h.ReadFile(driver.ModprobeRegistryPath)
	if !strings.Contains(string(reg), "RMIncreaseRsvdMemorySizeMB=113") {
		t.Fatalf("fresh setup SyncModprobe missed RMIncreaseRsvdMemorySizeMB=113:\n%s", string(reg))
	}
}

func TestAudit064_P1_4_SkipDriverCleanupAndDesktopConsoleFBDevRebootGate(t *testing.T) {
	t.Run("fbdev_mismatch_triggers_reboot", func(t *testing.T) {
		fh := sys.NewFakeHost()
		fh.AddFile("/proc/modules", "nvidia 100 0 - Live 0x0\nnvidia_drm 100 0 - Live 0x0\n")
		fh.AddFile("/sys/module/nvidia_drm/parameters/fbdev", "N\n") // currently desktop (fbdev=0)

		cfgConsole := config.Default()
		cfgConsole.HostDisplay = config.HostDisplayConsole
		reboot, reason := checkRebootNeededForConfig(fh, cfgConsole, activate.LivepatchPlan{}, nil, nil, nil, initialNvidiaState{Loaded: true})
		if !reboot || !strings.Contains(reason, "fbdev") {
			t.Fatalf("desktop->console while nvidia_drm loaded: reboot=%v reason=%q, want reboot with fbdev reason", reboot, reason)
		}

		// Matching desktop (fbdev=N -> host_display=desktop) needs no reboot.
		cfgDesktop := config.Default()
		cfgDesktop.HostDisplay = config.HostDisplayDesktop
		reboot2, reason2 := checkRebootNeededForConfig(fh, cfgDesktop, activate.LivepatchPlan{}, nil, nil, nil, initialNvidiaState{Loaded: true})
		if reboot2 {
			t.Fatalf("desktop->desktop with matching fbdev=N unexpectedly required reboot: %q", reason2)
		}

		// Reverse: console (fbdev=Y) -> desktop requires reboot.
		fh.AddFile("/sys/module/nvidia_drm/parameters/fbdev", "Y\n")
		reboot3, reason3 := checkRebootNeededForConfig(fh, cfgDesktop, activate.LivepatchPlan{}, nil, nil, nil, initialNvidiaState{Loaded: true})
		if !reboot3 || !strings.Contains(reason3, "fbdev") {
			t.Fatalf("console->desktop while nvidia_drm loaded: reboot=%v reason=%q, want reboot with fbdev reason", reboot3, reason3)
		}
	})

	t.Run("skip_driver_cleans_up_host_libs_and_modules", func(t *testing.T) {
		fh := sys.NewFakeHost()
		fh.Kernel = "6.17.13-2-pve"
		adaBDF, _ := devices.ParsePF("0000:03:00.0")
		fh.AddFile("/sys/bus/pci/devices/0000:03:00.0/vendor", "0x10de\n")
		fh.AddFile("/sys/bus/pci/devices/0000:03:00.0/device", "0x2783\n")
		fh.AddFile("/sys/bus/pci/devices/0000:03:00.0/class", "0x030000\n")
		fh.AddFile("/proc/modules", "nvidia 100 0 - Live 0x0\n")

		icdData := []byte(`{"ICD":{}}`)
		drmData := []byte("drm-ko-bytes")
		sha := func(b []byte) string {
			s := sha256.Sum256(b)
			return hex.EncodeToString(s[:])
		}
		icdPath := "/usr/share/vulkan/icd.d/nvidia_icd.json"
		drmPath := "/lib/modules/" + fh.Kernel + "/updates/dkms/nvidia-drm.ko"
		fh.AddFileBytes(icdPath, icdData, 0o644)
		fh.AddFileBytes(drmPath, drmData, 0o644)
		fh.AddFile("/var/lib/geforce-sriov/nvlibs-manifest", "f "+sha(icdData)+" "+icdPath+"\n")
		fh.AddFile(config.HostModulesManifestPath, fh.Kernel+" nvidia-drm "+sha(drmData)+" "+drmPath+"\n")
		fh.AddFile(driver.ModprobeNvidiaPath, driver.NvidiaCPUModprobeLine+driver.NvidiaResizableBarLine+driver.NvidiaUnprivilegedProfilingLine+driver.NvidiaUVMDisableHMMLine)
		fh.AddFile(driver.ModprobeRegistryPath, "options nvidia NVreg_RegistryDwords=\"Rm4598628=0xbf5ae9c6\"\n")
		fh.AddFile(config.DefaultConfigPath, "bdfs=0000:03:00.0\nvfs=2\nhost_display=desktop\nhost_cuda=on\n")
		fh.LookPaths["depmod"] = "/usr/sbin/depmod"
		fh.LookPaths["ldconfig"] = "/usr/sbin/ldconfig"

		var out, errBuf bytes.Buffer
		rc := Run(context.Background(), fh, &fakePatcher{}, []string{
			"--yes", "--skip-driver", "--gpu", adaBDF.String(), "--host-display", "off", "--host-cuda", "off", "--guest-tools", "off",
		}, strings.NewReader(""), &out, &errBuf)
		if rc != ExitOK {
			t.Fatalf("setup --skip-driver --host-display off --host-cuda off rc=%d out=%s err=%s", rc, out.String(), errBuf.String())
		}
		if _, err := fh.Stat(icdPath); err == nil {
			t.Fatalf("expected stale %s removed by --skip-driver cleanup", icdPath)
		}
		if _, err := fh.Stat(drmPath); err == nil {
			t.Fatalf("expected stale %s removed by --skip-driver PruneHostModules", drmPath)
		}
		if !strings.Contains(out.String(), "Reboot required") {
			t.Fatalf("expected reboot prompt after pruning host-only kernel modules while nvidia is loaded:\n%s", out.String())
		}
	})
}

func TestAudit064_P2_1_SetupFeaturesSummaryMIGOnR580VsR620(t *testing.T) {
	cfg := config.Default()
	cfg.BlackwellMIG = true

	got580 := formatFeaturesSummary(cfg, true, 580)
	if !strings.Contains(got580, "MIG=n/a (R620+)") || strings.Contains(got580, "MIG=on") {
		t.Fatalf("R580 features summary = %q, want MIG=n/a (R620+) and no MIG=on", got580)
	}
	got620 := formatFeaturesSummary(cfg, true, 620)
	if !strings.Contains(got620, "MIG=on") {
		t.Fatalf("R620 features summary = %q, want MIG=on", got620)
	}
	cfgOff := cfg
	cfgOff.BlackwellMIG = false
	gotOff := formatFeaturesSummary(cfgOff, true, 580)
	if !strings.Contains(gotOff, "MIG=off") {
		t.Fatalf("MIG=off summary = %q, want MIG=off", gotOff)
	}
}

func TestAudit064_Audit6_RebootGateActiveVFsAndPreLoadHardwareDiffs(t *testing.T) {
	adaBDF, _ := devices.ParsePF("0000:01:00.0")
	bwBDF, _ := devices.ParsePF("0000:02:00.0")

	t.Run("active_sriov_numvfs_mismatch_without_geforce_sriov_loaded", func(t *testing.T) {
		fh := sys.NewFakeHost()
		// geforce_sriov.ko is NOT loaded (e.g. ARI Ampere <= 16 VFs or native Pro card).
		fh.AddFile("/proc/modules", "nvidia 100 0 - Live 0x0\n")
		fh.AddFile("/sys/bus/pci/devices/0000:01:00.0/sriov_numvfs", "4\n")

		cfgUp := config.Default()
		cfgUp.BDFs = []devices.BDF{adaBDF}
		cfgUp.VFs = 8
		lp := activate.LivepatchPlan{
			CardPlans: map[devices.BDF]devices.MechPlan{
				adaBDF: {MaxVFs: 16},
			},
		}
		reboot, reason := checkRebootNeededForConfig(fh, cfgUp, lp, &driver.PrepareResult{AlreadyPrepared: true}, nil, nil, initialNvidiaState{Loaded: true})
		if !reboot || !strings.Contains(reason, "4 active VF(s)") || !strings.Contains(reason, "8 VF(s)") {
			t.Fatalf("4->8 active VFs without geforce_sriov loaded: reboot=%v reason=%q, want reboot", reboot, reason)
		}

		// Decreasing VFs (4 -> 2) also requires reboot.
		cfgDown := cfgUp
		cfgDown.VFs = 2
		rebootDown, reasonDown := checkRebootNeededForConfig(fh, cfgDown, lp, &driver.PrepareResult{AlreadyPrepared: true}, nil, nil, initialNvidiaState{Loaded: true})
		if !rebootDown || !strings.Contains(reasonDown, "2 VF(s)") {
			t.Fatalf("4->2 active VFs without geforce_sriov loaded: reboot=%v reason=%q, want reboot", rebootDown, reasonDown)
		}

		// Same VF count (4 == 4) needs NO reboot.
		cfgSame := cfgUp
		cfgSame.VFs = 4
		rebootSame, reasonSame := checkRebootNeededForConfig(fh, cfgSame, lp, &driver.PrepareResult{AlreadyPrepared: true}, nil, nil, initialNvidiaState{Loaded: true})
		if rebootSame {
			t.Fatalf("matching 4==4 active VFs unexpectedly required reboot: %q", reasonSame)
		}

		// Clamped VF count (want=8 clamped to MaxVFs=4 == live 4) needs NO reboot.
		lpClamped := activate.LivepatchPlan{
			CardPlans: map[devices.BDF]devices.MechPlan{
				adaBDF: {MaxVFs: 4},
			},
		}
		rebootClamp, reasonClamp := checkRebootNeededForConfig(fh, cfgUp, lpClamped, &driver.PrepareResult{AlreadyPrepared: true}, nil, nil, initialNvidiaState{Loaded: true})
		if rebootClamp {
			t.Fatalf("clamped want=8 (MaxVFs=4) with live 4 VFs unexpectedly required reboot: %q", reasonClamp)
		}
	})

	t.Run("preload_hardware_diffs_require_reboot_when_nvidia_loaded", func(t *testing.T) {
		fh := sys.NewFakeHost()
		fh.AddFile("/proc/modules", "nvidia 100 0 - Live 0x0\n")
		fh.AddSymlink("/sys/bus/pci/devices/0000:01:00.0/driver", "../../../../bus/pci/drivers/nvidia")

		baseCfg := config.Default()
		baseCfg.BDFs = []devices.BDF{adaBDF}
		baseCfg.VFs = 4
		cards := map[devices.BDF]activate.CardInfo{
			adaBDF: {BDF: adaBDF, Device: devices.Device{Generation: devices.GenAda}},
		}
		prepOK := &driver.PrepareResult{AlreadyPrepared: true}

		// vf_bar1 diff -> reboot needed.
		cfgVFBar1 := baseCfg
		cfgVFBar1.VFBAR1 = "1g"
		if reboot, reason := checkRebootNeededForSetup(fh, cfgVFBar1, baseCfg, true, cards, activate.LivepatchPlan{}, prepOK, nil, nil, initialNvidiaState{Loaded: true}); !reboot || !strings.Contains(reason, "vf_bar1") {
			t.Fatalf("vf_bar1 diff while nvidia loaded: reboot=%v reason=%q, want reboot", reboot, reason)
		}

		// tensor_fp32 diff on Ada -> reboot needed.
		cfgTensor := baseCfg
		cfgTensor.TensorFP32 = false
		if reboot, reason := checkRebootNeededForSetup(fh, cfgTensor, baseCfg, true, cards, activate.LivepatchPlan{}, prepOK, nil, nil, initialNvidiaState{Loaded: true}); !reboot || !strings.Contains(reason, "tensor_fp32") {
			t.Fatalf("tensor_fp32 diff on Ada while nvidia loaded: reboot=%v reason=%q, want reboot", reboot, reason)
		}

		// ari diff on Ada -> reboot needed.
		cfgARI := baseCfg
		cfgARI.ARI = false
		if reboot, reason := checkRebootNeededForSetup(fh, cfgARI, baseCfg, true, cards, activate.LivepatchPlan{}, prepOK, nil, nil, initialNvidiaState{Loaded: true}); !reboot || !strings.Contains(reason, "ari") {
			t.Fatalf("ari diff on Ada while nvidia loaded: reboot=%v reason=%q, want reboot", reboot, reason)
		}

		// Live-reconfigurable changes (type, frl) -> NO reboot needed.
		cfgLive := baseCfg
		cfgLive.Type = 1521
		cfgLive.FRL = config.FRLOff
		if reboot, reason := checkRebootNeededForSetup(fh, cfgLive, baseCfg, true, cards, activate.LivepatchPlan{}, prepOK, nil, nil, initialNvidiaState{Loaded: true}); reboot {
			t.Fatalf("live-reconfigurable type/frl change unexpectedly required reboot: %q", reason)
		}

		// Blackwell-only tensor_fp32 diff has no effect -> NO reboot needed.
		bwBase := config.Default()
		bwBase.BDFs = []devices.BDF{bwBDF}
		bwCards := map[devices.BDF]activate.CardInfo{
			bwBDF: {BDF: bwBDF, Device: devices.Device{Generation: devices.GenBlackwell}},
		}
		bwTensor := bwBase
		bwTensor.TensorFP32 = false
		if reboot, reason := checkRebootNeededForSetup(fh, bwTensor, bwBase, true, bwCards, activate.LivepatchPlan{}, prepOK, nil, nil, initialNvidiaState{Loaded: true}); reboot {
			t.Fatalf("Blackwell-only tensor_fp32 change unexpectedly required reboot: %q", reason)
		}
	})
}

func TestAudit064_Audit10_P2_DeselectingActiveVFGPUTriggersRebootGate(t *testing.T) {
	gpuA, _ := devices.ParsePF("0000:01:00.0")
	gpuB, _ := devices.ParsePF("0000:02:00.0")

	setupHost := func() *sys.FakeHost {
		fh := sys.NewFakeHost()
		fh.AddFile("/proc/modules", "nvidia 100 0 - Live 0x0\ngeforce_sriov 100 0 - Live 0x0\n")
		fh.AddFile("/sys/module/geforce_sriov/refcnt", "0\n")
		fh.AddFile("/sys/module/geforce_sriov/parameters/bdfs", gpuA.String()+"\n")
		fh.AddFile("/sys/module/geforce_sriov/parameters/vfs", "4\n")
		fh.AddFile("/sys/module/geforce_sriov/parameters/ari", "Y\n")
		fh.AddFile("/sys/module/geforce_sriov/parameters/msix", "N\n")

		// GPU A has 2 active VFs and is being deselected.
		fh.AddFile("/sys/bus/pci/devices/"+gpuA.String()+"/vendor", "0x10de\n")
		fh.AddFile("/sys/bus/pci/devices/"+gpuA.String()+"/device", "0x2783\n")
		fh.AddFile("/sys/bus/pci/devices/"+gpuA.String()+"/class", "0x030000\n")
		fh.AddFile("/sys/bus/pci/devices/"+gpuA.String()+"/sriov_numvfs", "2\n")

		// GPU B has 0 active VFs and is the newly selected GPU.
		fh.AddFile("/sys/bus/pci/devices/"+gpuB.String()+"/vendor", "0x10de\n")
		fh.AddFile("/sys/bus/pci/devices/"+gpuB.String()+"/device", "0x2783\n")
		fh.AddFile("/sys/bus/pci/devices/"+gpuB.String()+"/class", "0x030000\n")
		fh.AddFile("/sys/bus/pci/devices/"+gpuB.String()+"/sriov_numvfs", "0\n")
		return fh
	}

	prepOK := &driver.PrepareResult{AlreadyPrepared: true}

	t.Run("deselect_active_gpuA_for_livepatch_gpuB_requires_reboot", func(t *testing.T) {
		fh := setupHost()
		cfg := config.Default()
		cfg.BDFs = []devices.BDF{gpuB}
		cfg.VFs = 4

		lpPlan := activate.LivepatchPlan{
			BDFs:         []devices.BDF{gpuB},
			VFs:          4,
			ARI:          true,
			AnyLivepatch: true,
			CardPlans: map[devices.BDF]devices.MechPlan{
				gpuB: {UseLivepatch: true, LivepatchVFs: 4, MaxVFs: 4},
			},
		}
		reboot, reason := checkRebootNeededForConfig(fh, cfg, lpPlan, prepOK, nil, nil, initialNvidiaState{Loaded: true})
		if !reboot || !strings.Contains(reason, gpuA.String()) || !strings.Contains(reason, "2 active VF(s)") {
			t.Fatalf("deselecting active GPU A for GPU B: reboot=%v reason=%q, want reboot citing %s with 2 active VF(s)", reboot, reason, gpuA)
		}
	})

	t.Run("deselect_active_gpuA_for_native_pro_gpuB_requires_reboot", func(t *testing.T) {
		fh := setupHost()
		cfg := config.Default()
		cfg.BDFs = []devices.BDF{gpuB}
		cfg.VFs = 4

		lpPlan := activate.LivepatchPlan{
			AnyLivepatch: false,
			CardPlans: map[devices.BDF]devices.MechPlan{
				gpuB: {MaxVFs: 16},
			},
		}
		reboot, reason := checkRebootNeededForConfig(fh, cfg, lpPlan, prepOK, nil, nil, initialNvidiaState{Loaded: true})
		if !reboot || !strings.Contains(reason, gpuA.String()) || !strings.Contains(reason, "2 active VF(s)") {
			t.Fatalf("deselecting active GPU A for native Pro GPU B: reboot=%v reason=%q, want reboot citing %s with 2 active VF(s)", reboot, reason, gpuA)
		}
	})
}

func TestAudit064_Audit11_P2_EditGPUConfigAutoClearsGlobalTypeAndPreservesSiblings(t *testing.T) {
	gpuA, _ := devices.ParsePF("0000:01:00.0")
	gpuB, _ := devices.ParsePF("0000:02:00.0")
	gpuC, _ := devices.ParsePF("0000:03:00.0")
	gpuD, _ := devices.ParsePF("0000:04:00.0")

	for _, keyword := range []string{"auto", "default"} {
		t.Run("multi_gpu_"+keyword, func(t *testing.T) {
			fh := sys.NewFakeHost()
			cfg := config.Default()
			cfg.BDFs = []devices.BDF{gpuA, gpuB, gpuC, gpuD}
			cfg.Type = 1024
			cfg.TypePerCard[gpuC] = 1519
			cfg.VFTypesPerCard[gpuD] = []int{1521, 1517}

			plan := &SetupPlan{Config: cfg}
			snap := HostSnapshot{
				CardsByBDF: map[devices.BDF]activate.CardInfo{
					gpuA: {BDF: gpuA, Device: devices.Device{Name: "RTX 4090", Generation: devices.GenAda}},
					gpuB: {BDF: gpuB, Device: devices.Device{Name: "RTX 4070 SUPER", Generation: devices.GenAda}},
					gpuC: {BDF: gpuC, Device: devices.Device{Name: "RTX 5060 Ti", Generation: devices.GenBlackwell}},
					gpuD: {BDF: gpuD, Device: devices.Device{Name: "RTX 4080", Generation: devices.GenAda}},
				},
			}

			// Input sequence for editGPUConfig:
			// 1. VF count: "" (keep default)
			// 2. vGPU type: "auto" or "default"
			// 3. Scheduler: "" (keep best-effort)
			// 4. FRL off: "" (keep default)
			input := "\n" + keyword + "\n\n\n"
			var out bytes.Buffer
			if err := editGPUConfig(fh, snap, plan, gpuA, bufio.NewReader(strings.NewReader(input)), &out); err != nil {
				t.Fatalf("editGPUConfig(%q): %v", keyword, err)
			}

			if plan.Config.Type != 0 {
				t.Fatalf("plan.Config.Type = %d, want 0 after entering %q", plan.Config.Type, keyword)
			}
			if got := plan.Config.TypeFor(gpuA); got != 0 {
				t.Fatalf("TypeFor(gpuA) = %d, want 0 (auto)", got)
			}
			if _, ok := plan.Config.TypePerCard[gpuA]; ok {
				t.Fatalf("expected no TypePerCard entry for gpuA, got %v", plan.Config.TypePerCard)
			}
			if got := plan.Config.TypeFor(gpuB); got != 1024 {
				t.Fatalf("sibling gpuB without override lost global type: TypeFor(gpuB) = %d, want 1024", got)
			}
			if got := plan.Config.TypePerCard[gpuB]; got != 1024 {
				t.Fatalf("TypePerCard[gpuB] = %d, want 1024", got)
			}
			if got := plan.Config.TypeFor(gpuC); got != 1519 {
				t.Fatalf("sibling gpuC with explicit TypePerCard changed: got %d, want 1519", got)
			}
			if _, hasType := plan.Config.TypePerCard[gpuD]; hasType {
				t.Fatalf("sibling gpuD with VFTypesPerCard should not get TypePerCard entry: %v", plan.Config.TypePerCard)
			}
			vfTypesD := plan.Config.VFTypesFor(gpuD)
			if len(vfTypesD) != 2 || vfTypesD[0] != 1521 || vfTypesD[1] != 1517 {
				t.Fatalf("sibling gpuD VFTypesPerCard changed: got %v, want [1521 1517]", vfTypesD)
			}
		})
	}

	t.Run("single_gpu_clears_global_type_without_spurious_per_card", func(t *testing.T) {
		fh := sys.NewFakeHost()
		cfg := config.Default()
		cfg.BDFs = []devices.BDF{gpuA}
		cfg.Type = 1024
		cfg.TypePerCard = nil // verify nil-map safety too

		plan := &SetupPlan{Config: cfg}
		snap := HostSnapshot{
			CardsByBDF: map[devices.BDF]activate.CardInfo{
				gpuA: {BDF: gpuA, Device: devices.Device{Name: "RTX 4090", Generation: devices.GenAda}},
			},
		}
		var out bytes.Buffer
		if err := editGPUConfig(fh, snap, plan, gpuA, bufio.NewReader(strings.NewReader("\nauto\n\n\n")), &out); err != nil {
			t.Fatalf("editGPUConfig: %v", err)
		}
		if plan.Config.Type != 0 || plan.Config.TypeFor(gpuA) != 0 || len(plan.Config.TypePerCard) != 0 {
			t.Fatalf("single-GPU auto left Type=%d TypeFor=%d TypePerCard=%v, want all zero/empty",
				plan.Config.Type, plan.Config.TypeFor(gpuA), plan.Config.TypePerCard)
		}
	})
}

// Regression test for AMP-P2-1: hidden-cap workstation Ampere *GL SKUs
// (RTX A4500 0x2232, RTX A4000H 0x24b1, RTX A1000 0x25b0, RTX A400 0x25b2, 0x223f)
// must enforce/auto-enable ari=on for >4 VFs on cold boot (HasSRIOV=false),
// while native standard-chain Pro Ampere SKUs (RTX A6000 0x2230, RTX A5000 0x2231,
// A16 0x25b6, etc.) allow --ari off --vfs 8 cleanly.
func TestAMPP2_1_AmpereNativeProVsHiddenGLARIEnforcement(t *testing.T) {
	bdf, _ := devices.ParsePF("0000:01:00.0")

	hiddenGLIDs := []uint16{0x2232, 0x24b1, 0x25b0, 0x25b2, 0x223f}
	for _, id := range hiddenGLIDs {
		dev := devices.Entry(id)
		t.Run("hidden_GL_requires_ARI_"+dev.Name, func(t *testing.T) {
			card := activate.CardInfo{
				BDF:        bdf,
				Device:     dev,
				Present:    true,
				Vendor:     devices.VendorNVIDIA,
				HasSRIOV:   false,
				HWTotalVFs: 0,
				TotalVFs:   16,
			}
			if !cardNeedsARIForManyVFs(card) {
				t.Fatalf("0x%04x (%s, die %s): cardNeedsARIForManyVFs = false, want true", id, dev.Name, dev.Die)
			}

			snap := HostSnapshot{
				Cards:      []activate.CardInfo{card},
				CardsByBDF: map[devices.BDF]activate.CardInfo{bdf: card},
			}
			// Explicit --ari off --vfs 8 MUST be refused.
			flags := Flags{
				Devices:    []devices.BDF{bdf},
				DevicesSet: true,
				VFsGlobal:  8,
				ARI:        false,
				ARISet:     true,
			}
			if _, err := buildInitialPlan(sys.NewFakeHost(), snap, flags); err == nil || !strings.Contains(err.Error(), "--ari off cannot be combined with >4 VFs") {
				t.Fatalf("0x%04x (%s): expected --ari off refusal for 8 VFs, got err=%v", id, dev.Name, err)
			}

			// Inherited ari=off from existing config MUST auto-enable ari=on.
			snapInherited := snap
			snapInherited.ExistingConfig = true
			snapInherited.ExistingCfg = config.Default()
			snapInherited.ExistingCfg.BDFs = []devices.BDF{bdf}
			snapInherited.ExistingCfg.ARI = false
			plan, err := buildInitialPlan(sys.NewFakeHost(), snapInherited, Flags{
				Devices:    []devices.BDF{bdf},
				DevicesSet: true,
				VFsGlobal:  8,
			})
			if err != nil {
				t.Fatalf("0x%04x (%s): inherited ari=off buildInitialPlan failed: %v", id, dev.Name, err)
			}
			if !plan.Config.ARI {
				t.Fatalf("0x%04x (%s): expected inherited ari=off auto-upgraded to ari=on for 8 VFs", id, dev.Name)
			}
		})
	}

	nativeProIDs := []uint16{0x2230, 0x2231, 0x2233, 0x2235, 0x2236, 0x2238, 0x25b6}
	for _, id := range nativeProIDs {
		dev := devices.Entry(id)
		t.Run("native_Pro_allows_no_ARI_"+dev.Name, func(t *testing.T) {
			card := activate.CardInfo{
				BDF:        bdf,
				Device:     dev,
				Present:    true,
				Vendor:     devices.VendorNVIDIA,
				HasSRIOV:   false,
				HWTotalVFs: 0,
				TotalVFs:   16,
			}
			if cardNeedsARIForManyVFs(card) {
				t.Fatalf("0x%04x (%s): cardNeedsARIForManyVFs = true, want false", id, dev.Name)
			}

			snap := HostSnapshot{
				Cards:      []activate.CardInfo{card},
				CardsByBDF: map[devices.BDF]activate.CardInfo{bdf: card},
			}
			plan, err := buildInitialPlan(sys.NewFakeHost(), snap, Flags{
				Devices:    []devices.BDF{bdf},
				DevicesSet: true,
				VFsGlobal:  8,
				ARI:        false,
				ARISet:     true,
			})
			if err != nil {
				t.Fatalf("0x%04x (%s): native Pro Ampere with --ari off --vfs 8 failed unexpectedly: %v", id, dev.Name, err)
			}
			if plan.Config.ARI {
				t.Fatalf("0x%04x (%s): expected explicit --ari off to stay false on native Pro Ampere", id, dev.Name)
			}
		})
	}
}
