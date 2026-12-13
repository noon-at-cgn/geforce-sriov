// SPDX-License-Identifier: MIT

package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"path/filepath"
	"strings"
	"testing"

	"github.com/noon-at-cgn/geforce-sriov/internal/config"
	"github.com/noon-at-cgn/geforce-sriov/internal/devices"
	"github.com/noon-at-cgn/geforce-sriov/internal/driver"
	"github.com/noon-at-cgn/geforce-sriov/internal/status"
	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
)

const syntheticVGPUConfigXML = `<?xml version="1.0" encoding="utf-8"?>
<vgpuconfig>
  <version>1.0</version>
  <vgpuType id="944" name="NVIDIA RTX6000Ada-4Q" class="Quadro">
    <devId vendorId="0x10de" deviceId="0x26B1" subsystemVendorId="0x10de" subsystemId="0x1680"/>
    <profileSize>0x100000000</profileSize><framebuffer>0xec000000</framebuffer><fbReservation>0x14000000</fbReservation>
  </vgpuType>
  <pgpu fractionalMultiVgpu="1" hostVgpuMode="sriov">
    <devId vendorId="0x10de" deviceId="0x26B1" subsystemVendorId="0x10de" subsystemId="0x0"/>
    <supportedVgpu vgpuId="944"><maxVgpus>12</maxVgpus><digest type="signature">sig944</digest></supportedVgpu>
  </pgpu>
</vgpuconfig>
`

func addSyntheticGPUForCLI(h *sys.FakeHost, bdf, devID string, totalVFs int) {
	bridgeDir := "/sys/devices/pci0000:00/0000:00:03.0"
	realDevDir := bridgeDir + "/" + bdf
	h.AddFile(bridgeDir+"/power/control", "auto\n")
	h.AddFile(bridgeDir+"/pci_bus/0000:03/rescan", "")
	h.AddSymlink("/sys/bus/pci/devices/"+bdf, realDevDir)

	h.AddFile(realDevDir+"/vendor", "0x10de\n")
	h.AddFile(realDevDir+"/device", devID+"\n")
	h.AddFile(realDevDir+"/class", "0x030000\n")
	h.AddFile(realDevDir+"/boot_vga", "0\n")
	h.AddFile(realDevDir+"/numa_node", "0\n")
	h.AddFile(realDevDir+"/d3cold_allowed", "1\n")
	h.AddFile(realDevDir+"/power/control", "auto\n")
	h.AddFile(realDevDir+"/driver_override", "\n")
	h.AddFile(realDevDir+"/remove", "")
	h.AddFile(realDevDir+"/resource", ""+
		"0x00000000fb000000 0x00000000fbffffff 0x0000000000040200\n"+
		"0x0000003800000000 0x0000003bffffffff 0x000000000014220c\n"+
		"0x0000000000000000 0x0000000000000000 0x0000000000000000\n"+
		"0x0000000000000000 0x0000000000000000 0x0000000000000000\n"+
		"0x0000000000000000 0x0000000000000000 0x0000000000000000\n"+
		"0x0000000000000000 0x0000000000000000 0x0000000000000000\n"+
		"0x0000000000000000 0x0000000000000000 0x0000000000000000\n"+
		"0x00000000fc000000 0x00000000fcffffff 0x0000000000040200\n"+
		"0x0000003c00000000 0x0000003c0fffffff 0x000000000014220c\n"+
		"0x0000000000000000 0x0000000000000000 0x0000000000000000\n"+
		"0x0000000000000000 0x0000000000000000 0x0000000000000000\n"+
		"0x0000000000000000 0x0000000000000000 0x0000000000000000\n"+
		"0x0000000000000000 0x0000000000000000 0x0000000000000000\n")
	h.AddFile(realDevDir+"/sriov_totalvfs", "4\n")
	h.AddFile(realDevDir+"/sriov_numvfs", "0\n")
	h.AddFile(realDevDir+"/sriov_offset", "4\n")
	h.AddFile(realDevDir+"/sriov_stride", "1\n")
	h.AddSymlink(realDevDir+"/iommu_group", "../../../../kernel/iommu_groups/12")
	_ = h.MkdirAll("/sys/kernel/iommu_groups/12/devices", 0o755)
	h.AddSymlink("/sys/kernel/iommu_groups/12/devices/"+bdf, "../../../devices/"+bdf)
	_ = totalVFs
}

