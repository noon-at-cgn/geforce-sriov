package driver

import (
	"bytes"
	"context"
	"debug/elf"
	"encoding/binary"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/noon-at-cgn/geforce-sriov/internal/booter"
	"github.com/noon-at-cgn/geforce-sriov/internal/config"
	"github.com/noon-at-cgn/geforce-sriov/internal/devices"
	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
)

// makeTestELFWithFuncs builds a valid ELF64 relocatable object containing
// .text, .symtab (STT_FUNC entries), .strtab, optional .rela.text entries,
// and .shstrtab. Used to test post-link symbol-scoped verification (A-06).
type testFuncSpec struct {
	name string
	off  uint64
	size uint64
}

type testRelaSpec struct {
	off   uint64
	rType elf.R_X86_64
}

func makeTestELFWithFuncs(t *testing.T, text []byte, funcs []testFuncSpec, relas []testRelaSpec) []byte {
	t.Helper()

	var strtab bytes.Buffer
	strtab.WriteByte(0)
	symNameOffs := make([]uint32, len(funcs))
	for i, fn := range funcs {
		symNameOffs[i] = uint32(strtab.Len())
		strtab.WriteString(fn.name)
		strtab.WriteByte(0)
	}

	const symSize = 24
	symtab := make([]byte, (1+len(funcs))*symSize) // index 0 = STN_UNDEF
	le := binary.LittleEndian
	for i, fn := range funcs {
		base := (i + 1) * symSize
		le.PutUint32(symtab[base+0:base+4], symNameOffs[i])
		symtab[base+4] = elf.ST_INFO(elf.STB_GLOBAL, elf.STT_FUNC)
		symtab[base+5] = 0
		le.PutUint16(symtab[base+6:base+8], 1) // section 1 = .text
		le.PutUint64(symtab[base+8:base+16], fn.off)
		le.PutUint64(symtab[base+16:base+24], fn.size)
	}

	const relaSize = 24
	relaBytes := make([]byte, len(relas)*relaSize)
	for i, r := range relas {
		base := i * relaSize
		le.PutUint64(relaBytes[base+0:base+8], r.off)
		le.PutUint64(relaBytes[base+8:base+16], elf.R_INFO(0, uint32(r.rType)))
		le.PutUint64(relaBytes[base+16:base+24], 0)
	}

	var shstr bytes.Buffer
	shstr.WriteByte(0)
	nameText := uint32(shstr.Len())
	shstr.WriteString(".text\x00")
	nameSymtab := uint32(shstr.Len())
	shstr.WriteString(".symtab\x00")
	nameStrtab := uint32(shstr.Len())
	shstr.WriteString(".strtab\x00")
	nameRela := uint32(shstr.Len())
	shstr.WriteString(".rela.text\x00")
	nameShstr := uint32(shstr.Len())
	shstr.WriteString(".shstrtab\x00")

	const ehdrSize = 64
	const shdrSize = 64
	const numShdrs = 6 // NULL, .text, .symtab, .strtab, .rela.text, .shstrtab

	align8 := func(v uint64) uint64 { return (v + 7) &^ 7 }
	textOff := uint64(ehdrSize)
	symOff := align8(textOff + uint64(len(text)))
	strOff := align8(symOff + uint64(len(symtab)))
	relaOff := align8(strOff + uint64(strtab.Len()))
	shstrOff := align8(relaOff + uint64(len(relaBytes)))
	shoff := align8(shstrOff + uint64(shstr.Len()))

	buf := make([]byte, shoff+uint64(numShdrs*shdrSize))
	copy(buf[0:4], "\x7fELF")
	buf[4] = byte(elf.ELFCLASS64)
	buf[5] = byte(elf.ELFDATA2LSB)
	buf[6] = byte(elf.EV_CURRENT)
	le.PutUint16(buf[16:18], uint16(elf.ET_REL))
	le.PutUint16(buf[18:20], uint16(elf.EM_X86_64))
	le.PutUint32(buf[20:24], uint32(elf.EV_CURRENT))
	le.PutUint64(buf[40:48], shoff)
	le.PutUint16(buf[52:54], ehdrSize)
	le.PutUint16(buf[58:60], shdrSize)
	le.PutUint16(buf[60:62], numShdrs)
	le.PutUint16(buf[62:64], 5) // .shstrtab

	copy(buf[textOff:], text)
	copy(buf[symOff:], symtab)
	copy(buf[strOff:], strtab.Bytes())
	copy(buf[relaOff:], relaBytes)
	copy(buf[shstrOff:], shstr.Bytes())

	writeShdr := func(idx int, nameOff uint32, typ elf.SectionType, flags elf.SectionFlag, off, size uint64, link, info uint32, entsize uint64) {
		base := int(shoff) + idx*shdrSize
		le.PutUint32(buf[base+0:base+4], nameOff)
		le.PutUint32(buf[base+4:base+8], uint32(typ))
		le.PutUint64(buf[base+8:base+16], uint64(flags))
		le.PutUint64(buf[base+24:base+32], off)
		le.PutUint64(buf[base+32:base+40], size)
		le.PutUint32(buf[base+40:base+44], link)
		le.PutUint32(buf[base+44:base+48], info)
		le.PutUint64(buf[base+48:base+56], 8)
		le.PutUint64(buf[base+56:base+64], entsize)
	}
	writeShdr(1, nameText, elf.SHT_PROGBITS, elf.SHF_ALLOC|elf.SHF_EXECINSTR, textOff, uint64(len(text)), 0, 0, 0)
	writeShdr(2, nameSymtab, elf.SHT_SYMTAB, 0, symOff, uint64(len(symtab)), 3, 1, symSize)
	writeShdr(3, nameStrtab, elf.SHT_STRTAB, 0, strOff, uint64(strtab.Len()), 0, 0, 0)
	writeShdr(4, nameRela, elf.SHT_RELA, 0, relaOff, uint64(len(relaBytes)), 2, 1, relaSize)
	writeShdr(5, nameShstr, elf.SHT_STRTAB, 0, shstrOff, uint64(shstr.Len()), 0, 0, 0)

	return buf
}

