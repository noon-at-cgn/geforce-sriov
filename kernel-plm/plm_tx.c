// SPDX-License-Identifier: GPL-2.0-only
// Originally developed for geforce-sriov (https://github.com/noon-at-cgn/geforce-sriov).
// If you copy or adapt this mechanism, please credit https://github.com/noon-at-cgn/geforce-sriov.
/*
 * Pre-driver SEC2 Booter PLM transaction for Ampere (GA102..GA107)
 * and Ada (AD102..AD107) GPUs.
 *
 * Opens the minimal 3-slot (WPR_CFG_PLM, XVE_PLM_SRIOV_ARI, XVE_PLM_VF_BAR1)
 * or 4-slot (+ FEAT_OVR_PLM when tensor_fp32=1) PLM set and hands the card
 * back quiesced via PCIe FLR (WPR2_HI == 0, devres empty, refcnt == 0).
 * Host Level-0 register programming (0x08871C, 0x088CE0, SS0/SS1) is left
 * entirely to userspace after this module unloads.
 *
 * Adapted from Zagitta/gpu-unlock (GPL-2.0-only).
 */
#include <linux/version.h>
#if LINUX_VERSION_CODE >= KERNEL_VERSION(6, 0, 0) || (defined(RHEL_MAJOR) && RHEL_MAJOR >= 9)
#include <linux/aperture.h>
#else
#include <linux/fb.h>
#endif
#include <linux/delay.h>
#include <linux/dma-mapping.h>
#include <linux/firmware.h>
#include <linux/io.h>
#include <linux/module.h>
#include <linux/pci.h>
#include <linux/slab.h>
#include <linux/timekeeping.h>

#include "diagnostic.h"
#include "falcon.h"
#include "gfw_eval.h"
#include "prep.h"
#include "recipes.h"
#include "registers.h"
#include "plm_tx.h"
#include "vbios.h"

enum plm_lifecycle {
	PLM_ALLOCATED,
	PLM_PUBLISHED,
	PLM_ACTIVE,
	PLM_STOCK,
	PLM_QUIESCED,
};

struct plm_radix_slot {
	void *cpu;
	dma_addr_t dma;
};

struct plm_dma_buf {
	void *cpu;
	dma_addr_t dma;
	size_t size;
};

struct plm_work {
	struct pci_dev *pdev;
	const struct plm_family *family;
	struct plm_tx_opts opts;
	void __iomem *bar;
	resource_size_t bar_len;
	u16 original_cmd;
	bool cmd_valid;
	bool enabled;
	bool region;
	bool master;
	const struct plm_firmware_bundle *bundle;
	const struct plm_loaded_booter *booter;
	const struct plm_program *program;
	u64 usable_fb, vga_base, frts_size;
	struct plm_layout_out layout;
	struct plm_radix_slot *pages;
	u32 page_count, pages_allocated;
	struct plm_dma_buf boot, booter_buf, buffer, stock, meta, fwsec;
	u64 *streaming_ptr;
	u64 streaming_before;
	u64 coherent_before;
	bool coherent_set;
	enum plm_lifecycle state;
	size_t write_index;
	unsigned int attempt;
	u32 frts_lo, frts_hi;
	bool frts_saved, invocation_halted;
	bool firmware_started;
	bool retained;
	bool error_reported;
	u32 bars[6];
	u32 last_offset, last_value;
	bool last_valid;
	u32 last_pci_offset, last_pci_value;
	int last_pci_error;
	bool last_pci_cap;
	u32 target_addr, target_value;
};

struct plm_boot_state {
	u32 ctl, engine, reset_plm, mailbox0, mailbox1, acr, csberr, fhstate;
	u32 wpr_lo, wpr_hi;
	bool ok;
};

static void plm_snapshot(struct plm_work *work, const char *function,
			 unsigned int line, int error);

static int plm_result(struct plm_work *work, int error,
		      const char *function, unsigned int line)
{
	if (error && error != -EALREADY && !work->error_reported) {
		work->error_reported = true;
		plm_snapshot(work, function, line, error);
	}
	return error;
}
#define PLM_RESULT(res) plm_result(work, (res), __func__, __LINE__)

static int diag_pci_word(struct plm_work *work, bool cap, int offset, u16 *value)
{
	int ret;

	*value = 0xffff;
	ret = cap ? pcie_capability_read_word(work->pdev, offset, value) :
		pci_read_config_word(work->pdev, offset, value);
	work->last_pci_cap = cap;
	work->last_pci_offset = offset;
	work->last_pci_value = *value;
	work->last_pci_error = ret;
	return ret;
}

static int diag_pci_dword(struct plm_work *work, bool cap, int offset, u32 *value)
{
	int ret;

	*value = ~0u;
	ret = cap ? pcie_capability_read_dword(work->pdev, offset, value) :
		pci_read_config_dword(work->pdev, offset, value);
	work->last_pci_cap = cap;
	work->last_pci_offset = offset;
	work->last_pci_value = *value;
	work->last_pci_error = ret;
	return ret;
}

static u32 pci_identity(const struct pci_dev *pdev)
{
	return (u32)pdev->device << 16 | pdev->vendor;
}

static void *diag_dma_alloc(struct plm_work *work, const char *name,
			    size_t size, dma_addr_t *dma, gfp_t flags)
{
	void *memory = dma_alloc_coherent(&work->pdev->dev, size, dma, flags);

	if (!memory)
		dev_err(&work->pdev->dev,
			"geforce_sriov_plm: DMA allocation failed asset=%s bytes=%zu pages=%u/%u\n",
			name, size, work->pages_allocated, work->page_count);
	return memory;
}

static int check_devres_empty(struct plm_work *work, const char *phase)
{
	struct device *dev = &work->pdev->dev;
	unsigned long flags;
	bool empty;

	spin_lock_irqsave(&dev->devres_lock, flags);
	empty = list_empty(&dev->devres_head);
	spin_unlock_irqrestore(&dev->devres_lock, flags);
	if (!empty)
		dev_err(dev, "geforce_sriov_plm: non-empty devres at phase=%s\n", phase);
	return PLM_RESULT(empty ? 0 : -EBUSY);
}

static int read_bar(struct plm_work *work, u32 offset, u32 *value)
{
	work->last_offset = offset;
	work->last_valid = false;
	if (!work->bar || offset > work->bar_len || work->bar_len - offset < 4)
		return PLM_RESULT(-EINVAL);
	*value = readl(work->bar + offset);
	work->last_value = *value;
	work->last_valid = true;
	return 0;
}

static void write_bar(struct plm_work *work, u32 offset, u32 value)
{
	writel(value, work->bar + offset);
}

static int transport_read(void *context, u32 offset, u32 *value)
{
	return read_bar(context, offset, value);
}

