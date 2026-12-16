// SPDX-License-Identifier: MIT

package elfpatch

import (
	"bytes"
	"debug/elf"
	"encoding/binary"
	"fmt"
	"math"
)

// V065CPURMRows returns the ordered v0.6.5 Closed CPU-RM stability, lock-leak,
// VBAR2, SWRL, and memscrub patch rows planned for the given driver major.
func V065CPURMRows(major int) []string {
	rows := []string{
		"kchannel-cleanup-lock",
		"kchannel-changrp-remove-lock",
		"vbar2-cachedmaplist-guard",
		"vbar2-cpu-invis-eheap-leak",
		"kgmmu-shadow-fault-lock-leak",
		"vrrmgr-spinlock-leak-1",
		"vrrmgr-spinlock-leak-2",
		"swrl-submit-offset-units",
		"swrl-chan-remove-null-guard",
		"memscrub-wait-yield",
	}
	if major >= 620 {
		rows = append(rows,
			"vidmem-copy-lock-leak",
			"kbus-rusd-bar1-lock-leak",
		)
	} else {
		rows = append(rows, "eventbuf-enable-lock-leak")
	}
	return rows
}

func isActivePC32(r objRela) bool {
	return r.typ == elf.R_X86_64_PC32 || r.typ == elf.R_X86_64_PLT32
}

func putRel32(fromNext, target uint64) ([4]byte, error) {
	var out [4]byte
	delta := int64(target) - int64(fromNext)
	if delta < math.MinInt32 || delta > math.MaxInt32 {
		return out, fmt.Errorf("rel32 displacement 0x%x -> 0x%x out of range", fromNext, target)
	}
	binary.LittleEndian.PutUint32(out[:], uint32(int32(delta)))
	return out, nil
}

func readRel32Target(b []byte, insnNext uint64) (uint64, bool) {
	if len(b) < 4 {
		return 0, false
	}
	disp := int32(binary.LittleEndian.Uint32(b[:4]))
	t := int64(insnNext) + int64(disp)
	if t < 0 {
		return 0, false
	}
	return uint64(t), true
}

// isFullyZeroedRela reports whether an Elf64_Rela slot has been cleared for
// Linux objtool safety (R_X86_64_NONE with sym=0 and addend=0).
func isFullyZeroedRela(r objRela) bool {
	return r.typ == elf.R_X86_64_NONE && r.sym == 0 && r.addend == 0
}

// resolveIntraTextRela computes the target .text address of an active call/jmp
// PC32 relocation.
func (o *relocObj) resolveIntraTextRela(r objRela) (uint64, error) {
	if r.sym == 0 || int(r.sym) >= len(o.syms) {
		return 0, fmt.Errorf("relocation symbol %d out of range", r.sym)
	}
	s := o.syms[r.sym]
	if int(s.shndx) != o.textIdx {
		return 0, fmt.Errorf("relocation target %q is not in .text", r.symName)
	}
	tva := int64(s.value) + r.addend + 4
	if tva < 0 || uint64(tva) >= uint64(len(o.text)) {
		return 0, fmt.Errorf("relocation target 0x%x outside .text", tva)
	}
	return uint64(tva), nil
}

func (o *relocObj) makeV065Site(name string, textOff uint64, fn objSym, patched bool, oldB, newB []byte, relaOffs ...uint64) PatchSite {
	var fOff uint64
	hasFOff := false
	if fn.name != "" && textOff >= fn.value && textOff < fn.value+fn.size {
		fOff = textOff - fn.value
		hasFOff = true
	}
	s := PatchSite{
		Name:          name,
		FileOffset:    o.textOff + textOff,
		TextOffset:    textOff,
		Width:         len(newB),
		Function:      fn.name,
		Patched:       patched,
		OldBytes:      append([]byte(nil), oldB...),
		NewBytes:      append([]byte(nil), newB...),
		funcOffset:    fOff,
		hasFuncOffset: hasFOff,
		zeroRelaFull:  true,
	}
	if len(relaOffs) == 1 {
		s.RelaOffset = relaOffs[0]
	} else if len(relaOffs) > 1 {
		s.RelaOffsets = append([]uint64(nil), relaOffs...)
	}
	return s
}

func findJcc6Targets(fb []byte, fnVA, targetVA uint64) []uint64 {
	var hits []uint64
	for i := 0; i+6 <= len(fb); i++ {
		if fb[i] == 0x0f && fb[i+1] >= 0x80 && fb[i+1] <= 0x8f {
			nextVA := fnVA + uint64(i+6)
			if t, ok := readRel32Target(fb[i+2:i+6], nextVA); ok && t == targetVA {
				hits = append(hits, fnVA+uint64(i))
			}
		}
	}
	return hits
}

func findAllRelBranchesTo(fb []byte, fnVA, targetVA uint64) []uint64 {
	var hits []uint64
	for i := 0; i+2 <= len(fb); i++ {
		op := fb[i]
		if (op >= 0x70 && op <= 0x7f) || op == 0xeb {
			t := int64(fnVA) + int64(i+2) + int64(int8(fb[i+1]))
			if t >= 0 && uint64(t) == targetVA {
				hits = append(hits, fnVA+uint64(i))
			}
		}
		if i+5 <= len(fb) && op == 0xe9 {
			if t, ok := readRel32Target(fb[i+1:i+5], fnVA+uint64(i+5)); ok && t == targetVA {
				hits = append(hits, fnVA+uint64(i))
			}
		}
		if i+6 <= len(fb) && op == 0x0f && fb[i+1] >= 0x80 && fb[i+1] <= 0x8f {
			if t, ok := readRel32Target(fb[i+2:i+6], fnVA+uint64(i+6)); ok && t == targetVA {
				hits = append(hits, fnVA+uint64(i))
			}
		}
	}
	return hits
}

// ---- Rows 1 & 2: kchannel-cleanup-lock & kchannel-changrp-remove-lock ----

type kchannelInfo struct {
	fn       objSym
	fb       []byte
	gpuReg   byte // 0xff (%r15 on R580) or 0xe7 (%r12 on R620)
	acqAddr  uint64
	relLabel uint64
	relAddr  uint64
	m20Pos   int
	fhdPos   int
	fhdSite  uint64
	fhdRela  objRela
	fhdAddr  uint64
}

func locateKchannelConstruct(o *relocObj, rowName string) (*kchannelInfo, error) {
	invariants := [][]byte{
		{0xba, 0x03, 0x00, 0x08, 0x00}, // RM_LOCK_MODULES_FIFO
		{0xbf, 0xb8, 0xde, 0x23, 0x0e}, // closed kernel_channel.c NVLOG tag
		{0xba, 0x18, 0x00, 0x00, 0x00}, // portMemSet(errorNotifierMem, 0x18)
		{0xba, 0x0c, 0x00, 0x00, 0x00}, // portMemSet(encryptIv, 0x0c)
		{0xba, 0x20, 0x00, 0x00, 0x00}, // portMemSet(hmacNonce, 0x20)
	}
	var matches []objSym
	for _, fn := range o.textFuncs {
		if fn.size < 0x1800 {
			continue
		}
		fb := o.text[fn.value : fn.value+fn.size]
		ok := true
		for _, inv := range invariants {
			if !bytes.Contains(fb, inv) {
				ok = false
				break
			}
		}
		if ok {
			matches = append(matches, fn)
		}
	}
	if len(matches) == 0 {
		return nil, fmt.Errorf("%s: kchannelConstruct_IMPL not found: %w", rowName, errNotFound)
	}
	if len(matches) > 1 {
		return nil, fmt.Errorf("%s: %d kchannelConstruct_IMPL candidates (want 1)", rowName, len(matches))
	}
	fn := matches[0]
	fb := o.text[fn.value : fn.value+fn.size]

	// Locate rmDeviceGpuLocksAcquire and gpuReg (%r15=0xff or %r12=0xe7).
	acqPrefix := []byte{0xba, 0x03, 0x00, 0x08, 0x00, 0x31, 0xf6, 0x4c, 0x89}
	var gpuReg byte
	var acqAddr uint64
	acqHits := 0
	for pos := 0; pos+15 <= len(fb); {
		idx := bytes.Index(fb[pos:], acqPrefix)
		if idx < 0 {
			break
		}
		at := pos + idx
		pos = at + 1
		reg := fb[at+9]
		if (reg != 0xff && reg != 0xe7) || !bytes.Equal(fb[at+10:at+15], []byte{0xe8, 0, 0, 0, 0}) {
			continue
		}
		rel, err := o.relocAt(fn.value + uint64(at+11))
		if err != nil || !isActivePC32(rel) {
			continue
		}
		addr, err := o.resolveIntraTextRela(rel)
		if err != nil {
			continue
		}
		gpuReg = reg
		acqAddr = addr
		acqHits++
	}
	if acqHits != 1 {
		return nil, fmt.Errorf("%s: expected 1 rmDeviceGpuLocksAcquire anchor, found %d", rowName, acqHits)
	}

	// Locate rmDeviceGpuLocksRelease and relLabel.
	relPat := []byte{0x31, 0xd2, 0x31, 0xf6, 0x4c, 0x89, gpuReg, 0xe8, 0, 0, 0, 0, 0xe9}
	var relLabel, relAddr uint64
	relHits := 0
	for pos := 0; pos+len(relPat) <= len(fb); {
		idx := bytes.Index(fb[pos:], relPat)
		if idx < 0 {
			break
		}
		at := pos + idx
		pos = at + 1
		rel, err := o.relocAt(fn.value + uint64(at+8))
		if err != nil || !isActivePC32(rel) {
			continue
		}
		addr, err := o.resolveIntraTextRela(rel)
		if err != nil {
			continue
		}
		relLabel = fn.value + uint64(at)
		relAddr = addr
		relHits++
	}
	if relHits != 1 {
		return nil, fmt.Errorf("%s: expected 1 rmDeviceGpuLocksRelease anchor, found %d", rowName, relHits)
	}

	// Locate cleanup: portMemSet(..., 0x20) anchor.
	m20Pat := []byte{0xba, 0x20, 0x00, 0x00, 0x00, 0xe8, 0, 0, 0, 0, 0x45, 0x85, 0xf6, 0x0f, 0x84}
	m20Pos := bytes.Index(fb, m20Pat)
	if m20Pos < 0 || bytes.Index(fb[m20Pos+1:], m20Pat) >= 0 {
		return nil, fmt.Errorf("%s: cleanup portMemSet(0x20) anchor not unique", rowName)
	}

	// Locate _kchannelFreeHalData call inside fb[m20Pos : m20Pos+0x140].
	hi := m20Pos + 0x140
	if hi > len(fb) {
		hi = len(fb)
	}
	var (
		fhdPos  int
		fhdSite uint64
		fhdRela objRela
		fhdAddr uint64
		fhdHits int
	)
	for p := m20Pos; p+8 <= hi; p++ {
		if fb[p] == 0x4c && fb[p+1] == 0x89 && fb[p+2] == gpuReg && (fb[p+3] == 0xe8 || fb[p+3] == 0xe9) {
			rel, err := o.relocAt(fn.value + uint64(p+4))
			if err != nil {
				continue
			}
			var addr uint64
			if fb[p+3] == 0xe8 {
				if !isActivePC32(rel) || rel.sym == 0 || int(rel.sym) >= len(o.syms) {
					continue
				}
				sym := o.syms[rel.sym]
				if int(sym.shndx) != o.textIdx || sym.typ != elf.STT_SECTION {
					continue
				}
				addr, err = o.resolveIntraTextRela(rel)
				if err != nil {
					continue
				}
			} else {
				if !isFullyZeroedRela(rel) {
					continue
				}
				caveEntry, ok := readRel32Target(fb[p+4:p+8], fn.value+uint64(p+8))
				if !ok || caveEntry < fn.value || caveEntry+51 > fn.value+fn.size || o.text[caveEntry+24] != 0xe8 {
					continue
				}
				tgt, ok := readRel32Target(o.text[caveEntry+25:caveEntry+29], caveEntry+29)
				if !ok || tgt >= uint64(len(o.text)) || (tgt >= fn.value && tgt < fn.value+fn.size) {
					continue
				}
				addr = tgt
			}
			fhdPos = p + 3
			fhdSite = fn.value + uint64(fhdPos)
			fhdRela = rel
			fhdAddr = addr
			fhdHits++
		}
	}
	if fhdHits != 1 {
		return nil, fmt.Errorf("%s: expected 1 _kchannelFreeHalData site, found %d", rowName, fhdHits)
	}

	return &kchannelInfo{
		fn:       fn,
		fb:       fb,
		gpuReg:   gpuReg,
		acqAddr:  acqAddr,
		relLabel: relLabel,
		relAddr:  relAddr,
		m20Pos:   m20Pos,
		fhdPos:   fhdPos,
		fhdSite:  fhdSite,
		fhdRela:  fhdRela,
		fhdAddr:  fhdAddr,
	}, nil
}

type kchanColdKind int

const (
	coldKind46 kchanColdKind = iota
	coldKind54
	coldKind68
)

type kchanColdBlock struct {
	start    uint64
	end      uint64
	kind     kchanColdKind
	imm32    uint32   // for coldKind54
	zeroMovs []byte   // 25B movb $0, disp(%rbp) tail for coldKind68
	relas    []uint64 // 2 Elf64_Rela file offsets
}

