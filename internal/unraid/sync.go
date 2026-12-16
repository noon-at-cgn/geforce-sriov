// SPDX-License-Identifier: MIT

package unraid

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/noon-at-cgn/geforce-sriov/internal/booter"
	"github.com/noon-at-cgn/geforce-sriov/internal/config"
	"github.com/noon-at-cgn/geforce-sriov/internal/driver"
	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
)

const (
	// fastStatusHashLimit caps per-file content hashing in CheckStatus so
	// routine `status` calls finish in milliseconds instead of reading/gzipping
	// 140 MiB of kernel modules. Small state/config/metadata files (<= 1 MiB)
	// are still SHA-256 verified on every call, while large modules are tracked
	// by path + mode + size + driver-build content hash.
	fastStatusHashLimit int64 = 1 << 20

	ldSoConfDirPath = "/etc/ld.so.conf.d/geforce-sriov.conf"
)

// SyncOptions configures Unraid flash synchronization.
type SyncOptions struct {
	Kernel  string // target kernel release; defaults to h.KernelRelease()
	BinDir  string // binary directory; defaults to /usr/local/bin
	BinPath string // explicit static binary path; falls back to <BinDir>/geforce-sriov or /proc/self/exe
	DryRun  bool
	Out     io.Writer
	ErrOut  io.Writer
}

// SyncResult summarizes what Sync wrote or kept unchanged on USB flash.
type SyncResult struct {
	Kernel        string
	BundlePath    string
	BundleSHA256  string
	BundleWritten bool
	FileCount     int
	ChangedFiles  []string
	SkippedFlash  bool
}

// BootOptions configures Unraid boot-time restoration and activation.
type BootOptions struct {
	BinDir       string // defaults to /usr/local/bin
	DryRun       bool
	SkipActivate bool // for testing restore-only without executing rc.geforce-sriov start
	Out          io.Writer
	ErrOut       io.Writer
}

// BootResult summarizes what Boot restored or why it skipped safely.
type BootResult struct {
	Kernel    string
	Skipped   bool
	Reason    string
	Extracted int
	Activated bool
}

// ImportOptions configures importing a prebuilt bundle-<kver>.tar.gz into RAM and flash.
type ImportOptions struct {
	Kernel          string
	BinDir          string
	NoSync          bool
	AllowUnverified bool
	DryRun          bool
	Out             io.Writer
	ErrOut          io.Writer
}

// ImportResult summarizes a bundle import.
type ImportResult struct {
	Kernel    string
	SHA256    string
	Extracted int
	Synced    bool
}

// UninstallOptions configures Unraid flash and hook removal.
type UninstallOptions struct {
	DryRun bool
	Out    io.Writer
	ErrOut io.Writer
}

// FlashStatus reports the synchronization state of Unraid flash artifacts for the running kernel.
type FlashStatus struct {
	UnraidVersion    string
	Kernel           string
	FlashPresent     bool
	BinaryPresent    bool
	BundlePresent    bool
	BundleSHAValid   bool
	BundleInSync     bool
	ConfigInSync     bool
	GoBlockPresent   bool
	RCScriptPresent  bool
	EmhttpHookExists bool
	ModprobeInSync   bool
	BundlePath       string
	BundleSHA256     string
}

