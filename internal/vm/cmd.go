package vm

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"path/filepath"
	"strconv"
	"strings"
	"text/tabwriter"

	"github.com/noon-at-cgn/geforce-sriov/internal/activate"
	"github.com/noon-at-cgn/geforce-sriov/internal/config"
	"github.com/noon-at-cgn/geforce-sriov/internal/devices"
	"github.com/noon-at-cgn/geforce-sriov/internal/driver"
	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
)

// Exit codes matching the geforce-sriov CLI contract.
const (
	ExitOK      = 0
	ExitFail    = 1
	ExitUsage   = 2
	ExitRefused = 3
)

// RunCommand dispatches `geforce-sriov vm <subcommand> [args...]`.
// Subcommands: list, check, attach, detach, iso, types, prepare-libvirt.
func RunCommand(ctx context.Context, h sys.Host, cfg config.Config, args []string, stdout, stderr io.Writer) int {
	return RunCommandWithStdin(ctx, h, cfg, args, nil, stdout, stderr)
}

// RunCommandWithStdin dispatches `geforce-sriov vm <subcommand> [args...]` with an optional stdin stream
// (used by `vm prepare-libvirt` when invoked by a libvirt QEMU hook).
func RunCommandWithStdin(ctx context.Context, h sys.Host, cfg config.Config, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	// Allow --hypervisor before the subcommand as well as after it.
	var globalHV string
	args, globalHV = extractLeadingHypervisor(args)

	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		printVMUsage(stdout)
		return ExitOK
	}

	sub := args[0]
	rest := args[1:]

	switch sub {
	case "list":
		return cmdList(ctx, h, cfg, globalHV, rest, stdout, stderr)
	case "check":
		return cmdCheck(ctx, h, cfg, globalHV, rest, stdout, stderr)
	case "attach":
		return cmdAttach(ctx, h, cfg, globalHV, rest, stdout, stderr)
	case "detach":
		return cmdDetach(ctx, h, cfg, globalHV, rest, stdout, stderr)
	case "iso":
		return cmdISO(ctx, h, cfg, globalHV, rest, stdout, stderr)
	case "types":
		return cmdTypes(ctx, h, cfg, rest, stdout, stderr)
	case "prepare-libvirt":
		return cmdPrepareLibvirt(ctx, h, cfg, rest, stdin, stdout, stderr)
	default:
		fmt.Fprintf(stderr, "geforce-sriov: unknown vm subcommand %q\n", sub)
		printVMUsage(stderr)
		return ExitUsage
	}
}

func printVMUsage(w io.Writer) {
	fmt.Fprint(w, `Usage: geforce-sriov vm <subcommand> [options]

Subcommands:
  list [--all]                         Show VMs with vGPU VFs, free VFs, and other VMs on this host
  check <VM>                           Verify VM config, VF type, q35/OVMF, and host readiness
  attach [<VM>] [options]              Attach a vGPU VF to a VM (or --print snippet)
  detach <VM> [--vf ADDR | --all]      Detach vGPU VF(s) from a VM
  iso [<VM>] [options]                 Attach, eject, or build the combined guest-tools ISO
  types [--gpu ADDR]                   List offered vGPU types per GPU
  prepare-libvirt <DOMAIN>             Hook helper: apply persisted <geforce-sriov:vgpu> types before QEMU start

Common options:
  --hypervisor proxmox|libvirt|qemu    Override hypervisor auto-detection
`)
}

// --- vm list [--all] ---

func cmdList(ctx context.Context, h sys.Host, cfg config.Config, defaultHV string, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("vm list", flag.ContinueOnError)
	fs.SetOutput(stderr)
	hv := fs.String("hypervisor", defaultHV, "hypervisor backend (proxmox, libvirt, qemu)")
	showAll := fs.Bool("all", false, "show all VMs on this host without capping at 20 rows")
	if err := fs.Parse(reorderFlags(args, map[string]bool{"--hypervisor": true})); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return ExitOK
		}
		return ExitUsage
	}

	backend, err := DetectBackend(h, *hv)
	if err != nil {
		fmt.Fprintf(stderr, "geforce-sriov: %v\n", err)
		return ExitUsage
	}

	cards := DiscoverCards(h, cfg)
	vms, err := backend.ListVMs(ctx)
	if err != nil {
		fmt.Fprintf(stderr, "geforce-sriov: list VMs: %v\n", err)
		return ExitFail
	}

	totalVFs := 0
	for _, c := range cards {
		totalVFs += len(c.VFs)
	}
	if len(cards) == 0 || totalVFs == 0 {
		fmt.Fprintln(stdout, "No selected GPU has VFs yet. Run: sudo geforce-sriov activate")
		printOtherVMs(stdout, vms, nil, *showAll)
		return ExitOK
	}

	vfToCard := make(map[devices.BDF]devices.BDF)
	for _, c := range cards {
		for _, vf := range c.VFs {
			vfToCard[vf] = c.PF
		}
	}
	pciMappings := ReadProxmoxPCIMappings(h)
	localNode := localHostShortName(h)

	usedVFs := make(map[devices.BDF]bool)
	attachedVMs := make(map[string]bool)
	tw := tabwriter.NewWriter(stdout, 0, 0, 2, ' ', 0)
	rows := 0
	for _, vm := range vms {
		if vm.IsTemplate {
			continue
		}
		for _, a := range vm.HostPCIs {
			pf, ours := vfToCard[a.VF]
			resolvedVF := a.VF
			if !ours {
				if !a.ViaMapping {
					continue
				}
				if mappedVF, matchedPF, ok := resolveMappedVGPU(a, vfToCard, pciMappings, localNode); ok {
					resolvedVF = mappedVF
					pf = matchedPF
					ours = matchedPF != (devices.BDF{})
				} else {
					continue
				}
			}
			if rows == 0 {
				fmt.Fprintln(tw, "HYPERVISOR\tVM\tSTATE\tGPU\tVF\tATTACHMENT\tSTATUS")
			}
			if resolvedVF != (devices.BDF{}) {
				usedVFs[resolvedVF] = true
			}
			attachedVMs[string(vm.Hypervisor)+":"+vm.ID] = true
			vmLabel := vm.ID
			if vm.Name != "" && vm.Name != vm.ID {
				vmLabel = vm.ID + " (" + vm.Name + ")"
			}
			state := vmStateLabel(vm)
			pfStr := pf.String()
			if !ours {
				pfStr = "-"
			}
			vfStr := resolvedVF.String()
			if a.ViaMapping && resolvedVF == (devices.BDF{}) {
				vfStr = "(mapping:" + a.MappingName + ")"
			}
			status := quickAttachmentStatus(vm, a)
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
				vm.Hypervisor, vmLabel, state, pfStr, vfStr, formatAttachmentSummary(a), status)
			rows++
		}
	}
	if rows > 0 {
		_ = tw.Flush()
	} else {
		if backend.Kind() == HypervisorGenericKVM {
			fmt.Fprintln(stdout, "No running unmanaged QEMU VMs found with our VFs. Run 'geforce-sriov vm attach --print' for QEMU flags.")
		} else {
			fmt.Fprintln(stdout, "No VM uses a vGPU VF yet. Next: sudo geforce-sriov vm attach <VM>")
		}
	}

	for _, c := range cards {
		var free []string
		for _, vf := range c.VFs {
			if !usedVFs[vf] {
				free = append(free, vf.String())
			}
		}
		if len(free) == 0 {
			fmt.Fprintf(stdout, "%s free VFs: none\n", c.PF)
		} else {
			fmt.Fprintf(stdout, "%s free VFs: %s\n", c.PF, strings.Join(free, " "))
		}
	}

	printOtherVMs(stdout, vms, attachedVMs, *showAll)
	return ExitOK
}

const otherVMsDefaultLimit = 20

func printOtherVMs(stdout io.Writer, vms []VMInfo, attachedVMs map[string]bool, showAll bool) {
	var others []VMInfo
	for _, v := range vms {
		if v.IsTemplate {
			continue
		}
		if attachedVMs != nil && attachedVMs[string(v.Hypervisor)+":"+v.ID] {
			continue
		}
		others = append(others, v)
	}
	if len(others) == 0 {
		return
	}

	fmt.Fprintln(stdout)
	fmt.Fprintln(stdout, "Other VMs on this host (ready for 'sudo geforce-sriov vm attach <VM>'):")
	limit := len(others)
	if !showAll && limit > otherVMsDefaultLimit {
		limit = otherVMsDefaultLimit
	}
	tw := tabwriter.NewWriter(stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "  VM\tSTATE")
	for i := 0; i < limit; i++ {
		v := others[i]
		label := v.ID
		if v.Name != "" && v.Name != v.ID {
			label = v.ID + " (" + v.Name + ")"
		}
		fmt.Fprintf(tw, "  %s\t%s\n", label, vmStateLabel(v))
	}
	_ = tw.Flush()
	if !showAll && len(others) > otherVMsDefaultLimit {
		fmt.Fprintf(stdout, "  ... and %d more; run 'geforce-sriov vm list --all' to show all\n", len(others)-otherVMsDefaultLimit)
	}
}

// --- vm check <VM> ---

