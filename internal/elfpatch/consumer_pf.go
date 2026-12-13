// SPDX-License-Identifier: MIT

package elfpatch

import (
	"bytes"
	"debug/elf"
	"encoding/binary"
	"fmt"
	"sort"
)

// ConsumerPFBaselineRows returns the ordered baseline Closed CPU-RM rows that
// restore stock host PF scheduling, scrubbing, context resolution, BAR1, page
// tables, RC watchdog, power features, and non-SR-IOV CBC behavior across R580
// and R615/R620 builds.
func ConsumerPFBaselineRows() []string {
	return []string{
		"swrl-overrun-guard",
		"host-scrub-on-free",
		"swrl-pf-maxcount",
		"p2p-sriov-gfid",
		"sriov-pf-ctx-hostdev",
		"sriov-pf-ctx-plugin",
		"p2p-vgx-bar1",
		"pf-pma-client-ptables",
		"vgx-rc-watchdog-restore",
		"vgx-power-feature-restore",
		"vgx-force-p2p-restore",
		"vgx-timeout-restore",
		"pf-nonsriov-raw-cbc",
		"pf-profiling-admin-policy",
	}
}

// ConsumerPFDisplayRows returns the display-gated (KeepBootDisplay) Closed
// CPU-RM rows that restore primary boot-device detection, deferred VBlank
// servicing, and host PF NVFBC session construction.
func ConsumerPFDisplayRows() []string {
	return []string{
		"vgx-primary-device-restore",
		"display-deferred-vblank",
		"display-nvfbc-host",
	}
}

// DeduplicateRows merges one or more row lists while preserving first-seen
// order so shared rows (such as p2p-vgx-bar1 and p2p-sriov-gfid when combined
// with P2PSameGenRows/P2PCrossGenRows) are never located or applied twice.
func DeduplicateRows(lists ...[]string) []string {
	total := 0
	for _, l := range lists {
		total += len(l)
	}
	out := make([]string, 0, total)
	seen := make(map[string]struct{}, total)
	for _, l := range lists {
		for _, name := range l {
			if _, ok := seen[name]; ok {
				continue
			}
			seen[name] = struct{}{}
			out = append(out, name)
		}
	}
	return out
}

// PatchObjectRows validates and applies an explicit ordered list of rows to a
// copy of data without mutating the caller's slice.
func PatchObjectRows(data []byte, plan PatchPlan, rows []string) (*PatchResult, error) {
	obj, err := openTextObj(data, true)
	if err != nil {
		return nil, fmt.Errorf("nv-kernel.o_binary: %w", err)
	}
	return applyPlannedRows(data, obj, plan, rows)
}

// relocStringEquals returns true when rel references a NUL-terminated string
// in .rodata exactly equal to want, regardless of whether rel.typ is active or
// already zeroed to R_X86_64_NONE.
func (o *relocObj) relocStringEquals(rel objRela, want string) bool {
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
	return ok && str == want
}

// textRelasInRange returns all .rela.text entries whose r_offset lies in
// [lo, hi), plus any active relocation starting before lo whose write span
// bleeds into [lo, hi), sorted by offset (preserving textRelasByOff order).
func (o *relocObj) textRelasInRange(lo, hi uint64) []objRela {
	var searchLo uint64
	if lo > 16 {
		searchLo = lo - 16
	}
	idx := sort.Search(len(o.textRelasByOff), func(i int) bool {
		return o.textRelasByOff[i].offset >= searchLo
	})
	var out []objRela
	for i := idx; i < len(o.textRelasByOff) && o.textRelasByOff[i].offset < hi; i++ {
		rel := o.textRelasByOff[i]
		if rel.offset >= lo {
			out = append(out, rel)
			continue
		}
		if w := relocWriteWidth(rel.typ); w > 0 && rel.offset+w > lo {
			out = append(out, rel)
		}
	}
	return out
}

// skipAlignNOP advances pos over standard x86_64 multi-byte NOP padding (0..15 bytes).
func skipAlignNOP(text []byte, pos int) int {
	for pos < len(text) {
		b := text[pos]
		if b == 0x90 {
			pos++
			continue
		}
		if pos+2 <= len(text) && b == 0x66 && text[pos+1] == 0x90 {
			pos += 2
			continue
		}
		if pos+3 <= len(text) && b == 0x0f && text[pos+1] == 0x1f && text[pos+2] == 0x00 {
			pos += 3
			continue
		}
		if pos+4 <= len(text) && b == 0x0f && text[pos+1] == 0x1f && text[pos+2] == 0x40 && text[pos+3] == 0x00 {
			pos += 4
			continue
		}
		if pos+5 <= len(text) && b == 0x0f && text[pos+1] == 0x1f && text[pos+2] == 0x44 && text[pos+3] == 0x00 && text[pos+4] == 0x00 {
			pos += 5
			continue
		}
		if pos+6 <= len(text) && b == 0x66 && text[pos+1] == 0x0f && text[pos+2] == 0x1f && text[pos+3] == 0x44 && text[pos+4] == 0x00 && text[pos+5] == 0x00 {
			pos += 6
			continue
		}
		if pos+7 <= len(text) && b == 0x0f && text[pos+1] == 0x1f && text[pos+2] == 0x80 && bytes.Equal(text[pos+3:pos+7], []byte{0, 0, 0, 0}) {
			pos += 7
			continue
		}
		if pos+8 <= len(text) && b == 0x0f && text[pos+1] == 0x1f && text[pos+2] == 0x84 && bytes.Equal(text[pos+3:pos+8], []byte{0, 0, 0, 0, 0}) {
			pos += 8
			continue
		}
		if pos+9 <= len(text) && b == 0x66 && text[pos+1] == 0x0f && text[pos+2] == 0x1f && text[pos+3] == 0x84 && bytes.Equal(text[pos+4:pos+9], []byte{0, 0, 0, 0, 0}) {
			pos += 9
			continue
		}
		if pos+10 <= len(text) && b == 0x66 && text[pos+1] == 0x2e && text[pos+2] == 0x0f && text[pos+3] == 0x1f && text[pos+4] == 0x84 && bytes.Equal(text[pos+5:pos+10], []byte{0, 0, 0, 0, 0}) {
			pos += 10
			continue
		}
		break
	}
	return pos
}

// parseMovByteDisp32Zero checks whether text[pos:] is `movb $0x0, disp32(%reg)`:
// [0x41] 0xc6 ModRM(mod=10, /0 -> 0x80..0x87) [0x24 if rm==4] <disp32> 0x00.
func parseMovByteDisp32Zero(text []byte, pos int) (end int, reg int, disp uint32, ok bool) {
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
	if p+6 > n || text[p] != 0xc6 {
		return 0, 0, 0, false
	}
	modrm := text[p+1]
	if modrm&0xf8 != 0x80 {
		return 0, 0, 0, false
	}
	rm := int(modrm & 0x07)
	p += 2
	if rm == 4 {
		if p >= n || text[p] != 0x24 {
			return 0, 0, 0, false
		}
		p++
	}
	if p+5 > n || text[p+4] != 0x00 {
		return 0, 0, 0, false
	}
	disp = binary.LittleEndian.Uint32(text[p : p+4])
	return p + 5, rexB + rm, disp, true
}

// findSwrlSetMaxCountFunc locates the unique .text function referencing the
// SWRL max-count diagnostic string. Both swrl-overrun-guard (to derive elOff)
// and swrl-pf-maxcount share this anchor, and swrl-pf-maxcount preserves this
// string reference and the maxOff/elOff stores intact.
const swrlMaxCountErrString = "NVRM: Can't change software runlist max count.\n"

func findSwrlSetMaxCountFunc(obj *relocObj) (objSym, error) {
	var (
		found objSym
		count int
	)
	for _, rel := range obj.textRelas {
		if rel.typ != elf.R_X86_64_32S || !obj.relocStringEquals(rel, swrlMaxCountErrString) {
			continue
		}
		fn, ok := obj.functionAt(rel.offset)
		if !ok {
			continue
		}
		if count > 0 && fn.value == found.value {
			continue
		}
		found = fn
		count++
	}
	if count == 0 {
		return objSym{}, fmt.Errorf("swrl-set-max-count string anchor not found: %w", errNotFound)
	}
	if count > 1 {
		return objSym{}, fmt.Errorf("unique: %d functions reference SWRL max-count string (want 1)", count)
	}
	return found, nil
}

// resolveSwrlElasticUnitOffset extracts pSched->elasticUnit (+0xdb80 on R615/R620)
// dynamically from schedSwSetMaxCount by matching `48 89 83 <maxOff:4>` followed
// by either inline `74 06 89 93 <elOff:4>` (R615/620.70.x) or out-of-line
// `0f 85 <rel32>` targeting `89 93 <elOff:4>` (620.73.04+).
func resolveSwrlElasticUnitOffset(obj *relocObj, maxOff uint32) (uint32, error) {
	fn, err := findSwrlSetMaxCountFunc(obj)
	if err != nil {
		return 0, err
	}
	fb := obj.text[fn.value : fn.value+fn.size]
	var pat [7]byte
	pat[0], pat[1], pat[2] = 0x48, 0x89, 0x83
	binary.LittleEndian.PutUint32(pat[3:7], maxOff)

	var (
		elOff uint32
		count int
	)
	for pos := 0; pos+7 <= len(fb); {
		rel := bytes.Index(fb[pos:], pat[:])
		if rel < 0 {
			break
		}
		at := pos + rel
		pos = at + 1
		after := at + 7
		if after+8 <= len(fb) && fb[after] == 0x74 && fb[after+1] == 0x06 &&
			fb[after+2] == 0x89 && fb[after+3] == 0x93 {
			elOff = binary.LittleEndian.Uint32(fb[after+4 : after+8])
			count++
			continue
		}
		if after+6 <= len(fb) && fb[after] == 0x0f && fb[after+1] == 0x85 {
			disp := int32(binary.LittleEndian.Uint32(fb[after+2 : after+6]))
			tgt := after + 6 + int(disp)
			if tgt >= 0 && tgt+6 <= len(fb) && fb[tgt] == 0x89 && fb[tgt+1] == 0x93 {
				elOff = binary.LittleEndian.Uint32(fb[tgt+2 : tgt+6])
				count++
			}
		}
	}
	if count == 0 {
		return 0, fmt.Errorf("swrl-overrun-guard: elasticUnit store not found in %s: %w", fn.name, errNotFound)
	}
	if count > 1 {
		return 0, fmt.Errorf("unique: %d elasticUnit stores in %s (want 1)", count, fn.name)
	}
	return elOff, nil
}

// ------------------------------------------------------------ CF-01: swrl-overrun-guard

