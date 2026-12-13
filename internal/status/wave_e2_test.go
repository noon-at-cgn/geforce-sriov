// SPDX-License-Identifier: MIT

package status

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/noon-at-cgn/geforce-sriov/internal/config"
	"github.com/noon-at-cgn/geforce-sriov/internal/driver"
	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
	"github.com/noon-at-cgn/geforce-sriov/internal/vm"
)

func findCheckItem(items []CheckItem, subject string) (CheckItem, bool) {
	for _, it := range items {
		if it.Subject == subject {
			return it, true
		}
	}
	return CheckItem{}, false
}

func TestWaveE2_Check_EarlyKMS_DistroPkgs_SecureBoot_AppArmor(t *testing.T) {
	ctx := context.Background()

	t.Run("CF23_early_kms_config_warns_and_embedded_initramfs_fails", func(t *testing.T) {
		h := newHealthyTwoGPUHost()
		h.AddFile("/etc/mkinitcpio.conf", "MODULES=(btrfs nvidia nvidia_drm)\n")
		res := EvaluateCheck(ctx, h, CheckOptions{})
		it, ok := findCheckItem(res.Items, "early-kms")
		if !ok || it.OK || !it.Warn || !strings.Contains(it.Detail, "/etc/mkinitcpio.conf") {
			t.Fatalf("expected early-kms WARN for mkinitcpio.conf, got ok=%v item=%+v", ok, it)
		}

		// Embedded nvidia.ko inside active boot initramfs image -> FAIL initramfs.
		h.AddFile("/boot/initramfs-"+h.Kernel+".img", "fake-img")
		h.LookPaths["lsinitcpio"] = "/usr/bin/lsinitcpio"
		h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			if name == "lsinitcpio" {
				return sys.ExecResult{Stdout: "usr/lib/modules/7.0.14-16-pve/updates/dkms/nvidia.ko.zst\n"}, nil
			}
			return sys.ExecResult{}, nil
		}
		res2 := EvaluateCheck(ctx, h, CheckOptions{})
		if res2.Ready {
			t.Fatalf("expected NOT READY when active initramfs embeds nvidia.ko")
		}
		it2, ok := findCheckItem(res2.Items, "initramfs")
		if !ok || it2.OK || it2.Warn || !strings.Contains(it2.Detail, "nvidia") {
			t.Fatalf("expected initramfs FAIL item, got ok=%v item=%+v", ok, it2)
		}
	})

	t.Run("CF24_conflicting_distro_nvidia_packages_warn", func(t *testing.T) {
		h := newHealthyTwoGPUHost()
		h.LookPaths["pacman"] = "/usr/bin/pacman"
		h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			if name == "pacman" {
				return sys.ExecResult{Stdout: "linux\nnvidia-open-dkms\nnvidia-utils\n"}, nil
			}
			return sys.ExecResult{}, nil
		}
		res := EvaluateCheck(ctx, h, CheckOptions{})
		it, ok := findCheckItem(res.Items, "distro-nvidia")
		if !ok || it.OK || !it.Warn || !strings.Contains(it.Detail, "nvidia-open-dkms") || !strings.Contains(it.Fix, "pacman -Rns") {
			t.Fatalf("expected distro-nvidia WARN with pacman hint, got ok=%v item=%+v", ok, it)
		}
	})

	t.Run("CF25_secure_boot_and_lockdown_checks", func(t *testing.T) {
		h := newHealthyTwoGPUHost()
		h.AddFileBytes("/sys/firmware/efi/efivars/SecureBoot-8be4df61-93ca-11d2-aa0d-00e098032b8c", []byte{6, 0, 0, 0, 1}, 0o444)
		h.AddFile("/sys/kernel/security/lockdown", "none [integrity] confidentiality\n")

		res := EvaluateCheck(ctx, h, CheckOptions{})
		if res.Ready {
			t.Fatalf("expected NOT READY when Secure Boot is enabled without MOK keys")
		}
		it, ok := findCheckItem(res.Items, "secure-boot")
		if !ok || it.OK || it.Warn {
			t.Fatalf("expected secure-boot FAIL, got ok=%v item=%+v", ok, it)
		}

		// With local MOK keys present, Lockdown still warns.
		h.AddFile("/var/lib/dkms/mok.key", "KEY")
		h.AddFile("/var/lib/dkms/mok.pub", "CERT")
		res2 := EvaluateCheck(ctx, h, CheckOptions{})
		itLock, ok := findCheckItem(res2.Items, "lockdown")
		if !ok || itLock.OK || !itLock.Warn || !strings.Contains(itLock.Detail, "LOCKDOWN_PCI_ACCESS") {
			t.Fatalf("expected lockdown WARN when MOK keys exist and integrity lockdown is active, got ok=%v item=%+v", ok, itLock)
		}
	})

	t.Run("CF26_apparmor_libvirt_dropin_check", func(t *testing.T) {
		h := newHealthyTwoGPUHost()
		_ = h.MkdirAll("/etc/libvirt", 0o755)
		h.AddFile(vm.AppArmorLibvirtProfilePath, "# profile\n")
		h.AddFile("/sys/kernel/security/apparmor/profiles", "libvirtd (enforce)\n")

		res := EvaluateCheck(ctx, h, CheckOptions{})
		if res.Ready {
			t.Fatalf("expected NOT READY when AppArmor is active and local libvirtd rules are missing")
		}
		it, ok := findCheckItem(res.Items, "apparmor")
		if !ok || it.OK || it.Warn {
			t.Fatalf("expected apparmor FAIL, got ok=%v item=%+v", ok, it)
		}

		h.AddFile(vm.AppArmorLibvirtLocalPath, vm.RenderAppArmorLibvirtLocalBlock("/usr/local/bin"))
		res2 := EvaluateCheck(ctx, h, CheckOptions{})
		it2, ok := findCheckItem(res2.Items, "apparmor")
		if !ok || !it2.OK {
			t.Fatalf("expected apparmor OK after local block installed, got ok=%v item=%+v", ok, it2)
		}
	})
}

