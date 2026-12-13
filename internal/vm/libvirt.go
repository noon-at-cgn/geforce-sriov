package vm

import (
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/noon-at-cgn/geforce-sriov/internal/activate"
	"github.com/noon-at-cgn/geforce-sriov/internal/devices"
	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
)

const (
	// LibvirtMetadataURI is the XML namespace URI for geforce-sriov custom domain metadata.
	LibvirtMetadataURI = "https://github.com/noon-at-cgn/geforce-sriov/ns/1"
	// LibvirtMetadataKey is the namespace prefix/key registered with `virsh metadata`.
	LibvirtMetadataKey = "geforce-sriov"

	// LibvirtHookMarker marks libvirt QEMU hook scripts managed by geforce-sriov so
	// setup can update them idempotently and uninstall removes only managed hooks.
	LibvirtHookMarker    = "# geforce-sriov-managed"
	LibvirtHookMainPath  = "/etc/libvirt/hooks/qemu"
	LibvirtHookDropInDir = "/etc/libvirt/hooks/qemu.d"
	LibvirtHookDropIn    = "/etc/libvirt/hooks/qemu.d/geforce-sriov"

	// AppArmorLibvirtProfilePath and AppArmorLibvirtLocalPath are the upstream
	// Ubuntu/Debian/openSUSE monolithic libvirtd AppArmor profile and local override path.
	AppArmorLibvirtProfilePath = "/etc/apparmor.d/usr.sbin.libvirtd"
	AppArmorLibvirtLocalPath   = "/etc/apparmor.d/local/usr.sbin.libvirtd"

	// AppArmorVirtqemudProfilePath and AppArmorVirtqemudLocalPath are the
	// modular virtqemud AppArmor profile and local override path (Ubuntu 24.04+,
	// Debian 13+, openSUSE Tumbleweed).
	AppArmorVirtqemudProfilePath = "/etc/apparmor.d/usr.sbin.virtqemud"
	AppArmorVirtqemudLocalPath   = "/etc/apparmor.d/local/usr.sbin.virtqemud"

	AppArmorBeginMarker = "# BEGIN geforce-sriov"
	AppArmorEndMarker   = "# END geforce-sriov"
)

// AppArmorProfileTarget pairs a libvirt AppArmor profile with its local
// override drop-in path.
type AppArmorProfileTarget struct {
	Name        string
	ProfilePath string
	LocalPath   string
}

// AppArmorLibvirtTargets lists both monolithic libvirtd and modular virtqemud
// AppArmor profiles managed by geforce-sriov.
var AppArmorLibvirtTargets = []AppArmorProfileTarget{
	{Name: "libvirtd", ProfilePath: AppArmorLibvirtProfilePath, LocalPath: AppArmorLibvirtLocalPath},
	{Name: "virtqemud", ProfilePath: AppArmorVirtqemudProfilePath, LocalPath: AppArmorVirtqemudLocalPath},
}

// IsAppArmorActive reports whether AppArmor is actively loaded in the running
// kernel (/sys/kernel/security/apparmor/profiles exists or
// /sys/module/apparmor/parameters/enabled == "Y").
func IsAppArmorActive(h sys.Host) bool {
	if h == nil {
		return false
	}
	if _, err := h.Stat(h.SysfsPath("kernel", "security", "apparmor", "profiles")); err == nil {
		return true
	}
	if val, err := sys.ReadTrimmed(h, h.SysfsPath("module", "apparmor", "parameters", "enabled")); err == nil && strings.EqualFold(val, "Y") {
		return true
	}
	return false
}

// RenderLibvirtQEMUHook renders the managed libvirt QEMU prepare hook script.
func RenderLibvirtQEMUHook(binDir string) string {
	binPath := filepath.Join(binDir, "geforce-sriov")
	if strings.TrimSpace(binDir) == "" {
		binPath = "/usr/local/bin/geforce-sriov"
	}
	return fmt.Sprintf(`#!/bin/sh
%s
# Prepare NVIDIA vGPU SR-IOV VFs (current_vgpu_type, power/control, vgpu_params)
# from domain <geforce-sriov:vgpu> metadata before QEMU starts.
set -eu
if [ "${2:-}" = "prepare" ] && [ "${3:-}" = "begin" ]; then
    exec %s vm prepare-libvirt -- "$1"
fi
exit 0
`, LibvirtHookMarker, shellSingleQuote(binPath))
}

// RenderAppArmorLibvirtLocalBlock renders the managed AppArmor local override
// block for /etc/apparmor.d/local/usr.sbin.libvirtd so confined libvirtd can
// execute the geforce-sriov QEMU prepare hook and write VF sysfs attributes.
func RenderAppArmorLibvirtLocalBlock(binDir string) string {
	binPath := filepath.Join(binDir, "geforce-sriov")
	if strings.TrimSpace(binDir) == "" {
		binPath = "/usr/local/bin/geforce-sriov"
	}
	var b strings.Builder
	b.WriteString(AppArmorBeginMarker + "\n")
	b.WriteString(binPath + " PUx,\n")
	if binPath != "/usr/local/bin/geforce-sriov" {
		b.WriteString("/usr/local/bin/geforce-sriov PUx,\n")
	}
	b.WriteString("/etc/geforce-sriov/** r,\n")
	b.WriteString("/var/lib/geforce-sriov/** r,\n")
	b.WriteString("/sys/devices/**/nvidia/current_vgpu_type rw,\n")
	b.WriteString("/sys/devices/**/nvidia/placement_id rw,\n")
	b.WriteString("/sys/devices/**/nvidia/vgpu_params rw,\n")
	b.WriteString("/sys/devices/**/power/control rw,\n")
	b.WriteString(AppArmorEndMarker + "\n")
	return b.String()
}

// UpsertAppArmorManagedBlock replaces an existing # BEGIN geforce-sriov ..
// # END geforce-sriov block or appends block cleanly while preserving all
// user rules outside the markers.
func UpsertAppArmorManagedBlock(existing, block string) (string, bool) {
	stripped, had := StripAppArmorManagedBlock(existing)
	var out strings.Builder
	if stripped != "" {
		out.WriteString(stripped)
		if !strings.HasSuffix(stripped, "\n") {
			out.WriteByte('\n')
		}
	}
	out.WriteString(block)
	updated := out.String()
	if had && updated == existing {
		return existing, false
	}
	return updated, updated != existing
}

// StripAppArmorManagedBlock removes any # BEGIN geforce-sriov .. # END geforce-sriov
// block from existing, preserving surrounding user lines untouched.
func StripAppArmorManagedBlock(existing string) (string, bool) {
	if existing == "" {
		return "", false
	}
	lines := strings.Split(existing, "\n")
	var kept []string
	inBlock := false
	removed := false
	for i, line := range lines {
		// Avoid duplicating trailing empty element from final newline.
		if i == len(lines)-1 && line == "" {
			continue
		}
		trimmed := strings.TrimSpace(line)
		if !inBlock && trimmed == AppArmorBeginMarker {
			inBlock = true
			removed = true
			continue
		}
		if inBlock {
			if trimmed == AppArmorEndMarker {
				inBlock = false
			}
			continue
		}
		kept = append(kept, line)
	}
	if !removed {
		return existing, false
	}
	if len(kept) == 0 {
		return "", true
	}
	return strings.Join(kept, "\n") + "\n", true
}

