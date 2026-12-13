// SPDX-License-Identifier: MIT

package unraid

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/noon-at-cgn/geforce-sriov/internal/config"
	"github.com/noon-at-cgn/geforce-sriov/internal/driver"
	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
	"github.com/noon-at-cgn/geforce-sriov/internal/vm"
)

func newFakeUnraidHost() *sys.FakeHost {
	h := sys.NewFakeHost()
	delete(h.Dirs, "/run/systemd/system")
	h.Kernel = "6.12.24-Unraid"
	h.Boot = "unraid-boot-test-001"
	h.AddFile("/etc/unraid-version", "version=\"7.1.4\"\n")
	_ = h.MkdirAll("/boot/config", 0o755)
	_ = h.MkdirAll("/boot/syslinux", 0o755)
	h.AddFile(GoScriptPath, "#!/bin/bash\n# Start custom user tool\n/boot/config/custom.sh\n# Start the Management Utility\n/usr/local/sbin/emhttp &\n")
	h.AddFile(SyslinuxCfgPath, "default menu.c32\nlabel Unraid OS\n  kernel /bzimage\n  append initrd=/bzroot\n")
	return h
}

func populateFakeRAMState(h *sys.FakeHost, kver string) {
	h.AddFileBytes("/usr/local/bin/geforce-sriov", []byte("#!/bin/sh\n# static binary stub\n"), 0o755)
	h.AddFileBytes("/lib/modules/"+kver+"/updates/dkms/nvidia.ko", []byte("FAKE_NVIDIA_KO"), 0o644)
	h.AddFileBytes("/lib/modules/"+kver+"/updates/dkms/nvidia-vgpu-vfio.ko", []byte("FAKE_VFIO_KO"), 0o644)
	h.AddFileBytes("/lib/modules/"+kver+"/updates/dkms/geforce_sriov.ko", []byte("FAKE_HELPER_KO"), 0o644)
	h.AddFileBytes("/usr/local/lib/geforce-sriov/libgeforce_sriov.so", []byte("FAKE_HOOK_SO"), 0o755)
	h.AddFileBytes("/usr/lib/firmware/geforce-sriov/ad102/booter_load.bin", []byte("FW_BLOB"), 0o644)
	h.AddFileBytes("/usr/bin/nvidia-vgpud", []byte("VGPUD_BIN"), 0o755)
	h.AddFileBytes("/usr/bin/nvidia-vgpu-mgr", []byte("VGPUMGR_BIN"), 0o755)
	h.AddFileBytes("/usr/lib64/libnvidia-vgpu.so.580.159.01", []byte("STOCK_PLUGIN"), 0o755)
	h.AddFileBytes("/usr/lib64/libnvidia-vgpu.so.580.159.01.geforce-sriov", []byte("PATCHED_PLUGIN"), 0o755)
	h.AddSymlink("/usr/lib64/libnvidia-vgpu.so", "libnvidia-vgpu.so.580.159.01.geforce-sriov")
	h.AddFile("/usr/share/nvidia/vgpu/vgpuConfig.xml", "<vgpuconfig/>\n")
	h.AddFile(config.DefaultConfigPath, "bdfs=0000:01:00.0\nvfs=4\n")
	h.AddFile(config.DriverBuildPath, "kernel="+kver+"\ndriver_version=580.159.01\n")
	h.AddFile(config.DriverBuildPathForKernel(kver), "kernel="+kver+"\ndriver_version=580.159.01\n")
	h.AddFile(config.VGPUDEnvPath, "NV_VGPU_CFG_FILE=/var/lib/geforce-sriov/vgpuConfig.xml\n")
	h.AddFile(config.VGPUDLaunchEnvPath, "NEED_IDENTITY=1\nHOOK_PATH=/usr/local/lib/geforce-sriov/libgeforce_sriov.so\n")
	h.AddFile(driver.ModprobeNvidiaPath, driver.NvidiaCPUModprobeLine)
	h.AddFile(driver.ModprobeRegistryPath, "options nvidia NVreg_RegistryDwords=\"Rm4598628=0xbf5ae9c6\"\n")
	h.AddFile(driver.ModprobeAutoloadPath, "alias pci:v000010DEd*sv*sd*bc03sc00i00* off\n")

	// Excluded artifacts that must NEVER be packed into bundle-<kver>.tar.gz.
	h.AddFile("/var/lib/geforce-sriov/nvidia/NVIDIA-Linux-x86_64-580.159.01-vgpu-kvm.run", "GIANT_RUN")
	h.AddFile("/var/lib/geforce-sriov/inputs/bundle.zip", "GIANT_ZIP")
	h.AddFile("/var/lib/geforce-sriov/guest-tools.iso", "GIANT_ISO")
	h.AddFile("/var/lib/geforce-sriov/build/scratch.o", "SCRATCH")
	h.AddFile(config.PrepareAttemptPath, "boot_id=x\nreason=test\n")
	h.AddFile(config.ActivatingPath, "stage=0\n")
}

func TestSyncRoundTripSymlinksModesExclusionsAndFlashWear(t *testing.T) {
	h := newFakeUnraidHost()
	kver := h.Kernel
	populateFakeRAMState(h, kver)

	var out bytes.Buffer
	res1, err := Sync(context.Background(), h, SyncOptions{Out: &out})
	if err != nil {
		t.Fatalf("first Sync failed: %v", err)
	}
	if !res1.BundleWritten || res1.FileCount < 10 {
		t.Fatalf("unexpected first Sync result: %+v", res1)
	}

	// Second Sync with zero changes must NOT rewrite bundle-<kver>.tar.gz (flash wear protection).
	res2, err := Sync(context.Background(), h, SyncOptions{Out: &out})
	if err != nil {
		t.Fatalf("second Sync failed: %v", err)
	}
	if res2.BundleWritten {
		t.Fatalf("expected second Sync to skip writing bundle when SHA-256 unchanged")
	}
	if res2.BundleSHA256 != res1.BundleSHA256 {
		t.Fatalf("deterministic SHA-256 mismatch: %s != %s", res2.BundleSHA256, res1.BundleSHA256)
	}
	if len(res2.ChangedFiles) != 0 {
		t.Fatalf("expected 0 changed flash files on idempotent Sync, got %v", res2.ChangedFiles)
	}

	// Verify /boot/config/modprobe.d mirror exists.
	for _, base := range []string{"geforce-sriov-nvidia.conf", "geforce-sriov-registry.conf", "geforce-sriov-autoload.conf"} {
		if _, err := h.Stat(FlashModprobeDir + "/" + base); err != nil {
			t.Fatalf("expected mirrored modprobe file %s/%s: %v", FlashModprobeDir, base, err)
		}
	}

	// Verify excluded files were NOT packed into bundle tar.gz.
	bundleBytes, err := h.ReadFile(BundlePath(kver))
	if err != nil {
		t.Fatalf("read flash bundle: %v", err)
	}
	gr, err := gzip.NewReader(bytes.NewReader(bundleBytes))
	if err != nil {
		t.Fatalf("gzip open: %v", err)
	}
	tr := tar.NewReader(gr)
	for {
		hdr, err := tr.Next()
		if err != nil {
			break
		}
		for _, bad := range []string{".run", ".zip", ".iso", "inputs/", "build/", "prepare-attempt", "activating"} {
			if strings.Contains(hdr.Name, bad) {
				t.Fatalf("excluded entry %q leaked into flash bundle", hdr.Name)
			}
		}
	}
	_ = gr.Close()

	// Extract into a completely clean RAM host and verify symlinks & POSIX modes are preserved!
	clean := newFakeUnraidHost()
	n, err := ExtractBundle(clean, bundleBytes)
	if err != nil || n != res1.FileCount {
		t.Fatalf("ExtractBundle = (%d, %v), want %d", n, err, res1.FileCount)
	}
	target, err := clean.Readlink("/usr/lib64/libnvidia-vgpu.so")
	if err != nil || target != "libnvidia-vgpu.so.580.159.01.geforce-sriov" {
		t.Fatalf("symlink not preserved: target=%q err=%v", target, err)
	}
	fi, err := clean.Stat("/usr/local/lib/geforce-sriov/libgeforce_sriov.so")
	if err != nil || fi.Mode().Perm() != 0o755 {
		t.Fatalf("POSIX mode 0755 not preserved on hook: mode=%o err=%v", fi.Mode().Perm(), err)
	}
	if data, err := clean.ReadFile("/lib/modules/" + kver + "/updates/dkms/nvidia.ko"); err != nil || string(data) != "FAKE_NVIDIA_KO" {
		t.Fatalf("restored nvidia.ko mismatch: %q (%v)", data, err)
	}
}

