package driver

import (
	"bytes"
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"

	"github.com/noon-at-cgn/geforce-sriov/internal/bundle"
	"github.com/noon-at-cgn/geforce-sriov/internal/config"
	"github.com/noon-at-cgn/geforce-sriov/internal/devices"
	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
)

// PrepareOptions configures the unified Go driver build and install pipeline.
type PrepareOptions struct {
	Config               config.Config
	Cards                []CardInfo
	Kernel               string // target kernel release; defaults to h.KernelRelease()
	KDir                 string // optional external/mounted kernel headers path; defaults to /lib/modules/<Kernel>/build
	DriverVersion        string // host driver version; auto-detected from /usr/src/nvidia-* if empty
	HostRunPath          string // optional *-vgpu-kvm.run installer when host driver is not yet installed
	LinuxGuestRunPath    string // optional *-grid.run installer for display/host-CUDA companion modules
	LinuxGuestVersion    string // Linux guest driver version (for client-accept.patch & BuildRecord)
	NVKMSSourcePath      string // optional open-gpu-kernel-modules tarball or directory (display builds)
	NVKMSVersion         string // open-gpu-kernel-modules version tag (for BuildRecord)
	Patcher              Patcher
	SourcePatchReader    SourcePatchReader // optional override for embedded driver-patches/* (defaults to embedded FS)
	Force                bool              // allow future non-admitted majors
	Rebuild              bool              // force rebuild even if already prepared
	DryRun               bool
	SkipActiveVFCheck    bool // true only for offline/next-boot-only kernel builds when explicitly requested
	LibDir64             bool // install NVIDIA userspace libraries into /usr/lib64 (Slackware64 / Unraid)
	SkipStockModuleBuild bool // extract kernel sources directly and install userspace with --no-kernel-modules (offline/Unraid builds)
}

// PrepareResult reports the outcome of Prepare.
type PrepareResult struct {
	Kernel             string
	DriverVersion      string
	AlreadyPrepared    bool
	InstalledPath      string
	Record             config.BuildRecord
	Plugin             *PluginResult
	Modprobe           *ModprobeResult
	Peermem            *PeermemResult
	RemovedHostModules []string
	Notes              []string
	Warnings           []string
}

var (
	ModuleSearchDirs = []string{"updates/dkms", "extra", "updates", "extramodules", "weak-updates", "kernel/drivers/video", "video"}
	ModuleExtensions = []string{".ko", ".ko.zst", ".ko.xz", ".ko.gz"}
)

// HeaderPackageName returns the distro-appropriate kernel headers package hint
// for kernel release kver.
func HeaderPackageName(kver string) string {
	lk := strings.ToLower(strings.TrimSpace(kver))
	switch {
	case strings.Contains(kver, "-pve"):
		return "pve-headers-" + kver
	case strings.Contains(kver, ".fc") || strings.Contains(kver, ".el"):
		return "kernel-devel-" + kver
	case strings.Contains(kver, "-cachyos-lts"):
		return "linux-cachyos-lts-headers"
	case strings.Contains(kver, "cachyos"):
		return "linux-cachyos-headers"
	case strings.Contains(kver, "-arch"):
		return "linux-headers"
	case strings.Contains(kver, "-zen"):
		return "linux-zen-headers"
	case strings.Contains(kver, "-hardened"):
		return "linux-hardened-headers"
	case strings.HasSuffix(kver, "-lts"):
		return "linux-lts-headers"
	case strings.HasSuffix(kver, "-Unraid"):
		return "Unraid kernel headers (run 'geforce-sriov unraid build --bundle <PATH>' using Docker)"
	case strings.HasSuffix(lk, "-default") || strings.Contains(lk, "-longterm") || strings.Contains(lk, "-vanilla") || strings.Contains(lk, "-preempt"):
		return sys.OpenSUSEHeaderPackage(kver)
	default:
		return "linux-headers-" + kver
	}
}

// HeaderPackageNameForHost returns the distro-appropriate kernel headers package
// hint for kver, consulting host distro identity (for example openSUSE/SLES).
func HeaderPackageNameForHost(h sys.Host, kver string) string {
	if h != nil && sys.IsOpenSUSE(h) {
		return sys.OpenSUSEHeaderPackage(kver)
	}
	return HeaderPackageName(kver)
}

// InstalledKernel summarizes one kernel release found under /lib/modules/.
type InstalledKernel struct {
	Release       string
	HasHeaders    bool
	ModulePath    string
	RecordMatches bool
}

// ListInstalledKernels scans /lib/modules/* and returns each installed kernel
// release sorted by name, along with header availability and nvidia.ko build status.
func ListInstalledKernels(h sys.Host) []InstalledKernel {
	modRoot := h.RootPath("lib", "modules")
	entries, err := h.ReadDir(modRoot)
	if err != nil {
		return nil
	}
	var names []string
	for _, de := range entries {
		if !de.IsDir() || strings.HasPrefix(de.Name(), ".") {
			continue
		}
		names = append(names, de.Name())
	}
	sort.Strings(names)

	out := make([]InstalledKernel, 0, len(names))
	for _, kver := range names {
		_, hasBuild := h.Stat(h.RootPath("lib", "modules", kver, "build", "Makefile"))
		if hasBuild != nil {
			if fi, err := h.Stat(h.RootPath("lib", "modules", kver, "build")); err == nil && fi.IsDir() {
				hasBuild = nil
			}
		}
		modPath, _ := FindInstalledModule(h, kver, "nvidia")
		recOK := false
		if modPath != "" {
			if rec, ok := loadBuildRecordForKernel(h, kver); ok && rec.ModuleSHA256 != "" {
				if sha, err := sys.FileSHA256(h, modPath); err == nil && sha == rec.ModuleSHA256 {
					if xzOK, _ := InstalledXZModulesCompatible(h, kver, nil); xzOK {
						recOK = true
					}
				}
			}
		}
		out = append(out, InstalledKernel{
			Release:       kver,
			HasHeaders:    hasBuild == nil,
			ModulePath:    modPath,
			RecordMatches: recOK,
		})
	}
	return out
}

// FormatInstalledKernels formats a compact single-line summary of installed kernels
// noting [headers ok] or [no headers] for each entry.
func FormatInstalledKernels(kernels []InstalledKernel) string {
	if len(kernels) == 0 {
		return ""
	}
	parts := make([]string, len(kernels))
	for i, k := range kernels {
		tag := "no headers"
		if k.HasHeaders {
			tag = "headers ok"
		}
		parts[i] = fmt.Sprintf("%s [%s]", k.Release, tag)
	}
	return strings.Join(parts, ", ")
}

// CheckKernelHeaders verifies that the kernel headers Makefile exists under
// kdir (defaulting to /lib/modules/<targetKernel>/build when kdir is empty).
func CheckKernelHeaders(h sys.Host, targetKernel, kdir string) error {
	if targetKernel == "" {
		return fmt.Errorf("target kernel release is empty")
	}
	if kdir == "" {
		kdir = h.RootPath("lib", "modules", targetKernel, "build")
	}
	makefilePath := filepath.Join(kdir, "Makefile")
	if _, err := h.Stat(makefilePath); err != nil {
		pkg := HeaderPackageNameForHost(h, targetKernel)
		extra := ""
		if installed := ListInstalledKernels(h); len(installed) > 0 {
			extra = fmt.Sprintf("; installed kernels under /lib/modules: %s", FormatInstalledKernels(installed))
		}
		return fmt.Errorf("kernel headers for %s are missing (%s); install %s first%s", targetKernel, makefilePath, pkg, extra)
	}
	return nil
}

// SecureBootStatus describes UEFI Secure Boot, Linux Kernel Lockdown, and local
// MOK signing key availability on the host.
type SecureBootStatus struct {
	SecureBootEnabled bool
	SecureBootSource  string // "efivars", "mokutil", or ""
	LockdownMode      string // "none", "integrity", "confidentiality", or ""
	LockdownActive    bool
	MOKPrivKey        string
	MOKCertDER        string
	HasMOKKeys        bool
}

// LockdownDiagnostic returns an actionable diagnostic when Linux Kernel Lockdown
// (integrity or confidentiality) is active and blocks LOCKDOWN_PCI_ACCESS.
func (s SecureBootStatus) LockdownDiagnostic() string {
	if !s.LockdownActive {
		return ""
	}
	return fmt.Sprintf(
		"Linux Kernel Lockdown (%s) is active: LOCKDOWN_PCI_ACCESS blocks userspace writes to /sys/bus/pci/devices/.../config and resource0 (required for ARI, VF-ReBAR, and PF BAR1 arming). Disable Secure Boot in UEFI BIOS or boot without kernel lockdown.",
		s.LockdownMode,
	)
}

// Diagnostic returns an actionable error/warning message when Secure Boot lacks
// MOK signing keys or Kernel Lockdown is active, or "" when no issue exists.
func (s SecureBootStatus) Diagnostic() string {
	var parts []string
	if s.SecureBootEnabled && !s.HasMOKKeys {
		parts = append(parts,
			"UEFI Secure Boot is enabled and no local MOK signing keypair was found in standard paths "+
				"(/var/lib/dkms/mok.{key,pub}, /var/lib/shim-signed/mok/MOK.{priv,der}, "+
				"/etc/pki/akmods/{private/private_key.priv,certs/public_key.der}, /root/mok/MOK.{priv,der}); "+
				"unsigned nvidia/geforce-sriov kernel modules will be rejected with -EKEYREJECTED. "+
				"Disable Secure Boot in UEFI BIOS or enroll a MOK key (mokutil --import) first.",
		)
	}
	if s.LockdownActive {
		parts = append(parts, s.LockdownDiagnostic())
	}
	return strings.Join(parts, " ")
}

func parseDKMSFrameworkMOK(h sys.Host) (privKey, certDER string) {
	data, err := h.ReadFile(h.RootPath("etc", "dkms", "framework.conf"))
	if err != nil {
		return "", ""
	}
	for _, raw := range strings.Split(string(data), "\n") {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		key := strings.TrimSpace(k)
		val := strings.Trim(strings.TrimSpace(v), `"'`)
		if val == "" {
			continue
		}
		switch key {
		case "mok_signing_key":
			privKey = val
		case "mok_certificate":
			certDER = val
		}
	}
	return privKey, certDER
}

// DiscoverMOKKeys searches standard DKMS/distro MOK signing keypair locations
// (plus /etc/dkms/framework.conf overrides) and returns the first existing
// (privateKey, certDER, true) pair.
func DiscoverMOKKeys(h sys.Host) (privKey, certDER string, ok bool) {
	if h == nil {
		return "", "", false
	}
	type mokPair struct {
		priv string
		cert string
	}
	var pairs []mokPair
	if cfgPriv, cfgCert := parseDKMSFrameworkMOK(h); cfgPriv != "" && cfgCert != "" {
		pairs = append(pairs, mokPair{priv: cfgPriv, cert: cfgCert})
	}
	pairs = append(pairs,
		mokPair{priv: "/var/lib/shim-signed/mok/MOK.priv", cert: "/var/lib/shim-signed/mok/MOK.der"},
		mokPair{priv: "/etc/pki/akmods/private/private_key.priv", cert: "/etc/pki/akmods/certs/public_key.der"},
		mokPair{priv: "/root/mok/MOK.priv", cert: "/root/mok/MOK.der"},
		mokPair{priv: "/var/lib/dkms/mok.key", cert: "/var/lib/dkms/mok.pub"},
	)
	for _, p := range pairs {
		privFull := h.RootPath(strings.TrimPrefix(p.priv, "/"))
		certFull := h.RootPath(strings.TrimPrefix(p.cert, "/"))
		pfi, perr := h.Stat(privFull)
		cfi, cerr := h.Stat(certFull)
		if perr == nil && cerr == nil && pfi.Mode().IsRegular() && cfi.Mode().IsRegular() {
			return privFull, certFull, true
		}
	}
	return "", "", false
}

// CheckSecureBootAndLockdown inspects UEFI Secure Boot state (efivars then
// mokutil fallback), Linux Kernel Lockdown (/sys/kernel/security/lockdown),
// and local MOK signing key availability.
func CheckSecureBootAndLockdown(h sys.Host) SecureBootStatus {
	var st SecureBootStatus
	if h == nil {
		return st
	}

	// 1. UEFI efivars: /sys/firmware/efi/efivars/SecureBoot-* (4-byte attrs + 1-byte value).
	efiDir := h.SysfsPath("firmware", "efi", "efivars")
	if entries, err := h.ReadDir(efiDir); err == nil {
		var names []string
		for _, de := range entries {
			if strings.HasPrefix(de.Name(), "SecureBoot-") {
				names = append(names, de.Name())
			}
		}
		sort.Strings(names)
		for _, name := range names {
			data, rerr := h.ReadFile(filepath.Join(efiDir, name))
			if rerr == nil && len(data) >= 5 {
				st.SecureBootEnabled = data[4] == 1
				st.SecureBootSource = "efivars"
				break
			}
		}
	}

	// 2. mokutil --sb-state fallback when efivars is unavailable.
	if st.SecureBootSource == "" {
		if _, err := h.LookPath("mokutil"); err == nil {
			if res, rerr := h.Run(context.Background(), "mokutil", "--sb-state"); rerr == nil && res.ExitCode == 0 {
				low := strings.ToLower(res.Stdout)
				if strings.Contains(low, "secureboot enabled") {
					st.SecureBootEnabled = true
					st.SecureBootSource = "mokutil"
				} else if strings.Contains(low, "secureboot disabled") {
					st.SecureBootEnabled = false
					st.SecureBootSource = "mokutil"
				}
			}
		}
	}

	// 3. Linux Kernel Lockdown: /sys/kernel/security/lockdown (e.g. "none [integrity] confidentiality").
	if raw, err := sys.ReadTrimmed(h, h.SysfsPath("kernel", "security", "lockdown")); err == nil && raw != "" {
		for _, tok := range strings.Fields(raw) {
			if strings.HasPrefix(tok, "[") && strings.HasSuffix(tok, "]") && len(tok) > 2 {
				mode := strings.ToLower(tok[1 : len(tok)-1])
				st.LockdownMode = mode
				st.LockdownActive = mode == "integrity" || mode == "confidentiality"
				break
			}
		}
	}

	// 4. Local MOK signing keys.
	if priv, cert, ok := DiscoverMOKKeys(h); ok {
		st.MOKPrivKey = priv
		st.MOKCertDER = cert
		st.HasMOKKeys = true
	}

	return st
}

