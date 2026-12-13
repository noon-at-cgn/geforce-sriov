package driver

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/noon-at-cgn/geforce-sriov/internal/config"
	"github.com/noon-at-cgn/geforce-sriov/internal/devices"
	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
)

const (
	DKMSModuleName    = "geforce-sriov"
	DKMSPLMModuleName = "geforce-sriov-plm"

	KernelHookBinName       = "geforce-sriov-kernel-hook"
	PostinstHookPath        = "/etc/kernel/postinst.d/geforce-sriov"
	HeaderPostinstPath      = "/etc/kernel/header_postinst.d/geforce-sriov"
	AptConfHookPath         = "/etc/apt/apt.conf.d/99geforce-sriov"
	KernelInstallHook       = "/etc/kernel/install.d/45-geforce-sriov.install"
	LegacyKernelInstallHook = "/etc/kernel/install.d/90-geforce-sriov.install"
	PacmanHookPath          = "/etc/pacman.d/hooks/80-geforce-sriov.hook"
	LegacyPacmanHookPath    = "/etc/pacman.d/hooks/90-geforce-sriov.hook"
	ZypperCommitHookPath    = "/usr/lib/zypp/plugins/commit/geforce-sriov"
)

// KernelHookResult summarizes which distro kernel hooks were installed.
type KernelHookResult struct {
	Installed []string
	Warnings  []string
}

// InstallDKMSLivepatch stages kernel/{geforce_sriov.c,Kbuild,Makefile,dkms.conf}
// and include/gs_devices.h into /usr/src/geforce-sriov-<version> and builds/installs
// the geforce_sriov PCI helper module (pci_bus_set_ops(), no CONFIG_LIVEPATCH
// required) via DKMS. When any staged source file changes or force is true,
// --force is passed to dkms build and dkms install so an already-installed
// module for the same version is rebuilt and replaced instead of silently kept.
func InstallDKMSLivepatch(ctx context.Context, h sys.Host, srcRoot, kernelRelease string, force bool) error {
	ver := devices.Version
	dstDir := h.RootPath("usr", "src", DKMSModuleName+"-"+ver)
	if err := h.MkdirAll(dstDir, 0o755); err != nil {
		return fmt.Errorf("create DKMS source dir %s: %w", dstDir, err)
	}

	hdrSrc := filepath.Join(srcRoot, "include", "gs_devices.h")
	if _, err := h.Stat(hdrSrc); err != nil {
		if alt := filepath.Join(srcRoot, "kernel", "gs_devices.h"); func() bool { _, e := h.Stat(alt); return e == nil }() {
			hdrSrc = alt
		}
	}
	files := []struct {
		src string
		dst string
	}{
		{filepath.Join(srcRoot, "kernel", "geforce_sriov.c"), filepath.Join(dstDir, "geforce_sriov.c")},
		{filepath.Join(srcRoot, "kernel", "Kbuild"), filepath.Join(dstDir, "Kbuild")},
		{filepath.Join(srcRoot, "kernel", "Makefile"), filepath.Join(dstDir, "Makefile")},
		{filepath.Join(srcRoot, "kernel", "dkms.conf"), filepath.Join(dstDir, "dkms.conf")},
		{hdrSrc, filepath.Join(dstDir, "gs_devices.h")},
	}

	changed := false
	for _, f := range files {
		data, err := h.ReadFile(f.src)
		if err != nil {
			return fmt.Errorf("read PCI helper module source %s: %w", f.src, err)
		}
		if filepath.Base(f.dst) == "dkms.conf" {
			data = normalizeDKMSConfVersion(data, ver)
		}
		existing, readErr := h.ReadFile(f.dst)
		if readErr != nil || !bytes.Equal(existing, data) {
			changed = true
			if err := h.AtomicWriteFile(f.dst, data, 0o644); err != nil {
				return fmt.Errorf("write %s: %w", f.dst, err)
			}
		}
	}

	if _, err := h.LookPath("dkms"); err != nil {
		return buildAndInstallHelperDirect(ctx, h, dstDir, "geforce_sriov", DKMSModuleName, ver, kernelRelease)
	}

	// dkms add is idempotent when already added (exit 3 / "already in the tree").
	addRes, err := h.Run(ctx, "dkms", "add", "-m", DKMSModuleName, "-v", ver)
	if (err != nil || addRes.ExitCode != 0) && !strings.Contains(strings.ToLower(addRes.Stderr+addRes.Stdout), "already") {
		return fmt.Errorf("dkms add %s/%s failed: %v (%s)", DKMSModuleName, ver, err, strings.TrimSpace(addRes.Stderr))
	}

	buildArgs := []string{"build"}
	installArgs := []string{"install"}
	if changed || force {
		buildArgs = append(buildArgs, "--force")
		installArgs = append(installArgs, "--force")
	}
	buildArgs = append(buildArgs, "-m", DKMSModuleName, "-v", ver)
	installArgs = append(installArgs, "-m", DKMSModuleName, "-v", ver)
	if kernelRelease != "" {
		buildArgs = append(buildArgs, "-k", kernelRelease)
		installArgs = append(installArgs, "-k", kernelRelease)
	}

	if bRes, err := h.Run(ctx, "dkms", buildArgs...); err != nil || bRes.ExitCode != 0 {
		return fmt.Errorf("dkms build %s/%s failed: %v (%s)", DKMSModuleName, ver, err, strings.TrimSpace(bRes.Stderr))
	}
	if iRes, err := h.Run(ctx, "dkms", installArgs...); err != nil || iRes.ExitCode != 0 {
		return fmt.Errorf("dkms install %s/%s failed: %v (%s)", DKMSModuleName, ver, err, strings.TrimSpace(iRes.Stderr))
	}
	if err := signInstalledHelperModuleIfMOK(ctx, h, kernelRelease, "geforce_sriov"); err != nil {
		return err
	}
	PruneOldDKMSVersions(ctx, h, DKMSModuleName, ver)
	return nil
}