func shellSingleQuote(s string) string {
	safe := len(s) > 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '/' || c == '.' || c == '_' || c == '-') {
			safe = false
			break
		}
	}
	if safe {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// virshArgs prepends `-c qemu:///system` unless LIBVIRT_DEFAULT_URI is explicitly set,
// so non-root users in the libvirt group never silently query qemu:///session.
func virshArgs(h sys.Host, args ...string) []string {
	if h != nil && strings.TrimSpace(h.Getenv("LIBVIRT_DEFAULT_URI")) != "" {
		return args
	}
	out := make([]string, 0, len(args)+2)
	out = append(out, "-c", "qemu:///system")
	out = append(out, args...)
	return out
}

// isActiveLibvirtState treats any libvirt domain state other than "shut off"
// (including running, paused, pmsuspended, in shutdown, idle, crashed) as active.
func isActiveLibvirtState(state string) bool {
	s := strings.ToLower(strings.TrimSpace(state))
	return s != "" && s != "shut off"
}

// LibvirtVGPUMetadata describes one persisted VF -> vGPU type entry in a libvirt
// domain's <metadata> block.
type LibvirtVGPUMetadata struct {
	VF   devices.BDF
	Type int
}

// LibvirtBackend manages libvirt/KVM domains using `virsh` and Go stdlib `encoding/xml`.
type LibvirtBackend struct {
	h sys.Host
}

var _ Backend = (*LibvirtBackend)(nil)

// NewLibvirtBackend creates a libvirt hypervisor backend.
func NewLibvirtBackend(h sys.Host) *LibvirtBackend {
	return &LibvirtBackend{h: h}
}

func (b *LibvirtBackend) Name() string         { return "libvirt" }
func (b *LibvirtBackend) Kind() HypervisorKind { return HypervisorLibvirt }

// ListVMs enumerates domains via `virsh -c qemu:///system list --all --name`
// (with `/etc/libvirt/qemu/*.xml` fallback), preserving domain names with spaces.
func (b *LibvirtBackend) ListVMs(ctx context.Context) ([]VMInfo, error) {
	nameSet := make(map[string]bool)
	stateByName := make(map[string]string)
	runningByName := make(map[string]bool)

	virshOK := false
	var virshErr error
	if res, err := b.h.Run(ctx, "virsh", virshArgs(b.h, "list", "--all", "--name")...); err == nil && res.ExitCode == 0 {
		virshOK = true
		for _, raw := range strings.Split(res.Stdout, "\n") {
			name := strings.TrimSpace(raw)
			if name != "" {
				nameSet[name] = true
			}
		}
	} else if err != nil {
		virshErr = err
	} else {
		virshErr = fmt.Errorf("virsh list failed (exit %d): %s", res.ExitCode, strings.TrimSpace(res.Stderr))
	}

	dirOK := false
	var dirErr error
	xmlDir := b.h.RootPath("etc", "libvirt", "qemu")
	if entries, err := b.h.ReadDir(xmlDir); err == nil {
		dirOK = true
		for _, e := range entries {
			if !e.IsDir() && strings.HasSuffix(e.Name(), ".xml") {
				nameSet[strings.TrimSuffix(e.Name(), ".xml")] = true
			}
		}
	} else {
		dirErr = err
	}

	if !virshOK && !dirOK {
		return nil, fmt.Errorf("list libvirt domains: %w (and %s: %v)", virshErr, xmlDir, dirErr)
	}

	names := make([]string, 0, len(nameSet))
	for n := range nameSet {
		names = append(names, n)
	}
	sort.Strings(names)

	for _, name := range names {
		st, active := b.domainState(ctx, name)
		stateByName[name] = st
		runningByName[name] = active
	}

	out := make([]VMInfo, 0, len(names))
	for _, name := range names {
		raw, err := b.dumpXML(ctx, name)
		if err != nil {
			out = append(out, VMInfo{
				ID:         name,
				Name:       name,
				Hypervisor: HypervisorLibvirt,
				Running:    runningByName[name],
				State:      stateByName[name],
			})
			continue
		}
		detail, err := ParseLibvirtDomainXMLWithHost(b.h, name, raw)
		if err != nil {
			out = append(out, VMInfo{
				ID:         name,
				Name:       name,
				Hypervisor: HypervisorLibvirt,
				Running:    runningByName[name],
				State:      stateByName[name],
			})
			continue
		}
		detail.Running = runningByName[name]
		detail.State = stateByName[name]
		if detail.Running && !detail.ISOAttached {
			if rawInactive, ierr := b.dumpInactiveXML(ctx, name); ierr == nil {
				if pd, perr := ParseLibvirtDomainXMLWithHost(b.h, name, rawInactive); perr == nil && pd.ISOAttached {
					detail.ISOAttached = true
					detail.ISOSlot = pd.ISOSlot
					detail.ISOPath = pd.ISOPath
				}
			}
		}
		out = append(out, detail.VMInfo)
	}
	return out, nil
}

// GetVM fetches and parses a libvirt domain's XML definition and live state.
func (b *LibvirtBackend) GetVM(ctx context.Context, name string) (*VMDetail, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, &ErrVMNotFound{Ref: name}
	}
	raw, err := b.dumpXML(ctx, name)
	if err != nil {
		return nil, &ErrVMNotFound{Ref: name}
	}
	detail, err := ParseLibvirtDomainXMLWithHost(b.h, name, raw)
	if err != nil {
		return nil, fmt.Errorf("parse libvirt XML for domain '%s': %w", name, err)
	}
	detail.State, detail.Running = b.domainState(ctx, name)
	return detail, nil
}

// AttachVF attaches a vGPU VF to a libvirt domain as an unmanaged PCI hostdev
// (`<hostdev mode='subsystem' type='pci' managed='no'>`), saving an XML backup first.
func (b *LibvirtBackend) AttachVF(ctx context.Context, name string, opts AttachOpts) (*AttachResult, error) {
	if opts.VGPU < 0 {
		return nil, fmt.Errorf("invalid vGPU type ID %d (must be a positive integer)", opts.VGPU)
	}
	detail, err := b.GetVM(ctx, name)
	if err != nil {
		return nil, err
	}
	if detail.Running {
		st := detail.State
		if st == "" {
			st = "running"
		}
		return nil, fmt.Errorf("domain '%s' is active (%s); shut it down first", detail.ID, st)
	}
	if active, reason := activate.IsVFActiveInVM(b.h, opts.VF); active {
		return nil, fmt.Errorf("VF %s is currently active in a running VM (%s)", opts.VF, reason)
	}

	var result AttachResult
	result.VF = opts.VF
	result.VGPU = opts.VGPU
	result.Slot = libvirtHostdevAlias(opts.VF)

	// Check whether this VF is already attached.
	var existing *Attachment
	for i := range detail.HostPCIs {
		if detail.HostPCIs[i].VF == opts.VF {
			existing = &detail.HostPCIs[i]
			break
		}
	}

	existingMeta := ParseLibvirtMetadataVGPUs(detail.RawConfig)
	metaByVF := make(map[devices.BDF]int, len(existingMeta))
	for _, entry := range existingMeta {
		metaByVF[entry.VF] = entry.Type
	}

	needPCI := existing == nil || existing.IsManaged()
	needMeta := opts.VGPU > 0 && metaByVF[opts.VF] != opts.VGPU
	needLocaltime := detail.IsWindows && opts.SetLocaltime && (detail.Localtime == nil || !*detail.Localtime)
	needISO := opts.ISOPath != "" && !(detail.ISOAttached && detail.ISOPath == opts.ISOPath)

	typePath := b.h.SysfsPath("bus", "pci", "devices", opts.VF.String(), "nvidia", "current_vgpu_type")
	_, sysfsTypeExists := b.h.Stat(typePath)
	prevType := ReadVFCurrentType(b.h, opts.VF)
	needSysfsType := opts.VGPU > 0 && sysfsTypeExists == nil && prevType != opts.VGPU

	// Already attached with managed='no' and matching metadata/localtime/ISO/sysfs: idempotent no-op.
	if !needPCI && !needMeta && !needLocaltime && !needISO && !needSysfsType {
		if detail.IsWindows && (detail.Localtime == nil || !*detail.Localtime) {
			result.Warnings = append(result.Warnings, fmt.Sprintf(
				`hint: Windows domain '%s' should use <clock offset='localtime'/> (pass --localtime or run "virsh edit %s") to avoid guest clock windback`,
				detail.ID, shellSingleQuote(detail.ID),
			))
		}
		result.Changed = false
		return &result, nil
	}

	// Save XML backup before editing domain XML.
	var backupPath string
	if needPCI || needLocaltime || needMeta {
		backupPath, err = SaveVMBackup(b.h, "libvirt", detail.ID, "xml", []byte(detail.RawConfig))
		if err != nil {
			return nil, err
		}
		result.BackupPath = backupPath
		result.RestoreCmd = RestoreCommand(HypervisorLibvirt, detail.ID, backupPath)
	}

	xmlMutated := false
	rollbackXML := func() {
		if xmlMutated {
			_ = b.virshDefine(ctx, detail.ID, detail.RawConfig)
		}
	}

	localtimeApplied := false
	if needPCI {
		if existing != nil && existing.IsManaged() {
			// Rewrite managed='yes' -> managed='no' via byte-offset tag splicing + `virsh define`.
			updatedXML, err := rewriteHostdevManagedNo(detail.RawConfig, opts.VF)
			if err != nil {
				return nil, fmt.Errorf("rewrite managed='no' in domain '%s' XML: %w", detail.ID, err)
			}
			if needLocaltime {
				if ltXML, ltErr := rewriteClockLocaltime(updatedXML); ltErr == nil {
					updatedXML = ltXML
					localtimeApplied = true
				}
			}
			if err := b.virshDefine(ctx, detail.ID, updatedXML); err != nil {
				return nil, fmt.Errorf("%w (backup kept at %s)", err, backupPath)
			}
			xmlMutated = true
			result.Updated = true
		} else {
			hostdevXML := FormatLibvirtHostdevXML(opts.VF)
			tmpPath := b.h.RootPath("var", "lib", "geforce-sriov", "vm-backups", ".attach-"+sanitizeBackupName(detail.ID)+".xml")
			if err := b.h.AtomicWriteFile(tmpPath, []byte(hostdevXML), 0o600); err != nil {
				return nil, fmt.Errorf("write temporary hostdev XML: %w", err)
			}
			defer func() { _ = b.h.Remove(tmpPath) }()

			res, err := b.h.Run(ctx, "virsh", virshArgs(b.h, "attach-device", detail.ID, tmpPath, "--config")...)
			if err != nil || res.ExitCode != 0 {
				return nil, fmt.Errorf("virsh attach-device %s failed (exit %d): %s (backup kept at %s)",
					detail.ID, res.ExitCode, strings.TrimSpace(res.Stderr), backupPath)
			}
			xmlMutated = true
		}
	}

	if needLocaltime && !localtimeApplied {
		latestXML, dumpErr := b.dumpXML(ctx, detail.ID)
		if dumpErr != nil {
			if xmlMutated {
				rollbackXML()
				return nil, fmt.Errorf("read updated XML for domain '%s' before setting <clock offset='localtime'/>: %w (backup kept at %s)", detail.ID, dumpErr, backupPath)
			}
			latestXML = detail.RawConfig
		}
		ltXML, ltErr := rewriteClockLocaltime(latestXML)
		if ltErr != nil {
			rollbackXML()
			return nil, fmt.Errorf("update <clock offset='localtime'/> in domain '%s': %w (backup kept at %s)", detail.ID, ltErr, backupPath)
		}
		if err := b.virshDefine(ctx, detail.ID, ltXML); err != nil {
			rollbackXML()
			return nil, fmt.Errorf("%w (backup kept at %s)", err, backupPath)
		}
		xmlMutated = true
		localtimeApplied = true
	}

	if needMeta {
		metaByVF[opts.VF] = opts.VGPU
		if err := b.setVGPUMetadata(ctx, detail.ID, metadataMapToSortedSlice(metaByVF)); err != nil {
			rollbackXML()
			return nil, fmt.Errorf("persist vGPU metadata on domain '%s': %w (backup kept at %s)", detail.ID, err, backupPath)
		}
		xmlMutated = true
		if existing != nil && !needPCI {
			result.Updated = true
		}
	}

	// Mutate host sysfs after domain XML succeeds: wake power/control=on first,
	// then enforce A -> 0 -> B when switching an already-typed VF.
	if needSysfsType {
		_ = WriteVFPowerOn(b.h, opts.VF)
		if prevType != 0 {
			if err := WriteVFCurrentType(b.h, opts.VF, 0); err != nil {
				rollbackXML()
				return nil, fmt.Errorf("reset vGPU type %d -> 0 on VF %s: %w", prevType, opts.VF, err)
			}
		}
		if err := WriteVFCurrentType(b.h, opts.VF, opts.VGPU); err != nil {
			if prevType != 0 {
				_ = WriteVFCurrentType(b.h, opts.VF, prevType)
			}
			rollbackXML()
			return nil, fmt.Errorf("set vGPU type %d on VF %s: %w", opts.VGPU, opts.VF, err)
		}
	}

	isoChanged := false
	if needISO {
		isoRes, isoErr := b.AttachISO(ctx, detail.ID, opts.ISOPath)
		if isoErr != nil {
			result.Warnings = append(result.Warnings, fmt.Sprintf("WARNING: guest-tools ISO not attached: %v", isoErr))
		} else if isoRes != nil {
			isoChanged = isoRes.Changed
			if result.BackupPath == "" && isoRes.BackupPath != "" {
				result.BackupPath = isoRes.BackupPath
				result.RestoreCmd = isoRes.RestoreCmd
			}
			result.Warnings = append(result.Warnings, isoRes.Warnings...)
		}
	}

	if detail.IsWindows && !localtimeApplied && (detail.Localtime == nil || !*detail.Localtime) {
		result.Warnings = append(result.Warnings, fmt.Sprintf(
			`hint: Windows domain '%s' should use <clock offset='localtime'/> (pass --localtime or run "virsh edit %s") to avoid guest clock windback`,
			detail.ID, shellSingleQuote(detail.ID),
		))
	}

	result.Changed = needPCI || needLocaltime || needMeta || needSysfsType || isoChanged
	return &result, nil
}