func cmdCheck(ctx context.Context, h sys.Host, cfg config.Config, defaultHV string, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("vm check", flag.ContinueOnError)
	fs.SetOutput(stderr)
	hv := fs.String("hypervisor", defaultHV, "hypervisor backend (proxmox, libvirt, qemu)")
	if err := fs.Parse(reorderFlags(args, map[string]bool{"--hypervisor": true})); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return ExitOK
		}
		return ExitUsage
	}
	if fs.NArg() < 1 {
		fmt.Fprintln(stderr, "geforce-sriov: vm check requires a VM ID or name (usage: geforce-sriov vm check <VM>)")
		return ExitUsage
	}
	vmRef := fs.Arg(0)

	backend, err := DetectBackend(h, *hv)
	if err != nil {
		fmt.Fprintf(stderr, "geforce-sriov: %v\n", err)
		return ExitUsage
	}

	detail, err := backend.GetVM(ctx, vmRef)
	if err != nil {
		fmt.Fprintf(stderr, "geforce-sriov: %v\n", err)
		return exitCodeForVMError(err)
	}

	allVMs, _ := backend.ListVMs(ctx)
	cards := DiscoverCards(h, cfg)
	vfToCard := make(map[devices.BDF]CardVFs)
	vfToPF := make(map[devices.BDF]devices.BDF)
	for _, c := range cards {
		for _, vf := range c.VFs {
			vfToCard[vf] = c
			vfToPF[vf] = c.PF
		}
	}
	pciMappings := ReadProxmoxPCIMappings(h)

	var errs, warns []string

	if !IsQ35Machine(detail.Machine) {
		m := detail.Machine
		if m == "" {
			m = "default/i440fx"
		}
		warns = append(warns, fmt.Sprintf("machine type is %q (not q35); PCIe vGPU works best with q35 + OVMF", m))
	}
	if !IsOVMFBIOS(detail.BIOS) {
		warns = append(warns, "firmware is not OVMF/UEFI; OVMF is recommended (required for Windows guests)")
	}
	if detail.IsWindows && !detail.EffectiveLocaltime() {
		warns = append(warns, "Windows VM does not have localtime enabled; enable localtime to avoid guest clock windback")
	}
	if detail.IsWindows && detail.VideoModel == "qxl" {
		warns = append(warns, "Windows VM uses 'qxl' video model (known WDDM/Looking Glass/RDP conflict); prefer 'none', 'std', or 'virtio'")
	}
	if detail.IsWindows && backend.Kind() == HypervisorLibvirt && !detail.HasHyperV {
		warns = append(warns, "Windows libvirt domain lacks <hyperv> enlightenments; add <features><hyperv>...</hyperv></features> for stability and performance")
	}

	// Host daemon readiness (informational warning if daemons are inactive).
	if !activate.IsVGPUMgrActive(ctx, h) {
		if _, err := h.Stat(h.SysfsPath("bus", "pci", "devices")); err == nil && len(cards) > 0 {
			if sys.HasSystemd(h) {
				warns = append(warns, "host nvidia-vgpu-mgr.service is not active (run 'sudo geforce-sriov activate')")
			} else {
				warns = append(warns, "host nvidia-vgpu-mgr daemon is not running (run 'sudo geforce-sriov activate')")
			}
		}
	}

	defaultVGPUParams, hasDefaultVGPUParams := ReadDefaultVGPUParams(h)
	localNode := localHostShortName(h)
	ourCount := 0
	hasLargeVFBAR1 := false
	seenSlotByVF := make(map[devices.BDF]string)
	checkedPool := make(map[string]bool)
	for _, a := range detail.HostPCIs {
		card, ours := vfToCard[a.VF]
		var poolVFs []devices.BDF
		if a.ViaMapping {
			poolVFs = mappingPoolOwnedVFs(a, vfToCard, pciMappings, localNode)
		}
		if !ours {
			if !a.ViaMapping {
				continue
			}
			if mappedVF, _, ok := resolveMappedVGPU(a, vfToPF, pciMappings, localNode); ok {
				if mappedVF != (devices.BDF{}) {
					a.VF = mappedVF
					card, ours = vfToCard[mappedVF]
				} else if len(poolVFs) > 0 {
					card, ours = vfToCard[poolVFs[0]]
				}
			} else {
				continue
			}
		}
		isPool := a.ViaMapping && len(poolVFs) > 1
		attLabel := a.VF.String()
		if a.VF == (devices.BDF{}) && a.ViaMapping {
			attLabel = "mapping=" + a.MappingName
		}
		if a.VF != (devices.BDF{}) {
			if prevSlot, dup := seenSlotByVF[a.VF]; dup {
				warns = append(warns, fmt.Sprintf("duplicate attachment: VF %s appears on both %s and %s in VM '%s'", a.VF, prevSlot, a.Slot, detail.ID))
			} else {
				seenSlotByVF[a.VF] = a.Slot
			}
		}
		ourCount++
		if a.VF != (devices.BDF{}) && ours {
			if VFNeedsOVMFMMIO64(h, cfg, card.PF, a.VF) {
				hasLargeVFBAR1 = true
			}
		} else if isPool {
			for _, pvf := range poolVFs {
				if VFNeedsOVMFMMIO64(h, cfg, vfToCard[pvf].PF, pvf) {
					hasLargeVFBAR1 = true
					break
				}
			}
		}

		if detail.Hypervisor == HypervisorProxmox && !a.ViaArgs && a.MdevType == 0 {
			if a.VF != (devices.BDF{}) {
				errs = append(errs, fmt.Sprintf("%s (%s): missing mdev=nvidia-<type> on Proxmox hostpci line; run 'sudo geforce-sriov vm attach %s --vf %s'", a.Slot, attLabel, detail.ID, a.VF))
			} else {
				errs = append(errs, fmt.Sprintf("%s (%s): missing mdev=nvidia-<type> on Proxmox hostpci line; run 'sudo geforce-sriov vm attach %s'", a.Slot, attLabel, detail.ID))
			}
		}
		if detail.Hypervisor == HypervisorProxmox && !a.ViaArgs && !a.PCIe {
			warns = append(warns, fmt.Sprintf("%s (%s): pcie=1 is not set", a.Slot, attLabel))
		}
		if detail.Hypervisor == HypervisorLibvirt && a.IsManaged() {
			errs = append(errs, fmt.Sprintf("%s (%s): libvirt hostdev has managed='yes' (must be managed='no'); run 'sudo geforce-sriov vm attach %s --vf %s'", a.Slot, attLabel, detail.ID, a.VF))
		}

		// Check cross-VM VF sharing (and pool capacity for multi-VF Proxmox mappings).
		heldByOtherRunning := false
		runningHeldVFs := make(map[devices.BDF]bool)
		if a.VF != (devices.BDF{}) {
			for _, other := range allVMs {
				if other.ID == detail.ID && other.Hypervisor == detail.Hypervisor {
					continue
				}
				for _, oa := range other.HostPCIs {
					if oa.VF != a.VF {
						continue
					}
					if other.Running {
						heldByOtherRunning = true
						errs = append(errs, fmt.Sprintf("VF %s is currently held by running VM '%s'", a.VF, other.ID))
					} else {
						warns = append(warns, fmt.Sprintf("VF %s is also referenced by stopped VM '%s' (do not run both simultaneously)", a.VF, other.ID))
					}
				}
			}
		}
		if isPool {
			poolSet := make(map[devices.BDF]bool, len(poolVFs))
			for _, pvf := range poolVFs {
				poolSet[pvf] = true
			}
			runningInPool := 0
			totalInPool := 0
			for _, other := range allVMs {
				isSelf := other.ID == detail.ID && other.Hypervisor == detail.Hypervisor
				for _, oa := range other.HostPCIs {
					inPool := (oa.VF != (devices.BDF{}) && poolSet[oa.VF]) ||
						(oa.ViaMapping && oa.MappingName == a.MappingName)
					if !inPool {
						continue
					}
					totalInPool++
					if !isSelf && other.Running {
						runningInPool++
						if oa.VF != (devices.BDF{}) && poolSet[oa.VF] {
							runningHeldVFs[oa.VF] = true
						}
					}
				}
			}
			if !checkedPool[a.MappingName] {
				checkedPool[a.MappingName] = true
				if !detail.Running && runningInPool >= len(poolVFs) {
					errs = append(errs, fmt.Sprintf("PCI mapping '%s' has %d VFs and all %d are currently held by running VMs", a.MappingName, len(poolVFs), runningInPool))
				} else if totalInPool > len(poolVFs) {
					warns = append(warns, fmt.Sprintf("PCI mapping '%s' has %d VFs but %d VM attachments reference it (at most %d can run simultaneously)", a.MappingName, len(poolVFs), totalInPool, len(poolVFs)))
				}
			}
		}

		// Inspect sysfs VF state when present.
		inspectVF := a.VF
		inspectCard := card
		inspectHeldByOther := heldByOtherRunning
		if inspectVF == (devices.BDF{}) && isPool {
			for _, pvf := range poolVFs {
				if !runningHeldVFs[pvf] {
					inspectVF = pvf
					inspectCard = vfToCard[pvf]
					break
				}
			}
			if inspectVF == (devices.BDF{}) {
				inspectVF = poolVFs[0]
				inspectCard = vfToCard[inspectVF]
				inspectHeldByOther = true
			}
		}
		if ours && inspectVF != (devices.BDF{}) {
			drv := ReadVFDriver(h, inspectVF)
			switch {
			case drv == "":
				errs = append(errs, fmt.Sprintf("VF %s has no kernel driver bound (expected nvidia; run 'sudo geforce-sriov activate')", inspectVF))
			case drv == "vfio-pci" && !detail.Running && !inspectHeldByOther:
				warns = append(warns, fmt.Sprintf("VF %s is bound to vfio-pci while VM '%s' is stopped (orphaned vfio-pci binding)", inspectVF, detail.ID))
			case drv != "nvidia" && drv != "vfio-pci":
				errs = append(errs, fmt.Sprintf("VF %s is bound to %q instead of nvidia/vfio-pci", inspectVF, drv))
			}
			if pwr := ReadVFPowerControl(h, inspectVF); pwr != "" && pwr != "on" {
				warns = append(warns, fmt.Sprintf("VF %s power/control is %q (expected 'on')", inspectVF, pwr))
			}
			curType := ReadVFCurrentType(h, inspectVF)
			wantType := a.PersistedType
			if wantType == 0 {
				wantType = a.MdevType
			}
			if wantType == 0 {
				wantType = PlannedTypeForVF(h, cfg, inspectCard, inspectVF)
			}
			if detail.Hypervisor == HypervisorLibvirt && !a.ViaMdev {
				if curType == 0 {
					if wantType > 0 {
						errs = append(errs, fmt.Sprintf(
							"VF %s current_vgpu_type is 0 in sysfs (expected %d before starting libvirt domain); fix with 'sudo geforce-sriov retype %s' or 'sudo geforce-sriov vm attach %s --vf %s --type %d'",
							inspectVF, wantType, inspectVF, detail.ID, inspectVF, wantType,
						))
					} else {
						errs = append(errs, fmt.Sprintf(
							"VF %s current_vgpu_type is 0 in sysfs; fix with 'sudo geforce-sriov retype %s' or 'sudo geforce-sriov vm attach %s --vf %s --type <TYPE_ID>'",
							inspectVF, inspectVF, detail.ID, inspectVF,
						))
					}
				} else if a.PersistedType > 0 && curType != a.PersistedType {
					warns = append(warns, fmt.Sprintf(
						"VF %s current_vgpu_type is %d in sysfs, differs from persisted domain metadata type %d (run 'sudo geforce-sriov retype %s' or let the libvirt prepare hook retype on start)",
						inspectVF, curType, a.PersistedType, inspectVF,
					))
				}
			}

			// Check configured vgpu_params (override_bar1_size=1 / frame_rate_limiter=0 /
			// enable_p2p_on_fractional_profile=1) against per-VF nvidia/vgpu_params and
			// module default_vgpu_params when present in sysfs.
			checkType := curType
			if checkType <= 0 {
				checkType = wantType
			}
			isMIG := driver.IsPFMIGEnabled(ctx, h, inspectCard.PF) || isVFTypeMIG(h, inspectCard.PF, inspectVF, checkType)
			if cfgParams := cfg.VFParamsForCardWithMIG(inspectCard.PF, isMIG); len(cfgParams) > 0 {
				var requiredKeys []string
				for _, p := range cfgParams {
					if p.Key == "override_bar1_size" || p.Key == "frame_rate_limiter" || p.Key == "enable_p2p_on_fractional_profile" {
						requiredKeys = append(requiredKeys, p.Key+"="+p.Value)
					}
				}
				if len(requiredKeys) > 0 {
					vfParamsPath := h.SysfsPath("bus", "pci", "devices", inspectVF.String(), "nvidia", "vgpu_params")
					_, hasVFParamsFile := h.Stat(vfParamsPath)
					liveVFParams := ReadVFParams(h, inspectVF)
					if curType > 0 && hasVFParamsFile == nil {
						for _, req := range requiredKeys {
							if !strings.Contains(liveVFParams, req) && !defaultParamsCoverPF(defaultVGPUParams, inspectCard.PF, req) {
								warns = append(warns, fmt.Sprintf("VF %s nvidia/vgpu_params is missing configured %s (run 'sudo geforce-sriov retype %s')", inspectVF, req, inspectVF))
							}
						}
					} else if curType == 0 && hasDefaultVGPUParams {
						for _, req := range requiredKeys {
							if !defaultParamsCoverPF(defaultVGPUParams, inspectCard.PF, req) {
								warns = append(warns, fmt.Sprintf("VF %s: nvidia_vgpu_vfio default_vgpu_params is missing configured %s (run 'sudo geforce-sriov activate')", inspectVF, req))
							}
						}
					}
				}
			}
		}
	}

	if (hasLargeVFBAR1 || ourCount >= 2) && !detail.HasOVMFMMIO64 {
		warns = append(warns, FormatOVMFMMIO64Warning(detail.Hypervisor, &detail.VMInfo, mmio64Reason(hasLargeVFBAR1, ourCount >= 2)))
	}

	if ourCount == 0 {
		fmt.Fprintf(stdout, "VM %s (%s): no vGPU VF attached yet. Next: sudo geforce-sriov vm attach %s\n", detail.ID, vmStateLabel(detail.VMInfo), detail.ID)
	}
	var infoParts []string
	if detail.VideoModel != "" {
		infoParts = append(infoParts, "video="+detail.VideoModel)
	}
	if detail.HasQGA {
		infoParts = append(infoParts, "qga=yes")
	} else {
		infoParts = append(infoParts, "qga=no")
	}
	if detail.Shmem != "" {
		infoParts = append(infoParts, "shmem="+detail.Shmem)
	}
	if detail.HasHyperV {
		infoParts = append(infoParts, "hyperv=yes")
	}
	if detail.KVMHidden {
		infoParts = append(infoParts, "kvm_hidden=yes")
	}
	if len(infoParts) > 0 {
		fmt.Fprintf(stdout, "INFO  VM %s: %s\n", detail.ID, strings.Join(infoParts, " "))
	}
	for _, w := range warns {
		fmt.Fprintf(stdout, "WARN  %s\n", w)
	}
	for _, e := range errs {
		fmt.Fprintf(stdout, "ERROR %s\n", e)
	}
	if len(errs) > 0 {
		return ExitFail
	}
	if ourCount > 0 {
		fmt.Fprintf(stdout, "OK    VM %s (%s): %d vGPU VF(s) checked, no blocking errors.\n", detail.ID, vmStateLabel(detail.VMInfo), ourCount)
	}
	return ExitOK
}