func locateSwrlOverrunGuard(obj *relocObj) (*PatchSite, error) {
	var (
		found *PatchSite
		count int
	)

	r620Prefix := []byte{
		0xf3, 0x0f, 0x1e, 0xfa, // endbr64
		0x89, 0xf2, // mov %esi, %edx
		0x41, 0x57, // push %r15
		0x48, 0x89, 0xd0, // mov %rdx, %rax
		0x41, 0x56, // push %r14
		0x49, 0x89, 0xd6, // mov %rdx, %r14
		0x48, 0xc1, 0xe0, 0x04, // shl $4, %rax
		0x41, 0x55, // push %r13
		0x48, 0x01, 0xd0, // add %rdx, %rax
		0x41, 0x54, // push %r12
		0x53,                   // push %rbx
		0x48, 0x8b, 0x57, 0x50, // mov 0x50(%rdi), %rdx
		0x48, 0x89, 0xfb, // mov %rdi, %rbx
		0x4c, 0x8b, 0xbf, // mov maxOff(%rdi), %r15
	}
	r620Mid := []byte{
		0x4c, 0x8d, 0x2c, 0xc2, // lea (%rdx,%rax,8), %r13
		0x4d, 0x8b, 0x65, 0x28, // mov 0x28(%r13), %r12
		0x4d, 0x39, 0xfc, // cmp %r15, %r12
		0x73, // jae rel8
	}
	r620Div := []byte{
		0x4c, 0x89, 0xe0, // mov %r12, %rax
		0x31, 0xd2, // xor %edx, %edx
		0x48, 0xf7, 0xf1, // div %rcx
		0x48, 0x89, 0xc1, // mov %rax, %rcx
		0x44, 0x39, 0x77, 0x2c, // cmp %r14d, 0x2c(%rdi)
		0x74, 0x2a, // je +0x2a
		0x8b, 0x53, // mov tsOff(%rbx), %edx
	}
	r620Epilogue := []byte{
		0x49, 0x29, 0xcc, // sub %rcx, %r12
		0x41, 0x89, 0x55, 0x18, // mov %edx, 0x18(%r13)
		0x4d, 0x89, 0x65, 0x28, // mov %r12, 0x28(%r13)
	}

	r580Mid := []byte{
		0x4d, 0x8b, 0x4c, 0x24, 0x28, // mov 0x28(%r12), %r9
		0x49, 0x39, 0xc1, // cmp %rax, %r9
		0x73, // jae rel8
	}
	r580Div := []byte{
		0x4c, 0x89, 0xc8, // mov %r9, %rax
		0x31, 0xd2, // xor %edx, %edx
		0x48, 0xf7, 0xf1, // div %rcx
		0x48, 0x89, 0xc1, // mov %rax, %rcx
	}
	r580Epilogue := []byte{
		0x49, 0x29, 0xc9, // sub %rcx, %r9
		0x41, 0x89, 0x54, 0x24, 0x18, // mov %edx, 0x18(%r12)
		0x4d, 0x89, 0x4c, 0x24, 0x28, // mov %r9, 0x28(%r12)
	}

	le := binary.LittleEndian

	for _, fn := range obj.textFuncs {
		if fn.size < 0xb8 || fn.size > 0x100 {
			continue
		}
		fb := obj.text[fn.value : fn.value+fn.size]

		// Family A: R615 / R620.
		if len(fb) >= 0xb8 &&
			bytes.Equal(fb[0x00:0x26], r620Prefix) &&
			bytes.Equal(fb[0x2a:0x36], r620Mid) &&
			fb[0x37] == 0x8b && fb[0x38] == 0x8f &&
			bytes.Equal(fb[0x3d:0x50], r620Div) &&
			bytes.Equal(fb[0x5f:0x6a], r620Epilogue) {

			maxOff := le.Uint32(fb[0x26:0x2a])
			overrunOff := 0x37 + int(int8(fb[0x36]))
			avgOff := le.Uint32(fb[0x39:0x3d])
			tsOff := fb[0x50]
			if overrunOff <= 0x6a || overrunOff >= len(fb) {
				return nil, fmt.Errorf("swrl-overrun-guard: invalid overrun branch offset 0x%x in %s", overrunOff, fn.name)
			}
			avail := len(fb) - overrunOff
			if avail < 50 {
				return nil, fmt.Errorf("swrl-overrun-guard: overrun branch too small (%d B < 50 B) in %s", avail, fn.name)
			}
			jbDisp := 0x37 - (overrunOff + 39)
			jmpDisp := 0x5f - (overrunOff + 50)
			if jbDisp < -128 || jbDisp > 127 || jmpDisp < -128 || jmpDisp > 127 {
				return nil, fmt.Errorf("swrl-overrun-guard: branch displacement out of int8 range in %s", fn.name)
			}
			elOff, err := resolveSwrlElasticUnitOffset(obj, maxOff)
			if err != nil {
				return nil, err
			}

			relas := obj.textRelasInRange(fn.value+uint64(overrunOff), fn.value+fn.size)
			if len(relas) != 3 {
				return nil, fmt.Errorf("swrl-overrun-guard: expected 3 relocations in %s+0x%x..end, got %d", fn.name, overrunOff, len(relas))
			}

			newBytes := make([]byte, 0, avail)
			newBytes = append(newBytes, 0x8b, 0x4b, tsOff)         // mov tsOff(%rbx), %ecx
			newBytes = append(newBytes, 0x4d, 0x85, 0xff)          // test %r15, %r15
			newBytes = append(newBytes, 0x75, 0x1f)                // jne +0x1f
			newBytes = append(newBytes, 0x8b, 0x83)                // mov avgOff(%rbx), %eax
			newBytes = le.AppendUint32(newBytes, avgOff)           //
			newBytes = append(newBytes, 0x48, 0x0f, 0xaf, 0xc1)    // imul %rcx, %rax
			newBytes = append(newBytes, 0x48, 0xd1, 0xe8)          // shr $1, %rax
			newBytes = append(newBytes, 0x48, 0x89, 0x83)          // mov %rax, maxOff(%rbx)
			newBytes = le.AppendUint32(newBytes, maxOff)           //
			newBytes = append(newBytes, 0x89, 0x8b)                // mov %ecx, elOff(%rbx)
			newBytes = le.AppendUint32(newBytes, elOff)            //
			newBytes = append(newBytes, 0x49, 0x39, 0xc4)          // cmp %rax, %r12
			newBytes = append(newBytes, 0x72, byte(int8(jbDisp)))  // jb normalOff
			newBytes = append(newBytes, 0x89, 0xca)                // mov %ecx, %edx
			newBytes = append(newBytes, 0x49, 0x39, 0xcc)          // cmp %rcx, %r12
			newBytes = append(newBytes, 0x49, 0x0f, 0x42, 0xcc)    // cmovb %r12, %rcx
			newBytes = append(newBytes, 0xeb, byte(int8(jmpDisp))) // jmp epilogueOff
			for len(newBytes) < avail {
				newBytes = append(newBytes, 0x90)
			}

			cur := fb[overrunOff:]
			allNone := relas[0].typ == elf.R_X86_64_NONE && relas[1].typ == elf.R_X86_64_NONE && relas[2].typ == elf.R_X86_64_NONE
			allStockRel := relas[0].typ == elf.R_X86_64_32S && relas[1].typ == elf.R_X86_64_PC32 && relas[2].typ == elf.R_X86_64_PC32

			isPatchedBytes := bytes.Equal(cur, newBytes)
			tailOff := len(fb) - 12
			isStockTail := tailOff >= overrunOff &&
				fb[tailOff] == 0x8b && fb[tailOff+1] == 0x4b && fb[tailOff+2] == tsOff &&
				bytes.Equal(fb[tailOff+3:tailOff+11], []byte{0x5a, 0x4d, 0x8b, 0x65, 0x28, 0x31, 0xd2, 0xeb}) &&
				len(fb)+int(int8(fb[tailOff+11])) == 0x5f

			var patched bool
			switch {
			case isPatchedBytes && allNone:
				patched = true
			case isStockTail && allStockRel && !isPatchedBytes:
				patched = false
			default:
				return nil, fmt.Errorf("swrl-overrun-guard: partly edited or unexpected bytes/relocations in %s+0x%x", fn.name, overrunOff)
			}

			textOff := fn.value + uint64(overrunOff)
			found = &PatchSite{
				Name:          "swrl-overrun-guard",
				FileOffset:    obj.textOff + textOff,
				TextOffset:    textOff,
				Width:         avail,
				Function:      fn.name,
				Patched:       patched,
				OldBytes:      append([]byte(nil), cur...),
				NewBytes:      newBytes,
				RelaOffsets:   []uint64{relas[0].fileOffset, relas[1].fileOffset, relas[2].fileOffset},
				funcOffset:    uint64(overrunOff),
				hasFuncOffset: true,
			}
			count++
			continue
		}

		// Family B: R580.
		if len(fb) >= 0xcf &&
			bytes.Equal(fb[0x00:0x04], []byte{0xf3, 0x0f, 0x1e, 0xfa}) &&
			bytes.Equal(fb[0x31:0x34], []byte{0x48, 0x8b, 0x83}) &&
			bytes.Equal(fb[0x38:0x41], r580Mid) &&
			fb[0x42] == 0x8b && fb[0x43] == 0x8b &&
			bytes.Equal(fb[0x48:0x53], r580Div) &&
			fb[0x5b] == 0x8b && fb[0x5c] == 0x93 &&
			bytes.Equal(fb[0x71:0x7e], r580Epilogue) {

			maxOff := le.Uint32(fb[0x34:0x38])
			overrunOff := 0x42 + int(int8(fb[0x41]))
			avgOff := le.Uint32(fb[0x44:0x48])
			tsOff := le.Uint32(fb[0x5d:0x61])
			if overrunOff <= 0x7e || overrunOff >= len(fb) {
				return nil, fmt.Errorf("swrl-overrun-guard: invalid R580 overrun offset 0x%x in %s", overrunOff, fn.name)
			}

			// Use 64-bit imul %rdx,%rax + shr $1,%rax (matching stock RM) and
			// branch jb directly to 0x42 (which reloads avgOff into %ecx).
			// When overrunOff puts 0x42 just out of int8 rel8 reach (e.g.
			// overrunOff=0xa0 -> 0x42-(0xa0+36)=-130), reclaim the dead 3-byte
			// alignment NOP (`0f 1f 00`) after the unconditional `eb` jmp
			// immediately preceding overrunOff and adjust the 1-byte jae rel8
			// at fb[0x41] accordingly.
			startOff := overrunOff
			needJaeAdjust := false
			if 0x42-(startOff+36) < -128 {
				if startOff >= 5 &&
					((fb[startOff-5] == 0xeb && bytes.Equal(fb[startOff-3:startOff], []byte{0x0f, 0x1f, 0x00})) ||
						((fb[startOff-4] == 0x90 || fb[startOff-4] == 0xc3 || fb[startOff-5] == 0xeb) &&
							bytes.Equal(fb[startOff-3:startOff], []byte{0x90, 0x90, 0x90}))) {
					startOff -= 3
					needJaeAdjust = true
				}
			}

			avail := len(fb) - startOff
			if avail < 47 {
				return nil, fmt.Errorf("swrl-overrun-guard: R580 overrun branch too small (%d B < 47 B) in %s", avail, fn.name)
			}
			jbDisp := 0x42 - (startOff + 36)
			jmpDisp := 0x71 - (startOff + 47)
			if jbDisp < -128 || jbDisp > 127 || jmpDisp < -128 || jmpDisp > 127 {
				return nil, fmt.Errorf("swrl-overrun-guard: R580 branch displacement out of int8 range in %s", fn.name)
			}
			jaeDisp := startOff - 0x42
			if jaeDisp < -128 || jaeDisp > 127 {
				return nil, fmt.Errorf("swrl-overrun-guard: R580 jae displacement out of int8 range in %s", fn.name)
			}

			relas := obj.textRelasInRange(fn.value+uint64(startOff), fn.value+fn.size)
			if len(relas) != 1 {
				return nil, fmt.Errorf("swrl-overrun-guard: expected 1 relocation in %s+0x%x..end, got %d", fn.name, startOff, len(relas))
			}

			newBytes := make([]byte, 0, avail)
			newBytes = append(newBytes, 0x8b, 0x93)                // mov tsOff(%rbx), %edx
			newBytes = le.AppendUint32(newBytes, tsOff)            //
			newBytes = append(newBytes, 0x48, 0x85, 0xc0)          // test %rax, %rax
			newBytes = append(newBytes, 0x75, 0x19)                // jne +0x19
			newBytes = append(newBytes, 0x8b, 0x83)                // mov avgOff(%rbx), %eax
			newBytes = le.AppendUint32(newBytes, avgOff)           //
			newBytes = append(newBytes, 0x48, 0x0f, 0xaf, 0xc2)    // imul %rdx, %rax (64-bit)
			newBytes = append(newBytes, 0x48, 0xd1, 0xe8)          // shr $1, %rax (64-bit)
			newBytes = append(newBytes, 0x48, 0x89, 0x83)          // mov %rax, maxOff(%rbx)
			newBytes = le.AppendUint32(newBytes, maxOff)           //
			newBytes = append(newBytes, 0x49, 0x39, 0xc1)          // cmp %rax, %r9
			newBytes = append(newBytes, 0x72, byte(int8(jbDisp)))  // jb 0x42
			newBytes = append(newBytes, 0x89, 0xd1)                // mov %edx, %ecx
			newBytes = append(newBytes, 0x49, 0x39, 0xc9)          // cmp %rcx, %r9
			newBytes = append(newBytes, 0x49, 0x0f, 0x42, 0xc9)    // cmovb %r9, %rcx
			newBytes = append(newBytes, 0xeb, byte(int8(jmpDisp))) // jmp 0x71
			for len(newBytes) < avail {
				newBytes = append(newBytes, 0x90)
			}

			cur := fb[startOff:]
			isNone := relas[0].typ == elf.R_X86_64_NONE
			isStockRel := relas[0].typ == elf.R_X86_64_PC32
			isPatchedBytes := bytes.Equal(cur, newBytes)

			tailOff := len(fb) - 16
			isStockTail := tailOff >= overrunOff &&
				fb[tailOff] == 0x8b && fb[tailOff+1] == 0x8b && le.Uint32(fb[tailOff+2:tailOff+6]) == tsOff &&
				bytes.Equal(fb[tailOff+6:tailOff+15], []byte{0x5a, 0x4d, 0x8b, 0x4c, 0x24, 0x28, 0x31, 0xd2, 0xeb}) &&
				len(fb)+int(int8(fb[tailOff+15])) == 0x71

			var patched bool
			switch {
			case isPatchedBytes && isNone && !needJaeAdjust:
				patched = true
			case isStockTail && isStockRel && !isPatchedBytes:
				patched = false
			default:
				return nil, fmt.Errorf("swrl-overrun-guard: partly edited or unexpected R580 bytes/relocation in %s+0x%x", fn.name, startOff)
			}

			textOff := fn.value + uint64(startOff)
			found = &PatchSite{
				Name:          "swrl-overrun-guard",
				FileOffset:    obj.textOff + textOff,
				TextOffset:    textOff,
				Width:         avail,
				Function:      fn.name,
				Patched:       patched,
				OldBytes:      append([]byte(nil), cur...),
				NewBytes:      newBytes,
				RelaOffset:    relas[0].fileOffset,
				funcOffset:    uint64(startOff),
				hasFuncOffset: true,
			}
			if needJaeAdjust {
				jaeTextOff := fn.value + 0x41
				found.extraSites = append(found.extraSites, PatchSite{
					Name:          "swrl-overrun-guard-jae",
					FileOffset:    obj.textOff + jaeTextOff,
					TextOffset:    jaeTextOff,
					Width:         1,
					Function:      fn.name,
					Patched:       patched,
					OldBytes:      []byte{fb[0x41]},
					NewBytes:      []byte{byte(int8(jaeDisp))},
					funcOffset:    0x41,
					hasFuncOffset: true,
				})
			}
			count++
		}
	}

	if count == 0 {
		return nil, fmt.Errorf("window: swrl-overrun-guard target function not found in .text: %w", errNotFound)
	}
	if count > 1 {
		return nil, fmt.Errorf("unique: %d candidates for swrl-overrun-guard in .text (want 1)", count)
	}
	return found, nil
}

// ------------------------------------------------------------ CF-02: host-scrub-on-free

type scrubCandidate struct {
	siteOff  uint64
	fn       objSym
	patched  bool
	oldBytes []byte
	hostOff  uint32
	virtOff  uint32
	sriovOff uint32
	isGA100  bool
}

type scrubBlacklistCandidate struct {
	siteOff uint64
	fn      objSym
	patched bool
}

// parseTestByteDisp8Imm8 checks whether text[pos:] is `testb $wantImm, wantDisp(%reg)`:
// [0x41] 0xf6 ModRM(mod=01, /0 -> 0x40..0x47) [0x24 if rm==4] <wantDisp> <wantImm>.
func parseTestByteDisp8Imm8(text []byte, pos int, wantDisp, wantImm byte) (end int, reg int, ok bool) {
	n := len(text)
	if pos >= n {
		return 0, 0, false
	}
	p := pos
	rexB := 0
	if text[p] == 0x41 {
		rexB = 8
		p++
	}
	if p+4 > n || text[p] != 0xf6 {
		return 0, 0, false
	}
	modrm := text[p+1]
	if modrm&0xf8 != 0x40 {
		return 0, 0, false
	}
	rm := int(modrm & 0x07)
	p += 2
	if rm == 4 {
		if p >= n || text[p] != 0x24 {
			return 0, 0, false
		}
		p++
	}
	if p+2 > n || text[p] != wantDisp || text[p+1] != wantImm {
		return 0, 0, false
	}
	return p + 2, rexB + rm, true
}

// parseMovDwordDisp8Ecx checks whether text[pos:] is `mov wantDisp(%reg), %ecx`:
// [0x41] 0x8b ModRM(mod=01, reg=1 -> 0x48..0x4f) [0x24 if rm==4] <wantDisp>.
func parseMovDwordDisp8Ecx(text []byte, pos int, wantDisp byte) (end int, reg int, ok bool) {
	n := len(text)
	if pos >= n {
		return 0, 0, false
	}
	p := pos
	rexB := 0
	if text[p] == 0x41 {
		rexB = 8
		p++
	}
	if p+3 > n || text[p] != 0x8b {
		return 0, 0, false
	}
	modrm := text[p+1]
	if modrm&0xf8 != 0x48 {
		return 0, 0, false
	}
	rm := int(modrm & 0x07)
	p += 2
	if rm == 4 {
		if p >= n || text[p] != 0x24 {
			return 0, 0, false
		}
		p++
	}
	if p+1 > n || text[p] != wantDisp {
		return 0, 0, false
	}
	return p + 1, rexB + rm, true
}

// locateHostScrubOnFreeBlacklistOff locates the sole RM site in _vidmemPmaAllocate
// (video_mem.c:208, inlined into vidmemConstruct_IMPL) that translates
// NVOS32_ATTR2_BLACKLIST_OFF (bit 19 -> testb $0x8, 0x1e(%pAllocData)) into
// PMA_ALLOCATE_TURN_BLACKLIST_OFF (0x800 -> `or $0x8, %ah` = 80 cc 08).
//
// When host-scrub-on-free enables pPma->bScrubOnFree, vGPU guest FB allocations
// pass NVOS32_ATTR2_BLACKLIST_OFF, which pmaAllocatePages rejects with
// NV_ERR_INVALID_ARGUMENT (0x1f) if PMA_ALLOCATE_TURN_BLACKLIST_OFF is set.
// Suppressing `or $0x8, %ah` (to 90 90 90) keeps pPma->bScrubOnFree active for
// both host PF and VF allocations while keeping bClientManagedBlacklist false
// (satisfying phys_mem_allocator_util.c:1025 on free).
func locateHostScrubOnFreeBlacklistOff(obj *relocObj) (scrubBlacklistCandidate, error) {
	le := binary.LittleEndian
	// Exact 45-byte PMA flags translation immediately following `mov 0x8(%reg), %ecx`
	// in _vidmemPmaAllocate (PMA_ALLOCATE_PINNED, PERSISTENT, PROTECTED_REGION, REVERSE_ALLOC):
	pmaFlagsTail := []byte{
		0x89, 0xc7, // mov %eax, %edi
		0x83, 0xc8, 0x02, // or  $0x2, %eax
		0x40, 0x80, 0xcf, 0x82, // or  $0x82, %dil
		0xf7, 0xc1, 0x00, 0x00, 0x01, 0x00, // test $0x10000, %ecx
		0x0f, 0x45, 0xc7, // cmovne %edi, %eax
		0x89, 0xc7, // mov %eax, %edi
		0x81, 0xcf, 0x00, 0x01, 0x00, 0x00, // or  $0x100, %edi
		0xf7, 0xc1, 0x00, 0x00, 0x00, 0x01, // test $0x1000000, %ecx
		0x0f, 0x45, 0xc7, // cmovne %edi, %eax
		0x89, 0xc7, // mov %eax, %edi
		0x81, 0xcf, 0x00, 0x20, 0x00, 0x00, // or  $0x2000, %edi
		0xf6, 0xc5, 0x08, // test $0x8, %ch
		0x0f, 0x45, 0xc7, // cmovne %edi, %eax
	}

	var cands []scrubBlacklistCandidate

	for _, fn := range obj.textFuncs {
		if fn.size < uint64(len(pmaFlagsTail)+12) {
			continue
		}
		fb := obj.text[fn.value : fn.value+fn.size]

		for searchPos := 0; searchPos+len(pmaFlagsTail) <= len(fb); {
			rel := bytes.Index(fb[searchPos:], pmaFlagsTail)
			if rel < 0 {
				break
			}
			tailPos := searchPos + rel
			searchPos = tailPos + 1

			scanLo := tailPos - 24
			if scanLo < 0 {
				scanLo = 0
			}
			for p := scanLo; p < tailPos; p++ {
				afterTest, baseReg, ok := parseTestByteDisp8Imm8(fb, p, 0x1e, 0x08)
				if !ok || afterTest >= tailPos {
					continue
				}

				siteLocal := -1

				// Layout A (R580 inline): `je +3` (74 03) + 3B `or $0x8, %ah` + `mov 0x8(%reg), %ecx`.
				if afterTest+5 <= tailPos && fb[afterTest] == 0x74 && fb[afterTest+1] == 0x03 {
					if afterMov, movReg, ok := parseMovDwordDisp8Ecx(fb, afterTest+5, 0x08); ok && movReg == baseReg && afterMov == tailPos {
						siteLocal = afterTest + 2
					}
				}

				// Layout B (R620 out-of-line): `jne rel32` (0f 85) or `jne rel8` (75) -> 3B `or $0x8, %ah` + `jmp afterBranch`.
				if siteLocal < 0 {
					var afterBranch, tgt int
					hasOol := false
					if afterTest+6 <= tailPos && fb[afterTest] == 0x0f && fb[afterTest+1] == 0x85 {
						afterBranch = afterTest + 6
						tgt = afterBranch + int(int32(le.Uint32(fb[afterTest+2:afterTest+6])))
						hasOol = true
					} else if afterTest+2 <= tailPos && fb[afterTest] == 0x75 {
						afterBranch = afterTest + 2
						tgt = afterBranch + int(int8(fb[afterTest+1]))
						hasOol = true
					}
					if hasOol {
						if afterMov, movReg, ok := parseMovDwordDisp8Ecx(fb, afterBranch, 0x08); ok && movReg == baseReg && afterMov == tailPos {
							if tgt >= 0 && tgt+8 <= len(fb) && fb[tgt+3] == 0xe9 &&
								(tgt+8)+int(int32(le.Uint32(fb[tgt+4:tgt+8]))) == afterBranch {
								siteLocal = tgt
							} else if tgt >= 0 && tgt+5 <= len(fb) && fb[tgt+3] == 0xeb &&
								(tgt+5)+int(int8(fb[tgt+4])) == afterBranch {
								siteLocal = tgt
							}
						}
					}
				}

				if siteLocal < 0 {
					continue
				}

				cur := fb[siteLocal : siteLocal+3]
				var patched bool
				switch {
				case bytes.Equal(cur, []byte{0x80, 0xcc, 0x08}):
					patched = false
				case bytes.Equal(cur, []byte{0x90, 0x90, 0x90}):
					patched = true
				default:
					return scrubBlacklistCandidate{}, fmt.Errorf("host-scrub-on-free-blacklist-off: partly edited or unexpected bytes %x at %s+0x%x", cur, fn.name, siteLocal)
				}

				cands = append(cands, scrubBlacklistCandidate{
					siteOff: fn.value + uint64(siteLocal),
					fn:      fn,
					patched: patched,
				})
				break
			}
		}
	}

	if len(cands) == 0 {
		return scrubBlacklistCandidate{}, fmt.Errorf("window: host-scrub-on-free-blacklist-off site not found in .text: %w", errNotFound)
	}
	if len(cands) > 1 {
		return scrubBlacklistCandidate{}, fmt.Errorf("unique: %d candidates for host-scrub-on-free-blacklist-off in .text (want 1)", len(cands))
	}
	return cands[0], nil
}

