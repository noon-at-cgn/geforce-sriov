// SPDX-License-Identifier: MIT

package elfpatch

import (
	"bytes"
	"crypto/sha256"
	"debug/elf"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"strings"
)

type adaRevision struct {
	name     string
	artifact string
}

// adaRevisions preserves the exact table order and chain prefix (first 3 rows)
// of driver/ada.c for CLI `ada list` / `ada inspect` / `ada apply` parity.
var adaRevisions = []adaRevision{
	{"module-gate", "nvidia host kernel object (proprietary, CPU-side mode); the probe gate refuses a host the driver does not support: the branch after its test is replaced by two NOPs"},
	{"vf-count", "nvidia host kernel object; the SR-IOV total VF count the driver reads from the device is replaced by 4; applied by default unless a selected native Pro Ampere/Ada card would be clamped"},
	{"ada-placement", "nvidia host kernel object; homogeneousPlacementSupported is stored as 0 instead of 1, so Ada and Blackwell VMs take one contiguous free piece of video memory when they start; applied on every build"},
	{"ada-slot", "nvidia host kernel object; the branch that takes a GSP host to the GSP guest framebuffer formula becomes a jump, and the heap term of that formula (gspHeapSize) becomes seven NOPs, so a CPU-side host sizes each Ada VM's slot as its share of the framebuffer less the host reservation, at most the type's framebuffer; both sites are written together; applied on every build"},
	{"type-table-accept", "nvidia host kernel object; the test of the status returned by the type-table check becomes xor %eax,%eax, so nvidia-vgpud accepts the scaled VF counts; applied on every build"},
	{"display-idx39", "nvidia host kernel object; on a vGPU host NVIDIA's driver sets one display-engine register bit that a host without vGPU clears, and with it set an Ada or Ampere card's display never starts: the call to the vGPU-host check in that routine becomes xor %eax,%eax (and its relocation R_X86_64_NONE), so the bit keeps the state of a host without vGPU; applied whenever host display is enabled"},
	{"plugin-gr-caps", "NVIDIA vGPU plugin shared library; bit 2 of byte 1 of the GR caps table the plugin sends a VF's guest is cleared, so guest OpenGL programs no longer pause for about 300 ms at a time: one call (or store) is redirected to a 12-byte (or 19-byte) trampoline in the zero padding after the code segment, which then takes that padding in; the only plugin row"},
	{"config-accept", "nvidia host kernel object; take the matching configuration path for the mapped device"},
	{"p2p-kbus-mask", "nvidia host kernel object (R580+/R620+, --p2p); extend KernelBus BAR1/C2C chip mask for Ampere and Ada"},
	{"p2p-kbus-disp", "nvidia host kernel object (R580+/R620+, --p2p); bind GH100 P2P dispatcher slots for Ampere and Ada"},
	{"p2p-vma-mask", "nvidia host kernel object (R580+/R620+, --p2p); extend VirtMemAllocator BAR1 P2P DMA mapping mask for Ampere and Ada"},
	{"p2p-vgx-bar1", "nvidia host kernel object (R580.82+/R620+, --p2p); lift hypervisorIsVgxHyper Static BAR1 refusal on vGPU host PF"},
	{"p2p-status-clean", "nvidia host kernel object (R580+/R620+, --p2p); store BIF_P2P_NOT_OVERRIDEN sentinel and clear disable flags cleanly"},
	{"p2p-cap-allow", "nvidia host kernel object (R580+/R620+, --p2p); allow P2P capability query on GeForce PCI IDs (0x20800ab8) to return DataCenter OK tuple"},
	{"p2p-cross-gen", "nvidia host kernel object (R580+/R620+, --p2p=cross); NOP arch and impl equality branches in areGpusP2PCompatible (IsMobile intact)"},
	{"p2p-cpu-allow", "nvidia host kernel object (R580+/R620+, --p2p); skip host CPU allowlist gate for BAR1 P2P so non-SPR/Ryzen hosts upgrade to BAR1 P2P"},
	{"p2p-hshub-ada", "nvidia host kernel object (R580+/R620+, --p2p); extend HSHUB no-op stub mask for non-NVLink Ada (0x3d root-cause fix)"},
	{"p2p-sriov-gfid", "nvidia host kernel object (R580+/R620+, --p2p); allow PF client-level calls (NV0000/NV50_P2P/UVM) to return gfid=0 when IS_SRIOV_ENABLED=1 (VF Device GFID isolation intact)"},
	{"vf-count-cfg", "nvidia host kernel object; redirect kbifCacheVFInfo_TU102 from PCIe config read to busCfgCycle vtable slot so TotalVFs matches the card's native SR-IOV capability"},
	{"vgpu-live-migration", "nvidia host kernel object; NOP the allowlist branch in vgpuMgrCheckPgpuMigrationSupport so live migration checks accept the GPU"},
	{"dc-info-tesla", "nvidia host kernel object; return 1 for NV2080_CTRL_CMD_GPU_GET_INFO_V2 index 0x11 on bare-metal PF without altering internal OBJGPU branding"},
	{"dc-bw-atomics", "nvidia host kernel object; return true in kbifAllowGpuReqPcieAtomics_GB202 for Blackwell PCIe requester atomics"},
	{"dc-bw-cto", "nvidia host kernel object (R580.178.04+/R620+); NOP the gpuIsGeforceBranded early return in kbifUpdateCplToWar5656465_GB202 so Blackwell PCIe Completion Timeout widens to rangeC (260-900 ms)"},
	{"dc-brand-quadro", "nvidia host kernel object; set bit 0 in NV0080_CTRL_CMD_GPU_GET_BRAND_CAPS for bare-metal workstation capabilities"},
	{"dc-gr-ws-caps", "nvidia host kernel object; take the workstation OBJGR path in grStatePreInitLocked (MAXCLIPS=8 and skip GeForce GR cap masking) without altering internal pGpu->bIsQuadro, and clear grCaps.capsTbl[1] bit 2 in grInitCaps to prevent 311 ms OpenGL stalls"},
	{"dc-w2-present-pace", "nvidia host kernel object; NOP the bIsQuadro early-skip branch in the Quadro GR hardware register HAL (GPCS+0x800[21] & ap4+0x10[23]) on Ampere/Ada/Blackwell"},
	{"dc-nvenc-unlimited", "nvidia host kernel object; return NV_TRUE in RMCTRL 0x20808165 (bNvencUnlimited) to lift the consumer concurrent NVENC session cap"},
	{"dc-cuda-p0-clocks", "nvidia host kernel object; skip VBIOS PSTATE_FLAG_CUDA_SAFE P2 downclock clamp (CUDA_MAX 0x8f) while preserving idle P8 and thermal/power caps"},
	{"mig-gpu-prop", "nvidia host kernel object; extend PDB_PROP_GPU_MIG_SUPPORTED chip mask to Blackwell consumer dies (GB202..GB207 only)"},
	{"mig-validate", "nvidia host kernel object; return supported from gpuValidateMIGSupport_GB202 by jumping directly to return 1"},
	{"mig-skyline", "nvidia host kernel object; enable GraphicsManager grmgrInitSkyline HAL binding across Blackwell dies"},
	{"mig-gb206-table", "nvidia host kernel object (R620+); route GB206/GB207 MIGManager swizzId span lookup to the GB205 1-GR leaf HAL"},
	{"mig-ugpu-mask", "nvidia host kernel object (R620+); narrow GraphicsManager NVOC uGPU=4 chip bitmask (0xfa -> 0x02) so GB205/GB206/GB207 bind to the 2-uGPU HAL"},
	{"mig-swizzid-skip", "nvidia host kernel object (R620+); redirect MIGManager swizzId loop error branch to skip-continue header on 1-GR GB205/GB206/GB207 instead of aborting with 0x1a"},
	{"mig-smc-devid", "nvidia host kernel object (R620+); NOP the enterprise PCI device ID check in kvgpumgrGetCreatableVgpuTypes so scaled MIG vGPU profiles remain creatable on Blackwell GPUs"},
	{"mig-gi-create", "nvidia host kernel object (R620+); replace the dead CPU-RM stub call in migmgrCreateGPUInstance with a guarded call to kvgpuMgrReserveVgpuPlacementInfoPerGI and zero its PC32 relocation"},
	{"mig-gi-delete", "nvidia host kernel object (R620+); replace the dead CPU-RM stub call in migmgrDeleteGPUInstance with a call to kvgpuMgrClearVgpuPlacementInfoPerGI and zero its PC32 relocation"},
	{"mig-vf-gi-fallback", "nvidia host kernel object (R620+); reuse the dead-assert tail in kmigmgrGetInstanceRefFromDevice so stock VF guests resolve their assigned MIG GI/CI via pDevice->pKHVD->swizzId while host clients keep original 0x57 behavior"},
	{"mig-rollback-status", "nvidia host kernel object (R620+); preserve non-zero rollback status across the shared cleanup path in migmgrSetMIGState so failed bEnable=1 returns its error (for example NV_ERR_STATE_IN_USE 0x63) instead of fake NV_OK"},
	{"het-shortfall", "nvidia host kernel object; NOP the pmaGetLargestFree shortfall branch in kvgpumgrSetSupportedPlacementIds so exact-GiB consumer cards keep heterogeneous mixed-size support"},
	{"swrl-overrun-guard", "nvidia host kernel object (Closed CPU-RM R580/R615/R620); lazy-initialize maxCumulativePreemptionTime (and elasticUnit on R615/R620) on Tick 1 and clamp overrun targetTimeSlice (>0) and saturating uint64 debt deduction"},
	{"host-scrub-on-free", "nvidia host kernel object (Closed CPU-RM R580/R620); NOP the HOST_VGPU bScrubOnFreeEnabled=0 branches in memmgrScrubRegistryOverrides_{GA100,GM107} and suppress PMA_ALLOCATE_TURN_BLACKLIST_OFF in _vidmemPmaAllocate so VIDMEM_ALLOCS_ARE_CLEARED stays enabled without blocking vGPU guest FB allocations"},
	{"swrl-pf-maxcount", "nvidia host kernel object (Closed CPU-RM R580/R615/R620); allow schedSwSetMaxCount to resize numSwrl and update timeslice/thresholds when only host PF (swrlId 0) is active"},
	{"sriov-pf-ctx-hostdev", "nvidia host kernel object (Closed CPU-RM R580/R620); allow PF non-Device calling contexts in vgpuGetCallingContextHostVgpuDevice to return NV_OK with NULL when SR-IOV Full is enabled"},
	{"sriov-pf-ctx-plugin", "nvidia host kernel object (Closed CPU-RM R580/R620); allow PF non-Device calling contexts in vgpuIsCallingContextPlugin to return NV_OK with NV_FALSE when SR-IOV Full is enabled"},
	{"pf-pma-client-ptables", "nvidia host kernel object (Closed CPU-RM R580/R620); preserve bClientPageTablesPmaManaged=NV_TRUE on HOST_VGPU in memmgrInitPma"},
	{"vgx-rc-watchdog-restore", "nvidia host kernel object (Closed CPU-RM R580/R620); NOP the unconditional RmRcWatchdog=0 write in initVGXSpecificRegistry so host PF RC watchdog recovery remains active"},
	{"vgx-power-feature-restore", "nvidia host kernel object (Closed CPU-RM R580/R620); NOP the unconditional RMPowerFeature=0x55455555 write in initVGXSpecificRegistry while preserving the interleaved prologue"},
	{"vgx-force-p2p-restore", "nvidia host kernel object (Closed CPU-RM R580/R620); NOP the unconditional ForceP2P=0 write in initVGXSpecificRegistry so native PCIe/NVLink P2P stays active even when --p2p off"},
	{"vgx-timeout-restore", "nvidia host kernel object (Closed CPU-RM R580/R620); restore stock 4.0 s interactive and 30.0 s compute RM global timeouts in osGetTimeoutParams instead of the 1.8 s VGX clamp"},
	{"vgx-primary-device-restore", "nvidia host kernel object (Closed CPU-RM R580/R620, display-gated); restore PDB_PROP_GPU_PRIMARY_DEVICE on os_is_vgx_hyper while keeping IS_VIRTUAL and display fuse checks intact"},
	{"display-deferred-vblank", "nvidia host kernel object (Closed CPU-RM R580/R620, display-gated); run kdispServiceLowLatencyIntrs_HAL deferred VBlank servicing in _gpuLocksReleaseHandleDeferredWork on vGPU hosts"},
	{"display-nvfbc-host", "nvidia host kernel object (Closed CPU-RM R580/R620, display-gated); fall back to stock host PF session initialization in nvfbcsessionConstruct_IMPL when caller PID is not a vGPU VM"},
	{"pf-nonsriov-raw-cbc", "nvidia host kernel object (Closed CPU-RM R580/R620); NOP the hypervisorIsVgxHyper 1:1 comptagline override in memsysInitComptaglineAllocationMode so non-SR-IOV secondary GPUs keep 1:4 raw-mode CBC"},
	{"pf-profiling-admin-policy", "nvidia host kernel object (Closed CPU-RM R580/R620); skip the VGX+SR-IOV forced CAP_PERFMON gate on host PF profiling RMCTRLs (0x20801230/0x20801237) so NVreg_RestrictProfilingToAdminUsers=0 works like stock desktop drivers"},
	{"kchannel-cleanup-lock", "nvidia host kernel object (Closed CPU-RM R580/R620); re-acquire and release rmDeviceGpuLocks around _kchannelFreeHalData on the error path of kchannelConstruct_IMPL so BAR2 cachedMapList teardown is locked"},
	{"kchannel-changrp-remove-lock", "nvidia host kernel object (Closed CPU-RM R580/R620); re-acquire and release rmDeviceGpuLocks around kchangrpRemoveChannel on the error path of kchannelConstruct_IMPL so channel group list removal is locked"},
	{"vbar2-cachedmaplist-guard", "nvidia host kernel object (Closed CPU-RM R580/R620); add NULL guards to listHead (:651 with count=0 heal) and listTail (:683 with eheapFree and NULL return) in kbusMapBar2ApertureCached_VBAR2"},
	{"vbar2-cpu-invis-eheap-leak", "nvidia host kernel object (Closed CPU-RM R580/R620); redirect VF map failure in kbusMapCpuInvisibleBar2Aperture_VBAR2 through eheapFree cleanup"},
	{"vidmem-copy-lock-leak", "nvidia host kernel object (Closed CPU-RM R620); release rmDeviceGpuLocks on all three error paths of _vidmemCopyConstruct in vidmemConstruct_IMPL"},
	{"kbus-rusd-bar1-lock-leak", "nvidia host kernel object (Closed CPU-RM R620); release pRusdBar1Lock on pBar1VAS==NULL while preserving NV_ERR_INVALID_STATE and add NULL guards to acquire and release in kbusUpdateRusdStatistics_IMPL"},
	{"kgmmu-shadow-fault-lock-leak", "nvidia host kernel object (Closed CPU-RM R580/R620); redirect the !bRmServiceable error path in kgmmuCopyMmuFaults_GV100 through done: so pShadowFaultBufLock is released"},
	{"eventbuf-enable-lock-leak", "nvidia host kernel object (Closed CPU-RM R580); redirect the subdeviceGetByHandle error branch in eventbuffertBufferCtrlCmdEnableEvent_IMPL through rmGpuGroupLockRelease"},
	{"vrrmgr-spinlock-leak-1", "nvidia host kernel object (Closed CPU-RM R580/R620); redirect three error paths in OBJVRRMGR fn1 through pVrrMgr->pSpinlock release"},
	{"vrrmgr-spinlock-leak-2", "nvidia host kernel object (Closed CPU-RM R580/R620); release pVrrMgr->pSpinlock before returning NV_ERR_INVALID_STATE in OBJVRRMGR fn2"},
	{"swrl-submit-offset-units", "nvidia host kernel object (Closed CPU-RM R580/R620); compare submitOffset against numEntries rather than numEntries*16 in schedRunlistCommit"},
	{"swrl-chan-remove-null-guard", "nvidia host kernel object (Closed CPU-RM R580 and R620<=620.70.06); guard pVmsets and pVmset[i].pRunlist against NULL in schedSwChannelRemove"},
	{"memscrub-wait-yield", "nvidia host kernel object (Closed CPU-RM R580/R620); route lockless wait iterations in scrubWaitPages through os_schedule instead of busy-spinning"},
}

