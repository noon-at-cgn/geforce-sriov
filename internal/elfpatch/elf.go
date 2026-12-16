// SPDX-License-Identifier: MIT

// Package elfpatch provides pure-Go binary ELF locators, patchers, .text
// verification, and kernel module ABI checking for NVIDIA host driver objects
// and plugins.
package elfpatch

import (
	"bytes"
	"debug/elf"
	"encoding/binary"
	"errors"
	"fmt"
	"sort"
)

// PatchPlan selects which optional host nv-kernel.o_binary patch rows to apply.
// Baseline rows (scheduler, module-gate, ada-placement, ada-slot,
// type-table-accept, plus config-accept on R620+) are always applied.
type PatchPlan struct {
	Major               int    // 580 or 620
	NeedVFCount         bool   // legacy vf-count (=4); skipped when VFCountCfg is true
	VFCountCfg          bool   // 1-byte vf-count-cfg in kbifCacheVFInfo_TU102 (dynamic vtable slot shift)
	KeepBootDisplay     bool   // display-idx39; true whenever host display is enabled (regardless of boot GPU generation)
	LiveMigration       bool   // 2-byte vgpu-live-migration in vgpuMgrCheckPgpuMigrationSupport
	DCUnlocks           bool   // bare-metal unrestricted surgical levers: dc-info-tesla, dc-bw-atomics, dc-bw-cto (R580.178.04+/R620+), dc-brand-quadro, dc-gr-ws-caps
	BlackwellMIG        bool   // Blackwell-only (GB202..GB207) Universal MIG: mig-gpu-prop, mig-validate, mig-skyline, plus mig-gb206-table, mig-ugpu-mask, mig-swizzid-skip, mig-smc-devid, mig-gi-create, mig-gi-delete, mig-vf-gi-fallback, and mig-rollback-status on R620+
	HetShortfall        bool   // 6-byte het-shortfall suppressor in kvgpumgrSetSupportedPlacementIds (exact-GiB mixed-size mode)
	SkipBinaryScheduler bool   // omit binary "scheduler" row when cprm-nostall-nvc.patch (OpenCScheduler) replaces it
	P2P                 string // "", "off", "on", or "cross" (default "off")
}

// PatchSite describes a located byte range within an ELF object or shared library.
type PatchSite struct {
	Name        string
	FileOffset  uint64
	TextOffset  uint64
	Width       int
	Function    string
	Patched     bool
	OldBytes    []byte
	NewBytes    []byte
	RelaOffset  uint64   // non-zero for single relocation zeroing to R_X86_64_NONE (display-idx39, mig-gi-create, mig-gi-delete)
	RelaOffsets []uint64 // non-empty for multi-relocation zeroing to R_X86_64_NONE (mig-vf-gi-fallback)

	// Unexported metadata used internally by PatchObject, CompareText, and RunCLI.
	funcOffset         uint64
	hasFuncOffset      bool
	site2              uint64
	site2TextOffset    uint64
	site2Func          string
	site2FuncOffset    uint64
	site2HasFuncOffset bool
	site2OldBytes      []byte
	zeroRelaFull       bool // zero r_info (sym=0, R_X86_64_NONE) and r_addend=0 so objtool ignores rewritten jmp/call sites
	extraSites         []PatchSite
}

// hasRelas reports whether s carries one or more Elf64_Rela offsets to zero.
func (s *PatchSite) hasRelas() bool {
	return s.RelaOffset != 0 || len(s.RelaOffsets) > 0
}

// allRelaOffsets returns every distinct non-zero Elf64_Rela file offset on s.
func (s *PatchSite) allRelaOffsets() []uint64 {
	if !s.hasRelas() {
		return nil
	}
	out := make([]uint64, 0, len(s.RelaOffsets)+1)
	if s.RelaOffset != 0 {
		out = append(out, s.RelaOffset)
	}
	for _, off := range s.RelaOffsets {
		if off != 0 && off != s.RelaOffset {
			out = append(out, off)
		}
	}
	return out
}

// PatchResult holds the patched object bytes, every modified site, and a
// deterministic digest over the applied patchset.
type PatchResult struct {
	Data         []byte
	Sites        []PatchSite
	PatchsetHash string // deterministic sha256 over plan + site names/widths/bytes
}

var (
	errNotFound   = errors.New("not found")
	errWrongInput = errors.New("wrong ELF container type")
)

