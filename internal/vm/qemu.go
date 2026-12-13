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

// QEMUBackend provides Generic KVM/QEMU support: discovers unmanaged running
// QEMU processes from /proc and generates copy-pasteable `--print` CLI snippets.
type QEMUBackend struct {
	h sys.Host
}

var _ Backend = (*QEMUBackend)(nil)

// NewQEMUBackend creates a Generic KVM/QEMU backend.
func NewQEMUBackend(h sys.Host) *QEMUBackend {
	return &QEMUBackend{h: h}
}

func (b *QEMUBackend) Name() string         { return "qemu" }
func (b *QEMUBackend) Kind() HypervisorKind { return HypervisorGenericKVM }

// ListVMs scans /proc/<pid>/cmdline for running qemu-system / kvm processes not
// managed by Proxmox or libvirt.
func (b *QEMUBackend) ListVMs(_ context.Context) ([]VMInfo, error) {
	entries, err := b.h.ReadDir(b.h.ProcPath())
	if err != nil {
		return nil, nil
	}
	var vms []VMInfo
	for _, e := range entries {
		if !isAllDigits(e.Name()) {
			continue
		}
		data, err := b.h.ReadFile(b.h.ProcPath(e.Name(), "cmdline"))
		if err != nil || len(data) == 0 {
			continue
		}
		args := splitNulArgs(data)
		if len(args) == 0 {
			continue
		}
		exe := filepath.Base(args[0])
		if !strings.Contains(exe, "qemu-system") && exe != "kvm" {
			continue
		}
		if isManagedQEMU(args) {
			continue
		}
		vm := parseQEMUCmdline(e.Name(), args)
		if len(vm.HostPCIs) == 0 {
			continue
		}
		vms = append(vms, vm)
	}
	sort.Slice(vms, func(i, j int) bool { return vms[i].ID < vms[j].ID })
	return vms, nil
}

// GetVM looks up a running unmanaged QEMU VM by ID ("pid <N>" or "<N>") or name.
func (b *QEMUBackend) GetVM(ctx context.Context, id string) (*VMDetail, error) {
	vms, err := b.ListVMs(ctx)
	if err != nil {
		return nil, err
	}
	for _, v := range vms {
		if v.ID == id || v.Name == id || v.ID == "pid "+id {
			return &VMDetail{VMInfo: v}, nil
		}
	}
	return nil, &ErrVMNotFound{Ref: id}
}

// AttachVF returns a `--print` snippet and ErrUnsupportedOp because plain QEMU
// has no persistent VM configuration file to edit.
func (b *QEMUBackend) AttachVF(_ context.Context, _ string, opts AttachOpts) (*AttachResult, error) {
	snippet := b.PrintAttachSnippet(nil, opts.VF, opts.VGPU, opts.ISOPath)
	return &AttachResult{
		VF:      opts.VF,
		VGPU:    opts.VGPU,
		Snippet: snippet,
	}, fmt.Errorf("%w: plain QEMU has no persistent VM definition; run 'geforce-sriov vm attach --print --vf %s'", ErrUnsupportedOp, opts.VF)
}

// DetachVF returns ErrUnsupportedOp because plain QEMU has no persistent definition.
func (b *QEMUBackend) DetachVF(_ context.Context, _ string, _ DetachOpts) (*DetachResult, error) {
	return nil, fmt.Errorf("%w: remove the -device vfio-pci flag from your QEMU command line", ErrUnsupportedOp)
}

// AttachISO returns a `-cdrom` snippet and ErrUnsupportedOp for plain QEMU.
func (b *QEMUBackend) AttachISO(_ context.Context, _ string, isoPath string) (*ISOResult, error) {
	snippet := b.PrintISOSnippet(nil, isoPath)
	return &ISOResult{
		ISOPath: isoPath,
		Snippet: snippet,
	}, fmt.Errorf("%w: add '-cdrom %s' to your QEMU command line", ErrUnsupportedOp, isoPath)
}

// DetachISO returns ErrUnsupportedOp for plain QEMU.
func (b *QEMUBackend) DetachISO(_ context.Context, _ string) (*ISOResult, error) {
	return nil, fmt.Errorf("%w: remove the -cdrom / -drive media=cdrom flag from your QEMU command line", ErrUnsupportedOp)
}