// --- vm attach [<VM>] ---

func cmdAttach(ctx context.Context, h sys.Host, cfg config.Config, defaultHV string, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("vm attach", flag.ContinueOnError)
	fs.SetOutput(stderr)
	hv := fs.String("hypervisor", defaultHV, "hypervisor backend (proxmox, libvirt, qemu)")
	vfStr := fs.String("vf", "", "specific VF PCI address (e.g. 0000:01:00.4)")
	typeID := fs.Int("type", 0, "vGPU type ID (e.g. 1519)")
	gpuStr := fs.String("gpu", "", "GPU PF PCI address")
	printOnly := fs.Bool("print", false, "print hypervisor attach snippet without modifying any VM")
	setLocaltime := fs.Bool("localtime", false, "set localtime on Windows VMs (Proxmox/libvirt)")
	isoPath := fs.String("iso", "", "optional guest-tools ISO path/volid to attach alongside the VF")
	noGuestTools := fs.Bool("no-guest-tools", false, "do not attach the guest-tools ISO automatically")
	noISO := fs.Bool("no-iso", false, "alias for --no-guest-tools")

	valFlags := map[string]bool{
		"--hypervisor": true, "--vf": true, "--type": true,
		"--gpu": true, "--iso": true,
	}
	if err := fs.Parse(reorderFlags(args, valFlags)); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return ExitOK
		}
		return ExitUsage
	}
	if *typeID < 0 {
		fmt.Fprintf(stderr, "geforce-sriov: invalid --type %d (--type must be a positive integer)\n", *typeID)
		return ExitUsage
	}

	backend, err := DetectBackend(h, *hv)
	if err != nil {
		fmt.Fprintf(stderr, "geforce-sriov: %v\n", err)
		return ExitUsage
	}

	cards := DiscoverCards(h, cfg)
	var vmRef string
	if fs.NArg() > 0 {
		vmRef = fs.Arg(0)
	}

	if !*printOnly && vmRef == "" {
		if backend.Kind() == HypervisorGenericKVM {
			*printOnly = true
		} else {
			fmt.Fprintln(stderr, "geforce-sriov: vm attach requires a VM ID/name (or pass --print)")
			return ExitUsage
		}
	}

	// Resolve target VM (if named and not pure snippet mode without VM).
	var detail *VMDetail
	if vmRef != "" {
		d, err := backend.GetVM(ctx, vmRef)
		if err != nil {
			if !*printOnly {
				fmt.Fprintf(stderr, "geforce-sriov: %v\n", err)
				return exitCodeForVMError(err)
			}
		} else {
			detail = d
		}
	}

	allVMs, _ := backend.ListVMs(ctx)

	// Resolve card and VF.
	card, vf, err := resolveCardAndVF(h, cards, allVMs, *gpuStr, *vfStr, *printOnly)
	if err != nil {
		fmt.Fprintf(stderr, "geforce-sriov: %v\n", err)
		return ExitRefused
	}

	vfToPF := make(map[devices.BDF]devices.BDF)
	for _, c := range cards {
		for _, v := range c.VFs {
			vfToPF[v] = c.PF
		}
	}

	vgpuType := *typeID
	if vgpuType == 0 {
		vgpuType = PlannedTypeForVF(h, cfg, card, vf)
	}

	if *printOnly {
		var info *VMInfo
		if detail != nil {
			info = &detail.VMInfo
		}
		snippet := backend.PrintAttachSnippet(info, vf, vgpuType, *isoPath)
		if !strings.Contains(snippet, "X-PciMmio64Mb") && (info == nil || !info.HasOVMFMMIO64) &&
			(VFNeedsOVMFMMIO64(h, cfg, card.PF, vf) || vmHasMultipleVFsAfterOwned(info, vf, vfToPF)) {
			if snippet != "" && !strings.HasSuffix(snippet, "\n") {
				snippet += "\n"
			}
			snippet += FormatOVMFMMIO64Snippet(backend.Kind(), info)
		}
		fmt.Fprint(stdout, snippet)
		return ExitOK
	}

	// Policy checks: hard-refuse running VM conflict; warn + proceed for homelab flexibility.
	policyRes, err := CheckVFAttachPolicy(detail, allVMs, card, vf)
	if err != nil {
		fmt.Fprintf(stderr, "geforce-sriov: refused: %v\n", err)
		return ExitRefused
	}
	for _, w := range policyRes.Warnings {
		fmt.Fprintln(stderr, w)
	}

	attachISO := *isoPath
	if attachISO == "" && !*noGuestTools && !*noISO && cfg.GuestTools && (backend.Kind() == HypervisorProxmox || backend.Kind() == HypervisorLibvirt) {
		if loc, err := LocateGuestISO(ctx, h, cfg, ""); err == nil {
			if _, statErr := h.Stat(loc.Path); statErr == nil {
				attachISO = loc.VMRef()
			} else if prebuilt := FindPrebuiltGuestISO(h); prebuilt != "" {
				if _, ierr := InstallPrebuiltGuestISO(h, prebuilt, loc); ierr == nil {
					attachISO = loc.VMRef()
				} else if loc.Proxmox {
					fmt.Fprintf(stderr, "WARNING: could not stage guest-tools ISO into Proxmox storage %q (%v); skipping ISO auto-attach\n", loc.Storage, ierr)
				} else {
					attachISO = prebuilt
				}
			}
		}
	}

	res, err := backend.AttachVF(ctx, detail.ID, AttachOpts{
		VF:           vf,
		VGPU:         vgpuType,
		SetLocaltime: *setLocaltime,
		ISOPath:      attachISO,
	})
	if err != nil {
		if res != nil && res.Snippet != "" {
			fmt.Fprint(stdout, res.Snippet)
		}
		fmt.Fprintf(stderr, "geforce-sriov: %v\n", err)
		if errors.Is(err, ErrUnsupportedOp) {
			return ExitRefused
		}
		return ExitFail
	}

	for _, w := range res.Warnings {
		fmt.Fprintln(stderr, w)
	}
	if !detail.HasOVMFMMIO64 {
		largeBAR1 := VFNeedsOVMFMMIO64(h, cfg, card.PF, vf)
		if !largeBAR1 {
			for _, a := range detail.HostPCIs {
				if VFNeedsOVMFMMIO64(h, cfg, vfToPF[a.VF], a.VF) {
					largeBAR1 = true
					break
				}
			}
		}
		multiVF := vmHasMultipleVFsAfterOwned(&detail.VMInfo, vf, vfToPF)
		if largeBAR1 || multiVF {
			fmt.Fprintf(stderr, "hint: %s\n", FormatOVMFMMIO64Warning(detail.Hypervisor, &detail.VMInfo, mmio64Reason(largeBAR1, multiVF)))
		}
	}
	if !res.Changed {
		fmt.Fprintf(stdout, "VM %s already has VF %s (type %d) on %s; nothing changed.\n", detail.ID, res.VF, res.VGPU, res.Slot)
		return ExitOK
	}
	action := "attached"
	if res.Updated {
		action = "updated"
	}
	fmt.Fprintf(stdout, "VM %s: %s VF %s (vGPU type %d) on %s\n", detail.ID, action, res.VF, res.VGPU, res.Slot)
	if res.BackupPath != "" {
		fmt.Fprintf(stdout, "Backup saved: %s\n", res.BackupPath)
		if res.RestoreCmd != "" {
			fmt.Fprintf(stdout, "Restore with: %s\n", res.RestoreCmd)
		}
	}
	return ExitOK
}