type elfSection struct {
	name    string
	typ     elf.SectionType
	flags   elf.SectionFlag
	addr    uint64
	offset  uint64
	size    uint64
	link    uint32
	info    uint32
	entsize uint64
}

type objSym struct {
	index   uint32
	name    string
	typ     elf.SymType
	bind    elf.SymBind
	stShndx uint16
	shndx   uint32
	value   uint64
	size    uint64
}

type objRela struct {
	sectionIdx int
	entryIdx   uint64
	fileOffset uint64
	offset     uint64
	typ        elf.R_X86_64
	sym        uint32
	addend     int64
	symType    elf.SymType
	symName    string
}

// relocObj is a validated read-only view of an ELF64 little-endian x86_64 ET_REL object.
type relocObj struct {
	data             []byte
	sections         []elfSection
	symtabIdx        int
	symstrIdx        int
	symshndxIdx      int
	syms             []objSym // 1-based: syms[0] is SHN_UNDEF null entry
	textIdx          int
	textOff          uint64
	text             []byte
	rodataIdx        int
	rodata           []byte
	rodataRelasByOff []objRela
	textFuncs        []objSym
	textRelas        []objRela
	textRelasByOff   []objRela
}

func inBounds(total uint64, off, length uint64) bool {
	return off <= total && length <= total-off
}

func readCString(table []byte, off uint64) (string, bool) {
	if off >= uint64(len(table)) {
		return "", false
	}
	sub := table[off:]
	end := bytes.IndexByte(sub, 0)
	if end < 0 {
		return "", false
	}
	return string(sub[:end]), true
}