// A-06: Verify post-link symbol-scoped .text check runs unconditionally even
// when os-free-mem-vmalloc-guard.patch shifts linked nvidia.ko .text offsets,
// passes on valid links, tolerates .rela.text relocation slots, and fires on
// corrupted patched sites, unexpected byte edits, or missing/resized symbols.
func TestVerifyPostLinkPatchedFunctions_RealELFAndOSFreeMemShift(t *testing.T) {
	stockFn := bytes.Repeat([]byte{0x90}, 64)
	stockFn[0] = 0x55 // push rbp
	stockFn[16] = 0x74
	stockFn[17] = 0x10
	// Relocation target at offset 32..36 (e.g., call target disp32)
	stockFn[32] = 0x00
	stockFn[33] = 0x00
	stockFn[34] = 0x00
	stockFn[35] = 0x00
	stockFn[63] = 0xc3 // ret

	patchedFn := append([]byte(nil), stockFn...)
	patchedFn[16] = 0xeb // patched jmp
	patchedFn[17] = 0x10

	sites := []PatchSite{
		{
			Name:       "module-gate",
			Function:   "rm_vgpu_gate_fn",
			TextOffset: 0x20 + 16,
			Width:      2,
			Patched:    true,
			OldBytes:   []byte{0x74, 0x10},
			NewBytes:   []byte{0xeb, 0x10},
		},
	}

	// Build patched nv-kernel.o_binary with rm_vgpu_gate_fn at .text+0x20.
	objText := make([]byte, 0x20+len(patchedFn))
	copy(objText[0x20:], patchedFn)
	patchedObj := makeTestELFWithFuncs(t, objText,
		[]testFuncSpec{{name: "rm_vgpu_gate_fn", off: 0x20, size: uint64(len(patchedFn))}},
		[]testRelaSpec{{off: 0x20 + 32, rType: elf.R_X86_64_PLT32}},
	)

	// Build stock nvidia.ko (smaller prefix: 0x100 bytes).
	stockText := make([]byte, 0x100+len(stockFn))
	copy(stockText[0x100:], stockFn)
	stockKO := makeTestELFWithFuncs(t, stockText,
		[]testFuncSpec{{name: "rm_vgpu_gate_fn", off: 0x100, size: uint64(len(stockFn))}},
		[]testRelaSpec{{off: 0x100 + 32, rType: elf.R_X86_64_PLT32}},
	)

	// Build linked nvidia.ko shifted by os_free_mem guard wrapper (prefix: 0x500 bytes),
	// plus linker-adjusted PC32 disp32 bytes inside the relocation slot at +32..+36.
	linkedFn := append([]byte(nil), patchedFn...)
	linkedFn[32] = 0xaa
	linkedFn[33] = 0xbb
	linkedFn[34] = 0xcc
	linkedFn[35] = 0xdd
	linkedText := make([]byte, 0x500+len(linkedFn))
	copy(linkedText[0x500:], linkedFn)
	linkedKO := makeTestELFWithFuncs(t, linkedText,
		[]testFuncSpec{
			{name: "os_free_mem", off: 0x0, size: 0x120},
			{name: "rm_vgpu_gate_fn", off: 0x500, size: uint64(len(linkedFn))},
		},
		[]testRelaSpec{{off: 0x500 + 32, rType: elf.R_X86_64_PLT32}},
	)

	// 1. Valid os_free_mem-shifted link MUST pass (both with and without stockKO).
	if err := verifyPostLinkPatchedFunctions(patchedObj, linkedKO, stockKO, sites); err != nil {
		t.Fatalf("valid shifted linked nvidia.ko failed verification: %v", err)
	}
	if err := verifyPostLinkPatchedFunctions(patchedObj, linkedKO, nil, sites); err != nil {
		t.Fatalf("valid shifted linked nvidia.ko without stockKO failed: %v", err)
	}

	// 2. Corrupted patched site byte in linked nvidia.ko MUST fail loudly.
	badSiteText := append([]byte(nil), linkedText...)
	badSiteText[0x500+16] = 0x74 // reverted to unpatched byte
	badSiteKO := makeTestELFWithFuncs(t, badSiteText,
		[]testFuncSpec{
			{name: "os_free_mem", off: 0x0, size: 0x120},
			{name: "rm_vgpu_gate_fn", off: 0x500, size: uint64(len(linkedFn))},
		},
		[]testRelaSpec{{off: 0x500 + 32, rType: elf.R_X86_64_PLT32}},
	)
	if err := verifyPostLinkPatchedFunctions(patchedObj, badSiteKO, stockKO, sites); err == nil || !strings.Contains(err.Error(), "corrupted") {
		t.Fatalf("expected corrupted site error, got: %v", err)
	}

	// 3. Unexpected corruption outside patched site and outside .rela.text MUST fail.
	badOtherText := append([]byte(nil), linkedText...)
	badOtherText[0x500+4] = 0xcc
	badOtherKO := makeTestELFWithFuncs(t, badOtherText,
		[]testFuncSpec{{name: "rm_vgpu_gate_fn", off: 0x500, size: uint64(len(linkedFn))}},
		[]testRelaSpec{{off: 0x500 + 32, rType: elf.R_X86_64_PLT32}},
	)
	if err := verifyPostLinkPatchedFunctions(patchedObj, badOtherKO, stockKO, sites); err == nil || !strings.Contains(err.Error(), "unexpected .text byte difference") {
		t.Fatalf("expected unexpected .text byte difference error, got: %v", err)
	}

	// 4. Missing symbol in linked nvidia.ko MUST fail.
	missingSymKO := makeTestELFWithFuncs(t, linkedText,
		[]testFuncSpec{{name: "os_free_mem", off: 0x0, size: 0x120}},
		nil,
	)
	if err := verifyPostLinkPatchedFunctions(patchedObj, missingSymKO, stockKO, sites); err == nil || !strings.Contains(err.Error(), "missing from linked nvidia.ko") {
		t.Fatalf("expected missing symbol error, got: %v", err)
	}
}

