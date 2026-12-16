// SPDX-License-Identifier: MIT

package unraid

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"debug/elf"
	"encoding/binary"
	"encoding/hex"
	"path/filepath"
	"strings"
	"testing"

	"github.com/noon-at-cgn/geforce-sriov/internal/config"
	"github.com/noon-at-cgn/geforce-sriov/internal/driver"
	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
	"github.com/noon-at-cgn/geforce-sriov/internal/vm"
)

// buildSyntheticVerneedELF constructs a minimal valid ELF64 shared object
// containing .dynstr, .gnu.version_r (SHT_GNU_VERNEED), and .dynamic (SHT_DYNAMIC)
// with default DT_NEEDED [libc.so.6, libdl.so.2].
func buildSyntheticVerneedELF(versions []string) []byte {
	return buildSyntheticHookELF(versions, []string{"libc.so.6", "libdl.so.2"})
}

// buildSyntheticHookELF constructs a minimal valid ELF64 shared object with
// customizable SHT_GNU_VERNEED glibc version names and SHT_DYNAMIC DT_NEEDED
// library names. Passing needed == nil omits the .dynamic section entirely.
func buildSyntheticHookELF(versions, needed []string) []byte {
	// Section 0: NULL
	// Section 1: .shstrtab
	// Section 2: .dynstr
	// Section 3: .gnu.version_r (SHT_GNU_VERNEED, Link=2)
	// Section 4 (optional): .dynamic (SHT_DYNAMIC, Link=2)
	shstrtab := []byte("\x00.shstrtab\x00.dynstr\x00.gnu.version_r\x00.dynamic\x00")
	nameShstrtab := uint32(1)
	nameDynstr := uint32(1 + len(".shstrtab") + 1)
	nameVerneed := uint32(int(nameDynstr) + len(".dynstr") + 1)
	nameDynamic := uint32(int(nameVerneed) + len(".gnu.version_r") + 1)

	var dynstr bytes.Buffer
	dynstr.WriteByte(0)
	fileOff := uint32(dynstr.Len())
	dynstr.WriteString("libc.so.6")
	dynstr.WriteByte(0)
	verOffs := make([]uint32, len(versions))
	for i, v := range versions {
		verOffs[i] = uint32(dynstr.Len())
		dynstr.WriteString(v)
		dynstr.WriteByte(0)
	}
	neededOffs := make([]uint32, len(needed))
	for i, lib := range needed {
		neededOffs[i] = uint32(dynstr.Len())
		dynstr.WriteString(lib)
		dynstr.WriteByte(0)
	}

	var verneed bytes.Buffer
	if len(versions) > 0 {
		// Elf64_Verneed (16 bytes)
		_ = binary.Write(&verneed, binary.LittleEndian, uint16(1))             // vn_version
		_ = binary.Write(&verneed, binary.LittleEndian, uint16(len(versions))) // vn_cnt
		_ = binary.Write(&verneed, binary.LittleEndian, fileOff)               // vn_file
		_ = binary.Write(&verneed, binary.LittleEndian, uint32(16))            // vn_aux
		_ = binary.Write(&verneed, binary.LittleEndian, uint32(0))             // vn_next

		for i, voff := range verOffs {
			next := uint32(16)
			if i == len(verOffs)-1 {
				next = 0
			}
			// Elf64_Vernaux (16 bytes)
			_ = binary.Write(&verneed, binary.LittleEndian, uint32(0))   // vna_hash
			_ = binary.Write(&verneed, binary.LittleEndian, uint16(0))   // vna_flags
			_ = binary.Write(&verneed, binary.LittleEndian, uint16(i+2)) // vna_other
			_ = binary.Write(&verneed, binary.LittleEndian, voff)        // vna_name
			_ = binary.Write(&verneed, binary.LittleEndian, next)        // vna_next
		}
	}

	var dynamic bytes.Buffer
	hasDynamic := needed != nil
	if hasDynamic {
		for _, noff := range neededOffs {
			_ = binary.Write(&dynamic, binary.LittleEndian, elf.Dyn64{
				Tag: int64(elf.DT_NEEDED),
				Val: uint64(noff),
			})
		}
		_ = binary.Write(&dynamic, binary.LittleEndian, elf.Dyn64{
			Tag: int64(elf.DT_NULL),
			Val: 0,
		})
	}

	const ehdrSize = 64
	const shdrSize = 64

	offShstrtab := uint64(ehdrSize)
	offDynstr := offShstrtab + uint64(len(shstrtab))
	// Align .gnu.version_r to 8 bytes.
	padVer := (8 - (offDynstr+uint64(dynstr.Len()))%8) % 8
	offVerneed := offDynstr + uint64(dynstr.Len()) + padVer
	padDyn := (8 - (offVerneed+uint64(verneed.Len()))%8) % 8
	offDynamic := offVerneed + uint64(verneed.Len()) + padDyn
	padShdr := (8 - (offDynamic+uint64(dynamic.Len()))%8) % 8
	offShdr := offDynamic + uint64(dynamic.Len()) + padShdr

	shnum := uint16(4)
	if hasDynamic {
		shnum = 5
	}

	var buf bytes.Buffer
	ehdr := elf.Header64{
		Ident: [elf.EI_NIDENT]byte{
			0x7f, 'E', 'L', 'F',
			byte(elf.ELFCLASS64),
			byte(elf.ELFDATA2LSB),
			byte(elf.EV_CURRENT),
		},
		Type:      uint16(elf.ET_DYN),
		Machine:   uint16(elf.EM_X86_64),
		Version:   uint32(elf.EV_CURRENT),
		Shoff:     offShdr,
		Ehsize:    ehdrSize,
		Shentsize: shdrSize,
		Shnum:     shnum,
		Shstrndx:  1,
	}
	_ = binary.Write(&buf, binary.LittleEndian, &ehdr)
	buf.Write(shstrtab)
	buf.Write(dynstr.Bytes())
	buf.Write(make([]byte, padVer))
	buf.Write(verneed.Bytes())
	buf.Write(make([]byte, padDyn))
	buf.Write(dynamic.Bytes())
	buf.Write(make([]byte, padShdr))

	shdrs := []elf.Section64{
		{},
		{
			Name:      nameShstrtab,
			Type:      uint32(elf.SHT_STRTAB),
			Off:       offShstrtab,
			Size:      uint64(len(shstrtab)),
			Addralign: 1,
		},
		{
			Name:      nameDynstr,
			Type:      uint32(elf.SHT_STRTAB),
			Flags:     uint64(elf.SHF_ALLOC),
			Off:       offDynstr,
			Size:      uint64(dynstr.Len()),
			Addralign: 1,
		},
		{
			Name:      nameVerneed,
			Type:      uint32(elf.SHT_GNU_VERNEED),
			Flags:     uint64(elf.SHF_ALLOC),
			Off:       offVerneed,
			Size:      uint64(verneed.Len()),
			Link:      2,
			Info:      1,
			Addralign: 8,
		},
	}
	if hasDynamic {
		shdrs = append(shdrs, elf.Section64{
			Name:      nameDynamic,
			Type:      uint32(elf.SHT_DYNAMIC),
			Flags:     uint64(elf.SHF_ALLOC | elf.SHF_WRITE),
			Off:       offDynamic,
			Size:      uint64(dynamic.Len()),
			Link:      2,
			Entsize:   16,
			Addralign: 8,
		})
	}
	for i := range shdrs {
		_ = binary.Write(&buf, binary.LittleEndian, &shdrs[i])
	}
	return buf.Bytes()
}