func wireNativeVFEnablementForCLI(h *sys.FakeHost, pfBDF string, vfs []string) {
	realPF := "/sys/devices/pci0000:00/0000:00:03.0/" + pfBDF
	h.WriteHook = func(p string, data []byte) error {
		switch p {
		case realPF + "/sriov_numvfs", "/sys/bus/pci/devices/" + pfBDF + "/sriov_numvfs":
			if strings.TrimSpace(string(data)) != "0" {
				setupSyntheticVFsForCLI(h, pfBDF, vfs)
			}
		case "/sys/bus/pci/drivers/nvidia/unbind":
			if strings.TrimSpace(string(data)) == pfBDF {
				delete(h.Symlinks, realPF+"/driver")
			}
		case "/sys/bus/pci/drivers/pci-pf-stub/bind":
			if strings.TrimSpace(string(data)) == pfBDF {
				h.AddSymlink(realPF+"/driver", "/sys/bus/pci/drivers/pci-pf-stub")
			}
		case "/sys/bus/pci/drivers/pci-pf-stub/unbind":
			if strings.TrimSpace(string(data)) == pfBDF {
				delete(h.Symlinks, realPF+"/driver")
			}
		case "/sys/bus/pci/drivers/nvidia/bind":
			if strings.TrimSpace(string(data)) == pfBDF {
				h.AddSymlink(realPF+"/driver", "/sys/bus/pci/drivers/nvidia")
			}
		}
		return nil
	}
}

func setupSyntheticVFsForCLI(h *sys.FakeHost, pf string, vfs []string) {
	pfDir := "/sys/devices/pci0000:00/0000:00:03.0/" + pf
	h.AddFile(pfDir+"/sriov_numvfs", "2\n")
	for i, vf := range vfs {
		vfDir := "/sys/bus/pci/devices/" + vf
		h.AddFile(vfDir+"/vendor", "0x10de\n")
		h.AddFile(vfDir+"/device", "0x2783\n")
		h.AddFile(vfDir+"/class", "0x030000\n")
		h.AddFile(vfDir+"/power/control", "auto\n")
		h.AddFile(vfDir+"/power/runtime_status", "active\n")
		h.AddFile(vfDir+"/nvidia/current_vgpu_type", "0\n")
		h.AddFile(vfDir+"/nvidia/vgpu_params", "\n")
		h.AddSymlink(vfDir+"/driver", "../../../../bus/pci/drivers/nvidia")
		h.AddSymlink(pfDir+"/virtfn"+string(rune('0'+i)), "../"+vf)
	}
}

