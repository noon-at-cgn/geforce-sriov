package driver

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/noon-at-cgn/geforce-sriov/internal/config"
	"github.com/noon-at-cgn/geforce-sriov/internal/devices"
	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
)

func sampleUVMAmpereCEC(is620 bool) string {
	extraAssert := ""
	if is620 {
		extraAssert = "        UVM_ASSERT(uvm_aperture_is_peer(aperture));\n"
	}
	return fmt.Sprintf(`static NvU32 ce_aperture(uvm_aperture_t aperture)
{
    BUILD_BUG_ON(HWCONST(C6B5, SET_SRC_PHYS_MODE, TARGET, LOCAL_FB) !=
                 HWCONST(C6B5, SET_DST_PHYS_MODE, TARGET, LOCAL_FB));
    BUILD_BUG_ON(HWCONST(C6B5, SET_SRC_PHYS_MODE, TARGET, COHERENT_SYSMEM) !=
                 HWCONST(C6B5, SET_DST_PHYS_MODE, TARGET, COHERENT_SYSMEM));
    BUILD_BUG_ON(HWCONST(C6B5, SET_SRC_PHYS_MODE, TARGET, PEERMEM) !=
                 HWCONST(C6B5, SET_DST_PHYS_MODE, TARGET, PEERMEM));

    if (aperture == UVM_APERTURE_SYS) {
        return HWCONST(C6B5, SET_SRC_PHYS_MODE, TARGET, COHERENT_SYSMEM);
    }
    else if (aperture == UVM_APERTURE_VID) {
        return HWCONST(C6B5, SET_SRC_PHYS_MODE, TARGET, LOCAL_FB);
    }
    else {
%s        return HWCONST(C6B5, SET_SRC_PHYS_MODE, TARGET, PEERMEM) |
               HWVALUE(C6B5, SET_SRC_PHYS_MODE, FLA, 0) |
               HWVALUE(C6B5, SET_SRC_PHYS_MODE, PEER_ID, UVM_APERTURE_PEER_ID(aperture));
    }
}
`, extraAssert)
}

func sampleUVMTuringMMUC(is620 bool) string {
	peerCond := "aperture >= UVM_APERTURE_PEER_0 && aperture <= UVM_APERTURE_PEER_7"
	if is620 {
		peerCond = "uvm_aperture_is_peer(aperture)"
	}
	return fmt.Sprintf(`static NvU64 make_pte_turing(uvm_aperture_t aperture, NvU64 address, uvm_prot_t prot, NvU64 flags)
{
    NvU8 aperture_bits = 0;
    NvU64 pte_bits = 0;

    // aperture 2:1
    if (aperture == UVM_APERTURE_SYS)
        aperture_bits = NV_MMU_VER2_PTE_APERTURE_SYSTEM_COHERENT_MEMORY;
    else if (aperture == UVM_APERTURE_VID)
        aperture_bits = NV_MMU_VER2_PTE_APERTURE_VIDEO_MEMORY;
    else if (%s)
        aperture_bits = NV_MMU_VER2_PTE_APERTURE_PEER_MEMORY;
    else
        UVM_ASSERT_MSG(0, "Invalid aperture: %%d\n", aperture);

    // atomic disable 7:7
    if (prot == UVM_PROT_READ_WRITE_ATOMIC)
        pte_bits |= HWCONST64(_MMU_VER2, PTE, ATOMIC_DISABLE, FALSE);
    else
        pte_bits |= HWCONST64(_MMU_VER2, PTE, ATOMIC_DISABLE, TRUE);

    address >>= NV_MMU_VER2_PTE_ADDRESS_SHIFT;
    if (aperture == UVM_APERTURE_SYS) {
        // sys address 53:8
        pte_bits |= HWVALUE64(_MMU_VER2, PTE, ADDRESS_SYS, address);
    }
    else {
        pte_bits |= HWVALUE64(_MMU_VER2, PTE, ADDRESS_VID, address);
    }
    return pte_bits;
}
`, peerCond)
}