func locateHostScrubOnFree(obj *relocObj) (*PatchSite, error) {
	le := binary.LittleEndian
	var ga100s, gm107s []scrubCandidate

	for _, fn := range obj.textFuncs {
		if fn.size < 0x60 || fn.size > 0x200 {
			continue
		}
		fb := obj.text[fn.value : fn.value+fn.size]

		// Scan for `e8 <rel32> 84 c0 75 <r0>` (call IsDFPGA; test al,al; jne clear_lbl).
		for p := 0; p+9 <= len(fb); p++ {
			if fb[p] != 0xe8 || fb[p+5] != 0x84 || fb[p+6] != 0xc0 || fb[p+7] != 0x75 {
				continue
			}
			if !obj.hasPC32RelocAt(fn.value + uint64(p+1)) {
				continue
			}
			clearLbl := (p + 9) + int(int8(fb[p+8]))
			if clearLbl < 0 || clearLbl >= len(fb) {
				continue
			}
			// clear_lbl must begin with `movb $0x0, <scrubOff>(%memReg)`.
			if _, _, _, ok := parseMovByteDisp32Zero(fb, clearLbl); !ok {
				continue
			}

			// Optional NOP alignment after jne clear_lbl.
			q := skipAlignNOP(fb, p+9)

			// cmpb $0x0, hostOff(%gpuReg)
			q1, gpuReg, hostOff, ok := parseCmpByteDisp32Zero(fb, q)
			if !ok || q1+2 > len(fb) {
				continue
			}
			var patched bool
			var oldBytes []byte
			if fb[q1] == 0x75 && (q1+2)+int(int8(fb[q1+1])) == clearLbl {
				patched = false
				oldBytes = []byte{fb[q1], fb[q1+1]}
			} else if fb[q1] == 0x90 && fb[q1+1] == 0x90 {
				patched = true
				rel := clearLbl - (q1 + 2)
				if rel < -128 || rel > 127 {
					continue
				}
				oldBytes = []byte{0x75, byte(int8(rel))}
			} else {
				continue
			}

			// cmpb $0x0, isVirtOff(%gpuReg); je after_virt
			q2, regVirt, virtOff, ok := parseCmpByteDisp32Zero(fb, q1+2)
			if !ok || regVirt != gpuReg || q2+2 > len(fb) || fb[q2] != 0x74 {
				continue
			}
			afterVirt := (q2 + 2) + int(int8(fb[q2+1]))
			if afterVirt <= q2+2 || afterVirt >= len(fb) {
				continue
			}

			// cmpb $0x0, sriovOff(%gpuReg); je clear_lbl (either 74 rel8 or 0f 84 rel32)
			q3, regSriov, sriovOff, ok := parseCmpByteDisp32Zero(fb, q2+2)
			if !ok || regSriov != gpuReg {
				continue
			}
			var sriovEnd int
			if q3+2 <= len(fb) && fb[q3] == 0x74 && (q3+2)+int(int8(fb[q3+1])) == clearLbl {
				sriovEnd = q3 + 2
			} else if q3+6 <= len(fb) && fb[q3] == 0x0f && fb[q3+1] == 0x84 && (q3+6)+int(int32(le.Uint32(fb[q3+2:q3+6]))) == clearLbl {
				sriovEnd = q3 + 6
			} else {
				continue
			}
			if sriovEnd != afterVirt {
				continue
			}

			// Distinguish GA100 (has one extra cmpb/je/cmpb/je clear_lbl before `mov %gpuReg,%rdi; call; cmp $1,%eax; ja clear_lbl`)
			// vs GM107 (goes straight to `mov %gpuReg,%rdi; call; cmp $1,%eax; ja clear_lbl`).
			checkGetArch := func(pos int) bool {
				// mov %rbx/%r12, %rdi -> 48 89 df or 4c 89 e7 (any mov r64,%rdi: 48/4c 89 c7..ff)
				if pos+13 > len(fb) {
					return false
				}
				if (fb[pos] != 0x48 && fb[pos] != 0x4c) || fb[pos+1] != 0x89 || fb[pos+2]&0xc7 != 0xc7 {
					return false
				}
				callPos := pos + 3
				if fb[callPos] != 0xe8 || !obj.hasPC32RelocAt(fn.value+uint64(callPos+1)) {
					return false
				}
				cmpPos := callPos + 5
				if cmpPos+5 > len(fb) || !bytes.Equal(fb[cmpPos:cmpPos+3], []byte{0x83, 0xf8, 0x01}) {
					return false
				}
				jaPos := cmpPos + 3
				if jaPos+2 <= len(fb) && fb[jaPos] == 0x77 && (jaPos+2)+int(int8(fb[jaPos+1])) == clearLbl {
					return true
				}
				if jaPos+6 <= len(fb) && fb[jaPos] == 0x0f && fb[jaPos+1] == 0x87 && (jaPos+6)+int(int32(le.Uint32(fb[jaPos+2:jaPos+6]))) == clearLbl {
					return true
				}
				return false
			}

			cand := scrubCandidate{
				siteOff:  fn.value + uint64(q1),
				fn:       fn,
				patched:  patched,
				oldBytes: oldBytes,
				hostOff:  hostOff,
				virtOff:  virtOff,
				sriovOff: sriovOff,
			}

			if checkGetArch(afterVirt) {
				cand.isGA100 = false
				gm107s = append(gm107s, cand)
				continue
			}

			// GA100 extra check: cmpb $0, bugOff(%gpuReg); je after_bug; cmpb $0, memOff(%memReg); je clear_lbl
			q4, regBug, _, ok := parseCmpByteDisp32Zero(fb, afterVirt)
			if !ok || regBug != gpuReg || q4+2 > len(fb) || fb[q4] != 0x74 {
				continue
			}
			afterBug := (q4 + 2) + int(int8(fb[q4+1]))
			if afterBug <= q4+2 || afterBug >= len(fb) {
				continue
			}
			q5, _, _, ok := parseCmpByteDisp32Zero(fb, q4+2)
			if !ok || q5+2 > len(fb) || fb[q5] != 0x74 || (q5+2)+int(int8(fb[q5+1])) != clearLbl || q5+2 != afterBug {
				continue
			}
			if checkGetArch(afterBug) {
				cand.isGA100 = true
				ga100s = append(ga100s, cand)
			}
		}
	}

	if len(ga100s) == 0 || len(gm107s) == 0 {
		return nil, fmt.Errorf("window: host-scrub-on-free not found (ga100=%d gm107=%d): %w", len(ga100s), len(gm107s), errNotFound)
	}
	if len(ga100s) != 1 || len(gm107s) != 1 {
		return nil, fmt.Errorf("unique: host-scrub-on-free candidates ga100=%d gm107=%d (want 1 each)", len(ga100s), len(gm107s))
	}
	gA := ga100s[0]
	gM := gm107s[0]
	if gA.hostOff != gM.hostOff || gA.virtOff != gM.virtOff || gA.sriovOff != gM.sriovOff {
		return nil, fmt.Errorf("host-scrub-on-free: offset mismatch between GA100 (0x%x/0x%x/0x%x) and GM107 (0x%x/0x%x/0x%x)",
			gA.hostOff, gA.virtOff, gA.sriovOff, gM.hostOff, gM.virtOff, gM.sriovOff)
	}
	bl, err := locateHostScrubOnFreeBlacklistOff(obj)
	if err != nil {
		return nil, err
	}
	if gA.patched != gM.patched || gA.patched != bl.patched {
		return nil, fmt.Errorf("host-scrub-on-free: partly edited (ga100 patched=%t, gm107 patched=%t, blacklist-off patched=%t)", gA.patched, gM.patched, bl.patched)
	}
	if err := checkNoRelocOverlap(obj, gA.siteOff, 2, "host-scrub-on-free"); err != nil {
		return nil, err
	}
	if err := checkNoRelocOverlap(obj, gM.siteOff, 2, "host-scrub-on-free-gm107"); err != nil {
		return nil, err
	}
	if err := checkNoRelocOverlap(obj, bl.siteOff, 3, "host-scrub-on-free-blacklist-off"); err != nil {
		return nil, err
	}

	return &PatchSite{
		Name:          "host-scrub-on-free",
		FileOffset:    obj.textOff + gA.siteOff,
		TextOffset:    gA.siteOff,
		Width:         2,
		Function:      gA.fn.name,
		Patched:       gA.patched,
		OldBytes:      gA.oldBytes,
		NewBytes:      []byte{0x90, 0x90},
		funcOffset:    gA.siteOff - gA.fn.value,
		hasFuncOffset: true,
		extraSites: []PatchSite{
			{
				Name:          "host-scrub-on-free-gm107",
				FileOffset:    obj.textOff + gM.siteOff,
				TextOffset:    gM.siteOff,
				Width:         2,
				Function:      gM.fn.name,
				Patched:       gM.patched,
				OldBytes:      gM.oldBytes,
				NewBytes:      []byte{0x90, 0x90},
				funcOffset:    gM.siteOff - gM.fn.value,
				hasFuncOffset: true,
			},
			{
				Name:          "host-scrub-on-free-blacklist-off",
				FileOffset:    obj.textOff + bl.siteOff,
				TextOffset:    bl.siteOff,
				Width:         3,
				Function:      bl.fn.name,
				Patched:       bl.patched,
				OldBytes:      []byte{0x80, 0xcc, 0x08},
				NewBytes:      []byte{0x90, 0x90, 0x90},
				funcOffset:    bl.siteOff - bl.fn.value,
				hasFuncOffset: true,
			},
		},
	}, nil
}

// ------------------------------------------------------------ CF-03: swrl-pf-maxcount

func locateSwrlPFMaxCount(obj *relocObj) (*PatchSite, error) {
	fn, err := findSwrlSetMaxCountFunc(obj)
	if err != nil {
		return nil, err
	}
	fb := obj.text[fn.value : fn.value+fn.size]
	le := binary.LittleEndian

	// Locate `cmp $0x20/%eax|%r15d` (R620) or `cmp $0x1f,%edx` (R580) + `ja rel32` -> caveStart.
	caveStart := -1
	isR580 := false
	for i := 0; i+10 <= len(fb); i++ {
		if fb[i] == 0x83 && fb[i+1] == 0xf8 && fb[i+2] == 0x20 && fb[i+3] == 0x0f && fb[i+4] == 0x87 {
			tgt := (i + 9) + int(int32(le.Uint32(fb[i+5:i+9])))
			if tgt > i && tgt < len(fb) {
				caveStart = tgt
				isR580 = false
				break
			}
		}
		if fb[i] == 0x41 && fb[i+1] == 0x83 && fb[i+2] == 0xff && fb[i+3] == 0x20 && fb[i+4] == 0x0f && fb[i+5] == 0x87 {
			tgt := (i + 10) + int(int32(le.Uint32(fb[i+6:i+10])))
			if tgt > i && tgt < len(fb) {
				caveStart = tgt
				isR580 = false
				break
			}
		}
		if fb[i] == 0x83 && fb[i+1] == 0xfa && fb[i+2] == 0x1f && fb[i+3] == 0x0f && fb[i+4] == 0x87 {
			tgt := (i + 9) + int(int32(le.Uint32(fb[i+5:i+9])))
			if tgt > i && tgt < len(fb) {
				caveStart = tgt
				isR580 = true
				break
			}
		}
	}
	if caveStart < 0 {
		return nil, fmt.Errorf("swrl-pf-maxcount: maxInstances range-check cave not found in %s: %w", fn.name, errNotFound)
	}

	if !isR580 {
		return locateSwrlPFMaxCountR620(obj, fn, fb, caveStart)
	}
	return locateSwrlPFMaxCountR580(obj, fn, fb, caveStart)
}