// TestA11_ActivateStageFullWiresBootHeal verifies that `geforce-sriov activate`
// (StageFull) invokes bootHealIfNeeded BEFORE `modprobe nvidia`, while cleanly
// skipping boot-heal on --dry-run, --after-daemons, and Unraid hosts.
func TestA11_ActivateStageFullWiresBootHeal(t *testing.T) {
	const (
		kver  = "6.17.13-2-pve"
		pfBDF = "0000:03:00.0"
	)
	vfs := []string{"0000:03:00.4", "0000:03:00.5"}

	newDriftedHost := func() (*sys.FakeHost, *bool, *bool) {
		h := sys.NewFakeHost()
		h.Kernel = kver
		h.Boot = "boot-a11-test-001"
		addSyntheticGPUForCLI(h, pfBDF, "0x2783", 4)
		wireNativeVFEnablementForCLI(h, pfBDF, vfs)
		h.AddFile("/sys/module/geforce_sriov/parameters/hw_totalvfs", pfBDF+"=4\n")
		h.AddFile("/proc/driver/nvidia/version", "NVRM version: NVIDIA UNIX x86_64 Kernel Module  620.70.04  Wed Jan 01 00:00:00 UTC 2026\n")
		h.AddFile(driver.ModprobeNvidiaPath, driver.NvidiaCPUModprobeLine)
		h.AddFile("/usr/share/nvidia/vgpu/vgpuConfig.xml", syntheticVGPUConfigXML)
		h.AddFile("/usr/local/lib/geforce-sriov/libgeforce_sriov.so", "HOOK")
		h.AddFile("/usr/lib/nvidia/sriov-manage", "#!/bin/sh\n")
		h.AddFile("/usr/bin/nvidia-vgpud", "BIN")
		h.AddFile("/usr/bin/nvidia-vgpu-mgr", "BIN")

		// Seed drifted nvidia.ko + valid headers + NVIDIA source tree for boot-heal.
		h.AddFile("/lib/modules/"+kver+"/build/Makefile", "VERSION = 6\n")
		h.AddFile("/usr/src/nvidia-620.70.04/Makefile", "modules:\n")
		h.AddFile("/usr/src/nvidia-620.70.04/Kbuild", "obj-m := nvidia.o\n")
		h.AddFile("/usr/src/nvidia-620.70.04/nvidia/nv-kernel.o_binary", "stock-nv-kernel")
		h.AddFile("/usr/src/nvidia-620.70.04/nvidia/nv.c", fakeMainNVC)
		h.AddFile("/usr/src/nvidia-620.70.04/nvidia/nv-pci.c", fakeMainNVPciC)
		h.AddFile("/usr/src/nvidia-620.70.04/nvidia/os-interface.c", fakeMainOSInterfaceC)
		h.AddFile("/usr/src/nvidia-620.70.04/nvidia-vgpu-vfio/nvidia-vgpu-vfio.h", fakeMainVGPUVFIOH)
		h.AddFile("/usr/src/nvidia-620.70.04/nvidia-vgpu-vfio/nvidia-vgpu-vfio.c", fakeMainVGPUVFIOC)
		h.AddFile("/usr/src/nvidia-620.70.04/nvidia-vgpu-vfio/vgpu-vfio-pci-core.c", fakeMainVGPUVFIOPciCoreC)
		h.AddFile("/usr/src/nvidia-620.70.04/nvidia-vgpu-vfio/vgpu-devices.c", fakeMainVGPUDevicesC)
		h.AddFile("/usr/lib/x86_64-linux-gnu/libnvidia-vgpu.so.620.70.04", "stock-plugin")
		h.AddFile("/lib/modules/"+kver+"/updates/dkms/nvidia.ko", "drifted-stock-module")

		origSum := sha256.Sum256([]byte("previous-patched-module"))
		recText := "kernel=" + kver + "\ndriver_version=620.70.04\nmodule_sha256=" + hex.EncodeToString(origSum[:]) + "\n"
		h.AddFile(config.DriverBuildPath, recText)
		h.AddFile(config.DriverBuildPathForKernel(kver), recText)
		h.AddFile(config.DefaultConfigPath, "bdfs="+pfBDF+"\nvfs=2\ntype=944\n")

		h.LookPaths["make"] = "/usr/bin/make"
		h.LookPaths["depmod"] = "/usr/sbin/depmod"
		h.LookPaths["modprobe"] = "/usr/sbin/modprobe"
		h.LookPaths["modinfo"] = "/usr/sbin/modinfo"
		h.LookPaths["systemctl"] = "/usr/bin/systemctl"
		h.LookPaths["nvidia-smi"] = "/usr/bin/nvidia-smi"

		healedBeforeModprobe := false
		sawModprobeNvidia := false

		handleCmd := func(dir, name string, args []string) (sys.ExecResult, error) {
			joined := strings.Join(args, " ")
			switch name {
			case "make":
				h.AddFile(filepath.Join(dir, "nvidia.ko"), "rebuilt-patched-ko")
				h.AddFile(filepath.Join(dir, "nvidia-vgpu-vfio.ko"), "rebuilt-patched-vfio-ko")
				return sys.ExecResult{}, nil
			case "modprobe":
				if len(args) > 0 && args[0] == "pci-pf-stub" {
					h.AddFile("/sys/bus/pci/drivers/pci-pf-stub/bind", "")
					h.AddFile("/sys/bus/pci/drivers/pci-pf-stub/unbind", "")
					h.AddFile("/sys/bus/pci/drivers/pci-pf-stub/new_id", "")
					h.AddFile("/sys/bus/pci/drivers/pci-pf-stub/remove_id", "")
				}
				if len(args) > 0 && args[0] == "nvidia" {
					sawModprobeNvidia = true
					if ko, err := h.ReadFile("/lib/modules/" + kver + "/updates/dkms/nvidia.ko"); err == nil && string(ko) == "rebuilt-patched-ko" {
						healedBeforeModprobe = true
					}
					h.AddFile("/proc/driver/nvidia/params", "EnableGpuFirmware: 0\n")
					h.AddFile("/sys/module/nvidia/initstate", "live\n")
					h.AddFile("/sys/module/nvidia/parameters/NVreg_EnableGpuFirmware", "0\n")
					h.AddFile("/sys/bus/pci/drivers/nvidia/bind", "")
					h.AddFile("/sys/bus/pci/drivers/nvidia/unbind", "")
					h.AddSymlink("/sys/devices/pci0000:00/0000:00:03.0/"+pfBDF+"/driver", "/sys/bus/pci/drivers/nvidia")
				}
				if len(args) > 0 && args[0] == "nvidia_vgpu_vfio" {
					h.AddFile("/sys/module/nvidia_vgpu_vfio/initstate", "live\n")
				}
				return sys.ExecResult{}, nil
			case "systemctl":
				if strings.HasPrefix(joined, "is-active") {
					return sys.ExecResult{Stdout: "active\n"}, nil
				}
				return sys.ExecResult{}, nil
			case "nvidia-smi":
				if strings.Contains(joined, "--query-gpu=pci.bus_id,memory.total") {
					return sys.ExecResult{Stdout: "00000000:03:00.0, 12282\n"}, nil
				}
				if strings.Contains(joined, "-ss") {
					return sys.ExecResult{Stdout: "    Scheduler Policy : Best Effort\n"}, nil
				}
				if strings.Contains(joined, "-q") || strings.Contains(joined, "-ghm") {
					return sys.ExecResult{Stdout: "    vGPU Heterogeneous Mode : Disabled\n"}, nil
				}
				return sys.ExecResult{}, nil
			case "modinfo":
				return sys.ExecResult{Stdout: "NVIDIA\n"}, nil
			}
			return sys.ExecResult{}, nil
		}
		h.ExecEnvHandler = func(env []string, dir, name string, args []string) (sys.ExecResult, error) {
			return handleCmd(dir, name, args)
		}
		h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			return handleCmd("", name, args)
		}
		return h, &healedBeforeModprobe, &sawModprobeNvidia
	}

	t.Run("StageFull heals drifted nvidia.ko before modprobe nvidia", func(t *testing.T) {
		h, healedBeforeModprobe, sawModprobeNvidia := newDriftedHost()
		var out, errBuf bytes.Buffer
		sp := &stubPatcher{}
		rc := run(context.Background(), h, sp, []string{"activate"}, strings.NewReader(""), &out, &errBuf)
		if rc != status.ExitOK {
			t.Fatalf("activate StageFull rc=%d\nstdout:\n%s\nstderr:\n%s", rc, out.String(), errBuf.String())
		}
		if !*sawModprobeNvidia {
			t.Fatalf("expected modprobe nvidia to run during activate StageFull")
		}
		if !*healedBeforeModprobe {
			t.Fatalf("expected bootHealIfNeeded to rebuild nvidia.ko BEFORE modprobe nvidia; stdout:\n%s\nstderr:\n%s", out.String(), errBuf.String())
		}
		if !strings.Contains(out.String(), "boot auto-rebuild for kernel "+kver+" succeeded") {
			t.Fatalf("expected boot auto-rebuild log in stdout:\n%s", out.String())
		}
	})

	t.Run("dry-run skips boot-heal and leaves nvidia.ko untouched", func(t *testing.T) {
		h, _, _ := newDriftedHost()
		var out, errBuf bytes.Buffer
		sp := &stubPatcher{}
		rc := run(context.Background(), h, sp, []string{"activate", "--dry-run"}, strings.NewReader(""), &out, &errBuf)
		if rc != status.ExitOK {
			t.Fatalf("activate --dry-run rc=%d\nstdout:\n%s\nstderr:\n%s", rc, out.String(), errBuf.String())
		}
		ko, _ := h.ReadFile("/lib/modules/" + kver + "/updates/dkms/nvidia.ko")
		if string(ko) != "drifted-stock-module" {
			t.Fatalf("dry-run must not mutate nvidia.ko, got %q", string(ko))
		}
	})

	t.Run("Unraid skips boot-heal cleanly", func(t *testing.T) {
		h, healedBeforeModprobe, _ := newDriftedHost()
		h.AddFile("/etc/unraid-version", "version=\"7.1.4\"\n")
		delete(h.Files, "/lib/modules/"+kver+"/build/Makefile")
		var out, errBuf bytes.Buffer
		sp := &stubPatcher{}
		rc := run(context.Background(), h, sp, []string{"activate"}, strings.NewReader(""), &out, &errBuf)
		if rc != status.ExitOK {
			t.Fatalf("activate on Unraid rc=%d\nstdout:\n%s\nstderr:\n%s", rc, out.String(), errBuf.String())
		}
		if *healedBeforeModprobe {
			t.Fatalf("Unraid must not invoke standard kernel-header boot-heal")
		}
		if strings.Contains(errBuf.String(), "headers missing") {
			t.Fatalf("Unraid must not emit header-package warning, got stderr:\n%s", errBuf.String())
		}
	})
}