func makeRawTarGz(t *testing.T, entries []struct {
	hdr  tar.Header
	body []byte
}) []byte {
	t.Helper()
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gw)
	for _, e := range entries {
		h := e.hdr
		if h.Typeflag == tar.TypeReg {
			h.Size = int64(len(e.body))
		}
		if err := tw.WriteHeader(&h); err != nil {
			t.Fatalf("write tar header: %v", err)
		}
		if len(e.body) > 0 {
			if _, err := tw.Write(e.body); err != nil {
				t.Fatalf("write tar body: %v", err)
			}
		}
	}
	_ = tw.Close()
	_ = gw.Close()
	return buf.Bytes()
}

func TestExtractBundleRejectsTraversalAndUnsafeSymlinks(t *testing.T) {
	cases := []struct {
		name string
		hdr  tar.Header
		body []byte
	}{
		{
			name: "dotdot_prefix",
			hdr:  tar.Header{Name: "../etc/shadow", Typeflag: tar.TypeReg, Mode: 0o644},
			body: []byte("evil"),
		},
		{
			name: "dotdot_nested",
			hdr:  tar.Header{Name: "usr/local/../../../etc/passwd", Typeflag: tar.TypeReg, Mode: 0o644},
			body: []byte("evil"),
		},
		{
			name: "backslash_name",
			hdr:  tar.Header{Name: `usr\evil`, Typeflag: tar.TypeReg, Mode: 0o644},
			body: []byte("evil"),
		},
		{
			name: "symlink_escape_root",
			hdr:  tar.Header{Name: "usr/lib64/badlink", Typeflag: tar.TypeSymlink, Linkname: "../../../../etc/shadow"},
		},
		{
			name: "symlink_abs_dotdot",
			hdr:  tar.Header{Name: "usr/lib64/badabs", Typeflag: tar.TypeSymlink, Linkname: "/usr/../../etc/shadow"},
		},
		{
			name: "unsupported_char_device",
			hdr:  tar.Header{Name: "dev/evil", Typeflag: tar.TypeChar, Mode: 0o600},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newFakeUnraidHost()
			blob := makeRawTarGz(t, []struct {
				hdr  tar.Header
				body []byte
			}{{hdr: tc.hdr, body: tc.body}})
			if _, err := ExtractBundle(h, blob); err == nil {
				t.Fatalf("expected ExtractBundle to reject %s", tc.name)
			}
		})
	}
}

func TestImportRejectsMismatchedSHA256(t *testing.T) {
	h := newFakeUnraidHost()
	kver := h.Kernel
	populateFakeRAMState(h, kver)

	bundle, sum, _, err := PackBundle(h, kver)
	if err != nil {
		t.Fatalf("PackBundle: %v", err)
	}
	corrupted := append([]byte(nil), bundle...)
	corrupted[len(corrupted)-1] ^= 0xff

	h2 := newFakeUnraidHost()
	h2.AddFileBytes("/tmp/bundle-"+kver+".tar.gz", corrupted, 0o644)
	h2.AddFile("/tmp/bundle-"+kver+".sha256", sum+"  bundle-"+kver+".tar.gz\n")

	if _, err := Import(context.Background(), h2, "/tmp/bundle-"+kver+".tar.gz", ImportOptions{}); err == nil {
		t.Fatalf("expected Import to reject corrupted bundle when SHA-256 differs")
	}
}

func TestBootNormalUpgradeCorruptionAndSkip(t *testing.T) {
	// Prepare flash artifacts from a configured host.
	src := newFakeUnraidHost()
	kver := src.Kernel
	populateFakeRAMState(src, kver)
	if _, err := Sync(context.Background(), src, SyncOptions{}); err != nil {
		t.Fatalf("Sync: %v", err)
	}

	cloneFlashToFreshBoot := func(kernel, cmdline string) *sys.FakeHost {
		boot := newFakeUnraidHost()
		boot.Kernel = kernel
		boot.ProcCmdline = cmdline
		boot.LookPaths["ldconfig"] = "/sbin/ldconfig"
		for p, data := range src.Files {
			if strings.HasPrefix(p, "/boot/") {
				boot.AddFileBytes(p, data, src.Modes[p])
			}
		}
		return boot
	}

	// 1. Normal boot: installs binary + symlinks, extracts bundle, runs depmod, ldconfig, rc.geforce-sriov start.
	t.Run("normal_boot", func(t *testing.T) {
		b := cloneFlashToFreshBoot(kver, "BOOT_IMAGE=/bzimage initrd=/bzroot")
		var out bytes.Buffer
		res, err := Boot(context.Background(), b, BootOptions{Out: &out})
		if err != nil {
			t.Fatalf("Boot failed: %v", err)
		}
		if res.Skipped || !res.Activated || res.Extracted == 0 {
			t.Fatalf("unexpected Boot result: %+v", res)
		}
		if fi, err := b.Stat("/usr/local/bin/geforce-sriov"); err != nil || fi.Mode().Perm() != 0o755 {
			t.Fatalf("binary not installed with 0755: err=%v", err)
		}
		for _, alias := range []string{"/usr/local/bin/gsriov", "/usr/local/bin/gs"} {
			if target, err := b.Readlink(alias); err != nil || target != "geforce-sriov" {
				t.Fatalf("symlink %s = %q (%v), want geforce-sriov", alias, target, err)
			}
		}
		if _, err := b.Stat(EmhttpStartedHookPath); err != nil {
			t.Fatalf("expected emhttp started hook restored: %v", err)
		}
		sawDepmod, sawLDConfig, sawRCStart := false, false, false
		for _, c := range b.Calls {
			switch {
			case c.Name == "depmod" && len(c.Args) == 2 && c.Args[0] == "-a" && c.Args[1] == kver:
				sawDepmod = true
			case c.Name == "ldconfig":
				sawLDConfig = true
			case c.Name == RCScriptPath && len(c.Args) == 1 && c.Args[0] == "start":
				sawRCStart = true
			}
		}
		if !sawDepmod || !sawLDConfig || !sawRCStart {
			t.Fatalf("missing expected boot calls (depmod=%v ldconfig=%v rcStart=%v) calls=%+v",
				sawDepmod, sawLDConfig, sawRCStart, b.Calls)
		}
	})

	// 2. Kernel upgrade (missing bundle for new kernel): logs warning and exits 0 cleanly!
	t.Run("kernel_upgrade_graceful_exit_0", func(t *testing.T) {
		b := cloneFlashToFreshBoot("6.12.99-Unraid", "BOOT_IMAGE=/bzimage")
		var out bytes.Buffer
		res, err := Boot(context.Background(), b, BootOptions{Out: &out})
		if err != nil {
			t.Fatalf("kernel upgrade boot must exit 0 cleanly, got error: %v", err)
		}
		if !res.Skipped || res.Activated {
			t.Fatalf("expected Skipped=true Activated=false on missing bundle, got %+v", res)
		}
		logBytes, err := b.ReadFile(BootLogPath)
		if err != nil || !strings.Contains(string(logBytes), "6.12.99-Unraid") {
			t.Fatalf("expected warning logged to %s, got %q (%v)", BootLogPath, logBytes, err)
		}
	})

	// 3. Corrupted bundle on flash: logs warning and exits 0 cleanly without extracting!
	t.Run("corrupted_bundle_graceful_exit_0", func(t *testing.T) {
		b := cloneFlashToFreshBoot(kver, "BOOT_IMAGE=/bzimage")
		b.AddFileBytes(BundlePath(kver), []byte("corrupted bytes"), 0o644)
		var out bytes.Buffer
		res, err := Boot(context.Background(), b, BootOptions{Out: &out})
		if err != nil {
			t.Fatalf("corrupted bundle boot must exit 0 cleanly, got error: %v", err)
		}
		if !res.Skipped || res.Activated {
			t.Fatalf("expected Skipped=true Activated=false on corrupted bundle, got %+v", res)
		}
		if _, err := b.Stat("/lib/modules/" + kver + "/updates/dkms/nvidia.ko"); err == nil {
			t.Fatalf("corrupted bundle must NOT be extracted")
		}
	})

	// 4. geforce_sriov.skip on /proc/cmdline: exits 0 immediately without touching RAM or running rc start.
	t.Run("kernel_skip_flag", func(t *testing.T) {
		b := cloneFlashToFreshBoot(kver, "BOOT_IMAGE=/bzimage initrd=/bzroot geforce_sriov.skip")
		var out bytes.Buffer
		res, err := Boot(context.Background(), b, BootOptions{Out: &out})
		if err != nil {
			t.Fatalf("Boot with skip failed: %v", err)
		}
		if !res.Skipped || res.Activated || len(b.Calls) != 0 {
			t.Fatalf("expected immediate skip with 0 exec calls, got res=%+v calls=%+v", res, b.Calls)
		}
	})
}

