package driver

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strings"

	"github.com/noon-at-cgn/geforce-sriov/internal/config"
	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
)

const (
	// DracutOmitConfigPath prevents dracut from embedding NVIDIA kernel modules
	// into the initramfs so PCI/SR-IOV activation always runs before nvidia.ko loads.
	DracutOmitConfigPath = "/etc/dracut.conf.d/99-geforce-sriov.conf"

	// DracutOmitConfigContent is the managed drop-in written to DracutOmitConfigPath.
	DracutOmitConfigContent = "# Managed by geforce-sriov: prevent early-KMS initramfs loading of NVIDIA modules before PCI/SR-IOV activation.\n" +
		"omit_drivers+=\" nvidia nvidia_modeset nvidia_uvm nvidia_drm nvidia_vgpu_vfio \"\n"

	// InitramfsBackupDir stores original user config files before EnsureInitramfsOmitNVIDIA
	// strips early-KMS NVIDIA module entries, enabling clean rollback on uninstall.
	InitramfsBackupDir = config.StateDir + "/initramfs-backup"

	initramfsCommentPrefix = "# geforce-sriov disabled early-load: "
)

// EarlyKMSEntry describes one early-load or initramfs occurrence of NVIDIA modules.
type EarlyKMSEntry struct {
	Source  string   // "mkinitcpio", "dracut", "initramfs-tools", "modules-load", "initramfs-image"
	Path    string   // logical path (e.g. "/etc/mkinitcpio.conf", "/boot/initramfs-linux.img")
	Line    int      // 1-based line number (0 for initramfs image inspection)
	Modules []string // matched NVIDIA module names
	Snippet string   // trimmed matching line or compact summary
}

// EarlyKMSScanResult summarizes all early-KMS / initramfs NVIDIA module findings.
type EarlyKMSScanResult struct {
	Entries              []EarlyKMSEntry
	ImageEntries         []EarlyKMSEntry // subset of Entries found inside active boot initramfs image(s)
	HasEarlyKMS          bool
	HasDracut            bool
	HasMkinitcpio        bool
	HasInitramfsTools    bool
	DracutOmitActive     bool
	ForceDriversWarnings []string
}

// InitramfsOmitResult summarizes changes made by EnsureInitramfsOmitNVIDIA / RemoveInitramfsOmitNVIDIA.
type InitramfsOmitResult struct {
	Changed  []string
	Backups  []string
	Warnings []string
}

// InitramfsRefreshResult summarizes the initramfs regeneration executed by RefreshInitramfs.
type InitramfsRefreshResult struct {
	Tool     string
	Commands []string
	Warnings []string
}

func isEarlyNvidiaModule(tok string) bool {
	norm := strings.ToLower(strings.TrimSpace(strings.Trim(tok, `"'`)))
	norm = strings.ReplaceAll(norm, "-", "_")
	switch norm {
	case "nvidia", "nvidia_modeset", "nvidia_uvm", "nvidia_drm", "nvidia_vgpu_vfio":
		return true
	default:
		return false
	}
}

func dedupeStrings(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		if s == "" || seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	return out
}

func sortedConfFiles(h sys.Host, logicalDir string) []string {
	dir := h.RootPath(strings.TrimPrefix(logicalDir, "/"))
	entries, err := h.ReadDir(dir)
	if err != nil {
		return nil
	}
	var names []string
	for _, de := range entries {
		if de.IsDir() || !strings.HasSuffix(de.Name(), ".conf") {
			continue
		}
		names = append(names, de.Name())
	}
	sort.Strings(names)
	out := make([]string, 0, len(names))
	for _, name := range names {
		out = append(out, filepath.Join(logicalDir, name))
	}
	return out
}

// scanMkinitcpioFile inspects a mkinitcpio config file for MODULES=(...) or
// MODULES="..." entries referencing NVIDIA kernel modules.
func scanMkinitcpioFile(h sys.Host, logicalPath string) []EarlyKMSEntry {
	data, err := h.ReadFile(h.RootPath(strings.TrimPrefix(logicalPath, "/")))
	if err != nil {
		return nil
	}
	lines := strings.Split(string(data), "\n")
	var out []EarlyKMSEntry

	inParens := false
	startLine := 0
	var accumMods []string
	var accumSnippet string

	flush := func() {
		if len(accumMods) > 0 {
			out = append(out, EarlyKMSEntry{
				Source:  "mkinitcpio",
				Path:    logicalPath,
				Line:    startLine,
				Modules: dedupeStrings(accumMods),
				Snippet: accumSnippet,
			})
		}
		inParens = false
		startLine = 0
		accumMods = nil
		accumSnippet = ""
	}

	for idx, raw := range lines {
		lineNo := idx + 1
		// Strip inline # comment.
		code := raw
		if hash := strings.IndexByte(code, '#'); hash >= 0 {
			code = code[:hash]
		}
		trimmed := strings.TrimSpace(code)
		if trimmed == "" {
			continue
		}
		if inParens {
			endIdx := strings.IndexByte(trimmed, ')')
			segment := trimmed
			if endIdx >= 0 {
				segment = trimmed[:endIdx]
			}
			for _, tok := range strings.Fields(segment) {
				unquoted := strings.Trim(tok, `"'`)
				if isEarlyNvidiaModule(unquoted) {
					accumMods = append(accumMods, unquoted)
				}
			}
			if endIdx >= 0 {
				flush()
			}
			continue
		}
		var rhs string
		switch {
		case strings.HasPrefix(trimmed, "MODULES+="):
			rhs = strings.TrimSpace(strings.TrimPrefix(trimmed, "MODULES+="))
		case strings.HasPrefix(trimmed, "MODULES="):
			rhs = strings.TrimSpace(strings.TrimPrefix(trimmed, "MODULES="))
		default:
			continue
		}
		if strings.HasPrefix(rhs, "(") {
			inner := rhs[1:]
			endIdx := strings.IndexByte(inner, ')')
			if endIdx >= 0 {
				var mods []string
				for _, tok := range strings.Fields(inner[:endIdx]) {
					unquoted := strings.Trim(tok, `"'`)
					if isEarlyNvidiaModule(unquoted) {
						mods = append(mods, unquoted)
					}
				}
				if len(mods) > 0 {
					out = append(out, EarlyKMSEntry{
						Source:  "mkinitcpio",
						Path:    logicalPath,
						Line:    lineNo,
						Modules: dedupeStrings(mods),
						Snippet: strings.TrimSpace(raw),
					})
				}
			} else {
				inParens = true
				startLine = lineNo
				accumSnippet = strings.TrimSpace(raw)
				for _, tok := range strings.Fields(inner) {
					unquoted := strings.Trim(tok, `"'`)
					if isEarlyNvidiaModule(unquoted) {
						accumMods = append(accumMods, unquoted)
					}
				}
			}
			continue
		}
		// Legacy MODULES="nvidia nvidia_drm ..." syntax.
		unquoted := strings.Trim(rhs, `"'`)
		var mods []string
		for _, tok := range strings.Fields(unquoted) {
			if isEarlyNvidiaModule(tok) {
				mods = append(mods, tok)
			}
		}
		if len(mods) > 0 {
			out = append(out, EarlyKMSEntry{
				Source:  "mkinitcpio",
				Path:    logicalPath,
				Line:    lineNo,
				Modules: dedupeStrings(mods),
				Snippet: strings.TrimSpace(raw),
			})
		}
	}
	if inParens {
		flush()
	}
	return out
}

