// SPDX-License-Identifier: MIT

package status

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/noon-at-cgn/geforce-sriov/internal/activate"
	"github.com/noon-at-cgn/geforce-sriov/internal/config"
	"github.com/noon-at-cgn/geforce-sriov/internal/devices"
	"github.com/noon-at-cgn/geforce-sriov/internal/driver"
	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
	"github.com/noon-at-cgn/geforce-sriov/internal/vm"
)

func TestRound2_AppArmorVirtqemudCheckAndUninstallInactiveKernel(t *testing.T) {
	ctx := context.Background()

	t.Run("check_verifies_modular_virtqemud_profile", func(t *testing.T) {
		h := newHealthyTwoGPUHost()
		_ = h.MkdirAll("/etc/libvirt", 0o755)
		h.AddFile(vm.AppArmorVirtqemudProfilePath, "# virtqemud profile\n")
		h.AddFile("/sys/kernel/security/apparmor/profiles", "virtqemud (enforce)\n")

		res := EvaluateCheck(ctx, h, CheckOptions{})
		if res.Ready {
			t.Fatalf("expected NOT READY when virtqemud AppArmor profile lacks geforce-sriov rules")
		}
		it, ok := findCheckItem(res.Items, "apparmor")
		if !ok || it.OK || !strings.Contains(it.Detail, vm.AppArmorVirtqemudLocalPath) {
			t.Fatalf("expected apparmor FAIL citing %s, got ok=%v item=%+v", vm.AppArmorVirtqemudLocalPath, ok, it)
		}

		h.AddFile(vm.AppArmorVirtqemudLocalPath, vm.RenderAppArmorLibvirtLocalBlock("/usr/local/bin"))
		res2 := EvaluateCheck(ctx, h, CheckOptions{})
		it2, ok := findCheckItem(res2.Items, "apparmor")
		if !ok || !it2.OK || !strings.Contains(it2.Detail, vm.AppArmorVirtqemudLocalPath) {
			t.Fatalf("expected apparmor OK for %s, got ok=%v item=%+v", vm.AppArmorVirtqemudLocalPath, ok, it2)
		}
	})

	t.Run("uninstall_strips_virtqemud_and_skips_parser_when_apparmor_inactive", func(t *testing.T) {
		h := sys.NewFakeHost()
		h.AddFile("/sys/module/apparmor/parameters/enabled", "N\n")
		h.AddFile(vm.AppArmorVirtqemudProfilePath, "# virtqemud profile\n")
		h.AddFile(vm.AppArmorVirtqemudLocalPath, "# keep user rule\n/srv/ok/** r,\n"+vm.RenderAppArmorLibvirtLocalBlock("/usr/local/bin"))
		h.LookPaths["apparmor_parser"] = "/sbin/apparmor_parser"

		parserCalled := false
		h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			if name == "apparmor_parser" {
				parserCalled = true
			}
			return sys.ExecResult{}, nil
		}

		var out, errBuf bytes.Buffer
		removeManagedAppArmorLibvirtLocal(ctx, h, false, &out, &errBuf)

		if parserCalled {
			t.Fatalf("expected apparmor_parser NOT invoked when kernel AppArmor is inactive")
		}
		got, err := h.ReadFile(vm.AppArmorVirtqemudLocalPath)
		if err != nil {
			t.Fatalf("read %s: %v", vm.AppArmorVirtqemudLocalPath, err)
		}
		if strings.Contains(string(got), vm.AppArmorBeginMarker) || !strings.Contains(string(got), "/srv/ok/** r,") {
			t.Fatalf("expected managed block stripped and user rule preserved, got:\n%s", string(got))
		}
	})
}

func TestRound2_CardRoleUsesHostDisplayOnAndVerboseShowsModprobeDisplay(t *testing.T) {
	bdfBoot, _ := devices.ParseBDF("0000:01:00.0")
	bdfSec, _ := devices.ParseBDF("0000:02:00.0")

	cfg := config.Default()
	cfg.BDFs = []devices.BDF{bdfBoot, bdfSec}
	cfg.HostDisplay = config.HostDisplayDesktop
	cfg.HostDisplayGPU = []devices.BDF{bdfSec}

	roleBoot := cardRole(cfg, activate.CardInfo{BDF: bdfBoot, BootVGA: true}, true)
	if roleBoot != "vGPU" {
		t.Fatalf("excluded boot_vga GPU role = %q, want %q", roleBoot, "vGPU")
	}
	roleSec := cardRole(cfg, activate.CardInfo{BDF: bdfSec, BootVGA: false}, true)
	if roleSec != "vGPU + host desktop" {
		t.Fatalf("explicit host_display_gpu role = %q, want %q", roleSec, "vGPU + host desktop")
	}

	h := newHealthyTwoGPUHost()
	h.AddFile(driver.ModprobeDisplayPath, "options nvidia_drm modeset=1 fbdev=0 gpu_allow=0x100\n")
	var out, errBuf bytes.Buffer
	rc := RunStatus(context.Background(), h, StatusOptions{Verbose: true}, &out, &errBuf)
	if rc != ExitOK {
		t.Fatalf("RunStatus verbose rc=%d, stderr=%s", rc, errBuf.String())
	}
	if !strings.Contains(out.String(), driver.ModprobeDisplayPath+": present (options nvidia_drm") {
		t.Fatalf("expected status --verbose Modprobe section to show %s, got:\n%s", driver.ModprobeDisplayPath, out.String())
	}
}

func TestRound2_UninstallDesktopBlackScreenWarningAndLaptopReminderViaConfig(t *testing.T) {
	ctx := context.Background()
	h := sys.NewFakeHost()
	h.Kernel = "6.14.0-test"
	_ = h.MkdirAll("/run/systemd/system", 0o755)
	// Desktop chassis (chassis_type=3) so sys.IsPortableChassis is FALSE,
	// while d3cold=off in config marks it as a laptop host via isLaptopHost!
	h.AddFile("/sys/class/dmi/id/chassis_type", "3\n")
	h.AddFile(config.DefaultConfigPath, "bdfs=0000:01:00.0\nhost_display=desktop\nd3cold=off\n")
	h.AddFile("/etc/modprobe.d/nvidia-no-d3.conf", "options nvidia NVreg_DynamicPowerManagement=0\n")

	var out, errBuf bytes.Buffer
	rc := RunUninstall(ctx, h, UninstallOptions{}, &out, &errBuf)
	if rc != ExitOK {
		t.Fatalf("RunUninstall rc=%d stderr=%s", rc, errBuf.String())
	}
	txt := out.String()
	if !strings.Contains(txt, "WARNING: host_display=desktop was enabled") || !strings.Contains(txt, "sudo nvidia-uninstall") {
		t.Fatalf("expected prominent desktop black-screen restore warning with nvidia-uninstall, got:\n%s", txt)
	}
	if !strings.Contains(txt, "Laptop reminder: to restore normal sleep and D3cold battery power saving:") {
		t.Fatalf("expected laptop post-uninstall reminder when d3cold=off even on non-portable chassis, got:\n%s", txt)
	}
}
