// SPDX-License-Identifier: MIT

package unraid

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"path/filepath"
	"strings"

	"github.com/noon-at-cgn/geforce-sriov/internal/config"
	"github.com/noon-at-cgn/geforce-sriov/internal/devices"
	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
	"github.com/noon-at-cgn/geforce-sriov/internal/vm"
)

func shellSingleQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func validateBinDir(binDir string) error {
	if strings.ContainsAny(binDir, "\x00\r\n") {
		return fmt.Errorf("invalid bin directory %q: must not contain NUL or newline characters", binDir)
	}
	return nil
}

// RenderRCScript renders the thin Slackware /etc/rc.d/rc.geforce-sriov wrapper.
func RenderRCScript(binDir string) string {
	if strings.TrimSpace(binDir) == "" {
		binDir = DefaultBinDir
	}
	binPath := filepath.Join(binDir, "geforce-sriov")
	return fmt.Sprintf(`#!/bin/sh
# SPDX-License-Identifier: MIT
# geforce-sriov %s: Slackware / Unraid RC wrapper.

CLI=%s
LOG=%s

libvirt_mounted() {
  [ -d /etc/libvirt ] || return 1
  if [ -r /proc/mounts ]; then
    awk '$2 == "/etc/libvirt" && $3 != "rootfs" && $3 != "tmpfs" { found=1 } END { exit !found }' /proc/mounts
    return $?
  fi
  command -v mountpoint >/dev/null 2>&1 && mountpoint -q /etc/libvirt
}

sync_libvirt_if_mounted() {
  if [ -x "$CLI" ] && libvirt_mounted; then
    "$CLI" unraid emhttp-started >> "$LOG" 2>&1 || true
  fi
}

case "${1:-}" in
  start)
    "$CLI" activate
    rc=$?
    if [ "$rc" -eq 0 ]; then
      sync_libvirt_if_mounted
    fi
    exit "$rc"
    ;;
  stop)
    exec "$CLI" unraid stop-daemons
    ;;
  restart)
    "$CLI" unraid stop-daemons || true
    "$CLI" activate
    rc=$?
    if [ "$rc" -eq 0 ]; then
      sync_libvirt_if_mounted
    fi
    exit "$rc"
    ;;
  status)
    exec "$CLI" status
    ;;
  *)
    echo "Usage: $0 {start|stop|restart|status}" >&2
    exit 2
    ;;
esac
`, devices.Version, shellSingleQuote(binPath), shellSingleQuote(BootLogPath))
}

// InstallRCScript writes /etc/rc.d/rc.geforce-sriov (0755) atomically if changed.
func InstallRCScript(h sys.Host, binDir string) (bool, error) {
	if err := validateBinDir(binDir); err != nil {
		return false, err
	}
	content := []byte(RenderRCScript(binDir))
	dest := rootRel(h, RCScriptPath)
	if existing, err := h.ReadFile(dest); err == nil && bytes.Equal(existing, content) {
		_ = h.Chmod(dest, 0o755)
		return false, nil
	}
	if err := h.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return false, fmt.Errorf("create %s: %w", filepath.Dir(dest), err)
	}
	if err := h.AtomicWriteFile(dest, content, 0o755); err != nil {
		return false, fmt.Errorf("write %s: %w", dest, err)
	}
	_ = h.Chmod(dest, 0o755)
	return true, nil
}