// scanDracutFile inspects a dracut config file for add_drivers or force_drivers
// referencing NVIDIA modules.
func scanDracutFile(h sys.Host, logicalPath string) (entries []EarlyKMSEntry, forceWarnings []string) {
	if logicalPath == DracutOmitConfigPath {
		return nil, nil
	}
	data, err := h.ReadFile(h.RootPath(strings.TrimPrefix(logicalPath, "/")))
	if err != nil {
		return nil, nil
	}
	for idx, raw := range strings.Split(string(data), "\n") {
		code := raw
		if hash := strings.IndexByte(code, '#'); hash >= 0 {
			code = code[:hash]
		}
		trimmed := strings.TrimSpace(code)
		if trimmed == "" {
			continue
		}
		isForce := strings.HasPrefix(trimmed, "force_drivers")
		isAdd := strings.HasPrefix(trimmed, "add_drivers")
		if !isForce && !isAdd {
			continue
		}
		_, rhs, ok := strings.Cut(trimmed, "=")
		if !ok {
			continue
		}
		rhs = strings.Trim(strings.TrimSpace(rhs), `"'`)
		var mods []string
		for _, tok := range strings.Fields(rhs) {
			if isEarlyNvidiaModule(tok) {
				mods = append(mods, tok)
			}
		}
		if len(mods) == 0 {
			continue
		}
		mods = dedupeStrings(mods)
		entries = append(entries, EarlyKMSEntry{
			Source:  "dracut",
			Path:    logicalPath,
			Line:    idx + 1,
			Modules: mods,
			Snippet: strings.TrimSpace(raw),
		})
		if isForce {
			if strings.HasPrefix(logicalPath, "/usr/lib/dracut/") {
				forceWarnings = append(forceWarnings, fmt.Sprintf(
					"vendor dracut config %s:%d sets force_drivers for %s (force_drivers overrides omit_drivers in dracut; override or remove NVIDIA modules from that vendor config)",
					logicalPath, idx+1, strings.Join(mods, ", "),
				))
			} else {
				forceWarnings = append(forceWarnings, fmt.Sprintf(
					"%s:%d uses force_drivers for %s (force_drivers can override omit_drivers in dracut; remove NVIDIA modules from that file)",
					logicalPath, idx+1, strings.Join(mods, ", "),
				))
			}
		}
	}
	return entries, forceWarnings
}

// boosterModulesKey checks whether trimmed starts with a booster module-loading
// directive ("modules_force_load:" or "modules:") and returns the key and RHS.
func boosterModulesKey(trimmed string) (key, rhs string, ok bool) {
	switch {
	case strings.HasPrefix(trimmed, "modules_force_load:"):
		return "modules_force_load:", strings.TrimSpace(strings.TrimPrefix(trimmed, "modules_force_load:")), true
	case strings.HasPrefix(trimmed, "modules:"):
		return "modules:", strings.TrimSpace(strings.TrimPrefix(trimmed, "modules:")), true
	default:
		return "", "", false
	}
}

// scanBoosterFile inspects /etc/booster.yaml for modules_force_load / modules
// entries referencing NVIDIA modules (both inline comma/space form and YAML list form).
func scanBoosterFile(h sys.Host, logicalPath string) []EarlyKMSEntry {
	data, err := h.ReadFile(h.RootPath(strings.TrimPrefix(logicalPath, "/")))
	if err != nil {
		return nil
	}
	var out []EarlyKMSEntry
	inList := false
	for idx, raw := range strings.Split(string(data), "\n") {
		code := raw
		if hash := strings.IndexByte(code, '#'); hash >= 0 {
			code = code[:hash]
		}
		trimmed := strings.TrimSpace(code)
		if trimmed == "" {
			continue
		}
		if _, rhs, ok := boosterModulesKey(trimmed); ok {
			if rhs == "" {
				inList = true
				continue
			}
			inList = false
			rhs = strings.Trim(rhs, "[]\"'")
			var mods []string
			for _, tok := range strings.FieldsFunc(rhs, func(r rune) bool {
				return r == ',' || r == ' ' || r == '\t'
			}) {
				tok = strings.Trim(tok, `"'`)
				if isEarlyNvidiaModule(tok) {
					mods = append(mods, tok)
				}
			}
			if len(mods) > 0 {
				out = append(out, EarlyKMSEntry{
					Source:  "booster",
					Path:    logicalPath,
					Line:    idx + 1,
					Modules: dedupeStrings(mods),
					Snippet: strings.TrimSpace(raw),
				})
			}
			continue
		}
		if inList {
			if strings.HasPrefix(trimmed, "-") && (len(trimmed) == 1 || trimmed[1] == ' ' || trimmed[1] == '\t') {
				tok := strings.TrimSpace(strings.TrimPrefix(trimmed, "-"))
				tok = strings.Trim(tok, `"'`)
				if isEarlyNvidiaModule(tok) {
					out = append(out, EarlyKMSEntry{
						Source:  "booster",
						Path:    logicalPath,
						Line:    idx + 1,
						Modules: []string{tok},
						Snippet: strings.TrimSpace(raw),
					})
				}
				continue
			}
			inList = false
		}
	}
	return out
}