// openELFRel parses and strictly validates an ELF64 LE x86_64 ET_REL object
// directly over data without copying section bodies.
func openELFRel(data []byte) (*relocObj, error) {
	const (
		ehdrSize = 64
		shdrSize = 64
		symSize  = 24
		relaSize = 24
	)
	total := uint64(len(data))
	if total < ehdrSize {
		return nil, fmt.Errorf("file is %d bytes, shorter than an ELF64 header", len(data))
	}
	if !bytes.Equal(data[0:4], []byte{0x7f, 'E', 'L', 'F'}) {
		return nil, fmt.Errorf("not an ELF file")
	}
	if elf.Class(data[elf.EI_CLASS]) != elf.ELFCLASS64 {
		return nil, fmt.Errorf("not ELF64")
	}
	if elf.Data(data[elf.EI_DATA]) != elf.ELFDATA2LSB {
		return nil, fmt.Errorf("not little-endian ELF")
	}
	le := binary.LittleEndian
	eType := elf.Type(le.Uint16(data[16:18]))
	eMachine := elf.Machine(le.Uint16(data[18:20]))
	eVersion := elf.Version(le.Uint32(data[20:24]))
	if elf.Version(data[elf.EI_VERSION]) != elf.EV_CURRENT || eVersion != elf.EV_CURRENT {
		return nil, fmt.Errorf("unsupported ELF version")
	}
	if eType != elf.ET_REL {
		return nil, fmt.Errorf("not a relocatable object (e_type %d)", eType)
	}
	if eMachine != elf.EM_X86_64 {
		return nil, fmt.Errorf("not x86_64 (e_machine %d)", eMachine)
	}
	eShoff := le.Uint64(data[40:48])
	eEhsize := le.Uint16(data[52:54])
	eShentsize := le.Uint16(data[58:60])
	eShnum := uint64(le.Uint16(data[60:62]))
	eShstrndx := uint64(le.Uint16(data[62:64]))

	if eEhsize != ehdrSize || eShentsize != shdrSize {
		return nil, fmt.Errorf("unexpected ELF header or section header entry size")
	}
	if eShoff == 0 || !inBounds(total, eShoff, shdrSize) {
		return nil, fmt.Errorf("section header table offset 0x%x out of range", eShoff)
	}

	// Validate using debug/elf as well, and read section 0 for gABI extended numbering.
	if _, err := elf.NewFile(bytes.NewReader(data)); err != nil {
		return nil, fmt.Errorf("invalid ELF: %w", err)
	}

	sh0Size := le.Uint64(data[eShoff+32 : eShoff+40])
	sh0Link := uint64(le.Uint32(data[eShoff+40 : eShoff+44]))

	shnum := eShnum
	if shnum == 0 {
		shnum = sh0Size
		if shnum > (total-eShoff)/shdrSize {
			return nil, fmt.Errorf("extended section count 0x%x exceeds file", sh0Size)
		}
	}
	if shnum < 2 {
		return nil, fmt.Errorf("object has no sections")
	}
	if shnum > (total-eShoff)/shdrSize {
		return nil, fmt.Errorf("section header table (%d entries) truncated", shnum)
	}

	var shstrndx uint64
	switch {
	case eShstrndx == uint64(elf.SHN_XINDEX):
		shstrndx = sh0Link
	case eShstrndx == uint64(elf.SHN_UNDEF) || eShstrndx >= uint64(elf.SHN_LORESERVE):
		return nil, fmt.Errorf("object has no section name string table")
	default:
		shstrndx = eShstrndx
	}
	if shstrndx == 0 || shstrndx >= shnum {
		return nil, fmt.Errorf("section name string table index %d out of range", shstrndx)
	}

	obj := &relocObj{
		data:      data,
		sections:  make([]elfSection, shnum),
		textIdx:   -1,
		rodataIdx: -1,
	}

	nameOffs := make([]uint32, shnum)
	for i := uint64(0); i < shnum; i++ {
		base := eShoff + i*shdrSize
		sh := elfSection{
			typ:     elf.SectionType(le.Uint32(data[base+4 : base+8])),
			flags:   elf.SectionFlag(le.Uint64(data[base+8 : base+16])),
			addr:    le.Uint64(data[base+16 : base+24]),
			offset:  le.Uint64(data[base+24 : base+32]),
			size:    le.Uint64(data[base+32 : base+40]),
			link:    le.Uint32(data[base+40 : base+44]),
			info:    le.Uint32(data[base+44 : base+48]),
			entsize: le.Uint64(data[base+56 : base+64]),
		}
		nameOffs[i] = le.Uint32(data[base : base+4])
		obj.sections[i] = sh

		if i == 0 {
			if sh.typ != elf.SHT_NULL {
				return nil, fmt.Errorf("section 0 is not SHT_NULL")
			}
			continue
		}
		if sh.typ != elf.SHT_NOBITS && sh.typ != elf.SHT_NULL && !inBounds(total, sh.offset, sh.size) {
			return nil, fmt.Errorf("section %d data [0x%x, +0x%x) exceeds file size 0x%x", i, sh.offset, sh.size, total)
		}
		if uint64(sh.link) >= shnum {
			return nil, fmt.Errorf("section %d sh_link %d out of range", i, sh.link)
		}
		if sh.typ == elf.SHT_REL {
			return nil, fmt.Errorf("section %d is SHT_REL; x86_64 objects use SHT_RELA only", i)
		}
		if sh.typ == elf.SHT_SYMTAB {
			if obj.symtabIdx != 0 {
				return nil, fmt.Errorf("more than one SHT_SYMTAB (sections %d and %d)", obj.symtabIdx, i)
			}
			if sh.entsize != symSize || sh.size == 0 || sh.size%symSize != 0 {
				return nil, fmt.Errorf("symbol table section %d has bad entsize/size", i)
			}
			nsyms := sh.size / symSize
			if uint64(sh.info) > nsyms {
				return nil, fmt.Errorf("symbol table sh_info %d exceeds %d entries", sh.info, nsyms)
			}
			obj.symtabIdx = int(i)
			obj.symstrIdx = int(sh.link)
		}
	}

	checkStrtab := func(idx int) ([]byte, error) {
		sh := obj.sections[idx]
		if sh.typ != elf.SHT_STRTAB {
			return nil, fmt.Errorf("section %d is not a string table", idx)
		}
		if sh.size == 0 || data[sh.offset+sh.size-1] != 0 {
			return nil, fmt.Errorf("string table section %d is empty or not NUL-terminated", idx)
		}
		return data[sh.offset : sh.offset+sh.size], nil
	}

	shstrtab, err := checkStrtab(int(shstrndx))
	if err != nil {
		return nil, err
	}
	for i := uint64(1); i < shnum; i++ {
		name, ok := readCString(shstrtab, uint64(nameOffs[i]))
		if !ok {
			return nil, fmt.Errorf("section %d name offset out of range", i)
		}
		obj.sections[i].name = name
	}

	var symstr []byte
	if obj.symtabIdx != 0 {
		if obj.symstrIdx == 0 {
			return nil, fmt.Errorf("symbol table %d links to invalid string table 0", obj.symtabIdx)
		}
		symstr, err = checkStrtab(obj.symstrIdx)
		if err != nil {
			return nil, fmt.Errorf("symbol table %d links to invalid string table %d: %w", obj.symtabIdx, obj.symstrIdx, err)
		}
	}

	nsyms := uint64(0)
	if obj.symtabIdx != 0 {
		nsyms = obj.sections[obj.symtabIdx].size / symSize
	}

	for i := uint64(1); i < shnum; i++ {
		sh := obj.sections[i]
		switch sh.typ {
		case elf.SHT_RELA:
			if obj.symtabIdx == 0 || int(sh.link) != obj.symtabIdx {
				return nil, fmt.Errorf("relocation section %d sh_link %d is not the symbol table", i, sh.link)
			}
			if sh.entsize != relaSize || sh.size%relaSize != 0 {
				return nil, fmt.Errorf("relocation section %d has bad entsize/size", i)
			}
			if sh.info == 0 || uint64(sh.info) >= shnum {
				return nil, fmt.Errorf("relocation section %d targets bad section %d", i, sh.info)
			}
		case elf.SHT_SYMTAB_SHNDX:
			if obj.symtabIdx == 0 || int(sh.link) != obj.symtabIdx {
				return nil, fmt.Errorf("SHT_SYMTAB_SHNDX section %d does not link the symbol table", i)
			}
			if obj.symshndxIdx != 0 {
				return nil, fmt.Errorf("more than one SHT_SYMTAB_SHNDX section")
			}
			if sh.entsize != 4 || sh.size != nsyms*4 {
				return nil, fmt.Errorf("SHT_SYMTAB_SHNDX section %d size does not match symbols", i)
			}
			obj.symshndxIdx = int(i)
		}
	}

	// Parse symbols if symtab is present.
	if obj.symtabIdx != 0 {
		symSec := obj.sections[obj.symtabIdx]
		symRaw := data[symSec.offset : symSec.offset+symSec.size]
		var xshRaw []byte
		if obj.symshndxIdx != 0 {
			xsh := obj.sections[obj.symshndxIdx]
			xshRaw = data[xsh.offset : xsh.offset+xsh.size]
		}
		obj.syms = make([]objSym, nsyms)
		for i := uint64(1); i < nsyms; i++ {
			off := i * symSize
			stName := le.Uint32(symRaw[off : off+4])
			stInfo := symRaw[off+4]
			stShndx := le.Uint16(symRaw[off+6 : off+8])
			stValue := le.Uint64(symRaw[off+8 : off+16])
			stSize := le.Uint64(symRaw[off+16 : off+24])

			name, ok := readCString(symstr, uint64(stName))
			if !ok {
				return nil, fmt.Errorf("symbol %d name offset out of range", i)
			}
			var resolved uint32
			switch {
			case elf.SectionIndex(stShndx) == elf.SHN_XINDEX:
				if xshRaw == nil {
					return nil, fmt.Errorf("symbol %d uses SHN_XINDEX without SHT_SYMTAB_SHNDX", i)
				}
				x := le.Uint32(xshRaw[i*4 : i*4+4])
				if x == 0 || uint64(x) >= shnum {
					return nil, fmt.Errorf("symbol %d extended section index %d out of range", i, x)
				}
				resolved = x
			case elf.SectionIndex(stShndx) != elf.SHN_UNDEF && elf.SectionIndex(stShndx) < elf.SHN_LORESERVE:
				if uint64(stShndx) >= shnum {
					return nil, fmt.Errorf("symbol %d section index %d out of range", i, stShndx)
				}
				resolved = uint32(stShndx)
			case elf.SectionIndex(stShndx) != elf.SHN_UNDEF && elf.SectionIndex(stShndx) != elf.SHN_ABS && elf.SectionIndex(stShndx) != elf.SHN_COMMON:
				return nil, fmt.Errorf("symbol %d has unsupported reserved section index 0x%x", i, stShndx)
			}

			obj.syms[i] = objSym{
				index:   uint32(i),
				name:    name,
				typ:     elf.ST_TYPE(stInfo),
				bind:    elf.ST_BIND(stInfo),
				stShndx: stShndx,
				shndx:   resolved,
				value:   stValue,
				size:    stSize,
			}
		}
	}

	return obj, nil
}

