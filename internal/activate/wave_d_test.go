// SPDX-License-Identifier: MIT

package activate

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/noon-at-cgn/geforce-sriov/internal/booter"
	"github.com/noon-at-cgn/geforce-sriov/internal/config"
	"github.com/noon-at-cgn/geforce-sriov/internal/devices"
	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
)

func TestWaveD_CF11_BuildGPUAllowTopologies(t *testing.T) {
	gpu1, _ := devices.ParsePF("0000:01:00.0")
	gpu3, _ := devices.ParsePF("0000:03:00.0")
	gpu4, _ := devices.ParsePF("0000:04:00.0")

	t.Run("hybrid_igpu_bootvga_nvidia_dgpu_prime_desktop", func(t *testing.T) {
		fh := sys.NewFakeHost()
		// Non-NVIDIA iGPU (Intel 0x8086) holds boot_vga=1; NVIDIA dGPU has boot_vga=0.
		fh.AddFile("/sys/bus/pci/devices/0000:00:02.0/vendor", "0x8086\n")
		fh.AddFile("/sys/bus/pci/devices/0000:00:02.0/device", "0x9a49\n")
		fh.AddFile("/sys/bus/pci/devices/0000:00:02.0/class", "0x030000\n")
		fh.AddFile("/sys/bus/pci/devices/0000:00:02.0/boot_vga", "1\n")
		addFakeCard(fh, fakeCardSpec{
			bdf: "0000:01:00.0", deviceID: 0x2783, bootVGA: false, hasSRIOV: true, totalVFs: 4, driver: "nvidia",
		})

		cfg := config.Default()
		cfg.BDFs = []devices.BDF{gpu1}
		cfg.HostDisplay = config.HostDisplayDesktop

		cards := []CardInfo{InspectCard(fh, gpu1)}
		if got := BuildGPUAllowForHost(fh, cfg, cards); got != "0x100" {
			t.Fatalf("hybrid iGPU+dGPU desktop BuildGPUAllowForHost = %q, want %q", got, "0x100")
		}

		// Console mode must stay safe and NOT grab a non-boot_vga card without explicit host_display_gpu.
		cfgConsole := cfg
		cfgConsole.HostDisplay = config.HostDisplayConsole
		if got := BuildGPUAllowForHost(fh, cfgConsole, cards); got != "" {
			t.Fatalf("hybrid iGPU+dGPU console BuildGPUAllowForHost = %q, want empty", got)
		}

		// Headless mode must NEVER allow selected GPU.
		cfgOff := cfg
		cfgOff.HostDisplay = config.HostDisplayOff
		if got := BuildGPUAllowForHost(fh, cfgOff, cards); got != "" {
			t.Fatalf("hybrid iGPU+dGPU headless BuildGPUAllowForHost = %q, want empty", got)
		}
	})

	t.Run("explicit_host_display_gpu_single_and_multi", func(t *testing.T) {
		cfg := config.Default()
		cfg.BDFs = []devices.BDF{gpu3, gpu4}
		cfg.HostDisplay = config.HostDisplayDesktop
		cfg.HostDisplayGPU = []devices.BDF{gpu4}

		cards := []CardInfo{
			{BDF: gpu3, Vendor: devices.VendorNVIDIA, BootVGA: false},
			{BDF: gpu4, Vendor: devices.VendorNVIDIA, BootVGA: false},
		}
		if got := BuildGPUAllow(cfg, cards); got != "0x400" {
			t.Fatalf("explicit single host_display_gpu = %q, want 0x400", got)
		}

		cfg.HostDisplayGPU = []devices.BDF{gpu3, gpu4}
		if got := BuildGPUAllow(cfg, cards); got != "0x300,0x400" {
			t.Fatalf("explicit multi host_display_gpu = %q, want 0x300,0x400", got)
		}
	})

	t.Run("dual_nvidia_unselected_boot_gpu_and_secondary_monitor", func(t *testing.T) {
		fh := sys.NewFakeHost()
		// Unselected primary RTX 4090 (0000:01:00.0) with boot_vga=1 bound to nvidia.
		addFakeCard(fh, fakeCardSpec{
			bdf: "0000:01:00.0", deviceID: 0x2684, bootVGA: true, hasSRIOV: false, driver: "nvidia",
		})
		// Selected secondary RTX 5060 Ti (0000:04:00.0) with boot_vga=0.
		addFakeCard(fh, fakeCardSpec{
			bdf: "0000:04:00.0", deviceID: 0x2d04, bootVGA: false, hasSRIOV: true, totalVFs: 4, driver: "nvidia",
		})

		cfg := config.Default()
		cfg.BDFs = []devices.BDF{gpu4}
		cfg.HostDisplay = config.HostDisplayDesktop

		selected := []CardInfo{InspectCard(fh, gpu4)}
		// Unselected primary NVIDIA GPU must be included so gpu-allow never blocks it.
		if got := BuildGPUAllowForHost(fh, cfg, selected); got != "0x100" {
			t.Fatalf("dual-NVIDIA unselected boot GPU (desktop) = %q, want 0x100", got)
		}

		// Even when host_display=off (selected card is headless vGPU), unselected nvidia-bound boot GPU stays allowed.
		cfgOff := cfg
		cfgOff.HostDisplay = config.HostDisplayOff
		if got := BuildGPUAllowForHost(fh, cfgOff, selected); got != "0x100" {
			t.Fatalf("dual-NVIDIA unselected boot GPU (off) = %q, want 0x100", got)
		}

		// Attach a monitor to secondary selected GPU via DRM sysfs -> both primary and secondary included in desktop mode.
		fh.AddSymlink("/sys/class/drm/card1/device", "/sys/bus/pci/devices/0000:04:00.0")
		fh.AddFile("/sys/class/drm/card1-DP-1/status", "connected\n")
		selectedWithMon := []CardInfo{InspectCard(fh, gpu4)}
		if !selectedWithMon[0].HasConnectedDisplay {
			t.Fatalf("expected InspectCard to detect HasConnectedDisplay=true on 0000:04:00.0")
		}
		if got := BuildGPUAllowForHost(fh, cfg, selectedWithMon); got != "0x400,0x100" {
			t.Fatalf("dual-NVIDIA primary + secondary monitor = %q, want 0x400,0x100", got)
		}
		// Under host_display=off, selected GPU with monitor MUST still NOT be allowed (only unselected boot GPU).
		if got := BuildGPUAllowForHost(fh, cfgOff, selectedWithMon); got != "0x100" {
			t.Fatalf("dual-NVIDIA host_display=off must exclude selected card, got %q, want 0x100", got)
		}
	})

	t.Run("finishDisplayAndCUDA_loads_unselected_boot_gpu_only_when_module_installed", func(t *testing.T) {
		fh := sys.NewFakeHost()
		addFakeCard(fh, fakeCardSpec{
			bdf: "0000:01:00.0", deviceID: 0x2684, bootVGA: true, driver: "nvidia",
		})
		addFakeCard(fh, fakeCardSpec{
			bdf: "0000:04:00.0", deviceID: 0x2d04, bootVGA: false, driver: "nvidia",
		})
		fh.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			if name == "modinfo" && len(args) == 1 && args[0] == "nvidia_modeset" {
				return sys.ExecResult{ExitCode: 0, Stdout: "filename: nvidia-modeset.ko\n"}, nil
			}
			return sys.ExecResult{ExitCode: 0}, nil
		}

		cfg := config.Default()
		cfg.BDFs = []devices.BDF{gpu4}
		cfg.HostDisplay = config.HostDisplayOff

		var out bytes.Buffer
		if err := finishDisplayAndCUDA(context.Background(), fh, cfg, []CardInfo{InspectCard(fh, gpu4)}, "", fastOpts(&out)); err != nil {
			t.Fatalf("finishDisplayAndCUDA failed: %v", err)
		}
		sawDRM := false
		for _, call := range fh.Calls {
			if call.Name == "modprobe" && len(call.Args) > 0 && call.Args[0] == "nvidia_drm" {
				joined := strings.Join(call.Args, " ")
				if strings.Contains(joined, "gpu_allow=0x100") && !strings.Contains(joined, "0x400") {
					sawDRM = true
				}
			}
		}
		if !sawDRM {
			t.Fatalf("expected modprobe nvidia_drm with gpu_allow=0x100 for unselected boot GPU; calls=%+v", fh.Calls)
		}
	})
}

