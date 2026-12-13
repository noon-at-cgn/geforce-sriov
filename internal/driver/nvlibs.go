package driver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"sort"
	"strings"
	"syscall"

	"github.com/noon-at-cgn/geforce-sriov/internal/bundle"
	"github.com/noon-at-cgn/geforce-sriov/internal/config"
	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
)

// Curated host CUDA and host desktop library lists matching v060-merge
// GS_CUDA_LIBS, GS_DESKTOP_EXTRA_LIBS, and desktop_required.
// Host vGPU package files (libnvidia-ml, nvidia-smi, nvidia-debugdump,
// nvidia-modprobe, nvidia-bug-report.sh) are NEVER included or overwritten.
var (
	HostCUDALibs = []string{
		"libcuda",
		"libnvidia-ptxjitcompiler",
		"libnvidia-nvvm",
		"libnvidia-nvvm70",
		"libnvidia-gpucomp",
		"libnvidia-tileiras",
		"libcudadebugger",
		"libnvcuvid",
		"libnvidia-encode",
		"libnvoptix",
		"libnvidia-rtcore",
		"libnvidia-opencl",
		"libnvidia-opticalflow",
		"libnvidia-sandboxutils",
		"libnvidia-pkcs11",
		"libnvidia-pkcs11-openssl3",
		"libnvidia-cfg",
	}

	HostCUDAUtilities = []string{
		"nvidia-cuda-mps-control",
		"nvidia-cuda-mps-server",
		"nvidia-persistenced",
	}

	HostDesktopUtilities = []string{
		"nvidia-settings",
		"nvidia-xconfig",
		"nvidia-ngx-updater",
	}

	HostDesktopRequiredLibs = []string{
		"libEGL_nvidia",
		"libGLX_nvidia",
		"libnvidia-glcore",
		"libnvidia-tls",
		"libnvidia-glsi",
		"libnvidia-glvkspirv",
		"libnvidia-gpucomp",
		"libGLESv2_nvidia",
		"libGLESv1_CM_nvidia",
		"libnvidia-eglcore",
		"libnvidia-allocator",
		"libnvidia-egl-gbm",
		"libnvidia-egl-wayland",
		"libnvidia-egl-wayland2",
		"libnvidia-egl-xcb",
		"libnvidia-egl-xlib",
	}

	HostDesktopExtraLibs = []string{
		"libnvidia-present",
		"libnvidia-fbc",
		"libnvidia-encode",
		"libnvcuvid",
		"libnvidia-ngx",
		"libnvidia-ngx-builtin-dlssd",
		"libnvidia-tileiras",
		"libnvidia-rtcore",
		"libnvidia-api",
		"libnvidia-cfg",
		"libnvidia-vksc-core",
		"libnvidia-gtk3",
		"libnvidia-wayland-client",
		"libvdpau_nvidia",
	}

	// HostDesktopWineLibs lists Wine/Proton NGX binaries (WINE_LIB in NVIDIA's
	// .manifest) installed flat into <libDir64>/nvidia/wine/ under host_display=desktop.
	HostDesktopWineLibs = []string{
		"_nvngx.dll",
		"nvngx.dll",
		"nvngx_dlssg.dll",
		"nvngx_update.exe",
		"ngx-builtins/nvngx_dlssd.dll",
		"nvngx_dlssd.dll",
	}

	HostDesktopXorgModules = []string{
		"nvidia_drv.so",
		"libglxserver_nvidia.so",
	}

	HostDesktopEGLConfigs = []string{
		"10_nvidia.json",
		"15_nvidia_gbm.json",
		"10_nvidia_wayland.json",
		"09_nvidia_wayland2.json",
		"20_nvidia_xcb.json",
		"20_nvidia_xlib.json",
	}

	// NeverOverwriteHostFiles protects files owned by NVIDIA's vGPU host package.
	NeverOverwriteHostFiles = map[string]bool{
		"libnvidia-ml.so":      true,
		"nvidia-smi":           true,
		"nvidia-debugdump":     true,
		"nvidia-modprobe":      true,
		"nvidia-bug-report.sh": true,
		"nvidia-vgpud":         true,
		"nvidia-vgpu-mgr":      true,
	}
)

const (
	nvlibsManifestPath           = "/var/lib/geforce-sriov/nvlibs-manifest"
	nvlibsDivertDir              = "/var/lib/geforce-sriov/diverted"
	xorgConfDir                  = "/usr/share/X11/xorg.conf.d"
	xorgConfName                 = "nvidia-drm-outputclass.conf"
	xorgModulesDir               = "/usr/lib/xorg/modules"
	eglVendorDir                 = "/usr/share/glvnd/egl_vendor.d"
	eglPlatformDir               = "/usr/share/egl/egl_external_platform.d"
	vulkanICDDir                 = "/usr/share/vulkan/icd.d"
	vulkanImplicitLayerDir       = "/usr/share/vulkan/implicit_layer.d"
	legacyVulkanICDDir           = "/etc/vulkan/icd.d"
	legacyVulkanImplicitLayerDir = "/etc/vulkan/implicit_layer.d"
	openclICDDir                 = "/etc/OpenCL/vendors"
	nvidiaShareDir               = "/usr/share/nvidia"
	utilityBinDir                = "/usr/bin"
	SandboxUtilsFileListPath     = "/usr/share/nvidia/files.d/sandboxutils-filelist.json"
)

// OutputClassOptions describes the host display topology when rendering
// nvidia-drm-outputclass.conf for X11.
type OutputClassOptions struct {
	// HybridIGPU is true when a non-NVIDIA iGPU (Intel/AMD) owns boot_vga=1
	// alongside an NVIDIA dGPU used for PRIME offload or external outputs.
	HybridIGPU bool
	// MultiGPUDisplay is true when multiple display GPUs (or a non-boot_vga
	// NVIDIA display GPU) are intentionally exposed to Xorg.
	MultiGPUDisplay bool
	// DisplayGPUBDFs optionally lists the explicit NVIDIA PCI BDFs allowed for
	// host display.
	DisplayGPUBDFs []string
}

// NVLibsOptions configures SyncHostLibs.
type NVLibsOptions struct {
	HostCUDA          bool
	HostDesktop       bool
	LinuxGuestRun     string              // path to NVIDIA-Linux-x86_64-<ver>-grid.run
	ExtractedDir      string              // optional already-extracted Linux guest .run directory (skips --extract-only)
	DriverVersion     string              // Linux guest driver version (e.g. "620.73.04")
	HostDriverVersion string              // optional host vGPU driver version (e.g. "620.70.04"); auto-detected when empty
	OutputClass       *OutputClassOptions // optional X11 OutputClass topology; auto-detected from PCI sysfs when nil
}

// NVLibsResult summarizes host CUDA / desktop library installation or rollback.
type NVLibsResult struct {
	Installed []string
	Restored  []string
	Warnings  []string
}

// RenderOutputClassConf inserts Option "ProbeAllGpus" "false" before the first
// EndSection of NVIDIA's nvidia-drm-outputclass.conf so Xorg does not probe
// vGPU-reserved GPUs on single-boot-NVIDIA hosts.
func RenderOutputClassConf(nvidiaConf []byte) ([]byte, error) {
	return RenderOutputClassConfWithOptions(nvidiaConf, OutputClassOptions{})
}

// RenderOutputClassConfWithOptions renders nvidia-drm-outputclass.conf scoped
// to the host display topology. On hybrid iGPU+dGPU or multi-GPU X11 systems,
// it omits ProbeAllGpus "false" and PrimaryGPU so an Intel/AMD iGPU or
// secondary NVIDIA display GPU is not suppressed (kernel nvidia-drm gpu_allow
// still isolates vGPU-only cards).
func RenderOutputClassConfWithOptions(nvidiaConf []byte, opts OutputClassOptions) ([]byte, error) {
	multiOrHybrid := opts.HybridIGPU || opts.MultiGPUDisplay || len(opts.DisplayGPUBDFs) > 1
	header := "# NVIDIA's nvidia-drm-outputclass.conf, with one option that geforce-sriov adds.\n"
	optionBlock := "" +
		"    # geforce-sriov: X probes only the boot display card, not the other NVIDIA cards.\n" +
		"    # To run X on another NVIDIA GPU too, edit or remove this file, or run: sudo geforce-sriov setup --host-display=console\n" +
		"    Option         \"ProbeAllGpus\" \"false\"\n"
	if multiOrHybrid {
		header = "# NVIDIA's nvidia-drm-outputclass.conf, scoped by geforce-sriov for hybrid/multi-GPU X11.\n"
		if len(opts.DisplayGPUBDFs) > 0 {
			optionBlock = fmt.Sprintf(
				"    # geforce-sriov: hybrid/multi-GPU X11 topology (%s); ProbeAllGpus=false and PrimaryGPU are omitted\n"+
					"    # so the primary iGPU and allowed NVIDIA display GPUs remain active (isolated by nvidia-drm gpu_allow).\n",
				strings.Join(opts.DisplayGPUBDFs, ", "),
			)
		} else {
			optionBlock = "" +
				"    # geforce-sriov: hybrid/multi-GPU X11 topology detected; ProbeAllGpus=false and PrimaryGPU are omitted\n" +
				"    # so the primary iGPU and allowed NVIDIA display GPUs remain active (isolated by nvidia-drm gpu_allow).\n"
		}
	}

	var b strings.Builder
	b.WriteString(header)
	found := false
	lines := strings.Split(string(nvidiaConf), "\n")
	for idx, raw := range lines {
		if idx == len(lines)-1 && raw == "" {
			break
		}
		trimmed := strings.TrimSpace(strings.TrimSuffix(raw, "\r"))
		if !found && trimmed == "EndSection" {
			b.WriteString(optionBlock)
			found = true
		}
		b.WriteString(raw)
		b.WriteByte('\n')
	}
	if !found {
		return nil, fmt.Errorf("nvidia-drm-outputclass.conf missing EndSection")
	}
	return []byte(b.String()), nil
}

