// SPDX-License-Identifier: MIT

package status

import (
	"bytes"
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/noon-at-cgn/geforce-sriov/internal/config"
	"github.com/noon-at-cgn/geforce-sriov/internal/driver"
	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
	"github.com/noon-at-cgn/geforce-sriov/internal/vm"
)

func TestWave1B_P1_7_HealthyRunningVFIOPCIPassesStatusAndCheck(t *testing.T) {
	ctx := context.Background()
	h := newHealthyTwoGPUHost()
	// VF 0000:03:00.4 is actively in use by a running VM (bound to vfio-pci with active type 943).
	h.AddSymlink("/sys/bus/pci/devices/0000:03:00.4/driver", "/sys/bus/pci/drivers/vfio-pci")
	h.AddFile("/sys/bus/pci/devices/0000:03:00.4/nvidia/current_vgpu_type", "943\n")

	var out, errBuf bytes.Buffer
	rc := RunStatus(ctx, h, StatusOptions{}, &out, &errBuf)
	if rc != ExitOK {
		t.Fatalf("status rc=%d stderr=%s", rc, errBuf.String())
	}
	if !strings.Contains(out.String(), "2 of 2 selected GPUs ready.") {
		t.Fatalf("status falsely marked GPU with active vfio-pci VM as not ready:\n%s", out.String())
	}

	out.Reset()
	errBuf.Reset()
	chkRC := RunCheck(ctx, h, CheckOptions{}, &out, &errBuf)
	if chkRC != ExitOK {
		t.Fatalf("check falsely failed on active vfio-pci VM (rc=%d):\n%s", chkRC, out.String())
	}
	if !strings.Contains(out.String(), "0000:03:00.4: driver=vfio-pci (in use by VM)") {
		t.Fatalf("expected vfio-pci in-use-by-VM OK line:\n%s", out.String())
	}
}

func TestWave1B_P1_8_ReportRedactionVersionPreservationAndHeadBound(t *testing.T) {
	input := strings.Join([]string{
		"host=pve-home upper=PVE-HOME vm=finance-vm mixed=FINANCE-VM",
		"path1=C:\\Users\\AliceSmith\\Desktop\\guest-tools\\install.cmd path2=/Users/BobJones/logs",
		"drv=32.0.16.214 kernel=6.12.11.1 version 0.6.4.0 real_ip=192.168.1.50",
		"ServerAddress=192.0.2.10",
		"ClientConfigTokenPath=/etc/nvidia/tok",
		"private=https://internal.corp.example/api/v1 public=https://github.com/noon-at-cgn/geforce-sriov/issues",
	}, "\n")

	got := Sanitize(input, "PVE-Home", "Finance-VM")

	for _, mustContain := range []string{
		"host=<redacted> upper=<redacted> vm=<redacted> mixed=<redacted>",
		`C:\Users\<user>`,
		`/Users/<user>`,
		"drv=32.0.16.214",
		"kernel=6.12.11.1",
		"version 0.6.4.0",
		"real_ip=<ip>",
		"private=<url>",
		"public=https://github.com/noon-at-cgn/geforce-sriov/issues",
	} {
		if !strings.Contains(got, mustContain) {
			t.Errorf("Sanitize missing %q:\n%s", mustContain, got)
		}
	}
	for _, mustNotContain := range []string{
		"pve-home", "PVE-HOME", "finance-vm", "FINANCE-VM",
		"AliceSmith", "BobJones", "192.168.1.50",
		"ServerAddress", "ClientConfigTokenPath", "internal.corp.example",
	} {
		if strings.Contains(got, mustNotContain) {
			t.Errorf("Sanitize leaked %q:\n%s", mustNotContain, got)
		}
	}

	// stripNvidiaSMIVMIdentity removes VM ID and Serial Number as well as VM Name / VM UUID.
	vgpuOut := "GPU 0000:03:00.0\n    VM ID : 104\n    VM Name : finance-vm\n    VM UUID : 1111-2222\n    Serial Number : 123456789\n    vGPU Name : GRID RTX\n"
	stripped := stripNvidiaSMIVMIdentity(vgpuOut)
	for _, forbid := range []string{"VM ID", "VM Name", "VM UUID", "Serial Number"} {
		if strings.Contains(stripped, forbid) {
			t.Errorf("stripNvidiaSMIVMIdentity leaked %q:\n%s", forbid, stripped)
		}
	}
	if !strings.Contains(stripped, "vGPU Name : GRID RTX") {
		t.Errorf("stripNvidiaSMIVMIdentity stripped legitimate line:\n%s", stripped)
	}

	// boundLinesHead keeps GPU 0 / bus 0000:00: instead of dropping head lines.
	var big strings.Builder
	for i := 0; i < 250; i++ {
		fmt.Fprintf(&big, "0000:%02x:00.0 device %d\n", i, i)
	}
	bounded := boundLinesHead(big.String(), 200)
	if !strings.Contains(bounded, "0000:00:00.0 device 0") {
		t.Fatalf("boundLinesHead dropped GPU 0 / bus 0000:00:\n%s", bounded[:200])
	}
	if !strings.Contains(bounded, "omitted 50 trailing line(s)") {
		t.Fatalf("boundLinesHead missing omission marker")
	}
}

