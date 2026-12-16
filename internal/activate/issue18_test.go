package activate

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/noon-at-cgn/geforce-sriov/internal/config"
	"github.com/noon-at-cgn/geforce-sriov/internal/devices"
	"github.com/noon-at-cgn/geforce-sriov/internal/driver"
	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
)

func TestIssue18_SyncPreLoadModprobeSelfHealsSingleGPUHeadless(t *testing.T) {
	bwBDF, _ := devices.ParsePF("0000:01:00.0")

	t.Run("single_gpu_p2p_off_upgrades_stale_064_registry_conf", func(t *testing.T) {
		fh := sys.NewFakeHost()
		fh.AddFile("/etc/unraid-version", "version=\"7.0.1\"\n")
		if err := fh.MkdirAll("/boot/config", 0o755); err != nil {
			t.Fatalf("mkdir /boot/config: %v", err)
		}

		// Simulate 0.6.4 host before nvidia.ko loads.
		wantDisp := "options nvidia_modeset gpu_allow=0x200\n"
		wantNV := driver.NvidiaCPUModprobeLine
		fh.AddFile(driver.ModprobeDisplayPath, wantDisp)
		fh.AddFile(driver.ModprobeNvidiaPath, wantNV)
		fh.AddFile(driver.ModprobeRegistryPath, "options nvidia NVreg_RegistryDwords=\"Rm4598628=0xbf5ae9c6\"\n")

		cfg := config.Default()
		cfg.BDFs = []devices.BDF{bwBDF}
		cfg.VFs = 4
		cfg.P2P = config.P2POff
		cfg.HostDisplay = config.HostDisplayOff
		cfg.HostCUDA = false

		cards := []CardInfo{
			{BDF: bwBDF, Device: devices.Entry(0x2d04), BAR1Size: uint64(16) << 30, FBTotalMiB: 16384},
		}

		var out bytes.Buffer
		syncPreLoadModprobe(fh, cfg, cards, fastOpts(&out))

		reg, err := fh.ReadFile(driver.ModprobeRegistryPath)
		if err != nil {
			t.Fatalf("read %s: %v", driver.ModprobeRegistryPath, err)
		}
		wantClause := "pci=0000:01:00.0;RmRcWatchdog=0;RMDisableScrubOnFree=1"
		if !strings.Contains(string(reg), wantClause) {
			t.Fatalf("expected single-GPU syncPreLoadModprobe to write %q, got:\n%s", wantClause, string(reg))
		}
		// Unraid flash mirror must also be updated.
		flashReg, ferr := fh.ReadFile("/boot/config/modprobe.d/geforce-sriov-registry.conf")
		if ferr != nil || string(flashReg) != string(reg) {
			t.Fatalf("expected Unraid flash mirror synced (err=%v): got %q, want %q", ferr, string(flashReg), string(reg))
		}
		// Other modprobe files must remain untouched.
		gotDisp, _ := fh.ReadFile(driver.ModprobeDisplayPath)
		gotNV, _ := fh.ReadFile(driver.ModprobeNvidiaPath)
		if string(gotDisp) != wantDisp || string(gotNV) != wantNV {
			t.Fatalf("syncPreLoadModprobe must not touch display or nvidia confs")
		}
	})

	t.Run("noop_when_nvidia_already_loaded", func(t *testing.T) {
		fh := sys.NewFakeHost()
		fh.AddFile("/sys/module/nvidia/initstate", "live\n")
		stale := "options nvidia NVreg_RegistryDwords=\"Rm4598628=0xbf5ae9c6\"\n"
		fh.AddFile(driver.ModprobeRegistryPath, stale)

		cfg := config.Default()
		cfg.BDFs = []devices.BDF{bwBDF}
		cfg.P2P = config.P2POff

		var out bytes.Buffer
		syncPreLoadModprobe(fh, cfg, []CardInfo{{BDF: bwBDF, Device: devices.Entry(0x2d04)}}, fastOpts(&out))

		got, _ := fh.ReadFile(driver.ModprobeRegistryPath)
		if string(got) != stale {
			t.Fatalf("expected no-op when nvidia is already loaded, got:\n%s", string(got))
		}
	})

	t.Run("self_heals_missing_registry_conf_and_logs_warnings", func(t *testing.T) {
		fh := sys.NewFakeHost()
		// /etc/modprobe.d exists with external NVreg_RegistryDwords (0.6.4 removed
		// geforce-sriov-registry.conf) and an external NVreg_RegistryDwordsPerDevice
		// that should produce a logged warning.
		fh.AddFile("/etc/modprobe.d/99-custom.conf", ""+
			"options nvidia NVreg_RegistryDwords=\"Rm4598628=0xbf5ae9c6\"\n"+
			"options nvidia NVreg_RegistryDwordsPerDevice=\"pci=0000:01:00.0;SomeKey=1\"\n")

		cfg := config.Default()
		cfg.BDFs = []devices.BDF{bwBDF}
		cfg.VFs = 4
		cfg.P2P = config.P2POff
		cfg.HostDisplay = config.HostDisplayOff
		cfg.HostCUDA = false

		var out, errBuf bytes.Buffer
		opts := fastOpts(&out)
		opts.ErrOut = &errBuf
		syncPreLoadModprobe(fh, cfg, []CardInfo{{BDF: bwBDF, Device: devices.Entry(0x2d04)}}, opts)

		reg, err := fh.ReadFile(driver.ModprobeRegistryPath)
		if err != nil {
			t.Fatalf("expected syncPreLoadModprobe to recreate missing %s: %v", driver.ModprobeRegistryPath, err)
		}
		if !strings.Contains(string(reg), "pci=0000:01:00.0;RmRcWatchdog=0;RMDisableScrubOnFree=1") {
			t.Fatalf("missing headless CHID suppression in recreated %s:\n%s", driver.ModprobeRegistryPath, string(reg))
		}
		if !strings.Contains(errBuf.String(), "99-custom.conf") {
			t.Fatalf("expected syncPreLoadModprobe to log res.Warnings to stderr, got %q", errBuf.String())
		}
	})

	t.Run("livepatch_load_driver_syncs_registry_modprobe_before_nvidia", func(t *testing.T) {
		fh := sys.NewFakeHost()
		fh.AddFile(config.DefaultConfigPath, "bdfs=0000:01:00.0\nvfs=4\nhost_display=off\nhost_cuda=off\n")
		fh.AddFile(driver.ModprobeNvidiaPath, driver.NvidiaCPUModprobeLine)
		fh.AddFile("/sys/bus/pci/devices/0000:01:00.0/vendor", "0x10de\n")
		fh.AddFile("/sys/bus/pci/devices/0000:01:00.0/device", "0x2d04\n")
		fh.AddFile("/sys/bus/pci/devices/0000:01:00.0/class", "0x030000\n")
		fh.AddFile("/sys/bus/pci/devices/0000:01:00.0/sriov_totalvfs", "4\n")
		fh.AddFile("/sys/bus/pci/devices/0000:01:00.0/sriov_numvfs", "0\n")
		fh.AddFile("/sys/module/geforce_sriov/initstate", "live\n")
		fh.AddFile("/sys/module/geforce_sriov/parameters/bdfs", "")
		fh.AddFile("/sys/module/geforce_sriov/parameters/blackwell_bdfs", "0000:01:00.0\n")
		fh.AddFile("/proc/driver/nvidia/params", "EnableGpuFirmware: 0\n")

		regSyncedBeforeModprobe := false
		fh.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			if name == "modprobe" && len(args) > 0 && args[0] == "nvidia" {
				if reg, err := fh.ReadFile(driver.ModprobeRegistryPath); err == nil &&
					strings.Contains(string(reg), "pci=0000:01:00.0;RmRcWatchdog=0;RMDisableScrubOnFree=1") {
					regSyncedBeforeModprobe = true
				}
			}
			return sys.ExecResult{ExitCode: 0}, nil
		}

		cfg := config.Default()
		cfg.BDFs = []devices.BDF{bwBDF}
		cfg.VFs = 4
		cfg.P2P = config.P2POff
		cfg.HostDisplay = config.HostDisplayOff
		cfg.HostCUDA = false

		var out bytes.Buffer
		opts := fastOpts(&out)
		opts.LoadDriver = true
		if err := RunLivepatch(context.Background(), fh, cfg, opts); err != nil {
			t.Fatalf("RunLivepatch: %v", err)
		}
		if !regSyncedBeforeModprobe {
			t.Fatalf("expected RunLivepatch --load-driver to sync %s before modprobe nvidia", driver.ModprobeRegistryPath)
		}
	})
}
