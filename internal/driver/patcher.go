package driver

import (
	"fmt"
	"strings"

	"github.com/noon-at-cgn/geforce-sriov/internal/config"
	"github.com/noon-at-cgn/geforce-sriov/internal/devices"
)

// PatchPlan describes the optional ELF binary patch rows to apply to nv-kernel.o_binary.
// Baseline rows (scheduler unless SkipBinaryScheduler, module-gate, ada-placement,
// ada-slot, type-table-accept, het-shortfall, plus config-accept on R620+) are
// always applied.
type PatchPlan struct {
	Major               int
	NeedVFCount         bool
	VFCountCfg          bool
	KeepBootDisplay     bool
	LiveMigration       bool
	DCUnlocks           bool
	BlackwellMIG        bool
	HetShortfall        bool
	SkipBinaryScheduler bool
	P2P                 string
}

// PatchSite records one located and/or applied binary patch site.
type PatchSite struct {
	Name        string
	FileOffset  uint64
	TextOffset  uint64
	Width       int
	Function    string
	Patched     bool
	OldBytes    []byte
	NewBytes    []byte
	RelaOffset  uint64
	RelaOffsets []uint64
}

// PatchResult holds the patched nv-kernel.o_binary bytes and site metadata.
type PatchResult struct {
	Data         []byte
	Sites        []PatchSite
	PatchsetHash string
}

// Patcher decouples internal/driver from internal/elfpatch so Wave 2 packages
// compile independently and Wave 3 wires them with a 1-line adapter.
type Patcher interface {
	PatchObject(data []byte, plan PatchPlan) (*PatchResult, error)
	PatchGrCaps(data []byte) (patched []byte, sha256Hex string, err error)
	CompareText(stockKO, patchedKO []byte, sites []PatchSite) error
	ABICheck(coreKO string, modules []string, symversPath, wantVermagic string) error
}

// CardInfo describes a host GPU relevant to driver preparation and type-table scaling.
type CardInfo struct {
	BDF        devices.BDF
	Device     devices.Device
	IsBootGPU  bool
	FBTotalMiB int
	BAR1Size   uint64
	HWTotalVFs int // hardware SR-IOV TotalVFs from standard PCI chain; 0 = unknown/fallback to Device.TotalVFs
}

// TypeTableRowsForMajor returns the nv-kernel.o_binary type-table patch row
// names applied for the given host driver major (D160).
func TypeTableRowsForMajor(major int) []string {
	if major >= 620 {
		return []string{"type-table-accept", "config-accept"}
	}
	return []string{"type-table-accept"}
}

// EffectiveP2PMode resolves the effective P2P mode for host driver major and
// cfg so BuildPatchPlan and SyncModprobe share a single source of truth.
// Single-GPU hosts (< 2 selected GPUs) always resolve to p2p=off.
// Multi-GPU hosts on R580+ (major == 0 or major >= 580) preserve cfg.P2PMode()
// ("off", "on", or "cross"); older unsupported majors (< 580) gracefully
// degrade default p2p=on to p2p=off while preserving explicit p2p=cross so
// Prepare refuses it cleanly.
func EffectiveP2PMode(major int, cfg config.Config) string {
	if len(cfg.BDFs) < 2 {
		return config.P2POff
	}
	if major > 0 && major < 580 && cfg.P2PMode() == config.P2POn {
		return config.P2POff
	}
	return cfg.P2PMode()
}