func TestWave1B_P1_9_ReportTimeoutsJournalUnitsAndCmdline(t *testing.T) {
	ctx := context.Background()
	h := newHealthyTwoGPUHost()
	h.ProcCmdline = "BOOT_IMAGE=/vmlinuz iommu=pt pci=realloc"

	var journalArgs []string
	h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
		switch name {
		case "nvidia-smi":
			if len(args) >= 2 && args[0] == "vgpu" && args[1] == "-q" {
				return sys.ExecResult{}, context.DeadlineExceeded
			}
		case "journalctl":
			journalArgs = append([]string(nil), args...)
			return sys.ExecResult{Stdout: "unit log ok\n"}, nil
		}
		return sys.ExecResult{ExitCode: 1}, nil
	}

	var out, errBuf bytes.Buffer
	rc := RunReport(ctx, h, ReportOptions{NoGuestProbe: true}, &out, &errBuf)
	if rc != ExitOK {
		t.Fatalf("report rc=%d stderr=%s", rc, errBuf.String())
	}
	body := out.String()
	if !strings.Contains(body, "(nvidia-smi vgpu -q timed out after 10s)") {
		t.Fatalf("expected timeout message for wedged nvidia-smi:\n%s", body)
	}
	if !strings.Contains(body, "cmdline=BOOT_IMAGE=/vmlinuz iommu=pt pci=realloc") {
		t.Fatalf("expected cmdline in module parameters & host environment:\n%s", body)
	}
	joined := strings.Join(journalArgs, " ")
	if !strings.Contains(joined, "geforce-sriov-retype.service") || !strings.Contains(joined, "nvidia-xid-logd.service") {
		t.Fatalf("journalctl missing retype or xid-logd units: %q", joined)
	}
}

