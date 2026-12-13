package activate

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/noon-at-cgn/geforce-sriov/internal/booter"
	"github.com/noon-at-cgn/geforce-sriov/internal/config"
	"github.com/noon-at-cgn/geforce-sriov/internal/devices"
	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
)

// bar1ResizeHost wraps FakeHost to simulate Linux's sysfs resource1_resize ABI:
// writing decimal size index N updates line 2 (BAR1) of the PF's resource file
// to 1 MiB << N (unless failResize is set), and records every write event in order.
type bar1ResizeHost struct {
	*sys.FakeHost
	lockDir          string
	events           []string
	onEvent          func(string)
	failResize       error
	failBAR1Mismatch bool
	revertOnRescan   bool
	revertMiB        uint64
}

func (h *bar1ResizeHost) RootPath(elem ...string) string {
	if h.lockDir != "" && len(elem) == 3 && elem[0] == "run" && elem[1] == "geforce-sriov" && elem[2] == "lock" {
		return filepath.Join(h.lockDir, "lock")
	}
	return h.FakeHost.RootPath(elem...)
}

func (h *bar1ResizeHost) recordEvent(ev string) {
	h.events = append(h.events, ev)
	if h.onEvent != nil {
		h.onEvent(ev)
	}
}

func (h *bar1ResizeHost) WriteFile(p string, data []byte, perm fs.FileMode) error {
	val := strings.TrimSpace(string(data))
	if strings.HasSuffix(p, "/resource1_resize") {
		h.recordEvent("resource1_resize=" + val)
		if h.failResize != nil {
			return h.failResize
		}
		idx, err := strconv.ParseUint(val, 10, 64)
		if err != nil {
			return fmt.Errorf("invalid resource1_resize idx %q", val)
		}
		// Linux sysfs resource1_resize is a virtual attribute: writing decimal
		// index N resizes BAR1 while reads continue returning the hex size mask.
		if !h.failBAR1Mismatch {
			// Update sibling resource file line 2 to the newly sized BAR1.
			resPath := filepath.Join(filepath.Dir(p), "resource")
			_ = h.FakeHost.WriteFile(resPath, []byte(makeResourceWithBAR1MiB(uint64(1)<<idx)), 0o644)
		}
		return nil
	}
	if strings.HasSuffix(p, "/rescan") && h.revertOnRescan {
		h.recordEvent("rescan=" + val)
		if err := h.FakeHost.WriteFile(p, data, perm); err != nil {
			return err
		}
		// Simulate Arm B rescan resetting PF BAR1 back to firmware default (e.g. 256 MiB).
		// Find the PF under the bridge directory.
		bridgeDir := filepath.Dir(filepath.Dir(filepath.Dir(p)))
		if entries, err := h.FakeHost.ReadDir(bridgeDir); err == nil {
			for _, de := range entries {
				if bdf, perr := devices.ParseBDF(de.Name()); perr == nil && bdf.Func == 0 {
					resPath := filepath.Join(bridgeDir, de.Name(), "resource")
					_ = h.FakeHost.WriteFile(resPath, []byte(makeResourceWithBAR1MiB(h.revertMiB)), 0o644)
				}
			}
		}
		return nil
	}
	return h.FakeHost.WriteFile(p, data, perm)
}

func makeResourceWithBAR1MiB(bar1MiB uint64) string {
	const bar1Base uint64 = 0x0000006000000000
	bar1End := bar1Base + (bar1MiB << 20) - 1
	return fmt.Sprintf(""+
		"0x00000000fb000000 0x00000000fbffffff 0x0000000000040200\n"+
		"0x%016x 0x%016x 0x000000000014220c\n"+
		"0x0000000000000000 0x0000000000000000 0x0000000000000000\n"+
		"0x0000006400000000 0x0000006401ffffff 0x000000000014220c\n"+
		"0x0000000000000000 0x0000000000000000 0x0000000000000000\n"+
		"0x0000000000000000 0x0000000000000000 0x0000000000000000\n"+
		"0x0000000000000000 0x0000000000000000 0x0000000000000000\n"+
		"0x00000000fc000000 0x00000000fcffffff 0x0000000000040200\n"+
		"0x0000000000000000 0x0000000000000000 0x0000000000000000\n"+
		"0x0000000000000000 0x0000000000000000 0x0000000000000000\n"+
		"0x0000000000000000 0x0000000000000000 0x0000000000000000\n"+
		"0x0000000000000000 0x0000000000000000 0x0000000000000000\n"+
		"0x0000000000000000 0x0000000000000000 0x0000000000000000\n",
		bar1Base, bar1End)
}

// makeXVEConfig builds a realistic Ampere/Ada 4 KiB PCI config image passing S1-S6:
//   - 0x04: PCI_COMMAND_MEMORY
//   - 0x0e: 0x80 (type 0 endpoint, multi-function)
//   - Extended cap chain: 0x100 (AER) -> 0x600 (VSEC ID 000b v1) -> 0xbb0 (ReBAR ID 0015 v1) -> 0
//   - 0x604: 0x02410001 (VSEC ID 1, rev 1, len 0x024)
//   - 0x60c: 0x00001807 (FB_SIZE_OVERRIDE bit 11 set, reserved bits 0)
//   - 0x610: 0x00001001 (stock: GEN3=1, GEN2=1, EN=0, VAL=0)
//   - 0xbb0: ReBAR cap with 3 entries (BAR0@0xbb4/0xbb8, BAR1@0xbbc/0xbc0, BAR3@0xbc4/0xbc8)
func makeXVEConfig(bar1CapMask uint32, bar1CurIdx uint32) []byte {
	cfg := make([]byte, 0x1000)
	binary.LittleEndian.PutUint16(cfg[0x04:0x06], pciCommandMemory)
	cfg[0x0e] = 0x80 // type 0 multi-function endpoint

	// 0x100: AER (id=0x0001, v2), next=0x600
	binary.LittleEndian.PutUint32(cfg[0x100:0x104], (0x600<<20)|(2<<16)|0x0001)
	// 0x600: VSEC (id=0x000b, v1), next=0xbb0
	binary.LittleEndian.PutUint32(cfg[0x600:0x604], (0xbb0<<20)|(1<<16)|uint32(extCapIDVSEC))
	binary.LittleEndian.PutUint32(cfg[0x604:0x608], 0x02410001) // ID=1, rev=1, len=0x024
	binary.LittleEndian.PutUint32(cfg[0x60c:0x610], 0x00001807) // bit 11 FB_SIZE_OVERRIDE supported
	binary.LittleEndian.PutUint32(cfg[0x610:0x614], 0x00001001) // stock: GEN3+GEN2, EN=0, VAL=0

	// 0xbb0: ReBAR (id=0x0015, v1), next=0
	binary.LittleEndian.PutUint32(cfg[0xbb0:0xbb4], (1<<16)|uint32(extCapIDReBAR))
	// Entry 0: BAR0 (NBAR=3 in bits [7:5], BIR=0)
	binary.LittleEndian.PutUint32(cfg[0xbb4:0xbb8], 0x00000100) // 16 MiB
	binary.LittleEndian.PutUint32(cfg[0xbb8:0xbbc], (4<<8)|(3<<5)|0)
	// Entry 1: BAR1 (0xbbc / 0xbc0)
	binary.LittleEndian.PutUint32(cfg[0xbbc:0xbc0], bar1CapMask)
	binary.LittleEndian.PutUint32(cfg[0xbc0:0xbc4], ((bar1CurIdx&0x3f)<<8)|1)
	// Entry 2: BAR3 (0xbc4 / 0xbc8)
	binary.LittleEndian.PutUint32(cfg[0xbc4:0xbc8], 0x00000200) // 32 MiB
	binary.LittleEndian.PutUint32(cfg[0xbc8:0xbcc], (5<<8)|3)
	return cfg
}

