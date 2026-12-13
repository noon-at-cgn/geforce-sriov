package activate

import (
	"context"
	"strings"
	"testing"

	"github.com/noon-at-cgn/geforce-sriov/internal/config"
	"github.com/noon-at-cgn/geforce-sriov/internal/devices"
	"github.com/noon-at-cgn/geforce-sriov/internal/driver"
	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
)

func TestR2_SyncPreLoadModprobe_PreservesDisplayAndMIGConfigs(t *testing.T) {
	fh := sys.NewFakeHost()
	pf1, _ := devices.ParseBDF("0000:01:00.0")
	pf2, _ := devices.ParseBDF("0000:02:00.0")
	unselectedDisp, _ := devices.ParseBDF("0000:03:00.0")

	// Pre-load state: nvidia module is NOT loaded; unselected display GPU has no driver yet.
	fh.AddFile("/sys/bus/pci/devices/"+unselectedDisp.String()+"/vendor", "0x10de\n")
	fh.AddFile("/sys/bus/pci/devices/"+unselectedDisp.String()+"/device", "0x2684\n")
	fh.AddFile("/sys/bus/pci/devices/"+unselectedDisp.String()+"/class", "0x030000\n")
	fh.AddFile("/sys/bus/pci/devices/"+unselectedDisp.String()+"/boot_vga", "1\n")

	wantDisplayConf := "options nvidia_modeset gpu_allow=0x300\noptions nvidia_drm modeset=1 fbdev=0 gpu_allow=0x300\n"
	wantNvidiaConf := "options nvidia NVreg_EnableGpuFirmware=0\noptions nvidia_vgpu_vfio default_vgpu_params=\"enable_p2p_on_fractional_profile=1\"\n"
	fh.AddFile(driver.ModprobeDisplayPath, wantDisplayConf)
	fh.AddFile(driver.ModprobeNvidiaPath, wantNvidiaConf)
	fh.AddFile(driver.ModprobeRegistryPath, "options nvidia NVreg_RegistryDwords=\"Rm4598628=0xbf5ae9c6\"\n")

	cfg := config.Config{
		BDFs:          []devices.BDF{pf1, pf2},
		HostDisplay:   config.HostDisplayOff,
		P2P:           config.P2POn,
		LiveMigration: true,
	}
	cards := []CardInfo{
		{BDF: pf1, FBTotalMiB: 24576, BAR1Size: 32 * 1024 * 1024 * 1024, HWTotalVFs: 4},
		{BDF: pf2, FBTotalMiB: 24576, BAR1Size: 32 * 1024 * 1024 * 1024, HWTotalVFs: 4},
	}

	syncPreLoadModprobe(fh, cfg, cards, Options{}.withDefaults())

	// 1. geforce-sriov.conf MUST NOT be deleted or altered.
	gotDisp, err := fh.ReadFile(driver.ModprobeDisplayPath)
	if err != nil || string(gotDisp) != wantDisplayConf {
		t.Fatalf("geforce-sriov.conf clobbered by syncPreLoadModprobe: got=%q err=%v, want=%q", string(gotDisp), err, wantDisplayConf)
	}
	// 2. geforce-sriov-nvidia.conf (including MIG default_vgpu_params) MUST NOT be clobbered.
	gotNv, err := fh.ReadFile(driver.ModprobeNvidiaPath)
	if err != nil || string(gotNv) != wantNvidiaConf {
		t.Fatalf("geforce-sriov-nvidia.conf clobbered by syncPreLoadModprobe: got=%q err=%v, want=%q", string(gotNv), err, wantNvidiaConf)
	}
	// 3. geforce-sriov-registry.conf MUST be updated with P2P + static BAR1 reservation.
	gotReg, err := fh.ReadFile(driver.ModprobeRegistryPath)
	if err != nil || !strings.Contains(string(gotReg), "RMPcieP2PType=1") {
		t.Fatalf("geforce-sriov-registry.conf not updated by syncPreLoadModprobe: got=%q err=%v", string(gotReg), err)
	}
}

func TestR2_RunLivepatchLoadDriver_ChecksGSPOffAfterNvidiaLoad(t *testing.T) {
	fh := sys.NewFakeHost()
	pf, _ := devices.ParseBDF("0000:01:00.0")
	// Native supported Ada target (L40S 0x26b5 with native sriov_totalvfs=16, so livepatch needs no module load and RunLivepatch proceeds to --load-driver).
	fh.AddFile("/sys/bus/pci/devices/"+pf.String()+"/vendor", "0x10de\n")
	fh.AddFile("/sys/bus/pci/devices/"+pf.String()+"/device", "0x26b5\n")
	fh.AddFile("/sys/bus/pci/devices/"+pf.String()+"/class", "0x030200\n")
	fh.AddFile("/sys/bus/pci/devices/"+pf.String()+"/sriov_totalvfs", "16\n")

	var loadedMods []string
	fh.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
		if name == "modprobe" && len(args) > 0 {
			mod := args[0]
			loadedMods = append(loadedMods, mod)
			switch mod {
			case "geforce_sriov":
				fh.AddFile("/sys/module/geforce_sriov/initstate", "live\n")
				for _, kv := range args[1:] {
					if k, v, ok := strings.Cut(kv, "="); ok {
						fh.AddFile("/sys/module/geforce_sriov/parameters/"+k, v+"\n")
					}
				}
			case "nvidia":
				// Simulate nvidia.ko loading with GSP enabled (EnableGpuFirmware: 1).
				fh.AddFile("/sys/module/nvidia/initstate", "live\n")
				fh.AddFile("/proc/driver/nvidia/params", "EnableGpuFirmware: 1\n")
			}
			return sys.ExecResult{}, nil
		}
		return sys.ExecResult{}, nil
	}

	cfg := config.Config{
		BDFs:     []devices.BDF{pf},
		HostCUDA: true,
	}
	err := RunLivepatch(context.Background(), fh, cfg, Options{
		LoadDriver: true,
	})
	if err == nil || !strings.Contains(err.Error(), "GSP") {
		t.Fatalf("expected RunLivepatch --load-driver to refuse after nvidia loads with GSP=1, got err=%v", err)
	}
	// Must NOT proceed to load nvidia_vgpu_vfio or nvidia_uvm after GSP refusal.
	for _, m := range loadedMods {
		if m == "nvidia_vgpu_vfio" || m == "nvidia_uvm" {
			t.Fatalf("RunLivepatch loaded %s despite GSP=1 refusal (loaded=%v)", m, loadedMods)
		}
	}
}
