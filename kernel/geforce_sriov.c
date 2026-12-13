// SPDX-License-Identifier: GPL-2.0-only OR MIT
// Originally developed for geforce-sriov (https://github.com/noon-at-cgn/geforce-sriov).
// If you copy or adapt this zero-livepatch pci_bus_set_ops() SR-IOV helper, please credit https://github.com/noon-at-cgn/geforce-sriov.
/*
 * geforce_sriov - PCI bus-ops helper that exposes and sizes SR-IOV for listed
 * NVIDIA physical functions (PFs) without CONFIG_LIVEPATCH.
 *
 * Uses Linux's public EXPORT_SYMBOL pci_bus_set_ops() to wrap bus->ops on the
 * PCI buses carrying the listed PFs:
 *   - Zero CONFIG_LIVEPATCH / ftrace dependency and zero livepatch taint ('K').
 *   - Works across Linux 5.15+ on x86_64 and arm64, including CONFIG_LTO_CLANG
 *     (bus->ops->read/write is an indirect function pointer in struct pci_bus).
 *   - Cleanly rmmod-able and reloadable without rebooting (restores original
 *     bus->ops and quiesces in-flight config readers via RCU + atomic refcount).
 *   - Survives empty-bus endpoint remove/rescan (struct pci_bus persists while
 *     only endpoint devices are removed and rescanned).
 *
 * Two per-PF modes are supported:
 *
 * 1. Standard-chain VF-count PFs (vfcount_bdfs / blackwell_bdfs, vfcount_vfs /
 *    blackwell_vfs, 1-32 VFs):
 *    For PFs whose standard extended capability chain already links SR-IOV
 *    (Blackwell, Rubin, and ARI-enabled Ampere/Ada), bus->ops->read() raises
 *    InitialVFs and TotalVFs (1, 2, or 4-byte reads overlapping
 *    sriov_pos + PCI_SRIOV_INITIAL_VF) via gs_vf_raise() to that PF's
 *    configured count (never raising hardware 0 and never lowering hardware
 *    TotalVFs). Geometry is validated once at load against the bus's active or
 *    pending 8-bit ARI decode (256 functions) or 3-bit slot decode (8).
 *
 * 2. Legacy hidden-capability PFs (bdfs, vfs 1-4, default GS_DEFAULT_VFS):
 *    Fallback for Ampere/Ada PFs whose SR-IOV (and ARI) extended capabilities
 *    remain unlinked from the standard chain. bus->ops->read() splices the
 *    hidden SR-IOV header (and hidden ARI header when ari=1 and usable) into
 *    the extended capability chain, caps InitialVFs/TotalVFs via gs_vf_limit(),
 *    and guards First VF Offset / VF Stride during pre-enable SR-IOV setup
 *    against 3-bit slot aliasing while bus->ops->write() records NumVFs writes.
 *
 * MSI-X unhide (msix=1):
 *    On Ampere and Ada PFs (in either bdfs or vfcount_bdfs/blackwell_bdfs),
 *    clearing NVIDIA's CYA bit 0x41C[29] at load relinks a hidden MSI-X
 *    capability at 0xC8 before the CLI removes and rescans the PF. Natively
 *    linked MSI-X and generations without hidden MSI-X (Blackwell) are left
 *    untouched.
 *
 * Pre-hook hardware TotalVFs (hw_totalvfs):
 *    Because bus->ops->read() also serves /sys/bus/pci/devices/<bdf>/config
 *    and lspci, the module caches each listed PF's true hardware TotalVFs
 *    before installing bus->ops and exposes it read-only via
 *    /sys/module/geforce_sriov/parameters/hw_totalvfs (address=N,...).
 *
 * Locking discipline inside bus->ops->{read,write}:
 *    Under CONFIG_PCI_LOCKLESS_CONFIG (x86), pci_bus_read_config_* runs
 *    locklessly (without pci_lock or rcu_read_lock), whereas
 *    pci_user_read_config_* and non-x86 arches hold raw_spin_lock_irqsave(&pci_lock).
 *    Therefore gs_ops_read() and gs_ops_write() never mutate bus->ops, never
 *    sleep, never printk, and never re-enter pci_read_config_* /
 *    pci_bus_read_config_* — all hardware accesses go directly through
 *    slot->orig_ops->{read,write}(). Each hooked bus gets its own static
 *    struct pci_ops copy initialized from *orig_ops to preserve map_bus and
 *    any future kernel callbacks (add_bus and remove_bus are wrapped to keep
 *    child buses on orig_ops and clear removed buses).
 *
 * Unload: disable VFs first, then rmmod geforce_sriov. The MSI-X hide bit is
 * volatile (reset by FLR, secondary-bus reset or cold boot) and is not
 * re-hidden at unload.
 *
 * No MODULE_DEVICE_TABLE on purpose: udev must never autoload this module.
 */

#define pr_fmt(fmt) KBUILD_MODNAME ": " fmt

#include <linux/atomic.h>
#include <linux/bits.h>
#include <linux/build_bug.h>
#include <linux/compiler.h>
#include <linux/delay.h>
#include <linux/device.h>
#include <linux/errno.h>
#include <linux/kernel.h>
#include <linux/module.h>
#include <linux/moduleparam.h>
#include <linux/pci.h>
#include <linux/printk.h>
#include <linux/rcupdate.h>
#include <linux/slab.h>
#include <linux/string.h>
#include <linux/version.h>

#include "gs_devices.h"

#if LINUX_VERSION_CODE < KERNEL_VERSION(5, 15, 0) && !(defined(RHEL_MAJOR) && RHEL_MAJOR >= 9)
#error "geforce_sriov supports Linux 5.15 and later"
#endif
#if !IS_ENABLED(CONFIG_PCI_IOV)
#error "geforce_sriov needs CONFIG_PCI_IOV"
#endif

static_assert(GS_VENDOR_NVIDIA == PCI_VENDOR_ID_NVIDIA);
static_assert(GS_EXT_CAP_ID_SRIOV == PCI_EXT_CAP_ID_SRIOV);
static_assert(GS_EXT_CAP_ID_ARI == PCI_EXT_CAP_ID_ARI);
static_assert(GS_CAP_ID_MSIX == PCI_CAP_ID_MSIX);
static_assert((PCI_SRIOV_INITIAL_VF & 3) == 0);
static_assert(PCI_SRIOV_TOTAL_VF == PCI_SRIOV_INITIAL_VF + 2);
static_assert((PCI_SRIOV_VF_OFFSET & 3) == 0);
static_assert(PCI_SRIOV_VF_STRIDE == PCI_SRIOV_VF_OFFSET + 2);

/* ------------------------------------------------------------- parameters */

static bool ari = true;
module_param(ari, bool, 0444);
MODULE_PARM_DESC(ari, "Present hidden ARI on legacy bdfs PFs and allow pre-rescan ARI detection (default Y). Pass ari=0 with pci=noari");

static bool msix = true;
module_param(msix, bool, 0444);
MODULE_PARM_DESC(msix, "At load, relink hidden MSI-X (0x41C[29]=0) on listed Ampere/Ada PFs (default Y)");

static unsigned int vfs = GS_DEFAULT_VFS;
module_param(vfs, uint, 0444);
MODULE_PARM_DESC(vfs, "VFs per legacy hidden-capability PF in bdfs, 1-4, at most hardware TotalVFs (default 4)");
static_assert(GS_DEFAULT_VFS == 4 && GS_VFS_CEILING_HIDDEN == 4);

static char *bdfs = "";
module_param(bdfs, charp, 0444);
MODULE_PARM_DESC(bdfs, "Optional: 1-32 comma-separated PFs dddd:bb:ss.0 using hidden-capability synthesis (lowercase, function 0)");
static_assert(GS_MAX_PFS == 32 && GS_BDF_LIST_STR_SIZE <= 1024);

