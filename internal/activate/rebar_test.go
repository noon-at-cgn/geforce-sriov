package activate

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"io/fs"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/noon-at-cgn/geforce-sriov/internal/booter"
	"github.com/noon-at-cgn/geforce-sriov/internal/config"
	"github.com/noon-at-cgn/geforce-sriov/internal/devices"
	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
)

// mockPCIAccessor simulates PCI config space (4 KiB) and BAR0 MMIO registers
// per BDF without touching any real OS files or hardware.
type mockPCIAccessor struct {
	cfg         map[devices.BDF][]byte
	bar0        map[devices.BDF]map[uint32]uint32
	bar0Ops     []string
	cfgOps      []string
	failBAR0    bool
	onBAR0Write func(bdf devices.BDF, offset, val uint32, regs map[uint32]uint32)
}

func newMockPCIAccessor() *mockPCIAccessor {
	return &mockPCIAccessor{
		cfg:  make(map[devices.BDF][]byte),
		bar0: make(map[devices.BDF]map[uint32]uint32),
	}
}

func (m *mockPCIAccessor) initCard(bdf devices.BDF, cfg []byte, bar0 map[uint32]uint32) {
	buf := make([]byte, 0x1000)
	copy(buf, cfg)
	m.cfg[bdf] = buf
	regs := make(map[uint32]uint32, len(bar0))
	for k, v := range bar0 {
		regs[k] = v
	}
	m.bar0[bdf] = regs
}

func (m *mockPCIAccessor) ReadConfig(_ sys.Host, bdf devices.BDF, offset int64, size int) ([]byte, error) {
	buf, ok := m.cfg[bdf]
	if !ok || offset < 0 || offset+int64(size) > int64(len(buf)) {
		return nil, fmt.Errorf("mock config read OOB %s @ 0x%x+%d", bdf, offset, size)
	}
	out := make([]byte, size)
	copy(out, buf[offset:offset+int64(size)])
	return out, nil
}

func (m *mockPCIAccessor) WriteConfig(_ sys.Host, bdf devices.BDF, offset int64, data []byte) error {
	buf, ok := m.cfg[bdf]
	if !ok || offset < 0 || offset+int64(len(data)) > int64(len(buf)) {
		return fmt.Errorf("mock config write OOB %s @ 0x%x+%d", bdf, offset, len(data))
	}
	copy(buf[offset:offset+int64(len(data))], data)
	m.cfgOps = append(m.cfgOps, fmt.Sprintf("%s:cfg[0x%x]=%x", bdf, offset, data))
	return nil
}

func (m *mockPCIAccessor) ReadBAR0U32(_ sys.Host, bdf devices.BDF, offset uint32) (uint32, error) {
	if m.failBAR0 {
		return 0, fmt.Errorf("mock BAR0 read error")
	}
	regs, ok := m.bar0[bdf]
	if !ok {
		return 0, errBAR0Unavailable
	}
	m.bar0Ops = append(m.bar0Ops, fmt.Sprintf("R:%s:0x%06x", bdf, offset))
	return regs[offset], nil
}

func (m *mockPCIAccessor) WriteBAR0U32(_ sys.Host, bdf devices.BDF, offset uint32, val uint32) error {
	if m.failBAR0 {
		return fmt.Errorf("mock BAR0 write error")
	}
	regs, ok := m.bar0[bdf]
	if !ok {
		return errBAR0Unavailable
	}
	regs[offset] = val
	m.bar0Ops = append(m.bar0Ops, fmt.Sprintf("W:%s:0x%06x=0x%08x", bdf, offset, val))
	if m.onBAR0Write != nil {
		m.onBAR0Write(bdf, offset, val, regs)
	}
	return nil
}

func withMockPCIAccessor(t *testing.T, acc pciAccessor) {
	t.Helper()
	prev := defaultPCIAccessor
	defaultPCIAccessor = acc
	t.Cleanup(func() { defaultPCIAccessor = prev })
}

func makeBlackwellVFReBARConfig(hwTotalVFs uint16, capReg, ctrlReg uint32) []byte {
	cfg := make([]byte, 0x1000)
	// PCI_COMMAND_MEMORY set
	binary.LittleEndian.PutUint16(cfg[0x04:0x06], pciCommandMemory)
	// Extended cap at 0x100: SR-IOV (0x0010), version 1, next = 0x140
	binary.LittleEndian.PutUint32(cfg[0x100:0x104], (uint32(0x140)<<20)|(1<<16)|uint32(devices.ExtCapIDSRIOV))
	binary.LittleEndian.PutUint16(cfg[0x10e:0x110], hwTotalVFs)
	// Extended cap at 0x140: VF ReBAR (0x0024), version 1, next = 0
	binary.LittleEndian.PutUint32(cfg[0x140:0x144], (1<<16)|uint32(extCapIDVFReBAR))
	binary.LittleEndian.PutUint32(cfg[0x144:0x148], capReg)
	binary.LittleEndian.PutUint32(cfg[0x148:0x14c], ctrlReg)
	return cfg
}

func TestHWTotalVFsAndVerifyLivepatchParams(t *testing.T) {
	adaBDF, _ := devices.ParsePF("0000:03:00.0")
	bwBDF, _ := devices.ParsePF("0000:04:00.0")

	t.Run("inspect_prefers_hw_totalvfs_over_intercepted_config", func(t *testing.T) {
		fh := sys.NewFakeHost()
		// Simulate bus->ops->read() returning raised TotalVFs=8 in PCI config space,
		// while /sys/module/geforce_sriov/parameters/hw_totalvfs records true HW TotalVFs=1.
		addFakeCard(fh, fakeCardSpec{
			bdf: "0000:03:00.0", deviceID: 0x2783, hasSRIOV: true, totalVFs: 8, hwTotalVFs: 8, ariCapable: true,
		})
		addFakeCard(fh, fakeCardSpec{
			bdf: "0000:04:00.0", deviceID: 0x2d04, hasSRIOV: true, totalVFs: 8, hwTotalVFs: 8, ariCapable: true,
		})
		fh.AddFile("/sys/module/geforce_sriov/refcnt", "0\n")
		fh.AddFile("/sys/module/geforce_sriov/parameters/hw_totalvfs", "0000:03:00.0=1,0000:04:00.0=1\n")

		cAda := InspectCard(fh, adaBDF)
		cBW := InspectCard(fh, bwBDF)
		if cAda.HWTotalVFs != 1 || cBW.HWTotalVFs != 1 {
			t.Fatalf("expected HWTotalVFs=1 from hw_totalvfs, got ada=%d bw=%d", cAda.HWTotalVFs, cBW.HWTotalVFs)
		}

		// With hw_totalvfs=1 preserved, PlanLivepatch still knows Blackwell needs vfcount=8.
		cfg := config.Default()
		cfg.BDFs = []devices.BDF{bwBDF}
		cfg.VFs = 8
		lp := PlanLivepatch(cfg, []CardInfo{cBW})
		if !lp.AnyLivepatch || len(lp.BlackwellBDFs) != 1 || lp.BlackwellVFs != 8 {
			t.Fatalf("unexpected PlanLivepatch with hw_totalvfs=1: %+v", lp)
		}
		wantArgs := []string{"geforce_sriov", "vfcount_bdfs=0000:04:00.0", "vfcount_vfs=8", "ari=1", "msix=1"}
		if got := lp.ModprobeArgs(); !reflect.DeepEqual(got, wantArgs) {
			t.Fatalf("ModprobeArgs() = %v, want %v", got, wantArgs)
		}
		// Never emit blackwell_* alongside vfcount_*.
		for _, a := range lp.ModprobeArgs() {
			if strings.HasPrefix(a, "blackwell_") {
				t.Fatalf("ModprobeArgs emitted forbidden dual alias %q: %v", a, lp.ModprobeArgs())
			}
		}
	})

	t.Run("verify_accepts_vfcount_or_blackwell_and_rejects_both", func(t *testing.T) {
		plan := LivepatchPlan{
			BlackwellBDFs: []devices.BDF{bwBDF},
			BlackwellVFs:  4,
			ARI:           true,
			MSIX:          true,
			AnyLivepatch:  true,
		}

		// Case 1: generalized vfcount_bdfs / vfcount_vfs.
		fh1 := sys.NewFakeHost()
		fh1.AddFile("/sys/module/geforce_sriov/parameters/bdfs", "\n")
		fh1.AddFile("/sys/module/geforce_sriov/parameters/vfcount_bdfs", "0000:04:00.0\n")
		fh1.AddFile("/sys/module/geforce_sriov/parameters/vfcount_vfs", "4\n")
		fh1.AddFile("/sys/module/geforce_sriov/parameters/blackwell_bdfs", "\n")
		fh1.AddFile("/sys/module/geforce_sriov/parameters/blackwell_vfs", "0\n")
		fh1.AddFile("/sys/module/geforce_sriov/parameters/ari", "Y\n")
		fh1.AddFile("/sys/module/geforce_sriov/parameters/msix", "Y\n")
		fh1.AddFile("/sys/module/geforce_sriov/parameters/pf_vfs", "\n")
		if ok, diff := VerifyLivepatchParams(fh1, plan); !ok {
			t.Fatalf("VerifyLivepatchParams(vfcount_*) failed: %s", diff)
		}

		// Case 2: legacy blackwell_bdfs / blackwell_vfs alias.
		fh2 := sys.NewFakeHost()
		fh2.AddFile("/sys/module/geforce_sriov/parameters/bdfs", "\n")
		fh2.AddFile("/sys/module/geforce_sriov/parameters/vfcount_bdfs", "\n")
		fh2.AddFile("/sys/module/geforce_sriov/parameters/vfcount_vfs", "0\n")
		fh2.AddFile("/sys/module/geforce_sriov/parameters/blackwell_bdfs", "0000:04:00.0\n")
		fh2.AddFile("/sys/module/geforce_sriov/parameters/blackwell_vfs", "4\n")
		fh2.AddFile("/sys/module/geforce_sriov/parameters/ari", "Y\n")
		fh2.AddFile("/sys/module/geforce_sriov/parameters/msix", "Y\n")
		fh2.AddFile("/sys/module/geforce_sriov/parameters/pf_vfs", "\n")
		if ok, diff := VerifyLivepatchParams(fh2, plan); !ok {
			t.Fatalf("VerifyLivepatchParams(blackwell_*) failed: %s", diff)
		}

		// Case 3: both non-empty -> rejected.
		fh2.AddFile("/sys/module/geforce_sriov/parameters/vfcount_bdfs", "0000:04:00.0\n")
		if ok, _ := VerifyLivepatchParams(fh2, plan); ok {
			t.Fatalf("expected VerifyLivepatchParams to reject both vfcount_bdfs and blackwell_bdfs set")
		}
	})
}

