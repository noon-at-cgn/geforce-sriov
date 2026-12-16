package unraid

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/noon-at-cgn/geforce-sriov/internal/config"
	"github.com/noon-at-cgn/geforce-sriov/internal/driver"
)

func TestIssue18_ImportSyncsRegistryModprobeBeforeFlashSync(t *testing.T) {
	// Pack a valid bundle from a source host.
	src := newFakeUnraidHost()
	kver := src.Kernel
	populateFakeRAMState(src, kver)

	bundle, sum, _, err := PackBundle(src, kver)
	if err != nil {
		t.Fatalf("PackBundle: %v", err)
	}

	t.Run("headless_064_upgrade_writes_per_device_chid_suppression_to_ram_and_flash", func(t *testing.T) {
		dst := newFakeUnraidHost()
		dst.Kernel = kver
		dst.LookPaths["ldconfig"] = "/sbin/ldconfig"
		dst.AddFileBytes("/tmp/bundle-"+kver+".tar.gz", bundle, 0o644)
		dst.AddFile("/tmp/bundle-"+kver+".sha256", sum+"  bundle-"+kver+".tar.gz\n")
		dst.AddFileBytes("/usr/local/bin/geforce-sriov", []byte("static-binary"), 0o755)
		dst.AddFile("/usr/local/share/geforce-sriov/kernel/geforce_sriov.c", "/* kmod */\n")

		// Pre-existing 0.6.4 Unraid host config + stale registry conf + sysfs headless GPU.
		dst.AddFile(config.DefaultConfigPath, "bdfs=0000:01:00.0\nvfs=4\nhost_display=off\nhost_cuda=off\n")
		dst.AddFile(driver.ModprobeRegistryPath, "options nvidia NVreg_RegistryDwords=\"Rm4598628=0xbf5ae9c6\"\n")
		dst.AddFile("/sys/bus/pci/devices/0000:01:00.0/vendor", "0x10de\n")
		dst.AddFile("/sys/bus/pci/devices/0000:01:00.0/device", "0x2d04\n")
		dst.AddFile("/sys/bus/pci/devices/0000:01:00.0/class", "0x030000\n")
		dst.AddFile("/sys/bus/pci/devices/0000:01:00.0/boot_vga", "0\n")

		res, err := Import(context.Background(), dst, "/tmp/bundle-"+kver+".tar.gz", ImportOptions{
			Kernel: kver,
		})
		if err != nil {
			t.Fatalf("Import: %v", err)
		}
		if !res.Synced {
			t.Fatalf("expected Import to sync to flash")
		}

		want := `pci=0000:01:00.0;RmRcWatchdog=0;RMDisableScrubOnFree=1`
		ramReg, err := dst.ReadFile(driver.ModprobeRegistryPath)
		if err != nil || !strings.Contains(string(ramReg), want) {
			t.Fatalf("RAM %s missing %q (err=%v):\n%s", driver.ModprobeRegistryPath, want, err, string(ramReg))
		}
		flashReg, err := dst.ReadFile("/boot/config/modprobe.d/geforce-sriov-registry.conf")
		if err != nil || !strings.Contains(string(flashReg), want) {
			t.Fatalf("flash registry conf missing %q (err=%v):\n%s", want, err, string(flashReg))
		}
	})

	t.Run("hybrid_igpu_desktop_upgrade_preserves_scrub_on_free", func(t *testing.T) {
		dst := newFakeUnraidHost()
		dst.Kernel = kver
		dst.LookPaths["ldconfig"] = "/sbin/ldconfig"
		dst.AddFileBytes("/tmp/bundle-"+kver+".tar.gz", bundle, 0o644)
		dst.AddFile("/tmp/bundle-"+kver+".sha256", sum+"  bundle-"+kver+".tar.gz\n")
		dst.AddFileBytes("/usr/local/bin/geforce-sriov", []byte("static-binary"), 0o755)
		dst.AddFile("/usr/local/share/geforce-sriov/kernel/geforce_sriov.c", "/* kmod */\n")

		dst.AddFile(config.DefaultConfigPath, "bdfs=0000:01:00.0\nvfs=4\nhost_display=desktop\nhost_cuda=off\n")
		dst.AddFile(driver.ModprobeRegistryPath, "options nvidia NVreg_RegistryDwords=\"Rm4598628=0xbf5ae9c6\"\n")
		dst.AddFile("/sys/bus/pci/devices/0000:01:00.0/vendor", "0x10de\n")
		dst.AddFile("/sys/bus/pci/devices/0000:01:00.0/device", "0x2d04\n")
		dst.AddFile("/sys/bus/pci/devices/0000:01:00.0/class", "0x030000\n")
		dst.AddFile("/sys/bus/pci/devices/0000:01:00.0/boot_vga", "0\n")

		if _, err := Import(context.Background(), dst, "/tmp/bundle-"+kver+".tar.gz", ImportOptions{
			Kernel: kver,
		}); err != nil {
			t.Fatalf("Import: %v", err)
		}
		flashReg, _ := dst.ReadFile("/boot/config/modprobe.d/geforce-sriov-registry.conf")
		if strings.Contains(string(flashReg), "RmRcWatchdog") || strings.Contains(string(flashReg), "RMDisableScrubOnFree") {
			t.Fatalf("hybrid iGPU desktop host must not suppress watchdog/scrub-on-free, got:\n%s", string(flashReg))
		}
	})

	t.Run("no_sync_does_not_write_flash_modprobe_and_logs_warnings", func(t *testing.T) {
		dst := newFakeUnraidHost()
		dst.Kernel = kver
		dst.LookPaths["ldconfig"] = "/sbin/ldconfig"
		dst.AddFileBytes("/tmp/bundle-"+kver+".tar.gz", bundle, 0o644)
		dst.AddFile("/tmp/bundle-"+kver+".sha256", sum+"  bundle-"+kver+".tar.gz\n")
		dst.AddFileBytes("/usr/local/bin/geforce-sriov", []byte("static-binary"), 0o755)
		dst.AddFile("/usr/local/share/geforce-sriov/kernel/geforce_sriov.c", "/* kmod */\n")

		dst.AddFile(config.DefaultConfigPath, "bdfs=0000:01:00.0\nvfs=4\nhost_display=off\nhost_cuda=off\n")
		dst.AddFile("/etc/modprobe.d/99-custom.conf", "options nvidia NVreg_RegistryDwordsPerDevice=\"pci=0000:01:00.0;SomeKey=1\"\n")
		dst.AddFile("/sys/bus/pci/devices/0000:01:00.0/vendor", "0x10de\n")
		dst.AddFile("/sys/bus/pci/devices/0000:01:00.0/device", "0x2d04\n")
		dst.AddFile("/sys/bus/pci/devices/0000:01:00.0/class", "0x030000\n")
		dst.AddFile("/sys/bus/pci/devices/0000:01:00.0/boot_vga", "0\n")
		dst.AddFile("/proc/modules", "nvidia 12345 0 - Live 0x0\n")

		var outBuf, errBuf bytes.Buffer
		rc := cmdImport(context.Background(), dst, []string{"--kernel", kver, "--no-sync", "/tmp/bundle-" + kver + ".tar.gz"}, &outBuf, &errBuf)
		if rc != exitOK {
			t.Fatalf("cmdImport --no-sync rc=%d stderr=%s", rc, errBuf.String())
		}
		if _, err := dst.ReadFile(driver.ModprobeRegistryPath); err != nil {
			t.Fatalf("expected RAM %s written: %v", driver.ModprobeRegistryPath, err)
		}
		if _, err := dst.ReadFile("/boot/config/modprobe.d/geforce-sriov-registry.conf"); err == nil {
			t.Fatalf("unraid import --no-sync MUST NOT write /boot/config/modprobe.d/geforce-sriov-registry.conf on USB flash")
		}
		if !strings.Contains(errBuf.String(), "99-custom.conf") {
			t.Fatalf("expected unraid import to log ModprobeResult.Warnings, got stderr=%q", errBuf.String())
		}
		if !strings.Contains(outBuf.String(), "reboot Unraid") {
			t.Fatalf("expected reboot reminder when nvidia is loaded, got stdout=%q", outBuf.String())
		}
	})

	t.Run("corrupt_config_emits_warning_on_import", func(t *testing.T) {
		dst := newFakeUnraidHost()
		dst.Kernel = kver
		dst.LookPaths["ldconfig"] = "/sbin/ldconfig"
		dst.AddFileBytes("/tmp/bundle-"+kver+".tar.gz", bundle, 0o644)
		dst.AddFile("/tmp/bundle-"+kver+".sha256", sum+"  bundle-"+kver+".tar.gz\n")
		dst.AddFileBytes("/usr/local/bin/geforce-sriov", []byte("static-binary"), 0o755)
		dst.AddFile("/usr/local/share/geforce-sriov/kernel/geforce_sriov.c", "/* kmod */\n")
		dst.AddFile(config.DefaultConfigPath, "not-a-valid-line-without-equals\n")

		var errBuf bytes.Buffer
		if _, err := Import(context.Background(), dst, "/tmp/bundle-"+kver+".tar.gz", ImportOptions{
			Kernel: kver,
			NoSync: true,
			ErrOut: &errBuf,
		}); err != nil {
			t.Fatalf("Import: %v", err)
		}
		if !strings.Contains(errBuf.String(), "parse /etc/geforce-sriov/config") {
			t.Fatalf("expected warning on corrupt /etc/geforce-sriov/config, got %q", errBuf.String())
		}
	})
}