func TestGoScriptInsertBeforeEmhttpAndCleanRemoval(t *testing.T) {
	h := newFakeUnraidHost()
	origBytes, _ := h.ReadFile(GoScriptPath)

	changed, err := EnsureGoScriptBlock(h)
	if err != nil || !changed {
		t.Fatalf("EnsureGoScriptBlock = (%v, %v), want (true, nil)", changed, err)
	}
	after, _ := h.ReadFile(GoScriptPath)
	text := string(after)

	beginIdx := strings.Index(text, GoBlockBegin)
	endIdx := strings.Index(text, GoBlockEnd)
	emhttpIdx := strings.Index(text, "/usr/local/sbin/emhttp")
	customIdx := strings.Index(text, "/boot/config/custom.sh")
	if beginIdx < 0 || endIdx < beginIdx || emhttpIdx < 0 || customIdx < 0 {
		t.Fatalf("missing expected markers in /boot/config/go:\n%s", text)
	}
	if !(customIdx < beginIdx && endIdx < emhttpIdx) {
		t.Fatalf("expected managed block inserted immediately before emhttp after user lines:\n%s", text)
	}

	// Idempotent second call.
	changed2, err := EnsureGoScriptBlock(h)
	if err != nil || changed2 {
		t.Fatalf("second EnsureGoScriptBlock = (%v, %v), want (false, nil)", changed2, err)
	}

	// Uninstall strips block leaving original user content verbatim!
	if err := Uninstall(context.Background(), h, UninstallOptions{}); err != nil {
		t.Fatalf("Uninstall: %v", err)
	}
	restored, _ := h.ReadFile(GoScriptPath)
	if string(restored) != string(origBytes) {
		t.Fatalf("/boot/config/go after Uninstall differs from original:\ngot:\n%q\nwant:\n%q", string(restored), string(origBytes))
	}
}

func TestEmhttpStartedHookAndCustomLibvirtProtection(t *testing.T) {
	h := newFakeUnraidHost()

	// Before libvirt.img mounts /etc/libvirt: HandleEmhttpStarted is a clean no-op.
	var out bytes.Buffer
	if err := HandleEmhttpStarted(context.Background(), h, DefaultBinDir, &out, &out); err != nil {
		t.Fatalf("HandleEmhttpStarted without /etc/libvirt: %v", err)
	}
	if _, err := h.Stat(vm.LibvirtHookMainPath); err == nil {
		t.Fatalf("must not create libvirt hook before /etc/libvirt is mounted")
	}

	// Once /etc/libvirt is mounted and no hook exists: installs managed hook.
	_ = h.MkdirAll("/etc/libvirt/hooks", 0o755)
	if err := HandleEmhttpStarted(context.Background(), h, DefaultBinDir, &out, &out); err != nil {
		t.Fatalf("HandleEmhttpStarted with /etc/libvirt: %v", err)
	}
	data, err := h.ReadFile(vm.LibvirtHookMainPath)
	if err != nil || !strings.Contains(string(data), vm.LibvirtHookMarker) {
		t.Fatalf("expected managed libvirt hook installed, got %q (%v)", data, err)
	}

	// Never clobber a custom user /etc/libvirt/hooks/qemu!
	customHook := "#!/bin/sh\n# user custom hook\necho custom\n"
	h.AddFileBytes(vm.LibvirtHookMainPath, []byte(customHook), 0o755)
	out.Reset()
	if err := HandleEmhttpStarted(context.Background(), h, DefaultBinDir, &out, &out); err != nil {
		t.Fatalf("HandleEmhttpStarted with custom hook: %v", err)
	}
	after, _ := h.ReadFile(vm.LibvirtHookMainPath)
	if string(after) != customHook {
		t.Fatalf("custom libvirt hook was clobbered:\ngot:\n%s", after)
	}
	if !strings.Contains(out.String(), "was not modified") {
		t.Fatalf("expected note about preserving custom hook, got: %s", out.String())
	}
}

func TestDomainMediaDirAndReadOnlySyslinuxHint(t *testing.T) {
	h := newFakeUnraidHost()
	if got := ReadDomainMediaDir(h); got != DefaultUnraidISOs {
		t.Fatalf("default ReadDomainMediaDir = %q, want %q", got, DefaultUnraidISOs)
	}
	h.AddFile(DomainCfgPath, "SERVICE=\"enable\"\nMEDIADIR=\"/mnt/user/custom-isos/\"\n")
	if got := ReadDomainMediaDir(h); got != "/mnt/user/custom-isos" {
		t.Fatalf("parsed ReadDomainMediaDir = %q, want /mnt/user/custom-isos", got)
	}

	beforeSyslinux, _ := h.ReadFile(SyslinuxCfgPath)
	hint := InspectSyslinuxRescueHint(h)
	if !strings.Contains(hint, "geforce_sriov.skip") {
		t.Fatalf("expected geforce_sriov.skip in rescue hint, got %q", hint)
	}
	afterSyslinux, _ := h.ReadFile(SyslinuxCfgPath)
	if !bytes.Equal(beforeSyslinux, afterSyslinux) {
		t.Fatalf("syslinux.cfg must NEVER be mutated")
	}
}

func TestMakelessInstallAndDryRunBuild(t *testing.T) {
	h := newFakeUnraidHost()
	h.AddFileBytes("/tmp/release/build/geforce-sriov", []byte("STATIC_ELF"), 0o755)
	h.AddFileBytes("/tmp/release/hook/libgeforce_sriov.so", []byte("HOOK_ELF"), 0o755)
	h.AddFile("/tmp/release/kernel/geforce_sriov.c", "/* c */\n")
	h.AddFile("/tmp/release/include/gs_devices.h", "/* h */\n")
	h.AddFile("/tmp/release/guest-tools/iso.sha256", "deadbeef\n")
	h.AddFile("/tmp/release/config/config.example", "vfs=4\n")

	var out bytes.Buffer
	if err := Install(h, InstallOptions{SrcDir: "/tmp/release", Out: &out}); err != nil {
		t.Fatalf("Install failed: %v", err)
	}
	for _, p := range []string{
		"/usr/local/bin/geforce-sriov",
		FlashBinaryPath,
		DefaultHookPath,
		DefaultShareDir + "/kernel/geforce_sriov.c",
		DefaultShareDir + "/include/gs_devices.h",
		DefaultShareDir + "/guest-tools/iso.sha256",
		DefaultShareDir + "/config.example",
	} {
		if _, err := h.Stat(p); err != nil {
			t.Fatalf("expected installed file %s: %v", p, err)
		}
	}
	if fi, err := h.Lstat("/usr/local/bin/gsriov"); err != nil || fi.Mode()&fs.ModeSymlink == 0 {
		t.Fatalf("expected gsriov symlink installed")
	}

	// Dry-run Docker build command line check.
	h.LookPaths["docker"] = "/usr/bin/docker"
	h.AddFile("/tmp/bundle.zip", "ZIP")
	h.AddFile("/proc/config.gz", "CFG")
	out.Reset()
	res, err := Build(context.Background(), h, nil, BuildOptions{
		BundlePath: "/tmp/bundle.zip",
		DryRun:     true,
		Out:        &out,
	})
	if err != nil {
		t.Fatalf("Build --dry-run (docker) failed: %v", err)
	}
	if res.Mode != "docker" || !strings.Contains(out.String(), "_container-build") || !strings.Contains(out.String(), "/proc/config.gz:/in/config.gz:ro") {
		t.Fatalf("unexpected docker dry-run output:\n%s", out.String())
	}
}

func TestGoBlockUsesNonExecVFATCopyToRAM(t *testing.T) {
	block := RenderGoBlock()
	if strings.Contains(block, "[ -x /boot") {
		t.Fatalf("go block must NOT test -x on VFAT /boot:\n%s", block)
	}
	for _, want := range []string{
		"if [ -f " + FlashBinaryPath + " ]; then",
		"cp " + FlashBinaryPath + " /usr/local/bin/geforce-sriov",
		"chmod 0755 /usr/local/bin/geforce-sriov",
		"/usr/local/bin/geforce-sriov unraid boot >> " + BootLogPath + " 2>&1",
	} {
		if !strings.Contains(block, want) {
			t.Fatalf("go block missing %q:\n%s", want, block)
		}
	}
}