func TestEnsureLivepatchCleanRmmodReloadVsBusyVFs(t *testing.T) {
	bwBDF, _ := devices.ParsePF("0000:04:00.0")
	ampBDF, _ := devices.ParsePF("0000:01:00.0")

	seedLoaded := func(fh *sys.FakeHost, bdf string, vfs int) {
		fh.AddFile("/sys/module/geforce_sriov/refcnt", "0\n")
		fh.AddFile("/sys/module/geforce_sriov/parameters/bdfs", "\n")
		fh.AddFile("/sys/module/geforce_sriov/parameters/vfs", "4\n")
		fh.AddFile("/sys/module/geforce_sriov/parameters/vfcount_bdfs", bdf+"\n")
		fh.AddFile("/sys/module/geforce_sriov/parameters/vfcount_vfs", fmt.Sprintf("%d\n", vfs))
		fh.AddFile("/sys/module/geforce_sriov/parameters/blackwell_bdfs", "\n")
		fh.AddFile("/sys/module/geforce_sriov/parameters/blackwell_vfs", "0\n")
		fh.AddFile("/sys/module/geforce_sriov/parameters/ari", "Y\n")
		fh.AddFile("/sys/module/geforce_sriov/parameters/msix", "Y\n")
		fh.AddFile("/sys/module/geforce_sriov/parameters/pf_vfs", "\n")
	}

	t.Run("clean_rmmod_reload_when_numvfs_zero", func(t *testing.T) {
		fh := sys.NewFakeHost()
		addFakeCard(fh, fakeCardSpec{
			bdf: "0000:04:00.0", deviceID: 0x2d04, hasSRIOV: true, totalVFs: 4, numVFs: 0, hwTotalVFs: 1, ariCapable: true,
		})
		seedLoaded(fh, "0000:04:00.0", 4)
		wireStandardExecHandler(fh, nil)

		cards := []CardInfo{InspectCard(fh, bwBDF)}
		plan := LivepatchPlan{
			BlackwellBDFs: []devices.BDF{bwBDF},
			BlackwellVFs:  8,
			ARI:           true,
			MSIX:          true,
			AnyLivepatch:  true,
		}
		var out bytes.Buffer
		reloaded, err := ensureLivepatch(context.Background(), fh, cards, plan, fastOpts(&out))
		if err != nil {
			t.Fatalf("ensureLivepatch reload failed: %v\nlog:\n%s", err, out.String())
		}
		if !reloaded {
			t.Fatalf("expected reloaded=true after clean rmmod+reload")
		}
		var sawRemove, sawReload bool
		for _, c := range fh.Calls {
			if c.Name == "modprobe" && reflect.DeepEqual(c.Args, []string{"-r", "geforce_sriov"}) {
				sawRemove = true
			}
			if c.Name == "modprobe" && len(c.Args) > 0 && c.Args[0] == "geforce_sriov" && strings.Contains(strings.Join(c.Args, " "), "vfcount_vfs=8") {
				sawReload = true
			}
		}
		if !sawRemove || !sawReload {
			t.Fatalf("expected modprobe -r then modprobe vfcount_vfs=8, calls=%+v", fh.Calls)
		}
		if strings.Contains(out.String(), "next reboot") {
			t.Fatalf("unexpected reboot warning on clean reload:\n%s", out.String())
		}
	})

	t.Run("reboot_warning_when_numvfs_nonzero", func(t *testing.T) {
		fh := sys.NewFakeHost()
		addFakeCard(fh, fakeCardSpec{
			bdf: "0000:04:00.0", deviceID: 0x2d04, hasSRIOV: true, totalVFs: 4, numVFs: 2, hwTotalVFs: 1, ariCapable: true,
		})
		seedLoaded(fh, "0000:04:00.0", 4)
		wireStandardExecHandler(fh, nil)

		cards := []CardInfo{InspectCard(fh, bwBDF)}
		plan := LivepatchPlan{
			BlackwellBDFs: []devices.BDF{bwBDF},
			BlackwellVFs:  8,
			ARI:           true,
			MSIX:          true,
			AnyLivepatch:  true,
		}
		var out bytes.Buffer
		reloaded, err := ensureLivepatch(context.Background(), fh, cards, plan, fastOpts(&out))
		if err != nil {
			t.Fatalf("ensureLivepatch busy returned unexpected error: %v", err)
		}
		if reloaded {
			t.Fatalf("expected reloaded=false when sriov_numvfs > 0")
		}
		if len(fh.Calls) != 0 {
			t.Fatalf("must not invoke modprobe -r while sriov_numvfs > 0: calls=%+v", fh.Calls)
		}
		if !strings.Contains(out.String(), "next reboot") {
			t.Fatalf("expected reboot warning when sriov_numvfs > 0, got:\n%s", out.String())
		}
	})

	t.Run("clean_rmmod_without_reload_when_no_longer_needed", func(t *testing.T) {
		fh := sys.NewFakeHost()
		addFakeCard(fh, fakeCardSpec{
			bdf: "0000:01:00.0", deviceID: 0x2204, hasSRIOV: true, totalVFs: 16, numVFs: 0, hwTotalVFs: 16, ariCapable: true,
		})
		seedLoaded(fh, "0000:01:00.0", 4)
		wireStandardExecHandler(fh, nil)

		cards := []CardInfo{InspectCard(fh, ampBDF)}
		plan := LivepatchPlan{AnyLivepatch: false}
		var out bytes.Buffer
		unloaded, err := ensureLivepatch(context.Background(), fh, cards, plan, fastOpts(&out))
		if err != nil {
			t.Fatalf("ensureLivepatch unload failed: %v", err)
		}
		if !unloaded {
			t.Fatalf("expected unloaded=true")
		}
		if moduleLoaded(fh, "geforce_sriov") {
			t.Fatalf("expected geforce_sriov unloaded cleanly")
		}
		if len(fh.Calls) != 1 || fh.Calls[0].Name != "modprobe" || !reflect.DeepEqual(fh.Calls[0].Args, []string{"-r", "geforce_sriov"}) {
			t.Fatalf("expected single modprobe -r geforce_sriov call, got %+v", fh.Calls)
		}
	})

	t.Run("rmmod_failure_falls_back_to_reboot_warning", func(t *testing.T) {
		fh := sys.NewFakeHost()
		addFakeCard(fh, fakeCardSpec{
			bdf: "0000:04:00.0", deviceID: 0x2d04, hasSRIOV: true, totalVFs: 4, numVFs: 0, hwTotalVFs: 1, ariCapable: true,
		})
		seedLoaded(fh, "0000:04:00.0", 4)
		fh.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			if name == "modprobe" && len(args) >= 2 && args[0] == "-r" {
				return sys.ExecResult{ExitCode: 1, Stderr: "modprobe: FATAL: Module geforce_sriov is in use."}, nil
			}
			return sys.ExecResult{}, nil
		}

		cards := []CardInfo{InspectCard(fh, bwBDF)}
		plan := LivepatchPlan{
			BlackwellBDFs: []devices.BDF{bwBDF},
			BlackwellVFs:  8,
			ARI:           true,
			MSIX:          true,
			AnyLivepatch:  true,
		}
		var out bytes.Buffer
		reloaded, err := ensureLivepatch(context.Background(), fh, cards, plan, fastOpts(&out))
		if err != nil {
			t.Fatalf("expected graceful fallback warning on modprobe -r failure, got err: %v", err)
		}
		if reloaded {
			t.Fatalf("expected reloaded=false when modprobe -r fails")
		}
		if !strings.Contains(out.String(), "next reboot") {
			t.Fatalf("expected reboot warning when modprobe -r fails, got:\n%s", out.String())
		}
	})
}

func TestAdaARIL0ArmingAndVFReBAR(t *testing.T) {
	adaBDF, _ := devices.ParsePF("0000:03:00.0")

	t.Run("open_plms_fast_skip_arms_ari_msix_rebar_and_routes_vfcount", func(t *testing.T) {
		fh := sys.NewFakeHost()
		addFakeCard(fh, fakeCardSpec{
			bdf:        "0000:03:00.0",
			deviceID:   0x2783,
			hasSRIOV:   false,
			ariCapable: true,
			companions: []struct{ bdf, driver string }{
				{bdf: "0000:03:00.1", driver: "snd_hda_intel"},
			},
		})
		wireStandardExecHandler(fh, map[string][]string{
			"0000:03:00.0": {
				"0000:03:00.4", "0000:03:00.5", "0000:03:00.6", "0000:03:00.7",
				"0000:03:01.0", "0000:03:01.1", "0000:03:01.2", "0000:03:01.3",
			},
		})

		mockPCI := newMockPCIAccessor()
		cfgBytes := make([]byte, 0x1000)
		// PCI_COMMAND initially has bit 0x2 (MEMORY) cleared -> arming must set it!
		binary.LittleEndian.PutUint16(cfgBytes[0x04:0x06], 0x0000)
		// Trap A: MSI-X hide bit 0x41C[29] initially set.
		binary.LittleEndian.PutUint32(cfgBytes[0x41c:0x420], 0x20000005)
		mockPCI.initCard(adaBDF, cfgBytes, map[uint32]uint32{
			booter.PLMSriovARI:   booter.PLMOpen,
			booter.PLMVFBAR1:     booter.PLMOpen,
			booter.RegHideLatch:  booter.ValHideARI,
			booter.RegVFBAR1Size: 0x02100002, // cold 256 MiB
		})
		withMockPCIAccessor(t, mockPCI)

		cfg := config.Default()
		cfg.BDFs = []devices.BDF{adaBDF}
		cfg.VFs = 8
		cfg.ARI = true
		cfg.MSIX = true
		cfg.VFBAR1 = config.VFBAR1Auto

		var out bytes.Buffer
		opts := fastOpts(&out)
		opts.Stage = StageBeforeDaemons
		if err := Run(context.Background(), fh, cfg, opts); err != nil {
			t.Fatalf("Ada ARI L0 Run failed: %v\nlog:\n%s", err, out.String())
		}

		// 1. Verify PCI_COMMAND_MEMORY bit 0x2 was enabled.
		cmd := binary.LittleEndian.Uint16(mockPCI.cfg[adaBDF][0x04:0x06])
		if cmd&pciCommandMemory == 0 {
			t.Fatalf("expected PCI_COMMAND_MEMORY (0x2) set, got 0x%04x", cmd)
		}
		// 2. Verify BAR0 0x08871C = 0x00d00010 (ARI/SR-IOV enabled).
		if got := mockPCI.bar0[adaBDF][booter.RegHideLatch]; got != booter.ValEnableARI {
			t.Fatalf("BAR0 0x08871C = 0x%08x, want 0x%08x", got, booter.ValEnableARI)
		}
		// 3. Verify Trap A: PCI config 0x41C[29] cleared while preserving other bits.
		cya := binary.LittleEndian.Uint32(mockPCI.cfg[adaBDF][0x41c:0x420])
		if cya != 0x00000005 {
			t.Fatalf("PCI cfg 0x41C = 0x%08x, want 0x00000005 (bit 29 cleared)", cya)
		}
		// 4. Verify VF ReBAR BAR0 0x088CE0 = 0x02100006 (4096 MiB for 8 VFs: 8*4096 <= 32768).
		wantBar1, _ := booter.VFBAR1RegValue(4096)
		if got := mockPCI.bar0[adaBDF][booter.RegVFBAR1Size]; got != wantBar1 {
			t.Fatalf("BAR0 0x088CE0 = 0x%08x, want 0x%08x (4096 MiB)", got, wantBar1)
		}
		// 5. Verify Ada routed to vfcount_bdfs= (NOT legacy bdfs=!) with vfcount_vfs=8.
		sawVFCount := false
		for _, call := range fh.Calls {
			if call.Name == "modprobe" && len(call.Args) > 0 && call.Args[0] == "geforce_sriov" {
				joined := strings.Join(call.Args, " ")
				for _, arg := range call.Args[1:] {
					if strings.HasPrefix(arg, "bdfs=") || strings.HasPrefix(arg, "blackwell_") {
						t.Fatalf("ARI-enabled Ada must NOT emit %q: %s", arg, joined)
					}
				}
				if strings.Contains(joined, "vfcount_bdfs=0000:03:00.0") &&
					strings.Contains(joined, "vfcount_vfs=8") &&
					strings.Contains(joined, "ari=1") &&
					strings.Contains(joined, "msix=1") {
					sawVFCount = true
				}
			}
		}
		if !sawVFCount {
			t.Fatalf("expected modprobe geforce_sriov vfcount_bdfs=0000:03:00.0 vfcount_vfs=8, calls=%+v", fh.Calls)
		}
		// 6. Verify Arm B bus-scoped rescan ran and companion .1 was unbound/removed.
		if v, _ := sys.ReadTrimmed(fh, "/sys/devices/pci0000:00/0000:00:03.0/pci_bus/0000:03/rescan"); v != "1" {
			t.Fatalf("expected Arm B bus-scoped rescan=1, got %q", v)
		}
		if _, err := fh.Stat("/sys/bus/pci/rescan"); err == nil {
			t.Fatalf("must NEVER write global /sys/bus/pci/rescan")
		}
	})

	t.Run("auto_vfbar1_scales_down_above_8_vfs", func(t *testing.T) {
		cases := []struct {
			vfs     int
			wantMiB uint64
		}{
			{vfs: 1, wantMiB: 4096},
			{vfs: 4, wantMiB: 4096},
			{vfs: 8, wantMiB: 4096},
			{vfs: 9, wantMiB: 2048},
			{vfs: 16, wantMiB: 2048},
			{vfs: 17, wantMiB: 1024},
			{vfs: 32, wantMiB: 1024},
			{vfs: 64, wantMiB: 512},
		}
		for _, tc := range cases {
			if got := computeAutoVFBAR1MiB(tc.vfs); got != tc.wantMiB {
				t.Fatalf("computeAutoVFBAR1MiB(%d) = %d, want %d", tc.vfs, got, tc.wantMiB)
			}
		}
	})

	t.Run("locked_plms_fall_back_cleanly_to_legacy_4vf_bdfs", func(t *testing.T) {
		fh := sys.NewFakeHost()
		addFakeCard(fh, fakeCardSpec{
			bdf: "0000:03:00.0", deviceID: 0x2783, hasSRIOV: false, ariCapable: true,
		})
		wireStandardExecHandler(fh, map[string][]string{
			"0000:03:00.0": {"0000:03:00.4", "0000:03:00.5", "0000:03:00.6", "0000:03:00.7"},
		})

		mockPCI := newMockPCIAccessor()
		mockPCI.initCard(adaBDF, make([]byte, 0x1000), map[uint32]uint32{
			booter.PLMSriovARI:   booter.PLMColdLocked,
			booter.PLMVFBAR1:     booter.PLMColdLocked,
			booter.RegHideLatch:  booter.ValHideARI,
			booter.RegVFBAR1Size: 0x02100002,
		})
		withMockPCIAccessor(t, mockPCI)

		cfg := config.Default()
		cfg.BDFs = []devices.BDF{adaBDF}
		cfg.VFs = 8 // must clamp to 4 on legacy fallback!

		var out bytes.Buffer
		opts := fastOpts(&out)
		opts.Stage = StageBeforeDaemons
		if err := Run(context.Background(), fh, cfg, opts); err != nil {
			t.Fatalf("locked-PLM fallback Run failed: %v\nlog:\n%s", err, out.String())
		}
		if !strings.Contains(out.String(), "falling back to legacy 4-VF mode") {
			t.Fatalf("expected legacy 4-VF fallback warning, got:\n%s", out.String())
		}
		if got := mockPCI.bar0[adaBDF][booter.RegHideLatch]; got != booter.ValHideARI {
			t.Fatalf("locked PLM must not write 0x08871C, got 0x%08x", got)
		}
		sawLegacy := false
		for _, call := range fh.Calls {
			if call.Name == "modprobe" && len(call.Args) > 0 && call.Args[0] == "geforce_sriov" {
				joined := strings.Join(call.Args, " ")
				if strings.Contains(joined, "bdfs=0000:03:00.0") && strings.Contains(joined, "vfs=4") && !strings.Contains(joined, "vfcount_bdfs=") {
					sawLegacy = true
				}
			}
		}
		if !sawLegacy {
			t.Fatalf("expected legacy bdfs=0000:03:00.0 vfs=4 on locked PLM fallback, calls=%+v", fh.Calls)
		}
	})
}

