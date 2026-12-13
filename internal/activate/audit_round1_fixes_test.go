// SPDX-License-Identifier: MIT

package activate

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/noon-at-cgn/geforce-sriov/internal/booter"
	"github.com/noon-at-cgn/geforce-sriov/internal/config"
	"github.com/noon-at-cgn/geforce-sriov/internal/devices"
	"github.com/noon-at-cgn/geforce-sriov/internal/driver"
	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
)

func TestAuditRound1_P0_1_And_P2_1_SystemdUnitsOrderingCycleFree(t *testing.T) {
	lpRaw, err := os.ReadFile(filepath.Join("..", "..", "systemd", "geforce-sriov-livepatch.service.in"))
	if err != nil {
		t.Fatalf("read livepatch unit: %v", err)
	}
	lp := string(lpRaw)
	for _, rawLine := range strings.Split(lp, "\n") {
		line := strings.TrimSpace(rawLine)
		if strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "RequiresMountsFor=") {
			t.Fatalf("geforce-sriov-livepatch.service.in must not set RequiresMountsFor= alongside Before=systemd-udevd.service (causes boot ordering cycle on split /var or /usr/local)")
		}
	}
	if !strings.Contains(lp, "ConditionFileIsExecutable=@BINDIR@/geforce-sriov") {
		t.Fatalf("geforce-sriov-livepatch.service.in must guard early execution with ConditionFileIsExecutable=@BINDIR@/geforce-sriov")
	}

	rtRaw, err := os.ReadFile(filepath.Join("..", "..", "systemd", "geforce-sriov-retype.path.in"))
	if err != nil {
		t.Fatalf("read retype path unit: %v", err)
	}
	rt := string(rtRaw)
	for _, want := range []string{"DefaultDependencies=no", "Conflicts=shutdown.target", "Before=shutdown.target"} {
		if !strings.Contains(rt, want) {
			t.Fatalf("geforce-sriov-retype.path.in missing %q", want)
		}
	}
}

func TestAuditRound1_P1_1_RunLivepatchHonorsPrepareAttemptAndPinnedPLM(t *testing.T) {
	bdf, _ := devices.ParsePF("0000:03:00.0")

	t.Run("same_boot_prepare_attempt_refuses", func(t *testing.T) {
		fh := sys.NewFakeHost()
		fh.Boot = "boot-aaa"
		addFakeCard(fh, fakeCardSpec{bdf: "0000:03:00.0", deviceID: 0x2786, hasSRIOV: false})
		fh.AddFileBytes(config.PrepareAttemptPath, config.FormatPrepareAttempt(config.PrepareAttempt{
			BootID: "boot-aaa",
			Reason: "remove-rescan:0000:03:00.0",
		}), 0o644)

		cfg := config.Default()
		cfg.BDFs = []devices.BDF{bdf}
		var out bytes.Buffer
		err := RunLivepatch(context.Background(), fh, cfg, fastOpts(&out))
		var exitE *ExitError
		if !errors.As(err, &exitE) || exitE.Code != ExitColdCycle {
			t.Fatalf("RunLivepatch with same-boot prepare-attempt: got %v, want ExitColdCycle", err)
		}
	})

	t.Run("pinned_plm_module_refuses_even_with_force", func(t *testing.T) {
		fh := sys.NewFakeHost()
		fh.AddFile("/proc/sys/kernel/random/boot_id", "boot-bbb\n")
		addFakeCard(fh, fakeCardSpec{bdf: "0000:03:00.0", deviceID: 0x2786, hasSRIOV: false})
		fh.AddFile("/sys/module/geforce_sriov_plm/refcnt", "1\n")
		fh.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			if name == "modprobe" && len(args) == 2 && args[0] == "-r" && args[1] == "geforce_sriov_plm" {
				return sys.ExecResult{ExitCode: 1, Stderr: "Module geforce_sriov_plm is in use"}, errors.New("exit 1")
			}
			return sys.ExecResult{}, nil
		}

		cfg := config.Default()
		cfg.BDFs = []devices.BDF{bdf}
		var out bytes.Buffer
		opts := fastOpts(&out)
		opts.Force = true
		opts.LoadDriver = true
		err := RunLivepatch(context.Background(), fh, cfg, opts)
		var exitE *ExitError
		if !errors.As(err, &exitE) || exitE.Code != ExitColdCycle {
			t.Fatalf("RunLivepatch with pinned PLM module: got %v, want ExitColdCycle", err)
		}
	})
}

