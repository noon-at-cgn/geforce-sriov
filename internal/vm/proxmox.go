package vm

import (
	"context"
	"fmt"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/noon-at-cgn/geforce-sriov/internal/devices"
	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
)

const proxmoxMaxHostPCI = 16

// ProxmoxBackend manages Proxmox VE QEMU VMs via `qm` and `/etc/pve/qemu-server/`.
type ProxmoxBackend struct {
	h sys.Host
}

var _ Backend = (*ProxmoxBackend)(nil)

// NewProxmoxBackend creates a Proxmox VE hypervisor backend.
func NewProxmoxBackend(h sys.Host) *ProxmoxBackend {
	return &ProxmoxBackend{h: h}
}

func (b *ProxmoxBackend) Name() string         { return "proxmox" }
func (b *ProxmoxBackend) Kind() HypervisorKind { return HypervisorProxmox }

// ListVMs enumerates Proxmox VMs from `qm list` and `/etc/pve/qemu-server/*.conf`.
func (b *ProxmoxBackend) ListVMs(ctx context.Context) ([]VMInfo, error) {
	vmIDSet := make(map[string]bool)
	runningByID := make(map[string]bool)
	nameByID := make(map[string]string)

	// 1. Query `qm list` if available.
	if res, err := b.h.Run(ctx, "qm", "list"); err == nil && res.ExitCode == 0 {
		for _, row := range parseQMList(res.Stdout) {
			vmIDSet[row.id] = true
			runningByID[row.id] = row.running
			if row.name != "" {
				nameByID[row.id] = row.name
			}
		}
	}

	// 2. Also scan /etc/pve/qemu-server/*.conf so offline/read-only listings stay complete.
	confDir := b.h.RootPath("etc", "pve", "qemu-server")
	if entries, err := b.h.ReadDir(confDir); err == nil {
		for _, e := range entries {
			name := e.Name()
			if !strings.HasSuffix(name, ".conf") {
				continue
			}
			vmid := strings.TrimSuffix(name, ".conf")
			if isAllDigits(vmid) {
				vmIDSet[vmid] = true
			}
		}
	}

	ids := make([]string, 0, len(vmIDSet))
	for id := range vmIDSet {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool {
		ni, _ := strconv.Atoi(ids[i])
		nj, _ := strconv.Atoi(ids[j])
		if ni != nj {
			return ni < nj
		}
		return ids[i] < ids[j]
	})

	pciMappings := ReadProxmoxPCIMappings(b.h)
	out := make([]VMInfo, 0, len(ids))
	for _, id := range ids {
		raw, err := b.readConfigRaw(ctx, id)
		if err != nil {
			// Fall back to summary from `qm list` if config unreadable.
			out = append(out, VMInfo{
				ID:         id,
				Name:       nameByID[id],
				Hypervisor: HypervisorProxmox,
				Running:    runningByID[id],
			})
			continue
		}
		detail := ParseProxmoxConfig(id, raw)
		if detail.Name == "" && nameByID[id] != "" {
			detail.Name = nameByID[id]
		}
		if r, ok := runningByID[id]; ok {
			detail.Running = r
		} else {
			detail.Running = b.isRunning(ctx, id)
		}
		resolveDetailPCIMappings(b.h, detail, pciMappings)
		if !detail.HasPending {
			detail.HasPending = b.hasPendingChanges(ctx, id)
		}
		out = append(out, detail.VMInfo)
	}
	return out, nil
}

// GetVM loads full Proxmox config and live running state for a VM ID or name.
func (b *ProxmoxBackend) GetVM(ctx context.Context, ref string) (*VMDetail, error) {
	vmid := strings.TrimSpace(ref)
	if vmid == "" {
		return nil, &ErrVMNotFound{Ref: ref}
	}

	// If ref is not numeric, resolve by VM name via ListVMs (refusing ambiguous duplicates).
	if !isAllDigits(vmid) {
		vms, _ := b.ListVMs(ctx)
		var matches []string
		for _, v := range vms {
			if v.Name == vmid {
				matches = append(matches, v.ID)
			}
		}
		if len(matches) == 0 {
			return nil, &ErrVMNotFound{Ref: ref}
		}
		if len(matches) > 1 {
			return nil, fmt.Errorf("VM name %q is ambiguous (matches VMIDs: %s); specify the numeric VMID", ref, strings.Join(matches, ", "))
		}
		vmid = matches[0]
	}

	raw, err := b.readConfigRaw(ctx, vmid)
	if err != nil {
		return nil, &ErrVMNotFound{Ref: ref}
	}
	detail := ParseProxmoxConfig(vmid, raw)
	detail.Running = b.isRunning(ctx, vmid)
	resolveDetailPCIMappings(b.h, detail, ReadProxmoxPCIMappings(b.h))
	if !detail.HasPending {
		detail.HasPending = b.hasPendingChanges(ctx, vmid)
	}
	return detail, nil
}

