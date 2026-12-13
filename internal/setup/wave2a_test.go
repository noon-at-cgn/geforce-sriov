// SPDX-License-Identifier: MIT

package setup

import (
	"bufio"
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/noon-at-cgn/geforce-sriov/internal/config"
	"github.com/noon-at-cgn/geforce-sriov/internal/devices"
	"github.com/noon-at-cgn/geforce-sriov/internal/driver"
	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
	"github.com/noon-at-cgn/geforce-sriov/internal/vm"
)

func newWave2ASetupHost(kver string) *sys.FakeHost {
	h := sys.NewFakeHost()
	h.Kernel = kver
	_ = h.MkdirAll("/run/systemd/system", 0o755)
	return h
}

// P0-4: setup (applyPlan) acquires sys.RunLock and returns ExitBusy if held.
func TestWave2A_P0_4_ApplyPlanAcquiresRunLock(t *testing.T) {
	h := newWave2ASetupHost("7.0.14-16-pve")
	addFakeGPU(h, "0000:03:00.0", 0x2684, true, 4)
	unlock, err := sys.RunLock(h)
	if err != nil {
		t.Fatalf("RunLock: %v", err)
	}
	defer unlock()

	var out, errOut bytes.Buffer
	code := Run(context.Background(), h, &fakePatcher{}, []string{"--yes", "--skip-driver", "--guest-tools", "off"}, nil, &out, &errOut)
	if code != ExitBusy {
		t.Fatalf("expected ExitBusy (%d) when RunLock is held, got %d (stderr=%s)", ExitBusy, code, errOut.String())
	}
}

// P1-15: applyPlan does NOT write /etc/geforce-sriov/config or install systemd units
// when driver.Prepare fails (e.g. missing kernel headers).
func TestWave2A_P1_15_ApplyPlanNoConfigOrUnitsOnDriverPrepareFailure(t *testing.T) {
	h := newWave2ASetupHost("7.0.14-16-pve")
	addFakeGPU(h, "0000:03:00.0", 0x2684, false, 4)
	h.AddFile("/usr/src/nvidia-620.70.04/nvidia/nv-kernel.o_binary", "stock")
	// Deliberately omit /lib/modules/7.0.14-16-pve/build/Makefile so driver.Prepare fails preflight!
	_ = h.Remove("/lib/modules/7.0.14-16-pve/build/Makefile")

	var out, errOut bytes.Buffer
	code := Run(context.Background(), h, &fakePatcher{}, []string{"--yes", "--guest-tools", "off"}, nil, &out, &errOut)
	if code == ExitOK {
		t.Fatalf("expected setup to fail when kernel headers are missing")
	}
	if _, err := h.Stat(config.DefaultConfigPath); err == nil {
		t.Fatalf("config %s must NOT be written when driver.Prepare fails preflight", config.DefaultConfigPath)
	}
	if _, err := h.Stat("/etc/systemd/system/geforce-sriov-activate.service"); err == nil {
		t.Fatalf("systemd units must NOT be installed when driver.Prepare fails preflight")
	}
}

// P1-16: setup --skip-driver --host-display desktop --host-cuda off prunes CUDA-only libs.
func TestWave2A_P1_16_SkipDriverPrunesCUDAOnlyLibsOnDesktop(t *testing.T) {
	h := newWave2ASetupHost("7.0.14-16-pve")
	addFakeGPU(h, "0000:03:00.0", 0x2684, true, 4)
	h.AddFile("/proc/modules", "nvidia 1 0\nnvidia_drm 1 0\n")
	h.AddFile("/sys/module/nvidia_drm/parameters/fbdev", "N\n")

	cudaPath := "/usr/lib64/libcuda.so.620.70.04"
	deskPath := "/usr/lib64/libEGL_nvidia.so.620.70.04"
	h.AddFile(cudaPath, "cuda-bin")
	h.AddFile(deskPath, "egl-bin")
	cudaSHA, _ := sys.FileSHA256(h, cudaPath)
	deskSHA, _ := sys.FileSHA256(h, deskPath)
	h.AddFile("/var/lib/geforce-sriov/nvlibs-manifest",
		"f "+cudaSHA+" "+cudaPath+"\nf "+deskSHA+" "+deskPath+"\n")

	var out, errOut bytes.Buffer
	code := Run(context.Background(), h, &fakePatcher{}, []string{
		"--yes", "--skip-driver", "--host-display", "desktop", "--host-cuda", "off", "--guest-tools", "off",
	}, nil, &out, &errOut)
	if code != ExitOK {
		t.Fatalf("setup --skip-driver failed (rc=%d): stderr=%s", code, errOut.String())
	}
	if _, err := h.Stat(cudaPath); err == nil {
		t.Fatalf("expected libcuda.so pruned when --skip-driver --host-display desktop --host-cuda off")
	}
	if _, err := h.Stat(deskPath); err != nil {
		t.Fatalf("expected libEGL_nvidia.so preserved on desktop mode: %v", err)
	}
}

