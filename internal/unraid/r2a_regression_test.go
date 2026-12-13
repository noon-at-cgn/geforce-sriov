// SPDX-License-Identifier: MIT

package unraid

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/binary"
	"errors"
	"io/fs"
	"path/filepath"
	"strings"
	"testing"

	"github.com/noon-at-cgn/geforce-sriov/internal/booter"
	"github.com/noon-at-cgn/geforce-sriov/internal/config"
	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
)

// P0-3 regression: EVERY path category produced by collectBundlePaths — including
// /usr/sbin/nvidia-*, /usr/bin/*, /usr/lib64/*, /usr/lib/*, /usr/lib32/*,
// /usr/local/*, /usr/share/*, /lib/modules/*, /lib/firmware/geforce-sriov/*,
// /etc/vulkan/*, /etc/OpenCL/vendors/*, /etc/ld.so.conf.d/*, /etc/geforce-sriov/*,
// /etc/modprobe.d/*, /etc/rc.d/*, /var/lib/geforce-sriov/* — must round-trip cleanly
// through PackBundle -> ExtractBundle with zero allowlist drift.
func TestR2A_P0_3_AllCollectBundlePathsRoundTripThroughExtractBundle(t *testing.T) {
	const kver = "6.12.24-Unraid"
	src := sys.NewFakeHost()
	src.AddFile("/lib/modules/"+kver+"/updates/dkms/nvidia.ko", "ko-nv")
	src.AddFile("/lib/modules/"+kver+"/updates/dkms/geforce_sriov.ko", "ko-gs")
	src.AddFile(DefaultHookPath, "hook-so")
	src.AddFile(filepath.Join(booter.FirmwareDir, "ad104.bin"), "booter-fw")
	src.AddFile("/usr/sbin/nvidia-vgpud", "vgpud-bin")
	src.AddFile("/usr/sbin/nvidia-vgpu-mgr", "vgpubin-mgr")
	src.AddFile("/usr/bin/nvidia-smi", "smi-bin")
	src.AddFile(config.DefaultSRIOVTool, "sriov-manage")
	src.AddFile("/usr/share/nvidia/vgpu/vgpuConfig.xml", "<vgpu/>")
	src.AddFile("/usr/share/nvidia/nvidia-application-profiles-580.159.01-rc", "{}")
	src.AddFile("/usr/share/glvnd/egl_vendor.d/10_nvidia.json", "{}")
	src.AddFile("/usr/share/egl/egl_external_platform.d/10_nvidia_wayland.json", "{}")
	src.AddFile("/usr/share/X11/xorg.conf.d/10-nvidia.conf", "Section")
	src.AddFile("/usr/lib64/libnvidia-vgpu.so.580.159.01", "vgpu-so")
	src.AddFile("/usr/lib/x86_64-linux-gnu/libcuda.so.580.159.01", "cuda-64")
	src.AddFile("/usr/lib32/libcuda.so.580.159.01", "cuda-32")
	src.AddFile("/etc/vulkan/icd.d/nvidia_icd.json", "{}")
	src.AddFile("/etc/OpenCL/vendors/nvidia.icd", "libnvidia-opencl.so.1")
	src.AddFile("/etc/ld.so.conf.d/geforce-sriov.conf", "/usr/lib/x86_64-linux-gnu\n")
	src.AddFile("/etc/geforce-sriov/config", "bdfs=0000:03:00.0\n")
	src.AddFile("/etc/modprobe.d/geforce-sriov.conf", "options nvidia NVreg_EnableGpuFirmware=0\n")
	src.AddFile("/etc/rc.d/rc.geforce-sriov", "#!/bin/sh\n")
	src.AddFile(config.DriverBuildPath, "kernel="+kver+"\n")
	src.AddFile("/var/lib/geforce-sriov/nvlibs-manifest",
		"f 1111 /usr/lib/x86_64-linux-gnu/libcuda.so.580.159.01\n"+
			"f 2222 /usr/lib32/libcuda.so.580.159.01\n"+
			"f 3333 /usr/share/glvnd/egl_vendor.d/10_nvidia.json\n"+
			"f 4444 /usr/share/egl/egl_external_platform.d/10_nvidia_wayland.json\n"+
			"f 5555 /usr/share/X11/xorg.conf.d/10-nvidia.conf\n"+
			"f 6666 /etc/vulkan/icd.d/nvidia_icd.json\n"+
			"f 7777 /etc/OpenCL/vendors/nvidia.icd\n")
	src.AddFile(config.InstalledFilesPath,
		"1111 /etc/ld.so.conf.d/geforce-sriov.conf\n"+
			"2222 /etc/geforce-sriov/config\n"+
			"3333 /etc/modprobe.d/geforce-sriov.conf\n"+
			"4444 /etc/rc.d/rc.geforce-sriov\n")

	paths := collectBundlePaths(src, kver)
	if len(paths) < 18 {
		t.Fatalf("expected all path categories collected, got %d: %v", len(paths), paths)
	}
	bundleBytes, _, packed, err := PackBundle(src, kver)
	if err != nil {
		t.Fatalf("PackBundle failed: %v", err)
	}

	dst := sys.NewFakeHost()
	extracted, err := ExtractBundle(dst, bundleBytes)
	if err != nil {
		t.Fatalf("ExtractBundle rejected collected bundle path: %v", err)
	}
	if extracted != packed {
		t.Fatalf("extracted=%d != packed=%d", extracted, packed)
	}
	for _, mustExist := range []string{
		"/usr/sbin/nvidia-vgpud",
		"/usr/sbin/nvidia-vgpu-mgr",
		"/usr/lib32/libcuda.so.580.159.01",
		"/etc/ld.so.conf.d/geforce-sriov.conf",
		"/etc/vulkan/icd.d/nvidia_icd.json",
		"/etc/OpenCL/vendors/nvidia.icd",
	} {
		if _, err := dst.Stat(mustExist); err != nil {
			t.Errorf("expected %s extracted, stat err=%v", mustExist, err)
		}
	}
}

