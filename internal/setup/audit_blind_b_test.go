// SPDX-License-Identifier: MIT

package setup

import (
	"bufio"
	"bytes"
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/noon-at-cgn/geforce-sriov/internal/activate"
	"github.com/noon-at-cgn/geforce-sriov/internal/config"
	"github.com/noon-at-cgn/geforce-sriov/internal/devices"
	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
)

func TestBlindAuditB_P1_3_SetupGenerateTypeTableQueriesLiveNvidiaSMI(t *testing.T) {
	h := sys.NewFakeHost()
	h.Kernel = "6.17.13-2-pve"
	_ = h.MkdirAll("/run/systemd/system", 0o755)
	bdfStr := "0000:03:00.0"
	// VRAM-modded RTX 4090 (0x2684): catalog says 24 GiB, BIOS BAR1 256 MiB,
	// but live post-load nvidia-smi reports 49152 MiB (48 GiB).
	addFakeGPU(h, bdfStr, 0x2684, false, 4)
	h.AddFile("/proc/driver/nvidia/params", "EnableGpuFirmware: 0\n")
	h.AddFile("/sys/bus/pci/drivers/pci-pf-stub/bind", "")
	h.AddFile("/sys/bus/pci/drivers/pci-pf-stub/unbind", "")
	h.AddFile("/sys/bus/pci/drivers/pci-pf-stub/new_id", "")
	h.AddFile("/sys/bus/pci/drivers/pci-pf-stub/remove_id", "")
	h.AddFile("/sys/bus/pci/drivers/nvidia/unbind", "")
	h.AddFile("/sys/bus/pci/drivers/nvidia/bind", "")
	h.AddFile("/sys/bus/pci/devices/"+bdfStr+"/driver_override", "\n")
	h.AddFile("/sys/bus/pci/devices/"+bdfStr+"/sriov_drivers_autoprobe", "1\n")
	h.AddFile("/sys/bus/pci/devices/"+bdfStr+"/sriov_numvfs", "0\n")
	h.AddFile("/sys/bus/pci/devices/"+bdfStr+"/remove", "")
	h.AddFile("/sys/bus/pci/rescan", "")
	h.WriteHook = func(p string, data []byte) error {
		val := strings.TrimSpace(string(data))
		switch p {
		case "/sys/bus/pci/drivers/nvidia/unbind", "/sys/bus/pci/drivers/pci-pf-stub/unbind":
			if real, err := h.Realpath("/sys/bus/pci/devices/" + val); err == nil {
				_ = h.Remove(filepath.Join(real, "driver"))
			}
		case "/sys/bus/pci/drivers/pci-pf-stub/bind":
			if real, err := h.Realpath("/sys/bus/pci/devices/" + val); err == nil {
				h.AddSymlink(filepath.Join(real, "driver"), "/sys/bus/pci/drivers/pci-pf-stub")
			}
		case "/sys/bus/pci/drivers/nvidia/bind":
			if real, err := h.Realpath("/sys/bus/pci/devices/" + val); err == nil {
				h.AddSymlink(filepath.Join(real, "driver"), "/sys/bus/pci/drivers/nvidia")
			}
		case "/sys/bus/pci/drivers_probe":
			if real, err := h.Realpath("/sys/bus/pci/devices/" + val); err == nil {
				if ov, err := sys.ReadTrimmed(h, filepath.Join(real, "driver_override")); err == nil && ov != "" {
					h.AddSymlink(filepath.Join(real, "driver"), "/sys/bus/pci/drivers/"+ov)
				}
			}
		default:
			if filepath.Base(p) == "sriov_numvfs" && val != "" && val != "0" {
				if pfReal, err := h.Realpath("/sys/bus/pci/devices/" + bdfStr); err == nil {
					vfDir := filepath.Join(filepath.Dir(pfReal), "0000:03:00.4")
					h.AddSymlink("/sys/bus/pci/devices/0000:03:00.4", vfDir)
					h.AddSymlink(filepath.Join(pfReal, "virtfn0"), "../0000:03:00.4")
					h.AddSymlink(filepath.Join(vfDir, "physfn"), "../"+bdfStr)
					h.AddSymlink(filepath.Join(vfDir, "driver"), "/sys/bus/pci/drivers/nvidia")
					h.AddFile(filepath.Join(vfDir, "nvidia", "current_vgpu_type"), "0\n")
					h.AddFile(filepath.Join(vfDir, "nvidia", "creatable_vgpu_types"), "947 : NVIDIA RTX6000Ada-24Q\n")
					h.AddFile(filepath.Join(vfDir, "nvidia", "vgpu_params"), "\n")
					h.AddFile(filepath.Join(vfDir, "power", "control"), "auto\n")
				}
			}
		}
		return nil
	}
	h.AddFile(config.StockVGPUConfigXML, `<?xml version="1.0" encoding="utf-8"?>
<vgpuconfig>
  <vgpuTypes>
    <vgpuType id="944" name="NVIDIA RTX6000Ada-8Q"><profileSize>0x200000000</profileSize><framebuffer>0x1e0000000</framebuffer><fbReservation>0x20000000</fbReservation></vgpuType>
    <vgpuType id="945" name="NVIDIA RTX6000Ada-12Q"><profileSize>0x300000000</profileSize><framebuffer>0x2d0000000</framebuffer><fbReservation>0x30000000</fbReservation></vgpuType>
    <vgpuType id="946" name="NVIDIA RTX6000Ada-16Q"><profileSize>0x400000000</profileSize><framebuffer>0x3c0000000</framebuffer><fbReservation>0x40000000</fbReservation></vgpuType>
    <vgpuType id="947" name="NVIDIA RTX6000Ada-24Q"><profileSize>0x600000000</profileSize><framebuffer>0x5a0000000</framebuffer><fbReservation>0x60000000</fbReservation></vgpuType>
    <vgpuType id="948" name="NVIDIA RTX6000Ada-48Q"><profileSize>0xc00000000</profileSize><framebuffer>0xb40000000</framebuffer><fbReservation>0xc0000000</fbReservation></vgpuType>
  </vgpuTypes>
  <pgpus>
    <pgpu>
      <devId deviceId="0x26b1" subsystemId="0x0"/>
      <supportedVgpu vgpuId="944"><maxVgpus>6</maxVgpus></supportedVgpu>
      <supportedVgpu vgpuId="945"><maxVgpus>4</maxVgpus></supportedVgpu>
      <supportedVgpu vgpuId="946"><maxVgpus>3</maxVgpus></supportedVgpu>
      <supportedVgpu vgpuId="947"><maxVgpus>2</maxVgpus></supportedVgpu>
      <supportedVgpu vgpuId="948"><maxVgpus>1</maxVgpus></supportedVgpu>
    </pgpu>
  </pgpus>
</vgpuconfig>`)

	nvidiaLoaded := false
	smiPostLoadCalled := false
	h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
		switch name {
		case "modprobe":
			if len(args) > 0 && args[0] == "geforce_sriov" {
				h.AddFile("/sys/module/geforce_sriov/refcnt", "0\n")
				for _, kv := range args[1:] {
					k, v, ok := strings.Cut(kv, "=")
					if !ok {
						continue
					}
					if v == "1" && (k == "ari" || k == "msix") {
						v = "Y"
					}
					h.AddFile("/sys/module/geforce_sriov/parameters/"+k, v+"\n")
				}
			}
			if len(args) > 0 && args[0] == "nvidia" {
				nvidiaLoaded = true
				h.AddFile("/sys/module/nvidia/refcnt", "1\n")
				h.AddFile("/sys/module/nvidia/version", "620.73.01\n")
				if pfReal, err := h.Realpath("/sys/bus/pci/devices/" + bdfStr); err == nil {
					h.AddSymlink(filepath.Join(pfReal, "driver"), "/sys/bus/pci/drivers/nvidia")
				}
			}
			if len(args) > 0 && args[0] == "nvidia_vgpu_vfio" {
				h.AddFile("/sys/module/nvidia_vgpu_vfio/refcnt", "1\n")
			}
		case config.DefaultSRIOVTool:
			h.AddFile("/sys/bus/pci/devices/"+bdfStr+"/sriov_numvfs", "2\n")
			vfDir := "/sys/bus/pci/devices/0000:03:00.4"
			h.AddSymlink("/sys/bus/pci/devices/"+bdfStr+"/virtfn0", "../0000:03:00.4")
			h.AddSymlink(vfDir+"/physfn", "../"+bdfStr)
			h.AddSymlink(vfDir+"/driver", "/sys/bus/pci/drivers/nvidia")
			h.AddFile(vfDir+"/nvidia/current_vgpu_type", "0\n")
			h.AddFile(vfDir+"/nvidia/creatable_vgpu_types", "947 : NVIDIA RTX6000Ada-24Q\n")
			h.AddFile(vfDir+"/nvidia/vgpu_params", "\n")
			h.AddFile(vfDir+"/power/control", "auto\n")
		case "nvidia-smi":
			if !nvidiaLoaded {
				return sys.ExecResult{ExitCode: 1, Stderr: "NVIDIA-SMI has failed"}, nil
			}
			smiPostLoadCalled = true
			return sys.ExecResult{Stdout: bdfStr + ", 49152\n", ExitCode: 0}, nil
		case "systemctl":
			if len(args) >= 2 && args[0] == "start" {
				h.UnitsActive[args[1]] = true
			}
		}
		return sys.ExecResult{ExitCode: 0}, nil
	}

	var out, errBuf bytes.Buffer
	rc := Run(context.Background(), h, &fakePatcher{}, []string{
		"--yes", "--skip-driver", "--gpu", bdfStr, "--vfs", "1", "--guest-tools", "off",
	}, strings.NewReader(""), &out, &errBuf)
	if rc != ExitOK {
		t.Fatalf("setup rc=%d out=%s err=%s", rc, out.String(), errBuf.String())
	}
	if !smiPostLoadCalled {
		t.Fatalf("expected post-load nvidia-smi VRAM query during GenerateTypeTable")
	}
	rec, err := h.ReadFile(config.TypeTableRecordPath)
	if err != nil {
		t.Fatalf("read %s: %v", config.TypeTableRecordPath, err)
	}
	if !strings.Contains(string(rec), "memory_gib."+bdfStr+"=48") {
		t.Fatalf("expected 48 GiB live VRAM in type-table record (not stale 24 GiB catalog guess):\n%s", string(rec))
	}
}

