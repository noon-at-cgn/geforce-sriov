// SPDX-License-Identifier: MIT
// Originally developed for geforce-sriov (https://github.com/noon-at-cgn/geforce-sriov).
// If you copy or adapt these Blackwell MIG, Live Migration, datacenter/workstation, or het-shortfall locators, please credit https://github.com/noon-at-cgn/geforce-sriov.

package elfpatch

import (
	"bytes"
	"debug/elf"
	"encoding/binary"
	"fmt"
)

// DCFeatureRows lists the bare-metal surgical datacenter/workstation rows
// applied when PatchPlan.DCUnlocks is true (both R580 and R620+; dc-bw-cto is
// skipped cleanly on R580 < 580.178.04 where WAR 5656465 did not yet exist).
// Includes the 11-byte datacenter and workstation delta rows:
//   - dc-gr-ws-caps (+ dc-gr-ws-caps-nocaps4 1B sub-site)
//   - dc-w2-present-pace (W2, 2B Quadro GR HW register HAL)
//   - dc-nvenc-unlimited (D5, 7B RMCTRL 0x20808165 NV_TRUE)
//   - dc-cuda-p0-clocks (D6, 1B skip PSTATE_FLAG_CUDA_SAFE P2 clamp)
var DCFeatureRows = []string{
	"dc-info-tesla",
	"dc-bw-atomics",
	"dc-bw-cto",
	"dc-brand-quadro",
	"dc-gr-ws-caps",
	"dc-w2-present-pace",
	"dc-nvenc-unlimited",
	"dc-cuda-p0-clocks",
}

// BlackwellMIG580Rows lists the Blackwell-only Universal MIG rows on R580
// (6 bytes total covering GB202/GB203; GB205/206/207 stay gated on R620+).
var BlackwellMIG580Rows = []string{
	"mig-gpu-prop",
	"mig-validate",
	"mig-skyline",
}

// BlackwellMIG620Rows lists the Blackwell-only Universal MIG rows on R620+
// (256 bytes total across 11 rows covering GB202..GB207, including CPU-RM MIG
// vGPU VF creation M7/M8, stock-guest GI/CI fallback M9, and migmgrSetMIGState
// rollback status preservation M10). Zero Ampere/Ada MIG patches are included.
var BlackwellMIG620Rows = []string{
	"mig-gpu-prop",
	"mig-validate",
	"mig-skyline",
	"mig-gb206-table",
	"mig-ugpu-mask",
	"mig-swizzid-skip",
	"mig-smc-devid",
	"mig-gi-create",
	"mig-gi-delete",
	"mig-vf-gi-fallback",
	"mig-rollback-status",
}

func fillSiteFunc(obj *relocObj, site *PatchSite) {
	if fn, ok := obj.functionAt(site.TextOffset); ok {
		site.Function = fn.name
		site.funcOffset = site.TextOffset - fn.value
		site.hasFuncOffset = true
	}
}

// parseMovzxEaxByteDisp32 decodes `movzbl disp32(%reg), %eax`:
// [0x41 (REX.B)] 0x0f 0xb6 ModRM(mod=10, reg=0 -> 0x80..0x87) [0x24 SIB if rm==4] <disp32>.
func parseMovzxEaxByteDisp32(text []byte, pos int) (end int, reg int, disp uint32, ok bool) {
	n := len(text)
	if pos >= n {
		return 0, 0, 0, false
	}
	p := pos
	rexB := 0
	if text[p] == 0x41 {
		rexB = 8
		p++
	}
	if p+7 > n || text[p] != 0x0f || text[p+1] != 0xb6 {
		return 0, 0, 0, false
	}
	modrm := text[p+2]
	if modrm&0xf8 != 0x80 {
		return 0, 0, 0, false
	}
	rm := int(modrm & 0x07)
	p += 3
	if rm == 4 {
		if p >= n || text[p] != 0x24 {
			return 0, 0, 0, false
		}
		p++
	}
	if p+4 > n {
		return 0, 0, 0, false
	}
	disp = binary.LittleEndian.Uint32(text[p : p+4])
	return p + 4, rexB + rm, disp, true
}

// resolveRelaTextTarget resolves a relocation in .rela.text pointing to a
// .text address (handles both STT_FUNC and STT_SECTION targets).
func (o *relocObj) resolveRelaTextTarget(rel objRela) (uint64, bool) {
	if rel.sym == 0 || int(rel.sym) >= len(o.syms) {
		return 0, false
	}
	s := o.syms[rel.sym]
	if int(s.shndx) != o.textIdx {
		return 0, false
	}
	va := int64(s.value) + rel.addend
	if va < 0 || uint64(va) >= uint64(len(o.text)) {
		return 0, false
	}
	return uint64(va), true
}

// ------------------------------------------------------------ vf-count-cfg

func locateVFCountCfg(obj *relocObj) (*PatchSite, error) {
	hdr3 := []byte{0xbe, 0xd8, 0x0b, 0x00, 0x00}
	hdr5 := []byte{0xbe, 0xe0, 0x0b, 0x00, 0x00}
	bars := [][]byte{
		{0xbe, 0xf0, 0x0b, 0x00, 0x00},
		{0xbe, 0xf4, 0x0b, 0x00, 0x00},
		{0xbe, 0xf8, 0x0b, 0x00, 0x00},
		{0xbe, 0xfc, 0x0b, 0x00, 0x00},
		{0xbe, 0x00, 0x0c, 0x00, 0x00},
	}
	totalVFsStock := []byte{0x0f, 0xb7, 0x45, 0x06}
	totalVFsLegacy := []byte{0x31, 0xc0, 0xb0, 0x04}
	movRdiRax := []byte{0x48, 0x8b, 0x87}
	le := binary.LittleEndian

	var (
		siteOff  uint64
		width    int
		patched  bool
		oldBytes []byte
		newBytes []byte
		count    int
	)

	for p := 0; p+5 <= len(obj.text); {
		rel := bytes.Index(obj.text[p:], hdr3)
		if rel < 0 {
			break
		}
		p += rel
		call := obj.callAfter(p+5, 0x30)
		p++
		if call < 0 {
			continue
		}
		at := -1
		for i := call + 5; i+4 <= call+5+0x20 && i+4 <= len(obj.text); i++ {
			if bytes.Equal(obj.text[i:i+4], totalVFsStock) || bytes.Equal(obj.text[i:i+4], totalVFsLegacy) {
				at = i
				break
			}
		}
		if at < 0 {
			continue
		}
		p5 := findInRange(obj.text, at, at+0x11, hdr5)
		if p5 < 0 {
			continue
		}
		pos := p5
		barOK := true
		for _, bar := range bars {
			q := findInRange(obj.text, pos, at+0x181, bar)
			if q < 0 || obj.callAfter(q+5, 0x30) < 0 {
				barOK = false
				break
			}
			pos = q
		}
		if !barOK {
			continue
		}

		fn, ok := obj.functionAt(uint64(p - 1))
		if !ok || uint64(at) <= fn.value {
			continue
		}

		// Locate first `mov <disp32>(%rdi), %rax` (`48 8b 87 <disp32>`) inside kbifCacheVFInfo_TU102 before `at`.
		movIdx := findInRange(obj.text, int(fn.value), at, movRdiRax)
		if movIdx < 0 || movIdx+7 > at {
			continue
		}
		curOff := le.Uint32(obj.text[movIdx+3 : movIdx+7])

		// Derive busCfgCycleOff dynamically from KernelBif funcTable siblings bound to the exact same slot.
		var (
			kbifFT   objSym
			kbifSlot uint32
			haveFT   bool
		)
		for _, r := range obj.textRelas {
			if r.offset < 7 || r.offset+4 > uint64(len(obj.text)) {
				continue
			}
			tva, ok := obj.resolveRelaTextTarget(r)
			if !ok || tva != fn.value {
				continue
			}
			if !bytes.Equal(obj.text[r.offset-7:r.offset-4], []byte{0x48, 0xc7, 0x87}) {
				continue
			}
			vfn, ok := obj.functionAt(r.offset)
			if !ok || vfn.size <= 0x800 {
				continue
			}
			kbifFT = vfn
			kbifSlot = le.Uint32(obj.text[r.offset-4 : r.offset])
			haveFT = true
			break
		}
		if !haveFT {
			continue
		}

		patSlot := make([]byte, 7)
		patSlot[0], patSlot[1], patSlot[2] = 0x48, 0xc7, 0x87
		le.PutUint32(patSlot[3:7], kbifSlot)

		sibOffs := make(map[uint32]struct{})
		ftEnd := int(kbifFT.value + kbifFT.size)
		for q := int(kbifFT.value); q+11 <= ftEnd; {
			idx := findInRange(obj.text, q, ftEnd, patSlot)
			if idx < 0 {
				break
			}
			q = idx + 1
			r, err := obj.relocAt(uint64(idx + 7))
			if err != nil {
				continue
			}
			tva, ok := obj.resolveRelaTextTarget(r)
			if !ok || tva == fn.value {
				continue
			}
			sfn, ok := obj.functionAt(tva)
			if !ok || sfn.size <= 0x40 {
				continue
			}
			scanEnd := int(sfn.value + sfn.size)
			if limit := int(sfn.value) + 0x50; scanEnd > limit {
				scanEnd = limit
			}
			sMov := findInRange(obj.text, int(sfn.value), scanEnd, movRdiRax)
			if sMov >= 0 && sMov+7 <= scanEnd {
				sibOffs[le.Uint32(obj.text[sMov+3:sMov+7])] = struct{}{}
			}
		}
		if len(sibOffs) != 1 {
			continue
		}
		var cycOff uint32
		for k := range sibOffs {
			cycOff = k
		}
		if cycOff == 0 || cycOff >= 0x10000 || curOff >= 0x10000 {
			continue
		}

		var oldD, newD [4]byte
		le.PutUint32(oldD[:], curOff)
		le.PutUint32(newD[:], cycOff)

		isPatched := curOff == cycOff
		var w int
		var ob, nb []byte
		if !isPatched && bytes.Equal(oldD[1:], newD[1:]) {
			w = 1
			ob = append([]byte(nil), oldD[:1]...)
			nb = append([]byte(nil), newD[:1]...)
		} else {
			w = 4
			ob = append([]byte(nil), oldD[:]...)
			nb = append([]byte(nil), newD[:]...)
		}

		if count == 0 {
			siteOff = uint64(movIdx + 3)
			width = w
			patched = isPatched
			oldBytes = ob
			newBytes = nb
		}
		count++
	}

	if count == 0 {
		return nil, fmt.Errorf("window: kbifCacheVFInfo_TU102 bus-config vtable slot (vf-count-cfg) not found in .text: %w", errNotFound)
	}
	if count > 1 {
		return nil, fmt.Errorf("unique: %d candidates for vf-count-cfg in .text (want 1)", count)
	}
	if err := checkNoRelocOverlap(obj, siteOff, width, "vf-count-cfg"); err != nil {
		return nil, err
	}

	out := &PatchSite{
		Name:       "vf-count-cfg",
		FileOffset: obj.textOff + siteOff,
		TextOffset: siteOff,
		Width:      width,
		Patched:    patched,
		OldBytes:   oldBytes,
		NewBytes:   newBytes,
	}
	fillSiteFunc(obj, out)
	return out, nil
}

// ------------------------------------------------------------ vgpu-live-migration

func locateLiveMigration(obj *relocObj) (*PatchSite, error) {
	rmFn, err := obj.findRMCTRLFunc(0x2080400a)
	if err != nil {
		return nil, fmt.Errorf("vgpu-live-migration: %w", err)
	}
	voltaShift := []byte{0x44, 0x89, 0xe2, 0xc1, 0xea, 0x10}

	var (
		siteOff  uint64
		patched  bool
		oldBytes []byte
		count    int
	)
	seen := make(map[uint64]bool)
	fnEnd := rmFn.value + rmFn.size

	for addr := rmFn.value; addr+5 <= fnEnd; addr++ {
		if obj.text[addr] != 0xe8 {
			continue
		}
		// Require a relocation or direct target inside a .text STT_FUNC.
		tva, ok := obj.resolveBranchTarget(addr, 1, 5)
		if !ok || seen[tva] {
			continue
		}
		tfn, ok := obj.functionAt(tva)
		if !ok || tfn.value != tva {
			continue
		}
		seen[tva] = true

		body := obj.text[tfn.value : tfn.value+tfn.size]
		idx := bytes.Index(body, voltaShift)
		if idx < 9 {
			continue
		}
		if body[idx-9] != 0xe8 || body[idx-4] != 0x84 || body[idx-3] != 0xc0 {
			continue
		}
		b0, b1 := body[idx-2], body[idx-1]
		isStock := b0 == 0x74 && int8(b1) > 0
		isPatched := b0 == 0x90 && b1 == 0x90
		if !isStock && !isPatched {
			continue
		}
		if count == 0 {
			siteOff = tfn.value + uint64(idx-2)
			patched = isPatched
			oldBytes = []byte{b0, b1}
		}
		count++
	}

	if count == 0 {
		return nil, fmt.Errorf("window: vgpuMgrCheckPgpuMigrationSupport branch (vgpu-live-migration) not found: %w", errNotFound)
	}
	if count > 1 {
		return nil, fmt.Errorf("unique: %d candidates for vgpu-live-migration (want 1)", count)
	}
	if err := checkNoRelocOverlap(obj, siteOff, 2, "vgpu-live-migration"); err != nil {
		return nil, err
	}

	out := &PatchSite{
		Name:       "vgpu-live-migration",
		FileOffset: obj.textOff + siteOff,
		TextOffset: siteOff,
		Width:      2,
		Patched:    patched,
		OldBytes:   oldBytes,
		NewBytes:   []byte{0x90, 0x90},
	}
	fillSiteFunc(obj, out)
	return out, nil
}

// ------------------------------------------------------------ dc-info-tesla (D1)

func locateDCInfoTeslaWithOff(obj *relocObj) (*PatchSite, uint32, error) {
	rmFn, err := obj.findRMCTRLFunc(0x20800102)
	if err != nil {
		return nil, 0, fmt.Errorf("dc-info-tesla: %w", err)
	}

	cands := []objSym{rmFn}
	seen := map[uint64]bool{rmFn.value: true}
	fnEnd := rmFn.value + rmFn.size
	for addr := rmFn.value; addr+5 <= fnEnd; addr++ {
		if obj.text[addr] != 0xe8 && obj.text[addr] != 0xe9 {
			continue
		}
		if !obj.hasPC32RelocAt(addr+1) && !(rmFn.size <= 0x20 && addr+5 == fnEnd && obj.text[addr] == 0xe9) {
			continue
		}
		tva, ok := obj.resolveBranchTarget(addr, 1, 5)
		if !ok || seen[tva] {
			continue
		}
		if cfn, ok := obj.functionAt(tva); ok && !seen[cfn.value] {
			seen[cfn.value] = true
			cands = append(cands, cfn)
		}
	}

	cmpIdx11 := []byte{0x83, 0xf8, 0x11, 0x0f, 0x85} // cmp $0x11, %eax; jne rel32
	nop6 := []byte{0x90, 0x90, 0x90, 0x90, 0x90, 0x90}

	var (
		siteOff  uint64
		width    int
		patched  bool
		oldBytes []byte
		newBytes []byte
		teslaOff uint32
		count    int
	)

	for _, cfn := range cands {
		body := obj.text[cfn.value : cfn.value+cfn.size]
		for pos := 0; pos+len(cmpIdx11)+12 <= len(body); {
			rel := bytes.Index(body[pos:], cmpIdx11)
			if rel < 0 {
				break
			}
			k := pos + rel
			pos = k + 1

			// Right after `cmp $0x11,%eax; jne rel32` (9 bytes): IS_VIRTUAL `cmpb $0, disp(%gpuReg)`.
			virtEnd, gpuReg, _, ok := parseCmpByteDisp32Zero(body, k+9)
			if !ok {
				continue
			}

			// Within [virtEnd, k+0x55): `movzbl <bIsTeslaOff>(%gpuReg), %eax` with 0x5000 <= disp < 0x6000.
			movLimit := k + 0x55
			if movLimit > len(body) {
				movLimit = len(body)
			}
			movEnd := -1
			var candTesla uint32
			for p := virtEnd; p < movLimit; p++ {
				end, reg, disp, ok := parseMovzxEaxByteDisp32(body, p)
				if ok && reg == gpuReg && disp >= 0x5000 && disp < 0x6000 {
					movEnd = end
					candTesla = disp
					break
				}
			}
			if movEnd < 0 {
				continue
			}

			// Within [movEnd, movEnd+0x30): `call` then `test %al,%al` (`84 c0`) followed by 6-byte jcc / patched form.
			testLimit := movEnd + 0x30
			if testLimit > len(body) {
				testLimit = len(body)
			}
			tPos := findInRange(body, movEnd, testLimit, []byte{0x84, 0xc0})
			if tPos < 0 || tPos+8 > len(body) {
				continue
			}
			hasCall := false
			for p := movEnd; p+5 <= tPos; p++ {
				if body[p] == 0xe8 && obj.hasPC32RelocAt(cfn.value+uint64(p+1)) {
					hasCall = true
					break
				}
			}
			if !hasCall {
				continue
			}

			jcc := tPos + 2
			var (
				w  int
				pt bool
				ob []byte
				nb []byte
			)
			switch {
			case body[jcc] == 0x0f && body[jcc+1] == 0x85:
				// R620 stock: jne rel32 -> nop; jmp rel32 (2B)
				w = 2
				pt = false
				ob = []byte{0x0f, 0x85}
				nb = []byte{0x90, 0xe9}
			case body[jcc] == 0x90 && body[jcc+1] == 0xe9:
				// R620 patched: nop; jmp rel32 (2B)
				w = 2
				pt = true
				ob = []byte{0x0f, 0x85}
				nb = []byte{0x90, 0xe9}
			case body[jcc] == 0x0f && body[jcc+1] == 0x84:
				// R580 stock: je rel32 -> 6x nop (6B)
				w = 6
				pt = false
				ob = append([]byte(nil), body[jcc:jcc+6]...)
				nb = append([]byte(nil), nop6...)
			case bytes.Equal(body[jcc:jcc+6], nop6):
				// R580 patched: 6x nop (6B)
				w = 6
				pt = true
				ob = append([]byte(nil), nop6...)
				nb = append([]byte(nil), nop6...)
			default:
				continue
			}

			if count == 0 {
				siteOff = cfn.value + uint64(jcc)
				width = w
				patched = pt
				oldBytes = ob
				newBytes = nb
				teslaOff = candTesla
			}
			count++
		}
	}

	if count == 0 {
		return nil, 0, fmt.Errorf("window: GET_INFO_V2 index 0x11 branch (dc-info-tesla) not found: %w", errNotFound)
	}
	if count > 1 {
		return nil, 0, fmt.Errorf("unique: %d candidates for dc-info-tesla (want 1)", count)
	}
	if err := checkNoRelocOverlap(obj, siteOff, width, "dc-info-tesla"); err != nil {
		return nil, 0, err
	}

	out := &PatchSite{
		Name:       "dc-info-tesla",
		FileOffset: obj.textOff + siteOff,
		TextOffset: siteOff,
		Width:      width,
		Patched:    patched,
		OldBytes:   oldBytes,
		NewBytes:   newBytes,
	}
	fillSiteFunc(obj, out)
	return out, teslaOff, nil
}