func locateSwrlPFMaxCountR620(obj *relocObj, fn objSym, fb []byte, caveStart int) (*PatchSite, error) {
	le := binary.LittleEndian

	// Locate activeCount load + policy check + `test %reg,%reg; jne rel32`:
	//   44 8b <4b|7b> <activeOff:1>   (mov activeOff(%rbx), %r9d | %r15d)
	//   83 78 5c 01                   (cmpl $1, 0x5c(%rax))
	//   41 0f 94 c0                   (sete %r8b)
	//   45 01 e0                      (add %r12d, %r8d)
	//   45 85 <c9|ff>                 (test %r9d,%r9d | test %r15d,%r15d)
	//   0f 85 <rel32>                 (jne activeCheck | caveStart+8)
	var (
		branchPos  = -1
		bodyStart  = -1
		activeReg  int // 9 (%r9d) or 15 (%r15d)
		movRegByte byte
	)
	for i := 0; i+24 <= len(fb); i++ {
		if fb[i] != 0x44 || fb[i+1] != 0x8b {
			continue
		}
		var reg int
		var testByte byte
		switch fb[i+2] {
		case 0x4b: // %r9d
			reg = 9
			testByte = 0xc9
		case 0x7b: // %r15d
			reg = 15
			testByte = 0xff
		default:
			continue
		}
		if !bytes.Equal(fb[i+4:i+15], []byte{0x83, 0x78, 0x5c, 0x01, 0x41, 0x0f, 0x94, 0xc0, 0x45, 0x01, 0xe0}) {
			continue
		}
		if fb[i+15] != 0x45 || fb[i+16] != 0x85 || fb[i+17] != testByte {
			continue
		}
		if fb[i+18] != 0x0f || fb[i+19] != 0x85 {
			continue
		}
		branchPos = i + 18
		bodyStart = i + 24
		activeReg = reg
		movRegByte = byte(0xb8 + (reg - 8)) // 0xb9 for %r9d, 0xbf for %r15d
		break
	}
	if branchPos < 0 {
		return nil, fmt.Errorf("swrl-pf-maxcount: R620 activeCount branch not found in %s: %w", fn.name, errNotFound)
	}

	// Extract entriesOff from the timeslice-init loop (`48 8b 4b <entriesOff:1> 89 54 01 18`).
	entriesOff := -1
	for i := bodyStart; i+8 <= len(fb); i++ {
		if fb[i] == 0x48 && fb[i+1] == 0x8b && fb[i+2] == 0x4b &&
			bytes.Equal(fb[i+4:i+8], []byte{0x89, 0x54, 0x01, 0x18}) {
			entriesOff = int(fb[i+3])
			break
		}
	}
	if entriesOff < 0 {
		return nil, fmt.Errorf("swrl-pf-maxcount: pSwrlEntries offset not found in %s: %w", fn.name, errNotFound)
	}

	// Locate activeCheck (`44 39 43 2c 75 <rel8> 45 31 <c9|ff>`) after bodyStart.
	xorByte := byte(0xc9)
	decByte := byte(0xc9)
	if activeReg == 15 {
		xorByte = 0xff
		decByte = 0xcf
	}
	activeCheck := -1
	for i := bodyStart; i+9 <= len(fb); i++ {
		if bytes.Equal(fb[i:i+5], []byte{0x44, 0x39, 0x43, 0x2c, 0x75}) &&
			fb[i+6] == 0x45 && fb[i+7] == 0x31 && fb[i+8] == xorByte {
			activeCheck = i
			break
		}
	}
	if activeCheck < 0 {
		return nil, fmt.Errorf("swrl-pf-maxcount: R620 activeCheck label not found in %s: %w", fn.name, errNotFound)
	}

	// Find epilogue target for `mov $0x2e, %activeReg; jmp retEpilogue`:
	//   - 620.70.x (%r9d): `48 83 c4 08 44 89 c8 5b 41 5c c3` (right before activeCheck)
	//   - 620.73.x (%r15d): `5b 44 89 f8 41 5c 41 5d 41 5e 41 5f 48 83 c5 10 c3` (right after `45 31 ff` at activeCheck+9)
	retEpilogue := -1
	if activeReg == 9 {
		ep := []byte{0x48, 0x83, 0xc4, 0x08, 0x44, 0x89, 0xc8, 0x5b, 0x41, 0x5c, 0xc3}
		if idx := bytes.Index(fb[:activeCheck], ep); idx >= 0 {
			retEpilogue = idx
		}
	} else {
		ep := []byte{0x5b, 0x44, 0x89, 0xf8, 0x41, 0x5c, 0x41, 0x5d, 0x41, 0x5e, 0x41, 0x5f, 0x48, 0x83, 0xc5, 0x10, 0xc3}
		if idx := bytes.Index(fb[activeCheck:], ep); idx >= 0 {
			retEpilogue = activeCheck + idx
		}
	}
	if retEpilogue < 0 {
		return nil, fmt.Errorf("swrl-pf-maxcount: R620 epilogue not found in %s: %w", fn.name, errNotFound)
	}

	// Determine cave end: the NVLOG block starts at caveStart and runs through
	// the return/jump + alignment padding right before the next code block
	// (either `89 93 <elOff>` or `48 c7 c6 00 00 00 00` for the error string).
	// On 620.70.x cave is 40 B (`[0x108, 0x130)`), on 620.73.x cave is 33 B (`[0x187, 0x1a8)`).
	caveEnd := -1
	for i := caveStart + 20; i+4 <= len(fb) && i <= caveStart+48; i++ {
		if fb[i] == 0x48 && fb[i+1] == 0xc7 && fb[i+2] == 0xc6 && fb[i+3] == 0x00 {
			caveEnd = i
			break
		}
		if fb[i] == 0x89 && fb[i+1] == 0x93 {
			caveEnd = i
			break
		}
	}
	if caveEnd < 0 || caveEnd-caveStart < 28 {
		return nil, fmt.Errorf("swrl-pf-maxcount: R620 cave bounds invalid [%d..%d) in %s", caveStart, caveEnd, fn.name)
	}
	caveLen := caveEnd - caveStart

	// Collect relocations inside cave: expect exact 1 NVLOG PC32 relocation.
	relas := obj.textRelasInRange(fn.value+uint64(caveStart), fn.value+uint64(caveEnd))
	if len(relas) != 1 {
		return nil, fmt.Errorf("swrl-pf-maxcount: expected 1 relocation in cave %s+0x%x..0x%x, got %d", fn.name, caveStart, caveEnd, len(relas))
	}

	// Build exact 28-byte cave replacement + NOP padding:
	//   +0  (6B): 41 <b9|bf> 2e 00 00 00    mov $0x2e, %activeReg
	//   +6  (2B): eb <retDisp8>             jmp retEpilogue
	//   +8  (3B): 41 ff <c9|cf>             dec %activeReg
	//   +11 (2B): 75 <chkDisp1>             jne activeCheck
	//   +13 (4B): 48 8b 43 <entriesOff:1>   mov entriesOff(%rbx), %rax
	//   +17 (4B): 80 78 08 00               cmpb $0, 0x8(%rax)
	//   +21 (2B): 74 <chkDisp2>             je activeCheck
	//   +23 (5B): e9 <bodyRel32>            jmp bodyStart
	retDisp := retEpilogue - (caveStart + 8)
	chkDisp1 := activeCheck - (caveStart + 13)
	chkDisp2 := activeCheck - (caveStart + 23)
	if retDisp < -128 || retDisp > 127 || chkDisp1 < -128 || chkDisp1 > 127 || chkDisp2 < -128 || chkDisp2 > 127 {
		return nil, fmt.Errorf("swrl-pf-maxcount: R620 cave displacement out of int8 range in %s", fn.name)
	}
	bodyRel := int32(bodyStart - (caveStart + 28))

	newCave := make([]byte, 0, caveLen)
	newCave = append(newCave, 0x41, movRegByte, 0x2e, 0x00, 0x00, 0x00)
	newCave = append(newCave, 0xeb, byte(int8(retDisp)))
	newCave = append(newCave, 0x41, 0xff, decByte)
	newCave = append(newCave, 0x75, byte(int8(chkDisp1)))
	newCave = append(newCave, 0x48, 0x8b, 0x43, byte(entriesOff))
	newCave = append(newCave, 0x80, 0x78, 0x08, 0x00)
	newCave = append(newCave, 0x74, byte(int8(chkDisp2)))
	newCave = append(newCave, 0xe9)
	newCave = le.AppendUint32(newCave, uint32(bodyRel))
	for len(newCave) < caveLen {
		newCave = append(newCave, 0x90)
	}

	stockRel := int32(activeCheck - (branchPos + 6))
	patchedRel := int32((caveStart + 8) - (branchPos + 6))
	var oldBranch, newBranch [4]byte
	le.PutUint32(oldBranch[:], uint32(stockRel))
	le.PutUint32(newBranch[:], uint32(patchedRel))

	curBranch := fb[branchPos+2 : branchPos+6]
	curCave := fb[caveStart:caveEnd]
	isPatchedBranch := bytes.Equal(curBranch, newBranch[:])
	isStockBranch := bytes.Equal(curBranch, oldBranch[:])
	isPatchedCave := bytes.Equal(curCave, newCave)
	isRelNone := relas[0].typ == elf.R_X86_64_NONE
	isRelStock := relas[0].typ == elf.R_X86_64_PC32

	var patched bool
	switch {
	case isPatchedBranch && isPatchedCave && isRelNone:
		patched = true
	case isStockBranch && !isPatchedCave && isRelStock:
		// Verify stock cave contains `mov $0x2e, %activeReg` and `e8` call at relas[0].offset-1.
		callOff := int(relas[0].offset - fn.value - 1)
		if callOff < caveStart || callOff >= caveEnd || fb[callOff] != 0xe8 ||
			!bytes.Contains(curCave, []byte{0x41, movRegByte, 0x2e, 0x00, 0x00, 0x00}) {
			return nil, fmt.Errorf("swrl-pf-maxcount: unexpected stock cave bytes in %s", fn.name)
		}
		patched = false
	default:
		return nil, fmt.Errorf("swrl-pf-maxcount: partly edited or unexpected state in %s (branchStock=%t branchPatched=%t cavePatched=%t relNone=%t)",
			fn.name, isStockBranch, isPatchedBranch, isPatchedCave, isRelNone)
	}

	branchTextOff := fn.value + uint64(branchPos+2)
	if err := checkNoRelocOverlap(obj, branchTextOff, 4, "swrl-pf-maxcount-branch"); err != nil {
		return nil, err
	}
	caveTextOff := fn.value + uint64(caveStart)

	return &PatchSite{
		Name:          "swrl-pf-maxcount",
		FileOffset:    obj.textOff + caveTextOff,
		TextOffset:    caveTextOff,
		Width:         caveLen,
		Function:      fn.name,
		Patched:       patched,
		OldBytes:      append([]byte(nil), curCave...),
		NewBytes:      newCave,
		RelaOffset:    relas[0].fileOffset,
		funcOffset:    uint64(caveStart),
		hasFuncOffset: true,
		extraSites: []PatchSite{{
			Name:          "swrl-pf-maxcount-branch",
			FileOffset:    obj.textOff + branchTextOff,
			TextOffset:    branchTextOff,
			Width:         4,
			Function:      fn.name,
			Patched:       patched,
			OldBytes:      append([]byte(nil), oldBranch[:]...),
			NewBytes:      append([]byte(nil), newBranch[:]...),
			funcOffset:    uint64(branchPos + 2),
			hasFuncOffset: true,
		}},
	}, nil
}

func locateSwrlPFMaxCountR580(obj *relocObj, fn objSym, fb []byte, caveStart int) (*PatchSite, error) {
	le := binary.LittleEndian

	// Locate R580 activeCount check block:
	//   44 8b ab <activeOff:4>       mov activeOff(%rbx), %r13d
	//   0f 94 c0 0f b6 c0 41 01 c4   sete %al; movzbl %al,%eax; add %eax,%r12d
	//   [branchPos, 5B]:
	//     stock:   45 85 ed 74 <disp8>  (test %r13d,%r13d; je bodyStart)
	//     patched: e9 <rel32>           (jmp caveStart+7)
	//   [activeCheck = branchPos+5]:
	//     45 31 ed 44 39 a3 <numOff:4>  (xor %r13d,%r13d; cmp %r12d, numOff(%rbx))
	var (
		branchPos   = -1
		activeCheck = -1
		bodyStart   = -1
	)
	for i := 0; i+30 <= len(fb); i++ {
		if fb[i] != 0x44 || fb[i+1] != 0x8b || fb[i+2] != 0xab {
			continue
		}
		if !bytes.Equal(fb[i+7:i+16], []byte{0x0f, 0x94, 0xc0, 0x0f, 0xb6, 0xc0, 0x41, 0x01, 0xc4}) {
			continue
		}
		bp := i + 16
		ac := bp + 5
		if ac+10 > len(fb) || !bytes.Equal(fb[ac:ac+6], []byte{0x45, 0x31, 0xed, 0x44, 0x39, 0xa3}) {
			continue
		}
		branchPos = bp
		activeCheck = ac
		break
	}
	if branchPos < 0 {
		return nil, fmt.Errorf("swrl-pf-maxcount: R580 activeCount block not found in %s: %w", fn.name, errNotFound)
	}

	// Find bodyStart independently via `8b 8b <maxSwrlOff:4> 44 39 e1 0f 82` after activeCheck
	// so locating bodyStart works in both stock and patched states.
	for i := activeCheck; i+15 <= len(fb); i++ {
		if fb[i] == 0x8b && fb[i+1] == 0x8b && bytes.Equal(fb[i+6:i+11], []byte{0x44, 0x39, 0xe1, 0x0f, 0x82}) {
			bodyStart = i
			break
		}
	}
	if bodyStart < 0 {
		return nil, fmt.Errorf("swrl-pf-maxcount: R580 bodyStart not found in %s: %w", fn.name, errNotFound)
	}

	// Extract pSwrlEntries offset from `48 8b b3 <entriesOff:4> 48 8d 04 c6`.
	var entriesOff uint32
	haveEntries := false
	for i := bodyStart; i+11 <= len(fb); i++ {
		if fb[i] == 0x48 && fb[i+1] == 0x8b && fb[i+2] == 0xb3 &&
			bytes.Equal(fb[i+7:i+11], []byte{0x48, 0x8d, 0x04, 0xc6}) {
			entriesOff = le.Uint32(fb[i+3 : i+7])
			haveEntries = true
			break
		}
	}
	if !haveEntries {
		return nil, fmt.Errorf("swrl-pf-maxcount: R580 pSwrlEntries offset not found in %s: %w", fn.name, errNotFound)
	}

	// Find epilogue `5b 41 5c 41 5d c3` (pop %rbx; pop %r12; pop %r13; ret) preceding caveStart.
	epSeq := []byte{0x44, 0x89, 0xe8, 0x5b, 0x41, 0x5c, 0x41, 0x5d, 0xc3}
	epIdx := bytes.LastIndex(fb[:caveStart], epSeq)
	if epIdx < 0 {
		return nil, fmt.Errorf("swrl-pf-maxcount: R580 epilogue not found in %s: %w", fn.name, errNotFound)
	}
	retPop := epIdx + 3 // `pop %rbx; pop %r12; pop %r13; ret` (return value already in %eax)

	// Cave ends right before `44 89 e2 bf ff ff ff ff` (the `maxInstances > maxSwrl` printf block).
	caveEnd := -1
	for i := caveStart + 30; i+8 <= len(fb) && i <= caveStart+56; i++ {
		if bytes.Equal(fb[i:i+8], []byte{0x44, 0x89, 0xe2, 0xbf, 0xff, 0xff, 0xff, 0xff}) {
			caveEnd = i
			break
		}
	}
	if caveEnd < 0 || caveEnd-caveStart < 40 {
		return nil, fmt.Errorf("swrl-pf-maxcount: R580 cave bounds invalid [%d..%d) in %s", caveStart, caveEnd, fn.name)
	}
	caveLen := caveEnd - caveStart

	relas := obj.textRelasInRange(fn.value+uint64(caveStart), fn.value+uint64(caveEnd))
	if len(relas) != 1 {
		return nil, fmt.Errorf("swrl-pf-maxcount: expected 1 relocation in R580 cave %s+0x%x..0x%x, got %d", fn.name, caveStart, caveEnd, len(relas))
	}

	retDisp := retPop - (caveStart + 7)
	if retDisp < -128 || retDisp > 127 {
		return nil, fmt.Errorf("swrl-pf-maxcount: R580 retPop displacement %d out of int8 range in %s", retDisp, fn.name)
	}
	bodyRel := int32(bodyStart - (caveStart + 35))
	failRel := int32(activeCheck - (caveStart + 40))

	// Exact 40-byte cave (+ any trailing NOPs):
	//   +0  (5B): b8 2e 00 00 00            mov $0x2e, %eax
	//   +5  (2B): eb <retDisp8>             jmp retPop
	//   +7  (3B): 45 85 ed                  test %r13d, %r13d
	//   +10 (2B): 74 12                     je  +30 (L_body)
	//   +12 (3B): 41 ff cd                  dec %r13d
	//   +15 (2B): 75 12                     jne +35 (L_fail)
	//   +17 (7B): 48 8b 83 <entriesOff:4>   mov entriesOff(%rbx), %rax
	//   +24 (4B): 80 78 08 00               cmpb $0, 0x8(%rax)
	//   +28 (2B): 74 05                     je  +35 (L_fail)
	//   +30 (5B): e9 <bodyRel32>            jmp bodyStart   (r13d == 0)
	//   +35 (5B): e9 <failRel32>            jmp activeCheck
	newCave := make([]byte, 0, caveLen)
	newCave = append(newCave, 0xb8, 0x2e, 0x00, 0x00, 0x00)
	newCave = append(newCave, 0xeb, byte(int8(retDisp)))
	newCave = append(newCave, 0x45, 0x85, 0xed)
	newCave = append(newCave, 0x74, 0x12)
	newCave = append(newCave, 0x41, 0xff, 0xcd)
	newCave = append(newCave, 0x75, 0x12)
	newCave = append(newCave, 0x48, 0x8b, 0x83)
	newCave = le.AppendUint32(newCave, entriesOff)
	newCave = append(newCave, 0x80, 0x78, 0x08, 0x00)
	newCave = append(newCave, 0x74, 0x05)
	newCave = append(newCave, 0xe9)
	newCave = le.AppendUint32(newCave, uint32(bodyRel))
	newCave = append(newCave, 0xe9)
	newCave = le.AppendUint32(newCave, uint32(failRel))
	for len(newCave) < caveLen {
		newCave = append(newCave, 0x90)
	}

	jeDisp := bodyStart - (branchPos + 5)
	if jeDisp < -128 || jeDisp > 127 {
		return nil, fmt.Errorf("swrl-pf-maxcount: R580 stock je displacement out of int8 range in %s", fn.name)
	}
	oldBranch := []byte{0x45, 0x85, 0xed, 0x74, byte(int8(jeDisp))}
	var newBranch [5]byte
	newBranch[0] = 0xe9
	le.PutUint32(newBranch[1:5], uint32(int32((caveStart+7)-(branchPos+5))))

	curBranch := fb[branchPos : branchPos+5]
	curCave := fb[caveStart:caveEnd]
	isPatchedBranch := bytes.Equal(curBranch, newBranch[:])
	isStockBranch := bytes.Equal(curBranch, oldBranch)
	isPatchedCave := bytes.Equal(curCave, newCave)
	isRelNone := relas[0].typ == elf.R_X86_64_NONE
	isRelStock := relas[0].typ == elf.R_X86_64_PC32

	var patched bool
	switch {
	case isPatchedBranch && isPatchedCave && isRelNone:
		patched = true
	case isStockBranch && !isPatchedCave && isRelStock:
		callOff := int(relas[0].offset - fn.value - 1)
		if callOff < caveStart || callOff >= caveEnd || fb[callOff] != 0xe8 ||
			!bytes.Contains(curCave, []byte{0x41, 0xbd, 0x2e, 0x00, 0x00, 0x00}) {
			return nil, fmt.Errorf("swrl-pf-maxcount: unexpected R580 stock cave bytes in %s", fn.name)
		}
		patched = false
	default:
		return nil, fmt.Errorf("swrl-pf-maxcount: partly edited or unexpected R580 state in %s", fn.name)
	}

	branchTextOff := fn.value + uint64(branchPos)
	if err := checkNoRelocOverlap(obj, branchTextOff, 5, "swrl-pf-maxcount-branch"); err != nil {
		return nil, err
	}
	caveTextOff := fn.value + uint64(caveStart)

	return &PatchSite{
		Name:          "swrl-pf-maxcount",
		FileOffset:    obj.textOff + caveTextOff,
		TextOffset:    caveTextOff,
		Width:         caveLen,
		Function:      fn.name,
		Patched:       patched,
		OldBytes:      append([]byte(nil), curCave...),
		NewBytes:      newCave,
		RelaOffset:    relas[0].fileOffset,
		funcOffset:    uint64(caveStart),
		hasFuncOffset: true,
		extraSites: []PatchSite{{
			Name:          "swrl-pf-maxcount-branch",
			FileOffset:    obj.textOff + branchTextOff,
			TextOffset:    branchTextOff,
			Width:         5,
			Function:      fn.name,
			Patched:       patched,
			OldBytes:      oldBranch,
			NewBytes:      append([]byte(nil), newBranch[:]...),
			funcOffset:    uint64(branchPos),
			hasFuncOffset: true,
		}},
	}, nil
}

