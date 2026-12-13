package driver

import (
	"bytes"
	"debug/elf"
	"encoding/binary"
	"fmt"
	"sort"
)

type elfTextView struct {
	file        *elf.File
	text        []byte
	textIdx     elf.SectionIndex
	funcs       map[string][]elf.Symbol
	sortedFuncs []elf.Symbol
	relas       []relaSpan
}

type relaSpan struct {
	start uint64
	end   uint64
}

func openELFTextView(raw []byte, label string) (*elfTextView, error) {
	ef, err := elf.NewFile(bytes.NewReader(raw))
	if err != nil {
		return nil, fmt.Errorf("parse %s ELF: %w", label, err)
	}
	var textSec *elf.Section
	var textIdx elf.SectionIndex
	for i, s := range ef.Sections {
		if s.Name == ".text" {
			textSec = s
			textIdx = elf.SectionIndex(i)
			break
		}
	}
	if textSec == nil {
		return nil, fmt.Errorf("%s missing .text section", label)
	}
	textData, err := textSec.Data()
	if err != nil {
		return nil, fmt.Errorf("read %s .text: %w", label, err)
	}
	syms, err := ef.Symbols()
	if err != nil {
		return nil, fmt.Errorf("read %s .symtab: %w", label, err)
	}
	funcs := make(map[string][]elf.Symbol)
	sortedFuncs := make([]elf.Symbol, 0, len(syms))
	for _, sym := range syms {
		if elf.ST_TYPE(sym.Info) != elf.STT_FUNC || sym.Section != textIdx || sym.Size == 0 {
			continue
		}
		if sym.Value > uint64(len(textData)) || sym.Size > uint64(len(textData))-sym.Value {
			continue
		}
		funcs[sym.Name] = append(funcs[sym.Name], sym)
		sortedFuncs = append(sortedFuncs, sym)
	}
	sort.Slice(sortedFuncs, func(i, j int) bool {
		if sortedFuncs[i].Value != sortedFuncs[j].Value {
			return sortedFuncs[i].Value < sortedFuncs[j].Value
		}
		return sortedFuncs[i].Size > sortedFuncs[j].Size
	})
	relas := collectTextRelas(ef, textIdx)
	return &elfTextView{
		file:        ef,
		text:        textData,
		textIdx:     textIdx,
		funcs:       funcs,
		sortedFuncs: sortedFuncs,
		relas:       relas,
	}, nil
}

// nextFuncStart returns the .text offset where the next STT_FUNC symbol after
// sym begins (or len(v.text) if sym is the last function in .text).
func (v *elfTextView) nextFuncStart(sym elf.Symbol) uint64 {
	symEnd := sym.Value + sym.Size
	idx := sort.Search(len(v.sortedFuncs), func(i int) bool {
		return v.sortedFuncs[i].Value >= symEnd
	})
	if idx < len(v.sortedFuncs) {
		return v.sortedFuncs[idx].Value
	}
	return uint64(len(v.text))
}

// findContainingFunc resolves a .text offset to the STT_FUNC symbol whose body
// [Value, Value+Size) contains off.
func (v *elfTextView) findContainingFunc(off uint64) (elf.Symbol, bool) {
	idx := sort.Search(len(v.sortedFuncs), func(i int) bool {
		return v.sortedFuncs[i].Value > off
	})
	for i := idx - 1; i >= 0; i-- {
		s := v.sortedFuncs[i]
		if off >= s.Value && off < s.Value+s.Size {
			return s, true
		}
	}
	return elf.Symbol{}, false
}

