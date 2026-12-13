package driver

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/noon-at-cgn/geforce-sriov/internal/config"
	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
)

const sampleDrmModeset580C = `
static void __nv_drm_handle_flip_event(struct nv_drm_crtc *nv_crtc)
{
    struct drm_device *dev = nv_crtc->base.dev;
    struct nv_drm_device *nv_dev = to_nv_device(dev);
    struct nv_drm_flip *nv_flip;

    /*
     * Acquire event_lock before nv_flip object dequeue, otherwise immediate
     * flip event delivery from nv_drm_atomic_commit() races ahead and
     * messes up with event delivery order.
     */
    spin_lock(&dev->event_lock);
    nv_flip = nv_drm_crtc_dequeue_flip(nv_crtc);
    if (likely(nv_flip != NULL)) {
        struct nv_drm_flip *nv_deferred_flip, *nv_next_deferred_flip;

        if (nv_flip->event != NULL) {
            drm_crtc_send_vblank_event(&nv_crtc->base, nv_flip->event);
        }
        list_for_each_entry_safe(nv_deferred_flip, nv_next_deferred_flip,
                                 &nv_flip->deferred_flip_list, list_entry) {
            nv_drm_free(nv_deferred_flip);
        }
    }
    spin_unlock(&dev->event_lock);

    wake_up_all(&nv_dev->flip_event_wq);

    nv_drm_free(nv_flip);
}

int nv_drm_atomic_commit(struct drm_device *dev, struct drm_atomic_state *state, bool nonblock)
{
        if (nv_new_crtc_state->nv_flip != NULL) {
            /*
             * Then, if no more pending flips for this crtc, deliver event for the
             * current flip.
             */
            if (nv_new_crtc_state->nv_flip->event != NULL) {
                spin_lock(&dev->event_lock);
                drm_crtc_send_vblank_event(crtc,
                                           nv_new_crtc_state->nv_flip->event);
                spin_unlock(&dev->event_lock);
            }

            nv_drm_free(nv_new_crtc_state->nv_flip);
        }
    return 0;
}
`

const sampleDrmModeset620C = `
static void __nv_drm_handle_flip_event(struct nv_drm_crtc *nv_crtc)
{
    struct drm_device *dev = nv_crtc->base.dev;
    struct nv_drm_device *nv_dev = to_nv_device(dev);
    struct nv_drm_flip *nv_flip;

    /*
     * Acquire event_lock before nv_flip object dequeue, otherwise immediate
     * flip event delivery from nv_drm_atomic_commit() races ahead and
     * messes up with event delivery order.
     */
    spin_lock(&dev->event_lock);
    nv_flip = nv_drm_crtc_dequeue_flip(nv_crtc);
    if (likely(nv_flip != NULL)) {
        struct nv_drm_flip *nv_deferred_flip, *nv_next_deferred_flip;

        if (nv_flip->event != NULL) {
            nv_drm_crtc_send_vblank_event(&nv_crtc->base, nv_flip->event);
        }
        list_for_each_entry_safe(nv_deferred_flip, nv_next_deferred_flip,
                                 &nv_flip->deferred_flip_list, list_entry) {
            nv_drm_free(nv_deferred_flip);
        }
    }
    spin_unlock(&dev->event_lock);

    wake_up_all(&nv_dev->flip_event_wq);

    nv_drm_free(nv_flip);
}

int nv_drm_atomic_commit(struct drm_device *dev, nv_drm_atomic_state_base_t *state, bool nonblock)
{
        if (nv_new_crtc_state->nv_flip != NULL) {
            /*
             * Then, if no more pending flips for this crtc, deliver event for the
             * current flip.
             */
            if (nv_new_crtc_state->nv_flip->event != NULL) {
                spin_lock(&dev->event_lock);
                nv_drm_crtc_send_vblank_event(crtc,
                                           nv_new_crtc_state->nv_flip->event);
                spin_unlock(&dev->event_lock);
            }

            nv_drm_free(nv_new_crtc_state->nv_flip);
        }
    return 0;
}
`