// ------------------------------------------------------------ CF-05: sriov-pf-ctx-hostdev & sriov-pf-ctx-plugin

// locateSriovPFCtxSibling scans for the objvgpu.c pDevice==NULL SR-IOV guard
// (`cmpb $0, bSriovOff(%reg); je/jmp ok_lbl; cmpb $0, bSriovOff+1(%reg); jne ok_lbl; ... mov $0x57,%eax`)
// and applies matchPred(obj.text, st, t1, d1) to distinguish the two siblings
// from p2p-sriov-gfid (vgpuGetCallingContextKernelHostVgpuDevice).
func locateSriovPFCtxSibling(
	obj *relocObj,
	rowName string,
	matchPred func(text []byte, st, t1 int, sriovOff uint32) bool,
) (*PatchSite, error) {
	errObjNotFound := []byte{0xb8, 0x57, 0x00, 0x00, 0x00}
	var (
		siteOff uint64
		patched bool
		count   int
	)

	for pos := 0; pos < len(obj.text); {
		rel := bytes.IndexByte(obj.text[pos:], 0x80)
		if rel < 0 {
			break
		}
		idx := pos + rel
		pos = idx + 1

		starts := [2]int{idx, -1}
		nStarts := 1
		if idx > 0 && obj.text[idx-1] == 0x41 {
			starts[0] = idx - 1
			starts[1] = idx
			nStarts = 2
		}

		for si := 0; si < nStarts; si++ {
			st := starts[si]
			p1, reg1, d1, ok := parseCmpByteDisp32Zero(obj.text, st)
			if !ok || p1+2 > len(obj.text) {
				continue
			}
			op1 := obj.text[p1]
			if op1 != 0x74 && op1 != 0xeb {
				continue
			}
			rel1 := int8(obj.text[p1+1])
			if rel1 >= 0 {
				continue
			}
			p2, reg2, d2, ok := parseCmpByteDisp32Zero(obj.text, p1+2)
			if !ok || reg2 != reg1 || d2 != d1+1 || p2+2 > len(obj.text) {
				continue
			}
			if obj.text[p2] != 0x75 {
				continue
			}
			rel2 := int8(obj.text[p2+1])
			t1 := (p1 + 2) + int(rel1)
			t2 := (p2 + 2) + int(rel2)
			if t1 != t2 || t1 < 16 || t1+2 > len(obj.text) {
				continue
			}
			if obj.text[t1] != 0x31 || obj.text[t1+1] != 0xc0 {
				continue
			}
			tailHi := p2 + 2 + 48
			if tailHi > len(obj.text) {
				tailHi = len(obj.text)
			}
			if !bytes.Contains(obj.text[p2+2:tailHi], errObjNotFound) {
				continue
			}
			if !matchPred(obj.text, st, t1, d1) {
				continue
			}

			if count == 0 {
				siteOff = uint64(p1)
				patched = op1 == 0xeb
			}
			count++
			break
		}
	}

	if count == 0 {
		return nil, fmt.Errorf("window: %s SR-IOV PF context branch not found in .text: %w", rowName, errNotFound)
	}
	if count > 1 {
		return nil, fmt.Errorf("unique: %d candidates for %s in .text (want 1)", count, rowName)
	}
	if err := checkNoRelocOverlap(obj, siteOff, 1, rowName); err != nil {
		return nil, err
	}
	out := &PatchSite{
		Name:       rowName,
		FileOffset: obj.textOff + siteOff,
		TextOffset: siteOff,
		Width:      1,
		Patched:    patched,
		OldBytes:   []byte{0x74},
		NewBytes:   []byte{0xeb},
	}
	if fn, ok := obj.functionAt(siteOff); ok {
		out.Function = fn.name
		out.funcOffset = siteOff - fn.value
		out.hasFuncOffset = true
	}
	return out, nil
}

func locateSriovPFCtxHostDev(obj *relocObj) (*PatchSite, error) {
	// vgpuGetCallingContextHostVgpuDevice stores `mov %rax, (%r12)` (`49 89 04 24`)
	// immediately before the shared `xor %eax,%eax` return-OK label, preceded by
	// `mov disp32(%rdx), %rax; test %rax,%rax; je rel8` and the `(flags >> 13) & 1` check.
	bPluginCheck := []byte{0xc1, 0xe8, 0x0d, 0x83, 0xe0, 0x01, 0x38, 0xc1, 0x75}
	return locateSriovPFCtxSibling(obj, "sriov-pf-ctx-hostdev", func(text []byte, st, t1 int, _ uint32) bool {
		if t1 < 32 {
			return false
		}
		// t1-4..t1: mov %rax, (%r12)
		if !bytes.Equal(text[t1-4:t1], []byte{0x49, 0x89, 0x04, 0x24}) {
			return false
		}
		// t1-16..t1-4: 48 8b 82 <off:4> 48 85 c0 74 <rel8>
		if !bytes.Equal(text[t1-16:t1-13], []byte{0x48, 0x8b, 0x82}) ||
			!bytes.Equal(text[t1-9:t1-5], []byte{0x48, 0x85, 0xc0, 0x74}) {
			return false
		}
		lo := t1 - 40
		if lo < 0 {
			lo = 0
		}
		return bytes.Contains(text[lo:t1-16], bPluginCheck)
	})
}

func locateSriovPFCtxPlugin(obj *relocObj) (*PatchSite, error) {
	// vgpuIsCallingContextPlugin checks `movb $0,(%rsi); cmpb $0, bSriovOff(%rdi); jne`
	// immediately before `xor %eax,%eax`, and before the pDevice==NULL block stores
	// `movb $0x1, (%r12); jmp ok_lbl`.
	return locateSriovPFCtxSibling(obj, "sriov-pf-ctx-plugin", func(text []byte, st, t1 int, sriovOff uint32) bool {
		if t1 < 12 || st < 16 {
			return false
		}
		// t1-12..t1: c6 06 00 80 bf <sriovOff:4> 00 75 <rel8>
		if !bytes.Equal(text[t1-12:t1-7], []byte{0xc6, 0x06, 0x00, 0x80, 0xbf}) {
			return false
		}
		if binary.LittleEndian.Uint32(text[t1-7:t1-3]) != sriovOff || text[t1-3] != 0x00 || text[t1-2] != 0x75 {
			return false
		}
		// Within 20 bytes before st: `41 c6 04 24 01 eb <rel8>` (`*pBPlugin = NV_TRUE; jmp ok_lbl`).
		lo := st - 20
		if lo < 0 {
			lo = 0
		}
		idx := bytes.Index(text[lo:st], []byte{0x41, 0xc6, 0x04, 0x24, 0x01, 0xeb})
		if idx < 0 || lo+idx+7 > st {
			return false
		}
		jmpEnd := lo + idx + 7
		return jmpEnd+int(int8(text[jmpEnd-1])) == t1
	})
}

// ------------------------------------------------------------ CF-07: pf-pma-client-ptables

func locatePFPMAClientPTables(obj *relocObj) (*PatchSite, error) {
	// memmgrInitPma tail (identical instruction-for-instruction on R580 & R620):
	//   +0  (8B): 41 c6 85 <offA:4> 01      movb $1, offA(%r13)
	//   +8  (8B): 41 80 be <virtOff:4> 00   cmpb $0, IS_VIRTUAL(%r14)
	//   +16 (2B): 74 12                     je   +0x12
	//   +18 (8B): 41 80 be <sriovOff:4> 00  cmpb $0, SRIOV(%r14)
	//   +26 (2B): 75 08                     jne  +0x08
	//   +28 (8B): 41 c6 85 <offA:4> 00      movb $0, offA(%r13)
	//   +36 (8B): 41 80 be <hostOff:4> 00   cmpb $0, HOST_VGPU(%r14)
	//   +44 (2B): <74|eb> 12                je/jmp +0x12  <-- 1-byte site (+44)
	//   +46 (8B): 41 80 bd <vgpuPma:4> 00   cmpb $0, bVgpuPmaSupport(%r13)
	//   +54 (2B): 74 <rel8>                 je   <else>
	//   +56 (8B): 41 c6 85 <pmaPtOff:4> 00  movb $0, bClientPageTablesPmaManaged(%r13)
	//   +64 (10B): 44 89 e0 41 5c 41 5d 41 5e c3
	const winLen = 74
	le := binary.LittleEndian
	epilogue := []byte{0x44, 0x89, 0xe0, 0x41, 0x5c, 0x41, 0x5d, 0x41, 0x5e, 0xc3}

	var (
		siteOff uint64
		patched bool
		count   int
	)

	for pos := 0; pos+winLen <= len(obj.text); {
		rel := bytes.Index(obj.text[pos:], epilogue)
		if rel < 0 {
			break
		}
		epPos := pos + rel
		pos = epPos + 1
		if epPos < 64 {
			continue
		}
		w := obj.text[epPos-64 : epPos+10]
		if !bytes.Equal(w[0:3], []byte{0x41, 0xc6, 0x85}) || w[7] != 0x01 {
			continue
		}
		if !bytes.Equal(w[8:11], []byte{0x41, 0x80, 0xbe}) || w[15] != 0x00 || w[16] != 0x74 || w[17] != 0x12 {
			continue
		}
		if !bytes.Equal(w[18:21], []byte{0x41, 0x80, 0xbe}) || w[25] != 0x00 || w[26] != 0x75 || w[27] != 0x08 {
			continue
		}
		if !bytes.Equal(w[28:31], []byte{0x41, 0xc6, 0x85}) || w[35] != 0x00 {
			continue
		}
		offA := le.Uint32(w[3:7])
		if le.Uint32(w[31:35]) != offA {
			continue
		}
		if !bytes.Equal(w[36:39], []byte{0x41, 0x80, 0xbe}) || w[43] != 0x00 {
			continue
		}
		op := w[44]
		if (op != 0x74 && op != 0xeb) || w[45] != 0x12 {
			continue
		}
		if !bytes.Equal(w[46:49], []byte{0x41, 0x80, 0xbd}) || w[53] != 0x00 || w[54] != 0x74 {
			continue
		}
		if !bytes.Equal(w[56:59], []byte{0x41, 0xc6, 0x85}) || w[63] != 0x00 {
			continue
		}
		pmaPtOff := le.Uint32(w[59:63])
		if pmaPtOff != offA+4 {
			continue
		}

		if count == 0 {
			siteOff = uint64(epPos - 64 + 44)
			patched = op == 0xeb
		}
		count++
	}

	if count == 0 {
		return nil, fmt.Errorf("window: pf-pma-client-ptables not found in .text: %w", errNotFound)
	}
	if count > 1 {
		return nil, fmt.Errorf("unique: %d candidates for pf-pma-client-ptables in .text (want 1)", count)
	}
	if err := checkNoRelocOverlap(obj, siteOff, 1, "pf-pma-client-ptables"); err != nil {
		return nil, err
	}
	out := &PatchSite{
		Name:       "pf-pma-client-ptables",
		FileOffset: obj.textOff + siteOff,
		TextOffset: siteOff,
		Width:      1,
		Patched:    patched,
		OldBytes:   []byte{0x74},
		NewBytes:   []byte{0xeb},
	}
	if fn, ok := obj.functionAt(siteOff); ok {
		out.Function = fn.name
		out.funcOffset = siteOff - fn.value
		out.hasFuncOffset = true
	}
	return out, nil
}

// ------------------------------------------------------------ CF-08: vgx-rc-watchdog-restore, vgx-power-feature-restore & vgx-force-p2p-restore

// findInitVGXSpecificRegistry locates initVGXSpecificRegistry uniquely via its
// immutable prologue (`endbr64; push %r12; mov $0x55455555,%edx; sub $0x10,%rbp; mov %rdi,%r12`)
// corroborated by .rodata references to "RMDumpNvLog" (never patched) and "ForceP2P"
// (either active R_X86_64_32S when stock or zeroed R_X86_64_NONE when patched).
func findInitVGXSpecificRegistry(obj *relocObj) (fn objSym, writeRegSym string, err error) {
	prologue := []byte{
		0xf3, 0x0f, 0x1e, 0xfa, // endbr64
		0x41, 0x54, // push %r12
		0xba, 0x55, 0x55, 0x45, 0x55, // mov $0x55455555, %edx
		0x48, 0x83, 0xed, 0x10, // sub $0x10, %rbp
		0x49, 0x89, 0xfc, // mov %rdi, %r12
	}
	count := 0
	for _, f := range obj.textFuncs {
		if f.size < 0x70 || f.size > 0x120 {
			continue
		}
		fb := obj.text[f.value : f.value+f.size]
		if !bytes.HasPrefix(fb, prologue) {
			continue
		}
		relas := obj.textRelasInRange(f.value, f.value+f.size)
		hasDump := false
		hasForceP2P := false
		var dumpWriteSym string
		var p2pWriteSym string
		for i, r := range relas {
			if r.typ == elf.R_X86_64_32S && obj.relocStringEquals(r, "RMDumpNvLog") {
				hasDump = true
				// The RMDumpNvLog=1 write path (`mov $1,%edx; mov $"RMDumpNvLog",%rsi;
				// mov %r12,%rdi; call osWriteRegistryDword`) is never patched; its PC32
				// call relocation sits 8 bytes after the string relocation.
				if i+1 < len(relas) && relas[i+1].typ == elf.R_X86_64_PC32 && relas[i+1].offset == r.offset+8 {
					// Distinguish write (`mov $1,%edx` = `ba 01 00 00 00` before `mov $str,%rsi`)
					// from read (`lea 0xc(%rbp),%rdx` = `48 8d 55 0c`).
					if r.offset >= f.value+8 {
						relPos := int(r.offset - f.value)
						if bytes.Equal(fb[relPos-8:relPos-3], []byte{0xba, 0x01, 0x00, 0x00, 0x00}) {
							dumpWriteSym = relas[i+1].symName
						}
					}
				}
			}
			if (r.typ == elf.R_X86_64_32S || r.typ == elf.R_X86_64_NONE) && obj.relocStringEquals(r, "ForceP2P") {
				hasForceP2P = true
				if i+1 < len(relas) && (relas[i+1].typ == elf.R_X86_64_PC32 || relas[i+1].typ == elf.R_X86_64_NONE) && relas[i+1].offset == r.offset+5 {
					p2pWriteSym = relas[i+1].symName
				}
			}
		}
		wSym := dumpWriteSym
		if wSym == "" {
			wSym = p2pWriteSym
		}
		if !hasDump || !hasForceP2P || wSym == "" {
			continue
		}
		if dumpWriteSym != "" && p2pWriteSym != "" && dumpWriteSym != p2pWriteSym {
			continue
		}
		fn = f
		writeRegSym = wSym
		count++
	}
	if count == 0 {
		return objSym{}, "", fmt.Errorf("window: initVGXSpecificRegistry not found in .text: %w", errNotFound)
	}
	if count > 1 {
		return objSym{}, "", fmt.Errorf("unique: %d initVGXSpecificRegistry candidates (want 1)", count)
	}
	return fn, writeRegSym, nil
}

