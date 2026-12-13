package booter

import (
	"archive/tar"
	"bytes"
	"compress/flate"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/noon-at-cgn/geforce-sriov/internal/devices"
	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
)

// ChipFamily identifies which official booter firmware archive covers a GPU
// generation. One archive serves all consumer dies in its family:
//   - FamilyAD102 covers AD102, AD103, AD104, AD106, and AD107.
//   - FamilyGA102 covers GA102, GA103, GA104, GA106, and GA107.
type ChipFamily string

const (
	FamilyAD102 ChipFamily = "ad102"
	FamilyGA102 ChipFamily = "ga102"
)

// AllFamilies lists every chip family supported by the booter extractor.
var AllFamilies = []ChipFamily{FamilyAD102, FamilyGA102}

const (
	// BooterMagic is the little-endian "BTL1" header magic written to
	// booter_load_<chip>.bin bundles.
	BooterMagic         uint32 = 0x314C5442
	BooterBundleVersion uint32 = 1
	BooterHeaderSize           = 72

	// FirmwareDir is the target directory where verified derived booter
	// firmware blobs are installed on the host.
	FirmwareDir = "/lib/firmware/geforce-sriov/booter"

	// Pinned official MIT/GPL NVIDIA open kernel module source archive that
	// produces bit-identical booter_load and gsp_boot assets verified live.
	PinnedSourceVersion = "610.43.03"
	PinnedTarballName   = "NVIDIA-kernel-module-source-610.43.03.tar.xz"
	PinnedTarballURL    = "https://download.nvidia.com/XFree86/NVIDIA-kernel-module-source/NVIDIA-kernel-module-source-610.43.03.tar.xz"
	PinnedTarballSHA256 = "7e118923c7a23edc36114d63273a46e3e04e9af98695a42203e7ac2dfe9fc1dc"

	// Pinned shared GSP firmware used solely for WprMeta setup on GA10x/AD10x.
	PinnedGspGa10xName   = "gsp_ga10x.bin"
	PinnedGspGa10xSize   = int64(84277400)
	PinnedGspGa10xSHA256 = "572373620a37418f24dc16b5031c39338778c3257e48e8408de9a57291b24f3a"

	// Recompiled 620.70.04 / 620.70.06 booter IMAGE_PROD sizes (must be rejected).
	recompiled620AD102ImageSize = 57600
	recompiled620GA102ImageSize = 60928

	maxBindataAssetSize = 16 * 1024 * 1024
	booterSigSize       = 384
	booterHeaderBytes   = 36
	gspBootDescBytes    = 84
)

var (
	// ErrPinnedMismatch is returned when an extracted or installed file does not
	// match its pinned size or SHA-256 digest.
	ErrPinnedMismatch = errors.New("booter asset differs from pinned SHA-256")

	// ErrRecompiled620Ucode is returned when recompiled 620.70.04/620.70.06
	// BooterLoadUcode bindata is supplied instead of pinned 610.43.03/595/580.
	ErrRecompiled620Ucode = errors.New("recompiled 620.70.04/620.70.06 booter ucode is unsupported")
)

// PinnedAsset specifies the exact filename, byte length, and SHA-256 digest
// required for a derived booter firmware file.
type PinnedAsset struct {
	Name   string
	Size   int64
	SHA256 string
	Family ChipFamily
}

// ExtractedAsset describes a derived firmware file verified and written to disk.
type ExtractedAsset struct {
	Name   string
	Path   string
	Size   int64
	SHA256 string
}

var pinnedByFamily = map[ChipFamily][]PinnedAsset{
	FamilyAD102: {
		{
			Name:   "booter_load_ad102.bin",
			Size:   57672,
			SHA256: "6ee05b20e1dc244c08c052f36ef28469b8d09f4955d1fe33e48a179e11a7fd49",
			Family: FamilyAD102,
		},
		{
			Name:   "gsp_boot_ad102.bin",
			Size:   36864,
			SHA256: "45d6335a8185d6ff13e8d1484cea73f68d3d13aa1c19dc080ed1c3482dd5bac0",
			Family: FamilyAD102,
		},
		{
			Name:   "gsp_boot_desc_ad102.bin",
			Size:   84,
			SHA256: "83f8f3f1f5f9496e0ea8fc7103c2beb64d0b6de2f5ffe725f13514de5a95fa42",
			Family: FamilyAD102,
		},
	},
	FamilyGA102: {
		{
			Name:   "booter_load_ga102.bin",
			Size:   61256,
			SHA256: "056cbc064a888f80717726c54d7f64fcd68044d123870c95a74f37f4975dcaa4",
			Family: FamilyGA102,
		},
		{
			Name:   "gsp_boot_ga102.bin",
			Size:   24576,
			SHA256: "3df651acb174fd5f5561a1996965b192f50c5d763168446ed0d4ead19d895768",
			Family: FamilyGA102,
		},
		{
			Name:   "gsp_boot_desc_ga102.bin",
			Size:   84,
			SHA256: "cc5a3fc1f4c47f2fe107b1b68f0176d8a448e6dec84b575e5560ccef5262bf15",
			Family: FamilyGA102,
		},
	},
}