const sampleDrmGemNvkmsC = `
int nv_drm_dumb_create(
    struct drm_file *file_priv,
    struct drm_device *dev, struct drm_mode_create_dumb *args)
{
    allocParams.layout = NvKmsSurfaceMemoryLayoutPitch;
    allocParams.type = NVKMS_KAPI_ALLOCATION_TYPE_SCANOUT;
    allocParams.size = args->size;
    allocParams.noDisplayCaching = true;
    allocParams.useVideoMemory = nv_dev->hasVideoMemory;
    allocParams.compressible = &compressible;

    pMemory = nvKms->allocateMemory(nv_dev->pDevice, &allocParams);
    if (pMemory == NULL) {
        ret = -ENOMEM;
        NV_DRM_DEV_LOG_ERR(
            nv_dev,
            "Failed to allocate NvKmsKapiMemory for dumb object of size %" NvU64_fmtu,
            args->size);
        goto nvkms_alloc_memory_failed;
    }
    return 0;
}
`

func TestCompanion_DrmPatchesSyntheticAndIdempotent(t *testing.T) {
	for _, tc := range []struct {
		name     string
		modesetC string
	}{
		{"r580", sampleDrmModeset580C},
		{"r620", sampleDrmModeset620C},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fh := sys.NewFakeHost()
			fh.AddFile("/scratch/nvidia-drm/nvidia-drm-modeset.c", tc.modesetC)
			fh.AddFile("/scratch/nvidia-drm/nvidia-drm-gem-nvkms-memory.c", sampleDrmGemNvkmsC)

			if err := ApplyCompanionDRMPatches(fh, "/scratch", nil); err != nil {
				t.Fatalf("ApplyCompanionDRMPatches: %v", err)
			}

			gotModeset, _ := fh.ReadFile("/scratch/nvidia-drm/nvidia-drm-modeset.c")
			ms := string(gotModeset)
			if strings.Contains(ms, "spin_lock(&dev->event_lock)") || strings.Contains(ms, "spin_unlock(&dev->event_lock)") {
				t.Fatalf("unpatched spin_lock/spin_unlock(&dev->event_lock) remains in nvidia-drm-modeset.c")
			}
			if strings.Count(ms, "spin_lock_irqsave(&dev->event_lock, flags)") != 2 ||
				strings.Count(ms, "spin_unlock_irqrestore(&dev->event_lock, flags)") != 2 {
				t.Fatalf("expected 2 irqsave/irqrestore pairs in nvidia-drm-modeset.c, got:\n%s", ms)
			}

			gotGem, _ := fh.ReadFile("/scratch/nvidia-drm/nvidia-drm-gem-nvkms-memory.c")
			gs := string(gotGem)
			if !strings.Contains(gs, "allocParams.useVideoMemory = false;") ||
				!strings.Contains(gs, "falling back to sysmem") {
				t.Fatalf("missing sysmem fallback in nvidia-drm-gem-nvkms-memory.c")
			}

			// Idempotency check.
			if err := ApplyCompanionDRMPatches(fh, "/scratch", nil); err != nil {
				t.Fatalf("second ApplyCompanionDRMPatches: %v", err)
			}
			gotModeset2, _ := fh.ReadFile("/scratch/nvidia-drm/nvidia-drm-modeset.c")
			gotGem2, _ := fh.ReadFile("/scratch/nvidia-drm/nvidia-drm-gem-nvkms-memory.c")
			if string(gotModeset2) != ms || string(gotGem2) != gs {
				t.Fatalf("ApplyCompanionDRMPatches is not idempotent")
			}
		})
	}

	t.Run("fail-closed-on-present-mismatched-file", func(t *testing.T) {
		fh := sys.NewFakeHost()
		fh.AddFile("/scratch/nvidia-drm/nvidia-drm-modeset.c", "/* unexpected content */\n")
		if err := ApplyCompanionDRMPatches(fh, "/scratch", nil); err == nil {
			t.Fatalf("expected fail-closed error when present nvidia-drm-modeset.c does not match")
		}
	})
}

