package booter

import (
	"bytes"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// buildSyntheticGspELF constructs a minimal valid 64-bit little-endian ELF file
// containing the requested sections (name -> bytes).
func buildSyntheticGspELF(t *testing.T, sections map[string][]byte) []byte {
	t.Helper()

	type secSpec struct {
		name    string
		nameOff uint32
		data    []byte
		fileOff uint64
	}

	var shstr bytes.Buffer
	shstr.WriteByte(0) // index 0 = ""
	var specs []secSpec
	for name, data := range sections {
		off := uint32(shstr.Len())
		shstr.WriteString(name)
		shstr.WriteByte(0)
		specs = append(specs, secSpec{name: name, nameOff: off, data: data})
	}
	shstrNameOff := uint32(shstr.Len())
	shstr.WriteString(".shstrtab")
	shstr.WriteByte(0)

	// Layout: ELF64 header (64 B) | section bodies | .shstrtab | section headers (64 B each).
	var buf bytes.Buffer
	buf.Write(make([]byte, 64)) // placeholder ELF header

	for i := range specs {
		specs[i].fileOff = uint64(buf.Len())
		buf.Write(specs[i].data)
	}
	shstrOff := uint64(buf.Len())
	shstrBytes := shstr.Bytes()
	buf.Write(shstrBytes)

	// Pad to 8-byte alignment for section headers.
	for buf.Len()%8 != 0 {
		buf.WriteByte(0)
	}
	shoff := uint64(buf.Len())
	shnum := uint16(1 + len(specs) + 1) // NULL + specs + .shstrtab
	shstrndx := shnum - 1

	writeShdr := func(nameOff uint32, shType uint32, fileOff, size uint64) {
		var sh [64]byte
		binary.LittleEndian.PutUint32(sh[0:4], nameOff)
		binary.LittleEndian.PutUint32(sh[4:8], shType)
		binary.LittleEndian.PutUint64(sh[24:32], fileOff)
		binary.LittleEndian.PutUint64(sh[32:40], size)
		binary.LittleEndian.PutUint64(sh[48:56], 1)
		buf.Write(sh[:])
	}

	// [0] SHT_NULL
	writeShdr(0, 0, 0, 0)
	// [1..N] SHT_PROGBITS (1)
	for _, s := range specs {
		writeShdr(s.nameOff, 1, s.fileOff, uint64(len(s.data)))
	}
	// [N+1] .shstrtab SHT_STRTAB (3)
	writeShdr(shstrNameOff, 3, shstrOff, uint64(len(shstrBytes)))

	raw := buf.Bytes()
	// Populate ELF64 header.
	copy(raw[0:4], []byte{0x7f, 'E', 'L', 'F'})
	raw[4] = 2                                      // ELFCLASS64
	raw[5] = 1                                      // ELFDATA2LSB
	raw[6] = 1                                      // EV_CURRENT
	binary.LittleEndian.PutUint16(raw[16:18], 1)    // ET_REL
	binary.LittleEndian.PutUint16(raw[18:20], 0xf3) // EM_RISCV
	binary.LittleEndian.PutUint32(raw[20:24], 1)    // EV_CURRENT
	binary.LittleEndian.PutUint64(raw[40:48], shoff)
	binary.LittleEndian.PutUint16(raw[52:54], 64) // ehsize
	binary.LittleEndian.PutUint16(raw[58:60], 64) // shentsize
	binary.LittleEndian.PutUint16(raw[60:62], shnum)
	binary.LittleEndian.PutUint16(raw[62:64], shstrndx)

	return raw
}

func TestValidateGspImage(t *testing.T) {
	tmp := t.TempDir()

	validBoth := buildSyntheticGspELF(t, map[string][]byte{
		".fwimage":           bytes.Repeat([]byte{0xaa}, 8192),
		".fwsignature_ad10x": bytes.Repeat([]byte{0x11}, 4096),
		".fwsignature_ga10x": bytes.Repeat([]byte{0x22}, 4096),
	})
	bothPath := filepath.Join(tmp, "gsp_both.bin")
	if err := os.WriteFile(bothPath, validBoth, 0o644); err != nil {
		t.Fatal(err)
	}

	info, err := ValidateGspImage(bothPath, FamilyAD102)
	if err != nil {
		t.Fatalf("ValidateGspImage(AD102) failed: %v", err)
	}
	if !info.HasAD10x || !info.HasGA10x || info.FWImageSize != 8192 || info.Pinned {
		t.Fatalf("unexpected GspImageInfo: %+v", info)
	}
	if _, err := ValidateGspImage(bothPath, FamilyGA102); err != nil {
		t.Fatalf("ValidateGspImage(GA102) failed: %v", err)
	}

	// Missing .fwsignature_ad10x must fail for AD102 but pass for GA102.
	gaOnly := buildSyntheticGspELF(t, map[string][]byte{
		".fwimage":           bytes.Repeat([]byte{0xbb}, 4096),
		".fwsignature_ga10x": bytes.Repeat([]byte{0x22}, 4096),
	})
	gaOnlyPath := filepath.Join(tmp, "gsp_ga_only.bin")
	if err := os.WriteFile(gaOnlyPath, gaOnly, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := ValidateGspImage(gaOnlyPath, FamilyAD102); err == nil {
		t.Fatal("expected AD102 validation to fail when .fwsignature_ad10x is absent")
	}
	if _, err := ValidateGspImage(gaOnlyPath, FamilyGA102); err != nil {
		t.Fatalf("expected GA102 validation to succeed, got: %v", err)
	}

	// Wrong signature section size (!= 4096) must fail.
	badSig := buildSyntheticGspELF(t, map[string][]byte{
		".fwimage":           bytes.Repeat([]byte{0xcc}, 4096),
		".fwsignature_ad10x": bytes.Repeat([]byte{0x11}, 2048),
	})
	badSigPath := filepath.Join(tmp, "gsp_bad_sig.bin")
	if err := os.WriteFile(badSigPath, badSig, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := ValidateGspImage(badSigPath, FamilyAD102); err == nil {
		t.Fatal("expected validation failure for 2048 B .fwsignature_ad10x")
	}

	// Non-ELF garbage must fail.
	junkPath := filepath.Join(tmp, "junk.bin")
	if err := os.WriteFile(junkPath, bytes.Repeat([]byte("not-elf"), 32), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := ValidateGspImage(junkPath, FamilyAD102); err == nil {
		t.Fatal("expected validation failure for non-ELF file")
	}
}

func TestEnsureGspImageFrom_SelectionAndStaging(t *testing.T) {
	root := t.TempDir()
	nvDir := filepath.Join(root, "lib", "firmware", "nvidia")
	fwDir := filepath.Join(root, "lib", "firmware", "geforce-sriov", "booter")

	// Create 580.159.03 (older) and 620.70.04 (newer) valid ELF64 images plus a corrupt 999.0.0.
	img580 := buildSyntheticGspELF(t, map[string][]byte{
		".fwimage":           bytes.Repeat([]byte{0x58}, 4096),
		".fwsignature_ad10x": bytes.Repeat([]byte{0x11}, 4096),
		".fwsignature_ga10x": bytes.Repeat([]byte{0x22}, 4096),
	})
	img620 := buildSyntheticGspELF(t, map[string][]byte{
		".fwimage":           bytes.Repeat([]byte{0x62}, 8192),
		".fwsignature_ad10x": bytes.Repeat([]byte{0x33}, 4096),
		".fwsignature_ga10x": bytes.Repeat([]byte{0x44}, 4096),
	})

	for ver, data := range map[string][]byte{
		"580.159.03": img580,
		"620.70.04":  img620,
		"999.00.00":  []byte("corrupt-not-elf-file-should-be-skipped-cleanly-0000000000000000000000000"),
	} {
		dir := filepath.Join(nvDir, ver)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, PinnedGspGa10xName), data, 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// Without preferred version: skips corrupt 999.00.00 and selects newest valid (620.70.04).
	info, err := EnsureGspImageFrom(fwDir, nvDir, "", FamilyAD102)
	if err != nil {
		t.Fatalf("EnsureGspImageFrom failed: %v", err)
	}
	if !info.Staged || info.FWImageSize != 8192 || filepath.Base(filepath.Dir(info.Source)) != "620.70.04" {
		t.Fatalf("expected staged 620.70.04 (8192 B), got %+v", info)
	}
	fi, err := os.Stat(filepath.Join(fwDir, PinnedGspGa10xName))
	if err != nil || fi.Mode().Perm() != 0o644 {
		t.Fatalf("expected 0644 staged file, stat=(%v, %v)", fi, err)
	}

	// Second call is idempotent (Staged=false).
	info2, err := EnsureGspImageFrom(fwDir, nvDir, "580.159.03", FamilyAD102)
	if err != nil {
		t.Fatalf("second EnsureGspImageFrom failed: %v", err)
	}
	if info2.Staged || info2.SHA256 != info.SHA256 {
		t.Fatalf("expected idempotent reuse of staged file, got %+v", info2)
	}

	// Fresh fwDir with preferred version 580.159.03 selects 580.159.03 first.
	fwDirPref := filepath.Join(root, "fw-pref")
	infoPref, err := EnsureGspImageFrom(fwDirPref, nvDir, "580.159.03", FamilyGA102)
	if err != nil {
		t.Fatalf("EnsureGspImageFrom(preferred=580.159.03) failed: %v", err)
	}
	if !infoPref.Staged || infoPref.FWImageSize != 4096 || filepath.Base(filepath.Dir(infoPref.Source)) != "580.159.03" {
		t.Fatalf("expected preferred 580.159.03 (4096 B), got %+v", infoPref)
	}

	// Empty nvidia firmware dir returns ErrGspImageNotFound.
	_, err = EnsureGspImageFrom(filepath.Join(root, "fw-empty"), filepath.Join(root, "nonexistent"), "", FamilyAD102)
	if !errors.Is(err, ErrGspImageNotFound) {
		t.Fatalf("expected ErrGspImageNotFound, got %v", err)
	}
}
