// SPDX-License-Identifier: MIT

package driver

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
)

func TestDetectHostLibDir32_MultiDistro(t *testing.T) {
	t.Run("arch_cachyos_lib32_with_glibc", func(t *testing.T) {
		h := sys.NewFakeHost()
		h.MkdirAll("/usr/lib", 0o755)
		h.AddFile("/usr/lib32/libc.so.6", "glibc-32")
		if got := detectHostLibDir32(h, "/usr/lib"); got != "/usr/lib32" {
			t.Fatalf("detectHostLibDir32(Arch glibc) = %q, want /usr/lib32", got)
		}
	})

	t.Run("arch_cachyos_lib32_with_existing_shared_libs", func(t *testing.T) {
		h := sys.NewFakeHost()
		h.MkdirAll("/usr/lib", 0o755)
		h.AddFile("/usr/lib32/libvulkan.so.1", "vulkan-32")
		if got := detectHostLibDir32(h, "/usr/lib"); got != "/usr/lib32" {
			t.Fatalf("detectHostLibDir32(Arch .so) = %q, want /usr/lib32", got)
		}
	})

	t.Run("arch_empty_lib32_skipped", func(t *testing.T) {
		h := sys.NewFakeHost()
		h.MkdirAll("/usr/lib", 0o755)
		h.MkdirAll("/usr/lib32", 0o755)
		if got := detectHostLibDir32(h, "/usr/lib"); got != "" {
			t.Fatalf("detectHostLibDir32(empty /usr/lib32) = %q, want empty", got)
		}
	})

	t.Run("debian_ubuntu_multiarch_i386", func(t *testing.T) {
		h := sys.NewFakeHost()
		h.MkdirAll("/usr/lib/x86_64-linux-gnu", 0o755)
		h.AddFile("/usr/lib/i386-linux-gnu/libc.so.6", "glibc-i386")
		if got := detectHostLibDir32(h, "/usr/lib/x86_64-linux-gnu"); got != "/usr/lib/i386-linux-gnu" {
			t.Fatalf("detectHostLibDir32(Debian libc) = %q, want /usr/lib/i386-linux-gnu", got)
		}
	})

	t.Run("debian_ubuntu_multiarch_ld_linux", func(t *testing.T) {
		h := sys.NewFakeHost()
		h.MkdirAll("/usr/lib/x86_64-linux-gnu", 0o755)
		h.AddFile("/usr/lib/i386-linux-gnu/ld-linux.so.2", "ld-i386")
		if got := detectHostLibDir32(h, "/usr/lib/x86_64-linux-gnu"); got != "/usr/lib/i386-linux-gnu" {
			t.Fatalf("detectHostLibDir32(Debian ld-linux) = %q, want /usr/lib/i386-linux-gnu", got)
		}
	})

	t.Run("debian_i386_dir_without_glibc_skipped", func(t *testing.T) {
		h := sys.NewFakeHost()
		h.MkdirAll("/usr/lib/x86_64-linux-gnu", 0o755)
		h.MkdirAll("/usr/lib/i386-linux-gnu", 0o755)
		// Even if /usr/lib/libc.so.6 somehow existed, Debian must NEVER return /usr/lib!
		h.AddFile("/usr/lib/libc.so.6", "not-fedora")
		if got := detectHostLibDir32(h, "/usr/lib/x86_64-linux-gnu"); got != "" {
			t.Fatalf("detectHostLibDir32(Debian without i386 glibc) = %q, want empty", got)
		}
	})

	t.Run("fedora_rhel_lib64_with_32bit_glibc", func(t *testing.T) {
		h := sys.NewFakeHost()
		h.MkdirAll("/usr/lib64", 0o755)
		h.AddFile("/usr/lib/libc.so.6", "glibc-i686")
		if got := detectHostLibDir32(h, "/usr/lib64"); got != "/usr/lib" {
			t.Fatalf("detectHostLibDir32(Fedora glibc.i686) = %q, want /usr/lib", got)
		}
	})

	t.Run("fedora_rhel_lib64_without_32bit_glibc_skipped", func(t *testing.T) {
		h := sys.NewFakeHost()
		h.MkdirAll("/usr/lib64", 0o755)
		h.MkdirAll("/usr/lib/systemd", 0o755)
		if got := detectHostLibDir32(h, "/usr/lib64"); got != "" {
			t.Fatalf("detectHostLibDir32(Fedora 64-only) = %q, want empty", got)
		}
	})

	t.Run("headless_proxmox_no_32bit_dir", func(t *testing.T) {
		h := sys.NewFakeHost()
		h.MkdirAll("/usr/lib/x86_64-linux-gnu", 0o755)
		if got := detectHostLibDir32(h, "/usr/lib/x86_64-linux-gnu"); got != "" {
			t.Fatalf("detectHostLibDir32(headless Proxmox) = %q, want empty", got)
		}
	})
}

