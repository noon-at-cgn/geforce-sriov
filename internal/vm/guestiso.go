package vm

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/noon-at-cgn/geforce-sriov/internal/config"
	"github.com/noon-at-cgn/geforce-sriov/internal/devices"
	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
)

const (
	// DefaultGuestISOPath is the default combined guest-tools ISO path on non-Proxmox hosts.
	DefaultGuestISOPath = "/var/lib/geforce-sriov/guest-tools.iso"
	// GuestToolsISOName is the ISO filename placed in Proxmox ISO storage.
	GuestToolsISOName = "geforce-sriov-guest-tools.iso"
	// GuestToolsRecordFile records the placed ISO volume ID and filesystem path.
	GuestToolsRecordFile = "/var/lib/geforce-sriov/guest-tools.rec"
)

// GuestDriverFile describes an optional extracted NVIDIA guest driver installer
// to bundle into the combined guest-tools ISO.
type GuestDriverFile struct {
	Path    string
	Version string
	SHA256  string // computed via sys.FileSHA256 if empty
}

// BuildISOOpts configures combined guest-tools ISO generation.
type BuildISOOpts struct {
	GuestToolsDir string
	LinuxDriver   *GuestDriverFile
	WindowsDriver *GuestDriverFile
	OutputPath    string // optional override; resolved via LocateGuestISO when empty
	Storage       string // optional Proxmox storage override
}

// GuestISOLocation describes where the guest-tools ISO lives on this host.
type GuestISOLocation struct {
	Proxmox bool
	Storage string
	VolID   string // e.g. "local:iso/geforce-sriov-guest-tools.iso" on Proxmox
	Path    string // host filesystem path
}

// VMRef returns the ISO reference a hypervisor VM config should use
// (Proxmox volume ID on Proxmox, filesystem path elsewhere).
func (l GuestISOLocation) VMRef() string {
	if l.Proxmox && l.VolID != "" {
		return l.VolID
	}
	return l.Path
}

// BuildISOResult summarizes a completed combined guest-tools ISO build.
type BuildISOResult struct {
	Location     GuestISOLocation
	SHA256       string
	Tool         string // "xorriso" or "genisoimage"
	ManifestText string
}

// ListProxmoxISOStorages returns Proxmox storage names configured to hold ISO
// images, querying `pvesm status --content iso` first and falling back to
// parsing `/etc/pve/storage.cfg`.
func ListProxmoxISOStorages(ctx context.Context, h sys.Host) []string {
	var out []string
	seen := make(map[string]bool)
	add := func(name string) {
		name = strings.TrimSpace(name)
		if name != "" && !seen[name] {
			seen[name] = true
			out = append(out, name)
		}
	}

	if _, err := h.LookPath("pvesm"); err == nil {
		if res, err := h.Run(ctx, "pvesm", "status", "--content", "iso"); err == nil && res.ExitCode == 0 {
			for i, raw := range strings.Split(res.Stdout, "\n") {
				if i == 0 {
					continue
				}
				fields := strings.Fields(raw)
				if len(fields) > 0 && !strings.EqualFold(fields[0], "Name") {
					add(fields[0])
				}
			}
		}
	}

	if len(out) == 0 {
		if data, err := h.ReadFile(h.RootPath("etc", "pve", "storage.cfg")); err == nil {
			for _, name := range parseProxmoxStorageCfgISO(string(data)) {
				add(name)
			}
		}
	}

	return out
}

func parseProxmoxStorageCfgISO(raw string) []string {
	var out []string
	var curName string
	var curHasISO bool
	var curDisabled bool
	flush := func() {
		if curName != "" && curHasISO && !curDisabled {
			out = append(out, curName)
		}
		curName = ""
		curHasISO = false
		curDisabled = false
	}

	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimRight(line, "\r")
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		// New stanza header starts at column 0: "<type>: <name>"
		if line[0] != ' ' && line[0] != '\t' {
			flush()
			if _, after, ok := strings.Cut(trimmed, ":"); ok {
				curName = strings.TrimSpace(after)
			}
			continue
		}
		if curName == "" {
			continue
		}
		fields := strings.Fields(trimmed)
		if len(fields) == 0 {
			continue
		}
		switch fields[0] {
		case "disable":
			curDisabled = true
		case "content":
			if len(fields) >= 2 {
				for _, tok := range strings.Split(fields[1], ",") {
					if strings.TrimSpace(tok) == "iso" {
						curHasISO = true
					}
				}
			}
		}
	}
	flush()
	return out
}