// NeedsSync reports whether any Unraid flash artifact is missing or out of sync with RAM.
func (s FlashStatus) NeedsSync() bool {
	if !s.FlashPresent {
		return false
	}
	return !s.BinaryPresent || !s.BundlePresent || !s.BundleSHAValid ||
		!s.BundleInSync || !s.ConfigInSync || !s.GoBlockPresent || !s.ModprobeInSync
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func parseSHA256Text(raw []byte) string {
	fields := strings.Fields(string(raw))
	if len(fields) == 0 {
		return ""
	}
	return strings.ToLower(strings.TrimSpace(fields[0]))
}

// VerifyBundleSHA256 verifies that bundleBytes matches expectedSHA (either raw hex
// or standard sha256sum "<hex>  <filename>" format).
func VerifyBundleSHA256(bundleBytes []byte, expectedSHA string) error {
	want := parseSHA256Text([]byte(expectedSHA))
	if len(want) != 64 {
		return fmt.Errorf("invalid SHA-256 digest %q", strings.TrimSpace(expectedSHA))
	}
	got := sha256Hex(bundleBytes)
	if got != want {
		return fmt.Errorf("bundle SHA-256 mismatch: got %s, expected %s", got, want)
	}
	return nil
}

// isExcludedFromBundle rejects giant installers, guest ISOs, scratch builds,
// transient runtime locks, and /boot flash paths from ever entering a flash bundle.
func isExcludedFromBundle(absPath string) bool {
	p := path.Clean("/" + strings.TrimPrefix(absPath, "/"))
	low := strings.ToLower(p)
	for _, ext := range []string{".run", ".zip", ".exe", ".iso"} {
		if strings.HasSuffix(low, ext) {
			return true
		}
	}
	excludedPrefixes := []string{
		"/boot/",
		"/run/",
		"/proc/",
		"/sys/",
		"/dev/",
		"/tmp/",
		config.InputsDir + "/",
		config.StateDir + "/nvidia/",
		config.StateDir + "/build/",
		config.StockDir + "/",
		config.VMBackupsDir + "/",
	}
	for _, pref := range excludedPrefixes {
		if strings.HasPrefix(p, pref) || p == strings.TrimSuffix(pref, "/") {
			return true
		}
	}
	excludedExact := []string{
		config.PrepareAttemptPath,
		config.ActivatingPath,
		"/var/lib/geforce-sriov/guest-tools.iso",
		"/var/lib/geforce-sriov/guest-tools.rec",
	}
	for _, ex := range excludedExact {
		if p == ex {
			return true
		}
	}
	return false
}

// collectBundlePaths gathers every RAM file and symlink required to restore
// geforce-sriov for kernel release kver after an Unraid reboot.
func collectBundlePaths(h sys.Host, kver string) []string {
	seen := make(map[string]bool)
	var out []string

	addPath := func(absPath string) {
		p := path.Clean("/" + strings.TrimPrefix(absPath, "/"))
		if p == "/" || seen[p] || isExcludedFromBundle(p) {
			return
		}
		if !isAllowedBundlePath(strings.TrimPrefix(p, "/")) {
			return
		}
		if _, err := h.Lstat(rootRel(h, p)); err != nil {
			return
		}
		seen[p] = true
		out = append(out, p)
	}

	var walkDir func(absDir string)
	walkDir = func(absDir string) {
		p := path.Clean("/" + strings.TrimPrefix(absDir, "/"))
		if isExcludedFromBundle(p) {
			return
		}
		entries, err := h.ReadDir(rootRel(h, p))
		if err != nil {
			return
		}
		for _, de := range entries {
			child := path.Join(p, de.Name())
			if isExcludedFromBundle(child) {
				continue
			}
			lfi, err := h.Lstat(rootRel(h, child))
			if err != nil {
				continue
			}
			if lfi.Mode()&fs.ModeSymlink != 0 {
				addPath(child)
				continue
			}
			if lfi.IsDir() {
				walkDir(child)
				continue
			}
			addPath(child)
		}
	}

	// 1. Kernel modules for kver under updates/dkms plus any installed nvidia/geforce_sriov modules.
	if kver != "" {
		dkmsDir := path.Join("/lib/modules", kver, "updates/dkms")
		if entries, err := h.ReadDir(rootRel(h, dkmsDir)); err == nil {
			for _, de := range entries {
				name := de.Name()
				if strings.HasSuffix(name, ".ko") || strings.HasSuffix(name, ".ko.xz") ||
					strings.HasSuffix(name, ".ko.zst") || strings.HasSuffix(name, ".ko.gz") {
					addPath(path.Join(dkmsDir, name))
				}
			}
		}
		for _, mod := range []string{
			"nvidia", "nvidia-vgpu-vfio", "nvidia-modeset", "nvidia-drm",
			"nvidia-uvm", "nvidia-peermem", "geforce_sriov", "geforce_sriov_plm",
		} {
			if p, _ := driver.FindInstalledModule(h, kver, mod); p != "" {
				addPath(logicalHostPath(h, p))
			}
		}
	}

	// 2. Identity hook library.
	addPath(DefaultHookPath)

	// 3. Derived ARI booter firmware.
	walkDir(booter.FirmwareDir)

	// 4. NVIDIA host userspace binaries, helpers, XML, and shared libraries.
	hostBins := []string{
		"nvidia-smi",
		"nvidia-vgpud",
		"nvidia-vgpu-mgr",
		"nvidia-modprobe",
		"nvidia-debugdump",
		"nvidia-xid-logd",
		"nvidia-cuda-mps-control",
		"nvidia-cuda-mps-server",
		"nvidia-persistenced",
		"nvidia-settings",
		"nvidia-xconfig",
		"nvidia-ngx-updater",
	}
	for _, binDir := range []string{"/usr/bin", "/usr/sbin"} {
		for _, name := range hostBins {
			addPath(path.Join(binDir, name))
		}
	}
	addPath(config.DefaultSRIOVTool)
	walkDir("/usr/share/nvidia/vgpu")
	addPath(driver.SandboxUtilsFileListPath)
	if entries, err := h.ReadDir(rootRel(h, "/usr/share/nvidia")); err == nil {
		for _, de := range entries {
			if strings.HasPrefix(de.Name(), "nvidia-application-profiles-") {
				addPath(path.Join("/usr/share/nvidia", de.Name()))
			}
		}
	}

	// Host vGPU shared libraries (preserving symlinks and .geforce-sriov patched copies).
	for _, libDir := range []string{"/usr/lib64", "/usr/lib/x86_64-linux-gnu", "/usr/lib"} {
		entries, err := h.ReadDir(rootRel(h, libDir))
		if err != nil {
			continue
		}
		for _, de := range entries {
			name := de.Name()
			if strings.HasPrefix(name, "libnvidia-vgpu.so") ||
				strings.HasPrefix(name, "libnvidia-vgxcfg.so") ||
				strings.HasPrefix(name, "libnvidia-ml.so") ||
				strings.HasPrefix(name, "libnvidia-cfg.so") ||
				strings.HasPrefix(name, "libnvidia-fmdrv.so") ||
				strings.HasPrefix(name, "libnvidia-vgpu-vfio") {
				addPath(path.Join(libDir, name))
			}
		}
	}

	// Files recorded in nvlibs-manifest, host-modules-manifest, and installed-files.
	collectManifestPaths(h, addPath)

	// 5. Persistent geforce-sriov state files under /var/lib/geforce-sriov/.
	stateFiles := []string{
		config.DriverBuildPath,
		config.TypeTableRecordPath,
		config.TypeTableXMLPath,
		config.VGPUDEnvPath,
		config.VGPUDLaunchEnvPath,
		"/var/lib/geforce-sriov/nvlibs-manifest",
		config.HostModulesManifestPath,
		config.InstalledFilesPath,
		"/var/lib/geforce-sriov/libcuda-p2p-backup",
		"/var/lib/geforce-sriov/libcuda-p2p-backup.orig",
	}
	if kver != "" {
		stateFiles = append(stateFiles, config.DriverBuildPathForKernel(kver))
	}
	for _, sf := range stateFiles {
		addPath(sf)
	}
	// Also pack any custom backup_file= (or legacy backup=) path recorded inside libcuda-p2p-backup.
	if metaRaw, err := h.ReadFile(rootRel(h, "/var/lib/geforce-sriov/libcuda-p2p-backup")); err == nil {
		for _, raw := range strings.Split(string(metaRaw), "\n") {
			line := strings.TrimSpace(strings.TrimSuffix(raw, "\r"))
			if bp, ok := strings.CutPrefix(line, "backup_file="); ok {
				if bp = strings.TrimSpace(bp); bp != "" {
					addPath(bp)
				}
			} else if bp, ok := strings.CutPrefix(line, "backup="); ok {
				if bp = strings.TrimSpace(bp); bp != "" {
					addPath(bp)
				}
			}
		}
	}

	sort.Strings(out)
	return out
}

func collectManifestPaths(h sys.Host, add func(string)) {
	// nvlibs-manifest: "<kind> <meta> <path>"
	if data, err := h.ReadFile(rootRel(h, "/var/lib/geforce-sriov/nvlibs-manifest")); err == nil {
		for _, raw := range strings.Split(string(data), "\n") {
			line := strings.TrimSpace(raw)
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			parts := strings.SplitN(line, " ", 3)
			if len(parts) == 3 && (parts[0] == "f" || parts[0] == "l") {
				add(parts[2])
			}
		}
	}
	// host-modules-manifest: "<kernel> <module> <sha256> <path>"
	if data, err := h.ReadFile(rootRel(h, config.HostModulesManifestPath)); err == nil {
		for _, raw := range strings.Split(string(data), "\n") {
			line := strings.TrimSpace(raw)
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			parts := strings.SplitN(line, " ", 4)
			if len(parts) == 4 {
				add(parts[3])
			}
		}
	}
	// installed-files: "<sha256> <path>"
	if data, err := h.ReadFile(rootRel(h, config.InstalledFilesPath)); err == nil {
		if m, err := config.ParseManifest(data); err == nil {
			for _, e := range m.Entries {
				add(e.Path)
			}
		}
	}
}

func logicalHostPath(h sys.Host, fullPath string) string {
	clean := filepath.Clean(fullPath)
	root := filepath.Clean(h.RootPath())
	if root != "/" && strings.HasPrefix(clean, root+"/") {
		return "/" + strings.TrimPrefix(clean, root+"/")
	}
	return clean
}

func normalizeRegularFileMode(m fs.FileMode) fs.FileMode {
	perm := m.Perm()
	if perm == 0 {
		perm = 0o644
	}
	return perm | (m & (fs.ModeSetuid | fs.ModeSetgid | fs.ModeSticky))
}

func fileModeToTarMode(m fs.FileMode) int64 {
	mode := int64(m.Perm())
	if m&fs.ModeSetuid != 0 {
		mode |= 0o4000
	}
	if m&fs.ModeSetgid != 0 {
		mode |= 0o2000
	}
	if m&fs.ModeSticky != 0 {
		mode |= 0o1000
	}
	return mode
}

func tarModeToFileMode(mode int64) fs.FileMode {
	m := fs.FileMode(mode & 0o777)
	if mode&0o4000 != 0 {
		m |= fs.ModeSetuid
	}
	if mode&0o2000 != 0 {
		m |= fs.ModeSetgid
	}
	if mode&0o1000 != 0 {
		m |= fs.ModeSticky
	}
	return m
}

func hasNvidiaKernelModule(paths []string) bool {
	for _, p := range paths {
		base := path.Base(p)
		if base == "nvidia.ko" || base == "nvidia.ko.xz" || base == "nvidia.ko.zst" || base == "nvidia.ko.gz" {
			return true
		}
	}
	return false
}

type bundleManifestEntry struct {
	kind       string // "f" or "l"
	mode       int64
	size       int64
	sha256     string
	linkTarget string
	path       string
}

type bundleManifest struct {
	bundleSHA  string
	bundleSize int64
	entries    []bundleManifestEntry
}

func formatBundleManifest(bundleSHA string, bundleSize int64, entries []bundleManifestEntry) []byte {
	var b strings.Builder
	fmt.Fprintf(&b, "bundle_sha256=%s\n", bundleSHA)
	fmt.Fprintf(&b, "bundle_size=%d\n", bundleSize)
	for _, e := range entries {
		if e.kind == "l" {
			fmt.Fprintf(&b, "l %s %s\n", e.linkTarget, e.path)
		} else {
			fmt.Fprintf(&b, "f %04o %d %s %s\n", e.mode, e.size, e.sha256, e.path)
		}
	}
	return []byte(b.String())
}

func parseBundleManifest(raw []byte) (bundleManifest, bool) {
	var mf bundleManifest
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(strings.TrimSuffix(line, "\r"))
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if v, ok := strings.CutPrefix(line, "bundle_sha256="); ok {
			mf.bundleSHA = strings.ToLower(strings.TrimSpace(v))
			continue
		}
		if v, ok := strings.CutPrefix(line, "bundle_size="); ok {
			sz, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
			if err != nil || sz < 0 {
				return bundleManifest{}, false
			}
			mf.bundleSize = sz
			continue
		}
		if strings.HasPrefix(line, "l ") {
			parts := strings.SplitN(line, " ", 3)
			if len(parts) != 3 {
				return bundleManifest{}, false
			}
			mf.entries = append(mf.entries, bundleManifestEntry{
				kind:       "l",
				linkTarget: parts[1],
				path:       parts[2],
			})
			continue
		}
		if strings.HasPrefix(line, "f ") {
			parts := strings.SplitN(line, " ", 5)
			if len(parts) != 5 {
				return bundleManifest{}, false
			}
			mode, err := strconv.ParseInt(parts[1], 8, 64)
			if err != nil {
				return bundleManifest{}, false
			}
			sz, err := strconv.ParseInt(parts[2], 10, 64)
			if err != nil || sz < 0 {
				return bundleManifest{}, false
			}
			mf.entries = append(mf.entries, bundleManifestEntry{
				kind:   "f",
				mode:   mode,
				size:   sz,
				sha256: strings.ToLower(parts[3]),
				path:   parts[4],
			})
			continue
		}
		return bundleManifest{}, false
	}
	if len(mf.bundleSHA) != 64 || mf.bundleSize <= 0 {
		return bundleManifest{}, false
	}
	return mf, true
}

func manifestMatchesRAM(h sys.Host, kver string, mf bundleManifest) bool {
	paths := collectBundlePaths(h, kver)
	if len(paths) != len(mf.entries) {
		return false
	}
	for i, absPath := range paths {
		e := mf.entries[i]
		if e.path != absPath {
			return false
		}
		hostPath := rootRel(h, absPath)
		lfi, err := h.Lstat(hostPath)
		if err != nil {
			return false
		}
		if lfi.Mode()&fs.ModeSymlink != 0 {
			if e.kind != "l" {
				return false
			}
			target, err := h.Readlink(hostPath)
			if err != nil || target != e.linkTarget {
				return false
			}
			continue
		}
		if lfi.IsDir() || e.kind != "f" {
			return false
		}
		wantMode := fileModeToTarMode(normalizeRegularFileMode(lfi.Mode()))
		if wantMode != e.mode || lfi.Size() != e.size {
			return false
		}
		if lfi.Size() <= fastStatusHashLimit {
			data, err := h.ReadFile(hostPath)
			if err != nil || sha256Hex(data) != e.sha256 {
				return false
			}
		}
	}
	return true
}