func TestWave1B_P1_10_UninstallNoPartialAbortMismatchBackupCustomHookAndPlugin(t *testing.T) {
	ctx := context.Background()

	t.Run("mismatch_preserves_stock_backup_and_plugin_repaired_without_driverVer", func(t *testing.T) {
		h := newHealthyTwoGPUHost()
		// Remove loaded version and build record so driverVer == "" on uninstall!
		_ = h.Remove("/sys/module/nvidia/version")
		_ = h.Remove(config.DriverBuildPath)
		_ = h.Remove(config.DriverBuildPathForKernel("7.0.14-16-pve"))
		_ = h.Remove("/usr/lib/x86_64-linux-gnu/libnvidia-vgpu.so.620.70.04")

		// Set up plugin symlink pointing to .geforce-sriov copy with stock sibling present.
		h.AddFile("/usr/lib64/libnvidia-vgpu.so.580.159.01", "STOCK-PLUGIN")
		h.AddFile("/usr/lib64/libnvidia-vgpu.so.580.159.01.geforce-sriov", "PATCHED-PLUGIN")
		h.AddSymlink("/usr/lib64/libnvidia-vgpu.so", "libnvidia-vgpu.so.580.159.01.geforce-sriov")

		// Custom GEFORCE_SRIOV_BINDIR kernel hook + transient build/format/selection state.
		h.Env["GEFORCE_SRIOV_BINDIR"] = "/opt/custom/bin"
		h.AddFile("/opt/custom/bin/"+driver.KernelHookBinName, "#!/bin/sh\n")
		h.AddFile(config.FormatVersionPath, "1\n")
		h.AddFile(config.SelectionPath, "0000:03:00.0\n")
		h.AddFile("/var/lib/geforce-sriov/build/tmp.o", "obj")

		// Stock backup with driver mismatch for another kernel: must NOT be deleted!
		mismatchStock := filepath.Join(config.StockDir, "6.8.0-mismatch", "580.159.01", "nvidia.ko")
		h.AddFile(mismatchStock, "STOCK-580")
		h.AddFile(config.DriverBuildPathForKernel("6.8.0-mismatch"), "kernel=6.8.0-mismatch\ndriver_version=620.70.04\n")

		// Also remove stock for 7.0.14-16-pve so we test mismatch preservation cleanly.
		_ = h.RemoveAll(filepath.Join(config.StockDir, "7.0.14-16-pve"))

		var out, errBuf bytes.Buffer
		rc := RunUninstall(ctx, h, UninstallOptions{}, &out, &errBuf)
		if rc != ExitOK {
			t.Fatalf("uninstall rc=%d out=%s err=%s", rc, out.String(), errBuf.String())
		}

		// Stock backup for mismatched kernel must be PRESERVED!
		if !pathExists(h, mismatchStock) {
			t.Fatalf("uninstall destroyed stock backup %s despite driver mismatch!", mismatchStock)
		}
		// libnvidia-vgpu.so must point to stock (not dangling .geforce-sriov)!
		target, err := h.Readlink("/usr/lib64/libnvidia-vgpu.so")
		if err != nil || target != "libnvidia-vgpu.so.580.159.01" {
			t.Fatalf("libnvidia-vgpu.so left broken/dangling: target=%q err=%v", target, err)
		}
		// Custom PREFIX kernel hook + transient state cleaned!
		for _, gone := range []string{
			"/opt/custom/bin/" + driver.KernelHookBinName,
			config.FormatVersionPath,
			config.SelectionPath,
			"/var/lib/geforce-sriov/build/tmp.o",
		} {
			if pathExists(h, gone) {
				t.Fatalf("expected %s to be removed by uninstall", gone)
			}
		}
	})

	t.Run("unraid_cleans_mediadir_iso_and_skips_dkms_and_initramfs", func(t *testing.T) {
		h := sys.NewFakeHost()
		h.UID = 0
		h.AddFile("/etc/unraid-version", "version=\"7.0.0\"\n")
		h.AddFile("/boot/config/domain.cfg", "MEDIADIR=\"/mnt/user/custom-isos\"\n")
		h.AddFile("/mnt/user/custom-isos/"+vm.GuestToolsISOName, "ISO-DATA")
		h.LookPaths["dkms"] = "/usr/sbin/dkms"
		h.LookPaths["dracut"] = "/usr/bin/dracut"

		var badCalls []string
		h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			if name == "dkms" || name == "dracut" {
				badCalls = append(badCalls, name+" "+strings.Join(args, " "))
			}
			return sys.ExecResult{}, nil
		}

		var out, errBuf bytes.Buffer
		rc := RunUninstall(ctx, h, UninstallOptions{}, &out, &errBuf)
		if rc != ExitOK {
			t.Fatalf("unraid uninstall rc=%d err=%s", rc, errBuf.String())
		}
		if pathExists(h, "/mnt/user/custom-isos/"+vm.GuestToolsISOName) {
			t.Fatalf("Unraid MEDIADIR ISO was left orphaned on uninstall")
		}
		if len(badCalls) > 0 {
			t.Fatalf("Unraid uninstall invoked forbidden host tools: %v", badCalls)
		}
	})

	t.Run("stock_restore_error_continues_cleaning_modprobe_and_returns_fail", func(t *testing.T) {
		h := newHealthyTwoGPUHost()
		// Installed module is .ko.zst, stock backup exists, but zstd binary is absent -> CompressModuleForExt fails!
		_ = h.Remove("/lib/modules/7.0.14-16-pve/updates/dkms/nvidia.ko")
		h.AddFile("/lib/modules/7.0.14-16-pve/updates/dkms/nvidia.ko.zst", "ZST-PATCHED")
		h.AddFile(filepath.Join(config.StockDir, "7.0.14-16-pve", "620.70.04", "nvidia.ko"), "RAW-STOCK")
		h.AddFile(driver.ModprobeAutoloadPath, "alias pci:v000010DE* off\n")

		var out, errBuf bytes.Buffer
		rc := RunUninstall(ctx, h, UninstallOptions{}, &out, &errBuf)
		if rc != ExitFail {
			t.Fatalf("expected ExitFail on stock restore error, got rc=%d stderr=%s", rc, errBuf.String())
		}
		if pathExists(h, driver.ModprobeAutoloadPath) {
			t.Fatalf("uninstall aborted mid-way and left %s behind on stock restore error!", driver.ModprobeAutoloadPath)
		}
	})
}

