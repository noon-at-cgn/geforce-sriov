// SPDX-License-Identifier: MIT

package activate

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/noon-at-cgn/geforce-sriov/internal/booter"
	"github.com/noon-at-cgn/geforce-sriov/internal/config"
	"github.com/noon-at-cgn/geforce-sriov/internal/devices"
	"github.com/noon-at-cgn/geforce-sriov/internal/driver"
	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
)

type auditOrderAccessor struct {
	onReadBAR0 func(host sys.Host, bdf devices.BDF, off uint32)
	cfgSpace   []byte
	bar0Regs   map[uint32]uint32
}

func (a *auditOrderAccessor) ReadConfig(host sys.Host, bdf devices.BDF, offset int64, size int) ([]byte, error) {
	end := int(offset) + size
	if end > len(a.cfgSpace) {
		out := make([]byte, size)
		return out, nil
	}
	out := make([]byte, size)
	copy(out, a.cfgSpace[offset:end])
	return out, nil
}

func (a *auditOrderAccessor) WriteConfig(host sys.Host, bdf devices.BDF, offset int64, data []byte) error {
	if int(offset)+len(data) <= len(a.cfgSpace) {
		copy(a.cfgSpace[offset:int(offset)+len(data)], data)
	}
	return nil
}

func (a *auditOrderAccessor) ReadBAR0U32(host sys.Host, bdf devices.BDF, offset uint32) (uint32, error) {
	if a.onReadBAR0 != nil {
		a.onReadBAR0(host, bdf, offset)
	}
	if v, ok := a.bar0Regs[offset]; ok {
		return v, nil
	}
	return 0, nil
}

func (a *auditOrderAccessor) WriteBAR0U32(host sys.Host, bdf devices.BDF, offset uint32, val uint32) error {
	if a.bar0Regs == nil {
		a.bar0Regs = make(map[uint32]uint32)
	}
	a.bar0Regs[offset] = val
	return nil
}

func makeAuditReBARConfigSpace() []byte {
	cfgSpace := make([]byte, 4096)
	binary.LittleEndian.PutUint16(cfgSpace[0x04:0x06], pciCommandMemory)
	// PCI_EXT_CAP_ID_REBAR (0x0015), ver=1, next=0 at offset 0x100.
	binary.LittleEndian.PutUint32(cfgSpace[0x100:0x104], uint32(extCapIDReBAR)|(1<<16))
	// Capability dword at 0x104: support sizes 256M..16G (bits [23:4]).
	binary.LittleEndian.PutUint32(cfgSpace[0x104:0x108], 0x000fff00)
	// Control dword at 0x108: BAR index = 1 (bits [2:0]), numBars = 1 (bits [7:5]), curSize = 8 (256M, bits [13:8]).
	binary.LittleEndian.PutUint32(cfgSpace[0x108:0x10c], 1|(1<<5)|(8<<8))
	return cfgSpace
}

func TestAudit064_P0_2_LaptopD3ColdGuardRunsBeforeArmCardsPreLoad(t *testing.T) {
	fh := sys.NewFakeHost()
	lapBDF, _ := devices.ParsePF("0000:01:00.0")
	// RTX 4060 Laptop GPU (0x28a0, Laptop=true) starting runtime-suspended with d3cold_allowed=1.
	addFakeCard(fh, fakeCardSpec{
		bdf: lapBDF.String(), deviceID: 0x28a0, hasSRIOV: true, totalVFs: 1,
	})
	devReal := "/sys/devices/pci0000:00/0000:00:01.0/0000:01:00.0"
	brReal := "/sys/devices/pci0000:00/0000:00:01.0"
	fh.AddFile(devReal+"/d3cold_allowed", "1\n")
	fh.AddFile(devReal+"/power/control", "auto\n")
	fh.AddFile(devReal+"/power/runtime_status", "suspended\n")
	fh.AddFile(brReal+"/d3cold_allowed", "1\n")
	fh.AddFile(brReal+"/power/control", "auto\n")
	// Add resource1_resize so armCardsPreLoad actually reads BAR0 PMC_BOOT_42!
	fh.AddFile(devReal+"/resource",
		"0x00000000f6000000 0x00000000f6ffffff 0x0000000000040200\n"+
			"0x0000003800000000 0x000000380fffffff 0x000000000014220c\n")
	fh.AddFile(devReal+"/resource1_resize", "0x0000000000003fff\n")

	cfgSpace := makeAuditReBARConfigSpace()

	bar0ReadSeen := false
	pfAwakeAtBAR0 := false
	brAwakeAtBAR0 := false
	prevAcc := defaultPCIAccessor
	defaultPCIAccessor = &auditOrderAccessor{
		cfgSpace: cfgSpace,
		bar0Regs: map[uint32]uint32{
			booter.RegPMCBoot42: 0x197000a1, // AD107
			regUsableFBSizeMiB:  8192,
		},
		onReadBAR0: func(host sys.Host, bdf devices.BDF, off uint32) {
			if off == booter.RegPMCBoot42 {
				bar0ReadSeen = true
				pfCtrl, _ := sys.ReadTrimmed(host, devReal+"/power/control")
				pfD3, _ := sys.ReadTrimmed(host, devReal+"/d3cold_allowed")
				brCtrl, _ := sys.ReadTrimmed(host, brReal+"/power/control")
				brD3, _ := sys.ReadTrimmed(host, brReal+"/d3cold_allowed")
				pfAwakeAtBAR0 = (pfCtrl == "on" && pfD3 == "0")
				brAwakeAtBAR0 = (brCtrl == "on" && brD3 == "0")
			}
		},
	}
	defer func() { defaultPCIAccessor = prevAcc }()

	vfMap := map[string][]string{lapBDF.String(): {"0000:01:00.4"}}
	wireStandardExecHandler(fh, vfMap)

	cfg := config.Default()
	cfg.BDFs = []devices.BDF{lapBDF}
	cfg.VFs = 1
	cfg.ARI = false
	cfg.TensorFP32 = false
	cfg.VFBAR1 = config.VFBAR1Off

	var out bytes.Buffer
	if err := Run(context.Background(), fh, cfg, fastOpts(&out)); err != nil {
		t.Fatalf("laptop activate failed: %v\nlog:\n%s", err, out.String())
	}
	if !bar0ReadSeen {
		t.Fatalf("expected armCardsPreLoad to read BAR0 PMC_BOOT_42")
	}
	if !pfAwakeAtBAR0 || !brAwakeAtBAR0 {
		t.Fatalf("expected laptop D3cold guard (d3cold_allowed=0, power/control=on) active on PF (%v) and bridge (%v) BEFORE BAR0 PMC_BOOT_42 read", pfAwakeAtBAR0, brAwakeAtBAR0)
	}
}