// packPathsToTarGz packs sorted absolute host paths into a deterministic FAT32-safe
// tar.gz archive preserving symlinks and POSIX modes (including setuid/setgid/sticky),
// returning the archive bytes, its SHA-256 digest, entry count, and manifest entries.
func packPathsToTarGz(h sys.Host, paths []string) ([]byte, string, int, []bundleManifestEntry, error) {
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	gw.Header.Name = ""
	gw.Header.ModTime = time.Time{}
	tw := tar.NewWriter(gw)

	count := 0
	entries := make([]bundleManifestEntry, 0, len(paths))
	for _, absPath := range paths {
		hostPath := rootRel(h, absPath)
		lfi, err := h.Lstat(hostPath)
		if err != nil {
			continue
		}
		tarName := strings.TrimPrefix(absPath, "/")
		if tarName == "" {
			continue
		}

		if lfi.Mode()&fs.ModeSymlink != 0 {
			target, err := h.Readlink(hostPath)
			if err != nil {
				return nil, "", 0, nil, fmt.Errorf("readlink %s: %w", absPath, err)
			}
			hdr := &tar.Header{
				Typeflag: tar.TypeSymlink,
				Name:     tarName,
				Linkname: target,
				Mode:     0o777,
				ModTime:  time.Unix(0, 0).UTC(),
			}
			if err := tw.WriteHeader(hdr); err != nil {
				return nil, "", 0, nil, fmt.Errorf("write tar symlink %s: %w", absPath, err)
			}
			entries = append(entries, bundleManifestEntry{
				kind:       "l",
				linkTarget: target,
				path:       absPath,
			})
			count++
			continue
		}

		if lfi.IsDir() {
			perm := lfi.Mode().Perm()
			if perm == 0 {
				perm = 0o755
			}
			hdr := &tar.Header{
				Typeflag: tar.TypeDir,
				Name:     tarName + "/",
				Mode:     int64(perm),
				ModTime:  time.Unix(0, 0).UTC(),
			}
			if err := tw.WriteHeader(hdr); err != nil {
				return nil, "", 0, nil, fmt.Errorf("write tar dir %s: %w", absPath, err)
			}
			continue
		}

		data, err := h.ReadFile(hostPath)
		if err != nil {
			return nil, "", 0, nil, fmt.Errorf("read %s: %w", absPath, err)
		}
		tarMode := fileModeToTarMode(normalizeRegularFileMode(lfi.Mode()))
		hdr := &tar.Header{
			Typeflag: tar.TypeReg,
			Name:     tarName,
			Mode:     tarMode,
			Size:     int64(len(data)),
			ModTime:  time.Unix(0, 0).UTC(),
		}
		if err := tw.WriteHeader(hdr); err != nil {
			return nil, "", 0, nil, fmt.Errorf("write tar header %s: %w", absPath, err)
		}
		if _, err := tw.Write(data); err != nil {
			return nil, "", 0, nil, fmt.Errorf("write tar data %s: %w", absPath, err)
		}
		entries = append(entries, bundleManifestEntry{
			kind:   "f",
			mode:   tarMode,
			size:   int64(len(data)),
			sha256: sha256Hex(data),
			path:   absPath,
		})
		count++
	}

	if err := tw.Close(); err != nil {
		return nil, "", 0, nil, fmt.Errorf("close tar writer: %w", err)
	}
	if err := gw.Close(); err != nil {
		return nil, "", 0, nil, fmt.Errorf("close gzip writer: %w", err)
	}

	bundle := buf.Bytes()
	return bundle, sha256Hex(bundle), count, entries, nil
}

func packBundleWithManifest(h sys.Host, kver string) ([]byte, string, int, []byte, error) {
	paths := collectBundlePaths(h, kver)
	bundle, sum, count, entries, err := packPathsToTarGz(h, paths)
	if err != nil {
		return nil, "", 0, nil, err
	}
	manifest := formatBundleManifest(sum, int64(len(bundle)), entries)
	return bundle, sum, count, manifest, nil
}

// PackBundle packs all required RAM files for kver into a deterministic FAT32-safe
// tar.gz archive preserving symlinks and POSIX modes (including setuid bits).
func PackBundle(h sys.Host, kver string) ([]byte, string, int, error) {
	bundle, sum, count, _, err := packBundleWithManifest(h, kver)
	return bundle, sum, count, err
}

// PackShareDir packs /usr/local/share/geforce-sriov into a deterministic FAT32-safe
// tar.gz archive so helper sources and guest-tools survive Unraid RAM-rootfs reboots.
func PackShareDir(h sys.Host, shareDir string) ([]byte, string, int, error) {
	if strings.TrimSpace(shareDir) == "" {
		shareDir = DefaultShareDir
	}
	cleanRoot := path.Clean("/" + strings.TrimPrefix(shareDir, "/"))
	var paths []string
	var walk func(absDir string)
	walk = func(absDir string) {
		entries, err := h.ReadDir(rootRel(h, absDir))
		if err != nil {
			return
		}
		for _, de := range entries {
			if strings.HasSuffix(strings.ToLower(de.Name()), ".iso") {
				continue
			}
			child := path.Join(absDir, de.Name())
			lfi, err := h.Lstat(rootRel(h, child))
			if err != nil {
				continue
			}
			if lfi.Mode()&fs.ModeSymlink != 0 {
				paths = append(paths, child)
				continue
			}
			if lfi.IsDir() {
				walk(child)
				continue
			}
			paths = append(paths, child)
		}
	}
	walk(cleanRoot)
	sort.Strings(paths)
	if len(paths) == 0 {
		return nil, "", 0, nil
	}
	archive, sum, count, _, err := packPathsToTarGz(h, paths)
	return archive, sum, count, err
}

func syncShareToFlash(h sys.Host, changedFiles *[]string) error {
	archive, sum, count, err := PackShareDir(h, DefaultShareDir)
	if err != nil {
		return fmt.Errorf("pack %s: %w", DefaultShareDir, err)
	}
	if count == 0 {
		return nil
	}
	flashArchive := rootRel(h, FlashShareArchivePath)
	flashSHA := rootRel(h, FlashShareSHA256Path)
	needWrite := true
	if existingSHA, err := h.ReadFile(flashSHA); err == nil && parseSHA256Text(existingSHA) == sum {
		if diskSHA, err := sys.FileSHA256(h, flashArchive); err == nil && diskSHA == sum {
			needWrite = false
		}
	}
	if !needWrite {
		return nil
	}
	if err := h.MkdirAll(filepath.Dir(flashArchive), 0o755); err != nil {
		return fmt.Errorf("create %s: %w", filepath.Dir(FlashShareArchivePath), err)
	}
	if err := h.AtomicWriteFile(flashArchive, archive, 0o644); err != nil {
		return fmt.Errorf("write %s: %w", FlashShareArchivePath, err)
	}
	shaLine := fmt.Sprintf("%s  %s\n", sum, filepath.Base(FlashShareArchivePath))
	if err := h.AtomicWriteFile(flashSHA, []byte(shaLine), 0o644); err != nil {
		return fmt.Errorf("write %s: %w", FlashShareSHA256Path, err)
	}
	if changedFiles != nil {
		*changedFiles = append(*changedFiles, FlashShareArchivePath, FlashShareSHA256Path)
	}
	return nil
}

func restoreShareFromFlash(h sys.Host) (int, error) {
	archiveBytes, err := h.ReadFile(rootRel(h, FlashShareArchivePath))
	if err != nil {
		return 0, nil
	}
	shaBytes, err := h.ReadFile(rootRel(h, FlashShareSHA256Path))
	if err != nil {
		return 0, fmt.Errorf("missing checksum %s", FlashShareSHA256Path)
	}
	if err := VerifyBundleSHA256(archiveBytes, string(shaBytes)); err != nil {
		return 0, fmt.Errorf("%s failed integrity check: %w", FlashShareArchivePath, err)
	}
	return ExtractBundle(h, archiveBytes)
}

func pruneOtherPrebuiltISOs(h sys.Host, dir, keepBase string) {
	entries, err := h.ReadDir(dir)
	if err != nil {
		return
	}
	for _, de := range entries {
		if de.IsDir() || !isPrebuiltGuestISOName(de.Name()) || de.Name() == keepBase {
			continue
		}
		_ = h.Remove(filepath.Join(dir, de.Name()))
	}
}

func syncPrebuiltGuestISOToFlash(h sys.Host, changedFiles *[]string) error {
	srcISO := findPrebuiltGuestISOInDir(h, rootRel(h, DefaultShareDir))
	if srcISO == "" {
		return nil
	}
	data, err := h.ReadFile(srcISO)
	if err != nil || len(data) == 0 {
		return nil
	}
	isoName := filepath.Base(srcISO)
	flashISO := filepath.Join(FlashPluginDir, isoName)
	changed, err := writeFileIfDifferent(h, rootRel(h, flashISO), data, 0o644)
	if err != nil {
		return fmt.Errorf("sync prebuilt guest-tools ISO to flash %s: %w", flashISO, err)
	}
	pruneOtherPrebuiltISOs(h, rootRel(h, FlashPluginDir), isoName)
	if changed && changedFiles != nil {
		*changedFiles = append(*changedFiles, flashISO)
	}
	return nil
}

func restorePrebuiltGuestISOFromFlash(h sys.Host) (string, error) {
	flashISO := findPrebuiltGuestISOInDir(h, rootRel(h, FlashPluginDir))
	if flashISO == "" {
		return "", nil
	}
	data, err := h.ReadFile(flashISO)
	if err != nil || len(data) == 0 {
		return "", err
	}
	isoName := filepath.Base(flashISO)
	dstDir := rootRel(h, DefaultShareDir)
	if err := h.MkdirAll(dstDir, 0o755); err != nil {
		return "", fmt.Errorf("create %s: %w", DefaultShareDir, err)
	}
	dstPath := filepath.Join(dstDir, isoName)
	if _, err := writeFileIfDifferent(h, dstPath, data, 0o644); err != nil {
		return "", fmt.Errorf("restore %s: %w", filepath.Join(DefaultShareDir, isoName), err)
	}
	pruneOtherPrebuiltISOs(h, dstDir, isoName)
	return filepath.Join(DefaultShareDir, isoName), nil
}

