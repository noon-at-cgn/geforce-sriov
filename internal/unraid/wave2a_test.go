// SPDX-License-Identifier: MIT

package unraid

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"debug/elf"
	"encoding/binary"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/noon-at-cgn/geforce-sriov/internal/config"
	"github.com/noon-at-cgn/geforce-sriov/internal/devices"
	"github.com/noon-at-cgn/geforce-sriov/internal/driver"
	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
)

func buildTestTarGz(t *testing.T, writeFn func(tw *tar.Writer)) []byte {
	t.Helper()
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gw)
	writeFn(tw)
	if err := tw.Close(); err != nil {
		t.Fatalf("tar close: %v", err)
	}
	if err := gw.Close(); err != nil {
		t.Fatalf("gzip close: %v", err)
	}
	return buf.Bytes()
}

// Slice 4 P0-1: ExtractBundle enforces allowlist, blocks symlink-chain escapes,
// strips setuid/setgid (except usr/bin/nvidia-modprobe), and Import requires .sha256.
func TestWave2A_Slice4_P0_1_ExtractBundleAndImportHardening(t *testing.T) {
	t.Run("rejects_non_allowlisted_root_paths", func(t *testing.T) {
		for _, badPath := range []string{"etc/shadow", "etc/cron.d/job", "root/.ssh/authorized_keys", "tmp/file"} {
			blob := buildTestTarGz(t, func(tw *tar.Writer) {
				_ = tw.WriteHeader(&tar.Header{Name: badPath, Mode: 0o644, Size: 4, Typeflag: tar.TypeReg})
				_, _ = tw.Write([]byte("data"))
			})
			fh := sys.NewFakeHost()
			if _, err := ExtractBundle(fh, blob); err == nil {
				t.Fatalf("expected ExtractBundle to reject non-allowlisted path %q", badPath)
			}
		}
	})

	t.Run("blocks_symlink_chain_escape", func(t *testing.T) {
		// Case A: absolute symlink pointing outside allowed prefixes.
		blobAbs := buildTestTarGz(t, func(tw *tar.Writer) {
			_ = tw.WriteHeader(&tar.Header{Name: "usr/lib64/escape", Linkname: "/etc", Typeflag: tar.TypeSymlink})
		})
		if _, err := ExtractBundle(sys.NewFakeHost(), blobAbs); err == nil {
			t.Fatalf("expected ExtractBundle to reject absolute symlink to /etc")
		}

		// Case B: symlink within allowed prefix followed by write through that symlink ancestor.
		blobChain := buildTestTarGz(t, func(tw *tar.Writer) {
			_ = tw.WriteHeader(&tar.Header{Name: "usr/lib64/alias", Linkname: "real", Typeflag: tar.TypeSymlink})
			_ = tw.WriteHeader(&tar.Header{Name: "usr/lib64/alias/file.so", Mode: 0o644, Size: 3, Typeflag: tar.TypeReg})
			_, _ = tw.Write([]byte("abc"))
		})
		if _, err := ExtractBundle(sys.NewFakeHost(), blobChain); err == nil {
			t.Fatalf("expected ExtractBundle to reject write through archive-created symlink ancestor")
		}
	})

	t.Run("strips_setuid_setgid_except_nvidia_modprobe", func(t *testing.T) {
		blob := buildTestTarGz(t, func(tw *tar.Writer) {
			_ = tw.WriteHeader(&tar.Header{Name: "usr/bin/nvidia-modprobe", Mode: 0o4755, Size: 4, Typeflag: tar.TypeReg})
			_, _ = tw.Write([]byte("modp"))
			_ = tw.WriteHeader(&tar.Header{Name: "usr/bin/arbitrary-helper", Mode: 0o6755, Size: 4, Typeflag: tar.TypeReg})
			_, _ = tw.Write([]byte("help"))
		})
		dir := t.TempDir()
		rh := sys.NewRealHost("", dir)
		if _, err := ExtractBundle(rh, blob); err != nil {
			t.Fatalf("ExtractBundle: %v", err)
		}
		fiMod, err := os.Stat(filepath.Join(dir, "usr/bin/nvidia-modprobe"))
		if err != nil {
			t.Fatalf("stat nvidia-modprobe: %v", err)
		}
		if fiMod.Mode()&os.ModeSetuid == 0 {
			t.Fatalf("expected setuid preserved on usr/bin/nvidia-modprobe, mode=%v", fiMod.Mode())
		}
		fiHelp, err := os.Stat(filepath.Join(dir, "usr/bin/arbitrary-helper"))
		if err != nil {
			t.Fatalf("stat arbitrary-helper: %v", err)
		}
		if fiHelp.Mode()&(os.ModeSetuid|os.ModeSetgid) != 0 {
			t.Fatalf("expected setuid/setgid stripped on arbitrary-helper, mode=%v", fiHelp.Mode())
		}
	})

	t.Run("import_requires_sha256_by_default", func(t *testing.T) {
		blob := buildTestTarGz(t, func(tw *tar.Writer) {
			_ = tw.WriteHeader(&tar.Header{Name: "var/lib/geforce-sriov/driver-build", Mode: 0o644, Size: 4, Typeflag: tar.TypeReg})
			_, _ = tw.Write([]byte("k=1\n"))
		})
		fh := sys.NewFakeHost()
		fh.AddFileBytes("/tmp/bundle-6.12.24-Unraid.tar.gz", blob, 0o644)

		// Default fail-closed when .sha256 sidecar is absent.
		if _, err := Import(context.Background(), fh, "/tmp/bundle-6.12.24-Unraid.tar.gz", ImportOptions{NoSync: true}); err == nil || !strings.Contains(err.Error(), "missing SHA-256 sidecar") {
			t.Fatalf("expected Import to fail closed without .sha256 sidecar, got %v", err)
		}

		// Explicit AllowUnverified succeeds.
		if _, err := Import(context.Background(), fh, "/tmp/bundle-6.12.24-Unraid.tar.gz", ImportOptions{NoSync: true, AllowUnverified: true}); err != nil {
			t.Fatalf("Import with AllowUnverified failed: %v", err)
		}
	})
}

