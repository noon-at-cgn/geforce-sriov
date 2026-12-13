package driver

import (
	"strings"
	"testing"

	"github.com/noon-at-cgn/geforce-sriov/internal/config"
	"github.com/noon-at-cgn/geforce-sriov/internal/devices"
	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
)

func TestSyncModprobe_DisplayOptionsPersistence(t *testing.T) {
	adaBDF, _ := devices.ParsePF("0000:03:00.0")
	bwBDF, _ := devices.ParsePF("0000:04:00.0")
	adaCard := CardInfo{BDF: adaBDF, Device: devices.Entry(0x2786), IsBootGPU: true}
	bwCard := CardInfo{BDF: bwBDF, Device: devices.Entry(0x2d04), IsBootGPU: false}

	t.Run("desktop_persists_gpu_allow_modeset1_fbdev0", func(t *testing.T) {
		fh := sys.NewFakeHost()
		cfg := config.Default()
		cfg.BDFs = []devices.BDF{adaBDF, bwBDF}
		cfg.HostDisplay = config.HostDisplayDesktop
		res, err := SyncModprobe(fh, cfg, adaCard, bwCard)
		if err != nil {
			t.Fatalf("SyncModprobe: %v", err)
		}
		got, err := fh.ReadFile(ModprobeDisplayPath)
		if err != nil {
			t.Fatalf("read %s: %v", ModprobeDisplayPath, err)
		}
		want := "options nvidia_modeset gpu_allow=0x300\noptions nvidia_drm modeset=1 fbdev=0 gpu_allow=0x300\n"
		if string(got) != want {
			t.Fatalf("%s = %q, want %q", ModprobeDisplayPath, string(got), want)
		}
		foundChanged := false
		for _, p := range res.Changed {
			if p == ModprobeDisplayPath {
				foundChanged = true
			}
		}
		if !foundChanged {
			t.Fatalf("expected %s in res.Changed (%v)", ModprobeDisplayPath, res.Changed)
		}
	})

	t.Run("console_and_explicit_host_fbdev_on_emit_fbdev1", func(t *testing.T) {
		fh := sys.NewFakeHost()
		cfg := config.Default()
		cfg.BDFs = []devices.BDF{adaBDF}
		cfg.HostDisplay = config.HostDisplayConsole
		if _, err := SyncModprobe(fh, cfg, adaCard); err != nil {
			t.Fatalf("SyncModprobe console: %v", err)
		}
		got, err := fh.ReadFile(ModprobeDisplayPath)
		want := "options nvidia_modeset gpu_allow=0x300\noptions nvidia_drm modeset=1 fbdev=1 gpu_allow=0x300\n"
		if err != nil || string(got) != want {
			t.Fatalf("console %s = %q (err=%v), want %q", ModprobeDisplayPath, string(got), err, want)
		}

		cfg.HostDisplay = config.HostDisplayDesktop
		cfg.HostFBDev = config.HostFBDevOn
		if _, err := SyncModprobe(fh, cfg, adaCard); err != nil {
			t.Fatalf("SyncModprobe desktop+fbdev=on: %v", err)
		}
		got2, _ := fh.ReadFile(ModprobeDisplayPath)
		if string(got2) != want {
			t.Fatalf("desktop+fbdev=on %s = %q, want %q", ModprobeDisplayPath, string(got2), want)
		}
	})

	t.Run("host_display_off_removes_display_conf_unless_unselected_boot_nvidia", func(t *testing.T) {
		fh := sys.NewFakeHost()
		fh.AddFile(ModprobeDisplayPath, "options nvidia_drm modeset=1 fbdev=0 gpu_allow=0x300\n")
		cfg := config.Default()
		cfg.BDFs = []devices.BDF{bwBDF}
		cfg.HostDisplay = config.HostDisplayOff

		res, err := SyncModprobe(fh, cfg, bwCard)
		if err != nil {
			t.Fatalf("SyncModprobe off: %v", err)
		}
		if _, err := fh.Lstat(ModprobeDisplayPath); err == nil {
			t.Fatalf("expected %s removed when host_display=off and no unselected boot NVIDIA GPU", ModprobeDisplayPath)
		}
		if len(res.Removed) == 0 || res.Removed[len(res.Removed)-1] != ModprobeDisplayPath {
			t.Fatalf("expected %s in res.Removed, got %v", ModprobeDisplayPath, res.Removed)
		}

		// Now add an unselected boot_vga=1 NVIDIA GPU bound to nvidia in sysfs:
		// SyncModprobe must persist gpu_allow for that unselected boot GPU.
		fh.AddFile("/sys/bus/pci/devices/0000:03:00.0/vendor", "0x10de\n")
		fh.AddFile("/sys/bus/pci/devices/0000:03:00.0/class", "0x030000\n")
		fh.AddFile("/sys/bus/pci/devices/0000:03:00.0/boot_vga", "1\n")
		fh.AddSymlink("/sys/bus/pci/devices/0000:03:00.0/driver", "../../../bus/pci/drivers/nvidia")

		if _, err := SyncModprobe(fh, cfg, bwCard); err != nil {
			t.Fatalf("SyncModprobe off with unselected boot NVIDIA: %v", err)
		}
		got, err := fh.ReadFile(ModprobeDisplayPath)
		want := "options nvidia_modeset gpu_allow=0x300\noptions nvidia_drm modeset=1 fbdev=0 gpu_allow=0x300\n"
		if err != nil || string(got) != want {
			t.Fatalf("unselected boot NVIDIA %s = %q (err=%v), want %q", ModprobeDisplayPath, string(got), err, want)
		}
	})

	t.Run("hybrid_igpu_and_explicit_host_display_gpu", func(t *testing.T) {
		fh := sys.NewFakeHost()
		cfg := config.Default()
		cfg.BDFs = []devices.BDF{bwBDF}
		cfg.HostDisplay = config.HostDisplayDesktop
		// Hybrid: bwCard has IsBootGPU=false (Intel/AMD iGPU has boot_vga=1).
		if _, err := SyncModprobe(fh, cfg, bwCard); err != nil {
			t.Fatalf("SyncModprobe hybrid: %v", err)
		}
		got, err := fh.ReadFile(ModprobeDisplayPath)
		want := "options nvidia_modeset gpu_allow=0x400\noptions nvidia_drm modeset=1 fbdev=0 gpu_allow=0x400\n"
		if err != nil || string(got) != want {
			t.Fatalf("hybrid %s = %q (err=%v), want %q", ModprobeDisplayPath, string(got), err, want)
		}

		// Explicit host_display_gpu overrides auto selection.
		cfg.HostDisplayGPU = []devices.BDF{adaBDF}
		if _, err := SyncModprobe(fh, cfg, bwCard); err != nil {
			t.Fatalf("SyncModprobe explicit host_display_gpu: %v", err)
		}
		got2, _ := fh.ReadFile(ModprobeDisplayPath)
		want2 := "options nvidia_modeset gpu_allow=0x300\noptions nvidia_drm modeset=1 fbdev=0 gpu_allow=0x300\n"
		if string(got2) != want2 {
			t.Fatalf("explicit %s = %q, want %q", ModprobeDisplayPath, string(got2), want2)
		}
	})
}

