// SPDX-License-Identifier: MIT

package elfpatch

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Exact 117-byte compose head from stock libnvidia-vgpu.so.620.70.04
// (0xa8cd0..0xa8d44, ending at the 0xe8 call opcode).
var grCapsOriginSig620 = []byte{
	0x55, 0xb9, 0x17, 0x00, 0x00, 0x00, 0xbe, 0x17, 0x00, 0x00, 0x00, 0x48,
	0x8d, 0x97, 0x92, 0x0d, 0x00, 0x00, 0x48, 0x89, 0xe5, 0x41, 0x57, 0x41,
	0x56, 0x41, 0x55, 0x41, 0x54, 0x53, 0x48, 0x89, 0xfb, 0x48, 0x81, 0xc7,
	0xa4, 0x0c, 0x01, 0x00, 0x48, 0x81, 0xec, 0xa8, 0x01, 0x00, 0x00, 0x64,
	0x48, 0x8b, 0x04, 0x25, 0x28, 0x00, 0x00, 0x00, 0x48, 0x89, 0x45, 0xc8,
	0x8b, 0x87, 0x1c, 0x01, 0xff, 0xff, 0xc7, 0x87, 0x24, 0x8c, 0x02, 0x00,
	0x00, 0x00, 0x00, 0x00, 0x89, 0x87, 0x30, 0x8c, 0x02, 0x00, 0x89, 0x87,
	0x34, 0x8c, 0x02, 0x00, 0x48, 0x8b, 0x87, 0x24, 0x01, 0xff, 0xff, 0x48,
	0x89, 0x87, 0x28, 0x8c, 0x02, 0x00, 0x48, 0x8b, 0x87, 0x14, 0x01, 0xff,
	0xff, 0x48, 0x89, 0x87, 0x44, 0x8c, 0x02, 0x00, 0xe8,
}

func buildGrCapsOriginWithSig(sig []byte, rxFilesz uint64) []byte {
	img := buildGrCapsImage("none", rxFilesz)
	copy(img[grCapsTestSigAt:], sig)
	rel := uint32(grCapsTestHelper - (grCapsTestSigAt + len(sig) + 4))
	binary.LittleEndian.PutUint32(img[grCapsTestSigAt+len(sig):], rel)
	return img
}

