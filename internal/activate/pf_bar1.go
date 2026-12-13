// SPDX-License-Identifier: MIT
// Originally developed for geforce-sriov (https://github.com/noon-at-cgn/geforce-sriov).
// If you copy or adapt this two-tier driverless PF BAR1 resize mechanism, please credit https://github.com/noon-at-cgn/geforce-sriov.
//
// Runtime-derived two-tier driverless PF BAR1 resize for Ampere, Ada, and
// Blackwell NVIDIA GPUs.
//
// Design, S1-S6 XVE structural safety checks, 0x610 FB_SIZE_OVERRIDE RMW
// semantics, and multi-hop 64-bit prefetchable bridge-window decoding are
// adapted from noon-at-cgn/geforce-bar1-resize (scripts/geforce-bar1-resize
// and kernel/gbr_layout/gbr_layout.c).
//
// Zero static PCI-ID -> VRAM or PCI-ID -> BAR1 lookup tables are used:
//   - Live VRAM is read from BAR0 NV_USABLE_FB_SIZE_IN_MB (0x001183a4,
//     NV_PGC6_AON_SECURE_SCRATCH_GROUP_42, verified across GA102..GA107,
//     AD102..AD107, GH100, and GB100..GB20C in NVIDIA open-gpu-kernel-modules
//     kern_mem_sys_ga102.c and Linux nouveau ga102.c/gb202.c), falling back
//     to NV_PFB_PRI_MMU_LOCAL_MEMORY_RANGE (0x00100ce0) and then CardInfo.FBTotalMiB.
//   - Target BAR1 is nextPow2MiB(actualVRAMMiB).
//   - Tier 1 (all gens): native kernel resource1_resize when cap 0x0015 already
//     advertises a rung >= targetBAR1MiB.
//   - Tier 2 (Ampere & Ada ONLY; never Blackwell): S1-S6-gated RMW arming of
//     config 0x610 (0x800 | (N << 7), mask 0x0f80, N = log2(targetMiB) - 6)
//     with mandatory latch, capability-widening, and readback verification plus
//     disarm/restore on any mismatch.
package activate

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math/bits"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/noon-at-cgn/geforce-sriov/internal/booter"
	"github.com/noon-at-cgn/geforce-sriov/internal/config"
	"github.com/noon-at-cgn/geforce-sriov/internal/devices"
	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
)

const (
	// PCIe extended capability IDs.
	extCapIDVSEC  uint16 = 0x000b // PCI_EXT_CAP_ID_VNDR
	extCapIDReBAR uint16 = 0x0015 // PCI_EXT_CAP_ID_REBAR

	// PCI header and Type 1 bridge 64-bit prefetchable window config offsets
	// (matching PCI-to-PCI Bridge Architecture Spec & gbr_layout.c).
	pciHeaderTypeReg      int64 = 0x0e
	pciPrefMemoryBaseReg  int64 = 0x24 // [15:4] base[31:20], [31:20] limit[31:20], low nibbles=1 for 64-bit
	pciPrefBaseUpper32Reg int64 = 0x28 // base[63:32]
	pciPrefLimUpper32Reg  int64 = 0x2c // limit[63:32]

	// NVIDIA XVE VSEC (0x600..0x623) and ReBAR (0xbb0) offsets and bitmasks
	// verified verbatim from noon-at-cgn/geforce-bar1-resize (xve_check / run_card).
	xveVSECOff       int64  = 0x600
	xveVSECHdrOff    int64  = 0x604
	xve60cReg        int64  = 0x60c
	xve610Reg        int64  = 0x610
	xveReBAROff      int64  = 0xbb0
	xveReBARBar1Cap  int64  = 0xbbc
	xve60cReserved   uint32 = 0xffffe7f8 // S3: bits outside {0,1,2,11,12} must be 0
	xve60cOverrideEn uint32 = 1 << 11    // S3: FB_SIZE_OVERRIDE supported bit
	xve610Reserved   uint32 = 0xffffe07c // S4: bits [6:2] and [31:13] must be 0
	xve610FieldMask  uint32 = 0x00000f80 // bits [11:7] only (preserves bit 12 GEN3 and bit 0 GEN2)
	xve610EnableBit  uint32 = 1 << 11    // FB_SIZE_OVERRIDE_EN (0x800)

	// Hardware BAR0 live VRAM registers (VBIOS Devinit-populated, driverless):
	//   - Primary (GA102..GA107, AD102..AD107, GH100, GB100..GB20C):
	//     NV_USABLE_FB_SIZE_IN_MB (NV_PGC6_AON_SECURE_SCRATCH_GROUP_42 = 0x001183a4),
	//     raw uint32 in MiB.
	//   - Fallback (TU10x / GA100 when 0x001183a4 reads 0):
	//     NV_PFB_PRI_MMU_LOCAL_MEMORY_RANGE (0x00100ce0), mag=[9:4], scale=[3:0],
	//     ECC enable=[30].
	regUsableFBSizeMiB  uint32 = 0x001183a4
	regLocalMemoryRange uint32 = 0x00100ce0

	pfBAR1MinMiB          uint64 = 64     // 64 MiB << 0 (N = 0, resource1_resize idx = 6)
	pfBAR1MaxMiB          uint64 = 524288 // 64 MiB << 13 = 512 GiB (N = 13, idx = 19)
	pfBAR1MaxOverrideN    uint   = 13
	defaultStockVFBAR1MiB uint64 = 256
)

// extCapEntry describes one PCIe extended capability reached by walking 0x100+.
type extCapEntry struct {
	Offset int64
	Header uint32
}

func (e extCapEntry) ID() uint16     { return uint16(e.Header & 0xffff) }
func (e extCapEntry) Version() uint8 { return uint8((e.Header >> 16) & 0xf) }

// rebarBAREntry describes the discovered PCI_EXT_CAP_ID_REBAR (0x0015) entry for a BAR.
type rebarBAREntry struct {
	CapBase int64 // Extended capability header offset (e.g. 0xbb0 on Ampere/Ada, 0x134 on GB206)
	CapOff  int64 // Capability dword offset (e.g. 0xbbc / 0x138)
	CtrlOff int64 // Control dword offset (e.g. 0xbc0 / 0x13c)
}

// xveCheckResult captures the read-only S1-S6 structural check outcome from geforce-bar1-resize.
type xveCheckResult struct {
	OK         bool
	FailCheck  string // e.g. "S1", "S2", ..., "S6"
	FailReason string
	Val610     uint32
	Read610    bool
}