// TestA01_HookGlibcCeilingVerification verifies that unraid build enforces the
// Unraid 6.12 glibc <= 2.33 ABI ceiling, rejects GLIBC_PRIVATE, and verifies
// DT_NEEDED: libdl.so.2 on libgeforce_sriov.so via both direct ELF parsing and
// `readelf -V` / `readelf -d` cross-checking.
func TestA01_HookGlibcCeilingVerification(t *testing.T) {
	okELF := buildSyntheticVerneedELF([]string{"GLIBC_2.2.5", "GLIBC_2.17", "GLIBC_2.33"})
	badELF234 := buildSyntheticVerneedELF([]string{"GLIBC_2.2.5", "GLIBC_2.34"})
	badELF238 := buildSyntheticVerneedELF([]string{"GLIBC_2.2.5", "GLIBC_2.38"})
	badELFPrivate := buildSyntheticVerneedELF([]string{"GLIBC_2.2.5", "GLIBC_PRIVATE"})
	badELFNoLibDL := buildSyntheticHookELF([]string{"GLIBC_2.2.5", "GLIBC_2.33"}, []string{"libc.so.6"})
	badELFNoDynamic := buildSyntheticHookELF([]string{"GLIBC_2.2.5", "GLIBC_2.33"}, nil)

	const okReadelfD = " 0x0000000000000001 (NEEDED)             Shared library: [libdl.so.2]\n 0x0000000000000001 (NEEDED)             Shared library: [libc.so.6]\n"
	const missingLibDLReadelfD = " 0x0000000000000001 (NEEDED)             Shared library: [libc.so.6]\n"

	t.Run("ELF SHT_GNU_VERNEED and SHT_DYNAMIC direct parsing", func(t *testing.T) {
		h := newFakeUnraidHost()
		if err := verifyHookGlibcCeiling(context.Background(), h, "/tmp/libgeforce_sriov.so", okELF); err != nil {
			t.Fatalf("expected <= GLIBC_2.33 + DT_NEEDED libdl.so.2 ELF to pass, got: %v", err)
		}
		if err := verifyHookGlibcCeiling(context.Background(), h, "/tmp/libgeforce_sriov.so", badELF234); err == nil || !strings.Contains(err.Error(), "GLIBC_2.34") {
			t.Fatalf("expected GLIBC_2.34 rejection, got: %v", err)
		}
		if err := verifyHookGlibcCeiling(context.Background(), h, "/tmp/libgeforce_sriov.so", badELF238); err == nil || !strings.Contains(err.Error(), "GLIBC_2.38") {
			t.Fatalf("expected GLIBC_2.38 rejection, got: %v", err)
		}
		if err := verifyHookGlibcCeiling(context.Background(), h, "/tmp/libgeforce_sriov.so", badELFPrivate); err == nil || !strings.Contains(err.Error(), "GLIBC_PRIVATE") {
			t.Fatalf("expected GLIBC_PRIVATE rejection, got: %v", err)
		}
		if err := verifyHookGlibcCeiling(context.Background(), h, "/tmp/libgeforce_sriov.so", badELFNoLibDL); err == nil || !strings.Contains(err.Error(), "libdl.so.2") {
			t.Fatalf("expected missing DT_NEEDED libdl.so.2 rejection, got: %v", err)
		}
		if err := verifyHookGlibcCeiling(context.Background(), h, "/tmp/libgeforce_sriov.so", badELFNoDynamic); err == nil || !strings.Contains(err.Error(), "libdl.so.2") {
			t.Fatalf("expected missing .dynamic / libdl.so.2 rejection, got: %v", err)
		}
	})

	t.Run("buildHelperModulesAndHook runs readelf -V and -d and fails on GLIBC_2.34+, GLIBC_PRIVATE, or missing libdl.so.2", func(t *testing.T) {
		setupHookBuildHost := func(soBytes []byte, readelfVOut, readelfDOut string) (*sys.FakeHost, *bool, *bool) {
			h := newFakeUnraidHost()
			h.AddFile("/src/kernel/geforce_sriov.c", "/* stub */\n")
			h.AddFile("/src/kernel/Makefile", "all:\n")
			h.AddFile("/src/hook/Makefile", "all:\n")
			h.AddFile("/src/hook/gs_hook.c", "/* stub */\n")
			h.LookPaths["readelf"] = "/usr/bin/readelf"

			sawReadelfV := false
			sawReadelfD := false
			h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
				switch name {
				case "make":
					// Populate expected build outputs in both kernel and hook scratch dirs.
					h.AddFileBytes("/tmp/gs-mod-build-6.12.24-Unraid/geforce_sriov.ko", []byte("FAKE_KO"), 0o644)
					h.AddFileBytes("/tmp/gs-hook-build-6.12.24-Unraid/hook/libgeforce_sriov.so", soBytes, 0o755)
					return sys.ExecResult{}, nil
				case "readelf":
					if len(args) >= 2 && args[0] == "-V" && strings.HasSuffix(args[1], "libgeforce_sriov.so") {
						sawReadelfV = true
						return sys.ExecResult{Stdout: readelfVOut}, nil
					}
					if len(args) >= 2 && args[0] == "-d" && strings.HasSuffix(args[1], "libgeforce_sriov.so") {
						sawReadelfD = true
						return sys.ExecResult{Stdout: readelfDOut}, nil
					}
				}
				return sys.ExecResult{}, nil
			}
			return h, &sawReadelfV, &sawReadelfD
		}

		// Case 1: Compatible <= GLIBC_2.33 + DT_NEEDED libdl.so.2 passes and invokes both readelf -V and -d.
		hOK, sawV, sawD := setupHookBuildHost(okELF, "0x0010:   Name: GLIBC_2.2.5  Flags: none  Version: 2\n", okReadelfD)
		var out bytes.Buffer
		if err := buildHelperModulesAndHook(context.Background(), hOK, "/src", "6.12.24-Unraid", "/kdir", &out); err != nil {
			t.Fatalf("expected compatible hook build to succeed, got: %v", err)
		}
		if !*sawV || !*sawD {
			t.Fatalf("expected buildHelperModulesAndHook to run readelf -V (%v) and readelf -d (%v)", *sawV, *sawD)
		}
		if _, err := hOK.Stat(DefaultHookPath); err != nil {
			t.Fatalf("expected %s installed after passing ABI check: %v", DefaultHookPath, err)
		}

		// Case 2: ELF has GLIBC_2.34 -> fails BEFORE installing libgeforce_sriov.so.
		hBadELF, _, _ := setupHookBuildHost(badELF234, "0x0010:   Name: GLIBC_2.34  Flags: none  Version: 3\n", okReadelfD)
		if err := buildHelperModulesAndHook(context.Background(), hBadELF, "/src", "6.12.24-Unraid", "/kdir", &out); err == nil || !strings.Contains(err.Error(), "GLIBC_2.34") {
			t.Fatalf("expected buildHelperModulesAndHook to fail on GLIBC_2.34, got: %v", err)
		}
		if _, err := hBadELF.Stat(DefaultHookPath); err == nil {
			t.Fatalf("must not install %s when ABI ceiling check fails", DefaultHookPath)
		}

		// Case 3: readelf -V catches GLIBC_2.34 even if ELF section were stripped/different.
		hBadReadelf, sawBadV, _ := setupHookBuildHost(okELF, "0x0020:   Name: GLIBC_2.34  Flags: none  Version: 4\n", okReadelfD)
		if err := buildHelperModulesAndHook(context.Background(), hBadReadelf, "/src", "6.12.24-Unraid", "/kdir", &out); err == nil || !strings.Contains(err.Error(), "GLIBC_2.34") {
			t.Fatalf("expected readelf -V GLIBC_2.34 to fail build, got: %v", err)
		}
		if !*sawBadV {
			t.Fatalf("expected readelf -V to be called")
		}

		// Case 4: readelf -V catches GLIBC_PRIVATE.
		hPrivate, _, _ := setupHookBuildHost(okELF, "0x0020:   Name: GLIBC_PRIVATE  Flags: none  Version: 5\n", okReadelfD)
		if err := buildHelperModulesAndHook(context.Background(), hPrivate, "/src", "6.12.24-Unraid", "/kdir", &out); err == nil || !strings.Contains(err.Error(), "GLIBC_PRIVATE") {
			t.Fatalf("expected readelf -V GLIBC_PRIVATE to fail build, got: %v", err)
		}
		if _, err := hPrivate.Stat(DefaultHookPath); err == nil {
			t.Fatalf("must not install %s when GLIBC_PRIVATE check fails", DefaultHookPath)
		}

		// Case 5: readelf -d catches missing DT_NEEDED libdl.so.2.
		hNoLibDL, _, sawBadD := setupHookBuildHost(okELF, "0x0010:   Name: GLIBC_2.2.5  Flags: none  Version: 2\n", missingLibDLReadelfD)
		if err := buildHelperModulesAndHook(context.Background(), hNoLibDL, "/src", "6.12.24-Unraid", "/kdir", &out); err == nil || !strings.Contains(err.Error(), "libdl.so.2") {
			t.Fatalf("expected readelf -d missing libdl.so.2 to fail build, got: %v", err)
		}
		if !*sawBadD {
			t.Fatalf("expected readelf -d to be called")
		}
		if _, err := hNoLibDL.Stat(DefaultHookPath); err == nil {
			t.Fatalf("must not install %s when DT_NEEDED libdl.so.2 check fails", DefaultHookPath)
		}
	})
}