// --- vm detach <VM> ---

func cmdDetach(ctx context.Context, h sys.Host, cfg config.Config, defaultHV string, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("vm detach", flag.ContinueOnError)
	fs.SetOutput(stderr)
	hv := fs.String("hypervisor", defaultHV, "hypervisor backend (proxmox, libvirt, qemu)")
	vfStr := fs.String("vf", "", "specific VF PCI address to detach")
	all := fs.Bool("all", false, "detach all vGPU VFs from this VM")
	gpuStr := fs.String("gpu", "", "restrict detach to VFs of this GPU PF")
	ejectISO := fs.Bool("eject-iso", false, "also eject guest-tools ISO if no vGPU VFs remain")

	valFlags := map[string]bool{"--hypervisor": true, "--vf": true, "--gpu": true}
	if err := fs.Parse(reorderFlags(args, valFlags)); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return ExitOK
		}
		return ExitUsage
	}
	if fs.NArg() < 1 {
		fmt.Fprintln(stderr, "geforce-sriov: vm detach requires a VM ID or name (usage: geforce-sriov vm detach <VM> [--vf ADDR | --all])")
		return ExitUsage
	}
	if *vfStr != "" && *all {
		fmt.Fprintln(stderr, "geforce-sriov: use either --vf or --all, not both")
		return ExitUsage
	}

	backend, err := DetectBackend(h, *hv)
	if err != nil {
		fmt.Fprintf(stderr, "geforce-sriov: %v\n", err)
		return ExitUsage
	}

	detail, err := backend.GetVM(ctx, fs.Arg(0))
	if err != nil {
		fmt.Fprintf(stderr, "geforce-sriov: %v\n", err)
		return exitCodeForVMError(err)
	}

	var opts DetachOpts
	opts.All = *all
	opts.EjectISO = *ejectISO

	if *vfStr != "" {
		bdf, err := devices.ParseBDF(*vfStr)
		if err != nil {
			fmt.Fprintf(stderr, "geforce-sriov: invalid --vf %q: %v\n", *vfStr, err)
			return ExitUsage
		}
		opts.VF = &bdf
	} else {
		cards := DiscoverCards(h, cfg)
		owned := make(map[devices.BDF]bool)
		var filterPF *devices.BDF
		if *gpuStr != "" {
			pf, err := devices.ParsePF(*gpuStr)
			if err != nil {
				fmt.Fprintf(stderr, "geforce-sriov: invalid --gpu %q: %v\n", *gpuStr, err)
				return ExitUsage
			}
			filterPF = &pf
			opts.ExplicitGPUFilter = true
		}
		for _, c := range cards {
			if filterPF != nil && c.PF != *filterPF {
				continue
			}
			for _, vf := range c.VFs {
				owned[vf] = true
			}
		}
		if len(owned) > 0 {
			opts.OwnedVFs = owned
		} else if filterPF != nil {
			opts.FilterPFs = []devices.BDF{*filterPF}
		} else if len(cfg.BDFs) > 0 {
			opts.FilterPFs = append([]devices.BDF(nil), cfg.BDFs...)
		} else {
			for _, c := range cards {
				if c.PF != (devices.BDF{}) {
					opts.FilterPFs = append(opts.FilterPFs, c.PF)
				}
			}
		}
		// When multiple VFs are attached and neither --vf nor --all is given, refuse
		// with a self-describing error listing each attached VF and slot.
		if !*all {
			var matched []Attachment
			for _, a := range detail.HostPCIs {
				if attachmentMatchesDetach(h, a, opts) {
					matched = append(matched, a)
				}
			}
			if len(matched) > 1 {
				var sb strings.Builder
				fmt.Fprintf(&sb, "geforce-sriov: VM '%s' has %d vGPU VFs attached; specify --vf <ADDR> or --all:\n", detail.ID, len(matched))
				for _, a := range matched {
					slot := a.Slot
					if slot == "" {
						slot = "hostdev"
					}
					label := a.VF.String()
					if a.VF == (devices.BDF{}) {
						switch {
						case a.ViaMapping && a.MappingName != "":
							label = "mapping=" + a.MappingName
						case a.ViaMdev && a.MdevUUID != "":
							label = "mdev=" + a.MdevUUID
						default:
							label = slot
						}
					}
					if a.MdevType > 0 {
						fmt.Fprintf(&sb, "  %s: %s (type %d)\n", slot, label, a.MdevType)
					} else {
						fmt.Fprintf(&sb, "  %s: %s\n", slot, label)
					}
				}
				fmt.Fprint(stderr, sb.String())
				return ExitRefused
			}
		}
	}

	res, err := backend.DetachVF(ctx, detail.ID, opts)
	if err != nil {
		fmt.Fprintf(stderr, "geforce-sriov: %v\n", err)
		return ExitRefused
	}
	for _, w := range res.Warnings {
		fmt.Fprintln(stderr, w)
	}
	if !res.Changed {
		fmt.Fprintf(stdout, "VM %s has no matching vGPU VF; nothing changed.\n", detail.ID)
		return ExitOK
	}

	// Best-effort reset of detached VFs to type 0 if idle and no other VM references them.
	allVMs, _ := backend.ListVMs(ctx)
	for _, rem := range res.Removed {
		label := rem.VF.String()
		if rem.VF == (devices.BDF{}) {
			switch {
			case rem.ViaMapping && rem.MappingName != "":
				label = "mapping=" + rem.MappingName
			case rem.ViaMdev && rem.MdevUUID != "":
				label = "mdev=" + rem.MdevUUID
			default:
				label = rem.Slot
			}
		}
		fmt.Fprintf(stdout, "VM %s: detached VF %s (%s)\n", detail.ID, label, rem.Slot)
		if rem.VF == (devices.BDF{}) {
			continue
		}
		active, _ := activate.IsVFActiveInVM(h, rem.VF)
		if !active && !vfReferencedByOtherVM(allVMs, detail.ID, detail.Hypervisor, rem.VF) && ReadVFCurrentType(h, rem.VF) > 0 {
			_ = WriteVFCurrentType(h, rem.VF, 0)
		}
	}
	if res.BackupPath != "" {
		fmt.Fprintf(stdout, "Backup saved: %s\n", res.BackupPath)
		if res.RestoreCmd != "" {
			fmt.Fprintf(stdout, "Restore with: %s\n", res.RestoreCmd)
		}
	}
	return ExitOK
}