func TestAmpereARIActiveSkipsHelperAndHighVFUsesVFCount(t *testing.T) {
	ampBDF, _ := devices.ParsePF("0000:01:00.0")

	t.Run("ampere_le_16_vfs_skips_geforce_sriov_ko", func(t *testing.T) {
		fh := sys.NewFakeHost()
		addFakeCard(fh, fakeCardSpec{
			bdf: "0000:01:00.0", deviceID: 0x2204, hasSRIOV: false, ariCapable: true,
		})
		pfReal, _ := fh.Realpath("/sys/bus/pci/devices/0000:01:00.0")
		wireStandardExecHandler(fh, map[string][]string{
			"0000:01:00.0": {"0000:01:00.4", "0000:01:00.5", "0000:01:00.6", "0000:01:00.7"},
		})
		// Simulate Linux sriov_init() discovering Ampere's native TotalVFs=16 once Arm B rescan completes.
		origExec := fh.ExecHandler
		fh.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			if name == "modprobe" && len(args) > 0 && args[0] == "nvidia" {
				fh.AddFile(filepath.Join(pfReal, "sriov_totalvfs"), "16\n")
				fh.AddFile(filepath.Join(pfReal, "sriov_numvfs"), "0\n")
			}
			return origExec(name, args)
		}

		mockPCI := newMockPCIAccessor()
		cfgBytes := make([]byte, 0x1000)
		binary.LittleEndian.PutUint16(cfgBytes[0x04:0x06], pciCommandMemory)
		binary.LittleEndian.PutUint32(cfgBytes[0x41c:0x420], booter.CfgMSIXHideMask)
		mockPCI.initCard(ampBDF, cfgBytes, map[uint32]uint32{
			booter.PLMSriovARI:   booter.PLMOpen,
			booter.PLMVFBAR1:     booter.PLMOpen,
			booter.RegHideLatch:  booter.ValHideARI,
			booter.RegVFBAR1Size: 0x02100002,
		})
		withMockPCIAccessor(t, mockPCI)

		cfg := config.Default()
		cfg.BDFs = []devices.BDF{ampBDF}
		cfg.VFs = 12 // <= 16 native Ampere TotalVFs!

		var out bytes.Buffer
		opts := fastOpts(&out)
		opts.Stage = StageBeforeDaemons
		if err := Run(context.Background(), fh, cfg, opts); err != nil {
			t.Fatalf("Ampere ARI Run failed: %v\nlog:\n%s", err, out.String())
		}
		if v, _ := sys.ReadTrimmed(fh, "/sys/devices/pci0000:00/0000:00:01.0/pci_bus/0000:01/rescan"); v != "1" {
			t.Fatalf("expected Arm B rescan=1 after Ampere L0 ARI/VF-ReBAR arming, got %q", v)
		}
		for _, call := range fh.Calls {
			if call.Name == "modprobe" && len(call.Args) > 0 && call.Args[0] == "geforce_sriov" {
				t.Fatalf("Ampere <=16 VFs with ARI active must skip geforce_sriov.ko, got %+v", call)
			}
		}
		// 12 VFs -> auto VF BAR1 scales to 2048 MiB (n=5 -> 0x02100005).
		wantBar1, _ := booter.VFBAR1RegValue(2048)
		if got := mockPCI.bar0[ampBDF][booter.RegVFBAR1Size]; got != wantBar1 {
			t.Fatalf("Ampere 12-VF BAR0 0x088CE0 = 0x%08x, want 0x%08x (2048 MiB)", got, wantBar1)
		}
	})

	t.Run("ampere_gt_16_vfs_routes_to_vfcount_bdfs", func(t *testing.T) {
		fh := sys.NewFakeHost()
		addFakeCard(fh, fakeCardSpec{
			bdf: "0000:01:00.0", deviceID: 0x2204, hasSRIOV: false, ariCapable: true,
		})
		wireStandardExecHandler(fh, map[string][]string{
			"0000:01:00.0": {"0000:01:00.4"},
		})

		mockPCI := newMockPCIAccessor()
		cfgBytes := make([]byte, 0x1000)
		binary.LittleEndian.PutUint16(cfgBytes[0x04:0x06], pciCommandMemory)
		mockPCI.initCard(ampBDF, cfgBytes, map[uint32]uint32{
			booter.PLMSriovARI:   booter.PLMOpen,
			booter.PLMVFBAR1:     booter.PLMOpen,
			booter.RegHideLatch:  booter.ValHideARI,
			booter.RegVFBAR1Size: 0x02100002,
		})
		withMockPCIAccessor(t, mockPCI)

		cfg := config.Default()
		cfg.BDFs = []devices.BDF{ampBDF}
		cfg.VFs = 24 // > 16 -> needs vfcount_bdfs

		var out bytes.Buffer
		opts := fastOpts(&out)
		opts.Stage = StageBeforeDaemons
		if err := Run(context.Background(), fh, cfg, opts); err != nil {
			t.Fatalf("Ampere 24-VF Run failed: %v\nlog:\n%s", err, out.String())
		}
		sawVFCount := false
		for _, call := range fh.Calls {
			if call.Name == "modprobe" && len(call.Args) > 0 && call.Args[0] == "geforce_sriov" {
				joined := strings.Join(call.Args, " ")
				if strings.Contains(joined, "vfcount_bdfs=0000:01:00.0") && strings.Contains(joined, "vfcount_vfs=24") {
					sawVFCount = true
				}
			}
		}
		if !sawVFCount {
			t.Fatalf("expected Ampere 24-VF to use vfcount_bdfs=0000:01:00.0 vfcount_vfs=24, calls=%+v", fh.Calls)
		}
	})
}

func TestBlackwellVFReBARAndArmBRescan(t *testing.T) {
	bwBDF, _ := devices.ParsePF("0000:04:00.0")

	t.Run("auto_4g_updates_cap_0x148_and_triggers_arm_b_rescan_without_bar0", func(t *testing.T) {
		fh := sys.NewFakeHost()
		// Card already has totalVFs==4==wantVFs so ONLY VF ReBAR triggers Arm B rescan!
		addFakeCard(fh, fakeCardSpec{
			bdf:        "0000:04:00.0",
			deviceID:   0x2d04,
			hasSRIOV:   true,
			totalVFs:   4,
			hwTotalVFs: 4,
			ariCapable: true,
			companions: []struct{ bdf, driver string }{
				{bdf: "0000:04:00.1", driver: "snd_hda_intel"},
			},
		})
		wireStandardExecHandler(fh, map[string][]string{
			"0000:04:00.0": {"0000:04:00.2", "0000:04:00.3", "0000:04:00.4", "0000:04:00.5"},
		})

		mockPCI := newMockPCIAccessor()
		// GB206 cap 0x144 = 0x0007fc00 (64 MiB..16 GiB, codes 6..14); cold ctrl 0x148 = 0xffff0822 (256 MiB).
		mockPCI.initCard(bwBDF, makeBlackwellVFReBARConfig(4, 0x0007fc00, 0xffff0822), nil)
		withMockPCIAccessor(t, mockPCI)

		cfg := config.Default()
		cfg.BDFs = []devices.BDF{bwBDF}
		cfg.VFs = 4
		cfg.VFBAR1 = config.VFBAR1Auto

		var out bytes.Buffer
		opts := fastOpts(&out)
		opts.Stage = StageBeforeDaemons
		if err := Run(context.Background(), fh, cfg, opts); err != nil {
			t.Fatalf("Blackwell VF ReBAR Run failed: %v\nlog:\n%s", err, out.String())
		}

		// Zero BAR0 MMIO ops on Blackwell (no booter_load!).
		if len(mockPCI.bar0Ops) != 0 {
			t.Fatalf("Blackwell must perform zero BAR0 MMIO ops, got %v", mockPCI.bar0Ops)
		}
		// 0x148 must be updated to 0xffff0c22 (code 12 = 4096 MiB; preserving [31:16]=0xffff and [7:0]=0x22).
		gotCtrl := binary.LittleEndian.Uint32(mockPCI.cfg[bwBDF][0x148:0x14c])
		if gotCtrl != 0xffff0c22 {
			t.Fatalf("Blackwell 0x148 = 0x%08x, want 0xffff0c22 (4 GiB)", gotCtrl)
		}
		// Arm B bus-scoped rescan MUST have fired even though totalVFs was already 4!
		if v, _ := sys.ReadTrimmed(fh, "/sys/devices/pci0000:00/0000:00:04.0/pci_bus/0000:04/rescan"); v != "1" {
			t.Fatalf("expected Arm B rescan=1 after Blackwell VF ReBAR change, got %q", v)
		}
	})

	t.Run("explicit_8g_and_unsupported_32g_validation", func(t *testing.T) {
		fh := sys.NewFakeHost()
		addFakeCard(fh, fakeCardSpec{
			bdf: "0000:04:00.0", deviceID: 0x2d04, hasSRIOV: true, totalVFs: 2, hwTotalVFs: 2, ariCapable: true,
		})
		mockPCI := newMockPCIAccessor()
		mockPCI.initCard(bwBDF, makeBlackwellVFReBARConfig(2, 0x0007fc00, 0xffff0822), nil)
		withMockPCIAccessor(t, mockPCI)

		// Explicit 8g -> code 13 (0x0d) -> 0xffff0d22.
		cfg := config.Default()
		cfg.BDFs = []devices.BDF{bwBDF}
		cfg.VFs = 2
		cfg.VFBAR1PerCard[bwBDF] = "8g"
		cards := []CardInfo{InspectCard(fh, bwBDF)}
		var out bytes.Buffer
		rescan, _, err := armCardsPreLoad(fh, cfg, cards, fastOpts(&out))
		if err != nil {
			t.Fatalf("armCardsPreLoad(8g) failed: %v", err)
		}
		if !rescan[bwBDF] {
			t.Fatalf("expected rescan=true after 8g resize")
		}
		if got := binary.LittleEndian.Uint32(mockPCI.cfg[bwBDF][0x148:0x14c]); got != 0xffff0d22 {
			t.Fatalf("0x148 = 0x%08x, want 0xffff0d22", got)
		}

		// Unsupported explicit 32g on GB206 (cap mask 0x0007fc00 tops out at 16g code 14):
		// must warn and NOT mutate 0x148.
		cfg.VFBAR1PerCard[bwBDF] = "32g"
		out.Reset()
		rescan, _, err = armCardsPreLoad(fh, cfg, cards, fastOpts(&out))
		if err != nil {
			t.Fatalf("armCardsPreLoad(32g) returned unexpected error: %v", err)
		}
		if rescan[bwBDF] {
			t.Fatalf("expected rescan=false for unsupported 32g")
		}
		if got := binary.LittleEndian.Uint32(mockPCI.cfg[bwBDF][0x148:0x14c]); got != 0xffff0d22 {
			t.Fatalf("unsupported 32g mutated 0x148 to 0x%08x", got)
		}
		if !strings.Contains(out.String(), "not supported") {
			t.Fatalf("expected warning for unsupported 32g, got:\n%s", out.String())
		}
	})
}

func TestCapkeeperPersistsOverrideBAR1Size(t *testing.T) {
	fh := sys.NewFakeHost()
	bwBDF, _ := devices.ParsePF("0000:04:00.0")
	addFakeCard(fh, fakeCardSpec{
		bdf: "0000:04:00.0", deviceID: 0x2d04, hasSRIOV: true, totalVFs: 2, numVFs: 1, hwTotalVFs: 2, driver: "nvidia",
	})
	addFakeVFs(fh, "0000:04:00.0", []string{"0000:04:00.2"}, "nvidia", 0)
	fh.UnitsActive["nvidia-vgpu-mgr.service"] = true

	// Explicit type=1521 with FRL=Default and VFBAR1="auto": capkeeper restores type 1521 and override_bar1_size=1\n.
	cfg := config.Default()
	cfg.BDFs = []devices.BDF{bwBDF}
	cfg.TypePerCard[bwBDF] = 1521
	cfg.FRL = config.FRLDefault
	cfg.VFBAR1 = config.VFBAR1Auto

	var out bytes.Buffer
	if err := RunRetype(context.Background(), fh, cfg, "", &out); err != nil {
		t.Fatalf("capkeeper RunRetype failed: %v\nlog:\n%s", err, out.String())
	}
	raw, err := fh.ReadFile("/sys/bus/pci/devices/0000:04:00.2/nvidia/vgpu_params")
	if err != nil {
		t.Fatalf("read vgpu_params: %v", err)
	}
	if string(raw) != "linux_interrupt_optimization=1,override_bar1_size=1\n" {
		t.Fatalf("capkeeper vgpu_params = %q, want %q", string(raw), "linux_interrupt_optimization=1,override_bar1_size=1\n")
	}
}

