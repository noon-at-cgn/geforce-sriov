// SPDX-License-Identifier: MIT

package elfpatch

import (
	"bytes"
	"debug/elf"
	"encoding/binary"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// ------------------------------------------------------------ Synthetic ELF builders

type synthSec struct {
	name    string
	typ     elf.SectionType
	flags   elf.SectionFlag
	data    []byte
	link    uint32
	info    uint32
	entsize uint64
}

type synthSym struct {
	name  string
	typ   elf.SymType
	bind  elf.SymBind
	shndx uint16
	value uint64
	size  uint64
}

type synthRela struct {
	targetSec string
	offset    uint64
	typ       elf.R_X86_64
	symIdx    uint32
	addend    int64
}

type relBuilder struct {
	text    []byte
	rodata  []byte
	extra   []synthSec
	syms    []synthSym // index 0 is added automatically as null symbol
	relas   []synthRela
	noText  bool
	noRela  bool
	noSymtb bool
}

func newRelBuilder() *relBuilder {
	return &relBuilder{
		text:   make([]byte, 0, 4096),
		rodata: make([]byte, 0, 512),
	}
}

func (b *relBuilder) padText(n int) int {
	off := len(b.text)
	b.text = append(b.text, bytes.Repeat([]byte{0xcc}, n)...)
	return off
}

func (b *relBuilder) addText(code []byte) int {
	off := len(b.text)
	b.text = append(b.text, code...)
	return off
}

func (b *relBuilder) addRodataStr(s string) uint64 {
	off := uint64(len(b.rodata))
	b.rodata = append(b.rodata, s...)
	b.rodata = append(b.rodata, 0)
	return off
}

// addSym appends a symbol and returns its 1-based ELF symbol index.
func (b *relBuilder) addSym(s synthSym) uint32 {
	b.syms = append(b.syms, s)
	return uint32(len(b.syms))
}

func (b *relBuilder) addFunc(name string, off, size int) uint32 {
	return b.addSym(synthSym{
		name:  name,
		typ:   elf.STT_FUNC,
		bind:  elf.STB_GLOBAL,
		shndx: 1, // .text is always section 1 when !noText
		value: uint64(off),
		size:  uint64(size),
	})
}

func (b *relBuilder) addUndef(name string) uint32 {
	return b.addSym(synthSym{
		name:  name,
		typ:   elf.STT_NOTYPE,
		bind:  elf.STB_GLOBAL,
		shndx: uint16(elf.SHN_UNDEF),
	})
}

func (b *relBuilder) addRelaText(off uint64, typ elf.R_X86_64, symIdx uint32, addend int64) {
	b.relas = append(b.relas, synthRela{
		targetSec: ".text",
		offset:    off,
		typ:       typ,
		symIdx:    symIdx,
		addend:    addend,
	})
}

func (b *relBuilder) addSection(name string, typ elf.SectionType, flags elf.SectionFlag, data []byte) {
	b.extra = append(b.extra, synthSec{
		name:  name,
		typ:   typ,
		flags: flags,
		data:  append([]byte(nil), data...),
	})
}

func (b *relBuilder) build() []byte {
	le := binary.LittleEndian

	var secs []synthSec
	secIndex := make(map[string]int)

	// Section 0: SHT_NULL
	secs = append(secs, synthSec{typ: elf.SHT_NULL})

	if !b.noText {
		if len(b.text) < 0x40 {
			b.text = append(b.text, bytes.Repeat([]byte{0xcc}, 0x40-len(b.text))...)
		}
		secIndex[".text"] = len(secs)
		secs = append(secs, synthSec{
			name:  ".text",
			typ:   elf.SHT_PROGBITS,
			flags: elf.SHF_ALLOC | elf.SHF_EXECINSTR,
			data:  append([]byte(nil), b.text...),
		})
	}
	if len(b.rodata) > 0 {
		secIndex[".rodata"] = len(secs)
		secs = append(secs, synthSec{
			name:  ".rodata",
			typ:   elf.SHT_PROGBITS,
			flags: elf.SHF_ALLOC,
			data:  append([]byte(nil), b.rodata...),
		})
	}
	for _, s := range b.extra {
		secIndex[s.name] = len(secs)
		secs = append(secs, s)
	}

	var symtabIdx, strtabIdx int
	if !b.noSymtb {
		strtab := []byte{0}
		addStr := func(s string) uint32 {
			if s == "" {
				return 0
			}
			off := uint32(len(strtab))
			strtab = append(strtab, s...)
			strtab = append(strtab, 0)
			return off
		}

		// Fix up any symbolic section indices for .rodata (encoded as 0xff00 sentinel in tests).
		symBuf := make([]byte, (1+len(b.syms))*24)
		for i, s := range b.syms {
			shndx := s.shndx
			if shndx == 0xff00 {
				shndx = uint16(secIndex[".rodata"])
			}
			base := (i + 1) * 24
			le.PutUint32(symBuf[base:base+4], addStr(s.name))
			symBuf[base+4] = elf.ST_INFO(s.bind, s.typ)
			le.PutUint16(symBuf[base+6:base+8], shndx)
			le.PutUint64(symBuf[base+8:base+16], s.value)
			le.PutUint64(symBuf[base+16:base+24], s.size)
		}

		strtabIdx = len(secs)
		secs = append(secs, synthSec{
			name: ".strtab",
			typ:  elf.SHT_STRTAB,
			data: strtab,
		})
		symtabIdx = len(secs)
		secs = append(secs, synthSec{
			name:    ".symtab",
			typ:     elf.SHT_SYMTAB,
			data:    symBuf,
			link:    uint32(strtabIdx),
			info:    1,
			entsize: 24,
		})
	}

	// Group relocations by target section.
	if !b.noRela && !b.noSymtb {
		byTarget := make(map[string][]synthRela)
		var order []string
		if !b.noText {
			order = append(order, ".text")
			byTarget[".text"] = nil
		}
		for _, r := range b.relas {
			if _, ok := byTarget[r.targetSec]; !ok {
				order = append(order, r.targetSec)
			}
			byTarget[r.targetSec] = append(byTarget[r.targetSec], r)
		}
		for _, tgt := range order {
			tgtIdx, ok := secIndex[tgt]
			if !ok {
				continue
			}
			list := byTarget[tgt]
			buf := make([]byte, len(list)*24)
			for i, r := range list {
				base := i * 24
				le.PutUint64(buf[base:base+8], r.offset)
				le.PutUint64(buf[base+8:base+16], elf.R_INFO(r.symIdx, uint32(r.typ)))
				le.PutUint64(buf[base+16:base+24], uint64(r.addend))
			}
			secs = append(secs, synthSec{
				name:    ".rela" + tgt,
				typ:     elf.SHT_RELA,
				data:    buf,
				link:    uint32(symtabIdx),
				info:    uint32(tgtIdx),
				entsize: 24,
			})
		}
	}

	// .shstrtab
	shstr := []byte{0}
	shNameOffs := make([]uint32, len(secs)+1)
	for i := 1; i < len(secs); i++ {
		shNameOffs[i] = uint32(len(shstr))
		shstr = append(shstr, secs[i].name...)
		shstr = append(shstr, 0)
	}
	shstrIdx := len(secs)
	shNameOffs[shstrIdx] = uint32(len(shstr))
	shstr = append(shstr, ".shstrtab"...)
	shstr = append(shstr, 0)
	secs = append(secs, synthSec{
		name: ".shstrtab",
		typ:  elf.SHT_STRTAB,
		data: shstr,
	})

	// Lay out file: 64B Ehdr + section data + section headers.
	out := make([]byte, 64)
	copy(out[0:4], []byte{0x7f, 'E', 'L', 'F'})
	out[elf.EI_CLASS] = byte(elf.ELFCLASS64)
	out[elf.EI_DATA] = byte(elf.ELFDATA2LSB)
	out[elf.EI_VERSION] = byte(elf.EV_CURRENT)
	le.PutUint16(out[16:18], uint16(elf.ET_REL))
	le.PutUint16(out[18:20], uint16(elf.EM_X86_64))
	le.PutUint32(out[20:24], uint32(elf.EV_CURRENT))
	le.PutUint16(out[52:54], 64)
	le.PutUint16(out[58:60], 64)
	le.PutUint16(out[60:62], uint16(len(secs)))
	le.PutUint16(out[62:64], uint16(shstrIdx))

	offsets := make([]uint64, len(secs))
	for i := 1; i < len(secs); i++ {
		// Align to 8 bytes.
		for len(out)%8 != 0 {
			out = append(out, 0)
		}
		offsets[i] = uint64(len(out))
		out = append(out, secs[i].data...)
	}
	for len(out)%8 != 0 {
		out = append(out, 0)
	}
	shoff := uint64(len(out))
	le.PutUint64(out[40:48], shoff)

	for i, s := range secs {
		var hdr [64]byte
		le.PutUint32(hdr[0:4], shNameOffs[i])
		le.PutUint32(hdr[4:8], uint32(s.typ))
		le.PutUint64(hdr[8:16], uint64(s.flags))
		le.PutUint64(hdr[24:32], offsets[i])
		le.PutUint64(hdr[32:40], uint64(len(s.data)))
		le.PutUint32(hdr[40:44], s.link)
		le.PutUint32(hdr[44:48], s.info)
		le.PutUint64(hdr[48:56], 1)
		le.PutUint64(hdr[56:64], s.entsize)
		out = append(out, hdr[:]...)
	}
	return out
}

// ------------------------------------------------------------ Synthetic row emitters

func (b *relBuilder) emitScheduler580(extraNOPPad bool) (siteTextOff int) {
	le := binary.LittleEndian
	// Helper getter function
	getOff := b.addText([]byte{0x48, 0x89, 0xf8, 0xc3})
	getSym := b.addFunc("sched_getter", getOff, 4)

	// Writer function containing lea + mov signatures
	var wCode []byte
	wCode = append(wCode, 0x55)
	wCode = append(wCode, writerLeaSig...)
	wCode = append(wCode, 0x90)
	wCode = append(wCode, writerMovSig...)
	wCode = append(wCode, 0xc3)
	wOff := b.addText(wCode)
	wSym := b.addFunc("sched_writer", wOff, len(wCode))

	// Installer storing writer address at slot 0x1234
	const slot uint32 = 0x1234
	instCode := make([]byte, 12)
	copy(instCode[0:3], []byte{0x48, 0xc7, 0x87})
	le.PutUint32(instCode[3:7], slot)
	instCode[11] = 0xc3
	instOff := b.addText(instCode)
	b.addFunc("sched_installer", instOff, len(instCode))
	b.addRelaText(uint64(instOff+7), elf.R_X86_64_32S, wSym, 0)

	thunkSym := b.addUndef("__x86_indirect_thunk_rax")

	// Callback function with narrow scheduler signature
	cb := make([]byte, 0x120)
	for i := range cb {
		cb[i] = 0x90
	}
	sig := 0x10
	copy(cb[sig:sig+6], []byte{0x66, 0x83, 0x3a, 0x0e, 0x0f, 0x85})
	le.PutUint32(cb[sig+6:sig+10], 0xaf)
	cb[sig+10] = 0xf6
	cb[sig+11] = 0x87
	le.PutUint32(cb[sig+12:sig+16], 0x54d0)
	cb[sig+16] = 0x10
	cb[sig+17] = 0x75
	cb[sig+18] = 0x76
	if !extraNOPPad {
		// Put a non-NOP byte at +19 so 6B patched form does not collide unless requested.
		cb[sig+19] = 0x48
	}
	// Disable block at sig+19+0x76: call getter (5B), args (25B), slot (4B), call thunk (5B), jmp fallthrough (5B)
	callGet := sig + 19 + 0x76
	cb[callGet] = 0xe8
	anchor := callGet + 5
	copy(cb[anchor:anchor+len(narrowSchedArgs)], narrowSchedArgs)
	le.PutUint32(cb[anchor+25:anchor+29], slot)
	cb[anchor+29] = 0xe8
	cb[anchor+34] = 0xe9
	jmpBack := int32((sig + 19) - (anchor + 39))
	le.PutUint32(cb[anchor+35:anchor+39], uint32(jmpBack))

	cbOff := b.addText(cb)
	b.addFunc("sched_callback", cbOff, len(cb))
	b.addRelaText(uint64(cbOff+anchor-4), elf.R_X86_64_PC32, getSym, -4)
	b.addRelaText(uint64(cbOff+anchor+30), elf.R_X86_64_PC32, thunkSym, -4)
	return cbOff + sig + 17
}

func (b *relBuilder) emitScheduler620() (siteTextOff int) {
	cb := make([]byte, 0x40)
	copy(cb[8:], schedulerCode620)
	cbOff := b.addText(cb)
	b.addFunc("sched_callback_620", cbOff, len(cb))
	return cbOff + 8 + schedSiteOffset
}

func (b *relBuilder) emitModuleGate(useThunk bool) (siteTextOff int) {
	vgxSym := b.addUndef("os_is_vgx_hyper")
	callTarget := vgxSym

	if useThunk {
		thunk := []byte{0xf3, 0x0f, 0x1e, 0xfa, 0xe9, 0x00, 0x00, 0x00, 0x00}
		tOff := b.addText(thunk)
		callTarget = b.addFunc("vgx_thunk", tOff, 9)
		b.addRelaText(uint64(tOff+5), elf.R_X86_64_PC32, vgxSym, -4)
	}

	strOff := b.addRodataStr("NVRM: vGPU host system is not supported by this driver")
	roSym := b.addSym(synthSym{
		name:  "",
		typ:   elf.STT_SECTION,
		bind:  elf.STB_LOCAL,
		shndx: 0xff00, // .rodata sentinel
	})

	fn := make([]byte, 0x60)
	for i := range fn {
		fn[i] = 0x90
	}
	fn[8] = 0xe8 // call
	fn[13] = 0x84
	fn[14] = 0xc0
	fn[15] = 0x75 // jne +0x10 -> 17 + 0x10 = 0x21
	fn[16] = 0x10
	// At 0x25 (within [0x21, 0x21+0x60]), emit mov $str, %rdi placeholder with R_X86_64_32S
	fn[0x25] = 0x48
	fnOff := b.addText(fn)
	b.addFunc("rm_is_supported_device", fnOff, len(fn))
	b.addRelaText(uint64(fnOff+9), elf.R_X86_64_PC32, callTarget, -4)
	b.addRelaText(uint64(fnOff+0x28), elf.R_X86_64_32S, roSym, int64(strOff))
	return fnOff + 15
}

func (b *relBuilder) emitVFCount() (siteTextOff int) {
	cfgRead := b.addUndef("pci_cfg_read")
	fn := make([]byte, 0x120)
	pos := 0x10
	copy(fn[pos:], []byte{0xbe, 0xd8, 0x0b, 0x00, 0x00}) // mov $0xbd8,%esi
	pos += 5
	call1 := pos
	fn[pos] = 0xe8
	pos += 5
	loadOff := pos
	copy(fn[pos:], []byte{0x0f, 0xb7, 0x45, 0x06}) // movzwl 6(%rbp),%eax
	pos += 4
	copy(fn[pos:], []byte{0xbe, 0xe0, 0x0b, 0x00, 0x00}) // mov $0xbe0,%esi
	pos += 5
	// mov %eax, 0x100(%rbx) -> 89 83 00 01 00 00
	copy(fn[pos:], []byte{0x89, 0x83, 0x00, 0x01, 0x00, 0x00})
	pos += 6
	bars := [][]byte{
		{0xbe, 0xf0, 0x0b, 0x00, 0x00},
		{0xbe, 0xf4, 0x0b, 0x00, 0x00},
		{0xbe, 0xf8, 0x0b, 0x00, 0x00},
		{0xbe, 0xfc, 0x0b, 0x00, 0x00},
		{0xbe, 0x00, 0x0c, 0x00, 0x00},
	}
	var barCalls []int
	for _, bar := range bars {
		copy(fn[pos:], bar)
		pos += 5
		barCalls = append(barCalls, pos)
		fn[pos] = 0xe8
		pos += 5
	}
	fnOff := b.addText(fn)
	b.addFunc("sriov_read_caps", fnOff, len(fn))
	b.addRelaText(uint64(fnOff+call1+1), elf.R_X86_64_PC32, cfgRead, -4)
	for _, c := range barCalls {
		b.addRelaText(uint64(fnOff+c+1), elf.R_X86_64_PC32, cfgRead, -4)
	}
	return fnOff + loadOff
}

func (b *relBuilder) emitAdaPlacement(major620 bool) (windowOff, siteTextOff int) {
	code := append([]byte(nil), placementCode580...)
	if major620 {
		code = append([]byte(nil), placementCode620...)
	}
	code[3] = 0xe8  // disp8
	code[10] = 0x55 // reg=2 (%rdx): (0x55>>3)&7 == 2
	code[11] = 0xd0
	code[14] = 0x02 // SIB base=2 (%rdx): 0x02&7 == 2
	code[21] = 0x12
	code[22] = 0x01

	fn := make([]byte, 0x40)
	copy(fn[8:], code)
	fnOff := b.addText(fn)
	b.addFunc("ada_placement_fn", fnOff, len(fn))
	return fnOff + 8, fnOff + 8 + 19
}

func (b *relBuilder) emitAdaSlot(major620 bool) (branchOff, heapOff int) {
	le := binary.LittleEndian
	var win []byte
	var gsp []byte
	var arm int
	var reg1, reg2 int
	if major620 {
		win = append([]byte(nil), slotCode620...)
		gsp = append([]byte(nil), slotGsp620...)
		arm = 0x8e
		reg1, reg2 = 14, 29
	} else {
		win = append([]byte(nil), slotCode580...)
		gsp = append([]byte(nil), slotGsp580...)
		arm = 0x9f
		reg1, reg2 = 13, 29
	}
	// Use %r14 (0xf7 -> 0xf7 for r14, 0xff for r15) consistently.
	win[reg1] = 0xf7
	win[reg2] = 0xf7
	gsp[2] = 0xf7

	fn := make([]byte, 0x200)
	bPos := 0x10
	target := 0x80
	rel32 := int32(target - (bPos + 6))
	le.PutUint32(win[2:6], uint32(rel32))
	copy(fn[bPos:], win)
	copy(fn[target:], gsp)
	copy(fn[target+arm:], slotFormulaStock)

	fnOff := b.addText(fn)
	b.addFunc("ada_slot_fn", fnOff, len(fn))
	return fnOff + bPos, fnOff + target + arm
}

func (b *relBuilder) emitTypeTableAccept() (windowOff, siteTextOff int) {
	code := append([]byte(nil), acceptCode...)
	code[3] = 0xe8  // -0x18
	code[12] = 0xf0 // -0x10 == -0x18 + 8
	code[29] = 0xe8 // matches code[3]
	fn := make([]byte, 0x40)
	copy(fn[8:], code)
	fnOff := b.addText(fn)
	b.addFunc("type_table_check", fnOff, len(fn))
	return fnOff + 8, fnOff + 8 + 18
}

func (b *relBuilder) emitDisplayIdx39() (siteTextOff int) {
	stubOff := b.addText([]byte{0x31, 0xc0, 0xc3, 0x90})
	stubSym := b.addFunc("is_vgpu_host_stub", stubOff, 4)

	code := append([]byte(nil), idx39Code...)
	// Test hardened wildcards: non-zero upper bytes in jne rel32 and varied je disp8.
	code[7] = 0x34
	code[8] = 0x12
	code[9] = 0x00
	code[10] = 0x00
	code[19] = 0x2c
	fn := make([]byte, 0x40)
	copy(fn[8:], code)
	fnOff := b.addText(fn)
	b.addFunc("disp_idx39_fn", fnOff, len(fn))
	b.addRelaText(uint64(fnOff+8+idx39CallOffset+1), elf.R_X86_64_PC32, stubSym, -4)
	return fnOff + 8 + idx39CallOffset
}

func (b *relBuilder) emitConfigAccept() (siteTextOff int) {
	code := append([]byte(nil), configAcceptCode...)
	code[2] = 0x40
	code[10] = 0x80
	code[21] = 0x39 // varied je disp8 (hardened b21 mask)
	fn := make([]byte, 0x40)
	copy(fn[8:], code)
	fnOff := b.addText(fn)
	b.addFunc("config_accept_fn", fnOff, len(fn))
	return fnOff + 8 + 20
}

func buildFullSyntheticObject(major int) []byte {
	b := newRelBuilder()
	b.padText(0x40)
	if major >= 620 {
		b.emitScheduler620()
	} else {
		b.emitScheduler580(false)
	}
	b.emitModuleGate(true)
	b.emitVFCount()
	b.emitAdaPlacement(major >= 620)
	b.emitAdaSlot(major >= 620)
	b.emitTypeTableAccept()
	b.emitDisplayIdx39()
	if major >= 620 {
		b.emitConfigAccept()
		addSyntheticConsumerPF(b, layoutR62070, true)
	} else {
		addSyntheticConsumerPF(b, layoutR580, true)
	}
	return b.build()
}

// ------------------------------------------------------------ Synthetic ET_DYN builder for grcaps

const (
	grCapsTestImgLen = 0x4000
	grCapsTestSigAt  = 0x1100
	grCapsTestHelper = 0x1800
)

func buildGrCapsImage(mode string, rxFilesz uint64) []byte {
	le := binary.LittleEndian
	img := make([]byte, grCapsTestImgLen)
	copy(img[0:7], []byte{0x7f, 'E', 'L', 'F', 2, 1, 1})
	le.PutUint16(img[0x10:0x12], uint16(elf.ET_DYN))
	le.PutUint16(img[0x12:0x14], uint16(elf.EM_X86_64))
	le.PutUint64(img[0x20:0x28], 0x40) // e_phoff
	le.PutUint16(img[0x36:0x38], 0x38) // e_phentsize
	le.PutUint16(img[0x38:0x3a], 3)    // e_phnum

	putPhdr := func(idx int, flags uint32, off, filesz, memsz uint64) {
		h := 0x40 + 0x38*idx
		le.PutUint32(img[h:h+4], uint32(elf.PT_LOAD))
		le.PutUint32(img[h+4:h+8], flags)
		le.PutUint64(img[h+8:h+16], off)
		le.PutUint64(img[h+0x10:h+0x18], off)
		le.PutUint64(img[h+0x20:h+0x28], filesz)
		le.PutUint64(img[h+0x28:h+0x30], memsz)
	}
	putPhdr(0, uint32(elf.PF_R), 0, 0x1000, 0x1000)
	putPhdr(1, uint32(elf.PF_R|elf.PF_X), 0x1000, rxFilesz, rxFilesz)
	putPhdr(2, uint32(elf.PF_R|elf.PF_W), grCapsTestImgLen, 0, 0x100)

	switch mode {
	case "origin":
		copy(img[grCapsTestSigAt:], grCapsOriginSig)
		rel := uint32(grCapsTestHelper - (grCapsTestSigAt + len(grCapsOriginSig) + 4))
		le.PutUint32(img[grCapsTestSigAt+len(grCapsOriginSig):], rel)
	case "vec0":
		load, store, _ := vecShapeBytes(grCapsVecShapes[0])
		copy(img[0x1100:], load[:])
		copy(img[0x1140:], store[:])
		// Decoy matching call-shape offset elsewhere
		copy(img[0x1200:], []byte{0x48, 0x81, 0xc7, 0x6c, 0x02, 0x01, 0x00})
	case "vec1":
		load, store, _ := vecShapeBytes(grCapsVecShapes[1])
		copy(img[0x1100:], load[:])
		copy(img[0x1150:], store[:])
	}
	return img
}

// ------------------------------------------------------------ Unit Tests

func TestScheduler580And620AndRevert(t *testing.T) {
	// 580 narrow (2B) + revert
	b580 := newRelBuilder()
	wantOff := b580.emitScheduler580(false)
	stock := b580.build()

	site, err := InspectRow(stock, "scheduler")
	if err != nil {
		t.Fatalf("inspect 580 scheduler: %v", err)
	}
	if site.Patched || site.Width != 2 || site.TextOffset != uint64(wantOff) || site.Function != "sched_callback" {
		t.Fatalf("unexpected 580 site: %+v", site)
	}

	patched := append([]byte(nil), stock...)
	if err := applySingleSiteEdit(patched, site); err != nil {
		t.Fatalf("apply 580 scheduler: %v", err)
	}
	site2, err := InspectRow(patched, "scheduler")
	if err != nil || !site2.Patched || site2.Width != 2 {
		t.Fatalf("re-inspect patched 580 scheduler: site=%+v err=%v", site2, err)
	}

	reverted, err := RevertScheduler(patched, stock)
	if err != nil {
		t.Fatalf("RevertScheduler failed: %v", err)
	}
	if !bytes.Equal(reverted, stock) {
		t.Fatalf("reverted bytes do not match stock")
	}

	// Modified byte outside patch site must refuse revert.
	modified := append([]byte(nil), patched...)
	modified[site.FileOffset-1] ^= 0xff
	if _, err := RevertScheduler(modified, stock); err == nil {
		t.Fatalf("expected RevertScheduler refusal on modified image")
	}

	// 580 narrow followed by NOP padding settles back to width 2 when patched.
	bPad := newRelBuilder()
	bPad.emitScheduler580(true)
	padStock := bPad.build()
	ps, err := InspectRow(padStock, "scheduler")
	if err != nil || ps.Width != 2 {
		t.Fatalf("inspect 580 nop-padded stock: site=%+v err=%v", ps, err)
	}
	padPatched := append([]byte(nil), padStock...)
	copy(padPatched[ps.FileOffset:ps.FileOffset+2], []byte{0x90, 0x90})
	psAfter, err := InspectRow(padPatched, "scheduler")
	if err != nil || !psAfter.Patched || psAfter.Width != 2 {
		t.Fatalf("expected narrow width 2 after NOP-padded patch: site=%+v err=%v", psAfter, err)
	}

	// 620 wide (6B)
	b620 := newRelBuilder()
	want620 := b620.emitScheduler620()
	stock620 := b620.build()
	s620, err := InspectRow(stock620, "scheduler")
	if err != nil || s620.Patched || s620.Width != 6 || s620.TextOffset != uint64(want620) {
		t.Fatalf("inspect 620 scheduler: site=%+v err=%v", s620, err)
	}

	// Uniqueness=2 refusal
	bDup := newRelBuilder()
	bDup.emitScheduler620()
	bDup.emitScheduler620()
	if _, err := InspectRow(bDup.build(), "scheduler"); err == nil {
		t.Fatalf("expected uniqueness=2 refusal for scheduler")
	}

	// Uniqueness=0 refusal
	bEmpty := newRelBuilder()
	bEmpty.padText(0x80)
	if _, err := InspectRow(bEmpty.build(), "scheduler"); err == nil {
		t.Fatalf("expected uniqueness=0 refusal for scheduler")
	}
}

func TestModuleGateDirectAndThunk(t *testing.T) {
	for _, useThunk := range []bool{false, true} {
		b := newRelBuilder()
		wantOff := b.emitModuleGate(useThunk)
		stock := b.build()

		s, err := InspectRow(stock, "module-gate")
		if err != nil {
			t.Fatalf("thunk=%v inspect: %v", useThunk, err)
		}
		if s.Patched || s.Width != 2 || s.TextOffset != uint64(wantOff) || s.Function != "rm_is_supported_device" {
			t.Fatalf("thunk=%v unexpected site: %+v", useThunk, s)
		}
		patched := append([]byte(nil), stock...)
		if err := applySingleSiteEdit(patched, s); err != nil {
			t.Fatalf("thunk=%v apply: %v", useThunk, err)
		}
		s2, err := InspectRow(patched, "module-gate")
		if err != nil || !s2.Patched || s2.FileOffset != s.FileOffset {
			t.Fatalf("thunk=%v re-inspect: site=%+v err=%v", useThunk, s2, err)
		}
	}
}

func TestVFCount(t *testing.T) {
	b := newRelBuilder()
	wantOff := b.emitVFCount()
	stock := b.build()

	s, err := InspectRow(stock, "vf-count")
	if err != nil || s.Patched || s.Width != 4 || s.TextOffset != uint64(wantOff) {
		t.Fatalf("inspect vf-count: site=%+v err=%v", s, err)
	}
	patched := append([]byte(nil), stock...)
	if err := applySingleSiteEdit(patched, s); err != nil {
		t.Fatalf("apply vf-count: %v", err)
	}
	s2, err := InspectRow(patched, "vf-count")
	if err != nil || !s2.Patched || !bytes.Equal(s2.OldBytes, []byte{0x31, 0xc0, 0xb0, 0x04}) {
		t.Fatalf("re-inspect vf-count: site=%+v err=%v", s2, err)
	}

	// Duplicate refusal
	bDup := newRelBuilder()
	bDup.emitVFCount()
	bDup.emitVFCount()
	if _, err := InspectRow(bDup.build(), "vf-count"); err == nil {
		t.Fatalf("expected duplicate vf-count refusal")
	}
}

func TestAdaPlacementHardenedB5(t *testing.T) {
	for _, major620 := range []bool{false, true} {
		b := newRelBuilder()
		winOff, siteOff := b.emitAdaPlacement(major620)
		stock := b.build()

		s, err := InspectRow(stock, "ada-placement")
		if err != nil || s.Patched || s.Width != 1 || s.TextOffset != uint64(siteOff) {
			t.Fatalf("major620=%v inspect: site=%+v err=%v", major620, s, err)
		}
		patched := append([]byte(nil), stock...)
		if err := applySingleSiteEdit(patched, s); err != nil {
			t.Fatalf("major620=%v apply: %v", major620, err)
		}
		s2, err := InspectRow(patched, "ada-placement")
		if err != nil || !s2.Patched {
			t.Fatalf("major620=%v re-inspect: site=%+v err=%v", major620, s2, err)
		}

		// Audit B5 invariant (mirrors test_patch_ada.c:664): stride modification MUST refuse.
		badStride := append([]byte(nil), stock...)
		winFileOff := s.FileOffset - 19
		badStride[winFileOff+4] ^= 0x10
		if _, err := InspectRow(badStride, "ada-placement"); err == nil {
			t.Fatalf("major620=%v expected stride mismatch refusal (at=%d)", major620, winOff)
		}

		// Base register mismatch between load and store MUST refuse.
		badReg := append([]byte(nil), stock...)
		badReg[winFileOff+14] = 0x03 // base=3 != load reg=2
		if _, err := InspectRow(badReg, "ada-placement"); err == nil || !strings.Contains(err.Error(), "register") {
			t.Fatalf("major620=%v expected register mismatch refusal, got %v", major620, err)
		}
	}
}

func TestAdaSlotHardenedS3(t *testing.T) {
	for _, major620 := range []bool{false, true} {
		b := newRelBuilder()
		brOff, heapOff := b.emitAdaSlot(major620)
		stock := b.build()

		s, err := InspectRow(stock, "ada-slot")
		if err != nil || s.Patched || s.Width != 6 || s.TextOffset != uint64(brOff) || s.site2TextOffset != uint64(heapOff) {
			t.Fatalf("major620=%v inspect: site=%+v err=%v", major620, s, err)
		}
		// Verify exact rel32+1 math: 0f 85 rel32 -> e9 (rel32+1) 90
		oldRel := int32(binary.LittleEndian.Uint32(s.OldBytes[2:6]))
		newRel := int32(binary.LittleEndian.Uint32(s.NewBytes[1:5]))
		if s.NewBytes[0] != 0xe9 || s.NewBytes[5] != 0x90 || newRel != oldRel+1 {
			t.Fatalf("major620=%v bad jmp rewrite: old=%x new=%x", major620, s.OldBytes, s.NewBytes)
		}

		patched := append([]byte(nil), stock...)
		if err := applySingleSiteEdit(patched, s); err != nil {
			t.Fatalf("major620=%v apply: %v", major620, err)
		}
		// Verify 7 NOPs written at heap site
		if !bytes.Equal(patched[s.site2:s.site2+7], bytes.Repeat([]byte{0x90}, 7)) {
			t.Fatalf("major620=%v heap site not NOPed", major620)
		}
		s2, err := InspectRow(patched, "ada-slot")
		if err != nil || !s2.Patched || !bytes.Equal(s2.OldBytes, s.OldBytes) || !bytes.Equal(s2.NewBytes, s.NewBytes) {
			t.Fatalf("major620=%v re-inspect: site=%+v err=%v", major620, s2, err)
		}

		// Partial edit (branch patched, heap still stock) MUST refuse.
		partial := append([]byte(nil), stock...)
		copy(partial[s.FileOffset:s.FileOffset+6], s.NewBytes)
		if _, err := InspectRow(partial, "ada-slot"); err == nil || !strings.Contains(err.Error(), "partly edited") {
			t.Fatalf("major620=%v expected partly-edited refusal, got %v", major620, err)
		}
	}
}

func TestTypeTableAcceptHardenedS1(t *testing.T) {
	b := newRelBuilder()
	_, siteOff := b.emitTypeTableAccept()
	stock := b.build()

	s, err := InspectRow(stock, "type-table-accept")
	if err != nil || s.Patched || s.Width != 2 || s.TextOffset != uint64(siteOff) {
		t.Fatalf("inspect accept: site=%+v err=%v", s, err)
	}
	patched := append([]byte(nil), stock...)
	if err := applySingleSiteEdit(patched, s); err != nil {
		t.Fatalf("apply accept: %v", err)
	}
	s2, err := InspectRow(patched, "type-table-accept")
	if err != nil || !s2.Patched {
		t.Fatalf("re-inspect accept: site=%+v err=%v", s2, err)
	}

	// Break stack-slot invariant (at[12] != at[3]+8) -> refuse.
	bad := append([]byte(nil), stock...)
	bad[s.FileOffset-18+12] = 0xf4
	if _, err := InspectRow(bad, "type-table-accept"); err == nil || !strings.Contains(err.Error(), "stack slots") {
		t.Fatalf("expected stack-slot refusal, got %v", err)
	}
}

func TestDisplayIdx39Hardened(t *testing.T) {
	b := newRelBuilder()
	siteOff := b.emitDisplayIdx39()
	stock := b.build()

	s, err := InspectRow(stock, "display-idx39")
	if err != nil || s.Patched || s.Width != 5 || s.TextOffset != uint64(siteOff) || s.RelaOffset == 0 {
		t.Fatalf("inspect display-idx39: site=%+v err=%v", s, err)
	}
	origInfo := binary.LittleEndian.Uint64(stock[s.RelaOffset+8 : s.RelaOffset+16])
	origSym := elf.R_SYM64(origInfo)

	patched := append([]byte(nil), stock...)
	if err := applySingleSiteEdit(patched, s); err != nil {
		t.Fatalf("apply display-idx39: %v", err)
	}
	newInfo := binary.LittleEndian.Uint64(patched[s.RelaOffset+8 : s.RelaOffset+16])
	if elf.R_SYM64(newInfo) != origSym || elf.R_X86_64(elf.R_TYPE64(newInfo)) != elf.R_X86_64_NONE {
		t.Fatalf("expected R_X86_64_NONE with preserved sym %d, got sym=%d type=%d",
			origSym, elf.R_SYM64(newInfo), elf.R_TYPE64(newInfo))
	}
	s2, err := InspectRow(patched, "display-idx39")
	if err != nil || !s2.Patched || s2.RelaOffset != s.RelaOffset {
		t.Fatalf("re-inspect display-idx39: site=%+v err=%v", s2, err)
	}

	// Partial edit (bytes patched, relocation still PC32) -> refuse.
	partial := append([]byte(nil), stock...)
	copy(partial[s.FileOffset:s.FileOffset+5], idx39New)
	if _, err := InspectRow(partial, "display-idx39"); err == nil || !strings.Contains(err.Error(), "partly edited") {
		t.Fatalf("expected partly-edited refusal, got %v", err)
	}
}

func TestConfigAccept620AndRetiredTypeGroupSeed(t *testing.T) {
	b := newRelBuilder()
	caOff := b.emitConfigAccept()
	stock := b.build()

	ca, err := InspectRow(stock, "config-accept")
	if err != nil || ca.Patched || ca.Width != 1 || ca.TextOffset != uint64(caOff) {
		t.Fatalf("config-accept inspect: site=%+v err=%v", ca, err)
	}
	if _, err := InspectRow(stock, "type-group-seed"); err == nil || !strings.Contains(err.Error(), "no revision named") {
		t.Fatalf("expected retired type-group-seed refusal, got err=%v", err)
	}

	patched := append([]byte(nil), stock...)
	if err := applySingleSiteEdit(patched, ca); err != nil {
		t.Fatalf("config-accept apply: %v", err)
	}
	if ca2, err := InspectRow(patched, "config-accept"); err != nil || !ca2.Patched {
		t.Fatalf("config-accept re-inspect: site=%+v err=%v", ca2, err)
	}
}

func TestPatchObject580And620AndValidateBeforeMutate(t *testing.T) {
	// 580 full plan: 7 rows -> 8 PatchSites (including ada-slot-heap)
	stock580 := buildFullSyntheticObject(580)
	stock580Copy := append([]byte(nil), stock580...)
	plan580 := PatchPlan{
		Major:           580,
		NeedVFCount:     true,
		KeepBootDisplay: true,
	}
	res580, err := PatchObject(stock580, plan580)
	if err != nil {
		t.Fatalf("PatchObject 580: %v", err)
	}
	if !bytes.Equal(stock580, stock580Copy) {
		t.Fatalf("PatchObject mutated caller input slice")
	}
	// 580 full plan: 7 core rows (8 sites incl ada-slot-heap) + 14 Consumer-PF baseline rows (19 sites incl swrl-overrun-guard-jae, host-scrub-on-free-gm107, host-scrub-on-free-blacklist-off & vgx-timeout-restore-long) + 3 Consumer-PF display rows (3 sites) = 30 sites
	if len(res580.Sites) != 30 {
		t.Fatalf("expected 30 sites for full 580 plan, got %d", len(res580.Sites))
	}
	if len(res580.PatchsetHash) != 64 {
		t.Fatalf("expected 64-char sha256 PatchsetHash, got %q", res580.PatchsetHash)
	}
	// Deterministic hash check
	res580Again, err := PatchObject(stock580, plan580)
	if err != nil || res580Again.PatchsetHash != res580.PatchsetHash {
		t.Fatalf("PatchsetHash not deterministic: %q vs %q (err=%v)", res580.PatchsetHash, res580Again.PatchsetHash, err)
	}
	// CompareText on stock580 vs patched580 MUST pass
	if err := CompareText(stock580, res580.Data, res580.Sites); err != nil {
		t.Fatalf("CompareText 580 failed: %v", err)
	}
	// Second PatchObject on already-patched bytes MUST refuse
	if _, err := PatchObject(res580.Data, plan580); err == nil {
		t.Fatalf("expected refusal when PatchObject runs on already-patched object")
	}

	// 620 full plan: 8 rows -> 9 PatchSites (including ada-slot-heap; type-group-seed retired)
	stock620 := buildFullSyntheticObject(620)
	plan620 := PatchPlan{
		Major:           620,
		NeedVFCount:     true,
		KeepBootDisplay: true,
	}
	res620, err := PatchObject(stock620, plan620)
	if err != nil {
		t.Fatalf("PatchObject 620: %v", err)
	}
	// 620 full plan: 8 core rows (9 sites incl ada-slot-heap) + 14 Consumer-PF baseline rows (18 sites incl host-scrub-on-free-gm107, host-scrub-on-free-blacklist-off & vgx-timeout-restore-long) + 3 Consumer-PF display rows (3 sites) = 30 sites
	if len(res620.Sites) != 30 {
		t.Fatalf("expected 30 sites for full 620 plan, got %d", len(res620.Sites))
	}
	if res620.PatchsetHash == res580.PatchsetHash {
		t.Fatalf("expected distinct PatchsetHash between 580 and 620 plans")
	}
	if err := CompareText(stock620, res620.Data, res620.Sites); err != nil {
		t.Fatalf("CompareText 620 failed: %v", err)
	}

	// Validate-before-mutate: request 620 plan on a 580 object (missing config-accept)
	if _, err := PatchObject(stock580, plan620); err == nil || !strings.Contains(err.Error(), "config-accept") {
		t.Fatalf("expected config-accept error on 580 object with 620 plan, got %v", err)
	}
	if !bytes.Equal(stock580, stock580Copy) {
		t.Fatalf("failed PatchObject mutated caller input slice")
	}

	// All-gen default (NeedVFCount=true, KeepBootDisplay=false) applies baseline + vf-count, omits only display-idx39.
	headlessRes, err := PatchObject(stock620, PatchPlan{
		Major:           620,
		NeedVFCount:     true,
		KeepBootDisplay: false,
	})
	if err != nil {
		t.Fatalf("PatchObject headless 620: %v", err)
	}
	siteNames := make(map[string]bool, len(headlessRes.Sites))
	for _, s := range headlessRes.Sites {
		siteNames[s.Name] = true
	}
	for _, want := range []string{"scheduler", "module-gate", "vf-count", "ada-placement", "ada-slot", "ada-slot-heap", "type-table-accept", "config-accept", "swrl-overrun-guard", "host-scrub-on-free", "swrl-pf-maxcount", "p2p-sriov-gfid", "p2p-vgx-bar1"} {
		if !siteNames[want] {
			t.Fatalf("headless 620 build missing %s: %v", want, siteNames)
		}
	}
	if siteNames["display-idx39"] || siteNames["vgx-primary-device-restore"] || siteNames["display-deferred-vblank"] || siteNames["display-nvfbc-host"] || siteNames["type-group-seed"] {
		t.Fatalf("headless 620 build unexpectedly included display rows or retired type-group-seed: %v", siteNames)
	}
	if err := CompareText(stock620, headlessRes.Data, headlessRes.Sites); err != nil {
		t.Fatalf("CompareText headless 620 failed: %v", err)
	}

	// Native Pro Ada/Ampere (NeedVFCount=false, KeepBootDisplay=false) keeps all-gen baseline (ada-slot + ada-placement) and omits only vf-count and display-idx39.
	proRes, err := PatchObject(stock620, PatchPlan{
		Major:           620,
		NeedVFCount:     false,
		KeepBootDisplay: false,
	})
	if err != nil {
		t.Fatalf("PatchObject Pro Ada: %v", err)
	}
	proNames := make(map[string]bool, len(proRes.Sites))
	for _, s := range proRes.Sites {
		proNames[s.Name] = true
	}
	if proNames["vf-count"] || proNames["display-idx39"] {
		t.Fatalf("Pro Ada (headless) must omit vf-count and display-idx39, got %v", proNames)
	}
	if !proNames["ada-slot"] || !proNames["ada-placement"] || !proNames["config-accept"] {
		t.Fatalf("Pro Ada build missing all-gen baseline rows: %v", proNames)
	}
}

func TestGrCapsOriginAndVecShapes(t *testing.T) {
	// 1. Origin call shape
	orig := buildGrCapsImage("origin", 0x2800)
	site, err := InspectGrCaps(orig)
	if err != nil || site.Patched || site.Width != 5 || site.FileOffset != uint64(grCapsTestSigAt+len(grCapsOriginSig)-1) {
		t.Fatalf("origin inspect: site=%+v err=%v", site, err)
	}
	patched, sha, err := PatchGrCaps(orig)
	if err != nil || len(sha) != 64 {
		t.Fatalf("origin patch: sha=%q err=%v", sha, err)
	}
	// Verify only site (5B), trampoline at 0x3800 (12B), and p_filesz/p_memsz at 0x78+0x20..0x30 changed
	for i := range orig {
		if orig[i] == patched[i] {
			continue
		}
		inSite := uint64(i) >= site.FileOffset && uint64(i) < site.FileOffset+5
		inCave := i >= 0x3800 && i < 0x380c
		inPhdr := i >= 0x78+0x20 && i < 0x78+0x30
		if !inSite && !inCave && !inPhdr {
			t.Fatalf("origin patch modified unexpected byte at 0x%x", i)
		}
	}
	if patched[0x3800] != 0x57 || patched[0x3801] != 0xe8 || !bytes.Equal(patched[0x3806:0x380c], grCapsTrampTail) {
		t.Fatalf("origin trampoline malformed: %x", patched[0x3800:0x380c])
	}
	if binary.LittleEndian.Uint64(patched[0x78+0x20:0x78+0x28]) != 0x3000 ||
		binary.LittleEndian.Uint64(patched[0x78+0x28:0x78+0x30]) != 0x3000 {
		t.Fatalf("origin p_filesz/p_memsz not extended to page boundary")
	}
	siteAfter, err := InspectGrCaps(patched)
	if err != nil || !siteAfter.Patched || siteAfter.FileOffset != site.FileOffset {
		t.Fatalf("origin re-inspect: site=%+v err=%v", siteAfter, err)
	}
	// Idempotent PatchGrCaps on already-patched image
	patched2, sha2, err := PatchGrCaps(patched)
	if err != nil || sha2 != sha || !bytes.Equal(patched2, patched) {
		t.Fatalf("origin idempotent patch failed: err=%v", err)
	}

	// 2. Vector shapes 0 and 1
	for _, mode := range []string{"vec0", "vec1"} {
		vImg := buildGrCapsImage(mode, 0x2800)
		vs, err := InspectGrCaps(vImg)
		if err != nil || vs.Patched || vs.Width != 7 {
			t.Fatalf("%s inspect: site=%+v err=%v", mode, vs, err)
		}
		vp, _, err := PatchGrCaps(vImg)
		if err != nil {
			t.Fatalf("%s patch: %v", mode, err)
		}
		if vp[vs.FileOffset] != 0xe9 || vp[vs.FileOffset+5] != 0x66 || vp[vs.FileOffset+6] != 0x90 {
			t.Fatalf("%s redirect bytes wrong: %x", mode, vp[vs.FileOffset:vs.FileOffset+7])
		}
		if vp[0x3807] != 0x80 || vp[0x3808] != 0xa7 || vp[0x380d] != 0xfb || vp[0x380e] != 0xe9 {
			t.Fatalf("%s trampoline wrong: %x", mode, vp[0x3800:0x3813])
		}
		if mode == "vec0" && !bytes.Equal(vp[0x1200:0x1207], vImg[0x1200:0x1207]) {
			t.Fatalf("vec0 decoy bytes were touched")
		}
		vs2, err := InspectGrCaps(vp)
		if err != nil || !vs2.Patched || vs2.FileOffset != vs.FileOffset {
			t.Fatalf("%s re-inspect: site=%+v err=%v", mode, vs2, err)
		}
	}

	// 3. Refusals
	if _, err := InspectGrCaps(buildGrCapsImage("none", 0x2800)); err == nil || !strings.Contains(err.Error(), "sig-absent:origin") {
		t.Fatalf("expected sig-absent refusal, got %v", err)
	}
	dup := buildGrCapsImage("origin", 0x2800)
	copy(dup[0x1300:], grCapsOriginSig)
	if _, err := InspectGrCaps(dup); err == nil || !strings.Contains(err.Error(), "sig-ambiguous:origin (2 hits") {
		t.Fatalf("expected sig-ambiguous refusal, got %v", err)
	}
	if _, err := InspectGrCaps(buildGrCapsImage("origin", 0x2ff8)); err == nil || !strings.Contains(err.Error(), "cave-size:8 bytes") {
		t.Fatalf("expected cave-size refusal, got %v", err)
	}
	nonEmptyCave := buildGrCapsImage("origin", 0x2800)
	nonEmptyCave[0x3802] = 0x42
	if _, err := InspectGrCaps(nonEmptyCave); err == nil || !strings.Contains(err.Error(), "cave-not-empty") {
		t.Fatalf("expected cave-not-empty refusal, got %v", err)
	}
	writable := buildGrCapsImage("origin", 0x2800)
	binary.LittleEndian.PutUint32(writable[0x40+0x38+4:0x40+0x38+8], uint32(elf.PF_R|elf.PF_W|elf.PF_X))
	if _, err := InspectGrCaps(writable); err == nil || !strings.Contains(err.Error(), "rx-segment-shape") {
		t.Fatalf("expected rx-segment-shape refusal, got %v", err)
	}
	etRel := buildGrCapsImage("origin", 0x2800)
	binary.LittleEndian.PutUint16(etRel[0x10:0x12], uint16(elf.ET_REL))
	if _, err := InspectGrCaps(etRel); err == nil {
		t.Fatalf("expected ET_REL refusal for plugin-gr-caps")
	}
}

func TestCompareTextShiftedAndFailures(t *testing.T) {
	// Simulate linked nvidia.ko where nv-kernel.o_binary is shifted by +0x100 bytes
	// inside .text and stock display-idx39 has linker-resolved non-zero PC32 bytes!
	bObj := newRelBuilder()
	bObj.padText(0x40)
	bObj.emitScheduler620()
	bObj.emitModuleGate(false)
	bObj.emitVFCount()
	bObj.emitAdaPlacement(true)
	bObj.emitAdaSlot(true)
	bObj.emitTypeTableAccept()
	bObj.emitConfigAccept()
	bObj.emitDisplayIdx39()
	addSyntheticConsumerPF(bObj, layoutR62070, true)
	objStock := bObj.build()

	plan := PatchPlan{Major: 620, KeepBootDisplay: true}
	res, err := PatchObject(objStock, plan)
	if err != nil {
		t.Fatalf("PatchObject: %v", err)
	}

	// Build shifted stockKO & patchedKO with 0x100 prefix in .text.
	buildShifted := func(srcObj []byte, resolveIdx39 bool) []byte {
		o, err := openTextObj(srcObj, true)
		if err != nil {
			t.Fatalf("openTextObj: %v", err)
		}
		b := newRelBuilder()
		b.padText(0x100) // wrapper object .text prefix
		b.addText(o.text)
		for i := 1; i < len(o.syms); i++ {
			s := o.syms[i]
			if s.typ == elf.STT_FUNC && int(s.shndx) == o.textIdx {
				b.addFunc(s.name, int(s.value)+0x100, int(s.size))
			}
		}
		if resolveIdx39 {
			// Overwrite bytes +1..+4 of display-idx39 in stock .text as ld -r would.
			for _, site := range res.Sites {
				if site.Name == "display-idx39" {
					off := 0x100 + site.TextOffset
					copy(b.text[off+1:off+5], []byte{0xaa, 0xbb, 0xcc, 0xdd})
				}
			}
		}
		return b.build()
	}

	stockKO := buildShifted(objStock, true)
	patchedKO := buildShifted(res.Data, false)

	if err := CompareText(stockKO, patchedKO, res.Sites); err != nil {
		t.Fatalf("CompareText on shifted linked KO failed: %v", err)
	}

	// Unexpected modification outside patch sites must fail.
	extraDiff := append([]byte(nil), patchedKO...)
	po, _ := openTextObj(extraDiff, false)
	extraDiff[po.textOff+4] ^= 0x55
	if err := CompareText(stockKO, extraDiff, res.Sites); err == nil || !strings.Contains(err.Error(), "unexpected .text difference") {
		t.Fatalf("expected unexpected .text difference error, got %v", err)
	}

	// Missing patch byte (unpatched module passed as patchedKO) must fail.
	if err := CompareText(stockKO, stockKO, res.Sites); err == nil {
		t.Fatalf("expected failure when patchedKO == stockKO")
	}
}

// ------------------------------------------------------------ ABICheck Tests

func makeModInfo(entries ...string) []byte {
	var out []byte
	for _, e := range entries {
		out = append(out, e...)
		out = append(out, 0)
	}
	return out
}

func makeLegacyVersions(entries []modImport) []byte {
	le := binary.LittleEndian
	buf := make([]byte, len(entries)*64)
	for i, e := range entries {
		base := i * 64
		le.PutUint64(buf[base:base+8], uint64(e.crc))
		copy(buf[base+8:base+64], e.name)
	}
	return buf
}

func makeExtVersions(entries []modImport) (names, crcs []byte) {
	le := binary.LittleEndian
	crcs = make([]byte, len(entries)*4)
	for i, e := range entries {
		names = append(names, e.name...)
		names = append(names, 0)
		le.PutUint32(crcs[i*4:i*4+4], e.crc)
	}
	names = append(names, 0, 0) // trailing compiler NUL padding
	return names, crcs
}

func buildTestCoreKO(vermagic, license string, exports []struct {
	name string
	crc  uint32
	gpl  bool
}, imports []modImport) []byte {
	le := binary.LittleEndian
	b := newRelBuilder()
	b.padText(0x40)
	b.addSection(".modinfo", elf.SHT_PROGBITS, elf.SHF_ALLOC, makeModInfo(
		"name=nvidia",
		"vermagic="+vermagic,
		"license="+license,
		"depends=",
	))
	if len(imports) > 0 {
		b.addSection("__versions", elf.SHT_PROGBITS, elf.SHF_ALLOC, makeLegacyVersions(imports))
	}

	var ksym, kcrc, ksymGPL, kcrcGPL []byte
	var symStrs []byte
	addKSym := func(name string, crc uint32, gpl bool) uint64 {
		strOff := uint64(len(symStrs))
		symStrs = append(symStrs, name...)
		symStrs = append(symStrs, 0)
		var cbuf [4]byte
		le.PutUint32(cbuf[:], crc)
		if gpl {
			ksymGPL = append(ksymGPL, make([]byte, 12)...)
			kcrcGPL = append(kcrcGPL, cbuf[:]...)
		} else {
			ksym = append(ksym, make([]byte, 12)...)
			kcrc = append(kcrc, cbuf[:]...)
		}
		return strOff
	}

	type krel struct {
		sec    string
		entry  int
		strOff uint64
	}
	var krels []krel
	var stdIdx, gplIdx int
	for _, ex := range exports {
		strOff := addKSym(ex.name, ex.crc, ex.gpl)
		if ex.gpl {
			krels = append(krels, krel{sec: "__ksymtab_gpl", entry: gplIdx, strOff: strOff})
			gplIdx++
		} else {
			krels = append(krels, krel{sec: "__ksymtab", entry: stdIdx, strOff: strOff})
			stdIdx++
		}
	}

	if len(symStrs) > 0 {
		b.rodata = append(b.rodata, symStrs...)
		roSym := b.addSym(synthSym{name: "", typ: elf.STT_SECTION, bind: elf.STB_LOCAL, shndx: 0xff00})
		if len(ksym) > 0 {
			b.addSection("__ksymtab", elf.SHT_PROGBITS, elf.SHF_ALLOC, ksym)
			b.addSection("__kcrctab", elf.SHT_PROGBITS, elf.SHF_ALLOC, kcrc)
		}
		if len(ksymGPL) > 0 {
			b.addSection("__ksymtab_gpl", elf.SHT_PROGBITS, elf.SHF_ALLOC, ksymGPL)
			b.addSection("__kcrctab_gpl", elf.SHT_PROGBITS, elf.SHF_ALLOC, kcrcGPL)
		}
		for _, kr := range krels {
			b.relas = append(b.relas, synthRela{
				targetSec: kr.sec,
				offset:    uint64(kr.entry*12 + 4),
				typ:       elf.R_X86_64_PC32,
				symIdx:    roSym,
				addend:    int64(kr.strOff),
			})
		}
	}
	return b.build()
}

func buildTestClientKO(name, vermagic, license, depends string, imports []modImport, extended bool) []byte {
	b := newRelBuilder()
	b.padText(0x40)
	b.addSection(".modinfo", elf.SHT_PROGBITS, elf.SHF_ALLOC, makeModInfo(
		"name="+name,
		"vermagic="+vermagic,
		"license="+license,
		"depends="+depends,
	))
	if extended {
		names, crcs := makeExtVersions(imports)
		b.addSection("__version_ext_names", elf.SHT_PROGBITS, elf.SHF_ALLOC, names)
		b.addSection("__version_ext_crcs", elf.SHT_PROGBITS, elf.SHF_ALLOC, crcs)
	} else if len(imports) > 0 {
		b.addSection("__versions", elf.SHT_PROGBITS, elf.SHF_ALLOC, makeLegacyVersions(imports))
	}
	return b.build()
}

func TestABICheck(t *testing.T) {
	dir := t.TempDir()
	vm := "6.17.2-1-pve SMP preempt mod_unload modversions"

	coreBytes := buildTestCoreKO(vm+" ", "NVIDIA", []struct {
		name string
		crc  uint32
		gpl  bool
	}{
		{"nv_export_sym", 0x11223344, false},
		{"nv_gpl_sym", 0x55667788, true},
	}, []modImport{
		{"module_layout", 0xaabbccdd},
		{"printk", 0xdeadbeef},
	})
	corePath := filepath.Join(dir, "nvidia.ko")
	if err := os.WriteFile(corePath, coreBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	symvers := "0xaabbccdd\tmodule_layout\tvmlinux\tEXPORT_SYMBOL\n" +
		"0xdeadbeef\tprintk\tvmlinux\tEXPORT_SYMBOL\n" +
		"0x99887766\tdrm_helper\tdrm\tEXPORT_SYMBOL_GPL\n"
	symversPath := filepath.Join(dir, "Module.symvers")
	if err := os.WriteFile(symversPath, []byte(symvers), 0o644); err != nil {
		t.Fatal(err)
	}

	// Legacy __versions client module (passes)
	modPath := filepath.Join(dir, "nvidia-modeset.ko")
	modBytes := buildTestClientKO("nvidia_modeset", vm, "NVIDIA", "nvidia", []modImport{
		{"module_layout", 0xaabbccdd},
		{"nv_export_sym", 0x11223344},
		{"printk", 0xdeadbeef},
	}, false)
	if err := os.WriteFile(modPath, modBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	// Linux 7 extended version sections client module (GPL, depends on nvidia,drm) (passes)
	extPath := filepath.Join(dir, "nvidia-drm.ko")
	extBytes := buildTestClientKO("nvidia_drm", vm, "Dual MIT/GPL", "nvidia,drm", []modImport{
		{"module_layout", 0xaabbccdd},
		{"nv_export_sym", 0x11223344},
		{"nv_gpl_sym", 0x55667788},
		{"drm_helper", 0x99887766},
	}, true)
	if err := os.WriteFile(extPath, extBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	if err := ABICheck(corePath, []string{corePath, modPath, extPath}, symversPath, vm); err != nil {
		t.Fatalf("ABICheck valid set failed: %v", err)
	}
	// Release-only wantVermagic (as passed by driver.Prepare with targetKernel) must match full vermagic.
	if err := ABICheck(corePath, []string{corePath, modPath, extPath}, symversPath, "6.17.2-1-pve"); err != nil {
		t.Fatalf("ABICheck release-only wantVermagic failed: %v", err)
	}
	if err := ABICheck(corePath, []string{corePath, modPath, extPath}, symversPath, "7.0.14-16-pve"); err == nil || !strings.Contains(err.Error(), "failure=vermagic") {
		t.Fatalf("expected vermagic failure for wrong release-only kernel, got %v", err)
	}

	// Failure 1: vermagic mismatch
	if err := ABICheck(corePath, []string{modPath}, symversPath, "6.14.0-other SMP"); err == nil || !strings.Contains(err.Error(), "failure=vermagic") {
		t.Fatalf("expected vermagic failure, got %v", err)
	}

	// Failure 2: CRC mismatch
	badCRC := filepath.Join(dir, "bad-crc.ko")
	os.WriteFile(badCRC, buildTestClientKO("bad_crc", vm, "NVIDIA", "nvidia", []modImport{
		{"module_layout", 0xaabbccdd},
		{"nv_export_sym", 0x99999999},
	}, false), 0o644)
	if err := ABICheck(corePath, []string{badCRC}, symversPath, vm); err == nil || !strings.Contains(err.Error(), "failure=crc_mismatch") {
		t.Fatalf("expected crc_mismatch failure, got %v", err)
	}

	// Failure 3: GPL-only violation
	badGPL := filepath.Join(dir, "bad-gpl.ko")
	os.WriteFile(badGPL, buildTestClientKO("bad_gpl", vm, "NVIDIA", "nvidia,drm", []modImport{
		{"module_layout", 0xaabbccdd},
		{"drm_helper", 0x99887766},
	}, false), 0o644)
	if err := ABICheck(corePath, []string{badGPL}, symversPath, vm); err == nil || !strings.Contains(err.Error(), "failure=gpl_only") {
		t.Fatalf("expected gpl_only failure, got %v", err)
	}

	// Failure 4: missing depends=
	badDep := filepath.Join(dir, "bad-dep.ko")
	os.WriteFile(badDep, buildTestClientKO("bad_dep", vm, "NVIDIA", "", []modImport{
		{"module_layout", 0xaabbccdd},
		{"nv_export_sym", 0x11223344},
	}, false), 0o644)
	if err := ABICheck(corePath, []string{badDep}, symversPath, vm); err == nil || !strings.Contains(err.Error(), "failure=dependency") {
		t.Fatalf("expected dependency failure, got %v", err)
	}

	// Failure 5: missing module_layout
	badLayout := filepath.Join(dir, "bad-layout.ko")
	os.WriteFile(badLayout, buildTestClientKO("bad_layout", vm, "NVIDIA", "nvidia", []modImport{
		{"nv_export_sym", 0x11223344},
	}, false), 0o644)
	if err := ABICheck(corePath, []string{badLayout}, symversPath, vm); err == nil || !strings.Contains(err.Error(), "failure=missing_module_layout") {
		t.Fatalf("expected missing_module_layout failure, got %v", err)
	}
}

func buildNoModversionsCoreKO(vermagic, license string, exports []struct {
	name string
	gpl  bool
}, undefSyms []string) []byte {
	b := newRelBuilder()
	b.padText(0x80)
	b.addSection(".modinfo", elf.SHT_PROGBITS, elf.SHF_ALLOC, makeModInfo(
		"name=nvidia",
		"vermagic="+vermagic,
		"license="+license,
		"depends=",
	))

	for i, name := range undefSyms {
		symIdx := b.addUndef(name)
		b.addRelaText(uint64(i*8), elf.R_X86_64_PLT32, symIdx, -4)
	}

	var ksym, ksymGPL, symStrs []byte
	type krel struct {
		sec    string
		entry  int
		strOff uint64
	}
	var krels []krel
	var stdIdx, gplIdx int
	for _, ex := range exports {
		strOff := uint64(len(symStrs))
		symStrs = append(symStrs, ex.name...)
		symStrs = append(symStrs, 0)
		if ex.gpl {
			ksymGPL = append(ksymGPL, make([]byte, 12)...)
			krels = append(krels, krel{sec: "__ksymtab_gpl", entry: gplIdx, strOff: strOff})
			gplIdx++
		} else {
			ksym = append(ksym, make([]byte, 12)...)
			krels = append(krels, krel{sec: "__ksymtab", entry: stdIdx, strOff: strOff})
			stdIdx++
		}
	}
	if len(symStrs) > 0 {
		b.rodata = append(b.rodata, symStrs...)
		roSym := b.addSym(synthSym{name: "", typ: elf.STT_SECTION, bind: elf.STB_LOCAL, shndx: 0xff00})
		if len(ksym) > 0 {
			b.addSection("__ksymtab", elf.SHT_PROGBITS, elf.SHF_ALLOC, ksym)
		}
		if len(ksymGPL) > 0 {
			b.addSection("__ksymtab_gpl", elf.SHT_PROGBITS, elf.SHF_ALLOC, ksymGPL)
		}
		for _, kr := range krels {
			b.relas = append(b.relas, synthRela{
				targetSec: kr.sec,
				offset:    uint64(kr.entry*12 + 4),
				typ:       elf.R_X86_64_PC32,
				symIdx:    roSym,
				addend:    int64(kr.strOff),
			})
		}
	}
	return b.build()
}

func buildNoModversionsClientKO(name, vermagic, license, depends string, undefSyms []string) []byte {
	b := newRelBuilder()
	b.padText(0x80)
	b.addSection(".modinfo", elf.SHT_PROGBITS, elf.SHF_ALLOC, makeModInfo(
		"name="+name,
		"vermagic="+vermagic,
		"license="+license,
		"depends="+depends,
	))
	for i, s := range undefSyms {
		symIdx := b.addUndef(s)
		b.addRelaText(uint64(i*8), elf.R_X86_64_PLT32, symIdx, -4)
	}
	return b.build()
}

func TestABICheck_NoModversions(t *testing.T) {
	dir := t.TempDir()
	// Fedora 44 (!CONFIG_MODVERSIONS): vermagic has no "modversions" token,
	// no __kcrctab* and no __versions / __version_ext_* sections.
	vm := "7.3.6-200.fc44.x86_64 SMP preempt mod_unload"

	coreBytes := buildNoModversionsCoreKO(vm+" ", "NVIDIA", []struct {
		name string
		gpl  bool
	}{
		{"nv_export_sym", false},
		{"nv_gpl_sym", true},
	}, []string{"_printk", "dma_buf_export"})
	corePath := filepath.Join(dir, "nvidia.ko")
	if err := os.WriteFile(corePath, coreBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	// Module.symvers with 0x00000000 CRCs and a 5-column namespace entry.
	symvers := "0x00000000\t_printk\tvmlinux\tEXPORT_SYMBOL\n" +
		"0x00000000\tdma_buf_export\tvmlinux\tEXPORT_SYMBOL\tDMA_BUF\n" +
		"0x00000000\tdrm_helper\tdrm\tEXPORT_SYMBOL_GPL\n" +
		"0x00000000\tnv_export_sym\tnvidia\tEXPORT_SYMBOL\n"
	symversPath := filepath.Join(dir, "Module.symvers")
	if err := os.WriteFile(symversPath, []byte(symvers), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. Valid companion modules (including duplicate symbol relocations and a 0-import module).
	modesetPath := filepath.Join(dir, "nvidia-modeset.ko")
	if err := os.WriteFile(modesetPath, buildNoModversionsClientKO(
		"nvidia_modeset", vm, "NVIDIA", "nvidia",
		[]string{"nv_export_sym", "_printk", "nv_export_sym"},
	), 0o644); err != nil {
		t.Fatal(err)
	}
	drmPath := filepath.Join(dir, "nvidia-drm.ko")
	if err := os.WriteFile(drmPath, buildNoModversionsClientKO(
		"nvidia_drm", vm, "Dual MIT/GPL", "nvidia,drm",
		[]string{"nv_export_sym", "nv_gpl_sym", "drm_helper", "dma_buf_export"},
	), 0o644); err != nil {
		t.Fatal(err)
	}
	emptyImpPath := filepath.Join(dir, "nvidia-empty.ko")
	if err := os.WriteFile(emptyImpPath, buildNoModversionsClientKO(
		"nvidia_empty", vm, "NVIDIA", "", nil,
	), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := ABICheck(corePath, []string{corePath, modesetPath, drmPath, emptyImpPath}, symversPath, vm); err != nil {
		t.Fatalf("ABICheck valid !CONFIG_MODVERSIONS set failed: %v", err)
	}
	if err := ABICheck(corePath, []string{corePath, modesetPath, drmPath, emptyImpPath}, symversPath, "7.3.6-200.fc44.x86_64"); err != nil {
		t.Fatalf("ABICheck !CONFIG_MODVERSIONS release-only wantVermagic failed: %v", err)
	}

	// 2. Unresolved symbol failure.
	badUnres := filepath.Join(dir, "bad-unres.ko")
	if err := os.WriteFile(badUnres, buildNoModversionsClientKO(
		"bad_unres", vm, "NVIDIA", "nvidia",
		[]string{"nv_export_sym", "missing_kernel_symbol"},
	), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := ABICheck(corePath, []string{badUnres}, symversPath, vm); err == nil || !strings.Contains(err.Error(), "failure=unresolved") {
		t.Fatalf("expected unresolved failure, got %v", err)
	}

	// 3. GPL-only violation failure.
	badGPL := filepath.Join(dir, "bad-gpl.ko")
	if err := os.WriteFile(badGPL, buildNoModversionsClientKO(
		"bad_gpl", vm, "NVIDIA", "nvidia,drm",
		[]string{"drm_helper"},
	), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := ABICheck(corePath, []string{badGPL}, symversPath, vm); err == nil || !strings.Contains(err.Error(), "failure=gpl_only") {
		t.Fatalf("expected gpl_only failure, got %v", err)
	}

	// 4. Missing depends= failure.
	badDep := filepath.Join(dir, "bad-dep.ko")
	if err := os.WriteFile(badDep, buildNoModversionsClientKO(
		"bad_dep", vm, "NVIDIA", "",
		[]string{"nv_export_sym"},
	), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := ABICheck(corePath, []string{badDep}, symversPath, vm); err == nil || !strings.Contains(err.Error(), "failure=dependency") {
		t.Fatalf("expected dependency failure, got %v", err)
	}

	// 5. R_X86_64_NONE, STB_WEAK, and non-SHF_ALLOC relocations must be ignored.
	b := newRelBuilder()
	b.padText(0x80)
	b.addSection(".modinfo", elf.SHT_PROGBITS, elf.SHF_ALLOC, makeModInfo(
		"name=nvidia_filter",
		"vermagic="+vm,
		"license=NVIDIA",
		"depends=nvidia",
	))
	b.addSection(".debug_info", elf.SHT_PROGBITS, 0, make([]byte, 0x20)) // non-SHF_ALLOC
	okSym := b.addUndef("nv_export_sym")
	noneSym := b.addUndef("zeroed_reloc_symbol_not_in_symvers")
	weakSym := b.addSym(synthSym{name: "optional_weak_symbol", typ: elf.STT_NOTYPE, bind: elf.STB_WEAK, shndx: uint16(elf.SHN_UNDEF)})
	dbgSym := b.addUndef("debug_only_symbol_not_in_symvers")
	b.addRelaText(0x00, elf.R_X86_64_PLT32, okSym, -4)
	b.addRelaText(0x08, elf.R_X86_64_NONE, noneSym, 0)
	b.addRelaText(0x10, elf.R_X86_64_PLT32, weakSym, -4)
	b.relas = append(b.relas, synthRela{
		targetSec: ".debug_info",
		offset:    0x00,
		typ:       elf.R_X86_64_64,
		symIdx:    dbgSym,
		addend:    0,
	})
	filterPath := filepath.Join(dir, "nvidia-filter.ko")
	if err := os.WriteFile(filterPath, b.build(), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := ABICheck(corePath, []string{corePath, filterPath}, symversPath, vm); err != nil {
		t.Fatalf("expected R_X86_64_NONE / STB_WEAK / non-SHF_ALLOC relocations to be ignored, got %v", err)
	}

	// 6. Regression: vermagic WITH "modversions" + __ksymtab without __kcrctab MUST STILL FAIL.
	vmWithModver := "7.0.14-16-pve SMP preempt mod_unload modversions"
	badCorePath := filepath.Join(dir, "bad-modver-core.ko")
	badCoreBytes := buildNoModversionsCoreKO(vmWithModver, "NVIDIA", []struct {
		name string
		gpl  bool
	}{
		{"nv_export_sym", false},
	}, nil)
	if err := os.WriteFile(badCorePath, badCoreBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := ABICheck(badCorePath, []string{badCorePath}, symversPath, vmWithModver); err == nil || !strings.Contains(err.Error(), "__ksymtab present without __kcrctab") {
		t.Fatalf("expected __ksymtab without __kcrctab error when vermagic has modversions, got %v", err)
	}

	// 7. Regression: __kcrctab without __ksymtab MUST ALWAYS FAIL.
	bKcrc := newRelBuilder()
	bKcrc.padText(0x40)
	bKcrc.addSection(".modinfo", elf.SHT_PROGBITS, elf.SHF_ALLOC, makeModInfo(
		"name=nvidia",
		"vermagic="+vm,
		"license=NVIDIA",
		"depends=",
	))
	bKcrc.addSection("__kcrctab", elf.SHT_PROGBITS, elf.SHF_ALLOC, make([]byte, 4))
	badKcrcPath := filepath.Join(dir, "bad-kcrc-core.ko")
	if err := os.WriteFile(badKcrcPath, bKcrc.build(), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := ABICheck(badKcrcPath, []string{badKcrcPath}, symversPath, vm); err == nil || !strings.Contains(err.Error(), "__kcrctab present without __ksymtab") {
		t.Fatalf("expected __kcrctab without __ksymtab error, got %v", err)
	}

	// 8. Optional Module.symvers (e.g. Unraid make modules_prepare without CONFIG_MODVERSIONS):
	//    empty symversPath skips kernel-only unresolved symbols while still validating
	//    vermagic, license, and nvidia.ko / companion module exports & depends.
	if err := ABICheck(corePath, []string{corePath, modesetPath, drmPath}, "", "7.3.6-200.fc44.x86_64"); err != nil {
		t.Fatalf("ABICheck with empty symversPath failed on valid modules: %v", err)
	}
	if err := ABICheck(corePath, []string{corePath, modesetPath}, "", "6.12.24-Unraid"); err == nil || !strings.Contains(err.Error(), "failure=vermagic") {
		t.Fatalf("ABICheck with empty symversPath must still reject vermagic mismatch, got %v", err)
	}
	if err := ABICheck(corePath, []string{badDep}, "", vm); err == nil || !strings.Contains(err.Error(), "failure=dependency") {
		t.Fatalf("ABICheck with empty symversPath must still check nvidia.ko export depends, got %v", err)
	}
}

// ------------------------------------------------------------ RunCLI Tests

func TestRunCLI(t *testing.T) {
	dir := t.TempDir()
	run := func(args ...string) (int, string, string) {
		var out, errBuf bytes.Buffer
		rc := RunCLI(args, &out, &errBuf)
		return rc, out.String(), errBuf.String()
	}

	// --help, --version, usage error
	if rc, out, _ := run("--help"); rc != 0 || !strings.Contains(out, "Usage:") {
		t.Fatalf("--help failed: rc=%d out=%q", rc, out)
	}
	if rc, out, _ := run("--version"); rc != 0 || !strings.Contains(out, "geforce-sriov-patch") {
		t.Fatalf("--version failed: rc=%d out=%q", rc, out)
	}
	if rc, _, _ := run("bogus-cmd"); rc != 2 {
		t.Fatalf("expected rc=2 for bogus command, got %d", rc)
	}

	// scheduler inspect / apply / double-apply refusal / existing-output refusal / revert
	stockObj := buildFullSyntheticObject(620)
	inPath := filepath.Join(dir, "nv-kernel.o")
	schedOut := filepath.Join(dir, "nv-kernel.sched")
	revOut := filepath.Join(dir, "nv-kernel.rev")
	os.WriteFile(inPath, stockObj, 0o644)

	if rc, out, errStr := run("inspect", inPath); rc != 0 || !strings.Contains(out, "revision=scheduler\npatched=0\n") {
		t.Fatalf("inspect failed: rc=%d out=%q err=%q", rc, out, errStr)
	}
	if rc, out, errStr := run("apply", inPath, schedOut); rc != 0 || !strings.Contains(out, "patched=1\n") {
		t.Fatalf("apply failed: rc=%d out=%q err=%q", rc, out, errStr)
	}
	// Refuses to overwrite existing output
	if rc, _, errStr := run("apply", inPath, schedOut); rc != 1 || !strings.Contains(errStr, "already exists") {
		t.Fatalf("expected rc=1 already exists, got rc=%d err=%q", rc, errStr)
	}
	// Refuses double apply
	if rc, _, errStr := run("apply", schedOut, filepath.Join(dir, "again")); rc != 3 || !strings.Contains(errStr, "already patched") {
		t.Fatalf("expected rc=3 already patched, got rc=%d err=%q", rc, errStr)
	}
	// Revert
	if rc, out, errStr := run("revert", schedOut, inPath, revOut); rc != 0 || !strings.Contains(out, "patched=0\n") {
		t.Fatalf("revert failed: rc=%d out=%q err=%q", rc, out, errStr)
	}

	// ada list, ada inspect/apply chain & named rows (ada-slot, display-idx39, plugin-gr-caps)
	if rc, out, _ := run("ada", "list"); rc != 0 || !strings.Contains(out, "module-gate:") || !strings.Contains(out, "config-accept:") || strings.Contains(out, "type-group-seed:") || strings.Contains(out, "blackwell-vf-count-") {
		t.Fatalf("ada list failed: rc=%d out=%q", rc, out)
	}
	if rc, out, errStr := run("ada", "inspect", inPath); rc != 0 || !strings.Contains(out, "revision=module-gate\npatched=0\n") {
		t.Fatalf("ada inspect chain failed: rc=%d out=%q err=%q", rc, out, errStr)
	}
	// Walk the full 3-step ada chain: module-gate -> vf-count -> ada-placement -> already at output state
	step1 := filepath.Join(dir, "chain.1")
	step2 := filepath.Join(dir, "chain.2")
	step3 := filepath.Join(dir, "chain.3")
	if rc, out, errStr := run("ada", "apply", inPath, step1); rc != 0 || !strings.Contains(out, "revision=module-gate\npatched=1\n") {
		t.Fatalf("chain step 1 failed: rc=%d out=%q err=%q", rc, out, errStr)
	}
	if rc, out, errStr := run("ada", "apply", step1, step2); rc != 0 || !strings.Contains(out, "revision=vf-count\npatched=1\n") {
		t.Fatalf("chain step 2 failed: rc=%d out=%q err=%q", rc, out, errStr)
	}
	if rc, out, errStr := run("ada", "apply", step2, step3); rc != 0 || !strings.Contains(out, "revision=ada-placement\npatched=1\n") {
		t.Fatalf("chain step 3 failed: rc=%d out=%q err=%q", rc, out, errStr)
	}
	if rc, _, errStr := run("ada", "apply", step3, filepath.Join(dir, "chain.4")); rc != 3 || !strings.Contains(errStr, "already at output state") {
		t.Fatalf("chain step 4 expected already-at-output-state: rc=%d err=%q", rc, errStr)
	}
	if rc, out, errStr := run("ada", "inspect", step3); rc != 0 || !strings.Contains(out, "revision=ada-placement\npatched=1\n") {
		t.Fatalf("chain inspect end failed: rc=%d out=%q err=%q", rc, out, errStr)
	}
	// Retired blackwell-vf-count-1 and type-group-seed rows must be rejected cleanly.
	for _, retired := range []string{"blackwell-vf-count-1", "type-group-seed"} {
		if rc, _, errStr := run("ada", "inspect", inPath, "--row", retired); rc != 3 || !strings.Contains(errStr, "no revision named") {
			t.Fatalf("expected retired %s refusal, got rc=%d err=%q", retired, rc, errStr)
		}
	}
	slotOut := filepath.Join(dir, "nv-kernel.slot")
	if rc, out, errStr := run("ada", "apply", inPath, slotOut, "--row", "ada-slot"); rc != 0 || !strings.Contains(out, "revision=ada-slot\npatched=1\n") {
		t.Fatalf("ada apply ada-slot failed: rc=%d out=%q err=%q", rc, out, errStr)
	}
	idxOut := filepath.Join(dir, "nv-kernel.idx39")
	if rc, out, errStr := run("ada", "apply", inPath, idxOut, "--row", "display-idx39"); rc != 0 || !strings.Contains(out, "revision=display-idx39\npatched=1\n") {
		t.Fatalf("ada apply display-idx39 failed: rc=%d out=%q err=%q", rc, out, errStr)
	}

	// plugin-gr-caps via CLI
	plugIn := filepath.Join(dir, "libnvidia-vgpu.so")
	plugOut := filepath.Join(dir, "libnvidia-vgpu.so.patched")
	os.WriteFile(plugIn, buildGrCapsImage("origin", 0x2800), 0o644)
	if rc, out, errStr := run("ada", "inspect", plugIn, "--row", "plugin-gr-caps"); rc != 0 || !strings.Contains(out, "revision=plugin-gr-caps\npatched=0\n") {
		t.Fatalf("ada inspect grcaps failed: rc=%d out=%q err=%q", rc, out, errStr)
	}
	if rc, out, errStr := run("ada", "apply", plugIn, plugOut, "--row", "plugin-gr-caps"); rc != 0 || !strings.Contains(out, "patched=1\n") {
		t.Fatalf("ada apply grcaps failed: rc=%d out=%q err=%q", rc, out, errStr)
	}
	if rc, _, errStr := run("ada", "apply", plugOut, plugOut+".2", "--row", "plugin-gr-caps"); rc != 3 || !strings.Contains(errStr, "already at output state") {
		t.Fatalf("ada apply grcaps twice: rc=%d err=%q", rc, errStr)
	}

	// abi-check --vermagic-only via CLI
	vm := "6.17.2-1-pve SMP"
	koPath := filepath.Join(dir, "core.ko")
	os.WriteFile(koPath, buildTestCoreKO(vm, "NVIDIA", nil, nil), 0o644)
	if rc, out, errStr := run("abi-check", "--core", koPath, "--module", koPath, "--vermagic", vm, "--vermagic-only"); rc != 0 || !strings.Contains(out, "vermagic=ok") {
		t.Fatalf("abi-check --vermagic-only failed: rc=%d out=%q err=%q", rc, out, errStr)
	}
}
