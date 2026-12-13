// SPDX-License-Identifier: MIT

package driver

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/noon-at-cgn/geforce-sriov/internal/config"
	"github.com/noon-at-cgn/geforce-sriov/internal/devices"
	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
)

func TestAuditRound1_P1_3_MkinitcpioModulesAppendAndQuoted(t *testing.T) {
	fh := sys.NewFakeHost()
	fh.LookPaths["mkinitcpio"] = "/usr/bin/mkinitcpio"
	dropin := "/etc/mkinitcpio.conf.d/nvidia.conf"
	orig := "# drop-in\nMODULES+=(btrfs nvidia nvidia_modeset \"nvidia_uvm\" 'nvidia_drm')\nMODULES+=(\n  i915\n  nvidia\n)\n"
	fh.AddFile(dropin, orig)

	scan := ScanEarlyKMS(fh)
	if !scan.HasEarlyKMS || len(scan.Entries) < 2 {
		t.Fatalf("ScanEarlyKMS missed MODULES+=(...) entries: %+v", scan)
	}

	omitRes, err := EnsureInitramfsOmitNVIDIA(fh)
	if err != nil {
		t.Fatalf("EnsureInitramfsOmitNVIDIA: %v", err)
	}
	if len(omitRes.Changed) == 0 {
		t.Fatalf("expected drop-in to be modified")
	}
	after, _ := fh.ReadFile(dropin)
	if strings.Contains(string(after), "nvidia_modeset") || strings.Contains(string(after), "nvidia_uvm") || strings.Contains(string(after), "nvidia_drm") {
		t.Fatalf("stripped drop-in still contains NVIDIA modules:\n%s", string(after))
	}
	if !strings.Contains(string(after), "btrfs") || !strings.Contains(string(after), "i915") {
		t.Fatalf("stripped drop-in lost non-NVIDIA modules:\n%s", string(after))
	}
	if postScan := ScanEarlyKMS(fh); postScan.HasEarlyKMS {
		t.Fatalf("expected zero early-KMS entries after strip, got %+v", postScan)
	}

	// Restore must bring back exact original file.
	if _, err := RemoveInitramfsOmitNVIDIA(fh); err != nil {
		t.Fatalf("RemoveInitramfsOmitNVIDIA: %v", err)
	}
	restored, _ := fh.ReadFile(dropin)
	if string(restored) != orig {
		t.Fatalf("restored drop-in = %q, want %q", string(restored), orig)
	}
}

func TestAuditRound1_P2_7_RefreshInitramfsReturnsErrorsAndArchDracutTarget(t *testing.T) {
	ctx := context.Background()

	t.Run("returns_error_on_command_failure", func(t *testing.T) {
		fh := sys.NewFakeHost()
		fh.LookPaths["mkinitcpio"] = "/usr/bin/mkinitcpio"
		fh.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			return sys.ExecResult{ExitCode: 1, Stderr: "disk full"}, errors.New("exit 1")
		}
		res, err := RefreshInitramfsForKernels(ctx, fh, nil, false)
		if err == nil {
			t.Fatalf("expected RefreshInitramfsForKernels to return error on failure, got nil (res=%+v)", res)
		}
		if len(res.Warnings) == 0 {
			t.Fatalf("expected warning recorded alongside error")
		}
	})

	t.Run("resolveDracutTargetForKernel_finds_arch_pkgbase_and_flavor", func(t *testing.T) {
		fh := sys.NewFakeHost()
		fh.AddFile("/lib/modules/6.12.10-arch1-1/pkgbase", "linux\n")
		fh.AddFile("/boot/initramfs-linux.img", "initrd")
		if got := resolveDracutTargetForKernel(fh, "6.12.10-arch1-1"); got != "/boot/initramfs-linux.img" {
			t.Fatalf("resolveDracutTargetForKernel(pkgbase) = %q, want /boot/initramfs-linux.img", got)
		}

		fh2 := sys.NewFakeHost()
		fh2.AddFile("/boot/initramfs-linux-lts.img", "initrd")
		if got := resolveDracutTargetForKernel(fh2, "6.12.10-1-lts"); got != "/boot/initramfs-linux-lts.img" {
			t.Fatalf("resolveDracutTargetForKernel(lts fallback) = %q, want /boot/initramfs-linux-lts.img", got)
		}
	})
}

func TestAuditRound1_P1_5_And_P2_8_KernelHookMOKStrictAndShadowPrune(t *testing.T) {
	script := renderKernelHookScript("/usr/local/bin")
	if strings.Contains(script, `"$sign_tool" sha256 "$mok_key" "$mok_cert" "$h_tmp/$h_mod.ko" >>"$log" 2>&1 || true`) {
		t.Fatalf("kernel hook must never swallow MOK sign-file failure with || true")
	}
	for _, want := range []string{
		"/etc/dkms/framework.conf",
		"mok_signing_key",
		"mok_certificate",
		"for stale_dir in updates/dkms updates;",
		`cur_k=${current:-`,
	} {
		if !strings.Contains(script, want) {
			t.Fatalf("kernel hook missing %q", want)
		}
	}
}

func TestAuditRound1_P2_6_FindKernelSignFileHonorsCustomKDir(t *testing.T) {
	fh := sys.NewFakeHost()
	fh.AddFile("/custom/kdir/scripts/sign-file", "bin")
	if got := findKernelSignFile(fh, "6.17.1-custom", "/custom/kdir"); got != "/custom/kdir/scripts/sign-file" {
		t.Fatalf("findKernelSignFile with custom kdir = %q, want /custom/kdir/scripts/sign-file", got)
	}
}