func locateDCInfoTesla(obj *relocObj) (*PatchSite, error) {
	site, _, err := locateDCInfoTeslaWithOff(obj)
	return site, err
}

// ------------------------------------------------------------ dc-bw-atomics (D2)

func locateDCBwAtomics(obj *relocObj) (*PatchSite, error) {
	_, teslaOff, err := locateDCInfoTeslaWithOff(obj)
	if err != nil {
		return nil, fmt.Errorf("dc-bw-atomics: %w", err)
	}
	stockPat := make([]byte, 15)
	copy(stockPat[0:6], []byte{0xf3, 0x0f, 0x1e, 0xfa, 0x80, 0xbf})
	binary.LittleEndian.PutUint32(stockPat[6:10], teslaOff)
	copy(stockPat[10:15], []byte{0x00, 0x0f, 0x95, 0xc0, 0xc3})

	mask := bytes.Repeat([]byte{0xff}, 15)
	m, err := findWindow("dc-bw-atomics", obj, []rowWindow{{code: stockPat, mask: mask}}, rowEdit{
		offset:  11,
		patched: []byte{0xb0, 0x01, 0x90},
	})
	if err != nil {
		return nil, err
	}
	site := makeWindowSite("dc-bw-atomics", obj, rowWindow{code: stockPat, mask: mask}, rowEdit{
		offset:  11,
		patched: []byte{0xb0, 0x01, 0x90},
	}, m)
	if err := checkNoRelocOverlap(obj, site.TextOffset, site.Width, site.Name); err != nil {
		return nil, err
	}
	return site, nil
}

// ------------------------------------------------------------ dc-bw-cto (D2b)
// NOPs the gpuIsGeforceBranded early-return branch (`75 <rel8>` -> `90 90`) in
// kbifUpdateCplToWar5656465_GB202 (introduced in R580.178.04+ and all R620+)
// so Blackwell widens PCIe DevCtl2[3:0] completion timeout to rangeC (260-900 ms).

func locateDCBwCto(obj *relocObj) (*PatchSite, error) {
	_, teslaOff, err := locateDCInfoTeslaWithOff(obj)
	if err != nil {
		return nil, fmt.Errorf("dc-bw-cto: %w", err)
	}
	if teslaOff < 6 {
		return nil, fmt.Errorf("dc-bw-cto: invalid bIsTesla offset 0x%x", teslaOff)
	}
	geforceOff := teslaOff - 6

	prefix := make([]byte, 27)
	copy(prefix[0:12], []byte{
		0xf3, 0x0f, 0x1e, 0xfa, // endbr64
		0x41, 0x54, // push %r12
		0x48, 0x83, 0xed, 0x10, // sub $0x10, %rbp
		0x80, 0xbf, // cmpb $0x0, <bIsGeforce>(%rdi)
	})
	binary.LittleEndian.PutUint32(prefix[12:16], geforceOff)
	copy(prefix[16:27], []byte{
		0x00,
		0x49, 0x89, 0xfc, // mov %rdi, %r12
		0xc7, 0x45, 0x0c, 0x00, 0x00, 0x00, 0x00, // movl $0x0, 0xc(%rbp)
	})
	postCfg := []byte{0x48, 0x8d, 0x55, 0x0c, 0xbe, 0x88, 0x00, 0x00, 0x00} // lea 0xc(%rbp),%rdx; mov $0x88,%esi
	testCto := []byte{0xf6, 0xc2, 0x0f}                                     // test $0xf, %dl
	orRangeC := []byte{0x83, 0xca, 0x09}                                    // or $0x9, %edx

	var (
		siteOff  uint64
		patched  bool
		oldBytes []byte
		count    int
	)

	for pos := 0; pos+len(prefix)+18 <= len(obj.text); {
		rel := bytes.Index(obj.text[pos:], prefix)
		if rel < 0 {
			break
		}
		i := pos + rel
		pos = i + 1
		j := i + len(prefix)
		if j+18 > len(obj.text) {
			break
		}
		b0, b1 := obj.text[j], obj.text[j+1]
		isStock := b0 == 0x75 && int8(b1) > 0
		isPatched := b0 == 0x90 && b1 == 0x90
		if !isStock && !isPatched {
			continue
		}
		// Immediately after the 2B branch: mov <rdOff>(%rdi), %rax; lea 0xc(%rbp), %rdx; mov $0x88, %esi
		if !bytes.Equal(obj.text[j+2:j+5], []byte{0x48, 0x8b, 0x87}) ||
			!bytes.Equal(obj.text[j+9:j+18], postCfg) {
			continue
		}
		fn, ok := obj.functionAt(uint64(j))
		if !ok {
			continue
		}
		fnEnd := int(fn.value + fn.size)
		if isStock {
			tgt := j + 2 + int(int8(b1))
			if tgt < int(fn.value) || tgt >= fnEnd {
				continue
			}
		}
		tailHi := j + 80
		if tailHi > fnEnd {
			tailHi = fnEnd
		}
		if tailHi > len(obj.text) {
			tailHi = len(obj.text)
		}
		tail := obj.text[j+18 : tailHi]
		if !bytes.Contains(tail, testCto) || !bytes.Contains(tail, orRangeC) {
			continue
		}
		if count == 0 {
			siteOff = uint64(j)
			patched = isPatched
			oldBytes = []byte{b0, b1}
		}
		count++
	}

	if count == 0 {
		return nil, fmt.Errorf("window: kbifUpdateCplToWar5656465_GB202 branch (dc-bw-cto) not found in .text: %w", errNotFound)
	}
	if count > 1 {
		return nil, fmt.Errorf("unique: %d candidates for dc-bw-cto in .text (want 1)", count)
	}
	if err := checkNoRelocOverlap(obj, siteOff, 2, "dc-bw-cto"); err != nil {
		return nil, err
	}

	out := &PatchSite{
		Name:       "dc-bw-cto",
		FileOffset: obj.textOff + siteOff,
		TextOffset: siteOff,
		Width:      2,
		Patched:    patched,
		OldBytes:   oldBytes,
		NewBytes:   []byte{0x90, 0x90},
	}
	fillSiteFunc(obj, out)
	return out, nil
}

// ------------------------------------------------------------ dc-brand-quadro (D3)

func locateDCBrandQuadro(obj *relocObj) (*PatchSite, error) {
	_, teslaOff, err := locateDCInfoTeslaWithOff(obj)
	if err != nil {
		return nil, fmt.Errorf("dc-brand-quadro: %w", err)
	}
	if teslaOff < 5 {
		return nil, fmt.Errorf("dc-brand-quadro: invalid bIsTesla offset 0x%x", teslaOff)
	}
	qOff := teslaOff - 5
	nvsOff := teslaOff - 2

	stockPat := make([]byte, 21)
	copy(stockPat[0:4], []byte{0x41, 0x80, 0xbc, 0x24})
	binary.LittleEndian.PutUint32(stockPat[4:8], qOff)
	copy(stockPat[8:12], []byte{0x00, 0x0f, 0x95, 0xc3})
	copy(stockPat[12:16], []byte{0x41, 0x80, 0xbc, 0x24})
	binary.LittleEndian.PutUint32(stockPat[16:20], nvsOff)
	stockPat[20] = 0x00

	mask := bytes.Repeat([]byte{0xff}, len(stockPat))
	edit := rowEdit{offset: 9, patched: []byte{0xb3, 0x01, 0x90}}
	m, err := findWindow("dc-brand-quadro", obj, []rowWindow{{code: stockPat, mask: mask}}, edit)
	if err != nil {
		return nil, err
	}
	site := makeWindowSite("dc-brand-quadro", obj, rowWindow{code: stockPat, mask: mask}, edit, m)
	if err := checkNoRelocOverlap(obj, site.TextOffset, site.Width, site.Name); err != nil {
		return nil, err
	}
	return site, nil
}

// ------------------------------------------------------------ dc-gr-ws-caps (D4)
// Unconditionally takes the workstation OBJGR branch (`0f 85` -> `90 e9`) in
// grStatePreInitLocked so bare-metal host OpenGL gets MAXCLIPS=8 and clears the
// hardware FE_BUNDLE GeForce CAD throttle (0x9e1e1e00/0x0c0c1838) without
// mutating global pGpu->bIsQuadro, AND patches the 1-byte immediate in
// grInitCaps (`83 c8 06` -> `83 c8 02`) so grCaps.capsTbl[1] bit 2 (0x04) stays
// clear on bare-metal host OpenGL (preventing libnvidia-glcore's 311 ms
// DELAY(0x1A24) stalls while keeping MAXCLIPS=8, AA_POLYS bit 3, !GEFORCE_GENERIC,
// and the FE_BUNDLE path intact).

func locateDCGrWsCaps(obj *relocObj) (*PatchSite, error) {
	_, teslaOff, err := locateDCInfoTeslaWithOff(obj)
	if err != nil {
		return nil, fmt.Errorf("dc-gr-ws-caps: %w", err)
	}
	if teslaOff < 7 {
		return nil, fmt.Errorf("dc-gr-ws-caps: invalid bIsTesla offset 0x%x", teslaOff)
	}
	le := binary.LittleEndian
	qOff := teslaOff - 5
	titanOff := teslaOff - 7

	qCmp := make([]byte, 9)
	copy(qCmp[0:4], []byte{0x41, 0x80, 0xbc, 0x24})
	le.PutUint32(qCmp[4:8], qOff)
	qCmp[8] = 0x00

	tCmp := make([]byte, 9)
	copy(tCmp[0:4], []byte{0x41, 0x80, 0xbc, 0x24})
	le.PutUint32(tCmp[4:8], titanOff)
	tCmp[8] = 0x00

	mov101 := []byte{0xb9, 0x01, 0x01, 0x00, 0x00} // mov $0x101, %ecx

	var (
		siteOff      uint64
		patched      bool
		geforceGrOff uint32
		count        int
	)

	for pos := 0; pos+41 <= len(obj.text); {
		rel := bytes.Index(obj.text[pos:], qCmp)
		if rel < 0 {
			break
		}
		i := pos + rel
		pos = i + 1
		j := i + 9
		if j+32 > len(obj.text) {
			break
		}
		b0, b1 := obj.text[j], obj.text[j+1]
		isStock := b0 == 0x0f && b1 == 0x85
		isPatched := b0 == 0x90 && b1 == 0xe9
		if !isStock && !isPatched {
			continue
		}
		// Fallthrough: movb $0x1, disp(%rbx); movl $0x1, <maxClips>(%rbx); cmpb $0x0, <bIsTitan>(%r12)
		if obj.text[j+6] != 0xc6 || obj.text[j+7] != 0x83 || obj.text[j+12] != 0x01 {
			continue
		}
		if obj.text[j+13] != 0xc7 || obj.text[j+14] != 0x83 ||
			!bytes.Equal(obj.text[j+19:j+23], []byte{0x01, 0x00, 0x00, 0x00}) {
			continue
		}
		if !bytes.Equal(obj.text[j+23:j+32], tCmp) {
			continue
		}
		fn, ok := obj.functionAt(uint64(j))
		if !ok {
			continue
		}
		rel32 := int32(le.Uint32(obj.text[j+2 : j+6]))
		tgt := int64(j) + 6 + int64(rel32)
		fnEnd := int64(fn.value + fn.size)
		if tgt < int64(fn.value) || tgt >= fnEnd {
			continue
		}
		tgtEnd := tgt + 32
		if tgtEnd > fnEnd {
			tgtEnd = fnEnd
		}
		if tgtEnd > int64(len(obj.text)) {
			tgtEnd = int64(len(obj.text))
		}
		var maxClips8 [10]byte
		maxClips8[0], maxClips8[1] = 0xc7, 0x83
		copy(maxClips8[2:6], obj.text[j+15:j+19])
		maxClips8[6] = 0x08
		tblock := obj.text[tgt:tgtEnd]
		if !bytes.Contains(tblock, maxClips8[:]) || !bytes.Contains(tblock, mov101) {
			continue
		}
		if count == 0 {
			siteOff = uint64(j)
			patched = isPatched
			geforceGrOff = le.Uint32(obj.text[j+8 : j+12])
		}
		count++
	}

	if count == 0 {
		return nil, fmt.Errorf("window: OBJGR workstation MAXCLIPS/caps branch (dc-gr-ws-caps) not found in .text: %w", errNotFound)
	}
	if count > 1 {
		return nil, fmt.Errorf("unique: %d candidates for dc-gr-ws-caps in .text (want 1)", count)
	}
	if err := checkNoRelocOverlap(obj, siteOff, 2, "dc-gr-ws-caps"); err != nil {
		return nil, err
	}

	// Sub-site (dc-gr-ws-caps-nocaps4): 1-byte immediate edit in grInitCaps
	// (`83 c8 06` -> `83 c8 02`) so capsTbl[1] bit 2 (0x04) stays clear on
	// bare-metal host OpenGL while pGr_quadro_off stays 1 for the FE_BUNDLE path.
	// 29-byte structural anchor:
	//   0f b6 45 0a              movzbl 0xa(%rbp), %eax
	//   66 81 4d 09 b0 02        orw    $0x2b0, 0x9(%rbp)
	//   89 c2                    mov    %eax, %edx
	//   83 ca 02                 or     $0x2, %edx
	//   80 bb ?? ?? 00 00 00     cmpb   $0x0, <pGr_quadro_off>(%rbx)
	//   74 05                    je     +5
	//   83 c8 [06->02]           or     $0x6, %eax -> or $0x2, %eax
	//   89 c2                    mov    %eax, %edx
	nocapsPrefix := []byte{
		0x0f, 0xb6, 0x45, 0x0a,
		0x66, 0x81, 0x4d, 0x09, 0xb0, 0x02,
		0x89, 0xc2,
		0x83, 0xca, 0x02,
		0x80, 0xbb,
	}
	nocapsMid := []byte{0x00, 0x00, 0x00, 0x74, 0x05, 0x83, 0xc8}
	nocapsSuffix := []byte{0x89, 0xc2}

	var (
		nocapsOff     uint64
		nocapsPatched bool
		nocapsCount   int
	)
	for pos := 0; pos+29 <= len(obj.text); {
		rel := bytes.Index(obj.text[pos:], nocapsPrefix)
		if rel < 0 {
			break
		}
		i := pos + rel
		pos = i + 1
		if i+29 > len(obj.text) {
			break
		}
		if !bytes.Equal(obj.text[i+19:i+26], nocapsMid) || !bytes.Equal(obj.text[i+27:i+29], nocapsSuffix) {
			continue
		}
		disp := le.Uint32(obj.text[i+17 : i+21])
		if geforceGrOff >= 2 && disp != geforceGrOff-2 {
			continue
		}
		imm := obj.text[i+26]
		if imm != 0x06 && imm != 0x02 {
			continue
		}
		if nocapsCount == 0 {
			nocapsOff = uint64(i + 26)
			nocapsPatched = imm == 0x02
		}
		nocapsCount++
	}
	if nocapsCount == 0 {
		return nil, fmt.Errorf("window: grInitCaps capsTbl[1] bit-2 immediate (dc-gr-ws-caps-nocaps4) not found in .text: %w", errNotFound)
	}
	if nocapsCount > 1 {
		return nil, fmt.Errorf("unique: %d candidates for dc-gr-ws-caps-nocaps4 in .text (want 1)", nocapsCount)
	}
	if err := checkNoRelocOverlap(obj, nocapsOff, 1, "dc-gr-ws-caps-nocaps4"); err != nil {
		return nil, err
	}
	if patched != nocapsPatched {
		return nil, fmt.Errorf("dc-gr-ws-caps: inconsistent patch state (W1 patched=%v, grInitCaps nocaps4 patched=%v)", patched, nocapsPatched)
	}

	extra := []PatchSite{
		{
			Name:       "dc-gr-ws-caps-nocaps4",
			FileOffset: obj.textOff + nocapsOff,
			TextOffset: nocapsOff,
			Width:      1,
			Patched:    nocapsPatched,
			OldBytes:   []byte{0x06},
			NewBytes:   []byte{0x02},
		},
	}
	fillSiteFunc(obj, &extra[0])

	out := &PatchSite{
		Name:       "dc-gr-ws-caps",
		FileOffset: obj.textOff + siteOff,
		TextOffset: siteOff,
		Width:      2,
		Patched:    patched,
		OldBytes:   []byte{0x0f, 0x85},
		NewBytes:   []byte{0x90, 0xe9},
		extraSites: extra,
	}
	fillSiteFunc(obj, out)
	return out, nil
}

// ------------------------------------------------------------ dc-w2-present-pace (W2)
// NOPs the 2-byte `je rel8` (`74 xx` -> `90 90`) on `pGpu->bIsQuadro` inside
// the OBJGR Quadro hardware register HAL dispatcher (_nv027152rm on R620 /
// _nv031583rm on R580) so GPCS+0x800[21] and aperture-4+0x10[23] execute on
// Ampere, Ada, and Blackwell without mutating global pGpu->bIsQuadro.
//
// Structural anchor (zero hardcoded struct offsets):
//   - qOff = teslaOff - 5 dynamically derived from locateDCInfoTeslaWithOff
//   - cmpb $0x0, <qOff>(%r13|%r14)            [41 80 (bd|be) <qOff:4> 00]
//   - [74 <disp1> | 90 90]                    [2B site]
//   - cmpb $0x0, <isVirtOff>(same_reg)        [41 80 (same) <vOff:4> 00]
//   - jne <disp2>                             [75 <disp2>], same target as je <disp1> when stock
//   - cmpb $0x0, <grFlagOff>(%r12)            [41 80 bc 24 <disp32> 00]
//   - Enclosing function contains `movabs $0xffffffff00000001, %rax` before the branch.