// ChipFamilyForGeneration maps a GPU generation to the booter firmware family
// it requires. Blackwell exposes native ARI and PCIe cap 0x0024 VF ReBAR and
// does not use booter_load, so it returns ("", false).
func ChipFamilyForGeneration(gen devices.Generation) (ChipFamily, bool) {
	switch gen {
	case devices.GenAda:
		return FamilyAD102, true
	case devices.GenAmpere:
		return FamilyGA102, true
	default:
		return "", false
	}
}

// PinnedAssets returns a copy of the 3 pinned derived assets for family.
func PinnedAssets(family ChipFamily) ([]PinnedAsset, error) {
	list, ok := pinnedByFamily[family]
	if !ok {
		return nil, fmt.Errorf("unsupported booter chip family %q (expected %q or %q)", family, FamilyAD102, FamilyGA102)
	}
	out := make([]PinnedAsset, len(list))
	copy(out, list)
	return out, nil
}

// SourceFilenames returns the two relative MIT/GPL generated bindata C paths
// required for family: BooterLoadUcode and GspRmBoot.
func SourceFilenames(family ChipFamily) (booterLoadRel, gspRmBootRel string, err error) {
	if _, ok := pinnedByFamily[family]; !ok {
		return "", "", fmt.Errorf("unsupported booter chip family %q (expected %q or %q)", family, FamilyAD102, FamilyGA102)
	}
	upper := strings.ToUpper(string(family))
	return path.Join("src/nvidia/generated", "g_bindata_kgspGetBinArchiveBooterLoadUcode_"+upper+".c"),
		path.Join("src/nvidia/generated", "g_bindata_kgspGetBinArchiveGspRmBoot_"+upper+".c"),
		nil
}

func defaultHost(h sys.Host) sys.Host {
	if h == nil {
		return sys.NewRealHost("", "")
	}
	return h
}

func isRealHost(h sys.Host) bool {
	_, ok := h.(*sys.RealHost)
	return ok
}

// Extract extracts and SHA-256-verifies the 3 booter firmware files for family
// from sourcePath (either an extracted open-gpu-kernel-modules directory or a
// .tar.xz / .txz / .tar.gz / .tgz / .tar archive) into outDir.
//
// Verification is strictly fail-closed: no files are written to outDir unless
// every derived file matches its pinned size and SHA-256 digest.
func Extract(sourcePath, outDir string, family ChipFamily) ([]ExtractedAsset, error) {
	return ExtractWithHost(sys.NewRealHost("", ""), sourcePath, outDir, family)
}

// ExtractWithHost is the sys.Host-isolated equivalent of Extract.
func ExtractWithHost(h sys.Host, sourcePath, outDir string, family ChipFamily) ([]ExtractedAsset, error) {
	h = defaultHost(h)
	fi, err := h.Stat(sourcePath)
	if err != nil {
		return nil, fmt.Errorf("stat booter source %q: %w", sourcePath, err)
	}
	if fi.IsDir() {
		return ExtractFromDirWithHost(h, sourcePath, outDir, family)
	}
	return ExtractFromArchiveWithHost(h, sourcePath, outDir, family)
}

// ExtractFromDir extracts and verifies the 3 booter firmware files for family
// from an extracted open-gpu-kernel-modules source directory into outDir.
func ExtractFromDir(sourceRoot, outDir string, family ChipFamily) ([]ExtractedAsset, error) {
	return ExtractFromDirWithHost(sys.NewRealHost("", ""), sourceRoot, outDir, family)
}

// ExtractFromDirWithHost is the sys.Host-isolated equivalent of ExtractFromDir.
func ExtractFromDirWithHost(h sys.Host, sourceRoot, outDir string, family ChipFamily) ([]ExtractedAsset, error) {
	h = defaultHost(h)
	booterRel, gspRel, err := SourceFilenames(family)
	if err != nil {
		return nil, err
	}
	booterPath := filepath.Join(sourceRoot, filepath.FromSlash(booterRel))
	gspPath := filepath.Join(sourceRoot, filepath.FromSlash(gspRel))

	booterC, err := h.ReadFile(booterPath)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", booterPath, err)
	}
	gspC, err := h.ReadFile(gspPath)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", gspPath, err)
	}
	return extractAndWriteWithHost(h, booterC, gspC, outDir, family)
}