// openTextObj opens an ET_REL object and loads its .text section, function
// index, and .rela.text relocations. When requireAdaSections is true, .text
// must be >= 0x20 bytes, .symtab must exist, and a .rela.text section must exist.
func openTextObj(data []byte, requireAdaSections bool) (*relocObj, error) {
	obj, err := openELFRel(data)
	if err != nil {
		return nil, err
	}
	textIdx, textSh, err := obj.sectionByName(".text")
	if err != nil {
		if requireAdaSections {
			return nil, fmt.Errorf("text: .text section missing or not executable")
		}
		return nil, err
	}
	if textSh.typ != elf.SHT_PROGBITS || textSh.flags&elf.SHF_EXECINSTR == 0 {
		if requireAdaSections {
			return nil, fmt.Errorf("text: .text section missing or not executable")
		}
		return nil, fmt.Errorf(".text is not executable file-backed code")
	}
	if requireAdaSections && textSh.size < 0x20 {
		return nil, fmt.Errorf("text: .text section missing or not executable")
	}
	if requireAdaSections {
		if obj.symtabIdx == 0 {
			return nil, fmt.Errorf("symtab: .symtab/.strtab missing; the locator needs symbol and relocation names")
		}
		if _, _, err := obj.sectionByName(".rela.text"); err != nil {
			return nil, fmt.Errorf("relocations: .rela.text missing or empty; instruction relocations are required")
		}
	}

	obj.textIdx = textIdx
	obj.textOff = textSh.offset
	obj.text = data[textSh.offset : textSh.offset+textSh.size]

	if roIdx, roSh, err := obj.sectionByName(".rodata"); err == nil && roSh.typ == elf.SHT_PROGBITS {
		obj.rodataIdx = roIdx
		obj.rodata = data[roSh.offset : roSh.offset+roSh.size]
		roRelas, err := obj.relasForSection(roIdx)
		if err != nil {
			return nil, err
		}
		sort.Slice(roRelas, func(i, j int) bool {
			if roRelas[i].offset != roRelas[j].offset {
				return roRelas[i].offset < roRelas[j].offset
			}
			return roRelas[i].fileOffset < roRelas[j].fileOffset
		})
		obj.rodataRelasByOff = roRelas
	}

	for i := 1; i < len(obj.syms); i++ {
		s := obj.syms[i]
		if s.typ == elf.STT_FUNC && int(s.shndx) == textIdx && s.size > 0 &&
			inBounds(uint64(len(obj.text)), s.value, s.size) {
			obj.textFuncs = append(obj.textFuncs, s)
		}
	}

	relas, err := obj.relasForSection(textIdx)
	if err != nil {
		return nil, err
	}
	obj.textRelas = relas
	obj.textRelasByOff = make([]objRela, len(relas))
	copy(obj.textRelasByOff, relas)
	sort.Slice(obj.textRelasByOff, func(i, j int) bool {
		if obj.textRelasByOff[i].offset != obj.textRelasByOff[j].offset {
			return obj.textRelasByOff[i].offset < obj.textRelasByOff[j].offset
		}
		return obj.textRelasByOff[i].fileOffset < obj.textRelasByOff[j].fileOffset
	})
	return obj, nil
}