func locateDCW2PresentPace(obj *relocObj) (*PatchSite, error) {
	_, teslaOff, err := locateDCInfoTeslaWithOff(obj)
	if err != nil {
		return nil, fmt.Errorf("dc-w2-present-pace: %w", err)
	}
	if teslaOff < 5 {
		return nil, fmt.Errorf("dc-w2-present-pace: invalid bIsTesla offset 0x%x", teslaOff)
	}
	qOff := teslaOff - 5
	le := binary.LittleEndian

	var qOffBytes [4]byte
	le.PutUint32(qOffBytes[:], qOff)
	movabsAnchor := []byte{0x48, 0xb8, 0x01, 0x00, 0x00, 0x00, 0xff, 0xff, 0xff, 0xff}

	var (
		siteOff  uint64
		patched  bool
		oldBytes []byte
		count    int
	)

	for pos := 0; pos+26 <= len(obj.text); {
		rel := bytes.Index(obj.text[pos:], qOffBytes[:])
		if rel < 0 {
			break
		}
		offPos := pos + rel
		pos = offPos + 1
		if offPos+26 > len(obj.text) {
			break
		}
		if offPos < 3 {
			continue
		}
		i := offPos - 3
		// cmpb $0x0, <qOff>(%r13|%r14) -> 41 80 (bd|be) <qOff:4> 00
		if obj.text[i] != 0x41 || obj.text[i+1] != 0x80 || (obj.text[i+2] != 0xbd && obj.text[i+2] != 0xbe) || obj.text[i+7] != 0x00 {
			continue
		}
		regModRM := obj.text[i+2]
		j := i + 8 // 2-byte branch site
		b0, b1 := obj.text[j], obj.text[j+1]
		isStock := b0 == 0x74 && int8(b1) > 0
		isPatched := b0 == 0x90 && b1 == 0x90
		if !isStock && !isPatched {
			continue
		}
		// Immediately followed by !IS_VIRTUAL check on the exact same GPU register:
		// 41 80 <regModRM> <isVirtOff:4> 00  75 <disp2>
		if obj.text[j+2] != 0x41 || obj.text[j+3] != 0x80 || obj.text[j+4] != regModRM ||
			obj.text[j+9] != 0x00 || obj.text[j+10] != 0x75 {
			continue
		}
		d2 := int8(obj.text[j+11])
		if d2 <= 0 {
			continue
		}
		if isStock {
			tgt1 := j + 2 + int(int8(b1))
			tgt2 := j + 12 + int(d2)
			if tgt1 != tgt2 {
				continue
			}
		}
		// Immediately followed by `cmpb $0x0, <disp32>(%r12)` (`41 80 bc 24 <disp32> 00`).
		if !bytes.Equal(obj.text[j+12:j+16], []byte{0x41, 0x80, 0xbc, 0x24}) || obj.text[j+20] != 0x00 {
			continue
		}
		fn, ok := obj.functionAt(uint64(j))
		if !ok || uint64(i) <= fn.value {
			continue
		}
		if !bytes.Contains(obj.text[fn.value:uint64(i)], movabsAnchor) {
			continue
		}
		if count == 0 {
			siteOff = uint64(j)
			patched = isPatched
			oldBytes = []byte{b0, b1}
		}
		count++
	}

	if count == 0 {
		return nil, fmt.Errorf("window: OBJGR Quadro HW HAL branch (dc-w2-present-pace) not found in .text: %w", errNotFound)
	}
	if count > 1 {
		return nil, fmt.Errorf("unique: %d candidates for dc-w2-present-pace in .text (want 1)", count)
	}
	if err := checkNoRelocOverlap(obj, siteOff, 2, "dc-w2-present-pace"); err != nil {
		return nil, err
	}

	out := &PatchSite{
		Name:       "dc-w2-present-pace",
		FileOffset: obj.textOff + siteOff,
		TextOffset: siteOff,
		Width:      2,
		Patched:    patched,
		OldBytes:   oldBytes,
		NewBytes:   []byte{0x90, 0x90},
	}
	fillSiteFunc(obj, out)
	return out, nil
}

// ------------------------------------------------------------ dc-nvenc-unlimited (D5)
// Patches the RMCTRL 0x20808165 handler (bNvencUnlimited) from
// `movzbl <bNvencUnlimited>(%rax), %eax` (`0f b6 80 <disp32>`) to
// `mov $0x1, %al; nop*5` (`b0 01 90 90 90 90 90`), lifting the consumer
// concurrent NVENC session cap (12 on R620, 8 on R580) without mutating
// internal pGpu->bIsTesla. Anchored dynamically by RMCTRL 0x20808165 in .rodata.

func locateDCNvencUnlimited(obj *relocObj) (*PatchSite, error) {
	fn, err := obj.findRMCTRLFunc(0x20808165)
	if err != nil {
		return nil, fmt.Errorf("dc-nvenc-unlimited: %w", err)
	}
	const (
		siteOffInFn = 18
		siteWidth   = 7
	)
	if fn.size < siteOffInFn+siteWidth+5 {
		return nil, fmt.Errorf("dc-nvenc-unlimited: handler %s too small (%d bytes)", fn.name, fn.size)
	}
	body := obj.text[fn.value : fn.value+fn.size]
	// Verify exact function skeleton (zero hardcoded struct offsets):
	//   +0:  f3 0f 1e fa              endbr64
	//   +4:  48 8b 87 <disp32>        mov <pSubdev->pGpu>(%rdi), %rax
	//   +11: 48 8b 80 <disp32>        mov <pGpu>(%rax), %rax
	//   +18: 0f b6 80 <disp32>        movzbl <bNvencUnlimited>(%rax), %eax  [7B site]
	//        OR b0 01 90 90 90 90 90  mov $0x1, %al; nop*5
	//   +25: 88 06 31 c0 c3           mov %al, (%rsi); xor %eax, %eax; ret
	if !bytes.Equal(body[0:4], []byte{0xf3, 0x0f, 0x1e, 0xfa}) ||
		!bytes.Equal(body[4:7], []byte{0x48, 0x8b, 0x87}) ||
		!bytes.Equal(body[11:14], []byte{0x48, 0x8b, 0x80}) ||
		!bytes.Equal(body[25:30], []byte{0x88, 0x06, 0x31, 0xc0, 0xc3}) {
		return nil, fmt.Errorf("window: RMCTRL 0x20808165 handler %s does not match expected bNvencUnlimited skeleton: %w", fn.name, errNotFound)
	}

	wantNew := []byte{0xb0, 0x01, 0x90, 0x90, 0x90, 0x90, 0x90}
	win := body[siteOffInFn : siteOffInFn+siteWidth]
	isStock := bytes.Equal(win[0:3], []byte{0x0f, 0xb6, 0x80})
	isPatched := bytes.Equal(win, wantNew)
	if !isStock && !isPatched {
		return nil, fmt.Errorf("window: RMCTRL 0x20808165 site in %s has unexpected bytes %x: %w", fn.name, win, errNotFound)
	}

	siteOff := fn.value + siteOffInFn
	if err := checkNoRelocOverlap(obj, siteOff, siteWidth, "dc-nvenc-unlimited"); err != nil {
		return nil, err
	}

	out := &PatchSite{
		Name:       "dc-nvenc-unlimited",
		FileOffset: obj.textOff + siteOff,
		TextOffset: siteOff,
		Width:      siteWidth,
		Patched:    isPatched,
		OldBytes:   append([]byte(nil), win...),
		NewBytes:   wantNew,
	}
	fillSiteFunc(obj, out)
	return out, nil
}

// ------------------------------------------------------------ dc-cuda-p0-clocks (D6)
// Patches the 1-byte `je` -> `jmp` (`74` -> `eb`) after `testb $0x80, 0x38(%rax)`
// (PSTATE_FLAG_CUDA_SAFE) in OBJPERF's CUDA-limit P-state scan (_nv046123rm on
// R620 / _nv050366rm on R580), leaving maxPstateIndex at PERF_PSTATE_INDEX_INVALID
// (0xb) identically to datacenter/Quadro VBIOSes so CUDA runs at full P0 MCLK
// while preserving idle P8 and all thermal/power caps.
//
// Structural anchor (zero hardcoded struct offsets):
//   f6 40 38 80             testb  $0x80, 0x38(%rax)
//   [74|eb] <disp8<0>       je/jmp loop_head  (target == `41 80 7d 00 00`) [1B site]
//   0f b6 40 3c             movzbl 0x3c(%rax), %eax
//   89 83 <maxPstateOff:4>  mov    %eax, <maxPstateOff>(%rbx)
//   41 80 7d 00 00          cmpb   $0x0, 0x0(%r13)
//   75 <disp2<0>            jne    loop_body

func locateDCCudaP0Clocks(obj *relocObj) (*PatchSite, error) {
	testFlag := []byte{0xf6, 0x40, 0x38, 0x80}
	movPstate := []byte{0x0f, 0xb6, 0x40, 0x3c, 0x89, 0x83}
	loopCmp := []byte{0x41, 0x80, 0x7d, 0x00, 0x00}

	var (
		siteOff uint64
		patched bool
		count   int
	)

	for pos := 0; pos+23 <= len(obj.text); {
		rel := bytes.Index(obj.text[pos:], testFlag)
		if rel < 0 {
			break
		}
		i := pos + rel
		pos = i + 1
		if i+23 > len(obj.text) {
			break
		}
		op := obj.text[i+4]
		if op != 0x74 && op != 0xeb {
			continue
		}
		disp1 := int8(obj.text[i+5])
		if disp1 >= 0 {
			continue
		}
		if !bytes.Equal(obj.text[i+6:i+12], movPstate) {
			continue
		}
		if !bytes.Equal(obj.text[i+16:i+21], loopCmp) {
			continue
		}
		if obj.text[i+21] != 0x75 || int8(obj.text[i+22]) >= 0 {
			continue
		}
		// Verify backward branch target lands on the loop-head `cmpb $0x0, 0x0(%r13)`.
		loopHead := (i + 6) + int(disp1)
		if loopHead < 0 || loopHead+len(loopCmp) > len(obj.text) ||
			!bytes.Equal(obj.text[loopHead:loopHead+len(loopCmp)], loopCmp) {
			continue
		}
		if count == 0 {
			siteOff = uint64(i + 4)
			patched = op == 0xeb
		}
		count++
	}

	if count == 0 {
		return nil, fmt.Errorf("window: OBJPERF PSTATE_FLAG_CUDA_SAFE branch (dc-cuda-p0-clocks) not found in .text: %w", errNotFound)
	}
	if count > 1 {
		return nil, fmt.Errorf("unique: %d candidates for dc-cuda-p0-clocks in .text (want 1)", count)
	}
	if err := checkNoRelocOverlap(obj, siteOff, 1, "dc-cuda-p0-clocks"); err != nil {
		return nil, err
	}

	out := &PatchSite{
		Name:       "dc-cuda-p0-clocks",
		FileOffset: obj.textOff + siteOff,
		TextOffset: siteOff,
		Width:      1,
		Patched:    patched,
		OldBytes:   []byte{0x74},
		NewBytes:   []byte{0xeb},
	}
	fillSiteFunc(obj, out)
	return out, nil
}

// ------------------------------------------------------------ mig-gpu-prop (M1)

func locateMIGGpuProp(obj *relocObj) (*PatchSite, error) {
	le := binary.LittleEndian
	var (
		siteOff  uint64
		width    int
		patched  bool
		oldBytes []byte
		newBytes []byte
		count    int
	)

	// R620 form: `89 d1 be <imm32> 83 e1 1f 48 d3 ee 83 e6 01 40 88 b7 <prop:4>`
	anc620 := []byte{0x83, 0xe1, 0x1f, 0x48, 0xd3, 0xee, 0x83, 0xe6, 0x01, 0x40, 0x88, 0xb7}
	for pos := 7; pos+len(anc620)+4 <= len(obj.text); {
		rel := bytes.Index(obj.text[pos:], anc620)
		if rel < 0 {
			break
		}
		i := pos + rel
		if i+len(anc620)+4 > len(obj.text) {
			break
		}
		pos = i + 1
		if !bytes.Equal(obj.text[i-7:i-4], []byte{0x89, 0xd1, 0xbe}) {
			continue
		}
		prop := le.Uint32(obj.text[i+12 : i+16])
		winHi := i + 110
		if winHi > len(obj.text) {
			winHi = len(obj.text)
		}
		win := obj.text[i+16 : winHi]
		var cor1 [12]byte
		copy(cor1[0:7], []byte{0xbe, 0xfe, 0x00, 0x00, 0x00, 0xc6, 0x87})
		le.PutUint32(cor1[7:11], prop+2)
		cor1[11] = 0x00
		var cor2 [4]byte
		le.PutUint32(cor2[:], prop+3)
		if !bytes.Contains(win, cor1[:]) || !bytes.Contains(win, cor2[:]) {
			continue
		}
		pva := i - 4
		b := obj.text[pva]
		if b != 0x07 && b != 0xff {
			continue
		}
		if count == 0 {
			siteOff = uint64(pva)
			width = 1
			patched = b == 0xff
			oldBytes = []byte{0x07}
			newBytes = []byte{0xff}
		}
		count++
	}

	// R580 form: `41 b8 <imm32> 49 d3 e8 41 83 e0 01 44 88 87 <prop:4>`
	anc580 := []byte{0x49, 0xd3, 0xe8, 0x41, 0x83, 0xe0, 0x01, 0x44, 0x88, 0x87}
	for pos := 6; pos+len(anc580)+4 <= len(obj.text); {
		rel := bytes.Index(obj.text[pos:], anc580)
		if rel < 0 {
			break
		}
		i := pos + rel
		if i+len(anc580)+4 > len(obj.text) {
			break
		}
		pos = i + 1
		if obj.text[i-6] != 0x41 || obj.text[i-5] != 0xb8 {
			continue
		}
		prop := le.Uint32(obj.text[i+10 : i+14])
		winHi := i + 130
		if winHi > len(obj.text) {
			winHi = len(obj.text)
		}
		win := obj.text[i+14 : winHi]
		var corProp3 [4]byte
		le.PutUint32(corProp3[:], prop+3)
		if !bytes.Contains(win, []byte{0xe0, 0x0f, 0x00, 0x00}) || !bytes.Contains(win, corProp3[:]) {
			continue
		}
		pva := i - 4
		lo16 := le.Uint16(obj.text[pva : pva+2])
		if lo16 != 0x0066 && lo16 != 0x0fe6 {
			continue
		}
		if count == 0 {
			siteOff = uint64(pva)
			width = 2
			patched = lo16 == 0x0fe6
			oldBytes = []byte{0x66, 0x00}
			newBytes = []byte{0xe6, 0x0f}
		}
		count++
	}

	if count == 0 {
		return nil, fmt.Errorf("window: PDB_PROP_GPU_MIG_SUPPORTED chip mask (mig-gpu-prop) not found in .text: %w", errNotFound)
	}
	if count > 1 {
		return nil, fmt.Errorf("unique: %d candidates for mig-gpu-prop in .text (want 1)", count)
	}
	if err := checkNoRelocOverlap(obj, siteOff, width, "mig-gpu-prop"); err != nil {
		return nil, err
	}

	out := &PatchSite{
		Name:       "mig-gpu-prop",
		FileOffset: obj.textOff + siteOff,
		TextOffset: siteOff,
		Width:      width,
		Patched:    patched,
		OldBytes:   oldBytes,
		NewBytes:   newBytes,
	}
	fillSiteFunc(obj, out)
	return out, nil
}

// ------------------------------------------------------------ mig-validate (M2)

func locateMIGValidate(obj *relocObj) (*PatchSite, error) {
	prefix := []byte{0x8b, 0x55, 0x0c, 0x31, 0xc0, 0x85, 0xd2}
	testRbxJe := []byte{0x48, 0x85, 0xdb, 0x74}
	movEax1 := []byte{0xb8, 0x01, 0x00, 0x00, 0x00}

	var (
		siteOff  uint64
		patched  bool
		oldBytes []byte
		newBytes []byte
		count    int
	)

	for pos := 0; pos+14 <= len(obj.text); {
		rel := bytes.Index(obj.text[pos:], prefix)
		if rel < 0 {
			break
		}
		i := pos + rel
		pos = i + 1
		if i+14 > len(obj.text) {
			break
		}
		if !bytes.Equal(obj.text[i+9:i+13], testRbxJe) {
			continue
		}
		op := obj.text[i+7]
		if op != 0x75 && op != 0xeb {
			continue
		}
		jeDisp := int8(obj.text[i+13])
		ret1VA := (i + 14) + int(jeDisp)
		if ret1VA < 0 || ret1VA+12 > len(obj.text) {
			continue
		}
		if !bytes.Contains(obj.text[ret1VA:ret1VA+12], movEax1) {
			continue
		}
		pva := i + 7
		jmpDisp := ret1VA - (pva + 2)
		if jmpDisp <= 0 || jmpDisp > 0x7f {
			continue
		}
		wantNew := []byte{0xeb, byte(jmpDisp)}
		if op == 0xeb && obj.text[pva+1] != byte(jmpDisp) {
			continue
		}
		if count == 0 {
			siteOff = uint64(pva)
			patched = op == 0xeb
			oldBytes = append([]byte(nil), obj.text[pva:pva+2]...)
			newBytes = wantNew
		}
		count++
	}

	if count == 0 {
		return nil, fmt.Errorf("window: gpuValidateMIGSupport_GB202 fuse branch (mig-validate) not found in .text: %w", errNotFound)
	}
	if count > 1 {
		return nil, fmt.Errorf("unique: %d candidates for mig-validate in .text (want 1)", count)
	}
	if err := checkNoRelocOverlap(obj, siteOff, 2, "mig-validate"); err != nil {
		return nil, err
	}

	out := &PatchSite{
		Name:       "mig-validate",
		FileOffset: obj.textOff + siteOff,
		TextOffset: siteOff,
		Width:      2,
		Patched:    patched,
		OldBytes:   oldBytes,
		NewBytes:   newBytes,
	}
	fillSiteFunc(obj, out)
	return out, nil
}

// ------------------------------------------------------------ mig-skyline (M3)

