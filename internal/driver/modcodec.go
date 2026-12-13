package driver

import (
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"

	"github.com/noon-at-cgn/geforce-sriov/internal/config"
	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
)

var modCodecSeq atomic.Uint64

func makeModCodecTempDir(h sys.Host) (string, error) {
	if _, isFake := h.(*sys.FakeHost); !isFake {
		stateDir := h.RootPath(strings.TrimPrefix(config.StateDir, "/"))
		if err := os.MkdirAll(stateDir, 0o755); err == nil {
			if dir, err := os.MkdirTemp(stateDir, ".modcodec-*"); err == nil {
				return dir, nil
			}
		}
		dir, err := os.MkdirTemp("", "geforce-sriov-modcodec-*")
		if err != nil {
			return "", fmt.Errorf("create temp dir for module codec: %w", err)
		}
		return dir, nil
	}
	name := fmt.Sprintf(".modcodec-%d-%d", os.Getpid(), modCodecSeq.Add(1))
	candidates := []string{
		filepath.Join(h.RootPath(strings.TrimPrefix(config.StateDir, "/")), name),
		filepath.Join(h.RootPath("tmp"), name),
	}
	var lastErr error
	for _, dir := range candidates {
		if err := h.MkdirAll(dir, 0o700); err == nil {
			return dir, nil
		} else {
			lastErr = err
		}
	}
	return "", fmt.Errorf("create temp dir for module codec: %w", lastErr)
}

// ReadDecompressedModule reads a kernel module from modPath, decompressing
// .ko.gz in pure Go and .ko.zst/.ko.xz via file-to-file subprocess I/O so
// large modules (70-85 MiB) never pass through a stdout capture cap.
func ReadDecompressedModule(ctx context.Context, h sys.Host, modPath, ext string) ([]byte, error) {
	switch ext {
	case "", ".ko":
		return h.ReadFile(modPath)
	case ".ko.gz":
		raw, err := h.ReadFile(modPath)
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", modPath, err)
		}
		gr, err := gzip.NewReader(bytes.NewReader(raw))
		if err != nil {
			return nil, fmt.Errorf("gzip decompress %s: %w", modPath, err)
		}
		defer gr.Close()
		out, err := io.ReadAll(gr)
		if err != nil {
			return nil, fmt.Errorf("gzip decompress %s: %w", modPath, err)
		}
		if err := gr.Close(); err != nil {
			return nil, fmt.Errorf("gzip decompress %s: %w", modPath, err)
		}
		return out, nil
	case ".ko.zst":
		tmpDir, err := makeModCodecTempDir(h)
		if err != nil {
			return nil, err
		}
		defer func() { _ = h.RemoveAll(tmpDir) }()
		outPath := filepath.Join(tmpDir, "mod.ko")
		res, err := h.Run(ctx, "zstd", "-d", "-q", "-f", modPath, "-o", outPath)
		if err != nil || res.ExitCode != 0 {
			return nil, fmt.Errorf("zstd decompress %s: %v (%s)", modPath, err, strings.TrimSpace(res.Stderr))
		}
		out, err := h.ReadFile(outPath)
		if err != nil {
			return nil, fmt.Errorf("read zstd output %s: %w", outPath, err)
		}
		return out, nil
	case ".ko.xz":
		tmpDir, err := makeModCodecTempDir(h)
		if err != nil {
			return nil, err
		}
		defer func() { _ = h.RemoveAll(tmpDir) }()
		raw, err := h.ReadFile(modPath)
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", modPath, err)
		}
		inPath := filepath.Join(tmpDir, "mod.ko.xz")
		if err := h.WriteFile(inPath, raw, 0o600); err != nil {
			return nil, fmt.Errorf("stage %s: %w", inPath, err)
		}
		res, err := h.Run(ctx, "xz", "-d", "-f", inPath)
		if err != nil || res.ExitCode != 0 {
			return nil, fmt.Errorf("xz decompress %s: %v (%s)", modPath, err, strings.TrimSpace(res.Stderr))
		}
		outPath := filepath.Join(tmpDir, "mod.ko")
		out, err := h.ReadFile(outPath)
		if err != nil {
			return nil, fmt.Errorf("read xz output %s: %w", outPath, err)
		}
		return out, nil
	default:
		return h.ReadFile(modPath)
	}
}