func TestResolveMakeLocalVersionAndContainerToolchain(t *testing.T) {
	// P0-4: Never double -Unraid when .config already has CONFIG_LOCALVERSION="-Unraid".
	if got := resolveMakeLocalVersion("6.12.24-Unraid", "CONFIG_LOCALVERSION=\"-Unraid\"\n"); got != "" {
		t.Fatalf("resolveMakeLocalVersion(matching) = %q, want empty", got)
	}
	if got := resolveMakeLocalVersion("6.12.24-Unraid", "CONFIG_LOCALVERSION=\"\"\n"); got != "-Unraid" {
		t.Fatalf("resolveMakeLocalVersion(empty cfg) = %q, want -Unraid", got)
	}
	if got := resolveMakeLocalVersion("6.12.24-Unraid-custom", "CONFIG_LOCALVERSION=\"-Unraid\"\n"); got != "-custom" {
		t.Fatalf("resolveMakeLocalVersion(prefix) = %q, want -custom", got)
	}

	// Verify prepareContainerKernelHeaders passes LOCALVERSION= (empty) when .config matches.
	h := newFakeUnraidHost()
	h.AddFile("/tmp/ksrc/linux-6.12.24/Makefile", "VERSION = 6\n")
	var makeCalls [][]string
	h.ExecEnvHandler = func(env []string, dir, name string, args []string) (sys.ExecResult, error) {
		if name == "gzip" {
			return sys.ExecResult{Stdout: "CONFIG_LOCALVERSION=\"-Unraid\"\n", ExitCode: 0}, nil
		}
		if name == "make" {
			makeCalls = append(makeCalls, append([]string(nil), args...))
			h.AddFile("/tmp/ksrc/linux-6.12.24/include/config/kernel.release", "6.12.24-Unraid\n")
		}
		return sys.ExecResult{ExitCode: 0}, nil
	}
	var out bytes.Buffer
	kdir, err := prepareContainerKernelHeaders(context.Background(), h, ContainerBuildOptions{
		Kernel:   "6.12.24-Unraid",
		ConfigGZ: "/in/config.gz",
		Out:      &out,
	})
	if err != nil || kdir != "/tmp/ksrc/linux-6.12.24" {
		t.Fatalf("prepareContainerKernelHeaders = (%q, %v)", kdir, err)
	}
	if len(makeCalls) != 2 {
		t.Fatalf("expected 2 make calls, got %v", makeCalls)
	}
	for _, mc := range makeCalls {
		joined := strings.Join(mc, " ")
		if strings.Contains(joined, "LOCALVERSION=-Unraid") {
			t.Fatalf("make must NOT duplicate LOCALVERSION=-Unraid: %v", mc)
		}
		if !strings.Contains(joined, "LOCALVERSION=") {
			t.Fatalf("expected explicit LOCALVERSION= in make args: %v", mc)
		}
	}

	// Verify kernel.release mismatch is caught immediately.
	hBad := newFakeUnraidHost()
	hBad.AddFile("/tmp/ksrc/linux-6.12.24/Makefile", "VERSION = 6\n")
	hBad.ExecEnvHandler = func(env []string, dir, name string, args []string) (sys.ExecResult, error) {
		if name == "gzip" {
			return sys.ExecResult{Stdout: "CONFIG_LOCALVERSION=\"-Unraid\"\n", ExitCode: 0}, nil
		}
		if name == "make" {
			hBad.AddFile("/tmp/ksrc/linux-6.12.24/include/config/kernel.release", "6.12.24-Unraid-Unraid\n")
		}
		return sys.ExecResult{ExitCode: 0}, nil
	}
	if _, err := prepareContainerKernelHeaders(context.Background(), hBad, ContainerBuildOptions{
		Kernel:   "6.12.24-Unraid",
		ConfigGZ: "/in/config.gz",
		Out:      &out,
	}); err == nil || !strings.Contains(err.Error(), "does not match") {
		t.Fatalf("expected kernel.release mismatch error, got: %v", err)
	}

	// P1-4: ensureContainerToolchain installs libdw-dev even when CLI tools are already installed.
	ht := newFakeUnraidHost()
	ht.LookPaths["apt-get"] = "/usr/bin/apt-get"
	for _, tool := range []string{"gcc", "make", "bc", "flex", "bison", "curl", "xz", "depmod", "patch"} {
		ht.LookPaths[tool] = "/usr/bin/" + tool
	}
	var aptInstallArgs []string
	ht.ExecEnvHandler = func(env []string, dir, name string, args []string) (sys.ExecResult, error) {
		if name == "apt-get" && len(args) > 0 && args[0] == "install" {
			aptInstallArgs = append([]string(nil), args...)
		}
		return sys.ExecResult{ExitCode: 0}, nil
	}
	if err := ensureContainerToolchain(context.Background(), ht, &out); err != nil {
		t.Fatalf("ensureContainerToolchain: %v", err)
	}
	if !strings.Contains(strings.Join(aptInstallArgs, " "), "libdw-dev") {
		t.Fatalf("expected libdw-dev in apt-get install args: %v", aptInstallArgs)
	}
}

func TestShareAssetsPersistedRestoredAcrossRebootAndRequiredByBuild(t *testing.T) {
	h := newFakeUnraidHost()
	h.AddFileBytes("/tmp/release/build/geforce-sriov", []byte("STATIC_ELF"), 0o755)
	h.AddFile("/tmp/release/kernel/geforce_sriov.c", "/* helper */\n")
	h.AddFile("/tmp/release/kernel-plm/main.c", "/* plm */\n")
	h.AddFile("/tmp/release/guest-tools/iso.sha256", "abc123\n")

	if err := Install(h, InstallOptions{SrcDir: "/tmp/release"}); err != nil {
		t.Fatalf("Install: %v", err)
	}
	if _, err := h.Stat(FlashShareArchivePath); err != nil {
		t.Fatalf("expected %s created by Install: %v", FlashShareArchivePath, err)
	}
	if _, err := h.Stat(FlashShareSHA256Path); err != nil {
		t.Fatalf("expected %s created by Install: %v", FlashShareSHA256Path, err)
	}

	// Simulate kernel-upgrade reboot into clean RAM (no kernel bundle for 6.12.99-Unraid!).
	// Boot must STILL restore /usr/local/share/geforce-sriov so `unraid build` works immediately!
	boot := newFakeUnraidHost()
	boot.Kernel = "6.12.99-Unraid"
	boot.ProcCmdline = "BOOT_IMAGE=/bzimage"
	for p, data := range h.Files {
		if strings.HasPrefix(p, "/boot/") {
			boot.AddFileBytes(p, data, h.Modes[p])
		}
	}
	res, err := Boot(context.Background(), boot, BootOptions{})
	if err != nil || !res.Skipped {
		t.Fatalf("kernel-upgrade Boot = (%+v, %v), want Skipped=true err=nil", res, err)
	}
	if data, err := boot.ReadFile(DefaultShareDir + "/kernel/geforce_sriov.c"); err != nil || string(data) != "/* helper */\n" {
		t.Fatalf("expected share assets restored on reboot before bundle check, got %q (%v)", data, err)
	}
	if _, err := boot.Stat(DefaultShareDir + "/guest-tools/iso.sha256"); err != nil {
		t.Fatalf("expected guest-tools restored on reboot: %v", err)
	}

	// Build MUST return a clear error (never silently skip helpers!) when srcDir is missing.
	noSrc := newFakeUnraidHost()
	noSrc.AddFile("/tmp/bundle.zip", "ZIP")
	if _, err := Build(context.Background(), noSrc, nil, BuildOptions{BundlePath: "/tmp/bundle.zip"}); err == nil || !strings.Contains(err.Error(), "helper source") {
		t.Fatalf("expected explicit error when helper sources missing, got: %v", err)
	}
}

