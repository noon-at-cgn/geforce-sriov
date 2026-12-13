// SPDX-License-Identifier: MIT

package driver

import (
	"context"
	"fmt"
	"path/filepath"
	"sort"
	"strings"

	"github.com/noon-at-cgn/geforce-sriov/internal/config"
	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
)

// HostModuleRecord tracks one optional host-only kernel module (.ko*) created
// and installed by geforce-sriov (never pre-existing/stock host modules).
type HostModuleRecord struct {
	Kernel string
	Module string
	SHA256 string
	Path   string // logical absolute path (before h.RootPath)
}

// HostModulesResult summarizes removed or kept tracked host-only kernel modules.
type HostModulesResult struct {
	Removed  []string
	Kernels  []string
	Warnings []string
}

func isHostOnlyModule(mod string) bool {
	switch mod {
	case "nvidia-uvm", "nvidia-modeset", "nvidia-drm", "nvidia-peermem":
		return true
	default:
		return false
	}
}

func wantHostOnlyModule(mod string, cfg config.Config) bool {
	switch mod {
	case "nvidia-uvm":
		return cfg.HostCUDA
	case "nvidia-modeset", "nvidia-drm":
		return cfg.KeepBootDisplay()
	case "nvidia-peermem":
		return cfg.DCUnlocks
	default:
		return true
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

func loadHostModulesManifest(h sys.Host) ([]HostModuleRecord, error) {
	p := h.RootPath(strings.TrimPrefix(config.HostModulesManifestPath, "/"))
	data, err := h.ReadFile(p)
	if err != nil {
		return nil, err
	}
	var out []HostModuleRecord
	for _, raw := range strings.Split(string(data), "\n") {
		line := strings.TrimSpace(strings.TrimSuffix(raw, "\r"))
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		parts := strings.SplitN(line, " ", 4)
		if len(parts) != 4 {
			continue
		}
		out = append(out, HostModuleRecord{
			Kernel: parts[0],
			Module: parts[1],
			SHA256: parts[2],
			Path:   parts[3],
		})
	}
	return out, nil
}

func saveHostModulesManifest(h sys.Host, recs []HostModuleRecord) error {
	p := h.RootPath(strings.TrimPrefix(config.HostModulesManifestPath, "/"))
	if len(recs) == 0 {
		_ = h.Remove(p)
		return nil
	}
	sorted := append([]HostModuleRecord(nil), recs...)
	sort.Slice(sorted, func(i, j int) bool {
		if sorted[i].Kernel != sorted[j].Kernel {
			return sorted[i].Kernel < sorted[j].Kernel
		}
		if sorted[i].Module != sorted[j].Module {
			return sorted[i].Module < sorted[j].Module
		}
		return sorted[i].Path < sorted[j].Path
	})
	if err := h.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	var b strings.Builder
	for _, r := range sorted {
		fmt.Fprintf(&b, "%s %s %s %s\n", r.Kernel, r.Module, r.SHA256, r.Path)
	}
	return h.AtomicWriteFile(p, []byte(b.String()), 0o644)
}

func hasHostModuleRecord(recs []HostModuleRecord, kernel, mod string) bool {
	for _, r := range recs {
		if r.Kernel == kernel && r.Module == mod {
			return true
		}
	}
	return false
}

func upsertHostModuleRecord(recs []HostModuleRecord, rec HostModuleRecord) []HostModuleRecord {
	for i := range recs {
		if recs[i].Kernel == rec.Kernel && recs[i].Module == rec.Module {
			recs[i] = rec
			return recs
		}
	}
	return append(recs, rec)
}

// recordInstalledHostModule records a geforce-sriov-installed host-only module
// in host-modules-manifest. Pre-existing/stock modules that were already on
// disk before geforce-sriov ever tracked them are NEVER recorded, so they are
// never deleted on option transitions or uninstall.
func recordInstalledHostModule(h sys.Host, kernel, mod, installedFullPath string, raw []byte, preExisting bool) error {
	if !isHostOnlyModule(mod) || kernel == "" || installedFullPath == "" {
		return nil
	}
	recs, _ := loadHostModulesManifest(h)
	alreadyOwned := hasHostModuleRecord(recs, kernel, mod)
	if preExisting && !alreadyOwned {
		return nil
	}
	recs = upsertHostModuleRecord(recs, HostModuleRecord{
		Kernel: kernel,
		Module: mod,
		SHA256: sha256Hex(raw),
		Path:   logicalHostPath(h, installedFullPath),
	})
	return saveHostModulesManifest(h, recs)
}

// PruneHostModules removes geforce-sriov-installed host-only kernel modules for
// targetKernel that are no longer requested by cfg (for example nvidia-uvm when
// --host-cuda off, or nvidia-modeset/nvidia-drm when --host-display off).
// Pre-existing/stock modules and externally modified files are never removed.
func PruneHostModules(ctx context.Context, h sys.Host, targetKernel string, cfg config.Config, runDepmod bool) (*HostModulesResult, error) {
	res := &HostModulesResult{}
	recs, err := loadHostModulesManifest(h)
	if err != nil || len(recs) == 0 {
		return res, nil
	}

	var remaining []HostModuleRecord
	kernelChanged := make(map[string]bool)
	manifestChanged := false

	for _, r := range recs {
		if r.Kernel != targetKernel || !isHostOnlyModule(r.Module) || wantHostOnlyModule(r.Module, cfg) {
			remaining = append(remaining, r)
			continue
		}
		// Keep prebuilt nvidia-uvm.ko on headerless Unraid hosts so enabling
		// host_cuda later works without requiring kernel headers or a Docker rebuild.
		if r.Module == "nvidia-uvm" && (sys.IsUnraid(h) || strings.HasSuffix(targetKernel, "-Unraid")) {
			remaining = append(remaining, r)
			continue
		}
		full := h.RootPath(strings.TrimPrefix(r.Path, "/"))
		if _, err := h.Lstat(full); err != nil {
			manifestChanged = true
			continue
		}
		sum, err := sys.FileSHA256(h, full)
		if err != nil || sum != r.SHA256 {
			res.Warnings = append(res.Warnings, fmt.Sprintf("kept %s (changed since install)", r.Path))
			remaining = append(remaining, r)
			continue
		}
		if err := h.Remove(full); err != nil {
			res.Warnings = append(res.Warnings, fmt.Sprintf("remove %s: %v", r.Path, err))
			remaining = append(remaining, r)
			continue
		}
		manifestChanged = true
		kernelChanged[r.Kernel] = true
		res.Removed = append(res.Removed, r.Path)
	}

	if manifestChanged {
		if err := saveHostModulesManifest(h, remaining); err != nil {
			return res, err
		}
	}

	for k := range kernelChanged {
		res.Kernels = append(res.Kernels, k)
	}
	sort.Strings(res.Kernels)

	if runDepmod {
		for _, k := range res.Kernels {
			if depRes, err := h.Run(ctx, "depmod", "-a", k); err != nil || depRes.ExitCode != 0 {
				res.Warnings = append(res.Warnings, fmt.Sprintf("depmod -a %s failed: %v (%s)", k, err, strings.TrimSpace(depRes.Stderr)))
			}
		}
	}

	return res, nil
}

// RemoveInstalledHostModules removes all unchanged geforce-sriov-installed
// host-only kernel modules across every tracked kernel (used by uninstall).
// Pre-existing/stock modules and externally modified files are never removed.
func RemoveInstalledHostModules(ctx context.Context, h sys.Host, dryRun bool) (*HostModulesResult, error) {
	_ = ctx
	res := &HostModulesResult{}
	recs, err := loadHostModulesManifest(h)
	if err != nil || len(recs) == 0 {
		return res, nil
	}

	var remaining []HostModuleRecord
	kernelChanged := make(map[string]bool)
	manifestChanged := false

	for _, r := range recs {
		if !isHostOnlyModule(r.Module) {
			remaining = append(remaining, r)
			continue
		}
		full := h.RootPath(strings.TrimPrefix(r.Path, "/"))
		if _, err := h.Lstat(full); err != nil {
			manifestChanged = true
			continue
		}
		sum, err := sys.FileSHA256(h, full)
		if err != nil || sum != r.SHA256 {
			res.Warnings = append(res.Warnings, fmt.Sprintf("kept %s (changed since install)", r.Path))
			remaining = append(remaining, r)
			continue
		}
		if dryRun {
			res.Removed = append(res.Removed, r.Path)
			kernelChanged[r.Kernel] = true
			continue
		}
		if err := h.Remove(full); err != nil {
			res.Warnings = append(res.Warnings, fmt.Sprintf("remove %s: %v", r.Path, err))
			remaining = append(remaining, r)
			continue
		}
		manifestChanged = true
		kernelChanged[r.Kernel] = true
		res.Removed = append(res.Removed, r.Path)
	}

	if !dryRun && manifestChanged {
		if err := saveHostModulesManifest(h, remaining); err != nil {
			return res, err
		}
	}

	for k := range kernelChanged {
		res.Kernels = append(res.Kernels, k)
	}
	sort.Strings(res.Kernels)

	return res, nil
}