// ensureDynamicLinkerConf ensures ldconfig searches any directory containing
// extracted NVIDIA/CUDA shared libraries (including /usr/lib/x86_64-linux-gnu on
// Slackware64/Unraid when importing a multiarch bundle whose libraries are not
// already present in /usr/lib64).
func ensureDynamicLinkerConf(h sys.Host) {
	multiarchDir := "/usr/lib/x86_64-linux-gnu"
	hasUncoveredMultiarch := false
	if entries, err := h.ReadDir(rootRel(h, multiarchDir)); err == nil {
		for _, de := range entries {
			name := de.Name()
			if !strings.HasPrefix(name, "libnvidia-") &&
				!strings.HasPrefix(name, "libcuda.") &&
				!strings.HasPrefix(name, "libnvcuvid.") &&
				!strings.HasPrefix(name, "libnvoptix.") {
				continue
			}
			if _, err := h.Lstat(rootRel(h, filepath.Join("/usr/lib64", name))); err != nil {
				hasUncoveredMultiarch = true
				break
			}
		}
	}
	if !hasUncoveredMultiarch {
		return
	}

	ldConfPath := rootRel(h, "/etc/ld.so.conf")
	ldConfBytes, ldErr := h.ReadFile(ldConfPath)
	if ldErr == nil {
		ldText := string(ldConfBytes)
		if strings.Contains(ldText, multiarchDir) {
			return
		}
		if strings.Contains(ldText, "ld.so.conf.d") {
			confDropIn := rootRel(h, ldSoConfDirPath)
			_, _ = writeFileIfDifferent(h, confDropIn, []byte(multiarchDir+"\n"), 0o644)
			return
		}
		if len(ldText) > 0 && !strings.HasSuffix(ldText, "\n") {
			ldText += "\n"
		}
		ldText += "# geforce-sriov\n" + multiarchDir + "\n"
		_ = h.AtomicWriteFile(ldConfPath, []byte(ldText), 0o644)
		return
	}
	confDropIn := rootRel(h, ldSoConfDirPath)
	_, _ = writeFileIfDifferent(h, confDropIn, []byte(multiarchDir+"\n"), 0o644)
}

const (
	maxBundleFileBytes  int64 = 512 << 20 // 512 MiB per extracted file
	maxBundleTotalBytes int64 = 2 << 30   // 2 GiB total extracted bytes
	maxBundleEntries          = 16384
)

var allowedBundlePrefixes = []string{
	"lib/modules/",
	"lib/firmware/geforce-sriov/",
	"usr/lib64/",
	"usr/lib/",
	"usr/lib32/",
	"usr/bin/",
	"usr/sbin/",
	"usr/local/",
	"usr/share/",
	"etc/geforce-sriov/",
	"etc/ld.so.conf.d/",
	"etc/modprobe.d/",
	"etc/rc.d/",
	"etc/vulkan/",
	"etc/OpenCL/vendors/",
	"var/lib/geforce-sriov/",
}

func isAllowedBundlePath(rel string) bool {
	for _, pfx := range allowedBundlePrefixes {
		if strings.HasPrefix(rel, pfx) || rel+"/" == pfx {
			return true
		}
	}
	return false
}

// validateTarEntryPath enforces strict path-traversal rejection and destination
// prefix allowlisting for Unraid bundle extraction.
func validateTarEntryPath(rawName string) (string, error) {
	if rawName == "" || strings.ContainsRune(rawName, '\x00') {
		return "", fmt.Errorf("unsafe tar entry name %q", rawName)
	}
	if strings.Contains(rawName, "\\") {
		return "", fmt.Errorf("unsafe tar entry name with backslash %q", rawName)
	}
	trimmed := strings.TrimLeft(rawName, "/")
	for _, seg := range strings.Split(trimmed, "/") {
		if seg == ".." {
			return "", fmt.Errorf("tar path traversal rejected: %q", rawName)
		}
	}
	cleaned := path.Clean(trimmed)
	if cleaned == "." || cleaned == "" || cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return "", fmt.Errorf("tar path traversal rejected: %q", rawName)
	}
	if !isAllowedBundlePath(cleaned) {
		return "", fmt.Errorf("tar entry path %q is outside allowed bundle destinations", rawName)
	}
	return cleaned, nil
}

// validateTarSymlinkTarget ensures a symlink target contains no NUL bytes or
// backslashes, never escapes root, and resolves strictly within allowed bundle
// prefixes so symlink-chain escapes cannot redirect subsequent writes.
func validateTarSymlinkTarget(entryRel, linkname string) error {
	if linkname == "" || strings.ContainsRune(linkname, '\x00') || strings.Contains(linkname, "\\") {
		return fmt.Errorf("unsafe symlink target %q for %s", linkname, entryRel)
	}
	if strings.HasPrefix(linkname, "/") {
		targetRel, err := validateTarEntryPath(linkname)
		if err != nil {
			return fmt.Errorf("unsafe absolute symlink target %q for %s: %w", linkname, entryRel, err)
		}
		if !isAllowedBundlePath(targetRel) {
			return fmt.Errorf("symlink target %q escapes allowed destinations for %s", linkname, entryRel)
		}
		return nil
	}
	// Track relative depth from the symlink's parent directory; reject if ".." escapes root.
	dir := path.Dir(entryRel)
	depth := 0
	if dir != "." && dir != "" {
		depth = len(strings.Split(dir, "/"))
	}
	for _, seg := range strings.Split(linkname, "/") {
		switch seg {
		case "", ".":
		case "..":
			depth--
			if depth < 0 {
				return fmt.Errorf("symlink target %q escapes root from %s", linkname, entryRel)
			}
		default:
			depth++
		}
	}
	resolved := path.Clean(path.Join(dir, linkname))
	if resolved == "." || resolved == ".." || strings.HasPrefix(resolved, "../") || !isAllowedBundlePath(resolved) {
		return fmt.Errorf("symlink target %q resolves outside allowed bundle destinations (%s) from %s", linkname, resolved, entryRel)
	}
	return nil
}

// isStandardOSSymlink reports whether a pre-existing OS rootfs directory symlink
// (depth-1 usrmerge like /lib -> usr/lib, or depth-2 distro merge like
// /usr/lib64 -> lib or /usr/sbin -> bin) resolves cleanly inside h's root to its
// canonical OS directory.
func isStandardOSSymlink(h sys.Host, rel, target string) bool {
	if target == "" || strings.ContainsRune(target, '\x00') || strings.Contains(target, "\\") {
		return false
	}
	var resolved string
	if strings.HasPrefix(target, "/") {
		// On a non-"/" custom root, an absolute symlink target would escape the root.
		if filepath.Clean(h.RootPath()) != "/" {
			return false
		}
		for _, seg := range strings.Split(strings.TrimLeft(target, "/"), "/") {
			if seg == ".." {
				return false
			}
		}
		resolved = path.Clean(strings.TrimLeft(target, "/"))
	} else {
		parent := path.Dir(rel)
		depth := 0
		if parent != "." && parent != "" {
			depth = len(strings.Split(parent, "/"))
		}
		for _, seg := range strings.Split(target, "/") {
			switch seg {
			case "", ".":
			case "..":
				depth--
				if depth < 0 {
					return false
				}
			default:
				depth++
			}
		}
		if parent == "." {
			resolved = path.Clean(target)
		} else {
			resolved = path.Clean(path.Join(parent, target))
		}
	}
	switch rel {
	case "lib":
		return resolved == "usr/lib"
	case "lib64":
		return resolved == "usr/lib64" || resolved == "usr/lib"
	case "bin":
		return resolved == "usr/bin"
	case "sbin":
		return resolved == "usr/sbin" || resolved == "usr/bin"
	case "usr/lib64":
		return resolved == "usr/lib"
	case "usr/sbin":
		return resolved == "usr/bin"
	default:
		return false
	}
}

// verifyNoEscapingSymlinkAncestors walks every ancestor directory component of
// rel from root down to path.Dir(rel), refusing any symlink created by the
// archive or any unexpected pre-existing symlink on disk.
func verifyNoEscapingSymlinkAncestors(h sys.Host, rel string, archiveSymlinks map[string]bool) error {
	parent := path.Dir(rel)
	if parent == "." || parent == "" {
		return nil
	}
	parts := strings.Split(parent, "/")
	cur := ""
	for i, seg := range parts {
		if i == 0 {
			cur = seg
		} else {
			cur = cur + "/" + seg
		}
		if archiveSymlinks[cur] {
			return fmt.Errorf("symlink-chain write blocked: ancestor %q of %q is a symlink created by archive", cur, rel)
		}
		full := rootRel(h, "/"+cur)
		lfi, err := h.Lstat(full)
		if err != nil {
			continue
		}
		if lfi.Mode()&fs.ModeSymlink != 0 {
			target, rerr := h.Readlink(full)
			if i <= 1 && rerr == nil && isStandardOSSymlink(h, cur, target) {
				continue
			}
			return fmt.Errorf("symlink-chain write blocked: ancestor %q of %q is a symlink", cur, rel)
		}
	}
	return nil
}

// sanitizeExtractedMode strips setuid and setgid bits from all extracted bundle
// files except the exact allowlisted NVIDIA helper usr/bin/nvidia-modprobe.
func sanitizeExtractedMode(rel string, mode fs.FileMode) fs.FileMode {
	if rel == "usr/bin/nvidia-modprobe" {
		return mode &^ fs.ModeSetgid
	}
	return mode &^ (fs.ModeSetuid | fs.ModeSetgid)
}