func TestWaveD_CF12_SystemdFinishUnitGreeterParity(t *testing.T) {
	unitPath := filepath.Join("..", "..", "systemd", "geforce-sriov-activate-finish.service.in")
	raw, err := os.ReadFile(unitPath)
	if err != nil {
		t.Fatalf("read %s: %v", unitPath, err)
	}
	var beforeLine string
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.HasPrefix(line, "Before=") {
			beforeLine = strings.TrimPrefix(line, "Before=")
			break
		}
	}
	if beforeLine == "" {
		t.Fatalf("Before= line not found in %s", unitPath)
	}
	beforeSet := make(map[string]bool)
	for _, tok := range strings.Fields(beforeLine) {
		beforeSet[tok] = true
	}
	for _, dm := range knownDisplayManagerUnits {
		if !beforeSet[dm] {
			t.Errorf("%s Before= missing display manager unit %q (knownDisplayManagerUnits parity)", unitPath, dm)
		}
	}
	if !beforeSet["plymouth-quit-wait.service"] {
		t.Errorf("%s Before= missing plymouth-quit-wait.service", unitPath)
	}
}

type waveDFakePLMPreparer struct{}

func (waveDFakePLMPreparer) Prepare(sys.Host, booter.ChipFamily, string) (booter.GspImageInfo, error) {
	return booter.GspImageInfo{Source: "test-staged", Size: 1024, Staged: false}, nil
}