func TestNVLibs_Multilib32_WineNGX_R620Libs_AppProfiles_RoundTrip(t *testing.T) {
	ctx := context.Background()
	const ver = "620.73.04"
	inConf := "Section \"OutputClass\"\n    Identifier \"nvidia\"\n    Driver \"nvidia\"\nEndSection\n"
	icdJSON := "{\n    \"file_format_version\" : \"1.0.1\",\n    \"ICD\": {\n        \"library_path\": \"libGLX_nvidia.so.0\",\n        \"api_version\" : \"1.4.357\"\n    }\n}\n"

	t.Run("full_install_backup_restore_on_debian_multiarch", func(t *testing.T) {
		h := sys.NewFakeHost()
		h.MkdirAll("/usr/lib/x86_64-linux-gnu", 0o755)
		h.AddFile("/usr/lib/i386-linux-gnu/libc.so.6", "distro-glibc-32")

		// Pre-existing distro files that MUST be backed up and restored byte-for-byte.
		preExisting := map[string]string{
			"/usr/lib/x86_64-linux-gnu/libnvidia-tileiras.so." + ver:           "distro-64-tileiras",
			"/usr/lib/i386-linux-gnu/libGLX_nvidia.so." + ver:                  "distro-32-glx",
			"/usr/lib/i386-linux-gnu/libGLX_nvidia.so.0":                       "", // symlink below
			"/usr/share/nvidia/nvidia-application-profiles-" + ver + "-rc":     "distro-app-profiles-rc",
			"/usr/lib/x86_64-linux-gnu/libnvidia-ngx-builtin-dlssd.so.310.9.0": "distro-dlssd",
			"/usr/lib/i386-linux-gnu/libcuda.so." + ver:                        "distro-32-cuda",
			"/usr/lib/x86_64-linux-gnu/libnvidia-ml.so." + ver:                 "host-64-nvml-untouched",
			"/usr/lib/i386-linux-gnu/libnvidia-ml.so." + ver:                   "distro-32-nvml",
			"/usr/lib/i386-linux-gnu/libGL.so.1.7.0":                           "distro-32-glvnd-untouched",
			"/usr/lib/x86_64-linux-gnu/libGL.so.1.7.0":                         "distro-64-glvnd-untouched",
			"/usr/lib/i386-linux-gnu/libOpenCL.so.1.0.0":                       "distro-32-ocl-untouched",
			"/usr/lib/x86_64-linux-gnu/libOpenCL.so.1.0.0":                     "distro-64-ocl-untouched",
			"/usr/lib/x86_64-linux-gnu/libnvidia-ngx.so." + ver:                "distro-64-ngx",
		}
		for p, body := range preExisting {
			if body != "" {
				h.AddFile(p, body)
			}
		}
		h.AddSymlink("/usr/lib/i386-linux-gnu/libGLX_nvidia.so.0", "libGLX_nvidia.so.old")

		var ldconfigCalls int
		h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			if name == "ldconfig" && len(args) == 0 {
				ldconfigCalls++
			}
			return sys.ExecResult{}, nil
		}

		ext := "/tmp/extracted-" + ver
		// 64-bit files
		h.AddFile(ext+"/libcuda.so."+ver, "new-64-cuda")
		h.AddFile(ext+"/libnvidia-tileiras.so."+ver, "new-64-tileiras")
		h.AddFile(ext+"/libnvidia-ngx.so."+ver, "new-64-ngx")
		h.AddFile(ext+"/libnvidia-ngx-builtin-dlssd.so.310.9.0", "new-64-dlssd")
		h.AddFile(ext+"/libnvidia-rtcore.so."+ver, "new-64-rtcore")
		h.AddFile(ext+"/libGLX_nvidia.so."+ver, "new-64-glx")
		h.AddFile(ext+"/libEGL_nvidia.so."+ver, "new-64-egl")
		h.AddFile(ext+"/libnvidia-allocator.so."+ver, "new-64-alloc")
		h.AddFile(ext+"/libnvidia-ml.so."+ver, "guest-64-nvml-forbidden")
		h.AddFile(ext+"/libGL.so.1.7.0", "guest-64-glvnd-forbidden")
		h.AddFile(ext+"/libOpenCL.so.1.0.0", "guest-64-ocl-forbidden")
		h.AddFile(ext+"/nvidia_icd.json", icdJSON)
		h.AddFile(ext+"/nvidia-drm-outputclass.conf", inConf)
		// Wine / Proton NGX DLLs
		h.AddFileBytes(ext+"/_nvngx.dll", []byte("wine-underscore-nvngx"), 0o700)
		h.AddFileBytes(ext+"/nvngx.dll", []byte("wine-nvngx"), 0o700)
		h.AddFileBytes(ext+"/nvngx_dlssg.dll", []byte("wine-dlssg"), 0o700)
		h.AddFileBytes(ext+"/nvngx_update.exe", []byte("wine-update-exe"), 0o700)
		h.AddFileBytes(ext+"/ngx-builtins/nvngx_dlssd.dll", []byte("wine-dlssd"), 0o700)
		// Application profiles
		h.AddFile(ext+"/nvidia-application-profiles-"+ver+"-rc", "new-app-profiles-rc")
		h.AddFile(ext+"/nvidia-application-profiles-"+ver+"-key-documentation", "new-app-profiles-doc")
		// 32-bit files
		h.AddFile(ext+"/32/libcuda.so."+ver, "new-32-cuda")
		h.AddFile(ext+"/32/libnvidia-ptxjitcompiler.so."+ver, "new-32-ptx")
		h.AddFile(ext+"/32/libnvidia-nvvm.so."+ver, "new-32-nvvm")
		h.AddFile(ext+"/32/libnvidia-tileiras.so."+ver, "new-32-tileiras")
		h.AddFile(ext+"/32/libGLX_nvidia.so."+ver, "new-32-glx")
		h.AddFile(ext+"/32/libEGL_nvidia.so."+ver, "new-32-egl")
		h.AddFile(ext+"/32/libGLESv2_nvidia.so."+ver, "new-32-gles2")
		h.AddFile(ext+"/32/libGLESv1_CM_nvidia.so."+ver, "new-32-gles1")
		h.AddFile(ext+"/32/libnvidia-glcore.so."+ver, "new-32-glcore")
		h.AddFile(ext+"/32/libnvidia-glvkspirv.so."+ver, "new-32-spirv")
		h.AddFile(ext+"/32/libnvidia-allocator.so."+ver, "new-32-alloc")
		h.AddFile(ext+"/32/libvdpau_nvidia.so."+ver, "new-32-vdpau")
		h.AddFile(ext+"/32/libnvidia-ml.so."+ver, "new-32-nvml")
		h.AddFile(ext+"/32/libGL.so.1.7.0", "guest-32-glvnd-forbidden")
		h.AddFile(ext+"/32/libOpenCL.so.1.0.0", "guest-32-ocl-forbidden")

		res, err := SyncHostLibs(ctx, h, NVLibsOptions{
			HostCUDA:      true,
			HostDesktop:   true,
			ExtractedDir:  ext,
			DriverVersion: ver,
		})
		if err != nil {
			t.Fatalf("SyncHostLibs install failed: %v", err)
		}
		if len(res.Warnings) != 0 {
			t.Fatalf("unexpected install warnings: %v", res.Warnings)
		}
		if ldconfigCalls != 1 {
			t.Fatalf("expected ldconfig called once on install, got %d", ldconfigCalls)
		}

		// Verify installed files and permissions.
		wantFiles := map[string]struct {
			body string
			exec bool
		}{
			"/usr/lib/x86_64-linux-gnu/libnvidia-tileiras.so." + ver:                      {"new-64-tileiras", true},
			"/usr/lib/x86_64-linux-gnu/libnvidia-ngx.so." + ver:                           {"new-64-ngx", true},
			"/usr/lib/x86_64-linux-gnu/libnvidia-ngx-builtin-dlssd.so.310.9.0":            {"new-64-dlssd", true},
			"/usr/lib/x86_64-linux-gnu/nvidia/wine/_nvngx.dll":                            {"wine-underscore-nvngx", true},
			"/usr/lib/x86_64-linux-gnu/nvidia/wine/nvngx.dll":                             {"wine-nvngx", true},
			"/usr/lib/x86_64-linux-gnu/nvidia/wine/nvngx_dlssg.dll":                       {"wine-dlssg", true},
			"/usr/lib/x86_64-linux-gnu/nvidia/wine/nvngx_update.exe":                      {"wine-update-exe", true},
			"/usr/lib/x86_64-linux-gnu/nvidia/wine/nvngx_dlssd.dll":                       {"wine-dlssd", true},
			"/usr/share/nvidia/nvidia-application-profiles-" + ver + "-rc":                {"new-app-profiles-rc", false},
			"/usr/share/nvidia/nvidia-application-profiles-" + ver + "-key-documentation": {"new-app-profiles-doc", false},
			"/usr/lib/i386-linux-gnu/libcuda.so." + ver:                                   {"new-32-cuda", true},
			"/usr/lib/i386-linux-gnu/libnvidia-tileiras.so." + ver:                        {"new-32-tileiras", true},
			"/usr/lib/i386-linux-gnu/libGLX_nvidia.so." + ver:                             {"new-32-glx", true},
			"/usr/lib/i386-linux-gnu/libEGL_nvidia.so." + ver:                             {"new-32-egl", true},
			"/usr/lib/i386-linux-gnu/libGLESv2_nvidia.so." + ver:                          {"new-32-gles2", true},
			"/usr/lib/i386-linux-gnu/libGLESv1_CM_nvidia.so." + ver:                       {"new-32-gles1", true},
			"/usr/lib/i386-linux-gnu/libnvidia-glcore.so." + ver:                          {"new-32-glcore", true},
			"/usr/lib/i386-linux-gnu/libnvidia-glvkspirv.so." + ver:                       {"new-32-spirv", true},
			"/usr/lib/i386-linux-gnu/libnvidia-allocator.so." + ver:                       {"new-32-alloc", true},
			"/usr/lib/i386-linux-gnu/vdpau/libvdpau_nvidia.so." + ver:                     {"new-32-vdpau", true},
			"/usr/lib/i386-linux-gnu/libnvidia-ml.so." + ver:                              {"new-32-nvml", true},
			"/usr/share/vulkan/icd.d/nvidia_icd.json":                                     {icdJSON, false},
		}
		for path, want := range wantFiles {
			got, err := h.ReadFile(path)
			if err != nil || string(got) != want.body {
				t.Fatalf("installed %s = %q (err=%v), want %q", path, string(got), err, want.body)
			}
			fi, err := h.Stat(path)
			if err != nil {
				t.Fatalf("stat %s: %v", path, err)
			}
			if want.exec && fi.Mode().Perm() != 0o755 {
				t.Fatalf("%s perm = %o, want 0755", path, fi.Mode().Perm())
			}
		}

		// Verify architecture-independent library_path in installed nvidia_icd.json.
		icdRaw, err := h.ReadFile("/usr/share/vulkan/icd.d/nvidia_icd.json")
		if err != nil {
			t.Fatalf("read nvidia_icd.json: %v", err)
		}
		var icdDoc struct {
			ICD struct {
				LibraryPath string `json:"library_path"`
			} `json:"ICD"`
		}
		if err := json.Unmarshal(icdRaw, &icdDoc); err != nil || icdDoc.ICD.LibraryPath != "libGLX_nvidia.so.0" {
			t.Fatalf("nvidia_icd.json library_path = %q (err=%v), want libGLX_nvidia.so.0", icdDoc.ICD.LibraryPath, err)
		}

		// Verify 64-bit and 32-bit symlinks.
		wantLinks := map[string]string{
			"/usr/lib/x86_64-linux-gnu/libnvidia-tileiras.so.1":     "libnvidia-tileiras.so." + ver,
			"/usr/lib/x86_64-linux-gnu/libnvidia-ngx.so.1":          "libnvidia-ngx.so." + ver,
			"/usr/lib/x86_64-linux-gnu/libGLX_indirect.so.0":        "libGLX_nvidia.so.0",
			"/usr/lib/x86_64-linux-gnu/gbm/nvidia-drm_gbm.so":       "../libnvidia-allocator.so." + ver,
			"/usr/lib/i386-linux-gnu/libcuda.so.1":                  "libcuda.so." + ver,
			"/usr/lib/i386-linux-gnu/libcuda.so":                    "libcuda.so.1",
			"/usr/lib/i386-linux-gnu/libnvidia-ptxjitcompiler.so.1": "libnvidia-ptxjitcompiler.so." + ver,
			"/usr/lib/i386-linux-gnu/libnvidia-ptxjitcompiler.so":   "libnvidia-ptxjitcompiler.so.1",
			"/usr/lib/i386-linux-gnu/libnvidia-nvvm.so.4":           "libnvidia-nvvm.so." + ver,
			"/usr/lib/i386-linux-gnu/libnvidia-nvvm.so":             "libnvidia-nvvm.so.4",
			"/usr/lib/i386-linux-gnu/libnvidia-tileiras.so.1":       "libnvidia-tileiras.so." + ver,
			"/usr/lib/i386-linux-gnu/libnvidia-ml.so.1":             "libnvidia-ml.so." + ver,
			"/usr/lib/i386-linux-gnu/libnvidia-ml.so":               "libnvidia-ml.so.1",
			"/usr/lib/i386-linux-gnu/libGLX_nvidia.so.0":            "libGLX_nvidia.so." + ver,
			"/usr/lib/i386-linux-gnu/libGLX_indirect.so.0":          "libGLX_nvidia.so.0",
			"/usr/lib/i386-linux-gnu/libEGL_nvidia.so.0":            "libEGL_nvidia.so." + ver,
			"/usr/lib/i386-linux-gnu/libGLESv2_nvidia.so.2":         "libGLESv2_nvidia.so." + ver,
			"/usr/lib/i386-linux-gnu/libGLESv1_CM_nvidia.so.1":      "libGLESv1_CM_nvidia.so." + ver,
			"/usr/lib/i386-linux-gnu/libnvidia-allocator.so.1":      "libnvidia-allocator.so." + ver,
			"/usr/lib/i386-linux-gnu/libnvidia-allocator.so":        "libnvidia-allocator.so.1",
			"/usr/lib/i386-linux-gnu/gbm/nvidia-drm_gbm.so":         "../libnvidia-allocator.so." + ver,
			"/usr/lib/i386-linux-gnu/vdpau/libvdpau_nvidia.so.1":    "libvdpau_nvidia.so." + ver,
			"/usr/lib/i386-linux-gnu/libvdpau_nvidia.so":            "vdpau/libvdpau_nvidia.so." + ver,
		}
		for linkPath, wantTarget := range wantLinks {
			got, err := h.Readlink(linkPath)
			if err != nil || got != wantTarget {
				t.Fatalf("symlink %s = %q (err=%v), want %q", linkPath, got, err, wantTarget)
			}
		}

		// Protected host 64-bit NVML & distro GLVND/OpenCL files MUST remain untouched.
		for p, want := range map[string]string{
			"/usr/lib/x86_64-linux-gnu/libnvidia-ml.so." + ver: "host-64-nvml-untouched",
			"/usr/lib/i386-linux-gnu/libGL.so.1.7.0":           "distro-32-glvnd-untouched",
			"/usr/lib/x86_64-linux-gnu/libGL.so.1.7.0":         "distro-64-glvnd-untouched",
			"/usr/lib/i386-linux-gnu/libOpenCL.so.1.0.0":       "distro-32-ocl-untouched",
			"/usr/lib/x86_64-linux-gnu/libOpenCL.so.1.0.0":     "distro-64-ocl-untouched",
		} {
			got, err := h.ReadFile(p)
			if err != nil || string(got) != want {
				t.Fatalf("protected file %s = %q (err=%v), want %q", p, string(got), err, want)
			}
		}

		// RestoreHostLibs must remove every newly created file/symlink/wine dir
		// and restore every backed-up pre-existing file/symlink byte-for-byte!
		var restoreRes NVLibsResult
		if err := RestoreHostLibs(ctx, h, &restoreRes); err != nil {
			t.Fatalf("RestoreHostLibs failed: %v", err)
		}
		if len(restoreRes.Warnings) != 0 {
			t.Fatalf("unexpected restore warnings: %v", restoreRes.Warnings)
		}
		if ldconfigCalls != 2 {
			t.Fatalf("expected ldconfig called again on restore, got %d total", ldconfigCalls)
		}

		// Pre-existing files & symlink restored byte-for-byte.
		for p, want := range preExisting {
			if want == "" {
				continue
			}
			got, err := h.ReadFile(p)
			if err != nil || string(got) != want {
				t.Fatalf("restored %s = %q (err=%v), want %q", p, string(got), err, want)
			}
		}
		if got, err := h.Readlink("/usr/lib/i386-linux-gnu/libGLX_nvidia.so.0"); err != nil || got != "libGLX_nvidia.so.old" {
			t.Fatalf("restored 32-bit symlink = %q (err=%v), want libGLX_nvidia.so.old", got, err)
		}

		// Newly created files, symlinks, and created nvidia/wine + nvidia dirs are gone.
		for _, gone := range []string{
			"/usr/lib/x86_64-linux-gnu/nvidia/wine/_nvngx.dll",
			"/usr/lib/x86_64-linux-gnu/nvidia/wine/nvngx.dll",
			"/usr/lib/x86_64-linux-gnu/nvidia/wine/nvngx_dlssg.dll",
			"/usr/lib/x86_64-linux-gnu/nvidia/wine/nvngx_update.exe",
			"/usr/lib/x86_64-linux-gnu/nvidia/wine/nvngx_dlssd.dll",
			"/usr/lib/x86_64-linux-gnu/nvidia/wine",
			"/usr/lib/x86_64-linux-gnu/nvidia",
			"/usr/share/nvidia/nvidia-application-profiles-" + ver + "-key-documentation",
			"/usr/lib/x86_64-linux-gnu/libnvidia-tileiras.so.1",
			"/usr/lib/x86_64-linux-gnu/libnvidia-ngx.so.1",
			"/usr/lib/i386-linux-gnu/libnvidia-tileiras.so." + ver,
			"/usr/lib/i386-linux-gnu/libnvidia-tileiras.so.1",
			"/usr/lib/i386-linux-gnu/libcuda.so.1",
			"/usr/lib/i386-linux-gnu/libcuda.so",
			"/usr/lib/i386-linux-gnu/libEGL_nvidia.so." + ver,
			"/usr/lib/i386-linux-gnu/libEGL_nvidia.so.0",
			"/usr/lib/i386-linux-gnu/gbm/nvidia-drm_gbm.so",
			"/usr/lib/i386-linux-gnu/vdpau/libvdpau_nvidia.so." + ver,
			"/usr/lib/i386-linux-gnu/vdpau/libvdpau_nvidia.so.1",
			nvlibsManifestPath,
		} {
			if _, err := h.Lstat(gone); err == nil {
				t.Fatalf("expected %s removed on RestoreHostLibs", gone)
			}
		}
	})

	t.Run("preexisting_wine_dir_and_dll_preserved_on_restore", func(t *testing.T) {
		h := sys.NewFakeHost()
		h.MkdirAll("/usr/lib", 0o755)
		h.AddFile("/usr/lib/nvidia/wine/_nvngx.dll", "distro-existing-wine-nvngx")

		ext := "/tmp/extracted-wine-pre"
		h.AddFile(ext+"/_nvngx.dll", "new-wine-nvngx")
		h.AddFile(ext+"/nvngx.dll", "new-nvngx")

		if _, err := SyncHostLibs(ctx, h, NVLibsOptions{
			HostDesktop:   true,
			ExtractedDir:  ext,
			DriverVersion: ver,
		}); err != nil {
			t.Fatalf("SyncHostLibs: %v", err)
		}
		if got, err := h.ReadFile("/usr/lib/nvidia/wine/_nvngx.dll"); err != nil || string(got) != "new-wine-nvngx" {
			t.Fatalf("wine _nvngx.dll = %q (err=%v)", string(got), err)
		}

		var res NVLibsResult
		if err := RestoreHostLibs(ctx, h, &res); err != nil {
			t.Fatalf("RestoreHostLibs: %v", err)
		}
		if got, err := h.ReadFile("/usr/lib/nvidia/wine/_nvngx.dll"); err != nil || string(got) != "distro-existing-wine-nvngx" {
			t.Fatalf("pre-existing wine _nvngx.dll not restored: %q (err=%v)", string(got), err)
		}
		if _, err := h.Lstat("/usr/lib/nvidia/wine/nvngx.dll"); err == nil {
			t.Fatalf("newly installed nvngx.dll should have been removed")
		}
		if fi, err := h.Stat("/usr/lib/nvidia/wine"); err != nil || !fi.IsDir() {
			t.Fatalf("pre-existing /usr/lib/nvidia/wine dir must remain intact: err=%v", err)
		}
	})

	t.Run("headless_proxmox_skips_32bit_cleanly", func(t *testing.T) {
		h := sys.NewFakeHost()
		h.MkdirAll("/usr/lib/x86_64-linux-gnu", 0o755)
		ext := "/tmp/extracted-headless"
		h.AddFile(ext+"/libcuda.so."+ver, "cuda-64")
		h.AddFile(ext+"/libGLX_nvidia.so."+ver, "glx-64")
		h.AddFile(ext+"/32/libcuda.so."+ver, "cuda-32")
		h.AddFile(ext+"/32/libGLX_nvidia.so."+ver, "glx-32")

		res, err := SyncHostLibs(ctx, h, NVLibsOptions{
			HostCUDA:      true,
			HostDesktop:   true,
			ExtractedDir:  ext,
			DriverVersion: ver,
		})
		if err != nil {
			t.Fatalf("SyncHostLibs headless: %v", err)
		}
		if len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], "32-bit multilib not detected") {
			t.Fatalf("expected U-05 32-bit multilib warning, got %v", res.Warnings)
		}
		for _, p := range res.Installed {
			if strings.Contains(p, "i386") || strings.Contains(p, "lib32") {
				t.Fatalf("headless host should install zero 32-bit files, got %s", p)
			}
		}
	})

	t.Run("desktop_only_installs_rtcore_and_tileiras_and_app_profiles", func(t *testing.T) {
		h := sys.NewFakeHost()
		h.MkdirAll("/usr/lib", 0o755)
		h.AddFile("/usr/lib32/libc.so.6", "arch-glibc-32")
		ext := "/tmp/extracted-desktop-only"
		h.AddFile(ext+"/libnvidia-rtcore.so."+ver, "rtcore-64")
		h.AddFile(ext+"/libnvidia-tileiras.so."+ver, "tileiras-64")
		h.AddFile(ext+"/libnvidia-ngx.so."+ver, "ngx-64")
		h.AddFile(ext+"/libnvidia-ngx-builtin-dlssd.so.310.9.0", "dlssd-64")
		h.AddFile(ext+"/nvidia-application-profiles-"+ver+"-rc", "profiles-rc")
		h.AddFile(ext+"/32/libnvidia-tileiras.so."+ver, "tileiras-32")
		h.AddFile(ext+"/32/libcuda.so."+ver, "cuda-32-should-not-install")

		res, err := SyncHostLibs(ctx, h, NVLibsOptions{
			HostCUDA:      false,
			HostDesktop:   true,
			ExtractedDir:  ext,
			DriverVersion: ver,
		})
		if err != nil {
			t.Fatalf("SyncHostLibs desktop-only: %v", err)
		}
		if len(res.Warnings) != 0 {
			t.Fatalf("unexpected warnings: %v", res.Warnings)
		}
		for _, want := range []string{
			"/usr/lib/libnvidia-rtcore.so." + ver,
			"/usr/lib/libnvidia-tileiras.so." + ver,
			"/usr/lib/libnvidia-tileiras.so.1",
			"/usr/lib/libnvidia-ngx.so." + ver,
			"/usr/lib/libnvidia-ngx.so.1",
			"/usr/lib/libnvidia-ngx-builtin-dlssd.so.310.9.0",
			"/usr/lib32/libnvidia-tileiras.so." + ver,
			"/usr/lib32/libnvidia-tileiras.so.1",
			"/usr/share/nvidia/nvidia-application-profiles-" + ver + "-rc",
		} {
			if _, err := h.Lstat(want); err != nil {
				t.Fatalf("expected desktop-only %s installed: %v", want, err)
			}
		}
		if _, err := h.Lstat("/usr/lib32/libcuda.so." + ver); err == nil {
			t.Fatalf("desktop-only mode must not install CUDA-only 32-bit libcuda.so")
		}
	})
}