const adaChainCount = 3

const gateRejectString = "vGPU host system is not supported by"

type rowWindow struct {
	code []byte
	mask []byte
}

type rowEdit struct {
	offset      int
	patched     []byte
	patchedMask []byte
}

type windowMatch struct {
	textOffset uint64
	variant    int
	state      int // 0 = stock, 1 = patched
}

// findWindow searches .text across all window variants in both stock and patched
// forms, deduplicating identical (textOffset, state) hits and requiring exact
// uniqueness (count == 1).
func findWindow(rowName string, obj *relocObj, windows []rowWindow, edit rowEdit) (windowMatch, error) {
	var found windowMatch
	haveFound := false

	for vi, w := range windows {
		patched := append([]byte(nil), w.code...)
		copy(patched[edit.offset:], edit.patched)
		var patchedMask []byte
		if edit.patchedMask != nil {
			patchedMask = append([]byte(nil), w.mask...)
			copy(patchedMask[edit.offset:], edit.patchedMask)
		}

		for state := 0; state < 2; state++ {
			pat := w.code
			mask := w.mask
			if state == 1 {
				pat = patched
				if patchedMask != nil {
					mask = patchedMask
				}
			}
			first, count := scanMasked(obj.text, pat, mask)
			if count > 1 {
				return windowMatch{}, fmt.Errorf("unique: %d windows of %s in .text (want 1)", count, rowName)
			}
			if count == 1 {
				if haveFound && (found.textOffset != uint64(first) || found.state != state) {
					return windowMatch{}, fmt.Errorf("unique: 2 windows of %s in .text (want 1)", rowName)
				}
				if !haveFound {
					found = windowMatch{
						textOffset: uint64(first),
						variant:    vi,
						state:      state,
					}
					haveFound = true
				}
			}
		}
	}
	if !haveFound {
		return windowMatch{}, fmt.Errorf("window: the code window of %s was not found in .text: %w", rowName, errNotFound)
	}
	return found, nil
}