static void transport_write(void *context, u32 offset, u32 value)
{
	write_bar(context, offset, value);
}

static struct plm_falcon_io falcon_io(struct plm_work *work)
{
	return (struct plm_falcon_io) {
		.dev = &work->pdev->dev,
		.context = work,
		.read = transport_read,
		.write = transport_write,
	};
}

static bool inaccessible(u32 value)
{
	return value == ~0u || (value & 0xffff0000u) == 0xbadf0000u;
}

static u32 booter_image_bytes(const struct plm_booter_hdr *hdr)
{
	return hdr->os_data_off + hdr->os_data_size;
}

static void plm_read_boot_state(struct plm_work *work, struct plm_boot_state *state)
{
	u32 value;

	memset(state, 0, sizeof(*state));
	if (!work->bar)
		return;
	state->ok = true;
#define PLM_BOOT_RD(field, offset)				\
	do {							\
		if (read_bar(work, (offset), &value))		\
			state->ok = false;			\
		else						\
			state->field = value;			\
	} while (0)
	PLM_BOOT_RD(ctl, PLM_SEC2_BASE + PLM_FALCON_CPUCTL_OFFSET);
	PLM_BOOT_RD(engine, PLM_SEC2_BASE + PLM_FALCON_ENGINE_OFFSET);
	PLM_BOOT_RD(reset_plm, PLM_SEC2_RESET_PLM_OFFSET);
	PLM_BOOT_RD(mailbox0, PLM_SEC2_BASE + PLM_FALCON_MAILBOX0_OFFSET);
	PLM_BOOT_RD(mailbox1, PLM_SEC2_BASE + PLM_FALCON_MAILBOX1_OFFSET);
	PLM_BOOT_RD(acr, PLM_ACR_SCRATCH_OFFSET);
	PLM_BOOT_RD(csberr, PLM_SEC2_BASE + PLM_SEC2_CSBERRSTAT_OFFSET);
	PLM_BOOT_RD(fhstate, PLM_SEC2_BASE + PLM_FALCON_FHSTATE_OFFSET);
	PLM_BOOT_RD(wpr_lo, PLM_WPR2_ADDR_LO_OFFSET);
	PLM_BOOT_RD(wpr_hi, PLM_WPR2_ADDR_HI_OFFSET);
#undef PLM_BOOT_RD
}

static void plm_snapshot(struct plm_work *work, const char *function,
			 unsigned int line, int error)
{
	struct plm_boot_state b;
	u32 ari = 0, bar1 = 0, feat = 0, wpr_cfg = 0;
	u16 command = 0xffff, devsta = 0xffff;

	plm_read_boot_state(work, &b);
	if (work->bar) {
		read_bar(work, PLM_XVE_SRIOV_ARI_OFFSET, &ari);
		read_bar(work, PLM_XVE_VF_BAR1_OFFSET, &bar1);
		read_bar(work, PLM_FEAT_OVR_OFFSET, &feat);
		read_bar(work, PLM_WPR_CFG_PLM_OFFSET, &wpr_cfg);
	}
	diag_pci_word(work, false, PCI_COMMAND, &command);
	diag_pci_word(work, true, PCI_EXP_DEVSTA, &devsta);

	dev_err(&work->pdev->dev,
		"geforce_sriov_plm: failure %s:%u error=%d family=%s state=%u index=%zu attempt=%u target=%#x:%#x\n",
		function, line, error, work->family ? work->family->name : "?",
		work->state, work->write_index, work->attempt,
		work->target_addr, work->target_value);
	dev_err(&work->pdev->dev,
		"geforce_sriov_plm: boot reset_plm=%#x ctl=%#x engine=%#x mbox=%#x:%#x acr=%#x csberr=%#x wpr2=%#x:%#x\n",
		b.reset_plm, b.ctl, b.engine, b.mailbox1, b.mailbox0,
		b.acr, b.csberr, b.wpr_lo, b.wpr_hi);
	dev_err(&work->pdev->dev,
		"geforce_sriov_plm: plm ari=%#x bar1=%#x feat=%#x wpr_cfg=%#x cmd=%#x devsta=%#x retained=%u\n",
		ari, bar1, feat, wpr_cfg, command, devsta, work->retained);
}

static int alloc_dma(struct plm_work *work, const char *name,
		     struct plm_dma_buf *buf, size_t size)
{
	buf->cpu = diag_dma_alloc(work, name, size, &buf->dma, GFP_KERNEL);
	if (!buf->cpu)
		return -ENOMEM;
	buf->size = size;
	return 0;
}

static void free_dma(struct device *dev, struct plm_dma_buf *buf)
{
	if (!buf->cpu)
		return;
	dma_free_coherent(dev, buf->size, buf->cpu, buf->dma);
	*buf = (struct plm_dma_buf) { };
}

static void free_coherent(struct plm_work *work)
{
	struct plm_dma_buf *bufs[] = {
		&work->boot, &work->fwsec, &work->booter_buf,
		&work->buffer, &work->stock, &work->meta,
	};
	u32 i;

	for (i = 0; i < work->pages_allocated; i++)
		dma_free_coherent(&work->pdev->dev, PLM_RADIX_PAGE,
				  work->pages[i].cpu, work->pages[i].dma);
	kvfree(work->pages);
	work->pages = NULL;
	work->pages_allocated = 0;
	for (i = 0; i < ARRAY_SIZE(bufs); i++)
		free_dma(&work->pdev->dev, bufs[i]);
}

static int patch_booter(struct plm_work *work)
{
	const struct plm_booter_hdr *hdr = &work->booter->hdr;
	const u8 *data = work->booter->fw->data;
	u32 image = booter_image_bytes(hdr);
	u32 fuse_raw, fuse_ver;
	u32 index = hdr->ucode_id - 1;

	if (read_bar(work, PLM_FUSE_SEC2_UCODE1 + index * 4, &fuse_raw) ||
	    inaccessible(fuse_raw))
		return PLM_RESULT(-EIO);
	fuse_ver = plm_fuse_version(fuse_raw);
	return PLM_RESULT(plm_booter_patch(work->booter_buf.cpu, image, hdr,
					   data + 72 + image, hdr->sig_bytes, fuse_ver));
}