// --- vm iso [<VM>] ---

func cmdISO(ctx context.Context, h sys.Host, cfg config.Config, defaultHV string, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("vm iso", flag.ContinueOnError)
	fs.SetOutput(stderr)
	hv := fs.String("hypervisor", defaultHV, "hypervisor backend (proxmox, libvirt, qemu)")
	eject := fs.Bool("eject", false, "eject the guest-tools ISO from the VM")
	isoFlag := fs.String("iso", "", "explicit ISO path or Proxmox storage volume ID")
	storage := fs.String("storage", "", "Proxmox ISO storage name (default from config or 'local')")
	build := fs.Bool("build", false, "build the combined guest-tools ISO before attaching")
	gtDir := fs.String("guest-tools-dir", "", "guest-tools source directory for --build (auto-detected if omitted)")
	linDrv := fs.String("linux-driver", "", "extracted Linux guest driver installer for --build")
	winDrv := fs.String("windows-driver", "", "extracted Windows guest driver installer for --build")
	printOnly := fs.Bool("print", false, "print hypervisor ISO attach snippet without modifying any VM")

	valFlags := map[string]bool{
		"--hypervisor": true, "--iso": true, "--storage": true,
		"--guest-tools-dir": true, "--linux-driver": true, "--windows-driver": true,
	}
	if err := fs.Parse(reorderFlags(args, valFlags)); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return ExitOK
		}
		return ExitUsage
	}

	backend, err := DetectBackend(h, *hv)
	if err != nil {
		fmt.Fprintf(stderr, "geforce-sriov: %v\n", err)
		return ExitUsage
	}

	isoRef := *isoFlag
	if *build {
		if strings.Contains(*isoFlag, ":iso/") {
			fmt.Fprintf(stderr, "geforce-sriov: --iso %q is a Proxmox storage volume ID; with --build pass --storage <NAME> instead (or pass a filesystem path to --iso)\n", *isoFlag)
			return ExitUsage
		}
		resolvedGTDir := *gtDir
		if resolvedGTDir == "" {
			resolvedGTDir = FindGuestToolsDir(h)
		}
		bopts := BuildISOOpts{
			GuestToolsDir: resolvedGTDir,
			OutputPath:    *isoFlag,
			Storage:       *storage,
		}
		if *linDrv != "" {
			bopts.LinuxDriver = &GuestDriverFile{Path: *linDrv}
		}
		if *winDrv != "" {
			bopts.WindowsDriver = &GuestDriverFile{Path: *winDrv}
		}
		built, err := BuildGuestISO(ctx, h, cfg, bopts)
		if err != nil {
			fmt.Fprintf(stderr, "geforce-sriov: build guest-tools ISO: %v\n", err)
			if errors.Is(err, ErrInvalidDriverFilename) {
				return ExitUsage
			}
			return ExitFail
		}
		fmt.Fprintf(stdout, "Built guest-tools ISO (%s): %s (sha256=%s)\n", built.Tool, built.Location.Path, built.SHA256)
		isoRef = built.Location.VMRef()
		if fs.NArg() == 0 && !*printOnly {
			return ExitOK
		}
	}

	if *printOnly {
		if isoRef == "" {
			if loc, err := LocateGuestISO(ctx, h, cfg, *storage); err == nil {
				isoRef = loc.VMRef()
			} else {
				isoRef = DefaultGuestISOPath
			}
		}
		var info *VMInfo
		if fs.NArg() > 0 {
			if d, err := backend.GetVM(ctx, fs.Arg(0)); err == nil {
				info = &d.VMInfo
			}
		}
		fmt.Fprint(stdout, backend.PrintISOSnippet(info, isoRef))
		return ExitOK
	}

	if fs.NArg() < 1 {
		fmt.Fprintln(stderr, "geforce-sriov: vm iso requires a VM ID/name (or pass --build / --print)")
		return ExitUsage
	}

	detail, err := backend.GetVM(ctx, fs.Arg(0))
	if err != nil {
		fmt.Fprintf(stderr, "geforce-sriov: %v\n", err)
		return exitCodeForVMError(err)
	}

	if *eject {
		res, err := backend.DetachISO(ctx, detail.ID)
		if err != nil {
			fmt.Fprintf(stderr, "geforce-sriov: %v\n", err)
			return ExitFail
		}
		for _, w := range res.Warnings {
			fmt.Fprintln(stderr, w)
		}
		if !res.Changed {
			fmt.Fprintf(stdout, "VM %s has no guest-tools ISO mounted; nothing changed.\n", detail.ID)
			return ExitOK
		}
		fmt.Fprintf(stdout, "VM %s: ejected guest-tools ISO from %s\n", detail.ID, res.Slot)
		if res.BackupPath != "" {
			fmt.Fprintf(stdout, "Backup saved: %s\n", res.BackupPath)
		}
		return ExitOK
	}

	if isoRef == "" {
		loc, err := LocateGuestISO(ctx, h, cfg, *storage)
		if err != nil {
			fmt.Fprintf(stderr, "geforce-sriov: %v\n", err)
			return ExitRefused
		}
		if _, err := h.Stat(loc.Path); err != nil {
			if prebuilt := FindPrebuiltGuestISO(h); prebuilt != "" {
				if _, ierr := InstallPrebuiltGuestISO(h, prebuilt, loc); ierr == nil {
					isoRef = loc.VMRef()
				} else if loc.Proxmox {
					fmt.Fprintf(stderr, "geforce-sriov: failed to install prebuilt guest-tools ISO into Proxmox storage %q (%s): %v\n", loc.Storage, loc.Path, ierr)
					return ExitFail
				} else {
					isoRef = prebuilt
				}
			} else {
				fmt.Fprintf(stderr, "geforce-sriov: guest-tools ISO not found at %s (build it with 'geforce-sriov vm iso --build' or pass --iso PATH)\n", loc.Path)
				return ExitRefused
			}
		} else {
			isoRef = loc.VMRef()
		}
	}

	res, err := backend.AttachISO(ctx, detail.ID, isoRef)
	if err != nil {
		if res != nil && res.Snippet != "" {
			fmt.Fprint(stdout, res.Snippet)
		}
		fmt.Fprintf(stderr, "geforce-sriov: %v\n", err)
		if errors.Is(err, ErrUnsupportedOp) {
			return ExitRefused
		}
		return ExitFail
	}
	for _, w := range res.Warnings {
		fmt.Fprintln(stderr, w)
	}
	if !res.Changed {
		fmt.Fprintf(stdout, "VM %s already has the guest-tools ISO mounted in %s; nothing changed.\n", detail.ID, res.Slot)
		return ExitOK
	}
	fmt.Fprintf(stdout, "VM %s: attached guest-tools ISO (%s) to %s\n", detail.ID, res.ISOPath, res.Slot)
	if res.BackupPath != "" {
		fmt.Fprintf(stdout, "Backup saved: %s\n", res.BackupPath)
		if res.RestoreCmd != "" {
			fmt.Fprintf(stdout, "Restore with: %s\n", res.RestoreCmd)
		}
	}
	return ExitOK
}

// --- vm types [--gpu ADDR] ---