func matchKchanColdBlock(o *relocObj, fn objSym, fb []byte, pos int, relLabel uint64, allow68 bool) (kchanColdBlock, bool) {
	va := fn.value + uint64(pos)
	// Shape 46B:
	// 89 c2 be ?? ?? ?? ?? bf b8 de 23 0e 31 c0 e8 00 00 00 00
	// 44 89 ef be ?? ?? 00 00 45 89 ee e8 00 00 00 00 41 bd 01 00 00 00 e9 <relLabel>
	if pos+46 <= len(fb) &&
		fb[pos] == 0x89 && fb[pos+1] == 0xc2 && fb[pos+2] == 0xbe &&
		bytes.Equal(fb[pos+7:pos+19], []byte{0xbf, 0xb8, 0xde, 0x23, 0x0e, 0x31, 0xc0, 0xe8, 0, 0, 0, 0}) &&
		bytes.Equal(fb[pos+19:pos+23], []byte{0x44, 0x89, 0xef, 0xbe}) &&
		fb[pos+25] == 0x00 && fb[pos+26] == 0x00 &&
		bytes.Equal(fb[pos+27:pos+42], []byte{0x45, 0x89, 0xee, 0xe8, 0, 0, 0, 0, 0x41, 0xbd, 0x01, 0x00, 0x00, 0x00, 0xe9}) {
		if t, ok := readRel32Target(fb[pos+42:pos+46], va+46); ok && t == relLabel {
			relas := o.textRelasInRange(va, va+46)
			if len(relas) == 2 && isActivePC32(relas[0]) && isActivePC32(relas[1]) &&
				relas[0].offset == va+15 && relas[1].offset == va+31 {
				return kchanColdBlock{
					start: va,
					end:   va + 46,
					kind:  coldKind46,
					relas: []uint64{relas[0].fileOffset, relas[1].fileOffset},
				}, true
			}
		}
	}

	// Shape 54B:
	// ba <imm32> be ?? ?? ?? ?? bf b8 de 23 0e 31 c0 e8 00 00 00 00
	// be ?? ?? 00 00 bf <imm32> [ (41 bd 01 00 00 00 e8 00 00 00 00 41 be <imm32>) |
	//                             (41 be <imm32> e8 00 00 00 00 41 bd 01 00 00 00) ] e9 <relLabel>
	if pos+54 <= len(fb) &&
		fb[pos] == 0xba && fb[pos+5] == 0xbe &&
		bytes.Equal(fb[pos+10:pos+22], []byte{0xbf, 0xb8, 0xde, 0x23, 0x0e, 0x31, 0xc0, 0xe8, 0, 0, 0, 0}) &&
		fb[pos+22] == 0xbe && fb[pos+25] == 0x00 && fb[pos+26] == 0x00 &&
		fb[pos+27] == 0xbf && bytes.Equal(fb[pos+28:pos+32], fb[pos+1:pos+5]) &&
		fb[pos+49] == 0xe9 {
		imm := binary.LittleEndian.Uint32(fb[pos+1 : pos+5])
		var immBytes [4]byte
		copy(immBytes[:], fb[pos+1:pos+5])
		var rela2Off uint64
		orderOK := false
		if bytes.Equal(fb[pos+32:pos+43], []byte{0x41, 0xbd, 0x01, 0x00, 0x00, 0x00, 0xe8, 0, 0, 0, 0}) &&
			fb[pos+43] == 0x41 && fb[pos+44] == 0xbe && bytes.Equal(fb[pos+45:pos+49], immBytes[:]) {
			orderOK = true
			rela2Off = va + 39
		} else if fb[pos+32] == 0x41 && fb[pos+33] == 0xbe && bytes.Equal(fb[pos+34:pos+38], immBytes[:]) &&
			bytes.Equal(fb[pos+38:pos+49], []byte{0xe8, 0, 0, 0, 0, 0x41, 0xbd, 0x01, 0x00, 0x00, 0x00}) {
			orderOK = true
			rela2Off = va + 39
		}
		if orderOK {
			if t, ok := readRel32Target(fb[pos+50:pos+54], va+54); ok && t == relLabel {
				relas := o.textRelasInRange(va, va+54)
				if len(relas) == 2 && isActivePC32(relas[0]) && isActivePC32(relas[1]) &&
					relas[0].offset == va+18 && relas[1].offset == rela2Off {
					return kchanColdBlock{
						start: va,
						end:   va + 54,
						kind:  coldKind54,
						imm32: imm,
						relas: []uint64{relas[0].fileOffset, relas[1].fileOffset},
					}, true
				}
			}
		}
	}

	// Shape 68B (used on R580.196.09 for kchannel-changrp-remove-lock):
	// 89 c2 be ?? ?? ?? ?? bf b8 de 23 0e 31 c0 e8 00 00 00 00
	// 44 89 ef be ?? ?? 00 00 45 89 ee e8 00 00 00 00 45 31 ed <25B movb $0, disp(%rbp)> e9 <relLabel>
	if allow68 && pos+68 <= len(fb) &&
		fb[pos] == 0x89 && fb[pos+1] == 0xc2 && fb[pos+2] == 0xbe &&
		bytes.Equal(fb[pos+7:pos+19], []byte{0xbf, 0xb8, 0xde, 0x23, 0x0e, 0x31, 0xc0, 0xe8, 0, 0, 0, 0}) &&
		bytes.Equal(fb[pos+19:pos+23], []byte{0x44, 0x89, 0xef, 0xbe}) &&
		fb[pos+25] == 0x00 && fb[pos+26] == 0x00 &&
		bytes.Equal(fb[pos+27:pos+38], []byte{0x45, 0x89, 0xee, 0xe8, 0, 0, 0, 0, 0x45, 0x31, 0xed}) &&
		fb[pos+63] == 0xe9 {
		// Validate the 25-byte sequence of movb $0, disp(%rbp) instructions.
		movs := fb[pos+38 : pos+63]
		movOK := true
		for p := 0; p < len(movs); {
			if p+4 <= len(movs) && movs[p] == 0xc6 && movs[p+1] == 0x45 && movs[p+3] == 0x00 {
				p += 4
			} else if p+7 <= len(movs) && movs[p] == 0xc6 && movs[p+1] == 0x85 && movs[p+6] == 0x00 {
				p += 7
			} else {
				movOK = false
				break
			}
		}
		if movOK {
			if t, ok := readRel32Target(fb[pos+64:pos+68], va+68); ok && t == relLabel {
				relas := o.textRelasInRange(va, va+68)
				if len(relas) == 2 && isActivePC32(relas[0]) && isActivePC32(relas[1]) &&
					relas[0].offset == va+15 && relas[1].offset == va+31 {
					return kchanColdBlock{
						start:    va,
						end:      va + 68,
						kind:     coldKind68,
						zeroMovs: append([]byte(nil), movs...),
						relas:    []uint64{relas[0].fileOffset, relas[1].fileOffset},
					}, true
				}
			}
		}
	}
	return kchanColdBlock{}, false
}

type kchanCavePair struct {
	a, b, c   uint64
	blk1      kchanColdBlock
	blk2      kchanColdBlock
	b2Br      uint64
	b2NewTgt  uint64
	stub      []byte
	caveEntry uint64
	relas     []uint64
}

func buildKchanPairStub(blk1, blk2 kchanColdBlock, relLabel uint64) ([]byte, uint64, error) {
	a := blk1.start
	le := binary.LittleEndian
	switch {
	case blk1.kind == coldKind46 && blk2.kind == coldKind46:
		// 14B stub; b2 redirects to A.
		stub := make([]byte, 0, 14)
		stub = append(stub, 0x45, 0x89, 0xee, 0x41, 0xbd, 0x01, 0x00, 0x00, 0x00, 0xe9)
		d, err := putRel32(a+14, relLabel)
		if err != nil {
			return nil, 0, err
		}
		stub = append(stub, d[:]...)
		return stub, a, nil
	case blk1.kind == coldKind46 && blk2.kind == coldKind54:
		// 22B stub; b2 redirects to A+5.
		stub := make([]byte, 0, 22)
		stub = append(stub, 0x45, 0x89, 0xee, 0xeb, 0x06, 0x41, 0xbe)
		stub = le.AppendUint32(stub, blk2.imm32)
		stub = append(stub, 0x41, 0xbd, 0x01, 0x00, 0x00, 0x00, 0xe9)
		d, err := putRel32(a+22, relLabel)
		if err != nil {
			return nil, 0, err
		}
		stub = append(stub, d[:]...)
		return stub, a + 5, nil
	case blk1.kind == coldKind54 && blk2.kind == coldKind46:
		// 22B stub; b2 redirects to A+8.
		stub := make([]byte, 0, 22)
		stub = append(stub, 0x41, 0xbe)
		stub = le.AppendUint32(stub, blk1.imm32)
		stub = append(stub, 0xeb, 0x03, 0x45, 0x89, 0xee, 0x41, 0xbd, 0x01, 0x00, 0x00, 0x00, 0xe9)
		d, err := putRel32(a+22, relLabel)
		if err != nil {
			return nil, 0, err
		}
		stub = append(stub, d[:]...)
		return stub, a + 8, nil
	case blk1.kind == coldKind68 && blk2.kind == coldKind46:
		// 50B stub (36B for 68B block + 14B for 46B block); b2 redirects to A+36.
		stub := make([]byte, 0, 50)
		stub = append(stub, 0x45, 0x89, 0xee, 0x45, 0x31, 0xed)
		stub = append(stub, blk1.zeroMovs...)
		stub = append(stub, 0xe9)
		d1, err := putRel32(a+36, relLabel)
		if err != nil {
			return nil, 0, err
		}
		stub = append(stub, d1[:]...)
		stub = append(stub, 0x45, 0x89, 0xee, 0x41, 0xbd, 0x01, 0x00, 0x00, 0x00, 0xe9)
		d2, err := putRel32(a+50, relLabel)
		if err != nil {
			return nil, 0, err
		}
		stub = append(stub, d2[:]...)
		return stub, a + 36, nil
	default:
		return nil, 0, fmt.Errorf("unsupported cold block pair (%d, %d)", blk1.kind, blk2.kind)
	}
}

func findKchanCavePair(o *relocObj, ki *kchannelInfo, allow68 bool, excludeA, excludeC uint64) (*kchanCavePair, error) {
	var blocks []kchanColdBlock
	for pos := 0; pos+46 <= len(ki.fb); {
		blk, ok := matchKchanColdBlock(o, ki.fn, ki.fb, pos, ki.relLabel, allow68)
		if ok {
			blocks = append(blocks, blk)
			pos = int(blk.end - ki.fn.value)
			continue
		}
		pos++
	}

	pick := func(want68 bool) (*kchanCavePair, error) {
		for i := 0; i+1 < len(blocks); i++ {
			b1, b2 := blocks[i], blocks[i+1]
			if b1.end != b2.start {
				continue
			}
			is68 := b1.kind == coldKind68
			if is68 != want68 {
				continue
			}
			if b2.kind == coldKind68 {
				continue
			}
			if excludeC > excludeA && b1.start < excludeC && excludeA < b2.end {
				continue
			}
			// B must have exactly 1 incoming 6-byte conditional branch and no other branches.
			jcc := findJcc6Targets(ki.fb, ki.fn.value, b2.start)
			allBr := findAllRelBranchesTo(ki.fb, ki.fn.value, b2.start)
			if len(jcc) != 1 || len(allBr) != 1 || jcc[0] != allBr[0] {
				continue
			}
			relas := o.textRelasInRange(b1.start, b2.end)
			if len(relas) != 4 {
				continue
			}
			stub, b2New, err := buildKchanPairStub(b1, b2, ki.relLabel)
			if err != nil {
				continue
			}
			return &kchanCavePair{
				a:         b1.start,
				b:         b2.start,
				c:         b2.end,
				blk1:      b1,
				blk2:      b2,
				b2Br:      jcc[0],
				b2NewTgt:  b2New,
				stub:      stub,
				caveEntry: b1.start + uint64(len(stub)),
				relas:     append(append([]uint64(nil), b1.relas...), b2.relas...),
			}, nil
		}
		return nil, nil
	}

	if p, err := pick(false); err != nil {
		return nil, err
	} else if p != nil {
		return p, nil
	}
	if allow68 {
		if p, err := pick(true); err != nil {
			return nil, err
		} else if p != nil {
			return p, nil
		}
	}
	return nil, fmt.Errorf("no valid adjacent cold cave pair found")
}

func buildKchannelCleanupCave51(caveEntry uint64, ki *kchannelInfo) ([]byte, error) {
	dAcq, err := putRel32(caveEntry+15, ki.acqAddr)
	if err != nil {
		return nil, err
	}
	dFhd, err := putRel32(caveEntry+29, ki.fhdAddr)
	if err != nil {
		return nil, err
	}
	dRel, err := putRel32(caveEntry+46, ki.relAddr)
	if err != nil {
		return nil, err
	}
	dRet, err := putRel32(caveEntry+51, ki.fhdSite+5)
	if err != nil {
		return nil, err
	}
	buf := make([]byte, 0, 51)
	buf = append(buf, 0x48, 0x89, 0xf3)             // mov %rsi, %rbx
	buf = append(buf, 0x31, 0xf6)                   // xor %esi, %esi
	buf = append(buf, 0xba, 0x03, 0x00, 0x08, 0x00) // mov $0x80003, %edx
	buf = append(buf, 0xe8)                         // call rmDeviceGpuLocksAcquire
	buf = append(buf, dAcq[:]...)                   //
	buf = append(buf, 0x41, 0x89, 0xc5)             // mov %eax, %r13d
	buf = append(buf, 0x4c, 0x89, ki.gpuReg)        // mov %<gpuReg>, %rdi
	buf = append(buf, 0x48, 0x89, 0xde)             // mov %rbx, %rsi
	buf = append(buf, 0xe8)                         // call _kchannelFreeHalData
	buf = append(buf, dFhd[:]...)                   //
	buf = append(buf, 0x45, 0x85, 0xed)             // test %r13d, %r13d
	buf = append(buf, 0x75, 0x0c)                   // jne +12
	buf = append(buf, 0x4c, 0x89, ki.gpuReg)        // mov %<gpuReg>, %rdi
	buf = append(buf, 0x31, 0xf6, 0x31, 0xd2)       // xor %esi,%esi; xor %edx,%edx
	buf = append(buf, 0xe8)                         // call rmDeviceGpuLocksRelease
	buf = append(buf, dRel[:]...)                   //
	buf = append(buf, 0xe9)                         // jmp fhdSite+5
	buf = append(buf, dRet[:]...)                   //
	return buf, nil
}

func buildKchannelChangrpCave57(caveEntry, kcrSite, kcrAddr uint64, ki *kchannelInfo) ([]byte, error) {
	dAcq, err := putRel32(caveEntry+18, ki.acqAddr)
	if err != nil {
		return nil, err
	}
	dKcr, err := putRel32(caveEntry+35, kcrAddr)
	if err != nil {
		return nil, err
	}
	dRel, err := putRel32(caveEntry+52, ki.relAddr)
	if err != nil {
		return nil, err
	}
	dRet, err := putRel32(caveEntry+57, kcrSite+5)
	if err != nil {
		return nil, err
	}
	buf := make([]byte, 0, 57)
	buf = append(buf, 0x48, 0x89, 0xf3)             // mov %rsi, %rbx
	buf = append(buf, 0x49, 0x89, 0xd5)             // mov %rdx, %r13
	buf = append(buf, 0x31, 0xf6)                   // xor %esi, %esi
	buf = append(buf, 0xba, 0x03, 0x00, 0x08, 0x00) // mov $0x80003, %edx
	buf = append(buf, 0xe8)                         // call rmDeviceGpuLocksAcquire
	buf = append(buf, dAcq[:]...)                   //
	buf = append(buf, 0x4c, 0x89, 0xea)             // mov %r13, %rdx
	buf = append(buf, 0x41, 0x89, 0xc5)             // mov %eax, %r13d
	buf = append(buf, 0x4c, 0x89, ki.gpuReg)        // mov %<gpuReg>, %rdi
	buf = append(buf, 0x48, 0x89, 0xde)             // mov %rbx, %rsi
	buf = append(buf, 0xe8)                         // call kchangrpRemoveChannel
	buf = append(buf, dKcr[:]...)                   //
	buf = append(buf, 0x45, 0x85, 0xed)             // test %r13d, %r13d
	buf = append(buf, 0x75, 0x0c)                   // jne +12
	buf = append(buf, 0x4c, 0x89, ki.gpuReg)        // mov %<gpuReg>, %rdi
	buf = append(buf, 0x31, 0xf6, 0x31, 0xd2)       // xor %esi,%esi; xor %edx,%edx
	buf = append(buf, 0xe8)                         // call rmDeviceGpuLocksRelease
	buf = append(buf, dRel[:]...)                   //
	buf = append(buf, 0xe9)                         // jmp kcrSite+5
	buf = append(buf, dRet[:]...)                   //
	return buf, nil
}

