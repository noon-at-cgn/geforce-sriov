// SPDX-License-Identifier: MIT

package elfpatch

import (
	"bufio"
	"bytes"
	"debug/elf"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// CompareText extracts .text from stockKO and patchedKO via debug/elf and
// verifies that the two sections have identical length and differ ONLY at the
// expected byte positions in sites with the exact patched bytes.
//
// When sites were produced by PatchObject on nv-kernel.o_binary and stockKO /
// patchedKO are linked nvidia.ko modules where nv-kernel.o_binary's .text sits
// at a non-zero offset, CompareText resolves the shift via the STT_FUNC symbol
// table of patchedKO. For relocation-zeroing sites (display-idx39, mig-gi-create,
// mig-gi-delete, mig-vf-gi-fallback, mig-rollback-status), stock bytes after byte 0 may carry
// linker-resolved R_X86_64_PC32 displacements and are wildcarded on the stock
// side while patched bytes are verified strictly.
func CompareText(stockKO, patchedKO []byte, sites []PatchSite) error {
	stockFile, err := elf.NewFile(bytes.NewReader(stockKO))
	if err != nil {
		return fmt.Errorf("stock module ELF: %w", err)
	}
	patchedFile, err := elf.NewFile(bytes.NewReader(patchedKO))
	if err != nil {
		return fmt.Errorf("patched module ELF: %w", err)
	}

	stockSec := stockFile.Section(".text")
	if stockSec == nil || stockSec.Type != elf.SHT_PROGBITS || stockSec.Flags&elf.SHF_EXECINSTR == 0 || stockSec.Size == 0 {
		return fmt.Errorf("stock module has no executable .text section")
	}
	patchedSec := patchedFile.Section(".text")
	if patchedSec == nil || patchedSec.Type != elf.SHT_PROGBITS || patchedSec.Flags&elf.SHF_EXECINSTR == 0 || patchedSec.Size == 0 {
		return fmt.Errorf("patched module has no executable .text section")
	}

	stockText, err := stockSec.Data()
	if err != nil {
		return fmt.Errorf("read stock .text: %w", err)
	}
	patchedText, err := patchedSec.Data()
	if err != nil {
		return fmt.Errorf("read patched .text: %w", err)
	}
	if len(stockText) != len(patchedText) {
		minLen := len(stockText)
		if len(patchedText) < minLen {
			minLen = len(patchedText)
		}
		return fmt.Errorf("module .text sizes differ (stock=%d patched=%d); first unexpected offset: 0x%x",
			len(stockText), len(patchedText), minLen)
	}

	// Build a map of unique STT_FUNC symbols in patchedKO's .text for resolving
	// any link-time .text offset shift between nv-kernel.o_binary and nvidia.ko.
	textIdx := elf.SectionIndex(-1)
	for i, s := range patchedFile.Sections {
		if s == patchedSec {
			textIdx = elf.SectionIndex(i)
			break
		}
	}
	funcVal := make(map[string]uint64)
	funcCount := make(map[string]int)
	if syms, err := patchedFile.Symbols(); err == nil && textIdx >= 0 {
		for _, sym := range syms {
			if elf.ST_TYPE(sym.Info) == elf.STT_FUNC && sym.Section == textIdx && sym.Name != "" {
				funcVal[sym.Name] = sym.Value
				funcCount[sym.Name]++
			}
		}
	}

	// Determine any common link-time shift from symbol-anchored sites.
	hasShift := false
	var commonShift int64
	resolvedOffs := make([]uint64, len(sites))
	resolvedFlags := make([]bool, len(sites))

	for i, s := range sites {
		if s.hasFuncOffset && s.Function != "" && funcCount[s.Function] == 1 {
			koOff := funcVal[s.Function] + s.funcOffset
			resolvedOffs[i] = koOff
			resolvedFlags[i] = true
			shift := int64(koOff) - int64(s.TextOffset)
			if !hasShift {
				commonShift = shift
				hasShift = true
			}
		}
	}

	type expectedByte struct {
		siteName string
		oldByte  byte
		newByte  byte
		hasOld   bool
		wildOld  bool
	}
	expected := make(map[uint64]expectedByte, len(sites)*8)

	for i, s := range sites {
		if s.Width <= 0 || len(s.NewBytes) != s.Width {
			return fmt.Errorf("site %s: invalid width %d / new_bytes length %d", s.Name, s.Width, len(s.NewBytes))
		}
		var off uint64
		if resolvedFlags[i] {
			off = resolvedOffs[i]
		} else {
			signed := int64(s.TextOffset) + commonShift
			if signed < 0 {
				return fmt.Errorf("site %s: resolved .text offset %d is negative", s.Name, signed)
			}
			off = uint64(signed)
		}
		if off+uint64(s.Width) > uint64(len(patchedText)) {
			return fmt.Errorf("site %s: offset 0x%x+%d exceeds .text size 0x%x", s.Name, off, s.Width, len(patchedText))
		}
		hasReloc := s.Name == "display-idx39" || s.hasRelas()
		hasOld := len(s.OldBytes) == s.Width
		for j := 0; j < s.Width; j++ {
			pos := off + uint64(j)
			eb := expectedByte{
				siteName: s.Name,
				newByte:  s.NewBytes[j],
				hasOld:   hasOld,
				wildOld:  hasReloc && j > 0,
			}
			if hasOld {
				eb.oldByte = s.OldBytes[j]
			}
			if prev, dup := expected[pos]; dup {
				return fmt.Errorf("sites %s and %s overlap at .text offset 0x%x", prev.siteName, s.Name, pos)
			}
			expected[pos] = eb
		}
	}

	// Verify every expected site byte in stock and patched .text.
	for pos, eb := range expected {
		if patchedText[pos] != eb.newByte {
			return fmt.Errorf("site %s: patched .text byte at 0x%x is 0x%02x (want 0x%02x)",
				eb.siteName, pos, patchedText[pos], eb.newByte)
		}
		if eb.hasOld && !eb.wildOld && stockText[pos] != eb.oldByte {
			return fmt.Errorf("site %s: stock .text byte at 0x%x is 0x%02x (want 0x%02x)",
				eb.siteName, pos, stockText[pos], eb.oldByte)
		}
	}

	// Verify no byte outside expected sites differs between stock and patched .text.
	for i := 0; i < len(stockText); i++ {
		if stockText[i] == patchedText[i] {
			continue
		}
		if _, ok := expected[uint64(i)]; !ok {
			return fmt.Errorf("unexpected .text difference at offset 0x%x (stock=0x%02x patched=0x%02x)",
				i, stockText[i], patchedText[i])
		}
	}
	return nil
}

// ------------------------------------------------------------ ABI / CRC check (modcheck.c)

type modImage struct {
	path     string
	obj      *relocObj
	vermagic string
	license  string
	depends  string
	hasDeps  bool
	name     string
}

type modExport struct {
	name     string
	provider string
	license  string
	crc      uint32
	gpl      bool
	core     bool
}

type modImport struct {
	name string
	crc  uint32
}

type abiCheckOpts struct {
	corePath     string
	modules      []string
	symversPath  string
	wantVermagic string
	vermagicOnly bool
}

var gplLicenses = map[string]bool{
	"GPL":                       true,
	"GPL v2":                    true,
	"GPL and additional rights": true,
	"Dual BSD/GPL":              true,
	"Dual MIT/GPL":              true,
	"Dual MPL/GPL":              true,
}

func trimVermagic(s string) string {
	return strings.TrimRight(s, " \t")
}

func vermagicEqual(actual, expected string) bool {
	a := trimVermagic(actual)
	e := trimVermagic(expected)
	if a == e {
		return true
	}
	// If expected is a bare kernel release (no flags/spaces, e.g. "7.0.14-16-pve"),
	// match the release prefix of a full vermagic ("7.0.14-16-pve SMP preempt ...").
	if e != "" && !strings.ContainsAny(e, " \t") && strings.HasPrefix(a, e+" ") {
		return true
	}
	return false
}

func vermagicHasModversions(vermagic string) bool {
	for _, tok := range strings.Fields(vermagic) {
		if tok == "modversions" {
			return true
		}
	}
	return false
}

func hasModversionSection(im *modImage) bool {
	for i := 1; i < len(im.obj.sections); i++ {
		switch im.obj.sections[i].name {
		case "__kcrctab", "__kcrctab_gpl", "__versions", "__version_ext_names", "__version_ext_crcs":
			return true
		}
	}
	return false
}

func loadModImage(path string) (*modImage, int, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, 1, fmt.Errorf("%s: %w", path, err)
	}
	if !info.Mode().IsRegular() || info.Size() <= 0 {
		return nil, 1, fmt.Errorf("%s: not a nonempty regular file", path)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, 1, fmt.Errorf("%s: %w", path, err)
	}
	if len(data) == 0 {
		return nil, 1, fmt.Errorf("%s: not a nonempty regular file", path)
	}
	obj, err := openELFRel(data)
	if err != nil {
		return nil, 3, fmt.Errorf("%s: %w", path, err)
	}
	im := &modImage{path: path, obj: obj}
	if err := parseModInfo(im); err != nil {
		return nil, 3, err
	}
	return im, 0, nil
}