func cmdTypes(_ context.Context, h sys.Host, cfg config.Config, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("vm types", flag.ContinueOnError)
	fs.SetOutput(stderr)
	gpuStr := fs.String("gpu", "", "show vGPU types for one GPU PF PCI address")
	if err := fs.Parse(reorderFlags(args, map[string]bool{"--gpu": true})); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return ExitOK
		}
		return ExitUsage
	}

	cards := DiscoverCards(h, cfg)
	if *gpuStr != "" {
		pf, err := devices.ParsePF(*gpuStr)
		if err != nil {
			fmt.Fprintf(stderr, "geforce-sriov: invalid --gpu %q: %v\n", *gpuStr, err)
			return ExitUsage
		}
		var filtered []CardVFs
		for _, c := range cards {
			if c.PF == pf {
				filtered = append(filtered, c)
			}
		}
		if len(filtered) == 0 {
			filtered = append(filtered, CardVFs{PF: pf, Device: readPCIDevice(h, pf), VFs: ReadPFVFs(h, pf)})
		}
		cards = filtered
	}

	if len(cards) == 0 {
		fmt.Fprintln(stdout, "No GPUs found. Run: sudo geforce-sriov setup")
		return ExitOK
	}

	for i, c := range cards {
		if i > 0 {
			fmt.Fprintln(stdout)
		}
		label := c.PF.String()
		if c.Device.Name != "" {
			label = fmt.Sprintf("%s (%s)", c.PF, c.Device.Name)
		}
		offers := ListOfferedTypes(h, cfg, c)
		if len(offers) == 0 {
			fmt.Fprintf(stdout, "GPU %s:\n", label)
			fmt.Fprintln(stdout, "  No vGPU types offered yet. Run: sudo geforce-sriov activate")
			continue
		}
		if offers[0].FromXML {
			fmt.Fprintf(stdout, "GPU %s (planned from vgpuConfig.xml; run 'sudo geforce-sriov activate' to apply):\n", label)
		} else {
			fmt.Fprintf(stdout, "GPU %s:\n", label)
		}
		tw := tabwriter.NewWriter(stdout, 0, 0, 2, ' ', 0)
		fmt.Fprintln(tw, "  ID\tNAME\tVRAM\tMAX/CARD\tAVAILABLE\tDEFAULT")
		for _, o := range offers {
			vram := "-"
			if o.VRAMMiB > 0 {
				if o.VRAMMiB%1024 == 0 {
					vram = fmt.Sprintf("%d GiB", o.VRAMMiB/1024)
				} else {
					vram = fmt.Sprintf("%d MiB", o.VRAMMiB)
				}
			}
			maxStr := "-"
			if o.MaxPerCard > 0 {
				maxStr = fmt.Sprintf("%d", o.MaxPerCard)
			}
			availStr := "-"
			if o.Available > 0 {
				availStr = fmt.Sprintf("%d", o.Available)
			}
			defStr := ""
			if o.IsDefault {
				defStr = "*"
			}
			fmt.Fprintf(tw, "  %d\t%s\t%s\t%s\t%s\t%s\n", o.ID, o.Name, vram, maxStr, availStr, defStr)
		}
		_ = tw.Flush()
	}
	return ExitOK
}

// --- helpers ---

func resolveCardAndVF(h sys.Host, cards []CardVFs, allVMs []VMInfo, gpuStr, vfStr string, printOnly bool) (CardVFs, devices.BDF, error) {
	var wantPF devices.BDF
	if gpuStr != "" {
		var err error
		wantPF, err = devices.ParsePF(gpuStr)
		if err != nil {
			return CardVFs{}, devices.BDF{}, fmt.Errorf("invalid --gpu %q: %w", gpuStr, err)
		}
	}

	if vfStr != "" {
		vf, err := devices.ParseBDF(vfStr)
		if err != nil {
			return CardVFs{}, devices.BDF{}, fmt.Errorf("invalid --vf %q: %w", vfStr, err)
		}

		// Unconditionally reject physical GPU PFs (configured, --gpu, or sysfs PF).
		if wantPF != (devices.BDF{}) && vf == wantPF {
			return CardVFs{}, devices.BDF{}, fmt.Errorf("%s is a physical GPU function (PF), not an SR-IOV VF; pass a VF address or omit --vf", vf)
		}
		for _, c := range cards {
			if c.PF == vf {
				return CardVFs{}, devices.BDF{}, fmt.Errorf("%s is a physical GPU function (PF), not an SR-IOV VF; pass a VF address or omit --vf", vf)
			}
		}

		// Unconditionally reject any materialized non-VF or non-display host PCI device
		// (unconfigured GPU PFs, companion HD Audio/USB, NVMe, NICs, HBAs, or non-display SR-IOV VFs).
		if h != nil {
			if isMaterializedNonVF(h, vf) {
				_, hasSRIOVTotal := h.Stat(h.SysfsPath("bus", "pci", "devices", vf.String(), "sriov_totalvfs"))
				if (isNVIDIAPCIDevice(h, vf) && !isNonDisplayPCIDevice(h, vf)) || hasSRIOVTotal == nil {
					return CardVFs{}, devices.BDF{}, fmt.Errorf("%s is a physical GPU function (PF), not an SR-IOV VF; pass a VF address or omit --vf", vf)
				}
				return CardVFs{}, devices.BDF{}, fmt.Errorf("%s is a host PCI device, not an SR-IOV VF", vf)
			}
			if isNonDisplayPCIDevice(h, vf) {
				return CardVFs{}, devices.BDF{}, fmt.Errorf("%s is a non-display PCI device, not an NVIDIA vGPU VF", vf)
			}
		}

		// Match active VFs on known/configured GPUs first.
		for _, c := range cards {
			for _, candidate := range c.VFs {
				if candidate == vf {
					if wantPF != (devices.BDF{}) && c.PF != wantPF {
						return CardVFs{}, devices.BDF{}, fmt.Errorf("VF %s belongs to GPU %s, not --gpu %s", vf, c.PF, wantPF)
					}
					return c, vf, nil
				}
			}
		}

		// Match active NVIDIA SR-IOV VFs via sysfs physfn symlink.
		if h != nil {
			if parentPF, ok := resolveVFParentPF(h, vf); ok {
				if !isNVIDIAPCIDevice(h, vf) && !isNVIDIAPCIDevice(h, parentPF) {
					return CardVFs{}, devices.BDF{}, fmt.Errorf("%s is an SR-IOV VF of non-NVIDIA device %s, not an NVIDIA vGPU VF", vf, parentPF)
				}
				if wantPF != (devices.BDF{}) && parentPF != wantPF {
					return CardVFs{}, devices.BDF{}, fmt.Errorf("VF %s belongs to GPU %s, not --gpu %s", vf, parentPF, wantPF)
				}
				for _, c := range cards {
					if c.PF == parentPF {
						return c, vf, nil
					}
				}
				return CardVFs{PF: parentPF, Device: readPCIDevice(h, parentPF), VFs: []devices.BDF{vf}}, vf, nil
			}
		}

		// When mutating a VM (!printOnly), refuse any --vf that is not an active NVIDIA SR-IOV VF.
		if !printOnly {
			return CardVFs{}, devices.BDF{}, fmt.Errorf("%s is not an active NVIDIA SR-IOV VF (run 'sudo geforce-sriov activate' or 'geforce-sriov status' to see active VFs)", vf)
		}

		// Offline/unactivated --print snippet mode: allow unmaterialized VF addresses,
		// while still enforcing --gpu ownership when --gpu is explicitly specified.
		if wantPF != (devices.BDF{}) {
			ariSameBus := vf.Domain == wantPF.Domain && vf.Bus == wantPF.Bus && vf.Slot != wantPF.Slot
			if !vfBelongsToPF(h, vf, wantPF) && !ariSameBus {
				return CardVFs{}, devices.BDF{}, fmt.Errorf("VF %s does not belong to --gpu %s", vf, wantPF)
			}
			for _, c := range cards {
				if c.PF == wantPF {
					return c, vf, nil
				}
			}
			return CardVFs{PF: wantPF, Device: readPCIDevice(h, wantPF), VFs: []devices.BDF{vf}}, vf, nil
		}
		for _, c := range cards {
			if c.PF != (devices.BDF{}) && vfBelongsToPF(h, vf, c.PF) {
				return c, vf, nil
			}
		}
		if len(cards) == 1 {
			return cards[0], vf, nil
		}
		return CardVFs{VFs: []devices.BDF{vf}}, vf, nil
	}

	usedByRunning := make(map[devices.BDF]bool)
	usedByAny := make(map[devices.BDF]bool)
	for _, vm := range allVMs {
		for _, a := range vm.HostPCIs {
			if a.VF == (devices.BDF{}) {
				continue
			}
			usedByAny[a.VF] = true
			if vm.Running {
				usedByRunning[a.VF] = true
			}
		}
	}

	var card CardVFs
	if gpuStr != "" {
		found := false
		for _, c := range cards {
			if c.PF == wantPF {
				card = c
				found = true
				break
			}
		}
		if !found {
			return CardVFs{}, devices.BDF{}, fmt.Errorf("GPU %s is not a selected GPU with VFs", wantPF)
		}
	} else {
		if len(cards) == 0 {
			return CardVFs{}, devices.BDF{}, fmt.Errorf("no selected GPU has active VFs (run 'sudo geforce-sriov activate' or specify --vf)")
		}
		if len(cards) > 1 {
			var sb strings.Builder
			sb.WriteString("multiple GPUs present; specify --gpu <ADDR> or --vf <VF>:")
			for _, c := range cards {
				freeCount := 0
				for _, vf := range c.VFs {
					if !usedByAny[vf] {
						freeCount++
					}
				}
				model := c.Device.Name
				if model == "" {
					model = "NVIDIA GPU"
				}
				fmt.Fprintf(&sb, "\n  --gpu %s  %s (%d/%d VFs free)", c.PF, model, freeCount, len(c.VFs))
			}
			return CardVFs{}, devices.BDF{}, errors.New(sb.String())
		}
		card = cards[0]
	}

	if len(card.VFs) == 0 {
		return CardVFs{}, devices.BDF{}, fmt.Errorf("GPU %s has no active VFs (run 'sudo geforce-sriov activate')", card.PF)
	}

	// Prefer a VF not referenced by any VM; fall back to a VF only referenced by stopped VMs.
	for _, vf := range card.VFs {
		if !usedByAny[vf] {
			return card, vf, nil
		}
	}
	for _, vf := range card.VFs {
		if !usedByRunning[vf] {
			return card, vf, nil
		}
	}
	return CardVFs{}, devices.BDF{}, fmt.Errorf("all %d VFs of GPU %s are currently held by running VMs", len(card.VFs), card.PF)
}

func vfReferencedByOtherVM(vms []VMInfo, selfID string, selfHV HypervisorKind, vf devices.BDF) bool {
	for _, vm := range vms {
		if vm.ID == selfID && vm.Hypervisor == selfHV {
			continue
		}
		for _, a := range vm.HostPCIs {
			if a.VF == vf {
				return true
			}
		}
	}
	return false
}