func formatISOStorageHint(ctx context.Context, h sys.Host) string {
	avail := ListProxmoxISOStorages(ctx, h)
	if len(avail) == 0 {
		return ""
	}
	return fmt.Sprintf(" (available ISO storages: %s)", strings.Join(avail, ", "))
}

// LocateGuestISO resolves the guest-tools ISO storage location for this host.
func LocateGuestISO(ctx context.Context, h sys.Host, cfg config.Config, storageOverride string) (GuestISOLocation, error) {
	isPVE := isProxmoxHost(h)
	if !isPVE && storageOverride == "" {
		if sys.IsUnraid(h) {
			mediaDir := readUnraidMediaDir(h)
			return GuestISOLocation{
				Proxmox: false,
				Path:    h.RootPath(strings.TrimPrefix(filepath.Join(mediaDir, GuestToolsISOName), "/")),
			}, nil
		}
		return GuestISOLocation{
			Proxmox: false,
			Path:    h.RootPath("var", "lib", "geforce-sriov", "guest-tools.iso"),
		}, nil
	}

	storage := strings.TrimSpace(storageOverride)
	if storage == "" {
		storage = strings.TrimSpace(cfg.GuestToolsStorage)
	}
	if storage == "" {
		storage = config.DefaultStorage
	}
	volid := fmt.Sprintf("%s:iso/%s", storage, GuestToolsISOName)

	if _, err := h.LookPath("pvesm"); err == nil {
		stRes, stErr := h.Run(ctx, "pvesm", "status", "--content", "iso", "--storage", storage)
		if stErr != nil || stRes.ExitCode != 0 {
			return GuestISOLocation{}, fmt.Errorf("Proxmox storage %q is not defined or pvesm failed: %s%s", storage, strings.TrimSpace(stRes.Stderr), formatISOStorageHint(ctx, h))
		}
		if !pvesmHasStorage(stRes.Stdout, storage) {
			return GuestISOLocation{}, fmt.Errorf("Proxmox storage %q does not hold ISO images (enable 'ISO image' content in Datacenter > Storage)%s", storage, formatISOStorageHint(ctx, h))
		}
		pRes, pErr := h.Run(ctx, "pvesm", "path", volid)
		isoPath := strings.TrimSpace(pRes.Stdout)
		if nl := strings.IndexByte(isoPath, '\n'); nl >= 0 {
			isoPath = strings.TrimSpace(isoPath[:nl])
		}
		if pErr != nil || pRes.ExitCode != 0 || !strings.HasPrefix(isoPath, "/") {
			return GuestISOLocation{}, fmt.Errorf("pvesm path %s returned no usable path", volid)
		}
		return GuestISOLocation{
			Proxmox: true,
			Storage: storage,
			VolID:   volid,
			Path:    isoPath,
		}, nil
	}

	// Fallback when `/etc/pve` exists without `pvesm` on PATH (e.g. default local storage).
	if storage == "local" {
		return GuestISOLocation{
			Proxmox: true,
			Storage: storage,
			VolID:   volid,
			Path:    h.RootPath("var", "lib", "vz", "template", "iso", GuestToolsISOName),
		}, nil
	}
	return GuestISOLocation{}, fmt.Errorf("cannot resolve Proxmox storage %q without pvesm%s", storage, formatISOStorageHint(ctx, h))
}

// FindShareDir locates the installed geforce-sriov data directory (containing
// guest-tools/, kernel/, kernel-plm/, and include/) by probing, in order:
//  1. $GEFORCE_SRIOV_SRC_ROOT (if set)
//  2. Executable-relative ../share/geforce-sriov (covers /usr/local/bin,
//     /usr/bin, and custom PREFIX installs)
//  3. /usr/local/share/geforce-sriov
//  4. /usr/share/geforce-sriov
func FindShareDir(h sys.Host) string {
	for _, cand := range shareDirCandidates(h) {
		if fi, err := h.Stat(cand); err == nil && fi.IsDir() {
			return cand
		}
	}
	return ""
}