// AttachVF attaches (or updates) a vGPU VF on a Proxmox VM using `qm set --digest`.
// Multi-vGPU (D151): attaching a different VF allocates the next free hostpciN slot;
// attaching the same VF updates its existing slot in place (idempotent, never duplicates).
func (b *ProxmoxBackend) AttachVF(ctx context.Context, id string, opts AttachOpts) (*AttachResult, error) {
	detail, err := b.GetVM(ctx, id)
	if err != nil {
		return nil, err
	}
	if detail.Running {
		return nil, fmt.Errorf("VM '%s' is running; stop it first", detail.ID)
	}
	if detail.IsTemplate {
		return nil, fmt.Errorf("VM '%s' is a template; clone it first", detail.ID)
	}
	if detail.HasPending {
		return nil, fmt.Errorf("VM '%s' has pending changes (run 'qm pending %s'); apply or revert them first", detail.ID, detail.ID)
	}
	if detail.Lock != "" {
		return nil, fmt.Errorf("VM '%s' is locked (%s); wait for the operation to finish or clear the VM lock first", detail.ID, detail.Lock)
	}
	if opts.VGPU <= 0 {
		return nil, fmt.Errorf("vGPU type ID is required for Proxmox hostpci mdev=nvidia-<type>")
	}

	wantVal := fmt.Sprintf("%s,pcie=1,mdev=nvidia-%d", opts.VF.String(), opts.VGPU)

	// Check whether the VM already has this exact VF on a hostpciN slot.
	var targetSlot string
	var existing *Attachment
	usedSlots := make(map[int]bool)
	for i := range detail.HostPCIs {
		a := &detail.HostPCIs[i]
		if idx, ok := parseHostPCISlotIndex(a.Slot); ok {
			usedSlots[idx] = true
		}
		if !a.ViaArgs && a.VF == opts.VF && existing == nil {
			existing = a
			targetSlot = a.Slot
		}
	}

	var result AttachResult
	result.VF = opts.VF
	result.VGPU = opts.VGPU

	needPCIWrite := true
	if existing != nil {
		if existing.PCIe && existing.MdevType == opts.VGPU && !existing.ViaMapping {
			// Exact same VF + type already configured: idempotent no-op for PCI.
			needPCIWrite = false
		} else {
			// Update the same slot in place while preserving user options (e.g. x-vga=1, rombar=0).
			wantVal = mergeProxmoxHostPCIOptions(existing.RawValue, opts.VF, opts.VGPU)
			result.Updated = true
		}
	} else {
		slotIdx := -1
		for s := 0; s < proxmoxMaxHostPCI; s++ {
			if !usedSlots[s] {
				slotIdx = s
				break
			}
		}
		if slotIdx < 0 {
			return nil, fmt.Errorf("VM '%s' has no free hostpci0..hostpci%d slots", detail.ID, proxmoxMaxHostPCI-1)
		}
		targetSlot = fmt.Sprintf("hostpci%d", slotIdx)
	}
	result.Slot = targetSlot

	// Windows localtime handling (D189: never write localtime: 0).
	// Proxmox VE defaults localtime to enabled when omitted on Windows ostypes;
	// only explicit localtime: 0 disables it. Explicit --localtime still writes
	// --localtime 1 when not already set to 1; omitting --localtime only emits a
	// hint when localtime is actually disabled (localtime: 0).
	setLocaltime := false
	if detail.IsWindows {
		if opts.SetLocaltime && (detail.Localtime == nil || !*detail.Localtime) {
			setLocaltime = true
		} else if !detail.EffectiveLocaltime() {
			result.Warnings = append(result.Warnings, fmt.Sprintf(
				"hint: Windows VM '%s' has localtime: 0 set; pass --localtime or run 'qm set %s --delete localtime' to avoid guest clock windback",
				detail.ID, detail.ID,
			))
		}
	}

	// Optional guest-tools ISO in the same atomic `qm set`.
	var isoSlot string
	var needISOWrite bool
	if opts.ISOPath != "" {
		slot, _, already, err := PickProxmoxCDSlot(detail, opts.ISOPath)
		if err != nil {
			result.Warnings = append(result.Warnings, fmt.Sprintf("WARNING: guest-tools ISO not attached: %v", err))
		} else if !already {
			isoSlot = slot
			needISOWrite = true
		}
	}

	if !needPCIWrite && !setLocaltime && !needISOWrite {
		result.Changed = false
		return &result, nil
	}

	// Save timestamped backup BEFORE calling `qm set`.
	backupData := b.readBackupSource(detail)
	backupPath, err := SaveVMBackup(b.h, "proxmox", detail.ID, "conf", backupData)
	if err != nil {
		return nil, err
	}
	result.BackupPath = backupPath
	result.RestoreCmd = RestoreCommand(HypervisorProxmox, detail.ID, backupPath)

	args := []string{"set", detail.ID}
	if needPCIWrite {
		args = append(args, "--"+targetSlot, wantVal)
	}
	if setLocaltime {
		args = append(args, "--localtime", "1")
	}
	if needISOWrite {
		args = append(args, "--"+isoSlot, opts.ISOPath+",media=cdrom")
	}
	if detail.Digest != "" {
		args = append(args, "--digest", detail.Digest)
	}

	res, err := b.h.Run(ctx, "qm", args...)
	if err != nil || res.ExitCode != 0 {
		return nil, fmt.Errorf("qm %s failed (exit %d): %s (backup kept at %s)",
			strings.Join(args, " "), res.ExitCode, strings.TrimSpace(res.Stderr), backupPath)
	}

	// Restore boot order if Proxmox appended the CD drive to an explicit order=.
	if needISOWrite && bootOrderWouldGrow(detail.BootOrder, isoSlot) {
		b.restoreBootOrder(ctx, detail.ID, detail.BootOrder, &result.Warnings)
	}

	result.Changed = true
	return &result, nil
}

// DetachVF removes matching hostpciN entries via `qm set --delete ... --digest ...`.
func (b *ProxmoxBackend) DetachVF(ctx context.Context, id string, opts DetachOpts) (*DetachResult, error) {
	detail, err := b.GetVM(ctx, id)
	if err != nil {
		return nil, err
	}
	if detail.Running {
		return nil, fmt.Errorf("VM '%s' is running; stop it first", detail.ID)
	}
	if detail.IsTemplate {
		return nil, fmt.Errorf("VM '%s' is a template", detail.ID)
	}
	if detail.HasPending {
		return nil, fmt.Errorf("VM '%s' has pending changes (run 'qm pending %s'); apply or revert them first", detail.ID, detail.ID)
	}
	if detail.Lock != "" {
		return nil, fmt.Errorf("VM '%s' is locked (%s); wait for the operation to finish or clear the VM lock first", detail.ID, detail.Lock)
	}

	var result DetachResult
	var delSlots []string
	var remaining int

	for _, a := range detail.HostPCIs {
		if !attachmentMatchesDetach(b.h, a, opts) {
			if attachmentIsOwnedVGPU(b.h, a, opts) {
				remaining++
			}
			continue
		}
		if a.ViaArgs {
			result.Warnings = append(result.Warnings, fmt.Sprintf(
				"WARNING: VF %s is attached via args: on VM '%s'; remove it from args: manually", a.VF, detail.ID,
			))
			continue
		}
		if a.Slot != "" {
			delSlots = append(delSlots, a.Slot)
			result.Removed = append(result.Removed, a)
		}
	}

	if len(delSlots) == 0 {
		return &result, nil
	}

	// Optionally eject guest-tools ISO when detaching the last vGPU.
	var ejectSlots []string
	if opts.EjectISO && remaining == 0 {
		for _, d := range detail.Drives {
			if d.HoldsGuestTools {
				ejectSlots = append(ejectSlots, d.Slot)
			}
		}
	}

	backupData := b.readBackupSource(detail)
	backupPath, err := SaveVMBackup(b.h, "proxmox", detail.ID, "conf", backupData)
	if err != nil {
		return nil, err
	}
	result.BackupPath = backupPath
	result.RestoreCmd = RestoreCommand(HypervisorProxmox, detail.ID, backupPath)

	args := []string{"set", detail.ID, "--delete", strings.Join(delSlots, ",")}
	for _, slot := range ejectSlots {
		args = append(args, "--"+slot, "none,media=cdrom")
	}
	if detail.Digest != "" {
		args = append(args, "--digest", detail.Digest)
	}

	res, err := b.h.Run(ctx, "qm", args...)
	if err != nil || res.ExitCode != 0 {
		return nil, fmt.Errorf("qm %s failed (exit %d): %s (backup kept at %s)",
			strings.Join(args, " "), res.ExitCode, strings.TrimSpace(res.Stderr), backupPath)
	}

	for _, slot := range ejectSlots {
		if bootOrderWouldGrow(detail.BootOrder, slot) {
			b.restoreBootOrder(ctx, detail.ID, detail.BootOrder, &result.Warnings)
			break
		}
	}

	result.Changed = true
	return &result, nil
}

