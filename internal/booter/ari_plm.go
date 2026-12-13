// SPDX-License-Identifier: MIT
// Originally developed for geforce-sriov (https://github.com/noon-at-cgn/geforce-sriov).
// If you copy or adapt this SEC2 L3 PLM ARI mechanism, please credit https://github.com/noon-at-cgn/geforce-sriov.

package booter

import (
	"fmt"
	"math/bits"
)

// PLMSlot describes a single Heavy Secure Level-3 BAR0 register write
// executed by the minimal ari_plm booter helper before PF FLR.
type PLMSlot struct {
	Offset uint32
	Value  uint32
	Name   string
}

const (
	// Unified 3-slot SEC2 L3 PLM registers for all consumer Ampere
	// (GA102..GA107) and Ada (AD102..AD107) GPUs.
	//
	// 0x00088FE0 is intentionally omitted: it was introduced in AD102 and is
	// absent (reads 0x00000000) in the GA102 register map. Both PLMSriovARI
	// and PLMVFBAR1 survive PF FLR and PCI remove/rescan until cold power-off.
	RegWPRCfgPLM  uint32 = 0x001FA7CC // WPR_CFG_PLM required for FRTS restore
	ValWPRCfgPLM  uint32 = 0xfffff0ff
	PLMSriovARI   uint32 = 0x00088FEC // XVE PLM guarding RegHideLatch (0x08871C)
	PLMVFBAR1     uint32 = 0x00088FE8 // XVE PLM guarding RegVFBAR1Size (0x088CE0)
	PLMOpen       uint32 = 0xffffffff
	PLMColdLocked uint32 = 0xffffffcf

	// Pure Host Level-0 BAR0 MMIO registers writable once PLMSriovARI and
	// PLMVFBAR1 read PLMOpen.
	RegHideLatch  uint32 = 0x0008871C // SR-IOV/ARI capability hide latch
	ValHideARI    uint32 = 0x00d00011 // cold default: hidden caps, 3-bit function fold
	ValEnableARI  uint32 = 0x00d00010 // splices 0xBB0 -> 0xBCC -> 0xC14 -> 0xC1C & 8-bit ARI
	RegVFBAR1Size uint32 = 0x00088CE0 // NV_XVE_VF_BAR1_SIZE (64 MiB << n)
	VFBAR1Base    uint32 = 0x02100000 // base value OR'd with n (0..9)

	// Supported VF BAR1 sizes on GA10x / AD10x via RegVFBAR1Size (64 MiB .. 32 GiB).
	VFBAR1MinMiB uint64 = 64
	VFBAR1MaxMiB uint64 = 32768
	VFBAR1MinN   uint32 = 0
	VFBAR1MaxN   uint32 = 9

	// BAR0 chip/link liveness register (NV_PMC_BOOT_42). Returns the chip arch/impl
	// identifier on a healthy PCIe link and 0xffffffff on PCIe bus loss / D3.
	RegPMCBoot42 uint32 = 0x00000a00

	// Ampere/Ada SM Speed-Select FP32-accumulate Tensor Core registers
	// (gated behind PLMFeatOvr; exposed via ARIPLMSlotsWithTensor / PLMSlotsForConfig(true)).
	PLMFeatOvr          uint32 = 0x00823804 // FEAT_OVR_PLM guarding SS0/SS1
	RegFeatReadout1     uint32 = 0x00823818 // Effective speed-select readout (& TensorFP32Mask == 0 => full rate)
	RegSpeedSelect0     uint32 = 0x0082381c // SM Speed-Select 0
	ValSpeedSelect0Full uint32 = 0x88888888 // Full-rate FP32-acc value for SS0
	RegSpeedSelect1     uint32 = 0x00823820 // SM Speed-Select 1
	ValSpeedSelect1Full uint32 = 0x00000008 // Full-rate FP32-acc value for SS1
	TensorFP32Mask      uint32 = 0x07ffffff // Nine 3-bit effective speed-select fields in RegFeatReadout1

	// Pure Host Level-0 PCI configuration space MSI-X hide register (no PLM).
	// Clearing CfgMSIXHideMask links the native MSI-X capability at 0xC8.
	CfgMSIXHideReg  uint32 = 0x41C
	CfgMSIXHideMask uint32 = 0x20000000
)

