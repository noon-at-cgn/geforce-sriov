package config

import (
	"fmt"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/noon-at-cgn/geforce-sriov/internal/devices"
)

// Canonical host paths and limits shared across all geforce-sriov packages.
const (
	DefaultConfigPath       = "/etc/geforce-sriov/config"
	EnvConfigPath           = "GEFORCE_SRIOV_CONFIG"
	StateDir                = "/var/lib/geforce-sriov"
	RunDir                  = "/run/geforce-sriov"
	LockPath                = "/run/geforce-sriov/lock"
	ActivatingPath          = "/run/geforce-sriov/activating"
	TypeTableBootPath       = "/run/geforce-sriov/type-table-boot"
	VGPUDOKPath             = "/run/geforce-sriov/vgpud.ok"
	VGPUMgrPIDPath          = "/run/geforce-sriov/nvidia-vgpu-mgr.pid"
	DriverBuildPath         = "/var/lib/geforce-sriov/driver-build"
	DriverBuildsDir         = "/var/lib/geforce-sriov/driver-builds"
	StockDir                = "/var/lib/geforce-sriov/stock"
	InstalledFilesPath      = "/var/lib/geforce-sriov/installed-files"
	HostModulesManifestPath = "/var/lib/geforce-sriov/host-modules-manifest"
	PrepareAttemptPath      = "/var/lib/geforce-sriov/prepare-attempt"
	TypeTableXMLPath        = "/var/lib/geforce-sriov/vgpuConfig.xml"
	TypeTableRecordPath     = "/var/lib/geforce-sriov/type-table"
	VGPUDEnvPath            = "/var/lib/geforce-sriov/vgpud-type-table.env"
	VGPUDLaunchEnvPath      = "/var/lib/geforce-sriov/vgpud-launch.env"
	VMBackupsDir            = "/var/lib/geforce-sriov/vm-backups"
	InputsDir               = "/var/lib/geforce-sriov/inputs"
	BackupDir               = "/var/lib/geforce-sriov/backup"
	LibCUDAP2PBackupPath    = "/var/lib/geforce-sriov/libcuda-p2p-backup"
	KernelHookLogsDir       = "/var/lib/geforce-sriov/kernel-hook-logs"
	FormatVersionPath       = "/var/lib/geforce-sriov/format"
	SelectionPath           = "/var/lib/geforce-sriov/selection"
	StockVGPUConfigXML      = "/usr/share/nvidia/vgpu/vgpuConfig.xml"
	DefaultSRIOVTool        = "/usr/lib/nvidia/sriov-manage"
	DefaultStorage          = "local"
	MaxConfigBytes          = 65536
	MaxConfigKeys           = 512
)

// DriverBuildPathForKernel returns /var/lib/geforce-sriov/driver-builds/<kernel>.
func DriverBuildPathForKernel(kernel string) string {
	return filepath.Join(DriverBuildsDir, kernel)
}

// BuildRecord represents /var/lib/geforce-sriov/driver-build (and driver-builds/<kernel>).
// Backward-compatible with 0.5.1 and 0.6.0 key=value build records.
type BuildRecord struct {
	Kernel              string            `json:"kernel"`
	DriverVersion       string            `json:"driver_version"`
	ModuleSHA256        string            `json:"module_sha256"`
	ModuleBuildID       string            `json:"module_build_id"`
	StockSHA256         string            `json:"stock_sha256"`
	AdaPlacement        bool              `json:"ada_placement"`
	AdaSlot             bool              `json:"ada_slot"`
	VFCount             bool              `json:"vf_count"`
	VFCountCfg          bool              `json:"vf_count_cfg"`
	DisplayIdx39        bool              `json:"display_idx39"`
	LiveMigration       bool              `json:"live_migration"`
	DCUnlocks           bool              `json:"dc_unlocks"`
	BlackwellMIG        bool              `json:"blackwell_mig"`
	HetShortfall        bool              `json:"het_shortfall"`
	OpenCScheduler      bool              `json:"openc_scheduler"`
	P2P                 string            `json:"p2p,omitempty"`
	GrCaps              bool              `json:"gr_caps"`
	TypeTableRows       []string          `json:"type_table_rows,omitempty"`
	PatchsetSHA256      string            `json:"patchset_sha256"`
	PatchSpecHash       string            `json:"patch_spec_sha256,omitempty"`
	SourcePatchesSHA256 string            `json:"source_patches_sha256,omitempty"`
	ClientAccept        bool              `json:"client_accept"`
	ClientAcceptSkipped bool              `json:"client_accept_skipped,omitempty"`
	PluginPath          string            `json:"plugin_path,omitempty"`
	PluginSHA256        string            `json:"plugin_sha256,omitempty"`
	PluginStockSHA      string            `json:"plugin_stock_sha256,omitempty"`
	NVKMSVersion        string            `json:"nvkms_version,omitempty"`
	NVKMSPath           string            `json:"nvkms_path,omitempty"`
	LinuxPkgVersion     string            `json:"linux_pkg_version,omitempty"`
	LinuxPkgPath        string            `json:"linux_pkg_path,omitempty"`
	Extra               map[string]string `json:"extra,omitempty"`
}