func makeWindowSite(rowName string, obj *relocObj, w rowWindow, edit rowEdit, m windowMatch) *PatchSite {
	textOff := m.textOffset + uint64(edit.offset)
	width := len(edit.patched)
	var oldBytes []byte
	if m.state == 0 {
		oldBytes = append([]byte(nil), obj.text[textOff:textOff+uint64(width)]...)
	} else {
		oldBytes = append([]byte(nil), w.code[edit.offset:edit.offset+width]...)
	}
	site := &PatchSite{
		Name:       rowName,
		FileOffset: obj.textOff + textOff,
		TextOffset: textOff,
		Width:      width,
		Patched:    m.state == 1,
		OldBytes:   oldBytes,
		NewBytes:   append([]byte(nil), edit.patched...),
	}
	if fn, ok := obj.functionAt(m.textOffset); ok {
		site.Function = fn.name
		site.funcOffset = (m.textOffset - fn.value) + uint64(edit.offset)
		site.hasFuncOffset = true
	}
	return site
}

// ------------------------------------------------------------ module-gate

func locateGate(obj *relocObj) (*PatchSite, error) {
	scope, scoped := obj.findNamedFunc("rm_is_supported_device")
	lo := uint64(0)
	hi := uint64(len(obj.text))
	if scoped {
		lo = scope.value
		hi = scope.value + scope.size
	}

	targets, err := collectVGXTargets(obj)
	if err != nil {
		return nil, err
	}
	hasTarget := func(name string) bool {
		for _, t := range targets {
			if t == name {
				return true
			}
		}
		return false
	}

	var calls []uint64
	allCalls := 0
	for _, rel := range obj.textRelas {
		if rel.typ != elf.R_X86_64_PC32 || rel.offset == 0 || !hasTarget(rel.symName) {
			continue
		}
		at := rel.offset - 1
		if at+9 > uint64(len(obj.text)) || obj.text[at] != 0xe8 {
			continue
		}
		allCalls++
		if at < lo || at >= hi {
			continue
		}
		if len(calls) >= 256 {
			return nil, fmt.Errorf("vgx-call: too many call sites in scope")
		}
		calls = append(calls, at)
	}
	if len(calls) == 0 {
		scopeName := ".text"
		if scoped {
			scopeName = scope.name
		}
		return nil, fmt.Errorf("vgx-call: %s does not call os_is_vgx_hyper (%d call sites exist elsewhere in .text)", scopeName, allCalls)
	}

	hasTestAL := false
	hasBranch := false
	for _, at := range calls {
		if at+9 <= uint64(len(obj.text)) && obj.text[at+5] == 0x84 && obj.text[at+6] == 0xc0 {
			hasTestAL = true
			if obj.text[at+7] == 0x75 || (obj.text[at+7] == 0x90 && obj.text[at+8] == 0x90) {
				hasBranch = true
			}
		}
	}
	if !hasTestAL {
		return nil, fmt.Errorf("test-al: the call to os_is_vgx_hyper at .text 0x%x is not followed by `84 c0` (test al,al)", calls[0]+5)
	}
	if !hasBranch {
		return nil, fmt.Errorf("branch: after `test al,al` expected `75 xx` (jne rel8) or its 2-byte NOP form")
	}

	var refs []uint64
	for _, rel := range obj.textRelas {
		if rel.typ != elf.R_X86_64_32S || !obj.relocStringContains(rel, gateRejectString) {
			continue
		}
		if len(refs) >= 64 {
			return nil, fmt.Errorf("reject-block: too many references to the rejection string")
		}
		refs = append(refs, rel.offset)
	}

	var site uint64
	nsites := 0
	state := 0
	for _, at := range calls {
		if at+9 > uint64(len(obj.text)) || obj.text[at+5] != 0x84 || obj.text[at+6] != 0xc0 {
			continue
		}
		ok := false
		if obj.text[at+7] == 0x75 {
			tgt := int64(at) + 9 + int64(int8(obj.text[at+8]))
			if tgt > int64(at+9) && tgt <= int64(hi) {
				for _, ref := range refs {
					if int64(ref) >= tgt && int64(ref) <= tgt+0x60 {
						ok = true
						break
					}
				}
			}
		} else if obj.text[at+7] == 0x90 && obj.text[at+8] == 0x90 {
			inScope := 0
			var only uint64
			for _, ref := range refs {
				if ref >= lo && ref < hi {
					inScope++
					only = ref
				}
			}
			ok = inScope == 1 && only > at
		}
		if !ok {
			continue
		}
		if nsites == 0 {
			site = at
			if obj.text[site+7] == 0x75 {
				state = 0
			} else {
				state = 1
			}
		}
		nsites++
	}
	if nsites == 0 {
		return nil, fmt.Errorf("reject-block: the branch at .text 0x%x does not reach an R_X86_64_32S reference to the rodata string '%s' within 0x60 bytes", calls[0]+7, gateRejectString)
	}
	if nsites > 1 {
		scopeName := ".text"
		if scoped {
			scopeName = scope.name
		}
		return nil, fmt.Errorf("unique: %d gate candidates in %s (want 1)", nsites, scopeName)
	}

	textOff := site + 7
	out := &PatchSite{
		Name:       "module-gate",
		FileOffset: obj.textOff + textOff,
		TextOffset: textOff,
		Width:      2,
		Patched:    state == 1,
		OldBytes:   append([]byte(nil), obj.text[textOff:textOff+2]...),
		NewBytes:   []byte{0x90, 0x90},
	}
	if owner, ok := obj.functionAt(site); ok {
		out.Function = owner.name
		out.funcOffset = textOff - owner.value
		out.hasFuncOffset = true
	} else if scoped {
		out.Function = scope.name
		out.funcOffset = textOff - scope.value
		out.hasFuncOffset = true
	}
	return out, nil
}

// ------------------------------------------------------------ vf-count

func findInRange(buf []byte, from, to int, needle []byte) int {
	if from < 0 {
		from = 0
	}
	if to > len(buf) {
		to = len(buf)
	}
	if to <= from || len(needle) > to-from {
		return -1
	}
	idx := bytes.Index(buf[from:to], needle)
	if idx < 0 {
		return -1
	}
	return from + idx
}

func locateVF(obj *relocObj) (*PatchSite, error) {
	hdr3 := []byte{0xbe, 0xd8, 0x0b, 0x00, 0x00}
	hdr5 := []byte{0xbe, 0xe0, 0x0b, 0x00, 0x00}
	bars := [][]byte{
		{0xbe, 0xf0, 0x0b, 0x00, 0x00},
		{0xbe, 0xf4, 0x0b, 0x00, 0x00},
		{0xbe, 0xf8, 0x0b, 0x00, 0x00},
		{0xbe, 0xfc, 0x0b, 0x00, 0x00},
		{0xbe, 0x00, 0x0c, 0x00, 0x00},
	}
	stock := []byte{0x0f, 0xb7, 0x45, 0x06}
	patched := []byte{0x31, 0xc0, 0xb0, 0x04}

	var stageCall, stageLoad, stageHdr5, stageStore int
	var nsites, site, state int

	for p := 0; p+5 <= len(obj.text); {
		rel := bytes.Index(obj.text[p:], hdr3)
		if rel < 0 {
			break
		}
		p += rel
		call := obj.callAfter(p+5, 0x30)
		p++
		if call < 0 {
			continue
		}
		stageCall++

		at := -1
		loadState := 0
		for i := call + 5; i+4 <= call+5+0x20 && i+4 <= len(obj.text); i++ {
			if bytes.Equal(obj.text[i:i+4], stock) {
				at = i
				loadState = 0
				break
			}
			if bytes.Equal(obj.text[i:i+4], patched) {
				at = i
				loadState = 1
				break
			}
		}
		if at < 0 {
			continue
		}
		stageLoad++

		p5 := findInRange(obj.text, at, at+0x11, hdr5)
		if p5 < 0 {
			continue
		}
		stageHdr5++

		store := -1
		for i := at + 4; i < at+4+0x14 && i+6 <= len(obj.text); i++ {
			if obj.text[i] == 0x89 && (obj.text[i+1]&0xc0) == 0x80 && (obj.text[i+1]&0x38) == 0 && (obj.text[i+1]&0x07) != 4 {
				store = i
				break
			}
		}
		if store < 0 || store < at+4 || store > p5+0x18 {
			continue
		}
		stageStore++

		pos := p5
		barOK := true
		for _, bar := range bars {
			q := findInRange(obj.text, pos, at+0x181, bar)
			if q < 0 || obj.callAfter(q+5, 0x30) < 0 {
				barOK = false
				break
			}
			pos = q
		}
		if !barOK {
			continue
		}
		if nsites == 0 {
			site = at
			state = loadState
		}
		nsites++
	}

	if nsites == 0 {
		switch {
		case stageCall == 0:
			return nil, fmt.Errorf("hdr3-call: no call within 0x30 bytes after a `mov $0xbd8,%%esi` HDR3 read")
		case stageLoad == 0:
			return nil, fmt.Errorf("totalvfs-load: no TotalVFs load `0f b7 45 06` (movzwl 0x6(%%rbp),%%eax) or its 4-byte patched form between the HDR3 read and the HDR5 0xbe0 read")
		case stageHdr5 == 0:
			return nil, fmt.Errorf("hdr5-read: no `mov $0xbe0,%%esi` HDR5 read within 0x10 bytes after the TotalVFs load")
		case stageStore == 0:
			return nil, fmt.Errorf("store: no 32-bit store of eax (`89 /0` with mod=10) between the TotalVFs load and 0x18 bytes after the HDR5 read")
		default:
			return nil, fmt.Errorf("bar-window: the HDR9..HDR13 VF BAR read sequence was not found in order within 0x180 bytes of the load")
		}
	}
	if nsites > 1 {
		return nil, fmt.Errorf("unique: %d VF-count candidates in .text (want 1)", nsites)
	}

	textOff := uint64(site)
	out := &PatchSite{
		Name:       "vf-count",
		FileOffset: obj.textOff + textOff,
		TextOffset: textOff,
		Width:      4,
		Patched:    state == 1,
		OldBytes:   append([]byte(nil), obj.text[site:site+4]...),
		NewBytes:   []byte{0x31, 0xc0, 0xb0, 0x04},
	}
	if owner, ok := obj.functionAt(textOff); ok {
		out.Function = owner.name
		out.funcOffset = textOff - owner.value
		out.hasFuncOffset = true
	}
	return out, nil
}