static unsigned int blackwell_vfs;
module_param(blackwell_vfs, uint, 0444);
MODULE_PARM_DESC(blackwell_vfs, "VFs shown for standard-chain PFs in blackwell_bdfs (or vfcount_bdfs), 1-32 (0 = unused; alias: vfcount_vfs)");
static_assert(GS_VFS_MAX == 32);

static char *blackwell_bdfs = "";
module_param(blackwell_bdfs, charp, 0444);
MODULE_PARM_DESC(blackwell_bdfs, "Optional: 1-32 comma-separated standard-chain PFs dddd:bb:ss.0 whose TotalVFs/InitialVFs are raised (alias: vfcount_bdfs)");

static unsigned int vfcount_vfs;
module_param(vfcount_vfs, uint, 0444);
MODULE_PARM_DESC(vfcount_vfs, "VFs shown for standard-chain PFs in vfcount_bdfs (or blackwell_bdfs), 1-32 (0 = unused; generalized alias for blackwell_vfs)");

static char *vfcount_bdfs = "";
module_param(vfcount_bdfs, charp, 0444);
MODULE_PARM_DESC(vfcount_bdfs, "Optional: 1-32 comma-separated standard-chain PFs dddd:bb:ss.0 (Blackwell, Rubin, ARI-enabled Ada/Ampere) whose TotalVFs/InitialVFs are raised (generalized alias for blackwell_bdfs)");

static char *pf_vfs = "";
module_param(pf_vfs, charp, 0444);
MODULE_PARM_DESC(pf_vfs, "Optional: comma-separated address=N per-PF VF counts (1-4 for bdfs, 1-32 for vfcount_bdfs/blackwell_bdfs)");

/* ----------------------------------------------------------- runtime state */

#define GS_REQ_VALID	BIT(16)
#define GS_REQ_WRITE_OK	BIT(17)

struct gs_pf {
	struct gs_bdf bdf;
	struct pci_bus *bus;
	const struct gs_device *entry;

	bool is_std;			/* true: standard-chain vfcount path */
	bool sriov_hidden;		/* true: legacy hidden SR-IOV */
	bool sriov_next_override_valid;	/* rewrite sriov_pos ext-cap next */
	bool ari_next_override_valid;	/* rewrite ari_pos ext-cap next */

	u16 sriov_pos;			/* SR-IOV extended capability offset */
	u16 ari_pos;			/* hidden ARI offset (when used) */
	u16 relink_pos;			/* ext-cap offset whose next splices */
	u16 relink_orig_next;		/* expected hardware next at relink_pos */
	u16 relink_target;		/* spliced next target (sriov/ari) */
	u16 sriov_next_override;	/* replacement next at sriov_pos */
	u16 ari_next_override;		/* replacement next at ari_pos */

	u16 hw_totalvfs;		/* pre-hook hardware TotalVFs */
	u16 want_vfs;			/* configured VF count */
	unsigned int occupied_slot;	/* bitmask of fns 0..7 in use at load */
	u32 req_numvfs;			/* last NumVFs written (legacy guard) */
};

struct gs_bus_hook {
	struct pci_bus *bus;
	struct pci_ops *orig_ops;
	struct pci_ops ops;		/* per-bus copy preserving map_bus */
};

static struct gs_pf gs_pfs[GS_MAX_PFS];
static unsigned int gs_npfs;

static struct gs_bus_hook gs_buses[GS_MAX_PFS];
static unsigned int gs_nbuses;

static atomic_t gs_in_flight = ATOMIC_INIT(0);

/* ----------------------------------------------------- hw_totalvfs sysfs */

static int gs_hw_totalvfs_set(const char *val, const struct kernel_param *kp)
{
	return -EPERM;
}

static int gs_hw_totalvfs_get(char *buf, const struct kernel_param *kp)
{
	unsigned int i, n = smp_load_acquire(&gs_npfs);
	int len = 0;

	for (i = 0; i < n; i++) {
		const struct gs_pf *p = &gs_pfs[i];

		len += scnprintf(buf + len, PAGE_SIZE - len,
				 "%s%04x:%02x:%02x.%u=%u",
				 i ? "," : "", p->bdf.domain, p->bdf.bus,
				 PCI_SLOT(p->bdf.devfn), PCI_FUNC(p->bdf.devfn),
				 p->hw_totalvfs);
	}
	if (len < PAGE_SIZE - 1)
		buf[len++] = '\n';
	buf[len] = '\0';
	return len;
}

static const struct kernel_param_ops gs_hw_totalvfs_ops = {
	.set = gs_hw_totalvfs_set,
	.get = gs_hw_totalvfs_get,
};
module_param_cb(hw_totalvfs, &gs_hw_totalvfs_ops, NULL, 0444);
MODULE_PARM_DESC(hw_totalvfs, "Read-only pre-hook hardware TotalVFs per configured PF (address=N,...)");

/* ------------------------------------------------------- bus-ops handlers */

static struct gs_bus_hook *gs_find_bus_hook(const struct pci_bus *bus)
{
	unsigned int i, n = smp_load_acquire(&gs_nbuses);

	for (i = 0; i < n; i++)
		if (READ_ONCE(gs_buses[i].bus) == bus)
			return &gs_buses[i];
	return NULL;
}

static struct gs_bus_hook *gs_find_hook_by_ops(const struct pci_ops *ops)
{
	unsigned int i, n = smp_load_acquire(&gs_nbuses);

	if (!ops)
		return NULL;
	for (i = 0; i < n; i++)
		if (&gs_buses[i].ops == ops)
			return &gs_buses[i];
	return NULL;
}

static struct gs_pf *gs_find_pf(const struct pci_bus *bus, unsigned int devfn)
{
	unsigned int i, n = smp_load_acquire(&gs_npfs);

	for (i = 0; i < n; i++)
		if (READ_ONCE(gs_pfs[i].bus) == bus &&
		    gs_pfs[i].bdf.devfn == devfn)
			return &gs_pfs[i];
	return NULL;
}

/*
 * Guard First VF Offset / VF Stride on a legacy (non-ARI) hidden-SR-IOV PF
 * during pre-enable setup (VFE == 0). Uses only orig_ops->read() so it is
 * safe under both lockless x86 config reads and pci_lock spinlock contexts.
 * Never zeroes reads while VFE is set (sriov_enable post-VFE / restore).
 */
static void gs_guard_hidden_geom_raw(struct pci_bus *bus, struct pci_ops *orig,
				     unsigned int devfn, const struct gs_pf *p,
				     u32 *geom_dword)
{
	u32 req = READ_ONCE(p->req_numvfs);
	u32 ctrl = 0, numvfs = 0;
	unsigned int requested;
	u16 offset, stride;

	if (!(req & GS_REQ_VALID))
		return;
	requested = req & 0xffffU;
	if (!requested)
		return;

	if (orig->read(bus, devfn, p->sriov_pos + PCI_SRIOV_CTRL, 2, &ctrl))
		return;
	if (ctrl & PCI_SRIOV_CTRL_VFE)
		return;

	if (!(req & GS_REQ_WRITE_OK) ||
	    orig->read(bus, devfn, p->sriov_pos + PCI_SRIOV_NUM_VF, 2, &numvfs)) {
		*geom_dword = 0;
		return;
	}

	offset = *geom_dword & 0xffffU;
	stride = (*geom_dword >> 16) & 0xffffU;
	if (gs_vf_setup_check(requested, numvfs & 0xffffU, offset, stride,
			      p->occupied_slot) != GS_GEOM_OK)
		*geom_dword = 0;
}