func TestNVLibs_RealCompanionTreeCrossCheck_580And620(t *testing.T) {
	corpusDir := strings.TrimSpace(os.Getenv("GEFORCE_SRIOV_TEST_CORPUS_DIR"))
	if corpusDir == "" {
		t.Skip("set GEFORCE_SRIOV_TEST_CORPUS_DIR to run cross-check against local extracted companion driver trees")
	}
	ctx := context.Background()
	cases := []struct {
		ver         string
		treeDir     string
		expect620   bool
		want64      []string
		want32      []string
		wantWine    []string
		wantProfile []string
	}{
		{
			ver:       "580.159.03",
			treeDir:   filepath.Join(corpusDir, "trees", "NVIDIA-Linux-x86_64-580.159.03-grid"),
			expect620: false,
			want64: []string{
				"libcuda.so.580.159.03", "libcuda.so.1", "libcuda.so",
				"libGLX_nvidia.so.580.159.03", "libGLX_nvidia.so.0",
				"libEGL_nvidia.so.580.159.03", "libEGL_nvidia.so.0",
				"libnvidia-glcore.so.580.159.03", "libnvidia-glvkspirv.so.580.159.03",
				"libnvidia-gpucomp.so.580.159.03", "libnvidia-rtcore.so.580.159.03",
				"libnvidia-ngx.so.580.159.03", "libnvidia-ngx.so.1",
				"libnvidia-present.so.580.159.03", "libnvidia-allocator.so.580.159.03",
			},
			want32: []string{
				"libcuda.so.580.159.03", "libcuda.so.1",
				"libGLX_nvidia.so.580.159.03", "libGLX_nvidia.so.0",
				"libEGL_nvidia.so.580.159.03", "libEGL_nvidia.so.0",
				"libGLESv2_nvidia.so.580.159.03", "libGLESv2_nvidia.so.2",
				"libnvidia-glcore.so.580.159.03", "libnvidia-glvkspirv.so.580.159.03",
				"libnvidia-gpucomp.so.580.159.03", "libnvidia-tls.so.580.159.03",
				"libnvidia-allocator.so.580.159.03", "gbm/nvidia-drm_gbm.so",
				"vdpau/libvdpau_nvidia.so.580.159.03", "vdpau/libvdpau_nvidia.so.1",
			},
			wantWine: []string{"_nvngx.dll", "nvngx.dll", "nvngx_dlssg.dll"},
			wantProfile: []string{
				"nvidia-application-profiles-580.159.03-rc",
				"nvidia-application-profiles-580.159.03-key-documentation",
			},
		},
		{
			ver:       "620.73.04",
			treeDir:   filepath.Join(corpusDir, "trees", "NVIDIA-Linux-x86_64-620.73.04-grid"),
			expect620: true,
			want64: []string{
				"libcuda.so.620.73.04", "libcuda.so.1", "libcuda.so",
				"libnvidia-tileiras.so.620.73.04", "libnvidia-tileiras.so.1",
				"libnvidia-ngx.so.620.73.04", "libnvidia-ngx.so.1",
				"libnvidia-ngx-builtin-dlssd.so.310.9.0",
				"libnvidia-rtcore.so.620.73.04",
				"libnvidia-egl-wayland2.so.1.0.2",
				"libGLX_nvidia.so.620.73.04", "libGLX_nvidia.so.0",
				"libEGL_nvidia.so.620.73.04", "libEGL_nvidia.so.0",
				"libnvidia-glcore.so.620.73.04", "libnvidia-glvkspirv.so.620.73.04",
				"libnvidia-gpucomp.so.620.73.04", "libnvidia-present.so.620.73.04",
			},
			want32: []string{
				"libcuda.so.620.73.04", "libcuda.so.1",
				"libnvidia-tileiras.so.620.73.04", "libnvidia-tileiras.so.1",
				"libGLX_nvidia.so.620.73.04", "libGLX_nvidia.so.0",
				"libEGL_nvidia.so.620.73.04", "libEGL_nvidia.so.0",
				"libGLESv2_nvidia.so.620.73.04", "libGLESv2_nvidia.so.2",
				"libnvidia-glcore.so.620.73.04", "libnvidia-glvkspirv.so.620.73.04",
				"libnvidia-gpucomp.so.620.73.04", "libnvidia-tls.so.620.73.04",
				"libnvidia-egl-wayland2.so.1.0.2",
				"libnvidia-allocator.so.620.73.04", "gbm/nvidia-drm_gbm.so",
				"vdpau/libvdpau_nvidia.so.620.73.04", "vdpau/libvdpau_nvidia.so.1",
			},
			wantWine: []string{"_nvngx.dll", "nvngx.dll", "nvngx_dlssg.dll", "nvngx_update.exe", "nvngx_dlssd.dll"},
			wantProfile: []string{
				"nvidia-application-profiles-620.73.04-rc",
				"nvidia-application-profiles-620.73.04-key-documentation",
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.ver, func(t *testing.T) {
			if fi, err := os.Stat(tc.treeDir); err != nil || !fi.IsDir() {
				t.Skipf("real companion tree %s not available in this environment", tc.treeDir)
			}

			// Verify real nvidia_icd.json uses architecture-independent library_path.
			realICD, err := os.ReadFile(filepath.Join(tc.treeDir, "nvidia_icd.json"))
			if err != nil {
				t.Fatalf("read real nvidia_icd.json: %v", err)
			}
			var icdDoc struct {
				ICD struct {
					LibraryPath string `json:"library_path"`
				} `json:"ICD"`
			}
			if err := json.Unmarshal(realICD, &icdDoc); err != nil || icdDoc.ICD.LibraryPath != "libGLX_nvidia.so.0" {
				t.Fatalf("real %s nvidia_icd.json library_path = %q (err=%v), want libGLX_nvidia.so.0", tc.ver, icdDoc.ICD.LibraryPath, err)
			}

			// Mirror the real extracted directory layout (top-level, 32/, ngx-builtins/)
			// with lightweight stubs into an in-memory FakeHost.
			h := sys.NewFakeHost()
			h.MkdirAll("/usr/lib", 0o755)
			h.AddFile("/usr/lib32/libc.so.6", "arch-glibc-32")

			ext := "/fake-extract-" + tc.ver
			mirrorDir := func(rel string) {
				realDir := filepath.Join(tc.treeDir, rel)
				entries, err := os.ReadDir(realDir)
				if err != nil {
					return
				}
				for _, de := range entries {
					if de.IsDir() {
						continue
					}
					dst := filepath.Join(ext, rel, de.Name())
					// Copy real text configs for nvidia-drm-outputclass.conf and nvidia_icd.json.
					if rel == "" && (de.Name() == xorgConfName || de.Name() == "nvidia_icd.json") {
						raw, err := os.ReadFile(filepath.Join(realDir, de.Name()))
						if err != nil {
							t.Fatalf("read %s: %v", de.Name(), err)
						}
						h.AddFileBytes(dst, raw, 0o644)
						continue
					}
					h.AddFile(dst, "stub:"+filepath.Join(rel, de.Name()))
				}
			}
			mirrorDir("")
			mirrorDir("32")
			mirrorDir("ngx-builtins")

			res, err := SyncHostLibs(ctx, h, NVLibsOptions{
				HostCUDA:      true,
				HostDesktop:   true,
				ExtractedDir:  ext,
				DriverVersion: tc.ver,
			})
			if err != nil {
				t.Fatalf("SyncHostLibs(%s) failed: %v", tc.ver, err)
			}
			if len(res.Warnings) != 0 {
				t.Fatalf("SyncHostLibs(%s) warnings: %v", tc.ver, res.Warnings)
			}

			for _, rel := range tc.want64 {
				p := filepath.Join("/usr/lib", rel)
				if _, err := h.Lstat(p); err != nil {
					t.Fatalf("%s missing 64-bit %s: %v", tc.ver, p, err)
				}
			}
			for _, rel := range tc.want32 {
				p := filepath.Join("/usr/lib32", rel)
				if _, err := h.Lstat(p); err != nil {
					t.Fatalf("%s missing 32-bit %s: %v", tc.ver, p, err)
				}
			}
			for _, f := range tc.wantWine {
				p := filepath.Join("/usr/lib/nvidia/wine", f)
				if _, err := h.Lstat(p); err != nil {
					t.Fatalf("%s missing Wine NGX %s: %v", tc.ver, p, err)
				}
			}
			for _, f := range tc.wantProfile {
				p := filepath.Join("/usr/share/nvidia", f)
				if _, err := h.Lstat(p); err != nil {
					t.Fatalf("%s missing application profile %s: %v", tc.ver, p, err)
				}
			}

			// Distro GLVND wrappers and protected 64-bit host NVML MUST NEVER be installed.
			// 32-bit libnvidia-ml.so* (U-04) and fallback libOpenCL.so* when absent (U-11) ARE allowed.
			for _, p := range res.Installed {
				base := filepath.Base(p)
				for _, forbidden := range []string{
					"libGL.so",
					"libGLX.so",
					"libEGL.so",
					"libOpenGL.so",
					"libGLdispatch.so",
					"libGLESv1_CM.so",
					"libGLESv2.so",
					"libFlxCore64.so",
					"nvidia-smi",
					"nvidia-vgpud",
				} {
					if base == forbidden || strings.HasPrefix(base, forbidden+".") {
						t.Fatalf("%s installed forbidden host/distro file %s", tc.ver, p)
					}
				}
				if (base == "libnvidia-ml.so" || strings.HasPrefix(base, "libnvidia-ml.so.")) && filepath.Dir(p) == "/usr/lib" {
					t.Fatalf("%s installed forbidden 64-bit host NVML %s", tc.ver, p)
				}
			}

			// Full RestoreHostLibs must remove every single installed file/symlink/dir with zero orphans.
			var restoreRes NVLibsResult
			if err := RestoreHostLibs(ctx, h, &restoreRes); err != nil {
				t.Fatalf("RestoreHostLibs(%s): %v", tc.ver, err)
			}
			if len(restoreRes.Warnings) != 0 {
				t.Fatalf("RestoreHostLibs(%s) warnings: %v", tc.ver, restoreRes.Warnings)
			}
			for _, p := range res.Installed {
				if _, err := h.Lstat(p); err == nil {
					t.Fatalf("%s RestoreHostLibs left orphan %s", tc.ver, p)
				}
			}
			for _, dir := range []string{"/usr/lib/nvidia/wine", "/usr/lib/nvidia", nvlibsManifestPath} {
				if _, err := h.Lstat(dir); err == nil {
					t.Fatalf("%s RestoreHostLibs left orphan %s", tc.ver, dir)
				}
			}
		})
	}
}

func TestNVLibs_DriverDowngrade_620To580_RemovesStaleFilesAndUpdatesSONAMEs(t *testing.T) {
	ctx := context.Background()
	const (
		oldVer = "620.73.04"
		newVer = "580.196.11"
		lib64  = "/usr/lib/x86_64-linux-gnu"
		lib32  = "/usr/lib/i386-linux-gnu"
	)

	h := sys.NewFakeHost()
	h.MkdirAll(lib64, 0o755)
	h.AddFile(lib32+"/libc.so.6", "distro-glibc-32")
	// Pre-existing distro files: one shared across versions (nvidia_icd.json),
	// one present only in 620 (libnvidia-tileiras.so.620.73.04).
	h.AddFile("/etc/vulkan/icd.d/nvidia_icd.json", "distro-original-icd")

	// All 10 CUDA SONAME libraries affected by ldconfig highest-version selection.
	sonameLibs := []struct {
		prefix string
		soname string
	}{
		{"libcuda", "libcuda.so.1"},
		{"libnvcuvid", "libnvcuvid.so.1"},
		{"libnvidia-encode", "libnvidia-encode.so.1"},
		{"libnvidia-opencl", "libnvidia-opencl.so.1"},
		{"libnvidia-nvvm", "libnvidia-nvvm.so.4"},
		{"libnvidia-ptxjitcompiler", "libnvidia-ptxjitcompiler.so.1"},
		{"libnvidia-opticalflow", "libnvidia-opticalflow.so.1"},
		{"libnvidia-sandboxutils", "libnvidia-sandboxutils.so.1"},
		{"libnvoptix", "libnvoptix.so.1"},
		{"libcudadebugger", "libcudadebugger.so.1"},
	}

	// Simulate real ldconfig behavior: for every SONAME, point it at the
	// highest-versioned regular lib*.so.<ver> still present in lib64.
	// If any 620.73.04 file survives a downgrade, ldconfig will point the
	// SONAME back to 620.73.04 and immediately fail this test!
	var ldconfigCalls int
	h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
		if name == "ldconfig" && len(args) == 0 {
			ldconfigCalls++
			entries, _ := h.ReadDir(lib64)
			for _, sl := range sonameLibs {
				var versions []string
				pfx := sl.prefix + ".so."
				for _, de := range entries {
					n := de.Name()
					if !strings.HasPrefix(n, pfx) || n == sl.soname {
						continue
					}
					if fi, err := h.Lstat(filepath.Join(lib64, n)); err == nil && fi.Mode().IsRegular() {
						versions = append(versions, n)
					}
				}
				if len(versions) > 0 {
					highest := versions[0]
					for _, cand := range versions[1:] {
						if cand > highest {
							highest = cand
						}
					}
					h.AddSymlink(filepath.Join(lib64, sl.soname), highest)
				}
			}
		}
		return sys.ExecResult{}, nil
	}

	libCUDA620 := buildSyntheticLibCUDA(t, 1)
	libCUDA580 := buildSyntheticLibCUDA(t, 1)
	// Make 580 libcuda bytes distinct (different displacement byte inside predicate) so SHA-256 differs.
	site580, err := LocateLibCUDACrossP2P(libCUDA580)
	if err != nil {
		t.Fatalf("locate synthetic 580 libcuda: %v", err)
	}
	libCUDA580[site580.FileOffset+1] = 0x54

	// Stage extracted 620.73.04 companion tree.
	ext620 := "/tmp/ext-" + oldVer
	for _, sl := range sonameLibs {
		if sl.prefix == "libcuda" {
			h.AddFileBytes(ext620+"/libcuda.so."+oldVer, libCUDA620, 0o755)
			h.AddFile(ext620+"/32/libcuda.so."+oldVer, "cuda-32-"+oldVer)
		} else {
			h.AddFile(ext620+"/"+sl.prefix+".so."+oldVer, sl.prefix+"-"+oldVer)
		}
	}
	h.AddFile(ext620+"/libnvidia-tileiras.so."+oldVer, "tileiras-64-"+oldVer)
	h.AddFile(ext620+"/32/libnvidia-tileiras.so."+oldVer, "tileiras-32-"+oldVer)
	h.AddFile(ext620+"/libnvidia-ngx-builtin-dlssd.so.310.9.0", "dlssd-"+oldVer)
	h.AddFile(ext620+"/libglxserver_nvidia.so."+oldVer, "glxserver-"+oldVer)
	h.AddFile(ext620+"/nvidia-application-profiles-"+oldVer+"-rc", "profiles-rc-"+oldVer)
	h.AddFile(ext620+"/nvidia-application-profiles-"+oldVer+"-key-documentation", "profiles-doc-"+oldVer)
	h.AddFile(ext620+"/_nvngx.dll", "wine-underscore-"+oldVer)
	h.AddFile(ext620+"/nvngx_update.exe", "wine-update-"+oldVer)
	h.AddFile(ext620+"/ngx-builtins/nvngx_dlssd.dll", "wine-dlssd-"+oldVer)
	h.AddFile(ext620+"/nvidia_icd.json", "icd-"+oldVer)

	res620, err := SyncHostLibs(ctx, h, NVLibsOptions{
		HostCUDA:      true,
		HostDesktop:   true,
		ExtractedDir:  ext620,
		DriverVersion: oldVer,
	})
	if err != nil || len(res620.Warnings) != 0 {
		t.Fatalf("SyncHostLibs(%s) err=%v warnings=%v", oldVer, err, res620.Warnings)
	}

	// Patch 620.73.04 libcuda for cross-gen P2P (simulating prior --p2p cross state).
	p620, err := PatchLibCUDAForCrossP2P(h, filepath.Join(lib64, "libcuda.so."+oldVer), "")
	if err != nil || !p620.Changed {
		t.Fatalf("PatchLibCUDAForCrossP2P(%s) res=%+v err=%v", oldVer, p620, err)
	}

	// Stage extracted 580.196.11 companion tree (no tileiras, no dlssd, no nvngx_update.exe).
	ext580 := "/tmp/ext-" + newVer
	for _, sl := range sonameLibs {
		if sl.prefix == "libcuda" {
			h.AddFileBytes(ext580+"/libcuda.so."+newVer, libCUDA580, 0o755)
			h.AddFile(ext580+"/32/libcuda.so."+newVer, "cuda-32-"+newVer)
		} else {
			h.AddFile(ext580+"/"+sl.prefix+".so."+newVer, sl.prefix+"-"+newVer)
		}
	}
	h.AddFile(ext580+"/libglxserver_nvidia.so."+newVer, "glxserver-"+newVer)
	h.AddFile(ext580+"/nvidia-application-profiles-"+newVer+"-rc", "profiles-rc-"+newVer)
	h.AddFile(ext580+"/nvidia-application-profiles-"+newVer+"-key-documentation", "profiles-doc-"+newVer)
	h.AddFile(ext580+"/_nvngx.dll", "wine-underscore-"+newVer)
	h.AddFile(ext580+"/nvidia_icd.json", "icd-"+newVer)

	res580, err := SyncHostLibs(ctx, h, NVLibsOptions{
		HostCUDA:      true,
		HostDesktop:   true,
		ExtractedDir:  ext580,
		DriverVersion: newVer,
	})
	if err != nil {
		t.Fatalf("SyncHostLibs(%s) failed: %v", newVer, err)
	}
	if len(res580.Warnings) != 0 {
		t.Fatalf("SyncHostLibs(%s) unexpected warnings: %v", newVer, res580.Warnings)
	}
	if ldconfigCalls != 2 {
		t.Fatalf("expected ldconfig called twice (620 then 580), got %d", ldconfigCalls)
	}

	// 1. Every stale 620.73.04 file and 620-only symlink/Wine binary must be gone from disk!
	stalePaths := []string{
		filepath.Join(lib64, "libcuda.so."+oldVer),
		filepath.Join(lib32, "libcuda.so."+oldVer),
		filepath.Join(lib64, "libnvidia-tileiras.so."+oldVer),
		filepath.Join(lib64, "libnvidia-tileiras.so.1"),
		filepath.Join(lib32, "libnvidia-tileiras.so."+oldVer),
		filepath.Join(lib32, "libnvidia-tileiras.so.1"),
		filepath.Join(lib64, "libnvidia-ngx-builtin-dlssd.so.310.9.0"),
		"/usr/lib/xorg/modules/extensions/libglxserver_nvidia.so." + oldVer,
		"/usr/share/nvidia/nvidia-application-profiles-" + oldVer + "-rc",
		"/usr/share/nvidia/nvidia-application-profiles-" + oldVer + "-key-documentation",
		filepath.Join(lib64, "nvidia", "wine", "nvngx_update.exe"),
		filepath.Join(lib64, "nvidia", "wine", "nvngx_dlssd.dll"),
	}
	for _, sl := range sonameLibs {
		stalePaths = append(stalePaths, filepath.Join(lib64, sl.prefix+".so."+oldVer))
	}
	for _, p := range stalePaths {
		if _, err := h.Lstat(p); err == nil {
			t.Fatalf("stale 620.73.04 artifact %s still present after downgrade to %s", p, newVer)
		}
	}

	// 2. Stale 620.73.04 libcuda cross-P2P backup must be cleared cleanly.
	if HasActiveLibCUDACrossP2PBackup(h, "") {
		t.Fatalf("stale 620.73.04 libcuda cross-P2P backup was not cleared during downgrade")
	}

	// 3. nvlibs-manifest must contain ZERO references to 620.73.04 or 620-only files.
	manifestRaw, err := h.ReadFile(nvlibsManifestPath)
	if err != nil {
		t.Fatalf("read nvlibs-manifest: %v", err)
	}
	for _, forbidden := range []string{oldVer, "tileiras", "dlssd", "nvngx_update"} {
		if strings.Contains(string(manifestRaw), forbidden) {
			t.Fatalf("nvlibs-manifest still contains stale %q entry:\n%s", forbidden, string(manifestRaw))
		}
	}

	// 4. All 10 SONAME symlinks must resolve to 580.196.11 even after simulated ldconfig!
	for _, sl := range sonameLibs {
		link := filepath.Join(lib64, sl.soname)
		want := sl.prefix + ".so." + newVer
		got, err := h.Readlink(link)
		if err != nil || got != want {
			t.Fatalf("SONAME %s -> %q (err=%v), want %q", link, got, err, want)
		}
	}

	// 5. FindHostLibCUDA and PatchLibCUDAForCrossP2P now target and patch libcuda.so.580.196.11!
	foundCUDA, err := FindHostLibCUDAForVersion(ctx, h, newVer)
	wantCUDA := filepath.Join(lib64, "libcuda.so."+newVer)
	if err != nil || foundCUDA != wantCUDA {
		t.Fatalf("FindHostLibCUDAForVersion(%s) = (%q, %v), want %q", newVer, foundCUDA, err, wantCUDA)
	}
	p580, err := PatchLibCUDAForCrossP2P(h, foundCUDA, "")
	if err != nil || !p580.Changed || p580.TargetPath != wantCUDA {
		t.Fatalf("PatchLibCUDAForCrossP2P(%s) = (%+v, %v), want Changed=true target=%q", newVer, p580, err, wantCUDA)
	}
	patched580, _ := h.ReadFile(wantCUDA)
	if patched580[p580.FileOffset] != 0xeb {
		t.Fatalf("libcuda.so.%s byte at 0x%x = 0x%02x, want 0xeb", newVer, p580.FileOffset, patched580[p580.FileOffset])
	}

	// 6. Full RestoreHostLibs still restores original pre-620 distro nvidia_icd.json and removes 580 cleanly.
	var restoreRes NVLibsResult
	if err := RestoreHostLibs(ctx, h, &restoreRes); err != nil || len(restoreRes.Warnings) != 0 {
		t.Fatalf("RestoreHostLibs after downgrade err=%v warnings=%v", err, restoreRes.Warnings)
	}
	if got, err := h.ReadFile("/etc/vulkan/icd.d/nvidia_icd.json"); err != nil || string(got) != "distro-original-icd" {
		t.Fatalf("original distro nvidia_icd.json not preserved across downgrade+restore: got %q (err=%v)", string(got), err)
	}
	if HasActiveLibCUDACrossP2PBackup(h, "") {
		t.Fatalf("580 libcuda cross-P2P backup should be cleared after RestoreHostLibs")
	}
}