func locateMIGSkyline(obj *relocObj) (*PatchSite, error) {
	le := binary.LittleEndian
	var (
		siteOff  uint64
		width    int
		patched  bool
		oldBytes []byte
		newBytes []byte
		count    int
	)

	// R620 form: `48 89 87 <prev:4> b8 (06|3e) 00 00 00 48 c7 c2 00 00 00`
	tail620 := []byte{0x00, 0x00, 0x00, 0x48, 0xc7, 0xc2, 0x00, 0x00, 0x00}
	for pos := 0; pos+25 <= len(obj.text); {
		rel := bytes.Index(obj.text[pos:], []byte{0x48, 0x89, 0x87})
		if rel < 0 {
			break
		}
		i := pos + rel
		pos = i + 1
		if i+25 > len(obj.text) {
			break
		}
		if obj.text[i+7] != 0xb8 || !bytes.Equal(obj.text[i+9:i+18], tail620) {
			continue
		}
		imm := obj.text[i+8]
		if imm != 0x06 && imm != 0x3e {
			continue
		}
		prevSlot := le.Uint32(obj.text[i+3 : i+7])
		var nxtPat [5]byte
		nxtPat[0] = 0x87
		le.PutUint32(nxtPat[1:5], prevSlot+8)
		hi := i + 60
		if hi > len(obj.text) {
			hi = len(obj.text)
		}
		if !bytes.Contains(obj.text[i+18:hi], nxtPat[:]) {
			continue
		}
		if count == 0 {
			siteOff = uint64(i + 8)
			width = 1
			patched = imm == 0x3e
			oldBytes = []byte{0x06}
			newBytes = []byte{0x3e}
		}
		count++
	}

	// Only fall back to R580 form when R620 bitmask form is absent (avoids matching
	// unrelated funcTable branches on R620+).
	if count == 0 {
		// R580 form: `48 89 (b7|87) <prev:4> 48 85 c0 (0f 85 | 90 e9) <rel32> 48 c7 87 <prev+8:4>`
		for pos := 7; pos+16 <= len(obj.text); {
			rel := bytes.Index(obj.text[pos:], []byte{0x48, 0x85, 0xc0})
			if rel < 0 {
				break
			}
			i := pos + rel
			pos = i + 1
			if i+16 > len(obj.text) {
				break
			}
			isStock := obj.text[i+3] == 0x0f && obj.text[i+4] == 0x85
			isPatched := obj.text[i+3] == 0x90 && obj.text[i+4] == 0xe9
			if !isStock && !isPatched {
				continue
			}
			if !(bytes.Equal(obj.text[i-7:i-4], []byte{0x48, 0x89, 0xb7}) || bytes.Equal(obj.text[i-7:i-4], []byte{0x48, 0x89, 0x87})) {
				continue
			}
			if !bytes.Equal(obj.text[i+9:i+12], []byte{0x48, 0xc7, 0x87}) {
				continue
			}
			sPrev := le.Uint32(obj.text[i-4 : i])
			sNext := le.Uint32(obj.text[i+12 : i+16])
			if sNext != sPrev+8 || sNext < 0x250 || sNext > 0x2f0 {
				continue
			}
			disp := int32(le.Uint32(obj.text[i+5 : i+9]))
			tgt := i + 9 + int(disp)
			if tgt < 0 || tgt+0x20 > len(obj.text) {
				continue
			}
			var nextBuf [4]byte
			le.PutUint32(nextBuf[:], sNext)
			if !bytes.Contains(obj.text[tgt:tgt+0x20], nextBuf[:]) {
				continue
			}
			if count == 0 {
				siteOff = uint64(i + 3)
				width = 2
				patched = isPatched
				oldBytes = []byte{0x0f, 0x85}
				newBytes = []byte{0x90, 0xe9}
			}
			count++
		}
	}

	if count == 0 {
		return nil, fmt.Errorf("window: GraphicsManager grmgrInitSkyline selector (mig-skyline) not found in .text: %w", errNotFound)
	}
	if count > 1 {
		return nil, fmt.Errorf("unique: %d candidates for mig-skyline in .text (want 1)", count)
	}
	if err := checkNoRelocOverlap(obj, siteOff, width, "mig-skyline"); err != nil {
		return nil, err
	}

	out := &PatchSite{
		Name:       "mig-skyline",
		FileOffset: obj.textOff + siteOff,
		TextOffset: siteOff,
		Width:      width,
		Patched:    patched,
		OldBytes:   oldBytes,
		NewBytes:   newBytes,
	}
	fillSiteFunc(obj, out)
	return out, nil
}

// ------------------------------------------------------------ mig-gb206-table (M4, R620-only)

var migGB205SpanLeaf = []byte{
	0xf3, 0x0f, 0x1e, 0xfa, // endbr64
	0xc7, 0x02, 0x01, 0x00, 0x00, 0x00, // movl $1, (%rdx)
	0xc7, 0x01, 0x01, 0x00, 0x00, 0x00, // movl $1, (%rcx)
	0x41, 0xc7, 0x00, 0x01, 0x00, 0x00, 0x00, // movl $1, (%r8)
	0x41, 0xc7, 0x01, 0x01, 0x00, 0x00, 0x00, // movl $1, (%r9)
	0xc3, // ret
}

func locateMIGGB206Table(obj *relocObj) (*PatchSite, error) {
	le := binary.LittleEndian
	gb205First, gb205Count := scanMasked(obj.text, migGB205SpanLeaf, bytes.Repeat([]byte{0xff}, len(migGB205SpanLeaf)))
	if gb205Count == 0 {
		return nil, fmt.Errorf("window: migmgrGetSwizzIdSpan_GB205 leaf HAL (mig-gb206-table) not found in .text (R620+ only): %w", errNotFound)
	}
	if gb205Count > 1 {
		return nil, fmt.Errorf("unique: %d candidates for migmgrGetSwizzIdSpan_GB205 leaf HAL (want 1)", gb205Count)
	}
	gb205VA := uint64(gb205First)

	var (
		siteOff  uint64
		patched  bool
		oldBytes []byte
		newBytes []byte
		count    int
	)
	patBranch := []byte{0x66, 0x85, 0xf6, 0x0f, 0x85}

	for _, rel := range obj.textRelas {
		if rel.offset < 7 || rel.offset+4 > uint64(len(obj.text)) {
			continue
		}
		tva, ok := obj.resolveRelaTextTarget(rel)
		if !ok || tva != gb205VA {
			continue
		}
		if !bytes.Equal(obj.text[rel.offset-7:rel.offset-4], []byte{0x48, 0xc7, 0x87}) {
			continue
		}
		gb205BB := rel.offset - 7
		slot := le.Uint32(obj.text[rel.offset-4 : rel.offset])
		migmgrFT, ok := obj.functionAt(gb205BB)
		if !ok {
			continue
		}
		var slotStore [7]byte
		slotStore[0], slotStore[1], slotStore[2] = 0x48, 0xc7, 0x87
		le.PutUint32(slotStore[3:7], slot)

		ftEnd := int(migmgrFT.value + migmgrFT.size)
		for q := int(migmgrFT.value); q+16 <= ftEnd; {
			idx := findInRange(obj.text, q, ftEnd, patBranch)
			if idx < 0 {
				break
			}
			q = idx + 1
			if idx+16 > ftEnd || !bytes.Equal(obj.text[idx+9:idx+16], slotStore[:]) {
				continue
			}
			pva := uint64(idx + 5)
			wantRel := int32(int64(gb205BB) - int64(pva+4))
			wantNew := make([]byte, 4)
			le.PutUint32(wantNew, uint32(wantRel))
			cur := append([]byte(nil), obj.text[pva:pva+4]...)
			if count == 0 {
				siteOff = pva
				patched = bytes.Equal(cur, wantNew)
				oldBytes = cur
				newBytes = wantNew
			}
			count++
		}
	}

	if count == 0 {
		return nil, fmt.Errorf("window: MIGManager GB206/207 span branch (mig-gb206-table) not found: %w", errNotFound)
	}
	if count > 1 {
		return nil, fmt.Errorf("unique: %d candidates for mig-gb206-table (want 1)", count)
	}
	if err := checkNoRelocOverlap(obj, siteOff, 4, "mig-gb206-table"); err != nil {
		return nil, err
	}

	out := &PatchSite{
		Name:       "mig-gb206-table",
		FileOffset: obj.textOff + siteOff,
		TextOffset: siteOff,
		Width:      4,
		Patched:    patched,
		OldBytes:   oldBytes,
		NewBytes:   newBytes,
	}
	fillSiteFunc(obj, out)
	return out, nil
}

// ------------------------------------------------------------ mig-ugpu-mask (M5v2, R620-only)
// Narrows the GraphicsManager NVOC HAL uGPU=4 chip bitmask (`mov $0xfa, %ecx`
// -> `mov $0x02, %ecx`, 1 byte) so GB202 retains 4 uGPUs while GB205/GB206/GB207
// route through `jae` to the 2-uGPU HAL (eliminating empty-bucket RmInitAdapter
// 0x25:0x40:1834 on GB206/GB207). Replaces the dropped 89B/115B M5a/M5b.
var (
	migUgpuMaskCode = []byte{
		0x89, 0xf2, // mov %esi, %edx
		0xb9, 0xfa, 0x00, 0x00, 0x00, // mov $0xfa, %ecx [edit offset 3, width 1: fa -> 02]
		0x83, 0xe2, 0x1f, // and $0x1f, %edx
		0x48, 0x0f, 0xa3, 0xd1, // bt %rdx, %rcx
		0x0f, 0x83, 0x00, 0x00, 0x00, 0x00, // jae rel32
	}
	migUgpuMaskMask = []byte{
		0xff, 0xff,
		0xff, 0xff, 0xff, 0xff, 0xff,
		0xff, 0xff, 0xff,
		0xff, 0xff, 0xff, 0xff,
		0xff, 0xff, 0x00, 0x00, 0x00, 0x00,
	}
	migUgpuMaskWindows = []rowWindow{{code: migUgpuMaskCode, mask: migUgpuMaskMask}}
	migUgpuMaskEdit    = rowEdit{offset: 3, patched: []byte{0x02}}
)

func locateMIGUgpuMask(obj *relocObj) (*PatchSite, error) {
	m, err := findWindow("mig-ugpu-mask", obj, migUgpuMaskWindows, migUgpuMaskEdit)
	if err != nil {
		return nil, err
	}
	siteOff := m.textOffset + 3
	fn, ok := obj.functionAt(siteOff)
	if !ok {
		return nil, fmt.Errorf("function: mig-ugpu-mask site 0x%x is not inside a function", siteOff)
	}
	rel32 := int32(binary.LittleEndian.Uint32(obj.text[m.textOffset+16 : m.textOffset+20]))
	tgt := int64(m.textOffset) + 20 + int64(rel32)
	if tgt < int64(fn.value) || uint64(tgt) >= fn.value+fn.size {
		return nil, fmt.Errorf("branch: mig-ugpu-mask jae target 0x%x outside %s", tgt, fn.name)
	}
	if err := checkNoRelocOverlap(obj, siteOff, 1, "mig-ugpu-mask"); err != nil {
		return nil, err
	}
	return makeWindowSite("mig-ugpu-mask", obj, migUgpuMaskWindows[0], migUgpuMaskEdit, m), nil
}

// ------------------------------------------------------------ mig-swizzid-skip (M6, R620-only)
// Redirects the 4-byte `jne <abort>` displacement after the `_nv041198rm` call
// inside the MIGManager swizzId profile loop (`_nv041208rm` / `_nv041210rm` /
// `_nv041266rm`) to the enclosing function's loop-continue header
// (`addq $1, <slot>(%rbp); mov <slot>(%rbp), %rax; cmp %rax, <bound>(%rbp); jb`)
// so invalid swizzIds on 1-GR GB205/GB206/GB207 are skipped cleanly instead of
// aborting RmInitAdapter with 0x25:0x1a:1834.
var (
	migSwizzIdSkipCode = []byte{
		0x41, 0x89, 0xc4, // mov  %eax, %r12d
		0x85, 0xc0, // test %eax, %eax
		0x0f, 0x85, 0x00, 0x00, 0x00, 0x00, // jne  rel32  [edit offset 7, width 4]
		0x8b, 0x8d, 0x98, 0x00, 0x00, 0x00, // mov  0x98(%rbp), %ecx
		0x85, 0xc9, // test %ecx, %ecx
	}
	migSwizzIdSkipMask = []byte{
		0xff, 0xff, 0xff,
		0xff, 0xff,
		0xff, 0xff, 0x00, 0x00, 0x00, 0x00,
		0xff, 0xff, 0xff, 0xff, 0xff, 0xff,
		0xff, 0xff,
	}
)

func locateMIGSwizzIdSkip(obj *relocObj) (*PatchSite, error) {
	first, count := scanMasked(obj.text, migSwizzIdSkipCode, migSwizzIdSkipMask)
	if count == 0 {
		return nil, fmt.Errorf("window: MIGManager swizzId loop abort branch (mig-swizzid-skip) not found in .text (R620+ only): %w", errNotFound)
	}
	if count > 1 {
		return nil, fmt.Errorf("unique: %d candidates for mig-swizzid-skip in .text (want 1)", count)
	}

	siteOff := uint64(first + 7)
	fn, ok := obj.functionAt(siteOff)
	if !ok {
		return nil, fmt.Errorf("function: mig-swizzid-skip site 0x%x is not inside a function", siteOff)
	}
	fnEnd := fn.value + fn.size
	if err := checkNoRelocOverlap(obj, siteOff, 4, "mig-swizzid-skip"); err != nil {
		return nil, err
	}

	le := binary.LittleEndian

	// Dynamically locate the unique loop-continue header inside [fn.value, siteOff):
	//   48 83 45 <slot> 01   addq $0x1, <slot>(%rbp)
	//   48 8b 45 <slot>      mov  <slot>(%rbp), %rax
	//   48 39 45 <bound>     cmp  %rax, <bound>(%rbp)
	//   0f 82 <rel32>        jb   <outerLoop>  (target inside [fn.value, contVA))
	var (
		contVA    uint64
		contCount int
	)
	for p := fn.value; p+19 <= siteOff; p++ {
		if obj.text[p] != 0x48 || obj.text[p+1] != 0x83 || obj.text[p+2] != 0x45 || obj.text[p+4] != 0x01 {
			continue
		}
		slot := obj.text[p+3]
		if obj.text[p+5] != 0x48 || obj.text[p+6] != 0x8b || obj.text[p+7] != 0x45 || obj.text[p+8] != slot {
			continue
		}
		if obj.text[p+9] != 0x48 || obj.text[p+10] != 0x39 || obj.text[p+11] != 0x45 {
			continue
		}
		if obj.text[p+13] != 0x0f || obj.text[p+14] != 0x82 {
			continue
		}
		jbRel := int32(le.Uint32(obj.text[p+15 : p+19]))
		jbTgt := int64(p) + 19 + int64(jbRel)
		if jbTgt < int64(fn.value) || uint64(jbTgt) >= p {
			continue
		}
		if contCount == 0 {
			contVA = p
		}
		contCount++
	}
	if contCount == 0 {
		return nil, fmt.Errorf("branch: mig-swizzid-skip loop-continue header not found inside %s [0x%x..0x%x)", fn.name, fn.value, siteOff)
	}
	if contCount > 1 {
		return nil, fmt.Errorf("unique: %d loop-continue headers for mig-swizzid-skip inside %s (want 1)", contCount, fn.name)
	}

	wantDiff := int64(contVA) - int64(siteOff+4)
	wantRel := int32(wantDiff)
	if wantRel >= 0 || int64(wantRel) != wantDiff {
		return nil, fmt.Errorf("branch: mig-swizzid-skip computed rel32 %d out of range", wantDiff)
	}
	wantNew := make([]byte, 4)
	le.PutUint32(wantNew, uint32(wantRel))

	cur := append([]byte(nil), obj.text[siteOff:siteOff+4]...)
	patched := bytes.Equal(cur, wantNew)
	if !patched {
		curRel := int32(le.Uint32(cur))
		oldTgt := int64(siteOff+4) + int64(curRel)
		if oldTgt < int64(siteOff+4) || uint64(oldTgt) >= fnEnd {
			return nil, fmt.Errorf("branch: mig-swizzid-skip stock jne target 0x%x outside forward body of %s [0x%x..0x%x)", oldTgt, fn.name, siteOff+4, fnEnd)
		}
		if uint64(oldTgt)+2 > fnEnd || obj.text[oldTgt] != 0x89 || obj.text[oldTgt+1] != 0xc2 {
			return nil, fmt.Errorf("branch: mig-swizzid-skip stock abort target 0x%x missing mov %%eax,%%edx", oldTgt)
		}
		blkEnd := uint64(oldTgt) + 0x30
		if blkEnd > fnEnd {
			blkEnd = fnEnd
		}
		blk := obj.text[oldTgt:blkEnd]
		if !bytes.Contains(blk, []byte{0xbf, 0x96, 0x18, 0x0f, 0x0e}) {
			return nil, fmt.Errorf("branch: mig-swizzid-skip stock abort target 0x%x missing NV_PRINTF file-ID 0x0e0f1896", oldTgt)
		}
		if !bytes.Contains(blk, []byte{0x44, 0x89, 0xe6}) {
			return nil, fmt.Errorf("branch: mig-swizzid-skip stock abort target 0x%x missing mov %%r12d,%%esi", oldTgt)
		}
	}

	out := &PatchSite{
		Name:       "mig-swizzid-skip",
		FileOffset: obj.textOff + siteOff,
		TextOffset: siteOff,
		Width:      4,
		Patched:    patched,
		OldBytes:   cur,
		NewBytes:   wantNew,
	}
	fillSiteFunc(obj, out)
	return out, nil
}

// ------------------------------------------------------------ mig-smc-devid (M7, R620-only)
// NOPs the 2-byte `jne` (`75 e3 -> 90 90`) in kvgpumgrGetCreatableVgpuTypes that
// compares vgpuSmcTypeIdMappings[].devId against pGpu->idInfo.PCIDeviceID while
// preserving partitionFlag matching, vgpuConfig.xml intersection, deduplication,
// and maxInstancePerGI enforcement. Also extracts partitionFlag's struct offset
// dynamically for mig-gi-create.
var (
	migSmcAnchor     = []byte{0xb8, 0xde, 0x10, 0xb0, 0x20} // mov $0x20b010de, %eax
	migSmcAnchorMask = []byte{0xff, 0xff, 0xff, 0xff, 0xff}

	migSmcWinStock = []byte{
		0x8b, 0x43, 0xfc, // mov -0x4(%rbx), %eax
		0x41, 0x3b, 0x87, 0x00, 0x00, 0x00, 0x00, // cmp <PCIDeviceID>(%r15), %eax
		0x75, 0xe3, // jne -0x1d [edit offset 10, width 2: 75 e3 -> 90 90]
		0x48, 0x8b, 0x45, 0x78, // mov 0x78(%rbp), %rax
		0x8b, 0x80, 0x00, 0x00, 0x00, 0x00, // mov <pflagOff>(%rax), %eax
		0x39, 0x03, // cmp %eax, (%rbx)
		0x75, 0xd5, // jne -0x2b
	}
	migSmcWinPatched = []byte{
		0x8b, 0x43, 0xfc,
		0x41, 0x3b, 0x87, 0x00, 0x00, 0x00, 0x00,
		0x90, 0x90,
		0x48, 0x8b, 0x45, 0x78,
		0x8b, 0x80, 0x00, 0x00, 0x00, 0x00,
		0x39, 0x03,
		0x75, 0xd5,
	}
	migSmcWinMask = []byte{
		0xff, 0xff, 0xff,
		0xff, 0xff, 0xff, 0x00, 0x00, 0x00, 0x00,
		0xff, 0xff,
		0xff, 0xff, 0xff, 0xff,
		0xff, 0xff, 0x00, 0x00, 0x00, 0x00,
		0xff, 0xff,
		0xff, 0xff,
	}
)

