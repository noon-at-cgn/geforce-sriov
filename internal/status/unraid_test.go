// SPDX-License-Identifier: MIT

package status

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/noon-at-cgn/geforce-sriov/internal/config"
	"github.com/noon-at-cgn/geforce-sriov/internal/driver"
	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
	"github.com/noon-at-cgn/geforce-sriov/internal/unraid"
)

func newFakeUnraidStatusHost() *sys.FakeHost {
	h := sys.NewFakeHost()
	delete(h.Dirs, "/run/systemd/system")
	h.Kernel = "6.12.24-Unraid"
	h.Boot = "unraid-status-boot-42"
	h.HostName = "tower-unraid"
	h.AddFile("/etc/unraid-version", "version=\"7.1.4\"\n")
	_ = h.MkdirAll("/boot/config", 0o755)
	h.AddFile(unraid.GoScriptPath, "#!/bin/bash\n# user line\n/usr/local/sbin/emhttp &\n")

	pf := "0000:01:00.0"
	vf := "0000:01:00.4"
	h.AddFile("/sys/bus/pci/devices/"+pf+"/vendor", "0x10de\n")
	h.AddFile("/sys/bus/pci/devices/"+pf+"/device", "0x2783\n")
	h.AddFile("/sys/bus/pci/devices/"+pf+"/class", "0x030000\n")
	h.AddFile("/sys/bus/pci/devices/"+pf+"/sriov_totalvfs", "4\n")
	h.AddFile("/sys/bus/pci/devices/"+pf+"/sriov_numvfs", "1\n")
	h.AddSymlink("/sys/bus/pci/devices/"+pf+"/driver", "../../../bus/pci/drivers/nvidia")
	h.AddSymlink("/sys/bus/pci/devices/"+pf+"/virtfn0", "../"+vf)

	h.AddSymlink("/sys/bus/pci/devices/"+vf+"/physfn", "../"+pf)
	h.AddSymlink("/sys/bus/pci/devices/"+vf+"/driver", "../../../bus/pci/drivers/nvidia")
	h.AddFile("/sys/bus/pci/devices/"+vf+"/power/control", "on\n")
	h.AddFile("/sys/bus/pci/devices/"+vf+"/power/runtime_status", "active\n")
	h.AddFile("/sys/bus/pci/devices/"+vf+"/nvidia/current_vgpu_type", "0\n")
	h.AddFile("/sys/bus/pci/devices/"+vf+"/mdev_supported_types/nvidia-1000/name", "GRID\n")

	h.AddFile("/sys/module/nvidia/version", "580.159.01\n")
	h.AddFile("/sys/module/nvidia/parameters/NVreg_EnableGpuFirmware", "0\n")
	h.AddFile("/sys/module/geforce_sriov/refcnt", "0\n")

	// Non-systemd daemon state: vgpud.ok matches boot ID + nvidia-vgpu-mgr in /proc.
	h.AddFile(config.VGPUDOKPath, h.Boot+"\n")
	h.AddFile("/proc/1234/comm", "nvidia-vgpu-mgr\n")
	h.AddFile(config.VGPUMgrPIDPath, "1234\n")

	h.AddFile(config.DefaultConfigPath, "bdfs=0000:01:00.0\nvfs=1\n")
	h.AddFile(driver.ModprobeNvidiaPath, driver.NvidiaCPUModprobeLine)
	h.AddFile(driver.ModprobeRegistryPath, "options nvidia NVreg_RegistryDwords=\"Rm4598628=0xbf5ae9c6\"\n")
	h.AddFile(driver.ModprobeAutoloadPath, "alias pci:v000010DEd*sv*sd*bc03sc00i00* off\n")
	h.AddFileBytes("/usr/local/bin/geforce-sriov", []byte("STATIC"), 0o755)
	h.AddFileBytes("/lib/modules/"+h.Kernel+"/updates/dkms/nvidia.ko", []byte("KO"), 0o644)
	return h
}

func assertZeroSystemdTools(t *testing.T, h *sys.FakeHost) {
	t.Helper()
	for _, c := range h.Calls {
		if c.Name == "systemctl" || c.Name == "journalctl" {
			t.Fatalf("unexpected systemd tool invocation on Unraid: %s %v", c.Name, c.Args)
		}
	}
}

func TestUnraidStatusDaemonsAndFlashSyncWarning(t *testing.T) {
	h := newFakeUnraidStatusHost()
	var stdout, stderr bytes.Buffer

	// Before unraid.Sync: daemons must show "vGPU daemons active" (NOT partial!),
	// and a flash sync warning must appear.
	rc := RunStatus(context.Background(), h, StatusOptions{Version: "0.6.4"}, &stdout, &stderr)
	if rc != ExitOK {
		t.Fatalf("RunStatus failed (rc=%d): %s", rc, stderr.String())
	}
	out := stdout.String()
	if !strings.Contains(out, "vGPU daemons active") {
		t.Fatalf("expected 'vGPU daemons active' on Unraid, got:\n%s", out)
	}
	if strings.Contains(out, "vGPU daemons partial") {
		t.Fatalf("false 'vGPU daemons partial' on Unraid:\n%s", out)
	}
	if !strings.Contains(out, "geforce-sriov unraid sync") {
		t.Fatalf("expected Unraid flash sync warning before Sync, got:\n%s", out)
	}
	assertZeroSystemdTools(t, h)

	// After unraid.Sync: flash sync warning disappears!
	if _, err := unraid.Sync(context.Background(), h, unraid.SyncOptions{}); err != nil {
		t.Fatalf("unraid.Sync: %v", err)
	}
	stdout.Reset()
	stderr.Reset()
	h.Calls = nil
	rc = RunStatus(context.Background(), h, StatusOptions{Version: "0.6.4"}, &stdout, &stderr)
	if rc != ExitOK {
		t.Fatalf("RunStatus after Sync failed (rc=%d): %s", rc, stderr.String())
	}
	if strings.Contains(stdout.String(), "geforce-sriov unraid sync") {
		t.Fatalf("unexpected flash sync warning after Sync:\n%s", stdout.String())
	}
	assertZeroSystemdTools(t, h)
}