func TestAudit064_P2_6_TTY0NoticeWrittenBeforeArmCardsPreLoad(t *testing.T) {
	fh := sys.NewFakeHost()
	adaBDF, _ := devices.ParsePF("0000:03:00.0")
	addFakeCard(fh, fakeCardSpec{
		bdf: adaBDF.String(), deviceID: 0x2786, bootVGA: true, hasSRIOV: true, totalVFs: 4,
	})
	devReal := "/sys/devices/pci0000:00/0000:00:03.0/0000:03:00.0"
	fbReal := filepath.Join(devReal, "simple-framebuffer.0")
	fh.AddSymlink("/sys/bus/platform/devices/simple-framebuffer.0", fbReal)
	fh.AddSymlink(filepath.Join(fbReal, "driver"), "/sys/bus/platform/drivers/simple-framebuffer")
	fh.AddFile("/sys/bus/platform/drivers/simple-framebuffer/unbind", "")
	fh.AddFile("/dev/tty0", "")
	fh.AddFile(devReal+"/resource",
		"0x00000000f6000000 0x00000000f6ffffff 0x0000000000040200\n"+
			"0x0000003800000000 0x000000380fffffff 0x000000000014220c\n")
	fh.AddFile(devReal+"/resource1_resize", "0x0000000000007fff\n")

	cfgSpace := makeAuditReBARConfigSpace()

	bar0ReadSeen := false
	tty0WrittenBeforePreLoad := false
	prevAcc := defaultPCIAccessor
	defaultPCIAccessor = &auditOrderAccessor{
		cfgSpace: cfgSpace,
		bar0Regs: map[uint32]uint32{
			booter.RegPMCBoot42: 0x194000a1, // AD104
			regUsableFBSizeMiB:  12288,
		},
		onReadBAR0: func(host sys.Host, bdf devices.BDF, off uint32) {
			if off == booter.RegPMCBoot42 {
				bar0ReadSeen = true
				raw, _ := host.ReadFile("/dev/tty0")
				tty0WrittenBeforePreLoad = strings.Contains(string(raw), "now runs virtual machines, so the host display is off.")
			}
		},
	}
	defer func() { defaultPCIAccessor = prevAcc }()

	vfMap := map[string][]string{adaBDF.String(): {"0000:03:00.4"}}
	wireStandardExecHandler(fh, vfMap)

	cfg := config.Default()
	cfg.BDFs = []devices.BDF{adaBDF}
	cfg.VFs = 1
	cfg.ARI = false
	cfg.TensorFP32 = false
	cfg.VFBAR1 = config.VFBAR1Off
	cfg.HostDisplay = config.HostDisplayOff

	var out bytes.Buffer
	if err := Run(context.Background(), fh, cfg, fastOpts(&out)); err != nil {
		t.Fatalf("activate failed: %v\nlog:\n%s", err, out.String())
	}
	if !bar0ReadSeen {
		t.Fatalf("expected armCardsPreLoad BAR0 read")
	}
	if !tty0WrittenBeforePreLoad {
		t.Fatalf("expected /dev/tty0 D152 notice written BEFORE armCardsPreLoad (geforce_sriov_plm efifb teardown)")
	}
}

