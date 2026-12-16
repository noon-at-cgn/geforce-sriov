package driver

import (
	"bytes"
	"fmt"
	"io/fs"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	geforcesriov "github.com/noon-at-cgn/geforce-sriov"
	"github.com/noon-at-cgn/geforce-sriov/internal/config"
	"github.com/noon-at-cgn/geforce-sriov/internal/devices"
	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
)

var hunkHeaderRe = regexp.MustCompile(`^@@ -\d+(?:,\d+)? \+\d+(?:,\d+)? @@`)

type pendingPatchEdit struct {
	targetPath string
	data       []byte
	mode       fs.FileMode
}

type patchHunk struct {
	start       int
	end         int
	replacement [][]byte
	header      string
}

// SourcePatchReader reads a named embedded source patch (for example
// "gpu-allow.patch" or "client-accept.patch"). When nil, embedded files from
// geforcesriov.DriverPatches are read.
type SourcePatchReader func(name string) ([]byte, error)

func defaultSourcePatchReader(name string) ([]byte, error) {
	patchPath := "driver-patches/" + strings.TrimPrefix(name, "driver-patches/")
	return geforcesriov.DriverPatches.ReadFile(patchPath)
}

// ComputeSourcePatchesHash returns a deterministic SHA-256 hex digest covering
// all embedded source patches applicable to the build (gpu-allow.patch when
// KeepBootDisplay is set; client-accept.patch and linuxGuestVer when
// KeepBootDisplay or HostCUDA is set and linuxGuestVer differs from driverVer;
// cprm-nostall-nvc.patch when OpenCScheduler is set;
// hags-gb20x-gfxp-wfi.patch for nvidia.ko nv.c on R595+/R620+ hosts;
// os-free-mem-vmalloc-guard.patch for nvidia.ko os-interface.c;
// the version-safe is_virtfn PM/shutdown guard for nvidia.ko nv.c and nv-pci.c;
// vgpu-vfio-default-params.patch + vgpu-vfio-mig-state.patch for
// nvidia-vgpu-vfio.ko; uvm-ada-bar1-sys-noncoherent.patch for nvidia-uvm.ko
// when HostCUDA and P2P are active on R580+; and uvm-r580-bar1-p2p.patch for
// R580 nvidia-uvm.ko when HostCUDA and P2P are active).
func ComputeSourcePatchesHash(cfg config.Config, driverVer, linuxGuestVer string, reader SourcePatchReader) string {
	major := devices.VersionMajor(driverVer)
	wantHagsGFXPWFI := major >= 595
	wantUVMAdaBAR1 := cfg.HostCUDA && EffectiveP2PMode(major, cfg) != config.P2POff && (major == 0 || major >= 580)
	wantUVMR580BAR1 := wantUVMAdaBAR1 && major >= 580 && major < 600
	return computeSourcePatchesHashFor(cfg.KeepBootDisplay(),
		(cfg.KeepBootDisplay() || cfg.HostCUDA) && linuxGuestVer != "" && linuxGuestVer != driverVer,
		cfg.OpenCScheduler,
		wantHagsGFXPWFI,
		true,
		true,
		wantUVMAdaBAR1,
		wantUVMR580BAR1,
		linuxGuestVer, reader)
}

