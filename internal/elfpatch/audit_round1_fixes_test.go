// SPDX-License-Identifier: MIT

package elfpatch

import (
	"bytes"
	"debug/elf"
	"encoding/binary"
	"testing"
)

func TestAuditRound1_P1_7_R580SwrlOverrunGuardUses64BitImulShr(t *testing.T) {
	img := buildSyntheticConsumerPF(layoutR580)
	site, err := InspectRow(img, "swrl-overrun-guard")
	if err != nil {
		t.Fatalf("InspectRow(swrl-overrun-guard): %v", err)
	}
	if !bytes.Contains(site.NewBytes, []byte{0x48, 0x0f, 0xaf, 0xc2, 0x48, 0xd1, 0xe8}) {
		t.Fatalf("expected 64-bit imul %%rdx,%%rax + shr $1,%%rax (48 0f af c2 48 d1 e8) in R580 swrl-overrun-guard, got %x", site.NewBytes)
	}
}

func TestAuditRound1_P2_2_RelocOverlapExcludingAndBleedIn(t *testing.T) {
	obj := &relocObj{
		textRelasByOff: []objRela{
			{offset: 0x100, typ: elf.R_X86_64_PC32, fileOffset: 0x1000},
			{offset: 0x108, typ: elf.R_X86_64_PC32, fileOffset: 0x1018},
		},
	}

	// Bleed-in: relocation at 0x100..0x104 bleeds into range [0x102, 0x106).
	got := obj.textRelasInRange(0x102, 0x106)
	if len(got) != 1 || got[0].offset != 0x100 {
		t.Fatalf("textRelasInRange missed bleed-in relocation at 0x100: got %+v", got)
	}

	// verifySiteNoRelocOverlap must still flag undeclared overlapping reloc at 0x108
	// even when the site declares RelaOffset for 0x100.
	site := &PatchSite{
		Name:       "test-row",
		TextOffset: 0x100,
		Width:      0x10,
		RelaOffset: 0x1000,
	}
	if err := verifySiteNoRelocOverlap(obj, site); err == nil {
		t.Fatalf("expected verifySiteNoRelocOverlap to reject undeclared overlapping relocation at 0x108")
	}

	// Declaring both relocations passes cleanly.
	site.RelaOffsets = []uint64{0x1000, 0x1018}
	if err := verifySiteNoRelocOverlap(obj, site); err != nil {
		t.Fatalf("verifySiteNoRelocOverlap failed when all overlapping relocations declared: %v", err)
	}
}

func TestAuditRound1_P2_3_GrCapsDynamicFallbackWhenStoreShifted(t *testing.T) {
	// Build a minimal ELF64 shared object containing a hardcoded vload (0xd6a)
	// paired with a shifted vstore (0x1126c, not in grCapsVecShapes) so the
	// dynamic fallback must trigger even though lhits == 1.
	img := make([]byte, 0x4000)
	copy(img[0:4], []byte{0x7f, 'E', 'L', 'F'})
	img[4] = 2 // ELFCLASS64
	img[5] = 1 // ELFDATA2LSB
	le := binary.LittleEndian
	le.PutUint16(img[0x10:0x12], uint16(elf.ET_DYN))
	le.PutUint16(img[0x12:0x14], uint16(elf.EM_X86_64))
	le.PutUint64(img[0x20:0x28], 0x40) // e_phoff
	le.PutUint16(img[0x36:0x38], 56)   // e_phentsize
	le.PutUint16(img[0x38:0x3a], 1)    // e_phnum

	// Single PT_LOAD RX segment covering [0x1000..0x3000) with trailing zero padding for trampoline cave.
	ph := img[0x40 : 0x40+56]
	le.PutUint32(ph[0:4], uint32(elf.PT_LOAD))
	le.PutUint32(ph[4:8], uint32(elf.PF_R|elf.PF_X))
	le.PutUint64(ph[8:16], 0x1000)  // p_offset
	le.PutUint64(ph[16:24], 0x1000) // p_vaddr
	le.PutUint64(ph[32:40], 0x1e00) // p_filesz (leaves 0x200 slack in last page for cave)
	le.PutUint64(ph[40:48], 0x1e00) // p_memsz

	// Code at 0x1100: hardcoded vload (disp1=0xd6a), followed by shifted vstore (disp2=0x1126c).
	copy(img[0x1100:0x1104], []byte{0xf3, 0x0f, 0x6f, 0x87})
	le.PutUint32(img[0x1104:0x1108], 0xd6a)
	copy(img[0x1110:0x1113], []byte{0x0f, 0x11, 0x87})
	le.PutUint32(img[0x1113:0x1117], 0x1126c)
	// Non-zero sentinel byte so trailing zero cave starts after 0x1200.
	img[0x1200] = 0xc3

	patched, _, err := PatchGrCaps(img)
	if err != nil {
		t.Fatalf("PatchGrCaps with hardcoded vload + shifted vstore failed: %v", err)
	}
	site, err := InspectGrCaps(patched)
	if err != nil {
		t.Fatalf("InspectGrCaps after dynamic patch: %v", err)
	}
	if !site.Patched {
		t.Fatalf("expected site.Patched=true on re-inspection of dynamically patched binary")
	}
}
