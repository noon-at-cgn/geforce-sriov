// SPDX-License-Identifier: MIT

package status

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"testing"

	"github.com/noon-at-cgn/geforce-sriov/internal/activate"
	"github.com/noon-at-cgn/geforce-sriov/internal/booter"
	"github.com/noon-at-cgn/geforce-sriov/internal/config"
	"github.com/noon-at-cgn/geforce-sriov/internal/devices"
	"github.com/noon-at-cgn/geforce-sriov/internal/driver"
	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
	"github.com/noon-at-cgn/geforce-sriov/internal/vm"
)

func shaHex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func addFakeGPU(h *sys.FakeHost, bdf string, vendor, deviceID string, totalVFs, numVFs string, bootVGA bool) {
	dev := "/sys/bus/pci/devices/" + bdf
	h.AddFile(dev+"/vendor", vendor+"\n")
	h.AddFile(dev+"/device", deviceID+"\n")
	h.AddFile(dev+"/subsystem_vendor", "0x10de\n")
	h.AddFile(dev+"/subsystem_device", "0x1600\n")
	h.AddFile(dev+"/class", "0x030000\n")
	h.AddSymlink(dev+"/driver", "/sys/bus/pci/drivers/nvidia")
	if bootVGA {
		h.AddFile(dev+"/boot_vga", "1\n")
	} else {
		h.AddFile(dev+"/boot_vga", "0\n")
	}
	if totalVFs != "" {
		h.AddFile(dev+"/sriov_totalvfs", totalVFs+"\n")
	}
	if numVFs != "" {
		h.AddFile(dev+"/sriov_numvfs", numVFs+"\n")
	}
	h.AddFile(dev+"/sriov_offset", "4\n")
	h.AddFile(dev+"/sriov_stride", "1\n")
}

func addFakeVF(h *sys.FakeHost, pf string, idx int, vf string, drv, powerCtrl, runtimeStatus, curType, creatable string) {
	dev := "/sys/bus/pci/devices/" + vf
	h.AddFile(dev+"/vendor", "0x10de\n")
	h.AddFile(dev+"/device", "0x2684\n")
	h.AddFile(dev+"/class", "0x030200\n")
	h.AddSymlink(dev+"/physfn", "/sys/bus/pci/devices/"+pf)
	if drv != "" {
		h.AddSymlink(dev+"/driver", "/sys/bus/pci/drivers/"+drv)
	}
	if powerCtrl != "" {
		h.AddFile(dev+"/power/control", powerCtrl+"\n")
	}
	if runtimeStatus != "" {
		h.AddFile(dev+"/power/runtime_status", runtimeStatus+"\n")
	}
	if curType != "" {
		h.AddFile(dev+"/nvidia/current_vgpu_type", curType+"\n")
	}
	if creatable != "" {
		h.AddFile(dev+"/nvidia/creatable_vgpu_types", creatable)
	}
	h.AddSymlink("/sys/bus/pci/devices/"+pf+"/virtfn"+string(rune('0'+idx)), dev)
}

func newHealthyTwoGPUHost() *sys.FakeHost {
	h := sys.NewFakeHost()
	h.Kernel = "7.0.14-16-pve"
	h.HostName = "test-node01.internal"
	h.AddFile("/etc/os-release", "PRETTY_NAME=\"Debian GNU/Linux 12 (bookworm)\"\n")
	h.AddFile("/proc/driver/nvidia/params", "EnableGpuFirmware: 0\n")
	h.AddFile("/sys/module/nvidia/version", "620.70.04\n")
	h.AddFile("/sys/module/nvidia/parameters/gs_gb20x_gfxp_wfi", "1\n")
	h.AddFile("/sys/module/geforce_sriov/refcnt", "0\n")
	h.UnitsActive["nvidia-vgpud.service"] = true
	h.UnitsActive["nvidia-vgpu-mgr.service"] = true

	// Modprobe configs.
	h.AddFile(driver.ModprobeNvidiaPath, driver.NvidiaCPUModprobeLine)
	h.AddFile(driver.ModprobeRegistryPath, "options nvidia NVreg_RegistryDwords=\"Rm4598628=0xbf5ae9c6\"\n")
	h.AddFile(driver.ModprobeAutoloadPath, "alias pci:v000010DEd*sv*sd*bc03sc00i00* off\n")

	// Installed module + matching build record.
	koBytes := "patched-nvidia-ko-bytes"
	h.AddFile("/lib/modules/7.0.14-16-pve/updates/dkms/nvidia.ko", koBytes)
	rec := config.BuildRecord{
		Kernel:         "7.0.14-16-pve",
		DriverVersion:  "620.70.04",
		ModuleSHA256:   shaHex(koBytes),
		AdaSlot:        true,
		GrCaps:         false,
		TypeTableRows:  []string{"type-table-accept", "config-accept"},
		PatchsetSHA256: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		PluginPath:     "/usr/lib/x86_64-linux-gnu/libnvidia-vgpu.so.620.70.04",
	}
	h.AddFileBytes(config.DriverBuildPath, config.FormatBuildRecord(rec), 0o644)
	h.AddFileBytes(config.DriverBuildPathForKernel(h.Kernel), config.FormatBuildRecord(rec), 0o644)

	// Type table + matching XML.
	xmlContent := "<vgpuconfig></vgpuconfig>\n"
	h.AddFile(config.TypeTableXMLPath, xmlContent)
	ttRec := config.TypeTableRecord{
		DriverVersion: "620.70.04",
		OutputSHA256:  shaHex(xmlContent),
	}
	h.AddFileBytes(config.TypeTableRecordPath, config.FormatTypeTableRecord(ttRec), 0o644)

	// Config: Ada 0000:03:00.0 (2 VFs) + Blackwell 0000:04:00.0 (2 VFs).
	h.AddFile(config.DefaultConfigPath, ""+
		"bdfs=0000:03:00.0,0000:04:00.0\n"+
		"vfs=2\n"+
		"type.0000:03:00.0=943\n"+
		"type.0000:04:00.0=1519\n")

	// Ada RTX 4090 (0x2684) + 2 active VFs.
	addFakeGPU(h, "0000:03:00.0", "0x10de", "0x2684", "4", "2", false)
	addFakeVF(h, "0000:03:00.0", 0, "0000:03:00.4", "nvidia", "on", "active", "943", "943 NVIDIA RTX6000Ada-12Q\n")
	addFakeVF(h, "0000:03:00.0", 1, "0000:03:00.5", "nvidia", "on", "active", "943", "943 NVIDIA RTX6000Ada-12Q\n")

	// Blackwell RTX 5060 Ti (0x2d04) + 2 active VFs.
	addFakeGPU(h, "0000:04:00.0", "0x10de", "0x2d04", "4", "2", false)
	addFakeVF(h, "0000:04:00.0", 0, "0000:04:00.2", "nvidia", "on", "active", "1519", "1519 NVIDIA RTXPRO6000BSE-8Q\n")
	addFakeVF(h, "0000:04:00.0", 1, "0000:04:00.3", "nvidia", "on", "active", "1519", "1519 NVIDIA RTXPRO6000BSE-8Q\n")

	return h
}

func TestStatusConciseDefaultVsVerbose(t *testing.T) {
	h := newHealthyTwoGPUHost()
	var out, errBuf bytes.Buffer
	rc := RunStatusArgs(context.Background(), h, "0.6.0", nil, &out, &errBuf)
	if rc != ExitOK {
		t.Fatalf("status rc=%d stderr=%s", rc, errBuf.String())
	}
	text := out.String()
	lines := strings.Split(strings.TrimRight(text, "\n"), "\n")
	if len(lines) > 22 {
		t.Errorf("default status should be concise (~20 lines), got %d lines:\n%s", len(lines), text)
	}
	for _, want := range []string{
		"geforce-sriov 0.6.0",
		"620.70.04 (CPU-RM)",
		"Your GPUs:",
		"0000:03:00.0",
		"0000:04:00.0",
		"2 of 2 selected GPUs ready.",
		"Run 'geforce-sriov status --verbose' for patch details and full host checks.",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("default status missing %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "patchset_sha256") {
		t.Errorf("default status should omit patchset_sha256:\n%s", text)
	}

	// Verbose mode includes patchset_sha256, rows, gr_caps, D194 mechanisms, modprobe, host checks.
	out.Reset()
	errBuf.Reset()
	rc = RunStatusArgs(context.Background(), h, "0.6.0", []string{"--verbose"}, &out, &errBuf)
	if rc != ExitOK {
		t.Fatalf("status --verbose rc=%d stderr=%s", rc, errBuf.String())
	}
	vtext := out.String()
	for _, want := range []string{
		"Build record:",
		"patchset_sha256:",
		"type-table-accept, config-accept",
		"gr_caps:           false",
		"mechanisms:",
		"pci-helper:",
		"identity:",
		"vfcount:",
		"Modprobe:",
		"Host checks:",
		"[OK  ] cpu-rm:",
	} {
		if !strings.Contains(vtext, want) {
			t.Errorf("status --verbose missing %q:\n%s", want, vtext)
		}
	}
	if strings.Contains(vtext, "Run 'geforce-sriov status --verbose'") {
		t.Errorf("status --verbose should not repeat the --verbose hint")
	}
}

func TestStatusObs2PreActivateBlackwell(t *testing.T) {
	h := newHealthyTwoGPUHost()
	// Remove Blackwell VFs and set hardware default sriov_totalvfs=1 before activate runs.
	h.AddFile("/sys/bus/pci/devices/0000:04:00.0/sriov_totalvfs", "1\n")
	h.AddFile("/sys/bus/pci/devices/0000:04:00.0/sriov_numvfs", "0\n")
	_ = h.Remove("/sys/bus/pci/devices/0000:04:00.0/virtfn0")
	_ = h.Remove("/sys/bus/pci/devices/0000:04:00.0/virtfn1")
	h.AddFile(config.DefaultConfigPath, "bdfs=0000:03:00.0,0000:04:00.0\nvfs.0000:03:00.0=2\nvfs.0000:04:00.0=4\n")

	var out, errBuf bytes.Buffer
	rc := RunStatusArgs(context.Background(), h, "0.6.0", []string{"--verbose"}, &out, &errBuf)
	if rc != ExitOK {
		t.Fatalf("rc=%d stderr=%s", rc, errBuf.String())
	}
	text := out.String()
	if !strings.Contains(text, "0/4 (pending)") {
		t.Errorf("pre-activate Blackwell VFS column should be concise '0/4 (pending)':\n%s", text)
	}
	if !strings.Contains(text, "configured for 4 (active after activate/reboot; max") {
		t.Errorf("Obs #2 fix missing expected pre-activate Blackwell verbose phrasing:\n%s", text)
	}
	if strings.Contains(text, "presents 1") {
		t.Errorf("Obs #2 regression: output still contradicts with 'presents 1':\n%s", text)
	}
}

func TestStatusUX8UnsupportedNVIDIAGPU(t *testing.T) {
	h := newHealthyTwoGPUHost()
	// Add Turing RTX 2080 Ti (10de:1e04, NVIDIA, outside supported generations).
	addFakeGPU(h, "0000:05:00.0", "0x10de", "0x1e04", "", "", false)

	var out, errBuf bytes.Buffer
	rc := RunStatusArgs(context.Background(), h, "0.6.0", nil, &out, &errBuf)
	if rc != ExitOK {
		t.Fatalf("rc=%d stderr=%s", rc, errBuf.String())
	}
	text := out.String()
	if !strings.Contains(text, "(this NVIDIA GPU generation is not supported; run 'geforce-sriov devices --supported')") {
		t.Errorf("UX8 fix missing expected unsupported NVIDIA GPU message:\n%s", text)
	}
	if strings.Contains(text, "not an NVIDIA GPU") {
		t.Errorf("UX8 regression: falsely called Turing 10de:1e04 'not an NVIDIA GPU':\n%s", text)
	}

	// Non-NVIDIA device queried directly via --gpu SHOULD say "it is not an NVIDIA GPU".
	addFakeGPU(h, "0000:06:00.0", "0x8086", "0x1234", "", "", false)
	out.Reset()
	rc = RunStatusArgs(context.Background(), h, "0.6.0", []string{"--gpu", "0000:06:00.0"}, &out, &errBuf)
	if rc != ExitOK {
		t.Fatalf("non-nvidia --gpu rc=%d", rc)
	}
	if !strings.Contains(out.String(), "(it is not an NVIDIA GPU)") {
		t.Errorf("expected non-NVIDIA message for 8086:1234:\n%s", out.String())
	}

	// Removed --device flag must fail with ExitUsage on status and check.
	out.Reset()
	errBuf.Reset()
	if rc = RunStatusArgs(context.Background(), h, "0.6.0", []string{"--device", "0000:03:00.0"}, &out, &errBuf); rc != ExitUsage {
		t.Errorf("status --device should fail with ExitUsage(2), got %d", rc)
	}
	out.Reset()
	errBuf.Reset()
	if rc = RunCheckArgs(context.Background(), h, []string{"--device", "0000:03:00.0"}, &out, &errBuf); rc != ExitUsage {
		t.Errorf("check --device should fail with ExitUsage(2), got %d", rc)
	}
}

func TestInstalledKernelVisibilityWarnInCheckAndStatusVerbose(t *testing.T) {
	h := newHealthyTwoGPUHost()
	// Add a second installed kernel with headers but no nvidia.ko yet.
	h.AddFile("/lib/modules/7.0.15-1-pve/build/Makefile", "all:\n")

	var out, errBuf bytes.Buffer
	rc := RunCheckArgs(context.Background(), h, nil, &out, &errBuf)
	if rc != ExitOK {
		t.Fatalf("check should still exit 0 when only non-running kernel warns, got %d:\n%s", rc, out.String())
	}
	for _, want := range []string{"[WARN] kernels:", "7.0.15-1-pve (no nvidia.ko)", "sudo geforce-sriov rebuild --all"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("check output missing %q:\n%s", want, out.String())
		}
	}

	out.Reset()
	errBuf.Reset()
	rc = RunStatusArgs(context.Background(), h, "0.6.0", []string{"--verbose"}, &out, &errBuf)
	if rc != ExitOK {
		t.Fatalf("status --verbose rc=%d stderr=%s", rc, errBuf.String())
	}
	for _, want := range []string{"[WARN] kernels:", "7.0.15-1-pve (no nvidia.ko)", "sudo geforce-sriov rebuild --all"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("status --verbose missing %q:\n%s", want, out.String())
		}
	}
}

func TestStatusUX9EqualShareFRL(t *testing.T) {
	h := newHealthyTwoGPUHost()
	h.AddFile(config.DefaultConfigPath, ""+
		"bdfs=0000:03:00.0,0000:04:00.0\n"+
		"vfs=2\n"+
		"scheduler.0000:03:00.0=equal-share\n"+
		"scheduler.0000:04:00.0=fixed-share\n")

	var out, errBuf bytes.Buffer
	rc := RunStatusArgs(context.Background(), h, "0.6.0", []string{"-v"}, &out, &errBuf)
	if rc != ExitOK {
		t.Fatalf("rc=%d stderr=%s", rc, errBuf.String())
	}
	text := out.String()
	if !strings.Contains(text, "frame-rate cap: none (equal-share/fixed-share has no frame-rate cap)") {
		t.Errorf("UX9 fix missing equal-share/fixed-share FRL line:\n%s", text)
	}
	if strings.Contains(text, "turns it off") {
		t.Errorf("UX9 regression: suggested setup can turn off FRL on share scheduler:\n%s", text)
	}
}