// scaledAda12GXML is a minimal realistic scaled /var/lib/geforce-sriov/vgpuConfig.xml
// for a 12 GiB Ada GPU (target 0x26B1, presented subsystem 0x100C).
const scaledAda12GXML = `<?xml version="1.0" encoding="utf-8"?>
<vgpuconfig>
  <vgpuType id="941" name="NVIDIA RTX6000-Ada-1Q">
    <profileSize>0x40000000</profileSize>
    <framebuffer>0x40000000</framebuffer>
    <fbReservation>0x0</fbReservation>
    <gspHeapSize>0x2000000</gspHeapSize>
  </vgpuType>
  <vgpuType id="942" name="NVIDIA RTX6000-Ada-2Q">
    <profileSize>0x80000000</profileSize>
    <framebuffer>0x78000000</framebuffer>
    <fbReservation>0x8000000</fbReservation>
    <gspHeapSize>0x0</gspHeapSize>
  </vgpuType>
  <vgpuType id="944" name="NVIDIA RTX6000-Ada-4Q">
    <profileSize>0x100000000</profileSize>
    <framebuffer>0xF0000000</framebuffer>
    <fbReservation>0x10000000</fbReservation>
    <gspHeapSize>0x0</gspHeapSize>
  </vgpuType>
  <vgpuType id="945" name="NVIDIA RTX6000-Ada-6Q">
    <profileSize>0x180000000</profileSize>
    <framebuffer>0x168000000</framebuffer>
    <fbReservation>0x18000000</fbReservation>
    <gspHeapSize>0x0</gspHeapSize>
  </vgpuType>
  <vgpuType id="947" name="NVIDIA RTX6000-Ada-12Q">
    <profileSize>0x300000000</profileSize>
    <framebuffer>0x2E0000000</framebuffer>
    <fbReservation>0x20000000</fbReservation>
    <gspHeapSize>0x0</gspHeapSize>
  </vgpuType>
  <pgpu>
    <devId vendorId="0x10DE" deviceId="0x26B1" subsystemVendorId="0x10DE" subsystemId="0x100C"/>
    <supportedVgpu vgpuId="941"><maxVgpus>11</maxVgpus></supportedVgpu>
    <supportedVgpu vgpuId="942"><maxVgpus>6</maxVgpus></supportedVgpu>
    <supportedVgpu vgpuId="944"><maxVgpus>3</maxVgpus></supportedVgpu>
    <supportedVgpu vgpuId="945"><maxVgpus>2</maxVgpus></supportedVgpu>
    <supportedVgpu vgpuId="947"><maxVgpus>1</maxVgpus></supportedVgpu>
  </pgpu>
</vgpuconfig>
`

type eventRecordHost struct {
	*sys.FakeHost
	events []string
}

func (e *eventRecordHost) WriteFile(p string, data []byte, perm fs.FileMode) error {
	if strings.HasSuffix(p, "/nvidia/current_vgpu_type") || strings.HasSuffix(p, "/nvidia/placement_id") {
		parts := strings.Split(p, "/")
		// /sys/bus/pci/devices/<vf>/nvidia/<attr>
		vf := ""
		for i, seg := range parts {
			if seg == "devices" && i+1 < len(parts) {
				vf = parts[i+1]
				break
			}
		}
		attr := filepath.Base(p)
		e.events = append(e.events, fmt.Sprintf("write:%s:%s=%q", vf, attr, string(data)))
	}
	return e.FakeHost.WriteFile(p, data, perm)
}

func (e *eventRecordHost) Run(ctx context.Context, name string, args ...string) (sys.ExecResult, error) {
	if name == "nvidia-smi" {
		e.events = append(e.events, "cmd:"+name+" "+strings.Join(args, " "))
	}
	return e.FakeHost.Run(ctx, name, args...)
}

func TestGap3HeterogeneousStateMachine(t *testing.T) {
	adaBDF, _ := devices.ParsePF("0000:03:00.0")
	bwBDF, _ := devices.ParsePF("0000:04:00.0")
	vfs3 := []string{"0000:03:00.4", "0000:03:00.5", "0000:03:00.6"}

	addPlacementFiles := func(fh *sys.FakeHost, vfs []string) {
		for _, vf := range vfs {
			real, err := fh.Realpath("/sys/bus/pci/devices/" + vf)
			if err != nil {
				t.Fatalf("realpath %s: %v", vf, err)
			}
			fh.AddFile(filepath.Join(real, "nvidia", "placement_id"), "65535\n")
		}
	}

	t.Run("chid0_host_use_refusal", func(t *testing.T) {
		// 1. host_cuda=on + vf_types -> ExitRefused.
		fh := sys.NewFakeHost()
		addFakeCard(fh, fakeCardSpec{bdf: "0000:03:00.0", deviceID: 0x2783, hasSRIOV: true, totalVFs: 3, numVFs: 3, driver: "nvidia"})
		addFakeVFs(fh, "0000:03:00.0", vfs3, "nvidia", 0)
		cfg := config.Default()
		cfg.BDFs = []devices.BDF{adaBDF}
		cfg.VFs = 3
		cfg.HostCUDA = true
		cfg.VFTypesPerCard[adaBDF] = []int{942, 944, 945}
		var out bytes.Buffer
		err := configureCardsVFs(context.Background(), fh, cfg, []CardInfo{InspectCard(fh, adaBDF)}, fastOpts(&out))
		assertExitCode(t, err, ExitRefused)
		if !strings.Contains(err.Error(), "CHID-0") {
			t.Fatalf("expected CHID-0 refusal message, got %v", err)
		}

		// 2. host_display=desktop on boot GPU + vf_types -> ExitRefused.
		fh2 := sys.NewFakeHost()
		addFakeCard(fh2, fakeCardSpec{bdf: "0000:03:00.0", deviceID: 0x2783, bootVGA: true, hasSRIOV: true, totalVFs: 3, numVFs: 3, driver: "nvidia"})
		addFakeVFs(fh2, "0000:03:00.0", vfs3, "nvidia", 0)
		cfg2 := config.Default()
		cfg2.BDFs = []devices.BDF{adaBDF}
		cfg2.VFs = 3
		cfg2.HostDisplay = config.HostDisplayDesktop
		cfg2.VFTypesPerCard[adaBDF] = []int{942, 944, 945}
		err = configureCardsVFs(context.Background(), fh2, cfg2, []CardInfo{InspectCard(fh2, adaBDF)}, fastOpts(&out))
		assertExitCode(t, err, ExitRefused)

		// 3. host_display=desktop on boot GPU 03:00.0, vf_types ONLY on non-boot VM GPU 04:00.0 -> ALLOWED.
		fh3 := sys.NewFakeHost()
		addFakeCard(fh3, fakeCardSpec{bdf: "0000:04:00.0", deviceID: 0x2d04, bootVGA: false, hasSRIOV: true, totalVFs: 2, numVFs: 2, driver: "nvidia"})
		addFakeVFs(fh3, "0000:04:00.0", []string{"0000:04:00.2", "0000:04:00.3"}, "nvidia", 0)
		hetState := "Disabled"
		fh3.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			if name == "nvidia-smi" {
				joined := strings.Join(args, " ")
				if strings.Contains(joined, "-ghm") {
					return sys.ExecResult{Stdout: "vGPU Heterogeneous Mode : " + hetState + "\n"}, nil
				}
				if strings.Contains(joined, "-shm 1") {
					hetState = "Enabled"
					return sys.ExecResult{}, nil
				}
			}
			return sys.ExecResult{}, nil
		}
		cfg3 := config.Default()
		cfg3.BDFs = []devices.BDF{bwBDF}
		cfg3.VFs = 2
		cfg3.HostDisplay = config.HostDisplayDesktop
		cfg3.VFTypesPerCard[bwBDF] = []int{1525, 1521}
		if err := configureCardsVFs(context.Background(), fh3, cfg3, []CardInfo{InspectCard(fh3, bwBDF)}, fastOpts(&out)); err != nil {
			t.Fatalf("mixed-size on non-boot VM GPU should succeed with host_display=desktop: %v", err)
		}
	})

	t.Run("active_vm_refuses_shm_transition", func(t *testing.T) {
		fh := sys.NewFakeHost()
		addFakeCard(fh, fakeCardSpec{bdf: "0000:03:00.0", deviceID: 0x2783, hasSRIOV: true, totalVFs: 3, numVFs: 3, driver: "nvidia"})
		addFakeVFs(fh, "0000:03:00.0", vfs3, "nvidia", 944)
		// VF0 held by running VM (vfio-pci).
		fh.AddSymlink("/sys/devices/pci0000:00/0000:00:03.0/0000:03:00.4/driver", "/sys/bus/pci/drivers/vfio-pci")
		fh.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			if name == "nvidia-smi" && strings.Contains(strings.Join(args, " "), "-ghm") {
				return sys.ExecResult{Stdout: "vGPU Heterogeneous Mode : Enabled\n"}, nil
			}
			if name == "nvidia-smi" && strings.Contains(strings.Join(args, " "), "-shm") {
				t.Fatalf("must not invoke -shm while VF is active in VM")
			}
			return sys.ExecResult{}, nil
		}

		// Clear vf_types (wantMixed=false) with VFBAR1=off, P2P=off, FRL=default and no type so only -shm 0 transition triggers refusal.
		cfg := config.Default()
		cfg.BDFs = []devices.BDF{adaBDF}
		cfg.VFs = 3
		cfg.VFBAR1 = config.VFBAR1Off
		cfg.P2P = config.P2POff
		cfg.FRL = config.FRLDefault

		var out bytes.Buffer
		err := configureCardsVFs(context.Background(), fh, cfg, []CardInfo{InspectCard(fh, adaBDF)}, fastOpts(&out))
		assertExitCode(t, err, ExitRefused)
		if !strings.Contains(err.Error(), "cannot change mixed-size mode") {
			t.Fatalf("expected active-VM -shm refusal, got %v", err)
		}
	})

	t.Run("zeroes_idle_vfs_before_shm1_assigns_descending_and_writes_no_newline_placement_id", func(t *testing.T) {
		fh := sys.NewFakeHost()
		addFakeCard(fh, fakeCardSpec{bdf: "0000:03:00.0", deviceID: 0x2783, hasSRIOV: true, totalVFs: 3, numVFs: 3, driver: "nvidia"})
		// Start with stale idle type 941 on all 3 VFs to verify pre-shm zeroing!
		addFakeVFs(fh, "0000:03:00.0", vfs3, "nvidia", 941)
		addPlacementFiles(fh, vfs3)
		fh.AddFile(config.TypeTableXMLPath, scaledAda12GXML)

		hetState := "Disabled"
		fh.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			if name == "nvidia-smi" {
				joined := strings.Join(args, " ")
				switch {
				case strings.Contains(joined, "--query-gpu=pci.bus_id,memory.total"):
					return sys.ExecResult{Stdout: "00000000:03:00.0, 12282\n"}, nil
				case strings.Contains(joined, "-ghm"):
					return sys.ExecResult{Stdout: "vGPU Heterogeneous Mode : " + hetState + "\n"}, nil
				case strings.Contains(joined, "-shm 1"):
					// Verify RM precondition: ALL VFs MUST already be zeroed before -shm 1!
					for _, vf := range vfs3 {
						if cur := readVFCurrentType(fh, mustParseBDF(t, vf)); cur != 0 {
							return sys.ExecResult{ExitCode: 1, Stderr: fmt.Sprintf("NV_ERR_IN_USE: %s still has type %d", vf, cur)}, nil
						}
					}
					hetState = "Enabled"
					return sys.ExecResult{}, nil
				case strings.Contains(joined, "-ss"):
					return sys.ExecResult{Stdout: "Scheduler Policy : Best Effort\n"}, nil
				}
			}
			return sys.ExecResult{}, nil
		}

		rec := &eventRecordHost{FakeHost: fh}
		cfg := config.Default()
		cfg.BDFs = []devices.BDF{adaBDF}
		cfg.VFs = 3
		// Intentionally ascending user order: 2Q (942), 4Q (944), 6Q (945)!
		// Solver must assign in DESCENDING profileSize order: VF2 (6Q, pid=0) -> VF1 (4Q, pid=8) -> VF0 (2Q, pid=6).
		cfg.VFTypesPerCard[adaBDF] = []int{942, 944, 945}

		var out bytes.Buffer
		if err := configureCardsVFs(context.Background(), rec, cfg, []CardInfo{InspectCard(rec, adaBDF)}, fastOpts(&out)); err != nil {
			t.Fatalf("mixed-size configureCardsVFs failed: %v\nlog:\n%s\nevents:\n%v", err, out.String(), rec.events)
		}

		// 1. Verify all 3 idle VFs were zeroed BEFORE -shm 1.
		shmIdx := -1
		zeroCountBeforeSHM := 0
		var assignOrder []string
		for i, ev := range rec.events {
			if strings.Contains(ev, "-shm 1") {
				shmIdx = i
			}
			if shmIdx < 0 && strings.Contains(ev, `current_vgpu_type="0"`) {
				zeroCountBeforeSHM++
			}
			if shmIdx >= 0 && strings.Contains(ev, ":current_vgpu_type=") && !strings.Contains(ev, `="0"`) {
				assignOrder = append(assignOrder, ev)
			}
		}
		if shmIdx < 0 {
			t.Fatalf("expected nvidia-smi -shm 1 call, events=%v", rec.events)
		}
		if zeroCountBeforeSHM != 3 {
			t.Fatalf("expected all 3 idle VFs zeroed before -shm 1, got %d; events=%v", zeroCountBeforeSHM, rec.events)
		}

		// 2. Verify strictly DESCENDING profileSize assignment order: 6Q (VF2) -> 4Q (VF1) -> 2Q (VF0).
		wantOrder := []string{
			`write:0000:03:00.6:current_vgpu_type="945"`,
			`write:0000:03:00.5:current_vgpu_type="944"`,
			`write:0000:03:00.4:current_vgpu_type="942"`,
		}
		if !reflect.DeepEqual(assignOrder, wantOrder) {
			t.Fatalf("mixed-size assignment order = %v, want descending %v", assignOrder, wantOrder)
		}

		// 3. Verify exact placement_id bytes: strictly NO trailing newline, len <= 4, exact solved IDs [6, 8, 0].
		wantPIDs := map[string]string{
			"0000:03:00.4": "6", // 2Q -> [6..8)
			"0000:03:00.5": "8", // 4Q -> [8..12)
			"0000:03:00.6": "0", // 6Q -> [0..6)
		}
		for vf, wantPID := range wantPIDs {
			raw, err := fh.ReadFile("/sys/bus/pci/devices/" + vf + "/nvidia/placement_id")
			if err != nil {
				t.Fatalf("%s: read placement_id: %v", vf, err)
			}
			if bytes.Contains(raw, []byte("\n")) || len(raw) > 4 {
				t.Fatalf("%s: placement_id %q must have NO newline and len <= 4", vf, string(raw))
			}
			if string(raw) != wantPID {
				t.Fatalf("%s: placement_id = %q, want %q", vf, string(raw), wantPID)
			}
		}
	})

	t.Run("shm_1_failure_never_swallowed_and_not_supported_fails", func(t *testing.T) {
		// Case A: -shm 1 exits non-zero -> ExitFail.
		fh := sys.NewFakeHost()
		addFakeCard(fh, fakeCardSpec{bdf: "0000:03:00.0", deviceID: 0x2783, hasSRIOV: true, totalVFs: 3, numVFs: 3, driver: "nvidia"})
		addFakeVFs(fh, "0000:03:00.0", vfs3, "nvidia", 0)
		fh.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			if name == "nvidia-smi" {
				joined := strings.Join(args, " ")
				if strings.Contains(joined, "-ghm") {
					return sys.ExecResult{Stdout: "vGPU Heterogeneous Mode : Disabled\n"}, nil
				}
				if strings.Contains(joined, "-shm 1") {
					return sys.ExecResult{ExitCode: 1, Stderr: "Failed to enable heterogeneous mode: Not Supported"}, nil
				}
			}
			return sys.ExecResult{}, nil
		}
		cfg := config.Default()
		cfg.BDFs = []devices.BDF{adaBDF}
		cfg.VFs = 3
		cfg.VFTypesPerCard[adaBDF] = []int{942, 944, 945}
		var out bytes.Buffer
		err := configureCardsVFs(context.Background(), fh, cfg, []CardInfo{InspectCard(fh, adaBDF)}, fastOpts(&out))
		assertExitCode(t, err, ExitFail)

		// Case B: -ghm reports Not Supported -> ExitFail immediately without trying -shm 1.
		fh2 := sys.NewFakeHost()
		addFakeCard(fh2, fakeCardSpec{bdf: "0000:03:00.0", deviceID: 0x2783, hasSRIOV: true, totalVFs: 3, numVFs: 3, driver: "nvidia"})
		addFakeVFs(fh2, "0000:03:00.0", vfs3, "nvidia", 0)
		fh2.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			if name == "nvidia-smi" {
				joined := strings.Join(args, " ")
				if strings.Contains(joined, "-ghm") {
					return sys.ExecResult{Stdout: "Heterogeneous Time-Slice Sizes : Not Supported\n"}, nil
				}
				if strings.Contains(joined, "-shm 1") {
					t.Fatalf("should fail on -ghm Not Supported before calling -shm 1")
				}
			}
			return sys.ExecResult{}, nil
		}
		err = configureCardsVFs(context.Background(), fh2, cfg, []CardInfo{InspectCard(fh2, adaBDF)}, fastOpts(&out))
		assertExitCode(t, err, ExitFail)
	})

	t.Run("shm_0_reset_when_vf_types_cleared_and_not_supported_tolerance", func(t *testing.T) {
		// Case A: GPU is Enabled, vf_types cleared -> zeroes idle VFs, runs -shm 0, re-queries -ghm, assigns uniform type 944.
		fh := sys.NewFakeHost()
		addFakeCard(fh, fakeCardSpec{bdf: "0000:03:00.0", deviceID: 0x2783, hasSRIOV: true, totalVFs: 3, numVFs: 3, driver: "nvidia"})
		addFakeVFs(fh, "0000:03:00.0", vfs3, "nvidia", 942)
		hetState := "Enabled"
		sawSHM0 := false
		fh.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			if name == "nvidia-smi" {
				joined := strings.Join(args, " ")
				switch {
				case strings.Contains(joined, "-ghm"):
					return sys.ExecResult{Stdout: "vGPU Heterogeneous Mode : " + hetState + "\n"}, nil
				case strings.Contains(joined, "-shm 0"):
					for _, vf := range vfs3 {
						if cur := readVFCurrentType(fh, mustParseBDF(t, vf)); cur != 0 {
							return sys.ExecResult{ExitCode: 1, Stderr: "NV_ERR_IN_USE"}, nil
						}
					}
					sawSHM0 = true
					hetState = "Disabled"
					return sys.ExecResult{}, nil
				}
			}
			return sys.ExecResult{}, nil
		}
		cfg := config.Default()
		cfg.BDFs = []devices.BDF{adaBDF}
		cfg.VFs = 3
		cfg.TypePerCard[adaBDF] = 944 // uniform equal-size mode (vf_types cleared)
		var out bytes.Buffer
		if err := configureCardsVFs(context.Background(), fh, cfg, []CardInfo{InspectCard(fh, adaBDF)}, fastOpts(&out)); err != nil {
			t.Fatalf("-shm 0 reset failed: %v\nlog:\n%s", err, out.String())
		}
		if !sawSHM0 || hetState != "Disabled" {
			t.Fatalf("expected -shm 0 transition to Disabled, sawSHM0=%v state=%q", sawSHM0, hetState)
		}
		for _, vf := range vfs3 {
			if cur := readVFCurrentType(fh, mustParseBDF(t, vf)); cur != 944 {
				t.Fatalf("%s: expected uniform type 944 after -shm 0 reset, got %d", vf, cur)
			}
		}

		// Case B: -shm 0 returning "Not Supported" is tolerated cleanly.
		fh2 := sys.NewFakeHost()
		addFakeCard(fh2, fakeCardSpec{bdf: "0000:03:00.0", deviceID: 0x2783, hasSRIOV: true, totalVFs: 3, numVFs: 3, driver: "nvidia"})
		addFakeVFs(fh2, "0000:03:00.0", vfs3, "nvidia", 0)
		fh2.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			if name == "nvidia-smi" {
				joined := strings.Join(args, " ")
				if strings.Contains(joined, "-ghm") {
					return sys.ExecResult{Stdout: "vGPU Heterogeneous Mode : Enabled\n"}, nil
				}
				if strings.Contains(joined, "-shm 0") {
					return sys.ExecResult{ExitCode: 1, Stderr: "Heterogeneous mode is Not Supported on this GPU"}, nil
				}
			}
			return sys.ExecResult{}, nil
		}
		if err := configureCardsVFs(context.Background(), fh2, cfg, []CardInfo{InspectCard(fh2, adaBDF)}, fastOpts(&out)); err != nil {
			t.Fatalf("-shm 0 Not Supported should be tolerated cleanly, got: %v", err)
		}

		// Case C: -shm 0 returning a real error (not "Not Supported") fails hard.
		fh3 := sys.NewFakeHost()
		addFakeCard(fh3, fakeCardSpec{bdf: "0000:03:00.0", deviceID: 0x2783, hasSRIOV: true, totalVFs: 3, numVFs: 3, driver: "nvidia"})
		addFakeVFs(fh3, "0000:03:00.0", vfs3, "nvidia", 0)
		fh3.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			if name == "nvidia-smi" {
				joined := strings.Join(args, " ")
				if strings.Contains(joined, "-ghm") {
					return sys.ExecResult{Stdout: "vGPU Heterogeneous Mode : Enabled\n"}, nil
				}
				if strings.Contains(joined, "-shm 0") {
					return sys.ExecResult{ExitCode: 1, Stderr: "NV_ERR_IN_USE"}, nil
				}
			}
			return sys.ExecResult{}, nil
		}
		err := configureCardsVFs(context.Background(), fh3, cfg, []CardInfo{InspectCard(fh3, adaBDF)}, fastOpts(&out))
		assertExitCode(t, err, ExitFail)
	})
}

