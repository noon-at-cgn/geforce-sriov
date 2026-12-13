// SPDX-License-Identifier: MIT

package unraid

import (
	"bytes"
	"context"
	"io/fs"
	"path/filepath"
	"strings"
	"testing"

	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
)

func TestBlindAuditB_Slice4_P1_1_InstallCLISymlinksPreservesForeignGSAndGSRIOV(t *testing.T) {
	t.Run("foreign_usr_bin_gs_skips_gs_symlink_and_reports_in_install", func(t *testing.T) {
		h := newFakeUnraidHost()
		h.AddFileBytes("/usr/bin/gs", []byte("GHOSTSCRIPT_BINARY"), 0o755)
		h.AddFileBytes("/tmp/release/build/geforce-sriov", []byte("STATIC_ELF"), 0o755)

		// Dry-run must report skipped gs.
		var dryOut bytes.Buffer
		if err := Install(h, InstallOptions{SrcDir: "/tmp/release", DryRun: true, Out: &dryOut}); err != nil {
			t.Fatalf("Install dry-run: %v", err)
		}
		if !strings.Contains(dryOut.String(), "would skip CLI alias gs") {
			t.Fatalf("dry-run did not report skipped gs:\n%s", dryOut.String())
		}

		// Real install must create gsriov, skip /usr/local/bin/gs, and preserve /usr/bin/gs.
		var out bytes.Buffer
		if err := Install(h, InstallOptions{SrcDir: "/tmp/release", Out: &out}); err != nil {
			t.Fatalf("Install: %v", err)
		}
		if fi, err := h.Lstat("/usr/local/bin/gsriov"); err != nil || fi.Mode()&fs.ModeSymlink == 0 {
			t.Fatalf("expected gsriov symlink created")
		}
		if _, err := h.Lstat("/usr/local/bin/gs"); err == nil {
			t.Fatalf("/usr/local/bin/gs must NOT be created when /usr/bin/gs exists")
		}
		if got, err := h.ReadFile("/usr/bin/gs"); err != nil || string(got) != "GHOSTSCRIPT_BINARY" {
			t.Fatalf("/usr/bin/gs was modified: got=%q err=%v", string(got), err)
		}
		if !strings.Contains(out.String(), "Skipped CLI alias gs") {
			t.Fatalf("Install output should mention skipped gs:\n%s", out.String())
		}
	})

	t.Run("foreign_files_in_binDir_never_removed", func(t *testing.T) {
		h := newFakeUnraidHost()
		h.AddFileBytes("/usr/local/bin/gs", []byte("FOREIGN_GS"), 0o755)
		h.AddFileBytes("/usr/local/bin/gsriov", []byte("FOREIGN_GSRIOV"), 0o755)

		res := installCLISymlinks(h, "/usr/local/bin")
		if len(res.Installed) != 0 || len(res.Skipped) != 2 {
			t.Fatalf("expected both aliases skipped, got %+v", res)
		}
		if got, _ := h.ReadFile("/usr/local/bin/gs"); string(got) != "FOREIGN_GS" {
			t.Fatalf("foreign /usr/local/bin/gs was overwritten: %q", string(got))
		}
		if got, _ := h.ReadFile("/usr/local/bin/gsriov"); string(got) != "FOREIGN_GSRIOV" {
			t.Fatalf("foreign /usr/local/bin/gsriov was overwritten: %q", string(got))
		}
	})

	t.Run("foreign_gs_in_lookpath_skips_gs_symlink", func(t *testing.T) {
		h := newFakeUnraidHost()
		h.LookPaths["gs"] = "/opt/ghostscript/bin/gs"

		res := installCLISymlinks(h, "/usr/local/bin")
		if len(res.Installed) != 1 || res.Installed[0] != "gsriov" {
			t.Fatalf("expected only gsriov installed, got %+v", res)
		}
		if _, err := h.Lstat("/usr/local/bin/gs"); err == nil {
			t.Fatalf("/usr/local/bin/gs must NOT be created when LookPath finds foreign gs")
		}
	})
}