const sampleUVMAmpereHostC = `void uvm_hal_ampere_host_l2_invalidate(uvm_push_t *push, uvm_aperture_t aperture)
{
    uvm_gpu_t *gpu = uvm_push_get_gpu(push);
    NvU32 aperture_value;

    if (aperture == UVM_APERTURE_SYS) {
        aperture_value = HWCONST(C56F, MEM_OP_D, OPERATION, L2_SYSMEM_INVALIDATE);
    }
    else if (uvm_aperture_is_peer(aperture)) {
        aperture_value = HWCONST(C56F, MEM_OP_D, OPERATION, L2_PEERMEM_INVALIDATE);
    }
    else {
        UVM_ASSERT_MSG(false, "Invalid aperture_type %d\n", aperture);
        return;
    }
}
`

const sampleUVMHalTypesH580 = `typedef enum
{
    UVM_APERTURE_SYS,
    UVM_APERTURE_SYS_NON_COHERENT,
    UVM_APERTURE_VID,
    UVM_APERTURE_DEFAULT,
    UVM_APERTURE_MAX
} uvm_aperture_t;

const char *uvm_aperture_string(uvm_aperture_t aperture);

static bool uvm_aperture_is_peer(uvm_aperture_t aperture)
{
    return (aperture >= UVM_APERTURE_PEER_0) && (aperture < UVM_APERTURE_PEER_MAX);
}
`

const sampleUVMGpuH580 = `typedef struct uvm_parent_gpu_peer_struct
{
    // iff max(gpu_id_1, gpu_id_2) is EGM-enabled.
    NvU8 egm_peer_ids[2];

    // The link type between the peer parent GPUs, currently either PCIe or
    // NVLINK.
    uvm_gpu_link_type_t link_type;
} uvm_parent_gpu_peer_t;

// They must not be the same gpu.
uvm_aperture_t uvm_gpu_peer_aperture(uvm_gpu_t *local_gpu, uvm_gpu_t *remote_gpu);

// Returns the physical address for use by accessing_gpu of a vidmem allocation
`

const sampleUVMGpuC580 = `static uvm_aperture_t parent_gpu_peer_aperture(uvm_parent_gpu_t *local,
                                               uvm_parent_gpu_t *remote,
                                               uvm_parent_gpu_peer_t *parent_peer_caps)
{
    size_t peer_index;

    if (uvm_parent_id_value(local->id) < uvm_parent_id_value(remote->id))
        peer_index = 0;
    else
        peer_index = 1;

    return UVM_APERTURE_PEER(parent_peer_caps->peer_ids[peer_index]);
}

static NV_STATUS parent_peers_init(uvm_parent_gpu_t *parent_gpu0,
                                   uvm_parent_gpu_t *parent_gpu1,
                                   uvm_parent_gpu_peer_t *parent_peer_caps)
{
    // check for peer-to-peer compatibility (PCI-E or NvLink).
    link_type = get_gpu_link_type(p2p_caps_params.p2pLink);
    if (link_type == UVM_GPU_LINK_INVALID || link_type == UVM_GPU_LINK_C2C) {
        status = NV_ERR_NOT_SUPPORTED;
        goto cleanup;
    }

    status = init_procfs_parent_peer_files(parent_gpu0, parent_gpu1);
    if (status != NV_OK)
        goto cleanup;

    parent_peer_caps->optimalNvlinkWriteCEs[0] = p2p_caps_params.optimalNvlinkWriteCEs[0];
    parent_peer_caps->optimalNvlinkWriteCEs[1] = p2p_caps_params.optimalNvlinkWriteCEs[1];

    return NV_OK;

cleanup:
    return status;
}

uvm_aperture_t uvm_gpu_peer_aperture(uvm_gpu_t *local_gpu, uvm_gpu_t *remote_gpu)
{
    uvm_parent_gpu_peer_t *parent_peer_caps;

    parent_peer_caps = parent_gpu_peer_caps(local_gpu->parent, remote_gpu->parent);
    return parent_gpu_peer_aperture(local_gpu->parent, remote_gpu->parent, parent_peer_caps);
}

uvm_gpu_phys_address_t uvm_gpu_peer_phys_address(uvm_gpu_t *owning_gpu, NvU64 address, uvm_gpu_t *accessing_gpu)
{
    uvm_aperture_t aperture = uvm_gpu_peer_aperture(accessing_gpu, owning_gpu);

    if (uvm_parent_gpus_are_direct_connected(accessing_gpu->parent, owning_gpu->parent))
        address += owning_gpu->parent->peer_address_info.peer_gpa_memory_window_start;
    else if (uvm_parent_gpus_are_nvswitch_connected(accessing_gpu->parent, owning_gpu->parent))
        address += owning_gpu->parent->nvswitch_info.fabric_memory_window_start;

    return uvm_gpu_phys_address(aperture, address);
}

NvU64 uvm_gpu_peer_ref_count(const uvm_gpu_t *gpu0, const uvm_gpu_t *gpu1)
{
    return gpu_peer_caps(gpu0, gpu1)->ref_count;
}

bool uvm_gpu_address_is_peer(uvm_gpu_t *gpu, uvm_gpu_address_t address)
{
    if (address.is_virtual) {
        return false;
    }
    else {
        if (uvm_aperture_is_peer(address.aperture)) {
            uvm_spin_unlock(&gpu->peer_info.peer_gpu_lock);

            return true;
        } else if (address.aperture == UVM_APERTURE_SYS) {
            bool is_peer = false;

            // GPU uses DMA addresses, which might be translated by IOMMU/SMMU,
            // either inline, or via ATS.
            phys_addr = dma_to_phys(&gpu->parent->pci_dev->dev, (dma_addr_t)address.address);
            return is_peer;
        }
    }
    return false;
}
`