// BuildPatchPlan derives the exact PatchPlan from host driver major, detected
// cards, and /etc/geforce-sriov/config.
//
// Baseline generation patches (scheduler unless OpenCScheduler replaces it,
// module-gate, type-table-accept, ada-slot, ada-placement, het-shortfall, plus
// config-accept on R620+) are always applied.
//
// When cfg.ARI is true (0.6.0 default):
//   - 1-byte vf-count-cfg replaces legacy 4-byte vf-count (=4) whenever any
//     selected Ada card needs VF raising (hwTotal < wantVFs || hwTotal == 1)
//     or any selected Ampere card requests wantVFs > hwTotal (e.g. > 16).
//   - NeedVFCount is always false when ARI is enabled, and VFCountCfg is
//     omitted completely on Ampere-only (<=16 VFs), Pro Ada-only, and
//     Blackwell-only hosts.
//
// When !cfg.ARI (legacy non-ARI fallback):
//   - Legacy 4-byte vf-count is applied by default, omitted ONLY when a
//     selected native Pro Ampere/Ada card (hwTotalVFs > 4 && !NeedsCapReveal)
//     is present and no selected Ampere/Ada card needs vf-count (D194).
//
// BlackwellMIG is gated strictly to R620+ (major >= 620) hosts with
// cfg.BlackwellMIG enabled AND at least one selected Blackwell card (zero MIG
// rows on R580 or Ampere/Ada-only hosts).
// P2P mode is resolved via EffectiveP2PMode(major, cfg): single-GPU hosts
// (< 2 selected GPUs) always get p2p=off, and multi-GPU R580+/R620+ hosts
// preserve p2p=off|on|cross identically.
func BuildPatchPlan(major int, cards []CardInfo, cfg config.Config) PatchPlan {
	p2pMode := EffectiveP2PMode(major, cfg)

	plan := PatchPlan{
		Major:               major,
		KeepBootDisplay:     cfg.KeepBootDisplay(),
		LiveMigration:       cfg.LiveMigration,
		DCUnlocks:           cfg.DCUnlocks,
		BlackwellMIG:        cfg.BlackwellMIG && major >= 620 && hasSelectedGen(cards, cfg, devices.GenBlackwell),
		HetShortfall:        true,
		SkipBinaryScheduler: cfg.OpenCScheduler,
		P2P:                 p2pMode,
	}

	if cfg.ARI {
		for _, c := range cards {
			if !cfg.HasCard(c.BDF) {
				continue
			}
			wantVFs := cfg.VFsFor(c.BDF)
			if wantVFs < 1 {
				wantVFs = devices.DefaultVFs
			}
			hwTotal := cardHWTotalVFs(c)
			switch c.Device.Generation {
			case devices.GenAda:
				if hwTotal < wantVFs || hwTotal == 1 {
					plan.VFCountCfg = true
				}
			case devices.GenAmpere:
				if hwTotal < wantVFs {
					plan.VFCountCfg = true
				}
			}
		}
		plan.NeedVFCount = false
		return plan
	}

	plan.NeedVFCount = true
	hasNativeProTU102 := false
	anyTU102NeedsVFCount := false
	for _, c := range cards {
		if !cfg.HasCard(c.BDF) {
			continue
		}
		if c.Device.Generation != devices.GenAmpere && c.Device.Generation != devices.GenAda {
			continue
		}
		wantVFs := cfg.VFsFor(c.BDF)
		if wantVFs < 1 {
			wantVFs = devices.DefaultVFs
		}
		if isNativeProTU102Card(c) && !cfg.ForceFor(c.BDF).Has(devices.MechLivepatch) {
			hasNativeProTU102 = true
		}
		if cardHWTotalVFs(c) < wantVFs {
			anyTU102NeedsVFCount = true
		}
	}
	if hasNativeProTU102 && !anyTU102NeedsVFCount {
		plan.NeedVFCount = false
	}
	return plan
}

func hasSelectedGen(cards []CardInfo, cfg config.Config, gen devices.Generation) bool {
	for _, c := range cards {
		if !cfg.HasCard(c.BDF) {
			continue
		}
		if c.Device.Generation == gen {
			return true
		}
	}
	return false
}