func locateVgxPowerFeatureRestore(obj *relocObj) (*PatchSite, error) {
	fn, writeRegSym, err := findInitVGXSpecificRegistry(obj)
	if err != nil {
		return nil, err
	}
	// CRITICAL INVARIANT: prologue `sub $0x10,%rbp; mov %rdi,%r12` at fn+0x0b..fn+0x12
	// is 100% preserved; ONLY the 12-byte `mov "RMPowerFeature",%rsi; call osWriteRegistryDword`
	// at fn+0x12..fn+0x1e is NOPed and its 2 relocations zeroed.
	const siteRel = 0x12
	const width = 12
	fb := obj.text[fn.value : fn.value+fn.size]
	if len(fb) < siteRel+width {
		return nil, fmt.Errorf("vgx-power-feature-restore: %s too short", fn.name)
	}
	stock := []byte{
		0x48, 0xc7, 0xc6, 0x00, 0x00, 0x00, 0x00, // mov $"RMPowerFeature", %rsi
		0xe8, 0x00, 0x00, 0x00, 0x00, // call osWriteRegistryDword
	}
	nops := bytes.Repeat([]byte{0x90}, width)

	textOff := fn.value + siteRel
	relas := obj.textRelasInRange(textOff, textOff+width)
	if len(relas) != 2 {
		return nil, fmt.Errorf("vgx-power-feature-restore: expected 2 relocations in %s+0x%x..0x%x, got %d", fn.name, siteRel, siteRel+width, len(relas))
	}
	if relas[0].offset != textOff+3 || !obj.relocStringEquals(relas[0], "RMPowerFeature") {
		return nil, fmt.Errorf("vgx-power-feature-restore: unexpected string relocation at %s+0x%x", fn.name, relas[0].offset-fn.value)
	}
	if relas[1].offset != textOff+8 || relas[1].symName != writeRegSym {
		return nil, fmt.Errorf("vgx-power-feature-restore: unexpected call relocation at %s+0x%x (got %q want %q)", fn.name, relas[1].offset-fn.value, relas[1].symName, writeRegSym)
	}

	cur := fb[siteRel : siteRel+width]
	isStock := bytes.Equal(cur, stock) && relas[0].typ == elf.R_X86_64_32S && relas[1].typ == elf.R_X86_64_PC32
	isPatched := bytes.Equal(cur, nops) && relas[0].typ == elf.R_X86_64_NONE && relas[1].typ == elf.R_X86_64_NONE
	if !isStock && !isPatched {
		return nil, fmt.Errorf("vgx-power-feature-restore: partly edited or unexpected bytes/relocations in %s+0x%x", fn.name, siteRel)
	}

	return &PatchSite{
		Name:          "vgx-power-feature-restore",
		FileOffset:    obj.textOff + textOff,
		TextOffset:    textOff,
		Width:         width,
		Function:      fn.name,
		Patched:       isPatched,
		OldBytes:      stock,
		NewBytes:      nops,
		RelaOffsets:   []uint64{relas[0].fileOffset, relas[1].fileOffset},
		funcOffset:    siteRel,
		hasFuncOffset: true,
	}, nil
}

func locateVgxRCWatchdogRestore(obj *relocObj) (*PatchSite, error) {
	fn, writeRegSym, err := findInitVGXSpecificRegistry(obj)
	if err != nil {
		return nil, err
	}
	fb := obj.text[fn.value : fn.value+fn.size]

	// Locate the unique "RmRcWatchdog" string relocation inside initVGXSpecificRegistry
	// (active R_X86_64_32S when stock, or R_X86_64_NONE when patched).
	fnRelas := obj.textRelasInRange(fn.value, fn.value+fn.size)
	var wdStrRela objRela
	wdCount := 0
	for _, r := range fnRelas {
		if (r.typ == elf.R_X86_64_32S || r.typ == elf.R_X86_64_NONE) && obj.relocStringEquals(r, "RmRcWatchdog") {
			wdStrRela = r
			wdCount++
		}
	}
	if wdCount == 0 {
		return nil, fmt.Errorf("vgx-rc-watchdog-restore: RmRcWatchdog relocation not found in %s: %w", fn.name, errNotFound)
	}
	if wdCount > 1 {
		return nil, fmt.Errorf("unique: %d RmRcWatchdog relocations in %s (want 1)", wdCount, fn.name)
	}

	const width = 17
	if wdStrRela.offset < fn.value+8 {
		return nil, fmt.Errorf("vgx-rc-watchdog-restore: RmRcWatchdog relocation offset underflow in %s", fn.name)
	}
	blkRel := int(wdStrRela.offset - fn.value - 8)
	if blkRel < 4 || blkRel+width+17 > len(fb) {
		return nil, fmt.Errorf("vgx-rc-watchdog-restore: block bounds out of range in %s", fn.name)
	}

	// Verify preceding `test %eax,%eax; jne <dump_write>` and that <dump_write>
	// ends with `eb <back>` jumping right onto blkRel (the NOP sled).
	if !bytes.Equal(fb[blkRel-4:blkRel-1], []byte{0x85, 0xc0, 0x75}) {
		return nil, fmt.Errorf("vgx-rc-watchdog-restore: missing RMDumpNvLog branch before %s+0x%x", fn.name, blkRel)
	}
	dumpTgt := blkRel + int(int8(fb[blkRel-1]))
	if dumpTgt <= blkRel+width || dumpTgt >= len(fb) {
		return nil, fmt.Errorf("vgx-rc-watchdog-restore: RMDumpNvLog branch target out of range in %s", fn.name)
	}
	// Verify immediately following ForceP2P = 0 block (17 bytes, either stock or
	// already NOPed by vgx-force-p2p-restore so both rows compose in either order).
	stock := []byte{
		0x4c, 0x89, 0xe7, // mov %r12, %rdi
		0x31, 0xd2, // xor %edx, %edx
		0x48, 0xc7, 0xc6, 0x00, 0x00, 0x00, 0x00, // mov $"RmRcWatchdog", %rsi
		0xe8, 0x00, 0x00, 0x00, 0x00, // call osWriteRegistryDword
	}
	nops := bytes.Repeat([]byte{0x90}, width)
	trail := fb[blkRel+width : blkRel+2*width]
	trailRelas := obj.textRelasInRange(fn.value+uint64(blkRel+width), fn.value+uint64(blkRel+2*width))
	trailOK := len(trailRelas) == 2 &&
		trailRelas[0].offset == fn.value+uint64(blkRel+width+8) &&
		obj.relocStringEquals(trailRelas[0], "ForceP2P") &&
		trailRelas[1].offset == fn.value+uint64(blkRel+width+13) &&
		trailRelas[1].symName == writeRegSym &&
		((bytes.Equal(trail, stock) && trailRelas[0].typ == elf.R_X86_64_32S && trailRelas[1].typ == elf.R_X86_64_PC32) ||
			(bytes.Equal(trail, nops) && trailRelas[0].typ == elf.R_X86_64_NONE && trailRelas[1].typ == elf.R_X86_64_NONE))
	if !trailOK {
		return nil, fmt.Errorf("vgx-rc-watchdog-restore: missing trailing ForceP2P write after %s+0x%x", fn.name, blkRel)
	}

	textOff := fn.value + uint64(blkRel)
	relas := obj.textRelasInRange(textOff, textOff+width)
	if len(relas) != 2 {
		return nil, fmt.Errorf("vgx-rc-watchdog-restore: expected 2 relocations in %s+0x%x..0x%x, got %d", fn.name, blkRel, blkRel+width, len(relas))
	}
	if relas[0].offset != textOff+8 || relas[1].offset != textOff+13 || relas[1].symName != writeRegSym {
		return nil, fmt.Errorf("vgx-rc-watchdog-restore: unexpected relocations in %s+0x%x", fn.name, blkRel)
	}

	cur := fb[blkRel : blkRel+width]
	isStock := bytes.Equal(cur, stock) && relas[0].typ == elf.R_X86_64_32S && relas[1].typ == elf.R_X86_64_PC32
	isPatched := bytes.Equal(cur, nops) && relas[0].typ == elf.R_X86_64_NONE && relas[1].typ == elf.R_X86_64_NONE
	if !isStock && !isPatched {
		return nil, fmt.Errorf("vgx-rc-watchdog-restore: partly edited or unexpected bytes/relocations in %s+0x%x", fn.name, blkRel)
	}

	return &PatchSite{
		Name:          "vgx-rc-watchdog-restore",
		FileOffset:    obj.textOff + textOff,
		TextOffset:    textOff,
		Width:         width,
		Function:      fn.name,
		Patched:       isPatched,
		OldBytes:      stock,
		NewBytes:      nops,
		RelaOffsets:   []uint64{relas[0].fileOffset, relas[1].fileOffset},
		funcOffset:    uint64(blkRel),
		hasFuncOffset: true,
	}, nil
}

// locateVgxForceP2PRestore NOPs the unconditional `osWriteRegistryDword(pGpu, "ForceP2P", 0)`
// write in initVGXSpecificRegistry (and zeroes its two relocations to R_X86_64_NONE) so native
// PCIe/NVLink P2P remains enabled on multi-GPU hosts even when --p2p off is configured.
func locateVgxForceP2PRestore(obj *relocObj) (*PatchSite, error) {
	fn, writeRegSym, err := findInitVGXSpecificRegistry(obj)
	if err != nil {
		return nil, err
	}
	fb := obj.text[fn.value : fn.value+fn.size]

	fnRelas := obj.textRelasInRange(fn.value, fn.value+fn.size)
	var fpStrRela objRela
	fpCount := 0
	for _, r := range fnRelas {
		if (r.typ == elf.R_X86_64_32S || r.typ == elf.R_X86_64_NONE) && obj.relocStringEquals(r, "ForceP2P") {
			fpStrRela = r
			fpCount++
		}
	}
	if fpCount == 0 {
		return nil, fmt.Errorf("vgx-force-p2p-restore: ForceP2P relocation not found in %s: %w", fn.name, errNotFound)
	}
	if fpCount > 1 {
		return nil, fmt.Errorf("unique: %d ForceP2P relocations in %s (want 1)", fpCount, fn.name)
	}

	const width = 17
	if fpStrRela.offset < fn.value+8 {
		return nil, fmt.Errorf("vgx-force-p2p-restore: ForceP2P relocation offset underflow in %s", fn.name)
	}
	blkRel := int(fpStrRela.offset - fn.value - 8)
	epilogue := []byte{0x41, 0x5c, 0x48, 0x83, 0xc5, 0x10, 0xc3} // pop %r12; add $0x10,%rbp; ret
	if blkRel < 0 || blkRel+width+len(epilogue) > len(fb) {
		return nil, fmt.Errorf("vgx-force-p2p-restore: block bounds out of range in %s", fn.name)
	}
	if !bytes.Equal(fb[blkRel+width:blkRel+width+len(epilogue)], epilogue) {
		return nil, fmt.Errorf("vgx-force-p2p-restore: missing function epilogue after %s+0x%x", fn.name, blkRel+width)
	}

	stock := []byte{
		0x4c, 0x89, 0xe7, // mov %r12, %rdi
		0x31, 0xd2, // xor %edx, %edx
		0x48, 0xc7, 0xc6, 0x00, 0x00, 0x00, 0x00, // mov $"ForceP2P", %rsi
		0xe8, 0x00, 0x00, 0x00, 0x00, // call osWriteRegistryDword
	}
	nops := bytes.Repeat([]byte{0x90}, width)

	textOff := fn.value + uint64(blkRel)
	relas := obj.textRelasInRange(textOff, textOff+width)
	if len(relas) != 2 {
		return nil, fmt.Errorf("vgx-force-p2p-restore: expected 2 relocations in %s+0x%x..0x%x, got %d", fn.name, blkRel, blkRel+width, len(relas))
	}
	if relas[0].offset != textOff+8 || !obj.relocStringEquals(relas[0], "ForceP2P") ||
		relas[1].offset != textOff+13 || relas[1].symName != writeRegSym {
		return nil, fmt.Errorf("vgx-force-p2p-restore: unexpected relocations in %s+0x%x", fn.name, blkRel)
	}

	cur := fb[blkRel : blkRel+width]
	isStock := bytes.Equal(cur, stock) && relas[0].typ == elf.R_X86_64_32S && relas[1].typ == elf.R_X86_64_PC32
	isPatched := bytes.Equal(cur, nops) && relas[0].typ == elf.R_X86_64_NONE && relas[1].typ == elf.R_X86_64_NONE
	if !isStock && !isPatched {
		return nil, fmt.Errorf("vgx-force-p2p-restore: partly edited or unexpected bytes/relocations in %s+0x%x", fn.name, blkRel)
	}

	return &PatchSite{
		Name:          "vgx-force-p2p-restore",
		FileOffset:    obj.textOff + textOff,
		TextOffset:    textOff,
		Width:         width,
		Function:      fn.name,
		Patched:       isPatched,
		OldBytes:      stock,
		NewBytes:      nops,
		RelaOffsets:   []uint64{relas[0].fileOffset, relas[1].fileOffset},
		funcOffset:    uint64(blkRel),
		hasFuncOffset: true,
	}, nil
}

// ------------------------------------------------------------ CF-09a: vgx-primary-device-restore

