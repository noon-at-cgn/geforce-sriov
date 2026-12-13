package booter

import (
	"bytes"
	"crypto/sha256"
	"debug/elf"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
)

const (
	// NvidiaFirmwareDir is the default host directory where NVIDIA driver
	// packages install versioned firmware blobs including gsp_ga10x.bin.
	NvidiaFirmwareDir = "/lib/firmware/nvidia"

	maxGspFWImageSize uint64 = 128 << 20
	gspSignatureSize  uint64 = 4096
)

// ErrGspImageNotFound is returned when no valid ELF64 gsp_ga10x.bin can be
// found to stage into the booter firmware directory.
var ErrGspImageNotFound = errors.New("valid gsp_ga10x.bin not found")

// GspImageInfo describes a validated gsp_ga10x.bin ELF64 firmware image.
type GspImageInfo struct {
	Path        string
	Source      string
	Size        int64
	FWImageSize uint64
	SHA256      string
	Pinned      bool
	Staged      bool
	HasAD10x    bool
	HasGA10x    bool
}

// ValidateGspImage validates that filePath is a regular ELF64 little-endian
// gsp_ga10x.bin containing a valid .fwimage section (<= 128 MiB) and the
// required 4096-byte .fwsignature_{ad10x,ga10x} section for family (or at least
// one of them when family is empty).
func ValidateGspImage(filePath string, family ChipFamily) (GspImageInfo, error) {
	return ValidateGspImageWithHost(sys.NewRealHost("", ""), filePath, family)
}

// ValidateGspImageWithHost is the sys.Host-isolated equivalent of ValidateGspImage.
func ValidateGspImageWithHost(h sys.Host, filePath string, family ChipFamily) (GspImageInfo, error) {
	h = defaultHost(h)
	fi, err := h.Stat(filePath)
	if err != nil {
		return GspImageInfo{}, err
	}
	if !fi.Mode().IsRegular() {
		return GspImageInfo{}, fmt.Errorf("%s is not a regular file", filePath)
	}
	if fi.Size() < 64 {
		return GspImageInfo{}, fmt.Errorf("%s is too small (%d B) to be an ELF64 GSP image", filePath, fi.Size())
	}

	var ef *elf.File
	var sha string
	if isRealHost(h) {
		ef, err = elf.Open(filePath)
		if err != nil {
			return GspImageInfo{}, fmt.Errorf("parse ELF %s: %w", filePath, err)
		}
		defer ef.Close()
	} else {
		data, rerr := h.ReadFile(filePath)
		if rerr != nil {
			return GspImageInfo{}, rerr
		}
		ef, err = elf.NewFile(bytes.NewReader(data))
		if err != nil {
			return GspImageInfo{}, fmt.Errorf("parse ELF %s: %w", filePath, err)
		}
		sha = sha256Hex(data)
	}

	if ef.Class != elf.ELFCLASS64 || ef.Data != elf.ELFDATA2LSB {
		return GspImageInfo{}, fmt.Errorf("%s is not a 64-bit little-endian ELF (class=%v data=%v)", filePath, ef.Class, ef.Data)
	}

	fileSize := uint64(fi.Size())
	fwImg := ef.Section(".fwimage")
	if fwImg == nil {
		return GspImageInfo{}, fmt.Errorf("%s missing .fwimage section", filePath)
	}
	if fwImg.Size == 0 || fwImg.Size > maxGspFWImageSize || fwImg.Offset > fileSize || fwImg.Size > fileSize-fwImg.Offset {
		return GspImageInfo{}, fmt.Errorf("%s has invalid .fwimage bounds (off=0x%x size=%d, file=%d)", filePath, fwImg.Offset, fwImg.Size, fileSize)
	}

	hasValidSig := func(name string) bool {
		sec := ef.Section(name)
		if sec == nil {
			return false
		}
		return sec.Size == gspSignatureSize && sec.Offset <= fileSize && sec.Size <= fileSize-sec.Offset
	}
	hasAD10x := hasValidSig(".fwsignature_ad10x")
	hasGA10x := hasValidSig(".fwsignature_ga10x")

	switch family {
	case FamilyAD102:
		if !hasAD10x {
			return GspImageInfo{}, fmt.Errorf("%s missing valid 4096 B .fwsignature_ad10x section", filePath)
		}
	case FamilyGA102:
		if !hasGA10x {
			return GspImageInfo{}, fmt.Errorf("%s missing valid 4096 B .fwsignature_ga10x section", filePath)
		}
	case "":
		if !hasAD10x && !hasGA10x {
			return GspImageInfo{}, fmt.Errorf("%s missing .fwsignature_ad10x and .fwsignature_ga10x sections", filePath)
		}
	default:
		return GspImageInfo{}, fmt.Errorf("unsupported booter chip family %q", family)
	}

	if sha == "" {
		sha, err = fileSHA256WithHost(h, filePath)
		if err != nil {
			return GspImageInfo{}, err
		}
	}
	pinned := fi.Size() == PinnedGspGa10xSize && sha == PinnedGspGa10xSHA256

	return GspImageInfo{
		Path:        filePath,
		Size:        fi.Size(),
		FWImageSize: fwImg.Size,
		SHA256:      sha,
		Pinned:      pinned,
		HasAD10x:    hasAD10x,
		HasGA10x:    hasGA10x,
	}, nil
}

