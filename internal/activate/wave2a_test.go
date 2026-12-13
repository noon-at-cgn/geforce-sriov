// SPDX-License-Identifier: MIT

package activate

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"path/filepath"
	"strings"
	"testing"

	"github.com/noon-at-cgn/geforce-sriov/internal/config"
	"github.com/noon-at-cgn/geforce-sriov/internal/devices"
	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
)

// P0-1: Default vf_bar1=auto must NOT abort idempotent activate or second-GPU
// activation when a VM is already running on an already-configured VF.
func TestWave2A_P0_1_ActiveVFSkipsWhenMatchingUnderDefaultVFBAR1Auto(t *testing.T) {
	fh := sys.NewFakeHost()
	_ = fh.MkdirAll("/run/systemd/system", 0o755)
	pf1 := devices.BDF{Domain: 0, Bus: 0x04, Slot: 0, Func: 0}
	pf2 := devices.BDF{Domain: 0, Bus: 0x05, Slot: 0, Func: 0}
	vf1a := "0000:04:00.2"
	vf1b := "0000:04:00.3"
	vf2a := "0000:05:00.2"

	addFakeCard(fh, fakeCardSpec{bdf: pf1.String(), deviceID: 0x2684, driver: "nvidia", hasSRIOV: true, totalVFs: 4, numVFs: 2})
	addFakeVFs(fh, pf1.String(), []string{vf1a, vf1b}, "nvidia", 0)
	addFakeCard(fh, fakeCardSpec{bdf: pf2.String(), deviceID: 0x2684, driver: "nvidia", hasSRIOV: true, totalVFs: 4, numVFs: 1})
	addFakeVFs(fh, pf2.String(), []string{vf2a}, "nvidia", 0)

	// VM running on vf1a with type 943 and matching FRL=off param.
	vf1aReal, _ := fh.Realpath("/sys/bus/pci/devices/" + vf1a)
	fh.AddFile(filepath.Join(vf1aReal, "nvidia", "current_vgpu_type"), "943\n")
	fh.AddFile(filepath.Join(vf1aReal, "nvidia", "vgpu_params"), "frame_rate_limiter=0,linux_interrupt_optimization=1,override_bar1_size=1\n")
	fh.AddFile("/proc/9001/cmdline", "/usr/bin/qemu-system-x86_64\x00-device\x00vfio-pci,host="+vf1a+"\x00")

	// Default config has VFBAR1="auto"!
	cfg := config.Default()
	cfg.BDFs = []devices.BDF{pf1, pf2}
	cfg.TypePerCard[pf1] = 943
	cfg.TypePerCard[pf2] = 943
	cfg.FRL = config.FRLOff

	var out bytes.Buffer
	cards := []CardInfo{InspectCard(fh, pf1), InspectCard(fh, pf2)}
	if err := configureCardsVFs(context.Background(), fh, cfg, cards, fastOpts(&out)); err != nil {
		t.Fatalf("expected matching active VF to be skipped under vf_bar1=auto, got error: %v\nlog:\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), "skipping active VM VF") {
		t.Fatalf("expected skipping active VM VF log, got:\n%s", out.String())
	}
	// Idle vf1b and GPU 2's vf2a must still be configured!
	if got := readVFCurrentType(fh, devices.BDF{Bus: 0x04, Func: 3}); got != 943 {
		t.Fatalf("idle vf1b type = %d, want 943", got)
	}
	if got := readVFCurrentType(fh, devices.BDF{Bus: 0x05, Func: 2}); got != 943 {
		t.Fatalf("GPU 2 vf2a type = %d, want 943", got)
	}

	// Diverging type on active vf1a MUST still be refused (ExitRefused).
	cfg.TypePerCard[pf1] = 1525
	err := configureCardsVFs(context.Background(), fh, cfg, cards, fastOpts(&out))
	var ee *ExitError
	if !errors.As(err, &ee) || ee.Code != ExitRefused {
		t.Fatalf("expected ExitRefused when active VF type diverges, got %v", err)
	}
}

// P1-6: IsVFActiveInVM detects non-qemu hypervisors (cloud-hypervisor, crosvm, kvm)
// and hypervisor-agnostic /dev/vfio/<iommu_group> FD holders.
func TestWave2A_P1_6_IsVFActiveInVMNonQemuAndVFIOGroup(t *testing.T) {
	vf := devices.BDF{Domain: 0, Bus: 0x04, Slot: 0, Func: 2}
	vfStr := vf.String()

	t.Run("cloud_hypervisor_cmdline", func(t *testing.T) {
		fh := sys.NewFakeHost()
		fh.AddSymlink("/sys/bus/pci/devices/"+vfStr+"/driver", "/sys/bus/pci/drivers/nvidia")
		fh.AddFile("/proc/2001/cmdline", "/usr/bin/cloud-hypervisor\x00--device\x00path=/sys/bus/pci/devices/"+vfStr+"\x00")
		active, reason := IsVFActiveInVM(fh, vf)
		if !active {
			t.Fatalf("expected cloud-hypervisor VF detected as active")
		}
		if !strings.Contains(reason, "2001") {
			t.Fatalf("unexpected reason: %q", reason)
		}
	})

	t.Run("vfio_group_fd_holder", func(t *testing.T) {
		fh := sys.NewFakeHost()
		fh.AddSymlink("/sys/bus/pci/devices/"+vfStr+"/driver", "/sys/bus/pci/drivers/nvidia")
		fh.AddSymlink("/sys/bus/pci/devices/"+vfStr+"/iommu_group", "/sys/kernel/iommu_groups/42")
		fh.AddFile("/sys/kernel/iommu_groups/42/devices/"+vfStr, "")
		fh.AddFile("/proc/3001/cmdline", "/opt/custom-vmm\x00--vm\x00demo\x00")
		fh.AddSymlink("/proc/3001/fd/7", "/dev/vfio/42")
		active, reason := IsVFActiveInVM(fh, vf)
		if !active {
			t.Fatalf("expected custom VMM holding /dev/vfio/42 detected as active")
		}
		if !strings.Contains(reason, "/dev/vfio/42") {
			t.Fatalf("unexpected reason: %q", reason)
		}
	})
}

// P1-7: startVGPUMgrDirect fails if daemon exits immediately; StopVGPUMgrDirect
// skips zombies and re-verifies comm before SIGKILL.
func TestWave2A_P1_7_StartVGPUMgrDirectFailsOnImmediateCrash(t *testing.T) {
	fh := newUnraidFakeHost()
	fh.LookPaths["nvidia-vgpu-mgr"] = "/usr/bin/nvidia-vgpu-mgr"
	fh.ExecEnvHandler = func(_ []string, _ string, name string, _ []string) (sys.ExecResult, error) {
		if name == "sh" {
			fh.AddFile("/var/log/nvidia-vgpu-mgr.log", "fatal: missing libnvidia-vgpu.so\n")
			return sys.ExecResult{Stdout: "9999\n", ExitCode: 0}, nil
		}
		return sys.ExecResult{}, nil
	}
	var out bytes.Buffer
	err := startVGPUMgrDirect(context.Background(), fh, fastOpts(&out))
	if err == nil {
		t.Fatalf("expected error when nvidia-vgpu-mgr exits immediately after launch")
	}
	if !strings.Contains(err.Error(), "missing libnvidia-vgpu.so") {
		t.Fatalf("expected crash detail in error, got: %v", err)
	}
}

// P1-8: ensureDaemons uses isSystemdVGPUDHealthy for Type=oneshot nvidia-vgpud.service.
func TestWave2A_P1_8_EnsureDaemonsAcceptsHealthyOneshotVGPUD(t *testing.T) {
	fh := sys.NewFakeHost()
	_ = fh.MkdirAll("/run/systemd/system", 0o755)
	fh.UnitsActive["nvidia-vgpu-mgr.service"] = true
	fh.UnitsActive["nvidia-vgpud.service"] = false

	startedVGPUD := false
	restartedMgr := false
	fh.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
		if name == "systemctl" && len(args) >= 1 {
			switch args[0] {
			case "show":
				return sys.ExecResult{
					Stdout: "ActiveState=inactive\nSubState=dead\nType=oneshot\nResult=success\nExecMainStatus=0\nExecMainStartTimestampMonotonic=123456\n",
				}, nil
			case "start":
				if len(args) >= 2 && args[1] == "nvidia-vgpud.service" {
					startedVGPUD = true
				}
			case "restart":
				if len(args) >= 2 && args[1] == "nvidia-vgpu-mgr.service" {
					restartedMgr = true
				}
			}
		}
		return sys.ExecResult{}, nil
	}

	var out bytes.Buffer
	if err := ensureDaemons(context.Background(), fh, nil, fastOpts(&out)); err != nil {
		t.Fatalf("ensureDaemons: %v", err)
	}
	if startedVGPUD || restartedMgr {
		t.Fatalf("healthy oneshot nvidia-vgpud must not be restarted (startedVGPUD=%v restartedMgr=%v)", startedVGPUD, restartedMgr)
	}
}