// BridgePrefetchWindow describes one upstream PCIe bridge's live 64-bit
// prefetchable memory window decoded from config offsets 0x24/0x28/0x2c.
type BridgePrefetchWindow struct {
	BDF      devices.BDF
	Dir      string
	Readable bool
	Enabled  bool
	Is64Bit  bool
	Base     uint64
	Limit    uint64
	SizeMiB  uint64
}

// PrefetchWindowAssessment summarizes the multi-hop upstream PCIe bridge
// prefetchable window walk from root port down to the PF's immediate parent.
type PrefetchWindowAssessment struct {
	Bridges            []BridgePrefetchWindow
	BehindSwitch       bool // len(Bridges) > 1 (PCIe switch / PLX riser present)
	MinWindowMiB       uint64
	MinIntermediateMiB uint64 // Smallest enabled window above the immediate parent bridge
	RequiredMiB        uint64 // targetPFBAR1MiB + totalVFs * vfBAR1MiB
	NeedsExpansion     bool
	NarrowBridges      []BridgePrefetchWindow
}

// nextPow2MiB returns the smallest power of two >= vramMiB in [64 MiB .. 512 GiB],
// matching geforce-bar1-resize's 64 MiB << N (N = 0..13) ladder.
// Returns 0 if vramMiB is 0 or exceeds 512 GiB (524288 MiB).
func nextPow2MiB(vramMiB uint64) uint64 {
	if vramMiB == 0 || vramMiB > pfBAR1MaxMiB {
		return 0
	}
	if vramMiB <= pfBAR1MinMiB {
		return pfBAR1MinMiB
	}
	if vramMiB&(vramMiB-1) == 0 {
		return vramMiB
	}
	return uint64(1) << bits.Len64(vramMiB-1)
}

// decodeUsableFBSizeMiB validates and decodes BAR0 NV_USABLE_FB_SIZE_IN_MB (0x001183a4).
// Returns (0, nil) when the register reads 0 (absent/unpopulated on pre-GA102 chips).
func decodeUsableFBSizeMiB(regVal uint32) (uint64, error) {
	if regVal == 0xffffffff {
		return 0, fmt.Errorf("NV_USABLE_FB_SIZE_IN_MB (0x%06x) read 0xffffffff (bus loss)", regUsableFBSizeMiB)
	}
	if booter.IsPRIFault(regVal) {
		return 0, fmt.Errorf("NV_USABLE_FB_SIZE_IN_MB (0x%06x) returned PRI fault 0x%08x", regUsableFBSizeMiB, regVal)
	}
	if regVal == 0 {
		return 0, nil
	}
	mib := uint64(regVal)
	if mib < pfBAR1MinMiB || mib > pfBAR1MaxMiB {
		return 0, fmt.Errorf("NV_USABLE_FB_SIZE_IN_MB (0x%06x) value %d MiB out of plausible range [%d..%d]",
			regUsableFBSizeMiB, mib, pfBAR1MinMiB, pfBAR1MaxMiB)
	}
	return mib, nil
}

// decodeLocalMemoryRangeMiB decodes BAR0 NV_PFB_PRI_MMU_LOCAL_MEMORY_RANGE (0x00100ce0)
// per NVIDIA kmemsysReadUsableFbSize_GP102 / Linux nouveau gp102_fb_vidmem_size:
// lowerMag = bits[9:4], lowerScale = bits[3:0], sizeMiB = lowerMag << lowerScale,
// with ECC mode (bit 30) applying * 15 / 16.
func decodeLocalMemoryRangeMiB(regVal uint32) (uint64, error) {
	if regVal == 0xffffffff {
		return 0, fmt.Errorf("NV_PFB_PRI_MMU_LOCAL_MEMORY_RANGE (0x%06x) read 0xffffffff (bus loss)", regLocalMemoryRange)
	}
	if booter.IsPRIFault(regVal) {
		return 0, fmt.Errorf("NV_PFB_PRI_MMU_LOCAL_MEMORY_RANGE (0x%06x) returned PRI fault 0x%08x", regLocalMemoryRange, regVal)
	}
	if regVal == 0 {
		return 0, nil
	}
	mag := uint64((regVal >> 4) & 0x3f)
	scale := uint64(regVal & 0x0f)
	if mag == 0 {
		return 0, nil
	}
	sizeMiB := mag << scale
	if regVal&(1<<30) != 0 {
		sizeMiB = (sizeMiB / 16) * 15
	}
	if sizeMiB < pfBAR1MinMiB || sizeMiB > pfBAR1MaxMiB {
		return 0, fmt.Errorf("NV_PFB_PRI_MMU_LOCAL_MEMORY_RANGE (0x%06x) decoded %d MiB out of range", regLocalMemoryRange, sizeMiB)
	}
	return sizeMiB, nil
}

// decodeBridgePrefetchWindow decodes a Type 1 PCI-to-PCI bridge's prefetchable
// memory window from config dwords at 0x24, 0x28, and 0x2c (matching gbr_layout.c
// rl_pref_decode).
func decodeBridgePrefetchWindow(reg24, reg28, reg2c uint32) (enabled, is64 bool, base, limit, sizeMiB uint64) {
	if reg24 == 0xffffffff {
		return false, false, 0, 0, 0
	}
	if reg24 == 0 && reg28 == 0 && reg2c == 0 {
		return false, false, 0, 0, 0
	}
	is64 = (reg24&0x000f) == 0x1 && ((reg24>>16)&0x000f) == 0x1
	base = uint64((reg24>>4)&0xfff) << 20
	limit = (uint64((reg24>>20)&0xfff) << 20) | 0xfffff
	if is64 {
		base |= uint64(reg28) << 32
		limit |= uint64(reg2c) << 32
	}
	if limit < base {
		return false, is64, base, limit, 0
	}
	span := limit - base + 1
	return true, is64, base, limit, span >> 20
}

// inspectUpstreamPrefetchWindows walks every upstream PCIe bridge ancestor of
// bdf (top-down from root port to immediate parent downstream port via
// pciAncestorBridges) and decodes each bridge's live 64-bit prefetchable memory
// window from config offsets 0x24, 0x28, and 0x2c.
func inspectUpstreamPrefetchWindows(host sys.Host, acc pciAccessor, bdf devices.BDF) []BridgePrefetchWindow {
	return inspectUpstreamPrefetchWindowsWithFallback(host, acc, bdf, "")
}