func TestBlindAuditB_P1_5_NeedsPLMHelperIncludesVFBAR1(t *testing.T) {
	adaBDF, _ := devices.ParsePF("0000:03:00.0")
	ampBDF, _ := devices.ParsePF("0000:04:00.0")
	bwBDF, _ := devices.ParsePF("0000:05:00.0")
	adaDev, _ := devices.Lookup(0x2783)
	ampDev, _ := devices.Lookup(0x2204)
	bwDev, _ := devices.Lookup(0x2d04)

	adaCards := []activate.CardInfo{{BDF: adaBDF, Device: adaDev}}
	ampCards := []activate.CardInfo{{BDF: ampBDF, Device: ampDev}}
	bwCards := []activate.CardInfo{{BDF: bwBDF, Device: bwDev}}

	// --ari off --tensor-fp32 off with default vf_bar1=auto -> needs PLM helper on Ada & Ampere.
	cfgAuto := config.Default()
	cfgAuto.BDFs = []devices.BDF{adaBDF}
	cfgAuto.ARI = false
	cfgAuto.TensorFP32 = false
	if !needsPLMHelper(adaCards, cfgAuto) {
		t.Fatalf("expected needsPLMHelper=true for Ada with ARI=false, TensorFP32=false, vf_bar1=auto")
	}

	// Explicit --vf-bar1 4g on Ampere with ARI=false, TensorFP32=false -> needs PLM helper.
	cfg4G := config.Default()
	cfg4G.BDFs = []devices.BDF{ampBDF}
	cfg4G.ARI = false
	cfg4G.TensorFP32 = false
	cfg4G.VFBAR1 = "4g"
	if !needsPLMHelper(ampCards, cfg4G) {
		t.Fatalf("expected needsPLMHelper=true for Ampere with ARI=false, TensorFP32=false, vf_bar1=4g")
	}

	// All three off -> false.
	cfgOff := config.Default()
	cfgOff.BDFs = []devices.BDF{adaBDF}
	cfgOff.ARI = false
	cfgOff.TensorFP32 = false
	cfgOff.VFBAR1 = config.VFBAR1Off
	if needsPLMHelper(adaCards, cfgOff) {
		t.Fatalf("expected needsPLMHelper=false when ARI, TensorFP32, and vf_bar1 are all off")
	}

	// Blackwell-only with vf_bar1=4g -> false (Blackwell does not use PLM helper).
	cfgBW := config.Default()
	cfgBW.BDFs = []devices.BDF{bwBDF}
	cfgBW.ARI = false
	cfgBW.TensorFP32 = false
	cfgBW.VFBAR1 = "4g"
	if needsPLMHelper(bwCards, cfgBW) {
		t.Fatalf("expected needsPLMHelper=false for Blackwell-only host")
	}
}