// HasTypeTableRow reports whether row is listed in r.TypeTableRows.
func (r BuildRecord) HasTypeTableRow(row string) bool {
	for _, s := range r.TypeTableRows {
		if s == row {
			return true
		}
	}
	return false
}

func parseRecordBool(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

func formatRecordBool(b bool) string {
	if b {
		return "1"
	}
	return "0"
}

// filterRetiredTypeTableRows strips retired row names (such as type-group-seed,
// superseded by XML-level orphaned MIG pruning in typetable.go) so legacy
// driver-build and type-table records parse cleanly on upgrade.
func filterRetiredTypeTableRows(rows []string) []string {
	out := make([]string, 0, len(rows))
	for _, row := range rows {
		if row == "type-group-seed" {
			continue
		}
		out = append(out, row)
	}
	return out
}

// ParseBuildRecord parses a key=value driver-build record.
func ParseBuildRecord(data []byte) (BuildRecord, error) {
	r := BuildRecord{Extra: make(map[string]string)}
	sawVFCount := false
	for i, raw := range strings.Split(string(data), "\n") {
		line := strings.TrimSpace(strings.TrimSuffix(raw, "\r"))
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			return BuildRecord{}, fmt.Errorf("driver-build line %d: expected key=value", i+1)
		}
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		switch k {
		case "kernel":
			r.Kernel = v
		case "driver_version":
			r.DriverVersion = v
		case "module_sha256":
			r.ModuleSHA256 = v
		case "module_build_id":
			r.ModuleBuildID = v
		case "stock_sha256":
			r.StockSHA256 = v
		case "ada_placement":
			r.AdaPlacement = parseRecordBool(v)
		case "ada_slot":
			r.AdaSlot = parseRecordBool(v)
		case "vf_count":
			r.VFCount = parseRecordBool(v)
			sawVFCount = true
		case "vf_count_cfg":
			r.VFCountCfg = parseRecordBool(v)
		case "display_idx39":
			r.DisplayIdx39 = parseRecordBool(v)
		case "live_migration":
			r.LiveMigration = parseRecordBool(v)
		case "dc_unlocks":
			r.DCUnlocks = parseRecordBool(v)
		case "blackwell_mig":
			r.BlackwellMIG = parseRecordBool(v)
		case "het_shortfall":
			r.HetShortfall = parseRecordBool(v)
		case "openc_scheduler":
			r.OpenCScheduler = parseRecordBool(v)
		case "p2p":
			if norm, err := NormalizeP2P(v); err == nil {
				r.P2P = norm
			} else {
				r.P2P = strings.ToLower(v)
			}
		case "gr_caps":
			r.GrCaps = parseRecordBool(v)
		case "type_table_rows":
			r.TypeTableRows = filterRetiredTypeTableRows(strings.Fields(v))
		case "blackwell_vfcount", "type_group_seed":
			// Retired in 0.6.0 (blackwell_vfcount replaced by geforce_sriov.ko
			// pci_read_config_dword livepatch hook; type-group-seed superseded by
			// XML-level orphaned MIG pruning in typetable.go); ignore legacy lines
			// so existing driver-build records parse cleanly on upgrade.
		case "patchset_sha256":
			r.PatchsetSHA256 = v
		case "patch_spec_sha256":
			r.PatchSpecHash = v
		case "source_patches_sha256":
			r.SourcePatchesSHA256 = v
		case "client_accept":
			r.ClientAccept = parseRecordBool(v)
		case "client_accept_skipped":
			r.ClientAcceptSkipped = parseRecordBool(v)
		case "plugin_path":
			r.PluginPath = v
		case "plugin_sha256":
			r.PluginSHA256 = v
		case "plugin_stock_sha256":
			r.PluginStockSHA = v
		case "nvkms_version":
			r.NVKMSVersion = v
		case "nvkms_path":
			r.NVKMSPath = v
		case "linux_pkg_version":
			r.LinuxPkgVersion = v
		case "linux_pkg_path":
			r.LinuxPkgPath = v
		default:
			r.Extra[k] = v
		}
	}
	if !sawVFCount && r.DriverVersion != "" {
		// Older build records applied vf-count unconditionally.
		r.VFCount = true
	}
	if r.P2P == "" {
		r.P2P = P2POff
	}
	if len(r.Extra) == 0 {
		r.Extra = nil
	}
	return r, nil
}