// TestA05_UnraidBuildRecordSanitizationAndHostCUDALibs verifies:
//  1. No container-internal (/work/..., /in/...) or excluded (*.run) linux_pkg_path
//     leaks into bundled driver-build / driver-builds/<kver> records.
//  2. stageUnraidHostLibs stages host CUDA libraries into /usr/lib64 (even inside
//     a Debian multiarch container) and Sync/PackBundle/ExtractBundle preserve them.
//  3. ensureDynamicLinkerConf configures ld.so.conf.d when uncovered libcuda.so.1
//     exists in /usr/lib/x86_64-linux-gnu even if /usr/lib64/libnvidia-ml.so.1 exists.
func TestA05_UnraidBuildRecordSanitizationAndHostCUDALibs(t *testing.T) {
	t.Run("sanitizeUnraidBuildRecords and Sync strip container-only linux_pkg_path", func(t *testing.T) {
		h := newFakeUnraidHost()
		kver := h.Kernel
		populateFakeRAMState(h, kver)

		leakyRec := config.BuildRecord{
			Kernel:          kver,
			DriverVersion:   "620.70.04",
			LinuxPkgVersion: "620.73.04",
			LinuxPkgPath:    "/work/extract/NVIDIA-Linux-x86_64-620.73.04-grid.run",
			NVKMSVersion:    "620.70.04",
			NVKMSPath:       "/var/lib/geforce-sriov/nvidia/NVIDIA-kernel-module-source-620.70.04.tar.xz",
		}
		h.AddFileBytes(config.DriverBuildPath, config.FormatBuildRecord(leakyRec), 0o644)
		h.AddFileBytes(config.DriverBuildPathForKernel(kver), config.FormatBuildRecord(leakyRec), 0o644)

		var out bytes.Buffer
		if _, err := Sync(context.Background(), h, SyncOptions{Kernel: kver, Out: &out, ErrOut: &out}); err != nil {
			t.Fatalf("Sync failed: %v", err)
		}

		// Extract synced bundle onto a clean host and verify driver-build records.
		bundleBytes, err := h.ReadFile(BundlePath(kver))
		if err != nil {
			t.Fatalf("read synced bundle: %v", err)
		}
		clean := newFakeUnraidHost()
		if _, err := ExtractBundle(clean, bundleBytes); err != nil {
			t.Fatalf("ExtractBundle: %v", err)
		}

		for _, recPath := range []string{config.DriverBuildPath, config.DriverBuildPathForKernel(kver)} {
			raw, err := clean.ReadFile(recPath)
			if err != nil {
				t.Fatalf("expected %s in extracted bundle: %v", recPath, err)
			}
			if strings.Contains(string(raw), "/work/") || strings.Contains(string(raw), "linux_pkg_path=") || strings.Contains(string(raw), ".run") {
				t.Fatalf("%s leaked unreachable container/run path:\n%s", recPath, string(raw))
			}
			parsed, err := config.ParseBuildRecord(raw)
			if err != nil {
				t.Fatalf("parse %s: %v", recPath, err)
			}
			if parsed.LinuxPkgPath != "" {
				t.Fatalf("%s: LinuxPkgPath = %q, want empty", recPath, parsed.LinuxPkgPath)
			}
			if parsed.LinuxPkgVersion != "620.73.04" {
				t.Fatalf("%s: LinuxPkgVersion = %q, want 620.73.04", recPath, parsed.LinuxPkgVersion)
			}
			if parsed.NVKMSPath != "" {
				t.Fatalf("%s: NVKMSPath = %q, want empty", recPath, parsed.NVKMSPath)
			}
			if parsed.NVKMSVersion != "620.70.04" {
				t.Fatalf("%s: NVKMSVersion = %q, want 620.70.04", recPath, parsed.NVKMSVersion)
			}
		}
	})

	t.Run("stageUnraidHostLibs installs CUDA libs into /usr/lib64 and bundles cleanly", func(t *testing.T) {
		h := newFakeUnraidHost()
		kver := h.Kernel
		populateFakeRAMState(h, kver)

		// Simulate a Debian build container that has /usr/lib/x86_64-linux-gnu and
		// whose real ldconfig -p would report /usr/lib/x86_64-linux-gnu.
		_ = h.MkdirAll("/usr/lib/x86_64-linux-gnu", 0o755)
		guestRun := "/var/lib/geforce-sriov/nvidia/NVIDIA-Linux-x86_64-620.73.04-grid.run"
		h.AddFileBytes(guestRun, []byte("#!/bin/sh\n"), 0o755)

		h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			if name == "ldconfig" && len(args) == 1 && args[0] == "-p" {
				return sys.ExecResult{
					Stdout: "\tlibc.so.6 (libc6,x86-64) => /usr/lib/x86_64-linux-gnu/libc.so.6\n",
				}, nil
			}
			if name == "sh" && len(args) >= 4 && args[0] == guestRun && args[1] == "--extract-only" && args[2] == "--target" {
				target := args[3]
				h.AddFileBytes(filepath.Join(target, "libcuda.so.620.73.04"), []byte("CUDA_ELF"), 0o755)
				h.AddFileBytes(filepath.Join(target, "libnvidia-ptxjitcompiler.so.620.73.04"), []byte("PTX_ELF"), 0o755)
				h.AddFileBytes(filepath.Join(target, "libnvidia-ml.so.620.73.04"), []byte("MUST_NOT_OVERWRITE"), 0o755)
				h.AddFileBytes(filepath.Join(target, "nvidia.icd"), []byte("libnvidia-opencl.so.1\n"), 0o644)
				h.AddFileBytes(filepath.Join(target, "nvidia-persistenced"), []byte("PERSISTENCED"), 0o755)
				return sys.ExecResult{}, nil
			}
			return sys.ExecResult{}, nil
		}

		cfg := config.Default()
		cfg.HostCUDA = true
		var out bytes.Buffer
		if err := stageUnraidHostLibs(context.Background(), h, cfg, guestRun, "620.73.04", &out); err != nil {
			t.Fatalf("stageUnraidHostLibs failed: %v", err)
		}

		// Verify staged into /usr/lib64 (NOT /usr/lib/x86_64-linux-gnu).
		if _, err := h.Stat("/usr/lib64/libcuda.so.620.73.04"); err != nil {
			t.Fatalf("expected /usr/lib64/libcuda.so.620.73.04 staged: %v", err)
		}
		if _, err := h.Lstat("/usr/lib64/libcuda.so.1"); err != nil {
			t.Fatalf("expected /usr/lib64/libcuda.so.1 symlink staged: %v", err)
		}
		if _, err := h.Stat("/usr/lib/x86_64-linux-gnu/libcuda.so.620.73.04"); err == nil {
			t.Fatalf("must not stage Unraid CUDA libs into Debian multiarch dir /usr/lib/x86_64-linux-gnu")
		}

		// Pack and extract bundle onto a clean Unraid host and confirm all CUDA libs survive.
		bundleBytes, _, _, err := PackBundle(h, kver)
		if err != nil {
			t.Fatalf("PackBundle: %v", err)
		}
		clean := newFakeUnraidHost()
		if _, err := ExtractBundle(clean, bundleBytes); err != nil {
			t.Fatalf("ExtractBundle: %v", err)
		}
		for _, wantPath := range []string{
			"/usr/lib64/libcuda.so.620.73.04",
			"/usr/lib64/libcuda.so.1",
			"/usr/lib64/libnvidia-ptxjitcompiler.so.620.73.04",
			"/etc/OpenCL/vendors/nvidia.icd",
			"/usr/bin/nvidia-persistenced",
			"/var/lib/geforce-sriov/nvlibs-manifest",
		} {
			if _, err := clean.Lstat(wantPath); err != nil {
				t.Fatalf("expected %s restored from Unraid bundle: %v", wantPath, err)
			}
		}
	})

	t.Run("ensureDynamicLinkerConf covers multiarch libcuda even when /usr/lib64/libnvidia-ml exists", func(t *testing.T) {
		h := newFakeUnraidHost()
		h.AddFile("/etc/ld.so.conf", "include /etc/ld.so.conf.d/*.conf\n")
		h.AddFileBytes("/usr/lib64/libnvidia-ml.so.1", []byte("ML"), 0o755)
		h.AddFileBytes("/usr/lib/x86_64-linux-gnu/libcuda.so.1", []byte("CUDA"), 0o755)

		ensureDynamicLinkerConf(h)
		conf, err := h.ReadFile(ldSoConfDirPath)
		if err != nil || !strings.Contains(string(conf), "/usr/lib/x86_64-linux-gnu") {
			t.Fatalf("expected %s to include /usr/lib/x86_64-linux-gnu for uncovered libcuda.so.1, got %q (%v)", ldSoConfDirPath, string(conf), err)
		}
	})
}

