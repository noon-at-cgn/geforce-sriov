// SPDX-License-Identifier: MIT

// Package unraid implements native Unraid OS flash persistence, Slackware RC
// integration, emhttp array-start hooks, and headerless Docker/external-headers
// module builds for geforce-sriov.
package unraid

import (
	"fmt"
	"path/filepath"
	"strings"

	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
	"github.com/noon-at-cgn/geforce-sriov/internal/vm"
)

const (
	// FlashPluginDir stores the static binary, config, RC script, source assets,
	// prebuilt guest-tools ISO, and per-kernel FAT32-safe tar.gz bundles on the
	// Unraid USB flash drive.
	FlashPluginDir         = "/boot/config/plugins/geforce-sriov"
	FlashBinaryPath        = "/boot/config/plugins/geforce-sriov/geforce-sriov"
	FlashConfigPath        = "/boot/config/plugins/geforce-sriov/config"
	FlashRCScriptPath      = "/boot/config/plugins/geforce-sriov/rc.geforce-sriov"
	FlashShareArchivePath  = "/boot/config/plugins/geforce-sriov/share.tar.gz"
	FlashShareSHA256Path   = "/boot/config/plugins/geforce-sriov/share.sha256"
	FlashModprobeDir       = "/boot/config/modprobe.d"
	PrebuiltGuestISOPrefix = "geforce-sriov-guest-tools-"
	PrebuiltGuestISOSuffix = ".iso"

	// GoScriptPath is Unraid's boot-time startup script on USB flash.
	GoScriptPath = "/boot/config/go"
	GoBlockBegin = "# BEGIN geforce-sriov"
	GoBlockEnd   = "# END geforce-sriov"

	// RCScriptPath is the Slackware-style init wrapper in RAM.
	RCScriptPath = "/etc/rc.d/rc.geforce-sriov"

	// EmhttpPluginDir holds the Unraid emhttp event hooks invoked when the array
	// mounts disks (before rc.libvirt starts autostart VMs) and after array start.
	EmhttpPluginDir            = "/usr/local/emhttp/plugins/geforce-sriov"
	EmhttpDisksMountedHookPath = "/usr/local/emhttp/plugins/geforce-sriov/event/disks_mounted"
	EmhttpStartedHookPath      = "/usr/local/emhttp/plugins/geforce-sriov/event/started"

	// SyslinuxCfgPath is inspected read-only for rescue boot guidance (never mutated).
	SyslinuxCfgPath = "/boot/syslinux/syslinux.cfg"

	// DomainCfgPath holds Unraid VM manager settings including MEDIADIR.
	DomainCfgPath     = "/boot/config/domain.cfg"
	DefaultUnraidISOs = "/mnt/user/isos"

	// BootLogPath records Unraid boot restoration and activation output.
	BootLogPath = "/var/log/geforce-sriov-boot.log"

	// DefaultBinDir is the canonical RAM binary installation directory.
	DefaultBinDir   = "/usr/local/bin"
	DefaultShareDir = "/usr/local/share/geforce-sriov"
	DefaultHookPath = "/usr/local/lib/geforce-sriov/libgeforce_sriov.so"

	// DefaultBuildImage is the default Docker build container image for headerless Unraid hosts.
	DefaultBuildImage = "debian:bookworm-slim"
)

// BundlePath returns the flash path of the per-kernel tar.gz bundle.
func BundlePath(kver string) string {
	return filepath.Join(FlashPluginDir, fmt.Sprintf("bundle-%s.tar.gz", kver))
}

// BundleSHA256Path returns the flash path of the SHA-256 checksum file for kver.
func BundleSHA256Path(kver string) string {
	return filepath.Join(FlashPluginDir, fmt.Sprintf("bundle-%s.sha256", kver))
}

// BundleManifestPath returns the flash path of the fast-status manifest sidecar for kver.
func BundleManifestPath(kver string) string {
	return filepath.Join(FlashPluginDir, fmt.Sprintf("bundle-%s.manifest", kver))
}

func isPrebuiltGuestISOName(name string) bool {
	return strings.HasPrefix(name, PrebuiltGuestISOPrefix) && strings.HasSuffix(name, PrebuiltGuestISOSuffix)
}

// findPrebuiltGuestISOInDir returns the matching geforce-sriov-guest-tools-*.iso
// regular file directly inside dir, preferring the exact current devices.Version
// and falling back to numeric semver ordering, or empty string if none exists.
func findPrebuiltGuestISOInDir(h sys.Host, dir string) string {
	return vm.FindPrebuiltGuestISOInDir(h, dir)
}

func rootRel(h sys.Host, absPath string) string {
	trimmed := strings.TrimPrefix(absPath, "/")
	if trimmed == "" {
		return h.RootPath()
	}
	return h.RootPath(trimmed)
}

// ReadDomainMediaDir reads MEDIADIR from /boot/config/domain.cfg on Unraid,
// falling back to /mnt/user/isos when unset or unreadable.
func ReadDomainMediaDir(h sys.Host) string {
	data, err := h.ReadFile(rootRel(h, DomainCfgPath))
	if err != nil {
		return DefaultUnraidISOs
	}
	for _, raw := range strings.Split(string(data), "\n") {
		line := strings.TrimSpace(strings.TrimSuffix(raw, "\r"))
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		if strings.TrimSpace(k) == "MEDIADIR" {
			val := strings.Trim(strings.TrimSpace(v), `"'`)
			val = strings.TrimRight(val, "/")
			if val != "" {
				return val
			}
		}
	}
	return DefaultUnraidISOs
}

// InspectSyslinuxRescueHint inspects /boot/syslinux/syslinux.cfg read-only and
// returns concise rescue boot guidance for geforce_sriov.skip. Never mutates syslinux.cfg.
func InspectSyslinuxRescueHint(h sys.Host) string {
	data, err := h.ReadFile(rootRel(h, SyslinuxCfgPath))
	if err == nil && strings.Contains(string(data), "geforce_sriov.skip") {
		return fmt.Sprintf("Rescue boot: %s already contains a geforce_sriov.skip entry.", SyslinuxCfgPath)
	}
	return fmt.Sprintf("Rescue boot: if a GPU boot fails, press Tab on Unraid OS at the boot menu (or edit %s) and append geforce_sriov.skip to the append line.", SyslinuxCfgPath)
}