// ------------------------------------------------------------ ada-placement (Hardened B5)

var (
	placementCode580 = []byte{
		0x48, 0x69, 0x45, 0x00, 0x58, 0x4f, 0x13, 0x00, 0x48, 0x8b, 0x45, 0x00, 0xc6, 0x84, 0x00, 0x3a,
		0x4c, 0x13, 0x00, 0x01, 0xe9, 0x00, 0x00, 0x00, 0x00,
	}
	placementCode620 = []byte{
		0x48, 0x69, 0x45, 0x00, 0x80, 0x4f, 0x13, 0x00, 0x48, 0x8b, 0x45, 0x00, 0xc6, 0x84, 0x00, 0x42,
		0x4c, 0x13, 0x00, 0x01, 0xe9, 0x00, 0x00, 0x00, 0x00,
	}
	placementMask = []byte{
		0xff, 0xff, 0xff, 0x00, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xc7, 0x00, 0xff, 0xff, 0xf8, 0xff,
		0xff, 0xff, 0xff, 0xff, 0xff, 0x00, 0x00, 0x00, 0x00,
	}
	placementWindows = []rowWindow{
		{code: placementCode580, mask: placementMask},
		{code: placementCode620, mask: placementMask},
	}
	placementEdit = rowEdit{offset: 19, patched: []byte{0x00}}
)

func locatePlacement(obj *relocObj) (*PatchSite, error) {
	m, err := findWindow("ada-placement", obj, placementWindows, placementEdit)
	if err != nil {
		return nil, err
	}
	at := obj.text[m.textOffset:]
	if ((at[10] >> 3) & 7) != (at[14] & 7) {
		return nil, fmt.Errorf("window: the store of ada-placement does not use the register that was loaded")
	}
	return makeWindowSite("ada-placement", obj, placementWindows[m.variant], placementEdit, m), nil
}

// ------------------------------------------------------------ type-table-accept (Hardened S1)

var (
	acceptCode = []byte{
		0x48, 0x8b, 0x7d, 0x00, 0xba, 0x20, 0x00, 0x00, 0x00, 0x48, 0x8d, 0x75, 0x00, 0xe8, 0x00, 0x00,
		0x00, 0x00, 0x85, 0xc0, 0x0f, 0x85, 0x00, 0x00, 0x00, 0x00, 0x48, 0x8b, 0x7d, 0x00, 0xe8, 0x00,
		0x00, 0x00, 0x00,
	}
	acceptMask = []byte{
		0xff, 0xff, 0xff, 0x00, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0x00, 0xff, 0x00, 0x00,
		0x00, 0x00, 0xff, 0xff, 0xff, 0xff, 0x00, 0x00, 0x00, 0x00, 0xff, 0xff, 0xff, 0x00, 0xff, 0x00,
		0x00, 0x00, 0x00,
	}
	acceptWindows = []rowWindow{{code: acceptCode, mask: acceptMask}}
	acceptEdit    = rowEdit{offset: 18, patched: []byte{0x31, 0xc0}}
)

func locateAccept(obj *relocObj) (*PatchSite, error) {
	m, err := findWindow("type-table-accept", obj, acceptWindows, acceptEdit)
	if err != nil {
		return nil, err
	}
	at := obj.text[m.textOffset:]
	if at[3] != at[29] || int64(int8(at[12])) != int64(int8(at[3]))+8 {
		return nil, fmt.Errorf("window: inconsistent stack slots for type-table-accept")
	}
	return makeWindowSite("type-table-accept", obj, acceptWindows[0], acceptEdit, m), nil
}

// ------------------------------------------------------------ config-accept (Hardened S2 + b21)

var (
	configAcceptCode = []byte{
		0x8b, 0x87, 0x00, 0x00, 0x00, 0x00, 0x49, 0x8b, 0x8c, 0x24, 0x00, 0x00, 0x00, 0x00, 0x49, 0x89,
		0xc0, 0x48, 0x39, 0xc1, 0x74, 0x00, 0x48, 0xf7, 0xc1, 0x00, 0x00, 0xff, 0xff, 0x0f, 0x85, 0x00,
		0x00, 0x00, 0x00, 0x66, 0x3d, 0xde, 0x10,
	}
	configAcceptMask = []byte{
		0xff, 0xff, 0x00, 0x00, 0x00, 0x00, 0xff, 0xff, 0xff, 0xff, 0x00, 0x00, 0x00, 0x00, 0xff, 0xff,
		0xff, 0xff, 0xff, 0xff, 0xff, 0x00, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0x00,
		0x00, 0x00, 0x00, 0xff, 0xff, 0xff, 0xff,
	}
	configAcceptWindows = []rowWindow{{code: configAcceptCode, mask: configAcceptMask}}
	configAcceptEdit    = rowEdit{offset: 20, patched: []byte{0xeb}}
)

func locateConfigAccept(obj *relocObj) (*PatchSite, error) {
	m, err := findWindow("config-accept", obj, configAcceptWindows, configAcceptEdit)
	if err != nil {
		return nil, err
	}
	return makeWindowSite("config-accept", obj, configAcceptWindows[0], configAcceptEdit, m), nil
}

// ------------------------------------------------------------ ada-slot (Hardened S3, 2 sites)

const slotHeapWidth = 7

var (
	slotCode580 = []byte{
		0x0f, 0x85, 0x00, 0x00, 0x00, 0x00, 0x8b, 0x13, 0x4c, 0x89, 0xe6, 0x4c, 0x89, 0xf7, 0x49, 0x8b,
		0x84, 0x24, 0x00, 0x02, 0x00, 0x00, 0xe8, 0x00, 0x00, 0x00, 0x00, 0x4c, 0x89, 0xf7, 0x49, 0x89,
		0xc5, 0xe8, 0x00, 0x00, 0x00, 0x00, 0x31, 0xd2, 0x48, 0x8b, 0x4d, 0x18, 0x4c, 0x8b, 0x55, 0x20,
		0x8b, 0xbb, 0x10, 0x03, 0x00, 0x00, 0x4c, 0x01, 0xe8,
	}
	slotMask580 = []byte{
		0xff, 0xff, 0x00, 0x00, 0x00, 0x00, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xf7, 0xff, 0xff,
		0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0x00, 0x00, 0x00, 0x00, 0xff, 0xff, 0xf7, 0xff, 0xff,
		0xff, 0xff, 0x00, 0x00, 0x00, 0x00, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff,
		0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff,
	}
	slotCode620 = []byte{
		0x0f, 0x85, 0x00, 0x00, 0x00, 0x00, 0x48, 0x8b, 0x75, 0x20, 0x8b, 0x13, 0x4c, 0x89, 0xf7, 0x48,
		0x8b, 0x86, 0x90, 0x01, 0x00, 0x00, 0xe8, 0x00, 0x00, 0x00, 0x00, 0x4c, 0x89, 0xf7, 0x49, 0x89,
		0xc4, 0xe8, 0x00, 0x00, 0x00, 0x00, 0x8b, 0xbb, 0x10, 0x03, 0x00, 0x00, 0x31, 0xd2, 0x44, 0x8b,
		0x55, 0x30, 0x4c, 0x01, 0xe0, 0x49, 0x8b, 0xb6, 0x00, 0x46, 0x00, 0x00, 0x48, 0xf7, 0xf7,
	}
	slotMask620 = []byte{
		0xff, 0xff, 0x00, 0x00, 0x00, 0x00, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xf7, 0xff,
		0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0x00, 0x00, 0x00, 0x00, 0xff, 0xff, 0xf7, 0xff, 0xff,
		0xff, 0xff, 0x00, 0x00, 0x00, 0x00, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff,
		0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff,
	}
	slotWindows = []rowWindow{
		{code: slotCode580, mask: slotMask580},
		{code: slotCode620, mask: slotMask620},
	}
	slotNew         = []byte{0xe9, 0x00, 0x00, 0x00, 0x00, 0x90}
	slotPatchedMask = []byte{0xff, 0x00, 0x00, 0x00, 0x00, 0xff}
	slotEdit        = rowEdit{offset: 0, patched: slotNew, patchedMask: slotPatchedMask}

	slotGsp580 = []byte{
		0x4c, 0x89, 0xf7, 0xe8, 0x00, 0x00, 0x00, 0x00, 0x48, 0x8b, 0x4d, 0x18, 0x4c, 0x8b, 0x55, 0x20, 0x84, 0xc0, 0x74, 0x50,
	}
	slotGspMask580 = []byte{
		0xff, 0xff, 0xf7, 0xff, 0x00, 0x00, 0x00, 0x00, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff,
	}
	slotGsp620 = []byte{
		0x4c, 0x89, 0xf7, 0xe8, 0x00, 0x00, 0x00, 0x00, 0x44, 0x8b, 0x55, 0x30, 0x84, 0xc0, 0x74, 0x3c,
	}
	slotGspMask620 = []byte{
		0xff, 0xff, 0xf7, 0xff, 0x00, 0x00, 0x00, 0x00, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff,
	}

	slotShapes = []struct {
		gsp  rowWindow
		reg1 int
		reg2 int
		arm  uint64
	}{
		{gsp: rowWindow{code: slotGsp580, mask: slotGspMask580}, reg1: 13, reg2: 29, arm: 0x9f},
		{gsp: rowWindow{code: slotGsp620, mask: slotGspMask620}, reg1: 14, reg2: 29, arm: 0x8e},
	}

	slotFormulaStock   = []byte{0x48, 0x2b, 0x83, 0x58, 0x03, 0x00, 0x00, 0x48, 0x2b, 0x83, 0x60, 0x03, 0x00, 0x00}
	slotFormulaPatched = []byte{0x90, 0x90, 0x90, 0x90, 0x90, 0x90, 0x90, 0x48, 0x2b, 0x83, 0x60, 0x03, 0x00, 0x00}
	slotFormulaMask    = []byte{0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff}
)