func TestNVLibs_CF15_VersionAlignedHostAndGuestSymlinks(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name     string
		hostVer  string
		guestVer string
	}{
		{"r620_split", "620.70.04", "620.73.04"},
		{"r580_split", "580.159.01", "580.159.03"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			const (
				lib64 = "/usr/lib/x86_64-linux-gnu"
				lib32 = "/usr/lib/i386-linux-gnu"
			)
			h := sys.NewFakeHost()
			h.MkdirAll(lib64, 0o755)
			h.AddFile(lib32+"/libc.so.6", "glibc-32")
			// Host vGPU package owns 64-bit libnvidia-ml.so.<hostVer>.
			h.AddFile(lib64+"/libnvidia-ml.so."+tc.hostVer, "host-64-nvml-"+tc.hostVer)
			h.AddSymlink(lib64+"/libnvidia-ml.so.1", "libnvidia-ml.so."+tc.hostVer)

			ext := "/tmp/ext-" + tc.guestVer
			guestLibs := []string{
				"libcuda",
				"libnvidia-ptxjitcompiler",
				"libnvidia-nvvm",
				"libnvidia-cfg",
				"libnvidia-glsi",
				"libnvidia-tls",
				"libnvidia-glcore",
				"libnvidia-eglcore",
				"libnvidia-gpucomp",
				"libnvidia-glvkspirv",
				"libnvidia-rtcore",
				"libnvidia-present",
				"libnvidia-pkcs11",
				"libnvidia-pkcs11-openssl3",
				"libnvidia-gtk3",
				"libnvidia-wayland-client",
				"libnvidia-vksc-core",
				"libGLX_nvidia",
				"libEGL_nvidia",
				"libnvidia-allocator",
				"libvdpau_nvidia",
			}
			for _, pfx := range guestLibs {
				h.AddFile(ext+"/"+pfx+".so."+tc.guestVer, pfx+"-64-"+tc.guestVer)
			}
			// Host-owned 64-bit NVML inside guest archive must NEVER overwrite host copy.
			h.AddFile(ext+"/libnvidia-ml.so."+tc.guestVer, "guest-64-nvml-forbidden")
			// Xorg versioned extension.
			h.AddFile(ext+"/libglxserver_nvidia.so."+tc.guestVer, "glxserver-"+tc.guestVer)
			// Non-driver-versioned libs MUST preserve their independent filenames.
			h.AddFile(ext+"/libnvidia-egl-wayland.so.1.1.20", "egl-wayland-64")
			h.AddFile(ext+"/libnvidia-ngx-builtin-dlssd.so.310.9.0", "dlssd-64")
			// 32-bit companion libs (including 32-bit libnvidia-ml.so).
			h.AddFile(ext+"/32/libcuda.so."+tc.guestVer, "cuda-32")
			h.AddFile(ext+"/32/libnvidia-ml.so."+tc.guestVer, "nvml-32")
			h.AddFile(ext+"/32/libGLX_nvidia.so."+tc.guestVer, "glx-32")
			h.AddFile(ext+"/32/libvdpau_nvidia.so."+tc.guestVer, "vdpau-32")
			h.AddFile(ext+"/32/libnvidia-allocator.so."+tc.guestVer, "alloc-32")

			res, err := SyncHostLibs(ctx, h, NVLibsOptions{
				HostCUDA:      true,
				HostDesktop:   true,
				ExtractedDir:  ext,
				DriverVersion: tc.guestVer,
			})
			if err != nil || len(res.Warnings) != 0 {
				t.Fatalf("SyncHostLibs err=%v warnings=%v", err, res.Warnings)
			}

			// 1. Every versioned 64-bit lib is a real regular file named <lib>.so.<hostVer>
			//    with a manifest-tracked symlink <lib>.so.<guestVer> -> <lib>.so.<hostVer>.
			for _, pfx := range guestLibs {
				sub := lib64
				if pfx == "libvdpau_nvidia" {
					sub = filepath.Join(lib64, "vdpau")
				}
				realPath := filepath.Join(sub, pfx+".so."+tc.hostVer)
				lfi, err := h.Lstat(realPath)
				if err != nil || !lfi.Mode().IsRegular() {
					t.Fatalf("expected regular file %s (err=%v mode=%v)", realPath, err, lfi)
				}
				compatLink := filepath.Join(sub, pfx+".so."+tc.guestVer)
				gotTarget, err := h.Readlink(compatLink)
				if err != nil || gotTarget != pfx+".so."+tc.hostVer {
					t.Fatalf("compat symlink %s -> %q (err=%v), want %q", compatLink, gotTarget, err, pfx+".so."+tc.hostVer)
				}
			}

			// 2. SONAMEs, Xorg extension, GBM, GLX indirect, VDPAU, and 32-bit NVML all target <hostVer>.
			wantLinks := map[string]string{
				lib64 + "/libcuda.so.1":                                                  "libcuda.so." + tc.hostVer,
				lib64 + "/libcuda.so":                                                    "libcuda.so.1",
				lib64 + "/libnvidia-cfg.so.1":                                            "libnvidia-cfg.so." + tc.hostVer,
				lib64 + "/libGLX_nvidia.so.0":                                            "libGLX_nvidia.so." + tc.hostVer,
				lib64 + "/libGLX_indirect.so.0":                                          "libGLX_nvidia.so.0",
				lib64 + "/libvdpau_nvidia.so":                                            "vdpau/libvdpau_nvidia.so." + tc.hostVer,
				lib64 + "/vdpau/libvdpau_nvidia.so.1":                                    "libvdpau_nvidia.so." + tc.hostVer,
				lib64 + "/gbm/nvidia-drm_gbm.so":                                         "../libnvidia-allocator.so." + tc.hostVer,
				"/usr/lib/xorg/modules/extensions/libglxserver_nvidia.so":                "libglxserver_nvidia.so." + tc.hostVer,
				"/usr/lib/xorg/modules/extensions/libglxserver_nvidia.so." + tc.guestVer: "libglxserver_nvidia.so." + tc.hostVer,
				lib32 + "/libcuda.so.1":                                                  "libcuda.so." + tc.hostVer,
				lib32 + "/libcuda.so." + tc.guestVer:                                     "libcuda.so." + tc.hostVer,
				lib32 + "/libnvidia-ml.so.1":                                             "libnvidia-ml.so." + tc.hostVer,
				lib32 + "/libnvidia-ml.so":                                               "libnvidia-ml.so.1",
				lib32 + "/libnvidia-ml.so." + tc.guestVer:                                "libnvidia-ml.so." + tc.hostVer,
				lib32 + "/gbm/nvidia-drm_gbm.so":                                         "../libnvidia-allocator.so." + tc.hostVer,
				lib32 + "/libvdpau_nvidia.so":                                            "vdpau/libvdpau_nvidia.so." + tc.hostVer,
			}
			for lp, want := range wantLinks {
				got, err := h.Readlink(lp)
				if err != nil || got != want {
					t.Fatalf("symlink %s -> %q (err=%v), want %q", lp, got, err, want)
				}
			}

			// 3. Independent-version libraries keep their upstream filenames.
			for _, intact := range []string{
				lib64 + "/libnvidia-egl-wayland.so.1.1.20",
				lib64 + "/libnvidia-ngx-builtin-dlssd.so.310.9.0",
			} {
				if lfi, err := h.Lstat(intact); err != nil || !lfi.Mode().IsRegular() {
					t.Fatalf("expected independent-version file %s untouched (err=%v)", intact, err)
				}
			}

			// 4. 64-bit host libnvidia-ml.so.<hostVer> is untouched and 64-bit <guestVer> is never created.
			if body, err := h.ReadFile(lib64 + "/libnvidia-ml.so." + tc.hostVer); err != nil || string(body) != "host-64-nvml-"+tc.hostVer {
				t.Fatalf("host 64-bit NVML altered: %q err=%v", string(body), err)
			}
			if _, err := h.Lstat(lib64 + "/libnvidia-ml.so." + tc.guestVer); err == nil {
				t.Fatalf("64-bit libnvidia-ml.so.%s must never be created", tc.guestVer)
			}

			// 5. Manifest tracks BOTH regular <hostVer> file and <guestVer> symlink.
			mfRaw, err := h.ReadFile(nvlibsManifestPath)
			if err != nil {
				t.Fatalf("read nvlibs-manifest: %v", err)
			}
			mf := string(mfRaw)
			if !strings.Contains(mf, " "+lib64+"/libcuda.so."+tc.hostVer+"\n") ||
				!strings.Contains(mf, "l libcuda.so."+tc.hostVer+" "+lib64+"/libcuda.so."+tc.guestVer+"\n") {
				t.Fatalf("nvlibs-manifest missing hostVer file or guestVer symlink:\n%s", mf)
			}

			// 6. Full RestoreHostLibs removes all <hostVer> files and <guestVer> symlinks cleanly.
			var restoreRes NVLibsResult
			if err := RestoreHostLibs(ctx, h, &restoreRes); err != nil || len(restoreRes.Warnings) != 0 {
				t.Fatalf("RestoreHostLibs err=%v warnings=%v", err, restoreRes.Warnings)
			}
			for _, gone := range []string{
				lib64 + "/libcuda.so." + tc.hostVer,
				lib64 + "/libcuda.so." + tc.guestVer,
				lib64 + "/libnvidia-glcore.so." + tc.hostVer,
				lib64 + "/libnvidia-glcore.so." + tc.guestVer,
				lib32 + "/libnvidia-ml.so." + tc.hostVer,
				lib32 + "/libnvidia-ml.so." + tc.guestVer,
				nvlibsManifestPath,
			} {
				if _, err := h.Lstat(gone); err == nil {
					t.Fatalf("RestoreHostLibs left %s behind", gone)
				}
			}
			if body, err := h.ReadFile(lib64 + "/libnvidia-ml.so." + tc.hostVer); err != nil || string(body) != "host-64-nvml-"+tc.hostVer {
				t.Fatalf("RestoreHostLibs modified host 64-bit NVML: %q err=%v", string(body), err)
			}
		})
	}
}