// FindGuestToolsDir locates the guest-tools source directory for ISO builds by
// probing, in order:
//  1. $GEFORCE_SRIOV_SRC_ROOT/guest-tools (if set)
//  2. Executable-relative ../share/geforce-sriov/guest-tools
//  3. /usr/local/share/geforce-sriov/guest-tools
//  4. /usr/share/geforce-sriov/guest-tools
//  5. ./guest-tools (repository checkout fallback)
func FindGuestToolsDir(h sys.Host) string {
	for _, root := range shareDirCandidates(h) {
		cand := filepath.Join(root, "guest-tools")
		if fi, err := h.Stat(cand); err == nil && fi.IsDir() {
			return cand
		}
	}
	if fi, err := h.Stat("./guest-tools"); err == nil && fi.IsDir() {
		return "./guest-tools"
	}
	return ""
}

func shareDirCandidates(h sys.Host) []string {
	var cands []string
	seen := make(map[string]bool)
	add := func(p string) {
		p = strings.TrimSpace(p)
		if p == "" {
			return
		}
		p = filepath.Clean(p)
		if !seen[p] {
			seen[p] = true
			cands = append(cands, p)
		}
	}

	if envRoot := h.Getenv("GEFORCE_SRIOV_SRC_ROOT"); envRoot != "" {
		add(envRoot)
	}
	if exe, err := h.Readlink(h.ProcPath("self", "exe")); err == nil && exe != "" {
		exe = strings.TrimSuffix(exe, " (deleted)")
		if filepath.IsAbs(exe) {
			add(filepath.Join(filepath.Dir(exe), "..", "share", "geforce-sriov"))
		}
	}
	add(h.RootPath("usr", "local", "share", "geforce-sriov"))
	add(h.RootPath("usr", "share", "geforce-sriov"))
	return cands
}

// FindPrebuiltGuestISOInDir locates a prebuilt geforce-sriov-guest-tools-*.iso
// regular file directly inside dir. It prefers the exact current-version
// filename (devices.Version) first, falling back to numeric semver-ordered
// matching when the exact version is absent.
func FindPrebuiltGuestISOInDir(h sys.Host, dir string) string {
	exactName := fmt.Sprintf("geforce-sriov-guest-tools-%s.iso", devices.Version)
	exactFull := filepath.Join(dir, exactName)
	if fi, err := h.Stat(exactFull); err == nil && fi.Mode().IsRegular() && fi.Size() > 0 {
		return exactFull
	}
	return findNewestGuestISOFallbackInDir(h, dir)
}

func findNewestGuestISOFallbackInDir(h sys.Host, dir string) string {
	entries, err := h.ReadDir(dir)
	if err != nil {
		return ""
	}
	var matches []string
	for _, de := range entries {
		if de.IsDir() {
			continue
		}
		name := de.Name()
		if strings.HasPrefix(name, "geforce-sriov-guest-tools-") && strings.HasSuffix(name, ".iso") {
			full := filepath.Join(dir, name)
			if fi, err := h.Stat(full); err == nil && fi.Mode().IsRegular() && fi.Size() > 0 {
				matches = append(matches, name)
			}
		}
	}
	if len(matches) == 0 {
		return ""
	}
	sort.Slice(matches, func(i, j int) bool {
		return compareGuestISONames(matches[i], matches[j]) < 0
	})
	return filepath.Join(dir, matches[len(matches)-1])
}

// FindPrebuiltGuestISO locates a prebuilt geforce-sriov-guest-tools-*.iso shipped
// in the release tarball and persisted by `geforce-sriov unraid install` or `unraid boot`.
// It prefers the exact current-version filename across all candidate directories,
// falling back to numeric semver-ordered matching only when the exact version is absent.
func FindPrebuiltGuestISO(h sys.Host) string {
	dirs := shareDirCandidates(h)
	if sys.IsUnraid(h) {
		dirs = append(dirs, h.RootPath("boot", "config", "plugins", "geforce-sriov"))
	}
	exactName := fmt.Sprintf("geforce-sriov-guest-tools-%s.iso", devices.Version)
	for _, dir := range dirs {
		full := filepath.Join(dir, exactName)
		if fi, err := h.Stat(full); err == nil && fi.Mode().IsRegular() && fi.Size() > 0 {
			return full
		}
	}
	for _, dir := range dirs {
		if found := findNewestGuestISOFallbackInDir(h, dir); found != "" {
			return found
		}
	}
	return ""
}

