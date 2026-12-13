package driver

import (
	"bytes"
	"context"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
)

func TestModCodec_RealHostLargeRoundTrip(t *testing.T) {
	const sampleSize = (5 << 20) + 12345 // >5 MiB, well past RealHost's 4 MiB stdout cap
	orig := make([]byte, sampleSize)
	// Deterministic incompressible pseudo-random bytes so BOTH compressed and
	// decompressed streams exceed RealHost's 4 MiB maxCaptureBytes limit.
	var state uint64 = 0x9e3779b97f4a7c15
	for i := range orig {
		state ^= state << 13
		state ^= state >> 7
		state ^= state << 17
		orig[i] = byte(state)
	}

	root := t.TempDir()
	h := sys.NewRealHost(filepath.Join(root, "sys"), root)
	ctx := context.Background()

	rawPath := filepath.Join(root, "nvidia.ko")
	if err := h.WriteFile(rawPath, orig, 0o644); err != nil {
		t.Fatalf("write raw fixture: %v", err)
	}

	formats := []struct {
		ext  string
		tool string
	}{
		{ext: ".ko"},
		{ext: ".ko.gz"},
		{ext: ".ko.xz", tool: "xz"},
		{ext: ".ko.zst", tool: "zstd"},
	}

	for _, tc := range formats {
		t.Run(strings.TrimPrefix(tc.ext, "."), func(t *testing.T) {
			if tc.tool != "" {
				if _, err := exec.LookPath(tc.tool); err != nil {
					t.Skipf("%s not installed on PATH: %v", tc.tool, err)
				}
			}

			encoded, err := CompressModuleForExt(ctx, h, rawPath, tc.ext)
			if err != nil {
				t.Fatalf("CompressModuleForExt(%s): %v", tc.ext, err)
			}
			if len(encoded) <= 4<<20 {
				t.Fatalf("encoded %s buffer unexpectedly small (%d bytes); expected >4 MiB", tc.ext, len(encoded))
			}
			if tc.ext == ".ko.xz" {
				wantHeader := []byte{0xfd, 0x37, 0x7a, 0x58, 0x5a, 0x00, 0x00, 0x01}
				if len(encoded) < 8 || !bytes.Equal(encoded[:8], wantHeader) {
					t.Fatalf(".ko.xz stream header = % x, want % x (CRC32)", encoded[:min(8, len(encoded))], wantHeader)
				}
				if !IsKernelCompatibleXZ(encoded) {
					t.Fatalf("IsKernelCompatibleXZ returned false for real xz-compressed .ko.xz")
				}
			}

			modPath := filepath.Join(root, "installed"+tc.ext)
			if err := h.WriteFile(modPath, encoded, 0o644); err != nil {
				t.Fatalf("write %s: %v", modPath, err)
			}

			decoded, err := ReadDecompressedModule(ctx, h, modPath, tc.ext)
			if err != nil {
				t.Fatalf("ReadDecompressedModule(%s): %v", tc.ext, err)
			}
			if len(decoded) != len(orig) || !bytes.Equal(decoded, orig) {
				t.Fatalf("%s round-trip mismatch: got %d bytes, want %d bytes", tc.ext, len(decoded), len(orig))
			}
		})
	}

	// Ensure no temporary .modcodec-* directories remain after completion.
	for _, base := range []string{
		h.RootPath("var", "lib", "geforce-sriov"),
		h.RootPath("tmp"),
	} {
		entries, err := h.ReadDir(base)
		if err != nil {
			continue
		}
		for _, de := range entries {
			if strings.HasPrefix(de.Name(), ".modcodec-") {
				t.Errorf("leaked temporary codec directory: %s/%s", base, de.Name())
			}
		}
	}
}

func TestFindInstalledModule_KernelDriversVideoAndOrder(t *testing.T) {
	fh := sys.NewFakeHost()
	kver := "7.3.6-200.fc44.x86_64"
	videoPath := "/lib/modules/" + kver + "/kernel/drivers/video/nvidia.ko.xz"
	fh.AddFile(videoPath, "fedora-video-ko-xz")

	gotPath, gotExt := FindInstalledModule(fh, kver, "nvidia")
	if gotPath != videoPath || gotExt != ".ko.xz" {
		t.Fatalf("FindInstalledModule(kernel/drivers/video) = (%q, %q), want (%q, %q)", gotPath, gotExt, videoPath, ".ko.xz")
	}

	// Higher-priority updates/dkms takes precedence over kernel/drivers/video.
	dkmsPath := "/lib/modules/" + kver + "/updates/dkms/nvidia.ko.xz"
	fh.AddFile(dkmsPath, "dkms-ko-xz")
	gotPath, gotExt = FindInstalledModule(fh, kver, "nvidia")
	if gotPath != dkmsPath || gotExt != ".ko.xz" {
		t.Fatalf("FindInstalledModule(dkms priority) = (%q, %q), want (%q, %q)", gotPath, gotExt, dkmsPath, ".ko.xz")
	}
}