// ExtractFromArchive extracts and verifies the 3 booter firmware files for
// family from a .tar.xz, .txz, .tar.gz, .tgz, or uncompressed .tar archive of
// NVIDIA's MIT/GPL open kernel module source.
func ExtractFromArchive(archivePath, outDir string, family ChipFamily) ([]ExtractedAsset, error) {
	return ExtractFromArchiveWithHost(sys.NewRealHost("", ""), archivePath, outDir, family)
}

// ExtractFromArchiveWithHost is the sys.Host-isolated equivalent of ExtractFromArchive.
func ExtractFromArchiveWithHost(h sys.Host, archivePath, outDir string, family ChipFamily) ([]ExtractedAsset, error) {
	h = defaultHost(h)
	booterRel, gspRel, err := SourceFilenames(family)
	if err != nil {
		return nil, err
	}

	lower := strings.ToLower(archivePath)
	var files map[string][]byte
	switch {
	case strings.HasSuffix(lower, ".tar.xz") || strings.HasSuffix(lower, ".txz"):
		files, err = readFilesFromTarXZWithHost(context.Background(), h, archivePath, booterRel, gspRel)
	case strings.HasSuffix(lower, ".tar.gz") || strings.HasSuffix(lower, ".tgz"):
		files, err = readFilesFromTarGZWithHost(h, archivePath, booterRel, gspRel)
	case strings.HasSuffix(lower, ".tar"):
		files, err = readFilesFromTarFileWithHost(h, archivePath, booterRel, gspRel)
	default:
		return nil, fmt.Errorf("unsupported archive format %q (expected .tar.xz, .txz, .tar.gz, .tgz, or .tar)", archivePath)
	}
	if err != nil {
		return nil, err
	}
	return extractAndWriteWithHost(h, files[booterRel], files[gspRel], outDir, family)
}

// ExtractFromSources parses the two MIT/GPL bindata C sources in memory,
// builds the 3 derived blobs for family, and verifies every blob's exact byte
// size and pinned SHA-256 digest (fail-closed).
func ExtractFromSources(booterLoadC, gspRmBootC []byte, family ChipFamily) (map[string][]byte, error) {
	pinned, err := PinnedAssets(family)
	if err != nil {
		return nil, err
	}

	booterBlob, imageSize, err := buildBooterBundle(string(booterLoadC))
	if err != nil {
		return nil, fmt.Errorf("build booter_load_%s.bin: %w", family, err)
	}
	gspBoot, gspDesc, err := extractGspBoot(string(gspRmBootC))
	if err != nil {
		return nil, fmt.Errorf("extract gsp_boot_%s: %w", family, err)
	}

	blobs := map[string][]byte{
		"booter_load_" + string(family) + ".bin":   booterBlob,
		"gsp_boot_" + string(family) + ".bin":      gspBoot,
		"gsp_boot_desc_" + string(family) + ".bin": gspDesc,
	}

	for _, want := range pinned {
		got, ok := blobs[want.Name]
		if !ok {
			return nil, fmt.Errorf("internal error: missing derived asset %s", want.Name)
		}
		gotSHA := sha256Hex(got)
		if int64(len(got)) != want.Size || gotSHA != want.SHA256 {
			if isRecompiled620Image(family, want.Name, imageSize) {
				return nil, fmt.Errorf(
					"%w: %s has recompiled IMAGE_PROD (%d B, bundle %d B, sha256=%s; expected %d B, sha256=%s); "+
						"do not extract booter firmware from 620.70.04/620.70.06; use pinned MIT/GPL %s (%s, tarball sha256 %s)",
					ErrRecompiled620Ucode,
					want.Name, imageSize, len(got), gotSHA, want.Size, want.SHA256,
					PinnedSourceVersion, PinnedTarballURL, PinnedTarballSHA256,
				)
			}
			return nil, fmt.Errorf(
				"%w: %s got %d B (sha256=%s), want %d B (sha256=%s); "+
					"use pinned MIT/GPL %s (%s, tarball sha256 %s)",
				ErrPinnedMismatch,
				want.Name, len(got), gotSHA, want.Size, want.SHA256,
				PinnedSourceVersion, PinnedTarballURL, PinnedTarballSHA256,
			)
		}
	}

	return blobs, nil
}

func isRecompiled620Image(family ChipFamily, assetName string, imageSize int) bool {
	if assetName != "booter_load_"+string(family)+".bin" {
		return false
	}
	return (family == FamilyAD102 && imageSize == recompiled620AD102ImageSize) ||
		(family == FamilyGA102 && imageSize == recompiled620GA102ImageSize)
}

