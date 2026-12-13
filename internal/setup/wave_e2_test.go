// SPDX-License-Identifier: MIT

package setup

import (
	"bytes"
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/noon-at-cgn/geforce-sriov/internal/activate"
	"github.com/noon-at-cgn/geforce-sriov/internal/config"
	"github.com/noon-at-cgn/geforce-sriov/internal/driver"
	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
	"github.com/noon-at-cgn/geforce-sriov/internal/vm"
)

func TestWaveE2_CF27_FilterUnsupportedGPUsFromAutoSelect(t *testing.T) {
	h := sys.NewFakeHost()
	// Slot 1: unsupported GTX 1050 Ti (0x1c82), Slot 2: supported RTX 4080 (0x2704)
	addFakeGPU(h, "0000:01:00.0", 0x1c82, true, 0)
	addFakeGPU(h, "0000:03:00.0", 0x2704, false, 4)

	var out, errOut bytes.Buffer
	rc := Run(context.Background(), h, &fakePatcher{}, []string{
		"--yes", "--dry-run", "--skip-driver", "--guest-tools", "off",
	}, nil, &out, &errOut)
	if rc != ExitOK {
		t.Fatalf("expected ExitOK with mixed unsupported+supported GPUs, got %d (stderr=%s)", rc, errOut.String())
	}
	txt := out.String()
	if !strings.Contains(txt, "skipping unsupported NVIDIA GPU 0000:01:00.0 (10de:1c82)") {
		t.Fatalf("expected skip warning for unsupported GPU, got:\n%s", txt)
	}
	if !strings.Contains(txt, "--gpu 0000:03:00.0") || strings.Contains(txt, "--gpu 0000:01:00.0") {
		t.Fatalf("expected only supported GPU 0000:03:00.0 auto-selected, got:\n%s", txt)
	}

	// Explicit --gpu on unsupported GPU is refused without --force.
	out.Reset()
	errOut.Reset()
	rc = Run(context.Background(), h, &fakePatcher{}, []string{
		"--yes", "--dry-run", "--skip-driver", "--gpu", "0000:01:00.0", "--guest-tools", "off",
	}, nil, &out, &errOut)
	if rc != ExitRefused {
		t.Fatalf("expected ExitRefused for explicit unsupported GPU without --force, got %d (stderr=%s)", rc, errOut.String())
	}
	if !strings.Contains(errOut.String(), "not a supported Ampere, Ada, or Blackwell GPU") {
		t.Fatalf("unexpected error for explicit unsupported GPU: %s", errOut.String())
	}

	// Explicit --gpu on unsupported GPU allowed with --force.
	out.Reset()
	errOut.Reset()
	rc = Run(context.Background(), h, &fakePatcher{}, []string{
		"--yes", "--dry-run", "--skip-driver", "--force", "--gpu", "0000:01:00.0", "--guest-tools", "off",
	}, nil, &out, &errOut)
	if rc != ExitOK {
		t.Fatalf("expected ExitOK for explicit unsupported GPU with --force, got %d (stderr=%s)", rc, errOut.String())
	}
}