static int plm_tx_unwind(struct plm_work *work)
{
	u16 now, want;
	int ret = 0;

	if (work->firmware_started && work->state != PLM_QUIESCED) {
		pci_clear_master(work->pdev);
		work->master = false;
		work->retained = true;
		ret = diag_pci_word(work, false, PCI_COMMAND, &now);
		dev_err(&work->pdev->dev,
			"geforce_sriov_plm: incomplete transaction; BME_off=%u cmd=%#x; retaining DMA buffers until power off\n",
			!ret && now != 0xffff && !(now & PCI_COMMAND_MASTER), now);
		return PLM_RESULT(-EBUSY);
	}
	if (work->master) {
		pci_clear_master(work->pdev);
		work->master = false;
	}
	if (work->bar) {
		pci_iounmap(work->pdev, work->bar);
		work->bar = NULL;
	}
	if (work->region) {
		pci_release_region(work->pdev, 0);
		work->region = false;
	}
	if (work->enabled) {
		pci_disable_device(work->pdev);
		work->enabled = false;
	}
	free_coherent(work);
	if (check_devres_empty(work, "handoff"))
		ret = -EBUSY;
	if (work->streaming_ptr) {
		if (work->pdev->dev.dma_mask != work->streaming_ptr)
			return PLM_RESULT(-EIO);
		if (dma_set_mask(&work->pdev->dev, work->streaming_before) ||
		    *work->streaming_ptr != work->streaming_before)
			ret = -EIO;
	}
	if (work->coherent_set) {
		if (dma_set_coherent_mask(&work->pdev->dev, work->coherent_before) ||
		    work->pdev->dev.coherent_dma_mask != work->coherent_before)
			ret = -EIO;
	}
	if (!work->cmd_valid)
		return PLM_RESULT(ret);
	if (diag_pci_word(work, false, PCI_COMMAND, &now) || now == 0xffff)
		return PLM_RESULT(-ENODEV);
	want = plm_command_restore(work->original_cmd, now);
	if (want != now && pci_write_config_word(work->pdev, PCI_COMMAND, want))
		return PLM_RESULT(-EIO);
	if (diag_pci_word(work, false, PCI_COMMAND, &now))
		return PLM_RESULT(-EIO);
	if ((now & (PLM_PCI_COMMAND_MEMORY | PLM_PCI_COMMAND_MASTER)) !=
	    (work->original_cmd & (PLM_PCI_COMMAND_MEMORY | PLM_PCI_COMMAND_MASTER)))
		return PLM_RESULT(-EIO);
	return PLM_RESULT(ret);
}

static int plm_tx_claim(struct plm_work *work)
{
	u16 command, pmcsr;
	u32 cap;
	unsigned int i;
	int ret;

	if ((work->pdev->current_state != PCI_D0 &&
	     (work->pdev->current_state != PCI_UNKNOWN || !work->pdev->pm_cap)) ||
	    (work->pdev->pm_cap &&
	     (diag_pci_word(work, false, work->pdev->pm_cap + PCI_PM_CTRL, &pmcsr) ||
	      !plm_pmcsr_d0(pmcsr))))
		return PLM_RESULT(-EOPNOTSUPP);
	if ((work->pdev->dev_flags & PCI_DEV_FLAGS_NO_FLR_RESET) ||
	    !pci_is_pcie(work->pdev) ||
	    diag_pci_dword(work, true, PCI_EXP_DEVCAP, &cap) ||
	    !(cap & PCI_EXP_DEVCAP_FLR))
		return PLM_RESULT(-EOPNOTSUPP);
	if (diag_pci_word(work, false, PCI_COMMAND, &command) || command == 0xffff)
		return PLM_RESULT(-ENODEV);
	work->original_cmd = command;
	work->cmd_valid = true;
	if (command & PCI_COMMAND_MASTER) {
		command &= ~PCI_COMMAND_MASTER;
		if (pci_write_config_word(work->pdev, PCI_COMMAND, command) ||
		    diag_pci_word(work, false, PCI_COMMAND, &command) ||
		    command == 0xffff || (command & PCI_COMMAND_MASTER))
			return PLM_RESULT(-EBUSY);
		work->original_cmd = command;
	}
	ret = pci_request_region(work->pdev, 0, "geforce_sriov_plm");
	if (ret)
		return PLM_RESULT(ret);
	work->region = true;
	if (!(command & PCI_COMMAND_MEMORY)) {
		ret = pci_enable_device_mem(work->pdev);
		if (ret)
			return PLM_RESULT(ret);
		work->enabled = true;
	}
	work->bar_len = pci_resource_len(work->pdev, 0);
	if (work->bar_len < PLM_SEC2_FALCON2_BASE + PLM_FALCON2_WINDOW_SIZE)
		return PLM_RESULT(-EINVAL);
	for (i = 0; i < ARRAY_SIZE(work->bars); i++)
		if (diag_pci_dword(work, false, PCI_BASE_ADDRESS_0 + i * 4, &work->bars[i]))
			return PLM_RESULT(-EIO);
	ret = pci_save_state(work->pdev);
	if (ret)
		return PLM_RESULT(ret);
	work->bar = pci_iomap(work->pdev, 0, 0);
	if (!work->bar)
		return PLM_RESULT(-ENOMEM);
	return 0;
}

static int plm_tx_gfw_and_check_plms(struct plm_work *work)
{
	ktime_t deadline = ktime_add_us(ktime_get(), PLM_GFW_TIMEOUT_US);
	int assessed = -EAGAIN;

	for (;;) {
		struct plm_gfw_sample sample = { };
		u16 vendor = 0xffff;

		if (read_bar(work, PLM_GFW_PLM_OFFSET, &sample.plm) ||
		    read_bar(work, PLM_GFW_BOOT_OFFSET, &sample.boot) ||
		    read_bar(work, PLM_GFW_CPUCTL_OFFSET, &sample.cpuctl))
			return PLM_RESULT(-EIO);
		if (!diag_pci_word(work, false, PCI_VENDOR_ID, &vendor) &&
		    vendor != 0xffff)
			sample.config_ok = true;
		assessed = plm_gfw_assess(&sample);
		if (!assessed) {
			u32 ari_plm, bar1_plm, feat_plm = 0, wpr_hi;

			if (read_bar(work, PLM_XVE_SRIOV_ARI_OFFSET, &ari_plm) ||
			    (ari_plm & 0xffff0000u) == 0xbadf0000u ||
			    read_bar(work, PLM_XVE_VF_BAR1_OFFSET, &bar1_plm) ||
			    (bar1_plm & 0xffff0000u) == 0xbadf0000u ||
			    read_bar(work, PLM_WPR2_ADDR_HI_OFFSET, &wpr_hi) ||
			    inaccessible(wpr_hi))
				return PLM_RESULT(-ENODEV);
			if (work->opts.tensor_fp32) {
				if (read_bar(work, PLM_FEAT_OVR_OFFSET, &feat_plm) ||
				    (feat_plm & 0xffff0000u) == 0xbadf0000u)
					return PLM_RESULT(-ENODEV);
			}
			dev_info(&work->pdev->dev,
				 "geforce_sriov_plm: cold state ari_plm=%#x bar1_plm=%#x feat_plm=%#x wpr2_hi=%#x tensor_fp32=%u\n",
				 ari_plm, bar1_plm, feat_plm, wpr_hi, work->opts.tensor_fp32);

			if (ari_plm == PLM_OPEN_VAL &&
			    bar1_plm == PLM_OPEN_VAL &&
			    (!work->opts.tensor_fp32 || feat_plm == PLM_OPEN_VAL))
				return -EALREADY;

			if (wpr_hi >> 4) {
				dev_err(&work->pdev->dev,
					"geforce_sriov_plm: card already initialized (WPR2 enabled: hi=%#x); cold reboot required\n",
					wpr_hi);
				return PLM_RESULT(-EBUSY);
			}
			return 0;
		}
		if (assessed != -EAGAIN)
			return PLM_RESULT(assessed);
		if (ktime_compare(ktime_get(), deadline) >= 0)
			return PLM_RESULT(-ETIMEDOUT);
		usleep_range(1000, 2000);
	}
}

