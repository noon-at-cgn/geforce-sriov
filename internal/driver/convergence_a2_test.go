package driver

import (
	"bytes"
	"debug/elf"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/noon-at-cgn/geforce-sriov/internal/config"
	"github.com/noon-at-cgn/geforce-sriov/internal/devices"
	"github.com/noon-at-cgn/geforce-sriov/internal/elfpatch"
	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
)

// R-1 + F-08: Verify verifyPostLinkPatchedFunctions allows a patch site inside
// a function body to extend into contiguous trailing inter-function alignment
// NOP/INT3 padding up to the next STT_FUNC symbol (mirroring real R620 M9
// mig-vf-gi-fallback on _nv037056rm, Size=0x1e6, +10B alignment NOP padding),
// rejects non-padding or next-function overlap, disambiguates duplicate-name
// same-size functions in stockKO/builtKO, and resolves empty-Function sites by
// TextOffset instead of silently skipping them.
func TestVerifyPostLinkPatchedFunctions_TrailingNOPPaddingDuplicatesAndEmptyFunc(t *testing.T) {
	// 1. Exact R620 M9 _nv037056rm model:
	//    _nv037056rm: Value=0x1c0, Size=0x1e6 -> end=0x3a6
	//    alignment NOP padding: [0x3a6..0x3b0) = 66 2e 0f 1f 84 00 00 00 00 00 (10B)
	//    _nv037063rm: Value=0x3b0, Size=0x40
	//    M9 site: TextOffset=0x341, Width=0x6f -> end=0x3b0 (10 bytes past Value+Size)
	const (
		fnOff    = uint64(0x1c0)
		fnSize   = uint64(0x1e6)
		nextOff  = uint64(0x3b0)
		nextSize = uint64(0x40)
		siteOff  = uint64(0x341)
		siteLen  = uint64(0x6f)
	)
	alignNop10 := []byte{0x66, 0x2e, 0x0f, 0x1f, 0x84, 0x00, 0x00, 0x00, 0x00, 0x00}

	stockText := bytes.Repeat([]byte{0x90}, int(nextOff+nextSize))
	// Body of _nv037056rm
	stockText[fnOff] = 0x55
	stockText[fnOff+1] = 0x48
	stockText[fnOff+fnSize-1] = 0xc3
	// 10-byte alignment NOP padding [0x3a6..0x3b0)
	copy(stockText[fnOff+fnSize:nextOff], alignNop10)
	// Next function _nv037063rm
	stockText[nextOff] = 0x55
	stockText[nextOff+nextSize-1] = 0xc3

	oldSiteBytes := append([]byte(nil), stockText[siteOff:siteOff+siteLen]...)
	newSiteBytes := bytes.Repeat([]byte{0x41}, int(siteLen))
	newSiteBytes[len(newSiteBytes)-1] = 0xc3

	objText := append([]byte(nil), stockText...)
	copy(objText[siteOff:siteOff+siteLen], newSiteBytes)

	funcsObj := []testFuncSpec{
		{name: "_nv037056rm", off: fnOff, size: fnSize},
		{name: "_nv037063rm", off: nextOff, size: nextSize},
	}
	patchedObj := makeTestELFWithFuncs(t, objText, funcsObj, nil)
	stockKO := makeTestELFWithFuncs(t, stockText, funcsObj, nil)

	// Shift linked nvidia.ko .text by +0x400 (simulating open-C patches).
	const shift = uint64(0x400)
	koText := make([]byte, int(shift)+len(objText))
	copy(koText[shift:], objText)
	funcsKO := []testFuncSpec{
		{name: "os_free_mem", off: 0x0, size: 0x100},
		{name: "_nv037056rm", off: shift + fnOff, size: fnSize},
		{name: "_nv037063rm", off: shift + nextOff, size: nextSize},
	}
	linkedKO := makeTestELFWithFuncs(t, koText, funcsKO, nil)

	m9Sites := []PatchSite{{
		Name:       "mig-vf-gi-fallback",
		Function:   "_nv037056rm",
		TextOffset: siteOff,
		Width:      int(siteLen),
		Patched:    true,
		OldBytes:   oldSiteBytes,
		NewBytes:   newSiteBytes,
	}}

	if err := verifyPostLinkPatchedFunctions(patchedObj, linkedKO, stockKO, m9Sites); err != nil {
		t.Fatalf("R-1 regression: M9 trailing alignment NOP padding failed verification: %v", err)
	}

	// Corrupted byte inside the trailing 10-byte padding span MUST fail!
	badPadKOText := append([]byte(nil), koText...)
	badPadKOText[shift+fnOff+fnSize+5] ^= 0xff
	badPadKO := makeTestELFWithFuncs(t, badPadKOText, funcsKO, nil)
	if err := verifyPostLinkPatchedFunctions(patchedObj, badPadKO, stockKO, m9Sites); err == nil || !strings.Contains(err.Error(), "corrupted") {
		t.Fatalf("expected corruption failure inside trailing padding span, got: %v", err)
	}

	// Non-padding stock bytes past Value+Size MUST be rejected!
	nonPadOld := append([]byte(nil), oldSiteBytes...)
	nonPadOld[len(nonPadOld)-1] = 0x55 // push rbp (live code, not NOP/INT3)
	badOldSites := []PatchSite{{
		Name:       "mig-vf-gi-fallback",
		Function:   "_nv037056rm",
		TextOffset: siteOff,
		Width:      int(siteLen),
		Patched:    true,
		OldBytes:   nonPadOld,
		NewBytes:   newSiteBytes,
	}}
	if err := verifyPostLinkPatchedFunctions(patchedObj, linkedKO, stockKO, badOldSites); err == nil || !strings.Contains(err.Error(), "non-padding") {
		t.Fatalf("expected non-padding rejection for live code past symbol end, got: %v", err)
	}

	// Site extending past next STT_FUNC boundary MUST fail!
	overflowSites := []PatchSite{{
		Name:       "mig-overflow",
		Function:   "_nv037056rm",
		TextOffset: siteOff,
		Width:      int(siteLen) + 1,
		Patched:    true,
		OldBytes:   append(append([]byte(nil), oldSiteBytes...), 0x55),
		NewBytes:   append(append([]byte(nil), newSiteBytes...), 0x90),
	}}
	if err := verifyPostLinkPatchedFunctions(patchedObj, linkedKO, stockKO, overflowSites); err == nil || !strings.Contains(err.Error(), "next function boundary") {
		t.Fatalf("expected next-function boundary error, got: %v", err)
	}

	// 2. Duplicate-name, same-size _nv*rm functions where patched instance is index 1 (F-08):
	dup0 := bytes.Repeat([]byte{0x11}, 64)
	dup0[0] = 0x55
	dup0[63] = 0xc3
	dup1Stock := bytes.Repeat([]byte{0x22}, 64)
	dup1Stock[0] = 0x55
	dup1Stock[12] = 0x74
	dup1Stock[13] = 0x08
	dup1Stock[63] = 0xc3
	dup1Patched := append([]byte(nil), dup1Stock...)
	dup1Patched[12] = 0xeb
	dup1Patched[13] = 0x08

	dupStockText := make([]byte, 0x200)
	copy(dupStockText[0x20:], dup0)
	copy(dupStockText[0x80:], dup1Stock)
	dupObjText := make([]byte, 0x200)
	copy(dupObjText[0x20:], dup0)
	copy(dupObjText[0x80:], dup1Patched)
	dupKOText := make([]byte, 0x400)
	copy(dupKOText[0x120:], dup0)
	copy(dupKOText[0x180:], dup1Patched)

	dupObj := makeTestELFWithFuncs(t, dupObjText, []testFuncSpec{
		{name: "_nv039515rm", off: 0x20, size: 64},
		{name: "_nv039515rm", off: 0x80, size: 64},
	}, nil)
	dupStock := makeTestELFWithFuncs(t, dupStockText, []testFuncSpec{
		{name: "_nv039515rm", off: 0x20, size: 64},
		{name: "_nv039515rm", off: 0x80, size: 64},
	}, nil)
	dupKO := makeTestELFWithFuncs(t, dupKOText, []testFuncSpec{
		{name: "_nv039515rm", off: 0x120, size: 64},
		{name: "_nv039515rm", off: 0x180, size: 64},
	}, nil)

	dupSites := []PatchSite{{
		Name:       "dup-site",
		Function:   "_nv039515rm",
		TextOffset: 0x80 + 12,
		Width:      2,
		Patched:    true,
		OldBytes:   []byte{0x74, 0x08},
		NewBytes:   []byte{0xeb, 0x08},
	}}
	if err := verifyPostLinkPatchedFunctions(dupObj, dupKO, dupStock, dupSites); err != nil {
		t.Fatalf("F-08 regression: duplicate-name same-size function at index 1 failed: %v", err)
	}

	// 3. Empty s.Function MUST be resolved by TextOffset, never silently skipped (F-08):
	emptyFnSites := []PatchSite{{
		Name:       "unlabeled-site",
		Function:   "",
		TextOffset: 0x80 + 12,
		Width:      2,
		Patched:    true,
		OldBytes:   []byte{0x74, 0x08},
		NewBytes:   []byte{0xeb, 0x08},
	}}
	if err := verifyPostLinkPatchedFunctions(dupObj, dupKO, dupStock, emptyFnSites); err != nil {
		t.Fatalf("empty-Function site resolution failed on valid ELF: %v", err)
	}
	badDupKOText := append([]byte(nil), dupKOText...)
	badDupKOText[0x180+12] = 0x74 // revert patch
	badDupKO := makeTestELFWithFuncs(t, badDupKOText, []testFuncSpec{
		{name: "_nv039515rm", off: 0x120, size: 64},
		{name: "_nv039515rm", off: 0x180, size: 64},
	}, nil)
	if err := verifyPostLinkPatchedFunctions(dupObj, badDupKO, dupStock, emptyFnSites); err == nil || !strings.Contains(err.Error(), "corrupted") {
		t.Fatalf("empty-Function site was silently skipped instead of catching corruption: %v", err)
	}

	// Unanchored empty-Function site outside all STT_FUNC symbols MUST fail closed.
	unanchoredSites := []PatchSite{{
		Name:       "orphan-site",
		Function:   "",
		TextOffset: 0x04, // before first STT_FUNC at 0x20
		Width:      2,
		Patched:    true,
		NewBytes:   []byte{0xeb, 0x08},
	}}
	if err := verifyPostLinkPatchedFunctions(dupObj, dupKO, dupStock, unanchoredSites); err == nil || !strings.Contains(err.Error(), "no containing STT_FUNC") {
		t.Fatalf("expected fail-closed error for unanchored empty-Function site, got: %v", err)
	}
}