func inspectUpstreamPrefetchWindowsWithFallback(host sys.Host, acc pciAccessor, bdf devices.BDF, fallbackBridgeDir string) []BridgePrefetchWindow {
	if acc == nil {
		acc = osPCIAccessor{}
	}
	bridgeDirs := pciAncestorBridges(host, bdf, fallbackBridgeDir)
	out := make([]BridgePrefetchWindow, 0, len(bridgeDirs))
	for _, dir := range bridgeDirs {
		brBDF, err := devices.ParseBDF(filepath.Base(dir))
		if err != nil {
			continue
		}
		w := BridgePrefetchWindow{
			BDF: brBDF,
			Dir: dir,
		}
		raw, err := readBridgePrefetchRegs(host, acc, brBDF, dir)
		if err != nil {
			out = append(out, w)
			continue
		}
		w.Readable = true
		reg24 := binary.LittleEndian.Uint32(raw[0:4])
		reg28 := binary.LittleEndian.Uint32(raw[4:8])
		reg2c := binary.LittleEndian.Uint32(raw[8:12])
		w.Enabled, w.Is64Bit, w.Base, w.Limit, w.SizeMiB = decodeBridgePrefetchWindow(reg24, reg28, reg2c)
		out = append(out, w)
	}
	return out
}

func readBridgePrefetchRegs(host sys.Host, acc pciAccessor, brBDF devices.BDF, bridgeDir string) ([]byte, error) {
	if raw, err := acc.ReadConfig(host, brBDF, pciPrefMemoryBaseReg, 12); err == nil && len(raw) == 12 {
		return raw, nil
	}
	// Fallback for FakeHost trees where bridge config lives under /sys/devices/.../<brBDF>/config
	// without a /sys/bus/pci/devices/<brBDF> symlink.
	cfg, err := host.ReadFile(filepath.Join(bridgeDir, "config"))
	if err != nil || int64(len(cfg)) < pciPrefMemoryBaseReg+12 {
		if err == nil {
			err = fmt.Errorf("bridge config too short (%d bytes)", len(cfg))
		}
		return nil, err
	}
	out := make([]byte, 12)
	copy(out, cfg[pciPrefMemoryBaseReg:pciPrefMemoryBaseReg+12])
	return out, nil
}

// assessUpstreamPrefetchWindows evaluates upstream bridge windows against the
// total required 64-bit prefetchable MMIO budget (targetPFBAR1MiB + totalVFs*vfBAR1MiB).
func assessUpstreamPrefetchWindows(host sys.Host, acc pciAccessor, bdf devices.BDF, fallbackBridgeDir string, requiredMiB uint64) PrefetchWindowAssessment {
	bridges := inspectUpstreamPrefetchWindowsWithFallback(host, acc, bdf, fallbackBridgeDir)
	assess := PrefetchWindowAssessment{
		Bridges:      bridges,
		BehindSwitch: len(bridges) > 1,
		RequiredMiB:  requiredMiB,
	}
	for i, b := range bridges {
		if !b.Enabled {
			continue
		}
		if assess.MinWindowMiB == 0 || b.SizeMiB < assess.MinWindowMiB {
			assess.MinWindowMiB = b.SizeMiB
		}
		if i < len(bridges)-1 {
			if assess.MinIntermediateMiB == 0 || b.SizeMiB < assess.MinIntermediateMiB {
				assess.MinIntermediateMiB = b.SizeMiB
			}
		}
		if requiredMiB > 0 && b.SizeMiB < requiredMiB {
			assess.NeedsExpansion = true
			assess.NarrowBridges = append(assess.NarrowBridges, b)
		}
	}
	return assess
}

// walkExtCaps walks the PCIe extended capability linked list starting at 0x100
// (matching geforce-bar1-resize ecap_list: max 128 hops, stops on 0, 0xffffffff,
// cycle, or next < 0x100).
func walkExtCaps(acc pciAccessor, host sys.Host, bdf devices.BDF) []extCapEntry {
	var out []extCapEntry
	visited := make(map[int64]bool)
	pos := int64(0x100)
	for guard := 0; guard < 128 && pos >= 0x100 && pos+4 <= 0x1000; guard++ {
		if visited[pos] {
			break
		}
		visited[pos] = true
		hdr, err := readConfigU32(acc, host, bdf, pos)
		if err != nil || hdr == 0 || hdr == 0xffffffff {
			break
		}
		out = append(out, extCapEntry{Offset: pos, Header: hdr})
		next := int64((hdr >> 20) & 0xffc)
		if next < 0x100 {
			break
		}
		pos = next
	}
	return out
}

func findExtCapInChain(chain []extCapEntry, wantID uint16) (extCapEntry, bool) {
	for _, e := range chain {
		if e.ID() == wantID {
			return e, true
		}
	}
	return extCapEntry{}, false
}

func findExtCapAtOffset(chain []extCapEntry, off int64) (extCapEntry, bool) {
	for _, e := range chain {
		if e.Offset == off {
			return e, true
		}
	}
	return extCapEntry{}, false
}

// findReBAREntry locates PCI_EXT_CAP_ID_REBAR (0x0015) in chain and walks its
// NBAR [capability, control] pairs to find the entry for barIdx (matching
// geforce-bar1-resize rebar_entry).
func findReBAREntry(acc pciAccessor, host sys.Host, bdf devices.BDF, chain []extCapEntry, barIdx uint32) (rebarBAREntry, bool) {
	capHdr, ok := findExtCapInChain(chain, extCapIDReBAR)
	if !ok {
		return rebarBAREntry{}, false
	}
	ctrl0, err := readConfigU32(acc, host, bdf, capHdr.Offset+8)
	if err != nil || ctrl0 == 0xffffffff {
		return rebarBAREntry{}, false
	}
	nEntries := int((ctrl0 >> 5) & 0x7)
	if nEntries == 0 || nEntries > 6 {
		return rebarBAREntry{}, false
	}
	for i := 0; i < nEntries; i++ {
		capOff := capHdr.Offset + 4 + int64(8*i)
		ctrlOff := capHdr.Offset + 8 + int64(8*i)
		ctrl, err := readConfigU32(acc, host, bdf, ctrlOff)
		if err != nil || ctrl == 0xffffffff {
			return rebarBAREntry{}, false
		}
		if (ctrl & 0x7) == barIdx {
			return rebarBAREntry{
				CapBase: capHdr.Offset,
				CapOff:  capOff,
				CtrlOff: ctrlOff,
			}, true
		}
	}
	return rebarBAREntry{}, false
}