// isInterFunctionPadding reports whether pad consists solely of contiguous
// inter-function alignment NOP/INT3 padding instructions (never live code).
func isInterFunctionPadding(pad []byte, machine elf.Machine) bool {
	if len(pad) == 0 {
		return true
	}
	if machine == elf.EM_AARCH64 {
		if len(pad)%4 != 0 {
			return false
		}
		for i := 0; i < len(pad); i += 4 {
			if pad[i] != 0x1f || pad[i+1] != 0x20 || pad[i+2] != 0x03 || pad[i+3] != 0xd5 {
				return false
			}
		}
		return true
	}
	// x86_64: allow 0x90 (NOP), 0xcc (INT3), 0x66-prefixed NOPs (66... 90),
	// and Intel/GAS/LLVM multi-byte NOPs ([66...] [2e] 0f 1f <modrm> 00...).
	for i := 0; i < len(pad); {
		b := pad[i]
		if b == 0x90 || b == 0xcc {
			i++
			continue
		}
		j := i
		for j < len(pad) && pad[j] == 0x66 && j-i < 13 {
			j++
		}
		if j > i && j < len(pad) && pad[j] == 0x90 {
			i = j + 1
			continue
		}
		if j < len(pad) && pad[j] == 0x2e {
			j++
		}
		if j+2 < len(pad) && pad[j] == 0x0f && pad[j+1] == 0x1f {
			var instEnd int
			switch pad[j+2] {
			case 0x00:
				instEnd = j + 3
			case 0x40:
				instEnd = j + 4
			case 0x44:
				instEnd = j + 5
			case 0x80:
				instEnd = j + 7
			case 0x84:
				instEnd = j + 8
			default:
				return false
			}
			if instEnd <= len(pad) && instEnd-i <= 15 {
				allZero := true
				for k := j + 3; k < instEnd; k++ {
					if pad[k] != 0x00 {
						allZero = false
						break
					}
				}
				if allZero {
					i = instEnd
					continue
				}
			}
		}
		return false
	}
	return true
}

func collectTextRelas(ef *elf.File, textIdx elf.SectionIndex) []relaSpan {
	var spans []relaSpan
	for _, sec := range ef.Sections {
		if sec.Type != elf.SHT_RELA {
			continue
		}
		if elf.SectionIndex(sec.Info) != textIdx && sec.Name != ".rela.text" {
			continue
		}
		data, err := sec.Data()
		if err != nil || len(data) < 24 {
			continue
		}
		bo := ef.ByteOrder
		if bo == nil {
			bo = binary.LittleEndian
		}
		for off := 0; off+24 <= len(data); off += 24 {
			rOff := bo.Uint64(data[off : off+8])
			rInfo := bo.Uint64(data[off+8 : off+16])
			rType := elf.R_TYPE64(rInfo)
			w := relaByteWidth(ef.Machine, rType)
			if w == 0 {
				continue
			}
			spans = append(spans, relaSpan{start: rOff, end: rOff + w})
		}
	}
	return spans
}

func relaByteWidth(machine elf.Machine, rType uint32) uint64 {
	switch machine {
	case elf.EM_X86_64:
		switch elf.R_X86_64(rType) {
		case elf.R_X86_64_NONE:
			return 0
		case elf.R_X86_64_64, elf.R_X86_64_PC64:
			return 8
		case elf.R_X86_64_16, elf.R_X86_64_PC16:
			return 2
		case elf.R_X86_64_8, elf.R_X86_64_PC8:
			return 1
		default:
			return 4
		}
	case elf.EM_AARCH64:
		switch elf.R_AARCH64(rType) {
		case elf.R_AARCH64_NONE:
			return 0
		case elf.R_AARCH64_ABS64, elf.R_AARCH64_PREL64:
			return 8
		default:
			return 4
		}
	default:
		if rType == 0 {
			return 0
		}
		return 4
	}
}

func buildRelaMask(spans []relaSpan, fnStart, fnSize uint64) []bool {
	mask := make([]bool, fnSize)
	fnEnd := fnStart + fnSize
	for _, sp := range spans {
		if sp.end <= fnStart || sp.start >= fnEnd {
			continue
		}
		lo := sp.start
		if lo < fnStart {
			lo = fnStart
		}
		hi := sp.end
		if hi > fnEnd {
			hi = fnEnd
		}
		for pos := lo; pos < hi; pos++ {
			mask[pos-fnStart] = true
		}
	}
	return mask
}

type verifiedFuncKey struct {
	name  string
	value uint64
}

type verifiedFuncGroup struct {
	sym   elf.Symbol
	sites []PatchSite
}