// FormatBuildRecord serializes BuildRecord in deterministic key=value format.
func FormatBuildRecord(r BuildRecord) []byte {
	var b strings.Builder
	writeKV := func(k, v string) {
		b.WriteString(k)
		b.WriteByte('=')
		b.WriteString(v)
		b.WriteByte('\n')
	}
	writeKV("kernel", r.Kernel)
	writeKV("driver_version", r.DriverVersion)
	writeKV("module_sha256", r.ModuleSHA256)
	writeKV("module_build_id", r.ModuleBuildID)
	writeKV("stock_sha256", r.StockSHA256)
	writeKV("ada_placement", formatRecordBool(r.AdaPlacement))
	writeKV("ada_slot", formatRecordBool(r.AdaSlot))
	writeKV("vf_count", formatRecordBool(r.VFCount))
	writeKV("vf_count_cfg", formatRecordBool(r.VFCountCfg))
	writeKV("display_idx39", formatRecordBool(r.DisplayIdx39))
	writeKV("live_migration", formatRecordBool(r.LiveMigration))
	writeKV("dc_unlocks", formatRecordBool(r.DCUnlocks))
	writeKV("blackwell_mig", formatRecordBool(r.BlackwellMIG))
	writeKV("het_shortfall", formatRecordBool(r.HetShortfall))
	writeKV("openc_scheduler", formatRecordBool(r.OpenCScheduler))
	p2p := r.P2P
	if p2p == "" {
		p2p = P2POff
	}
	writeKV("p2p", p2p)
	writeKV("gr_caps", formatRecordBool(r.GrCaps))
	writeKV("type_table_rows", strings.Join(r.TypeTableRows, " "))
	writeKV("patchset_sha256", r.PatchsetSHA256)
	if r.PatchSpecHash != "" {
		writeKV("patch_spec_sha256", r.PatchSpecHash)
	}
	if r.SourcePatchesSHA256 != "" {
		writeKV("source_patches_sha256", r.SourcePatchesSHA256)
	}
	writeKV("client_accept", formatRecordBool(r.ClientAccept))
	if r.ClientAcceptSkipped {
		writeKV("client_accept_skipped", "1")
	}
	if r.PluginPath != "" {
		writeKV("plugin_path", r.PluginPath)
	}
	if r.PluginSHA256 != "" {
		writeKV("plugin_sha256", r.PluginSHA256)
	}
	if r.PluginStockSHA != "" {
		writeKV("plugin_stock_sha256", r.PluginStockSHA)
	}
	if r.NVKMSVersion != "" {
		writeKV("nvkms_version", r.NVKMSVersion)
	}
	if r.NVKMSPath != "" {
		writeKV("nvkms_path", r.NVKMSPath)
	}
	if r.LinuxPkgVersion != "" {
		writeKV("linux_pkg_version", r.LinuxPkgVersion)
	}
	if r.LinuxPkgPath != "" {
		writeKV("linux_pkg_path", r.LinuxPkgPath)
	}
	if len(r.Extra) > 0 {
		keys := make([]string, 0, len(r.Extra))
		for k := range r.Extra {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			writeKV(k, r.Extra[k])
		}
	}
	return []byte(b.String())
}

// ManifestEntry records one owned file and its SHA-256 digest in installed-files.
type ManifestEntry struct {
	SHA256 string `json:"sha256"`
	Path   string `json:"path"`
}

// Manifest tracks files installed by geforce-sriov (/var/lib/geforce-sriov/installed-files).
type Manifest struct {
	Entries []ManifestEntry `json:"entries"`
}

