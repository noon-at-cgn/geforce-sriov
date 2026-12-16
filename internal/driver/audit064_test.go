// SPDX-License-Identifier: MIT

package driver

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/noon-at-cgn/geforce-sriov/internal/config"
	"github.com/noon-at-cgn/geforce-sriov/internal/devices"
	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
)

func TestAudit064_P0_1_SyncModprobeFallbackPreservesStaticBar1Rsvd(t *testing.T) {
	adaBDF, _ := devices.ParsePF("0000:03:00.0")
	bwBDF, _ := devices.ParsePF("0000:04:00.0")

	cfg := config.Default()
	cfg.BDFs = []devices.BDF{adaBDF, bwBDF}
	cfg.P2P = config.P2PCross

	// 1. Fresh host with FBTotalMiB=0, no type-table, no vgpud.env, BIOS ReBAR 16 GiB on RTX 5060 Ti:
	//    SyncModprobe MUST fall back to catalog VRAM and emit RMIncreaseRsvdMemorySizeMB=113.
	fhCatalog := sys.NewFakeHost()
	cardsZero := []CardInfo{
		{BDF: adaBDF, Device: devices.Entry(0x2783), BAR1Size: uint64(16) << 30}, // 12G VRAM, 16G BAR1 -> 0
		{BDF: bwBDF, Device: devices.Entry(0x2d04), BAR1Size: uint64(16) << 30},  // 16G VRAM, 16G BAR1 -> 113
	}
	if _, err := SyncModprobe(fhCatalog, cfg, cardsZero...); err != nil {
		t.Fatalf("SyncModprobe(catalog fallback): %v", err)
	}
	reg, err := fhCatalog.ReadFile(ModprobeRegistryPath)
	if err != nil {
		t.Fatalf("read %s: %v", ModprobeRegistryPath, err)
	}
	wantClause := `pci=0000:04:00.0;RMForceStaticBar1=1;RMIncreaseRsvdMemorySizeMB=113;RMPcieP2PType=1`
	if !strings.Contains(string(reg), wantClause) {
		t.Fatalf("expected %q via catalog VRAM fallback, got:\n%s", wantClause, string(reg))
	}
	wantAdaClause := `pci=0000:03:00.0;RmRcWatchdog=0;RMDisableScrubOnFree=1`
	if !strings.Contains(string(reg), wantAdaClause) {
		t.Fatalf("expected headless Ada clause %q without static BAR1 bump, got:\n%s", wantAdaClause, string(reg))
	}
	if strings.Count(string(reg), "RMIncreaseRsvdMemorySizeMB") != 1 {
		t.Fatalf("12G Ada with 16G BAR1 should not get static BAR1 bump (want exactly 1 RMIncreaseRsvdMemorySizeMB), got:\n%s", string(reg))
	}

	// 2. Unlisted GPU with persisted type-table / vgpud.env record and FBTotalMiB=0:
	//    SyncModprobe resolves VRAM from type-table and vgpud.env.
	fhTT := sys.NewFakeHost()
	fhTT.AddFileBytes(config.TypeTableRecordPath, config.FormatTypeTableRecord(config.TypeTableRecord{
		CardMemoryGiB: map[devices.BDF]int{bwBDF: 16},
	}), 0o644)
	unlistedCards := []CardInfo{
		{BDF: adaBDF, Device: devices.Entry(0x2783), BAR1Size: uint64(16) << 30},
		{BDF: bwBDF, Device: devices.Entry(0x2d99), BAR1Size: uint64(16) << 30}, // unlisted Blackwell
	}
	if _, err := SyncModprobe(fhTT, cfg, unlistedCards...); err != nil {
		t.Fatalf("SyncModprobe(type-table fallback): %v", err)
	}
	regTT, _ := fhTT.ReadFile(ModprobeRegistryPath)
	if !strings.Contains(string(regTT), wantClause) {
		t.Fatalf("expected %q via type-table fallback, got:\n%s", wantClause, string(regTT))
	}

	fhEnv := sys.NewFakeHost()
	fhEnv.AddFile(config.VGPUDEnvPath, "GEFORCE_SRIOV_SUBSYSTEM_0000_04_00_0=0x1010\n") // 16 GiB
	if _, err := SyncModprobe(fhEnv, cfg, unlistedCards...); err != nil {
		t.Fatalf("SyncModprobe(vgpud.env fallback): %v", err)
	}
	regEnv, _ := fhEnv.ReadFile(ModprobeRegistryPath)
	if !strings.Contains(string(regEnv), wantClause) {
		t.Fatalf("expected %q via vgpud.env fallback, got:\n%s", wantClause, string(regEnv))
	}
}