// verifyPatchedKchanStub inspects bytes immediately preceding caveEntry to
// confirm a valid compacted stub, trailing NOPs, 4 R_X86_64_NONE relas, and a
// redirected 6-byte conditional branch. Returns (A, C, b2Br, b2NewTgt).
func verifyPatchedKchanStub(o *relocObj, ki *kchannelInfo, caveEntry uint64, caveLen int, allow68 bool) (uint64, uint64, uint64, uint64, error) {
	fnStart := ki.fn.value
	fnEnd := fnStart + ki.fn.size
	if caveEntry < fnStart+14 || caveEntry+uint64(caveLen) > fnEnd {
		return 0, 0, 0, 0, fmt.Errorf("caveEntry 0x%x out of function bounds", caveEntry)
	}
	checkCandidate := func(stubLen int, totalLen int, b2Off uint64, oldB2Off uint64, checkStub func(stub []byte, a uint64) bool) (uint64, uint64, uint64, uint64, bool) {
		if caveEntry < fnStart+uint64(stubLen) {
			return 0, 0, 0, 0, false
		}
		a := caveEntry - uint64(stubLen)
		c := a + uint64(totalLen)
		if c > fnEnd || caveEntry+uint64(caveLen) > c {
			return 0, 0, 0, 0, false
		}
		stub := o.text[a:caveEntry]
		if !checkStub(stub, a) {
			return 0, 0, 0, 0, false
		}
		pad := o.text[caveEntry+uint64(caveLen) : c]
		for _, b := range pad {
			if b != 0x90 {
				return 0, 0, 0, 0, false
			}
		}
		relas := o.textRelasInRange(a, c)
		if len(relas) != 4 {
			return 0, 0, 0, 0, false
		}
		for _, r := range relas {
			if !isFullyZeroedRela(r) {
				return 0, 0, 0, 0, false
			}
		}
		// Reject partial-state edits where blk2's branch still targets the
		// destroyed old blk2 entry (a + oldB2Off).
		for _, br := range findAllRelBranchesTo(ki.fb, fnStart, a+oldB2Off) {
			if br < a || br >= c {
				return 0, 0, 0, 0, false
			}
		}
		b2New := a + b2Off
		jcc := findJcc6Targets(ki.fb, fnStart, b2New)
		minJcc := 1
		if b2Off == 0 {
			// On 46+46 pairs b2New == a, which blk1's own incoming branch
			// already targets; require at least two incoming jcc branches so
			// omitting the -br redirect fails closed.
			minJcc = 2
		}
		if len(jcc) < minJcc {
			return 0, 0, 0, 0, false
		}
		return a, c, jcc[len(jcc)-1], b2New, true
	}

	// 14B stub (46+46, total 92B, b2New = A, old blk2 = A+46).
	if a, c, br, b2n, ok := checkCandidate(14, 92, 0, 46, func(st []byte, a uint64) bool {
		if !bytes.Equal(st[:10], []byte{0x45, 0x89, 0xee, 0x41, 0xbd, 0x01, 0x00, 0x00, 0x00, 0xe9}) {
			return false
		}
		t, ok := readRel32Target(st[10:14], a+14)
		return ok && t == ki.relLabel
	}); ok {
		return a, c, br, b2n, nil
	}
	// 22B stub (46+54, total 100B, b2New = A+5, old blk2 = A+46).
	if a, c, br, b2n, ok := checkCandidate(22, 100, 5, 46, func(st []byte, a uint64) bool {
		if !bytes.Equal(st[:7], []byte{0x45, 0x89, 0xee, 0xeb, 0x06, 0x41, 0xbe}) ||
			!bytes.Equal(st[11:18], []byte{0x41, 0xbd, 0x01, 0x00, 0x00, 0x00, 0xe9}) {
			return false
		}
		t, ok := readRel32Target(st[18:22], a+22)
		return ok && t == ki.relLabel
	}); ok {
		return a, c, br, b2n, nil
	}
	// 22B stub (54+46, total 100B, b2New = A+8, old blk2 = A+54).
	if a, c, br, b2n, ok := checkCandidate(22, 100, 8, 54, func(st []byte, a uint64) bool {
		if st[0] != 0x41 || st[1] != 0xbe ||
			!bytes.Equal(st[6:18], []byte{0xeb, 0x03, 0x45, 0x89, 0xee, 0x41, 0xbd, 0x01, 0x00, 0x00, 0x00, 0xe9}) {
			return false
		}
		t, ok := readRel32Target(st[18:22], a+22)
		return ok && t == ki.relLabel
	}); ok {
		return a, c, br, b2n, nil
	}
	// 50B stub (68+46, total 114B, b2New = A+36, old blk2 = A+68).
	if allow68 {
		if a, c, br, b2n, ok := checkCandidate(50, 114, 36, 68, func(st []byte, a uint64) bool {
			if !bytes.Equal(st[:6], []byte{0x45, 0x89, 0xee, 0x45, 0x31, 0xed}) || st[31] != 0xe9 {
				return false
			}
			t1, ok1 := readRel32Target(st[32:36], a+36)
			if !ok1 || t1 != ki.relLabel {
				return false
			}
			if !bytes.Equal(st[36:46], []byte{0x45, 0x89, 0xee, 0x41, 0xbd, 0x01, 0x00, 0x00, 0x00, 0xe9}) {
				return false
			}
			t2, ok2 := readRel32Target(st[46:50], a+50)
			return ok2 && t2 == ki.relLabel
		}); ok {
			return a, c, br, b2n, nil
		}
	}
	return 0, 0, 0, 0, fmt.Errorf("patched cave stub verification failed at 0x%x", caveEntry)
}

func locateKchannelCleanupLock(o *relocObj) (*PatchSite, error) {
	const rowName = "kchannel-cleanup-lock"
	ki, err := locateKchannelConstruct(o, rowName)
	if err != nil {
		return nil, err
	}

	op := ki.fb[ki.fhdPos]
	if op == 0xe8 && isActivePC32(ki.fhdRela) {
		if bytes.Contains(ki.fb, []byte{0x48, 0x89, 0xf3, 0x31, 0xf6, 0xba, 0x03, 0x00, 0x08, 0x00, 0xe8}) {
			return nil, fmt.Errorf("%s: wrapper cave already present while call is stock (partly edited)", rowName)
		}
		if brs := findAllRelBranchesTo(ki.fb, ki.fn.value, ki.fhdSite); len(brs) != 0 {
			return nil, fmt.Errorf("%s: unexpected branch directly targeting _kchannelFreeHalData call", rowName)
		}
		pair, err := findKchanCavePair(o, ki, false, 0, 0)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", rowName, err)
		}
		cave51, err := buildKchannelCleanupCave51(pair.caveEntry, ki)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", rowName, err)
		}
		padLen := int(pair.c-pair.a) - len(pair.stub) - len(cave51)
		if padLen < 0 {
			return nil, fmt.Errorf("%s: cave too small (%d)", rowName, padLen)
		}
		newCave := make([]byte, 0, int(pair.c-pair.a))
		newCave = append(newCave, pair.stub...)
		newCave = append(newCave, cave51...)
		newCave = append(newCave, bytes.Repeat([]byte{0x90}, padLen)...)

		dCall, err := putRel32(ki.fhdSite+5, pair.caveEntry)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", rowName, err)
		}
		newCall := append([]byte{0xe9}, dCall[:]...)

		dB2, err := putRel32(pair.b2Br+6, pair.b2NewTgt)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", rowName, err)
		}

		site := o.makeV065Site(rowName, pair.a, ki.fn, false, o.text[pair.a:pair.c], newCave, pair.relas...)
		site.extraSites = []PatchSite{
			o.makeV065Site(rowName+"-call", ki.fhdSite, ki.fn, false, o.text[ki.fhdSite:ki.fhdSite+5], newCall, ki.fhdRela.fileOffset),
			o.makeV065Site(rowName+"-br", pair.b2Br+2, ki.fn, false, o.text[pair.b2Br+2:pair.b2Br+6], dB2[:]),
		}
		return &site, nil
	}

	if op == 0xe9 && isFullyZeroedRela(ki.fhdRela) {
		caveEntry, ok := readRel32Target(ki.fb[ki.fhdPos+1:ki.fhdPos+5], ki.fhdSite+5)
		if !ok || caveEntry+51 > ki.fn.value+ki.fn.size {
			return nil, fmt.Errorf("%s: patched jump target out of range (partly edited)", rowName)
		}
		want51, err := buildKchannelCleanupCave51(caveEntry, ki)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", rowName, err)
		}
		if !bytes.Equal(o.text[caveEntry:caveEntry+51], want51) {
			return nil, fmt.Errorf("%s: cave bytes mismatch (partly edited)", rowName)
		}
		a, c, br, _, err := verifyPatchedKchanStub(o, ki, caveEntry, 51, false)
		if err != nil {
			return nil, fmt.Errorf("%s: %w (partly edited)", rowName, err)
		}
		relas := o.textRelasInRange(a, c)
		relaOffs := make([]uint64, len(relas))
		for i, r := range relas {
			relaOffs[i] = r.fileOffset
		}
		curCave := o.text[a:c]
		site := o.makeV065Site(rowName, a, ki.fn, true, curCave, curCave, relaOffs...)
		site.extraSites = []PatchSite{
			o.makeV065Site(rowName+"-call", ki.fhdSite, ki.fn, true, o.text[ki.fhdSite:ki.fhdSite+5], o.text[ki.fhdSite:ki.fhdSite+5], ki.fhdRela.fileOffset),
			o.makeV065Site(rowName+"-br", br+2, ki.fn, true, o.text[br+2:br+6], o.text[br+2:br+6]),
		}
		return &site, nil
	}

	return nil, fmt.Errorf("%s: unexpected state at _kchannelFreeHalData call (partly edited)", rowName)
}

func locateKchannelChangrpRemoveLock(o *relocObj) (*PatchSite, error) {
	const rowName = "kchannel-changrp-remove-lock"
	ki, err := locateKchannelConstruct(o, rowName)
	if err != nil {
		return nil, err
	}

	// Locate `test %r13b, %r13b; jne kcrBlk` in cleanup: between m20Pos and fhdPos.
	if ki.fhdPos <= ki.m20Pos {
		return nil, fmt.Errorf("%s: _kchannelFreeHalData precedes cleanup anchor", rowName)
	}
	sub := ki.fb[ki.m20Pos:ki.fhdPos]
	jnePat := []byte{0x45, 0x84, 0xed, 0x0f, 0x85}
	jneRel := bytes.Index(sub, jnePat)
	if jneRel < 0 || bytes.Index(sub[jneRel+1:], jnePat) >= 0 || jneRel+9 > len(sub) {
		return nil, fmt.Errorf("%s: test %%r13b; jne kcrBlk anchor not unique", rowName)
	}
	jneAbs := ki.m20Pos + jneRel
	kcrBlk, ok := readRel32Target(ki.fb[jneAbs+5:jneAbs+9], ki.fn.value+uint64(jneAbs+9))
	if !ok || kcrBlk < ki.fn.value || kcrBlk+8 > ki.fn.value+ki.fn.size {
		return nil, fmt.Errorf("%s: kcrBlk target 0x%x out of function bounds", rowName, kcrBlk)
	}
	kcrBlkOff := int(kcrBlk - ki.fn.value)
	kcrHi := kcrBlkOff + 0x18
	if kcrHi > len(ki.fb) {
		kcrHi = len(ki.fb)
	}

	var (
		kcrPos  int
		kcrSite uint64
		kcrRela objRela
		kcrAddr uint64
		kcrHits int
	)
	for p := kcrBlkOff; p+8 <= kcrHi; p++ {
		if ki.fb[p] == 0x4c && ki.fb[p+1] == 0x89 && ki.fb[p+2] == ki.gpuReg && (ki.fb[p+3] == 0xe8 || ki.fb[p+3] == 0xe9) {
			rel, err := o.relocAt(ki.fn.value + uint64(p+4))
			if err != nil {
				continue
			}
			var addr uint64
			if ki.fb[p+3] == 0xe8 {
				if !isActivePC32(rel) {
					continue
				}
				addr, err = o.resolveIntraTextRela(rel)
				if err != nil {
					continue
				}
			} else {
				if !isFullyZeroedRela(rel) {
					continue
				}
				caveEntry, ok := readRel32Target(ki.fb[p+4:p+8], ki.fn.value+uint64(p+8))
				if !ok || caveEntry < ki.fn.value || caveEntry+57 > ki.fn.value+ki.fn.size || o.text[caveEntry+30] != 0xe8 {
					continue
				}
				tgt, ok := readRel32Target(o.text[caveEntry+31:caveEntry+35], caveEntry+35)
				if !ok || tgt >= uint64(len(o.text)) || (tgt >= ki.fn.value && tgt < ki.fn.value+ki.fn.size) {
					continue
				}
				addr = tgt
			}
			kcrPos = p + 3
			kcrSite = ki.fn.value + uint64(kcrPos)
			kcrRela = rel
			kcrAddr = addr
			kcrHits++
		}
	}
	if kcrHits != 1 {
		return nil, fmt.Errorf("%s: expected 1 kchangrpRemoveChannel call in kcrBlk, found %d", rowName, kcrHits)
	}

	// Determine Layer 1's reserved cave [a1, c1) for commutativity regardless of apply order.
	var a1, c1 uint64
	if ki.fb[ki.fhdPos] == 0xe9 && isFullyZeroedRela(ki.fhdRela) {
		ce1, ok := readRel32Target(ki.fb[ki.fhdPos+1:ki.fhdPos+5], ki.fhdSite+5)
		if !ok {
			return nil, fmt.Errorf("%s: invalid Layer 1 jump target", rowName)
		}
		var verr error
		a1, c1, _, _, verr = verifyPatchedKchanStub(o, ki, ce1, 51, false)
		if verr != nil {
			return nil, fmt.Errorf("%s: Layer 1 cave invalid: %w", rowName, verr)
		}
	} else {
		p1, err := findKchanCavePair(o, ki, false, 0, 0)
		if err != nil {
			return nil, fmt.Errorf("%s: Layer 1 cave lookup failed: %w", rowName, err)
		}
		a1, c1 = p1.a, p1.c
	}

	op := ki.fb[kcrPos]
	if op == 0xe8 && isActivePC32(kcrRela) {
		if bytes.Contains(ki.fb, []byte{0x48, 0x89, 0xf3, 0x49, 0x89, 0xd5, 0x31, 0xf6, 0xba, 0x03, 0x00, 0x08, 0x00, 0xe8}) {
			return nil, fmt.Errorf("%s: wrapper cave already present while call is stock (partly edited)", rowName)
		}
		pair, err := findKchanCavePair(o, ki, true, a1, c1)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", rowName, err)
		}
		cave57, err := buildKchannelChangrpCave57(pair.caveEntry, kcrSite, kcrAddr, ki)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", rowName, err)
		}
		padLen := int(pair.c-pair.a) - len(pair.stub) - len(cave57)
		if padLen < 0 {
			return nil, fmt.Errorf("%s: cave too small (%d)", rowName, padLen)
		}
		newCave := make([]byte, 0, int(pair.c-pair.a))
		newCave = append(newCave, pair.stub...)
		newCave = append(newCave, cave57...)
		newCave = append(newCave, bytes.Repeat([]byte{0x90}, padLen)...)

		dCall, err := putRel32(kcrSite+5, pair.caveEntry)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", rowName, err)
		}
		newCall := append([]byte{0xe9}, dCall[:]...)

		dB2, err := putRel32(pair.b2Br+6, pair.b2NewTgt)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", rowName, err)
		}

		site := o.makeV065Site(rowName, pair.a, ki.fn, false, o.text[pair.a:pair.c], newCave, pair.relas...)
		site.extraSites = []PatchSite{
			o.makeV065Site(rowName+"-call", kcrSite, ki.fn, false, o.text[kcrSite:kcrSite+5], newCall, kcrRela.fileOffset),
			o.makeV065Site(rowName+"-br", pair.b2Br+2, ki.fn, false, o.text[pair.b2Br+2:pair.b2Br+6], dB2[:]),
		}
		return &site, nil
	}

	if op == 0xe9 && isFullyZeroedRela(kcrRela) {
		caveEntry, ok := readRel32Target(ki.fb[kcrPos+1:kcrPos+5], kcrSite+5)
		if !ok || caveEntry+57 > ki.fn.value+ki.fn.size {
			return nil, fmt.Errorf("%s: patched jump target out of range (partly edited)", rowName)
		}
		want57, err := buildKchannelChangrpCave57(caveEntry, kcrSite, kcrAddr, ki)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", rowName, err)
		}
		if !bytes.Equal(o.text[caveEntry:caveEntry+57], want57) {
			return nil, fmt.Errorf("%s: cave bytes mismatch (partly edited)", rowName)
		}
		a, c, br, _, err := verifyPatchedKchanStub(o, ki, caveEntry, 57, true)
		if err != nil {
			return nil, fmt.Errorf("%s: %w (partly edited)", rowName, err)
		}
		relas := o.textRelasInRange(a, c)
		relaOffs := make([]uint64, len(relas))
		for i, r := range relas {
			relaOffs[i] = r.fileOffset
		}
		curCave := o.text[a:c]
		site := o.makeV065Site(rowName, a, ki.fn, true, curCave, curCave, relaOffs...)
		site.extraSites = []PatchSite{
			o.makeV065Site(rowName+"-call", kcrSite, ki.fn, true, o.text[kcrSite:kcrSite+5], o.text[kcrSite:kcrSite+5], kcrRela.fileOffset),
			o.makeV065Site(rowName+"-br", br+2, ki.fn, true, o.text[br+2:br+6], o.text[br+2:br+6]),
		}
		return &site, nil
	}

	return nil, fmt.Errorf("%s: unexpected state at kchangrpRemoveChannel call (partly edited)", rowName)
}

// ---- Row 3: vbar2-cachedmaplist-guard (Unified :651 listHead + :683 listTail) ----

