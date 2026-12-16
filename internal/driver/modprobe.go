package driver

import (
	"bytes"
	"context"
	"fmt"
	"io/fs"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/noon-at-cgn/geforce-sriov/internal/config"
	"github.com/noon-at-cgn/geforce-sriov/internal/devices"
	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
)

const (
	ModprobeDir          = "/etc/modprobe.d"
	ModprobeNvidiaPath   = "/etc/modprobe.d/geforce-sriov-nvidia.conf"
	ModprobeRegistryPath = "/etc/modprobe.d/geforce-sriov-registry.conf"
	ModprobeAutoloadPath = "/etc/modprobe.d/geforce-sriov-autoload.conf"
	ModprobeDisplayPath  = "/etc/modprobe.d/geforce-sriov.conf"
	UnraidBootConfigDir  = "/boot/config"
	UnraidModprobeDir    = "/boot/config/modprobe.d"

	NvidiaCPUModprobeLine           = "options nvidia NVreg_EnableGpuFirmware=0\n"
	NvidiaDisableDPMLine            = "options nvidia NVreg_DynamicPowerManagement=0\n"
	NvidiaResizableBarLine          = "options nvidia NVreg_EnableResizableBar=1\n"
	NvidiaUnprivilegedProfilingLine = "options nvidia NVreg_RestrictProfilingToAdminUsers=0\n"
	NvidiaUVMDisableHMMLine         = "options nvidia_uvm uvm_disable_hmm=1\n"
	BlackwellRegistryDword          = "Rm4598628=0xbf5ae9c6"
	P2PRegistryDwords               = "RMPcieP2PType=1;RMForceStaticBar1=1"
	LiveMigrationDisableDword       = "RmEnableKvmVgpuMigration=0"
	HeadlessVGPUPFRegistryDwords    = "RmRcWatchdog=0;RMDisableScrubOnFree=1"

	maxModprobeCharpBytes = 1024
)

const autoloadBlockContent = "" +
	"alias pci:v000010DEd*sv*sd*bc06sc80i00* off\n" +
	"alias pci:v000010DEd*sv*sd*bc03sc02i00* off\n" +
	"alias pci:v000010DEd*sv*sd*bc03sc00i00* off\n"

// ModprobeResult summarizes what SyncModprobe wrote, removed, or warned about.
type ModprobeResult struct {
	Changed  []string
	Removed  []string
	Warnings []string
}

// SchedulerRmPVMRL returns NVIDIA's RmPVMRL registry DWORD value for policy
// (0 for best-effort default, 0x01 for equal-share, 0x11 for fixed-share).
func SchedulerRmPVMRL(p config.SchedulerPolicy) uint32 {
	switch p {
	case config.SchedEqualShare:
		return 0x01
	case config.SchedFixedShare:
		return 0x11
	default:
		return 0
	}
}

// ComputeStaticBar1RsvdMB computes the per-device RMIncreaseRsvdMemorySizeMB
// bump needed for RMForceStaticBar1=1 on GPUs whose physical Resizable BAR1
// aperture is >= 4 GiB and <= total VRAM (e.g. 16 GiB BAR1 on a 16 GiB RTX 5060 Ti).
// Returns 0 when Static BAR1 already fits without extra reserved memory (BAR1 > VRAM)
// or when ReBAR is inactive (BAR1 < 4 GiB) or VRAM size is unknown.
func ComputeStaticBar1RsvdMB(bar1Bytes uint64, fbTotalMiB int) int {
	const minReBARBytes = uint64(4) << 30
	if bar1Bytes < minReBARBytes || fbTotalMiB <= 0 {
		return 0
	}
	bar1MiB := int(bar1Bytes / (1024 * 1024))
	nominalVRAMMiB := NominalMemMiB(fbTotalMiB)
	if bar1MiB > nominalVRAMMiB {
		return 0
	}
	effectiveTotal := fbTotalMiB
	if effectiveTotal == nominalVRAMMiB {
		// Nominal GiB without live ECC/VBIOS floor; match observed ~73 MiB floor
		// so a 16 GiB VRAM / 16 GiB BAR1 GPU computes exact 113 MiB.
		effectiveTotal -= 73
	}
	deficit := (effectiveTotal - 223 + 2) - (bar1MiB - 512)
	rsvd := (deficit + 8 + 1) / 2
	if rsvd < 113 {
		rsvd = 113
	}
	return rsvd
}

// ResolvePersistedFBTotalMiB returns a GPU's persisted VRAM in MiB from
// /var/lib/geforce-sriov/type-table or /var/lib/geforce-sriov/vgpud.env,
// or 0 when neither record carries an entry for bdf.
func ResolvePersistedFBTotalMiB(h sys.Host, bdf devices.BDF) int {
	if h == nil {
		return 0
	}
	if ttData, err := h.ReadFile(h.RootPath(strings.TrimPrefix(config.TypeTableRecordPath, "/"))); err == nil {
		if rec, err := config.ParseTypeTableRecord(ttData); err == nil {
			if gib := rec.CardMemoryGiB[bdf]; gib > 0 {
				return gib * 1024
			}
		}
	}
	if envData, err := h.ReadFile(h.RootPath(strings.TrimPrefix(config.VGPUDEnvPath, "/"))); err == nil {
		wantKey := "GEFORCE_SRIOV_SUBSYSTEM_" + bdf.EnvSuffix() + "="
		for _, line := range strings.Split(string(envData), "\n") {
			if strings.HasPrefix(line, wantKey) {
				vStr := strings.TrimSpace(strings.TrimPrefix(line, wantKey))
				if sub, err := strconv.ParseUint(vStr, 0, 16); err == nil && sub > devices.PresentedSubBase {
					return int(sub-devices.PresentedSubBase) * 1024
				}
			}
		}
	}
	return 0
}

