// SPDX-License-Identifier: MIT

package driver

import (
	"archive/tar"
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/noon-at-cgn/geforce-sriov/internal/config"
	"github.com/noon-at-cgn/geforce-sriov/internal/devices"
	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
)

func TestBlindAuditB_P1_1_HeaderlessUnraidSupersetFastPathAndNoUVMPrune(t *testing.T) {
	ctx := context.Background()
	kver := "6.12.24-Unraid"
	hostVer := "580.159.01"
	guestVer := "580.159.03"
	adaBDF, _ := devices.ParsePF("0000:03:00.0")
	ampBDF, _ := devices.ParsePF("0000:04:00.0")
	adaDev, _ := devices.Lookup(0x2783)
	ampDev, _ := devices.Lookup(0x2204)

	t.Run("fresh_unraid_build_with_host_cuda_matches_setup_default_and_keeps_uvm", func(t *testing.T) {
		h := sys.NewFakeHost()
		h.Kernel = kver
		h.AddFile("/etc/unraid-version", "version=\"7.0.1\"\n")
		// No /lib/modules/<kver>/build/Makefile -> headerless Unraid host!

		nvKO := []byte("PREBUILT-UNRAID-NVIDIA-KO")
		vfioKO := []byte("PREBUILT-UNRAID-VFIO-KO")
		uvmKO := []byte("PREBUILT-UNRAID-UVM-KO")
		nvPath := "/lib/modules/" + kver + "/updates/dkms/nvidia.ko"
		vfioPath := "/lib/modules/" + kver + "/updates/dkms/nvidia-vgpu-vfio.ko"
		uvmPath := "/lib/modules/" + kver + "/updates/dkms/nvidia-uvm.ko"
		h.AddFileBytes(nvPath, nvKO, 0o644)
		h.AddFileBytes(vfioPath, vfioKO, 0o644)
		h.AddFileBytes(uvmPath, uvmKO, 0o644)
		h.AddFile(config.HostModulesManifestPath, kver+" nvidia-uvm "+sha256Hex(uvmKO)+" "+uvmPath+"\n")

		// Simulate buildDirect on a 2-GPU host with HostCUDA=true + P2P=on + ClientAccept=true.
		buildCfg := config.Default()
		buildCfg.BDFs = []devices.BDF{adaBDF, ampBDF}
		buildCfg.HostCUDA = true
		buildCards := []CardInfo{
			{BDF: adaBDF, Device: adaDev, HWTotalVFs: 1},
			{BDF: ampBDF, Device: ampDev, HWTotalVFs: 16},
		}
		buildPlan := BuildPatchPlan(580, buildCards, buildCfg)
		buildSrcHash := computeSourcePatchesHashFor(false, true, false, false, true, true, true, true, guestVer, nil)
		rec := config.BuildRecord{
			Kernel:              kver,
			DriverVersion:       hostVer,
			ModuleSHA256:        sha256Hex(nvKO),
			AdaPlacement:        true,
			AdaSlot:             true,
			VFCount:             buildPlan.NeedVFCount,
			VFCountCfg:          buildPlan.VFCountCfg,
			DisplayIdx39:        buildPlan.KeepBootDisplay,
			LiveMigration:       buildPlan.LiveMigration,
			DCUnlocks:           buildPlan.DCUnlocks,
			BlackwellMIG:        buildPlan.BlackwellMIG,
			HetShortfall:        buildPlan.HetShortfall,
			OpenCScheduler:      buildPlan.SkipBinaryScheduler,
			P2P:                 buildPlan.P2P,
			GrCaps:              devices.NeedsGrCaps(hostVer),
			TypeTableRows:       TypeTableRowsForMajor(580),
			PatchSpecHash:       ComputePatchSpecHash(buildPlan),
			SourcePatchesSHA256: buildSrcHash,
			ClientAccept:        true,
			LinuxPkgVersion:     guestVer,
		}
		if err := saveBuildRecord(h, rec, kver); err != nil {
			t.Fatalf("saveBuildRecord: %v", err)
		}

		// User runs `geforce-sriov setup` with default host_cuda=off, selecting only 1 GPU (p2p=off).
		setupCfg := config.Default()
		setupCfg.BDFs = []devices.BDF{adaBDF}
		setupCfg.HostCUDA = false
		res, err := Prepare(ctx, h, PrepareOptions{
			Config: setupCfg,
			Cards:  []CardInfo{{BDF: adaBDF, Device: adaDev, HWTotalVFs: 1}},
			Kernel: kver,
		})
		if err != nil {
			t.Fatalf("headerless Unraid Prepare(host_cuda=off) failed: %v", err)
		}
		if !res.AlreadyPrepared {
			t.Fatalf("expected AlreadyPrepared=true on headerless Unraid superset fast-path")
		}
		// Prebuilt nvidia-uvm.ko MUST NOT be pruned on Unraid so toggling host_cuda later works.
		if _, err := h.Stat(uvmPath); err != nil {
			t.Fatalf("prebuilt %s was pruned on Unraid: %v", uvmPath, err)
		}

		// Later, user toggles host_cuda=on without kernel headers -> still succeeds!
		setupCfg.HostCUDA = true
		res2, err := Prepare(ctx, h, PrepareOptions{
			Config: setupCfg,
			Cards:  []CardInfo{{BDF: adaBDF, Device: adaDev, HWTotalVFs: 1}},
			Kernel: kver,
		})
		if err != nil {
			t.Fatalf("headerless Unraid Prepare(host_cuda=on) after earlier off failed: %v", err)
		}
		if !res2.AlreadyPrepared {
			t.Fatalf("expected AlreadyPrepared=true when re-enabling host_cuda on Unraid")
		}
	})

	t.Run("universal_offbox_r620_bundle_matches_single_ampere_host_and_rejects_missing_features", func(t *testing.T) {
		h := sys.NewFakeHost()
		h.Kernel = kver
		h.AddFile("/etc/unraid-version", "version=\"7.0.1\"\n")
		r620Host := "620.73.01"
		r620Guest := "620.73.04"
		bwBDF, _ := devices.ParsePF("0000:05:00.0")
		bwDev, _ := devices.Lookup(0x2d04)

		nvKO := []byte("PREBUILT-UNIVERSAL-R620-KO")
		vfioKO := []byte("PREBUILT-UNIVERSAL-VFIO-KO")
		nvPath := "/lib/modules/" + kver + "/updates/dkms/nvidia.ko"
		vfioPath := "/lib/modules/" + kver + "/updates/dkms/nvidia-vgpu-vfio.ko"
		h.AddFileBytes(nvPath, nvKO, 0o644)
		h.AddFileBytes(vfioPath, vfioKO, 0o644)

		// Universal bundle synthesized with [Ada, Blackwell], HostCUDA=true, P2P=on, BlackwellMIG=true, VFCountCfg=true.
		uniCfg := config.Default()
		uniCfg.BDFs = []devices.BDF{adaBDF, bwBDF}
		uniCfg.HostCUDA = true
		uniCards := []CardInfo{
			{BDF: adaBDF, Device: adaDev, HWTotalVFs: 1},
			{BDF: bwBDF, Device: bwDev, HWTotalVFs: 1},
		}
		uniPlan := BuildPatchPlan(620, uniCards, uniCfg)
		uniSrcHash := computeSourcePatchesHashFor(false, true, false, true, true, true, true, false, r620Guest, nil)
		rec := config.BuildRecord{
			Kernel:              kver,
			DriverVersion:       r620Host,
			ModuleSHA256:        sha256Hex(nvKO),
			AdaPlacement:        true,
			AdaSlot:             true,
			VFCount:             uniPlan.NeedVFCount,
			VFCountCfg:          uniPlan.VFCountCfg,
			DisplayIdx39:        uniPlan.KeepBootDisplay,
			LiveMigration:       uniPlan.LiveMigration,
			DCUnlocks:           uniPlan.DCUnlocks,
			BlackwellMIG:        uniPlan.BlackwellMIG,
			HetShortfall:        uniPlan.HetShortfall,
			OpenCScheduler:      uniPlan.SkipBinaryScheduler,
			P2P:                 uniPlan.P2P,
			GrCaps:              devices.NeedsGrCaps(r620Host),
			TypeTableRows:       TypeTableRowsForMajor(620),
			PatchSpecHash:       ComputePatchSpecHash(uniPlan),
			SourcePatchesSHA256: uniSrcHash,
			ClientAccept:        true,
			LinuxPkgVersion:     r620Guest,
		}
		if err := saveBuildRecord(h, rec, kver); err != nil {
			t.Fatalf("saveBuildRecord: %v", err)
		}

		// Subset single-GPU Ampere host (VFCountCfg=false, BlackwellMIG=false, P2P=off, HostCUDA=false).
		ampCfg := config.Default()
		ampCfg.BDFs = []devices.BDF{ampBDF}
		ampCfg.VFs = 4
		res, err := Prepare(ctx, h, PrepareOptions{
			Config: ampCfg,
			Cards:  []CardInfo{{BDF: ampBDF, Device: ampDev, HWTotalVFs: 16}},
			Kernel: kver,
		})
		if err != nil {
			t.Fatalf("universal R620 bundle should satisfy single-Ampere headerless Unraid host: %v", err)
		}
		if !res.AlreadyPrepared {
			t.Fatalf("expected AlreadyPrepared=true")
		}

		// Negative control 1: requesting P2P=cross when bundle only has P2P=on must NOT match.
		crossCfg := config.Default()
		crossCfg.BDFs = []devices.BDF{adaBDF, bwBDF}
		crossCfg.P2P = config.P2PCross
		if _, err := Prepare(ctx, h, PrepareOptions{
			Config: crossCfg,
			Cards:  uniCards,
			Kernel: kver,
		}); err == nil {
			t.Fatalf("expected error when bundle P2P=on does not satisfy requested P2P=cross")
		}

		// Negative control 2: stale PatchSpecHash must NOT match even with AllowSuperset.
		staleRec := rec
		staleRec.PatchSpecHash = strings.Repeat("0", 64)
		if err := saveBuildRecord(h, staleRec, kver); err != nil {
			t.Fatalf("saveBuildRecord stale: %v", err)
		}
		if _, err := Prepare(ctx, h, PrepareOptions{
			Config: ampCfg,
			Cards:  []CardInfo{{BDF: ampBDF, Device: ampDev, HWTotalVFs: 16}},
			Kernel: kver,
		}); err == nil {
			t.Fatalf("expected error when PatchSpecHash is stale")
		}
	})
}