// P2-2 regression: SynthesizeModuleSymversWithModules fills 0x00000000 CRCs on
// vmlinux rows when host .ko __versions extracted real vmlinux symbol CRCs.
func TestR2A_P2_2_SynthesizeModuleSymversFillsVmlinuxCRCsFromVersions(t *testing.T) {
	fh := sys.NewFakeHost()
	koBytes := buildMinimalELFWithVersions(t, map[string]uint32{
		"module_layout": 0xfeedface,
		"__kmalloc":     0xcafebabe,
	})
	fh.AddFileBytes("/in/host-modules/kernel/drivers/misc/sample.ko", koBytes, 0o644)

	// System.map has vmlinux ksymtab entries WITHOUT __crc_* absolute symbols.
	sysMap := "ffffffff81000000 R __start___ksymtab\n" +
		"ffffffff81000010 R __ksymtab_module_layout\n" +
		"ffffffff81000020 R __ksymtab___kmalloc\n" +
		"ffffffff81000030 R __stop___ksymtab\n"

	var logBuf bytes.Buffer
	symvers, cnt := SynthesizeModuleSymversWithModules(
		context.Background(), fh, sysMap, "", "CONFIG_MODVERSIONS=y\n", "/in/host-modules", &logBuf,
	)
	if cnt != 2 {
		t.Fatalf("expected 2 symbols, got %d:\n%s", cnt, symvers)
	}
	if !strings.Contains(symvers, "0xfeedface\tmodule_layout\tvmlinux\tEXPORT_SYMBOL\t\n") {
		t.Fatalf("expected vmlinux module_layout CRC 0xfeedface filled from __versions, got:\n%s", symvers)
	}
	if !strings.Contains(symvers, "0xcafebabe\t__kmalloc\tvmlinux\tEXPORT_SYMBOL\t\n") {
		t.Fatalf("expected vmlinux __kmalloc CRC 0xcafebabe filled from __versions, got:\n%s", symvers)
	}
}