func TestGrCapsOriginMaskedR620AndRefusals(t *testing.T) {
	if len(grCapsOriginSig) != len(grCapsOriginMask) || len(grCapsOriginSig620) != len(grCapsOriginSig) {
		t.Fatalf("signature/mask length mismatch: sig=%d mask=%d sig620=%d",
			len(grCapsOriginSig), len(grCapsOriginMask), len(grCapsOriginSig620))
	}

	// Build a future point-release variant with shifted stack frame (0x1e0) and shifted displacements.
	sigFuture := append([]byte(nil), grCapsOriginSig620...)
	binary.LittleEndian.PutUint32(sigFuture[43:47], 0x1e0)
	binary.LittleEndian.PutUint32(sigFuture[36:40], 0x11400)

	cases := []struct {
		name string
		sig  []byte
	}{
		{"r620", grCapsOriginSig620},
		{"future-frame-and-disp", sigFuture},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			orig := buildGrCapsOriginWithSig(tc.sig, 0x2800)
			origSum := sha256.Sum256(orig)

			site, err := InspectGrCaps(orig)
			if err != nil || site.Patched || site.Width != 5 || site.FileOffset != uint64(grCapsTestSigAt+len(tc.sig)-1) {
				t.Fatalf("%s inspect: site=%+v err=%v", tc.name, site, err)
			}

			internal, err := locateGrCapsInternal(orig)
			if err != nil {
				t.Fatalf("%s locateGrCapsInternal: %v", tc.name, err)
			}

			patched, shaHex, err := PatchGrCaps(orig)
			if err != nil || len(shaHex) != 64 {
				t.Fatalf("%s patch: sha=%q err=%v", tc.name, shaHex, err)
			}

			// Verify ONLY site (5B), trampoline at 0x3800 (12B), and p_filesz/p_memsz changed.
			for i := range orig {
				if orig[i] == patched[i] {
					continue
				}
				inSite := uint64(i) >= site.FileOffset && uint64(i) < site.FileOffset+5
				inCave := uint64(i) >= internal.cave && uint64(i) < internal.cave+grCapsCallTrampLen
				inPhdr := uint64(i) >= internal.phdr+0x20 && uint64(i) < internal.phdr+0x30
				if !inSite && !inCave && !inPhdr {
					t.Fatalf("%s modified unexpected byte at 0x%x", tc.name, i)
				}
			}

			// Verify trampoline instructions: push rdi; call grCapsTestHelper; pop rdi; andb $0xfb,1(%rdi); ret.
			tramp := patched[internal.cave : internal.cave+grCapsCallTrampLen]
			if tramp[0] != 0x57 || tramp[1] != 0xe8 || !bytes.Equal(tramp[6:12], grCapsTrampTail) {
				t.Fatalf("%s malformed trampoline: %x", tc.name, tramp)
			}
			trampRel := int32(binary.LittleEndian.Uint32(tramp[2:6]))
			trampTarget := uint64(int64(internal.cave) + 6 + int64(trampRel))
			if trampTarget != grCapsTestHelper {
				t.Fatalf("%s trampoline call target = 0x%x, want 0x%x", tc.name, trampTarget, grCapsTestHelper)
			}

			// Idempotent inspect + patch.
			siteAfter, err := InspectGrCaps(patched)
			if err != nil || !siteAfter.Patched || siteAfter.FileOffset != site.FileOffset {
				t.Fatalf("%s re-inspect: site=%+v err=%v", tc.name, siteAfter, err)
			}
			patched2, sha2, err := PatchGrCaps(patched)
			if err != nil || sha2 != shaHex || !bytes.Equal(patched2, patched) {
				t.Fatalf("%s idempotent patch failed: err=%v", tc.name, err)
			}

			// Byte-exact revert restores stock digest.
			reverted := append([]byte(nil), patched...)
			copy(reverted[site.FileOffset:site.FileOffset+5], orig[site.FileOffset:site.FileOffset+5])
			copy(reverted[internal.cave:internal.cave+grCapsCallTrampLen], orig[internal.cave:internal.cave+grCapsCallTrampLen])
			copy(reverted[internal.phdr+0x20:internal.phdr+0x30], orig[internal.phdr+0x20:internal.phdr+0x30])
			if revSum := sha256.Sum256(reverted); revSum != origSum {
				t.Fatalf("%s revert mismatch: got %x, want %x", tc.name, revSum, origSum)
			}
		})
	}

	// Refusal 1: mutated srcSize immediate (0x17 -> 0x18).
	badSrcSize := append([]byte(nil), grCapsOriginSig620...)
	badSrcSize[2] = 0x18
	if _, err := InspectGrCaps(buildGrCapsOriginWithSig(badSrcSize, 0x2800)); err == nil || !strings.Contains(err.Error(), "sig-absent:origin") {
		t.Fatalf("expected sig-absent on mutated mov ecx,0x17, got %v", err)
	}

	// Refusal 2: mutated dstSize immediate (0x17 -> 0x18).
	badDstSize := append([]byte(nil), grCapsOriginSig620...)
	badDstSize[7] = 0x18
	if _, err := InspectGrCaps(buildGrCapsOriginWithSig(badDstSize, 0x2800)); err == nil || !strings.Contains(err.Error(), "sig-absent:origin") {
		t.Fatalf("expected sig-absent on mutated mov esi,0x17, got %v", err)
	}

	// Refusal 3: mutated trailing 0xe8 call opcode.
	badCall := append([]byte(nil), grCapsOriginSig620...)
	badCall[len(badCall)-1] = 0xe9
	if _, err := InspectGrCaps(buildGrCapsOriginWithSig(badCall, 0x2800)); err == nil || !strings.Contains(err.Error(), "sig-absent:origin") {
		t.Fatalf("expected sig-absent on mutated call opcode, got %v", err)
	}

	// Refusal 4: duplicate R580 + R620 heads in same image must fail as ambiguous.
	dupMixed := buildGrCapsOriginWithSig(grCapsOriginSig, 0x2800)
	copy(dupMixed[0x1300:], grCapsOriginSig620)
	if _, err := InspectGrCaps(dupMixed); err == nil || !strings.Contains(err.Error(), "sig-ambiguous:origin (2 hits") {
		t.Fatalf("expected sig-ambiguous on R580+R620 duplicate, got %v", err)
	}

	// Refusal 5: out-of-segment call target.
	badTarget := buildGrCapsOriginWithSig(grCapsOriginSig620, 0x2800)
	binary.LittleEndian.PutUint32(badTarget[grCapsTestSigAt+len(grCapsOriginSig620):], 0x100000)
	if _, err := InspectGrCaps(badTarget); err == nil || !strings.Contains(err.Error(), "call-target:") {
		t.Fatalf("expected call-target refusal, got %v", err)
	}
}