func locateSlot(obj *relocObj) (*PatchSite, error) {
	m, err := findWindow("ada-slot", obj, slotWindows, slotEdit)
	if err != nil {
		return nil, err
	}
	at := obj.text[m.textOffset:]
	shape := slotShapes[m.variant]
	if at[shape.reg1] != at[shape.reg2] {
		return nil, fmt.Errorf("window: the two moves to %%rdi of ada-slot do not use one register")
	}

	var rel int32
	if m.state == 0 {
		rel = int32(binary.LittleEndian.Uint32(at[2:6]))
		if rel == math.MaxInt32 {
			return nil, fmt.Errorf("branch: the displacement of ada-slot cannot be rewritten")
		}
	} else {
		rel = int32(binary.LittleEndian.Uint32(at[1:5]))
		if rel == math.MinInt32 {
			return nil, fmt.Errorf("branch: the displacement of ada-slot cannot be rewritten")
		}
	}

	instLen := int64(6)
	if m.state == 1 {
		instLen = 5
	}
	target := int64(m.textOffset) + instLen + int64(rel)
	if target < 0 || uint64(target) > uint64(len(obj.text)) || uint64(len(obj.text))-uint64(target) < uint64(len(shape.gsp.code)) {
		return nil, fmt.Errorf("branch: the branch of ada-slot leaves .text")
	}
	gspAt := obj.text[target:]
	for i := 0; i < len(shape.gsp.code); i++ {
		if (gspAt[i]^shape.gsp.code[i])&shape.gsp.mask[i] != 0 {
			return nil, fmt.Errorf("branch: the branch of ada-slot does not lead to the GSP block")
		}
	}
	if gspAt[2] != at[shape.reg1] {
		return nil, fmt.Errorf("branch: the branch of ada-slot does not lead to the GSP block")
	}

	f0Off, f0Count := scanMasked(obj.text, slotFormulaStock, slotFormulaMask)
	f1Off, f1Count := scanMasked(obj.text, slotFormulaPatched, slotFormulaMask)
	if f0Count+f1Count != 1 {
		return nil, fmt.Errorf("formula: %d GSP guest framebuffer formulas for ada-slot in .text (want 1)", f0Count+f1Count)
	}
	fState := 0
	fTextOff := uint64(f0Off)
	if f1Count == 1 {
		fState = 1
		fTextOff = uint64(f1Off)
	}
	if fState != m.state {
		stateName := func(s int) string {
			if s != 0 {
				return "patched"
			}
			return "stock"
		}
		return nil, fmt.Errorf("state: the branch of ada-slot is %s and its heap term is %s; the file is partly edited", stateName(m.state), stateName(fState))
	}
	if fTextOff != uint64(target)+shape.arm {
		return nil, fmt.Errorf("formula: the GSP guest framebuffer formula of ada-slot is not at the GSP block + 0x%x", shape.arm)
	}

	site := makeWindowSite("ada-slot", obj, slotWindows[m.variant], slotEdit, m)
	if m.state == 0 {
		site.OldBytes = append([]byte(nil), at[0:6]...)
		site.NewBytes = []byte{0xe9, 0, 0, 0, 0, 0x90}
		binary.LittleEndian.PutUint32(site.NewBytes[1:5], uint32(rel+1))
	} else {
		site.NewBytes = append([]byte(nil), at[0:6]...)
		site.OldBytes = []byte{0x0f, 0x85, 0, 0, 0, 0}
		binary.LittleEndian.PutUint32(site.OldBytes[2:6], uint32(rel-1))
	}
	site.site2 = obj.textOff + fTextOff
	site.site2TextOffset = fTextOff
	if fn2, ok := obj.functionAt(fTextOff); ok {
		site.site2Func = fn2.name
		site.site2FuncOffset = fTextOff - fn2.value
		site.site2HasFuncOffset = true
	}
	return site, nil
}

// ------------------------------------------------------------ display-idx39 (Hardened)

const (
	idx39CallOffset = 11
	idx39Width      = 5
)

var (
	idx39Code = []byte{
		0x41, 0x89, 0xc5, 0x85, 0xc0, 0x0f, 0x85, 0x00, 0x00, 0x00, 0x00, 0xe8, 0x00, 0x00, 0x00, 0x00, 0x84, 0xc0, 0x74, 0x00,
	}
	idx39Mask = []byte{
		0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0x00, 0x00, 0x00, 0x00, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0x00,
	}
	idx39Old = []byte{0xe8, 0x00, 0x00, 0x00, 0x00}
	idx39New = []byte{0x31, 0xc0, 0x90, 0x90, 0x90}
)

func relocWriteWidth(t elf.R_X86_64) uint64 {
	switch t {
	case elf.R_X86_64_NONE:
		return 0
	case elf.R_X86_64_8, elf.R_X86_64_PC8:
		return 1
	case elf.R_X86_64_16, elf.R_X86_64_PC16:
		return 2
	case elf.R_X86_64_PC32, elf.R_X86_64_32, elf.R_X86_64_32S, elf.R_X86_64_PLT32, elf.R_X86_64_GOTPCREL:
		return 4
	case elf.R_X86_64_64, elf.R_X86_64_PC64:
		return 8
	default:
		return 16
	}
}

func locateIdx39(obj *relocObj) (*PatchSite, error) {
	patStock := append([]byte(nil), idx39Code...)
	copy(patStock[idx39CallOffset:], idx39Old)
	patPatched := append([]byte(nil), idx39Code...)
	copy(patPatched[idx39CallOffset:], idx39New)

	off0, cnt0 := scanMasked(obj.text, patStock, idx39Mask)
	off1, cnt1 := scanMasked(obj.text, patPatched, idx39Mask)
	if cnt0 > 1 || cnt1 > 1 || (cnt0 == 1 && cnt1 == 1) {
		return nil, fmt.Errorf("unique: %d windows of display-idx39 in .text (want 1)", cnt0+cnt1)
	}
	if cnt0 == 0 && cnt1 == 0 {
		return nil, fmt.Errorf("window: the code window of display-idx39 was not found in .text: %w", errNotFound)
	}
	k := 0
	matchOff := uint64(off0)
	if cnt1 == 1 {
		k = 1
		matchOff = uint64(off1)
	}
	call := matchOff + idx39CallOffset
	caller, ok := obj.functionAt(call)
	if !ok {
		return nil, fmt.Errorf("caller: the call of display-idx39 is not inside a function")
	}

	var chosen objRela
	overlaps := 0
	for _, rel := range obj.textRelas {
		w := relocWriteWidth(rel.typ)
		if w == 0 && k == 1 && rel.offset == call+1 && rel.addend == -4 {
			w = 4
		}
		if w > 0 && rel.offset < call+idx39Width && (rel.offset >= call || call-rel.offset < w) {
			chosen = rel
			overlaps++
		}
	}
	if overlaps != 1 {
		return nil, fmt.Errorf("relocation: %d relocations overlap the call of display-idx39 (want 1)", overlaps)
	}
	wantType := elf.R_X86_64_PC32
	if k == 1 {
		wantType = elf.R_X86_64_NONE
	}
	if chosen.offset != call+1 || chosen.addend != -4 || chosen.typ != wantType {
		st, wantName := "stock", "R_X86_64_PC32"
		if k == 1 {
			st, wantName = "patched", "R_X86_64_NONE"
		}
		return nil, fmt.Errorf("state: the call of display-idx39 is %s and its relocation is not the %s one; the file is partly edited or not this code", st, wantName)
	}
	if chosen.sym == 0 || int(chosen.sym) >= len(obj.syms) {
		return nil, fmt.Errorf("relocation: the call of display-idx39 does not name another function in .text")
	}
	stub := obj.syms[chosen.sym]
	if stub.typ != elf.STT_FUNC || int(stub.shndx) != obj.textIdx || stub.index == caller.index {
		return nil, fmt.Errorf("relocation: the call of display-idx39 does not name another function in .text")
	}

	return &PatchSite{
		Name:          "display-idx39",
		FileOffset:    obj.textOff + call,
		TextOffset:    call,
		Width:         idx39Width,
		Function:      caller.name,
		Patched:       k == 1,
		OldBytes:      append([]byte(nil), idx39Old...),
		NewBytes:      append([]byte(nil), idx39New...),
		RelaOffset:    chosen.fileOffset,
		funcOffset:    call - caller.value,
		hasFuncOffset: true,
	}, nil
}

