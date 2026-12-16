package driver

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/noon-at-cgn/geforce-sriov/internal/config"
	"github.com/noon-at-cgn/geforce-sriov/internal/devices"
	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
)

const sampleSuspend580NVC = `
static NV_STATUS
nv_helper(void)
{
    NV_STATUS status = NV_OK;
    return status;
}

static NV_STATUS
nvidia_suspend(
    struct device *dev,
    nv_pm_action_t pm_action,
    NvBool is_procfs_suspend
)
{
    NV_STATUS status = NV_OK;
    struct pci_dev *pci_dev = NULL;
    nv_linux_state_t *nvl;
    nv_state_t *nv;

    if (dev_is_pci(dev))
    {
        pci_dev = to_pci_dev(dev);
        nvl = pci_get_drvdata(pci_dev);
    }
    else
    {
        nvl = dev_get_drvdata(dev);
    }
    nv = NV_STATE_PTR(nvl);

    down(&nvl->ldata_lock);

    if (((nv->flags & NV_FLAG_OPEN) == 0) &&
        ((nv->flags & NV_FLAG_PERSISTENT_SW_STATE) == 0))
    {
        goto done;
    }

    if (nv->is_pm_unsupported)
    {
        status = NV_ERR_NOT_SUPPORTED;
        goto done;
    }

done:
    up(&nvl->ldata_lock);
    return status;
}

static NV_STATUS
nvidia_resume(
    struct device *dev,
    nv_pm_action_t pm_action
)
{
    NV_STATUS status = NV_OK;
    return status;
}

static NV_STATUS
nv_suspend_devices(
    nv_pm_action_t pm_action,
    nv_pm_action_depth_t pm_action_depth
)
{
    nv_linux_state_t *nvl;
    NvBool resume_devices = NV_FALSE;
    NV_STATUS status = NV_OK;

    nvidia_modeset_suspend(0);

    if (pm_action_depth == NV_PM_ACTION_DEPTH_MODESET)
    {
        return NV_OK;
    }

    return status;
}

int nv_pmops_suspend(
    struct device *dev
)
{
    NV_STATUS status;

    status = nvidia_suspend(dev, NV_PM_ACTION_STANDBY, NV_FALSE);

    if (status != NV_OK)
        nvidia_resume(dev, NV_PM_ACTION_RESUME);

    return (status == NV_OK) ? 0 : -EIO;
}

int nv_pmops_freeze(
    struct device *dev
)
{
    NV_STATUS status;

    status = nvidia_suspend(dev, NV_PM_ACTION_HIBERNATE, NV_FALSE);

    if (status != NV_OK)
        nvidia_resume(dev, NV_PM_ACTION_RESUME);

    return (status == NV_OK) ? 0 : -EIO;
}

int nv_pmops_runtime_suspend(
    struct device *dev
)
{
    return 0;
}

int nv_pmops_runtime_resume(
    struct device *dev
)
{
    return 0;
}
`

const sampleSuspend620NVC = `
static NV_STATUS
nv_helper(void)
{
    NV_STATUS status = NV_OK;
    return status;
}

static NV_STATUS
nvidia_suspend(
    struct device *dev,
    nv_pm_action_t pm_action,
    NvBool is_procfs_suspend
)
{
    NV_STATUS status = NV_OK;
    struct pci_dev *pci_dev = NULL;
    nv_linux_state_t *nvl;
    nv_state_t *nv;

    if (dev_is_pci(dev))
    {
        pci_dev = to_pci_dev(dev);
        nvl = pci_get_drvdata(pci_dev);
    }
    else
    {
        nvl = dev_get_drvdata(dev);
    }
    nv = NV_STATE_PTR(nvl);

    down(&nvl->ldata_lock);

    if (((nv->flags & NV_FLAG_INITIALIZED) == 0) &&
        ((nv->flags & NV_FLAG_PERSISTENT_SW_STATE) == 0))
    {
        goto done;
    }

    if (nv->is_pm_unsupported)
    {
        status = NV_ERR_NOT_SUPPORTED;
        goto done;
    }

done:
    up(&nvl->ldata_lock);
    return status;
}

static NV_STATUS
nvidia_resume(
    struct device *dev,
    nv_pm_action_t pm_action
)
{
    NV_STATUS status = NV_OK;
    return status;
}

static NV_STATUS
nv_suspend_devices(
    nv_pm_action_t pm_action,
    nv_pm_action_depth_t pm_action_depth
)
{
    nv_linux_state_t *nvl;
    NvBool resume_devices = NV_FALSE;
    NvBool resume_uvm = NV_FALSE;
    NV_STATUS status = NV_OK;

    LOCK_NV_LINUX_DEVICES();
    for (nvl = nv_linux_devices; nvl != NULL; nvl = nvl->next)
    {
        nv_state_t *nv = NV_STATE_PTR(nvl);
        if (nv->is_pm_unsupported)
        {
            UNLOCK_NV_LINUX_DEVICES();
            return NV_ERR_NOT_SUPPORTED;
        }
    }
    UNLOCK_NV_LINUX_DEVICES();

    nvidia_modeset_suspend(0);

    if (pm_action_depth == NV_PM_ACTION_DEPTH_MODESET)
    {
        return NV_OK;
    }

    return status;
}

int nv_pmops_suspend(
    struct device *dev
)
{
    NV_STATUS status;

    status = nvidia_suspend(dev, NV_PM_ACTION_STANDBY, NV_FALSE);

    if (status != NV_OK)
        nvidia_resume(dev, NV_PM_ACTION_RESUME);

    return (status == NV_OK) ? 0 : -EIO;
}

int nv_pmops_freeze(
    struct device *dev
)
{
    NV_STATUS status;

    status = nvidia_suspend(dev, NV_PM_ACTION_HIBERNATE, NV_FALSE);

    if (status != NV_OK)
        nvidia_resume(dev, NV_PM_ACTION_RESUME);

    return (status == NV_OK) ? 0 : -EIO;
}

int nv_pmops_runtime_suspend(
    struct device *dev
)
{
    return 0;
}

int nv_pmops_runtime_resume(
    struct device *dev
)
{
    return 0;
}
`