// detectOutputClassOptions inspects PCI display devices in sysfs to detect a
// hybrid iGPU (non-NVIDIA boot_vga=1) + NVIDIA dGPU topology so X11 does not
// blindly suppress the non-boot NVIDIA GPU or hijack the primary iGPU.
func detectOutputClassOptions(h sys.Host) OutputClassOptions {
	if h == nil {
		return OutputClassOptions{}
	}
	entries, err := h.ReadDir(h.RootPath("sys", "bus", "pci", "devices"))
	if err != nil {
		return OutputClassOptions{}
	}
	hasNonNVIDIABootVGA := false
	hasNVIDIADisplay := false
	for _, de := range entries {
		devDir := h.RootPath("sys", "bus", "pci", "devices", de.Name())
		classRaw, err := h.ReadFile(filepath.Join(devDir, "class"))
		if err != nil {
			continue
		}
		cls := strings.ToLower(strings.TrimSpace(string(classRaw)))
		if !strings.HasPrefix(cls, "0x03") {
			continue
		}
		vendorRaw, err := h.ReadFile(filepath.Join(devDir, "vendor"))
		if err != nil {
			continue
		}
		vendor := strings.ToLower(strings.TrimSpace(string(vendorRaw)))
		if vendor == "0x10de" {
			hasNVIDIADisplay = true
			continue
		}
		if bvRaw, err := h.ReadFile(filepath.Join(devDir, "boot_vga")); err == nil && strings.TrimSpace(string(bvRaw)) == "1" {
			hasNonNVIDIABootVGA = true
		}
	}
	if hasNonNVIDIABootVGA && hasNVIDIADisplay {
		return OutputClassOptions{HybridIGPU: true}
	}
	return OutputClassOptions{}
}

func driverMajorBranch(ver string) string {
	ver = strings.TrimSpace(ver)
	major, _, ok := strings.Cut(ver, ".")
	if !ok || major == "" {
		return ""
	}
	for _, r := range major {
		if r < '0' || r > '9' {
			return ""
		}
	}
	return major
}

func sameMajorBranch(a, b string) bool {
	ma := driverMajorBranch(a)
	mb := driverMajorBranch(b)
	return ma != "" && ma == mb
}

func isDriverVersionSuffix(ver string) bool {
	return driverMajorBranch(ver) != "" && strings.Count(ver, ".") >= 1
}

func inferGuestDriverVersion(h sys.Host, extractDir string) string {
	entries, err := h.ReadDir(extractDir)
	if err != nil {
		return ""
	}
	for _, pfx := range []string{"libcuda.so.", "libGLX_nvidia.so.", "libEGL_nvidia.so.", "libnvidia-glcore.so."} {
		for _, de := range entries {
			if de.IsDir() || !strings.HasPrefix(de.Name(), pfx) {
				continue
			}
			ver := strings.TrimPrefix(de.Name(), pfx)
			if isDriverVersionSuffix(ver) {
				return ver
			}
		}
	}
	return ""
}

// detectHostDriverVersion discovers the installed host vGPU driver version
// matching guestVer's major branch (from libnvidia-ml.so.<ver>, driver-build,
// or /proc/driver/nvidia/version) so version-split companion libraries align
// with NVML / nvidia-container-toolkit / CDI.
func detectHostDriverVersion(h sys.Host, libDir, guestVer string) string {
	if h == nil {
		return ""
	}
	matchesBranch := func(ver string) bool {
		if !isDriverVersionSuffix(ver) {
			return false
		}
		if guestVer == "" {
			return true
		}
		return sameMajorBranch(ver, guestVer)
	}

	// 1. Check host 64-bit libnvidia-ml.so.<ver> (the exact version NVML reports).
	if libDir != "" {
		fullLibDir := h.RootPath(strings.TrimPrefix(libDir, "/"))
		so1 := filepath.Join(fullLibDir, "libnvidia-ml.so.1")
		if resolved, ok := resolveLibCUDATarget(h, so1); ok {
			base := filepath.Base(resolved)
			if ver, cut := strings.CutPrefix(base, "libnvidia-ml.so."); cut && matchesBranch(ver) {
				return ver
			}
		}
		if entries, err := h.ReadDir(fullLibDir); err == nil {
			var cands []string
			for _, de := range entries {
				name := de.Name()
				ver, cut := strings.CutPrefix(name, "libnvidia-ml.so.")
				if !cut || !matchesBranch(ver) {
					continue
				}
				if lfi, err := h.Lstat(filepath.Join(fullLibDir, name)); err == nil && lfi.Mode().IsRegular() {
					cands = append(cands, ver)
				}
			}
			if len(cands) > 0 {
				sort.Slice(cands, func(i, j int) bool {
					return bundle.CompareVersions(cands[i], cands[j]) < 0
				})
				return cands[len(cands)-1]
			}
		}
	}

	// 2. Check /var/lib/geforce-sriov/driver-build written by driver.Prepare().
	if data, err := h.ReadFile(h.RootPath(strings.TrimPrefix(config.DriverBuildPath, "/"))); err == nil {
		if rec, perr := config.ParseBuildRecord(data); perr == nil && matchesBranch(rec.DriverVersion) {
			return strings.TrimSpace(rec.DriverVersion)
		}
	}

	// 3. Fallback to /proc/driver/nvidia/version if the host module is loaded.
	if data, err := h.ReadFile(h.RootPath("proc", "driver", "nvidia", "version")); err == nil {
		for _, line := range strings.Split(string(data), "\n") {
			if idx := strings.Index(line, "Kernel Module"); idx >= 0 {
				fields := strings.Fields(line[idx+len("Kernel Module"):])
				if len(fields) > 0 && matchesBranch(fields[0]) {
					return fields[0]
				}
			}
		}
	}
	return ""
}

// filterVulkanLayersWithoutCUDA strips VK_LAYER_NV_present (which links
// libcuda.so.1 via DT_NEEDED) from nvidia_layers.json when host CUDA is off.
// Returns (renderedJSON, true) if at least one layer remains, or (nil, false)
// if the file should be omitted altogether.
func filterVulkanLayersWithoutCUDA(raw []byte) ([]byte, bool) {
	isPresentLayer := func(obj map[string]any) bool {
		if name, ok := obj["name"].(string); ok && name == "VK_LAYER_NV_present" {
			return true
		}
		if lp, ok := obj["library_path"].(string); ok && strings.HasPrefix(filepath.Base(lp), "libnvidia-present") {
			return true
		}
		return false
	}

	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		if strings.Contains(string(raw), "VK_LAYER_NV_present") || strings.Contains(string(raw), "libnvidia-present") {
			return nil, false
		}
		return raw, true
	}

	if layersRaw, ok := doc["layers"].([]any); ok {
		kept := make([]any, 0, len(layersRaw))
		for _, item := range layersRaw {
			if m, ok := item.(map[string]any); ok && isPresentLayer(m) {
				continue
			}
			kept = append(kept, item)
		}
		if len(kept) == 0 {
			return nil, false
		}
		doc["layers"] = kept
		out, err := json.MarshalIndent(doc, "", "    ")
		if err != nil {
			return nil, false
		}
		return append(out, '\n'), true
	}

	if layerObj, ok := doc["layer"].(map[string]any); ok {
		if isPresentLayer(layerObj) {
			return nil, false
		}
	}
	return raw, true
}

// hasSystemOpenCLLoader reports whether a system/distro OpenCL ICD loader
// (such as ocl-icd-libopencl1) already exists in dstLibDir outside our own
// nvlibs-manifest.
func hasSystemOpenCLLoader(h sys.Host, dstLibDir string, manifest []nvlibRecord) bool {
	if h == nil || dstLibDir == "" {
		return false
	}
	for _, name := range []string{"libOpenCL.so.1", "libOpenCL.so.1.0.0", "libOpenCL.so.1.0"} {
		logical := filepath.Join(dstLibDir, name)
		if isOwnedInNVManifest(manifest, logical) {
			continue
		}
		if _, err := h.Lstat(h.RootPath(strings.TrimPrefix(logical, "/"))); err == nil {
			return true
		}
	}
	return false
}

// isUsrLib64SymlinkToUsrLib reports whether /usr/lib64 is a symlink to /usr/lib
// (Arch Linux, CachyOS, EndeavourOS, Manjaro). Returns false on Fedora/RHEL
// where /usr/lib64 is a distinct real directory.
func isUsrLib64SymlinkToUsrLib(h sys.Host) bool {
	if h == nil {
		return false
	}
	usrLib64 := h.RootPath("usr", "lib64")
	usrLib := h.RootPath("usr", "lib")
	fiLib, err := h.Stat(usrLib)
	if err != nil || !fiLib.IsDir() {
		return false
	}
	if target, lerr := h.Readlink(usrLib64); lerr == nil {
		clean := filepath.Clean(target)
		if clean == "lib" || clean == "/usr/lib" || strings.HasSuffix(clean, "/usr/lib") {
			return true
		}
	}
	if lfi, lerr := h.Lstat(usrLib64); lerr == nil && lfi.Mode()&fs.ModeSymlink != 0 {
		real64, err1 := h.Realpath(usrLib64)
		realLib, err2 := h.Realpath(usrLib)
		if err1 == nil && err2 == nil && real64 == realLib {
			return true
		}
	}
	return false
}

func canonicalLibDir(h sys.Host, cand string) string {
	if cand == "/usr/lib64" && isUsrLib64SymlinkToUsrLib(h) {
		return "/usr/lib"
	}
	return cand
}