// PrintAttachSnippet renders clean, copy-pasteable host sysfs and QEMU CLI flags.
func (b *QEMUBackend) PrintAttachSnippet(vm *VMInfo, vf devices.BDF, vgpuType int, isoPath string) string {
	var sb strings.Builder
	rpIndex := 0
	if vm != nil {
		rpIndex = len(vm.HostPCIs)
	}
	rpID := fmt.Sprintf("gs_rp%d", rpIndex)
	rpSlot := 0x10 + rpIndex

	sb.WriteString("# Generic KVM / QEMU vGPU attachment snippet\n")
	if vgpuType > 0 {
		fmt.Fprintf(&sb, "# 1. Assign vGPU type %d and keep VF %s awake on the host:\n", vgpuType, vf)
		fmt.Fprintf(&sb, "echo %d | sudo tee /sys/bus/pci/devices/%s/nvidia/current_vgpu_type\n", vgpuType, vf)
	} else {
		fmt.Fprintf(&sb, "# 1. Assign a vGPU type (see 'geforce-sriov vm types') and keep VF %s awake on the host:\n", vf)
		fmt.Fprintf(&sb, "echo <TYPE_ID> | sudo tee /sys/bus/pci/devices/%s/nvidia/current_vgpu_type\n", vf)
	}
	fmt.Fprintf(&sb, "echo on | sudo tee /sys/bus/pci/devices/%s/power/control\n\n", vf)

	sb.WriteString("# 2. Add these flags to your qemu-system-x86_64 command line (use -machine q35 and OVMF):\n")
	fmt.Fprintf(&sb, "-device pcie-root-port,id=%s,bus=pcie.0,slot=0x%x \\\n", rpID, rpSlot)
	fmt.Fprintf(&sb, "-device vfio-pci,host=%s,bus=%s", vf, rpID)
	if isoPath != "" {
		fmt.Fprintf(&sb, " \\\n-cdrom %s\n", isoPath)
	} else {
		sb.WriteByte('\n')
	}
	sb.WriteString("\n# Note: for Windows guests, also add: -rtc base=localtime\n")
	if (vm == nil || !vm.HasOVMFMMIO64) && (ReadVFBAR1Size(b.h, vf) >= ovmfMMIO64ThresholdBytes || vmHasMultipleVFsAfter(vm, vf)) {
		sb.WriteByte('\n')
		sb.WriteString(FormatOVMFMMIO64Snippet(HypervisorGenericKVM, vm))
	}
	return sb.String()
}

// PrintISOSnippet renders the QEMU flags to attach the guest-tools ISO.
func (b *QEMUBackend) PrintISOSnippet(_ *VMInfo, isoPath string) string {
	var sb strings.Builder
	sb.WriteString("# Add the guest-tools ISO to your QEMU command line:\n")
	fmt.Fprintf(&sb, "-cdrom %s\n", isoPath)
	fmt.Fprintf(&sb, "# Or read-only explicit drive:\n-drive file=%s,media=cdrom,readonly=on\n", isoPath)
	return sb.String()
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func splitNulArgs(data []byte) []string {
	raw := strings.Split(string(data), "\x00")
	var out []string
	for _, a := range raw {
		if a != "" {
			out = append(out, a)
		}
	}
	return out
}

func isManagedQEMU(args []string) bool {
	for _, a := range args {
		if a == "-id" || strings.HasPrefix(a, "guest=") || strings.Contains(a, "/var/run/qemu-server/") || strings.Contains(a, "/run/qemu-server/") {
			return true
		}
	}
	return false
}

func parseQEMUCmdline(pid string, args []string) VMInfo {
	vm := VMInfo{
		ID:         "pid " + pid,
		Name:       "pid " + pid,
		Hypervisor: HypervisorGenericKVM,
		Running:    true,
	}
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if (arg == "-machine" || arg == "-M") && i+1 < len(args) {
			vm.Machine = args[i+1]
		}
		if arg == "-name" && i+1 < len(args) {
			name := args[i+1]
			if k, _, ok := strings.Cut(name, ","); ok {
				name = k
			}
			vm.Name = name
		}
		if strings.Contains(arg, "OVMF") || strings.Contains(arg, "edk2") {
			vm.BIOS = "ovmf"
		}
		if strings.HasPrefix(arg, "vfio-pci,") || strings.HasPrefix(arg, "driver=vfio-pci,") {
			rest := arg
			if strings.HasPrefix(rest, "driver=vfio-pci,") {
				rest = rest[len("driver=vfio-pci,"):]
			} else {
				rest = rest[len("vfio-pci,"):]
			}
			for _, tok := range strings.Split(rest, ",") {
				k, v, ok := strings.Cut(tok, "=")
				if ok && k == "host" {
					if bdf, err := devices.ParseBDF(v); err == nil {
						vm.HostPCIs = append(vm.HostPCIs, Attachment{
							Slot: "vfio-pci-" + strconv.Itoa(len(vm.HostPCIs)),
							VF:   bdf,
							PCIe: true,
						})
					}
				}
			}
		}
		if arg == "-cdrom" && i+1 < len(args) && IsGuestToolsISO(args[i+1]) {
			vm.ISOAttached = true
			vm.ISOPath = args[i+1]
		}
		if arg == "-drive" && i+1 < len(args) && strings.Contains(args[i+1], "media=cdrom") {
			for _, tok := range strings.Split(args[i+1], ",") {
				k, v, ok := strings.Cut(tok, "=")
				if ok && k == "file" && IsGuestToolsISO(v) {
					vm.ISOAttached = true
					vm.ISOPath = v
				}
			}
		}
		if strings.Contains(arg, "X-PciMmio64Mb") {
			vm.HasOVMFMMIO64 = true
		}
	}
	return vm
}