func TestAuditRound1_P2_5_VirtfnGuardNullSafeNVStatePtr(t *testing.T) {
	fh := sys.NewFakeHost()
	tree := "/tmp/tree"
	fh.AddFile(tree+"/nvidia/nv.c", `static NV_STATUS
nvidia_suspend(struct device *dev, nv_pm_action_t pm_action, NvBool is_procfs_suspend)
{
    return NV_OK;
}
static NV_STATUS
nvidia_resume(struct device *dev, nv_pm_action_t pm_action)
{
    return NV_OK;
}
int nv_pmops_runtime_suspend(struct device *dev)
{
    int err = 0;
    struct pci_dev *pci_dev = to_pci_dev(dev);
    nv_linux_state_t *nvl = pci_get_drvdata(pci_dev);
    nv_state_t *nv = NV_STATE_PTR(nvl);

    err = nvidia_transition_dynamic_power(dev, NV_TRUE);
    return err;
}
int nv_pmops_runtime_resume(struct device *dev)
{
    return 0;
}
`)
	fh.AddFile(tree+"/nvidia/nv-pci.c", `void nv_pci_shutdown(struct pci_dev *pci_dev)
{
    return;
}
`)
	if err := ApplyVirtfnPMShutdownGuard(fh, tree); err != nil {
		t.Fatalf("ApplyVirtfnPMShutdownGuard: %v", err)
	}
	got, _ := fh.ReadFile(tree + "/nvidia/nv.c")
	if !strings.Contains(string(got), "nv_state_t *nv = (nvl != NULL) ? NV_STATE_PTR(nvl) : NULL;") {
		t.Fatalf("expected null-safe NV_STATE_PTR rewrite in nv_pmops_runtime_suspend, got:\n%s", string(got))
	}
	// Idempotent second run.
	if err := ApplyVirtfnPMShutdownGuard(fh, tree); err != nil {
		t.Fatalf("ApplyVirtfnPMShutdownGuard second run: %v", err)
	}
	got2, _ := fh.ReadFile(tree + "/nvidia/nv.c")
	if string(got2) != string(got) {
		t.Fatalf("ApplyVirtfnPMShutdownGuard not idempotent")
	}
}

func TestAuditRound1_OpenCPatchesContainHardeningChecks(t *testing.T) {
	hwsRaw, err := os.ReadFile(filepath.Join("..", "..", "driver-patches", "vgpu-vfio-hws-responder.patch"))
	if err != nil {
		t.Fatalf("read hws patch: %v", err)
	}
	hws := string(hwsRaw)
	idxLock := strings.Index(hws, "down(&vgpu_dev->ops_lock);")
	idxCall := strings.Index(hws, "gs_vf_hws_bar0_access(vgpu_dev, pdev, buf, count, offset, is_write)")
	if idxLock < 0 || idxCall < 0 || idxCall < idxLock {
		t.Fatalf("vgpu-vfio-hws-responder.patch must invoke gs_vf_hws_bar0_access AFTER down(&vgpu_dev->ops_lock)")
	}

	hagsRaw, err := os.ReadFile(filepath.Join("..", "..", "driver-patches", "hags-gb20x-gfxp-wfi.patch"))
	if err != nil {
		t.Fatalf("read hags patch: %v", err)
	}
	if strings.Count(string(hagsRaw), "gs_query_is_gb20x_pe_firo(") < 3 {
		t.Fatalf("hags-gb20x-gfxp-wfi.patch must define and invoke gs_query_is_gb20x_pe_firo in both ctxbuf_pad and gfxp_ctl")
	}

	suspRaw, err := os.ReadFile(filepath.Join("..", "..", "driver-patches", "sriov-suspend-guard.patch"))
	if err != nil {
		t.Fatalf("read suspend guard patch: %v", err)
	}
	if !strings.Contains(string(suspRaw), "nv_pmops_runtime_suspend") {
		t.Fatalf("sriov-suspend-guard.patch must document nv_pmops_runtime_suspend guard")
	}
	if !strings.Contains(runtimeSuspendPFActiveVFGuard, "gs_sriov_pdev_has_active_vfs") {
		t.Fatalf("ApplySRIOVSuspendGuard runtimeSuspendPFActiveVFGuard missing active-VF check")
	}
}

func TestAuditRound1_P1_2_ModprobePreservesUnselectedAndPersistedSecondaryDisplay(t *testing.T) {
	gpuA, _ := devices.ParsePF("0000:01:00.0")
	gpuB, _ := devices.ParsePF("0000:04:00.0")

	fh := sys.NewFakeHost()
	fh.AddFile(ModprobeDisplayPath, "options nvidia_modeset gpu_allow=0x100,0x400\noptions nvidia_drm modeset=1 fbdev=0 gpu_allow=0x100,0x400\n")
	cfg := config.Default()
	cfg.BDFs = []devices.BDF{gpuA, gpuB}
	cfg.HostDisplay = config.HostDisplayDesktop

	cards := []CardInfo{
		{BDF: gpuA, IsBootGPU: true},
		{BDF: gpuB, IsBootGPU: false},
	}
	got := FormatDisplayModprobeContent(fh, cfg, cards)
	if !strings.Contains(got, "gpu_allow=0x100,0x400") {
		t.Fatalf("FormatDisplayModprobeContent dropped persisted secondary GPU before nvidia_drm loaded: %q", got)
	}
}