// P1-17: needBundle requires bundle when host_cuda=on and no cached *-grid.run exists;
// ensureBooterFirmware runs even when ari=off if tensor_fp32=on.
func TestWave2A_P1_17_NeedBundleAndBooterFirmwareWithARIOff(t *testing.T) {
	h := newWave2ASetupHost("7.0.14-16-pve")
	addFakeGPU(h, "0000:03:00.0", 0x2684, false, 4)
	h.AddFile("/usr/src/nvidia-620.70.04/nvidia/nv-kernel.o_binary", "stock")

	snap := detectHost(context.Background(), h, Flags{Yes: true})
	plan := &SetupPlan{
		Config: config.Default(),
		Yes:    true,
	}
	plan.Config.BDFs = []devices.BDF{{Bus: 0x03}}
	plan.Config.HostCUDA = true

	var out, errOut bytes.Buffer
	ok, code := finalizePreApplySteps(h, snap, plan, bufio.NewReader(strings.NewReader("")), &out, &errOut)
	if ok || code != ExitRefused || !strings.Contains(errOut.String(), "Pass --bundle PATH") {
		t.Fatalf("expected needBundle refusal when host_cuda=on without cached *-grid.run, got ok=%v code=%d err=%s", ok, code, errOut.String())
	}

	// ensureBooterFirmware must NOT skip when ari=off and tensor_fp32=on.
	plan.Config.ARI = false
	plan.Config.TensorFP32 = true
	plan.Config.VFBAR1 = config.VFBAR1Off
	out.Reset()
	ensureBooterFirmware(context.Background(), h, snap, plan, "", &out, runtimeOpts{})
	if !strings.Contains(out.String(), "booter firmware") {
		t.Fatalf("expected ensureBooterFirmware to run for ari=off + tensor_fp32=on, got:\n%s", out.String())
	}
}

// P2-14, P2-15, P2-16: FormatReproducibleCommand keeps --bundle with --skip-driver,
// validatePlanPreApply rejects ari=off + vfs>4, and checkRollingHeadersMeta supports CachyOS/Rocky/Mint.
func TestWave2A_P2_14_P2_15_P2_16_SetupPolish(t *testing.T) {
	// P2-14
	plan := &SetupPlan{
		Config:     config.Default(),
		SkipDriver: true,
		BundlePath: "/tmp/NVIDIA-vGPU.zip",
	}
	plan.Config.BDFs = []devices.BDF{{Bus: 0x03}}
	cmdStr := FormatReproducibleCommand(plan)
	if !strings.Contains(cmdStr, "--skip-driver") || !strings.Contains(cmdStr, "--bundle /tmp/NVIDIA-vGPU.zip") {
		t.Fatalf("FormatReproducibleCommand dropped --bundle with --skip-driver: %s", cmdStr)
	}

	// P2-15
	h := newWave2ASetupHost("7.0.14-16-pve")
	addFakeGPU(h, "0000:03:00.0", 0x2684, false, 4)
	snap := detectHost(context.Background(), h, Flags{Yes: true})
	badPlan := &SetupPlan{Config: config.Default()}
	badPlan.Config.BDFs = []devices.BDF{{Bus: 0x03}}
	badPlan.Config.ARI = false
	badPlan.Config.VFs = 8
	if err := validatePlanPreApply(h, snap, badPlan); err == nil || !strings.Contains(err.Error(), "ari=off") {
		t.Fatalf("expected validatePlanPreApply to reject ari=off with >4 VFs, got %v", err)
	}

	// P2-16
	for _, tc := range []struct {
		name      string
		osRelease string
		kernel    string
		tool      string
		wantPkg   string
	}{
		{"cachyos", "ID=cachyos\nID_LIKE=arch\n", "6.14.0-cachyos", "pacman", "linux-cachyos-headers"},
		{"rocky", "ID=rocky\nID_LIKE=\"rhel centos fedora\"\n", "5.14.0-503.el9.x86_64", "rpm", "kernel-devel"},
		{"mint_ubuntu_before_debian", "ID=linuxmint\nID_LIKE=\"ubuntu debian\"\n", "6.8.0-45-generic", "dpkg-query", "linux-headers-generic"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fh := sys.NewFakeHost()
			fh.AddFile("/etc/os-release", tc.osRelease)
			fh.LookPaths[tc.tool] = "/usr/bin/" + tc.tool
			fh.ExecHandler = func(_ string, _ []string) (sys.ExecResult, error) {
				return sys.ExecResult{ExitCode: 1}, nil
			}
			tip := checkRollingHeadersMeta(context.Background(), fh, vm.HypervisorKind(""), tc.kernel)
			if !strings.Contains(tip, tc.wantPkg) {
				t.Fatalf("%s: tip = %q, want %q", tc.name, tip, tc.wantPkg)
			}
		})
	}
	_ = driver.PatchSpecVersion
}