// DetachVF removes matching PCI/mdev hostdev entries from a libvirt domain via `virsh detach-device --config`,
// updates persisted `<geforce-sriov:vgpu>` metadata, and optionally ejects the guest-tools ISO.
func (b *LibvirtBackend) DetachVF(ctx context.Context, name string, opts DetachOpts) (*DetachResult, error) {
	detail, err := b.GetVM(ctx, name)
	if err != nil {
		return nil, err
	}
	if detail.Running {
		st := detail.State
		if st == "" {
			st = "running"
		}
		return nil, fmt.Errorf("domain '%s' is active (%s); shut it down first", detail.ID, st)
	}

	var toRemove []Attachment
	remaining := 0
	for _, a := range detail.HostPCIs {
		if attachmentMatchesDetach(b.h, a, opts) {
			toRemove = append(toRemove, a)
		} else if attachmentIsOwnedVGPU(b.h, a, opts) {
			remaining++
		}
	}

	var result DetachResult
	if len(toRemove) == 0 {
		return &result, nil
	}

	backupPath, err := SaveVMBackup(b.h, "libvirt", detail.ID, "xml", []byte(detail.RawConfig))
	if err != nil {
		return nil, err
	}
	result.BackupPath = backupPath
	result.RestoreCmd = RestoreCommand(HypervisorLibvirt, detail.ID, backupPath)

	syncDetachMetadata := func(removed []Attachment) error {
		existingMeta := ParseLibvirtMetadataVGPUs(detail.RawConfig)
		if len(existingMeta) == 0 {
			return nil
		}
		metaByVF := make(map[devices.BDF]int, len(existingMeta))
		for _, entry := range existingMeta {
			metaByVF[entry.VF] = entry.Type
		}
		metaChanged := false
		for _, rem := range removed {
			if _, ok := metaByVF[rem.VF]; ok {
				delete(metaByVF, rem.VF)
				metaChanged = true
			}
		}
		if !metaChanged {
			return nil
		}
		return b.setVGPUMetadata(ctx, detail.ID, metadataMapToSortedSlice(metaByVF))
	}

	rollbackPartial := func() error {
		if len(result.Removed) == 0 {
			return nil
		}
		if rbErr := b.virshDefine(ctx, detail.ID, detail.RawConfig); rbErr != nil {
			_ = syncDetachMetadata(result.Removed)
			return rbErr
		}
		return nil
	}

	for i, a := range toRemove {
		var snippet string
		if a.ViaMdev && a.MdevUUID != "" {
			snippet = formatLibvirtMdevHostdevXML(a.MdevUUID)
		} else {
			snippet = formatLibvirtHostdevForManaged(a.VF, a.IsManaged())
		}
		tmpPath := b.h.RootPath("var", "lib", "geforce-sriov", "vm-backups", fmt.Sprintf(".detach-%s-%d.xml", sanitizeBackupName(detail.ID), i))
		if err := b.h.AtomicWriteFile(tmpPath, []byte(snippet), 0o600); err != nil {
			if rbErr := rollbackPartial(); rbErr != nil {
				return nil, fmt.Errorf("write temporary hostdev XML: %w (rollback failed: %v; backup kept at %s)", err, rbErr, backupPath)
			}
			return nil, fmt.Errorf("write temporary hostdev XML: %w (backup kept at %s)", err, backupPath)
		}
		res, runErr := b.h.Run(ctx, "virsh", virshArgs(b.h, "detach-device", detail.ID, tmpPath, "--config")...)
		_ = b.h.Remove(tmpPath)
		if runErr != nil || res.ExitCode != 0 {
			if rbErr := rollbackPartial(); rbErr != nil {
				return nil, fmt.Errorf("virsh detach-device %s for VF %s failed (exit %d): %s (rollback failed: %v; backup kept at %s)",
					detail.ID, a.VF, res.ExitCode, strings.TrimSpace(res.Stderr), rbErr, backupPath)
			}
			return nil, fmt.Errorf("virsh detach-device %s for VF %s failed (exit %d): %s (backup kept at %s)",
				detail.ID, a.VF, res.ExitCode, strings.TrimSpace(res.Stderr), backupPath)
		}
		result.Removed = append(result.Removed, a)
	}

	// Remove detached VFs from persisted <geforce-sriov:vgpu> domain metadata.
	if err := syncDetachMetadata(result.Removed); err != nil {
		result.Warnings = append(result.Warnings, fmt.Sprintf("WARNING: could not update vGPU metadata on domain '%s': %v", detail.ID, err))
	}

	// Honor opts.EjectISO when detaching the last vGPU VF.
	if opts.EjectISO && remaining == 0 {
		for _, d := range detail.Drives {
			if !d.HoldsGuestTools {
				continue
			}
			ejRes, ejErr := b.h.Run(ctx, "virsh", virshArgs(b.h, "change-media", detail.ID, d.Slot, "--eject", "--config")...)
			if ejErr != nil || ejRes.ExitCode != 0 {
				result.Warnings = append(result.Warnings, fmt.Sprintf(
					"WARNING: could not eject guest-tools ISO from %s on domain '%s': %s",
					d.Slot, detail.ID, strings.TrimSpace(ejRes.Stderr),
				))
			}
		}
	}

	result.Changed = true
	return &result, nil
}