// DetectLibDir selects the host 64-bit library directory in the same priority
// order as NVIDIA's installer: /usr/lib/x86_64-linux-gnu, /usr/lib64, /usr/lib.
// Filters ldconfig -p strictly to 64-bit x86-64 entries and resolves usrmerge
// /lib64 -> /usr/lib64 (Fedora/RHEL) and Arch /usr/lib64 -> /usr/lib symlinks
// so 32-bit multilib /usr/lib is never mis-selected as the 64-bit libdir and
// Arch /usr/lib64 symlinks are always canonicalized to /usr/lib.
func DetectLibDir(ctx context.Context, h sys.Host) (string, error) {
	candidates := []string{"/usr/lib/x86_64-linux-gnu", "/usr/lib64", "/usr/lib"}
	usrLib64IsUsrLib := isUsrLib64SymlinkToUsrLib(h)
	var ldOut string
	if res, err := h.Run(ctx, "ldconfig", "-p"); err == nil && res.ExitCode == 0 {
		ldOut = res.Stdout
	}
	if ldOut != "" {
		hasX64Tag := strings.Contains(ldOut, "x86-64") || strings.Contains(ldOut, "64bit")
		lib64TargetDir := ""
		if realLib64, err := h.Realpath(h.RootPath("lib64")); err == nil {
			if realUsrLib, err2 := h.Realpath(h.RootPath("usr", "lib")); err2 == nil && realLib64 == realUsrLib && usrLib64IsUsrLib {
				lib64TargetDir = "/usr/lib"
			} else if realUsrLib64, err2 := h.Realpath(h.RootPath("usr", "lib64")); err2 == nil && realLib64 == realUsrLib64 {
				lib64TargetDir = canonicalLibDir(h, "/usr/lib64")
			}
		} else if target, err := h.Readlink(h.RootPath("lib64")); err == nil {
			switch filepath.Clean(target) {
			case "usr/lib", "/usr/lib":
				lib64TargetDir = "/usr/lib"
			case "usr/lib64", "/usr/lib64":
				lib64TargetDir = canonicalLibDir(h, "/usr/lib64")
			}
		}

		ldDirs := make(map[string]bool)
		for _, raw := range strings.Split(ldOut, "\n") {
			line := strings.TrimSpace(raw)
			if line == "" {
				continue
			}
			left, right, ok := strings.Cut(line, "=>")
			if !ok {
				continue
			}
			if hasX64Tag && !strings.Contains(left, "x86-64") && !strings.Contains(left, "64bit") {
				continue
			}
			p := strings.TrimSpace(right)
			if p == "" {
				continue
			}
			if strings.HasPrefix(p, "/lib64/") && lib64TargetDir != "" {
				p = lib64TargetDir + strings.TrimPrefix(p, "/lib64")
			}
			dir := canonicalLibDir(h, filepath.Dir(p))
			ldDirs[dir] = true
		}
		for _, cand := range candidates {
			canon := canonicalLibDir(h, cand)
			full := h.RootPath(strings.TrimPrefix(canon, "/"))
			fi, err := h.Stat(full)
			if err != nil || !fi.IsDir() {
				continue
			}
			if ldDirs[canon] {
				return canon, nil
			}
		}
	}
	for _, cand := range candidates {
		canon := canonicalLibDir(h, cand)
		full := h.RootPath(strings.TrimPrefix(canon, "/"))
		fi, err := h.Stat(full)
		if err != nil || !fi.IsDir() {
			continue
		}
		return canon, nil
	}
	return "", fmt.Errorf("no 64-bit library directory found (%s)", strings.Join(candidates, ", "))
}

// detectHostLibDir32 detects the host 32-bit compatibility library directory
// matching the host distribution's multilib layout. Returns "" when 32-bit
// multilib is absent (for example headless Proxmox VE without i386 multiarch
// or Fedora without glibc.i686) so ./32/ libraries are skipped cleanly.
func detectHostLibDir32(h sys.Host, libDir64 string) string {
	if h == nil {
		return ""
	}
	isDir := func(logical string) bool {
		fi, err := h.Stat(h.RootPath(strings.TrimPrefix(logical, "/")))
		return err == nil && fi.IsDir()
	}
	hasGlibc32 := func(logicalDir string) bool {
		for _, marker := range []string{"libc.so.6", "ld-linux.so.2"} {
			if _, err := h.Stat(h.RootPath(strings.TrimPrefix(filepath.Join(logicalDir, marker), "/"))); err == nil {
				return true
			}
		}
		return false
	}
	hasSharedLib := func(logicalDir string) bool {
		entries, err := h.ReadDir(h.RootPath(strings.TrimPrefix(logicalDir, "/")))
		if err != nil {
			return false
		}
		for _, de := range entries {
			if de.IsDir() {
				continue
			}
			if strings.Contains(de.Name(), ".so") {
				return true
			}
		}
		return false
	}

	// 1. Debian / Ubuntu / Proxmox multiarch: /usr/lib/i386-linux-gnu with 32-bit glibc.
	const deb32 = "/usr/lib/i386-linux-gnu"
	if libDir64 != deb32 && isDir(deb32) && hasGlibc32(deb32) {
		return deb32
	}

	// 2. Arch / CachyOS multilib: /usr/lib32 with 32-bit glibc or existing libraries.
	const arch32 = "/usr/lib32"
	if libDir64 != arch32 && isDir(arch32) && (hasGlibc32(arch32) || hasSharedLib(arch32)) {
		return arch32
	}

	// 3. Fedora / RHEL / openSUSE (/usr/lib64 hosts): /usr/lib ONLY when
	//    libDir64 is /usr/lib64 and 32-bit glibc (/usr/lib/libc.so.6) exists.
	const fedora32 = "/usr/lib"
	if libDir64 == "/usr/lib64" && isDir(fedora32) && hasGlibc32(fedora32) {
		return fedora32
	}

	return ""
}

// DetectXorgModulesDir selects the host Xorg modules directory. On Fedora/RHEL
// (where 64-bit libraries live in a real /usr/lib64 directory), Xorg loads
// drivers and extensions from /usr/lib64/xorg/modules; on Debian/Ubuntu and
// Arch Linux (where /usr/lib64 is a symlink to /usr/lib), it returns
// /usr/lib/xorg/modules.
func DetectXorgModulesDir(h sys.Host, libDir string) string {
	const lib64Xorg = "/usr/lib64/xorg/modules"
	if isUsrLib64SymlinkToUsrLib(h) {
		return xorgModulesDir
	}
	if libDir == "/usr/lib64" {
		return lib64Xorg
	}
	if h != nil {
		if fi, err := h.Stat(h.RootPath(strings.TrimPrefix(lib64Xorg, "/"))); err == nil && fi.IsDir() {
			return lib64Xorg
		}
	}
	return xorgModulesDir
}

type nvlibRecord struct {
	Kind string // "f" file, "l" link, "v" dpkg-divert, "b" backup, "d" created directory
	Meta string // sha256, link target, dpkg package, or "created"
	Path string
}