func TestNVLibs_CF16_DesktopWithoutCUDA_HeadlessPersistenced_32BitNVML(t *testing.T) {
	ctx := context.Background()
	const ver = "620.73.04"

	t.Run("U03_headless_cuda_installs_libnvidia_cfg_for_persistenced", func(t *testing.T) {
		h := sys.NewFakeHost()
		h.MkdirAll("/usr/lib/x86_64-linux-gnu", 0o755)
		ext := "/tmp/ext-headless-cuda"
		h.AddFile(ext+"/libcuda.so."+ver, "cuda-64")
		h.AddFile(ext+"/libnvidia-cfg.so."+ver, "cfg-64")
		h.AddFile(ext+"/nvidia-persistenced", "persistenced-bin")

		res, err := SyncHostLibs(ctx, h, NVLibsOptions{
			HostCUDA:      true,
			HostDesktop:   false,
			ExtractedDir:  ext,
			DriverVersion: ver,
		})
		if err != nil || len(res.Warnings) != 0 {
			t.Fatalf("SyncHostLibs headless CUDA err=%v warnings=%v", err, res.Warnings)
		}
		if _, err := h.Stat("/usr/lib/x86_64-linux-gnu/libnvidia-cfg.so." + ver); err != nil {
			t.Fatalf("expected libnvidia-cfg installed for headless CUDA: %v", err)
		}
		if tgt, err := h.Readlink("/usr/lib/x86_64-linux-gnu/libnvidia-cfg.so.1"); err != nil || tgt != "libnvidia-cfg.so."+ver {
			t.Fatalf("libnvidia-cfg.so.1 -> %q (err=%v)", tgt, err)
		}

		// PruneDesktopHostLibs must retain libnvidia-cfg when CUDA stays enabled.
		var pruneRes NVLibsResult
		if err := PruneDesktopHostLibs(ctx, h, &pruneRes); err != nil {
			t.Fatalf("PruneDesktopHostLibs: %v", err)
		}
		if _, err := h.Stat("/usr/lib/x86_64-linux-gnu/libnvidia-cfg.so." + ver); err != nil {
			t.Fatalf("PruneDesktopHostLibs must keep libnvidia-cfg for nvidia-persistenced: %v", err)
		}
	})

	t.Run("U02_desktop_without_cuda_omits_present_and_filters_vulkan_layers", func(t *testing.T) {
		h := sys.NewFakeHost()
		h.MkdirAll("/usr/lib/x86_64-linux-gnu", 0o755)
		ext := "/tmp/ext-desktop-nocuda"
		h.AddFile(ext+"/libGLX_nvidia.so."+ver, "glx-64")
		h.AddFile(ext+"/libnvidia-present.so."+ver, "present-needs-libcuda")
		h.AddFile(ext+"/nvidia_icd.json", `{"ICD":{"library_path":"libGLX_nvidia.so.0"}}`)
		h.AddFile(ext+"/nvidia_layers.json", `{
    "file_format_version": "1.0.1",
    "layers": [
        {"name": "VK_LAYER_NV_optimus", "library_path": "libGLX_nvidia.so.0"},
        {"name": "VK_LAYER_NV_present", "library_path": "libnvidia-present.so.`+ver+`"}
    ]
}`)

		res, err := SyncHostLibs(ctx, h, NVLibsOptions{
			HostCUDA:      false,
			HostDesktop:   true,
			ExtractedDir:  ext,
			DriverVersion: ver,
		})
		if err != nil || len(res.Warnings) != 0 {
			t.Fatalf("SyncHostLibs desktop-only err=%v warnings=%v", err, res.Warnings)
		}
		if _, err := h.Lstat("/usr/lib/x86_64-linux-gnu/libnvidia-present.so." + ver); err == nil {
			t.Fatalf("libnvidia-present.so must be omitted when host CUDA is off")
		}
		layersRaw, err := h.ReadFile("/usr/share/vulkan/implicit_layer.d/nvidia_layers.json")
		if err != nil {
			t.Fatalf("expected filtered nvidia_layers.json keeping VK_LAYER_NV_optimus: %v", err)
		}
		if strings.Contains(string(layersRaw), "VK_LAYER_NV_present") || strings.Contains(string(layersRaw), "libnvidia-present") {
			t.Fatalf("VK_LAYER_NV_present must be stripped when host CUDA is off:\n%s", string(layersRaw))
		}
		if !strings.Contains(string(layersRaw), "VK_LAYER_NV_optimus") {
			t.Fatalf("VK_LAYER_NV_optimus should be preserved:\n%s", string(layersRaw))
		}

		// When nvidia_layers.json only contains VK_LAYER_NV_present, omit the file completely.
		h2 := sys.NewFakeHost()
		h2.MkdirAll("/usr/lib/x86_64-linux-gnu", 0o755)
		ext2 := "/tmp/ext-desktop-present-only"
		h2.AddFile(ext2+"/libnvidia-present.so."+ver, "present-needs-libcuda")
		h2.AddFile(ext2+"/nvidia_layers.json", `{"layer":{"name":"VK_LAYER_NV_present","library_path":"libnvidia-present.so.`+ver+`"}}`)
		if _, err := SyncHostLibs(ctx, h2, NVLibsOptions{
			HostCUDA:      false,
			HostDesktop:   true,
			ExtractedDir:  ext2,
			DriverVersion: ver,
		}); err != nil {
			t.Fatalf("SyncHostLibs present-only: %v", err)
		}
		if _, err := h2.Lstat("/usr/share/vulkan/implicit_layer.d/nvidia_layers.json"); err == nil {
			t.Fatalf("present-only nvidia_layers.json must be omitted when host CUDA is off")
		}

		// PruneCUDAHostLibs must also remove libnvidia-present.so*.
		h3 := sys.NewFakeHost()
		h3.MkdirAll("/usr/lib/x86_64-linux-gnu", 0o755)
		ext3 := "/tmp/ext-both-then-prune"
		h3.AddFile(ext3+"/libcuda.so."+ver, "cuda")
		h3.AddFile(ext3+"/libGLX_nvidia.so."+ver, "glx")
		h3.AddFile(ext3+"/libnvidia-present.so."+ver, "present")
		if _, err := SyncHostLibs(ctx, h3, NVLibsOptions{
			HostCUDA:      true,
			HostDesktop:   true,
			ExtractedDir:  ext3,
			DriverVersion: ver,
		}); err != nil {
			t.Fatalf("SyncHostLibs both: %v", err)
		}
		var pruneRes NVLibsResult
		if err := PruneCUDAHostLibs(ctx, h3, &pruneRes); err != nil {
			t.Fatalf("PruneCUDAHostLibs: %v", err)
		}
		if _, err := h3.Lstat("/usr/lib/x86_64-linux-gnu/libnvidia-present.so." + ver); err == nil {
			t.Fatalf("PruneCUDAHostLibs must remove libnvidia-present.so (DT_NEEDED: libcuda.so.1)")
		}
		if _, err := h3.Lstat("/usr/lib/x86_64-linux-gnu/libGLX_nvidia.so." + ver); err != nil {
			t.Fatalf("PruneCUDAHostLibs must keep desktop libGLX_nvidia: %v", err)
		}
	})
}

