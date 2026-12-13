// SPDX-License-Identifier: MIT

package driver

import (
	"bytes"
	"context"
	"debug/elf"
	"encoding/binary"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/noon-at-cgn/geforce-sriov/internal/bundle"
	"github.com/noon-at-cgn/geforce-sriov/internal/config"
	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
)

const (
	libCUDAP2PMetaFile   = "libcuda-p2p-backup"
	libCUDAP2PBackupFile = "libcuda-p2p-backup.orig"
)

// LibCUDAP2PSite describes the located silicon-class branch in libcuda.so.*
// (`cmp %rdx,%rax; je rel8` -> `jmp rel8`, 1-byte `74 -> eb`).
type LibCUDAP2PSite struct {
	FuncVA     uint64
	SiteVA     uint64
	FileOffset uint64
	Disp       byte
	Patched    bool
}

// LibCUDAP2PResult reports the outcome of PatchLibCUDAForCrossP2P or RevertLibCUDACrossP2P.
type LibCUDAP2PResult struct {
	TargetPath     string
	BackupPath     string
	FileOffset     uint64
	OriginalSHA256 string
	PatchedSHA256  string
	Changed        bool
	AlreadyPatched bool
	Reverted       bool
}

type elfLoadSeg struct {
	vaddr  uint64
	offset uint64
	filesz uint64
}

func vaToFileOffset(segs []elfLoadSeg, va uint64) (uint64, bool) {
	for _, s := range segs {
		if va >= s.vaddr && va < s.vaddr+s.filesz {
			return s.offset + (va - s.vaddr), true
		}
	}
	return 0, false
}