static int gs_ops_read(struct pci_bus *bus, unsigned int devfn,
		       int where, int size, u32 *val)
{
	struct gs_bus_hook *bh;
	struct gs_pf *p;
	int ret, reg = where & ~3;
	u32 d = 0, hdr = 0;
	u32 shift = (unsigned int)(where & 3) * 8U;
	u32 mask = (size == 1) ? 0xffU : (size == 2) ? 0xffffU : 0xffffffffU;
	bool hit_std_cnt, hit_relink, hit_sriov_hdr, hit_ari_hdr;
	bool hit_hidden_cnt, hit_hidden_geom;

	atomic_inc(&gs_in_flight);
	smp_mb__after_atomic();

	bh = gs_find_bus_hook(bus);
	if (!bh) {
		const struct pci_ops *cur_ops = READ_ONCE(bus->ops);

		bh = gs_find_hook_by_ops(cur_ops);
		if (bh && bh->orig_ops) {
			ret = bh->orig_ops->read(bus, devfn, where, size, val);
		} else if (cur_ops && cur_ops->read &&
			   cur_ops->read != gs_ops_read) {
			ret = cur_ops->read(bus, devfn, where, size, val);
		} else {
			ret = PCIBIOS_DEVICE_NOT_FOUND;
		}
		goto out;
	}
	if (!bh->orig_ops) {
		ret = PCIBIOS_DEVICE_NOT_FOUND;
		goto out;
	}

	p = gs_find_pf(bus, devfn);
	if (!p || (size != 1 && size != 2 && size != 4) ||
	    (where & 3) + size > 4) {
		ret = bh->orig_ops->read(bus, devfn, where, size, val);
		goto out;
	}

	hit_std_cnt = p->is_std && p->sriov_pos &&
		      reg == (int)p->sriov_pos + PCI_SRIOV_INITIAL_VF;
	hit_relink = !p->is_std && p->relink_pos && reg == (int)p->relink_pos;
	hit_sriov_hdr = !p->is_std && p->sriov_next_override_valid &&
			reg == (int)p->sriov_pos;
	hit_ari_hdr = !p->is_std && p->ari_next_override_valid &&
		      reg == (int)p->ari_pos;
	hit_hidden_cnt = !p->is_std && p->sriov_hidden &&
			 reg == (int)p->sriov_pos + PCI_SRIOV_INITIAL_VF;
	hit_hidden_geom = !p->is_std && p->sriov_hidden &&
			  reg == (int)p->sriov_pos + PCI_SRIOV_VF_OFFSET;

	if (!(hit_std_cnt || hit_relink || hit_sriov_hdr || hit_ari_hdr ||
	      hit_hidden_cnt || hit_hidden_geom)) {
		ret = bh->orig_ops->read(bus, devfn, where, size, val);
		goto out;
	}

	ret = bh->orig_ops->read(bus, devfn, reg, 4, &d);
	if (ret || d == ~0U) {
		if (!ret)
			*val = (d >> shift) & mask;
		goto out;
	}

	if (hit_std_cnt) {
		if (!bh->orig_ops->read(bus, devfn, p->sriov_pos, 4, &hdr) &&
		    gs_ext_cap_hdr_is(hdr, PCI_EXT_CAP_ID_SRIOV, 1)) {
			u16 init_vf = (u16)gs_vf_raise(d & 0xffffU, p->want_vfs);
			u16 total_vf = (u16)gs_vf_raise((d >> 16) & 0xffffU,
							p->want_vfs);

			d = ((u32)total_vf << 16) | (u32)init_vf;
		}
	} else if (hit_relink) {
		if (d && PCI_EXT_CAP_NEXT(d) == p->relink_orig_next)
			d = (d & 0x000fffffU) | ((u32)p->relink_target << 20);
	} else if (hit_sriov_hdr) {
		if (gs_ext_cap_hdr_is(d, PCI_EXT_CAP_ID_SRIOV, 1))
			d = (d & 0x000fffffU) |
			    ((u32)p->sriov_next_override << 20);
	} else if (hit_ari_hdr) {
		if (gs_ext_cap_hdr_is(d, PCI_EXT_CAP_ID_ARI, 1))
			d = (d & 0x000fffffU) |
			    ((u32)p->ari_next_override << 20);
	} else if (hit_hidden_cnt) {
		if (!bh->orig_ops->read(bus, devfn, p->sriov_pos, 4, &hdr) &&
		    gs_ext_cap_hdr_is(hdr, PCI_EXT_CAP_ID_SRIOV, 1)) {
			u16 init_vf = (u16)gs_vf_limit(p->entry, d & 0xffffU,
						       p->want_vfs);
			u16 total_vf = (u16)gs_vf_limit(p->entry,
							(d >> 16) & 0xffffU,
							p->want_vfs);

			d = ((u32)total_vf << 16) | (u32)init_vf;
		}
	} else if (hit_hidden_geom) {
		if (!bh->orig_ops->read(bus, devfn, p->sriov_pos, 4, &hdr) &&
		    gs_ext_cap_hdr_is(hdr, PCI_EXT_CAP_ID_SRIOV, 1))
			gs_guard_hidden_geom_raw(bus, bh->orig_ops, devfn, p, &d);
	}

	*val = (d >> shift) & mask;
	ret = PCIBIOS_SUCCESSFUL;

out:
	smp_mb__before_atomic();
	atomic_dec(&gs_in_flight);
	return ret;
}

static int gs_ops_write(struct pci_bus *bus, unsigned int devfn,
			int where, int size, u32 val)
{
	struct gs_bus_hook *bh;
	struct gs_pf *p;
	bool track_numvf = false;
	u16 numvf_val = 0;
	int ret;

	atomic_inc(&gs_in_flight);
	smp_mb__after_atomic();

	bh = gs_find_bus_hook(bus);
	if (!bh) {
		const struct pci_ops *cur_ops = READ_ONCE(bus->ops);

		bh = gs_find_hook_by_ops(cur_ops);
		if (bh && bh->orig_ops) {
			ret = bh->orig_ops->write(bus, devfn, where, size, val);
		} else if (cur_ops && cur_ops->write &&
			   cur_ops->write != gs_ops_write) {
			ret = cur_ops->write(bus, devfn, where, size, val);
		} else {
			ret = PCIBIOS_DEVICE_NOT_FOUND;
		}
		goto out;
	}
	if (!bh->orig_ops) {
		ret = PCIBIOS_DEVICE_NOT_FOUND;
		goto out;
	}

	p = gs_find_pf(bus, devfn);
	if (p && !p->is_std && p->sriov_hidden &&
	    where == (int)p->sriov_pos + PCI_SRIOV_NUM_VF &&
	    (size == 2 || size == 4)) {
		track_numvf = true;
		numvf_val = (u16)(val & 0xffffU);
		WRITE_ONCE(p->req_numvfs, (u32)numvf_val | GS_REQ_VALID);
	}

	ret = bh->orig_ops->write(bus, devfn, where, size, val);

	if (track_numvf && !ret)
		WRITE_ONCE(p->req_numvfs,
			   (u32)numvf_val | GS_REQ_VALID | GS_REQ_WRITE_OK);

out:
	smp_mb__before_atomic();
	atomic_dec(&gs_in_flight);
	return ret;
}

static int gs_ops_add_bus(struct pci_bus *bus)
{
	struct gs_bus_hook *bh;
	struct pci_ops *orig = NULL;
	int ret = 0;

	atomic_inc(&gs_in_flight);
	smp_mb__after_atomic();

	bh = gs_find_hook_by_ops(READ_ONCE(bus->ops));
	if (bh) {
		orig = bh->orig_ops;
		if (bus != READ_ONCE(bh->bus) && orig)
			pci_bus_set_ops(bus, orig);
	}
	if (orig && orig->add_bus)
		ret = orig->add_bus(bus);

	smp_mb__before_atomic();
	atomic_dec(&gs_in_flight);
	return ret;
}