func TestStatusO1WindowsVM(t *testing.T) {
	t.Run("non-proxmox-no-qm", func(t *testing.T) {
		h := newHealthyTwoGPUHost()
		// LookPaths has no "qm".
		var out, errBuf bytes.Buffer
		rc := RunStatusArgs(context.Background(), h, "0.6.0", []string{"--windows-vm", "210"}, &out, &errBuf)
		if rc != ExitOK {
			t.Fatalf("non-Proxmox --windows-vm must return 0, got %d (stderr=%s)", rc, errBuf.String())
		}
		if !strings.Contains(out.String(), "--windows-vm uses Proxmox qm guest exec or libvirt virsh qemu-agent-command; inside Windows run driver-setting.ps1 status") {
			t.Errorf("missing non-Proxmox/non-libvirt message:\n%s", out.String())
		}
	})

	t.Run("managed-both-set", func(t *testing.T) {
		h := newHealthyTwoGPUHost()
		h.LookPaths["qm"] = "/usr/sbin/qm"
		var sawTimeout15 bool
		h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			if name == "qm" && len(args) >= 5 && args[0] == "guest" && args[1] == "exec" && args[2] == "210" {
				for i := 0; i < len(args)-1; i++ {
					if args[i] == "--timeout" && args[i+1] == "15" {
						sawTimeout15 = true
					}
				}
				return sys.ExecResult{
					ExitCode: 0,
					Stdout:   `{"exitcode":0,"exited":1,"out-data":"HwSchMode=1\nHwSchModeManaged=1\nHwSchModeTarget=1\nRmDisableVgpuHwsBypass=1\nRmDisableVgpuHwsBypassManaged=1\nBlackwell=1\nBlackwellMig=0\nAdapterName=NVIDIA RTX PRO 6000 Blackwell DC-4Q\n"}`,
				}, nil
			}
			return sys.ExecResult{ExitCode: 1}, nil
		}

		var out, errBuf bytes.Buffer
		rc := RunStatusArgs(context.Background(), h, "0.6.0", []string{"--windows-vm", "210"}, &out, &errBuf)
		if rc != ExitOK {
			t.Fatalf("rc=%d stderr=%s", rc, errBuf.String())
		}
		if !sawTimeout15 {
			t.Errorf("O1 regression: expected --timeout 15 in qm guest exec call, got calls=%+v", h.Calls)
		}
		text := out.String()
		if strings.Count(text, "set by the tools, previous value saved") != 2 {
			t.Errorf("expected both values labeled set by the tools:\n%s", text)
		}
		if !strings.Contains(text, windowsHAGSOffGuestWideSentence) {
			t.Errorf("missing required guest-wide sentence:\n%s", text)
		}
		if strings.Contains(text, "Warning:") {
			t.Errorf("unexpected warning on healthy non-MIG Blackwell guest (HwSchMode=1):\n%s", text)
		}
	})

	t.Run("managed-nonmig-hwschmode2-with-host-guard-pass", func(t *testing.T) {
		h := newHealthyTwoGPUHost()
		h.LookPaths["qm"] = "/usr/sbin/qm"
		h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			return sys.ExecResult{
				ExitCode: 0,
				Stdout:   `{"exitcode":0,"exited":1,"out-data":"HwSchMode=2\nHwSchModeManaged=1\nHwSchModeTarget=2\nRmDisableVgpuHwsBypass=1\nRmDisableVgpuHwsBypassManaged=1\nBlackwell=1\nBlackwellMig=0\nAdapterName=NVIDIA RTX PRO 6000 Blackwell DC-4Q\n"}`,
			}, nil
		}
		var out, errBuf bytes.Buffer
		rc := RunStatusArgs(context.Background(), h, "0.6.1", []string{"--windows-vm", "210"}, &out, &errBuf)
		if rc != ExitOK {
			t.Fatalf("rc=%d stderr=%s", rc, errBuf.String())
		}
		text := out.String()
		if strings.Count(text, "set by the tools, previous value saved") != 2 {
			t.Errorf("expected both values labeled set by the tools:\n%s", text)
		}
		if !strings.Contains(text, windowsHAGSOnGuestWideSentence) {
			t.Errorf("missing required HwSchMode=2 guest-wide sentence:\n%s", text)
		}
		if strings.Contains(text, "Warning:") {
			t.Errorf("unexpected warning on non-MIG Blackwell HwSchMode=2 with host gs_gb20x_gfxp_wfi=1:\n%s", text)
		}
	})

	t.Run("modified-individually-host-guard-disabled-warns", func(t *testing.T) {
		h := newHealthyTwoGPUHost()
		h.AddFile("/sys/module/nvidia/parameters/gs_gb20x_gfxp_wfi", "0\n")
		h.LookPaths["qm"] = "/usr/sbin/qm"
		h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			if name == "qm" {
				return sys.ExecResult{
					ExitCode: 0,
					Stdout:   `{"exitcode":0,"exited":1,"out-data":"HwSchMode=2\nHwSchModeManaged=1\nHwSchModeTarget=1\nRmDisableVgpuHwsBypass=1\nRmDisableVgpuHwsBypassManaged=1\nBlackwell=1\nBlackwellMig=0\nAdapterName=NVIDIA RTX PRO 6000 Blackwell DC-4Q\n"}`,
				}, nil
			}
			return sys.ExecResult{ExitCode: 1}, nil
		}
		var out, errBuf bytes.Buffer
		rc := RunStatusArgs(context.Background(), h, "0.6.1", []string{"--windows-vm", "210"}, &out, &errBuf)
		if rc != ExitOK {
			t.Fatalf("rc=%d", rc)
		}
		text := out.String()
		if !strings.Contains(text, "HwSchMode:") || !strings.Contains(text, "2 (changed since install, previous value saved)") {
			t.Errorf("O1: HwSchMode should be reported as changed since install:\n%s", text)
		}
		if !strings.Contains(text, "RmDisableVgpuHwsBypass:") || !strings.Contains(text, "1 (set by the tools, previous value saved)") {
			t.Errorf("O1: RmDisableVgpuHwsBypass should still be reported as set by the tools:\n%s", text)
		}
		if !strings.Contains(text, "Warning:") || !strings.Contains(text, "gs_gb20x_gfxp_wfi=0") {
			t.Errorf("expected warning for HwSchMode=2 when host gs_gb20x_gfxp_wfi=0:\n%s", text)
		}
	})

	t.Run("not-managed-hwschmode2-and-missing-hws-flag", func(t *testing.T) {
		h := newHealthyTwoGPUHost()
		h.LookPaths["qm"] = "/usr/sbin/qm"
		h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			return sys.ExecResult{
				ExitCode: 0,
				Stdout:   `{"exitcode":0,"exited":1,"out-data":"HwSchMode=2\nHwSchModeManaged=0\nRmDisableVgpuHwsBypass=absent\nRmDisableVgpuHwsBypassManaged=0\nBlackwell=1\nBlackwellMig=0\nAdapterName=NVIDIA RTX PRO 6000 Blackwell DC-4Q\n"}`,
			}, nil
		}
		var out, errBuf bytes.Buffer
		rc := RunStatusArgs(context.Background(), h, "0.6.1", []string{"--windows-vm", "210"}, &out, &errBuf)
		if rc != ExitOK {
			t.Fatalf("rc=%d", rc)
		}
		text := out.String()
		if strings.Count(text, "(not managed)") != 2 {
			t.Errorf("expected both values 'not managed':\n%s", text)
		}
		if !strings.Contains(text, "Warning:") || !strings.Contains(text, "CUDA error 999 risk") {
			t.Errorf("expected warning for missing RmDisableVgpuHwsBypass=1:\n%s", text)
		}
		if strings.Contains(text, "HwSchMode=2") {
			t.Errorf("HwSchMode=2 with host gs_gb20x_gfxp_wfi=1 should not warn on non-MIG:\n%s", text)
		}
	})

	t.Run("blackwell-absent-hwschmode-warns", func(t *testing.T) {
		h := newHealthyTwoGPUHost()
		h.LookPaths["qm"] = "/usr/sbin/qm"
		h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			return sys.ExecResult{
				ExitCode: 0,
				Stdout:   `{"exitcode":0,"exited":1,"out-data":"HwSchMode=absent\nHwSchModeManaged=0\nRmDisableVgpuHwsBypass=1\nRmDisableVgpuHwsBypassManaged=0\nBlackwell=1\nBlackwellMig=0\nAdapterName=NVIDIA RTX PRO 6000 Blackwell DC-4Q\n"}`,
			}, nil
		}
		var out, errBuf bytes.Buffer
		rc := RunStatusArgs(context.Background(), h, "0.6.1", []string{"--windows-vm", "210"}, &out, &errBuf)
		if rc != ExitOK {
			t.Fatalf("rc=%d", rc)
		}
		text := out.String()
		if !strings.Contains(text, "Warning:") || !strings.Contains(text, "HwSchMode=absent") {
			t.Errorf("expected warning for absent HwSchMode on Blackwell guest:\n%s", text)
		}
	})

	t.Run("non-blackwell-unmanaged-no-warn", func(t *testing.T) {
		h := newHealthyTwoGPUHost()
		h.LookPaths["qm"] = "/usr/sbin/qm"
		h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			return sys.ExecResult{
				ExitCode: 0,
				Stdout:   `{"exitcode":0,"exited":1,"out-data":"HwSchMode=absent\nHwSchModeManaged=0\nRmDisableVgpuHwsBypass=absent\nRmDisableVgpuHwsBypassManaged=0\nBlackwell=0\nBlackwellMig=0\nAdapterName=\n"}`,
			}, nil
		}
		var out, errBuf bytes.Buffer
		rc := RunStatusArgs(context.Background(), h, "0.6.0", []string{"--windows-vm", "210"}, &out, &errBuf)
		if rc != ExitOK {
			t.Fatalf("rc=%d", rc)
		}
		if strings.Contains(out.String(), "Warning:") {
			t.Errorf("unexpected warning on non-Blackwell unmanaged Windows VM:\n%s", out.String())
		}
	})

	t.Run("blackwell-mig-managed-hwschmode2-with-host-guard-pass", func(t *testing.T) {
		h := newHealthyTwoGPUHost()
		h.LookPaths["qm"] = "/usr/sbin/qm"
		h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			return sys.ExecResult{
				ExitCode: 0,
				Stdout:   `{"exitcode":0,"exited":1,"out-data":"HwSchMode=2\nHwSchModeManaged=1\nHwSchModeTarget=2\nRmDisableVgpuHwsBypass=1\nRmDisableVgpuHwsBypassManaged=1\nBlackwell=1\nBlackwellMig=1\nAdapterName=NVIDIA RTX Pro 6000 Blackwell DC-4-4Q\n"}`,
			}, nil
		}
		var out, errBuf bytes.Buffer
		rc := RunStatusArgs(context.Background(), h, "0.6.1", []string{"--windows-vm", "210"}, &out, &errBuf)
		if rc != ExitOK {
			t.Fatalf("Blackwell MIG HwSchMode=2 + RmDisableVgpuHwsBypass=1 must return 0, got %d (stderr=%s)", rc, errBuf.String())
		}
		text := out.String()
		if !strings.Contains(text, "Adapter:                 NVIDIA RTX Pro 6000 Blackwell DC-4-4Q (Blackwell MIG)") {
			t.Errorf("missing Blackwell MIG adapter label:\n%s", text)
		}
		if !strings.Contains(text, "HwSchMode:               2 (set by the tools, previous value saved)") {
			t.Errorf("missing HwSchMode managed label:\n%s", text)
		}
		if !strings.Contains(text, "RmDisableVgpuHwsBypass:  1 (set by the tools, previous value saved)") {
			t.Errorf("missing RmDisableVgpuHwsBypass managed label:\n%s", text)
		}
		if !strings.Contains(text, windowsHAGSOnGuestWideSentence) {
			t.Errorf("missing guest-wide HwSchMode=2 sentence:\n%s", text)
		}
		if strings.Contains(text, "Warning:") {
			t.Errorf("unexpected warning on healthy Blackwell MIG HwSchMode=2 guest with host gs_gb20x_gfxp_wfi=1:\n%s", text)
		}
	})

	t.Run("blackwell-mig-managed-hwschmode1-legacy-pass", func(t *testing.T) {
		h := newHealthyTwoGPUHost()
		h.LookPaths["qm"] = "/usr/sbin/qm"
		h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			return sys.ExecResult{
				ExitCode: 0,
				Stdout:   `{"exitcode":0,"exited":1,"out-data":"HwSchMode=1\nHwSchModeManaged=1\nHwSchModeTarget=1\nRmDisableVgpuHwsBypass=1\nRmDisableVgpuHwsBypassManaged=1\nBlackwell=1\nBlackwellMig=1\nAdapterName=NVIDIA RTX Pro 6000 Blackwell DC-4-4Q\n"}`,
			}, nil
		}
		var out, errBuf bytes.Buffer
		rc := RunStatusArgs(context.Background(), h, "0.6.1", []string{"--windows-vm", "210"}, &out, &errBuf)
		if rc != ExitOK {
			t.Fatalf("Blackwell MIG HwSchMode=1 + RmDisableVgpuHwsBypass=1 must return 0, got %d (stderr=%s)", rc, errBuf.String())
		}
		text := out.String()
		if !strings.Contains(text, "Adapter:                 NVIDIA RTX Pro 6000 Blackwell DC-4-4Q (Blackwell MIG)") {
			t.Errorf("missing Blackwell MIG adapter label:\n%s", text)
		}
		if !strings.Contains(text, "HwSchMode:               1 (set by the tools, previous value saved)") {
			t.Errorf("missing HwSchMode managed label:\n%s", text)
		}
		if !strings.Contains(text, "RmDisableVgpuHwsBypass:  1 (set by the tools, previous value saved)") {
			t.Errorf("missing RmDisableVgpuHwsBypass managed label:\n%s", text)
		}
		if !strings.Contains(text, windowsHAGSOffGuestWideSentence) {
			t.Errorf("missing guest-wide HwSchMode=1 sentence:\n%s", text)
		}
		if strings.Contains(text, "Warning:") {
			t.Errorf("unexpected warning on healthy Blackwell MIG HwSchMode=1 guest:\n%s", text)
		}
	})

	t.Run("blackwell-mig-unmanaged-pass", func(t *testing.T) {
		h := newHealthyTwoGPUHost()
		h.LookPaths["qm"] = "/usr/sbin/qm"
		h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			return sys.ExecResult{
				ExitCode: 0,
				Stdout:   `{"exitcode":0,"exited":1,"out-data":"HwSchMode=2\nHwSchModeManaged=0\nRmDisableVgpuHwsBypass=1\nRmDisableVgpuHwsBypassManaged=0\nAdapterName=NVIDIA RTX PRO 6000 Blackwell DC-4-24Q\n"}`,
			}, nil
		}
		var out, errBuf bytes.Buffer
		rc := RunStatusArgs(context.Background(), h, "0.6.1", []string{"--windows-vm", "210"}, &out, &errBuf)
		if rc != ExitOK {
			t.Fatalf("rc=%d", rc)
		}
		text := out.String()
		if !strings.Contains(text, "(Blackwell MIG)") || !strings.Contains(text, "HwSchMode:               2 (not managed)") {
			t.Errorf("expected unmanaged Blackwell MIG output:\n%s", text)
		}
		if strings.Contains(text, "Warning:") {
			t.Errorf("unexpected warning on HwSchMode=2 + RmDisableVgpuHwsBypass=1 MIG guest with host gs_gb20x_gfxp_wfi=1:\n%s", text)
		}
	})

	t.Run("blackwell-mig-hwschmode2-host-guard-disabled-warns", func(t *testing.T) {
		h := newHealthyTwoGPUHost()
		h.AddFile("/sys/module/nvidia/parameters/gs_gb20x_gfxp_wfi", "0\n")
		h.LookPaths["qm"] = "/usr/sbin/qm"
		h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			return sys.ExecResult{
				ExitCode: 0,
				Stdout:   `{"exitcode":0,"exited":1,"out-data":"HwSchMode=2\nHwSchModeManaged=1\nHwSchModeTarget=2\nRmDisableVgpuHwsBypass=1\nRmDisableVgpuHwsBypassManaged=1\nBlackwell=1\nBlackwellMig=1\nAdapterName=NVIDIA RTX Pro 6000 Blackwell DC-4-4Q\n"}`,
			}, nil
		}
		var out, errBuf bytes.Buffer
		rc := RunStatusArgs(context.Background(), h, "0.6.1", []string{"--windows-vm", "210"}, &out, &errBuf)
		if rc != ExitOK {
			t.Fatalf("rc=%d", rc)
		}
		text := out.String()
		if !strings.Contains(text, "Warning:") || !strings.Contains(text, "gs_gb20x_gfxp_wfi=0") {
			t.Errorf("expected warning for HwSchMode=2 on Blackwell MIG when host gs_gb20x_gfxp_wfi=0:\n%s", text)
		}
	})
}

func TestCheckReadyDriftUX6UX18AndDaemonReady(t *testing.T) {
	t.Run("healthy-ready-and-UX6", func(t *testing.T) {
		h := newHealthyTwoGPUHost()
		var out, errBuf bytes.Buffer
		rc := RunCheckArgs(context.Background(), h, nil, &out, &errBuf)
		if rc != ExitOK {
			t.Fatalf("expected READY (0), got %d:\n%s\n%s", rc, out.String(), errBuf.String())
		}
		if !strings.Contains(out.String(), "geforce-sriov vm check <VM>") {
			t.Errorf("UX6 fix missing 'geforce-sriov vm check <VM>':\n%s", out.String())
		}
	})

	t.Run("dkms-autoinstall-drift", func(t *testing.T) {
		h := newHealthyTwoGPUHost()
		// Simulate dkms autoinstall overwriting nvidia.ko with stock bytes.
		h.AddFile("/lib/modules/7.0.14-16-pve/updates/dkms/nvidia.ko", "stock-unpatched-bytes")
		var out, errBuf bytes.Buffer
		rc := RunCheckArgs(context.Background(), h, nil, &out, &errBuf)
		if rc != ExitFail {
			t.Fatalf("expected NOT READY (1) on module drift, got %d:\n%s", rc, out.String())
		}
		if !strings.Contains(out.String(), "sudo geforce-sriov rebuild") {
			t.Errorf("expected rebuild fix hint on module drift:\n%s", out.String())
		}
	})

	t.Run("crc64-ko-xz-flagged-and-crc32-ok", func(t *testing.T) {
		h := newHealthyTwoGPUHost()
		_ = h.Remove("/lib/modules/7.0.14-16-pve/updates/dkms/nvidia.ko")
		xzPath := "/lib/modules/7.0.14-16-pve/updates/dkms/nvidia.ko.xz"

		// 1. CRC64 .ko.xz with matching BuildRecord SHA must FAIL check (not OK).
		crc64Bytes := append([]byte{0xfd, '7', 'z', 'X', 'Z', 0x00, 0x00, 0x04}, []byte("crc64-ko-xz")...)
		h.AddFileBytes(xzPath, crc64Bytes, 0o644)
		rec := config.BuildRecord{
			Kernel:        "7.0.14-16-pve",
			DriverVersion: "620.70.04",
			ModuleSHA256:  shaHex(string(crc64Bytes)),
		}
		h.AddFileBytes(config.DriverBuildPath, config.FormatBuildRecord(rec), 0o644)
		h.AddFileBytes(config.DriverBuildPathForKernel("7.0.14-16-pve"), config.FormatBuildRecord(rec), 0o644)

		var out, errBuf bytes.Buffer
		rc := RunCheckArgs(context.Background(), h, nil, &out, &errBuf)
		if rc != ExitFail {
			t.Fatalf("expected NOT READY (1) for CRC64 .ko.xz, got %d:\n%s", rc, out.String())
		}
		for _, want := range []string{"[FAIL] driver-module:", "CRC64", "CRC32", "sudo geforce-sriov rebuild"} {
			if !strings.Contains(out.String(), want) {
				t.Errorf("check output missing %q for CRC64 .ko.xz:\n%s", want, out.String())
			}
		}

		// 2. Replacing with CRC32 .ko.xz and updated BuildRecord SHA passes check cleanly.
		crc32Bytes := append([]byte{0xfd, '7', 'z', 'X', 'Z', 0x00, 0x00, 0x01}, []byte("crc32-ko-xz")...)
		h.AddFileBytes(xzPath, crc32Bytes, 0o644)
		rec.ModuleSHA256 = shaHex(string(crc32Bytes))
		h.AddFileBytes(config.DriverBuildPath, config.FormatBuildRecord(rec), 0o644)
		h.AddFileBytes(config.DriverBuildPathForKernel("7.0.14-16-pve"), config.FormatBuildRecord(rec), 0o644)

		out.Reset()
		rc = RunCheckArgs(context.Background(), h, nil, &out, &errBuf)
		if rc != ExitOK {
			t.Fatalf("expected READY (0) for CRC32 .ko.xz, got %d:\n%s", rc, out.String())
		}
		if !strings.Contains(out.String(), "[OK  ] driver-module:") {
			t.Errorf("expected [OK  ] driver-module for CRC32 .ko.xz:\n%s", out.String())
		}
	})

	t.Run("UX18-invalid-type-hint", func(t *testing.T) {
		h := newHealthyTwoGPUHost()
		h.AddFile(config.DefaultConfigPath, "bdfs=0000:03:00.0\nvfs=2\ntype.0000:03:00.0=999\n")
		var out, errBuf bytes.Buffer
		rc := RunCheckArgs(context.Background(), h, nil, &out, &errBuf)
		if rc != ExitFail {
			t.Fatalf("expected NOT READY (1) on unoffered type, got %d:\n%s", rc, out.String())
		}
		if !strings.Contains(out.String(), "sudo geforce-sriov setup --type 0000:03:00.0=943") {
			t.Errorf("UX18 fix missing copy-pasteable setup --type command:\n%s", out.String())
		}
	})

	t.Run("daemon-ready-allows-activating", func(t *testing.T) {
		h := newHealthyTwoGPUHost()
		// Between --before-daemons and --after-daemons: activating marker exists, VF power still auto.
		h.AddFile(config.ActivatingPath, "stage=1\n")
		h.AddFile("/sys/bus/pci/devices/0000:03:00.4/power/control", "auto\n")
		var out, errBuf bytes.Buffer
		if rc := RunCheckArgs(context.Background(), h, nil, &out, &errBuf); rc != ExitFail {
			t.Fatalf("normal check must fail while activating, got %d", rc)
		}
		out.Reset()
		if rc := RunCheckArgs(context.Background(), h, []string{"--daemon-ready"}, &out, &errBuf); rc != ExitOK {
			t.Fatalf("--daemon-ready must pass when VFs are bound to nvidia, got %d:\n%s", rc, out.String())
		}
	})

	t.Run("daemon-ready-warns-on-partial-fallback-vfs", func(t *testing.T) {
		h := newHealthyTwoGPUHost()
		// Configure 8 VFs on 0000:03:00.0 while 4 VFs are present (graceful legacy-4-VF fallback)
		// and keep 0000:04:00.0 at full configured count (2/2).
		h.AddFile(config.DefaultConfigPath, "bdfs=0000:03:00.0,0000:04:00.0\nvfs.0000:03:00.0=8\nvfs.0000:04:00.0=2\n")
		for idx, vf := range []string{"0000:03:00.6", "0000:03:00.7"} {
			h.AddSymlink(fmt.Sprintf("/sys/bus/pci/devices/0000:03:00.0/virtfn%d", idx+2), "../"+vf)
			h.AddFile("/sys/bus/pci/devices/"+vf+"/vendor", "0x10de\n")
			h.AddSymlink("/sys/bus/pci/devices/"+vf+"/driver", "../../../bus/pci/drivers/nvidia")
			h.AddFile("/sys/bus/pci/devices/"+vf+"/power/control", "on\n")
			h.AddFile("/sys/bus/pci/devices/"+vf+"/power/runtime_status", "active\n")
			h.AddFile("/sys/bus/pci/devices/"+vf+"/nvidia/current_vgpu_type", "943\n")
		}
		h.AddFile("/sys/bus/pci/devices/0000:03:00.0/sriov_numvfs", "4\n")

		var out, errBuf bytes.Buffer
		if rc := RunCheckArgs(context.Background(), h, []string{"--daemon-ready"}, &out, &errBuf); rc != ExitOK {
			t.Fatalf("--daemon-ready must return ExitOK (0) with WARN on 4 of 8 fallback VFs, got %d:\n%s", rc, out.String())
		}
		if !strings.Contains(out.String(), "[WARN] 0000:03:00.0: 4 of 8 configured VFs present") {
			t.Fatalf("expected WARN line for partial VFs in --daemon-ready:\n%s", out.String())
		}
		if strings.Contains(out.String(), "[FAIL] 0000:03:00.0:") {
			t.Fatalf("--daemon-ready must not emit FAIL for partial fallback VFs:\n%s", out.String())
		}
		if !strings.Contains(out.String(), "READY (daemon-ready)") {
			t.Fatalf("expected READY (daemon-ready) summary:\n%s", out.String())
		}

		// Normal `check` (without --daemon-ready) must still report FAIL for degraded VF count.
		out.Reset()
		if rc := RunCheckArgs(context.Background(), h, nil, &out, &errBuf); rc != ExitFail {
			t.Fatalf("normal check must still fail on 4 of 8 VFs, got %d:\n%s", rc, out.String())
		}
		if !strings.Contains(out.String(), "[FAIL] 0000:03:00.0: 4 of 8 configured VFs present") {
			t.Fatalf("expected FAIL line for partial VFs in normal check:\n%s", out.String())
		}
	})

	t.Run("daemon-ready-fails-on-zero-vfs", func(t *testing.T) {
		h := newHealthyTwoGPUHost()
		h.AddFile(config.DefaultConfigPath, "bdfs=0000:03:00.0,0000:04:00.0\nvfs.0000:03:00.0=8\nvfs.0000:04:00.0=2\n")
		_ = h.Remove("/sys/bus/pci/devices/0000:03:00.0/virtfn0")
		_ = h.Remove("/sys/bus/pci/devices/0000:03:00.0/virtfn1")
		h.AddFile("/sys/bus/pci/devices/0000:03:00.0/sriov_numvfs", "0\n")

		var out, errBuf bytes.Buffer
		if rc := RunCheckArgs(context.Background(), h, []string{"--daemon-ready"}, &out, &errBuf); rc != ExitFail {
			t.Fatalf("--daemon-ready must fail when 0 of 8 VFs are present, got %d:\n%s", rc, out.String())
		}
		if !strings.Contains(out.String(), "[FAIL] 0000:03:00.0: 0 of 8 configured VFs present") {
			t.Fatalf("expected FAIL line for 0 of 8 VFs:\n%s", out.String())
		}
		if !strings.Contains(out.String(), "NOT READY") {
			t.Fatalf("expected NOT READY summary:\n%s", out.String())
		}
	})

	t.Run("missing-config-exit-3", func(t *testing.T) {
		h := sys.NewFakeHost()
		var out, errBuf bytes.Buffer
		rc := RunCheckArgs(context.Background(), h, nil, &out, &errBuf)
		if rc != ExitRefused {
			t.Fatalf("expected exit 3 on missing config, got %d", rc)
		}
	})
}