// rebarCapSizeMask extracts the power-of-two size bitmask from a PCI_REBAR_CAP
// dword (bits [31:4] -> bit k represents 1 MiB << k, matching geforce-bar1-resize
// cap_max_mib / CAPBIT = idx + 4).
func rebarCapSizeMask(capReg uint32) uint64 {
	return uint64(capReg >> 4)
}

func maxMiBFromSizeMask(mask uint64) uint64 {
	if mask == 0 {
		return 0
	}
	hi := bits.Len64(mask) - 1
	if hi >= 64 {
		return 0
	}
	return uint64(1) << uint(hi)
}

// checkXVE0x610 executes all 6 read-only structural checks S1-S6 verbatim from
// geforce-bar1-resize (xve_check). Deferred reads are strictly enforced: 0x604
// is never read unless S1 passes, 0x60c unless S1-S2 pass, and 0x610 unless
// S1-S3 pass.
func checkXVE0x610(acc pciAccessor, host sys.Host, bdf devices.BDF, classCode uint32, chain []extCapEntry, bar1 rebarBAREntry) xveCheckResult {
	var failCheck, failReason string
	recordFail := func(id, reason string) {
		if failCheck == "" {
			failCheck = id
			failReason = reason
		}
	}

	// S1: chain walked from 0x100 reaches 0x600 with VSEC ID 0x000b, version 1.
	var (
		val610  uint32
		read610 bool
	)
	if vsec, ok := findExtCapAtOffset(chain, xveVSECOff); ok && vsec.ID() == extCapIDVSEC && vsec.Version() == 1 {
		// S2: VSEC header at 0x604 must be ID 0x0001, rev 1, len 0x024.
		v604, err := readConfigU32(acc, host, bdf, xveVSECHdrOff)
		if err != nil || (v604&0xffff) != 0x0001 || ((v604>>16)&0xf) != 1 || ((v604>>20)&0xfff) != 0x024 {
			recordFail("S2", fmt.Sprintf("S2 VSEC header at 0x604 reads 0x%08x (err=%v), not ID 0001 rev 1 len 024", v604, err))
		} else {
			// S3: 0x60c bit 11 (FB_SIZE_OVERRIDE supported) == 1 and reserved bits (& 0xffffe7f8) == 0.
			v60c, err := readConfigU32(acc, host, bdf, xve60cReg)
			if err != nil || (v60c&xve60cOverrideEn) == 0 || (v60c&xve60cReserved) != 0 {
				recordFail("S3", fmt.Sprintf("S3 0x60c reads 0x%08x (err=%v): FB_SIZE_OVERRIDE not supported or reserved bits set", v60c, err))
			} else {
				// S4: 0x610 reserved bits (& 0xffffe07c) == 0 AND (bits 11:7 == 0 OR bit 11 == 1).
				v610, err := readConfigU32(acc, host, bdf, xve610Reg)
				if err == nil {
					val610 = v610
					read610 = true
				}
				field := (v610 >> 7) & 0x1f
				en := (v610 >> 11) & 1
				if err != nil || (v610&xve610Reserved) != 0 || (field != 0 && en != 1) {
					recordFail("S4", fmt.Sprintf("S4 0x610 reads 0x%08x (err=%v): reserved bits set or unknown stock value", v610, err))
				}
			}
		}
	} else {
		recordFail("S1", "S1 no VSEC (ID 000b v1) at 0x600 in the capability chain")
	}

	// S5: XVE layout — ReBAR cap at 0xbb0 and BAR1 capability entry at 0xbbc.
	if bar1.CapBase != xveReBAROff || bar1.CapOff != xveReBARBar1Cap {
		recordFail("S5", fmt.Sprintf("S5 ReBAR capability at 0x%x, BAR1 entry at 0x%x: not XVE layout (0xbb0, 0xbbc)",
			bar1.CapBase, bar1.CapOff))
	}

	// S6: Type 0 endpoint (class not 0x0604* and (config[0x0e] & 0x7f) == 0).
	hdrBytes, err := acc.ReadConfig(host, bdf, pciHeaderTypeReg, 1)
	hdrType := byte(0xff)
	if err == nil && len(hdrBytes) == 1 {
		hdrType = hdrBytes[0]
	}
	if (classCode>>8) == 0x0604 || (hdrType&0x7f) != 0 {
		recordFail("S6", fmt.Sprintf("S6 not a type 0 endpoint (class 0x%06x, header type 0x%02x)", classCode, hdrType))
	}

	return xveCheckResult{
		OK:         failCheck == "",
		FailCheck:  failCheck,
		FailReason: failReason,
		Val610:     val610,
		Read610:    read610,
	}
}

// xve0x610OverrideField computes the 0x610 bits [11:7] value for targetBAR1MiB:
// N = log2(targetBAR1MiB) - 6 (64 MiB << N), raised if needed so we never
// shrink the existing capability ladder (matching geforce-bar1-resize:457-458),
// returning (val, 0x800 | (val << 7)).
func xve0x610OverrideField(targetBAR1MiB, capMaxMiB uint64) (uint, uint32, error) {
	if targetBAR1MiB < pfBAR1MinMiB || targetBAR1MiB > pfBAR1MaxMiB || targetBAR1MiB&(targetBAR1MiB-1) != 0 {
		return 0, 0, fmt.Errorf("target BAR1 %d MiB is not a valid ReBAR power of two in [%d..%d MiB]",
			targetBAR1MiB, pfBAR1MinMiB, pfBAR1MaxMiB)
	}
	sizeIdx := uint(bits.TrailingZeros64(targetBAR1MiB))
	val := sizeIdx - 6
	for (pfBAR1MinMiB<<val) < capMaxMiB && val < pfBAR1MaxOverrideN {
		val++
	}
	if val > pfBAR1MaxOverrideN {
		return 0, 0, fmt.Errorf("0x610 override N=%d exceeds maximum %d", val, pfBAR1MaxOverrideN)
	}
	return val, xve610EnableBit | (uint32(val) << 7), nil
}

// readBAR1SizeBytes reads BAR1's current size in bytes directly from line 2
// (index 1) of /sys/bus/pci/devices/<bdf>/resource.
func readBAR1SizeBytes(host sys.Host, bdf devices.BDF) (uint64, bool) {
	data, err := host.ReadFile(host.SysfsPath("bus", "pci", "devices", bdf.String(), "resource"))
	if err != nil {
		return 0, false
	}
	lines := strings.Split(strings.TrimRight(string(data), "\n"), "\n")
	if len(lines) < 2 {
		return 0, false
	}
	fields := strings.Fields(lines[1])
	if len(fields) < 3 {
		return 0, false
	}
	start, err1 := strconv.ParseUint(fields[0], 0, 64)
	end, err2 := strconv.ParseUint(fields[1], 0, 64)
	if err1 != nil || err2 != nil {
		return 0, false
	}
	if (start == 0 && end == 0) || end < start {
		return 0, true
	}
	return end - start + 1, true
}