// PopulateCardsFBTotalMiB fills missing FBTotalMiB entries on cards using the
// cascade: existing FBTotalMiB -> live nvidia-smi (when ctx != nil) ->
// persisted type-table / vgpud.env -> catalog VRAM (devices.CatalogVRAMMiB).
func PopulateCardsFBTotalMiB(ctx context.Context, h sys.Host, cards []CardInfo) {
	needSMI := false
	for _, c := range cards {
		if c.FBTotalMiB <= 0 {
			needSMI = true
			break
		}
	}
	if !needSMI {
		return
	}
	var smiMem map[devices.BDF]int
	if ctx != nil && h != nil {
		if res, err := h.Run(ctx, "nvidia-smi", "--query-gpu=pci.bus_id,memory.total", "--format=csv,noheader,nounits"); err == nil && res.ExitCode == 0 {
			smiMem = ParseNvidiaSMIMemory(res.Stdout)
		}
	}
	for i := range cards {
		if cards[i].FBTotalMiB > 0 {
			continue
		}
		if mib := smiMem[cards[i].BDF]; mib > 0 {
			cards[i].FBTotalMiB = mib
			continue
		}
		if mib := ResolvePersistedFBTotalMiB(h, cards[i].BDF); mib > 0 {
			cards[i].FBTotalMiB = mib
			continue
		}
		if mib := devices.CatalogVRAMMiB(cards[i].Device.ID, cards[i].BAR1Size); mib > 0 {
			cards[i].FBTotalMiB = mib
		}
	}
}

// ShouldSuppressHostPFChannels reports whether permanent RM host PF channels
// (RC watchdog on GR0 and VRAM scrub-on-free on async CE) should be disabled
// per-device on bdf so all CHIDs stay free for full-capacity exact-divisor
// profiles and mixed-size placementId=0 layouts (Issue #18).
//
// Host-display GPUs (including hybrid iGPU+dGPU PRIME offload), host-CUDA GPUs,
// and unselected non-SR-IOV secondary GPUs keep both features enabled.
func ShouldSuppressHostPFChannels(bdf devices.BDF, cfg config.Config, displayAllowed map[devices.BDF]bool) bool {
	if !cfg.HasCard(bdf) {
		return false
	}
	if len(cfg.VFTypesFor(bdf)) > 0 {
		return true
	}
	if cfg.HostCUDA {
		return false
	}
	if displayAllowed[bdf] {
		return false
	}
	return cfg.VFsFor(bdf) > 0
}

// FormatPerDeviceRegistryOption builds the merged NVreg_RegistryDwordsPerDevice
// line combining per-device scheduler (RmPVMRL), P2P static-BAR1 reservation,
// and headless vGPU PF CHID suppression keys on a single `pci=<bdf>;...` clause
// per GPU, or "" if none apply.
// Per-device P2P keys are emitted only when P2P is enabled on a multi-GPU host
// (len(cfg.BDFs) >= 2) so single-GPU hosts never reserve 113 MiB unnecessarily.
func FormatPerDeviceRegistryOption(cfg config.Config, cards ...CardInfo) string {
	line, _ := formatPerDeviceRegistryOption(nil, cfg, cards, nil, false)
	return line
}

func formatPerDeviceRegistryOption(h sys.Host, cfg config.Config, cards []CardInfo, displayAllowed map[devices.BDF]bool, omitHeadless bool) (string, int) {
	cardsByBDF := make(map[devices.BDF]CardInfo, len(cards))
	for _, c := range cards {
		cardsByBDF[c.BDF] = c
	}
	p2pOn := EffectiveP2PMode(0, cfg) != config.P2POff
	if displayAllowed == nil {
		displayAllowed = ResolveDisplayAllowedGPUs(h, cfg, cards)
	}

	var clauses []string
	for _, bdf := range cfg.BDFs {
		var kvs []string
		if v := SchedulerRmPVMRL(cfg.SchedulerFor(bdf)); v != 0 {
			kvs = append(kvs, fmt.Sprintf("RmPVMRL=0x%08x", v))
		}
		if p2pOn {
			if c, ok := cardsByBDF[bdf]; ok {
				if rsvd := ComputeStaticBar1RsvdMB(c.BAR1Size, c.FBTotalMiB); rsvd > 0 {
					kvs = append(kvs,
						"RMForceStaticBar1=1",
						fmt.Sprintf("RMIncreaseRsvdMemorySizeMB=%d", rsvd),
						"RMPcieP2PType=1",
					)
				}
			}
		}
		if !omitHeadless && ShouldSuppressHostPFChannels(bdf, cfg, displayAllowed) {
			kvs = append(kvs, HeadlessVGPUPFRegistryDwords)
		}
		if len(kvs) == 0 {
			continue
		}
		clauses = append(clauses, fmt.Sprintf("pci=%s;%s", bdf.String(), strings.Join(kvs, ";")))
	}
	if len(clauses) == 0 {
		return "", 0
	}
	val := strings.Join(clauses, ";")
	return fmt.Sprintf("options nvidia NVreg_RegistryDwordsPerDevice=\"%s\"\n", val), len(val)
}

func canHoistHeadlessDwords(h sys.Host, cfg config.Config, cards []CardInfo, displayAllowed map[devices.BDF]bool) bool {
	if len(cfg.BDFs) == 0 {
		return false
	}
	for _, bdf := range cfg.BDFs {
		if !ShouldSuppressHostPFChannels(bdf, cfg, displayAllowed) {
			return false
		}
	}
	for _, c := range cards {
		if !cfg.HasCard(c.BDF) {
			return false
		}
	}
	sysfsGPUs, sysfsOK := probeSysfsDisplayGPUs(h)
	if !sysfsOK {
		// Fail closed when /sys/bus/pci/devices cannot be read (for example
		// inside an offline container or chroot) so global hoisting never
		// affects an undetected unmanaged non-SR-IOV GPU.
		return false
	}
	for _, g := range sysfsGPUs {
		if !cfg.HasCard(g.bdf) {
			return false
		}
	}
	return true
}

// FormatSchedulerRegistryOption builds the NVreg_RegistryDwordsPerDevice line
// for all selected cards that use a non-default scheduler policy, or "".
func FormatSchedulerRegistryOption(cfg config.Config) string {
	return FormatPerDeviceRegistryOption(cfg)
}

// RMGPUID computes NVIDIA's 32-bit RM GPU ID (gpuGenerate32BitId) used by the
// gpu_allow parameter of nvidia_modeset and nvidia_drm.
func RMGPUID(pf devices.BDF) uint32 {
	return ((pf.Domain & 0xffff) << 16) | (uint32(pf.Bus) << 8) | uint32(pf.Slot)
}

type modprobeDisplayGPU struct {
	bdf           devices.BDF
	bootVGA       bool
	connectedDisp bool
	driver        string
}