// TestA07_UnraidLibvirtMountGuardInRCAndEmhttpHooks verifies that neither
// disks_mounted, started, rc.geforce-sriov, nor InstallLibvirtHook/HandleEmhttpStarted
// writes /etc/libvirt/hooks/qemu onto an unmounted rootfs/tmpfs mountpoint.
func TestA07_UnraidLibvirtMountGuardInRCAndEmhttpHooks(t *testing.T) {
	t.Run("generated RC and emhttp scripts guard /etc/libvirt via /proc/mounts and mountpoint", func(t *testing.T) {
		rcScript := RenderRCScript(DefaultBinDir)
		disksMounted := RenderEmhttpDisksMountedHook(DefaultBinDir)
		started := RenderEmhttpStartedHook(DefaultBinDir)

		for name, script := range map[string]string{
			"rc.geforce-sriov":    rcScript,
			"event/disks_mounted": disksMounted,
			"event/started":       started,
		} {
			if !strings.Contains(script, "/proc/mounts") {
				t.Fatalf("%s must check /proc/mounts before installing libvirt hooks:\n%s", name, script)
			}
			if !strings.Contains(script, "mountpoint -q /etc/libvirt") {
				t.Fatalf("%s must include mountpoint -q /etc/libvirt fallback:\n%s", name, script)
			}
			if !strings.Contains(script, `!= "tmpfs"`) || !strings.Contains(script, `!= "rootfs"`) {
				t.Fatalf("%s must reject rootfs/tmpfs unmounted /etc/libvirt:\n%s", name, script)
			}
		}

		if !strings.Contains(disksMounted, "deferring libvirt hook install") {
			t.Fatalf("disks_mounted hook should log clear deferral when /etc/libvirt is not mounted yet:\n%s", disksMounted)
		}

		h := newFakeUnraidHost()
		changed, err := InstallEmhttpStartedHook(h, DefaultBinDir)
		if err != nil || !changed {
			t.Fatalf("InstallEmhttpStartedHook: changed=%v err=%v", changed, err)
		}
		gotDM, err := h.ReadFile(EmhttpDisksMountedHookPath)
		if err != nil || string(gotDM) != disksMounted {
			t.Fatalf("disks_mounted hook mismatch: err=%v", err)
		}
		gotST, err := h.ReadFile(EmhttpStartedHookPath)
		if err != nil || string(gotST) != started {
			t.Fatalf("started hook mismatch: err=%v", err)
		}
	})

	t.Run("HandleEmhttpStarted skips unmounted tmpfs /etc/libvirt and installs once mounted", func(t *testing.T) {
		h := newFakeUnraidHost()
		// /etc/libvirt exists as an empty directory on tmpfs BEFORE rc.libvirt mounts libvirt.img.
		_ = h.MkdirAll("/etc/libvirt", 0o755)
		h.AddFile("/proc/mounts", "rootfs / rootfs rw 0 0\ntmpfs /etc/libvirt tmpfs rw 0 0\n")

		var out bytes.Buffer
		if err := HandleEmhttpStarted(context.Background(), h, DefaultBinDir, &out, &out); err != nil {
			t.Fatalf("HandleEmhttpStarted (unmounted): %v", err)
		}
		if _, err := h.Stat(vm.LibvirtHookMainPath); err == nil {
			t.Fatalf("must NOT write %s onto unmounted/tmpfs /etc/libvirt!", vm.LibvirtHookMainPath)
		}
		if !strings.Contains(out.String(), "not mounted yet") {
			t.Fatalf("expected deferral note in output, got: %q", out.String())
		}

		// Now simulate rc.libvirt mounting libvirt.img (btrfs loop device) onto /etc/libvirt.
		h.AddFile("/proc/mounts", "rootfs / rootfs rw 0 0\n/dev/loop3 /etc/libvirt btrfs rw,noatime 0 0\n")
		out.Reset()
		if err := HandleEmhttpStarted(context.Background(), h, DefaultBinDir, &out, &out); err != nil {
			t.Fatalf("HandleEmhttpStarted (mounted): %v", err)
		}
		hookBytes, err := h.ReadFile(vm.LibvirtHookMainPath)
		if err != nil || !strings.Contains(string(hookBytes), vm.LibvirtHookMarker) {
			t.Fatalf("expected managed libvirt hook installed after libvirt.img mount, got %q (%v)", string(hookBytes), err)
		}
	})
}