// ParseManifest parses "<sha256> <path>" (or sha256sum "<sha256>  <path>") lines.
func ParseManifest(data []byte) (Manifest, error) {
	var m Manifest
	for i, raw := range strings.Split(string(data), "\n") {
		line := strings.TrimSpace(strings.TrimSuffix(raw, "\r"))
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		sp := strings.IndexAny(line, " \t")
		if sp <= 0 {
			return Manifest{}, fmt.Errorf("installed-files line %d: expected '<sha256> <path>'", i+1)
		}
		sum := line[:sp]
		p := strings.TrimLeft(line[sp:], " \t")
		if p == "" {
			return Manifest{}, fmt.Errorf("installed-files line %d: empty path", i+1)
		}
		m.Entries = append(m.Entries, ManifestEntry{SHA256: sum, Path: p})
	}
	return m, nil
}

// FormatManifest serializes Manifest sorted deterministically by Path.
func FormatManifest(m Manifest) []byte {
	sorted := append([]ManifestEntry(nil), m.Entries...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Path < sorted[j].Path })
	var b strings.Builder
	for _, e := range sorted {
		b.WriteString(e.SHA256)
		b.WriteByte(' ')
		b.WriteString(e.Path)
		b.WriteByte('\n')
	}
	return []byte(b.String())
}

// Set adds or updates the SHA-256 digest recorded for path.
func (m *Manifest) Set(path, sha256Hex string) {
	for i := range m.Entries {
		if m.Entries[i].Path == path {
			m.Entries[i].SHA256 = sha256Hex
			return
		}
	}
	m.Entries = append(m.Entries, ManifestEntry{SHA256: sha256Hex, Path: path})
}

// Remove deletes path from the manifest if present.
func (m *Manifest) Remove(path string) {
	for i := range m.Entries {
		if m.Entries[i].Path == path {
			m.Entries = append(m.Entries[:i], m.Entries[i+1:]...)
			return
		}
	}
}

// Lookup returns the recorded SHA-256 for path, if tracked.
func (m Manifest) Lookup(path string) (string, bool) {
	for _, e := range m.Entries {
		if e.Path == path {
			return e.SHA256, true
		}
	}
	return "", false
}

// TypeTableRecord records the provenance of /var/lib/geforce-sriov/vgpuConfig.xml
// in /var/lib/geforce-sriov/type-table.
type TypeTableRecord struct {
	DriverVersion string                 `json:"driver_version"`
	SourceSHA256  string                 `json:"source_sha256"`
	OutputSHA256  string                 `json:"output_sha256"`
	TypeTableRows []string               `json:"type_table_rows,omitempty"`
	CardMemoryGiB map[devices.BDF]int    `json:"card_memory_gib,omitempty"`
	CardSubsystem map[devices.BDF]uint16 `json:"card_subsystem,omitempty"`
	Extra         map[string]string      `json:"extra,omitempty"`
}

// ParseTypeTableRecord parses a key=value type-table record.
func ParseTypeTableRecord(data []byte) (TypeTableRecord, error) {
	r := TypeTableRecord{
		CardMemoryGiB: make(map[devices.BDF]int),
		CardSubsystem: make(map[devices.BDF]uint16),
		Extra:         make(map[string]string),
	}
	for i, raw := range strings.Split(string(data), "\n") {
		line := strings.TrimSpace(strings.TrimSuffix(raw, "\r"))
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			return TypeTableRecord{}, fmt.Errorf("type-table line %d: expected key=value", i+1)
		}
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		switch {
		case k == "driver_version":
			r.DriverVersion = v
		case k == "source_sha256":
			r.SourceSHA256 = v
		case k == "output_sha256":
			r.OutputSHA256 = v
		case k == "type_table_rows":
			r.TypeTableRows = filterRetiredTypeTableRows(strings.Fields(v))
		case strings.HasPrefix(k, "memory_gib."):
			bdf, err := devices.ParsePF(strings.TrimPrefix(k, "memory_gib."))
			if err != nil {
				return TypeTableRecord{}, fmt.Errorf("type-table line %d: %w", i+1, err)
			}
			n, err := strconv.Atoi(v)
			if err != nil {
				return TypeTableRecord{}, fmt.Errorf("type-table line %d: bad memory_gib %q", i+1, v)
			}
			r.CardMemoryGiB[bdf] = n
		case strings.HasPrefix(k, "subsystem."):
			bdf, err := devices.ParsePF(strings.TrimPrefix(k, "subsystem."))
			if err != nil {
				return TypeTableRecord{}, fmt.Errorf("type-table line %d: %w", i+1, err)
			}
			n, err := strconv.ParseUint(v, 0, 16)
			if err != nil {
				return TypeTableRecord{}, fmt.Errorf("type-table line %d: bad subsystem %q", i+1, v)
			}
			r.CardSubsystem[bdf] = uint16(n)
		default:
			r.Extra[k] = v
		}
	}
	if len(r.Extra) == 0 {
		r.Extra = nil
	}
	return r, nil
}