func TestWaveE2_Check_IOMMU_ACS_SingleGPUReBAR_AndLegacyDropIn(t *testing.T) {
	ctx := context.Background()

	t.Run("CF28_iommu_empty_fails_and_shared_vf_group_warns", func(t *testing.T) {
		h := newHealthyTwoGPUHost()
		_ = h.MkdirAll("/sys/kernel/iommu_groups", 0o755)

		res := EvaluateCheck(ctx, h, CheckOptions{})
		if res.Ready {
			t.Fatalf("expected NOT READY when /sys/kernel/iommu_groups is empty")
		}
		it, ok := findCheckItem(res.Items, "iommu")
		if !ok || it.OK || it.Warn {
			t.Fatalf("expected iommu FAIL when empty, got ok=%v item=%+v", ok, it)
		}

		// Populate IOMMU groups and make VF 0000:03:00.4 share a group with PF + audio.
		_ = h.MkdirAll("/sys/kernel/iommu_groups/12/devices", 0o755)
		h.AddSymlink("/sys/bus/pci/devices/0000:03:00.0/iommu_group", "../../../../kernel/iommu_groups/12")
		h.AddSymlink("/sys/bus/pci/devices/0000:04:00.0/iommu_group", "../../../../kernel/iommu_groups/13")
		h.AddFile("/sys/bus/pci/devices/0000:03:00.4/iommu_group/devices/0000:03:00.4", "")
		h.AddFile("/sys/bus/pci/devices/0000:03:00.4/iommu_group/devices/0000:03:00.0", "")
		h.AddFile("/sys/bus/pci/devices/0000:03:00.4/iommu_group/devices/0000:03:00.1", "")

		res2 := EvaluateCheck(ctx, h, CheckOptions{})
		itIOMMU, ok := findCheckItem(res2.Items, "iommu")
		if !ok || !itIOMMU.OK {
			t.Fatalf("expected iommu OK when groups populated, got ok=%v item=%+v", ok, itIOMMU)
		}
		itACS, ok := findCheckItem(res2.Items, "iommu-group")
		if !ok || itACS.OK || !itACS.Warn || !strings.Contains(itACS.Detail, "0000:03:00.4") || !strings.Contains(itACS.Detail, "0000:03:00.1") {
			t.Fatalf("expected iommu-group ACS WARN for shared VF group, got ok=%v item=%+v", ok, itACS)
		}
	})

	t.Run("CF28_single_gpu_rebar_disabled_warns", func(t *testing.T) {
		h := newHealthyTwoGPUHost()
		// Single-GPU config with default p2p=on (where checkP2PPrerequisites is silent).
		h.AddFile(config.DefaultConfigPath, "bdfs=0000:03:00.0\nvfs=2\ntype.0000:03:00.0=943\n")
		// 256 MiB BAR1 resource line (BAR1 = index 1: start=0xe0000000 end=0xefffffff).
		h.AddFile("/sys/bus/pci/devices/0000:03:00.0/resource",
			"0x00000000f6000000 0x00000000f6ffffff 0x0000000000040200\n"+
				"0x00000000e0000000 0x00000000efffffff 0x000000000014220c\n"+
				"0x0000000000000000 0x0000000000000000 0x0000000000000000\n")

		res := EvaluateCheck(ctx, h, CheckOptions{})
		it, ok := findCheckItem(res.Items, "rebar")
		if !ok || it.OK || !it.Warn || !strings.Contains(it.Detail, "256 MiB") || !strings.Contains(it.Fix, "Above 4G Decoding") {
			t.Fatalf("expected single-GPU rebar WARN, got ok=%v item=%+v", ok, it)
		}
	})

	t.Run("CF28_third_party_vgpu_daemon_dropin_warns", func(t *testing.T) {
		h := newHealthyTwoGPUHost()
		_ = h.MkdirAll("/run/systemd/system", 0o755)
		h.AddFile("/etc/systemd/system/nvidia-vgpud.service.d/geforce-sriov.conf", "[Service]\nEnvironment=LD_PRELOAD=/usr/local/lib/geforce-sriov/libgeforce_sriov.so\n")
		h.AddFile("/etc/systemd/system/nvidia-vgpud.service.d/third-party.conf", "[Service]\nEnvironment=LD_PRELOAD=/usr/lib/libthirdparty_vgpu.so\n")

		res := EvaluateCheck(ctx, h, CheckOptions{})
		it, ok := findCheckItem(res.Items, "vgpu-daemon-dropin")
		if !ok || it.OK || !it.Warn || !strings.Contains(it.Detail, "third-party.conf") {
			t.Fatalf("expected vgpu-daemon-dropin WARN for foreign LD_PRELOAD, got ok=%v item=%+v", ok, it)
		}
	})
}