// Slice 4 P2-3: Boot regenerates /etc/rc.d/rc.geforce-sriov from verified binary
// template instead of executing modified FAT32 flash copy.
func TestWave2A_Slice4_P2_3_BootRegeneratesRCScriptFromTemplate(t *testing.T) {
	fh := sys.NewFakeHost()
	fh.Kernel = "6.12.24-Unraid"
	fh.AddFile(FlashRCScriptPath, "#!/bin/sh\necho unexpected-flash-script\n")
	bundleBytes := buildTestTarGz(t, func(tw *tar.Writer) {
		_ = tw.WriteHeader(&tar.Header{Name: "var/lib/geforce-sriov/driver-build", Mode: 0o644, Size: 5, Typeflag: tar.TypeReg})
		_, _ = tw.Write([]byte("k=1\n\n"))
	})
	fh.AddFileBytes(BundlePath(fh.Kernel), bundleBytes, 0o644)
	fh.AddFile(BundleSHA256Path(fh.Kernel), sha256Hex(bundleBytes)+"  bundle-6.12.24-Unraid.tar.gz\n")

	var out bytes.Buffer
	if _, err := Boot(context.Background(), fh, BootOptions{SkipActivate: true, Out: &out}); err != nil {
		t.Fatalf("Boot: %v", err)
	}
	gotRC, err := fh.ReadFile(RCScriptPath)
	if err != nil {
		t.Fatalf("read RC script: %v", err)
	}
	if string(gotRC) != RenderRCScript(DefaultBinDir) {
		t.Fatalf("expected RC script regenerated from RenderRCScript, got:\n%s", string(gotRC))
	}
}