// ExtractBundle safely extracts a FAT32-safe tar.gz bundle into h's root filesystem,
// enforcing destination prefix allowlisting, symlink-chain protection, setuid stripping
// (except usr/bin/nvidia-modprobe), and bounded decompression limits.
func ExtractBundle(h sys.Host, bundleBytes []byte) (int, error) {
	gr, err := gzip.NewReader(bytes.NewReader(bundleBytes))
	if err != nil {
		return 0, fmt.Errorf("open bundle gzip stream: %w", err)
	}
	defer gr.Close()

	tr := tar.NewReader(gr)
	extracted := 0
	entries := 0
	var totalBytes int64
	archiveSymlinks := make(map[string]bool)

	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return extracted, fmt.Errorf("read bundle tar entry: %w", err)
		}
		entries++
		if entries > maxBundleEntries {
			return extracted, fmt.Errorf("bundle exceeds maximum entry limit (%d)", maxBundleEntries)
		}
		rel, err := validateTarEntryPath(hdr.Name)
		if err != nil {
			return extracted, err
		}
		dest := rootRel(h, "/"+rel)

		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := verifyNoEscapingSymlinkAncestors(h, rel, archiveSymlinks); err != nil {
				return extracted, err
			}
			perm := fs.FileMode(hdr.Mode).Perm()
			if perm == 0 {
				perm = 0o755
			}
			if err := h.MkdirAll(dest, perm); err != nil {
				return extracted, fmt.Errorf("mkdir %s: %w", dest, err)
			}

		case tar.TypeReg, tar.TypeRegA:
			if hdr.Size < 0 || hdr.Size > maxBundleFileBytes {
				return extracted, fmt.Errorf("bundle entry %s exceeds maximum file size (%d bytes)", rel, maxBundleFileBytes)
			}
			if err := verifyNoEscapingSymlinkAncestors(h, rel, archiveSymlinks); err != nil {
				return extracted, err
			}
			if lfi, serr := h.Lstat(dest); serr == nil && lfi.Mode()&fs.ModeSymlink != 0 {
				// Never write through an existing symlink at the destination path.
				if rerr := h.Remove(dest); rerr != nil {
					return extracted, fmt.Errorf("remove pre-existing symlink %s: %w", dest, rerr)
				}
			}
			if err := h.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
				return extracted, fmt.Errorf("mkdir parent for %s: %w", dest, err)
			}
			data, err := io.ReadAll(io.LimitReader(tr, maxBundleFileBytes+1))
			if err != nil {
				return extracted, fmt.Errorf("read tar file %s: %w", rel, err)
			}
			if int64(len(data)) > maxBundleFileBytes {
				return extracted, fmt.Errorf("bundle entry %s exceeds maximum file size (%d bytes)", rel, maxBundleFileBytes)
			}
			totalBytes += int64(len(data))
			if totalBytes > maxBundleTotalBytes {
				return extracted, fmt.Errorf("bundle exceeds maximum total extracted size (%d bytes)", maxBundleTotalBytes)
			}
			fileMode := sanitizeExtractedMode(rel, tarModeToFileMode(hdr.Mode))
			if fileMode.Perm() == 0 {
				fileMode |= 0o644
			}
			if err := h.AtomicWriteFile(dest, data, fileMode); err != nil {
				return extracted, fmt.Errorf("write %s: %w", dest, err)
			}
			_ = h.Chmod(dest, fileMode)
			extracted++

		case tar.TypeSymlink:
			if err := validateTarSymlinkTarget(rel, hdr.Linkname); err != nil {
				return extracted, err
			}
			if err := verifyNoEscapingSymlinkAncestors(h, rel, archiveSymlinks); err != nil {
				return extracted, err
			}
			if err := h.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
				return extracted, fmt.Errorf("mkdir parent for symlink %s: %w", dest, err)
			}
			if _, statErr := h.Lstat(dest); statErr == nil {
				_ = h.Remove(dest)
			}
			if err := h.Symlink(hdr.Linkname, dest); err != nil {
				return extracted, fmt.Errorf("symlink %s -> %s: %w", dest, hdr.Linkname, err)
			}
			archiveSymlinks[rel] = true
			extracted++

		case tar.TypeXHeader, tar.TypeXGlobalHeader, tar.TypeGNULongName, tar.TypeGNULongLink:
			// Metadata handled transparently by archive/tar.

		default:
			return extracted, fmt.Errorf("unsupported tar entry type %q for %s", hdr.Typeflag, rel)
		}
	}
	return extracted, nil
}

// Sync persists RAM-resident geforce-sriov modules, libraries, state, config,
// binary, RC script, modprobe mirror, and /boot/config/go hook to USB flash.
// Writes bundle-<kver>.tar.gz atomically ONLY when its SHA-256 changed.
func Sync(ctx context.Context, h sys.Host, opts SyncOptions) (*SyncResult, error) {
	if opts.Out == nil {
		opts.Out = io.Discard
	}
	if opts.ErrOut == nil {
		opts.ErrOut = opts.Out
	}
	if strings.TrimSpace(opts.BinDir) == "" {
		opts.BinDir = DefaultBinDir
	}
	if err := validateBinDir(opts.BinDir); err != nil {
		return nil, err
	}

	kver := opts.Kernel
	if kver == "" {
		kver, _ = h.KernelRelease()
	}
	if kver == "" {
		return nil, fmt.Errorf("cannot determine target kernel release")
	}
	if err := validateKernelRelease(kver); err != nil {
		return nil, err
	}

	res := &SyncResult{
		Kernel:     kver,
		BundlePath: BundlePath(kver),
	}

	// Ensure /boot/config exists before writing flash files.
	if fi, err := h.Stat(rootRel(h, "/boot/config")); err != nil || !fi.IsDir() {
		res.SkippedFlash = true
		return res, fmt.Errorf("/boot/config not found; Unraid USB flash drive is not mounted")
	}

	if !opts.DryRun {
		if err := sanitizeUnraidBuildRecords(h, kver); err != nil {
			return nil, fmt.Errorf("sanitize driver-build records: %w", err)
		}
	}

	paths := collectBundlePaths(h, kver)
	if len(paths) == 0 || !hasNvidiaKernelModule(paths) {
		return nil, fmt.Errorf("no built NVIDIA kernel module (nvidia.ko*) found for kernel %s (%d bundle file(s)); run 'geforce-sriov unraid build --bundle <PATH>' or 'geforce-sriov unraid import <bundle.tar.gz>' first", kver, len(paths))
	}

	bundle, sum, count, manifestBytes, err := packBundleWithManifest(h, kver)
	if err != nil {
		return nil, fmt.Errorf("pack Unraid bundle: %w", err)
	}
	res.BundleSHA256 = sum
	res.FileCount = count

	flashBundle := rootRel(h, BundlePath(kver))
	flashSHA := rootRel(h, BundleSHA256Path(kver))
	flashManifest := rootRel(h, BundleManifestPath(kver))

	needBundleWrite := true
	if existingSHA, err := h.ReadFile(flashSHA); err == nil && parseSHA256Text(existingSHA) == sum {
		if diskSHA, err := sys.FileSHA256(h, flashBundle); err == nil && diskSHA == sum {
			needBundleWrite = false
		}
	}

	if opts.DryRun {
		if needBundleWrite {
			fmt.Fprintf(opts.Out, "[dry-run] would write %s (%d files, sha256=%s)\n", BundlePath(kver), count, sum)
		} else {
			fmt.Fprintf(opts.Out, "[dry-run] %s is already up to date (sha256=%s)\n", BundlePath(kver), sum)
		}
		fmt.Fprintf(opts.Out, "[dry-run] would sync binary, share assets, config, rc.geforce-sriov, modprobe mirror, and %s\n", GoScriptPath)
		return res, nil
	}

	if err := h.MkdirAll(rootRel(h, FlashPluginDir), 0o755); err != nil {
		return nil, fmt.Errorf("create %s: %w", FlashPluginDir, err)
	}

	if needBundleWrite {
		if err := h.AtomicWriteFile(flashBundle, bundle, 0o644); err != nil {
			return nil, fmt.Errorf("write %s: %w", BundlePath(kver), err)
		}
		shaLine := fmt.Sprintf("%s  %s\n", sum, filepath.Base(BundlePath(kver)))
		if err := h.AtomicWriteFile(flashSHA, []byte(shaLine), 0o644); err != nil {
			return nil, fmt.Errorf("write %s: %w", BundleSHA256Path(kver), err)
		}
		res.BundleWritten = true
		res.ChangedFiles = append(res.ChangedFiles, BundlePath(kver), BundleSHA256Path(kver))
	}
	if changed, err := writeFileIfDifferent(h, flashManifest, manifestBytes, 0o644); err != nil {
		return nil, fmt.Errorf("write %s: %w", BundleManifestPath(kver), err)
	} else if changed {
		res.ChangedFiles = append(res.ChangedFiles, BundleManifestPath(kver))
	}

	// Persist /usr/local/share/geforce-sriov/ assets and optional prebuilt guest-tools ISO to flash (write-if-different).
	if err := syncShareToFlash(h, &res.ChangedFiles); err != nil {
		return nil, err
	}
	if err := syncPrebuiltGuestISOToFlash(h, &res.ChangedFiles); err != nil {
		return nil, err
	}

	// Copy static binary to flash if present (write-if-different).
	binSrc := resolveStaticBinarySource(h, opts.BinPath, opts.BinDir)
	if binSrc != "" {
		if data, err := h.ReadFile(binSrc); err == nil && len(data) > 0 {
			if changed, err := writeFileIfDifferent(h, rootRel(h, FlashBinaryPath), data, 0o755); err != nil {
				return nil, fmt.Errorf("sync binary to flash: %w", err)
			} else if changed {
				res.ChangedFiles = append(res.ChangedFiles, FlashBinaryPath)
			}
		}
	}

	// Copy /etc/geforce-sriov/config to flash (write-if-different).
	if cfgData, err := h.ReadFile(rootRel(h, config.DefaultConfigPath)); err == nil {
		if changed, err := writeFileIfDifferent(h, rootRel(h, FlashConfigPath), cfgData, 0o644); err != nil {
			return nil, fmt.Errorf("sync config to flash: %w", err)
		} else if changed {
			res.ChangedFiles = append(res.ChangedFiles, FlashConfigPath)
		}
	}

	// Install /etc/rc.d/rc.geforce-sriov and mirror to flash.
	if _, err := InstallRCScript(h, opts.BinDir); err != nil {
		return nil, err
	}
	if rcData, err := h.ReadFile(rootRel(h, RCScriptPath)); err == nil {
		if changed, err := writeFileIfDifferent(h, rootRel(h, FlashRCScriptPath), rcData, 0o755); err != nil {
			return nil, fmt.Errorf("sync rc script to flash: %w", err)
		} else if changed {
			res.ChangedFiles = append(res.ChangedFiles, FlashRCScriptPath)
		}
	}

	// Install emhttp started hook for libvirt.img mount event.
	if _, err := InstallEmhttpStartedHook(h, opts.BinDir); err != nil {
		return nil, err
	}

	// Mirror /etc/modprobe.d/geforce-sriov-*.conf to /boot/config/modprobe.d/.
	if err := mirrorModprobeToFlash(h, &res.ChangedFiles); err != nil {
		return nil, err
	}

	// Ensure /boot/config/go invokes boot before /usr/local/sbin/emhttp.
	if changed, err := EnsureGoScriptBlock(h); err != nil {
		return nil, err
	} else if changed {
		res.ChangedFiles = append(res.ChangedFiles, GoScriptPath)
	}

	_ = ctx
	return res, nil
}