const sampleVgpuVfio580C = `
ssize_t
vgpu_params_store(struct device *dev, struct device_attribute *attr,
                  const char *buf, size_t count)
{
    ssize_t     ret  = 0;
    vgpu_dev_t *vgpu_dev = NULL;

    if (atomic_read(&vgpu_dev->usage_count) == 0)
        ret = snprintf(vgpu_dev->config_params, count, "%s", buf);
    else
        ret = -EPERM;

    up(&vgpu_dev->ops_lock);
    return ret;
}

int nv_vgpu_vfio_destroy(vgpu_dev_t *vgpu_dev, struct device *dev)
{
    int ret = 0;
    const NvU8 *vgpu_name = NULL;

    if (!vgpu_dev)
        return -ENODEV;

    down(&vgpu_devices.vgpu_dev_list_lock);

    if (atomic_read(&vgpu_dev->usage_count) != 0)
    {
        up(&vgpu_devices.vgpu_dev_list_lock);
        ret = -EPERM;
        goto destroy_exit;
    }

    up(&vgpu_devices.vgpu_dev_list_lock);

    if (nv_wait_for_vgpu_task_exit(vgpu_dev) == NV_FALSE)
    {
        if (vgpu_dev->mdev && dev && !(dev->kobj.state_in_sysfs))
        {
            nv_vgpu_task_kill(vgpu_dev);
            nv_wait_for_vgpu_task_exit(vgpu_dev);
        }
        else
        {
            ret = -EBUSY;
            goto destroy_exit;
        }
    }

    down(&vgpu_devices.vgpu_dev_list_lock);
    down(&vgpu_dev->ops_lock);
    nv_remove_vgpu_chardev(vgpu_dev);
    list_del(&vgpu_dev->next);
    up(&vgpu_devices.vgpu_dev_list_lock);

    if (vgpu_dev->phys_dev && (vgpu_dev->phys_dev->is_unregister == NV_FALSE))
        ret = nv_vgpu_vfio_vgpu_delete(vgpu_dev, vgpu_name, vgpu_dev->vgpu_id);

    up(&vgpu_dev->ops_lock);
    NV_KFREE(vgpu_dev->vconfig, PCI_EXTENDED_CONFIG_SPACE_SIZE);

destroy_exit:
    if (ret)
    {
        NV_VGPU_DEV_LOG(VGPU_ERR, vgpu_dev, "vGPU destroy failed: 0x%x\n", ret);
    }
    else
    {
        NV_VGPU_DEV_LOG(VGPU_INFO, vgpu_dev, "vGPU device destroyed.\n");
    }

    return ret;
}

static int nv_vgpu_vfio_open(vgpu_dev_t *vgpu_dev)
{
    int ret = 0;
    NV_STATUS status = NV_OK;

    ret = init_msix_vectors_structures(vgpu_dev);

    status = vgpu_dev->return_status;
    return ret;
}

static void nv_vgpu_vfio_close(vgpu_dev_t *vgpu_dev)
{
    int ret = 0;
    NV_STATUS status = NV_OK;

    vgpu_dev->return_status = -1;
    status = nv_vgpu_dev_post_event(vgpu_dev, NV_VFIO_VGPU_EVENT_VM_SHUTDOWN, NV_FALSE);
    if (status == NV_OK)
    {
        ret = wait_event_interruptible_timeout(vgpu_dev->wait_queue,
                                               (vgpu_dev->return_status >= 0),
                                               msecs_to_jiffies(WAITQUEUE_TIMEOUT_MILLISECONDS));

        if (ret == 0 && vgpu_dev->return_status == -1)
            vgpu_dev->return_status = NV_ERR_TIMEOUT;
    }
    else
    {
        vgpu_dev->return_status = status;
        NV_VGPU_DEV_LOG(VGPU_ERR, vgpu_dev, "Failed to post VM shutdown event.\n");
    }

    status = vgpu_dev->return_status;

    if (status != NV_OK)
    {
        if (ret == -ERESTARTSYS)
        {
            NV_VGPU_DEV_LOG(VGPU_INFO, vgpu_dev,
                            "ERESTARTSYS received, waiting for %d milliseconds before sending sigkill",
                            VGPU_EXIT_TIMEOUT_MILLISECONDS);
            nv_wait_for_vgpu_task_exit(vgpu_dev);
        }

        nv_vgpu_task_kill(vgpu_dev);
        if (nv_wait_for_vgpu_task_exit(vgpu_dev) == NV_TRUE)
            vgpu_dev->vgpu_task = NULL;
    }
    else
        vgpu_dev->vgpu_task = NULL;
}

static int nv_vgpu_vfio_reset(vgpu_dev_t *vgpu_dev)
{
    int ret = 0;
    NV_STATUS status = NV_OK;

    ret = do_vf_flr(vgpu_dev);

    if (ret != 0)
    {
        NV_VGPU_DEV_LOG(VGPU_ERR, vgpu_dev, "reset failed. status: %d %s",
                        status, (ret == -ETIMEDOUT) ? "Timeout Occured\n" : "\n");
    }

    return ret;
}
`