func parseGuestISOSemver(name string) (nums []int, pre string, ok bool) {
	ver := strings.TrimPrefix(name, "geforce-sriov-guest-tools-")
	ver = strings.TrimSuffix(ver, ".iso")
	if ver == "" {
		return nil, "", false
	}
	core, prePart, _ := strings.Cut(ver, "-")
	parts := strings.Split(core, ".")
	if len(parts) == 0 {
		return nil, "", false
	}
	nums = make([]int, 0, len(parts))
	for _, p := range parts {
		if p == "" {
			return nil, "", false
		}
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 {
			return nil, "", false
		}
		nums = append(nums, n)
	}
	return nums, prePart, true
}

func compareGuestISONames(a, b string) int {
	na, prea, oka := parseGuestISOSemver(a)
	nb, preb, okb := parseGuestISOSemver(b)
	if oka != okb {
		if oka {
			return 1
		}
		return -1
	}
	if oka && okb {
		maxLen := len(na)
		if len(nb) > maxLen {
			maxLen = len(nb)
		}
		for i := 0; i < maxLen; i++ {
			va, vb := 0, 0
			if i < len(na) {
				va = na[i]
			}
			if i < len(nb) {
				vb = nb[i]
			}
			if va != vb {
				if va < vb {
					return -1
				}
				return 1
			}
		}
		// Release version (empty prerelease) sorts higher than prerelease.
		if (prea == "") != (preb == "") {
			if prea == "" {
				return 1
			}
			return -1
		}
		if prea != preb {
			return strings.Compare(prea, preb)
		}
	}
	return strings.Compare(a, b)
}

// InstallPrebuiltGuestISO installs a prebuilt guest-tools ISO to loc.Path,
// records guest-tools.rec, and returns a BuildISOResult with Tool="prebuilt".
func InstallPrebuiltGuestISO(h sys.Host, srcISO string, loc GuestISOLocation) (*BuildISOResult, error) {
	return installPrebuiltGuestISO(h, srcISO, loc, true)
}

func installPrebuiltGuestISO(h sys.Host, srcISO string, loc GuestISOLocation, record bool) (*BuildISOResult, error) {
	data, err := h.ReadFile(srcISO)
	if err != nil || len(data) == 0 {
		return nil, fmt.Errorf("read prebuilt guest-tools ISO %s: %w", srcISO, err)
	}
	if record {
		stateDir := h.RootPath("var", "lib", "geforce-sriov")
		if err := h.MkdirAll(stateDir, 0o755); err != nil {
			return nil, fmt.Errorf("create state directory %s: %w", stateDir, err)
		}
		_ = h.Chmod(stateDir, 0o755)
	}
	if err := h.MkdirAll(filepath.Dir(loc.Path), 0o755); err != nil {
		return nil, fmt.Errorf("create ISO output directory %s: %w", filepath.Dir(loc.Path), err)
	}
	if err := h.AtomicWriteFile(loc.Path, data, 0o644); err != nil {
		return nil, fmt.Errorf("install prebuilt ISO to %s: %w", loc.Path, err)
	}
	_ = h.Chmod(loc.Path, 0o644)
	labelISOForSELinux(context.Background(), h, loc.Path)
	isoSHA, err := sys.FileSHA256(h, loc.Path)
	if err != nil {
		return nil, fmt.Errorf("verify installed ISO %s: %w", loc.Path, err)
	}
	if record {
		recPath := h.RootPath("var", "lib", "geforce-sriov", "guest-tools.rec")
		recLine := fmt.Sprintf("%s\t%s\n", loc.VolID, loc.Path)
		_ = h.AtomicWriteFile(recPath, []byte(recLine), 0o644)
	}
	return &BuildISOResult{
		Location: loc,
		SHA256:   isoSHA,
		Tool:     "prebuilt",
	}, nil
}

// ErrInvalidDriverFilename is returned when a guest driver installer passed to
// BuildGuestISO does not match the filename/version pattern expected by the
// guest-tools installers (NVIDIA-Linux-x86_64-<ver>-grid.run or <ver>_grid_win*.exe).
var ErrInvalidDriverFilename = errors.New("invalid guest driver filename")