func locateVgxPrimaryDeviceRestore(obj *relocObj) (*PatchSite, error) {
	var (
		siteOff  uint64
		patched  bool
		oldBytes []byte
		count    int
	)

	for _, rel := range obj.textRelas {
		if rel.typ != elf.R_X86_64_PC32 || rel.symName != "os_is_vgx_hyper" || rel.offset == 0 {
			continue
		}
		at := rel.offset - 1
		if at+24 > uint64(len(obj.text)) || obj.text[at] != 0xe8 || obj.text[at+5] != 0x84 || obj.text[at+6] != 0xc0 {
			continue
		}

		// Stock: `75 <r0>` (jne skipTgt); Patched: `90 90`.
		var (
			isPatched bool
			skipTgt   int
			hasSkip   bool
			candOld   []byte
		)
		if obj.text[at+7] == 0x75 {
			skipTgt = int(at+9) + int(int8(obj.text[at+8]))
			hasSkip = true
			candOld = []byte{obj.text[at+7], obj.text[at+8]}
		} else if obj.text[at+7] == 0x90 && obj.text[at+8] == 0x90 {
			isPatched = true
		} else {
			continue
		}

		p := int(at + 9)
		// Optional 4-byte reload `mov disp8(%rbp), %rdi` (`48 8b 7d <disp8>` on R620).
		if p+4 <= len(obj.text) && obj.text[p] == 0x48 && obj.text[p+1] == 0x8b && obj.text[p+2] == 0x7d {
			p += 4
		}

		// Next: `cmpb $0x0, IS_VIRTUAL(%reg); jne skipTgt`.
		p1, _, _, ok := parseCmpByteDisp32Zero(obj.text, p)
		if !ok || p1+2 > len(obj.text) || obj.text[p1] != 0x75 {
			continue
		}
		t1 := (p1 + 2) + int(int8(obj.text[p1+1]))
		if hasSkip {
			if t1 != skipTgt {
				continue
			}
		} else {
			skipTgt = t1
			r0 := skipTgt - int(at+9)
			if r0 < -128 || r0 > 127 {
				continue
			}
			candOld = []byte{0x75, byte(int8(r0))}
		}

		// Next: `mov disp32(%reg), %rax` (`[48|49] 8b <80..87> <disp32>`)
		// + optional `mov %reg, %rdi` (`48|4c 89 <c7..ff>`)
		// + `call __x86_indirect_thunk_rax; test %al,%al; je skipTgt`.
		q := p1 + 2
		if q+16 > len(obj.text) {
			continue
		}
		if (obj.text[q] != 0x48 && obj.text[q] != 0x49) || obj.text[q+1] != 0x8b || obj.text[q+2]&0xf8 != 0x80 {
			continue
		}
		q += 7
		if q+3 <= len(obj.text) && (obj.text[q] == 0x48 || obj.text[q] == 0x4c) && obj.text[q+1] == 0x89 && obj.text[q+2]&0xc7 == 0xc7 {
			q += 3
		}
		if q+9 > len(obj.text) || obj.text[q] != 0xe8 || obj.text[q+5] != 0x84 || obj.text[q+6] != 0xc0 || obj.text[q+7] != 0x74 {
			continue
		}
		cRel, err := obj.relocAt(uint64(q + 1))
		if err != nil || cRel.typ != elf.R_X86_64_PC32 || cRel.symName != "__x86_indirect_thunk_rax" {
			continue
		}
		if (q+9)+int(int8(obj.text[q+8])) != skipTgt {
			continue
		}

		// Next: `testb $0x2, 0x11(%reg); jne skipTgt` (`[41] f6 <40..47> 11 02 75 <r3>`).
		r := q + 9
		if r < len(obj.text) && obj.text[r] == 0x41 {
			r++
		}
		if r+6 > len(obj.text) || obj.text[r] != 0xf6 || obj.text[r+1]&0xf8 != 0x40 ||
			obj.text[r+2] != 0x11 || obj.text[r+3] != 0x02 || obj.text[r+4] != 0x75 {
			continue
		}
		if (r+6)+int(int8(obj.text[r+5])) != skipTgt {
			continue
		}

		if count == 0 {
			siteOff = at + 7
			patched = isPatched
			oldBytes = candOld
		}
		count++
	}

	if count == 0 {
		return nil, fmt.Errorf("window: vgx-primary-device-restore not found in .text: %w", errNotFound)
	}
	if count > 1 {
		return nil, fmt.Errorf("unique: %d candidates for vgx-primary-device-restore in .text (want 1)", count)
	}
	if err := checkNoRelocOverlap(obj, siteOff, 2, "vgx-primary-device-restore"); err != nil {
		return nil, err
	}
	out := &PatchSite{
		Name:       "vgx-primary-device-restore",
		FileOffset: obj.textOff + siteOff,
		TextOffset: siteOff,
		Width:      2,
		Patched:    patched,
		OldBytes:   oldBytes,
		NewBytes:   []byte{0x90, 0x90},
	}
	if fn, ok := obj.functionAt(siteOff); ok {
		out.Function = fn.name
		out.funcOffset = siteOff - fn.value
		out.hasFuncOffset = true
	}
	return out, nil
}

// ------------------------------------------------------------ CF-09b: display-deferred-vblank

func locateDisplayDeferredVblank(obj *relocObj) (*PatchSite, error) {
	targets, err := collectVGXTargets(obj)
	if err != nil {
		return nil, err
	}
	isVGX := func(name string) bool {
		for _, t := range targets {
			if t == name {
				return true
			}
		}
		return false
	}

	var (
		siteOff uint64
		patched bool
		count   int
	)

	for _, rel := range obj.textRelas {
		if rel.typ != elf.R_X86_64_PC32 || rel.offset == 0 || !isVGX(rel.symName) {
			continue
		}
		at := rel.offset - 1
		if at+26 > uint64(len(obj.text)) || obj.text[at] != 0xe8 || obj.text[at+5] != 0x84 || obj.text[at+6] != 0xc0 {
			continue
		}
		op := obj.text[at+7]
		if op != 0x74 && op != 0xeb {
			continue
		}
		vblankBlk := int(at+9) + int(int8(obj.text[at+8]))

		// Immediately after: `mov %r12,%rdi; call vgpuSupportedGpu; test %al,%al; je vblankBlk`.
		if !bytes.Equal(obj.text[at+9:at+12], []byte{0x4c, 0x89, 0xe7}) ||
			obj.text[at+12] != 0xe8 || !obj.hasPC32RelocAt(at+13) ||
			obj.text[at+17] != 0x84 || obj.text[at+18] != 0xc0 || obj.text[at+19] != 0x74 {
			continue
		}
		if int(at+21)+int(int8(obj.text[at+20])) != vblankBlk {
			continue
		}
		// Followed by `test %r14,%r14; je afterLbl`.
		if !bytes.Equal(obj.text[at+21:at+25], []byte{0x4d, 0x85, 0xf6, 0x74}) {
			continue
		}
		afterLbl := int(at+26) + int(int8(obj.text[at+25]))

		// Verify vblankBlk structure:
		//   +0  (3B): 4c 89 e7               mov %r12, %rdi
		//   +3  (5B): e8 xx xx xx xx         call gpuIsGpuFullPower
		//   +8  (4B): 84 c0 74 <toAfter>     test %al,%al; je afterLbl
		//   +12 (5B): 4d 85 ed 74 <toAfter>  test %r13,%r13; je afterLbl
		//   +17 (7B): 41 8b 8d <off:4>       mov deferredVblankHeadMask(%r13), %ecx
		//   +24 (4B): 85 c9 74 <toAfter>     test %ecx,%ecx; je afterLbl
		//   +28 (5B): be <imm32>             mov $imm, %esi
		//   +33 (4B): 48 8d 7d 08            lea 0x8(%rbp), %rdi
		//   +37 (5B): e8 xx xx xx xx         call threadStateInit
		if vblankBlk < 0 || vblankBlk+42 > len(obj.text) {
			continue
		}
		vb := obj.text[vblankBlk : vblankBlk+42]
		if !bytes.Equal(vb[0:3], []byte{0x4c, 0x89, 0xe7}) || vb[3] != 0xe8 || !obj.hasPC32RelocAt(uint64(vblankBlk+4)) {
			continue
		}
		if vb[8] != 0x84 || vb[9] != 0xc0 || vb[10] != 0x74 || (vblankBlk+12)+int(int8(vb[11])) != afterLbl {
			continue
		}
		if !bytes.Equal(vb[12:16], []byte{0x4d, 0x85, 0xed, 0x74}) || (vblankBlk+17)+int(int8(vb[16])) != afterLbl {
			continue
		}
		if !bytes.Equal(vb[17:20], []byte{0x41, 0x8b, 0x8d}) {
			continue
		}
		if !bytes.Equal(vb[24:27], []byte{0x85, 0xc9, 0x74}) || (vblankBlk+28)+int(int8(vb[27])) != afterLbl {
			continue
		}
		if vb[28] != 0xbe || !bytes.Equal(vb[33:37], []byte{0x48, 0x8d, 0x7d, 0x08}) || vb[37] != 0xe8 || !obj.hasPC32RelocAt(uint64(vblankBlk+38)) {
			continue
		}

		if count == 0 {
			siteOff = at + 7
			patched = op == 0xeb
		}
		count++
	}

	if count == 0 {
		return nil, fmt.Errorf("window: display-deferred-vblank not found in .text: %w", errNotFound)
	}
	if count > 1 {
		return nil, fmt.Errorf("unique: %d candidates for display-deferred-vblank in .text (want 1)", count)
	}
	if err := checkNoRelocOverlap(obj, siteOff, 1, "display-deferred-vblank"); err != nil {
		return nil, err
	}
	out := &PatchSite{
		Name:       "display-deferred-vblank",
		FileOffset: obj.textOff + siteOff,
		TextOffset: siteOff,
		Width:      1,
		Patched:    patched,
		OldBytes:   []byte{0x74},
		NewBytes:   []byte{0xeb},
	}
	if fn, ok := obj.functionAt(siteOff); ok {
		out.Function = fn.name
		out.funcOffset = siteOff - fn.value
		out.hasFuncOffset = true
	}
	return out, nil
}

// ------------------------------------------------------------ CF-10: display-nvfbc-host

func locateDisplayNvFBCHost(obj *relocObj) (*PatchSite, error) {
	targets, err := collectVGXTargets(obj)
	if err != nil {
		return nil, err
	}
	isVGX := func(name string) bool {
		for _, t := range targets {
			if t == name {
				return true
			}
		}
		return false
	}

	le := binary.LittleEndian
	var (
		siteOff  uint64
		patched  bool
		oldBytes []byte
		newBytes []byte
		count    int
	)

	for _, rel := range obj.textRelas {
		if rel.typ != elf.R_X86_64_PC32 || rel.offset == 0 || !isVGX(rel.symName) {
			continue
		}
		at := rel.offset - 1
		if at+28 > uint64(len(obj.text)) || obj.text[at] != 0xe8 || obj.text[at+5] != 0x84 || obj.text[at+6] != 0xc0 || obj.text[at+7] != 0x74 {
			continue
		}
		hostPfPath := int(at+9) + int(int8(obj.text[at+8]))

		// cmpb $0, isGsp(%r13); mov $0x56, %eax; je vgxPidLookup
		p1, _, _, ok := parseCmpByteDisp32Zero(obj.text, int(at+9))
		if !ok || p1+11 > len(obj.text) {
			continue
		}
		if !bytes.Equal(obj.text[p1:p1+5], []byte{0xb8, 0x56, 0x00, 0x00, 0x00}) ||
			obj.text[p1+5] != 0x0f || obj.text[p1+6] != 0x84 {
			continue
		}
		vgxLookup := (p1 + 11) + int(int32(le.Uint32(obj.text[p1+7:p1+11])))
		abortPath := p1 + 11

		// Verify hostPfPath:
		//   c7 83 <vgpuInstOff:4> 00 00 00 00   movl $0, vgpuInstOff(%rbx)
		//   48 8b 45 00                         mov 0x0(%rbp), %rax
		//   8b 80 <procIdOff:4>                 mov procIdOff(%rax), %eax
		//   89 83 <pidOff:4>                    mov %eax, pidOff(%rbx)
		if hostPfPath < 0 || hostPfPath+26 > len(obj.text) {
			continue
		}
		hp := obj.text[hostPfPath : hostPfPath+26]
		if hp[0] != 0xc7 || hp[1] != 0x83 || !bytes.Equal(hp[6:10], []byte{0, 0, 0, 0}) ||
			!bytes.Equal(hp[10:14], []byte{0x48, 0x8b, 0x45, 0x00}) ||
			hp[14] != 0x8b || hp[15] != 0x80 || hp[20] != 0x89 || hp[21] != 0x83 {
			continue
		}
		vgpuInstOff := le.Uint32(hp[2:6])
		procIdOff := le.Uint32(hp[16:20])

		// Verify vgxLookup:
		//   +0  (4B): 48 8b 45 00              mov 0x0(%rbp), %rax
		//   +4  (7B): 48 8d 93 <vgpuInstOff:4> lea vgpuInstOff(%rbx), %rdx
		//   +11 (3B): 4c 89 ef                 mov %r13, %rdi
		//   +14 (6B): 8b b0 <procIdOff:4>      mov procIdOff(%rax), %esi
		//   +20 (5B): e8 xx xx xx xx           call vgpuMgrGetVgpuInstanceFromPid
		//   +25 (2B): 85 c0                    test %eax, %eax
		//   +27 (6B): 0f 85 <rel32>            jne abortPath (stock) | hostPfPath (patched)
		if vgxLookup < 0 || vgxLookup+33 > len(obj.text) {
			continue
		}
		vl := obj.text[vgxLookup : vgxLookup+33]
		if !bytes.Equal(vl[0:4], []byte{0x48, 0x8b, 0x45, 0x00}) ||
			!bytes.Equal(vl[4:7], []byte{0x48, 0x8d, 0x93}) || le.Uint32(vl[7:11]) != vgpuInstOff ||
			!bytes.Equal(vl[11:14], []byte{0x4c, 0x89, 0xef}) ||
			vl[14] != 0x8b || vl[15] != 0xb0 || le.Uint32(vl[16:20]) != procIdOff ||
			vl[20] != 0xe8 || !obj.hasPC32RelocAt(uint64(vgxLookup+21)) ||
			!bytes.Equal(vl[25:29], []byte{0x85, 0xc0, 0x0f, 0x85}) {
			continue
		}

		jnePos := vgxLookup + 27
		wantOldRel := int32(abortPath - (jnePos + 6))
		wantNewRel := int32(hostPfPath - (jnePos + 6))
		curRel := int32(le.Uint32(vl[29:33]))

		var isPatched bool
		switch curRel {
		case wantOldRel:
			isPatched = false
		case wantNewRel:
			isPatched = true
		default:
			continue
		}

		var oldB, newB [4]byte
		le.PutUint32(oldB[:], uint32(wantOldRel))
		le.PutUint32(newB[:], uint32(wantNewRel))

		if count == 0 {
			siteOff = uint64(jnePos + 2)
			patched = isPatched
			oldBytes = append([]byte(nil), oldB[:]...)
			newBytes = append([]byte(nil), newB[:]...)
		}
		count++
	}

	if count == 0 {
		return nil, fmt.Errorf("window: display-nvfbc-host not found in .text: %w", errNotFound)
	}
	if count > 1 {
		return nil, fmt.Errorf("unique: %d candidates for display-nvfbc-host in .text (want 1)", count)
	}
	if err := checkNoRelocOverlap(obj, siteOff, 4, "display-nvfbc-host"); err != nil {
		return nil, err
	}
	out := &PatchSite{
		Name:       "display-nvfbc-host",
		FileOffset: obj.textOff + siteOff,
		TextOffset: siteOff,
		Width:      4,
		Patched:    patched,
		OldBytes:   oldBytes,
		NewBytes:   newBytes,
	}
	if fn, ok := obj.functionAt(siteOff); ok {
		out.Function = fn.name
		out.funcOffset = siteOff - fn.value
		out.hasFuncOffset = true
	}
	return out, nil
}

// ------------------------------------------------------------ CF-29: pf-nonsriov-raw-cbc