func TestReportSanitizeAndOutFile(t *testing.T) {
	raw := strings.Join([]string{
		"Host: host-sample-01 (198.51.100.50) ipv6 fe80::1a2b:3c4d and 2001:0db8:85a3:0000:0000:8a2e:0370:7334",
		"NIC aa:bb:cc:dd:ee:ff uuid 12345678-1234-5678-9abc-def012345678",
		"User path /home/example/downloads and sample-user",
		"PCI GPU 0000:03:00.0 and VF 0000:04:00.2 ready",
		"License Status : Licensed (Expiry: 2027-01-01)",
		"sample-license server token line",
		"KEEP THIS NORMAL LINE",
	}, "\n")

	clean := Sanitize(raw, "host-sample-01", "sample-user")

	for _, forbidden := range []string{
		"198.51.100.50",
		"fe80::1a2b:3c4d",
		"2001:0db8:85a3:0000:0000:8a2e:0370:7334",
		"aa:bb:cc:dd:ee:ff",
		"12345678-1234-5678-9abc-def012345678",
		"host-sample-01",
		"sample-user",
		"/home/example",
		"License",
		"Licensed",
		"sample-license",
	} {
		if strings.Contains(clean, forbidden) {
			t.Errorf("Sanitize leaked %q:\n%s", forbidden, clean)
		}
	}
	for _, preserved := range []string{
		"0000:03:00.0",
		"0000:04:00.2",
		"KEEP THIS NORMAL LINE",
		"<ip>",
		"<ipv6>",
		"<mac>",
		"<uuid>",
		"/home/<user>",
	} {
		if !strings.Contains(clean, preserved) {
			t.Errorf("Sanitize broke expected token %q:\n%s", preserved, clean)
		}
	}

	// End-to-end RunReport with --out FILE.
	h := newHealthyTwoGPUHost()
	h.Env["SUDO_USER"] = "exampleuser"
	h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
		switch name {
		case "lspci":
			return sys.ExecResult{Stdout: "0000:03:00.0 VGA compatible controller [0300]: NVIDIA [10de:2684]\n"}, nil
		case "nvidia-smi":
			return sys.ExecResult{Stdout: "vGPU ID : 1\n    VM Name : guest-win11\n    VM UUID : 11111111-2222-3333-4444-555555555555\n    License Status : Licensed\n    vGPU Name : RTX6000Ada-12Q\n"}, nil
		case "dmesg":
			return sys.ExecResult{Stdout: "[1.0] geforce_sriov: loaded on 198.51.100.50\n[2.0] unrelated noise\n"}, nil
		default:
			return sys.ExecResult{ExitCode: 1}, nil
		}
	}
	var out, errBuf bytes.Buffer
	outPath := "/tmp/gs-report.txt"
	rc := RunReportArgs(context.Background(), h, "0.6.0", []string{"--out", outPath}, &out, &errBuf)
	if rc != ExitOK {
		t.Fatalf("report rc=%d stderr=%s", rc, errBuf.String())
	}
	written, err := h.ReadFile(outPath)
	if err != nil {
		t.Fatalf("report file not written: %v", err)
	}
	body := string(written)
	for _, leaked := range []string{"guest-win11", "11111111-2222-3333-4444-555555555555", "Licensed", "198.51.100.50", "test-node01", "exampleuser"} {
		if strings.Contains(body, leaked) {
			t.Errorf("report leaked %q:\n%s", leaked, body)
		}
	}
	if !strings.Contains(body, "0000:03:00.0") || !strings.Contains(body, "RTX6000Ada-12Q") {
		t.Errorf("report missing expected diagnostics:\n%s", body)
	}
}

func TestUninstallUX15ActiveVMAndAtomicRestore(t *testing.T) {
	t.Run("UX15-stop-dm-without-unload", func(t *testing.T) {
		h := newHealthyTwoGPUHost()
		var out, errBuf bytes.Buffer
		rc := RunUninstallArgs(context.Background(), h, []string{"--stop-display-manager"}, &out, &errBuf)
		if rc != ExitUsage {
			t.Fatalf("UX15: expected exit 2, got %d (stderr=%s)", rc, errBuf.String())
		}
		if !strings.Contains(errBuf.String(), "--unload") {
			t.Errorf("UX15: expected message naming --unload, got %q", errBuf.String())
		}
	})

	t.Run("unload-refuses-active-vm", func(t *testing.T) {
		h := newHealthyTwoGPUHost()
		// Simulate running QEMU process holding VF 0000:03:00.4.
		h.AddFile("/proc/4242/cmdline", "qemu-system-x86_64\x00-device\x00vfio-pci,host=0000:03:00.4\x00")
		var out, errBuf bytes.Buffer
		rc := RunUninstallArgs(context.Background(), h, []string{"--unload"}, &out, &errBuf)
		if rc != ExitRefused {
			t.Fatalf("expected refusal (3) when running VM holds VF, got %d (stderr=%s)", rc, errBuf.String())
		}
	})

	t.Run("full-atomic-restore-and-preserve", func(t *testing.T) {
		h := newHealthyTwoGPUHost()
		h.LookPaths["dkms"] = "/usr/sbin/dkms"
		h.LookPaths["qm"] = "/usr/sbin/qm"

		// Stock nvidia.ko backup.
		stockKO := "original-stock-nvidia-ko"
		h.AddFile(filepath.Join(config.StockDir, h.Kernel, "nvidia.ko"), stockKO)

		// R580-style patched plugin copy + symlink.
		stockPlugin := "/usr/lib/x86_64-linux-gnu/libnvidia-vgpu.so.620.70.04"
		copyPlugin := stockPlugin + ".geforce-sriov"
		linkPlugin := "/usr/lib/x86_64-linux-gnu/libnvidia-vgpu.so"
		h.AddFile(stockPlugin, "stock-plugin")
		h.AddFile(copyPlugin, "patched-plugin")
		h.AddSymlink(linkPlugin, "libnvidia-vgpu.so.620.70.04.geforce-sriov")

		// Systemd unit, drop-in, kernel hook, manifest files (1 unchanged, 1 user-modified).
		h.AddFile("/etc/systemd/system/geforce-sriov-activate.service", "[Unit]\n")
		h.AddFile("/etc/systemd/system/nvidia-vgpud.service.d/geforce-sriov.conf", "[Service]\n")
		h.AddFile(driver.PostinstHookPath, "#!/bin/sh\n")
		h.AddFile("/usr/local/lib/geforce-sriov/libgeforce_sriov.so", "unchanged-hook")
		h.AddFile("/etc/geforce-sriov/custom.conf", "user-edited-content")

		var m config.Manifest
		m.Set("/usr/local/lib/geforce-sriov/libgeforce_sriov.so", shaHex("unchanged-hook"))
		m.Set("/etc/geforce-sriov/custom.conf", shaHex("original-before-edit"))
		h.AddFileBytes(config.InstalledFilesPath, config.FormatManifest(m), 0o644)

		// Preserved directories.
		h.AddFile(filepath.Join(config.VMBackupsDir, "proxmox-101.conf"), "backup")
		h.AddFile(filepath.Join(config.StateDir, "nvidia", "LICENSE"), "license")
		h.AddFile(filepath.Join(config.InputsDir, "index"), "kept")

		var calls []string
		h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			calls = append(calls, name+" "+strings.Join(args, " "))
			if name == "qm" && len(args) > 0 && args[0] == "list" {
				return sys.ExecResult{Stdout: "VMID NAME STATUS\n"}, nil
			}
			return sys.ExecResult{ExitCode: 0}, nil
		}

		var out, errBuf bytes.Buffer
		rc := RunUninstallArgs(context.Background(), h, []string{"--unload"}, &out, &errBuf)
		if rc != ExitOK {
			t.Fatalf("uninstall rc=%d stdout=%s stderr=%s", rc, out.String(), errBuf.String())
		}

		// Stock nvidia.ko restored atomically.
		gotKO, err := h.ReadFile("/lib/modules/" + h.Kernel + "/updates/dkms/nvidia.ko")
		if err != nil || string(gotKO) != stockKO {
			t.Fatalf("expected stock nvidia.ko restored, got %q err=%v", string(gotKO), err)
		}
		// Plugin symlink restored and .geforce-sriov removed.
		if target, err := h.Readlink(linkPlugin); err != nil || target != "libnvidia-vgpu.so.620.70.04" {
			t.Errorf("plugin symlink not restored: target=%q err=%v", target, err)
		}
		if pathExists(h, copyPlugin) {
			t.Errorf(".geforce-sriov plugin copy should be deleted")
		}
		// Modprobe, systemd unit, drop-in, kernel hook removed.
		for _, gone := range []string{
			driver.ModprobeNvidiaPath,
			driver.ModprobeRegistryPath,
			driver.ModprobeAutoloadPath,
			"/etc/systemd/system/geforce-sriov-activate.service",
			"/etc/systemd/system/nvidia-vgpud.service.d/geforce-sriov.conf",
			driver.PostinstHookPath,
			"/usr/local/lib/geforce-sriov/libgeforce_sriov.so",
		} {
			if pathExists(h, gone) {
				t.Errorf("expected %s to be removed", gone)
			}
		}
		// User-modified manifest file preserved.
		if !pathExists(h, "/etc/geforce-sriov/custom.conf") {
			t.Errorf("user-modified file should be preserved")
		}
		// Preserved state directories untouched.
		for _, kept := range []string{
			filepath.Join(config.VMBackupsDir, "proxmox-101.conf"),
			filepath.Join(config.StateDir, "nvidia", "LICENSE"),
			filepath.Join(config.InputsDir, "index"),
		} {
			if !pathExists(h, kept) {
				t.Errorf("expected preserved path %s to remain intact", kept)
			}
		}
		// Key external commands invoked; sriov-manage -d and modprobe -r geforce_sriov
		// must NEVER run while active VFs exist!
		allCalls := strings.Join(calls, "\n")
		for _, forbidden := range []string{
			"sriov-manage -d",
			"modprobe -r geforce_sriov",
		} {
			if strings.Contains(allCalls, forbidden) {
				t.Errorf("command %q MUST NOT run while VFs are active; calls:\n%s", forbidden, allCalls)
			}
		}
		if !strings.Contains(errBuf.String(), "active SR-IOV VFs") || !strings.Contains(errBuf.String(), "reboot") {
			t.Errorf("expected active VF / reboot warning on stderr, got: %q", errBuf.String())
		}
		for _, wantCall := range []string{
			"dkms remove geforce-sriov/" + devices.Version + " --all",
			"depmod -a",
			"ldconfig",
			"systemctl daemon-reload",
		} {
			if !strings.Contains(allCalls, wantCall) {
				t.Errorf("expected command %q to run; calls:\n%s", wantCall, allCalls)
			}
		}
		if !strings.Contains(out.String(), "sudo rm -r") {
			t.Errorf("expected explicit rm -r hint in output:\n%s", out.String())
		}
	})
}

func TestIsVGPUDaemonHealthy_OneshotNvidiaVgpud(t *testing.T) {
	ctx := context.Background()

	t.Run("oneshot_succeeded_since_boot", func(t *testing.T) {
		h := sys.NewFakeHost()
		h.Dirs["/run/systemd/system"] = 0o755
		h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			if name == "systemctl" && len(args) > 0 && args[0] == "show" {
				return sys.ExecResult{Stdout: "Type=oneshot\nResult=success\nExecMainStartTimestampMonotonic=3776430507\nExecMainStatus=0\nActiveState=inactive\nSubState=dead\n"}, nil
			}
			return sys.ExecResult{ExitCode: 3}, nil
		}
		if vgpudActive, _ := activate.CheckVGPUDaemons(ctx, h); !vgpudActive {
			t.Fatalf("expected completed oneshot nvidia-vgpud.service to be healthy")
		}
	})

	t.Run("oneshot_never_ran_since_boot", func(t *testing.T) {
		h := sys.NewFakeHost()
		h.Dirs["/run/systemd/system"] = 0o755
		h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			if name == "systemctl" && len(args) > 0 && args[0] == "show" {
				return sys.ExecResult{Stdout: "Type=oneshot\nResult=success\nExecMainStartTimestampMonotonic=0\nExecMainStatus=0\nActiveState=inactive\nSubState=dead\n"}, nil
			}
			return sys.ExecResult{ExitCode: 3}, nil
		}
		if vgpudActive, _ := activate.CheckVGPUDaemons(ctx, h); vgpudActive {
			t.Fatalf("expected never-run oneshot nvidia-vgpud.service to be unhealthy")
		}
	})

	t.Run("oneshot_failed", func(t *testing.T) {
		h := sys.NewFakeHost()
		h.Dirs["/run/systemd/system"] = 0o755
		h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			if name == "systemctl" && len(args) > 0 && args[0] == "show" {
				return sys.ExecResult{Stdout: "Type=oneshot\nResult=exit-code\nExecMainStartTimestampMonotonic=12345\nExecMainStatus=1\nActiveState=failed\nSubState=failed\n"}, nil
			}
			return sys.ExecResult{ExitCode: 3}, nil
		}
		if vgpudActive, _ := activate.CheckVGPUDaemons(ctx, h); vgpudActive {
			t.Fatalf("expected failed oneshot nvidia-vgpud.service to be unhealthy")
		}
	})
}

func TestCheck_SchedulerHostUseGuards(t *testing.T) {
	ctx := context.Background()

	// 1. D177: Boot display GPU (03:00.0) with configured equal-share -> FAIL (not ready).
	t.Run("boot_display_configured_equal_share_fails", func(t *testing.T) {
		h := newHealthyTwoGPUHost()
		h.AddFile("/sys/bus/pci/devices/0000:03:00.0/boot_vga", "1\n")
		h.AddFile(config.DefaultConfigPath,
			"bdfs=0000:03:00.0,0000:04:00.0\n"+
				"vfs.0000:03:00.0=2\nvfs.0000:04:00.0=2\n"+
				"host_display=desktop\n"+
				"scheduler.0000:03:00.0=equal-share\n")
		res := EvaluateCheck(ctx, h, CheckOptions{})
		if res.Ready || res.ExitCode != ExitFail {
			t.Fatalf("expected FAIL for boot display equal-share, got ready=%v rc=%d items=%+v", res.Ready, res.ExitCode, res.Items)
		}
		foundFail := false
		for _, it := range res.Items {
			if !it.OK && !it.Warn && it.Subject == "0000:03:00.0" && strings.Contains(it.Detail, "boot display GPU has configured equal-share") {
				foundFail = true
			}
		}
		if !foundFail {
			t.Fatalf("missing D177 boot display FAIL item: %+v", res.Items)
		}
	})

	// 2. D177 active scheduler detection via nvidia-smi even when config says best-effort.
	t.Run("boot_display_active_fixed_share_fails", func(t *testing.T) {
		h := newHealthyTwoGPUHost()
		h.AddFile("/sys/bus/pci/devices/0000:03:00.0/boot_vga", "1\n")
		h.AddFile(config.DefaultConfigPath,
			"bdfs=0000:03:00.0,0000:04:00.0\n"+
				"vfs.0000:03:00.0=2\nvfs.0000:04:00.0=2\n"+
				"host_display=console\n")
		h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			if name == "nvidia-smi" && strings.Contains(strings.Join(args, " "), "0000:03:00.0") {
				return sys.ExecResult{Stdout: "Scheduler Policy : Fixed Share\n"}, nil
			}
			return sys.ExecResult{}, nil
		}
		res := EvaluateCheck(ctx, h, CheckOptions{})
		if res.Ready || res.ExitCode != ExitFail {
			t.Fatalf("expected FAIL for active fixed-share on boot display GPU, got ready=%v rc=%d", res.Ready, res.ExitCode)
		}
		foundFail := false
		for _, it := range res.Items {
			if !it.OK && !it.Warn && it.Subject == "0000:03:00.0" && strings.Contains(it.Detail, "boot display GPU has active fixed-share") {
				foundFail = true
			}
		}
		if !foundFail {
			t.Fatalf("missing active D177 FAIL item: %+v", res.Items)
		}
	})

	// 3. D182: Host CUDA GPU with equal-share emits WARN (does not fail readiness).
	t.Run("host_cuda_equal_share_warns", func(t *testing.T) {
		h := newHealthyTwoGPUHost()
		h.AddFile(config.DefaultConfigPath,
			"bdfs=0000:03:00.0,0000:04:00.0\n"+
				"vfs.0000:03:00.0=2\nvfs.0000:04:00.0=2\n"+
				"host_cuda=on\n"+
				"scheduler.0000:04:00.0=equal-share\n")
		res := EvaluateCheck(ctx, h, CheckOptions{})
		if !res.Ready || res.ExitCode != ExitOK {
			t.Fatalf("expected READY with WARN for host CUDA equal-share, got ready=%v rc=%d items=%+v", res.Ready, res.ExitCode, res.Items)
		}
		foundWarn := false
		for _, it := range res.Items {
			if !it.OK && it.Warn && it.Subject == "0000:04:00.0" && strings.Contains(it.Detail, "host CUDA GPU has configured equal-share") {
				foundWarn = true
			}
		}
		if !foundWarn {
			t.Fatalf("missing D182 host CUDA WARN item: %+v", res.Items)
		}
	})

	// 4. Per-card scoping: non-boot GPU (04:00.0) with equal-share when host_display=desktop & host_cuda=off
	// must NOT warn or fail!
	t.Run("non_boot_gpu_equal_share_under_display_only_no_warn", func(t *testing.T) {
		h := newHealthyTwoGPUHost()
		h.AddFile("/sys/bus/pci/devices/0000:03:00.0/boot_vga", "1\n")
		h.AddFile(config.DefaultConfigPath,
			"bdfs=0000:03:00.0,0000:04:00.0\n"+
				"vfs.0000:03:00.0=2\nvfs.0000:04:00.0=2\n"+
				"host_display=desktop\n"+
				"host_cuda=off\n"+
				"scheduler.0000:04:00.0=equal-share\n")
		res := EvaluateCheck(ctx, h, CheckOptions{})
		if !res.Ready || res.ExitCode != ExitOK {
			t.Fatalf("expected READY for non-boot GPU equal-share with host_display=desktop, got ready=%v rc=%d items=%+v", res.Ready, res.ExitCode, res.Items)
		}
		for _, it := range res.Items {
			if !it.OK && it.Subject == "0000:04:00.0" {
				t.Fatalf("unexpected false-positive warning/failure on non-boot GPU 0000:04:00.0: %+v", it)
			}
		}
	})
}

func makeTestPCIACSConfig(capOff int, acsCtl uint16) []byte {
	cfg := make([]byte, 0x200)
	if capOff != 0x100 {
		hdr := uint32(0x0001) | (1 << 16) | (uint32(capOff&0xffc) << 20)
		cfg[0x100] = byte(hdr)
		cfg[0x101] = byte(hdr >> 8)
		cfg[0x102] = byte(hdr >> 16)
		cfg[0x103] = byte(hdr >> 24)
	}
	cfg[capOff] = 0x0d
	cfg[capOff+1] = 0x00
	cfg[capOff+2] = 0x01
	cfg[capOff+6] = byte(acsCtl & 0xff)
	cfg[capOff+7] = byte(acsCtl >> 8)
	return cfg
}

func TestCheckAndStatusP2PPrerequisites(t *testing.T) {
	ctx := context.Background()

	// 1. ReBAR disabled + ACS enabled on upstream root port -> WARN items in check.
	h := newHealthyTwoGPUHost()
	h.AddFile(config.DefaultConfigPath,
		"bdfs=0000:03:00.0,0000:04:00.0\n"+
			"vfs.0000:03:00.0=2\nvfs.0000:04:00.0=2\n"+
			"p2p=cross\n")
	// Add upstream root port with ACS enabled and 256 MiB BAR1 on 03:00.0.
	bridge03 := "/sys/devices/pci0000:00/0000:00:02.0"
	dev03 := bridge03 + "/0000:03:00.0"
	h.AddFileBytes(bridge03+"/config", makeTestPCIACSConfig(0x110, 0x001c), 0o444)
	h.AddFile(dev03+"/vendor", "0x10de\n")
	h.AddFile(dev03+"/device", "0x2783\n")
	h.AddFile(dev03+"/class", "0x030000\n")
	h.AddFile(dev03+"/sriov_totalvfs", "4\n")
	h.AddFile(dev03+"/sriov_numvfs", "2\n")
	h.AddFile(dev03+"/resource",
		"0x00000000f6000000 0x00000000f6ffffff 0x0000000000040200\n"+
			"0x00000000e0000000 0x00000000efffffff 0x000000000014220c\n")
	h.AddSymlink("/sys/bus/pci/devices/0000:03:00.0", dev03)

	res := EvaluateCheck(ctx, h, CheckOptions{})
	var sawReBAR, sawACSWarn bool
	for _, it := range res.Items {
		if !it.OK && it.Warn && it.Subject == "p2p-rebar" && strings.Contains(it.Detail, "BAR1 256 MiB") {
			sawReBAR = true
		}
		if it.Subject == "p2p-acs" {
			sawACSWarn = true
		}
	}
	if !sawReBAR {
		t.Fatalf("expected p2p-rebar warning, got items=%+v", res.Items)
	}
	if sawACSWarn {
		t.Fatalf("did not expect noisy [WARN] p2p-acs item (Type-2 BAR1 P2P works with ACS enabled): items=%+v", res.Items)
	}

	// 2. status --verbose shows P2P mode and calm informational ACS note.
	var out, errOut bytes.Buffer
	rc := RunStatus(ctx, h, StatusOptions{Verbose: true}, &out, &errOut)
	if rc != ExitOK {
		t.Fatalf("RunStatus verbose rc=%d err=%s", rc, errOut.String())
	}
	for _, want := range []string{
		"P2P=cross",
		"P2P: mode=cross",
		"Type-2 BAR1 P2P works via the root complex with ACS enabled; disabling ACS in BIOS is optional for direct switch routing.",
	} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("expected %q in verbose status:\n%s", want, out.String())
		}
	}

	// 3. When 2 GPUs have 16 GiB BAR1 and ACSCtl=0, check reports [OK  ] p2p.
	h.AddFileBytes(bridge03+"/config", makeTestPCIACSConfig(0x110, 0x0000), 0o444)
	h.AddFile(dev03+"/resource",
		"0x00000000f6000000 0x00000000f6ffffff 0x0000000000040200\n"+
			"0x0000003800000000 0x0000003bffffffff 0x000000000014220c\n")
	resOK := EvaluateCheck(ctx, h, CheckOptions{})
	sawOK := false
	for _, it := range resOK.Items {
		if it.OK && it.Subject == "p2p" && strings.Contains(it.Detail, "mode=cross") {
			sawOK = true
		}
	}
	if !sawOK {
		t.Fatalf("expected OK p2p item when ReBAR>=1GiB and ACS=0, got items=%+v", resOK.Items)
	}
}

