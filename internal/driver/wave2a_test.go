// SPDX-License-Identifier: MIT

package driver

import (
	"archive/tar"
	"bytes"
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/noon-at-cgn/geforce-sriov/internal/config"
	"github.com/noon-at-cgn/geforce-sriov/internal/devices"
	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
)

// P0-3: setAsideExisting never overwrites an existing backup file on retry, and
// SyncHostLibs persists nvlibs-manifest immediately after set-aside.
func TestWave2A_P0_3_SetAsidePreservesOriginalBackupOnRetry(t *testing.T) {
	fh := sys.NewFakeHost()
	logical := "/usr/lib64/libEGL_nvidia.so.0"
	backupPath := filepath.Join(config.BackupDir, logical)

	fh.AddFileBytes(backupPath, []byte("ORIGINAL-DISTRO-FILE"), 0o644)
	fh.AddFileBytes(logical, []byte("PREVIOUS-STAGED-NVIDIA-FILE"), 0o644)

	rec, err := setAsideExisting(context.Background(), fh, logical, logical)
	if err != nil {
		t.Fatalf("setAsideExisting: %v", err)
	}
	if rec.Kind != "b" || rec.Path != logical {
		t.Fatalf("unexpected record: %+v", rec)
	}
	gotBackup, err := fh.ReadFile(backupPath)
	if err != nil || string(gotBackup) != "ORIGINAL-DISTRO-FILE" {
		t.Fatalf("backup was overwritten! got=%q err=%v", string(gotBackup), err)
	}
}

// P1-10: DetectLibDir ignores 32-bit /usr/lib entries on usrmerge Fedora/RHEL
// and resolves Arch /usr/lib64 -> /usr/lib cleanly.
func TestWave2A_P1_10_DetectLibDirFedoraMultilibAndArchSymlink(t *testing.T) {
	t.Run("fedora_usrmerge_multilib", func(t *testing.T) {
		fh := sys.NewFakeHost()
		_ = fh.MkdirAll("/usr/lib64", 0o755)
		_ = fh.MkdirAll("/usr/lib", 0o755)
		fh.AddSymlink("/lib64", "usr/lib64")
		fh.ExecHandler = func(name string, _ []string) (sys.ExecResult, error) {
			if name == "ldconfig" {
				return sys.ExecResult{
					Stdout: "\tlibc.so.6 (libc6,x86-64) => /lib64/libc.so.6\n" +
						"\tlibc.so.6 (libc6) => /usr/lib/libc.so.6\n",
				}, nil
			}
			return sys.ExecResult{}, nil
		}
		got, err := DetectLibDir(context.Background(), fh)
		if err != nil {
			t.Fatalf("DetectLibDir: %v", err)
		}
		if got != "/usr/lib64" {
			t.Fatalf("DetectLibDir = %q, want /usr/lib64", got)
		}
	})

	t.Run("arch_usr_lib64_symlink_fallback", func(t *testing.T) {
		fh := sys.NewFakeHost()
		_ = fh.MkdirAll("/usr/lib", 0o755)
		fh.AddSymlink("/usr/lib64", "lib")
		fh.ExecHandler = func(name string, _ []string) (sys.ExecResult, error) {
			return sys.ExecResult{ExitCode: 1}, nil
		}
		got, err := DetectLibDir(context.Background(), fh)
		if err != nil {
			t.Fatalf("DetectLibDir: %v", err)
		}
		if got != "/usr/lib" {
			t.Fatalf("DetectLibDir = %q, want /usr/lib", got)
		}
	})
}

// P1-11: nvoptix.bin is preserved by PruneDesktopHostLibs and PruneCUDAHostLibs
// removes CUDA-only files while keeping desktop libraries.
func TestWave2A_P1_11_And_P1_16_NVOptixAndPruneCUDAHostLibs(t *testing.T) {
	if !isHostCUDAManifestPath("/usr/share/nvidia/nvoptix.bin") {
		t.Fatalf("nvoptix.bin must be retained by isHostCUDAManifestPath")
	}

	fh := sys.NewFakeHost()
	cudaLib := "/usr/lib64/libcuda.so.620.70.04"
	deskLib := "/usr/lib64/libEGL_nvidia.so.620.70.04"
	optixBin := "/usr/share/nvidia/nvoptix.bin"
	fh.AddFile(cudaLib, "cuda-bytes")
	fh.AddFile(deskLib, "egl-bytes")
	fh.AddFile(optixBin, "optix-bytes")

	manifest := []nvlibRecord{
		{Kind: "f", Meta: sha256Hex([]byte("cuda-bytes")), Path: cudaLib},
		{Kind: "f", Meta: sha256Hex([]byte("egl-bytes")), Path: deskLib},
		{Kind: "f", Meta: sha256Hex([]byte("optix-bytes")), Path: optixBin},
	}
	if err := saveNVLibsManifest(fh, manifest); err != nil {
		t.Fatalf("saveNVLibsManifest: %v", err)
	}

	var res NVLibsResult
	if err := PruneCUDAHostLibs(context.Background(), fh, &res); err != nil {
		t.Fatalf("PruneCUDAHostLibs: %v", err)
	}
	if _, err := fh.Stat(cudaLib); err == nil {
		t.Fatalf("expected libcuda.so removed by PruneCUDAHostLibs")
	}
	if _, err := fh.Stat(deskLib); err != nil {
		t.Fatalf("expected libEGL_nvidia.so kept by PruneCUDAHostLibs: %v", err)
	}
	if _, err := fh.Stat(optixBin); err != nil {
		t.Fatalf("expected nvoptix.bin kept by PruneCUDAHostLibs: %v", err)
	}
}