func TestWaveD_CF13_PLMFLRUnbindsAndReprobesCompanions(t *testing.T) {
	adaBDF, _ := devices.ParsePF("0000:03:00.0")
	hdaBDF, _ := devices.ParseBDF("0000:03:00.1")
	usbBDF, _ := devices.ParseBDF("0000:03:00.2")

	setupPLMCompanionHost := func(t *testing.T, wantXVE bool, pinPLM bool) (*sys.FakeHost, *mockPCIAccessor, *[]string, func()) {
		t.Helper()
		fh := sys.NewFakeHost()
		addFakeCard(fh, fakeCardSpec{
			bdf: "0000:03:00.0", deviceID: 0x2783, hasSRIOV: true, totalVFs: 4,
			companions: []struct{ bdf, driver string }{
				{bdf: "0000:03:00.1", driver: "snd_hda_intel"},
				{bdf: "0000:03:00.2", driver: "xhci_hcd"},
			},
		})
		fh.AddFile("/sys/bus/pci/drivers_probe", "")

		var events []string
		fh.WriteHook = func(resolvedPath string, data []byte) error {
			val := strings.TrimSpace(string(data))
			if strings.HasSuffix(resolvedPath, "/unbind") {
				events = append(events, "unbind:"+val)
			} else if resolvedPath == "/sys/bus/pci/drivers_probe" {
				events = append(events, "reprobe:"+val)
			}
			return nil
		}

		mockPCI := newMockPCIAccessor()
		plmMap := map[uint32]uint32{
			booter.RegPMCBoot42:    0x194000a1,
			booter.PLMSriovARI:     booter.PLMOpen,
			booter.PLMVFBAR1:       booter.PLMOpen,
			booter.PLMFeatOvr:      booter.PLMColdLocked,
			booter.RegFeatReadout1: 0x00000000,
		}
		if wantXVE {
			plmMap[booter.PLMSriovARI] = booter.PLMColdLocked
			plmMap[booter.PLMVFBAR1] = booter.PLMColdLocked
		}
		mockPCI.initCard(adaBDF, makeAuditReBARConfigSpace(), plmMap)

		fh.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			if name == "modinfo" && len(args) == 1 && args[0] == "geforce_sriov_plm" {
				return sys.ExecResult{ExitCode: 0}, nil
			}
			if name == "modprobe" && len(args) >= 1 && args[0] == "geforce_sriov_plm" {
				events = append(events, "plm:load")
				if pinPLM {
					_ = fh.MkdirAll("/sys/module/geforce_sriov_plm", 0o755)
					return sys.ExecResult{ExitCode: 0}, nil
				}
				mockPCI.bar0[adaBDF][booter.PLMSriovARI] = booter.PLMOpen
				mockPCI.bar0[adaBDF][booter.PLMVFBAR1] = booter.PLMOpen
				mockPCI.bar0[adaBDF][booter.PLMFeatOvr] = booter.PLMOpen
				return sys.ExecResult{ExitCode: 0}, nil
			}
			if name == "modprobe" && len(args) >= 2 && args[0] == "-r" && args[1] == "geforce_sriov_plm" {
				events = append(events, "plm:unload")
				if pinPLM {
					return sys.ExecResult{ExitCode: 1, Stderr: "Module geforce_sriov_plm is in use"}, nil
				}
				return sys.ExecResult{ExitCode: 0}, nil
			}
			return sys.ExecResult{ExitCode: 0}, nil
		}

		prevAcc := defaultPCIAccessor
		prevPrep := defaultPLMBooterPreparer
		defaultPCIAccessor = mockPCI
		defaultPLMBooterPreparer = waveDFakePLMPreparer{}
		cleanup := func() {
			defaultPCIAccessor = prevAcc
			defaultPLMBooterPreparer = prevPrep
		}
		return fh, mockPCI, &events, cleanup
	}

	t.Run("tensor_fp32_only_flr_no_rescan_unbinds_before_plm_and_reprobes_after", func(t *testing.T) {
		fh, _, events, cleanup := setupPLMCompanionHost(t, false, false)
		defer cleanup()

		cfg := config.Default()
		cfg.BDFs = []devices.BDF{adaBDF}
		cfg.ARI = false
		cfg.VFBAR1 = config.VFBAR1Off
		cfg.TensorFP32 = true

		cards := []CardInfo{InspectCard(fh, adaBDF)}
		var out bytes.Buffer
		rescan, restoreBridges, err := armCardsPreLoadCtx(context.Background(), fh, cfg, cards, fastOpts(&out))
		if err != nil {
			t.Fatalf("armCardsPreLoadCtx failed: %v\nlog:\n%s", err, out.String())
		}
		defer restoreBridges()
		if rescan[adaBDF] {
			t.Fatalf("expected rescan=false for tensor_fp32-only PLM FLR")
		}

		joined := strings.Join(*events, " -> ")
		idxUnbind1 := strings.Index(joined, "unbind:"+hdaBDF.String())
		idxUnbind2 := strings.Index(joined, "unbind:"+usbBDF.String())
		idxPLM := strings.Index(joined, "plm:load")
		idxReprobe1 := strings.Index(joined, "reprobe:"+hdaBDF.String())
		idxReprobe2 := strings.Index(joined, "reprobe:"+usbBDF.String())
		if idxUnbind1 < 0 || idxUnbind2 < 0 || idxPLM < 0 || idxReprobe1 < 0 || idxReprobe2 < 0 {
			t.Fatalf("missing expected unbind/plm/reprobe events: %s", joined)
		}
		if !(idxUnbind1 < idxPLM && idxUnbind2 < idxPLM && idxPLM < idxReprobe1 && idxPLM < idxReprobe2) {
			t.Fatalf("unexpected ordering (must unbind before PLM FLR and reprobe after): %s", joined)
		}
	})

	t.Run("ari_flr_with_rescan_reprobes_when_restoreBridges_runs", func(t *testing.T) {
		fh, _, events, cleanup := setupPLMCompanionHost(t, true, false)
		defer cleanup()

		cfg := config.Default()
		cfg.BDFs = []devices.BDF{adaBDF}
		cfg.ARI = true
		cfg.VFBAR1 = config.VFBAR1Auto
		cfg.TensorFP32 = true

		cards := []CardInfo{InspectCard(fh, adaBDF)}
		var out bytes.Buffer
		rescan, restoreBridges, err := armCardsPreLoadCtx(context.Background(), fh, cfg, cards, fastOpts(&out))
		if err != nil {
			t.Fatalf("armCardsPreLoadCtx failed: %v\nlog:\n%s", err, out.String())
		}
		if !rescan[adaBDF] {
			t.Fatalf("expected rescan=true after ARI/VF-ReBAR PLM FLR")
		}
		// Before restoreBridges(), companions are unbound for Arm B rescan.
		beforeRestore := strings.Join(*events, " -> ")
		if !strings.Contains(beforeRestore, "unbind:"+hdaBDF.String()) || strings.Contains(beforeRestore, "reprobe:"+hdaBDF.String()) {
			t.Fatalf("expected companion unbound before Arm B rescan, got: %s", beforeRestore)
		}
		restoreBridges()
		afterRestore := strings.Join(*events, " -> ")
		if !strings.Contains(afterRestore, "reprobe:"+hdaBDF.String()) || !strings.Contains(afterRestore, "reprobe:"+usbBDF.String()) {
			t.Fatalf("expected companions reprobed on restoreBridges(), got: %s", afterRestore)
		}
	})

	t.Run("pinned_plm_does_not_reprobe_companions", func(t *testing.T) {
		fh, _, events, cleanup := setupPLMCompanionHost(t, true, true)
		defer cleanup()

		cfg := config.Default()
		cfg.BDFs = []devices.BDF{adaBDF}
		cfg.ARI = true
		cfg.VFBAR1 = config.VFBAR1Auto
		cfg.TensorFP32 = true

		cards := []CardInfo{InspectCard(fh, adaBDF)}
		var out bytes.Buffer
		_, restoreBridges, err := armCardsPreLoadCtx(context.Background(), fh, cfg, cards, fastOpts(&out))
		assertExitCode(t, err, ExitColdCycle)
		restoreBridges()

		joined := strings.Join(*events, " -> ")
		if !strings.Contains(joined, "unbind:"+hdaBDF.String()) {
			t.Fatalf("expected companion unbound before pinned PLM attempt: %s", joined)
		}
		if strings.Contains(joined, "reprobe:") {
			t.Fatalf("must not reprobe companions after pinned PLM cold-cycle error: %s", joined)
		}
	})
}

