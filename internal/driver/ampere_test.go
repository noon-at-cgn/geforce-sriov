package driver

import (
	"context"
	"strings"
	"testing"

	"github.com/noon-at-cgn/geforce-sriov/internal/config"
	"github.com/noon-at-cgn/geforce-sriov/internal/devices"
	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
)

func TestAmperePatchPlanAndTypeTableScaling(t *testing.T) {
	pf, _ := devices.ParsePF("0000:01:00.0")
	rtx3090 := CardInfo{
		BDF:        pf,
		Device:     devices.Entry(0x2204),
		IsBootGPU:  true,
		FBTotalMiB: 24576,
	}

	// 1. BuildPatchPlan for GeForce Ampere on R580 & R620:
	//    - With ARI enabled (0.6.0 default) and <=16 VFs: omits both vf-count and vf-count-cfg
	//      (Ampere hardware TotalVFs=16 already suffices), keeps HetShortfall/LiveMigration/DCUnlocks ON,
	//      never sets BlackwellMIG, and toggles KeepBootDisplay strictly with cfg.KeepBootDisplay().
	//    - With ARI enabled and >16 VFs (e.g. 24): enables 1-byte VFCountCfg=true, NeedVFCount=false.
	//    - With ARI disabled (legacy fallback): uses legacy NeedVFCount=true, VFCountCfg=false.
	for _, major := range []int{580, 620} {
		for _, tc := range []struct {
			mode     config.HostDisplayMode
			wantDisp bool
			isBoot   bool
		}{
			{config.HostDisplayOff, false, true},
			{config.HostDisplayConsole, true, true},
			{config.HostDisplayDesktop, true, true},
			{config.HostDisplayDesktop, true, false},
		} {
			cfg := config.Default()
			cfg.BDFs = []devices.BDF{pf}
			cfg.HostDisplay = tc.mode
			cfg.HostCUDA = true
			card := rtx3090
			card.IsBootGPU = tc.isBoot
			plan := BuildPatchPlan(major, []CardInfo{card}, cfg)
			if plan.Major != major || plan.NeedVFCount || plan.VFCountCfg || !plan.HetShortfall ||
				!plan.LiveMigration || !plan.DCUnlocks || plan.BlackwellMIG || plan.SkipBinaryScheduler || plan.KeepBootDisplay != tc.wantDisp {
				t.Fatalf("BuildPatchPlan(major=%d, mode=%s, boot=%v) = %+v, want NeedVFCount=false VFCountCfg=false HetShortfall=true SkipBinaryScheduler=false KeepBootDisplay=%v",
					major, tc.mode, tc.isBoot, plan, tc.wantDisp)
			}
		}

		// Opt-in openc_scheduler=on skips binary scheduler row in favor of cprm-nostall-nvc.patch.
		cfgOpenCSched := config.Default()
		cfgOpenCSched.BDFs = []devices.BDF{pf}
		cfgOpenCSched.OpenCScheduler = true
		if pOpenC := BuildPatchPlan(major, []CardInfo{rtx3090}, cfgOpenCSched); !pOpenC.SkipBinaryScheduler {
			t.Fatalf("BuildPatchPlan(major=%d, OpenCScheduler=true) = %+v, want SkipBinaryScheduler=true", major, pOpenC)
		}

		// Ampere >16 VFs with ARI enabled triggers 1-byte vf-count-cfg.
		cfg24 := config.Default()
		cfg24.BDFs = []devices.BDF{pf}
		cfg24.VFs = 24
		plan24 := BuildPatchPlan(major, []CardInfo{rtx3090}, cfg24)
		if !plan24.VFCountCfg || plan24.NeedVFCount {
			t.Fatalf("BuildPatchPlan(major=%d, Ampere 24 VFs, ARI=on) = %+v, want VFCountCfg=true NeedVFCount=false", major, plan24)
		}

		// Legacy non-ARI fallback uses 4-byte vf-count.
		cfgNoARI := config.Default()
		cfgNoARI.BDFs = []devices.BDF{pf}
		cfgNoARI.ARI = false
		planNoARI := BuildPatchPlan(major, []CardInfo{rtx3090}, cfgNoARI)
		if !planNoARI.NeedVFCount || planNoARI.VFCountCfg {
			t.Fatalf("BuildPatchPlan(major=%d, Ampere ARI=off) = %+v, want NeedVFCount=true VFCountCfg=false", major, planNoARI)
		}
	}

	// 2. Real-schema RTX A6000 (0x2230 / subsystemId=0x0) scaling for 8/10/12/24 GiB Ampere GPUs.
	stockXML := `<?xml version="1.0" encoding="utf-8"?>
<vgpuconfig>
  <vgpuType id="524" name="NVIDIA RTXA6000-1Q"><profileSize>0x40000000</profileSize><framebuffer>0x38000000</framebuffer><fbReservation>0x8000000</fbReservation></vgpuType>
  <vgpuType id="525" name="NVIDIA RTXA6000-2Q"><profileSize>0x80000000</profileSize><framebuffer>0x74000000</framebuffer><fbReservation>0xc000000</fbReservation></vgpuType>
  <vgpuType id="526" name="NVIDIA RTXA6000-3Q"><profileSize>0xc0000000</profileSize><framebuffer>0xb0000000</framebuffer><fbReservation>0x10000000</fbReservation></vgpuType>
  <vgpuType id="527" name="NVIDIA RTXA6000-4Q"><profileSize>0x100000000</profileSize><framebuffer>0xec000000</framebuffer><fbReservation>0x14000000</fbReservation></vgpuType>
  <vgpuType id="528" name="NVIDIA RTXA6000-6Q"><profileSize>0x180000000</profileSize><framebuffer>0x164000000</framebuffer><fbReservation>0x1c000000</fbReservation></vgpuType>
  <vgpuType id="529" name="NVIDIA RTXA6000-8Q"><profileSize>0x200000000</profileSize><framebuffer>0x1dc000000</framebuffer><fbReservation>0x24000000</fbReservation></vgpuType>
  <vgpuType id="530" name="NVIDIA RTXA6000-12Q"><profileSize>0x300000000</profileSize><framebuffer>0x2cc000000</framebuffer><fbReservation>0x34000000</fbReservation></vgpuType>
  <vgpuType id="531" name="NVIDIA RTXA6000-16Q"><profileSize>0x400000000</profileSize><framebuffer>0x3bc000000</framebuffer><fbReservation>0x44000000</fbReservation></vgpuType>
  <vgpuType id="532" name="NVIDIA RTXA6000-24Q"><profileSize>0x600000000</profileSize><framebuffer>0x59c000000</framebuffer><fbReservation>0x64000000</fbReservation></vgpuType>
  <vgpuType id="533" name="NVIDIA RTXA6000-48Q"><profileSize>0xc00000000</profileSize><framebuffer>0xb3c000000</framebuffer><fbReservation>0xc4000000</fbReservation></vgpuType>
  <pgpu fractionalMultiVgpu="1" hostVgpuMode="sriov">
    <devId vendorId="0x10de" deviceId="0x2230" subsystemVendorId="0x10de" subsystemId="0x0"/>
    <supportedVgpu vgpuId="524"><maxVgpus>32</maxVgpus></supportedVgpu>
    <supportedVgpu vgpuId="525"><maxVgpus>24</maxVgpus></supportedVgpu>
    <supportedVgpu vgpuId="526"><maxVgpus>16</maxVgpus></supportedVgpu>
    <supportedVgpu vgpuId="527"><maxVgpus>12</maxVgpus></supportedVgpu>
    <supportedVgpu vgpuId="528"><maxVgpus>8</maxVgpus></supportedVgpu>
    <supportedVgpu vgpuId="529"><maxVgpus>6</maxVgpus></supportedVgpu>
    <supportedVgpu vgpuId="530"><maxVgpus>4</maxVgpus></supportedVgpu>
    <supportedVgpu vgpuId="531"><maxVgpus>3</maxVgpus></supportedVgpu>
    <supportedVgpu vgpuId="532"><maxVgpus>2</maxVgpus></supportedVgpu>
    <supportedVgpu vgpuId="533"><maxVgpus>1</maxVgpus></supportedVgpu>
  </pgpu>
</vgpuconfig>`

	for _, tc := range []struct {
		name     string
		devID    uint16
		fbMiB    int
		wantSub  uint16
		wantKept int
		wantDrop int
		wantDef4 int
	}{
		{"RTX 3070 8GB", 0x2484, 8192, 0x1008, 6, 4, 525},
		{"RTX 3080 10GB", 0x2206, 10240, 0x100A, 6, 4, 525},
		{"RTX 3060 12GB", 0x2503, 12288, 0x100C, 7, 3, 526},
		{"RTX 3090 24GB", 0x2204, 24576, 0x1018, 9, 1, 528},
	} {
		fh := sys.NewFakeHost()
		fh.AddFile(config.StockVGPUConfigXML, stockXML)
		cfg := config.Default()
		cfg.BDFs = []devices.BDF{pf}
		card := CardInfo{BDF: pf, Device: devices.Entry(tc.devID), FBTotalMiB: tc.fbMiB}

		res, err := GenerateTypeTable(context.Background(), fh, cfg, []CardInfo{card}, "620.70.04")
		if err != nil {
			t.Fatalf("%s GenerateTypeTable failed: %v", tc.name, err)
		}
		sec := res.Scaled.Sections[0]
		if sec.Subsystem != tc.wantSub || sec.Kept != tc.wantKept || sec.Dropped != tc.wantDrop {
			t.Fatalf("%s section = {sub=0x%04X kept=%d dropped=%d}, want {0x%04X %d %d}",
				tc.name, sec.Subsystem, sec.Kept, sec.Dropped, tc.wantSub, tc.wantKept, tc.wantDrop)
		}
		if def := DefaultTypeFor(card, 4, sec.Options); def != tc.wantDef4 {
			t.Fatalf("%s DefaultTypeFor(4 VFs) = %d, want %d", tc.name, def, tc.wantDef4)
		}
		envBytes, err := fh.ReadFile(config.VGPUDEnvPath)
		if err != nil || !strings.Contains(string(envBytes), "GEFORCE_SRIOV_SUBSYSTEM_0000_01_00_0=0x") {
			t.Fatalf("%s missing subsystem env entry: err=%v body=%q", tc.name, err, string(envBytes))
		}
	}
}