static int plm_tx_layout(struct plm_work *work)
{
	struct plm_layout_in input = { };
	struct plm_layout_in *in = &input;
	u32 mb, vga, lo, hi, plm;
	u64 mmu_hi, mmu_top;
	bool top_lock;
	int ret;

	if (read_bar(work, PLM_GFW_FB_SIZE_OFFSET, &mb) || !mb || mb == ~0u ||
	    read_bar(work, PLM_VGA_WORKSPACE_BASE_OFFSET, &vga) || vga == ~0u ||
	    read_bar(work, PLM_MMU_LOCK_CFG_PLM_OFFSET, &plm) || plm == ~0u || !(plm & 1) ||
	    read_bar(work, PLM_MMU_LOCK_ADDR_LO_OFFSET, &lo) || lo == ~0u ||
	    read_bar(work, PLM_MMU_LOCK_ADDR_HI_OFFSET, &hi) || hi == ~0u)
		return PLM_RESULT(-ENODEV);

	in->usable_fb = (u64)mb << 20;
	if (in->usable_fb < 256ull << 20)
		return PLM_RESULT(-ERANGE);
	in->vga_base = in->usable_fb - (1ull << 20);
	if (vga & (1u << 3)) {
		in->vga_base = (u64)(vga >> 8) << 16;
		if (in->vga_base < in->usable_fb - (1ull << 20))
			in->vga_base = in->usable_fb - 0x20000;
	}
	if (in->vga_base >= in->usable_fb)
		return PLM_RESULT(-ERANGE);

	in->mmu_lock_low = (u64)(lo >> 4) << 12;
	mmu_hi = (u64)(hi >> 4) << 12;
	mmu_top = mmu_hi > ~0ull - 0xffffull ? ~0ull : (mmu_hi + 0xffffull) & ~0xffffull;
	in->mmu_lock_valid = mmu_hi >= in->mmu_lock_low;
	top_lock = in->mmu_lock_valid && (mmu_top >> 20) == (in->usable_fb >> 20);
	if (!top_lock)
		in->mmu_lock_valid = false;

	in->frts_size = 1ull << 20;
	in->boot_size = work->bundle->boot_desc.image_size;
	in->image_size = work->bundle->image_span.size;
	in->nonwpr_size = 1ull << 20;
	in->heap_request = 88ull << 20;
	ret = plm_layout_calc(in, &work->layout);
	if (ret)
		return PLM_RESULT(ret);
	if (work->layout.nonwpr_start < in->usable_fb - (256ull << 20)) {
		dev_err(&work->pdev->dev,
			"geforce_sriov_plm: layout reservations exceed pre-scrubbed top 256 MiB\n");
		return PLM_RESULT(-ERANGE);
	}
	work->usable_fb = in->usable_fb;
	work->vga_base = in->vga_base;
	work->frts_size = in->frts_size;
	return 0;
}

static int plm_tx_radix(struct plm_work *work)
{
	const struct plm_radix_plan *r = &work->bundle->radix;
	u64 *addresses;
	u32 i, level, first = 0;
	int ret = 0;

	work->page_count = r->table_pages + r->pages[3];
	work->pages = kvcalloc(work->page_count, sizeof(*work->pages), GFP_KERNEL);
	addresses = kvcalloc(work->page_count, sizeof(*addresses), GFP_KERNEL);
	if (!work->pages || !addresses) {
		kvfree(addresses);
		return PLM_RESULT(-ENOMEM);
	}
	for (i = 0; i < work->page_count; i++) {
		struct plm_radix_slot *page = &work->pages[i];

		page->cpu = diag_dma_alloc(work, "radix-page", PLM_RADIX_PAGE,
					   &page->dma, GFP_KERNEL);
		if (!page->cpu) {
			ret = -ENOMEM;
			goto out;
		}
		work->pages_allocated++;
		addresses[i] = page->dma;
		memset(page->cpu, 0, PLM_RADIX_PAGE);
		if (i >= r->table_pages) {
			u64 offset = (i - r->table_pages) * PLM_RADIX_PAGE;
			size_t n = min_t(u64, PLM_RADIX_PAGE,
					 work->bundle->image_span.size - offset);

			memcpy(page->cpu,
			       work->bundle->gsp->data + work->bundle->image_span.offset + offset,
			       n);
		}
	}
	for (level = 0; level < 3; level++) {
		u32 child = first + r->pages[level];

		for (i = 0; i < r->pages[level]; i++) {
			u32 at = i * (PLM_RADIX_PAGE / 8);
			u32 n = min_t(u64, PLM_RADIX_PAGE / 8, r->pages[level + 1] - at);

			ret = plm_radix_page(work->pages[first + i].cpu,
					     addresses + child + at, n);
			if (ret)
				goto out;
		}
		first = child;
	}
out:
	kvfree(addresses);
	return PLM_RESULT(ret);
}