// LocateLibCUDACrossP2P structurally locates the silicon-class-compatible-pair
// branch (`74 xx` stock or `eb xx` patched) inside an x86_64 ELF64 ET_DYN
// libcuda.so.* image using caller anchors (`cuDeviceCanAccessPeer` and
// `cuCtxEnablePeerAccess`) plus the `{0xc8, 0xc0}` and `0xfffffff0`/`0xf0`
// class-mask predicate shape. Fails closed whenever match count != 1.
func LocateLibCUDACrossP2P(data []byte) (*LibCUDAP2PSite, error) {
	f, err := elf.NewFile(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("libcuda ELF parse failed: %w", err)
	}
	if f.Class != elf.ELFCLASS64 || f.Data != elf.ELFDATA2LSB || f.Machine != elf.EM_X86_64 || f.Type != elf.ET_DYN {
		return nil, fmt.Errorf("libcuda is not an x86_64 little-endian ELF64 shared object")
	}

	var segs []elfLoadSeg
	for _, p := range f.Progs {
		if p.Type == elf.PT_LOAD && p.Filesz > 0 {
			segs = append(segs, elfLoadSeg{vaddr: p.Vaddr, offset: p.Off, filesz: p.Filesz})
		}
	}
	if len(segs) == 0 {
		return nil, fmt.Errorf("libcuda has no PT_LOAD segments")
	}

	textSec := f.Section(".text")
	if textSec == nil || textSec.Type != elf.SHT_PROGBITS || textSec.Flags&elf.SHF_EXECINSTR == 0 || textSec.Size == 0 {
		return nil, fmt.Errorf("libcuda has no executable .text section")
	}
	textStartVA := textSec.Addr
	textEndVA := textSec.Addr + textSec.Size
	inText := func(va uint64) bool {
		return va >= textStartVA && va < textEndVA
	}

	// Collect dynamic symbol anchors.
	dynsyms, err := f.DynamicSymbols()
	if err != nil {
		return nil, fmt.Errorf("read libcuda dynamic symbols: %w", err)
	}
	var canAccessVA, enablePeerVA uint64
	for _, sym := range dynsyms {
		if sym.Section == elf.SHN_UNDEF || sym.Value == 0 {
			continue
		}
		switch sym.Name {
		case "cuDeviceCanAccessPeer":
			canAccessVA = sym.Value
		case "cuCtxEnablePeerAccess":
			enablePeerVA = sym.Value
		}
	}
	if canAccessVA == 0 || enablePeerVA == 0 {
		return nil, fmt.Errorf("libcuda missing required dynamic exports cuDeviceCanAccessPeer/cuCtxEnablePeerAccess")
	}

	// Optional R_X86_64_RELATIVE map from .rela.dyn in case a GOT slot is zeroed.
	relaRelative := make(map[uint64]uint64)
	if relaSec := f.Section(".rela.dyn"); relaSec != nil && relaSec.Type == elf.SHT_RELA && relaSec.Entsize == 24 {
		if rawRela, rerr := relaSec.Data(); rerr == nil {
			for off := 0; off+24 <= len(rawRela); off += 24 {
				rOff := binary.LittleEndian.Uint64(rawRela[off : off+8])
				rInfo := binary.LittleEndian.Uint64(rawRela[off+8 : off+16])
				rAdd := binary.LittleEndian.Uint64(rawRela[off+16 : off+24])
				if elf.R_X86_64(elf.R_TYPE64(rInfo)) == elf.R_X86_64_RELATIVE {
					relaRelative[rOff] = rAdd
				}
			}
		}
	}

	resolveStubBody := func(stubVA uint64, name string) (uint64, error) {
		off, ok := vaToFileOffset(segs, stubVA)
		if !ok || off >= uint64(len(data)) {
			return 0, fmt.Errorf("%s stub VA 0x%x not in any PT_LOAD segment", name, stubVA)
		}
		end := off + 0x50
		if end > uint64(len(data)) {
			end = uint64(len(data))
		}
		buf := data[off:end]
		idx := bytes.Index(buf, []byte{0xff, 0x15})
		if idx < 0 || idx+6 > len(buf) {
			// Direct implementation (no GOT trampoline, e.g., synthetic or static stub).
			if inText(stubVA) {
				return stubVA, nil
			}
			return 0, fmt.Errorf("%s stub at 0x%x has no RIP-relative GOT call", name, stubVA)
		}
		disp := int32(binary.LittleEndian.Uint32(buf[idx+2 : idx+6]))
		gotVA := uint64(int64(stubVA) + int64(idx+6) + int64(disp))
		gotOff, ok := vaToFileOffset(segs, gotVA)
		if !ok || gotOff+8 > uint64(len(data)) {
			return 0, fmt.Errorf("%s GOT slot 0x%x not in any PT_LOAD segment", name, gotVA)
		}
		bodyVA := binary.LittleEndian.Uint64(data[gotOff : gotOff+8])
		if addend, hasRel := relaRelative[gotVA]; hasRel {
			if bodyVA == 0 {
				bodyVA = addend
			} else if bodyVA != addend {
				return 0, fmt.Errorf("%s GOT slot 0x%x disagrees with R_X86_64_RELATIVE addend (0x%x != 0x%x)", name, gotVA, bodyVA, addend)
			}
		}
		if !inText(bodyVA) {
			return 0, fmt.Errorf("%s resolved body 0x%x is outside .text", name, bodyVA)
		}
		return bodyVA, nil
	}

	bCan, err := resolveStubBody(canAccessVA, "cuDeviceCanAccessPeer")
	if err != nil {
		return nil, err
	}
	bEn, err := resolveStubBody(enablePeerVA, "cuCtxEnablePeerAccess")
	if err != nil {
		return nil, err
	}

	scanDirectCalls := func(funcVA uint64, limit uint64) []uint64 {
		off, ok := vaToFileOffset(segs, funcVA)
		if !ok || off >= uint64(len(data)) {
			return nil
		}
		end := off + limit
		if end > uint64(len(data)) {
			end = uint64(len(data))
		}
		buf := data[off:end]
		seen := make(map[uint64]bool)
		var out []uint64
		for i := 0; i+5 <= len(buf); i++ {
			if buf[i] != 0xe8 {
				continue
			}
			rel := int32(binary.LittleEndian.Uint32(buf[i+1 : i+5]))
			tgt := uint64(int64(funcVA) + int64(i+5) + int64(rel))
			if inText(tgt) && !seen[tgt] {
				seen[tgt] = true
				out = append(out, tgt)
			}
		}
		return out
	}

	// Collect callees reachable from cuCtxEnablePeerAccess body within depth 2.
	enableReach := make(map[uint64]bool)
	frontier := []uint64{bEn}
	for depth := 0; depth < 2; depth++ {
		var next []uint64
		for _, fn := range frontier {
			for _, tgt := range scanDirectCalls(fn, 0x200) {
				if !enableReach[tgt] {
					enableReach[tgt] = true
					next = append(next, tgt)
				}
			}
		}
		frontier = next
	}

	findPredicateInFunc := func(funcVA uint64) []LibCUDAP2PSite {
		off, ok := vaToFileOffset(segs, funcVA)
		if !ok || off >= uint64(len(data)) {
			return nil
		}
		end := off + 0x100
		if end > uint64(len(data)) {
			end = uint64(len(data))
		}
		buf := data[off:end]
		// Stop at the next function prologue (`endbr64`) so adjacent helpers are never scanned.
		if len(buf) > 4 {
			if nxt := bytes.Index(buf[4:], []byte{0xf3, 0x0f, 0x1e, 0xfa}); nxt >= 0 {
				buf = buf[:4+nxt]
			}
		}

		var found []LibCUDAP2PSite
		for i := 0; i+5 <= len(buf); i++ {
			// cmp %rdx, %rax (48 39 d0) or cmp %rax, %rdx (48 39 c2)
			if buf[i] != 0x48 || buf[i+1] != 0x39 || (buf[i+2] != 0xd0 && buf[i+2] != 0xc2) {
				continue
			}
			op := buf[i+3]
			disp := buf[i+4]
			if (op != 0x74 && op != 0xeb) || disp == 0 || disp > 0x7f {
				continue
			}

			winStart := off + uint64(i) + 5
			winEnd := winStart + 80
			if winEnd > uint64(len(data)) {
				winEnd = uint64(len(data))
			}
			win := data[winStart:winEnd]

			hasC8 := bytes.Contains(win, []byte{0x48, 0x81, 0xfa, 0xc8, 0x00, 0x00, 0x00}) ||
				bytes.Contains(win, []byte{0x48, 0x3d, 0xc8, 0x00, 0x00, 0x00})
			hasC0 := bytes.Contains(win, []byte{0x48, 0x81, 0xfa, 0xc0, 0x00, 0x00, 0x00}) ||
				bytes.Contains(win, []byte{0x48, 0x3d, 0xc0, 0x00, 0x00, 0x00})
			hasF0 := bytes.Contains(win, []byte{0x83, 0xe0, 0xf0}) &&
				bytes.Contains(win, []byte{0x48, 0x3d, 0xf0, 0x00, 0x00, 0x00}) &&
				bytes.Contains(win, []byte{0x83, 0xe2, 0xf0}) &&
				bytes.Contains(win, []byte{0x48, 0x81, 0xfa, 0xf0, 0x00, 0x00, 0x00})
			if !hasC8 || !hasC0 || !hasF0 {
				continue
			}

			found = append(found, LibCUDAP2PSite{
				FuncVA:     funcVA,
				SiteVA:     funcVA + uint64(i) + 3,
				FileOffset: off + uint64(i) + 3,
				Disp:       disp,
				Patched:    op == 0xeb,
			})
		}
		return found
	}

	var matches []LibCUDAP2PSite
	for _, callee := range scanDirectCalls(bCan, 0x200) {
		if !enableReach[callee] {
			continue
		}
		matches = append(matches, findPredicateInFunc(callee)...)
	}

	if len(matches) == 0 {
		return nil, fmt.Errorf("libcuda silicon-class P2P predicate not found (0 matches; expected 1)")
	}
	if len(matches) != 1 {
		return nil, fmt.Errorf("libcuda silicon-class P2P predicate ambiguous (%d matches; expected 1)", len(matches))
	}
	site := matches[0]
	return &site, nil
}