// Empirical R-1 gate: patch real R620 nv-kernel.o_binary (when
// GEFORCE_SRIOV_TEST_CORPUS_DIR is set) with full Blackwell MIG (including M9
// mig-vf-gi-fallback on _nv037056rm) and verify verifyPostLinkPatchedFunctions passes.
func TestVerifyPostLinkPatchedFunctions_RealR620BlackwellMIGCorpus(t *testing.T) {
	corpusDir := strings.TrimSpace(os.Getenv("GEFORCE_SRIOV_TEST_CORPUS_DIR"))
	if corpusDir == "" {
		t.Skip("set GEFORCE_SRIOV_TEST_CORPUS_DIR to run offline proof against local R620 nv-kernel.o_binary")
	}
	candidates := []string{
		filepath.Join(corpusDir, "x620", "kernel", "nvidia", "nv-kernel.o_binary"),
		filepath.Join(corpusDir, "trees", "NVIDIA-Linux-x86_64-620.73.04-grid", "kernel", "nvidia", "nv-kernel.o_binary"),
	}
	var stockRaw []byte
	var err error
	for _, p := range candidates {
		stockRaw, err = os.ReadFile(p)
		if err == nil {
			break
		}
	}
	if err != nil {
		t.Skipf("real R620 nv-kernel.o_binary not present under %s: %v", corpusDir, err)
	}

	res, err := elfpatch.PatchObject(stockRaw, elfpatch.PatchPlan{
		Major:           620,
		KeepBootDisplay: true,
		LiveMigration:   true,
		DCUnlocks:       true,
		BlackwellMIG:    true,
		HetShortfall:    true,
		P2P:             elfpatch.P2PCross,
	})
	if err != nil {
		t.Fatalf("elfpatch.PatchObject(real R620 BlackwellMIG) failed: %v", err)
	}

	var sites []PatchSite
	var sawM9 bool
	for _, s := range res.Sites {
		if s.Name == "mig-vf-gi-fallback" {
			sawM9 = true
		}
		sites = append(sites, PatchSite{
			Name:       s.Name,
			Function:   s.Function,
			FileOffset: s.FileOffset,
			TextOffset: s.TextOffset,
			Width:      s.Width,
			Patched:    s.Patched,
			OldBytes:   s.OldBytes,
			NewBytes:   s.NewBytes,
		})
	}
	if !sawM9 {
		t.Fatalf("expected real R620 BlackwellMIG plan to include mig-vf-gi-fallback (M9)")
	}
	if err := verifyPostLinkPatchedFunctions(res.Data, res.Data, stockRaw, sites); err != nil {
		t.Fatalf("verifyPostLinkPatchedFunctions failed on real R620 BlackwellMIG corpus: %v", err)
	}
}