const sampleUVMMmuC580 = `NV_STATUS uvm_mmu_create_peer_identity_mappings(uvm_gpu_t *gpu, uvm_gpu_t *peer)
{
    NvU64 page_size;
    NvU64 size;
    uvm_aperture_t aperture;
    NvU64 phys_offset;
    uvm_gpu_identity_mapping_t *peer_mapping;

    UVM_ASSERT(gpu->parent->peer_copy_mode < UVM_GPU_PEER_COPY_MODE_COUNT);

    if (gpu->parent->peer_copy_mode != UVM_GPU_PEER_COPY_MODE_VIRTUAL || peer->mem_info.size == 0)
        return NV_OK;

    aperture = uvm_gpu_peer_aperture(gpu, peer);
    page_size = mmu_biggest_page_size(&gpu->address_space_tree, aperture);
    size = UVM_ALIGN_UP(peer->mem_info.max_allocatable_address + 1, page_size);
    peer_mapping = uvm_gpu_get_peer_mapping(gpu, peer->id);
    phys_offset = 0ULL;

    if (uvm_parent_gpus_are_nvswitch_connected(gpu->parent, peer->parent)) {
        // Add the 47-bit physical address routing bits for this peer to the
        // generated PTEs
        phys_offset = peer->parent->nvswitch_info.fabric_memory_window_start;
    }

    UVM_ASSERT(page_size);
    UVM_ASSERT(size);
    return NV_OK;
}
`

const sampleUVMHopperCEC580 = `#include "uvm_conf_computing.h"
#include "clc8b5.h"

static NvU32 ce_aperture(uvm_aperture_t aperture)
{
    BUILD_BUG_ON(HWCONST(C8B5, SET_SRC_PHYS_MODE, TARGET, LOCAL_FB) !=
                 HWCONST(C8B5, SET_DST_PHYS_MODE, TARGET, LOCAL_FB));
    BUILD_BUG_ON(HWCONST(C8B5, SET_SRC_PHYS_MODE, TARGET, COHERENT_SYSMEM) !=
                 HWCONST(C8B5, SET_DST_PHYS_MODE, TARGET, COHERENT_SYSMEM));
    BUILD_BUG_ON(HWCONST(C8B5, SET_SRC_PHYS_MODE, TARGET, PEERMEM) !=
                 HWCONST(C8B5, SET_DST_PHYS_MODE, TARGET, PEERMEM));

    if (aperture == UVM_APERTURE_SYS) {
        return HWCONST(C8B5, SET_SRC_PHYS_MODE, TARGET, COHERENT_SYSMEM);
    }
    else if (aperture == UVM_APERTURE_VID) {
        return HWCONST(C8B5, SET_SRC_PHYS_MODE, TARGET, LOCAL_FB);
    }
    else {
        return HWCONST(C8B5, SET_SRC_PHYS_MODE, TARGET, PEERMEM) |
               HWVALUE(C8B5, SET_SRC_PHYS_MODE, FLA, 0) |
               HWVALUE(C8B5, SET_SRC_PHYS_MODE, PEER_ID, UVM_APERTURE_PEER_ID(aperture));
    }
}
`