func TestSyncModprobe_PortableChassisAutoDisableDPM(t *testing.T) {
	bdf, _ := devices.ParsePF("0000:01:00.0")
	unlistedGPU := CardInfo{
		BDF:    bdf,
		Device: devices.Device{ID: 0x2f99, Generation: devices.GenBlackwell, Laptop: false},
	}

	// Laptop chassis_type=10 (Notebook) auto-emits NVreg_DynamicPowerManagement=0 even for unlisted GPU.
	fhLaptop := sys.NewFakeHost()
	fhLaptop.AddFile("/sys/class/dmi/id/chassis_type", "10\n")
	cfg := config.Default()
	cfg.BDFs = []devices.BDF{bdf}
	cfg.D3ColdOff = false
	if _, err := SyncModprobe(fhLaptop, cfg, unlistedGPU); err != nil {
		t.Fatalf("SyncModprobe laptop: %v", err)
	}
	gotLaptop, err := fhLaptop.ReadFile(ModprobeNvidiaPath)
	if err != nil || !strings.Contains(string(gotLaptop), NvidiaDisableDPMLine) {
		t.Fatalf("portable chassis must auto-emit %q, got:\n%s (err=%v)", NvidiaDisableDPMLine, string(gotLaptop), err)
	}

	// Desktop chassis_type=3 (even with UPS BAT0) must NOT emit NVreg_DynamicPowerManagement=0.
	fhDesk := sys.NewFakeHost()
	fhDesk.AddFile("/sys/class/dmi/id/chassis_type", "3\n")
	fhDesk.MkdirAll("/sys/class/power_supply/BAT0", 0o755)
	if _, err := SyncModprobe(fhDesk, cfg, unlistedGPU); err != nil {
		t.Fatalf("SyncModprobe desktop: %v", err)
	}
	gotDesk, err := fhDesk.ReadFile(ModprobeNvidiaPath)
	if err != nil || strings.Contains(string(gotDesk), NvidiaDisableDPMLine) {
		t.Fatalf("desktop chassis must not auto-emit DPM disable, got:\n%s (err=%v)", string(gotDesk), err)
	}
}