static void gs_ops_remove_bus(struct pci_bus *bus)
{
	struct gs_bus_hook *bh;
	struct pci_ops *orig = NULL;
	unsigned int i, n;

	atomic_inc(&gs_in_flight);
	smp_mb__after_atomic();

	bh = gs_find_bus_hook(bus);
	if (bh) {
		orig = bh->orig_ops;
		WRITE_ONCE(bh->bus, NULL);
		n = smp_load_acquire(&gs_npfs);
		for (i = 0; i < n; i++)
			if (READ_ONCE(gs_pfs[i].bus) == bus)
				WRITE_ONCE(gs_pfs[i].bus, NULL);
	} else {
		bh = gs_find_hook_by_ops(READ_ONCE(bus->ops));
		if (bh)
			orig = bh->orig_ops;
	}
	if (orig) {
		if (READ_ONCE(bus->ops) != orig)
			pci_bus_set_ops(bus, orig);
		if (orig->remove_bus)
			orig->remove_bus(bus);
	}

	smp_mb__before_atomic();
	atomic_dec(&gs_in_flight);
}

/* ----------------------------------------------------------- MSI-X unhide */

static int gs_set_msix_hidden(struct pci_dev *pf, const struct gs_device *e,
			      bool hidden)
{
	u32 cya;
	int ret;

	ret = pci_read_config_dword(pf, e->msix_hide_pos, &cya);
	if (ret)
		return pcibios_err_to_errno(ret);
	if (hidden)
		cya |= BIT(GS_MSIX_HIDE_BIT);
	else
		cya &= ~BIT(GS_MSIX_HIDE_BIT);
	return pcibios_err_to_errno(pci_write_config_dword(pf, e->msix_hide_pos,
							    cya));
}

/*
 * Relink a hidden MSI-X capability by clearing 0x41C[29]; the MSI-X
 * capability itself is not written. Sets *@unhid when it cleared the bit.
 * The caller holds @pf's device lock.
 */
static int gs_unhide_msix_locked(struct pci_dev *pf, const struct gs_device *e,
				 bool *unhid)
{
	u32 cya = 0;
	u16 flags = 0;
	u8 linked, id = 0;
	int ret;

	*unhid = false;
	linked = pci_find_capability(pf, PCI_CAP_ID_MSIX);
	if (linked) {
		pci_info(pf, KBUILD_MODNAME ": MSI-X is linked at %#x; nothing to do\n",
			 linked);
		return 0;
	}
	if (pf->driver) {
		pci_err(pf, KBUILD_MODNAME ": driver %s is bound; MSI-X can only be relinked on an unbound PF\n",
			pf->driver->name);
		return -EBUSY;
	}
	if (pci_num_vf(pf)) {
		pci_err(pf, KBUILD_MODNAME ": %d VFs are enabled; refusing the MSI-X write\n",
			pci_num_vf(pf));
		return -EBUSY;
	}
	/* After an unbind current_state may be PCI_UNKNOWN with config access fine. */
	if (pf->current_state != PCI_D0 && pf->current_state != PCI_UNKNOWN) {
		pci_err(pf, KBUILD_MODNAME ": power state D%d; MSI-X needs D0\n",
			pf->current_state);
		return -EBUSY;
	}
	if (pf->cfg_size < e->msix_hide_pos + 4 ||
	    e->msix_pos + PCI_MSIX_FLAGS + 2 > PCI_CFG_SPACE_SIZE) {
		pci_err(pf, KBUILD_MODNAME ": config space too small (%d bytes) for MSI-X at %#x / hide register %#x\n",
			pf->cfg_size, e->msix_pos, e->msix_hide_pos);
		return -EINVAL;
	}

	ret = pci_read_config_byte(pf, e->msix_pos + PCI_CAP_LIST_ID, &id);
	if (!ret)
		ret = pci_read_config_word(pf, e->msix_pos + PCI_MSIX_FLAGS,
					   &flags);
	if (!ret)
		ret = pci_read_config_dword(pf, e->msix_hide_pos, &cya);
	if (ret) {
		pci_err(pf, KBUILD_MODNAME ": config read failed (%d)\n", ret);
		return pcibios_err_to_errno(ret);
	}
	if (id == 0xff && flags == 0xffff && cya == ~0U) {
		pci_err(pf, KBUILD_MODNAME ": device config space inaccessible (all-ones read)\n");
		return -ENODEV;
	}
	if (id != PCI_CAP_ID_MSIX) {
		pci_warn(pf, KBUILD_MODNAME ": no MSI-X capability at %#x (ID %#04x); MSI-X stays hidden\n",
			 e->msix_pos, id);
		return 0;
	}
	if (flags & PCI_MSIX_FLAGS_ENABLE) {
		pci_err(pf, KBUILD_MODNAME ": hidden MSI-X is already enabled (control %#06x); refusing\n",
			flags);
		return -EBUSY;
	}
	if (!(cya & BIT(GS_MSIX_HIDE_BIT))) {
		pci_warn(pf, KBUILD_MODNAME ": %#x bit %u is already clear but MSI-X is not linked; unknown state, MSI-X stays hidden\n",
			 e->msix_hide_pos, GS_MSIX_HIDE_BIT);
		return 0;
	}

	ret = gs_set_msix_hidden(pf, e, false);
	if (ret) {
		pci_err(pf, KBUILD_MODNAME ": clearing %#x bit %u failed (%d)\n",
			e->msix_hide_pos, GS_MSIX_HIDE_BIT, ret);
		return ret;
	}
	*unhid = true;

	ret = pci_read_config_dword(pf, e->msix_hide_pos, &cya);
	if (ret || (cya & BIT(GS_MSIX_HIDE_BIT))) {
		pci_err(pf, KBUILD_MODNAME ": %#x bit %u did not clear (read %#010x, %d)\n",
			e->msix_hide_pos, GS_MSIX_HIDE_BIT, cya, ret);
		return -EIO;
	}
	linked = pci_find_capability(pf, PCI_CAP_ID_MSIX);
	if (linked != e->msix_pos) {
		pci_err(pf, KBUILD_MODNAME ": the chain links MSI-X at %#x, expected %#x\n",
			linked, e->msix_pos);
		return -EIO;
	}
	pci_info(pf, KBUILD_MODNAME ": MSI-X linked at %#x, %u vectors (%#x bit %u cleared); remove and rescan the PF before a driver binds\n",
		 linked, (flags & PCI_MSIX_FLAGS_QSIZE) + 1, e->msix_hide_pos,
		 GS_MSIX_HIDE_BIT);
	return 0;
}

static int gs_unhide_msix(struct pci_dev *pf, const struct gs_device *e,
			  bool *unhid)
{
	int ret;

	device_lock(&pf->dev);
	ret = gs_unhide_msix_locked(pf, e, unhid);
	device_unlock(&pf->dev);
	return ret;
}

/* ------------------------------------------------------- load-time checks */

static bool gs_ext_hdr_at(struct pci_dev *dev, u16 pos, u16 id, u32 *hdr_out)
{
	u32 hdr = 0;

	if (pos < PCI_CFG_SPACE_SIZE || pos + 4 > dev->cfg_size)
		return false;
	if (pci_read_config_dword(dev, pos, &hdr))
		return false;
	if (!gs_ext_cap_hdr_is(hdr, id, 1))
		return false;
	if (hdr_out)
		*hdr_out = hdr;
	return true;
}

/*
 * Check whether @dev's hidden ARI capability is usable on the legacy bdfs path:
 * version 1 header, non-zero Next Function Number (preserves HDA audio at fn 1),
 * and PCI_SCAN_ALL_PCIE_DEVS is not set (which would probe slots 1-31 on a
 * 3-bit-decoding card and create phantom aliases).
 */
static bool gs_hidden_ari(struct pci_dev *dev, const struct gs_device *e,
			  u32 *ari_hdr_out)
{
	u32 hdr = 0, cap = 0;

	if (!ari || dev->devfn != 0 ||
	    pci_has_flag(PCI_SCAN_ALL_PCIE_DEVS) ||
	    pci_find_next_ext_capability(dev, 0, PCI_EXT_CAP_ID_ARI) ||
	    !gs_ext_hdr_at(dev, e->ari_pos, PCI_EXT_CAP_ID_ARI, &hdr) ||
	    e->ari_pos + PCI_ARI_CAP + 4 > dev->cfg_size ||
	    pci_read_config_dword(dev, e->ari_pos + PCI_ARI_CAP, &cap))
		return false;
	if (PCI_ARI_CAP_NFN(cap & 0xffffU) == 0)
		return false;
	if (ari_hdr_out)
		*ari_hdr_out = hdr;
	return true;
}