// AttachISO attaches the guest-tools ISO to a libvirt domain using `virsh change-media`
// (`--insert` for an empty CD drive, `--update` for a CD drive that already holds media)
// or `virsh attach-disk --type cdrom --mode readonly --targetbus <sata|ide> --config`.
func (b *LibvirtBackend) AttachISO(ctx context.Context, name string, isoPath string) (*ISOResult, error) {
	detail, err := b.GetVM(ctx, name)
	if err != nil {
		return nil, err
	}
	persistDetail := detail
	if rawInactive, ierr := b.dumpInactiveXML(ctx, detail.ID); ierr == nil {
		if pd, perr := ParseLibvirtDomainXMLWithHost(b.h, detail.ID, rawInactive); perr == nil {
			persistDetail = pd
		}
	}

	liveCDs := make(map[string]DriveSlot)
	for _, d := range detail.Drives {
		if d.IsCDROM {
			liveCDs[d.Slot] = d
		}
	}

	// Check if already attached, or if an existing guest-tools or empty CD-ROM drive can be reused.
	var reuseCD *DriveSlot
	for i := range persistDetail.Drives {
		d := &persistDetail.Drives[i]
		if d.HoldsGuestTools && d.Value == isoPath {
			if detail.Running {
				if liveDrive, hasLive := liveCDs[d.Slot]; hasLive && liveDrive.Value != isoPath {
					if liveDrive.IsEmpty || liveDrive.HoldsGuestTools {
						liveMode := "--update"
						if liveDrive.IsEmpty {
							liveMode = "--insert"
						}
						cmArgs := []string{"change-media", detail.ID, d.Slot, isoPath, liveMode, "--live"}
						runRes, err := b.h.Run(ctx, "virsh", virshArgs(b.h, cmArgs...)...)
						if err != nil || runRes.ExitCode != 0 {
							return nil, fmt.Errorf("virsh change-media %s %s %s failed (exit %d): %s",
								detail.ID, d.Slot, liveMode, runRes.ExitCode, strings.TrimSpace(runRes.Stderr))
						}
						return &ISOResult{Slot: d.Slot, ISOPath: isoPath, Changed: true}, nil
					}
					mediaDesc := "another ISO"
					if liveDrive.Value != "" {
						mediaDesc = liveDrive.Value
					}
					return &ISOResult{
						Slot:    d.Slot,
						ISOPath: isoPath,
						Changed: false,
						Warnings: []string{fmt.Sprintf(
							"note: domain '%s' is running and CD drive %s currently holds %s; persistent config already points to %s, so live media was not replaced",
							detail.ID, d.Slot, mediaDesc, isoPath,
						)},
					}, nil
				}
			}
			return &ISOResult{Slot: d.Slot, ISOPath: isoPath, Changed: false}, nil
		}
		if d.HoldsGuestTools {
			reuseCD = d
		} else if d.IsEmpty && reuseCD == nil {
			reuseCD = d
		}
	}

	backupPath, err := SaveVMBackup(b.h, "libvirt", detail.ID, "xml", []byte(persistDetail.RawConfig))
	if err != nil {
		return nil, err
	}
	res := &ISOResult{
		ISOPath:    isoPath,
		BackupPath: backupPath,
		RestoreCmd: RestoreCommand(HypervisorLibvirt, detail.ID, backupPath),
	}

	if reuseCD != nil {
		res.Slot = reuseCD.Slot
		configMode := "--update"
		if reuseCD.IsEmpty {
			configMode = "--insert"
		}
		liveDrive, hasLiveCD := liveCDs[reuseCD.Slot]
		switch {
		case !detail.Running || !hasLiveCD:
			cmArgs := []string{"change-media", detail.ID, reuseCD.Slot, isoPath, configMode, "--config"}
			runRes, err := b.h.Run(ctx, "virsh", virshArgs(b.h, cmArgs...)...)
			if err != nil || runRes.ExitCode != 0 {
				return nil, fmt.Errorf("virsh change-media %s %s %s failed (exit %d): %s",
					detail.ID, reuseCD.Slot, configMode, runRes.ExitCode, strings.TrimSpace(runRes.Stderr))
			}
		case !liveDrive.IsEmpty && !liveDrive.HoldsGuestTools:
			cmArgs := []string{"change-media", detail.ID, reuseCD.Slot, isoPath, configMode, "--config"}
			runRes, err := b.h.Run(ctx, "virsh", virshArgs(b.h, cmArgs...)...)
			if err != nil || runRes.ExitCode != 0 {
				return nil, fmt.Errorf("virsh change-media %s %s %s failed (exit %d): %s",
					detail.ID, reuseCD.Slot, configMode, runRes.ExitCode, strings.TrimSpace(runRes.Stderr))
			}
			mediaDesc := "another ISO"
			if liveDrive.Value != "" {
				mediaDesc = liveDrive.Value
			}
			res.Warnings = append(res.Warnings, fmt.Sprintf(
				"note: domain '%s' is running and CD drive %s currently holds %s; updated persistent config only so live media is not replaced",
				detail.ID, reuseCD.Slot, mediaDesc,
			))
		case liveDrive.IsEmpty == reuseCD.IsEmpty:
			cmArgs := []string{"change-media", detail.ID, reuseCD.Slot, isoPath, configMode, "--live", "--config"}
			runRes, err := b.h.Run(ctx, "virsh", virshArgs(b.h, cmArgs...)...)
			if err != nil || runRes.ExitCode != 0 {
				return nil, fmt.Errorf("virsh change-media %s %s %s failed (exit %d): %s",
					detail.ID, reuseCD.Slot, configMode, runRes.ExitCode, strings.TrimSpace(runRes.Stderr))
			}
		default:
			liveMode := "--update"
			if liveDrive.IsEmpty {
				liveMode = "--insert"
			}
			for _, step := range []struct{ mode, scope string }{
				{configMode, "--config"},
				{liveMode, "--live"},
			} {
				cmArgs := []string{"change-media", detail.ID, reuseCD.Slot, isoPath, step.mode, step.scope}
				runRes, err := b.h.Run(ctx, "virsh", virshArgs(b.h, cmArgs...)...)
				if err != nil || runRes.ExitCode != 0 {
					return nil, fmt.Errorf("virsh change-media %s %s %s failed (exit %d): %s",
						detail.ID, reuseCD.Slot, step.mode, runRes.ExitCode, strings.TrimSpace(runRes.Stderr))
				}
			}
		}
		res.Changed = true
		return res, nil
	}

	machine := persistDetail.Machine
	if machine == "" {
		machine = detail.Machine
	}
	target, bus, err := pickFreeLibvirtCDTargetForDrives(machine, persistDetail.Drives)
	if err != nil {
		return nil, fmt.Errorf("domain '%s': %w", detail.ID, err)
	}
	res.Slot = target
	res.AddedDrive = true
	runRes, err := b.h.Run(ctx, "virsh", virshArgs(b.h, "attach-disk", detail.ID, isoPath, target, "--type", "cdrom", "--mode", "readonly", "--targetbus", bus, "--config")...)
	if err != nil || runRes.ExitCode != 0 {
		return nil, fmt.Errorf("virsh attach-disk %s failed (exit %d): %s",
			detail.ID, runRes.ExitCode, strings.TrimSpace(runRes.Stderr))
	}
	if detail.Running {
		res.Warnings = append(res.Warnings, fmt.Sprintf(
			"note: domain '%s' is running; the new %s CD drive (%s) appears after a stop and start",
			detail.ID, bus, target,
		))
	}
	res.Changed = true
	return res, nil
}

// DetachISO ejects the guest-tools ISO from a libvirt domain via `virsh change-media --eject`.
func (b *LibvirtBackend) DetachISO(ctx context.Context, name string) (*ISOResult, error) {
	detail, err := b.GetVM(ctx, name)
	if err != nil {
		return nil, err
	}
	persistDetail := detail
	if rawInactive, ierr := b.dumpInactiveXML(ctx, detail.ID); ierr == nil {
		if pd, perr := ParseLibvirtDomainXMLWithHost(b.h, detail.ID, rawInactive); perr == nil {
			persistDetail = pd
		}
	}

	persistGuestSlots := make(map[string]bool)
	liveGuestSlots := make(map[string]bool)
	var slots []string
	seenSlot := make(map[string]bool)

	for _, d := range persistDetail.Drives {
		if d.HoldsGuestTools {
			persistGuestSlots[d.Slot] = true
			if !seenSlot[d.Slot] {
				seenSlot[d.Slot] = true
				slots = append(slots, d.Slot)
			}
		}
	}
	for _, d := range detail.Drives {
		if d.HoldsGuestTools {
			liveGuestSlots[d.Slot] = true
			if !seenSlot[d.Slot] {
				seenSlot[d.Slot] = true
				slots = append(slots, d.Slot)
			}
		}
	}

	result := &ISOResult{}
	if len(slots) == 0 {
		return result, nil
	}
	result.Slot = strings.Join(slots, ",")

	backupPath, err := SaveVMBackup(b.h, "libvirt", detail.ID, "xml", []byte(persistDetail.RawConfig))
	if err != nil {
		return nil, err
	}
	result.BackupPath = backupPath
	result.RestoreCmd = RestoreCommand(HypervisorLibvirt, detail.ID, backupPath)

	for _, slot := range slots {
		ejArgs := []string{"change-media", detail.ID, slot, "--eject"}
		if detail.Running && liveGuestSlots[slot] {
			ejArgs = append(ejArgs, "--live")
		}
		if persistGuestSlots[slot] || !detail.Running {
			ejArgs = append(ejArgs, "--config")
		}
		runRes, err := b.h.Run(ctx, "virsh", virshArgs(b.h, ejArgs...)...)
		if err != nil || runRes.ExitCode != 0 {
			return nil, fmt.Errorf("virsh change-media %s %s --eject failed (exit %d): %s",
				detail.ID, slot, runRes.ExitCode, strings.TrimSpace(runRes.Stderr))
		}
	}
	result.Changed = true
	return result, nil
}

