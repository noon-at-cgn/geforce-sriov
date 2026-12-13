package booter

import (
	"archive/tar"
	"bytes"
	"compress/flate"
	"compress/gzip"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/noon-at-cgn/geforce-sriov/internal/devices"
)

// Helper: compress raw data using raw DEFLATE + 8-byte LE (CRC32, ISIZE).
func compressBindata(t *testing.T, raw []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	fw, err := flate.NewWriter(&buf, flate.DefaultCompression)
	if err != nil {
		t.Fatalf("flate.NewWriter: %v", err)
	}
	if _, err := fw.Write(raw); err != nil {
		t.Fatalf("flate write: %v", err)
	}
	if err := fw.Close(); err != nil {
		t.Fatalf("flate close: %v", err)
	}
	var trailer [8]byte
	binary.LittleEndian.PutUint32(trailer[0:4], crc32.ChecksumIEEE(raw))
	binary.LittleEndian.PutUint32(trailer[4:8], uint32(len(raw)))
	buf.Write(trailer[:])
	return buf.Bytes()
}

func formatBindataCArray(label string, raw []byte, uncompressedSize int, compressed bool, asU64 bool) string {
	var b strings.Builder
	compStr := "NO"
	compSizeLine := "// COMPRESSED SIZE (bytes): N/A\n"
	if compressed {
		compStr = "YES"
		compSizeLine = fmt.Sprintf("// COMPRESSED SIZE (bytes): %d\n", len(raw))
	}
	fmt.Fprintf(&b, "//\n")
	fmt.Fprintf(&b, "// FUNCTION: kgspGetBinArchiveTest(\"BINDATA_LABEL_%s\")\n", label)
	fmt.Fprintf(&b, "// COMPRESSION: %s\n", compStr)
	fmt.Fprintf(&b, "// DATA SIZE (bytes): %d\n", uncompressedSize)
	b.WriteString(compSizeLine)
	fmt.Fprintf(&b, "//\n")
	if !asU64 {
		fmt.Fprintf(&b, "static BINDATA_CONST NV_DECLARE_ALIGNED(NvU8, 8) test_BINDATA_LABEL_%s_data[] =\n{\n    ", label)
		for i, v := range raw {
			if i > 0 {
				if i%16 == 0 {
					b.WriteString(",\n    ")
				} else {
					b.WriteString(", ")
				}
			}
			fmt.Fprintf(&b, "0x%02x", v)
		}
		b.WriteString(",\n};\n\n")
		return b.String()
	}

	paddedLen := ((len(raw) + 7) / 8) * 8
	padded := make([]byte, paddedLen)
	copy(padded, raw)
	fmt.Fprintf(&b, "static BINDATA_CONST NV_DECLARE_ALIGNED(NvU64, 8) test_BINDATA_LABEL_%s_data[] =\n{\n    ", label)
	for i := 0; i < paddedLen; i += 8 {
		if i > 0 {
			if (i/8)%2 == 0 {
				b.WriteString(",\n    ")
			} else {
				b.WriteString(", ")
			}
		}
		w := binary.LittleEndian.Uint64(padded[i : i+8])
		fmt.Fprintf(&b, "0x%016xULL", w)
	}
	b.WriteString(",\n};\n\n")
	return b.String()
}