func extractAndWriteWithHost(h sys.Host, booterLoadC, gspRmBootC []byte, outDir string, family ChipFamily) ([]ExtractedAsset, error) {
	h = defaultHost(h)
	blobs, err := ExtractFromSources(booterLoadC, gspRmBootC, family)
	if err != nil {
		return nil, err
	}
	if err := h.MkdirAll(outDir, 0o755); err != nil {
		return nil, fmt.Errorf("create output dir %q: %w", outDir, err)
	}
	pinned, err := PinnedAssets(family)
	if err != nil {
		return nil, err
	}
	results := make([]ExtractedAsset, 0, len(pinned))
	for _, spec := range pinned {
		data := blobs[spec.Name]
		dst := filepath.Join(outDir, spec.Name)
		if err := h.AtomicWriteFile(dst, data, 0o644); err != nil {
			return nil, fmt.Errorf("write %s: %w", dst, err)
		}
		results = append(results, ExtractedAsset{
			Name:   spec.Name,
			Path:   dst,
			Size:   int64(len(data)),
			SHA256: spec.SHA256,
		})
	}
	// Best-effort stage gsp_ga10x.bin alongside the 3 derived blobs when a valid
	// host ELF64 image is already present; activate also auto-stages it on demand.
	nvidiaFwDir := h.RootPath(strings.TrimPrefix(NvidiaFirmwareDir, "/"))
	_, _ = EnsureGspImageFromWithHost(h, outDir, nvidiaFwDir, "", family)
	return results, nil
}

// VerifyInstalled checks that all 3 derived booter firmware files for family
// exist in dir as regular files and match their pinned byte sizes and SHA-256
// digests.
func VerifyInstalled(dir string, family ChipFamily) error {
	return VerifyInstalledWithHost(sys.NewRealHost("", ""), dir, family)
}

// VerifyInstalledWithHost is the sys.Host-isolated equivalent of VerifyInstalled.
func VerifyInstalledWithHost(h sys.Host, dir string, family ChipFamily) error {
	h = defaultHost(h)
	pinned, err := PinnedAssets(family)
	if err != nil {
		return err
	}
	for _, spec := range pinned {
		p := filepath.Join(dir, spec.Name)
		if err := VerifyFileWithHost(h, p, spec.Size, spec.SHA256); err != nil {
			return fmt.Errorf("verify %s: %w", spec.Name, err)
		}
	}
	return nil
}

// VerifyGspGa10x checks that gsp_ga10x.bin at path matches the pinned 610.43.03
// size and SHA-256 digest.
func VerifyGspGa10x(filePath string) error {
	return VerifyGspGa10xWithHost(sys.NewRealHost("", ""), filePath)
}

// VerifyGspGa10xWithHost is the sys.Host-isolated equivalent of VerifyGspGa10x.
func VerifyGspGa10xWithHost(h sys.Host, filePath string) error {
	return VerifyFileWithHost(h, filePath, PinnedGspGa10xSize, PinnedGspGa10xSHA256)
}

// VerifyFile checks that filePath is a regular file with exact size and SHA-256.
func VerifyFile(filePath string, wantSize int64, wantSHA256 string) error {
	return VerifyFileWithHost(sys.NewRealHost("", ""), filePath, wantSize, wantSHA256)
}

// VerifyFileWithHost is the sys.Host-isolated equivalent of VerifyFile.
func VerifyFileWithHost(h sys.Host, filePath string, wantSize int64, wantSHA256 string) error {
	h = defaultHost(h)
	fi, err := h.Stat(filePath)
	if err != nil {
		return err
	}
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file", filePath)
	}
	if fi.Size() != wantSize {
		return fmt.Errorf("%w: %s has size %d B, want %d B", ErrPinnedMismatch, filePath, fi.Size(), wantSize)
	}
	gotSHA, err := fileSHA256WithHost(h, filePath)
	if err != nil {
		return err
	}
	if gotSHA != strings.ToLower(wantSHA256) {
		return fmt.Errorf("%w: %s sha256=%s, want %s", ErrPinnedMismatch, filePath, gotSHA, wantSHA256)
	}
	return nil
}

// Archive readers (pure Go stdlib for .tar and .tar.gz; streams via xz -dc for .tar.xz).

func readFilesFromTarFileWithHost(h sys.Host, archivePath string, targets ...string) (map[string][]byte, error) {
	if isRealHost(h) {
		f, err := os.Open(archivePath)
		if err != nil {
			return nil, fmt.Errorf("open tar %q: %w", archivePath, err)
		}
		defer f.Close()
		return readFilesFromTar(f, targets...)
	}
	data, err := h.ReadFile(archivePath)
	if err != nil {
		return nil, fmt.Errorf("open tar %q: %w", archivePath, err)
	}
	return readFilesFromTar(bytes.NewReader(data), targets...)
}