func findKernelSignFile(h sys.Host, kver, kdir string) string {
	var candidates []string
	if kdir != "" {
		candidates = append(candidates, filepath.Join(kdir, "scripts", "sign-file"))
	}
	candidates = append(candidates,
		h.RootPath("lib", "modules", kver, "build", "scripts", "sign-file"),
		h.RootPath("usr", "src", "linux-headers-"+kver, "scripts", "sign-file"),
		h.RootPath("usr", "src", "kernels", kver, "scripts", "sign-file"),
	)
	for _, c := range candidates {
		if fi, err := h.Stat(c); err == nil && fi.Mode().IsRegular() {
			return c
		}
	}
	return ""
}

// SignKernelModuleIfMOK signs koPath with SHA-256 via the kernel's sign-file
// helper when UEFI Secure Boot is enabled and local MOK keys are present.
// When Secure Boot is disabled it is a clean no-op returning (false, nil).
// When Secure Boot is enabled without MOK keys (or sign-file is missing), it
// returns a crystal-clear actionable diagnostic error.
func SignKernelModuleIfMOK(h sys.Host, kver, koPath string) (bool, error) {
	return SignKernelModuleIfMOKWithKDir(h, kver, "", koPath)
}

// SignKernelModuleIfMOKWithKDir behaves like SignKernelModuleIfMOK and checks
// kdir/scripts/sign-file first when a caller supplies a custom kernel header dir.
func SignKernelModuleIfMOKWithKDir(h sys.Host, kver, kdir, koPath string) (bool, error) {
	sb := CheckSecureBootAndLockdown(h)
	if !sb.SecureBootEnabled {
		return false, nil
	}
	if !sb.HasMOKKeys {
		return false, fmt.Errorf("%s", sb.Diagnostic())
	}
	signFile := findKernelSignFile(h, kver, kdir)
	if signFile == "" {
		return false, fmt.Errorf(
			"Secure Boot is enabled and MOK keys were found (%s, %s), but /lib/modules/%s/build/scripts/sign-file is missing; install %s or disable Secure Boot",
			sb.MOKPrivKey, sb.MOKCertDER, kver, HeaderPackageNameForHost(h, kver),
		)
	}
	res, err := h.Run(context.Background(), signFile, "sha256", sb.MOKPrivKey, sb.MOKCertDER, koPath)
	if err != nil || res.ExitCode != 0 {
		detail := strings.TrimSpace(res.Stderr)
		if detail == "" {
			detail = strings.TrimSpace(res.Stdout)
		}
		return false, fmt.Errorf("MOK signing failed for %s via %s: %v (%s)", koPath, signFile, err, detail)
	}
	return true, nil
}

func isConflictingDistroNvidiaPackage(pkg string) bool {
	p := strings.ToLower(strings.TrimSpace(pkg))
	if p == "" {
		return false
	}
	// Never flag container runtime, firmware, monitoring, or geforce-sriov itself.
	for _, allow := range []string{
		"nvidia-container", "libnvidia-container", "nvidia-docker",
		"firmware-nvidia", "linux-firmware-nvidia", "geforce-sriov",
		"nvidia-vgpu",
	} {
		if strings.Contains(p, allow) {
			return false
		}
	}
	switch {
	case p == "nvidia", p == "nvidia-lts", p == "nvidia-zen", p == "nvidia-dkms",
		p == "nvidia-open", p == "nvidia-open-lts", p == "nvidia-open-zen", p == "nvidia-open-dkms",
		p == "nvidia-beta-dkms", p == "nvidia-open-beta-dkms",
		p == "nvidia-utils", p == "lib32-nvidia-utils", p == "nvidia-utils-beta", p == "lib32-nvidia-utils-beta",
		p == "opencl-nvidia", p == "lib32-opencl-nvidia", p == "nvidia-settings",
		p == "nvidia-driver", p == "nvidia-kernel-dkms", p == "nvidia-kernel-open-dkms",
		p == "akmod-nvidia", p == "kmod-nvidia",
		p == "xorg-x11-drv-nvidia", p == "xserver-xorg-video-nvidia",
		p == "x11-drivers/nvidia-drivers":
		return true
	case strings.HasPrefix(p, "nvidia-driver-"),
		strings.HasPrefix(p, "nvidia-dkms-"),
		strings.HasPrefix(p, "nvidia-open-"),
		strings.HasPrefix(p, "nvidia-kernel-source-"),
		strings.HasPrefix(p, "nvidia-kernel-open-"),
		strings.HasPrefix(p, "nvidia-headless-"),
		strings.HasPrefix(p, "nvidia-utils-"),
		strings.HasPrefix(p, "nvidia-compute-utils-"),
		strings.HasPrefix(p, "libnvidia-compute-"),
		strings.HasPrefix(p, "libnvidia-gl-"),
		strings.HasPrefix(p, "libnvidia-decode-"),
		strings.HasPrefix(p, "libnvidia-encode-"),
		strings.HasPrefix(p, "libnvidia-fbc1-"),
		strings.HasPrefix(p, "libnvidia-common-"),
		strings.HasPrefix(p, "libnvidia-cfg1-"),
		strings.HasPrefix(p, "libnvidia-extra-"),
		strings.HasPrefix(p, "akmod-nvidia-"),
		strings.HasPrefix(p, "kmod-nvidia-"),
		strings.HasPrefix(p, "xorg-x11-drv-nvidia-"),
		strings.HasPrefix(p, "xserver-xorg-video-nvidia-"),
		strings.HasPrefix(p, "x11-video-nvidia"),
		strings.HasPrefix(p, "nvidia-video-g"),
		strings.HasPrefix(p, "nvidia-gl-g"),
		strings.HasPrefix(p, "nvidia-compute-g"):
		return true
	case strings.HasPrefix(p, "linux-") && (strings.HasSuffix(p, "-nvidia") || strings.HasSuffix(p, "-nvidia-open")):
		return true
	case strings.HasPrefix(p, "nvidia-") && (strings.HasSuffix(p, "xx-dkms") || strings.HasSuffix(p, "xx-open-dkms") || strings.HasSuffix(p, "xx-utils")):
		return true
	case strings.HasPrefix(p, "lib32-nvidia-") && strings.HasSuffix(p, "xx-utils"):
		return true
	default:
		return false
	}
}

// DetectConflictingDistroNvidiaPackages queries the host's native package
// manager (dpkg-query, rpm, or pacman) and returns a sorted, deduplicated list
// of distro-managed NVIDIA driver packages that would clash with or overwrite
// geforce-sriov's vGPU host driver on future system upgrades.
func DetectConflictingDistroNvidiaPackages(h sys.Host) []string {
	if h == nil || sys.IsUnraid(h) {
		return nil
	}
	ctx := context.Background()
	var found []string

	if _, err := h.LookPath("dpkg-query"); err == nil {
		if res, rerr := h.Run(ctx, "dpkg-query", "-W", "-f=${Status}\t${Package}\n"); rerr == nil && res.ExitCode == 0 {
			for _, raw := range strings.Split(res.Stdout, "\n") {
				status, pkg, ok := strings.Cut(raw, "\t")
				if !ok || !strings.Contains(status, "install ok installed") {
					continue
				}
				pkg = strings.TrimSpace(pkg)
				if isConflictingDistroNvidiaPackage(pkg) {
					found = append(found, pkg)
				}
			}
		}
	}

	if _, err := h.LookPath("rpm"); err == nil {
		if res, rerr := h.Run(ctx, "rpm", "-qa", "--qf", "%{NAME}\n"); rerr == nil && res.ExitCode == 0 {
			for _, raw := range strings.Split(res.Stdout, "\n") {
				pkg := strings.TrimSpace(raw)
				if isConflictingDistroNvidiaPackage(pkg) {
					found = append(found, pkg)
				}
			}
		}
	}

	if _, err := h.LookPath("pacman"); err == nil {
		if res, rerr := h.Run(ctx, "pacman", "-Qq"); rerr == nil && res.ExitCode == 0 {
			for _, raw := range strings.Split(res.Stdout, "\n") {
				pkg := strings.TrimSpace(raw)
				if isConflictingDistroNvidiaPackage(pkg) {
					found = append(found, pkg)
				}
			}
		}
	}

	found = dedupeStrings(found)
	sort.Strings(found)
	return found
}

// DistroNvidiaRemoveHint returns a distro-native command suggestion to cleanly
// remove conflicting distro-packaged NVIDIA drivers before installing a vGPU bundle.
func DistroNvidiaRemoveHint(h sys.Host, pkgs []string) string {
	if len(pkgs) == 0 {
		return ""
	}
	joined := strings.Join(pkgs, " ")
	if h != nil {
		if sys.IsOpenSUSE(h) {
			return "sudo zypper remove " + joined
		}
		if _, err := h.LookPath("pacman"); err == nil {
			return "sudo pacman -Rns " + joined
		}
		if _, err := h.LookPath("dnf"); err == nil {
			return "sudo dnf remove " + joined
		}
		if _, err := h.LookPath("apt-get"); err == nil {
			return "sudo apt purge " + joined
		}
	}
	return "remove conflicting packages: " + joined
}

var kernelMajorMinorRe = regexp.MustCompile(`^(\d+)\.(\d+)`)

// IsKernelNewerThanR580Ceiling reports whether kver is Linux 6.18+ (including
// 6.18, 6.19, 7.x), where R580 closed-driver trees may fail to compile against
// newer upstream kernel APIs.
func IsKernelNewerThanR580Ceiling(kver string) bool {
	m := kernelMajorMinorRe.FindStringSubmatch(strings.TrimSpace(kver))
	if len(m) != 3 {
		return false
	}
	maj, err1 := strconv.Atoi(m[1])
	min, err2 := strconv.Atoi(m[2])
	if err1 != nil || err2 != nil {
		return false
	}
	return maj > 6 || (maj == 6 && min >= 18)
}

func kbuildFailureHint(targetKernel string, driverMajor int, stderr, stdout string) string {
	if driverMajor > 0 && driverMajor < 600 && IsKernelNewerThanR580Ceiling(targetKernel) {
		return fmt.Sprintf(
			"; hint: R%d closed host drivers may fail to compile on Linux %s (6.18+/7.x kernel API changes) — upgrade to an R620+ host bundle (620.x) or boot your distribution's LTS kernel (for example linux-lts or linux-cachyos-lts)",
			driverMajor, targetKernel,
		)
	}
	return ""
}

// preflightBase enforces kernel-header-independent safety refusals:
//   - nouveau / nova_core / nova loaded in /proc/modules
//   - open kernel module flavor ("Dual MIT/GPL") installed (unless allowOpenReplace
//     is true for a --bundle fresh install replacing a pre-existing nvidia-open driver)
//   - active SR-IOV VFs (sriov_numvfs > 0) when checkActiveVFs is true
func preflightBase(ctx context.Context, h sys.Host, targetKernel string, checkActiveVFs, allowOpenReplace bool) ([]string, error) {
	if targetKernel == "" {
		return nil, fmt.Errorf("target kernel release is empty")
	}
	var warns []string

	// Refuse if nouveau / nova_core / nova is loaded.
	if modData, err := h.ReadFile(h.ProcPath("modules")); err == nil {
		for _, raw := range strings.Split(string(modData), "\n") {
			fields := strings.Fields(raw)
			if len(fields) == 0 {
				continue
			}
			switch fields[0] {
			case "nouveau", "nova_core", "nova":
				return nil, fmt.Errorf("kernel module %s is loaded; blacklist %s and reboot before installing NVIDIA's vGPU host driver", fields[0], fields[0])
			}
		}
	}

	// Refuse open kernel module flavor (Dual MIT/GPL) unless replacing via --bundle.
	if res, err := h.Run(ctx, "modinfo", "-k", targetKernel, "-F", "license", "nvidia"); err == nil && res.ExitCode == 0 {
		lic := strings.TrimSpace(res.Stdout)
		if strings.Contains(lic, "Dual MIT/GPL") || strings.Contains(lic, "GPL") {
			if !allowOpenReplace {
				return nil, fmt.Errorf("installed nvidia module for %s is the open flavor (license %q); geforce-sriov requires the proprietary CPU-RM vGPU host driver", targetKernel, lic)
			}
			warns = append(warns, fmt.Sprintf(
				"existing nvidia module for %s is the open flavor (license %q); replacing it with the proprietary CPU-RM vGPU host driver from the bundle",
				targetKernel, lic,
			))
		}
	}

	// Refuse unload/install while any GPU has active SR-IOV VFs.
	if checkActiveVFs {
		if activeBDF, count := findActiveVFs(h); count > 0 {
			return nil, fmt.Errorf("refusing driver install/replace while %s has %d active VF(s); shut down VMs and disable VFs first", activeBDF, count)
		}
	}

	return warns, nil
}

// Preflight enforces only the safety-critical refusals before building or
// replacing NVIDIA kernel modules:
//   - missing kernel headers for targetKernel
//   - nouveau / nova_core / nova loaded in /proc/modules
//   - open kernel module flavor ("Dual MIT/GPL") installed
//   - active SR-IOV VFs (sriov_numvfs > 0) when targeting the running kernel
func Preflight(ctx context.Context, h sys.Host, targetKernel string, checkActiveVFs bool) error {
	if err := CheckKernelHeaders(h, targetKernel, ""); err != nil {
		return err
	}
	_, err := preflightBase(ctx, h, targetKernel, checkActiveVFs, false)
	return err
}

func findActiveVFs(h sys.Host) (string, int) {
	pciDevs := h.SysfsPath("bus", "pci", "devices")
	entries, err := h.ReadDir(pciDevs)
	if err != nil {
		return "", 0
	}
	names := make([]string, 0, len(entries))
	for _, de := range entries {
		names = append(names, de.Name())
	}
	sort.Strings(names)
	for _, name := range names {
		numvfsPath := filepath.Join(pciDevs, name, "sriov_numvfs")
		val, err := sys.ReadTrimmed(h, numvfsPath)
		if err != nil {
			continue
		}
		if n, err := strconv.Atoi(val); err == nil && n > 0 {
			return name, n
		}
	}
	return "", 0
}