// PrintAttachSnippet renders the host sysfs command and libvirt `<hostdev>` XML snippet.
func (b *LibvirtBackend) PrintAttachSnippet(vm *VMInfo, vf devices.BDF, vgpuType int, isoPath string) string {
	dom := "<DOMAIN>"
	domArg := "<DOMAIN>"
	if vm != nil && vm.ID != "" {
		dom = vm.ID
		domArg = shellSingleQuote(vm.ID)
	}
	var sb strings.Builder
	sb.WriteString("# Libvirt vGPU attachment snippet\n")
	if vgpuType > 0 {
		fmt.Fprintf(&sb, "# 1. Assign vGPU type %d on the host:\n", vgpuType)
		fmt.Fprintf(&sb, "echo %d | sudo tee /sys/bus/pci/devices/%s/nvidia/current_vgpu_type\n", vgpuType, vf)
	} else {
		fmt.Fprintf(&sb, "# 1. Assign a vGPU type on the host:\n")
		fmt.Fprintf(&sb, "echo <TYPE_ID> | sudo tee /sys/bus/pci/devices/%s/nvidia/current_vgpu_type\n", vf)
	}
	fmt.Fprintf(&sb, "echo on | sudo tee /sys/bus/pci/devices/%s/power/control\n\n", vf)
	fmt.Fprintf(&sb, "# 2. Attach hostdev XML to domain %s (virsh attach-device %s hostdev.xml --config):\n", dom, domArg)
	sb.WriteString(FormatLibvirtHostdevXML(vf))
	if isoPath != "" {
		target, bus := "sdd", "sata"
		if vm != nil && vm.Machine != "" && !IsQ35Machine(vm.Machine) {
			target, bus = "hdc", "ide"
		}
		fmt.Fprintf(&sb, "\n# 3. Attach guest-tools ISO:\nvirsh attach-disk %s %s %s --type cdrom --mode readonly --targetbus %s --config\n", domArg, shellSingleQuote(isoPath), target, bus)
	}
	if (vm == nil || !vm.HasOVMFMMIO64) && (ReadVFBAR1Size(b.h, vf) >= ovmfMMIO64ThresholdBytes || vmHasMultipleVFsAfter(vm, vf)) {
		sb.WriteByte('\n')
		sb.WriteString(FormatOVMFMMIO64Snippet(HypervisorLibvirt, vm))
	}
	return sb.String()
}

// PrintISOSnippet renders libvirt commands to mount the guest-tools ISO.
func (b *LibvirtBackend) PrintISOSnippet(vm *VMInfo, isoPath string) string {
	dom := "<DOMAIN>"
	domArg := "<DOMAIN>"
	target, bus := "sdd", "sata"
	if vm != nil {
		if vm.ID != "" {
			dom = vm.ID
			domArg = shellSingleQuote(vm.ID)
		}
		if vm.Machine != "" && !IsQ35Machine(vm.Machine) {
			target, bus = "hdc", "ide"
		}
	}
	return fmt.Sprintf(
		"# Attach guest-tools ISO to libvirt domain %s:\nvirsh attach-disk %s %s %s --type cdrom --mode readonly --targetbus %s --config\n",
		dom, domArg, shellSingleQuote(isoPath), target, bus,
	)
}

func (b *LibvirtBackend) dumpXML(ctx context.Context, name string) (string, error) {
	if res, err := b.h.Run(ctx, "virsh", virshArgs(b.h, "dumpxml", name)...); err == nil && res.ExitCode == 0 && strings.TrimSpace(res.Stdout) != "" {
		return res.Stdout, nil
	}
	xmlPath := b.h.RootPath("etc", "libvirt", "qemu", name+".xml")
	data, err := b.h.ReadFile(xmlPath)
	if err != nil {
		return "", err
	}
	return string(data), nil
}

func (b *LibvirtBackend) dumpInactiveXML(ctx context.Context, name string) (string, error) {
	if res, err := b.h.Run(ctx, "virsh", virshArgs(b.h, "dumpxml", "--inactive", name)...); err == nil && res.ExitCode == 0 && strings.TrimSpace(res.Stdout) != "" {
		return res.Stdout, nil
	}
	return b.dumpXML(ctx, name)
}

func (b *LibvirtBackend) domainState(ctx context.Context, name string) (string, bool) {
	if res, err := b.h.Run(ctx, "virsh", virshArgs(b.h, "domstate", name)...); err == nil && res.ExitCode == 0 {
		st := strings.ToLower(strings.TrimSpace(res.Stdout))
		if st != "" {
			return st, isActiveLibvirtState(st)
		}
	}
	pidRaw, err := sys.ReadTrimmed(b.h, b.h.RootPath("run", "libvirt", "qemu", name+".pid"))
	if err != nil || !isAllDigits(pidRaw) {
		return "shut off", false
	}
	cmd, err := b.h.ReadFile(b.h.ProcPath(pidRaw, "cmdline"))
	if err != nil {
		return "shut off", false
	}
	want := "guest=" + name
	for _, arg := range splitNulArgs(cmd) {
		if arg == want || strings.HasPrefix(arg, want+",") {
			return "running", true
		}
	}
	return "shut off", false
}

func (b *LibvirtBackend) isDomainRunning(ctx context.Context, name string) bool {
	_, active := b.domainState(ctx, name)
	return active
}

func (b *LibvirtBackend) virshDefine(ctx context.Context, name, xmlText string) error {
	tmpPath := b.h.RootPath("var", "lib", "geforce-sriov", "vm-backups", ".define-"+sanitizeBackupName(name)+".xml")
	if err := b.h.AtomicWriteFile(tmpPath, []byte(xmlText), 0o600); err != nil {
		return fmt.Errorf("write temporary domain XML: %w", err)
	}
	defer func() { _ = b.h.Remove(tmpPath) }()
	res, err := b.h.Run(ctx, "virsh", virshArgs(b.h, "define", tmpPath)...)
	if err != nil || res.ExitCode != 0 {
		return fmt.Errorf("virsh define %s failed (exit %d): %s", name, res.ExitCode, strings.TrimSpace(res.Stderr))
	}
	return nil
}

func (b *LibvirtBackend) setVGPUMetadata(ctx context.Context, name string, entries []LibvirtVGPUMetadata) error {
	if len(entries) == 0 {
		res, err := b.h.Run(ctx, "virsh", virshArgs(b.h, "metadata", name, "--uri", LibvirtMetadataURI, "--key", LibvirtMetadataKey, "--remove", "--config")...)
		if err != nil || res.ExitCode != 0 {
			// Ignore "metadata not found" when removing already-absent metadata.
			stderr := strings.ToLower(res.Stderr)
			if strings.Contains(stderr, "not found") || strings.Contains(stderr, "not part of") {
				return nil
			}
			return fmt.Errorf("virsh metadata --remove %s failed (exit %d): %s", name, res.ExitCode, strings.TrimSpace(res.Stderr))
		}
		return nil
	}
	xmlText := FormatLibvirtVGPUMetadataXML(entries)
	res, err := b.h.Run(ctx, "virsh", virshArgs(b.h, "metadata", name, "--uri", LibvirtMetadataURI, "--key", LibvirtMetadataKey, "--set", xmlText, "--config")...)
	if err != nil || res.ExitCode != 0 {
		return fmt.Errorf("virsh metadata --set %s failed (exit %d): %s", name, res.ExitCode, strings.TrimSpace(res.Stderr))
	}
	return nil
}

type virshListRow struct {
	name    string
	state   string
	running bool
}

var virshKnownStates = []string{
	"shut off",
	"in shutdown",
	"running",
	"paused",
	"pmsuspended",
	"idle",
	"crashed",
	"dying",
}

func parseVirshList(out string) []virshListRow {
	var rows []virshListRow
	for _, raw := range strings.Split(out, "\n") {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "Id ") || strings.HasPrefix(line, "---") {
			continue
		}
		// Strip the leading Id column ("-" or numeric ID) while preserving spaces in Name.
		sp := strings.IndexAny(line, " \t")
		if sp < 0 {
			continue
		}
		rest := strings.TrimSpace(line[sp+1:])
		if rest == "" {
			continue
		}
		lowerRest := strings.ToLower(rest)
		var name, state string
		for _, cand := range virshKnownStates {
			if strings.HasSuffix(lowerRest, cand) && len(rest) > len(cand) {
				before := rest[:len(rest)-len(cand)]
				if before[len(before)-1] == ' ' || before[len(before)-1] == '\t' {
					name = strings.TrimSpace(before)
					state = cand
					break
				}
			}
		}
		if name == "" {
			fields := strings.Fields(line)
			if len(fields) < 3 {
				continue
			}
			name = fields[1]
			state = strings.ToLower(strings.Join(fields[2:], " "))
		}
		rows = append(rows, virshListRow{
			name:    name,
			state:   state,
			running: isActiveLibvirtState(state),
		})
	}
	return rows
}

// FormatLibvirtHostdevXML emits canonical unmanaged PCI hostdev XML for vf.
func FormatLibvirtHostdevXML(vf devices.BDF) string {
	return formatLibvirtHostdevForManaged(vf, false)
}

func formatLibvirtHostdevForManaged(vf devices.BDF, managed bool) string {
	managedVal := "no"
	if managed {
		managedVal = "yes"
	}
	return fmt.Sprintf(
		"<hostdev mode='subsystem' type='pci' managed='%s'>\n"+
			"  <source>\n"+
			"    <address domain='0x%04x' bus='0x%02x' slot='0x%02x' function='0x%x'/>\n"+
			"  </source>\n"+
			"</hostdev>\n",
		managedVal, vf.Domain, vf.Bus, vf.Slot, vf.Func,
	)
}