func TestAudit064_P0_1_SyncPreLoadModprobeWritesStaticBar1BeforeNvidiaLoad(t *testing.T) {
	fh := sys.NewFakeHost()
	adaBDF, _ := devices.ParsePF("0000:03:00.0")
	bwBDF, _ := devices.ParsePF("0000:04:00.0")

	// Simulate fresh setup that ran while PF BAR1 was still 256 MiB (so registry.conf lacks 113 MiB bump).
	fh.AddFile(driver.ModprobeRegistryPath, "options nvidia NVreg_RegistryDwords=\"Rm4598628=0xbf5ae9c6;RMPcieP2PType=1;RMForceStaticBar1=1\"\n")

	cfg := config.Default()
	cfg.BDFs = []devices.BDF{adaBDF, bwBDF}
	cfg.P2P = config.P2PCross

	cards := []CardInfo{
		{BDF: adaBDF, Device: devices.Entry(0x2783), BAR1Size: uint64(16) << 30, FBTotalMiB: 12288},
		{BDF: bwBDF, Device: devices.Entry(0x2d04), BAR1Size: uint64(16) << 30, FBTotalMiB: 16384},
	}

	var out bytes.Buffer
	syncPreLoadModprobe(fh, cfg, cards, fastOpts(&out))

	reg, err := fh.ReadFile(driver.ModprobeRegistryPath)
	if err != nil {
		t.Fatalf("read %s: %v", driver.ModprobeRegistryPath, err)
	}
	if !strings.Contains(string(reg), "RMIncreaseRsvdMemorySizeMB=113") {
		t.Fatalf("expected syncPreLoadModprobe to write RMIncreaseRsvdMemorySizeMB=113 before modprobe nvidia, got:\n%s", string(reg))
	}
}

func TestAudit064_Audit7_P2_BeforeDaemonsStopDMReturnsExitUsageWithoutStrandingActivatingMarker(t *testing.T) {
	fh := sys.NewFakeHost()
	adaBDF, _ := devices.ParsePF("0000:03:00.0")
	addFakeCard(fh, fakeCardSpec{
		bdf: adaBDF.String(), deviceID: 0x2783, hasSRIOV: true, totalVFs: 2,
	})

	cfg := config.Default()
	cfg.BDFs = []devices.BDF{adaBDF}
	cfg.VFs = 2

	var out bytes.Buffer
	opts := fastOpts(&out)
	opts.Stage = StageBeforeDaemons
	opts.StopDM = true
	opts.DryRun = false

	err := Run(context.Background(), fh, cfg, opts)
	if err == nil {
		t.Fatal("expected ExitUsage error for StageBeforeDaemons + StopDM, got nil")
	}
	var exitErr *ExitError
	if !errors.As(err, &exitErr) || exitErr.Code != ExitUsage {
		t.Fatalf("expected ExitError{Code: %d}, got %T (%v)", ExitUsage, err, err)
	}
	if _, statErr := fh.Stat(config.ActivatingPath); statErr == nil {
		t.Fatalf("invalid StageBeforeDaemons+StopDM stranded %s on disk", config.ActivatingPath)
	}
}