func TestWaveD_CF18_EnsureDeviceNodesMinorsAndCaps(t *testing.T) {
	fh := sys.NewFakeHost()
	fh.LookPaths["nvidia-modprobe"] = "/usr/bin/nvidia-modprobe"
	_ = fh.MkdirAll("/sys/module/nvidia", 0o755)
	_ = fh.MkdirAll("/sys/module/nvidia_modeset", 0o755)

	// Two GPUs: minor 0 missing /dev/nvidia0, minor 1 already present.
	fh.AddFile("/proc/driver/nvidia/gpus/0000:03:00.0/information", "Model: \t\t NVIDIA GeForce RTX 4070 SUPER\nDevice Minor: \t 0\n")
	fh.AddFile("/proc/driver/nvidia/gpus/0000:04:00.0/information", "Model: \t\t NVIDIA GeForce RTX 5060 Ti\nDevice Minor: \t 1\n")
	fh.AddFile("/dev/nvidia1", "")

	// Capability files: mig/config (minor 1, missing), mig/monitor (minor 2, already present), profiler-device (minor 3, missing).
	fh.AddFile("/proc/driver/nvidia/capabilities/mig/config", "DeviceFileMinor: 1\nDeviceFileMode: 292\nDeviceFileModify: 1\n")
	fh.AddFile("/proc/driver/nvidia/capabilities/mig/monitor", "DeviceFileMinor: 2\nDeviceFileMode: 292\nDeviceFileModify: 1\n")
	fh.AddFile("/proc/driver/nvidia/capabilities/profiler-device", "DeviceFileMinor: 3\nDeviceFileMode: 292\nDeviceFileModify: 1\n")
	fh.AddFile("/dev/nvidia-caps/nvidia-cap2", "")

	fh.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
		// Simulate non-fatal error on profiler-device to verify activation does not abort.
		if name == "nvidia-modprobe" && len(args) == 2 && args[1] == "/proc/driver/nvidia/capabilities/profiler-device" {
			return sys.ExecResult{ExitCode: 1, Stderr: "permission denied"}, nil
		}
		return sys.ExecResult{ExitCode: 0}, nil
	}

	cfg := config.Default()
	cfg.HostCUDA = true
	cfg.HostDisplay = config.HostDisplayDesktop

	var out bytes.Buffer
	ensureDeviceNodes(context.Background(), fh, cfg, fastOpts(&out))

	var calls []string
	for _, c := range fh.Calls {
		if c.Name == "nvidia-modprobe" {
			calls = append(calls, strings.Join(c.Args, " "))
		}
	}
	joined := strings.Join(calls, " | ")
	for _, want := range []string{
		"-c 255 -m",
		"-c 0",
		"-f /proc/driver/nvidia/capabilities/mig/config",
		"-f /proc/driver/nvidia/capabilities/profiler-device",
		"-u -c 0",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("expected nvidia-modprobe call %q; got: %s", want, joined)
		}
	}
	for _, forbid := range []string{
		"-c 1",
		"-f /proc/driver/nvidia/capabilities/mig/monitor",
	} {
		if strings.Contains(joined, forbid) {
			t.Errorf("unexpected nvidia-modprobe call %q for already-present node; got: %s", forbid, joined)
		}
	}
	if !strings.Contains(out.String(), "warning:") {
		t.Errorf("expected non-fatal warning for failed profiler-device modprobe, got:\n%s", out.String())
	}
}