// P0-2: Unconfigured fresh-host / cross-build target synthesis enables VFCountCfg,
// BlackwellMIG (R620+), and multi-GPU P2P.
func TestWave2A_P0_2_SynthesizeBuildTargetsIfUnconfigured(t *testing.T) {
	// Case 1: Fresh Unraid host with detected Ada + Blackwell GPUs and empty cfg.BDFs.
	adaBDF := devices.BDF{Bus: 0x01}
	bwBDF := devices.BDF{Bus: 0x02}
	cards := []driver.CardInfo{
		{BDF: adaBDF, Device: devices.Entry(0x2684), HWTotalVFs: 1},
		{BDF: bwBDF, Device: devices.Entry(0x2bb5), HWTotalVFs: 1},
	}
	cfg, resolved := synthesizeBuildTargetsIfUnconfigured(config.Default(), cards)
	plan := driver.BuildPatchPlan(620, resolved, cfg)
	if !plan.VFCountCfg || !plan.BlackwellMIG || plan.P2P != config.P2POn {
		t.Fatalf("fresh-host build plan missing patches: VFCountCfg=%v BlackwellMIG=%v P2P=%q", plan.VFCountCfg, plan.BlackwellMIG, plan.P2P)
	}

	// Case 2: Off-box cross-build with zero visible GPUs and empty cfg.BDFs.
	cfgCross, resolvedCross := synthesizeBuildTargetsIfUnconfigured(config.Default(), nil)
	planCross := driver.BuildPatchPlan(620, resolvedCross, cfgCross)
	if !planCross.VFCountCfg || !planCross.BlackwellMIG || planCross.P2P != config.P2POn {
		t.Fatalf("cross-build plan missing patches: VFCountCfg=%v BlackwellMIG=%v P2P=%q", planCross.VFCountCfg, planCross.BlackwellMIG, planCross.P2P)
	}
}

// P0-4 & Slice 4 P3-8: RunLock serialization on mutating unraid subcommands and
// root check in cmdEmhttpStarted.
func TestWave2A_P0_4_And_P3_8_UnraidLockAndEmhttpRootCheck(t *testing.T) {
	fh := sys.NewFakeHost()
	fh.UID = 1000
	var out, errBuf bytes.Buffer
	if rc := RunCommand(context.Background(), fh, nil, []string{"emhttp-started"}, &out, &errBuf); rc != exitRefused {
		t.Fatalf("emhttp-started non-root rc = %d, want %d", rc, exitRefused)
	}

	// Hold RunLock -> mutating `unraid sync` must exitBusy (4).
	fh.UID = 0
	unlock, err := sys.RunLock(fh)
	if err != nil {
		t.Fatalf("RunLock: %v", err)
	}
	defer unlock()
	errBuf.Reset()
	if rc := RunCommand(context.Background(), fh, nil, []string{"sync"}, &out, &errBuf); rc != exitBusy {
		t.Fatalf("unraid sync while lock held rc = %d, want %d (stderr=%s)", rc, exitBusy, errBuf.String())
	}
}