// PatchLibCUDACrossP2PBytes patches a copy of libcuda.so.* bytes in memory
// (1-byte `74 -> eb` at the uniquely located silicon-class predicate).
// Idempotent when already patched.
func PatchLibCUDACrossP2PBytes(data []byte) ([]byte, *LibCUDAP2PSite, bool, error) {
	site, err := LocateLibCUDACrossP2P(data)
	if err != nil {
		return nil, nil, false, err
	}
	out := append([]byte(nil), data...)
	if site.Patched {
		return out, site, false, nil
	}
	if site.FileOffset >= uint64(len(out)) || out[site.FileOffset] != 0x74 {
		return nil, nil, false, fmt.Errorf("unexpected opcode 0x%02x at libcuda offset 0x%x (expected 0x74)", out[site.FileOffset], site.FileOffset)
	}
	out[site.FileOffset] = 0xeb

	verify, err := LocateLibCUDACrossP2P(out)
	if err != nil || !verify.Patched || verify.FileOffset != site.FileOffset {
		return nil, nil, false, fmt.Errorf("post-patch verification of libcuda failed (err=%v)", err)
	}
	return out, verify, true, nil
}

// FindHostLibCUDA locates the installed host versioned libcuda.so.* file,
// resolving libcuda.so.1 symlinks to the real shared library path.
func FindHostLibCUDA(ctx context.Context, h sys.Host) (string, error) {
	return FindHostLibCUDAForVersion(ctx, h, "")
}

