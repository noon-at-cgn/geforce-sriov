// SPDX-License-Identifier: MIT

package unraid

import (
	"context"
	"testing"

	"github.com/noon-at-cgn/geforce-sriov/internal/config"
	"github.com/noon-at-cgn/geforce-sriov/internal/driver"
)

func TestUnraid_WaveC_VersionAlignedLibsVulkanShareAndDesktopUtils(t *testing.T) {
	ctx := context.Background()
	h := newFakeUnraidHost()
	kver := h.Kernel
	populateFakeRAMState(h, kver)

	// Configure R620 version split: host 620.70.04, guest 620.73.04.
	const (
		hostVer  = "620.70.04"
		guestVer = "620.73.04"
	)
	h.AddFile(config.DriverBuildPath, "kernel="+kver+"\ndriver_version="+hostVer+"\n")
	h.AddFile(config.DriverBuildPathForKernel(kver), "kernel="+kver+"\ndriver_version="+hostVer+"\n")
	h.AddFileBytes("/usr/lib64/libnvidia-ml.so."+hostVer, []byte("HOST_NVML_620"), 0o755)
	h.AddSymlink("/usr/lib64/libnvidia-ml.so.1", "libnvidia-ml.so."+hostVer)

	ext := "/tmp/ext-unraid-wavec"
	h.AddFileBytes(ext+"/libcuda.so."+guestVer, []byte("CUDA_ELF"), 0o755)
	h.AddFileBytes(ext+"/libnvidia-glcore.so."+guestVer, []byte("GLCORE_ELF"), 0o755)
	h.AddFileBytes(ext+"/libnvidia-cfg.so."+guestVer, []byte("CFG_ELF"), 0o755)
	h.AddFileBytes(ext+"/libGLX_nvidia.so."+guestVer, []byte("GLX_ELF"), 0o755)
	h.AddFileBytes(ext+"/libvdpau_nvidia.so."+guestVer, []byte("VDPAU_ELF"), 0o755)
	h.AddFileBytes(ext+"/libnvidia-allocator.so."+guestVer, []byte("ALLOC_ELF"), 0o755)
	h.AddFileBytes(ext+"/libnvidia-egl-wayland2.so.1.0.2", []byte("WL2_ELF"), 0o755)
	h.AddFileBytes(ext+"/nvidia_icd.json", []byte(`{"ICD":{"library_path":"libGLX_nvidia.so.0"}}`), 0o644)
	h.AddFileBytes(ext+"/nvidia_layers.json", []byte(`{"layers":[{"name":"VK_LAYER_NV_optimus"}]}`), 0o644)
	h.AddFileBytes(ext+"/nvidia-settings", []byte("NV_SETTINGS"), 0o755)
	h.AddFileBytes(ext+"/nvidia-xconfig", []byte("NV_XCONFIG"), 0o755)
	h.AddFileBytes(ext+"/nvidia-ngx-updater", []byte("NV_NGX_UPDATER"), 0o755)

	libHost := &unraidLibDir64Host{Host: h}
	nvRes, err := driver.SyncHostLibs(ctx, libHost, driver.NVLibsOptions{
		HostCUDA:          true,
		HostDesktop:       true,
		ExtractedDir:      ext,
		DriverVersion:     guestVer,
		HostDriverVersion: hostVer,
	})
	if err != nil || len(nvRes.Warnings) != 0 {
		t.Fatalf("SyncHostLibs err=%v warnings=%v", err, nvRes.Warnings)
	}

	// Sync to Unraid flash and verify manifest matches RAM cleanly.
	syncRes, err := Sync(ctx, h, SyncOptions{Kernel: kver})
	if err != nil {
		t.Fatalf("Sync: %v", err)
	}
	if !syncRes.BundleWritten {
		t.Fatalf("expected Sync to write flash bundle")
	}

	// Extract bundle onto a clean RAM rootfs and verify regular <hostVer> files,
	// <guestVer> compat symlinks, Vulkan /usr/share/vulkan/*, and desktop utilities.
	bundleBytes, err := h.ReadFile(BundlePath(kver))
	if err != nil {
		t.Fatalf("read flash bundle: %v", err)
	}
	clean := newFakeUnraidHost()
	if _, err := ExtractBundle(clean, bundleBytes); err != nil {
		t.Fatalf("ExtractBundle: %v", err)
	}

	for _, regPath := range []string{
		"/usr/lib64/libcuda.so." + hostVer,
		"/usr/lib64/libnvidia-glcore.so." + hostVer,
		"/usr/lib64/libnvidia-cfg.so." + hostVer,
		"/usr/lib64/libGLX_nvidia.so." + hostVer,
		"/usr/lib64/vdpau/libvdpau_nvidia.so." + hostVer,
		"/usr/lib64/libnvidia-egl-wayland2.so.1.0.2",
		"/usr/share/vulkan/icd.d/nvidia_icd.json",
		"/usr/share/vulkan/implicit_layer.d/nvidia_layers.json",
		"/usr/bin/nvidia-settings",
		"/usr/bin/nvidia-xconfig",
		"/usr/bin/nvidia-ngx-updater",
	} {
		lfi, err := clean.Lstat(regPath)
		if err != nil || !lfi.Mode().IsRegular() {
			t.Fatalf("expected regular file %s in extracted bundle (err=%v mode=%v)", regPath, err, lfi)
		}
	}

	wantLinks := map[string]string{
		"/usr/lib64/libcuda.so." + guestVer:               "libcuda.so." + hostVer,
		"/usr/lib64/libcuda.so.1":                         "libcuda.so." + hostVer,
		"/usr/lib64/libnvidia-glcore.so." + guestVer:      "libnvidia-glcore.so." + hostVer,
		"/usr/lib64/libnvidia-cfg.so." + guestVer:         "libnvidia-cfg.so." + hostVer,
		"/usr/lib64/libnvidia-cfg.so.1":                   "libnvidia-cfg.so." + hostVer,
		"/usr/lib64/libGLX_nvidia.so." + guestVer:         "libGLX_nvidia.so." + hostVer,
		"/usr/lib64/libGLX_nvidia.so.0":                   "libGLX_nvidia.so." + hostVer,
		"/usr/lib64/libGLX_indirect.so.0":                 "libGLX_nvidia.so.0",
		"/usr/lib64/vdpau/libvdpau_nvidia.so." + guestVer: "libvdpau_nvidia.so." + hostVer,
		"/usr/lib64/vdpau/libvdpau_nvidia.so.1":           "libvdpau_nvidia.so." + hostVer,
		"/usr/lib64/libvdpau_nvidia.so":                   "vdpau/libvdpau_nvidia.so." + hostVer,
		"/usr/lib64/gbm/nvidia-drm_gbm.so":                "../libnvidia-allocator.so." + hostVer,
		"/usr/lib64/libnvidia-egl-wayland2.so.1":          "libnvidia-egl-wayland2.so.1.0.2",
	}
	for lp, want := range wantLinks {
		got, err := clean.Readlink(lp)
		if err != nil || got != want {
			t.Fatalf("extracted symlink %s -> %q (err=%v), want %q", lp, got, err, want)
		}
	}

	// Verify manifestMatchesRAM recognizes both regular <hostVer> files and <guestVer> symlinks.
	mfBytes, err := h.ReadFile(BundleManifestPath(kver))
	if err != nil {
		t.Fatalf("read bundle manifest: %v", err)
	}
	mf, ok := parseBundleManifest(mfBytes)
	if !ok {
		t.Fatalf("parseBundleManifest failed")
	}
	if !manifestMatchesRAM(h, kver, mf) {
		t.Fatalf("manifestMatchesRAM returned false for synced version-aligned bundle")
	}
}