func probeSysfsDisplayGPUs(h sys.Host) ([]modprobeDisplayGPU, bool) {
	if h == nil {
		return nil, false
	}
	pciDevs := h.SysfsPath("bus", "pci", "devices")
	entries, err := h.ReadDir(pciDevs)
	if err != nil {
		return nil, false
	}
	names := make([]string, 0, len(entries))
	for _, de := range entries {
		names = append(names, de.Name())
	}
	sort.Strings(names)

	var out []modprobeDisplayGPU
	for _, name := range names {
		bdf, err := devices.ParseBDF(name)
		if err != nil {
			continue
		}
		devDir := filepath.Join(pciDevs, name)
		if _, err := h.Stat(filepath.Join(devDir, "physfn")); err == nil {
			continue // skip SR-IOV VFs
		}
		vendor, err := sys.ReadTrimmed(h, filepath.Join(devDir, "vendor"))
		if err != nil || !strings.EqualFold(vendor, "0x10de") {
			continue
		}
		cls, err := sys.ReadTrimmed(h, filepath.Join(devDir, "class"))
		if err != nil || len(cls) < 6 {
			continue
		}
		clsLow := strings.ToLower(cls)
		if !strings.HasPrefix(clsLow, "0x0300") && !strings.HasPrefix(clsLow, "0x0302") && !strings.HasPrefix(clsLow, "0x0680") {
			continue
		}
		g := modprobeDisplayGPU{bdf: bdf}
		if bv, err := sys.ReadTrimmed(h, filepath.Join(devDir, "boot_vga")); err == nil && bv == "1" {
			g.bootVGA = true
		}
		if target, err := h.Readlink(filepath.Join(devDir, "driver")); err == nil && target != "" {
			g.driver = filepath.Base(target)
		}
		drmDir := filepath.Join(devDir, "drm")
		if drmEntries, err := h.ReadDir(drmDir); err == nil {
			for _, de := range drmEntries {
				if !strings.HasPrefix(de.Name(), "card") || strings.Contains(de.Name(), "-") {
					continue
				}
				cardEntries, cerr := h.ReadDir(filepath.Join(drmDir, de.Name()))
				if cerr != nil {
					continue
				}
				for _, ce := range cardEntries {
					if !strings.HasPrefix(ce.Name(), de.Name()+"-") {
						continue
					}
					if st, serr := sys.ReadTrimmed(h, filepath.Join(drmDir, de.Name(), ce.Name(), "status")); serr == nil && st == "connected" {
						g.connectedDisp = true
						break
					}
				}
				if g.connectedDisp {
					break
				}
			}
		}
		out = append(out, g)
	}
	return out, true
}

var migTypeLabelRe = regexp.MustCompile(`(?i)(?:-\d+-\d+[A-Za-z]\b|\b\d+g\.\d+gb\b|\bmig\b|gpu_instance)`)

// IsMIGTypeLabel reports whether a vGPU type name or description identifies a
// MIG-backed profile (for example "NVIDIA RTX PRO 6000-1-12Q", "1g.12gb", or
// a description containing "MIG" / "gpu_instance").
func IsMIGTypeLabel(label string) bool {
	return migTypeLabelRe.MatchString(label)
}

// IsPFMIGEnabled reports whether MIG mode is currently active on PF pf via
// nvidia-smi (best effort; returns false when nvidia is not loaded or the query
// fails).
func IsPFMIGEnabled(ctx context.Context, h sys.Host, pf devices.BDF) bool {
	if h == nil || pf == (devices.BDF{}) {
		return false
	}
	if _, err := h.Stat(h.SysfsPath("module", "nvidia")); err != nil {
		return false
	}
	if ctx == nil {
		ctx = context.Background()
	}
	res, err := h.Run(ctx, "nvidia-smi", "--query-gpu=mig.mode.current", "--format=csv,noheader", "-i", pf.String())
	if err != nil || res.ExitCode != 0 {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(res.Stdout), "enabled")
}

// IsVFTypeMIG reports whether vGPU type typeID on vf/pf is a MIG-backed type
// according to sysfs mdev_supported_types metadata.
func IsVFTypeMIG(h sys.Host, pf, vf devices.BDF, typeID int) bool {
	if h == nil || typeID <= 0 {
		return false
	}
	typeDir := "nvidia-" + strconv.Itoa(typeID)
	checkDev := func(bdf devices.BDF) bool {
		if bdf == (devices.BDF{}) {
			return false
		}
		for _, attr := range []string{"name", "description"} {
			p := h.SysfsPath("bus", "pci", "devices", bdf.String(), "mdev_supported_types", typeDir, attr)
			if raw, err := sys.ReadTrimmed(h, p); err == nil && IsMIGTypeLabel(raw) {
				return true
			}
		}
		return false
	}
	if checkDev(vf) {
		return true
	}
	if checkDev(pf) {
		return true
	}
	// Also check PF vgpu_supported_types table if present (columns include ID and Name).
	if pf != (devices.BDF{}) {
		p := h.SysfsPath("bus", "pci", "devices", pf.String(), "nvidia", "vgpu_supported_types")
		if raw, err := h.ReadFile(p); err == nil {
			wantID := strconv.Itoa(typeID)
			for _, line := range strings.Split(string(raw), "\n") {
				fields := strings.Fields(line)
				if len(fields) >= 2 && fields[0] == wantID && IsMIGTypeLabel(line) {
					return true
				}
			}
		}
	}
	return false
}

// ParsePersistedGPUAllow parses the gpu_allow RM GPU IDs persisted in
// /etc/modprobe.d/geforce-sriov.conf (ModprobeDisplayPath). Returns nil if the
// file is absent or has no gpu_allow= options.
func ParsePersistedGPUAllow(h sys.Host) map[uint32]bool {
	if h == nil {
		return nil
	}
	data, err := h.ReadFile(h.RootPath(strings.TrimPrefix(ModprobeDisplayPath, "/")))
	if err != nil {
		return nil
	}
	var out map[uint32]bool
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 3 || fields[0] != "options" {
			continue
		}
		if fields[1] != "nvidia_modeset" && fields[1] != "nvidia_drm" {
			continue
		}
		for _, f := range fields[2:] {
			val, ok := strings.CutPrefix(f, "gpu_allow=")
			if !ok {
				continue
			}
			for _, tok := range strings.Split(val, ",") {
				tok = strings.TrimSpace(tok)
				if tok == "" {
					continue
				}
				if id, perr := strconv.ParseUint(tok, 0, 32); perr == nil {
					if out == nil {
						out = make(map[uint32]bool)
					}
					out[uint32(id)] = true
				}
			}
		}
	}
	return out
}

