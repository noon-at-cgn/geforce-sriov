// SPDX-License-Identifier: MIT

package elfpatch

import (
	"debug/elf"
	"encoding/binary"
	"testing"
)

// TestBlindAudit_P1_3_TailTruncatedTextScanners verifies that placing each
// scanner's anchor bytes in the final bytes of .text (where fewer bytes remain
// than the scanner reads) returns a clean error instead of panicking with a
// slice/index bounds runtime error.
func TestBlindAudit_P1_3_TailTruncatedTextScanners(t *testing.T) {
	t.Run("p2p-status-clean_tail_guard", func(t *testing.T) {
		b := newRelBuilder()
		b.padText(64)
		// Guard `85 c0 75 1b` with only 10 bytes following (< p2pStatusCleanWidth=27).
		b.addText([]byte{0x85, 0xc0, 0x75, 0x1b, 0x90, 0x90, 0x90, 0x90, 0x90, 0x90, 0x90, 0x90, 0x90, 0x90})
		img := b.build()

		if _, err := InspectRow(img, "p2p-status-clean"); err == nil {
			t.Fatalf("expected clean not-found error on truncated p2p-status-clean tail, got nil")
		}
	})

	t.Run("p2p-cap-allow_tail_prefix", func(t *testing.T) {
		b := newRelBuilder()
		b.padText(64)
		// 9-byte prefix followed by only 3 bytes (at+11..at+15 would panic without at+42 check).
		tail := append([]byte(nil), p2pCapAllowPrefix...)
		tail = append(tail, 0x01, 0x02, 0x03)
		b.addText(tail)
		img := b.build()

		if _, err := InspectRow(img, "p2p-cap-allow"); err == nil {
			t.Fatalf("expected clean not-found error on truncated p2p-cap-allow tail, got nil")
		}
	})

	t.Run("dc-w2-present-pace_tail_offPos_plus_25", func(t *testing.T) {
		// Emit valid dc-info-tesla so locateDCW2PresentPace resolves teslaOff=0x55a8 -> qOff=0x55a3,
		// then append a near-match for dc-w2-present-pace ending right before obj.text[j+20] (offPos+25).
		const teslaOff = uint32(0x55a8)
		const qOff = teslaOff - 5
		le := binary.LittleEndian

		b := newRelBuilder()
		textSecSym := b.addSym(synthSym{name: "", bind: elf.STB_LOCAL, typ: elf.STT_SECTION, shndx: 1})
		helperSym := b.addUndef("_nv_gpu_get_info_helper")

		var d1Disp []byte
		d1Disp = append(d1Disp, 0xf3, 0x0f, 0x1e, 0xfa)
		d1Disp = append(d1Disp, 0x83, 0xf8, 0x11, 0x0f, 0x85, 0x50, 0x00, 0x00, 0x00)
		d1Disp = append(d1Disp, 0x41, 0x80, 0xbc, 0x24, 0x80, 0x0f, 0x00, 0x00, 0x00)
		d1Disp = append(d1Disp, 0x41, 0x0f, 0xb6, 0x84, 0x24)
		d1Disp = le.AppendUint32(d1Disp, teslaOff)
		d1CallPos := len(d1Disp)
		d1Disp = append(d1Disp, 0xe8, 0, 0, 0, 0, 0x84, 0xc0, 0x0f, 0x85, 0xdd, 0xf9, 0xff, 0xff, 0xc3)
		d1DispOff := b.addText(d1Disp)
		b.addRelaText(uint64(d1DispOff+d1CallPos+1), elf.R_X86_64_PC32, helperSym, -4)
		b.addFunc("_nv_gpu_get_info_v2_disp", d1DispOff, len(d1Disp))

		b.padText(16)
		d1Thunk := []byte{0xf3, 0x0f, 0x1e, 0xfa, 0xba, 0x01, 0x00, 0x00, 0x00, 0xe9, 0, 0, 0, 0}
		d1ThunkOff := b.addText(d1Thunk)
		b.addRelaText(uint64(d1ThunkOff+10), elf.R_X86_64_PC32, textSecSym, int64(d1DispOff)-4)
		d1ThunkSym := b.addFunc("_nv_rmctrl_20800102", d1ThunkOff, len(d1Thunk))

		roD1 := b.addRodataBytes(make([]byte, 24))
		le.PutUint32(b.rodata[roD1+16:roD1+20], 0x20800102)
		b.addRelaRodata(roD1, elf.R_X86_64_64, d1ThunkSym, 0)

		// Append truncated dc-w2-present-pace right at the end of .text:
		//   i+0..i+7:   41 80 bd <qOff:4> 00  (offPos = i+3)
		//   j+0..j+1:   74 0c                 (tgt1 = j+2+12 = j+14)
		//   j+2..j+11:  41 80 bd <v:4> 00 75 02 (tgt2 = j+12+2 = j+14)
		//   j+12..j+19: 41 80 bc 24 <disp:4>  (20 bytes from j -> offPos+25 == len(text), missing j+20!)
		var tail []byte
		tail = append(tail, 0x41, 0x80, 0xbd)
		tail = le.AppendUint32(tail, qOff)
		tail = append(tail, 0x00)
		tail = append(tail, 0x74, 0x0c)
		tail = append(tail, 0x41, 0x80, 0xbd, 0x10, 0x0e, 0x00, 0x00, 0x00, 0x75, 0x02)
		tail = append(tail, 0x41, 0x80, 0xbc, 0x24, 0x20, 0x01, 0x00, 0x00) // ends at j+19 = offPos+24
		b.addText(tail)
		img := b.build()

		if _, err := InspectRow(img, "dc-w2-present-pace"); err == nil {
			t.Fatalf("expected clean not-found error on truncated dc-w2-present-pace tail, got nil")
		}
	})

	t.Run("mig-gpu-prop_r620_tail", func(t *testing.T) {
		b := newRelBuilder()
		b.padText(32)
		// R620 prefix + anc620 + only 2 trailing bytes (< 4 bytes needed for prop).
		tail := []byte{
			0x89, 0xd1, 0xbe, 0x07, 0x00, 0x00, 0x00,
			0x83, 0xe1, 0x1f, 0x48, 0xd3, 0xee, 0x83, 0xe6, 0x01, 0x40, 0x88, 0xb7,
			0x10, 0x20,
		}
		b.addText(tail)
		img := b.build()

		if _, err := InspectRow(img, "mig-gpu-prop"); err == nil {
			t.Fatalf("expected clean not-found error on truncated mig-gpu-prop R620 tail, got nil")
		}
	})

	t.Run("mig-gpu-prop_r580_tail", func(t *testing.T) {
		b := newRelBuilder()
		b.padText(32)
		// R580 prefix + anc580 + only 2 trailing bytes (< 4 bytes needed for prop).
		tail := []byte{
			0x41, 0xb8, 0x66, 0x00, 0x00, 0x00,
			0x49, 0xd3, 0xe8, 0x41, 0x83, 0xe0, 0x01, 0x44, 0x88, 0x87,
			0x10, 0x20,
		}
		b.addText(tail)
		img := b.build()

		if _, err := InspectRow(img, "mig-gpu-prop"); err == nil {
			t.Fatalf("expected clean not-found error on truncated mig-gpu-prop R580 tail, got nil")
		}
	})
}