// makeGB206Config builds a realistic Blackwell GB206 4 KiB PCI config image
// matching the live dump in BW-BAR1-TOOL.md §5:
//   - ReBAR at 0x134 (BAR1 cap at 0x138, ctrl at 0x13c)
//   - VF ReBAR at 0x140 (cap 0x144, ctrl 0x148)
//   - SR-IOV at 0x250
//   - Relocated VSEC at 0x2a4 (len 0x014, 0x2b0=0, 0x2b4=0); 0x600-0x63f all zero.
func makeGB206Config(bar1CapMask, bar1CurIdx, vfCapMask, vfCtrl uint32, hwTotalVFs uint16) []byte {
	cfg := make([]byte, 0x1000)
	binary.LittleEndian.PutUint16(cfg[0x04:0x06], pciCommandMemory)
	cfg[0x0e] = 0x80

	// 0x100: Secondary PCIe (0x19), next=0x134
	binary.LittleEndian.PutUint32(cfg[0x100:0x104], (0x134<<20)|(1<<16)|0x0019)
	// 0x134: ReBAR (0x15), next=0x140
	binary.LittleEndian.PutUint32(cfg[0x134:0x138], (0x140<<20)|(1<<16)|uint32(extCapIDReBAR))
	binary.LittleEndian.PutUint32(cfg[0x138:0x13c], bar1CapMask)
	binary.LittleEndian.PutUint32(cfg[0x13c:0x140], ((bar1CurIdx&0x3f)<<8)|(1<<5)|1)
	// 0x140: VF ReBAR (0x24), next=0x250
	binary.LittleEndian.PutUint32(cfg[0x140:0x144], (0x250<<20)|(1<<16)|uint32(extCapIDVFReBAR))
	binary.LittleEndian.PutUint32(cfg[0x144:0x148], vfCapMask)
	binary.LittleEndian.PutUint32(cfg[0x148:0x14c], vfCtrl)
	// 0x250: SR-IOV (0x10), next=0x2a4
	binary.LittleEndian.PutUint32(cfg[0x250:0x254], (0x2a4<<20)|(1<<16)|uint32(devices.ExtCapIDSRIOV))
	binary.LittleEndian.PutUint16(cfg[0x25e:0x260], hwTotalVFs)
	// 0x2a4: Relocated VSEC (0x0b), next=0
	binary.LittleEndian.PutUint32(cfg[0x2a4:0x2a8], (1<<16)|uint32(extCapIDVSEC))
	binary.LittleEndian.PutUint32(cfg[0x2a8:0x2ac], 0x01410001) // len 0x014 (shorter than Ada 0x024)
	binary.LittleEndian.PutUint32(cfg[0x2ac:0x2b0], 0x00010002)
	return cfg
}

// makeBridgeConfigWithPrefetch builds a Type 1 PCIe bridge config space with an
// encoded 64-bit prefetchable memory window at offsets 0x24, 0x28, and 0x2c
// (exact inverse of gbr_layout.c rl_pref_decode).
func makeBridgeConfigWithPrefetch(baseAddr, sizeMiB uint64, ariFwd bool) []byte {
	cfg := makeBridgeConfig(ariFwd)
	if sizeMiB > 0 {
		limitAddr := baseAddr + (sizeMiB << 20) - 1
		baseLo := uint32(((baseAddr >> 20) & 0xfff) << 4)
		limLo := uint32(((limitAddr >> 20) & 0xfff) << 4)
		reg24 := (baseLo | 0x1) | ((limLo | 0x1) << 16)
		reg28 := uint32(baseAddr >> 32)
		reg2c := uint32(limitAddr >> 32)
		binary.LittleEndian.PutUint32(cfg[0x24:0x28], reg24)
		binary.LittleEndian.PutUint32(cfg[0x28:0x2c], reg28)
		binary.LittleEndian.PutUint32(cfg[0x2c:0x30], reg2c)
	}
	return cfg
}

// xveDynamicMockPCI wraps mockPCIAccessor to model hardware behavior when 0x610
// is armed or disarmed: arming 0x610 regenerates 0xbbc (ReBAR cap) and updates
// sysfs resource1_resize to list 64 MiB .. (64 MiB << VAL), unless suppressWiden
// is true (to test readback-mismatch disarm/restore).
type xveDynamicMockPCI struct {
	*mockPCIAccessor
	fh            *sys.FakeHost
	readOffsets   []int64
	stockCap0xbbc uint32
	suppressWiden bool
	onWriteEvent  func(desc string)
}

func (m *xveDynamicMockPCI) ReadConfig(host sys.Host, bdf devices.BDF, offset int64, size int) ([]byte, error) {
	m.readOffsets = append(m.readOffsets, offset)
	return m.mockPCIAccessor.ReadConfig(host, bdf, offset, size)
}

func (m *xveDynamicMockPCI) WriteConfig(host sys.Host, bdf devices.BDF, offset int64, data []byte) error {
	if err := m.mockPCIAccessor.WriteConfig(host, bdf, offset, data); err != nil {
		return err
	}
	if m.onWriteEvent != nil {
		m.onWriteEvent(fmt.Sprintf("cfg[0x%x]=%x", offset, data))
	}
	if offset == xve610Reg && len(data) == 4 && !m.suppressWiden {
		v := binary.LittleEndian.Uint32(data)
		en := (v >> 11) & 1
		val := (v >> 7) & 0xf
		var newCap uint32
		if en == 1 {
			// Hardware widens 0xbbc to list 64 MiB (bit 10) .. 64 MiB << val (bit 10+val).
			newCap = m.stockCap0xbbc
			for k := uint(0); k <= uint(val); k++ {
				newCap |= 1 << (10 + k)
			}
		} else {
			newCap = m.stockCap0xbbc
		}
		binary.LittleEndian.PutUint32(m.cfg[bdf][xveReBARBar1Cap:xveReBARBar1Cap+4], newCap)
		if m.fh != nil {
			mask := uint64(newCap >> 4)
			if real, err := m.fh.Realpath("/sys/bus/pci/devices/" + bdf.String()); err == nil {
				m.fh.AddFile(filepath.Join(real, "resource1_resize"), fmt.Sprintf("%016x\n", mask))
			}
		}
	}
	return nil
}

func (m *xveDynamicMockPCI) WriteBAR0U32(host sys.Host, bdf devices.BDF, offset uint32, val uint32) error {
	if m.onWriteEvent != nil {
		m.onWriteEvent(fmt.Sprintf("bar0[0x%06x]=0x%08x", offset, val))
	}
	return m.mockPCIAccessor.WriteBAR0U32(host, bdf, offset, val)
}

func TestPFBAR1StrictNoOpWhenAlreadySized(t *testing.T) {
	cases := []struct {
		name      string
		bdf       string
		devID     uint16
		vramMiB   uint32
		bar1MiB   uint64
		blackwell bool
	}{
		{
			name:    "ada_12g_already_16g_bar1",
			bdf:     "0000:03:00.0",
			devID:   0x2783, // AD104
			vramMiB: 12288,
			bar1MiB: 16384,
		},
		{
			name:      "blackwell_16g_already_16g_bar1",
			bdf:       "0000:04:00.0",
			devID:     0x2d04, // GB206
			vramMiB:   16384,
			bar1MiB:   16384,
			blackwell: true,
		},
		{
			name:    "ada_12g_already_32g_never_shrinks",
			bdf:     "0000:03:00.0",
			devID:   0x2783,
			vramMiB: 12288,
			bar1MiB: 32768,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fh := sys.NewFakeHost()
			addFakeCard(fh, fakeCardSpec{
				bdf:        tc.bdf,
				deviceID:   tc.devID,
				hasSRIOV:   true,
				totalVFs:   4,
				hwTotalVFs: 4,
				ariCapable: true,
				resource:   makeResourceWithBAR1MiB(tc.bar1MiB),
			})
			realDir, _ := fh.Realpath("/sys/bus/pci/devices/" + tc.bdf)
			fh.AddFile(filepath.Join(realDir, "resource1_resize"), "0000000000007fc0\n")

			host := &bar1ResizeHost{FakeHost: fh}
			bdf, _ := devices.ParsePF(tc.bdf)

			mock := newMockPCIAccessor()
			var cfgBytes []byte
			if tc.blackwell {
				cfgBytes = makeGB206Config(0x0007fc00, 14, 0x0007fc00, 0xffff0822, 4)
			} else {
				cfgBytes = makeXVEConfig(0x0007fc00, 14)
			}
			mock.initCard(bdf, cfgBytes, map[uint32]uint32{
				booter.RegPMCBoot42: 0x194000a1,
				regUsableFBSizeMiB:  tc.vramMiB,
			})

			cfg := config.Default()
			cfg.BDFs = []devices.BDF{bdf}
			card := InspectCard(host, bdf)

			var out bytes.Buffer
			if err := ensurePFBAR1Size(mock, host, cfg, &card, fastOpts(&out)); err != nil {
				t.Fatalf("ensurePFBAR1Size failed: %v", err)
			}
			if len(mock.cfgOps) != 0 {
				t.Fatalf("expected ZERO config writes on already-sized card, got %v", mock.cfgOps)
			}
			if len(host.events) != 0 {
				t.Fatalf("expected ZERO resource1_resize writes on already-sized card, got %v", host.events)
			}
			if !strings.Contains(out.String(), "no resize needed") {
				t.Fatalf("expected no-op log, got:\n%s", out.String())
			}
			if card.BAR1Size != tc.bar1MiB<<20 {
				t.Fatalf("BAR1Size = %d MiB, want %d MiB", card.BAR1Size>>20, tc.bar1MiB)
			}
		})
	}
}