func TestWaveE2_Uninstall_Initramfs_AppArmor_Hooks_DMs_AndLaptopReminder(t *testing.T) {
	ctx := context.Background()
	h := sys.NewFakeHost()
	h.Kernel = "6.14.2-1-default"
	_ = h.MkdirAll("/run/systemd/system", 0o755)

	// Portable chassis + masked sleep + manual nvidia-no-d3.conf (S6-M2).
	h.AddFile("/sys/class/dmi/id/chassis_type", "10\n")
	h.AddSymlink("/etc/systemd/system/sleep.target", "/dev/null")
	h.AddFile("/etc/modprobe.d/nvidia-no-d3.conf", "options nvidia NVreg_DynamicPowerManagement=0\n")

	// Managed modprobe, initramfs omit/backup, hooks, non-alias DM drop-ins, AppArmor local rules.
	h.AddFile(driver.ModprobeDisplayPath, "options nvidia_drm modeset=1 fbdev=0 gpu_allow=0x300\n")
	h.AddFile(driver.DracutOmitConfigPath, driver.DracutOmitConfigContent)
	h.AddFile(driver.InitramfsBackupDir+"/etc/mkinitcpio.conf", "MODULES=(btrfs nvidia)\n")
	h.AddFile("/etc/mkinitcpio.conf", "MODULES=(btrfs)\n")
	h.AddFile(driver.LegacyPacmanHookPath, "[Trigger]\n")
	h.AddFile(driver.ZypperCommitHookPath, "#!/bin/sh\n")
	h.AddFile(driver.PostinstHookPath, "#!/bin/sh\n")
	h.AddFile("/etc/systemd/system/greetd.service.d/geforce-sriov.conf", "[Unit]\n")
	h.AddFile("/etc/systemd/system/cosmic-greeter.service.d/geforce-sriov.conf", "[Unit]\n")

	h.AddFile("/sys/module/apparmor/parameters/enabled", "Y\n")
	h.AddFile(vm.AppArmorLibvirtProfilePath, "# profile\n")
	h.AddFile(vm.AppArmorLibvirtLocalPath, "# user rule\n/var/user/** r,\n"+vm.RenderAppArmorLibvirtLocalBlock("/usr/local/bin"))
	h.LookPaths["apparmor_parser"] = "/sbin/apparmor_parser"

	// BLS dracut target image for S6-M1.
	h.AddFile("/etc/machine-id", "0123456789abcdef0123456789abcdef\n")
	blsImg := "/efi/0123456789abcdef0123456789abcdef/" + h.Kernel + "/initrd"
	h.AddFile(blsImg, "old-initrd")
	h.LookPaths["dracut"] = "/usr/bin/dracut"

	var calls []string
	h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
		calls = append(calls, name+" "+strings.Join(args, " "))
		return sys.ExecResult{}, nil
	}

	var out, errBuf bytes.Buffer
	rc := RunUninstall(ctx, h, UninstallOptions{}, &out, &errBuf)
	if rc != ExitOK {
		t.Fatalf("uninstall failed (rc=%d): stdout=%s\nstderr=%s", rc, out.String(), errBuf.String())
	}

	for _, gone := range []string{
		driver.ModprobeDisplayPath,
		driver.DracutOmitConfigPath,
		driver.LegacyPacmanHookPath,
		driver.ZypperCommitHookPath,
		driver.PostinstHookPath,
		"/etc/systemd/system/greetd.service.d/geforce-sriov.conf",
		"/etc/systemd/system/cosmic-greeter.service.d/geforce-sriov.conf",
	} {
		if pathExists(h, gone) {
			t.Errorf("expected %s removed on uninstall", gone)
		}
	}

	// Backup restored for mkinitcpio.conf.
	mkData, _ := h.ReadFile("/etc/mkinitcpio.conf")
	if string(mkData) != "MODULES=(btrfs nvidia)\n" {
		t.Errorf("expected mkinitcpio.conf restored from backup, got %q", string(mkData))
	}

	// AppArmor local block stripped cleanly while user rule preserved + reloaded.
	aaData, _ := h.ReadFile(vm.AppArmorLibvirtLocalPath)
	if strings.Contains(string(aaData), vm.AppArmorBeginMarker) || !strings.Contains(string(aaData), "/var/user/** r,") {
		t.Errorf("expected AppArmor managed block stripped and user rule preserved, got:\n%s", string(aaData))
	}
	joinedCalls := strings.Join(calls, "\n")
	if !strings.Contains(joinedCalls, "apparmor_parser -r "+vm.AppArmorLibvirtProfilePath) {
		t.Errorf("expected apparmor_parser -r reload on uninstall, calls:\n%s", joinedCalls)
	}
	if !strings.Contains(joinedCalls, "dracut --force "+blsImg+" "+h.Kernel) {
		t.Errorf("expected BLS-aware dracut command for %s, calls:\n%s", blsImg, joinedCalls)
	}

	// Laptop post-uninstall reminder emitted cleanly.
	txt := out.String()
	if !strings.Contains(txt, "Laptop reminder:") || !strings.Contains(txt, "systemctl unmask") || !strings.Contains(txt, "/etc/modprobe.d/nvidia-no-d3.conf") {
		t.Errorf("expected laptop post-uninstall reminder in stdout, got:\n%s", txt)
	}
}