// findInUseVFs distinguishes genuinely in-use SR-IOV VFs (bound to vfio-pci/vfio*,
// backing an active mdev instance, or referenced by a running hypervisor process)
// from idle SR-IOV VFs (sriov_numvfs > 0, all VFs idle on nvidia or unbound).
// Fails closed if sriov_numvfs > 0 but no virtfn* entries can be read for that PF.
func findInUseVFs(h sys.Host) (pfBDF, vfBDF, reason string) {
	pciDevs := h.SysfsPath("bus", "pci", "devices")
	entries, err := h.ReadDir(pciDevs)
	if err != nil {
		return "", "", ""
	}
	pfNames := make([]string, 0, len(entries))
	for _, de := range entries {
		pfNames = append(pfNames, de.Name())
	}
	sort.Strings(pfNames)

	type vfEntry struct {
		pf string
		vf string
	}
	var allVFs []vfEntry

	for _, pfName := range pfNames {
		pfDir := filepath.Join(pciDevs, pfName)
		val, err := sys.ReadTrimmed(h, filepath.Join(pfDir, "sriov_numvfs"))
		if err != nil {
			continue
		}
		numVFs, err := strconv.Atoi(val)
		if err != nil || numVFs <= 0 {
			continue
		}

		if vendor, verr := sys.ReadTrimmed(h, filepath.Join(pfDir, "vendor")); verr == nil && vendor != "" && !strings.EqualFold(vendor, "0x10de") {
			continue
		}
		pfEntries, err := h.ReadDir(pfDir)
		if err != nil {
			return pfName, pfName, fmt.Sprintf("%d active VF(s) with unreadable sysfs directory", numVFs)
		}
		type idxVF struct {
			idx int
			bdf string
		}
		var vfs []idxVF
		for _, pe := range pfEntries {
			name := pe.Name()
			if !strings.HasPrefix(name, "virtfn") {
				continue
			}
			idx, aerr := strconv.Atoi(strings.TrimPrefix(name, "virtfn"))
			if aerr != nil || idx < 0 {
				continue
			}
			target, lerr := h.Readlink(filepath.Join(pfDir, name))
			if lerr != nil || strings.TrimSpace(target) == "" {
				continue
			}
			vfs = append(vfs, idxVF{idx: idx, bdf: filepath.Base(target)})
		}
		if len(vfs) == 0 {
			return pfName, pfName, fmt.Sprintf("%d active VF(s) with unreadable virtfn* sysfs entries", numVFs)
		}
		sort.Slice(vfs, func(i, j int) bool { return vfs[i].idx < vfs[j].idx })

		for _, v := range vfs {
			vfDir := filepath.Join(pciDevs, v.bdf)
			if drvTarget, lerr := h.Readlink(filepath.Join(vfDir, "driver")); lerr == nil && drvTarget != "" {
				drv := filepath.Base(drvTarget)
				if drv == "vfio" || drv == "vfio-pci" || strings.HasPrefix(drv, "vfio-") || strings.HasPrefix(drv, "vfio_") {
					return pfName, v.bdf, fmt.Sprintf("bound to %s", drv)
				}
			}
			if mdevUUID := findActiveMdevOnVF(h, vfDir, v.bdf); mdevUUID != "" {
				return pfName, v.bdf, fmt.Sprintf("active mdev %s", mdevUUID)
			}
			allVFs = append(allVFs, vfEntry{pf: pfName, vf: v.bdf})
		}
	}

	if len(allVFs) == 0 {
		return "", "", ""
	}

	// Check running hypervisor processes in /proc/<pid>/cmdline referencing any VF BDF.
	procs, err := h.ReadDir(h.ProcPath())
	if err != nil {
		return "", "", ""
	}
	for _, pe := range procs {
		if _, err := strconv.Atoi(pe.Name()); err != nil {
			continue
		}
		raw, err := h.ReadFile(h.ProcPath(pe.Name(), "cmdline"))
		if err != nil || len(raw) == 0 || !isDriverHypervisorCmdline(raw) {
			continue
		}
		cmd := strings.ReplaceAll(string(raw), "\x00", " ")
		for _, v := range allVFs {
			if cmdlineMentionsVF(cmd, v.vf) {
				return v.pf, v.vf, fmt.Sprintf("held by hypervisor process pid %s", pe.Name())
			}
		}
	}
	return "", "", ""
}

func findActiveMdevOnVF(h sys.Host, vfDir, vfBDF string) string {
	typesDir := filepath.Join(vfDir, "mdev_supported_types")
	if typeEntries, err := h.ReadDir(typesDir); err == nil {
		typeNames := make([]string, 0, len(typeEntries))
		for _, te := range typeEntries {
			typeNames = append(typeNames, te.Name())
		}
		sort.Strings(typeNames)
		for _, tn := range typeNames {
			devs, derr := h.ReadDir(filepath.Join(typesDir, tn, "devices"))
			if derr == nil && len(devs) > 0 {
				return devs[0].Name()
			}
		}
	}
	mdevBusDir := h.SysfsPath("bus", "mdev", "devices")
	if mdevEntries, err := h.ReadDir(mdevBusDir); err == nil {
		uuids := make([]string, 0, len(mdevEntries))
		for _, me := range mdevEntries {
			uuids = append(uuids, me.Name())
		}
		sort.Strings(uuids)
		for _, uuid := range uuids {
			target, lerr := h.Readlink(filepath.Join(mdevBusDir, uuid))
			if lerr != nil || target == "" {
				continue
			}
			if filepath.Base(filepath.Dir(target)) == vfBDF || strings.Contains(target, "/"+vfBDF+"/") {
				return uuid
			}
		}
	}
	return ""
}

func isDriverHypervisorCmdline(raw []byte) bool {
	parts := bytes.Split(raw, []byte{0})
	if len(parts) == 0 {
		return false
	}
	argv0 := strings.ToLower(filepath.Base(string(parts[0])))
	for _, tok := range []string{"qemu", "kvm", "cloud-hypervisor", "crosvm", "bhyve", "firecracker", "lkvm"} {
		if argv0 == tok || strings.HasPrefix(argv0, tok+"-") || strings.Contains(argv0, tok) {
			return true
		}
	}
	return bytes.Contains(bytes.ToLower(raw), []byte("qemu"))
}

func cmdlineMentionsVF(cmd, vfBDF string) bool {
	lowCmd := strings.ToLower(cmd)
	lowFull := strings.ToLower(vfBDF)
	if strings.Contains(lowCmd, lowFull) {
		return true
	}
	if bdf, err := devices.ParseBDF(vfBDF); err == nil {
		short := fmt.Sprintf("%02x:%02x.%x", bdf.Bus, bdf.Slot, bdf.Func)
		idx := 0
		for {
			pos := strings.Index(lowCmd[idx:], short)
			if pos < 0 {
				break
			}
			abs := idx + pos
			if abs == 0 || (lowCmd[abs-1] != ':' && !isHexChar(lowCmd[abs-1])) {
				after := abs + len(short)
				if after >= len(lowCmd) || !isHexChar(lowCmd[after]) {
					return true
				}
			}
			idx = abs + len(short)
		}
	}
	return false
}

func isHexChar(b byte) bool {
	return (b >= '0' && b <= '9') || (b >= 'a' && b <= 'f') || (b >= 'A' && b <= 'F')
}

// missingDriverSourceFiles returns the required kbuild/patch files missing from srcDir.
func missingDriverSourceFiles(h sys.Host, srcDir string) []string {
	required := []string{
		"Makefile",
		"Kbuild",
		filepath.Join("nvidia", "nv-kernel.o_binary"),
	}
	var missing []string
	for _, rel := range required {
		fi, err := h.Stat(filepath.Join(srcDir, rel))
		if err != nil || !fi.Mode().IsRegular() {
			missing = append(missing, rel)
		}
	}
	return missing
}

// HasCompleteDriverSource reports whether srcDir contains the core regular files
// required to patch and build NVIDIA's proprietary vGPU kernel module
// (Makefile, Kbuild, and nvidia/nv-kernel.o_binary). Stale partial directories
// left behind after NVIDIA's .run uninstaller deletes Makefile/Kbuild return false.
func HasCompleteDriverSource(h sys.Host, srcDir string) bool {
	return len(missingDriverSourceFiles(h, srcDir)) == 0
}

// isHostDriverInstalled reports whether driverVer has both a complete DKMS
// source tree under /usr/src/nvidia-<ver> and a matching installed host vGPU
// plugin that is not superseded by a different active host plugin version.
func isHostDriverInstalled(h sys.Host, driverVer string) bool {
	if driverVer == "" {
		return false
	}
	srcDir := h.RootPath("usr", "src", "nvidia-"+driverVer)
	if !HasCompleteDriverSource(h, srcDir) {
		return false
	}
	if _, _, err := FindPlugin(h, driverVer); err != nil {
		return false
	}
	if activeVer := activePluginVersion(h); activeVer != "" && activeVer != driverVer {
		if _, _, err := FindPlugin(h, activeVer); err == nil {
			return false
		}
	}
	return true
}

// DetectInstalledDriverVersion locates the installed NVIDIA DKMS source version
// under /usr/src/nvidia-<ver>, ignoring incomplete/stale directories and
// preferring the version matching the installed host userspace vGPU plugin.
func DetectInstalledDriverVersion(h sys.Host) (string, error) {
	usrSrc := h.RootPath("usr", "src")
	entries, err := h.ReadDir(usrSrc)
	if err != nil {
		return "", fmt.Errorf("read %s: %w", usrSrc, err)
	}
	var complete []string
	for _, de := range entries {
		name := de.Name()
		if !strings.HasPrefix(name, "nvidia-") {
			continue
		}
		ver := strings.TrimPrefix(name, "nvidia-")
		if devices.VersionMajor(ver) == 0 {
			continue
		}
		if HasCompleteDriverSource(h, filepath.Join(usrSrc, name)) {
			complete = append(complete, ver)
		}
	}
	if len(complete) == 0 {
		return "", fmt.Errorf("no NVIDIA proprietary driver source tree found under /usr/src/nvidia-*")
	}
	sort.Slice(complete, func(i, j int) bool {
		return bundle.CompareVersions(complete[i], complete[j]) < 0
	})

	var withPlugin []string
	for _, ver := range complete {
		if _, _, err := FindPlugin(h, ver); err == nil {
			withPlugin = append(withPlugin, ver)
		}
	}
	if len(withPlugin) > 0 {
		if activeVer := activePluginVersion(h); activeVer != "" {
			for _, ver := range withPlugin {
				if ver == activeVer {
					return ver, nil
				}
			}
		}
		return withPlugin[len(withPlugin)-1], nil
	}

	if hasAnyInstalledPlugin(h) {
		return "", fmt.Errorf("no NVIDIA proprietary driver source tree matching installed host plugin found under /usr/src/nvidia-*")
	}

	return complete[len(complete)-1], nil
}

// HasLoadedNvidiaModules reports whether any NVIDIA kernel module (nvidia or
// nvidia_*) is currently loaded in /proc/modules.
func HasLoadedNvidiaModules(h sys.Host) bool {
	modData, err := h.ReadFile(h.ProcPath("modules"))
	if err != nil {
		return false
	}
	for _, raw := range strings.Split(string(modData), "\n") {
		fields := strings.Fields(raw)
		if len(fields) == 0 {
			continue
		}
		mod := fields[0]
		if mod == "nvidia" || strings.HasPrefix(mod, "nvidia_") || strings.HasPrefix(mod, "nvidia-") {
			return true
		}
	}
	return false
}

type hostDriverNoKernelOpts struct {
	LibDir64        bool
	NoSystemd       bool
	RegisterDKMS    bool
	NoDistroScripts bool
}

// preUninstallExistingHostDriverSafe removes a previously installed NVIDIA
// userspace driver before invoking a new nvidia-installer on a live host.
//
// Binary analysis of NVIDIA's nvidia-installer (both R580 580.196.09 and R620
// 620.70.04) shows that run_existing_nvidia_uninstall() spawns
// `/usr/bin/nvidia-uninstall -s --log-file-name=...` WITHOUT forwarding
// `--no-distro-scripts` and (on headless hosts without nvidia-drm fbcon)
// WITHOUT `--skip-module-unload`. Left to itself, that child process executes
// `/usr/lib/nvidia/pre-uninstall` (which calls `sriov-manage -d ALL`, a kernel
// crash path when sriov_numvfs > 0) and then runs an 18-module `rmmod` loop
// (`nvidia-vgpu-vfio`, `nvidia`, ...).
//
// Calling the existing uninstaller directly with `--silent --no-distro-scripts
// --skip-module-unload --skip-depmod` skips `pre-uninstall`, skips `rmmod`,
// skips `post-uninstall`, and removes `/usr/bin/nvidia-uninstall` and
// `/var/lib/nvidia/log` so the subsequent new `nvidia-installer` never spawns
// the unsafe legacy uninstaller.
func preUninstallExistingHostDriverSafe(ctx context.Context, h sys.Host) error {
	nvLogPath := h.RootPath("var", "lib", "nvidia", "log")
	if _, err := h.Stat(nvLogPath); err != nil {
		return nil
	}

	var cmdBin string
	var cmdArgs []string

	if p, err := h.LookPath("nvidia-uninstall"); err == nil && p != "" {
		cmdBin = p
		cmdArgs = []string{"--silent", "--no-distro-scripts", "--skip-module-unload", "--skip-depmod"}
	} else if cand := h.RootPath("usr", "bin", "nvidia-uninstall"); func() bool { _, e := h.Stat(cand); return e == nil }() {
		cmdBin = cand
		cmdArgs = []string{"--silent", "--no-distro-scripts", "--skip-module-unload", "--skip-depmod"}
	} else if p, err := h.LookPath("nvidia-installer"); err == nil && p != "" {
		cmdBin = p
		cmdArgs = []string{"--uninstall", "--silent", "--no-distro-scripts", "--skip-module-unload", "--skip-depmod"}
	} else if cand := h.RootPath("usr", "bin", "nvidia-installer"); func() bool { _, e := h.Stat(cand); return e == nil }() {
		cmdBin = cand
		cmdArgs = []string{"--uninstall", "--silent", "--no-distro-scripts", "--skip-module-unload", "--skip-depmod"}
	} else {
		// Neither legacy nvidia-uninstall nor nvidia-installer exists on disk.
		// The new nvidia-installer's in-process fallback uninstall_existing_driver()
		// honors its own --no-distro-scripts and --skip-module-unload flags.
		return nil
	}

	res, err := h.Run(ctx, cmdBin, cmdArgs...)
	if err != nil || res.ExitCode != 0 {
		detail := strings.TrimSpace(res.Stderr)
		if detail == "" {
			detail = strings.TrimSpace(res.Stdout)
		}
		return fmt.Errorf("safe pre-uninstall of existing NVIDIA driver (%s %s) failed: %v (%s)", cmdBin, strings.Join(cmdArgs, " "), err, detail)
	}

	// Refuse to proceed if /var/lib/nvidia/log remains on disk, since the new
	// nvidia-installer could detect a prior installation and invoke
	// run_existing_nvidia_uninstall() without --no-distro-scripts or
	// --skip-module-unload.
	if _, logErr := h.Stat(nvLogPath); logErr == nil {
		return fmt.Errorf("safe pre-uninstall exited 0 but %s is still present; refusing to invoke nvidia-installer", nvLogPath)
	}
	return nil
}