func TestPFBAR1LiveVRAMDecodingAndSafetyGuards(t *testing.T) {
	t.Run("nextPow2MiB_runtime_mapping_including_modded_vram", func(t *testing.T) {
		cases := []struct {
			vram uint64
			want uint64
		}{
			{0, 0},
			{64, 64},
			{8192, 8192},
			{10240, 16384},  // 10G 3080 -> 16G
			{12288, 16384},  // 12G 4070/3080 -> 16G
			{16311, 16384},  // 16G GB206 usable -> 16G
			{16384, 16384},  // 16G exact -> 16G
			{20480, 32768},  // Modded 20G 3080 -> 32G
			{24576, 32768},  // 24G 3090/4090 -> 32G
			{32768, 32768},  // 32G 5090 -> 32G
			{49152, 65536},  // Modded 48G 3090/4090 -> 64G
			{65536, 65536},  // 64G -> 64G
			{98304, 131072}, // 96G -> 128G
			{524288, 524288},
			{524289, 0}, // > 512 GiB ReBAR max
		}
		for _, tc := range cases {
			if got := nextPow2MiB(tc.vram); got != tc.want {
				t.Fatalf("nextPow2MiB(%d) = %d, want %d", tc.vram, got, tc.want)
			}
		}
	})

	t.Run("decode_usable_fb_and_local_memory_range_registers", func(t *testing.T) {
		// NV_USABLE_FB_SIZE_IN_MB (0x001183a4): raw MiB (0x5000 = 20480 MiB measured on 3080 20G).
		for _, want := range []uint32{12288, 16384, 0x5000, 49152, 98304} {
			got, err := decodeUsableFBSizeMiB(want)
			if err != nil || got != uint64(want) {
				t.Fatalf("decodeUsableFBSizeMiB(0x%x) = (%d, %v), want %d", want, got, err, want)
			}
		}
		if _, err := decodeUsableFBSizeMiB(0xbadf1500); err == nil {
			t.Fatalf("expected PRI fault error from decodeUsableFBSizeMiB")
		}
		if _, err := decodeUsableFBSizeMiB(0xffffffff); err == nil {
			t.Fatalf("expected bus loss error from decodeUsableFBSizeMiB")
		}

		// NV_PFB_PRI_MMU_LOCAL_MEMORY_RANGE (0x00100ce0): mag=[9:4], scale=[3:0], ECC=[30].
		// 12G: mag=12, scale=10 -> (12 << 4) | 10 = 0x0ca -> 12288 MiB.
		if got, err := decodeLocalMemoryRangeMiB((12 << 4) | 10); err != nil || got != 12288 {
			t.Fatalf("decodeLocalMemoryRangeMiB(12G) = (%d, %v), want 12288", got, err)
		}
		// 16G with ECC bit 30 set: 16384 * 15 / 16 = 15360 MiB (still -> nextPow2 16384 MiB).
		if got, err := decodeLocalMemoryRangeMiB((1 << 30) | (16 << 4) | 10); err != nil || got != 15360 {
			t.Fatalf("decodeLocalMemoryRangeMiB(16G+ECC) = (%d, %v), want 15360", got, err)
		}
		if _, err := decodeLocalMemoryRangeMiB(0xbadf5040); err == nil {
			t.Fatalf("expected PRI fault error from decodeLocalMemoryRangeMiB")
		}
	})

	t.Run("pmc_boot_42_bus_loss_and_pri_fault_abort_with_zero_writes", func(t *testing.T) {
		bdf, _ := devices.ParsePF("0000:03:00.0")
		cases := []struct {
			name    string
			pmc     uint32
			fbReg   uint32
			wantSub string
		}{
			{"pmc_bus_loss", 0xffffffff, 12288, "PCIe bus loss"},
			{"pmc_pri_fault", 0xbadf1500, 12288, "PRI fault"},
			{"fb_reg_pri_fault", 0x194000a1, 0xbadf5040, "PRI fault"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				fh := sys.NewFakeHost()
				addFakeCard(fh, fakeCardSpec{
					bdf: "0000:03:00.0", deviceID: 0x2783, ariCapable: true,
					resource: makeResourceWithBAR1MiB(256),
				})
				realDir, _ := fh.Realpath("/sys/bus/pci/devices/0000:03:00.0")
				fh.AddFile(filepath.Join(realDir, "resource1_resize"), "0000000000007fc0\n")
				host := &bar1ResizeHost{FakeHost: fh}

				mock := newMockPCIAccessor()
				mock.initCard(bdf, makeXVEConfig(0x0007fc00, 8), map[uint32]uint32{
					booter.RegPMCBoot42: tc.pmc,
					regUsableFBSizeMiB:  tc.fbReg,
				})

				card := InspectCard(host, bdf)
				var out bytes.Buffer
				err := ensurePFBAR1Size(mock, host, config.Default(), &card, fastOpts(&out))
				assertExitCode(t, err, ExitFail)
				if !strings.Contains(err.Error(), tc.wantSub) {
					t.Fatalf("error = %q, want substring %q", err.Error(), tc.wantSub)
				}
				if len(mock.cfgOps) != 0 || len(host.events) != 0 {
					t.Fatalf("must perform ZERO writes on %s, cfgOps=%v events=%v", tc.name, mock.cfgOps, host.events)
				}
			})
		}
	})

	t.Run("fallback_to_saved_FBTotalMiB_when_bar0_unavailable", func(t *testing.T) {
		fh := sys.NewFakeHost()
		addFakeCard(fh, fakeCardSpec{
			bdf: "0000:03:00.0", deviceID: 0x2783, ariCapable: true,
			resource: makeResourceWithBAR1MiB(256),
		})
		realDir, _ := fh.Realpath("/sys/bus/pci/devices/0000:03:00.0")
		fh.AddFile(filepath.Join(realDir, "resource1_resize"), "0000000000007fc0\n")
		fh.AddFileBytes(filepath.Join(realDir, "config"), makeXVEConfig(0x0007fc00, 8), 0o644)

		host := &bar1ResizeHost{FakeHost: fh}
		bdf, _ := devices.ParsePF("0000:03:00.0")
		card := InspectCard(host, bdf)
		card.FBTotalMiB = 12288 // saved live VRAM fallback

		var out bytes.Buffer
		// osPCIAccessor returns errBAR0Unavailable on FakeHost -> falls back to CardInfo.FBTotalMiB!
		if err := ensurePFBAR1Size(osPCIAccessor{}, host, config.Default(), &card, fastOpts(&out)); err != nil {
			t.Fatalf("ensurePFBAR1Size fallback failed: %v", err)
		}
		if !reflect.DeepEqual(host.events, []string{"resource1_resize=14"}) {
			t.Fatalf("events = %v, want [resource1_resize=14]", host.events)
		}
		if card.BAR1Size != 16384<<20 {
			t.Fatalf("BAR1Size = %d MiB, want 16384 MiB", card.BAR1Size>>20)
		}
	})
}

func TestPFBAR1Tier1NativeResource1ResizeAllGens(t *testing.T) {
	cases := []struct {
		name      string
		bdf       string
		devID     uint16
		vramMiB   uint32
		blackwell bool
	}{
		{"ampere_256m_to_16g", "0000:01:00.0", 0x2206, 10240, false},
		{"ada_256m_to_16g", "0000:03:00.0", 0x2783, 12288, false},
		{"blackwell_256m_to_16g", "0000:04:00.0", 0x2d04, 16384, true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fh := sys.NewFakeHost()
			addFakeCard(fh, fakeCardSpec{
				bdf: tc.bdf, deviceID: tc.devID, ariCapable: true,
				resource: makeResourceWithBAR1MiB(256),
			})
			realDir, _ := fh.Realpath("/sys/bus/pci/devices/" + tc.bdf)
			fh.AddFile(filepath.Join(realDir, "resource1_resize"), "0000000000007fc0\n") // 64M..16G (bits 6..14)

			host := &bar1ResizeHost{FakeHost: fh}
			bdf, _ := devices.ParsePF(tc.bdf)

			mock := newMockPCIAccessor()
			var cfgBytes []byte
			if tc.blackwell {
				cfgBytes = makeGB206Config(0x0007fc00, 8, 0x0007fc00, 0xffff0822, 4)
			} else {
				cfgBytes = makeXVEConfig(0x0007fc00, 8)
			}
			mock.initCard(bdf, cfgBytes, map[uint32]uint32{
				booter.RegPMCBoot42: 0x194000a1,
				regUsableFBSizeMiB:  tc.vramMiB,
			})

			card := InspectCard(host, bdf)
			var out bytes.Buffer
			if err := ensurePFBAR1Size(mock, host, config.Default(), &card, fastOpts(&out)); err != nil {
				t.Fatalf("Tier 1 ensurePFBAR1Size failed: %v", err)
			}
			// Zero config writes (0x610 untouched!).
			if len(mock.cfgOps) != 0 {
				t.Fatalf("Tier 1 must NOT write PCI config (0x610 untouched), got %v", mock.cfgOps)
			}
			if !reflect.DeepEqual(host.events, []string{"resource1_resize=14"}) {
				t.Fatalf("Tier 1 events = %v, want [resource1_resize=14]", host.events)
			}
			if card.BAR1Size != 16384<<20 {
				t.Fatalf("BAR1Size = %d MiB, want 16384 MiB", card.BAR1Size>>20)
			}
			if card.PFBAR1Armed0x610 {
				t.Fatalf("Tier 1 must leave PFBAR1Armed0x610=false")
			}
		})
	}
}