// Build synthetically valid BooterLoadUcode and GspRmBoot C fixtures.
func buildSyntheticBooterSources(t *testing.T, imageSize int, asU64 bool) (booterC, gspC []byte) {
	t.Helper()
	image := make([]byte, imageSize)
	for i := range image {
		image[i] = byte((i*31 + 7) & 0xff)
	}
	// Header: 9 uint32 fields matching Falcon transfer alignment rules.
	// os_code=[0, 256], os_data=[256, imageSize-256], app_count=1, app_code=[256, 256], app_data=[256, 0]
	header := make([]byte, 36)
	hdrFields := [9]uint32{
		0, 256,
		256, uint32(imageSize - 256),
		1,
		256, 256,
		256, 0,
	}
	for i, w := range hdrFields {
		binary.LittleEndian.PutUint32(header[i*4:], w)
	}
	sigs := make([]byte, 768)
	for i := range sigs {
		sigs[i] = byte((i + 1) & 0xff)
	}
	patchLoc := make([]byte, 4)
	binary.LittleEndian.PutUint32(patchLoc, 256+16)
	patchMeta := make([]byte, 12)
	binary.LittleEndian.PutUint32(patchMeta[0:4], 0)
	binary.LittleEndian.PutUint32(patchMeta[4:8], 1)
	binary.LittleEndian.PutUint32(patchMeta[8:12], 3)
	numSigs := make([]byte, 4)
	binary.LittleEndian.PutUint32(numSigs, 2)

	var bc strings.Builder
	bc.WriteString(formatBindataCArray("IMAGE_PROD", compressBindata(t, image), len(image), true, asU64))
	bc.WriteString(formatBindataCArray("HEADER_PROD", compressBindata(t, header), len(header), true, asU64))
	bc.WriteString(formatBindataCArray("SIG_PROD", sigs, len(sigs), false, asU64))
	bc.WriteString(formatBindataCArray("PATCH_LOC", patchLoc, len(patchLoc), false, asU64))
	bc.WriteString(formatBindataCArray("PATCH_META", patchMeta, len(patchMeta), false, asU64))
	bc.WriteString(formatBindataCArray("NUM_SIGS", numSigs, len(numSigs), false, asU64))

	gspImg := make([]byte, 4096)
	for i := range gspImg {
		gspImg[i] = byte((i*17 + 3) & 0xff)
	}
	gspDesc := make([]byte, 84)
	var df [21]uint32
	df[0] = 5 // version
	df[1], df[2] = 0, 256
	df[3], df[4] = 256, 256
	df[8], df[9] = 512, 256
	df[10], df[11] = 768, 256
	df[12], df[13] = 1024, 256
	df[14] = 1
	df[19] = uint32(len(gspImg))
	df[20] = 0
	for i, w := range df {
		binary.LittleEndian.PutUint32(gspDesc[i*4:], w)
	}

	var gc strings.Builder
	gc.WriteString(formatBindataCArray("UCODE_IMAGE_PROD", compressBindata(t, gspImg), len(gspImg), true, asU64))
	gc.WriteString(formatBindataCArray("UCODE_DESC_PROD", compressBindata(t, gspDesc), len(gspDesc), true, asU64))

	return []byte(bc.String()), []byte(gc.String())
}

func TestParseBindataArray_CompressedAndUncompressed(t *testing.T) {
	raw := []byte("geforce-sriov booter bindata synthetic bytes 0123456789abcdef")

	for _, asU64 := range []bool{false, true} {
		name := "NvU8"
		if asU64 {
			name = "NvU64"
		}
		t.Run(name+"/uncompressed", func(t *testing.T) {
			src := formatBindataCArray("TEST_RAW", raw, len(raw), false, asU64)
			got, err := ParseBindataArray(src, "TEST_RAW")
			if err != nil {
				t.Fatalf("ParseBindataArray failed: %v", err)
			}
			if !bytes.Equal(got, raw) {
				t.Fatalf("data mismatch: got %q, want %q", got, raw)
			}
		})
		t.Run(name+"/compressed", func(t *testing.T) {
			comp := compressBindata(t, raw)
			src := formatBindataCArray("TEST_COMP", comp, len(raw), true, asU64)
			got, err := ParseBindataArray(src, "TEST_COMP")
			if err != nil {
				t.Fatalf("ParseBindataArray failed: %v", err)
			}
			if !bytes.Equal(got, raw) {
				t.Fatalf("data mismatch: got %q, want %q", got, raw)
			}
		})
	}
}