func modSection(im *modImage, name string) (idx int, data []byte, found bool, err error) {
	i, _, err := im.obj.sectionByName(name)
	if err != nil {
		if errors.Is(err, errNotFound) {
			return -1, nil, false, nil
		}
		return -1, nil, false, fmt.Errorf("%s: %w", im.path, err)
	}
	d, err := im.obj.sectionData(i)
	if err != nil {
		return -1, nil, false, fmt.Errorf("%s: %w", im.path, err)
	}
	return i, d, true, nil
}

func parseModInfo(im *modImage) error {
	_, p, found, err := modSection(im, ".modinfo")
	if err != nil || !found {
		return fmt.Errorf("%s: missing or malformed .modinfo", im.path)
	}
	var hasVermagic, hasLicense, hasName bool
	off := 0
	for off < len(p) {
		end := bytes.IndexByte(p[off:], 0)
		if end < 0 {
			return fmt.Errorf("%s: unterminated .modinfo entry", im.path)
		}
		entry := string(p[off : off+end])
		off += end + 1

		setField := func(seen *bool, dst *string, val string) error {
			if *seen && *dst != val {
				return fmt.Errorf("%s: conflicting .modinfo fields", im.path)
			}
			*seen = true
			*dst = val
			return nil
		}

		switch {
		case strings.HasPrefix(entry, "vermagic="):
			if err := setField(&hasVermagic, &im.vermagic, entry[len("vermagic="):]); err != nil {
				return err
			}
		case strings.HasPrefix(entry, "license="):
			if err := setField(&hasLicense, &im.license, entry[len("license="):]); err != nil {
				return err
			}
		case strings.HasPrefix(entry, "depends="):
			if err := setField(&im.hasDeps, &im.depends, entry[len("depends="):]); err != nil {
				return err
			}
		case strings.HasPrefix(entry, "name="):
			if err := setField(&hasName, &im.name, entry[len("name="):]); err != nil {
				return err
			}
		}
	}
	if im.vermagic == "" {
		return fmt.Errorf("%s: .modinfo has no vermagic", im.path)
	}
	if im.license == "" {
		return fmt.Errorf("%s: .modinfo has no license", im.path)
	}
	return nil
}