func TestPFBAR1Tier2XVE0x610OverrideAndSafety(t *testing.T) {
	t.Run("ampere_and_ada_exact_0x610_formula_for_16g_32g_64g", func(t *testing.T) {
		cases := []struct {
			name        string
			bdf         string
			devID       uint16
			vramMiB     uint32
			stockCap    uint32
			stockMask   string
			wantVal     uint32 // N = log2(targetMiB) - 6
			want610     uint32 // 0x1001 | 0x800 | (N << 7)
			wantIdx     string
			wantBAR1MiB uint64
		}{
			{
				name:        "ampere_early_256m_vbios_12g_to_16g",
				bdf:         "0000:01:00.0",
				devID:       0x2206,
				vramMiB:     12288,
				stockCap:    0x00001c00, // 64M, 128M, 256M only (bits 10..12)
				stockMask:   "00000000000001c0",
				wantVal:     8,
				want610:     0x00001c01, // 0x1001 | 0x800 | (8<<7) = 0x1c01
				wantIdx:     "14",
				wantBAR1MiB: 16384,
			},
			{
				name:        "ampere_modded_3080_20g_to_32g",
				bdf:         "0000:01:00.0",
				devID:       0x2206,
				vramMiB:     20480,      // 0x5000 measured on 3080 20G
				stockCap:    0x00001c00, // 256M stock vBIOS
				stockMask:   "00000000000001c0",
				wantVal:     9,
				want610:     0x00001c81, // 0x1001 | 0x800 | (9<<7) = 0x1c81
				wantIdx:     "15",
				wantBAR1MiB: 32768,
			},
			{
				name:        "ampere_modded_3090_48g_to_64g",
				bdf:         "0000:01:00.0",
				devID:       0x2204,
				vramMiB:     49152,
				stockCap:    0x0007fc00, // up to 16G native
				stockMask:   "0000000000007fc0",
				wantVal:     10,
				want610:     0x00001d01, // 0x1001 | 0x800 | (10<<7) = 0x1d01
				wantIdx:     "16",
				wantBAR1MiB: 65536,
			},
			{
				name:        "ada_modded_4090_48g_to_64g",
				bdf:         "0000:03:00.0",
				devID:       0x2684,
				vramMiB:     49152,
				stockCap:    0x000ffc00, // up to 32G native
				stockMask:   "000000000000ffc0",
				wantVal:     10,
				want610:     0x00001d01, // 0x1001 | 0x800 | (10<<7) = 0x1d01
				wantIdx:     "16",
				wantBAR1MiB: 65536,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				fh := sys.NewFakeHost()
				addFakeCard(fh, fakeCardSpec{
					bdf: tc.bdf, deviceID: tc.devID, ariCapable: true,
					resource: makeResourceWithBAR1MiB(256),
				})
				realDir, _ := fh.Realpath("/sys/bus/pci/devices/" + tc.bdf)
				fh.AddFile(filepath.Join(realDir, "resource1_resize"), tc.stockMask+"\n")

				host := &bar1ResizeHost{FakeHost: fh}
				bdf, _ := devices.ParsePF(tc.bdf)

				baseMock := newMockPCIAccessor()
				baseMock.initCard(bdf, makeXVEConfig(tc.stockCap, 8), map[uint32]uint32{
					booter.RegPMCBoot42: 0x172000a1,
					regUsableFBSizeMiB:  tc.vramMiB,
				})
				dynMock := &xveDynamicMockPCI{
					mockPCIAccessor: baseMock,
					fh:              fh,
					stockCap0xbbc:   tc.stockCap,
				}

				card := InspectCard(host, bdf)
				var out bytes.Buffer
				if err := ensurePFBAR1Size(dynMock, host, config.Default(), &card, fastOpts(&out)); err != nil {
					t.Fatalf("Tier 2 ensurePFBAR1Size failed: %v\nlog:\n%s", err, out.String())
				}

				got610 := binary.LittleEndian.Uint32(baseMock.cfg[bdf][0x610:0x614])
				if got610 != tc.want610 {
					t.Fatalf("0x610 = 0x%08x, want 0x%08x (N=%d)", got610, tc.want610, tc.wantVal)
				}
				if !reflect.DeepEqual(host.events, []string{"resource1_resize=" + tc.wantIdx}) {
					t.Fatalf("events = %v, want [resource1_resize=%s]", host.events, tc.wantIdx)
				}
				if card.BAR1Size != tc.wantBAR1MiB<<20 {
					t.Fatalf("BAR1Size = %d MiB, want %d MiB", card.BAR1Size>>20, tc.wantBAR1MiB)
				}
				if !card.PFBAR1Armed0x610 {
					t.Fatalf("expected PFBAR1Armed0x610=true")
				}
			})
		}
	})

	t.Run("all_S1_through_S6_failures_abort_with_zero_writes", func(t *testing.T) {
		bdf, _ := devices.ParsePF("0000:01:00.0")

		cases := []struct {
			name        string
			mutateCfg   func(cfg []byte)
			mutateClass string
			wantCheck   string
			mustNotRead []int64
		}{
			{
				name: "S1_no_vsec_at_0x600_in_chain",
				mutateCfg: func(cfg []byte) {
					// Point 0x100 directly to 0xbb0, skipping 0x600 (even though 0x600 has bytes!).
					binary.LittleEndian.PutUint32(cfg[0x100:0x104], (0xbb0<<20)|(2<<16)|0x0001)
				},
				wantCheck:   "S1",
				mustNotRead: []int64{0x604, 0x60c, 0x610},
			},
			{
				name: "S2_wrong_vsec_len_at_0x604",
				mutateCfg: func(cfg []byte) {
					binary.LittleEndian.PutUint32(cfg[0x604:0x608], 0x01410001) // len 0x014 != 0x024
				},
				wantCheck:   "S2",
				mustNotRead: []int64{0x60c, 0x610},
			},
			{
				name: "S3_override_unsupported_or_reserved_bits_at_0x60c",
				mutateCfg: func(cfg []byte) {
					binary.LittleEndian.PutUint32(cfg[0x60c:0x610], 0x00001007) // bit 11 clear
				},
				wantCheck:   "S3",
				mustNotRead: []int64{0x610},
			},
			{
				name: "S3_reserved_bit_set_at_0x60c",
				mutateCfg: func(cfg []byte) {
					binary.LittleEndian.PutUint32(cfg[0x60c:0x610], 0x0000180f) // bit 3 reserved!
				},
				wantCheck:   "S3",
				mustNotRead: []int64{0x610},
			},
			{
				name: "S4_nonzero_val_with_en_clear_at_0x610",
				mutateCfg: func(cfg []byte) {
					binary.LittleEndian.PutUint32(cfg[0x610:0x614], 0x00001481) // EN=0, VAL=9 -> unknown stock!
				},
				wantCheck: "S4",
			},
			{
				name: "S4_reserved_bit_set_at_0x610",
				mutateCfg: func(cfg []byte) {
					binary.LittleEndian.PutUint32(cfg[0x610:0x614], 0x00003001) // bit 13 reserved!
				},
				wantCheck: "S4",
			},
			{
				name: "S5_non_xve_rebar_offset",
				mutateCfg: func(cfg []byte) {
					// Relocate ReBAR from 0xbb0 to 0x700.
					binary.LittleEndian.PutUint32(cfg[0x600:0x604], (0x700<<20)|(1<<16)|uint32(extCapIDVSEC))
					binary.LittleEndian.PutUint32(cfg[0x700:0x704], (1<<16)|uint32(extCapIDReBAR))
					binary.LittleEndian.PutUint32(cfg[0x704:0x708], 0x00001c00)
					binary.LittleEndian.PutUint32(cfg[0x708:0x70c], (8<<8)|(1<<5)|1)
				},
				wantCheck: "S5",
			},
			{
				name: "S6_not_type0_endpoint_header_type",
				mutateCfg: func(cfg []byte) {
					cfg[0x0e] = 0x01 // Type 1 bridge header!
				},
				wantCheck: "S6",
			},
			{
				name:        "S6_bridge_class_0604",
				mutateCfg:   func(cfg []byte) {},
				mutateClass: "0x060400\n",
				wantCheck:   "S6",
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				fh := sys.NewFakeHost()
				addFakeCard(fh, fakeCardSpec{
					bdf: "0000:01:00.0", deviceID: 0x2206, ariCapable: true,
					resource: makeResourceWithBAR1MiB(256),
				})
				realDir, _ := fh.Realpath("/sys/bus/pci/devices/0000:01:00.0")
				fh.AddFile(filepath.Join(realDir, "resource1_resize"), "00000000000001c0\n")
				if tc.mutateClass != "" {
					fh.AddFile(filepath.Join(realDir, "class"), tc.mutateClass)
				}
				host := &bar1ResizeHost{FakeHost: fh}

				cfgBytes := makeXVEConfig(0x00001c00, 8)
				tc.mutateCfg(cfgBytes)
				baseMock := newMockPCIAccessor()
				baseMock.initCard(bdf, cfgBytes, map[uint32]uint32{
					booter.RegPMCBoot42: 0x172000a1,
					regUsableFBSizeMiB:  20480,
				})
				dynMock := &xveDynamicMockPCI{
					mockPCIAccessor: baseMock,
					fh:              fh,
					stockCap0xbbc:   0x00001c00,
				}

				card := InspectCard(host, bdf)
				var out bytes.Buffer
				if err := ensurePFBAR1Size(dynMock, host, config.Default(), &card, fastOpts(&out)); err != nil {
					t.Fatalf("failed S-check must abort cleanly (non-fatal), got err: %v", err)
				}
				if len(baseMock.cfgOps) != 0 {
					t.Fatalf("%s must perform ZERO config writes, got %v", tc.name, baseMock.cfgOps)
				}
				if len(host.events) != 0 {
					t.Fatalf("%s must perform ZERO resource1_resize writes, got %v", tc.name, host.events)
				}
				if !strings.Contains(out.String(), tc.wantCheck) {
					t.Fatalf("expected warning naming %s, got:\n%s", tc.wantCheck, out.String())
				}
				for _, forbidden := range tc.mustNotRead {
					for _, gotOff := range dynMock.readOffsets {
						if gotOff == forbidden {
							t.Fatalf("%s violated deferred-read invariant: read config offset 0x%x", tc.name, forbidden)
						}
					}
				}
			})
		}
	})

	t.Run("readback_mismatch_and_resize_error_disarm_and_restore_0x610", func(t *testing.T) {
		bdf, _ := devices.ParsePF("0000:01:00.0")

		t.Run("cap_did_not_widen_restores_0x610", func(t *testing.T) {
			fh := sys.NewFakeHost()
			addFakeCard(fh, fakeCardSpec{
				bdf: "0000:01:00.0", deviceID: 0x2206, ariCapable: true,
				resource: makeResourceWithBAR1MiB(256),
			})
			realDir, _ := fh.Realpath("/sys/bus/pci/devices/0000:01:00.0")
			fh.AddFile(filepath.Join(realDir, "resource1_resize"), "00000000000001c0\n")
			host := &bar1ResizeHost{FakeHost: fh}

			baseMock := newMockPCIAccessor()
			baseMock.initCard(bdf, makeXVEConfig(0x00001c00, 8), map[uint32]uint32{
				booter.RegPMCBoot42: 0x172000a1,
				regUsableFBSizeMiB:  20480,
			})
			dynMock := &xveDynamicMockPCI{
				mockPCIAccessor: baseMock,
				fh:              fh,
				stockCap0xbbc:   0x00001c00,
				suppressWiden:   true, // 0xbbc refuses to widen!
			}

			card := InspectCard(host, bdf)
			var out bytes.Buffer
			if err := ensurePFBAR1Size(dynMock, host, config.Default(), &card, fastOpts(&out)); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			// 0x610 MUST be restored back to stock 0x00001001!
			if got := binary.LittleEndian.Uint32(baseMock.cfg[bdf][0x610:0x614]); got != 0x00001001 {
				t.Fatalf("0x610 not restored on cap mismatch: got 0x%08x, want 0x00001001", got)
			}
			if len(host.events) != 0 {
				t.Fatalf("must NOT write resource1_resize when cap failed to widen, got %v", host.events)
			}
			if !strings.Contains(out.String(), "disarmed=true") {
				t.Fatalf("expected disarmed=true warning, got:\n%s", out.String())
			}
		})

		t.Run("resource1_resize_enospc_restores_0x610", func(t *testing.T) {
			fh := sys.NewFakeHost()
			addFakeCard(fh, fakeCardSpec{
				bdf: "0000:01:00.0", deviceID: 0x2206, ariCapable: true,
				resource: makeResourceWithBAR1MiB(256),
			})
			realDir, _ := fh.Realpath("/sys/bus/pci/devices/0000:01:00.0")
			fh.AddFile(filepath.Join(realDir, "resource1_resize"), "00000000000001c0\n")
			host := &bar1ResizeHost{
				FakeHost:   fh,
				failResize: errors.New("no space left on device"),
			}

			baseMock := newMockPCIAccessor()
			baseMock.initCard(bdf, makeXVEConfig(0x00001c00, 8), map[uint32]uint32{
				booter.RegPMCBoot42: 0x172000a1,
				regUsableFBSizeMiB:  20480,
			})
			dynMock := &xveDynamicMockPCI{
				mockPCIAccessor: baseMock,
				fh:              fh,
				stockCap0xbbc:   0x00001c00,
			}

			card := InspectCard(host, bdf)
			var out bytes.Buffer
			if err := ensurePFBAR1Size(dynMock, host, config.Default(), &card, fastOpts(&out)); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got := binary.LittleEndian.Uint32(baseMock.cfg[bdf][0x610:0x614]); got != 0x00001001 {
				t.Fatalf("0x610 not restored on ENOSPC: got 0x%08x, want 0x00001001", got)
			}
			if card.PFBAR1Armed0x610 {
				t.Fatalf("PFBAR1Armed0x610 must remain false after disarm")
			}
			if !strings.Contains(out.String(), "disarmed=true") {
				t.Fatalf("expected disarmed=true warning, got:\n%s", out.String())
			}
		})
	})

	t.Run("blackwell_never_attempts_0x610_even_when_native_cap_below_target", func(t *testing.T) {
		bdf, _ := devices.ParsePF("0000:04:00.0")
		fh := sys.NewFakeHost()
		addFakeCard(fh, fakeCardSpec{
			bdf: "0000:04:00.0", deviceID: 0x2d04, ariCapable: true,
			resource: makeResourceWithBAR1MiB(256),
		})
		realDir, _ := fh.Realpath("/sys/bus/pci/devices/0000:04:00.0")
		fh.AddFile(filepath.Join(realDir, "resource1_resize"), "0000000000007fc0\n") // max 16G
		host := &bar1ResizeHost{FakeHost: fh}

		baseMock := newMockPCIAccessor()
		// Even if someone had a 32G VRAM Blackwell whose cap stopped at 16G, 0x610 is NEVER touched!
		baseMock.initCard(bdf, makeGB206Config(0x0007fc00, 8, 0x0007fc00, 0xffff0822, 4), map[uint32]uint32{
			booter.RegPMCBoot42: 0x1b6000a1,
			regUsableFBSizeMiB:  32768,
		})
		dynMock := &xveDynamicMockPCI{mockPCIAccessor: baseMock, fh: fh}

		card := InspectCard(host, bdf)
		var out bytes.Buffer
		if err := ensurePFBAR1Size(dynMock, host, config.Default(), &card, fastOpts(&out)); err != nil {
			t.Fatalf("Blackwell skip returned unexpected error: %v", err)
		}
		if len(baseMock.cfgOps) != 0 {
			t.Fatalf("Blackwell MUST NEVER write config (especially 0x610), got %v", baseMock.cfgOps)
		}
		for _, off := range dynMock.readOffsets {
			if off == xve610Reg || off == xve60cReg {
				t.Fatalf("Blackwell MUST NEVER read 0x60c/0x610, read offset 0x%x", off)
			}
		}
		if !strings.Contains(out.String(), "never attempted on Blackwell") {
			t.Fatalf("expected Blackwell refusal log, got:\n%s", out.String())
		}
	})
}