// AMP-P2-1 regression: only official native standard-chain SR-IOV Pro Ampere
// PCI IDs ({0x2230, 0x2231, 0x2233, 0x2235, 0x2236, 0x2238, 0x25b6}) are
// classified as native Pro TU102 offline; hidden-cap *GL workstation SKUs
// (RTX A4500 0x2232, RTX A4000H 0x24b1, RTX A1000 0x25b0, RTX A400 0x25b2,
// 0x223f) must NOT be misclassified as native standard-chain SR-IOV.
func TestAmpereNativeProAllowlistVsHiddenGL(t *testing.T) {
	pf, _ := devices.ParsePF("0000:01:00.0")
	nativeIDs := []uint16{0x2230, 0x2231, 0x2233, 0x2235, 0x2236, 0x2238, 0x25b6}
	for _, id := range nativeIDs {
		card := CardInfo{BDF: pf, Device: devices.Entry(id)}
		if !isNativeProTU102Card(card) {
			t.Errorf("native Pro Ampere 0x%04x (%s) should be isNativeProTU102Card=true", id, card.Device.Name)
		}
		cfg := config.Default()
		cfg.BDFs = []devices.BDF{pf}
		cfg.ARI = false
		plan := BuildPatchPlan(620, []CardInfo{card}, cfg)
		if plan.NeedVFCount {
			t.Errorf("native Pro Ampere 0x%04x (ARI=off) should omit legacy NeedVFCount, got %+v", id, plan)
		}
	}

	hiddenGLIDs := []uint16{0x2232, 0x223f, 0x24b1, 0x25b0, 0x25b2}
	for _, id := range hiddenGLIDs {
		card := CardInfo{BDF: pf, Device: devices.Entry(id)}
		if isNativeProTU102Card(card) {
			t.Errorf("hidden-cap *GL Ampere 0x%04x (%s, die=%s) must NOT be isNativeProTU102Card=true offline",
				id, card.Device.Name, card.Device.Die)
		}
		cfg := config.Default()
		cfg.BDFs = []devices.BDF{pf}
		cfg.ARI = false
		plan := BuildPatchPlan(620, []CardInfo{card}, cfg)
		if !plan.NeedVFCount {
			t.Errorf("hidden-cap *GL Ampere 0x%04x (ARI=off) must keep NeedVFCount=true, got %+v", id, plan)
		}
	}
}