// AttachISO inserts the guest-tools ISO into a free (or existing guest-tools) CD-ROM slot.
func (b *ProxmoxBackend) AttachISO(ctx context.Context, id string, isoPath string) (*ISOResult, error) {
	detail, err := b.GetVM(ctx, id)
	if err != nil {
		return nil, err
	}
	if detail.IsTemplate {
		return nil, fmt.Errorf("VM '%s' is a template; clone it first", detail.ID)
	}
	if detail.HasPending {
		return nil, fmt.Errorf("VM '%s' has pending changes (run 'qm pending %s'); apply or revert them first", detail.ID, detail.ID)
	}
	if detail.Lock != "" {
		return nil, fmt.Errorf("VM '%s' is locked (%s); wait for the operation to finish or clear the VM lock first", detail.ID, detail.Lock)
	}
	slot, added, already, err := PickProxmoxCDSlot(detail, isoPath)
	if err != nil {
		return nil, err
	}
	result := &ISOResult{
		Slot:       slot,
		ISOPath:    isoPath,
		AddedDrive: added,
	}
	if already {
		result.Changed = false
		return result, nil
	}

	backupData := b.readBackupSource(detail)
	backupPath, err := SaveVMBackup(b.h, "proxmox", detail.ID, "conf", backupData)
	if err != nil {
		return nil, err
	}
	result.BackupPath = backupPath
	result.RestoreCmd = RestoreCommand(HypervisorProxmox, detail.ID, backupPath)

	args := []string{"set", detail.ID, "--" + slot, isoPath + ",media=cdrom"}
	if detail.Digest != "" {
		args = append(args, "--digest", detail.Digest)
	}

	res, err := b.h.Run(ctx, "qm", args...)
	if err != nil || res.ExitCode != 0 {
		return nil, fmt.Errorf("qm %s failed (exit %d): %s (backup kept at %s)",
			strings.Join(args, " "), res.ExitCode, strings.TrimSpace(res.Stderr), backupPath)
	}
	if bootOrderWouldGrow(detail.BootOrder, slot) {
		b.restoreBootOrder(ctx, detail.ID, detail.BootOrder, &result.Warnings)
	}
	if added && detail.Running {
		result.Warnings = append(result.Warnings, fmt.Sprintf(
			"note: VM '%s' is running; the new CD drive %s appears after a stop and start", detail.ID, slot,
		))
	}
	result.Changed = true
	return result, nil
}

// DetachISO ejects any guest-tools ISO mounted on the VM.
func (b *ProxmoxBackend) DetachISO(ctx context.Context, id string) (*ISOResult, error) {
	detail, err := b.GetVM(ctx, id)
	if err != nil {
		return nil, err
	}
	if detail.IsTemplate {
		return nil, fmt.Errorf("VM '%s' is a template", detail.ID)
	}
	if detail.HasPending {
		return nil, fmt.Errorf("VM '%s' has pending changes (run 'qm pending %s'); apply or revert them first", detail.ID, detail.ID)
	}
	if detail.Lock != "" {
		return nil, fmt.Errorf("VM '%s' is locked (%s); wait for the operation to finish or clear the VM lock first", detail.ID, detail.Lock)
	}
	var slots []string
	for _, d := range detail.Drives {
		if d.HoldsGuestTools {
			slots = append(slots, d.Slot)
		}
	}
	result := &ISOResult{}
	if len(slots) == 0 {
		return result, nil
	}
	result.Slot = strings.Join(slots, ",")

	backupData := b.readBackupSource(detail)
	backupPath, err := SaveVMBackup(b.h, "proxmox", detail.ID, "conf", backupData)
	if err != nil {
		return nil, err
	}
	result.BackupPath = backupPath
	result.RestoreCmd = RestoreCommand(HypervisorProxmox, detail.ID, backupPath)

	args := []string{"set", detail.ID}
	for _, slot := range slots {
		args = append(args, "--"+slot, "none,media=cdrom")
	}
	if detail.Digest != "" {
		args = append(args, "--digest", detail.Digest)
	}

	res, err := b.h.Run(ctx, "qm", args...)
	if err != nil || res.ExitCode != 0 {
		return nil, fmt.Errorf("qm %s failed (exit %d): %s (backup kept at %s)",
			strings.Join(args, " "), res.ExitCode, strings.TrimSpace(res.Stderr), backupPath)
	}
	for _, slot := range slots {
		if bootOrderWouldGrow(detail.BootOrder, slot) {
			b.restoreBootOrder(ctx, detail.ID, detail.BootOrder, &result.Warnings)
			break
		}
	}
	result.Changed = true
	return result, nil
}