// readResource1ResizeMask parses /sys/bus/pci/devices/<bdf>/resource1_resize
// (hex bitmask where bit k = 1 MiB << k).
func readResource1ResizeMask(host sys.Host, bdf devices.BDF) (uint64, bool) {
	raw, err := sys.ReadTrimmed(host, host.SysfsPath("bus", "pci", "devices", bdf.String(), "resource1_resize"))
	if err != nil || raw == "" {
		return 0, false
	}
	trimmed := strings.TrimPrefix(strings.TrimPrefix(raw, "0x"), "0X")
	v, err := strconv.ParseUint(trimmed, 16, 64)
	if err != nil {
		return 0, false
	}
	return v, true
}

// readLiveVRAMMiB reads actual live VRAM in MiB from hardware BAR0 MMIO
// (guarded by PMC_BOOT_42 bus-loss & PRI-fault checks), falling back to
// CardInfo.FBTotalMiB if BAR0 is unavailable or unpopulated.
func readLiveVRAMMiB(acc pciAccessor, host sys.Host, c *CardInfo, opts Options) (uint64, error) {
	_ = ensurePCIMemoryEnable(acc, host, c.BDF)

	pmcBoot42, err := acc.ReadBAR0U32(host, c.BDF, booter.RegPMCBoot42)
	if err != nil {
		if !errors.Is(err, errBAR0Unavailable) {
			opts.warnf("%s: could not read BAR0 PMC_BOOT_42 (0x%06x) for live VRAM check (%v)",
				c.BDF, booter.RegPMCBoot42, err)
		}
		if c.FBTotalMiB > 0 {
			return uint64(c.FBTotalMiB), nil
		}
		return 0, nil
	}
	if pmcBoot42 == 0xffffffff {
		return 0, exitErr(ExitFail,
			"%s: BAR0 PMC_BOOT_42 (0x%06x) read 0xffffffff (PCIe bus loss or device in D3); aborting PF BAR1 resize",
			c.BDF, booter.RegPMCBoot42)
	}
	if booter.IsPRIFault(pmcBoot42) {
		return 0, exitErr(ExitFail,
			"%s: BAR0 PMC_BOOT_42 (0x%06x) returned PRI fault 0x%08x; aborting PF BAR1 resize",
			c.BDF, booter.RegPMCBoot42, pmcBoot42)
	}

	// Primary: NV_USABLE_FB_SIZE_IN_MB (0x001183a4), uniform across GA102+/AD10x/GH100/GB10x/GB20x.
	rawFB, err := acc.ReadBAR0U32(host, c.BDF, regUsableFBSizeMiB)
	if err == nil {
		if rawFB == 0xffffffff || booter.IsPRIFault(rawFB) {
			return 0, exitErr(ExitFail,
				"%s: BAR0 NV_USABLE_FB_SIZE_IN_MB (0x%06x) returned 0x%08x (bus loss or PRI fault); aborting PF BAR1 resize",
				c.BDF, regUsableFBSizeMiB, rawFB)
		}
		if mib, derr := decodeUsableFBSizeMiB(rawFB); derr == nil && mib > 0 {
			if c.FBTotalMiB == 0 {
				c.FBTotalMiB = int(mib)
			}
			return mib, nil
		} else if derr != nil {
			opts.warnf("%s: ignoring invalid %v", c.BDF, derr)
		}
	}

	// Fallback: NV_PFB_PRI_MMU_LOCAL_MEMORY_RANGE (0x00100ce0) for Turing / GA100.
	rawRange, err := acc.ReadBAR0U32(host, c.BDF, regLocalMemoryRange)
	if err == nil {
		if rawRange == 0xffffffff || booter.IsPRIFault(rawRange) {
			return 0, exitErr(ExitFail,
				"%s: BAR0 NV_PFB_PRI_MMU_LOCAL_MEMORY_RANGE (0x%06x) returned 0x%08x (bus loss or PRI fault); aborting PF BAR1 resize",
				c.BDF, regLocalMemoryRange, rawRange)
		}
		if mib, derr := decodeLocalMemoryRangeMiB(rawRange); derr == nil && mib > 0 {
			if c.FBTotalMiB == 0 {
				c.FBTotalMiB = int(mib)
			}
			return mib, nil
		} else if derr != nil {
			opts.warnf("%s: ignoring invalid %v", c.BDF, derr)
		}
	}

	// Software fallback: saved live VRAM if already known.
	if c.FBTotalMiB > 0 {
		return uint64(c.FBTotalMiB), nil
	}
	return 0, nil
}

func resolvePlannedVFBAR1MiB(cfg config.Config, c *CardInfo) uint64 {
	if !cfg.VFBAR1Enabled(c.BDF) {
		return defaultStockVFBAR1MiB
	}
	mode := cfg.VFBAR1For(c.BDF)
	if mode == config.VFBAR1Auto {
		return computeAutoVFBAR1MiB(cfg.VFsFor(c.BDF))
	}
	_, sz, err := config.NormalizeVFBAR1(mode)
	if err != nil || sz == 0 {
		return defaultStockVFBAR1MiB
	}
	return sz
}

func disarm0x610(acc pciAccessor, host sys.Host, bdf devices.BDF, capOff int64, capBit uint, restoreField uint32) bool {
	cur, err := readConfigU32(acc, host, bdf, xve610Reg)
	if err != nil {
		return false
	}
	restored := (cur &^ xve610FieldMask) | (restoreField & xve610FieldMask)
	if err := writeConfigU32(acc, host, bdf, xve610Reg, restored); err != nil {
		return false
	}
	after, err := readConfigU32(acc, host, bdf, xve610Reg)
	if err != nil || (after&xve610FieldMask) != (restoreField&xve610FieldMask) {
		return false
	}
	capAfter, err := readConfigU32(acc, host, bdf, capOff)
	if err != nil || ((capAfter>>capBit)&1) != 0 {
		return false
	}
	return true
}