func TestWaveE2_CF16_DesktopDefaultsHostCUDAAndSkipDriverResyncs32Bit(t *testing.T) {
	t.Run("desktop_defaults_host_cuda_on_unless_explicit_off", func(t *testing.T) {
		h := sys.NewFakeHost()
		addFakeGPU(h, "0000:03:00.0", 0x2704, true, 4)

		var out, errOut bytes.Buffer
		rc := Run(context.Background(), h, &fakePatcher{}, []string{
			"--yes", "--dry-run", "--skip-driver", "--host-display", "desktop", "--guest-tools", "off",
		}, nil, &out, &errOut)
		if rc != ExitOK {
			t.Fatalf("desktop dry-run failed (rc=%d): %s", rc, errOut.String())
		}
		if !strings.Contains(out.String(), "Host GPU use: display=desktop, CUDA=on") {
			t.Fatalf("expected host_cuda=on default under host_display=desktop, got:\n%s", out.String())
		}

		// Explicit --host-cuda off stays off and reproduces --host-cuda off.
		out.Reset()
		errOut.Reset()
		rc = Run(context.Background(), h, &fakePatcher{}, []string{
			"--yes", "--dry-run", "--skip-driver", "--host-display", "desktop", "--host-cuda", "off", "--guest-tools", "off",
		}, nil, &out, &errOut)
		if rc != ExitOK {
			t.Fatalf("desktop + host-cuda off failed (rc=%d): %s", rc, errOut.String())
		}
		txt := out.String()
		if !strings.Contains(txt, "Host GPU use: display=desktop, CUDA=off") {
			t.Fatalf("expected CUDA=off when explicitly disabled, got:\n%s", txt)
		}
		if !strings.Contains(txt, "--host-cuda off") {
			t.Fatalf("expected reproducible command to preserve --host-cuda off, got:\n%s", txt)
		}
	})

	t.Run("skip_driver_resyncs_32bit_desktop_libs_and_surfaces_warnings", func(t *testing.T) {
		h := sys.NewFakeHost()
		h.UID = 0
		h.Kernel = "6.14.0-1-pve"
		h.AddFile("/proc/cmdline", "module_blacklist=nvidia\n")
		addFakeGPU(h, "0000:03:00.0", 0x2704, true, 4)
		h.AddFile("/proc/modules", "nvidia 100 0 - Live 0x0\n")
		h.AddFile("/sys/module/nvidia/version", "620.70.04\n")
		h.AddFile("/etc/geforce-sriov/config", "bdfs=0000:03:00.0\nhost_display=desktop\nhost_cuda=on\n")
		h.AddFile(config.DriverBuildPath, "kernel=6.14.0-1-pve\ndriver_version=620.70.04\nlinux_pkg_path=/var/lib/geforce-sriov/nvidia/NVIDIA-Linux-x86_64-620.73.04-grid.run\nlinux_pkg_version=620.73.04\n")
		h.AddFileBytes("/var/lib/geforce-sriov/nvidia/NVIDIA-Linux-x86_64-620.73.04-grid.run", []byte("#!/bin/sh\n"), 0o755)
		_ = h.MkdirAll("/usr/lib/x86_64-linux-gnu", 0o755)
		_ = h.MkdirAll("/usr/lib/i386-linux-gnu", 0o755)
		h.LookPaths["ldconfig"] = "/sbin/ldconfig"
		h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			if name == "sh" && len(args) >= 4 && args[1] == "--extract-only" && args[2] == "--target" {
				dir := args[3]
				h.AddFileBytes(filepath.Join(dir, "libGLX_nvidia.so.620.73.04"), []byte("GLX64"), 0o755)
				h.AddFileBytes(filepath.Join(dir, "libEGL_nvidia.so.620.73.04"), []byte("EGL64"), 0o755)
				h.AddFileBytes(filepath.Join(dir, "libcuda.so.620.73.04"), []byte("CUDA64"), 0o755)
				h.AddFileBytes(filepath.Join(dir, "32", "libGLX_nvidia.so.620.73.04"), []byte("GLX32"), 0o755)
				h.AddFileBytes(filepath.Join(dir, "32", "libnvidia-ml.so.620.73.04"), []byte("NVML32"), 0o755)
			}
			return sys.ExecResult{}, nil
		}

		var out, errOut bytes.Buffer
		// Phase 1: without 32-bit libc.so.6, setup --skip-driver surfaces the 32-bit multilib warning cleanly.
		rc := Run(context.Background(), h, &fakePatcher{}, []string{
			"--yes", "--skip-driver", "--host-display", "desktop", "--guest-tools", "off",
		}, nil, &out, &errOut)
		if rc != ExitOK {
			t.Fatalf("setup --skip-driver desktop (no multilib) failed (rc=%d): stderr=%s\nstdout=%s", rc, errOut.String(), out.String())
		}
		if !strings.Contains(out.String(), "Warning: 32-bit multilib not detected") {
			t.Fatalf("expected 32-bit multilib warning surfaced to user, got:\n%s", out.String())
		}

		// Phase 2: after user installs 32-bit libc, re-running --skip-driver installs 32-bit compat libs!
		h.AddFileBytes("/usr/lib/i386-linux-gnu/libc.so.6", []byte("LIBC32"), 0o755)
		out.Reset()
		errOut.Reset()
		rc = Run(context.Background(), h, &fakePatcher{}, []string{
			"--yes", "--skip-driver", "--host-display", "desktop", "--guest-tools", "off",
		}, nil, &out, &errOut)
		if rc != ExitOK {
			t.Fatalf("setup --skip-driver desktop resync failed (rc=%d): stderr=%s\nstdout=%s", rc, errOut.String(), out.String())
		}
		if _, err := h.Stat("/usr/lib/i386-linux-gnu/libGLX_nvidia.so.620.70.04"); err != nil {
			t.Fatalf("expected 32-bit libGLX_nvidia.so.<hostVer> synced under --skip-driver: %v\nstdout=%s", err, out.String())
		}
		if _, err := h.Stat("/usr/lib/i386-linux-gnu/libnvidia-ml.so.620.70.04"); err != nil {
			t.Fatalf("expected 32-bit libnvidia-ml.so.<hostVer> synced under --skip-driver: %v", err)
		}
		if !strings.Contains(out.String(), "Synced ") {
			t.Fatalf("expected Synced host desktop/32-bit notice, got:\n%s", out.String())
		}
	})
}