// ------------------------------------------------------------ Dispatch & Public API

func verifySiteNoRelocOverlap(obj *relocObj, site *PatchSite) error {
	if err := checkNoRelocOverlapExcluding(obj, site.TextOffset, site.Width, site.Name, site.allRelaOffsets()); err != nil {
		return err
	}
	if site.site2 != 0 {
		w2 := site.Width
		n2 := site.Name + "-site2"
		if site.Name == "ada-slot" {
			w2 = slotHeapWidth
			n2 = "ada-slot-heap"
		} else if site.Name == "p2p-cross-gen" {
			n2 = "p2p-cross-gen-impl"
		}
		if err := checkNoRelocOverlap(obj, site.site2TextOffset, w2, n2); err != nil {
			return err
		}
	}
	for i := range site.extraSites {
		es := &site.extraSites[i]
		if err := checkNoRelocOverlapExcluding(obj, es.TextOffset, es.Width, es.Name, es.allRelaOffsets()); err != nil {
			return err
		}
	}
	return nil
}

func locateObjectRow(obj *relocObj, rowName string) (*PatchSite, error) {
	site, err := locateObjectRowRaw(obj, rowName)
	if err != nil {
		return nil, err
	}
	if err := verifySiteNoRelocOverlap(obj, site); err != nil {
		return nil, err
	}
	return site, nil
}

func locateObjectRowRaw(obj *relocObj, rowName string) (*PatchSite, error) {
	switch rowName {
	case "scheduler":
		return locateScheduler(obj)
	case "module-gate":
		return locateGate(obj)
	case "vf-count":
		return locateVF(obj)
	case "ada-placement":
		return locatePlacement(obj)
	case "ada-slot":
		return locateSlot(obj)
	case "type-table-accept":
		return locateAccept(obj)
	case "display-idx39":
		return locateIdx39(obj)
	case "config-accept":
		return locateConfigAccept(obj)
	case "p2p-kbus-mask":
		return locateP2PKbusMask(obj)
	case "p2p-kbus-disp":
		return locateP2PKbusDisp(obj)
	case "p2p-vma-mask":
		return locateP2PVMAMask(obj)
	case "p2p-vgx-bar1":
		return locateP2PVgxBar1(obj)
	case "p2p-status-clean":
		return locateP2PStatusClean(obj)
	case "p2p-cap-allow":
		return locateP2PCapAllow(obj)
	case "p2p-cross-gen":
		return locateP2PCrossGen(obj)
	case "p2p-cpu-allow":
		return locateP2PCpuAllow(obj)
	case "p2p-hshub-ada":
		return locateP2PHshubAda(obj)
	case "p2p-sriov-gfid":
		return locateP2PSriovGfid(obj)
	case "vf-count-cfg":
		return locateVFCountCfg(obj)
	case "vgpu-live-migration":
		return locateLiveMigration(obj)
	case "dc-info-tesla":
		return locateDCInfoTesla(obj)
	case "dc-bw-atomics":
		return locateDCBwAtomics(obj)
	case "dc-bw-cto":
		return locateDCBwCto(obj)
	case "dc-brand-quadro":
		return locateDCBrandQuadro(obj)
	case "dc-gr-ws-caps":
		return locateDCGrWsCaps(obj)
	case "dc-gr-ws-caps-nocaps4":
		site, err := locateDCGrWsCaps(obj)
		if err != nil {
			return nil, err
		}
		if len(site.extraSites) == 0 {
			return nil, fmt.Errorf("dc-gr-ws-caps-nocaps4 sub-site missing: %w", errNotFound)
		}
		sub := site.extraSites[0]
		return &sub, nil
	case "dc-w2-present-pace":
		return locateDCW2PresentPace(obj)
	case "dc-nvenc-unlimited":
		return locateDCNvencUnlimited(obj)
	case "dc-cuda-p0-clocks":
		return locateDCCudaP0Clocks(obj)
	case "mig-gpu-prop":
		return locateMIGGpuProp(obj)
	case "mig-validate":
		return locateMIGValidate(obj)
	case "mig-skyline":
		return locateMIGSkyline(obj)
	case "mig-gb206-table":
		return locateMIGGB206Table(obj)
	case "mig-ugpu-mask":
		return locateMIGUgpuMask(obj)
	case "mig-swizzid-skip":
		return locateMIGSwizzIdSkip(obj)
	case "mig-smc-devid":
		return locateMIGSmcDevId(obj)
	case "mig-gi-create":
		return locateMIGGiCreate(obj)
	case "mig-gi-delete":
		return locateMIGGiDelete(obj)
	case "mig-vf-gi-fallback":
		return locateMIGVfGiFallback(obj)
	case "mig-rollback-status":
		return locateMIGRollbackStatus(obj)
	case "het-shortfall":
		return locateHetShortfall(obj)
	case "swrl-overrun-guard":
		return locateSwrlOverrunGuard(obj)
	case "host-scrub-on-free":
		return locateHostScrubOnFree(obj)
	case "swrl-pf-maxcount":
		return locateSwrlPFMaxCount(obj)
	case "sriov-pf-ctx-hostdev":
		return locateSriovPFCtxHostDev(obj)
	case "sriov-pf-ctx-plugin":
		return locateSriovPFCtxPlugin(obj)
	case "pf-pma-client-ptables":
		return locatePFPMAClientPTables(obj)
	case "vgx-rc-watchdog-restore":
		return locateVgxRCWatchdogRestore(obj)
	case "vgx-power-feature-restore":
		return locateVgxPowerFeatureRestore(obj)
	case "vgx-force-p2p-restore":
		return locateVgxForceP2PRestore(obj)
	case "vgx-timeout-restore":
		return locateVgxTimeoutRestore(obj)
	case "vgx-primary-device-restore":
		return locateVgxPrimaryDeviceRestore(obj)
	case "display-deferred-vblank":
		return locateDisplayDeferredVblank(obj)
	case "display-nvfbc-host":
		return locateDisplayNvFBCHost(obj)
	case "pf-nonsriov-raw-cbc":
		return locatePFNonSriovRawCBC(obj)
	case "pf-profiling-admin-policy":
		return locatePfProfilingAdminPolicy(obj)
	case "kchannel-cleanup-lock":
		return locateKchannelCleanupLock(obj)
	case "kchannel-changrp-remove-lock":
		return locateKchannelChangrpRemoveLock(obj)
	case "vbar2-cachedmaplist-guard":
		return locateVbar2CachedMapListGuard(obj)
	case "vbar2-cpu-invis-eheap-leak":
		return locateVbar2CpuInvisEheapLeak(obj)
	case "vidmem-copy-lock-leak":
		return locateVidmemCopyLockLeak(obj)
	case "kbus-rusd-bar1-lock-leak":
		return locateKbusRusdBar1LockLeak(obj)
	case "kgmmu-shadow-fault-lock-leak":
		return locateKgmmuShadowFaultLockLeak(obj)
	case "eventbuf-enable-lock-leak":
		return locateEventbufEnableLockLeak(obj)
	case "vrrmgr-spinlock-leak-1":
		return locateVrrmgrSpinlockLeak1(obj)
	case "vrrmgr-spinlock-leak-2":
		return locateVrrmgrSpinlockLeak2(obj)
	case "swrl-submit-offset-units":
		return locateSwrlSubmitOffsetUnits(obj)
	case "swrl-chan-remove-null-guard":
		return locateSwrlChanRemoveNullGuard(obj)
	case "memscrub-wait-yield":
		return locateMemscrubWaitYield(obj)
	default:
		return nil, fmt.Errorf("no revision named %s", rowName)
	}
}