func applyResource1Resize(host sys.Host, bdf devices.BDF, sizeIdx uint) (uint64, error) {
	resizePath := host.SysfsPath("bus", "pci", "devices", bdf.String(), "resource1_resize")
	if err := host.WriteFile(resizePath, []byte(strconv.FormatUint(uint64(sizeIdx), 10)), 0o644); err != nil {
		return 0, err
	}
	gotBytes, ok := readBAR1SizeBytes(host, bdf)
	if !ok {
		return 0, fmt.Errorf("could not read back BAR1 resource after resource1_resize=%d", sizeIdx)
	}
	wantBytes := uint64(1) << (sizeIdx + 20)
	if gotBytes != wantBytes {
		return gotBytes, fmt.Errorf("resource1_resize=%d reported success but BAR1 reads %d MiB (want %d MiB)",
			sizeIdx, gotBytes>>20, wantBytes>>20)
	}
	return gotBytes, nil
}

// ensurePFBAR1Size performs runtime-derived two-tier driverless PF BAR1 sizing
// on an unbound PF (Driver == "" && NumVFs == 0) before nvidia.ko binds,
// restoring any woken upstream PCIe bridges on return.
func ensurePFBAR1Size(acc pciAccessor, host sys.Host, cfg config.Config, c *CardInfo, opts Options) error {
	restore, err := ensurePFBAR1SizeInternal(acc, host, cfg, c, opts, false)
	if restore != nil && !c.Device.Laptop && !cfg.D3ColdOff {
		restore()
	}
	return err
}

// ensurePFBAR1SizeForce re-applies PF BAR1 sizing even when sysfs resource
// already reports curMiB >= targetMiB (used when PCI config 0x610 lost
// FB_SIZE_OVERRIDE_EN while Linux's cached sysfs resource stayed stale).
func ensurePFBAR1SizeForce(acc pciAccessor, host sys.Host, cfg config.Config, c *CardInfo, opts Options) error {
	restore, err := ensurePFBAR1SizeInternal(acc, host, cfg, c, opts, true)
	if restore != nil && !c.Device.Laptop && !cfg.D3ColdOff {
		restore()
	}
	return err
}

// ensurePFBAR1SizeWithRestore performs runtime-derived two-tier driverless PF
// BAR1 sizing and returns any bridge power/control restore closure so callers
// such as armCardsPreLoad can keep upstream bridges awake through rescan.
func ensurePFBAR1SizeWithRestore(acc pciAccessor, host sys.Host, cfg config.Config, c *CardInfo, opts Options) (func(), error) {
	return ensurePFBAR1SizeInternal(acc, host, cfg, c, opts, false)
}