// RenderEmhttpDisksMountedHook renders /usr/local/emhttp/plugins/geforce-sriov/event/disks_mounted.
// Unraid runs disks_mounted before rc.libvirt mounts libvirt.img onto /etc/libvirt,
// so this hook verifies /etc/libvirt is backed by a real mount in /proc/mounts
// before invoking emhttp-started (never writing a shadowed file onto rootfs/tmpfs).
func RenderEmhttpDisksMountedHook(binDir string) string {
	if strings.TrimSpace(binDir) == "" {
		binDir = DefaultBinDir
	}
	binPath := filepath.Join(binDir, "geforce-sriov")
	return fmt.Sprintf(`#!/bin/sh
# SPDX-License-Identifier: MIT
# geforce-sriov %s: Unraid emhttp disks_mounted event hook.
# Verifies /etc/libvirt is backed by a mounted filesystem before installing the libvirt QEMU hook.
set -eu
CLI=%s
LOG=%s
libvirt_mounted() {
  [ -d /etc/libvirt ] || return 1
  if [ -r /proc/mounts ]; then
    awk '$2 == "/etc/libvirt" && $3 != "rootfs" && $3 != "tmpfs" { found=1 } END { exit !found }' /proc/mounts
    return $?
  fi
  command -v mountpoint >/dev/null 2>&1 && mountpoint -q /etc/libvirt
}
if [ -x "$CLI" ]; then
  if libvirt_mounted; then
    "$CLI" unraid emhttp-started >> "$LOG" 2>&1 || true
  else
    echo "geforce-sriov: /etc/libvirt is not mounted yet during disks_mounted; deferring libvirt hook install until libvirt.img mounts" >> "$LOG" 2>&1 || true
  fi
fi
exit 0
`, devices.Version, shellSingleQuote(binPath), shellSingleQuote(BootLogPath))
}

// RenderEmhttpStartedHook renders /usr/local/emhttp/plugins/geforce-sriov/event/started.
// Unraid runs emhttp event scripts after array start (once libvirt.img mounts /etc/libvirt).
func RenderEmhttpStartedHook(binDir string) string {
	if strings.TrimSpace(binDir) == "" {
		binDir = DefaultBinDir
	}
	binPath := filepath.Join(binDir, "geforce-sriov")
	return fmt.Sprintf(`#!/bin/sh
# SPDX-License-Identifier: MIT
# geforce-sriov %s: Unraid emhttp started event hook.
# Installs the managed libvirt QEMU hook and prepares vGPU domains after libvirt.img mounts /etc/libvirt.
set -eu
CLI=%s
libvirt_mounted() {
  [ -d /etc/libvirt ] || return 1
  if [ -r /proc/mounts ]; then
    awk '$2 == "/etc/libvirt" && $3 != "rootfs" && $3 != "tmpfs" { found=1 } END { exit !found }' /proc/mounts
    return $?
  fi
  command -v mountpoint >/dev/null 2>&1 && mountpoint -q /etc/libvirt
}
if [ -x "$CLI" ] && libvirt_mounted; then
  "$CLI" unraid emhttp-started >> %s 2>&1 || true
fi
exit 0
`, devices.Version, shellSingleQuote(binPath), shellSingleQuote(BootLogPath))
}

// InstallEmhttpStartedHook writes the Unraid emhttp event hooks
// (/usr/local/emhttp/plugins/geforce-sriov/event/disks_mounted and event/started)
// with mode 0755, both guarded by a /proc/mounts check on /etc/libvirt.
func InstallEmhttpStartedHook(h sys.Host, binDir string) (bool, error) {
	if err := validateBinDir(binDir); err != nil {
		return false, err
	}
	hooks := []struct {
		path    string
		content []byte
	}{
		{path: EmhttpDisksMountedHookPath, content: []byte(RenderEmhttpDisksMountedHook(binDir))},
		{path: EmhttpStartedHookPath, content: []byte(RenderEmhttpStartedHook(binDir))},
	}
	changedAny := false
	for _, hook := range hooks {
		dest := rootRel(h, hook.path)
		if existing, err := h.ReadFile(dest); err == nil && bytes.Equal(existing, hook.content) {
			_ = h.Chmod(dest, 0o755)
			continue
		}
		if err := h.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
			return changedAny, fmt.Errorf("create %s: %w", filepath.Dir(dest), err)
		}
		if err := h.AtomicWriteFile(dest, hook.content, 0o755); err != nil {
			return changedAny, fmt.Errorf("write %s: %w", dest, err)
		}
		_ = h.Chmod(dest, 0o755)
		changedAny = true
	}
	return changedAny, nil
}

