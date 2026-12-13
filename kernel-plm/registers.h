/* SPDX-License-Identifier: GPL-2.0-only */
/*
 * BAR0 register offsets for Ampere (GA102..GA107) and Ada (AD102..AD107)
 * SEC2 Booter PLM configuration.
 *
 * Adapted from Zagitta/gpu-unlock (GPL-2.0-only); register offsets follow
 * NVIDIA's open-gpu-kernel-modules 610.43.03 published headers.
 */
#ifndef GS_PLM_REGISTERS_H
#define GS_PLM_REGISTERS_H

#define PLM_PMC_BOOT_0_OFFSET          0x00000000u
#define PLM_PROM_DATA_OFFSET           0x00300000u
#define PLM_BUS_SW_SCRATCH(index)      (0x00001400u + (index) * 4u)
#define PLM_ACR_SCRATCH_OFFSET         PLM_BUS_SW_SCRATCH(14)

#define PLM_GSP_BASE                   0x00110000u
#define PLM_GSP_FBIF_BASE              0x00110600u
#define PLM_GSP_FALCON2_BASE           0x00111000u
#define PLM_SEC2_BASE                  0x00840000u
#define PLM_SEC2_FBIF_BASE             0x00840600u
#define PLM_SEC2_FALCON2_BASE          0x00841000u
#define PLM_FALCON2_WINDOW_SIZE        0x00001000u

#define PLM_FALCON_MAILBOX0_OFFSET     0x00000040u
#define PLM_FALCON_MAILBOX1_OFFSET     0x00000044u
#define PLM_FALCON_FHSTATE_OFFSET      0x0000005cu
#define PLM_FALCON_RM_OFFSET           0x00000084u
#define PLM_FALCON_HWCFG2_OFFSET       0x000000f4u
#define PLM_FALCON_CPUCTL_OFFSET       0x00000100u
#define PLM_FALCON_BOOTVEC_OFFSET      0x00000104u
#define PLM_FALCON_DMACTL_OFFSET       0x0000010cu
#define PLM_FALCON_DMATRFBASE_OFFSET   0x00000110u
#define PLM_FALCON_DMATRFMOFFS_OFFSET  0x00000114u
#define PLM_FALCON_DMATRFCMD_OFFSET    0x00000118u
#define PLM_FALCON_DMATRFFBOFFS_OFFSET 0x0000011cu
#define PLM_FALCON_DMATRFBASE1_OFFSET  0x00000128u
#define PLM_FALCON_CPUCTL_ALIAS_OFFSET 0x00000130u
#define PLM_SEC2_CSBERRSTAT_OFFSET     0x00000244u
#define PLM_FALCON_ENGINE_OFFSET       0x000003c0u
#define PLM_FALCON_RESET_PLM_OFFSET    0x000003c4u
#define PLM_SEC2_RESET_PLM_OFFSET      (PLM_SEC2_BASE + PLM_FALCON_RESET_PLM_OFFSET)

#define PLM_FBIF_TRANSCFG(index)       (0x00000000u + (index) * 4u)
#define PLM_FBIF_CTL_OFFSET            0x00000024u
#define PLM_FALCON2_MOD_SEL_OFFSET             0x00000180u
#define PLM_FALCON2_BROM_CURR_UCODE_ID_OFFSET  0x00000198u
#define PLM_FALCON2_BROM_ENGIDMASK_OFFSET      0x0000019cu
#define PLM_FALCON2_BROM_PARAADDR_OFFSET       0x00000210u
#define PLM_RISCV_BCR_CTRL_OFFSET              0x00000668u

#define PLM_FUSE_SEC2_UCODE1           0x00824140u
#define PLM_FUSE_GSP_UCODE1            0x008241c0u

#define PLM_GFW_PLM_OFFSET             0x00118128u
#define PLM_GFW_BOOT_OFFSET            0x00118234u
#define PLM_GFW_CPUCTL_OFFSET          (PLM_GSP_BASE + PLM_FALCON_CPUCTL_OFFSET)
#define PLM_GFW_FB_SIZE_OFFSET         0x001183a4u
#define PLM_VGA_WORKSPACE_BASE_OFFSET  0x00625f04u
#define PLM_MMU_LOCK_CFG_PLM_OFFSET    0x001fa7c8u
#define PLM_MMU_LOCK_ADDR_LO_OFFSET    0x001fa82cu
#define PLM_MMU_LOCK_ADDR_HI_OFFSET    0x001fa830u
#define PLM_WPR2_ADDR_LO_OFFSET        0x001fa824u
#define PLM_WPR2_ADDR_HI_OFFSET        0x001fa828u
#define PLM_WPR2_ALIGN                 0x00020000u

/* Unified 3/4-slot PLM targets shared across GA10x and AD10x. */
#define PLM_WPR_PLM_OFFSET             0x001fa7c4u
#define PLM_WPR_CFG_PLM_OFFSET         0x001fa7ccu
#define PLM_WPR_CFG_OPEN_VAL           0xfffff0ffu
#define PLM_XVE_SRIOV_ARI_OFFSET       0x00088fecu /* guards 0x08871C */
#define PLM_XVE_VF_BAR1_OFFSET         0x00088fe8u /* guards 0x088CE0 */
#define PLM_FEAT_OVR_OFFSET            0x00823804u /* guards 0x0082381C / 0x00823820 */
#define PLM_OPEN_VAL                   0xffffffffu

#endif