func TestUninstallRevertsActiveLibCUDAP2PBackup(t *testing.T) {
	h := sys.NewFakeHost()
	h.Kernel = "7.0.14-16-pve"

	origBytes := []byte("ORIG-STOCK-LIBCUDA-CONTENT-BYTES")
	patchedBytes := []byte("PATCHED-LIBCUDA-CONTENT-BYTES!!!")
	libPath := "/usr/lib/x86_64-linux-gnu/libcuda.so.620.70.04"
	backupFile := "/var/lib/geforce-sriov/libcuda-p2p-backup.orig"
	h.AddFileBytes(libPath, patchedBytes, 0o755)
	h.AddFileBytes(backupFile, origBytes, 0o644)

	origSHA, _ := sys.FileSHA256(h, backupFile)
	patchedSHA, _ := sys.FileSHA256(h, libPath)
	h.AddFile(config.LibCUDAP2PBackupPath,
		fmt.Sprintf("target=%s\nbackup_file=%s\nfile_offset=0x0\norig_byte=0x4f\norig_sha256=%s\npatched_sha256=%s\n",
			libPath, backupFile, origSHA, patchedSHA))

	var out, errOut bytes.Buffer
	rc := RunUninstall(context.Background(), h, UninstallOptions{}, &out, &errOut)
	if rc != ExitOK {
		t.Fatalf("RunUninstall rc=%d out=%s err=%s", rc, out.String(), errOut.String())
	}
	gotBytes, err := h.ReadFile(libPath)
	if err != nil || !bytes.Equal(gotBytes, origBytes) {
		t.Fatalf("expected uninstall to restore original libcuda bytes, got %q (err=%v)", string(gotBytes), err)
	}
	if driver.HasActiveLibCUDACrossP2PBackup(h, "") {
		t.Fatalf("expected libcuda-p2p-backup removed after uninstall")
	}
}

func makeMinimalModinfoELF(t *testing.T, driverVer string) []byte {
	t.Helper()
	modinfo := []byte(fmt.Sprintf("version=%s\x00license=NVIDIA\x00", driverVer))
	shstrtab := []byte("\x00.modinfo\x00.shstrtab\x00")

	const ehdrSize = 64
	const shdrSize = 64
	const numShdrs = 3

	modinfoOff := uint64(ehdrSize)
	shstrOff := modinfoOff + uint64(len(modinfo))
	shoff := (shstrOff + uint64(len(shstrtab)) + 7) &^ 7

	buf := make([]byte, shoff+uint64(numShdrs*shdrSize))
	put16 := func(off int, v uint16) { buf[off], buf[off+1] = byte(v), byte(v>>8) }
	put32 := func(off int, v uint32) {
		buf[off], buf[off+1], buf[off+2], buf[off+3] = byte(v), byte(v>>8), byte(v>>16), byte(v>>24)
	}
	put64 := func(off int, v uint64) {
		for i := 0; i < 8; i++ {
			buf[off+i] = byte(v >> (8 * i))
		}
	}
	copy(buf[0:4], "\x7fELF")
	buf[4] = 2    // ELFCLASS64
	buf[5] = 1    // ELFDATA2LSB
	buf[6] = 1    // EV_CURRENT
	put16(16, 1)  // ET_REL
	put16(18, 62) // EM_X86_64
	put32(20, 1)
	put64(40, shoff)
	put16(52, ehdrSize)
	put16(58, shdrSize)
	put16(60, numShdrs)
	put16(62, 2) // .shstrtab

	copy(buf[modinfoOff:], modinfo)
	copy(buf[shstrOff:], shstrtab)

	// Section 1: .modinfo (SHT_PROGBITS=1, SHF_ALLOC=2)
	b1 := int(shoff) + shdrSize
	put32(b1+0, 1)
	put32(b1+4, 1)
	put64(b1+8, 2)
	put64(b1+24, modinfoOff)
	put64(b1+32, uint64(len(modinfo)))
	put64(b1+48, 1)

	// Section 2: .shstrtab (SHT_STRTAB=3)
	b2 := int(shoff) + 2*shdrSize
	put32(b2+0, 10)
	put32(b2+4, 3)
	put64(b2+24, shstrOff)
	put64(b2+32, uint64(len(shstrtab)))
	put64(b2+48, 1)

	return buf
}

// TestUninstallStockRestore_VersionedAndMismatchedLegacy detects regressions
// where uninstall restores the wrong driver branch's stock nvidia.ko after an
// in-place branch switch or ignores versioned stock/<kernel>/<driverVer>/nvidia.ko.
func TestUninstallStockRestore_VersionedAndMismatchedLegacy(t *testing.T) {
	t.Run("restores-active-versioned-backup-over-older-branch", func(t *testing.T) {
		h := newHealthyTwoGPUHost()
		// Switch active build record to 580.159.01 while both 620 and 580 backups exist.
		h.AddFile("/sys/module/nvidia/version", "580.159.01\n")
		h.AddFile(config.DriverBuildPath, "kernel="+h.Kernel+"\ndriver_version=580.159.01\n")
		h.AddFile(config.DriverBuildPathForKernel(h.Kernel), "kernel="+h.Kernel+"\ndriver_version=580.159.01\n")

		stock620 := "stock-620-bytes"
		stock580 := "stock-580-bytes"
		h.AddFile(filepath.Join(config.StockDir, h.Kernel, "620.70.04", "nvidia.ko"), stock620)
		h.AddFile(filepath.Join(config.StockDir, h.Kernel, "580.159.01", "nvidia.ko"), stock580)
		// Deliberately leave no symlink (or stale symlink) to verify exact version lookup wins.
		h.AddSymlink(filepath.Join(config.StockDir, h.Kernel, "nvidia.ko"), "620.70.04/nvidia.ko")

		var out, errBuf bytes.Buffer
		rc := RunUninstall(context.Background(), h, UninstallOptions{}, &out, &errBuf)
		if rc != ExitOK {
			t.Fatalf("uninstall rc=%d out=%s err=%s", rc, out.String(), errBuf.String())
		}
		gotKO, err := h.ReadFile("/lib/modules/" + h.Kernel + "/updates/dkms/nvidia.ko")
		if err != nil || string(gotKO) != stock580 {
			t.Fatalf("expected 580 stock backup restored, got %q (err=%v)", string(gotKO), err)
		}
		if pathExists(h, filepath.Join(config.StockDir, h.Kernel)) {
			t.Fatalf("expected stock/<kernel> dir cleaned up after restore")
		}
	})

	t.Run("refuses-mismatched-legacy-elf-backup", func(t *testing.T) {
		h := newHealthyTwoGPUHost()
		h.AddFile("/sys/module/nvidia/version", "580.159.01\n")
		h.AddFile(config.DriverBuildPath, "kernel="+h.Kernel+"\ndriver_version=580.159.01\n")
		h.AddFile(config.DriverBuildPathForKernel(h.Kernel), "kernel="+h.Kernel+"\ndriver_version=580.159.01\n")

		installed580 := "installed-580-patched-ko"
		modPath := "/lib/modules/" + h.Kernel + "/updates/dkms/nvidia.ko"
		h.AddFile(modPath, installed580)

		// Legacy regular file holds a 620.70.04 ELF module.
		legacy620ELF := makeMinimalModinfoELF(t, "620.70.04")
		h.AddFileBytes(filepath.Join(config.StockDir, h.Kernel, "nvidia.ko"), legacy620ELF, 0o644)

		var out, errBuf bytes.Buffer
		rc := RunUninstall(context.Background(), h, UninstallOptions{}, &out, &errBuf)
		if rc != ExitOK {
			t.Fatalf("uninstall rc=%d out=%s err=%s", rc, out.String(), errBuf.String())
		}
		// Must NOT overwrite 580.159.01 nvidia.ko with 620.70.04 bytes!
		gotKO, err := h.ReadFile(modPath)
		if err != nil || string(gotKO) != installed580 {
			t.Fatalf("uninstall overwrote 580.159.01 nvidia.ko with mismatched 620 backup: got %q", string(gotKO))
		}
		if !strings.Contains(errBuf.String(), "620.70.04") || !strings.Contains(errBuf.String(), "580.159.01") {
			t.Fatalf("expected mismatch warning naming 620.70.04 and 580.159.01, got stderr=%q", errBuf.String())
		}
	})
}

// TestUninstall_RecordedProxmoxISOAndRecordCleanup detects the regression where
// uninstall only deleted DefaultGuestISOPath (/var/lib/geforce-sriov/guest-tools.iso)
// and left behind the Proxmox ISO recorded in guest-tools.rec as well as
// guest-tools.rec itself, while ensuring an ISO still referenced by a VM config
// is never deleted underneath that VM.
func TestUninstall_RecordedProxmoxISOAndRecordCleanup(t *testing.T) {
	const pveISOPath = "/var/lib/vz/template/iso/geforce-sriov-guest-tools.iso"
	const pveVolID = "local:iso/geforce-sriov-guest-tools.iso"

	t.Run("removes_recorded_proxmox_iso_and_record_after_clean_eject", func(t *testing.T) {
		h := newHealthyTwoGPUHost()
		h.LookPaths["qm"] = "/usr/sbin/qm"
		h.AddFile(pveISOPath, "FAKE-PROXMOX-GUEST-TOOLS-ISO")
		h.AddFile(vm.GuestToolsRecordFile, pveVolID+"\t"+pveISOPath+"\n")
		h.AddFile("/etc/pve/qemu-server/201.conf", "name: win11\nide2: "+pveVolID+",media=cdrom\n")

		h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			if name == "qm" && len(args) > 0 {
				switch args[0] {
				case "list":
					return sys.ExecResult{Stdout: "VMID NAME STATUS MEM BOOT PID\n201 win11 stopped 8192 64 0\n"}, nil
				case "status":
					return sys.ExecResult{Stdout: "status: stopped\n"}, nil
				case "set":
					// Simulate successful `qm set 201 --ide2 none,media=cdrom`.
					h.AddFile("/etc/pve/qemu-server/201.conf", "name: win11\nide2: none,media=cdrom\n")
					return sys.ExecResult{ExitCode: 0}, nil
				}
			}
			return sys.ExecResult{ExitCode: 0}, nil
		}

		var out, errBuf bytes.Buffer
		rc := RunUninstall(context.Background(), h, UninstallOptions{}, &out, &errBuf)
		if rc != ExitOK {
			t.Fatalf("uninstall rc=%d stdout=%s stderr=%s", rc, out.String(), errBuf.String())
		}
		if pathExists(h, pveISOPath) {
			t.Fatalf("uninstall left recorded Proxmox ISO behind at %s", pveISOPath)
		}
		if pathExists(h, vm.GuestToolsRecordFile) {
			t.Fatalf("uninstall left %s behind", vm.GuestToolsRecordFile)
		}
		if !strings.Contains(out.String(), "Ejected guest-tools ISO from 1 VM(s).") {
			t.Fatalf("expected eject confirmation in stdout, got:\n%s", out.String())
		}
	})

	t.Run("skips_removing_proxmox_iso_still_referenced_by_vm_config", func(t *testing.T) {
		h := newHealthyTwoGPUHost()
		h.LookPaths["qm"] = "/usr/sbin/qm"
		h.AddFile(pveISOPath, "FAKE-PROXMOX-GUEST-TOOLS-ISO")
		h.AddFile(vm.GuestToolsRecordFile, pveVolID+"\t"+pveISOPath+"\n")
		h.AddFile("/etc/pve/qemu-server/210.conf", "name: locked-vm\nide2: "+pveVolID+",media=cdrom\n")

		h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			if name == "qm" && len(args) > 0 {
				switch args[0] {
				case "list":
					return sys.ExecResult{Stdout: "VMID NAME STATUS MEM BOOT PID\n210 locked-vm running 8192 64 1234\n"}, nil
				case "status":
					return sys.ExecResult{Stdout: "status: running\n"}, nil
				case "set":
					// Simulate VM config lock preventing ISO eject.
					return sys.ExecResult{ExitCode: 1, Stderr: "VM is locked (backup)\n"}, nil
				}
			}
			return sys.ExecResult{ExitCode: 0}, nil
		}

		var out, errBuf bytes.Buffer
		rc := RunUninstall(context.Background(), h, UninstallOptions{}, &out, &errBuf)
		if rc != ExitOK {
			t.Fatalf("uninstall rc=%d stdout=%s stderr=%s", rc, out.String(), errBuf.String())
		}
		if !pathExists(h, pveISOPath) {
			t.Fatalf("uninstall deleted %s even though VM 210 still references it", pveISOPath)
		}
		if !pathExists(h, vm.GuestToolsRecordFile) {
			t.Fatalf("uninstall prematurely removed %s while referenced ISO %s was kept", vm.GuestToolsRecordFile, pveISOPath)
		}
		if !strings.Contains(errBuf.String(), pveISOPath) || !strings.Contains(errBuf.String(), "210") {
			t.Fatalf("expected warning naming %s and VM 210, got stderr=%q", pveISOPath, errBuf.String())
		}
	})

	t.Run("dry_run_reports_recorded_iso_and_record_without_deleting", func(t *testing.T) {
		h := newHealthyTwoGPUHost()
		h.AddFile(pveISOPath, "FAKE-PROXMOX-GUEST-TOOLS-ISO")
		h.AddFile(vm.GuestToolsRecordFile, pveVolID+"\t"+pveISOPath+"\n")

		var out, errBuf bytes.Buffer
		rc := RunUninstall(context.Background(), h, UninstallOptions{DryRun: true}, &out, &errBuf)
		if rc != ExitOK {
			t.Fatalf("uninstall --dry-run rc=%d stderr=%s", rc, errBuf.String())
		}
		if !pathExists(h, pveISOPath) || !pathExists(h, vm.GuestToolsRecordFile) {
			t.Fatalf("dry-run must not delete %s or %s", pveISOPath, vm.GuestToolsRecordFile)
		}
		if !strings.Contains(out.String(), pveISOPath) || !strings.Contains(out.String(), vm.GuestToolsRecordFile) {
			t.Fatalf("dry-run output should mention %s and %s, got:\n%s", pveISOPath, vm.GuestToolsRecordFile, out.String())
		}
	})
}

func TestCheckUVMDisableHMM(t *testing.T) {
	ctx := context.Background()

	t.Run("skipped_when_nvidia_uvm_not_loaded", func(t *testing.T) {
		h := newHealthyTwoGPUHost()
		res := EvaluateCheck(ctx, h, CheckOptions{})
		if !res.Ready || res.ExitCode != ExitOK {
			t.Fatalf("expected READY (0), got ready=%v rc=%d", res.Ready, res.ExitCode)
		}
		for _, it := range res.Items {
			if it.Subject == "nvidia-uvm" {
				t.Fatalf("expected nvidia-uvm check skipped when module not loaded, got %+v", it)
			}
		}
	})

	t.Run("ok_when_uvm_disable_hmm_Y", func(t *testing.T) {
		h := newHealthyTwoGPUHost()
		h.AddFile("/sys/module/nvidia_uvm/parameters/uvm_disable_hmm", "Y\n")

		var out, errBuf bytes.Buffer
		rc := RunCheckArgs(ctx, h, nil, &out, &errBuf)
		if rc != ExitOK {
			t.Fatalf("expected ExitOK (0), got %d:\n%s", rc, out.String())
		}
		if !strings.Contains(out.String(), "[OK  ] nvidia-uvm: uvm_disable_hmm=Y") {
			t.Fatalf("expected [OK  ] nvidia-uvm line, got:\n%s", out.String())
		}
	})

	t.Run("ok_when_uvm_disable_hmm_1", func(t *testing.T) {
		h := newHealthyTwoGPUHost()
		h.AddFile("/sys/module/nvidia_uvm/parameters/uvm_disable_hmm", "1\n")

		res := EvaluateCheck(ctx, h, CheckOptions{})
		if !res.Ready || res.ExitCode != ExitOK {
			t.Fatalf("expected READY (0), got ready=%v rc=%d", res.Ready, res.ExitCode)
		}
		foundOK := false
		for _, it := range res.Items {
			if it.Subject == "nvidia-uvm" && it.OK && !it.Warn && strings.Contains(it.Detail, "uvm_disable_hmm=1") {
				foundOK = true
			}
		}
		if !foundOK {
			t.Fatalf("expected OK nvidia-uvm item for value 1, got %+v", res.Items)
		}
	})

	t.Run("warn_non_blocking_when_uvm_disable_hmm_N", func(t *testing.T) {
		h := newHealthyTwoGPUHost()
		h.AddFile("/sys/module/nvidia_uvm/parameters/uvm_disable_hmm", "N\n")

		var out, errBuf bytes.Buffer
		rc := RunCheckArgs(ctx, h, nil, &out, &errBuf)
		if rc != ExitOK {
			t.Fatalf("expected non-blocking ExitOK (0) on uvm_disable_hmm=N warning, got %d:\n%s", rc, out.String())
		}
		text := out.String()
		if !strings.Contains(text, "[WARN] nvidia-uvm: uvm_disable_hmm=N") {
			t.Fatalf("expected [WARN] nvidia-uvm line, got:\n%s", text)
		}
		if !strings.Contains(text, "uvm_disable_hmm=1") {
			t.Fatalf("expected fix hint naming uvm_disable_hmm=1, got:\n%s", text)
		}
	})
}

func TestUninstallCLIAliasSymlinks(t *testing.T) {
	ctx := context.Background()

	t.Run("removes_geforce_sriov_symlinks_and_preserves_foreign_gs", func(t *testing.T) {
		h := newHealthyTwoGPUHost()
		h.Env["GEFORCE_SRIOV_BINDIR"] = "/opt/custom/bin"
		h.AddFile("/usr/local/bin/geforce-sriov", "cli-binary")
		h.AddSymlink("/usr/local/bin/gs", "geforce-sriov")
		h.AddSymlink("/usr/local/bin/gsriov", "/usr/local/bin/geforce-sriov")
		h.AddSymlink("/opt/custom/bin/gs", "geforce-sriov")
		// Foreign Ghostscript binary at /usr/bin/gs and foreign symlink in custom dir must never be removed.
		h.AddFile("/usr/bin/gs", "ghostscript-binary")
		h.AddSymlink("/opt/custom/bin/gsriov", "/usr/bin/other-tool")

		var out, errBuf bytes.Buffer
		rc := RunUninstallArgs(ctx, h, nil, &out, &errBuf)
		if rc != ExitOK {
			t.Fatalf("uninstall rc=%d stdout=%s stderr=%s", rc, out.String(), errBuf.String())
		}

		for _, gone := range []string{
			"/usr/local/bin/gs",
			"/usr/local/bin/gsriov",
			"/opt/custom/bin/gs",
		} {
			if _, err := h.Lstat(gone); err == nil {
				t.Errorf("expected geforce-sriov alias symlink %s to be removed", gone)
			}
		}
		if got, err := h.ReadFile("/usr/bin/gs"); err != nil || string(got) != "ghostscript-binary" {
			t.Errorf("foreign /usr/bin/gs must be untouched, got %q err=%v", string(got), err)
		}
		if target, err := h.Readlink("/opt/custom/bin/gsriov"); err != nil || target != "/usr/bin/other-tool" {
			t.Errorf("foreign symlink /opt/custom/bin/gsriov must be untouched, got %q err=%v", target, err)
		}
	})

	t.Run("preserves_foreign_regular_gs_in_usr_local_bin_and_dangling_ours_is_removed", func(t *testing.T) {
		h := newHealthyTwoGPUHost()
		// Regular file named gs in /usr/local/bin must NOT be removed.
		h.AddFile("/usr/local/bin/gs", "user-custom-gs-script")
		// Dangling symlink pointing to geforce-sriov IS removed.
		h.AddSymlink("/usr/local/bin/gsriov", "geforce-sriov")
		// Foreign symlink pointing to ghostscript must NOT be removed.
		h.AddSymlink("/usr/bin/gs", "/etc/alternatives/ghostscript")

		var out, errBuf bytes.Buffer
		rc := RunUninstallArgs(ctx, h, nil, &out, &errBuf)
		if rc != ExitOK {
			t.Fatalf("uninstall rc=%d stdout=%s stderr=%s", rc, out.String(), errBuf.String())
		}

		if got, err := h.ReadFile("/usr/local/bin/gs"); err != nil || string(got) != "user-custom-gs-script" {
			t.Errorf("foreign /usr/local/bin/gs must be untouched, got %q err=%v", string(got), err)
		}
		if _, err := h.Lstat("/usr/local/bin/gsriov"); err == nil {
			t.Errorf("dangling geforce-sriov alias symlink /usr/local/bin/gsriov should be removed")
		}
		if target, err := h.Readlink("/usr/bin/gs"); err != nil || target != "/etc/alternatives/ghostscript" {
			t.Errorf("foreign symlink /usr/bin/gs must be untouched, got %q err=%v", target, err)
		}
	})

	t.Run("dry_run_reports_only_geforce_sriov_symlinks_without_removing", func(t *testing.T) {
		h := newHealthyTwoGPUHost()
		h.AddSymlink("/usr/local/bin/gs", "geforce-sriov")
		h.AddSymlink("/usr/local/bin/gsriov", "geforce-sriov")
		h.AddFile("/usr/bin/gs", "ghostscript-binary")

		var out, errBuf bytes.Buffer
		rc := RunUninstallArgs(ctx, h, []string{"--dry-run"}, &out, &errBuf)
		if rc != ExitOK {
			t.Fatalf("uninstall --dry-run rc=%d stderr=%s", rc, errBuf.String())
		}
		text := out.String()
		if !strings.Contains(text, "[dry-run] would remove /usr/local/bin/gs\n") {
			t.Errorf("dry-run missing /usr/local/bin/gs:\n%s", text)
		}
		if !strings.Contains(text, "[dry-run] would remove /usr/local/bin/gsriov\n") {
			t.Errorf("dry-run missing /usr/local/bin/gsriov:\n%s", text)
		}
		if strings.Contains(text, "/usr/bin/gs") {
			t.Errorf("dry-run must not propose removing foreign /usr/bin/gs:\n%s", text)
		}
		if _, err := h.Lstat("/usr/local/bin/gs"); err != nil {
			t.Errorf("dry-run must not remove /usr/local/bin/gs")
		}
		if _, err := h.Lstat("/usr/local/bin/gsriov"); err != nil {
			t.Errorf("dry-run must not remove /usr/local/bin/gsriov")
		}
	})
}