func addExport(table map[string]modExport, name, provider, license string, crc uint32, gpl, core bool) error {
	if prev, ok := table[name]; ok {
		if prev.crc == crc && prev.gpl == gpl && prev.core == core && prev.provider == provider {
			return nil
		}
		return fmt.Errorf("symbol %s is exported twice with conflicting values", name)
	}
	table[name] = modExport{
		name:     name,
		provider: provider,
		license:  license,
		crc:      crc,
		gpl:      gpl,
		core:     core,
	}
	return nil
}

func readModuleExports(im *modImage, table map[string]modExport, provider string, isCore, modversions bool) error {
	le := binary.LittleEndian
	for gplIdx := 0; gplIdx < 2; gplIdx++ {
		gpl := gplIdx == 1
		kn, cn := "__ksymtab", "__kcrctab"
		if gpl {
			kn, cn = "__ksymtab_gpl", "__kcrctab_gpl"
		}
		ki, kp, kfound, err := modSection(im, kn)
		if err != nil {
			return err
		}
		_, cp, cfound, err := modSection(im, cn)
		if err != nil {
			return err
		}
		if !kfound && !cfound {
			continue
		}
		if !kfound {
			return fmt.Errorf("%s: %s present without %s (core not built with MODVERSIONS?)", im.path, cn, kn)
		}
		if !cfound && modversions {
			return fmt.Errorf("%s: %s present without %s (core not built with MODVERSIONS?)", im.path, kn, cn)
		}
		if len(kp)%12 != 0 || (cfound && len(cp) != (len(kp)/12)*4) {
			return fmt.Errorf("%s: inconsistent %s/%s sizes", im.path, kn, cn)
		}
		entries := len(kp) / 12
		seen := make([]bool, entries)

		relas, err := im.obj.relasForSection(ki)
		if err != nil {
			return fmt.Errorf("%s: %w", im.path, err)
		}
		for _, rel := range relas {
			if rel.offset%12 != 4 {
				continue
			}
			entry := int(rel.offset / 12)
			if rel.typ != elf.R_X86_64_PC32 || rel.sym == 0 || entry >= entries || seen[entry] {
				return fmt.Errorf("%s: malformed relocation %d in %s", im.path, rel.entryIdx, kn)
			}
			if int(rel.sym) >= len(im.obj.syms) {
				return fmt.Errorf("%s: malformed relocation %d in %s", im.path, rel.entryIdx, kn)
			}
			sym := im.obj.syms[rel.sym]
			if sym.shndx == 0 {
				return fmt.Errorf("%s: malformed relocation %d in %s", im.path, rel.entryIdx, kn)
			}
			sp, err := im.obj.sectionData(int(sym.shndx))
			if err != nil {
				return fmt.Errorf("%s: malformed relocation %d in %s", im.path, rel.entryIdx, kn)
			}
			if rel.addend < 0 || sym.value > uint64(len(sp)) || uint64(rel.addend) >= uint64(len(sp))-sym.value {
				return fmt.Errorf("%s: malformed relocation %d in %s", im.path, rel.entryIdx, kn)
			}
			pos := sym.value + uint64(rel.addend)
			symName, ok := readCString(sp, pos)
			if !ok || symName == "" {
				return fmt.Errorf("%s: malformed relocation %d in %s", im.path, rel.entryIdx, kn)
			}
			var crc uint32
			if cfound {
				crc = le.Uint32(cp[entry*4 : entry*4+4])
			}
			if err := addExport(table, symName, provider, im.license, crc, gpl, isCore); err != nil {
				return err
			}
			seen[entry] = true
		}
		for i, ok := range seen {
			if !ok {
				return fmt.Errorf("%s: %s entry %d has no name relocation", im.path, kn, i)
			}
		}
	}
	return nil
}

