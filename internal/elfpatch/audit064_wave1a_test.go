// SPDX-License-Identifier: MIT

package elfpatch

import (
	"bytes"
	"debug/elf"
	"strings"
	"testing"
)

// TestAudit064Wave1A_BaselineRelocOverlap verifies P1-6: baseline rows
// (module-gate, vf-count, ada-placement, ada-slot, type-table-accept, config-accept)
// must fail closed when a live .rela.text relocation overlaps their edit bytes.
func TestAudit064Wave1A_BaselineRelocOverlap(t *testing.T) {
	b := newRelBuilder()
	siteOff := b.emitConfigAccept()
	sym := b.addUndef("bogus_reloc_sym")
	// Place an R_X86_64_PC32 relocation directly on the config-accept edit byte.
	b.addRelaText(uint64(siteOff), elf.R_X86_64_PC32, sym, -4)
	img := b.build()

	if _, err := InspectRow(img, "config-accept"); err == nil || !strings.Contains(err.Error(), "reloc") {
		t.Fatalf("InspectRow(config-accept) with overlapping reloc = %v, want relocation error", err)
	}

	b2 := newRelBuilder()
	gateOff := b2.emitModuleGate(false)
	sym2 := b2.addUndef("bogus_gate_reloc")
	b2.addRelaText(uint64(gateOff), elf.R_X86_64_PC32, sym2, -4)
	img2 := b2.build()

	if _, err := InspectRow(img2, "module-gate"); err == nil || !strings.Contains(err.Error(), "reloc") {
		t.Fatalf("InspectRow(module-gate) with overlapping reloc = %v, want relocation error", err)
	}
}

// TestAudit064Wave1A_MakeWindowSiteLiveOldBytes verifies P2-9: makeWindowSite
// captures live .text bytes for OldBytes rather than template 0x00 wildcards.
func TestAudit064Wave1A_MakeWindowSiteLiveOldBytes(t *testing.T) {
	w := rowWindow{
		code: []byte{0x90, 0x0f, 0x84, 0x00, 0x00, 0x00, 0x00, 0xc3},
		mask: []byte{0xff, 0xff, 0xff, 0x00, 0x00, 0x00, 0x00, 0xff},
	}
	edit := rowEdit{
		offset:  1,
		patched: []byte{0x90, 0x90, 0x90, 0x90, 0x90, 0x90},
	}
	live := []byte{0x90, 0x0f, 0x84, 0x12, 0x34, 0x56, 0x78, 0xc3}
	obj := &relocObj{
		textOff: 0x40,
		text:    live,
	}
	site := makeWindowSite("test-wildcard", obj, w, edit, windowMatch{textOffset: 0, state: 0})
	want := []byte{0x0f, 0x84, 0x12, 0x34, 0x56, 0x78}
	if !bytes.Equal(site.OldBytes, want) {
		t.Fatalf("makeWindowSite OldBytes = %x, want live bytes %x", site.OldBytes, want)
	}
}

// TestAudit064Wave1A_MIGVfGiFallbackPreservesRDI verifies P2-9: mig-vf-gi-fallback
// loads pGpu into %rdi and pKernelMIGManager from (%rdi) into %rsi so %rdi is
// valid across call kmigmgrGetGPUInstanceInfo(pGpu, pKernelMIGManager, swizzId, &pGI).
func TestAudit064Wave1A_MIGVfGiFallbackPreservesRDI(t *testing.T) {
	stock620 := buildFullSyntheticV060(620)
	site, err := InspectRow(stock620, "mig-vf-gi-fallback")
	if err != nil {
		t.Fatalf("InspectRow(mig-vf-gi-fallback): %v", err)
	}
	if len(site.NewBytes) != migVfGiTailWidth {
		t.Fatalf("mig-vf-gi-fallback NewBytes len = %d, want %d", len(site.NewBytes), migVfGiTailWidth)
	}
	// +0x25: mov 0xe8(%rsi), %rdi -> 48 8b be e8 00 00 00
	wantLoadGpu := []byte{0x48, 0x8b, 0xbe, 0xe8, 0x00, 0x00, 0x00}
	if got := site.NewBytes[0x25:0x2c]; !bytes.Equal(got, wantLoadGpu) {
		t.Fatalf("tail+0x25 = %x, want mov 0xe8(%%rsi),%%rdi (%x)", got, wantLoadGpu)
	}
	// +0x2c: mov <kmigmgrOff>(%rdi), %rsi -> 48 8b b7 <disp32>
	wantLoadMgrPrefix := []byte{0x48, 0x8b, 0xb7}
	if got := site.NewBytes[0x2c:0x2f]; !bytes.Equal(got, wantLoadMgrPrefix) {
		t.Fatalf("tail+0x2c = %x, want mov disp32(%%rdi),%%rsi prefix (%x)", got, wantLoadMgrPrefix)
	}
}

// TestAudit064Wave1A_GrCapsDynamicVectorOffsets verifies P2-8: vectorized
// libnvidia-vgpu.so builds with shifted struct offsets match dynamically,
// patch cleanly, and inspect idempotently.
func TestAudit064Wave1A_GrCapsDynamicVectorOffsets(t *testing.T) {
	shifted := grCapsVecShape{load: 0xd84, store: 0x10420}
	vload, vstore, vclear := vecShapeBytes(shifted)

	img := buildGrCapsImage("none", 0x2800)
	copy(img[0x1200:], vload[:])
	copy(img[0x1230:], vstore[:])

	site, err := InspectGrCaps(img)
	if err != nil {
		t.Fatalf("InspectGrCaps(shifted vector): %v", err)
	}
	if site.Patched || site.FileOffset != 0x1230 || site.Width != 7 {
		t.Fatalf("InspectGrCaps(shifted vector) = %+v, want patched=false off=0x1230 width=7", site)
	}

	patched, sha1, err := PatchGrCaps(img)
	if err != nil || len(sha1) != 64 {
		t.Fatalf("PatchGrCaps(shifted vector): sha=%q err=%v", sha1, err)
	}
	if !bytes.Contains(patched, vclear[:]) {
		t.Fatalf("patched shifted vector image missing andb $0xfb,0x10421(%%rdi) (%x)", vclear)
	}

	siteAfter, err := InspectGrCaps(patched)
	if err != nil || !siteAfter.Patched || siteAfter.FileOffset != 0x1230 {
		t.Fatalf("InspectGrCaps(patched shifted vector) = %+v, err=%v", siteAfter, err)
	}
	patched2, sha2, err := PatchGrCaps(patched)
	if err != nil || sha2 != sha1 || !bytes.Equal(patched2, patched) {
		t.Fatalf("idempotent PatchGrCaps(shifted vector) failed: err=%v", err)
	}
}