const sampleVgpuVfio620C = `
ssize_t
vgpu_params_store(struct device *dev, struct device_attribute *attr,
                  const char *buf, size_t count)
{
    ssize_t     ret  = 0;
    vgpu_dev_t *vgpu_dev = NULL;

    if (atomic_read(&vgpu_dev->usage_count) == 0)
        ret = snprintf(vgpu_dev->config_params, count, "%s", buf);
    else
        ret = -EPERM;

    up(&vgpu_dev->ops_lock);
    return ret;
}

int nv_vgpu_vfio_destroy(vgpu_dev_t *vgpu_dev, struct device *dev)
{
    int ret = 0;
    const NvU8 *vgpu_name = NULL;

    if (!vgpu_dev)
        return -ENODEV;

    down(&vgpu_devices.vgpu_dev_list_lock);

    if (atomic_read(&vgpu_dev->usage_count) != 0)
    {
        up(&vgpu_devices.vgpu_dev_list_lock);
        NV_VGPU_DEV_LOG(VGPU_ERR, vgpu_dev, "vGPU destroy failed due to non-zero usage count 0x%x\n", atomic_read(&vgpu_dev->usage_count));
        return -EPERM;
    }

    up(&vgpu_devices.vgpu_dev_list_lock);

    if (nv_wait_for_vgpu_task_exit(vgpu_dev) == NV_FALSE)
    {
        if (vgpu_dev->mdev && dev && !(dev->kobj.state_in_sysfs))
        {
            nv_vgpu_task_kill(vgpu_dev);
            nv_wait_for_vgpu_task_exit(vgpu_dev);
        }
        else
        {
            ret = -EBUSY;
            goto destroy_exit;
        }
    }

    down(&vgpu_devices.vgpu_dev_list_lock);
    down(&vgpu_dev->ops_lock);
    nv_remove_vgpu_chardev(vgpu_dev);
    list_del(&vgpu_dev->next);
    up(&vgpu_devices.vgpu_dev_list_lock);

    if (vgpu_dev->phys_dev && (vgpu_dev->phys_dev->is_unregister == NV_FALSE))
        ret = nv_vgpu_vfio_vgpu_delete(vgpu_dev, vgpu_name, vgpu_dev->vgpu_id);

    up(&vgpu_dev->ops_lock);
    NV_KFREE(vgpu_dev->vconfig, PCI_EXTENDED_CONFIG_SPACE_SIZE);

destroy_exit:
    if (ret)
    {
        NV_VGPU_DEV_LOG(VGPU_ERR, vgpu_dev, "vGPU destroy failed: 0x%x\n", ret);
    }
    else
    {
        NV_VGPU_DEV_LOG(VGPU_INFO, vgpu_dev, "vGPU device destroyed.\n");
    }

    return 0;
}

static int nv_vgpu_vfio_open(vgpu_dev_t *vgpu_dev)
{
    int ret = 0;
    NV_STATUS status = NV_OK;

    ret = init_msix_vectors_structures(vgpu_dev);

    status = vgpu_dev->return_status;
    return ret;
}

static void nv_vgpu_vfio_close(vgpu_dev_t *vgpu_dev)
{
    int ret = 0;
    NV_STATUS status = NV_OK;

    vgpu_dev->return_status = -1;
    status = nv_vgpu_dev_post_event(vgpu_dev, NV_VFIO_VGPU_EVENT_VM_SHUTDOWN, NV_FALSE);
    if (status == NV_OK)
    {
        ret = wait_event_interruptible_timeout(vgpu_dev->wait_queue,
                                               (vgpu_dev->return_status >= 0),
                                               msecs_to_jiffies(g_waitqueue_timeout_ms));

        if (ret == 0 && vgpu_dev->return_status == -1)
            vgpu_dev->return_status = NV_ERR_TIMEOUT;
    }
    else
    {
        vgpu_dev->return_status = status;
        NV_VGPU_DEV_LOG(VGPU_ERR, vgpu_dev, "Failed to post VM shutdown event.\n");
    }

    status = vgpu_dev->return_status;

    if (status != NV_OK)
    {
        if (ret == -ERESTARTSYS)
        {
            NV_VGPU_DEV_LOG(VGPU_INFO, vgpu_dev,
                            "ERESTARTSYS received, waiting for %d milliseconds before sending sigkill",
                            VGPU_EXIT_TIMEOUT_MILLISECONDS);
            nv_wait_for_vgpu_task_exit(vgpu_dev);
        }

        nv_vgpu_task_kill(vgpu_dev);
        if (nv_wait_for_vgpu_task_exit(vgpu_dev) == NV_TRUE)
            vgpu_dev->vgpu_task = NULL;
    }
    else
        vgpu_dev->vgpu_task = NULL;
}

static int nv_vgpu_vfio_reset(vgpu_dev_t *vgpu_dev)
{
    int ret = 0;
    NV_STATUS status = NV_OK;

    ret = do_vf_flr(vgpu_dev);

    if (ret != 0)
    {
        NV_VGPU_DEV_LOG(VGPU_ERR, vgpu_dev, "reset failed. status: %d %s",
                        status, (ret == -ETIMEDOUT) ? "Timeout Occured\n" : "\n");
    }

    return ret;
}
`

