// SPDX-License-Identifier: MIT

package status

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/noon-at-cgn/geforce-sriov/internal/config"
	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
)

func setupLaptopTestHost(deviceID string) *sys.FakeHost {
	h := sys.NewFakeHost()
	h.Kernel = "6.12.0"
	// Enable systemd detection via /run/systemd/system.
	h.AddFile("/run/systemd/system/.keep", "")
	// Basic config for one GPU.
	h.AddFile(config.DefaultConfigPath, "bdfs=0000:01:00.0\nvfs=4\n")
	// PCI PF + 4 ready VFs.
	h.AddFile("/sys/bus/pci/devices/0000:01:00.0/vendor", "0x10de\n")
	h.AddFile("/sys/bus/pci/devices/0000:01:00.0/device", deviceID+"\n")
	h.AddFile("/sys/bus/pci/devices/0000:01:00.0/sriov_totalvfs", "16\n")
	h.AddFile("/sys/bus/pci/devices/0000:01:00.0/sriov_numvfs", "4\n")
	for _, fn := range []string{"4", "5", "6", "7"} {
		vf := "0000:01:00." + fn
		h.AddSymlink("/sys/bus/pci/devices/0000:01:00.0/virtfn"+fn, "../"+vf)
		h.AddSymlink("/sys/bus/pci/devices/"+vf+"/driver", "../../../../bus/pci/drivers/nvidia")
		h.AddFile("/sys/bus/pci/devices/"+vf+"/power/control", "on\n")
		h.AddFile("/sys/bus/pci/devices/"+vf+"/power/runtime_status", "active\n")
	}
	h.AddFile("/proc/driver/nvidia/params", "EnableGpuFirmware: 0\n")
	h.AddFile("/proc/modules", "nvidia 12345 0 - Live 0x0\n")
	return h
}