func TestAuditRound1_P1_2_BuildGPUAllowSecondaryBootVGA0AndModprobePersistence(t *testing.T) {
	gpuA, _ := devices.ParsePF("0000:01:00.0")
	gpuB, _ := devices.ParsePF("0000:04:00.0")

	t.Run("selected_boot_vga_0_preserved_from_modprobe_before_nvidia_drm_loads", func(t *testing.T) {
		fh := sys.NewFakeHost()
		addFakeCard(fh, fakeCardSpec{bdf: "0000:01:00.0", deviceID: 0x2684, bootVGA: true, driver: "nvidia"})
		addFakeCard(fh, fakeCardSpec{bdf: "0000:04:00.0", deviceID: 0x2d04, bootVGA: false, driver: "nvidia"})
		fh.AddFile(driver.ModprobeDisplayPath, "options nvidia_modeset gpu_allow=0x100,0x400\noptions nvidia_drm modeset=1 fbdev=0 gpu_allow=0x100,0x400\n")

		cfg := config.Default()
		cfg.BDFs = []devices.BDF{gpuA, gpuB}
		cfg.HostDisplay = config.HostDisplayDesktop

		cards := []CardInfo{InspectCard(fh, gpuA), InspectCard(fh, gpuB)}
		if got := BuildGPUAllowForHost(fh, cfg, cards); got != "0x100,0x400" {
			t.Fatalf("BuildGPUAllowForHost before nvidia_drm load = %q, want 0x100,0x400", got)
		}
	})

	t.Run("hybrid_igpu_plus_selected_vgpu_plus_unselected_bootvga0_display_nvidia", func(t *testing.T) {
		fh := sys.NewFakeHost()
		// Intel iGPU has boot_vga=1; both NVIDIA GPUs have boot_vga=0 and no DRM connectors yet.
		fh.AddFile("/sys/bus/pci/devices/0000:00:02.0/vendor", "0x8086\n")
		fh.AddFile("/sys/bus/pci/devices/0000:00:02.0/class", "0x030000\n")
		fh.AddFile("/sys/bus/pci/devices/0000:00:02.0/boot_vga", "1\n")
		addFakeCard(fh, fakeCardSpec{bdf: "0000:01:00.0", deviceID: 0x2d04, bootVGA: false, driver: "nvidia"})
		addFakeCard(fh, fakeCardSpec{bdf: "0000:04:00.0", deviceID: 0x2684, bootVGA: false, driver: "nvidia"})

		cfg := config.Default()
		cfg.BDFs = []devices.BDF{gpuA} // 01:00.0 selected for vGPU; 04:00.0 unselected for display
		cfg.HostDisplay = config.HostDisplayDesktop

		selected := []CardInfo{InspectCard(fh, gpuA)}
		// Must allow unselected 04:00.0 (0x400) and NOT fall back to selected vGPU 01:00.0 (0x100)!
		if got := BuildGPUAllowForHost(fh, cfg, selected); got != "0x400" {
			t.Fatalf("hybrid + unselected boot_vga=0 display (desktop) = %q, want 0x400", got)
		}

		cfgOff := cfg
		cfgOff.HostDisplay = config.HostDisplayOff
		if got := BuildGPUAllowForHost(fh, cfgOff, selected); got != "0x400" {
			t.Fatalf("hybrid + unselected boot_vga=0 display (off) = %q, want 0x400", got)
		}
	})
}

