package driver

import (
	"context"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/noon-at-cgn/geforce-sriov/internal/config"
	"github.com/noon-at-cgn/geforce-sriov/internal/devices"
	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
)

func TestCF24_NvidiaOpenBundleMigrationAndDistroPackageConflictDetection(t *testing.T) {
	ctx := context.Background()

	// 1. DetectConflictingDistroNvidiaPackages across dpkg, rpm, and pacman (never false-positive on container toolkit).
	t.Run("dpkg_rpm_pacman_detection", func(t *testing.T) {
		fhDeb := sys.NewFakeHost()
		fhDeb.LookPaths["dpkg-query"] = "/usr/bin/dpkg-query"
		fhDeb.LookPaths["apt-get"] = "/usr/bin/apt-get"
		fhDeb.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			return sys.ExecResult{
				Stdout: "install ok installed\tnvidia-driver-580-open\n" +
					"install ok installed\tnvidia-dkms-580-open\n" +
					"deinstall ok config-files\tnvidia-driver-570\n" +
					"install ok installed\tnvidia-container-toolkit\n" +
					"install ok installed\tgeforce-sriov\n",
			}, nil
		}
		gotDeb := DetectConflictingDistroNvidiaPackages(fhDeb)
		wantDeb := []string{"nvidia-dkms-580-open", "nvidia-driver-580-open"}
		if !reflect.DeepEqual(gotDeb, wantDeb) {
			t.Fatalf("dpkg conflicts = %v, want %v", gotDeb, wantDeb)
		}
		if hint := DistroNvidiaRemoveHint(fhDeb, gotDeb); !strings.HasPrefix(hint, "sudo apt purge ") {
			t.Fatalf("unexpected apt remove hint: %q", hint)
		}

		fhRPM := sys.NewFakeHost()
		fhRPM.LookPaths["rpm"] = "/usr/bin/rpm"
		fhRPM.AddFile("/etc/os-release", "ID=\"opensuse-tumbleweed\"\n")
		fhRPM.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			return sys.ExecResult{
				Stdout: "akmod-nvidia\nnvidia-open-driver-G06-signed-kmp-default\nxorg-x11-drv-nvidia\nlibnvidia-container1\n",
			}, nil
		}
		gotRPM := DetectConflictingDistroNvidiaPackages(fhRPM)
		wantRPM := []string{"akmod-nvidia", "nvidia-open-driver-G06-signed-kmp-default", "xorg-x11-drv-nvidia"}
		if !reflect.DeepEqual(gotRPM, wantRPM) {
			t.Fatalf("rpm conflicts = %v, want %v", gotRPM, wantRPM)
		}
		if hint := DistroNvidiaRemoveHint(fhRPM, gotRPM); !strings.HasPrefix(hint, "sudo zypper remove ") {
			t.Fatalf("unexpected zypper remove hint: %q", hint)
		}

		fhPac := sys.NewFakeHost()
		fhPac.LookPaths["pacman"] = "/usr/bin/pacman"
		fhPac.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			return sys.ExecResult{
				Stdout: "linux-cachyos-nvidia-open\nnvidia-open-dkms\nnvidia-utils\nnvidia-container-toolkit\nlinux-firmware-nvidia\n",
			}, nil
		}
		gotPac := DetectConflictingDistroNvidiaPackages(fhPac)
		wantPac := []string{"linux-cachyos-nvidia-open", "nvidia-open-dkms", "nvidia-utils"}
		if !reflect.DeepEqual(gotPac, wantPac) {
			t.Fatalf("pacman conflicts = %v, want %v", gotPac, wantPac)
		}
		if hint := DistroNvidiaRemoveHint(fhPac, gotPac); !strings.HasPrefix(hint, "sudo pacman -Rns ") {
			t.Fatalf("unexpected pacman remove hint: %q", hint)
		}
	})

	// 2. Without --bundle (HostRunPath == ""), Preflight & Prepare MUST still refuse nvidia-open.
	fhOpen := setupFakeDriverHost(t, "6.12.1-arch1-1", "620.70.04", ".ko")
	baseExec := fhOpen.ExecEnvHandler
	fhOpen.ExecEnvHandler = func(env []string, dir, name string, args []string) (sys.ExecResult, error) {
		if name == "modinfo" {
			return sys.ExecResult{Stdout: "Dual MIT/GPL\n"}, nil
		}
		return baseExec(env, dir, name, args)
	}
	if err := Preflight(ctx, fhOpen, "6.12.1-arch1-1", false); err == nil || !strings.Contains(err.Error(), "open flavor") {
		t.Fatalf("Preflight without bundle must refuse open flavor, got %v", err)
	}
	if _, err := Prepare(ctx, fhOpen, PrepareOptions{
		Config:  config.Default(),
		Patcher: &fakePatcher{},
	}); err == nil || !strings.Contains(err.Error(), "open flavor") {
		t.Fatalf("Prepare without HostRunPath must refuse open flavor, got %v", err)
	}

	// 3. With --bundle (HostRunPath != ""), Prepare allows replacing pre-existing nvidia-open cleanly and emits a warning.
	res, err := Prepare(ctx, fhOpen, PrepareOptions{
		Config:        config.Default(),
		DriverVersion: "620.70.04",
		HostRunPath:   "/tmp/NVIDIA-Linux-x86_64-620.70.04-vgpu-kvm.run",
		Patcher:       &fakePatcher{},
	})
	if err != nil {
		t.Fatalf("Prepare with --bundle HostRunPath must allow replacing nvidia-open, got: %v", err)
	}
	sawOpenWarn := false
	for _, w := range res.Warnings {
		if strings.Contains(w, "open flavor") {
			sawOpenWarn = true
		}
	}
	if !sawOpenWarn {
		t.Fatalf("expected warning about replacing open flavor, got %v", res.Warnings)
	}
}