func TestWaveE2_CF11_CF30_HostDisplayGPUAndHostFBDevFlags(t *testing.T) {
	h := sys.NewFakeHost()
	h.UID = 0
	// Hybrid iGPU (Intel boot_vga=1) + NVIDIA dGPU (boot_vga=0)
	h.AddFile("/sys/bus/pci/devices/0000:00:02.0/vendor", "0x8086\n")
	h.AddFile("/sys/bus/pci/devices/0000:00:02.0/device", "0x4680\n")
	h.AddFile("/sys/bus/pci/devices/0000:00:02.0/class", "0x030000\n")
	h.AddFile("/sys/bus/pci/devices/0000:00:02.0/boot_vga", "1\n")
	addFakeGPU(h, "0000:01:00.0", 0x2704, false, 4)

	var out, errOut bytes.Buffer
	rc := Run(context.Background(), h, &fakePatcher{}, []string{
		"--yes", "--dry-run", "--skip-driver",
		"--host-display", "desktop",
		"--host-display-gpu", "01:00.0",
		"--host-fbdev", "on",
		"--guest-tools", "off",
	}, nil, &out, &errOut)
	if rc != ExitOK {
		t.Fatalf("expected ExitOK for --host-display-gpu + --host-fbdev, got %d (stderr=%s)", rc, errOut.String())
	}
	txt := out.String()
	if !strings.Contains(txt, "display-gpu=0000:01:00.0") || !strings.Contains(txt, "fbdev=on") {
		t.Fatalf("expected display-gpu and fbdev in plan summary, got:\n%s", txt)
	}
	if !strings.Contains(txt, "--host-display-gpu 0000:01:00.0") || !strings.Contains(txt, "--host-fbdev on") {
		t.Fatalf("expected reproducible command to include --host-display-gpu and --host-fbdev, got:\n%s", txt)
	}

	// Verify reboot check honors cfg.WantHostFBDev() with host_fbdev=on on desktop.
	h.AddFile("/proc/modules", "nvidia 100 0 - Live 0x0\nnvidia_drm 50 0 - Live 0x0\n")
	h.AddFile("/sys/module/nvidia_drm/parameters/fbdev", "N\n")
	cfg := config.Default()
	cfg.HostDisplay = config.HostDisplayDesktop
	cfg.HostFBDev = config.HostFBDevOn
	need, reason := checkRebootNeededForConfig(h, cfg, activate.LivepatchPlan{}, nil, nil, nil, initialNvidiaState{Loaded: true})
	if !need || !strings.Contains(reason, "fbdev=1") {
		t.Fatalf("expected reboot needed when live fbdev=N and host_fbdev=on, got need=%v reason=%q", need, reason)
	}
}