func TestAudit064_P1_4_PruneDesktopHostLibsKeepsCUDA(t *testing.T) {
	fh := sys.NewFakeHost()
	cudaData := []byte("cuda-lib-bytes")
	icdData := []byte(`{"ICD":{"library_path":"libGLX_nvidia.so.0"}}`)
	eglData := []byte(`{"file_format_version":"1.0.0"}`)
	xorgData := []byte(`Section "OutputClass"`)

	cudaPath := "/usr/lib/x86_64-linux-gnu/libcuda.so.580.159.03"
	icdPath := "/usr/share/vulkan/icd.d/nvidia_icd.json"
	eglPath := "/usr/share/glvnd/egl_vendor.d/10_nvidia.json"
	xorgPath := "/usr/share/X11/xorg.conf.d/10-nvidia-drm-outputclass.conf"

	fh.AddFileBytes(cudaPath, cudaData, 0o755)
	fh.AddFileBytes(icdPath, icdData, 0o644)
	fh.AddFileBytes(eglPath, eglData, 0o644)
	fh.AddFileBytes(xorgPath, xorgData, 0o644)

	sha := func(b []byte) string {
		s := sha256.Sum256(b)
		return hex.EncodeToString(s[:])
	}
	manifest := strings.Join([]string{
		"f " + sha(cudaData) + " " + cudaPath,
		"f " + sha(icdData) + " " + icdPath,
		"f " + sha(eglData) + " " + eglPath,
		"f " + sha(xorgData) + " " + xorgPath,
	}, "\n") + "\n"
	fh.AddFile("/var/lib/geforce-sriov/nvlibs-manifest", manifest)

	var res NVLibsResult
	if err := PruneDesktopHostLibs(context.Background(), fh, &res); err != nil {
		t.Fatalf("PruneDesktopHostLibs: %v", err)
	}
	if _, err := fh.Stat(cudaPath); err != nil {
		t.Fatalf("expected CUDA lib %s preserved, err=%v", cudaPath, err)
	}
	for _, gone := range []string{icdPath, eglPath, xorgPath} {
		if _, err := fh.Stat(gone); err == nil {
			t.Fatalf("expected desktop-only file %s pruned", gone)
		}
	}
}

func TestAudit064_P1_5_MultiVersionDKMSEnumerationAndPruning(t *testing.T) {
	fh := sys.NewFakeHost()
	fh.LookPaths["dkms"] = "/usr/sbin/dkms"
	for _, dir := range []string{
		"/var/lib/dkms/geforce-sriov/0.6.0",
		"/var/lib/dkms/geforce-sriov/0.6.3",
		"/var/lib/dkms/geforce-sriov/0.6.4",
		"/var/lib/dkms/geforce-sriov/kernel-6.17.0-x86_64", // symlink/kernel dir must be ignored
		"/usr/src/geforce-sriov-0.6.1",
		"/usr/src/geforce-sriov-plm-0.6.2", // must NOT match geforce-sriov
		"/var/lib/dkms/geforce-sriov-plm/0.6.3",
	} {
		_ = fh.MkdirAll(dir, 0o755)
	}

	pciVers := InstalledDKMSVersions(fh, DKMSModuleName)
	wantPCI := "0.6.0,0.6.1,0.6.3,0.6.4"
	if strings.Join(pciVers, ",") != wantPCI {
		t.Fatalf("InstalledDKMSVersions(geforce-sriov) = %v, want [%s]", pciVers, wantPCI)
	}
	plmVers := InstalledDKMSVersions(fh, DKMSPLMModuleName)
	wantPLM := "0.6.2,0.6.3"
	if strings.Join(plmVers, ",") != wantPLM {
		t.Fatalf("InstalledDKMSVersions(geforce-sriov-plm) = %v, want [%s]", plmVers, wantPLM)
	}

	var removed []string
	fh.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
		if name == "dkms" && len(args) >= 3 && args[0] == "remove" {
			removed = append(removed, args[1])
		}
		return sys.ExecResult{}, nil
	}

	PruneOldDKMSVersions(context.Background(), fh, DKMSModuleName, "0.6.4")
	gotRemoved := strings.Join(removed, ",")
	if !strings.Contains(gotRemoved, "geforce-sriov/0.6.0") ||
		!strings.Contains(gotRemoved, "geforce-sriov/0.6.1") ||
		!strings.Contains(gotRemoved, "geforce-sriov/0.6.3") ||
		strings.Contains(gotRemoved, "geforce-sriov/0.6.4") ||
		strings.Contains(gotRemoved, "geforce-sriov-plm") {
		t.Fatalf("PruneOldDKMSVersions removed = %v", removed)
	}
	if _, err := fh.Stat("/usr/src/geforce-sriov-0.6.1"); err == nil {
		t.Fatal("expected /usr/src/geforce-sriov-0.6.1 removed")
	}
	if _, err := fh.Stat("/usr/src/geforce-sriov-plm-0.6.2"); err != nil {
		t.Fatal("expected /usr/src/geforce-sriov-plm-0.6.2 untouched when pruning geforce-sriov")
	}
}