func isObjectRowName(name string) bool {
	switch name {
	case "module-gate", "vf-count", "vf-count-cfg", "ada-placement", "ada-slot",
		"type-table-accept", "display-idx39", "config-accept",
		"vgpu-live-migration",
		"dc-info-tesla", "dc-bw-atomics", "dc-bw-cto", "dc-brand-quadro", "dc-gr-ws-caps", "dc-gr-ws-caps-nocaps4",
		"dc-w2-present-pace", "dc-nvenc-unlimited", "dc-cuda-p0-clocks",
		"mig-gpu-prop", "mig-validate", "mig-skyline", "mig-gb206-table", "mig-ugpu-mask", "mig-swizzid-skip", "mig-smc-devid", "mig-gi-create", "mig-gi-delete", "mig-vf-gi-fallback", "mig-rollback-status",
		"het-shortfall",
		"swrl-overrun-guard", "host-scrub-on-free", "swrl-pf-maxcount",
		"sriov-pf-ctx-hostdev", "sriov-pf-ctx-plugin",
		"pf-pma-client-ptables", "vgx-rc-watchdog-restore", "vgx-power-feature-restore",
		"vgx-force-p2p-restore", "vgx-timeout-restore",
		"vgx-primary-device-restore", "display-deferred-vblank", "display-nvfbc-host",
		"pf-nonsriov-raw-cbc", "pf-profiling-admin-policy",
		"kchannel-cleanup-lock", "kchannel-changrp-remove-lock",
		"vbar2-cachedmaplist-guard", "vbar2-cpu-invis-eheap-leak",
		"vidmem-copy-lock-leak", "kbus-rusd-bar1-lock-leak",
		"kgmmu-shadow-fault-lock-leak", "eventbuf-enable-lock-leak",
		"vrrmgr-spinlock-leak-1", "vrrmgr-spinlock-leak-2",
		"swrl-submit-offset-units", "swrl-chan-remove-null-guard",
		"memscrub-wait-yield",
		"p2p-kbus-mask", "p2p-kbus-disp", "p2p-vma-mask", "p2p-vgx-bar1",
		"p2p-status-clean", "p2p-cap-allow", "p2p-cross-gen",
		"p2p-cpu-allow", "p2p-hshub-ada", "p2p-sriov-gfid":
		return true
	default:
		return false
	}
}

// InspectRow locates a single named patch row (any of the 8 host object rows
// or plugin-gr-caps) inside data without mutating it.
func InspectRow(data []byte, rowName string) (*PatchSite, error) {
	if rowName == "scheduler" {
		return inspectScheduler(data)
	}
	if rowName == "plugin-gr-caps" {
		return InspectGrCaps(data)
	}
	if !isObjectRowName(rowName) {
		return nil, fmt.Errorf("no revision named %s", rowName)
	}
	if !isELF64LERel(data) {
		return nil, fmt.Errorf("anchor ada.%s: input is not an x86_64 relocatable ELF object: %w", rowName, errWrongInput)
	}
	obj, err := openTextObj(data, true)
	if err != nil {
		return nil, fmt.Errorf("anchor ada.%s: %w", rowName, err)
	}
	site, err := locateObjectRow(obj, rowName)
	if err != nil {
		return nil, fmt.Errorf("anchor ada.%s: %w", rowName, err)
	}
	return site, nil
}

// admitAdaChain evaluates the ordered 3-row chain (module-gate, vf-count,
// ada-placement) or a single named ada row with exact driver/ada.c semantics.
func admitAdaRows(rows []adaRevision, data []byte, forward bool) (*PatchSite, error) {
	var (
		located       *PatchSite
		locatedIdx    int
		refusedName   string
		refusedReason string
		missingName   string
		missingIdx    int
		missingReason string
		otherName     string
	)
	var cachedObj *relocObj
	var cachedObjErr error
	openedObj := false

	for i, r := range rows {
		var site *PatchSite
		var err error
		if r.name == "plugin-gr-caps" {
			if !isELF64LEDyn(data) {
				continue
			}
			site, err = InspectGrCaps(data)
		} else if isObjectRowName(r.name) {
			if !isELF64LERel(data) {
				continue
			}
			if !openedObj {
				cachedObj, cachedObjErr = openTextObj(data, true)
				openedObj = true
			}
			if cachedObjErr != nil {
				err = cachedObjErr
			} else {
				site, err = locateObjectRow(cachedObj, r.name)
			}
		} else {
			continue
		}

		if err != nil {
			if errors.Is(err, errNotFound) {
				if missingName == "" {
					missingName = r.name
					missingIdx = i
					missingReason = strings.TrimSuffix(err.Error(), ": "+errNotFound.Error())
				}
			} else if refusedName == "" {
				refusedName = r.name
				refusedReason = err.Error()
			}
			continue
		}

		if !forward || !site.Patched {
			if located == nil || (!site.Patched && located.Patched) || (site.Patched && located.Patched) {
				located = site
				locatedIdx = i
			}
		} else if otherName == "" {
			otherName = r.name
		}
	}

	if refusedName != "" {
		return nil, fmt.Errorf("anchor ada.%s: %s", refusedName, refusedReason)
	}
	if missingName != "" && forward && (located == nil || missingIdx < locatedIdx) {
		return nil, fmt.Errorf("anchor ada.%s: %s", missingName, missingReason)
	}
	if located != nil {
		return located, nil
	}
	if otherName != "" {
		return nil, fmt.Errorf("anchor ada.%s: already at output state", otherName)
	}
	if missingName != "" {
		return nil, fmt.Errorf("anchor ada.%s: %s", missingName, missingReason)
	}
	return nil, fmt.Errorf("anchor ada.unknown: this file is neither a NVIDIA host object nor a vGPU plugin")
}

// zeroSiteRelas rewrites every Elf64_Rela entry referenced by s to R_X86_64_NONE.
// When s.zeroRelaFull is set, r_info (both symbol index and type) and r_addend
// are cleared to 0 while preserving r_offset so Linux objtool does not treat a
// stale symbol+addend as a branch destination for rewritten jmp/call sites.
// Otherwise the symbol index and addend are preserved for legacy NOP/XOR sites.
func zeroSiteRelas(dst []byte, s *PatchSite) error {
	le := binary.LittleEndian
	for _, roff := range s.allRelaOffsets() {
		if !inBounds(uint64(len(dst)), roff, 24) {
			return fmt.Errorf("%s: missing or out-of-range Elf64_Rela offset", s.Name)
		}
		if s.zeroRelaFull {
			le.PutUint64(dst[roff+8:roff+16], 0)
			le.PutUint64(dst[roff+16:roff+24], 0)
			continue
		}
		rInfo := le.Uint64(dst[roff+8 : roff+16])
		sym := elf.R_SYM64(rInfo)
		le.PutUint64(dst[roff+8:roff+16], elf.R_INFO(sym, uint32(elf.R_X86_64_NONE)))
	}
	return nil
}

// applySingleSiteEdit mutates dst (a writable copy of the ELF image) for one
// located PatchSite, including secondary sites (ada-slot, p2p-cross-gen),
// extraSites, and relocation zeroing (any site with RelaOffset or RelaOffsets).
func applySingleSiteEdit(dst []byte, site *PatchSite) error {
	if site.Patched {
		return fmt.Errorf("apply requires the unpatched input; %s is already patched", site.Name)
	}
	if site.Width <= 0 || len(site.NewBytes) != site.Width {
		return fmt.Errorf("%s: invalid patch width %d", site.Name, site.Width)
	}
	if !inBounds(uint64(len(dst)), site.FileOffset, uint64(site.Width)) {
		return fmt.Errorf("%s: file is smaller than the patch site", site.Name)
	}
	if site.Name == "ada-slot" {
		if site.site2 == 0 || !inBounds(uint64(len(dst)), site.site2, slotHeapWidth) {
			return fmt.Errorf("ada-slot: missing or out-of-range heap formula site")
		}
		for i := uint64(0); i < slotHeapWidth; i++ {
			dst[site.site2+i] = 0x90
		}
	}
	if site.Name == "p2p-cross-gen" {
		if site.site2 == 0 || !inBounds(uint64(len(dst)), site.site2, uint64(site.Width)) {
			return fmt.Errorf("p2p-cross-gen: missing or out-of-range impl branch site")
		}
		for i := uint64(0); i < uint64(site.Width); i++ {
			dst[site.site2+i] = 0x90
		}
	}
	if site.Name == "display-idx39" && site.RelaOffset == 0 {
		return fmt.Errorf("display-idx39: missing or out-of-range Elf64_Rela offset")
	}
	if err := zeroSiteRelas(dst, site); err != nil {
		return err
	}
	for i := range site.extraSites {
		es := &site.extraSites[i]
		if es.Width <= 0 || len(es.NewBytes) != es.Width {
			return fmt.Errorf("%s: invalid patch width %d", es.Name, es.Width)
		}
		if !inBounds(uint64(len(dst)), es.FileOffset, uint64(es.Width)) {
			return fmt.Errorf("%s: file is smaller than the patch site", es.Name)
		}
		if err := zeroSiteRelas(dst, es); err != nil {
			return err
		}
		copy(dst[es.FileOffset:es.FileOffset+uint64(es.Width)], es.NewBytes)
	}
	copy(dst[site.FileOffset:site.FileOffset+uint64(site.Width)], site.NewBytes)
	return nil
}