func TestNVLibs_CF17_VulkanShareDedup_EGL_GLXIndirect_VDPAU_DesktopUtils_OpenCLFallback(t *testing.T) {
	ctx := context.Background()
	const (
		ver   = "620.73.04"
		lib64 = "/usr/lib/x86_64-linux-gnu"
		lib32 = "/usr/lib/i386-linux-gnu"
	)

	h := sys.NewFakeHost()
	h.MkdirAll(lib64, 0o755)
	h.AddFile(lib32+"/libc.so.6", "glibc-32")

	// Simulate an earlier 0.6.x install that placed nvidia_icd.json in /etc/vulkan/icd.d/
	// plus a pre-existing duplicate /etc/vulkan/implicit_layer.d/nvidia_layers.json on disk.
	legacyICD := "/etc/vulkan/icd.d/nvidia_icd.json"
	legacyLayers := "/etc/vulkan/implicit_layer.d/nvidia_layers.json"
	h.AddFile(legacyICD, "old-063-icd")
	h.AddFile(nvlibsManifestPath, "f "+sha256Hex([]byte("old-063-icd"))+" "+legacyICD+"\n")
	h.AddFile(legacyLayers, "distro-legacy-layers")

	ext := "/tmp/ext-cf17"
	h.AddFile(ext+"/libcuda.so."+ver, "cuda-64")
	h.AddFile(ext+"/libGLX_nvidia.so."+ver, "glx-64")
	h.AddFile(ext+"/libvdpau_nvidia.so."+ver, "vdpau-64")
	h.AddFile(ext+"/libOpenCL.so.1.0.0", "ocl-64")
	h.AddFile(ext+"/nvidia_icd.json", `{"ICD":{"library_path":"libGLX_nvidia.so.0"}}`)
	h.AddFile(ext+"/nvidia_layers.json", `{"layers":[{"name":"VK_LAYER_NV_optimus"}]}`)
	h.AddFile(ext+"/nvidia-settings", "settings-bin")
	h.AddFile(ext+"/nvidia-xconfig", "xconfig-bin")
	h.AddFile(ext+"/nvidia-ngx-updater", "ngx-updater-bin")
	eglLibs := []struct {
		pfx  string
		file string
	}{
		{"libnvidia-egl-gbm", "libnvidia-egl-gbm.so.1.1.3"},
		{"libnvidia-egl-wayland", "libnvidia-egl-wayland.so.1.1.20"},
		{"libnvidia-egl-wayland2", "libnvidia-egl-wayland2.so.1.0.2"},
		{"libnvidia-egl-xcb", "libnvidia-egl-xcb.so.1.0.6"},
		{"libnvidia-egl-xlib", "libnvidia-egl-xlib.so.1.0.6"},
	}
	for _, e := range eglLibs {
		h.AddFile(ext+"/"+e.file, e.pfx+"-64")
		h.AddFile(ext+"/32/"+e.file, e.pfx+"-32")
	}
	h.AddFile(ext+"/32/libGLX_nvidia.so."+ver, "glx-32")
	h.AddFile(ext+"/32/libvdpau_nvidia.so."+ver, "vdpau-32")
	h.AddFile(ext+"/32/libOpenCL.so.1.0.0", "ocl-32")

	res, err := SyncHostLibs(ctx, h, NVLibsOptions{
		HostCUDA:      true,
		HostDesktop:   true,
		ExtractedDir:  ext,
		DriverVersion: ver,
	})
	if err != nil || len(res.Warnings) != 0 {
		t.Fatalf("SyncHostLibs CF17 err=%v warnings=%v", err, res.Warnings)
	}

	// U-06: /usr/share/vulkan/* installed and BOTH legacy /etc/vulkan/* copies removed/set aside.
	if _, err := h.Stat("/usr/share/vulkan/icd.d/nvidia_icd.json"); err != nil {
		t.Fatalf("missing /usr/share/vulkan/icd.d/nvidia_icd.json: %v", err)
	}
	if _, err := h.Stat("/usr/share/vulkan/implicit_layer.d/nvidia_layers.json"); err != nil {
		t.Fatalf("missing /usr/share/vulkan/implicit_layer.d/nvidia_layers.json: %v", err)
	}
	if _, err := h.Lstat(legacyICD); err == nil {
		t.Fatalf("legacy 0.6.x %s should have been removed to prevent duplicate GPUs", legacyICD)
	}
	if _, err := h.Lstat(legacyLayers); err == nil {
		t.Fatalf("duplicate %s should have been set aside to prevent duplicate layers", legacyLayers)
	}

	// U-07: All 5 EGL external platform .so.1 symlinks in both 64-bit & 32-bit dirs.
	for _, e := range eglLibs {
		for _, dir := range []string{lib64, lib32} {
			lp := filepath.Join(dir, e.pfx+".so.1")
			if tgt, err := h.Readlink(lp); err != nil || tgt != e.file {
				t.Fatalf("EGL symlink %s -> %q (err=%v), want %q", lp, tgt, err, e.file)
			}
		}
	}

	// U-08: libGLX_indirect.so.0 and top-level libvdpau_nvidia.so in both 64-bit & 32-bit dirs.
	for _, dir := range []string{lib64, lib32} {
		if tgt, err := h.Readlink(filepath.Join(dir, "libGLX_indirect.so.0")); err != nil || tgt != "libGLX_nvidia.so.0" {
			t.Fatalf("libGLX_indirect.so.0 in %s -> %q (err=%v)", dir, tgt, err)
		}
		if tgt, err := h.Readlink(filepath.Join(dir, "libvdpau_nvidia.so")); err != nil || tgt != "vdpau/libvdpau_nvidia.so."+ver {
			t.Fatalf("libvdpau_nvidia.so in %s -> %q (err=%v)", dir, tgt, err)
		}
	}

	// U-09: nvidia-settings, nvidia-xconfig, nvidia-ngx-updater installed in /usr/bin (0755).
	for _, bin := range HostDesktopUtilities {
		p := filepath.Join("/usr/bin", bin)
		fi, err := h.Stat(p)
		if err != nil || fi.Mode().Perm()&0o111 == 0 {
			t.Fatalf("expected desktop utility %s executable: err=%v fi=%v", p, err, fi)
		}
	}

	// U-11: Fallback libOpenCL.so.1 installed when absent, and remains stable on re-run!
	for _, dir := range []string{lib64, lib32} {
		if tgt, err := h.Readlink(filepath.Join(dir, "libOpenCL.so.1")); err != nil || tgt != "libOpenCL.so.1.0" {
			t.Fatalf("fallback libOpenCL.so.1 in %s -> %q (err=%v)", dir, tgt, err)
		}
		if tgt, err := h.Readlink(filepath.Join(dir, "libOpenCL.so.1.0")); err != nil || tgt != "libOpenCL.so.1.0.0" {
			t.Fatalf("fallback libOpenCL.so.1.0 in %s -> %q (err=%v)", dir, tgt, err)
		}
	}
	// Re-run SyncHostLibs: fallback libOpenCL must NOT flap, and set-aside legacyLayers must stay set aside!
	res2, err := SyncHostLibs(ctx, h, NVLibsOptions{
		HostCUDA:      true,
		HostDesktop:   true,
		ExtractedDir:  ext,
		DriverVersion: ver,
	})
	if err != nil || len(res2.Warnings) != 0 {
		t.Fatalf("second SyncHostLibs err=%v warnings=%v", err, res2.Warnings)
	}
	if _, err := h.Lstat(filepath.Join(lib64, "libOpenCL.so.1")); err != nil {
		t.Fatalf("fallback libOpenCL.so.1 flapped on second SyncHostLibs: %v", err)
	}
	if _, err := h.Lstat(legacyLayers); err == nil {
		t.Fatalf("duplicate %s should stay set aside on second SyncHostLibs", legacyLayers)
	}

	// RestoreHostLibs removes all CF17 assets and restores the backed-up distro legacyLayers.
	var restoreRes NVLibsResult
	if err := RestoreHostLibs(ctx, h, &restoreRes); err != nil || len(restoreRes.Warnings) != 0 {
		t.Fatalf("RestoreHostLibs err=%v warnings=%v", err, restoreRes.Warnings)
	}
	if got, err := h.ReadFile(legacyLayers); err != nil || string(got) != "distro-legacy-layers" {
		t.Fatalf("expected distro legacyLayers restored, got %q err=%v", string(got), err)
	}
	for _, gone := range []string{
		"/usr/share/vulkan/icd.d/nvidia_icd.json",
		"/usr/share/vulkan/implicit_layer.d/nvidia_layers.json",
		"/usr/bin/nvidia-settings",
		"/usr/bin/nvidia-xconfig",
		"/usr/bin/nvidia-ngx-updater",
		lib64 + "/libOpenCL.so.1",
		lib64 + "/libGLX_indirect.so.0",
		lib64 + "/libvdpau_nvidia.so",
		lib64 + "/libnvidia-egl-wayland.so.1",
		lib32 + "/libnvidia-egl-wayland2.so.1",
	} {
		if _, err := h.Lstat(gone); err == nil {
			t.Fatalf("RestoreHostLibs left %s behind", gone)
		}
	}

	// U-11 negative control: never overwrite existing system ocl-icd-libopencl1!
	hSys := sys.NewFakeHost()
	hSys.MkdirAll(lib64, 0o755)
	hSys.AddFile(lib64+"/libOpenCL.so.1.0.0", "system-ocl-icd")
	hSys.AddSymlink(lib64+"/libOpenCL.so.1", "libOpenCL.so.1.0.0")
	if _, err := SyncHostLibs(ctx, hSys, NVLibsOptions{
		HostCUDA:      true,
		ExtractedDir:  ext,
		DriverVersion: ver,
	}); err != nil {
		t.Fatalf("SyncHostLibs with system ocl-icd: %v", err)
	}
	if body, err := hSys.ReadFile(lib64 + "/libOpenCL.so.1.0.0"); err != nil || string(body) != "system-ocl-icd" {
		t.Fatalf("system ocl-icd libOpenCL was overwritten: got %q err=%v", string(body), err)
	}
}

func TestNVLibs_CF11_OutputClassConfHybridAndMultiGPUScoping(t *testing.T) {
	inConf := "Section \"OutputClass\"\n    Identifier \"nvidia\"\n    MatchDriver \"nvidia-drm\"\n    Driver \"nvidia\"\nEndSection\n"

	// 1. Default single-boot-NVIDIA keeps ProbeAllGpus "false".
	single, err := RenderOutputClassConf([]byte(inConf))
	if err != nil {
		t.Fatalf("RenderOutputClassConf: %v", err)
	}
	if !strings.Contains(string(single), `Option         "ProbeAllGpus" "false"`) {
		t.Fatalf("single-GPU config missing ProbeAllGpus false:\n%s", string(single))
	}

	// 2. Hybrid iGPU+dGPU omits ProbeAllGpus "false" and PrimaryGPU.
	hybrid, err := RenderOutputClassConfWithOptions([]byte(inConf), OutputClassOptions{HybridIGPU: true})
	if err != nil {
		t.Fatalf("RenderOutputClassConfWithOptions(hybrid): %v", err)
	}
	if strings.Contains(string(hybrid), `"ProbeAllGpus"`) || strings.Contains(string(hybrid), `"PrimaryGPU"`) {
		t.Fatalf("hybrid config must not add ProbeAllGpus or PrimaryGPU:\n%s", string(hybrid))
	}

	// 3. Multi-GPU X11 display omits ProbeAllGpus "false" and PrimaryGPU.
	multi, err := RenderOutputClassConfWithOptions([]byte(inConf), OutputClassOptions{
		MultiGPUDisplay: true,
		DisplayGPUBDFs:  []string{"0000:01:00.0", "0000:02:00.0"},
	})
	if err != nil {
		t.Fatalf("RenderOutputClassConfWithOptions(multi): %v", err)
	}
	if strings.Contains(string(multi), `"ProbeAllGpus"`) || strings.Contains(string(multi), `"PrimaryGPU"`) {
		t.Fatalf("multi-GPU config must not add ProbeAllGpus or PrimaryGPU:\n%s", string(multi))
	}

	// 4. SyncHostLibs auto-detects Intel/AMD iGPU (boot_vga=1) + NVIDIA dGPU (boot_vga=0) from sysfs.
	h := sys.NewFakeHost()
	h.MkdirAll("/usr/lib/x86_64-linux-gnu", 0o755)
	h.AddFile("/sys/bus/pci/devices/0000:00:02.0/vendor", "0x8086\n")
	h.AddFile("/sys/bus/pci/devices/0000:00:02.0/class", "0x030000\n")
	h.AddFile("/sys/bus/pci/devices/0000:00:02.0/boot_vga", "1\n")
	h.AddFile("/sys/bus/pci/devices/0000:01:00.0/vendor", "0x10de\n")
	h.AddFile("/sys/bus/pci/devices/0000:01:00.0/class", "0x030000\n")
	h.AddFile("/sys/bus/pci/devices/0000:01:00.0/boot_vga", "0\n")
	ext := "/tmp/ext-hybrid"
	h.AddFile(ext+"/nvidia-drm-outputclass.conf", inConf)
	if _, err := SyncHostLibs(context.Background(), h, NVLibsOptions{
		HostDesktop:   true,
		ExtractedDir:  ext,
		DriverVersion: "620.73.04",
	}); err != nil {
		t.Fatalf("SyncHostLibs hybrid: %v", err)
	}
	confData, err := h.ReadFile("/usr/share/X11/xorg.conf.d/nvidia-drm-outputclass.conf")
	if err != nil {
		t.Fatalf("read outputclass conf: %v", err)
	}
	if strings.Contains(string(confData), `"ProbeAllGpus"`) || strings.Contains(string(confData), `"PrimaryGPU"`) {
		t.Fatalf("hybrid sysfs auto-detection must omit ProbeAllGpus/PrimaryGPU:\n%s", string(confData))
	}
}

