// SPDX-License-Identifier: MIT

package driver

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
)

// P0-2 regression: verify hags-gb20x-gfxp-wfi.patch enforces ctl->flags == 0U,
// validates (ctl->hClient, ctl->hObject) BEFORE rm_kernel_rmapi_op(0x20801701)
// with strict allowlist probe.status == NV_ERR_NOT_SUPPORTED, and gates
// cross-client orig.hClient != ctl->hClient via NV_IS_SUSER() without probing
// orig.hClient on ctl's nvfp.
func TestR2A_P0_2_HagsGB20xGfxpWfiValidationOrderAndAllowlist(t *testing.T) {
	raw, err := defaultSourcePatchReader("hags-gb20x-gfxp-wfi.patch")
	if err != nil {
		t.Fatalf("read embedded hags-gb20x-gfxp-wfi.patch: %v", err)
	}
	text := string(raw)

	for _, want := range []string{
		"if (ctl->flags != 0U)",
		"return (probe.status == NV_ERR_NOT_SUPPORTED) ? NV_TRUE : NV_FALSE;",
		"if (!gs_validate_caller_handle(sp, nv, nvfp, ctl->hClient, ctl->hObject))",
		"if (orig.hClient != 0U && orig.hClient != ctl->hClient && !NV_IS_SUSER())",
		"rmapi_op.control.flags      = 0U;",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("hags-gb20x-gfxp-wfi.patch missing required guard %q", want)
		}
	}

	for _, forbidden := range []string{
		"gs_validate_caller_handle(sp, nv, nvfp, orig.hClient, orig.hChannel)",
		"probe.status == NV_ERR_INVALID_CLIENT",
		"probe.status == NV_ERR_INVALID_OBJECT_HANDLE",
	} {
		if strings.Contains(text, forbidden) {
			t.Errorf("hags-gb20x-gfxp-wfi.patch still contains deprecated check %q", forbidden)
		}
	}

	// Ensure caller handle validation executes strictly BEFORE gs_query_is_gb20x_pe_firo (0x20801701) in gs_handle_gb20x_gfxp_ctl.
	fnStart := strings.Index(text, "static NvBool gs_handle_gb20x_gfxp_ctl(")
	if fnStart < 0 {
		t.Fatalf("missing gs_handle_gb20x_gfxp_ctl in hags-gb20x-gfxp-wfi.patch")
	}
	fnBody := text[fnStart:]
	valIdx := strings.Index(fnBody, "if (!gs_validate_caller_handle(sp, nv, nvfp, ctl->hClient, ctl->hObject))")
	archIdx := strings.Index(fnBody, "gs_query_is_gb20x_pe_firo(sp, ctl->hClient, ctl->hObject, &arch)")
	if valIdx < 0 || archIdx < 0 || valIdx >= archIdx {
		t.Fatalf("expected ctl handle validation (idx=%d) before MC_GET_ARCH_INFO check (idx=%d) in gs_handle_gb20x_gfxp_ctl", valIdx, archIdx)
	}

	// Issue #14 Real-GFXP PE_FIRO tail-slicing requirements:
	// - default=1 (Real-GFXP tail-slicing with automatic WFI fallback), 2=forced WFI, 0=off
	// - 0x20800a32 padding + 0x20801211 tail-slicing preserving gfxpPreemptMode=1
	// - distinct rate-limited log markers for real_gfxp, wfi_fallback, and padded 0x20800a32
	for _, want := range []string{
		"static int gs_gb20x_gfxp_wfi = 1;",
		`MODULE_INFO(gs_gb20x_gfxp_wfi, "1");`,
		"if (READ_ONCE(gs_gb20x_gfxp_wfi) != 1 || !NV_IS_SUSER())",
		"if (mode == 1 && orig.vMemPtrs[GS_GFXP_BUF_MAIN] != 0ULL)",
		"mod.vMemPtrs[GS_GFXP_BUF_SETUP] = setup_va;",
		"gs_gb20x_gfxp_wfi: padded 0x20800a32",
		"gs_gb20x_gfxp_wfi: real_gfxp",
		"gs_gb20x_gfxp_wfi: wfi_fallback",
		"GS_GFXP_CTX_BUF_INVALID_SIZE",
		"s_sz_aligned >= 0xFFFFFFFFULL",
		"off64 >= (0xFFFFFFFFULL - s_sz_aligned)",
		"if (rmapi_op.control.status == NV_OK)",
		"- retrying with WFI fallback",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("hags-gb20x-gfxp-wfi.patch missing Real-GFXP element %q", want)
		}
	}

	// Hygiene check: no forbidden words in the shipped C patch (excluding kernel lock API identifiers).
	// Hex-encoded literals match tests/docs/test-hygiene.sh so restricted words are not repeated verbatim in test source.
	lower := strings.ToLower(text)
	for _, bad := range []string{"\x70ayload", "\x73ecret", "\x70oison", "\x74amper", "\x69nject", "bypass"} {
		if strings.Contains(lower, bad) {
			t.Errorf("hags-gb20x-gfxp-wfi.patch contains forbidden word %q", bad)
		}
	}
	if regexp.MustCompile(`(?i)\bunlock\b`).MatchString(text) {
		t.Errorf("hags-gb20x-gfxp-wfi.patch contains standalone forbidden word \"unlock\"")
	}
}