// resolveDisplayAllowedGPUs resolves which GPUs are allowed to serve host
// console or desktop display using the single source of truth shared by
// FormatDisplayModprobeContent, FormatPerDeviceRegistryOption, and status checks.
// Returns the ordered RMGPUID-deduplicated BDF list, the BDF membership map,
// and whether any GPU metadata was available from cards or sysfs.
func resolveDisplayAllowedGPUs(h sys.Host, cfg config.Config, cards []CardInfo) ([]devices.BDF, map[devices.BDF]bool, bool) {
	merged := make(map[devices.BDF]modprobeDisplayGPU, len(cards))
	var order []devices.BDF
	upsert := func(g modprobeDisplayGPU) {
		if prev, ok := merged[g.bdf]; ok {
			prev.bootVGA = prev.bootVGA || g.bootVGA
			prev.connectedDisp = prev.connectedDisp || g.connectedDisp
			if prev.driver == "" {
				prev.driver = g.driver
			}
			merged[g.bdf] = prev
			return
		}
		merged[g.bdf] = g
		order = append(order, g.bdf)
	}
	for _, c := range cards {
		upsert(modprobeDisplayGPU{
			bdf:     c.BDF,
			bootVGA: c.IsBootGPU,
		})
	}
	sysfsGPUs, _ := probeSysfsDisplayGPUs(h)
	for _, g := range sysfsGPUs {
		upsert(g)
	}

	// When nvidia_drm is not currently loaded, secondary (boot_vga=0) selected
	// NVIDIA GPUs have no DRM connectors in sysfs yet. In desktop auto mode,
	// preserve any selected GPU already persisted in ModprobeDisplayPath so a
	// headless re-sync does not drop secondary display GPUs.
	if h != nil && cfg.HostDisplay == config.HostDisplayDesktop && len(cfg.HostDisplayGPU) == 0 {
		if _, err := h.Stat(h.SysfsPath("module", "nvidia_drm")); err != nil {
			if persisted := ParsePersistedGPUAllow(h); len(persisted) > 0 {
				for _, bdf := range order {
					if cfg.HasCard(bdf) && len(cfg.VFTypesFor(bdf)) == 0 && persisted[RMGPUID(bdf)] {
						g := merged[bdf]
						g.connectedDisp = true
						merged[bdf] = g
					}
				}
			}
		}
	}

	// Unselected NVIDIA PFs not bound to vfio-pci are outside geforce-sriov's
	// vGPU ownership and must never be blocked by gpu-allow.patch even when
	// boot_vga=0 and nvidia_drm has not loaded yet.
	isUnselectedDisplay := func(g modprobeDisplayGPU) bool {
		if cfg.HasCard(g.bdf) || g.bdf.Func != 0 || g.driver == "vfio-pci" {
			return false
		}
		return true
	}

	seen := make(map[uint32]bool, len(order)+len(cfg.HostDisplayGPU))
	allowedSet := make(map[devices.BDF]bool, len(order)+len(cfg.HostDisplayGPU))
	var allowedOrder []devices.BDF
	add := func(bdf devices.BDF) {
		allowedSet[bdf] = true
		rmID := RMGPUID(bdf)
		if seen[rmID] {
			return
		}
		seen[rmID] = true
		allowedOrder = append(allowedOrder, bdf)
	}

	if !cfg.KeepBootDisplay() {
		var persistedUnselected map[uint32]bool
		if h != nil {
			if _, err := h.Stat(h.SysfsPath("module", "nvidia")); err != nil {
				persistedUnselected = ParsePersistedGPUAllow(h)
			}
		}
		for _, bdf := range order {
			g := merged[bdf]
			if isUnselectedDisplay(g) && (g.driver == "nvidia" || persistedUnselected[RMGPUID(bdf)]) {
				add(bdf)
			}
		}
	} else if len(cfg.HostDisplayGPU) > 0 {
		for _, bdf := range cfg.HostDisplayGPU {
			add(bdf)
		}
		for _, bdf := range order {
			if isUnselectedDisplay(merged[bdf]) {
				add(bdf)
			}
		}
	} else if cfg.HostDisplay == config.HostDisplayConsole {
		for _, bdf := range order {
			g := merged[bdf]
			if (g.bootVGA && cfg.HasCard(bdf) && len(cfg.VFTypesFor(bdf)) == 0) || isUnselectedDisplay(g) {
				add(bdf)
			}
		}
	} else {
		// host_display=desktop with host_display_gpu=auto:
		for _, bdf := range order {
			g := merged[bdf]
			if cfg.HasCard(bdf) && len(cfg.VFTypesFor(bdf)) == 0 && (g.bootVGA || g.connectedDisp) {
				add(bdf)
			} else if isUnselectedDisplay(g) {
				add(bdf)
			}
		}
		if len(allowedOrder) == 0 {
			// Hybrid iGPU (boot_vga=1 Intel/AMD) + NVIDIA dGPU (boot_vga=0) PRIME offload.
			for _, bdf := range order {
				if (len(cfg.BDFs) == 0 || cfg.HasCard(bdf)) && len(cfg.VFTypesFor(bdf)) == 0 {
					add(bdf)
				}
			}
		}
	}

	return allowedOrder, allowedSet, len(order) > 0
}

// ResolveDisplayAllowedGPUs returns the set of GPUs allowed to serve host
// console or desktop display under cfg, matching FormatDisplayModprobeContent.
// When no GPU metadata is available (no cards and no sysfs PCI devices) and
// host_display is active in auto mode, all non-mixed-size selected GPUs are
// treated conservatively as display-active.
func ResolveDisplayAllowedGPUs(h sys.Host, cfg config.Config, cards []CardInfo) map[devices.BDF]bool {
	_, allowedSet, knownAnyGPU := resolveDisplayAllowedGPUs(h, cfg, cards)
	if !knownAnyGPU && cfg.KeepBootDisplay() && len(cfg.HostDisplayGPU) == 0 {
		for _, bdf := range cfg.BDFs {
			if len(cfg.VFTypesFor(bdf)) == 0 {
				allowedSet[bdf] = true
			}
		}
	}
	return allowedSet
}