func TestStatusV060HeaderBuildRecordAndVerboseGPUDetails(t *testing.T) {
	h := newHealthyTwoGPUHost()
	// Populate v0.6.0 config with MIG on + per-card VF BAR1 + P2P on + LiveMig + DC features.
	h.AddFile(config.DefaultConfigPath, ""+
		"bdfs=0000:03:00.0,0000:04:00.0\n"+
		"vfs=2\n"+
		"p2p=on\n"+
		"vf_bar1=auto\n"+
		"vf_bar1.0000:03:00.0=4g\n"+
		"live_migration=on\n"+
		"dc_unlocks=on\n"+
		"mig=on\n"+
		"type.0000:03:00.0=943\n"+
		"type.0000:04:00.0=1519\n")

	// Populate v0.6.0 BuildRecord fields.
	koBytes := "patched-nvidia-ko-bytes"
	rec := config.BuildRecord{
		Kernel:         h.Kernel,
		DriverVersion:  "620.70.04",
		ModuleSHA256:   shaHex(koBytes),
		AdaSlot:        true,
		AdaPlacement:   true,
		VFCountCfg:     true,
		LiveMigration:  true,
		DCUnlocks:      true,
		BlackwellMIG:   true,
		HetShortfall:   true,
		OpenCScheduler: true,
		P2P:            config.P2POn,
		TypeTableRows:  []string{"type-table-accept", "config-accept"},
		PatchsetSHA256: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
	}
	h.AddFileBytes(config.DriverBuildPath, config.FormatBuildRecord(rec), 0o644)
	h.AddFileBytes(config.DriverBuildPathForKernel(h.Kernel), config.FormatBuildRecord(rec), 0o644)

	// Populate /sys/module/geforce_sriov/parameters/hw_totalvfs, ARI status, and Tensor-FP32 runtime state.
	h.AddFile("/sys/module/geforce_sriov/parameters/hw_totalvfs", "0000:03:00.0=1,0000:04:00.0=1\n")
	h.AddFile("/sys/bus/pci/devices/0000:03:00.0/ari_enabled", "0\n")
	h.AddFile("/sys/bus/pci/devices/0000:04:00.0/ari_enabled", "1\n")
	h.AddFile(tensorFP32StatePath, "0000:03:00.0=active\n")

	// Stub nvidia-smi queries for -m, -ghm, and mig.mode.current.
	h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
		if name != "nvidia-smi" {
			return sys.ExecResult{ExitCode: 0}, nil
		}
		joined := strings.Join(args, " ")
		switch {
		case strings.Contains(joined, "vgpu") && strings.Contains(joined, "-m") && strings.Contains(joined, "0000:03:00.0"):
			return sys.ExecResult{Stdout: "GPU 00000000:03:00.0\n    Live Migration Support : Supported\n"}, nil
		case strings.Contains(joined, "vgpu") && strings.Contains(joined, "-m") && strings.Contains(joined, "0000:04:00.0"):
			return sys.ExecResult{Stdout: "GPU 00000000:04:00.0\n    Live Migration Support : Supported\n"}, nil
		case strings.Contains(joined, "vgpu") && strings.Contains(joined, "-ghm") && strings.Contains(joined, "0000:03:00.0"):
			return sys.ExecResult{Stdout: "GPU 00000000:03:00.0\n    Heterogeneous Mode : Enabled\n"}, nil
		case strings.Contains(joined, "vgpu") && strings.Contains(joined, "-ghm") && strings.Contains(joined, "0000:04:00.0"):
			return sys.ExecResult{Stdout: "GPU 00000000:04:00.0\n    Heterogeneous Mode : Disabled\n"}, nil
		case strings.Contains(joined, "mig.mode.current") && strings.Contains(joined, "0000:04:00.0"):
			return sys.ExecResult{Stdout: "Disabled\n"}, nil
		}
		return sys.ExecResult{ExitCode: 1}, nil
	}

	var out, errBuf bytes.Buffer
	rc := RunStatusArgs(context.Background(), h, "0.6.0", []string{"--verbose"}, &out, &errBuf)
	if rc != ExitOK {
		t.Fatalf("status --verbose rc=%d stderr=%s", rc, errBuf.String())
	}
	vtext := out.String()
	for _, want := range []string{
		"P2P=on, VF-BAR1=custom, LiveMig=on, DC=on, Tensor-FP32=active, MIG=on",
		"vf_count_cfg:      true",
		"live_migration:    true",
		"dc_unlocks:        true",
		"blackwell_mig:     true",
		"het_shortfall:     true",
		"openc_scheduler:   true",
		"sriov_totalvfs: 4 (hw_totalvfs: 1)",
		"ARI: legacy 3-bit",
		"ARI: enabled (8-bit)",
		"VF ReBAR: 4g",
		"VF ReBAR: auto",
		"Tensor-FP32: active (2x FP32-acc enabled)",
		"Tensor-FP32: not applicable (Blackwell)",
		"Live Migration: Supported (config: on)",
		"Mixed-size (-ghm): Enabled",
		"Mixed-size (-ghm): Disabled",
		"GPM v3: not supported on hardware",
		"GPM v3: supported (0-patch CPU-RM)",
		"MIG: not supported (1-GR; use MPS / Green Contexts)",
		"MIG: Disabled (config: on, build: true)",
	} {
		if !strings.Contains(vtext, want) {
			t.Errorf("status --verbose missing %q:\n%s", want, vtext)
		}
	}

	// Verify tensor_fp32=off omits Tensor-FP32=on badge and prints "Tensor-FP32: off" on Ada/Ampere.
	h.AddFile(config.DefaultConfigPath, ""+
		"bdfs=0000:03:00.0,0000:04:00.0\n"+
		"vfs=2\n"+
		"tensor_fp32=off\n"+
		"type.0000:03:00.0=943\n"+
		"type.0000:04:00.0=1519\n")
	out.Reset()
	errBuf.Reset()
	rc = RunStatusArgs(context.Background(), h, "0.6.0", []string{"--verbose"}, &out, &errBuf)
	if rc != ExitOK {
		t.Fatalf("status --verbose (tensor_fp32=off) rc=%d stderr=%s", rc, errBuf.String())
	}
	offText := out.String()
	if strings.Contains(offText, "Tensor-FP32=") {
		t.Errorf("status with tensor_fp32=off must omit Tensor-FP32 badge:\n%s", offText)
	}
	for _, want := range []string{
		"Tensor-FP32: off",
		"Tensor-FP32: not applicable (Blackwell)",
	} {
		if !strings.Contains(offText, want) {
			t.Errorf("status --verbose (tensor_fp32=off) missing %q:\n%s", want, offText)
		}
	}
}

func TestCheckV060Gap4OneGPUP2PAndMixedSizeGHM(t *testing.T) {
	ctx := context.Background()

	t.Run("1-gpu-default-p2p-on-no-spurious-warning", func(t *testing.T) {
		h := newHealthyTwoGPUHost()
		h.AddFile(config.DefaultConfigPath, "bdfs=0000:03:00.0\nvfs=2\np2p=on\ntype.0000:03:00.0=943\n")
		res := EvaluateCheck(ctx, h, CheckOptions{})
		if !res.Ready || res.ExitCode != ExitOK {
			t.Fatalf("expected READY on 1-GPU default p2p=on, got ready=%v rc=%d items=%+v", res.Ready, res.ExitCode, res.Items)
		}
		for _, it := range res.Items {
			if strings.HasPrefix(it.Subject, "p2p") {
				t.Fatalf("unexpected P2P check warning on 1-GPU default p2p=on: %+v", it)
			}
		}
	})

	t.Run("1-gpu-p2p-cross-still-warns", func(t *testing.T) {
		h := newHealthyTwoGPUHost()
		h.AddFile(config.DefaultConfigPath, "bdfs=0000:03:00.0\nvfs=2\np2p=cross\ntype.0000:03:00.0=943\n")
		res := EvaluateCheck(ctx, h, CheckOptions{})
		sawWarn := false
		for _, it := range res.Items {
			if it.Subject == "p2p" && !it.OK && it.Warn {
				sawWarn = true
			}
		}
		if !sawWarn {
			t.Fatalf("expected p2p WARN on 1-GPU p2p=cross, got items=%+v", res.Items)
		}
	})

	t.Run("gap4-1gpu-boot-display-plus-vftypes-refused", func(t *testing.T) {
		h := newHealthyTwoGPUHost()
		h.AddFile("/sys/bus/pci/devices/0000:03:00.0/boot_vga", "1\n")
		h.AddFile(config.DefaultConfigPath,
			"bdfs=0000:03:00.0\nvfs=2\nhost_display=console\nvf_types.0000:03:00.0=943,943\n")
		res := EvaluateCheck(ctx, h, CheckOptions{})
		if res.Ready || res.ExitCode != ExitRefused {
			t.Fatalf("expected ExitRefused (3) for Gap #4 boot display + vf_types, got ready=%v rc=%d items=%+v", res.Ready, res.ExitCode, res.Items)
		}
	})

	t.Run("gap4-2gpu-boot-display-A-vftypes-B-allowed-and-ghm-checked", func(t *testing.T) {
		h := newHealthyTwoGPUHost()
		h.AddFile("/sys/bus/pci/devices/0000:03:00.0/boot_vga", "1\n")
		h.AddFile("/sys/bus/pci/devices/0000:04:00.0/boot_vga", "0\n")
		h.AddFile(config.DefaultConfigPath,
			"bdfs=0000:03:00.0,0000:04:00.0\nvfs=2\nhost_display=console\ntype.0000:03:00.0=943\nvf_types.0000:04:00.0=1519,1519\n")

		// -ghm Enabled -> READY (0).
		h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			if name == "nvidia-smi" && strings.Contains(strings.Join(args, " "), "-ghm") {
				return sys.ExecResult{Stdout: "GPU 00000000:04:00.0\n    Heterogeneous Mode : Enabled\n"}, nil
			}
			return sys.ExecResult{}, nil
		}
		resOK := EvaluateCheck(ctx, h, CheckOptions{})
		if !resOK.Ready || resOK.ExitCode != ExitOK {
			t.Fatalf("expected READY when -ghm is Enabled on non-boot GPU B, got ready=%v rc=%d items=%+v", resOK.Ready, resOK.ExitCode, resOK.Items)
		}

		// -ghm Disabled -> FAIL (1) with -shm 1 fix hint.
		h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			if name == "nvidia-smi" && strings.Contains(strings.Join(args, " "), "-ghm") {
				return sys.ExecResult{Stdout: "GPU 00000000:04:00.0\n    Heterogeneous Mode : Disabled\n"}, nil
			}
			return sys.ExecResult{}, nil
		}
		resFail := EvaluateCheck(ctx, h, CheckOptions{})
		if resFail.Ready || resFail.ExitCode != ExitFail {
			t.Fatalf("expected ExitFail when vf_types configured but -ghm is Disabled, got ready=%v rc=%d items=%+v", resFail.Ready, resFail.ExitCode, resFail.Items)
		}
		found := false
		for _, it := range resFail.Items {
			if !it.OK && !it.Warn && it.Subject == "0000:04:00.0-mixed-size" &&
				it.Fix == "sudo geforce-sriov activate" &&
				!strings.Contains(it.Fix, "-shm 1") {
				found = true
			}
		}
		if !found {
			t.Fatalf("expected mixed-size FAIL item with 'sudo geforce-sriov activate' fix hint, got items=%+v", resFail.Items)
		}
	})
}

func TestUninstallRemovesBooterFirmwareDir(t *testing.T) {
	ctx := context.Background()
	h := newHealthyTwoGPUHost()
	booterBlob := filepath.Join(booter.FirmwareDir, "booter_load_ad102.bin")
	h.AddFile(booterBlob, "BOOTER-BLOB")

	// Dry-run reports removal without deleting.
	var out, errBuf bytes.Buffer
	rc := RunUninstallArgs(ctx, h, []string{"--dry-run"}, &out, &errBuf)
	if rc != ExitOK {
		t.Fatalf("uninstall --dry-run rc=%d stderr=%s", rc, errBuf.String())
	}
	if !strings.Contains(out.String(), "[dry-run] would remove "+booter.FirmwareDir) {
		t.Fatalf("dry-run missing booter firmware removal notice:\n%s", out.String())
	}
	if !pathExists(h, booterBlob) {
		t.Fatalf("dry-run must not remove %s", booterBlob)
	}

	// Real uninstall removes /lib/firmware/geforce-sriov/booter cleanly.
	out.Reset()
	errBuf.Reset()
	rc = RunUninstallArgs(ctx, h, nil, &out, &errBuf)
	if rc != ExitOK {
		t.Fatalf("uninstall rc=%d stderr=%s", rc, errBuf.String())
	}
	if pathExists(h, booter.FirmwareDir) || pathExists(h, booterBlob) {
		t.Fatalf("expected uninstall to remove %s cleanly", booter.FirmwareDir)
	}
}

func TestStage43HeterogeneousQueryFirstAndNoMIGFallback(t *testing.T) {
	ctx := context.Background()

	t.Run("status_verbose_uses_nvidia_smi_q_first_even_when_ghm_prints_no_mig", func(t *testing.T) {
		h := newHealthyTwoGPUHost()
		h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			if name != "nvidia-smi" {
				return sys.ExecResult{ExitCode: 0}, nil
			}
			joined := strings.Join(args, " ")
			switch {
			case strings.Contains(joined, "-ghm"):
				// R620 non-MIG GPU behavior: -ghm prints No MIG-supported devices found.
				return sys.ExecResult{Stdout: "No MIG-supported devices found.\n"}, nil
			case strings.Contains(joined, "-q") && strings.Contains(joined, "0000:03:00.0"):
				return sys.ExecResult{Stdout: "GPU 00000000:03:00.0\n    Heterogeneous Time-Slice Sizes : Supported\n    vGPU Heterogeneous Mode : Enabled\n"}, nil
			case strings.Contains(joined, "-q") && strings.Contains(joined, "0000:04:00.0"):
				return sys.ExecResult{Stdout: "GPU 00000000:04:00.0\n    Heterogeneous Time-Slice Sizes : Not Supported\n    vGPU Heterogeneous Mode : N/A\n"}, nil
			}
			return sys.ExecResult{ExitCode: 1}, nil
		}

		var out, errBuf bytes.Buffer
		rc := RunStatusArgs(ctx, h, "0.6.0", []string{"--verbose"}, &out, &errBuf)
		if rc != ExitOK {
			t.Fatalf("status --verbose rc=%d stderr=%s", rc, errBuf.String())
		}
		text := out.String()
		if !strings.Contains(text, "Mixed-size (-ghm): Enabled") {
			t.Errorf("expected Enabled from nvidia-smi -q for 03:00.0:\n%s", text)
		}
		if !strings.Contains(text, "Mixed-size (-ghm): Not Supported") {
			t.Errorf("expected Not Supported from nvidia-smi -q for 04:00.0:\n%s", text)
		}
		if strings.Contains(text, "No MIG-supported") {
			t.Errorf("bogus -ghm MIG message leaked into status output:\n%s", text)
		}
	})

	t.Run("check_mixed_size_uses_nvidia_smi_q_first_when_ghm_prints_no_mig", func(t *testing.T) {
		h := newHealthyTwoGPUHost()
		h.AddFile("/sys/bus/pci/devices/0000:03:00.0/boot_vga", "1\n")
		h.AddFile("/sys/bus/pci/devices/0000:04:00.0/boot_vga", "0\n")
		h.AddFile(config.DefaultConfigPath,
			"bdfs=0000:03:00.0,0000:04:00.0\nvfs=2\nhost_display=console\ntype.0000:03:00.0=943\nvf_types.0000:04:00.0=1519,1519\n")

		// -q reports Enabled while -ghm prints No MIG-supported devices found -> READY (0).
		h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			if name == "nvidia-smi" {
				joined := strings.Join(args, " ")
				if strings.Contains(joined, "-ghm") {
					return sys.ExecResult{Stdout: "No MIG-supported devices found.\n"}, nil
				}
				if strings.Contains(joined, "-q") {
					return sys.ExecResult{Stdout: "GPU 00000000:04:00.0\n    Heterogeneous Time-Slice Sizes : Supported\n    vGPU Heterogeneous Mode : Enabled\n"}, nil
				}
			}
			return sys.ExecResult{}, nil
		}
		resOK := EvaluateCheck(ctx, h, CheckOptions{})
		if !resOK.Ready || resOK.ExitCode != ExitOK {
			t.Fatalf("expected READY when -q reports Enabled (with broken -ghm), got ready=%v rc=%d items=%+v", resOK.Ready, resOK.ExitCode, resOK.Items)
		}

		// -q reports Disabled while -ghm prints No MIG-supported devices found -> FAIL (1).
		h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			if name == "nvidia-smi" {
				joined := strings.Join(args, " ")
				if strings.Contains(joined, "-ghm") {
					return sys.ExecResult{Stdout: "No MIG-supported devices found.\n"}, nil
				}
				if strings.Contains(joined, "-q") {
					return sys.ExecResult{Stdout: "GPU 00000000:04:00.0\n    Heterogeneous Time-Slice Sizes : Supported\n    vGPU Heterogeneous Mode : Disabled\n"}, nil
				}
			}
			return sys.ExecResult{}, nil
		}
		resFail := EvaluateCheck(ctx, h, CheckOptions{})
		if resFail.Ready || resFail.ExitCode != ExitFail {
			t.Fatalf("expected ExitFail when -q reports Disabled (with broken -ghm), got ready=%v rc=%d items=%+v", resFail.Ready, resFail.ExitCode, resFail.Items)
		}
	})

	t.Run("no_mig_message_ignored_when_q_lacks_fields", func(t *testing.T) {
		h := newHealthyTwoGPUHost()
		pf, _ := devices.ParsePF("0000:04:00.0")
		h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			if name == "nvidia-smi" {
				joined := strings.Join(args, " ")
				if strings.Contains(joined, "-q") {
					return sys.ExecResult{Stdout: "GPU 00000000:04:00.0\n    ECC Mode : Not Supported\n"}, nil
				}
				if strings.Contains(joined, "-ghm") {
					return sys.ExecResult{Stdout: "No MIG-supported devices found.\n"}, nil
				}
			}
			return sys.ExecResult{}, nil
		}
		if val, ok := readLiveHeterogeneousMode(ctx, h, pf); ok || val != "" {
			t.Fatalf("expected (\"\", false) when -q has no heterogeneous fields and -ghm prints No MIG message, got (%q, %v)", val, ok)
		}
	})
}