func readSymversFile(path string, table map[string]modExport, modversions bool) (int, error) {
	f, err := os.Open(path)
	if err != nil {
		return 1, fmt.Errorf("%s: %w", path, err)
	}
	defer f.Close()

	reader := bufio.NewReader(f)
	nr := 0
	for {
		line, err := reader.ReadBytes('\n')
		if len(line) == 0 && err == io.EOF {
			break
		}
		if err != nil && err != io.EOF {
			return 1, fmt.Errorf("%s: %w", path, err)
		}
		nr++
		if bytes.IndexByte(line, 0) >= 0 {
			return 3, fmt.Errorf("%s:%d: embedded NUL", path, nr)
		}
		trimmed := strings.TrimSpace(string(line))
		if trimmed == "" {
			if err == io.EOF {
				break
			}
			continue
		}
		fields := strings.Fields(trimmed)
		if len(fields) < 4 || len(fields) > 5 {
			return 3, fmt.Errorf("%s:%d: malformed Module.symvers line", path, nr)
		}
		crcRaw := strings.TrimPrefix(strings.TrimPrefix(fields[0], "0x"), "0X")
		crcVal, perr := strconv.ParseUint(crcRaw, 16, 32)
		expType := fields[3]
		if perr != nil || crcRaw == "" || (expType != "EXPORT_SYMBOL" && expType != "EXPORT_SYMBOL_GPL") {
			return 3, fmt.Errorf("%s:%d: malformed Module.symvers entry", path, nr)
		}
		symName := fields[1]
		provider := fields[2]
		if existing, ok := table[symName]; ok && existing.core {
			if modversions && existing.crc != uint32(crcVal) {
				return 3, fmt.Errorf("%s:%d: %s CRC disagrees with the core export", path, nr, symName)
			}
		} else {
			if aerr := addExport(table, symName, provider, "", uint32(crcVal), expType == "EXPORT_SYMBOL_GPL", false); aerr != nil {
				return 3, aerr
			}
		}
		if err == io.EOF {
			break
		}
	}
	return 0, nil
}