func exitCodeForVMError(err error) int {
	var notFound *ErrVMNotFound
	if errors.As(err, &notFound) {
		return ExitRefused
	}
	return ExitFail
}

func vmStateLabel(vm VMInfo) string {
	if vm.State != "" {
		return vm.State
	}
	if vm.Running {
		return "running"
	}
	if vm.Hypervisor == HypervisorLibvirt {
		return "shut off"
	}
	return "stopped"
}

func formatAttachmentSummary(a Attachment) string {
	switch {
	case a.ViaArgs:
		return "args vfio-pci"
	case a.ViaMapping:
		if a.MdevType > 0 {
			return fmt.Sprintf("mapping=%s,mdev=nvidia-%d", a.MappingName, a.MdevType)
		}
		return fmt.Sprintf("mapping=%s (no mdev=)", a.MappingName)
	case a.MdevType > 0:
		return fmt.Sprintf("%s mdev=nvidia-%d", a.Slot, a.MdevType)
	case a.IsManaged():
		return "hostdev managed=yes"
	case strings.HasPrefix(a.Slot, "hostpci"):
		return a.Slot + " (no mdev=)"
	case a.PersistedType > 0:
		return fmt.Sprintf("hostdev managed=no (type=%d)", a.PersistedType)
	default:
		return "hostdev managed=no"
	}
}

func quickAttachmentStatus(vm VMInfo, a Attachment) string {
	if vm.Hypervisor == HypervisorProxmox && !a.ViaArgs && a.MdevType == 0 {
		return "ERROR(no mdev=)"
	}
	if vm.Hypervisor == HypervisorLibvirt && a.IsManaged() {
		return "ERROR(managed=yes)"
	}
	if !IsQ35Machine(vm.Machine) && vm.Machine != "" {
		return "WARN(non-q35)"
	}
	return "ok"
}

// --- vm prepare-libvirt <DOMAIN> ---

func cmdPrepareLibvirt(ctx context.Context, h sys.Host, cfg config.Config, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("vm prepare-libvirt", flag.ContinueOnError)
	fs.SetOutput(stderr)
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return ExitOK
		}
		return ExitUsage
	}
	if fs.NArg() < 1 {
		fmt.Fprintln(stderr, "geforce-sriov: vm prepare-libvirt requires a domain name")
		return ExitUsage
	}
	domain := strings.TrimSpace(fs.Arg(0))

	var rawXML string
	if stdin != nil && !h.IsTTY(0) {
		if data, err := io.ReadAll(io.LimitReader(stdin, 4<<20)); err == nil && len(strings.TrimSpace(string(data))) > 0 {
			rawXML = string(data)
		}
	}
	if rawXML == "" {
		xmlPath := h.RootPath("etc", "libvirt", "qemu", domain+".xml")
		data, err := h.ReadFile(xmlPath)
		if err != nil {
			// Non-existent or transient non-vGPU domain: strict no-op (exit 0).
			return ExitOK
		}
		rawXML = string(data)
	}

	entries := ParseLibvirtMetadataVGPUs(rawXML)
	if len(entries) == 0 {
		// Strict no-op for non-vGPU domains.
		return ExitOK
	}

	// Pre-check every target VF before mutating any VF so multi-VF domains stay atomic.
	for _, entry := range entries {
		if active, reason := activate.IsVFActiveInVM(h, entry.VF); active {
			fmt.Fprintf(stderr, "geforce-sriov: prepare-libvirt %s: refusing to modify active VF %s: %s\n", domain, entry.VF, reason)
			return ExitRefused
		}
	}

	for _, entry := range entries {
		vf := entry.VF
		if err := WriteVFPowerOn(h, vf); err != nil {
			fmt.Fprintf(stderr, "geforce-sriov: prepare-libvirt %s: VF %s power/control=on failed: %v\n", domain, vf, err)
			return ExitFail
		}
		pf, hasPF := resolveVFParentPF(h, vf)
		pidPath := h.SysfsPath("bus", "pci", "devices", vf.String(), "nvidia", "placement_id")
		isMixed := hasPF && len(cfg.VFTypesFor(pf)) > 0
		cur := ReadVFCurrentType(h, vf)
		savedPID := ""
		if isMixed {
			// Only preserve an existing sysfs placement_id when the VF already holds
			// entry.Type; when switching from a different type, the previous type's
			// placement stride may be invalid for entry.Type.
			if cur == entry.Type {
				if p, err := sys.ReadTrimmed(h, pidPath); err == nil && p != "" && p != "65535" {
					savedPID = p
				}
			}
			if savedPID == "" {
				savedPID = solveMixedPlacementIDForVF(h, cfg, pf, vf, entry.Type)
			}
		}

		if cur != entry.Type {
			if cur != 0 {
				if err := WriteVFCurrentType(h, vf, 0); err != nil {
					fmt.Fprintf(stderr, "geforce-sriov: prepare-libvirt %s: VF %s reset type %d->0 failed: %v\n", domain, vf, cur, err)
					return ExitFail
				}
			}
			if err := WriteVFCurrentType(h, vf, entry.Type); err != nil {
				fmt.Fprintf(stderr, "geforce-sriov: prepare-libvirt %s: VF %s set type %d failed: %v\n", domain, vf, entry.Type, err)
				return ExitFail
			}
			if got := ReadVFCurrentType(h, vf); got != entry.Type {
				fmt.Fprintf(stderr, "geforce-sriov: prepare-libvirt %s: VF %s current_vgpu_type reads %d after writing %d\n", domain, vf, got, entry.Type)
				return ExitFail
			}
		}
		if savedPID != "" {
			if curPID, err := sys.ReadTrimmed(h, pidPath); err == nil && curPID != savedPID {
				pidInt, pErr := strconv.Atoi(savedPID)
				if pErr != nil {
					fmt.Fprintf(stderr, "geforce-sriov: prepare-libvirt %s: VF %s invalid placement_id %q: %v\n", domain, vf, savedPID, pErr)
					return ExitFail
				}
				canonical, fErr := driver.FormatPlacementID(pidInt)
				if fErr != nil {
					fmt.Fprintf(stderr, "geforce-sriov: prepare-libvirt %s: VF %s placement_id format error: %v\n", domain, vf, fErr)
					return ExitFail
				}
				if wErr := h.WriteFile(pidPath, []byte(canonical), 0o644); wErr != nil {
					fmt.Fprintf(stderr, "geforce-sriov: prepare-libvirt %s: VF %s write placement_id %s failed: %v\n", domain, vf, canonical, wErr)
					return ExitFail
				}
				if gotPID, rErr := sys.ReadTrimmed(h, pidPath); rErr == nil && gotPID != canonical {
					fmt.Fprintf(stderr, "geforce-sriov: prepare-libvirt %s: VF %s placement_id reads %q after writing %q\n", domain, vf, gotPID, canonical)
					return ExitFail
				}
			}
		}
		// Apply configured vgpu_params for this VF's parent PF when available.
		if hasPF {
			isMIG := driver.IsPFMIGEnabled(ctx, h, pf) || isVFTypeMIG(h, pf, vf, entry.Type)
			if paramsText := config.FormatVFParams(cfg.VFParamsForCardWithMIG(pf, isMIG)); paramsText != "" {
				paramsPath := h.SysfsPath("bus", "pci", "devices", vf.String(), "nvidia", "vgpu_params")
				if _, statErr := h.Stat(paramsPath); statErr == nil && ReadVFParams(h, vf) != paramsText {
					if err := WriteVFParams(h, vf, paramsText); err != nil {
						fmt.Fprintf(stderr, "geforce-sriov: prepare-libvirt %s: warning: VF %s vgpu_params write failed: %v\n", domain, vf, err)
					}
				}
			}
		}
		fmt.Fprintf(stdout, "prepare-libvirt %s: VF %s ready (type %d)\n", domain, vf, entry.Type)
	}
	return ExitOK
}

// isMIGTypeName reports whether a vGPU profile name encodes a MIG slice
// suffix of the form "-<digits>-<digits><class>" (for example "DC-1-4Q" or
// "A100-2-20C").
func isMIGTypeName(name string) bool {
	name = strings.TrimSpace(name)
	if len(name) < 4 {
		return false
	}
	last := name[len(name)-1]
	if !((last >= 'A' && last <= 'Z') || (last >= 'a' && last <= 'z')) {
		return false
	}
	lastDash := strings.LastIndexByte(name, '-')
	if lastDash <= 0 || lastDash >= len(name)-2 {
		return false
	}
	// Trailing numeric VRAM before the class letter (e.g. "4" in "4Q").
	sizeDigits := name[lastDash+1 : len(name)-1]
	for i := 0; i < len(sizeDigits); i++ {
		if sizeDigits[i] < '0' || sizeDigits[i] > '9' {
			return false
		}
	}
	before := name[:lastDash]
	prevDash := strings.LastIndexByte(before, '-')
	if prevDash < 0 || prevDash >= len(before)-1 {
		return false
	}
	seg := before[prevDash+1:]
	for i := 0; i < len(seg); i++ {
		if seg[i] < '0' || seg[i] > '9' {
			return false
		}
	}
	return true
}