func readFilesFromTarGZWithHost(h sys.Host, archivePath string, targets ...string) (map[string][]byte, error) {
	if isRealHost(h) {
		f, err := os.Open(archivePath)
		if err != nil {
			return nil, fmt.Errorf("open tar.gz %q: %w", archivePath, err)
		}
		defer f.Close()
		gz, err := gzip.NewReader(f)
		if err != nil {
			return nil, fmt.Errorf("gzip reader %q: %w", archivePath, err)
		}
		defer gz.Close()
		return readFilesFromTar(gz, targets...)
	}
	data, err := h.ReadFile(archivePath)
	if err != nil {
		return nil, fmt.Errorf("open tar.gz %q: %w", archivePath, err)
	}
	gz, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("gzip reader %q: %w", archivePath, err)
	}
	defer gz.Close()
	return readFilesFromTar(gz, targets...)
}

func readFilesFromTarXZWithHost(ctx context.Context, h sys.Host, archivePath string, targets ...string) (map[string][]byte, error) {
	if _, err := h.Stat(archivePath); err != nil {
		return nil, fmt.Errorf("stat tar.xz %q: %w", archivePath, err)
	}
	xzBin, err := h.LookPath("xz")
	if err != nil {
		return nil, fmt.Errorf("decompress %q: xz binary not found in PATH: %w", archivePath, err)
	}
	if !isRealHost(h) {
		res, runErr := h.Run(ctx, xzBin, "-dc", "--", archivePath)
		if runErr != nil || res.ExitCode != 0 {
			return nil, fmt.Errorf("xz -dc %q failed: %v (%s)", archivePath, runErr, strings.TrimSpace(res.Stderr))
		}
		return readFilesFromTar(strings.NewReader(res.Stdout), targets...)
	}
	cmd := exec.CommandContext(ctx, xzBin, "-dc", "--", archivePath)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("xz stdout pipe: %w", err)
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start xz -dc %q: %w", archivePath, err)
	}

	found, readErr := readFilesFromTar(stdout, targets...)
	_ = stdout.Close()

	if readErr == nil && len(found) == len(targets) {
		// All target files extracted; terminate xz cleanly instead of waiting
		// for the remainder of a large archive to decompress.
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return found, nil
	}

	waitErr := cmd.Wait()
	if readErr != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg != "" {
			return nil, fmt.Errorf("read tar.xz %q: %w (xz stderr: %s)", archivePath, readErr, msg)
		}
		return nil, fmt.Errorf("read tar.xz %q: %w", archivePath, readErr)
	}
	if waitErr != nil {
		return nil, fmt.Errorf("xz -dc %q failed: %w (%s)", archivePath, waitErr, strings.TrimSpace(stderr.String()))
	}
	return found, nil
}

func readFilesFromTar(r io.Reader, targets ...string) (map[string][]byte, error) {
	want := make(map[string]struct{}, len(targets))
	for _, t := range targets {
		want[path.Clean(t)] = struct{}{}
	}
	found := make(map[string][]byte, len(targets))
	tr := tar.NewReader(r)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("read tar entry: %w", err)
		}
		if hdr.Typeflag != tar.TypeReg && hdr.Typeflag != tar.TypeRegA {
			continue
		}
		member := strings.TrimPrefix(path.Clean(hdr.Name), "./")
		matchedTarget := ""
		for t := range want {
			if member == t || strings.HasSuffix(member, "/"+t) {
				matchedTarget = t
				break
			}
		}
		if matchedTarget == "" {
			continue
		}
		if hdr.Size > maxBindataAssetSize {
			return nil, fmt.Errorf("tar member %q exceeds maximum bindata size (%d B)", hdr.Name, hdr.Size)
		}
		data, err := io.ReadAll(io.LimitReader(tr, maxBindataAssetSize+1))
		if err != nil {
			return nil, fmt.Errorf("read tar member %q: %w", hdr.Name, err)
		}
		if len(data) > maxBindataAssetSize {
			return nil, fmt.Errorf("tar member %q exceeds maximum bindata size", hdr.Name)
		}
		found[matchedTarget] = data
		if len(found) == len(want) {
			return found, nil
		}
	}

	var missing []string
	for _, t := range targets {
		if _, ok := found[path.Clean(t)]; !ok {
			missing = append(missing, t)
		}
	}
	return nil, fmt.Errorf("archive missing required bindata source(s): %s", strings.Join(missing, ", "))
}

// MIT/GPL C bindata parser & DEFLATE+CRC32/ISIZE inflater.