func formatLibvirtMdevHostdevXML(uuid string) string {
	return fmt.Sprintf(
		"<hostdev mode='subsystem' type='mdev' model='vfio-pci'>\n"+
			"  <source>\n"+
			"    <address uuid='%s'/>\n"+
			"  </source>\n"+
			"</hostdev>\n",
		uuid,
	)
}

// FormatLibvirtVGPUMetadataXML formats one or more VF->type entries for
// `virsh metadata --uri <LibvirtMetadataURI> --key geforce-sriov --set <xml>`.
func FormatLibvirtVGPUMetadataXML(entries []LibvirtVGPUMetadata) string {
	if len(entries) == 0 {
		return ""
	}
	sorted := append([]LibvirtVGPUMetadata(nil), entries...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].VF.Compare(sorted[j].VF) < 0 })
	if len(sorted) == 1 {
		return fmt.Sprintf(`<vgpu vf="%s" type="%d"/>`, sorted[0].VF.String(), sorted[0].Type)
	}
	var sb strings.Builder
	sb.WriteString("<vgpus>")
	for _, e := range sorted {
		fmt.Fprintf(&sb, `<vgpu vf="%s" type="%d"/>`, e.VF.String(), e.Type)
	}
	sb.WriteString("</vgpus>")
	return sb.String()
}

func metadataMapToSortedSlice(m map[devices.BDF]int) []LibvirtVGPUMetadata {
	out := make([]LibvirtVGPUMetadata, 0, len(m))
	for vf, t := range m {
		if t > 0 {
			out = append(out, LibvirtVGPUMetadata{VF: vf, Type: t})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].VF.Compare(out[j].VF) < 0 })
	return out
}

// ParseLibvirtMetadataVGPUs extracts all `<geforce-sriov:vgpu vf="..." type="..."/>`
// entries from a libvirt domain XML document (supporting single `<vgpu/>` or
// multi-VF `<vgpus><vgpu/>...</vgpus>` forms).
func ParseLibvirtMetadataVGPUs(raw string) []LibvirtVGPUMetadata {
	dec := xml.NewDecoder(strings.NewReader(raw))
	inMetadata := false
	metaDepth := 0
	byVF := make(map[devices.BDF]int)
	for {
		tok, err := dec.Token()
		if err != nil {
			break
		}
		switch t := tok.(type) {
		case xml.StartElement:
			if !inMetadata {
				if t.Name.Local == "metadata" {
					inMetadata = true
					metaDepth = 1
				}
				continue
			}
			metaDepth++
			if t.Name.Local == "vgpu" && (t.Name.Space == LibvirtMetadataURI || t.Name.Space == "") {
				var vfStr, typeStr string
				for _, a := range t.Attr {
					switch a.Name.Local {
					case "vf":
						vfStr = strings.TrimSpace(a.Value)
					case "type":
						typeStr = strings.TrimSpace(a.Value)
					}
				}
				if vfStr != "" && typeStr != "" {
					if bdf, err := devices.ParseBDF(vfStr); err == nil {
						if tid, err := strconv.Atoi(typeStr); err == nil && tid > 0 {
							byVF[bdf] = tid
						}
					}
				}
			}
		case xml.EndElement:
			if inMetadata {
				metaDepth--
				if metaDepth <= 0 {
					inMetadata = false
				}
			}
		}
	}
	return metadataMapToSortedSlice(byVF)
}

func libvirtHostdevAlias(vf devices.BDF) string {
	return fmt.Sprintf("ua-gs-%04x-%02x-%02x-%x", vf.Domain, vf.Bus, vf.Slot, vf.Func)
}

// --- stdlib encoding/xml domain parser ---

type libvirtDomainXML struct {
	XMLName  xml.Name `xml:"domain"`
	Name     string   `xml:"name"`
	Metadata struct {
		Raw string `xml:",innerxml"`
	} `xml:"metadata"`
	OS struct {
		Firmware string `xml:"firmware,attr"`
		Type     struct {
			Machine string `xml:"machine,attr"`
		} `xml:"type"`
		Loader string `xml:"loader"`
	} `xml:"os"`
	Features struct {
		HyperV *struct{} `xml:"hyperv"`
		KVM    struct {
			Hidden struct {
				State string `xml:"state,attr"`
			} `xml:"hidden"`
		} `xml:"kvm"`
	} `xml:"features"`
	Sysinfo []struct {
		Type    string `xml:"type,attr"`
		Entries []struct {
			Name  string `xml:"name,attr"`
			Value string `xml:",chardata"`
		} `xml:"entry"`
	} `xml:"sysinfo"`
	Clock struct {
		Offset string `xml:"offset,attr"`
	} `xml:"clock"`
	Devices struct {
		Hostdevs []libvirtHostdevXML `xml:"hostdev"`
		Disks    []libvirtDiskXML    `xml:"disk"`
		Videos   []libvirtVideoXML   `xml:"video"`
		Shmems   []libvirtShmemXML   `xml:"shmem"`
		Channels []libvirtChannelXML `xml:"channel"`
	} `xml:"devices"`
	Commandline struct {
		Args []struct {
			Value string `xml:"value,attr"`
		} `xml:"arg"`
	} `xml:"commandline"`
}

type libvirtHostdevXML struct {
	Mode    string `xml:"mode,attr"`
	Type    string `xml:"type,attr"`
	Managed string `xml:"managed,attr"`
	Source  struct {
		Address struct {
			Domain   string `xml:"domain,attr"`
			Bus      string `xml:"bus,attr"`
			Slot     string `xml:"slot,attr"`
			Function string `xml:"function,attr"`
			UUID     string `xml:"uuid,attr"`
		} `xml:"address"`
	} `xml:"source"`
	Alias struct {
		Name string `xml:"name,attr"`
	} `xml:"alias"`
}

type libvirtDiskXML struct {
	Type   string `xml:"type,attr"`
	Device string `xml:"device,attr"`
	Source struct {
		File   string `xml:"file,attr"`
		Dev    string `xml:"dev,attr"`
		Pool   string `xml:"pool,attr"`
		Volume string `xml:"volume,attr"`
		Name   string `xml:"name,attr"`
	} `xml:"source"`
	Target struct {
		Dev string `xml:"dev,attr"`
		Bus string `xml:"bus,attr"`
	} `xml:"target"`
}

type libvirtVideoXML struct {
	Model struct {
		Type string `xml:"type,attr"`
	} `xml:"model"`
}

type libvirtShmemXML struct {
	Name string `xml:"name,attr"`
	Size struct {
		Unit  string `xml:"unit,attr"`
		Value string `xml:",chardata"`
	} `xml:"size"`
}

type libvirtChannelXML struct {
	Type   string `xml:"type,attr"`
	Target struct {
		Type string `xml:"type,attr"`
		Name string `xml:"name,attr"`
	} `xml:"target"`
}

// ParseLibvirtDomainXML parses a libvirt domain XML document using Go's stdlib `encoding/xml`.
func ParseLibvirtDomainXML(fallbackName, raw string) (*VMDetail, error) {
	return ParseLibvirtDomainXMLWithHost(nil, fallbackName, raw)
}