type failWritePathHost struct {
	*sys.FakeHost
	failPath string
	failErr  error
}

func (f *failWritePathHost) WriteFile(p string, data []byte, perm fs.FileMode) error {
	if p == f.failPath {
		return f.failErr
	}
	return f.FakeHost.WriteFile(p, data, perm)
}

// P1-9: enableCardVFsNative restores unbindLock=0 on PF unbind failure.
func TestWave2A_P1_9_EnableCardVFsNativeRestoresUnbindLockOnFailure(t *testing.T) {
	fh := sys.NewFakeHost()
	pf := devices.BDF{Domain: 0, Bus: 0x04, Slot: 0, Func: 0}
	addFakeCard(fh, fakeCardSpec{bdf: pf.String(), deviceID: 0x2684, driver: "nvidia", hasSRIOV: true, totalVFs: 4, numVFs: 0})
	_ = fh.MkdirAll("/sys/bus/pci/drivers/pci-pf-stub", 0o755)
	_ = fh.MkdirAll("/sys/bus/pci/drivers/nvidia", 0o755)
	unbindLock := "/proc/driver/nvidia/gpus/" + pf.String() + "/unbindLock"
	fh.AddFile(unbindLock, "0\n")
	wrapped := &failWritePathHost{
		FakeHost: fh,
		failPath: "/sys/bus/pci/drivers/nvidia/unbind",
		failErr:  errors.New("device busy"),
	}

	var out bytes.Buffer
	card := InspectCard(wrapped, pf)
	err := enableCardVFsNative(context.Background(), wrapped, &card, 4, fastOpts(&out))
	if err == nil {
		t.Fatalf("expected enableCardVFsNative to fail when PF unbind fails")
	}
	gotLock, _ := sys.ReadTrimmed(fh, unbindLock)
	if gotLock != "0" {
		t.Fatalf("unbindLock = %q after PF unbind failure, want 0", gotLock)
	}
}