// SyncHostLibs installs or removes the curated host CUDA and/or host desktop
// libraries from the Linux guest .run package, tracking diversions/backups for
// clean rollback.
func SyncHostLibs(ctx context.Context, h sys.Host, opts NVLibsOptions) (*NVLibsResult, error) {
	res := &NVLibsResult{}
	if !opts.HostCUDA && !opts.HostDesktop {
		if err := RestoreHostLibs(ctx, h, res); err != nil {
			res.Warnings = append(res.Warnings, err.Error())
		}
		return res, nil
	}

	libDir, err := DetectLibDir(ctx, h)
	if err != nil {
		return nil, err
	}
	libDir32 := detectHostLibDir32(h, libDir)

	extractDir := opts.ExtractedDir
	cleanupExtract := false
	if extractDir == "" {
		if opts.LinuxGuestRun == "" {
			return nil, fmt.Errorf("Linux guest driver package is required for host CUDA/desktop libraries")
		}
		extractDir = filepath.Join(h.RootPath(strings.TrimPrefix(config.StateDir, "/")), "tmp-nvlibs-extract")
		_ = h.RemoveAll(extractDir)
		runRes, err := h.Run(ctx, "sh", opts.LinuxGuestRun, "--extract-only", "--target", extractDir)
		if err != nil || runRes.ExitCode != 0 {
			return nil, fmt.Errorf("extract %s failed: %v (%s)", opts.LinuxGuestRun, err, strings.TrimSpace(runRes.Stderr))
		}
		cleanupExtract = true
	}
	if cleanupExtract {
		defer func() { _ = h.RemoveAll(extractDir) }()
	}

	compat32Dir := ""
	cand32 := filepath.Join(extractDir, "32")
	hasArchive32 := false
	if fi, err := h.Stat(cand32); err == nil && fi.IsDir() {
		hasArchive32 = true
		if libDir32 != "" {
			compat32Dir = cand32
		}
	}
	if opts.HostDesktop && libDir32 == "" && hasArchive32 {
		res.Warnings = append(res.Warnings,
			"32-bit multilib not detected; skipped 32-bit compatibility libraries (required for Steam/Proton). After enabling 32-bit multilib (e.g. dpkg --add-architecture i386 + libc6:i386, glibc.i686, or multilib/lib32-glibc), re-run 'sudo geforce-sriov setup --skip-driver' to sync 32-bit libraries.")
	}

	guestVer := strings.TrimSpace(opts.DriverVersion)
	if guestVer == "" {
		guestVer = inferGuestDriverVersion(h, extractDir)
	}
	hostVer := strings.TrimSpace(opts.HostDriverVersion)
	if hostVer == "" {
		hostVer = detectHostDriverVersion(h, libDir, guestVer)
	}
	alignVer := hostVer != "" && guestVer != "" && hostVer != guestVer
	alignLibName := func(name string) (installedName string, needCompatLink bool) {
		if alignVer && strings.HasSuffix(name, ".so."+guestVer) {
			return strings.TrimSuffix(name, ".so."+guestVer) + ".so." + hostVer, true
		}
		return name, false
	}

	manifest, _ := loadNVLibsManifest(h)
	installedFiles, _ := loadGlobalManifest(h)

	type installOp struct {
		phase   int // 0=libs/xorg, 1=xconf, 2=egl/gbm (X-safe order!)
		srcPath string
		dstPath string // logical absolute path (before h.RootPath)
		content []byte // non-nil for rendered xconf
		linkTo  string // non-empty for symlink
		perm    uint32
	}

	var ops []installOp
	seenDst := make(map[string]bool)
	addOp := func(op installOp) {
		if seenDst[op.dstPath] {
			return
		}
		base := filepath.Base(op.dstPath)
		for protected := range NeverOverwriteHostFiles {
			if base == protected || strings.HasPrefix(base, protected+".") {
				// Host vgpu-kvm packages ship 64-bit libnvidia-ml.so only (no 32-bit libs).
				// Allow 32-bit libnvidia-ml.so* strictly inside libDir32.
				if protected == "libnvidia-ml.so" && libDir32 != "" && libDir32 != libDir && filepath.Dir(op.dstPath) == libDir32 {
					continue
				}
				return
			}
		}
		seenDst[op.dstPath] = true
		ops = append(ops, op)
	}

	// Helper to queue matching versioned shared libraries from srcDir into dstLibDir.
	queueLibs := func(srcDir, dstLibDir string, prefixes []string) {
		entries, err := h.ReadDir(srcDir)
		if err != nil {
			return
		}
		for _, pfx := range prefixes {
			soPrefix := pfx + ".so."
			hasVersioned := false
			for _, de := range entries {
				n := de.Name()
				if !de.IsDir() && strings.HasPrefix(n, soPrefix) &&
					n != pfx+".so.0" && n != pfx+".so.1" && n != pfx+".so.2" && n != pfx+".so.4" {
					hasVersioned = true
					break
				}
			}
			for _, de := range entries {
				name := de.Name()
				if de.IsDir() || !strings.HasPrefix(name, soPrefix) {
					continue
				}
				if name == pfx+".so.0" || name == pfx+".so.1" || name == pfx+".so.2" || name == pfx+".so.4" {
					isSymlink := de.Type()&fs.ModeSymlink != 0
					if !isSymlink {
						if lfi, lerr := h.Lstat(filepath.Join(srcDir, name)); lerr == nil && lfi.Mode()&fs.ModeSymlink != 0 {
							isSymlink = true
						}
					}
					if isSymlink || hasVersioned {
						continue
					}
				}
				subDir := dstLibDir
				if pfx == "libvdpau_nvidia" {
					subDir = filepath.Join(dstLibDir, "vdpau")
				}
				src := filepath.Join(srcDir, name)
				installedName, needCompatLink := alignLibName(name)
				dst := filepath.Join(subDir, installedName)
				addOp(installOp{phase: 0, srcPath: src, dstPath: dst, perm: 0o755})
				if needCompatLink {
					addOp(installOp{phase: 0, dstPath: filepath.Join(subDir, name), linkTo: installedName})
				}
				// Create standard SONAME and unversioned symlinks matching NVIDIA's .manifest.
				switch pfx {
				case "libcuda", "libnvidia-ptxjitcompiler", "libnvcuvid", "libnvidia-encode",
					"libnvidia-opticalflow", "libnvidia-sandboxutils", "libnvidia-allocator",
					"libnvidia-cfg", "libnvidia-fbc", "libnvidia-ml":
					so1 := pfx + ".so.1"
					addOp(installOp{phase: 0, dstPath: filepath.Join(subDir, so1), linkTo: installedName})
					addOp(installOp{phase: 0, dstPath: filepath.Join(subDir, pfx+".so"), linkTo: so1})
				case "libnvidia-nvvm", "libnvidia-nvvm70":
					so4 := pfx + ".so.4"
					addOp(installOp{phase: 0, dstPath: filepath.Join(subDir, so4), linkTo: installedName})
					addOp(installOp{phase: 0, dstPath: filepath.Join(subDir, pfx+".so"), linkTo: so4})
				case "libcudadebugger", "libnvidia-opencl", "libnvoptix",
					"libGLESv1_CM_nvidia", "libnvidia-vksc-core",
					"libnvidia-tileiras", "libnvidia-ngx",
					"libnvidia-egl-gbm", "libnvidia-egl-wayland", "libnvidia-egl-wayland2",
					"libnvidia-egl-xcb", "libnvidia-egl-xlib":
					addOp(installOp{phase: 0, dstPath: filepath.Join(subDir, pfx+".so.1"), linkTo: installedName})
				case "libvdpau_nvidia":
					addOp(installOp{phase: 0, dstPath: filepath.Join(subDir, pfx+".so.1"), linkTo: installedName})
					addOp(installOp{phase: 0, dstPath: filepath.Join(dstLibDir, "libvdpau_nvidia.so"), linkTo: filepath.Join("vdpau", installedName)})
				case "libEGL_nvidia":
					addOp(installOp{phase: 0, dstPath: filepath.Join(subDir, pfx+".so.0"), linkTo: installedName})
				case "libGLX_nvidia":
					so0 := pfx + ".so.0"
					addOp(installOp{phase: 0, dstPath: filepath.Join(subDir, so0), linkTo: installedName})
					addOp(installOp{phase: 0, dstPath: filepath.Join(subDir, "libGLX_indirect.so.0"), linkTo: so0})
				case "libGLESv2_nvidia":
					addOp(installOp{phase: 0, dstPath: filepath.Join(subDir, pfx+".so.2"), linkTo: installedName})
				}
			}
		}
	}

	queueOpenCLFallback := func(srcDir, dstLibDir string) {
		if hasSystemOpenCLLoader(h, dstLibDir, manifest) {
			return
		}
		entries, err := h.ReadDir(srcDir)
		if err != nil {
			return
		}
		for _, de := range entries {
			name := de.Name()
			if de.IsDir() || !strings.HasPrefix(name, "libOpenCL.so.") {
				continue
			}
			if name == "libOpenCL.so.1" || name == "libOpenCL.so.1.0" {
				continue
			}
			addOp(installOp{phase: 0, srcPath: filepath.Join(srcDir, name), dstPath: filepath.Join(dstLibDir, name), perm: 0o755})
			addOp(installOp{phase: 0, dstPath: filepath.Join(dstLibDir, "libOpenCL.so.1.0"), linkTo: name})
			addOp(installOp{phase: 0, dstPath: filepath.Join(dstLibDir, "libOpenCL.so.1"), linkTo: "libOpenCL.so.1.0"})
			addOp(installOp{phase: 0, dstPath: filepath.Join(dstLibDir, "libOpenCL.so"), linkTo: "libOpenCL.so.1"})
			break
		}
	}

	// NVIDIA application profiles (shared by host CUDA and host desktop when present).
	if entries, err := h.ReadDir(extractDir); err == nil {
		for _, de := range entries {
			name := de.Name()
			if de.IsDir() || !strings.HasPrefix(name, "nvidia-application-profiles-") {
				continue
			}
			if strings.HasSuffix(name, "-rc") || strings.HasSuffix(name, "-key-documentation") {
				addOp(installOp{
					phase:   0,
					srcPath: filepath.Join(extractDir, name),
					dstPath: filepath.Join(nvidiaShareDir, name),
					perm:    0o644,
				})
			}
		}
	}

	if opts.HostCUDA {
		queueLibs(extractDir, libDir, HostCUDALibs)
		queueOpenCLFallback(extractDir, libDir)
		if compat32Dir != "" {
			queueLibs(compat32Dir, libDir32, HostCUDALibs)
			queueLibs(compat32Dir, libDir32, []string{"libnvidia-ml"})
			queueOpenCLFallback(compat32Dir, libDir32)
		}
		oclSrc := filepath.Join(extractDir, "nvidia.icd")
		if _, err := h.Stat(oclSrc); err == nil {
			addOp(installOp{phase: 0, srcPath: oclSrc, dstPath: filepath.Join(openclICDDir, "nvidia.icd"), perm: 0o644})
		}
		optixSrc := filepath.Join(extractDir, "nvoptix.bin")
		if _, err := h.Stat(optixSrc); err == nil {
			addOp(installOp{phase: 0, srcPath: optixSrc, dstPath: filepath.Join(nvidiaShareDir, "nvoptix.bin"), perm: 0o644})
		}
		for _, bin := range HostCUDAUtilities {
			binSrc := filepath.Join(extractDir, bin)
			if _, err := h.Stat(binSrc); err == nil {
				addOp(installOp{phase: 0, srcPath: binSrc, dstPath: filepath.Join(utilityBinDir, bin), perm: 0o755})
			}
		}
	}

	wineDir := filepath.Join(libDir, "nvidia", "wine")
	nvidiaSubDir := filepath.Join(libDir, "nvidia")

	if opts.HostDesktop {
		desktopExtras := HostDesktopExtraLibs
		if !opts.HostCUDA {
			// libnvidia-present.so hard-links libcuda.so.1 (DT_NEEDED); omit when host CUDA is off.
			desktopExtras = make([]string, 0, len(HostDesktopExtraLibs))
			for _, pfx := range HostDesktopExtraLibs {
				if pfx == "libnvidia-present" {
					continue
				}
				desktopExtras = append(desktopExtras, pfx)
			}
		}
		queueLibs(extractDir, libDir, HostDesktopRequiredLibs)
		queueLibs(extractDir, libDir, desktopExtras)
		if compat32Dir != "" {
			queueLibs(compat32Dir, libDir32, HostDesktopRequiredLibs)
			queueLibs(compat32Dir, libDir32, desktopExtras)
			queueLibs(compat32Dir, libDir32, []string{"libnvidia-ml"})
		}

		// Desktop utilities (nvidia-settings, nvidia-xconfig, nvidia-ngx-updater).
		for _, bin := range HostDesktopUtilities {
			binSrc := filepath.Join(extractDir, bin)
			if fi, err := h.Stat(binSrc); err == nil && !fi.IsDir() {
				addOp(installOp{phase: 0, srcPath: binSrc, dstPath: filepath.Join(utilityBinDir, bin), perm: 0o755})
			}
		}

		// Wine / Proton NGX DLLs into <libDir64>/nvidia/wine/ (WINE_LIB in .manifest).
		for _, rel := range HostDesktopWineLibs {
			src := filepath.Join(extractDir, rel)
			if fi, err := h.Stat(src); err == nil && !fi.IsDir() {
				addOp(installOp{
					phase:   0,
					srcPath: src,
					dstPath: filepath.Join(wineDir, filepath.Base(rel)),
					perm:    0o755,
				})
			}
		}

		// Phase 0: Xorg modules + Vulkan ICD/implicit layers.
		xorgModDir := DetectXorgModulesDir(h, libDir)
		entries, _ := h.ReadDir(extractDir)
		for _, mod := range HostDesktopXorgModules {
			sub := "drivers"
			if strings.HasPrefix(mod, "libglxserver") {
				sub = "extensions"
			}
			src := filepath.Join(extractDir, mod)
			if _, err := h.Stat(src); err == nil {
				addOp(installOp{phase: 0, srcPath: src, dstPath: filepath.Join(xorgModDir, sub, mod), perm: 0o755})
				continue
			}
			// NVIDIA ships versioned libglxserver_nvidia.so.<ver> with an unversioned symlink.
			prefix := mod + "."
			for _, de := range entries {
				name := de.Name()
				if strings.HasPrefix(name, prefix) {
					installedName, needCompatLink := alignLibName(name)
					addOp(installOp{phase: 0, srcPath: filepath.Join(extractDir, name), dstPath: filepath.Join(xorgModDir, sub, installedName), perm: 0o755})
					if needCompatLink {
						addOp(installOp{phase: 0, dstPath: filepath.Join(xorgModDir, sub, name), linkTo: installedName})
					}
					addOp(installOp{phase: 0, dstPath: filepath.Join(xorgModDir, sub, mod), linkTo: installedName})
					break
				}
			}
		}
		vkSrc := filepath.Join(extractDir, "nvidia_icd.json")
		if _, err := h.Stat(vkSrc); err == nil {
			addOp(installOp{phase: 0, srcPath: vkSrc, dstPath: filepath.Join(vulkanICDDir, "nvidia_icd.json"), perm: 0o644})
		}
		vkLayerSrc := filepath.Join(extractDir, "nvidia_layers.json")
		if rawLayers, err := h.ReadFile(vkLayerSrc); err == nil {
			if opts.HostCUDA {
				addOp(installOp{phase: 0, srcPath: vkLayerSrc, dstPath: filepath.Join(vulkanImplicitLayerDir, "nvidia_layers.json"), perm: 0o644})
			} else if filtered, keep := filterVulkanLayersWithoutCUDA(rawLayers); keep {
				addOp(installOp{phase: 0, dstPath: filepath.Join(vulkanImplicitLayerDir, "nvidia_layers.json"), content: filtered, perm: 0o644})
			}
		}

		// Phase 1: nvidia-drm-outputclass.conf scoped to display topology (before EGL!).
		xconfSrc := filepath.Join(extractDir, xorgConfName)
		if raw, err := h.ReadFile(xconfSrc); err == nil {
			outOpts := detectOutputClassOptions(h)
			if opts.OutputClass != nil {
				outOpts = *opts.OutputClass
			}
			rendered, err := RenderOutputClassConfWithOptions(raw, outOpts)
			if err != nil {
				return nil, fmt.Errorf("render %s: %w", xorgConfName, err)
			}
			addOp(installOp{phase: 1, dstPath: filepath.Join(xorgConfDir, xorgConfName), content: rendered, perm: 0o644})
		}

		// Phase 2: EGL vendor/platform configs + GBM backend symlink (after Xorg & outputclass!).
		for _, cfgName := range HostDesktopEGLConfigs {
			src := filepath.Join(extractDir, cfgName)
			if _, err := h.Stat(src); err != nil {
				continue
			}
			destDir := eglPlatformDir
			if cfgName == "10_nvidia.json" {
				destDir = eglVendorDir
			}
			addOp(installOp{phase: 2, srcPath: src, dstPath: filepath.Join(destDir, cfgName), perm: 0o644})
		}
		// GBM backend link: <libDir>/gbm/nvidia-drm_gbm.so -> ../libnvidia-allocator.so.<ver>
		queueGBMLink := func(srcDir, dstLibDir string) {
			if entries, err := h.ReadDir(srcDir); err == nil {
				for _, de := range entries {
					if !de.IsDir() && strings.HasPrefix(de.Name(), "libnvidia-allocator.so.") {
						if de.Name() == "libnvidia-allocator.so.1" {
							continue
						}
						installedName, _ := alignLibName(de.Name())
						addOp(installOp{
							phase:   2,
							dstPath: filepath.Join(dstLibDir, "gbm", "nvidia-drm_gbm.so"),
							linkTo:  "../" + installedName,
						})
						break
					}
				}
			}
		}
		queueGBMLink(extractDir, libDir)
		if compat32Dir != "" {
			queueGBMLink(compat32Dir, libDir32)
		}
	}

	sort.SliceStable(ops, func(i, j int) bool {
		if ops[i].phase != ops[j].phase {
			return ops[i].phase < ops[j].phase
		}
		return ops[i].dstPath < ops[j].dstPath
	})

	manifestDirty := false
	defer func() {
		if manifestDirty {
			_ = saveNVLibsManifest(h, manifest)
			_ = saveGlobalManifest(h, installedFiles)
		}
	}()

	for _, op := range ops {
		fullDst := h.RootPath(strings.TrimPrefix(op.dstPath, "/"))
		var dirsToTrack []string
		if filepath.Dir(op.dstPath) == wineDir {
			for _, cand := range []string{nvidiaSubDir, wineDir} {
				if _, err := h.Lstat(h.RootPath(strings.TrimPrefix(cand, "/"))); err != nil {
					dirsToTrack = append(dirsToTrack, cand)
				}
			}
		}
		if err := h.MkdirAll(filepath.Dir(fullDst), 0o755); err != nil {
			res.Warnings = append(res.Warnings, fmt.Sprintf("mkdir %s: %v", filepath.Dir(fullDst), err))
			continue
		}
		for _, dirPath := range dirsToTrack {
			manifest = upsertNVRecord(manifest, nvlibRecord{Kind: "d", Meta: "created", Path: dirPath})
			manifestDirty = true
		}

		if !isOwnedInNVManifest(manifest, op.dstPath) {
			if _, err := h.Lstat(fullDst); err == nil {
				rec, err := setAsideExisting(ctx, h, op.dstPath, fullDst)
				if err != nil {
					res.Warnings = append(res.Warnings, fmt.Sprintf("set aside %s: %v", op.dstPath, err))
					continue
				}
				manifest = upsertNVRecord(manifest, rec)
				manifestDirty = true
				// Persist immediately after each dpkg-divert / backup move so an abrupt
				// crash or interrupt mid-loop never orphans diversions or backups.
				if serr := saveNVLibsManifest(h, manifest); serr != nil {
					return nil, fmt.Errorf("persist nvlibs manifest after set-aside %s: %w", op.dstPath, serr)
				}
			}
		}

		if op.linkTo != "" {
			if _, err := ensureSymlink(h, fullDst, op.linkTo); err != nil {
				res.Warnings = append(res.Warnings, fmt.Sprintf("symlink %s: %v", op.dstPath, err))
				continue
			}
			manifest = upsertNVRecord(manifest, nvlibRecord{Kind: "l", Meta: op.linkTo, Path: op.dstPath})
			installedFiles.Set(op.dstPath, "link:"+op.linkTo)
			manifestDirty = true
			res.Installed = append(res.Installed, op.dstPath)
			continue
		}

		var data []byte
		if op.content != nil {
			data = op.content
		} else {
			data, err = h.ReadFile(op.srcPath)
			if err != nil {
				res.Warnings = append(res.Warnings, fmt.Sprintf("read %s: %v", op.srcPath, err))
				continue
			}
		}
		perm := op.perm
		if perm == 0 {
			perm = 0o644
		}
		if err := h.AtomicWriteFile(fullDst, data, fs.FileMode(perm)); err != nil {
			res.Warnings = append(res.Warnings, fmt.Sprintf("write %s: %v", op.dstPath, err))
			continue
		}
		sum := sha256Hex(data)
		manifest = upsertNVRecord(manifest, nvlibRecord{Kind: "f", Meta: sum, Path: op.dstPath})
		installedFiles.Set(op.dstPath, sum)
		manifestDirty = true
		res.Installed = append(res.Installed, op.dstPath)
	}

	// Keep active set-aside records for legacy /etc/vulkan/* files suppressed
	// to prevent duplicate GPU enumeration while /usr/share/vulkan/* is active.
	companionSandboxListPath := filepath.Join(extractDir, "sandboxutils-filelist.json")
	_, hasCompanionSandboxList := h.Stat(companionSandboxListPath)
	pruneKeep := make(map[string]bool, len(seenDst)+3)
	for p := range seenDst {
		pruneKeep[p] = true
	}
	if hasCompanionSandboxList == nil {
		pruneKeep[SandboxUtilsFileListPath] = true
	}
	legacyVulkanPairs := [][2]string{
		{filepath.Join(vulkanICDDir, "nvidia_icd.json"), filepath.Join(legacyVulkanICDDir, "nvidia_icd.json")},
		{filepath.Join(vulkanImplicitLayerDir, "nvidia_layers.json"), filepath.Join(legacyVulkanImplicitLayerDir, "nvidia_layers.json")},
	}
	for _, pair := range legacyVulkanPairs {
		if seenDst[pair[0]] && hasAsideInNVManifest(manifest, pair[1]) && !isOwnedInNVManifest(manifest, pair[1]) {
			pruneKeep[pair[1]] = true
		}
	}

	manifest, pruned := pruneNVLibsEntries(ctx, h, manifest, &installedFiles, pruneKeep, res)

	// Synthesize /usr/share/nvidia/files.d/sandboxutils-filelist.json after ops
	// and pruning have converged on disk so nvidia-container-toolkit >= 1.17
	// (nvsandboxutils / CDI mode) sees the exact installed host-aligned libraries
	// alongside the original vgpu-kvm entries.
	if hasCompanionSandboxList == nil {
		xorgModDir := DetectXorgModulesDir(h, libDir)
		var sbErr error
		manifest, sbErr = syncSandboxUtilsFileList(
			ctx, h, companionSandboxListPath,
			alignVer, guestVer, hostVer,
			libDir, libDir32, xorgModDir,
			manifest, &installedFiles, res,
		)
		if sbErr != nil {
			return nil, sbErr
		}
		manifestDirty = true
	}

	// Remove or set aside any remaining duplicate /etc/vulkan/* copies so the
	// Khronos Vulkan loader never enumerates the same GPU twice.
	for _, pair := range legacyVulkanPairs {
		if !seenDst[pair[0]] {
			continue
		}
		legacyPath := pair[1]
		// Do not displace or delete a user-modified owned file that
		// pruneNVLibsEntries explicitly preserved.
		if isOwnedInNVManifest(manifest, legacyPath) {
			continue
		}
		fullLegacy := h.RootPath(strings.TrimPrefix(legacyPath, "/"))
		if _, err := h.Lstat(fullLegacy); err == nil {
			rec, err := setAsideExisting(ctx, h, legacyPath, fullLegacy)
			if err != nil {
				res.Warnings = append(res.Warnings, fmt.Sprintf("set aside duplicate %s: %v", legacyPath, err))
				continue
			}
			manifest = upsertNVRecord(manifest, rec)
			manifestDirty = true
			pruned = true
		}
	}

	if err := saveNVLibsManifest(h, manifest); err != nil {
		return nil, err
	}
	if err := saveGlobalManifest(h, installedFiles); err != nil {
		return nil, err
	}
	manifestDirty = false

	if len(res.Installed) > 0 || pruned {
		if ldRes, err := h.Run(ctx, "ldconfig"); err != nil || ldRes.ExitCode != 0 {
			res.Warnings = append(res.Warnings, "ldconfig failed; run `sudo ldconfig` so programs find NVIDIA libraries")
		}
	}
	return res, nil
}