func TestAuditRound1_P1_8_CompanionErrorPathsAndPMRestoreOrder(t *testing.T) {
	pfBDF, _ := devices.ParsePF("0000:03:00.0")
	hdaBDF, _ := devices.ParseBDF("0000:03:00.1")

	t.Run("rescanCard_pf_remove_error_rescans_removed_companion_and_clears_attempt", func(t *testing.T) {
		fh := sys.NewFakeHost()
		addFakeCard(fh, fakeCardSpec{
			bdf:      "0000:03:00.0",
			deviceID: 0x2786,
			companions: []struct{ bdf, driver string }{
				{bdf: hdaBDF.String(), driver: "snd_hda_intel"},
			},
		})
		rescanTriggered := false
		fh.WriteHook = func(resolvedPath string, data []byte) error {
			if strings.HasSuffix(resolvedPath, "/0000:03:00.0/remove") {
				return errors.New("device busy")
			}
			if strings.HasSuffix(resolvedPath, "/rescan") {
				rescanTriggered = true
			}
			return nil
		}

		cfg := config.Default()
		cfg.BDFs = []devices.BDF{pfBDF}
		card := InspectCard(fh, pfBDF)
		var out bytes.Buffer
		err := rescanCard(context.Background(), fh, cfg, &card, fastOpts(&out))
		if err == nil {
			t.Fatalf("expected rescanCard to fail when PF remove fails")
		}
		if !rescanTriggered {
			t.Fatalf("expected bridge rescan to recover already-removed companion .1")
		}
		if _, statErr := fh.Stat(config.PrepareAttemptPath); statErr == nil {
			t.Fatalf("prepare-attempt lock must be removed when PF was never removed and bridge rescan succeeded")
		}
	})

	t.Run("plm_skips_flr_when_companion_unbind_fails", func(t *testing.T) {
		fh := sys.NewFakeHost()
		addFakeCard(fh, fakeCardSpec{
			bdf:      "0000:03:00.0",
			deviceID: 0x2783,
			hasSRIOV: true,
			totalVFs: 4,
			companions: []struct{ bdf, driver string }{
				{bdf: hdaBDF.String(), driver: "snd_hda_intel"},
			},
		})
		fh.AddFile("/sys/bus/pci/drivers_probe", "")

		plmInvoked := false
		fh.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			if name == "modinfo" && len(args) == 1 && args[0] == "geforce_sriov_plm" {
				return sys.ExecResult{ExitCode: 0}, nil
			}
			if name == "modprobe" && len(args) >= 1 && args[0] == "geforce_sriov_plm" {
				plmInvoked = true
			}
			return sys.ExecResult{}, nil
		}
		fh.WriteHook = func(resolvedPath string, data []byte) error {
			if strings.HasSuffix(resolvedPath, "/unbind") {
				return errors.New("busy")
			}
			return nil
		}

		acc := newMockPCIAccessor()
		acc.initCard(pfBDF, makeAuditReBARConfigSpace(), map[uint32]uint32{
			booter.RegPMCBoot42:    0x194000a1,
			booter.PLMSriovARI:     booter.PLMColdLocked,
			booter.PLMVFBAR1:       booter.PLMColdLocked,
			booter.PLMFeatOvr:      booter.PLMColdLocked,
			booter.RegFeatReadout1: 0x00000000,
		})
		origAcc := defaultPCIAccessor
		origPrep := defaultPLMBooterPreparer
		defaultPCIAccessor = acc
		defaultPLMBooterPreparer = waveDFakePLMPreparer{}
		defer func() {
			defaultPCIAccessor = origAcc
			defaultPLMBooterPreparer = origPrep
		}()

		cfg := config.Default()
		cfg.BDFs = []devices.BDF{pfBDF}
		cfg.VFs = 8
		cards := []CardInfo{InspectCard(fh, pfBDF)}
		var out bytes.Buffer
		_, restoreBridges, err := armCardsPreLoadCtx(context.Background(), fh, cfg, cards, fastOpts(&out))
		defer restoreBridges()
		if err != nil {
			t.Fatalf("unexpected fatal error: %v", err)
		}
		if plmInvoked {
			t.Fatalf("geforce_sriov_plm must NOT run pcie_flr while companion unbind failed")
		}
	})

	t.Run("restoreBridges_reprobes_companions_before_bridge_power_auto", func(t *testing.T) {
		fh := sys.NewFakeHost()
		addFakeCard(fh, fakeCardSpec{
			bdf:      "0000:03:00.0",
			deviceID: 0x2783,
			hasSRIOV: true,
			totalVFs: 4,
			companions: []struct{ bdf, driver string }{
				{bdf: hdaBDF.String(), driver: "snd_hda_intel"},
			},
		})
		fh.AddFile("/sys/bus/pci/drivers_probe", "")
		fh.AddFile("/sys/devices/pci0000:00/0000:00:03.0/power/control", "auto\n")
		fh.AddFile("/sys/devices/pci0000:00/0000:00:03.0/0000:03:00.0/power/control", "auto\n")

		var events []string
		fh.WriteHook = func(resolvedPath string, data []byte) error {
			val := strings.TrimSpace(string(data))
			if resolvedPath == "/sys/bus/pci/drivers_probe" {
				events = append(events, "reprobe:"+val)
			}
			if strings.HasSuffix(resolvedPath, "/power/control") && val == "auto" {
				events = append(events, "pm-auto:"+resolvedPath)
			}
			return nil
		}
		acc := newMockPCIAccessor()
		acc.initCard(pfBDF, makeAuditReBARConfigSpace(), map[uint32]uint32{
			booter.RegPMCBoot42:    0x194000a1,
			booter.PLMSriovARI:     booter.PLMColdLocked,
			booter.PLMVFBAR1:       booter.PLMColdLocked,
			booter.PLMFeatOvr:      booter.PLMColdLocked,
			booter.RegFeatReadout1: 0x00000000,
		})
		fh.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			if name == "modinfo" && len(args) == 1 && args[0] == "geforce_sriov_plm" {
				return sys.ExecResult{ExitCode: 0}, nil
			}
			if name == "modprobe" && len(args) >= 1 && args[0] == "geforce_sriov_plm" {
				acc.bar0[pfBDF][booter.PLMSriovARI] = booter.PLMOpen
				acc.bar0[pfBDF][booter.PLMVFBAR1] = booter.PLMOpen
				acc.bar0[pfBDF][booter.PLMFeatOvr] = booter.PLMOpen
				return sys.ExecResult{ExitCode: 0}, nil
			}
			return sys.ExecResult{ExitCode: 0}, nil
		}
		origAcc := defaultPCIAccessor
		origPrep := defaultPLMBooterPreparer
		defaultPCIAccessor = acc
		defaultPLMBooterPreparer = waveDFakePLMPreparer{}
		defer func() {
			defaultPCIAccessor = origAcc
			defaultPLMBooterPreparer = origPrep
		}()

		cfg := config.Default()
		cfg.BDFs = []devices.BDF{pfBDF}
		cfg.VFs = 8
		cards := []CardInfo{InspectCard(fh, pfBDF)}
		var out bytes.Buffer
		_, restoreBridges, err := armCardsPreLoadCtx(context.Background(), fh, cfg, cards, fastOpts(&out))
		if err != nil {
			t.Fatalf("armCardsPreLoadCtx: %v", err)
		}
		events = nil
		restoreBridges()

		idxReprobe, idxPMAuto := -1, -1
		for i, ev := range events {
			if strings.HasPrefix(ev, "reprobe:") && idxReprobe == -1 {
				idxReprobe = i
			}
			if strings.HasPrefix(ev, "pm-auto:") && idxPMAuto == -1 {
				idxPMAuto = i
			}
		}
		if idxReprobe == -1 || idxPMAuto == -1 || idxReprobe >= idxPMAuto {
			t.Fatalf("expected companion reprobe BEFORE bridge power/control=auto, events=%v", events)
		}
	})
}