func computePatchsetHash(plan PatchPlan, sites []PatchSite) string {
	h := sha256.New()
	fmt.Fprintf(h, "major=%d\nneed_vf_count=%t\nkeep_boot_display=%t\n",
		plan.Major, plan.NeedVFCount, plan.KeepBootDisplay)
	if plan.VFCountCfg {
		fmt.Fprintf(h, "vf_count_cfg=true\n")
	}
	if plan.LiveMigration {
		fmt.Fprintf(h, "live_migration=true\n")
	}
	if plan.DCUnlocks {
		fmt.Fprintf(h, "dc_unlocks=true\n")
	}
	if plan.BlackwellMIG {
		fmt.Fprintf(h, "blackwell_mig=true\n")
	}
	if plan.HetShortfall {
		fmt.Fprintf(h, "het_shortfall=true\n")
	}
	if plan.SkipBinaryScheduler {
		fmt.Fprintf(h, "skip_binary_scheduler=true\n")
	}
	if normP2P, err := normalizeP2PPlan(plan.P2P); err == nil && normP2P != P2POff {
		fmt.Fprintf(h, "p2p=%s\n", normP2P)
	}
	for _, s := range sites {
		fmt.Fprintf(h, "site=%s width=%d old=%x new=%x rela=%t\n",
			s.Name, s.Width, s.OldBytes, s.NewBytes, s.hasRelas())
	}
	return hex.EncodeToString(h.Sum(nil))
}

// PlanRows validates plan and returns the ordered list of nv-kernel.o_binary
// patch row names that PatchObject will locate and apply.
func PlanRows(plan PatchPlan) ([]string, error) {
	if plan.Major != 580 && plan.Major < 620 {
		return nil, fmt.Errorf("unsupported driver major %d (expected 580 or >= 620)", plan.Major)
	}
	p2pMode, err := normalizeP2PPlan(plan.P2P)
	if err != nil {
		return nil, err
	}
	if p2pMode != P2POff && plan.Major != 580 && plan.Major < 620 {
		return nil, fmt.Errorf("--p2p %s requires host driver R580+ (580.x or 620.x); R%d P2P rows are not supported", p2pMode, plan.Major)
	}

	planned := make([]string, 0, 32)
	if !plan.SkipBinaryScheduler {
		planned = append(planned, "scheduler")
	}
	planned = append(planned, "module-gate")
	if plan.VFCountCfg {
		planned = append(planned, "vf-count-cfg")
	} else if plan.NeedVFCount {
		planned = append(planned, "vf-count")
	}
	planned = append(planned, "ada-placement", "ada-slot", "type-table-accept")
	if plan.Major >= 620 {
		planned = append(planned, "config-accept")
	}
	planned = append(planned, ConsumerPFBaselineRows()...)
	planned = append(planned, V065CPURMRows(plan.Major)...)
	if plan.KeepBootDisplay {
		planned = append(planned, "display-idx39")
		planned = append(planned, ConsumerPFDisplayRows()...)
	}
	if plan.LiveMigration {
		planned = append(planned, "vgpu-live-migration")
	}
	if plan.DCUnlocks {
		planned = append(planned, DCFeatureRows...)
	}
	if plan.BlackwellMIG {
		if plan.Major >= 620 {
			planned = append(planned, BlackwellMIG620Rows...)
		} else {
			planned = append(planned, BlackwellMIG580Rows...)
		}
	}
	if plan.HetShortfall {
		planned = append(planned, "het-shortfall")
	}
	switch p2pMode {
	case P2POn:
		planned = append(planned, P2PDeltaSameGenRows()...)
	case P2PCross:
		planned = append(planned, P2PDeltaCrossGenRows()...)
	}
	return DeduplicateRows(planned), nil
}

// PatchObject validates ALL planned rows against the input nv-kernel.o_binary
// bytes in memory before mutating a single byte, then applies every planned
// edit to a fresh copy and returns the patched bytes, every modified site
// (including secondary sites for ada-slot and p2p-cross-gen), and the
// deterministic PatchsetHash.
func PatchObject(data []byte, plan PatchPlan) (*PatchResult, error) {
	planned, err := PlanRows(plan)
	if err != nil {
		return nil, err
	}
	if p2pMode, err := normalizeP2PPlan(plan.P2P); err == nil {
		plan.P2P = p2pMode
	}

	obj, err := openTextObj(data, true)
	if err != nil {
		return nil, fmt.Errorf("nv-kernel.o_binary: %w", err)
	}

	return applyPlannedRows(data, obj, plan, planned)
}

func applyPlannedRows(data []byte, obj *relocObj, plan PatchPlan, planned []string) (*PatchResult, error) {
	planned = DeduplicateRows(planned)
	// Phase 1: Locate and validate EVERY planned row before mutating a single byte.
	located := make([]*PatchSite, 0, len(planned))
	allSites := make([]PatchSite, 0, len(planned)+2)

	for _, name := range planned {
		site, err := locateObjectRow(obj, name)
		if err != nil {
			if name == "dc-bw-cto" && plan.Major < 620 && errors.Is(err, errNotFound) {
				// kbifUpdateCplToWar5656465_GB202 (WAR 5656465) was introduced in R580.178.04+;
				// skip cleanly on older R580 builds where the function does not exist.
				continue
			}
			if name == "p2p-vgx-bar1" && plan.Major < 620 && errors.Is(err, errNotFound) && hasR580StaticBar1WithoutVGX(obj) {
				// Early R580.65.05 predates NVIDIA's hypervisorIsVgxHyper() refusal inside
				// kbusIsStaticBar1Supported_TU102; skip cleanly when that exact stock shape is verified.
				continue
			}
			if name == "swrl-chan-remove-null-guard" && plan.Major >= 620 && errors.Is(err, errNotFound) && hasR620SwrlChanRemoveNullGuard(obj) {
				// Upstream added the pVmsets and pRunlist NULL guards in R620.73.04+;
				// skip cleanly only when that upstream-guarded shape is positively verified.
				continue
			}
			if (name == "vidmem-copy-lock-leak" || name == "kbus-rusd-bar1-lock-leak") && plan.Major < 620 && errors.Is(err, errNotFound) {
				// R620-only regressions absent from R580 builds.
				continue
			}
			if name == "eventbuf-enable-lock-leak" && plan.Major >= 620 && errors.Is(err, errNotFound) {
				// R580-only bug fixed upstream in R620+.
				continue
			}
			return nil, fmt.Errorf("row %s: %w", name, err)
		}
		if site.Patched {
			return nil, fmt.Errorf("row %s: site is already patched", name)
		}
		located = append(located, site)

		primary := *site
		primary.Patched = true
		primary.extraSites = nil
		if len(site.RelaOffsets) > 0 {
			primary.RelaOffsets = append([]uint64(nil), site.RelaOffsets...)
		}
		allSites = append(allSites, primary)

		if name == "ada-slot" {
			heapSite := PatchSite{
				Name:          "ada-slot-heap",
				FileOffset:    site.site2,
				TextOffset:    site.site2TextOffset,
				Width:         slotHeapWidth,
				Function:      site.site2Func,
				Patched:       true,
				OldBytes:      append([]byte(nil), slotFormulaStock[:slotHeapWidth]...),
				NewBytes:      bytes.Repeat([]byte{0x90}, slotHeapWidth),
				funcOffset:    site.site2FuncOffset,
				hasFuncOffset: site.site2HasFuncOffset,
			}
			allSites = append(allSites, heapSite)
		}
		if name == "p2p-cross-gen" {
			implSite := PatchSite{
				Name:          "p2p-cross-gen-impl",
				FileOffset:    site.site2,
				TextOffset:    site.site2TextOffset,
				Width:         site.Width,
				Function:      site.site2Func,
				Patched:       true,
				OldBytes:      append([]byte(nil), site.site2OldBytes...),
				NewBytes:      bytes.Repeat([]byte{0x90}, site.Width),
				funcOffset:    site.site2FuncOffset,
				hasFuncOffset: site.site2HasFuncOffset,
			}
			allSites = append(allSites, implSite)
		}
		for _, es := range site.extraSites {
			sub := es
			sub.Patched = true
			if len(es.RelaOffsets) > 0 {
				sub.RelaOffsets = append([]uint64(nil), es.RelaOffsets...)
			}
			allSites = append(allSites, sub)
		}
	}

	// Verify no planned site overlaps any undeclared live .rela.text relocation
	// and no two sites overlap.
	for i := 0; i < len(allSites); i++ {
		if err := checkNoRelocOverlapExcluding(obj, allSites[i].TextOffset, allSites[i].Width, allSites[i].Name, allSites[i].allRelaOffsets()); err != nil {
			return nil, fmt.Errorf("row %s: %w", allSites[i].Name, err)
		}
		aStart := allSites[i].FileOffset
		aEnd := aStart + uint64(allSites[i].Width)
		for j := i + 1; j < len(allSites); j++ {
			bStart := allSites[j].FileOffset
			bEnd := bStart + uint64(allSites[j].Width)
			if aStart < bEnd && bStart < aEnd {
				return nil, fmt.Errorf("rows %s and %s overlap at file offset 0x%x", allSites[i].Name, allSites[j].Name, aStart)
			}
		}
	}

	// Phase 2: All checks passed; copy and apply edits atomically in memory.
	out := append([]byte(nil), data...)
	for _, site := range located {
		if err := applySingleSiteEdit(out, site); err != nil {
			return nil, err
		}
	}

	return &PatchResult{
		Data:         out,
		Sites:        allSites,
		PatchsetHash: computePatchsetHash(plan, allSites),
	}, nil
}