const sampleVgpuDevicesC = `
NV_STATUS nv_vfio_vgpu_get_attach_device(void *cmd_params, vgpu_dev_t *vgpu_dev)
{
    vgpu_dev_t *vgpu_dev_temp = NULL;
    NV_STATUS ret = NV_ERR_INVALID_STATE;

    down(&vgpu_devices.vgpu_dev_list_lock);
    list_for_each_entry(vgpu_dev_temp, &vgpu_devices.vgpu_dev_list, next)
    {
        if (vgpu_dev_temp->device_state == NV_VGPU_DEV_OPENED)
        {
            ret = NV_OK;
            break;
        }
    }
    up(&vgpu_devices.vgpu_dev_list_lock);
    return ret;
}
`

func TestSrcPatch_SRIOVSuspendGuardSyntheticAndOrder(t *testing.T) {
	for _, tc := range []struct {
		name string
		nvc  string
	}{
		{"r580", sampleSuspend580NVC},
		{"r620", sampleSuspend620NVC},
	} {
		for _, virtfnFirst := range []bool{true, false} {
			orderName := "suspend-then-virtfn"
			if virtfnFirst {
				orderName = "virtfn-then-suspend"
			}
			t.Run(tc.name+"/"+orderName, func(t *testing.T) {
				fh := sys.NewFakeHost()
				fh.AddFile("/tree/nvidia/nv.c", tc.nvc)
				fh.AddFile("/tree/nvidia/nv-pci.c", sample580NVPciC)

				if virtfnFirst {
					if err := ApplyVirtfnPMShutdownGuard(fh, "/tree"); err != nil {
						t.Fatalf("ApplyVirtfnPMShutdownGuard: %v", err)
					}
					if err := ApplySRIOVSuspendGuard(fh, "/tree", nil); err != nil {
						t.Fatalf("ApplySRIOVSuspendGuard: %v", err)
					}
				} else {
					if err := ApplySRIOVSuspendGuard(fh, "/tree", nil); err != nil {
						t.Fatalf("ApplySRIOVSuspendGuard: %v", err)
					}
					if err := ApplyVirtfnPMShutdownGuard(fh, "/tree"); err != nil {
						t.Fatalf("ApplyVirtfnPMShutdownGuard: %v", err)
					}
				}

				got1, err := fh.ReadFile("/tree/nvidia/nv.c")
				if err != nil {
					t.Fatalf("read nv.c: %v", err)
				}
				s := string(got1)
				for _, want := range []string{
					"gs_sriov_pm_find_cap",
					"gs_sriov_pdev_has_active_vfs",
					"gs_sriov_any_pf_has_active_vfs",
					"return -EBUSY;",
					"Refusing system suspend while SR-IOV VFs are active.",
					"Refusing system hibernate while SR-IOV VFs are active.",
					"to_pci_dev(dev)->is_virtfn",
				} {
					if !strings.Contains(s, want) {
						t.Fatalf("patched nv.c missing %q", want)
					}
				}

				// Idempotency check.
				if err := ApplySRIOVSuspendGuard(fh, "/tree", nil); err != nil {
					t.Fatalf("second ApplySRIOVSuspendGuard: %v", err)
				}
				got2, _ := fh.ReadFile("/tree/nvidia/nv.c")
				if string(got2) != string(got1) {
					t.Fatalf("ApplySRIOVSuspendGuard is not idempotent")
				}
			})
		}
	}
}

func TestSrcPatch_SRIOVSuspendGuardRealTrees(t *testing.T) {
	corpusDir := strings.TrimSpace(os.Getenv("GEFORCE_SRIOV_TEST_CORPUS_DIR"))
	if corpusDir == "" {
		t.Skip("set GEFORCE_SRIOV_TEST_CORPUS_DIR to run real-tree suspend-guard verification")
	}

	trees := []struct {
		name  string
		dir   string
		major int
	}{
		{"580.159.01-vgpu-kvm", filepath.Join(corpusDir, "trees", "NVIDIA-Linux-x86_64-580.159.01-vgpu-kvm", "kernel"), 580},
		{"620.70.04-vgpu-kvm", filepath.Join(corpusDir, "trees", "NVIDIA-Linux-x86_64-620.70.04-vgpu-kvm", "kernel"), 620},
	}

	checked := 0
	for _, tc := range trees {
		nvcBytes, err := os.ReadFile(filepath.Join(tc.dir, "nvidia", "nv.c"))
		if err != nil {
			continue
		}
		nvpciBytes, err := os.ReadFile(filepath.Join(tc.dir, "nvidia", "nv-pci.c"))
		if err != nil {
			continue
		}
		nvLinuxBytes, err := os.ReadFile(filepath.Join(tc.dir, "common", "inc", "nv-linux.h"))
		if err != nil {
			continue
		}
		checked++

		t.Run(tc.name, func(t *testing.T) {
			fh := sys.NewFakeHost()
			fh.AddFile("/tree/nvidia/nv.c", string(nvcBytes))
			fh.AddFile("/tree/nvidia/nv-pci.c", string(nvpciBytes))
			fh.AddFile("/tree/common/inc/nv-linux.h", string(nvLinuxBytes))

			// Compose with existing nv.c patches in pipeline order.
			if err := ApplyEmbeddedPatch(fh, "/tree", "client-accept.patch", map[string]string{
				"@GS_CLIENT_ACCEPT@": "620.73.04",
			}); err != nil {
				t.Fatalf("client-accept.patch: %v", err)
			}
			openCRaw, err := defaultSourcePatchReader("cprm-nostall-nvc.patch")
			if err != nil {
				t.Fatalf("read cprm-nostall-nvc.patch: %v", err)
			}
			adapted := strings.Replace(
				string(openCRaw),
				"             status = ((rmStatus == NV_OK) ? 0 : -EINVAL);\n+            if (NV_IS_CTL_DEVICE(nv))",
				"             status = ((rmStatus == NV_OK) ? 0 : -EINVAL);\n             if (rmStatus == NV_OK && (nvlfp->gs_client_accept || !nvlfp->gs_host_checked))\n                 status = gs_rewrite_build_version(nvlfp, arg_cmd, arg_copy, arg_size);\n+            if (NV_IS_CTL_DEVICE(nv))",
				1,
			)
			if err := ApplySourcePatch(fh, "/tree", []byte(adapted), nil); err != nil {
				t.Fatalf("cprm-nostall-nvc.patch: %v", err)
			}
			if tc.major >= 595 {
				if err := ApplyEmbeddedPatch(fh, "/tree", "hags-gb20x-gfxp-wfi.patch", nil); err != nil {
					t.Fatalf("hags-gb20x-gfxp-wfi.patch: %v", err)
				}
			}
			if err := ApplyVirtfnPMShutdownGuard(fh, "/tree"); err != nil {
				t.Fatalf("ApplyVirtfnPMShutdownGuard: %v", err)
			}
			if err := ApplySRIOVSuspendGuard(fh, "/tree", nil); err != nil {
				t.Fatalf("ApplySRIOVSuspendGuard: %v", err)
			}
		})
	}
	if checked == 0 {
		t.Skipf("no real vgpu-kvm trees found under %s", corpusDir)
	}
}