// TestBlindAudit_P1_3_MalformedSTTFuncBounds verifies that openTextObj() and
// findNamedFunc() reject STT_FUNC symbols whose [st_value, st_value+st_size)
// exceeds len(.text) or overflows uint64, preventing runtime panics in locators
// that slice obj.text[fn.value : fn.value+fn.size].
func TestBlindAudit_P1_3_MalformedSTTFuncBounds(t *testing.T) {
	b := newRelBuilder()
	validOff := b.addText([]byte{0xf3, 0x0f, 0x1e, 0xfa, 0xc3, 0x90, 0x90, 0x90})
	b.addFunc("valid_fn", validOff, 8)
	// Out-of-bounds: starts in .text, size runs past len(.text).
	oobSymIdx := b.addSym(synthSym{
		name:  "oob_size_fn",
		bind:  elf.STB_GLOBAL,
		typ:   elf.STT_FUNC,
		shndx: 1,
		value: 0,
		size:  0x10000,
	})
	// Out-of-bounds: starts past len(.text).
	b.addSym(synthSym{
		name:  "oob_val_fn",
		bind:  elf.STB_GLOBAL,
		typ:   elf.STT_FUNC,
		shndx: 1,
		value: 0x2000,
		size:  16,
	})
	// Out-of-bounds: value + size overflows uint64.
	b.addSym(synthSym{
		name:  "oob_overflow_fn",
		bind:  elf.STB_GLOBAL,
		typ:   elf.STT_FUNC,
		shndx: 1,
		value: 4,
		size:  ^uint64(0),
	})

	// Point RMCTRL 0x20808165 (dc-nvenc-unlimited) at offset 0 where oob_size_fn starts,
	// so locating dc-nvenc-unlimited exercises functionAt() and would panic if oob_size_fn
	// were admitted into obj.textFuncs.
	le := binary.LittleEndian
	ro := b.addRodataBytes(make([]byte, 24))
	le.PutUint32(b.rodata[ro+16:ro+20], 0x20808165)
	b.addRelaRodata(ro, elf.R_X86_64_64, oobSymIdx, 0)

	img := b.build()
	obj, err := openTextObj(img, false)
	if err != nil {
		t.Fatalf("openTextObj: %v", err)
	}

	if len(obj.textFuncs) != 1 || obj.textFuncs[0].name != "valid_fn" {
		t.Fatalf("obj.textFuncs = %+v, want only valid_fn", obj.textFuncs)
	}
	if fn, ok := obj.findNamedFunc("valid_fn"); !ok || fn.name != "valid_fn" {
		t.Fatalf("findNamedFunc(valid_fn) = %+v, %v; want found", fn, ok)
	}
	for _, bad := range []string{"oob_size_fn", "oob_val_fn", "oob_overflow_fn"} {
		if fn, ok := obj.findNamedFunc(bad); ok {
			t.Fatalf("findNamedFunc(%q) unexpectedly accepted out-of-bounds symbol: %+v", bad, fn)
		}
	}

	// Ensure InspectRow(dc-nvenc-unlimited) returns a clean error rather than panicking.
	if _, err := InspectRow(img, "dc-nvenc-unlimited"); err == nil {
		t.Fatalf("expected clean error for dc-nvenc-unlimited with out-of-bounds STT_FUNC, got nil")
	}
}
