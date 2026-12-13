package driver

import (
	"bytes"
	"compress/gzip"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
)

func TestR2_DiscoverMOKKeys_PriorityOrder(t *testing.T) {
	// 1. Enrolled distro/user keys must beat auto-generated /var/lib/dkms/mok.{key,pub}.
	fh := sys.NewFakeHost()
	fh.AddFile("/var/lib/dkms/mok.key", "dkms-key")
	fh.AddFile("/var/lib/dkms/mok.pub", "dkms-pub")
	fh.AddFile("/root/mok/MOK.priv", "root-key")
	fh.AddFile("/root/mok/MOK.der", "root-der")
	priv, cert, ok := DiscoverMOKKeys(fh)
	if !ok || priv != "/root/mok/MOK.priv" || cert != "/root/mok/MOK.der" {
		t.Fatalf("expected /root/mok to beat /var/lib/dkms, got (%q, %q, %v)", priv, cert, ok)
	}

	// 2. Fedora akmods beats /root/mok and /var/lib/dkms.
	fh.AddFile("/etc/pki/akmods/private/private_key.priv", "ak-key")
	fh.AddFile("/etc/pki/akmods/certs/public_key.der", "ak-der")
	priv, cert, ok = DiscoverMOKKeys(fh)
	if !ok || priv != "/etc/pki/akmods/private/private_key.priv" || cert != "/etc/pki/akmods/certs/public_key.der" {
		t.Fatalf("expected akmods to beat /root/mok and /var/lib/dkms, got (%q, %q, %v)", priv, cert, ok)
	}

	// 3. Ubuntu shim-signed beats akmods, /root/mok, and /var/lib/dkms.
	fh.AddFile("/var/lib/shim-signed/mok/MOK.priv", "shim-key")
	fh.AddFile("/var/lib/shim-signed/mok/MOK.der", "shim-der")
	priv, cert, ok = DiscoverMOKKeys(fh)
	if !ok || priv != "/var/lib/shim-signed/mok/MOK.priv" || cert != "/var/lib/shim-signed/mok/MOK.der" {
		t.Fatalf("expected shim-signed to beat akmods/root/dkms, got (%q, %q, %v)", priv, cert, ok)
	}

	// 4. Explicit /etc/dkms/framework.conf always wins first.
	fh.AddFile("/etc/dkms/framework.conf", "mok_signing_key=/custom/MOK.priv\nmok_certificate=/custom/MOK.der\n")
	fh.AddFile("/custom/MOK.priv", "fw-key")
	fh.AddFile("/custom/MOK.der", "fw-der")
	priv, cert, ok = DiscoverMOKKeys(fh)
	if !ok || priv != "/custom/MOK.priv" || cert != "/custom/MOK.der" {
		t.Fatalf("expected framework.conf to win first, got (%q, %q, %v)", priv, cert, ok)
	}
}