func TestSrcPatch_VgpuVfioLifecycleSafetySyntheticAndFailClosed(t *testing.T) {
	for _, tc := range []struct {
		name       string
		vfioC      string
		timeoutSym string
	}{
		{"r580", sampleVgpuVfio580C, "WAITQUEUE_TIMEOUT_MILLISECONDS"},
		{"r620", sampleVgpuVfio620C, "g_waitqueue_timeout_ms"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fh := sys.NewFakeHost()
			fh.AddFile("/tree/nvidia-vgpu-vfio/nvidia-vgpu-vfio.c", tc.vfioC)
			fh.AddFile("/tree/nvidia-vgpu-vfio/vgpu-devices.c", sampleVgpuDevicesC)

			if err := ApplyVgpuVfioLifecycleSafety(fh, "/tree"); err != nil {
				t.Fatalf("ApplyVgpuVfioLifecycleSafety: %v", err)
			}

			gotVfio, _ := fh.ReadFile("/tree/nvidia-vgpu-vfio/nvidia-vgpu-vfio.c")
			s := string(gotVfio)

			// 1. vgpu_params_store NUL-safe copy
			if !strings.Contains(s, "vgpu_dev->config_params[len] = '\\0';") {
				t.Fatalf("missing vgpu_params_store NUL-safe fix")
			}
			// 2. nv_vgpu_vfio_destroy: early -EPERM and -EBUSY before list_del, return 0 after list_del, no unused label.
			listDelPos := strings.Index(s, "list_del(&vgpu_dev->next);")
			destroyStart := strings.Index(s, "int nv_vgpu_vfio_destroy")
			destroyEnd := strings.Index(s[destroyStart:], "static int nv_vgpu_vfio_open") + destroyStart
			destroyFn := s[destroyStart:destroyEnd]
			localListDel := strings.Index(destroyFn, "list_del(&vgpu_dev->next);")
			if listDelPos < 0 || localListDel < 0 {
				t.Fatalf("list_del missing")
			}
			if !strings.Contains(destroyFn[:localListDel], "return -EPERM;") {
				t.Fatalf("missing early return -EPERM before list_del")
			}
			if !strings.Contains(destroyFn[:localListDel], "return -EBUSY;") {
				t.Fatalf("missing early return -EBUSY before list_del")
			}
			if !strings.Contains(destroyFn[localListDel:], "return 0;") || strings.Contains(destroyFn[localListDel:], "return ret;") {
				t.Fatalf("post-commit destroy must return 0, got:\n%s", destroyFn)
			}
			if strings.Contains(destroyFn, "destroy_exit:") {
				t.Fatalf("unused destroy_exit: label should be removed")
			}
			// 3. nv_vgpu_vfio_open notifier cleanup
			if !strings.Contains(s, "nv_vfio_unregister_notifier(vgpu_dev)") {
				t.Fatalf("missing open notifier cleanup")
			}
			// 4. nv_vgpu_vfio_close graceful wait with file's timeout symbol
			if !strings.Contains(s, `nv_wait_for_plugin_completion(vgpu_dev, "close"`) || !strings.Contains(s, tc.timeoutSym) {
				t.Fatalf("missing close nv_wait_for_plugin_completion with %s", tc.timeoutSym)
			}
			if strings.Contains(s, "wait_event_interruptible_timeout") {
				t.Fatalf("raw wait_event_interruptible_timeout should be replaced in close")
			}
			// 5. nv_vgpu_vfio_reset preserves plugin ret across do_vf_flr
			if !strings.Contains(s, "int flr_ret = do_vf_flr(vgpu_dev);") || !strings.Contains(s, "if (ret == 0)\n            ret = flr_ret;") {
				t.Fatalf("missing reset flr_ret preservation")
			}

			// 6. vgpu-devices.c qemu_pid match
			gotDev, _ := fh.ReadFile("/tree/nvidia-vgpu-vfio/vgpu-devices.c")
			if !strings.Contains(string(gotDev), "vgpu_dev_temp->qemu_pid == vgpu_dev->qemu_pid") {
				t.Fatalf("missing qemu_pid match in vgpu-devices.c")
			}

			// Idempotent re-apply must succeed with identical output.
			if err := ApplyVgpuVfioLifecycleSafety(fh, "/tree"); err != nil {
				t.Fatalf("second ApplyVgpuVfioLifecycleSafety: %v", err)
			}
			gotVfio2, _ := fh.ReadFile("/tree/nvidia-vgpu-vfio/nvidia-vgpu-vfio.c")
			gotDev2, _ := fh.ReadFile("/tree/nvidia-vgpu-vfio/vgpu-devices.c")
			if string(gotVfio2) != string(gotVfio) || string(gotDev2) != string(gotDev) {
				t.Fatalf("ApplyVgpuVfioLifecycleSafety is not idempotent")
			}
		})
	}

	t.Run("fail-closed-atomic-on-broken-devices-c", func(t *testing.T) {
		fh := sys.NewFakeHost()
		fh.AddFile("/tree/nvidia-vgpu-vfio/nvidia-vgpu-vfio.c", sampleVgpuVfio620C)
		fh.AddFile("/tree/nvidia-vgpu-vfio/vgpu-devices.c", "/* missing attach function */\n")

		if err := ApplyVgpuVfioLifecycleSafety(fh, "/tree"); err == nil {
			t.Fatalf("expected error on missing anchor in vgpu-devices.c")
		}
		// Atomicity: nvidia-vgpu-vfio.c must remain untouched when vgpu-devices.c fails.
		got, _ := fh.ReadFile("/tree/nvidia-vgpu-vfio/nvidia-vgpu-vfio.c")
		if string(got) != sampleVgpuVfio620C {
			t.Fatalf("nvidia-vgpu-vfio.c was modified despite failure in vgpu-devices.c")
		}
	})
}