func TestCF25_SecureBootLockdownAndMOKSigning(t *testing.T) {
	ctx := context.Background()

	t.Run("efivars_mokutil_lockdown_and_mok_discovery", func(t *testing.T) {
		fh := sys.NewFakeHost()
		fh.AddFileBytes("/sys/firmware/efi/efivars/SecureBoot-8be4df61-93ca-11d2-aa0d-00e098032b8c", []byte{6, 0, 0, 0, 1}, 0o444)
		fh.AddFile("/sys/kernel/security/lockdown", "none [integrity] confidentiality\n")
		fh.AddFile("/var/lib/shim-signed/mok/MOK.priv", "PRIV")
		fh.AddFile("/var/lib/shim-signed/mok/MOK.der", "DER")

		st := CheckSecureBootAndLockdown(fh)
		if !st.SecureBootEnabled || st.SecureBootSource != "efivars" {
			t.Fatalf("expected SecureBootEnabled via efivars, got %+v", st)
		}
		if !st.LockdownActive || st.LockdownMode != "integrity" {
			t.Fatalf("expected LockdownActive=true integrity, got %+v", st)
		}
		if !st.HasMOKKeys || st.MOKPrivKey != "/var/lib/shim-signed/mok/MOK.priv" || st.MOKCertDER != "/var/lib/shim-signed/mok/MOK.der" {
			t.Fatalf("unexpected MOK keys: %+v", st)
		}

		// Fallback to mokutil when efivars absent.
		fhMok := sys.NewFakeHost()
		fhMok.LookPaths["mokutil"] = "/usr/bin/mokutil"
		fhMok.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			return sys.ExecResult{Stdout: "SecureBoot enabled\n"}, nil
		}
		stMok := CheckSecureBootAndLockdown(fhMok)
		if !stMok.SecureBootEnabled || stMok.SecureBootSource != "mokutil" || stMok.HasMOKKeys {
			t.Fatalf("unexpected mokutil fallback status: %+v", stMok)
		}
		if diag := stMok.Diagnostic(); !strings.Contains(diag, "-EKEYREJECTED") || !strings.Contains(diag, "mokutil") {
			t.Fatalf("unexpected Secure Boot diagnostic: %q", diag)
		}
	})

	t.Run("prepare_signs_modules_with_mok_and_warns_on_lockdown", func(t *testing.T) {
		fh := setupFakeDriverHost(t, "6.12.1-1-default", "620.70.04", ".ko")
		fh.AddFileBytes("/sys/firmware/efi/efivars/SecureBoot-8be4df61-93ca-11d2-aa0d-00e098032b8c", []byte{6, 0, 0, 0, 1}, 0o444)
		fh.AddFile("/sys/kernel/security/lockdown", "none [integrity] confidentiality\n")
		fh.AddFile("/etc/pki/akmods/private/private_key.priv", "PRIV")
		fh.AddFile("/etc/pki/akmods/certs/public_key.der", "DER")
		fh.AddFile("/lib/modules/6.12.1-1-default/build/scripts/sign-file", "#!/bin/sh\n")

		var signedMods []string
		baseExec := fh.ExecEnvHandler
		fh.ExecEnvHandler = func(env []string, dir, name string, args []string) (sys.ExecResult, error) {
			if strings.HasSuffix(name, "/scripts/sign-file") {
				signedMods = append(signedMods, filepath.Base(args[len(args)-1]))
				return sys.ExecResult{}, nil
			}
			return baseExec(env, dir, name, args)
		}

		res, err := Prepare(ctx, fh, PrepareOptions{
			Config:  config.Default(),
			Patcher: &fakePatcher{},
		})
		if err != nil {
			t.Fatalf("Prepare with Secure Boot + MOK keys: %v", err)
		}
		if !reflect.DeepEqual(signedMods, []string{"nvidia.ko", "nvidia-vgpu-vfio.ko"}) {
			t.Fatalf("signed modules = %v, want [nvidia.ko nvidia-vgpu-vfio.ko]", signedMods)
		}
		sawLockdownWarn := false
		for _, w := range res.Warnings {
			if strings.Contains(w, "LOCKDOWN_PCI_ACCESS") {
				sawLockdownWarn = true
			}
		}
		if !sawLockdownWarn {
			t.Fatalf("expected LOCKDOWN_PCI_ACCESS warning, got %v", res.Warnings)
		}
	})

	t.Run("prepare_fails_fast_when_secure_boot_on_without_mok", func(t *testing.T) {
		fh := setupFakeDriverHost(t, "6.12.1-1-default", "620.70.04", ".ko")
		fh.AddFileBytes("/sys/firmware/efi/efivars/SecureBoot-8be4df61-93ca-11d2-aa0d-00e098032b8c", []byte{6, 0, 0, 0, 1}, 0o444)
		_, err := Prepare(ctx, fh, PrepareOptions{
			Config:  config.Default(),
			Patcher: &fakePatcher{},
		})
		if err == nil || !strings.Contains(err.Error(), "UEFI Secure Boot is enabled") || !strings.Contains(err.Error(), "-EKEYREJECTED") {
			t.Fatalf("expected fast-fail Secure Boot diagnostic, got: %v", err)
		}
	})
}