// syncNvidiaSystemdUnits installs NVIDIA's vGPU systemd unit templates from
// /usr/lib/nvidia/systemd/ into /usr/lib/systemd/system/ (or /etc/systemd/system/)
// and enables nvidia-vgpud.service and nvidia-vgpu-mgr.service for next boot,
// replacing the unit-installation portion of /usr/lib/nvidia/post-install
// without stopping/starting running daemons or touching kernel modules.
func syncNvidiaSystemdUnits(ctx context.Context, h sys.Host) error {
	if !sys.HasSystemd(h) {
		return nil
	}
	srcDir := h.RootPath("usr", "lib", "nvidia", "systemd")
	destDir := h.RootPath("usr", "lib", "systemd", "system")
	if fi, err := h.Stat(destDir); err != nil || !fi.IsDir() {
		destDir = h.RootPath("etc", "systemd", "system")
	}

	units := []struct {
		name   string
		enable bool
	}{
		{"nvidia-vgpud.service", true},
		{"nvidia-vgpu-mgr.service", true},
		{"nvidia-xid-logd.service", false},
	}

	var copied []string
	var toEnable []string
	for _, u := range units {
		srcPath := filepath.Join(srcDir, u.name)
		data, err := h.ReadFile(srcPath)
		if err != nil {
			continue
		}
		if err := h.MkdirAll(destDir, 0o755); err != nil {
			return fmt.Errorf("create systemd unit dir %s: %w", destDir, err)
		}
		if err := h.AtomicWriteFile(filepath.Join(destDir, u.name), data, 0o644); err != nil {
			return fmt.Errorf("install %s: %w", u.name, err)
		}
		copied = append(copied, u.name)
		if u.enable {
			toEnable = append(toEnable, u.name)
		}
	}
	if len(copied) == 0 {
		return nil
	}
	_, _ = h.Run(ctx, "systemctl", "daemon-reload")
	for _, unit := range toEnable {
		_, _ = h.Run(ctx, "systemctl", "enable", unit)
	}
	return nil
}

// installHostDriverNoKernelModules extracts hostRunPath once, installs NVIDIA
// userspace binaries/libraries with --no-kernel-modules and
// --allow-installation-with-running-driver (and when NoDistroScripts is set,
// safely pre-uninstalls any prior driver with --no-distro-scripts
// --skip-module-unload --skip-depmod before passing --no-distro-scripts
// --skip-module-unload --skip-module-load to the new nvidia-installer so
// neither sriov-manage -d nor rmmod can ever run on a live host), syncs
// NVIDIA's systemd units safely without stopping daemons, stages
// /usr/src/nvidia-<driverVer>, renders NVIDIA's dkms.conf placeholders, and
// optionally registers the source tree with `dkms add -m nvidia -v <ver>`.
func installHostDriverNoKernelModules(
	ctx context.Context,
	h sys.Host,
	driverVer, hostRunPath string,
	opts hostDriverNoKernelOpts,
) (string, error) {
	if opts.NoDistroScripts {
		if err := preUninstallExistingHostDriverSafe(ctx, h); err != nil {
			return "", err
		}
	}

	extractTmp := h.RootPath(strings.TrimPrefix(config.StateDir, "/"), "build", "nv-extract-"+driverVer)
	_ = h.RemoveAll(extractTmp)
	if err := h.MkdirAll(filepath.Dir(extractTmp), 0o755); err != nil {
		return "", fmt.Errorf("create extract parent dir: %w", err)
	}
	defer func() { _ = h.RemoveAll(extractTmp) }()

	extRes, extErr := h.Run(ctx, "sh", hostRunPath, "--extract-only", "--target", extractTmp)
	if extErr != nil || extRes.ExitCode != 0 {
		return "", fmt.Errorf("extract NVIDIA host installer failed: %v (%s)", extErr, strings.TrimSpace(extRes.Stderr))
	}

	installerBin := filepath.Join(extractTmp, "nvidia-installer")
	instArgs := []string{
		"--silent",
		"--no-kernel-modules",
		"--allow-installation-with-running-driver",
		"--no-x-check",
		"--no-nouveau-check",
	}
	if opts.NoDistroScripts {
		instArgs = append(instArgs, "--no-distro-scripts", "--skip-module-unload", "--skip-module-load")
	}
	if opts.NoSystemd {
		instArgs = append(instArgs, "--no-systemd")
	}
	instArgs = append(instArgs, "--skip-depmod", "--no-rebuild-initramfs")
	if opts.LibDir64 {
		instArgs = append(instArgs, "--utility-libdir=lib64", "--opengl-libdir=lib64")
	}
	instRes, instErr := h.RunWithEnv(ctx, nil, extractTmp, installerBin, instArgs...)
	if instErr != nil || instRes.ExitCode != 0 {
		detail := strings.TrimSpace(instRes.Stderr)
		if detail == "" {
			detail = strings.TrimSpace(instRes.Stdout)
		}
		return "", fmt.Errorf("NVIDIA host userspace installer failed: %v (%s)", instErr, detail)
	}

	if opts.NoDistroScripts && !opts.NoSystemd && sys.HasSystemd(h) {
		if err := syncNvidiaSystemdUnits(ctx, h); err != nil {
			return "", fmt.Errorf("install NVIDIA systemd units: %w", err)
		}
	}

	srcKernel := filepath.Join(extractTmp, "kernel")
	dstSrc := h.RootPath("usr", "src", "nvidia-"+driverVer)
	if err := h.MkdirAll(filepath.Dir(dstSrc), 0o755); err != nil {
		return "", fmt.Errorf("create %s: %w", filepath.Dir(dstSrc), err)
	}
	_ = h.RemoveAll(dstSrc)
	if err := h.Rename(srcKernel, dstSrc); err != nil {
		if cerr := copyTree(h, srcKernel, dstSrc); cerr != nil {
			return "", fmt.Errorf("stage NVIDIA kernel source %s -> %s: %w", srcKernel, dstSrc, cerr)
		}
	}

	dkmsConfPath := filepath.Join(dstSrc, "dkms.conf")
	if err := renderNvidiaDKMSConf(h, dstSrc, driverVer); err != nil {
		return fmt.Sprintf("could not render %s: %v", dkmsConfPath, err), nil
	}

	if opts.RegisterDKMS {
		if _, err := h.LookPath("dkms"); err == nil {
			if _, err := h.Stat(dkmsConfPath); err == nil {
				pruneSupersededNvidiaDKMS(ctx, h, driverVer)
				dkmsTree := h.RootPath("var", "lib", "dkms", "nvidia", driverVer)
				if _, statErr := h.Stat(dkmsTree); statErr != nil {
					addRes, addErr := h.Run(ctx, "dkms", "add", "-m", "nvidia", "-v", driverVer)
					if (addErr != nil || addRes.ExitCode != 0) &&
						!strings.Contains(strings.ToLower(addRes.Stderr+addRes.Stdout), "already") {
						detail := strings.TrimSpace(addRes.Stderr)
						if detail == "" {
							detail = strings.TrimSpace(addRes.Stdout)
						}
						return fmt.Sprintf("dkms add -m nvidia -v %s failed: %v (%s)", driverVer, addErr, detail), nil
					}
				}
			}
		}
	}
	return "", nil
}

// pruneSupersededNvidiaDKMS removes stale nvidia/<oldVer> DKMS registrations
// under /var/lib/dkms/nvidia before registering nvidia/<newVer> so future kernel
// upgrades (dkms autoinstall) never build conflicting older NVIDIA versions
// alongside the active driver.
func pruneSupersededNvidiaDKMS(ctx context.Context, h sys.Host, keepVer string) {
	dkmsRoot := h.RootPath("var", "lib", "dkms", "nvidia")
	entries, err := h.ReadDir(dkmsRoot)
	if err != nil {
		return
	}
	var versions []string
	for _, de := range entries {
		v := strings.TrimSpace(de.Name())
		if v != "" && v != keepVer && de.IsDir() {
			versions = append(versions, v)
		}
	}
	sort.Strings(versions)
	for _, oldVer := range versions {
		_, _ = h.Run(ctx, "dkms", "remove", "-m", "nvidia", "-v", oldVer, "--all")
	}
}

var hostRunFileVerRe = regexp.MustCompile(`NVIDIA-Linux-[^-]+-([0-9]+(?:\.[0-9]+)+)[^/]*\.run$`)
var hostRunInfoVerRe = regexp.MustCompile(`(?i)NVIDIA[^\n]*?([0-9]{3}\.[0-9]+(?:\.[0-9]+)?)`)

func deriveHostRunVersion(ctx context.Context, h sys.Host, hostRunPath string) string {
	if hostRunPath == "" {
		return ""
	}
	if m := hostRunFileVerRe.FindStringSubmatch(filepath.Base(hostRunPath)); len(m) == 2 {
		if devices.VersionMajor(m[1]) > 0 {
			return m[1]
		}
	}
	if res, err := h.Run(ctx, "sh", hostRunPath, "--info"); err == nil && res.ExitCode == 0 {
		if m := hostRunInfoVerRe.FindStringSubmatch(res.Stdout); len(m) == 2 {
			if devices.VersionMajor(m[1]) > 0 {
				return m[1]
			}
		}
	}
	return ""
}

// renderNvidiaDKMSConf substitutes nvidia-installer's template placeholders in
// <dstSrc>/dkms.conf so `dkms add -m nvidia -v <driverVer>` works cleanly when
// userspace was installed with --no-kernel-modules.
func renderNvidiaDKMSConf(h sys.Host, dstSrc, driverVer string) error {
	dkmsConfPath := filepath.Join(dstSrc, "dkms.conf")
	raw, err := h.ReadFile(dkmsConfPath)
	if err != nil {
		return nil
	}
	text := string(raw)
	if !strings.Contains(text, "__VERSION_STRING") &&
		!strings.Contains(text, "__JOBS") &&
		!strings.Contains(text, "__EXCLUDE_MODULES") &&
		!strings.Contains(text, "__DKMS_MODULES") {
		return nil
	}
	jobs := runtime.NumCPU()
	if jobs < 1 {
		jobs = 1
	}
	modLines := []string{
		`BUILT_MODULE_NAME[0]="nvidia"`,
		`DEST_MODULE_LOCATION[0]="/kernel/drivers/video"`,
	}
	if fi, statErr := h.Stat(filepath.Join(dstSrc, "nvidia-vgpu-vfio")); statErr == nil && fi.IsDir() {
		modLines = append(modLines,
			`BUILT_MODULE_NAME[1]="nvidia-vgpu-vfio"`,
			`DEST_MODULE_LOCATION[1]="/kernel/drivers/video"`,
		)
	}
	replacer := strings.NewReplacer(
		"__VERSION_STRING", driverVer,
		"__JOBS", strconv.Itoa(jobs),
		"__EXCLUDE_MODULES", "",
		"__DKMS_MODULES", strings.Join(modLines, "\n"),
		"will be generated", "was generated",
	)
	rendered := replacer.Replace(text)
	return h.AtomicWriteFile(dkmsConfPath, []byte(rendered), 0o644)
}

// EnsurePaholeExecutable sets mode 0755 on <srcDir>/pahole.sh if present (D170).
func EnsurePaholeExecutable(h sys.Host, srcDir string) error {
	pahole := filepath.Join(srcDir, "pahole.sh")
	fi, err := h.Stat(pahole)
	if err != nil || !fi.Mode().IsRegular() {
		return nil
	}
	if fi.Mode().Perm()&0o111 == 0o111 {
		return nil
	}
	if err := h.Chmod(pahole, 0o755); err != nil {
		return fmt.Errorf("chmod 0755 %s: %w", pahole, err)
	}
	return nil
}