func TestSrcPatch_VgpuVfioLifecycleSafetyAndHwsResponderRealTrees(t *testing.T) {
	corpusDir := strings.TrimSpace(os.Getenv("GEFORCE_SRIOV_TEST_CORPUS_DIR"))
	if corpusDir == "" {
		t.Skip("set GEFORCE_SRIOV_TEST_CORPUS_DIR to run real-tree vgpu-vfio verification")
	}

	trees := []struct {
		name  string
		dir   string
		major int
	}{
		{"580.159.01-vgpu-kvm", filepath.Join(corpusDir, "trees", "NVIDIA-Linux-x86_64-580.159.01-vgpu-kvm", "kernel"), 580},
		{"620.70.04-vgpu-kvm", filepath.Join(corpusDir, "trees", "NVIDIA-Linux-x86_64-620.70.04-vgpu-kvm", "kernel"), 620},
	}

	checked := 0
	for _, tc := range trees {
		vfioC, err := os.ReadFile(filepath.Join(tc.dir, "nvidia-vgpu-vfio", "nvidia-vgpu-vfio.c"))
		if err != nil {
			continue
		}
		vfioH, err := os.ReadFile(filepath.Join(tc.dir, "nvidia-vgpu-vfio", "nvidia-vgpu-vfio.h"))
		if err != nil {
			continue
		}
		devC, err := os.ReadFile(filepath.Join(tc.dir, "nvidia-vgpu-vfio", "vgpu-devices.c"))
		if err != nil {
			continue
		}
		pciCoreC, err := os.ReadFile(filepath.Join(tc.dir, "nvidia-vgpu-vfio", "vgpu-vfio-pci-core.c"))
		if err != nil {
			continue
		}
		checked++

		for _, lifecycleFirst := range []bool{true, false} {
			order := "hws-then-lifecycle"
			if lifecycleFirst {
				order = "lifecycle-then-hws"
			}
			t.Run(tc.name+"/"+order, func(t *testing.T) {
				fh := sys.NewFakeHost()
				fh.AddFile("/tree/nvidia-vgpu-vfio/nvidia-vgpu-vfio.c", string(vfioC))
				fh.AddFile("/tree/nvidia-vgpu-vfio/nvidia-vgpu-vfio.h", string(vfioH))
				fh.AddFile("/tree/nvidia-vgpu-vfio/vgpu-devices.c", string(devC))
				fh.AddFile("/tree/nvidia-vgpu-vfio/vgpu-vfio-pci-core.c", string(pciCoreC))

				if err := ApplyEmbeddedPatch(fh, "/tree", "vgpu-vfio-default-params.patch", nil); err != nil {
					t.Fatalf("vgpu-vfio-default-params.patch: %v", err)
				}
				if err := ApplyEmbeddedPatch(fh, "/tree", "vgpu-vfio-mig-state.patch", nil); err != nil {
					t.Fatalf("vgpu-vfio-mig-state.patch: %v", err)
				}

				if lifecycleFirst {
					if err := ApplyVgpuVfioLifecycleSafety(fh, "/tree"); err != nil {
						t.Fatalf("ApplyVgpuVfioLifecycleSafety: %v", err)
					}
					if err := ApplyVgpuVfioHwsResponder(fh, "/tree", tc.major, nil); err != nil {
						t.Fatalf("ApplyVgpuVfioHwsResponder: %v", err)
					}
				} else {
					if err := ApplyVgpuVfioHwsResponder(fh, "/tree", tc.major, nil); err != nil {
						t.Fatalf("ApplyVgpuVfioHwsResponder: %v", err)
					}
					if err := ApplyVgpuVfioLifecycleSafety(fh, "/tree"); err != nil {
						t.Fatalf("ApplyVgpuVfioLifecycleSafety: %v", err)
					}
				}

				// Verify R580 gating vs R620 application.
				gotVfio, _ := fh.ReadFile("/tree/nvidia-vgpu-vfio/nvidia-vgpu-vfio.c")
				hasHws := strings.Contains(string(gotVfio), "vf_hws_bar0_compat")
				if tc.major < 595 && hasHws {
					t.Fatalf("R%d must NOT receive vgpu-vfio-hws-responder.patch", tc.major)
				}
				if tc.major >= 595 && !hasHws {
					t.Fatalf("R%d must receive vgpu-vfio-hws-responder.patch", tc.major)
				}

				// Both helpers must be idempotent on re-run.
				if err := ApplyVgpuVfioLifecycleSafety(fh, "/tree"); err != nil {
					t.Fatalf("second ApplyVgpuVfioLifecycleSafety: %v", err)
				}
				if err := ApplyVgpuVfioHwsResponder(fh, "/tree", tc.major, nil); err != nil {
					t.Fatalf("second ApplyVgpuVfioHwsResponder: %v", err)
				}
			})
		}
	}
	if checked == 0 {
		t.Skipf("no real vgpu-kvm trees found under %s", corpusDir)
	}
}