func scanLineModuleFile(h sys.Host, source, logicalPath string) []EarlyKMSEntry {
	data, err := h.ReadFile(h.RootPath(strings.TrimPrefix(logicalPath, "/")))
	if err != nil {
		return nil
	}
	var out []EarlyKMSEntry
	for idx, raw := range strings.Split(string(data), "\n") {
		code := raw
		if hash := strings.IndexByte(code, '#'); hash >= 0 {
			code = code[:hash]
		}
		fields := strings.Fields(strings.TrimSpace(code))
		if len(fields) == 0 {
			continue
		}
		if isEarlyNvidiaModule(fields[0]) {
			out = append(out, EarlyKMSEntry{
				Source:  source,
				Path:    logicalPath,
				Line:    idx + 1,
				Modules: []string{fields[0]},
				Snippet: strings.TrimSpace(raw),
			})
		}
	}
	return out
}

func readMachineID(h sys.Host) string {
	id, err := sys.ReadTrimmed(h, h.RootPath("etc", "machine-id"))
	if err != nil || id == "" || strings.ContainsAny(id, "/ \t\n") {
		return ""
	}
	return id
}

func candidateInitramfsImages(h sys.Host, kver string) []string {
	var candidates []string
	addIfRegular := func(logical string) {
		if fi, err := h.Stat(h.RootPath(strings.TrimPrefix(logical, "/"))); err == nil && fi.Mode().IsRegular() {
			candidates = append(candidates, logical)
		}
	}

	if kver != "" {
		if mid := readMachineID(h); mid != "" {
			addIfRegular(filepath.Join("/efi", mid, kver, "initrd"))
			addIfRegular(filepath.Join("/boot/efi", mid, kver, "initrd"))
			addIfRegular(filepath.Join("/boot", mid, kver, "initrd"))
		}
		addIfRegular("/boot/initramfs-" + kver + ".img")
		addIfRegular("/boot/initrd.img-" + kver)
		addIfRegular("/boot/initrd-" + kver)
		addIfRegular("/boot/booster-" + kver + ".img")
		if pkgbase, err := sys.ReadTrimmed(h, h.RootPath("lib", "modules", kver, "pkgbase")); err == nil && pkgbase != "" && !strings.Contains(pkgbase, "/") {
			addIfRegular("/boot/initramfs-" + pkgbase + ".img")
			addIfRegular("/boot/booster-" + pkgbase + ".img")
		}
		// Arch / CachyOS preset image naming derived from kernel flavor.
		switch {
		case strings.Contains(kver, "-cachyos-lts"):
			addIfRegular("/boot/initramfs-linux-cachyos-lts.img")
			addIfRegular("/boot/booster-linux-cachyos-lts.img")
		case strings.Contains(kver, "-cachyos"):
			addIfRegular("/boot/initramfs-linux-cachyos.img")
			addIfRegular("/boot/booster-linux-cachyos.img")
		case strings.Contains(kver, "-zen"):
			addIfRegular("/boot/initramfs-linux-zen.img")
			addIfRegular("/boot/booster-linux-zen.img")
		case strings.Contains(kver, "-hardened"):
			addIfRegular("/boot/initramfs-linux-hardened.img")
			addIfRegular("/boot/booster-linux-hardened.img")
		case strings.HasSuffix(kver, "-lts"):
			addIfRegular("/boot/initramfs-linux-lts.img")
			addIfRegular("/boot/booster-linux-lts.img")
		case strings.Contains(kver, "-arch"):
			addIfRegular("/boot/initramfs-linux.img")
			addIfRegular("/boot/booster-linux.img")
		}
	}
	return dedupeStrings(candidates)
}

func parseInitramfsListingForNvidia(stdout string) []string {
	var found []string
	for _, raw := range strings.Split(stdout, "\n") {
		line := strings.TrimSpace(raw)
		if line == "" {
			continue
		}
		for _, field := range strings.Fields(line) {
			base := filepath.Base(field)
			for _, ext := range []string{".ko.zst", ".ko.xz", ".ko.gz", ".ko"} {
				if strings.HasSuffix(base, ext) {
					mod := strings.TrimSuffix(base, ext)
					if isEarlyNvidiaModule(mod) {
						found = append(found, mod)
					}
					break
				}
			}
		}
	}
	return dedupeStrings(found)
}

func inspectInitramfsImage(ctx context.Context, h sys.Host, logicalImg string) []string {
	imgPath := h.RootPath(strings.TrimPrefix(logicalImg, "/"))
	type inspector struct {
		bin  string
		args []string
	}
	tools := []inspector{
		{bin: "lsinitcpio", args: []string{imgPath}},
		{bin: "lsinitrd", args: []string{imgPath}},
		{bin: "lsinitramfs", args: []string{imgPath}},
	}
	if strings.HasPrefix(filepath.Base(logicalImg), "booster-") {
		tools = append(tools, inspector{bin: "booster", args: []string{"ls", imgPath}})
	}
	for _, tool := range tools {
		if _, err := h.LookPath(tool.bin); err != nil {
			continue
		}
		res, err := h.Run(ctx, tool.bin, tool.args...)
		if err != nil || res.ExitCode != 0 {
			continue
		}
		return parseInitramfsListingForNvidia(res.Stdout)
	}
	return nil
}