// FormatTypeTableRecord serializes TypeTableRecord in deterministic key=value format.
func FormatTypeTableRecord(r TypeTableRecord) []byte {
	var b strings.Builder
	writeKV := func(k, v string) {
		b.WriteString(k)
		b.WriteByte('=')
		b.WriteString(v)
		b.WriteByte('\n')
	}
	if r.DriverVersion != "" {
		writeKV("driver_version", r.DriverVersion)
	}
	if r.SourceSHA256 != "" {
		writeKV("source_sha256", r.SourceSHA256)
	}
	if r.OutputSHA256 != "" {
		writeKV("output_sha256", r.OutputSHA256)
	}
	if len(r.TypeTableRows) > 0 {
		writeKV("type_table_rows", strings.Join(r.TypeTableRows, " "))
	}

	memCards := make([]devices.BDF, 0, len(r.CardMemoryGiB))
	for c := range r.CardMemoryGiB {
		memCards = append(memCards, c)
	}
	sort.Slice(memCards, func(i, j int) bool { return memCards[i].Compare(memCards[j]) < 0 })
	for _, c := range memCards {
		writeKV("memory_gib."+c.String(), strconv.Itoa(r.CardMemoryGiB[c]))
	}

	subCards := make([]devices.BDF, 0, len(r.CardSubsystem))
	for c := range r.CardSubsystem {
		subCards = append(subCards, c)
	}
	sort.Slice(subCards, func(i, j int) bool { return subCards[i].Compare(subCards[j]) < 0 })
	for _, c := range subCards {
		writeKV("subsystem."+c.String(), fmt.Sprintf("0x%04x", r.CardSubsystem[c]))
	}

	if len(r.Extra) > 0 {
		keys := make([]string, 0, len(r.Extra))
		for k := range r.Extra {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			writeKV(k, r.Extra[k])
		}
	}
	return []byte(b.String())
}

// PrepareAttempt represents the activation lock file /var/lib/geforce-sriov/prepare-attempt.
type PrepareAttempt struct {
	BootID string `json:"boot_id"`
	Reason string `json:"reason"`
}

// ParsePrepareAttempt parses both 0.6.0 key=value and legacy single-line prepare-attempt files.
func ParsePrepareAttempt(data []byte) PrepareAttempt {
	var p PrepareAttempt
	text := strings.TrimSpace(string(data))
	if text == "" {
		return p
	}
	hasKV := false
	for _, raw := range strings.Split(text, "\n") {
		line := strings.TrimSpace(strings.TrimSuffix(raw, "\r"))
		if k, v, ok := strings.Cut(line, "="); ok {
			switch strings.TrimSpace(k) {
			case "boot_id":
				p.BootID = strings.TrimSpace(v)
				hasKV = true
			case "reason":
				p.Reason = strings.TrimSpace(v)
				hasKV = true
			}
		}
	}
	if !hasKV {
		p.Reason = text
	}
	return p
}

// FormatPrepareAttempt serializes PrepareAttempt as key=value.
func FormatPrepareAttempt(p PrepareAttempt) []byte {
	return []byte(fmt.Sprintf("boot_id=%s\nreason=%s\n", p.BootID, p.Reason))
}

// PLMPinnedReasonPrefix marks a prepare-attempt lock written when
// geforce_sriov_plm remains pinned in the kernel (unquiesced firmware/DMA).
// Such locks require a cold power cycle and cannot be safely bypassed with
// --clear-lock or --force.
const PLMPinnedReasonPrefix = "plm-pinned:"

// IsPLMPinnedReason reports whether a prepare-attempt reason records a
// kernel-pinned geforce_sriov_plm module.
func IsPLMPinnedReason(reason string) bool {
	return strings.HasPrefix(strings.TrimSpace(reason), PLMPinnedReasonPrefix)
}