const scaledBW16GXML = `<?xml version="1.0" encoding="utf-8"?>
<vgpuconfig>
  <vgpuType id="1519" name="NVIDIA RTX Pro 6000 Blackwell DC-3Q">
    <profileSize>0xc0000000</profileSize>
    <framebuffer>0xb8000000</framebuffer>
    <fbReservation>0x6000000</fbReservation>
    <gspHeapSize>0x2000000</gspHeapSize>
  </vgpuType>
  <vgpuType id="1521" name="NVIDIA RTX Pro 6000 Blackwell DC-4Q">
    <profileSize>0x100000000</profileSize>
    <framebuffer>0xf0000000</framebuffer>
    <fbReservation>0xe000000</fbReservation>
    <gspHeapSize>0x2000000</gspHeapSize>
  </vgpuType>
  <vgpuType id="1525" name="NVIDIA RTX Pro 6000 Blackwell DC-8Q">
    <profileSize>0x200000000</profileSize>
    <framebuffer>0x1e8000000</framebuffer>
    <fbReservation>0x14000000</fbReservation>
    <gspHeapSize>0x4000000</gspHeapSize>
  </vgpuType>
  <vgpuType id="1531" name="NVIDIA RTX Pro 6000 Blackwell DC-16Q">
    <profileSize>0x400000000</profileSize>
    <framebuffer>0x3d8000000</framebuffer>
    <fbReservation>0x20000000</fbReservation>
    <gspHeapSize>0x8000000</gspHeapSize>
  </vgpuType>
  <pgpu>
    <devId vendorId="0x10DE" deviceId="0x2BB5" subsystemVendorId="0x10DE" subsystemId="0x1010"/>
    <supportedVgpu vgpuId="1519"><maxVgpus>5</maxVgpus></supportedVgpu>
    <supportedVgpu vgpuId="1521"><maxVgpus>4</maxVgpus></supportedVgpu>
    <supportedVgpu vgpuId="1525"><maxVgpus>2</maxVgpus></supportedVgpu>
    <supportedVgpu vgpuId="1531"><maxVgpus>1</maxVgpus></supportedVgpu>
  </pgpu>
</vgpuconfig>
`

func TestStage43QueryHeterogeneousModeAndGB206Placement(t *testing.T) {
	bwBDF, _ := devices.ParsePF("0000:04:00.0")
	vfs2 := []string{"0000:04:00.2", "0000:04:00.3"}

	t.Run("nvidia_smi_q_runs_first_and_never_calls_ghm_when_present", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			qOut string
			want heterogeneousMode
		}{
			{
				name: "enabled_with_supported_and_unrelated_not_supported",
				qOut: "GPU 00000000:04:00.0\n" +
					"    ECC Mode                          : Not Supported\n" +
					"    Heterogeneous Time-Slice Sizes    : Supported\n" +
					"    vGPU Heterogeneous Mode           : Enabled\n",
				want: hetEnabled,
			},
			{
				name: "disabled_with_supported_and_unrelated_not_supported",
				qOut: "GPU 00000000:04:00.0\n" +
					"    Confidential Computing            : Not Supported\n" +
					"    Heterogeneous Time-Slice Sizes    : Supported\n" +
					"    vGPU Heterogeneous Mode           : Disabled\n",
				want: hetDisabled,
			},
			{
				name: "not_supported_overrides_disabled_or_na",
				qOut: "GPU 00000000:04:00.0\n" +
					"    vGPU Heterogeneous Mode           : Disabled\n" +
					"    Heterogeneous Time-Slice Sizes    : Not Supported\n",
				want: hetNotSupported,
			},
			{
				name: "na_mode_means_not_supported",
				qOut: "GPU 00000000:04:00.0\n" +
					"    vGPU Heterogeneous Mode           : N/A\n",
				want: hetNotSupported,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				fh := sys.NewFakeHost()
				fh.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
					if name == "nvidia-smi" {
						joined := strings.Join(args, " ")
						if strings.Contains(joined, "-ghm") {
							t.Fatalf("must NOT invoke -ghm when nvidia-smi -q already resolved heterogeneous mode")
						}
						if strings.Contains(joined, "-q") {
							return sys.ExecResult{Stdout: tc.qOut}, nil
						}
					}
					return sys.ExecResult{ExitCode: 1}, nil
				}
				if got := queryHeterogeneousMode(context.Background(), fh, bwBDF); got != tc.want {
					t.Fatalf("queryHeterogeneousMode = %s, want %s", got, tc.want)
				}
			})
		}
	})

	t.Run("r620_non_mig_ghm_message_ignored_cleanly_when_q_lacks_fields", func(t *testing.T) {
		fh := sys.NewFakeHost()
		fh.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			if name == "nvidia-smi" {
				joined := strings.Join(args, " ")
				if strings.Contains(joined, "-q") {
					// Unrelated "Not Supported" fields must NOT trigger false hetNotSupported!
					return sys.ExecResult{Stdout: "GPU 00000000:04:00.0\n    ECC Mode : Not Supported\n"}, nil
				}
				if strings.Contains(joined, "-ghm") {
					return sys.ExecResult{Stdout: "No MIG-supported devices found.\n"}, nil
				}
			}
			return sys.ExecResult{}, nil
		}
		if got := queryHeterogeneousMode(context.Background(), fh, bwBDF); got != hetUnknown {
			t.Fatalf("expected hetUnknown when -q lacks fields and -ghm prints No MIG-supported devices, got %s", got)
		}
	})

	t.Run("end_to_end_gb206_16g_8q_4q_uses_q_over_broken_ghm_and_writes_pid_0_and_12", func(t *testing.T) {
		fh := sys.NewFakeHost()
		addFakeCard(fh, fakeCardSpec{bdf: "0000:04:00.0", deviceID: 0x2d04, hasSRIOV: true, totalVFs: 2, numVFs: 2, driver: "nvidia"})
		addFakeVFs(fh, "0000:04:00.0", vfs2, "nvidia", 0)
		for _, vf := range vfs2 {
			real, err := fh.Realpath("/sys/bus/pci/devices/" + vf)
			if err != nil {
				t.Fatalf("realpath %s: %v", vf, err)
			}
			fh.AddFile(filepath.Join(real, "nvidia", "placement_id"), "65535\n")
		}
		fh.AddFile(config.TypeTableXMLPath, scaledBW16GXML)

		hetState := "Disabled"
		fh.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			if name == "nvidia-smi" {
				joined := strings.Join(args, " ")
				switch {
				case strings.Contains(joined, "--query-gpu=pci.bus_id,memory.total"):
					return sys.ExecResult{Stdout: "00000000:04:00.0, 16303\n"}, nil
				case strings.Contains(joined, "-ghm"):
					// Simulate R620 non-MIG GPU behavior where -ghm fails to report heterogeneous mode!
					return sys.ExecResult{Stdout: "No MIG-supported devices found.\n"}, nil
				case strings.Contains(joined, "-q"):
					return sys.ExecResult{Stdout: "GPU 00000000:04:00.0\n    Heterogeneous Time-Slice Sizes : Supported\n    vGPU Heterogeneous Mode : " + hetState + "\n"}, nil
				case strings.Contains(joined, "-shm 1"):
					hetState = "Enabled"
					return sys.ExecResult{}, nil
				case strings.Contains(joined, "-ss"):
					return sys.ExecResult{Stdout: "Scheduler Policy : Best Effort\n"}, nil
				}
			}
			return sys.ExecResult{}, nil
		}

		cfg := config.Default()
		cfg.BDFs = []devices.BDF{bwBDF}
		cfg.VFs = 2
		cfg.VFTypesPerCard[bwBDF] = []int{1525, 1521} // DC-8Q + DC-4Q

		var out bytes.Buffer
		if err := configureCardsVFs(context.Background(), fh, cfg, []CardInfo{InspectCard(fh, bwBDF)}, fastOpts(&out)); err != nil {
			t.Fatalf("16G GB206 8Q+4Q configureCardsVFs failed: %v\nlog:\n%s", err, out.String())
		}

		// Verify 8Q@0 and 4Q@12 (NOT 4Q@8!) written with no trailing newline.
		wantPIDs := map[string]string{
			"0000:04:00.2": "0",
			"0000:04:00.3": "12",
		}
		for vf, want := range wantPIDs {
			raw, err := fh.ReadFile("/sys/bus/pci/devices/" + vf + "/nvidia/placement_id")
			if err != nil {
				t.Fatalf("%s: read placement_id: %v", vf, err)
			}
			if string(raw) != want {
				t.Fatalf("%s: placement_id = %q, want %q", vf, string(raw), want)
			}
		}
	})
}