func TestLaptopPowerChecks(t *testing.T) {
	ctx := context.Background()

	t.Run("desktop-host-emits-no-laptop-warnings", func(t *testing.T) {
		h := setupLaptopTestHost("0x2783") // RTX 4070 SUPER (desktop)
		h.AddFile("/sys/class/dmi/id/chassis_type", "3\n")
		h.AddFile("/sys/class/power_supply/hidpp_battery_0/type", "Battery\n") // wireless mouse must not trigger laptop check

		var out, errBuf bytes.Buffer
		rc := RunStatus(ctx, h, StatusOptions{}, &out, &errBuf)
		if rc != ExitOK {
			t.Fatalf("RunStatus rc=%d stderr=%s", rc, errBuf.String())
		}
		if strings.Contains(out.String(), "laptop sleep") || strings.Contains(out.String(), "NVreg_DynamicPowerManagement") {
			t.Fatalf("unexpected laptop warning on desktop host:\n%s", out.String())
		}

		chk := EvaluateCheck(ctx, h, CheckOptions{})
		for _, item := range chk.Items {
			if item.Subject == "laptop-sleep" || item.Subject == "laptop-d3cold" {
				t.Fatalf("unexpected laptop check item on desktop host: %+v", item)
			}
		}
	})

	t.Run("laptop-missing-settings-warns-in-status-and-check", func(t *testing.T) {
		h := setupLaptopTestHost("0x2717") // RTX 4090 Laptop GPU
		h.AddFile("/sys/class/dmi/id/chassis_type", "10\n")
		h.AddFile("/sys/class/power_supply/BAT0/status", "Charging\n")

		var out, errBuf bytes.Buffer
		rc := RunStatus(ctx, h, StatusOptions{}, &out, &errBuf)
		if rc != ExitOK {
			t.Fatalf("RunStatus rc=%d stderr=%s", rc, errBuf.String())
		}
		text := out.String()
		if !strings.Contains(text, "laptop sleep targets are not masked") {
			t.Fatalf("expected sleep target warning in status output:\n%s", text)
		}
		if !strings.Contains(text, "NVreg_DynamicPowerManagement=0 is not configured") {
			t.Fatalf("expected NVreg_DynamicPowerManagement warning in status output:\n%s", text)
		}

		chk := EvaluateCheck(ctx, h, CheckOptions{})
		if !chk.Ready {
			t.Fatalf("laptop warnings must remain non-fatal warnings, got Ready=false: %+v", chk.Items)
		}
		var sawSleepWarn, sawD3Warn bool
		for _, item := range chk.Items {
			if item.Subject == "laptop-sleep" && !item.OK && item.Warn {
				sawSleepWarn = true
			}
			if item.Subject == "laptop-d3cold" && !item.OK && item.Warn {
				sawD3Warn = true
			}
		}
		if !sawSleepWarn || !sawD3Warn {
			t.Fatalf("expected both laptop-sleep and laptop-d3cold WARN items, got %+v", chk.Items)
		}
	})

	t.Run("laptop-configured-clean-in-status-and-check", func(t *testing.T) {
		h := setupLaptopTestHost("0x2783")
		h.AddFile("/sys/class/power_supply/BAT0/status", "Full\n")
		for _, target := range laptopSleepTargets {
			h.AddSymlink("/etc/systemd/system/"+target, "/dev/null")
		}
		h.AddFile("/etc/modprobe.d/nvidia-no-d3.conf", "options nvidia NVreg_DynamicPowerManagement=0\n")
		h.AddFile("/proc/driver/nvidia/params", "EnableGpuFirmware: 0\nDynamicPowerManagement: 0\n")

		var out, errBuf bytes.Buffer
		rc := RunStatus(ctx, h, StatusOptions{}, &out, &errBuf)
		if rc != ExitOK {
			t.Fatalf("RunStatus rc=%d stderr=%s", rc, errBuf.String())
		}
		text := out.String()
		if strings.Contains(text, "Warning:") {
			t.Fatalf("expected zero warnings on properly configured laptop:\n%s", text)
		}

		chk := EvaluateCheck(ctx, h, CheckOptions{})
		var sawSleepOK, sawD3OK bool
		for _, item := range chk.Items {
			if item.Subject == "laptop-sleep" && item.OK {
				sawSleepOK = true
			}
			if item.Subject == "laptop-d3cold" && item.OK {
				sawD3OK = true
			}
		}
		if !sawSleepOK || !sawD3OK {
			t.Fatalf("expected both laptop-sleep and laptop-d3cold OK items, got %+v", chk.Items)
		}
	})

	t.Run("laptop-modprobe-configured-but-live-module-still-nonzero-warns-reboot", func(t *testing.T) {
		h := setupLaptopTestHost("0x2717")
		for _, target := range laptopSleepTargets {
			h.AddSymlink("/etc/systemd/system/"+target, "/dev/null")
		}
		h.AddFile("/etc/modprobe.d/nvidia-no-d3.conf", "options nvidia NVreg_DynamicPowerManagement=0\n")
		h.AddFile("/proc/driver/nvidia/params", "EnableGpuFirmware: 0\nDynamicPowerManagement: 2\n")

		chk := EvaluateCheck(ctx, h, CheckOptions{})
		var sawRebootWarn bool
		for _, item := range chk.Items {
			if item.Subject == "laptop-d3cold" && !item.OK && item.Warn && strings.Contains(item.Detail, "DynamicPowerManagement=2") && strings.Contains(item.Fix, "reboot") {
				sawRebootWarn = true
			}
		}
		if !sawRebootWarn {
			t.Fatalf("expected reboot warning when live DynamicPowerManagement=2 despite modprobe.d config, got %+v", chk.Items)
		}
	})

	t.Run("systemctl-is-enabled-exit-1-masked-recognized", func(t *testing.T) {
		h := setupLaptopTestHost("0x2717") // RTX 4090 Laptop GPU
		h.LookPaths["systemctl"] = "/usr/bin/systemctl"
		h.AddFile("/etc/modprobe.d/nvidia-no-d3.conf", "options nvidia NVreg_DynamicPowerManagement=0\n")
		h.AddFile("/proc/driver/nvidia/params", "EnableGpuFirmware: 0\nDynamicPowerManagement: 0\n")
		h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			if name == "systemctl" && len(args) >= 2 && args[0] == "is-enabled" {
				// Real systemd returns exit code 1 with stdout "masked" or "masked-runtime".
				if args[1] == "hybrid-sleep.target" {
					return sys.ExecResult{ExitCode: 1, Stdout: "masked-runtime\n"}, errors.New("exit status 1")
				}
				return sys.ExecResult{ExitCode: 1, Stdout: "masked\n"}, errors.New("exit status 1")
			}
			return sys.ExecResult{ExitCode: 0}, nil
		}

		chk := EvaluateCheck(ctx, h, CheckOptions{})
		var sawSleepOK bool
		for _, item := range chk.Items {
			if item.Subject == "laptop-sleep" {
				if !item.OK {
					t.Fatalf("expected laptop-sleep OK when systemctl is-enabled exits 1 with 'masked', got: %+v", item)
				}
				sawSleepOK = true
			}
		}
		if !sawSleepOK {
			t.Fatalf("expected laptop-sleep OK item, got %+v", chk.Items)
		}
	})

	t.Run("desktop-or-server-chassis-ignores-ups-battery-entry", func(t *testing.T) {
		for _, chassisCode := range []string{"3", "17", "23"} {
			h := setupLaptopTestHost("0x2783") // desktop GPU
			h.AddFile("/sys/class/dmi/id/chassis_type", chassisCode+"\n")
			h.AddFile("/sys/class/power_supply/BAT0/status", "Full\n") // UPS or server BBU

			chk := EvaluateCheck(ctx, h, CheckOptions{})
			for _, item := range chk.Items {
				if item.Subject == "laptop-sleep" || item.Subject == "laptop-d3cold" {
					t.Fatalf("chassis_type=%s must not trigger laptop checks from BAT0, got %+v", chassisCode, item)
				}
			}
		}
	})

	t.Run("modprobe-d-lexical-override-uses-last-assignment", func(t *testing.T) {
		// Case 1: 00-no-d3.conf sets =0, zz-override.conf overrides to =2 -> NOT configured.
		h := setupLaptopTestHost("0x2717")
		for _, target := range laptopSleepTargets {
			h.AddSymlink("/etc/systemd/system/"+target, "/dev/null")
		}
		h.AddFile("/etc/modprobe.d/00-no-d3.conf", "options nvidia NVreg_DynamicPowerManagement=0\n")
		h.AddFile("/etc/modprobe.d/zz-override.conf", "options nvidia NVreg_DynamicPowerManagement=2\n")

		chk := EvaluateCheck(ctx, h, CheckOptions{})
		var sawD3Warn bool
		for _, item := range chk.Items {
			if item.Subject == "laptop-d3cold" {
				if item.OK {
					t.Fatalf("expected warning when later zz-override.conf sets DynamicPowerManagement=2, got OK: %+v", item)
				}
				sawD3Warn = true
			}
		}
		if !sawD3Warn {
			t.Fatalf("expected laptop-d3cold warning item, got %+v", chk.Items)
		}

		// Case 2: 00-distro.conf sets =2, zz-no-d3.conf overrides to =0 -> configured OK.
		h2 := setupLaptopTestHost("0x2717")
		for _, target := range laptopSleepTargets {
			h2.AddSymlink("/etc/systemd/system/"+target, "/dev/null")
		}
		h2.AddFile("/etc/modprobe.d/00-distro.conf", "options nvidia NVreg_DynamicPowerManagement=2\n")
		h2.AddFile("/etc/modprobe.d/zz-no-d3.conf", "options nvidia NVreg_DynamicPowerManagement=0\n")

		chk2 := EvaluateCheck(ctx, h2, CheckOptions{})
		var sawD3OK bool
		for _, item := range chk2.Items {
			if item.Subject == "laptop-d3cold" {
				if !item.OK {
					t.Fatalf("expected OK when later zz-no-d3.conf overrides to =0, got: %+v", item)
				}
				sawD3OK = true
			}
		}
		if !sawD3OK {
			t.Fatalf("expected laptop-d3cold OK item, got %+v", chk2.Items)
		}
	})
}