// FindHostLibCUDAForVersion locates the installed host versioned libcuda.so.*
// file. When preferredVer is non-empty, an exact libcuda.so.<preferredVer> file
// (or version-compat symlink resolving to libcuda.so.<hostVer>) is preferred
// over SONAME or lexicographic discovery so a driver downgrade never targets a
// leftover higher-versioned library and version-aligned installs resolve cleanly
// to the real libcuda.so.<hostVer> file.
func FindHostLibCUDAForVersion(ctx context.Context, h sys.Host, preferredVer string) (string, error) {
	dirs := []string{"/usr/lib/x86_64-linux-gnu", "/usr/lib64", "/usr/lib"}
	if preferred, err := DetectLibDir(ctx, h); err == nil && preferred != "" {
		ordered := []string{preferred}
		for _, d := range dirs {
			if d != preferred {
				ordered = append(ordered, d)
			}
		}
		dirs = ordered
	}

	if ver := strings.TrimSpace(preferredVer); ver != "" {
		wantName := "libcuda.so." + ver
		for _, relDir := range dirs {
			dir := h.RootPath(strings.TrimPrefix(relDir, "/"))
			exact := filepath.Join(dir, wantName)
			if resolved, ok := resolveLibCUDATarget(h, exact); ok {
				return resolved, nil
			}
		}
	}

	for _, relDir := range dirs {
		dir := h.RootPath(strings.TrimPrefix(relDir, "/"))
		so1 := filepath.Join(dir, "libcuda.so.1")
		if resolved, ok := resolveLibCUDATarget(h, so1); ok {
			return resolved, nil
		}
		entries, err := h.ReadDir(dir)
		if err != nil {
			continue
		}
		var cands []string
		for _, de := range entries {
			name := de.Name()
			if !strings.HasPrefix(name, "libcuda.so.") || name == "libcuda.so.1" {
				continue
			}
			full := filepath.Join(dir, name)
			// Only collect real regular files so version-compat symlinks never shadow
			// the underlying libcuda.so.<hostVer> target.
			if lfi, err := h.Lstat(full); err == nil && lfi.Mode().IsRegular() {
				cands = append(cands, full)
			}
		}
		if len(cands) > 0 {
			sort.Slice(cands, func(i, j int) bool {
				vi := strings.TrimPrefix(filepath.Base(cands[i]), "libcuda.so.")
				vj := strings.TrimPrefix(filepath.Base(cands[j]), "libcuda.so.")
				if cmp := bundle.CompareVersions(vi, vj); cmp != 0 {
					return cmp < 0
				}
				return cands[i] < cands[j]
			})
			return cands[len(cands)-1], nil
		}
	}
	return "", fmt.Errorf("host libcuda.so.* not found in %s", strings.Join(dirs, ", "))
}

