package driver

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"

	"github.com/noon-at-cgn/geforce-sriov/internal/devices"
	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
)

var symlinkTmpSeq atomic.Uint64

const pluginCopySuffix = ".geforce-sriov"

var pluginSearchDirs = []string{
	"/usr/lib/x86_64-linux-gnu",
	"/usr/lib64",
	"/usr/lib",
}

// PluginResult reports the synchronized state of libnvidia-vgpu.so for the
// installed host driver.
type PluginResult struct {
	Path          string
	StockPath     string
	LinkPath      string
	SHA256        string
	StockSHA256   string
	GrCapsApplied bool
	Changed       bool
	Warnings      []string
}

// FindPlugin locates NVIDIA's stock libnvidia-vgpu.so.<driverVer> and its
// sibling libnvidia-vgpu.so symlink path.
func FindPlugin(h sys.Host, driverVer string) (stockPath, linkPath string, err error) {
	if driverVer == "" {
		return "", "", fmt.Errorf("driver version is empty; cannot locate libnvidia-vgpu.so")
	}
	wantName := "libnvidia-vgpu.so." + driverVer
	for _, relDir := range pluginSearchDirs {
		dir := h.RootPath(strings.TrimPrefix(relDir, "/"))
		cand := filepath.Join(dir, wantName)
		fi, err := h.Stat(cand)
		if err == nil && fi.Mode().IsRegular() {
			return cand, filepath.Join(dir, "libnvidia-vgpu.so"), nil
		}
	}
	return "", "", fmt.Errorf("libnvidia-vgpu.so.%s not found in %s", driverVer, strings.Join(pluginSearchDirs, ", "))
}

// activePluginVersion returns the NVIDIA vGPU host driver version referenced by
// the libnvidia-vgpu.so symlink (stripping any .geforce-sriov suffix), or ""
// if no versioned symlink target is found.
func activePluginVersion(h sys.Host) string {
	for _, relDir := range pluginSearchDirs {
		linkPath := h.RootPath(strings.TrimPrefix(relDir, "/"), "libnvidia-vgpu.so")
		target, err := h.Readlink(linkPath)
		if err != nil {
			continue
		}
		base := filepath.Base(target)
		base = strings.TrimSuffix(base, pluginCopySuffix)
		if ver, ok := strings.CutPrefix(base, "libnvidia-vgpu.so."); ok && devices.VersionMajor(ver) > 0 {
			return ver
		}
	}
	return ""
}

// hasAnyInstalledPlugin reports whether any stock libnvidia-vgpu.so.<ver>
// regular file exists in the standard plugin directories.
func hasAnyInstalledPlugin(h sys.Host) bool {
	for _, relDir := range pluginSearchDirs {
		dir := h.RootPath(strings.TrimPrefix(relDir, "/"))
		entries, err := h.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, de := range entries {
			name := de.Name()
			if !strings.HasPrefix(name, "libnvidia-vgpu.so.") || strings.HasSuffix(name, pluginCopySuffix) {
				continue
			}
			ver := strings.TrimPrefix(name, "libnvidia-vgpu.so.")
			if devices.VersionMajor(ver) == 0 {
				continue
			}
			if fi, err := h.Stat(filepath.Join(dir, name)); err == nil && fi.Mode().IsRegular() {
				return true
			}
		}
	}
	return false
}