func TestWaveD_CF28_PortableChassisAutoD3ColdGuard(t *testing.T) {
	fh := sys.NewFakeHost()
	// Unlisted Ada-range PCI ID (Device.Laptop == false), but SMBIOS reports Notebook (chassis_type=10).
	fh.AddFile("/sys/class/dmi/id/chassis_type", "10\n")
	addFakeCard(fh, fakeCardSpec{bdf: "0000:01:00.0", deviceID: 0x2699, hasSRIOV: true, totalVFs: 4})
	pfBDF, _ := devices.ParsePF("0000:01:00.0")
	devReal, _ := fh.Realpath("/sys/bus/pci/devices/0000:01:00.0")
	bridgeDir := filepath.Dir(devReal)
	fh.AddFile(filepath.Join(devReal, "d3cold_allowed"), "1\n")
	fh.AddFile(filepath.Join(devReal, "power", "control"), "auto\n")
	fh.AddFile(filepath.Join(bridgeDir, "d3cold_allowed"), "1\n")
	fh.AddFile(filepath.Join(bridgeDir, "power", "control"), "auto\n")

	card := InspectCard(fh, pfBDF)
	if card.Device.Laptop {
		t.Fatalf("expected unlisted 0x2699 to have Device.Laptop=false")
	}
	cfg := config.Default()
	cfg.BDFs = []devices.BDF{pfBDF}

	var out bytes.Buffer
	ensureLaptopD3ColdGuard(fh, cfg, card, fastOpts(&out))

	if v, _ := sys.ReadTrimmed(fh, filepath.Join(devReal, "d3cold_allowed")); v != "0" {
		t.Fatalf("PF d3cold_allowed = %q, want 0", v)
	}
	if v, _ := sys.ReadTrimmed(fh, filepath.Join(devReal, "power", "control")); v != "on" {
		t.Fatalf("PF power/control = %q, want on", v)
	}
	if v, _ := sys.ReadTrimmed(fh, filepath.Join(bridgeDir, "d3cold_allowed")); v != "0" {
		t.Fatalf("bridge d3cold_allowed = %q, want 0", v)
	}
	if v, _ := sys.ReadTrimmed(fh, filepath.Join(bridgeDir, "power", "control")); v != "on" {
		t.Fatalf("bridge power/control = %q, want on", v)
	}
}