// P2-3 regression: buildInDocker must propagate AtomicWriteFile errors for
// cards.json BEFORE invoking `docker run -v <cards.json>:/in/cards.json:ro`.
type failCardsWriteHost struct {
	*sys.FakeHost
	failSuffix string
}

func (f *failCardsWriteHost) AtomicWriteFile(p string, data []byte, perm fs.FileMode) error {
	if strings.HasSuffix(p, f.failSuffix) {
		return errors.New("simulated ENOSPC writing cards.json")
	}
	return f.FakeHost.AtomicWriteFile(p, data, perm)
}

func TestR2A_P2_3_BuildInDockerPropagatesCardsJSONWriteError(t *testing.T) {
	base := sys.NewFakeHost()
	base.Kernel = "6.12.24-Unraid"
	base.LookPaths["docker"] = "/usr/bin/docker"
	base.AddFile("/usr/local/bin/geforce-sriov", "bin")
	base.AddFile("/proc/config.gz", "fake-gz")
	base.AddFile("/tmp/grid.zip", "fake-zip")
	base.AddFile("/tmp/gs-src/kernel/geforce_sriov.c", "/* helper */\n")
	base.AddFile("/tmp/gs-src/kernel-plm/main.c", "/* plm */\n")
	// Add one NVIDIA PCI GPU so scannedHostCards is non-empty and hasCardsJSON is true.
	base.AddFile("/sys/bus/pci/devices/0000:03:00.0/vendor", "0x10de\n")
	base.AddFile("/sys/bus/pci/devices/0000:03:00.0/device", "0x2786\n")
	base.AddFile("/sys/bus/pci/devices/0000:03:00.0/class", "0x030000\n")

	dockerRunCalled := false
	base.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
		if name == "docker" && len(args) > 0 && args[0] == "info" {
			return sys.ExecResult{ExitCode: 0}, nil
		}
		if name == "docker" && len(args) > 0 && args[0] == "run" {
			dockerRunCalled = true
		}
		return sys.ExecResult{ExitCode: 0}, nil
	}

	h := &failCardsWriteHost{FakeHost: base, failSuffix: "cards.json"}
	var out bytes.Buffer
	_, err := Build(context.Background(), h, nil, BuildOptions{
		BundlePath: "/tmp/grid.zip",
		SrcDir:     "/tmp/gs-src",
		WorkDir:    "/tmp/work-r2a",
		Out:        &out,
		ErrOut:     &out,
	})
	if err == nil || !strings.Contains(err.Error(), "cards.json") {
		t.Fatalf("expected cards.json write error propagated from buildInDocker, got: %v", err)
	}
	if dockerRunCalled {
		t.Fatalf("docker run was invoked despite cards.json write failure")
	}
}

// P3-2 regression: verifyNoEscapingSymlinkAncestors allows standard depth-2 OS
// symlinks (/usr/lib64 -> lib, /usr/sbin -> bin) inside root while still
// blocking escaping or archive-created symlinks.
func TestR2A_P3_2_ExtractBundleAllowsDepth2OSSymlinksAndBlocksEscapes(t *testing.T) {
	makeTar := func(name, body string) []byte {
		var buf bytes.Buffer
		gz := gzip.NewWriter(&buf)
		tw := tar.NewWriter(gz)
		_ = tw.WriteHeader(&tar.Header{
			Name:     name,
			Mode:     0o755,
			Size:     int64(len(body)),
			Typeflag: tar.TypeReg,
		})
		_, _ = tw.Write([]byte(body))
		_ = tw.Close()
		_ = gz.Close()
		return buf.Bytes()
	}

	t.Run("allows_usr_lib64_to_lib_and_usr_sbin_to_bin", func(t *testing.T) {
		h := sys.NewFakeHost()
		_ = h.MkdirAll("/usr/lib", 0o755)
		_ = h.MkdirAll("/usr/bin", 0o755)
		h.AddSymlink("/usr/lib64", "lib")
		h.AddSymlink("/usr/sbin", "bin")

		if _, err := ExtractBundle(h, makeTar("usr/lib64/libnvidia-vgpu.so.1", "so")); err != nil {
			t.Fatalf("expected /usr/lib64 -> lib allowed, got: %v", err)
		}
		if _, err := ExtractBundle(h, makeTar("usr/sbin/nvidia-vgpud", "bin")); err != nil {
			t.Fatalf("expected /usr/sbin -> bin allowed, got: %v", err)
		}
	})

	t.Run("blocks_escaping_usr_lib64_symlink", func(t *testing.T) {
		h := sys.NewFakeHost()
		_ = h.MkdirAll("/usr", 0o755)
		h.AddSymlink("/usr/lib64", "../../etc")

		if _, err := ExtractBundle(h, makeTar("usr/lib64/libnvidia-vgpu.so.1", "so")); err == nil {
			t.Fatalf("expected escaping /usr/lib64 -> ../../etc symlink to be blocked")
		}
	})

	t.Run("blocks_unexpected_usr_sbin_target", func(t *testing.T) {
		h := sys.NewFakeHost()
		_ = h.MkdirAll("/usr", 0o755)
		h.AddSymlink("/usr/sbin", "/etc")

		if _, err := ExtractBundle(h, makeTar("usr/sbin/nvidia-vgpud", "bin")); err == nil {
			t.Fatalf("expected /usr/sbin -> /etc symlink to be blocked")
		}
	})
}