// CompressModuleForExt encodes an uncompressed kernel module at rawKOPath for
// installation with extension ext (.ko, .ko.gz, .ko.zst, or .ko.xz). Uses
// pure-Go gzip and file-to-file zstd/xz invocations with zero stdout output.
func CompressModuleForExt(ctx context.Context, h sys.Host, rawKOPath, ext string) ([]byte, error) {
	switch ext {
	case "", ".ko":
		return h.ReadFile(rawKOPath)
	case ".ko.gz":
		raw, err := h.ReadFile(rawKOPath)
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", rawKOPath, err)
		}
		var buf bytes.Buffer
		gw := gzip.NewWriter(&buf)
		if _, err := gw.Write(raw); err != nil {
			_ = gw.Close()
			return nil, fmt.Errorf("gzip compress %s: %w", rawKOPath, err)
		}
		if err := gw.Close(); err != nil {
			return nil, fmt.Errorf("gzip compress %s: %w", rawKOPath, err)
		}
		return buf.Bytes(), nil
	case ".ko.zst":
		tmpDir, err := makeModCodecTempDir(h)
		if err != nil {
			return nil, err
		}
		defer func() { _ = h.RemoveAll(tmpDir) }()
		outPath := filepath.Join(tmpDir, "mod.ko.zst")
		res, err := h.Run(ctx, "zstd", "-q", "-f", rawKOPath, "-o", outPath)
		if err != nil || res.ExitCode != 0 {
			return nil, fmt.Errorf("zstd compress %s: %v (%s)", rawKOPath, err, strings.TrimSpace(res.Stderr))
		}
		out, err := h.ReadFile(outPath)
		if err != nil {
			return nil, fmt.Errorf("read zstd output %s: %w", outPath, err)
		}
		return out, nil
	case ".ko.xz":
		tmpDir, err := makeModCodecTempDir(h)
		if err != nil {
			return nil, err
		}
		defer func() { _ = h.RemoveAll(tmpDir) }()
		raw, err := h.ReadFile(rawKOPath)
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", rawKOPath, err)
		}
		inPath := filepath.Join(tmpDir, "mod.ko")
		if err := h.WriteFile(inPath, raw, 0o600); err != nil {
			return nil, fmt.Errorf("stage %s: %w", inPath, err)
		}
		res, err := h.Run(ctx, "xz", "--check=crc32", "--lzma2=dict=1MiB", "-f", inPath)
		if err != nil || res.ExitCode != 0 {
			return nil, fmt.Errorf("xz compress %s: %v (%s)", rawKOPath, err, strings.TrimSpace(res.Stderr))
		}
		outPath := filepath.Join(tmpDir, "mod.ko.xz")
		out, err := h.ReadFile(outPath)
		if err != nil {
			return nil, fmt.Errorf("read xz output %s: %w", outPath, err)
		}
		return out, nil
	default:
		return h.ReadFile(rawKOPath)
	}
}

// xzStreamMagic is the 6-byte XZ stream header magic sequence (\xfd7zXZ\x00).
var xzStreamMagic = []byte{0xfd, '7', 'z', 'X', 'Z', 0x00}

// knownNVIDIAModules lists NVIDIA kernel modules managed or built by geforce-sriov.
var knownNVIDIAModules = []string{
	"nvidia",
	"nvidia-vgpu-vfio",
	"nvidia-modeset",
	"nvidia-drm",
	"nvidia-uvm",
	"nvidia-peermem",
}

// IsKernelCompatibleXZ reports whether data starts with a valid XZ stream header
// whose check type is supported by Linux's in-kernel XZ decompressor (lib/xz):
// None (0x00) or CRC32 (0x01). CRC64 (0x04), SHA-256 (0x0a), non-zero reserved
// flag byte 6, bad magic, and truncated inputs return false.
func IsKernelCompatibleXZ(data []byte) bool {
	if len(data) < 8 {
		return false
	}
	if !bytes.Equal(data[:6], xzStreamMagic) {
		return false
	}
	if data[6] != 0x00 {
		return false
	}
	return data[7] == 0x00 || data[7] == 0x01
}

// IsInstalledModuleXZCompatible verifies that an installed module at path uses
// a kernel-compatible XZ stream header when path ends in ".ko.xz". Non-".ko.xz"
// paths always return (true, nil).
func IsInstalledModuleXZCompatible(h sys.Host, path string) (bool, error) {
	if !strings.HasSuffix(path, ".ko.xz") {
		return true, nil
	}
	if _, isFake := h.(*sys.FakeHost); !isFake {
		f, err := os.Open(path)
		if err != nil {
			return false, err
		}
		defer f.Close()
		var hdr [12]byte
		n, rerr := io.ReadFull(f, hdr[:])
		if rerr != nil && rerr != io.ErrUnexpectedEOF && rerr != io.EOF {
			return false, rerr
		}
		return IsKernelCompatibleXZ(hdr[:n]), nil
	}
	raw, err := h.ReadFile(path)
	if err != nil {
		return false, err
	}
	return IsKernelCompatibleXZ(raw), nil
}

// InstalledXZModulesCompatible verifies that every installed ".ko.xz" module in
// modPaths (or, when modPaths is empty, every installed NVIDIA module for kver)
// passes IsKernelCompatibleXZ. Non-".ko.xz" paths are ignored. It returns
// (true, "") when all checked modules are compatible, or (false, badPath) for
// the first unreadable or incompatible ".ko.xz" module.
func InstalledXZModulesCompatible(h sys.Host, kver string, modPaths []string) (bool, string) {
	paths := modPaths
	if len(paths) == 0 && kver != "" {
		paths = make([]string, 0, len(knownNVIDIAModules))
		for _, mod := range knownNVIDIAModules {
			if p, _ := FindInstalledModule(h, kver, mod); p != "" {
				paths = append(paths, p)
			}
		}
	}
	for _, p := range paths {
		if p == "" || !strings.HasSuffix(p, ".ko.xz") {
			continue
		}
		ok, err := IsInstalledModuleXZCompatible(h, p)
		if err != nil || !ok {
			return false, p
		}
	}
	return true, ""
}