// isEtcLibvirtMounted reports whether /etc/libvirt exists and is backed by a
// mounted non-rootfs/non-tmpfs filesystem in /proc/mounts (for example Unraid's
// libvirt.img loop mount). Returns checkedMounts=true when /proc/mounts was
// inspected. In isolated FakeHost unit tests without /proc/mounts, falls back to
// directory existence so synthetic tests continue to work.
func isEtcLibvirtMounted(h sys.Host) (mounted bool, checkedMounts bool) {
	etcLibvirt := rootRel(h, "/etc/libvirt")
	fi, err := h.Stat(etcLibvirt)
	if err != nil || !fi.IsDir() {
		return false, false
	}
	raw, err := h.ReadFile(h.ProcPath("mounts"))
	if err != nil {
		if _, isFake := h.(*sys.FakeHost); isFake {
			return true, false
		}
		return false, false
	}
	for _, line := range strings.Split(string(raw), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 3 {
			continue
		}
		if fields[1] == "/etc/libvirt" && fields[2] != "rootfs" && fields[2] != "tmpfs" {
			return true, true
		}
	}
	return false, true
}

// InstallLibvirtHook installs the managed libvirt QEMU prepare hook under /etc/libvirt/hooks
// only when /etc/libvirt is backed by a mounted filesystem, preserving any existing custom user hook.
func InstallLibvirtHook(h sys.Host, binDir string, stdout io.Writer) error {
	if stdout == nil {
		stdout = io.Discard
	}
	mounted, checkedMounts := isEtcLibvirtMounted(h)
	if !mounted {
		if checkedMounts {
			fmt.Fprintln(stdout, "Note: /etc/libvirt is not mounted yet; skipping libvirt hook install until libvirt.img mounts.")
		}
		return nil
	}

	if strings.TrimSpace(binDir) == "" {
		binDir = DefaultBinDir
	}
	content := []byte(vm.RenderLibvirtQEMUHook(binDir))
	binPath := filepath.Join(binDir, "geforce-sriov")

	dropInDir := rootRel(h, vm.LibvirtHookDropInDir)
	if dfi, err := h.Stat(dropInDir); err == nil && dfi.IsDir() {
		dest := rootRel(h, vm.LibvirtHookDropIn)
		if existing, err := h.ReadFile(dest); err == nil && bytes.Equal(existing, content) {
			_ = h.Chmod(dest, 0o755)
			return nil
		}
		if err := h.AtomicWriteFile(dest, content, 0o755); err != nil {
			return fmt.Errorf("write %s: %w", vm.LibvirtHookDropIn, err)
		}
		_ = h.Chmod(dest, 0o755)
		fmt.Fprintf(stdout, "Installed libvirt QEMU prepare hook at %s.\n", vm.LibvirtHookDropIn)
		return nil
	}

	mainHook := rootRel(h, vm.LibvirtHookMainPath)
	if existing, err := h.ReadFile(mainHook); err == nil {
		if !strings.Contains(string(existing), vm.LibvirtHookMarker) {
			fmt.Fprintf(stdout, "Note: custom %s exists and was not modified; add: [ \"$2\" = \"prepare\" ] && [ \"$3\" = \"begin\" ] && %s vm prepare-libvirt \"$1\"\n",
				vm.LibvirtHookMainPath, binPath)
			return nil
		}
		if bytes.Equal(existing, content) {
			_ = h.Chmod(mainHook, 0o755)
			return nil
		}
		if err := h.AtomicWriteFile(mainHook, content, 0o755); err != nil {
			return fmt.Errorf("update %s: %w", vm.LibvirtHookMainPath, err)
		}
		_ = h.Chmod(mainHook, 0o755)
		fmt.Fprintf(stdout, "Updated libvirt QEMU prepare hook at %s.\n", vm.LibvirtHookMainPath)
		return nil
	}

	if err := h.MkdirAll(filepath.Dir(mainHook), 0o755); err != nil {
		return fmt.Errorf("create %s: %w", filepath.Dir(vm.LibvirtHookMainPath), err)
	}
	if err := h.AtomicWriteFile(mainHook, content, 0o755); err != nil {
		return fmt.Errorf("write %s: %w", vm.LibvirtHookMainPath, err)
	}
	_ = h.Chmod(mainHook, 0o755)
	fmt.Fprintf(stdout, "Installed libvirt QEMU prepare hook at %s.\n", vm.LibvirtHookMainPath)
	return nil
}