func TestAuditRound1_P1_9_EnsureDeviceNodesHeadlessProvisionsCaps(t *testing.T) {
	fh := sys.NewFakeHost()
	fh.AddFile("/sys/module/nvidia/refcnt", "0\n")
	fh.AddFile("/proc/driver/nvidia/gpus/0000:04:00.0/information", "Model: RTX\nDevice Minor: 0\n")
	fh.AddFile("/proc/driver/nvidia/capabilities/mig/config", "DeviceFileMinor: 1\n")
	fh.AddFile("/proc/driver/nvidia/capabilities/profiler-device", "DeviceFileMinor: 3\n")
	fh.AddFile("/usr/bin/nvidia-modprobe", "#!/bin/sh\n")
	fh.LookPaths["nvidia-modprobe"] = "/usr/bin/nvidia-modprobe"

	var calls []string
	fh.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
		if name == "nvidia-modprobe" {
			calls = append(calls, strings.Join(args, " "))
		}
		return sys.ExecResult{}, nil
	}

	cfg := config.Default()
	cfg.HostDisplay = config.HostDisplayOff
	cfg.HostCUDA = false
	var out bytes.Buffer
	ensureDeviceNodes(context.Background(), fh, cfg, fastOpts(&out))

	joined := strings.Join(calls, " | ")
	for _, want := range []string{"-c 255", "-c 0", "-f /proc/driver/nvidia/capabilities/mig/config", "-f /proc/driver/nvidia/capabilities/profiler-device"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("headless ensureDeviceNodes missing %q; calls=%q", want, joined)
		}
	}
}