func TestBundleContentsExclusionsSetuidAndFastStatus(t *testing.T) {
	h := newFakeUnraidHost()
	kver := h.Kernel
	populateFakeRAMState(h, kver)

	// P1-1: libnvidia-vgxcfg.so* and libnvidia-fmdrv.so* must be included.
	h.AddFileBytes("/usr/lib64/libnvidia-vgxcfg.so.580.196.09", []byte("VGXCFG"), 0o755)
	h.AddSymlink("/usr/lib64/libnvidia-vgxcfg.so", "libnvidia-vgxcfg.so.580.196.09")
	h.AddFileBytes("/usr/lib64/libnvidia-fmdrv.so.620.70.04", []byte("FMDRV"), 0o755)
	h.AddSymlink("/usr/lib64/libnvidia-fmdrv.so.1", "libnvidia-fmdrv.so.620.70.04")

	// P2-4: /var/lib/geforce-sriov/stock/<kver>/ must be excluded.
	h.AddFileBytes("/var/lib/geforce-sriov/stock/"+kver+"/580.196.09/nvidia.ko", []byte("HUGE_STOCK_KO"), 0o644)

	// P2-5: setuid mode 04755 on nvidia-modprobe must survive PackBundle -> ExtractBundle.
	h.AddFileBytes("/usr/bin/nvidia-modprobe", []byte("MODPROBE_BIN"), fs.ModeSetuid|0o755)

	res, err := Sync(context.Background(), h, SyncOptions{})
	if err != nil {
		t.Fatalf("Sync: %v", err)
	}
	if _, err := h.Stat(BundleManifestPath(kver)); err != nil {
		t.Fatalf("expected fast manifest %s written by Sync: %v", BundleManifestPath(kver), err)
	}

	bundleBytes, _ := h.ReadFile(BundlePath(kver))
	clean := newFakeUnraidHost()
	if _, err := ExtractBundle(clean, bundleBytes); err != nil {
		t.Fatalf("ExtractBundle: %v", err)
	}

	// Assert P1-1 included.
	if _, err := clean.Stat("/usr/lib64/libnvidia-vgxcfg.so.580.196.09"); err != nil {
		t.Fatalf("libnvidia-vgxcfg.so.* missing from bundle: %v", err)
	}
	if _, err := clean.Lstat("/usr/lib64/libnvidia-vgxcfg.so"); err != nil {
		t.Fatalf("libnvidia-vgxcfg.so symlink missing from bundle: %v", err)
	}
	if _, err := clean.Stat("/usr/lib64/libnvidia-fmdrv.so.620.70.04"); err != nil {
		t.Fatalf("libnvidia-fmdrv.so.* missing from bundle: %v", err)
	}

	// Assert P2-4 stock excluded.
	if _, err := clean.Stat("/var/lib/geforce-sriov/stock/" + kver + "/580.196.09/nvidia.ko"); err == nil {
		t.Fatalf("stock/<kver>/nvidia.ko must NOT be packed into flash bundle")
	}

	// Assert P2-5 setuid preserved on FakeHost and real filesystem.
	fi, err := clean.Stat("/usr/bin/nvidia-modprobe")
	if err != nil {
		t.Fatalf("nvidia-modprobe missing after extract: %v", err)
	}
	if fi.Mode()&fs.ModeSetuid == 0 || fi.Mode().Perm() != 0o755 {
		t.Fatalf("expected setuid 04755 on nvidia-modprobe, got mode=%v", fi.Mode())
	}

	realDir := t.TempDir()
	realHost := sys.NewRealHost("", realDir)
	if _, err := ExtractBundle(realHost, bundleBytes); err != nil {
		t.Fatalf("ExtractBundle(RealHost): %v", err)
	}
	rfi, err := os.Stat(filepath.Join(realDir, "usr", "bin", "nvidia-modprobe"))
	if err != nil || rfi.Mode()&fs.ModeSetuid == 0 || rfi.Mode().Perm() != 0o755 {
		t.Fatalf("expected real filesystem setuid 04755 on nvidia-modprobe, got mode=%v err=%v", rfi.Mode(), err)
	}

	// Assert P2-2 fast CheckStatus reports in_sync=true, then flips false on drift.
	st := CheckStatus(h)
	if !st.BundlePresent || !st.BundleSHAValid || !st.BundleInSync || st.NeedsSync() {
		t.Fatalf("expected clean synced status after Sync, got %+v", st)
	}
	h.AddFile(config.DriverBuildPath, "kernel="+kver+"\ndriver_version=620.70.04\n")
	stDrift := CheckStatus(h)
	if stDrift.BundleInSync || !stDrift.NeedsSync() {
		t.Fatalf("expected BundleInSync=false after RAM file change, got %+v", stDrift)
	}
	_ = res
}

func TestSyncRefusesEmptyOrMissingNvidiaModule(t *testing.T) {
	h := newFakeUnraidHost()
	if _, err := Sync(context.Background(), h, SyncOptions{DryRun: true}); err == nil || !strings.Contains(err.Error(), "unraid build") {
		t.Fatalf("expected Sync --dry-run on unbuilt host to refuse cleanly, got: %v", err)
	}
	if _, err := Sync(context.Background(), h, SyncOptions{}); err == nil || !strings.Contains(err.Error(), "nvidia.ko") {
		t.Fatalf("expected Sync on unbuilt host to refuse cleanly, got: %v", err)
	}
	if _, err := h.Stat(BundlePath(h.Kernel)); err == nil {
		t.Fatalf("refused Sync must not create empty flash bundle")
	}
}

func TestBuildInDockerAbsolutizesRelativePaths(t *testing.T) {
	dir := t.TempDir()
	origWD, err := os.Getwd()
	if err != nil {
		t.Fatalf("Getwd: %v", err)
	}
	if err := os.Chdir(dir); err != nil {
		t.Fatalf("Chdir: %v", err)
	}
	t.Cleanup(func() { _ = os.Chdir(origWD) })

	if err := os.WriteFile(filepath.Join(dir, "bundle.zip"), []byte("ZIP"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "src", "kernel"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "src", "kernel", "geforce_sriov.c"), []byte("/* c */\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "bin", "geforce-sriov"), []byte("BIN"), 0o755); err != nil {
		t.Fatal(err)
	}

	h := sys.NewRealHost("", dir)
	// Wrap RealHost with a FakeHost only if docker missing; use FakeHost with matching relative files if docker not needed.
	fh := newFakeUnraidHost()
	fh.LookPaths["docker"] = "/usr/bin/docker"
	fh.AddFile("./bundle.zip", "ZIP")
	fh.AddFile("./src/kernel/geforce_sriov.c", "/* c */\n")
	fh.AddFileBytes("/usr/local/bin/geforce-sriov", []byte("BIN"), 0o755)
	fh.AddFile("/usr/src/linux-"+fh.Kernel+"/.config", "CONFIG_LOCALVERSION=\"-Unraid\"\n")
	_ = h

	var out bytes.Buffer
	res, err := Build(context.Background(), fh, nil, BuildOptions{
		BundlePath: "./bundle.zip",
		SrcDir:     "./src",
		WorkDir:    "./out",
		DryRun:     true,
		Out:        &out,
	})
	if err != nil {
		t.Fatalf("Build --dry-run with relative paths failed: %v", err)
	}
	if !filepath.IsAbs(res.BundlePath) {
		t.Fatalf("expected absolute BundlePath, got %q", res.BundlePath)
	}
	cmdLine := out.String()
	for _, rel := range []string{"-v ./bundle.zip:", "-v ./src:", "-v ./out:"} {
		if strings.Contains(cmdLine, rel) {
			t.Fatalf("docker args must not contain relative bind mount %q:\n%s", rel, cmdLine)
		}
	}
	if !strings.Contains(cmdLine, filepath.Join(dir, "bundle.zip")+":/in/bundle.zip:ro") ||
		!strings.Contains(cmdLine, filepath.Join(dir, "src")+":/in/src:ro") ||
		!strings.Contains(cmdLine, filepath.Join(dir, "out")+":/out:rw") {
		t.Fatalf("expected absolutized docker bind paths for %s, got:\n%s", dir, cmdLine)
	}
}

func TestEnsureDynamicLinkerConfSlackwareAndMultiarch(t *testing.T) {
	// 1. Legacy multiarch libs on Slackware64 (/etc/ld.so.conf without ld.so.conf.d) -> appends path.
	h := newFakeUnraidHost()
	h.AddFile("/etc/ld.so.conf", "/lib64\n/usr/lib64\n")
	h.AddFile("/usr/lib/x86_64-linux-gnu/libnvidia-ml.so.1", "LIB")
	ensureDynamicLinkerConf(h)
	got, _ := h.ReadFile("/etc/ld.so.conf")
	if !strings.Contains(string(got), "/usr/lib/x86_64-linux-gnu") {
		t.Fatalf("expected /usr/lib/x86_64-linux-gnu appended to /etc/ld.so.conf, got:\n%s", got)
	}

	// 2. Native /usr/lib64 lib present -> leaves /etc/ld.so.conf untouched.
	h2 := newFakeUnraidHost()
	h2.AddFile("/etc/ld.so.conf", "/lib64\n/usr/lib64\n")
	h2.AddFile("/usr/lib64/libnvidia-ml.so.1", "LIB64")
	ensureDynamicLinkerConf(h2)
	got2, _ := h2.ReadFile("/etc/ld.so.conf")
	if string(got2) != "/lib64\n/usr/lib64\n" {
		t.Fatalf("expected /etc/ld.so.conf untouched when /usr/lib64 has libnvidia-ml.so.1, got:\n%s", got2)
	}
}

func TestBuildInDockerKernelConfigPriorityAndFailFast(t *testing.T) {
	setupHost := func() *sys.FakeHost {
		h := newFakeUnraidHost()
		h.LookPaths["docker"] = "/usr/bin/docker"
		h.AddFile("/tmp/bundle.zip", "ZIP")
		h.AddFile(DefaultShareDir+"/kernel/geforce_sriov.c", "/* c */\n")
		h.AddFileBytes("/usr/local/bin/geforce-sriov", []byte("STATIC"), 0o755)
		return h
	}

	// 1. Fail fast when NO kernel config exists (never silently fall back to upstream defconfig!).
	t.Run("fail_fast_no_config", func(t *testing.T) {
		h := setupHost()
		var out bytes.Buffer
		_, err := Build(context.Background(), h, nil, BuildOptions{
			BundlePath: "/tmp/bundle.zip",
			DryRun:     true,
			Out:        &out,
		})
		if err == nil {
			t.Fatalf("expected error when no kernel config exists, got nil (out=%s)", out.String())
		}
		for _, want := range []string{"/proc/config.gz", "/usr/src/linux-6.12.24-Unraid/.config", "/lib/modules/6.12.24-Unraid/build/.config"} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("error should mention %q, got: %v", want, err)
			}
		}
	})

	// 2. Priority 2: Unraid 7.1.4 layout (no /proc/config.gz; real .config + System.map + modules.symbols).
	t.Run("unraid_usr_src_config_and_symvers_inputs", func(t *testing.T) {
		h := setupHost()
		h.AddFile("/usr/src/linux-6.12.24-Unraid/.config", "CONFIG_LOCALVERSION=\"-Unraid\"\n")
		h.AddFile("/usr/src/linux-6.12.24-Unraid/System.map", "ffffffff81000000 T _text\n")
		h.AddFile("/lib/modules/6.12.24-Unraid/modules.symbols", "alias symbol:mdev_register_parent mdev\n")
		var out bytes.Buffer
		res, err := Build(context.Background(), h, nil, BuildOptions{
			BundlePath: "/tmp/bundle.zip",
			DryRun:     true,
			Out:        &out,
		})
		if err != nil || res.Mode != "docker" {
			t.Fatalf("Build --dry-run failed: res=%+v err=%v", res, err)
		}
		cmdLine := out.String()
		for _, want := range []string{
			"-v /usr/src/linux-6.12.24-Unraid/.config:/in/kernel.config:ro",
			"-v /usr/src/linux-6.12.24-Unraid/System.map:/in/System.map:ro",
			"-v /lib/modules/6.12.24-Unraid/modules.symbols:/in/modules.symbols:ro",
			"--config-file /in/kernel.config",
			"--system-map /in/System.map",
			"--modules-symbols /in/modules.symbols",
		} {
			if !strings.Contains(cmdLine, want) {
				t.Fatalf("docker dry-run missing %q:\n%s", want, cmdLine)
			}
		}
		if strings.Contains(cmdLine, "--config-gz") {
			t.Fatalf("docker dry-run should not pass --config-gz when plain .config used:\n%s", cmdLine)
		}
	})

	// 3. Priority 3: /lib/modules/<kver>/build/.config fallback when /proc/config.gz and /usr/src/... absent.
	t.Run("lib_modules_build_config_fallback", func(t *testing.T) {
		h := setupHost()
		h.AddFile("/lib/modules/6.12.24-Unraid/build/.config", "CONFIG_LOCALVERSION=\"-Unraid\"\n")
		var out bytes.Buffer
		_, err := Build(context.Background(), h, nil, BuildOptions{
			BundlePath: "/tmp/bundle.zip",
			DryRun:     true,
			Out:        &out,
		})
		if err != nil {
			t.Fatalf("Build --dry-run failed: %v", err)
		}
		cmdLine := out.String()
		if !strings.Contains(cmdLine, "/lib/modules/6.12.24-Unraid/build/.config:/in/kernel.config:ro") ||
			!strings.Contains(cmdLine, "--config-file /in/kernel.config") {
			t.Fatalf("expected /lib/modules/<kver>/build/.config bind mount:\n%s", cmdLine)
		}
	})

	// 4. Priority 1: /proc/config.gz wins when both /proc/config.gz and /usr/src/.../.config exist.
	t.Run("proc_config_gz_highest_priority", func(t *testing.T) {
		h := setupHost()
		h.AddFile("/proc/config.gz", "GZ")
		h.AddFile("/usr/src/linux-6.12.24-Unraid/.config", "PLAIN")
		var out bytes.Buffer
		_, err := Build(context.Background(), h, nil, BuildOptions{
			BundlePath: "/tmp/bundle.zip",
			DryRun:     true,
			Out:        &out,
		})
		if err != nil {
			t.Fatalf("Build --dry-run failed: %v", err)
		}
		cmdLine := out.String()
		if !strings.Contains(cmdLine, "/proc/config.gz:/in/config.gz:ro") ||
			!strings.Contains(cmdLine, "--config-gz /in/config.gz") {
			t.Fatalf("expected /proc/config.gz to take priority:\n%s", cmdLine)
		}
	})
}