// HandleEmhttpStarted runs on Unraid emhttp events after libvirt.img mounts
// /etc/libvirt: installs the managed libvirt QEMU hook (never clobbering custom
// user hooks and never writing onto an unmounted tmpfs /etc/libvirt directory),
// stages any prebuilt guest-tools ISO into MEDIADIR, and prepares any domain
// carrying <geforce-sriov:vgpu> metadata.
func HandleEmhttpStarted(ctx context.Context, h sys.Host, binDir string, stdout, stderr io.Writer) error {
	if stdout == nil {
		stdout = io.Discard
	}
	if stderr == nil {
		stderr = stdout
	}
	mounted, checkedMounts := isEtcLibvirtMounted(h)
	if mounted {
		if err := InstallLibvirtHook(h, binDir, stdout); err != nil {
			return err
		}
	} else if checkedMounts {
		fmt.Fprintln(stdout, "Note: /etc/libvirt is not mounted yet; deferring libvirt hook install until libvirt.img mounts.")
	}

	// Stage prebuilt guest-tools ISO into MEDIADIR once the array mounts it,
	// without overwriting any existing combined ISO.
	mediaDir := ReadDomainMediaDir(h)
	if mfi, merr := h.Stat(rootRel(h, mediaDir)); merr == nil && mfi.IsDir() {
		dstISO := rootRel(h, filepath.Join(mediaDir, vm.GuestToolsISOName))
		if _, serr := h.Stat(dstISO); serr != nil {
			srcISO := findPrebuiltGuestISOInDir(h, rootRel(h, DefaultShareDir))
			if srcISO == "" {
				srcISO = findPrebuiltGuestISOInDir(h, rootRel(h, FlashPluginDir))
			}
			if srcISO != "" {
				if data, rerr := h.ReadFile(srcISO); rerr == nil && len(data) > 0 {
					if werr := h.AtomicWriteFile(dstISO, data, 0o644); werr == nil {
						_ = h.Chmod(dstISO, 0o644)
						fmt.Fprintf(stdout, "Staged prebuilt guest-tools ISO to %s.\n", filepath.Join(mediaDir, vm.GuestToolsISOName))
					}
				}
			}
		}
	}

	if !mounted {
		return nil
	}

	cfg := config.Default()
	if data, err := h.ReadFile(rootRel(h, config.DefaultConfigPath)); err == nil {
		if parsed, perr := config.Parse(data); perr == nil {
			cfg = parsed.Config
		}
	}

	qemuDir := rootRel(h, "/etc/libvirt/qemu")
	entries, err := h.ReadDir(qemuDir)
	if err != nil {
		return nil
	}
	for _, de := range entries {
		if de.IsDir() || !strings.HasSuffix(de.Name(), ".xml") {
			continue
		}
		domain := strings.TrimSuffix(de.Name(), ".xml")
		_ = vm.RunCommand(ctx, h, cfg, []string{"prepare-libvirt", domain}, stdout, stderr)
	}
	return nil
}

// RenderGoBlock returns the managed /boot/config/go block.
// Unraid mounts /boot as VFAT with fmask=0177 (non-executable), so the block
// checks -f, copies the static binary into RAM, sets 0755, and runs it from RAM.
func RenderGoBlock() string {
	ramBin := filepath.Join(DefaultBinDir, "geforce-sriov")
	return strings.Join([]string{
		GoBlockBegin,
		fmt.Sprintf("if [ -f %s ]; then", FlashBinaryPath),
		fmt.Sprintf("  mkdir -p %s", DefaultBinDir),
		fmt.Sprintf("  cp %s %s", FlashBinaryPath, ramBin),
		fmt.Sprintf("  chmod 0755 %s", ramBin),
		fmt.Sprintf("  %s unraid boot >> %s 2>&1", ramBin, BootLogPath),
		"fi",
		GoBlockEnd,
	}, "\n")
}