func TestWaveE2_CF12_NonAliasDMDropInsAndModprobeDisplayPersist(t *testing.T) {
	h := sys.NewFakeHost()
	h.UID = 0
	h.Kernel = "6.14.0-1-pve"
	_ = h.MkdirAll("/run/systemd/system", 0o755)
	addFakeGPU(h, "0000:03:00.0", 0x2704, true, 4)
	h.AddFile("/proc/modules", "nvidia 100 0 - Live 0x0\n")
	h.UnitsEnabled["greetd.service"] = true
	h.UnitsEnabled["cosmic-greeter.service"] = true
	h.LookPaths["systemctl"] = "/usr/bin/systemctl"

	var out, errOut bytes.Buffer
	rc := Run(context.Background(), h, &fakePatcher{}, []string{
		"--yes", "--skip-driver", "--host-display", "desktop", "--host-cuda", "off", "--guest-tools", "off",
	}, nil, &out, &errOut)
	if rc != ExitOK {
		t.Fatalf("setup desktop failed (rc=%d): stderr=%s\nstdout=%s", rc, errOut.String(), out.String())
	}

	for _, dropIn := range []string{
		"/etc/systemd/system/display-manager.service.d/geforce-sriov.conf",
		"/etc/systemd/system/greetd.service.d/geforce-sriov.conf",
		"/etc/systemd/system/cosmic-greeter.service.d/geforce-sriov.conf",
	} {
		if _, err := h.Stat(dropIn); err != nil {
			t.Fatalf("expected DM drop-in %s installed: %v", dropIn, err)
		}
	}
	if _, err := h.Stat("/etc/systemd/system/sddm.service.d/geforce-sriov.conf"); err == nil {
		t.Fatalf("disabled sddm.service must not receive a drop-in")
	}
	dispModprobe, err := h.ReadFile(driver.ModprobeDisplayPath)
	if err != nil || !strings.Contains(string(dispModprobe), "options nvidia_drm") {
		t.Fatalf("expected %s persisted with nvidia_drm options, got %q (err=%v)", driver.ModprobeDisplayPath, string(dispModprobe), err)
	}

	// Switching to --host-display off removes all non-alias DM drop-ins and ModprobeDisplayPath.
	out.Reset()
	errOut.Reset()
	rc = Run(context.Background(), h, &fakePatcher{}, []string{
		"--yes", "--skip-driver", "--host-display", "off", "--host-cuda", "off", "--guest-tools", "off",
	}, nil, &out, &errOut)
	if rc != ExitOK {
		t.Fatalf("setup off failed (rc=%d): stderr=%s", rc, errOut.String())
	}
	for _, dropIn := range []string{
		"/etc/systemd/system/display-manager.service.d/geforce-sriov.conf",
		"/etc/systemd/system/greetd.service.d/geforce-sriov.conf",
		"/etc/systemd/system/cosmic-greeter.service.d/geforce-sriov.conf",
	} {
		if _, err := h.Lstat(dropIn); err == nil {
			t.Fatalf("expected DM drop-in %s removed on host_display=off", dropIn)
		}
	}
}