// ScanEarlyKMS detects early-KMS NVIDIA kernel module configuration across
// mkinitcpio, dracut, initramfs-tools, /etc/modules, /etc/modules-load.d, and
// active boot initramfs images (via lsinitcpio / lsinitrd / lsinitramfs when available).
func ScanEarlyKMS(h sys.Host) *EarlyKMSScanResult {
	res := &EarlyKMSScanResult{}
	if h == nil || sys.IsUnraid(h) {
		return res
	}

	if _, err := h.LookPath("dracut"); err == nil {
		res.HasDracut = true
	} else if _, err := h.Stat(h.RootPath("etc", "dracut.conf.d")); err == nil {
		res.HasDracut = true
	} else if _, err := h.Stat(h.RootPath("etc", "dracut.conf")); err == nil {
		res.HasDracut = true
	}
	if _, err := h.Stat(h.RootPath(strings.TrimPrefix(DracutOmitConfigPath, "/"))); err == nil {
		res.DracutOmitActive = true
	}

	if _, err := h.LookPath("mkinitcpio"); err == nil {
		res.HasMkinitcpio = true
	} else if _, err := h.Stat(h.RootPath("etc", "mkinitcpio.conf")); err == nil {
		res.HasMkinitcpio = true
	}

	if _, err := h.LookPath("update-initramfs"); err == nil {
		res.HasInitramfsTools = true
	} else if _, err := h.Stat(h.RootPath("etc", "initramfs-tools")); err == nil {
		res.HasInitramfsTools = true
	}

	// 1. mkinitcpio (/etc/mkinitcpio.conf and /etc/mkinitcpio.conf.d/*.conf)
	mkFiles := append([]string{"/etc/mkinitcpio.conf"}, sortedConfFiles(h, "/etc/mkinitcpio.conf.d")...)
	for _, p := range mkFiles {
		res.Entries = append(res.Entries, scanMkinitcpioFile(h, p)...)
	}

	// 2. dracut (/etc/dracut.conf, /etc/dracut.conf.d/*.conf, and vendor /usr/lib/dracut/dracut.conf.d/*.conf)
	dracutFiles := append([]string{"/etc/dracut.conf"}, sortedConfFiles(h, "/etc/dracut.conf.d")...)
	dracutFiles = append(dracutFiles, sortedConfFiles(h, "/usr/lib/dracut/dracut.conf.d")...)
	for _, p := range dracutFiles {
		entries, fwarns := scanDracutFile(h, p)
		res.Entries = append(res.Entries, entries...)
		res.ForceDriversWarnings = append(res.ForceDriversWarnings, fwarns...)
	}

	// 3. initramfs-tools (/etc/initramfs-tools/modules)
	res.Entries = append(res.Entries, scanLineModuleFile(h, "initramfs-tools", "/etc/initramfs-tools/modules")...)

	// 4. /etc/modules, /etc/modules-load.d/*.conf, and vendor /usr/lib/modules-load.d/*.conf
	modFiles := append([]string{"/etc/modules"}, sortedConfFiles(h, "/etc/modules-load.d")...)
	modFiles = append(modFiles, sortedConfFiles(h, "/usr/lib/modules-load.d")...)
	for _, p := range modFiles {
		res.Entries = append(res.Entries, scanLineModuleFile(h, "modules-load", p)...)
	}

	// 4b. booster (/etc/booster.yaml)
	res.Entries = append(res.Entries, scanBoosterFile(h, "/etc/booster.yaml")...)

	// 5. Inspect active boot initramfs image(s) for embedded nvidia*.ko.
	kver, _ := h.KernelRelease()
	ctx := context.Background()
	for _, img := range candidateInitramfsImages(h, kver) {
		mods := inspectInitramfsImage(ctx, h, img)
		if len(mods) == 0 {
			continue
		}
		entry := EarlyKMSEntry{
			Source:  "initramfs-image",
			Path:    img,
			Modules: mods,
			Snippet: fmt.Sprintf("embedded modules: %s", strings.Join(mods, ", ")),
		}
		res.Entries = append(res.Entries, entry)
		res.ImageEntries = append(res.ImageEntries, entry)
	}

	res.HasEarlyKMS = len(res.Entries) > 0
	return res
}

func initramfsBackupPath(h sys.Host, logicalPath string) string {
	rel := strings.TrimPrefix(filepath.Clean(logicalPath), "/")
	return h.RootPath(strings.TrimPrefix(InitramfsBackupDir, "/"), rel)
}

func saveInitramfsBackupOnce(h sys.Host, logicalPath string, orig []byte) (string, error) {
	bakPath := initramfsBackupPath(h, logicalPath)
	if _, err := h.Stat(bakPath); err == nil {
		return "", nil // original backup already preserved
	}
	if err := h.MkdirAll(filepath.Dir(bakPath), 0o755); err != nil {
		return "", fmt.Errorf("create initramfs backup dir %s: %w", filepath.Dir(bakPath), err)
	}
	if err := h.AtomicWriteFile(bakPath, orig, 0o644); err != nil {
		return "", fmt.Errorf("write initramfs backup %s: %w", bakPath, err)
	}
	return filepath.Join(InitramfsBackupDir, strings.TrimPrefix(filepath.Clean(logicalPath), "/")), nil
}

// stripNvidiaFromMkinitcpio removes NVIDIA module tokens from MODULES=(...) and
// MODULES="..." entries while preserving all other modules, formatting, and comments.
func stripNvidiaFromMkinitcpio(src string) (string, bool) {
	lines := strings.Split(src, "\n")
	changed := false
	inParens := false

	filterTokens := func(segment string) (string, bool) {
		fields := strings.Fields(segment)
		kept := make([]string, 0, len(fields))
		modRemoved := false
		for _, tok := range fields {
			if isEarlyNvidiaModule(strings.Trim(tok, `"'`)) {
				modRemoved = true
				continue
			}
			kept = append(kept, tok)
		}
		if !modRemoved {
			return segment, false
		}
		return strings.Join(kept, " "), true
	}

	for i, raw := range lines {
		comment := ""
		code := raw
		if hash := strings.IndexByte(raw, '#'); hash >= 0 {
			code = raw[:hash]
			comment = raw[hash:]
		}
		trimmed := strings.TrimSpace(code)

		if inParens {
			if trimmed == "" {
				continue
			}
			endIdx := strings.IndexByte(code, ')')
			var seg, suffix string
			if endIdx >= 0 {
				seg = code[:endIdx]
				suffix = code[endIdx:]
				inParens = false
			} else {
				seg = code
			}
			filtered, removed := filterTokens(seg)
			if removed {
				changed = true
				indentLen := len(seg) - len(strings.TrimLeft(seg, " \t"))
				indent := seg[:indentLen]
				if filtered == "" && suffix == "" && comment == "" {
					lines[i] = indent + "# geforce-sriov: removed early-KMS NVIDIA modules"
				} else {
					lines[i] = indent + filtered + suffix + comment
				}
			}
			continue
		}

		var op string
		switch {
		case strings.HasPrefix(trimmed, "MODULES+="):
			op = "MODULES+="
		case strings.HasPrefix(trimmed, "MODULES="):
			op = "MODULES="
		default:
			continue
		}
		eqIdx := strings.Index(code, op)
		prefix := code[:eqIdx+len(op)]
		rhs := code[eqIdx+len(op):]
		rhsTrim := strings.TrimSpace(rhs)

		if strings.HasPrefix(rhsTrim, "(") {
			openIdx := strings.IndexByte(rhs, '(')
			afterOpen := rhs[openIdx+1:]
			closeIdx := strings.IndexByte(afterOpen, ')')
			if closeIdx >= 0 {
				inner := afterOpen[:closeIdx]
				tail := afterOpen[closeIdx:]
				filtered, removed := filterTokens(inner)
				if removed {
					changed = true
					lines[i] = prefix + rhs[:openIdx+1] + filtered + tail + comment
				}
			} else {
				inParens = true
				filtered, removed := filterTokens(afterOpen)
				if removed {
					changed = true
					lines[i] = prefix + rhs[:openIdx+1] + filtered + comment
				}
			}
			continue
		}

		if len(rhsTrim) >= 2 && ((rhsTrim[0] == '"' && rhsTrim[len(rhsTrim)-1] == '"') || (rhsTrim[0] == '\'' && rhsTrim[len(rhsTrim)-1] == '\'')) {
			q := rhsTrim[0]
			inner := rhsTrim[1 : len(rhsTrim)-1]
			filtered, removed := filterTokens(inner)
			if removed {
				changed = true
				lines[i] = fmt.Sprintf("%s%c%s%c%s", prefix, q, filtered, q, comment)
			}
		}
	}

	return strings.Join(lines, "\n"), changed
}