// EnsureGoScriptBlock inserts or updates the managed geforce-sriov block in /boot/config/go
// immediately before /usr/local/sbin/emhttp while preserving every existing user line verbatim.
// Writes to flash only when content actually changes.
func EnsureGoScriptBlock(h sys.Host) (bool, error) {
	goPath := rootRel(h, GoScriptPath)
	raw, err := h.ReadFile(goPath)
	var existing string
	if err != nil {
		existing = "#!/bin/bash\n"
	} else {
		existing = string(raw)
	}

	updated := upsertGoScriptBlock(existing, RenderGoBlock())
	if err == nil && existing == updated {
		return false, nil
	}
	if err := h.MkdirAll(filepath.Dir(goPath), 0o755); err != nil {
		return false, fmt.Errorf("create %s: %w", filepath.Dir(goPath), err)
	}
	if err := h.AtomicWriteFile(goPath, []byte(updated), 0o755); err != nil {
		return false, fmt.Errorf("write %s: %w", goPath, err)
	}
	return true, nil
}

// RemoveGoScriptBlock strips only the managed # BEGIN geforce-sriov .. # END geforce-sriov
// block from /boot/config/go, preserving all user lines verbatim.
func RemoveGoScriptBlock(h sys.Host) (bool, error) {
	goPath := rootRel(h, GoScriptPath)
	raw, err := h.ReadFile(goPath)
	if err != nil {
		return false, nil
	}
	existing := string(raw)
	stripped := stripGoScriptBlock(existing)
	if stripped == existing {
		return false, nil
	}
	if err := h.AtomicWriteFile(goPath, []byte(stripped), 0o755); err != nil {
		return false, fmt.Errorf("write %s: %w", goPath, err)
	}
	return true, nil
}

// HasGoScriptBlock reports whether /boot/config/go contains the managed geforce-sriov block.
func HasGoScriptBlock(h sys.Host) bool {
	raw, err := h.ReadFile(rootRel(h, GoScriptPath))
	if err != nil {
		return false
	}
	s := string(raw)
	return strings.Contains(s, GoBlockBegin) && strings.Contains(s, GoBlockEnd)
}

func stripGoScriptBlock(src string) string {
	hasTrailingNL := strings.HasSuffix(src, "\n")
	lines := strings.Split(strings.TrimSuffix(src, "\n"), "\n")
	if len(lines) == 1 && lines[0] == "" && !hasTrailingNL {
		return ""
	}
	out := make([]string, 0, len(lines))
	inBlock := false
	for _, line := range lines {
		trimmed := strings.TrimSpace(strings.TrimSuffix(line, "\r"))
		if trimmed == GoBlockBegin {
			inBlock = true
			continue
		}
		if inBlock {
			if trimmed == GoBlockEnd {
				inBlock = false
			}
			continue
		}
		out = append(out, line)
	}
	res := strings.Join(out, "\n")
	if hasTrailingNL && res != "" {
		res += "\n"
	}
	return res
}

func upsertGoScriptBlock(src, block string) string {
	useCRLF := strings.Contains(src, "\r\n")
	cleaned := stripGoScriptBlock(src)
	lines := strings.Split(strings.TrimSuffix(cleaned, "\n"), "\n")
	if len(lines) == 1 && lines[0] == "" {
		lines = nil
	}

	blockLines := strings.Split(block, "\n")
	if useCRLF {
		for i, bl := range blockLines {
			blockLines[i] = strings.TrimSuffix(bl, "\r") + "\r"
		}
	}
	emhttpIdx := -1
	for i, line := range lines {
		trimmed := strings.TrimSpace(strings.TrimSuffix(line, "\r"))
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if strings.Contains(trimmed, "/usr/local/sbin/emhttp") {
			emhttpIdx = i
			break
		}
	}

	var out []string
	if emhttpIdx >= 0 {
		out = append(out, lines[:emhttpIdx]...)
		out = append(out, blockLines...)
		out = append(out, lines[emhttpIdx:]...)
	} else {
		out = append(out, lines...)
		out = append(out, blockLines...)
	}
	return strings.Join(out, "\n") + "\n"
}
