package driver

import (
	"fmt"
	"strings"
	"testing"

	"github.com/noon-at-cgn/geforce-sriov/internal/config"
	"github.com/noon-at-cgn/geforce-sriov/internal/devices"
	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
)

func addSysfsGPU(fh *sys.FakeHost, bdf string, devID string, bootVGA bool, drv string) {
	base := "/sys/bus/pci/devices/" + bdf
	fh.AddFile(base+"/vendor", "0x10de\n")
	fh.AddFile(base+"/device", devID+"\n")
	fh.AddFile(base+"/class", "0x030000\n")
	if bootVGA {
		fh.AddFile(base+"/boot_vga", "1\n")
	} else {
		fh.AddFile(base+"/boot_vga", "0\n")
	}
	if drv != "" {
		fh.AddSymlink(base+"/driver", "/sys/bus/pci/drivers/"+drv)
	}
}

func TestIssue18_PerDeviceHeadlessCHIDSuppression(t *testing.T) {
	gpu1, _ := devices.ParsePF("0000:01:00.0")
	gpu2, _ := devices.ParsePF("0000:02:00.0")

	t.Run("single_headless_gpu_emits_suppression", func(t *testing.T) {
		fh := sys.NewFakeHost()
		addSysfsGPU(fh, gpu1.String(), "0x2d04", false, "")

		cfg := config.Default()
		cfg.BDFs = []devices.BDF{gpu1}
		cfg.VFs = 4
		cfg.HostDisplay = config.HostDisplayOff
		cfg.HostCUDA = false

		if _, err := SyncModprobe(fh, cfg, CardInfo{BDF: gpu1, Device: devices.Entry(0x2d04)}); err != nil {
			t.Fatalf("SyncModprobe: %v", err)
		}
		reg, err := fh.ReadFile(ModprobeRegistryPath)
		if err != nil {
			t.Fatalf("read %s: %v", ModprobeRegistryPath, err)
		}
		want := `options nvidia NVreg_RegistryDwordsPerDevice="pci=0000:01:00.0;RmRcWatchdog=0;RMDisableScrubOnFree=1"`
		if !strings.Contains(string(reg), want) {
			t.Fatalf("missing %q in:\n%s", want, string(reg))
		}
	})

	t.Run("dual_gpu_headless_plus_desktop_only_suppresses_headless", func(t *testing.T) {
		fh := sys.NewFakeHost()
		addSysfsGPU(fh, gpu1.String(), "0x2d04", false, "")
		addSysfsGPU(fh, gpu2.String(), "0x2783", true, "")

		cfg := config.Default()
		cfg.BDFs = []devices.BDF{gpu1, gpu2}
		cfg.VFs = 4
		cfg.P2P = config.P2POff
		cfg.HostDisplay = config.HostDisplayDesktop
		cfg.HostCUDA = false

		cards := []CardInfo{
			{BDF: gpu1, Device: devices.Entry(0x2d04), IsBootGPU: false},
			{BDF: gpu2, Device: devices.Entry(0x2783), IsBootGPU: true},
		}
		if _, err := SyncModprobe(fh, cfg, cards...); err != nil {
			t.Fatalf("SyncModprobe: %v", err)
		}
		reg, _ := fh.ReadFile(ModprobeRegistryPath)
		text := string(reg)
		want := `options nvidia NVreg_RegistryDwordsPerDevice="pci=0000:01:00.0;RmRcWatchdog=0;RMDisableScrubOnFree=1"`
		if !strings.Contains(text, want) {
			t.Fatalf("expected only headless GPU 1 suppressed (%q), got:\n%s", want, text)
		}
		if strings.Contains(text, "pci=0000:02:00.0") {
			t.Fatalf("desktop GPU 2 must keep watchdog and scrub-on-free, got:\n%s", text)
		}
	})

	t.Run("dual_gpu_unselected_secondary_untouched", func(t *testing.T) {
		fh := sys.NewFakeHost()
		addSysfsGPU(fh, gpu1.String(), "0x2d04", false, "")
		addSysfsGPU(fh, gpu2.String(), "0x2783", false, "nvidia")

		cfg := config.Default()
		cfg.BDFs = []devices.BDF{gpu1}
		cfg.VFs = 4
		cfg.HostDisplay = config.HostDisplayOff
		cfg.HostCUDA = false

		if _, err := SyncModprobe(fh, cfg, CardInfo{BDF: gpu1, Device: devices.Entry(0x2d04)}); err != nil {
			t.Fatalf("SyncModprobe: %v", err)
		}
		reg, _ := fh.ReadFile(ModprobeRegistryPath)
		text := string(reg)
		if !strings.Contains(text, "pci=0000:01:00.0;RmRcWatchdog=0;RMDisableScrubOnFree=1") {
			t.Fatalf("selected headless GPU 1 missing suppression:\n%s", text)
		}
		if strings.Contains(text, "0000:02:00.0") {
			t.Fatalf("unselected non-SR-IOV secondary GPU 2 must not appear in per-device suppression:\n%s", text)
		}
	})

	t.Run("hybrid_igpu_prime_dgpu_does_not_suppress", func(t *testing.T) {
		// Intel/AMD iGPU has boot_vga=1 (not NVIDIA), NVIDIA dGPU has boot_vga=0.
		// host_display=desktop with host_display_gpu=auto puts dGPU into gpu_allow
		// via PRIME offload fallback, so dGPU MUST NOT get RmRcWatchdog=0/RMDisableScrubOnFree=1.
		fh := sys.NewFakeHost()
		fh.AddFile("/sys/bus/pci/devices/0000:00:02.0/vendor", "0x8086\n")
		fh.AddFile("/sys/bus/pci/devices/0000:00:02.0/class", "0x030000\n")
		fh.AddFile("/sys/bus/pci/devices/0000:00:02.0/boot_vga", "1\n")
		addSysfsGPU(fh, gpu1.String(), "0x2d04", false, "")

		cfg := config.Default()
		cfg.BDFs = []devices.BDF{gpu1}
		cfg.VFs = 4
		cfg.HostDisplay = config.HostDisplayDesktop
		cfg.HostCUDA = false

		if _, err := SyncModprobe(fh, cfg, CardInfo{BDF: gpu1, Device: devices.Entry(0x2d04), IsBootGPU: false}); err != nil {
			t.Fatalf("SyncModprobe: %v", err)
		}
		reg, _ := fh.ReadFile(ModprobeRegistryPath)
		if strings.Contains(string(reg), "RmRcWatchdog") || strings.Contains(string(reg), "RMDisableScrubOnFree") {
			t.Fatalf("hybrid iGPU+dGPU PRIME desktop GPU must NOT suppress scrub-on-free/watchdog (Issue #15), got:\n%s", string(reg))
		}
	})

	t.Run("host_cuda_on_does_not_suppress", func(t *testing.T) {
		fh := sys.NewFakeHost()
		addSysfsGPU(fh, gpu1.String(), "0x2d04", false, "")

		cfg := config.Default()
		cfg.BDFs = []devices.BDF{gpu1}
		cfg.VFs = 4
		cfg.HostDisplay = config.HostDisplayOff
		cfg.HostCUDA = true

		if _, err := SyncModprobe(fh, cfg, CardInfo{BDF: gpu1, Device: devices.Entry(0x2d04)}); err != nil {
			t.Fatalf("SyncModprobe: %v", err)
		}
		reg, _ := fh.ReadFile(ModprobeRegistryPath)
		if strings.Contains(string(reg), "RmRcWatchdog") || strings.Contains(string(reg), "RMDisableScrubOnFree") {
			t.Fatalf("host_cuda=on GPU must NOT suppress scrub-on-free/watchdog, got:\n%s", string(reg))
		}
	})

	t.Run("no_metadata_desktop_auto_conservative_no_suppress", func(t *testing.T) {
		cfg := config.Default()
		cfg.BDFs = []devices.BDF{gpu1}
		cfg.HostDisplay = config.HostDisplayDesktop
		cfg.HostCUDA = false
		got := FormatPerDeviceRegistryOption(cfg)
		if strings.Contains(got, "RmRcWatchdog") || strings.Contains(got, "RMDisableScrubOnFree") {
			t.Fatalf("expected conservative no-suppress when host_display=desktop with no card metadata, got %q", got)
		}
	})

	t.Run("mixed_size_plus_p2p_plus_scheduler_single_stanza", func(t *testing.T) {
		fh := sys.NewFakeHost()
		cfg := config.Default()
		cfg.BDFs = []devices.BDF{gpu1, gpu2}
		cfg.P2P = config.P2POn
		cfg.HostDisplay = config.HostDisplayOff
		cfg.HostCUDA = false
		cfg.VFTypesPerCard[gpu2] = []int{1521, 1519}
		cfg.SchedulerPerCard[gpu2] = config.SchedEqualShare

		cards := []CardInfo{
			{BDF: gpu1, Device: devices.Entry(0x2783), FBTotalMiB: 12288, BAR1Size: uint64(16) << 30},
			{BDF: gpu2, Device: devices.Entry(0x2d04), FBTotalMiB: 16311, BAR1Size: uint64(16) << 30},
		}
		if _, err := SyncModprobe(fh, cfg, cards...); err != nil {
			t.Fatalf("SyncModprobe: %v", err)
		}
		reg, _ := fh.ReadFile(ModprobeRegistryPath)
		text := string(reg)
		want := `options nvidia NVreg_RegistryDwordsPerDevice="pci=0000:01:00.0;RmRcWatchdog=0;RMDisableScrubOnFree=1;pci=0000:02:00.0;RmPVMRL=0x00000001;RMForceStaticBar1=1;RMIncreaseRsvdMemorySizeMB=113;RMPcieP2PType=1;RmRcWatchdog=0;RMDisableScrubOnFree=1"`
		if !strings.Contains(text, want) {
			t.Fatalf("expected single merged stanza %q, got:\n%s", want, text)
		}
		if strings.Count(text, "pci=0000:01:00.0") != 1 || strings.Count(text, "pci=0000:02:00.0") != 1 {
			t.Fatalf("expected zero duplicate pci= stanzas, got:\n%s", text)
		}
	})

	t.Run("external_per_device_modprobe_warns", func(t *testing.T) {
		fh := sys.NewFakeHost()
		fh.AddFile("/etc/modprobe.d/99-custom.conf", "options nvidia NVreg_RegistryDwordsPerDevice=\"pci=0000:01:00.0;SomeKey=1\"\n")

		cfg := config.Default()
		cfg.BDFs = []devices.BDF{gpu1}
		cfg.HostDisplay = config.HostDisplayOff
		cfg.HostCUDA = false

		res, err := SyncModprobe(fh, cfg, CardInfo{BDF: gpu1, Device: devices.Entry(0x2d04)})
		if err != nil {
			t.Fatalf("SyncModprobe: %v", err)
		}
		found := false
		for _, w := range res.Warnings {
			if strings.Contains(w, "99-custom.conf") && strings.Contains(w, "NVreg_RegistryDwordsPerDevice") {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("expected external NVreg_RegistryDwordsPerDevice conflict warning, got %v", res.Warnings)
		}
	})

	t.Run("charp_1024_byte_hoist_and_warning", func(t *testing.T) {
		// Build 20 GPUs (> 1024 bytes for 20 x 54-byte per-device clauses).
		var bdfs []devices.BDF
		var cards []CardInfo
		for i := 1; i <= 20; i++ {
			b, _ := devices.ParsePF(fmt.Sprintf("0000:%02x:00.0", i))
			bdfs = append(bdfs, b)
			cards = append(cards, CardInfo{BDF: b, Device: devices.Entry(0x2d04), IsBootGPU: i == 1})
		}

		// Case A: All 20 GPUs headless and no unselected GPUs in sysfs -> safely hoists to global NVreg_RegistryDwords.
		fhHoist := sys.NewFakeHost()
		for _, b := range bdfs {
			addSysfsGPU(fhHoist, b.String(), "0x2d04", false, "")
		}
		cfgAllHeadless := config.Default()
		cfgAllHeadless.BDFs = bdfs
		cfgAllHeadless.P2P = config.P2POff
		cfgAllHeadless.HostDisplay = config.HostDisplayOff
		cfgAllHeadless.HostCUDA = false

		resA, err := SyncModprobe(fhHoist, cfgAllHeadless, cards...)
		if err != nil {
			t.Fatalf("SyncModprobe(hoist): %v", err)
		}
		regA, _ := fhHoist.ReadFile(ModprobeRegistryPath)
		if !strings.Contains(string(regA), `NVreg_RegistryDwords="Rm4598628=0xbf5ae9c6;RmRcWatchdog=0;RMDisableScrubOnFree=1"`) {
			t.Fatalf("expected 20-GPU all-headless host to hoist suppression to global NVreg_RegistryDwords, got:\n%s", string(regA))
		}
		if strings.Contains(string(regA), "NVreg_RegistryDwordsPerDevice=") {
			t.Fatalf("expected empty NVreg_RegistryDwordsPerDevice after hoist, got:\n%s", string(regA))
		}
		if len(resA.Warnings) != 0 {
			t.Fatalf("unexpected warnings after clean hoist: %v", resA.Warnings)
		}

		// Case B: 19 headless + 1 display GPU (cannot hoist globally) -> exceeds 1024B and warns!
		fhWarn := sys.NewFakeHost()
		for i, b := range bdfs {
			addSysfsGPU(fhWarn, b.String(), "0x2d04", i == 0, "")
		}
		cfgMixed := config.Default()
		cfgMixed.BDFs = bdfs
		cfgMixed.P2P = config.P2POff
		cfgMixed.HostDisplay = config.HostDisplayDesktop
		cfgMixed.HostCUDA = false

		resB, err := SyncModprobe(fhWarn, cfgMixed, cards...)
		if err != nil {
			t.Fatalf("SyncModprobe(charp warn): %v", err)
		}
		foundCapWarn := false
		for _, w := range resB.Warnings {
			if strings.Contains(w, "1024-byte") && strings.Contains(w, "NVreg_RegistryDwordsPerDevice") {
				foundCapWarn = true
				break
			}
		}
		if !foundCapWarn {
			t.Fatalf("expected 1024-byte charp cap warning for 19-headless + 1-display server, got %v", resB.Warnings)
		}

		// Case C: Unreadable /sys/bus/pci/devices (e.g. offline container/chroot) -> refuses to hoist globally.
		fhNoSysfs := sys.NewFakeHost()
		resC, err := SyncModprobe(fhNoSysfs, cfgAllHeadless, cards...)
		if err != nil {
			t.Fatalf("SyncModprobe(no-sysfs): %v", err)
		}
		regC, _ := fhNoSysfs.ReadFile(ModprobeRegistryPath)
		if strings.Contains(string(regC), `NVreg_RegistryDwords="Rm4598628=0xbf5ae9c6;RmRcWatchdog=0;RMDisableScrubOnFree=1"`) {
			t.Fatalf("must NOT hoist globally when /sys/bus/pci/devices cannot be read, got:\n%s", string(regC))
		}
		if !strings.Contains(string(regC), "NVreg_RegistryDwordsPerDevice=") {
			t.Fatalf("expected per-device dwords preserved when sysfs is unreadable, got:\n%s", string(regC))
		}
		if len(resC.Warnings) == 0 {
			t.Fatalf("expected 1024-byte warning when sysfs-unreadable blocks hoist")
		}

		// Case D: Unmanaged non-SR-IOV GPU present in sysfs -> refuses to hoist globally.
		fhUnmanaged := sys.NewFakeHost()
		for _, b := range bdfs {
			addSysfsGPU(fhUnmanaged, b.String(), "0x2d04", false, "")
		}
		addSysfsGPU(fhUnmanaged, "0000:20:00.0", "0x2783", false, "nvidia")
		resD, err := SyncModprobe(fhUnmanaged, cfgAllHeadless, cards...)
		if err != nil {
			t.Fatalf("SyncModprobe(unmanaged): %v", err)
		}
		regD, _ := fhUnmanaged.ReadFile(ModprobeRegistryPath)
		if strings.Contains(string(regD), `NVreg_RegistryDwords="Rm4598628=0xbf5ae9c6;RmRcWatchdog=0;RMDisableScrubOnFree=1"`) {
			t.Fatalf("must NOT hoist globally when an unmanaged non-SR-IOV GPU exists in sysfs, got:\n%s", string(regD))
		}
		if len(resD.Warnings) == 0 {
			t.Fatalf("expected 1024-byte warning when unmanaged GPU blocks hoist")
		}

		// Case E: External global NVreg_RegistryDwords already covers Rm4598628 (otherDwordsCovered == true)
		// -> refuses to hoist (keeps per-device dwords rather than dropping headless suppression).
		fhCovered := sys.NewFakeHost()
		for _, b := range bdfs {
			addSysfsGPU(fhCovered, b.String(), "0x2d04", false, "")
		}
		fhCovered.AddFile("/etc/modprobe.d/zz-custom.conf", "options nvidia NVreg_RegistryDwords=\"Rm4598628=0xbf5ae9c6;SomeOther=1\"\n")
		resE, err := SyncModprobe(fhCovered, cfgAllHeadless, cards...)
		if err != nil {
			t.Fatalf("SyncModprobe(otherDwordsCovered): %v", err)
		}
		regE, _ := fhCovered.ReadFile(ModprobeRegistryPath)
		if strings.Contains(string(regE), "NVreg_RegistryDwords=") {
			t.Fatalf("did not expect global NVreg_RegistryDwords line when otherDwordsCovered=true, got:\n%s", string(regE))
		}
		if !strings.Contains(string(regE), "NVreg_RegistryDwordsPerDevice=") {
			t.Fatalf("expected per-device headless dwords preserved when otherDwordsCovered=true, got:\n%s", string(regE))
		}
		if len(resE.Warnings) == 0 {
			t.Fatalf("expected 1024-byte warning when otherDwordsCovered blocks hoist")
		}

		// Case F: Hoist active AND external global NVreg_RegistryDwords lacks Rm4598628 -> warns about hoisted keys too.
		fhExtGlobal := sys.NewFakeHost()
		for _, b := range bdfs {
			addSysfsGPU(fhExtGlobal, b.String(), "0x2d04", false, "")
		}
		fhExtGlobal.AddFile("/etc/modprobe.d/zz-custom.conf", "options nvidia NVreg_RegistryDwords=\"SomeCustomKey=1\"\n")
		resF, err := SyncModprobe(fhExtGlobal, cfgAllHeadless, cards...)
		if err != nil {
			t.Fatalf("SyncModprobe(extGlobalHoist): %v", err)
		}
		foundHoistWarn := false
		for _, w := range resF.Warnings {
			if strings.Contains(w, "zz-custom.conf") && strings.Contains(w, HeadlessVGPUPFRegistryDwords) {
				foundHoistWarn = true
				break
			}
		}
		if !foundHoistWarn {
			t.Fatalf("expected external global NVreg_RegistryDwords warning to mention hoisted %q, got %v", HeadlessVGPUPFRegistryDwords, resF.Warnings)
		}
	})

	t.Run("mixed_size_with_connected_display_excluded_from_gpu_allow", func(t *testing.T) {
		fh := sys.NewFakeHost()
		addSysfsGPU(fh, gpu1.String(), "0x2d04", false, "nvidia")
		fh.AddFile("/sys/bus/pci/devices/"+gpu1.String()+"/drm/card0/card0-DP-1/status", "connected\n")

		cfg := config.Default()
		cfg.BDFs = []devices.BDF{gpu1}
		cfg.HostDisplay = config.HostDisplayDesktop
		cfg.HostCUDA = false
		cfg.VFTypesPerCard[gpu1] = []int{1521, 1519}

		cards := []CardInfo{{BDF: gpu1, Device: devices.Entry(0x2d04), IsBootGPU: false}}
		if allowed := ResolveDisplayAllowedGPUs(fh, cfg, cards); allowed[gpu1] {
			t.Fatalf("mixed-size GPU %s with connected display must not be added to displayAllowed", gpu1)
		}
		if disp := FormatDisplayModprobeContent(fh, cfg, cards); disp != "" {
			t.Fatalf("expected empty gpu_allow for mixed-size GPU with connected display, got:\n%s", disp)
		}
		if !ShouldSuppressHostPFChannels(gpu1, cfg, ResolveDisplayAllowedGPUs(fh, cfg, cards)) {
			t.Fatalf("mixed-size GPU %s must suppress host PF channels", gpu1)
		}
	})

	t.Run("unraid_sync_registry_local_skips_flash_mirror", func(t *testing.T) {
		fh := sys.NewFakeHost()
		fh.AddFile("/etc/unraid-version", "version=\"7.0.1\"\n")
		if err := fh.MkdirAll("/boot/config", 0o755); err != nil {
			t.Fatalf("mkdir /boot/config: %v", err)
		}
		addSysfsGPU(fh, gpu1.String(), "0x2d04", false, "")

		cfg := config.Default()
		cfg.BDFs = []devices.BDF{gpu1}
		cfg.HostDisplay = config.HostDisplayOff
		cfg.HostCUDA = false

		if _, err := SyncRegistryModprobeLocal(fh, cfg, CardInfo{BDF: gpu1, Device: devices.Entry(0x2d04)}); err != nil {
			t.Fatalf("SyncRegistryModprobeLocal: %v", err)
		}
		if _, err := fh.ReadFile(ModprobeRegistryPath); err != nil {
			t.Fatalf("expected RAM registry conf written: %v", err)
		}
		if _, err := fh.ReadFile("/boot/config/modprobe.d/geforce-sriov-registry.conf"); err == nil {
			t.Fatalf("SyncRegistryModprobeLocal must NOT mirror to Unraid USB flash")
		}
	})

	t.Run("unraid_mirrors_updated_registry_conf_to_flash", func(t *testing.T) {
		fh := sys.NewFakeHost()
		fh.AddFile("/etc/unraid-version", "version=\"7.0.1\"\n")
		if err := fh.MkdirAll("/boot/config", 0o755); err != nil {
			t.Fatalf("mkdir /boot/config: %v", err)
		}
		addSysfsGPU(fh, gpu1.String(), "0x2d04", false, "")

		cfg := config.Default()
		cfg.BDFs = []devices.BDF{gpu1}
		cfg.HostDisplay = config.HostDisplayOff
		cfg.HostCUDA = false

		if _, err := SyncRegistryModprobe(fh, cfg, CardInfo{BDF: gpu1, Device: devices.Entry(0x2d04)}); err != nil {
			t.Fatalf("SyncRegistryModprobe: %v", err)
		}
		want := `pci=0000:01:00.0;RmRcWatchdog=0;RMDisableScrubOnFree=1`
		ram, _ := fh.ReadFile(ModprobeRegistryPath)
		flash, err := fh.ReadFile("/boot/config/modprobe.d/geforce-sriov-registry.conf")
		if err != nil {
			t.Fatalf("expected Unraid flash mirror of registry conf: %v", err)
		}
		if !strings.Contains(string(ram), want) || string(ram) != string(flash) {
			t.Fatalf("Unraid RAM/flash mismatch:\nRAM:\n%s\nFLASH:\n%s", string(ram), string(flash))
		}
	})
}