func addFakeUVMSourceFiles(fh *sys.FakeHost, uvmDir string, is620 bool) {
	fh.AddFile(filepath.Join(uvmDir, "uvm_ampere_ce.c"), sampleUVMAmpereCEC(is620))
	fh.AddFile(filepath.Join(uvmDir, "uvm_turing_mmu.c"), sampleUVMTuringMMUC(is620))
	fh.AddFile(filepath.Join(uvmDir, "uvm_ampere_host.c"), sampleUVMAmpereHostC)
	if !is620 {
		fh.AddFile(filepath.Join(uvmDir, "uvm_hal_types.h"), sampleUVMHalTypesH580)
		fh.AddFile(filepath.Join(uvmDir, "uvm_gpu.h"), sampleUVMGpuH580)
		fh.AddFile(filepath.Join(uvmDir, "uvm_gpu.c"), sampleUVMGpuC580)
		fh.AddFile(filepath.Join(uvmDir, "uvm_mmu.c"), sampleUVMMmuC580)
		fh.AddFile(filepath.Join(uvmDir, "uvm_hopper_ce.c"), sampleUVMHopperCEC580)
	}
}

func TestUVMBAR1P2P_ApplyEmbeddedPatches_R580AndR620(t *testing.T) {
	t.Run("R620_PartA_And_FailClosedReapply", func(t *testing.T) {
		fh := sys.NewFakeHost()
		tree := "/work/r620"
		addFakeUVMSourceFiles(fh, filepath.Join(tree, "nvidia-uvm"), true)

		if err := ApplyEmbeddedPatch(fh, tree, "uvm-ada-bar1-sys-noncoherent.patch", nil); err != nil {
			t.Fatalf("ApplyEmbeddedPatch(Part A on R620): %v", err)
		}

		ampCE, _ := fh.ReadFile(filepath.Join(tree, "nvidia-uvm", "uvm_ampere_ce.c"))
		if !strings.Contains(string(ampCE), "else if (aperture == UVM_APERTURE_SYS_NON_COHERENT)") ||
			!strings.Contains(string(ampCE), "HWCONST(C6B5, SET_SRC_PHYS_MODE, TARGET, NONCOHERENT_SYSMEM)") {
			t.Fatalf("uvm_ampere_ce.c missing NONCOHERENT_SYSMEM branch:\n%s", string(ampCE))
		}
		turMMU, _ := fh.ReadFile(filepath.Join(tree, "nvidia-uvm", "uvm_turing_mmu.c"))
		if !strings.Contains(string(turMMU), "NV_MMU_VER2_PTE_APERTURE_SYSTEM_NON_COHERENT_MEMORY") ||
			!strings.Contains(string(turMMU), "if (prot == UVM_PROT_READ_WRITE_ATOMIC && aperture != UVM_APERTURE_SYS_NON_COHERENT)") ||
			!strings.Contains(string(turMMU), "if (aperture == UVM_APERTURE_SYS || aperture == UVM_APERTURE_SYS_NON_COHERENT)") {
			t.Fatalf("uvm_turing_mmu.c missing VER2 non-coherent PTE encoding:\n%s", string(turMMU))
		}
		ampHost, _ := fh.ReadFile(filepath.Join(tree, "nvidia-uvm", "uvm_ampere_host.c"))
		if !strings.Contains(string(ampHost), "if (aperture == UVM_APERTURE_SYS || aperture == UVM_APERTURE_SYS_NON_COHERENT)") {
			t.Fatalf("uvm_ampere_host.c missing L2 invalidate non-coherent check:\n%s", string(ampHost))
		}

		// Re-applying to an already-patched tree must fail closed without mutating files.
		if err := ApplyEmbeddedPatch(fh, tree, "uvm-ada-bar1-sys-noncoherent.patch", nil); err == nil {
			t.Fatalf("expected second ApplyEmbeddedPatch(Part A) to fail closed")
		}
		ampCEAfter, _ := fh.ReadFile(filepath.Join(tree, "nvidia-uvm", "uvm_ampere_ce.c"))
		if string(ampCEAfter) != string(ampCE) {
			t.Fatalf("failed re-apply mutated uvm_ampere_ce.c")
		}
	})

	t.Run("R580_PartA_And_PartB_And_FailClosedReapply", func(t *testing.T) {
		fh := sys.NewFakeHost()
		tree := "/work/r580"
		addFakeUVMSourceFiles(fh, filepath.Join(tree, "nvidia-uvm"), false)

		if err := ApplyEmbeddedPatch(fh, tree, "uvm-ada-bar1-sys-noncoherent.patch", nil); err != nil {
			t.Fatalf("ApplyEmbeddedPatch(Part A on R580): %v", err)
		}
		if err := ApplyEmbeddedPatch(fh, tree, "uvm-r580-bar1-p2p.patch", nil); err != nil {
			t.Fatalf("ApplyEmbeddedPatch(Part B on R580): %v", err)
		}

		checks := map[string][]string{
			"uvm_hal_types.h": {"static inline bool uvm_aperture_is_sys(uvm_aperture_t aperture)"},
			"uvm_gpu.h": {
				"NvU64 bar1_p2p_dma_base_address[2];",
				"NvU64 bar1_p2p_dma_size[2];",
				"NvU64 uvm_gpu_peer_bar1_dma_size(uvm_gpu_t *local_gpu, uvm_gpu_t *remote_gpu);",
			},
			"uvm_gpu.c": {
				"if (parent_peer_caps->bar1_p2p_dma_size[peer_index] != 0)",
				"return UVM_APERTURE_SYS_NON_COHERENT;",
				"if (p2p_caps_params.bar1DmaSize[0] < UVM_ALIGN_DOWN(need0, UVM_PAGE_SIZE_2M))",
				"if (p2p_caps_params.bar1DmaSize[1] < UVM_ALIGN_DOWN(need1, UVM_PAGE_SIZE_2M))",
				"p2p_caps_params.bar1DmaSize[0] == 0 && p2p_caps_params.peerIds[0] >= UVM_APERTURE_PEER_MAX",
				"parent_peer_caps->bar1_p2p_dma_base_address[0] = p2p_caps_params.bar1DmaAddress[0];",
				"NvU64 uvm_gpu_peer_bar1_dma_size(uvm_gpu_t *local_gpu, uvm_gpu_t *remote_gpu)",
				"UVM_ASSERT(address < dma_size);",
				"uvm_global_set_fatal_error(NV_ERR_INVALID_ADDRESS);",
				"address += parent_peer_caps->bar1_p2p_dma_base_address[peer_index];",
				"static bool gpu_phys_address_is_bar1p2p_peer(uvm_gpu_t *gpu, uvm_gpu_phys_address_t address)",
				"} else if (uvm_aperture_is_sys(address.aperture)) {",
			},
			"uvm_mmu.c": {
				"uvm_gpu_phys_address_t phys_address;",
				"NvU64 bar1_size = 0;",
				"phys_address = uvm_gpu_peer_phys_address(peer, 0, gpu);",
				"bar1_size = uvm_gpu_peer_bar1_dma_size(gpu, peer);",
				"bar1_size < UVM_ALIGN_DOWN(need, UVM_PAGE_SIZE_2M)",
				"NvU64 bar1_aligned = UVM_ALIGN_DOWN(bar1_size, page_size);",
				"size = min(size, bar1_aligned);",
			},
			"uvm_hopper_ce.c": {
				"#ifndef NVC8B5_SET_SRC_PHYS_MODE_TARGET_NONCOHERENT_SYSMEM",
				"HWCONST(C8B5, SET_SRC_PHYS_MODE, TARGET, NONCOHERENT_SYSMEM)",
			},
		}
		for file, needles := range checks {
			raw, err := fh.ReadFile(filepath.Join(tree, "nvidia-uvm", file))
			if err != nil {
				t.Fatalf("read %s: %v", file, err)
			}
			for _, needle := range needles {
				if !strings.Contains(string(raw), needle) {
					t.Errorf("%s missing %q", file, needle)
				}
			}
		}

		// Re-applying Part B must fail closed without mutating files.
		gpuBefore, _ := fh.ReadFile(filepath.Join(tree, "nvidia-uvm", "uvm_gpu.c"))
		if err := ApplyEmbeddedPatch(fh, tree, "uvm-r580-bar1-p2p.patch", nil); err == nil {
			t.Fatalf("expected second ApplyEmbeddedPatch(Part B) to fail closed")
		}
		gpuAfter, _ := fh.ReadFile(filepath.Join(tree, "nvidia-uvm", "uvm_gpu.c"))
		if string(gpuAfter) != string(gpuBefore) {
			t.Fatalf("failed re-apply mutated uvm_gpu.c")
		}
	})
}