func readModImports(im *modImage, modversions bool) ([]modImport, error) {
	le := binary.LittleEndian
	seen := make(map[string]uint32)
	var imports []modImport

	addImp := func(name string, crc uint32) error {
		if prev, ok := seen[name]; ok {
			if prev == crc {
				return nil
			}
			return fmt.Errorf("import %s carries two different CRCs", name)
		}
		seen[name] = crc
		imports = append(imports, modImport{name: name, crc: crc})
		return nil
	}

	if !modversions {
		for secIdx := 1; secIdx < len(im.obj.sections); secIdx++ {
			sh := im.obj.sections[secIdx]
			if sh.flags&elf.SHF_ALLOC == 0 || sh.typ == elf.SHT_NULL || sh.typ == elf.SHT_NOBITS {
				continue
			}
			relas, err := im.obj.relasForSection(secIdx)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", im.path, err)
			}
			for _, rel := range relas {
				if rel.typ == elf.R_X86_64_NONE || rel.sym == 0 {
					continue
				}
				if int(rel.sym) >= len(im.obj.syms) {
					return nil, fmt.Errorf("%s: relocation %d symbol index %d out of range", im.path, rel.entryIdx, rel.sym)
				}
				sym := im.obj.syms[rel.sym]
				if sym.stShndx == uint16(elf.SHN_UNDEF) && sym.bind == elf.STB_GLOBAL && sym.name != "" {
					if err := addImp(sym.name, 0); err != nil {
						return nil, err
					}
				}
			}
		}
		return imports, nil
	}

	_, vp, vfound, err := modSection(im, "__versions")
	if err != nil {
		return nil, err
	}
	if vfound {
		if len(vp)%64 != 0 {
			return nil, fmt.Errorf("%s: __versions size is not a multiple of 64", im.path)
		}
		for i := 0; i < len(vp); i += 64 {
			crc := le.Uint64(vp[i : i+8])
			nameField := vp[i+8 : i+64]
			nul := bytes.IndexByte(nameField, 0)
			if crc > math.MaxUint32 || nul <= 0 {
				return nil, fmt.Errorf("%s: malformed __versions entry", im.path)
			}
			if err := addImp(string(nameField[:nul]), uint32(crc)); err != nil {
				return nil, err
			}
		}
	}

	_, names, nfound, err := modSection(im, "__version_ext_names")
	if err != nil {
		return nil, err
	}
	_, crcs, cfound, err := modSection(im, "__version_ext_crcs")
	if err != nil {
		return nil, err
	}
	if !nfound && !cfound {
		if len(imports) == 0 {
			return nil, fmt.Errorf("%s: no module version data", im.path)
		}
		return imports, nil
	}
	if !nfound || !cfound || len(crcs)%4 != 0 {
		return nil, fmt.Errorf("%s: malformed extended version sections", im.path)
	}
	if (len(names) > 0) != (len(crcs) > 0) {
		return nil, fmt.Errorf("%s: extended version names/CRCs disagree", im.path)
	}

	count := len(crcs) / 4
	off := 0
	for i := 0; i < count; i++ {
		if off >= len(names) {
			return nil, fmt.Errorf("%s: extended version names end after %d of %d entries", im.path, i, count)
		}
		end := bytes.IndexByte(names[off:], 0)
		if end <= 0 {
			return nil, fmt.Errorf("%s: malformed extended version name %d", im.path, i)
		}
		crc := le.Uint32(crcs[i*4 : i*4+4])
		if err := addImp(string(names[off:off+end]), crc); err != nil {
			return nil, err
		}
		off += end + 1
	}
	for ; off < len(names); off++ {
		if names[off] != 0 {
			return nil, fmt.Errorf("%s: unexpected bytes after extended version names", im.path)
		}
	}
	if len(imports) == 0 {
		return nil, fmt.Errorf("%s: no module version data", im.path)
	}
	return imports, nil
}

