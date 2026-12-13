package devices

import (
	"fmt"
	"strings"
)

// MechMask is a bitmask of D194 per-card mechanisms (force.<addr>).
type MechMask uint8

const (
	MechLivepatch MechMask = 1 << iota // reveal hidden SR-IOV/ARI/MSI-X
	MechIdentity                       // rewrite PCI ID in nvidia-vgpud
	MechVFCount                        // raise standard-chain TotalVFs (Blackwell)
)

// Has reports whether all bits in bit are set in m.
func (m MechMask) Has(bit MechMask) bool {
	return m&bit == bit
}

// ParseMechs parses a comma-separated list of mechanism names
// ("livepatch", "identity", "vfcount"), each at most once.
// Mirrors gs_parse_mechs() in include/gs_devices.h.
func ParseMechs(s string) (MechMask, error) {
	if s == "" {
		return 0, fmt.Errorf("empty mechanism list (expected livepatch, identity, vfcount)")
	}
	parts := strings.Split(s, ",")
	var mask MechMask
	for _, p := range parts {
		if p == "" {
			return 0, fmt.Errorf("empty mechanism element in %q", s)
		}
		var bit MechMask
		switch p {
		case "livepatch":
			bit = MechLivepatch
		case "identity":
			bit = MechIdentity
		case "vfcount":
			bit = MechVFCount
		default:
			return 0, fmt.Errorf("unknown mechanism %q (expected livepatch, identity, vfcount)", p)
		}
		if mask&bit != 0 {
			return 0, fmt.Errorf("duplicate mechanism %q in %q", p, s)
		}
		mask |= bit
	}
	return mask, nil
}

// String formats MechMask as a canonical comma-separated list compatible with hook/gs_hook.c.
func (m MechMask) String() string {
	var parts []string
	if m.Has(MechLivepatch) {
		parts = append(parts, "livepatch")
	}
	if m.Has(MechIdentity) {
		parts = append(parts, "identity")
	}
	if m.Has(MechVFCount) {
		parts = append(parts, "vfcount")
	}
	return strings.Join(parts, ",")
}

// CardCaps describes observed hardware capabilities for one GPU PF.
type CardCaps struct {
	Device        Device
	ChainTotalVFs int  // sriov_totalvfs from standard PCI chain without livepatch (0 if absent)
	LiveTotalVFs  int  // current sriov_totalvfs
	ARICapable    bool // upstream port forwards ARI & card decodes ARI
	ARIActive     bool // Ampere/Ada hidden-cap card initialized via 3-slot ari_plm (standard-chain SR-IOV + ARI)
	SRIOVOffset   int  // First VF Offset (4 on Ada/Ampere, 2 on GB206)
	SRIOVStride   int  // VF Stride (typically 1)
	OccupiedFns   [4]uint64
}

// MechPlan captures D194 per-card mechanism eligibility and livepatch VF count.
type MechPlan struct {
	UseLivepatch bool // hidden caps needed or forced
	UseIdentity  bool // device != target.Device or forced
	UseVFCount   bool // standard chain TotalVFs < want (or forced; fixes B2!)
	LivepatchVFs int  // count passed to geforce_sriov module (1..32; fixes B2: 1 allowed!)
	MaxVFs       int  // hardware+geometry ceiling for this card
}

// PlanMechs computes D194 mechanism eligibility as a pure function of observed
// hardware capabilities, desired VF count, and force.<addr> overrides.
//
// B2 fix baked in:
//   - Allows vfcount for wantVFs = 1..32 (including wantVFs == 1, NOT < 2).
//   - Honors force.<addr>=vfcount unconditionally on standard-chain SR-IOV cards
//     even when ceiling <= hw_totalvfs < wantVFs or hw_totalvfs >= wantVFs.
func PlanMechs(caps CardCaps, wantVFs int, force MechMask) MechPlan {
	gen := caps.Device.Generation
	genCeiling := gen.VFCeiling()
	ariActive := gen.HiddenCaps() && caps.ARIActive && !force.Has(MechLivepatch)

	// 1. Livepatch (hidden capability reveal): applicable only on generations with hidden caps
	// when ARI has not been hardware-enabled (or when force.<addr>=livepatch explicitly requests fallback).
	useLivepatch := gen.HiddenCaps() && !ariActive && (caps.ChainTotalVFs == 0 || force.Has(MechLivepatch))

	// 2. Identity rewrite: needed when PCI device ID != generation's vGPU target, or forced.
	target := gen.Target()
	useIdentity := caps.Device.ID != target.Device || force.Has(MechIdentity)

	// 3. Hardware + geometry VF ceiling for this card.
	maxVFs := genCeiling
	if ariActive {
		fns := SlotFns
		maxVFs = VFsCeilingHidden
		if caps.ARICapable {
			fns = ARIFns
			maxVFs = VFsMax
		}
		if caps.SRIOVOffset > 0 {
			geomMax := MaxGeometryVFs(caps.SRIOVOffset, caps.SRIOVStride, FnMask(caps.OccupiedFns), fns, maxVFs)
			if geomMax < maxVFs {
				maxVFs = geomMax
			}
		}
	} else if gen.HiddenCaps() {
		raw := caps.ChainTotalVFs
		if raw == 0 {
			raw = caps.LiveTotalVFs
		}
		if raw == 0 {
			raw = int(caps.Device.TotalVFs)
		}
		if raw > 0 {
			maxVFs = VFCeiling(caps.Device, uint16(raw))
		}
		if caps.SRIOVOffset > 0 {
			geomMax := MaxGeometryVFs(caps.SRIOVOffset, caps.SRIOVStride, FnMask(caps.OccupiedFns), SlotFns, maxVFs)
			if geomMax < maxVFs {
				maxVFs = geomMax
			}
		}
	} else {
		fns := SlotFns
		if caps.ARICapable && gen.ARIDecoding() {
			fns = ARIFns
		}
		if caps.SRIOVOffset > 0 {
			geomMax := MaxGeometryVFs(caps.SRIOVOffset, caps.SRIOVStride, FnMask(caps.OccupiedFns), fns, maxVFs)
			if geomMax < maxVFs {
				maxVFs = geomMax
			}
		}
	}

	// Clamp requested count to [1, maxVFs] (and never above VFsMax).
	clampedWant := wantVFs
	if clampedWant < 1 {
		clampedWant = 1
	}
	if maxVFs > 0 && clampedWant > maxVFs {
		clampedWant = maxVFs
	}
	if clampedWant > VFsMax {
		clampedWant = VFsMax
	}

	// 4. VFCount (standard-chain TotalVFs raise): mutually exclusive with hidden-caps reveal.
	var useVFCount bool
	var livepatchVFs int
	if useLivepatch {
		livepatchVFs = clampedWant
	} else {
		hwTotal := caps.ChainTotalVFs
		if hwTotal == 0 && (!gen.HiddenCaps() || ariActive) {
			hwTotal = caps.LiveTotalVFs
		}
		if hwTotal == 0 && (ariActive || !gen.HiddenCaps()) {
			hwTotal = int(caps.Device.TotalVFs)
		}
		needsVFCount := hwTotal > 0 && hwTotal < clampedWant
		if needsVFCount || force.Has(MechVFCount) {
			useVFCount = true
			// B2 fix: allow 1..32 uniformly (including 1 and when ceiling <= hwTotal < wantVFs).
			livepatchVFs = clampedWant
		}
	}

	return MechPlan{
		UseLivepatch: useLivepatch,
		UseIdentity:  useIdentity,
		UseVFCount:   useVFCount,
		LivepatchVFs: livepatchVFs,
		MaxVFs:       maxVFs,
	}
}
