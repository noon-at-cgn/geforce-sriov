/* SPDX-License-Identifier: GPL-2.0-only */
/*
 * Ampere (GA102..GA107) and Ada (AD102..AD107) SEC2 Booter PLM recipes and
 * pinned firmware integrity descriptors.
 *
 * Adapted from Zagitta/gpu-unlock (GPL-2.0-only).
 */
#ifndef GS_PLM_RECIPES_H
#define GS_PLM_RECIPES_H

#include <linux/types.h>

#include "dmem_frame.h"
#include "sha256.h"

#define PLM_DEFAULT_FW_PREFIX "geforce-sriov/booter"
#define PLM_PINNED_GSP_SIZE   84277400u

struct plm_write_table {
	const struct plm_reg_write *entries;
	size_t count;
};

struct plm_booter_expect {
	u32 image_size, num_sigs, sig_bytes;
	u32 os_data_off, os_data_size, app_code_size, patch_loc;
	u32 ucode_id;
};

struct plm_booter_desc {
	const char *file;
	size_t file_size;
	u8 sha256[PLM_SHA256_DIGEST_SIZE];
	struct plm_booter_expect expect;
	const struct plm_program *program;
};

struct plm_fw_desc {
	const char *gsp;
	const char *boot;
	u32 boot_size;
	u8 boot_sha256[PLM_SHA256_DIGEST_SIZE];
	const char *desc;
	u32 desc_size;
	u8 desc_sha256[PLM_SHA256_DIGEST_SIZE];
	const char *signature_section;
};

struct plm_family {
	const char *name;
	const struct plm_fw_desc *fw;
	const struct plm_booter_desc *booter;
	const u32 *chips;
	size_t chip_count;
};

extern const u8 plm_pinned_gsp_sha256[PLM_SHA256_DIGEST_SIZE];

const struct plm_family *plm_family_for_pci_id(u16 device);
bool plm_family_matches_chip(const struct plm_family *fam, u32 chip);
struct plm_write_table plm_table_for_config(bool tensor_fp32);

#endif