func TestWaveE2_CF23_CF24_CF25_InitramfsDistroPkgsAndSecureBoot(t *testing.T) {
	t.Run("CF23_apply_omits_early_kms_and_refreshes_initramfs", func(t *testing.T) {
		h := sys.NewFakeHost()
		h.UID = 0
		h.Kernel = "6.14.0-arch1-1"
		addFakeGPU(h, "0000:03:00.0", 0x2704, false, 4)
		h.AddFile("/proc/modules", "nvidia 100 0 - Live 0x0\n")
		h.AddFile("/etc/mkinitcpio.conf", "MODULES=(btrfs nvidia nvidia_modeset nvidia_drm)\n")
		h.LookPaths["mkinitcpio"] = "/usr/bin/mkinitcpio"
		mkRan := false
		h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			if name == "mkinitcpio" && len(args) == 1 && args[0] == "-P" {
				mkRan = true
			}
			return sys.ExecResult{}, nil
		}

		var out, errOut bytes.Buffer
		rc := Run(context.Background(), h, &fakePatcher{}, []string{
			"--yes", "--skip-driver", "--guest-tools", "off",
		}, nil, &out, &errOut)
		if rc != ExitOK {
			t.Fatalf("setup failed (rc=%d): stderr=%s\nstdout=%s", rc, errOut.String(), out.String())
		}
		gotMK, _ := h.ReadFile("/etc/mkinitcpio.conf")
		if strings.Contains(string(gotMK), "nvidia") {
			t.Fatalf("expected early-KMS nvidia stripped from mkinitcpio.conf, got:\n%s", string(gotMK))
		}
		if !mkRan {
			t.Fatalf("expected mkinitcpio -P called during apply")
		}
	})

	t.Run("CF24_conflicting_distro_nvidia_packages_refused_with_remove_hint", func(t *testing.T) {
		h := sys.NewFakeHost()
		addFakeGPU(h, "0000:03:00.0", 0x2704, false, 4)
		h.LookPaths["dpkg-query"] = "/usr/bin/dpkg-query"
		h.LookPaths["apt-get"] = "/usr/bin/apt-get"
		h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			if name == "dpkg-query" {
				return sys.ExecResult{Stdout: "install ok installed\tnvidia-driver-580-open\n"}, nil
			}
			return sys.ExecResult{}, nil
		}

		var out, errOut bytes.Buffer
		rc := Run(context.Background(), h, &fakePatcher{}, []string{
			"--yes", "--guest-tools", "off",
		}, nil, &out, &errOut)
		if rc != ExitRefused {
			t.Fatalf("expected ExitRefused when conflicting distro nvidia package is installed, got %d (stderr=%s)", rc, errOut.String())
		}
		if !strings.Contains(errOut.String(), "nvidia-driver-580-open") || !strings.Contains(errOut.String(), "sudo apt purge") {
			t.Fatalf("expected package name and apt purge hint in stderr, got:\n%s", errOut.String())
		}
	})

	t.Run("CF25_secure_boot_without_mok_keys_refused_early", func(t *testing.T) {
		h := sys.NewFakeHost()
		addFakeGPU(h, "0000:03:00.0", 0x2704, false, 4)
		h.AddFileBytes("/sys/firmware/efi/efivars/SecureBoot-8be4df61-93ca-11d2-aa0d-00e098032b8c", []byte{6, 0, 0, 0, 1}, 0o444)
		h.AddFile("/sys/kernel/security/lockdown", "none [integrity] confidentiality\n")

		var out, errOut bytes.Buffer
		rc := Run(context.Background(), h, &fakePatcher{}, []string{
			"--yes", "--guest-tools", "off",
		}, nil, &out, &errOut)
		if rc != ExitRefused {
			t.Fatalf("expected ExitRefused when Secure Boot is enabled without MOK keys, got %d (stderr=%s)", rc, errOut.String())
		}
		if !strings.Contains(errOut.String(), "UEFI Secure Boot is enabled") || !strings.Contains(errOut.String(), "LOCKDOWN_PCI_ACCESS") {
			t.Fatalf("expected Secure Boot and Lockdown diagnostic, got:\n%s", errOut.String())
		}
	})
}