func TestAudit064_Audit8_P2_MixedSizeUntypedIdleVFDoesNotResetActiveSiblingVF(t *testing.T) {
	adaBDF := devices.BDF{Domain: 0, Bus: 0x03, Slot: 0, Func: 0}
	vfs3 := []string{"0000:03:00.4", "0000:03:00.5", "0000:03:00.6"}
	vfBDFs := make([]devices.BDF, len(vfs3))
	for i, s := range vfs3 {
		vfBDFs[i], _ = devices.ParseBDF(s)
	}
	// For scaledAda12GXML with vf_types = [942, 944, 945], solved placement IDs are ["6", "8", "0"].
	setupMixedHost := func(vf0Driver string, vf0Type int, vf0PID string, vf1Type int, vf1PID string, vf2Type int, vf2PID string) (*sys.FakeHost, config.Config, CardInfo) {
		fh := sys.NewFakeHost()
		addFakeCard(fh, fakeCardSpec{bdf: adaBDF.String(), deviceID: 0x2783, hasSRIOV: true, totalVFs: 3, numVFs: 3, driver: "nvidia"})
		addFakeVFs(fh, adaBDF.String(), vfs3, "nvidia", 0)

		drivers := []string{vf0Driver, "nvidia", "nvidia"}
		types := []int{vf0Type, vf1Type, vf2Type}
		pids := []string{vf0PID, vf1PID, vf2PID}
		for i, vf := range vfs3 {
			real, _ := fh.Realpath("/sys/bus/pci/devices/" + vf)
			if drivers[i] != "nvidia" {
				fh.AddSymlink(filepath.Join(real, "driver"), "../../../../bus/pci/drivers/"+drivers[i])
			}
			fh.AddFile(filepath.Join(real, "nvidia", "current_vgpu_type"), fmt.Sprintf("%d\n", types[i]))
			fh.AddFile(filepath.Join(real, "nvidia", "placement_id"), pids[i]+"\n")
		}
		fh.AddFile(config.TypeTableXMLPath, scaledAda12GXML)
		fh.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			joined := strings.Join(args, " ")
			if name == "nvidia-smi" && strings.Contains(joined, "--query-gpu=pci.bus_id,memory.total") {
				return sys.ExecResult{Stdout: "00000000:03:00.0, 12282\n"}, nil
			}
			if name == "nvidia-smi" && strings.Contains(joined, "-ghm") {
				return sys.ExecResult{Stdout: "Heterogeneous Timesliced vGPU : Enabled\n"}, nil
			}
			return sys.ExecResult{}, nil
		}

		cfg := config.Default()
		cfg.BDFs = []devices.BDF{adaBDF}
		cfg.VFs = 3
		cfg.VFTypesPerCard[adaBDF] = []int{942, 944, 945}

		card := CardInfo{
			BDF:        adaBDF,
			Device:     devices.Entry(0x2783),
			FBTotalMiB: 12288,
			HWTotalVFs: 3,
		}
		return fh, cfg, card
	}

	t.Run("active-vf0-matching-idle-vf1-untyped-succeeds-without-reset", func(t *testing.T) {
		fh, cfg, card := setupMixedHost("vfio-pci", 942, "6", 0, "65535", 945, "0")
		var out bytes.Buffer
		err := assignMixedSizeVFs(context.Background(), fh, cfg, card, vfBDFs, cfg.VFTypesPerCard[adaBDF], nil, fastOpts(&out))
		if err != nil {
			t.Fatalf("assignMixedSizeVFs failed when VF0 active+matching and VF1 untyped (curType=0): %v\nlog:\n%s", err, out.String())
		}
		// VF0 stayed intact; VF1 got typed 944 + placement_id 8; VF2 stayed intact.
		if got := readVFCurrentType(fh, vfBDFs[0]); got != 942 {
			t.Fatalf("VF0 current_vgpu_type = %d, want 942", got)
		}
		if got := readVFCurrentType(fh, vfBDFs[1]); got != 944 {
			t.Fatalf("VF1 current_vgpu_type = %d, want 944", got)
		}
		if got, _ := sys.ReadTrimmed(fh, "/sys/bus/pci/devices/"+vfs3[1]+"/nvidia/placement_id"); got != "8" {
			t.Fatalf("VF1 placement_id = %q, want 8", got)
		}
		if got := readVFCurrentType(fh, vfBDFs[2]); got != 945 {
			t.Fatalf("VF2 current_vgpu_type = %d, want 945", got)
		}
	})

	t.Run("active-vf0-matching-idle-vf1-conflicting-clears-only-idle-vf1", func(t *testing.T) {
		fh, cfg, card := setupMixedHost("vfio-pci", 942, "6", 945, "2", 945, "0")
		var out bytes.Buffer
		err := assignMixedSizeVFs(context.Background(), fh, cfg, card, vfBDFs, cfg.VFTypesPerCard[adaBDF], nil, fastOpts(&out))
		if err != nil {
			t.Fatalf("assignMixedSizeVFs failed when VF0 active+matching and idle VF1 had stale type/placement: %v\nlog:\n%s", err, out.String())
		}
		if got := readVFCurrentType(fh, vfBDFs[0]); got != 942 {
			t.Fatalf("VF0 current_vgpu_type = %d, want 942", got)
		}
		if got := readVFCurrentType(fh, vfBDFs[1]); got != 944 {
			t.Fatalf("VF1 current_vgpu_type = %d, want 944", got)
		}
		if got, _ := sys.ReadTrimmed(fh, "/sys/bus/pci/devices/"+vfs3[1]+"/nvidia/placement_id"); got != "8" {
			t.Fatalf("VF1 placement_id = %q, want 8", got)
		}
	})

	t.Run("active-vf0-conflicting-placement-refuses-with-ExitRefused", func(t *testing.T) {
		fh, cfg, card := setupMixedHost("vfio-pci", 942, "2", 0, "65535", 945, "0")
		var out bytes.Buffer
		err := assignMixedSizeVFs(context.Background(), fh, cfg, card, vfBDFs, cfg.VFTypesPerCard[adaBDF], nil, fastOpts(&out))
		if err == nil {
			t.Fatal("expected ExitRefused when active VF0 has conflicting placement_id, got nil")
		}
		var ex *ExitError
		if !errors.As(err, &ex) || ex.Code != ExitRefused {
			t.Fatalf("expected ExitRefused (%d), got %v", ExitRefused, err)
		}
	})
}