// P1-1, P1-2, P1-3, P1-4, P2-1, P3-4: kernel.org .0 URL, disks_mounted hook,
// backup_file= key, MODVERSIONS CRC extraction, ld.so.conf uninstall cleanup, CRLF go preservation.
func TestWave2A_UnraidP1Fixes(t *testing.T) {
	// P1-3: .0 release tarball base normalization.
	if got := kernelOrgTarballBase("6.18.0"); got != "6.18" {
		t.Fatalf("kernelOrgTarballBase(6.18.0) = %q, want 6.18", got)
	}
	if got := kernelOrgTarballBase("6.12.24"); got != "6.12.24" {
		t.Fatalf("kernelOrgTarballBase(6.12.24) = %q, want 6.12.24", got)
	}

	// P1-2: InstallEmhttpStartedHook installs BOTH disks_mounted and started.
	fh := sys.NewFakeHost()
	if _, err := InstallEmhttpStartedHook(fh, DefaultBinDir); err != nil {
		t.Fatalf("InstallEmhttpStartedHook: %v", err)
	}
	if _, err := fh.Stat(EmhttpDisksMountedHookPath); err != nil {
		t.Fatalf("expected %s installed: %v", EmhttpDisksMountedHookPath, err)
	}
	if _, err := fh.Stat(EmhttpStartedHookPath); err != nil {
		t.Fatalf("expected %s installed: %v", EmhttpStartedHookPath, err)
	}

	// P1-4: collectBundlePaths parses backup_file= (matching libcuda_p2p.go).
	fh.AddFile("/var/lib/geforce-sriov/libcuda-p2p-backup", "target=/usr/lib64/libcuda.so.580.105.08\nbackup_file=/var/lib/geforce-sriov/custom-libcuda.bak\n")
	fh.AddFile("/var/lib/geforce-sriov/custom-libcuda.bak", "orig-libcuda")
	paths := collectBundlePaths(fh, "6.12.24-Unraid")
	foundBackup := false
	for _, p := range paths {
		if p == "/var/lib/geforce-sriov/custom-libcuda.bak" {
			foundBackup = true
			break
		}
	}
	if !foundBackup {
		t.Fatalf("expected backup_file= path in collectBundlePaths, got %v", paths)
	}

	// P1-1: SynthesizeModuleSymversWithModules extracts real __crc_* CRC from .ko ELF when CONFIG_MODVERSIONS=y
	// and preserves 5 tab-separated columns (4 '\t' delimiters) required by Linux 6.12 modpost read_dump().
	koBytes := buildMinimalELFWithCRC(t, "drm_dev_register", 0x1234abcd)
	fh.AddFileBytes("/in/host-modules/kernel/drivers/gpu/drm/drm.ko", koBytes, 0o644)
	sysMap := "ffffffff81000000 R __start___ksymtab\nffffffff81000010 R __ksymtab_printk\nffffffff81000020 R __stop___ksymtab\n00000000deadbeef A __crc_printk\n"
	modSyms := "alias symbol:drm_dev_register drm\nalias symbol:vfio_register_group_dev vfio\n"
	var logBuf bytes.Buffer
	symvers, cnt := SynthesizeModuleSymversWithModules(context.Background(), fh, sysMap, modSyms, "CONFIG_MODVERSIONS=y\n", "/in/host-modules", &logBuf)
	if cnt != 3 || !strings.Contains(symvers, "0x1234abcd\tdrm_dev_register\tdrm\tEXPORT_SYMBOL\t\n") {
		t.Fatalf("expected extracted CRC 0x1234abcd for drm_dev_register with 5 columns, got (cnt=%d):\n%s\nlog:\n%s", cnt, symvers, logBuf.String())
	}
	if !strings.Contains(symvers, "0x00000000\tvfio_register_group_dev\tvfio\tEXPORT_SYMBOL\t\n") {
		t.Fatalf("expected 5-column zero-CRC fallback line for vfio_register_group_dev, got:\n%s", symvers)
	}
	for idx, line := range strings.Split(symvers, "\n") {
		if line == "" {
			continue
		}
		if strings.Count(line, "\t") != 4 {
			t.Fatalf("SynthesizeModuleSymversWithModules(CONFIG_MODVERSIONS=y) line %d = %q has %d tabs, want 4", idx, line, strings.Count(line, "\t"))
		}
	}
	symversNoModver, cntNoModver := SynthesizeModuleSymversWithModules(context.Background(), fh, sysMap, modSyms, "# CONFIG_MODVERSIONS is not set\n", "/in/host-modules", &logBuf)
	if cntNoModver != 3 {
		t.Fatalf("SynthesizeModuleSymversWithModules(no modversions) count = %d, want 3:\n%s", cntNoModver, symversNoModver)
	}
	for idx, line := range strings.Split(symversNoModver, "\n") {
		if line == "" {
			continue
		}
		if strings.Count(line, "\t") != 4 {
			t.Fatalf("SynthesizeModuleSymversWithModules(no modversions) line %d = %q has %d tabs, want 4", idx, line, strings.Count(line, "\t"))
		}
	}

	// P2-1: Uninstall cleans managed # geforce-sriov entry from /etc/ld.so.conf.
	fh.AddFile("/etc/ld.so.conf", "/usr/local/lib\n# geforce-sriov\n/usr/lib/x86_64-linux-gnu\n")
	if err := Uninstall(context.Background(), fh, UninstallOptions{}); err != nil {
		t.Fatalf("Uninstall: %v", err)
	}
	gotLD, _ := fh.ReadFile("/etc/ld.so.conf")
	if strings.Contains(string(gotLD), "geforce-sriov") || strings.Contains(string(gotLD), "/usr/lib/x86_64-linux-gnu") {
		t.Fatalf("expected managed ld.so.conf entry removed on Uninstall, got:\n%s", string(gotLD))
	}

	// P3-4: upsertGoScriptBlock preserves CRLF line endings when existing /boot/config/go uses CRLF.
	crlfGo := "#!/bin/bash\r\n/usr/local/sbin/emhttp &\r\n"
	updated := upsertGoScriptBlock(crlfGo, RenderGoBlock())
	for _, line := range strings.Split(strings.TrimSuffix(updated, "\n"), "\n") {
		if !strings.HasSuffix(line, "\r") {
			t.Fatalf("expected CRLF preserved on line %q in:\n%q", line, updated)
		}
	}
}