// InstallDKMSPLMHelper stages kernel-plm/{*.c,*.h,Kbuild,Makefile,dkms.conf}
// into /usr/src/geforce-sriov-plm-<version> and builds/installs the
// geforce_sriov_plm SEC2 PLM helper module via DKMS. When any staged source
// file changes or force is true, --force is passed to dkms build and dkms
// install so an already-installed module for the same version is rebuilt.
func InstallDKMSPLMHelper(ctx context.Context, h sys.Host, srcRoot, kernelRelease string, force bool) error {
	ver := devices.Version
	srcDir := filepath.Join(srcRoot, "kernel-plm")
	if _, err := h.Stat(filepath.Join(srcDir, "main.c")); err != nil {
		return fmt.Errorf("SEC2 PLM helper source %s/main.c not found: %w", srcDir, err)
	}

	entries, err := h.ReadDir(srcDir)
	if err != nil {
		return fmt.Errorf("read SEC2 PLM helper source dir %s: %w", srcDir, err)
	}
	var names []string
	hasFile := make(map[string]bool)
	for _, de := range entries {
		if de.IsDir() {
			continue
		}
		name := de.Name()
		if isDKMSPLMSourceFile(name) {
			names = append(names, name)
			hasFile[name] = true
		}
	}
	for _, req := range []string{"main.c", "Kbuild", "Makefile", "dkms.conf"} {
		if !hasFile[req] {
			return fmt.Errorf("SEC2 PLM helper source %s is missing required file %s", srcDir, req)
		}
	}
	sort.Strings(names)

	dstDir := h.RootPath("usr", "src", DKMSPLMModuleName+"-"+ver)
	if err := h.MkdirAll(dstDir, 0o755); err != nil {
		return fmt.Errorf("create DKMS source dir %s: %w", dstDir, err)
	}

	changed := false
	for _, name := range names {
		srcPath := filepath.Join(srcDir, name)
		dstPath := filepath.Join(dstDir, name)
		data, err := h.ReadFile(srcPath)
		if err != nil {
			return fmt.Errorf("read SEC2 PLM helper source %s: %w", srcPath, err)
		}
		if name == "dkms.conf" {
			data = normalizeDKMSConfVersion(data, ver)
		}
		existing, readErr := h.ReadFile(dstPath)
		if readErr != nil || !bytes.Equal(existing, data) {
			changed = true
			if err := h.AtomicWriteFile(dstPath, data, 0o644); err != nil {
				return fmt.Errorf("write %s: %w", dstPath, err)
			}
		}
	}

	if _, err := h.LookPath("dkms"); err != nil {
		return buildAndInstallHelperDirect(ctx, h, dstDir, "geforce_sriov_plm", DKMSPLMModuleName, ver, kernelRelease)
	}

	// dkms add is idempotent when already added (exit 3 / "already in the tree").
	addRes, err := h.Run(ctx, "dkms", "add", "-m", DKMSPLMModuleName, "-v", ver)
	if (err != nil || addRes.ExitCode != 0) && !strings.Contains(strings.ToLower(addRes.Stderr+addRes.Stdout), "already") {
		return fmt.Errorf("dkms add %s/%s failed: %v (%s)", DKMSPLMModuleName, ver, err, strings.TrimSpace(addRes.Stderr))
	}

	buildArgs := []string{"build"}
	installArgs := []string{"install"}
	if changed || force {
		buildArgs = append(buildArgs, "--force")
		installArgs = append(installArgs, "--force")
	}
	buildArgs = append(buildArgs, "-m", DKMSPLMModuleName, "-v", ver)
	installArgs = append(installArgs, "-m", DKMSPLMModuleName, "-v", ver)
	if kernelRelease != "" {
		buildArgs = append(buildArgs, "-k", kernelRelease)
		installArgs = append(installArgs, "-k", kernelRelease)
	}

	if bRes, err := h.Run(ctx, "dkms", buildArgs...); err != nil || bRes.ExitCode != 0 {
		return fmt.Errorf("dkms build %s/%s failed: %v (%s)", DKMSPLMModuleName, ver, err, strings.TrimSpace(bRes.Stderr))
	}
	if iRes, err := h.Run(ctx, "dkms", installArgs...); err != nil || iRes.ExitCode != 0 {
		return fmt.Errorf("dkms install %s/%s failed: %v (%s)", DKMSPLMModuleName, ver, err, strings.TrimSpace(iRes.Stderr))
	}
	if err := signInstalledHelperModuleIfMOK(ctx, h, kernelRelease, "geforce_sriov_plm"); err != nil {
		return err
	}
	PruneOldDKMSVersions(ctx, h, DKMSPLMModuleName, ver)
	return nil
}

// RebuildHelperModulesForKernel rebuilds staged helper modules (geforce_sriov,
// and geforce_sriov_plm when needPLM is true) for kver using DKMS if present or
// direct kbuild fallback if dkms is absent. Only modules with staged sources
// under /usr/src/<pkg>-<ver> are rebuilt.
func RebuildHelperModulesForKernel(h sys.Host, kver string, needPLM bool, logf func(string, ...any)) error {
	ctx := context.Background()
	kver = strings.TrimSpace(kver)
	if kver == "" {
		var err error
		kver, err = h.KernelRelease()
		if err != nil || strings.TrimSpace(kver) == "" {
			return fmt.Errorf("target kernel release is unknown for helper module rebuild")
		}
	}

	type helperSpec struct {
		pkg string
		mod string
	}
	specs := []helperSpec{{pkg: DKMSModuleName, mod: "geforce_sriov"}}
	if needPLM {
		specs = append(specs, helperSpec{pkg: DKMSPLMModuleName, mod: "geforce_sriov_plm"})
	}

	_, dkmsErr := h.LookPath("dkms")
	hasDKMS := dkmsErr == nil

	for _, sp := range specs {
		ver, srcDir, ok := findStagedHelperSource(h, sp.pkg)
		if !ok {
			continue
		}
		if hasDKMS {
			if logf != nil {
				logf("Rebuilding %s (%s/%s) for kernel %s via DKMS...", sp.mod, sp.pkg, ver, kver)
			}
			addRes, err := h.Run(ctx, "dkms", "add", "-m", sp.pkg, "-v", ver)
			if (err != nil || addRes.ExitCode != 0) && !strings.Contains(strings.ToLower(addRes.Stderr+addRes.Stdout), "already") {
				return fmt.Errorf("dkms add %s/%s failed: %v (%s)", sp.pkg, ver, err, strings.TrimSpace(addRes.Stderr))
			}
			if bRes, err := h.Run(ctx, "dkms", "build", "--force", "-m", sp.pkg, "-v", ver, "-k", kver); err != nil || bRes.ExitCode != 0 {
				return fmt.Errorf("dkms build %s/%s for %s failed: %v (%s)", sp.pkg, ver, kver, err, strings.TrimSpace(bRes.Stderr))
			}
			if iRes, err := h.Run(ctx, "dkms", "install", "--force", "-m", sp.pkg, "-v", ver, "-k", kver); err != nil || iRes.ExitCode != 0 {
				return fmt.Errorf("dkms install %s/%s for %s failed: %v (%s)", sp.pkg, ver, kver, err, strings.TrimSpace(iRes.Stderr))
			}
			if err := signInstalledHelperModuleIfMOK(ctx, h, kver, sp.mod); err != nil {
				return err
			}
			continue
		}
		if logf != nil {
			logf("Rebuilding %s (%s/%s) for kernel %s via direct kbuild...", sp.mod, sp.pkg, ver, kver)
		}
		if err := buildAndInstallHelperDirect(ctx, h, srcDir, sp.mod, sp.pkg, ver, kver); err != nil {
			return err
		}
	}
	return nil
}