func ensurePFBAR1SizeInternal(acc pciAccessor, host sys.Host, cfg config.Config, c *CardInfo, opts Options, forceRearm bool) (func(), error) {
	if c.Driver != "" || c.NumVFs != 0 || c.IsVF {
		return nil, nil
	}
	if acc == nil {
		acc = osPCIAccessor{}
	}

	// Gate 1: kernel must expose resource1_resize and BAR1 must be assigned.
	sysfsMask, hasResize := readResource1ResizeMask(host, c.BDF)
	if !hasResize {
		return nil, nil
	}
	curBytes, ok := readBAR1SizeBytes(host, c.BDF)
	if !ok || curBytes == 0 {
		return nil, nil
	}
	c.BAR1Known = true
	c.BAR1Size = curBytes
	curMiB := curBytes >> 20

	// Gate 2: device must advertise PCI_EXT_CAP_ID_REBAR (0x0015) with a BAR1 entry.
	chain := walkExtCaps(acc, host, c.BDF)
	bar1Entry, hasReBAR := findReBAREntry(acc, host, c.BDF, chain, 1)
	if !hasReBAR {
		return nil, nil
	}

	// Wake upstream PCIe ancestors top-down before BAR0 MMIO and config writes.
	var restore func()
	if !opts.DryRun {
		restore = wakePCIAncestorsWithFallback(host, c.BDF, c.BridgeDir)
	}

	// Derive actual VRAM at runtime (zero hardcoded PCI-ID tables).
	vramMiB, err := readLiveVRAMMiB(acc, host, c, opts)
	if err != nil {
		return restore, err
	}
	if vramMiB == 0 {
		opts.logf("%s: live VRAM unknown; skipping pre-load PF BAR1 resize (current BAR1 %d MiB)", c.BDF, curMiB)
		return restore, nil
	}
	targetMiB := nextPow2MiB(vramMiB)
	if targetMiB == 0 {
		opts.warnf("%s: live VRAM %d MiB exceeds ReBAR maximum %d MiB; skipping PF BAR1 resize",
			c.BDF, vramMiB, pfBAR1MaxMiB)
		return restore, nil
	}
	c.PFBAR1TargetMiB = targetMiB

	// Strict no-op gate: zero churn on already-sized cards (never shrink BAR1),
	// unless forceRearm is set because PCI config 0x610 lost FB_SIZE_OVERRIDE_EN
	// while sysfs resource remained stale.
	if !forceRearm && curMiB >= targetMiB {
		opts.logf("%s: PF BAR1 already %d MiB >= target %d MiB (VRAM %d MiB); no resize needed",
			c.BDF, curMiB, targetMiB, vramMiB)
		return restore, nil
	}

	// Safety check 1: skip PF BAR1 resize cleanly if any non-NVIDIA (0x10de)
	// foreign peer shares the secondary bus (never fail activation).
	if foreign := findBusForeignDevices(host, c.BDF); len(foreign) > 0 {
		opts.warnf("%s: secondary bus %s has non-NVIDIA device(s) (%s); skipping PF BAR1 resize",
			c.BDF, c.BDF.BusString(), strings.Join(foreign, ", "))
		return restore, nil
	}

	// Safety check 2: multi-hop upstream 64-bit prefetchable bridge-window walk
	// against total MMIO budget (targetPFBAR1 + totalVFs * vfBAR1).
	wantVFs := cfg.VFsFor(c.BDF)
	vfBAR1MiB := resolvePlannedVFBAR1MiB(cfg, c)
	totalBudgetMiB := targetMiB + uint64(wantVFs)*vfBAR1MiB
	winAssess := assessUpstreamPrefetchWindows(host, acc, c.BDF, c.BridgeDir, totalBudgetMiB)
	if winAssess.BehindSwitch && len(winAssess.NarrowBridges) > 0 {
		parts := make([]string, len(winAssess.NarrowBridges))
		for i, nb := range winAssess.NarrowBridges {
			parts[i] = fmt.Sprintf("%s (%d MiB)", nb.BDF, nb.SizeMiB)
		}
		opts.warnf("%s: behind PCIe switch with prefetchable bridge window(s) narrower than PF+VF budget %d MiB "+
			"(PF BAR1 %d MiB + %d VFs x %d MiB): %s; enable Above 4G Decoding / larger MMIOH in BIOS, "+
			"add pci=realloc, or lower vfs/vf_bar1",
			c.BDF, totalBudgetMiB, targetMiB, wantVFs, vfBAR1MiB, strings.Join(parts, ", "))
	}
	// Behind a multi-hop PCIe switch, Linux resource1_resize can only grow the
	// immediate parent port; if an intermediate switch bridge above it is already
	// narrower than targetMiB itself, abort cleanly without touching config space.
	if winAssess.BehindSwitch && winAssess.MinIntermediateMiB > 0 && winAssess.MinIntermediateMiB < targetMiB {
		opts.warnf("%s: intermediate PCIe switch window (%d MiB) is narrower than PF BAR1 target %d MiB; "+
			"skipping PF BAR1 resize to avoid ENOSPC",
			c.BDF, winAssess.MinIntermediateMiB, targetMiB)
		return restore, nil
	}

	cap0, err := readConfigU32(acc, host, c.BDF, bar1Entry.CapOff)
	if err != nil || cap0 == 0xffffffff {
		opts.warnf("%s: reading ReBAR BAR1 capability 0x%03x failed (%v); skipping PF BAR1 resize",
			c.BDF, bar1Entry.CapOff, err)
		return restore, nil
	}
	capMask := rebarCapSizeMask(cap0)
	capMaxMiB := maxMiBFromSizeMask(capMask)
	targetIdx := uint(bits.TrailingZeros64(targetMiB))

	// Tier 1 (ALL generations: Ampere, Ada, Blackwell): native resource1_resize
	// when cap 0x0015 and sysfs already advertise a supported rung >= targetMiB.
	chosenIdx := -1
	for idx := targetIdx; idx < 28; idx++ {
		if (capMask>>idx)&1 == 0 || (sysfsMask>>idx)&1 == 0 {
			continue
		}
		candMiB := uint64(1) << idx
		if winAssess.BehindSwitch && winAssess.MinIntermediateMiB > 0 && candMiB > winAssess.MinIntermediateMiB {
			break
		}
		chosenIdx = int(idx)
		break
	}
	if chosenIdx >= 0 {
		chosenMiB := uint64(1) << uint(chosenIdx)
		if opts.DryRun {
			opts.logf("[dry-run] %s: would resize PF BAR1 from %d MiB to %d MiB via native resource1_resize=%d (0x610 untouched)",
				c.BDF, curMiB, chosenMiB, chosenIdx)
			return restore, nil
		}
		// Unbind any boot VGA firmware framebuffer (simplefb/efifb) holding BAR1
		// before writing resource1_resize so the kernel does not return -EBUSY.
		if c.BootVGA && len(boundFirmwareFBs(host, *c)) > 0 {
			if err := checkActiveDisplayManagerRefusal(context.Background(), host, cfg, []CardInfo{*c}, opts); err != nil {
				return restore, err
			}
			_ = handoffFirmwareFB(host, cfg, *c, opts)
		}
		newBytes, err := applyResource1Resize(host, c.BDF, uint(chosenIdx))
		if err != nil {
			opts.warnf("%s: Tier 1 native PF BAR1 resize to %d MiB (idx=%d) failed: %v",
				c.BDF, chosenMiB, chosenIdx, err)
			return restore, nil
		}
		c.BAR1Size = newBytes
		c.BAR1Known = true
		c.PFBAR1TargetMiB = chosenMiB
		opts.logf("%s: resized PF BAR1 from %d MiB to %d MiB via Tier 1 native resource1_resize=%d (VRAM %d MiB; 0x610 untouched)",
			c.BDF, curMiB, chosenMiB, chosenIdx, vramMiB)
		return restore, nil
	}

	// Tier 2 (Ampere & Ada ONLY — NEVER Blackwell): S1-S6-gated runtime-computed
	// 0x610 FB_SIZE_OVERRIDE when native 0x0015 max < targetMiB.
	if c.Device.Generation != devices.GenAmpere && c.Device.Generation != devices.GenAda {
		opts.warnf("%s: native ReBAR cap 0x%03x lists up to %d MiB (< target %d MiB for %d MiB VRAM); "+
			"0x610 override is Ampere/Ada-only and never attempted on %s",
			c.BDF, bar1Entry.CapOff, capMaxMiB, targetMiB, vramMiB, c.Device.Generation)
		return restore, nil
	}
	if (capMask>>targetIdx)&1 != 0 {
		// Hardware cap already listed targetIdx, so only sysfs mask lacked it — 0x610 cannot help.
		opts.warnf("%s: ReBAR cap 0x%03x already lists %d MiB but kernel resource1_resize mask 0x%x does not; skipping 0x610",
			c.BDF, bar1Entry.CapOff, targetMiB, sysfsMask)
		return restore, nil
	}

	sCheck := checkXVE0x610(acc, host, c.BDF, c.ClassCode, chain, bar1Entry)
	if !sCheck.OK {
		opts.warnf("%s: skipping Tier 2 0x610 PF BAR1 override (%s)", c.BDF, sCheck.FailReason)
		return restore, nil
	}

	val, field, err := xve0x610OverrideField(targetMiB, capMaxMiB)
	if err != nil {
		opts.warnf("%s: cannot compute 0x610 override for %d MiB: %v", c.BDF, targetMiB, err)
		return restore, nil
	}
	if opts.DryRun {
		opts.logf("[dry-run] %s: would arm Tier 2 0x610 FB_SIZE_OVERRIDE (N=%d, field=0x%04x, mask=0x%04x) and resize PF BAR1 from %d MiB to %d MiB (idx=%d)",
			c.BDF, val, field, xve610FieldMask, curMiB, targetMiB, targetIdx)
		return restore, nil
	}

	// Unbind any boot VGA firmware framebuffer (simplefb/efifb) holding BAR1
	// before arming 0x610 and writing resource1_resize so the kernel does not return -EBUSY.
	if c.BootVGA && len(boundFirmwareFBs(host, *c)) > 0 {
		if err := checkActiveDisplayManagerRefusal(context.Background(), host, cfg, []CardInfo{*c}, opts); err != nil {
			return restore, err
		}
		_ = handoffFirmwareFB(host, cfg, *c, opts)
	}

	prev610 := sCheck.Val610
	restoreField := prev610 & xve610FieldMask
	if (restoreField>>11)&1 != 0 {
		// Already armed by a prior run: back off to stock (EN=0, VAL=0), matching geforce-bar1-resize:707.
		restoreField = 0
	}
	capBit := targetIdx + 4

	// RMW write to 0x610 bits [11:7] only (preserving bit 12 GEN3, bit 0 GEN2, etc.).
	if (prev610 & xve610FieldMask) != field {
		new610 := (prev610 &^ xve610FieldMask) | field
		if err := writeConfigU32(acc, host, c.BDF, xve610Reg, new610); err != nil {
			opts.warnf("%s: writing 0x610=0x%08x failed: %v", c.BDF, new610, err)
			return restore, nil
		}
	}

	// Verify 1: 0x610 latched the armed field.
	after610, err := readConfigU32(acc, host, c.BDF, xve610Reg)
	if err != nil || (after610&xve610FieldMask) != field {
		okDisarm := disarm0x610(acc, host, c.BDF, bar1Entry.CapOff, capBit, restoreField)
		opts.warnf("%s: 0x610 did not latch 0x%04x (read 0x%08x, err=%v); disarmed=%v",
			c.BDF, field, after610, err, okDisarm)
		return restore, nil
	}

	// Verify 2: ReBAR cap 0x0015 widened to include targetMiB without losing any prior sizes.
	cap1, err := readConfigU32(acc, host, c.BDF, bar1Entry.CapOff)
	if err != nil || ((cap0&^cap1)&0xfffffff0) != 0 || ((cap1>>capBit)&1) == 0 {
		okDisarm := disarm0x610(acc, host, c.BDF, bar1Entry.CapOff, capBit, restoreField)
		opts.warnf("%s: ReBAR cap 0x%03x did not widen to %d MiB after 0x610 arm (before=0x%08x after=0x%08x, err=%v); disarmed=%v",
			c.BDF, bar1Entry.CapOff, targetMiB, cap0, cap1, err, okDisarm)
		return restore, nil
	}

	// Verify 3: kernel sysfs resource1_resize mask reflects the widened rung.
	sysfsMaskAfter, okMask := readResource1ResizeMask(host, c.BDF)
	if !okMask || (sysfsMaskAfter>>targetIdx)&1 == 0 {
		okDisarm := disarm0x610(acc, host, c.BDF, bar1Entry.CapOff, capBit, restoreField)
		opts.warnf("%s: resource1_resize mask 0x%x did not expose idx=%d (%d MiB) after 0x610 arm; disarmed=%v",
			c.BDF, sysfsMaskAfter, targetIdx, targetMiB, okDisarm)
		return restore, nil
	}

	// Apply kernel resource1_resize and verify BAR1 readback.
	newBytes, err := applyResource1Resize(host, c.BDF, targetIdx)
	if err != nil {
		okDisarm := disarm0x610(acc, host, c.BDF, bar1Entry.CapOff, capBit, restoreField)
		opts.warnf("%s: Tier 2 resource1_resize=%d (%d MiB) failed after 0x610 arm (%v); disarmed=%v",
			c.BDF, targetIdx, targetMiB, err, okDisarm)
		return restore, nil
	}

	c.BAR1Size = newBytes
	c.BAR1Known = true
	c.PFBAR1TargetMiB = targetMiB
	c.PFBAR1Armed0x610 = true
	opts.logf("%s: armed Tier 2 0x610 (N=%d, 0x%08x -> 0x%08x) and resized PF BAR1 from %d MiB to %d MiB via resource1_resize=%d (VRAM %d MiB)",
		c.BDF, val, prev610, after610, curMiB, targetMiB, targetIdx, vramMiB)
	return restore, nil
}