func TestUVMBAR1P2P_SourcePatchesHashGating(t *testing.T) {
	adaBDF, _ := devices.ParseBDF("0000:03:00.0")
	bwBDF, _ := devices.ParseBDF("0000:04:00.0")

	partAV1, err := defaultSourcePatchReader("uvm-ada-bar1-sys-noncoherent.patch")
	if err != nil {
		t.Fatalf("read uvm-ada-bar1-sys-noncoherent.patch: %v", err)
	}
	partBV1, err := defaultSourcePatchReader("uvm-r580-bar1-p2p.patch")
	if err != nil {
		t.Fatalf("read uvm-r580-bar1-p2p.patch: %v", err)
	}

	curA, curB := partAV1, partBV1
	reader := func(name string) ([]byte, error) {
		switch name {
		case "uvm-ada-bar1-sys-noncoherent.patch":
			return curA, nil
		case "uvm-r580-bar1-p2p.patch":
			return curB, nil
		default:
			return defaultSourcePatchReader(name)
		}
	}

	assertSensitivity := func(t *testing.T, cfg config.Config, driverVer string, wantA, wantB bool) {
		t.Helper()
		curA, curB = partAV1, partBV1
		base := ComputeSourcePatchesHash(cfg, driverVer, "", reader)

		curA = append(append([]byte(nil), partAV1...), []byte("\n/* A */\n")...)
		gotA := ComputeSourcePatchesHash(cfg, driverVer, "", reader) != base
		curA = partAV1

		curB = append(append([]byte(nil), partBV1...), []byte("\n/* B */\n")...)
		gotB := ComputeSourcePatchesHash(cfg, driverVer, "", reader) != base
		curB = partBV1

		if gotA != wantA || gotB != wantB {
			t.Fatalf("driver=%s hostCUDA=%v p2p=%q bdfs=%d: sensitivity (PartA=%v, PartB=%v), want (%v, %v)",
				driverVer, cfg.HostCUDA, cfg.P2P, len(cfg.BDFs), gotA, gotB, wantA, wantB)
		}
	}

	multi := config.Default()
	multi.BDFs = []devices.BDF{adaBDF, bwBDF}
	multi.HostCUDA = true
	multi.P2P = config.P2PCross

	// Multi-GPU R580 + HostCUDA + P2P=cross -> BOTH Part A and Part B tracked.
	assertSensitivity(t, multi, "580.196.09", true, true)
	// Multi-GPU R620 + HostCUDA + P2P=cross -> ONLY Part A tracked.
	assertSensitivity(t, multi, "620.70.04", true, false)

	// P2P=on on multi-GPU R580 & R620 -> same gating.
	multiOn := multi
	multiOn.P2P = config.P2POn
	assertSensitivity(t, multiOn, "580.159.01", true, true)
	assertSensitivity(t, multiOn, "620.70.04", true, false)
	// Pre-R580 gracefully degrades p2p=on to off -> NEITHER tracked.
	assertSensitivity(t, multiOn, "570.124.03", false, false)

	// P2P=off -> NEITHER tracked on R580 or R620.
	multiOff := multi
	multiOff.P2P = config.P2POff
	assertSensitivity(t, multiOff, "580.196.09", false, false)
	assertSensitivity(t, multiOff, "620.70.04", false, false)

	// HostCUDA=false -> NEITHER tracked even with P2P=cross.
	noCUDA := multi
	noCUDA.HostCUDA = false
	assertSensitivity(t, noCUDA, "580.196.09", false, false)
	assertSensitivity(t, noCUDA, "620.70.04", false, false)

	// Single-GPU host -> EffectiveP2PMode is off -> NEITHER tracked.
	single := multi
	single.BDFs = []devices.BDF{adaBDF}
	assertSensitivity(t, single, "580.196.09", false, false)
	assertSensitivity(t, single, "620.70.04", false, false)
}