func commentNvidiaModuleLines(src string) (string, bool) {
	lines := strings.Split(src, "\n")
	changed := false
	for i, raw := range lines {
		code := raw
		if hash := strings.IndexByte(raw, '#'); hash >= 0 {
			code = raw[:hash]
		}
		fields := strings.Fields(strings.TrimSpace(code))
		if len(fields) > 0 && isEarlyNvidiaModule(fields[0]) {
			lines[i] = initramfsCommentPrefix + raw
			changed = true
		}
	}
	return strings.Join(lines, "\n"), changed
}

// stripNvidiaFromDracutForceDrivers removes NVIDIA module tokens from
// force_drivers= / force_drivers+= directives in dracut configs while
// preserving all other drivers, comments, and formatting. If all tokens on a
// force_drivers line were NVIDIA modules, the line is commented out.
func stripNvidiaFromDracutForceDrivers(src string) (string, bool) {
	lines := strings.Split(src, "\n")
	changed := false
	for i, raw := range lines {
		comment := ""
		code := raw
		if hash := strings.IndexByte(raw, '#'); hash >= 0 {
			code = raw[:hash]
			comment = raw[hash:]
		}
		trimmed := strings.TrimSpace(code)
		if !strings.HasPrefix(trimmed, "force_drivers") {
			continue
		}
		eqIdx := strings.IndexByte(code, '=')
		if eqIdx < 0 {
			continue
		}
		prefix := code[:eqIdx+1]
		rhs := code[eqIdx+1:]
		rhsTrim := strings.TrimSpace(rhs)
		var q byte
		inner := rhsTrim
		if len(rhsTrim) >= 2 && ((rhsTrim[0] == '"' && rhsTrim[len(rhsTrim)-1] == '"') || (rhsTrim[0] == '\'' && rhsTrim[len(rhsTrim)-1] == '\'')) {
			q = rhsTrim[0]
			inner = rhsTrim[1 : len(rhsTrim)-1]
		}
		fields := strings.Fields(inner)
		kept := make([]string, 0, len(fields))
		modRemoved := false
		for _, tok := range fields {
			if isEarlyNvidiaModule(tok) {
				modRemoved = true
				continue
			}
			kept = append(kept, tok)
		}
		if !modRemoved {
			continue
		}
		changed = true
		if len(kept) == 0 {
			lines[i] = initramfsCommentPrefix + raw
			continue
		}
		if q != 0 {
			lines[i] = fmt.Sprintf("%s%c %s %c%s", prefix, q, strings.Join(kept, " "), q, comment)
		} else {
			lines[i] = prefix + strings.Join(kept, " ") + comment
		}
	}
	return strings.Join(lines, "\n"), changed
}

// stripNvidiaFromBooster removes NVIDIA module tokens from modules_force_load
// and modules directives in /etc/booster.yaml (inline comma/space/bracket forms
// and YAML block list forms) while preserving all other modules, exclusion
// tokens (e.g. "-nvidia"), comments, and formatting.
func stripNvidiaFromBooster(src string) (string, bool) {
	lines := strings.Split(src, "\n")
	changed := false

	inList := false
	headerIdx := -1
	blockRemoved := false
	blockKept := 0

	finalizeBlock := func() {
		if inList && blockRemoved && blockKept == 0 && headerIdx >= 0 {
			lines[headerIdx] = initramfsCommentPrefix + lines[headerIdx]
		}
		inList = false
		headerIdx = -1
		blockRemoved = false
		blockKept = 0
	}

	for i, raw := range lines {
		comment := ""
		code := raw
		if hash := strings.IndexByte(raw, '#'); hash >= 0 {
			code = raw[:hash]
			comment = raw[hash:]
		}
		trimmed := strings.TrimSpace(code)
		if trimmed == "" {
			continue
		}

		if inList {
			if strings.HasPrefix(trimmed, "-") && (len(trimmed) == 1 || trimmed[1] == ' ' || trimmed[1] == '\t') {
				tok := strings.TrimSpace(strings.TrimPrefix(trimmed, "-"))
				tok = strings.Trim(tok, `"'`)
				if isEarlyNvidiaModule(tok) {
					lines[i] = initramfsCommentPrefix + raw
					changed = true
					blockRemoved = true
				} else if tok != "" {
					blockKept++
				}
				continue
			}
			finalizeBlock()
		}

		if _, rhs, ok := boosterModulesKey(trimmed); ok {
			if rhs == "" {
				inList = true
				headerIdx = i
				blockRemoved = false
				blockKept = 0
				continue
			}
			colonIdx := strings.IndexByte(code, ':')
			prefix := code[:colonIdx+1]
			trailingSpace := ""
			if comment != "" && len(code) > 0 && (code[len(code)-1] == ' ' || code[len(code)-1] == '\t') {
				trailingSpace = " "
			}

			hasBrackets := false
			var quote byte
			inner := rhs
			if len(inner) >= 2 && inner[0] == '[' && inner[len(inner)-1] == ']' {
				hasBrackets = true
				inner = inner[1 : len(inner)-1]
			} else if len(inner) >= 2 && ((inner[0] == '"' && inner[len(inner)-1] == '"') || (inner[0] == '\'' && inner[len(inner)-1] == '\'')) {
				quote = inner[0]
				inner = inner[1 : len(inner)-1]
			}

			hasComma := strings.Contains(inner, ",")
			var rawToks []string
			if hasComma {
				for _, part := range strings.Split(inner, ",") {
					p := strings.TrimSpace(part)
					if p != "" {
						rawToks = append(rawToks, p)
					}
				}
			} else {
				rawToks = strings.Fields(inner)
			}

			kept := make([]string, 0, len(rawToks))
			modRemoved := false
			for _, tok := range rawToks {
				if isEarlyNvidiaModule(strings.Trim(tok, `"'`)) {
					modRemoved = true
					continue
				}
				kept = append(kept, tok)
			}
			if !modRemoved {
				continue
			}
			changed = true
			if len(kept) == 0 {
				lines[i] = initramfsCommentPrefix + raw
				continue
			}
			sep := " "
			if hasComma {
				if strings.Contains(inner, ", ") {
					sep = ", "
				} else {
					sep = ","
				}
			}
			joined := strings.Join(kept, sep)
			switch {
			case hasBrackets:
				joined = "[" + joined + "]"
			case quote != 0:
				joined = fmt.Sprintf("%c%s%c", quote, joined, quote)
			}
			lines[i] = prefix + " " + joined + trailingSpace + comment
		}
	}
	finalizeBlock()

	return strings.Join(lines, "\n"), changed
}