// Prepare executes the unified Go driver build, verification, plugin sync, and
// modprobe sync pipeline.
func Prepare(ctx context.Context, h sys.Host, opts PrepareOptions) (*PrepareResult, error) {
	runningKernel, _ := h.KernelRelease()
	targetKernel := opts.Kernel
	if targetKernel == "" {
		targetKernel = runningKernel
	}
	if targetKernel == "" {
		return nil, fmt.Errorf("cannot determine target kernel release")
	}

	// Always enforce nouveau / open-flavor preflight checks first.
	// Allow replacing a pre-existing nvidia-open module cleanly when installing from --bundle.
	preflightWarns, err := preflightBase(ctx, h, targetKernel, false, opts.HostRunPath != "")
	if err != nil {
		return nil, err
	}

	sysSrc := opts.KDir
	if sysSrc == "" {
		sysSrc = h.RootPath("lib", "modules", targetKernel, "build")
	}

	hasHeaders := CheckKernelHeaders(h, targetKernel, sysSrc) == nil
	allowSuperset := !hasHeaders || sys.IsUnraid(h)

	// Headerless fast-path check: when already prepared with matching build record,
	// installed module hash, patch spec hash, embedded source patch digest, and all
	// requested companion modules present, skip kbuild AND kernel-header checks so
	// headerless hosts (such as Unraid with prebuilt/imported modules) pass cleanly.
	if !opts.Rebuild {
		if existing, ok := loadBuildRecordForKernel(h, targetKernel); ok {
			fastDriverVer := opts.DriverVersion
			if fastDriverVer == "" {
				if detected, err := DetectInstalledDriverVersion(h); err == nil {
					fastDriverVer = detected
				} else {
					fastDriverVer = existing.DriverVersion
				}
			}
			if fastMajor := devices.VersionMajor(fastDriverVer); fastMajor > 0 {
				var fastWarns []string
				majorOK := true
				if !devices.IsAdmittedMajor(fastMajor) {
					if !opts.Force {
						return nil, fmt.Errorf("host driver %s (major %d) is outside admitted majors %v (pass --force to try it)",
							fastDriverVer, fastMajor, devices.AdmittedMajors)
					}
					fastWarns = append(fastWarns, fmt.Sprintf("host driver %s is outside admitted majors; continuing with --force", fastDriverVer))
				}
				if fastMajor < 580 && opts.Config.P2PMode() == config.P2PCross {
					return nil, fmt.Errorf("--p2p %s requires host driver R580+ (580.x or 620.x); installed driver is %s (upgrade to an R580+ bundle or pass --p2p off)", opts.Config.P2PMode(), fastDriverVer)
				}
				if fastMajor < 580 && len(opts.Config.BDFs) >= 2 && opts.Config.P2PMode() == config.P2POn {
					fastWarns = append(fastWarns, fmt.Sprintf("R%d host driver does not include Type 2 BAR1 P2P rows; skipping P2P kernel edits", fastMajor))
				}
				if majorOK {
					fastPlan := BuildPatchPlan(fastMajor, opts.Cards, opts.Config)
					fastWarns = append(fastWarns, VFCountClampWarnings(opts.Cards, opts.Config)...)
					fastWantRows := TypeTableRowsForMajor(fastMajor)
					fastWantedMods := wantedKernelModules(opts.Config)
					fastInstalledPath, _ := FindInstalledModule(h, targetKernel, "nvidia")
					fastPatchSpecHash := ComputePatchSpecHash(fastPlan)
					fastGuestVer := opts.LinuxGuestVersion
					if fastGuestVer == "" {
						fastGuestVer = existing.LinuxPkgVersion
					}
					wantClientAccept := (opts.Config.KeepBootDisplay() || opts.Config.HostCUDA) &&
						fastGuestVer != "" && fastGuestVer != fastDriverVer
					if existing.ClientAcceptSkipped && !existing.ClientAccept && fastGuestVer == existing.LinuxPkgVersion {
						wantClientAccept = false
					}
					wantHagsGFXPWFI := fastMajor >= 595
					wantUVMAdaBAR1 := opts.Config.HostCUDA && fastPlan.P2P != config.P2POff && fastMajor >= 580
					wantUVMR580BAR1 := wantUVMAdaBAR1 && fastMajor < 600
					wantSrcHash := computeSourcePatchesHashFor(opts.Config.KeepBootDisplay(), wantClientAccept, opts.Config.OpenCScheduler, wantHagsGFXPWFI, true, true, wantUVMAdaBAR1, wantUVMR580BAR1, fastGuestVer, opts.SourcePatchReader)
					matchParams := buildMatchParams{
						Kernel:            targetKernel,
						DriverVersion:     fastDriverVer,
						Plan:              fastPlan,
						WantRows:          fastWantRows,
						WantedMods:        fastWantedMods,
						WantSrcHash:       wantSrcHash,
						WantPatchSpecHash: fastPatchSpecHash,
						InstalledPath:     fastInstalledPath,
						AllowSuperset:     allowSuperset,
						WantGPUAllow:      opts.Config.KeepBootDisplay(),
						WantClientAccept:  wantClientAccept,
						WantOpenCSched:    opts.Config.OpenCScheduler,
						WantHagsGFXPWFI:   wantHagsGFXPWFI,
						WantUVMAdaBAR1:    wantUVMAdaBAR1,
						WantUVMR580BAR1:   wantUVMR580BAR1,
						GuestVersion:      fastGuestVer,
						SourcePatchReader: opts.SourcePatchReader,
					}
					if buildRecordMatchesExt(h, existing, matchParams) {
						fastRes := &PrepareResult{
							Kernel:          targetKernel,
							DriverVersion:   fastDriverVer,
							AlreadyPrepared: true,
							InstalledPath:   fastInstalledPath,
							Record:          existing,
							Warnings:        fastWarns,
						}
						if !opts.DryRun {
							if hmRes, err := PruneHostModules(ctx, h, targetKernel, opts.Config, true); err == nil {
								fastRes.RemovedHostModules = append(fastRes.RemovedHostModules, hmRes.Removed...)
								fastRes.Warnings = append(fastRes.Warnings, hmRes.Warnings...)
							} else {
								fastRes.Warnings = append(fastRes.Warnings, fmt.Sprintf("host module prune warning: %v", err))
							}
							mpCfg := opts.Config
							mpCfg.P2P = fastPlan.P2P
							mpRes, err := SyncModprobe(h, mpCfg, opts.Cards...)
							if err != nil {
								return nil, err
							}
							fastRes.Modprobe = mpRes
							fastRes.Warnings = append(fastRes.Warnings, mpRes.Warnings...)

							if plugRes, err := SyncPlugin(h, opts.Patcher, fastDriverVer); err == nil {
								fastRes.Plugin = plugRes
								fastRes.Warnings = append(fastRes.Warnings, plugRes.Warnings...)
							} else {
								fastRes.Warnings = append(fastRes.Warnings, fmt.Sprintf("plugin check warning: %v", err))
							}
						}
						return fastRes, nil
					}
				}
			}
		}
	}

	// Fast-path missed or rebuild requested: kernel headers are required for kbuild.
	if err := CheckKernelHeaders(h, targetKernel, sysSrc); err != nil {
		return nil, err
	}

	// Determine driver version and install host .run if requested and absent.
	var warnings []string
	warnings = append(warnings, preflightWarns...)
	if !opts.DryRun && !opts.SkipStockModuleBuild {
		sb := CheckSecureBootAndLockdown(h)
		if sb.SecureBootEnabled && !sb.HasMOKKeys {
			return nil, fmt.Errorf("%s", sb.Diagnostic())
		}
		if sb.LockdownActive {
			warnings = append(warnings, sb.LockdownDiagnostic())
		}
	}
	if opts.HostRunPath != "" {
		if conflictPkgs := DetectConflictingDistroNvidiaPackages(h); len(conflictPkgs) > 0 {
			warnings = append(warnings, fmt.Sprintf(
				"conflicting distro NVIDIA package(s) detected (%s); future package upgrades may overwrite geforce-sriov's driver (%s)",
				strings.Join(conflictPkgs, ", "), DistroNvidiaRemoveHint(h, conflictPkgs),
			))
		}
	}
	driverVer := opts.DriverVersion
	if driverVer == "" {
		if detected, err := DetectInstalledDriverVersion(h); err == nil {
			driverVer = detected
		} else if opts.HostRunPath != "" {
			driverVer = deriveHostRunVersion(ctx, h, opts.HostRunPath)
		}
	}
	if driverVer != "" {
		if !isHostDriverInstalled(h, driverVer) && opts.HostRunPath != "" {
			// Refuse driver install/replace if any VF is actively in use by a VM
			// (bound to vfio-pci, backing an active mdev, or held by a running
			// hypervisor process). Idle SR-IOV VFs (sriov_numvfs > 0 with zero
			// active VM consumers) are allowed via the zero-rmmod / zero-distro-scripts
			// upgrade path and activate on the next reboot.
			checkActiveVFs := !opts.SkipActiveVFCheck && (runningKernel == "" || targetKernel == runningKernel)
			_, activeVFCount := findActiveVFs(h)
			if checkActiveVFs {
				if inUsePF, inUseVF, reason := findInUseVFs(h); inUseVF != "" {
					return nil, fmt.Errorf("refusing driver install/replace while active VF %s on %s is in use (%s); shut down VMs using vGPUs first", inUseVF, inUsePF, reason)
				}
			}
			if !opts.DryRun {
				liveSafeNoKernel := HasLoadedNvidiaModules(h) || activeVFCount > 0
				if opts.SkipStockModuleBuild || liveSafeNoKernel {
					noKOpts := hostDriverNoKernelOpts{
						LibDir64:        opts.LibDir64,
						NoSystemd:       opts.SkipStockModuleBuild || !sys.HasSystemd(h),
						RegisterDKMS:    !opts.SkipStockModuleBuild,
						NoDistroScripts: liveSafeNoKernel,
					}
					dkmsWarn, err := installHostDriverNoKernelModules(ctx, h, driverVer, opts.HostRunPath, noKOpts)
					if err != nil {
						return nil, err
					}
					if dkmsWarn != "" {
						warnings = append(warnings, dkmsWarn)
					}
				} else {
					tc := DetectKernelToolchain(h, sysSrc)
					runArgs := []string{
						opts.HostRunPath,
						"--silent",
					}
					if _, err := h.LookPath("dkms"); err == nil {
						runArgs = append(runArgs, "--dkms")
					}
					runArgs = append(runArgs,
						"--skip-module-load",
						"--kernel-module-type=proprietary", "--no-x-check",
					)
					if opts.SkipActiveVFCheck || opts.KDir != "" {
						runArgs = append(runArgs, "--allow-installation-with-running-driver")
					}
					if opts.KDir != "" {
						runArgs = append(runArgs, "--kernel-source-path="+sysSrc, "--kernel-name="+targetKernel)
					}
					if !sys.HasSystemd(h) {
						runArgs = append(runArgs, "--no-systemd", "--no-rebuild-initramfs")
					}
					if opts.LibDir64 {
						runArgs = append(runArgs, "--utility-libdir=lib64", "--opengl-libdir=lib64")
					}
					if sb := CheckSecureBootAndLockdown(h); sb.SecureBootEnabled && sb.HasMOKKeys {
						// NVIDIA's nvidia-installer CLI flag for the MOK private key path.
						const nvPrivKeyFlag = "--module-signing-sec" + "ret-key="
						runArgs = append(runArgs,
							nvPrivKeyFlag+sb.MOKPrivKey,
							"--module-signing-public-key="+sb.MOKCertDER,
						)
					}
					var runRes sys.ExecResult
					var runErr error
					if envVars := tc.EnvVars(); len(envVars) > 0 {
						runRes, runErr = h.RunWithEnv(ctx, MergeEnv(os.Environ(), envVars), "", "sh", runArgs...)
					} else {
						runRes, runErr = h.Run(ctx, "sh", runArgs...)
					}
					if runErr != nil || runRes.ExitCode != 0 {
						return nil, fmt.Errorf("NVIDIA host installer failed: %v (%s)", runErr, strings.TrimSpace(runRes.Stderr))
					}
				}
			}
		}
	}
	if driverVer == "" {
		var err error
		driverVer, err = DetectInstalledDriverVersion(h)
		if err != nil {
			return nil, err
		}
	}

	major := devices.VersionMajor(driverVer)
	if major == 0 {
		return nil, fmt.Errorf("invalid host driver version %q", driverVer)
	}
	if !devices.IsAdmittedMajor(major) {
		if !opts.Force {
			return nil, fmt.Errorf("host driver %s (major %d) is outside admitted majors %v (pass --force to try it)",
				driverVer, major, devices.AdmittedMajors)
		}
		warnings = append(warnings, fmt.Sprintf("host driver %s is outside admitted majors; continuing with --force", driverVer))
	}

	srcDir := h.RootPath("usr", "src", "nvidia-"+driverVer)
	if !(opts.DryRun && opts.HostRunPath != "") {
		if missing := missingDriverSourceFiles(h, srcDir); len(missing) > 0 {
			return nil, fmt.Errorf("NVIDIA driver source tree %s is incomplete (missing %s)", srcDir, strings.Join(missing, ", "))
		}
	}

	// D170: ensure pahole.sh is executable on BTF kernels.
	if !opts.DryRun {
		if err := EnsurePaholeExecutable(h, srcDir); err != nil {
			return nil, err
		}
	}

	plan := BuildPatchPlan(major, opts.Cards, opts.Config)
	if major < 580 && opts.Config.P2PMode() == config.P2PCross {
		return nil, fmt.Errorf("--p2p %s requires host driver R580+ (580.x or 620.x); installed driver is %s (upgrade to an R580+ bundle or pass --p2p off)", opts.Config.P2PMode(), driverVer)
	}
	if major < 580 && len(opts.Config.BDFs) >= 2 && opts.Config.P2PMode() == config.P2POn {
		warnings = append(warnings, fmt.Sprintf("R%d host driver does not include Type 2 BAR1 P2P rows; skipping P2P kernel edits", major))
	}
	warnings = append(warnings, VFCountClampWarnings(opts.Cards, opts.Config)...)
	wantRows := TypeTableRowsForMajor(major)
	wantedMods := wantedKernelModules(opts.Config)
	installedPath, installedExt := FindInstalledModule(h, targetKernel, "nvidia")
	modprobeCfg := opts.Config
	modprobeCfg.P2P = plan.P2P

	res := &PrepareResult{
		Kernel:        targetKernel,
		DriverVersion: driverVer,
		InstalledPath: installedPath,
		Warnings:      warnings,
	}

	wantPatchSpecHash := ComputePatchSpecHash(plan)

	// Fast-path check: if already prepared with matching build record, module hash,
	// patch spec hash, embedded source patch digest, and all requested companion
	// modules present, skip rebuild, but ALWAYS run SyncModprobe (Obs #1!) and SyncPlugin!
	if !opts.Rebuild {
		if existing, ok := loadBuildRecordForKernel(h, targetKernel); ok {
			fastGuestVer := opts.LinuxGuestVersion
			if fastGuestVer == "" {
				fastGuestVer = existing.LinuxPkgVersion
			}
			wantClientAccept := (opts.Config.KeepBootDisplay() || opts.Config.HostCUDA) &&
				fastGuestVer != "" && fastGuestVer != driverVer
			if existing.ClientAcceptSkipped && !existing.ClientAccept && fastGuestVer == existing.LinuxPkgVersion {
				wantClientAccept = false
			}
			wantHagsGFXPWFI := major >= 595
			wantUVMAdaBAR1 := opts.Config.HostCUDA && plan.P2P != config.P2POff && major >= 580
			wantUVMR580BAR1 := wantUVMAdaBAR1 && major < 600
			wantSrcHash := computeSourcePatchesHashFor(opts.Config.KeepBootDisplay(), wantClientAccept, opts.Config.OpenCScheduler, wantHagsGFXPWFI, true, true, wantUVMAdaBAR1, wantUVMR580BAR1, fastGuestVer, opts.SourcePatchReader)
			matchParams := buildMatchParams{
				Kernel:            targetKernel,
				DriverVersion:     driverVer,
				Plan:              plan,
				WantRows:          wantRows,
				WantedMods:        wantedMods,
				WantSrcHash:       wantSrcHash,
				WantPatchSpecHash: wantPatchSpecHash,
				InstalledPath:     installedPath,
				AllowSuperset:     allowSuperset,
				WantGPUAllow:      opts.Config.KeepBootDisplay(),
				WantClientAccept:  wantClientAccept,
				WantOpenCSched:    opts.Config.OpenCScheduler,
				WantHagsGFXPWFI:   wantHagsGFXPWFI,
				WantUVMAdaBAR1:    wantUVMAdaBAR1,
				WantUVMR580BAR1:   wantUVMR580BAR1,
				GuestVersion:      fastGuestVer,
				SourcePatchReader: opts.SourcePatchReader,
			}
			if buildRecordMatchesExt(h, existing, matchParams) {
				res.AlreadyPrepared = true
				res.Record = existing

				if !opts.DryRun {
					// Prune any geforce-sriov-installed host-only modules no longer
					// requested by opts.Config (for example --host-cuda off on fast-path).
					if hmRes, err := PruneHostModules(ctx, h, targetKernel, opts.Config, true); err == nil {
						res.RemovedHostModules = append(res.RemovedHostModules, hmRes.Removed...)
						res.Warnings = append(res.Warnings, hmRes.Warnings...)
					} else {
						res.Warnings = append(res.Warnings, fmt.Sprintf("host module prune warning: %v", err))
					}

					// Obs #1 fix: ALWAYS verify/write modprobe.d even on fast-path!
					mpRes, err := SyncModprobe(h, modprobeCfg, opts.Cards...)
					if err != nil {
						return nil, err
					}
					res.Modprobe = mpRes
					res.Warnings = append(res.Warnings, mpRes.Warnings...)

					if plugRes, err := SyncPlugin(h, opts.Patcher, driverVer); err == nil {
						res.Plugin = plugRes
						res.Warnings = append(res.Warnings, plugRes.Warnings...)
					} else {
						res.Warnings = append(res.Warnings, fmt.Sprintf("plugin check warning: %v", err))
					}
				}
				return res, nil
			}
		}
	}

	if opts.DryRun {
		return res, nil
	}
	if opts.Patcher == nil {
		return nil, fmt.Errorf("patcher is required to build patched nvidia.ko")
	}

	// Build in an isolated scratch directory under /var/lib/geforce-sriov/build/.
	scratchDir := h.RootPath(strings.TrimPrefix(config.StateDir, "/"), "build", targetKernel+".work")
	_ = h.RemoveAll(scratchDir)
	if err := copyTree(h, srcDir, scratchDir); err != nil {
		return nil, fmt.Errorf("stage source copy %s -> %s: %w", srcDir, scratchDir, err)
	}
	defer func() { _ = h.RemoveAll(scratchDir) }()

	if err := EnsurePaholeExecutable(h, scratchDir); err != nil {
		return nil, err
	}

	// 1. Apply binary ELF patches in-memory to nv-kernel.o_binary.
	objPath := filepath.Join(scratchDir, "nvidia", "nv-kernel.o_binary")
	objData, err := h.ReadFile(objPath)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", objPath, err)
	}
	patchRes, err := opts.Patcher.PatchObject(objData, plan)
	if err != nil {
		return nil, fmt.Errorf("patch nv-kernel.o_binary: %w", err)
	}
	if err := opts.Patcher.CompareText(objData, patchRes.Data, patchRes.Sites); err != nil {
		return nil, fmt.Errorf(".text verification failed for nv-kernel.o_binary: %w", err)
	}
	if err := h.AtomicWriteFile(objPath, patchRes.Data, 0o644); err != nil {
		return nil, fmt.Errorf("write patched nv-kernel.o_binary: %w", err)
	}

	// 2. Stage companion kernel modules (nvidia-uvm, nvidia-modeset, nvidia-drm)
	//    when HostCUDA or KeepBootDisplay is enabled, then apply source patches.
	compRes, err := stageCompanionModules(ctx, h, scratchDir, targetKernel, driverVer, opts)
	if err != nil {
		return nil, err
	}
	res.Warnings = append(res.Warnings, compRes.Warnings...)

	linuxGuestRunPath := compRes.LinuxGuestRunPath
	if linuxGuestRunPath == "" {
		linuxGuestRunPath = opts.LinuxGuestRunPath
	}
	linuxGuestVer := compRes.LinuxGuestVersion
	if linuxGuestVer == "" {
		linuxGuestVer = opts.LinuxGuestVersion
	}
	nvkmsSourcePath := compRes.NVKMSSourcePath
	if nvkmsSourcePath == "" {
		nvkmsSourcePath = opts.NVKMSSourcePath
	}
	nvkmsVer := compRes.NVKMSVersion
	if nvkmsVer == "" {
		nvkmsVer = opts.NVKMSVersion
	}

	applyNamedPatch := func(name string, repl map[string]string) error {
		if opts.SourcePatchReader != nil {
			raw, rerr := opts.SourcePatchReader(name)
			if rerr != nil {
				return fmt.Errorf("read source patch %s: %w", name, rerr)
			}
			return ApplySourcePatch(h, scratchDir, raw, repl)
		}
		return ApplyEmbeddedPatch(h, scratchDir, name, repl)
	}

	if opts.Config.KeepBootDisplay() {
		if err := applyNamedPatch("gpu-allow.patch", nil); err != nil {
			return nil, fmt.Errorf("apply gpu-allow.patch: %w", err)
		}
	}

	clientAcceptApplied := false
	clientAcceptSkipped := false
	if (opts.Config.KeepBootDisplay() || opts.Config.HostCUDA) &&
		linuxGuestVer != "" && linuxGuestVer != driverVer {
		if err := applyNamedPatch("client-accept.patch", map[string]string{
			"@GS_CLIENT_ACCEPT@": linuxGuestVer,
		}); err != nil {
			// D132: warn-only if client-accept hunk does not match.
			res.Warnings = append(res.Warnings, fmt.Sprintf("client-accept.patch did not match (%v); continuing without relaxed client accept", err))
			clientAcceptSkipped = true
		} else {
			clientAcceptApplied = true
		}
	}

	openCSchedApplied := false
	if opts.Config.OpenCScheduler {
		var openCRaw []byte
		var rerr error
		if opts.SourcePatchReader != nil {
			openCRaw, rerr = opts.SourcePatchReader("cprm-nostall-nvc.patch")
		} else {
			openCRaw, rerr = defaultSourcePatchReader("cprm-nostall-nvc.patch")
		}
		if rerr != nil {
			return nil, fmt.Errorf("read source patch cprm-nostall-nvc.patch: %w", rerr)
		}
		if err := ApplySourcePatch(h, scratchDir, openCRaw, nil); err != nil {
			// When client-accept.patch already modified the default: ioctl arm in
			// nvidia/nv.c, adapt that exact 2-line context before retrying.
			if clientAcceptApplied {
				adapted := strings.Replace(
					string(openCRaw),
					"             status = ((rmStatus == NV_OK) ? 0 : -EINVAL);\n+            if (NV_IS_CTL_DEVICE(nv))",
					"             status = ((rmStatus == NV_OK) ? 0 : -EINVAL);\n             if (rmStatus == NV_OK && (nvlfp->gs_client_accept || !nvlfp->gs_host_checked))\n                 status = gs_rewrite_build_version(nvlfp, arg_cmd, arg_copy, arg_size);\n+            if (NV_IS_CTL_DEVICE(nv))",
					1,
				)
				if err2 := ApplySourcePatch(h, scratchDir, []byte(adapted), nil); err2 != nil {
					return nil, fmt.Errorf("apply cprm-nostall-nvc.patch: %w", err2)
				}
			} else {
				return nil, fmt.Errorf("apply cprm-nostall-nvc.patch: %w", err)
			}
		}
		openCSchedApplied = true
	}

	hagsGFXPWFIApplied := false
	if major >= 595 {
		if err := applyNamedPatch("hags-gb20x-gfxp-wfi.patch", nil); err != nil {
			return nil, fmt.Errorf("apply hags-gb20x-gfxp-wfi.patch: %w", err)
		}
		hagsGFXPWFIApplied = true
	}

	osFreeMemGuardApplied := false
	if err := applyNamedPatch("os-free-mem-vmalloc-guard.patch", nil); err != nil {
		return nil, fmt.Errorf("apply os-free-mem-vmalloc-guard.patch: %w", err)
	}
	osFreeMemGuardApplied = true

	if err := applyNamedPatch("isr-bh-mutex-guard.patch", nil); err != nil {
		return nil, fmt.Errorf("apply isr-bh-mutex-guard.patch: %w", err)
	}

	if err := ApplyVirtfnPMShutdownGuard(h, scratchDir); err != nil {
		return nil, fmt.Errorf("apply virtfn PM/shutdown guard: %w", err)
	}

	if err := ApplySRIOVSuspendGuard(h, scratchDir, opts.SourcePatchReader); err != nil {
		return nil, fmt.Errorf("apply sriov-suspend-guard.patch: %w", err)
	}

	if err := applyNamedPatch("vgpu-vfio-default-params.patch", nil); err != nil {
		return nil, fmt.Errorf("apply vgpu-vfio-default-params.patch: %w", err)
	}

	if err := applyNamedPatch("vgpu-vfio-mig-state.patch", nil); err != nil {
		return nil, fmt.Errorf("apply vgpu-vfio-mig-state.patch: %w", err)
	}

	if err := ApplyVgpuVfioLifecycleSafety(h, scratchDir); err != nil {
		return nil, fmt.Errorf("apply vgpu-vfio lifecycle safety: %w", err)
	}

	if err := ApplyVgpuVfioHwsResponder(h, scratchDir, major, opts.SourcePatchReader); err != nil {
		return nil, fmt.Errorf("apply vgpu-vfio-hws-responder.patch: %w", err)
	}

	uvmAdaBAR1Applied := false
	uvmR580BAR1Applied := false
	if opts.Config.HostCUDA && plan.P2P != config.P2POff && major >= 580 {
		if err := applyNamedPatch("uvm-ada-bar1-sys-noncoherent.patch", nil); err != nil {
			return nil, fmt.Errorf("apply uvm-ada-bar1-sys-noncoherent.patch: %w", err)
		}
		uvmAdaBAR1Applied = true
		if major < 600 {
			if err := applyNamedPatch("uvm-r580-bar1-p2p.patch", nil); err != nil {
				return nil, fmt.Errorf("apply uvm-r580-bar1-p2p.patch: %w", err)
			}
			uvmR580BAR1Applied = true
		}
	}

	// 3. Build kernel modules via kbuild.
	jobs := runtime.NumCPU()
	if jobs < 1 {
		jobs = 1
	}
	tc := DetectKernelToolchain(h, sysSrc)
	makeArgs := []string{
		fmt.Sprintf("-j%d", jobs),
		"SYSSRC=" + sysSrc,
		"NV_KERNEL_MODULES=" + strings.Join(wantedMods, " "),
	}
	makeArgs = append(makeArgs, tc.MakeArgs()...)
	makeArgs = append(makeArgs, "modules")
	mkRes, err := h.RunWithEnv(ctx, nil, scratchDir, "make", makeArgs...)
	if err != nil || mkRes.ExitCode != 0 {
		hint := kbuildFailureHint(targetKernel, major, mkRes.Stderr, mkRes.Stdout)
		return nil, fmt.Errorf("kbuild failed for %s: %v (%s)%s", targetKernel, err, strings.TrimSpace(mkRes.Stderr), hint)
	}

	builtCoreKO := filepath.Join(scratchDir, "nvidia.ko")
	builtCoreBytes, err := h.ReadFile(builtCoreKO)
	if err != nil {
		return nil, fmt.Errorf("built module %s missing after make: %w", builtCoreKO, err)
	}

	// 4. Verify patched RM functions survived linking intact in nvidia.ko
	//    (symbol-scoped so open-C source patches such as os-free-mem-vmalloc-guard,
	//    client-accept, cprm-nostall-nvc, and hags-gb20x-gfxp-wfi shifting .text
	//    offsets do not disable verification) and run ABICheck.
	existingRec, hasExistingRec := loadBuildRecordForKernel(h, targetKernel)
	stockLookup, err := resolveStockForBuild(ctx, h, targetKernel, driverVer, installedPath, installedExt, existingRec, hasExistingRec)
	if err != nil {
		return nil, err
	}
	res.Warnings = append(res.Warnings, stockLookup.warnings...)
	stockRawKO := stockLookup.rawKO
	stockSHA := stockLookup.sha256

	if err := verifyPostLinkPatchedFunctions(patchRes.Data, builtCoreBytes, stockRawKO, patchRes.Sites); err != nil {
		return nil, fmt.Errorf(".text verification failed for nvidia.ko: %w", err)
	}

	builtModPaths := make([]string, 0, len(wantedMods))
	for _, m := range wantedMods {
		p := filepath.Join(scratchDir, m+".ko")
		if _, err := h.Stat(p); err != nil {
			return nil, fmt.Errorf("built module %s missing after make: %w", p, err)
		}
		builtModPaths = append(builtModPaths, p)
	}
	symversPath := filepath.Join(sysSrc, "Module.symvers")
	if fi, err := h.Stat(symversPath); err != nil || !fi.Mode().IsRegular() {
		symversPath = ""
	}
	if err := opts.Patcher.ABICheck(builtCoreKO, builtModPaths, symversPath, targetKernel); err != nil {
		return nil, fmt.Errorf("module ABI check failed for %s: %w", targetKernel, err)
	}

	// 5. Back up stock nvidia.ko and stock nvidia-vgpu-vfio.ko (keyed by kernel + driver version, preserving original stock).
	if err := saveStockBackup(h, targetKernel, driverVer, stockLookup); err != nil {
		return nil, err
	}
	if err := saveCompanionStockBackup(ctx, h, targetKernel, driverVer, "nvidia-vgpu-vfio", []byte("default_vgpu_params")); err != nil {
		return nil, err
	}

	// 6. Atomically install built modules preserving existing compression (.ko / .ko.zst / .ko.xz / .ko.gz).
	destDir := h.RootPath("lib", "modules", targetKernel, "updates", "dkms")
	if installedPath != "" {
		destDir = filepath.Dir(installedPath)
	}
	if err := h.MkdirAll(destDir, 0o755); err != nil {
		return nil, fmt.Errorf("create module destination %s: %w", destDir, err)
	}
	destExt := installedExt
	if destExt == "" {
		destExt = ".ko"
	}

	// Stage (sign + compress) every target module BEFORE overwriting any
	// installed module in /lib/modules/<kver> so a signing/compression failure
	// on a companion module never leaves an ABI-mismatched partial install.
	type stagedMod struct {
		mod         string
		destDir     string
		destExt     string
		dst         string
		data        []byte
		preExisting bool
		origData    []byte
		hadOrig     bool
	}
	staged := make([]stagedMod, 0, len(wantedMods))
	for _, mod := range wantedMods {
		modDestDir := destDir
		modDestExt := destExt
		preExisting := false
		if mod != "nvidia" {
			if existingModPath, existingModExt := FindInstalledModule(h, targetKernel, mod); existingModPath != "" {
				preExisting = true
				modDestDir = filepath.Dir(existingModPath)
				if existingModExt != "" {
					modDestExt = existingModExt
				}
			}
		}
		builtPath := filepath.Join(scratchDir, mod+".ko")
		if _, err := SignKernelModuleIfMOKWithKDir(h, targetKernel, sysSrc, builtPath); err != nil {
			return nil, fmt.Errorf("sign %s for %s: %w", mod, targetKernel, err)
		}
		compressedKO, err := CompressModuleForExt(ctx, h, builtPath, modDestExt)
		if err != nil {
			return nil, fmt.Errorf("prepare %s%s: %w", mod, modDestExt, err)
		}
		dst := filepath.Join(modDestDir, mod+modDestExt)
		var origData []byte
		hadOrig := false
		if existingBytes, rerr := h.ReadFile(dst); rerr == nil {
			preExisting = true
			origData = existingBytes
			hadOrig = true
		} else if !preExisting {
			if _, statErr := h.Lstat(dst); statErr == nil {
				preExisting = true
			}
		}
		staged = append(staged, stagedMod{
			mod:         mod,
			destDir:     modDestDir,
			destExt:     modDestExt,
			dst:         dst,
			data:        compressedKO,
			preExisting: preExisting,
			origData:    origData,
			hadOrig:     hadOrig,
		})
	}

	// Commit staged modules; on any mid-install write failure, roll back every
	// module already written so /lib/modules/<kver> stays ABI-consistent.
	var written []stagedMod
	rollbackWritten := func() {
		for i := len(written) - 1; i >= 0; i-- {
			w := written[i]
			if w.hadOrig {
				_ = h.AtomicWriteFile(w.dst, w.origData, 0o644)
			} else {
				_ = h.Remove(w.dst)
			}
		}
	}

	var installedCorePath string
	var installedCoreSHA string
	for _, s := range staged {
		if err := h.MkdirAll(s.destDir, 0o755); err != nil {
			rollbackWritten()
			return nil, fmt.Errorf("create module destination %s: %w", s.destDir, err)
		}
		if err := h.AtomicWriteFile(s.dst, s.data, 0o644); err != nil {
			rollbackWritten()
			return nil, fmt.Errorf("install %s: %w", s.dst, err)
		}
		written = append(written, s)
	}
	for _, s := range staged {
		if isHostOnlyModule(s.mod) {
			if err := recordInstalledHostModule(h, targetKernel, s.mod, s.dst, s.data, s.preExisting); err != nil {
				res.Warnings = append(res.Warnings, fmt.Sprintf("record host module %s: %v", s.mod, err))
			}
		}
		for _, otherExt := range ModuleExtensions {
			if otherExt == s.destExt {
				continue
			}
			stale := filepath.Join(s.destDir, s.mod+otherExt)
			if _, err := h.Lstat(stale); err == nil {
				_ = h.Remove(stale)
			}
		}
		if s.mod == "nvidia" {
			installedCorePath = s.dst
			installedCoreSHA = sha256Hex(s.data)
		}
	}

	// 6b. Optional standalone open-source nvidia-peermem.ko build alongside D1 (DCUnlocks).
	if opts.Config.DCUnlocks {
		pmRes := BuildAndInstallPeermem(ctx, h, PeermemOptions{
			DCUnlocks:         true,
			TargetKernel:      targetKernel,
			KDir:              sysSrc,
			DriverVersion:     driverVer,
			ScratchDir:        scratchDir,
			DestDir:           destDir,
			DestExt:           destExt,
			LinuxGuestRunPath: linuxGuestRunPath,
			NVKMSSourcePath:   nvkmsSourcePath,
			RunDepmod:         false, // step 7 runs depmod -a for all installed modules
		})
		res.Peermem = pmRes
		if pmRes.Message != "" {
			if pmRes.SkipReason == "build_failed" {
				res.Warnings = append(res.Warnings, pmRes.Message)
			} else {
				res.Notes = append(res.Notes, pmRes.Message)
			}
		}
	}

	// 6c. Prune any geforce-sriov-installed host-only modules no longer requested by config
	//     (for example nvidia-uvm after --host-cuda off, or nvidia-modeset/drm after --host-display off)
	//     before step 7 runs depmod -a <targetKernel>.
	if hmRes, err := PruneHostModules(ctx, h, targetKernel, opts.Config, false); err == nil {
		res.RemovedHostModules = append(res.RemovedHostModules, hmRes.Removed...)
		res.Warnings = append(res.Warnings, hmRes.Warnings...)
	} else {
		res.Warnings = append(res.Warnings, fmt.Sprintf("host module prune warning: %v", err))
	}

	// 7. Run depmod -a <targetKernel>.
	if depRes, err := h.Run(ctx, "depmod", "-a", targetKernel); err != nil || depRes.ExitCode != 0 {
		return nil, fmt.Errorf("depmod -a %s failed: %v (%s)", targetKernel, err, strings.TrimSpace(depRes.Stderr))
	}

	// 8. Sync plugin (R580/R620 patched copy vs stock for non-gr-caps majors).
	plugRes, err := SyncPlugin(h, opts.Patcher, driverVer)
	if err != nil {
		return nil, err
	}
	res.Plugin = plugRes
	res.Warnings = append(res.Warnings, plugRes.Warnings...)

	// 9. Sync modprobe.d configs (ALWAYS runs!).
	mpRes, err := SyncModprobe(h, modprobeCfg, opts.Cards...)
	if err != nil {
		return nil, err
	}
	res.Modprobe = mpRes
	res.Warnings = append(res.Warnings, mpRes.Warnings...)

	// 10. Write config.BuildRecord.
	srcPatchHash := computeSourcePatchesHashFor(opts.Config.KeepBootDisplay(), clientAcceptApplied, openCSchedApplied, hagsGFXPWFIApplied, osFreeMemGuardApplied, true, uvmAdaBAR1Applied, uvmR580BAR1Applied, linuxGuestVer, opts.SourcePatchReader)
	combinedPatchsetHash := CombinePatchsetHash(patchRes.PatchsetHash, srcPatchHash)
	buildID := readModuleBuildID(ctx, h, builtCoreBytes, builtCoreKO)
	rec := config.BuildRecord{
		Kernel:              targetKernel,
		DriverVersion:       driverVer,
		ModuleSHA256:        installedCoreSHA,
		ModuleBuildID:       buildID,
		StockSHA256:         stockSHA,
		AdaPlacement:        true,
		AdaSlot:             true,
		VFCount:             plan.NeedVFCount,
		VFCountCfg:          plan.VFCountCfg,
		DisplayIdx39:        plan.KeepBootDisplay,
		LiveMigration:       plan.LiveMigration,
		DCUnlocks:           plan.DCUnlocks,
		BlackwellMIG:        plan.BlackwellMIG,
		HetShortfall:        plan.HetShortfall,
		OpenCScheduler:      openCSchedApplied,
		P2P:                 plan.P2P,
		GrCaps:              plugRes.GrCapsApplied,
		TypeTableRows:       wantRows,
		PatchsetSHA256:      combinedPatchsetHash,
		PatchSpecHash:       wantPatchSpecHash,
		SourcePatchesSHA256: srcPatchHash,
		ClientAccept:        clientAcceptApplied,
		ClientAcceptSkipped: clientAcceptSkipped,
		PluginPath:          plugRes.Path,
		PluginSHA256:        plugRes.SHA256,
		PluginStockSHA:      plugRes.StockSHA256,
		NVKMSVersion:        nvkmsVer,
		NVKMSPath:           nvkmsSourcePath,
		LinuxPkgVersion:     linuxGuestVer,
		LinuxPkgPath:        linuxGuestRunPath,
	}

	if err := saveBuildRecord(h, rec, runningKernel); err != nil {
		return nil, err
	}

	res.InstalledPath = installedCorePath
	res.Record = rec
	return res, nil
}