func TestAudit064_Audit9_P1_PinnedPLMModuleAbortsWithExitColdCycleAndPrepareAttempt(t *testing.T) {
	adaBDF, _ := devices.ParsePF("0000:03:00.0")

	t.Run("post_plm_write_pinned_aborts_before_bar0_rescan_and_nvidia", func(t *testing.T) {
		fh := sys.NewFakeHost()
		addFakeCard(fh, fakeCardSpec{
			bdf: adaBDF.String(), deviceID: 0x2783, hasSRIOV: false, numVFs: 0, ariCapable: true,
		})
		devReal := "/sys/devices/pci0000:00/0000:00:03.0/0000:03:00.0"
		brRescan := "/sys/devices/pci0000:00/0000:00:03.0/pci_bus/0000:03/rescan"
		fh.AddFile(devReal+"/remove", "")
		fh.AddFile(brRescan, "")

		var bar0Writes []uint32
		prevAcc := defaultPCIAccessor
		acc := &auditOrderAccessor{
			cfgSpace: makeAuditReBARConfigSpace(),
			bar0Regs: map[uint32]uint32{
				booter.RegPMCBoot42:    0x194000a1,
				booter.PLMSriovARI:     booter.PLMColdLocked,
				booter.PLMVFBAR1:       booter.PLMColdLocked,
				booter.PLMFeatOvr:      0xffffff8f,
				booter.RegFeatReadout1: 0x00410080,
				booter.RegHideLatch:    booter.ValHideARI,
			},
		}
		// Wrap WriteBAR0U32 detection via a thin mock accessor.
		mockPCI := newMockPCIAccessor()
		mockPCI.initCard(adaBDF, acc.cfgSpace, acc.bar0Regs)
		withMockPCIAccessor(t, mockPCI)
		_ = prevAcc
		withMockPLMBooterPreparer(t, mockPLMBooterPreparer{})

		var cmds []string
		fh.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			cmd := name + " " + strings.Join(args, " ")
			cmds = append(cmds, cmd)
			switch {
			case name == "modinfo" && len(args) == 1 && args[0] == "geforce_sriov_plm":
				return sys.ExecResult{Stdout: "filename: /lib/modules/test/extra/geforce_sriov_plm.ko\n"}, nil
			case name == "modprobe" && len(args) >= 1 && args[0] == "geforce_sriov_plm":
				// Simulate post-PLM-write FLR failure: PLMs already opened in BAR0,
				// kernel-plm pinned itself via __module_get(THIS_MODULE) and returned 0.
				mockPCI.bar0[adaBDF][booter.PLMSriovARI] = booter.PLMOpen
				mockPCI.bar0[adaBDF][booter.PLMVFBAR1] = booter.PLMOpen
				mockPCI.bar0[adaBDF][booter.PLMFeatOvr] = booter.PLMOpen
				fh.AddFile("/sys/module/geforce_sriov_plm/refcnt", "1\n")
				return sys.ExecResult{ExitCode: 0}, nil
			case name == "modprobe" && len(args) == 2 && args[0] == "-r" && args[1] == "geforce_sriov_plm":
				// Unload fails because refcnt is pinned at 1; /sys/module/geforce_sriov_plm remains present.
				return sys.ExecResult{ExitCode: 1, Stderr: "modprobe: FATAL: Module geforce_sriov_plm is in use.\n"}, nil
			}
			return sys.ExecResult{}, nil
		}

		cfg := config.Default()
		cfg.BDFs = []devices.BDF{adaBDF}
		cfg.VFs = 8
		cfg.ARI = true
		cfg.VFBAR1 = "4g"
		cfg.TensorFP32 = true

		var out bytes.Buffer
		err := Run(context.Background(), fh, cfg, fastOpts(&out))
		if err == nil {
			t.Fatalf("expected ExitColdCycle when geforce_sriov_plm stays pinned, got nil\nlog:\n%s", out.String())
		}
		var ex *ExitError
		if !errors.As(err, &ex) || ex.Code != ExitColdCycle {
			t.Fatalf("expected ExitColdCycle (%d), got %T (%v)\nlog:\n%s", ExitColdCycle, err, err, out.String())
		}
		if !errors.Is(err, errPLMModulePinned) {
			t.Fatalf("expected error wrapping errPLMModulePinned, got %v", err)
		}
		if strings.Contains(out.String(), "SEC2 PLM update succeeded") {
			t.Fatalf("must not log PLM success when module is pinned:\n%s", out.String())
		}

		// Verify prepare-attempt persisted with current boot ID.
		rawAttempt, rerr := fh.ReadFile(config.PrepareAttemptPath)
		if rerr != nil {
			t.Fatalf("expected %s to be written on pinned PLM abort: %v", config.PrepareAttemptPath, rerr)
		}
		rec := config.ParsePrepareAttempt(rawAttempt)
		curBoot, _ := fh.BootID()
		if rec.BootID != curBoot || !strings.Contains(rec.Reason, "plm-pinned") || !strings.Contains(rec.Reason, adaBDF.String()) {
			t.Fatalf("unexpected prepare-attempt record: %+v (raw=%q)", rec, string(rawAttempt))
		}

		// Verify ZERO BAR0 writes occurred after PLM pin.
		if mockPCI.bar0[adaBDF][booter.RegHideLatch] != booter.ValHideARI {
			bar0Writes = append(bar0Writes, booter.RegHideLatch)
		}
		if _, wrote := mockPCI.bar0[adaBDF][booter.RegVFBAR1Size]; wrote {
			bar0Writes = append(bar0Writes, booter.RegVFBAR1Size)
		}
		if _, wrote := mockPCI.bar0[adaBDF][booter.RegSpeedSelect0]; wrote {
			bar0Writes = append(bar0Writes, booter.RegSpeedSelect0)
		}
		if len(bar0Writes) > 0 {
			t.Fatalf("pinned geforce_sriov_plm must skip all BAR0 writes, found writes to: %x", bar0Writes)
		}

		// Verify ZERO PCI remove/rescan, ZERO modprobe geforce_sriov, ZERO modprobe nvidia.
		if raw, _ := fh.ReadFile(devReal + "/remove"); string(raw) != "" {
			t.Fatalf("pinned geforce_sriov_plm must not hot-remove PF; remove=%q", string(raw))
		}
		if raw, _ := fh.ReadFile(brRescan); string(raw) != "" {
			t.Fatalf("pinned geforce_sriov_plm must not trigger bridge rescan; rescan=%q", string(raw))
		}
		for _, c := range cmds {
			if strings.HasPrefix(c, "modprobe nvidia") || strings.HasPrefix(c, "modprobe geforce_sriov ") || c == "modprobe geforce_sriov" {
				t.Fatalf("pinned geforce_sriov_plm must abort before %q; cmds=%v", c, cmds)
			}
		}

		// A subsequent Run on the same boot must refuse immediately via prepare-attempt.
		cmds = nil
		out.Reset()
		err2 := Run(context.Background(), fh, cfg, fastOpts(&out))
		var ex2 *ExitError
		if !errors.As(err2, &ex2) || ex2.Code != ExitColdCycle {
			t.Fatalf("subsequent same-boot Run expected ExitColdCycle via prepare-attempt, got %v", err2)
		}
		if len(cmds) != 0 {
			t.Fatalf("subsequent same-boot Run should abort before any commands, got %v", cmds)
		}
	})

	t.Run("preexisting_pinned_plm_aborts_before_modprobe_load", func(t *testing.T) {
		fh := sys.NewFakeHost()
		addFakeCard(fh, fakeCardSpec{
			bdf: adaBDF.String(), deviceID: 0x2783, hasSRIOV: false, numVFs: 0, ariCapable: true,
		})
		fh.AddFile("/sys/module/geforce_sriov_plm/refcnt", "1\n")

		mockPCI := newMockPCIAccessor()
		mockPCI.initCard(adaBDF, makeAuditReBARConfigSpace(), map[uint32]uint32{
			booter.RegPMCBoot42: 0x194000a1,
			booter.PLMSriovARI:  booter.PLMColdLocked,
			booter.PLMVFBAR1:    booter.PLMColdLocked,
		})
		withMockPCIAccessor(t, mockPCI)
		withMockPLMBooterPreparer(t, mockPLMBooterPreparer{})

		var sawLoad bool
		fh.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			if name == "modinfo" {
				return sys.ExecResult{Stdout: "filename: ok\n"}, nil
			}
			if name == "modprobe" && len(args) >= 1 && args[0] == "geforce_sriov_plm" {
				sawLoad = true
				return sys.ExecResult{}, nil
			}
			if name == "modprobe" && len(args) == 2 && args[0] == "-r" && args[1] == "geforce_sriov_plm" {
				return sys.ExecResult{ExitCode: 1, Stderr: "modprobe: FATAL: Module geforce_sriov_plm is in use.\n"}, nil
			}
			return sys.ExecResult{}, nil
		}

		cfg := config.Default()
		cfg.BDFs = []devices.BDF{adaBDF}
		cfg.VFs = 8
		cfg.ARI = true
		cfg.TensorFP32 = false

		var out bytes.Buffer
		err := Run(context.Background(), fh, cfg, fastOpts(&out))
		var ex *ExitError
		if !errors.As(err, &ex) || ex.Code != ExitColdCycle || !errors.Is(err, errPLMModulePinned) {
			t.Fatalf("expected ExitColdCycle wrapping errPLMModulePinned, got %v", err)
		}
		if sawLoad {
			t.Fatalf("must not invoke modprobe geforce_sriov_plm when module is already pinned")
		}
		if _, statErr := fh.Stat(config.PrepareAttemptPath); statErr != nil {
			t.Fatalf("expected %s written for preexisting pinned module: %v", config.PrepareAttemptPath, statErr)
		}
	})
}