// EnsureInitramfsOmitNVIDIA prevents early-KMS initramfs loading of NVIDIA
// kernel modules by installing /etc/dracut.conf.d/99-geforce-sriov.conf on
// dracut hosts, backing up + stripping NVIDIA tokens from /etc/dracut.conf*
// force_drivers directives, and backing up + stripping/commenting early-load
// NVIDIA entries in mkinitcpio, booster, initramfs-tools, /etc/modules, and
// /etc/modules-load.d.
func EnsureInitramfsOmitNVIDIA(h sys.Host) (*InitramfsOmitResult, error) {
	res := &InitramfsOmitResult{}
	if h == nil || sys.IsUnraid(h) {
		return res, nil
	}

	scan := ScanEarlyKMS(h)

	// 1. Dracut drop-in + back up and strip nvidia* from /etc/dracut.conf* force_drivers.
	if scan.HasDracut {
		dst := h.RootPath(strings.TrimPrefix(DracutOmitConfigPath, "/"))
		if err := h.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return nil, fmt.Errorf("create %s: %w", filepath.Dir(dst), err)
		}
		changed, err := writeIfDifferent(h, dst, []byte(DracutOmitConfigContent), 0o644)
		if err != nil {
			return nil, fmt.Errorf("write %s: %w", dst, err)
		}
		if changed {
			res.Changed = append(res.Changed, DracutOmitConfigPath)
		}
	}
	etcDracutFiles := append([]string{"/etc/dracut.conf"}, sortedConfFiles(h, "/etc/dracut.conf.d")...)
	for _, logical := range etcDracutFiles {
		if logical == DracutOmitConfigPath {
			continue
		}
		full := h.RootPath(strings.TrimPrefix(logical, "/"))
		orig, err := h.ReadFile(full)
		if err != nil {
			continue
		}
		updated, changed := stripNvidiaFromDracutForceDrivers(string(orig))
		if !changed {
			continue
		}
		if bak, berr := saveInitramfsBackupOnce(h, logical, orig); berr != nil {
			return nil, berr
		} else if bak != "" {
			res.Backups = append(res.Backups, bak)
		}
		if err := h.AtomicWriteFile(full, []byte(updated), 0o644); err != nil {
			return nil, fmt.Errorf("write %s: %w", full, err)
		}
		res.Changed = append(res.Changed, logical)
	}
	// Warn clearly if vendor /usr/lib/dracut/dracut.conf.d/*.conf sets force_drivers.
	for _, p := range sortedConfFiles(h, "/usr/lib/dracut/dracut.conf.d") {
		_, fwarns := scanDracutFile(h, p)
		res.Warnings = append(res.Warnings, fwarns...)
	}

	// 2. mkinitcpio: back up and safely strip nvidia* tokens from MODULES=(...).
	mkFiles := append([]string{"/etc/mkinitcpio.conf"}, sortedConfFiles(h, "/etc/mkinitcpio.conf.d")...)
	for _, logical := range mkFiles {
		full := h.RootPath(strings.TrimPrefix(logical, "/"))
		orig, err := h.ReadFile(full)
		if err != nil {
			continue
		}
		updated, changed := stripNvidiaFromMkinitcpio(string(orig))
		if !changed {
			continue
		}
		if bak, berr := saveInitramfsBackupOnce(h, logical, orig); berr != nil {
			return nil, berr
		} else if bak != "" {
			res.Backups = append(res.Backups, bak)
		}
		if err := h.AtomicWriteFile(full, []byte(updated), 0o644); err != nil {
			return nil, fmt.Errorf("write %s: %w", full, err)
		}
		res.Changed = append(res.Changed, logical)
	}

	// 3. initramfs-tools, /etc/modules, /etc/modules-load.d/*.conf: back up and comment out nvidia* lines.
	lineFiles := append([]string{"/etc/initramfs-tools/modules", "/etc/modules"}, sortedConfFiles(h, "/etc/modules-load.d")...)
	for _, logical := range lineFiles {
		full := h.RootPath(strings.TrimPrefix(logical, "/"))
		orig, err := h.ReadFile(full)
		if err != nil {
			continue
		}
		updated, changed := commentNvidiaModuleLines(string(orig))
		if !changed {
			continue
		}
		if bak, berr := saveInitramfsBackupOnce(h, logical, orig); berr != nil {
			return nil, berr
		} else if bak != "" {
			res.Backups = append(res.Backups, bak)
		}
		if err := h.AtomicWriteFile(full, []byte(updated), 0o644); err != nil {
			return nil, fmt.Errorf("write %s: %w", full, err)
		}
		res.Changed = append(res.Changed, logical)
	}

	// 4. booster (/etc/booster.yaml): back up and strip nvidia* from modules_force_load / modules.
	{
		const boosterLogical = "/etc/booster.yaml"
		full := h.RootPath(strings.TrimPrefix(boosterLogical, "/"))
		if orig, err := h.ReadFile(full); err == nil {
			if updated, changed := stripNvidiaFromBooster(string(orig)); changed {
				if bak, berr := saveInitramfsBackupOnce(h, boosterLogical, orig); berr != nil {
					return nil, berr
				} else if bak != "" {
					res.Backups = append(res.Backups, bak)
				}
				if err := h.AtomicWriteFile(full, []byte(updated), 0o644); err != nil {
					return nil, fmt.Errorf("write %s: %w", full, err)
				}
				res.Changed = append(res.Changed, boosterLogical)
			}
		}
	}

	return res, nil
}