func TestIsKernelCompatibleXZ(t *testing.T) {
	tests := []struct {
		name string
		data []byte
		want bool
	}{
		{
			name: "crc32-valid",
			data: []byte{0xfd, '7', 'z', 'X', 'Z', 0x00, 0x00, 0x01, 0x69, 0x22, 0xde, 0x36},
			want: true,
		},
		{
			name: "none-valid",
			data: []byte{0xfd, '7', 'z', 'X', 'Z', 0x00, 0x00, 0x00, 0xff, 0x12, 0xd9, 0x41},
			want: true,
		},
		{
			name: "crc64-rejected",
			data: []byte{0xfd, '7', 'z', 'X', 'Z', 0x00, 0x00, 0x04, 0xe6, 0xd6, 0xb4, 0x46},
			want: false,
		},
		{
			name: "sha256-rejected",
			data: []byte{0xfd, '7', 'z', 'X', 'Z', 0x00, 0x00, 0x0a, 0x00, 0x00, 0x00, 0x00},
			want: false,
		},
		{
			name: "nonzero-flag-byte6-rejected",
			data: []byte{0xfd, '7', 'z', 'X', 'Z', 0x00, 0x01, 0x01, 0x00, 0x00, 0x00, 0x00},
			want: false,
		},
		{
			name: "bad-magic-rejected",
			data: []byte{0x1f, 0x8b, 0x08, 0x00, 0x00, 0x00, 0x00, 0x01},
			want: false,
		},
		{
			name: "short-header-rejected",
			data: []byte{0xfd, '7', 'z', 'X', 'Z', 0x00, 0x00},
			want: false,
		},
		{
			name: "empty-rejected",
			data: nil,
			want: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsKernelCompatibleXZ(tc.data); got != tc.want {
				t.Fatalf("IsKernelCompatibleXZ(% x) = %t, want %t", tc.data, got, tc.want)
			}
		})
	}
}

func TestCompressModuleForExt_XZFlagsFakeHost(t *testing.T) {
	fh := sys.NewFakeHost()
	rawPath := "/tmp/nvidia.ko"
	fh.AddFileBytes(rawPath, []byte("fake-raw-ko"), 0o644)

	var gotName string
	var gotArgs []string
	crc32Data := append([]byte{0xfd, '7', 'z', 'X', 'Z', 0x00, 0x00, 0x01}, []byte("sample")...)
	fh.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
		gotName = name
		gotArgs = append([]string(nil), args...)
		var target string
		for _, a := range args {
			if !strings.HasPrefix(a, "-") {
				target = a
			}
		}
		fh.AddFileBytes(target+".xz", crc32Data, 0o600)
		_ = fh.Remove(target)
		return sys.ExecResult{}, nil
	}

	out, err := CompressModuleForExt(context.Background(), fh, rawPath, ".ko.xz")
	if err != nil {
		t.Fatalf("CompressModuleForExt(.ko.xz): %v", err)
	}
	if gotName != "xz" {
		t.Fatalf("expected xz invocation, got %q", gotName)
	}
	hasCheckCRC32 := false
	hasLZMA2Dict := false
	hasForce := false
	for _, a := range gotArgs {
		switch a {
		case "--check=crc32":
			hasCheckCRC32 = true
		case "--lzma2=dict=1MiB":
			hasLZMA2Dict = true
		case "-f":
			hasForce = true
		}
	}
	if !hasCheckCRC32 || !hasLZMA2Dict || !hasForce {
		t.Fatalf("xz args = %v, want --check=crc32, --lzma2=dict=1MiB, and -f", gotArgs)
	}
	if !IsKernelCompatibleXZ(out) {
		t.Fatalf("expected CRC32 output to pass IsKernelCompatibleXZ")
	}
}

func TestInstalledXZModulesCompatible(t *testing.T) {
	fh := sys.NewFakeHost()
	kver := "7.3.6-200.fc44.x86_64"
	crc32Bytes := []byte{0xfd, '7', 'z', 'X', 'Z', 0x00, 0x00, 0x01, 0xaa, 0xbb}
	crc64Bytes := []byte{0xfd, '7', 'z', 'X', 'Z', 0x00, 0x00, 0x04, 0xaa, 0xbb}

	koPath := "/lib/modules/" + kver + "/updates/dkms/nvidia.ko"
	fh.AddFile(koPath, "plain-ko")
	if ok, err := IsInstalledModuleXZCompatible(fh, koPath); err != nil || !ok {
		t.Fatalf("non-.ko.xz path must return (true, nil), got (%t, %v)", ok, err)
	}

	xzPath := "/lib/modules/" + kver + "/updates/dkms/nvidia.ko.xz"
	vfioPath := "/lib/modules/" + kver + "/updates/dkms/nvidia-vgpu-vfio.ko.xz"
	_ = fh.Remove(koPath)
	fh.AddFileBytes(xzPath, crc32Bytes, 0o644)
	fh.AddFileBytes(vfioPath, crc32Bytes, 0o644)
	if ok, bad := InstalledXZModulesCompatible(fh, kver, nil); !ok || bad != "" {
		t.Fatalf("CRC32 installed modules must pass, got ok=%t bad=%q", ok, bad)
	}

	fh.AddFileBytes(vfioPath, crc64Bytes, 0o644)
	if ok, bad := InstalledXZModulesCompatible(fh, kver, nil); ok || bad != vfioPath {
		t.Fatalf("CRC64 companion module must fail with path %q, got ok=%t bad=%q", vfioPath, ok, bad)
	}
}