func locateVbar2CachedMapListGuard(o *relocObj) (*PatchSite, error) {
	const rowName = "vbar2-cachedmaplist-guard"

	type cand struct {
		fn       objSym
		fb       []byte
		sitePos  int
		listReg  byte // 0xef (%r13 R620) or 0xff (%r15 R580)
		gpuReg   byte // 0xf7 (%r14 R620) or 0xef (%r13 R580)
		evictOff [4]byte
		isR620   bool
	}

	var cands []cand
	for _, fn := range o.textFuncs {
		if fn.size < 0x300 {
			continue
		}
		fb := o.text[fn.value : fn.value+fn.size]
		for p := 8; p+0x31 <= len(fb); p++ {
			if fb[p-8] != 0x4c || fb[p-7] != 0x89 {
				continue
			}
			lreg := fb[p-6]
			if lreg != 0xef && lreg != 0xff {
				continue
			}
			if !bytes.Equal(fb[p-5:p], []byte{0xe8, 0, 0, 0, 0}) {
				continue
			}
			if fb[p+14] != 0x83 || fb[p+15] != 0x83 || fb[p+18] != 0x00 || fb[p+19] != 0x00 || fb[p+20] != 0x01 {
				continue
			}
			if !bytes.Equal(fb[p+21:p+29], []byte{0xb9, 0x03, 0x00, 0x00, 0x00, 0x48, 0x89, 0xde}) {
				continue
			}
			if fb[p+29] != 0x4c || fb[p+30] != 0x89 {
				continue
			}
			greg := fb[p+31]
			isR620 := lreg == 0xef
			if (isR620 && greg != 0xf7) || (!isR620 && greg != 0xef) {
				continue
			}
			if !bytes.Equal(fb[p+0x2d:p+0x31], []byte{0x85, 0xc0, 0x75, 0xc7}) {
				continue
			}
			var eoff [4]byte
			copy(eoff[:], fb[p+16:p+20])
			cands = append(cands, cand{
				fn:       fn,
				fb:       fb,
				sitePos:  p,
				listReg:  lreg,
				gpuReg:   greg,
				evictOff: eoff,
				isR620:   isR620,
			})
		}
	}
	if len(cands) == 0 {
		return nil, fmt.Errorf("%s: kbusMapBar2ApertureCached_VBAR2 not found: %w", rowName, errNotFound)
	}
	if len(cands) > 1 {
		return nil, fmt.Errorf("%s: %d candidates (want 1)", rowName, len(cands))
	}
	c := cands[0]
	siteVA := c.fn.value + uint64(c.sitePos)
	loopExitVA := siteVA + 0x31

	// Determine stock vs patched candidate at site651 and locate cold (40B).
	sBytes := c.fb[c.sitePos : c.sitePos+14]
	var (
		coldVA      uint64
		sitePatched bool
	)
	if bytes.Equal(sBytes[:10], []byte{0x48, 0x83, 0x78, 0x10, 0x00, 0x48, 0x89, 0xc2, 0x0f, 0x84}) {
		var ok bool
		coldVA, ok = readRel32Target(sBytes[10:14], siteVA+14)
		if !ok {
			return nil, fmt.Errorf("%s: invalid stock cold target", rowName)
		}
		sitePatched = false
	} else if bytes.Equal(sBytes[:5], []byte{0x48, 0x85, 0xc0, 0x0f, 0x84}) &&
		bytes.Equal(sBytes[9:14], []byte{0x48, 0x89, 0xc2, 0x66, 0x90}) {
		var ok bool
		coldVA, ok = readRel32Target(sBytes[5:9], siteVA+9)
		if !ok {
			return nil, fmt.Errorf("%s: invalid patched cold target", rowName)
		}
		sitePatched = true
	} else {
		return nil, fmt.Errorf("%s: unexpected bytes at :651 site (partly edited)", rowName)
	}
	if coldVA < c.fn.value || coldVA+40 > c.fn.value+c.fn.size {
		return nil, fmt.Errorf("%s: cold block 0x%x out of function bounds", rowName, coldVA)
	}
	coldRelas := o.textRelasInRange(coldVA, coldVA+40)
	if len(coldRelas) != 2 {
		return nil, fmt.Errorf("%s: expected 2 relas in cold block, found %d", rowName, len(coldRelas))
	}

	// Locate ehFailVA and laSite via untouched eheapFree indirect-thunk call.
	var (
		ehFailPat []byte
		ehRelaOff int
		laLen     int
		laRelaOff int
	)
	if c.isR620 {
		ehFailPat = []byte{0x48, 0x8b, 0x7d, 0x08, 0x48, 0x8b, 0x75, 0x30, 0x48, 0x8b, 0x47, 0x18, 0xe8, 0, 0, 0, 0}
		ehRelaOff = 13
		laLen = 15
		laRelaOff = 11
	} else {
		ehFailPat = []byte{0x48, 0x8b, 0x7d, 0x10, 0x48, 0x8b, 0x75, 0x50, 0x45, 0x31, 0xff, 0x48, 0x8b, 0x47, 0x10, 0xe8, 0, 0, 0, 0}
		ehRelaOff = 16
		laLen = 12
		laRelaOff = 8
	}
	ehPos := bytes.Index(c.fb, ehFailPat)
	if ehPos < 0 || bytes.Index(c.fb[ehPos+1:], ehFailPat) >= 0 {
		return nil, fmt.Errorf("%s: ehFailVA anchor not unique", rowName)
	}
	ehFailVA := c.fn.value + uint64(ehPos)
	if rEh, err := o.relocAt(ehFailVA + uint64(ehRelaOff)); err != nil || !isActivePC32(rEh) || rEh.symName != "__x86_indirect_thunk_rax" {
		return nil, fmt.Errorf("%s: ehFailVA missing __x86_indirect_thunk_rax reloc", rowName)
	}
	laVA := ehFailVA + uint64(len(ehFailPat))
	if laVA+uint64(laLen)+5 > c.fn.value+c.fn.size || o.text[laVA+uint64(laLen)] != 0xe9 {
		return nil, fmt.Errorf("%s: missing jmp retNullVA after laSite", rowName)
	}
	retNullVA, ok := readRel32Target(o.text[laVA+uint64(laLen)+1:laVA+uint64(laLen)+5], laVA+uint64(laLen)+5)
	if !ok || retNullVA < c.fn.value || retNullVA >= c.fn.value+c.fn.size {
		return nil, fmt.Errorf("%s: invalid retNullVA target", rowName)
	}
	laRela, err := o.relocAt(laVA + uint64(laRelaOff))
	if err != nil {
		return nil, fmt.Errorf("%s: missing listAppend reloc at laSite: %w", rowName, err)
	}

	// Compute cold sub-entry addresses:
	// R620: :651 heal [0..13), laTramp [13..29), nullExit [29..37), pad [37..40)
	// R580: :651 heal [0..13), laTramp [13..30), nullExit [30..38), pad [38..40)
	laTrampVA := coldVA + 13
	nullExitVA := coldVA + 29
	if !c.isR620 {
		nullExitVA = coldVA + 30
	}

	var listAppendAddr uint64
	if isActivePC32(laRela) {
		listAppendAddr, err = o.resolveIntraTextRela(laRela)
		if err != nil {
			return nil, fmt.Errorf("%s: resolve listAppend: %w", rowName, err)
		}
	} else if isFullyZeroedRela(laRela) {
		callOff := uint64(6)
		if !c.isR620 {
			callOff = 7
		}
		if o.text[laTrampVA+callOff] != 0xe8 {
			return nil, fmt.Errorf("%s: missing patched listAppend call in laTramp (partly edited)", rowName)
		}
		tgt, ok := readRel32Target(o.text[laTrampVA+callOff+1:laTrampVA+callOff+5], laTrampVA+callOff+5)
		if !ok || tgt >= uint64(len(o.text)) || (tgt >= c.fn.value && tgt < c.fn.value+c.fn.size) {
			return nil, fmt.Errorf("%s: invalid patched listAppend target (partly edited)", rowName)
		}
		listAppendAddr = tgt
	} else {
		return nil, fmt.Errorf("%s: unexpected laSite reloc state (partly edited)", rowName)
	}

	// Build expected newSite (14B), newCold (40B), newLa (15B/12B).
	dCold, err := putRel32(siteVA+9, coldVA)
	if err != nil {
		return nil, err
	}
	newSite := make([]byte, 0, 14)
	newSite = append(newSite, 0x48, 0x85, 0xc0, 0x0f, 0x84)
	newSite = append(newSite, dCold[:]...)
	newSite = append(newSite, 0x48, 0x89, 0xc2, 0x66, 0x90)

	newCold := make([]byte, 0, 40)
	dLoopExit, err := putRel32(coldVA+13, loopExitVA)
	if err != nil {
		return nil, err
	}
	if c.isR620 {
		newCold = append(newCold, 0x41, 0xc7, 0x45, 0x10, 0, 0, 0, 0, 0xe9)
	} else {
		newCold = append(newCold, 0x41, 0xc7, 0x47, 0x10, 0, 0, 0, 0, 0xe9)
	}
	newCold = append(newCold, dLoopExit[:]...)
	if c.isR620 {
		// laTramp (16B): mov %r13,%rsi; xor %r13d,%r13d; call listAppend; jmp retNullVA
		dLA, err := putRel32(laTrampVA+11, listAppendAddr)
		if err != nil {
			return nil, err
		}
		dRN, err := putRel32(laTrampVA+16, retNullVA)
		if err != nil {
			return nil, err
		}
		newCold = append(newCold, 0x4c, 0x89, 0xee, 0x45, 0x31, 0xed, 0xe8)
		newCold = append(newCold, dLA[:]...)
		newCold = append(newCold, 0xe9)
		newCold = append(newCold, dRN[:]...)
		// nullExit (8B): xor %r13d,%r13d; jmp ehFailVA
		dEH, err := putRel32(nullExitVA+8, ehFailVA)
		if err != nil {
			return nil, err
		}
		newCold = append(newCold, 0x45, 0x31, 0xed, 0xe9)
		newCold = append(newCold, dEH[:]...)
		newCold = append(newCold, 0x90, 0x90, 0x90)
	} else {
		// laTramp (17B): mov 0x8(%rbp),%rdi; mov %r14,%rsi; call listAppend; jmp retNullVA
		dLA, err := putRel32(laTrampVA+12, listAppendAddr)
		if err != nil {
			return nil, err
		}
		dRN, err := putRel32(laTrampVA+17, retNullVA)
		if err != nil {
			return nil, err
		}
		newCold = append(newCold, 0x48, 0x8b, 0x7d, 0x08, 0x4c, 0x89, 0xf6, 0xe8)
		newCold = append(newCold, dLA[:]...)
		newCold = append(newCold, 0xe9)
		newCold = append(newCold, dRN[:]...)
		// nullExit (8B): xor %r14d,%r14d; jmp ehFailVA
		dEH, err := putRel32(nullExitVA+8, ehFailVA)
		if err != nil {
			return nil, err
		}
		newCold = append(newCold, 0x45, 0x31, 0xf6, 0xe9)
		newCold = append(newCold, dEH[:]...)
		newCold = append(newCold, 0x90, 0x90)
	}

	newLa := make([]byte, 0, laLen)
	if c.isR620 {
		dTramp, err := putRel32(laVA+14, laTrampVA)
		if err != nil {
			return nil, err
		}
		newLa = append(newLa, 0x4d, 0x85, 0xed, 0x74, 0x0a, 0x48, 0x8b, 0x7d, 0x10, 0xe9)
		newLa = append(newLa, dTramp[:]...)
		newLa = append(newLa, 0x90)
	} else {
		dTramp, err := putRel32(laVA+10, laTrampVA)
		if err != nil {
			return nil, err
		}
		newLa = append(newLa, 0x4d, 0x85, 0xf6, 0x74, 0x07, 0xe9)
		newLa = append(newLa, dTramp[:]...)
		newLa = append(newLa, 0x66, 0x90)
	}

	// Locate tailBlk (stock 39B + 1B/9B align NOP, or patched 40B/48B).
	stockTailPrefix := []byte{
		0x83, 0x83, c.evictOff[0], c.evictOff[1], c.evictOff[2], c.evictOff[3], 0x01,
		0x4c, 0x89, c.listReg,
		0xe8, 0, 0, 0, 0,
		0xb9, 0x03, 0x00, 0x00, 0x00,
		0x48, 0x89, 0xde,
		0x4c, 0x89, c.gpuReg,
		0x48, 0x89, 0xc2,
		0xe8, 0, 0, 0, 0,
		0xe9,
	}
	var (
		tailVA       uint64
		tailLen      int
		listTailAddr uint64
		freeMapAddr  uint64
		afterFreeVA  uint64
		tailRelas    []objRela
		tailPatched  bool
	)
	if tPos := bytes.Index(c.fb, stockTailPrefix); tPos >= 0 {
		if bytes.Index(c.fb[tPos+1:], stockTailPrefix) >= 0 {
			return nil, fmt.Errorf("%s: ambiguous stock tailBlk", rowName)
		}
		tailVA = c.fn.value + uint64(tPos)
		if tailVA+40 > c.fn.value+c.fn.size {
			return nil, fmt.Errorf("%s: stock tailBlk truncated", rowName)
		}
		af, ok := readRel32Target(o.text[tailVA+35:tailVA+39], tailVA+39)
		if !ok {
			return nil, fmt.Errorf("%s: invalid tailBlk afterFree target", rowName)
		}
		afterFreeVA = af
		if o.text[tailVA+39] == 0x90 {
			tailLen = 40
		} else if tailVA+48 <= c.fn.value+c.fn.size && bytes.Equal(o.text[tailVA+39:tailVA+48], []byte{0x66, 0x0f, 0x1f, 0x84, 0, 0, 0, 0, 0}) {
			tailLen = 48
		} else {
			return nil, fmt.Errorf("%s: unexpected alignment padding after stock tailBlk", rowName)
		}
		tailRelas = o.textRelasInRange(tailVA, tailVA+uint64(tailLen))
		if len(tailRelas) != 2 || tailRelas[0].offset != tailVA+11 || tailRelas[1].offset != tailVA+30 {
			return nil, fmt.Errorf("%s: unexpected stock tailBlk relas", rowName)
		}
		if listTailAddr, err = o.resolveIntraTextRela(tailRelas[0]); err != nil {
			return nil, fmt.Errorf("%s: resolve listTail: %w", rowName, err)
		}
		if freeMapAddr, err = o.resolveIntraTextRela(tailRelas[1]); err != nil {
			return nil, fmt.Errorf("%s: resolve freeMap: %w", rowName, err)
		}
		tailPatched = false
	} else {
		// Scan for patched tailBlk.
		patchedMid := []byte{0x31, 0xc9, 0xb1, 0x03, 0x48, 0x89, 0xde, 0x4c, 0x89, c.gpuReg, 0x48, 0x89, 0xc2, 0xe8}
		hits := 0
		for pos := 0; pos+40 <= len(c.fb); {
			idx := bytes.Index(c.fb[pos:], patchedMid)
			if idx < 0 {
				break
			}
			midAbs := pos + idx
			pos = midAbs + 1
			if midAbs < 17 || midAbs+23 > len(c.fb) {
				continue
			}
			tPos := midAbs - 17
			tVA := c.fn.value + uint64(tPos)
			if c.fb[tPos] != 0x4c || c.fb[tPos+1] != 0x89 || c.fb[tPos+2] != c.listReg || c.fb[tPos+3] != 0xe8 {
				continue
			}
			if !bytes.Equal(c.fb[tPos+8:tPos+13], []byte{0x48, 0x85, 0xc0, 0x0f, 0x84}) || c.fb[tPos+35] != 0xe9 {
				continue
			}
			ne, ok := readRel32Target(c.fb[tPos+13:tPos+17], tVA+17)
			if !ok || ne != nullExitVA {
				continue
			}
			af, ok := readRel32Target(c.fb[tPos+36:tPos+40], tVA+40)
			if !ok {
				continue
			}
			tLen := 40
			if !c.isR620 && tVA+48 <= c.fn.value+c.fn.size && bytes.Equal(o.text[tVA+40:tVA+48], bytes.Repeat([]byte{0x90}, 8)) {
				tLen = 48
			}
			tRelas := o.textRelasInRange(tVA, tVA+uint64(tLen))
			if len(tRelas) != 2 || tRelas[0].offset != tVA+11 || tRelas[1].offset != tVA+30 {
				continue
			}
			if !isFullyZeroedRela(tRelas[0]) || !isFullyZeroedRela(tRelas[1]) {
				continue
			}
			ltA, ok1 := readRel32Target(c.fb[tPos+4:tPos+8], tVA+8)
			fmA, ok2 := readRel32Target(c.fb[tPos+31:tPos+35], tVA+35)
			if !ok1 || !ok2 || ltA >= uint64(len(o.text)) || fmA >= uint64(len(o.text)) ||
				(ltA >= c.fn.value && ltA < c.fn.value+c.fn.size) ||
				(fmA >= c.fn.value && fmA < c.fn.value+c.fn.size) {
				continue
			}
			tailVA = tVA
			tailLen = tLen
			listTailAddr = ltA
			freeMapAddr = fmA
			afterFreeVA = af
			tailRelas = tRelas
			tailPatched = true
			hits++
		}
		if hits != 1 {
			return nil, fmt.Errorf("%s: tailBlk not found (hits=%d, partly edited)", rowName, hits)
		}
	}

	// Build expected newTail (40B or 48B).
	dLT, err := putRel32(tailVA+8, listTailAddr)
	if err != nil {
		return nil, err
	}
	dNE, err := putRel32(tailVA+17, nullExitVA)
	if err != nil {
		return nil, err
	}
	dFM, err := putRel32(tailVA+35, freeMapAddr)
	if err != nil {
		return nil, err
	}
	dAF, err := putRel32(tailVA+40, afterFreeVA)
	if err != nil {
		return nil, err
	}
	newTail := make([]byte, 0, tailLen)
	newTail = append(newTail, 0x4c, 0x89, c.listReg, 0xe8)
	newTail = append(newTail, dLT[:]...)
	newTail = append(newTail, 0x48, 0x85, 0xc0, 0x0f, 0x84)
	newTail = append(newTail, dNE[:]...)
	newTail = append(newTail, 0x31, 0xc9, 0xb1, 0x03, 0x48, 0x89, 0xde, 0x4c, 0x89, c.gpuReg, 0x48, 0x89, 0xc2, 0xe8)
	newTail = append(newTail, dFM[:]...)
	newTail = append(newTail, 0xe9)
	newTail = append(newTail, dAF[:]...)
	if tailLen > 40 {
		newTail = append(newTail, bytes.Repeat([]byte{0x90}, tailLen-40)...)
	}

	// Verify stock vs patched consistency across all 4 regions and all 5 relas.
	wantStockLa := []byte{0x48, 0x8b, 0x7d, 0x08, 0x4c, 0x89, 0xf6, 0xe8, 0, 0, 0, 0}
	if c.isR620 {
		wantStockLa = []byte{0x48, 0x8b, 0x7d, 0x10, 0x4c, 0x89, 0xee, 0x45, 0x31, 0xed, 0xe8, 0, 0, 0, 0}
	}

	curCold := o.text[coldVA : coldVA+40]
	curLa := o.text[laVA : laVA+uint64(laLen)]
	curTail := o.text[tailVA : tailVA+uint64(tailLen)]

	if !sitePatched && !tailPatched {
		// Verify stock invariants on cold + laSite + all 5 active PC32 relas.
		if !bytes.Contains(curCold, []byte{0x8b, 0x02, 0x00, 0x00}) || curCold[35] != 0xe9 {
			return nil, fmt.Errorf("%s: stock cold block signature mismatch", rowName)
		}
		tBack, ok := readRel32Target(curCold[36:40], coldVA+40)
		if !ok || tBack != siteVA+14 {
			return nil, fmt.Errorf("%s: stock cold block jump-back mismatch", rowName)
		}
		if brs := findAllRelBranchesTo(c.fb, c.fn.value, coldVA); len(brs) != 1 || brs[0] != siteVA+8 {
			return nil, fmt.Errorf("%s: unexpected incoming branches to cold block (%d)", rowName, len(brs))
		}
		if !bytes.Equal(curLa, wantStockLa) {
			return nil, fmt.Errorf("%s: stock laSite mismatch (partly edited)", rowName)
		}
		if !isActivePC32(coldRelas[0]) || !isActivePC32(coldRelas[1]) ||
			!isActivePC32(tailRelas[0]) || !isActivePC32(tailRelas[1]) || !isActivePC32(laRela) {
			return nil, fmt.Errorf("%s: stock relas not all active (partly edited)", rowName)
		}
		site := o.makeV065Site(rowName, coldVA, c.fn, false, curCold, newCold, coldRelas[0].fileOffset, coldRelas[1].fileOffset)
		site.extraSites = []PatchSite{
			o.makeV065Site(rowName+"-head", siteVA, c.fn, false, sBytes, newSite),
			o.makeV065Site(rowName+"-tail", tailVA, c.fn, false, curTail, newTail, tailRelas[0].fileOffset, tailRelas[1].fileOffset),
			o.makeV065Site(rowName+"-append", laVA, c.fn, false, curLa, newLa, laRela.fileOffset),
		}
		return &site, nil
	}

	if sitePatched && tailPatched &&
		bytes.Equal(sBytes, newSite) &&
		bytes.Equal(curCold, newCold) &&
		bytes.Equal(curTail, newTail) &&
		bytes.Equal(curLa, newLa) &&
		isFullyZeroedRela(coldRelas[0]) && isFullyZeroedRela(coldRelas[1]) &&
		isFullyZeroedRela(tailRelas[0]) && isFullyZeroedRela(tailRelas[1]) &&
		isFullyZeroedRela(laRela) {
		site := o.makeV065Site(rowName, coldVA, c.fn, true, curCold, newCold, coldRelas[0].fileOffset, coldRelas[1].fileOffset)
		site.extraSites = []PatchSite{
			o.makeV065Site(rowName+"-head", siteVA, c.fn, true, sBytes, newSite),
			o.makeV065Site(rowName+"-tail", tailVA, c.fn, true, curTail, newTail, tailRelas[0].fileOffset, tailRelas[1].fileOffset),
			o.makeV065Site(rowName+"-append", laVA, c.fn, true, curLa, newLa, laRela.fileOffset),
		}
		return &site, nil
	}

	return nil, fmt.Errorf("%s: inconsistent site state (partly edited)", rowName)
}