func mustParseBDF(t *testing.T, s string) devices.BDF {
	t.Helper()
	b, err := devices.ParseBDF(s)
	if err != nil {
		t.Fatalf("ParseBDF(%q): %v", s, err)
	}
	return b
}

func TestAdaAmpereTensorFP32Rate(t *testing.T) {
	adaBDF, _ := devices.ParsePF("0000:03:00.0")
	ampBDF, _ := devices.ParsePF("0000:01:00.0")

	t.Run("open_half_rate_writes_ss0_ss1_and_verifies_readback", func(t *testing.T) {
		fh := sys.NewFakeHost()
		addFakeCard(fh, fakeCardSpec{
			bdf: "0000:03:00.0", deviceID: 0x2783, hasSRIOV: false, ariCapable: true,
		})
		mockPCI := newMockPCIAccessor()
		cfgBytes := make([]byte, 0x1000)
		binary.LittleEndian.PutUint16(cfgBytes[0x04:0x06], pciCommandMemory)
		mockPCI.initCard(adaBDF, cfgBytes, map[uint32]uint32{
			booter.RegPMCBoot42:    0x194000a1,
			booter.PLMSriovARI:     booter.PLMOpen,
			booter.PLMVFBAR1:       booter.PLMOpen,
			booter.PLMFeatOvr:      booter.PLMOpen,
			booter.RegFeatReadout1: 0x01111111, // half-rate
			booter.RegHideLatch:    booter.ValHideARI,
			booter.RegVFBAR1Size:   0x02100002,
		})
		// Simulate hardware updating RegFeatReadout1 to 0 once both SS0 & SS1 are programmed.
		mockPCI.onBAR0Write = func(_ devices.BDF, _, _ uint32, regs map[uint32]uint32) {
			if regs[booter.RegSpeedSelect0] == booter.ValSpeedSelect0Full &&
				regs[booter.RegSpeedSelect1] == booter.ValSpeedSelect1Full {
				regs[booter.RegFeatReadout1] = 0x00000000
			}
		}
		withMockPCIAccessor(t, mockPCI)

		cfg := config.Default()
		cfg.BDFs = []devices.BDF{adaBDF}
		cfg.TensorFP32 = true

		cards := []CardInfo{InspectCard(fh, adaBDF)}
		var out bytes.Buffer
		rescan, _, err := armCardsPreLoad(fh, cfg, cards, fastOpts(&out))
		if err != nil {
			t.Fatalf("armCardsPreLoad failed: %v\nlog:\n%s", err, out.String())
		}
		if !rescan[adaBDF] {
			t.Fatalf("expected rescan=true when ARI/VF-ReBAR also ran")
		}
		if got := mockPCI.bar0[adaBDF][booter.RegSpeedSelect0]; got != booter.ValSpeedSelect0Full {
			t.Fatalf("SS0 0x0082381c = 0x%08x, want 0x%08x", got, booter.ValSpeedSelect0Full)
		}
		if got := mockPCI.bar0[adaBDF][booter.RegSpeedSelect1]; got != booter.ValSpeedSelect1Full {
			t.Fatalf("SS1 0x00823820 = 0x%08x, want 0x%08x", got, booter.ValSpeedSelect1Full)
		}
		if !strings.Contains(out.String(), "full-rate verified") {
			t.Fatalf("expected full-rate verified log, got:\n%s", out.String())
		}

		// Also verify TensorFP32-only (ARI=off, VFBAR1=off) still triggers on Ampere and needs NO rescan.
		fhAmp := sys.NewFakeHost()
		addFakeCard(fhAmp, fakeCardSpec{
			bdf: "0000:01:00.0", deviceID: 0x2204, hasSRIOV: false, ariCapable: true,
		})
		mockAmp := newMockPCIAccessor()
		mockAmp.initCard(ampBDF, cfgBytes, map[uint32]uint32{
			booter.RegPMCBoot42:    0x172000a1,
			booter.PLMFeatOvr:      booter.PLMOpen,
			booter.RegFeatReadout1: 0x01111111,
		})
		mockAmp.onBAR0Write = mockPCI.onBAR0Write
		withMockPCIAccessor(t, mockAmp)

		cfgOnly := config.Default()
		cfgOnly.BDFs = []devices.BDF{ampBDF}
		cfgOnly.ARI = false
		cfgOnly.VFBAR1 = config.VFBAR1Off
		cfgOnly.TensorFP32 = true

		out.Reset()
		rescanAmp, _, err := armCardsPreLoad(fhAmp, cfgOnly, []CardInfo{InspectCard(fhAmp, ampBDF)}, fastOpts(&out))
		if err != nil {
			t.Fatalf("Ampere TensorFP32-only armCardsPreLoad failed: %v", err)
		}
		if rescanAmp[ampBDF] {
			t.Fatalf("TensorFP32-only must not require an extra PCI rescan")
		}
		if got := mockAmp.bar0[ampBDF][booter.RegSpeedSelect0]; got != booter.ValSpeedSelect0Full {
			t.Fatalf("Ampere SS0 = 0x%08x, want 0x%08x", got, booter.ValSpeedSelect0Full)
		}
		if got := mockAmp.bar0[ampBDF][booter.RegSpeedSelect1]; got != booter.ValSpeedSelect1Full {
			t.Fatalf("Ampere SS1 = 0x%08x, want 0x%08x", got, booter.ValSpeedSelect1Full)
		}
	})

	t.Run("already_full_rate_idempotent_zero_redundant_writes", func(t *testing.T) {
		fh := sys.NewFakeHost()
		addFakeCard(fh, fakeCardSpec{
			bdf: "0000:03:00.0", deviceID: 0x2783, hasSRIOV: false, ariCapable: true,
		})
		mockPCI := newMockPCIAccessor()
		cfgBytes := make([]byte, 0x1000)
		binary.LittleEndian.PutUint16(cfgBytes[0x04:0x06], pciCommandMemory)
		mockPCI.initCard(adaBDF, cfgBytes, map[uint32]uint32{
			booter.RegPMCBoot42:    0x194000a1,
			booter.PLMFeatOvr:      booter.PLMOpen,
			booter.RegFeatReadout1: 0x00000000, // already full rate
		})
		withMockPCIAccessor(t, mockPCI)

		cfg := config.Default()
		cfg.BDFs = []devices.BDF{adaBDF}
		cfg.ARI = false
		cfg.VFBAR1 = config.VFBAR1Off
		cfg.TensorFP32 = true

		var out bytes.Buffer
		rescan, _, err := armCardsPreLoad(fh, cfg, []CardInfo{InspectCard(fh, adaBDF)}, fastOpts(&out))
		if err != nil {
			t.Fatalf("armCardsPreLoad failed: %v", err)
		}
		if rescan[adaBDF] {
			t.Fatalf("expected rescan=false on idempotent TensorFP32 skip")
		}
		for _, op := range mockPCI.bar0Ops {
			if strings.HasPrefix(op, "W:") {
				t.Fatalf("expected zero redundant BAR0 writes when already full-rate, got %v", mockPCI.bar0Ops)
			}
		}
		if !strings.Contains(out.String(), "already at full rate") {
			t.Fatalf("expected idempotent fast-skip log, got:\n%s", out.String())
		}
	})

	t.Run("locked_feat_ovr_plm_warns_non_fatal_and_ari_vfbar1_succeed", func(t *testing.T) {
		fh := sys.NewFakeHost()
		addFakeCard(fh, fakeCardSpec{
			bdf: "0000:03:00.0", deviceID: 0x2783, hasSRIOV: false, ariCapable: true,
		})
		mockPCI := newMockPCIAccessor()
		cfgBytes := make([]byte, 0x1000)
		binary.LittleEndian.PutUint16(cfgBytes[0x04:0x06], pciCommandMemory)
		mockPCI.initCard(adaBDF, cfgBytes, map[uint32]uint32{
			booter.RegPMCBoot42:  0x194000a1,
			booter.PLMSriovARI:   booter.PLMOpen,
			booter.PLMVFBAR1:     booter.PLMOpen,
			booter.PLMFeatOvr:    0xffffff8f, // locked
			booter.RegHideLatch:  booter.ValHideARI,
			booter.RegVFBAR1Size: 0x02100002,
		})
		withMockPCIAccessor(t, mockPCI)

		cfg := config.Default()
		cfg.BDFs = []devices.BDF{adaBDF}
		cfg.VFs = 8
		cfg.TensorFP32 = true

		cards := []CardInfo{InspectCard(fh, adaBDF)}
		var out bytes.Buffer
		rescan, _, err := armCardsPreLoad(fh, cfg, cards, fastOpts(&out))
		if err != nil {
			t.Fatalf("locked PLMFeatOvr must be non-fatal, got err: %v", err)
		}
		if !rescan[adaBDF] || !cards[0].ARIActive {
			t.Fatalf("ARI/VF-ReBAR must still succeed when PLMFeatOvr is locked: rescan=%v card=%+v", rescan, cards[0])
		}
		if got := mockPCI.bar0[adaBDF][booter.RegHideLatch]; got != booter.ValEnableARI {
			t.Fatalf("ARI latch = 0x%08x, want 0x%08x", got, booter.ValEnableARI)
		}
		wantBar1, _ := booter.VFBAR1RegValue(4096)
		if got := mockPCI.bar0[adaBDF][booter.RegVFBAR1Size]; got != wantBar1 {
			t.Fatalf("VF BAR1 = 0x%08x, want 0x%08x", got, wantBar1)
		}
		for _, op := range mockPCI.bar0Ops {
			if strings.Contains(op, "0x82381c") || strings.Contains(op, "0x823820") {
				t.Fatalf("must not write SS0/SS1 when PLMFeatOvr is locked, ops=%v", mockPCI.bar0Ops)
			}
		}
		if !strings.Contains(out.String(), "0x823804") {
			t.Fatalf("expected non-fatal warning referencing 0x823804, got:\n%s", out.String())
		}
	})

	t.Run("pri_fault_on_feat_ovr_plm_returns_exit_fail_with_zero_writes", func(t *testing.T) {
		fh := sys.NewFakeHost()
		addFakeCard(fh, fakeCardSpec{
			bdf: "0000:03:00.0", deviceID: 0x2783, hasSRIOV: false, ariCapable: true,
		})
		mockPCI := newMockPCIAccessor()
		cfgBytes := make([]byte, 0x1000)
		binary.LittleEndian.PutUint16(cfgBytes[0x04:0x06], pciCommandMemory)
		mockPCI.initCard(adaBDF, cfgBytes, map[uint32]uint32{
			booter.RegPMCBoot42:  0x194000a1,
			booter.PLMSriovARI:   booter.PLMOpen,
			booter.PLMVFBAR1:     booter.PLMOpen,
			booter.PLMFeatOvr:    0xbadf5040, // PRI fault
			booter.RegHideLatch:  booter.ValHideARI,
			booter.RegVFBAR1Size: 0x02100002,
		})
		withMockPCIAccessor(t, mockPCI)

		cfg := config.Default()
		cfg.BDFs = []devices.BDF{adaBDF}
		cfg.TensorFP32 = true

		var out bytes.Buffer
		_, _, err := armCardsPreLoad(fh, cfg, []CardInfo{InspectCard(fh, adaBDF)}, fastOpts(&out))
		assertExitCode(t, err, ExitFail)
		if !strings.Contains(err.Error(), "PRI fault") || !strings.Contains(err.Error(), "0x823804") {
			t.Fatalf("expected PRI fault error naming 0x823804, got: %v", err)
		}
		for _, op := range mockPCI.bar0Ops {
			if strings.HasPrefix(op, "W:") {
				t.Fatalf("must perform zero BAR0 writes on PLMFeatOvr PRI fault, got %v", mockPCI.bar0Ops)
			}
		}
	})

	t.Run("tensor_fp32_false_zero_reads_or_writes_of_tensor_regs", func(t *testing.T) {
		fh := sys.NewFakeHost()
		addFakeCard(fh, fakeCardSpec{
			bdf: "0000:03:00.0", deviceID: 0x2783, hasSRIOV: false, ariCapable: true,
		})
		mockPCI := newMockPCIAccessor()
		cfgBytes := make([]byte, 0x1000)
		binary.LittleEndian.PutUint16(cfgBytes[0x04:0x06], pciCommandMemory)
		mockPCI.initCard(adaBDF, cfgBytes, map[uint32]uint32{
			booter.RegPMCBoot42:    0x194000a1,
			booter.PLMSriovARI:     booter.PLMOpen,
			booter.PLMVFBAR1:       booter.PLMOpen,
			booter.PLMFeatOvr:      booter.PLMOpen,
			booter.RegFeatReadout1: 0x01111111,
			booter.RegHideLatch:    booter.ValHideARI,
			booter.RegVFBAR1Size:   0x02100002,
		})
		withMockPCIAccessor(t, mockPCI)

		cfg := config.Default()
		cfg.BDFs = []devices.BDF{adaBDF}
		cfg.TensorFP32 = false

		var out bytes.Buffer
		rescan, _, err := armCardsPreLoad(fh, cfg, []CardInfo{InspectCard(fh, adaBDF)}, fastOpts(&out))
		if err != nil {
			t.Fatalf("armCardsPreLoad(TensorFP32=false) failed: %v", err)
		}
		if !rescan[adaBDF] {
			t.Fatalf("expected rescan=true for ARI/VF-ReBAR")
		}
		for _, op := range mockPCI.bar0Ops {
			for _, forbidden := range []string{"0x823804", "0x823818", "0x82381c", "0x823820"} {
				if strings.Contains(op, forbidden) {
					t.Fatalf("TensorFP32=false must not read or write %s, got ops=%v", forbidden, mockPCI.bar0Ops)
				}
			}
		}
	})
}