/*
 * Determine whether @pf uses (or will use on the upcoming rescan) 8-bit ARI
 * function numbering (0..255) rather than 3-bit slot numbering (0..7).
 *
 * When ARI Forwarding is already enabled on @pf->bus, return true.
 * When Linux has not yet enumerated SR-IOV on @pf (e.g. Ada/Ampere right after
 * enabling hardware ARI/SR-IOV before the single empty-bus rescan), check
 * whether ARI is already linked in @pf's standard chain and supported by the
 * upstream port so a single rescan suffices without falsely capping at 4 VFs.
 */
static bool gs_ari_enabled(struct pci_dev *pf)
{
	struct pci_dev *port;
	u32 devcap2 = 0;

	if (pf->devfn != 0)
		return false;
	if (pci_ari_enabled(pf->bus))
		return true;
	if (pci_sriov_get_totalvfs(pf) > 0)
		return false;
	if (!ari || pci_has_flag(PCI_SCAN_ALL_PCIE_DEVS))
		return false;
	if (!pci_find_next_ext_capability(pf, 0, PCI_EXT_CAP_ID_ARI))
		return false;
	port = pf->bus->self;
	if (!port || !pci_is_pcie(pf))
		return false;
	if (pcie_capability_read_dword(port, PCI_EXP_DEVCAP2, &devcap2))
		return false;
	return !!(devcap2 & PCI_EXP_DEVCAP2_ARI);
}

/*
 * Walk @pf's hardware extended capability chain to locate:
 *   - *@match_pos: the capability whose next pointer equals @want_next (if non-zero),
 *   - *@last_pos:  the tail capability whose next pointer is 0.
 */
static int gs_find_ext_splice_point(struct pci_dev *pf, u16 want_next,
				    u16 *match_pos, u16 *last_pos)
{
	int pos = PCI_CFG_SPACE_SIZE;
	int ttl = (PCI_CFG_SPACE_EXP_SIZE - PCI_CFG_SPACE_SIZE) / 8;
	u32 hdr = 0;

	*match_pos = 0;
	*last_pos = 0;
	if (pf->cfg_size <= PCI_CFG_SPACE_SIZE)
		return -EINVAL;

	while (pos >= PCI_CFG_SPACE_SIZE && pos + 4 <= pf->cfg_size && ttl-- > 0) {
		u16 next;

		if (pci_read_config_dword(pf, pos, &hdr))
			return -EIO;
		if (!hdr || hdr == ~0U)
			break;
		next = PCI_EXT_CAP_NEXT(hdr);
		if (want_next && next == want_next && !*match_pos)
			*match_pos = (u16)pos;
		if (!next) {
			*last_pos = (u16)pos;
			break;
		}
		pos = next;
	}
	return (*match_pos || *last_pos) ? 0 : -EINVAL;
}

/*
 * Record occupied functions of @pf's bus (below @fns), excluding @pf's own VFs.
 */
static void gs_slot_occupied(struct pci_dev *pf, unsigned int fns,
			     struct gs_fn_mask *mask)
{
	unsigned int fn;
	unsigned int base = fns == GS_SLOT_FNS ? PCI_DEVFN(PCI_SLOT(pf->devfn), 0) : 0;
	unsigned int self = pf->devfn - base;
	struct pci_dev *d;

	memset(mask, 0, sizeof(*mask));
	gs_fn_mask_set(mask, self);
	for (fn = 0; fn < fns; fn++) {
		if (fn == self)
			continue;
		d = pci_get_slot(pf->bus, base + fn);
		if (!d)
			continue;
		if (!d->is_virtfn || pci_physfn(d) != pf)
			gs_fn_mask_set(mask, fn);
		pci_dev_put(d);
	}
}

/*
 * Plan the extended-capability chain splice for a legacy hidden-cap PF.
 */
static int gs_plan_legacy_relink(struct pci_dev *pf, const struct gs_device *e,
				 struct gs_pf *p, bool linked_sriov,
				 bool use_hidden_ari, u32 sriov_hdr,
				 u32 ari_hdr)
{
	u16 match_pos = 0, last_pos = 0;
	u16 sriov_next, tail_next, ari_next;
	int ret;

	if (!linked_sriov) {
		sriov_next = PCI_EXT_CAP_NEXT(sriov_hdr);
		tail_next = sriov_next;
		if (sriov_next == e->ari_pos &&
		    e->ari_pos >= PCI_CFG_SPACE_SIZE &&
		    e->ari_pos + 4 <= pf->cfg_size) {
			u32 raw_ari_hdr = ari_hdr;

			if (!raw_ari_hdr &&
			    !pci_read_config_dword(pf, e->ari_pos, &raw_ari_hdr) &&
			    raw_ari_hdr && raw_ari_hdr != ~0U)
				tail_next = PCI_EXT_CAP_NEXT(raw_ari_hdr);
			else if (raw_ari_hdr && raw_ari_hdr != ~0U)
				tail_next = PCI_EXT_CAP_NEXT(raw_ari_hdr);
		}

		ret = gs_find_ext_splice_point(pf, tail_next, &match_pos, &last_pos);
		if (ret) {
			pci_err(pf, KBUILD_MODNAME ": cannot locate extended capability splice point\n");
			return ret;
		}

		if (match_pos) {
			p->relink_pos = match_pos;
			p->relink_orig_next = tail_next;
			p->relink_target = e->sriov_pos;
			if (use_hidden_ari) {
				if (sriov_next != e->ari_pos) {
					p->sriov_next_override_valid = true;
					p->sriov_next_override = e->ari_pos;
					p->ari_next_override_valid = true;
					p->ari_next_override = tail_next;
				}
			} else if (sriov_next != tail_next) {
				p->sriov_next_override_valid = true;
				p->sriov_next_override = tail_next;
			}
		} else {
			p->relink_pos = last_pos;
			p->relink_orig_next = 0;
			p->relink_target = e->sriov_pos;
			if (use_hidden_ari) {
				p->sriov_next_override_valid = true;
				p->sriov_next_override = e->ari_pos;
				p->ari_next_override_valid = true;
				p->ari_next_override = 0;
			} else {
				p->sriov_next_override_valid = true;
				p->sriov_next_override = 0;
			}
		}
		return 0;
	}

	/* Forced reveal: SR-IOV already in standard chain; splice hidden ARI only if usable. */
	if (use_hidden_ari) {
		ari_next = PCI_EXT_CAP_NEXT(ari_hdr);
		ret = gs_find_ext_splice_point(pf, ari_next, &match_pos, &last_pos);
		if (ret) {
			pci_err(pf, KBUILD_MODNAME ": cannot locate extended capability splice point for ARI\n");
			return ret;
		}
		if (match_pos) {
			p->relink_pos = match_pos;
			p->relink_orig_next = ari_next;
			p->relink_target = e->ari_pos;
		} else {
			p->relink_pos = last_pos;
			p->relink_orig_next = 0;
			p->relink_target = e->ari_pos;
			p->ari_next_override_valid = true;
			p->ari_next_override = 0;
		}
	}
	return 0;
}

/*
 * Validate one legacy hidden-capability PF (from bdfs=).
 */