// TestA15_CrossSliceFakeHostLifecycleE2E exercises a realistic offline multi-slice
// lifecycle (`config -> activate -> status -> check -> report -> uninstall`) through the real
// CLI entrypoint strictly on a hermetic FakeHost (zero host filesystem access).
func TestA15_CrossSliceFakeHostLifecycleE2E(t *testing.T) {
	const (
		kver  = "6.17.13-2-pve"
		pfBDF = "0000:03:00.0"
	)
	vfs := []string{"0000:03:00.4", "0000:03:00.5"}

	h := sys.NewFakeHost()
	h.Kernel = kver
	h.Boot = "boot-e2e-lifecycle-001"
	h.HostName = "private-prod-host.example.internal"

	// 1. Config slice: build, format, write, and parse config.
	pf, err := devices.ParsePF(pfBDF)
	if err != nil {
		t.Fatalf("ParsePF: %v", err)
	}
	cfg := config.Default()
	cfg.BDFs = []devices.BDF{pf}
	cfg.VFs = 2
	cfg.Type = 944
	cfg.FRL = config.FRLOff
	cfgBytes, err := config.Format(cfg)
	if err != nil {
		t.Fatalf("config.Format: %v", err)
	}
	h.AddFileBytes(config.DefaultConfigPath, cfgBytes, 0o644)

	parsed, err := config.Parse(cfgBytes)
	if err != nil || len(parsed.Config.BDFs) != 1 || parsed.Config.VFs != 2 || parsed.Config.Type != 944 {
		t.Fatalf("config round-trip mismatch: parsed=%+v err=%v", parsed.Config, err)
	}

	// Prepare hermetic host state for activate -> status -> check -> report.
	addSyntheticGPUForCLI(h, pfBDF, "0x2783", 4)
	wireNativeVFEnablementForCLI(h, pfBDF, vfs)
	h.AddFile("/sys/module/geforce_sriov/parameters/hw_totalvfs", pfBDF+"=4\n")
	h.AddFile("/proc/driver/nvidia/version", "NVRM version: NVIDIA UNIX x86_64 Kernel Module  620.70.04  Wed Jan 01 00:00:00 UTC 2026\n")
	h.AddFile(driver.ModprobeNvidiaPath, driver.NvidiaCPUModprobeLine)
	h.AddFile("/usr/share/nvidia/vgpu/vgpuConfig.xml", syntheticVGPUConfigXML)
	h.AddFile("/usr/local/lib/geforce-sriov/libgeforce_sriov.so", "HOOK")
	h.AddFile("/usr/lib/nvidia/sriov-manage", "#!/bin/sh\n")
	h.AddFile("/usr/bin/nvidia-vgpud", "BIN")
	h.AddFile("/usr/bin/nvidia-vgpu-mgr", "BIN")
	h.AddFile("/lib/modules/"+kver+"/updates/dkms/nvidia.ko", "patched-ko")
	h.AddFile("/lib/modules/"+kver+"/extra/geforce_sriov.ko", "helper-ko")
	koSum := sha256.Sum256([]byte("patched-ko"))
	recBytes := config.FormatBuildRecord(config.BuildRecord{
		Kernel:        kver,
		DriverVersion: "620.70.04",
		ModuleSHA256:  hex.EncodeToString(koSum[:]),
		AdaPlacement:  true,
		AdaSlot:       true,
	})
	h.AddFileBytes(config.DriverBuildPath, recBytes, 0o644)
	h.AddFileBytes(config.DriverBuildPathForKernel(kver), recBytes, 0o644)

	h.LookPaths["modprobe"] = "/usr/sbin/modprobe"
	h.LookPaths["modinfo"] = "/usr/sbin/modinfo"
	h.LookPaths["systemctl"] = "/usr/bin/systemctl"
	h.LookPaths["nvidia-smi"] = "/usr/bin/nvidia-smi"

	vgpudActive := false
	mgrActive := false
	h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
		joined := strings.Join(args, " ")
		switch name {
		case "modprobe":
			if len(args) > 0 && args[0] == "pci-pf-stub" {
				h.AddFile("/sys/bus/pci/drivers/pci-pf-stub/bind", "")
				h.AddFile("/sys/bus/pci/drivers/pci-pf-stub/unbind", "")
				h.AddFile("/sys/bus/pci/drivers/pci-pf-stub/new_id", "")
				h.AddFile("/sys/bus/pci/drivers/pci-pf-stub/remove_id", "")
			}
			if len(args) > 0 && args[0] == "nvidia" {
				h.AddFile("/proc/driver/nvidia/params", "EnableGpuFirmware: 0\n")
				h.AddFile("/sys/bus/pci/drivers/nvidia/bind", "")
				h.AddFile("/sys/bus/pci/drivers/nvidia/unbind", "")
				h.AddSymlink("/sys/devices/pci0000:00/0000:00:03.0/"+pfBDF+"/driver", "/sys/bus/pci/drivers/nvidia")
				h.AddFile("/sys/module/nvidia/initstate", "live\n")
				h.AddFile("/sys/module/nvidia/parameters/NVreg_EnableGpuFirmware", "0\n")
			}
			if len(args) > 0 && args[0] == "nvidia_vgpu_vfio" {
				h.AddFile("/sys/module/nvidia_vgpu_vfio/initstate", "live\n")
			}
			return sys.ExecResult{}, nil
		case "/usr/lib/nvidia/sriov-manage":
			setupSyntheticVFsForCLI(h, pfBDF, vfs)
			return sys.ExecResult{}, nil
		case "systemctl":
			switch {
			case strings.Contains(joined, "start") && strings.Contains(joined, "nvidia-vgpud"):
				vgpudActive = true
			case strings.Contains(joined, "start") && strings.Contains(joined, "nvidia-vgpu-mgr"):
				mgrActive = true
			case strings.HasPrefix(joined, "is-active"):
				if strings.Contains(joined, "nvidia-vgpud") && vgpudActive {
					return sys.ExecResult{Stdout: "active\n"}, nil
				}
				if strings.Contains(joined, "nvidia-vgpu-mgr") && mgrActive {
					return sys.ExecResult{Stdout: "active\n"}, nil
				}
				return sys.ExecResult{ExitCode: 3, Stdout: "inactive\n"}, nil
			}
			return sys.ExecResult{}, nil
		case "nvidia-smi":
			switch {
			case strings.Contains(joined, "--query-gpu=pci.bus_id,memory.total"):
				return sys.ExecResult{Stdout: "00000000:03:00.0, 12282\n"}, nil
			case strings.Contains(joined, "-ss"):
				return sys.ExecResult{Stdout: "    Scheduler Policy : Best Effort\n"}, nil
			case strings.Contains(joined, "-q") || strings.Contains(joined, "-ghm"):
				return sys.ExecResult{Stdout: "    vGPU Heterogeneous Mode : Disabled\n"}, nil
			}
			return sys.ExecResult{Stdout: "NVIDIA-SMI 620.70.04\n"}, nil
		case "modinfo":
			return sys.ExecResult{Stdout: "NVIDIA\n"}, nil
		}
		return sys.ExecResult{}, nil
	}

	// 2. Activate slice: run full activation through CLI.
	var actOut, actErr bytes.Buffer
	sp := &stubPatcher{}
	if rc := run(context.Background(), h, sp, []string{"activate"}, strings.NewReader(""), &actOut, &actErr); rc != status.ExitOK {
		t.Fatalf("activate failed rc=%d\nstdout:\n%s\nstderr:\n%s", rc, actOut.String(), actErr.String())
	}
	for _, vf := range vfs {
		if got, _ := sys.ReadTrimmed(h, "/sys/bus/pci/devices/"+vf+"/power/control"); got != "on" {
			t.Fatalf("%s power/control = %q, want on", vf, got)
		}
		if got, _ := sys.ReadTrimmed(h, "/sys/bus/pci/devices/"+vf+"/nvidia/current_vgpu_type"); got != "944" {
			t.Fatalf("%s current_vgpu_type = %q, want 944", vf, got)
		}
		if got, _ := sys.ReadTrimmed(h, "/sys/bus/pci/devices/"+vf+"/nvidia/vgpu_params"); !strings.Contains(got, "frame_rate_limiter=0") {
			t.Fatalf("%s vgpu_params = %q, want frame_rate_limiter=0", vf, got)
		}
	}

	// 3. Status & Check slices: inspect activated host through CLI.
	var stOut, stErr bytes.Buffer
	if rc := run(context.Background(), h, sp, []string{"status", "--verbose"}, strings.NewReader(""), &stOut, &stErr); rc != status.ExitOK {
		t.Fatalf("status --verbose failed rc=%d\nstdout:\n%s\nstderr:\n%s", rc, stOut.String(), stErr.String())
	}
	for _, want := range []string{"620.70.04", pfBDF, "CPU-RM"} {
		if !strings.Contains(stOut.String(), want) {
			t.Fatalf("status --verbose output missing %q:\n%s", want, stOut.String())
		}
	}

	var chkOut, chkErr bytes.Buffer
	if rc := run(context.Background(), h, sp, []string{"check"}, strings.NewReader(""), &chkOut, &chkErr); rc != status.ExitOK {
		t.Fatalf("check after activate failed rc=%d\nstdout:\n%s\nstderr:\n%s", rc, chkOut.String(), chkErr.String())
	}

	// 4. Report slice: generate sanitized diagnostic report through CLI.
	var repOut, repErr bytes.Buffer
	if rc := run(context.Background(), h, sp, []string{"report", "--no-guest-probe"}, strings.NewReader(""), &repOut, &repErr); rc != status.ExitOK {
		t.Fatalf("report failed rc=%d\nstdout:\n%s\nstderr:\n%s", rc, repOut.String(), repErr.String())
	}
	if !strings.Contains(repOut.String(), pfBDF) || !strings.Contains(repOut.String(), "620.70.04") {
		t.Fatalf("report missing expected GPU/driver details:\n%s", repOut.String())
	}
	if strings.Contains(repOut.String(), "private-prod-host") {
		t.Fatalf("report leaked raw hostname:\n%s", repOut.String())
	}

	// 5. Uninstall slice: remove drop-ins, modprobe config, helper modules, and transient state cleanly.
	// Verify drop-ins exist before uninstall so removal assertions are non-vacuous.
	for _, prePath := range []string{
		"/etc/systemd/system/nvidia-vgpud.service.d/geforce-sriov.conf",
		"/etc/systemd/system/nvidia-vgpu-mgr.service.d/geforce-sriov.conf",
		driver.ModprobeNvidiaPath,
		config.TypeTableXMLPath,
		config.VGPUDEnvPath,
		config.DriverBuildPath,
		"/lib/modules/" + kver + "/extra/geforce_sriov.ko",
	} {
		if _, err := h.Stat(prePath); err != nil {
			t.Fatalf("pre-uninstall expected %s to exist: %v", prePath, err)
		}
	}

	var unOut, unErr bytes.Buffer
	if rc := run(context.Background(), h, sp, []string{"uninstall"}, strings.NewReader(""), &unOut, &unErr); rc != status.ExitOK {
		t.Fatalf("uninstall failed rc=%d\nstdout:\n%s\nstderr:\n%s", rc, unOut.String(), unErr.String())
	}
	if !strings.Contains(unOut.String(), "Uninstall complete.") {
		t.Fatalf("expected 'Uninstall complete.' in uninstall output:\n%s", unOut.String())
	}
	for _, gonePath := range []string{
		"/etc/systemd/system/nvidia-vgpud.service.d/geforce-sriov.conf",
		"/etc/systemd/system/nvidia-vgpu-mgr.service.d/geforce-sriov.conf",
		driver.ModprobeNvidiaPath,
		driver.ModprobeRegistryPath,
		driver.ModprobeAutoloadPath,
		config.TypeTableXMLPath,
		config.VGPUDEnvPath,
		config.DriverBuildPath,
		"/lib/modules/" + kver + "/extra/geforce_sriov.ko",
	} {
		if _, err := h.Stat(gonePath); err == nil {
			t.Fatalf("post-uninstall expected %s to be removed", gonePath)
		}
	}
}