// ResolveHostLibCUDASoname resolves a libcuda.so.1 symlink chain to the
// underlying regular file path on h.
func ResolveHostLibCUDASoname(h sys.Host, sonamePath string) (string, bool) {
	return resolveLibCUDATarget(h, sonamePath)
}

func resolveLibCUDATarget(h sys.Host, startPath string) (string, bool) {
	cur := startPath
	for depth := 0; depth < 8; depth++ {
		if target, err := h.Readlink(cur); err == nil && target != "" {
			if filepath.IsAbs(target) {
				cur = h.RootPath(strings.TrimPrefix(target, "/"))
			} else {
				cur = filepath.Join(filepath.Dir(cur), target)
			}
			continue
		}
		fi, err := h.Stat(cur)
		if err == nil && fi.Mode().IsRegular() {
			return cur, true
		}
		return "", false
	}
	return "", false
}

type libCUDABackupMeta struct {
	Target        string
	BackupFile    string
	FileOffset    uint64
	OrigByte      byte
	OrigSHA256    string
	PatchedSHA256 string
}

func resolveStateDir(h sys.Host, stateDir string) string {
	if stateDir == "" {
		return h.RootPath(strings.TrimPrefix(config.StateDir, "/"))
	}
	return stateDir
}

func parseLibCUDABackupMeta(data []byte) (libCUDABackupMeta, error) {
	var m libCUDABackupMeta
	for _, raw := range strings.Split(string(data), "\n") {
		line := strings.TrimSpace(strings.TrimSuffix(raw, "\r"))
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		switch strings.TrimSpace(k) {
		case "target":
			m.Target = strings.TrimSpace(v)
		case "backup_file":
			m.BackupFile = strings.TrimSpace(v)
		case "file_offset":
			if off, err := strconv.ParseUint(strings.TrimSpace(v), 0, 64); err == nil {
				m.FileOffset = off
			}
		case "orig_byte":
			if b, err := strconv.ParseUint(strings.TrimSpace(v), 0, 8); err == nil {
				m.OrigByte = byte(b)
			}
		case "orig_sha256":
			m.OrigSHA256 = strings.TrimSpace(v)
		case "patched_sha256":
			m.PatchedSHA256 = strings.TrimSpace(v)
		}
	}
	if m.Target == "" || m.OrigSHA256 == "" || m.PatchedSHA256 == "" {
		return libCUDABackupMeta{}, fmt.Errorf("incomplete libcuda-p2p-backup metadata")
	}
	return m, nil
}

func formatLibCUDABackupMeta(m libCUDABackupMeta) []byte {
	var b strings.Builder
	fmt.Fprintf(&b, "target=%s\n", m.Target)
	fmt.Fprintf(&b, "backup_file=%s\n", m.BackupFile)
	fmt.Fprintf(&b, "file_offset=0x%x\n", m.FileOffset)
	fmt.Fprintf(&b, "orig_byte=0x%02x\n", m.OrigByte)
	fmt.Fprintf(&b, "orig_sha256=%s\n", m.OrigSHA256)
	fmt.Fprintf(&b, "patched_sha256=%s\n", m.PatchedSHA256)
	return []byte(b.String())
}