// RestoreHostLibs removes all unchanged files installed by SyncHostLibs in
// reverse X-safe order (EGL/GBM first, then libs/Xorg, then outputclass last)
// and restores any dpkg-divert diversions or backups.
func RestoreHostLibs(ctx context.Context, h sys.Host, res *NVLibsResult) error {
	manifest, err := loadNVLibsManifest(h)
	if err != nil || len(manifest) == 0 {
		return nil
	}
	installedFiles, _ := loadGlobalManifest(h)

	remaining, changed := pruneNVLibsEntries(ctx, h, manifest, &installedFiles, nil, res)

	if err := saveNVLibsManifest(h, remaining); err != nil {
		return err
	}
	if err := saveGlobalManifest(h, installedFiles); err != nil {
		return err
	}
	if changed {
		_, _ = h.Run(ctx, "ldconfig")
	}
	return nil
}

// PruneDesktopHostLibs removes desktop-only files tracked in nvlibs-manifest
// (Vulkan ICD/layers, EGL/GBM configs, Xorg outputclass/modules, Wine NGX DLLs,
// and desktop-only libraries) while retaining host CUDA libraries and utilities.
func PruneDesktopHostLibs(ctx context.Context, h sys.Host, res *NVLibsResult) error {
	manifest, err := loadNVLibsManifest(h)
	if err != nil || len(manifest) == 0 {
		return nil
	}
	installedFiles, _ := loadGlobalManifest(h)

	keepPaths := make(map[string]bool)
	for _, r := range manifest {
		if r.Kind != "d" && isHostCUDAManifestPath(r.Path) {
			keepPaths[r.Path] = true
		}
	}

	remaining, changed := pruneNVLibsEntries(ctx, h, manifest, &installedFiles, keepPaths, res)
	remaining, sbChanged := refreshSandboxUtilsFileListAfterPrune(ctx, h, remaining, &installedFiles, res)
	changed = changed || sbChanged

	if err := saveNVLibsManifest(h, remaining); err != nil {
		return err
	}
	if err := saveGlobalManifest(h, installedFiles); err != nil {
		return err
	}
	if changed {
		_, _ = h.Run(ctx, "ldconfig")
	}
	return nil
}