// PrintAttachSnippet renders a copy-pasteable `qm set` command for Proxmox.
func (b *ProxmoxBackend) PrintAttachSnippet(vm *VMInfo, vf devices.BDF, vgpuType int, isoPath string) string {
	vmid := "<VMID>"
	slot := "hostpci0"
	if vm != nil {
		if vm.ID != "" {
			vmid = vm.ID
		}
		used := make(map[int]bool)
		for _, a := range vm.HostPCIs {
			if idx, ok := parseHostPCISlotIndex(a.Slot); ok {
				used[idx] = true
			}
		}
		for s := 0; s < proxmoxMaxHostPCI; s++ {
			if !used[s] {
				slot = fmt.Sprintf("hostpci%d", s)
				break
			}
		}
	}
	var sb strings.Builder
	sb.WriteString("# Proxmox VE vGPU attachment command:\n")
	if vgpuType > 0 {
		fmt.Fprintf(&sb, "qm set %s --%s %s,pcie=1,mdev=nvidia-%d", vmid, slot, vf, vgpuType)
	} else {
		fmt.Fprintf(&sb, "qm set %s --%s %s,pcie=1,mdev=nvidia-<TYPE_ID>", vmid, slot, vf)
	}
	if isoPath != "" {
		fmt.Fprintf(&sb, " --ide2 %s,media=cdrom", isoPath)
	}
	sb.WriteByte('\n')
	if vm != nil && vm.IsWindows && !vm.EffectiveLocaltime() {
		fmt.Fprintf(&sb, "# Windows clock hint: qm set %s --delete localtime\n", vmid)
	}
	if (vm == nil || !vm.HasOVMFMMIO64) && (ReadVFBAR1Size(b.h, vf) >= ovmfMMIO64ThresholdBytes || vmHasMultipleVFsAfter(vm, vf)) {
		sb.WriteString(FormatOVMFMMIO64Snippet(HypervisorProxmox, vm))
	}
	return sb.String()
}

// PrintISOSnippet renders a `qm set` command to insert the guest-tools ISO.
func (b *ProxmoxBackend) PrintISOSnippet(vm *VMInfo, isoPath string) string {
	vmid := "<VMID>"
	if vm != nil && vm.ID != "" {
		vmid = vm.ID
	}
	return fmt.Sprintf("# Proxmox VE guest-tools ISO command:\nqm set %s --ide2 %s,media=cdrom\n", vmid, isoPath)
}

func (b *ProxmoxBackend) readConfigRaw(ctx context.Context, vmid string) (string, error) {
	// Prefer `qm config <vmid>` because it includes the authoritative `digest:` line.
	if res, err := b.h.Run(ctx, "qm", "config", vmid); err == nil && res.ExitCode == 0 && strings.TrimSpace(res.Stdout) != "" {
		return res.Stdout, nil
	}
	confPath := b.h.RootPath("etc", "pve", "qemu-server", vmid+".conf")
	data, err := b.h.ReadFile(confPath)
	if err != nil {
		return "", err
	}
	return string(data), nil
}

func (b *ProxmoxBackend) readBackupSource(detail *VMDetail) []byte {
	confPath := b.h.RootPath("etc", "pve", "qemu-server", detail.ID+".conf")
	if data, err := b.h.ReadFile(confPath); err == nil && len(data) > 0 {
		return data
	}
	// Strip synthetic `digest:` emitted by `qm config` so a fallback backup never
	// corrupts /etc/pve/qemu-server/<vmid>.conf if restored manually.
	var kept []string
	for _, line := range strings.Split(detail.RawConfig, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "digest:") {
			continue
		}
		kept = append(kept, line)
	}
	return []byte(strings.Join(kept, "\n"))
}

func (b *ProxmoxBackend) hasPendingChanges(ctx context.Context, vmid string) bool {
	// 1. Check /etc/pve/qemu-server/<vmid>.conf directly for a [PENDING] section.
	confPath := b.h.RootPath("etc", "pve", "qemu-server", vmid+".conf")
	if data, err := b.h.ReadFile(confPath); err == nil {
		for _, line := range strings.Split(string(data), "\n") {
			if strings.HasPrefix(strings.TrimRight(line, "\r"), "[PENDING]") {
				return true
			}
		}
		return false
	}
	// 2. Fallback to `qm pending <vmid>` when .conf is not directly readable.
	if res, err := b.h.Run(ctx, "qm", "pending", vmid); err == nil && res.ExitCode == 0 {
		for _, raw := range strings.Split(res.Stdout, "\n") {
			line := strings.TrimSpace(raw)
			if strings.HasPrefix(line, "pending ") || strings.HasPrefix(line, "delete ") || strings.HasPrefix(line, "[PENDING]") {
				return true
			}
		}
	}
	return false
}

func (b *ProxmoxBackend) isRunning(ctx context.Context, vmid string) bool {
	if res, err := b.h.Run(ctx, "qm", "status", vmid); err == nil && res.ExitCode == 0 {
		for _, line := range strings.Split(res.Stdout, "\n") {
			k, v, ok := strings.Cut(strings.TrimSpace(line), ":")
			if ok && strings.TrimSpace(k) == "status" {
				return strings.TrimSpace(v) == "running"
			}
		}
	}
	pidRaw, err := sys.ReadTrimmed(b.h, b.h.RootPath("var", "run", "qemu-server", vmid+".pid"))
	if err != nil || !isAllDigits(pidRaw) {
		return false
	}
	cmd, err := b.h.ReadFile(b.h.ProcPath(pidRaw, "cmdline"))
	if err != nil {
		return false
	}
	args := splitNulArgs(cmd)
	for i := 0; i+1 < len(args); i++ {
		if args[i] == "-id" && args[i+1] == vmid {
			return true
		}
	}
	return false
}

func (b *ProxmoxBackend) restoreBootOrder(ctx context.Context, vmid, bootOrder string, warnings *[]string) {
	args := []string{"set", vmid, "--boot", bootOrder}
	if raw, err := b.readConfigRaw(ctx, vmid); err == nil {
		if d := ParseProxmoxConfig(vmid, raw).Digest; d != "" {
			args = append(args, "--digest", d)
		}
	}
	if res, err := b.h.Run(ctx, "qm", args...); err != nil || res.ExitCode != 0 {
		*warnings = append(*warnings, fmt.Sprintf(
			"note: Proxmox appended the CD drive to boot order; restore with: qm set %s --boot '%s'", vmid, bootOrder,
		))
	}
}