func locateMIGSmcDevIdWithPflagOff(obj *relocObj) (*PatchSite, uint32, error) {
	ancFirst, ancCount := scanMasked(obj.text, migSmcAnchor, migSmcAnchorMask)
	if ancCount == 0 {
		return nil, 0, fmt.Errorf("window: kvgpumgrGetCreatableVgpuTypes anchor (mig-smc-devid) not found in .text: %w", errNotFound)
	}
	if ancCount > 1 {
		return nil, 0, fmt.Errorf("unique: %d anchors for mig-smc-devid in .text (want 1)", ancCount)
	}

	winEnd := ancFirst + 0x60
	if winEnd > len(obj.text) {
		winEnd = len(obj.text)
	}
	sub := obj.text[ancFirst:winEnd]
	off0, cnt0 := scanMasked(sub, migSmcWinStock, migSmcWinMask)
	off1, cnt1 := scanMasked(sub, migSmcWinPatched, migSmcWinMask)
	if cnt0 == 0 && cnt1 == 0 {
		return nil, 0, fmt.Errorf("window: kvgpumgrGetCreatableVgpuTypes devId branch (mig-smc-devid) not found within +0x60 of anchor: %w", errNotFound)
	}
	if cnt0+cnt1 > 1 {
		return nil, 0, fmt.Errorf("unique: %d candidates for mig-smc-devid within +0x60 of anchor (want 1)", cnt0+cnt1)
	}

	patched := cnt1 == 1
	relMatch := off0
	if patched {
		relMatch = off1
	}
	matchOff := ancFirst + relMatch
	siteOff := uint64(matchOff + 10)
	pflagOff := binary.LittleEndian.Uint32(obj.text[matchOff+18 : matchOff+22])
	if pflagOff == 0 {
		return nil, 0, fmt.Errorf("window: mig-smc-devid extracted zero partitionFlag offset at 0x%x", matchOff+18)
	}
	if err := checkNoRelocOverlap(obj, siteOff, 2, "mig-smc-devid"); err != nil {
		return nil, 0, err
	}

	out := &PatchSite{
		Name:       "mig-smc-devid",
		FileOffset: obj.textOff + siteOff,
		TextOffset: siteOff,
		Width:      2,
		Patched:    patched,
		OldBytes:   []byte{0x75, 0xe3},
		NewBytes:   []byte{0x90, 0x90},
	}
	fillSiteFunc(obj, out)
	return out, pflagOff, nil
}

func extractMIGPartitionFlagOff(obj *relocObj) (uint32, error) {
	_, pflagOff, err := locateMIGSmcDevIdWithPflagOff(obj)
	return pflagOff, err
}

func locateMIGSmcDevId(obj *relocObj) (*PatchSite, error) {
	site, _, err := locateMIGSmcDevIdWithPflagOff(obj)
	return site, err
}

// verifyDeadStubReloc verifies that [siteOff, siteOff+width) overlaps exactly
// one relocation in .rela.text at relOff (addend -4, R_X86_64_PC32 when stock
// or R_X86_64_NONE when patched) whose target STT_FUNC in .text starts with
// `endbr64; ret` (`f3 0f 1e fa c3`).
func verifyDeadStubReloc(obj *relocObj, rowName string, siteOff, width, relOff uint64, patched bool) (objRela, error) {
	var chosen objRela
	overlaps := 0
	for _, rel := range obj.textRelas {
		w := relocWriteWidth(rel.typ)
		if w == 0 && patched && rel.offset == relOff && rel.addend == -4 {
			w = 4
		}
		if w > 0 && rel.offset < siteOff+width && (rel.offset >= siteOff || siteOff-rel.offset < w) {
			chosen = rel
			overlaps++
		}
	}
	if overlaps != 1 {
		return objRela{}, fmt.Errorf("relocation: %d relocations overlap %s [0x%x..0x%x) (want 1)", overlaps, rowName, siteOff, siteOff+width)
	}
	wantType := elf.R_X86_64_PC32
	if patched {
		wantType = elf.R_X86_64_NONE
	}
	if chosen.offset != relOff || chosen.addend != -4 || chosen.typ != wantType {
		st, wantName := "stock", "R_X86_64_PC32"
		if patched {
			st, wantName = "patched", "R_X86_64_NONE"
		}
		return objRela{}, fmt.Errorf("state: %s is %s and its relocation is not %s at 0x%x; the file is partly edited or not this code", rowName, st, wantName, relOff)
	}
	if chosen.sym == 0 || int(chosen.sym) >= len(obj.syms) {
		return objRela{}, fmt.Errorf("relocation: %s target symbol %d out of range", rowName, chosen.sym)
	}
	stub := obj.syms[chosen.sym]
	if stub.typ != elf.STT_FUNC || int(stub.shndx) != obj.textIdx || stub.value+5 > uint64(len(obj.text)) {
		return objRela{}, fmt.Errorf("relocation: %s does not target a .text STT_FUNC stub", rowName)
	}
	if !bytes.Equal(obj.text[stub.value:stub.value+5], []byte{0xf3, 0x0f, 0x1e, 0xfa, 0xc3}) {
		return objRela{}, fmt.Errorf("relocation: %s target %s at 0x%x is not an endbr64;ret dead stub", rowName, stub.name, stub.value)
	}
	return chosen, nil
}

// ------------------------------------------------------------ mig-gi-create (M8a, R620-only, 28B)
// Replaces the dead CPU-RM stub call in migmgrCreateGPUInstance with a
// partitionFlag-guarded intra-.text call to kvgpuMgrReserveVgpuPlacementInfoPerGI
// (skipping compute-only GIs via `testb $0xe0, pflagOff(%rdx)`) and zeroes the
// stub call's R_X86_64_PC32 relocation to R_X86_64_NONE.
var (
	migReserveSig  = []byte{0x83, 0xf8, 0x04, 0x75, 0xe4, 0x41, 0xb9, 0x5b, 0x00, 0x00, 0x00}
	migReserveMask = []byte{0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff}

	migCreateStockCode = []byte{
		0x48, 0x8b, 0x55, 0x60, // mov 0x60(%rbp), %rdx (untouched)
		0x4c, 0x89, 0xfe, // mov %r15, %rsi [site +0]
		0x4c, 0x89, 0xe7, // mov %r12, %rdi
		0x44, 0x89, 0x45, 0x08, // mov %r8d, 0x8(%rbp)
		0xe8, 0x00, 0x00, 0x00, 0x00, // call deadStub (reloc at +0x0f)
		0x44, 0x8b, 0x45, 0x08, // mov 0x8(%rbp), %r8d
		0xe9, 0x00, 0x00, 0x00, 0x00, // jmp stockJmpTarget (disp at +0x18)
		0x0f, 0x1f, 0x40, 0x00, // nopl 0x0(%rax)
	}
	migCreateStockMask = []byte{
		0xff, 0xff, 0xff, 0xff,
		0xff, 0xff, 0xff,
		0xff, 0xff, 0xff,
		0xff, 0xff, 0xff, 0xff,
		0xff, 0x00, 0x00, 0x00, 0x00,
		0xff, 0xff, 0xff, 0xff,
		0xff, 0x00, 0x00, 0x00, 0x00,
		0xff, 0xff, 0xff, 0xff,
	}
)

func locateMIGGiCreate(obj *relocObj) (*PatchSite, error) {
	le := binary.LittleEndian
	pflagOff, err := extractMIGPartitionFlagOff(obj)
	if err != nil {
		return nil, fmt.Errorf("mig-gi-create: %w", err)
	}

	resFirst, resCount := scanMasked(obj.text, migReserveSig, migReserveMask)
	if resCount == 0 {
		return nil, fmt.Errorf("window: kvgpuMgrReserveVgpuPlacementInfoPerGI signature (mig-gi-create) not found in .text: %w", errNotFound)
	}
	if resCount > 1 {
		return nil, fmt.Errorf("unique: %d candidates for kvgpuMgrReserveVgpuPlacementInfoPerGI (want 1)", resCount)
	}
	resFn, ok := obj.functionAt(uint64(resFirst))
	if !ok {
		return nil, fmt.Errorf("function: kvgpuMgrReserveVgpuPlacementInfoPerGI hit 0x%x is not inside a function", resFirst)
	}
	reserveOff := resFn.value

	stockOff, stockCnt := scanMasked(obj.text, migCreateStockCode, migCreateStockMask)

	// Build patched 32-byte pattern (pinning pflagOff; callRel32 verified per hit).
	patchedPat := make([]byte, 32)
	patchedMask := make([]byte, 32)
	copy(patchedPat[0:4], []byte{0x48, 0x8b, 0x55, 0x60})
	copy(patchedMask[0:4], []byte{0xff, 0xff, 0xff, 0xff})
	patchedPat[4], patchedPat[5] = 0xf6, 0x82
	le.PutUint32(patchedPat[6:10], pflagOff)
	patchedPat[10] = 0xe0
	patchedPat[11], patchedPat[12] = 0x74, 0x0a
	patchedPat[13], patchedPat[14] = 0x8b, 0x33
	patchedPat[15], patchedPat[16], patchedPat[17] = 0x4c, 0x89, 0xe7
	patchedPat[18] = 0xe8
	for i := 4; i <= 18; i++ {
		patchedMask[i] = 0xff
	}
	// +19..+22: callRel32 (verified against reserveOff below)
	patchedPat[23], patchedPat[24], patchedPat[25] = 0x45, 0x31, 0xc0
	patchedPat[26] = 0xe9
	for i := 23; i <= 26; i++ {
		patchedMask[i] = 0xff
	}
	// +27..+30: jmpRel32
	patchedPat[31] = 0x90
	patchedMask[31] = 0xff

	var (
		patchedOff uint64
		patchedCnt int
	)
	for pos := 0; pos+32 <= len(obj.text); {
		rel, cnt := scanMasked(obj.text[pos:], patchedPat, patchedMask)
		if cnt == 0 {
			break
		}
		cand := uint64(pos + rel)
		pos = int(cand) + 1
		wantCallDiff := int64(reserveOff) - int64(cand+0x17)
		gotCallRel := int32(le.Uint32(obj.text[cand+19 : cand+23]))
		if int64(gotCallRel) != wantCallDiff {
			continue
		}
		if patchedCnt == 0 {
			patchedOff = cand
		}
		patchedCnt++
	}

	if stockCnt == 0 && patchedCnt == 0 {
		return nil, fmt.Errorf("window: migmgrCreateGPUInstance stub call (mig-gi-create) not found in .text: %w", errNotFound)
	}
	if stockCnt+patchedCnt > 1 {
		return nil, fmt.Errorf("unique: %d candidates for mig-gi-create in .text (want 1)", stockCnt+patchedCnt)
	}

	patched := patchedCnt == 1
	createOff := uint64(stockOff)
	if patched {
		createOff = patchedOff
	}
	siteOff := createOff + 4
	caller, ok := obj.functionAt(siteOff)
	if !ok {
		return nil, fmt.Errorf("function: mig-gi-create site 0x%x is not inside a function", siteOff)
	}

	chosen, err := verifyDeadStubReloc(obj, "mig-gi-create", siteOff, 28, createOff+0x0f, patched)
	if err != nil {
		return nil, err
	}

	callDiff := int64(reserveOff) - int64(createOff+0x17)
	if int64(int32(callDiff)) != callDiff {
		return nil, fmt.Errorf("branch: mig-gi-create call displacement 0x%x out of int32 range", callDiff)
	}

	var (
		jmpDiff  int64
		oldBytes []byte
	)
	if !patched {
		stockDisp := int32(le.Uint32(obj.text[createOff+0x18 : createOff+0x1c]))
		stockJmpTarget := int64(createOff+0x1c) + int64(stockDisp)
		if stockJmpTarget < int64(caller.value) || uint64(stockJmpTarget) >= caller.value+caller.size {
			return nil, fmt.Errorf("branch: mig-gi-create stock jmp target 0x%x outside %s", stockJmpTarget, caller.name)
		}
		jmpDiff = stockJmpTarget - int64(createOff+0x1f)
		oldBytes = append([]byte(nil), obj.text[siteOff:siteOff+28]...)
	} else {
		jmpRel := int32(le.Uint32(obj.text[createOff+0x1b : createOff+0x1f]))
		stockJmpTarget := int64(createOff+0x1f) + int64(jmpRel)
		if stockJmpTarget < int64(caller.value) || uint64(stockJmpTarget) >= caller.value+caller.size {
			return nil, fmt.Errorf("branch: mig-gi-create patched jmp target 0x%x outside %s", stockJmpTarget, caller.name)
		}
		jmpDiff = int64(jmpRel)
		oldBytes = append([]byte(nil), migCreateStockCode[4:]...)
		le.PutUint32(oldBytes[20:24], uint32(jmpRel+3))
	}
	if int64(int32(jmpDiff)) != jmpDiff {
		return nil, fmt.Errorf("branch: mig-gi-create jmp displacement 0x%x out of int32 range", jmpDiff)
	}

	newBytes := make([]byte, 28)
	newBytes[0], newBytes[1] = 0xf6, 0x82
	le.PutUint32(newBytes[2:6], pflagOff)
	newBytes[6] = 0xe0
	newBytes[7], newBytes[8] = 0x74, 0x0a
	newBytes[9], newBytes[10] = 0x8b, 0x33
	newBytes[11], newBytes[12], newBytes[13] = 0x4c, 0x89, 0xe7
	newBytes[14] = 0xe8
	le.PutUint32(newBytes[15:19], uint32(int32(callDiff)))
	newBytes[19], newBytes[20], newBytes[21] = 0x45, 0x31, 0xc0
	newBytes[22] = 0xe9
	le.PutUint32(newBytes[23:27], uint32(int32(jmpDiff)))
	newBytes[27] = 0x90

	out := &PatchSite{
		Name:       "mig-gi-create",
		FileOffset: obj.textOff + siteOff,
		TextOffset: siteOff,
		Width:      28,
		Patched:    patched,
		OldBytes:   oldBytes,
		NewBytes:   newBytes,
		RelaOffset: chosen.fileOffset,
	}
	fillSiteFunc(obj, out)
	return out, nil
}

// ------------------------------------------------------------ mig-gi-delete (M8b, R620-only, 11B)
// Replaces the dead CPU-RM stub call in migmgrDeleteGPUInstance with an
// intra-.text call to kvgpuMgrClearVgpuPlacementInfoPerGI and zeroes the stub
// call's R_X86_64_PC32 relocation to R_X86_64_NONE.
var (
	migClearSig = []byte{0x83, 0xf9, 0x04, 0x75, 0xea, 0xb8, 0x5b, 0x00, 0x00, 0x00}

	migDeleteStockCode = []byte{
		0x83, 0xf9, 0x08, 0x75, 0xe9, // cmp $8,%ecx; jne -0x17 (untouched)
		0x4c, 0x89, 0xfe, // mov %r15, %rsi [site +0]
		0x4c, 0x89, 0xe7, // mov %r12, %rdi
		0xe8, 0x00, 0x00, 0x00, 0x00, // call deadStub (reloc at +0x0c)
	}
	migDeletePatchedCode = []byte{
		0x83, 0xf9, 0x08, 0x75, 0xe9,
		0x44, 0x89, 0xf6, // mov %r14d, %esi [site +0]
		0x4c, 0x89, 0xe7, // mov %r12, %rdi
		0xe8, 0x00, 0x00, 0x00, 0x00, // call Clear
	}
	migDeleteMask = []byte{
		0xff, 0xff, 0xff, 0xff, 0xff,
		0xff, 0xff, 0xff,
		0xff, 0xff, 0xff,
		0xff, 0x00, 0x00, 0x00, 0x00,
	}
)

func locateMIGGiDelete(obj *relocObj) (*PatchSite, error) {
	le := binary.LittleEndian

	var (
		clearHit   uint64
		clearCount int
	)
	for pos := 0; pos+len(migClearSig) <= len(obj.text); {
		rel := bytes.Index(obj.text[pos:], migClearSig)
		if rel < 0 {
			break
		}
		h := pos + rel
		pos = h + 1
		hi := h + 0x30
		if hi > len(obj.text) {
			hi = len(obj.text)
		}
		if !bytes.Contains(obj.text[h:hi], []byte{0x31, 0xf6}) {
			continue
		}
		if clearCount == 0 {
			clearHit = uint64(h)
		}
		clearCount++
	}
	if clearCount == 0 {
		return nil, fmt.Errorf("window: kvgpuMgrClearVgpuPlacementInfoPerGI signature (mig-gi-delete) not found in .text: %w", errNotFound)
	}
	if clearCount > 1 {
		return nil, fmt.Errorf("unique: %d candidates for kvgpuMgrClearVgpuPlacementInfoPerGI (want 1)", clearCount)
	}
	clrFn, ok := obj.functionAt(clearHit)
	if !ok {
		return nil, fmt.Errorf("function: kvgpuMgrClearVgpuPlacementInfoPerGI hit 0x%x is not inside a function", clearHit)
	}
	clearOff := clrFn.value

	stockOff, stockCnt := scanMasked(obj.text, migDeleteStockCode, migDeleteMask)

	var (
		patchedOff uint64
		patchedCnt int
	)
	for pos := 0; pos+16 <= len(obj.text); {
		rel, cnt := scanMasked(obj.text[pos:], migDeletePatchedCode, migDeleteMask)
		if cnt == 0 {
			break
		}
		cand := uint64(pos + rel)
		pos = int(cand) + 1
		wantCallDiff := int64(clearOff) - int64(cand+0x10)
		gotCallRel := int32(le.Uint32(obj.text[cand+12 : cand+16]))
		if int64(gotCallRel) != wantCallDiff {
			continue
		}
		if patchedCnt == 0 {
			patchedOff = cand
		}
		patchedCnt++
	}

	if stockCnt == 0 && patchedCnt == 0 {
		return nil, fmt.Errorf("window: migmgrDeleteGPUInstance stub call (mig-gi-delete) not found in .text: %w", errNotFound)
	}
	if stockCnt+patchedCnt > 1 {
		return nil, fmt.Errorf("unique: %d candidates for mig-gi-delete in .text (want 1)", stockCnt+patchedCnt)
	}

	patched := patchedCnt == 1
	delOff := uint64(stockOff)
	if patched {
		delOff = patchedOff
	}
	siteOff := delOff + 5
	if _, ok := obj.functionAt(siteOff); !ok {
		return nil, fmt.Errorf("function: mig-gi-delete site 0x%x is not inside a function", siteOff)
	}

	chosen, err := verifyDeadStubReloc(obj, "mig-gi-delete", siteOff, 11, delOff+0x0c, patched)
	if err != nil {
		return nil, err
	}

	callDiff := int64(clearOff) - int64(delOff+0x10)
	if int64(int32(callDiff)) != callDiff {
		return nil, fmt.Errorf("branch: mig-gi-delete call displacement 0x%x out of int32 range", callDiff)
	}

	var oldBytes []byte
	if !patched {
		oldBytes = append([]byte(nil), obj.text[siteOff:siteOff+11]...)
	} else {
		oldBytes = append([]byte(nil), migDeleteStockCode[5:]...)
	}

	newBytes := make([]byte, 11)
	copy(newBytes[0:7], []byte{0x44, 0x89, 0xf6, 0x4c, 0x89, 0xe7, 0xe8})
	le.PutUint32(newBytes[7:11], uint32(int32(callDiff)))

	out := &PatchSite{
		Name:       "mig-gi-delete",
		FileOffset: obj.textOff + siteOff,
		TextOffset: siteOff,
		Width:      11,
		Patched:    patched,
		OldBytes:   oldBytes,
		NewBytes:   newBytes,
		RelaOffset: chosen.fileOffset,
	}
	fillSiteFunc(obj, out)
	return out, nil
}