// P1-12: mergeConftestAndHeaders additively merges missing headers and missing
// conftest.sh compile_test cases even when guestVer <= hostVer.
func TestWave2A_P1_12_MergeConftestAdditiveWhenGuestLEHost(t *testing.T) {
	fh := sys.NewFakeHost()
	fh.AddFile("/scratch/header-presence-tests.mk", "NV_HEADER_PRESENCE_TESTS = \\\n  linux/pci.h \\\n")
	fh.AddFile("/guest/header-presence-tests.mk", "NV_HEADER_PRESENCE_TESTS = \\\n  linux/pci.h \\\n  drm/drm_fbdev_ttm.h \\\n")

	hostCT := "#!/bin/sh\nVGX_KVM_BUILD=1\ncompile_test() {\n    case \"$1\" in\n        existing_test)\n            echo HOST_KEEP\n        ;;\n        *)\n            exit 1\n        ;;\n    esac\n}\n"
	guestCT := "#!/bin/sh\nGRID_BUILD=1\ncompile_test() {\n    case \"$1\" in\n        existing_test)\n            echo GUEST_SHOULD_NOT_OVERWRITE\n        ;;\n        drm_fbdev_ttm_setup)\n            echo GUEST_DRM_PROBE\n        ;;\n        *)\n            exit 1\n        ;;\n    esac\n}\n"
	fh.AddFile("/scratch/conftest.sh", hostCT)
	fh.AddFile("/guest/conftest.sh", guestCT)

	if err := mergeConftestAndHeaders(fh, "/scratch", "/guest", "620.70.06", "620.70.04"); err != nil {
		t.Fatalf("mergeConftestAndHeaders: %v", err)
	}
	hdrBytes, _ := fh.ReadFile("/scratch/header-presence-tests.mk")
	if !strings.Contains(string(hdrBytes), "drm/drm_fbdev_ttm.h") {
		t.Fatalf("expected missing DRM header merged when guestVer <= hostVer, got:\n%s", string(hdrBytes))
	}
	ctBytes, _ := fh.ReadFile("/scratch/conftest.sh")
	ctStr := string(ctBytes)
	if !strings.Contains(ctStr, "drm_fbdev_ttm_setup)") || !strings.Contains(ctStr, "HOST_KEEP") || strings.Contains(ctStr, "GUEST_SHOULD_NOT_OVERWRITE") {
		t.Fatalf("unexpected merged conftest.sh:\n%s", ctStr)
	}
}

// Slice 4 P1-1: extractNVKMSTarball rejects traversal members even inside .tar.xz archives.
func TestWave2A_ExtractNVKMSTarballRejectsTarXZTraversal(t *testing.T) {
	fh := sys.NewFakeHost()
	var tarBuf bytes.Buffer
	tw := tar.NewWriter(&tarBuf)
	_ = tw.WriteHeader(&tar.Header{Name: "../escape.txt", Mode: 0o644, Size: 3, Typeflag: tar.TypeReg})
	_, _ = tw.Write([]byte("bad"))
	_ = tw.Close()

	// Fake .tar.xz magic; xz handler emits the crafted tar stream.
	fh.AddFileBytes("/in/bad.tar.xz", append([]byte(nil), xzStreamMagic...), 0o644)
	fh.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
		if name == "xz" && len(args) >= 3 {
			outPath := strings.TrimSuffix(args[len(args)-1], ".xz")
			fh.AddFileBytes(outPath, tarBuf.Bytes(), 0o600)
			return sys.ExecResult{}, nil
		}
		return sys.ExecResult{}, nil
	}

	if err := extractNVKMSTarball(context.Background(), fh, "/in/bad.tar.xz", "/dst"); err == nil || !strings.Contains(err.Error(), "unsafe NVKMS archive member") {
		t.Fatalf("expected traversal rejection on .tar.xz, got %v", err)
	}
}