type fakeUnraidPatcher struct{}

func (fakeUnraidPatcher) PatchObject(data []byte, _ driver.PatchPlan) (*driver.PatchResult, error) {
	out := append([]byte(nil), data...)
	out = append(out, []byte("-patched")...)
	return &driver.PatchResult{Data: out, PatchsetHash: "deadbeef"}, nil
}

func (fakeUnraidPatcher) PatchGrCaps(data []byte) ([]byte, string, error) {
	sum := sha256.Sum256(data)
	return data, hex.EncodeToString(sum[:]), nil
}

func (fakeUnraidPatcher) CompareText(_, _ []byte, _ []driver.PatchSite) error { return nil }
func (fakeUnraidPatcher) ABICheck(_ string, _ []string, _, _ string) error    { return nil }

func buildSyntheticVGPUBundleZip(t *testing.T, includeLinuxGuest bool) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	add := func(name, content string) {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatalf("zip create %s: %v", name, err)
		}
		if _, err := w.Write([]byte(content)); err != nil {
			t.Fatalf("zip write %s: %v", name, err)
		}
	}
	add("Host_Drivers/NVIDIA-Linux-x86_64-620.70.04-vgpu-kvm.run", "#!/bin/sh\n# fake host run\n")
	add("Guest_Drivers/620.73_grid_win10_win11_server2022_server2025_dch_64bit_international.exe", "MZ-fake-win-guest\n")
	if includeLinuxGuest {
		add("Guest_Drivers/NVIDIA-Linux-x86_64-620.73.04-grid.run", "#!/bin/sh\n# fake linux guest run\n")
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("zip close: %v", err)
	}
	return buf.Bytes()
}