func TestSynthesizeModuleSymversAndContainerHeaderPrep(t *testing.T) {
	sampleSystemMap := strings.Join([]string{
		"ffffffff81000000 T _text",
		"000000001234abcd A __crc_printk",
		"ffffffff82a00000 R __start___ksymtab",
		"ffffffff82a00000 r __ksymtab_printk",
		"ffffffff82a0000c r __ksymtab_pci_find_host_bridge",
		"ffffffff82a00018 R __stop___ksymtab",
		"ffffffff82b00000 R __start___ksymtab_gpl",
		"ffffffff82b00000 r __ksymtab_close_fd",
		"ffffffff82b0000c r __ksymtab_follow_pte",
		"ffffffff82b00018 R __stop___ksymtab_gpl",
		"ffffffff82c00000 r __ksymtab_strings",
	}, "\n") + "\n"

	sampleModulesSymbols := strings.Join([]string{
		"# Aliases for symbols, used by symbol_request().",
		"alias symbol:mdev_register_parent mdev",
		"alias symbol:vfio_register_group_dev vfio",
		"alias symbol:close_fd bogus_mod", // already exported by vmlinux; must not override vmlinux
	}, "\n") + "\n"

	got, count := SynthesizeModuleSymvers(sampleSystemMap, sampleModulesSymbols)
	if count != 6 {
		t.Fatalf("SynthesizeModuleSymvers count = %d, want 6:\n%s", count, got)
	}

	wantLines := []string{
		"0x00000000\tclose_fd\tvmlinux\tEXPORT_SYMBOL_GPL\t",
		"0x00000000\tfollow_pte\tvmlinux\tEXPORT_SYMBOL_GPL\t",
		"0x00000000\tmdev_register_parent\tmdev\tEXPORT_SYMBOL\t",
		"0x00000000\tpci_find_host_bridge\tvmlinux\tEXPORT_SYMBOL\t",
		"0x1234abcd\tprintk\tvmlinux\tEXPORT_SYMBOL\t",
		"0x00000000\tvfio_register_group_dev\tvfio\tEXPORT_SYMBOL\t",
	}
	if !strings.HasSuffix(got, "\n") {
		t.Fatalf("SynthesizeModuleSymvers output missing trailing newline:\n%q", got)
	}
	gotLines := strings.Split(strings.TrimSuffix(got, "\n"), "\n")
	if len(gotLines) != len(wantLines) {
		t.Fatalf("got %d lines, want %d:\n%s", len(gotLines), len(wantLines), got)
	}
	for i := range wantLines {
		if strings.Count(gotLines[i], "\t") != 4 {
			t.Fatalf("line %d = %q has %d tabs, want 4 (5 columns for Linux 6.12 modpost read_dump())", i, gotLines[i], strings.Count(gotLines[i], "\t"))
		}
		if gotLines[i] != wantLines[i] {
			t.Fatalf("line %d = %q, want %q", i, gotLines[i], wantLines[i])
		}
	}
	if strings.Contains(got, "__ksymtab_strings") || strings.Contains(got, "strings\t") {
		t.Fatalf("__ksymtab_strings must not be emitted into Module.symvers:\n%s", got)
	}

	// Verify prepareContainerKernelHeaders writes plain .config, synthesizes Module.symvers,
	// and refuses to silently fall back to upstream defconfig when no config is supplied.
	t.Run("prepare_writes_plain_config_and_symvers", func(t *testing.T) {
		h := newFakeUnraidHost()
		h.AddFile("/tmp/ksrc/linux-6.12.24/Makefile", "VERSION = 6\n")
		h.AddFile("/in/kernel.config", "CONFIG_LOCALVERSION=\"-Unraid\"\nCONFIG_VFIO_MDEV=m\n")
		h.AddFile("/in/System.map", sampleSystemMap)
		h.AddFile("/in/modules.symbols", sampleModulesSymbols)
		h.ExecEnvHandler = func(env []string, dir, name string, args []string) (sys.ExecResult, error) {
			if name == "make" {
				h.AddFile("/tmp/ksrc/linux-6.12.24/include/config/kernel.release", "6.12.24-Unraid\n")
			}
			return sys.ExecResult{ExitCode: 0}, nil
		}
		var out bytes.Buffer
		kdir, err := prepareContainerKernelHeaders(context.Background(), h, ContainerBuildOptions{
			Kernel:         "6.12.24-Unraid",
			ConfigFile:     "/in/kernel.config",
			SystemMap:      "/in/System.map",
			ModulesSymbols: "/in/modules.symbols",
			Out:            &out,
		})
		if err != nil {
			t.Fatalf("prepareContainerKernelHeaders failed: %v", err)
		}
		symData, err := h.ReadFile(filepath.Join(kdir, "Module.symvers"))
		if err != nil {
			t.Fatalf("expected synthesized Module.symvers in %s: %v", kdir, err)
		}
		if !strings.Contains(string(symData), "0x00000000\tclose_fd\tvmlinux\tEXPORT_SYMBOL_GPL\t\n") {
			t.Fatalf("Module.symvers missing close_fd GPL entry:\n%s", symData)
		}
		for idx, line := range strings.Split(string(symData), "\n") {
			if line == "" {
				continue
			}
			if strings.Count(line, "\t") != 4 {
				t.Fatalf("prepared Module.symvers line %d = %q has %d tabs, want 4", idx, line, strings.Count(line, "\t"))
			}
		}
		if !strings.Contains(out.String(), "Synthesized "+filepath.Join(kdir, "Module.symvers")+" (6 exported symbols).") {
			t.Fatalf("expected synthesis summary log, got:\n%s", out.String())
		}
	})

	t.Run("prepare_refuses_missing_config", func(t *testing.T) {
		h := newFakeUnraidHost()
		h.AddFile("/tmp/ksrc/linux-6.12.24/Makefile", "VERSION = 6\n")
		var out bytes.Buffer
		_, err := prepareContainerKernelHeaders(context.Background(), h, ContainerBuildOptions{
			Kernel: "6.12.24-Unraid",
			Out:    &out,
		})
		if err == nil || !strings.Contains(err.Error(), "defconfig") {
			t.Fatalf("expected error refusing upstream defconfig fallback, got: %v", err)
		}
	})

	t.Run("prepare_autodetects_gzip_in_config_file", func(t *testing.T) {
		var gzBuf bytes.Buffer
		gw := gzip.NewWriter(&gzBuf)
		_, _ = gw.Write([]byte("CONFIG_LOCALVERSION=\"-Unraid\"\nCONFIG_VFIO_MDEV=m\n"))
		_ = gw.Close()

		h := newFakeUnraidHost()
		h.AddFile("/tmp/ksrc/linux-6.12.24/Makefile", "VERSION = 6\n")
		h.AddFileBytes("/in/kernel.config", gzBuf.Bytes(), 0o644)
		h.ExecEnvHandler = func(env []string, dir, name string, args []string) (sys.ExecResult, error) {
			if name == "make" {
				h.AddFile("/tmp/ksrc/linux-6.12.24/include/config/kernel.release", "6.12.24-Unraid\n")
			}
			return sys.ExecResult{ExitCode: 0}, nil
		}
		var out bytes.Buffer
		kdir, err := prepareContainerKernelHeaders(context.Background(), h, ContainerBuildOptions{
			Kernel:     "6.12.24-Unraid",
			ConfigFile: "/in/kernel.config",
			Out:        &out,
		})
		if err != nil {
			t.Fatalf("prepareContainerKernelHeaders(gzip in --config-file) failed: %v", err)
		}
		cfgWritten, err := h.ReadFile(filepath.Join(kdir, ".config"))
		if err != nil || !strings.Contains(string(cfgWritten), "CONFIG_VFIO_MDEV=m") {
			t.Fatalf("expected decompressed .config written, got %q (%v)", cfgWritten, err)
		}
	})
}