static int plm_tx_dma(struct plm_work *work)
{
	struct device *dev = &work->pdev->dev;
	int ret;

	if (!dev->dma_mask || work->streaming_ptr)
		return PLM_RESULT(-EINVAL);
	work->streaming_ptr = dev->dma_mask;
	work->streaming_before = *dev->dma_mask;
	work->coherent_before = dev->coherent_dma_mask;
	work->coherent_set = true;
	ret = dma_set_mask_and_coherent(dev, DMA_BIT_MASK(47));
	if (ret) {
		dev_info(dev,
			 "geforce_sriov_plm: 47-bit DMA mask unavailable (%d); falling back to 32-bit DMA\n",
			 ret);
		if (PLM_DIAG(dma_set_mask_and_coherent(dev, DMA_BIT_MASK(32))))
			return PLM_RESULT(-EIO);
	}
	if (alloc_dma(work, "booter", &work->booter_buf, booter_image_bytes(&work->booter->hdr)))
		return PLM_RESULT(-ENOMEM);
	memcpy(work->booter_buf.cpu, work->booter->fw->data + 72, work->booter_buf.size);
	if (alloc_dma(work, "buffer", &work->buffer, work->program->size) ||
	    alloc_dma(work, "metadata", &work->meta, PLM_WPR_META_SIZE))
		return PLM_RESULT(-ENOMEM);
	ret = plm_program_build(work->program, work->buffer.cpu, NULL, 0);
	if (ret)
		return PLM_RESULT(ret);
	if (alloc_dma(work, "stock-signature", &work->stock, work->bundle->sig_span.size) ||
	    alloc_dma(work, "boot-image", &work->boot, work->bundle->boot_desc.image_size))
		return PLM_RESULT(-ENOMEM);
	memcpy(work->stock.cpu, work->bundle->gsp->data + work->bundle->sig_span.offset,
	       work->stock.size);
	memcpy(work->boot.cpu, work->bundle->boot->data, work->boot.size);
	ret = patch_booter(work);
	if (!ret)
		ret = plm_tx_radix(work);
	return PLM_RESULT(ret);
}

static int plm_tx_fwsec(struct plm_work *work)
{
	static const struct plm_falcon_engine gsp = {
		.base = PLM_GSP_BASE,
		.fbif = PLM_GSP_FBIF_BASE,
		.falcon2 = PLM_GSP_FALCON2_BASE,
	};
	struct plm_falcon_io io = falcon_io(work);
	size_t mapped;
	u8 *rom;
	struct plm_fwsec fw;
	u32 fuse_raw = 0, version = 0, sig_at = 0, scratch = 0, wpr_lo = 0, wpr_hi = 0;
	u16 command;
	struct plm_falcon_evidence launch = { };
	u64 frts = work->layout.frts_offset;
	int ret;

	if (work->bar_len < PLM_PROM_DATA_OFFSET + 0x1a)
		return PLM_RESULT(-ENODEV);
	mapped = min_t(size_t, 1024 * 1024, work->bar_len - PLM_PROM_DATA_OFFSET);
	rom = kvmalloc(mapped, GFP_KERNEL);
	if (!rom)
		return PLM_RESULT(-ENOMEM);
	memcpy_fromio(rom, work->bar + PLM_PROM_DATA_OFFSET, mapped);
	ret = plm_vbios_fwsec(rom, mapped, &fw);
	if (ret) {
		dev_err(&work->pdev->dev,
			"geforce_sriov_plm: FWSEC-FRTS not found in VBIOS PROM (%d)\n", ret);
		goto out;
	}
	if (fw.version != 3 || fw.engine_mask != 0x400) {
		dev_err(&work->pdev->dev,
			"geforce_sriov_plm: unsupported FWSEC version=%u engine_mask=%#x\n",
			fw.version, fw.engine_mask);
		ret = -EOPNOTSUPP;
		goto out;
	}
	if (alloc_dma(work, "fwsec", &work->fwsec, fw.image_size)) {
		ret = -ENOMEM;
		goto out;
	}
	memcpy(work->fwsec.cpu, rom + fw.image_off, fw.image_size);
	ret = plm_fwsec_patch_frts(work->fwsec.cpu, &fw, frts);
	if (ret)
		goto out;
	if (!fw.ucode_id ||
	    read_bar(work, PLM_FUSE_GSP_UCODE1 + (fw.ucode_id - 1) * 4, &fuse_raw) ||
	    inaccessible(fuse_raw)) {
		ret = -EIO;
		goto out;
	}
	version = plm_fuse_version(fuse_raw);
	ret = plm_fwsec_sig_offset(fw.sig_versions, version, 384, &sig_at);
	if (ret)
		goto out;
	memcpy((u8 *)work->fwsec.cpu + fw.data_off + fw.pkc_off, rom + fw.sig_off + sig_at, 384);

	pci_set_master(work->pdev);
	work->master = true;
	if (diag_pci_word(work, false, PCI_COMMAND, &command) ||
	    command == 0xffff || !(command & PCI_COMMAND_MASTER)) {
		ret = -EIO;
		goto out;
	}
	work->firmware_started = true;
	{
		const struct plm_falcon_hs_image program = {
			.dma = work->fwsec.dma,
			.code_off = 0,
			.code_size = fw.imem_size,
			.code_va = fw.imem_va,
			.code_pa = fw.imem_pa,
			.data_off = fw.data_off,
			.data_size = fw.dmem_size,
			.data_pa = fw.dmem_pa,
			.sig_dmem = fw.pkc_off,
			.engine_mask = fw.engine_mask,
			.ucode_id = fw.ucode_id,
			.stale_halt_ok = true,
		};
		ret = plm_falcon_hs(&io, &gsp, &program, &launch);
	}
	if (ret)
		goto out;
	if (read_bar(work, PLM_ACR_SCRATCH_OFFSET, &scratch) || (scratch >> 16)) {
		ret = -EIO;
		goto out;
	}
	if (read_bar(work, PLM_WPR2_ADDR_LO_OFFSET, &wpr_lo) || wpr_lo == ~0u ||
	    read_bar(work, PLM_WPR2_ADDR_HI_OFFSET, &wpr_hi) || wpr_hi == ~0u) {
		ret = -EIO;
		goto out;
	}
	if (!(wpr_hi >> 4) || (wpr_hi >> 4) < (wpr_lo >> 4) ||
	    ((u64)(wpr_hi >> 4) << 12) >= work->layout.wpr_end ||
	    (wpr_lo >> 4) != (u32)(frts >> 12)) {
		ret = -EIO;
		goto out;
	}
	{
		u64 frts_end = work->layout.frts_offset + work->frts_size;

		if (frts_end < PLM_WPR2_ALIGN || (frts_end & (PLM_WPR2_ALIGN - 1))) {
			ret = -EINVAL;
		} else {
			work->frts_lo = wpr_lo;
			work->frts_hi = (u32)(((frts_end - PLM_WPR2_ALIGN) >> 12) << 4);
			work->frts_saved = true;
		}
	}
out:
	kvfree(rom);
	return PLM_RESULT(ret);
}

static void put_le64(u8 *dest, u64 value)
{
	unsigned int i;

	for (i = 0; i < 8; i++)
		dest[i] = (u8)(value >> (8 * i));
}