func normModName(s string) string {
	return strings.ReplaceAll(s, "-", "_")
}

func hasModDependency(hasDeps bool, depsList, provider string) bool {
	base := filepath.Base(provider)
	base = strings.TrimSuffix(base, ".ko")
	if base == "vmlinux" || base == "kernel" {
		return true
	}
	if !hasDeps || depsList == "" {
		return false
	}
	want := normModName(base)
	for _, entry := range strings.Split(depsList, ",") {
		if normModName(entry) == want {
			return true
		}
	}
	return false
}

func checkOneModule(im *modImage, path string, core *modImage, table map[string]modExport, expectedVermagic string, vermagicOnly, modversions, hasKernelSymvers bool, stdout io.Writer) (int, string, error) {
	if im == nil {
		var rc int
		var err error
		im, rc, err = loadModImage(path)
		if err != nil {
			return rc, "", err
		}
	}
	var imports []modImport
	if !vermagicOnly {
		var err error
		imports, err = readModImports(im, modversions)
		if err != nil {
			return 3, "", err
		}
	}

	name := im.name
	if name == "" {
		name = filepath.Base(path)
	}

	var details strings.Builder
	var fromCore, fromKernel, unresolved, mismatched int
	bad := false
	hasLayout := false

	vmOK := vermagicEqual(im.vermagic, expectedVermagic)
	if !vmOK {
		fmt.Fprintf(&details, "failure=vermagic module=%s expected=%s actual=%s\n", name, expectedVermagic, im.vermagic)
		bad = true
	}

	for _, imp := range imports {
		if imp.name == "module_layout" {
			hasLayout = true
		}
		exp, ok := table[imp.name]
		if !ok {
			if !hasKernelSymvers {
				continue
			}
			unresolved++
			bad = true
			fmt.Fprintf(&details, "failure=unresolved module=%s symbol=%s\n", name, imp.name)
			continue
		}
		if exp.core {
			fromCore++
		} else {
			fromKernel++
		}
		if modversions && exp.crc != imp.crc {
			mismatched++
			bad = true
			fmt.Fprintf(&details, "failure=crc_mismatch module=%s symbol=%s provider=%s expected=%08x actual=%08x\n",
				name, imp.name, exp.provider, exp.crc, imp.crc)
		}
		if exp.gpl && !gplLicenses[im.license] {
			bad = true
			provLic := "kernel GPL export"
			if exp.license != "" {
				provLic = exp.license
			} else if exp.core {
				provLic = core.license
			}
			fmt.Fprintf(&details, "failure=gpl_only module=%s symbol=%s provider=%s module_license=%s provider_license=%s\n",
				name, imp.name, exp.provider, im.license, provLic)
		}
		if !hasModDependency(im.hasDeps, im.depends, exp.provider) {
			bad = true
			depsStr := "<missing>"
			if im.hasDeps {
				if im.depends == "" {
					depsStr = "<empty>"
				} else {
					depsStr = im.depends
				}
			}
			fmt.Fprintf(&details, "failure=dependency module=%s symbol=%s provider=%s depends=%s\n",
				name, imp.name, exp.provider, depsStr)
		}
	}
	if modversions && !hasLayout && !vermagicOnly {
		bad = true
		fmt.Fprintf(&details, "failure=missing_module_layout module=%s\n", name)
	}

	vmStatus := "ok"
	if !vmOK {
		vmStatus = "MISMATCH"
	}
	if stdout != nil {
		fmt.Fprintf(stdout, "module=%s vermagic=%s imports=%d provided_by_core=%d provided_by_kernel=%d unresolved=%d crc_mismatch=%d\n",
			name, vmStatus, len(imports), fromCore, fromKernel, unresolved, mismatched)
		if details.Len() > 0 {
			io.WriteString(stdout, details.String())
		}
	}
	if bad {
		return 3, strings.TrimSpace(details.String()), nil
	}
	return 0, "", nil
}