// PruneCUDAHostLibs removes CUDA-only files tracked in nvlibs-manifest
// (libcuda, NVVM/PTXJIT, OpenCL ICD, MPS/persistenced utilities) while retaining
// desktop graphics libraries and shared desktop/CUDA runtime assets.
func PruneCUDAHostLibs(ctx context.Context, h sys.Host, res *NVLibsResult) error {
	manifest, err := loadNVLibsManifest(h)
	if err != nil || len(manifest) == 0 {
		return nil
	}
	installedFiles, _ := loadGlobalManifest(h)

	keepPaths := make(map[string]bool)
	omittedPaths := make(map[string]bool)
	layersFiltered := false
	for i := range manifest {
		r := manifest[i]
		base := filepath.Base(r.Path)
		if base == "libnvidia-present.so" || strings.HasPrefix(base, "libnvidia-present.so.") {
			continue
		}
		// When pruning host CUDA (and libnvidia-present.so), filter VK_LAYER_NV_present
		// out of any owned nvidia_layers.json so the Vulkan loader never tries to dlopen
		// the removed libnvidia-present.so. If no non-CUDA layers remain, omit the file
		// from keepPaths so pruneNVLibsEntries removes it and restores any backup.
		if r.Kind == "f" && base == "nvidia_layers.json" {
			full := h.RootPath(strings.TrimPrefix(r.Path, "/"))
			if raw, rerr := h.ReadFile(full); rerr == nil {
				curSum, serr := sys.FileSHA256(h, full)
				if serr == nil && curSum == r.Meta {
					filtered, keep := filterVulkanLayersWithoutCUDA(raw)
					if !keep {
						omittedPaths[r.Path] = true
						continue
					}
					if !bytes.Equal(filtered, raw) {
						if werr := h.AtomicWriteFile(full, filtered, 0o644); werr != nil {
							if res != nil {
								res.Warnings = append(res.Warnings, fmt.Sprintf("update %s without CUDA layer: %v", r.Path, werr))
							}
						} else if newSum, nerr := sys.FileSHA256(h, full); nerr == nil {
							manifest[i].Meta = newSum
							installedFiles.Set(r.Path, newSum)
							layersFiltered = true
						}
					}
				}
			}
			keepPaths[r.Path] = true
			continue
		}
		if r.Kind != "d" && (!isHostCUDAManifestPath(r.Path) || isHostDesktopSharedPath(r.Path)) {
			keepPaths[r.Path] = true
		}
	}
	for p := range omittedPaths {
		delete(keepPaths, p)
	}

	remaining, changed := pruneNVLibsEntries(ctx, h, manifest, &installedFiles, keepPaths, res)
	remaining, sbChanged := refreshSandboxUtilsFileListAfterPrune(ctx, h, remaining, &installedFiles, res)
	changed = changed || layersFiltered || sbChanged

	if err := saveNVLibsManifest(h, remaining); err != nil {
		return err
	}
	if err := saveGlobalManifest(h, installedFiles); err != nil {
		return err
	}
	if changed {
		_, _ = h.Run(ctx, "ldconfig")
	}
	return nil
}

func isHostDesktopSharedPath(p string) bool {
	if p == SandboxUtilsFileListPath {
		return true
	}
	base := filepath.Base(p)
	if base == "nvoptix.bin" || strings.HasPrefix(base, "nvidia-application-profiles-") {
		return true
	}
	if base == "libnvidia-ml.so" || strings.HasPrefix(base, "libnvidia-ml.so.") {
		return true
	}
	for _, u := range HostDesktopUtilities {
		if base == u {
			return true
		}
	}
	for _, list := range [][]string{HostDesktopRequiredLibs, HostDesktopExtraLibs} {
		for _, pfx := range list {
			if pfx == "libnvidia-present" {
				continue
			}
			if base == pfx+".so" || strings.HasPrefix(base, pfx+".so.") {
				return true
			}
		}
	}
	return false
}

func isHostCUDAManifestPath(p string) bool {
	if p == SandboxUtilsFileListPath {
		return true
	}
	base := filepath.Base(p)
	if base == "nvidia.icd" || base == "nvoptix.bin" || strings.HasPrefix(base, "nvidia-application-profiles-") {
		return true
	}
	if base == "libOpenCL.so" || strings.HasPrefix(base, "libOpenCL.so.") {
		return true
	}
	if base == "libnvidia-ml.so" || strings.HasPrefix(base, "libnvidia-ml.so.") {
		return true
	}
	for _, u := range HostCUDAUtilities {
		if base == u {
			return true
		}
	}
	for _, pfx := range HostCUDALibs {
		if base == pfx+".so" || strings.HasPrefix(base, pfx+".so.") {
			return true
		}
	}
	return false
}

func hasAsideInNVManifest(recs []nvlibRecord, p string) bool {
	for _, r := range recs {
		if (r.Kind == "b" || r.Kind == "v") && r.Path == p {
			return true
		}
	}
	return false
}

// pruneNVLibsEntries removes manifest-tracked files/symlinks not present in
// keepPaths (or all tracked entries when keepPaths is nil) in reverse X-safe
// order, restores any corresponding diversions/backups, and removes empty
// created directories that no longer have retained children.
func pruneNVLibsEntries(
	ctx context.Context,
	h sys.Host,
	manifest []nvlibRecord,
	installedFiles *config.Manifest,
	keepPaths map[string]bool,
	res *NVLibsResult,
) ([]nvlibRecord, bool) {
	var remaining, owned, asides, createdDirs []nvlibRecord
	for _, r := range manifest {
		if r.Kind == "d" {
			createdDirs = append(createdDirs, r)
			continue
		}
		if keepPaths != nil && keepPaths[r.Path] {
			remaining = append(remaining, r)
			continue
		}
		switch r.Kind {
		case "f", "l":
			owned = append(owned, r)
		default:
			asides = append(asides, r)
		}
	}

	// Reverse X-safe removal order: EGL/GBM (pass 0), libs/Xorg (pass 1), outputclass (pass 2).
	removePass := func(p string) int {
		if strings.HasPrefix(p, eglVendorDir+"/") || strings.HasPrefix(p, eglPlatformDir+"/") || strings.HasSuffix(p, "/nvidia-drm_gbm.so") {
			return 0
		}
		if filepath.Base(p) == xorgConfName {
			return 2
		}
		return 1
	}
	sort.SliceStable(owned, func(i, j int) bool {
		return removePass(owned[i].Path) < removePass(owned[j].Path)
	})

	changed := false
	for _, r := range owned {
		full := h.RootPath(strings.TrimPrefix(r.Path, "/"))
		if _, err := h.Lstat(full); err != nil {
			installedFiles.Remove(r.Path)
			continue
		}
		intact := false
		managedP2P := false
		if r.Kind == "f" {
			if sum, err := sys.FileSHA256(h, full); err == nil {
				if sum == r.Meta {
					intact = true
				} else if isManagedLibCUDACrossP2PPatch(h, r.Path, r.Meta, sum) {
					intact = true
					managedP2P = true
				}
			}
		} else if r.Kind == "l" {
			if target, err := h.Readlink(full); err == nil && target == r.Meta {
				intact = true
			}
		}
		if !intact {
			if res != nil {
				res.Warnings = append(res.Warnings, fmt.Sprintf("kept %s (changed since install)", r.Path))
			}
			remaining = append(remaining, r)
			continue
		}
		if err := h.Remove(full); err != nil {
			remaining = append(remaining, r)
			continue
		}
		if managedP2P {
			clearLibCUDACrossP2PBackup(h)
		}
		installedFiles.Remove(r.Path)
		changed = true
		if res != nil {
			res.Restored = append(res.Restored, r.Path)
		}
	}

	for _, r := range asides {
		full := h.RootPath(strings.TrimPrefix(r.Path, "/"))
		if _, err := h.Lstat(full); err == nil {
			// Original slot still occupied (e.g. modified file kept); keep backup/diversion.
			remaining = append(remaining, r)
			continue
		}
		if r.Kind == "v" {
			divRes, err := h.Run(ctx, "dpkg-divert", "--package", "geforce-sriov", "--rename", "--remove", r.Path)
			if err != nil || divRes.ExitCode != 0 {
				remaining = append(remaining, r)
				if res != nil {
					res.Warnings = append(res.Warnings, fmt.Sprintf("dpkg-divert --remove %s failed", r.Path))
				}
				continue
			}
			changed = true
		} else if r.Kind == "b" {
			backupPath := h.RootPath(strings.TrimPrefix(filepath.Join(config.BackupDir, r.Path), "/"))
			if err := moveFile(h, backupPath, full); err != nil {
				remaining = append(remaining, r)
				continue
			}
			changed = true
		}
	}

	// Remove empty directories created by SyncHostLibs (deepest first) unless still needed.
	sort.SliceStable(createdDirs, func(i, j int) bool {
		if len(createdDirs[i].Path) != len(createdDirs[j].Path) {
			return len(createdDirs[i].Path) > len(createdDirs[j].Path)
		}
		return createdDirs[i].Path > createdDirs[j].Path
	})
	for _, r := range createdDirs {
		prefix := r.Path + "/"
		hasRetainedChild := false
		for _, rem := range remaining {
			if strings.HasPrefix(rem.Path, prefix) {
				hasRetainedChild = true
				break
			}
		}
		if hasRetainedChild {
			remaining = append(remaining, r)
			continue
		}
		full := h.RootPath(strings.TrimPrefix(r.Path, "/"))
		entries, err := h.ReadDir(full)
		if err != nil {
			continue
		}
		if len(entries) == 0 {
			_ = h.Remove(full)
		}
	}

	return remaining, changed
}