func TestBlindAuditB_P2_2_WizardClearsOrOverridesGlobalFRLOffOnNonBestEffort(t *testing.T) {
	bdf1, _ := devices.ParsePF("0000:03:00.0")
	bdf2, _ := devices.ParsePF("0000:04:00.0")
	dev1, _ := devices.Lookup(0x2783)
	dev2, _ := devices.Lookup(0x2786)

	t.Run("single_gpu_clears_global_frl_off", func(t *testing.T) {
		snap := HostSnapshot{
			Cards: []activate.CardInfo{{BDF: bdf1, Device: dev1, HWTotalVFs: 4}},
			CardsByBDF: map[devices.BDF]activate.CardInfo{
				bdf1: {BDF: bdf1, Device: dev1, HWTotalVFs: 4},
			},
		}
		cfg := config.Default()
		cfg.BDFs = []devices.BDF{bdf1}
		cfg.FRL = config.FRLOff
		plan := &SetupPlan{Config: cfg}

		// Answers: vfs (enter), type (enter), scheduler -> "2" (equal-share).
		in := bufio.NewReader(strings.NewReader("\n\n2\n"))
		var out bytes.Buffer
		if err := editGPUConfig(sys.NewFakeHost(), snap, plan, bdf1, in, &out); err != nil {
			t.Fatalf("editGPUConfig: %v", err)
		}
		if plan.Config.FRL != config.FRLDefault {
			t.Fatalf("expected global FRL reset to default, got %q", plan.Config.FRL)
		}
		if err := plan.Config.ValidateForHost(nil); err != nil {
			t.Fatalf("ValidateForHost failed after switching single GPU to equal-share: %v", err)
		}
	})

	t.Run("multi_gpu_overrides_per_card_then_clears_global_when_last_switched", func(t *testing.T) {
		snap := HostSnapshot{
			Cards: []activate.CardInfo{
				{BDF: bdf1, Device: dev1, HWTotalVFs: 4},
				{BDF: bdf2, Device: dev2, HWTotalVFs: 4},
			},
			CardsByBDF: map[devices.BDF]activate.CardInfo{
				bdf1: {BDF: bdf1, Device: dev1, HWTotalVFs: 4},
				bdf2: {BDF: bdf2, Device: dev2, HWTotalVFs: 4},
			},
		}
		cfg := config.Default()
		cfg.BDFs = []devices.BDF{bdf1, bdf2}
		cfg.FRL = config.FRLOff
		plan := &SetupPlan{Config: cfg}

		// Switch GPU 1 to equal-share while GPU 2 stays best-effort with global FRL=off.
		var out bytes.Buffer
		if err := editGPUConfig(sys.NewFakeHost(), snap, plan, bdf1, bufio.NewReader(strings.NewReader("\n\n2\n")), &out); err != nil {
			t.Fatalf("editGPUConfig(bdf1): %v", err)
		}
		if plan.Config.FRLFor(bdf1) != config.FRLDefault {
			t.Fatalf("expected bdf1 FRL=default, got %q", plan.Config.FRLFor(bdf1))
		}
		if plan.Config.FRLFor(bdf2) != config.FRLOff {
			t.Fatalf("expected bdf2 to keep FRL=off, got %q", plan.Config.FRLFor(bdf2))
		}
		if err := plan.Config.ValidateForHost(nil); err != nil {
			t.Fatalf("ValidateForHost failed after switching bdf1: %v", err)
		}

		// Now switch GPU 2 to fixed-share (3) -> global FRL clears to default cleanly.
		if err := editGPUConfig(sys.NewFakeHost(), snap, plan, bdf2, bufio.NewReader(strings.NewReader("\n\n3\n")), &out); err != nil {
			t.Fatalf("editGPUConfig(bdf2): %v", err)
		}
		if plan.Config.FRL != config.FRLDefault {
			t.Fatalf("expected global FRL cleared to default when no best-effort GPU needs it, got %q", plan.Config.FRL)
		}
		if err := plan.Config.ValidateForHost(nil); err != nil {
			t.Fatalf("ValidateForHost failed after switching bdf2: %v", err)
		}
	})
}