func TestCF28_OpenSUSEHeadersAndR580Kernel618Hint(t *testing.T) {
	ctx := context.Background()

	// 1. openSUSE header package mapping via HeaderPackageName & HeaderPackageNameForHost.
	if got := HeaderPackageName("6.12.1-1-default"); got != "kernel-default-devel" {
		t.Fatalf("HeaderPackageName(6.12.1-1-default) = %q, want kernel-default-devel", got)
	}
	if got := HeaderPackageName("6.6.50-1-longterm"); got != "kernel-longterm-devel" {
		t.Fatalf("HeaderPackageName(6.6.50-1-longterm) = %q, want kernel-longterm-devel", got)
	}
	fhSUSE := sys.NewFakeHost()
	fhSUSE.AddFile("/etc/os-release", "ID=\"opensuse-leap\"\n")
	if err := CheckKernelHeaders(fhSUSE, "6.12.1-1-rt", ""); err == nil || !strings.Contains(err.Error(), "kernel-rt-devel") {
		t.Fatalf("CheckKernelHeaders on openSUSE = %v, want kernel-rt-devel hint", err)
	}

	// 2. IsKernelNewerThanR580Ceiling boundary checks.
	if IsKernelNewerThanR580Ceiling("6.17.9-arch1-1") {
		t.Fatalf("6.17.9 must not exceed R580 ceiling")
	}
	for _, k := range []string{"6.18.0-arch1-1", "6.19.3-cachyos", "7.0.1-1-pve"} {
		if !IsKernelNewerThanR580Ceiling(k) {
			t.Fatalf("%s must exceed R580 ceiling", k)
		}
	}

	// 3. R580 kbuild failure on Linux 6.19+ emits actionable R620+ / LTS hint; R620 does not.
	fh580 := setupFakeDriverHost(t, "6.19.2-arch1-1", "580.159.01", ".ko")
	baseExec := fh580.ExecEnvHandler
	fh580.ExecEnvHandler = func(env []string, dir, name string, args []string) (sys.ExecResult, error) {
		if name == "make" {
			return sys.ExecResult{ExitCode: 2, Stderr: "error: implicit declaration of function 'foo'"}, nil
		}
		return baseExec(env, dir, name, args)
	}
	_, err := Prepare(ctx, fh580, PrepareOptions{
		Config:  config.Default(),
		Patcher: &fakePatcher{},
	})
	if err == nil || !strings.Contains(err.Error(), "upgrade to an R620+ host bundle") || !strings.Contains(err.Error(), "linux-lts") {
		t.Fatalf("expected R580/6.19+ kbuild hint, got: %v", err)
	}

	fh620 := setupFakeDriverHost(t, "7.0.1-arch1-1", "620.70.04", ".ko")
	baseExec620 := fh620.ExecEnvHandler
	fh620.ExecEnvHandler = func(env []string, dir, name string, args []string) (sys.ExecResult, error) {
		if name == "make" {
			return sys.ExecResult{ExitCode: 2, Stderr: "error: build failed"}, nil
		}
		return baseExec620(env, dir, name, args)
	}
	_, err620 := Prepare(ctx, fh620, PrepareOptions{
		Config:  config.Default(),
		Patcher: &fakePatcher{},
	})
	if err620 == nil || strings.Contains(err620.Error(), "upgrade to an R620+ host bundle") {
		t.Fatalf("R620 kbuild error must not emit R580 upgrade hint, got: %v", err620)
	}
}