func TestAuditRound1_CF22_VFParamsOmitsFractionalP2POnMIG(t *testing.T) {
	pf1, _ := devices.ParsePF("0000:03:00.0")
	pf2, _ := devices.ParsePF("0000:04:00.0")
	vf1, _ := devices.ParseBDF("0000:03:00.2")
	vf2, _ := devices.ParseBDF("0000:04:00.2")

	fh := sys.NewFakeHost()
	fh.AddFile("/sys/module/nvidia/refcnt", "1\n")
	fh.AddFile("/sys/bus/pci/devices/0000:03:00.2/nvidia/current_vgpu_type", "0\n")
	fh.AddFile("/sys/bus/pci/devices/0000:03:00.2/nvidia/vgpu_params", "\n")
	fh.AddFile("/sys/bus/pci/devices/0000:04:00.2/nvidia/current_vgpu_type", "0\n")
	fh.AddFile("/sys/bus/pci/devices/0000:04:00.2/nvidia/vgpu_params", "\n")
	// Type 1540 on pf2 is a MIG-backed profile; type 1521 on pf1 is non-MIG fractional.
	fh.AddFile("/sys/bus/pci/devices/0000:04:00.2/mdev_supported_types/nvidia-1540/name", "NVIDIA RTX PRO 6000-1-12Q\n")
	fh.AddFile("/sys/bus/pci/devices/0000:03:00.2/mdev_supported_types/nvidia-1521/name", "NVIDIA RTX PRO 6000-8Q\n")

	cfg := config.Default()
	cfg.BDFs = []devices.BDF{pf1, pf2}
	cfg.P2P = config.P2POn

	var out bytes.Buffer
	if err := assignVFType(fh, cfg, pf1, vf1, 1521, fastOpts(&out)); err != nil {
		t.Fatalf("assignVFType non-MIG: %v", err)
	}
	if err := assignVFType(fh, cfg, pf2, vf2, 1540, fastOpts(&out)); err != nil {
		t.Fatalf("assignVFType MIG: %v", err)
	}
	p1, _ := fh.ReadFile("/sys/bus/pci/devices/0000:03:00.2/nvidia/vgpu_params")
	p2, _ := fh.ReadFile("/sys/bus/pci/devices/0000:04:00.2/nvidia/vgpu_params")
	if !strings.Contains(string(p1), "enable_p2p_on_fractional_profile=1") {
		t.Fatalf("non-MIG multi-GPU VF must include enable_p2p_on_fractional_profile=1, got %q", string(p1))
	}
	if strings.Contains(string(p2), "enable_p2p_on_fractional_profile=1") {
		t.Fatalf("MIG VF must omit enable_p2p_on_fractional_profile=1, got %q", string(p2))
	}
}