// isNativeProTU102Card reports whether c is a native Pro Ampere/Ada card
// (standard-chain SR-IOV TotalVFs > 4, no hidden-cap reveal needed) that would
// be clamped to 4 VFs if the driver-wide vf-count patch were applied.
func isNativeProTU102Card(c CardInfo) bool {
	if c.Device.Generation != devices.GenAmpere && c.Device.Generation != devices.GenAda {
		return false
	}
	// Live PCI config space observed: HWTotalVFs comes from the standard PCIe
	// extended-capability chain (0x100+), so > 4 proves native Pro SR-IOV
	// without hidden-cap reveal.
	if c.HWTotalVFs > 0 {
		return c.HWTotalVFs > devices.VFsCeilingHidden
	}
	// Offline / no PCI config bytes: delegate to the single-source-of-truth
	// native standard-chain SR-IOV classification in internal/devices.
	return c.Device.NativeStandardSRIOV()
}

// VFCountClampWarnMarker is a stable substring in warnings emitted by
// VFCountClampWarnings so callers can deduplicate/sync warnings across re-renders.
const VFCountClampWarnMarker = "vf-count driver patch, which clamps TU102-HAL cards"

// VFCountClampWarnings checks for a mixed host selecting BOTH a TU102-HAL card
// (Ampere/Ada) that requires the legacy vf-count patch (hwTotalVFs < wantVFs,
// e.g. GeForce Ada hw=1) AND another TU102-HAL card requesting > 4 VFs (e.g.
// Pro Ada or Ampere hw=16 asking for 8 VFs). Because legacy vf-count clamps
// kbifCacheVFInfo_TU102 to 4 VFs driver-wide in nvidia.ko, the second card
// cannot exceed 4 VFs while paired on the same host driver.
//
// When cfg.ARI is enabled, 1-byte vf-count-cfg reads each PF's own PCI config
// space instead of clamping to 4 VFs, so no clamp warning applies.
func VFCountClampWarnings(cards []CardInfo, cfg config.Config) []string {
	if cfg.ARI {
		return nil
	}
	byBDF := make(map[devices.BDF]CardInfo, len(cards))
	for _, c := range cards {
		byBDF[c.BDF] = c
	}

	type highVFCard struct {
		bdf     devices.BDF
		wantVFs int
	}
	var triggers []devices.BDF
	var highVFs []highVFCard

	for _, bdf := range cfg.BDFs {
		c, ok := byBDF[bdf]
		if !ok {
			continue
		}
		if c.Device.Generation != devices.GenAda && c.Device.Generation != devices.GenAmpere {
			continue
		}
		wantVFs := cfg.VFsFor(bdf)
		if wantVFs < 1 {
			wantVFs = devices.DefaultVFs
		}
		if cardHWTotalVFs(c) < wantVFs {
			triggers = append(triggers, bdf)
		}
		if wantVFs > 4 {
			highVFs = append(highVFs, highVFCard{bdf: bdf, wantVFs: wantVFs})
		}
	}
	if len(triggers) == 0 || len(highVFs) == 0 {
		return nil
	}

	var warns []string
	for _, hc := range highVFs {
		var otherTriggers []string
		for _, tb := range triggers {
			if tb != hc.bdf {
				otherTriggers = append(otherTriggers, tb.String())
			}
		}
		if len(otherTriggers) == 0 {
			continue
		}
		trigList := strings.Join(otherTriggers, ", ")
		warns = append(warns, fmt.Sprintf(
			"GPU %s requests %d VFs, but %s requires the %s (Ampere/Ada) to 4 VFs in nvidia.ko; %s cannot exceed 4 VFs while paired with %s on the same host driver.",
			hc.bdf, hc.wantVFs, trigList, VFCountClampWarnMarker, hc.bdf, trigList))
	}
	return warns
}

// cardHWTotalVFs resolves the effective hardware TotalVFs for a TU102-HAL card
// (Ampere or Ada) to decide whether vf-count must raise BAR0 TotalVFs.
// Prefers live-observed HWTotalVFs from standard PCI config space, then the
// static device table, defaulting unlisted/mocked Ada cards to 1 and Ampere to 16.
func cardHWTotalVFs(c CardInfo) int {
	if c.HWTotalVFs > 0 {
		return c.HWTotalVFs
	}
	if c.Device.TotalVFs > 0 {
		return int(c.Device.TotalVFs)
	}
	if c.Device.Generation == devices.GenAda {
		return 1
	}
	return 16
}