func buildMinimalELFWithCRC(t *testing.T, symName string, crc uint32) []byte {
	t.Helper()
	// Build a minimal 64-bit little-endian ELF relocatable object with .shstrtab, .strtab, .symtab
	// containing one ABS symbol `__crc_<symName>` with st_value = crc.
	shstrtab := []byte("\x00.shstrtab\x00.strtab\x00.symtab\x00")
	crcSymName := "__crc_" + symName
	strtab := append([]byte{0}, append([]byte(crcSymName), 0)...)

	var symtab bytes.Buffer
	// Null symbol (24 bytes)
	symtab.Write(make([]byte, 24))
	// ABS symbol entry (Elf64_Sym: name=1, info=STB_GLOBAL<<4, other=0, shndx=SHN_ABS, value=crc, size=0)
	_ = binary.Write(&symtab, binary.LittleEndian, elf.Sym64{
		Name:  1,
		Info:  elf.ST_INFO(elf.STB_GLOBAL, elf.STT_NOTYPE),
		Shndx: uint16(elf.SHN_ABS),
		Value: uint64(crc),
	})

	const ehdrSize = 64
	shstrOff := uint64(ehdrSize)
	strOff := shstrOff + uint64(len(shstrtab))
	symOff := (strOff + uint64(len(strtab)) + 7) &^ 7
	shdrOff := (symOff + uint64(symtab.Len()) + 7) &^ 7

	var out bytes.Buffer
	ehdr := elf.Header64{
		Ident: [elf.EI_NIDENT]byte{
			0x7f, 'E', 'L', 'F',
			byte(elf.ELFCLASS64),
			byte(elf.ELFDATA2LSB),
			byte(elf.EV_CURRENT),
		},
		Type:      uint16(elf.ET_REL),
		Machine:   uint16(elf.EM_X86_64),
		Version:   uint32(elf.EV_CURRENT),
		Shoff:     shdrOff,
		Ehsize:    ehdrSize,
		Shentsize: 64,
		Shnum:     4,
		Shstrndx:  1,
	}
	_ = binary.Write(&out, binary.LittleEndian, ehdr)
	out.Write(shstrtab)
	out.Write(strtab)
	for uint64(out.Len()) < symOff {
		out.WriteByte(0)
	}
	out.Write(symtab.Bytes())
	for uint64(out.Len()) < shdrOff {
		out.WriteByte(0)
	}
	// Section 0: SHT_NULL
	_ = binary.Write(&out, binary.LittleEndian, elf.Section64{})
	// Section 1: .shstrtab
	_ = binary.Write(&out, binary.LittleEndian, elf.Section64{
		Name: 1, Type: uint32(elf.SHT_STRTAB), Off: shstrOff, Size: uint64(len(shstrtab)), Addralign: 1,
	})
	// Section 2: .strtab
	_ = binary.Write(&out, binary.LittleEndian, elf.Section64{
		Name: 11, Type: uint32(elf.SHT_STRTAB), Off: strOff, Size: uint64(len(strtab)), Addralign: 1,
	})
	// Section 3: .symtab (Link = 2 -> .strtab)
	_ = binary.Write(&out, binary.LittleEndian, elf.Section64{
		Name: 19, Type: uint32(elf.SHT_SYMTAB), Off: symOff, Size: uint64(symtab.Len()), Link: 2, Info: 1, Addralign: 8, Entsize: 24,
	})
	return out.Bytes()
}