// P1-13 & P1-14: PatchSpecVersion bumped to v0.6.4-r1, empty PatchSpecHash
// invalidates cache, deriveHostRunVersion extracts version, and superseded DKMS versions are pruned.
func TestWave2A_P1_13_And_P1_14_PatchSpecVersionAndDKMSPruning(t *testing.T) {
	if PatchSpecVersion != "v0.6.4-r4" {
		t.Fatalf("PatchSpecVersion = %q, want v0.6.4-r4", PatchSpecVersion)
	}

	fh := sys.NewFakeHost()
	if got := deriveHostRunVersion(context.Background(), fh, "/tmp/NVIDIA-Linux-x86_64-620.70.06-vgpu-kvm.run"); got != "620.70.06" {
		t.Fatalf("deriveHostRunVersion = %q, want 620.70.06", got)
	}

	// Empty PatchSpecHash on a legacy BuildRecord must NOT match.
	plan := PatchPlan{Major: 620, LiveMigration: true, DCUnlocks: true, HetShortfall: true, P2P: config.P2POff}
	wantHash := ComputePatchSpecHash(plan)
	legacyRec := config.BuildRecord{
		Kernel:        "7.0.14-16-pve",
		DriverVersion: "620.70.04",
		AdaPlacement:  true,
		AdaSlot:       true,
		LiveMigration: true,
		DCUnlocks:     true,
		HetShortfall:  true,
		GrCaps:        true,
		P2P:           config.P2POff,
		PatchSpecHash: "",
	}
	if buildRecordMatches(fh, legacyRec, "7.0.14-16-pve", "620.70.04", plan, nil, nil, "", wantHash, "") {
		t.Fatalf("legacy empty PatchSpecHash must not bypass rebuild check")
	}

	// Superseded DKMS version pruning.
	_ = fh.MkdirAll("/var/lib/dkms/nvidia/580.105.08", 0o755)
	_ = fh.MkdirAll("/var/lib/dkms/nvidia/620.70.04", 0o755)
	var removed []string
	fh.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
		if name == "dkms" && len(args) >= 6 && args[0] == "remove" && args[3] == "-v" {
			removed = append(removed, args[4])
		}
		return sys.ExecResult{}, nil
	}
	pruneSupersededNvidiaDKMS(context.Background(), fh, "620.70.04")
	if len(removed) != 1 || removed[0] != "580.105.08" {
		t.Fatalf("expected superseded DKMS version 580.105.08 removed, got %v", removed)
	}
}

// P2-8, P2-10, Slice 4 P3-1: numeric version sort in FindHostLibCUDAForVersion,
// tokenized NVreg_RegistryDwords conflict check, and quoted kernel hook paths.
func TestWave2A_P2_8_P2_10_And_QuotedKernelHooks(t *testing.T) {
	fh := sys.NewFakeHost()
	fh.AddFile("/usr/lib/x86_64-linux-gnu/libcuda.so.580.95.05", "old")
	fh.AddFile("/usr/lib/x86_64-linux-gnu/libcuda.so.580.105.08", "new")
	got, err := FindHostLibCUDAForVersion(context.Background(), fh, "")
	if err != nil {
		t.Fatalf("FindHostLibCUDAForVersion: %v", err)
	}
	if !strings.HasSuffix(got, "libcuda.so.580.105.08") {
		t.Fatalf("FindHostLibCUDAForVersion = %q, want 580.105.08 (numeric sort)", got)
	}

	// Tokenized NVreg_RegistryDwords check even when NVreg_RegistryDwordsPerDevice is on same line.
	fh.AddFile("/etc/modprobe.d/custom.conf", "options nvidia NVreg_RegistryDwordsPerDevice=\"pci=0000:01:00.0;foo=1\" NVreg_RegistryDwords=\"Other=1\"\n")
	cfg := config.Default()
	cfg.BDFs = []devices.BDF{{Bus: 0x01}}
	mpRes, err := SyncModprobe(fh, cfg)
	if err != nil {
		t.Fatalf("SyncModprobe: %v", err)
	}
	foundWarn := false
	for _, w := range mpRes.Warnings {
		if strings.Contains(w, "NVreg_RegistryDwords without") {
			foundWarn = true
			break
		}
	}
	if !foundWarn {
		t.Fatalf("expected NVreg_RegistryDwords conflict warning when PerDevice is on same line, got %v", mpRes.Warnings)
	}

	// Shell-quoted paths in generated kernel hook snippets.
	hookScript := renderKernelHookScript("/opt/my dir/bin")
	if !strings.Contains(hookScript, "cli='/opt/my dir/bin/geforce-sriov'") {
		t.Fatalf("expected single-quoted cli path in kernel hook script:\n%s", hookScript)
	}
	ki := kernelInstallSnippet("/etc/kernel/postinst.d/my hook")
	if !strings.Contains(ki, "hook='/etc/kernel/postinst.d/my hook'") {
		t.Fatalf("expected single-quoted hook path in kernel-install snippet:\n%s", ki)
	}
}