func TestParseBindataArray_RejectsCorruptStreams(t *testing.T) {
	raw := []byte("strict CRC32 and ISIZE trailer verification test bytes")
	validComp := compressBindata(t, raw)

	t.Run("bad_crc32", func(t *testing.T) {
		bad := append([]byte(nil), validComp...)
		bad[len(bad)-8] ^= 0x01 // flip bit in CRC32
		src := formatBindataCArray("BAD_CRC", bad, len(raw), true, false)
		_, err := ParseBindataArray(src, "BAD_CRC")
		if err == nil || !strings.Contains(err.Error(), "CRC32") {
			t.Fatalf("expected CRC32 mismatch error, got %v", err)
		}
	})

	t.Run("bad_isize", func(t *testing.T) {
		bad := append([]byte(nil), validComp...)
		bad[len(bad)-4] ^= 0x01 // flip bit in ISIZE
		src := formatBindataCArray("BAD_ISIZE", bad, len(raw), true, false)
		_, err := ParseBindataArray(src, "BAD_ISIZE")
		if err == nil || !strings.Contains(err.Error(), "ISIZE") {
			t.Fatalf("expected ISIZE mismatch error, got %v", err)
		}
	})

	t.Run("truncated_trailer", func(t *testing.T) {
		bad := append([]byte(nil), validComp[:len(validComp)-2]...)
		src := formatBindataCArray("TRUNC", bad, len(raw), true, false)
		_, err := ParseBindataArray(src, "TRUNC")
		if err == nil || !strings.Contains(err.Error(), "trailer") {
			t.Fatalf("expected trailer error, got %v", err)
		}
	})

	t.Run("trailing_garbage", func(t *testing.T) {
		bad := append(append([]byte(nil), validComp...), 0x00)
		src := formatBindataCArray("EXTRA", bad, len(raw), true, false)
		_, err := ParseBindataArray(src, "EXTRA")
		if err == nil || !strings.Contains(err.Error(), "trailer") {
			t.Fatalf("expected trailer error, got %v", err)
		}
	})

	t.Run("missing_label", func(t *testing.T) {
		_, err := ParseBindataArray("static int x = 1;", "NOPE")
		if err == nil || !strings.Contains(err.Error(), "missing") {
			t.Fatalf("expected missing label error, got %v", err)
		}
	})

	t.Run("duplicate_label", func(t *testing.T) {
		one := formatBindataCArray("DUP", raw, len(raw), false, false)
		_, err := ParseBindataArray(one+one, "DUP")
		if err == nil || !strings.Contains(err.Error(), "duplicate") {
			t.Fatalf("expected duplicate label error, got %v", err)
		}
	})
}

func TestExtractFromSources_RejectsWrongSHAAndRecompiled620(t *testing.T) {
	t.Run("wrong_sha256_mismatch", func(t *testing.T) {
		booterC, gspC := buildSyntheticBooterSources(t, 56832, false)
		_, err := ExtractFromSources(booterC, gspC, FamilyAD102)
		if !errors.Is(err, ErrPinnedMismatch) {
			t.Fatalf("expected ErrPinnedMismatch, got %v", err)
		}
		for _, wantSub := range []string{PinnedSourceVersion, PinnedTarballURL, PinnedTarballSHA256} {
			if !strings.Contains(err.Error(), wantSub) {
				t.Errorf("error missing %q: %v", wantSub, err)
			}
		}
	})

	t.Run("recompiled_620_ad102_rejected", func(t *testing.T) {
		booterC, gspC := buildSyntheticBooterSources(t, recompiled620AD102ImageSize, true)
		_, err := ExtractFromSources(booterC, gspC, FamilyAD102)
		if !errors.Is(err, ErrRecompiled620Ucode) {
			t.Fatalf("expected ErrRecompiled620Ucode, got %v", err)
		}
		for _, wantSub := range []string{"620.70.04", PinnedSourceVersion, PinnedTarballURL, PinnedTarballSHA256} {
			if !strings.Contains(err.Error(), wantSub) {
				t.Errorf("error missing %q: %v", wantSub, err)
			}
		}
	})

	t.Run("recompiled_620_ga102_rejected", func(t *testing.T) {
		booterC, gspC := buildSyntheticBooterSources(t, recompiled620GA102ImageSize, true)
		_, err := ExtractFromSources(booterC, gspC, FamilyGA102)
		if !errors.Is(err, ErrRecompiled620Ucode) {
			t.Fatalf("expected ErrRecompiled620Ucode, got %v", err)
		}
		for _, wantSub := range []string{"620.70.04", PinnedSourceVersion, PinnedTarballURL, PinnedTarballSHA256} {
			if !strings.Contains(err.Error(), wantSub) {
				t.Errorf("error missing %q: %v", wantSub, err)
			}
		}
	})

	t.Run("fail_closed_writes_zero_files", func(t *testing.T) {
		srcDir := t.TempDir()
		outDir := t.TempDir()
		genDir := filepath.Join(srcDir, "src", "nvidia", "generated")
		if err := os.MkdirAll(genDir, 0o755); err != nil {
			t.Fatal(err)
		}
		booterC, gspC := buildSyntheticBooterSources(t, recompiled620AD102ImageSize, true)
		if err := os.WriteFile(filepath.Join(genDir, "g_bindata_kgspGetBinArchiveBooterLoadUcode_AD102.c"), booterC, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(genDir, "g_bindata_kgspGetBinArchiveGspRmBoot_AD102.c"), gspC, 0o644); err != nil {
			t.Fatal(err)
		}

		_, err := Extract(srcDir, outDir, FamilyAD102)
		if !errors.Is(err, ErrRecompiled620Ucode) {
			t.Fatalf("expected ErrRecompiled620Ucode, got %v", err)
		}
		entries, err := os.ReadDir(outDir)
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 0 {
			t.Fatalf("fail-closed violation: outDir has %d files after failed extract", len(entries))
		}
	})
}