// BuildGuestISO builds a combined ISO containing guest-tools/, optional extracted
// Linux and Windows guest drivers, nvidia/MANIFEST, and MANIFEST.txt using
// `xorriso` or `genisoimage`. When neither ISO tool is installed and no drivers
// are requested, it falls back to installing the prebuilt guest-tools ISO if present.
func BuildGuestISO(ctx context.Context, h sys.Host, cfg config.Config, opts BuildISOOpts) (*BuildISOResult, error) {
	var (
		linuxVer, linuxDiscName string
		winVer, winDiscName     string
		err                     error
	)
	if opts.LinuxDriver != nil && opts.LinuxDriver.Path != "" {
		linuxVer, linuxDiscName, err = resolveLinuxDriverSpec(opts.LinuxDriver)
		if err != nil {
			return nil, err
		}
	}
	if opts.WindowsDriver != nil && opts.WindowsDriver.Path != "" {
		winVer, winDiscName, err = resolveWindowsDriverSpec(opts.WindowsDriver)
		if err != nil {
			return nil, err
		}
	}

	var loc GuestISOLocation
	managedLocation := opts.OutputPath == ""
	if !managedLocation {
		loc = GuestISOLocation{Path: opts.OutputPath}
	} else {
		loc, err = LocateGuestISO(ctx, h, cfg, opts.Storage)
		if err != nil {
			return nil, err
		}
	}

	tool, err := findISOTool(h)
	if err != nil {
		if opts.LinuxDriver == nil && opts.WindowsDriver == nil {
			if prebuilt := FindPrebuiltGuestISO(h); prebuilt != "" {
				return installPrebuiltGuestISO(h, prebuilt, loc, managedLocation)
			}
		}
		return nil, err
	}

	if opts.GuestToolsDir == "" {
		opts.GuestToolsDir = FindGuestToolsDir(h)
	}
	if opts.GuestToolsDir == "" {
		return nil, fmt.Errorf("guest-tools directory not found (checked executable-relative ../share/geforce-sriov/guest-tools, /usr/local/share/geforce-sriov/guest-tools, /usr/share/geforce-sriov/guest-tools, and ./guest-tools; pass --guest-tools-dir PATH)")
	}

	// Collect all files under opts.GuestToolsDir (skipping dotfiles and iso.sha256).
	treeFiles, err := walkHostFiles(h, opts.GuestToolsDir, "")
	if err != nil {
		return nil, fmt.Errorf("scan guest-tools directory %s: %w", opts.GuestToolsDir, err)
	}
	if len(treeFiles) == 0 {
		return nil, fmt.Errorf("guest-tools directory %s contains no files", opts.GuestToolsDir)
	}
	sort.Strings(treeFiles)

	grafts := make([]string, 0, len(treeFiles)+4)
	for _, rel := range treeFiles {
		full := filepath.Join(opts.GuestToolsDir, rel)
		grafts = append(grafts, escapeGraftPath(rel)+"="+escapeGraftPath(full))
	}

	// Prepare nvidia/MANIFEST (read by guest-tools scripts) and human-readable MANIFEST.txt.
	var nvManifest strings.Builder
	var txtManifest strings.Builder
	txtManifest.WriteString("geforce-sriov guest-tools ISO manifest\n")

	if opts.LinuxDriver != nil && opts.LinuxDriver.Path != "" {
		sha := opts.LinuxDriver.SHA256
		if sha == "" {
			sha, err = sys.FileSHA256(h, opts.LinuxDriver.Path)
			if err != nil {
				return nil, fmt.Errorf("hash Linux guest driver %s: %w", opts.LinuxDriver.Path, err)
			}
		}
		fmt.Fprintf(&nvManifest, "linux\t%s\t%s\n", linuxVer, sha)
		fmt.Fprintf(&txtManifest, "linux\t%s\t%s\tnvidia/linux/%s\n", linuxVer, sha, linuxDiscName)
		grafts = append(grafts, fmt.Sprintf("nvidia/linux/%s=%s", escapeGraftPath(linuxDiscName), escapeGraftPath(opts.LinuxDriver.Path)))
	}

	if opts.WindowsDriver != nil && opts.WindowsDriver.Path != "" {
		sha := opts.WindowsDriver.SHA256
		if sha == "" {
			sha, err = sys.FileSHA256(h, opts.WindowsDriver.Path)
			if err != nil {
				return nil, fmt.Errorf("hash Windows guest driver %s: %w", opts.WindowsDriver.Path, err)
			}
		}
		fmt.Fprintf(&nvManifest, "windows\t%s\t%s\n", winVer, sha)
		fmt.Fprintf(&txtManifest, "windows\t%s\t%s\tnvidia/windows/%s\n", winVer, sha, winDiscName)
		grafts = append(grafts, fmt.Sprintf("nvidia/windows/%s=%s", escapeGraftPath(winDiscName), escapeGraftPath(opts.WindowsDriver.Path)))
	}

	if managedLocation {
		stateDir := h.RootPath("var", "lib", "geforce-sriov")
		if err := h.MkdirAll(stateDir, 0o755); err != nil {
			return nil, fmt.Errorf("create state directory %s: %w", stateDir, err)
		}
		_ = h.Chmod(stateDir, 0o755)
	}
	if err := h.MkdirAll(filepath.Dir(loc.Path), 0o755); err != nil {
		return nil, fmt.Errorf("create ISO output directory %s: %w", filepath.Dir(loc.Path), err)
	}

	var (
		manifestDir     string
		cleanupManifest func()
	)
	if _, isFake := h.(*sys.FakeHost); !isFake {
		baseDir := ""
		if managedLocation {
			baseDir = h.RootPath("var", "lib", "geforce-sriov")
		}
		tmpDir, err := os.MkdirTemp(baseDir, "geforce-sriov-iso-*")
		if err != nil {
			return nil, fmt.Errorf("create temporary manifest directory: %w", err)
		}
		manifestDir = tmpDir
		cleanupManifest = func() { _ = os.RemoveAll(tmpDir) }
	} else {
		if managedLocation {
			manifestDir = h.RootPath("var", "lib", "geforce-sriov")
		} else {
			manifestDir = filepath.Dir(loc.Path)
		}
		cleanupManifest = func() {}
	}
	defer cleanupManifest()

	manifestTxtPath := filepath.Join(manifestDir, ".guest-tools-MANIFEST.txt.tmp")
	if err := h.AtomicWriteFile(manifestTxtPath, []byte(txtManifest.String()), 0o644); err != nil {
		return nil, fmt.Errorf("write MANIFEST.txt: %w", err)
	}
	defer func() { _ = h.Remove(manifestTxtPath) }()
	grafts = append(grafts, "MANIFEST.txt="+escapeGraftPath(manifestTxtPath))

	if nvManifest.Len() > 0 {
		nvManifestPath := filepath.Join(manifestDir, ".guest-tools-nvidia-MANIFEST.tmp")
		if err := h.AtomicWriteFile(nvManifestPath, []byte(nvManifest.String()), 0o644); err != nil {
			return nil, fmt.Errorf("write nvidia/MANIFEST: %w", err)
		}
		defer func() { _ = h.Remove(nvManifestPath) }()
		grafts = append(grafts, "nvidia/MANIFEST="+escapeGraftPath(nvManifestPath))
	}

	partPath := loc.Path + ".part"
	_ = h.Remove(partPath)

	var args []string
	if tool == "xorriso" {
		args = append(args, "-as", "mkisofs")
	}
	args = append(args,
		"-quiet",
		"-volid", "GSRIOV_TOOLS",
		"-appid", "GEFORCE-SRIOV",
		"-publisher", "GEFORCE-SRIOV",
		"-preparer", "GEFORCE-SRIOV",
		"-iso-level", "3",
		"-r", "-J", "-joliet-long",
		"-graft-points",
		"-o", partPath,
	)
	args = append(args, grafts...)

	res, err := h.Run(ctx, tool, args...)
	if err != nil || res.ExitCode != 0 {
		_ = h.Remove(partPath)
		return nil, fmt.Errorf("%s failed (exit %d): %s", tool, res.ExitCode, strings.TrimSpace(res.Stderr))
	}

	isoSHA, err := sys.FileSHA256(h, partPath)
	if err != nil {
		_ = h.Remove(partPath)
		return nil, fmt.Errorf("verify built ISO %s: %w", partPath, err)
	}

	if err := h.Rename(partPath, loc.Path); err != nil {
		_ = h.Remove(partPath)
		return nil, fmt.Errorf("install ISO to %s: %w", loc.Path, err)
	}
	// Ensure libvirt-qemu / unprivileged hypervisor workers can read the ISO.
	_ = h.Chmod(loc.Path, 0o644)
	labelISOForSELinux(ctx, h, loc.Path)

	if managedLocation {
		recPath := h.RootPath("var", "lib", "geforce-sriov", "guest-tools.rec")
		recLine := fmt.Sprintf("%s\t%s\n", loc.VolID, loc.Path)
		_ = h.AtomicWriteFile(recPath, []byte(recLine), 0o644)
	}

	return &BuildISOResult{
		Location:     loc,
		SHA256:       isoSHA,
		Tool:         tool,
		ManifestText: txtManifest.String(),
	}, nil
}