func TestColdBootTwoServiceHiddenSpliceNoSpuriousReload(t *testing.T) {
	adaBDF, _ := devices.ParsePF("0000:03:00.0")
	bwBDF, _ := devices.ParsePF("0000:04:00.0")

	// Build a 4 KiB PCI config space containing a livepatch-spliced SR-IOV
	// extended capability at 0xbcc linked from 0x100 (as geforce_sriov does on
	// Ada/Ampere hidden-cap PFs loaded via bdfs=).
	makeSplicedAdaConfig := func(totalVFs uint16) []byte {
		cfg := make([]byte, 0x1000)
		// Dummy ext cap at 0x100 (ID=0x0001 AER, version 1, next=0xbcc).
		binary.LittleEndian.PutUint32(cfg[0x100:0x104], (uint32(0xbcc)<<20)|(1<<16)|0x0001)
		// Spliced SR-IOV cap at 0xbcc (ID=0x0010, version 1, next=0).
		binary.LittleEndian.PutUint32(cfg[0xbcc:0xbd0], (1<<16)|uint32(devices.ExtCapIDSRIOV))
		binary.LittleEndian.PutUint16(cfg[0xbcc+0x0e:0xbcc+0x10], totalVFs)
		return cfg
	}

	seedTwoServiceColdBoot := func(fh *sys.FakeHost) {
		addFakeCard(fh, fakeCardSpec{
			bdf: "0000:03:00.0", deviceID: 0x2783, hasSRIOV: false, numVFs: 0, ariCapable: true,
		})
		addFakeCard(fh, fakeCardSpec{
			bdf: "0000:04:00.0", deviceID: 0x2d04, hasSRIOV: true, totalVFs: 1, numVFs: 0, hwTotalVFs: 1, ariCapable: true,
		})
		// Replace Ada's sysfs config with the geforce_sriov-spliced 0xbcc SR-IOV chain.
		adaReal, _ := fh.Realpath("/sys/bus/pci/devices/0000:03:00.0")
		fh.AddFileBytes(filepath.Join(adaReal, "config"), makeSplicedAdaConfig(4), 0o644)

		// Simulate geforce-sriov-livepatch.service having loaded geforce_sriov.
		fh.AddFile("/sys/module/geforce_sriov/refcnt", "0\n")
		fh.AddFile("/sys/module/geforce_sriov/parameters/bdfs", "0000:03:00.0\n")
		fh.AddFile("/sys/module/geforce_sriov/parameters/vfs", "4\n")
		fh.AddFile("/sys/module/geforce_sriov/parameters/vfcount_bdfs", "0000:04:00.0\n")
		fh.AddFile("/sys/module/geforce_sriov/parameters/vfcount_vfs", "4\n")
		fh.AddFile("/sys/module/geforce_sriov/parameters/blackwell_bdfs", "\n")
		fh.AddFile("/sys/module/geforce_sriov/parameters/blackwell_vfs", "0\n")
		fh.AddFile("/sys/module/geforce_sriov/parameters/ari", "Y\n")
		fh.AddFile("/sys/module/geforce_sriov/parameters/msix", "Y\n")
		fh.AddFile("/sys/module/geforce_sriov/parameters/pf_vfs", "\n")
		fh.AddFile("/sys/module/geforce_sriov/parameters/hw_totalvfs", "0000:03:00.0=1,0000:04:00.0=1\n")
	}

	t.Run("legacy_hidden_splice_keeps_bdfs_and_skips_spurious_reload", func(t *testing.T) {
		fh := sys.NewFakeHost()
		seedTwoServiceColdBoot(fh)
		wireStandardExecHandler(fh, nil)

		cAda := InspectCard(fh, adaBDF)
		cBW := InspectCard(fh, bwBDF)

		if !cAda.LegacyHiddenSplice {
			t.Fatalf("expected Ada LegacyHiddenSplice=true, got false")
		}
		if cAda.HWTotalVFs != 1 {
			t.Fatalf("expected Ada HWTotalVFs=1 preserved for reporting, got %d", cAda.HWTotalVFs)
		}
		if got := cAda.CardCaps().ChainTotalVFs; got != 0 {
			t.Fatalf("expected Ada CardCaps().ChainTotalVFs=0 under legacy hidden splice, got %d", got)
		}
		if cBW.LegacyHiddenSplice {
			t.Fatalf("expected Blackwell LegacyHiddenSplice=false, got true")
		}
		if cBW.HWTotalVFs != 1 || cBW.CardCaps().ChainTotalVFs != 1 {
			t.Fatalf("expected Blackwell HWTotalVFs=1 and ChainTotalVFs=1, got hw=%d chain=%d",
				cBW.HWTotalVFs, cBW.CardCaps().ChainTotalVFs)
		}

		cfg := config.Default()
		cfg.BDFs = []devices.BDF{adaBDF, bwBDF}
		cfg.VFs = 4
		cfg.ARI = true
		cfg.MSIX = true

		cards := []CardInfo{cAda, cBW}
		lp := PlanLivepatch(cfg, cards)
		if !reflect.DeepEqual(lp.BDFs, []devices.BDF{adaBDF}) {
			t.Fatalf("PlanLivepatch BDFs = %v, want [%s]", lp.BDFs, adaBDF)
		}
		if lp.VFs != 4 {
			t.Fatalf("PlanLivepatch VFs = %d, want 4", lp.VFs)
		}
		if !reflect.DeepEqual(lp.BlackwellBDFs, []devices.BDF{bwBDF}) {
			t.Fatalf("PlanLivepatch BlackwellBDFs = %v, want [%s]", lp.BlackwellBDFs, bwBDF)
		}
		if lp.BlackwellVFs != 4 {
			t.Fatalf("PlanLivepatch BlackwellVFs = %d, want 4", lp.BlackwellVFs)
		}

		if ok, diff := VerifyLivepatchParams(fh, lp); !ok {
			t.Fatalf("VerifyLivepatchParams failed on matching cold-boot livepatch: %s", diff)
		}

		var out bytes.Buffer
		reloaded, err := ensureLivepatch(context.Background(), fh, cards, lp, fastOpts(&out))
		if err != nil {
			t.Fatalf("ensureLivepatch returned unexpected error: %v\nlog:\n%s", err, out.String())
		}
		if reloaded {
			t.Fatalf("expected reloaded=false on matching cold-boot livepatch, log:\n%s", out.String())
		}
		for _, call := range fh.Calls {
			if call.Name == "modprobe" && len(call.Args) > 0 && call.Args[0] == "-r" {
				t.Fatalf("must perform ZERO modprobe -r on matching cold-boot hidden splice, calls=%+v", fh.Calls)
			}
		}
		if len(fh.Calls) != 0 {
			t.Fatalf("expected zero external commands when livepatch already matches, calls=%+v", fh.Calls)
		}
	})

	t.Run("ari_active_ada_transitions_cleanly_to_vfcount_bdfs", func(t *testing.T) {
		fh := sys.NewFakeHost()
		seedTwoServiceColdBoot(fh)

		cAda := InspectCard(fh, adaBDF)
		cBW := InspectCard(fh, bwBDF)
		// Simulate armCardsPreLoad enabling ARI on Ada while geforce_sriov was
		// previously loaded with bdfs=0000:03:00.0.
		cAda.ARIActive = true

		if got := cAda.CardCaps().ChainTotalVFs; got != 1 {
			t.Fatalf("expected ARI-enabled Ada CardCaps().ChainTotalVFs=1, got %d", got)
		}

		cfg := config.Default()
		cfg.BDFs = []devices.BDF{adaBDF, bwBDF}
		cfg.VFs = 4
		cfg.ARI = true
		cfg.MSIX = true

		lp := PlanLivepatch(cfg, []CardInfo{cAda, cBW})
		if len(lp.BDFs) != 0 {
			t.Fatalf("ARI-enabled Ada must leave bdfs= empty, got %v", lp.BDFs)
		}
		wantVFCount := []devices.BDF{adaBDF, bwBDF}
		if !reflect.DeepEqual(lp.BlackwellBDFs, wantVFCount) {
			t.Fatalf("ARI-enabled Ada must route into vfcount_bdfs=%v, got %v", wantVFCount, lp.BlackwellBDFs)
		}
		if lp.BlackwellVFs != 4 {
			t.Fatalf("expected vfcount_vfs=4, got %d", lp.BlackwellVFs)
		}
		if mp := lp.CardPlans[adaBDF]; mp.UseLivepatch || !mp.UseVFCount {
			t.Fatalf("unexpected MechPlan for ARI-enabled Ada: %+v", mp)
		}
	})
}

type mockPLMBooterPreparer struct {
	info booter.GspImageInfo
	err  error
}

func (m mockPLMBooterPreparer) Prepare(_ sys.Host, _ booter.ChipFamily, _ string) (booter.GspImageInfo, error) {
	return m.info, m.err
}

func withMockPLMBooterPreparer(t *testing.T, prep plmBooterPreparer) {
	t.Helper()
	prev := defaultPLMBooterPreparer
	defaultPLMBooterPreparer = prep
	t.Cleanup(func() { defaultPLMBooterPreparer = prev })
}