var (
	reCompression    = regexp.MustCompile(`COMPRESSION:\s*(YES|NO)`)
	reDataSize       = regexp.MustCompile(`DATA SIZE \(bytes\):\s*(\d+)`)
	reCompressedSize = regexp.MustCompile(`COMPRESSED SIZE \(bytes\):\s*(\d+)`)
	reHexByte        = regexp.MustCompile(`^0x[0-9a-fA-F]{2}$`)
	reHexU64         = regexp.MustCompile(`^0x[0-9a-fA-F]{1,16}[uU]?[lL]{0,2}$`)
)

// ParseBindataArray extracts and (when marked COMPRESSION: YES) inflates a
// single BINDATA_LABEL_<label>_data[] array from an NVIDIA generated bindata C
// source file, verifying both raw stored size and the trailing 8-byte
// little-endian (CRC32, ISIZE) gzip trailer on compressed streams.
func ParseBindataArray(source, label string) ([]byte, error) {
	marker := "BINDATA_LABEL_" + label + "_data[]"
	first := strings.Index(source, marker)
	if first < 0 {
		return nil, fmt.Errorf("missing bindata label %s", label)
	}
	if strings.Contains(source[first+len(marker):], marker) {
		return nil, fmt.Errorf("duplicate bindata label %s", label)
	}

	winStart := first - 600
	if winStart < 0 {
		winStart = 0
	}
	window := source[winStart:first]
	// Restrict header lookup to the comment block immediately preceding this
	// declaration so metadata from an earlier array cannot bleed through.
	if prevEnd := strings.LastIndex(window, "};"); prevEnd >= 0 {
		window = window[prevEnd+2:]
	}

	compMatches := reCompression.FindAllStringSubmatch(window, -1)
	sizeMatches := reDataSize.FindAllStringSubmatch(window, -1)
	if len(compMatches) == 0 || len(sizeMatches) == 0 {
		return nil, fmt.Errorf("%s: missing COMPRESSION or DATA SIZE declaration", label)
	}
	compressed := compMatches[len(compMatches)-1][1] == "YES"
	expectedSize, err := strconv.Atoi(sizeMatches[len(sizeMatches)-1][1])
	if err != nil || expectedSize <= 0 || expectedSize > maxBindataAssetSize {
		return nil, fmt.Errorf("%s: invalid DATA SIZE %q", label, sizeMatches[len(sizeMatches)-1][1])
	}

	storedSize := expectedSize
	if compressed {
		csMatches := reCompressedSize.FindAllStringSubmatch(window, -1)
		if len(csMatches) == 0 {
			return nil, fmt.Errorf("%s: missing COMPRESSED SIZE declaration", label)
		}
		storedSize, err = strconv.Atoi(csMatches[len(csMatches)-1][1])
		if err != nil || storedSize <= 8 || storedSize > maxBindataAssetSize {
			return nil, fmt.Errorf("%s: invalid COMPRESSED SIZE %q", label, csMatches[len(csMatches)-1][1])
		}
	}

	// Detect NvU64 vs NvU8 declaration on the declaration line itself.
	declLineStart := strings.LastIndex(window, "\n")
	declPrefix := window
	if declLineStart >= 0 {
		declPrefix = window[declLineStart+1:]
	}
	isU64 := strings.Contains(declPrefix, "NvU64")

	body, err := extractInitializerBody(source[first+len(marker):])
	if err != nil {
		return nil, fmt.Errorf("%s: %w", label, err)
	}

	raw, err := parseInitializerBytes(body, isU64, storedSize)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", label, err)
	}

	if !compressed {
		if len(raw) != expectedSize {
			return nil, fmt.Errorf("%s: got %d bytes, header declares %d", label, len(raw), expectedSize)
		}
		return raw, nil
	}

	return inflateBindata(label, raw, expectedSize)
}

func extractInitializerBody(afterMarker string) (string, error) {
	rest := strings.TrimLeft(afterMarker, " \t\r\n")
	if !strings.HasPrefix(rest, "=") {
		return "", errors.New("malformed array declaration: missing '='")
	}
	rest = strings.TrimLeft(rest[1:], " \t\r\n")
	if !strings.HasPrefix(rest, "{") {
		return "", errors.New("malformed array declaration: missing '{'")
	}
	rest = rest[1:]
	closeIdx := strings.Index(rest, "}")
	if closeIdx < 0 {
		return "", errors.New("malformed array declaration: missing '}'")
	}
	afterClose := strings.TrimLeft(rest[closeIdx+1:], " \t\r\n")
	if !strings.HasPrefix(afterClose, ";") {
		return "", errors.New("malformed array declaration: missing ';'")
	}
	return rest[:closeIdx], nil
}