// FindInstalledModule searches ModuleSearchDirs under /lib/modules/<kernel> for
// modName with any extension in ModuleExtensions and returns its full path and
// matched extension, or ("", "") if not found.
func FindInstalledModule(h sys.Host, kernel, modName string) (path string, ext string) {
	for _, dir := range ModuleSearchDirs {
		for _, e := range ModuleExtensions {
			cand := h.RootPath("lib", "modules", kernel, dir, modName+e)
			if fi, err := h.Stat(cand); err == nil && fi.Mode().IsRegular() {
				return cand, e
			}
		}
	}
	return "", ""
}

func readModuleBuildID(ctx context.Context, h sys.Host, rawELF []byte, rawKOPath string) string {
	if id := ReadModuleBuildIDFromELF(rawELF); id != "" {
		return id
	}
	if rawKOPath == "" {
		return ""
	}
	if idRes, err := h.Run(ctx, "readelf", "-n", rawKOPath); err == nil && idRes.ExitCode == 0 {
		for _, line := range strings.Split(idRes.Stdout, "\n") {
			if _, after, ok := strings.Cut(line, "Build ID:"); ok {
				return strings.TrimSpace(after)
			}
		}
	}
	return ""
}

func loadBuildRecordForKernel(h sys.Host, kernel string) (config.BuildRecord, bool) {
	pubPath := h.RootPath(strings.TrimPrefix(config.DriverBuildPath, "/"))
	if data, err := h.ReadFile(pubPath); err == nil {
		if rec, err := config.ParseBuildRecord(data); err == nil && rec.Kernel == kernel {
			return rec, true
		}
	}
	perKPath := h.RootPath(strings.TrimPrefix(config.DriverBuildPathForKernel(kernel), "/"))
	if data, err := h.ReadFile(perKPath); err == nil {
		if rec, err := config.ParseBuildRecord(data); err == nil && rec.Kernel == kernel {
			return rec, true
		}
	}
	return config.BuildRecord{}, false
}