// EnsureGspImage ensures a valid ELF64 gsp_ga10x.bin is staged in fwDir,
// searching /lib/firmware/nvidia/*/gsp_ga10x.bin (and sibling pinned locations)
// if absent.
func EnsureGspImage(fwDir string, family ChipFamily) (GspImageInfo, error) {
	return EnsureGspImageWithHost(sys.NewRealHost("", ""), fwDir, family)
}

// EnsureGspImageWithHost is the sys.Host-isolated equivalent of EnsureGspImage.
func EnsureGspImageWithHost(h sys.Host, fwDir string, family ChipFamily) (GspImageInfo, error) {
	h = defaultHost(h)
	nvidiaFwDir := h.RootPath(strings.TrimPrefix(NvidiaFirmwareDir, "/"))
	return EnsureGspImageFromWithHost(h, fwDir, nvidiaFwDir, "", family)
}

// EnsureGspImageFrom ensures a valid ELF64 gsp_ga10x.bin is staged in fwDir.
//
// Resolution order:
//  1. Existing valid fwDir/gsp_ga10x.bin (returned immediately, Staged=false).
//  2. Any candidate matching the pinned 610.43.03 SHA-256 (exact match).
//  3. preferredDriverVer under nvidiaFwDir (when non-empty).
//  4. Newest version directory under nvidiaFwDir containing a valid ELF64 gsp_ga10x.bin.
func EnsureGspImageFrom(fwDir, nvidiaFwDir, preferredDriverVer string, family ChipFamily) (GspImageInfo, error) {
	return EnsureGspImageFromWithHost(sys.NewRealHost("", ""), fwDir, nvidiaFwDir, preferredDriverVer, family)
}

// EnsureGspImageFromWithHost is the sys.Host-isolated equivalent of EnsureGspImageFrom.
func EnsureGspImageFromWithHost(h sys.Host, fwDir, nvidiaFwDir, preferredDriverVer string, family ChipFamily) (GspImageInfo, error) {
	h = defaultHost(h)
	dst := filepath.Join(fwDir, PinnedGspGa10xName)
	if info, err := ValidateGspImageWithHost(h, dst, family); err == nil {
		return info, nil
	}

	candidates := collectGspCandidatesWithHost(h, nvidiaFwDir, preferredDriverVer)
	var firstValid *GspImageInfo
	for _, cand := range candidates {
		info, err := ValidateGspImageWithHost(h, cand, family)
		if err != nil {
			continue
		}
		if info.Pinned {
			cp := info
			firstValid = &cp
			break
		}
		if firstValid == nil {
			cp := info
			firstValid = &cp
		}
	}
	if firstValid == nil {
		return GspImageInfo{}, fmt.Errorf("%w (checked %s and %s/*/%s)", ErrGspImageNotFound, dst, nvidiaFwDir, PinnedGspGa10xName)
	}

	if err := h.MkdirAll(fwDir, 0o755); err != nil {
		return GspImageInfo{}, fmt.Errorf("create booter firmware dir %q: %w", fwDir, err)
	}
	if err := copyFileAtomicWithHost(h, firstValid.Path, dst, 0o644); err != nil {
		return GspImageInfo{}, fmt.Errorf("stage %s -> %s: %w", firstValid.Path, dst, err)
	}
	out := *firstValid
	out.Source = firstValid.Path
	out.Path = dst
	out.Staged = true
	return out, nil
}