func walkBackupFiles(h sys.Host, rootDir, relPrefix string) []string {
	entries, err := h.ReadDir(rootDir)
	if err != nil {
		return nil
	}
	var names []string
	for _, de := range entries {
		names = append(names, de.Name())
	}
	sort.Strings(names)
	var out []string
	for _, name := range names {
		full := filepath.Join(rootDir, name)
		rel := name
		if relPrefix != "" {
			rel = filepath.Join(relPrefix, name)
		}
		fi, err := h.Stat(full)
		if err != nil {
			continue
		}
		if fi.IsDir() {
			out = append(out, walkBackupFiles(h, full, rel)...)
		} else {
			out = append(out, rel)
		}
	}
	return out
}

// RemoveInitramfsOmitNVIDIA removes /etc/dracut.conf.d/99-geforce-sriov.conf
// and restores any initramfs/modules-load config files backed up by
// EnsureInitramfsOmitNVIDIA during uninstall.
func RemoveInitramfsOmitNVIDIA(h sys.Host) (*InitramfsOmitResult, error) {
	res := &InitramfsOmitResult{}
	if h == nil || sys.IsUnraid(h) {
		return res, nil
	}

	dracutDst := h.RootPath(strings.TrimPrefix(DracutOmitConfigPath, "/"))
	if _, err := h.Lstat(dracutDst); err == nil {
		if err := h.Remove(dracutDst); err != nil {
			return nil, fmt.Errorf("remove %s: %w", dracutDst, err)
		}
		res.Changed = append(res.Changed, DracutOmitConfigPath)
	}

	bakRoot := h.RootPath(strings.TrimPrefix(InitramfsBackupDir, "/"))
	rels := walkBackupFiles(h, bakRoot, "")
	for _, rel := range rels {
		bakFull := filepath.Join(bakRoot, rel)
		data, err := h.ReadFile(bakFull)
		if err != nil {
			res.Warnings = append(res.Warnings, fmt.Sprintf("could not read initramfs backup %s: %v", bakFull, err))
			continue
		}
		logical := "/" + filepath.ToSlash(rel)
		target := h.RootPath(rel)
		if err := h.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return nil, fmt.Errorf("create %s: %w", filepath.Dir(target), err)
		}
		if err := h.AtomicWriteFile(target, data, 0o644); err != nil {
			return nil, fmt.Errorf("restore %s: %w", target, err)
		}
		res.Changed = append(res.Changed, logical)
	}
	if len(rels) > 0 {
		_ = h.RemoveAll(bakRoot)
	}

	return res, nil
}

// RefreshInitramfs regenerates host initramfs images using the active distro's
// BLS-aware initramfs tool (update-initramfs + proxmox-boot-tool, dracut-rebuild,
// dracut, limine-mkinitcpio, mkinitcpio, or booster).
func RefreshInitramfs(h sys.Host) (*InitramfsRefreshResult, error) {
	return RefreshInitramfsForKernels(context.Background(), h, nil, false)
}

func resolveDracutTargetForKernel(h sys.Host, kver string) string {
	if mid := readMachineID(h); mid != "" {
		for _, cand := range []string{
			filepath.Join("/efi", mid, kver, "initrd"),
			filepath.Join("/boot/efi", mid, kver, "initrd"),
			filepath.Join("/boot", mid, kver, "initrd"),
		} {
			if fi, err := h.Stat(h.RootPath(strings.TrimPrefix(cand, "/"))); err == nil && fi.Mode().IsRegular() {
				return cand
			}
		}
	}
	candidates := []string{
		"/boot/initrd-" + kver,
		"/boot/initramfs-" + kver + ".img",
		"/boot/initrd.img-" + kver,
	}
	// Arch / CachyOS / EndeavourOS kernel packages record their pkgbase
	// (e.g. "linux", "linux-lts", "linux-zen", "linux-cachyos") under
	// /lib/modules/<kver>/pkgbase, mapping directly to /boot/initramfs-<pkgbase>.img.
	if pkgbase, err := sys.ReadTrimmed(h, h.RootPath("lib", "modules", kver, "pkgbase")); err == nil && pkgbase != "" && !strings.Contains(pkgbase, "/") {
		candidates = append(candidates, "/boot/initramfs-"+pkgbase+".img")
	} else {
		low := strings.ToLower(kver)
		switch {
		case strings.Contains(low, "-cachyos"):
			candidates = append(candidates, "/boot/initramfs-linux-cachyos.img")
		case strings.Contains(low, "-zen"):
			candidates = append(candidates, "/boot/initramfs-linux-zen.img")
		case strings.Contains(low, "-hardened"):
			candidates = append(candidates, "/boot/initramfs-linux-hardened.img")
		case strings.Contains(low, "-lts"):
			candidates = append(candidates, "/boot/initramfs-linux-lts.img")
		case strings.Contains(low, "-arch"):
			candidates = append(candidates, "/boot/initramfs-linux.img")
		}
	}
	for _, cand := range candidates {
		if fi, err := h.Stat(h.RootPath(strings.TrimPrefix(cand, "/"))); err == nil && fi.Mode().IsRegular() {
			return cand
		}
	}
	return ""
}

func resolveBoosterTargetForKernel(h sys.Host, kver string) string {
	if pkgbase, err := sys.ReadTrimmed(h, h.RootPath("lib", "modules", kver, "pkgbase")); err == nil && pkgbase != "" && !strings.Contains(pkgbase, "/") {
		pkgImg := "/boot/booster-" + pkgbase + ".img"
		if fi, err := h.Stat(h.RootPath(strings.TrimPrefix(pkgImg, "/"))); err == nil && fi.Mode().IsRegular() {
			return pkgImg
		}
		kverImg := "/boot/booster-" + kver + ".img"
		if fi, err := h.Stat(h.RootPath(strings.TrimPrefix(kverImg, "/"))); err == nil && fi.Mode().IsRegular() {
			return kverImg
		}
		return pkgImg
	}
	var candidates []string
	low := strings.ToLower(kver)
	switch {
	case strings.Contains(low, "-cachyos-lts"):
		candidates = append(candidates, "/boot/booster-linux-cachyos-lts.img")
	case strings.Contains(low, "-cachyos"):
		candidates = append(candidates, "/boot/booster-linux-cachyos.img")
	case strings.Contains(low, "-zen"):
		candidates = append(candidates, "/boot/booster-linux-zen.img")
	case strings.Contains(low, "-hardened"):
		candidates = append(candidates, "/boot/booster-linux-hardened.img")
	case strings.HasSuffix(low, "-lts"):
		candidates = append(candidates, "/boot/booster-linux-lts.img")
	case strings.Contains(low, "-arch"):
		candidates = append(candidates, "/boot/booster-linux.img")
	}
	for _, cand := range candidates {
		if fi, err := h.Stat(h.RootPath(strings.TrimPrefix(cand, "/"))); err == nil && fi.Mode().IsRegular() {
			return cand
		}
	}
	return "/boot/booster-" + kver + ".img"
}

