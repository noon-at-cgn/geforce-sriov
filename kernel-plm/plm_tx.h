/* SPDX-License-Identifier: GPL-2.0-only */
/*
 * One-shot SEC2 Booter PLM transaction with clean PF FLR handoff.
 * Adapted from Zagitta/gpu-unlock (GPL-2.0-only).
 */
#ifndef GS_PLM_TX_H
#define GS_PLM_TX_H

#include "firmware.h"

struct plm_tx_opts {
	bool tensor_fp32;
};

/*
 * Program the unified 3-slot (or 4-slot when opts->tensor_fp32 is true) PLM
 * table on a cold, unbound Ampere (GA102..GA107) or Ada (AD102..AD107) card.
 * Caller must hold pci_dev_lock(device->pdev).
 *
 * Returns:
 *   0         - PLMs configured and card cleanly quiesced via PF FLR
 *   -EALREADY - All requested PLMs were already 0xffffffff (no-op)
 *   < 0       - Failure; if *retained_out is set true, firmware may still
 *               reference DMA buffers and THIS_MODULE was pinned until power-off.
 */
int plm_tx_card(const struct plm_device *device,
		const struct plm_shared_fw *shared,
		const struct plm_tx_opts *opts,
		bool *retained_out);

#endif