func buildMinimalELFWithVersions(t *testing.T, versions map[string]uint32) []byte {
	t.Helper()
	// Build minimal 64-bit little-endian ELF relocatable object with .shstrtab and __versions.
	shstrtab := []byte("\x00.shstrtab\x00__versions\x00")
	var verBuf bytes.Buffer
	for name, crc := range versions {
		var entry [64]byte
		binary.LittleEndian.PutUint64(entry[0:8], uint64(crc))
		copy(entry[8:64], name)
		verBuf.Write(entry[:])
	}
	verBytes := verBuf.Bytes()

	const ehdrSize = 64
	const shdrSize = 64
	shstrOff := uint64(ehdrSize)
	verOff := (shstrOff + uint64(len(shstrtab)) + 7) &^ 7
	shoff := (verOff + uint64(len(verBytes)) + 7) &^ 7

	totalSize := shoff + 3*shdrSize
	buf := make([]byte, totalSize)

	// ELF64 header
	copy(buf[0:4], "\x7fELF")
	buf[4] = 2                                       // ELFCLASS64
	buf[5] = 1                                       // ELFDATA2LSB
	buf[6] = 1                                       // EV_CURRENT
	binary.LittleEndian.PutUint16(buf[16:18], 1)     // ET_REL
	binary.LittleEndian.PutUint16(buf[18:20], 62)    // EM_X86_64
	binary.LittleEndian.PutUint32(buf[20:24], 1)     // EV_CURRENT
	binary.LittleEndian.PutUint64(buf[40:48], shoff) // e_shoff
	binary.LittleEndian.PutUint16(buf[52:54], ehdrSize)
	binary.LittleEndian.PutUint16(buf[58:60], shdrSize)
	binary.LittleEndian.PutUint16(buf[60:62], 3) // e_shnum
	binary.LittleEndian.PutUint16(buf[62:64], 1) // e_shstrndx = 1

	copy(buf[shstrOff:], shstrtab)
	copy(buf[verOff:], verBytes)

	writeShdr := func(idx int, nameOff, typ uint32, off, size uint64) {
		base := shoff + uint64(idx)*shdrSize
		binary.LittleEndian.PutUint32(buf[base+0:base+4], nameOff)
		binary.LittleEndian.PutUint32(buf[base+4:base+8], typ)
		binary.LittleEndian.PutUint64(buf[base+24:base+32], off)
		binary.LittleEndian.PutUint64(buf[base+32:base+40], size)
	}
	writeShdr(1, 1, 3, shstrOff, uint64(len(shstrtab))) // SHT_STRTAB (.shstrtab)
	writeShdr(2, 11, 1, verOff, uint64(len(verBytes)))  // SHT_PROGBITS (__versions)
	return buf
}