// ---- Row 4: vbar2-cpu-invis-eheap-leak (S1-10) ----

func locateVbar2CpuInvisEheapLeak(o *relocObj) (*PatchSite, error) {
	const rowName = "vbar2-cpu-invis-eheap-leak"
	inv1 := []byte{0xbf, 0x45, 0x27, 0x7c, 0x0e}
	inv2 := []byte{0xbe, 0x6d, 0x72, 0x76, 0x6e}
	inv3 := []byte{0x41, 0xb8, 0x1a, 0x00, 0x00, 0x00, 0xe9}

	var matches []objSym
	for _, fn := range o.textFuncs {
		if fn.size >= 0x300 {
			continue
		}
		fb := o.text[fn.value : fn.value+fn.size]
		if bytes.Contains(fb, inv1) && bytes.Contains(fb, inv2) && bytes.Contains(fb, inv3) {
			matches = append(matches, fn)
		}
	}
	if len(matches) == 0 {
		return nil, fmt.Errorf("%s: kbusMapCpuInvisibleBar2Aperture_VBAR2 not found: %w", rowName, errNotFound)
	}
	if len(matches) > 1 {
		return nil, fmt.Errorf("%s: %d candidates (want 1)", rowName, len(matches))
	}
	fn := matches[0]
	fb := o.text[fn.value : fn.value+fn.size]

	freeAnchor := []byte{0x45, 0x85, 0xc0, 0x74, 0x20, 0x49, 0x8b, 0x47}
	fPos := bytes.Index(fb, freeAnchor)
	if fPos < 0 || bytes.Index(fb[fPos+1:], freeAnchor) >= 0 {
		return nil, fmt.Errorf("%s: eheapFree cleanup anchor not unique", rowName)
	}
	freeVA := fn.value + uint64(fPos+5)
	epiVA := freeVA + 0x20

	jPos := bytes.Index(fb, inv3)
	if jPos < 0 || bytes.Index(fb[jPos+1:], inv3) >= 0 || jPos+len(inv3)+4 > len(fb) {
		return nil, fmt.Errorf("%s: err-jump anchor not unique", rowName)
	}
	jmpVA := fn.value + uint64(jPos+6)
	siteVA := jmpVA + 1

	curTgt, ok := readRel32Target(o.text[siteVA:siteVA+4], jmpVA+5)
	if !ok {
		return nil, fmt.Errorf("%s: invalid jump target", rowName)
	}
	oldB, err := putRel32(jmpVA+5, epiVA)
	if err != nil {
		return nil, err
	}
	newB, err := putRel32(jmpVA+5, freeVA)
	if err != nil {
		return nil, err
	}
	if curTgt == epiVA {
		s := o.makeV065Site(rowName, siteVA, fn, false, oldB[:], newB[:])
		return &s, nil
	}
	if curTgt == freeVA {
		s := o.makeV065Site(rowName, siteVA, fn, true, oldB[:], newB[:])
		return &s, nil
	}
	return nil, fmt.Errorf("%s: unexpected jump target 0x%x (want 0x%x or 0x%x)", rowName, curTgt, epiVA, freeVA)
}

// ---- Row 5: vidmem-copy-lock-leak (S1-01, R620-only) ----

func locateVidmemCopyLockLeak(o *relocObj) (*PatchSite, error) {
	const rowName = "vidmem-copy-lock-leak"
	inv1 := []byte{0xbf, 0xc2, 0xfd, 0x6e, 0x0e}
	inv2 := []byte{0xba, 0x00, 0x20, 0x00, 0x00, 0x31, 0xf6, 0x4c, 0x89, 0xe7, 0xe8, 0, 0, 0, 0, 0xc6, 0x45, 0x10, 0x01}
	inv3 := []byte{0x48, 0xc7, 0x45, 0x10, 0, 0, 0, 0, 0x45, 0x31, 0xed, 0x31, 0xdb, 0xc6, 0x45, 0x6b, 0x00}

	var matches []objSym
	for _, fn := range o.textFuncs {
		fb := o.text[fn.value : fn.value+fn.size]
		if bytes.Contains(fb, inv1) && bytes.Contains(fb, inv2) && bytes.Contains(fb, inv3) {
			matches = append(matches, fn)
		}
	}
	if len(matches) == 0 {
		return nil, fmt.Errorf("%s: R620 vidmemConstruct_IMPL not found: %w", rowName, errNotFound)
	}
	if len(matches) > 1 {
		return nil, fmt.Errorf("%s: %d candidates (want 1)", rowName, len(matches))
	}
	fn := matches[0]
	fb := o.text[fn.value : fn.value+fn.size]

	mPos := bytes.Index(fb, inv3)
	if mPos < 47 || bytes.Index(fb[mPos+1:], inv3) >= 0 {
		return nil, fmt.Errorf("%s: mergeVA anchor not unique or too close to start", rowName)
	}
	mergeVA := fn.value + uint64(mPos)
	defVA := mergeVA - 38
	if !bytes.Equal(fb[mPos-47:mPos-42], []byte{0x83, 0xf8, 0x02, 0x0f, 0x84}) {
		return nil, fmt.Errorf("%s: missing cmp $2; je preceding defVA", rowName)
	}
	unlockEntry := defVA + 11

	// Locate rmDeviceGpuLocksRelease via `cmpb $0, 0x10(%rbp); jne relBlk`.
	relBrPat := []byte{0x80, 0x7d, 0x10, 0x00, 0x0f, 0x85}
	var relAddr uint64
	relHits := 0
	for pos := 0; pos+10 <= len(fb); {
		idx := bytes.Index(fb[pos:], relBrPat)
		if idx < 0 {
			break
		}
		at := pos + idx
		pos = at + 1
		tgt, ok := readRel32Target(fb[at+6:at+10], fn.value+uint64(at+10))
		if !ok || tgt < fn.value || tgt+12 > fn.value+fn.size {
			continue
		}
		if !bytes.Equal(o.text[tgt:tgt+12], []byte{0x31, 0xd2, 0x31, 0xf6, 0x4c, 0x89, 0xe7, 0xe8, 0, 0, 0, 0}) {
			continue
		}
		r, err := o.relocAt(tgt + 8)
		if err != nil || !isActivePC32(r) {
			continue
		}
		addr, err := o.resolveIntraTextRela(r)
		if err != nil {
			continue
		}
		relAddr = addr
		relHits++
	}
	if relHits != 1 {
		return nil, fmt.Errorf("%s: expected 1 rmDeviceGpuLocksRelease target, found %d", rowName, relHits)
	}

	// Locate jmp1VA and jmp2VA.
	j1Pat := []byte{0x83, 0xf8, 0x56, 0x0f, 0x94, 0xc1, 0x85, 0xc0, 0x0f, 0x94, 0xc2, 0x08, 0xd1, 0x88, 0x4d, 0x2c, 0x0f, 0x84}
	j1Pos := bytes.Index(fb, j1Pat)
	if j1Pos < 0 || bytes.Index(fb[j1Pos+1:], j1Pat) >= 0 || j1Pos+len(j1Pat)+4 > len(fb) {
		return nil, fmt.Errorf("%s: jmp1 anchor not unique", rowName)
	}
	j1Blk, ok := readRel32Target(fb[j1Pos+len(j1Pat):j1Pos+len(j1Pat)+4], fn.value+uint64(j1Pos+len(j1Pat)+4))
	if !ok || j1Blk < fn.value || j1Blk+8 > fn.value+fn.size || !bytes.Equal(o.text[j1Blk:j1Blk+4], []byte{0x89, 0x45, 0x28, 0xe9}) {
		return nil, fmt.Errorf("%s: jmp1 target block mismatch", rowName)
	}
	jmp1VA := j1Blk + 3

	j2Pat := []byte{0x44, 0x89, 0x6d, 0x28, 0xc6, 0x45, 0x2c, 0x00, 0xe9}
	j2Pos := bytes.Index(fb, j2Pat)
	if j2Pos < 0 || bytes.Index(fb[j2Pos+1:], j2Pat) >= 0 || j2Pos+len(j2Pat)+4 > len(fb) {
		return nil, fmt.Errorf("%s: jmp2 anchor not unique", rowName)
	}
	jmp2VA := fn.value + uint64(j2Pos+8)

	defRelas := o.textRelasInRange(defVA, mergeVA)
	if len(defRelas) != 2 {
		return nil, fmt.Errorf("%s: expected 2 relas in [defVA..mergeVA), found %d", rowName, len(defRelas))
	}

	dRel, err := putRel32(defVA+29, relAddr)
	if err != nil {
		return nil, err
	}
	newDef := make([]byte, 0, 38)
	newDef = append(newDef,
		0xc6, 0x45, 0x2c, 0x00,
		0xc7, 0x45, 0x28, 0x1f, 0x00, 0x00, 0x00,
		0x80, 0x7d, 0x10, 0x00,
		0x74, 0x15,
		0x31, 0xd2,
		0x31, 0xf6,
		0x4c, 0x89, 0xe7,
		0xe8,
	)
	newDef = append(newDef, dRel[:]...)
	newDef = append(newDef, bytes.Repeat([]byte{0x90}, 9)...)

	curDef := o.text[defVA:mergeVA]
	j1Tgt, ok1 := readRel32Target(o.text[jmp1VA+1:jmp1VA+5], jmp1VA+5)
	j2Tgt, ok2 := readRel32Target(o.text[jmp2VA+1:jmp2VA+5], jmp2VA+5)
	if !ok1 || !ok2 {
		return nil, fmt.Errorf("%s: invalid jmp1/jmp2 targets", rowName)
	}

	j1New, err := putRel32(jmp1VA+5, unlockEntry)
	if err != nil {
		return nil, err
	}
	j2New, err := putRel32(jmp2VA+5, unlockEntry)
	if err != nil {
		return nil, err
	}

	if j1Tgt == mergeVA && j2Tgt == mergeVA && isActivePC32(defRelas[0]) && isActivePC32(defRelas[1]) &&
		bytes.Contains(curDef, inv1) {
		site := o.makeV065Site(rowName, defVA, fn, false, curDef, newDef, defRelas[0].fileOffset, defRelas[1].fileOffset)
		site.extraSites = []PatchSite{
			o.makeV065Site(rowName+"-jmp1", jmp1VA+1, fn, false, o.text[jmp1VA+1:jmp1VA+5], j1New[:]),
			o.makeV065Site(rowName+"-jmp2", jmp2VA+1, fn, false, o.text[jmp2VA+1:jmp2VA+5], j2New[:]),
		}
		return &site, nil
	}

	if bytes.Equal(curDef, newDef) && j1Tgt == unlockEntry && j2Tgt == unlockEntry &&
		isFullyZeroedRela(defRelas[0]) && isFullyZeroedRela(defRelas[1]) {
		site := o.makeV065Site(rowName, defVA, fn, true, curDef, newDef, defRelas[0].fileOffset, defRelas[1].fileOffset)
		site.extraSites = []PatchSite{
			o.makeV065Site(rowName+"-jmp1", jmp1VA+1, fn, true, j1New[:], j1New[:]),
			o.makeV065Site(rowName+"-jmp2", jmp2VA+1, fn, true, j2New[:], j2New[:]),
		}
		return &site, nil
	}

	return nil, fmt.Errorf("%s: inconsistent site state (partly edited)", rowName)
}