// PatchLibCUDAForCrossP2P applies the 1-byte silicon-class P2P patch (`74 -> eb`)
// to libPath atomically, saving an exact backup copy and SHA-256 metadata under
// stateDir (default /var/lib/geforce-sriov) so RevertLibCUDACrossP2P restores
// the original file byte-identically. Idempotent if already patched.
func PatchLibCUDAForCrossP2P(h sys.Host, libPath, stateDir string) (*LibCUDAP2PResult, error) {
	if libPath == "" {
		return nil, fmt.Errorf("libcuda path is empty")
	}
	if resolved, ok := resolveLibCUDATarget(h, libPath); ok {
		libPath = resolved
	}
	fi, err := h.Stat(libPath)
	if err != nil {
		return nil, fmt.Errorf("stat %s: %w", libPath, err)
	}
	origMode := fi.Mode().Perm()
	if origMode == 0 {
		origMode = 0o755
	}

	raw, err := h.ReadFile(libPath)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", libPath, err)
	}
	curSHA := sha256Hex(raw)

	patched, site, changed, err := PatchLibCUDACrossP2PBytes(raw)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", libPath, err)
	}

	sDir := resolveStateDir(h, stateDir)
	metaPath := filepath.Join(sDir, libCUDAP2PMetaFile)
	backupPath := filepath.Join(sDir, libCUDAP2PBackupFile)

	// If an active backup belongs to a different libcuda.so.<oldver> (for example
	// after switching driver versions), revert or clear the stale backup first so
	// the previous target is not stranded and the new target records clean state.
	if metaRaw, merr := h.ReadFile(metaPath); merr == nil {
		if oldMeta, perr := parseLibCUDABackupMeta(metaRaw); perr == nil &&
			logicalHostPath(h, oldMeta.Target) != logicalHostPath(h, libPath) {
			if _, rerr := RevertLibCUDACrossP2P(h, stateDir); rerr != nil {
				oldBackup := oldMeta.BackupFile
				if oldBackup == "" {
					oldBackup = backupPath
				}
				_ = h.Remove(metaPath)
				_ = h.Remove(oldBackup)
			}
		}
	}

	if !changed {
		res := &LibCUDAP2PResult{
			TargetPath:     libPath,
			BackupPath:     backupPath,
			FileOffset:     site.FileOffset,
			PatchedSHA256:  curSHA,
			Changed:        false,
			AlreadyPatched: true,
		}
		if metaRaw, merr := h.ReadFile(metaPath); merr == nil {
			if m, perr := parseLibCUDABackupMeta(metaRaw); perr == nil &&
				logicalHostPath(h, m.Target) == logicalHostPath(h, libPath) {
				res.OriginalSHA256 = m.OrigSHA256
			}
		}
		return res, nil
	}

	patchedSHA := sha256Hex(patched)

	if err := h.MkdirAll(sDir, 0o755); err != nil {
		return nil, fmt.Errorf("create state dir %s: %w", sDir, err)
	}
	// Save original stock copy before mutating libPath.
	if err := h.AtomicWriteFile(backupPath, raw, 0o644); err != nil {
		return nil, fmt.Errorf("write libcuda backup %s: %w", backupPath, err)
	}
	if sum, err := sys.FileSHA256(h, backupPath); err != nil || sum != curSHA {
		return nil, fmt.Errorf("verify libcuda backup %s failed", backupPath)
	}

	meta := libCUDABackupMeta{
		Target:        libPath,
		BackupFile:    backupPath,
		FileOffset:    site.FileOffset,
		OrigByte:      0x74,
		OrigSHA256:    curSHA,
		PatchedSHA256: patchedSHA,
	}
	if err := h.AtomicWriteFile(metaPath, formatLibCUDABackupMeta(meta), 0o644); err != nil {
		return nil, fmt.Errorf("write libcuda backup metadata %s: %w", metaPath, err)
	}

	// Atomically replace libPath preserving original file mode.
	if err := h.AtomicWriteFile(libPath, patched, origMode); err != nil {
		return nil, fmt.Errorf("write patched %s: %w", libPath, err)
	}
	_ = h.Chmod(libPath, origMode)

	if gotSHA, err := sys.FileSHA256(h, libPath); err != nil || gotSHA != patchedSHA {
		return nil, fmt.Errorf("verify patched %s SHA-256 failed", libPath)
	}

	return &LibCUDAP2PResult{
		TargetPath:     libPath,
		BackupPath:     backupPath,
		FileOffset:     site.FileOffset,
		OriginalSHA256: curSHA,
		PatchedSHA256:  patchedSHA,
		Changed:        true,
	}, nil
}