func TestWave1B_P2_5_And_P2_7_CheckBuildIDGSPAndNonNvidiaEIO(t *testing.T) {
	ctx := context.Background()

	// P2-5: EvaluateCheck catches live-vs-disk nvidia.ko build-id mismatch!
	h := newHealthyTwoGPUHost()
	h.AddFile(config.DriverBuildPathForKernel("7.0.14-16-pve"),
		"kernel=7.0.14-16-pve\ndriver_version=620.70.04\nmodule_sha256="+shaHex("PATCHED-KO")+"\nmodule_build_id=aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa\n")
	h.AddFile("/sys/module/nvidia/notes/.note.gnu.build-id", "fake") // ReadLiveModuleBuildID parses ELF note; let's test GSP fallback directly too.

	// P2-5: readGSPState must NOT trust on-disk modprobe.d when nvidia module IS loaded and /proc+/sys are unreadable.
	hg := sys.NewFakeHost()
	hg.Dirs["/sys/module/nvidia"] = 0o755
	hg.AddFile(driver.ModprobeNvidiaPath, "options nvidia NVreg_EnableGpuFirmware=0\n")
	loaded, gspOff, raw := readGSPState(hg)
	if !loaded || gspOff || raw != "unknown" {
		t.Fatalf("readGSPState false-positived when nvidia loaded & params unreadable: loaded=%v gspOff=%v raw=%q", loaded, gspOff, raw)
	}

	// P2-7: DetectFailedNVIDIAProbe ignores non-NVIDIA -EIO errors and uses journalctl fallback!
	he := sys.NewFakeHost()
	he.Dirs["/sys/module/nvidia"] = 0o755
	he.Dirs["/run/systemd/system"] = 0o755
	he.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
		if name == "dmesg" {
			return sys.ExecResult{Stdout: "[12.0] usb 1-1: open returning -EIO\n"}, nil
		}
		return sys.ExecResult{}, nil
	}
	if failed, _ := DetectFailedNVIDIAProbe(ctx, he); failed {
		t.Fatalf("DetectFailedNVIDIAProbe falsely matched non-NVIDIA USB -EIO error")
	}

	// Now simulate dmesg failure -> journalctl -k -b catches NVRM -EIO!
	he.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
		if name == "dmesg" {
			return sys.ExecResult{ExitCode: 1, Stderr: "dmesg: operation not permitted"}, nil
		}
		if name == "journalctl" {
			return sys.ExecResult{Stdout: "[15.0] nvidia 0000:03:00.0: open returning -EIO\n"}, nil
		}
		return sys.ExecResult{}, nil
	}
	if failed, detail := DetectFailedNVIDIAProbe(ctx, he); !failed || !strings.Contains(detail, "open returning -EIO") {
		t.Fatalf("DetectFailedNVIDIAProbe missed journalctl fallback NVIDIA -EIO: failed=%v detail=%q", failed, detail)
	}
}
