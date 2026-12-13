package activate

import (
	"bytes"
	"context"
	"encoding/binary"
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

type writeTraceHost struct {
	*sys.FakeHost
	writes []string
}

func (w *writeTraceHost) WriteFile(path string, data []byte, perm fs.FileMode) error {
	w.writes = append(w.writes, path+"="+strings.TrimSpace(string(data)))
	return w.FakeHost.WriteFile(path, data, perm)
}

func TestWakePCIAncestors_MultiSwitchTopDownAndFallback(t *testing.T) {
	t.Run("multi_switch_top_down_order_and_restore", func(t *testing.T) {
		fh := sys.NewFakeHost()
		tr := &writeTraceHost{FakeHost: fh}

		rootPort := "/sys/devices/pci0000:00/0000:00:01.0"
		plxUp := rootPort + "/0000:01:00.0"
		plxDown := plxUp + "/0000:02:08.0"
		gpuReal := plxDown + "/0000:05:00.0"
		gpuBDF, _ := devices.ParsePF("0000:05:00.0")

		for _, dir := range []string{rootPort, plxUp, plxDown} {
			fh.AddFile(filepath.Join(dir, "power", "control"), "auto\n")
		}
		fh.AddSymlink("/sys/bus/pci/devices/0000:05:00.0", gpuReal)
		fh.AddFile(filepath.Join(gpuReal, "vendor"), "0x10de\n")

		restore := wakePCIAncestors(tr, gpuBDF)

		wantWake := []string{
			rootPort + "/power/control=on",
			plxUp + "/power/control=on",
			plxDown + "/power/control=on",
		}
		if !reflect.DeepEqual(tr.writes, wantWake) {
			t.Fatalf("wakePCIAncestors write order = %v, want %v", tr.writes, wantWake)
		}
		for _, dir := range []string{rootPort, plxUp, plxDown} {
			if got, _ := sys.ReadTrimmed(fh, filepath.Join(dir, "power", "control")); got != "on" {
				t.Fatalf("%s power/control = %q, want on", dir, got)
			}
		}

		tr.writes = nil
		restore()
		wantRestore := []string{
			plxDown + "/power/control=auto",
			plxUp + "/power/control=auto",
			rootPort + "/power/control=auto",
		}
		if !reflect.DeepEqual(tr.writes, wantRestore) {
			t.Fatalf("restore write order = %v, want %v", tr.writes, wantRestore)
		}
	})

	t.Run("minimal_fakehost_without_deep_symlink_falls_back_to_bridge_dir", func(t *testing.T) {
		fh := sys.NewFakeHost()
		gpuBDF, _ := devices.ParsePF("0000:03:00.0")
		fh.AddFile("/sys/bus/pci/devices/0000:03:00.0/vendor", "0x10de\n")
		fallbackBridge := "/sys/devices/pci0000:00/0000:00:03.0"
		fh.AddFile(filepath.Join(fallbackBridge, "power", "control"), "auto\n")

		// Direct wakePCIAncestors with no deep symlink is a clean no-op (no panic/error).
		restoreNoop := wakePCIAncestors(fh, gpuBDF)
		restoreNoop()

		// Fallback wakes the immediate parent bridge cleanly.
		restore := wakePCIAncestorsWithFallback(fh, gpuBDF, fallbackBridge)
		if got, _ := sys.ReadTrimmed(fh, filepath.Join(fallbackBridge, "power", "control")); got != "on" {
			t.Fatalf("fallback bridge power/control = %q, want on", got)
		}
		restore()
		if got, _ := sys.ReadTrimmed(fh, filepath.Join(fallbackBridge, "power", "control")); got != "auto" {
			t.Fatalf("fallback bridge restored power/control = %q, want auto", got)
		}
	})

	t.Run("armCardsPreLoad_wakes_multi_switch_before_BAR0_reads", func(t *testing.T) {
		fh := sys.NewFakeHost()
		rootPort := "/sys/devices/pci0000:00/0000:00:01.0"
		plxUp := rootPort + "/0000:01:00.0"
		plxDown := plxUp + "/0000:02:08.0"
		gpuReal := plxDown + "/0000:05:00.0"
		gpuBDF, _ := devices.ParsePF("0000:05:00.0")

		for _, dir := range []string{rootPort, plxUp, plxDown} {
			fh.AddFile(filepath.Join(dir, "power", "control"), "auto\n")
		}
		fh.AddFileBytes(filepath.Join(plxDown, "config"), makeBridgeConfig(true), 0o644)
		fh.AddFile(filepath.Join(plxDown, "pci_bus", "0000:05", "rescan"), "")
		fh.AddSymlink("/sys/bus/pci/devices/0000:05:00.0", gpuReal)
		fh.AddFile(filepath.Join(gpuReal, "vendor"), "0x10de\n")
		fh.AddFile(filepath.Join(gpuReal, "device"), "0x2783\n")
		fh.AddFile(filepath.Join(gpuReal, "class"), "0x030000\n")
		fh.AddFile(filepath.Join(gpuReal, "resource"), resourceBothAssigned)

		mockPCI := newMockPCIAccessor()
		cfgBytes := make([]byte, 0x1000)
		binary.LittleEndian.PutUint16(cfgBytes[0x04:0x06], pciCommandMemory)
		mockPCI.initCard(gpuBDF, cfgBytes, map[uint32]uint32{
			booter.RegPMCBoot42:  0x194000a1,
			booter.PLMSriovARI:   booter.PLMOpen,
			booter.PLMVFBAR1:     booter.PLMOpen,
			booter.RegHideLatch:  booter.ValHideARI,
			booter.RegVFBAR1Size: 0x02100002,
		})
		withMockPCIAccessor(t, mockPCI)

		cfg := config.Default()
		cfg.BDFs = []devices.BDF{gpuBDF}
		cards := []CardInfo{InspectCard(fh, gpuBDF)}

		var out bytes.Buffer
		rescan, restoreBridges, err := armCardsPreLoad(fh, cfg, cards, fastOpts(&out))
		if err != nil {
			t.Fatalf("armCardsPreLoad failed: %v", err)
		}
		if !rescan[gpuBDF] {
			t.Fatalf("expected rescan=true for armed Ada card behind switch")
		}
		for _, dir := range []string{rootPort, plxUp, plxDown} {
			if got, _ := sys.ReadTrimmed(fh, filepath.Join(dir, "power", "control")); got != "on" {
				t.Fatalf("ancestor %s power/control = %q, want on after armCardsPreLoad", dir, got)
			}
		}
		restoreBridges()
		for _, dir := range []string{rootPort, plxUp, plxDown} {
			if got, _ := sys.ReadTrimmed(fh, filepath.Join(dir, "power", "control")); got != "auto" {
				t.Fatalf("ancestor %s power/control = %q, want auto after restoreBridges()", dir, got)
			}
		}
	})
}

func TestCheckBusForeignDevices_RefusesNonNVIDIAPeerAndAllowsSynthetic(t *testing.T) {
	adaBDF, _ := devices.ParsePF("0000:03:00.0")

	t.Run("refuses_intel_0x8086_peer_on_same_slot_in_rescanCard", func(t *testing.T) {
		fh := sys.NewFakeHost()
		addFakeCard(fh, fakeCardSpec{
			bdf: "0000:03:00.0", deviceID: 0x2783, hasSRIOV: false, ariCapable: true,
		})
		// Add a foreign Intel (0x8086) device sharing slot 03:00 (same slot so CheckRootPortSafety alone does not see OtherBusDevices).
		foreignReal := "/sys/devices/pci0000:00/0000:00:03.0/0000:03:00.1"
		fh.AddSymlink("/sys/bus/pci/devices/0000:03:00.1", foreignReal)
		fh.AddFile(filepath.Join(foreignReal, "vendor"), "0x8086\n")
		fh.AddFile(filepath.Join(foreignReal, "device"), "0x15fb\n")
		fh.AddFile(filepath.Join(foreignReal, "class"), "0x020000\n")
		fh.AddFile(filepath.Join(foreignReal, "remove"), "")

		card := InspectCard(fh, adaBDF)
		var out bytes.Buffer
		err := rescanCard(context.Background(), fh, config.Default(), &card, fastOpts(&out))
		assertExitCode(t, err, ExitRefused)
		if !strings.Contains(err.Error(), "0x8086") || !strings.Contains(err.Error(), "0000:03:00.1") ||
			!strings.Contains(err.Error(), "move the GPU to a dedicated PCIe slot/root port or exclude it with --gpu") {
			t.Fatalf("expected error naming foreign 0000:03:00.1 (0x8086) with actionable hint, got: %v", err)
		}
		// Must NOT have touched remove or rescan.
		if v, _ := sys.ReadTrimmed(fh, "/sys/bus/pci/devices/0000:03:00.0/remove"); v != "" {
			t.Fatalf("PF remove was written despite foreign device refusal: %q", v)
		}
		if v, _ := sys.ReadTrimmed(fh, filepath.Join(foreignReal, "remove")); v != "" {
			t.Fatalf("foreign device remove was written despite refusal: %q", v)
		}
		if v, _ := sys.ReadTrimmed(fh, card.BridgeRescanPath); v != "" {
			t.Fatalf("bridge rescan was written despite foreign device refusal: %q", v)
		}
	})

	t.Run("refuses_intel_0x8086_peer_on_other_slot_directly", func(t *testing.T) {
		fh := sys.NewFakeHost()
		addFakeCard(fh, fakeCardSpec{
			bdf: "0000:03:00.0", deviceID: 0x2783, hasSRIOV: false, ariCapable: true,
		})
		foreignReal := "/sys/devices/pci0000:00/0000:00:03.0/0000:03:02.0"
		fh.AddSymlink("/sys/bus/pci/devices/0000:03:02.0", foreignReal)
		fh.AddFile(filepath.Join(foreignReal, "vendor"), "0x8086\n")

		err := checkBusForeignDevices(fh, adaBDF)
		assertExitCode(t, err, ExitRefused)
		if !strings.Contains(err.Error(), "0000:03:02.0") {
			t.Fatalf("expected foreign 0000:03:02.0 in error, got: %v", err)
		}
	})

	t.Run("allows_nvidia_companion_and_synthetic_companion_without_vendor_file", func(t *testing.T) {
		fh := sys.NewFakeHost()
		addFakeCard(fh, fakeCardSpec{
			bdf: "0000:03:00.0", deviceID: 0x2783, hasSRIOV: false, ariCapable: true,
			companions: []struct{ bdf, driver string }{
				{bdf: "0000:03:00.1", driver: "snd_hda_intel"},
			},
		})
		// Synthetic peer without vendor file must not falsely refuse.
		synthReal := "/sys/devices/pci0000:00/0000:00:03.0/0000:03:00.2"
		fh.AddSymlink("/sys/bus/pci/devices/0000:03:00.2", synthReal)
		fh.AddFile(filepath.Join(synthReal, "device"), "0x22bc\n")

		if err := checkBusForeignDevices(fh, adaBDF); err != nil {
			t.Fatalf("checkBusForeignDevices rejected NVIDIA/synthetic companion: %v", err)
		}
	})
}

func TestPMCBoot42BusLossAndPRIFaultGuards(t *testing.T) {
	adaBDF, _ := devices.ParsePF("0000:03:00.0")

	t.Run("healthy_pmc_boot_42_accepts_0xffffffff_open_plms", func(t *testing.T) {
		fh := sys.NewFakeHost()
		addFakeCard(fh, fakeCardSpec{
			bdf: "0000:03:00.0", deviceID: 0x2783, hasSRIOV: false, ariCapable: true,
		})
		mockPCI := newMockPCIAccessor()
		cfgBytes := make([]byte, 0x1000)
		binary.LittleEndian.PutUint16(cfgBytes[0x04:0x06], pciCommandMemory)
		mockPCI.initCard(adaBDF, cfgBytes, map[uint32]uint32{
			booter.RegPMCBoot42:  0x194000a1, // valid AD104 chip ID
			booter.PLMSriovARI:   booter.PLMOpen,
			booter.PLMVFBAR1:     booter.PLMOpen,
			booter.RegHideLatch:  booter.ValHideARI,
			booter.RegVFBAR1Size: 0x02100002,
		})
		withMockPCIAccessor(t, mockPCI)

		cfg := config.Default()
		cfg.BDFs = []devices.BDF{adaBDF}
		cards := []CardInfo{InspectCard(fh, adaBDF)}
		var out bytes.Buffer
		rescan, _, err := armCardsPreLoad(fh, cfg, cards, fastOpts(&out))
		if err != nil {
			t.Fatalf("armCardsPreLoad with healthy PMC_BOOT_42 and 0xffffffff PLMs failed: %v", err)
		}
		if !rescan[adaBDF] || !cards[0].ARIActive {
			t.Fatalf("expected rescan=true and ARIActive=true, got rescan=%v card=%+v", rescan, cards[0])
		}
	})

	cases := []struct {
		name      string
		pmcBoot42 uint32
		ariPLM    uint32
		bar1PLM   uint32
		wantSub   string
	}{
		{
			name:      "pmc_boot_42_bus_loss_0xffffffff",
			pmcBoot42: 0xffffffff,
			ariPLM:    booter.PLMOpen,
			bar1PLM:   booter.PLMOpen,
			wantSub:   "PCIe bus loss",
		},
		{
			name:      "pmc_boot_42_pri_fault",
			pmcBoot42: 0xbadf1500,
			ariPLM:    booter.PLMOpen,
			bar1PLM:   booter.PLMOpen,
			wantSub:   "PRI fault",
		},
		{
			name:      "ari_plm_pri_fault",
			pmcBoot42: 0x194000a1,
			ariPLM:    0xbadf5040,
			bar1PLM:   booter.PLMOpen,
			wantSub:   "PRI fault",
		},
		{
			name:      "bar1_plm_pri_fault",
			pmcBoot42: 0x194000a1,
			ariPLM:    booter.PLMOpen,
			bar1PLM:   0xbad00000,
			wantSub:   "PRI fault",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fh := sys.NewFakeHost()
			addFakeCard(fh, fakeCardSpec{
				bdf: "0000:03:00.0", deviceID: 0x2783, hasSRIOV: false, ariCapable: true,
			})
			mockPCI := newMockPCIAccessor()
			cfgBytes := make([]byte, 0x1000)
			binary.LittleEndian.PutUint16(cfgBytes[0x04:0x06], pciCommandMemory)
			mockPCI.initCard(adaBDF, cfgBytes, map[uint32]uint32{
				booter.RegPMCBoot42:  tc.pmcBoot42,
				booter.PLMSriovARI:   tc.ariPLM,
				booter.PLMVFBAR1:     tc.bar1PLM,
				booter.RegHideLatch:  booter.ValHideARI,
				booter.RegVFBAR1Size: 0x02100002,
			})
			withMockPCIAccessor(t, mockPCI)

			cfg := config.Default()
			cfg.BDFs = []devices.BDF{adaBDF}
			cards := []CardInfo{InspectCard(fh, adaBDF)}
			var out bytes.Buffer
			_, _, err := armCardsPreLoad(fh, cfg, cards, fastOpts(&out))
			assertExitCode(t, err, ExitFail)
			if !strings.Contains(err.Error(), tc.wantSub) {
				t.Fatalf("error = %q, want substring %q", err.Error(), tc.wantSub)
			}
			// Must NEVER perform any BAR0 writes on bus loss or PRI fault.
			for _, op := range mockPCI.bar0Ops {
				if strings.HasPrefix(op, "W:") {
					t.Fatalf("unexpected BAR0 write %q after %s", op, tc.name)
				}
			}
		})
	}
}