// ReadGuestToolsRecord reads /var/lib/geforce-sriov/guest-tools.rec and returns
// the recorded volume ID (empty on non-Proxmox hosts) and filesystem ISO path.
func ReadGuestToolsRecord(h sys.Host) (volID, isoPath string, ok bool) {
	recPath := h.RootPath(strings.TrimPrefix(GuestToolsRecordFile, "/"))
	data, err := h.ReadFile(recPath)
	if err != nil {
		return "", "", false
	}
	line := strings.TrimRight(string(data), "\r\n")
	if idx := strings.IndexByte(line, '\n'); idx >= 0 {
		line = strings.TrimRight(line[:idx], "\r")
	}
	if strings.TrimSpace(line) == "" {
		return "", "", false
	}
	if v, p, hasTab := strings.Cut(line, "\t"); hasTab {
		volID = strings.TrimSpace(v)
		isoPath = strings.TrimSpace(p)
	} else {
		isoPath = strings.TrimSpace(line)
	}
	if isoPath == "" {
		return "", "", false
	}
	return volID, isoPath, true
}

// EjectAllGuestToolsISOs detaches our guest-tools ISO from every VM that holds it.
// Returns the count of VMs successfully ejected and any per-VM error messages.
func EjectAllGuestToolsISOs(ctx context.Context, backend Backend) (int, []string) {
	vms, err := backend.ListVMs(ctx)
	if err != nil {
		return 0, []string{err.Error()}
	}
	ejected := 0
	var errs []string
	for _, vm := range vms {
		if !vm.ISOAttached {
			continue
		}
		res, err := backend.DetachISO(ctx, vm.ID)
		if err != nil {
			errs = append(errs, fmt.Sprintf("VM %s: %v", vm.ID, err))
			continue
		}
		if res.Changed {
			ejected++
		}
	}
	return ejected, errs
}