func (o *relocObj) sectionByName(name string) (int, elfSection, error) {
	found := -1
	for i := 1; i < len(o.sections); i++ {
		if o.sections[i].name != name {
			continue
		}
		if found >= 0 {
			return -1, elfSection{}, fmt.Errorf("section %s appears more than once (%d and %d)", name, found, i)
		}
		found = i
	}
	if found < 0 {
		return -1, elfSection{}, fmt.Errorf("no section named %s: %w", name, errNotFound)
	}
	return found, o.sections[found], nil
}

func (o *relocObj) sectionData(idx int) ([]byte, error) {
	if idx <= 0 || idx >= len(o.sections) {
		return nil, fmt.Errorf("section index %d out of range", idx)
	}
	sh := o.sections[idx]
	if sh.typ == elf.SHT_NULL || sh.typ == elf.SHT_NOBITS {
		return nil, fmt.Errorf("section %d has no file-backed contents", idx)
	}
	return o.data[sh.offset : sh.offset+sh.size], nil
}

func (o *relocObj) relasForSection(targetIdx int) ([]objRela, error) {
	const relaSize = 24
	if targetIdx <= 0 || targetIdx >= len(o.sections) {
		return nil, fmt.Errorf("relocation target section %d out of range", targetIdx)
	}
	target := o.sections[targetIdx]
	le := binary.LittleEndian

	var out []objRela
	for secIdx := 1; secIdx < len(o.sections); secIdx++ {
		sh := o.sections[secIdx]
		if sh.typ != elf.SHT_RELA || int(sh.info) != targetIdx {
			continue
		}
		count := sh.size / relaSize
		raw := o.data[sh.offset : sh.offset+sh.size]
		for j := uint64(0); j < count; j++ {
			off := j * relaSize
			rOff := le.Uint64(raw[off : off+8])
			rInfo := le.Uint64(raw[off+8 : off+16])
			rAddend := int64(le.Uint64(raw[off+16 : off+24]))
			if rOff >= target.size {
				return nil, fmt.Errorf("relocation %d in section %d offset 0x%x outside target", j, secIdx, rOff)
			}
			symIdx := elf.R_SYM64(rInfo)
			r := objRela{
				sectionIdx: secIdx,
				entryIdx:   j,
				fileOffset: sh.offset + off,
				offset:     rOff,
				typ:        elf.R_X86_64(elf.R_TYPE64(rInfo)),
				sym:        symIdx,
				addend:     rAddend,
			}
			if symIdx == 0 {
				r.symType = elf.STT_NOTYPE
				r.symName = ""
			} else {
				if int(symIdx) >= len(o.syms) {
					return nil, fmt.Errorf("symbol index %d out of range", symIdx)
				}
				s := o.syms[symIdx]
				r.symType = s.typ
				r.symName = s.name
				if s.typ == elf.STT_SECTION {
					if s.shndx == 0 || int(s.shndx) >= len(o.sections) {
						return nil, fmt.Errorf("section symbol %d has no section", symIdx)
					}
					r.symName = o.sections[s.shndx].name
				}
			}
			out = append(out, r)
		}
	}
	return out, nil
}