// RevertLibCUDACrossP2P restores the original stock libcuda.so.* saved by
// PatchLibCUDAForCrossP2P, verifies the restored SHA-256 matches the original
// stock digest, and removes the backup artifacts. Clean no-op when no backup
// is present.
func RevertLibCUDACrossP2P(h sys.Host, stateDir string) (*LibCUDAP2PResult, error) {
	sDir := resolveStateDir(h, stateDir)
	metaPath := filepath.Join(sDir, libCUDAP2PMetaFile)

	metaRaw, err := h.ReadFile(metaPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, fs.ErrNotExist) {
			return &LibCUDAP2PResult{}, nil
		}
		// FakeHost may return non-fs.ErrNotExist when absent; check Stat.
		if _, serr := h.Stat(metaPath); serr != nil {
			return &LibCUDAP2PResult{}, nil
		}
		return nil, fmt.Errorf("read %s: %w", metaPath, err)
	}

	meta, err := parseLibCUDABackupMeta(metaRaw)
	if err != nil {
		return nil, fmt.Errorf("parse %s: %w", metaPath, err)
	}

	backupPath := meta.BackupFile
	if backupPath == "" {
		backupPath = filepath.Join(sDir, libCUDAP2PBackupFile)
	}

	cleanup := func() {
		_ = h.Remove(metaPath)
		_ = h.Remove(backupPath)
	}

	fi, err := h.Stat(meta.Target)
	if err != nil {
		// Target file was already removed (e.g. driver uninstalled); clean up backup state.
		cleanup()
		return &LibCUDAP2PResult{TargetPath: meta.Target, OriginalSHA256: meta.OrigSHA256}, nil
	}
	origMode := fi.Mode().Perm()
	if origMode == 0 {
		origMode = 0o755
	}

	curData, err := h.ReadFile(meta.Target)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", meta.Target, err)
	}
	curSHA := sha256Hex(curData)
	if curSHA == meta.OrigSHA256 {
		cleanup()
		return &LibCUDAP2PResult{
			TargetPath:     meta.Target,
			OriginalSHA256: meta.OrigSHA256,
			PatchedSHA256:  meta.PatchedSHA256,
			Changed:        false,
			Reverted:       true,
		}, nil
	}
	if curSHA != meta.PatchedSHA256 {
		// Live libcuda was externally replaced (e.g. driver upgrade); remove the
		// obsolete ~25 MiB backup and stale metadata so it is not stranded on disk.
		cleanup()
		return nil, fmt.Errorf("refusing to revert %s: file SHA-256 %s does not match recorded patched SHA-256 %s (file was replaced externally)",
			meta.Target, curSHA, meta.PatchedSHA256)
	}

	var restored []byte
	if bData, berr := h.ReadFile(backupPath); berr == nil && sha256Hex(bData) == meta.OrigSHA256 {
		restored = bData
	} else {
		// Fallback to single-byte revert if backup file was removed, gated strictly on OrigSHA256!
		if meta.FileOffset >= uint64(len(curData)) {
			return nil, fmt.Errorf("cannot revert %s: backup missing and offset 0x%x out of bounds", meta.Target, meta.FileOffset)
		}
		cand := append([]byte(nil), curData...)
		cand[meta.FileOffset] = meta.OrigByte
		if sha256Hex(cand) != meta.OrigSHA256 {
			return nil, fmt.Errorf("cannot revert %s: byte-revert SHA-256 mismatch (want %s)", meta.Target, meta.OrigSHA256)
		}
		restored = cand
	}

	if err := h.AtomicWriteFile(meta.Target, restored, origMode); err != nil {
		return nil, fmt.Errorf("restore %s: %w", meta.Target, err)
	}
	_ = h.Chmod(meta.Target, origMode)

	gotSHA, err := sys.FileSHA256(h, meta.Target)
	if err != nil || gotSHA != meta.OrigSHA256 {
		return nil, fmt.Errorf("verify reverted %s SHA-256 failed (got %s, want %s)", meta.Target, gotSHA, meta.OrigSHA256)
	}

	cleanup()
	return &LibCUDAP2PResult{
		TargetPath:     meta.Target,
		BackupPath:     backupPath,
		FileOffset:     meta.FileOffset,
		OriginalSHA256: meta.OrigSHA256,
		PatchedSHA256:  meta.PatchedSHA256,
		Changed:        true,
		Reverted:       true,
	}, nil
}