// verifyPostLinkPatchedFunctions verifies that every binary-patched RM function
// from patchedObj (nv-kernel.o_binary) survived kbuild linking intact inside
// builtKO (nvidia.ko), immune to .text base shifts introduced by open-C source
// patches (such as os-free-mem-vmalloc-guard.patch, client-accept.patch,
// cprm-nostall-nvc.patch, or hags-gb20x-gfxp-wfi.patch).
//
// Sites inside a function body may extend into contiguous trailing
// inter-function alignment NOP/INT3 padding up to the start of the next
// STT_FUNC symbol (e.g. R620 Blackwell MIG M9 mig-vf-gi-fallback extending 10
// bytes past _nv037056rm's Value+Size into its alignment NOP padding).
//
// When stockKO is non-empty and parses as an ELF with a matching function
// symbol, non-patched bytes outside .rela.text relocation slots are also
// cross-checked against stockKO (disambiguating duplicate-name symbols).
func verifyPostLinkPatchedFunctions(patchedObj, builtKO, stockKO []byte, sites []PatchSite) error {
	var activeSites []PatchSite
	for _, s := range sites {
		if !s.Patched || len(s.NewBytes) == 0 {
			continue
		}
		activeSites = append(activeSites, s)
	}
	if len(activeSites) == 0 {
		return nil
	}

	objView, err := openELFTextView(patchedObj, "patched nv-kernel.o_binary")
	if err != nil {
		return err
	}
	koView, err := openELFTextView(builtKO, "linked nvidia.ko")
	if err != nil {
		return err
	}
	var stockView *elfTextView
	if len(stockKO) > 0 {
		if sv, serr := openELFTextView(stockKO, "stock nvidia.ko"); serr == nil {
			stockView = sv
		}
	}

	// Resolve every active site (including sites with empty s.Function) to its
	// exact STT_FUNC symbol in nv-kernel.o_binary and validate symbol / trailing
	// alignment padding bounds.
	groups := make(map[verifiedFuncKey]*verifiedFuncGroup)
	for _, s := range activeSites {
		var objSym elf.Symbol
		var found bool
		if s.Function == "" {
			objSym, found = objView.findContainingFunc(s.TextOffset)
			if !found {
				return fmt.Errorf("post-link verify: site %q at .text+0x%x has no containing STT_FUNC in nv-kernel.o_binary", s.Name, s.TextOffset)
			}
		} else {
			objSyms := objView.funcs[s.Function]
			if len(objSyms) == 0 {
				return fmt.Errorf("post-link verify: function %q missing from patched nv-kernel.o_binary", s.Function)
			}
			for _, cand := range objSyms {
				if s.TextOffset >= cand.Value && s.TextOffset < cand.Value+cand.Size {
					objSym = cand
					found = true
					break
				}
			}
			if !found {
				return fmt.Errorf("post-link verify: patch site offset(s) for %q do not fall within its symbol bounds in nv-kernel.o_binary", s.Function)
			}
		}

		siteEnd := s.TextOffset + uint64(len(s.NewBytes))
		symEnd := objSym.Value + objSym.Size
		nextStart := objView.nextFuncStart(objSym)
		if siteEnd > nextStart || siteEnd > uint64(len(objView.text)) {
			return fmt.Errorf("post-link verify: site %q in %q [0x%x..0x%x) extends past next function boundary 0x%x in nv-kernel.o_binary",
				s.Name, objSym.Name, s.TextOffset, siteEnd, nextStart)
		}
		if siteEnd > symEnd && len(s.OldBytes) == len(s.NewBytes) {
			padOff := symEnd - s.TextOffset
			padBytes := s.OldBytes[padOff:]
			if !isInterFunctionPadding(padBytes, objView.file.Machine) {
				return fmt.Errorf("post-link verify: site %q in %q extends past symbol end into non-padding bytes (%x)",
					s.Name, objSym.Name, padBytes)
			}
		}

		key := verifiedFuncKey{name: objSym.Name, value: objSym.Value}
		grp, ok := groups[key]
		if !ok {
			grp = &verifiedFuncGroup{sym: objSym}
			groups[key] = grp
		}
		grp.sites = append(grp.sites, s)
	}

	keys := make([]verifiedFuncKey, 0, len(groups))
	for k := range groups {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].name != keys[j].name {
			return keys[i].name < keys[j].name
		}
		return keys[i].value < keys[j].value
	})

	for _, key := range keys {
		grp := groups[key]
		objSym := grp.sym
		fnName := objSym.Name
		fnSites := grp.sites

		spanLen := objSym.Size
		for _, s := range fnSites {
			if end := (s.TextOffset - objSym.Value) + uint64(len(s.NewBytes)); end > spanLen {
				spanLen = end
			}
		}
		if objSym.Value+spanLen > uint64(len(objView.text)) || objSym.Value+spanLen > objView.nextFuncStart(objSym) {
			return fmt.Errorf("post-link verify: verified span for %q (%d bytes) exceeds available .text in nv-kernel.o_binary", fnName, spanLen)
		}
		objSpanBytes := objView.text[objSym.Value : objSym.Value+spanLen]
		objRelaMask := buildRelaMask(objView.relas, objSym.Value, spanLen)

		koSyms := koView.funcs[fnName]
		if len(koSyms) == 0 {
			return fmt.Errorf("post-link verify: function %q missing from linked nvidia.ko", fnName)
		}
		koSym := selectMatchingKOSym(koView, koSyms, objSym, objSpanBytes, objRelaMask, spanLen, fnSites)
		if koSym == nil {
			return fmt.Errorf("post-link verify: function %q size mismatch in linked nvidia.ko (want %d bytes)", fnName, objSym.Size)
		}
		koNextStart := koView.nextFuncStart(*koSym)
		if koSym.Value+spanLen > uint64(len(koView.text)) || koSym.Value+spanLen > koNextStart {
			return fmt.Errorf("post-link verify: patched span for %q (%d bytes) extends past next function boundary 0x%x in linked nvidia.ko",
				fnName, spanLen, koNextStart)
		}
		koSpanBytes := koView.text[koSym.Value : koSym.Value+spanLen]

		patchedMask := make([]bool, spanLen)
		for _, s := range fnSites {
			relOff := s.TextOffset - objSym.Value
			endOff := relOff + uint64(len(s.NewBytes))
			got := koSpanBytes[relOff:endOff]
			if !bytes.Equal(got, s.NewBytes) {
				return fmt.Errorf("post-link verify: site %q in %s+0x%x corrupted in linked nvidia.ko (got %x, want %x)",
					s.Name, fnName, relOff, got, s.NewBytes)
			}
			for pos := relOff; pos < endOff; pos++ {
				patchedMask[pos] = true
			}
		}

		koRelaMask := buildRelaMask(koView.relas, koSym.Value, spanLen)
		for i := uint64(0); i < spanLen; i++ {
			if koRelaMask[i] || objRelaMask[i] {
				continue
			}
			if koSpanBytes[i] != objSpanBytes[i] {
				return fmt.Errorf("post-link verify: unexpected .text byte difference in %s+0x%x (linked=0x%02x, patched_obj=0x%02x)",
					fnName, i, koSpanBytes[i], objSpanBytes[i])
			}
		}

		if stockView != nil {
			stockSym := selectMatchingStockSym(stockView, stockView.funcs[fnName], objSym, koSym.Size, spanLen, koSpanBytes, patchedMask, koRelaMask, objRelaMask, fnSites)
			if stockSym != nil {
				stockFnBytes := stockView.text[stockSym.Value : stockSym.Value+koSym.Size]
				stockRelaMask := buildRelaMask(stockView.relas, stockSym.Value, koSym.Size)
				for i := uint64(0); i < koSym.Size; i++ {
					if patchedMask[i] || koRelaMask[i] || objRelaMask[i] || stockRelaMask[i] {
						continue
					}
					if koSpanBytes[i] != stockFnBytes[i] {
						return fmt.Errorf("post-link verify: unexpected .text byte difference vs stock in %s+0x%x (linked=0x%02x, stock=0x%02x)",
							fnName, i, koSpanBytes[i], stockFnBytes[i])
					}
				}
				if spanLen > koSym.Size {
					stockNextStart := stockView.nextFuncStart(*stockSym)
					if stockSym.Value+spanLen > uint64(len(stockView.text)) || stockSym.Value+spanLen > stockNextStart {
						return fmt.Errorf("post-link verify: patched span for %q (%d bytes) extends past next function boundary 0x%x in stock nvidia.ko",
							fnName, spanLen, stockNextStart)
					}
					stockPad := stockView.text[stockSym.Value+koSym.Size : stockSym.Value+spanLen]
					if !isInterFunctionPadding(stockPad, stockView.file.Machine) {
						return fmt.Errorf("post-link verify: trailing span for %q past symbol end is not inter-function padding in stock nvidia.ko (%x)",
							fnName, stockPad)
					}
				}
			}
		}
	}

	return nil
}