func TestR2_DKMSHelperModules_SignUnderSecureBootAndFailClosed(t *testing.T) {
	ctx := context.Background()
	kver := "6.12.5-fedora"
	srcRoot := "/src/geforce-sriov"

	makeGZ := func(content string) []byte {
		var buf bytes.Buffer
		gw := gzip.NewWriter(&buf)
		_, _ = gw.Write([]byte(content))
		_ = gw.Close()
		return buf.Bytes()
	}

	newSBHost := func(withMOK bool) *sys.FakeHost {
		fh := sys.NewFakeHost()
		fh.Kernel = kver
		fh.LookPaths["dkms"] = "/usr/sbin/dkms"
		fh.AddFile(srcRoot+"/kernel/geforce_sriov.c", "/* helper */\n")
		fh.AddFile(srcRoot+"/kernel/Kbuild", "obj-m := geforce_sriov.o\n")
		fh.AddFile(srcRoot+"/kernel/Makefile", "modules:\n")
		fh.AddFile(srcRoot+"/kernel/dkms.conf", "PACKAGE_NAME=\"geforce-sriov\"\nPACKAGE_VERSION=\"0.6.4\"\n")
		fh.AddFile(srcRoot+"/include/gs_devices.h", "/* devices */\n")

		fh.AddFile(srcRoot+"/kernel-plm/main.c", "/* plm */\n")
		fh.AddFile(srcRoot+"/kernel-plm/Kbuild", "obj-m := geforce_sriov_plm.o\n")
		fh.AddFile(srcRoot+"/kernel-plm/Makefile", "modules:\n")
		fh.AddFile(srcRoot+"/kernel-plm/dkms.conf", "PACKAGE_NAME=\"geforce-sriov-plm\"\nPACKAGE_VERSION=\"0.6.4\"\n")

		// Secure Boot ON via efivars (4-byte attrs + 0x01).
		fh.AddFileBytes("/sys/firmware/efi/efivars/SecureBoot-8be4df61-93ca-11d2-aa0d-00e098032b8c", []byte{6, 0, 0, 0, 1}, 0o644)
		fh.AddFile("/lib/modules/"+kver+"/build/scripts/sign-file", "#!/bin/sh\n")
		if withMOK {
			// Both akmods and unenrolled dkms keys exist -> must sign with akmods!
			fh.AddFile("/var/lib/dkms/mok.key", "dkms-key")
			fh.AddFile("/var/lib/dkms/mok.pub", "dkms-pub")
			fh.AddFile("/etc/pki/akmods/private/private_key.priv", "ak-priv")
			fh.AddFile("/etc/pki/akmods/certs/public_key.der", "ak-pub")
		}
		return fh
	}

	t.Run("signs_compressed_dkms_modules_with_enrolled_mok", func(t *testing.T) {
		fh := newSBHost(true)
		var signedWith []string
		depmodCalls := 0
		fh.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			switch {
			case name == "dkms" && len(args) > 0 && args[0] == "install":
				mod := "geforce_sriov"
				for _, a := range args {
					if a == DKMSPLMModuleName {
						mod = "geforce_sriov_plm"
					}
				}
				fh.AddFileBytes("/lib/modules/"+kver+"/updates/dkms/"+mod+".ko.gz", makeGZ("RAW-ELF-"+mod), 0o644)
				return sys.ExecResult{}, nil
			case strings.HasSuffix(name, "scripts/sign-file"):
				signedWith = append(signedWith, args[1]+"|"+args[2])
				koPath := args[3]
				orig, _ := fh.ReadFile(koPath)
				_ = fh.WriteFile(koPath, append(orig, []byte("~SIGNED~")...), 0o600)
				return sys.ExecResult{}, nil
			case name == "depmod":
				depmodCalls++
				return sys.ExecResult{}, nil
			default:
				return sys.ExecResult{}, nil
			}
		}

		if err := InstallDKMSLivepatch(ctx, fh, srcRoot, kver, true); err != nil {
			t.Fatalf("InstallDKMSLivepatch: %v", err)
		}
		if err := InstallDKMSPLMHelper(ctx, fh, srcRoot, kver, true); err != nil {
			t.Fatalf("InstallDKMSPLMHelper: %v", err)
		}
		if err := RebuildHelperModulesForKernel(fh, kver, true, nil); err != nil {
			t.Fatalf("RebuildHelperModulesForKernel: %v", err)
		}

		if len(signedWith) != 4 {
			t.Fatalf("expected 4 sign-file calls (livepatch + plm + 2 rebuilds), got %d (%v)", len(signedWith), signedWith)
		}
		wantKey := "/etc/pki/akmods/private/private_key.priv|/etc/pki/akmods/certs/public_key.der"
		for _, sw := range signedWith {
			if sw != wantKey {
				t.Fatalf("signed with %q, want enrolled akmods key %q", sw, wantKey)
			}
		}
		if depmodCalls != 4 {
			t.Fatalf("expected 4 depmod calls after signing, got %d", depmodCalls)
		}
		for _, mod := range []string{"geforce_sriov", "geforce_sriov_plm"} {
			decompressed, err := ReadDecompressedModule(ctx, fh, "/lib/modules/"+kver+"/updates/dkms/"+mod+".ko.gz", ".ko.gz")
			if err != nil {
				t.Fatalf("ReadDecompressedModule(%s): %v", mod, err)
			}
			if !strings.Contains(string(decompressed), "~SIGNED~") {
				t.Fatalf("%s.ko.gz missing MOK signature after recompression: %q", mod, string(decompressed))
			}
		}
	})

	t.Run("fails_closed_without_mok_keys_under_secure_boot", func(t *testing.T) {
		fh := newSBHost(false)
		fh.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			if name == "dkms" && len(args) > 0 && args[0] == "install" {
				fh.AddFileBytes("/lib/modules/"+kver+"/updates/dkms/geforce_sriov.ko", []byte("RAW-ELF"), 0o644)
			}
			return sys.ExecResult{}, nil
		}
		if err := InstallDKMSLivepatch(ctx, fh, srcRoot, kver, true); err == nil {
			t.Fatalf("expected InstallDKMSLivepatch to fail closed under Secure Boot without MOK keys")
		}
	})

	t.Run("shell_hook_mok_order_aligned", func(t *testing.T) {
		script := renderKernelHookScript("/usr/local/bin")
		shimIdx := strings.Index(script, "/var/lib/shim-signed/mok/MOK.priv")
		akIdx := strings.Index(script, "/etc/pki/akmods/private/private_key.priv")
		rootIdx := strings.Index(script, "/root/mok/MOK.priv")
		dkmsIdx := strings.Index(script, "/var/lib/dkms/mok.key")
		if !(shimIdx > 0 && akIdx > shimIdx && rootIdx > akIdx && dkmsIdx > rootIdx) {
			t.Fatalf("shell hook MOK order misaligned: shim=%d akmods=%d root=%d dkms=%d", shimIdx, akIdx, rootIdx, dkmsIdx)
		}
		if !strings.Contains(script, "mokutil --sb-state") {
			t.Fatalf("shell hook missing mokutil --sb-state fallback")
		}
	})
}