// FormatDisplayModprobeContent renders the persistent nvidia_modeset and
// nvidia_drm options for /etc/modprobe.d/geforce-sriov.conf so early module
// autoload never opens headless vGPU GPUs with an empty gpu_allow list.
// Returns "" when no display GPU allowlist applies.
func FormatDisplayModprobeContent(h sys.Host, cfg config.Config, cards []CardInfo) string {
	allowedOrder, _, _ := resolveDisplayAllowedGPUs(h, cfg, cards)
	if len(allowedOrder) == 0 {
		return ""
	}
	ids := make([]string, 0, len(allowedOrder))
	for _, bdf := range allowedOrder {
		ids = append(ids, fmt.Sprintf("0x%x", RMGPUID(bdf)))
	}
	allow := strings.Join(ids, ",")
	fbdev := 0
	if cfg.WantHostFBDev() {
		fbdev = 1
	}
	return fmt.Sprintf("options nvidia_modeset gpu_allow=%s\noptions nvidia_drm modeset=1 fbdev=%d gpu_allow=%s\n", allow, fbdev, allow)
}

// SyncRegistryModprobe updates ONLY /etc/modprobe.d/geforce-sriov-registry.conf
// (and its Unraid mirror on Unraid hosts) without touching geforce-sriov-nvidia.conf,
// geforce-sriov-autoload.conf, or geforce-sriov.conf. Safe to call pre-load before
// nvidia.ko / nvidia-vgpud are active (e.g. after PF BAR1 resize) so persisted
// unselected-GPU gpu_allow entries and MIG default_vgpu_params are never clobbered.
func SyncRegistryModprobe(h sys.Host, cfg config.Config, cards ...CardInfo) (*ModprobeResult, error) {
	return syncRegistryModprobe(h, cfg, cards, true)
}

// SyncRegistryModprobeLocal updates ONLY /etc/modprobe.d/geforce-sriov-registry.conf
// without mirroring to Unraid USB flash (/boot/config/modprobe.d/). Used by
// `unraid import --no-sync`.
func SyncRegistryModprobeLocal(h sys.Host, cfg config.Config, cards ...CardInfo) (*ModprobeResult, error) {
	return syncRegistryModprobe(h, cfg, cards, false)
}

func syncRegistryModprobe(h sys.Host, cfg config.Config, cards []CardInfo, allowUnraidMirror bool) (*ModprobeResult, error) {
	modprobeDir := h.RootPath(strings.TrimPrefix(ModprobeDir, "/"))
	if err := h.MkdirAll(modprobeDir, 0o755); err != nil {
		return nil, fmt.Errorf("create %s: %w", modprobeDir, err)
	}
	res := &ModprobeResult{}
	p2pActive := isModprobeP2PActive(h, cfg)
	otherDwordsCovered, mirrorUnraid, externalPerDevFiles, externalGlobalNoHeadless := scanOtherModprobeConfigs(h, modprobeDir, cfg, p2pActive, res)
	if !allowUnraidMirror {
		mirrorUnraid = false
	}
	if err := syncRegistryModprobeFile(h, cfg, cards, p2pActive, otherDwordsCovered, mirrorUnraid, externalPerDevFiles, externalGlobalNoHeadless, res); err != nil {
		return nil, err
	}
	return res, nil
}

// PreviewRegistryModprobe computes the planned geforce-sriov-registry.conf
// content and any warnings without modifying any files on disk.
func PreviewRegistryModprobe(h sys.Host, cfg config.Config, cards ...CardInfo) (string, []string) {
	modprobeDir := ""
	if h != nil {
		modprobeDir = h.RootPath(strings.TrimPrefix(ModprobeDir, "/"))
	}
	res := &ModprobeResult{}
	p2pActive := isModprobeP2PActive(h, cfg)
	var otherDwordsCovered bool
	var externalPerDevFiles, externalGlobalNoHeadless []string
	if h != nil && modprobeDir != "" {
		otherDwordsCovered, _, externalPerDevFiles, externalGlobalNoHeadless = scanOtherModprobeConfigs(h, modprobeDir, cfg, p2pActive, res)
	}
	content, extraWarns := buildRegistryModprobeContent(h, cfg, cards, p2pActive, otherDwordsCovered, externalPerDevFiles, externalGlobalNoHeadless)
	res.Warnings = append(res.Warnings, extraWarns...)
	return content, res.Warnings
}

func isModprobeP2PActive(h sys.Host, cfg config.Config) bool {
	major := 0
	if ver, err := DetectInstalledDriverVersion(h); err == nil {
		major = devices.VersionMajor(ver)
	} else if recData, rerr := h.ReadFile(h.RootPath(strings.TrimPrefix(config.DriverBuildPath, "/"))); rerr == nil {
		if rec, perr := config.ParseBuildRecord(recData); perr == nil && rec.DriverVersion != "" {
			major = devices.VersionMajor(rec.DriverVersion)
		}
	}
	effP2P := EffectiveP2PMode(major, cfg)
	return effP2P != config.P2POff && (major == 0 || major >= 580)
}