func TestVerifyInstalled_SyntheticFailures(t *testing.T) {
	dir := t.TempDir()
	// Missing files
	if err := VerifyInstalled(dir, FamilyAD102); err == nil {
		t.Fatal("expected error for empty directory")
	}

	// Wrong size
	if err := os.WriteFile(filepath.Join(dir, "booter_load_ad102.bin"), []byte("short"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := VerifyInstalled(dir, FamilyAD102); !errors.Is(err, ErrPinnedMismatch) {
		t.Fatalf("expected ErrPinnedMismatch on wrong size, got %v", err)
	}

	// Exact size, wrong bytes
	zeros := make([]byte, 57672)
	if err := os.WriteFile(filepath.Join(dir, "booter_load_ad102.bin"), zeros, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := VerifyInstalled(dir, FamilyAD102); !errors.Is(err, ErrPinnedMismatch) {
		t.Fatalf("expected ErrPinnedMismatch on wrong SHA-256, got %v", err)
	}

	// Invalid family
	if err := VerifyInstalled(dir, ChipFamily("gb202")); err == nil {
		t.Fatal("expected error for unsupported chip family")
	}
}

func TestChipFamilyForGeneration(t *testing.T) {
	cases := []struct {
		gen    devices.Generation
		family ChipFamily
		ok     bool
	}{
		{devices.GenAda, FamilyAD102, true},
		{devices.GenAmpere, FamilyGA102, true},
		{devices.GenBlackwell, "", false},
	}
	for _, tc := range cases {
		got, ok := ChipFamilyForGeneration(tc.gen)
		if got != tc.family || ok != tc.ok {
			t.Errorf("ChipFamilyForGeneration(%v) = (%q, %v), want (%q, %v)", tc.gen, got, ok, tc.family, tc.ok)
		}
	}
}

func TestARIPLMSlotsAndConstants(t *testing.T) {
	slots := ARIPLMSlots()
	if len(slots) != 3 {
		t.Fatalf("expected 3 ARI PLM slots, got %d", len(slots))
	}
	want := []struct {
		off uint32
		val uint32
	}{
		{0x001FA7CC, 0xfffff0ff},
		{0x00088FEC, 0xffffffff},
		{0x00088FE8, 0xffffffff},
	}
	for i, w := range want {
		if slots[i].Offset != w.off || slots[i].Value != w.val {
			t.Errorf("slot[%d] = {0x%08x, 0x%08x}, want {0x%08x, 0x%08x}", i, slots[i].Offset, slots[i].Value, w.off, w.val)
		}
		if slots[i].Offset == 0x00088FE0 {
			t.Error("slot table must omit 0x00088FE0 (absent on Ampere)")
		}
	}

	// Mutating returned slice must not mutate subsequent calls.
	slots[0].Offset = 0xdeadbeef
	if ARIPLMSlots()[0].Offset != 0x001FA7CC {
		t.Fatal("ARIPLMSlots did not return a defensive copy")
	}

	// Verify Host L0 constants match hardware spec.
	if RegHideLatch != 0x0008871C || ValEnableARI != 0x00d00010 {
		t.Fatalf("unexpected hide latch constants: 0x%08x = 0x%08x", RegHideLatch, ValEnableARI)
	}
	if RegVFBAR1Size != 0x00088CE0 || VFBAR1Base != 0x02100000 {
		t.Fatalf("unexpected VF BAR1 constants: 0x%08x base 0x%08x", RegVFBAR1Size, VFBAR1Base)
	}
	if PLMSriovARI != 0x00088FEC || PLMVFBAR1 != 0x00088FE8 || PLMOpen != 0xffffffff {
		t.Fatalf("unexpected PLM constants")
	}
	if CfgMSIXHideReg != 0x41C || CfgMSIXHideMask != 0x20000000 {
		t.Fatalf("unexpected MSI-X hide constants")
	}
	if !PLMsOpen(0xffffffff, 0xffffffff) {
		t.Error("PLMsOpen(0xffffffff, 0xffffffff) = false, want true")
	}
	if PLMsOpen(0xffffffcf, 0xffffffff) || PLMsOpen(0xffffffff, 0xffffffcf) {
		t.Error("PLMsOpen should be false when either PLM is cold-locked")
	}
}

func TestVFBAR1RegValue(t *testing.T) {
	valid := []struct {
		sizeMiB uint64
		want    uint32
	}{
		{64, 0x02100000},
		{128, 0x02100001},
		{256, 0x02100002},
		{512, 0x02100003},
		{1024, 0x02100004},
		{2048, 0x02100005},
		{4096, 0x02100006},
		{8192, 0x02100007},
		{16384, 0x02100008},
		{32768, 0x02100009},
	}
	for _, tc := range valid {
		got, err := VFBAR1RegValue(tc.sizeMiB)
		if err != nil {
			t.Errorf("VFBAR1RegValue(%d) unexpected error: %v", tc.sizeMiB, err)
			continue
		}
		if got != tc.want {
			t.Errorf("VFBAR1RegValue(%d) = 0x%08x, want 0x%08x", tc.sizeMiB, got, tc.want)
		}
		roundTrip, err := VFBAR1SizeMiB(got)
		if err != nil || roundTrip != tc.sizeMiB {
			t.Errorf("VFBAR1SizeMiB(0x%08x) = (%d, %v), want (%d, nil)", got, roundTrip, err, tc.sizeMiB)
		}
	}

	invalid := []uint64{0, 1, 32, 63, 65, 96, 100, 192, 300, 3072, 4095, 4097, 65536, 131072}
	for _, sz := range invalid {
		if v, err := VFBAR1RegValue(sz); err == nil {
			t.Errorf("VFBAR1RegValue(%d) = 0x%08x, want error", sz, v)
		}
	}
	if _, err := VFBAR1SizeMiB(0x0210000a); err == nil {
		t.Error("VFBAR1SizeMiB(0x0210000a) expected range error")
	}
	if _, err := VFBAR1SizeMiB(0x00000002); err == nil {
		t.Error("VFBAR1SizeMiB(0x00000002) expected base mismatch error")
	}
}

// ---- Real MIT/GPL source integration tests (skipped cleanly in CI when local sources are absent) ----

func findLocalMITSourceDirs() []string {
	raw := strings.TrimSpace(os.Getenv("GEFORCE_SRIOV_OGKM_SRC_DIR"))
	if raw == "" {
		return nil
	}
	var found []string
	for _, dir := range filepath.SplitList(raw) {
		if dir == "" {
			continue
		}
		probe := filepath.Join(dir, "src", "nvidia", "generated", "g_bindata_kgspGetBinArchiveBooterLoadUcode_AD102.c")
		if _, err := os.Stat(probe); err == nil {
			found = append(found, dir)
		}
	}
	return found
}

func TestRealMITSources_DirExtractionAndPinnedSHA256(t *testing.T) {
	dirs := findLocalMITSourceDirs()
	if len(dirs) == 0 {
		t.Skip("set GEFORCE_SRIOV_OGKM_SRC_DIR to run integration test against local MIT/GPL open-gpu-kernel-modules source trees")
	}

	for _, srcDir := range dirs {
		for _, fam := range AllFamilies {
			t.Run(filepath.Base(srcDir)+"/"+string(fam), func(t *testing.T) {
				outDir := t.TempDir()
				assets, err := Extract(srcDir, outDir, fam)
				if err != nil {
					t.Fatalf("Extract(%q, %s) failed: %v", srcDir, fam, err)
				}
				if len(assets) != 3 {
					t.Fatalf("expected 3 assets, got %d", len(assets))
				}
				if err := VerifyInstalled(outDir, fam); err != nil {
					t.Fatalf("VerifyInstalled(%q, %s) failed: %v", outDir, fam, err)
				}

				// Confirm BTL1 header magic and version in extracted booter_load_<fam>.bin.
				booterPath := filepath.Join(outDir, "booter_load_"+string(fam)+".bin")
				raw, err := os.ReadFile(booterPath)
				if err != nil {
					t.Fatal(err)
				}
				if gotMagic := binary.LittleEndian.Uint32(raw[0:4]); gotMagic != BooterMagic {
					t.Fatalf("magic = 0x%08x, want 0x%08x", gotMagic, BooterMagic)
				}
				if gotVer := binary.LittleEndian.Uint32(raw[4:8]); gotVer != BooterBundleVersion {
					t.Fatalf("version = %d, want %d", gotVer, BooterBundleVersion)
				}

				// Corrupt 1 byte and verify VerifyInstalled catches it immediately.
				raw[len(raw)-1] ^= 0xff
				if err := os.WriteFile(booterPath, raw, 0o644); err != nil {
					t.Fatal(err)
				}
				if err := VerifyInstalled(outDir, fam); !errors.Is(err, ErrPinnedMismatch) {
					t.Fatalf("expected ErrPinnedMismatch after 1-byte corruption, got %v", err)
				}
			})
		}
	}
}

func TestRealMITSource_TarGZArchive(t *testing.T) {
	tgzPath := strings.TrimSpace(os.Getenv("GEFORCE_SRIOV_OGKM_SRC_TARGZ"))
	if tgzPath == "" {
		if root := strings.TrimSpace(os.Getenv("GEFORCE_SRIOV_OGKM_SRC_DIR")); root != "" {
			matches, _ := filepath.Glob(filepath.Join(filepath.SplitList(root)[0], "*.tar.gz"))
			if len(matches) > 0 {
				tgzPath = matches[0]
			}
		}
	}
	if tgzPath == "" {
		t.Skip("set GEFORCE_SRIOV_OGKM_SRC_TARGZ (or place a .tar.gz in GEFORCE_SRIOV_OGKM_SRC_DIR) to run archive extraction test")
	}
	if _, err := os.Stat(tgzPath); err != nil {
		t.Skipf("local tar.gz archive %s not present", tgzPath)
	}
	for _, fam := range AllFamilies {
		t.Run(string(fam), func(t *testing.T) {
			outDir := t.TempDir()
			assets, err := Extract(tgzPath, outDir, fam)
			if err != nil {
				t.Fatalf("Extract(%q, %s) failed: %v", tgzPath, fam, err)
			}
			if len(assets) != 3 {
				t.Fatalf("expected 3 assets, got %d", len(assets))
			}
			if err := VerifyInstalled(outDir, fam); err != nil {
				t.Fatalf("VerifyInstalled failed: %v", err)
			}
		})
	}
}

func TestRealMITSource_TarXZArchive(t *testing.T) {
	dirs := findLocalMITSourceDirs()
	if len(dirs) == 0 {
		t.Skip("no local MIT/GPL open-gpu-kernel-modules source tree present")
	}
	xzBin, err := exec.LookPath("xz")
	if err != nil {
		t.Skip("xz binary not available in PATH")
	}

	// Pack the 4 real bindata C files into a temporary .tar.xz (in t.TempDir(), never in git!)
	// mirroring NVIDIA-kernel-module-source-610.43.03.tar.xz layout.
	tmp := t.TempDir()
	tarPath := filepath.Join(tmp, "NVIDIA-kernel-module-source-test.tar")
	tf, err := os.Create(tarPath)
	if err != nil {
		t.Fatal(err)
	}
	tw := tar.NewWriter(tf)
	srcDir := dirs[0]
	for _, fam := range AllFamilies {
		bRel, gRel, err := SourceFilenames(fam)
		if err != nil {
			t.Fatal(err)
		}
		for _, rel := range []string{bRel, gRel} {
			data, err := os.ReadFile(filepath.Join(srcDir, filepath.FromSlash(rel)))
			if err != nil {
				t.Fatal(err)
			}
			hdr := &tar.Header{
				Name: "NVIDIA-kernel-module-source-610.43.03/" + rel,
				Mode: 0o644,
				Size: int64(len(data)),
			}
			if err := tw.WriteHeader(hdr); err != nil {
				t.Fatal(err)
			}
			if _, err := tw.Write(data); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := tf.Close(); err != nil {
		t.Fatal(err)
	}

	if out, err := exec.Command(xzBin, "-1", tarPath).CombinedOutput(); err != nil {
		t.Fatalf("xz compress failed: %v (%s)", err, string(out))
	}
	txzPath := tarPath + ".xz"

	for _, fam := range AllFamilies {
		t.Run(string(fam), func(t *testing.T) {
			outDir := t.TempDir()
			assets, err := Extract(txzPath, outDir, fam)
			if err != nil {
				t.Fatalf("Extract(%q, %s) failed: %v", txzPath, fam, err)
			}
			if len(assets) != 3 {
				t.Fatalf("expected 3 assets, got %d", len(assets))
			}
			if err := VerifyInstalled(outDir, fam); err != nil {
				t.Fatalf("VerifyInstalled failed: %v", err)
			}
		})
	}
}

func TestReal620RecompiledSource_Rejected(t *testing.T) {
	candidates := []string{
		"/tmp/open620-gsp-build",
	}
	var src620 string
	for _, dir := range candidates {
		probe := filepath.Join(dir, "src", "nvidia", "generated", "g_bindata_kgspGetBinArchiveBooterLoadUcode_AD102.c")
		if _, err := os.Stat(probe); err == nil {
			src620 = dir
			break
		}
	}
	if src620 == "" {
		t.Skip("no local 620.70.04/620.70.06 open-gpu-kernel-modules source tree present")
	}

	for _, fam := range AllFamilies {
		t.Run(string(fam), func(t *testing.T) {
			outDir := t.TempDir()
			_, err := Extract(src620, outDir, fam)
			if !errors.Is(err, ErrRecompiled620Ucode) {
				t.Fatalf("expected ErrRecompiled620Ucode for real 620 source (%s), got: %v", fam, err)
			}
			for _, wantSub := range []string{"620.70.04", PinnedSourceVersion, PinnedTarballURL, PinnedTarballSHA256} {
				if !strings.Contains(err.Error(), wantSub) {
					t.Errorf("error missing %q: %v", wantSub, err)
				}
			}
			entries, err := os.ReadDir(outDir)
			if err != nil {
				t.Fatal(err)
			}
			if len(entries) != 0 {
				t.Fatalf("fail-closed violation: outDir has %d files after 620 rejection", len(entries))
			}
		})
	}
}

func TestArchiveErrors(t *testing.T) {
	// Unsupported extension
	tmp := t.TempDir()
	badZip := filepath.Join(tmp, "source.zip")
	if err := os.WriteFile(badZip, []byte("not-a-tar"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := ExtractFromArchive(badZip, t.TempDir(), FamilyAD102); err == nil {
		t.Fatal("expected error for unsupported archive extension")
	}

	// Empty .tar.gz missing bindata files
	emptyTgz := filepath.Join(tmp, "empty.tar.gz")
	f, err := os.Create(emptyTgz)
	if err != nil {
		t.Fatal(err)
	}
	gz := gzip.NewWriter(f)
	tw := tar.NewWriter(gz)
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := ExtractFromArchive(emptyTgz, t.TempDir(), FamilyAD102); err == nil || !strings.Contains(err.Error(), "missing required bindata") {
		t.Fatalf("expected missing bindata error, got %v", err)
	}
}