func TestWaveD_CF30_HostFBDevOverrideInDisplayLoad(t *testing.T) {
	adaBDF, _ := devices.ParsePF("0000:03:00.0")
	cases := []struct {
		name      string
		display   config.HostDisplayMode
		fbdev     config.HostFBDevMode
		wantArg   string
		forbidArg string
	}{
		{"desktop_auto", config.HostDisplayDesktop, config.HostFBDevAuto, "fbdev=0", "fbdev=1"},
		{"desktop_on", config.HostDisplayDesktop, config.HostFBDevOn, "fbdev=1", "fbdev=0"},
		{"console_auto", config.HostDisplayConsole, config.HostFBDevAuto, "fbdev=1", "fbdev=0"},
		{"console_off", config.HostDisplayConsole, config.HostFBDevOff, "fbdev=0", "fbdev=1"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fh := sys.NewFakeHost()
			addFakeCard(fh, fakeCardSpec{bdf: "0000:03:00.0", deviceID: 0x2783, bootVGA: true, driver: "nvidia"})

			cfg := config.Default()
			cfg.BDFs = []devices.BDF{adaBDF}
			cfg.HostDisplay = tc.display
			cfg.HostFBDev = tc.fbdev

			var out bytes.Buffer
			if err := finishDisplayAndCUDA(context.Background(), fh, cfg, []CardInfo{InspectCard(fh, adaBDF)}, "", fastOpts(&out)); err != nil {
				t.Fatalf("finishDisplayAndCUDA(%s): %v", tc.name, err)
			}
			var drmArgs string
			for _, call := range fh.Calls {
				if call.Name == "modprobe" && len(call.Args) > 0 && call.Args[0] == "nvidia_drm" {
					drmArgs = strings.Join(call.Args, " ")
					break
				}
			}
			if !strings.Contains(drmArgs, tc.wantArg) || strings.Contains(drmArgs, tc.forbidArg) {
				t.Fatalf("%s: nvidia_drm args = %q, want %q without %q", tc.name, drmArgs, tc.wantArg, tc.forbidArg)
			}
		})
	}
}