func scanOtherModprobeConfigs(h sys.Host, modprobeDir string, cfg config.Config, p2pActive bool, res *ModprobeResult) (otherDwordsCovered, mirrorUnraid bool, externalPerDevFiles, externalGlobalNoHeadless []string) {
	scanDirs := []string{modprobeDir}
	if sys.IsUnraid(h) {
		if fi, err := h.Stat(h.RootPath(strings.TrimPrefix(UnraidBootConfigDir, "/"))); err == nil && fi.IsDir() {
			mirrorUnraid = true
			scanDirs = append(scanDirs, h.RootPath(strings.TrimPrefix(UnraidModprobeDir, "/")))
		}
	}
	seenPerDevFile := make(map[string]bool)
	seenGlobalNoHeadless := make(map[string]bool)
	for _, scanDir := range scanDirs {
		entries, err := h.ReadDir(scanDir)
		if err != nil {
			continue
		}
		names := make([]string, 0, len(entries))
		for _, de := range entries {
			names = append(names, de.Name())
		}
		sort.Strings(names)
		for _, name := range names {
			if !strings.HasSuffix(name, ".conf") {
				continue
			}
			if name == filepath.Base(ModprobeNvidiaPath) ||
				name == filepath.Base(ModprobeRegistryPath) ||
				name == filepath.Base(ModprobeAutoloadPath) ||
				name == filepath.Base(ModprobeDisplayPath) {
				continue
			}
			full := filepath.Join(scanDir, name)
			data, err := h.ReadFile(full)
			if err != nil {
				continue
			}
			for _, raw := range strings.Split(string(data), "\n") {
				line := strings.TrimSpace(raw)
				if line == "" || strings.HasPrefix(line, "#") {
					continue
				}
				if strings.Contains(line, "NVreg_EnableGpuFirmware=1") {
					res.Warnings = append(res.Warnings, fmt.Sprintf(
						"%s enables GSP (NVreg_EnableGpuFirmware=1); remove it so CPU-RM stays active",
						full,
					))
				}
				if lineHasOptionKey(line, "NVreg_RegistryDwordsPerDevice") && !seenPerDevFile[full] {
					seenPerDevFile[full] = true
					externalPerDevFiles = append(externalPerDevFiles, full)
				}
				if lineHasOptionKey(line, "NVreg_RegistryDwords") {
					hasBW := strings.Contains(line, BlackwellRegistryDword)
					hasP2P := !p2pActive || strings.Contains(line, "RMPcieP2PType=1")
					hasLiveMig := cfg.LiveMigration || strings.Contains(line, LiveMigrationDisableDword)
					hasHeadless := strings.Contains(line, "RmRcWatchdog=0") && strings.Contains(line, "RMDisableScrubOnFree=1")
					if !hasHeadless && !seenGlobalNoHeadless[full] {
						seenGlobalNoHeadless[full] = true
						externalGlobalNoHeadless = append(externalGlobalNoHeadless, full)
					}
					if hasBW && hasP2P && hasLiveMig {
						otherDwordsCovered = true
					} else {
						if !hasBW {
							res.Warnings = append(res.Warnings, fmt.Sprintf(
								"%s sets NVreg_RegistryDwords without %s; add ;%s there so Blackwell GPUs attach",
								full, BlackwellRegistryDword, BlackwellRegistryDword,
							))
						}
						if !hasP2P {
							res.Warnings = append(res.Warnings, fmt.Sprintf(
								"%s sets NVreg_RegistryDwords without %s; add ;%s there for BAR1 P2P",
								full, P2PRegistryDwords, P2PRegistryDwords,
							))
						}
						if !hasLiveMig {
							res.Warnings = append(res.Warnings, fmt.Sprintf(
								"%s sets NVreg_RegistryDwords without %s; add ;%s there so live_migration=off takes effect",
								full, LiveMigrationDisableDword, LiveMigrationDisableDword,
							))
						}
					}
				}
				if p2pActive && strings.Contains(line, "ForceP2P=") {
					res.Warnings = append(res.Warnings, fmt.Sprintf(
						"%s sets ForceP2P=; remove ForceP2P when using geforce-sriov P2P (clean p2p-status-clean computes status without ForceP2P)",
						full,
					))
				}
			}
		}
	}
	return otherDwordsCovered, mirrorUnraid, externalPerDevFiles, externalGlobalNoHeadless
}

func buildRegistryModprobeContent(h sys.Host, cfg config.Config, cards []CardInfo, p2pActive, otherDwordsCovered bool, externalPerDevFiles, externalGlobalNoHeadless []string) (string, []string) {
	var warns []string
	perDevCfg := cfg
	if !p2pActive {
		perDevCfg.P2P = config.P2POff
	}
	resolvedCards := make([]CardInfo, len(cards))
	copy(resolvedCards, cards)
	PopulateCardsFBTotalMiB(nil, h, resolvedCards)

	displayAllowed := ResolveDisplayAllowedGPUs(h, perDevCfg, resolvedCards)
	perDevLine, perDevValLen := formatPerDeviceRegistryOption(h, perDevCfg, resolvedCards, displayAllowed, false)
	hoistHeadless := false
	if perDevValLen >= maxModprobeCharpBytes && !otherDwordsCovered && canHoistHeadlessDwords(h, perDevCfg, resolvedCards, displayAllowed) {
		hoistHeadless = true
		perDevLine, perDevValLen = formatPerDeviceRegistryOption(h, perDevCfg, resolvedCards, displayAllowed, true)
	}
	if hoistHeadless {
		for _, full := range externalGlobalNoHeadless {
			warns = append(warns, fmt.Sprintf(
				"%s sets NVreg_RegistryDwords without %s; add ;%s there so hoisted headless CHID suppression takes effect",
				full, HeadlessVGPUPFRegistryDwords, HeadlessVGPUPFRegistryDwords,
			))
		}
	}
	if perDevValLen >= maxModprobeCharpBytes {
		warns = append(warns, fmt.Sprintf(
			"%s NVreg_RegistryDwordsPerDevice value is %d bytes (exceeds Linux's %d-byte charp module parameter limit; modprobe nvidia may fail with ENOSPC)",
			ModprobeRegistryPath, perDevValLen, maxModprobeCharpBytes,
		))
	}
	if perDevLine != "" {
		for _, full := range externalPerDevFiles {
			warns = append(warns, fmt.Sprintf(
				"%s sets NVreg_RegistryDwordsPerDevice and can override %s; merge per-device keys or remove the duplicate option",
				full, ModprobeRegistryPath,
			))
		}
	}

	var regBuf strings.Builder
	if !otherDwordsCovered {
		globalDwords := BlackwellRegistryDword
		if p2pActive {
			globalDwords += ";" + P2PRegistryDwords
		}
		if !cfg.LiveMigration {
			globalDwords += ";" + LiveMigrationDisableDword
		}
		if hoistHeadless {
			globalDwords += ";" + HeadlessVGPUPFRegistryDwords
		}
		regBuf.WriteString("options nvidia NVreg_RegistryDwords=\"" + globalDwords + "\"\n")
	}
	if perDevLine != "" {
		regBuf.WriteString(perDevLine)
	}
	return regBuf.String(), warns
}