func TestUVMBAR1P2P_PrepareEndToEnd_R580_R620_P2POff_Idempotent(t *testing.T) {
	ctx := context.Background()
	adaBDF, _ := devices.ParseBDF("0000:03:00.0")
	bwBDF, _ := devices.ParseBDF("0000:04:00.0")
	cards := []CardInfo{
		{BDF: adaBDF, Device: devices.Entry(0x2704), FBTotalMiB: 12288},
		{BDF: bwBDF, Device: devices.Entry(0x2d04), FBTotalMiB: 16303},
	}

	runCase := func(t *testing.T, driverVer, guestVer, p2pMode string, wantPartA, wantPartB bool) {
		t.Helper()
		is620 := devices.VersionMajor(driverVer) >= 600
		kver := "7.0.14-16-pve"
		fh := setupFakeDriverHost(t, kver, driverVer, ".ko")
		guestDir := "/var/lib/geforce-sriov/nvidia/guest-" + guestVer
		addFakeGuestKernelTree(fh, guestDir, guestVer, is620)

		var sawPartAInScratch, sawPartBInScratch bool
		baseExec := fh.ExecEnvHandler
		fh.ExecEnvHandler = func(env []string, dir, name string, args []string) (sys.ExecResult, error) {
			if name == "make" {
				if raw, err := fh.ReadFile(filepath.Join(dir, "nvidia-uvm", "uvm_ampere_ce.c")); err == nil {
					sawPartAInScratch = strings.Contains(string(raw), "NONCOHERENT_SYSMEM")
				}
				if raw, err := fh.ReadFile(filepath.Join(dir, "nvidia-uvm", "uvm_gpu.c")); err == nil {
					sawPartBInScratch = strings.Contains(string(raw), "gpu_phys_address_is_bar1p2p_peer")
				}
			}
			return baseExec(env, dir, name, args)
		}

		requested := map[string]int{}
		reader := func(name string) ([]byte, error) {
			requested[name]++
			if !wantPartA && name == "uvm-ada-bar1-sys-noncoherent.patch" {
				return nil, fmt.Errorf("unexpected request for %s", name)
			}
			if !wantPartB && name == "uvm-r580-bar1-p2p.patch" {
				return nil, fmt.Errorf("unexpected request for %s", name)
			}
			return defaultSourcePatchReader(name)
		}

		cfg := config.Default()
		cfg.BDFs = []devices.BDF{adaBDF, bwBDF}
		cfg.HostCUDA = true
		cfg.HostDisplay = config.HostDisplayOff
		cfg.P2P = p2pMode

		opts := PrepareOptions{
			Config:            cfg,
			Cards:             cards,
			LinuxGuestRunPath: guestDir,
			LinuxGuestVersion: guestVer,
			Patcher:           &fakePatcher{},
			SourcePatchReader: reader,
		}

		res1, err := Prepare(ctx, fh, opts)
		if err != nil {
			t.Fatalf("Prepare #1 (%s p2p=%s): %v", driverVer, p2pMode, err)
		}
		if res1.AlreadyPrepared {
			t.Fatalf("Prepare #1 unexpectedly AlreadyPrepared")
		}
		if sawPartAInScratch != wantPartA {
			t.Fatalf("scratch PartA applied = %v, want %v", sawPartAInScratch, wantPartA)
		}
		if sawPartBInScratch != wantPartB {
			t.Fatalf("scratch PartB applied = %v, want %v", sawPartBInScratch, wantPartB)
		}

		// Second Prepare must hit fast-path idempotently without rebuilding.
		res2, err := Prepare(ctx, fh, opts)
		if err != nil {
			t.Fatalf("Prepare #2 (%s p2p=%s): %v", driverVer, p2pMode, err)
		}
		if !res2.AlreadyPrepared {
			t.Fatalf("Prepare #2 (%s p2p=%s): expected AlreadyPrepared=true (idempotent fast-path)", driverVer, p2pMode)
		}
	}

	t.Run("R580_P2PCross_AppliesPartAAndPartB", func(t *testing.T) {
		runCase(t, "580.196.09", "580.196.11", config.P2PCross, true, true)
	})
	t.Run("R620_P2PCross_AppliesPartAOnly", func(t *testing.T) {
		runCase(t, "620.70.04", "620.73.04", config.P2PCross, true, false)
	})
	t.Run("R580_P2POff_SkipsBothUVMPatches", func(t *testing.T) {
		runCase(t, "580.196.09", "580.196.11", config.P2POff, false, false)
	})
	t.Run("R620_P2POff_SkipsBothUVMPatches", func(t *testing.T) {
		runCase(t, "620.70.04", "620.73.04", config.P2POff, false, false)
	})
}