// ParseLibvirtDomainXMLWithHost parses a libvirt domain XML document and, when h is non-nil,
// resolves `<hostdev type='mdev'>` UUIDs via `/sys/bus/mdev/devices/<uuid>`.
func ParseLibvirtDomainXMLWithHost(h sys.Host, fallbackName, raw string) (*VMDetail, error) {
	var dom libvirtDomainXML
	if err := xml.Unmarshal([]byte(raw), &dom); err != nil {
		return nil, err
	}
	name := strings.TrimSpace(dom.Name)
	if name == "" {
		name = fallbackName
	}
	bios := strings.TrimSpace(dom.OS.Loader)
	if bios == "" && strings.EqualFold(strings.TrimSpace(dom.OS.Firmware), "efi") {
		bios = "ovmf"
	}
	d := &VMDetail{
		VMInfo: VMInfo{
			ID:         name,
			Name:       name,
			Hypervisor: HypervisorLibvirt,
			Machine:    dom.OS.Type.Machine,
			BIOS:       bios,
		},
		RawConfig: raw,
	}
	metaLower := strings.ToLower(dom.Metadata.Raw)
	if strings.Contains(metaLower, "microsoft.com/win") ||
		strings.Contains(metaLower, "windows") {
		d.IsWindows = true
		d.OSType = "windows"
	}
	if dom.Features.HyperV != nil {
		d.HasHyperV = true
		d.IsWindows = true
		if d.OSType == "" {
			d.OSType = "windows"
		}
	}
	if strings.EqualFold(strings.TrimSpace(dom.Features.KVM.Hidden.State), "on") {
		d.KVMHidden = true
	}
	if dom.Clock.Offset != "" {
		lt := strings.EqualFold(dom.Clock.Offset, "localtime")
		d.Localtime = &lt
		if lt && !d.IsWindows && !libvirtMetadataNamesLinux(metaLower) {
			d.IsWindows = true
			if d.OSType == "" {
				d.OSType = "windows"
			}
		}
	}
	for _, qa := range dom.Commandline.Args {
		if strings.Contains(qa.Value, "X-PciMmio64Mb") {
			d.HasOVMFMMIO64 = true
			break
		}
	}
	if !d.HasOVMFMMIO64 {
		for _, si := range dom.Sysinfo {
			if !strings.EqualFold(strings.TrimSpace(si.Type), "fwcfg") {
				continue
			}
			for _, e := range si.Entries {
				if strings.Contains(e.Name, "X-PciMmio64Mb") {
					d.HasOVMFMMIO64 = true
					break
				}
			}
			if d.HasOVMFMMIO64 {
				break
			}
		}
	}

	// Parse persisted <geforce-sriov:vgpu vf="..." type="..."/> metadata entries.
	metaTypes := make(map[devices.BDF]int)
	for _, entry := range ParseLibvirtMetadataVGPUs(raw) {
		metaTypes[entry.VF] = entry.Type
	}

	for i, hd := range dom.Devices.Hostdevs {
		slot := hd.Alias.Name
		if slot == "" {
			slot = fmt.Sprintf("hostdev%d", i)
		}
		switch strings.ToLower(strings.TrimSpace(hd.Type)) {
		case "pci":
			bdf, ok := parseLibvirtPCIAddr(hd.Source.Address.Domain, hd.Source.Address.Bus, hd.Source.Address.Slot, hd.Source.Address.Function)
			if !ok {
				continue
			}
			managed := strings.EqualFold(hd.Managed, "yes")
			d.HostPCIs = append(d.HostPCIs, Attachment{
				Slot:          slot,
				VF:            bdf,
				PCIe:          true,
				Managed:       &managed,
				PersistedType: metaTypes[bdf],
			})
		case "mdev":
			uuid := strings.TrimSpace(hd.Source.Address.UUID)
			if uuid == "" {
				continue
			}
			att := Attachment{
				Slot:     slot,
				PCIe:     true,
				ViaMdev:  true,
				MdevUUID: uuid,
			}
			if h != nil {
				vf, mdevType := resolveLibvirtMdevSysfs(h, uuid)
				att.VF = vf
				att.MdevType = mdevType
				att.PersistedType = mdevType
			}
			if att.PersistedType == 0 && att.VF != (devices.BDF{}) {
				att.PersistedType = metaTypes[att.VF]
			}
			d.HostPCIs = append(d.HostPCIs, att)
		}
	}

	for _, vid := range dom.Devices.Videos {
		m := strings.ToLower(strings.TrimSpace(vid.Model.Type))
		if m == "" {
			continue
		}
		if d.VideoModel == "" || d.VideoModel == "none" {
			d.VideoModel = m
		}
	}

	for _, sh := range dom.Devices.Shmems {
		formatted := formatLibvirtShmem(sh)
		if formatted != "" {
			d.Shmem = formatted
			break
		}
	}

	for _, ch := range dom.Devices.Channels {
		if strings.TrimSpace(ch.Target.Name) == "org.qemu.guest_agent.0" {
			d.HasQGA = true
			break
		}
	}

	for _, disk := range dom.Devices.Disks {
		isCD := strings.EqualFold(disk.Device, "cdrom")
		srcFile := strings.TrimSpace(disk.Source.File)
		srcDev := strings.TrimSpace(disk.Source.Dev)
		srcPool := strings.TrimSpace(disk.Source.Pool)
		srcVol := strings.TrimSpace(disk.Source.Volume)
		srcName := strings.TrimSpace(disk.Source.Name)
		hasSource := srcFile != "" || srcDev != "" || srcPool != "" || srcVol != "" || srcName != ""
		src := srcFile
		if src == "" {
			switch {
			case srcDev != "":
				src = srcDev
			case srcPool != "" && srcVol != "":
				src = srcPool + "/" + srcVol
			case srcVol != "":
				src = srcVol
			case srcName != "":
				src = srcName
			case srcPool != "":
				src = srcPool
			}
		}
		holdsGT := isCD && (IsGuestToolsISO(srcFile) || IsGuestToolsISO(srcVol) || IsGuestToolsISO(srcName))
		ds := DriveSlot{
			Slot:            disk.Target.Dev,
			Value:           src,
			Bus:             disk.Target.Bus,
			IsCDROM:         isCD,
			IsEmpty:         isCD && !hasSource,
			HoldsGuestTools: holdsGT,
		}
		d.Drives = append(d.Drives, ds)
		if ds.HoldsGuestTools {
			d.ISOAttached = true
			d.ISOSlot = ds.Slot
			d.ISOPath = src
		}
	}
	return d, nil
}

func resolveLibvirtMdevSysfs(h sys.Host, uuid string) (devices.BDF, int) {
	mdevPath := h.SysfsPath("bus", "mdev", "devices", uuid)
	var vf devices.BDF
	if target, err := h.Readlink(mdevPath); err == nil && target != "" {
		// Typically ../../../devices/pci0000:00/.../0000:2b:00.2/<uuid>
		parentBase := filepath.Base(filepath.Dir(filepath.Clean(target)))
		if bdf, err := devices.ParseBDF(parentBase); err == nil {
			vf = bdf
		}
	}
	if vf == (devices.BDF{}) {
		if rp, err := h.Realpath(mdevPath); err == nil && rp != "" {
			parentBase := filepath.Base(filepath.Dir(filepath.Clean(rp)))
			if bdf, err := devices.ParseBDF(parentBase); err == nil {
				vf = bdf
			}
		}
	}

	var mdevType int
	if typeLink, err := h.Readlink(filepath.Join(mdevPath, "mdev_type")); err == nil && typeLink != "" {
		base := filepath.Base(typeLink)
		if strings.HasPrefix(base, "nvidia-") {
			if n, err := strconv.Atoi(strings.TrimPrefix(base, "nvidia-")); err == nil && n > 0 {
				mdevType = n
			}
		}
	}
	return vf, mdevType
}

func formatLibvirtShmem(sh libvirtShmemXML) string {
	name := strings.TrimSpace(sh.Name)
	val := strings.TrimSpace(sh.Size.Value)
	unit := strings.TrimSpace(sh.Size.Unit)
	if name == "" && val == "" {
		return ""
	}
	if name == "" {
		name = "ivshmem"
	}
	if val == "" {
		return name
	}
	switch strings.ToLower(unit) {
	case "", "m", "mb", "mib":
		unit = "M"
	case "g", "gb", "gib":
		unit = "G"
	case "k", "kb", "kib":
		unit = "K"
	case "b", "bytes":
		unit = "B"
	}
	return name + ":" + val + unit
}

func parseLibvirtPCIAddr(domStr, busStr, slotStr, fnStr string) (devices.BDF, bool) {
	if strings.TrimSpace(busStr) == "" || strings.TrimSpace(slotStr) == "" || strings.TrimSpace(fnStr) == "" {
		return devices.BDF{}, false
	}
	dom, err1 := parseHexUint(domStr)
	bus, err2 := parseHexUint(busStr)
	slot, err3 := parseHexUint(slotStr)
	fn, err4 := parseHexUint(fnStr)
	if err1 != nil || err2 != nil || err3 != nil || err4 != nil {
		return devices.BDF{}, false
	}
	if bus > 0xff || slot > 0x1f || fn > 7 {
		return devices.BDF{}, false
	}
	return devices.BDF{
		Domain: uint32(dom),
		Bus:    uint8(bus),
		Slot:   uint8(slot),
		Func:   uint8(fn),
	}, true
}

func parseHexUint(s string) (uint64, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, nil
	}
	return strconv.ParseUint(s, 0, 32)
}

// spliceXMLTagAttr updates or inserts attrName='newVal' inside a single XML
// opening tag (e.g. `<hostdev ...>` or `<clock .../>`), preserving quote style
// and leaving all other attributes untouched.
func spliceXMLTagAttr(tag, attrName, newVal string) string {
	n := len(tag)
	if n < 2 || tag[0] != '<' || tag[n-1] != '>' {
		return tag
	}
	// Skip `<` and tag name.
	i := 1
	for i < n && tag[i] != ' ' && tag[i] != '\t' && tag[i] != '\n' && tag[i] != '\r' && tag[i] != '/' && tag[i] != '>' {
		i++
	}
	for i < n {
		for i < n && (tag[i] == ' ' || tag[i] == '\t' || tag[i] == '\n' || tag[i] == '\r') {
			i++
		}
		if i >= n || tag[i] == '>' || tag[i] == '/' {
			break
		}
		nameStart := i
		for i < n && tag[i] != '=' && tag[i] != ' ' && tag[i] != '\t' && tag[i] != '\n' && tag[i] != '\r' && tag[i] != '>' && tag[i] != '/' {
			i++
		}
		name := tag[nameStart:i]
		for i < n && (tag[i] == ' ' || tag[i] == '\t' || tag[i] == '\n' || tag[i] == '\r') {
			i++
		}
		if i >= n || tag[i] != '=' {
			continue
		}
		i++ // skip '='
		for i < n && (tag[i] == ' ' || tag[i] == '\t' || tag[i] == '\n' || tag[i] == '\r') {
			i++
		}
		if i >= n || (tag[i] != '\'' && tag[i] != '"') {
			break
		}
		quote := tag[i]
		i++
		valStart := i
		for i < n && tag[i] != quote {
			i++
		}
		if i >= n {
			break
		}
		valEnd := i
		i++ // skip closing quote
		if name == attrName {
			return tag[:valStart] + newVal + tag[valEnd:]
		}
	}
	// Attribute absent: insert right before `/>` or `>`.
	if strings.HasSuffix(tag, "/>") {
		return tag[:n-2] + " " + attrName + "='" + newVal + "'/>"
	}
	return tag[:n-1] + " " + attrName + "='" + newVal + "'>"
}