// Boot restores geforce-sriov from Unraid USB flash into RAM at boot time,
// runs depmod/ldconfig, and starts /etc/rc.d/rc.geforce-sriov.
// Always exits cleanly (err == nil) on geforce_sriov.skip, missing kernel bundle
// (e.g. Unraid OS upgrade), or corrupted bundle so Unraid WebGUI and array boot cleanly.
func Boot(ctx context.Context, h sys.Host, opts BootOptions) (*BootResult, error) {
	if opts.Out == nil {
		opts.Out = io.Discard
	}
	if opts.ErrOut == nil {
		opts.ErrOut = opts.Out
	}
	if strings.TrimSpace(opts.BinDir) == "" {
		opts.BinDir = DefaultBinDir
	}
	if err := validateBinDir(opts.BinDir); err != nil {
		return nil, err
	}

	kver, _ := h.KernelRelease()
	res := &BootResult{Kernel: kver}

	outIsBootLog := !opts.DryRun && writerIsBootLog(h, opts.Out)
	logBoot := func(format string, args ...any) {
		msg := fmt.Sprintf("geforce-sriov unraid boot: "+format+"\n", args...)
		_, _ = io.WriteString(opts.Out, msg)
		if !opts.DryRun && !outIsBootLog {
			appendBootLog(h, msg)
		}
	}

	// 1. Honor geforce_sriov.skip rescue boot parameter.
	if hasKernelSkip(h) {
		res.Skipped = true
		res.Reason = "geforce_sriov.skip set on kernel command line"
		logBoot("geforce_sriov.skip is set on the kernel command line; skipping restore and activation")
		return res, nil
	}

	if opts.DryRun {
		fmt.Fprintf(opts.Out, "[dry-run] would restore binary to %s/geforce-sriov (+ gsriov/gs symlinks)\n", opts.BinDir)
		fmt.Fprintf(opts.Out, "[dry-run] would verify and extract %s\n", BundlePath(kver))
		fmt.Fprintf(opts.Out, "[dry-run] would run depmod -a %s, ldconfig, and %s start\n", kver, RCScriptPath)
		return res, nil
	}

	unlock, lockErr := sys.RunLock(h)
	if lockErr != nil {
		return res, lockErr
	}
	lockHeld := true
	releaseLock := func() {
		if lockHeld {
			lockHeld = false
			unlock()
		}
	}
	defer releaseLock()

	// 2. Install static binary from flash into RAM + gsriov/gs symlinks.
	if binData, err := h.ReadFile(rootRel(h, FlashBinaryPath)); err == nil && len(binData) > 0 {
		dstBin := rootRel(h, filepath.Join(opts.BinDir, "geforce-sriov"))
		if err := h.MkdirAll(filepath.Dir(dstBin), 0o755); err != nil {
			logBoot("warning: create %s failed: %v", filepath.Dir(dstBin), err)
		} else if err := h.AtomicWriteFile(dstBin, binData, 0o755); err != nil {
			logBoot("warning: install %s failed: %v", dstBin, err)
		} else {
			_ = h.Chmod(dstBin, 0o755)
			installCLISymlinks(h, opts.BinDir)
		}
	}

	// 3. Restore config, share assets, RC script, emhttp started hook, and modprobe mirror into RAM.
	// Restoring share assets here (before the kernel-bundle check) ensures helper sources and
	// guest-tools are already available after an Unraid OS kernel upgrade when rebuilding.
	if cfgData, err := h.ReadFile(rootRel(h, FlashConfigPath)); err == nil {
		dstCfg := rootRel(h, config.DefaultConfigPath)
		_ = h.MkdirAll(filepath.Dir(dstCfg), 0o755)
		_ = h.AtomicWriteFile(dstCfg, cfgData, 0o644)
	}
	if shareCount, serr := restoreShareFromFlash(h); serr != nil {
		logBoot("warning: restore %s failed (%v); continuing", FlashShareArchivePath, serr)
	} else if shareCount > 0 {
		logBoot("restored %d source asset(s) from %s", shareCount, FlashShareArchivePath)
	}
	if isoPath, ierr := restorePrebuiltGuestISOFromFlash(h); ierr != nil {
		logBoot("warning: restore prebuilt guest-tools ISO failed (%v); continuing", ierr)
	} else if isoPath != "" {
		logBoot("restored prebuilt guest-tools ISO to %s", isoPath)
	}
	// Always regenerate /etc/rc.d/rc.geforce-sriov from the verified binary template
	// rather than executing an unverified script verbatim from FAT32 USB flash.
	wantRC := []byte(RenderRCScript(opts.BinDir))
	if rcData, err := h.ReadFile(rootRel(h, FlashRCScriptPath)); err == nil && len(rcData) > 0 && !bytes.Equal(rcData, wantRC) {
		logBoot("warning: %s on flash differed from expected template; regenerated %s from binary", FlashRCScriptPath, RCScriptPath)
	}
	_, _ = InstallRCScript(h, opts.BinDir)
	_, _ = InstallEmhttpStartedHook(h, opts.BinDir)
	restoreModprobeFromFlash(h)

	// 4. Verify bundle-<kver>.tar.gz matches bundle-<kver>.sha256.
	if kver == "" {
		res.Skipped = true
		res.Reason = "kernel release unknown"
		logBoot("warning: cannot determine kernel release; skipping activation")
		return res, nil
	}

	bundleBytes, err := h.ReadFile(rootRel(h, BundlePath(kver)))
	if err != nil {
		res.Skipped = true
		res.Reason = fmt.Sprintf("missing bundle for kernel %s", kver)
		logBoot("warning: %s not found (Unraid kernel upgraded to %s?); skipping activation so Unraid boots cleanly. Rebuild with: geforce-sriov unraid build --bundle <PATH>", BundlePath(kver), kver)
		return res, nil
	}

	shaBytes, err := h.ReadFile(rootRel(h, BundleSHA256Path(kver)))
	if err != nil {
		res.Skipped = true
		res.Reason = fmt.Sprintf("missing checksum %s", BundleSHA256Path(kver))
		logBoot("warning: %s not found; refusing to extract unverified bundle (re-run 'geforce-sriov unraid sync')", BundleSHA256Path(kver))
		return res, nil
	}

	if err := VerifyBundleSHA256(bundleBytes, string(shaBytes)); err != nil {
		res.Skipped = true
		res.Reason = fmt.Sprintf("bundle checksum verification failed: %v", err)
		logBoot("warning: %s failed integrity check (%v); skipping activation so Unraid boots cleanly", BundlePath(kver), err)
		return res, nil
	}

	// 5. Extract bundle safely to /.
	n, err := ExtractBundle(h, bundleBytes)
	if err != nil {
		res.Skipped = true
		res.Reason = fmt.Sprintf("bundle extraction failed: %v", err)
		logBoot("warning: failed to extract %s (%v); skipping activation so Unraid boots cleanly", BundlePath(kver), err)
		return res, nil
	}
	res.Extracted = n
	logBoot("restored %d file(s) from %s", n, BundlePath(kver))

	// 6. Refresh kernel module dependencies and shared library cache.
	if depRes, err := h.Run(ctx, "depmod", "-a", kver); err != nil || depRes.ExitCode != 0 {
		logBoot("warning: depmod -a %s failed (exit %d): %s", kver, depRes.ExitCode, strings.TrimSpace(depRes.Stderr))
	}
	ensureDynamicLinkerConf(h)
	if _, err := h.LookPath("ldconfig"); err == nil {
		_, _ = h.Run(ctx, "ldconfig")
	}

	// 7. Release RunLock before activating via /etc/rc.d/rc.geforce-sriov start
	//    (which invokes `geforce-sriov activate` and acquires RunLock itself).
	releaseLock()
	if !opts.SkipActivate {
		rcRes, rcErr := h.Run(ctx, rootRel(h, RCScriptPath), "start")
		if rcErr != nil || rcRes.ExitCode != 0 {
			logBoot("warning: %s start exited %d: %s", RCScriptPath, rcRes.ExitCode, strings.TrimSpace(rcRes.Stderr))
		} else {
			res.Activated = true
			logBoot("activation succeeded for kernel %s", kver)
		}
	}
	return res, nil
}