func TestStatusAndCheck_OneDGPUPlusIGPU_VFTypesWithHostDisplay(t *testing.T) {
	ctx := context.Background()

	// 1-dGPU (boot_vga=0; iGPU is boot VGA) + host_display=console + vf_types MUST be accepted!
	h := newHealthyTwoGPUHost()
	h.AddFile("/sys/bus/pci/devices/0000:03:00.0/boot_vga", "0\n")
	h.AddFile(config.DefaultConfigPath,
		"bdfs=0000:03:00.0\nvfs=2\nhost_display=console\nvf_types.0000:03:00.0=943,943\n")
	h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
		if name == "nvidia-smi" && strings.Contains(strings.Join(args, " "), "-q") {
			return sys.ExecResult{Stdout: "GPU 00000000:03:00.0\n    vGPU Heterogeneous Mode : Enabled\n"}, nil
		}
		return sys.ExecResult{}, nil
	}

	var out, errBuf bytes.Buffer
	if rc := RunStatus(ctx, h, StatusOptions{}, &out, &errBuf); rc != ExitOK {
		t.Fatalf("status on 1-dGPU(boot_vga=0)+iGPU with vf_types+host_display=console failed: rc=%d out=%s err=%s", rc, out.String(), errBuf.String())
	}
	res := EvaluateCheck(ctx, h, CheckOptions{})
	if !res.Ready || res.ExitCode != ExitOK {
		t.Fatalf("check on 1-dGPU(boot_vga=0)+iGPU failed: ready=%v rc=%d items=%+v", res.Ready, res.ExitCode, res.Items)
	}

	// Flip dGPU to boot_vga=1 -> status and check both refuse with ExitRefused!
	h.AddFile("/sys/bus/pci/devices/0000:03:00.0/boot_vga", "1\n")
	out.Reset()
	errBuf.Reset()
	if rc := RunStatus(ctx, h, StatusOptions{}, &out, &errBuf); rc != ExitRefused {
		t.Fatalf("expected ExitRefused on 1-dGPU(boot_vga=1) with vf_types+host_display=console, got rc=%d out=%s", rc, out.String())
	}
}

func TestStatusPolish_HeaderSplitPCIHelperBadgesPFBAR1VerboseOptsAndHints(t *testing.T) {
	ctx := context.Background()

	t.Run("blackwell-only-state-features-split-pci-helper-not-needed-and-pf-bar1", func(t *testing.T) {
		h := sys.NewFakeHost()
		h.Kernel = "7.0.14-16-pve"
		h.AddFile("/proc/driver/nvidia/params", "EnableGpuFirmware: 0\n")
		h.AddFile("/sys/module/nvidia/version", "620.70.04\n")
		h.UnitsActive["nvidia-vgpud.service"] = true
		h.UnitsActive["nvidia-vgpu-mgr.service"] = true
		// 1x Blackwell with SR-IOV already visible (TotalVFs=4, so AnyLivepatch==false -> PCI helper not needed!)
		addFakeGPU(h, "0000:04:00.0", "0x10de", "0x2d04", "4", "2", false)
		h.AddFile("/sys/bus/pci/devices/0000:04:00.0/resource",
			"0x00000000f6000000 0x00000000f6ffffff 0x0000000000040200\n"+
				"0x0000003800000000 0x0000003bffffffff 0x000000000014220c\n")
		addFakeVF(h, "0000:04:00.0", 0, "0000:04:00.2", "nvidia", "on", "active", "1519", "1519 RTX\n")
		addFakeVF(h, "0000:04:00.0", 1, "0000:04:00.3", "nvidia", "on", "active", "1519", "1519 RTX\n")
		customCfg := "/tmp/custom-geforce-sriov.conf"
		h.AddFile(customCfg, "bdfs=0000:04:00.0\nvfs=2\np2p=on\ntensor_fp32=on\nmig=on\ntype.0000:04:00.0=1519\n")

		var out, errBuf bytes.Buffer
		rc := RunStatusArgs(ctx, h, "0.6.0", []string{"--verbose", "--config", customCfg, "--gpu", "0000:04:00.0"}, &out, &errBuf)
		if rc != ExitOK {
			t.Fatalf("status --verbose --config failed: rc=%d err=%s out=%s", rc, errBuf.String(), out.String())
		}
		txt := out.String()
		for _, want := range []string{
			"State: PCI helper not needed, vGPU daemons active\n",
			"Features: VF-BAR1=auto, LiveMig=on, DC=on, MIG=on\n",
			"PF BAR1: 16 GiB | VF ReBAR: auto",
			"[OK  ] config: 1 selected GPU(s)",
		} {
			if !strings.Contains(txt, want) {
				t.Errorf("expected %q in status output:\n%s", want, txt)
			}
		}
		for _, forbid := range []string{
			"livepatch loaded",
			"livepatch not loaded",
			"Tensor-FP32=",
			"P2P=on",
		} {
			if strings.Contains(txt, forbid) {
				t.Errorf("did not expect %q in 1-GPU Blackwell status output:\n%s", forbid, txt)
			}
		}
	})

	t.Run("not-ready-next-cmd-no-sudo-and-check-fix-hints", func(t *testing.T) {
		h := newHealthyTwoGPUHost()
		// Make one VF fail quick check (unbound driver) so status prints Next: geforce-sriov check.
		_ = h.Remove("/sys/bus/pci/devices/0000:03:00.4/driver")
		var out, errBuf bytes.Buffer
		rc := RunStatus(ctx, h, StatusOptions{}, &out, &errBuf)
		if rc != ExitOK {
			t.Fatalf("status rc=%d", rc)
		}
		if !strings.Contains(out.String(), "Next: geforce-sriov check\n") {
			t.Fatalf("expected read-only 'Next: geforce-sriov check' without sudo:\n%s", out.String())
		}

		// Unselected --gpu fix hint suggests interactive setup or all desired GPUs.
		resGPU := EvaluateCheck(ctx, h, CheckOptions{GPU: "0000:09:00.0"})
		if resGPU.ExitCode != ExitRefused || len(resGPU.Items) == 0 {
			t.Fatalf("expected ExitRefused for unselected --gpu, got %+v", resGPU)
		}
		lastFix := resGPU.Items[len(resGPU.Items)-1].Fix
		if !strings.Contains(lastFix, "sudo geforce-sriov setup") || !strings.Contains(lastFix, "all desired GPUs") {
			t.Fatalf("unexpected unselected --gpu fix hint: %q", lastFix)
		}

		// cpu-rm fix hint includes "and reboot".
		h.AddFile("/proc/driver/nvidia/params", "EnableGpuFirmware: 1\n")
		h.AddFile("/sys/module/nvidia_uvm/parameters/uvm_disable_hmm", "N\n")
		resCheck := EvaluateCheck(ctx, h, CheckOptions{})
		var sawCPURM, sawUVM bool
		for _, it := range resCheck.Items {
			if it.Subject == "cpu-rm" && strings.Contains(it.Fix, "and reboot") {
				sawCPURM = true
			}
			if it.Subject == "nvidia-uvm" && strings.Contains(it.Fix, "sudo geforce-sriov setup --skip-driver") {
				sawUVM = true
			}
		}
		if !sawCPURM || !sawUVM {
			t.Fatalf("expected updated cpu-rm and nvidia-uvm fix hints, got items=%+v", resCheck.Items)
		}
	})

	t.Run("uninstall-without-unload-reminds-reboot-when-nvidia-loaded", func(t *testing.T) {
		h := newHealthyTwoGPUHost()
		var out, errBuf bytes.Buffer
		rc := RunUninstall(ctx, h, UninstallOptions{Unload: false}, &out, &errBuf)
		if rc != ExitOK {
			t.Fatalf("uninstall rc=%d err=%s", rc, errBuf.String())
		}
		if !strings.Contains(out.String(), "sudo reboot") {
			t.Fatalf("expected sudo reboot reminder when uninstalling without --unload while nvidia is loaded:\n%s", out.String())
		}
	})
}

func TestStatusUXNit1PCIHelperLabelAndForceLivepatchCompat(t *testing.T) {
	h := newHealthyTwoGPUHost()
	h.AddFile(config.DefaultConfigPath, ""+
		"bdfs=0000:03:00.0\n"+
		"vfs=2\n"+
		"force.0000:03:00.0=livepatch\n"+
		"type.0000:03:00.0=943\n")

	var out, errBuf bytes.Buffer
	rc := RunStatusArgs(context.Background(), h, "0.6.0", []string{"--verbose"}, &out, &errBuf)
	if rc != ExitOK {
		t.Fatalf("status --verbose rc=%d stderr=%s", rc, errBuf.String())
	}
	text := out.String()
	if !strings.Contains(text, "pci-helper: active - forced by force.0000:03:00.0=livepatch") {
		t.Fatalf("expected pci-helper label with force=livepatch compat, got:\n%s", text)
	}
	if strings.Contains(text, "livepatch:") {
		t.Fatalf("did not expect old 'livepatch:' display label under mechanisms:\n%s", text)
	}
}

func TestStatusUXNit2LiveNvidiaBuildIDMismatch(t *testing.T) {
	rawNote := []byte{
		0x04, 0x00, 0x00, 0x00,
		0x14, 0x00, 0x00, 0x00,
		0x03, 0x00, 0x00, 0x00,
		0x47, 0x4e, 0x55, 0x00,
		0x32, 0x49, 0x17, 0xee, 0xe9, 0xd1, 0x9d, 0x11, 0x38, 0x18,
		0x78, 0x9a, 0xa1, 0x6c, 0x6e, 0x85, 0x79, 0x9b, 0x6d, 0x25,
	}
	const liveID = "324917eee9d19d113818789aa16c6e85799b6d25"
	const installedID = "dc4a6624d78e8a9a0ecc42dca30b6084c69e3799"

	t.Run("mismatch_warns_and_sets_next_sudo_reboot_before_activate", func(t *testing.T) {
		h := newHealthyTwoGPUHost()
		// Simulate newly patched nvidia.ko on disk (SHA matches rec.ModuleSHA256)
		// while older stock nvidia.ko (different build-id) is still loaded, and VFs are not activated yet.
		h.AddFile("/sys/bus/pci/devices/0000:03:00.0/sriov_numvfs", "0\n")
		_ = h.Remove("/sys/bus/pci/devices/0000:03:00.0/virtfn0")
		_ = h.Remove("/sys/bus/pci/devices/0000:03:00.0/virtfn1")
		h.AddFileBytes("/sys/module/nvidia/notes/.note.gnu.build-id", rawNote, 0o444)

		koBytes := "patched-nvidia-ko-bytes"
		rec := config.BuildRecord{
			Kernel:        h.Kernel,
			DriverVersion: "620.70.04",
			ModuleSHA256:  shaHex(koBytes),
			ModuleBuildID: installedID,
		}
		h.AddFileBytes(config.DriverBuildPath, config.FormatBuildRecord(rec), 0o644)
		h.AddFileBytes(config.DriverBuildPathForKernel(h.Kernel), config.FormatBuildRecord(rec), 0o644)

		var out, errBuf bytes.Buffer
		rc := RunStatus(context.Background(), h, StatusOptions{}, &out, &errBuf)
		if rc != ExitOK {
			t.Fatalf("status rc=%d stderr=%s", rc, errBuf.String())
		}
		text := out.String()
		const wantWarn = "Warning: loaded nvidia.ko build-id differs from the installed patched driver; reboot required before activation"
		if !strings.Contains(text, wantWarn) {
			t.Fatalf("missing build-id mismatch warning %q:\n%s", wantWarn, text)
		}
		if !strings.Contains(text, "Next: sudo reboot\n") {
			t.Fatalf("expected 'Next: sudo reboot' before activate:\n%s", text)
		}
		if strings.Contains(text, "Next: sudo geforce-sriov activate") {
			t.Fatalf("must not suggest activate ahead of sudo reboot on build-id mismatch:\n%s", text)
		}
	})

	t.Run("matching_build_id_no_warning", func(t *testing.T) {
		h := newHealthyTwoGPUHost()
		h.AddFileBytes("/sys/module/nvidia/notes/.note.gnu.build-id", rawNote, 0o444)
		koBytes := "patched-nvidia-ko-bytes"
		rec := config.BuildRecord{
			Kernel:        h.Kernel,
			DriverVersion: "620.70.04",
			ModuleSHA256:  shaHex(koBytes),
			ModuleBuildID: strings.ToUpper(liveID),
		}
		h.AddFileBytes(config.DriverBuildPath, config.FormatBuildRecord(rec), 0o644)
		h.AddFileBytes(config.DriverBuildPathForKernel(h.Kernel), config.FormatBuildRecord(rec), 0o644)

		var out, errBuf bytes.Buffer
		rc := RunStatus(context.Background(), h, StatusOptions{}, &out, &errBuf)
		if rc != ExitOK {
			t.Fatalf("status rc=%d stderr=%s", rc, errBuf.String())
		}
		if strings.Contains(out.String(), "build-id differs") {
			t.Fatalf("unexpected build-id mismatch warning when IDs match:\n%s", out.String())
		}
	})

	t.Run("nvidia_not_loaded_no_warning", func(t *testing.T) {
		h := newHealthyTwoGPUHost()
		_ = h.Remove("/proc/driver/nvidia/params")
		_ = h.Remove("/sys/module/nvidia/version")
		_ = h.Remove("/sys/module/nvidia")
		koBytes := "patched-nvidia-ko-bytes"
		rec := config.BuildRecord{
			Kernel:        h.Kernel,
			DriverVersion: "620.70.04",
			ModuleSHA256:  shaHex(koBytes),
			ModuleBuildID: installedID,
		}
		h.AddFileBytes(config.DriverBuildPath, config.FormatBuildRecord(rec), 0o644)
		h.AddFileBytes(config.DriverBuildPathForKernel(h.Kernel), config.FormatBuildRecord(rec), 0o644)

		var out, errBuf bytes.Buffer
		rc := RunStatus(context.Background(), h, StatusOptions{}, &out, &errBuf)
		if rc != ExitOK {
			t.Fatalf("status rc=%d stderr=%s", rc, errBuf.String())
		}
		if strings.Contains(out.String(), "build-id differs") {
			t.Fatalf("unexpected build-id mismatch warning when nvidia is not loaded:\n%s", out.String())
		}
	})
}

func TestStatusTensorFP32RuntimeStates(t *testing.T) {
	ctx := context.Background()

	t.Run("active", func(t *testing.T) {
		h := newHealthyTwoGPUHost()
		h.AddFile(tensorFP32StatePath, "0000:03:00.0=active\n")

		var out, errBuf bytes.Buffer
		rc := RunStatusArgs(ctx, h, "0.6.0", []string{"--verbose"}, &out, &errBuf)
		if rc != ExitOK {
			t.Fatalf("status rc=%d stderr=%s", rc, errBuf.String())
		}
		text := out.String()
		for _, want := range []string{
			"Tensor-FP32=active",
			"Tensor-FP32: active (2x FP32-acc enabled)",
			"Tensor-FP32: not applicable (Blackwell)",
		} {
			if !strings.Contains(text, want) {
				t.Errorf("active state missing %q:\n%s", want, text)
			}
		}
	})

	t.Run("skipped_with_reason", func(t *testing.T) {
		h := newHealthyTwoGPUHost()
		h.AddFile(tensorFP32StatePath, "0000:03:00.0=skipped:missing_booter_firmware\n")

		var out, errBuf bytes.Buffer
		rc := RunStatusArgs(ctx, h, "0.6.0", []string{"--verbose"}, &out, &errBuf)
		if rc != ExitOK {
			t.Fatalf("status rc=%d stderr=%s", rc, errBuf.String())
		}
		text := out.String()
		for _, want := range []string{
			"Tensor-FP32=skipped",
			"Tensor-FP32: skipped (missing_booter_firmware)",
		} {
			if !strings.Contains(text, want) {
				t.Errorf("skipped state missing %q:\n%s", want, text)
			}
		}
		for _, forbid := range []string{"Tensor-FP32=on", "Tensor-FP32=active"} {
			if strings.Contains(text, forbid) {
				t.Errorf("skipped state must never claim %q:\n%s", forbid, text)
			}
		}
	})

	t.Run("pending_when_state_file_absent", func(t *testing.T) {
		h := newHealthyTwoGPUHost()
		// No /run/geforce-sriov/tensor-fp32.state file.

		var out, errBuf bytes.Buffer
		rc := RunStatusArgs(ctx, h, "0.6.0", []string{"--verbose"}, &out, &errBuf)
		if rc != ExitOK {
			t.Fatalf("status rc=%d stderr=%s", rc, errBuf.String())
		}
		text := out.String()
		for _, want := range []string{
			"Tensor-FP32=pending",
			"Tensor-FP32: configured (pending activation)",
		} {
			if !strings.Contains(text, want) {
				t.Errorf("pending state missing %q:\n%s", want, text)
			}
		}
		for _, forbid := range []string{"Tensor-FP32=on", "Tensor-FP32=active"} {
			if strings.Contains(text, forbid) {
				t.Errorf("pending state must never claim %q:\n%s", forbid, text)
			}
		}
	})
}

func TestUninstallRemovesDKMSPLMHelperAndTensorFP32State(t *testing.T) {
	ctx := context.Background()
	ver := devices.Version
	plmSrcDir := "/usr/src/" + driver.DKMSPLMModuleName + "-" + ver

	t.Run("dry_run_reports_plm_unload_and_dkms_remove_without_deleting", func(t *testing.T) {
		h := newHealthyTwoGPUHost()
		h.LookPaths["dkms"] = "/usr/sbin/dkms"
		h.AddFile("/sys/module/geforce_sriov_plm/refcnt", "0\n")
		h.AddFile(plmSrcDir+"/main.c", "/* plm */\n")
		h.AddFile(tensorFP32StatePath, "0000:03:00.0=active\n")

		var out, errBuf bytes.Buffer
		rc := RunUninstallArgs(ctx, h, []string{"--unload", "--dry-run"}, &out, &errBuf)
		if rc != ExitOK {
			t.Fatalf("uninstall --unload --dry-run rc=%d stderr=%s", rc, errBuf.String())
		}
		text := out.String()
		for _, want := range []string{
			"[dry-run] would unload geforce_sriov_plm SEC2 PLM helper module",
			"[dry-run] would run dkms remove " + driver.DKMSPLMModuleName + "/" + ver + " --all",
		} {
			if !strings.Contains(text, want) {
				t.Errorf("dry-run missing %q:\n%s", want, text)
			}
		}
		if !pathExists(h, plmSrcDir+"/main.c") || !pathExists(h, tensorFP32StatePath) {
			t.Fatalf("dry-run must not delete %s or %s", plmSrcDir, tensorFP32StatePath)
		}
	})

	t.Run("unload_and_remove_plm_dkms_and_tensor_state", func(t *testing.T) {
		h := newHealthyTwoGPUHost()
		h.LookPaths["dkms"] = "/usr/sbin/dkms"
		h.AddFile("/sys/module/geforce_sriov_plm/refcnt", "0\n")
		h.AddFile(plmSrcDir+"/main.c", "/* plm */\n")
		h.AddFile(tensorFP32StatePath, "0000:03:00.0=active\n")

		var calls []string
		h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			calls = append(calls, name+" "+strings.Join(args, " "))
			return sys.ExecResult{ExitCode: 0}, nil
		}

		var out, errBuf bytes.Buffer
		rc := RunUninstallArgs(ctx, h, []string{"--unload"}, &out, &errBuf)
		if rc != ExitOK {
			t.Fatalf("uninstall --unload rc=%d stdout=%s stderr=%s", rc, out.String(), errBuf.String())
		}
		allCalls := strings.Join(calls, "\n")
		for _, wantCall := range []string{
			"modprobe -r geforce_sriov_plm",
			"dkms remove " + driver.DKMSPLMModuleName + "/" + ver + " --all",
		} {
			if !strings.Contains(allCalls, wantCall) {
				t.Errorf("expected command %q to run; calls:\n%s", wantCall, allCalls)
			}
		}
		if pathExists(h, plmSrcDir) {
			t.Errorf("expected %s removed on uninstall", plmSrcDir)
		}
		if pathExists(h, tensorFP32StatePath) {
			t.Errorf("expected %s removed on uninstall", tensorFP32StatePath)
		}
	})
}

func TestRunUninstall_RestoresStockNvidiaAndVGPUVFIO(t *testing.T) {
	ctx := context.Background()
	const kver = "7.0.14-16-pve"
	const driverVer = "620.70.04"

	setupHost := func() *sys.FakeHost {
		h := newHealthyTwoGPUHost()
		h.Kernel = kver
		h.AddFile("/lib/modules/"+kver+"/updates/dkms/nvidia.ko", "PATCHED-NVIDIA-KO")
		h.AddFile("/lib/modules/"+kver+"/updates/dkms/nvidia-vgpu-vfio.ko", "PATCHED-VFIO-KO")
		h.AddFile(driver.StockModuleBackupPath(h, kver, driverVer, "nvidia"), "STOCK-NVIDIA-KO")
		h.AddFile(driver.StockModuleBackupPath(h, kver, driverVer, "nvidia-vgpu-vfio"), "STOCK-VFIO-KO")
		h.AddSymlink(driver.LegacyStockModuleBackupPath(h, kver, "nvidia"), driverVer+"/nvidia.ko")
		h.AddSymlink(driver.LegacyStockModuleBackupPath(h, kver, "nvidia-vgpu-vfio"), driverVer+"/nvidia-vgpu-vfio.ko")
		return h
	}

	t.Run("dry_run_reports_both_modules", func(t *testing.T) {
		h := setupHost()
		var out, errBuf bytes.Buffer
		rc := RunUninstall(ctx, h, UninstallOptions{DryRun: true}, &out, &errBuf)
		if rc != ExitOK {
			t.Fatalf("dry-run uninstall rc=%d stderr=%s", rc, errBuf.String())
		}
		txt := out.String()
		if !strings.Contains(txt, "would restore stock nvidia.ko") ||
			!strings.Contains(txt, "would restore stock nvidia-vgpu-vfio.ko") {
			t.Fatalf("dry-run output missing nvidia or nvidia-vgpu-vfio restore line:\n%s", txt)
		}
		if got, _ := h.ReadFile("/lib/modules/" + kver + "/updates/dkms/nvidia-vgpu-vfio.ko"); string(got) != "PATCHED-VFIO-KO" {
			t.Fatalf("dry-run must not modify nvidia-vgpu-vfio.ko, got %q", string(got))
		}
	})

	t.Run("restores_both_stock_modules_and_cleans_stock_dir", func(t *testing.T) {
		h := setupHost()
		var out, errBuf bytes.Buffer
		rc := RunUninstall(ctx, h, UninstallOptions{}, &out, &errBuf)
		if rc != ExitOK {
			t.Fatalf("uninstall rc=%d stdout=%s stderr=%s", rc, out.String(), errBuf.String())
		}
		if got, err := h.ReadFile("/lib/modules/" + kver + "/updates/dkms/nvidia.ko"); err != nil || string(got) != "STOCK-NVIDIA-KO" {
			t.Fatalf("nvidia.ko = %q (err=%v), want STOCK-NVIDIA-KO", string(got), err)
		}
		if got, err := h.ReadFile("/lib/modules/" + kver + "/updates/dkms/nvidia-vgpu-vfio.ko"); err != nil || string(got) != "STOCK-VFIO-KO" {
			t.Fatalf("nvidia-vgpu-vfio.ko = %q (err=%v), want STOCK-VFIO-KO", string(got), err)
		}
		if pathExists(h, filepath.Join(config.StockDir, kver)) {
			t.Fatalf("expected stock dir %s removed after restore", filepath.Join(config.StockDir, kver))
		}
	})
}