func TestAuditFix2_NVLibs_APIRegularFile_NVVM70Symlink_PruneLayers_LegacyKeep(t *testing.T) {
	ctx := context.Background()

	t.Run("libnvidia_api_regular_file_and_nvvm70_soname", func(t *testing.T) {
		h := sys.NewFakeHost()
		h.MkdirAll("/usr/lib/x86_64-linux-gnu", 0o755)
		ext := "/tmp/ext-api-nvvm"
		// Regular file libnvidia-api.so.1 (no .so.<ver>), plus versioned libnvidia-nvvm70 and symlink libcuda.so.1.
		h.AddFile(ext+"/libnvidia-api.so.1", "NVAPI_REGULAR_ELF")
		h.AddFile(ext+"/libnvidia-nvvm70.so.620.73.04", "NVVM70_ELF")
		h.AddFile(ext+"/libcuda.so.620.73.04", "CUDA_ELF")
		h.AddSymlink(ext+"/libcuda.so.1", "libcuda.so.620.73.04")

		if _, err := SyncHostLibs(ctx, h, NVLibsOptions{
			HostCUDA:          true,
			HostDesktop:       true,
			ExtractedDir:      ext,
			DriverVersion:     "620.73.04",
			HostDriverVersion: "620.70.04",
		}); err != nil {
			t.Fatalf("SyncHostLibs: %v", err)
		}

		// libnvidia-api.so.1 must be installed as a regular file.
		apiData, err := h.ReadFile("/usr/lib/x86_64-linux-gnu/libnvidia-api.so.1")
		if err != nil || string(apiData) != "NVAPI_REGULAR_ELF" {
			t.Fatalf("libnvidia-api.so.1 not installed cleanly: data=%q err=%v", string(apiData), err)
		}
		// libnvidia-nvvm70.so.4 and libnvidia-nvvm70.so must be created and tracked in nvlibs-manifest.
		if tgt, err := h.Readlink("/usr/lib/x86_64-linux-gnu/libnvidia-nvvm70.so.4"); err != nil || tgt != "libnvidia-nvvm70.so.620.70.04" {
			t.Fatalf("libnvidia-nvvm70.so.4 -> %q (err=%v), want libnvidia-nvvm70.so.620.70.04", tgt, err)
		}
		if tgt, err := h.Readlink("/usr/lib/x86_64-linux-gnu/libnvidia-nvvm70.so"); err != nil || tgt != "libnvidia-nvvm70.so.4" {
			t.Fatalf("libnvidia-nvvm70.so -> %q (err=%v), want libnvidia-nvvm70.so.4", tgt, err)
		}
		// PruneCUDAHostLibs must remove libnvidia-nvvm70.so.4 & .so while keeping libnvidia-api.so.1.
		var pruneRes NVLibsResult
		if err := PruneCUDAHostLibs(ctx, h, &pruneRes); err != nil {
			t.Fatalf("PruneCUDAHostLibs: %v", err)
		}
		if _, err := h.Lstat("/usr/lib/x86_64-linux-gnu/libnvidia-nvvm70.so.4"); err == nil {
			t.Fatalf("libnvidia-nvvm70.so.4 should be removed by PruneCUDAHostLibs")
		}
		if _, err := h.Lstat("/usr/lib/x86_64-linux-gnu/libnvidia-api.so.1"); err != nil {
			t.Fatalf("libnvidia-api.so.1 should remain after PruneCUDAHostLibs: %v", err)
		}
	})

	t.Run("prune_cuda_filters_or_removes_nvidia_layers_json", func(t *testing.T) {
		// Subcase A: mixed layers -> VK_LAYER_NV_present removed, non-CUDA layer retained & manifest SHA updated.
		h1 := sys.NewFakeHost()
		h1.MkdirAll("/usr/lib/x86_64-linux-gnu", 0o755)
		ext1 := "/tmp/ext-layers-mixed"
		h1.AddFile(ext1+"/libcuda.so.620.73.04", "CUDA")
		h1.AddFile(ext1+"/libnvidia-present.so.620.73.04", "PRESENT")
		h1.AddFile(ext1+"/nvidia_layers.json", `{
  "file_format_version": "1.0.0",
  "layers": [
    {"name": "VK_LAYER_NV_optimus", "library_path": "libGLX_nvidia.so.0"},
    {"name": "VK_LAYER_NV_present", "library_path": "libnvidia-present.so.620.73.04"}
  ]
}`)
		if _, err := SyncHostLibs(ctx, h1, NVLibsOptions{
			HostCUDA:      true,
			HostDesktop:   true,
			ExtractedDir:  ext1,
			DriverVersion: "620.73.04",
		}); err != nil {
			t.Fatalf("SyncHostLibs mixed layers: %v", err)
		}
		if err := PruneCUDAHostLibs(ctx, h1, &NVLibsResult{}); err != nil {
			t.Fatalf("PruneCUDAHostLibs mixed layers: %v", err)
		}
		layersAfter, err := h1.ReadFile("/usr/share/vulkan/implicit_layer.d/nvidia_layers.json")
		if err != nil {
			t.Fatalf("expected filtered nvidia_layers.json retained: %v", err)
		}
		if strings.Contains(string(layersAfter), "VK_LAYER_NV_present") || !strings.Contains(string(layersAfter), "VK_LAYER_NV_optimus") {
			t.Fatalf("nvidia_layers.json not filtered cleanly:\n%s", string(layersAfter))
		}
		// RestoreHostLibs must cleanly remove the updated nvidia_layers.json (verifies manifest SHA-256 was updated!).
		if err := RestoreHostLibs(ctx, h1, &NVLibsResult{}); err != nil {
			t.Fatalf("RestoreHostLibs: %v", err)
		}
		if _, err := h1.Lstat("/usr/share/vulkan/implicit_layer.d/nvidia_layers.json"); err == nil {
			t.Fatalf("RestoreHostLibs left filtered nvidia_layers.json behind (manifest SHA-256 mismatch)")
		}

		// Subcase B: only VK_LAYER_NV_present -> file omitted & removed, pre-existing backup restored!
		h2 := sys.NewFakeHost()
		h2.MkdirAll("/usr/lib/x86_64-linux-gnu", 0o755)
		h2.AddFile("/usr/share/vulkan/implicit_layer.d/nvidia_layers.json", "ORIGINAL_DISTRO_LAYERS")
		ext2 := "/tmp/ext-layers-only-present"
		h2.AddFile(ext2+"/libcuda.so.620.73.04", "CUDA")
		h2.AddFile(ext2+"/libnvidia-present.so.620.73.04", "PRESENT")
		h2.AddFile(ext2+"/nvidia_layers.json", `{"file_format_version":"1.0.0","layer":{"name":"VK_LAYER_NV_present","library_path":"libnvidia-present.so.620.73.04"}}`)
		if _, err := SyncHostLibs(ctx, h2, NVLibsOptions{
			HostCUDA:      true,
			HostDesktop:   true,
			ExtractedDir:  ext2,
			DriverVersion: "620.73.04",
		}); err != nil {
			t.Fatalf("SyncHostLibs only-present: %v", err)
		}
		if err := PruneCUDAHostLibs(ctx, h2, &NVLibsResult{}); err != nil {
			t.Fatalf("PruneCUDAHostLibs only-present: %v", err)
		}
		restored, err := h2.ReadFile("/usr/share/vulkan/implicit_layer.d/nvidia_layers.json")
		if err != nil || string(restored) != "ORIGINAL_DISTRO_LAYERS" {
			t.Fatalf("expected original backed-up nvidia_layers.json restored, got %q (err=%v)", string(restored), err)
		}
	})

	t.Run("legacy_vulkan_user_modified_owned_file_not_deleted", func(t *testing.T) {
		h := sys.NewFakeHost()
		h.MkdirAll("/usr/lib/x86_64-linux-gnu", 0o755)
		legacyICD := "/etc/vulkan/icd.d/nvidia_icd.json"
		h.AddFile(legacyICD, "USER_MODIFIED_ICD_CONTENT")
		// Record legacyICD as owned with an older SHA-256 (so pruneNVLibsEntries preserves it as user-modified),
		// AND place a pre-existing backup file that setAsideExisting would have used to delete legacyICD!
		h.AddFile(nvlibsManifestPath, "f 0000000000000000000000000000000000000000000000000000000000000000 "+legacyICD+"\n")
		h.AddFile("/var/lib/geforce-sriov/backup"+legacyICD, "OLDER_BACKUP")

		ext := "/tmp/ext-legacy-keep"
		h.AddFile(ext+"/nvidia_icd.json", `{"file_format_version":"1.0.0","ICD":{"library_path":"libGLX_nvidia.so.0"}}`)
		if _, err := SyncHostLibs(ctx, h, NVLibsOptions{
			HostDesktop:   true,
			ExtractedDir:  ext,
			DriverVersion: "620.73.04",
		}); err != nil {
			t.Fatalf("SyncHostLibs legacy keep: %v", err)
		}
		got, err := h.ReadFile(legacyICD)
		if err != nil || string(got) != "USER_MODIFIED_ICD_CONTENT" {
			t.Fatalf("user-modified legacy %s was deleted or displaced: got %q (err=%v)", legacyICD, string(got), err)
		}
	})
}