type qmListRow struct {
	id      string
	name    string
	running bool
}

func isQMListStatus(s string) bool {
	switch strings.ToLower(s) {
	case "running", "stopped", "paused":
		return true
	}
	return false
}

func parseQMList(out string) []qmListRow {
	var rows []qmListRow
	for i, raw := range strings.Split(out, "\n") {
		line := strings.TrimSpace(raw)
		if line == "" {
			continue
		}
		fields := strings.Fields(line)
		if i == 0 && len(fields) > 0 && strings.EqualFold(fields[0], "VMID") {
			continue
		}
		if len(fields) < 2 || !isAllDigits(fields[0]) {
			continue
		}
		var name, status string
		if len(fields) == 2 {
			if !isQMListStatus(fields[1]) {
				continue
			}
			status = fields[1]
		} else if isQMListStatus(fields[1]) && !isQMListStatus(fields[2]) {
			// Nameless Proxmox VM: `qm list` omits the NAME token, shifting STATUS into fields[1].
			status = fields[1]
		} else {
			name = fields[1]
			status = fields[2]
		}
		rows = append(rows, qmListRow{
			id:      fields[0],
			name:    name,
			running: strings.EqualFold(status, "running") || strings.EqualFold(status, "paused"),
		})
	}
	return rows
}

// ParseProxmoxConfig parses `qm config <vmid>` or `/etc/pve/qemu-server/<vmid>.conf`.
func ParseProxmoxConfig(vmid, raw string) *VMDetail {
	d := &VMDetail{
		VMInfo: VMInfo{
			ID:         vmid,
			Hypervisor: HypervisorProxmox,
		},
		RawConfig: raw,
	}

	inMainSection := true
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimRight(line, "\r")
		if strings.HasPrefix(line, "[") {
			inMainSection = false
			if strings.HasPrefix(line, "[PENDING]") {
				d.HasPending = true
			}
			continue
		}
		if !inMainSection || line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		key := strings.TrimSpace(k)
		val := strings.TrimSpace(v)

		switch {
		case key == "digest":
			d.Digest = val
		case key == "name":
			d.Name = val
		case key == "machine":
			d.Machine = val
		case key == "bios":
			d.BIOS = val
		case key == "ostype":
			d.OSType = val
			d.IsWindows = strings.HasPrefix(strings.ToLower(val), "w")
			if d.IsWindows {
				// Proxmox QemuServer automatically enables Hyper-V enlightenments for Windows ostypes.
				d.HasHyperV = true
			}
		case key == "vga":
			vgaModel, _, _ := strings.Cut(val, ",")
			d.VideoModel = strings.ToLower(strings.TrimSpace(vgaModel))
		case key == "agent":
			d.HasQGA = parseProxmoxAgentEnabled(val)
		case key == "cpu":
			hv, hidden := parseProxmoxCPUFlags(val)
			if hv {
				d.HasHyperV = true
			}
			if hidden {
				d.KVMHidden = true
			}
		case key == "localtime":
			// Proxmox omits localtime: by default and enables localtime automatically
			// for Windows ostypes (see VMInfo.EffectiveLocaltime); record explicit values
			// so explicit localtime: 0 is distinguished from omitted.
			lt := val == "1" || strings.EqualFold(val, "true") || strings.EqualFold(val, "on")
			d.Localtime = &lt
		case key == "template":
			d.IsTemplate = val == "1" || strings.EqualFold(val, "true")
		case key == "lock":
			d.Lock = val
		case key == "boot":
			d.BootOrder = val
		case key == "scsihw":
			d.SCSIController = val
		case strings.HasPrefix(key, "hostpci") && isAllDigits(strings.TrimPrefix(key, "hostpci")):
			if att, ok := parseProxmoxHostPCI(key, val); ok {
				d.HostPCIs = append(d.HostPCIs, att)
			}
		case key == "args":
			d.QEMUArgs = val
			if strings.Contains(val, "X-PciMmio64Mb") {
				d.HasOVMFMMIO64 = true
			}
			if shmem := parseQEMUArgsShmem(val); shmem != "" {
				d.Shmem = shmem
			}
			if strings.Contains(val, "kvm=off") {
				d.KVMHidden = true
			}
			if strings.Contains(val, "hv_") || strings.Contains(val, "hv-") {
				d.HasHyperV = true
			}
			for _, att := range parseProxmoxArgsVFs(val) {
				d.HostPCIs = append(d.HostPCIs, att)
				d.HasArgsVF = true
			}
		case isProxmoxDriveKey(key):
			ds := parseProxmoxDrive(key, val)
			d.Drives = append(d.Drives, ds)
			if ds.HoldsGuestTools {
				d.ISOAttached = true
				d.ISOSlot = ds.Slot
				if vol, _, _ := strings.Cut(val, ","); vol != "" {
					d.ISOPath = vol
				}
			}
		}
	}
	return d
}

func parseProxmoxHostPCI(slot, val string) (Attachment, bool) {
	att := Attachment{Slot: slot, RawValue: val}
	hasVF := false
	for _, tok := range strings.Split(val, ",") {
		tok = strings.TrimSpace(tok)
		if tok == "" {
			continue
		}
		k, v, hasEq := strings.Cut(tok, "=")
		if !hasEq {
			first, _, _ := strings.Cut(k, ";")
			if bdf, err := devices.ParseBDF(first); err == nil && !hasVF {
				att.VF = bdf
				hasVF = true
			}
			continue
		}
		switch k {
		case "host":
			first, _, _ := strings.Cut(v, ";")
			if bdf, err := devices.ParseBDF(first); err == nil && !hasVF {
				att.VF = bdf
				hasVF = true
			}
		case "mapping":
			att.ViaMapping = true
			att.MappingName = v
		case "mdev":
			if strings.HasPrefix(v, "nvidia-") {
				if id, err := strconv.Atoi(strings.TrimPrefix(v, "nvidia-")); err == nil && id > 0 {
					att.MdevType = id
					att.PersistedType = id
				}
			}
		case "pcie":
			att.PCIe = v == "1" || strings.EqualFold(v, "true") || strings.EqualFold(v, "on")
		}
	}
	return att, hasVF || att.ViaMapping
}