func setAsideExisting(ctx context.Context, h sys.Host, logicalPath, fullPath string) (nvlibRecord, error) {
	// On Debian/Proxmox, divert package-owned files cleanly with dpkg-divert.
	if _, err := h.LookPath("dpkg-query"); err == nil {
		if _, err := h.LookPath("dpkg-divert"); err == nil {
			qRes, err := h.Run(ctx, "dpkg-query", "-S", logicalPath)
			if err == nil && qRes.ExitCode == 0 {
				pkg := parseDpkgOwner(qRes.Stdout, logicalPath)
				if pkg != "" {
					divertTo := filepath.Join(nvlibsDivertDir, logicalPath)
					fullDivert := h.RootPath(strings.TrimPrefix(divertTo, "/"))
					if err := h.MkdirAll(filepath.Dir(fullDivert), 0o755); err != nil {
						return nvlibRecord{}, err
					}
					dRes, err := h.Run(ctx, "dpkg-divert", "--package", "geforce-sriov", "--rename", "--divert", divertTo, logicalPath)
					if err == nil && dRes.ExitCode == 0 {
						return nvlibRecord{Kind: "v", Meta: pkg, Path: logicalPath}, nil
					}
				}
			}
		}
	}

	// Non-Debian (Fedora/Arch) or unpackaged file: move to /var/lib/geforce-sriov/backup/<path>.
	// Never overwrite an already-existing backup file on retry after a partial/crashed run!
	backupPath := h.RootPath(strings.TrimPrefix(filepath.Join(config.BackupDir, logicalPath), "/"))
	if err := h.MkdirAll(filepath.Dir(backupPath), 0o755); err != nil {
		return nvlibRecord{}, err
	}
	if _, berr := h.Lstat(backupPath); berr == nil {
		meta := ""
		if target, err := h.Readlink(backupPath); err == nil {
			meta = "link:" + target
		} else if sum, err := sys.FileSHA256(h, backupPath); err == nil {
			meta = sum
		}
		if err := h.Remove(fullPath); err != nil {
			return nvlibRecord{}, err
		}
		return nvlibRecord{Kind: "b", Meta: meta, Path: logicalPath}, nil
	}
	meta := ""
	if target, err := h.Readlink(fullPath); err == nil {
		meta = "link:" + target
	} else if sum, err := sys.FileSHA256(h, fullPath); err == nil {
		meta = sum
	}
	if err := moveFile(h, fullPath, backupPath); err != nil {
		return nvlibRecord{}, err
	}
	return nvlibRecord{Kind: "b", Meta: meta, Path: logicalPath}, nil
}

// moveFile renames src to dst, falling back to a copy + atomic write + remove
// (or symlink recreation) when src and dst reside on different filesystems
// (EXDEV, for example /usr and /var on separate mounts).
func moveFile(h sys.Host, src, dst string) error {
	if err := h.Rename(src, dst); err == nil || !errors.Is(err, syscall.EXDEV) {
		return err
	}
	if err := h.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	if target, err := h.Readlink(src); err == nil {
		_ = h.Remove(dst)
		if err := h.Symlink(target, dst); err != nil {
			return err
		}
		return h.Remove(src)
	}
	data, err := h.ReadFile(src)
	if err != nil {
		return err
	}
	perm := fs.FileMode(0o644)
	if fi, serr := h.Lstat(src); serr == nil && fi.Mode().Perm() != 0 {
		perm = fi.Mode().Perm()
	}
	if err := h.AtomicWriteFile(dst, data, perm); err != nil {
		return err
	}
	return h.Remove(src)
}

func parseDpkgOwner(out, wantPath string) string {
	for _, raw := range strings.Split(out, "\n") {
		line := strings.TrimSpace(raw)
		if strings.HasPrefix(line, "diversion by ") {
			continue
		}
		lhs, rhs, ok := strings.Cut(line, ": ")
		if !ok || strings.TrimSpace(rhs) != wantPath {
			continue
		}
		pkg := strings.TrimSpace(lhs)
		if idx := strings.IndexAny(pkg, ", "); idx >= 0 {
			pkg = pkg[:idx]
		}
		if pkg != "" {
			return pkg
		}
	}
	return ""
}

func isOwnedInNVManifest(recs []nvlibRecord, p string) bool {
	for _, r := range recs {
		if (r.Kind == "f" || r.Kind == "l") && r.Path == p {
			return true
		}
	}
	return false
}

func upsertNVRecord(recs []nvlibRecord, rec nvlibRecord) []nvlibRecord {
	isOwned := func(kind string) bool { return kind == "f" || kind == "l" }
	for i := range recs {
		if recs[i].Path == rec.Path && (recs[i].Kind == rec.Kind || (isOwned(recs[i].Kind) && isOwned(rec.Kind))) {
			recs[i].Kind = rec.Kind
			recs[i].Meta = rec.Meta
			return recs
		}
	}
	return append(recs, rec)
}

func loadNVLibsManifest(h sys.Host) ([]nvlibRecord, error) {
	p := h.RootPath(strings.TrimPrefix(nvlibsManifestPath, "/"))
	data, err := h.ReadFile(p)
	if err != nil {
		return nil, err
	}
	var out []nvlibRecord
	for _, raw := range strings.Split(string(data), "\n") {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		parts := strings.SplitN(line, " ", 3)
		if len(parts) != 3 {
			continue
		}
		out = append(out, nvlibRecord{Kind: parts[0], Meta: parts[1], Path: parts[2]})
	}
	return out, nil
}

func saveNVLibsManifest(h sys.Host, recs []nvlibRecord) error {
	p := h.RootPath(strings.TrimPrefix(nvlibsManifestPath, "/"))
	if len(recs) == 0 {
		_ = h.Remove(p)
		return nil
	}
	if err := h.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	var b strings.Builder
	for _, r := range recs {
		fmt.Fprintf(&b, "%s %s %s\n", r.Kind, r.Meta, r.Path)
	}
	return h.AtomicWriteFile(p, []byte(b.String()), 0o644)
}

func loadGlobalManifest(h sys.Host) (config.Manifest, error) {
	p := h.RootPath(strings.TrimPrefix(config.InstalledFilesPath, "/"))
	data, err := h.ReadFile(p)
	if err != nil {
		return config.Manifest{}, err
	}
	return config.ParseManifest(data)
}

func saveGlobalManifest(h sys.Host, m config.Manifest) error {
	p := h.RootPath(strings.TrimPrefix(config.InstalledFilesPath, "/"))
	if err := h.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	return h.AtomicWriteFile(p, config.FormatManifest(m), 0o644)
}

// sandboxUtilsFileEntry mirrors NVIDIA's /usr/share/nvidia/files.d/sandboxutils-filelist.json
// schema used by libnvidia-sandboxutils.so and nvidia-container-toolkit >= 1.17 (CDI / nvsandboxutils).
type sandboxUtilsFileEntry struct {
	Name          string   `json:"name"`
	Type          string   `json:"type"`
	Category      []string `json:"category"`
	Is32BitCompat string   `json:"is_32bit_compat,omitempty"`
}

func sandboxUtilsEntryKey(e sandboxUtilsFileEntry) string {
	compat := ""
	if strings.EqualFold(strings.TrimSpace(e.Is32BitCompat), "true") {
		compat = "32"
	}
	return strings.TrimSpace(e.Name) + "\x00" + compat
}

func isGuestOnlySandboxUtilsEntry(name string) bool {
	base := filepath.Base(strings.TrimSpace(name))
	return base == "nvidia-gridd" || base == "nvidia-topologyd" || strings.HasPrefix(base, "libFlxCore64.so")
}

func sandboxUtilsTargetPaths(entry sandboxUtilsFileEntry, libDir, libDir32, xorgModDir, hostVer string) []string {
	name := strings.TrimSpace(entry.Name)
	if name == "" {
		return nil
	}
	is32 := strings.EqualFold(strings.TrimSpace(entry.Is32BitCompat), "true")
	switch strings.ToUpper(strings.TrimSpace(entry.Type)) {
	case "LIB":
		if is32 {
			if libDir32 == "" {
				return nil
			}
			if strings.HasPrefix(name, "libvdpau_nvidia.so.") {
				return []string{filepath.Join(libDir32, "vdpau", name)}
			}
			return []string{filepath.Join(libDir32, name)}
		}
		if libDir == "" {
			return nil
		}
		if strings.HasPrefix(name, "libvdpau_nvidia.so.") {
			return []string{filepath.Join(libDir, "vdpau", name)}
		}
		if strings.HasSuffix(name, ".dll") || strings.HasSuffix(name, ".exe") {
			return []string{filepath.Join(libDir, "nvidia", "wine", filepath.Base(name))}
		}
		return []string{filepath.Join(libDir, name)}
	case "SYMLINK":
		targetDir := libDir
		if is32 {
			targetDir = libDir32
		}
		if targetDir == "" {
			return nil
		}
		if name == "nvidia-drm_gbm.so" {
			return []string{filepath.Join(targetDir, "gbm", name)}
		}
		return []string{filepath.Join(targetDir, name)}
	case "BINARY", "MODPROBE":
		return []string{filepath.Join(utilityBinDir, name), filepath.Join("/usr/sbin", name)}
	case "ICD":
		return []string{filepath.Join(openclICDDir, name)}
	case "JSON":
		switch name {
		case "nvidia_icd.json", "nvidia_icd_vksc.json":
			return []string{filepath.Join(vulkanICDDir, name)}
		case "nvidia_layers.json":
			return []string{filepath.Join(vulkanImplicitLayerDir, name)}
		case "10_nvidia.json":
			return []string{filepath.Join(eglVendorDir, name)}
		default:
			return []string{filepath.Join(eglPlatformDir, name)}
		}
	case "PROFILE", "DATA":
		return []string{filepath.Join(nvidiaShareDir, name)}
	case "CONFIG":
		return []string{filepath.Join(xorgConfDir, name)}
	case "XMODULE_SHARED_LIB":
		if xorgModDir == "" {
			return nil
		}
		return []string{filepath.Join(xorgModDir, "drivers", name)}
	case "GLX_MODULE_SHARED_LIB":
		if xorgModDir == "" {
			return nil
		}
		return []string{filepath.Join(xorgModDir, "extensions", name)}
	case "FIRMWARE":
		trimmed := strings.TrimPrefix(name, "firmware/")
		if hostVer != "" {
			return []string{
				filepath.Join("/lib/firmware/nvidia", hostVer, trimmed),
				filepath.Join("/usr/lib/firmware/nvidia", hostVer, trimmed),
			}
		}
		return nil
	default:
		return nil
	}
}