func TestPrebuiltGuestISOPersistRestoreEmhttpAndUninstall(t *testing.T) {
	h := newFakeUnraidHost()
	h.AddFileBytes("/tmp/release/build/geforce-sriov", []byte("STATIC_ELF"), 0o755)
	h.AddFile("/tmp/release/kernel/geforce_sriov.c", "/* helper */\n")
	h.AddFile("/tmp/release/guest-tools/iso.sha256", "deadbeef\n")
	isoBytes := []byte("PREBUILT_ISO_CONTENT_064")
	h.AddFileBytes("/tmp/release/geforce-sriov-guest-tools-0.6.4.iso", isoBytes, 0o644)

	var out bytes.Buffer
	if err := Install(h, InstallOptions{SrcDir: "/tmp/release", Out: &out}); err != nil {
		t.Fatalf("Install failed: %v", err)
	}

	ramISO := DefaultShareDir + "/geforce-sriov-guest-tools-0.6.4.iso"
	flashISO := FlashPluginDir + "/geforce-sriov-guest-tools-0.6.4.iso"
	if got, err := h.ReadFile(ramISO); err != nil || !bytes.Equal(got, isoBytes) {
		t.Fatalf("expected prebuilt ISO in RAM share %s, got %q (%v)", ramISO, got, err)
	}
	if got, err := h.ReadFile(flashISO); err != nil || !bytes.Equal(got, isoBytes) {
		t.Fatalf("expected prebuilt ISO persisted on flash %s, got %q (%v)", flashISO, got, err)
	}

	// Verify share.tar.gz does NOT duplicate the .iso file.
	shareTar, err := h.ReadFile(FlashShareArchivePath)
	if err != nil {
		t.Fatalf("read share.tar.gz: %v", err)
	}
	gr, err := gzip.NewReader(bytes.NewReader(shareTar))
	if err != nil {
		t.Fatalf("open share.tar.gz: %v", err)
	}
	tr := tar.NewReader(gr)
	for {
		hdr, err := tr.Next()
		if err != nil {
			break
		}
		if strings.HasSuffix(hdr.Name, ".iso") {
			t.Fatalf("share.tar.gz must not duplicate prebuilt ISO %q", hdr.Name)
		}
	}
	_ = gr.Close()

	// Simulate reboot into clean RAM: unraid boot must restore prebuilt ISO into /usr/local/share/geforce-sriov/.
	boot := newFakeUnraidHost()
	for p, data := range h.Files {
		if strings.HasPrefix(p, "/boot/") {
			boot.AddFileBytes(p, data, h.Modes[p])
		}
	}
	if _, err := Boot(context.Background(), boot, BootOptions{}); err != nil {
		t.Fatalf("Boot failed: %v", err)
	}
	if got, err := boot.ReadFile(ramISO); err != nil || !bytes.Equal(got, isoBytes) {
		t.Fatalf("expected Boot to restore prebuilt ISO to %s, got %q (%v)", ramISO, got, err)
	}

	// Without xorriso/genisoimage on stock Unraid, vm.BuildGuestISO falls back to the prebuilt ISO!
	_ = boot.MkdirAll("/mnt/user/isos", 0o755)
	built, err := vm.BuildGuestISO(context.Background(), boot, config.Default(), vm.BuildISOOpts{})
	if err != nil {
		t.Fatalf("vm.BuildGuestISO fallback to prebuilt ISO failed: %v", err)
	}
	if built.Tool != "prebuilt" || built.Location.Path != "/mnt/user/isos/geforce-sriov-guest-tools.iso" {
		t.Fatalf("unexpected prebuilt ISO result: %+v", built)
	}
	if got, err := boot.ReadFile(built.Location.Path); err != nil || !bytes.Equal(got, isoBytes) {
		t.Fatalf("expected prebuilt ISO copied to %s, got %q (%v)", built.Location.Path, got, err)
	}

	// Emhttp started hook stages prebuilt ISO when MEDIADIR exists and ISO is absent,
	// without clobbering an existing combined ISO.
	_ = boot.Remove(built.Location.Path)
	_ = boot.MkdirAll("/etc/libvirt/hooks", 0o755)
	out.Reset()
	if err := HandleEmhttpStarted(context.Background(), boot, DefaultBinDir, &out, &out); err != nil {
		t.Fatalf("HandleEmhttpStarted failed: %v", err)
	}
	if got, err := boot.ReadFile(built.Location.Path); err != nil || !bytes.Equal(got, isoBytes) {
		t.Fatalf("expected HandleEmhttpStarted to stage prebuilt ISO to %s, got %q (%v)", built.Location.Path, got, err)
	}

	// Uninstall cleans up both flash ISO and restored RAM share ISO.
	if err := Uninstall(context.Background(), boot, UninstallOptions{}); err != nil {
		t.Fatalf("Uninstall failed: %v", err)
	}
	if _, err := boot.Stat(flashISO); err == nil {
		t.Fatalf("expected flash prebuilt ISO %s removed on Uninstall", flashISO)
	}
	if _, err := boot.Stat(ramISO); err == nil {
		t.Fatalf("expected RAM share prebuilt ISO %s removed on Uninstall", ramISO)
	}
}