func TestUninstallUnloadSafetyActiveVsZeroVFs(t *testing.T) {
	ctx := context.Background()

	t.Run("active_vfs_never_runs_sriov_manage_d_skips_geforce_sriov_unloads_plm_and_restores", func(t *testing.T) {
		h := newHealthyTwoGPUHost()
		h.AddFile("/sys/module/geforce_sriov_plm/refcnt", "0\n")
		h.AddFile(filepath.Join(config.StockDir, h.Kernel, "nvidia.ko"), "STOCK-NVIDIA-KO")

		var calls []string
		h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			calls = append(calls, name+" "+strings.Join(args, " "))
			return sys.ExecResult{ExitCode: 0}, nil
		}

		var out, errBuf bytes.Buffer
		rc := RunUninstallArgs(ctx, h, []string{"--unload"}, &out, &errBuf)
		if rc != ExitOK {
			t.Fatalf("uninstall --unload rc=%d stdout=%s stderr=%s", rc, out.String(), errBuf.String())
		}

		allCalls := strings.Join(calls, "\n")
		if strings.Contains(allCalls, "sriov-manage") {
			t.Fatalf("uninstall --unload MUST NEVER invoke sriov-manage -d while VFs exist; calls:\n%s", allCalls)
		}
		for _, line := range calls {
			if line == "modprobe -r geforce_sriov" {
				t.Fatalf("uninstall --unload MUST NOT unload geforce_sriov while VFs exist; calls:\n%s", allCalls)
			}
		}
		if !strings.Contains(allCalls, "modprobe -r geforce_sriov_plm") {
			t.Fatalf("expected geforce_sriov_plm to still be unloaded; calls:\n%s", allCalls)
		}
		if !strings.Contains(errBuf.String(), "active SR-IOV VFs") || !strings.Contains(errBuf.String(), "reboot") {
			t.Fatalf("expected warning about active VFs and reboot on stderr, got: %q", errBuf.String())
		}
		if !strings.Contains(out.String(), "sudo reboot") {
			t.Fatalf("expected reboot note on stdout when live unload skipped, got:\n%s", out.String())
		}
		if got, err := h.ReadFile("/lib/modules/" + h.Kernel + "/updates/dkms/nvidia.ko"); err != nil || string(got) != "STOCK-NVIDIA-KO" {
			t.Fatalf("expected stock nvidia.ko still restored, got %q (err=%v)", string(got), err)
		}
	})

	t.Run("zero_vfs_unloads_geforce_sriov_and_plm_without_sriov_manage", func(t *testing.T) {
		h := sys.NewFakeHost()
		h.Kernel = "7.0.14-16-pve"
		h.AddFile("/sys/module/geforce_sriov/refcnt", "0\n")
		h.AddFile("/sys/module/geforce_sriov_plm/refcnt", "0\n")
		h.AddFile(config.DefaultConfigPath, "bdfs=0000:03:00.0,0000:04:00.0\nvfs=4\n")
		addFakeGPU(h, "0000:03:00.0", "0x10de", "0x2684", "4", "0", false)
		addFakeGPU(h, "0000:04:00.0", "0x10de", "0x2d04", "4", "0", false)

		var calls []string
		h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			calls = append(calls, name+" "+strings.Join(args, " "))
			return sys.ExecResult{ExitCode: 0}, nil
		}

		var out, errBuf bytes.Buffer
		rc := RunUninstallArgs(ctx, h, []string{"--unload"}, &out, &errBuf)
		if rc != ExitOK {
			t.Fatalf("uninstall --unload rc=%d stdout=%s stderr=%s", rc, out.String(), errBuf.String())
		}
		allCalls := strings.Join(calls, "\n")
		if strings.Contains(allCalls, "sriov-manage") {
			t.Fatalf("uninstall --unload must never invoke sriov-manage; calls:\n%s", allCalls)
		}
		if !strings.Contains(allCalls, "modprobe -r geforce_sriov\n") && !strings.HasSuffix(allCalls, "modprobe -r geforce_sriov") {
			t.Fatalf("expected modprobe -r geforce_sriov when all PFs have 0 VFs; calls:\n%s", allCalls)
		}
		if !strings.Contains(allCalls, "modprobe -r geforce_sriov_plm") {
			t.Fatalf("expected modprobe -r geforce_sriov_plm; calls:\n%s", allCalls)
		}
	})

	t.Run("dry_run_with_active_vfs_warns_without_running_commands", func(t *testing.T) {
		h := newHealthyTwoGPUHost()
		h.AddFile("/sys/module/geforce_sriov_plm/refcnt", "0\n")

		var calls []string
		h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			calls = append(calls, name+" "+strings.Join(args, " "))
			return sys.ExecResult{ExitCode: 0}, nil
		}

		var out, errBuf bytes.Buffer
		rc := RunUninstallArgs(ctx, h, []string{"--unload", "--dry-run"}, &out, &errBuf)
		if rc != ExitOK {
			t.Fatalf("uninstall --unload --dry-run rc=%d stderr=%s", rc, errBuf.String())
		}
		if len(calls) != 0 {
			t.Fatalf("dry-run must not execute commands, got: %v", calls)
		}
		txt := out.String()
		if !strings.Contains(txt, "would NOT tear down VFs live or unload geforce_sriov") {
			t.Fatalf("expected dry-run warning about skipping live VF teardown / geforce_sriov unload, got:\n%s", txt)
		}
		if !strings.Contains(txt, "would unload geforce_sriov_plm") {
			t.Fatalf("expected dry-run message for geforce_sriov_plm unload, got:\n%s", txt)
		}
	})
}

func TestUninstallRefreshesInitramfs(t *testing.T) {
	ctx := context.Background()

	t.Run("update_initramfs_dry_run_and_live", func(t *testing.T) {
		h := newHealthyTwoGPUHost()
		h.LookPaths["update-initramfs"] = "/usr/sbin/update-initramfs"

		var dryCalls []string
		h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			dryCalls = append(dryCalls, name+" "+strings.Join(args, " "))
			return sys.ExecResult{ExitCode: 0}, nil
		}

		var dryOut, dryErr bytes.Buffer
		rc := RunUninstall(ctx, h, UninstallOptions{DryRun: true}, &dryOut, &dryErr)
		if rc != ExitOK {
			t.Fatalf("dry-run rc=%d stderr=%s", rc, dryErr.String())
		}
		if !strings.Contains(dryOut.String(), "[dry-run] would run update-initramfs -u -k "+h.Kernel) {
			t.Fatalf("dry-run missing update-initramfs notice:\n%s", dryOut.String())
		}
		if len(dryCalls) != 0 {
			t.Fatalf("dry-run must not execute update-initramfs, got: %v", dryCalls)
		}

		var calls []string
		modprobeRemovedBeforeInitramfs := false
		h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			calls = append(calls, name+" "+strings.Join(args, " "))
			if name == "update-initramfs" {
				if !pathExists(h, driver.ModprobeNvidiaPath) &&
					!pathExists(h, driver.ModprobeRegistryPath) &&
					!pathExists(h, driver.ModprobeAutoloadPath) {
					modprobeRemovedBeforeInitramfs = true
				}
			}
			return sys.ExecResult{ExitCode: 0}, nil
		}

		var out, errBuf bytes.Buffer
		rc = RunUninstall(ctx, h, UninstallOptions{}, &out, &errBuf)
		if rc != ExitOK {
			t.Fatalf("live uninstall rc=%d stderr=%s", rc, errBuf.String())
		}
		allCalls := strings.Join(calls, "\n")
		want := "update-initramfs -u -k " + h.Kernel
		if !strings.Contains(allCalls, want) {
			t.Fatalf("expected %q to run; calls:\n%s", want, allCalls)
		}
		if !modprobeRemovedBeforeInitramfs {
			t.Fatalf("expected modprobe files removed BEFORE update-initramfs ran")
		}
	})

	t.Run("dracut_fallback", func(t *testing.T) {
		h := newHealthyTwoGPUHost()
		h.LookPaths["dracut"] = "/usr/bin/dracut"

		var calls []string
		h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			calls = append(calls, name+" "+strings.Join(args, " "))
			return sys.ExecResult{ExitCode: 0}, nil
		}
		var out, errBuf bytes.Buffer
		if rc := RunUninstall(ctx, h, UninstallOptions{}, &out, &errBuf); rc != ExitOK {
			t.Fatalf("uninstall rc=%d stderr=%s", rc, errBuf.String())
		}
		if !strings.Contains(strings.Join(calls, "\n"), "dracut --regenerate-all --force") {
			t.Fatalf("expected BLS-safe dracut --regenerate-all --force; calls:\n%s", strings.Join(calls, "\n"))
		}
	})

	t.Run("limine_mkinitcpio_preferred_over_mkinitcpio", func(t *testing.T) {
		h := newHealthyTwoGPUHost()
		h.LookPaths["limine-mkinitcpio"] = "/usr/bin/limine-mkinitcpio"
		h.LookPaths["mkinitcpio"] = "/usr/bin/mkinitcpio"
		var calls []string
		h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			calls = append(calls, strings.TrimSpace(name+" "+strings.Join(args, " ")))
			return sys.ExecResult{ExitCode: 0}, nil
		}
		var out, errBuf bytes.Buffer
		if rc := RunUninstall(ctx, h, UninstallOptions{}, &out, &errBuf); rc != ExitOK {
			t.Fatalf("uninstall rc=%d stderr=%s", rc, errBuf.String())
		}
		joined := strings.Join(calls, "\n")
		if !strings.Contains(joined, "limine-mkinitcpio") {
			t.Fatalf("expected limine-mkinitcpio; calls:\n%s", joined)
		}
		if strings.Contains(joined, "mkinitcpio -P") {
			t.Fatalf("should not invoke mkinitcpio -P when limine-mkinitcpio is present; calls:\n%s", joined)
		}
		if !strings.Contains(out.String(), "Refreshed initramfs (limine-mkinitcpio).") {
			t.Fatalf("unexpected stdout:\n%s", out.String())
		}
	})

	t.Run("mkinitcpio_fallback", func(t *testing.T) {
		h := newHealthyTwoGPUHost()
		h.LookPaths["mkinitcpio"] = "/usr/bin/mkinitcpio"

		var calls []string
		h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			calls = append(calls, name+" "+strings.Join(args, " "))
			return sys.ExecResult{ExitCode: 0}, nil
		}
		var out, errBuf bytes.Buffer
		if rc := RunUninstall(ctx, h, UninstallOptions{}, &out, &errBuf); rc != ExitOK {
			t.Fatalf("uninstall rc=%d stderr=%s", rc, errBuf.String())
		}
		if !strings.Contains(strings.Join(calls, "\n"), "mkinitcpio -P") {
			t.Fatalf("expected mkinitcpio -P; calls:\n%s", strings.Join(calls, "\n"))
		}
	})

	t.Run("initramfs_failure_warns_without_aborting", func(t *testing.T) {
		h := newHealthyTwoGPUHost()
		h.LookPaths["update-initramfs"] = "/usr/sbin/update-initramfs"
		h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			if name == "update-initramfs" {
				return sys.ExecResult{ExitCode: 1, Stderr: "disk full"}, nil
			}
			return sys.ExecResult{ExitCode: 0}, nil
		}
		var out, errBuf bytes.Buffer
		if rc := RunUninstall(ctx, h, UninstallOptions{}, &out, &errBuf); rc != ExitOK {
			t.Fatalf("expected best-effort uninstall ExitOK even on initramfs failure, got rc=%d stderr=%s", rc, errBuf.String())
		}
		if !strings.Contains(errBuf.String(), "update-initramfs") || !strings.Contains(errBuf.String(), "disk full") {
			t.Fatalf("expected warning mentioning update-initramfs failure, got stderr=%q", errBuf.String())
		}
	})
}

func TestUninstallRemovesTrackedHostOnlyModulesAndKeepsPreExisting(t *testing.T) {
	ctx := context.Background()
	const kver = "7.0.14-16-pve"

	uvmPath := "/lib/modules/" + kver + "/updates/dkms/nvidia-uvm.ko"
	modesetPath := "/lib/modules/" + kver + "/updates/dkms/nvidia-modeset.ko"
	drmPath := "/lib/modules/" + kver + "/updates/dkms/nvidia-drm.ko"
	preExistingPeermem := "/lib/modules/" + kver + "/updates/dkms/nvidia-peermem.ko"
	modifiedPath := "/lib/modules/7.0.14-12-pve/updates/dkms/nvidia-uvm.ko"

	setupHost := func() *sys.FakeHost {
		h := newHealthyTwoGPUHost()
		h.Kernel = kver
		h.LookPaths["update-initramfs"] = "/usr/sbin/update-initramfs"
		h.AddFile(uvmPath, "GS-UVM")
		h.AddFile(modesetPath, "GS-MODESET")
		h.AddFile(drmPath, "GS-DRM")
		h.AddFile(preExistingPeermem, "STOCK-PREEXISTING-PEERMEM")
		h.AddFile(modifiedPath, "USER-REPLACED-UVM")

		manifest := strings.Join([]string{
			kver + " nvidia-uvm " + shaHex("GS-UVM") + " " + uvmPath,
			kver + " nvidia-modeset " + shaHex("GS-MODESET") + " " + modesetPath,
			kver + " nvidia-drm " + shaHex("GS-DRM") + " " + drmPath,
			"7.0.14-12-pve nvidia-uvm " + shaHex("ORIGINAL-GS-UVM") + " " + modifiedPath,
		}, "\n") + "\n"
		h.AddFile(config.HostModulesManifestPath, manifest)
		return h
	}

	t.Run("dry_run_reports_removals_without_deleting", func(t *testing.T) {
		h := setupHost()
		var out, errBuf bytes.Buffer
		if rc := RunUninstall(ctx, h, UninstallOptions{DryRun: true}, &out, &errBuf); rc != ExitOK {
			t.Fatalf("dry-run rc=%d stderr=%s", rc, errBuf.String())
		}
		txt := out.String()
		for _, p := range []string{uvmPath, modesetPath, drmPath} {
			if !strings.Contains(txt, "[dry-run] would remove host-only kernel module "+p) {
				t.Fatalf("dry-run missing host-only module removal for %s:\n%s", p, txt)
			}
			if !pathExists(h, p) {
				t.Fatalf("dry-run must not delete %s", p)
			}
		}
	})

	t.Run("live_removes_unchanged_tracked_and_preserves_preexisting_and_modified", func(t *testing.T) {
		h := setupHost()
		var calls []string
		h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			calls = append(calls, name+" "+strings.Join(args, " "))
			return sys.ExecResult{ExitCode: 0}, nil
		}
		var out, errBuf bytes.Buffer
		if rc := RunUninstall(ctx, h, UninstallOptions{}, &out, &errBuf); rc != ExitOK {
			t.Fatalf("uninstall rc=%d stdout=%s stderr=%s", rc, out.String(), errBuf.String())
		}
		for _, gone := range []string{uvmPath, modesetPath, drmPath} {
			if pathExists(h, gone) {
				t.Errorf("expected geforce-sriov host-only module %s removed on uninstall", gone)
			}
		}
		if !pathExists(h, preExistingPeermem) {
			t.Errorf("pre-existing untracked module %s must NEVER be removed", preExistingPeermem)
		}
		if !pathExists(h, modifiedPath) {
			t.Errorf("externally modified module %s must be kept", modifiedPath)
		}
		if !strings.Contains(errBuf.String(), "kept "+modifiedPath+" (changed since install)") {
			t.Errorf("expected warning for modified module %s, got stderr=%q", modifiedPath, errBuf.String())
		}
		allCalls := strings.Join(calls, "\n")
		if !strings.Contains(allCalls, "depmod -a "+kver) {
			t.Errorf("expected depmod -a %s after removing host-only modules; calls:\n%s", kver, allCalls)
		}
		if !strings.Contains(allCalls, "update-initramfs -u -k "+kver) {
			t.Errorf("expected update-initramfs -u -k %s; calls:\n%s", kver, allCalls)
		}
	})
}

func TestUninstallRefusesLiveUnloadOnFailedNVIDIAProbe(t *testing.T) {
	ctx := context.Background()

	for _, tc := range []struct {
		name      string
		dmesgLine string
	}{
		{"RmInitAdapter_failed", "[   12.345678] NVRM: RmInitAdapter failed! (0x25:0x1f:1834)"},
		{"open_returning_EIO", "[   14.123456] NVRM: GPU 0000:03:00.0: GPU failed probe-time init, open returning -EIO"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHealthyTwoGPUHost()
			h.AddFile("/sys/bus/pci/devices/0000:03:00.0/sriov_numvfs", "0\n")
			h.AddFile("/sys/bus/pci/devices/0000:04:00.0/sriov_numvfs", "0\n")
			h.AddFile("/etc/systemd/system/nvidia-vgpu-mgr.service.d/geforce-sriov.conf", "[Unit]\nConditionKernelCommandLine=!geforce_sriov.skip\n")
			h.AddFile("/etc/systemd/system/nvidia-xid-logd.service.d/geforce-sriov.conf", "[Unit]\nConditionKernelCommandLine=!geforce_sriov.skip\n")

			var calls []string
			h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
				calls = append(calls, name+" "+strings.Join(args, " "))
				if name == "dmesg" {
					return sys.ExecResult{ExitCode: 0, Stdout: tc.dmesgLine + "\n"}, nil
				}
				return sys.ExecResult{ExitCode: 0}, nil
			}

			var out, errBuf bytes.Buffer
			rc := RunUninstall(ctx, h, UninstallOptions{Unload: true}, &out, &errBuf)
			if rc != ExitOK {
				t.Fatalf("uninstall --unload with failed probe must complete safe on-disk restore (rc=0), got rc=%d stderr=%s", rc, errBuf.String())
			}
			for _, c := range calls {
				if strings.HasPrefix(c, "modprobe -r ") || strings.HasPrefix(c, "rmmod ") {
					t.Fatalf("must NOT invoke %q after failed NVIDIA GPU probe; calls=%v", c, calls)
				}
			}
			if !strings.Contains(errBuf.String(), "refusing live rmmod/modprobe -r") {
				t.Errorf("expected failed-probe live unload warning in stderr, got:\n%s", errBuf.String())
			}
			if !strings.Contains(out.String(), "cold reboot") {
				t.Errorf("expected cold reboot prompt in stdout, got:\n%s", out.String())
			}
			for _, gone := range []string{
				"/etc/systemd/system/nvidia-vgpu-mgr.service.d/geforce-sriov.conf",
				"/etc/systemd/system/nvidia-xid-logd.service.d/geforce-sriov.conf",
			} {
				if pathExists(h, gone) {
					t.Errorf("expected drop-in %s removed on uninstall", gone)
				}
			}
		})
	}
}

func TestUninstall_RemovesLegacyKernelInstallHookAndRestoresGzipInVideoDir(t *testing.T) {
	ctx := context.Background()
	h := sys.NewFakeHost()
	h.Kernel = "7.3.6-200.fc44.x86_64"

	h.AddFile(driver.KernelInstallHook, "#!/bin/sh\n")
	h.AddFile(driver.LegacyKernelInstallHook, "#!/bin/sh\n")

	// Stock backup and installed .ko.gz module under kernel/drivers/video.
	const stockBytes = "STOCK-FEDORA-NVIDIA-KO-BYTES"
	h.AddFile(driver.StockBackupPath(h, h.Kernel, "620.70.04"), stockBytes)
	h.AddSymlink(driver.LegacyStockBackupPath(h, h.Kernel), "620.70.04/nvidia.ko")
	installedPath := "/lib/modules/" + h.Kernel + "/kernel/drivers/video/nvidia.ko.gz"
	h.AddFile(installedPath, "PATCHED-GZIP-PLACEHOLDER")
	h.AddFile(config.DriverBuildPath, "kernel="+h.Kernel+"\ndriver_version=620.70.04\n")

	var out, errBuf bytes.Buffer
	rc := RunUninstall(ctx, h, UninstallOptions{}, &out, &errBuf)
	if rc != ExitOK {
		t.Fatalf("uninstall rc=%d stdout=%s stderr=%s", rc, out.String(), errBuf.String())
	}

	if pathExists(h, driver.KernelInstallHook) {
		t.Errorf("expected %s removed on uninstall", driver.KernelInstallHook)
	}
	if pathExists(h, driver.LegacyKernelInstallHook) {
		t.Errorf("expected legacy %s removed on uninstall", driver.LegacyKernelInstallHook)
	}

	gotGZ, err := h.ReadFile(installedPath)
	if err != nil {
		t.Fatalf("read restored %s: %v", installedPath, err)
	}
	gr, err := gzip.NewReader(bytes.NewReader(gotGZ))
	if err != nil {
		t.Fatalf("restored %s is not valid gzip: %v", installedPath, err)
	}
	defer gr.Close()
	gotRaw, err := io.ReadAll(gr)
	if err != nil || string(gotRaw) != stockBytes {
		t.Fatalf("restored gzip bytes = %q (err=%v), want %q", string(gotRaw), err, stockBytes)
	}
}