// signInstalledHelperModuleIfMOK signs every installed copy of modName for
// kernelRelease with the discovered MOK keypair when UEFI Secure Boot is
// enabled (decompressing .ko.zst/.ko.xz/.ko.gz -> sign-file -> recompress ->
// atomic replace -> depmod -a). When Secure Boot is disabled it is a clean
// no-op. Fails closed if MOK keys, sign-file, or the installed module are
// missing or if signing/recompression/depmod fails.
func signInstalledHelperModuleIfMOK(ctx context.Context, h sys.Host, kernelRelease, modName string) error {
	sb := CheckSecureBootAndLockdown(h)
	if !sb.SecureBootEnabled {
		return nil
	}
	if !sb.HasMOKKeys {
		return fmt.Errorf("sign %s: %s", modName, sb.Diagnostic())
	}
	kver := strings.TrimSpace(kernelRelease)
	if kver == "" {
		var err error
		kver, err = h.KernelRelease()
		if err != nil || strings.TrimSpace(kver) == "" {
			return fmt.Errorf("sign %s: target kernel release is unknown", modName)
		}
	}

	type modMatch struct {
		path string
		ext  string
	}
	var matches []modMatch
	for _, dir := range ModuleSearchDirs {
		for _, ext := range ModuleExtensions {
			cand := h.RootPath("lib", "modules", kver, dir, modName+ext)
			if fi, err := h.Stat(cand); err == nil && fi.Mode().IsRegular() {
				matches = append(matches, modMatch{path: cand, ext: ext})
			}
		}
	}
	if len(matches) == 0 {
		return fmt.Errorf("sign %s for %s: installed module not found under /lib/modules/%s", modName, kver, kver)
	}

	tmpDir, err := makeModCodecTempDir(h)
	if err != nil {
		return fmt.Errorf("sign %s for %s: %w", modName, kver, err)
	}
	defer func() { _ = h.RemoveAll(tmpDir) }()

	for idx, m := range matches {
		rawKO, err := ReadDecompressedModule(ctx, h, m.path, m.ext)
		if err != nil {
			return fmt.Errorf("sign %s for %s: decompress %s: %w", modName, kver, m.path, err)
		}
		tmpKO := filepath.Join(tmpDir, fmt.Sprintf("%s-%d.ko", modName, idx))
		if err := h.WriteFile(tmpKO, rawKO, 0o600); err != nil {
			return fmt.Errorf("sign %s for %s: stage %s: %w", modName, kver, tmpKO, err)
		}
		if _, err := SignKernelModuleIfMOK(h, kver, tmpKO); err != nil {
			return fmt.Errorf("sign %s for %s: %w", modName, kver, err)
		}
		outBytes, err := CompressModuleForExt(ctx, h, tmpKO, m.ext)
		if err != nil {
			return fmt.Errorf("sign %s for %s: recompress %s: %w", modName, kver, m.path, err)
		}
		if err := h.AtomicWriteFile(m.path, outBytes, 0o644); err != nil {
			return fmt.Errorf("sign %s for %s: write %s: %w", modName, kver, m.path, err)
		}
	}
	if depRes, err := h.Run(ctx, "depmod", "-a", kver); err != nil || depRes.ExitCode != 0 {
		return fmt.Errorf("sign %s for %s: depmod -a %s failed: %v (%s)", modName, kver, kver, err, strings.TrimSpace(depRes.Stderr))
	}
	return nil
}

func findStagedHelperSource(h sys.Host, pkg string) (ver, srcDir string, ok bool) {
	curDir := h.RootPath("usr", "src", pkg+"-"+devices.Version)
	if _, err := h.Stat(filepath.Join(curDir, "Makefile")); err == nil {
		return devices.Version, curDir, true
	}
	versions := InstalledDKMSVersions(h, pkg)
	for i := len(versions) - 1; i >= 0; i-- {
		cand := h.RootPath("usr", "src", pkg+"-"+versions[i])
		if _, err := h.Stat(filepath.Join(cand, "Makefile")); err == nil {
			return versions[i], cand, true
		}
	}
	return "", "", false
}

func copyHelperSourceDir(h sys.Host, srcDir, dstDir string) error {
	entries, err := h.ReadDir(srcDir)
	if err != nil {
		return fmt.Errorf("read helper source dir %s: %w", srcDir, err)
	}
	if err := h.MkdirAll(dstDir, 0o755); err != nil {
		return fmt.Errorf("create temp build dir %s: %w", dstDir, err)
	}
	for _, de := range entries {
		if de.IsDir() {
			continue
		}
		name := de.Name()
		if !isDKMSPLMSourceFile(name) {
			continue
		}
		data, err := h.ReadFile(filepath.Join(srcDir, name))
		if err != nil {
			return fmt.Errorf("read helper source %s: %w", filepath.Join(srcDir, name), err)
		}
		if err := h.WriteFile(filepath.Join(dstDir, name), data, 0o644); err != nil {
			return fmt.Errorf("stage helper source %s: %w", filepath.Join(dstDir, name), err)
		}
	}
	return nil
}