func TestSrcPatch_ComputeSourcePatchesHashTracksWaveB(t *testing.T) {
	cfg := config.Default()
	cfg.HostDisplay = config.HostDisplayDesktop
	cfg.BDFs = []devices.BDF{{Domain: 0, Bus: 4, Slot: 0, Func: 0}}

	overrides := map[string][]byte{}
	reader := func(name string) ([]byte, error) {
		if raw, ok := overrides[name]; ok {
			return raw, nil
		}
		return defaultSourcePatchReader(name)
	}

	base580 := ComputeSourcePatchesHash(cfg, "580.159.01", "580.159.03", reader)
	base620 := ComputeSourcePatchesHash(cfg, "620.70.04", "620.73.04", reader)

	for _, patchName := range []string{
		"sriov-suspend-guard.patch",
		"isr-bh-mutex-guard.patch",
		"drm-vblank-irqsave.patch",
		"drm-dumb-sysmem-fallback.patch",
	} {
		raw, err := defaultSourcePatchReader(patchName)
		if err != nil {
			t.Fatalf("read %s: %v", patchName, err)
		}
		overrides[patchName] = append(append([]byte(nil), raw...), []byte("\n# change\n")...)
		if ComputeSourcePatchesHash(cfg, "580.159.01", "580.159.03", reader) == base580 {
			t.Fatalf("R580 ComputeSourcePatchesHash did not track %s", patchName)
		}
		if ComputeSourcePatchesHash(cfg, "620.70.04", "620.73.04", reader) == base620 {
			t.Fatalf("R620 ComputeSourcePatchesHash did not track %s", patchName)
		}
		delete(overrides, patchName)
	}

	// vgpu-vfio-hws-responder.patch is gated strictly to R595+/R620+.
	hwsRaw, err := defaultSourcePatchReader("vgpu-vfio-hws-responder.patch")
	if err != nil {
		t.Fatalf("read vgpu-vfio-hws-responder.patch: %v", err)
	}
	overrides["vgpu-vfio-hws-responder.patch"] = append(append([]byte(nil), hwsRaw...), []byte("\n# change\n")...)
	if ComputeSourcePatchesHash(cfg, "580.159.01", "580.159.03", reader) != base580 {
		t.Fatalf("R580 ComputeSourcePatchesHash must ignore vgpu-vfio-hws-responder.patch")
	}
	if ComputeSourcePatchesHash(cfg, "620.70.04", "620.73.04", reader) == base620 {
		t.Fatalf("R620 ComputeSourcePatchesHash must track vgpu-vfio-hws-responder.patch")
	}
}