func parseInitializerBytes(body string, isU64 bool, storedSize int) ([]byte, error) {
	trimmed := strings.TrimSpace(body)
	trimmed = strings.TrimSuffix(trimmed, ",")
	if trimmed == "" {
		return nil, errors.New("empty array initializer")
	}
	parts := strings.Split(trimmed, ",")

	if !isU64 {
		if len(parts) != storedSize {
			return nil, fmt.Errorf("byte count mismatch: parsed %d elements, header declares %d", len(parts), storedSize)
		}
		raw := make([]byte, len(parts))
		for i, tok := range parts {
			tok = strings.TrimSpace(tok)
			if !reHexByte.MatchString(tok) {
				return nil, fmt.Errorf("non-byte token %q at index %d", tok, i)
			}
			v, err := strconv.ParseUint(tok[2:], 16, 8)
			if err != nil {
				return nil, fmt.Errorf("parse byte %q at index %d: %w", tok, i, err)
			}
			raw[i] = byte(v)
		}
		return raw, nil
	}

	// 620.x+ generated bindata stores 8-byte little-endian NvU64 words padded to
	// an 8-byte boundary and sliced to storedSize.
	wantWords := (storedSize + 7) / 8
	if len(parts) != wantWords {
		return nil, fmt.Errorf("NvU64 word count mismatch: parsed %d words, expected %d for %d bytes", len(parts), wantWords, storedSize)
	}
	padded := make([]byte, len(parts)*8)
	for i, tok := range parts {
		tok = strings.TrimSpace(tok)
		if !reHexU64.MatchString(tok) {
			return nil, fmt.Errorf("invalid NvU64 token %q at index %d", tok, i)
		}
		hexDigits := strings.TrimRight(tok[2:], "uUlL")
		v, err := strconv.ParseUint(hexDigits, 16, 64)
		if err != nil {
			return nil, fmt.Errorf("parse NvU64 %q at index %d: %w", tok, i, err)
		}
		binary.LittleEndian.PutUint64(padded[i*8:], v)
	}
	for _, b := range padded[storedSize:] {
		if b != 0 {
			return nil, errors.New("non-zero padding byte in NvU64 bindata array")
		}
	}
	return padded[:storedSize], nil
}

// inflateBindata inflates NVIDIA's raw DEFLATE stream followed by an 8-byte
// little-endian (CRC32, ISIZE) gzip trailer (without the gzip header).
func inflateBindata(label string, raw []byte, expectedSize int) ([]byte, error) {
	// bytes.Reader implements both io.Reader and io.ByteReader, so flate.NewReader
	// does not buffer past the exact end of the DEFLATE stream, leaving the
	// trailing 8-byte (CRC32, ISIZE) trailer untouched in br.
	br := bytes.NewReader(raw)
	fr := flate.NewReader(br)
	inflated, err := io.ReadAll(io.LimitReader(fr, int64(expectedSize)+1))
	closeErr := fr.Close()
	if err != nil {
		return nil, fmt.Errorf("%s: inflate error: %w", label, err)
	}
	if closeErr != nil {
		return nil, fmt.Errorf("%s: inflate close error: %w", label, closeErr)
	}
	if len(inflated) != expectedSize {
		return nil, fmt.Errorf("%s: inflated %d bytes, header declares %d", label, len(inflated), expectedSize)
	}
	if br.Len() != 8 {
		return nil, fmt.Errorf("%s: expected 8-byte (CRC32, ISIZE) trailer, got %d trailing bytes", label, br.Len())
	}
	var trailer [8]byte
	if _, err := io.ReadFull(br, trailer[:]); err != nil {
		return nil, fmt.Errorf("%s: read deflate trailer: %w", label, err)
	}
	wantCRC := binary.LittleEndian.Uint32(trailer[0:4])
	wantISize := binary.LittleEndian.Uint32(trailer[4:8])
	gotCRC := crc32.ChecksumIEEE(inflated)
	if wantISize != uint32(expectedSize) {
		return nil, fmt.Errorf("%s: deflate trailer ISIZE %d != expected %d", label, wantISize, expectedSize)
	}
	if gotCRC != wantCRC {
		return nil, fmt.Errorf("%s: deflate trailer CRC32 mismatch (got 0x%08x, trailer 0x%08x)", label, gotCRC, wantCRC)
	}
	return inflated, nil
}