func TestAudit064_P2_4_PacmanRetryDetectsInPlaceKernelReinstall(t *testing.T) {
	script := renderKernelHookScript("/usr/local/bin")
	if !strings.Contains(script, "needs_rebuild()") || !strings.Contains(script, "module_sha256=") {
		t.Fatalf("kernel hook script missing needs_rebuild digest check:\n%s", script)
	}

	// Execute the generated needs_rebuild shell function directly against a temp root
	// verifying intact module -> return 1 (skip), overwritten module -> return 0 (rebuild).
	tmp := t.TempDir()
	kver := "6.18.1-arch1-1"
	modDir := filepath.Join(tmp, "lib", "modules", kver, "updates", "dkms")
	stateDir := filepath.Join(tmp, "state")
	if err := os.MkdirAll(modDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(stateDir, "driver-builds"), 0o755); err != nil {
		t.Fatal(err)
	}
	origBytes := []byte("patched-nvidia-ko")
	origSum := sha256.Sum256(origBytes)
	origHex := hex.EncodeToString(origSum[:])
	modPath := filepath.Join(modDir, "nvidia.ko")
	if err := os.WriteFile(modPath, origBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	recContent := "kernel=" + kver + "\nmodule_sha256=" + origHex + "\n"
	if err := os.WriteFile(filepath.Join(stateDir, "driver-builds", kver), []byte(recContent), 0o644); err != nil {
		t.Fatal(err)
	}

	// Extract needs_rebuild() body from renderKernelHookScript and point /lib/modules to tmp/lib/modules.
	start := strings.Index(script, "needs_rebuild()")
	end := strings.Index(script, "if [ \"$kernel\" = --retry ]")
	if start < 0 || end <= start {
		t.Fatalf("could not slice needs_rebuild from hook script")
	}
	fnBody := strings.ReplaceAll(script[start:end], "/lib/modules", filepath.Join(tmp, "lib", "modules"))

	runCheck := func() int {
		cmd := exec.Command("sh", "-c", "state='"+stateDir+"'; current='"+kver+"'\n"+fnBody+"\nneeds_rebuild '"+kver+"'")
		err := cmd.Run()
		if err == nil {
			return 0
		}
		if ee, ok := err.(*exec.ExitError); ok {
			return ee.ExitCode()
		}
		t.Fatalf("exec error: %v", err)
		return -1
	}

	if rc := runCheck(); rc != 1 {
		t.Fatalf("intact nvidia.ko: needs_rebuild returned %d, want 1 (skip)", rc)
	}

	// Overwrite nvidia.ko (simulating Arch pacman -S linux in-place reinstall).
	if err := os.WriteFile(modPath, []byte("stock-reinstalled-nvidia-ko"), 0o644); err != nil {
		t.Fatal(err)
	}
	if rc := runCheck(); rc != 0 {
		t.Fatalf("overwritten nvidia.ko: needs_rebuild returned %d, want 0 (rebuild)", rc)
	}

	// Remove nvidia.ko completely (simulating kernel package replacing /lib/modules/$k).
	if err := os.Remove(modPath); err != nil {
		t.Fatal(err)
	}
	if rc := runCheck(); rc != 0 {
		t.Fatalf("missing nvidia.ko: needs_rebuild returned %d, want 0 (rebuild)", rc)
	}
}