func TestUnraidReportOSAndBootSyslogNoJournalctl(t *testing.T) {
	h := newFakeUnraidStatusHost()
	h.AddFile(unraid.BootLogPath, "geforce-sriov unraid boot: restored 12 file(s)\ngeforce-sriov unraid boot: activation succeeded\n")
	h.AddFile("/var/log/syslog", "Dec 11 01:00:00 tower kernel: NVRM: GPU ready\nDec 11 01:00:01 tower kernel: unrelated line\nDec 11 01:00:02 tower kernel: geforce_sriov: loaded\n")
	h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
		if name == "dmesg" {
			return sys.ExecResult{Stdout: "[1.0] NVRM: loading NVIDIA UNIX x86_64 Kernel Module\n", ExitCode: 0}, nil
		}
		return sys.ExecResult{ExitCode: 0}, nil
	}

	var stdout, stderr bytes.Buffer
	rc := RunReport(context.Background(), h, ReportOptions{NoGuestProbe: true, Version: "0.6.4"}, &stdout, &stderr)
	if rc != ExitOK {
		t.Fatalf("RunReport on Unraid failed (rc=%d): %s", rc, stderr.String())
	}
	out := stdout.String()
	if !strings.Contains(out, "os:      Unraid OS 7.1.4") {
		t.Fatalf("expected 'os:      Unraid OS 7.1.4' in report, got:\n%s", out)
	}
	if !strings.Contains(out, "restored 12 file(s)") || !strings.Contains(out, "geforce_sriov: loaded") {
		t.Fatalf("expected boot log and filtered syslog in Unraid report, got:\n%s", out)
	}
	if strings.Contains(out, "unrelated line") {
		t.Fatalf("expected non-matching syslog lines filtered out, got:\n%s", out)
	}
	assertZeroSystemdTools(t, h)
}

func TestUnraidUninstallZeroSystemctlAndCleansFlash(t *testing.T) {
	h := newFakeUnraidStatusHost()
	if _, err := unraid.Sync(context.Background(), h, unraid.SyncOptions{}); err != nil {
		t.Fatalf("unraid.Sync: %v", err)
	}
	h.Calls = nil

	var stdout, stderr bytes.Buffer
	rc := RunUninstall(context.Background(), h, UninstallOptions{}, &stdout, &stderr)
	if rc != ExitOK {
		t.Fatalf("RunUninstall on Unraid failed (rc=%d): %s", rc, stderr.String())
	}
	assertZeroSystemdTools(t, h)

	// Verify Unraid flash artifacts, RC script, emhttp hook, and modprobe mirror are removed.
	for _, p := range []string{
		unraid.FlashPluginDir,
		unraid.RCScriptPath,
		unraid.EmhttpPluginDir,
		unraid.FlashModprobeDir + "/geforce-sriov-nvidia.conf",
		config.VGPUDLaunchEnvPath,
		config.VGPUDOKPath,
		config.VGPUMgrPIDPath,
	} {
		if _, err := h.Lstat(p); err == nil {
			t.Fatalf("expected %s removed on Unraid uninstall", p)
		}
	}
	// Verify /boot/config/go preserved user lines while removing managed block!
	goBytes, err := h.ReadFile(unraid.GoScriptPath)
	if err != nil {
		t.Fatalf("read %s: %v", unraid.GoScriptPath, err)
	}
	if strings.Contains(string(goBytes), unraid.GoBlockBegin) || !strings.Contains(string(goBytes), "# user line") || !strings.Contains(string(goBytes), "/usr/local/sbin/emhttp &") {
		t.Fatalf("unexpected /boot/config/go after uninstall:\n%s", goBytes)
	}
}

func TestUnraidUninstallWordingNoDKMSNoSudo(t *testing.T) {
	h := newFakeUnraidStatusHost()
	h.AddFile("/proc/modules", "nvidia 100 0 - Live 0x0\n")

	var stdout, stderr bytes.Buffer
	rc := RunUninstall(context.Background(), h, UninstallOptions{DryRun: true}, &stdout, &stderr)
	if rc != ExitOK {
		t.Fatalf("RunUninstall --dry-run rc=%d stderr=%s", rc, stderr.String())
	}
	dryText := stdout.String()
	for _, forbid := range []string{"dkms remove", "sudo reboot", "sudo rm -r"} {
		if strings.Contains(dryText, forbid) {
			t.Fatalf("Unraid uninstall --dry-run must not print %q:\n%s", forbid, dryText)
		}
	}

	stdout.Reset()
	stderr.Reset()
	rc = RunUninstall(context.Background(), h, UninstallOptions{}, &stdout, &stderr)
	if rc != ExitOK {
		t.Fatalf("RunUninstall rc=%d stderr=%s", rc, stderr.String())
	}
	realText := stdout.String()
	for _, forbid := range []string{"sudo reboot", "sudo rm -r"} {
		if strings.Contains(realText, forbid) {
			t.Fatalf("Unraid uninstall must not print %q:\n%s", forbid, realText)
		}
	}
	if !strings.Contains(realText, "run 'reboot'") || !strings.Contains(realText, "run: rm -r ") {
		t.Fatalf("expected root-native Unraid reboot/rm hints, got:\n%s", realText)
	}
}