// ------------------------------------------------------------ mig-vf-gi-fallback (M9, R620-only, 129B across 4 sites)
// Reuses the 111-byte dead-assert tail inside kmigmgrGetInstanceRefFromDevice
// (zeroing its 4 R_X86_64_PC32 relocations to R_X86_64_NONE) and retargets 3
// branch instructions inside the same function:
//   - Site 1 (assert1, 6B): je tailOff (mov $0x1f,%eax; jmp epilogueEax)
//   - Site 2 (assert2, 6B): je tailOff (mov $0x1f,%eax; jmp epilogueEax)
//   - Site 3 (branch,  6B): jne tailOff+7 (VF fallback on gisubscription miss)
//   - Site 4 (tail,  111B): walks pSubdevice -> pGpuRes -> pDevice -> pKHVD;
//     if pKHVD == NULL (host client) returns original error (%r12d, e.g. 0x57);
//     otherwise calls kmigmgrGetGPUInstanceInfo(pKMigMgr, pKHVD->swizzId, &pGI),
//     stores pRef->pKernelMIGGpuInstance = pGI, scans MIGComputeInstance[0..7]
//     for the first bValid CI, stores pRef->pMIGComputeInstance, and returns 0.
const migVfGiTailWidth = 111

var (
	migGIInfoSig = []byte{
		0xf3, 0x0f, 0x1e, 0xfa, // endbr64
		0xb8, 0x1f, 0x00, 0x00, 0x00, // mov $0x1f, %eax
		0x83, 0xfa, 0x0e, // cmp $0xe, %edx
		0x77, 0x00, // ja rel8
		0x48, 0x8d, 0x86, 0x38, 0x02, 0x00, 0x00, // lea 0x238(%rsi), %rax
		0x48, 0x81, 0xc6, 0x38, 0x77, 0x00, 0x00, // add $0x7738, %rsi
	}
	migGIInfoMask = []byte{
		0xff, 0xff, 0xff, 0xff,
		0xff, 0xff, 0xff, 0xff, 0xff,
		0xff, 0xff, 0xff,
		0xff, 0x00,
		0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff,
		0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff,
	}

	migInstRefPrologue = []byte{
		0xf3, 0x0f, 0x1e, 0xfa, // +0x00 endbr64
		0x41, 0x55, // +0x04 push %r13
		0x41, 0x54, // +0x06 push %r12
		0x53,                   // +0x08 push %rbx
		0x48, 0x83, 0xed, 0x30, // +0x09 sub $0x30, %rbp
		0x48, 0x89, 0xcb, // +0x0d mov %rcx, %rbx
		0x48, 0xc7, 0x45, 0x10, 0x00, 0x00, 0x00, 0x00, // +0x10 movq $0, 0x10(%rbp)
		0x48, 0x85, 0xc9, // +0x18 test %rcx, %rcx
		0x0f, 0x84, 0x00, 0x00, 0x00, 0x00, // +0x1b je rel32 [Site 1, 6B]
		0x48, 0xc7, 0x01, 0x00, 0x00, 0x00, 0x00, // +0x21 movq $0, (%rcx)
		0x48, 0xc7, 0x41, 0x08, 0x00, 0x00, 0x00, 0x00, // +0x28 movq $0, 0x8(%rcx)
		0x48, 0x85, 0xff, // +0x30 test %rdi, %rdi
		0x0f, 0x84, 0x00, 0x00, 0x00, 0x00, // +0x33 je rel32
		0x48, 0x8b, 0x87, 0x00, 0x00, 0x00, 0x00, // +0x39 mov <kmigmgrOff>(%rdi), %rax
	}
	migInstRefPrologueMask = []byte{
		0xff, 0xff, 0xff, 0xff,
		0xff, 0xff,
		0xff, 0xff,
		0xff,
		0xff, 0xff, 0xff, 0xff,
		0xff, 0xff, 0xff,
		0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff,
		0xff, 0xff, 0xff,
		0xff, 0xff, 0x00, 0x00, 0x00, 0x00,
		0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff,
		0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff,
		0xff, 0xff, 0xff,
		0xff, 0xff, 0x00, 0x00, 0x00, 0x00,
		0xff, 0xff, 0xff, 0x00, 0x00, 0x00, 0x00,
	}

	migInstRefSite2Sig = []byte{
		0x48, 0x85, 0xd2, // test %rdx, %rdx
		0x0f, 0x84, 0x00, 0x00, 0x00, 0x00, // je rel32 [Site 2: +3, 6B]
		0x48, 0x8b, 0x82, 0x18, 0x01, 0x00, 0x00, // mov 0x118(%rdx), %rax
	}
	migInstRefSite2Mask = []byte{
		0xff, 0xff, 0xff,
		0xff, 0xff, 0x00, 0x00, 0x00, 0x00,
		0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff,
	}

	migInstRefSite3Sig = []byte{
		0x48, 0x8b, 0x45, 0x18, // mov 0x18(%rbp), %rax
		0x48, 0x85, 0xc0, // test %rax, %rax
		0x0f, 0x84, 0x00, 0x00, 0x00, 0x00, // je ...
		0x48, 0x8b, 0x80, 0x48, 0x01, 0x00, 0x00, // mov 0x148(%rax), %rax
		0x48, 0x8d, 0x55, 0x08, // lea 0x8(%rbp), %rdx
		0x4c, 0x89, 0xef, // mov %r13, %rdi
		0x48, 0x8b, 0x40, 0x50, // mov 0x50(%rax), %rax
		0x8b, 0x70, 0x20, // mov 0x20(%rax), %esi
		0xe8, 0x00, 0x00, 0x00, 0x00, // call gisubscriptionGetGPUInstanceSubscription
		0x41, 0x89, 0xc4, // mov %eax, %r12d
		0x85, 0xc0, // test %eax, %eax
		0x0f, 0x85, 0x00, 0x00, 0x00, 0x00, // jne rel32 [Site 3: +0x2c, 6B]
	}
	migInstRefSite3Mask = []byte{
		0xff, 0xff, 0xff, 0xff,
		0xff, 0xff, 0xff,
		0xff, 0xff, 0x00, 0x00, 0x00, 0x00,
		0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff,
		0xff, 0xff, 0xff, 0xff,
		0xff, 0xff, 0xff,
		0xff, 0xff, 0xff, 0xff,
		0xff, 0xff, 0xff,
		0xff, 0x00, 0x00, 0x00, 0x00,
		0xff, 0xff, 0xff,
		0xff, 0xff,
		0xff, 0xff, 0x00, 0x00, 0x00, 0x00,
	}

	migInstRefEpiEaxSig = []byte{
		0x48, 0x89, 0x03, // mov %rax, (%rbx)
		0x44, 0x89, 0xe0, // mov %r12d, %eax
		0x48, 0x89, 0x53, 0x08, // mov %rdx, 0x8(%rbx)
		0x5b,       // pop %rbx [+10]
		0x41, 0x5c, // pop %r12
		0x41, 0x5d, // pop %r13
		0x48, 0x83, 0xc5, 0x30, // add $0x30, %rbp
		0xc3, // ret
	}
	migInstRefEpiR12Sig = []byte{
		0x41, 0xbc, 0x40, 0x00, 0x00, 0x00, // mov $0x40, %r12d
		0x5b,             // pop %rbx [+6]
		0x44, 0x89, 0xe0, // mov %r12d, %eax
		0x41, 0x5c, // pop %r12
		0x41, 0x5d, // pop %r13
		0x48, 0x83, 0xc5, 0x30, // add $0x30, %rbp
		0xc3, // ret
	}
	migInstRefTailPreSig = []byte{
		0x48, 0x8b, 0x45, 0x08, // mov 0x8(%rbp), %rax
		0x48, 0xc7, 0x45, 0x28, 0x00, 0x00, 0x00, 0x00, // movq $0, 0x28(%rbp)
		0x48, 0x8b, 0x80, 0x40, 0x01, 0x00, 0x00, // mov 0x140(%rax), %rax
		0x48, 0x89, 0x45, 0x20, // mov %rax, 0x20(%rbp)
		0xeb, 0x00, // jmp rel8
	}
	migInstRefTailPreMask = []byte{
		0xff, 0xff, 0xff, 0xff,
		0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff,
		0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff,
		0xff, 0xff, 0xff, 0xff,
		0xff, 0x00,
	}
)

func checkRel8(name string, diff int64) (byte, error) {
	if diff < -128 || diff > 127 {
		return 0, fmt.Errorf("branch: %s rel8 displacement %d out of range", name, diff)
	}
	return byte(int8(diff)), nil
}

func checkRel32(name string, diff int64) (uint32, error) {
	if int64(int32(diff)) != diff {
		return 0, fmt.Errorf("branch: %s rel32 displacement 0x%x out of range", name, diff)
	}
	return uint32(int32(diff)), nil
}