// HasActiveLibCUDACrossP2PBackup reports whether a libcuda-p2p-backup record is present.
func HasActiveLibCUDACrossP2PBackup(h sys.Host, stateDir string) bool {
	sDir := resolveStateDir(h, stateDir)
	_, err := h.Stat(filepath.Join(sDir, libCUDAP2PMetaFile))
	return err == nil
}

// ActiveLibCUDACrossP2PTarget returns the logical target path recorded in the
// active libcuda-p2p-backup metadata, or "" when no valid backup exists.
func ActiveLibCUDACrossP2PTarget(h sys.Host, stateDir string) string {
	sDir := resolveStateDir(h, stateDir)
	metaRaw, err := h.ReadFile(filepath.Join(sDir, libCUDAP2PMetaFile))
	if err != nil {
		return ""
	}
	meta, err := parseLibCUDABackupMeta(metaRaw)
	if err != nil {
		return ""
	}
	return logicalHostPath(h, meta.Target)
}

// isManagedLibCUDACrossP2PPatch reports whether the file at logicalPath with
// digest curSHA is the exact geforce-sriov cross-generation P2P patched version
// of the stock file whose digest was origSHA.
func isManagedLibCUDACrossP2PPatch(h sys.Host, logicalPath, origSHA, curSHA string) bool {
	sDir := resolveStateDir(h, "")
	metaRaw, err := h.ReadFile(filepath.Join(sDir, libCUDAP2PMetaFile))
	if err != nil {
		return false
	}
	meta, err := parseLibCUDABackupMeta(metaRaw)
	if err != nil {
		return false
	}
	if logicalHostPath(h, meta.Target) != filepath.Clean(logicalPath) {
		return false
	}
	return meta.OrigSHA256 == origSHA && meta.PatchedSHA256 == curSHA
}

// clearLibCUDACrossP2PBackup removes the libcuda cross-gen P2P backup metadata
// and backup file after the target library has been removed.
func clearLibCUDACrossP2PBackup(h sys.Host) {
	sDir := resolveStateDir(h, "")
	metaPath := filepath.Join(sDir, libCUDAP2PMetaFile)
	backupPath := filepath.Join(sDir, libCUDAP2PBackupFile)
	if metaRaw, err := h.ReadFile(metaPath); err == nil {
		if meta, perr := parseLibCUDABackupMeta(metaRaw); perr == nil && meta.BackupFile != "" {
			backupPath = meta.BackupFile
		}
	}
	_ = h.Remove(metaPath)
	_ = h.Remove(backupPath)
}