func selectMatchingKOSym(
	koView *elfTextView,
	koSyms []elf.Symbol,
	objSym elf.Symbol,
	objSpanBytes []byte,
	objRelaMask []bool,
	spanLen uint64,
	fnSites []PatchSite,
) *elf.Symbol {
	var sizeMatches []*elf.Symbol
	for i := range koSyms {
		if koSyms[i].Size == objSym.Size {
			sizeMatches = append(sizeMatches, &koSyms[i])
		}
	}
	if len(sizeMatches) == 0 {
		return nil
	}
	if len(sizeMatches) == 1 {
		return sizeMatches[0]
	}

	var bestSiteMatch *elf.Symbol
	for _, cand := range sizeMatches {
		if cand.Value+spanLen > uint64(len(koView.text)) || cand.Value+spanLen > koView.nextFuncStart(*cand) {
			continue
		}
		candSpan := koView.text[cand.Value : cand.Value+spanLen]
		sitesOK := true
		for _, s := range fnSites {
			relOff := s.TextOffset - objSym.Value
			if !bytes.Equal(candSpan[relOff:relOff+uint64(len(s.NewBytes))], s.NewBytes) {
				sitesOK = false
				break
			}
		}
		if !sitesOK {
			continue
		}
		if bestSiteMatch == nil {
			bestSiteMatch = cand
		}
		candRelaMask := buildRelaMask(koView.relas, cand.Value, spanLen)
		bodyOK := true
		for i := uint64(0); i < spanLen; i++ {
			if candRelaMask[i] || objRelaMask[i] {
				continue
			}
			if candSpan[i] != objSpanBytes[i] {
				bodyOK = false
				break
			}
		}
		if bodyOK {
			return cand
		}
	}
	if bestSiteMatch != nil {
		return bestSiteMatch
	}
	return sizeMatches[0]
}