func sandboxUtilsEntryExistsOnDisk(h sys.Host, entry sandboxUtilsFileEntry, libDir, libDir32, xorgModDir, hostVer string) bool {
	if h == nil {
		return false
	}
	for _, p := range sandboxUtilsTargetPaths(entry, libDir, libDir32, xorgModDir, hostVer) {
		if _, err := h.Lstat(h.RootPath(strings.TrimPrefix(p, "/"))); err == nil {
			return true
		}
	}
	return false
}

// loadBaseSandboxUtilsEntries reads the original pre-geforce-sriov (vgpu-kvm)
// sandboxutils-filelist.json from backup, dpkg-divert, or its live path before
// geforce-sriov takes ownership.
func loadBaseSandboxUtilsEntries(h sys.Host, manifest []nvlibRecord) []sandboxUtilsFileEntry {
	var raw []byte
	var err error
	for _, r := range manifest {
		if r.Path != SandboxUtilsFileListPath {
			continue
		}
		switch r.Kind {
		case "b":
			raw, err = h.ReadFile(h.RootPath(strings.TrimPrefix(filepath.Join(config.BackupDir, r.Path), "/")))
		case "v":
			raw, err = h.ReadFile(h.RootPath(strings.TrimPrefix(filepath.Join(nvlibsDivertDir, r.Path), "/")))
		}
		if err == nil && len(raw) > 0 {
			break
		}
	}
	if len(raw) == 0 && !isOwnedInNVManifest(manifest, SandboxUtilsFileListPath) {
		raw, _ = h.ReadFile(h.RootPath(strings.TrimPrefix(SandboxUtilsFileListPath, "/")))
	}
	if len(raw) == 0 {
		return nil
	}
	var entries []sandboxUtilsFileEntry
	if err := json.Unmarshal(raw, &entries); err != nil {
		return nil
	}
	return entries
}

func formatSandboxUtilsFileList(entries []sandboxUtilsFileEntry) ([]byte, error) {
	out, err := json.MarshalIndent(entries, "", "   ")
	if err != nil {
		return nil, err
	}
	return append(out, '\n'), nil
}

func mergeSandboxUtilsEntries(
	h sys.Host,
	baseEntries []sandboxUtilsFileEntry,
	companionEntries []sandboxUtilsFileEntry,
	alignVer bool,
	guestVer, hostVer, libDir, libDir32, xorgModDir string,
) []sandboxUtilsFileEntry {
	merged := make([]sandboxUtilsFileEntry, 0, len(baseEntries)+len(companionEntries))
	seen := make(map[string]bool, len(baseEntries)+len(companionEntries))
	for _, e := range baseEntries {
		key := sandboxUtilsEntryKey(e)
		if key == "\x00" || seen[key] {
			continue
		}
		seen[key] = true
		merged = append(merged, e)
	}
	for _, rawEntry := range companionEntries {
		if isGuestOnlySandboxUtilsEntry(rawEntry.Name) {
			continue
		}
		entry := rawEntry
		if alignVer && strings.HasSuffix(entry.Name, ".so."+guestVer) {
			entry.Name = strings.TrimSuffix(entry.Name, ".so."+guestVer) + ".so." + hostVer
		}
		key := sandboxUtilsEntryKey(entry)
		if key == "\x00" || seen[key] {
			continue
		}
		if !sandboxUtilsEntryExistsOnDisk(h, entry, libDir, libDir32, xorgModDir, hostVer) {
			continue
		}
		seen[key] = true
		merged = append(merged, entry)
	}
	return merged
}

func syncSandboxUtilsFileList(
	ctx context.Context,
	h sys.Host,
	companionFilePath string,
	alignVer bool,
	guestVer, hostVer, libDir, libDir32, xorgModDir string,
	manifest []nvlibRecord,
	installedFiles *config.Manifest,
	res *NVLibsResult,
) ([]nvlibRecord, error) {
	companionRaw, err := h.ReadFile(companionFilePath)
	if err != nil {
		return manifest, nil
	}
	var companionEntries []sandboxUtilsFileEntry
	if err := json.Unmarshal(companionRaw, &companionEntries); err != nil {
		if res != nil {
			res.Warnings = append(res.Warnings, fmt.Sprintf("parse companion sandboxutils-filelist.json: %v", err))
		}
		return manifest, nil
	}
	baseEntries := loadBaseSandboxUtilsEntries(h, manifest)
	merged := mergeSandboxUtilsEntries(h, baseEntries, companionEntries, alignVer, guestVer, hostVer, libDir, libDir32, xorgModDir)
	if len(merged) == 0 {
		return manifest, nil
	}
	rendered, err := formatSandboxUtilsFileList(merged)
	if err != nil {
		return manifest, fmt.Errorf("encode %s: %w", SandboxUtilsFileListPath, err)
	}

	fullDst := h.RootPath(strings.TrimPrefix(SandboxUtilsFileListPath, "/"))
	if err := h.MkdirAll(filepath.Dir(fullDst), 0o755); err != nil {
		if res != nil {
			res.Warnings = append(res.Warnings, fmt.Sprintf("mkdir %s: %v", filepath.Dir(fullDst), err))
		}
		return manifest, nil
	}

	if !isOwnedInNVManifest(manifest, SandboxUtilsFileListPath) {
		if _, err := h.Lstat(fullDst); err == nil {
			rec, err := setAsideExisting(ctx, h, SandboxUtilsFileListPath, fullDst)
			if err != nil {
				if res != nil {
					res.Warnings = append(res.Warnings, fmt.Sprintf("set aside %s: %v", SandboxUtilsFileListPath, err))
				}
				return manifest, nil
			}
			manifest = upsertNVRecord(manifest, rec)
			if serr := saveNVLibsManifest(h, manifest); serr != nil {
				return manifest, fmt.Errorf("persist nvlibs manifest after set-aside %s: %w", SandboxUtilsFileListPath, serr)
			}
		}
	}

	if err := h.AtomicWriteFile(fullDst, rendered, 0o644); err != nil {
		if res != nil {
			res.Warnings = append(res.Warnings, fmt.Sprintf("write %s: %v", SandboxUtilsFileListPath, err))
		}
		return manifest, nil
	}
	sum := sha256Hex(rendered)
	manifest = upsertNVRecord(manifest, nvlibRecord{Kind: "f", Meta: sum, Path: SandboxUtilsFileListPath})
	installedFiles.Set(SandboxUtilsFileListPath, sum)
	if res != nil {
		res.Installed = append(res.Installed, SandboxUtilsFileListPath)
	}
	return manifest, nil
}

// refreshSandboxUtilsFileListAfterPrune re-filters our owned sandboxutils-filelist.json
// after PruneCUDAHostLibs or PruneDesktopHostLibs removes files from disk, keeping
// all original vgpu-kvm entries plus entries whose target files still exist on disk.
// If no other companion files remain in manifest, restores the original vgpu-kvm file.
func refreshSandboxUtilsFileListAfterPrune(
	ctx context.Context,
	h sys.Host,
	manifest []nvlibRecord,
	installedFiles *config.Manifest,
	res *NVLibsResult,
) ([]nvlibRecord, bool) {
	sbIdx := -1
	otherOwned := false
	for i, r := range manifest {
		if r.Kind != "f" && r.Kind != "l" {
			continue
		}
		if r.Path == SandboxUtilsFileListPath {
			if r.Kind == "f" {
				sbIdx = i
			}
		} else {
			otherOwned = true
		}
	}
	if sbIdx < 0 {
		return manifest, false
	}

	// If no other companion libraries remain, remove our synthesized file and
	// restore the backed-up/diverted original vgpu-kvm sandboxutils-filelist.json.
	if !otherOwned {
		keep := make(map[string]bool)
		for _, r := range manifest {
			if r.Path != SandboxUtilsFileListPath {
				keep[r.Path] = true
			}
		}
		return pruneNVLibsEntries(ctx, h, manifest, installedFiles, keep, res)
	}

	full := h.RootPath(strings.TrimPrefix(SandboxUtilsFileListPath, "/"))
	raw, err := h.ReadFile(full)
	if err != nil {
		return manifest, false
	}
	curSum, err := sys.FileSHA256(h, full)
	if err != nil || curSum != manifest[sbIdx].Meta {
		// Preserve user-modified file untouched.
		return manifest, false
	}

	var curEntries []sandboxUtilsFileEntry
	if err := json.Unmarshal(raw, &curEntries); err != nil {
		return manifest, false
	}

	baseKeys := make(map[string]bool)
	for _, be := range loadBaseSandboxUtilsEntries(h, manifest) {
		baseKeys[sandboxUtilsEntryKey(be)] = true
	}

	libDir, _ := DetectLibDir(ctx, h)
	libDir32 := detectHostLibDir32(h, libDir)
	xorgModDir := DetectXorgModulesDir(h, libDir)
	hostVer := detectHostDriverVersion(h, libDir, "")

	kept := make([]sandboxUtilsFileEntry, 0, len(curEntries))
	for _, e := range curEntries {
		if baseKeys[sandboxUtilsEntryKey(e)] || sandboxUtilsEntryExistsOnDisk(h, e, libDir, libDir32, xorgModDir, hostVer) {
			kept = append(kept, e)
		}
	}

	rendered, err := formatSandboxUtilsFileList(kept)
	if err != nil || bytes.Equal(rendered, raw) {
		return manifest, false
	}
	if err := h.AtomicWriteFile(full, rendered, 0o644); err != nil {
		if res != nil {
			res.Warnings = append(res.Warnings, fmt.Sprintf("update %s after prune: %v", SandboxUtilsFileListPath, err))
		}
		return manifest, false
	}
	newSum := sha256Hex(rendered)
	manifest[sbIdx].Meta = newSum
	installedFiles.Set(SandboxUtilsFileListPath, newSum)
	return manifest, true
}