func TestPFBAR1ForeignDeviceRefusalAndMultiHopSwitchWindows(t *testing.T) {
	t.Run("foreign_0x8086_peer_refused_with_zero_writes", func(t *testing.T) {
		bdf, _ := devices.ParsePF("0000:03:00.0")
		fh := sys.NewFakeHost()
		addFakeCard(fh, fakeCardSpec{
			bdf: "0000:03:00.0", deviceID: 0x2783, ariCapable: true,
			resource: makeResourceWithBAR1MiB(256),
		})
		realDir, _ := fh.Realpath("/sys/bus/pci/devices/0000:03:00.0")
		fh.AddFile(filepath.Join(realDir, "resource1_resize"), "0000000000007fc0\n")

		// Add foreign Intel (0x8086) device sharing bus 0000:03.
		foreignReal := "/sys/devices/pci0000:00/0000:00:03.0/0000:03:00.1"
		fh.AddSymlink("/sys/bus/pci/devices/0000:03:00.1", foreignReal)
		fh.AddFile(filepath.Join(foreignReal, "vendor"), "0x8086\n")
		fh.AddFile(filepath.Join(foreignReal, "device"), "0x15fb\n")

		host := &bar1ResizeHost{FakeHost: fh}
		mock := newMockPCIAccessor()
		mock.initCard(bdf, makeXVEConfig(0x0007fc00, 8), map[uint32]uint32{
			booter.RegPMCBoot42: 0x194000a1,
			regUsableFBSizeMiB:  12288,
		})

		card := InspectCard(host, bdf)
		var out bytes.Buffer
		if err := ensurePFBAR1Size(mock, host, config.Default(), &card, fastOpts(&out)); err != nil {
			t.Fatalf("foreign peer on secondary bus should skip PF BAR1 resize cleanly (non-fatal), got err: %v", err)
		}
		if !strings.Contains(out.String(), "0x8086") || !strings.Contains(out.String(), "skipping PF BAR1 resize") {
			t.Fatalf("expected warning naming foreign 0x8086 and skipping PF BAR1 resize, got:\n%s", out.String())
		}
		if len(mock.cfgOps) != 0 || len(host.events) != 0 {
			t.Fatalf("foreign device skip must perform ZERO writes: cfgOps=%v events=%v", mock.cfgOps, host.events)
		}
	})

	t.Run("multi_hop_pcie_switch_64bit_prefetch_window_walk_and_diagnostic", func(t *testing.T) {
		fh := sys.NewFakeHost()
		rootPort := "/sys/devices/pci0000:00/0000:00:01.0"
		plxUp := rootPort + "/0000:01:00.0"
		plxDown := plxUp + "/0000:02:08.0"
		gpuReal := plxDown + "/0000:05:00.0"
		gpuBDF, _ := devices.ParsePF("0000:05:00.0")

		// Program 64-bit prefetchable windows at 0x24/0x28/0x2c:
		//   root port 00:01.0 = 64 GiB @ 0x3800_0000_0000
		//   PLX up    01:00.0 = 512 MiB @ 0x3800_0000_0000 (narrow bottleneck!)
		//   PLX down  02:08.0 = 288 MiB @ 0x3800_0000_0000
		fh.AddFileBytes(filepath.Join(rootPort, "config"), makeBridgeConfigWithPrefetch(0x380000000000, 65536, true), 0o644)
		fh.AddFileBytes(filepath.Join(plxUp, "config"), makeBridgeConfigWithPrefetch(0x380000000000, 512, true), 0o644)
		fh.AddFileBytes(filepath.Join(plxDown, "config"), makeBridgeConfigWithPrefetch(0x380000000000, 288, true), 0o644)
		for _, dir := range []string{rootPort, plxUp, plxDown} {
			fh.AddFile(filepath.Join(dir, "power", "control"), "auto\n")
		}
		fh.AddSymlink("/sys/bus/pci/devices/0000:05:00.0", gpuReal)
		fh.AddFile(filepath.Join(gpuReal, "vendor"), "0x10de\n")
		fh.AddFile(filepath.Join(gpuReal, "device"), "0x2783\n")
		fh.AddFile(filepath.Join(gpuReal, "class"), "0x030000\n")
		fh.AddFile(filepath.Join(gpuReal, "resource"), makeResourceWithBAR1MiB(256))
		fh.AddFile(filepath.Join(gpuReal, "resource1_resize"), "0000000000007fc0\n")

		// Verify top-down multi-hop decode from 0x24/0x28/0x2c.
		wins := inspectUpstreamPrefetchWindows(fh, osPCIAccessor{}, gpuBDF)
		if len(wins) != 3 {
			t.Fatalf("expected 3 upstream bridges, got %d: %+v", len(wins), wins)
		}
		wantBDFs := []string{"0000:00:01.0", "0000:01:00.0", "0000:02:08.0"}
		wantSizes := []uint64{65536, 512, 288}
		for i := range wins {
			if wins[i].BDF.String() != wantBDFs[i] || !wins[i].Enabled || !wins[i].Is64Bit || wins[i].SizeMiB != wantSizes[i] {
				t.Fatalf("bridge[%d] = %+v, want BDF=%s 64bit SizeMiB=%d", i, wins[i], wantBDFs[i], wantSizes[i])
			}
			if wins[i].Base != 0x380000000000 {
				t.Fatalf("bridge[%d].Base = 0x%x, want 0x380000000000", i, wins[i].Base)
			}
		}

		// With narrow intermediate PLX upstream bridge (512 MiB < 16 GiB target),
		// ensurePFBAR1Size must emit an actionable diagnostic and skip with zero writes!
		host := &bar1ResizeHost{FakeHost: fh}
		mock := newMockPCIAccessor()
		mock.initCard(gpuBDF, makeXVEConfig(0x0007fc00, 8), map[uint32]uint32{
			booter.RegPMCBoot42: 0x194000a1,
			regUsableFBSizeMiB:  12288,
		})
		cfg := config.Default()
		cfg.BDFs = []devices.BDF{gpuBDF}
		cfg.VFs = 4
		card := InspectCard(host, gpuBDF)

		var out bytes.Buffer
		if err := ensurePFBAR1Size(mock, host, cfg, &card, fastOpts(&out)); err != nil {
			t.Fatalf("narrow switch window should skip cleanly, got err: %v", err)
		}
		if len(mock.cfgOps) != 0 || len(host.events) != 0 {
			t.Fatalf("narrow intermediate switch must perform ZERO writes: cfgOps=%v events=%v", mock.cfgOps, host.events)
		}
		if !strings.Contains(out.String(), "0000:01:00.0 (512 MiB)") || !strings.Contains(out.String(), "32768 MiB") {
			t.Fatalf("expected actionable diagnostic naming 0000:01:00.0 (512 MiB) and 32768 MiB budget (16G PF + 4x4G VF), got:\n%s", out.String())
		}

		// Now widen the intermediate PLX upstream window to 64 GiB -> Tier 1 resize succeeds!
		fh.AddFileBytes(filepath.Join(plxUp, "config"), makeBridgeConfigWithPrefetch(0x380000000000, 65536, true), 0o644)
		out.Reset()
		if err := ensurePFBAR1Size(mock, host, cfg, &card, fastOpts(&out)); err != nil {
			t.Fatalf("wide switch Tier 1 resize failed: %v", err)
		}
		if !reflect.DeepEqual(host.events, []string{"resource1_resize=14"}) {
			t.Fatalf("wide switch events = %v, want [resource1_resize=14]", host.events)
		}
		if card.BAR1Size != 16384<<20 {
			t.Fatalf("BAR1Size = %d MiB, want 16384 MiB", card.BAR1Size>>20)
		}
	})
}