// buildAndInstallHelperDirect builds and installs a helper kernel module
// (geforce_sriov or geforce_sriov_plm) directly via kbuild inside a clean
// temporary directory when dkms is not installed (for example on
// RHEL/Rocky/Alma without EPEL). Matches the host's module compression
// (including XZ CRC32), removes stale sibling extensions, and runs depmod -a.
func buildAndInstallHelperDirect(ctx context.Context, h sys.Host, srcDir, modName, dkmsName, ver, kernelRelease string) error {
	kver := strings.TrimSpace(kernelRelease)
	if kver == "" {
		var err error
		kver, err = h.KernelRelease()
		if err != nil || strings.TrimSpace(kver) == "" {
			return fmt.Errorf("dkms not found in PATH and target kernel release is unknown; install dkms or kernel headers")
		}
	}
	kdir := h.RootPath("lib", "modules", kver, "build")
	if _, err := h.Stat(filepath.Join(kdir, "Makefile")); err != nil {
		return fmt.Errorf("dkms not found in PATH and kernel headers are missing at /lib/modules/%s/build; install kernel headers or dkms", kver)
	}

	var buildDir string
	if _, isReal := h.(*sys.RealHost); isReal {
		var err error
		buildDir, err = os.MkdirTemp("", dkmsName+"-build-*")
		if err != nil {
			return fmt.Errorf("create temp build dir for %s: %w", modName, err)
		}
	} else {
		buildDir = h.RootPath("tmp", fmt.Sprintf("%s-build-%d", dkmsName, h.Now().UnixNano()))
	}
	defer func() { _ = h.RemoveAll(buildDir) }()

	if err := copyHelperSourceDir(h, srcDir, buildDir); err != nil {
		return fmt.Errorf("stage clean build dir for %s: %w", modName, err)
	}

	tc := DetectKernelToolchain(h, kdir)
	makeArgs := []string{"KDIR=" + kdir, "KVER=" + kver}
	makeArgs = append(makeArgs, tc.MakeArgs()...)
	makeArgs = append(makeArgs, "modules")
	if res, err := h.RunWithEnv(ctx, nil, buildDir, "make", makeArgs...); err != nil || res.ExitCode != 0 {
		return fmt.Errorf("direct kbuild for %s (%s) failed: %v (%s)", modName, kver, err, strings.TrimSpace(res.Stderr))
	}

	builtKO := filepath.Join(buildDir, modName+".ko")
	if _, err := h.Stat(builtKO); err != nil {
		return fmt.Errorf("direct kbuild for %s succeeded but %s is missing: %w", modName, builtKO, err)
	}
	if _, err := SignKernelModuleIfMOK(h, kver, builtKO); err != nil {
		return fmt.Errorf("sign %s for %s: %w", modName, kver, err)
	}

	destDir := h.RootPath("lib", "modules", kver, "extra")
	destExt := ".ko"
	if existingPath, existingExt := FindInstalledModule(h, kver, modName); existingPath != "" {
		destDir = filepath.Dir(existingPath)
		if existingExt != "" {
			destExt = existingExt
		}
	}
	if _, nvExt := FindInstalledModule(h, kver, "nvidia"); nvExt != "" {
		destExt = nvExt
	}

	if err := h.MkdirAll(destDir, 0o755); err != nil {
		return fmt.Errorf("create module destination %s: %w", destDir, err)
	}
	compressedKO, err := CompressModuleForExt(ctx, h, builtKO, destExt)
	if err != nil {
		return fmt.Errorf("prepare %s%s: %w", modName, destExt, err)
	}
	dst := filepath.Join(destDir, modName+destExt)
	if err := h.AtomicWriteFile(dst, compressedKO, 0o644); err != nil {
		return fmt.Errorf("install %s: %w", dst, err)
	}
	for _, otherExt := range ModuleExtensions {
		if otherExt == destExt {
			continue
		}
		stale := filepath.Join(destDir, modName+otherExt)
		if _, err := h.Lstat(stale); err == nil {
			_ = h.Remove(stale)
		}
	}
	if depRes, err := h.Run(ctx, "depmod", "-a", kver); err != nil || depRes.ExitCode != 0 {
		return fmt.Errorf("depmod -a %s failed: %v (%s)", kver, err, strings.TrimSpace(depRes.Stderr))
	}
	PruneOldDKMSVersions(ctx, h, dkmsName, ver)
	return nil
}

// InstalledDKMSVersions enumerates every installed or staged version of modName
// under /var/lib/dkms/<modName>/ and /usr/src/<modName>-*, sorted ascending.
func InstalledDKMSVersions(h sys.Host, modName string) []string {
	seen := make(map[string]bool)
	var out []string
	add := func(v string) {
		v = strings.TrimSpace(v)
		if v == "" || strings.HasPrefix(v, ".") || strings.HasPrefix(v, "kernel-") || seen[v] {
			return
		}
		seen[v] = true
		out = append(out, v)
	}

	dkmsDir := h.RootPath("var", "lib", "dkms", modName)
	if entries, err := h.ReadDir(dkmsDir); err == nil {
		for _, de := range entries {
			if !de.IsDir() {
				continue
			}
			add(de.Name())
		}
	}

	prefix := modName + "-"
	usrSrc := h.RootPath("usr", "src")
	if entries, err := h.ReadDir(usrSrc); err == nil {
		for _, de := range entries {
			name := de.Name()
			if !strings.HasPrefix(name, prefix) {
				continue
			}
			// Guard against "geforce-sriov-" matching "geforce-sriov-plm-<ver>".
			if modName == DKMSModuleName && strings.HasPrefix(name, DKMSPLMModuleName+"-") {
				continue
			}
			add(strings.TrimPrefix(name, prefix))
		}
	}

	sort.Strings(out)
	return out
}

// PruneOldDKMSVersions removes every DKMS registration and /usr/src tree for
// modName whose version differs from keepVer so upgrades never strand older
// versions in DKMS.
func PruneOldDKMSVersions(ctx context.Context, h sys.Host, modName, keepVer string) {
	_, dkmsErr := h.LookPath("dkms")
	hasDKMS := dkmsErr == nil
	for _, oldVer := range InstalledDKMSVersions(h, modName) {
		if oldVer == keepVer {
			continue
		}
		if hasDKMS {
			_, _ = h.Run(ctx, "dkms", "remove", modName+"/"+oldVer, "--all")
		}
		_ = h.RemoveAll(h.RootPath("usr", "src", modName+"-"+oldVer))
	}
}