func TestBlindAuditB_Slice4_P2_2_RenderRCAndEmhttpSingleQuoteAndRejectBadBinDir(t *testing.T) {
	trickyDir := "/opt/a'b/$(id)/`uname`/$HOME"
	rc := RenderRCScript(trickyDir)
	wantCLI := "CLI='/opt/a'\\''b/$(id)/`uname`/$HOME/geforce-sriov'"
	if !strings.Contains(rc, wantCLI) {
		t.Fatalf("RenderRCScript did not POSIX single-quote CLI:\n%s", rc)
	}
	if strings.Contains(rc, `CLI="`) {
		t.Fatalf("RenderRCScript must not use double quotes for CLI:\n%s", rc)
	}

	hook := RenderEmhttpStartedHook(trickyDir)
	if !strings.Contains(hook, wantCLI) {
		t.Fatalf("RenderEmhttpStartedHook did not POSIX single-quote CLI:\n%s", hook)
	}
	if !strings.Contains(hook, ">> '"+BootLogPath+"'") {
		t.Fatalf("RenderEmhttpStartedHook did not POSIX single-quote log path:\n%s", hook)
	}

	h := newFakeUnraidHost()
	for _, bad := range []string{"/usr/local/bin\necho bad", "/usr/local/bin\rbad", "/usr/local/bin\x00bad"} {
		if _, err := InstallRCScript(h, bad); err == nil {
			t.Fatalf("InstallRCScript accepted bad binDir %q", bad)
		}
		if _, err := InstallEmhttpStartedHook(h, bad); err == nil {
			t.Fatalf("InstallEmhttpStartedHook accepted bad binDir %q", bad)
		}
		if err := Install(h, InstallOptions{BinDir: bad}); err == nil {
			t.Fatalf("Install accepted bad binDir %q", bad)
		}
	}
}