// verifyPFBAR1AfterRescan preserves PF BAR1 across an Arm B PCI remove+rescan
// and non-rescan paths (BAR1-SRIOV-INTEGRATION.md C2): PCI remove+rescan or FLR
// can reset ReBAR control back to firmware default (e.g. 256 MiB) or clear
// Tier 2 PCI config 0x610 FB_SIZE_OVERRIDE_EN (bit 11) while sysfs resource
// stays stale. If BAR1 shrank below PFBAR1TargetMiB or 0x610 lost its enable
// bit while the PF is still unbound and NumVFs == 0, re-apply PF BAR1 resize
// before nvidia.ko binds.
func verifyPFBAR1AfterRescan(acc pciAccessor, host sys.Host, cfg config.Config, c *CardInfo, opts Options) error {
	if c.PFBAR1TargetMiB == 0 || c.Driver != "" || c.NumVFs != 0 || opts.DryRun {
		return nil
	}
	curBytes, ok := readBAR1SizeBytes(host, c.BDF)
	if !ok || curBytes == 0 {
		return nil
	}
	c.BAR1Known = true
	c.BAR1Size = curBytes
	curMiB := curBytes >> 20
	if curMiB >= c.PFBAR1TargetMiB {
		// On Tier 2 0x610 cards, verify hardware config 0x610 still has
		// FB_SIZE_OVERRIDE_EN (bit 11 = 0x800) set so a stale cached sysfs
		// resource (e.g. when HasSRIOV=true and no PCI rescan ran) can never
		// mask a disarmed 0x610 register.
		if c.PFBAR1Armed0x610 {
			if acc == nil {
				acc = osPCIAccessor{}
			}
			v610, err := readConfigU32(acc, host, c.BDF, xve610Reg)
			if err != nil {
				opts.warnf("%s: could not re-read PCI config 0x610 to verify Tier 2 FB_SIZE_OVERRIDE (%v)", c.BDF, err)
			} else if v610 == 0xffffffff {
				return exitErr(ExitFail, "%s: PCI config 0x610 read 0xffffffff (PCIe bus loss or device in D3)", c.BDF)
			} else if (v610 & xve610EnableBit) == 0 {
				opts.warnf("%s: PCI config 0x610=0x%08x lost FB_SIZE_OVERRIDE_EN while sysfs BAR1 still reads %d MiB; re-arming Tier 2 PF BAR1 before driver bind",
					c.BDF, v610, curMiB)
				c.PFBAR1Armed0x610 = false
				return ensurePFBAR1SizeForce(acc, host, cfg, c, opts)
			}
		}
		opts.logf("%s: verified PF BAR1 %d MiB survived PCI rescan (target %d MiB)",
			c.BDF, curMiB, c.PFBAR1TargetMiB)
		return nil
	}
	opts.warnf("%s: PCI rescan reverted PF BAR1 to %d MiB (< target %d MiB); re-applying PF BAR1 resize before driver bind",
		c.BDF, curMiB, c.PFBAR1TargetMiB)
	c.PFBAR1Armed0x610 = false
	return ensurePFBAR1Size(acc, host, cfg, c, opts)
}