// removeXMLTagAttr removes attrName (and its preceding whitespace) from a
// single XML opening tag (e.g. `<clock ...>` or `<clock .../>`), leaving all
// other attributes and tag delimiters intact.
func removeXMLTagAttr(tag, attrName string) string {
	n := len(tag)
	if n < 2 || tag[0] != '<' || tag[n-1] != '>' {
		return tag
	}
	i := 1
	for i < n && tag[i] != ' ' && tag[i] != '\t' && tag[i] != '\n' && tag[i] != '\r' && tag[i] != '/' && tag[i] != '>' {
		i++
	}
	for i < n {
		wsStart := i
		for i < n && (tag[i] == ' ' || tag[i] == '\t' || tag[i] == '\n' || tag[i] == '\r') {
			i++
		}
		if i >= n || tag[i] == '>' || tag[i] == '/' {
			break
		}
		nameStart := i
		for i < n && tag[i] != '=' && tag[i] != ' ' && tag[i] != '\t' && tag[i] != '\n' && tag[i] != '\r' && tag[i] != '>' && tag[i] != '/' {
			i++
		}
		name := tag[nameStart:i]
		for i < n && (tag[i] == ' ' || tag[i] == '\t' || tag[i] == '\n' || tag[i] == '\r') {
			i++
		}
		if i >= n || tag[i] != '=' {
			continue
		}
		i++ // skip '='
		for i < n && (tag[i] == ' ' || tag[i] == '\t' || tag[i] == '\n' || tag[i] == '\r') {
			i++
		}
		if i >= n || (tag[i] != '\'' && tag[i] != '"') {
			break
		}
		quote := tag[i]
		i++
		for i < n && tag[i] != quote {
			i++
		}
		if i >= n {
			break
		}
		i++ // skip closing quote
		if name == attrName {
			return tag[:wsStart] + tag[i:]
		}
	}
	return tag
}

// rewriteHostdevManagedNo uses Go's stdlib encoding/xml decoder purely as a
// read-only lexer to locate the exact byte span of the matching PCI `<hostdev ...>`
// start tag and splices only `managed='no'`, preserving all XML namespaces
// (`xmlns:qemu`, `xmlns:libosinfo`, `<qemu:commandline>`, etc.) byte-for-byte.
func rewriteHostdevManagedNo(raw string, targetVF devices.BDF) (string, error) {
	dec := xml.NewDecoder(strings.NewReader(raw))

	type tagSpan struct {
		start int64
		end   int64
	}
	var matches []tagSpan

	for {
		prevOff := dec.InputOffset()
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return "", err
		}
		endOff := dec.InputOffset()

		se, isStart := tok.(xml.StartElement)
		if !isStart || se.Name.Local != "hostdev" {
			continue
		}
		isPCIHostdev := false
		for _, a := range se.Attr {
			if a.Name.Local == "type" && strings.EqualFold(strings.TrimSpace(a.Value), "pci") {
				isPCIHostdev = true
				break
			}
		}
		if !isPCIHostdev {
			continue
		}

		relLT := strings.IndexByte(raw[prevOff:endOff], '<')
		if relLT < 0 {
			continue
		}
		hdSpan := tagSpan{start: prevOff + int64(relLT), end: endOff}

		depth := 1
		var hdDom, hdBus, hdSlot, hdFn string
		inSource := false
		for depth > 0 {
			nt, err := dec.Token()
			if err != nil {
				return "", err
			}
			switch t := nt.(type) {
			case xml.StartElement:
				depth++
				if t.Name.Local == "source" {
					inSource = true
				}
				if inSource && t.Name.Local == "address" {
					for _, a := range t.Attr {
						switch a.Name.Local {
						case "domain":
							hdDom = a.Value
						case "bus":
							hdBus = a.Value
						case "slot":
							hdSlot = a.Value
						case "function":
							hdFn = a.Value
						}
					}
				}
			case xml.EndElement:
				if t.Name.Local == "source" {
					inSource = false
				}
				depth--
			}
		}

		if bdf, ok := parseLibvirtPCIAddr(hdDom, hdBus, hdSlot, hdFn); ok && bdf == targetVF {
			matches = append(matches, hdSpan)
		}
	}

	if len(matches) == 0 {
		return raw, nil
	}
	out := raw
	for i := len(matches) - 1; i >= 0; i-- {
		s := matches[i]
		origTag := out[s.start:s.end]
		newTag := spliceXMLTagAttr(origTag, "managed", "no")
		out = out[:s.start] + newTag + out[s.end:]
	}
	return out, nil
}

// rewriteClockLocaltime uses Go's stdlib encoding/xml decoder purely as a
// read-only lexer to splice `<clock offset='localtime'/>` (or insert it before
// `</domain>` if absent), preserving all XML namespaces and custom elements
// byte-for-byte.
func rewriteClockLocaltime(raw string) (string, error) {
	dec := xml.NewDecoder(strings.NewReader(raw))

	clockStart, clockEnd := int64(-1), int64(-1)
	domainEndStart := int64(-1)
	depth := 0

	for {
		prevOff := dec.InputOffset()
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return "", err
		}
		endOff := dec.InputOffset()

		switch t := tok.(type) {
		case xml.StartElement:
			depth++
			if t.Name.Local == "clock" && depth == 2 && clockStart < 0 {
				if relLT := strings.IndexByte(raw[prevOff:endOff], '<'); relLT >= 0 {
					clockStart = prevOff + int64(relLT)
					clockEnd = endOff
				}
			}
		case xml.EndElement:
			if t.Name.Local == "domain" && depth == 1 {
				if relLT := strings.IndexByte(raw[prevOff:endOff], '<'); relLT >= 0 {
					domainEndStart = prevOff + int64(relLT)
				}
			}
			depth--
		}
	}

	if clockStart >= 0 {
		newTag := raw[clockStart:clockEnd]
		for _, attr := range []string{"basis", "timezone", "adjustment"} {
			newTag = removeXMLTagAttr(newTag, attr)
		}
		newTag = spliceXMLTagAttr(newTag, "offset", "localtime")
		return raw[:clockStart] + newTag + raw[clockEnd:], nil
	}
	if domainEndStart >= 0 {
		return raw[:domainEndStart] + "  <clock offset='localtime'/>\n" + raw[domainEndStart:], nil
	}
	return raw, nil
}

// pickFreeLibvirtCDTargetForDrives selects a valid CD-ROM target device and bus
// for the domain's machine chipset while counting SATA-bus disks separately from
// SCSI/virtio sd* disks so SCSI disks do not falsely exhaust Q35's 6 SATA ports.
func pickFreeLibvirtCDTargetForDrives(machine string, drives []DriveSlot) (target, bus string, err error) {
	usedNames := make(map[string]bool, len(drives))
	sataCount := 0
	for _, d := range drives {
		if d.Slot != "" {
			usedNames[d.Slot] = true
		}
		if strings.EqualFold(d.Bus, "sata") {
			sataCount++
		}
	}
	if IsQ35Machine(machine) {
		if sataCount >= 6 {
			return "", "", fmt.Errorf("all 6 Q35 SATA ports are occupied; free a slot or add an empty CD-ROM drive")
		}
		for c := byte('a'); c <= byte('z'); c++ {
			cand := "sd" + string(c)
			if !usedNames[cand] {
				return cand, "sata", nil
			}
		}
		return "", "", fmt.Errorf("no free sd* target name available for Q35 SATA CD-ROM")
	}
	for _, cand := range []string{"hdc", "hdd", "hda", "hdb"} {
		if !usedNames[cand] {
			return cand, "ide", nil
		}
	}
	return "", "", fmt.Errorf("all IDE slots (hdc, hdd, hda, hdb) are occupied; free a slot or add an empty CD-ROM drive")
}

// pickFreeLibvirtCDTargetForMachine selects a valid CD-ROM target device and bus
// for the domain's machine chipset when only a set of occupied target names is known.
func pickFreeLibvirtCDTargetForMachine(machine string, used map[string]bool) (target, bus string, err error) {
	if IsQ35Machine(machine) {
		for _, cand := range []string{"sda", "sdb", "sdc", "sdd", "sde", "sdf"} {
			if !used[cand] {
				return cand, "sata", nil
			}
		}
		return "", "", fmt.Errorf("all 6 Q35 SATA ports (sda..sdf) are occupied; free a slot or add an empty CD-ROM drive")
	}
	for _, cand := range []string{"hdc", "hdd", "hda", "hdb"} {
		if !used[cand] {
			return cand, "ide", nil
		}
	}
	return "", "", fmt.Errorf("all IDE slots (hdc, hdd, hda, hdb) are occupied; free a slot or add an empty CD-ROM drive")
}

func libvirtMetadataNamesLinux(metaLower string) bool {
	for _, tok := range []string{
		"linux",
		"ubuntu",
		"debian",
		"fedora",
		"rhel",
		"centos",
		"opensuse",
		"suse",
		"gentoo",
		"nixos",
		"alpine",
	} {
		if strings.Contains(metaLower, tok) {
			return true
		}
	}
	return false
}