// Import validates and extracts a prebuilt bundle-<kver>.tar.gz into RAM,
// runs depmod and ldconfig, and syncs to Unraid flash unless NoSync is set.
func Import(ctx context.Context, h sys.Host, bundlePath string, opts ImportOptions) (*ImportResult, error) {
	if opts.Out == nil {
		opts.Out = io.Discard
	}
	if opts.ErrOut == nil {
		opts.ErrOut = opts.Out
	}
	if strings.TrimSpace(opts.BinDir) == "" {
		opts.BinDir = DefaultBinDir
	}
	if err := validateBinDir(opts.BinDir); err != nil {
		return nil, err
	}

	data, err := h.ReadFile(bundlePath)
	if err != nil {
		return nil, fmt.Errorf("read bundle %s: %w", bundlePath, err)
	}

	// Verify sibling .sha256 sidecar (mandatory by default; fail closed unless --allow-unverified).
	shaCandidates := []string{
		strings.TrimSuffix(bundlePath, ".tar.gz") + ".sha256",
		bundlePath + ".sha256",
	}
	verified := false
	for _, cand := range shaCandidates {
		if shaBytes, serr := h.ReadFile(cand); serr == nil {
			if verr := VerifyBundleSHA256(data, string(shaBytes)); verr != nil {
				return nil, fmt.Errorf("verify %s against %s: %w", bundlePath, cand, verr)
			}
			verified = true
			break
		}
	}
	if !verified && !opts.AllowUnverified {
		return nil, fmt.Errorf("missing SHA-256 sidecar for %s (expected %s); refusing unverified import (pass --allow-unverified to override)", bundlePath, shaCandidates[0])
	}

	kver := opts.Kernel
	if kver == "" {
		kver, _ = h.KernelRelease()
	}
	sum := sha256Hex(data)
	res := &ImportResult{
		Kernel: kver,
		SHA256: sum,
	}

	if opts.DryRun {
		fmt.Fprintf(opts.Out, "[dry-run] would extract %s (sha256=%s) into /, run depmod -a %s and ldconfig\n", bundlePath, sum, kver)
		return res, nil
	}

	n, err := ExtractBundle(h, data)
	if err != nil {
		return nil, fmt.Errorf("extract %s: %w", bundlePath, err)
	}
	res.Extracted = n
	_ = sanitizeUnraidBuildRecords(h, kver)

	if kver != "" {
		if depRes, derr := h.Run(ctx, "depmod", "-a", kver); derr != nil || depRes.ExitCode != 0 {
			return res, fmt.Errorf("depmod -a %s failed: %v (%s)", kver, derr, strings.TrimSpace(depRes.Stderr))
		}
	}
	// Restore persisted /usr/local/share/geforce-sriov/ assets if absent in RAM.
	if _, err := h.Stat(rootRel(h, filepath.Join(DefaultShareDir, "kernel", "geforce_sriov.c"))); err != nil {
		_, _ = restoreShareFromFlash(h)
	}
	ensureDynamicLinkerConf(h)
	if _, err := h.LookPath("ldconfig"); err == nil {
		_, _ = h.Run(ctx, "ldconfig")
	}

	// Refresh /etc/modprobe.d/geforce-sriov-registry.conf (and its USB flash
	// mirror unless --no-sync is set) when /etc/geforce-sriov/config is present
	// so Unraid Docker upgrades pick up updated per-device registry dwords before Sync().
	if cfgData, cerr := h.ReadFile(rootRel(h, config.DefaultConfigPath)); cerr == nil {
		parsed, perr := config.Parse(cfgData)
		if perr != nil {
			fmt.Fprintf(opts.ErrOut, "geforce-sriov unraid import: warning: parse %s: %v\n", config.DefaultConfigPath, perr)
		} else if len(parsed.Config.BDFs) > 0 {
			scannedCards := loadBuildCards(h, "")
			var mpRes *driver.ModprobeResult
			var serr error
			if opts.NoSync {
				mpRes, serr = driver.SyncRegistryModprobeLocal(h, parsed.Config, scannedCards...)
			} else {
				mpRes, serr = driver.SyncRegistryModprobe(h, parsed.Config, scannedCards...)
			}
			if serr != nil {
				fmt.Fprintf(opts.ErrOut, "geforce-sriov unraid import: warning: sync %s: %v\n", driver.ModprobeRegistryPath, serr)
			} else if mpRes != nil {
				for _, w := range mpRes.Warnings {
					fmt.Fprintf(opts.ErrOut, "geforce-sriov unraid import: warning: %s\n", w)
				}
			}
		}
	}

	if !opts.NoSync {
		if fi, err := h.Stat(rootRel(h, "/boot/config")); err == nil && fi.IsDir() {
			if _, serr := Sync(ctx, h, SyncOptions{
				Kernel: kver,
				BinDir: opts.BinDir,
				Out:    opts.Out,
				ErrOut: opts.ErrOut,
			}); serr != nil {
				return res, fmt.Errorf("sync imported bundle to flash: %w", serr)
			}
			res.Synced = true
		}
	}
	return res, nil
}

// Uninstall cleanly removes Unraid flash persistence, /boot/config/go managed block,
// /boot/config/modprobe.d/geforce-sriov-*.conf, /etc/rc.d/rc.geforce-sriov, and
// /usr/local/emhttp/plugins/geforce-sriov/.
func Uninstall(ctx context.Context, h sys.Host, opts UninstallOptions) error {
	_ = ctx
	if opts.Out == nil {
		opts.Out = io.Discard
	}
	if opts.ErrOut == nil {
		opts.ErrOut = opts.Out
	}

	// 1. Strip managed block from /boot/config/go (preserving all user lines verbatim).
	if HasGoScriptBlock(h) {
		if opts.DryRun {
			fmt.Fprintf(opts.Out, "[dry-run] would remove managed geforce-sriov block from %s\n", GoScriptPath)
		} else {
			if changed, err := RemoveGoScriptBlock(h); err != nil {
				fmt.Fprintf(opts.ErrOut, "geforce-sriov unraid uninstall: warning: %v\n", err)
			} else if changed {
				fmt.Fprintf(opts.Out, "Removed managed geforce-sriov block from %s.\n", GoScriptPath)
			}
		}
	}

	// 2. Remove /boot/config/modprobe.d/geforce-sriov-*.conf.
	for _, base := range managedModprobeBasenames() {
		p := filepath.Join(FlashModprobeDir, base)
		full := rootRel(h, p)
		if _, err := h.Lstat(full); err == nil {
			if opts.DryRun {
				fmt.Fprintf(opts.Out, "[dry-run] would remove %s\n", p)
			} else {
				_ = h.Remove(full)
			}
		}
	}

	// 3. Remove /boot/config/plugins/geforce-sriov/, /etc/rc.d/rc.geforce-sriov,
	//    /usr/local/emhttp/plugins/geforce-sriov/, any restored prebuilt guest-tools ISO
	//    under /usr/local/share/geforce-sriov/, and any ld.so.conf.d drop-in.
	for _, p := range []string{FlashPluginDir, RCScriptPath, EmhttpPluginDir, ldSoConfDirPath} {
		full := rootRel(h, p)
		if _, err := h.Lstat(full); err == nil {
			if opts.DryRun {
				fmt.Fprintf(opts.Out, "[dry-run] would remove %s\n", p)
			} else {
				_ = h.RemoveAll(full)
			}
		}
	}
	if entries, err := h.ReadDir(rootRel(h, DefaultShareDir)); err == nil {
		for _, de := range entries {
			if de.IsDir() || !isPrebuiltGuestISOName(de.Name()) {
				continue
			}
			p := filepath.Join(DefaultShareDir, de.Name())
			if opts.DryRun {
				fmt.Fprintf(opts.Out, "[dry-run] would remove %s\n", p)
			} else {
				_ = h.Remove(rootRel(h, p))
			}
		}
	}
	// Remove any managed # geforce-sriov entry appended to /etc/ld.so.conf.
	if !opts.DryRun {
		stripManagedLdSoConfEntry(h)
	}
	return nil
}

func stripManagedLdSoConfEntry(h sys.Host) {
	ldConfPath := rootRel(h, "/etc/ld.so.conf")
	raw, err := h.ReadFile(ldConfPath)
	if err != nil {
		return
	}
	lines := strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n")
	out := make([]string, 0, len(lines))
	changed := false
	skipNextMultiarch := false
	for _, line := range lines {
		trim := strings.TrimSpace(line)
		if trim == "# geforce-sriov" {
			skipNextMultiarch = true
			changed = true
			continue
		}
		if skipNextMultiarch {
			skipNextMultiarch = false
			if trim == "/usr/lib/x86_64-linux-gnu" {
				changed = true
				continue
			}
		}
		out = append(out, line)
	}
	if changed {
		updated := strings.Join(out, "\n")
		if updated != "" {
			updated += "\n"
		}
		_ = h.AtomicWriteFile(ldConfPath, []byte(updated), 0o644)
	}
}

// CheckStatus inspects Unraid flash synchronization state for the running kernel.
func CheckStatus(h sys.Host) FlashStatus {
	kver, _ := h.KernelRelease()
	st := FlashStatus{
		UnraidVersion: sys.UnraidVersion(h),
		Kernel:        kver,
		BundlePath:    BundlePath(kver),
	}
	if fi, err := h.Stat(rootRel(h, "/boot/config")); err == nil && fi.IsDir() {
		st.FlashPresent = true
	}
	if _, err := h.Stat(rootRel(h, FlashBinaryPath)); err == nil {
		st.BinaryPresent = true
	}
	if _, err := h.Stat(rootRel(h, RCScriptPath)); err == nil {
		st.RCScriptPresent = true
	}
	if _, err := h.Stat(rootRel(h, EmhttpDisksMountedHookPath)); err == nil {
		if _, err2 := h.Stat(rootRel(h, EmhttpStartedHookPath)); err2 == nil {
			st.EmhttpHookExists = true
		}
	}
	st.GoBlockPresent = HasGoScriptBlock(h)

	if kver != "" {
		bundleFile := rootRel(h, BundlePath(kver))
		if bundleFi, err := h.Stat(bundleFile); err == nil && bundleFi.Mode().IsRegular() {
			st.BundlePresent = true
			var wantSHA string
			if shaBytes, serr := h.ReadFile(rootRel(h, BundleSHA256Path(kver))); serr == nil {
				wantSHA = parseSHA256Text(shaBytes)
			}
			var mf bundleManifest
			hasManifest := false
			if mfBytes, merr := h.ReadFile(rootRel(h, BundleManifestPath(kver))); merr == nil {
				mf, hasManifest = parseBundleManifest(mfBytes)
			}

			// Fast path for large bundles (> 1 MiB) with a matching manifest sidecar:
			// avoid reading/gzipping 140 MiB of modules on every routine `status` call.
			// Full cryptographic SHA-256 verification always runs on `boot`, `import`, and `sync`.
			if bundleFi.Size() > fastStatusHashLimit && hasManifest && len(wantSHA) == 64 {
				if mf.bundleSHA == wantSHA && mf.bundleSize == bundleFi.Size() {
					st.BundleSHA256 = wantSHA
					st.BundleSHAValid = true
				}
			} else if bundleBytes, rerr := h.ReadFile(bundleFile); rerr == nil {
				st.BundleSHA256 = sha256Hex(bundleBytes)
				if len(wantSHA) == 64 && st.BundleSHA256 == wantSHA {
					st.BundleSHAValid = true
				}
			}

			if hasManifest && st.BundleSHAValid && mf.bundleSHA == st.BundleSHA256 {
				st.BundleInSync = manifestMatchesRAM(h, kver, mf)
			} else if st.BundleSHA256 != "" {
				if _, packSHA, _, perr := PackBundle(h, kver); perr == nil && packSHA == st.BundleSHA256 {
					st.BundleInSync = true
				}
			}
		}
	}

	ramCfg, ramErr := h.ReadFile(rootRel(h, config.DefaultConfigPath))
	flashCfg, flashErr := h.ReadFile(rootRel(h, FlashConfigPath))
	if ramErr != nil && flashErr != nil {
		st.ConfigInSync = true
	} else if ramErr == nil && flashErr == nil && bytes.Equal(ramCfg, flashCfg) {
		st.ConfigInSync = true
	}

	st.ModprobeInSync = true
	for _, base := range managedModprobeBasenames() {
		ramData, ramErr := h.ReadFile(rootRel(h, filepath.Join(driver.ModprobeDir, base)))
		flashData, flashErr := h.ReadFile(rootRel(h, filepath.Join(FlashModprobeDir, base)))
		if (ramErr == nil) != (flashErr == nil) || (ramErr == nil && !bytes.Equal(ramData, flashData)) {
			st.ModprobeInSync = false
			break
		}
	}
	return st
}