func TestPFBAR1OrderingBeforeVFBAR1AndSurvivalAcrossArmBRescan(t *testing.T) {
	t.Run("armCardsPreLoad_runs_pf_bar1_before_vf_bar1_on_ada_and_blackwell", func(t *testing.T) {
		adaBDF, _ := devices.ParsePF("0000:03:00.0")
		bwBDF, _ := devices.ParsePF("0000:04:00.0")

		fh := sys.NewFakeHost()
		addFakeCard(fh, fakeCardSpec{
			bdf: "0000:03:00.0", deviceID: 0x2783, hasSRIOV: false, ariCapable: true,
			resource: makeResourceWithBAR1MiB(256),
		})
		addFakeCard(fh, fakeCardSpec{
			bdf: "0000:04:00.0", deviceID: 0x2d04, hasSRIOV: true, totalVFs: 4, hwTotalVFs: 4, ariCapable: true,
			resource: makeResourceWithBAR1MiB(256),
		})
		for _, b := range []string{"0000:03:00.0", "0000:04:00.0"} {
			r, _ := fh.Realpath("/sys/bus/pci/devices/" + b)
			fh.AddFile(filepath.Join(r, "resource1_resize"), "0000000000007fc0\n")
		}

		var order []string
		host := &bar1ResizeHost{
			FakeHost: fh,
			onEvent: func(ev string) {
				order = append(order, ev)
			},
		}
		baseMock := newMockPCIAccessor()
		baseMock.initCard(adaBDF, makeXVEConfig(0x0007fc00, 8), map[uint32]uint32{
			booter.RegPMCBoot42:  0x194000a1,
			regUsableFBSizeMiB:   12288,
			booter.PLMSriovARI:   booter.PLMOpen,
			booter.PLMVFBAR1:     booter.PLMOpen,
			booter.RegHideLatch:  booter.ValHideARI,
			booter.RegVFBAR1Size: 0x02100002,
		})
		baseMock.initCard(bwBDF, makeGB206Config(0x0007fc00, 8, 0x0007fc00, 0xffff0822, 4), map[uint32]uint32{
			booter.RegPMCBoot42: 0x1b6000a1,
			regUsableFBSizeMiB:  16384,
		})
		dynMock := &xveDynamicMockPCI{
			mockPCIAccessor: baseMock,
			fh:              fh,
			onWriteEvent: func(desc string) {
				order = append(order, desc)
			},
		}
		withMockPCIAccessor(t, dynMock)

		cfg := config.Default()
		cfg.BDFs = []devices.BDF{adaBDF, bwBDF}
		cfg.VFs = 4
		cfg.TensorFP32 = false

		// Run Ada first and verify armAdaAmperePreLoad (BAR0 0x088CE0) happens strictly
		// BEFORE ensurePFBAR1SizeWithRestore (resource1_resize), so geforce_sriov_plm's
		// pcie_flr() can never clear Tier 2 0x610 back to 0x1001.
		cardsAda := []CardInfo{InspectCard(host, adaBDF)}
		var out bytes.Buffer
		rescanAda, _, err := armCardsPreLoad(host, cfg, cardsAda, fastOpts(&out))
		if err != nil {
			t.Fatalf("Ada armCardsPreLoad failed: %v", err)
		}
		if !rescanAda[adaBDF] {
			t.Fatalf("expected Arm B rescan=true for Ada ARI/VF-ReBAR")
		}
		if cardsAda[0].BAR1Size != 16384<<20 {
			t.Fatalf("Ada PF BAR1Size = %d MiB, want 16384 MiB", cardsAda[0].BAR1Size>>20)
		}
		pfIdx, vfIdx := -1, -1
		for i, ev := range order {
			if ev == "resource1_resize=14" && pfIdx < 0 {
				pfIdx = i
			}
			if strings.HasPrefix(ev, "bar0[0x088ce0]=") && vfIdx < 0 {
				vfIdx = i
			}
		}
		if pfIdx < 0 || vfIdx < 0 || vfIdx >= pfIdx {
			t.Fatalf("Ada armAdaAmperePreLoad (0x088ce0) must occur strictly before PF BAR1 resize: vfIdx=%d pfIdx=%d order=%v", vfIdx, pfIdx, order)
		}

		// Run Blackwell and verify PF BAR1 resize happens strictly BEFORE VF ReBAR 0x148 write.
		host.events = nil
		order = nil
		cardsBW := []CardInfo{InspectCard(host, bwBDF)}
		rescanBW, _, err := armCardsPreLoad(host, cfg, cardsBW, fastOpts(&out))
		if err != nil {
			t.Fatalf("Blackwell armCardsPreLoad failed: %v", err)
		}
		if !rescanBW[bwBDF] {
			t.Fatalf("expected Arm B rescan=true for Blackwell VF ReBAR")
		}
		if got := binary.LittleEndian.Uint32(baseMock.cfg[bwBDF][0x148:0x14c]); got != 0xffff0c22 {
			t.Fatalf("Blackwell VF ReBAR 0x148 = 0x%08x, want 0xffff0c22 (4 GiB)", got)
		}
		pfIdx, vfIdx = -1, -1
		for i, ev := range order {
			if ev == "resource1_resize=14" && pfIdx < 0 {
				pfIdx = i
			}
			if strings.HasPrefix(ev, "cfg[0x148]=") && vfIdx < 0 {
				vfIdx = i
			}
		}
		if pfIdx < 0 || vfIdx < 0 || pfIdx >= vfIdx {
			t.Fatalf("Blackwell PF BAR1 resize must occur strictly before VF ReBAR 0x148: pfIdx=%d vfIdx=%d order=%v", pfIdx, vfIdx, order)
		}
	})

	t.Run("arm_b_rescan_reversion_reapplies_pf_bar1_before_driver_bind", func(t *testing.T) {
		adaBDF, _ := devices.ParsePF("0000:03:00.0")
		fh := sys.NewFakeHost()
		addFakeCard(fh, fakeCardSpec{
			bdf: "0000:03:00.0", deviceID: 0x2783, hasSRIOV: false, ariCapable: true,
			resource: makeResourceWithBAR1MiB(256),
		})
		realDir, _ := fh.Realpath("/sys/bus/pci/devices/0000:03:00.0")
		fh.AddFile(filepath.Join(realDir, "resource1_resize"), "0000000000007fc0\n")
		wireStandardExecHandler(fh, map[string][]string{
			"0000:03:00.0": {"0000:03:00.4", "0000:03:00.5", "0000:03:00.6", "0000:03:00.7"},
		})

		// Simulate Arm B rescan reverting PF BAR1 back to 256 MiB!
		host := &bar1ResizeHost{
			FakeHost:       fh,
			lockDir:        t.TempDir(),
			revertOnRescan: true,
			revertMiB:      256,
		}
		origExec := fh.ExecHandler
		fh.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			if name == "modprobe" && len(args) > 0 && args[0] == "nvidia" {
				host.recordEvent("modprobe nvidia")
			}
			return origExec(name, args)
		}
		mock := newMockPCIAccessor()
		mock.initCard(adaBDF, makeXVEConfig(0x0007fc00, 8), map[uint32]uint32{
			booter.RegPMCBoot42:  0x194000a1,
			regUsableFBSizeMiB:   12288,
			booter.PLMSriovARI:   booter.PLMOpen,
			booter.PLMVFBAR1:     booter.PLMOpen,
			booter.RegHideLatch:  booter.ValHideARI,
			booter.RegVFBAR1Size: 0x02100002,
		})
		withMockPCIAccessor(t, mock)

		cfg := config.Default()
		cfg.BDFs = []devices.BDF{adaBDF}
		cfg.VFs = 4
		cfg.TensorFP32 = false

		var out bytes.Buffer
		opts := fastOpts(&out)
		opts.Stage = StageBeforeDaemons
		if err := Run(context.Background(), host, cfg, opts); err != nil {
			t.Fatalf("Run failed: %v\nlog:\n%s", err, out.String())
		}

		// Exact sequence must be:
		//   1. Pre-load PF BAR1 resize: resource1_resize=14
		//   2. Arm B rescan (reverts BAR1 -> 256 MiB): rescan=1
		//   3. Post-rescan verifyPFBAR1AfterRescan re-applies: resource1_resize=14
		//   4. Driver load: modprobe nvidia
		wantEvents := []string{"resource1_resize=14", "rescan=1", "resource1_resize=14", "modprobe nvidia"}
		if !reflect.DeepEqual(host.events, wantEvents) {
			t.Fatalf("event sequence = %v, want %v\nlog:\n%s", host.events, wantEvents, out.String())
		}
		if gotBytes, ok := readBAR1SizeBytes(host, adaBDF); !ok || gotBytes != 16384<<20 {
			t.Fatalf("final BAR1 size = %d MiB (ok=%v), want 16384 MiB", gotBytes>>20, ok)
		}
		if !strings.Contains(out.String(), "PCI rescan reverted PF BAR1 to 256 MiB") {
			t.Fatalf("expected reversion recovery warning in log:\n%s", out.String())
		}
	})
}