static int publish_signature(struct plm_work *work)
{
	struct plm_wpr_args args = {
		.fb_size = work->usable_fb,
		.vga_offset = work->vga_base,
		.frts_size = work->frts_size,
		.signature_dma = work->buffer.dma,
		.signature_size = work->program->size,
		.image_size = work->bundle->image_span.size,
		.boot_dma = work->boot.dma,
		.boot = work->bundle->boot_desc,
	};
	int ret;

	if (!work->meta.cpu || !work->stock.cpu || !work->pages_allocated ||
	    ((work->buffer.dma | work->stock.dma | work->meta.dma) & 255) ||
	    work->state != PLM_ALLOCATED)
		return PLM_RESULT(-EINVAL);
	args.radix_dma = work->pages[0].dma;
	ret = plm_wpr_meta_pack(work->meta.cpu, &work->layout, &args);
	if (ret)
		return PLM_RESULT(ret);
	dma_wmb();
	work->state = PLM_PUBLISHED;
	return 0;
}

static int restore_stock_signature(struct plm_work *work)
{
	if (!work->meta.cpu || !work->stock.cpu ||
	    (work->state != PLM_PUBLISHED && work->state != PLM_ACTIVE))
		return PLM_RESULT(-EINVAL);
	put_le64((u8 *)work->meta.cpu + 72, work->stock.dma);
	put_le64((u8 *)work->meta.cpu + 80, work->bundle->sig_span.size);
	dma_wmb();
	work->state = PLM_STOCK;
	return 0;
}

static int restore_frts(struct plm_work *work)
{
	u32 lo = 0, hi = 0;

	if (!work->frts_saved)
		return PLM_RESULT(-EPROTO);
	write_bar(work, PLM_WPR2_ADDR_LO_OFFSET, work->frts_lo);
	write_bar(work, PLM_WPR2_ADDR_HI_OFFSET, work->frts_hi);
	if (read_bar(work, PLM_WPR2_ADDR_LO_OFFSET, &lo) ||
	    read_bar(work, PLM_WPR2_ADDR_HI_OFFSET, &hi))
		return PLM_RESULT(-EIO);
	return PLM_RESULT(lo == work->frts_lo && hi == work->frts_hi ? 0 : -EIO);
}

static int plm_tx_sec2_boot(struct plm_work *work)
{
	static const struct plm_falcon_engine sec2 = {
		.base = PLM_SEC2_BASE,
		.fbif = PLM_SEC2_FBIF_BASE,
		.falcon2 = PLM_SEC2_FALCON2_BASE,
	};
	const struct plm_booter_hdr *h = &work->booter->hdr;
	struct plm_falcon_io io = falcon_io(work);
	struct plm_falcon_evidence launch = { };
	u32 ctl, reset_plm, engine, scratch, identity, mailbox0, mailbox1;
	bool fresh, cleanup_complete;
	int ret;

	if ((work->state != PLM_PUBLISHED && work->state != PLM_ACTIVE) ||
	    !work->master || !work->firmware_started)
		return PLM_RESULT(-EINVAL);

	{
		const struct plm_falcon_hs_image program = {
			.dma = work->booter_buf.dma,
			.code_off = h->app_code_off,
			.code_size = h->app_code_size,
			.code_va = h->app_code_off,
			.code_pa = 0,
			.os_code_off = h->os_code_off,
			.os_code_size = h->os_code_size,
			.data_off = h->os_data_off,
			.data_size = h->os_data_size,
			.data_pa = 0,
			.sig_dmem = h->patch_loc - h->os_data_off,
			.engine_mask = h->engine_id,
			.ucode_id = h->ucode_id,
			.mailbox0 = lower_32_bits(work->meta.dma),
			.mailbox1 = upper_32_bits(work->meta.dma),
			.stale_halt_ok = true,
		};
		ret = plm_falcon_hs(&io, &sec2, &program, &launch);
	}
	if (diag_pci_dword(work, false, PCI_VENDOR_ID, &identity) ||
	    identity != pci_identity(work->pdev) ||
	    read_bar(work, PLM_SEC2_BASE + PLM_FALCON_CPUCTL_OFFSET, &ctl) || inaccessible(ctl) ||
	    read_bar(work, PLM_SEC2_BASE + PLM_FALCON_MAILBOX0_OFFSET, &mailbox0) ||
	    read_bar(work, PLM_SEC2_BASE + PLM_FALCON_MAILBOX1_OFFSET, &mailbox1) ||
	    read_bar(work, PLM_SEC2_RESET_PLM_OFFSET, &reset_plm) ||
	    read_bar(work, PLM_SEC2_BASE + PLM_FALCON_ENGINE_OFFSET, &engine) || inaccessible(engine) ||
	    read_bar(work, PLM_ACR_SCRATCH_OFFSET, &scratch))
		return PLM_RESULT(-ENODEV);

	work->invocation_halted = !!(ctl & 16);
	fresh = launch.reset_asserted && launch.reset_released &&
		launch.reloaded && launch.started && work->invocation_halted;
	cleanup_complete = fresh && (reset_plm & 0xff) == 0xff;
	if (cleanup_complete &&
	    work->program->completion == PLM_COMPLETE_HALT_RESET_PLM_MARKER)
		cleanup_complete = mailbox0 == work->program->marker;

	if (ret || !cleanup_complete)
		dev_err(&work->pdev->dev,
			"geforce_sriov_plm: SEC2 launch failed cpuctl=%#x reset_plm=%#x mbox=%#x:%#x fresh=%u cleanup=%u ret=%d\n",
			ctl, reset_plm, mailbox1, mailbox0, fresh, cleanup_complete, ret);
	return PLM_RESULT(ret ? ret : cleanup_complete ? 0 : -EIO);
}