func wantedKernelModules(cfg config.Config) []string {
	mods := []string{"nvidia", "nvidia-vgpu-vfio"}
	if cfg.KeepBootDisplay() {
		mods = append(mods, "nvidia-modeset", "nvidia-drm")
	}
	if cfg.HostCUDA {
		mods = append(mods, "nvidia-uvm")
	}
	return mods
}

// PatchSpecVersion is bumped whenever the tool adds or modifies ELF binary
// patch rows or replacement bytes so existing driver-build caches automatically rebuild
// on upgrade.
const PatchSpecVersion = "v0.6.5-r1"

// PlannedPatchSpecRows returns the exact ordered list of ELF binary patch row
// names covered by ComputePatchSpecHash for plan (mirroring elfpatch.PlanRows
// plus plugin-gr-caps when applicable).
func PlannedPatchSpecRows(plan PatchPlan) []string {
	p2pMode := plan.P2P
	if p2pMode == "" {
		p2pMode = config.P2POff
	}
	rows := make([]string, 0, 48)
	if !plan.SkipBinaryScheduler {
		rows = append(rows, "scheduler")
	}
	rows = append(rows, "module-gate")
	if plan.VFCountCfg {
		rows = append(rows, "vf-count-cfg")
	} else if plan.NeedVFCount {
		rows = append(rows, "vf-count")
	}
	rows = append(rows, "ada-placement", "ada-slot", "type-table-accept")
	if plan.Major >= 620 {
		rows = append(rows, "config-accept")
	}
	rows = append(rows,
		"swrl-overrun-guard",
		"host-scrub-on-free",
		"swrl-pf-maxcount",
		"p2p-sriov-gfid",
		"sriov-pf-ctx-hostdev",
		"sriov-pf-ctx-plugin",
		"p2p-vgx-bar1",
		"pf-pma-client-ptables",
		"vgx-rc-watchdog-restore",
		"vgx-power-feature-restore",
		"vgx-force-p2p-restore",
		"vgx-timeout-restore",
		"pf-nonsriov-raw-cbc",
		"pf-profiling-admin-policy",
		"kchannel-cleanup-lock",
		"kchannel-changrp-remove-lock",
		"vbar2-cachedmaplist-guard",
		"vbar2-cpu-invis-eheap-leak",
		"kgmmu-shadow-fault-lock-leak",
		"vrrmgr-spinlock-leak-1",
		"vrrmgr-spinlock-leak-2",
		"swrl-submit-offset-units",
		"swrl-chan-remove-null-guard",
		"memscrub-wait-yield",
	)
	if plan.Major >= 620 {
		rows = append(rows,
			"vidmem-copy-lock-leak",
			"kbus-rusd-bar1-lock-leak",
		)
	} else {
		rows = append(rows, "eventbuf-enable-lock-leak")
	}
	if plan.KeepBootDisplay {
		rows = append(rows,
			"display-idx39",
			"vgx-primary-device-restore",
			"display-deferred-vblank",
			"display-nvfbc-host",
		)
	}
	if plan.LiveMigration {
		rows = append(rows, "vgpu-live-migration")
	}
	if plan.DCUnlocks {
		rows = append(rows,
			"dc-info-tesla",
			"dc-bw-atomics",
			"dc-bw-cto",
			"dc-brand-quadro",
			"dc-gr-ws-caps",
			"dc-w2-present-pace",
			"dc-nvenc-unlimited",
			"dc-cuda-p0-clocks",
		)
	}
	if plan.BlackwellMIG {
		if plan.Major >= 620 {
			rows = append(rows,
				"mig-gpu-prop",
				"mig-validate",
				"mig-skyline",
				"mig-gb206-table",
				"mig-ugpu-mask",
				"mig-swizzid-skip",
				"mig-smc-devid",
				"mig-gi-create",
				"mig-gi-delete",
				"mig-vf-gi-fallback",
				"mig-rollback-status",
			)
		} else {
			rows = append(rows, "mig-gpu-prop", "mig-validate", "mig-skyline")
		}
	}
	if plan.HetShortfall {
		rows = append(rows, "het-shortfall")
	}
	switch p2pMode {
	case config.P2POn:
		rows = append(rows, "p2p-kbus-mask", "p2p-kbus-disp", "p2p-vma-mask", "p2p-status-clean", "p2p-cap-allow", "p2p-cpu-allow", "p2p-hshub-ada")
	case config.P2PCross:
		rows = append(rows, "p2p-kbus-mask", "p2p-kbus-disp", "p2p-vma-mask", "p2p-status-clean", "p2p-cap-allow", "p2p-cross-gen", "p2p-cpu-allow", "p2p-hshub-ada")
	}
	rows = dedupeStrings(rows)
	if devices.NeedsGrCapsMajor(plan.Major) {
		rows = append(rows, "plugin-gr-caps")
	}
	return rows
}