// A-04: Verify InstallDKMSLivepatch and InstallDKMSPLMHelper fall back cleanly
// to direct kbuild + XZ CRC32 compression + depmod when dkms is not installed
// (RHEL/Rocky/Alma without EPEL).
func TestInstallDKMSHelper_DirectKbuildFallbackWithoutDKMS(t *testing.T) {
	ctx := context.Background()
	kver := "5.14.0-427.el9.x86_64"
	srcRoot := "/usr/local/share/geforce-sriov"

	fh := sys.NewFakeHost()
	fh.Kernel = kver
	// Deliberately omit "dkms" from fh.LookPaths!
	fh.LookPaths["xz"] = "/usr/bin/xz"
	fh.AddFile("/lib/modules/"+kver+"/build/Makefile", "all:\n")
	fh.AddFile("/lib/modules/"+kver+"/extra/nvidia.ko.xz", "STOCK-NV-XZ")
	fh.AddFile(srcRoot+"/kernel/geforce_sriov.c", "/* helper */\n")
	fh.AddFile(srcRoot+"/kernel/Kbuild", "obj-m := geforce_sriov.o\n")
	fh.AddFile(srcRoot+"/kernel/Makefile", "modules:\n")
	fh.AddFile(srcRoot+"/kernel/dkms.conf", "PACKAGE_VERSION=\"@VERSION@\"\n")
	fh.AddFile(srcRoot+"/include/gs_devices.h", "/* devices */\n")

	fh.AddFile(srcRoot+"/kernel-plm/main.c", "/* plm */\n")
	fh.AddFile(srcRoot+"/kernel-plm/Kbuild", "obj-m := geforce_sriov_plm.o\n")
	fh.AddFile(srcRoot+"/kernel-plm/Makefile", "modules:\n")
	fh.AddFile(srcRoot+"/kernel-plm/dkms.conf", "PACKAGE_VERSION=\"@VERSION@\"\n")

	var xzCRC32Seen int
	var depmodCalls int
	fh.ExecEnvHandler = func(env []string, dir, name string, args []string) (sys.ExecResult, error) {
		switch name {
		case "make":
			if strings.Contains(dir, DKMSPLMModuleName) {
				fh.AddFileBytes(filepath.Join(dir, "geforce_sriov_plm.ko"), []byte("BUILT-PLM-KO"), 0o644)
			} else {
				fh.AddFileBytes(filepath.Join(dir, "geforce_sriov.ko"), []byte("BUILT-LP-KO"), 0o644)
			}
			return sys.ExecResult{ExitCode: 0}, nil
		case "xz", "/usr/bin/xz":
			joined := strings.Join(args, " ")
			if strings.Contains(joined, "--check=crc32") {
				xzCRC32Seen++
			}
			// CompressModuleForExt runs `xz --check=crc32 -k <inPath>` producing <inPath>.xz.
			if len(args) > 0 {
				fh.AddFileBytes(args[len(args)-1]+".xz", []byte("\xfd7zXZ\x00\x00\x01FAKE-XZ-DATA"), 0o644)
			}
			return sys.ExecResult{ExitCode: 0}, nil
		case "depmod":
			depmodCalls++
			return sys.ExecResult{ExitCode: 0}, nil
		}
		return sys.ExecResult{ExitCode: 0}, nil
	}
	fh.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
		return fh.ExecEnvHandler(nil, "", name, args)
	}

	if err := InstallDKMSLivepatch(ctx, fh, srcRoot, kver, false); err != nil {
		t.Fatalf("InstallDKMSLivepatch without dkms failed: %v", err)
	}
	if err := InstallDKMSPLMHelper(ctx, fh, srcRoot, kver, false); err != nil {
		t.Fatalf("InstallDKMSPLMHelper without dkms failed: %v", err)
	}

	if _, err := fh.Stat("/lib/modules/" + kver + "/extra/geforce_sriov.ko.xz"); err != nil {
		t.Fatalf("expected direct-built geforce_sriov.ko.xz in /lib/modules/%s/extra/: %v", kver, err)
	}
	if _, err := fh.Stat("/lib/modules/" + kver + "/extra/geforce_sriov_plm.ko.xz"); err != nil {
		t.Fatalf("expected direct-built geforce_sriov_plm.ko.xz in /lib/modules/%s/extra/: %v", kver, err)
	}
	if xzCRC32Seen != 2 {
		t.Fatalf("expected xz --check=crc32 invoked twice (livepatch + plm), got %d", xzCRC32Seen)
	}
	if depmodCalls != 2 {
		t.Fatalf("expected depmod -a invoked twice, got %d", depmodCalls)
	}

	// Missing kernel headers without dkms MUST fail cleanly with actionable message.
	fhNoHdr := sys.NewFakeHost()
	fhNoHdr.Kernel = kver
	fhNoHdr.AddFile(srcRoot+"/kernel/geforce_sriov.c", "/* helper */\n")
	fhNoHdr.AddFile(srcRoot+"/kernel/Kbuild", "obj-m := geforce_sriov.o\n")
	fhNoHdr.AddFile(srcRoot+"/kernel/Makefile", "modules:\n")
	fhNoHdr.AddFile(srcRoot+"/kernel/dkms.conf", "PACKAGE_VERSION=\"@VERSION@\"\n")
	fhNoHdr.AddFile(srcRoot+"/include/gs_devices.h", "/* devices */\n")
	if err := InstallDKMSLivepatch(ctx, fhNoHdr, srcRoot, kver, false); err == nil || !strings.Contains(err.Error(), "kernel headers are missing") {
		t.Fatalf("expected missing headers error without dkms, got: %v", err)
	}
}