func syncRegistryModprobeFile(h sys.Host, cfg config.Config, cards []CardInfo, p2pActive, otherDwordsCovered, mirrorUnraid bool, externalPerDevFiles, externalGlobalNoHeadless []string, res *ModprobeResult) error {
	unraidMirrorDir := h.RootPath(strings.TrimPrefix(UnraidModprobeDir, "/"))
	mirrorWrite := func(base string, data []byte) error {
		if !mirrorUnraid {
			return nil
		}
		if err := h.MkdirAll(unraidMirrorDir, 0o755); err != nil {
			return fmt.Errorf("create %s: %w", unraidMirrorDir, err)
		}
		dst := filepath.Join(unraidMirrorDir, base)
		if _, err := writeIfDifferent(h, dst, data, 0o644); err != nil {
			return fmt.Errorf("write %s: %w", dst, err)
		}
		return nil
	}
	mirrorRemove := func(base string) error {
		if !mirrorUnraid {
			return nil
		}
		dst := filepath.Join(unraidMirrorDir, base)
		if _, err := h.Lstat(dst); err == nil {
			if err := h.Remove(dst); err != nil {
				return fmt.Errorf("remove %s: %w", dst, err)
			}
		}
		return nil
	}

	content, extraWarns := buildRegistryModprobeContent(h, cfg, cards, p2pActive, otherDwordsCovered, externalPerDevFiles, externalGlobalNoHeadless)
	res.Warnings = append(res.Warnings, extraWarns...)

	registryConf := h.RootPath(strings.TrimPrefix(ModprobeRegistryPath, "/"))
	if content != "" {
		changed, err := writeIfDifferent(h, registryConf, []byte(content), 0o644)
		if err != nil {
			return fmt.Errorf("write %s: %w", registryConf, err)
		}
		if changed {
			res.Changed = append(res.Changed, ModprobeRegistryPath)
		}
		if err := mirrorWrite(filepath.Base(ModprobeRegistryPath), []byte(content)); err != nil {
			return err
		}
	} else {
		if _, err := h.Lstat(registryConf); err == nil {
			if err := h.Remove(registryConf); err != nil {
				return fmt.Errorf("remove %s: %w", registryConf, err)
			}
			res.Removed = append(res.Removed, ModprobeRegistryPath)
		}
		if err := mirrorRemove(filepath.Base(ModprobeRegistryPath)); err != nil {
			return err
		}
	}
	return nil
}