// Regression tests for AMP-P1-1:
//  1. armAdaAmperePreLoad (geforce_sriov_plm pcie_flr) MUST run strictly BEFORE
//     ensurePFBAR1SizeWithRestore so FLR never clears Tier 2 0x610 back to 0x1001.
//  2. verifyPFBAR1AfterRescan MUST verify PCI config 0x610 FB_SIZE_OVERRIDE_EN
//     (bit 11 = 0x800) when PFBAR1Armed0x610=true so stale cached sysfs resource
//     (e.g. HasSRIOV=true with no PCI rescan) can never mask a disarmed 0x610.
func TestAMPP1_1_PLMOrderingAndVerify0x610(t *testing.T) {
	t.Run("plm_flr_runs_strictly_before_tier2_0x610_pf_bar1_resize", func(t *testing.T) {
		ampBDF, _ := devices.ParsePF("0000:01:00.0")
		const stockCap256MiB uint32 = 0x00001c00 // 64/128/256 MiB only (needs Tier 2 0x610 for 16 GiB)

		fh := sys.NewFakeHost()
		addFakeCard(fh, fakeCardSpec{
			bdf: ampBDF.String(), deviceID: 0x2206, hasSRIOV: true, totalVFs: 4, hwTotalVFs: 4, ariCapable: true,
			resource: makeResourceWithBAR1MiB(256),
		})
		realDir, _ := fh.Realpath("/sys/bus/pci/devices/" + ampBDF.String())
		fh.AddFile(filepath.Join(realDir, "resource1_resize"), "00000000000001c0\n")

		var order []string
		host := &bar1ResizeHost{
			FakeHost: fh,
			onEvent: func(ev string) {
				order = append(order, ev)
			},
		}

		baseMock := newMockPCIAccessor()
		baseMock.initCard(ampBDF, makeXVEConfig(stockCap256MiB, 8), map[uint32]uint32{
			booter.RegPMCBoot42:    0x172000a1, // GA102
			regUsableFBSizeMiB:     10240,      // 10 GiB -> nextPow2 = 16 GiB (idx=14, N=8, 0x610=0x1c01)
			booter.PLMFeatOvr:      0xffffff8f, // cold-locked -> triggers geforce_sriov_plm + pcie_flr()
			booter.RegFeatReadout1: 0x00410080, // cold half-rate
		})
		baseMock.onBAR0Write = func(_ devices.BDF, _, _ uint32, regs map[uint32]uint32) {
			if regs[booter.RegSpeedSelect0] == booter.ValSpeedSelect0Full &&
				regs[booter.RegSpeedSelect1] == booter.ValSpeedSelect1Full {
				regs[booter.RegFeatReadout1] = 0x00000000
			}
		}
		dynMock := &xveDynamicMockPCI{
			mockPCIAccessor: baseMock,
			fh:              fh,
			stockCap0xbbc:   stockCap256MiB,
			onWriteEvent: func(desc string) {
				order = append(order, desc)
			},
		}
		withMockPCIAccessor(t, dynMock)
		withMockPLMBooterPreparer(t, mockPLMBooterPreparer{
			info: booter.GspImageInfo{
				Path:   "/lib/firmware/geforce-sriov/booter/gsp_ga10x.bin",
				Source: "/lib/firmware/nvidia/620.70.04/gsp_ga10x.bin",
				Size:   18262168,
			},
		})

		fh.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			switch {
			case name == "modinfo" && len(args) == 1 && args[0] == "geforce_sriov_plm":
				return sys.ExecResult{Stdout: "filename: /lib/modules/test/updates/dkms/geforce_sriov_plm.ko\n"}, nil
			case name == "modprobe" && len(args) >= 1 && args[0] == "geforce_sriov_plm":
				order = append(order, "plm_flr")
				// Model real hardware pcie_flr() in plm_tx.c: resets 0x610 back to 0x1001
				// and collapses 0xbbc back to stock 256 MiB, while opening FEAT_OVR PLM.
				binary.LittleEndian.PutUint32(baseMock.cfg[ampBDF][xve610Reg:xve610Reg+4], 0x00001001)
				binary.LittleEndian.PutUint32(baseMock.cfg[ampBDF][xveReBARBar1Cap:xveReBARBar1Cap+4], stockCap256MiB)
				fh.AddFile(filepath.Join(realDir, "resource1_resize"), "00000000000001c0\n")
				baseMock.bar0[ampBDF][booter.PLMFeatOvr] = booter.PLMOpen
				return sys.ExecResult{}, nil
			case name == "modprobe" && reflect.DeepEqual(args, []string{"-r", "geforce_sriov_plm"}):
				return sys.ExecResult{}, nil
			default:
				return sys.ExecResult{}, nil
			}
		}

		// Silent desync trigger: HasSRIOV=true, ari=off, vf_bar1=off, tensor_fp32=on.
		cfg := config.Default()
		cfg.BDFs = []devices.BDF{ampBDF}
		cfg.VFs = 4
		cfg.ARI = false
		cfg.VFBAR1 = config.VFBAR1Off
		cfg.TensorFP32 = true

		cards := []CardInfo{InspectCard(host, ampBDF)}
		var out bytes.Buffer
		rescan, _, err := armCardsPreLoad(host, cfg, cards, fastOpts(&out))
		if err != nil {
			t.Fatalf("armCardsPreLoad failed: %v\nlog:\n%s", err, out.String())
		}
		if rescan[ampBDF] {
			t.Fatalf("expected rescan=false for HasSRIOV=true + ari=off + vf_bar1=off + tensor_fp32=on")
		}
		if !cards[0].PFBAR1Armed0x610 {
			t.Fatalf("expected PFBAR1Armed0x610=true after Tier 2 resize")
		}
		if cards[0].BAR1Size != 16384<<20 {
			t.Fatalf("BAR1Size = %d MiB, want 16384 MiB", cards[0].BAR1Size>>20)
		}
		// 0x610 MUST still have FB_SIZE_OVERRIDE_EN (bit 11) + N=8 (0x1c01) set!
		got610 := binary.LittleEndian.Uint32(baseMock.cfg[ampBDF][xve610Reg : xve610Reg+4])
		if got610 != 0x00001c01 {
			t.Fatalf("PCI config 0x610 = 0x%08x after armCardsPreLoad, want 0x00001c01 (PLM FLR must not wipe 0x610)", got610)
		}

		plmIdx, cfg610Idx, resizeIdx := -1, -1, -1
		for i, ev := range order {
			if ev == "plm_flr" && plmIdx < 0 {
				plmIdx = i
			}
			if strings.HasPrefix(ev, "cfg[0x610]=") && cfg610Idx < 0 {
				cfg610Idx = i
			}
			if ev == "resource1_resize=14" && resizeIdx < 0 {
				resizeIdx = i
			}
		}
		if plmIdx < 0 || cfg610Idx < 0 || resizeIdx < 0 {
			t.Fatalf("missing expected events: plmIdx=%d cfg610Idx=%d resizeIdx=%d order=%v", plmIdx, cfg610Idx, resizeIdx, order)
		}
		if !(plmIdx < cfg610Idx && cfg610Idx < resizeIdx) {
			t.Fatalf("expected plm_flr < cfg[0x610] < resource1_resize=14, got plmIdx=%d cfg610Idx=%d resizeIdx=%d order=%v",
				plmIdx, cfg610Idx, resizeIdx, order)
		}
	})

	t.Run("verifyPFBAR1AfterRescan_rearms_disarmed_0x610_despite_stale_sysfs_resource", func(t *testing.T) {
		ampBDF, _ := devices.ParsePF("0000:01:00.0")
		const stockCap256MiB uint32 = 0x00001c00

		fh := sys.NewFakeHost()
		// Sysfs resource is STALE at 16 GiB (no PCI rescan ran), while hardware 0x610
		// was cleared to stock 0x1001 and 0xbbc collapsed to 256 MiB!
		addFakeCard(fh, fakeCardSpec{
			bdf: ampBDF.String(), deviceID: 0x2206, hasSRIOV: true, totalVFs: 4, hwTotalVFs: 4,
			resource: makeResourceWithBAR1MiB(16384),
		})
		realDir, _ := fh.Realpath("/sys/bus/pci/devices/" + ampBDF.String())
		fh.AddFile(filepath.Join(realDir, "resource1_resize"), "00000000000001c0\n")

		host := &bar1ResizeHost{FakeHost: fh}
		baseMock := newMockPCIAccessor()
		baseMock.initCard(ampBDF, makeXVEConfig(stockCap256MiB, 8), map[uint32]uint32{
			booter.RegPMCBoot42: 0x172000a1,
			regUsableFBSizeMiB:  10240,
		})
		dynMock := &xveDynamicMockPCI{
			mockPCIAccessor: baseMock,
			fh:              fh,
			stockCap0xbbc:   stockCap256MiB,
		}

		card := InspectCard(host, ampBDF)
		card.PFBAR1TargetMiB = 16384
		card.PFBAR1Armed0x610 = true

		cfg := config.Default()
		cfg.BDFs = []devices.BDF{ampBDF}
		cfg.VFs = 4

		var out bytes.Buffer
		if err := verifyPFBAR1AfterRescan(dynMock, host, cfg, &card, fastOpts(&out)); err != nil {
			t.Fatalf("verifyPFBAR1AfterRescan failed: %v\nlog:\n%s", err, out.String())
		}
		got610 := binary.LittleEndian.Uint32(baseMock.cfg[ampBDF][xve610Reg : xve610Reg+4])
		if got610 != 0x00001c01 {
			t.Fatalf("0x610 = 0x%08x, want 0x00001c01 (re-armed)", got610)
		}
		if !card.PFBAR1Armed0x610 {
			t.Fatalf("expected PFBAR1Armed0x610=true after re-arm")
		}
		if !reflect.DeepEqual(host.events, []string{"resource1_resize=14"}) {
			t.Fatalf("expected resource1_resize=14 re-applied, got %v", host.events)
		}
		if !strings.Contains(out.String(), "lost FB_SIZE_OVERRIDE_EN") {
			t.Fatalf("expected disarmed 0x610 warning in log:\n%s", out.String())
		}

		// Second call when 0x610 IS armed must be a clean no-op with zero writes.
		host.events = nil
		out.Reset()
		if err := verifyPFBAR1AfterRescan(dynMock, host, cfg, &card, fastOpts(&out)); err != nil {
			t.Fatalf("second verifyPFBAR1AfterRescan failed: %v", err)
		}
		if len(host.events) != 0 {
			t.Fatalf("expected zero resize writes when 0x610 is already armed, got %v", host.events)
		}
		if !strings.Contains(out.String(), "verified PF BAR1 16384 MiB survived") {
			t.Fatalf("expected clean survival log when 0x610 armed:\n%s", out.String())
		}
	})
}