static int gs_check_legacy_pf(struct pci_dev *pf, const struct gs_bdf *b,
			      unsigned int want, struct gs_pf *p)
{
	const struct gs_device *e;
	struct gs_fn_mask slot;
	u16 linked, total = 0, numvfs = 0, offset = 0, stride = 0;
	u32 sriov_hdr = 0, ari_hdr = 0;
	enum gs_vf_geometry g;
	unsigned int limit;
	bool use_hidden_ari;
	int ret;

	if (!pf) {
		pr_err("%04x:%02x:%02x.%x: no such PCI device\n", b->domain,
		       b->bus, PCI_SLOT(b->devfn), PCI_FUNC(b->devfn));
		return -ENODEV;
	}
	if (pf->vendor != PCI_VENDOR_ID_NVIDIA || pf->is_virtfn) {
		pci_err(pf, KBUILD_MODNAME ": %04x:%04x%s is not an NVIDIA physical function\n",
			pf->vendor, pf->device, pf->is_virtfn ? " (VF)" : "");
		return -EINVAL;
	}
	if (pci_num_vf(pf)) {
		pci_err(pf, KBUILD_MODNAME ": %d VFs are enabled; refusing\n",
			pci_num_vf(pf));
		return -EBUSY;
	}
	e = gs_device_entry(pf->device);
	if (!gs_device_listed(e))
		pci_warn(pf, KBUILD_MODNAME ": " GS_UNLISTED_FMT "\n", pf->device,
			 gs_generation_name(e->generation),
			 gs_device_unlisted_tail(pf->device));
	if (!gs_generation_hidden_caps(e->generation)) {
		pci_err(pf, KBUILD_MODNAME ": 10de:%04x (%s) has no hidden capabilities to reveal; use vfcount_bdfs/blackwell_bdfs\n",
			pf->device, gs_generation_name(e->generation));
		return -EINVAL;
	}

	pci_info(pf, KBUILD_MODNAME ": %s %s (%s) subsystem %04x:%04x, vGPU target 10de:%04x %s\n",
		 e->die, e->name, gs_generation_name(e->generation),
		 pf->subsystem_vendor, pf->subsystem_device,
		 gs_target_of(e)->device, gs_target_of(e)->name);

	p->bdf = *b;
	p->bus = pf->bus;
	p->entry = e;
	p->is_std = false;
	p->want_vfs = (u16)want;

	gs_slot_occupied(pf, GS_SLOT_FNS, &slot);
	p->occupied_slot = (unsigned int)slot.w[0];

	use_hidden_ari = gs_hidden_ari(pf, e, &ari_hdr);
	if (use_hidden_ari)
		p->ari_pos = e->ari_pos;

	linked = pci_find_next_ext_capability(pf, 0, PCI_EXT_CAP_ID_SRIOV);
	if (linked) {
		p->sriov_pos = linked;
		p->sriov_hidden = false;
		if (pf->cfg_size >= linked + PCI_SRIOV_TOTAL_VF + 2)
			pci_read_config_word(pf, linked + PCI_SRIOV_TOTAL_VF,
					     &p->hw_totalvfs);
		pci_info(pf, KBUILD_MODNAME ": SR-IOV is in the standard chain at %#x (listed by force): it is used as it is; only hidden ARI and MSI-X handling apply\n",
			 linked);
		ret = gs_plan_legacy_relink(pf, e, p, true, use_hidden_ari,
					    0, ari_hdr);
		if (ret)
			return ret;
		goto ari_warn;
	}

	if (pf->cfg_size < e->sriov_pos + PCI_SRIOV_VF_STRIDE + 2 ||
	    pci_read_config_dword(pf, e->sriov_pos, &sriov_hdr) ||
	    pci_read_config_word(pf, e->sriov_pos + PCI_SRIOV_TOTAL_VF, &total) ||
	    pci_read_config_word(pf, e->sriov_pos + PCI_SRIOV_NUM_VF, &numvfs) ||
	    pci_read_config_word(pf, e->sriov_pos + PCI_SRIOV_VF_OFFSET, &offset) ||
	    pci_read_config_word(pf, e->sriov_pos + PCI_SRIOV_VF_STRIDE, &stride)) {
		pci_err(pf, KBUILD_MODNAME ": cannot read config space at %#x (size %d)\n",
			e->sriov_pos, pf->cfg_size);
		return -EIO;
	}
	if (!gs_ext_cap_hdr_is(sriov_hdr, PCI_EXT_CAP_ID_SRIOV, 1)) {
		pci_err(pf, KBUILD_MODNAME ": %#x reads %#010x, not an SR-IOV version 1 header; refusing\n",
			e->sriov_pos, sriov_hdr);
		return -EINVAL;
	}
	if (!total) {
		pci_err(pf, KBUILD_MODNAME ": TotalVFs at %#x reads 0; this card offers no VFs; refusing\n",
			e->sriov_pos);
		return -EINVAL;
	}

	limit = gs_vf_limit(e, total, want);
	g = gs_vf_geometry_check(limit, offset, stride, p->occupied_slot);
	if (g != GS_GEOM_OK) {
		pci_err(pf, KBUILD_MODNAME ": first VF offset %u / stride %u (read at NumVFs %u) for %u VFs, functions in use %#04x: %s; refusing\n",
			offset, stride, numvfs, limit, p->occupied_slot,
			gs_vf_geometry_text(g));
		return -EINVAL;
	}

	p->sriov_pos = e->sriov_pos;
	p->sriov_hidden = true;
	p->hw_totalvfs = total;

	ret = gs_plan_legacy_relink(pf, e, p, false, use_hidden_ari,
				    sriov_hdr, ari_hdr);
	if (ret)
		return ret;

	pci_info(pf, KBUILD_MODNAME ": SR-IOV hidden at %#x (splice %#x -> %#x): hardware TotalVFs %u, vfs=%u, VF offset %u, stride %u; %u VFs visible after a rescan\n",
		 e->sriov_pos, p->relink_pos, p->relink_target, total, want,
		 offset, stride, limit);

ari_warn:
	if (ari && pf->devfn == 0 && pci_has_flag(PCI_SCAN_ALL_PCIE_DEVS))
		pci_warn(pf, KBUILD_MODNAME ": ARI stays off for this card: pci=pcie_scan_all (or a platform quirk) scans every slot below the port, and hidden ARI would expose function aliases\n");
	else if (ari && pf->devfn == 0 &&
		 !pci_find_next_ext_capability(pf, 0, PCI_EXT_CAP_ID_ARI) &&
		 !use_hidden_ari)
		pci_warn(pf, KBUILD_MODNAME ": ARI stays off for this card: no usable hidden ARI capability at %#x (needs version 1 and a non-zero next function number)\n",
			 e->ari_pos);

	return 0;
}

/*
 * Validate one standard-chain PF (from vfcount_bdfs / blackwell_bdfs).
 */