func TestR2_IsConflictingDistroNvidiaPackage_ExpandedCoverage(t *testing.T) {
	mustConflict := []string{
		// Ubuntu/Debian userspace packages
		"nvidia-utils-580",
		"nvidia-utils-580-server",
		"nvidia-compute-utils-580",
		"libnvidia-compute-580",
		"libnvidia-gl-580",
		"libnvidia-decode-580",
		"libnvidia-encode-580",
		"libnvidia-fbc1-580",
		"libnvidia-common-580",
		"libnvidia-cfg1-580",
		"libnvidia-extra-580",
		// Arch/CachyOS packages
		"nvidia-open-zen",
		"opencl-nvidia",
		"lib32-opencl-nvidia",
		"nvidia-settings",
		"nvidia-beta-dkms",
		"nvidia-open-beta-dkms",
		"nvidia-utils-beta",
		"nvidia-580xx-open-dkms",
	}
	for _, pkg := range mustConflict {
		if !isConflictingDistroNvidiaPackage(pkg) {
			t.Fatalf("isConflictingDistroNvidiaPackage(%q) = false, want true", pkg)
		}
	}

	mustAllow := []string{
		"nvidia-container-toolkit",
		"libnvidia-container1",
		"nvidia-docker2",
		"firmware-nvidia-graphics",
		"linux-firmware-nvidia",
		"geforce-sriov",
		"nvidia-vgpu-mgr",
	}
	for _, pkg := range mustAllow {
		if isConflictingDistroNvidiaPackage(pkg) {
			t.Fatalf("isConflictingDistroNvidiaPackage(%q) = true, want false", pkg)
		}
	}
}

func TestR2_DracutForceDriversStripRestoreAndVendorWarning(t *testing.T) {
	fh := sys.NewFakeHost()
	fh.LookPaths["dracut"] = "/usr/bin/dracut"
	origMixed := "# user dracut config\nforce_drivers+=\" vfio_pci nvidia nvidia_drm \"\n"
	origOnlyNV := "force_drivers+=\" nvidia nvidia_modeset \"\n"
	vendorConf := "force_drivers+=\" nvidia_uvm \"\n"
	fh.AddFile("/etc/dracut.conf.d/20-user.conf", origMixed)
	fh.AddFile("/etc/dracut.conf.d/30-nvonly.conf", origOnlyNV)
	fh.AddFile("/usr/lib/dracut/dracut.conf.d/60-vendor.conf", vendorConf)
	fh.AddFile("/etc/booster.yaml", "modules_force_load:\n  - vfio_pci\n  - nvidia_drm\n")

	scan0 := ScanEarlyKMS(fh)
	hasBooster := false
	for _, e := range scan0.Entries {
		if e.Source == "booster" && e.Path == "/etc/booster.yaml" {
			hasBooster = true
		}
	}
	if !hasBooster {
		t.Fatalf("expected ScanEarlyKMS to detect /etc/booster.yaml list entry, got %+v", scan0.Entries)
	}

	res, err := EnsureInitramfsOmitNVIDIA(fh)
	if err != nil {
		t.Fatalf("EnsureInitramfsOmitNVIDIA: %v", err)
	}
	// Vendor /usr/lib/dracut force_drivers warning must be preserved, while /etc/dracut.conf.d files are stripped.
	if len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], "/usr/lib/dracut/dracut.conf.d/60-vendor.conf") {
		t.Fatalf("expected 1 vendor force_drivers warning, got %v", res.Warnings)
	}
	gotMixed, _ := fh.ReadFile("/etc/dracut.conf.d/20-user.conf")
	if strings.Contains(string(gotMixed), "nvidia") || !strings.Contains(string(gotMixed), "vfio_pci") {
		t.Fatalf("unexpected stripped 20-user.conf: %q", string(gotMixed))
	}
	gotOnlyNV, _ := fh.ReadFile("/etc/dracut.conf.d/30-nvonly.conf")
	if !strings.HasPrefix(string(gotOnlyNV), initramfsCommentPrefix) {
		t.Fatalf("expected nvidia-only force_drivers line commented out, got %q", string(gotOnlyNV))
	}

	// Uninstall restores original /etc/dracut.conf.d/*.conf byte-for-byte.
	if _, err := RemoveInitramfsOmitNVIDIA(fh); err != nil {
		t.Fatalf("RemoveInitramfsOmitNVIDIA: %v", err)
	}
	if restored, _ := fh.ReadFile("/etc/dracut.conf.d/20-user.conf"); string(restored) != origMixed {
		t.Fatalf("20-user.conf not restored: got %q, want %q", string(restored), origMixed)
	}
	if restored, _ := fh.ReadFile("/etc/dracut.conf.d/30-nvonly.conf"); string(restored) != origOnlyNV {
		t.Fatalf("30-nvonly.conf not restored: got %q, want %q", string(restored), origOnlyNV)
	}
}