func TestStatusOneGPUP2PInactiveAndR580BlackwellWindowsVMNoFalseWarnings(t *testing.T) {
	ctx := context.Background()

	t.Run("1-gpu-verbose-reports-p2p-inactive", func(t *testing.T) {
		h := newHealthyTwoGPUHost()
		h.AddFile(config.DefaultConfigPath, "bdfs=0000:03:00.0\nvfs=2\np2p=on\ntype.0000:03:00.0=943\n")
		var out, errBuf bytes.Buffer
		rc := RunStatus(ctx, h, StatusOptions{Verbose: true}, &out, &errBuf)
		if rc != ExitOK {
			t.Fatalf("status --verbose rc=%d err=%s", rc, errBuf.String())
		}
		txt := out.String()
		if !strings.Contains(txt, "P2P: inactive (1 GPU selected; requires 2+ GPUs)\n") {
			t.Fatalf("expected 1-GPU verbose status to report P2P inactive:\n%s", txt)
		}
		if strings.Contains(txt, "P2P: mode=on") {
			t.Fatalf("1-GPU verbose status must not emit misleading 'P2P: mode=on':\n%s", txt)
		}

		// With a stale libcuda backup on a 1-GPU host, still surface the backup cleanly.
		h.AddFile(config.LibCUDAP2PBackupPath, "target=/usr/lib/x86_64-linux-gnu/libcuda.so.620.73.04\n")
		out.Reset()
		errBuf.Reset()
		rc = RunStatus(ctx, h, StatusOptions{Verbose: true}, &out, &errBuf)
		if rc != ExitOK {
			t.Fatalf("status --verbose (stale backup) rc=%d err=%s", rc, errBuf.String())
		}
		if !strings.Contains(out.String(), "P2P: inactive (1 GPU selected; requires 2+ GPUs), host libcuda=patched (backup saved)\n") {
			t.Fatalf("expected 1-GPU stale libcuda backup note:\n%s", out.String())
		}
	})

	t.Run("r580-blackwell-windows-vm-no-false-hags-warnings", func(t *testing.T) {
		h := newHealthyTwoGPUHost()
		h.AddFile("/sys/module/nvidia/version", "580.159.01\n")
		_ = h.Remove("/sys/module/nvidia/parameters/gs_gb20x_gfxp_wfi")
		h.LookPaths["qm"] = "/usr/sbin/qm"
		h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			if name == "qm" && len(args) >= 3 && args[0] == "guest" && args[1] == "exec" {
				return sys.ExecResult{
					ExitCode: 0,
					Stdout:   `{"exitcode":0,"exited":1,"out-data":"HwSchMode=2\nHwSchModeManaged=0\nRmDisableVgpuHwsBypass=absent\nRmDisableVgpuHwsBypassManaged=0\nBlackwell=1\nBlackwellMig=0\nAdapterName=NVIDIA RTX PRO 6000 Blackwell DC-4Q\n"}`,
				}, nil
			}
			return sys.ExecResult{ExitCode: 1}, nil
		}

		var out, errBuf bytes.Buffer
		rc := RunStatusArgs(ctx, h, "0.6.4", []string{"--windows-vm", "210"}, &out, &errBuf)
		if rc != ExitOK {
			t.Fatalf("R580 status --windows-vm rc=%d err=%s", rc, errBuf.String())
		}
		txt := out.String()
		if !strings.Contains(txt, "Windows guest HAGS (VM 210):") {
			t.Fatalf("expected Windows guest HAGS section:\n%s", txt)
		}
		for _, forbid := range []string{
			"gs_gb20x_gfxp_wfi",
			"CUDA error 999 risk",
			"Warning: Windows VM 210",
		} {
			if strings.Contains(txt, forbid) {
				t.Fatalf("R580 host must not emit R620 Blackwell HAGS warning %q:\n%s", forbid, txt)
			}
		}
	})

	t.Run("r620-blackwell-windows-vm-still-warns-without-guard-or-hws-flag", func(t *testing.T) {
		h := newHealthyTwoGPUHost()
		h.AddFile("/sys/module/nvidia/version", "620.70.04\n")
		_ = h.Remove("/sys/module/nvidia/parameters/gs_gb20x_gfxp_wfi")
		h.LookPaths["qm"] = "/usr/sbin/qm"
		h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			if name == "qm" && len(args) >= 3 && args[0] == "guest" && args[1] == "exec" {
				return sys.ExecResult{
					ExitCode: 0,
					Stdout:   `{"exitcode":0,"exited":1,"out-data":"HwSchMode=2\nHwSchModeManaged=0\nRmDisableVgpuHwsBypass=absent\nRmDisableVgpuHwsBypassManaged=0\nBlackwell=1\nBlackwellMig=0\nAdapterName=NVIDIA RTX PRO 6000 Blackwell DC-4Q\n"}`,
				}, nil
			}
			return sys.ExecResult{ExitCode: 1}, nil
		}

		var out, errBuf bytes.Buffer
		rc := RunStatusArgs(ctx, h, "0.6.4", []string{"--windows-vm", "210"}, &out, &errBuf)
		if rc != ExitOK {
			t.Fatalf("R620 status --windows-vm rc=%d err=%s", rc, errBuf.String())
		}
		txt := out.String()
		for _, want := range []string{
			"without host gs_gb20x_gfxp_wfi=1 active",
			"RmDisableVgpuHwsBypass=1 (CUDA error 999 risk)",
		} {
			if !strings.Contains(txt, want) {
				t.Fatalf("R620 host must still enforce warning %q:\n%s", want, txt)
			}
		}
	})

	t.Run("r620-blackwell-windows-vm-vf-hws-bar0-compat-gates-warning", func(t *testing.T) {
		cases := []struct {
			name      string
			param     string
			present   bool
			wantWarn  bool
			wantLabel string
		}{
			{
				name:      "compat-Y-no-warning",
				param:     "Y\n",
				present:   true,
				wantWarn:  false,
				wantLabel: "absent (not needed; host vf_hws_bar0_compat active)",
			},
			{
				name:      "compat-1-no-warning",
				param:     "1\n",
				present:   true,
				wantWarn:  false,
				wantLabel: "absent (not needed; host vf_hws_bar0_compat active)",
			},
			{
				name:      "compat-N-warns",
				param:     "N\n",
				present:   true,
				wantWarn:  true,
				wantLabel: "absent (not managed)",
			},
			{
				name:      "compat-0-warns",
				param:     "0\n",
				present:   true,
				wantWarn:  true,
				wantLabel: "absent (not managed)",
			},
			{
				name:      "compat-absent-warns",
				present:   false,
				wantWarn:  true,
				wantLabel: "absent (not managed)",
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				h := newHealthyTwoGPUHost()
				h.AddFile("/sys/module/nvidia/version", "620.70.04\n")
				if tc.present {
					h.AddFile("/sys/module/nvidia_vgpu_vfio/parameters/vf_hws_bar0_compat", tc.param)
				}
				h.LookPaths["qm"] = "/usr/sbin/qm"
				h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
					if name == "qm" && len(args) >= 3 && args[0] == "guest" && args[1] == "exec" {
						return sys.ExecResult{
							ExitCode: 0,
							Stdout:   `{"exitcode":0,"exited":1,"out-data":"HwSchMode=2\nHwSchModeManaged=1\nHwSchModeTarget=2\nRmDisableVgpuHwsBypass=absent\nRmDisableVgpuHwsBypassManaged=0\nBlackwell=1\nBlackwellMig=0\nAdapterName=NVIDIA RTX PRO 6000 Blackwell DC-4Q\n"}`,
						}, nil
					}
					return sys.ExecResult{ExitCode: 1}, nil
				}

				var out, errBuf bytes.Buffer
				rc := RunStatusArgs(ctx, h, "0.6.5", []string{"--windows-vm", "210"}, &out, &errBuf)
				if rc != ExitOK {
					t.Fatalf("status --windows-vm rc=%d err=%s", rc, errBuf.String())
				}
				txt := out.String()
				if !strings.Contains(txt, "RmDisableVgpuHwsBypass:  "+tc.wantLabel) {
					t.Errorf("missing expected RmDisableVgpuHwsBypass line %q:\n%s", tc.wantLabel, txt)
				}
				hasWarn := strings.Contains(txt, "does not have RmDisableVgpuHwsBypass=1 (CUDA error 999 risk)")
				if hasWarn != tc.wantWarn {
					t.Errorf("CUDA error 999 warning=%v, want %v:\n%s", hasWarn, tc.wantWarn, txt)
				}
				if tc.wantWarn {
					if strings.Contains(txt, "run install.cmd") {
						t.Errorf("stale 'run install.cmd' hint must not appear for RmDisableVgpuHwsBypass:\n%s", txt)
					}
					if tc.present {
						if !strings.Contains(txt, "enable nvidia_vgpu_vfio.vf_hws_bar0_compat=1") {
							t.Errorf("expected explicit-off hint to mention vf_hws_bar0_compat=1:\n%s", txt)
						}
					} else {
						if !strings.Contains(txt, "sudo geforce-sriov rebuild") {
							t.Errorf("expected absent-param hint to mention host rebuild:\n%s", txt)
						}
					}
				}
				if !tc.wantWarn && !strings.Contains(txt, windowsHAGSOnGuestWideSentence) {
					t.Errorf("expected guest-wide HAGS sentence when vf_hws_bar0_compat active:\n%s", txt)
				}
			})
		}
	})
}

func TestStatusVerbose_AdaARIActiveMaxVFsAndVFCount(t *testing.T) {
	h := newHealthyTwoGPUHost()
	// Configure Ada (0000:03:00.0) with ARI enabled (8-bit), 8 active VFs, and vfcount_bdfs (no legacy bdfs=).
	h.AddFile(config.DefaultConfigPath, ""+
		"bdfs=0000:03:00.0,0000:04:00.0\n"+
		"vfs.0000:03:00.0=8\n"+
		"vfs.0000:04:00.0=4\n"+
		"type.0000:03:00.0=943\n"+
		"type.0000:04:00.0=1521\n")
	h.AddFile("/sys/bus/pci/devices/0000:03:00.0/ari_enabled", "1\n")
	h.AddFile("/sys/bus/pci/devices/0000:03:00.0/sriov_totalvfs", "8\n")
	h.AddFile("/sys/bus/pci/devices/0000:03:00.0/sriov_numvfs", "8\n")
	h.AddFile("/sys/bus/pci/devices/0000:03:00.0/sriov_offset", "4\n")
	h.AddFile("/sys/bus/pci/devices/0000:03:00.0/sriov_stride", "1\n")
	h.AddFile("/sys/bus/pci/devices/0000:04:00.0/ari_enabled", "1\n")
	h.AddFile("/sys/module/geforce_sriov/refcnt", "0\n")
	h.AddFile("/sys/module/geforce_sriov/parameters/hw_totalvfs", "0000:03:00.0=1,0000:04:00.0=1\n")
	h.AddFile("/sys/module/geforce_sriov/parameters/vfcount_bdfs", "0000:03:00.0,0000:04:00.0\n")

	var out, errBuf bytes.Buffer
	rc := RunStatusArgs(context.Background(), h, "0.6.4", []string{"--verbose"}, &out, &errBuf)
	if rc != ExitOK {
		t.Fatalf("status --verbose rc=%d stderr=%s", rc, errBuf.String())
	}
	vtext := out.String()
	// Slice out Ada 0000:03:00.0 GPU details block specifically so assertions target Ada directly.
	adaIdx := strings.Index(vtext, "  0000:03:00.0 (")
	bwIdx := strings.Index(vtext, "  0000:04:00.0 (")
	if adaIdx < 0 || bwIdx <= adaIdx {
		t.Fatalf("expected both Ada and Blackwell GPU detail blocks:\n%s", vtext)
	}
	adaBlock := vtext[adaIdx:bwIdx]
	for _, want := range []string{
		"VFs: 8 active / 8 configured (max 32)",
		"sriov_totalvfs: 8 (hw_totalvfs: 1)",
		"ARI: enabled (8-bit)",
		"vfcount:    active - raises TotalVFs to 8",
	} {
		if !strings.Contains(adaBlock, want) {
			t.Errorf("Ada ARI status --verbose missing %q:\n%s", want, adaBlock)
		}
	}
	for _, forbidden := range []string{
		"(max 4)",
		"raises TotalVFs to 4",
	} {
		if strings.Contains(adaBlock, forbidden) {
			t.Errorf("Ada ARI status --verbose must not contradict itself with %q:\n%s", forbidden, adaBlock)
		}
	}
}

func TestReadHostGB20xGFXPWFIState_RealGFXPAndForcedWFI(t *testing.T) {
	cases := []struct {
		val         string
		wantActive  bool
		wantExplOff bool
	}{
		{"1\n", true, false},     // default: Real-GFXP PE_FIRO tail-slicing + automatic WFI fallback
		{"2\n", true, false},     // A/B mode: forced WFI fallback
		{"0\n", false, true},     // explicitly disabled
		{"N\n", false, true},     // boolean false spelling
		{"false\n", false, true}, // boolean false spelling
	}
	for _, tc := range cases {
		h := sys.NewFakeHost()
		h.AddFile("/sys/module/nvidia/parameters/gs_gb20x_gfxp_wfi", tc.val)
		active, explOff := readHostGB20xGFXPWFIState(h)
		if active != tc.wantActive || explOff != tc.wantExplOff {
			t.Errorf("gs_gb20x_gfxp_wfi=%q -> (active=%v, explOff=%v), want (%v, %v)",
				strings.TrimSpace(tc.val), active, explOff, tc.wantActive, tc.wantExplOff)
		}
	}
	hMissing := sys.NewFakeHost()
	if active, explOff := readHostGB20xGFXPWFIState(hMissing); active || explOff {
		t.Errorf("missing gs_gb20x_gfxp_wfi -> (active=%v, explOff=%v), want (false, false)", active, explOff)
	}
}

func TestAuditFix2_CheckHostDisplayGPU_SeverityAndMessage(t *testing.T) {
	h := sys.NewFakeHost()
	bootBDF, _ := devices.ParsePF("0000:03:00.0")
	dispBDF, _ := devices.ParsePF("0000:04:00.0")

	// 03:00.0 is BootVGA, 04:00.0 is non-BootVGA explicitly selected via host_display_gpu.
	for _, spec := range []struct {
		bdf  string
		dev  string
		boot string
		vf   string
	}{
		{"0000:03:00.0", "0x2783", "1", "0000:03:00.4"},
		{"0000:04:00.0", "0x2d04", "0", "0000:04:00.2"},
	} {
		h.AddFile("/sys/bus/pci/devices/"+spec.bdf+"/vendor", "0x10de\n")
		h.AddFile("/sys/bus/pci/devices/"+spec.bdf+"/device", spec.dev+"\n")
		h.AddFile("/sys/bus/pci/devices/"+spec.bdf+"/boot_vga", spec.boot+"\n")
		h.AddFile("/sys/bus/pci/devices/"+spec.bdf+"/sriov_numvfs", "1\n")
		h.AddSymlink("/sys/bus/pci/devices/"+spec.bdf+"/driver", "/sys/bus/pci/drivers/nvidia")
		h.AddSymlink("/sys/bus/pci/devices/"+spec.bdf+"/virtfn0", "../"+spec.vf)
		h.AddFile("/sys/bus/pci/devices/"+spec.vf+"/vendor", "0x10de\n")
	}

	// Case 1: host_display_gpu=04:00.0 (non-BootVGA), host_cuda=off, 04:00.0 has equal-share -> FAIL "host display GPU".
	h.AddFile(config.DefaultConfigPath,
		"bdfs=0000:03:00.0,0000:04:00.0\n"+
			"vfs=1\n"+
			"host_display=desktop\n"+
			"host_display_gpu=0000:04:00.0\n"+
			"host_cuda=off\n"+
			"scheduler.0000:04:00.0=equal-share\n")
	res1 := EvaluateCheck(context.Background(), h, CheckOptions{})
	sawDispFail := false
	for _, it := range res1.Items {
		if it.Subject == dispBDF.String() {
			if !it.OK && !it.Warn && strings.Contains(it.Detail, "host display GPU has configured equal-share") {
				sawDispFail = true
			}
			if strings.Contains(it.Detail, "host CUDA GPU") {
				t.Fatalf("non-BootVGA host_display_gpu with host_cuda=off must NOT emit 'host CUDA GPU' warning: %+v", it)
			}
		}
	}
	if !sawDispFail {
		t.Fatalf("expected FAIL for equal-share on non-BootVGA host_display_gpu %s; items=%+v", dispBDF, res1.Items)
	}

	// Case 2: BootVGA 03:00.0 excluded by host_display_gpu=04:00.0, host_cuda=on, 03:00.0 has equal-share -> WARN "host CUDA GPU" (not FAIL).
	h.AddFile(config.DefaultConfigPath,
		"bdfs=0000:03:00.0,0000:04:00.0\n"+
			"vfs=1\n"+
			"host_display=desktop\n"+
			"host_display_gpu=0000:04:00.0\n"+
			"host_cuda=on\n"+
			"scheduler.0000:03:00.0=equal-share\n")
	res2 := EvaluateCheck(context.Background(), h, CheckOptions{})
	sawCUDAWarn := false
	for _, it := range res2.Items {
		if it.Subject == bootBDF.String() && strings.Contains(it.Detail, "equal-share") {
			if !it.Warn {
				t.Fatalf("BootVGA excluded by host_display_gpu must NOT emit display FAIL: %+v", it)
			}
			if strings.Contains(it.Detail, "host CUDA GPU has configured equal-share") {
				sawCUDAWarn = true
			}
		}
	}
	if !sawCUDAWarn {
		t.Fatalf("expected WARN for host CUDA on BootVGA excluded by host_display_gpu; items=%+v", res2.Items)
	}
}

func TestAuditFix2_UninstallRemovesSELinuxFcontextAndLinkManifest(t *testing.T) {
	h := sys.NewFakeHost()
	h.AddFile("/sys/fs/selinux/enforce", "1\n")
	h.LookPaths["semanage"] = "/usr/sbin/semanage"
	h.AddFile(vm.LibvirtHookDropIn, "#!/bin/sh\n# "+vm.LibvirtHookMarker+"\n")
	h.AddFile(vm.DefaultGuestISOPath, "iso-bytes")

	var deletedPatterns []string
	h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
		if name == "semanage" && len(args) == 3 && args[0] == "fcontext" && args[1] == "-d" {
			deletedPatterns = append(deletedPatterns, args[2])
			return sys.ExecResult{ExitCode: 0}, nil
		}
		return sys.ExecResult{ExitCode: 0}, nil
	}

	var out, errOut bytes.Buffer
	removeManagedLibvirtHooks(context.Background(), h, false, &out, &errOut)
	removeGuestToolsISOAndRecord(context.Background(), h, nil, false, &out, &errOut)

	wantHook := `/etc/libvirt/hooks/qemu\.d/geforce-sriov`
	wantISO := `/var/lib/geforce-sriov/guest-tools\.iso`
	gotHook, gotISO := false, false
	for _, p := range deletedPatterns {
		if p == wantHook {
			gotHook = true
		}
		if p == wantISO {
			gotISO = true
		}
	}
	if !gotHook || !gotISO {
		t.Fatalf("expected semanage fcontext -d for %q and %q, got %v", wantHook, wantISO, deletedPatterns)
	}

	// Verify removeManifestOwnedFiles handles "link:<target>" entries cleanly.
	h.AddSymlink("/usr/lib/x86_64-linux-gnu/libmatch.so.1", "libmatch.so.580.159.01")
	h.AddSymlink("/usr/lib/x86_64-linux-gnu/libchanged.so.1", "libother.so.999")
	m := config.Manifest{
		Entries: []config.ManifestEntry{
			{Path: "/usr/lib/x86_64-linux-gnu/libmatch.so.1", SHA256: "link:libmatch.so.580.159.01"},
			{Path: "/usr/lib/x86_64-linux-gnu/libchanged.so.1", SHA256: "link:libchanged.so.580.159.01"},
		},
	}
	h.AddFileBytes(config.InstalledFilesPath, config.FormatManifest(m), 0o644)
	out.Reset()
	removeManifestOwnedFiles(h, false, &out, &errOut)
	if _, err := h.Lstat("/usr/lib/x86_64-linux-gnu/libmatch.so.1"); err == nil {
		t.Fatalf("expected matching link: manifest entry removed")
	}
	if _, err := h.Lstat("/usr/lib/x86_64-linux-gnu/libchanged.so.1"); err != nil {
		t.Fatalf("expected modified link: manifest entry kept, got err=%v", err)
	}
}