// F-03: Verify buildAndInstallHelperDirect builds inside a clean temp directory
// (never dirtying /usr/src/<pkg>-<ver>), removes stale sibling extensions,
// RebuildHelperModulesForKernel works with and without dkms (respecting
// needPLM and Clang/LLVM kernel toolchains), and renderKernelHookScript is
// valid POSIX sh with Clang/LLVM detection, clean temp build, atomic install,
// and zero unsubstituted %s placeholders.
func TestRebuildHelperModulesForKernel_DirectAndDKMS(t *testing.T) {
	kver := "6.12.5-cachyos"
	ver := devices.Version
	lpSrc := "/usr/src/" + DKMSModuleName + "-" + ver
	plmSrc := "/usr/src/" + DKMSPLMModuleName + "-" + ver

	// 1. Direct kbuild (no dkms) with Clang+LLD kernel, stale sibling .ko, and needPLM=true.
	fh := sys.NewFakeHost()
	fh.Kernel = kver
	fh.LookPaths["xz"] = "/usr/bin/xz"
	fh.LookPaths["llvm-objdump"] = "/usr/bin/llvm-objdump"
	fh.AddFile("/lib/modules/"+kver+"/build/Makefile", "all:\n")
	fh.AddFile("/lib/modules/"+kver+"/build/.config", "CONFIG_CC_IS_CLANG=y\nCONFIG_LD_IS_LLD=y\n")
	fh.AddFile("/lib/modules/"+kver+"/extra/nvidia.ko.xz", "STOCK-NV-XZ")
	// Pre-existing stale uncompressed .ko sibling that must be pruned when .ko.xz installs.
	fh.AddFile("/lib/modules/"+kver+"/extra/geforce_sriov.ko", "STALE-UNCOMPRESSED")

	fh.AddFile(lpSrc+"/geforce_sriov.c", "/* lp */\n")
	fh.AddFile(lpSrc+"/Kbuild", "obj-m := geforce_sriov.o\n")
	fh.AddFile(lpSrc+"/Makefile", "modules:\n")
	fh.AddFile(lpSrc+"/dkms.conf", "PACKAGE_VERSION=\""+ver+"\"\n")
	fh.AddFile(lpSrc+"/gs_devices.h", "/* devices */\n")

	fh.AddFile(plmSrc+"/main.c", "/* plm */\n")
	fh.AddFile(plmSrc+"/Kbuild", "obj-m := geforce_sriov_plm.o\n")
	fh.AddFile(plmSrc+"/Makefile", "modules:\n")
	fh.AddFile(plmSrc+"/dkms.conf", "PACKAGE_VERSION=\""+ver+"\"\n")

	var makeDirs []string
	var sawClangLLD int
	var depmodCalls int
	fh.ExecEnvHandler = func(env []string, dir, name string, args []string) (sys.ExecResult, error) {
		switch name {
		case "make":
			makeDirs = append(makeDirs, dir)
			joined := strings.Join(args, " ")
			if strings.Contains(joined, "LLVM=1") && strings.Contains(joined, "CC=clang") && strings.Contains(joined, "LD=ld.lld") {
				sawClangLLD++
			}
			if strings.Contains(dir, DKMSPLMModuleName) {
				fh.AddFileBytes(filepath.Join(dir, "geforce_sriov_plm.ko"), []byte("BUILT-PLM"), 0o644)
			} else {
				fh.AddFileBytes(filepath.Join(dir, "geforce_sriov.ko"), []byte("BUILT-LP"), 0o644)
			}
			return sys.ExecResult{ExitCode: 0}, nil
		case "xz", "/usr/bin/xz":
			if len(args) > 0 {
				fh.AddFileBytes(args[len(args)-1]+".xz", []byte("\xfd7zXZ\x00\x00\x01XZ"), 0o644)
			}
			return sys.ExecResult{ExitCode: 0}, nil
		case "depmod":
			depmodCalls++
			return sys.ExecResult{ExitCode: 0}, nil
		}
		return sys.ExecResult{ExitCode: 0}, nil
	}
	fh.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
		return fh.ExecEnvHandler(nil, "", name, args)
	}

	var logs []string
	err := RebuildHelperModulesForKernel(fh, kver, true, func(format string, a ...any) {
		logs = append(logs, format)
	})
	if err != nil {
		t.Fatalf("RebuildHelperModulesForKernel(direct, needPLM=true): %v", err)
	}
	if len(makeDirs) != 2 {
		t.Fatalf("expected 2 make invocations (lp + plm), got %d (%v)", len(makeDirs), makeDirs)
	}
	for _, d := range makeDirs {
		if d == lpSrc || d == plmSrc {
			t.Fatalf("direct kbuild dirtied %s in place instead of building in a clean temp dir", d)
		}
		if _, err := fh.Stat(d); err == nil {
			t.Fatalf("temp build dir %s was not cleaned up after build", d)
		}
	}
	if _, err := fh.Stat(filepath.Join(lpSrc, "geforce_sriov.ko")); err == nil {
		t.Fatalf("source dir %s must not contain build artifact geforce_sriov.ko", lpSrc)
	}
	if sawClangLLD != 2 {
		t.Fatalf("expected Clang+LLD make args on both builds, got %d", sawClangLLD)
	}
	if depmodCalls != 2 {
		t.Fatalf("expected depmod -a called twice, got %d", depmodCalls)
	}
	// Stale uncompressed .ko sibling must have been replaced by .ko.xz!
	if _, err := fh.Stat("/lib/modules/" + kver + "/extra/geforce_sriov.ko"); err == nil {
		t.Fatalf("stale sibling geforce_sriov.ko was not pruned when installing .ko.xz")
	}
	if _, err := fh.Stat("/lib/modules/" + kver + "/extra/geforce_sriov.ko.xz"); err != nil {
		t.Fatalf("expected geforce_sriov.ko.xz installed: %v", err)
	}
	if _, err := fh.Stat("/lib/modules/" + kver + "/extra/geforce_sriov_plm.ko.xz"); err != nil {
		t.Fatalf("expected geforce_sriov_plm.ko.xz installed: %v", err)
	}

	// 2. needPLM=false must skip geforce_sriov_plm even if /usr/src/geforce-sriov-plm-* exists.
	makeDirs = nil
	if err := RebuildHelperModulesForKernel(fh, kver, false, nil); err != nil {
		t.Fatalf("RebuildHelperModulesForKernel(direct, needPLM=false): %v", err)
	}
	if len(makeDirs) != 1 || strings.Contains(makeDirs[0], DKMSPLMModuleName) {
		t.Fatalf("expected only geforce_sriov rebuilt when needPLM=false, got makeDirs=%v", makeDirs)
	}

	// 3. DKMS path: invokes dkms add/build/install with -k kver.
	fhDKMS := sys.NewFakeHost()
	fhDKMS.Kernel = kver
	fhDKMS.LookPaths["dkms"] = "/usr/sbin/dkms"
	fhDKMS.AddFile(lpSrc+"/Makefile", "modules:\n")
	fhDKMS.AddFile(plmSrc+"/Makefile", "modules:\n")
	var dkmsCmds []string
	fhDKMS.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
		if name == "dkms" {
			dkmsCmds = append(dkmsCmds, strings.Join(args, " "))
		}
		return sys.ExecResult{ExitCode: 0}, nil
	}
	if err := RebuildHelperModulesForKernel(fhDKMS, kver, true, nil); err != nil {
		t.Fatalf("RebuildHelperModulesForKernel(dkms): %v", err)
	}
	if len(dkmsCmds) != 6 {
		t.Fatalf("expected 6 dkms commands (add/build/install x2), got %d: %v", len(dkmsCmds), dkmsCmds)
	}
	joinedDKMS := strings.Join(dkmsCmds, "\n")
	if !strings.Contains(joinedDKMS, "build --force -m geforce-sriov -v "+ver+" -k "+kver) ||
		!strings.Contains(joinedDKMS, "install --force -m geforce-sriov-plm -v "+ver+" -k "+kver) {
		t.Fatalf("unexpected dkms commands:\n%s", joinedDKMS)
	}

	// 4. Rendered shell kernel hook script checks: zero missing/stray %s placeholders, Clang/LLVM, mktemp, atomic stage, failure else, valid sh -n.
	script := renderKernelHookScript("/usr/local/bin")
	if strings.Contains(script, "%!s(") || strings.Contains(script, "$h_pkg-%s") {
		t.Fatalf("renderKernelHookScript contains unsubstituted fmt placeholder:\n%s", script)
	}
	for _, want := range []string{
		"CONFIG_CC_IS_CLANG",
		"CONFIG_LD_IS_LLD",
		"mktemp -d",
		`h_stage="$h_dst.tmp.$$"`,
		`mv -f "$h_stage" "$h_dst"`,
		`helper module $h_mod build failed`,
	} {
		if !strings.Contains(script, want) {
			t.Fatalf("renderKernelHookScript missing %q", want)
		}
	}
	if shBin, err := exec.LookPath("sh"); err == nil {
		cmd := exec.Command(shBin, "-n")
		cmd.Stdin = strings.NewReader(script)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("renderKernelHookScript failed sh -n syntax check: %v\n%s", err, string(out))
		}
	}
}