func TestBootLogNoDuplicateWhenStdoutIsBootLog(t *testing.T) {
	// Simulate /boot/config/go running:
	//   geforce-sriov unraid boot >> /var/log/geforce-sriov-boot.log 2>&1
	// where stdout is ALREADY redirected to BootLogPath. Each log line must appear ONCE!
	root := t.TempDir()
	h := sys.NewRealHost("", root)
	if err := os.MkdirAll(filepath.Join(root, "var", "log"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "boot", "config", "plugins", "geforce-sriov"), 0o755); err != nil {
		t.Fatal(err)
	}

	logPath := filepath.Join(root, "var", "log", "geforce-sriov-boot.log")
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		t.Fatal(err)
	}

	_, err = Boot(context.Background(), h, BootOptions{
		SkipActivate: true,
		Out:          logFile,
		ErrOut:       logFile,
	})
	_ = logFile.Close()
	if err != nil {
		t.Fatalf("Boot failed: %v", err)
	}

	raw, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read boot log: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) == 0 || lines[0] == "" {
		t.Fatalf("expected non-empty boot log")
	}
	seen := make(map[string]int)
	for _, line := range lines {
		seen[line]++
		if seen[line] > 1 {
			t.Fatalf("duplicate log line in %s (count=%d): %q\nfull log:\n%s", BootLogPath, seen[line], line, string(raw))
		}
	}

	// Interactive invocation (stdout is a buffer, NOT BootLogPath) must still append each line ONCE.
	h2 := newFakeUnraidHost()
	h2.Kernel = "6.12.99-Unraid"
	var termOut bytes.Buffer
	if _, err := Boot(context.Background(), h2, BootOptions{Out: &termOut}); err != nil {
		t.Fatalf("interactive Boot failed: %v", err)
	}
	bootLogBytes, err := h2.ReadFile(BootLogPath)
	if err != nil {
		t.Fatalf("expected interactive Boot to write %s: %v", BootLogPath, err)
	}
	if string(bootLogBytes) != termOut.String() {
		t.Fatalf("interactive boot log differs from stdout:\nlog:\n%s\nstdout:\n%s", bootLogBytes, termOut.String())
	}
}

func TestUnraidStatusHintBeforeAndAfterBuild(t *testing.T) {
	// Right after `unraid install` (binary present, NO bundle on flash yet):
	// status must suggest `unraid build` / `unraid import`, NOT `unraid sync`.
	h := newFakeUnraidHost()
	h.AddFileBytes(FlashBinaryPath, []byte("STATIC"), 0o755)
	var out, errOut bytes.Buffer
	rc := RunCommand(context.Background(), h, nil, []string{"status"}, &out, &errOut)
	if rc != exitOK {
		t.Fatalf("unraid status rc=%d err=%s", rc, errOut.String())
	}
	txt := out.String()
	if !strings.Contains(txt, "geforce-sriov unraid build") || !strings.Contains(txt, "geforce-sriov unraid import") {
		t.Fatalf("expected unraid build/import hint when no flash bundle exists, got:\n%s", txt)
	}
	if strings.Contains(txt, "Run: geforce-sriov unraid sync") {
		t.Fatalf("must not suggest 'unraid sync' before any bundle exists, got:\n%s", txt)
	}

	// After bundle exists on flash, if RAM config drifts out of sync -> suggest `unraid sync`.
	populateFakeRAMState(h, h.Kernel)
	if _, err := Sync(context.Background(), h, SyncOptions{}); err != nil {
		t.Fatalf("Sync: %v", err)
	}
	h.AddFile(config.DefaultConfigPath, "bdfs=0000:01:00.0\nvfs=2\n")
	out.Reset()
	errOut.Reset()
	rc = RunCommand(context.Background(), h, nil, []string{"status"}, &out, &errOut)
	if rc != exitOK {
		t.Fatalf("unraid status after drift rc=%d err=%s", rc, errOut.String())
	}
	if !strings.Contains(out.String(), "Run: geforce-sriov unraid sync") {
		t.Fatalf("expected unraid sync hint when bundle exists and config drifted, got:\n%s", out.String())
	}
}

func TestAuditFix2_Unraid_ModprobeDisplaySync_AllowedBundleFilter_TempWorkDirCleanup(t *testing.T) {
	ctx := context.Background()

	t.Run("modprobe_display_conf_synced_restored_checked_and_uninstalled", func(t *testing.T) {
		h := newFakeUnraidHost()
		populateFakeRAMState(h, h.Kernel)
		displayContent := "options nvidia_modeset gpu_allow=0000:01:00.0\noptions nvidia_drm modeset=1 fbdev=0 gpu_allow=0000:01:00.0\n"
		h.AddFile(driver.ModprobeDisplayPath, displayContent)

		if _, err := Sync(ctx, h, SyncOptions{}); err != nil {
			t.Fatalf("Sync: %v", err)
		}
		flashDisplay := filepath.Join(FlashModprobeDir, filepath.Base(driver.ModprobeDisplayPath))
		gotFlash, err := h.ReadFile(flashDisplay)
		if err != nil || string(gotFlash) != displayContent {
			t.Fatalf("Sync did not mirror %s to %s: got=%q err=%v", driver.ModprobeDisplayPath, flashDisplay, string(gotFlash), err)
		}

		// Drift in RAM geforce-sriov.conf must be detected by CheckStatus.
		h.AddFile(driver.ModprobeDisplayPath, "options nvidia_drm modeset=1 fbdev=1\n")
		if st := CheckStatus(h); st.ModprobeInSync {
			t.Fatalf("CheckStatus missed drift in %s", driver.ModprobeDisplayPath)
		}

		// restoreModprobeFromFlash must restore geforce-sriov.conf into RAM.
		_ = h.Remove(driver.ModprobeDisplayPath)
		restoreModprobeFromFlash(h)
		gotRAM, err := h.ReadFile(driver.ModprobeDisplayPath)
		if err != nil || string(gotRAM) != displayContent {
			t.Fatalf("restoreModprobeFromFlash did not restore %s: got=%q err=%v", driver.ModprobeDisplayPath, string(gotRAM), err)
		}

		// Uninstall must delete /boot/config/modprobe.d/geforce-sriov.conf.
		var out bytes.Buffer
		if err := Uninstall(ctx, h, UninstallOptions{Out: &out}); err != nil {
			t.Fatalf("Uninstall: %v", err)
		}
		if _, err := h.Lstat(flashDisplay); err == nil {
			t.Fatalf("Uninstall orphaned %s on USB flash", flashDisplay)
		}
	})

	t.Run("collectBundlePaths_filters_disallowed_prefixes", func(t *testing.T) {
		h := newFakeUnraidHost()
		populateFakeRAMState(h, h.Kernel)
		h.AddFile("/tmp/disallowed-file", "nope")
		h.AddFile("/root/outside-backup", "nope")
		h.AddFile("/var/lib/geforce-sriov/libcuda-p2p-backup", "backup_file=/root/outside-backup\n")
		h.AddFileBytes(config.InstalledFilesPath, config.FormatManifest(config.Manifest{
			Entries: []config.ManifestEntry{
				{Path: "/tmp/disallowed-file", SHA256: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},
				{Path: "/usr/lib64/libcuda.so.580.159.01", SHA256: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"},
			},
		}), 0o644)
		h.AddFile("/usr/lib64/libcuda.so.580.159.01", "CUDA")

		paths := collectBundlePaths(h, h.Kernel)
		for _, p := range paths {
			if p == "/tmp/disallowed-file" || p == "/root/outside-backup" {
				t.Fatalf("collectBundlePaths leaked disallowed path %s: %v", p, paths)
			}
			if !isAllowedBundlePath(strings.TrimPrefix(p, "/")) {
				t.Fatalf("collectBundlePaths returned path failing isAllowedBundlePath: %s", p)
			}
		}
	})

	t.Run("build_cleans_auto_temp_workdir", func(t *testing.T) {
		h := newFakeUnraidHost()
		h.AddFile("/usr/local/share/geforce-sriov/kernel/geforce_sriov.c", "/* src */")
		h.AddFile("/tmp/bundle.zip", "zip")
		h.AddFile("/usr/src/linux-"+h.Kernel+"/.config", "CONFIG_MODULES=y\n")
		h.AddFile("/usr/src/linux-"+h.Kernel+"/System.map", "0000000000000000 T foo\n")
		h.LookPaths["docker"] = "/usr/bin/docker"
		h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			if name == "docker" && len(args) > 0 && args[0] == "info" {
				return sys.ExecResult{ExitCode: 1, Stderr: "daemon down"}, nil
			}
			return sys.ExecResult{ExitCode: 1}, nil
		}

		// Without --work-dir, auto temp work dir must be cleaned up on return.
		_, err := Build(ctx, h, nil, BuildOptions{
			BundlePath: "/tmp/bundle.zip",
			SrcDir:     "/usr/local/share/geforce-sriov",
		})
		if err == nil {
			t.Fatalf("expected docker info error")
		}
		entries, _ := h.ReadDir("/tmp")
		for _, de := range entries {
			if strings.HasPrefix(de.Name(), "geforce-sriov-build-"+h.Kernel) {
				t.Fatalf("Build leaked auto temp workDir /tmp/%s", de.Name())
			}
		}
	})
}