func locateMIGVfGiFallback(obj *relocObj) (*PatchSite, error) {
	le := binary.LittleEndian

	// 1. Dynamically locate kmigmgrGetGPUInstanceInfo (R620+ only).
	giFirst, giCount := scanMasked(obj.text, migGIInfoSig, migGIInfoMask)
	if giCount == 0 {
		return nil, fmt.Errorf("window: kmigmgrGetGPUInstanceInfo (mig-vf-gi-fallback) not found in .text (R620+ only): %w", errNotFound)
	}
	if giCount > 1 {
		return nil, fmt.Errorf("unique: %d candidates for kmigmgrGetGPUInstanceInfo (want 1)", giCount)
	}
	giFn, ok := obj.functionAt(uint64(giFirst))
	if !ok || giFn.value != uint64(giFirst) {
		return nil, fmt.Errorf("function: kmigmgrGetGPUInstanceInfo hit 0x%x is not a function entry", giFirst)
	}
	giBody := obj.text[giFn.value : giFn.value+giFn.size]
	if !bytes.Contains(giBody, []byte{0x80, 0xb8, 0x08, 0x0e, 0x00, 0x00, 0x00}) ||
		!bytes.Contains(giBody, []byte{0x3b, 0x90, 0xe8, 0x0d, 0x00, 0x00}) ||
		!bytes.Contains(giBody, []byte{0x48, 0x05, 0xa0, 0x0e, 0x00, 0x00}) ||
		!bytes.Contains(giBody, []byte{0x48, 0x89, 0x01, 0x31, 0xc0, 0xc3}) {
		return nil, fmt.Errorf("window: kmigmgrGetGPUInstanceInfo at 0x%x failed calling-convention/struct verification", giFn.value)
	}

	// 2. Dynamically locate kmigmgrGetInstanceRefFromDevice.
	fnFirst, fnCount := scanMasked(obj.text, migInstRefPrologue, migInstRefPrologueMask)
	if fnCount == 0 {
		return nil, fmt.Errorf("window: kmigmgrGetInstanceRefFromDevice (mig-vf-gi-fallback) not found in .text: %w", errNotFound)
	}
	if fnCount > 1 {
		return nil, fmt.Errorf("unique: %d candidates for kmigmgrGetInstanceRefFromDevice (want 1)", fnCount)
	}
	fn, ok := obj.functionAt(uint64(fnFirst))
	if !ok || fn.value != uint64(fnFirst) {
		return nil, fmt.Errorf("function: kmigmgrGetInstanceRefFromDevice hit 0x%x is not a function entry", fnFirst)
	}
	fnBody := obj.text[fn.value : fn.value+fn.size]
	site1Off := fn.value + 0x1b
	kmigmgrOff := le.Uint32(obj.text[fn.value+0x3c : fn.value+0x40])
	if kmigmgrOff == 0 {
		return nil, fmt.Errorf("window: mig-vf-gi-fallback extracted zero pKernelMIGManager offset in %s", fn.name)
	}

	// 3. Locate Site 2, Site 3, epilogueEax, epilogueR12, and the 111B tail inside fn.
	s2Rel, s2Cnt := scanMasked(fnBody, migInstRefSite2Sig, migInstRefSite2Mask)
	if s2Cnt != 1 {
		return nil, fmt.Errorf("window: mig-vf-gi-fallback Site 2 (pDevice null check) count=%d in %s (want 1)", s2Cnt, fn.name)
	}
	site2Off := fn.value + uint64(s2Rel) + 3

	s3Rel, s3Cnt := scanMasked(fnBody, migInstRefSite3Sig, migInstRefSite3Mask)
	if s3Cnt != 1 {
		return nil, fmt.Errorf("window: mig-vf-gi-fallback Site 3 (gisubscription branch) count=%d in %s (want 1)", s3Cnt, fn.name)
	}
	site3Off := fn.value + uint64(s3Rel) + 0x2c

	epiEaxRel, epiEaxCnt := scanMasked(fnBody, migInstRefEpiEaxSig, bytes.Repeat([]byte{0xff}, len(migInstRefEpiEaxSig)))
	if epiEaxCnt != 1 {
		return nil, fmt.Errorf("window: mig-vf-gi-fallback eax-epilogue count=%d in %s (want 1)", epiEaxCnt, fn.name)
	}
	epilogueEax := fn.value + uint64(epiEaxRel) + 10

	epiR12Rel, epiR12Cnt := scanMasked(fnBody, migInstRefEpiR12Sig, bytes.Repeat([]byte{0xff}, len(migInstRefEpiR12Sig)))
	if epiR12Cnt != 1 {
		return nil, fmt.Errorf("window: mig-vf-gi-fallback r12-epilogue count=%d in %s (want 1)", epiR12Cnt, fn.name)
	}
	epilogueR12 := fn.value + uint64(epiR12Rel) + 6

	tailPreRel, tailPreCnt := scanMasked(fnBody, migInstRefTailPreSig, migInstRefTailPreMask)
	if tailPreCnt != 1 {
		return nil, fmt.Errorf("window: mig-vf-gi-fallback dead-assert tail anchor count=%d in %s (want 1)", tailPreCnt, fn.name)
	}
	tailOff := fn.value + uint64(tailPreRel) + uint64(len(migInstRefTailPreSig))
	tailEnd := tailOff + migVfGiTailWidth
	if tailEnd > uint64(len(obj.text)) {
		return nil, fmt.Errorf("window: mig-vf-gi-fallback tail at 0x%x+%d exceeds .text size 0x%x", tailOff, migVfGiTailWidth, len(obj.text))
	}
	// The 111-byte tail extends across the 10-byte inter-function alignment NOP
	// padding immediately after fn.value+fn.size up to the next 16-byte aligned
	// function entry. Ensure no other .text function overlaps [tailOff, tailEnd).
	for _, other := range obj.textFuncs {
		if other.value == fn.value && other.size == fn.size {
			continue
		}
		if other.value < tailEnd && other.value+other.size > tailOff {
			return nil, fmt.Errorf("window: mig-vf-gi-fallback tail [0x%x..0x%x) overlaps function %s [0x%x..0x%x)",
				tailOff, tailEnd, other.name, other.value, other.value+other.size)
		}
	}

	// 4. Verify zero .rela.text overlaps on Sites 1..3 and exactly 4 PC32/NONE
	//    relocations strictly inside (tailOff, tailOff+111).
	for _, chk := range []struct {
		name string
		off  uint64
	}{
		{"mig-vf-gi-fallback-assert1", site1Off},
		{"mig-vf-gi-fallback-assert2", site2Off},
		{"mig-vf-gi-fallback-branch", site3Off},
	} {
		if err := checkNoRelocOverlap(obj, chk.off, 6, chk.name); err != nil {
			return nil, err
		}
	}

	var tailRelas []objRela
	for _, rel := range obj.textRelasByOff {
		w := relocWriteWidth(rel.typ)
		if rel.offset < tailOff {
			if w > 0 && tailOff-rel.offset < w {
				return nil, fmt.Errorf("relocation: active reloc at 0x%x bleeds into mig-vf-gi-fallback tail 0x%x", rel.offset, tailOff)
			}
			continue
		}
		if rel.offset >= tailOff+migVfGiTailWidth {
			break
		}
		tailRelas = append(tailRelas, rel)
	}
	if len(tailRelas) != 4 {
		return nil, fmt.Errorf("relocation: %d relocations inside mig-vf-gi-fallback tail [0x%x..0x%x) (want 4)", len(tailRelas), tailOff, tailOff+migVfGiTailWidth)
	}

	// 5. Compute dynamic displacements and build all 4 patched instruction sequences.
	s1Disp, err := checkRel32("mig-vf-gi-fallback-assert1", int64(tailOff)-int64(site1Off+6))
	if err != nil {
		return nil, err
	}
	s2Disp, err := checkRel32("mig-vf-gi-fallback-assert2", int64(tailOff)-int64(site2Off+6))
	if err != nil {
		return nil, err
	}
	fallbackEntry := tailOff + 7
	s3Disp, err := checkRel32("mig-vf-gi-fallback-branch", int64(fallbackEntry)-int64(site3Off+6))
	if err != nil {
		return nil, err
	}

	jmpEpiEaxShort, err := checkRel8("mig-vf-gi-fallback-err1f", int64(epilogueEax)-int64(tailOff+0x07))
	if err != nil {
		return nil, err
	}
	jrcxzEpiR12, err := checkRel8("mig-vf-gi-fallback-jrcxz", int64(epilogueR12)-int64(tailOff+0x22))
	if err != nil {
		return nil, err
	}
	callGIDisp, err := checkRel32("mig-vf-gi-fallback-call-gi", int64(giFn.value)-int64(tailOff+0x3c))
	if err != nil {
		return nil, err
	}
	jneEpiR12, err := checkRel8("mig-vf-gi-fallback-jne", int64(epilogueR12)-int64(tailOff+0x40))
	if err != nil {
		return nil, err
	}
	jmpEpiEaxNear, err := checkRel32("mig-vf-gi-fallback-ok-jmp", int64(epilogueEax)-int64(tailOff+0x6e))
	if err != nil {
		return nil, err
	}

	site1New := []byte{0x0f, 0x84, 0, 0, 0, 0}
	le.PutUint32(site1New[2:6], s1Disp)
	site2New := []byte{0x0f, 0x84, 0, 0, 0, 0}
	le.PutUint32(site2New[2:6], s2Disp)
	site3New := []byte{0x0f, 0x85, 0, 0, 0, 0}
	le.PutUint32(site3New[2:6], s3Disp)

	tailNew := make([]byte, 0, migVfGiTailWidth)
	tailNew = append(tailNew,
		0xb8, 0x1f, 0x00, 0x00, 0x00, // +0x00 mov $0x1f, %eax
		0xeb, jmpEpiEaxShort, // +0x05 jmp epilogueEax
		0x48, 0x8b, 0x75, 0x18, // +0x07 mov 0x18(%rbp), %rsi (pSubdevice)
		0x48, 0x8b, 0xb6, 0x60, 0x01, 0x00, 0x00, // +0x0b mov 0x160(%rsi), %rsi (pGpuRes)
		0x48, 0x8b, 0x86, 0xf0, 0x00, 0x00, 0x00, // +0x12 mov 0xf0(%rsi), %rax (pDevice)
		0x48, 0x8b, 0x88, 0xe0, 0x01, 0x00, 0x00, // +0x19 mov 0x1e0(%rax), %rcx (pKHVD)
		0xe3, jrcxzEpiR12, // +0x20 jrcxz epilogueR12 (host client -> original 0x57)
		0x8b, 0x51, 0x1c, // +0x22 mov 0x1c(%rcx), %edx (swizzId)
		0x48, 0x8b, 0xbe, 0xe8, 0x00, 0x00, 0x00, // +0x25 mov 0xe8(%rsi), %rdi (pGpu)
		0x48, 0x8b, 0xb7, // +0x2c mov <kmigmgrOff>(%rdi), %rsi (pKernelMIGManager)
	)
	tailNew = le.AppendUint32(tailNew, kmigmgrOff)
	tailNew = append(tailNew,
		0x48, 0x8d, 0x4d, 0x20, // +0x33 lea 0x20(%rbp), %rcx (&pGI)
		0xe8, // +0x37 call kmigmgrGetGPUInstanceInfo
	)
	tailNew = le.AppendUint32(tailNew, callGIDisp)
	tailNew = append(tailNew,
		0x85, 0xc0, // +0x3c test %eax, %eax
		0x75, jneEpiR12, // +0x3e jne epilogueR12
		0x48, 0x8b, 0x45, 0x20, // +0x40 mov 0x20(%rbp), %rax (pGI)
		0x48, 0x89, 0x03, // +0x44 mov %rax, (%rbx) (pRef->pKernelMIGGpuInstance)
		0x48, 0x05, 0x60, 0x01, 0x00, 0x00, // +0x47 add $0x160, %rax (&pGI->MIGComputeInstance[0])
		0x6a, 0x08, // +0x4d push $0x8
		0x59,                                     // +0x4f pop %rcx
		0x80, 0xb8, 0x38, 0x01, 0x00, 0x00, 0x00, // +0x50 cmpb $0x0, 0x138(%rax) (pCI->bValid)
		0x75, 0x0a, // +0x57 jne +0x0a (-> +0x63)
		0x48, 0x05, 0x90, 0x01, 0x00, 0x00, // +0x59 add $0x190, %rax (stride 0x190)
		0xe2, 0xef, // +0x5f loop -0x11 (-> +0x50)
		0xeb, 0x04, // +0x61 jmp +0x04 (-> +0x67)
		0x48, 0x89, 0x43, 0x08, // +0x63 mov %rax, 0x8(%rbx) (pRef->pMIGComputeInstance)
		0x31, 0xc0, // +0x67 xor %eax, %eax
		0xe9, // +0x69 jmp epilogueEax
	)
	tailNew = le.AppendUint32(tailNew, jmpEpiEaxNear)
	tailNew = append(tailNew, 0x90) // +0x6e nop
	if len(tailNew) != migVfGiTailWidth {
		return nil, fmt.Errorf("internal: mig-vf-gi-fallback tail width=%d, want %d", len(tailNew), migVfGiTailWidth)
	}

	// 6. Verify all 4 sites and all 4 relocations agree on stock vs patched state.
	s1Cur := append([]byte(nil), obj.text[site1Off:site1Off+6]...)
	s2Cur := append([]byte(nil), obj.text[site2Off:site2Off+6]...)
	s3Cur := append([]byte(nil), obj.text[site3Off:site3Off+6]...)
	tailCur := append([]byte(nil), obj.text[tailOff:tailOff+migVfGiTailWidth]...)

	s1Patched := bytes.Equal(s1Cur, site1New)
	s2Patched := bytes.Equal(s2Cur, site2New)
	s3Patched := bytes.Equal(s3Cur, site3New)
	tailPatched := bytes.Equal(tailCur, tailNew)

	if !(s1Patched == s2Patched && s2Patched == s3Patched && s3Patched == tailPatched) {
		return nil, fmt.Errorf("state: mig-vf-gi-fallback sites disagree (assert1=%t assert2=%t branch=%t tail=%t); file is partly edited",
			s1Patched, s2Patched, s3Patched, tailPatched)
	}
	patched := tailPatched

	wantRelType := elf.R_X86_64_PC32
	if patched {
		wantRelType = elf.R_X86_64_NONE
	}
	relaOffs := make([]uint64, 0, len(tailRelas))
	for _, rel := range tailRelas {
		if rel.offset <= tailOff || rel.offset+4 > tailOff+migVfGiTailWidth {
			return nil, fmt.Errorf("relocation: mig-vf-gi-fallback tail reloc at 0x%x out of interior bounds (0x%x..0x%x]", rel.offset, tailOff, tailOff+migVfGiTailWidth)
		}
		if rel.addend != -4 || rel.typ != wantRelType {
			st, wantName := "stock", "R_X86_64_PC32"
			if patched {
				st, wantName = "patched", "R_X86_64_NONE"
			}
			return nil, fmt.Errorf("state: mig-vf-gi-fallback is %s and tail relocation at 0x%x is not %s; file is partly edited", st, rel.offset, wantName)
		}
		if !patched && obj.text[rel.offset-1] != 0xe8 {
			return nil, fmt.Errorf("relocation: mig-vf-gi-fallback stock tail reloc at 0x%x is not preceded by call opcode 0xe8", rel.offset)
		}
		relaOffs = append(relaOffs, rel.fileOffset)
	}

	if !patched {
		s1Tgt := int64(site1Off+6) + int64(int32(le.Uint32(s1Cur[2:6])))
		s2Tgt := int64(site2Off+6) + int64(int32(le.Uint32(s2Cur[2:6])))
		s3Tgt := int64(site3Off+6) + int64(int32(le.Uint32(s3Cur[2:6])))
		if s1Tgt < int64(tailOff) || uint64(s1Tgt) >= tailOff+migVfGiTailWidth {
			return nil, fmt.Errorf("branch: mig-vf-gi-fallback stock Site 1 target 0x%x outside tail [0x%x..0x%x)", s1Tgt, tailOff, tailOff+migVfGiTailWidth)
		}
		if s2Tgt < int64(tailOff) || uint64(s2Tgt) >= tailOff+migVfGiTailWidth || s2Tgt == s1Tgt {
			return nil, fmt.Errorf("branch: mig-vf-gi-fallback stock Site 2 target 0x%x outside tail or equal to Site 1", s2Tgt)
		}
		if uint64(s3Tgt) != epilogueR12 {
			return nil, fmt.Errorf("branch: mig-vf-gi-fallback stock Site 3 target 0x%x != r12-epilogue 0x%x", s3Tgt, epilogueR12)
		}
		// Confirm the two dead assert blocks carry kernel_mig_manager.c file-ID 0x0ebeb81a
		// and mov $0x1f, %r12d (NV_ERR_INVALID_ARGUMENT).
		if bytes.Count(tailCur, []byte{0xbf, 0x1a, 0xb8, 0xbe, 0x0e}) != 2 ||
			bytes.Count(tailCur, []byte{0x41, 0xbc, 0x1f, 0x00, 0x00, 0x00}) != 2 {
			return nil, fmt.Errorf("window: mig-vf-gi-fallback stock tail at 0x%x missing expected dead-assert markers", tailOff)
		}
		// If the tail uses inter-function alignment padding past fn.value+fn.size,
		// verify those trailing bytes are pure alignment NOP padding (never live code).
		if fnEnd := fn.value + fn.size; tailEnd > fnEnd {
			pad := obj.text[fnEnd:tailEnd]
			isAlignNop := bytes.Equal(pad, []byte{0x66, 0x2e, 0x0f, 0x1f, 0x84, 0x00, 0x00, 0x00, 0x00, 0x00})
			if !isAlignNop {
				allNop90 := true
				for _, b := range pad {
					if b != 0x90 {
						allNop90 = false
						break
					}
				}
				if !allNop90 {
					return nil, fmt.Errorf("window: mig-vf-gi-fallback trailing padding [0x%x..0x%x) is not alignment NOPs (%x)", fnEnd, tailEnd, pad)
				}
			}
		}
	}

	extra := []PatchSite{
		{
			Name:       "mig-vf-gi-fallback-assert1",
			FileOffset: obj.textOff + site1Off,
			TextOffset: site1Off,
			Width:      6,
			Patched:    patched,
			OldBytes:   s1Cur,
			NewBytes:   site1New,
		},
		{
			Name:       "mig-vf-gi-fallback-assert2",
			FileOffset: obj.textOff + site2Off,
			TextOffset: site2Off,
			Width:      6,
			Patched:    patched,
			OldBytes:   s2Cur,
			NewBytes:   site2New,
		},
		{
			Name:       "mig-vf-gi-fallback-branch",
			FileOffset: obj.textOff + site3Off,
			TextOffset: site3Off,
			Width:      6,
			Patched:    patched,
			OldBytes:   s3Cur,
			NewBytes:   site3New,
		},
	}
	for i := range extra {
		fillSiteFunc(obj, &extra[i])
	}

	out := &PatchSite{
		Name:        "mig-vf-gi-fallback",
		FileOffset:  obj.textOff + tailOff,
		TextOffset:  tailOff,
		Width:       migVfGiTailWidth,
		Patched:     patched,
		OldBytes:    tailCur,
		NewBytes:    tailNew,
		RelaOffsets: relaOffs,
		extraSites:  extra,
	}
	fillSiteFunc(obj, out)
	return out, nil
}

// ------------------------------------------------------------ mig-rollback-status (M10, R620-only, 73B across 4 sites)
// Fixes a stock R620 CPU-RM bug in migmgrSetMIGState where a bEnable=1 failure
// (for example kmigmgrCreateGPUInstanceCheck returning NV_ERR_STATE_IN_USE 0x63)
// rolls back pGrMgr->0x310->0x2a0 to the embedded &pGr0->0x12b8 address and then
// overwrites %r15d with 0 (NV_OK) on the shared cleanup path. Subsequent -dgi
// teardown then passed &pGr0->0x12b8 to portMemFree -> os_free_mem -> kfree().
//
// Uses the unused local frame slot 0x60(%rbp) (strictly inside sub $0x70,%rbp)
// and reuses two dead endbr64;ret stub call blocks strictly inside the function:
//   - Entry site (6B, 0 relocs): redirects jne enableTarget to initStub, which
//     sets 0x60(%rbp) = 0x40 (NV_ERR_INVALID_STATE) on bEnable!=0 or 0 on bEnable==0
//     without modifying any register.
//   - Init-cave site (33B, 1 dead-stub reloc zeroed): captures exact %r14d error
//     in 0x60(%rbp) on the 0xcb1 failure path and hosts the 22B initStub.
//   - Check-cave site (29B, 1 dead-stub reloc zeroed): captures exact %r14d error
//     (e.g. 0x63 NV_ERR_STATE_IN_USE) on the 0xc49 kmigmgrCreateGPUInstanceCheck
//     failure path and hosts the 19B checkStub.
//   - Check site (5B, 0 relocs): redirects `mov %eax,%r15d; test %eax,%eax` to
//     checkStub, which substitutes 0x60(%rbp) into %r15d whenever non-zero while
//     leaving normal bEnable=0 teardown and bEnable=1 success untouched.
const (
	migRollbackInitCaveWidth  = 33
	migRollbackCheckCaveWidth = 29
)

var (
	migRollbackAllocSig = []byte{
		0x4d, 0x8b, 0xbc, 0x24, 0x10, 0x03, 0x00, 0x00, // mov 0x310(%r12), %r15
		0xbf, 0xf8, 0x00, 0x00, 0x00, // mov $0xf8, %edi
		0xe8, 0x00, 0x00, 0x00, 0x00, // call portMemAllocNonPaged
		0x49, 0x89, 0x87, 0xa0, 0x02, 0x00, 0x00, // mov %rax, 0x2a0(%r15)
	}
	migRollbackAllocMask = []byte{
		0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff,
		0xff, 0xff, 0xff, 0xff, 0xff,
		0xff, 0x00, 0x00, 0x00, 0x00,
		0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff,
	}

	migRollbackEntryPrefix = []byte{
		0x80, 0x7d, 0x08, 0x00, // cmpb $0x0, 0x8(%rbp)
		0x88, 0x45, 0x4e, // mov %al, 0x4e(%rbp)
		0x8b, 0x83, 0x80, 0x02, 0x00, 0x00, // mov 0x280(%rbx), %eax
		0x89, 0x45, 0x48, // mov %eax, 0x48(%rbp)
		0x49, 0x8b, 0x85, 0xe8, 0x22, 0x00, 0x00, // mov 0x22e8(%r13), %rax
		0x48, 0x89, 0x45, 0x40, // mov %rax, 0x40(%rbp)
	}

	migRollbackEnableTargetSig = []byte{
		0x49, 0x8b, 0x85, 0x80, 0x23, 0x00, 0x00, // mov 0x2380(%r13), %rax
		0x4c, 0x89, 0xef, // mov %r13, %rdi
		0x48, 0x89, 0x45, 0x50, // mov %rax, 0x50(%rbp)
		0xe8, // call _nv000318rm
	}

	migRollbackCheckWindow = []byte{
		0x48, 0x8b, 0x86, 0xe0, 0x01, 0x00, 0x00, // mov 0x1e0(%rsi), %rax
		0xe8, 0x00, 0x00, 0x00, 0x00, // call __x86_indirect_thunk_rax
		0x00, 0x00, 0x00, 0x00, 0x00, // [Site 2, +12, 5B]
		0x0f, 0x84, 0x00, 0x00, 0x00, 0x00, // je rel32
		0x3d, 0x06, 0x00, 0x01, 0x00, // cmp $0x10006, %eax
		0x0f, 0x84, 0x00, 0x00, 0x00, 0x00, // je rel32
	}
	migRollbackCheckWindowMask = []byte{
		0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff,
		0xff, 0x00, 0x00, 0x00, 0x00,
		0x00, 0x00, 0x00, 0x00, 0x00,
		0xff, 0xff, 0x00, 0x00, 0x00, 0x00,
		0xff, 0xff, 0xff, 0xff, 0xff,
		0xff, 0xff, 0x00, 0x00, 0x00, 0x00,
	}

	migRollbackJmp1TargetSig = []byte{
		0x48, 0x8b, 0x75, 0x38, // mov 0x38(%rbp), %rsi
		0x31, 0xd2, // xor %edx, %edx
		0x4c, 0x89, 0xef, // mov %r13, %rdi
		0x48, 0x8b, 0x86, 0x58, 0x08, 0x00, 0x00, // mov 0x858(%rsi), %rax
		0xe8, // call __x86_indirect_thunk_rax
	}

	migRollbackJmp2TargetSig = []byte{
		0x80, 0x7d, 0x08, 0x00, // cmpb $0x0, 0x8(%rbp)
		0x0f, 0x84, 0x00, 0x00, 0x00, 0x00, // je rel32
		0x80, 0x7d, 0x1c, 0x00, // cmpb $0x0, 0x1c(%rbp) [+10]
		0x0f, 0x84, // je rel32
	}
	migRollbackJmp2TargetMask = []byte{
		0xff, 0xff, 0xff, 0xff,
		0xff, 0xff, 0x00, 0x00, 0x00, 0x00,
		0xff, 0xff, 0xff, 0xff,
		0xff, 0xff,
	}

	migRollbackInitCavePrefix = []byte{
		0x89, 0xc2, // mov %eax, %edx
		0xbe, 0x00, 0x10, 0xb1, 0x0c, // mov $0xcb11000, %esi
		0xbf, 0x07, 0xf5, 0x4c, 0x0e, // mov $0xe4cf507, %edi
		0x31, 0xc0, // xor %eax, %eax
		0xe8, 0x00, 0x00, 0x00, 0x00, // call log
	}
	migRollbackCheckCavePrefix = []byte{
		0x89, 0xc2, // mov %eax, %edx
		0xbe, 0x00, 0x10, 0x49, 0x0c, // mov $0xc491000, %esi
		0xbf, 0x07, 0xf5, 0x4c, 0x0e, // mov $0xe4cf507, %edi
		0x31, 0xc0, // xor %eax, %eax
		0xe8, 0x00, 0x00, 0x00, 0x00, // call log
	}
	migRollbackCavePrefixMask = []byte{
		0xff, 0xff,
		0xff, 0xff, 0xff, 0xff, 0xff,
		0xff, 0xff, 0xff, 0xff, 0xff,
		0xff, 0xff,
		0xff, 0x00, 0x00, 0x00, 0x00,
	}
)

func isMigRollbackPad(b []byte, canonical []byte) bool {
	if bytes.Equal(b, canonical) {
		return true
	}
	for _, c := range b {
		if c != 0x90 {
			return false
		}
	}
	return len(b) == len(canonical)
}