// ---- Row 6: kbus-rusd-bar1-lock-leak (S1-02, R620-only) ----

func locateKbusRusdBar1LockLeak(o *relocObj) (*PatchSite, error) {
	const rowName = "kbus-rusd-bar1-lock-leak"
	inv1 := []byte{0xbf, 0xe5, 0xa1, 0x38, 0x0e}
	inv2 := []byte{0xbe, 0x10, 0x00, 0x00, 0x00}
	inv3 := []byte{0xb8, 0x40, 0x00, 0x00, 0x00, 0xe9}
	inv4 := []byte{0x80, 0xbc, 0xc3, 0x28, 0x06, 0x00, 0x00, 0x00}

	var matches []objSym
	for _, fn := range o.textFuncs {
		fb := o.text[fn.value : fn.value+fn.size]
		if bytes.Contains(fb, inv1) && bytes.Contains(fb, inv2) && bytes.Contains(fb, inv3) && bytes.Contains(fb, inv4) {
			matches = append(matches, fn)
		}
	}
	if len(matches) == 0 {
		return nil, fmt.Errorf("%s: R620 kbusUpdateRusdStatistics_IMPL not found: %w", rowName, errNotFound)
	}
	if len(matches) > 1 {
		return nil, fmt.Errorf("%s: %d candidates (want 1)", rowName, len(matches))
	}
	fn := matches[0]
	fb := o.text[fn.value : fn.value+fn.size]

	acqAnc := []byte{0x41, 0x89, 0xc7, 0x85, 0xc0, 0x0f, 0x85}
	aPos := bytes.Index(fb, acqAnc)
	if aPos < 0 || bytes.Index(fb[aPos+1:], acqAnc) >= 0 || aPos+11+26 > len(fb) {
		return nil, fmt.Errorf("%s: acqSite anchor not unique", rowName)
	}
	acqVA := fn.value + uint64(aPos+11)

	relAnc := []byte{0x5b, 0x31, 0xc0, 0x41, 0x5c}
	rPos := bytes.Index(fb, relAnc)
	if rPos < 26 || bytes.Index(fb[rPos+1:], relAnc) >= 0 {
		return nil, fmt.Errorf("%s: relSite anchor not unique", rowName)
	}
	relVA := fn.value + uint64(rPos-26)

	acqRela, err := o.relocAt(acqVA + 22)
	if err != nil {
		return nil, fmt.Errorf("%s: missing acqSite reloc: %w", rowName, err)
	}
	relRela, err := o.relocAt(relVA + 22)
	if err != nil {
		return nil, fmt.Errorf("%s: missing relSite reloc: %w", rowName, err)
	}
	var acqAddr, relAddr uint64
	if isActivePC32(acqRela) && isActivePC32(relRela) {
		if acqAddr, err = o.resolveIntraTextRela(acqRela); err != nil {
			return nil, fmt.Errorf("%s: resolve acqAddr: %w", rowName, err)
		}
		if relAddr, err = o.resolveIntraTextRela(relRela); err != nil {
			return nil, fmt.Errorf("%s: resolve relAddr: %w", rowName, err)
		}
	} else if isFullyZeroedRela(acqRela) && isFullyZeroedRela(relRela) {
		if o.text[acqVA+20] != 0xe8 || o.text[relVA+20] != 0xe8 {
			return nil, fmt.Errorf("%s: missing patched lock call at acq/rel site (partly edited)", rowName)
		}
		var ok1, ok2 bool
		acqAddr, ok1 = readRel32Target(o.text[acqVA+21:acqVA+25], acqVA+25)
		relAddr, ok2 = readRel32Target(o.text[relVA+21:relVA+25], relVA+25)
		if !ok1 || !ok2 || acqAddr >= uint64(len(o.text)) || relAddr >= uint64(len(o.text)) ||
			(acqAddr >= fn.value && acqAddr < fn.value+fn.size) ||
			(relAddr >= fn.value && relAddr < fn.value+fn.size) {
			return nil, fmt.Errorf("%s: invalid patched acq/rel call target (partly edited)", rowName)
		}
	} else {
		return nil, fmt.Errorf("%s: inconsistent acq/rel reloc state (partly edited)", rowName)
	}

	bar1Anc := []byte{0x48, 0x8b, 0x83, 0x08, 0x04, 0x00, 0x00}
	b1Pos := bytes.Index(fb, bar1Anc)
	if b1Pos < 0 || bytes.Index(fb[b1Pos+1:], bar1Anc) >= 0 {
		return nil, fmt.Errorf("%s: pBar1VAS load anchor not unique", rowName)
	}
	b1Hi := b1Pos + 0x30
	if b1Hi > len(fb) {
		b1Hi = len(fb)
	}
	jePat := []byte{0x48, 0x85, 0xc0, 0x0f, 0x84}
	jeOff := bytes.Index(fb[b1Pos:b1Hi], jePat)
	if jeOff < 0 || b1Pos+jeOff+9 > len(fb) {
		return nil, fmt.Errorf("%s: pBar1VAS NULL branch not found", rowName)
	}
	blk40VA, ok := readRel32Target(fb[b1Pos+jeOff+5:b1Pos+jeOff+9], fn.value+uint64(b1Pos+jeOff+9))
	if !ok || blk40VA < fn.value || blk40VA+40 > fn.value+fn.size {
		return nil, fmt.Errorf("%s: blk40 0x%x out of function bounds", rowName, blk40VA)
	}

	epiPat := []byte{0x31, 0xc0, 0x5b, 0x41, 0x5c, 0x41, 0x5d, 0x41, 0x5e, 0x41, 0x5f, 0x48, 0x83, 0xc5, 0x20, 0xc3}
	ePos := bytes.Index(fb, epiPat)
	if ePos < 0 || bytes.Index(fb[ePos+1:], epiPat) >= 0 {
		return nil, fmt.Errorf("%s: epilogue anchor not unique", rowName)
	}
	epiVA := fn.value + uint64(ePos+2)

	blkRelas := o.textRelasInRange(blk40VA, blk40VA+40)
	if len(blkRelas) != 2 {
		return nil, fmt.Errorf("%s: expected 2 relas in blk40, found %d", rowName, len(blkRelas))
	}

	buildLock26 := func(siteVA, target uint64) ([]byte, error) {
		d, err := putRel32(siteVA+25, target)
		if err != nil {
			return nil, err
		}
		b := make([]byte, 0, 26)
		b = append(b,
			0x69, 0x45, 0x14, 0x08, 0x01, 0x00, 0x00,
			0x48, 0x8b, 0xbc, 0x03, 0x78, 0x05, 0x00, 0x00,
			0x48, 0x85, 0xff,
			0x74, 0x05,
			0xe8,
		)
		b = append(b, d[:]...)
		b = append(b, 0x90)
		return b, nil
	}
	newAcq, err := buildLock26(acqVA, acqAddr)
	if err != nil {
		return nil, err
	}
	newRel, err := buildLock26(relVA, relAddr)
	if err != nil {
		return nil, err
	}
	dBlkRel, err := putRel32(blk40VA+30, relAddr)
	if err != nil {
		return nil, err
	}
	dBlkEpi, err := putRel32(blk40VA+40, epiVA)
	if err != nil {
		return nil, err
	}
	newBlk40 := make([]byte, 0, 40)
	newBlk40 = append(newBlk40,
		0x45, 0x85, 0xff,
		0x74, 0x19,
		0x69, 0x45, 0x14, 0x08, 0x01, 0x00, 0x00,
		0x48, 0x8b, 0xbc, 0x03, 0x78, 0x05, 0x00, 0x00,
		0x48, 0x85, 0xff,
		0x74, 0x05,
		0xe8,
	)
	newBlk40 = append(newBlk40, dBlkRel[:]...)
	newBlk40 = append(newBlk40, 0xb8, 0x40, 0x00, 0x00, 0x00, 0xe9)
	newBlk40 = append(newBlk40, dBlkEpi[:]...)

	stockLock26 := []byte{
		0x8b, 0x55, 0x14,
		0x48, 0x89, 0xd0,
		0x48, 0xc1, 0xe0, 0x05,
		0x48, 0x01, 0xd0,
		0x48, 0x8b, 0xbc, 0xc3, 0x78, 0x05, 0x00, 0x00,
		0xe8, 0, 0, 0, 0,
	}
	curAcq := o.text[acqVA : acqVA+26]
	curRel := o.text[relVA : relVA+26]
	curBlk := o.text[blk40VA : blk40VA+40]

	if bytes.Equal(curAcq, stockLock26) && bytes.Equal(curRel, stockLock26) &&
		isActivePC32(acqRela) && isActivePC32(relRela) &&
		isActivePC32(blkRelas[0]) && isActivePC32(blkRelas[1]) &&
		bytes.Equal(curBlk[27:33], []byte{0xb8, 0x40, 0x00, 0x00, 0x00, 0xe9}) &&
		bytes.Equal(curBlk[37:40], []byte{0x0f, 0x1f, 0x00}) {
		tEpi, ok := readRel32Target(curBlk[33:37], blk40VA+37)
		if !ok || tEpi != epiVA {
			return nil, fmt.Errorf("%s: stock blk40 epilogue jump mismatch", rowName)
		}
		site := o.makeV065Site(rowName, blk40VA, fn, false, curBlk, newBlk40, blkRelas[0].fileOffset, blkRelas[1].fileOffset)
		site.extraSites = []PatchSite{
			o.makeV065Site(rowName+"-acq", acqVA, fn, false, curAcq, newAcq, acqRela.fileOffset),
			o.makeV065Site(rowName+"-rel", relVA, fn, false, curRel, newRel, relRela.fileOffset),
		}
		return &site, nil
	}

	if bytes.Equal(curAcq, newAcq) && bytes.Equal(curRel, newRel) && bytes.Equal(curBlk, newBlk40) &&
		isFullyZeroedRela(acqRela) && isFullyZeroedRela(relRela) &&
		isFullyZeroedRela(blkRelas[0]) && isFullyZeroedRela(blkRelas[1]) {
		site := o.makeV065Site(rowName, blk40VA, fn, true, curBlk, newBlk40, blkRelas[0].fileOffset, blkRelas[1].fileOffset)
		site.extraSites = []PatchSite{
			o.makeV065Site(rowName+"-acq", acqVA, fn, true, curAcq, newAcq, acqRela.fileOffset),
			o.makeV065Site(rowName+"-rel", relVA, fn, true, curRel, newRel, relRela.fileOffset),
		}
		return &site, nil
	}

	return nil, fmt.Errorf("%s: inconsistent site state (partly edited)", rowName)
}

// ---- Row 7: kgmmu-shadow-fault-lock-leak (S1-03) ----

func locateKgmmuShadowFaultLockLeak(o *relocObj) (*PatchSite, error) {
	const rowName = "kgmmu-shadow-fault-lock-leak"
	inv1 := []byte{0xbf, 0x15, 0x34, 0xfc, 0x0e}
	inv2 := []byte{0x83, 0x7d, 0x10, 0x01}
	inv3 := []byte{0x41, 0xbd, 0x40, 0x00, 0x00, 0x00}

	var matches []objSym
	for _, fn := range o.textFuncs {
		fb := o.text[fn.value : fn.value+fn.size]
		if bytes.Contains(fb, inv1) && bytes.Contains(fb, inv2) && bytes.Contains(fb, inv3) {
			matches = append(matches, fn)
		}
	}
	if len(matches) == 0 {
		return nil, fmt.Errorf("%s: kgmmuCopyMmuFaults_GV100 not found: %w", rowName, errNotFound)
	}
	if len(matches) > 1 {
		return nil, fmt.Errorf("%s: %d candidates (want 1)", rowName, len(matches))
	}
	fn := matches[0]
	fb := o.text[fn.value : fn.value+fn.size]

	// Locate done: `49 8b bc 24 <lockOff32> e8 00 00 00 00 eb 39`.
	var doneVA, epiVA uint64
	doneHits := 0
	for p := 0; p+15 <= len(fb); p++ {
		if bytes.Equal(fb[p:p+4], []byte{0x49, 0x8b, 0xbc, 0x24}) &&
			bytes.Equal(fb[p+8:p+15], []byte{0xe8, 0, 0, 0, 0, 0xeb, 0x39}) {
			dVA := fn.value + uint64(p)
			eVA := dVA + 15 + 0x39
			if eVA+4 <= fn.value+fn.size && bytes.Equal(o.text[eVA:eVA+4], []byte{0x5b, 0x44, 0x89, 0xe8}) {
				doneVA = dVA
				epiVA = eVA
				doneHits++
			}
		}
	}
	if doneHits != 1 {
		return nil, fmt.Errorf("%s: expected 1 done: spinlock release block, found %d", rowName, doneHits)
	}

	// Locate assert block: `bf 15 34 fc 0e 31 c0 41 bd 40 00 00 00 e8 00 00 00 00 bf <line32> e8 00 00 00 00 e9 <disp32>`.
	patHead := []byte{0xbf, 0x15, 0x34, 0xfc, 0x0e, 0x31, 0xc0, 0x41, 0xbd, 0x40, 0x00, 0x00, 0x00, 0xe8, 0, 0, 0, 0, 0xbf}
	var jmpVA uint64
	jHits := 0
	for pos := 0; pos+33 <= len(fb); {
		idx := bytes.Index(fb[pos:], patHead)
		if idx < 0 {
			break
		}
		at := pos + idx
		pos = at + 1
		if bytes.Equal(fb[at+23:at+29], []byte{0xe8, 0, 0, 0, 0, 0xe9}) {
			jmpVA = fn.value + uint64(at+28)
			jHits++
		}
	}
	if jHits != 1 {
		return nil, fmt.Errorf("%s: expected 1 assert jump site, found %d", rowName, jHits)
	}

	siteVA := jmpVA + 1
	curTgt, ok := readRel32Target(o.text[siteVA:siteVA+4], jmpVA+5)
	if !ok {
		return nil, fmt.Errorf("%s: invalid jump target", rowName)
	}
	oldB, err := putRel32(jmpVA+5, epiVA)
	if err != nil {
		return nil, err
	}
	newB, err := putRel32(jmpVA+5, doneVA)
	if err != nil {
		return nil, err
	}
	if curTgt == epiVA {
		s := o.makeV065Site(rowName, siteVA, fn, false, oldB[:], newB[:])
		return &s, nil
	}
	if curTgt == doneVA {
		s := o.makeV065Site(rowName, siteVA, fn, true, oldB[:], newB[:])
		return &s, nil
	}
	return nil, fmt.Errorf("%s: unexpected jump target 0x%x (want 0x%x or 0x%x)", rowName, curTgt, epiVA, doneVA)
}

// ---- Row 8: eventbuf-enable-lock-leak (S1-05, R580-only) ----