func labelISOForSELinux(ctx context.Context, h sys.Host, path string) {
	if _, err := sys.ReadTrimmed(h, h.SysfsPath("fs", "selinux", "enforce")); err != nil {
		return
	}
	if _, smErr := h.LookPath("semanage"); smErr == nil {
		if _, rcErr := h.LookPath("restorecon"); rcErr == nil {
			fctxPattern := regexp.QuoteMeta(path)
			res, err := h.Run(ctx, "semanage", "fcontext", "-a", "-t", "virt_content_t", fctxPattern)
			semanageOK := err == nil && res.ExitCode == 0
			if !semanageOK {
				mres, merr := h.Run(ctx, "semanage", "fcontext", "-m", "-t", "virt_content_t", fctxPattern)
				semanageOK = merr == nil && mres.ExitCode == 0
			}
			if semanageOK {
				if rres, rerr := h.Run(ctx, "restorecon", "-F", path); rerr == nil && rres.ExitCode == 0 {
					return
				}
			}
		}
	}
	if _, lpErr := h.LookPath("chcon"); lpErr == nil {
		_, _ = h.Run(ctx, "chcon", "-t", "virt_content_t", path)
	}
}

func escapeGraftPath(p string) string {
	p = strings.ReplaceAll(p, `\`, `\\`)
	return strings.ReplaceAll(p, `=`, `\=`)
}

func findISOTool(h sys.Host) (string, error) {
	for _, name := range []string{"xorriso", "genisoimage"} {
		if _, err := h.LookPath(name); err == nil {
			return name, nil
		}
	}
	return "", fmt.Errorf("building the guest-tools ISO requires xorriso or genisoimage (install xorriso with apt, dnf, or pacman)")
}

func isProxmoxHost(h sys.Host) bool {
	if _, err := h.LookPath("pvesm"); err == nil {
		return true
	}
	if _, err := h.Stat(h.RootPath("etc", "pve")); err == nil {
		return true
	}
	return false
}

func readUnraidMediaDir(h sys.Host) string {
	const defaultDir = "/mnt/user/isos"
	data, err := h.ReadFile(h.RootPath("boot", "config", "domain.cfg"))
	if err != nil {
		return defaultDir
	}
	for _, raw := range strings.Split(string(data), "\n") {
		line := strings.TrimSpace(strings.TrimSuffix(raw, "\r"))
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		if strings.TrimSpace(k) == "MEDIADIR" {
			val := strings.TrimRight(strings.Trim(strings.TrimSpace(v), `"'`), "/")
			if val != "" {
				return val
			}
		}
	}
	return defaultDir
}