// TestF02_UnraidBuildHostCUDAFlagOverride verifies F-02 / R-5:
// `geforce-sriov unraid build --bundle PATH --host-cuda on|off` parses cleanly,
// rejects invalid values, propagates into Docker `_container-build` args, and
// overrides an existing `/etc/geforce-sriov/config` (`host_cuda=off`) during
// direct build so `nvidia-uvm.ko` + `/usr/lib64/libcuda.so.*` + `nvlibs-manifest`
// are built and packed into the Unraid bundle.
func TestF02_UnraidBuildHostCUDAFlagOverride(t *testing.T) {
	t.Run("rejects invalid --host-cuda value with exitUsage", func(t *testing.T) {
		h := newFakeUnraidHost()
		var out, errOut bytes.Buffer
		rc := RunCommand(context.Background(), h, nil, []string{"build", "--bundle", "/tmp/b.zip", "--host-cuda", "maybe"}, &out, &errOut)
		if rc != exitUsage {
			t.Fatalf("expected exitUsage (%d) for invalid --host-cuda, got %d (stderr=%q)", exitUsage, rc, errOut.String())
		}
		if !strings.Contains(errOut.String(), "--host-cuda must be on or off") {
			t.Fatalf("expected clear validation error, got %q", errOut.String())
		}
	})

	t.Run("docker dry-run propagates --host-cuda on into _container-build even when config has host_cuda=off", func(t *testing.T) {
		h := newFakeUnraidHost()
		h.LookPaths["docker"] = "/usr/bin/docker"
		h.AddFile("/tmp/vgpu.zip", "ZIP")
		h.AddFile(DefaultShareDir+"/kernel/geforce_sriov.c", "/* c */\n")
		h.AddFileBytes("/usr/local/bin/geforce-sriov", []byte("BIN"), 0o755)
		h.AddFile("/usr/src/linux-"+h.Kernel+"/.config", "CONFIG_LOCALVERSION=\"-Unraid\"\n")
		h.AddFile(config.DefaultConfigPath, "bdfs=0000:01:00.0\nhost_cuda=off\n")

		var out, errOut bytes.Buffer
		rc := RunCommand(context.Background(), h, nil, []string{
			"build", "--bundle", "/tmp/vgpu.zip", "--host-cuda", "on", "--dry-run",
		}, &out, &errOut)
		if rc != exitOK {
			t.Fatalf("unraid build --host-cuda on --dry-run rc=%d stderr=%s", rc, errOut.String())
		}
		if !strings.Contains(out.String(), "_container-build") || !strings.Contains(out.String(), "--host-cuda on") {
			t.Fatalf("expected docker _container-build command to include --host-cuda on, got:\n%s", out.String())
		}
	})

	t.Run("direct build with --host-cuda on overrides host_cuda=off config and bundles nvidia-uvm.ko + CUDA libs", func(t *testing.T) {
		h := newFakeUnraidHost()
		kver := h.Kernel
		kdir := "/kdir"
		h.AddFile(kdir+"/Makefile", "VERSION = 6\n")
		h.AddFile(kdir+"/include/config/kernel.release", kver+"\n")
		h.AddFile("/tmp/src/kernel/geforce_sriov.c", "/* stub */\n")
		h.AddFile("/tmp/src/kernel/Makefile", "all:\n")
		h.AddFile("/tmp/src/include/gs_devices.h", "/* hdr */\n")
		// Existing config explicitly has host_cuda=off.
		h.AddFile(config.DefaultConfigPath, "bdfs=0000:01:00.0\nvfs=4\nhost_cuda=off\n")
		h.AddFile("/sys/bus/pci/devices/0000:01:00.0/vendor", "0x10de\n")
		h.AddFile("/sys/bus/pci/devices/0000:01:00.0/device", "0x2684\n")
		h.AddFile("/sys/bus/pci/devices/0000:01:00.0/class", "0x030000\n")
		h.AddFile("/sys/bus/pci/devices/0000:01:00.0/boot_vga", "0\n")

		bundleZip := buildSyntheticVGPUBundleZip(t, true)
		h.AddFileBytes("/tmp/vgpu-620.zip", bundleZip, 0o644)

		const fakeOSInterfaceC = `void NV_API_CALL os_free_mem(void *address)
{
    NvU64 size;

    NV_MEM_TRACKING_RETRIEVE_SIZE(address, size);

    if (size & VMALLOC_ALLOCATION_SIZE_FLAG)
    {
        size &= ~VMALLOC_ALLOCATION_SIZE_FLAG;
        nv_vfree(address, size);
    }
    else
        NV_KFREE(address, size);
}


`
		const fakeVGPUVFIOH = `#include <linux/iommu.h>
#include <linux/mdev.h>
#include <linux/list.h>
#include <linux/pci.h>
#include <linux/sched.h>
#include <linux/eventfd.h>

typedef struct vgpu_dev_s {
#if defined(NV_VGPU_KVM_BUILD)
    struct notifier_block nb;
    struct mdev_device *mdev;
    struct cdev cdev;
#endif
    migration_info_t migration_info;
    NvU8 config_params[VGPU_CONFIG_PARAMS_MAX_LENGTH];
} vgpu_dev_t;
`
		const fakeVGPUVFIOC = `#include <linux/kvm_host.h>
#include <linux/err.h>
#include <linux/dmi.h>
#include "nvstatus.h"
#include "nv-linux.h"
#include "nv-vgpu-vfio-interface.h"

#define VGPU_TYPE_NAME_SIZE 8

static unsigned int g_waitqueue_timeout_ms = DEFAULT_WAITQUEUE_TIMEOUT_MILLISECONDS;

static int waitqueue_timeout_ms_set(const char *val,
                                    const struct kernel_param *kp)
{
    return 0;
}

#if defined(NV_VGPU_KVM_BUILD)
NvBool is_driver_vm;

#define IS_NV_VFIO_DEVICE_STATE_MIGRATION_STOPNCOPY(state)                  \
            ((state == NV_VFIO_DEVICE_STATE_MIGRATION_STOPNCOPY_ACTIVE) ||  \
             (state == NV_VFIO_DEVICE_STATE_MIGRATION_STOPNCOPY_WARM))

ssize_t
vgpu_params_store(struct device *dev, struct device_attribute *attr,
                  const char *buf, size_t count)
{
    ssize_t     ret  = 0;
    vgpu_dev_t *vgpu_dev = NULL;

    if (atomic_read(&vgpu_dev->usage_count) == 0)
        ret = snprintf(vgpu_dev->config_params, count, "%s", buf);
    else
        ret = -EPERM;

    up(&vgpu_dev->ops_lock);
    return ret;
}

int nv_vgpu_vfio_destroy(vgpu_dev_t *vgpu_dev, struct device *dev)
{
    int ret = 0;
    const NvU8 *vgpu_name = NULL;

    if (!vgpu_dev)
        return -ENODEV;

    down(&vgpu_devices.vgpu_dev_list_lock);

    if (atomic_read(&vgpu_dev->usage_count) != 0)
    {
        up(&vgpu_devices.vgpu_dev_list_lock);
        NV_VGPU_DEV_LOG(VGPU_ERR, vgpu_dev, "vGPU destroy failed due to non-zero usage count 0x%x\n", atomic_read(&vgpu_dev->usage_count));
        return -EPERM;
    }

    up(&vgpu_devices.vgpu_dev_list_lock);

    if (nv_wait_for_vgpu_task_exit(vgpu_dev) == NV_FALSE)
    {
        if (vgpu_dev->mdev && dev && !(dev->kobj.state_in_sysfs))
        {
            nv_vgpu_task_kill(vgpu_dev);
            nv_wait_for_vgpu_task_exit(vgpu_dev);
        }
        else
        {
            ret = -EBUSY;
            goto destroy_exit;
        }
    }

    down(&vgpu_devices.vgpu_dev_list_lock);
    down(&vgpu_dev->ops_lock);
    nv_remove_vgpu_chardev(vgpu_dev);
    list_del(&vgpu_dev->next);
    up(&vgpu_devices.vgpu_dev_list_lock);

    if (vgpu_dev->phys_dev && (vgpu_dev->phys_dev->is_unregister == NV_FALSE))
        ret = nv_vgpu_vfio_vgpu_delete(vgpu_dev, vgpu_name, vgpu_dev->vgpu_id);

    up(&vgpu_dev->ops_lock);
    NV_KFREE(vgpu_dev->vconfig, PCI_EXTENDED_CONFIG_SPACE_SIZE);

destroy_exit:
    if (ret)
    {
        NV_VGPU_DEV_LOG(VGPU_ERR, vgpu_dev, "vGPU destroy failed: 0x%x\n", ret);
    }
    else
    {
        NV_VGPU_DEV_LOG(VGPU_INFO, vgpu_dev, "vGPU device destroyed.\n");
    }

    return 0;
}

int nv_vgpu_vfio_create(vgpu_dev_t *vgpu_dev, struct pci_dev *pdev, NvU32 vgpu_type_id)
{

    NV_INIT_MUTEX(&vgpu_dev->ops_lock);
    NV_INIT_MUTEX(&vgpu_dev->dev_lock);
    vgpu_dev->vgpu_type_id = vgpu_type_id;
    vgpu_dev->vgpu_id = vgpu_id;
    vgpu_dev->gpu_pci_id  = gpu_pci_id;

    vgpu_dev->phys_mappings.bar1_vma = NULL;
    vgpu_dev->gpu_instance_id = gpu_instance_id;
    vgpu_dev->placement_id = placement_id;

    INIT_LIST_HEAD(&vgpu_dev->next);
    INIT_LIST_HEAD(&vgpu_dev->file_private_list);
    init_waitqueue_head(&vgpu_dev->wait_queue);
    return 0;
}

static int nv_get_bar2_offset(NvBool is_vf, NvBool is_bar0_64b)
{
    return ((is_vf && is_bar0_64b) ? PCI_BASE_ADDRESS_5 : PCI_BASE_ADDRESS_4);
}

static int nv_get_vgpu_bar_info(vgpu_dev_t *vgpu_dev, struct pci_dev *pdev)
{
    NV_STATUS status = NV_ERR_GENERIC;
    int ret = 0;
    if (ret)
    {
        return ret;
    }

    return 0;
}

static NV_STATUS nv_update_sysfs_info(vgpu_dev_t *vgpu_dev, struct pci_dev *pdev, VGPU_SYSFS_OP update_mode, NvU32 *sysfs_val)
{
    return NV_OK;
}

static ssize_t nv_vgpu_vfio_access(vgpu_dev_t *vgpu_dev, struct pci_dev *pdev, char *buf, size_t count, loff_t pos, NvBool is_write)
{
    unsigned int index;
    NvU64 offset;
    index = DRF_VAL64(_VGPU_VFIO, _PGOFF, _PCI_INDEX, pos);
    offset = DRF_VAL64(_VGPU_VFIO, _PGOFF, _PCI_OFFSET, pos);

    down(&vgpu_dev->ops_lock);

    switch (index)
    {
        default:
            break;
    }
    up(&vgpu_dev->ops_lock);
    return 0;
}

static int nv_vgpu_vfio_open(vgpu_dev_t *vgpu_dev)
{
    int ret = 0;
    NV_STATUS status = NV_OK;

    ret = init_msix_vectors_structures(vgpu_dev);

    status = vgpu_dev->return_status;
    return ret;
}

static void nv_vgpu_vfio_close(vgpu_dev_t *vgpu_dev)
{
    int ret = 0;
    NV_STATUS status = NV_OK;

    vgpu_dev->return_status = -1;
    status = nv_vgpu_dev_post_event(vgpu_dev, NV_VFIO_VGPU_EVENT_VM_SHUTDOWN, NV_FALSE);
    if (status == NV_OK)
    {
        ret = wait_event_interruptible_timeout(vgpu_dev->wait_queue,
                                               (vgpu_dev->return_status >= 0),
                                               msecs_to_jiffies(g_waitqueue_timeout_ms));

        if (ret == 0 && vgpu_dev->return_status == -1)
            vgpu_dev->return_status = NV_ERR_TIMEOUT;
    }
    else
    {
        vgpu_dev->return_status = status;
        NV_VGPU_DEV_LOG(VGPU_ERR, vgpu_dev, "Failed to post VM shutdown event.\n");
    }

    status = vgpu_dev->return_status;

    if (status != NV_OK)
    {
        if (ret == -ERESTARTSYS)
        {
            NV_VGPU_DEV_LOG(VGPU_INFO, vgpu_dev,
                            "ERESTARTSYS received, waiting for %d milliseconds before sending sigkill",
                            VGPU_EXIT_TIMEOUT_MILLISECONDS);
            nv_wait_for_vgpu_task_exit(vgpu_dev);
        }

        nv_vgpu_task_kill(vgpu_dev);
        if (nv_wait_for_vgpu_task_exit(vgpu_dev) == NV_TRUE)
            vgpu_dev->vgpu_task = NULL;
    }
    else
        vgpu_dev->vgpu_task = NULL;

    free_msix_vectors_structures(vgpu_dev);
    memset(&vgpu_dev->intr_info, 0, sizeof(intr_info_t));
    atomic_set(&vgpu_dev->intr_info.ignore_interrupts, 0);

    if (vgpu_dev->migration_info.staging_buffer)
    {
        vgpu_dev->migration_info.staging_buffer = NULL;
    }
}

static int nv_vgpu_vfio_reset(vgpu_dev_t *vgpu_dev)
{
    int ret = 0;
    NV_STATUS status = NV_OK;
    
    status = vgpu_dev->return_status;
reset_exit:
    nv_cleanup_guest_resources(vgpu_dev);

#if defined(NVCPU_AARCH64)
#endif
    ret = do_vf_flr(vgpu_dev);

    if (ret != 0)
    {
        NV_VGPU_DEV_LOG(VGPU_ERR, vgpu_dev, "reset failed. status: %d %s",
                        status, (ret == -ETIMEDOUT) ? "Timeout Occured\n" : "\n");
    }

    return ret;
}
#endif
`
		const fakeVGPUDevicesC = `
NV_STATUS nv_vfio_vgpu_get_attach_device(void *cmd_params, vgpu_dev_t *vgpu_dev)
{
    vgpu_dev_t *vgpu_dev_temp = NULL;
    NV_STATUS ret = NV_ERR_INVALID_STATE;

    down(&vgpu_devices.vgpu_dev_list_lock);
    list_for_each_entry(vgpu_dev_temp, &vgpu_devices.vgpu_dev_list, next)
    {
        if (vgpu_dev_temp->device_state == NV_VGPU_DEV_OPENED)
        {
            ret = NV_OK;
            break;
        }
    }
    up(&vgpu_devices.vgpu_dev_list_lock);
    return ret;
}
`
		const fakeVGPUVFIOPciCoreC = `int nv_vfio_pci_get_device_state(struct vfio_device *core_vdev,
                             enum vfio_device_mig_state *curr_state)
{
    vgpu_dev_t *vgpu_dev = nv_vfio_pci_get_vgpu(core_vdev);
    if (!vgpu_dev)
        return -EINVAL;

    *curr_state = vgpu_dev->migration_info.vfio_device_state;

    return 0;
}
`
		const fakeNVC = "\n" +
			"static irqreturn_t   nvidia_isr_common_bh   (void *);\n" +
			"static void          nvidia_isr_bh_unlocked (void *);\n" +
			"static int           nvidia_ctl_open        (struct inode *, struct file *);\n" +
			"static int           nvidia_ctl_close       (struct inode *, struct file *);\n\n" +
			"static void __exit nvidia_exit_module(void)\n{\n\n    nv_drivers_exit();\n\n    nv_module_exit(sp);\n\n    nv_caps_imex_exit();\n}\n\n" +
			"int\nnvidia_ioctl(\n    struct inode *inode,\n    struct file *file,\n    unsigned int cmd,\n    unsigned long i_arg)\n{\n        goto done;\n    }\n\n" +
			"    switch (arg_cmd)\n    {\n        case NV_ESC_QUERY_DEVICE_INTR:\n        case NV_ESC_CHECK_VERSION_STR:\n        {\n            NV_CTL_DEVICE_ONLY(nv);\n\n" +
			"            rmStatus = rm_perform_version_check(sp, arg_copy, arg_size);\n            status = ((rmStatus == NV_OK) ? 0 : -EINVAL);\n            break;\n        }\n" +
			"        default:\n            rmStatus = rm_ioctl(sp, nv, &nvlfp->nvfp, arg_cmd, arg_copy, arg_size);\n            status = ((rmStatus == NV_OK) ? 0 : -EINVAL);\n            break;\n    }\n\n    return ret;\n}\n\n" +
			"static irqreturn_t\nnvidia_isr_common_bh(\n    void *data\n)\n{\n    else\n    {\n        rm_isr_bh(sp, nv);\n    }\n\n    return IRQ_HANDLED;\n}\n\n" +
			"static void\nnvidia_isr_bh_unlocked(\n    void * args\n)\n{\n    status = os_acquire_mutex(nvl->isr_bh_unlocked_mutex);\n    if (status != NV_OK)\n    {\n        nv_printf(NV_DBG_ERRORS, \"NVRM: %s: Unable to take bottom_half mutex!\\n\",\n                  __FUNCTION__);\n        WARN_ON(1);\n    }\n\n    sp = nvl->sp[NV_DEV_STACK_ISR_BH_UNLOCKED];\n    os_release_mutex(nvl->isr_bh_unlocked_mutex);\n}\n\n" +
			"static void nvidia_rc_timer_callback(void)\n{\n\n    if (rm_run_rc_callback(sp, nv) == NV_OK)\n    {\n        // set another timeout 1 sec in the future:\n        mod_timer(&nvl->rc_timer.kernel_timer, jiffies + HZ);\n    }\n}\n\n" +
			"static NV_STATUS\nnv_pm_helper(void)\n{\n    NV_STATUS status = NV_OK;\n    return status;\n}\n\n" +
			"static NV_STATUS\nnvidia_suspend(\n    struct device *dev,\n    nv_pm_action_t pm_action,\n    NvBool is_procfs_suspend\n)\n{\n    NV_STATUS status = NV_OK;\n    struct pci_dev *pci_dev = NULL;\n    nv_linux_state_t *nvl = NULL;\n    nv_state_t *nv = NULL;\n    if (nv->is_pm_unsupported)\n    {\n        status = NV_ERR_NOT_SUPPORTED;\n        goto done;\n    }\n\ndone:\n    return status;\n}\n\n" +
			"static NV_STATUS\nnvidia_resume(\n    struct device *dev,\n    nv_pm_action_t pm_action\n)\n{\n    return NV_OK;\n}\n\n" +
			"static NV_STATUS\nnv_suspend_devices(\n    nv_pm_action_t pm_action,\n    nv_pm_action_depth_t pm_action_depth\n)\n{\n    nvidia_modeset_suspend(0);\n\n    if (pm_action_depth == NV_PM_ACTION_DEPTH_MODESET)\n    {\n        return NV_OK;\n    }\n    return NV_OK;\n}\n\n" +
			"int nv_pmops_suspend(\n    struct device *dev\n)\n{\n    NV_STATUS status;\n\n    status = nvidia_suspend(dev, NV_PM_ACTION_STANDBY, NV_FALSE);\n\n    if (status != NV_OK)\n        nvidia_resume(dev, NV_PM_ACTION_RESUME);\n    return (status == NV_OK) ? 0 : -EIO;\n}\n\n" +
			"int nv_pmops_freeze(\n    struct device *dev\n)\n{\n    NV_STATUS status;\n\n    status = nvidia_suspend(dev, NV_PM_ACTION_HIBERNATE, NV_FALSE);\n\n    if (status != NV_OK)\n        nvidia_resume(dev, NV_PM_ACTION_RESUME);\n    return (status == NV_OK) ? 0 : -EIO;\n}\n\n" +
			"int nv_pmops_runtime_suspend(\n    struct device *dev\n)\n{\n    int err = 0;\n\n    err = nvidia_transition_dynamic_power(dev, NV_TRUE);\n    if (err)\n    {\n        return err;\n    }\n    return err;\n}\n\n" +
			"int nv_pmops_runtime_resume(\n    struct device *dev\n)\n{\n    int err = 0;\n    return err;\n}\n"
		const fakeNVPciC = "static void\nnv_pci_shutdown(struct pci_dev *pci_dev)\n{\n    nv_linux_state_t *nvl = pci_get_drvdata(pci_dev);\n    if (!nvl || (nvl->pci_dev != pci_dev))\n        return;\n}\n"

		h.ExecEnvHandler = func(_ []string, dir, name string, args []string) (sys.ExecResult, error) {
			switch name {
			case "sh":
				if len(args) >= 4 && args[1] == "--extract-only" && args[2] == "--target" {
					target := args[3]
					if strings.Contains(args[0], "vgpu-kvm.run") {
						h.AddFile(filepath.Join(target, "kernel", "Makefile"), "modules:\n")
						h.AddFile(filepath.Join(target, "kernel", "Kbuild"), "obj-m := nvidia.o\n")
						h.AddFile(filepath.Join(target, "kernel", "nvidia", "nv-kernel.o_binary"), "stock-nv-kernel")
						h.AddFile(filepath.Join(target, "kernel", "nvidia", "nv.c"), fakeNVC)
						h.AddFile(filepath.Join(target, "kernel", "nvidia", "nv-pci.c"), fakeNVPciC)
						h.AddFile(filepath.Join(target, "kernel", "nvidia", "os-interface.c"), fakeOSInterfaceC)
						h.AddFile(filepath.Join(target, "kernel", "nvidia-vgpu-vfio", "nvidia-vgpu-vfio.h"), fakeVGPUVFIOH)
						h.AddFile(filepath.Join(target, "kernel", "nvidia-vgpu-vfio", "nvidia-vgpu-vfio.c"), fakeVGPUVFIOC)
						h.AddFile(filepath.Join(target, "kernel", "nvidia-vgpu-vfio", "vgpu-vfio-pci-core.c"), fakeVGPUVFIOPciCoreC)
						h.AddFile(filepath.Join(target, "kernel", "nvidia-vgpu-vfio", "vgpu-devices.c"), fakeVGPUDevicesC)
						h.AddFileBytes(filepath.Join(target, "libnvidia-vgpu.so.620.70.04"), []byte("STOCK-PLUGIN"), 0o755)
						h.AddFileBytes("/usr/lib64/libnvidia-vgpu.so.620.70.04", []byte("STOCK-PLUGIN"), 0o755)
						h.AddFileBytes(filepath.Join(target, "libnvidia-ml.so.620.70.04"), []byte("STOCK-ML"), 0o755)
						h.AddFileBytes(filepath.Join(target, "nvidia-vgpud"), []byte("VGPUD"), 0o755)
						h.AddFileBytes(filepath.Join(target, "nvidia-vgpu-mgr"), []byte("MGR"), 0o755)
						h.AddFileBytes(filepath.Join(target, "nvidia-smi"), []byte("SMI"), 0o755)
						h.AddFileBytes(filepath.Join(target, "vgpuConfig.xml"), []byte("<vgpuconfig/>"), 0o644)
						return sys.ExecResult{}, nil
					}
					if strings.Contains(args[0], "-grid.run") {
						h.AddFile(filepath.Join(target, "kernel", "nvidia-uvm", "uvm.c"), "/* uvm */\n")
						h.AddFile(filepath.Join(target, "kernel", "nvidia-uvm", "nvidia-uvm.Kbuild"), "obj-m += nvidia-uvm.o\n")
						h.AddFileBytes(filepath.Join(target, "libcuda.so.620.73.04"), []byte("CUDA_ELF"), 0o755)
						h.AddFileBytes(filepath.Join(target, "libnvidia-ptxjitcompiler.so.620.73.04"), []byte("PTX_ELF"), 0o755)
						h.AddFileBytes(filepath.Join(target, "nvidia.icd"), []byte("libnvidia-opencl.so.1\n"), 0o644)
						return sys.ExecResult{}, nil
					}
				}
			case "make":
				if strings.Contains(dir, "gs-mod-build-") {
					h.AddFileBytes(filepath.Join(dir, "geforce_sriov.ko"), []byte("HELPER_KO"), 0o644)
					return sys.ExecResult{}, nil
				}
				h.AddFileBytes(filepath.Join(dir, "nvidia.ko"), []byte("PATCHED_NVIDIA_KO"), 0o644)
				h.AddFileBytes(filepath.Join(dir, "nvidia-vgpu-vfio.ko"), []byte("PATCHED_VFIO_KO"), 0o644)
				if _, err := h.Stat(filepath.Join(dir, "nvidia-uvm", "uvm.c")); err == nil {
					h.AddFileBytes(filepath.Join(dir, "nvidia-uvm.ko"), []byte("BUILT_UVM_KO"), 0o644)
				}
				return sys.ExecResult{}, nil
			case "modinfo":
				return sys.ExecResult{Stdout: "NVIDIA\n"}, nil
			}
			return sys.ExecResult{}, nil
		}

		var out, errOut bytes.Buffer
		rc := RunCommand(context.Background(), h, fakeUnraidPatcher{}, []string{
			"build",
			"--bundle", "/tmp/vgpu-620.zip",
			"--kdir", kdir,
			"--src", "/tmp/src",
			"--work-dir", "/tmp/work-out",
			"--host-cuda", "on",
			"--no-sync",
		}, &out, &errOut)
		if rc != exitOK {
			t.Fatalf("unraid build --host-cuda on failed rc=%d\nstdout:\n%s\nstderr:\n%s", rc, out.String(), errOut.String())
		}

		bundleBytes, err := h.ReadFile("/tmp/work-out/bundle-" + kver + ".tar.gz")
		if err != nil {
			t.Fatalf("expected built bundle archive: %v", err)
		}
		clean := newFakeUnraidHost()
		if _, err := ExtractBundle(clean, bundleBytes); err != nil {
			t.Fatalf("ExtractBundle: %v", err)
		}

		// Verify nvidia-uvm.ko AND host CUDA userspace libs + manifest are all present in the bundle!
		for _, want := range []string{
			"/lib/modules/" + kver + "/updates/dkms/nvidia-uvm.ko",
			"/usr/lib64/libcuda.so.620.73.04",
			"/usr/lib64/libcuda.so.1",
			"/usr/lib64/libnvidia-ptxjitcompiler.so.620.73.04",
			"/var/lib/geforce-sriov/nvlibs-manifest",
		} {
			if _, err := clean.Lstat(want); err != nil {
				t.Fatalf("expected %s bundled when --host-cuda on overrides host_cuda=off config: %v", want, err)
			}
		}
	})
}