// buildBooterBundle parses the 6 BooterLoadUcode arrays and packs the 72-byte
// BTL1 header + IMAGE_PROD + SIG_PROD bundle.
func buildBooterBundle(source string) ([]byte, int, error) {
	image, err := ParseBindataArray(source, "IMAGE_PROD")
	if err != nil {
		return nil, 0, err
	}
	header, err := ParseBindataArray(source, "HEADER_PROD")
	if err != nil {
		return nil, 0, err
	}
	sigs, err := ParseBindataArray(source, "SIG_PROD")
	if err != nil {
		return nil, 0, err
	}
	patchLocBytes, err := ParseBindataArray(source, "PATCH_LOC")
	if err != nil {
		return nil, 0, err
	}
	patchMetaBytes, err := ParseBindataArray(source, "PATCH_META")
	if err != nil {
		return nil, 0, err
	}
	numSigsBytes, err := ParseBindataArray(source, "NUM_SIGS")
	if err != nil {
		return nil, 0, err
	}

	if len(header) != booterHeaderBytes || len(patchLocBytes) != 4 || len(patchMetaBytes) != 12 || len(numSigsBytes) != 4 {
		return nil, 0, fmt.Errorf(
			"unexpected BooterLoad record sizes (header=%d, patch_loc=%d, patch_meta=%d, num_sigs=%d)",
			len(header), len(patchLocBytes), len(patchMetaBytes), len(numSigsBytes),
		)
	}

	var fields [9]uint32
	for i := range fields {
		fields[i] = binary.LittleEndian.Uint32(header[i*4:])
	}
	loc := binary.LittleEndian.Uint32(patchLocBytes)
	_ = binary.LittleEndian.Uint32(patchMetaBytes[0:4]) // fuse version
	engine := binary.LittleEndian.Uint32(patchMetaBytes[4:8])
	ucode := binary.LittleEndian.Uint32(patchMetaBytes[8:12])
	count := binary.LittleEndian.Uint32(numSigsBytes)

	if count == 0 || uint64(len(sigs)) != uint64(count)*booterSigSize || fields[4] != 1 || ucode == 0 {
		return nil, 0, errors.New("unsupported production Booter signature or application table")
	}

	imgLen := uint64(len(image))
	dmemOff := uint64(fields[2])
	dmemEnd := dmemOff + uint64(fields[3])
	if uint64(loc) < dmemOff || uint64(loc)+booterSigSize > dmemEnd || dmemEnd > imgLen {
		return nil, 0, errors.New("signature patch location lies outside DMEM image")
	}
	ranges := [3][2]uint32{
		{fields[0], fields[1]},
		{fields[2], fields[3]},
		{fields[5], fields[6]},
	}
	for _, r := range ranges {
		off, sz := uint64(r[0]), uint64(r[1])
		if off+sz > imgLen || off%256 != 0 || sz%256 != 0 {
			return nil, 0, fmt.Errorf("invalid Falcon transfer range offset=0x%x size=0x%x", off, sz)
		}
	}

	bundle := make([]byte, BooterHeaderSize+len(image)+len(sigs))
	words := [18]uint32{
		BooterMagic,
		BooterBundleVersion,
		fields[0], fields[1], fields[2], fields[3], fields[4], fields[5], fields[6], fields[7], fields[8],
		loc,
		ucode,
		engine,
		count,
		uint32(len(sigs)),
		uint32(len(image)),
		uint32(len(sigs)),
	}
	for i, w := range words {
		binary.LittleEndian.PutUint32(bundle[i*4:], w)
	}
	copy(bundle[BooterHeaderSize:], image)
	copy(bundle[BooterHeaderSize+len(image):], sigs)
	return bundle, len(image), nil
}

// extractGspBoot extracts UCODE_IMAGE_PROD and UCODE_DESC_PROD (84 B) from
// g_bindata_kgspGetBinArchiveGspRmBoot_<CHIP>.c and validates descriptor bounds.
func extractGspBoot(source string) (image, desc []byte, err error) {
	image, err = ParseBindataArray(source, "UCODE_IMAGE_PROD")
	if err != nil {
		return nil, nil, err
	}
	desc, err = ParseBindataArray(source, "UCODE_DESC_PROD")
	if err != nil {
		return nil, nil, err
	}
	if len(desc) != gspBootDescBytes {
		return nil, nil, fmt.Errorf("unexpected bootloader descriptor length %d (want %d)", len(desc), gspBootDescBytes)
	}
	var fields [21]uint32
	for i := range fields {
		fields[i] = binary.LittleEndian.Uint32(desc[i*4:])
	}
	imgLen := uint64(len(image))
	if fields[0] != 5 || fields[14] != 1 || uint64(fields[19]) != imgLen || fields[20] != 0 {
		return nil, nil, errors.New("unsupported bootloader descriptor header")
	}
	for _, idx := range [...]int{1, 3, 8, 10, 12} {
		off, sz := uint64(fields[idx]), uint64(fields[idx+1])
		if sz == 0 || off+sz > imgLen {
			return nil, nil, fmt.Errorf("bootloader descriptor range [%d] (0x%x+0x%x) outside image (0x%x)", idx, off, sz, imgLen)
		}
	}
	return image, desc, nil
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}