// SyncModprobe verifies and writes all geforce-sriov /etc/modprobe.d files:
//   - geforce-sriov-nvidia.conf   (NVreg_EnableGpuFirmware=0, plus NVreg_EnableResizableBar=1 when DC features or multi-GPU P2P is active, NVreg_RestrictProfilingToAdminUsers=0 when host CUDA or DC features are active, and uvm_disable_hmm=1 when host CUDA, host display, or multi-GPU P2P is active)
//   - geforce-sriov-registry.conf (Rm4598628=0xbf5ae9c6 + optional multi-GPU R580+/R620+ P2P dwords + optional RmEnableKvmVgpuMigration=0 + merged per-device dwords)
//   - geforce-sriov-autoload.conf (PCI class alias mask while any GPU is selected)
//
// Obs #1 fix: SyncModprobe runs unconditionally on BOTH full builds and the
// fast-path ("already prepared"), ensuring a missing/deleted modprobe.d file
// is always recreated.
func SyncModprobe(h sys.Host, cfg config.Config, cards ...CardInfo) (*ModprobeResult, error) {
	modprobeDir := h.RootPath(strings.TrimPrefix(ModprobeDir, "/"))
	if err := h.MkdirAll(modprobeDir, 0o755); err != nil {
		return nil, fmt.Errorf("create %s: %w", modprobeDir, err)
	}

	p2pActive := isModprobeP2PActive(h, cfg)
	res := &ModprobeResult{}
	otherDwordsCovered, mirrorUnraid, externalPerDevFiles, externalGlobalNoHeadless := scanOtherModprobeConfigs(h, modprobeDir, cfg, p2pActive, res)

	unraidMirrorDir := h.RootPath(strings.TrimPrefix(UnraidModprobeDir, "/"))
	mirrorWrite := func(base string, data []byte) error {
		if !mirrorUnraid {
			return nil
		}
		if err := h.MkdirAll(unraidMirrorDir, 0o755); err != nil {
			return fmt.Errorf("create %s: %w", unraidMirrorDir, err)
		}
		dst := filepath.Join(unraidMirrorDir, base)
		if _, err := writeIfDifferent(h, dst, data, 0o644); err != nil {
			return fmt.Errorf("write %s: %w", dst, err)
		}
		return nil
	}
	mirrorRemove := func(base string) error {
		if !mirrorUnraid {
			return nil
		}
		dst := filepath.Join(unraidMirrorDir, base)
		if _, err := h.Lstat(dst); err == nil {
			if err := h.Remove(dst); err != nil {
				return fmt.Errorf("remove %s: %w", dst, err)
			}
		}
		return nil
	}

	// 1. geforce-sriov-nvidia.conf (always ensured; fixes Obs #1).
	// Include NVreg_DynamicPowerManagement=0 when d3cold=off or any selected GPU
	// is a laptop GPU so NVIDIA runtime D3cold cannot reset SR-IOV state on idle.
	// Include NVreg_EnableResizableBar=1 for DC features / multi-GPU P2P so host PF BAR1 expands
	// automatically at probe when BIOS left it at 256 MiB, NVreg_RestrictProfilingToAdminUsers=0
	// for non-root host profiling when host CUDA or DC features are active, and defensive
	// uvm_disable_hmm=1 whenever host CUDA, host display, or multi-GPU P2P uses UVM.
	disableDPM := cfg.D3ColdOff || sys.IsPortableChassis(h)
	if !disableDPM {
		for _, c := range cards {
			if c.Device.Laptop && (len(cfg.BDFs) == 0 || cfg.HasCard(c.BDF)) {
				disableDPM = true
				break
			}
		}
	}
	nvidiaContent := NvidiaCPUModprobeLine
	if disableDPM {
		nvidiaContent += NvidiaDisableDPMLine
	}
	if cfg.DCUnlocks || p2pActive {
		nvidiaContent += NvidiaResizableBarLine
	}
	if cfg.HostCUDA || cfg.DCUnlocks {
		nvidiaContent += NvidiaUnprivilegedProfilingLine
	}
	if cfg.HostCUDA || cfg.KeepBootDisplay() || p2pActive {
		nvidiaContent += NvidiaUVMDisableHMMLine
	}
	isMIGForCard := func(pf devices.BDF) bool {
		if !cfg.MultiGPUP2PEnabled() {
			return false
		}
		if t := cfg.TypeFor(pf); t > 0 && IsVFTypeMIG(h, pf, devices.BDF{}, t) {
			return true
		}
		for _, t := range cfg.VFTypesFor(pf) {
			if t > 0 && IsVFTypeMIG(h, pf, devices.BDF{}, t) {
				return true
			}
		}
		return IsPFMIGEnabled(context.Background(), h, pf)
	}
	if defaultVGPUParams := cfg.FormatDefaultVGPUParamsWithMIG(isMIGForCard); defaultVGPUParams != "" {
		nvidiaContent += fmt.Sprintf("options nvidia_vgpu_vfio default_vgpu_params=\"%s\"\n", defaultVGPUParams)
	}
	nvidiaConf := h.RootPath(strings.TrimPrefix(ModprobeNvidiaPath, "/"))
	changed, err := writeIfDifferent(h, nvidiaConf, []byte(nvidiaContent), 0o644)
	if err != nil {
		return nil, fmt.Errorf("write %s: %w", nvidiaConf, err)
	}
	if changed {
		res.Changed = append(res.Changed, ModprobeNvidiaPath)
	}
	if err := mirrorWrite(filepath.Base(ModprobeNvidiaPath), []byte(nvidiaContent)); err != nil {
		return nil, err
	}

	// 2. geforce-sriov-registry.conf (always sets Rm4598628=0xbf5ae9c6 + optional P2P/live-migration dwords + merged per-device dwords).
	if err := syncRegistryModprobeFile(h, cfg, cards, p2pActive, otherDwordsCovered, mirrorUnraid, externalPerDevFiles, externalGlobalNoHeadless, res); err != nil {
		return nil, err
	}

	// 3. geforce-sriov-autoload.conf (block udev PCI class autoload while any card is selected).
	autoloadConf := h.RootPath(strings.TrimPrefix(ModprobeAutoloadPath, "/"))
	if len(cfg.BDFs) > 0 {
		changed, err := writeIfDifferent(h, autoloadConf, []byte(autoloadBlockContent), 0o644)
		if err != nil {
			return nil, fmt.Errorf("write %s: %w", autoloadConf, err)
		}
		if changed {
			res.Changed = append(res.Changed, ModprobeAutoloadPath)
		}
		if err := mirrorWrite(filepath.Base(ModprobeAutoloadPath), []byte(autoloadBlockContent)); err != nil {
			return nil, err
		}
	} else {
		if _, err := h.Lstat(autoloadConf); err == nil {
			if err := h.Remove(autoloadConf); err != nil {
				return nil, fmt.Errorf("remove %s: %w", autoloadConf, err)
			}
			res.Removed = append(res.Removed, ModprobeAutoloadPath)
		}
		if err := mirrorRemove(filepath.Base(ModprobeAutoloadPath)); err != nil {
			return nil, err
		}
	}

	// 4. geforce-sriov.conf (persist nvidia_modeset and nvidia_drm gpu_allow/modeset/fbdev
	//    so early module autoload never opens headless vGPU GPUs with an empty gpu_allow).
	displayConf := h.RootPath(strings.TrimPrefix(ModprobeDisplayPath, "/"))
	displayContent := FormatDisplayModprobeContent(h, cfg, cards)
	if displayContent != "" {
		changed, err := writeIfDifferent(h, displayConf, []byte(displayContent), 0o644)
		if err != nil {
			return nil, fmt.Errorf("write %s: %w", displayConf, err)
		}
		if changed {
			res.Changed = append(res.Changed, ModprobeDisplayPath)
		}
		if err := mirrorWrite(filepath.Base(ModprobeDisplayPath), []byte(displayContent)); err != nil {
			return nil, err
		}
	} else {
		if _, err := h.Lstat(displayConf); err == nil {
			if err := h.Remove(displayConf); err != nil {
				return nil, fmt.Errorf("remove %s: %w", displayConf, err)
			}
			res.Removed = append(res.Removed, ModprobeDisplayPath)
		}
		if err := mirrorRemove(filepath.Base(ModprobeDisplayPath)); err != nil {
			return nil, err
		}
	}

	return res, nil
}

// HasGPUGSPDisabled reports whether any /etc/modprobe.d/*.conf file configures
// NVreg_EnableGpuFirmware=0 (and none overrides it to 1).
func HasGPUGSPDisabled(h sys.Host) bool {
	modprobeDir := h.RootPath(strings.TrimPrefix(ModprobeDir, "/"))
	entries, err := h.ReadDir(modprobeDir)
	if err != nil {
		return false
	}
	names := make([]string, 0, len(entries))
	for _, de := range entries {
		if strings.HasSuffix(de.Name(), ".conf") {
			names = append(names, de.Name())
		}
	}
	sort.Strings(names)
	disabled := false
	for _, name := range names {
		data, err := h.ReadFile(filepath.Join(modprobeDir, name))
		if err != nil {
			continue
		}
		for _, raw := range strings.Split(string(data), "\n") {
			line := strings.TrimSpace(raw)
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			if strings.Contains(line, "NVreg_EnableGpuFirmware=0") {
				disabled = true
			}
			if strings.Contains(line, "NVreg_EnableGpuFirmware=1") {
				disabled = false
			}
		}
	}
	return disabled
}

func lineHasOptionKey(line, key string) bool {
	prefix := key + "="
	for _, tok := range strings.Fields(line) {
		if strings.HasPrefix(tok, prefix) {
			return true
		}
	}
	return false
}

func writeIfDifferent(h sys.Host, path string, want []byte, perm uint32) (bool, error) {
	if existing, err := h.ReadFile(path); err == nil && bytes.Equal(existing, want) {
		return false, nil
	}
	if err := h.AtomicWriteFile(path, want, fs.FileMode(perm)); err != nil {
		return false, err
	}
	return true, nil
}