func TestAudit064_Audit10_P1_PinnedPLMNonBypassableWithClearLockAndForce(t *testing.T) {
	adaBDF, _ := devices.ParsePF("0000:03:00.0")
	devReal := "/sys/devices/pci0000:00/0000:00:03.0/0000:03:00.0"
	brRescan := "/sys/devices/pci0000:00/0000:00:03.0/pci_bus/0000:03/rescan"

	newPostPLMPinHost := func(t *testing.T) (*sys.FakeHost, *mockPCIAccessor, *[]string) {
		t.Helper()
		fh := sys.NewFakeHost()
		addFakeCard(fh, fakeCardSpec{
			bdf: adaBDF.String(), deviceID: 0x2783, hasSRIOV: false, numVFs: 0, ariCapable: true,
		})
		fh.AddFile(devReal+"/remove", "")
		fh.AddFile(brRescan, "")
		// Post-PLM-write pinned state: PLMs are ALREADY open (0xffffffff), module is pinned,
		// and prepare-attempt holds a plm-pinned lock from the current boot.
		fh.AddFile("/sys/module/geforce_sriov_plm/refcnt", "1\n")
		curBoot, _ := fh.BootID()
		fh.AddFileBytes(config.PrepareAttemptPath, config.FormatPrepareAttempt(config.PrepareAttempt{
			BootID: curBoot,
			Reason: "plm-pinned:" + adaBDF.String() + ": geforce_sriov_plm pinned (unquiesced firmware/DMA); cold power cycle required",
		}), 0o644)

		mockPCI := newMockPCIAccessor()
		mockPCI.initCard(adaBDF, makeAuditReBARConfigSpace(), map[uint32]uint32{
			booter.RegPMCBoot42:    0x194000a1,
			booter.PLMSriovARI:     booter.PLMOpen,
			booter.PLMVFBAR1:       booter.PLMOpen,
			booter.PLMFeatOvr:      booter.PLMOpen,
			booter.RegFeatReadout1: 0x00410080,
			booter.RegHideLatch:    booter.ValHideARI,
		})
		withMockPCIAccessor(t, mockPCI)
		withMockPLMBooterPreparer(t, mockPLMBooterPreparer{})

		var cmds []string
		fh.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			cmds = append(cmds, name+" "+strings.Join(args, " "))
			if name == "modprobe" && len(args) == 2 && args[0] == "-r" && args[1] == "geforce_sriov_plm" {
				return sys.ExecResult{ExitCode: 1, Stderr: "modprobe: FATAL: Module geforce_sriov_plm is in use.\n"}, nil
			}
			return sys.ExecResult{}, nil
		}
		return fh, mockPCI, &cmds
	}

	cfg := config.Default()
	cfg.BDFs = []devices.BDF{adaBDF}
	cfg.VFs = 8
	cfg.ARI = true
	cfg.VFBAR1 = "4g"
	cfg.TensorFP32 = true

	t.Run("plain_activate_omits_clear_lock_and_force_hints_on_plm_pinned", func(t *testing.T) {
		fh, _, cmds := newPostPLMPinHost(t)
		var out bytes.Buffer
		err := Run(context.Background(), fh, cfg, fastOpts(&out))
		var ex *ExitError
		if !errors.As(err, &ex) || ex.Code != ExitColdCycle {
			t.Fatalf("expected ExitColdCycle, got %v", err)
		}
		if strings.Contains(err.Error(), "--clear-lock") || strings.Contains(err.Error(), "--force") {
			t.Fatalf("plm-pinned activate error must NOT suggest --clear-lock or --force: %q", err.Error())
		}
		if !strings.Contains(strings.ToLower(err.Error()), "cold power cycle") {
			t.Fatalf("plm-pinned activate error must instruct cold power cycle: %q", err.Error())
		}
		if len(*cmds) != 0 {
			t.Fatalf("plain activate on plm-pinned lock should run 0 commands, got %v", *cmds)
		}
	})

	for _, tc := range []struct {
		name      string
		clearLock bool
		force     bool
	}{
		{"clear_lock_still_aborts_with_ExitColdCycle", true, false},
		{"force_still_aborts_with_ExitColdCycle", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fh, mockPCI, cmds := newPostPLMPinHost(t)
			opts := fastOpts(&bytes.Buffer{})
			opts.ClearLock = tc.clearLock
			opts.Force = tc.force

			err := Run(context.Background(), fh, cfg, opts)
			var ex *ExitError
			if !errors.As(err, &ex) || ex.Code != ExitColdCycle || !errors.Is(err, errPLMModulePinned) {
				t.Fatalf("expected ExitColdCycle wrapping errPLMModulePinned, got %v", err)
			}
			// prepare-attempt MUST remain persisted with the plm-pinned reason.
			rawAttempt, rerr := fh.ReadFile(config.PrepareAttemptPath)
			if rerr != nil {
				t.Fatalf("expected %s re-persisted after pinned abort: %v", config.PrepareAttemptPath, rerr)
			}
			rec := config.ParsePrepareAttempt(rawAttempt)
			if !config.IsPLMPinnedReason(rec.Reason) || !strings.Contains(rec.Reason, adaBDF.String()) {
				t.Fatalf("expected preserved plm-pinned reason with BDF, got %+v", rec)
			}
			// ZERO BAR0 writes, ZERO PCI rescan, ZERO modprobe nvidia / geforce_sriov.
			if mockPCI.bar0[adaBDF][booter.RegHideLatch] != booter.ValHideARI {
				t.Fatalf("pinned PLM must block BAR0 RegHideLatch writes")
			}
			if _, wrote := mockPCI.bar0[adaBDF][booter.RegVFBAR1Size]; wrote {
				t.Fatalf("pinned PLM must block BAR0 RegVFBAR1Size writes")
			}
			if raw, _ := fh.ReadFile(devReal + "/remove"); string(raw) != "" {
				t.Fatalf("pinned PLM must block PCI remove; got %q", string(raw))
			}
			if raw, _ := fh.ReadFile(brRescan); string(raw) != "" {
				t.Fatalf("pinned PLM must block PCI rescan; got %q", string(raw))
			}
			for _, c := range *cmds {
				if strings.HasPrefix(c, "modprobe nvidia") || strings.HasPrefix(c, "modprobe geforce_sriov") {
					t.Fatalf("pinned PLM must abort before %q; cmds=%v", c, *cmds)
				}
			}
		})
	}
}