// symbolBytes returns the raw bytes of a defined non-zero-sized symbol.
func (o *relocObj) symbolBytes(s objSym) ([]byte, uint64, error) {
	if s.shndx == 0 || int(s.shndx) >= len(o.sections) {
		return nil, 0, fmt.Errorf("symbol %s is not defined in a section", s.name)
	}
	sh := o.sections[s.shndx]
	if sh.typ == elf.SHT_NOBITS || sh.typ == elf.SHT_NULL {
		return nil, 0, fmt.Errorf("symbol %s lives in a section without file contents", s.name)
	}
	if s.size == 0 {
		return nil, 0, fmt.Errorf("symbol %s has zero size", s.name)
	}
	if !inBounds(sh.size, s.value, s.size) {
		return nil, 0, fmt.Errorf("symbol %s [0x%x, +0x%x) exceeds its section (0x%x bytes)", s.name, s.value, s.size, sh.size)
	}
	fileOff := sh.offset + s.value
	return o.data[fileOff : fileOff+s.size], fileOff, nil
}

// functionAt returns the innermost sized STT_FUNC symbol in .text containing off.
// Ties in start address keep the first symbol in symtab order (matching elf_reader.c).
func (o *relocObj) functionAt(off uint64) (objSym, bool) {
	var best objSym
	found := false
	for _, s := range o.textFuncs {
		if s.value <= off && off < s.value+s.size {
			if !found || s.value > best.value {
				best = s
				found = true
			}
		}
	}
	return best, found
}

// findNamedFunc locates the first STT_FUNC symbol in .text with the given name.
func (o *relocObj) findNamedFunc(name string) (objSym, bool) {
	for i := 1; i < len(o.syms); i++ {
		s := o.syms[i]
		if s.typ == elf.STT_FUNC && int(s.shndx) == o.textIdx && s.name == name &&
			inBounds(uint64(len(o.text)), s.value, s.size) {
			return s, true
		}
	}
	return objSym{}, false
}

// relocAt returns the unique relocation in .rela.text at exact offset at.
func (o *relocObj) relocAt(at uint64) (objRela, error) {
	idx := sort.Search(len(o.textRelasByOff), func(i int) bool {
		return o.textRelasByOff[i].offset >= at
	})
	var found objRela
	count := 0
	for i := idx; i < len(o.textRelasByOff) && o.textRelasByOff[i].offset == at; i++ {
		found = o.textRelasByOff[i]
		count++
	}
	if count != 1 {
		return objRela{}, fmt.Errorf("missing or ambiguous instruction relocation")
	}
	return found, nil
}