func hasProxmoxBootUUIDs(h sys.Host) bool {
	if _, err := h.LookPath("proxmox-boot-tool"); err != nil {
		return false
	}
	data, err := h.ReadFile(h.RootPath("etc", "kernel", "proxmox-boot-uuids"))
	if err != nil {
		return false
	}
	for _, raw := range strings.Split(string(data), "\n") {
		line := strings.TrimSpace(raw)
		if line != "" && !strings.HasPrefix(line, "#") {
			return true
		}
	}
	return false
}

func installedKernelVersions(h sys.Host) []string {
	entries, err := h.ReadDir(h.RootPath("lib", "modules"))
	if err != nil {
		return nil
	}
	var out []string
	for _, de := range entries {
		name := de.Name()
		if !de.IsDir() || strings.HasPrefix(name, ".") {
			continue
		}
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// RefreshInitramfsForKernels regenerates initramfs images for kernels (or all
// kernels when kernels is empty) with BLS / Proxmox-ESP / EndeavourOS / openSUSE /
// booster support. When dryRun is true, no commands are executed and Commands
// records what would be run.
func RefreshInitramfsForKernels(ctx context.Context, h sys.Host, kernels []string, dryRun bool) (*InitramfsRefreshResult, error) {
	res := &InitramfsRefreshResult{}
	if h == nil || sys.IsUnraid(h) {
		return res, nil
	}

	runOrRecord := func(bin string, args ...string) error {
		cmdStr := strings.TrimSpace(bin + " " + strings.Join(args, " "))
		res.Commands = append(res.Commands, cmdStr)
		if dryRun {
			return nil
		}
		execRes, err := h.Run(ctx, bin, args...)
		if err != nil || execRes.ExitCode != 0 {
			detail := strings.TrimSpace(execRes.Stderr)
			if detail == "" {
				detail = strings.TrimSpace(execRes.Stdout)
			}
			return fmt.Errorf("%s failed: %v (%s)", cmdStr, err, detail)
		}
		return nil
	}

	var errs []error
	recordErr := func(err error) {
		if err != nil {
			res.Warnings = append(res.Warnings, err.Error())
			errs = append(errs, err)
		}
	}

	// 1. Debian / Ubuntu / Proxmox / Pop!_OS: update-initramfs (+ proxmox-boot-tool refresh).
	if _, err := h.LookPath("update-initramfs"); err == nil {
		res.Tool = "update-initramfs"
		if len(kernels) == 0 {
			recordErr(runOrRecord("update-initramfs", "-u", "-k", "all"))
		} else {
			for _, k := range kernels {
				recordErr(runOrRecord("update-initramfs", "-u", "-k", k))
			}
		}
		if hasProxmoxBootUUIDs(h) {
			recordErr(runOrRecord("proxmox-boot-tool", "refresh"))
		}
		return res, errors.Join(errs...)
	}

	// 2. EndeavourOS systemd-boot BLS kernel/initrd helper.
	if len(kernels) == 0 {
		if _, err := h.LookPath("reinstall-kernels"); err == nil {
			res.Tool = "reinstall-kernels"
			recordErr(runOrRecord("reinstall-kernels"))
			return res, errors.Join(errs...)
		}
	}

	// 3. EndeavourOS dracut + GRUB wrapper.
	if _, err := h.LookPath("dracut-rebuild"); err == nil {
		res.Tool = "dracut-rebuild"
		recordErr(runOrRecord("dracut-rebuild"))
		return res, errors.Join(errs...)
	}

	// 4. Fedora / RHEL / Rocky / Alma / openSUSE / Arch-dracut (BLS-aware!).
	if _, err := h.LookPath("dracut"); err == nil {
		res.Tool = "dracut"
		targetKernels := kernels
		if len(targetKernels) == 0 {
			targetKernels = installedKernelVersions(h)
			if len(targetKernels) == 0 {
				if k, err := h.KernelRelease(); err == nil && strings.TrimSpace(k) != "" {
					targetKernels = []string{strings.TrimSpace(k)}
				}
			}
		}
		if len(targetKernels) == 0 {
			recordErr(runOrRecord("dracut", "--regenerate-all", "--force"))
			return res, errors.Join(errs...)
		}
		needRegenAll := false
		for _, k := range targetKernels {
			targetImg := resolveDracutTargetForKernel(h, k)
			if targetImg != "" {
				recordErr(runOrRecord("dracut", "--force", targetImg, k))
			} else {
				needRegenAll = true
			}
		}
		if needRegenAll {
			recordErr(runOrRecord("dracut", "--regenerate-all", "--force"))
		}
		return res, errors.Join(errs...)
	}

	// 4. CachyOS / Arch Limine bootloader wrapper.
	if _, err := h.LookPath("limine-mkinitcpio"); err == nil {
		res.Tool = "limine-mkinitcpio"
		recordErr(runOrRecord("limine-mkinitcpio"))
		return res, errors.Join(errs...)
	}

	// 5. Arch / CachyOS / Manjaro mkinitcpio.
	if _, err := h.LookPath("mkinitcpio"); err == nil {
		res.Tool = "mkinitcpio"
		recordErr(runOrRecord("mkinitcpio", "-P"))
		return res, errors.Join(errs...)
	}

	// 6. Arch / CachyOS booster.
	if _, err := h.LookPath("booster"); err == nil {
		res.Tool = "booster"
		if len(kernels) == 0 {
			const regenPath = "/usr/lib/booster/regenerate_images"
			if fi, err := h.Stat(h.RootPath(strings.TrimPrefix(regenPath, "/"))); err == nil && fi.Mode().IsRegular() {
				recordErr(runOrRecord(regenPath))
				return res, errors.Join(errs...)
			}
		}
		targetKernels := kernels
		if len(targetKernels) == 0 {
			targetKernels = installedKernelVersions(h)
			if len(targetKernels) == 0 {
				if k, err := h.KernelRelease(); err == nil && strings.TrimSpace(k) != "" {
					targetKernels = []string{strings.TrimSpace(k)}
				}
			}
		}
		for _, k := range targetKernels {
			outImg := resolveBoosterTargetForKernel(h, k)
			recordErr(runOrRecord("booster", "build", "--force", "--kernel-version", k, outImg))
		}
		return res, errors.Join(errs...)
	}

	return res, nil
}