func TestWaveB_PipelineAppliesSuspendLifecycleAndHWSResponder(t *testing.T) {
	ctx := context.Background()
	adaBDF, _ := devices.ParsePF("0000:03:00.0")
	cfg := config.Default()
	cfg.BDFs = []devices.BDF{adaBDF}

	for _, tc := range []struct {
		ver     string
		wantHWS bool
	}{
		{"580.159.01", false},
		{"620.70.04", true},
	} {
		t.Run(tc.ver, func(t *testing.T) {
			fh := setupFakeDriverHost(t, "6.12.1-pve", tc.ver, ".ko")
			var gotNVC, gotVFIOC, gotDevicesC string
			baseExec := fh.ExecEnvHandler
			fh.ExecEnvHandler = func(env []string, dir, name string, args []string) (sys.ExecResult, error) {
				if name == "make" {
					if b, err := fh.ReadFile(filepath.Join(dir, "nvidia", "nv.c")); err == nil {
						gotNVC = string(b)
					}
					if b, err := fh.ReadFile(filepath.Join(dir, "nvidia-vgpu-vfio", "nvidia-vgpu-vfio.c")); err == nil {
						gotVFIOC = string(b)
					}
					if b, err := fh.ReadFile(filepath.Join(dir, "nvidia-vgpu-vfio", "vgpu-devices.c")); err == nil {
						gotDevicesC = string(b)
					}
				}
				return baseExec(env, dir, name, args)
			}

			if _, err := Prepare(ctx, fh, PrepareOptions{
				Config:  cfg,
				Patcher: &fakePatcher{},
			}); err != nil {
				t.Fatalf("Prepare(%s): %v", tc.ver, err)
			}
			if !strings.Contains(gotNVC, "gs_sriov_any_pf_has_active_vfs") {
				t.Fatalf("%s: nv.c missing sriov-suspend-guard.patch", tc.ver)
			}
			if !strings.Contains(gotNVC, "WARN_ON(1);\n        return;") {
				t.Fatalf("%s: nv.c missing isr-bh-mutex-guard.patch", tc.ver)
			}
			if !strings.Contains(gotVFIOC, "nv_wait_for_plugin_completion") || !strings.Contains(gotDevicesC, "vgpu_dev_temp->qemu_pid == vgpu_dev->qemu_pid") {
				t.Fatalf("%s: vgpu-vfio missing lifecycle safety patch", tc.ver)
			}
			hasHWS := strings.Contains(gotVFIOC, "vf_hws_bar0_compat")
			if hasHWS != tc.wantHWS {
				t.Fatalf("%s: hasHWS=%v, want %v", tc.ver, hasHWS, tc.wantHWS)
			}
		})
	}
}
