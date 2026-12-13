// SPDX-License-Identifier: GPL-2.0-only
/*
 * SEC2 Booter DMEM parameter image builder for GA10x/AD10x PLM configuration.
 * Adapted from Zagitta/gpu-unlock (GPL-2.0-only).
 */
#include <linux/errno.h>

#include "diagnostic.h"
#include "dmem_frame.h"

static void put_le32(u8 *image, u32 offset, u32 value)
{
	unsigned int i;

	for (i = 0; i < 4; i++)
		image[offset + i] = (u8)(value >> (8 * i));
}

int plm_program_check(const struct plm_program *prog)
{
	size_t i;

	if (!prog || !prog->name || !prog->size || (prog->size & 3) ||
	    !prog->writes || prog->writes > PLM_PROGRAM_MAX_WRITES ||
	    !prog->slots || (prog->word_count && !prog->words))
		return PLM_DIAG(-EINVAL);
	for (i = 0; i < prog->writes; i++) {
		if ((prog->slots[i].value_off &&
		     prog->slots[i].value_off > prog->size - 4) ||
		    (prog->slots[i].address_off &&
		     prog->slots[i].address_off > prog->size - 4))
			return PLM_DIAG(-EINVAL);
	}
	for (i = 0; i < prog->word_count; i++) {
		if (prog->words[i].offset > prog->size - 4)
			return PLM_DIAG(-EINVAL);
	}
	return 0;
}

int plm_program_build(const struct plm_program *prog, u8 *image,
		      const struct plm_reg_write *writes, size_t count)
{
	u32 offset;
	size_t i;
	int ret;

	if (!image)
		return PLM_DIAG(-EINVAL);
	ret = plm_program_check(prog);
	if (ret)
		return ret;
	if (count > prog->writes || (count && !writes))
		return PLM_DIAG(-EINVAL);
	for (offset = 0; offset < prog->size; offset += 4)
		put_le32(image, offset, prog->fill);
	for (i = 0; i < prog->word_count; i++)
		put_le32(image, prog->words[i].offset, prog->words[i].value);
	for (i = 0; i < count; i++) {
		if (prog->slots[i].value_off)
			put_le32(image, prog->slots[i].value_off, writes[i].value);
		if (prog->slots[i].address_off)
			put_le32(image, prog->slots[i].address_off, writes[i].addr);
	}
	return 0;
}
