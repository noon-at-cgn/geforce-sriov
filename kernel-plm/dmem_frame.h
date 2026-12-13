/* SPDX-License-Identifier: GPL-2.0-only */
/*
 * SEC2 Booter DMEM parameter image builder for GA10x/AD10x PLM configuration.
 * Adapted from Zagitta/gpu-unlock (GPL-2.0-only).
 */
#ifndef GS_PLM_DMEM_FRAME_H
#define GS_PLM_DMEM_FRAME_H

#include <linux/types.h>

#include "prep.h"

#define PLM_PROGRAM_MAX_WRITES 8

struct plm_program_word {
	u32 offset;
	u32 value;
};

struct plm_reg_write {
	u32 addr;
	u32 value;
	u32 expect;
	bool optional;
};

struct plm_program_slot {
	u32 value_off;
	u32 address_off;
};

enum plm_completion_mode {
	PLM_COMPLETE_HALT_RESET_PLM,
	PLM_COMPLETE_HALT_RESET_PLM_MARKER,
};

struct plm_program {
	const char *name;
	u32 size;
	u32 fill;
	const struct plm_program_slot *slots;
	size_t writes;
	const struct plm_program_word *words;
	size_t word_count;
	enum plm_completion_mode completion;
	u32 marker;
};

int plm_program_check(const struct plm_program *prog);
int plm_program_build(const struct plm_program *prog, u8 *image,
		      const struct plm_reg_write *writes, size_t count);

#endif