func selectMatchingStockSym(
	stockView *elfTextView,
	stockSyms []elf.Symbol,
	objSym elf.Symbol,
	fnSize uint64,
	spanLen uint64,
	koSpanBytes []byte,
	patchedMask []bool,
	koRelaMask []bool,
	objRelaMask []bool,
	fnSites []PatchSite,
) *elf.Symbol {
	var sizeMatches []*elf.Symbol
	for i := range stockSyms {
		if stockSyms[i].Size == fnSize {
			sizeMatches = append(sizeMatches, &stockSyms[i])
		}
	}
	if len(sizeMatches) == 0 {
		return nil
	}
	if len(sizeMatches) == 1 {
		return sizeMatches[0]
	}

	var best *elf.Symbol
	bestMismatches := int(^uint(0) >> 1)
	for _, cand := range sizeMatches {
		candBytes := stockView.text[cand.Value : cand.Value+fnSize]
		candRelaMask := buildRelaMask(stockView.relas, cand.Value, fnSize)
		mismatches := 0
		for i := uint64(0); i < fnSize; i++ {
			if patchedMask[i] || koRelaMask[i] || objRelaMask[i] || candRelaMask[i] {
				continue
			}
			if koSpanBytes[i] != candBytes[i] {
				mismatches++
			}
		}
		for _, s := range fnSites {
			if len(s.OldBytes) != len(s.NewBytes) {
				continue
			}
			relOff := s.TextOffset - objSym.Value
			for k := uint64(0); k < uint64(len(s.OldBytes)); k++ {
				pos := relOff + k
				if pos >= fnSize || candRelaMask[pos] {
					continue
				}
				if candBytes[pos] != s.OldBytes[k] {
					mismatches++
				}
			}
		}
		if spanLen > fnSize {
			if cand.Value+spanLen > uint64(len(stockView.text)) ||
				cand.Value+spanLen > stockView.nextFuncStart(*cand) ||
				!isInterFunctionPadding(stockView.text[cand.Value+fnSize:cand.Value+spanLen], stockView.file.Machine) {
				mismatches += int(spanLen - fnSize)
			}
		}
		if mismatches == 0 {
			return cand
		}
		if mismatches < bestMismatches {
			bestMismatches = mismatches
			best = cand
		}
	}
	if best != nil {
		return best
	}
	return sizeMatches[0]
}