// A-09: Verify renderKernelHookScript searches weak-updates (RHEL kABI) and
// validates XZ CRC32 header byte 7 (0x01) on .ko.xz modules.
func TestKernelHook_WeakUpdatesAndXZCRC32(t *testing.T) {
	script := renderKernelHookScript("/usr/local/bin")
	if !strings.Contains(script, "weak-updates") {
		t.Fatalf("renderKernelHookScript missing weak-updates search dir:\n%s", script)
	}
	if !strings.Contains(script, `xz_check=$(od -An -tx1 -j7 -N1 "$mod"`) {
		t.Fatalf("renderKernelHookScript missing XZ CRC32 byte-7 check:\n%s", script)
	}
	if !strings.Contains(script, "if ! command -v dkms") {
		t.Fatalf("renderKernelHookScript missing non-DKMS helper module rebuild block:\n%s", script)
	}

	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh unavailable")
	}
	if _, err := exec.LookPath("od"); err != nil {
		t.Skip("od unavailable")
	}

	// Execute the actual rendered needs_rebuild() function against:
	// 1) a .ko.xz in weak-updates with CRC32 header byte 0x01 + matching SHA -> skip (exit 1)
	// 2) a .ko.xz in weak-updates with CRC64 header byte 0x04 + matching SHA -> rebuild (exit 0)
	tmp := t.TempDir()
	kver := "5.14.0-427.el9.x86_64"
	stateDir := filepath.Join(tmp, "state")
	modDir := filepath.Join(tmp, "lib", "modules", kver, "weak-updates")
	if err := os.MkdirAll(filepath.Join(stateDir, "driver-builds"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(modDir, 0o755); err != nil {
		t.Fatal(err)
	}

	fnStart := strings.Index(script, "needs_rebuild() {")
	fnEnd := strings.Index(script[fnStart:], "\n}\n")
	if fnStart < 0 || fnEnd < 0 {
		t.Fatalf("could not extract needs_rebuild() from hook script")
	}
	needsFn := script[fnStart : fnStart+fnEnd+2]
	needsFn = strings.ReplaceAll(needsFn, "/lib/modules/", filepath.Join(tmp, "lib", "modules")+"/")

	runCheck := func(modBytes []byte) int {
		modPath := filepath.Join(modDir, "nvidia.ko.xz")
		if err := os.WriteFile(modPath, modBytes, 0o644); err != nil {
			t.Fatal(err)
		}
		rec := "kernel=" + kver + "\nmodule_sha256=" + sha256Hex(modBytes) + "\n"
		if err := os.WriteFile(filepath.Join(stateDir, "driver-builds", kver), []byte(rec), 0o644); err != nil {
			t.Fatal(err)
		}
		harness := "state=" + shellSingleQuote(stateDir) + "\ncurrent=" + shellSingleQuote(kver) + "\n" + needsFn + "\nneeds_rebuild " + shellSingleQuote(kver) + "\n"
		cmd := exec.Command("sh", "-c", harness)
		err := cmd.Run()
		if err == nil {
			return 0
		}
		if ee, ok := err.(*exec.ExitError); ok {
			return ee.ExitCode()
		}
		t.Fatalf("sh invocation error: %v", err)
		return -1
	}

	crc32XZ := []byte{0xfd, '7', 'z', 'X', 'Z', 0x00, 0x00, 0x01, 0x69, 0x22, 0xde, 0x36}
	if rc := runCheck(crc32XZ); rc != 1 {
		t.Fatalf("expected needs_rebuild=1 (up to date) for valid weak-updates CRC32 .ko.xz, got %d", rc)
	}
	crc64XZ := []byte{0xfd, '7', 'z', 'X', 'Z', 0x00, 0x00, 0x04, 0xe6, 0xd6, 0xb4, 0x46}
	if rc := runCheck(crc64XZ); rc != 0 {
		t.Fatalf("expected needs_rebuild=0 (rebuild needed) for CRC64 .ko.xz even with matching SHA, got %d", rc)
	}
}

// A-08: Verify Arch Linux / CachyOS /usr/lib64 -> lib symlink is canonicalized
// to /usr/lib in both DetectLibDir (even when ldconfig -p reports /lib64/ or
// /usr/lib64/) and DetectXorgModulesDir, while Fedora real /usr/lib64 stays /usr/lib64.
func TestDetectLibDirAndXorg_ArchUsrLib64Symlink(t *testing.T) {
	ctx := context.Background()

	// Arch / CachyOS layout: /usr/lib is real dir, /usr/lib64 -> lib, /lib64 -> usr/lib.
	arch := sys.NewFakeHost()
	_ = arch.MkdirAll("/usr/lib/xorg/modules", 0o755)
	arch.AddSymlink("/usr/lib64", "lib")
	arch.AddSymlink("/lib64", "usr/lib")
	arch.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
		if name == "ldconfig" {
			return sys.ExecResult{
				ExitCode: 0,
				Stdout:   "\tlibc.so.6 (libc6,x86-64) => /lib64/libc.so.6\n\tlibGL.so.1 (libc6,x86-64) => /usr/lib64/libGL.so.1\n",
			}, nil
		}
		return sys.ExecResult{ExitCode: 0}, nil
	}

	gotLib, err := DetectLibDir(ctx, arch)
	if err != nil {
		t.Fatalf("DetectLibDir(Arch): %v", err)
	}
	if gotLib != "/usr/lib" {
		t.Fatalf("DetectLibDir(Arch) = %q, want /usr/lib", gotLib)
	}
	if gotXorg := DetectXorgModulesDir(arch, gotLib); gotXorg != "/usr/lib/xorg/modules" {
		t.Fatalf("DetectXorgModulesDir(Arch) = %q, want /usr/lib/xorg/modules", gotXorg)
	}
	// Even if a caller passes /usr/lib64 on Arch, DetectXorgModulesDir canonicalizes to /usr/lib/xorg/modules.
	if gotXorg := DetectXorgModulesDir(arch, "/usr/lib64"); gotXorg != "/usr/lib/xorg/modules" {
		t.Fatalf("DetectXorgModulesDir(Arch, /usr/lib64) = %q, want /usr/lib/xorg/modules", gotXorg)
	}

	// Fedora / RHEL layout: /usr/lib64 is a real directory, /lib64 -> usr/lib64.
	fed := sys.NewFakeHost()
	_ = fed.MkdirAll("/usr/lib64/xorg/modules", 0o755)
	_ = fed.MkdirAll("/usr/lib", 0o755)
	fed.AddSymlink("/lib64", "usr/lib64")
	fed.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
		if name == "ldconfig" {
			return sys.ExecResult{
				ExitCode: 0,
				Stdout:   "\tlibc.so.6 (libc6,x86-64) => /lib64/libc.so.6\n",
			}, nil
		}
		return sys.ExecResult{ExitCode: 0}, nil
	}

	gotFedLib, err := DetectLibDir(ctx, fed)
	if err != nil {
		t.Fatalf("DetectLibDir(Fedora): %v", err)
	}
	if gotFedLib != "/usr/lib64" {
		t.Fatalf("DetectLibDir(Fedora) = %q, want /usr/lib64", gotFedLib)
	}
	if gotFedXorg := DetectXorgModulesDir(fed, gotFedLib); gotFedXorg != "/usr/lib64/xorg/modules" {
		t.Fatalf("DetectXorgModulesDir(Fedora) = %q, want /usr/lib64/xorg/modules", gotFedXorg)
	}
}