// P0-5: verifyPFBAR1AfterRescan runs even when needsRescan == false (e.g. Blackwell / already-ARI).
func TestWave2A_P0_5_VerifyPFBAR1RunsWithoutRescan(t *testing.T) {
	fh := sys.NewFakeHost()
	pf := devices.BDF{Domain: 0, Bus: 0x03, Slot: 0, Func: 0}
	addFakeCard(fh, fakeCardSpec{bdf: pf.String(), deviceID: 0x2bb5, driver: "", hasSRIOV: true, totalVFs: 8, numVFs: 0})
	// Simulate BAR1 = 256 MiB while PFBAR1TargetMiB = 16384 MiB (e.g. after FLR or deferred resize).
	pfReal, _ := fh.Realpath("/sys/bus/pci/devices/" + pf.String())
	fh.AddFile(filepath.Join(pfReal, "resource"),
		"0x00000000fa000000 0x00000000faffffff 0x0000000000040200\n"+
			"0x0000001000000000 0x000000100fffffff 0x000000000014220c\n")
	fh.AddFile(filepath.Join(pfReal, "resource1_resize"), "0000000000007fff\n")

	cards := []CardInfo{InspectCard(fh, pf)}
	cards[0].PFBAR1TargetMiB = 16384
	cfg := config.Default()
	cfg.BDFs = []devices.BDF{pf}
	lp := LivepatchPlan{}

	var out bytes.Buffer
	if err := prepareCardsPCIWithRescan(context.Background(), fh, cfg, cards, lp, nil, fastOpts(&out)); err != nil {
		t.Fatalf("prepareCardsPCIWithRescan: %v", err)
	}
	if !strings.Contains(out.String(), "reverted PF BAR1 to 256 MiB") {
		t.Fatalf("expected verifyPFBAR1AfterRescan to run when needsRescan==false, log:\n%s", out.String())
	}
}

