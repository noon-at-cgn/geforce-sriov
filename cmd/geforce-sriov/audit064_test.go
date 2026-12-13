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

	"github.com/noon-at-cgn/geforce-sriov/internal/activate"
	"github.com/noon-at-cgn/geforce-sriov/internal/config"
	"github.com/noon-at-cgn/geforce-sriov/internal/devices"
	"github.com/noon-at-cgn/geforce-sriov/internal/driver"
	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
)

func TestAudit064_P0_1_ToDriverCardsAndRebuildPreserveStaticBar1Rsvd(t *testing.T) {
	h := sys.NewFakeHost()
	h.Kernel = "6.17.13-2-pve"

	// 2-GPU host: RTX 4070 SUPER (12G VRAM, 16G BAR1) + RTX 5060 Ti 16G (16G VRAM, 16G BAR1).
	addGPU := func(bdf, devID, bar1Res string) {
		h.AddFile("/sys/bus/pci/devices/"+bdf+"/vendor", "0x10de\n")
		h.AddFile("/sys/bus/pci/devices/"+bdf+"/device", devID+"\n")
		h.AddFile("/sys/bus/pci/devices/"+bdf+"/class", "0x030000\n")
		h.AddFile("/sys/bus/pci/devices/"+bdf+"/resource",
			"0x00000000f6000000 0x00000000f6ffffff 0x0000000000040200\n"+bar1Res+"\n")
	}
	res16G := "0x0000003800000000 0x0000003bffffffff 0x000000000014220c"
	addGPU("0000:03:00.0", "0x2783", res16G)
	addGPU("0000:04:00.0", "0x2d04", res16G)

	adaBDF, _ := devices.ParsePF("0000:03:00.0")
	bwBDF, _ := devices.ParsePF("0000:04:00.0")
	h.AddFileBytes(config.TypeTableRecordPath, config.FormatTypeTableRecord(config.TypeTableRecord{
		CardMemoryGiB: map[devices.BDF]int{adaBDF: 12, bwBDF: 16},
	}), 0o644)
	h.AddFile(config.DefaultConfigPath, "bdfs=0000:03:00.0,0000:04:00.0\nvfs=2\np2p=cross\n")

	// 1. toDriverCards must populate FBTotalMiB (not 0!).
	drvCards := toDriverCards(h, activate.ScanNVIDIAGPUs(h))
	if len(drvCards) != 2 {
		t.Fatalf("expected 2 driver cards, got %d", len(drvCards))
	}
	byBDF := map[string]driver.CardInfo{}
	for _, c := range drvCards {
		byBDF[c.BDF.String()] = c
	}
	if byBDF["0000:04:00.0"].FBTotalMiB != 16384 {
		t.Fatalf("toDriverCards 0000:04:00.0 FBTotalMiB = %d, want 16384", byBDF["0000:04:00.0"].FBTotalMiB)
	}
	if byBDF["0000:03:00.0"].FBTotalMiB != 12288 {
		t.Fatalf("toDriverCards 0000:03:00.0 FBTotalMiB = %d, want 12288", byBDF["0000:03:00.0"].FBTotalMiB)
	}

	// 2. bootHealIfNeeded must preserve RMIncreaseRsvdMemorySizeMB=113 in geforce-sriov-registry.conf.
	h.AddFile("/lib/modules/"+h.Kernel+"/build/Makefile", "VERSION = 6\n")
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
	h.AddFile("/lib/modules/"+h.Kernel+"/updates/dkms/nvidia.ko", "drifted-stock-module")

	origSum := sha256.Sum256([]byte("previous-patched-module"))
	recText := "kernel=" + h.Kernel + "\ndriver_version=620.70.04\nmodule_sha256=" + hex.EncodeToString(origSum[:]) + "\n"
	h.AddFile(config.DriverBuildPath, recText)
	h.AddFile(config.DriverBuildPathForKernel(h.Kernel), recText)

	h.LookPaths["make"] = "/usr/bin/make"
	h.LookPaths["depmod"] = "/usr/sbin/depmod"
	h.ExecEnvHandler = func(env []string, dir, name string, args []string) (sys.ExecResult, error) {
		if name == "make" {
			h.AddFile(filepath.Join(dir, "nvidia.ko"), "rebuilt-patched-ko")
			h.AddFile(filepath.Join(dir, "nvidia-vgpu-vfio.ko"), "rebuilt-patched-vfio-ko")
			return sys.ExecResult{ExitCode: 0}, nil
		}
		if name == "modinfo" {
			return sys.ExecResult{Stdout: "NVIDIA\n"}, nil
		}
		return sys.ExecResult{ExitCode: 0}, nil
	}

	cfg, err := loadConfigRequired(h, "")
	if err != nil {
		t.Fatalf("loadConfigRequired: %v", err)
	}
	var out, errBuf bytes.Buffer
	sp := &stubPatcher{}
	rebuilt, berr := bootHealIfNeeded(context.Background(), h, cfg, sp, &out, &errBuf)
	if berr != nil || !rebuilt {
		t.Fatalf("bootHealIfNeeded rebuilt=%v err=%v stdout=%s stderr=%s", rebuilt, berr, out.String(), errBuf.String())
	}
	reg, rerr := h.ReadFile(driver.ModprobeRegistryPath)
	if rerr != nil {
		t.Fatalf("read %s: %v", driver.ModprobeRegistryPath, rerr)
	}
	if !strings.Contains(string(reg), "RMIncreaseRsvdMemorySizeMB=113") {
		t.Fatalf("bootHealIfNeeded wiped RMIncreaseRsvdMemorySizeMB=113:\n%s", string(reg))
	}

	// 3. runRebuild must ALSO preserve RMIncreaseRsvdMemorySizeMB=113.
	out.Reset()
	errBuf.Reset()
	rc := runRebuild(context.Background(), h, sp, []string{"--kernel", h.Kernel, "--force"}, &out, &errBuf)
	if rc != 0 {
		t.Fatalf("runRebuild rc=%d stdout=%s stderr=%s", rc, out.String(), errBuf.String())
	}
	reg2, _ := h.ReadFile(driver.ModprobeRegistryPath)
	if !strings.Contains(string(reg2), "RMIncreaseRsvdMemorySizeMB=113") {
		t.Fatalf("runRebuild wiped RMIncreaseRsvdMemorySizeMB=113:\n%s", string(reg2))
	}
}