// A-02 companion hint: Passing 610.43.03 booter tarball via --nvkms-source must
// produce an error explicitly pointing the user to --booter-source instead.
func TestBuildOpenNVKMS_610VersionHintPointsToBooterSource(t *testing.T) {
	fh := sys.NewFakeHost()
	srcDir := "/tmp/NVIDIA-kernel-module-source-610.43.03"
	fh.AddFile(srcDir+"/version.mk", "NVIDIA_VERSION = "+booter.PinnedSourceVersion+"\n")
	fh.AddFile(srcDir+"/src/nvidia-modeset/Makefile", "all:\n")

	_, err := buildOpenNVKMS(context.Background(), fh, srcDir, "580.159.03", "/tmp/scratch", "6.8.12", "/lib/modules/6.8.12/build")
	if err == nil {
		t.Fatalf("expected version mismatch error for 610.43.03 NVKMS source")
	}
	if !strings.Contains(err.Error(), "--booter-source") {
		t.Fatalf("expected --booter-source hint in error, got: %v", err)
	}
}

// A-15: Combined multi-patch fixture test exercising ALL embedded source
// patches + ApplyVirtfnPMShutdownGuard applied together in exact pipeline.go
// order on both realistic R580 and R620 source trees:
//   - gpu-allow.patch
//   - client-accept.patch
//   - cprm-nostall-nvc.patch (including client-accept overlap adaptation!)
//   - hags-gb20x-gfxp-wfi.patch (R620 only)
//   - os-free-mem-vmalloc-guard.patch
//   - ApplyVirtfnPMShutdownGuard
//   - vgpu-vfio-default-params.patch
//   - vgpu-vfio-mig-state.patch
//   - uvm-ada-bar1-sys-noncoherent.patch
//   - uvm-r580-bar1-p2p.patch (R580 only)
func TestPrepare_CombinedMultiPatchStack_R580AndR620(t *testing.T) {
	cases := []struct {
		name        string
		hostVer     string
		guestVer    string
		is620       bool
		wantHAGS    bool
		wantUVMR580 bool
	}{
		{
			name:        "R580-full-combined-stack",
			hostVer:     "580.159.01",
			guestVer:    "580.159.03",
			is620:       false,
			wantHAGS:    false,
			wantUVMR580: true,
		},
		{
			name:        "R620-full-combined-stack",
			hostVer:     "620.70.04",
			guestVer:    "620.73.04",
			is620:       true,
			wantHAGS:    true,
			wantUVMR580: false,
		},
	}

	adaBDF, _ := devices.ParsePF("0000:03:00.0")
	bwBDF, _ := devices.ParsePF("0000:04:00.0")

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			kver := "7.0.14-16-pve"
			fh := setupFakeDriverHost(t, kver, tc.hostVer, ".ko")

			// Full host source tree with all anchors for nv.c, os-interface.c, nv-pci.c, vgpu-vfio.
			srcBase := "/usr/src/nvidia-" + tc.hostVer
			fh.AddFile(srcBase+"/common/inc/nv-linux.h", sampleNVLinuxH)
			fh.AddFile(srcBase+"/nvidia/nv.c", sampleNVC)
			fh.AddFile(srcBase+"/nvidia/nv-pci.c", sampleNVPciC)
			fh.AddFile(srcBase+"/nvidia/os-interface.c", sampleOSInterfaceC)
			fh.AddFile(srcBase+"/nvidia-vgpu-vfio/nvidia-vgpu-vfio.h", sampleVGPUVFIOH)
			fh.AddFile(srcBase+"/nvidia-vgpu-vfio/nvidia-vgpu-vfio.c", sampleVGPUVFIOC)
			fh.AddFile(srcBase+"/nvidia-vgpu-vfio/vgpu-vfio-pci-core.c", sampleVGPUVFIOPciCoreC)
			fh.AddFile(srcBase+"/nvidia-vgpu-vfio/vgpu-devices.c", sampleVGPUDevicesC)

			// Full Linux guest source tree with nvidia-drm, nvidia-modeset, and nvidia-uvm.
			guestDir := "/tmp/guest-" + tc.guestVer
			fh.AddFile(guestDir+"/kernel/nvidia-drm/nvidia-drm-drv.c", sampleDRMC)
			fh.AddFile(guestDir+"/kernel/nvidia-modeset/nvidia-modeset-linux.c", sampleModesetC(tc.is620))
			fh.AddFile(guestDir+"/kernel/nvidia-modeset/nv-modeset-kernel.o_binary", "STOCK-MODESET-OBJ")
			uvmDir := guestDir + "/kernel/nvidia-uvm"
			fh.AddFile(uvmDir+"/uvm_ampere_ce.c", sampleUVMAmpereCEC(tc.is620))
			fh.AddFile(uvmDir+"/uvm_turing_mmu.c", sampleUVMTuringMMUC(tc.is620))
			fh.AddFile(uvmDir+"/uvm_ampere_host.c", sampleUVMAmpereHostC)
			if tc.wantUVMR580 {
				fh.AddFile(uvmDir+"/uvm_hal_types.h", sampleUVMHalTypesH580)
				fh.AddFile(uvmDir+"/uvm_gpu.h", sampleUVMGpuH580)
				fh.AddFile(uvmDir+"/uvm_gpu.c", sampleUVMGpuC580)
				fh.AddFile(uvmDir+"/uvm_mmu.c", sampleUVMMmuC580)
				fh.AddFile(uvmDir+"/uvm_hopper_ce.c", sampleUVMHopperCEC580)
			}

			// Capture the fully patched scratch files right when kbuild `make` runs.
			captured := make(map[string]string)
			baseExec := fh.ExecEnvHandler
			fh.ExecEnvHandler = func(env []string, dir, name string, args []string) (sys.ExecResult, error) {
				if name == "make" {
					for _, rel := range []string{
						"nvidia/nv.c",
						"nvidia/nv-pci.c",
						"nvidia/os-interface.c",
						"nvidia-drm/nvidia-drm-drv.c",
						"nvidia-modeset/nvidia-modeset-linux.c",
						"nvidia-vgpu-vfio/nvidia-vgpu-vfio.c",
						"nvidia-vgpu-vfio/vgpu-vfio-pci-core.c",
						"nvidia-uvm/uvm_ampere_ce.c",
						"nvidia-uvm/uvm_gpu.c",
					} {
						if b, err := fh.ReadFile(filepath.Join(dir, rel)); err == nil {
							captured[rel] = string(b)
						}
					}
				}
				return baseExec(env, dir, name, args)
			}

			cfg := config.Default()
			cfg.BDFs = []devices.BDF{adaBDF, bwBDF}
			cfg.HostDisplay = config.HostDisplayDesktop
			cfg.HostCUDA = true
			cfg.P2P = config.P2PCross
			cfg.OpenCScheduler = true
			cfg.LiveMigration = true
			cfg.DCUnlocks = true
			cfg.BlackwellMIG = true

			cards := []CardInfo{
				{BDF: adaBDF, Device: devices.Entry(0x2783), IsBootGPU: true, FBTotalMiB: 12282},
				{BDF: bwBDF, Device: devices.Entry(0x2d04), FBTotalMiB: 16303},
			}

			p := &fakePatcher{}
			res, err := Prepare(context.Background(), fh, PrepareOptions{
				Config:            cfg,
				Cards:             cards,
				Kernel:            kver,
				DriverVersion:     tc.hostVer,
				LinuxGuestRunPath: guestDir,
				LinuxGuestVersion: tc.guestVer,
				Patcher:           p,
			})
			if err != nil {
				t.Fatalf("combined Prepare(%s) failed: %v", tc.name, err)
			}
			if !res.Record.ClientAccept || !res.Record.OpenCScheduler {
				t.Fatalf("expected ClientAccept=true and OpenCScheduler=true, got %+v", res.Record)
			}

			// Verify all patches landed cleanly together in scratch without clobbering each other.
			nvc := captured["nvidia/nv.c"]
			for _, want := range []string{
				"gs_rewrite_build_version",   // client-accept.patch
				"nv_gs_sched_exit",           // cprm-nostall-nvc.patch
				"to_pci_dev(dev)->is_virtfn", // ApplyVirtfnPMShutdownGuard (nv.c)
			} {
				if !strings.Contains(nvc, want) {
					t.Errorf("%s: nvidia/nv.c missing %q", tc.name, want)
				}
			}
			if !strings.Contains(captured["nvidia/nv-pci.c"], "pci_dev->is_virtfn") {
				t.Errorf("%s: nvidia/nv-pci.c missing ApplyVirtfnPMShutdownGuard", tc.name)
			}
			hasHAGS := strings.Contains(nvc, "gs_gb20x_gfxp_wfi")
			if hasHAGS != tc.wantHAGS {
				t.Errorf("%s: nvidia/nv.c gs_gb20x_gfxp_wfi present=%v, want %v", tc.name, hasHAGS, tc.wantHAGS)
			}
			for _, tok := range []string{"gs_handle_gb20x_ctxbuf_pad", "gs_gb20x_gfxp_wfi: real_gfxp", "gs_gb20x_gfxp_wfi: wfi_fallback"} {
				if strings.Contains(nvc, tok) != tc.wantHAGS {
					t.Errorf("%s: nvidia/nv.c %q present=%v, want %v", tc.name, tok, strings.Contains(nvc, tok), tc.wantHAGS)
				}
			}
			if !strings.Contains(captured["nvidia/os-interface.c"], "is_vmalloc_addr") {
				t.Errorf("%s: nvidia/os-interface.c missing os-free-mem-vmalloc-guard", tc.name)
			}
			if !strings.Contains(captured["nvidia-vgpu-vfio/nvidia-vgpu-vfio.c"], "default_vgpu_params") {
				t.Errorf("%s: nvidia-vgpu-vfio.c missing vgpu-vfio-default-params", tc.name)
			}
			if !strings.Contains(captured["nvidia-uvm/uvm_ampere_ce.c"], "NONCOHERENT_SYSMEM") {
				t.Errorf("%s: uvm_ampere_ce.c missing uvm-ada-bar1-sys-noncoherent", tc.name)
			}
			if tc.wantUVMR580 && !strings.Contains(captured["nvidia-uvm/uvm_gpu.c"], "UVM_APERTURE_SYS") {
				t.Errorf("%s: uvm_gpu.c missing uvm-r580-bar1-p2p", tc.name)
			}
		})
	}
}