// RemoveAllDKMSModuleVersions removes every installed version of modName
// (always including devices.Version) from DKMS and deletes its /usr/src trees.
func RemoveAllDKMSModuleVersions(ctx context.Context, h sys.Host, modName string) error {
	versions := InstalledDKMSVersions(h, modName)
	hasCur := false
	for _, v := range versions {
		if v == devices.Version {
			hasCur = true
			break
		}
	}
	if !hasCur {
		versions = append(versions, devices.Version)
	}
	_, dkmsErr := h.LookPath("dkms")
	hasDKMS := dkmsErr == nil
	var firstErr error
	for _, v := range versions {
		if hasDKMS {
			_, _ = h.Run(ctx, "dkms", "remove", modName+"/"+v, "--all")
		}
		if err := h.RemoveAll(h.RootPath("usr", "src", modName+"-"+v)); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// RemoveDKMSPLMHelper removes every installed geforce-sriov-plm DKMS module
// version across all kernels and deletes /usr/src/geforce-sriov-plm-*.
func RemoveDKMSPLMHelper(ctx context.Context, h sys.Host) error {
	return RemoveAllDKMSModuleVersions(ctx, h, DKMSPLMModuleName)
}

func isDKMSPLMSourceFile(name string) bool {
	if name == "Kbuild" || name == "Makefile" || name == "dkms.conf" {
		return true
	}
	return strings.HasSuffix(name, ".c") || strings.HasSuffix(name, ".h")
}

func normalizeDKMSConfVersion(data []byte, ver string) []byte {
	text := strings.ReplaceAll(string(data), "@VERSION@", ver)
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		if strings.HasPrefix(strings.TrimSpace(line), "PACKAGE_VERSION=") {
			lines[i] = fmt.Sprintf("PACKAGE_VERSION=%q", ver)
		}
	}
	return []byte(strings.Join(lines, "\n"))
}

// InstallKernelHooks installs /usr/local/bin/geforce-sriov-kernel-hook (or
// <binDir>/geforce-sriov-kernel-hook) plus the distribution-appropriate hooks
// for Debian/Proxmox (postinst.d, header_postinst.d, apt.conf.d), Fedora/systemd
// (kernel-install), and Arch (pacman).
func InstallKernelHooks(h sys.Host, binDir string) (*KernelHookResult, error) {
	if binDir == "" {
		binDir = "/usr/local/bin"
	}
	res := &KernelHookResult{}
	hookScript := renderKernelHookScript(binDir)

	// Always install the helper script beside the CLI binary.
	helperLogical := filepath.Join(binDir, KernelHookBinName)
	helperFull := h.RootPath(strings.TrimPrefix(helperLogical, "/"))
	if err := h.MkdirAll(filepath.Dir(helperFull), 0o755); err != nil {
		return nil, fmt.Errorf("create %s: %w", filepath.Dir(helperFull), err)
	}
	if err := h.AtomicWriteFile(helperFull, []byte(hookScript), 0o755); err != nil {
		return nil, fmt.Errorf("write %s: %w", helperFull, err)
	}
	res.Installed = append(res.Installed, helperLogical)

	hasPostinst := false
	isOpenSUSE := sys.IsOpenSUSE(h)
	for _, logical := range []string{PostinstHookPath, HeaderPostinstPath} {
		dirFull := h.RootPath(strings.TrimPrefix(filepath.Dir(logical), "/"))
		fi, err := h.Stat(dirFull)
		if (err != nil || !fi.IsDir()) && logical == PostinstHookPath && isOpenSUSE {
			if mkErr := h.MkdirAll(dirFull, 0o755); mkErr == nil {
				fi, err = h.Stat(dirFull)
			}
		}
		if err == nil && fi.IsDir() {
			full := h.RootPath(strings.TrimPrefix(logical, "/"))
			if err := h.AtomicWriteFile(full, []byte(hookScript), 0o755); err != nil {
				return nil, fmt.Errorf("write %s: %w", full, err)
			}
			res.Installed = append(res.Installed, logical)
			if logical == PostinstHookPath {
				hasPostinst = true
			}
		}
	}

	if hasPostinst {
		aptDir := h.RootPath("etc", "apt", "apt.conf.d")
		if fi, err := h.Stat(aptDir); err == nil && fi.IsDir() {
			aptFull := h.RootPath(strings.TrimPrefix(AptConfHookPath, "/"))
			if err := h.AtomicWriteFile(aptFull, []byte(aptHookSnippet()), 0o644); err != nil {
				return nil, fmt.Errorf("write %s: %w", aptFull, err)
			}
			res.Installed = append(res.Installed, AptConfHookPath)
		}
	}

	// Fedora / systemd kernel-install (independent of postinst.d; priority 45
	// runs after 40-dkms.install and before 50-dracut.install).
	etcKI := h.RootPath("etc", "kernel", "install.d")
	usrKI := h.RootPath("usr", "lib", "kernel", "install.d")
	_, errEtc := h.Stat(etcKI)
	_, errUsr := h.Stat(usrKI)
	if errEtc == nil || errUsr == nil {
		if err := h.MkdirAll(etcKI, 0o755); err != nil {
			return nil, fmt.Errorf("create %s: %w", etcKI, err)
		}
		kiFull := h.RootPath(strings.TrimPrefix(KernelInstallHook, "/"))
		if err := h.AtomicWriteFile(kiFull, []byte(kernelInstallSnippet(helperLogical)), 0o755); err != nil {
			return nil, fmt.Errorf("write %s: %w", kiFull, err)
		}
		res.Installed = append(res.Installed, KernelInstallHook)
	}
	legacyKI := h.RootPath(strings.TrimPrefix(LegacyKernelInstallHook, "/"))
	if _, err := h.Lstat(legacyKI); err == nil {
		_ = h.Remove(legacyKI)
	}

	// Arch pacman hook (priority 80 runs after 70-dkms-install.hook and before
	// 90-dracut-install.hook / 90-booster-install.hook / 90-mkinitcpio-install.hook).
	pacmanDir := h.RootPath("etc", "pacman.d")
	if fi, err := h.Stat(pacmanDir); err == nil && fi.IsDir() {
		hooksDir := filepath.Join(pacmanDir, "hooks")
		if err := h.MkdirAll(hooksDir, 0o755); err != nil {
			return nil, fmt.Errorf("create %s: %w", hooksDir, err)
		}
		pacFull := h.RootPath(strings.TrimPrefix(PacmanHookPath, "/"))
		if err := h.AtomicWriteFile(pacFull, []byte(pacmanHookSnippet(helperLogical)), 0o644); err != nil {
			return nil, fmt.Errorf("write %s: %w", pacFull, err)
		}
		res.Installed = append(res.Installed, PacmanHookPath)
	}
	legacyPac := h.RootPath(strings.TrimPrefix(LegacyPacmanHookPath, "/"))
	if _, err := h.Lstat(legacyPac); err == nil {
		_ = h.Remove(legacyPac)
	}

	// openSUSE / SLES zypper commit plugin (rebuilds after zypper dup / zypper up
	// on GRUB2 hosts where systemd kernel-install is not invoked).
	zyppDir := h.RootPath("etc", "zypp")
	zyppCommitDir := h.RootPath("usr", "lib", "zypp", "plugins", "commit")
	_, errZypp := h.Stat(zyppDir)
	_, errZyppCommit := h.Stat(zyppCommitDir)
	if isOpenSUSE || errZypp == nil || errZyppCommit == nil {
		if err := h.MkdirAll(zyppCommitDir, 0o755); err != nil {
			return nil, fmt.Errorf("create %s: %w", zyppCommitDir, err)
		}
		zFull := h.RootPath(strings.TrimPrefix(ZypperCommitHookPath, "/"))
		if err := h.AtomicWriteFile(zFull, []byte(zypperCommitPluginSnippet(helperLogical)), 0o755); err != nil {
			return nil, fmt.Errorf("write %s: %w", zFull, err)
		}
		res.Installed = append(res.Installed, ZypperCommitHookPath)
	}

	return res, nil
}

func shellSingleQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func renderKernelHookScript(binDir string) string {
	return fmt.Sprintf(`#!/bin/sh
# SPDX-License-Identifier: MIT
# geforce-sriov %s: kernel upgrade hook (always exits 0 so package managers never fail).

kernel=${1:-}
cli=%s
state=%s
failed=$state/kernel-hook-failed
logs=$state/kernel-hook-logs

case $kernel in ''|.*|*/*) exit 0 ;; esac
[ -x "$cli" ] && [ -f "$state/driver-build" ] || exit 0

say() {
    printf 'geforce-sriov: %%s\n' "$*" >&2
    logger -t geforce-sriov-kernel-hook -- "$*" >/dev/null 2>&1 || true
}

needs_rebuild() {
    k=$1
    [ -f "${failed:-$state/kernel-hook-failed}/$k" ] && return 0
    rec="$state/driver-builds/$k"
    if [ ! -f "$rec" ]; then
        cur_k=${current:-$(sed -n 's/^kernel=//p' "$state/driver-build" 2>/dev/null | head -n 1)}
        if [ "$k" = "$cur_k" ] && [ -f "$state/driver-build" ]; then
            rec="$state/driver-build"
        else
            return 0
        fi
    fi
    want_sha=$(sed -n 's/^module_sha256=//p' "$rec" 2>/dev/null | head -n 1)
    [ -n "$want_sha" ] || return 0
    nv_ok=0
    for d in updates/dkms extra updates extramodules weak-updates kernel/drivers/video video; do
        for ext in .ko .ko.zst .ko.xz .ko.gz; do
            mod="/lib/modules/$k/$d/nvidia$ext"
            if [ -f "$mod" ]; then
                if [ "$ext" = ".ko.xz" ] && command -v od >/dev/null 2>&1; then
                    xz_check=$(od -An -tx1 -j7 -N1 "$mod" 2>/dev/null | tr -d ' \t\n\r')
                    [ "$xz_check" = "01" ] || return 0
                fi
                got_sha=$(sha256sum "$mod" 2>/dev/null | awk '{print $1}')
                [ "$got_sha" = "$want_sha" ] || return 0
                nv_ok=1
                break 2
            fi
        done
    done
    [ "$nv_ok" -eq 1 ] || return 0
    if ! command -v dkms >/dev/null 2>&1; then
        for helper_spec in "geforce-sriov:geforce_sriov" "geforce-sriov-plm:geforce_sriov_plm"; do
            h_pkg=${helper_spec%%:*}
            h_mod=${helper_spec##*:}
            h_staged=0
            for cand in /usr/src/"$h_pkg"-*; do
                case "$cand" in *"*"*) continue ;; esac
                if [ "$h_pkg" = "geforce-sriov" ]; then
                    case "$cand" in /usr/src/geforce-sriov-plm-*) continue ;; esac
                fi
                if [ -f "$cand/Makefile" ]; then
                    h_staged=1
                    break
                fi
            done
            [ "$h_staged" -eq 1 ] || continue
            h_found=0
            for d in updates/dkms extra updates extramodules weak-updates kernel/drivers/video video; do
                for ext in .ko .ko.zst .ko.xz .ko.gz; do
                    if [ -f "/lib/modules/$k/$d/$h_mod$ext" ]; then
                        h_found=1
                        break 2
                    fi
                done
            done
            [ "$h_found" -eq 1 ] || return 0
        done
    fi
    return 1
}

if [ "$kernel" = --retry ]; then
    current=$(sed -n 's/^kernel=//p' "$state/driver-build" 2>/dev/null)
    for dir in /lib/modules/*/; do
        k=${dir%%/}
        k=${k##*/}
        case $k in ''|'*'|.*) continue ;; esac
        [ -f "/lib/modules/$k/build/Makefile" ] || continue
        [ -e "/boot/vmlinuz-$k" ] || [ -e "/lib/modules/$k/vmlinuz" ] || continue
        if ! needs_rebuild "$k"; then
            continue
        fi
        GS_HOOK_RETRY=1 sh "$0" "$k" || :
    done
    exit 0
fi

if [ ! -f "/lib/modules/$kernel/build/Makefile" ]; then
    mkdir -p "$failed" 2>/dev/null
    printf 'the headers of kernel %%s are not installed\n' "$kernel" >"$failed/$kernel" 2>/dev/null
    say "headers for kernel $kernel are not installed; run: sudo geforce-sriov rebuild --kernel $kernel"
    exit 0
fi

mkdir -p "$logs" 2>/dev/null
log=$logs/$kernel.log
say "rebuilding NVIDIA driver for kernel $kernel (log: $log)"

tries=0
max=5
[ -z "${GS_HOOK_RETRY:-}" ] || max=0
while :; do
    "$cli" rebuild --kernel "$kernel" >"$log" 2>&1 </dev/null
    rc=$?
    [ "$rc" -eq 4 ] && [ "$tries" -lt "$max" ] || break
    tries=$((tries + 1))
    sleep 10
done

if [ "$rc" -eq 4 ] && [ -n "${GS_HOOK_RETRY:-}" ]; then
    say "another geforce-sriov process is running; next apt/pacman run will retry"
    exit 0
fi

if [ "$rc" -eq 0 ]; then
    helper_rc=0
    if ! command -v dkms >/dev/null 2>&1; then
        nv_ext=".ko"
        for d in updates/dkms extra updates extramodules weak-updates kernel/drivers/video video; do
            for ext in .ko .ko.zst .ko.xz .ko.gz; do
                if [ -f "/lib/modules/$kernel/$d/nvidia$ext" ]; then
                    nv_ext="$ext"
                    break 2
                fi
            done
        done
        kdir="/lib/modules/$kernel/build"
        tc_cfg=""
        for c in "$kdir/.config" "$kdir/include/config/auto.conf" "$kdir/include/generated/autoconf.h"; do
            if [ -f "$c" ]; then
                tc_cfg="$c"
                break
            fi
        done
        tc_clang=0
        tc_lld=0
        if [ -n "$tc_cfg" ]; then
            if grep -Eq '^(CONFIG_CC_IS_CLANG=y|#define[[:space:]]+CONFIG_CC_IS_CLANG[[:space:]]+1([[:space:]]|$))' "$tc_cfg" 2>/dev/null; then
                tc_clang=1
            fi
            if grep -Eq '^(CONFIG_LD_IS_LLD=y|#define[[:space:]]+CONFIG_LD_IS_LLD[[:space:]]+1([[:space:]]|$))' "$tc_cfg" 2>/dev/null; then
                tc_lld=1
            fi
        fi
        h_ver=$(sed -n 's/^# geforce-sriov \([^:]*\):.*/\1/p' "$0" 2>/dev/null | head -n 1)
        for helper_spec in "geforce-sriov:geforce_sriov" "geforce-sriov-plm:geforce_sriov_plm"; do
            h_pkg=${helper_spec%%:*}
            h_mod=${helper_spec##*:}
            h_src=""
            if [ -n "$h_ver" ] && [ -f "/usr/src/$h_pkg-$h_ver/Makefile" ]; then
                h_src="/usr/src/$h_pkg-$h_ver"
            else
                for cand in /usr/src/"$h_pkg"-*; do
                    case "$cand" in *"*"*) continue ;; esac
                    if [ "$h_pkg" = "geforce-sriov" ]; then
                        case "$cand" in /usr/src/geforce-sriov-plm-*) continue ;; esac
                    fi
                    if [ -f "$cand/Makefile" ]; then
                        h_src="$cand"
                    fi
                done
            fi
            [ -n "$h_src" ] || continue
            h_tmp=$(mktemp -d 2>/dev/null)
            if [ -z "$h_tmp" ] || [ ! -d "$h_tmp" ]; then
                helper_rc=1
                say "helper module $h_mod rebuild failed for kernel $kernel (mktemp failed)"
                continue
            fi
            for f in "$h_src"/*.c "$h_src"/*.h "$h_src/Kbuild" "$h_src/Makefile" "$h_src/dkms.conf"; do
                [ -f "$f" ] && cp "$f" "$h_tmp/" 2>>"$log"
            done
            set -- KDIR="$kdir" KVER="$kernel"
            if [ "$tc_clang" -eq 1 ]; then
                if [ "$tc_lld" -eq 1 ]; then
                    set -- "$@" LLVM=1 CC=clang LD=ld.lld
                    if command -v llvm-objdump >/dev/null 2>&1; then
                        set -- "$@" OBJDUMP=llvm-objdump
                    fi
                else
                    set -- "$@" CC=clang
                fi
            fi
            set -- "$@" modules
            if make -C "$h_tmp" "$@" >>"$log" 2>&1 </dev/null && [ -f "$h_tmp/$h_mod.ko" ]; then
                sign_ok=1
                sb_on=0
                sb_seen=0
                for sb_var in /sys/firmware/efi/efivars/SecureBoot-*; do
                    [ -f "$sb_var" ] || continue
                    if command -v od >/dev/null 2>&1; then
                        sb_byte=$(od -An -tx1 -j4 -N1 "$sb_var" 2>/dev/null | tr -d ' \t\n\r')
                        if [ -n "$sb_byte" ]; then
                            sb_seen=1
                            [ "$sb_byte" = "01" ] && sb_on=1
                        fi
                    fi
                    break
                done
                if [ "$sb_seen" -eq 0 ] && command -v mokutil >/dev/null 2>&1; then
                    sb_out=$(mokutil --sb-state 2>/dev/null | tr '[:upper:]' '[:lower:]')
                    case "$sb_out" in
                        *"secureboot enabled"*) sb_on=1 ;;
                    esac
                fi
                if [ "$sb_on" -eq 1 ]; then
                    sign_tool=""
                    for st_cand in \
                        "$kdir/scripts/sign-file" \
                        "/lib/modules/$kernel/build/scripts/sign-file" \
                        "/usr/src/linux-headers-$kernel/scripts/sign-file" \
                        "/usr/src/kernels/$kernel/scripts/sign-file"; do
                        if [ -x "$st_cand" ]; then
                            sign_tool="$st_cand"
                            break
                        fi
                    done
                    mok_key=""
                    mok_cert=""
                    if [ -f /etc/dkms/framework.conf ]; then
                        fw_key=$(sed -n 's/^[[:space:]]*mok_signing_key[[:space:]]*=[[:space:]]*//p' /etc/dkms/framework.conf 2>/dev/null | head -n 1 | tr -d "\"'\r" | sed 's/[[:space:]]*$//')
                        fw_cert=$(sed -n 's/^[[:space:]]*mok_certificate[[:space:]]*=[[:space:]]*//p' /etc/dkms/framework.conf 2>/dev/null | head -n 1 | tr -d "\"'\r" | sed 's/[[:space:]]*$//')
                        if [ -n "$fw_key" ] && [ -n "$fw_cert" ] && [ -f "$fw_key" ] && [ -f "$fw_cert" ]; then
                            mok_key="$fw_key"
                            mok_cert="$fw_cert"
                        fi
                    fi
                    if [ -z "$mok_key" ] || [ -z "$mok_cert" ]; then
                        for pair in \
                            "/var/lib/shim-signed/mok/MOK.priv:/var/lib/shim-signed/mok/MOK.der" \
                            "/etc/pki/akmods/private/private_key.priv:/etc/pki/akmods/certs/public_key.der" \
                            "/root/mok/MOK.priv:/root/mok/MOK.der" \
                            "/var/lib/dkms/mok.key:/var/lib/dkms/mok.pub"; do
                            k_cand=${pair%%:*}
                            c_cand=${pair##*:}
                            if [ -f "$k_cand" ] && [ -f "$c_cand" ]; then
                                mok_key="$k_cand"
                                mok_cert="$c_cand"
                                break
                            fi
                        done
                    fi
                    if [ ! -x "$sign_tool" ] || [ -z "$mok_key" ] || [ -z "$mok_cert" ]; then
                        sign_ok=0
                        helper_rc=1
                        say "helper module $h_mod cannot be signed for Secure Boot on kernel $kernel (missing sign-file or MOK keys); see $log"
                    elif ! "$sign_tool" sha256 "$mok_key" "$mok_cert" "$h_tmp/$h_mod.ko" >>"$log" 2>&1; then
                        sign_ok=0
                        helper_rc=1
                        say "helper module $h_mod MOK signing failed for kernel $kernel; see $log"
                    fi
                fi
                if [ "$sign_ok" -eq 1 ]; then
                    mkdir -p "/lib/modules/$kernel/extra" 2>/dev/null
                    h_dst="/lib/modules/$kernel/extra/$h_mod$nv_ext"
                    h_stage="$h_dst.tmp.$$"
                    rm -f "$h_stage" 2>/dev/null || true
                    install_ok=0
                    case "$nv_ext" in
                        .ko.xz)  xz --check=crc32 -c "$h_tmp/$h_mod.ko" >"$h_stage" 2>>"$log" && [ -s "$h_stage" ] && install_ok=1 ;;
                        .ko.zst) zstd -q -f -o "$h_stage" "$h_tmp/$h_mod.ko" 2>>"$log" && [ -s "$h_stage" ] && install_ok=1 ;;
                        .ko.gz)  gzip -c "$h_tmp/$h_mod.ko" >"$h_stage" 2>>"$log" && [ -s "$h_stage" ] && install_ok=1 ;;
                        *)       cp -f "$h_tmp/$h_mod.ko" "$h_stage" 2>>"$log" && [ -s "$h_stage" ] && install_ok=1 ;;
                    esac
                    if [ "$install_ok" -eq 1 ] && mv -f "$h_stage" "$h_dst" 2>>"$log"; then
                        for other_ext in .ko .ko.zst .ko.xz .ko.gz; do
                            [ "$other_ext" = "$nv_ext" ] && continue
                            rm -f "/lib/modules/$kernel/extra/$h_mod$other_ext" 2>/dev/null || true
                        done
                        for stale_dir in updates/dkms updates; do
                            for stale_ext in .ko .ko.zst .ko.xz .ko.gz; do
                                rm -f "/lib/modules/$kernel/$stale_dir/$h_mod$stale_ext" 2>/dev/null || true
                            done
                        done
                        depmod -a "$kernel" >>"$log" 2>&1 || true
                    else
                        rm -f "$h_stage" 2>/dev/null || true
                        helper_rc=1
                        say "helper module $h_mod install failed for kernel $kernel; see $log"
                    fi
                fi
            else
                helper_rc=1
                say "helper module $h_mod build failed for kernel $kernel; see $log"
            fi
            rm -rf "$h_tmp" 2>/dev/null || true
        done
    fi
    if [ "$helper_rc" -eq 0 ]; then
        rm -f "$failed/$kernel" 2>/dev/null
        say "NVIDIA module for kernel $kernel is built (details: $log)"
    else
        mkdir -p "$failed" 2>/dev/null
        printf 'helper rebuild failed; see %%s\n' "$log" >"$failed/$kernel" 2>/dev/null
        say "helper module rebuild for kernel $kernel failed; see $log, then run: sudo geforce-sriov rebuild --kernel $kernel"
    fi
else
    mkdir -p "$failed" 2>/dev/null
    printf 'exit %%s; see %%s\n' "$rc" "$log" >"$failed/$kernel" 2>/dev/null
    say "rebuild for kernel $kernel failed (exit $rc); see $log, then run: sudo geforce-sriov rebuild --kernel $kernel"
fi
exit 0
`, devices.Version, shellSingleQuote(filepath.Join(binDir, "geforce-sriov")), shellSingleQuote(config.StateDir))
}

func aptHookSnippet() string {
	return "// geforce-sriov: build NVIDIA's module for installed kernels whose headers arrived after the image.\n" +
		"DPkg::Post-Invoke { \"if [ -x /etc/kernel/postinst.d/geforce-sriov ]; then /etc/kernel/postinst.d/geforce-sriov --retry >&2 || true; fi\"; };\n"
}

func kernelInstallSnippet(helperPath string) string {
	return fmt.Sprintf(`#!/bin/sh
# SPDX-License-Identifier: MIT
# geforce-sriov %s: systemd kernel-install plugin (always exits 0).
[ "${1:-}" = add ] || exit 0
hook=%s
[ -x "$hook" ] || exit 0
"$hook" "${2:-}" || :
exit 0
`, devices.Version, shellSingleQuote(helperPath))
}

func pacmanHookSnippet(helperPath string) string {
	return fmt.Sprintf(`# geforce-sriov %s: rebuild NVIDIA module after kernel or headers upgrade.
[Trigger]
Operation = Install
Operation = Upgrade
Type = Path
Target = usr/lib/modules/*/build/include/
Target = usr/lib/modules/*/modules.order

[Action]
Description = Building NVIDIA's module for geforce-sriov
When = PostTransaction
Exec = %s --retry
`, devices.Version, helperPath)
}

func zypperCommitPluginSnippet(helperPath string) string {
	return fmt.Sprintf(`#!/bin/bash
# SPDX-License-Identifier: MIT
# geforce-sriov %s: zypper commit plugin (rebuilds NVIDIA module after kernel/headers upgrade).
hook=%s
while IFS= read -r -d '' frame; do
    case "$frame" in
        COMMITEND*)
            if [ -x "$hook" ]; then
                "$hook" --retry >/dev/null 2>&1 || true
            fi
            ;;
    esac
    printf 'ACK\n\n\0'
done
exit 0
`, devices.Version, shellSingleQuote(helperPath))
}