func TestPLMHelperExecutionAndTensorState(t *testing.T) {
	adaBDF, _ := devices.ParsePF("0000:03:00.0")

	t.Run("locked_plms_unloads_geforce_sriov_runs_and_unloads_plm_helper_arms_ari_and_tensor_active", func(t *testing.T) {
		fh := sys.NewFakeHost()
		addFakeCard(fh, fakeCardSpec{
			bdf: "0000:03:00.0", deviceID: 0x2783, hasSRIOV: false, numVFs: 0, ariCapable: true,
		})
		// Simulate geforce_sriov currently loaded (0 active VFs) from early livepatch service.
		fh.AddFile("/sys/module/geforce_sriov/refcnt", "0\n")

		mockPCI := newMockPCIAccessor()
		cfgBytes := make([]byte, 0x1000)
		binary.LittleEndian.PutUint16(cfgBytes[0x04:0x06], pciCommandMemory)
		binary.LittleEndian.PutUint32(cfgBytes[0x41c:0x420], 0x20000005)
		mockPCI.initCard(adaBDF, cfgBytes, map[uint32]uint32{
			booter.RegPMCBoot42:    0x194000a1,
			booter.PLMSriovARI:     booter.PLMColdLocked,
			booter.PLMVFBAR1:       booter.PLMColdLocked,
			booter.PLMFeatOvr:      0xffffff8f,
			booter.RegFeatReadout1: 0x00410080, // cold half-rate
			booter.RegHideLatch:    booter.ValHideARI,
			booter.RegVFBAR1Size:   0x02100002,
		})
		mockPCI.onBAR0Write = func(_ devices.BDF, _, _ uint32, regs map[uint32]uint32) {
			if regs[booter.RegSpeedSelect0] == booter.ValSpeedSelect0Full &&
				regs[booter.RegSpeedSelect1] == booter.ValSpeedSelect1Full {
				regs[booter.RegFeatReadout1] = 0x00000000
			}
		}
		withMockPCIAccessor(t, mockPCI)
		withMockPLMBooterPreparer(t, mockPLMBooterPreparer{
			info: booter.GspImageInfo{
				Path:   "/lib/firmware/geforce-sriov/booter/gsp_ga10x.bin",
				Source: "/lib/firmware/nvidia/620.70.04/gsp_ga10x.bin",
				Size:   18262168,
				Staged: true,
			},
		})

		var seq []string
		fh.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			cmd := name + " " + strings.Join(args, " ")
			seq = append(seq, cmd)
			switch {
			case name == "modinfo" && len(args) == 1 && args[0] == "geforce_sriov_plm":
				return sys.ExecResult{Stdout: "filename: /lib/modules/test/updates/dkms/geforce_sriov_plm.ko\n"}, nil
			case name == "modprobe" && reflect.DeepEqual(args, []string{"-r", "geforce_sriov"}):
				_ = fh.Remove("/sys/module/geforce_sriov/refcnt")
				delete(fh.Dirs, "/sys/module/geforce_sriov")
				return sys.ExecResult{}, nil
			case name == "modprobe" && len(args) >= 1 && args[0] == "geforce_sriov_plm":
				// Simulate SEC2 Booter opening all 3 requested PLMs in BAR0!
				mockPCI.bar0[adaBDF][booter.PLMSriovARI] = booter.PLMOpen
				mockPCI.bar0[adaBDF][booter.PLMVFBAR1] = booter.PLMOpen
				mockPCI.bar0[adaBDF][booter.PLMFeatOvr] = booter.PLMOpen
				return sys.ExecResult{}, nil
			case name == "modprobe" && reflect.DeepEqual(args, []string{"-r", "geforce_sriov_plm"}):
				return sys.ExecResult{}, nil
			}
			return sys.ExecResult{ExitCode: 1}, nil
		}

		cfg := config.Default()
		cfg.BDFs = []devices.BDF{adaBDF}
		cfg.VFs = 8
		cfg.ARI = true
		cfg.MSIX = true
		cfg.TensorFP32 = true

		cards := []CardInfo{InspectCard(fh, adaBDF)}
		var out bytes.Buffer
		rescan, _, err := armCardsPreLoad(fh, cfg, cards, fastOpts(&out))
		if err != nil {
			t.Fatalf("armCardsPreLoad failed: %v\nlog:\n%s", err, out.String())
		}
		if !rescan[adaBDF] || !cards[0].ARIActive {
			t.Fatalf("expected ARIActive=true and rescan=true, got card=%+v rescan=%v\nlog:\n%s", cards[0], rescan, out.String())
		}

		wantSeq := []string{
			"modinfo geforce_sriov_plm",
			"modprobe -r geforce_sriov",
			"modprobe geforce_sriov_plm targets=0000:03:00.0 tensor_fp32=1",
			"modprobe -r geforce_sriov_plm",
		}
		if !reflect.DeepEqual(seq, wantSeq) {
			t.Fatalf("command sequence = %v, want %v", seq, wantSeq)
		}

		// Verify L0 ARI + VF ReBAR + Tensor SS0/SS1 all applied.
		if got := mockPCI.bar0[adaBDF][booter.RegHideLatch]; got != booter.ValEnableARI {
			t.Fatalf("0x08871C = 0x%08x, want 0x%08x", got, booter.ValEnableARI)
		}
		wantBAR1, _ := booter.VFBAR1RegValue(4096)
		if got := mockPCI.bar0[adaBDF][booter.RegVFBAR1Size]; got != wantBAR1 {
			t.Fatalf("0x088CE0 = 0x%08x, want 0x%08x", got, wantBAR1)
		}
		if got := mockPCI.bar0[adaBDF][booter.RegSpeedSelect0]; got != booter.ValSpeedSelect0Full {
			t.Fatalf("SS0 = 0x%08x, want 0x%08x", got, booter.ValSpeedSelect0Full)
		}
		if got := mockPCI.bar0[adaBDF][booter.RegSpeedSelect1]; got != booter.ValSpeedSelect1Full {
			t.Fatalf("SS1 = 0x%08x, want 0x%08x", got, booter.ValSpeedSelect1Full)
		}

		// Verify /run/geforce-sriov/tensor-fp32.state recorded active.
		rawState, err := fh.ReadFile(TensorFP32StatePath)
		if err != nil {
			t.Fatalf("read %s: %v", TensorFP32StatePath, err)
		}
		if got := string(rawState); got != "0000:03:00.0=active\n" {
			t.Fatalf("%s = %q, want %q", TensorFP32StatePath, got, "0000:03:00.0=active\n")
		}
	})

	t.Run("plm_helper_missing_falls_back_gracefully_and_records_skipped", func(t *testing.T) {
		fh := sys.NewFakeHost()
		addFakeCard(fh, fakeCardSpec{
			bdf: "0000:03:00.0", deviceID: 0x2783, hasSRIOV: false, numVFs: 0, ariCapable: true,
		})
		mockPCI := newMockPCIAccessor()
		mockPCI.initCard(adaBDF, make([]byte, 0x1000), map[uint32]uint32{
			booter.RegPMCBoot42:    0x194000a1,
			booter.PLMSriovARI:     booter.PLMColdLocked,
			booter.PLMVFBAR1:       booter.PLMColdLocked,
			booter.PLMFeatOvr:      0xffffff8f,
			booter.RegFeatReadout1: 0x00410080,
			booter.RegHideLatch:    booter.ValHideARI,
		})
		withMockPCIAccessor(t, mockPCI)
		withMockPLMBooterPreparer(t, mockPLMBooterPreparer{})

		fh.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			if name == "modinfo" && len(args) == 1 && args[0] == "geforce_sriov_plm" {
				return sys.ExecResult{ExitCode: 1, Stderr: "modinfo: ERROR: Module geforce_sriov_plm not found.\n"}, nil
			}
			t.Fatalf("unexpected command when modinfo failed: %s %v", name, args)
			return sys.ExecResult{}, nil
		}

		cfg := config.Default()
		cfg.BDFs = []devices.BDF{adaBDF}
		cfg.VFs = 8
		cfg.TensorFP32 = true

		cards := []CardInfo{InspectCard(fh, adaBDF)}
		var out bytes.Buffer
		rescan, _, err := armCardsPreLoad(fh, cfg, cards, fastOpts(&out))
		if err != nil {
			t.Fatalf("missing geforce_sriov_plm must degrade gracefully, got err: %v", err)
		}
		if rescan[adaBDF] || cards[0].ARIActive {
			t.Fatalf("expected fallback with ARIActive=false, rescan=false; got card=%+v rescan=%v", cards[0], rescan)
		}
		if !strings.Contains(out.String(), "falling back to legacy 4-VF mode") {
			t.Fatalf("expected fallback warning, got:\n%s", out.String())
		}
		st := ReadTensorFP32State(fh)
		if got := st[adaBDF]; got != "skipped:plm-helper-missing" {
			t.Fatalf("tensor-fp32.state[%s] = %q, want %q", adaBDF, got, "skipped:plm-helper-missing")
		}
	})

	t.Run("plm_helper_modprobe_failure_always_runs_modprobe_r_and_falls_back", func(t *testing.T) {
		fh := sys.NewFakeHost()
		addFakeCard(fh, fakeCardSpec{
			bdf: "0000:03:00.0", deviceID: 0x2783, hasSRIOV: false, numVFs: 0, ariCapable: true,
		})
		mockPCI := newMockPCIAccessor()
		mockPCI.initCard(adaBDF, make([]byte, 0x1000), map[uint32]uint32{
			booter.RegPMCBoot42:    0x194000a1,
			booter.PLMSriovARI:     booter.PLMColdLocked,
			booter.PLMVFBAR1:       booter.PLMColdLocked,
			booter.PLMFeatOvr:      0xffffff8f,
			booter.RegFeatReadout1: 0x00410080,
			booter.RegHideLatch:    booter.ValHideARI,
		})
		withMockPCIAccessor(t, mockPCI)
		withMockPLMBooterPreparer(t, mockPLMBooterPreparer{})

		var sawUnload bool
		fh.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			switch {
			case name == "modinfo":
				return sys.ExecResult{Stdout: "filename: ok\n"}, nil
			case name == "modprobe" && len(args) >= 1 && args[0] == "geforce_sriov_plm":
				return sys.ExecResult{ExitCode: 1, Stderr: "modprobe: ERROR: could not insert 'geforce_sriov_plm': Input/output error\n"}, nil
			case name == "modprobe" && reflect.DeepEqual(args, []string{"-r", "geforce_sriov_plm"}):
				sawUnload = true
				return sys.ExecResult{}, nil
			}
			return sys.ExecResult{}, nil
		}

		cfg := config.Default()
		cfg.BDFs = []devices.BDF{adaBDF}
		cfg.VFs = 8
		cfg.TensorFP32 = true

		cards := []CardInfo{InspectCard(fh, adaBDF)}
		var out bytes.Buffer
		rescan, _, err := armCardsPreLoad(fh, cfg, cards, fastOpts(&out))
		if err != nil {
			t.Fatalf("failed geforce_sriov_plm must degrade gracefully, got err: %v", err)
		}
		if !sawUnload {
			t.Fatalf("expected defer modprobe -r geforce_sriov_plm even when modprobe failed")
		}
		if rescan[adaBDF] || cards[0].ARIActive {
			t.Fatalf("expected fallback when PLM update failed")
		}
		st := ReadTensorFP32State(fh)
		if got := st[adaBDF]; got != "skipped:plm-helper-failed" {
			t.Fatalf("tensor-fp32.state[%s] = %q, want %q", adaBDF, got, "skipped:plm-helper-failed")
		}
	})

	t.Run("already_open_warm_reactivate_skips_plm_helper_completely", func(t *testing.T) {
		fh := sys.NewFakeHost()
		addFakeCard(fh, fakeCardSpec{
			bdf: "0000:03:00.0", deviceID: 0x2783, hasSRIOV: false, numVFs: 0, ariCapable: true,
		})
		mockPCI := newMockPCIAccessor()
		cfgBytes := make([]byte, 0x1000)
		binary.LittleEndian.PutUint16(cfgBytes[0x04:0x06], pciCommandMemory)
		mockPCI.initCard(adaBDF, cfgBytes, map[uint32]uint32{
			booter.RegPMCBoot42:    0x194000a1,
			booter.PLMSriovARI:     booter.PLMOpen,
			booter.PLMVFBAR1:       booter.PLMOpen,
			booter.PLMFeatOvr:      booter.PLMOpen,
			booter.RegFeatReadout1: 0x00000000,
			booter.RegHideLatch:    booter.ValHideARI,
			booter.RegVFBAR1Size:   0x02100002,
		})
		withMockPCIAccessor(t, mockPCI)

		fh.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			t.Fatalf("warm re-activate with open PLMs must not execute %s %v", name, args)
			return sys.ExecResult{}, nil
		}

		cfg := config.Default()
		cfg.BDFs = []devices.BDF{adaBDF}
		cfg.TensorFP32 = true

		var out bytes.Buffer
		if _, _, err := armCardsPreLoad(fh, cfg, []CardInfo{InspectCard(fh, adaBDF)}, fastOpts(&out)); err != nil {
			t.Fatalf("warm re-activate failed: %v", err)
		}
		if len(fh.Calls) != 0 {
			t.Fatalf("expected 0 external calls when PLMs already open, got %+v", fh.Calls)
		}
		st := ReadTensorFP32State(fh)
		if got := st[adaBDF]; got != "active" {
			t.Fatalf("tensor-fp32.state[%s] = %q, want %q", adaBDF, got, "active")
		}
	})

	t.Run("tensor_fp32_off_passes_tensor_fp32_0_and_records_off", func(t *testing.T) {
		fh := sys.NewFakeHost()
		addFakeCard(fh, fakeCardSpec{
			bdf: "0000:03:00.0", deviceID: 0x2783, hasSRIOV: false, numVFs: 0, ariCapable: true,
		})
		mockPCI := newMockPCIAccessor()
		cfgBytes := make([]byte, 0x1000)
		binary.LittleEndian.PutUint16(cfgBytes[0x04:0x06], pciCommandMemory)
		mockPCI.initCard(adaBDF, cfgBytes, map[uint32]uint32{
			booter.RegPMCBoot42:  0x194000a1,
			booter.PLMSriovARI:   booter.PLMColdLocked,
			booter.PLMVFBAR1:     booter.PLMColdLocked,
			booter.RegHideLatch:  booter.ValHideARI,
			booter.RegVFBAR1Size: 0x02100002,
		})
		withMockPCIAccessor(t, mockPCI)
		withMockPLMBooterPreparer(t, mockPLMBooterPreparer{})

		var gotModprobeArgs []string
		fh.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			if name == "modinfo" {
				return sys.ExecResult{Stdout: "filename: ok\n"}, nil
			}
			if name == "modprobe" && len(args) >= 1 && args[0] == "geforce_sriov_plm" {
				gotModprobeArgs = append([]string(nil), args...)
				mockPCI.bar0[adaBDF][booter.PLMSriovARI] = booter.PLMOpen
				mockPCI.bar0[adaBDF][booter.PLMVFBAR1] = booter.PLMOpen
				return sys.ExecResult{}, nil
			}
			return sys.ExecResult{}, nil
		}

		cfg := config.Default()
		cfg.BDFs = []devices.BDF{adaBDF}
		cfg.TensorFP32 = false

		var out bytes.Buffer
		if _, _, err := armCardsPreLoad(fh, cfg, []CardInfo{InspectCard(fh, adaBDF)}, fastOpts(&out)); err != nil {
			t.Fatalf("armCardsPreLoad(TensorFP32=false) failed: %v", err)
		}
		wantArgs := []string{"geforce_sriov_plm", "targets=0000:03:00.0", "tensor_fp32=0"}
		if !reflect.DeepEqual(gotModprobeArgs, wantArgs) {
			t.Fatalf("modprobe args = %v, want %v", gotModprobeArgs, wantArgs)
		}
		st := ReadTensorFP32State(fh)
		if got := st[adaBDF]; got != "off" {
			t.Fatalf("tensor-fp32.state[%s] = %q, want %q", adaBDF, got, "off")
		}
	})
}