func locateEventbufEnableLockLeak(o *relocObj) (*PatchSite, error) {
	const rowName = "eventbuf-enable-lock-leak"
	inv1 := []byte{0x48, 0x83, 0xed, 0x10}
	inv2 := []byte{0x41, 0x83, 0xe4, 0xfc}
	inv3 := []byte{0x4c, 0x8d, 0x45, 0x04, 0x31, 0xd2, 0x31, 0xf6, 0xb9, 0x00, 0x00, 0x08, 0x00, 0xe8, 0, 0, 0, 0}
	inv4 := []byte{0x8b, 0x7d, 0x04, 0x31, 0xf6, 0xe8, 0, 0, 0, 0, 0xe9}

	var matches []objSym
	for _, fn := range o.textFuncs {
		if fn.size >= 0x200 {
			continue
		}
		fb := o.text[fn.value : fn.value+fn.size]
		if bytes.Contains(fb, inv1) && bytes.Contains(fb, inv2) && bytes.Contains(fb, inv3) && bytes.Contains(fb, inv4) {
			matches = append(matches, fn)
		}
	}
	if len(matches) == 0 {
		return nil, fmt.Errorf("%s: R580 eventbuffertBufferCtrlCmdEnableEvent_IMPL not found: %w", rowName, errNotFound)
	}
	if len(matches) > 1 {
		return nil, fmt.Errorf("%s: %d candidates (want 1)", rowName, len(matches))
	}
	fn := matches[0]
	fb := o.text[fn.value : fn.value+fn.size]

	acqPos := bytes.Index(fb, inv3)
	relPos := bytes.Index(fb, inv4)
	if acqPos < 0 || relPos <= acqPos+29 || acqPos+29 > len(fb) {
		return nil, fmt.Errorf("%s: acquire/release anchors out of order", rowName)
	}
	relVA := fn.value + uint64(relPos)

	postAcq := fb[acqPos+18 : acqPos+29]
	if !bytes.Equal(postAcq[:7], []byte{0x41, 0x89, 0xc4, 0x85, 0xc0, 0x0f, 0x85}) {
		return nil, fmt.Errorf("%s: missing post-acquire status check", rowName)
	}
	epiVA, ok := readRel32Target(postAcq[7:11], fn.value+uint64(acqPos+29))
	if !ok || epiVA+4 > fn.value+fn.size || !bytes.Equal(o.text[epiVA:epiVA+4], []byte{0x5b, 0x44, 0x89, 0xe0}) {
		return nil, fmt.Errorf("%s: epilogue check mismatch", rowName)
	}

	jnePat := []byte{0x41, 0x89, 0xc4, 0x85, 0xc0, 0x0f, 0x85}
	mid := fb[acqPos+29 : relPos]
	jRel := bytes.Index(mid, jnePat)
	if jRel < 0 || bytes.Index(mid[jRel+1:], jnePat) >= 0 || jRel+11 > len(mid) {
		return nil, fmt.Errorf("%s: subdeviceGetByHandle error branch not unique", rowName)
	}
	jneVA := fn.value + uint64(acqPos+29+jRel+5)
	siteVA := jneVA + 2

	curTgt, ok := readRel32Target(o.text[siteVA:siteVA+4], jneVA+6)
	if !ok {
		return nil, fmt.Errorf("%s: invalid jne target", rowName)
	}
	oldB, err := putRel32(jneVA+6, epiVA)
	if err != nil {
		return nil, err
	}
	newB, err := putRel32(jneVA+6, relVA)
	if err != nil {
		return nil, err
	}
	if curTgt == epiVA {
		s := o.makeV065Site(rowName, siteVA, fn, false, oldB[:], newB[:])
		return &s, nil
	}
	if curTgt == relVA {
		s := o.makeV065Site(rowName, siteVA, fn, true, oldB[:], newB[:])
		return &s, nil
	}
	return nil, fmt.Errorf("%s: unexpected jne target 0x%x (want 0x%x or 0x%x)", rowName, curTgt, epiVA, relVA)
}

// ---- Row 9: vrrmgr-spinlock-leak-1 (S1-06a) ----

func locateVrrmgrSpinlockLeak1(o *relocObj) (*PatchSite, error) {
	const rowName = "vrrmgr-spinlock-leak-1"
	inv1 := []byte{0xbf, 0xa2, 0x22, 0x63, 0x0e}
	inv2 := []byte{0x3d, 0x05, 0x00, 0x01, 0x00}

	var matches []objSym
	for _, fn := range o.textFuncs {
		if fn.size >= 0x500 {
			continue
		}
		fb := o.text[fn.value : fn.value+fn.size]
		if bytes.Contains(fb, inv1) && bytes.Contains(fb, inv2) {
			matches = append(matches, fn)
		}
	}
	if len(matches) == 0 {
		return nil, fmt.Errorf("%s: OBJVRRMGR fn1 not found: %w", rowName, errNotFound)
	}
	if len(matches) > 1 {
		return nil, fmt.Errorf("%s: %d candidates (want 1)", rowName, len(matches))
	}
	fn := matches[0]
	fb := o.text[fn.value : fn.value+fn.size]

	pat580 := []byte{0x41, 0xbc, 0x40, 0x00, 0x00, 0x00}
	pat620 := []byte{0x41, 0xbe, 0x40, 0x00, 0x00, 0x00}
	var s40 []int
	isR620 := false
	findAll := func(pat []byte) []int {
		var out []int
		for pos := 0; pos+len(pat) <= len(fb); {
			idx := bytes.Index(fb[pos:], pat)
			if idx < 0 {
				break
			}
			out = append(out, pos+idx)
			pos += idx + 1
		}
		return out
	}
	if h620 := findAll(pat620); len(h620) == 3 {
		s40 = h620
		isR620 = true
	} else if h580 := findAll(pat580); len(h580) == 3 {
		s40 = h580
		isR620 = false
	} else {
		return nil, fmt.Errorf("%s: expected 3 status=0x40 sites", rowName)
	}

	epiVA := fn.value + uint64(s40[0]+21)
	if epiVA >= fn.value+fn.size || o.text[epiVA] != 0x5b {
		return nil, fmt.Errorf("%s: epilogue pop %%rbx not found at 0x%x", rowName, epiVA)
	}

	relPat := []byte{0x49, 0x8b, 0xbe, 0x50, 0x4f, 0x00, 0x00, 0xe8, 0, 0, 0, 0, 0xe9}
	if isR620 {
		relPat = []byte{0x48, 0x8b, 0xbb, 0x58, 0x4f, 0x00, 0x00, 0xe8, 0, 0, 0, 0, 0xe9}
	}
	var relVA uint64
	relHits := 0
	for pos := 0; pos+len(relPat)+4 <= len(fb); {
		idx := bytes.Index(fb[pos:], relPat)
		if idx < 0 {
			break
		}
		at := pos + idx
		pos = at + 1
		t, ok := readRel32Target(fb[at+len(relPat):at+len(relPat)+4], fn.value+uint64(at+len(relPat)+4))
		if ok && t == epiVA {
			relVA = fn.value + uint64(at)
			relHits++
		}
	}
	if relHits != 1 {
		return nil, fmt.Errorf("%s: expected 1 spinlock release block targeting epilogue, found %d", rowName, relHits)
	}

	site1aVA := fn.value + uint64(s40[0]+16)
	site1bJmp := fn.value + uint64(s40[1]+21)
	site1cJmp := fn.value + uint64(s40[2]+21)
	if site1cJmp+5 > fn.value+fn.size || o.text[site1bJmp] != 0xe9 || o.text[site1cJmp] != 0xe9 {
		return nil, fmt.Errorf("%s: missing jmp at sites 1b/1c", rowName)
	}
	rela1a, err := o.relocAt(site1aVA + 1)
	if err != nil {
		return nil, fmt.Errorf("%s: missing reloc at site 1a: %w", rowName, err)
	}

	d1a, err := putRel32(site1aVA+5, relVA)
	if err != nil {
		return nil, err
	}
	new1a := append([]byte{0xe9}, d1a[:]...)
	d1bNew, err := putRel32(site1bJmp+5, relVA)
	if err != nil {
		return nil, err
	}
	d1cNew, err := putRel32(site1cJmp+5, relVA)
	if err != nil {
		return nil, err
	}

	cur1a := o.text[site1aVA : site1aVA+5]
	t1b, okb := readRel32Target(o.text[site1bJmp+1:site1bJmp+5], site1bJmp+5)
	t1c, okc := readRel32Target(o.text[site1cJmp+1:site1cJmp+5], site1cJmp+5)
	if !okb || !okc {
		return nil, fmt.Errorf("%s: invalid 1b/1c jump targets", rowName)
	}

	if bytes.Equal(cur1a, []byte{0xe8, 0, 0, 0, 0}) && isActivePC32(rela1a) && t1b == epiVA && t1c == epiVA {
		site := o.makeV065Site(rowName, site1aVA, fn, false, cur1a, new1a, rela1a.fileOffset)
		site.extraSites = []PatchSite{
			o.makeV065Site(rowName+"-1b", site1bJmp+1, fn, false, o.text[site1bJmp+1:site1bJmp+5], d1bNew[:]),
			o.makeV065Site(rowName+"-1c", site1cJmp+1, fn, false, o.text[site1cJmp+1:site1cJmp+5], d1cNew[:]),
		}
		return &site, nil
	}
	if bytes.Equal(cur1a, new1a) && isFullyZeroedRela(rela1a) && t1b == relVA && t1c == relVA {
		site := o.makeV065Site(rowName, site1aVA, fn, true, cur1a, new1a, rela1a.fileOffset)
		site.extraSites = []PatchSite{
			o.makeV065Site(rowName+"-1b", site1bJmp+1, fn, true, d1bNew[:], d1bNew[:]),
			o.makeV065Site(rowName+"-1c", site1cJmp+1, fn, true, d1cNew[:], d1cNew[:]),
		}
		return &site, nil
	}
	return nil, fmt.Errorf("%s: inconsistent state across 3 sites (partly edited)", rowName)
}

// ---- Row 10: vrrmgr-spinlock-leak-2 (S1-06b) ----

func locateVrrmgrSpinlockLeak2(o *relocObj) (*PatchSite, error) {
	const rowName = "vrrmgr-spinlock-leak-2"
	invTag := []byte{0xbf, 0xb9, 0x9a, 0x7a, 0x0e}
	invCmp := []byte{0x83, 0xff, 0x1f, 0x0f, 0x86}
	rel580 := []byte{0x49, 0x8b, 0xbf, 0x50, 0x4f, 0x00, 0x00, 0xe8, 0, 0, 0, 0, 0x31, 0xc0, 0xe9}
	rel620 := []byte{0x49, 0x8b, 0xbf, 0x58, 0x4f, 0x00, 0x00, 0xe8, 0, 0, 0, 0, 0x31, 0xc0, 0xe9}

	type cand struct {
		fn      objSym
		lockOff byte // 0x50 (R580) or 0x58 (R620)
		relPos  int
	}
	var matches []cand
	for _, fn := range o.textFuncs {
		fb := o.text[fn.value : fn.value+fn.size]
		if !bytes.Contains(fb, invTag) || !bytes.Contains(fb, invCmp) {
			continue
		}
		if p := bytes.Index(fb, rel620); p >= 0 {
			matches = append(matches, cand{fn: fn, lockOff: 0x58, relPos: p})
		} else if p := bytes.Index(fb, rel580); p >= 0 {
			matches = append(matches, cand{fn: fn, lockOff: 0x50, relPos: p})
		}
	}
	if len(matches) == 0 {
		return nil, fmt.Errorf("%s: OBJVRRMGR fn2 not found: %w", rowName, errNotFound)
	}
	if len(matches) > 1 {
		return nil, fmt.Errorf("%s: %d candidates (want 1)", rowName, len(matches))
	}
	c := matches[0]
	fb := o.text[c.fn.value : c.fn.value+c.fn.size]

	relRela, err := o.relocAt(c.fn.value + uint64(c.relPos+8))
	if err != nil || !isActivePC32(relRela) {
		return nil, fmt.Errorf("%s: missing spinlock release reloc", rowName)
	}
	relAddr, err := o.resolveIntraTextRela(relRela)
	if err != nil {
		return nil, fmt.Errorf("%s: resolve spinlock release: %w", rowName, err)
	}

	cmpPos := bytes.Index(fb, invCmp)
	if cmpPos < 0 || bytes.Index(fb[cmpPos+1:], invCmp) >= 0 || cmpPos+9+27+6 > len(fb) {
		return nil, fmt.Errorf("%s: cmp $0x1f; jbe anchor not unique", rowName)
	}
	blkVA := c.fn.value + uint64(cmpPos+9)
	if !bytes.Equal(o.text[blkVA+27:blkVA+33], []byte{0xb8, 0x40, 0x00, 0x00, 0x00, 0xe9}) {
		return nil, fmt.Errorf("%s: missing mov $0x40,%%eax; jmp epilogue after blkLeak", rowName)
	}

	blkRelas := o.textRelasInRange(blkVA, blkVA+27)
	if len(blkRelas) != 2 {
		return nil, fmt.Errorf("%s: expected 2 relas in blkLeak, found %d", rowName, len(blkRelas))
	}

	dRel, err := putRel32(blkVA+12, relAddr)
	if err != nil {
		return nil, err
	}
	newBlk := make([]byte, 0, 27)
	newBlk = append(newBlk, 0x49, 0x8b, 0xbf, c.lockOff, 0x4f, 0x00, 0x00, 0xe8)
	newBlk = append(newBlk, dRel[:]...)
	newBlk = append(newBlk, bytes.Repeat([]byte{0x90}, 15)...)

	curBlk := o.text[blkVA : blkVA+27]
	if curBlk[0] == 0xbe && bytes.Equal(curBlk[5:10], invTag) &&
		isActivePC32(blkRelas[0]) && isActivePC32(blkRelas[1]) {
		s := o.makeV065Site(rowName, blkVA, c.fn, false, curBlk, newBlk, blkRelas[0].fileOffset, blkRelas[1].fileOffset)
		return &s, nil
	}
	if bytes.Equal(curBlk, newBlk) && isFullyZeroedRela(blkRelas[0]) && isFullyZeroedRela(blkRelas[1]) {
		s := o.makeV065Site(rowName, blkVA, c.fn, true, curBlk, newBlk, blkRelas[0].fileOffset, blkRelas[1].fileOffset)
		return &s, nil
	}
	return nil, fmt.Errorf("%s: inconsistent blkLeak state (partly edited)", rowName)
}

// ---- Row 11: swrl-submit-offset-units (Bug 1B) ----

func locateSwrlSubmitOffsetUnits(o *relocObj) (*PatchSite, error) {
	const rowName = "swrl-submit-offset-units"

	// Variant A (R620):
	r620Pre := []byte{0x8b, 0x93, 0x20, 0x05, 0x00, 0x00, 0x44, 0x8b, 0x4d, 0x08, 0x8b, 0x4d, 0x0c}
	r620Old := []byte{0x0f, 0xaf, 0xc2}
	r620New := []byte{0x89, 0xd0, 0x90}
	r620Suf := []byte{0x44, 0x39, 0xc8, 0x0f, 0x87}
	entrySizeFn := []byte{0xf3, 0x0f, 0x1e, 0xfa, 0xb8, 0x10, 0x00, 0x00, 0x00, 0xc3}

	// Variant B (R580):
	r580Pre := []byte{0x44, 0x8b, 0x83, 0xf8, 0x04, 0x00, 0x00, 0x44, 0x8b, 0x4d, 0x10, 0x48, 0x8b, 0x55, 0x08}
	r580Old := []byte{0x41, 0x0f, 0xaf, 0xc0}
	r580New := []byte{0x44, 0x89, 0xc0, 0x90}
	r580Suf := []byte{0x44, 0x39, 0xc8, 0x0f, 0x87}

	errInvalidArg := []byte{0xb8, 0x25, 0x00, 0x00, 0x00}
	var hits []PatchSite

	// Scan R620 variant.
	for pos := 5; pos+len(r620Pre)+3+len(r620Suf)+4 <= len(o.text); {
		idx := bytes.Index(o.text[pos:], r620Pre)
		if idx < 0 {
			break
		}
		at := pos + idx
		pos = at + 1
		if at+len(r620Pre)+3+len(r620Suf)+4 > len(o.text) {
			continue
		}
		mid := o.text[at+len(r620Pre) : at+len(r620Pre)+3]
		suf := o.text[at+len(r620Pre)+3 : at+len(r620Pre)+3+len(r620Suf)]
		if !bytes.Equal(suf, r620Suf) {
			continue
		}
		var patched bool
		if bytes.Equal(mid, r620Old) {
			patched = false
		} else if bytes.Equal(mid, r620New) {
			patched = true
		} else {
			continue
		}
		// Preceding instruction must be `call` to a function returning 0x10.
		if !bytes.Equal(o.text[at-5:at], []byte{0xe8, 0, 0, 0, 0}) {
			continue
		}
		r, err := o.relocAt(uint64(at - 4))
		if err != nil || !isActivePC32(r) {
			continue
		}
		callee, err := o.resolveIntraTextRela(r)
		if err != nil || callee+uint64(len(entrySizeFn)) > uint64(len(o.text)) || !bytes.Equal(o.text[callee:callee+uint64(len(entrySizeFn))], entrySizeFn) {
			continue
		}
		tailEnd := at + len(r620Pre) + 0x40
		if tailEnd > len(o.text) {
			tailEnd = len(o.text)
		}
		if !bytes.Contains(o.text[at+len(r620Pre):tailEnd], errInvalidArg) {
			continue
		}
		siteVA := uint64(at + len(r620Pre))
		fn, _ := o.functionAt(siteVA)
		hits = append(hits, o.makeV065Site(rowName, siteVA, fn, patched, r620Old, r620New))
	}

	// Scan R580 variant.
	for pos := 0x20; pos+len(r580Pre)+4+len(r580Suf)+4 <= len(o.text); {
		idx := bytes.Index(o.text[pos:], r580Pre)
		if idx < 0 {
			break
		}
		at := pos + idx
		pos = at + 1
		if at+len(r580Pre)+4+len(r580Suf)+4 > len(o.text) {
			continue
		}
		mid := o.text[at+len(r580Pre) : at+len(r580Pre)+4]
		suf := o.text[at+len(r580Pre)+4 : at+len(r580Pre)+4+len(r580Suf)]
		if !bytes.Equal(suf, r580Suf) {
			continue
		}
		var patched bool
		if bytes.Equal(mid, r580Old) {
			patched = false
		} else if bytes.Equal(mid, r580New) {
			patched = true
		} else {
			continue
		}
		if !bytes.Contains(o.text[at-0x20:at], []byte{0x49, 0x8b, 0x87, 0xf8, 0x01, 0x00, 0x00}) {
			continue
		}
		tailEnd := at + len(r580Pre) + 0x40
		if tailEnd > len(o.text) {
			tailEnd = len(o.text)
		}
		if !bytes.Contains(o.text[at+len(r580Pre):tailEnd], errInvalidArg) {
			continue
		}
		siteVA := uint64(at + len(r580Pre))
		fn, _ := o.functionAt(siteVA)
		hits = append(hits, o.makeV065Site(rowName, siteVA, fn, patched, r580Old, r580New))
	}

	if len(hits) == 0 {
		return nil, fmt.Errorf("%s: schedRunlistCommit submitOffset check not found: %w", rowName, errNotFound)
	}
	if len(hits) > 1 {
		return nil, fmt.Errorf("%s: %d candidates (want 1)", rowName, len(hits))
	}
	return &hits[0], nil
}