func locateMIGRollbackStatus(obj *relocObj) (*PatchSite, error) {
	le := binary.LittleEndian

	// 1. Dynamically locate migmgrSetMIGState via its R620-only 0xf8 allocation.
	allocFirst, allocCount := scanMasked(obj.text, migRollbackAllocSig, migRollbackAllocMask)
	if allocCount == 0 {
		return nil, fmt.Errorf("window: migmgrSetMIGState 0xf8 alloc (mig-rollback-status) not found in .text (R620+ only): %w", errNotFound)
	}
	if allocCount > 1 {
		return nil, fmt.Errorf("unique: %d candidates for mig-rollback-status alloc in .text (want 1)", allocCount)
	}
	fn, ok := obj.functionAt(uint64(allocFirst))
	if !ok {
		return nil, fmt.Errorf("function: mig-rollback-status alloc 0x%x is not inside a function", allocFirst)
	}
	fnBody := obj.text[fn.value : fn.value+fn.size]

	// Guard: verify sub $0x70, %rbp in prologue so 0x60(%rbp) is strictly inside frame.
	proEnd := 32
	if proEnd > len(fnBody) {
		proEnd = len(fnBody)
	}
	if !bytes.Contains(fnBody[:proEnd], []byte{0x48, 0x83, 0xed, 0x70}) {
		return nil, fmt.Errorf("window: mig-rollback-status %s prologue missing sub $0x70,%%rbp frame allocation", fn.name)
	}

	// 2. Locate all 4 patch sites and their invariant branch targets inside fn.
	entryRel, entryCnt := scanMasked(fnBody, migRollbackEntryPrefix, bytes.Repeat([]byte{0xff}, len(migRollbackEntryPrefix)))
	if entryCnt != 1 {
		return nil, fmt.Errorf("window: mig-rollback-status entry branch prefix count=%d in %s (want 1)", entryCnt, fn.name)
	}
	site1Off := fn.value + uint64(entryRel) + uint64(len(migRollbackEntryPrefix))
	disableTarget := site1Off + 6

	enRel, enCnt := scanMasked(fnBody, migRollbackEnableTargetSig, bytes.Repeat([]byte{0xff}, len(migRollbackEnableTargetSig)))
	if enCnt != 1 {
		return nil, fmt.Errorf("window: mig-rollback-status enableTarget count=%d in %s (want 1)", enCnt, fn.name)
	}
	enableTarget := fn.value + uint64(enRel)

	chkRel, chkCnt := scanMasked(fnBody, migRollbackCheckWindow, migRollbackCheckWindowMask)
	if chkCnt != 1 {
		return nil, fmt.Errorf("window: mig-rollback-status check window count=%d in %s (want 1)", chkCnt, fn.name)
	}
	site2Off := fn.value + uint64(chkRel) + 12

	j1Rel, j1Cnt := scanMasked(fnBody, migRollbackJmp1TargetSig, bytes.Repeat([]byte{0xff}, len(migRollbackJmp1TargetSig)))
	if j1Cnt != 1 {
		return nil, fmt.Errorf("window: mig-rollback-status jmpTarget1 count=%d in %s (want 1)", j1Cnt, fn.name)
	}
	jmpTarget1 := fn.value + uint64(j1Rel)

	j2Rel, j2Cnt := scanMasked(fnBody, migRollbackJmp2TargetSig, migRollbackJmp2TargetMask)
	if j2Cnt != 1 {
		return nil, fmt.Errorf("window: mig-rollback-status jmpTarget2 count=%d in %s (want 1)", j2Cnt, fn.name)
	}
	jmpTarget2 := fn.value + uint64(j2Rel) + 10

	initPreRel, initPreCnt := scanMasked(fnBody, migRollbackInitCavePrefix, migRollbackCavePrefixMask)
	if initPreCnt != 1 {
		return nil, fmt.Errorf("window: mig-rollback-status init-cave prefix count=%d in %s (want 1)", initPreCnt, fn.name)
	}
	site3Off := fn.value + uint64(initPreRel) + uint64(len(migRollbackInitCavePrefix))
	if site3Off+migRollbackInitCaveWidth > fn.value+fn.size {
		return nil, fmt.Errorf("window: mig-rollback-status init-cave at 0x%x+%d exceeds %s", site3Off, migRollbackInitCaveWidth, fn.name)
	}

	chkPreRel, chkPreCnt := scanMasked(fnBody, migRollbackCheckCavePrefix, migRollbackCavePrefixMask)
	if chkPreCnt != 1 {
		return nil, fmt.Errorf("window: mig-rollback-status check-cave prefix count=%d in %s (want 1)", chkPreCnt, fn.name)
	}
	site4Off := fn.value + uint64(chkPreRel) + uint64(len(migRollbackCheckCavePrefix))
	if site4Off+migRollbackCheckCaveWidth > fn.value+fn.size {
		return nil, fmt.Errorf("window: mig-rollback-status check-cave at 0x%x+%d exceeds %s", site4Off, migRollbackCheckCaveWidth, fn.name)
	}

	// 3. Build exact dynamic replacement bytes for all 4 sites.
	initStub := site3Off + 9
	checkStub := site4Off + 9

	s1Disp, err := checkRel32("mig-rollback-status-entry", int64(initStub)-int64(site1Off+5))
	if err != nil {
		return nil, err
	}
	s2Disp, err := checkRel32("mig-rollback-status-check", int64(checkStub)-int64(site2Off+5))
	if err != nil {
		return nil, err
	}
	s3Jmp1Disp, err := checkRel32("mig-rollback-status-init-jmp1", int64(jmpTarget1)-int64(site3Off+9))
	if err != nil {
		return nil, err
	}
	s3EnDisp, err := checkRel32("mig-rollback-status-init-enable", int64(enableTarget)-int64(site3Off+0x16))
	if err != nil {
		return nil, err
	}
	s3DisDisp, err := checkRel32("mig-rollback-status-init-disable", int64(disableTarget)-int64(site3Off+0x1f))
	if err != nil {
		return nil, err
	}
	s4Jmp2Disp, err := checkRel32("mig-rollback-status-check-jmp2", int64(jmpTarget2)-int64(site4Off+9))
	if err != nil {
		return nil, err
	}
	s4ResumeDisp, err := checkRel32("mig-rollback-status-check-resume", int64(site2Off+5)-int64(site4Off+0x1c))
	if err != nil {
		return nil, err
	}

	site1New := []byte{0xe9, 0, 0, 0, 0, 0x90}
	le.PutUint32(site1New[1:5], s1Disp)

	site2New := []byte{0xe9, 0, 0, 0, 0}
	le.PutUint32(site2New[1:5], s2Disp)

	site3New := make([]byte, 0, migRollbackInitCaveWidth)
	site3New = append(site3New,
		0x44, 0x89, 0x75, 0x60, // +0x00 mov %r14d, 0x60(%rbp)
		0xe9, // +0x04 jmp jmpTarget1
	)
	site3New = le.AppendUint32(site3New, s3Jmp1Disp)
	site3New = append(site3New,
		0xc7, 0x45, 0x60, 0x40, 0x00, 0x00, 0x00, // +0x09 movl $0x40, 0x60(%rbp) (NV_ERR_INVALID_STATE; preserves ZF)
		0x0f, 0x85, // +0x10 jne enableTarget
	)
	site3New = le.AppendUint32(site3New, s3EnDisp)
	site3New = append(site3New,
		0x83, 0x65, 0x60, 0x00, // +0x16 andl $0, 0x60(%rbp) (clear on bEnable == 0)
		0xe9, // +0x1a jmp disableTarget
	)
	site3New = le.AppendUint32(site3New, s3DisDisp)
	site3New = append(site3New, 0x90, 0x90) // +0x1f nop; nop
	if len(site3New) != migRollbackInitCaveWidth {
		return nil, fmt.Errorf("internal: mig-rollback-status init-cave width=%d, want %d", len(site3New), migRollbackInitCaveWidth)
	}

	site4New := make([]byte, 0, migRollbackCheckCaveWidth)
	site4New = append(site4New,
		0x44, 0x89, 0x75, 0x60, // +0x00 mov %r14d, 0x60(%rbp) (captures exact kmigmgrCreateGPUInstanceCheck status)
		0xe9, // +0x04 jmp jmpTarget2
	)
	site4New = le.AppendUint32(site4New, s4Jmp2Disp)
	site4New = append(site4New,
		0x41, 0x89, 0xc7, // +0x09 mov %eax, %r15d
		0x8b, 0x4d, 0x60, // +0x0c mov 0x60(%rbp), %ecx
		0x85, 0xc9, // +0x0f test %ecx, %ecx
		0x44, 0x0f, 0x45, 0xf9, // +0x11 cmovne %ecx, %r15d
		0x85, 0xc0, // +0x15 test %eax, %eax
		0xe9, // +0x17 jmp site2Off+5
	)
	site4New = le.AppendUint32(site4New, s4ResumeDisp)
	site4New = append(site4New, 0x90) // +0x1c nop
	if len(site4New) != migRollbackCheckCaveWidth {
		return nil, fmt.Errorf("internal: mig-rollback-status check-cave width=%d, want %d", len(site4New), migRollbackCheckCaveWidth)
	}

	// 4. Verify all 4 sites agree on stock vs patched state.
	s1Cur := append([]byte(nil), obj.text[site1Off:site1Off+6]...)
	s2Cur := append([]byte(nil), obj.text[site2Off:site2Off+5]...)
	s3Cur := append([]byte(nil), obj.text[site3Off:site3Off+migRollbackInitCaveWidth]...)
	s4Cur := append([]byte(nil), obj.text[site4Off:site4Off+migRollbackCheckCaveWidth]...)

	s1Patched := bytes.Equal(s1Cur, site1New)
	s2Patched := bytes.Equal(s2Cur, site2New)
	s3Patched := bytes.Equal(s3Cur, site3New)
	s4Patched := bytes.Equal(s4Cur, site4New)
	if !(s1Patched == s2Patched && s2Patched == s3Patched && s3Patched == s4Patched) {
		return nil, fmt.Errorf("state: mig-rollback-status sites disagree (entry=%t check=%t init=%t checkcave=%t); file is partly edited",
			s1Patched, s2Patched, s3Patched, s4Patched)
	}
	patched := s4Patched

	// 5. Verify zero relocations on Sites 1 & 2, and strictly 1 dead-stub relocation on each cave.
	if err := checkNoRelocOverlap(obj, site1Off, 6, "mig-rollback-status-entry"); err != nil {
		return nil, err
	}
	if err := checkNoRelocOverlap(obj, site2Off, 5, "mig-rollback-status-check"); err != nil {
		return nil, err
	}
	rel3, err := verifyDeadStubReloc(obj, "mig-rollback-status-init", site3Off, migRollbackInitCaveWidth, site3Off+0x0e, patched)
	if err != nil {
		return nil, err
	}
	rel4, err := verifyDeadStubReloc(obj, "mig-rollback-status", site4Off, migRollbackCheckCaveWidth, site4Off+0x0e, patched)
	if err != nil {
		return nil, err
	}

	// 6. On stock objects, strictly verify every untouched stock instruction & branch target.
	if !patched {
		wantS1Disp, err := checkRel32("mig-rollback-status-stock-entry", int64(enableTarget)-int64(disableTarget))
		if err != nil {
			return nil, err
		}
		wantS1 := []byte{0x0f, 0x85, 0, 0, 0, 0}
		le.PutUint32(wantS1[2:6], wantS1Disp)
		if !bytes.Equal(s1Cur, wantS1) {
			return nil, fmt.Errorf("window: mig-rollback-status stock entry at 0x%x got %x, want %x", site1Off, s1Cur, wantS1)
		}
		if !bytes.Equal(s2Cur, []byte{0x41, 0x89, 0xc7, 0x85, 0xc0}) {
			return nil, fmt.Errorf("window: mig-rollback-status stock check at 0x%x got %x, want 4189c785c0", site2Off, s2Cur)
		}
		wantS3Head := []byte{0xba, 0xb1, 0x0c, 0x00, 0x00, 0x44, 0x89, 0xf6, 0xbf, 0x04, 0x00, 0x00, 0x00, 0xe8}
		wantS3JmpDisp, err := checkRel32("mig-rollback-status-stock-s3jmp", int64(jmpTarget1)-int64(site3Off+23))
		if err != nil {
			return nil, err
		}
		if !bytes.Equal(s3Cur[:14], wantS3Head) || s3Cur[18] != 0xe9 || le.Uint32(s3Cur[19:23]) != wantS3JmpDisp ||
			!isMigRollbackPad(s3Cur[23:33], []byte{0x66, 0x2e, 0x0f, 0x1f, 0x84, 0x00, 0x00, 0x00, 0x00, 0x00}) {
			return nil, fmt.Errorf("window: mig-rollback-status stock init-cave at 0x%x failed structural verification", site3Off)
		}
		wantS4Head := []byte{0xba, 0x49, 0x0c, 0x00, 0x00, 0x44, 0x89, 0xf6, 0xbf, 0x04, 0x00, 0x00, 0x00, 0xe8}
		wantS4JmpDisp, err := checkRel32("mig-rollback-status-stock-s4jmp", int64(jmpTarget2)-int64(site4Off+23))
		if err != nil {
			return nil, err
		}
		if !bytes.Equal(s4Cur[:14], wantS4Head) || s4Cur[18] != 0xe9 || le.Uint32(s4Cur[19:23]) != wantS4JmpDisp ||
			!isMigRollbackPad(s4Cur[23:29], []byte{0x66, 0x0f, 0x1f, 0x44, 0x00, 0x00}) {
			return nil, fmt.Errorf("window: mig-rollback-status stock check-cave at 0x%x failed structural verification", site4Off)
		}
	}

	extra := []PatchSite{
		{
			Name:       "mig-rollback-status-init",
			FileOffset: obj.textOff + site3Off,
			TextOffset: site3Off,
			Width:      migRollbackInitCaveWidth,
			Patched:    patched,
			OldBytes:   s3Cur,
			NewBytes:   site3New,
			RelaOffset: rel3.fileOffset,
		},
		{
			Name:       "mig-rollback-status-entry",
			FileOffset: obj.textOff + site1Off,
			TextOffset: site1Off,
			Width:      6,
			Patched:    patched,
			OldBytes:   s1Cur,
			NewBytes:   site1New,
		},
		{
			Name:       "mig-rollback-status-check",
			FileOffset: obj.textOff + site2Off,
			TextOffset: site2Off,
			Width:      5,
			Patched:    patched,
			OldBytes:   s2Cur,
			NewBytes:   site2New,
		},
	}
	for i := range extra {
		fillSiteFunc(obj, &extra[i])
	}

	out := &PatchSite{
		Name:       "mig-rollback-status",
		FileOffset: obj.textOff + site4Off,
		TextOffset: site4Off,
		Width:      migRollbackCheckCaveWidth,
		Patched:    patched,
		OldBytes:   s4Cur,
		NewBytes:   site4New,
		RelaOffset: rel4.fileOffset,
		extraSites: extra,
	}
	fillSiteFunc(obj, out)
	return out, nil
}

// ------------------------------------------------------------ het-shortfall (Unified R580 + R620)
// Suppresses the pmaGetLargestFree shortfall branch in kvgpumgrSetSupportedPlacementIds
// (0f 82 rel32 -> 90 90 90 90 90 90) so exact-GiB consumer cards keep
// heterogeneousTimesliceSizesSupported = NV_TRUE.
var (
	hetShortfallCode = []byte{
		0x48, 0xf7, 0xda, // neg  %rdx
		0x48, 0x21, 0xd0, // and  %rdx, <vmmuMinReg>
		0x4c, 0x89, 0xc2, // mov  <totalVmmuReg>, %rdx
		0x4c, 0x01, 0xc0, // add  %r8, %rax
		0x48, 0x0f, 0xaf, 0xd1, // imul %rcx, %rdx
		0x48, 0x29, 0xc0, // sub  <vmmuMinReg>, %rax
		0x48, 0x39, 0xd0, // cmp  %rdx, %rax
		0x0f, 0x82, 0x00, 0x00, 0x00, 0x00, // jb   rel32  [edit offset 22, width 6]
	}
	hetShortfallMask = []byte{
		0xff, 0xff, 0xff,
		0xfe, 0xff, 0xf8,
		0xff, 0xff, 0xc7,
		0xff, 0xff, 0xff,
		0xff, 0xff, 0xff, 0xff,
		0xfb, 0xff, 0xc7,
		0xff, 0xff, 0xff,
		0xff, 0xff, 0x00, 0x00, 0x00, 0x00,
	}
	hetShortfallWindows     = []rowWindow{{code: hetShortfallCode, mask: hetShortfallMask}}
	hetShortfallPatched     = []byte{0x90, 0x90, 0x90, 0x90, 0x90, 0x90}
	hetShortfallPatchedMask = []byte{0xff, 0xff, 0xff, 0xff, 0xff, 0xff}
	hetShortfallEdit        = rowEdit{offset: 22, patched: hetShortfallPatched, patchedMask: hetShortfallPatchedMask}
)

func locateHetShortfall(obj *relocObj) (*PatchSite, error) {
	m, err := findWindow("het-shortfall", obj, hetShortfallWindows, hetShortfallEdit)
	if err != nil {
		return nil, err
	}
	at := obj.text[m.textOffset:]

	// Structural check 1: <vmmuMinReg> in `and %rdx, <reg>` MUST equal <vmmuMinReg> in `sub <reg>, %rax`.
	regAnd := ((at[3] & 1) << 3) | (at[5] & 7)
	regSub := (((at[16] >> 2) & 1) << 3) | ((at[18] >> 3) & 7)
	if regAnd != regSub {
		return nil, fmt.Errorf("window: het-shortfall vmmuMin register mismatch (and=r%d sub=r%d)", regAnd, regSub)
	}

	// Structural check 2: enclosing function must exist (kvgpumgrSetSupportedPlacementIds).
	jbOff := m.textOffset + 22
	fn, ok := obj.functionAt(jbOff)
	if !ok {
		return nil, fmt.Errorf("function: het-shortfall site 0x%x is not inside a function", jbOff)
	}

	// Structural check 3: zero .rela.text overlap on [jbOff, jbOff+6).
	if err := checkNoRelocOverlap(obj, jbOff, 6, "het-shortfall"); err != nil {
		return nil, err
	}

	// Structural check 4: when stock, verify jb target lies inside fn and contains
	// kernel_vgpu_mgr.c file-ID hash (0x0e0bf4d9) + movb $0, 0x134c39/0x134c41(...).
	if m.state == 0 {
		rel32 := int32(binary.LittleEndian.Uint32(at[24:28]))
		tgt := int64(jbOff) + 6 + int64(rel32)
		if tgt < int64(fn.value) || uint64(tgt) >= fn.value+fn.size {
			return nil, fmt.Errorf("branch: het-shortfall jb target 0x%x outside %s", tgt, fn.name)
		}
		end := uint64(tgt) + 0x60
		if end > fn.value+fn.size {
			end = fn.value + fn.size
		}
		tblock := obj.text[tgt:end]
		if !bytes.Contains(tblock, []byte{0xbf, 0xd9, 0xf4, 0x0b, 0x0e}) {
			return nil, fmt.Errorf("branch: het-shortfall target 0x%x missing kernel_vgpu_mgr.c NV_PRINTF file-ID 0x0e0bf4d9", tgt)
		}
		if !bytes.Contains(tblock, []byte{0x39, 0x4c, 0x13, 0x00, 0x00}) &&
			!bytes.Contains(tblock, []byte{0x41, 0x4c, 0x13, 0x00, 0x00}) {
			return nil, fmt.Errorf("branch: het-shortfall target 0x%x does not clear heterogeneousTimesliceSizesSupported", tgt)
		}
	}

	site := makeWindowSite("het-shortfall", obj, hetShortfallWindows[0], hetShortfallEdit, m)
	if m.state == 0 {
		// Capture exact stock rel32 bytes (not zeroed template bytes) for CompareText / revert.
		site.OldBytes = append([]byte(nil), at[22:28]...)
	}
	return site, nil
}