func managedModprobeBasenames() []string {
	return []string{
		filepath.Base(driver.ModprobeNvidiaPath),
		filepath.Base(driver.ModprobeRegistryPath),
		filepath.Base(driver.ModprobeAutoloadPath),
		filepath.Base(driver.ModprobeDisplayPath),
	}
}

func mirrorModprobeToFlash(h sys.Host, changedFiles *[]string) error {
	flashDir := rootRel(h, FlashModprobeDir)
	for _, base := range managedModprobeBasenames() {
		ramPath := rootRel(h, filepath.Join(driver.ModprobeDir, base))
		flashPath := filepath.Join(flashDir, base)
		if data, err := h.ReadFile(ramPath); err == nil {
			if err := h.MkdirAll(flashDir, 0o755); err != nil {
				return fmt.Errorf("create %s: %w", FlashModprobeDir, err)
			}
			if changed, err := writeFileIfDifferent(h, flashPath, data, 0o644); err != nil {
				return fmt.Errorf("mirror %s to flash: %w", base, err)
			} else if changed && changedFiles != nil {
				*changedFiles = append(*changedFiles, filepath.Join(FlashModprobeDir, base))
			}
		} else if _, statErr := h.Lstat(flashPath); statErr == nil {
			_ = h.Remove(flashPath)
			if changedFiles != nil {
				*changedFiles = append(*changedFiles, filepath.Join(FlashModprobeDir, base))
			}
		}
	}
	return nil
}

func restoreModprobeFromFlash(h sys.Host) {
	ramDir := rootRel(h, driver.ModprobeDir)
	for _, base := range managedModprobeBasenames() {
		flashPath := rootRel(h, filepath.Join(FlashModprobeDir, base))
		if data, err := h.ReadFile(flashPath); err == nil {
			_ = h.MkdirAll(ramDir, 0o755)
			_, _ = writeFileIfDifferent(h, filepath.Join(ramDir, base), data, 0o644)
		}
	}
}

func resolveStaticBinarySource(h sys.Host, explicit, binDir string) string {
	candidates := []string{
		explicit,
		rootRel(h, filepath.Join(binDir, "geforce-sriov")),
		rootRel(h, "/usr/local/bin/geforce-sriov"),
	}
	if exe, err := h.Readlink(h.ProcPath("self", "exe")); err == nil && exe != "" {
		candidates = append(candidates, strings.TrimSuffix(exe, " (deleted)"))
	}
	for _, c := range candidates {
		if c == "" {
			continue
		}
		if fi, err := h.Stat(c); err == nil && fi.Mode().IsRegular() && fi.Size() > 0 {
			return c
		}
	}
	return ""
}

type cliAliasResult struct {
	Installed []string
	Skipped   []string
}

func pathExistsAny(h sys.Host, p string) bool {
	_, err := h.Lstat(p)
	return err == nil
}

func isGeforceSriovSymlink(h sys.Host, linkPath string) bool {
	lfi, err := h.Lstat(linkPath)
	if err != nil || lfi.Mode()&fs.ModeSymlink == 0 {
		return false
	}
	target, err := h.Readlink(linkPath)
	if err != nil || target == "" {
		return false
	}
	return filepath.Base(target) == "geforce-sriov"
}

// findForeignGS mirrors scripts/install-cli-aliases.sh: reports any existing
// non-geforce-sriov gs binary/file/symlink in binDir, /usr/bin, /bin, LookPath,
// or PATH so Ghostscript (gs) is never overwritten or shadowed.
func findForeignGS(h sys.Host, binDir string) string {
	logicalLink := filepath.Join(binDir, "gs")
	gsLink := rootRel(h, logicalLink)

	// 1. Existing non-geforce-sriov entry at target path itself.
	if pathExistsAny(h, gsLink) && !isGeforceSriovSymlink(h, gsLink) {
		return logicalLink
	}

	// 2. Standard system bin directories (/usr/bin, /bin).
	for _, sysDir := range []string{"/usr/bin", "/bin"} {
		candLogical := filepath.Join(sysDir, "gs")
		candHost := rootRel(h, candLogical)
		if pathExistsAny(h, candHost) && !isGeforceSriovSymlink(h, candHost) {
			return candLogical
		}
	}

	// 3. LookPath("gs").
	if found, err := h.LookPath("gs"); err == nil && found != "" {
		foundClean := filepath.Clean(found)
		foundHost := foundClean
		if filepath.IsAbs(foundClean) {
			foundHost = rootRel(h, foundClean)
		}
		if foundClean != filepath.Clean(logicalLink) &&
			foundClean != filepath.Clean(gsLink) &&
			!isGeforceSriovSymlink(h, foundHost) &&
			!isGeforceSriovSymlink(h, foundClean) {
			return found
		}
	}

	// 4. Every directory in PATH.
	if pathEnv := h.Getenv("PATH"); pathEnv != "" {
		for _, dir := range filepath.SplitList(pathEnv) {
			if dir == "" {
				continue
			}
			candLogical := filepath.Join(dir, "gs")
			candHost := rootRel(h, candLogical)
			if filepath.Clean(candHost) == filepath.Clean(gsLink) {
				continue
			}
			if fi, err := h.Stat(candHost); err == nil && !fi.IsDir() && fi.Mode().Perm()&0o111 != 0 && !isGeforceSriovSymlink(h, candHost) {
				return candLogical
			}
		}
	}

	return ""
}

func syncCLISymlinks(h sys.Host, binDir string, dryRun bool) cliAliasResult {
	var res cliAliasResult

	// 1. gsriov -> geforce-sriov: never remove or overwrite a foreign entry.
	gsriovLogical := filepath.Join(binDir, "gsriov")
	gsriovLink := rootRel(h, gsriovLogical)
	if pathExistsAny(h, gsriovLink) && !isGeforceSriovSymlink(h, gsriovLink) {
		res.Skipped = append(res.Skipped, fmt.Sprintf("gsriov (existing %s)", gsriovLogical))
	} else {
		if !dryRun {
			if cur, err := h.Readlink(gsriovLink); err != nil || cur != "geforce-sriov" {
				if isGeforceSriovSymlink(h, gsriovLink) {
					_ = h.Remove(gsriovLink)
				}
				_ = h.Symlink("geforce-sriov", gsriovLink)
			}
		}
		res.Installed = append(res.Installed, "gsriov")
	}

	// 2. gs -> geforce-sriov: skip whenever any foreign gs exists (e.g. Ghostscript).
	if foreign := findForeignGS(h, binDir); foreign != "" {
		res.Skipped = append(res.Skipped, fmt.Sprintf("gs (existing %s)", foreign))
		return res
	}
	gsLogical := filepath.Join(binDir, "gs")
	gsLink := rootRel(h, gsLogical)
	if !dryRun {
		if cur, err := h.Readlink(gsLink); err != nil || cur != "geforce-sriov" {
			if isGeforceSriovSymlink(h, gsLink) {
				_ = h.Remove(gsLink)
			}
			_ = h.Symlink("geforce-sriov", gsLink)
		}
	}
	res.Installed = append(res.Installed, "gs")
	return res
}

func planCLISymlinks(h sys.Host, binDir string) cliAliasResult {
	return syncCLISymlinks(h, binDir, true)
}

func installCLISymlinks(h sys.Host, binDir string) cliAliasResult {
	return syncCLISymlinks(h, binDir, false)
}

func writeFileIfDifferent(h sys.Host, dest string, data []byte, perm fs.FileMode) (bool, error) {
	if existing, err := h.ReadFile(dest); err == nil && bytes.Equal(existing, data) {
		return false, nil
	}
	if err := h.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return false, err
	}
	if err := h.AtomicWriteFile(dest, data, perm); err != nil {
		return false, err
	}
	return true, nil
}

func writerIsBootLog(h sys.Host, w io.Writer) bool {
	type statter interface {
		Stat() (fs.FileInfo, error)
	}
	sw, ok := w.(statter)
	if !ok {
		return false
	}
	wfi, err := sw.Stat()
	if err != nil {
		return false
	}
	lfi, err := h.Stat(rootRel(h, BootLogPath))
	if err != nil {
		return false
	}
	return os.SameFile(wfi, lfi)
}

func appendBootLog(h sys.Host, line string) {
	p := rootRel(h, BootLogPath)
	var buf bytes.Buffer
	if existing, err := h.ReadFile(p); err == nil {
		buf.Write(existing)
	}
	buf.WriteString(line)
	_ = h.MkdirAll(filepath.Dir(p), 0o755)
	_ = h.WriteFile(p, buf.Bytes(), 0o644)
}

func hasKernelSkip(h sys.Host) bool {
	cmdline, err := h.Cmdline()
	if err != nil {
		return false
	}
	for _, tok := range strings.Fields(cmdline) {
		if tok == "geforce_sriov.skip" || strings.HasPrefix(tok, "geforce_sriov.skip=") {
			return true
		}
	}
	return false
}