// ---- Row 12: swrl-chan-remove-null-guard (Bug 1D) ----

func locateSwrlChanRemoveNullGuard(o *relocObj) (*PatchSite, error) {
	const rowName = "swrl-chan-remove-null-guard"

	// Variant A (R620 <= 620.70.06; cleanly skips 620.73.04 which fixed it upstream): 36B.
	r620Old := []byte{
		0x44, 0x89, 0xe2, 0x49, 0x8b, 0x4f, 0x50, 0x4c, 0x89, 0xef, 0x48, 0x89,
		0xd0, 0x48, 0xc1, 0xe0, 0x04, 0x48, 0x01, 0xd0, 0x48, 0x8d, 0x04, 0xc1,
		0x89, 0xd9, 0x48, 0x8b, 0x30, 0x48, 0x8b, 0x96, 0xc0, 0x04, 0x00, 0x00,
	}
	r620New := []byte{
		0x49, 0x6b, 0xc4, 0x11, 0x49, 0x8b, 0x4f, 0x50, 0x48, 0x85, 0xc9, 0x74,
		0xc9, 0x48, 0x8b, 0x34, 0xc1, 0x48, 0x85, 0xf6, 0x74, 0xc0, 0x4c, 0x89,
		0xef, 0x89, 0xd9, 0x48, 0x8b, 0x96, 0xc0, 0x04, 0x00, 0x00, 0x66, 0x90,
	}

	// Variant B (R580): 39B + untouched 5B call + 25B.
	r580Old1 := []byte{
		0x89, 0xd8, 0x48, 0x8d, 0x75, 0x1c, 0x48, 0x8d, 0x14, 0x40, 0x48, 0x8d,
		0x04, 0x90, 0x49, 0x8b, 0x96, 0xe8, 0x00, 0x00, 0x00, 0x48, 0x8d, 0x04,
		0xc2, 0x4c, 0x8b, 0x28, 0x44, 0x89, 0x65, 0x1c, 0x49, 0x8b, 0xbd, 0x98,
		0x04, 0x00, 0x00,
	}
	r580New1 := []byte{
		0x48, 0x6b, 0xc3, 0x0d, 0x49, 0x8b, 0x96, 0xe8, 0x00, 0x00, 0x00, 0x48,
		0x85, 0xd2, 0x74, 0x24, 0x4c, 0x8b, 0x2c, 0xc2, 0x4d, 0x85, 0xed, 0x74,
		0x1b, 0x48, 0x8d, 0x75, 0x1c, 0x44, 0x89, 0x26, 0x49, 0x8b, 0xbd, 0x98,
		0x04, 0x00, 0x00,
	}
	r580Old2 := []byte{
		0xb8, 0x01, 0x00, 0x00, 0x00, 0x89, 0xd9, 0x41, 0xc6, 0x85, 0x00, 0x05,
		0x00, 0x00, 0x01, 0x48, 0xd3, 0xe0, 0x48, 0xf7, 0xd0, 0x49, 0x21, 0x47,
		0x28,
	}
	r580New2 := []byte{
		0x41, 0xc6, 0x85, 0x00, 0x05, 0x00, 0x00, 0x01, 0xb8, 0x01, 0x00, 0x00,
		0x00, 0x89, 0xd9, 0x48, 0xd3, 0xe0, 0x48, 0xf7, 0xd0, 0x49, 0x21, 0x47,
		0x28,
	}

	// Preceding 42-byte (0x2a) vmsetMask bit-clear + loop-header block targeted
	// by r620New's two backward short branches (je -55 and je -64 -> siteVA - 0x2a).
	// Bytes [28:32] hold the variable jbe rel32 exit displacement.
	r620ClearHead := []byte{
		0xb8, 0x01, 0x00, 0x00, 0x00, // mov $0x1, %eax
		0x44, 0x89, 0xe1, // mov %r12d, %ecx
		0x48, 0xd3, 0xe0, // shl %cl, %rax
		0x48, 0xf7, 0xd0, // not %rax
		0x49, 0x21, 0x46, 0x38, // and %rax, 0x38(%r14)
		0x41, 0x83, 0xc4, 0x01, // add $0x1, %r12d
		0x45, 0x39, 0x67, 0x2c, // cmp %r12d, 0x2c(%r15)
		0x0f, 0x86, // jbe rel32
	}
	r620ClearTail := []byte{
		0x49, 0x8b, 0x46, 0x38, // mov 0x38(%r14), %rax
		0x4c, 0x0f, 0xa3, 0xe0, // bt %r12, %rax
		0x73, 0xe8, // jae -0x18
	}

	var hits []PatchSite

	// Scan R620 variant (stock or patched).
	scanR620 := func(pat []byte, patched bool) {
		for pos := 0; pos+len(pat)+5 <= len(o.text); {
			idx := bytes.Index(o.text[pos:], pat)
			if idx < 0 {
				break
			}
			at := pos + idx
			pos = at + 1
			if at < 0x2a ||
				!bytes.Equal(o.text[at-0x2a:at-0x2a+len(r620ClearHead)], r620ClearHead) ||
				!bytes.Equal(o.text[at-len(r620ClearTail):at], r620ClearTail) {
				continue
			}
			if at+len(pat)+5 > len(o.text) || !bytes.Equal(o.text[at+len(pat):at+len(pat)+5], []byte{0xe8, 0, 0, 0, 0}) {
				continue
			}
			if !o.hasPC32RelocAt(uint64(at + len(pat) + 1)) {
				continue
			}
			siteVA := uint64(at)
			fn, _ := o.functionAt(siteVA)
			hits = append(hits, o.makeV065Site(rowName, siteVA, fn, patched, r620Old, r620New))
		}
	}
	scanR620(r620Old, false)
	scanR620(r620New, true)

	// Scan R580 variant (stock, patched, or partial -> fail closed!).
	callMid := []byte{0xe8, 0, 0, 0, 0}
	for _, pat1 := range []struct {
		b       []byte
		patched bool
	}{
		{r580Old1, false},
		{r580New1, true},
	} {
		for pos := 0; pos+39+5+25 <= len(o.text); {
			idx := bytes.Index(o.text[pos:], pat1.b)
			if idx < 0 {
				break
			}
			at := pos + idx
			pos = at + 1
			if at+39+5+25 > len(o.text) || !bytes.Equal(o.text[at+39:at+44], callMid) || !o.hasPC32RelocAt(uint64(at+40)) {
				continue
			}
			sub2 := o.text[at+44 : at+69]
			sub2Stock := bytes.Equal(sub2, r580Old2)
			sub2Patched := bytes.Equal(sub2, r580New2)
			if !sub2Stock && !sub2Patched {
				return nil, fmt.Errorf("%s: R580 sub-edit 2 mismatch (partly edited)", rowName)
			}
			if pat1.patched != sub2Patched {
				return nil, fmt.Errorf("%s: R580 sub-edits out of sync (partly edited)", rowName)
			}
			siteVA := uint64(at)
			fn, _ := o.functionAt(siteVA)
			site := o.makeV065Site(rowName, siteVA, fn, pat1.patched, r580Old1, r580New1)
			site.extraSites = []PatchSite{
				o.makeV065Site(rowName+"-dirty", siteVA+44, fn, pat1.patched, r580Old2, r580New2),
			}
			hits = append(hits, site)
		}
	}

	if len(hits) == 0 {
		return nil, fmt.Errorf("%s: unguarded schedSwChannelRemove not found: %w", rowName, errNotFound)
	}
	if len(hits) > 1 {
		return nil, fmt.Errorf("%s: %d candidates (want 1)", rowName, len(hits))
	}
	return &hits[0], nil
}

// hasR620SwrlChanRemoveNullGuard positively identifies NVIDIA's upstream
// R620.73.04+ schedSwChannelRemove NULL-guarded shape:
//   - cmpq $0, 0x50(%r15); je ... (pVmsets NULL guard before the loop)
//   - loop body computing pRunlist into %rsi followed by test %rsi, %rsi; je ...
//     and mov 0x4c0(%rsi), %rdx; mov %ebx, %ecx; mov %r13, %rdi; call rel32
//
// Used by applyPlannedRows to skip swrl-chan-remove-null-guard ONLY when the
// upstream fix is positively present (fail closed on unexpected R620 drift).
func hasR620SwrlChanRemoveNullGuard(o *relocObj) bool {
	head := []byte{
		0x44, 0x89, 0xe2, // mov %r12d, %edx
		0x49, 0x8b, 0x4f, 0x50, // mov 0x50(%r15), %rcx
		0x48, 0x89, 0xd0, // mov %rdx, %rax
		0x48, 0xc1, 0xe0, 0x04, // shl $0x4, %rax
		0x48, 0x01, 0xd0, // add %rdx, %rax
		0x48, 0x8d, 0x04, 0xc1, // lea (%rcx,%rax,8), %rax
		0x48, 0x8b, 0x30, // mov (%rax), %rsi
		0x48, 0x85, 0xf6, // test %rsi, %rsi
	}
	tail := []byte{
		0x48, 0x8b, 0x96, 0xc0, 0x04, 0x00, 0x00, // mov 0x4c0(%rsi), %rdx
		0x89, 0xd9, // mov %ebx, %ecx
		0x4c, 0x89, 0xef, // mov %r13, %rdi
		0xe8, 0x00, 0x00, 0x00, 0x00, // call rel32
	}
	cmpVmsets := []byte{0x49, 0x83, 0x7f, 0x50, 0x00} // cmpq $0x0, 0x50(%r15)

	hits := 0
	for pos := 0; pos+len(head)+2+len(tail) <= len(o.text); {
		idx := bytes.Index(o.text[pos:], head)
		if idx < 0 {
			break
		}
		at := pos + idx
		pos = at + 1

		jPos := at + len(head)
		var tailPos int
		if o.text[jPos] == 0x74 {
			tailPos = jPos + 2
		} else if jPos+6 <= len(o.text) && o.text[jPos] == 0x0f && o.text[jPos+1] == 0x84 {
			tailPos = jPos + 6
		} else {
			continue
		}
		if tailPos+len(tail) > len(o.text) || !bytes.Equal(o.text[tailPos:tailPos+len(tail)], tail) {
			continue
		}
		if !o.hasPC32RelocAt(uint64(tailPos + len(tail) - 4)) {
			continue
		}

		// Verify cmpq $0, 0x50(%r15); je precedes the loop within the same function.
		winStart := 0
		if at > 0x90 {
			winStart = at - 0x90
		}
		if fn, ok := o.functionAt(uint64(at)); ok && int(fn.value) > winStart {
			winStart = int(fn.value)
		}
		pre := o.text[winStart:at]
		cIdx := bytes.Index(pre, cmpVmsets)
		if cIdx < 0 {
			continue
		}
		afterCmp := cIdx + len(cmpVmsets)
		if afterCmp >= len(pre) {
			continue
		}
		hasJe := pre[afterCmp] == 0x74 ||
			(afterCmp+1 < len(pre) && pre[afterCmp] == 0x0f && pre[afterCmp+1] == 0x84)
		if !hasJe {
			continue
		}
		hits++
	}
	return hits == 1
}

// ---- Row 13: memscrub-wait-yield (B2-1) ----

func locateMemscrubWaitYield(o *relocObj) (*PatchSite, error) {
	const rowName = "memscrub-wait-yield"
	head := []byte{0x45, 0x85, 0xed, 0x74}
	mid := []byte{0x80, 0x7b, 0x60, 0x00, 0x75}

	var hits []PatchSite
	for pos := 0; pos+11 <= len(o.text); {
		idx := bytes.Index(o.text[pos:], head)
		if idx < 0 {
			break
		}
		at := pos + idx
		pos = at + 1
		if at+11 > len(o.text) || !bytes.Equal(o.text[at+5:at+10], mid) {
			continue
		}
		jeOff := at + 3
		jeDisp := int8(o.text[jeOff+1])
		jneOff := at + 9
		jneDisp := int8(o.text[jneOff+1])

		yieldAddr := int64(jneOff+2) + int64(jneDisp)
		if yieldAddr < 0 || uint64(yieldAddr)+10 > uint64(len(o.text)) {
			continue
		}
		yVA := uint64(yieldAddr)
		if !bytes.Equal(o.text[yVA:yVA+6], []byte{0xe8, 0, 0, 0, 0, 0xe9}) {
			continue
		}
		// Verify callee is a 9-byte `endbr64; jmp os_schedule` thunk.
		rCall, err := o.relocAt(yVA + 1)
		if err != nil || !isActivePC32(rCall) {
			continue
		}
		thunkVA, err := o.resolveIntraTextRela(rCall)
		if err != nil || thunkVA+9 > uint64(len(o.text)) {
			continue
		}
		if !bytes.Equal(o.text[thunkVA:thunkVA+9], []byte{0xf3, 0x0f, 0x1e, 0xfa, 0xe9, 0, 0, 0, 0}) {
			continue
		}
		rThunk, err := o.relocAt(thunkVA + 5)
		if err != nil || !isActivePC32(rThunk) || rThunk.symName != "os_schedule" {
			continue
		}
		timeoutVA, ok := readRel32Target(o.text[yVA+6:yVA+10], yVA+10)
		if !ok {
			continue
		}

		stockDelta := int64(timeoutVA) - int64(jeOff+2)
		patchedDelta := yieldAddr - int64(jeOff+2)
		if stockDelta < math.MinInt8 || stockDelta > math.MaxInt8 || patchedDelta < math.MinInt8 || patchedDelta > math.MaxInt8 {
			return nil, fmt.Errorf("%s: short branch displacement out of int8 range", rowName)
		}
		oldB := []byte{byte(int8(stockDelta))}
		newB := []byte{byte(int8(patchedDelta))}

		var patched bool
		switch int64(jeDisp) {
		case stockDelta:
			patched = false
		case patchedDelta:
			patched = true
		default:
			return nil, fmt.Errorf("%s: unexpected je disp 0x%x (want 0x%x or 0x%x)", rowName, byte(jeDisp), oldB[0], newB[0])
		}
		siteVA := uint64(jeOff + 1)
		fn, _ := o.functionAt(siteVA)
		hits = append(hits, o.makeV065Site(rowName, siteVA, fn, patched, oldB, newB))
	}

	if len(hits) == 0 {
		return nil, fmt.Errorf("%s: scrubWaitPages lockless wait loop not found: %w", rowName, errNotFound)
	}
	if len(hits) > 1 {
		return nil, fmt.Errorf("%s: %d candidates (want 1)", rowName, len(hits))
	}
	return &hits[0], nil
}
