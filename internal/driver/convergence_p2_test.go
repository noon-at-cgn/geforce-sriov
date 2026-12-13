package driver

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Track 3 P2-1: renderKernelHookScript's needs_rebuild() must return 0 (rebuild)
// when kernel-hook-failed/<kver> exists OR when a non-DKMS host has staged helper
// sources (/usr/src/geforce-sriov-* or /usr/src/geforce-sriov-plm-*) whose module
// is missing from /lib/modules/<kver>/, even when nvidia.ko* SHA-256 matches.
func TestKernelHookNeedsRebuild_FailedMarkerAndMissingNonDKMSHelper(t *testing.T) {
	script := renderKernelHookScript("/usr/local/bin")
	if strings.Contains(script, "%!") {
		t.Fatalf("renderKernelHookScript contains unsubstituted fmt verb:\n%s", script)
	}

	tmp := t.TempDir()
	scriptPath := filepath.Join(tmp, "geforce-sriov-kernel-hook")
	if err := os.WriteFile(scriptPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("sh", "-n", scriptPath).CombinedOutput(); err != nil {
		t.Fatalf("sh -n failed on renderKernelHookScript: %v\n%s", err, string(out))
	}
	if sc, err := exec.LookPath("shellcheck"); err == nil {
		if out, err := exec.Command(sc, "-S", "warning", scriptPath).CombinedOutput(); err != nil {
			t.Fatalf("shellcheck failed on renderKernelHookScript: %v\n%s", err, string(out))
		}
	}

	kver := "6.12.10-non-dkms"
	stateDir := filepath.Join(tmp, "state")
	failedDir := filepath.Join(stateDir, "kernel-hook-failed")
	modExtra := filepath.Join(tmp, "lib", "modules", kver, "extra")
	usrSrc := filepath.Join(tmp, "usr", "src")
	for _, d := range []string{filepath.Join(stateDir, "driver-builds"), failedDir, modExtra, usrSrc} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	nvBytes := []byte("patched-nvidia-ko-bytes")
	if err := os.WriteFile(filepath.Join(modExtra, "nvidia.ko"), nvBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	rec := "kernel=" + kver + "\nmodule_sha256=" + sha256Hex(nvBytes) + "\n"
	if err := os.WriteFile(filepath.Join(stateDir, "driver-builds", kver), []byte(rec), 0o644); err != nil {
		t.Fatal(err)
	}

	// Stage geforce-sriov helper source + installed module.
	helperSrc := filepath.Join(usrSrc, "geforce-sriov-0.6.4")
	if err := os.MkdirAll(helperSrc, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(helperSrc, "Makefile"), []byte("all:\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	helperKO := filepath.Join(modExtra, "geforce_sriov.ko")
	if err := os.WriteFile(helperKO, []byte("helper-ko"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Build a minimal PATH without dkms so needs_rebuild runs the non-DKMS helper check.
	binDir := filepath.Join(tmp, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, tool := range []string{"sh", "sed", "head", "sha256sum", "awk", "od", "tr"} {
		if p, err := exec.LookPath(tool); err == nil {
			_ = os.Symlink(p, filepath.Join(binDir, tool))
		}
	}

	fnStart := strings.Index(script, "needs_rebuild() {")
	fnEnd := strings.Index(script[fnStart:], "\n}\n")
	if fnStart < 0 || fnEnd < 0 {
		t.Fatalf("could not extract needs_rebuild() from hook script")
	}
	needsFn := script[fnStart : fnStart+fnEnd+2]
	needsFn = strings.ReplaceAll(needsFn, "/lib/modules/", filepath.Join(tmp, "lib", "modules")+"/")
	needsFn = strings.ReplaceAll(needsFn, "/usr/src/", usrSrc+"/")

	runCheck := func() int {
		harness := "PATH=" + shellSingleQuote(binDir) + "\n" +
			"state=" + shellSingleQuote(stateDir) + "\n" +
			"failed=" + shellSingleQuote(failedDir) + "\n" +
			"current=" + shellSingleQuote(kver) + "\n" +
			needsFn + "\nneeds_rebuild " + shellSingleQuote(kver) + "\n"
		cmd := exec.Command("sh", "-c", harness)
		err := cmd.Run()
		if err == nil {
			return 0
		}
		if ee, ok := err.(*exec.ExitError); ok {
			return ee.ExitCode()
		}
		t.Fatalf("sh invocation error: %v", err)
		return -1
	}

	// 1. Intact nvidia.ko + intact geforce_sriov.ko + no failed marker -> 1 (up to date).
	if rc := runCheck(); rc != 1 {
		t.Fatalf("intact nvidia.ko + helper: needs_rebuild returned %d, want 1", rc)
	}

	// 2. Failed marker present -> 0 (retry required even if nvidia.ko matches!).
	failedMarker := filepath.Join(failedDir, kver)
	if err := os.WriteFile(failedMarker, []byte("helper rebuild failed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if rc := runCheck(); rc != 0 {
		t.Fatalf("failed marker present: needs_rebuild returned %d, want 0", rc)
	}
	if err := os.Remove(failedMarker); err != nil {
		t.Fatal(err)
	}

	// 3. Non-DKMS helper module missing while /usr/src/geforce-sriov-* is staged -> 0 (rebuild required).
	if err := os.Remove(helperKO); err != nil {
		t.Fatal(err)
	}
	if rc := runCheck(); rc != 0 {
		t.Fatalf("missing non-DKMS geforce_sriov.ko: needs_rebuild returned %d, want 0", rc)
	}
	if err := os.WriteFile(helperKO, []byte("helper-ko"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 4. Staged /usr/src/geforce-sriov-plm-* without installed geforce_sriov_plm.ko* -> 0 (rebuild required).
	plmSrc := filepath.Join(usrSrc, "geforce-sriov-plm-0.6.4")
	if err := os.MkdirAll(plmSrc, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(plmSrc, "Makefile"), []byte("all:\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if rc := runCheck(); rc != 0 {
		t.Fatalf("missing non-DKMS geforce_sriov_plm.ko: needs_rebuild returned %d, want 0", rc)
	}

	// 5. Installing compressed geforce_sriov_plm.ko.xz satisfies the check -> 1 (up to date).
	if err := os.WriteFile(filepath.Join(modExtra, "geforce_sriov_plm.ko.xz"), []byte("plm-ko-xz"), 0o644); err != nil {
		t.Fatal(err)
	}
	if rc := runCheck(); rc != 1 {
		t.Fatalf("both helpers present: needs_rebuild returned %d, want 1", rc)
	}
}