// F-06: Verify SyncModprobe emits NVreg_DynamicPowerManagement=0 whenever
// cfg.D3ColdOff is true OR any selected GPU has Device.Laptop == true, and
// omits it for desktop-only GPUs with D3ColdOff == false.
func TestSyncModprobe_LaptopAndD3ColdOffEmitsDisableDPM(t *testing.T) {
	bdf, _ := devices.ParsePF("0000:01:00.0")
	laptopDev := devices.Entry(0x249c) // GeForce RTX 3080 Laptop GPU
	if !laptopDev.Laptop {
		t.Fatalf("expected 0x249c to be a catalog laptop GPU")
	}
	desktopDev := devices.Entry(0x2783) // GeForce RTX 4070 SUPER
	if desktopDev.Laptop {
		t.Fatalf("expected 0x2783 to be a desktop GPU")
	}

	// 1. Explicit cfg.D3ColdOff=true on desktop card emits NVreg_DynamicPowerManagement=0.
	fh1 := sys.NewFakeHost()
	cfg1 := config.Default()
	cfg1.BDFs = []devices.BDF{bdf}
	cfg1.D3ColdOff = true
	if _, err := SyncModprobe(fh1, cfg1, CardInfo{BDF: bdf, Device: desktopDev}); err != nil {
		t.Fatalf("SyncModprobe(D3ColdOff=true): %v", err)
	}
	got1, _ := fh1.ReadFile(ModprobeNvidiaPath)
	if !strings.Contains(string(got1), NvidiaDisableDPMLine) {
		t.Fatalf("expected %q when cfg.D3ColdOff=true, got:\n%s", strings.TrimSpace(NvidiaDisableDPMLine), string(got1))
	}

	// 2. Selected laptop GPU with cfg.D3ColdOff=false still emits NVreg_DynamicPowerManagement=0.
	fh2 := sys.NewFakeHost()
	cfg2 := config.Default()
	cfg2.BDFs = []devices.BDF{bdf}
	cfg2.D3ColdOff = false
	if _, err := SyncModprobe(fh2, cfg2, CardInfo{BDF: bdf, Device: laptopDev}); err != nil {
		t.Fatalf("SyncModprobe(Laptop=true): %v", err)
	}
	got2, _ := fh2.ReadFile(ModprobeNvidiaPath)
	if !strings.Contains(string(got2), NvidiaDisableDPMLine) {
		t.Fatalf("expected %q when selected GPU is laptop, got:\n%s", strings.TrimSpace(NvidiaDisableDPMLine), string(got2))
	}

	// 3. Desktop GPU with cfg.D3ColdOff=false omits NVreg_DynamicPowerManagement=0.
	fh3 := sys.NewFakeHost()
	cfg3 := config.Default()
	cfg3.BDFs = []devices.BDF{bdf}
	cfg3.D3ColdOff = false
	if _, err := SyncModprobe(fh3, cfg3, CardInfo{BDF: bdf, Device: desktopDev}); err != nil {
		t.Fatalf("SyncModprobe(desktop): %v", err)
	}
	got3, _ := fh3.ReadFile(ModprobeNvidiaPath)
	if strings.Contains(string(got3), "NVreg_DynamicPowerManagement") {
		t.Fatalf("did not expect NVreg_DynamicPowerManagement on desktop host with D3ColdOff=false, got:\n%s", string(got3))
	}

	// Sanity check helper function isInterFunctionPadding for all NOP forms.
	for _, tc := range []struct {
		name string
		pad  []byte
		want bool
	}{
		{"1B-nop", []byte{0x90, 0x90}, true},
		{"int3", []byte{0xcc, 0xcc}, true},
		{"2B-66-nop", []byte{0x66, 0x90}, true},
		{"10B-gas-nop", []byte{0x66, 0x2e, 0x0f, 0x1f, 0x84, 0x00, 0x00, 0x00, 0x00, 0x00}, true},
		{"live-push-rbp", []byte{0x55}, false},
	} {
		if got := isInterFunctionPadding(tc.pad, elf.EM_X86_64); got != tc.want {
			t.Errorf("isInterFunctionPadding(%s) = %v, want %v", tc.name, got, tc.want)
		}
	}
}