func TestBlindAuditB_P1_4_ExtractNVKMSTarXZEarlyErrorNoDeadlock(t *testing.T) {
	if _, err := exec.LookPath("xz"); err != nil {
		t.Skip("xz binary not available in PATH")
	}

	tmpDir := t.TempDir()
	buildTarXZ := func(t *testing.T, name string, writeEntries func(tw *tar.Writer)) string {
		t.Helper()
		var tarBuf bytes.Buffer
		tw := tar.NewWriter(&tarBuf)
		writeEntries(tw)
		if err := tw.Close(); err != nil {
			t.Fatalf("tar close: %v", err)
		}
		tarPath := filepath.Join(tmpDir, name+".tar")
		if err := os.WriteFile(tarPath, tarBuf.Bytes(), 0o600); err != nil {
			t.Fatalf("write tar: %v", err)
		}
		if out, err := exec.Command("xz", "-z", "-f", tarPath).CombinedOutput(); err != nil {
			t.Fatalf("xz compress failed: %v (%s)", err, string(out))
		}
		return tarPath + ".xz"
	}

	// Build a .tar.xz with an early rejected symlink followed by 512 KiB of data
	// (far exceeding Linux's 64 KiB pipe buffer). Before the fix, cmd.Wait() deadlocked.
	badArchive := buildTarXZ(t, "bad-symlink", func(tw *tar.Writer) {
		if err := tw.WriteHeader(&tar.Header{
			Name:     "open-gpu-kernel-modules/badlink",
			Typeflag: tar.TypeSymlink,
			Linkname: "/etc/passwd",
		}); err != nil {
			t.Fatalf("write symlink hdr: %v", err)
		}
		big := bytes.Repeat([]byte("A"), 512*1024)
		if err := tw.WriteHeader(&tar.Header{
			Name:     "open-gpu-kernel-modules/big.c",
			Typeflag: tar.TypeReg,
			Mode:     0o644,
			Size:     int64(len(big)),
		}); err != nil {
			t.Fatalf("write reg hdr: %v", err)
		}
		if _, err := tw.Write(big); err != nil {
			t.Fatalf("write reg data: %v", err)
		}
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	realHost := sys.NewRealHost("", "")
	err := extractNVKMSTarball(ctx, realHost, badArchive, filepath.Join(tmpDir, "out-bad"))
	if err == nil {
		t.Fatalf("expected symlink rejection error from extractNVKMSTarball")
	}
	if ctx.Err() != nil {
		t.Fatalf("extractNVKMSTarball deadlocked until context timeout: %v (err=%v)", ctx.Err(), err)
	}
	if !strings.Contains(err.Error(), "unsupported") && !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("unexpected error for symlink archive: %v", err)
	}

	// Valid .tar.xz extracts cleanly without SIGPIPE false-positive errors.
	goodArchive := buildTarXZ(t, "good", func(tw *tar.Writer) {
		body := []byte("/* valid nvkms source */\n")
		if err := tw.WriteHeader(&tar.Header{
			Name:     "open-gpu-kernel-modules/kernel-open/Makefile",
			Typeflag: tar.TypeReg,
			Mode:     0o644,
			Size:     int64(len(body)),
		}); err != nil {
			t.Fatalf("write reg hdr: %v", err)
		}
		if _, err := tw.Write(body); err != nil {
			t.Fatalf("write reg data: %v", err)
		}
	})
	goodOut := filepath.Join(tmpDir, "out-good")
	if err := extractNVKMSTarball(ctx, realHost, goodArchive, goodOut); err != nil {
		t.Fatalf("valid .tar.xz extraction failed: %v", err)
	}
	if got, err := os.ReadFile(filepath.Join(goodOut, "open-gpu-kernel-modules", "kernel-open", "Makefile")); err != nil || !strings.Contains(string(got), "valid nvkms") {
		t.Fatalf("extracted file mismatch: got=%q err=%v", string(got), err)
	}
}

func TestBlindAuditB_P2_3_DetectInstalledDriverVersionNumericOrder(t *testing.T) {
	h := sys.NewFakeHost()
	for _, ver := range []string{"580.95.02", "580.159.01"} {
		base := "/usr/src/nvidia-" + ver
		h.AddFile(base+"/Makefile", "all:\n")
		h.AddFile(base+"/Kbuild", "obj-m += nvidia.o\n")
		h.AddFile(base+"/nvidia/nv-kernel.o_binary", "ELF")
	}
	got, err := DetectInstalledDriverVersion(h)
	if err != nil {
		t.Fatalf("DetectInstalledDriverVersion: %v", err)
	}
	if got != "580.159.01" {
		t.Fatalf("DetectInstalledDriverVersion = %q, want 580.159.01 (numeric ordering)", got)
	}

	// Same check when both versions also have host plugins installed (no active plugin).
	h.AddFile("/usr/lib/x86_64-linux-gnu/libnvidia-vgpu.so.580.95.02", "PLUGIN")
	h.AddFile("/usr/lib/x86_64-linux-gnu/libnvidia-vgpu.so.580.159.01", "PLUGIN")
	got2, err := DetectInstalledDriverVersion(h)
	if err != nil {
		t.Fatalf("DetectInstalledDriverVersion(with plugins): %v", err)
	}
	if got2 != "580.159.01" {
		t.Fatalf("DetectInstalledDriverVersion(with plugins) = %q, want 580.159.01", got2)
	}
}

func TestBlindAuditB_Slice4_P2_3_InstallDKMSLivepatchNormalizesLiteralPackageVersion(t *testing.T) {
	h := sys.NewFakeHost()
	h.LookPaths["dkms"] = "/usr/sbin/dkms"
	srcRoot := "/usr/local/share/geforce-sriov"
	h.AddFile(srcRoot+"/kernel/geforce_sriov.c", "/* helper */\n")
	h.AddFile(srcRoot+"/kernel/Kbuild", "obj-m := geforce_sriov.o\n")
	h.AddFile(srcRoot+"/kernel/Makefile", "all:\n")
	h.AddFile(srcRoot+"/kernel/dkms.conf", "PACKAGE_NAME=\"geforce-sriov\"\nPACKAGE_VERSION=\"0.1.0\"\n")
	h.AddFile(srcRoot+"/include/gs_devices.h", "#define GS_H 1\n")

	if err := InstallDKMSLivepatch(context.Background(), h, srcRoot, "6.12.24-pve", false); err != nil {
		t.Fatalf("InstallDKMSLivepatch: %v", err)
	}
	stagedPath := "/usr/src/geforce-sriov-" + devices.Version + "/dkms.conf"
	got, err := h.ReadFile(stagedPath)
	if err != nil {
		t.Fatalf("read staged %s: %v", stagedPath, err)
	}
	wantLine := "PACKAGE_VERSION=\"" + devices.Version + "\""
	if !strings.Contains(string(got), wantLine) {
		t.Fatalf("staged dkms.conf missing %s:\n%s", wantLine, string(got))
	}
	if strings.Contains(string(got), "0.1.0") {
		t.Fatalf("staged dkms.conf retained stale literal version:\n%s", string(got))
	}
}