func TestR2_VirtfnPMShutdownGuard_IdempotentAfterSRIOVSuspendGuard(t *testing.T) {
	fh := sys.NewFakeHost()
	fh.AddFile("/tree/nvidia/nv.c", `static int nv_helper(void)
{
    int status = 0;
    return status;
}

static NV_STATUS
nvidia_suspend(
    struct device *dev,
    nv_pm_action_t pm_action,
    NvBool bS0ix
)
{
    NV_STATUS status = NV_OK;
    if (nv->is_pm_unsupported)
    {
        status = NV_ERR_NOT_SUPPORTED;
        goto done;
    }

done:
    return status;
}

static NV_STATUS nvidia_resume(struct device *dev, nv_pm_action_t pm_action)
{
    return NV_OK;
}

NV_STATUS nv_suspend_devices(void)
{
    nvidia_modeset_suspend(0);

    if (pm_action_depth == NV_PM_ACTION_DEPTH_MODESET)
    {
        return NV_OK;
    }
    return NV_OK;
}

static int nv_pmops_suspend(struct device *dev)
{
    NV_STATUS status;

    status = nvidia_suspend(dev, NV_PM_ACTION_STANDBY, NV_FALSE);

    if (status != NV_OK)
        return -EIO;
    return 0;
}

static int nv_pmops_freeze(struct device *dev)
{
    NV_STATUS status;

    status = nvidia_suspend(dev, NV_PM_ACTION_HIBERNATE, NV_FALSE);

    if (status != NV_OK)
        return -EIO;
    return 0;
}

static int nv_pmops_runtime_suspend(struct device *dev)
{
    nv_linux_state_t *nvl = dev_get_drvdata(dev);
    nv_state_t *nv = NV_STATE_PTR(nvl);
    return nv ? 0 : -ENODEV;
}

static int nv_pmops_runtime_resume(struct device *dev)
{
    nv_linux_state_t *nvl = dev_get_drvdata(dev);
    return 0;
}
`)
	fh.AddFile("/tree/nvidia/nv-pci.c", `static void nv_pci_shutdown(struct pci_dev *pci_dev)
{
    nv_linux_state_t *nvl = pci_get_drvdata(pci_dev);
    (void)nvl;
}
`)
	// Apply VirtfnPM -> SRIOVSuspend -> VirtfnPM again (must NOT insert duplicate is_virtfn guard!).
	if err := ApplyVirtfnPMShutdownGuard(fh, "/tree"); err != nil {
		t.Fatalf("ApplyVirtfnPMShutdownGuard #1: %v", err)
	}
	if err := ApplySRIOVSuspendGuard(fh, "/tree", nil); err != nil {
		t.Fatalf("ApplySRIOVSuspendGuard: %v", err)
	}
	afterSuspend, _ := fh.ReadFile("/tree/nvidia/nv.c")
	if err := ApplyVirtfnPMShutdownGuard(fh, "/tree"); err != nil {
		t.Fatalf("ApplyVirtfnPMShutdownGuard #2: %v", err)
	}
	afterReapply, _ := fh.ReadFile("/tree/nvidia/nv.c")
	if !bytes.Equal(afterSuspend, afterReapply) {
		t.Fatalf("ApplyVirtfnPMShutdownGuard after ApplySRIOVSuspendGuard duplicated guard!\n--- before ---\n%s\n--- after ---\n%s",
			string(afterSuspend), string(afterReapply))
	}
	// Verify systemd activate-finish unit contains container/AI Before= targets (P1-1).
	unitBytes, err := os.ReadFile(filepath.Join("..", "..", "systemd", "geforce-sriov-activate-finish.service.in"))
	if err != nil {
		t.Fatalf("read activate-finish unit: %v", err)
	}
	for _, svc := range []string{"docker.service", "containerd.service", "podman.service", "podman-restart.service", "ollama.service", "nvidia-cdi-refresh.service"} {
		if !strings.Contains(string(unitBytes), svc) {
			t.Fatalf("geforce-sriov-activate-finish.service.in missing %s in Before=", svc)
		}
	}
}