// AMP-P2-2 regression: DefaultTypeFor must NOT clamp >4 VF requests to
// Generation.VFCeiling() (4) so ARI/native 8..32 VF Ampere and Ada configs
// select the correctly sized Q-series profile.
func TestDefaultTypeFor_HighVFsNotClampedToFour(t *testing.T) {
	pf, _ := devices.ParsePF("0000:01:00.0")
	ampere48 := CardInfo{BDF: pf, Device: devices.Entry(0x2230), FBTotalMiB: 49152}
	ampereOpts := []VGPUOption{
		{ID: 524, Name: "NVIDIA RTXA6000-1Q", ProfileSizeMiB: 1024, Instances: 32, IsQType: true},
		{ID: 525, Name: "NVIDIA RTXA6000-2Q", ProfileSizeMiB: 2048, Instances: 24, IsQType: true},
		{ID: 526, Name: "NVIDIA RTXA6000-3Q", ProfileSizeMiB: 3072, Instances: 16, IsQType: true},
		{ID: 527, Name: "NVIDIA RTXA6000-4Q", ProfileSizeMiB: 4096, Instances: 12, IsQType: true},
		{ID: 528, Name: "NVIDIA RTXA6000-6Q", ProfileSizeMiB: 6144, Instances: 8, IsQType: true},
		{ID: 530, Name: "NVIDIA RTXA6000-12Q", ProfileSizeMiB: 12288, Instances: 4, IsQType: true},
	}
	if got := DefaultTypeFor(ampere48, 8, ampereOpts); got != 528 {
		t.Fatalf("Ampere 48G DefaultTypeFor(8 VFs) = %d, want 528 (6Q, not 4-VF-clamped 12Q)", got)
	}
	if got := DefaultTypeFor(ampere48, 16, ampereOpts); got != 526 {
		t.Fatalf("Ampere 48G DefaultTypeFor(16 VFs) = %d, want 526 (3Q)", got)
	}
	if got := DefaultTypeFor(ampere48, 24, ampereOpts); got != 525 {
		t.Fatalf("Ampere 48G DefaultTypeFor(24 VFs) = %d, want 525 (2Q)", got)
	}

	ada16 := CardInfo{BDF: pf, Device: devices.Entry(0x2704), FBTotalMiB: 16384}
	adaOpts := []VGPUOption{
		{ID: 943, Name: "NVIDIA RTX6000Ada-1Q", ProfileSizeMiB: 1024, Instances: 16, IsQType: true},
		{ID: 944, Name: "NVIDIA RTX6000Ada-2Q", ProfileSizeMiB: 2048, Instances: 8, IsQType: true},
		{ID: 945, Name: "NVIDIA RTX6000Ada-4Q", ProfileSizeMiB: 4096, Instances: 4, IsQType: true},
	}
	if got := DefaultTypeFor(ada16, 8, adaOpts); got != 944 {
		t.Fatalf("Ada 16G DefaultTypeFor(8 VFs) = %d, want 944 (2Q, not 4-VF-clamped 4Q)", got)
	}
	if got := DefaultTypeFor(ada16, 16, adaOpts); got != 943 {
		t.Fatalf("Ada 16G DefaultTypeFor(16 VFs) = %d, want 943 (1Q)", got)
	}
}