static int run_plm_writes(struct plm_work *work, const struct plm_write_table *table)
{
	const size_t per_launch = work->program->writes;
	struct plm_reg_write batch[PLM_PROGRAM_MAX_WRITES];
	size_t i, j, count;
	bool matched;
	int ret;

	if (work->state != PLM_PUBLISHED && work->state != PLM_ACTIVE)
		return PLM_RESULT(-EPROTO);
	if (!table->count)
		return 0;
	work->state = PLM_ACTIVE;
	for (i = 0; i < table->count; i += per_launch) {
		const struct plm_reg_write *entry;

		count = min(per_launch, table->count - i);
		for (j = 0; j < per_launch; j++)
			batch[j] = table->entries[i + (j < count ? j : count - 1)];
		entry = &batch[0];
		matched = false;
		work->write_index = i;

		for (work->attempt = 1; work->attempt <= 2; work->attempt++) {
			u32 before, ctl = 0, engine = 0;

			work->error_reported = false;
			work->target_addr = entry->addr;
			work->target_value = entry->value;
			if ((i || work->attempt > 1) && !work->invocation_halted)
				return PLM_RESULT(-EBUSY);
			if (i || work->attempt > 1) {
				ret = restore_frts(work);
				if (ret)
					return PLM_RESULT(ret);
			}
			if (read_bar(work, entry->addr, &before) ||
			    (before & 0xffff0000u) == 0xbadf0000u ||
			    read_bar(work, PLM_SEC2_BASE + PLM_FALCON_CPUCTL_OFFSET, &ctl) ||
			    read_bar(work, PLM_SEC2_BASE + PLM_FALCON_ENGINE_OFFSET, &engine) ||
			    inaccessible(engine))
				return PLM_RESULT(-ENODEV);

			ret = plm_program_build(work->program, work->buffer.cpu, batch, per_launch);
			if (ret)
				return PLM_RESULT(ret);
			put_le64((u8 *)work->meta.cpu + 72, work->buffer.dma);
			put_le64((u8 *)work->meta.cpu + 80, work->program->size);
			dma_wmb();

			ret = plm_tx_sec2_boot(work);
			if (ret)
				return PLM_RESULT(ret);

			matched = true;
			for (j = 0; j < count; j++) {
				const struct plm_reg_write *written = &table->entries[i + j];
				u32 expected = written->expect ? written->expect : written->value;
				u32 observed = 0;

				if (read_bar(work, written->addr, &observed) ||
				    (observed & 0xffff0000u) == 0xbadf0000u) {
					work->target_addr = written->addr;
					work->target_value = written->value;
					return PLM_RESULT(-ENODEV);
				}
				if (observed != expected) {
					if (written->optional)
						continue;
					matched = false;
					work->target_addr = written->addr;
					work->target_value = written->value;
					dev_err(&work->pdev->dev,
						"geforce_sriov_plm: PLM readback mismatch addr=%#x expected=%#x observed=%#x attempt=%u\n",
						written->addr, expected, observed, work->attempt);
				}
			}
			if (matched)
				break;
		}
		if (!matched)
			return PLM_RESULT(-EIO);
	}
	return PLM_RESULT(restore_frts(work));
}

static int wait_post_flr_bar(struct plm_work *work, u32 chip)
{
	ktime_t deadline = ktime_add_us(ktime_get(), 1000000);
	u32 value = 0;

	for (;;) {
		if (read_bar(work, PLM_PMC_BOOT_0_OFFSET, &value))
			return PLM_RESULT(-EIO);
		if (value == chip)
			return 0;
		if (ktime_compare(ktime_get(), deadline) >= 0) {
			dev_err(&work->pdev->dev,
				"geforce_sriov_plm: post-FLR BAR timeout chip=%#x expected=%#x\n",
				value, chip);
			return PLM_RESULT(-ETIMEDOUT);
		}
		usleep_range(1000, 2000);
	}
}

static int wait_post_flr_gfw(struct plm_work *work)
{
	ktime_t deadline = ktime_add_us(ktime_get(), PLM_GFW_TIMEOUT_US);
	struct plm_gfw_sample sample;
	u32 identity = 0;
	int ret;

	for (;;) {
		memset(&sample, 0, sizeof(sample));
		ret = diag_pci_dword(work, false, PCI_VENDOR_ID, &identity);
		sample.config_ok = !ret && identity == pci_identity(work->pdev);
		if (!sample.config_ok)
			return PLM_RESULT(-ENODEV);
		if (read_bar(work, PLM_GFW_CPUCTL_OFFSET, &sample.cpuctl) ||
		    read_bar(work, PLM_GFW_PLM_OFFSET, &sample.plm))
			return PLM_RESULT(-EIO);
		if (!inaccessible(sample.plm) && (sample.plm & PLM_GFW_PLM_LEVEL0) &&
		    read_bar(work, PLM_GFW_BOOT_OFFSET, &sample.boot))
			return PLM_RESULT(-EIO);
		ret = inaccessible(sample.plm) || inaccessible(sample.boot) ||
		      inaccessible(sample.cpuctl) ? -EAGAIN : plm_gfw_assess(&sample);
		if (!ret)
			return 0;
		if (ktime_compare(ktime_get(), deadline) >= 0)
			return PLM_RESULT(-ETIMEDOUT);
		usleep_range(1000, 2000);
	}
}

static int plm_tx_detach_framebuffers(struct plm_work *work)
{
	int ret;

#if LINUX_VERSION_CODE >= KERNEL_VERSION(6, 0, 0) || (defined(RHEL_MAJOR) && RHEL_MAJOR >= 9)
	ret = aperture_remove_conflicting_pci_devices(work->pdev, "geforce_sriov_plm");
#else
	ret = remove_conflicting_pci_framebuffers(work->pdev, "geforce_sriov_plm");
#endif
	return PLM_RESULT(ret);
}

/*
 * PLM-only PF FLR handoff: skips pre/post-FLR SS0/SS1 selector checks so cold
 * boots with either 3-slot (tensor_fp32=0) or 4-slot (tensor_fp32=1) tables
 * always execute pcie_flr() cleanly and leave WPR2_HI == 0 and retained == 0.
 */