// isVFTypeMIG reports whether typeID on vf/pf is a MIG-backed vGPU profile by
// delegating to driver.IsVFTypeMIG (sysfs mdev_supported_types + PF
// vgpu_supported_types) and falling back to the scaled or stock vgpuConfig.xml
// profile table when sysfs metadata is absent.
func isVFTypeMIG(h sys.Host, pf, vf devices.BDF, typeID int) bool {
	if typeID <= 0 {
		return false
	}
	if driver.IsVFTypeMIG(h, pf, vf, typeID) {
		return true
	}
	for _, xmlPath := range []string{config.TypeTableXMLPath, config.StockVGPUConfigXML} {
		data, err := h.ReadFile(h.RootPath(strings.TrimPrefix(xmlPath, "/")))
		if err != nil {
			continue
		}
		profiles, err := driver.ParseVGPUProfiles(data)
		if err != nil {
			continue
		}
		if prof, ok := profiles[typeID]; ok {
			return prof.GPUInstanceSize > 0 || driver.IsMIGTypeLabel(prof.Name) || isMIGTypeName(prof.Name)
		}
	}
	return false
}

// solveMixedPlacementIDForVF computes the configured mixed-size placement_id for
// vf on pf when sysfs nvidia/placement_id is currently unset (or across a type
// change) and wantType matches the VF's configured vf_types slot. If wantType
// differs from vf_types[vfIdx], returns "" so RM picks a valid placement_id.
func solveMixedPlacementIDForVF(h sys.Host, cfg config.Config, pf, vf devices.BDF, wantType int) string {
	vfTypes := cfg.VFTypesFor(pf)
	if len(vfTypes) == 0 {
		return ""
	}
	vfs := ReadPFVFs(h, pf)
	vfIdx := -1
	for i, cand := range vfs {
		if cand == vf {
			vfIdx = i
			break
		}
	}
	if vfIdx < 0 || vfIdx >= len(vfTypes) {
		return ""
	}
	if wantType > 0 && vfTypes[vfIdx] != wantType {
		return ""
	}

	var xmlData []byte
	for _, p := range []string{
		h.RootPath(strings.TrimPrefix(config.TypeTableXMLPath, "/")),
		h.RootPath("etc", "geforce-sriov", "vgpuConfig.xml"),
		h.RootPath("usr", "share", "nvidia", "vgpu", "vgpuConfig.xml"),
	} {
		if data, err := h.ReadFile(p); err == nil && len(data) > 0 {
			xmlData = data
			break
		}
	}
	if len(xmlData) == 0 {
		return ""
	}

	fbMiB := resolveCardFBTotalMiBOffline(h, pf)
	if fbMiB <= 0 {
		return ""
	}
	drvCard := driver.CardInfo{
		BDF:        pf,
		Device:     readPCIDevice(h, pf),
		FBTotalMiB: fbMiB,
	}
	tableOpts, err := driver.ParseScaledCardOptions(xmlData, drvCard)
	if err != nil {
		return ""
	}
	numVFs := len(vfs)
	if cfgVFs := cfg.VFsFor(pf); cfgVFs > numVFs {
		numVFs = cfgVFs
	}
	fit, err := driver.ValidateAndSolveMixedTypes(drvCard, numVFs, vfTypes, tableOpts)
	if err != nil || fit == nil || vfIdx >= len(fit.PlacementIDStrings) {
		return ""
	}
	return fit.PlacementIDStrings[vfIdx]
}

func resolveCardFBTotalMiBOffline(h sys.Host, pf devices.BDF) int {
	if ttData, err := h.ReadFile(h.RootPath(strings.TrimPrefix(config.TypeTableRecordPath, "/"))); err == nil {
		if rec, err := config.ParseTypeTableRecord(ttData); err == nil {
			if gib := rec.CardMemoryGiB[pf]; gib > 0 {
				return gib * 1024
			}
		}
	}
	if sub := readCardPresentedSubsystem(h, pf); sub > devices.PresentedSubBase {
		return int(sub-devices.PresentedSubBase) * 1024
	}
	return 0
}

// mappingPoolOwnedVFs returns the deduplicated owned VFs belonging to a Proxmox
// PCI resource mapping on this host.
func mappingPoolOwnedVFs(att Attachment, vfToCard map[devices.BDF]CardVFs, mappings map[string]ProxmoxPCIMapping, localNode string) []devices.BDF {
	if !att.ViaMapping {
		return nil
	}
	cands := att.MappingBDFs
	if len(cands) == 0 {
		if m, found := mappings[att.MappingName]; found {
			cands = localMappingBDFs(m, localNode)
		}
	}
	seen := make(map[devices.BDF]bool, len(cands))
	var out []devices.BDF
	for _, bdf := range cands {
		if bdf == (devices.BDF{}) || seen[bdf] {
			continue
		}
		if _, ours := vfToCard[bdf]; ours {
			seen[bdf] = true
			out = append(out, bdf)
		}
	}
	return out
}

// resolveMappedVGPU determines whether a Proxmox hostpciN: mapping=<name>
// attachment targets a vGPU VF (either because mdev=nvidia-<type> is explicitly
// present or because /etc/pve/mapping/pci.cfg resolves mapping=<name> to one or
// more of our configured vGPU VFs). Non-GPU resource mappings (NVMe, NIC, USB,
// HBA) return ok=false so vm list and vm check never flag them as broken vGPU VFs.
// When the mapping is a multi-VF pool and att.VF is unset, vf is returned as zero
// while pf is populated from the pool so callers preserve pool semantics.
func resolveMappedVGPU(att Attachment, vfToPF map[devices.BDF]devices.BDF, mappings map[string]ProxmoxPCIMapping, localNode string) (vf devices.BDF, pf devices.BDF, ok bool) {
	if !att.ViaMapping {
		return devices.BDF{}, devices.BDF{}, false
	}
	cands := att.MappingBDFs
	if len(cands) == 0 {
		if m, found := mappings[att.MappingName]; found {
			cands = localMappingBDFs(m, localNode)
		}
	}
	seen := make(map[devices.BDF]bool, len(cands))
	var matched []devices.BDF
	for _, bdf := range cands {
		if bdf == (devices.BDF{}) || seen[bdf] {
			continue
		}
		if _, ours := vfToPF[bdf]; ours {
			seen[bdf] = true
			matched = append(matched, bdf)
		}
	}
	if len(matched) == 1 {
		return matched[0], vfToPF[matched[0]], true
	}
	if len(matched) > 1 {
		if att.VF != (devices.BDF{}) {
			if p, ours := vfToPF[att.VF]; ours {
				return att.VF, p, true
			}
		}
		return devices.BDF{}, vfToPF[matched[0]], true
	}
	if att.MdevType > 0 {
		return att.VF, devices.BDF{}, true
	}
	return devices.BDF{}, devices.BDF{}, false
}

func resolveVFParentPF(h sys.Host, vf devices.BDF) (devices.BDF, bool) {
	target, err := h.Readlink(h.SysfsPath("bus", "pci", "devices", vf.String(), "physfn"))
	if err != nil {
		return devices.BDF{}, false
	}
	pf, err := devices.ParsePF(filepath.Base(target))
	if err != nil {
		return devices.BDF{}, false
	}
	return pf, true
}

// defaultParamsCoverPF reports whether nvidia_vgpu_vfio's default_vgpu_params string
// applies req (e.g. "override_bar1_size=1") to pf (either globally or under pf's
// per-PF stanza "0000:bb:dd.f=k=v,..." or legacy "0000:bb:dd.f:k=v,...").
func defaultParamsCoverPF(raw string, pf devices.BDF, req string) bool {
	raw = strings.TrimSpace(raw)
	req = strings.TrimSpace(req)
	if raw == "" || req == "" {
		return false
	}
	pfEq := strings.ToLower(pf.String()) + "="
	pfColon := strings.ToLower(pf.String()) + ":"
	for _, stanza := range strings.Split(raw, ";") {
		stanza = strings.TrimSpace(stanza)
		if stanza == "" {
			continue
		}
		lower := strings.ToLower(stanza)
		var params string
		switch {
		case strings.HasPrefix(lower, pfEq):
			params = stanza[len(pfEq):]
		case strings.HasPrefix(lower, pfColon):
			params = stanza[len(pfColon):]
		case !strings.Contains(stanza, ":"):
			// Global fallback stanza without a PF prefix.
			params = stanza
		default:
			// Scoped to a different PF.
			continue
		}
		for _, tok := range strings.Split(params, ",") {
			if strings.TrimSpace(tok) == req {
				return true
			}
		}
	}
	return false
}

func extractLeadingHypervisor(args []string) ([]string, string) {
	var hv string
	var rest []string
	i := 0
	for i < len(args) {
		if args[i] == "--hypervisor" && i+1 < len(args) {
			hv = args[i+1]
			i += 2
			continue
		}
		if strings.HasPrefix(args[i], "--hypervisor=") {
			hv = strings.TrimPrefix(args[i], "--hypervisor=")
			i++
			continue
		}
		rest = append(rest, args[i:]...)
		break
	}
	return rest, hv
}

// reorderFlags moves flags before positional arguments so users can write
// `vm attach 101 --vf 0000:01:00.4` or `vm attach --vf 0000:01:00.4 101`.
func reorderFlags(args []string, valueFlags map[string]bool) []string {
	var flags, pos []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			pos = append(pos, args[i+1:]...)
			break
		}
		if strings.HasPrefix(a, "-") && a != "-" {
			flags = append(flags, a)
			if !strings.Contains(a, "=") && valueFlags[a] && i+1 < len(args) {
				i++
				flags = append(flags, args[i])
			}
			continue
		}
		pos = append(pos, a)
	}
	return append(flags, pos...)
}