func TestAudit064_Audit10_P2_HostWideActiveVFsBlockLivepatchUnloadOnDeselectedGPU(t *testing.T) {
	gpuA, _ := devices.ParsePF("0000:01:00.0")
	gpuB, _ := devices.ParsePF("0000:02:00.0")

	setupTwoGPUHost := func() (*sys.FakeHost, *[]string) {
		fh := sys.NewFakeHost()
		// GPU A (consumer Ada) is hooked in geforce_sriov and currently has 2 active VFs.
		addFakeCard(fh, fakeCardSpec{
			bdf: gpuA.String(), deviceID: 0x2783, hasSRIOV: true, totalVFs: 4, numVFs: 2, ariCapable: true,
		})
		// GPU B (consumer Ada) has 0 VFs and is the newly selected GPU.
		addFakeCard(fh, fakeCardSpec{
			bdf: gpuB.String(), deviceID: 0x2783, hasSRIOV: false, totalVFs: 0, numVFs: 0, ariCapable: true,
		})
		fh.AddFile("/sys/module/geforce_sriov/refcnt", "0\n")
		fh.AddFile("/sys/module/geforce_sriov/parameters/bdfs", gpuA.String()+"\n")
		fh.AddFile("/sys/module/geforce_sriov/parameters/vfs", "4\n")
		fh.AddFile("/sys/module/geforce_sriov/parameters/ari", "Y\n")
		fh.AddFile("/sys/module/geforce_sriov/parameters/msix", "N\n")

		var cmds []string
		fh.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			cmds = append(cmds, name+" "+strings.Join(args, " "))
			if name == "modinfo" && len(args) == 1 && args[0] == "geforce_sriov_plm" {
				return sys.ExecResult{Stdout: "filename: ok\n"}, nil
			}
			return sys.ExecResult{}, nil
		}
		return fh, &cmds
	}

	t.Run("ensureLivepatch_reload_refuses_unload_when_deselected_gpuA_has_active_vfs", func(t *testing.T) {
		fh, cmds := setupTwoGPUHost()
		cardB := InspectCard(fh, gpuB)
		cfg := config.Default()
		cfg.BDFs = []devices.BDF{gpuB}
		cfg.VFs = 4
		plan := PlanLivepatch(cfg, []CardInfo{cardB})

		var out bytes.Buffer
		reloaded, err := ensureLivepatch(context.Background(), fh, []CardInfo{cardB}, plan, fastOpts(&out))
		if err != nil {
			t.Fatalf("ensureLivepatch returned unexpected error: %v", err)
		}
		if reloaded {
			t.Fatalf("ensureLivepatch must not reload geforce_sriov while deselected %s has active VFs", gpuA)
		}
		for _, c := range *cmds {
			if strings.Contains(c, "modprobe -r geforce_sriov") {
				t.Fatalf("ensureLivepatch unloaded geforce_sriov while deselected %s has active VFs! cmds=%v", gpuA, *cmds)
			}
		}
		if !strings.Contains(out.String(), gpuA.String()) {
			t.Fatalf("expected warning mentioning busy deselected %s, got:\n%s", gpuA, out.String())
		}
	})

	t.Run("ensureLivepatch_unload_refuses_when_no_livepatch_needed_and_deselected_gpuA_has_active_vfs", func(t *testing.T) {
		fh, cmds := setupTwoGPUHost()
		cardB := InspectCard(fh, gpuB)
		plan := LivepatchPlan{AnyLivepatch: false}

		var out bytes.Buffer
		reloaded, err := ensureLivepatch(context.Background(), fh, []CardInfo{cardB}, plan, fastOpts(&out))
		if err != nil || reloaded {
			t.Fatalf("ensureLivepatch(AnyLivepatch=false) reloaded=%v err=%v", reloaded, err)
		}
		for _, c := range *cmds {
			if strings.Contains(c, "modprobe -r geforce_sriov") {
				t.Fatalf("ensureLivepatch unloaded geforce_sriov while deselected %s has active VFs! cmds=%v", gpuA, *cmds)
			}
		}
		if !strings.Contains(out.String(), gpuA.String()) {
			t.Fatalf("expected warning mentioning busy deselected %s, got:\n%s", gpuA, out.String())
		}
	})

	t.Run("runPLMHelper_refuses_livepatch_unload_when_deselected_gpuA_has_active_vfs", func(t *testing.T) {
		fh, cmds := setupTwoGPUHost()
		withMockPLMBooterPreparer(t, mockPLMBooterPreparer{})
		mockPCI := newMockPCIAccessor()
		mockPCI.initCard(gpuB, makeAuditReBARConfigSpace(), map[uint32]uint32{
			booter.RegPMCBoot42: 0x194000a1,
			booter.PLMSriovARI:  booter.PLMColdLocked,
			booter.PLMVFBAR1:    booter.PLMColdLocked,
		})
		cardB := InspectCard(fh, gpuB)
		ariPLM := uint32(booter.PLMColdLocked)
		bar1PLM := uint32(booter.PLMColdLocked)
		featPLM := uint32(0)

		var out bytes.Buffer
		ran, reason, fellBack, err := runPLMHelper(context.Background(), mockPCI, fh, []CardInfo{cardB}, &cardB, true, false, &ariPLM, &bar1PLM, &featPLM, fastOpts(&out))
		if err != nil || ran || !fellBack || reason != "active-vfs" {
			t.Fatalf("runPLMHelper = (ran=%v, reason=%q, fellBack=%v, err=%v), want (false, active-vfs, true, nil)", ran, reason, fellBack, err)
		}
		for _, c := range *cmds {
			if strings.Contains(c, "modprobe -r geforce_sriov") || strings.Contains(c, "modprobe geforce_sriov_plm") {
				t.Fatalf("runPLMHelper must not unload geforce_sriov or load geforce_sriov_plm while deselected %s has active VFs; cmds=%v", gpuA, *cmds)
			}
		}
		if !strings.Contains(out.String(), gpuA.String()) {
			t.Fatalf("expected warning mentioning busy deselected %s, got:\n%s", gpuA, out.String())
		}
	})
}