// hasPC32RelocAt reports whether .rela.text has an R_X86_64_PC32 or R_X86_64_PLT32 relocation at at.
func (o *relocObj) hasPC32RelocAt(at uint64) bool {
	idx := sort.Search(len(o.textRelasByOff), func(i int) bool {
		return o.textRelasByOff[i].offset >= at
	})
	for i := idx; i < len(o.textRelasByOff) && o.textRelasByOff[i].offset == at; i++ {
		if o.textRelasByOff[i].typ == elf.R_X86_64_PC32 || o.textRelasByOff[i].typ == elf.R_X86_64_PLT32 {
			return true
		}
	}
	return false
}

// rodataRelaAt returns the unique relocation in .rela.rodata at exact offset at.
func (o *relocObj) rodataRelaAt(at uint64) (objRela, bool) {
	idx := sort.Search(len(o.rodataRelasByOff), func(i int) bool {
		return o.rodataRelasByOff[i].offset >= at
	})
	var found objRela
	count := 0
	for i := idx; i < len(o.rodataRelasByOff) && o.rodataRelasByOff[i].offset == at; i++ {
		found = o.rodataRelasByOff[i]
		count++
	}
	if count != 1 {
		return objRela{}, false
	}
	return found, true
}

// resolveBranchTarget resolves a rel32 call/jmp target at insnOff+opOff via
// .rela.text (handling both STT_FUNC and STT_SECTION targets) or direct
// intra-section displacement.
func (o *relocObj) resolveBranchTarget(insnOff uint64, opOff, insnLen int) (uint64, bool) {
	if insnOff+uint64(insnLen) > uint64(len(o.text)) || opOff < 0 || opOff+4 > insnLen {
		return 0, false
	}
	relOff := insnOff + uint64(opOff)
	if rel, err := o.relocAt(relOff); err == nil {
		if rel.sym == 0 || int(rel.sym) >= len(o.syms) {
			return 0, false
		}
		s := o.syms[rel.sym]
		if int(s.shndx) != o.textIdx {
			return 0, false
		}
		var tva int64
		if rel.typ == elf.R_X86_64_PC32 || rel.typ == elf.R_X86_64_PLT32 {
			tva = int64(s.value) + rel.addend + int64(insnLen-opOff)
		} else {
			tva = int64(s.value) + rel.addend
		}
		if tva < 0 || uint64(tva) >= uint64(len(o.text)) {
			return 0, false
		}
		return uint64(tva), true
	}
	disp := int32(binary.LittleEndian.Uint32(o.text[relOff : relOff+4]))
	tva := int64(insnOff) + int64(insnLen) + int64(disp)
	if tva < 0 || uint64(tva) >= uint64(len(o.text)) {
		return 0, false
	}
	return uint64(tva), true
}

// findRMCTRLFunc locates the unique .text STT_FUNC registered for RMCTRL
// methodID in .rodata's NVOC_EXPORTED_METHOD_DEF table, requiring an
// R_X86_64_64 .rela.rodata relocation at off-16 targeting a .text function so
// incidental raw u32 collisions in .rodata are rejected.
func (o *relocObj) findRMCTRLFunc(methodID uint32) (objSym, error) {
	if o.rodataIdx < 0 || len(o.rodata) < 20 {
		return objSym{}, fmt.Errorf("rmctrl 0x%08x: .rodata missing or too small: %w", methodID, errNotFound)
	}
	var pat [4]byte
	binary.LittleEndian.PutUint32(pat[:], methodID)
	var (
		found objSym
		count int
	)
	for pos := 16; pos+4 <= len(o.rodata); {
		relIdx := bytes.Index(o.rodata[pos:], pat[:])
		if relIdx < 0 {
			break
		}
		at := pos + relIdx
		pos = at + 1
		rel, ok := o.rodataRelaAt(uint64(at - 16))
		if !ok || rel.typ != elf.R_X86_64_64 || rel.sym == 0 || int(rel.sym) >= len(o.syms) {
			continue
		}
		s := o.syms[rel.sym]
		if int(s.shndx) != o.textIdx {
			continue
		}
		va := int64(s.value) + rel.addend
		if va < 0 || uint64(va) >= uint64(len(o.text)) {
			continue
		}
		fn, ok := o.functionAt(uint64(va))
		if !ok {
			continue
		}
		if count == 0 {
			found = fn
		} else if fn.value == found.value {
			// Same entry point referenced identically is still one handler.
			continue
		}
		count++
	}
	if count == 0 {
		return objSym{}, fmt.Errorf("rmctrl 0x%08x: handler not found in .rodata: %w", methodID, errNotFound)
	}
	if count > 1 {
		return objSym{}, fmt.Errorf("rmctrl 0x%08x: %d handlers found in .rodata (want 1)", methodID, count)
	}
	return found, nil
}