// mergeProxmoxHostPCIOptions builds the updated hostpciN value for an in-place
// update while preserving unrecognized user options (e.g. x-vga=1, rombar=0, romfile=...).
func mergeProxmoxHostPCIOptions(existingRaw string, vf devices.BDF, vgpuType int) string {
	parts := []string{
		vf.String(),
		"pcie=1",
		fmt.Sprintf("mdev=nvidia-%d", vgpuType),
	}
	if strings.TrimSpace(existingRaw) == "" {
		return strings.Join(parts, ",")
	}
	for _, tok := range strings.Split(existingRaw, ",") {
		tok = strings.TrimSpace(tok)
		if tok == "" {
			continue
		}
		k, _, hasEq := strings.Cut(tok, "=")
		if !hasEq {
			first, _, _ := strings.Cut(k, ";")
			if _, err := devices.ParseBDF(first); err == nil {
				continue
			}
			parts = append(parts, tok)
			continue
		}
		switch strings.TrimSpace(k) {
		case "host", "mapping", "pcie", "mdev":
			continue
		default:
			parts = append(parts, tok)
		}
	}
	return strings.Join(parts, ",")
}

// ProxmoxPCIMapEntry describes one `map` line inside a pci:<name> stanza.
type ProxmoxPCIMapEntry struct {
	Node string
	BDFs []devices.BDF
}

// ProxmoxPCIMapping describes one pci:<name> stanza from /etc/pve/mapping/pci.cfg.
type ProxmoxPCIMapping struct {
	Name    string
	BDFs    []devices.BDF
	Vendors []uint16
	Entries []ProxmoxPCIMapEntry
}

// ReadProxmoxPCIMappings parses /etc/pve/mapping/pci.cfg when present,
// returning a map from mapping name to its configured PCI BDFs and vendor IDs.
func ReadProxmoxPCIMappings(h sys.Host) map[string]ProxmoxPCIMapping {
	if h == nil {
		return nil
	}
	data, err := h.ReadFile(h.RootPath("etc", "pve", "mapping", "pci.cfg"))
	if err != nil || len(data) == 0 {
		return nil
	}
	return parseProxmoxPCIMappings(string(data))
}

func localHostShortName(h sys.Host) string {
	if h == nil {
		return ""
	}
	hn, err := h.Hostname()
	if err != nil {
		return ""
	}
	localNode := strings.TrimSpace(hn)
	if dot := strings.IndexByte(localNode, '.'); dot > 0 {
		localNode = localNode[:dot]
	}
	return localNode
}

// localMappingBDFs returns the PCI BDFs from m that belong to localNode.
// When localNode is known and m.Entries is non-empty, only entries with an empty
// node or matching localNode are returned; remote nodes' BDFs are never borrowed.
func localMappingBDFs(m ProxmoxPCIMapping, localNode string) []devices.BDF {
	if localNode == "" || len(m.Entries) == 0 {
		return m.BDFs
	}
	var out []devices.BDF
	for _, ent := range m.Entries {
		if ent.Node == "" || strings.EqualFold(ent.Node, localNode) {
			out = append(out, ent.BDFs...)
		}
	}
	return out
}

// resolveDetailPCIMappings populates Attachment.VF for Proxmox PCI resource
// mappings (hostpciN: mapping=<name>) that resolve to a local BDF on this host.
func resolveDetailPCIMappings(h sys.Host, detail *VMDetail, mappings map[string]ProxmoxPCIMapping) {
	if detail == nil || len(mappings) == 0 {
		return
	}
	localNode := localHostShortName(h)
	var (
		liveLoaded bool
		liveBySlot map[string]devices.BDF
		liveList   []devices.BDF
		claimed    = make(map[devices.BDF]bool)
	)
	for _, a := range detail.HostPCIs {
		if a.VF != (devices.BDF{}) {
			claimed[a.VF] = true
		}
	}
	for i := range detail.HostPCIs {
		a := &detail.HostPCIs[i]
		if !a.ViaMapping || a.VF != (devices.BDF{}) {
			continue
		}
		m, ok := mappings[a.MappingName]
		if !ok {
			continue
		}
		cand := localMappingBDFs(m, localNode)
		if len(cand) > 0 {
			a.MappingBDFs = append([]devices.BDF(nil), cand...)
		}
		if len(cand) == 1 {
			a.VF = cand[0]
		} else if len(cand) > 1 && detail.Running && h != nil {
			// Multi-VF PCI resource mapping: resolve the live VF actually held by this
			// running QEMU process rather than collapsing every pooled VM onto cand[0].
			if !liveLoaded {
				liveBySlot, liveList = resolveProxmoxLiveMappingVFs(h, detail.ID)
				liveLoaded = true
			}
			candSet := make(map[devices.BDF]bool, len(cand))
			for _, bdf := range cand {
				candSet[bdf] = true
			}
			if bdf, ok := liveBySlot[a.Slot]; ok && candSet[bdf] && !claimed[bdf] {
				a.VF = bdf
				claimed[bdf] = true
				continue
			}
			for _, bdf := range liveList {
				if candSet[bdf] && !claimed[bdf] {
					a.VF = bdf
					claimed[bdf] = true
					break
				}
			}
		}
	}
}