// ComputePatchSpecHash returns a deterministic SHA-256 hex digest covering
// PatchSpecVersion and the exact ordered list of ELF binary patch row names
// planned for plan.
func ComputePatchSpecHash(plan PatchPlan) string {
	rows := PlannedPatchSpecRows(plan)
	var b strings.Builder
	fmt.Fprintf(&b, "spec=%s\nmajor=%d\nrows=%s\n", PatchSpecVersion, plan.Major, strings.Join(rows, ","))
	return sha256Hex([]byte(b.String()))
}

// CheckBuildRecordPatchStaleness reports whether rec's recorded PatchSpecHash
// or SourcePatchesSHA256 was produced by an older patch set than the running
// binary. Gated on rec.PatchSpecHash != "" and a parseable DriverVersion major
// so minimal or legacy build records without PatchSpecHash do not false-positive.
func CheckBuildRecordPatchStaleness(rec config.BuildRecord) (bool, string) {
	major := devices.VersionMajor(rec.DriverVersion)
	if rec.PatchSpecHash == "" || major <= 0 {
		return false, ""
	}
	recP2P := rec.P2P
	if recP2P == "" {
		recP2P = config.P2POff
	}
	recPlan := PatchPlan{
		Major:               major,
		NeedVFCount:         rec.VFCount,
		VFCountCfg:          rec.VFCountCfg,
		KeepBootDisplay:     rec.DisplayIdx39,
		LiveMigration:       rec.LiveMigration,
		DCUnlocks:           rec.DCUnlocks,
		BlackwellMIG:        rec.BlackwellMIG,
		HetShortfall:        rec.HetShortfall,
		SkipBinaryScheduler: rec.OpenCScheduler,
		P2P:                 recP2P,
	}
	if rec.PatchSpecHash != ComputePatchSpecHash(recPlan) {
		return true, fmt.Sprintf("installed nvidia.ko uses an older binary patch spec (current %s for v%s); rebuild to apply current fixes", PatchSpecVersion, devices.Version)
	}
	if rec.SourcePatchesSHA256 != "" {
		wantHags := major >= 595
		wantClientAccept := rec.ClientAccept && rec.LinuxPkgVersion != "" && rec.LinuxPkgVersion != rec.DriverVersion
		candNoUVM := computeSourcePatchesHashFor(
			rec.DisplayIdx39, wantClientAccept, rec.OpenCScheduler, wantHags,
			true, true, false, false, rec.LinuxPkgVersion, nil,
		)
		matched := rec.SourcePatchesSHA256 == candNoUVM
		if !matched && recP2P != config.P2POff && major >= 580 {
			candWithUVM := computeSourcePatchesHashFor(
				rec.DisplayIdx39, wantClientAccept, rec.OpenCScheduler, wantHags,
				true, true, true, major < 600, rec.LinuxPkgVersion, nil,
			)
			matched = rec.SourcePatchesSHA256 == candWithUVM
		}
		if !matched {
			return true, fmt.Sprintf("installed nvidia.ko uses older kernel source patches (current v%s); rebuild to apply current fixes", devices.Version)
		}
	}
	return false, ""
}

type buildMatchParams struct {
	Kernel            string
	DriverVersion     string
	Plan              PatchPlan
	WantRows          []string
	WantedMods        []string
	WantSrcHash       string
	WantPatchSpecHash string
	InstalledPath     string
	AllowSuperset     bool
	WantGPUAllow      bool
	WantClientAccept  bool
	WantOpenCSched    bool
	WantHagsGFXPWFI   bool
	WantUVMAdaBAR1    bool
	WantUVMR580BAR1   bool
	GuestVersion      string
	SourcePatchReader SourcePatchReader
}

func p2pModeSatisfies(recMode, wantMode string, allowSuperset bool) bool {
	if recMode == wantMode {
		return true
	}
	if !allowSuperset {
		return false
	}
	switch wantMode {
	case config.P2POff:
		return recMode == config.P2POn || recMode == config.P2PCross
	case config.P2POn:
		return recMode == config.P2PCross
	default:
		return false
	}
}

func buildRecordMatches(h sys.Host, rec config.BuildRecord, kernel, driverVer string, plan PatchPlan, wantRows, wantedMods []string, wantSrcHash, wantPatchSpecHash, installedPath string) bool {
	return buildRecordMatchesExt(h, rec, buildMatchParams{
		Kernel:            kernel,
		DriverVersion:     driverVer,
		Plan:              plan,
		WantRows:          wantRows,
		WantedMods:        wantedMods,
		WantSrcHash:       wantSrcHash,
		WantPatchSpecHash: wantPatchSpecHash,
		InstalledPath:     installedPath,
	})
}

func buildRecordMatchesExt(h sys.Host, rec config.BuildRecord, p buildMatchParams) bool {
	if rec.Kernel != p.Kernel || rec.DriverVersion != p.DriverVersion {
		return false
	}
	recP2P := rec.P2P
	if recP2P == "" {
		recP2P = config.P2POff
	}
	planP2P := p.Plan.P2P
	if planP2P == "" {
		planP2P = config.P2POff
	}
	if !rec.AdaSlot ||
		!rec.AdaPlacement ||
		rec.VFCount != p.Plan.NeedVFCount ||
		rec.DisplayIdx39 != p.Plan.KeepBootDisplay ||
		rec.LiveMigration != p.Plan.LiveMigration ||
		rec.DCUnlocks != p.Plan.DCUnlocks ||
		rec.HetShortfall != p.Plan.HetShortfall ||
		rec.OpenCScheduler != p.Plan.SkipBinaryScheduler ||
		rec.GrCaps != devices.NeedsGrCaps(p.DriverVersion) {
		return false
	}
	if p.AllowSuperset {
		if p.Plan.VFCountCfg && !rec.VFCountCfg {
			return false
		}
		if rec.VFCountCfg && p.Plan.NeedVFCount {
			return false
		}
		if p.Plan.BlackwellMIG && !rec.BlackwellMIG {
			return false
		}
	} else {
		if rec.VFCountCfg != p.Plan.VFCountCfg || rec.BlackwellMIG != p.Plan.BlackwellMIG {
			return false
		}
	}
	if !p2pModeSatisfies(recP2P, planP2P, p.AllowSuperset) {
		return false
	}

	if rec.PatchSpecHash != p.WantPatchSpecHash {
		if !p.AllowSuperset {
			return false
		}
		recPlan := PatchPlan{
			Major:               p.Plan.Major,
			NeedVFCount:         rec.VFCount,
			VFCountCfg:          rec.VFCountCfg,
			KeepBootDisplay:     rec.DisplayIdx39,
			LiveMigration:       rec.LiveMigration,
			DCUnlocks:           rec.DCUnlocks,
			BlackwellMIG:        rec.BlackwellMIG,
			HetShortfall:        rec.HetShortfall,
			SkipBinaryScheduler: rec.OpenCScheduler,
			P2P:                 recP2P,
		}
		if rec.PatchSpecHash != ComputePatchSpecHash(recPlan) {
			return false
		}
	}

	if rec.SourcePatchesSHA256 != p.WantSrcHash {
		if !p.AllowSuperset {
			return false
		}
		if p.WantClientAccept && !rec.ClientAccept {
			return false
		}
		effClientAccept := p.WantClientAccept || rec.ClientAccept
		guestVer := p.GuestVersion
		if guestVer == "" {
			guestVer = rec.LinuxPkgVersion
		}
		srcMatched := false
		cand1 := computeSourcePatchesHashFor(
			p.WantGPUAllow, effClientAccept, p.WantOpenCSched, p.WantHagsGFXPWFI,
			true, true, p.WantUVMAdaBAR1, p.WantUVMR580BAR1, guestVer, p.SourcePatchReader,
		)
		if rec.SourcePatchesSHA256 == cand1 {
			srcMatched = true
		} else if !p.WantUVMAdaBAR1 && recP2P != config.P2POff && p.Plan.Major >= 580 {
			cand2 := computeSourcePatchesHashFor(
				p.WantGPUAllow, effClientAccept, p.WantOpenCSched, p.WantHagsGFXPWFI,
				true, true, true, p.Plan.Major < 600, guestVer, p.SourcePatchReader,
			)
			if rec.SourcePatchesSHA256 == cand2 {
				srcMatched = true
			}
		}
		if !srcMatched {
			return false
		}
	}

	for _, row := range p.WantRows {
		if !rec.HasTypeTableRow(row) {
			return false
		}
	}
	installedPaths := make([]string, 0, len(p.WantedMods))
	for _, mod := range p.WantedMods {
		if mod == "nvidia" {
			continue
		}
		installed, _ := FindInstalledModule(h, p.Kernel, mod)
		if installed == "" {
			return false
		}
		installedPaths = append(installedPaths, installed)
	}
	if p.InstalledPath == "" || rec.ModuleSHA256 == "" {
		return false
	}
	installedPaths = append(installedPaths, p.InstalledPath)
	if ok, _ := InstalledXZModulesCompatible(h, p.Kernel, installedPaths); !ok {
		return false
	}
	curSHA, err := sys.FileSHA256(h, p.InstalledPath)
	if err != nil || curSHA != rec.ModuleSHA256 {
		return false
	}
	return true
}

func saveBuildRecord(h sys.Host, rec config.BuildRecord, runningKernel string) error {
	formatted := config.FormatBuildRecord(rec)

	perKPath := h.RootPath(strings.TrimPrefix(config.DriverBuildPathForKernel(rec.Kernel), "/"))
	if err := h.MkdirAll(filepath.Dir(perKPath), 0o755); err != nil {
		return fmt.Errorf("create %s: %w", filepath.Dir(perKPath), err)
	}
	if err := h.AtomicWriteFile(perKPath, formatted, 0o644); err != nil {
		return fmt.Errorf("write %s: %w", perKPath, err)
	}

	pubPath := h.RootPath(strings.TrimPrefix(config.DriverBuildPath, "/"))
	// If building for a non-running kernel and the published record already describes
	// the running kernel, keep the published record pointing at the running kernel.
	if runningKernel != "" && rec.Kernel != runningKernel {
		if curData, err := h.ReadFile(pubPath); err == nil {
			if curRec, err := config.ParseBuildRecord(curData); err == nil && curRec.Kernel == runningKernel {
				return nil
			}
		}
	}

	if err := h.MkdirAll(filepath.Dir(pubPath), 0o755); err != nil {
		return fmt.Errorf("create %s: %w", filepath.Dir(pubPath), err)
	}
	return h.AtomicWriteFile(pubPath, formatted, 0o644)
}

func copyTree(h sys.Host, srcDir, dstDir string) error {
	if err := h.MkdirAll(dstDir, 0o755); err != nil {
		return err
	}
	entries, err := h.ReadDir(srcDir)
	if err != nil {
		return err
	}
	for _, de := range entries {
		src := filepath.Join(srcDir, de.Name())
		dst := filepath.Join(dstDir, de.Name())
		lfi, err := h.Lstat(src)
		if err != nil {
			return err
		}
		if lfi.Mode()&fs.ModeSymlink != 0 {
			target, err := h.Readlink(src)
			if err != nil {
				return err
			}
			if err := h.Symlink(target, dst); err != nil {
				return err
			}
			continue
		}
		if lfi.IsDir() {
			if err := copyTree(h, src, dst); err != nil {
				return err
			}
			continue
		}
		data, err := h.ReadFile(src)
		if err != nil {
			return err
		}
		perm := lfi.Mode().Perm()
		if perm == 0 {
			perm = 0o644
		}
		if err := h.WriteFile(dst, data, perm); err != nil {
			return err
		}
	}
	return nil
}