// SyncPlugin synchronizes libnvidia-vgpu.so for driverVer:
//
//   - R580 / R620 (devices.NeedsGrCaps == true): creates patched
//     libnvidia-vgpu.so.<ver>.geforce-sriov via patcher.PatchGrCaps, removes
//     any stale .geforce-sriov copies from older driver versions, and points
//     libnvidia-vgpu.so to the patched copy.
//   - Other majors (devices.NeedsGrCaps == false): keeps NVIDIA's stock
//     libnvidia-vgpu.so.<ver> untouched, removes any leftover .geforce-sriov
//     copy, and points libnvidia-vgpu.so to stock.
//
// B8 & Bloat #23 fix: stray libnvidia-vgpu.so.* files produce a clear warning
// (never a refusal!), and warning wording matches whether the active major uses
// a patched copy (R580/R620) or NVIDIA's stock plugin.
func SyncPlugin(h sys.Host, patcher Patcher, driverVer string) (*PluginResult, error) {
	stockPath, linkPath, err := FindPlugin(h, driverVer)
	if err != nil {
		return nil, err
	}

	stockBytes, err := h.ReadFile(stockPath)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", stockPath, err)
	}
	stockSum := sha256Hex(stockBytes)

	dir := filepath.Dir(stockPath)
	stockBase := filepath.Base(stockPath)
	needsCopy := devices.NeedsGrCaps(driverVer)

	res := &PluginResult{
		StockPath:   stockPath,
		LinkPath:    linkPath,
		StockSHA256: stockSum,
	}

	// Clean up leftover .geforce-sriov copies and warn (never refuse!) on stray plugins.
	if entries, err := h.ReadDir(dir); err == nil {
		wantCopyBase := stockBase + pluginCopySuffix
		for _, de := range entries {
			name := de.Name()
			if !strings.HasPrefix(name, "libnvidia-vgpu.so.") {
				continue
			}
			if name == stockBase {
				continue
			}
			full := filepath.Join(dir, name)
			if strings.HasSuffix(name, pluginCopySuffix) {
				if !needsCopy || name != wantCopyBase {
					if rmErr := h.Remove(full); rmErr != nil {
						res.Warnings = append(res.Warnings, fmt.Sprintf("could not remove leftover plugin copy %s: %v", full, rmErr))
					} else {
						res.Changed = true
					}
				}
				continue
			}
			// Stray non-matching libnvidia-vgpu.so.<other> file: warn (never refuse).
			if needsCopy {
				res.Warnings = append(res.Warnings, fmt.Sprintf(
					"stray %s sits beside %s; nvidia-vgpu-mgr loads via %s (pointing to the patched plugin copy %s)",
					full, stockBase, linkPath, wantCopyBase,
				))
			} else {
				res.Warnings = append(res.Warnings, fmt.Sprintf(
					"stray %s sits beside %s; nvidia-vgpu-mgr loads via %s (pointing to NVIDIA's stock plugin %s)",
					full, stockBase, linkPath, stockBase,
				))
			}
		}
	}

	if needsCopy {
		if patcher == nil {
			return nil, fmt.Errorf("patcher is required for R%d plugin-gr-caps", devices.VersionMajor(driverVer))
		}
		patched, patchedSHA, err := patcher.PatchGrCaps(stockBytes)
		if err != nil {
			return nil, fmt.Errorf("patch plugin-gr-caps on %s: %w", stockPath, err)
		}
		if patchedSHA == "" {
			patchedSHA = sha256Hex(patched)
		}
		copyPath := stockPath + pluginCopySuffix
		copyBase := filepath.Base(copyPath)

		existingSHA, _ := sys.FileSHA256(h, copyPath)
		if existingSHA != patchedSHA {
			if err := h.AtomicWriteFile(copyPath, patched, 0o755); err != nil {
				return nil, fmt.Errorf("write patched plugin %s: %w", copyPath, err)
			}
			res.Changed = true
		}

		linkChanged, err := ensureSymlink(h, linkPath, copyBase)
		if err != nil {
			return nil, fmt.Errorf("update plugin symlink %s -> %s: %w", linkPath, copyBase, err)
		}
		if linkChanged {
			res.Changed = true
		}
		res.Path = copyPath
		res.SHA256 = patchedSHA
		res.GrCapsApplied = true
		return res, nil
	}

	// Non-gr-caps majors: keep NVIDIA's stock plugin untouched and ensure libnvidia-vgpu.so -> stock.
	linkChanged, err := ensureSymlink(h, linkPath, stockBase)
	if err != nil {
		return nil, fmt.Errorf("update plugin symlink %s -> %s: %w", linkPath, stockBase, err)
	}
	if linkChanged {
		res.Changed = true
	}
	res.Path = stockPath
	res.SHA256 = stockSum
	res.GrCapsApplied = false
	return res, nil
}

// RestorePlugin restores libnvidia-vgpu.so to point to stock (if present) and
// removes any .geforce-sriov patched copies.
func RestorePlugin(h sys.Host, driverVer string) error {
	for _, relDir := range pluginSearchDirs {
		dir := h.RootPath(strings.TrimPrefix(relDir, "/"))
		entries, err := h.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, de := range entries {
			name := de.Name()
			if strings.HasPrefix(name, "libnvidia-vgpu.so.") && strings.HasSuffix(name, pluginCopySuffix) {
				_ = h.Remove(filepath.Join(dir, name))
			}
		}
	}
	if driverVer != "" {
		if stockPath, linkPath, err := FindPlugin(h, driverVer); err == nil {
			_, _ = ensureSymlink(h, linkPath, filepath.Base(stockPath))
		}
	}
	return nil
}

func ensureSymlink(h sys.Host, linkPath, target string) (bool, error) {
	if cur, err := h.Readlink(linkPath); err == nil && cur == target {
		return false, nil
	}
	// Atomically swap existing symlinks via a temporary sibling + Rename so
	// concurrent readers (dlopen / daemons) never hit a transient ENOENT window.
	tmpLink := fmt.Sprintf("%s.gs-tmp-%d-%d", linkPath, os.Getpid(), symlinkTmpSeq.Add(1))
	if err := h.Symlink(target, tmpLink); err == nil {
		if rerr := h.Rename(tmpLink, linkPath); rerr == nil {
			return true, nil
		}
		_ = h.Remove(tmpLink)
	}
	if _, err := h.Lstat(linkPath); err == nil {
		if err := h.Remove(linkPath); err != nil {
			return false, err
		}
	}
	if err := h.Symlink(target, linkPath); err != nil {
		return false, err
	}
	return true, nil
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}