// P2-2: warnBuildRecordDrift checks per-kernel driver-builds/<kver> before driver-build.
func TestWave2A_P2_2_WarnBuildRecordDriftPrefersPerKernelRecord(t *testing.T) {
	fh := sys.NewFakeHost()
	fh.Kernel = "7.0.15-1-pve"
	stale := config.BuildRecord{Kernel: "7.0.14-16-pve", DriverVersion: "620.70.04"}
	fresh := config.BuildRecord{Kernel: "7.0.15-1-pve", DriverVersion: "620.70.04"}
	fh.AddFileBytes(config.DriverBuildPath, config.FormatBuildRecord(stale), 0o644)
	fh.AddFileBytes(config.DriverBuildPathForKernel("7.0.15-1-pve"), config.FormatBuildRecord(fresh), 0o644)

	var out bytes.Buffer
	warnBuildRecordDrift(fh, fastOpts(&out))
	if strings.Contains(out.String(), "driver-build record is for kernel") {
		t.Fatalf("unexpected drift warning when driver-builds/<runningKernel> matches:\n%s", out.String())
	}
}

// P1-5: Both runCapkeeper and repairSingleVF solve and write nvidia/placement_id on mixed-size cards.
func TestWave2A_P1_5_CapkeeperAndRetypeWritePlacementID(t *testing.T) {
	adaBDF := devices.BDF{Domain: 0, Bus: 0x03, Slot: 0, Func: 0}
	vfs3 := []string{"0000:03:00.4", "0000:03:00.5", "0000:03:00.6"}
	fh := sys.NewFakeHost()
	_ = fh.MkdirAll("/run/systemd/system", 0o755)
	fh.UnitsActive["nvidia-vgpu-mgr.service"] = true
	addFakeCard(fh, fakeCardSpec{bdf: adaBDF.String(), deviceID: 0x2783, hasSRIOV: true, totalVFs: 3, numVFs: 3, driver: "nvidia"})
	addFakeVFs(fh, adaBDF.String(), vfs3, "nvidia", 0)
	for _, vf := range vfs3 {
		real, _ := fh.Realpath("/sys/bus/pci/devices/" + vf)
		fh.AddFile(filepath.Join(real, "nvidia", "placement_id"), "65535\n")
	}
	fh.AddFile(config.TypeTableXMLPath, scaledAda12GXML)
	fh.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
		if name == "nvidia-smi" && strings.Contains(strings.Join(args, " "), "--query-gpu=pci.bus_id,memory.total") {
			return sys.ExecResult{Stdout: "00000000:03:00.0, 12282\n"}, nil
		}
		return sys.ExecResult{}, nil
	}

	cfg := config.Default()
	cfg.BDFs = []devices.BDF{adaBDF}
	cfg.VFs = 3
	cfg.VFTypesPerCard[adaBDF] = []int{942, 944, 945}

	// 1. Capkeeper restores type AND placement_id [6, 8, 0] for VFs reset to type 0.
	var out bytes.Buffer
	if err := RunRetype(context.Background(), fh, cfg, "", &out); err != nil {
		t.Fatalf("RunRetype (capkeeper): %v\nlog:\n%s", err, out.String())
	}
	wantPIDs := []string{"6", "8", "0"}
	for i, vf := range vfs3 {
		got, _ := fh.ReadFile("/sys/bus/pci/devices/" + vf + "/nvidia/placement_id")
		if string(got) != wantPIDs[i] {
			t.Fatalf("capkeeper %s placement_id = %q, want %q", vf, string(got), wantPIDs[i])
		}
	}

	// 2. Single-VF repairSingleVF resets placement_id back to solved ID "8" for VF1.
	real1, _ := fh.Realpath("/sys/bus/pci/devices/" + vfs3[1])
	fh.AddFile(filepath.Join(real1, "nvidia", "placement_id"), "65535\n")
	out.Reset()
	if err := RunRetype(context.Background(), fh, cfg, vfs3[1], &out); err != nil {
		t.Fatalf("RunRetype (single VF): %v\nlog:\n%s", err, out.String())
	}
	got1, _ := fh.ReadFile("/sys/bus/pci/devices/" + vfs3[1] + "/nvidia/placement_id")
	if string(got1) != "8" {
		t.Fatalf("repairSingleVF %s placement_id = %q, want 8", vfs3[1], string(got1))
	}
}