func pvesmHasStorage(out, storage string) bool {
	lines := strings.Split(out, "\n")
	for i, raw := range lines {
		if i == 0 {
			continue // skip header row
		}
		fields := strings.Fields(raw)
		if len(fields) > 0 && fields[0] == storage {
			return true
		}
	}
	return false
}

func walkHostFiles(h sys.Host, baseDir, relDir string) ([]string, error) {
	dir := baseDir
	if relDir != "" {
		dir = filepath.Join(baseDir, relDir)
	}
	entries, err := h.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, e := range entries {
		name := e.Name()
		if strings.HasPrefix(name, ".") {
			continue
		}
		rel := name
		if relDir != "" {
			rel = relDir + "/" + name
		}
		if rel == "iso.sha256" {
			continue
		}
		if e.IsDir() {
			sub, err := walkHostFiles(h, baseDir, rel)
			if err != nil {
				return nil, err
			}
			out = append(out, sub...)
		} else {
			out = append(out, rel)
		}
	}
	return out, nil
}

func isDriverVersion(s string) bool {
	if s == "" || !strings.Contains(s, ".") {
		return false
	}
	if s[0] == '.' || s[len(s)-1] == '.' || strings.Contains(s, "..") {
		return false
	}
	for i := 0; i < len(s); i++ {
		if (s[i] < '0' || s[i] > '9') && s[i] != '.' {
			return false
		}
	}
	return true
}

func inferLinuxDriverVersion(base string) string {
	// NVIDIA-Linux-x86_64-620.73.04-grid.run -> 620.73.04
	const prefix = "NVIDIA-Linux-x86_64-"
	const suffix = "-grid.run"
	if !strings.HasPrefix(base, prefix) || !strings.HasSuffix(base, suffix) {
		return ""
	}
	ver := strings.TrimSuffix(strings.TrimPrefix(base, prefix), suffix)
	if !isDriverVersion(ver) {
		return ""
	}
	return ver
}

func inferWindowsDriverVersion(base string) string {
	// 582.53_grid_win10_win11_server2022_64bit_international.exe -> 582.53
	lower := strings.ToLower(base)
	if !strings.HasSuffix(lower, ".exe") {
		return ""
	}
	idx := strings.Index(lower, "_grid_win")
	if idx <= 0 {
		return ""
	}
	ver := base[:idx]
	if !isDriverVersion(ver) {
		return ""
	}
	return ver
}

func resolveLinuxDriverSpec(drv *GuestDriverFile) (ver, discName string, err error) {
	base := filepath.Base(drv.Path)
	ver = strings.TrimSpace(drv.Version)
	if ver == "" {
		ver = inferLinuxDriverVersion(base)
	}
	if !isDriverVersion(ver) {
		return "", "", fmt.Errorf("%w: Linux guest driver %q must match NVIDIA-Linux-x86_64-<version>-grid.run (for example NVIDIA-Linux-x86_64-580.159.03-grid.run)", ErrInvalidDriverFilename, base)
	}
	return ver, fmt.Sprintf("NVIDIA-Linux-x86_64-%s-grid.run", ver), nil
}

func resolveWindowsDriverSpec(drv *GuestDriverFile) (ver, discName string, err error) {
	base := filepath.Base(drv.Path)
	ver = strings.TrimSpace(drv.Version)
	if ver == "" {
		ver = inferWindowsDriverVersion(base)
	}
	if !isDriverVersion(ver) {
		return "", "", fmt.Errorf("%w: Windows guest driver %q must match <version>_grid_win*.exe (for example 582.53_grid_win10_win11_server2022_64bit_international.exe)", ErrInvalidDriverFilename, base)
	}
	lower := strings.ToLower(base)
	if strings.HasPrefix(lower, strings.ToLower(ver)+"_grid_win") && strings.HasSuffix(lower, ".exe") {
		return ver, base, nil
	}
	return ver, fmt.Sprintf("%s_grid_win64.exe", ver), nil
}