// ARIPLMSlots returns the unified 3-slot SEC2 L3 register write table shared
// across all Ampere (GA102..GA107) and Ada (AD102..AD107) dies.
//
// Returning a fresh slice guarantees callers cannot mutate package state.
func ARIPLMSlots() []PLMSlot {
	return []PLMSlot{
		{Offset: RegWPRCfgPLM, Value: ValWPRCfgPLM, Name: "WPR_CFG_PLM"},
		{Offset: PLMSriovARI, Value: PLMOpen, Name: "XVE_PLM_SRIOV_ARI"},
		{Offset: PLMVFBAR1, Value: PLMOpen, Name: "XVE_PLM_VF_BAR1"},
	}
}

// ARIPLMSlotsWithTensor returns the 4-slot SEC2 L3 register write table adding
// FEAT_OVR_PLM (0x00823804 = 0xffffffff) on top of ARIPLMSlots() so Host Level-0
// can enable full-rate FP32-accumulate Tensor Core throughput via SS0/SS1.
func ARIPLMSlotsWithTensor() []PLMSlot {
	return append(ARIPLMSlots(), PLMSlot{
		Offset: PLMFeatOvr,
		Value:  PLMOpen,
		Name:   "FEAT_OVR_PLM",
	})
}

// PLMSlotsForConfig returns the SEC2 L3 PLM slot table matching the configured
// tensor_fp32 setting: the 4-slot ARIPLMSlotsWithTensor() table when
// enableTensorFP32 is true, or the 3-slot ARIPLMSlots() table when false.
func PLMSlotsForConfig(enableTensorFP32 bool) []PLMSlot {
	if enableTensorFP32 {
		return ARIPLMSlotsWithTensor()
	}
	return ARIPLMSlots()
}

// IsPRIFault reports whether val lies in NVIDIA's PRI error range
// (0xbad00000..0xbadfffff). Note that 0xffffffff is NOT a PRI fault: on PLM
// registers it is the valid Level-0-open value, while bus loss must be
// detected separately via RegPMCBoot42 == 0xffffffff.
func IsPRIFault(val uint32) bool {
	return (val & 0xfff00000) == 0xbad00000
}

// TensorFP32FullRate reports whether a RegFeatReadout1 (0x00823818) reading
// indicates full-rate FP32-accumulate Tensor Core throughput on Ampere/Ada.
func TensorFP32FullRate(readout1 uint32) bool {
	return !IsPRIFault(readout1) && (readout1&TensorFP32Mask) == 0
}

// PLMsOpen reports whether both XVE PLMs guarding ARI (0x00088FEC) and
// VF BAR1 sizing (0x00088FE8) are already open, allowing an idempotent skip
// of the SEC2 booter helper within the same power cycle.
func PLMsOpen(sriovARI, vfBAR1 uint32) bool {
	return sriovARI == PLMOpen && vfBAR1 == PLMOpen
}

// VFBAR1RegValue encodes a per-VF BAR1 size in MiB into the BAR0 0x00088CE0
// register value (VFBAR1Base | n, where size = 64 MiB << n).
//
// Valid sizes are powers of two from 64 MiB (n=0) through 32768 MiB (n=9).
func VFBAR1RegValue(sizeMiB uint64) (uint32, error) {
	if sizeMiB < VFBAR1MinMiB || sizeMiB > VFBAR1MaxMiB {
		return 0, fmt.Errorf("VF BAR1 size %d MiB out of range [%d..%d MiB]", sizeMiB, VFBAR1MinMiB, VFBAR1MaxMiB)
	}
	if sizeMiB&(sizeMiB-1) != 0 {
		return 0, fmt.Errorf("VF BAR1 size %d MiB must be a power of two", sizeMiB)
	}
	n := uint32(bits.TrailingZeros64(sizeMiB / VFBAR1MinMiB))
	if n > VFBAR1MaxN {
		return 0, fmt.Errorf("VF BAR1 shift %d exceeds maximum %d", n, VFBAR1MaxN)
	}
	return VFBAR1Base | n, nil
}

// VFBAR1SizeMiB decodes a BAR0 0x00088CE0 register value into its per-VF BAR1
// size in MiB.
func VFBAR1SizeMiB(regVal uint32) (uint64, error) {
	if regVal&^uint32(0x0f) != VFBAR1Base {
		return 0, fmt.Errorf("unexpected VF BAR1 register value 0x%08x (expected base 0x%08x)", regVal, VFBAR1Base)
	}
	n := regVal & 0x0f
	if n > VFBAR1MaxN {
		return 0, fmt.Errorf("VF BAR1 shift %d in 0x%08x exceeds maximum %d", n, regVal, VFBAR1MaxN)
	}
	return VFBAR1MinMiB << n, nil
}