static int gs_check_std_pf(struct pci_dev *pf, const struct gs_bdf *b,
			   unsigned int want, struct gs_pf *p)
{
	const struct gs_device *e;
	u16 pos, total = 0, numvfs = 0, offset = 0, stride = 0;
	enum gs_vf_geometry g;
	unsigned int fns;
	struct gs_fn_mask occupied;
	char used[96];
	bool ari_active;

	if (!pf) {
		pr_err("%04x:%02x:%02x.%x: no such PCI device\n", b->domain,
		       b->bus, PCI_SLOT(b->devfn), PCI_FUNC(b->devfn));
		return -ENODEV;
	}
	if (pf->vendor != PCI_VENDOR_ID_NVIDIA || pf->is_virtfn) {
		pci_err(pf, KBUILD_MODNAME ": %04x:%04x%s is not an NVIDIA physical function\n",
			pf->vendor, pf->device, pf->is_virtfn ? " (VF)" : "");
		return -EINVAL;
	}
	if (pci_num_vf(pf)) {
		pci_err(pf, KBUILD_MODNAME ": %d VFs are enabled; refusing\n",
			pci_num_vf(pf));
		return -EBUSY;
	}
	e = gs_device_entry(pf->device);
	if (!gs_device_listed(e))
		pci_warn(pf, KBUILD_MODNAME ": " GS_UNLISTED_FMT "\n", pf->device,
			 gs_generation_name(e->generation),
			 gs_device_unlisted_tail(pf->device));
	pci_info(pf, KBUILD_MODNAME ": %s %s (%s) subsystem %04x:%04x\n", e->die,
		 e->name, gs_generation_name(e->generation),
		 pf->subsystem_vendor, pf->subsystem_device);

	pos = pci_find_next_ext_capability(pf, 0, PCI_EXT_CAP_ID_SRIOV);
	if (!pos) {
		pci_err(pf, KBUILD_MODNAME ": its standard capability chain has no SR-IOV capability; refusing\n");
		return -EINVAL;
	}
	if (pf->cfg_size < pos + PCI_SRIOV_VF_STRIDE + 2 ||
	    pci_read_config_word(pf, pos + PCI_SRIOV_TOTAL_VF, &total) ||
	    pci_read_config_word(pf, pos + PCI_SRIOV_NUM_VF, &numvfs) ||
	    pci_read_config_word(pf, pos + PCI_SRIOV_VF_OFFSET, &offset) ||
	    pci_read_config_word(pf, pos + PCI_SRIOV_VF_STRIDE, &stride)) {
		pci_err(pf, KBUILD_MODNAME ": cannot read config space at %#x (size %d)\n",
			pos, pf->cfg_size);
		return -EIO;
	}
	if (!total) {
		pci_err(pf, KBUILD_MODNAME ": TotalVFs at %#x reads 0; this card offers no VFs; refusing\n",
			pos);
		return -EINVAL;
	}
	if (want <= total)
		pci_info(pf, KBUILD_MODNAME ": configured vfs=%u is not above hardware TotalVFs %u: the card keeps its own count\n",
			 want, total);

	ari_active = gs_ari_enabled(pf);
	fns = ari_active ? GS_ARI_FNS : GS_SLOT_FNS;
	gs_slot_occupied(pf, fns, &occupied);
	g = gs_vf_geometry_check_fns(want, offset, stride, &occupied, fns);
	if (g != GS_GEOM_OK) {
		gs_fn_mask_text(&occupied, fns, used, sizeof(used));
		pci_err(pf, KBUILD_MODNAME ": first VF offset %u / stride %u (read at NumVFs %u) for %u VFs (ARI=%d), functions in use %s: %s; refusing\n",
			offset, stride, numvfs, want, ari_active, used,
			gs_vf_geometry_text(g));
		return -EINVAL;
	}

	p->bdf = *b;
	p->bus = pf->bus;
	p->entry = e;
	p->is_std = true;
	p->sriov_pos = pos;
	p->hw_totalvfs = total;
	p->want_vfs = (u16)want;

	pci_info(pf, KBUILD_MODNAME ": SR-IOV at %#x: hardware TotalVFs %u -> %u VFs (ARI=%d, offset %u, stride %u) after a rescan\n",
		 pos, total, gs_vf_raise(total, want), ari_active, offset, stride);
	return 0;
}

static int gs_init_pf_vfs(const struct gs_bdf *sel, unsigned int n,
			  const struct gs_bdf *std, unsigned int nstd,
			  unsigned int *sel_vfs, unsigned int *std_vfs,
			  unsigned int std_default)
{
	switch (gs_parse_pf_vfs(pf_vfs, sel, n, std, nstd, sel_vfs, std_vfs,
				vfs, std_default)) {
	case GS_PF_VFS_OK:
		return 0;
	case GS_PF_VFS_NOT_LISTED:
		pr_err("pf_vfs names a PF that is in neither bdfs nor vfcount_bdfs/blackwell_bdfs, got \"%s\"\n",
		       pf_vfs);
		return -EINVAL;
	case GS_PF_VFS_TWICE:
		pr_err("pf_vfs names a PF twice, got \"%s\"\n", pf_vfs);
		return -EINVAL;
	default:
		pr_err("pf_vfs must be comma-separated address=N entries (address dddd:bb:ss.0 of a listed PF, N 1-%u for bdfs, 1-%u for vfcount_bdfs/blackwell_bdfs), got \"%s\"\n",
		       GS_VFS_CEILING_HIDDEN, GS_VFS_MAX, pf_vfs);
		return -EINVAL;
	}
}

/* ----------------------------------------------------------- init / exit */

struct gs_init_work {
	struct gs_bdf sel_bdfs[GS_MAX_PFS];
	struct gs_bdf std_bdfs[GS_MAX_PFS];
	unsigned int sel_vfs[GS_MAX_PFS];
	unsigned int std_vfs[GS_MAX_PFS];
	struct pci_dev *devs[GS_MAX_PFS];
	bool unhid[GS_MAX_PFS];
};