func TestCompanion_StageCompanionModulesDrmPatchesRealTrees(t *testing.T) {
	corpusDir := strings.TrimSpace(os.Getenv("GEFORCE_SRIOV_TEST_CORPUS_DIR"))
	if corpusDir == "" {
		t.Skip("set GEFORCE_SRIOV_TEST_CORPUS_DIR to run real-tree companion DRM patch verification")
	}

	trees := []struct {
		name     string
		dir      string
		hostVer  string
		guestVer string
	}{
		{"580.159.03-grid", filepath.Join(corpusDir, "trees", "NVIDIA-Linux-x86_64-580.159.03-grid"), "580.159.01", "580.159.03"},
		{"620.70.06-grid", filepath.Join(corpusDir, "trees", "NVIDIA-Linux-x86_64-620.70.06-grid"), "620.70.04", "620.70.06"},
		{"620.73.04-grid", filepath.Join(corpusDir, "trees", "NVIDIA-Linux-x86_64-620.73.04-grid"), "620.70.04", "620.73.04"},
	}

	checked := 0
	for _, tc := range trees {
		modesetBytes, err := os.ReadFile(filepath.Join(tc.dir, "kernel", "nvidia-drm", "nvidia-drm-modeset.c"))
		if err != nil {
			continue
		}
		gemBytes, err := os.ReadFile(filepath.Join(tc.dir, "kernel", "nvidia-drm", "nvidia-drm-gem-nvkms-memory.c"))
		if err != nil {
			continue
		}
		drvBytes, err := os.ReadFile(filepath.Join(tc.dir, "kernel", "nvidia-drm", "nvidia-drm-drv.c"))
		if err != nil {
			continue
		}
		nvkmsBytes, err := os.ReadFile(filepath.Join(tc.dir, "kernel", "nvidia-modeset", "nvidia-modeset-linux.c"))
		if err != nil {
			continue
		}
		checked++

		t.Run(tc.name, func(t *testing.T) {
			fh := sys.NewFakeHost()
			fh.AddFile("/guest/kernel/nvidia-drm/nvidia-drm.Kbuild", "obj-m += nvidia-drm.o\n")
			fh.AddFile("/guest/kernel/nvidia-drm/nvidia-drm-modeset.c", string(modesetBytes))
			fh.AddFile("/guest/kernel/nvidia-drm/nvidia-drm-gem-nvkms-memory.c", string(gemBytes))
			fh.AddFile("/guest/kernel/nvidia-drm/nvidia-drm-drv.c", string(drvBytes))
			fh.AddFile("/guest/kernel/nvidia-modeset/nvidia-modeset-linux.c", string(nvkmsBytes))
			fh.AddFile("/scratch/Kbuild", "obj-m += nvidia.o\n")

			cfg := config.Default()
			cfg.HostDisplay = config.HostDisplayDesktop
			cfg.HostCUDA = false

			_, err := stageCompanionModules(context.Background(), fh, "/scratch", "6.8.12-test", tc.hostVer, PrepareOptions{
				Config:            cfg,
				LinuxGuestRunPath: "/guest",
				LinuxGuestVersion: tc.guestVer,
			})
			if err != nil {
				t.Fatalf("stageCompanionModules: %v", err)
			}

			// Verify zero conflict with gpu-allow.patch applied right after stageCompanionModules.
			if err := ApplyEmbeddedPatch(fh, "/scratch", "gpu-allow.patch", nil); err != nil {
				t.Fatalf("gpu-allow.patch after stageCompanionModules: %v", err)
			}

			gotModeset, _ := fh.ReadFile("/scratch/nvidia-drm/nvidia-drm-modeset.c")
			ms := string(gotModeset)
			if strings.Contains(ms, "spin_lock(&dev->event_lock)") || strings.Contains(ms, "spin_unlock(&dev->event_lock)") {
				t.Fatalf("bare event_lock spin_lock/spin_unlock still present in %s", tc.name)
			}
			if strings.Count(ms, "spin_lock_irqsave(&dev->event_lock, flags)") != 2 ||
				strings.Count(ms, "spin_unlock_irqrestore(&dev->event_lock, flags)") != 2 {
				t.Fatalf("expected 2 irqsave/irqrestore pairs in %s", tc.name)
			}

			gotGem, _ := fh.ReadFile("/scratch/nvidia-drm/nvidia-drm-gem-nvkms-memory.c")
			if !strings.Contains(string(gotGem), "falling back to sysmem") {
				t.Fatalf("missing sysmem fallback in %s", tc.name)
			}
		})
	}
	if checked == 0 {
		t.Skipf("no real grid trees found under %s", corpusDir)
	}
}