func TestBlindAuditB_Slice4_P2_4_KernelAllowlistNoSameOwnerAndSHA256Verification(t *testing.T) {
	t.Run("rejects_crafted_kernel_release_values", func(t *testing.T) {
		badKernels := []string{
			"6.12/../../foo",
			"6/../../other",
			"6.12.24-..",
			"6.12.24-Unraid;id",
			"6.12.24-Unraid\nfoo",
			"../6.12.24-Unraid",
			"not-a-kernel",
		}
		for _, bad := range badKernels {
			if err := validateKernelRelease(bad); err == nil {
				t.Fatalf("validateKernelRelease(%q) unexpectedly succeeded", bad)
			}
			h := newFakeUnraidHost()
			h.AddFile("/tmp/bundle.zip", "ZIP")
			if _, err := Build(context.Background(), h, nil, BuildOptions{BundlePath: "/tmp/bundle.zip", Kernel: bad}); err == nil {
				t.Fatalf("Build accepted invalid --kernel %q", bad)
			}
			if err := ContainerBuild(context.Background(), h, nil, ContainerBuildOptions{BundlePath: "/tmp/bundle.zip", Kernel: bad}); err == nil {
				t.Fatalf("ContainerBuild accepted invalid --kernel %q", bad)
			}
			if _, err := prepareContainerKernelHeaders(context.Background(), h, ContainerBuildOptions{Kernel: bad}); err == nil {
				t.Fatalf("prepareContainerKernelHeaders accepted invalid --kernel %q", bad)
			}
		}

		for _, good := range []string{"6.12.24-Unraid", "6.18.0-Unraid", "6.12-Unraid", "6.17.13-2-pve", "6.12.24"} {
			if err := validateKernelRelease(good); err != nil {
				t.Fatalf("validateKernelRelease(%q) failed: %v", good, err)
			}
		}
	})

	t.Run("verifies_sha256sums_asc_and_passes_no_same_owner_to_tar", func(t *testing.T) {
		h := newFakeUnraidHost()
		h.AddFile("/in/kernel.config", "CONFIG_LOCALVERSION=\"-Unraid\"\n")
		tarBytes := []byte("FAKE_KERNEL_TARBALL_CONTENT")
		tarSum := sha256Hex(tarBytes)
		sumsText := "-----BEGIN PGP SIGNED MESSAGE-----\nHash: SHA256\n\n" +
			tarSum + "  linux-6.12.24.tar.xz\n" +
			"-----BEGIN PGP SIGNATURE-----\nfake\n-----END PGP SIGNATURE-----\n"

		var sawSumsURL string
		var tarArgs []string
		h.ExecEnvHandler = func(_ []string, _ string, name string, args []string) (sys.ExecResult, error) {
			switch name {
			case "curl":
				if len(args) >= 4 && args[1] == "-o" {
					outFile := args[2]
					url := args[3]
					if strings.HasSuffix(url, "/sha256sums.asc") {
						sawSumsURL = url
						h.AddFile(outFile, sumsText)
					} else if strings.HasSuffix(url, "/linux-6.12.24.tar.xz") {
						h.AddFileBytes(outFile, tarBytes, 0o644)
					}
				}
			case "tar":
				tarArgs = append([]string(nil), args...)
				h.AddFile("/tmp/ksrc/linux-6.12.24/Makefile", "VERSION = 6\n")
			case "make":
				h.AddFile("/tmp/ksrc/linux-6.12.24/include/config/kernel.release", "6.12.24-Unraid\n")
			}
			return sys.ExecResult{ExitCode: 0}, nil
		}

		var out bytes.Buffer
		kdir, err := prepareContainerKernelHeaders(context.Background(), h, ContainerBuildOptions{
			Kernel:     "6.12.24-Unraid",
			ConfigFile: "/in/kernel.config",
			Out:        &out,
		})
		if err != nil {
			t.Fatalf("prepareContainerKernelHeaders: %v", err)
		}
		if kdir != "/tmp/ksrc/linux-6.12.24" {
			t.Fatalf("kdir = %q, want /tmp/ksrc/linux-6.12.24", kdir)
		}
		if sawSumsURL != "https://cdn.kernel.org/pub/linux/kernel/v6.x/sha256sums.asc" {
			t.Fatalf("expected sha256sums.asc fetch, got %q", sawSumsURL)
		}
		if !strings.Contains(strings.Join(tarArgs, " "), "--no-same-owner") {
			t.Fatalf("tar call missing --no-same-owner: %v", tarArgs)
		}
	})

	t.Run("sha256_mismatch_aborts_before_tar_or_make_and_deletes_tarball", func(t *testing.T) {
		h := newFakeUnraidHost()
		h.AddFile("/in/kernel.config", "CONFIG_LOCALVERSION=\"-Unraid\"\n")
		tarCalled := false
		makeCalled := false
		h.ExecEnvHandler = func(_ []string, _ string, name string, args []string) (sys.ExecResult, error) {
			switch name {
			case "curl":
				if len(args) >= 4 && args[1] == "-o" {
					h.AddFileBytes(args[2], []byte("CORRUPTED_TARBALL"), 0o644)
				}
			case "tar":
				tarCalled = true
			case "make":
				makeCalled = true
			}
			return sys.ExecResult{ExitCode: 0}, nil
		}

		var out bytes.Buffer
		_, err := prepareContainerKernelHeaders(context.Background(), h, ContainerBuildOptions{
			Kernel:       "6.12.24-Unraid",
			KernelSHA256: strings.Repeat("a", 64),
			ConfigFile:   "/in/kernel.config",
			Out:          &out,
		})
		if err == nil || !strings.Contains(err.Error(), "SHA-256 mismatch") {
			t.Fatalf("expected SHA-256 mismatch error, got: %v", err)
		}
		if tarCalled || makeCalled {
			t.Fatalf("tar (%v) and make (%v) must NOT run after SHA-256 mismatch", tarCalled, makeCalled)
		}
		if _, serr := h.Stat(filepath.Join("/tmp/ksrc", "linux-6.12.24.tar.xz")); serr == nil {
			t.Fatalf("expected mismatched tarball to be removed")
		}
	})

	t.Run("invalid_kernel_sha256_rejected", func(t *testing.T) {
		if _, err := validateKernelSHA256("not-hex"); err == nil {
			t.Fatalf("expected invalid --kernel-sha256 rejected")
		}
	})
}

func TestBlindAuditB_Slice4_P2_5d_CheckStatusRequiresBothEmhttpHooks(t *testing.T) {
	// Only event/started present -> EmhttpHookExists must be false.
	h1 := newFakeUnraidHost()
	h1.AddFile(EmhttpStartedHookPath, "#!/bin/sh\n")
	if st := CheckStatus(h1); st.EmhttpHookExists {
		t.Fatalf("expected EmhttpHookExists=false when event/disks_mounted is missing")
	}

	// Only event/disks_mounted present -> EmhttpHookExists must be false.
	h2 := newFakeUnraidHost()
	h2.AddFile(EmhttpDisksMountedHookPath, "#!/bin/sh\n")
	if st := CheckStatus(h2); st.EmhttpHookExists {
		t.Fatalf("expected EmhttpHookExists=false when event/started is missing")
	}

	// Both present -> EmhttpHookExists must be true.
	h3 := newFakeUnraidHost()
	h3.AddFile(EmhttpDisksMountedHookPath, "#!/bin/sh\n")
	h3.AddFile(EmhttpStartedHookPath, "#!/bin/sh\n")
	if st := CheckStatus(h3); !st.EmhttpHookExists {
		t.Fatalf("expected EmhttpHookExists=true when both hooks exist")
	}
}