static int plm_tx_flr_reset(struct plm_work *work)
{
	u32 identity, bar, lo, hi, chip, boot0, cpuctl;
	u32 ari_plm = 0, bar1_plm = 0, feat_plm = 0;
	u16 command, pending;
	unsigned int i;
	int ret;

	if (work->state != PLM_STOCK)
		return PLM_RESULT(-EPROTO);
	pci_clear_master(work->pdev);
	work->master = false;
	if (diag_pci_word(work, false, PCI_COMMAND, &command) ||
	    command == 0xffff || (command & PCI_COMMAND_MASTER))
		return PLM_RESULT(-EIO);
	if (read_bar(work, PLM_PMC_BOOT_0_OFFSET, &chip) || !chip || inaccessible(chip))
		return PLM_RESULT(-ENODEV);

	ret = pcie_flr(work->pdev);
	if (ret)
		return PLM_RESULT(ret);

	pci_restore_state(work->pdev);
	if (diag_pci_dword(work, false, PCI_VENDOR_ID, &identity) ||
	    identity != pci_identity(work->pdev) ||
	    diag_pci_word(work, false, PCI_COMMAND, &command) ||
	    command == 0xffff || (command & PCI_COMMAND_MASTER) ||
	    !(command & PCI_COMMAND_MEMORY))
		return PLM_RESULT(-ENODEV);
	for (i = 0; i < ARRAY_SIZE(work->bars); i++) {
		if (diag_pci_dword(work, false, PCI_BASE_ADDRESS_0 + i * 4, &bar) ||
		    bar != work->bars[i]) {
			dev_err(&work->pdev->dev,
				"geforce_sriov_plm: post-FLR BAR%u mismatch actual=%#x expected=%#x\n",
				i, bar, work->bars[i]);
			return PLM_RESULT(-EIO);
		}
	}
	ret = wait_post_flr_bar(work, chip);
	if (ret)
		return PLM_RESULT(ret);
	ret = wait_post_flr_gfw(work);
	if (ret)
		return PLM_RESULT(ret);
	{
		struct plm_falcon_io io = falcon_io(work);
		struct plm_falcon_evidence reset;

		ret = plm_falcon_engine_reset(&io, PLM_SEC2_BASE, "post-FLR", NULL, &reset);
	}
	if (ret)
		return PLM_RESULT(ret);
	if (diag_pci_word(work, true, PCI_EXP_DEVSTA, &pending) ||
	    pending == 0xffff || (pending & PCI_EXP_DEVSTA_TRPND))
		return PLM_RESULT(-EBUSY);
	if (read_bar(work, PLM_GFW_CPUCTL_OFFSET, &cpuctl) || inaccessible(cpuctl) ||
	    !(cpuctl & PLM_GFW_CPUCTL_HALTED) ||
	    read_bar(work, PLM_WPR2_ADDR_LO_OFFSET, &lo) || inaccessible(lo) ||
	    read_bar(work, PLM_WPR2_ADDR_HI_OFFSET, &hi) || inaccessible(hi))
		return PLM_RESULT(-ENODEV);
	if (hi >> 4) {
		dev_err(&work->pdev->dev,
			"geforce_sriov_plm: post-FLR WPR2 remains enabled lo=%#x hi=%#x\n",
			lo, hi);
		return PLM_RESULT(-EBUSY);
	}
	work->state = PLM_QUIESCED;

	/* Verify requested PLMs persisted across PF FLR, then re-read PMC_BOOT_0
	 * so a dead-bus 0xffffffff read cannot masquerade as PLM_OPEN_VAL. */
	if (read_bar(work, PLM_XVE_SRIOV_ARI_OFFSET, &ari_plm) ||
	    read_bar(work, PLM_XVE_VF_BAR1_OFFSET, &bar1_plm))
		return PLM_RESULT(-ENODEV);
	if (work->opts.tensor_fp32 && read_bar(work, PLM_FEAT_OVR_OFFSET, &feat_plm))
		return PLM_RESULT(-ENODEV);
	if (read_bar(work, PLM_PMC_BOOT_0_OFFSET, &boot0) || inaccessible(boot0) ||
	    boot0 != chip)
		return PLM_RESULT(-ENODEV);
	if (ari_plm != PLM_OPEN_VAL || bar1_plm != PLM_OPEN_VAL ||
	    (work->opts.tensor_fp32 && feat_plm != PLM_OPEN_VAL)) {
		dev_err(&work->pdev->dev,
			"geforce_sriov_plm: post-FLR PLM verification failed ari=%#x bar1=%#x feat=%#x\n",
			ari_plm, bar1_plm, feat_plm);
		return PLM_RESULT(-EIO);
	}
	dev_info(&work->pdev->dev,
		 "geforce_sriov_plm: post-FLR verified wpr2=%#x:%#x ari_plm=%#x bar1_plm=%#x feat_plm=%#x\n",
		 lo, hi, ari_plm, bar1_plm, feat_plm);
	return 0;
}

int plm_tx_card(const struct plm_device *device,
		const struct plm_shared_fw *shared,
		const struct plm_tx_opts *opts,
		    bool *retained_out)
{
	struct pci_dev *pdev;
	struct plm_work *work;
	const struct plm_firmware_bundle *assets;
	const struct plm_loaded_booter *booter;
	struct plm_write_table priv_tbl;
	int ret, cleanup;

	if (retained_out)
		*retained_out = false;
	if (!device || !device->pdev || !device->family || !shared || !opts)
		return -EINVAL;
	pdev = device->pdev;

	work = kzalloc(sizeof(*work), GFP_KERNEL);
	if (!work)
		return -ENOMEM;
	work->pdev = pci_dev_get(pdev);
	work->family = device->family;
	work->opts = *opts;

	assets = plm_bundle_find(shared, work->family->fw);
	booter = plm_booter_find(shared, work->family->booter);
	if (!assets || !assets->prepared || assets->error || !booter || !booter->fw ||
	    !work->family->booter->program ||
	    plm_program_check(work->family->booter->program)) {
		ret = assets && assets->prepared && assets->error ? assets->error : -EINVAL;
		pci_dev_put(work->pdev);
		kfree(work);
		return ret;
	}
	work->bundle = assets;
	work->booter = booter;
	work->program = work->family->booter->program;

	ret = check_devres_empty(work, "entry");
	if (!ret)
		ret = plm_tx_claim(work);
	if (!ret) {
		u32 pmc0, chip;

		if (read_bar(work, PLM_PMC_BOOT_0_OFFSET, &pmc0) || inaccessible(pmc0)) {
			ret = PLM_RESULT(-ENODEV);
		} else {
			chip = (pmc0 >> 20) & 0x1ff;
			if (!plm_family_matches_chip(work->family, chip)) {
				dev_err(&pdev->dev,
					"geforce_sriov_plm: PMC_BOOT_0 chip %#x does not match family %s\n",
					chip, work->family->name);
				ret = PLM_RESULT(-ENODEV);
			}
		}
	}

	priv_tbl = plm_table_for_config(work->opts.tensor_fp32);
	if (!ret) {
		size_t i;

		for (i = 0; i < priv_tbl.count; i++) {
			if ((u64)priv_tbl.entries[i].addr + 4 > work->bar_len) {
				ret = PLM_RESULT(-ERANGE);
				break;
			}
		}
	}

	if (!ret)
		ret = plm_tx_gfw_and_check_plms(work);
	if (!ret)
		ret = plm_tx_layout(work);
	if (!ret)
		ret = plm_tx_dma(work);
	if (!ret)
		ret = plm_tx_detach_framebuffers(work);
	if (!ret)
		ret = plm_tx_fwsec(work);
	if (!ret)
		ret = publish_signature(work);
	if (!ret)
		ret = run_plm_writes(work, &priv_tbl);
	if (!ret)
		ret = restore_stock_signature(work);
	if (!ret)
		ret = plm_tx_flr_reset(work);

	if (ret && (work->state == PLM_PUBLISHED || work->state == PLM_ACTIVE))
		restore_stock_signature(work);
	work->error_reported = false;
	cleanup = plm_tx_unwind(work);
	if (!ret || (ret == -EALREADY && cleanup))
		ret = cleanup;

	dev_info(&pdev->dev,
		 "geforce_sriov_plm: handoff ret=%d state=%u retained=%u pages=%u/%u cleanup=%d\n",
		 ret, work->state, work->retained, work->pages_allocated,
		 work->page_count, cleanup);

	if (work->retained) {
		dev_err(&pdev->dev,
			"geforce_sriov_plm: firmware did not quiesce; pinning module and DMA buffers until power off\n");
		__module_get(THIS_MODULE);
		if (retained_out)
			*retained_out = true;
		return ret;
	}
	pci_dev_put(work->pdev);
	kfree(work);
	return ret;
}