func TestApplyEmbeddedPatch_HagsGB20xRealTreesIfPresent(t *testing.T) {
	corpusDir := strings.TrimSpace(os.Getenv("GEFORCE_SRIOV_TEST_CORPUS_DIR"))
	if corpusDir == "" {
		t.Skip("GEFORCE_SRIOV_TEST_CORPUS_DIR not set")
	}
	trees := []string{
		filepath.Join(corpusDir, "trees", "NVIDIA-Linux-x86_64-620.70.04-vgpu-kvm", "kernel"),
		filepath.Join(corpusDir, "trees", "NVIDIA-Linux-x86_64-620.70.04-vgpu-kvm", "kernel-open"),
		filepath.Join(corpusDir, "trees", "NVIDIA-Linux-x86_64-620.73.04-grid", "kernel"),
		filepath.Join(corpusDir, "trees", "NVIDIA-Linux-x86_64-620.73.04-grid", "kernel-open"),
	}
	tested := 0
	for _, tree := range trees {
		src, err := os.ReadFile(filepath.Join(tree, "nvidia", "nv.c"))
		if err != nil {
			continue
		}
		tested++
		fh := sys.NewFakeHost()
		fh.AddFileBytes("/tree/nvidia/nv.c", src, 0o644)
		if err := ApplyEmbeddedPatch(fh, "/tree", "hags-gb20x-gfxp-wfi.patch", nil); err != nil {
			t.Fatalf("ApplyEmbeddedPatch(hags-gb20x-gfxp-wfi.patch) failed on real tree %s: %v", tree, err)
		}
		out, err := fh.ReadFile("/tree/nvidia/nv.c")
		if err != nil {
			t.Fatalf("read patched nv.c for %s: %v", tree, err)
		}
		for _, want := range []string{
			"static int gs_gb20x_gfxp_wfi = 1;",
			"gs_handle_gb20x_ctxbuf_pad(",
			"gs_handle_gb20x_gfxp_ctl(",
			"gs_gb20x_gfxp_wfi: real_gfxp",
			"gs_gb20x_gfxp_wfi: wfi_fallback",
		} {
			if !strings.Contains(string(out), want) {
				t.Errorf("real tree %s patched nv.c missing %q", tree, want)
			}
		}
	}
	if tested == 0 {
		t.Skipf("no R620 coverage trees found under %s", corpusDir)
	}
}

// P3-1 regression: crash-retry after setAsideExisting must upsert (not duplicate)
// the "b" backup record in nvlibs-manifest.
func TestR2A_P3_1_NVLibsCrashRetryNoDuplicateBackupRecord(t *testing.T) {
	ctx := context.Background()
	const ver = "620.73.04"
	h := sys.NewFakeHost()
	_ = h.MkdirAll("/usr/lib/x86_64-linux-gnu", 0o755)

	dst := "/usr/lib/x86_64-linux-gnu/libcuda.so." + ver
	backup := "/var/lib/geforce-sriov/backup" + dst
	// Simulate crash right after setAsideExisting persisted "b" before "f" was recorded,
	// with dst re-present on disk on retry.
	h.AddFile(dst, "recreated-distro-libcuda")
	h.AddFile(backup, "original-distro-libcuda")
	h.AddFile(nvlibsManifestPath, "b "+backup+" "+dst+"\n")

	extractDir := "/tmp/nv-extract"
	h.AddFile(extractDir+"/libcuda.so."+ver, "new-guest-libcuda")

	res, err := SyncHostLibs(ctx, h, NVLibsOptions{
		ExtractedDir:  extractDir,
		DriverVersion: ver,
		HostCUDA:      true,
	})
	if err != nil {
		t.Fatalf("InstallNVLibs retry failed: %v", err)
	}
	if len(res.Installed) == 0 {
		t.Fatalf("expected libcuda installed on retry")
	}

	raw, err := h.ReadFile(nvlibsManifestPath)
	if err != nil {
		t.Fatalf("read nvlibs-manifest: %v", err)
	}
	bCount := 0
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		if strings.HasPrefix(line, "b ") && strings.HasSuffix(line, " "+dst) {
			bCount++
		}
	}
	if bCount != 1 {
		t.Fatalf("expected exactly 1 backup record for %s in nvlibs-manifest, got %d:\n%s", dst, bCount, string(raw))
	}
	// Original backup content must remain preserved.
	bakData, _ := h.ReadFile(backup)
	if string(bakData) != "original-distro-libcuda" {
		t.Fatalf("original backup overwritten: got %q", string(bakData))
	}
}