func TestWaveE2_CF26_CF28_AppArmorSELinuxPersistentAndOpenSUSEHeaders(t *testing.T) {
	t.Run("CF26_apparmor_local_dropin_and_reload", func(t *testing.T) {
		h := sys.NewFakeHost()
		_ = h.MkdirAll("/etc/libvirt", 0o755)
		h.AddFile("/sys/module/apparmor/parameters/enabled", "Y\n")
		h.AddFile(vm.AppArmorLibvirtProfilePath, "# libvirtd profile\n")
		h.AddFile(vm.AppArmorLibvirtLocalPath, "# user custom rule\n/var/custom/** r,\n")
		h.LookPaths["apparmor_parser"] = "/sbin/apparmor_parser"
		reloaded := false
		h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			if name == "apparmor_parser" && len(args) == 2 && args[0] == "-r" && args[1] == vm.AppArmorLibvirtProfilePath {
				reloaded = true
			}
			return sys.ExecResult{}, nil
		}

		var out bytes.Buffer
		if err := installLibvirtQEMUHook(h, "/usr/local/bin", &out); err != nil {
			t.Fatalf("installLibvirtQEMUHook failed: %v", err)
		}
		got, err := h.ReadFile(vm.AppArmorLibvirtLocalPath)
		if err != nil {
			t.Fatalf("read AppArmor local file: %v", err)
		}
		txt := string(got)
		if !strings.Contains(txt, "/var/custom/** r,") {
			t.Fatalf("expected user AppArmor rule preserved, got:\n%s", txt)
		}
		if !strings.Contains(txt, vm.AppArmorBeginMarker) || !strings.Contains(txt, vm.AppArmorEndMarker) || !strings.Contains(txt, "/usr/local/bin/geforce-sriov PUx,") {
			t.Fatalf("expected managed AppArmor block, got:\n%s", txt)
		}
		if !reloaded {
			t.Fatalf("expected apparmor_parser -r %s invoked", vm.AppArmorLibvirtProfilePath)
		}
	})

	t.Run("CF28_selinux_semanage_fcontext_and_restorecon_with_m_fallback", func(t *testing.T) {
		h := sys.NewFakeHost()
		_ = h.MkdirAll("/etc/libvirt", 0o755)
		h.AddFile("/sys/fs/selinux/enforce", "1\n")
		h.LookPaths["semanage"] = "/usr/sbin/semanage"
		h.LookPaths["restorecon"] = "/usr/sbin/restorecon"
		h.LookPaths["chcon"] = "/usr/bin/chcon"

		var calls []string
		h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			calls = append(calls, name+" "+strings.Join(args, " "))
			if name == "semanage" && len(args) >= 2 && args[1] == "-a" {
				return sys.ExecResult{ExitCode: 1, Stderr: "File context already defined"}, nil
			}
			return sys.ExecResult{}, nil
		}

		var out bytes.Buffer
		if err := installLibvirtQEMUHook(h, "/usr/local/bin", &out); err != nil {
			t.Fatalf("installLibvirtQEMUHook failed: %v", err)
		}
		joined := strings.Join(calls, "\n")
		if !strings.Contains(joined, "semanage fcontext -a -t bin_t "+vm.LibvirtHookMainPath) ||
			!strings.Contains(joined, "semanage fcontext -m -t bin_t "+vm.LibvirtHookMainPath) ||
			!strings.Contains(joined, "restorecon -F "+vm.LibvirtHookMainPath) {
			t.Fatalf("expected semanage -a -> -m -> restorecon sequence, got:\n%s", joined)
		}
		if strings.Contains(joined, "chcon ") {
			t.Fatalf("must not fall back to chcon when semanage+restorecon succeeded:\n%s", joined)
		}
	})

	t.Run("CF28_opensuse_rolling_header_tip", func(t *testing.T) {
		h := sys.NewFakeHost()
		h.AddFile("/etc/os-release", "ID=\"opensuse-tumbleweed\"\n")
		h.LookPaths["rpm"] = "/usr/bin/rpm"
		h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			if name == "rpm" {
				return sys.ExecResult{ExitCode: 1}, nil
			}
			return sys.ExecResult{}, nil
		}
		tip := checkRollingHeadersMeta(context.Background(), h, vm.HypervisorLibvirt, "6.14.2-1-default")
		if !strings.Contains(tip, "kernel-default-devel") || !strings.Contains(tip, "zypper install kernel-default-devel") {
			t.Fatalf("expected openSUSE header tip, got %q", tip)
		}
	})
}