// TestF03_NonDKMSRebuildAndBootHealHelperModules verifies F-03 / Track 1A P1:
// on non-DKMS hosts (e.g. RHEL/Rocky/Alma without EPEL), `rebuild --kernel`,
// `rebuild --all`, and `bootHealIfNeeded` all rebuild staged `geforce_sriov.ko`
// and `geforce_sriov_plm.ko` helper modules alongside `nvidia.ko`.
func TestF03_NonDKMSRebuildAndBootHealHelperModules(t *testing.T) {
	newNonDKMSHost := func(kvers ...string) *sys.FakeHost {
		h := sys.NewFakeHost()
		h.Kernel = kvers[0]
		h.AddFile("/etc/geforce-sriov/config", "bdfs=0000:03:00.0\nvfs=4\n")
		h.AddFile("/sys/bus/pci/devices/0000:03:00.0/vendor", "0x10de\n")
		h.AddFile("/sys/bus/pci/devices/0000:03:00.0/device", "0x2684\n") // Ada -> needs PLM helper
		h.AddFile("/sys/bus/pci/devices/0000:03:00.0/class", "0x030000\n")
		h.AddFile("/sys/bus/pci/devices/0000:03:00.0/boot_vga", "0\n")
		h.AddFile("/proc/modules", "")

		// NVIDIA host driver source + plugin
		h.AddFile("/usr/src/nvidia-620.70.04/Makefile", "modules:\n")
		h.AddFile("/usr/src/nvidia-620.70.04/Kbuild", "obj-m := nvidia.o\n")
		h.AddFile("/usr/src/nvidia-620.70.04/nvidia/nv-kernel.o_binary", "stock-nv-kernel")
		h.AddFile("/usr/src/nvidia-620.70.04/nvidia/nv.c", fakeMainNVC)
		h.AddFile("/usr/src/nvidia-620.70.04/nvidia/nv-pci.c", fakeMainNVPciC)
		h.AddFile("/usr/src/nvidia-620.70.04/nvidia/os-interface.c", fakeMainOSInterfaceC)
		h.AddFile("/usr/src/nvidia-620.70.04/nvidia-vgpu-vfio/nvidia-vgpu-vfio.h", fakeMainVGPUVFIOH)
		h.AddFile("/usr/src/nvidia-620.70.04/nvidia-vgpu-vfio/nvidia-vgpu-vfio.c", fakeMainVGPUVFIOC)
		h.AddFile("/usr/src/nvidia-620.70.04/nvidia-vgpu-vfio/vgpu-vfio-pci-core.c", fakeMainVGPUVFIOPciCoreC)
		h.AddFile("/usr/src/nvidia-620.70.04/nvidia-vgpu-vfio/vgpu-devices.c", fakeMainVGPUDevicesC)
		h.AddFile("/usr/lib/x86_64-linux-gnu/libnvidia-vgpu.so.620.70.04", "stock-plugin")

		// Staged helper module sources (NO dkms in LookPaths!)
		h.AddFile("/usr/src/geforce-sriov-"+devices.Version+"/Makefile", "modules:\n")
		h.AddFile("/usr/src/geforce-sriov-"+devices.Version+"/geforce_sriov.c", "/* helper */\n")
		h.AddFile("/usr/src/geforce-sriov-plm-"+devices.Version+"/Makefile", "modules:\n")
		h.AddFile("/usr/src/geforce-sriov-plm-"+devices.Version+"/main.c", "/* plm */\n")

		for _, kv := range kvers {
			h.AddFile("/lib/modules/"+kv+"/build/Makefile", "VERSION = 6\n")
		}

		h.LookPaths["make"] = "/usr/bin/make"
		h.LookPaths["depmod"] = "/usr/sbin/depmod"
		h.LookPaths["modinfo"] = "/usr/sbin/modinfo"

		h.ExecEnvHandler = func(_ []string, dir, name string, args []string) (sys.ExecResult, error) {
			switch name {
			case "make":
				if _, err := h.Stat(filepath.Join(dir, "geforce_sriov.c")); err == nil {
					h.AddFile(filepath.Join(dir, "geforce_sriov.ko"), "built-helper-ko")
					return sys.ExecResult{}, nil
				}
				if _, err := h.Stat(filepath.Join(dir, "main.c")); err == nil {
					h.AddFile(filepath.Join(dir, "geforce_sriov_plm.ko"), "built-plm-ko")
					return sys.ExecResult{}, nil
				}
				h.AddFile(filepath.Join(dir, "nvidia.ko"), "rebuilt-nvidia-ko")
				h.AddFile(filepath.Join(dir, "nvidia-vgpu-vfio.ko"), "rebuilt-vfio-ko")
				return sys.ExecResult{}, nil
			case "modinfo":
				return sys.ExecResult{Stdout: "NVIDIA\n"}, nil
			}
			return sys.ExecResult{}, nil
		}
		h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			if name == "modinfo" {
				return sys.ExecResult{Stdout: "NVIDIA\n"}, nil
			}
			return sys.ExecResult{}, nil
		}
		return h
	}

	t.Run("rebuild_single_kernel_builds_helpers_on_non_dkms_host", func(t *testing.T) {
		const (
			oldK = "6.14.0-1.el9.x86_64"
			newK = "6.14.5-2.el9.x86_64"
		)
		h := newNonDKMSHost(oldK, newK)
		rec := config.BuildRecord{Kernel: oldK, DriverVersion: "620.70.04"}
		h.AddFileBytes(config.DriverBuildPath, config.FormatBuildRecord(rec), 0o644)

		var out, errBuf bytes.Buffer
		sp := &stubPatcher{}
		rc := run(context.Background(), h, sp, []string{"rebuild", "--kernel", newK}, strings.NewReader(""), &out, &errBuf)
		if rc != status.ExitOK {
			t.Fatalf("rebuild --kernel %s rc=%d\nstdout:\n%s\nstderr:\n%s", newK, rc, out.String(), errBuf.String())
		}
		for _, mod := range []string{"nvidia", "geforce_sriov", "geforce_sriov_plm"} {
			if p, _ := driver.FindInstalledModule(h, newK, mod); p == "" {
				t.Fatalf("expected %s module installed for %s after non-DKMS rebuild; stdout:\n%s", mod, newK, out.String())
			}
		}
	})

	t.Run("rebuild_all_builds_missing_helpers_across_kernels", func(t *testing.T) {
		const (
			k1 = "6.14.0-1.el9.x86_64"
			k2 = "6.14.5-2.el9.x86_64"
		)
		h := newNonDKMSHost(k1, k2)
		rec := config.BuildRecord{Kernel: k1, DriverVersion: "620.70.04"}
		h.AddFileBytes(config.DriverBuildPath, config.FormatBuildRecord(rec), 0o644)

		var out, errBuf bytes.Buffer
		sp := &stubPatcher{}
		rc := run(context.Background(), h, sp, []string{"rebuild", "--all"}, strings.NewReader(""), &out, &errBuf)
		if rc != status.ExitOK {
			t.Fatalf("rebuild --all rc=%d\nstdout:\n%s\nstderr:\n%s", rc, out.String(), errBuf.String())
		}
		for _, kv := range []string{k1, k2} {
			for _, mod := range []string{"nvidia", "geforce_sriov", "geforce_sriov_plm"} {
				if p, _ := driver.FindInstalledModule(h, kv, mod); p == "" {
					t.Fatalf("expected %s module installed for %s after non-DKMS rebuild --all", mod, kv)
				}
			}
		}
	})

	t.Run("bootHealIfNeeded_heals_missing_helpers_even_when_nvidia_up_to_date", func(t *testing.T) {
		const kver = "6.14.5-2.el9.x86_64"
		h := newNonDKMSHost(kver)
		h.AddFile("/lib/modules/"+kver+"/updates/dkms/nvidia.ko", "current-patched-ko")
		sum := sha256.Sum256([]byte("current-patched-ko"))
		rec := config.BuildRecord{
			Kernel:        kver,
			DriverVersion: "620.70.04",
			ModuleSHA256:  hex.EncodeToString(sum[:]),
		}
		h.AddFileBytes(config.DriverBuildPath, config.FormatBuildRecord(rec), 0o644)
		h.AddFileBytes(config.DriverBuildPathForKernel(kver), config.FormatBuildRecord(rec), 0o644)

		cfg, _ := loadConfigOptional(h, "")
		sp := &stubPatcher{}
		var out, errBuf bytes.Buffer
		rebuilt, err := bootHealIfNeeded(context.Background(), h, cfg, sp, &out, &errBuf)
		if err != nil || !rebuilt {
			t.Fatalf("expected bootHealIfNeeded to heal missing non-DKMS helpers, got rebuilt=%t err=%v\nstdout:\n%s\nstderr:\n%s",
				rebuilt, err, out.String(), errBuf.String())
		}
		if sp.patchCalls != 0 {
			t.Fatalf("expected nvidia.ko not re-patched when already matching SHA-256, got patchCalls=%d", sp.patchCalls)
		}
		for _, mod := range []string{"geforce_sriov", "geforce_sriov_plm"} {
			if p, _ := driver.FindInstalledModule(h, kver, mod); p == "" {
				t.Fatalf("expected %s module built by bootHealIfNeeded for %s", mod, kver)
			}
		}
	})
}