// callAfter finds the first `e8 rel32` instruction in [pos, pos+limit) whose
// 4-byte displacement carries an R_X86_64_PC32 relocation. Returns -1 if none.
func (o *relocObj) callAfter(pos, limit int) int {
	hi := pos + limit
	if hi > len(o.text) {
		hi = len(o.text)
	}
	for i := pos; i < hi && i+5 <= len(o.text); i++ {
		if o.text[i] == 0xe8 && o.hasPC32RelocAt(uint64(i+1)) {
			return i
		}
	}
	return -1
}

// relocStringContains returns true when rel references a NUL-terminated string
// in .rodata containing needle.
func (o *relocObj) relocStringContains(rel objRela, needle string) bool {
	if o.rodataIdx < 0 || rel.sym == 0 || int(rel.sym) >= len(o.syms) {
		return false
	}
	s := o.syms[rel.sym]
	if int(s.shndx) != o.rodataIdx {
		return false
	}
	base := int64(0)
	if s.typ != elf.STT_SECTION {
		base = int64(s.value)
	}
	signedOff := base + rel.addend
	if signedOff < 0 || uint64(signedOff) >= uint64(len(o.rodata)) {
		return false
	}
	str, ok := readCString(o.rodata, uint64(signedOff))
	if !ok {
		return false
	}
	return bytes.Contains([]byte(str), []byte(needle))
}

// scanMasked scans buf for all (including overlapping) matches of pattern under
// mask, returning the first match offset and total match count.
func scanMasked(buf, pattern, mask []byte) (first int, count int) {
	plen := len(pattern)
	if plen == 0 || len(mask) != plen || len(buf) < plen {
		return 0, 0
	}
	limit := len(buf) - plen

	anchor := -1
	for i := 0; i < plen; i++ {
		if mask[i] == 0xff {
			anchor = i
			break
		}
	}

	if anchor >= 0 {
		anchorByte := pattern[anchor]
		for off := 0; off <= limit; {
			rel := bytes.IndexByte(buf[off+anchor:limit+anchor+1], anchorByte)
			if rel < 0 {
				break
			}
			off += rel
			matched := true
			for k := 0; k < plen; k++ {
				if (buf[off+k]^pattern[k])&mask[k] != 0 {
					matched = false
					break
				}
			}
			if matched {
				if count == 0 {
					first = off
				}
				count++
			}
			off++
		}
		return first, count
	}

	for off := 0; off <= limit; off++ {
		matched := true
		for k := 0; k < plen; k++ {
			if (buf[off+k]^pattern[k])&mask[k] != 0 {
				matched = false
				break
			}
		}
		if matched {
			if count == 0 {
				first = off
			}
			count++
		}
	}
	return first, count
}

func isELF64LERel(data []byte) bool {
	if len(data) < 64 {
		return false
	}
	return bytes.Equal(data[0:4], []byte{0x7f, 'E', 'L', 'F'}) &&
		elf.Class(data[elf.EI_CLASS]) == elf.ELFCLASS64 &&
		elf.Data(data[elf.EI_DATA]) == elf.ELFDATA2LSB &&
		elf.Type(binary.LittleEndian.Uint16(data[16:18])) == elf.ET_REL
}

func isELF64LEDyn(data []byte) bool {
	if len(data) < 64 {
		return false
	}
	return bytes.Equal(data[0:4], []byte{0x7f, 'E', 'L', 'F'}) &&
		elf.Class(data[elf.EI_CLASS]) == elf.ELFCLASS64 &&
		elf.Data(data[elf.EI_DATA]) == elf.ELFDATA2LSB &&
		elf.Type(binary.LittleEndian.Uint16(data[16:18])) == elf.ET_DYN
}