func locatePFNonSriovRawCBC(obj *relocObj) (*PatchSite, error) {
	// Find unique STT_FUNC referencing "RMDisable1to4ComptaglineAllocation".
	var (
		fn      objSym
		fnCount int
	)
	for _, rel := range obj.textRelas {
		if rel.typ != elf.R_X86_64_32S || !obj.relocStringEquals(rel, "RMDisable1to4ComptaglineAllocation") {
			continue
		}
		f, ok := obj.functionAt(rel.offset)
		if !ok {
			continue
		}
		if fnCount > 0 && f.value == fn.value {
			continue
		}
		fn = f
		fnCount++
	}
	if fnCount == 0 {
		return nil, fmt.Errorf("window: pf-nonsriov-raw-cbc function anchor not found: %w", errNotFound)
	}
	if fnCount > 1 {
		return nil, fmt.Errorf("unique: %d functions reference RMDisable1to4ComptaglineAllocation (want 1)", fnCount)
	}

	targets, err := collectVGXTargets(obj)
	if err != nil {
		return nil, err
	}
	isVGX := func(name string) bool {
		for _, t := range targets {
			if t == name {
				return true
			}
		}
		return false
	}

	le := binary.LittleEndian
	fb := obj.text[fn.value : fn.value+fn.size]
	var (
		siteOff  uint64
		patched  bool
		oldBytes []byte
		count    int
	)

	for _, rel := range obj.textRelasInRange(fn.value, fn.value+fn.size) {
		if rel.typ != elf.R_X86_64_PC32 || !isVGX(rel.symName) || rel.offset < fn.value+1 {
			continue
		}
		at := int(rel.offset - fn.value - 1)
		if at < 12 || at+29 > len(fb) || fb[at] != 0xe8 || fb[at+5] != 0x84 || fb[at+6] != 0xc0 {
			continue
		}

		// Preceding check: `mov %r12,%rdi; call IsDFPGA; test %al,%al; jne oneToOneLbl` (12 bytes before at).
		if !bytes.Equal(fb[at-12:at-9], []byte{0x4c, 0x89, 0xe7}) ||
			fb[at-9] != 0xe8 || !obj.hasPC32RelocAt(fn.value+uint64(at-8)) ||
			fb[at-4] != 0x84 || fb[at-3] != 0xc0 || fb[at-2] != 0x75 {
			continue
		}
		oneToOneLbl := at + int(int8(fb[at-1]))
		if oneToOneLbl < 0 || oneToOneLbl+7 > len(fb) ||
			fb[oneToOneLbl] != 0xc6 || fb[oneToOneLbl+1] != 0x83 || fb[oneToOneLbl+6] != 0x01 {
			continue
		}
		oneToOneOff := le.Uint32(fb[oneToOneLbl+2 : oneToOneLbl+6])

		// Trailing check: `mov %r12,%rdi; call getArch; cmp $1,%eax; ja oneToOneLbl; movb $1, rawOff(%rbx)`.
		if !bytes.Equal(fb[at+9:at+12], []byte{0x4c, 0x89, 0xe7}) ||
			fb[at+12] != 0xe8 || !obj.hasPC32RelocAt(fn.value+uint64(at+13)) ||
			!bytes.Equal(fb[at+17:at+21], []byte{0x83, 0xf8, 0x01, 0x77}) {
			continue
		}
		if (at+22)+int(int8(fb[at+21])) != oneToOneLbl {
			continue
		}
		if fb[at+22] != 0xc6 || fb[at+23] != 0x83 || fb[at+28] != 0x01 ||
			le.Uint32(fb[at+24:at+28]) != oneToOneOff+1 {
			continue
		}

		relDisp := oneToOneLbl - (at + 9)
		if relDisp < -128 || relDisp > 127 {
			continue
		}
		wantOld := []byte{0x75, byte(int8(relDisp))}
		var isPatched bool
		if bytes.Equal(fb[at+7:at+9], wantOld) {
			isPatched = false
		} else if fb[at+7] == 0x90 && fb[at+8] == 0x90 {
			isPatched = true
		} else {
			return nil, fmt.Errorf("pf-nonsriov-raw-cbc: unexpected branch bytes at %s+0x%x", fn.name, at+7)
		}

		if count == 0 {
			siteOff = fn.value + uint64(at+7)
			patched = isPatched
			oldBytes = wantOld
		}
		count++
	}

	if count == 0 {
		return nil, fmt.Errorf("window: pf-nonsriov-raw-cbc VGX branch not found in %s: %w", fn.name, errNotFound)
	}
	if count > 1 {
		return nil, fmt.Errorf("unique: %d candidates for pf-nonsriov-raw-cbc in %s (want 1)", count, fn.name)
	}
	if err := checkNoRelocOverlap(obj, siteOff, 2, "pf-nonsriov-raw-cbc"); err != nil {
		return nil, err
	}
	return &PatchSite{
		Name:          "pf-nonsriov-raw-cbc",
		FileOffset:    obj.textOff + siteOff,
		TextOffset:    siteOff,
		Width:         2,
		Function:      fn.name,
		Patched:       patched,
		OldBytes:      oldBytes,
		NewBytes:      []byte{0x90, 0x90},
		funcOffset:    siteOff - fn.value,
		hasFuncOffset: true,
	}, nil
}

// ------------------------------------------------------------ vgx-timeout-restore (P1-2)

// locateVgxTimeoutRestore restores stock RM global default timeouts (4.0 s
// interactive / 30.0 s compute) in osGetTimeoutParams (_nv045401rm on R620,
// _nv049663rm on R580) instead of clamping both paths to the 1.8 s VGX limit
// (`0x1b7740` us) when hypervisorIsVgxHyper() is true.
func locateVgxTimeoutRestore(obj *relocObj) (*PatchSite, error) {
	vgxTargets, err := collectVGXTargets(obj)
	if err != nil {
		return nil, fmt.Errorf("vgx-timeout-restore: %w", err)
	}
	isVGX := make(map[string]bool, len(vgxTargets))
	for _, t := range vgxTargets {
		isVGX[t] = true
	}

	store18s := []byte{0x41, 0xc7, 0x06, 0x40, 0x77, 0x1b, 0x00} // movl $0x1b7740, (%r14) (1.8 s)
	store4s := []byte{0x41, 0xc7, 0x06, 0x00, 0x09, 0x3d, 0x00}  // movl $0x3d0900, (%r14) (4.0 s)
	store30s := []byte{0x41, 0xc7, 0x06, 0x80, 0xc3, 0xc9, 0x01} // movl $0x1c9c380, (%r14) (30.0 s)
	storeMode := []byte{0x41, 0xc7, 0x45, 0x00, 0x08, 0x00, 0x00, 0x00}
	storeScale1 := []byte{0x41, 0xc7, 0x04, 0x24, 0x01, 0x00, 0x00, 0x00}
	storeScale60 := []byte{0x41, 0xc7, 0x04, 0x24, 0x3c, 0x00, 0x00, 0x00}

	var (
		found *PatchSite
		count int
	)

	for _, fn := range obj.textFuncs {
		if fn.size < 0x70 || fn.size > 0x200 {
			continue
		}
		fb := obj.text[fn.value : fn.value+fn.size]
		off18s := bytes.Index(fb, store18s)
		off4s := bytes.Index(fb, store4s)
		off30s := bytes.Index(fb, store30s)
		if off18s < 0 || off4s < 0 || off30s < 0 {
			continue
		}
		if !bytes.Contains(fb, storeMode) || !bytes.Contains(fb, storeScale1) || !bytes.Contains(fb, storeScale60) {
			continue
		}
		// Require unique store occurrences inside the candidate function.
		if bytes.Count(fb, store18s) != 1 || bytes.Count(fb, store4s) != 1 || bytes.Count(fb, store30s) != 1 {
			continue
		}

		// Collect the two hypervisorIsVgxHyper() calls inside fn.
		relas := obj.textRelasInRange(fn.value, fn.value+fn.size)
		var callOffs []int
		for _, r := range relas {
			if r.typ != elf.R_X86_64_PC32 || !isVGX[r.symName] || r.offset < fn.value+1 {
				continue
			}
			c := int(r.offset - fn.value - 1)
			if c+9 <= len(fb) && fb[c] == 0xe8 && fb[c+5] == 0x84 && fb[c+6] == 0xc0 {
				callOffs = append(callOffs, c)
			}
		}
		if len(callOffs) != 2 {
			continue
		}
		c1, c2 := callOffs[0], callOffs[1]
		br1, br2 := c1+7, c2+7

		// Site 1 (interactive 4.0 s path):
		//   R620 shape: br1+2 == off18s; stock `74 <disp>` (je off4s) -> patched `eb <disp>` (1-byte edit).
		//   R580 shape: br1+2 == off4s; stock `75 <disp>` (jne vgxCheck) -> patched `90 90` (2-byte edit).
		var (
			s1Width   int
			s1Old     []byte
			s1New     []byte
			s1Patched bool
			r580Shape bool
			r580Tgt1  int
		)
		if br1+2 == off18s {
			disp := off4s - (br1 + 2)
			if disp < -128 || disp > 127 || fb[br1+1] != byte(int8(disp)) {
				continue
			}
			s1Width = 1
			s1Old = []byte{0x74}
			s1New = []byte{0xeb}
			switch fb[br1] {
			case 0x74:
				s1Patched = false
			case 0xeb:
				s1Patched = true
			default:
				return nil, fmt.Errorf("vgx-timeout-restore: unexpected interactive branch byte 0x%02x at %s+0x%x", fb[br1], fn.name, br1)
			}
		} else if br1+2 == off4s {
			r580Shape = true
			s1Width = 2
			s1New = []byte{0x90, 0x90}
			if fb[br1] == 0x75 {
				tgt := (br1 + 2) + int(int8(fb[br1+1]))
				if tgt < 0 || tgt > off18s || off18s-tgt > 0x40 {
					continue
				}
				r580Tgt1 = tgt
				s1Old = []byte{fb[br1], fb[br1+1]}
				s1Patched = false
			} else if fb[br1] == 0x90 && fb[br1+1] == 0x90 {
				s1Old = []byte{0x75, 0x00}
				s1Patched = true
			} else {
				return nil, fmt.Errorf("vgx-timeout-restore: unexpected R580 interactive branch bytes at %s+0x%x", fn.name, br1)
			}
		} else {
			continue
		}

		// Site 2 (compute 30.0 s path):
		//   Both R620 & R580: br2+2 == off30s; stock `75 <disp>` (jne off18s / vgxCheck) -> patched `90 90`.
		if br2+2 != off30s {
			continue
		}
		var (
			s2Old     []byte
			s2Patched bool
		)
		if fb[br2] == 0x75 {
			tgt2 := (br2 + 2) + int(int8(fb[br2+1]))
			if !r580Shape {
				if tgt2 != off18s {
					continue
				}
			} else {
				if tgt2 < 0 || tgt2 > off18s || off18s-tgt2 > 0x40 {
					continue
				}
				if !s1Patched && tgt2 != r580Tgt1 {
					continue
				}
			}
			s2Old = []byte{fb[br2], fb[br2+1]}
			s2Patched = false
		} else if fb[br2] == 0x90 && fb[br2+1] == 0x90 {
			s2Old = []byte{0x75, 0x00}
			s2Patched = true
		} else {
			return nil, fmt.Errorf("vgx-timeout-restore: unexpected compute branch bytes at %s+0x%x", fn.name, br2)
		}

		if s1Patched != s2Patched {
			return nil, fmt.Errorf("vgx-timeout-restore: partly edited in %s (interactive=%v compute=%v)", fn.name, s1Patched, s2Patched)
		}

		s1Text := fn.value + uint64(br1)
		s2Text := fn.value + uint64(br2)
		if err := checkNoRelocOverlap(obj, s1Text, s1Width, "vgx-timeout-restore"); err != nil {
			return nil, err
		}
		if err := checkNoRelocOverlap(obj, s2Text, 2, "vgx-timeout-restore-long"); err != nil {
			return nil, err
		}

		if count == 0 {
			found = &PatchSite{
				Name:          "vgx-timeout-restore",
				FileOffset:    obj.textOff + s1Text,
				TextOffset:    s1Text,
				Width:         s1Width,
				Function:      fn.name,
				Patched:       s1Patched,
				OldBytes:      s1Old,
				NewBytes:      s1New,
				funcOffset:    uint64(br1),
				hasFuncOffset: true,
				extraSites: []PatchSite{
					{
						Name:          "vgx-timeout-restore-long",
						FileOffset:    obj.textOff + s2Text,
						TextOffset:    s2Text,
						Width:         2,
						Function:      fn.name,
						Patched:       s2Patched,
						OldBytes:      s2Old,
						NewBytes:      []byte{0x90, 0x90},
						funcOffset:    uint64(br2),
						hasFuncOffset: true,
					},
				},
			}
		}
		count++
	}

	if count == 0 {
		return nil, fmt.Errorf("window: vgx-timeout-restore function not found in .text: %w", errNotFound)
	}
	if count > 1 {
		return nil, fmt.Errorf("unique: %d candidates for vgx-timeout-restore in .text (want 1)", count)
	}
	return found, nil
}

// ------------------------------------------------------------ pf-profiling-admin-policy (P1-4)

// locatePfProfilingAdminPolicy skips the VGX+SR-IOV forced CAP_PERFMON override
// in the RMCTRL 0x20801230 / 0x20801237 profiling helper (_nv022928rm on R620,
// _nv027334rm on R580) on bare-metal host PF so NVreg_RestrictProfilingToAdminUsers=0
// works identically to stock desktop drivers while preserving IS_VIRTUAL guest checks.
func locatePfProfilingAdminPolicy(obj *relocObj) (*PatchSite, error) {
	vgxTargets, err := collectVGXTargets(obj)
	if err != nil {
		return nil, fmt.Errorf("pf-profiling-admin-policy: %w", err)
	}
	isVGX := make(map[string]bool, len(vgxTargets))
	for _, t := range vgxTargets {
		isVGX[t] = true
	}

	le := binary.LittleEndian
	notSupp := []byte{0x41, 0xb8, 0x56, 0x00, 0x00, 0x00} // mov $0x56, %r8d (NV_ERR_NOT_SUPPORTED)

	var (
		siteOff uint64
		fnFound objSym
		patched bool
		count   int
	)

	for _, rel := range obj.textRelas {
		if rel.typ != elf.R_X86_64_PC32 || !isVGX[rel.symName] || rel.offset == 0 {
			continue
		}
		callOff := rel.offset - 1
		fn, ok := obj.functionAt(callOff)
		if !ok {
			continue
		}
		fb := obj.text[fn.value : fn.value+fn.size]
		at := int(callOff - fn.value)
		// Need: e8 xx xx xx xx (5) + 84 c0 (2) + (74|eb) 13 (2) + 19-byte guarded sequence.
		if at+28 > len(fb) || fb[at] != 0xe8 || fb[at+5] != 0x84 || fb[at+6] != 0xc0 {
			continue
		}
		brOff := at + 7
		if fb[brOff+1] != 0x13 {
			continue
		}
		var isPatched bool
		switch fb[brOff] {
		case 0x74: // je +0x13 (stock)
			isPatched = false
		case 0xeb: // jmp +0x13 (patched)
			isPatched = true
		default:
			continue
		}

		// Guarded sequence at brOff+2 (19 bytes):
		//   80 bb <disp32> 00       cmpb $0x0, disp32(%rbx)  ; IS_SRIOV_ENABLED
		//   74 0a                   je resumeOff
		//   80 7d 1f 00             cmpb $0x0, 0x1f(%rbp)    ; !bKernelClient
		//   0f 84 <rel32>           je perfmonOff
		seq := brOff + 2
		resumeOff := seq + 0x13
		if fb[seq] != 0x80 || fb[seq+1] != 0xbb || fb[seq+6] != 0x00 {
			continue
		}
		if fb[seq+7] != 0x74 || fb[seq+8] != 0x0a {
			continue
		}
		if !bytes.Equal(fb[seq+9:seq+13], []byte{0x80, 0x7d, 0x1f, 0x00}) {
			continue
		}
		if fb[seq+13] != 0x0f || fb[seq+14] != 0x84 {
			continue
		}
		perfDisp := int(int32(le.Uint32(fb[seq+15 : seq+19])))
		perfOff := resumeOff + perfDisp
		// Verify perfmonOff:
		//   bf 03 00 00 00          mov $0x3, %edi           ; RS_ACCESS_PERFMON
		//   e8 00 00 00 00          call os_check_access
		//   84 c0                   test %al, %al
		//   0f 85 <backRel32>       jne resumeOff
		if perfOff < 0 || perfOff+18 > len(fb) {
			continue
		}
		if !bytes.Equal(fb[perfOff:perfOff+6], []byte{0xbf, 0x03, 0x00, 0x00, 0x00, 0xe8}) ||
			!obj.hasPC32RelocAt(fn.value+uint64(perfOff+6)) ||
			!bytes.Equal(fb[perfOff+10:perfOff+14], []byte{0x84, 0xc0, 0x0f, 0x85}) {
			continue
		}
		backDisp := int(int32(le.Uint32(fb[perfOff+14 : perfOff+18])))
		if perfOff+18+backDisp != resumeOff {
			continue
		}
		tailEnd := perfOff + 0x38
		if tailEnd > len(fb) {
			tailEnd = len(fb)
		}
		if !bytes.Contains(fb[perfOff+18:tailEnd], notSupp) {
			continue
		}

		if count == 0 {
			siteOff = fn.value + uint64(brOff)
			fnFound = fn
			patched = isPatched
		}
		count++
	}

	if count == 0 {
		return nil, fmt.Errorf("window: pf-profiling-admin-policy site not found in .text: %w", errNotFound)
	}
	if count > 1 {
		return nil, fmt.Errorf("unique: %d candidates for pf-profiling-admin-policy in .text (want 1)", count)
	}
	if err := checkNoRelocOverlap(obj, siteOff, 1, "pf-profiling-admin-policy"); err != nil {
		return nil, err
	}
	return &PatchSite{
		Name:          "pf-profiling-admin-policy",
		FileOffset:    obj.textOff + siteOff,
		TextOffset:    siteOff,
		Width:         1,
		Function:      fnFound.name,
		Patched:       patched,
		OldBytes:      []byte{0x74},
		NewBytes:      []byte{0xeb},
		funcOffset:    siteOff - fnFound.value,
		hasFuncOffset: true,
	}, nil
}