func TestGrCapsRealBinariesOfflineProof(t *testing.T) {
	corpusDir := strings.TrimSpace(os.Getenv("GEFORCE_SRIOV_TEST_CORPUS_DIR"))
	if corpusDir == "" {
		t.Skip("set GEFORCE_SRIOV_TEST_CORPUS_DIR to run real R580+R620 libnvidia-vgpu.so offline proof")
	}

	type pluginEntry struct {
		version      string
		path         string
		stockSHA256  string
		wantWidth    int
		wantSiteOff  uint64 // 0 = just assert non-zero
		wantHelperVA uint64 // non-zero for call-shape builds
	}

	corpus := []pluginEntry{
		{
			version:     "580.65.05",
			path:        filepath.Join(corpusDir, "x580.65.05", "libnvidia-vgpu.so.580.65.05"),
			stockSHA256: "6d417c3913f3376c52ba169bbb8b4ea77e17169f854b4f5259dd259a1885efbd",
			wantWidth:   7,
		},
		{
			version:     "580.82.02",
			path:        filepath.Join(corpusDir, "x580.82.02", "libnvidia-vgpu.so.580.82.02"),
			stockSHA256: "396f63cf9ab3e8886fb6025229d0cff55432963ba79f7a39d1dc06ce69cd7983",
			wantWidth:   7,
		},
		{
			version:     "580.105.06",
			path:        filepath.Join(corpusDir, "x580.105.06", "libnvidia-vgpu.so.580.105.06"),
			stockSHA256: "6d8af79bf6314ac265fe45463e2b57c08aeca6b4aafcf79b430ec571f01c7755",
			wantWidth:   5,
			wantSiteOff: 0xa1374,
		},
		{
			version:     "580.126.08",
			path:        filepath.Join(corpusDir, "x580.126.08", "libnvidia-vgpu.so.580.126.08"),
			stockSHA256: "0f0d4d4a88069c7ada68863bb1d7cb3969a8c9dd64e3d1e571e0497453fcc389",
			wantWidth:   5,
			wantSiteOff: 0xa1354,
		},
		{
			version:      "580.159.01",
			path:         filepath.Join(corpusDir, "x580.159.01", "libnvidia-vgpu.so.580.159.01"),
			stockSHA256:  "7e52b76dc7ca8490e7ffbc1fd724f5db07f3791a3a2ec07f2d595bf05abdcaa7",
			wantWidth:    5,
			wantSiteOff:  0xa1624,
			wantHelperVA: 0x89870,
		},
		{
			version:     "580.178.05",
			path:        filepath.Join(corpusDir, "x580.178.05", "libnvidia-vgpu.so.580.178.05"),
			stockSHA256: "1487ef814644e60b4d4e83246eb6663ad962607eeff8cdbc0483666b4f4fc810",
			wantWidth:   5,
			wantSiteOff: 0xa1624,
		},
		{
			version:     "580.196.09",
			path:        filepath.Join(corpusDir, "x580.196.09", "libnvidia-vgpu.so.580.196.09"),
			stockSHA256: "a01289abfe448e590b5029a0a0d76ca5deb850ea1413a61faa774f855ac4a73d",
			wantWidth:   5,
			wantSiteOff: 0xa2534,
		},
		{
			version:      "620.70.04",
			path:         filepath.Join(corpusDir, "x620", "libnvidia-vgpu.so.620.70.04"),
			stockSHA256:  "5736ecd4303c63810fd0ebb562a7600d94d2c64a4e851fcf5ad947db58f45e2d",
			wantWidth:    5,
			wantSiteOff:  0xa8d44,
			wantHelperVA: 0x951c0,
		},
	}

	shaHex := func(b []byte) string {
		s := sha256.Sum256(b)
		return hex.EncodeToString(s[:])
	}

	for _, c := range corpus {
		c := c
		t.Run(c.version, func(t *testing.T) {
			raw, err := os.ReadFile(c.path)
			if err != nil {
				t.Fatalf("read %s: %v", c.path, err)
			}
			if got := shaHex(raw); got != c.stockSHA256 {
				t.Fatalf("%s stock sha256 = %s, want %s", c.version, got, c.stockSHA256)
			}

			site, err := InspectGrCaps(raw)
			if err != nil {
				t.Fatalf("%s InspectGrCaps(stock): %v", c.version, err)
			}
			if site.Patched || site.Width != c.wantWidth {
				t.Fatalf("%s unexpected stock site: %+v (want patched=false width=%d)", c.version, site, c.wantWidth)
			}
			if c.wantSiteOff != 0 && site.FileOffset != c.wantSiteOff {
				t.Fatalf("%s site offset = 0x%x, want 0x%x", c.version, site.FileOffset, c.wantSiteOff)
			}

			internal, err := locateGrCapsInternal(raw)
			if err != nil {
				t.Fatalf("%s locateGrCapsInternal: %v", c.version, err)
			}

			patched, patchedSHA, err := PatchGrCaps(raw)
			if err != nil {
				t.Fatalf("%s PatchGrCaps: %v", c.version, err)
			}
			if len(patched) != len(raw) {
				t.Fatalf("%s length changed: %d -> %d", c.version, len(raw), len(patched))
			}

			// Verify strictly scoped delta: ONLY site, cave trampoline, and RX PT_LOAD filesz/memsz.
			changedBytes := 0
			trampLen := uint64(len(internal.caveBytes))
			for i := range raw {
				if raw[i] == patched[i] {
					continue
				}
				changedBytes++
				u := uint64(i)
				inSite := u >= internal.site && u < internal.site+uint64(internal.width)
				inCave := u >= internal.cave && u < internal.cave+trampLen
				inPhdr := u >= internal.phdr+0x20 && u < internal.phdr+0x30
				if !inSite && !inCave && !inPhdr {
					t.Fatalf("%s modified unexpected byte at 0x%x", c.version, i)
				}
			}

			// Verify trampoline instructions.
			tramp := patched[internal.cave : internal.cave+trampLen]
			if c.wantWidth == 5 {
				if tramp[0] != 0x57 || tramp[1] != 0xe8 || !bytes.Equal(tramp[6:12], grCapsTrampTail) {
					t.Fatalf("%s call trampoline malformed: %x", c.version, tramp)
				}
				if c.wantHelperVA != 0 {
					x := readGrCapsSeg(raw, internal.phdr)
					caveVA := x.vaddr + (internal.cave - x.off)
					rel := int32(binary.LittleEndian.Uint32(tramp[2:6]))
					gotHelperVA := uint64(int64(caveVA) + 6 + int64(rel))
					if gotHelperVA != c.wantHelperVA {
						t.Fatalf("%s trampoline helper VA = 0x%x, want 0x%x", c.version, gotHelperVA, c.wantHelperVA)
					}
				}
			} else {
				if tramp[7] != 0x80 || tramp[8] != 0xa7 || tramp[13] != 0xfb || tramp[14] != 0xe9 {
					t.Fatalf("%s vector trampoline malformed: %x", c.version, tramp)
				}
			}

			// Re-inspect patched image -> Patched=true at same offset.
			siteAfter, err := InspectGrCaps(patched)
			if err != nil || !siteAfter.Patched || siteAfter.FileOffset != site.FileOffset {
				t.Fatalf("%s InspectGrCaps(patched): site=%+v err=%v", c.version, siteAfter, err)
			}

			// Idempotent re-patch.
			patched2, patchedSHA2, err := PatchGrCaps(patched)
			if err != nil || patchedSHA2 != patchedSHA || !bytes.Equal(patched2, patched) {
				t.Fatalf("%s idempotent PatchGrCaps failed: sha1=%s sha2=%s err=%v", c.version, patchedSHA, patchedSHA2, err)
			}

			// Byte-exact revert restores exact stock SHA-256.
			reverted := append([]byte(nil), patched...)
			copy(reverted[internal.site:internal.site+uint64(internal.width)], raw[internal.site:internal.site+uint64(internal.width)])
			copy(reverted[internal.cave:internal.cave+trampLen], raw[internal.cave:internal.cave+trampLen])
			copy(reverted[internal.phdr+0x20:internal.phdr+0x30], raw[internal.phdr+0x20:internal.phdr+0x30])
			if revSHA := shaHex(reverted); revSHA != c.stockSHA256 {
				t.Fatalf("%s revert sha256 = %s, want %s", c.version, revSHA, c.stockSHA256)
			}

			t.Logf("%s: site=0x%x width=%d cave=0x%x new_filesz=0x%x changed=%dB tramp=%x patched_sha256=%s",
				c.version, internal.site, internal.width, internal.cave, internal.newFilesz, changedBytes, tramp, patchedSHA)
		})
	}
}