func computeSourcePatchesHashFor(wantGPUAllow, wantClientAccept, wantOpenCSched, wantHagsGFXPWFI, wantOSFreeMemGuard, wantVGPUVFIOParams, wantUVMAdaBAR1, wantUVMR580BAR1 bool, linuxGuestVer string, reader SourcePatchReader) string {
	if reader == nil {
		reader = defaultSourcePatchReader
	}
	var parts []string
	if wantGPUAllow {
		if raw, err := reader("gpu-allow.patch"); err == nil {
			parts = append(parts, "gpu-allow.patch="+sha256Hex(raw))
		}
		if raw, err := reader("drm-vblank-irqsave.patch"); err == nil {
			parts = append(parts, "drm-vblank-irqsave.patch="+sha256Hex(raw))
		}
		if raw, err := reader("drm-dumb-sysmem-fallback.patch"); err == nil {
			parts = append(parts, "drm-dumb-sysmem-fallback.patch="+sha256Hex(raw))
		}
	}
	if wantClientAccept && linuxGuestVer != "" {
		if raw, err := reader("client-accept.patch"); err == nil {
			parts = append(parts, "client-accept.patch:"+linuxGuestVer+"="+sha256Hex(raw))
		}
	}
	if wantOpenCSched {
		if raw, err := reader("cprm-nostall-nvc.patch"); err == nil {
			parts = append(parts, "cprm-nostall-nvc.patch="+sha256Hex(raw))
		}
	}
	if wantHagsGFXPWFI {
		if raw, err := reader("hags-gb20x-gfxp-wfi.patch"); err == nil {
			parts = append(parts, "hags-gb20x-gfxp-wfi.patch="+sha256Hex(raw))
		}
		if raw, err := reader("vgpu-vfio-hws-responder.patch"); err == nil {
			parts = append(parts, "vgpu-vfio-hws-responder.patch="+sha256Hex(raw))
		}
	}
	if wantOSFreeMemGuard {
		if raw, err := reader("os-free-mem-vmalloc-guard.patch"); err == nil {
			parts = append(parts, "os-free-mem-vmalloc-guard.patch="+sha256Hex(raw))
		}
		if raw, err := reader("isr-bh-mutex-guard.patch"); err == nil {
			parts = append(parts, "isr-bh-mutex-guard.patch="+sha256Hex(raw))
		}
		if raw, err := reader("sriov-suspend-guard.patch"); err == nil {
			parts = append(parts, "sriov-suspend-guard.patch="+sha256Hex(raw))
		}
		parts = append(parts, "virtfn-pm-shutdown-guard="+virtfnPMShutdownGuardDigest())
	}
	if wantVGPUVFIOParams {
		if raw, err := reader("vgpu-vfio-default-params.patch"); err == nil {
			parts = append(parts, "vgpu-vfio-default-params.patch="+sha256Hex(raw))
		}
		if raw, err := reader("vgpu-vfio-mig-state.patch"); err == nil {
			parts = append(parts, "vgpu-vfio-mig-state.patch="+sha256Hex(raw))
		}
		parts = append(parts, "vgpu-vfio-lifecycle-safety="+vgpuVfioLifecycleSafetyDigest())
	}
	if wantUVMAdaBAR1 {
		if raw, err := reader("uvm-ada-bar1-sys-noncoherent.patch"); err == nil {
			parts = append(parts, "uvm-ada-bar1-sys-noncoherent.patch="+sha256Hex(raw))
		}
	}
	if wantUVMR580BAR1 {
		if raw, err := reader("uvm-r580-bar1-p2p.patch"); err == nil {
			parts = append(parts, "uvm-r580-bar1-p2p.patch="+sha256Hex(raw))
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return sha256Hex([]byte(strings.Join(parts, "\n") + "\n"))
}

// CombinePatchsetHash folds binaryHash (from ELF PatchObject) and sourceHash
// (from ComputeSourcePatchesHash) into the BuildRecord patchset_sha256 digest.
func CombinePatchsetHash(binaryHash, sourceHash string) string {
	if sourceHash == "" {
		return binaryHash
	}
	return sha256Hex([]byte("binary=" + binaryHash + "\nsource=" + sourceHash + "\n"))
}

// ApplyEmbeddedPatch reads driver-patches/<patchName> from the embedded FS
// (geforcesriov.DriverPatches) and applies it cleanly to treeDir.
func ApplyEmbeddedPatch(h sys.Host, treeDir, patchName string, replacements map[string]string) error {
	patchPath := "driver-patches/" + strings.TrimPrefix(patchName, "driver-patches/")
	raw, err := geforcesriov.DriverPatches.ReadFile(patchPath)
	if err != nil {
		return fmt.Errorf("read embedded patch %s: %w", patchPath, err)
	}
	return ApplySourcePatch(h, treeDir, raw, replacements)
}

// ApplySourcePatch applies an exact, unique unified-diff patch to regular files
// inside treeDir. Every hunk must match exactly once (zero fuzzy offsets). All
// files and hunks are validated before any file is written.
func ApplySourcePatch(h sys.Host, treeDir string, patchData []byte, replacements map[string]string) error {
	if len(replacements) > 0 {
		text := string(patchData)
		for k, v := range replacements {
			text = strings.ReplaceAll(text, k, v)
		}
		patchData = []byte(text)
	}

	lines := splitKeepEnds(patchData)
	i := 0
	for i < len(lines) && !bytes.HasPrefix(lines[i], []byte("--- ")) {
		i++
	}

	seen := make(map[string]bool)
	var edits []pendingPatchEdit

	for i < len(lines) {
		if !bytes.HasPrefix(lines[i], []byte("--- a/")) || i+1 >= len(lines) || !bytes.HasPrefix(lines[i+1], []byte("+++ b/")) {
			return fmt.Errorf("source patch: invalid file header at line %d", i+1)
		}
		relName := strings.TrimSpace(string(lines[i][6:]))
		bName := strings.TrimSpace(string(lines[i+1][6:]))
		if relName == "" || relName != bName || !safeRelPath(relName) {
			return fmt.Errorf("source patch: invalid target path %q", relName)
		}
		if seen[relName] {
			return fmt.Errorf("source patch: duplicate file target %q", relName)
		}
		seen[relName] = true

		// Ensure no symlink traversal along target path components.
		parts := strings.Split(relName, "/")
		cur := treeDir
		for _, part := range parts {
			cur = filepath.Join(cur, part)
			lfi, err := h.Lstat(cur)
			if err != nil {
				return fmt.Errorf("source patch: %s: %w", relName, err)
			}
			if lfi.Mode()&fs.ModeSymlink != 0 {
				return fmt.Errorf("source patch: %s: refusing symlink target", relName)
			}
		}

		targetPath := filepath.Join(treeDir, filepath.FromSlash(relName))
		fi, err := h.Stat(targetPath)
		if err != nil || !fi.Mode().IsRegular() {
			return fmt.Errorf("source patch: %s: missing or not a regular file", relName)
		}
		origBytes, err := h.ReadFile(targetPath)
		if err != nil {
			return fmt.Errorf("source patch: read %s: %w", relName, err)
		}
		origLines := splitKeepEnds(origBytes)

		i += 2
		var hunks []patchHunk
		for i < len(lines) && bytes.HasPrefix(lines[i], []byte("@@ ")) {
			hdr := strings.TrimSpace(string(lines[i]))
			if !hunkHeaderRe.MatchString(hdr) {
				return fmt.Errorf("source patch: %s: invalid hunk header %q", relName, hdr)
			}
			i++
			var before, after [][]byte
			for i < len(lines) {
				line := lines[i]
				if bytes.HasPrefix(line, []byte("--- ")) || bytes.HasPrefix(line, []byte("+++ ")) || bytes.HasPrefix(line, []byte("@@ ")) {
					break
				}
				if len(line) == 0 {
					break
				}
				tag := line[0]
				if tag != ' ' && tag != '+' && tag != '-' {
					break
				}
				val := line[1:]
				if tag != '+' {
					before = append(before, val)
				}
				if tag != '-' {
					after = append(after, val)
				}
				i++
			}
			if len(before) == 0 {
				return fmt.Errorf("source patch: %s: empty context in hunk %s", relName, hdr)
			}
			locs := findLineMatches(origLines, before)
			if len(locs) != 1 {
				return fmt.Errorf("source patch: %s: hunk %s: expected 1 exact match, found %d", relName, hdr, len(locs))
			}
			pos := locs[0]
			hunks = append(hunks, patchHunk{
				start:       pos,
				end:         pos + len(before),
				replacement: after,
				header:      hdr,
			})
		}
		if len(hunks) == 0 {
			return fmt.Errorf("source patch: %s: no hunks", relName)
		}

		sort.Slice(hunks, func(a, b int) bool { return hunks[a].start < hunks[b].start })
		for j := 0; j+1 < len(hunks); j++ {
			if hunks[j].end > hunks[j+1].start {
				return fmt.Errorf("source patch: %s: overlapping hunks %s and %s", relName, hunks[j].header, hunks[j+1].header)
			}
		}

		// Reconstruct patched file from back to front so earlier indices stay valid.
		outLines := append([][]byte(nil), origLines...)
		for j := len(hunks) - 1; j >= 0; j-- {
			hk := hunks[j]
			next := make([][]byte, 0, len(outLines)-(hk.end-hk.start)+len(hk.replacement))
			next = append(next, outLines[:hk.start]...)
			next = append(next, hk.replacement...)
			next = append(next, outLines[hk.end:]...)
			outLines = next
		}

		var buf bytes.Buffer
		for _, l := range outLines {
			buf.Write(l)
		}
		edits = append(edits, pendingPatchEdit{
			targetPath: targetPath,
			data:       buf.Bytes(),
			mode:       fi.Mode().Perm(),
		})

		for i < len(lines) && !bytes.HasPrefix(lines[i], []byte("--- ")) {
			i++
		}
	}

	if len(edits) == 0 {
		return fmt.Errorf("source patch: no file headers found")
	}

	for _, e := range edits {
		mode := e.mode
		if mode == 0 {
			mode = 0o644
		}
		if err := h.AtomicWriteFile(e.targetPath, e.data, mode); err != nil {
			return fmt.Errorf("source patch: write %s: %w", e.targetPath, err)
		}
	}
	return nil
}

func splitKeepEnds(data []byte) [][]byte {
	if len(data) == 0 {
		return nil
	}
	var out [][]byte
	start := 0
	for i := 0; i < len(data); i++ {
		if data[i] == '\n' {
			out = append(out, data[start:i+1])
			start = i + 1
		}
	}
	if start < len(data) {
		out = append(out, data[start:])
	}
	return out
}

func safeRelPath(p string) bool {
	if p == "" || strings.HasPrefix(p, "/") || strings.Contains(p, "\\") {
		return false
	}
	for _, part := range strings.Split(p, "/") {
		if part == "" || part == "." || part == ".." {
			return false
		}
	}
	return true
}

func findLineMatches(haystack, needle [][]byte) []int {
	if len(needle) == 0 || len(needle) > len(haystack) {
		return nil
	}
	var matches []int
	limit := len(haystack) - len(needle)
	for i := 0; i <= limit; i++ {
		ok := true
		for j := 0; j < len(needle); j++ {
			if !bytes.Equal(haystack[i+j], needle[j]) {
				ok = false
				break
			}
		}
		if ok {
			matches = append(matches, i)
		}
	}
	return matches
}

type virtfnGuardAnchor struct {
	name  string
	re    *regexp.Regexp
	guard string
}

type virtfnGuardFile struct {
	relPath string
	anchors []virtfnGuardAnchor
}

var virtfnPMShutdownGuardFiles = []virtfnGuardFile{
	{
		relPath: "nvidia/nv.c",
		anchors: []virtfnGuardAnchor{
			{
				name: "nv_pmops_runtime_suspend",
				re:   regexp.MustCompile(`(?m)^(?:static[ \t]+)?int\s+nv_pmops_runtime_suspend\s*\([^;{}]*\)\s*\{\r?\n`),
				guard: "#ifdef NV_PCI_SRIOV_SUPPORT\n" +
					"    if (dev_is_pci(dev) && to_pci_dev(dev)->is_virtfn)\n" +
					"        return -EBUSY;\n" +
					"#endif\n",
			},
			{
				name: "nv_pmops_runtime_resume",
				re:   regexp.MustCompile(`(?m)^(?:static[ \t]+)?int\s+nv_pmops_runtime_resume\s*\([^;{}]*\)\s*\{\r?\n`),
				guard: "#ifdef NV_PCI_SRIOV_SUPPORT\n" +
					"    if (dev_is_pci(dev) && to_pci_dev(dev)->is_virtfn)\n" +
					"        return 0;\n" +
					"#endif\n",
			},
			{
				name: "nvidia_suspend",
				re:   regexp.MustCompile(`(?m)^(?:static\s+)?NV_STATUS\s+nvidia_suspend\s*\([^;{}]*\)\s*\{\r?\n`),
				guard: "#ifdef NV_PCI_SRIOV_SUPPORT\n" +
					"    if (dev_is_pci(dev) && to_pci_dev(dev)->is_virtfn)\n" +
					"        return NV_OK;\n" +
					"#endif\n",
			},
			{
				name: "nvidia_resume",
				re:   regexp.MustCompile(`(?m)^(?:static\s+)?NV_STATUS\s+nvidia_resume\s*\([^;{}]*\)\s*\{\r?\n`),
				guard: "#ifdef NV_PCI_SRIOV_SUPPORT\n" +
					"    if (dev_is_pci(dev) && to_pci_dev(dev)->is_virtfn)\n" +
					"        return NV_OK;\n" +
					"#endif\n",
			},
		},
	},
	{
		relPath: "nvidia/nv-pci.c",
		anchors: []virtfnGuardAnchor{
			{
				name: "nv_pci_shutdown",
				re:   regexp.MustCompile(`(?m)^(?:static\s+)?void\s+nv_pci_shutdown\s*\([^;{}]*\)\s*\{\r?\n`),
				guard: "#ifdef NV_PCI_SRIOV_SUPPORT\n" +
					"    if (pci_dev->is_virtfn)\n" +
					"        return;\n" +
					"#endif\n",
			},
		},
	},
}

func virtfnPMShutdownGuardDigest() string {
	var b strings.Builder
	b.WriteString("virtfn-pm-shutdown-guard-v3\n")
	for _, f := range virtfnPMShutdownGuardFiles {
		b.WriteString(f.relPath)
		b.WriteByte('\n')
		for _, a := range f.anchors {
			b.WriteString(a.name)
			b.WriteByte('=')
			b.WriteString(a.guard)
		}
	}
	return sha256Hex([]byte(b.String()))
}

var cDeclKeywordPrefixes = []string{
	"struct ", "union ", "enum ",
	"const ", "volatile ", "static ", "register ",
	"unsigned ", "signed ", "long ", "short ",
	"int ", "char ", "void ", "bool ",
	"size_t ", "ssize_t ",
}

var cStmtKeywords = map[string]bool{
	"if": true, "else": true, "for": true, "while": true, "do": true,
	"switch": true, "case": true, "default": true,
	"return": true, "goto": true, "break": true, "continue": true,
}

func isCIdent(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		isAlpha := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_'
		isDigit := c >= '0' && c <= '9'
		if i == 0 && !isAlpha {
			return false
		}
		if !isAlpha && !isDigit {
			return false
		}
	}
	return true
}

// isCDeclarationLine reports whether trimmed is a single-line C local variable
// declaration (as opposed to an executable statement).
func isCDeclarationLine(trimmed string) bool {
	if !strings.HasSuffix(trimmed, ";") {
		return false
	}
	lhs := strings.TrimSpace(strings.TrimSuffix(trimmed, ";"))
	if eq := strings.IndexByte(lhs, '='); eq >= 0 {
		lhs = strings.TrimSpace(lhs[:eq])
	}
	if lhs == "" {
		return false
	}
	for _, pfx := range cDeclKeywordPrefixes {
		if strings.HasPrefix(lhs, pfx) {
			return true
		}
	}
	// Function-pointer declaration such as `NvU32 (*cb)(struct device *dev);`.
	if strings.Contains(lhs, "(*") {
		return true
	}
	// Any remaining '(' is a function call or control-flow statement, not a decl.
	if strings.ContainsAny(lhs, "()") {
		return false
	}
	// Typedef declaration such as `NV_STATUS status` or `nv_linux_state_t *nvl`.
	// Split on whitespace and '*' while rejecting C statement keywords.
	fields := strings.Fields(strings.ReplaceAll(lhs, "*", " "))
	if len(fields) < 2 {
		return false
	}
	if cStmtKeywords[fields[0]] {
		return false
	}
	return isCIdent(fields[0]) && isCIdent(strings.TrimRight(fields[1], ",[]0123456789"))
}

// findC90DeclBlockEnd scans forward from bodyStart (immediately after the
// function's opening "{\n") and returns the byte offset immediately after the
// leading local variable declarations (including balanced #if/#endif blocks
// that declare locals). Placing statements at this offset satisfies C90
// (-Wdeclaration-after-statement) while remaining idempotent on re-application.
func findC90DeclBlockEnd(src []byte, bodyStart int) int {
	pos := bodyStart
	insertPos := bodyStart
	ifDepth := 0
	blockHasDecl := false
	blockHasStmt := false

	for pos < len(src) {
		nl := bytes.IndexByte(src[pos:], '\n')
		var lineEnd int
		if nl < 0 {
			lineEnd = len(src)
		} else {
			lineEnd = pos + nl + 1
		}
		trimmed := strings.TrimSpace(string(src[pos:lineEnd]))
		pos = lineEnd

		if trimmed == "" || strings.HasPrefix(trimmed, "//") ||
			(strings.HasPrefix(trimmed, "/*") && strings.HasSuffix(trimmed, "*/")) {
			continue
		}
		if strings.HasPrefix(trimmed, "#if") {
			if ifDepth == 0 {
				blockHasDecl = false
				blockHasStmt = false
			}
			ifDepth++
			continue
		}
		if strings.HasPrefix(trimmed, "#else") || strings.HasPrefix(trimmed, "#elif") {
			continue
		}
		if strings.HasPrefix(trimmed, "#endif") {
			if ifDepth > 0 {
				ifDepth--
				if ifDepth == 0 {
					if blockHasDecl {
						insertPos = lineEnd
						if blockHasStmt {
							break
						}
					} else if blockHasStmt {
						break
					}
				}
			}
			continue
		}
		if isCDeclarationLine(trimmed) {
			if ifDepth == 0 {
				insertPos = lineEnd
			} else {
				blockHasDecl = true
			}
			continue
		}
		if ifDepth == 0 {
			break
		}
		blockHasStmt = true
	}

	return insertPos
}

// ApplyVirtfnPMShutdownGuard inserts early is_virtfn guards at the top of the
// runtime PM, system PM, and PCI shutdown handlers in nvidia/nv.c and
// nvidia/nv-pci.c. SR-IOV VFs bound to nvidia.ko carry NULL pci_get_drvdata();
// without these guards, runtime suspend/resume (including CONFIG_PM_DEVFREQ),
// system suspend/resume, or PCI shutdown dereference NULL nvl/nv pointers.
//
// Matching only each function signature through its opening brace makes the
// guard version-safe across both R580 and R620 (proprietary and open) source
// trees, idempotent on re-application, and fail-closed if any anchor is missing
// or ambiguous. All files and anchors are validated before any file is written.
func ApplyVirtfnPMShutdownGuard(h sys.Host, treeDir string) error {
	type textEdit struct {
		start int
		end   int
		repl  []byte
	}
	nvStateNullUnsafe := []byte("nv_state_t *nv = NV_STATE_PTR(nvl);")
	nvStateNullSafe := []byte("nv_state_t *nv = (nvl != NULL) ? NV_STATE_PTR(nvl) : NULL;")
	var edits []pendingPatchEdit

	for _, spec := range virtfnPMShutdownGuardFiles {
		relName := spec.relPath
		if !safeRelPath(relName) {
			return fmt.Errorf("virtfn PM/shutdown guard: invalid target path %q", relName)
		}
		parts := strings.Split(relName, "/")
		cur := treeDir
		for _, part := range parts {
			cur = filepath.Join(cur, part)
			lfi, err := h.Lstat(cur)
			if err != nil {
				return fmt.Errorf("virtfn PM/shutdown guard: %s: %w", relName, err)
			}
			if lfi.Mode()&fs.ModeSymlink != 0 {
				return fmt.Errorf("virtfn PM/shutdown guard: %s: refusing symlink target", relName)
			}
		}

		targetPath := filepath.Join(treeDir, filepath.FromSlash(relName))
		fi, err := h.Stat(targetPath)
		if err != nil || !fi.Mode().IsRegular() {
			return fmt.Errorf("virtfn PM/shutdown guard: %s: missing or not a regular file", relName)
		}
		origBytes, err := h.ReadFile(targetPath)
		if err != nil {
			return fmt.Errorf("virtfn PM/shutdown guard: read %s: %w", relName, err)
		}

		var fileEdits []textEdit
		for _, anchor := range spec.anchors {
			locs := anchor.re.FindAllIndex(origBytes, -1)
			if len(locs) != 1 {
				return fmt.Errorf("virtfn PM/shutdown guard: %s: anchor %s: expected 1 match, found %d",
					relName, anchor.name, len(locs))
			}
			bodyStart := locs[0][1]
			insertPos := findC90DeclBlockEnd(origBytes, bodyStart)
			// Avoid UBSAN null-member-offset UB when a leading declaration
			// computes NV_STATE_PTR(nvl) before the is_virtfn/NULL guard runs
			// (e.g. R620 nv_pmops_runtime_suspend on an unbound SR-IOV VF).
			if idx := bytes.Index(origBytes[bodyStart:insertPos], nvStateNullUnsafe); idx >= 0 {
				s := bodyStart + idx
				fileEdits = append(fileEdits, textEdit{
					start: s,
					end:   s + len(nvStateNullUnsafe),
					repl:  nvStateNullSafe,
				})
			}
			guardBytes := []byte(anchor.guard)
			if bytes.Contains(origBytes[insertPos:min(len(origBytes), insertPos+512)], guardBytes) {
				continue
			}
			fileEdits = append(fileEdits, textEdit{start: insertPos, end: insertPos, repl: guardBytes})
		}

		if len(fileEdits) == 0 {
			continue
		}

		sort.Slice(fileEdits, func(a, b int) bool { return fileEdits[a].start < fileEdits[b].start })
		out := append([]byte(nil), origBytes...)
		for j := len(fileEdits) - 1; j >= 0; j-- {
			e := fileEdits[j]
			next := make([]byte, 0, len(out)-(e.end-e.start)+len(e.repl))
			next = append(next, out[:e.start]...)
			next = append(next, e.repl...)
			next = append(next, out[e.end:]...)
			out = next
		}

		edits = append(edits, pendingPatchEdit{
			targetPath: targetPath,
			data:       out,
			mode:       fi.Mode().Perm(),
		})
	}

	for _, e := range edits {
		mode := e.mode
		if mode == 0 {
			mode = 0o644
		}
		if err := h.AtomicWriteFile(e.targetPath, e.data, mode); err != nil {
			return fmt.Errorf("virtfn PM/shutdown guard: write %s: %w", e.targetPath, err)
		}
	}
	return nil
}

func readNamedSourcePatch(name string, reader SourcePatchReader) ([]byte, error) {
	if reader == nil {
		reader = defaultSourcePatchReader
	}
	raw, err := reader(name)
	if err != nil {
		return nil, fmt.Errorf("read source patch %s: %w", name, err)
	}
	return raw, nil
}

var runtimeSuspendPFGuardAnchor = regexp.MustCompile(`(?m)^(?:static[ \t]+)?int\s+nv_pmops_runtime_suspend\s*\([^;{}]*\)\s*\{\r?\n`)

const runtimeSuspendPFActiveVFGuard = "    if (dev_is_pci(dev) && gs_sriov_pdev_has_active_vfs(to_pci_dev(dev)))\n" +
	"        return -EBUSY;\n"

// ApplySRIOVSuspendGuard applies driver-patches/sriov-suspend-guard.patch to
// nvidia/nv.c inside treeDir and inserts the C90-safe runtime-suspend PF
// active-VF guard into nv_pmops_runtime_suspend(). It is idempotent if already
// applied and composes cleanly with ApplyVirtfnPMShutdownGuard,
// client-accept.patch, cprm-nostall-nvc.patch, and hags-gb20x-gfxp-wfi.patch
// across R580 and R620.
func ApplySRIOVSuspendGuard(h sys.Host, treeDir string, reader SourcePatchReader) error {
	target := filepath.Join(treeDir, "nvidia", "nv.c")
	alreadyPatched := false
	if data, err := h.ReadFile(target); err == nil && bytes.Contains(data, []byte("gs_sriov_any_pf_has_active_vfs")) {
		alreadyPatched = true
	}
	if !alreadyPatched {
		raw, err := readNamedSourcePatch("sriov-suspend-guard.patch", reader)
		if err != nil {
			return err
		}
		if err := ApplySourcePatch(h, treeDir, raw, nil); err != nil {
			return err
		}
	}

	// Structurally guard nv_pmops_runtime_suspend() on PFs with active VFs so
	// runtime PM (NVreg_DynamicPowerManagement != 0) cannot power down a PF
	// while SR-IOV VFs exist. Placing after findC90DeclBlockEnd works across
	// both R580 and R620 local-declaration shapes and stays C90-clean.
	origBytes, err := h.ReadFile(target)
	if err != nil {
		return fmt.Errorf("sriov-suspend-guard runtime PM: read %s: %w", target, err)
	}
	locs := runtimeSuspendPFGuardAnchor.FindAllIndex(origBytes, -1)
	if len(locs) != 1 {
		return fmt.Errorf("sriov-suspend-guard runtime PM: nv_pmops_runtime_suspend: expected 1 match, found %d", len(locs))
	}
	insertPos := findC90DeclBlockEnd(origBytes, locs[0][1])
	guardBytes := []byte(runtimeSuspendPFActiveVFGuard)
	if bytes.Contains(origBytes[insertPos:min(len(origBytes), insertPos+512)], guardBytes) {
		return nil
	}
	fi, err := h.Stat(target)
	mode := fs.FileMode(0o644)
	if err == nil && fi.Mode().Perm() != 0 {
		mode = fi.Mode().Perm()
	}
	out := make([]byte, 0, len(origBytes)+len(guardBytes))
	out = append(out, origBytes[:insertPos]...)
	out = append(out, guardBytes...)
	out = append(out, origBytes[insertPos:]...)
	if err := h.AtomicWriteFile(target, out, mode); err != nil {
		return fmt.Errorf("sriov-suspend-guard runtime PM: write %s: %w", target, err)
	}
	return nil
}

// ApplyCompanionDRMPatches applies drm-vblank-irqsave.patch and
// drm-dumb-sysmem-fallback.patch to staged companion nvidia-drm sources inside
// treeDir when the respective target files are present. Each patch is
// idempotent and fails closed if a present file does not match cleanly.
func ApplyCompanionDRMPatches(h sys.Host, treeDir string, reader SourcePatchReader) error {
	modesetPath := filepath.Join(treeDir, "nvidia-drm", "nvidia-drm-modeset.c")
	if fi, err := h.Stat(modesetPath); err == nil && fi.Mode().IsRegular() {
		data, rerr := h.ReadFile(modesetPath)
		if rerr != nil {
			return fmt.Errorf("read %s: %w", modesetPath, rerr)
		}
		if !bytes.Contains(data, []byte("spin_lock_irqsave(&dev->event_lock, flags)")) {
			raw, perr := readNamedSourcePatch("drm-vblank-irqsave.patch", reader)
			if perr != nil {
				return perr
			}
			if err := ApplySourcePatch(h, treeDir, raw, nil); err != nil {
				return fmt.Errorf("apply drm-vblank-irqsave.patch: %w", err)
			}
		}
	}

	gemPath := filepath.Join(treeDir, "nvidia-drm", "nvidia-drm-gem-nvkms-memory.c")
	if fi, err := h.Stat(gemPath); err == nil && fi.Mode().IsRegular() {
		data, rerr := h.ReadFile(gemPath)
		if rerr != nil {
			return fmt.Errorf("read %s: %w", gemPath, rerr)
		}
		if !bytes.Contains(data, []byte("falling back to sysmem")) {
			raw, perr := readNamedSourcePatch("drm-dumb-sysmem-fallback.patch", reader)
			if perr != nil {
				return perr
			}
			if err := ApplySourcePatch(h, treeDir, raw, nil); err != nil {
				return fmt.Errorf("apply drm-dumb-sysmem-fallback.patch: %w", err)
			}
		}
	}
	return nil
}

// ApplyVgpuVfioHwsResponder applies driver-patches/vgpu-vfio-hws-responder.patch
// to nvidia-vgpu-vfio sources inside treeDir on R595+/R620+ CPU-RM builds.
// On pre-R595 (such as R580) builds it is a no-op.
func ApplyVgpuVfioHwsResponder(h sys.Host, treeDir string, major int, reader SourcePatchReader) error {
	if major < 595 {
		return nil
	}
	target := filepath.Join(treeDir, "nvidia-vgpu-vfio", "nvidia-vgpu-vfio.c")
	if data, err := h.ReadFile(target); err == nil && bytes.Contains(data, []byte("vf_hws_bar0_compat")) {
		return nil
	}
	raw, err := readNamedSourcePatch("vgpu-vfio-hws-responder.patch", reader)
	if err != nil {
		return err
	}
	return ApplySourcePatch(h, treeDir, raw, nil)
}

func vgpuVfioLifecycleSafetyDigest() string {
	return sha256Hex([]byte("vgpu-vfio-lifecycle-safety-v1\n" +
		"vgpu_params_store:nul-safe-trim\n" +
		"nv_vgpu_vfio_destroy:early-eperm-ebusy-post-commit-return-0\n" +
		"nv_vgpu_vfio_open:unregister-notifier-on-msix-err\n" +
		"nv_vgpu_vfio_close:nv_wait_for_plugin_completion\n" +
		"nv_vgpu_vfio_reset:preserve-ret-across-flr\n" +
		"nv_vfio_vgpu_get_attach_device:qemu_pid-match\n"))
}

// findCFunctionBody locates the unique C function matching sigRe (whose match
// must end immediately after the function's opening "{") and returns the byte
// range [bodyStart, bodyEnd) spanning from the opening "{" through the matching
// closing "}". Braces inside C string literals, char literals, and comments are
// ignored.
func findCFunctionBody(src []byte, sigRe *regexp.Regexp, label string) (int, int, error) {
	locs := sigRe.FindAllIndex(src, -1)
	if len(locs) != 1 {
		return 0, 0, fmt.Errorf("%s: expected 1 function anchor, found %d", label, len(locs))
	}
	openIdx := bytes.LastIndexByte(src[locs[0][0]:locs[0][1]], '{')
	if openIdx < 0 {
		return 0, 0, fmt.Errorf("%s: opening brace not found in signature match", label)
	}
	start := locs[0][0] + openIdx
	depth := 0
	inLineComment := false
	inBlockComment := false
	inString := false
	inChar := false

	for i := start; i < len(src); i++ {
		c := src[i]
		if inLineComment {
			if c == '\n' {
				inLineComment = false
			}
			continue
		}
		if inBlockComment {
			if c == '*' && i+1 < len(src) && src[i+1] == '/' {
				inBlockComment = false
				i++
			}
			continue
		}
		if inString {
			if c == '\\' && i+1 < len(src) {
				i++
				continue
			}
			if c == '"' {
				inString = false
			}
			continue
		}
		if inChar {
			if c == '\\' && i+1 < len(src) {
				i++
				continue
			}
			if c == '\'' {
				inChar = false
			}
			continue
		}
		if c == '/' && i+1 < len(src) {
			if src[i+1] == '/' {
				inLineComment = true
				i++
				continue
			}
			if src[i+1] == '*' {
				inBlockComment = true
				i++
				continue
			}
		}
		if c == '"' {
			inString = true
			continue
		}
		if c == '\'' {
			inChar = true
			continue
		}
		if c == '{' {
			depth++
		} else if c == '}' {
			depth--
			if depth == 0 {
				return start, i + 1, nil
			}
		}
	}
	return 0, 0, fmt.Errorf("%s: unterminated function body", label)
}

var (
	vgpuParamsStoreSigRe = regexp.MustCompile(`(?m)^ssize_t\s*\r?\nvgpu_params_store\s*\([^;{}]*\)\s*\r?\n\{`)
	vgpuDestroySigRe     = regexp.MustCompile(`(?m)^int\s+nv_vgpu_vfio_destroy\s*\([^;{}]*\)\s*\r?\n\{`)
	vgpuOpenSigRe        = regexp.MustCompile(`(?m)^(?:static\s+)?int\s+nv_vgpu_vfio_open\s*\([^;{}]*\)\s*\r?\n\{`)
	vgpuCloseSigRe       = regexp.MustCompile(`(?m)^(?:static\s+)?void\s+nv_vgpu_vfio_close\s*\([^;{}]*\)\s*\r?\n\{`)
	vgpuResetSigRe       = regexp.MustCompile(`(?m)^(?:static\s+)?int\s+nv_vgpu_vfio_reset\s*\([^;{}]*\)\s*\r?\n\{`)
	vgpuGetAttachSigRe   = regexp.MustCompile(`(?m)^NV_STATUS\s+nv_vfio_vgpu_get_attach_device\s*\([^;{}]*\)\s*\r?\n\{`)

	vgpuDestroyUsageEpermRe = regexp.MustCompile(`(?m)^([ \t]*)ret = -EPERM;\r?\n[ \t]*goto destroy_exit;`)
	vgpuDestroyBusyGotoRe   = regexp.MustCompile(`(?m)^([ \t]*)ret = -EBUSY;\r?\n[ \t]*goto destroy_exit;`)
	vgpuDestroyReturnRetRe  = regexp.MustCompile(`(?m)^([ \t]*)return ret;\r?\n\}`)
	vgpuDestroyLabelRe      = regexp.MustCompile(`(?m)^destroy_exit:\r?\n`)

	vgpuCloseWaitBlockRe = regexp.MustCompile(
		`(?s)` +
			`([ \t]*)if \(status == NV_OK\)\r?\n` +
			`[ \t]*\{\r?\n` +
			`[ \t]*ret = wait_event_interruptible_timeout\(vgpu_dev->wait_queue,\r?\n` +
			`[ \t]*\(vgpu_dev->return_status >= 0\),\r?\n` +
			`[ \t]*msecs_to_jiffies\(([A-Za-z0-9_]+)\)\);\r?\n` +
			`\r?\n` +
			`[ \t]*if \(ret == 0 && vgpu_dev->return_status == -1\)\r?\n` +
			`[ \t]*vgpu_dev->return_status = NV_ERR_TIMEOUT;\r?\n` +
			`[ \t]*\}\r?\n` +
			`[ \t]*else\r?\n` +
			`[ \t]*\{\r?\n` +
			`[ \t]*vgpu_dev->return_status = status;\r?\n` +
			`[ \t]*NV_VGPU_DEV_LOG\(VGPU_ERR, vgpu_dev, "Failed to post VM shutdown event\.\\n"\);\r?\n` +
			`[ \t]*\}\r?\n` +
			`\r?\n` +
			`[ \t]*status = vgpu_dev->return_status;\r?\n` +
			`\r?\n` +
			`[ \t]*if \(status != NV_OK\)\r?\n` +
			`[ \t]*\{\r?\n` +
			`[ \t]*if \(ret == -ERESTARTSYS\)\r?\n` +
			`[ \t]*\{\r?\n` +
			`[ \t]*NV_VGPU_DEV_LOG\(VGPU_INFO, vgpu_dev,\r?\n` +
			`[ \t]*"ERESTARTSYS received, waiting for %d milliseconds before sending sigkill",\r?\n` +
			`[ \t]*VGPU_EXIT_TIMEOUT_MILLISECONDS\);\r?\n` +
			`[ \t]*nv_wait_for_vgpu_task_exit\(vgpu_dev\);\r?\n` +
			`[ \t]*\}\r?\n` +
			`\r?\n` +
			`[ \t]*nv_vgpu_task_kill\(vgpu_dev\);\r?\n` +
			`[ \t]*if \(nv_wait_for_vgpu_task_exit\(vgpu_dev\) == NV_TRUE\)\r?\n` +
			`[ \t]*vgpu_dev->vgpu_task = NULL;\r?\n` +
			`[ \t]*\}`,
	)
)

func replaceUniqueInBody(body, oldStr, newStr, label string) (string, error) {
	cnt := strings.Count(body, oldStr)
	if cnt != 1 {
		return "", fmt.Errorf("%s: expected 1 match, found %d", label, cnt)
	}
	return strings.Replace(body, oldStr, newStr, 1), nil
}

func patchVgpuParamsStoreBody(body string) (string, bool, error) {
	if strings.Contains(body, "vgpu_dev->config_params[len] = '\\0';") {
		return body, false, nil
	}
	oldBlock := "    if (atomic_read(&vgpu_dev->usage_count) == 0)\n" +
		"        ret = snprintf(vgpu_dev->config_params, count, \"%s\", buf);\n" +
		"    else\n" +
		"        ret = -EPERM;"
	newBlock := "    if (atomic_read(&vgpu_dev->usage_count) == 0)\n" +
		"    {\n" +
		"        size_t len = count;\n" +
		"\n" +
		"        while (len > 0 && (buf[len - 1] == '\\n' || buf[len - 1] == '\\r'))\n" +
		"            len--;\n" +
		"        if (len >= sizeof(vgpu_dev->config_params))\n" +
		"            len = sizeof(vgpu_dev->config_params) - 1;\n" +
		"        memcpy(vgpu_dev->config_params, buf, len);\n" +
		"        vgpu_dev->config_params[len] = '\\0';\n" +
		"        ret = count;\n" +
		"    }\n" +
		"    else\n" +
		"        ret = -EPERM;"
	out, err := replaceUniqueInBody(body, oldBlock, newBlock, "vgpu_params_store")
	if err != nil {
		return "", false, err
	}
	return out, true, nil
}

func patchVgpuDestroyBody(body string) (string, bool, error) {
	listDelIdx := strings.Index(body, "list_del(&vgpu_dev->next);")
	if listDelIdx < 0 {
		return "", false, fmt.Errorf("nv_vgpu_vfio_destroy: missing list_del(&vgpu_dev->next)")
	}
	changed := false

	// 1. usage_count != 0 must return -EPERM directly before list_del.
	if m := vgpuDestroyUsageEpermRe.FindAllStringSubmatchIndex(body, -1); len(m) == 1 {
		if m[0][0] >= listDelIdx {
			return "", false, fmt.Errorf("nv_vgpu_vfio_destroy: usage_count -EPERM appears after list_del")
		}
		indent := body[m[0][2]:m[0][3]]
		repl := indent + `NV_VGPU_DEV_LOG(VGPU_ERR, vgpu_dev, "vGPU destroy failed due to non-zero usage count 0x%x\n", atomic_read(&vgpu_dev->usage_count));` + "\n" +
			indent + "return -EPERM;"
		body = body[:m[0][0]] + repl + body[m[0][1]:]
		changed = true
	} else if len(m) > 1 {
		return "", false, fmt.Errorf("nv_vgpu_vfio_destroy: ambiguous -EPERM goto (%d matches)", len(m))
	} else {
		listDelIdx = strings.Index(body, "list_del(&vgpu_dev->next);")
		if !strings.Contains(body[:listDelIdx], "return -EPERM;") {
			return "", false, fmt.Errorf("nv_vgpu_vfio_destroy: missing early return -EPERM before list_del")
		}
	}

	// 2. nv_wait_for_vgpu_task_exit == NV_FALSE else branch must return -EBUSY directly before list_del.
	listDelIdx = strings.Index(body, "list_del(&vgpu_dev->next);")
	if m := vgpuDestroyBusyGotoRe.FindAllStringSubmatchIndex(body, -1); len(m) == 1 {
		if m[0][0] >= listDelIdx {
			return "", false, fmt.Errorf("nv_vgpu_vfio_destroy: -EBUSY goto appears after list_del")
		}
		indent := body[m[0][2]:m[0][3]]
		repl := indent + `NV_VGPU_DEV_LOG(VGPU_ERR, vgpu_dev, "vGPU destroy failed: task still running\n");` + "\n" +
			indent + "return -EBUSY;"
		body = body[:m[0][0]] + repl + body[m[0][1]:]
		changed = true
	} else if len(m) > 1 {
		return "", false, fmt.Errorf("nv_vgpu_vfio_destroy: ambiguous -EBUSY goto (%d matches)", len(m))
	} else if !strings.Contains(body[:listDelIdx], "return -EBUSY;") {
		return "", false, fmt.Errorf("nv_vgpu_vfio_destroy: missing early return -EBUSY before list_del")
	}

	// 3. Post-list_del commit path must always return 0 (never return ret).
	listDelIdx = strings.Index(body, "list_del(&vgpu_dev->next);")
	if m := vgpuDestroyReturnRetRe.FindAllStringSubmatchIndex(body, -1); len(m) == 1 {
		if m[0][0] <= listDelIdx {
			return "", false, fmt.Errorf("nv_vgpu_vfio_destroy: return ret appears before list_del")
		}
		indent := body[m[0][2]:m[0][3]]
		body = body[:m[0][0]] + indent + "return 0;\n}" + body[m[0][1]:]
		changed = true
	} else if !strings.Contains(body[listDelIdx:], "return 0;") {
		return "", false, fmt.Errorf("nv_vgpu_vfio_destroy: missing post-commit return 0")
	}

	// 4. Remove unused destroy_exit: label when no goto destroy_exit remains.
	if !strings.Contains(body, "goto destroy_exit;") && vgpuDestroyLabelRe.MatchString(body) {
		body = vgpuDestroyLabelRe.ReplaceAllString(body, "")
		changed = true
	}

	return body, changed, nil
}

func patchVgpuOpenBody(body string) (string, bool, error) {
	if strings.Contains(body, "nv_vfio_unregister_notifier(vgpu_dev)") {
		return body, false, nil
	}
	oldLine := "    ret = init_msix_vectors_structures(vgpu_dev);"
	newLines := "    ret = init_msix_vectors_structures(vgpu_dev);\n" +
		"    if (ret != 0)\n" +
		"    {\n" +
		"        if (nv_vfio_unregister_notifier(vgpu_dev) != 0)\n" +
		"            NV_VGPU_DEV_LOG(VGPU_ERR, vgpu_dev, \"Failed to unregister notifier.\\n\");\n" +
		"    }"
	out, err := replaceUniqueInBody(body, oldLine, newLines, "nv_vgpu_vfio_open")
	if err != nil {
		return "", false, err
	}
	return out, true, nil
}

func patchVgpuCloseBody(body string) (string, bool, error) {
	if strings.Contains(body, `nv_wait_for_plugin_completion(vgpu_dev, "close"`) {
		return body, false, nil
	}
	locs := vgpuCloseWaitBlockRe.FindAllStringSubmatchIndex(body, -1)
	if len(locs) != 1 {
		return "", false, fmt.Errorf("nv_vgpu_vfio_close: expected 1 shutdown wait block, found %d", len(locs))
	}
	m := locs[0]
	indent := body[m[2]:m[3]]
	timeoutSym := body[m[4]:m[5]]
	repl := indent + "if (status == NV_OK)\n" +
		indent + "{\n" +
		indent + "    ret = nv_wait_for_plugin_completion(vgpu_dev, \"close\",\n" +
		indent + "                                        &vgpu_dev->wait_queue,\n" +
		indent + "                                        &vgpu_dev->return_status,\n" +
		indent + "                                        " + timeoutSym + ");\n" +
		indent + "}\n" +
		indent + "else\n" +
		indent + "{\n" +
		indent + "    vgpu_dev->return_status = status;\n" +
		indent + "    NV_VGPU_DEV_LOG(VGPU_ERR, vgpu_dev, \"Failed to post VM shutdown event.\\n\");\n" +
		indent + "}\n" +
		"\n" +
		indent + "status = vgpu_dev->return_status;\n" +
		"\n" +
		indent + "if (status != NV_OK)\n" +
		indent + "{\n" +
		indent + "    nv_vgpu_task_kill(vgpu_dev);\n" +
		indent + "    if (nv_wait_for_vgpu_task_exit(vgpu_dev) == NV_TRUE)\n" +
		indent + "        vgpu_dev->vgpu_task = NULL;\n" +
		indent + "}"
	return body[:m[0]] + repl + body[m[1]:], true, nil
}

func patchVgpuResetBody(body string) (string, bool, error) {
	if strings.Contains(body, "int flr_ret = do_vf_flr(vgpu_dev);") {
		return body, false, nil
	}
	oldLine := "    ret = do_vf_flr(vgpu_dev);"
	newLines := "    {\n" +
		"        int flr_ret = do_vf_flr(vgpu_dev);\n" +
		"        if (ret == 0)\n" +
		"            ret = flr_ret;\n" +
		"    }"
	out, err := replaceUniqueInBody(body, oldLine, newLines, "nv_vgpu_vfio_reset")
	if err != nil {
		return "", false, err
	}
	return out, true, nil
}

func patchVgpuGetAttachBody(body string) (string, bool, error) {
	if strings.Contains(body, "vgpu_dev_temp->qemu_pid == vgpu_dev->qemu_pid") {
		return body, false, nil
	}
	oldLine := "        if (vgpu_dev_temp->device_state == NV_VGPU_DEV_OPENED)"
	newLines := "        if (vgpu_dev_temp->device_state == NV_VGPU_DEV_OPENED &&\n" +
		"            vgpu_dev_temp->qemu_pid == vgpu_dev->qemu_pid)"
	out, err := replaceUniqueInBody(body, oldLine, newLines, "nv_vfio_vgpu_get_attach_device")
	if err != nil {
		return "", false, err
	}
	return out, true, nil
}

func checkSafeRegularTarget(h sys.Host, treeDir, relName, label string) (string, fs.FileMode, []byte, error) {
	if !safeRelPath(relName) {
		return "", 0, nil, fmt.Errorf("%s: invalid target path %q", label, relName)
	}
	cur := treeDir
	for _, part := range strings.Split(relName, "/") {
		cur = filepath.Join(cur, part)
		lfi, err := h.Lstat(cur)
		if err != nil {
			return "", 0, nil, fmt.Errorf("%s: %s: %w", label, relName, err)
		}
		if lfi.Mode()&fs.ModeSymlink != 0 {
			return "", 0, nil, fmt.Errorf("%s: %s: refusing symlink target", label, relName)
		}
	}
	targetPath := filepath.Join(treeDir, filepath.FromSlash(relName))
	fi, err := h.Stat(targetPath)
	if err != nil || !fi.Mode().IsRegular() {
		return "", 0, nil, fmt.Errorf("%s: %s: missing or not a regular file", label, relName)
	}
	data, err := h.ReadFile(targetPath)
	if err != nil {
		return "", 0, nil, fmt.Errorf("%s: read %s: %w", label, relName, err)
	}
	return targetPath, fi.Mode().Perm(), data, nil
}

// ApplyVgpuVfioLifecycleSafety applies structural lifecycle-safety fixes to
// nvidia-vgpu-vfio/nvidia-vgpu-vfio.c and nvidia-vgpu-vfio/vgpu-devices.c
// across both R580 and R620 source trees:
//   - nv_vgpu_vfio_destroy(): early return -EPERM/-EBUSY before list_del and
//     return 0 after list_del+NV_KFREE commit (fixes R620 UAF & R580 double-list_del);
//   - nv_vgpu_vfio_reset(): preserve plugin error/timeout across do_vf_flr();
//   - nv_vgpu_vfio_close(): graceful -ERESTARTSYS wait via nv_wait_for_plugin_completion()
//     with the file's existing timeout symbol;
//   - vgpu_params_store(): NUL-safe copy without off-by-one truncation;
//   - nv_vgpu_vfio_open(): unregister VFIO notifier on MSI-X setup failure;
//   - nv_vfio_vgpu_get_attach_device(): match vgpu_dev_temp->qemu_pid == vgpu_dev->qemu_pid.
//
// All anchors across both files are validated before any file is written.
// Re-applying to an already-patched tree is a clean no-op.
func ApplyVgpuVfioLifecycleSafety(h sys.Host, treeDir string) error {
	const label = "vgpu-vfio lifecycle safety"

	vfioRel := "nvidia-vgpu-vfio/nvidia-vgpu-vfio.c"
	vfioPath, vfioMode, vfioOrig, err := checkSafeRegularTarget(h, treeDir, vfioRel, label)
	if err != nil {
		return err
	}

	devRel := "nvidia-vgpu-vfio/vgpu-devices.c"
	devPath, devMode, devOrig, err := checkSafeRegularTarget(h, treeDir, devRel, label)
	if err != nil {
		return err
	}

	type bodyPatch struct {
		name string
		re   *regexp.Regexp
		fn   func(string) (string, bool, error)
	}
	type bodyEdit struct {
		start int
		end   int
		repl  string
	}

	applyBodyPatches := func(src []byte, rel string, patches []bodyPatch) ([]byte, bool, error) {
		var edits []bodyEdit
		for _, p := range patches {
			start, end, err := findCFunctionBody(src, p.re, rel+":"+p.name)
			if err != nil {
				return nil, false, fmt.Errorf("%s: %w", label, err)
			}
			patched, changed, err := p.fn(string(src[start:end]))
			if err != nil {
				return nil, false, fmt.Errorf("%s: %s: %w", label, rel, err)
			}
			if changed {
				edits = append(edits, bodyEdit{start: start, end: end, repl: patched})
			}
		}
		if len(edits) == 0 {
			return src, false, nil
		}
		sort.Slice(edits, func(i, j int) bool { return edits[i].start < edits[j].start })
		for i := 0; i+1 < len(edits); i++ {
			if edits[i].end > edits[i+1].start {
				return nil, false, fmt.Errorf("%s: %s: overlapping function edits", label, rel)
			}
		}
		out := append([]byte(nil), src...)
		for i := len(edits) - 1; i >= 0; i-- {
			e := edits[i]
			next := make([]byte, 0, len(out)-(e.end-e.start)+len(e.repl))
			next = append(next, out[:e.start]...)
			next = append(next, []byte(e.repl)...)
			next = append(next, out[e.end:]...)
			out = next
		}
		return out, true, nil
	}

	vfioOut, vfioChanged, err := applyBodyPatches(vfioOrig, vfioRel, []bodyPatch{
		{name: "vgpu_params_store", re: vgpuParamsStoreSigRe, fn: patchVgpuParamsStoreBody},
		{name: "nv_vgpu_vfio_destroy", re: vgpuDestroySigRe, fn: patchVgpuDestroyBody},
		{name: "nv_vgpu_vfio_open", re: vgpuOpenSigRe, fn: patchVgpuOpenBody},
		{name: "nv_vgpu_vfio_close", re: vgpuCloseSigRe, fn: patchVgpuCloseBody},
		{name: "nv_vgpu_vfio_reset", re: vgpuResetSigRe, fn: patchVgpuResetBody},
	})
	if err != nil {
		return err
	}

	devOut, devChanged, err := applyBodyPatches(devOrig, devRel, []bodyPatch{
		{name: "nv_vfio_vgpu_get_attach_device", re: vgpuGetAttachSigRe, fn: patchVgpuGetAttachBody},
	})
	if err != nil {
		return err
	}

	var pending []pendingPatchEdit
	if vfioChanged {
		pending = append(pending, pendingPatchEdit{targetPath: vfioPath, data: vfioOut, mode: vfioMode})
	}
	if devChanged {
		pending = append(pending, pendingPatchEdit{targetPath: devPath, data: devOut, mode: devMode})
	}

	for _, e := range pending {
		mode := e.mode
		if mode == 0 {
			mode = 0o644
		}
		if err := h.AtomicWriteFile(e.targetPath, e.data, mode); err != nil {
			return fmt.Errorf("%s: write %s: %w", label, e.targetPath, err)
		}
	}
	return nil
}