func resolveProxmoxLiveMappingVFs(h sys.Host, vmid string) (map[string]devices.BDF, []devices.BDF) {
	if h == nil || vmid == "" {
		return nil, nil
	}
	var pidRaw []byte
	for _, pidPath := range []string{
		h.RootPath("run", "qemu-server", vmid+".pid"),
		h.RootPath("var", "run", "qemu-server", vmid+".pid"),
	} {
		if data, err := h.ReadFile(pidPath); err == nil && len(data) > 0 {
			pidRaw = data
			break
		}
	}
	pid := strings.TrimSpace(string(pidRaw))
	if !isAllDigits(pid) {
		return nil, nil
	}
	cmdline, err := h.ReadFile(h.ProcPath(pid, "cmdline"))
	if err != nil || len(cmdline) == 0 {
		return nil, nil
	}
	bySlot := make(map[string]devices.BDF)
	var list []devices.BDF
	for _, arg := range splitNulArgs(cmdline) {
		var rest string
		switch {
		case strings.HasPrefix(arg, "vfio-pci,"):
			rest = arg[len("vfio-pci,"):]
		case strings.HasPrefix(arg, "driver=vfio-pci,"):
			rest = arg[len("driver=vfio-pci,"):]
		default:
			continue
		}
		var (
			slotID   string
			bdf      devices.BDF
			sysfsDev string
		)
		for _, tok := range strings.Split(rest, ",") {
			k, v, ok := strings.Cut(tok, "=")
			if !ok {
				continue
			}
			switch k {
			case "id":
				slotID = v
			case "host":
				if parsed, err := devices.ParseBDF(v); err == nil {
					bdf = parsed
				}
			case "sysfsdev":
				sysfsDev = v
			}
		}
		if bdf == (devices.BDF{}) && sysfsDev != "" {
			bdf = resolveProxmoxSysfsDevBDF(h, sysfsDev)
		}
		if bdf == (devices.BDF{}) {
			continue
		}
		if slotID != "" {
			bySlot[slotID] = bdf
		}
		list = append(list, bdf)
	}
	return bySlot, list
}

func resolveProxmoxSysfsDevBDF(h sys.Host, sysfsDev string) devices.BDF {
	clean := filepath.Clean(sysfsDev)
	if strings.HasPrefix(clean, "/sys/bus/mdev/devices/") {
		uuid := filepath.Base(clean)
		if vf, _ := resolveLibvirtMdevSysfs(h, uuid); vf != (devices.BDF{}) {
			return vf
		}
	}
	if bdf, err := devices.ParseBDF(filepath.Base(filepath.Dir(clean))); err == nil {
		return bdf
	}
	if h != nil && strings.HasPrefix(clean, "/sys/") {
		rel := strings.TrimPrefix(clean, "/sys/")
		if target, err := h.Readlink(h.SysfsPath(rel)); err == nil && target != "" {
			if bdf, err := devices.ParseBDF(filepath.Base(filepath.Dir(filepath.Clean(target)))); err == nil {
				return bdf
			}
		}
	}
	return devices.BDF{}
}

func parseProxmoxPCIMappings(raw string) map[string]ProxmoxPCIMapping {
	out := make(map[string]ProxmoxPCIMapping)
	var curName string
	for _, line := range strings.Split(raw, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if !strings.HasPrefix(line, " ") && !strings.HasPrefix(line, "\t") {
			if strings.HasPrefix(trimmed, "pci:") {
				curName = strings.TrimSpace(strings.TrimPrefix(trimmed, "pci:"))
				if curName != "" {
					if _, exists := out[curName]; !exists {
						out[curName] = ProxmoxPCIMapping{Name: curName}
					}
				}
			} else {
				curName = ""
			}
			continue
		}
		if curName == "" || !strings.HasPrefix(trimmed, "map ") {
			continue
		}
		m := out[curName]
		var entry ProxmoxPCIMapEntry
		spec := strings.TrimSpace(strings.TrimPrefix(trimmed, "map "))
		for _, tok := range strings.Split(spec, ",") {
			k, v, ok := strings.Cut(strings.TrimSpace(tok), "=")
			if !ok {
				continue
			}
			switch k {
			case "node":
				entry.Node = strings.TrimSpace(v)
			case "path":
				for _, p := range strings.Split(v, ";") {
					if bdf, err := devices.ParseBDF(strings.TrimSpace(p)); err == nil {
						m.BDFs = append(m.BDFs, bdf)
						entry.BDFs = append(entry.BDFs, bdf)
					}
				}
			case "id":
				vendorStr, _, hasColon := strings.Cut(strings.TrimSpace(v), ":")
				if hasColon {
					if vID, err := strconv.ParseUint(strings.TrimPrefix(strings.ToLower(vendorStr), "0x"), 16, 16); err == nil {
						m.Vendors = append(m.Vendors, uint16(vID))
					}
				}
			}
		}
		if len(entry.BDFs) > 0 {
			m.Entries = append(m.Entries, entry)
		}
		out[curName] = m
	}
	return out
}

func parseProxmoxArgsVFs(argsLine string) []Attachment {
	var out []Attachment
	for _, field := range strings.Fields(argsLine) {
		if !strings.HasPrefix(field, "vfio-pci,") {
			continue
		}
		for _, tok := range strings.Split(field[len("vfio-pci,"):], ",") {
			k, v, ok := strings.Cut(tok, "=")
			if ok && k == "host" {
				if bdf, err := devices.ParseBDF(v); err == nil {
					out = append(out, Attachment{
						Slot:    "args",
						VF:      bdf,
						ViaArgs: true,
					})
				}
			}
		}
	}
	return out
}

func parseProxmoxAgentEnabled(val string) bool {
	for i, tok := range strings.Split(val, ",") {
		tok = strings.TrimSpace(tok)
		if tok == "" {
			continue
		}
		k, v, hasEq := strings.Cut(tok, "=")
		if !hasEq {
			if i == 0 {
				return tok == "1" || strings.EqualFold(tok, "true") || strings.EqualFold(tok, "on")
			}
			continue
		}
		if strings.EqualFold(strings.TrimSpace(k), "enabled") {
			v = strings.TrimSpace(v)
			return v == "1" || strings.EqualFold(v, "true") || strings.EqualFold(v, "on")
		}
	}
	return false
}

func parseProxmoxCPUFlags(val string) (hasHyperV, kvmHidden bool) {
	lower := strings.ToLower(val)
	if strings.Contains(lower, "hv_") || strings.Contains(lower, "hv-") {
		hasHyperV = true
	}
	for _, tok := range strings.Split(val, ",") {
		tok = strings.TrimSpace(tok)
		k, v, ok := strings.Cut(tok, "=")
		if !ok {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(k), "hidden") {
			v = strings.TrimSpace(v)
			if v == "1" || strings.EqualFold(v, "on") || strings.EqualFold(v, "true") {
				kvmHidden = true
			}
		}
	}
	return hasHyperV, kvmHidden
}