// VerifyInstalledWithGsp verifies both the 3 pinned chip-specific derived
// blobs for family AND a valid ELF64 gsp_ga10x.bin in dir.
func VerifyInstalledWithGsp(dir string, family ChipFamily) (GspImageInfo, error) {
	return VerifyInstalledWithGspWithHost(sys.NewRealHost("", ""), dir, family)
}

// VerifyInstalledWithGspWithHost is the sys.Host-isolated equivalent of VerifyInstalledWithGsp.
func VerifyInstalledWithGspWithHost(h sys.Host, dir string, family ChipFamily) (GspImageInfo, error) {
	h = defaultHost(h)
	if err := VerifyInstalledWithHost(h, dir, family); err != nil {
		return GspImageInfo{}, err
	}
	info, err := ValidateGspImageWithHost(h, filepath.Join(dir, PinnedGspGa10xName), family)
	if err != nil {
		return GspImageInfo{}, fmt.Errorf("verify %s: %w", PinnedGspGa10xName, err)
	}
	return info, nil
}

func collectGspCandidatesWithHost(h sys.Host, nvidiaFwDir, preferredDriverVer string) []string {
	var out []string
	seen := make(map[string]bool)
	add := func(p string) {
		clean := filepath.Clean(p)
		if seen[clean] {
			return
		}
		seen[clean] = true
		out = append(out, clean)
	}

	if preferredDriverVer != "" && nvidiaFwDir != "" {
		add(filepath.Join(nvidiaFwDir, preferredDriverVer, PinnedGspGa10xName))
	}

	if nvidiaFwDir != "" {
		entries, err := h.ReadDir(nvidiaFwDir)
		if err == nil {
			var dirs []string
			for _, e := range entries {
				if e.IsDir() || e.Type()&os.ModeSymlink != 0 {
					dirs = append(dirs, e.Name())
				}
			}
			sort.Slice(dirs, func(i, j int) bool {
				return compareDriverVersionDesc(dirs[i], dirs[j])
			})
			for _, d := range dirs {
				add(filepath.Join(nvidiaFwDir, d, PinnedGspGa10xName))
			}
		}
	}
	return out
}

// compareDriverVersionDesc orders NVIDIA version directory names newest-first
// using numeric comparison of dot-separated leading components.
func compareDriverVersionDesc(a, b string) bool {
	pa := splitVersionNums(a)
	pb := splitVersionNums(b)
	n := len(pa)
	if len(pb) < n {
		n = len(pb)
	}
	for i := 0; i < n; i++ {
		if pa[i] != pb[i] {
			return pa[i] > pb[i]
		}
	}
	if len(pa) != len(pb) {
		return len(pa) > len(pb)
	}
	return a > b
}

func splitVersionNums(s string) []int {
	// Strip any trailing suffix after '-' (e.g. "580.159.01-custom").
	base := s
	if idx := strings.IndexByte(base, '-'); idx >= 0 {
		base = base[:idx]
	}
	parts := strings.Split(base, ".")
	nums := make([]int, 0, len(parts))
	for _, p := range parts {
		v, err := strconv.Atoi(p)
		if err != nil {
			break
		}
		nums = append(nums, v)
	}
	return nums
}

func fileSHA256WithHost(h sys.Host, filePath string) (string, error) {
	if isRealHost(h) {
		f, err := os.Open(filePath)
		if err != nil {
			return "", err
		}
		defer f.Close()
		sum := sha256.New()
		if _, err := io.Copy(sum, f); err != nil {
			return "", err
		}
		return hex.EncodeToString(sum.Sum(nil)), nil
	}
	data, err := h.ReadFile(filePath)
	if err != nil {
		return "", err
	}
	return sha256Hex(data), nil
}

func copyFileAtomicWithHost(h sys.Host, src, dst string, mode os.FileMode) error {
	if !isRealHost(h) {
		data, err := h.ReadFile(src)
		if err != nil {
			return err
		}
		return h.AtomicWriteFile(dst, data, mode)
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	dir := filepath.Dir(dst)
	tmp, err := os.CreateTemp(dir, ".booter-gsp-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()

	if _, err := io.Copy(tmp, in); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(mode); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, dst); err != nil {
		return err
	}
	cleanup = false
	return nil
}