func runABICheck(opts abiCheckOpts, stdout io.Writer) (int, error) {
	if opts.corePath == "" || len(opts.modules) == 0 {
		return 2, fmt.Errorf("core and at least one module are required")
	}
	core, rc, err := loadModImage(opts.corePath)
	if err != nil {
		return rc, err
	}
	coreName := core.name
	if coreName == "" {
		coreName = filepath.Base(opts.corePath)
	}

	table := make(map[string]modExport)
	modImages := make([]*modImage, len(opts.modules))
	modversions := vermagicHasModversions(core.vermagic) || hasModversionSection(core)
	if !opts.vermagicOnly {
		cleanCore := filepath.Clean(opts.corePath)
		for i, modPath := range opts.modules {
			if filepath.Clean(modPath) == cleanCore {
				modImages[i] = core
				continue
			}
			im, rc, err := loadModImage(modPath)
			if err != nil {
				return rc, err
			}
			modImages[i] = im
			if hasModversionSection(im) {
				modversions = true
			}
		}

		if err := readModuleExports(core, table, coreName, true, modversions); err != nil {
			return 3, err
		}
		// Companion modules in the same build (e.g. nvidia-modeset.ko exporting
		// nvKmsKapiGetFunctionsTable to nvidia-drm.ko) also provide symbols.
		for i, modPath := range opts.modules {
			if filepath.Clean(modPath) == cleanCore {
				continue
			}
			im := modImages[i]
			modName := im.name
			if modName == "" {
				modName = strings.TrimSuffix(filepath.Base(modPath), ".ko")
			}
			if err := readModuleExports(im, table, modName, false, modversions); err != nil {
				return 3, err
			}
		}
		if opts.symversPath != "" {
			if rc, err := readSymversFile(opts.symversPath, table, modversions); err != nil {
				return rc, err
			}
		}
	}

	expectedVermagic := core.vermagic
	if opts.wantVermagic != "" {
		want := trimVermagic(opts.wantVermagic)
		if !strings.ContainsAny(want, " \t") && vermagicEqual(core.vermagic, want) {
			// Release-only expectation matched core; require all companion modules
			// to match core's full vermagic (including SMP/preempt/modversions).
			expectedVermagic = core.vermagic
		} else {
			expectedVermagic = opts.wantVermagic
		}
	}

	finalRC := 0
	var failures []string
	hasKernelSymvers := opts.symversPath != ""
	for i, modPath := range opts.modules {
		mrc, detail, err := checkOneModule(modImages[i], modPath, core, table, expectedVermagic, opts.vermagicOnly, modversions, hasKernelSymvers, stdout)
		if err != nil {
			return mrc, err
		}
		if mrc != 0 {
			if finalRC == 0 || mrc == 1 {
				finalRC = mrc
			}
			if detail != "" {
				failures = append(failures, detail)
			}
			if mrc == 1 {
				break
			}
		}
	}
	if finalRC != 0 {
		return finalRC, fmt.Errorf("abi-check failed:\n%s", strings.Join(failures, "\n"))
	}
	return 0, nil
}

// ABICheck verifies vermagic, license/GPL compatibility, depends, and symbol
// CRCs (__versions and Linux 7 __version_ext_names/__version_ext_crcs) across
// modules against coreKO's __ksymtab/__kcrctab exports and optional symversPath.
func ABICheck(coreKO string, modules []string, symversPath, wantVermagic string) error {
	_, err := runABICheck(abiCheckOpts{
		corePath:     coreKO,
		modules:      modules,
		symversPath:  symversPath,
		wantVermagic: wantVermagic,
		vermagicOnly: false,
	}, nil)
	return err
}