func TestNVLibs_SandboxUtilsFileList_R580_R620_MergeAlignPruneRestore(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name     string
		hostVer  string
		guestVer string
		baseJSON string
		gridJSON string
	}{
		{
			name:     "R580_580.159.01_host_580.159.03_grid",
			hostVer:  "580.159.01",
			guestVer: "580.159.03",
			baseJSON: `[
   {
      "name": "firmware/gsp_tu10x.bin",
      "type": "FIRMWARE",
      "category": ["firmware"]
   },
   {
      "name": "nvidia-smi",
      "type": "BINARY",
      "category": ["nvml"]
   },
   {
      "name": "libnvidia-ml.so.580.159.01",
      "type": "LIB",
      "category": ["nvml"]
   },
   {
      "name": "libnvidia-vgpu.so.580.159.01",
      "type": "LIB",
      "category": ["vgpu"]
   },
   {
      "name": "nvidia-vgpud",
      "type": "BINARY",
      "category": ["vgpu"]
   },
   {
      "name": "nvidia-vgpu-mgr",
      "type": "BINARY",
      "category": ["vgpu"]
   }
]
`,
			gridJSON: `[
   {"name":"nvidia-smi","type":"BINARY","category":["nvml"]},
   {"name":"libnvidia-ml.so.580.159.03","type":"LIB","category":["nvml"]},
   {"name":"nvidia-gridd","type":"BINARY","category":["vgpu"]},
   {"name":"nvidia-topologyd","type":"BINARY","category":["vgpu"]},
   {"name":"libFlxCore64.so.2018.02","type":"LIB","category":["vgpu"]},
   {"name":"libcuda.so.580.159.03","type":"LIB","category":["cuda","optix","vulkan"]},
   {"name":"libnvidia-ptxjitcompiler.so.580.159.03","type":"LIB","category":["cuda","opencl","optix","vulkan"]},
   {"name":"nvidia.icd","type":"ICD","category":["opencl"]},
   {"name":"nvidia-cuda-mps-control","type":"BINARY","category":["cuda","optix","vulkan"]},
   {"name":"libnvcuvid.so.580.159.03","type":"LIB","category":["video"]},
   {"name":"libnvidia-encode.so.580.159.03","type":"LIB","category":["video"]},
   {"name":"libnvidia-sandboxutils.so.580.159.03","type":"LIB","category":["nvsandboxutils"]},
   {"name":"libGLX_nvidia.so.580.159.03","type":"LIB","category":["glx","vulkan"]},
   {"name":"nvidia_icd.json","type":"JSON","category":["vulkan"]},
   {"name":"10_nvidia.json","type":"JSON","category":["egl"]},
   {"name":"nvidia-drm_gbm.so","type":"SYMLINK","category":["egl","gbm"]},
   {"name":"nvidia-application-profiles-580.159.03-rc","type":"PROFILE","category":["cuda","vulkan"]},
   {"name":"libcuda.so.580.159.03","type":"LIB","category":["cuda"],"is_32bit_compat":"true"},
   {"name":"libnvidia-ml.so.580.159.03","type":"LIB","category":["nvml"],"is_32bit_compat":"true"},
   {"name":"libGLX_nvidia.so.580.159.03","type":"LIB","category":["glx","vulkan"],"is_32bit_compat":"true"},
   {"name":"libnvidia-encode.so.580.159.03","type":"LIB","category":["video"],"is_32bit_compat":"true"}
]
`,
		},
		{
			name:     "R620_620.70.04_host_620.73.04_grid",
			hostVer:  "620.70.04",
			guestVer: "620.73.04",
			baseJSON: `[
   {
      "name": "firmware/gsp_ga10x.bin",
      "type": "FIRMWARE",
      "category": ["firmware"]
   },
   {
      "name": "nvidia-smi",
      "type": "BINARY",
      "category": ["nvml"]
   },
   {
      "name": "libnvidia-ml.so.620.70.04",
      "type": "LIB",
      "category": ["nvml"]
   },
   {
      "name": "libnvidia-vgpu.so.620.70.04",
      "type": "LIB",
      "category": ["vgpu"]
   },
   {
      "name": "nvidia-vgpud",
      "type": "BINARY",
      "category": ["vgpu"]
   },
   {
      "name": "nvidia-vgpu-mgr",
      "type": "BINARY",
      "category": ["vgpu"]
   },
   {
      "name": "libnvidia-fmdrv.so.620.70.04",
      "type": "LIB",
      "category": ["libfmdrv"]
   }
]
`,
			gridJSON: `[
   {"name":"nvidia-smi","type":"BINARY","category":["nvml"]},
   {"name":"libnvidia-ml.so.620.73.04","type":"LIB","category":["nvml"]},
   {"name":"nvidia-gridd","type":"BINARY","category":["vgpu"]},
   {"name":"nvidia-topologyd","type":"BINARY","category":["vgpu"]},
   {"name":"libFlxCore64.so.2018.02","type":"LIB","category":["vgpu"]},
   {"name":"libcuda.so.620.73.04","type":"LIB","category":["cuda","optix","vulkan"]},
   {"name":"libnvidia-ptxjitcompiler.so.620.73.04","type":"LIB","category":["cuda","opencl","optix","vulkan"]},
   {"name":"nvidia.icd","type":"ICD","category":["opencl"]},
   {"name":"nvidia-cuda-mps-control","type":"BINARY","category":["cuda","optix","vulkan"]},
   {"name":"libnvcuvid.so.620.73.04","type":"LIB","category":["video"]},
   {"name":"libnvidia-encode.so.620.73.04","type":"LIB","category":["video"]},
   {"name":"libnvidia-sandboxutils.so.620.73.04","type":"LIB","category":["nvsandboxutils"]},
   {"name":"libGLX_nvidia.so.620.73.04","type":"LIB","category":["glx","vulkan"]},
   {"name":"nvidia_icd.json","type":"JSON","category":["vulkan"]},
   {"name":"10_nvidia.json","type":"JSON","category":["egl"]},
   {"name":"nvidia-drm_gbm.so","type":"SYMLINK","category":["egl","gbm"]},
   {"name":"nvidia-application-profiles-620.73.04-rc","type":"PROFILE","category":["cuda","vulkan"]},
   {"name":"libcuda.so.620.73.04","type":"LIB","category":["cuda"],"is_32bit_compat":"true"},
   {"name":"libnvidia-ml.so.620.73.04","type":"LIB","category":["nvml"],"is_32bit_compat":"true"},
   {"name":"libGLX_nvidia.so.620.73.04","type":"LIB","category":["glx","vulkan"],"is_32bit_compat":"true"},
   {"name":"libnvidia-encode.so.620.73.04","type":"LIB","category":["video"],"is_32bit_compat":"true"}
]
`,
		},
	}

	hasEntry := func(entries []sandboxUtilsFileEntry, name string, is32 bool) bool {
		for _, e := range entries {
			e32 := strings.EqualFold(e.Is32BitCompat, "true")
			if e.Name == name && e32 == is32 {
				return true
			}
		}
		return false
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := sys.NewFakeHost()
			h.MkdirAll("/usr/lib/x86_64-linux-gnu", 0o755)
			h.AddFile("/usr/lib/x86_64-linux-gnu/libnvidia-ml.so."+tc.hostVer, "HOST-NVML")
			h.AddSymlink("/usr/lib/x86_64-linux-gnu/libnvidia-ml.so.1", "libnvidia-ml.so."+tc.hostVer)
			h.AddFile("/usr/lib/i386-linux-gnu/libc.so.6", "GLIBC-32")
			h.AddFile(SandboxUtilsFileListPath, tc.baseJSON)
			// Even if a stray nvidia-gridd somehow existed on disk, it must NEVER enter the host filelist.
			h.AddFile("/usr/bin/nvidia-gridd", "STRAY-GRIDD")

			ext := "/tmp/ext-" + tc.hostVer
			h.AddFile(ext+"/sandboxutils-filelist.json", tc.gridJSON)
			h.AddFile(ext+"/libcuda.so."+tc.guestVer, "CUDA64")
			h.AddFile(ext+"/libnvidia-ptxjitcompiler.so."+tc.guestVer, "PTX64")
			h.AddFile(ext+"/nvidia.icd", "libnvidia-opencl.so.1\n")
			h.AddFile(ext+"/nvidia-cuda-mps-control", "MPS")
			h.AddFile(ext+"/libnvcuvid.so."+tc.guestVer, "CUVID64")
			h.AddFile(ext+"/libnvidia-encode.so."+tc.guestVer, "NVENC64")
			h.AddFile(ext+"/libnvidia-sandboxutils.so."+tc.guestVer, "SANDBOX64")
			h.AddFile(ext+"/libGLX_nvidia.so."+tc.guestVer, "GLX64")
			h.AddFile(ext+"/libnvidia-allocator.so."+tc.guestVer, "ALLOC64")
			h.AddFile(ext+"/nvidia_icd.json", `{"ICD":{"library_path":"libGLX_nvidia.so.0"}}`)
			h.AddFile(ext+"/10_nvidia.json", `{"ICD":{"library_path":"libEGL_nvidia.so.0"}}`)
			h.AddFile(ext+"/nvidia-application-profiles-"+tc.guestVer+"-rc", "{}")
			h.AddFile(ext+"/32/libcuda.so."+tc.guestVer, "CUDA32")
			h.AddFile(ext+"/32/libnvidia-ml.so."+tc.guestVer, "NVML32")
			h.AddFile(ext+"/32/libGLX_nvidia.so."+tc.guestVer, "GLX32")
			h.AddFile(ext+"/32/libnvidia-encode.so."+tc.guestVer, "NVENC32")

			// 1. Install CUDA + Desktop
			if _, err := SyncHostLibs(ctx, h, NVLibsOptions{
				HostCUDA:          true,
				HostDesktop:       true,
				ExtractedDir:      ext,
				DriverVersion:     tc.guestVer,
				HostDriverVersion: tc.hostVer,
			}); err != nil {
				t.Fatalf("SyncHostLibs CUDA+Desktop: %v", err)
			}

			raw, err := h.ReadFile(SandboxUtilsFileListPath)
			if err != nil {
				t.Fatalf("read %s: %v", SandboxUtilsFileListPath, err)
			}
			var entries []sandboxUtilsFileEntry
			if err := json.Unmarshal(raw, &entries); err != nil {
				t.Fatalf("unmarshal synthesized json: %v\n%s", err, string(raw))
			}
			// Original vgpu-kvm entries preserved
			for _, keep := range []string{"nvidia-smi", "libnvidia-ml.so." + tc.hostVer, "nvidia-vgpud", "nvidia-vgpu-mgr", "libnvidia-vgpu.so." + tc.hostVer} {
				if !hasEntry(entries, keep, false) {
					t.Errorf("missing vgpu-kvm base entry %q in synthesized filelist", keep)
				}
			}
			// Host-aligned CUDA + desktop + 32-bit entries present
			for _, want := range []struct {
				name string
				is32 bool
			}{
				{"libcuda.so." + tc.hostVer, false},
				{"libnvidia-ptxjitcompiler.so." + tc.hostVer, false},
				{"nvidia.icd", false},
				{"nvidia-cuda-mps-control", false},
				{"libnvcuvid.so." + tc.hostVer, false},
				{"libnvidia-encode.so." + tc.hostVer, false},
				{"libnvidia-sandboxutils.so." + tc.hostVer, false},
				{"libGLX_nvidia.so." + tc.hostVer, false},
				{"nvidia_icd.json", false},
				{"10_nvidia.json", false},
				{"nvidia-drm_gbm.so", false},
				{"nvidia-application-profiles-" + tc.guestVer + "-rc", false},
				{"libcuda.so." + tc.hostVer, true},
				{"libnvidia-ml.so." + tc.hostVer, true},
				{"libGLX_nvidia.so." + tc.hostVer, true},
				{"libnvidia-encode.so." + tc.hostVer, true},
			} {
				if !hasEntry(entries, want.name, want.is32) {
					t.Errorf("missing expected entry %q (32bit=%v)", want.name, want.is32)
				}
			}
			// Guest-only daemons & unaligned guest version filenames omitted
			for _, forbid := range []string{"nvidia-gridd", "nvidia-topologyd", "libFlxCore64.so.2018.02", "libcuda.so." + tc.guestVer} {
				if hasEntry(entries, forbid, false) || hasEntry(entries, forbid, true) {
					t.Errorf("unexpected forbidden/unaligned entry %q in synthesized filelist", forbid)
				}
			}
			// Manifest + installed-files tracking verified
			mf, _ := loadNVLibsManifest(h)
			if !isOwnedInNVManifest(mf, SandboxUtilsFileListPath) || !hasAsideInNVManifest(mf, SandboxUtilsFileListPath) {
				t.Fatalf("expected %s owned and backed up in nvlibs-manifest", SandboxUtilsFileListPath)
			}
			gf, _ := loadGlobalManifest(h)
			foundGlobal := false
			for _, e := range gf.Entries {
				if e.Path == SandboxUtilsFileListPath {
					foundGlobal = true
					break
				}
			}
			if !foundGlobal {
				t.Fatalf("expected %s recorded in installed-files", SandboxUtilsFileListPath)
			}

			// 2. PruneCUDAHostLibs: drops libcuda/nvidia.icd/mps, keeps desktop + NVENC/NVDEC + vgpu-kvm base
			if err := PruneCUDAHostLibs(ctx, h, &NVLibsResult{}); err != nil {
				t.Fatalf("PruneCUDAHostLibs: %v", err)
			}
			rawAfterPruneCUDA, err := h.ReadFile(SandboxUtilsFileListPath)
			if err != nil {
				t.Fatalf("read after PruneCUDAHostLibs: %v", err)
			}
			var afterCUDA []sandboxUtilsFileEntry
			if err := json.Unmarshal(rawAfterPruneCUDA, &afterCUDA); err != nil {
				t.Fatalf("unmarshal after PruneCUDAHostLibs: %v", err)
			}
			if hasEntry(afterCUDA, "libcuda.so."+tc.hostVer, false) || hasEntry(afterCUDA, "nvidia.icd", false) || hasEntry(afterCUDA, "nvidia-cuda-mps-control", false) {
				t.Errorf("expected pruned CUDA entries removed from sandboxutils-filelist.json, got:\n%s", string(rawAfterPruneCUDA))
			}
			for _, still := range []string{"nvidia-vgpud", "libGLX_nvidia.so." + tc.hostVer, "libnvidia-encode.so." + tc.hostVer, "libnvcuvid.so." + tc.hostVer} {
				if !hasEntry(afterCUDA, still, false) {
					t.Errorf("expected %q retained after PruneCUDAHostLibs", still)
				}
			}

			// 3. Re-sync CUDA+Desktop, then PruneDesktopHostLibs: drops GLX/Vulkan/EGL, keeps CUDA + NVENC/NVDEC + base
			if _, err := SyncHostLibs(ctx, h, NVLibsOptions{
				HostCUDA:          true,
				HostDesktop:       true,
				ExtractedDir:      ext,
				DriverVersion:     tc.guestVer,
				HostDriverVersion: tc.hostVer,
			}); err != nil {
				t.Fatalf("re-SyncHostLibs: %v", err)
			}
			if err := PruneDesktopHostLibs(ctx, h, &NVLibsResult{}); err != nil {
				t.Fatalf("PruneDesktopHostLibs: %v", err)
			}
			rawAfterPruneDesktop, err := h.ReadFile(SandboxUtilsFileListPath)
			if err != nil {
				t.Fatalf("read after PruneDesktopHostLibs: %v", err)
			}
			var afterDesk []sandboxUtilsFileEntry
			if err := json.Unmarshal(rawAfterPruneDesktop, &afterDesk); err != nil {
				t.Fatalf("unmarshal after PruneDesktopHostLibs: %v", err)
			}
			if hasEntry(afterDesk, "libGLX_nvidia.so."+tc.hostVer, false) || hasEntry(afterDesk, "nvidia_icd.json", false) || hasEntry(afterDesk, "10_nvidia.json", false) {
				t.Errorf("expected pruned desktop entries removed from sandboxutils-filelist.json, got:\n%s", string(rawAfterPruneDesktop))
			}
			for _, still := range []string{"nvidia-vgpud", "libcuda.so." + tc.hostVer, "libnvidia-encode.so." + tc.hostVer, "libnvcuvid.so." + tc.hostVer} {
				if !hasEntry(afterDesk, still, false) {
					t.Errorf("expected %q retained after PruneDesktopHostLibs", still)
				}
			}

			// 4. RestoreHostLibs restores original vgpu-kvm sandboxutils-filelist.json byte-for-byte
			if err := RestoreHostLibs(ctx, h, &NVLibsResult{}); err != nil {
				t.Fatalf("RestoreHostLibs: %v", err)
			}
			restored, err := h.ReadFile(SandboxUtilsFileListPath)
			if err != nil || string(restored) != tc.baseJSON {
				t.Fatalf("expected original vgpu-kvm sandboxutils-filelist.json restored byte-for-byte, err=%v got:\n%s", err, string(restored))
			}
		})
	}
}

func TestNVLibs_DesktopWithoutCUDA_IncludesNVENCAndNVDEC(t *testing.T) {
	ctx := context.Background()
	h := sys.NewFakeHost()
	h.MkdirAll("/usr/lib/x86_64-linux-gnu", 0o755)
	h.AddFile("/usr/lib/i386-linux-gnu/libc.so.6", "GLIBC-32")

	ext := "/tmp/ext-desktop-nvenc"
	ver := "620.73.04"
	h.AddFile(ext+"/libGLX_nvidia.so."+ver, "GLX64")
	h.AddFile(ext+"/libnvidia-encode.so."+ver, "NVENC64")
	h.AddFile(ext+"/libnvcuvid.so."+ver, "NVDEC64")
	h.AddFile(ext+"/libcuda.so."+ver, "CUDA64")
	h.AddFile(ext+"/32/libnvidia-encode.so."+ver, "NVENC32")
	h.AddFile(ext+"/32/libnvcuvid.so."+ver, "NVDEC32")

	if _, err := SyncHostLibs(ctx, h, NVLibsOptions{
		HostCUDA:      false,
		HostDesktop:   true,
		ExtractedDir:  ext,
		DriverVersion: ver,
	}); err != nil {
		t.Fatalf("SyncHostLibs(desktop, !cuda): %v", err)
	}
	for _, want := range []string{
		"/usr/lib/x86_64-linux-gnu/libnvidia-encode.so." + ver,
		"/usr/lib/x86_64-linux-gnu/libnvidia-encode.so.1",
		"/usr/lib/x86_64-linux-gnu/libnvcuvid.so." + ver,
		"/usr/lib/x86_64-linux-gnu/libnvcuvid.so.1",
		"/usr/lib/i386-linux-gnu/libnvidia-encode.so." + ver,
		"/usr/lib/i386-linux-gnu/libnvcuvid.so." + ver,
	} {
		if _, err := h.Lstat(want); err != nil {
			t.Errorf("expected %s installed under host_display=desktop host_cuda=off: %v", want, err)
		}
	}
	if _, err := h.Lstat("/usr/lib/x86_64-linux-gnu/libcuda.so." + ver); err == nil {
		t.Errorf("did not expect libcuda.so installed when host_cuda=off")
	}
}