static int __init geforce_sriov_init(void)
{
	struct gs_init_work *w;
	const char *std_bdfs_str;
	unsigned int std_vfs_val;
	unsigned int i, j, npfs = 0, nbuses = 0;
	int n, nstd, ret = 0, ret2;

	if (vfs < 1 || vfs > GS_VFS_CEILING_HIDDEN) {
		pr_err("vfs must be 1-%u, got %u\n", GS_VFS_CEILING_HIDDEN, vfs);
		return -EINVAL;
	}
	if (*blackwell_bdfs && *vfcount_bdfs) {
		pr_err("specify either blackwell_bdfs or vfcount_bdfs, not both\n");
		return -EINVAL;
	}
	if (blackwell_vfs && vfcount_vfs) {
		pr_err("specify either blackwell_vfs or vfcount_vfs, not both\n");
		return -EINVAL;
	}

	std_bdfs_str = *vfcount_bdfs ? vfcount_bdfs : blackwell_bdfs;
	std_vfs_val = vfcount_vfs ? vfcount_vfs : blackwell_vfs;

	w = kzalloc(sizeof(*w), GFP_KERNEL);
	if (!w)
		return -ENOMEM;

	n = gs_parse_pf_bdf_list(bdfs, w->sel_bdfs, GS_MAX_PFS);
	if (n < 0) {
		pr_err("bdfs must be 1-%u comma-separated PFs dddd:bb:ss.0 as named in /sys/bus/pci/devices (lowercase, function 0, domain up to %x, no repeats), got \"%s\"\n",
		       GS_MAX_PFS, GS_PCI_DOMAIN_MAX, bdfs);
		ret = -EINVAL;
		goto out_free;
	}
	nstd = gs_parse_pf_bdf_list(std_bdfs_str, w->std_bdfs, GS_MAX_PFS);
	if (nstd < 0) {
		pr_err("vfcount_bdfs/blackwell_bdfs must be comma-separated PFs dddd:bb:ss.0 in the format of bdfs (at most %u, no repeats), got \"%s\"\n",
		       GS_MAX_PFS, std_bdfs_str);
		ret = -EINVAL;
		goto out_free;
	}
	if (n == 0 && nstd == 0) {
		pr_err("no PFs listed; pass bdfs and/or vfcount_bdfs (or blackwell_bdfs)\n");
		ret = -EINVAL;
		goto out_free;
	}
	if ((unsigned int)n + (unsigned int)nstd > GS_MAX_PFS) {
		pr_err("at most %u total PFs may be listed across bdfs and vfcount_bdfs/blackwell_bdfs\n",
		       GS_MAX_PFS);
		ret = -EINVAL;
		goto out_free;
	}
	if (nstd && (std_vfs_val < 1 || std_vfs_val > GS_VFS_MAX)) {
		pr_err("vfcount_vfs/blackwell_vfs must be 1-%u when vfcount_bdfs/blackwell_bdfs lists a PF, got %u\n",
		       GS_VFS_MAX, std_vfs_val);
		ret = -EINVAL;
		goto out_free;
	}
	if (!nstd && std_vfs_val) {
		pr_err("vfcount_vfs/blackwell_vfs=%u needs vfcount_bdfs or blackwell_bdfs; no standard-chain PF is listed\n",
		       std_vfs_val);
		ret = -EINVAL;
		goto out_free;
	}
	for (i = 0; i < (unsigned int)n; i++)
		for (j = 0; j < (unsigned int)nstd; j++)
			if (gs_pf_vfs_same(&w->sel_bdfs[i], &w->std_bdfs[j])) {
				pr_err("%04x:%02x:%02x.%x is in both bdfs and vfcount_bdfs/blackwell_bdfs; a PF may appear in only one list\n",
				       w->sel_bdfs[i].domain, w->sel_bdfs[i].bus,
				       PCI_SLOT(w->sel_bdfs[i].devfn),
				       PCI_FUNC(w->sel_bdfs[i].devfn));
				ret = -EINVAL;
				goto out_free;
			}

	ret = gs_init_pf_vfs(w->sel_bdfs, (unsigned int)n, w->std_bdfs,
			     (unsigned int)nstd, w->sel_vfs, w->std_vfs,
			     std_vfs_val);
	if (ret)
		goto out_free;

	memset(gs_pfs, 0, sizeof(gs_pfs));
	memset(gs_buses, 0, sizeof(gs_buses));

	pci_lock_rescan_remove();

	for (i = 0; i < (unsigned int)n; i++) {
		w->devs[npfs] = pci_get_domain_bus_and_slot((int)w->sel_bdfs[i].domain,
							    w->sel_bdfs[i].bus,
							    w->sel_bdfs[i].devfn);
		ret = gs_check_legacy_pf(w->devs[npfs], &w->sel_bdfs[i],
					 w->sel_vfs[i], &gs_pfs[npfs]);
		if (ret) {
			npfs++;
			goto out_unlock;
		}
		npfs++;
	}
	for (j = 0; j < (unsigned int)nstd; j++) {
		w->devs[npfs] = pci_get_domain_bus_and_slot((int)w->std_bdfs[j].domain,
							    w->std_bdfs[j].bus,
							    w->std_bdfs[j].devfn);
		ret = gs_check_std_pf(w->devs[npfs], &w->std_bdfs[j],
				      w->std_vfs[j], &gs_pfs[npfs]);
		if (ret) {
			npfs++;
			goto out_unlock;
		}
		npfs++;
	}

	/* Verify bus->ops on every target bus before mutating anything. */
	for (i = 0; i < npfs; i++) {
		struct pci_bus *bus = w->devs[i]->bus;
		struct pci_ops *orig = bus ? bus->ops : NULL;
		bool seen = false;

		if (!orig || !orig->read || !orig->write ||
		    orig->read == gs_ops_read) {
			pci_err(w->devs[i], KBUILD_MODNAME ": unsupported bus->ops on bus %04x:%02x\n",
				gs_pfs[i].bdf.domain, gs_pfs[i].bdf.bus);
			ret = -EINVAL;
			goto out_unlock;
		}
		for (j = 0; j < nbuses; j++) {
			if (gs_buses[j].bus == bus) {
				seen = true;
				break;
			}
		}
		if (!seen) {
			struct gs_bus_hook *bh = &gs_buses[nbuses++];

			bh->bus = bus;
			bh->orig_ops = orig;
			bh->ops = *orig;
			bh->ops.add_bus = gs_ops_add_bus;
			bh->ops.remove_bus = gs_ops_remove_bus;
			bh->ops.read = gs_ops_read;
			bh->ops.write = gs_ops_write;
		}
	}

	/*
	 * Relink hidden MSI-X (0x41C[29]=0) on every Ampere/Ada PF in EITHER
	 * bdfs or vfcount_bdfs/blackwell_bdfs (generations with hidden caps).
	 */
	if (msix) {
		for (i = 0; i < npfs; i++) {
			const struct gs_device *e = gs_pfs[i].entry;

			if (!gs_generation_hidden_caps(e->generation) ||
			    !e->msix_hide_pos || !e->msix_pos)
				continue;
			ret = gs_unhide_msix(w->devs[i], e, &w->unhid[i]);
			if (ret)
				goto out_restore;
		}
	}

	smp_store_release(&gs_npfs, npfs);
	smp_store_release(&gs_nbuses, nbuses);

	for (j = 0; j < nbuses; j++)
		pci_bus_set_ops(gs_buses[j].bus, &gs_buses[j].ops);

	pr_info("pci_ops hook active for %u legacy PF(s) and %u standard-chain PF(s) across %u bus(es): ari=%d msix=%d vfs=%u vfcount_vfs=%u; remove and rescan each PF now\n",
		(unsigned int)n, (unsigned int)nstd, nbuses, ari, msix, vfs,
		std_vfs_val);
	goto out_unlock;

out_restore:
	for (i = 0; i < npfs; i++) {
		const struct gs_device *e = gs_pfs[i].entry;

		if (!w->unhid[i])
			continue;
		device_lock(&w->devs[i]->dev);
		ret2 = gs_set_msix_hidden(w->devs[i], e, true);
		device_unlock(&w->devs[i]->dev);
		if (ret2)
			pci_err(w->devs[i], KBUILD_MODNAME ": could not set %#x bit %u again; a cold boot restores it\n",
				e->msix_hide_pos, GS_MSIX_HIDE_BIT);
	}
out_unlock:
	pci_unlock_rescan_remove();
	for (i = 0; i < npfs; i++)
		pci_dev_put(w->devs[i]);
	if (ret) {
		smp_store_release(&gs_npfs, 0);
		smp_store_release(&gs_nbuses, 0);
	}
out_free:
	kfree(w);
	return ret;
}

static void gs_restore_bus_tree(struct pci_bus *bus,
				const struct pci_ops *hook_ops,
				struct pci_ops *orig_ops, unsigned int depth)
{
	struct pci_bus *child;

	if (!bus || depth >= 256)
		return;
	if (READ_ONCE(bus->ops) == hook_ops)
		pci_bus_set_ops(bus, orig_ops);
	list_for_each_entry(child, &bus->children, node)
		gs_restore_bus_tree(child, hook_ops, orig_ops, depth + 1);
}

static void __exit geforce_sriov_exit(void)
{
	unsigned int i, nbuses, npfs;

	pci_lock_rescan_remove();
	nbuses = smp_load_acquire(&gs_nbuses);
	npfs = smp_load_acquire(&gs_npfs);
	for (i = 0; i < nbuses; i++) {
		struct pci_bus *bus = READ_ONCE(gs_buses[i].bus);

		if (bus)
			gs_restore_bus_tree(bus, &gs_buses[i].ops,
					    gs_buses[i].orig_ops, 0);
	}
	pci_unlock_rescan_remove();

	/*
	 * Quiesce lockless x86 config readers and any in-flight gs_ops_{read,write}
	 * callers. Under CONFIG_PCI_LOCKLESS_CONFIG + CONFIG_PREEMPT, a reader can
	 * be preempted between loading bus->ops->read and incrementing gs_in_flight
	 * (or after decrementing it before returning); synchronize_rcu_tasks() waits
	 * for every preempted task to reach a voluntary schedule point before .text
	 * is unmapped.
	 */
	synchronize_rcu();
#ifdef CONFIG_TASKS_RCU
	synchronize_rcu_tasks();
#endif
	while (atomic_read_acquire(&gs_in_flight) != 0)
		cpu_relax();
	msleep(10);
	while (atomic_read_acquire(&gs_in_flight) != 0)
		cpu_relax();

	for (i = 0; i < nbuses; i++)
		WRITE_ONCE(gs_buses[i].bus, NULL);
	for (i = 0; i < npfs; i++)
		WRITE_ONCE(gs_pfs[i].bus, NULL);
	smp_store_release(&gs_nbuses, 0);
	smp_store_release(&gs_npfs, 0);

	pr_info("pci_ops hook removed for %u bus(es); active SR-IOV state remains until the PF is removed and rescanned\n",
		nbuses);
}

module_init(geforce_sriov_init);
module_exit(geforce_sriov_exit);
MODULE_DESCRIPTION("PCI bus-ops helper: SR-IOV, ARI and MSI-X presentation and VF-count sizing for listed NVIDIA PFs without CONFIG_LIVEPATCH (geforce-sriov " GS_VERSION ")");
MODULE_VERSION(GS_VERSION);
MODULE_LICENSE("Dual MIT/GPL");