// parseQEMUArgsShmem extracts an ivshmem / Looking Glass summary (e.g. "looking-glass:64M"
// or "ivshmem:64M") from a QEMU args string when ivshmem is configured.
func parseQEMUArgsShmem(argsLine string) string {
	lower := strings.ToLower(argsLine)
	if !strings.Contains(lower, "ivshmem") {
		return ""
	}
	var name, size string
	for _, field := range strings.Fields(argsLine) {
		if !strings.Contains(field, ",") {
			continue
		}
		isMemBackend := strings.HasPrefix(field, "memory-backend-file,") || strings.Contains(field, "ivshmem")
		if !isMemBackend {
			continue
		}
		for _, tok := range strings.Split(field, ",") {
			k, v, ok := strings.Cut(tok, "=")
			if !ok {
				continue
			}
			k = strings.TrimSpace(k)
			v = strings.Trim(strings.TrimSpace(v), `"'`)
			switch k {
			case "mem-path":
				if idx := strings.LastIndexByte(v, '/'); idx >= 0 && idx+1 < len(v) {
					name = v[idx+1:]
				} else if v != "" {
					name = v
				}
			case "size":
				if v != "" {
					size = v
				}
			}
		}
	}
	if name == "" {
		name = "ivshmem"
	}
	if size != "" {
		return name + ":" + size
	}
	return name
}

func parseHostPCISlotIndex(slot string) (int, bool) {
	if !strings.HasPrefix(slot, "hostpci") {
		return 0, false
	}
	n, err := strconv.Atoi(strings.TrimPrefix(slot, "hostpci"))
	if err != nil || n < 0 || n >= proxmoxMaxHostPCI {
		return 0, false
	}
	return n, true
}

func isProxmoxDriveKey(key string) bool {
	for _, prefix := range []string{"ide", "sata", "scsi", "virtio"} {
		if strings.HasPrefix(key, prefix) && isAllDigits(strings.TrimPrefix(key, prefix)) {
			return true
		}
	}
	return false
}

func driveBusOf(slot string) string {
	for _, prefix := range []string{"ide", "sata", "scsi", "virtio"} {
		if strings.HasPrefix(slot, prefix) {
			return prefix
		}
	}
	return ""
}

func parseProxmoxDrive(slot, val string) DriveSlot {
	isCD := strings.Contains(val, "media=cdrom")
	vol, _, _ := strings.Cut(val, ",")
	vol = strings.TrimSpace(vol)
	vol = strings.TrimPrefix(vol, "file=")
	isEmpty := isCD && strings.TrimSpace(vol) == "none"
	return DriveSlot{
		Slot:            slot,
		Value:           val,
		Bus:             driveBusOf(slot),
		IsCDROM:         isCD,
		IsEmpty:         isEmpty,
		HoldsGuestTools: IsGuestToolsISO(val),
	}
}

// PickProxmoxCDSlot chooses a safe Proxmox drive slot for the guest-tools ISO
// without ever overwriting an existing disk or non-tools ISO.
// Returns (slot, addedNewDrive, alreadyMountedSameISO, error).
func PickProxmoxCDSlot(detail *VMDetail, isoRef string) (string, bool, bool, error) {
	occupied := make(map[string]bool, len(detail.Drives))
	for _, d := range detail.Drives {
		occupied[d.Slot] = true
		if d.HoldsGuestTools {
			vol, _, _ := strings.Cut(d.Value, ",")
			return d.Slot, false, strings.TrimSpace(vol) == isoRef, nil
		}
	}

	// Determine preferred bus: Windows never uses scsi (requires virtio-scsi driver).
	prefBus := "ide"
	if !detail.IsWindows {
		if strings.HasPrefix(detail.SCSIController, "virtio-scsi") {
			prefBus = "scsi"
		} else {
			for _, d := range detail.Drives {
				if d.Bus == "sata" {
					prefBus = "sata"
					break
				}
			}
		}
	}

	// 1. Existing empty CD-ROM drive on preferred bus.
	for _, d := range detail.Drives {
		if d.IsEmpty && d.Bus == prefBus {
			return d.Slot, false, false, nil
		}
	}
	// 2. Free slot on preferred bus.
	if s := firstFreeProxmoxBusSlot(prefBus, occupied); s != "" {
		return s, true, false, nil
	}
	// 3. Any empty CD-ROM drive (skipping scsi for Windows).
	for _, d := range detail.Drives {
		if d.IsEmpty && (!detail.IsWindows || d.Bus != "scsi") {
			return d.Slot, false, false, nil
		}
	}
	// 4. Fallback to any free ide or sata slot.
	if s := firstFreeProxmoxBusSlot("ide", occupied); s != "" {
		return s, true, false, nil
	}
	if s := firstFreeProxmoxBusSlot("sata", occupied); s != "" {
		return s, true, false, nil
	}
	return "", false, false, fmt.Errorf(
		"VM '%s' has no free CD-ROM slot (ide0..ide3 and sata0..sata5 are all in use); empty a CD drive first",
		detail.ID,
	)
}

func firstFreeProxmoxBusSlot(bus string, occupied map[string]bool) string {
	switch bus {
	case "ide":
		for _, s := range []string{"ide2", "ide0", "ide1", "ide3"} {
			if !occupied[s] {
				return s
			}
		}
	case "sata":
		for i := 0; i <= 5; i++ {
			s := fmt.Sprintf("sata%d", i)
			if !occupied[s] {
				return s
			}
		}
	case "scsi":
		for i := 0; i <= 30; i++ {
			s := fmt.Sprintf("scsi%d", i)
			if !occupied[s] {
				return s
			}
		}
	}
	return ""
}

func bootOrderWouldGrow(boot, slot string) bool {
	if boot == "" || slot == "" {
		return false
	}
	idx := strings.Index(boot, "order=")
	if idx < 0 {
		return false
	}
	rest := boot[idx+len("order="):]
	if comma := strings.IndexByte(rest, ','); comma >= 0 {
		rest = rest[:comma]
	}
	for _, item := range strings.Split(rest, ";") {
		if strings.TrimSpace(item) == slot {
			return false
		}
	}
	return true
}