func TestSrcPatch_OptionalKbuildCompile(t *testing.T) {
	corpusDir := strings.TrimSpace(os.Getenv("GEFORCE_SRIOV_TEST_CORPUS_DIR"))
	sysSrc := strings.TrimSpace(os.Getenv("GEFORCE_SRIOV_TEST_KBUILD_SYSSRC"))
	if corpusDir == "" || sysSrc == "" {
		t.Skip("set GEFORCE_SRIOV_TEST_CORPUS_DIR and GEFORCE_SRIOV_TEST_KBUILD_SYSSRC to run kbuild compile verification")
	}

	cases := []struct {
		name     string
		hostDir  string
		guestDir string
		hostVer  string
		guestVer string
		major    int
	}{
		{
			name:     "620.70.04+620.73.04",
			hostDir:  filepath.Join(corpusDir, "trees", "NVIDIA-Linux-x86_64-620.70.04-vgpu-kvm"),
			guestDir: filepath.Join(corpusDir, "trees", "NVIDIA-Linux-x86_64-620.73.04-grid"),
			hostVer:  "620.70.04",
			guestVer: "620.73.04",
			major:    620,
		},
		{
			name:     "580.159.01+580.159.03",
			hostDir:  filepath.Join(corpusDir, "trees", "NVIDIA-Linux-x86_64-580.159.01-vgpu-kvm"),
			guestDir: filepath.Join(corpusDir, "trees", "NVIDIA-Linux-x86_64-580.159.03-grid"),
			hostVer:  "580.159.01",
			guestVer: "580.159.03",
			major:    580,
		},
	}

	h := &sys.RealHost{}
	jobs := runtime.NumCPU()
	if jobs < 1 {
		jobs = 1
	}

	for _, tc := range cases {
		if _, err := os.Stat(filepath.Join(tc.hostDir, "kernel", "nvidia", "nv.c")); err != nil {
			continue
		}
		if _, err := os.Stat(filepath.Join(tc.guestDir, "kernel", "nvidia-drm", "nvidia-drm-modeset.c")); err != nil {
			continue
		}
		t.Run(tc.name, func(t *testing.T) {
			workDir := t.TempDir()
			if err := copyTree(h, filepath.Join(tc.hostDir, "kernel"), workDir); err != nil {
				t.Fatalf("copyTree: %v", err)
			}
			cfg := config.Default()
			cfg.HostDisplay = config.HostDisplayDesktop
			cfg.HostCUDA = false
			if _, err := stageCompanionModules(context.Background(), h, workDir, "test-kernel", tc.hostVer, PrepareOptions{
				Config:            cfg,
				LinuxGuestRunPath: tc.guestDir,
				LinuxGuestVersion: tc.guestVer,
			}); err != nil {
				t.Fatalf("stageCompanionModules: %v", err)
			}
			if err := ApplyEmbeddedPatch(h, workDir, "gpu-allow.patch", nil); err != nil {
				t.Fatalf("gpu-allow.patch: %v", err)
			}
			if err := ApplyEmbeddedPatch(h, workDir, "client-accept.patch", map[string]string{
				"@GS_CLIENT_ACCEPT@": tc.guestVer,
			}); err != nil {
				t.Fatalf("client-accept.patch: %v", err)
			}
			openCRaw, err := defaultSourcePatchReader("cprm-nostall-nvc.patch")
			if err != nil {
				t.Fatalf("read cprm-nostall-nvc.patch: %v", err)
			}
			adapted := strings.Replace(
				string(openCRaw),
				"             status = ((rmStatus == NV_OK) ? 0 : -EINVAL);\n+            if (NV_IS_CTL_DEVICE(nv))",
				"             status = ((rmStatus == NV_OK) ? 0 : -EINVAL);\n             if (rmStatus == NV_OK && (nvlfp->gs_client_accept || !nvlfp->gs_host_checked))\n                 status = gs_rewrite_build_version(nvlfp, arg_cmd, arg_copy, arg_size);\n+            if (NV_IS_CTL_DEVICE(nv))",
				1,
			)
			if err := ApplySourcePatch(h, workDir, []byte(adapted), nil); err != nil {
				t.Fatalf("cprm-nostall-nvc.patch: %v", err)
			}
			if tc.major >= 595 {
				if err := ApplyEmbeddedPatch(h, workDir, "hags-gb20x-gfxp-wfi.patch", nil); err != nil {
					t.Fatalf("hags-gb20x-gfxp-wfi.patch: %v", err)
				}
			}
			if err := ApplyEmbeddedPatch(h, workDir, "os-free-mem-vmalloc-guard.patch", nil); err != nil {
				t.Fatalf("os-free-mem-vmalloc-guard.patch: %v", err)
			}
			if err := ApplyEmbeddedPatch(h, workDir, "isr-bh-mutex-guard.patch", nil); err != nil {
				t.Fatalf("isr-bh-mutex-guard.patch: %v", err)
			}
			if err := ApplyVirtfnPMShutdownGuard(h, workDir); err != nil {
				t.Fatalf("ApplyVirtfnPMShutdownGuard: %v", err)
			}
			if err := ApplySRIOVSuspendGuard(h, workDir, nil); err != nil {
				t.Fatalf("ApplySRIOVSuspendGuard: %v", err)
			}
			if err := ApplyEmbeddedPatch(h, workDir, "vgpu-vfio-default-params.patch", nil); err != nil {
				t.Fatalf("vgpu-vfio-default-params.patch: %v", err)
			}
			if err := ApplyEmbeddedPatch(h, workDir, "vgpu-vfio-mig-state.patch", nil); err != nil {
				t.Fatalf("vgpu-vfio-mig-state.patch: %v", err)
			}
			if err := ApplyVgpuVfioLifecycleSafety(h, workDir); err != nil {
				t.Fatalf("ApplyVgpuVfioLifecycleSafety: %v", err)
			}
			if err := ApplyVgpuVfioHwsResponder(h, workDir, tc.major, nil); err != nil {
				t.Fatalf("ApplyVgpuVfioHwsResponder: %v", err)
			}

			cmd := exec.Command("make",
				"-j"+strconv.Itoa(jobs),
				"SYSSRC="+sysSrc,
				"NV_KERNEL_MODULES=nvidia nvidia-vgpu-vfio nvidia-modeset nvidia-drm",
				"modules",
			)
			cmd.Dir = workDir
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("kbuild failed for %s: %v\n%s", tc.name, err, string(out))
			}
			for _, ko := range []string{"nvidia.ko", "nvidia-vgpu-vfio.ko", "nvidia-modeset.ko", "nvidia-drm.ko"} {
				if _, serr := os.Stat(filepath.Join(workDir, ko)); serr != nil {
					t.Fatalf("missing compiled module %s: %v", ko, serr)
				}
			}
		})
	}
}
