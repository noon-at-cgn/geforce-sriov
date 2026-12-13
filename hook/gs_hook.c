// SPDX-License-Identifier: MIT
// Originally developed for geforce-sriov (https://github.com/noon-at-cgn/geforce-sriov).
// If you copy or adapt this mechanism, please credit https://github.com/noon-at-cgn/geforce-sriov.
/*
 * geforce-sriov identity hook: an LD_PRELOAD ioctl wrapper for nvidia-vgpud.
 *
 * After the driver has answered, a successful NV2080_CTRL_CMD_BUS_GET_PCI_INFO reply is
 * presented under the vGPU target ID of the shared device table (include/gs_devices.h), with
 * the subsystem the daemon's environment names for that card (GS_HOOK_ENV_SUBSYSTEM) or else
 * the table's, when the driver attributes it to a selected card. The attribution asks the
 * driver, per reply, which GPU (PCI domain, bus, slot) the daemon's handle belongs to, with
 * read-only RM controls on the daemon's own fd and client; no handle or answer is cached.
 * Nothing else is changed. Fail closed: unless the process is nvidia-vgpud, the config lists
 * cards in bdfs, the running driver is of a major the package admits (GS_ADMITTED_MAJORS)
 * and a selected card resolves to a table entry, every ioctl passes through unchanged.
 * See docs/technical-reference.md#userspace-identity-hook.
 *
 * Adapted from earlier unpublished code by the same copyright holder, which was itself trimmed
 * from a fork of vgpu_unlock-rs 2.5.0 (https://github.com/mbilker/vgpu_unlock-rs, MIT,
 * Copyright (c) 2021 Jonathan Johansson, Copyright (c) 2021 Matt Bilker), which builds on
 * DualCoder's vgpu_unlock (https://github.com/DualCoder/vgpu_unlock). Licence and notices:
 * hook/LICENSE.
 */
#ifndef _GNU_SOURCE
#define _GNU_SOURCE
#endif
#include <dirent.h>
#include <dlfcn.h>
#include <errno.h>
#include <fcntl.h>
#include <limits.h>
#include <sched.h>
#include <stdarg.h>
#include <stdatomic.h>
#include <stdbool.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/ioctl.h> /* checks the interposer against libc's ioctl prototype */
#include <sys/syscall.h>
#include <sys/stat.h>
#include <syslog.h>
#include <unistd.h>

#include "gs_devices.h"
#include "gs_hook.h"

/*
 * Pin dlsym and dlerror to the baseline glibc symbol version when building on
 * glibc >= 2.34 so the shared object still loads under LD_PRELOAD on older
 * hosts such as Unraid 6.12 (glibc 2.33).
 */
#if defined(__GLIBC__) && (__GLIBC__ > 2 || (__GLIBC__ == 2 && __GLIBC_MINOR__ >= 34))
# if defined(__x86_64__)
__asm__(".symver gs_dlsym_compat, dlsym@GLIBC_2.2.5");
__asm__(".symver gs_dlerror_compat, dlerror@GLIBC_2.2.5");
extern void *gs_dlsym_compat(void *handle, const char *symbol);
extern char *gs_dlerror_compat(void);
#  define gs_dlsym gs_dlsym_compat
#  define gs_dlerror gs_dlerror_compat
# elif defined(__aarch64__)
__asm__(".symver gs_dlsym_compat, dlsym@GLIBC_2.17");
__asm__(".symver gs_dlerror_compat, dlerror@GLIBC_2.17");
extern void *gs_dlsym_compat(void *handle, const char *symbol);
extern char *gs_dlerror_compat(void);
#  define gs_dlsym gs_dlsym_compat
#  define gs_dlerror gs_dlerror_compat
# endif
#endif
#ifndef gs_dlsym
# define gs_dlsym dlsym
# define gs_dlerror dlerror
#endif

#define GS_HOOK_EXPORT __attribute__((visibility("default")))
/* The keys of one config: global CLI keys plus up to 8 per-card keys (vfs, type, vf_types, scheduler, frame_rate_cap, vf_bar1, force, ...) per GS_MAX_PFS card. */
#define MAX_KEYS 512
_Static_assert(MAX_KEYS >= 32 + 8 * GS_MAX_PFS, "MAX_KEYS must cover all global + per-card keys for GS_MAX_PFS GPUs");
/* Any non-zero value: a query whose status the driver did not write is never NV_OK. */
#define QUERY_STATUS_UNSET 0xffffffffu
/* id_holders() reasons: a whole sysfs entry name (up to NAME_MAX) plus the text around it. */
#define REASON_LEN (NAME_MAX + 64)
/*
 * Test build only (read through test_env_or()): the symbol looked up as the next ioctl. A name
 * no library defines stands for a failed lookup (hook/tests/run_hook_tests.c sets it).
 */
#define GS_HOOK_TEST_ENV_NEXT_IOCTL "GEFORCE_SRIOV_TEST_NEXT_IOCTL"

typedef int (*ioctl_fn)(int, unsigned long, ...);

/* One mapped card: a selected PF (function 0) and its presented identity. */
struct card {
	uint32_t domain;
	uint8_t bus;
	uint8_t slot;
	unsigned short device;
	unsigned short target;
	unsigned short target_subsystem; /* GS_HOOK_ENV_SUBSYSTEM or the target's; 0: the board's own is kept */
	unsigned int generation; /* the table row's generation */
	/*
	 * At startup every NVIDIA physical function with this device ID was a mapped card, all
	 * presenting the same subsystem, so a reply whose GPU the driver cannot name may be
	 * rewritten by its device ID, once a fresh scan of the PCI devices still shows the same
	 * (id_holders()).
	 */
	bool id_unique;
	char name[GS_BDF_STR_SIZE];
	atomic_bool logged_rewrite;
};

struct config {
	size_t n_bdfs;
	struct gs_bdf bdfs[GS_MAX_PFS];
	/* force.<address>=<list>: the mechanisms forced on that card (gs_parse_mechs()); only identity matters here */
	size_t n_force;
	struct gs_bdf force_bdf[GS_MAX_PFS];
	unsigned int force_mask[GS_MAX_PFS];
};

/* Written once under ensure_hook_init(), read-only afterwards (apart from the log-once flags). */
static struct {
	ioctl_fn next;
	bool active;
	size_t n_cards;
	struct card cards[GS_MAX_PFS];
	char devices[PATH_MAX]; /* <sysfs root>/bus/pci/devices */
} hook;

enum {
	HOOK_INIT_UNINIT = 0,
	HOOK_INIT_RUNNING = 1,
	HOOK_INIT_DONE = 2,
};

static atomic_int hook_init_state = HOOK_INIT_UNINIT;
static atomic_bool logged_pci_size, logged_finn, logged_unmapped, logged_pci_other,
	logged_pci_mismatch, logged_pci_fallback, logged_pci_unattributed, logged_pci_fallback_refused;

__attribute__((format(printf, 2, 3))) static void hook_log(int prio, const char *fmt, ...)
{
	char line[512];
	va_list ap;

	va_start(ap, fmt);
	vsnprintf(line, sizeof(line), fmt, ap);
	va_end(ap);
#ifdef GS_HOOK_TEST_ENV
	(void)prio; /* only the syslog branch uses the priority */
	fprintf(stderr, "geforce-sriov-hook: %s\n", line); /* tests: keep the host's syslog clean */
#else
	syslog(LOG_DAEMON | prio, "geforce-sriov-hook: %s", line);
#endif
}

static const char *test_env_or(const char *env, const char *dflt)
{
#ifdef GS_HOOK_TEST_ENV
	const char *v = secure_getenv(env);

	if (v && *v)
		return v;
#else
	(void)env;
#endif
	return dflt;
}

/*
 * Read at most cap bytes of an open file into buf (NUL-terminated, buf has cap + 1 bytes).
 * Returns the length, or -1 with errno set (EFBIG when the file holds more than cap bytes).
 */
static ssize_t read_fd(int fd, char *buf, size_t cap)
{
	size_t len = 0;

	for (;;) {
		char extra;
		ssize_t n = len < cap ? read(fd, buf + len, cap - len) : read(fd, &extra, 1);

		if (n < 0) {
			if (errno == EINTR)
				continue;
			return -1;
		}
		if (n == 0)
			break;
		if (len == cap) {
			errno = EFBIG;
			return -1;
		}
		len += (size_t)n;
	}
	buf[len] = '\0';
	return (ssize_t)len;
}

static ssize_t read_path(const char *path, char *buf, size_t cap)
{
	int fd = open(path, O_RDONLY | O_CLOEXEC | O_NOCTTY);
	ssize_t n;
	int err;

	if (fd < 0)
		return -1;
	n = read_fd(fd, buf, cap);
	err = errno;
	close(fd);
	errno = err;
	return n;
}

/* The shared PF list parser (gs_devices.h): canonical dddd:bb:ss.0, distinct, 1..GS_MAX_PFS. */
static bool parse_bdfs(const char *v, size_t n, struct config *cfg)
{
	char text[GS_BDF_LIST_STR_SIZE];
	int count;

	if (n >= sizeof(text))
		return false;
	memcpy(text, v, n);
	text[n] = '\0';
	count = gs_parse_pf_bdf_list(text, cfg->bdfs, GS_MAX_PFS);
	if (count <= 0)
		return false;
	cfg->n_bdfs = (size_t)count;
	return true;
}

/* force.<address>=<list> (key text after "force." in k, kn bytes; value v, vn bytes): the shared parsers of gs_devices.h. */
static bool parse_force(const char *k, size_t kn, const char *v, size_t vn, struct config *cfg)
{
	char addr[GS_BDF_STR_SIZE];
	struct gs_bdf b;

	if (kn >= sizeof(addr) || cfg->n_force == GS_MAX_PFS)
		return false;
	memcpy(addr, k, kn);
	addr[kn] = '\0';
	if (!gs_parse_pf_bdf(addr, &b) || !gs_parse_mechs(v, (unsigned int)vn, &cfg->force_mask[cfg->n_force]))
		return false;
	cfg->force_bdf[cfg->n_force++] = b;
	return true;
}

/* The mechanisms force.<address> forces on card b; 0 without the key. */
static unsigned int forced(const struct config *cfg, const struct gs_bdf *b)
{
	for (size_t i = 0; i < cfg->n_force; i++)
		if (gs_pf_vfs_same(&cfg->force_bdf[i], b))
			return cfg->force_mask[i];
	return 0;
}

/*
 * The shared key=value format (agreed with the CLI's config.Parse()): '\n'-separated lines
 * (optional trailing '\r' for CRLF), leading/trailing spaces or tabs trimmed, empty lines and
 * '#' comments (including inline '#' comments) ignored, otherwise key = value with optional
 * spaces/tabs around '=', key [a-z0-9_.:]+, non-empty value with no internal whitespace or
 * control characters, and no duplicate keys. Keys the hook does not use are ignored. Any
 * violation makes the whole file invalid.
 */
static bool is_hws(unsigned char c)
{
	return c == ' ' || c == '\t';
}

static bool parse_config(const char *text, size_t len, struct config *cfg, char *why,
			 size_t why_len)
{
	struct { const char *p; size_t n; } keys[MAX_KEYS];
	size_t n_keys = 0, line_no = 0, pos = 0;

	memset(cfg, 0, sizeof(*cfg));
	while (pos < len) {
		const char *line = text + pos;
		const char *nl = memchr(line, '\n', len - pos);
		size_t n = nl ? (size_t)(nl - line) : len - pos;
		const char *eq;
		const char *hash;
		const char *key;
		const char *val;
		size_t key_n, val_n;

		pos += n + 1;
		line_no++;
		if (n > 0 && line[n - 1] == '\r')
			n--;
		for (size_t i = 0; i < n; i++) {
			unsigned char c = (unsigned char)line[i];

			if (c == '\r' || c == '\v' || c == '\f' || c == '\0') {
				snprintf(why, why_len, "line %zu: control character or NUL", line_no);
				return false;
			}
		}
		while (n > 0 && is_hws((unsigned char)line[0])) {
			line++;
			n--;
		}
		while (n > 0 && is_hws((unsigned char)line[n - 1]))
			n--;
		if (n == 0 || line[0] == '#')
			continue;
		hash = memchr(line, '#', n);
		if (hash) {
			n = (size_t)(hash - line);
			while (n > 0 && is_hws((unsigned char)line[n - 1]))
				n--;
			if (n == 0)
				continue;
		}
		eq = memchr(line, '=', n);
		if (!eq) {
			snprintf(why, why_len, "line %zu: not key=value", line_no);
			return false;
		}
		key = line;
		key_n = (size_t)(eq - line);
		while (key_n > 0 && is_hws((unsigned char)key[key_n - 1]))
			key_n--;
		val = eq + 1;
		val_n = (size_t)((line + n) - val);
		while (val_n > 0 && is_hws((unsigned char)val[0])) {
			val++;
			val_n--;
		}
		if (key_n == 0 || val_n == 0) {
			snprintf(why, why_len, "line %zu: not key=value", line_no);
			return false;
		}
		for (size_t i = 0; i < key_n; i++) {
			char c = key[i];

			if (!((c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '_' || c == '.' || c == ':')) {
				snprintf(why, why_len, "line %zu: key is not [a-z0-9_.:]+", line_no);
				return false;
			}
		}
		for (size_t i = 0; i < val_n; i++) {
			if (is_hws((unsigned char)val[i])) {
				snprintf(why, why_len, "line %zu: whitespace inside value", line_no);
				return false;
			}
		}
		for (size_t i = 0; i < n_keys; i++) {
			if (keys[i].n == key_n && memcmp(keys[i].p, key, key_n) == 0) {
				snprintf(why, why_len, "line %zu: duplicate key", line_no);
				return false;
			}
		}
		if (n_keys == MAX_KEYS) {
			snprintf(why, why_len, "more than %d keys", MAX_KEYS);
			return false;
		}
		keys[n_keys].p = key;
		keys[n_keys++].n = key_n;

#define KEY_IS(lit) (key_n == sizeof(lit) - 1 && memcmp(key, lit, key_n) == 0)
		if (KEY_IS("bdfs") && !parse_bdfs(val, val_n, cfg)) {
			snprintf(why, why_len,
				 "line %zu: bdfs must be 1-%u distinct dddd:bb:ss.0, comma-separated",
				 line_no, GS_MAX_PFS);
			return false;
		}
		if (key_n > 6 && memcmp(key, "force.", 6) == 0 && !parse_force(key + 6, key_n - 6, val, val_n, cfg)) {
			snprintf(why, why_len, "line %zu: force.<address> needs a PF dddd:bb:ss.0 and a list of livepatch, identity, vfcount",
				 line_no);
			return false;
		}
#undef KEY_IS
	}
	return true;
}

enum config_state { CONFIG_OK, CONFIG_ABSENT, CONFIG_BAD };

static enum config_state load_config(const char *path, struct config *cfg, char *why,
				     size_t why_len)
{
	int fd = open(path, O_RDONLY | O_CLOEXEC | O_NOCTTY);
	struct stat st;
	char *text;
	ssize_t n;
	bool ok;

	if (fd < 0) {
		if (errno == ENOENT)
			return CONFIG_ABSENT;
		snprintf(why, why_len, "cannot open: %s", strerror(errno));
		return CONFIG_BAD;
	}
	if (fstat(fd, &st) != 0 || !S_ISREG(st.st_mode)) {
		snprintf(why, why_len, "not a regular file");
		close(fd);
		return CONFIG_BAD;
	}
	/* Enables a rewrite in a root daemon: only its owner (root in production) may write it. */
	if ((st.st_mode & (S_IWGRP | S_IWOTH)) || (st.st_uid != 0 && st.st_uid != geteuid())) {
		snprintf(why, why_len, "writable by group/others or not owned by root");
		close(fd);
		return CONFIG_BAD;
	}
	text = malloc(GS_HOOK_CONFIG_MAX_BYTES + 1);
	if (!text) {
		snprintf(why, why_len, "out of memory");
		close(fd);
		return CONFIG_BAD;
	}
	n = read_fd(fd, text, GS_HOOK_CONFIG_MAX_BYTES);
	close(fd);
	if (n < 0) {
		snprintf(why, why_len, "%s", errno == EFBIG ? "larger than 65536 bytes"
							      : strerror(errno));
		free(text);
		return CONFIG_BAD;
	}
	ok = parse_config(text, (size_t)n, cfg, why, why_len);
	free(text);
	return ok ? CONFIG_OK : CONFIG_BAD;
}

/* The version token of the "NVRM version:" first line, e.g. "580.159.01". */
static bool driver_version(char *out, size_t out_len, char *why, size_t why_len)
{
	static const char prefix[] = "NVRM version:";
	const char *path = test_env_or(GS_HOOK_TEST_ENV_DRIVER_VERSION, GS_HOOK_DRIVER_VERSION_PATH);
	char text[4096];
	char *p, *end;

	if (read_path(path, text, sizeof(text) - 1) < 0) {
		snprintf(why, why_len, "cannot read %s: %s", path, strerror(errno));
		return false;
	}
	end = strchr(text, '\n');
	if (end)
		*end = '\0';
	if (strncmp(text, prefix, sizeof(prefix) - 1) != 0) {
		snprintf(why, why_len, "%s does not start with \"%s\"", path, prefix);
		return false;
	}
	for (p = text + sizeof(prefix) - 1; *p; p = end) {
		size_t n, dots = 0;
		bool shape = true;

		while (*p == ' ' || *p == '\t')
			p++;
		end = p + strcspn(p, " \t");
		n = (size_t)(end - p);
		if (n == 0)
			break;
		for (size_t i = 0; i < n && shape; i++) {
			if (p[i] == '.')
				shape = i > 0 && p[i - 1] != '.' && ++dots <= 2;
			else
				shape = p[i] >= '0' && p[i] <= '9';
		}
		if (shape && dots >= 1 && p[n - 1] != '.') {
			if (n >= out_len)
				break;
			memcpy(out, p, n);
			out[n] = '\0';
			return true;
		}
	}
	snprintf(why, why_len, "no version number in %s", path);
	return false;
}

/* A sysfs ID file such as "0x10de\n". */
static bool read_id(const char *dir, const char *name, unsigned int *out)
{
	char path[PATH_MAX], text[16];
	const char *p;
	ssize_t n;

	if ((size_t)snprintf(path, sizeof(path), "%s/%s", dir, name) >= sizeof(path))
		return false;
	n = read_path(path, text, sizeof(text) - 1);
	if (n == 7 && text[6] == '\n')
		text[--n] = '\0';
	if (n != 6 || text[0] != '0' || text[1] != 'x')
		return false;
	p = text + 2;
	return gs_hex_n(&p, 4, out) == 1;
}

/* The PCI base class from a sysfs class file such as "0x030000\n" (0x03: display). */
static bool read_base_class(const char *dir, unsigned int *out)
{
	char path[PATH_MAX], text[16];
	const char *p;
	unsigned int class;
	ssize_t n;

	if ((size_t)snprintf(path, sizeof(path), "%s/class", dir) >= sizeof(path))
		return false;
	n = read_path(path, text, sizeof(text) - 1);
	if (n == 9 && text[8] == '\n')
		text[--n] = '\0';
	if (n != 8 || text[0] != '0' || text[1] != 'x')
		return false;
	p = text + 2;
	if (!gs_hex_n(&p, 6, &class))
		return false;
	*out = class >> 16;
	return true;
}

/* A sysfs PCI function, as far as the card rules care. */
enum fn_kind { FN_ABSENT, FN_UNREADABLE, FN_OTHER_VENDOR, FN_NVIDIA_VF, FN_NVIDIA_PF };

struct fn_info {
	unsigned int vendor;
	unsigned int device;
	unsigned int base; /* read only when asked for */
};

static enum fn_kind pci_fn(const char *devices, const char *name, bool want_class,
			   struct fn_info *f)
{
	char dir[PATH_MAX], physfn[PATH_MAX];
	struct stat st;

	if ((size_t)snprintf(dir, sizeof(dir), "%s/%s", devices, name) >= sizeof(dir) ||
	    (size_t)snprintf(physfn, sizeof(physfn), "%s/physfn", dir) >= sizeof(physfn))
		return FN_UNREADABLE;
	if (lstat(dir, &st) != 0)
		return errno == ENOENT ? FN_ABSENT : FN_UNREADABLE;
	if (!read_id(dir, "vendor", &f->vendor) || !read_id(dir, "device", &f->device))
		return FN_UNREADABLE;
	if (f->vendor != GS_VENDOR_NVIDIA)
		return FN_OTHER_VENDOR;
	if (lstat(physfn, &st) == 0)
		return FN_NVIDIA_VF;
	if (want_class && !read_base_class(dir, &f->base))
		return FN_UNREADABLE;
	return FN_NVIDIA_PF;
}

enum scan { SCAN_NONE, SCAN_FOUND, SCAN_FAILED };

/*
 * The driver names a GPU by domain, bus and slot only. Another NVIDIA display-class physical
 * function in the card's slot (functions 1-7; VFs and the audio function do not count) would
 * make that name ambiguous. The sysfs name of the function looked at last goes to found.
 */
static enum scan slot_scan(const char *devices, const struct gs_bdf *b, char *found)
{
	for (unsigned int fn = 1; fn < GS_SLOT_FNS; fn++) {
		struct fn_info f = { 0 };

		snprintf(found, GS_BDF_STR_SIZE, "%04x:%02x:%02x.%x", b->domain, b->bus & 0xffu,
			 (b->devfn >> 3) & 0x1fu, fn);
		switch (pci_fn(devices, found, true, &f)) {
		case FN_ABSENT:
		case FN_OTHER_VENDOR:
		case FN_NVIDIA_VF:
			continue;
		case FN_UNREADABLE:
			return SCAN_FAILED;
		case FN_NVIDIA_PF:
			if (f.base == 0x03)
				return SCAN_FOUND;
			continue;
		}
	}
	return SCAN_NONE;
}

static bool is_card(const char *name)
{
	for (size_t i = 0; i < hook.n_cards; i++)
		if (strcmp(hook.cards[i].name, name) == 0)
			return true;
	return false;
}

/*
 * Is `device` held only by mapped cards that still read as NVIDIA physical functions with that
 * ID? SCAN_NONE: yes. SCAN_FOUND: no, and why goes to `why`. SCAN_FAILED: an entry cannot be
 * read. Run at startup and again before every use of the device-ID fallback, never on the
 * attributed path.
 */
static enum scan id_holders(unsigned short device, char *why, size_t why_len)
{
	enum scan result = SCAN_NONE;
	struct dirent *e;
	DIR *d;

	for (size_t i = 0; i < hook.n_cards; i++) {
		const struct card *c = &hook.cards[i];
		struct fn_info f = { 0 };
		enum fn_kind kind;

		if (c->device != device)
			continue;
		kind = pci_fn(hook.devices, c->name, false, &f);
		if (kind == FN_UNREADABLE)
			return SCAN_FAILED;
		if (kind != FN_NVIDIA_PF || f.device != device) {
			snprintf(why, why_len, "card %s no longer reads as 10de:%04x", c->name, device);
			return SCAN_FOUND;
		}
	}
	d = opendir(hook.devices);
	if (!d)
		return SCAN_FAILED;
	while (result == SCAN_NONE && (e = readdir(d))) {
		struct fn_info f = { 0 };

		if (e->d_name[0] == '.')
			continue;
		switch (pci_fn(hook.devices, e->d_name, false, &f)) {
		case FN_ABSENT:
		case FN_UNREADABLE:
			result = SCAN_FAILED;
			continue;
		case FN_OTHER_VENDOR:
		case FN_NVIDIA_VF:
			continue;
		case FN_NVIDIA_PF:
			break;
		}
		if (f.device == device && !is_card(e->d_name)) {
			snprintf(why, why_len, "%s has device ID %04x but is unselected or skipped",
				 e->d_name, device);
			result = SCAN_FOUND;
		}
	}
	closedir(d);
	return result;
}

/*
 * Which cards may use the device-ID fallback, as far as the PCI devices show at startup. The
 * fallback presents the first card of a device ID, so it is also refused for an ID whose
 * mapped cards present different subsystems.
 */
static void mark_shared_ids(void)
{
	for (size_t i = 0; i < hook.n_cards; i++) {
		struct card *c = &hook.cards[i];
		bool seen = false;
		char why[REASON_LEN];

		for (size_t j = 0; j < i && !seen; j++) {
			if (hook.cards[j].device == c->device) {
				c->id_unique = hook.cards[j].id_unique;
				seen = true;
			}
		}
		if (seen)
			continue;
		switch (id_holders(c->device, why, sizeof(why))) {
		case SCAN_NONE:
			c->id_unique = true;
			break;
		case SCAN_FOUND:
			hook_log(LOG_INFO, "card %s: no device-ID fallback: %s", c->name, why);
			break;
		case SCAN_FAILED:
			hook_log(LOG_WARNING, "card %s: cannot scan the PCI devices; no device-ID "
				 "fallback", c->name);
			break;
		}
	}
	for (size_t i = 0; i < hook.n_cards; i++) {
		struct card *c = &hook.cards[i];

		for (size_t j = 0; j < hook.n_cards && c->id_unique; j++) {
			if (hook.cards[j].device == c->device &&
			    hook.cards[j].target_subsystem != c->target_subsystem) {
				c->id_unique = false;
				hook_log(LOG_INFO, "card %s: no device-ID fallback, the cards of "
					 "10de:%04x present different subsystems", c->name, c->device);
			}
		}
	}
}

/* A GS_HOOK_ENV_SUBSYSTEM value: "0x" or "0X", then 1 to 4 hex digits and nothing else, not zero. */
static bool parse_subsystem(const char *s, unsigned int *out)
{
	unsigned int v = 0, n = 0;

	if (s[0] != '0' || (s[1] != 'x' && s[1] != 'X'))
		return false;
	for (s += 2; *s; s++) {
		char ch = *s;
		unsigned int d;

		if (ch >= '0' && ch <= '9')
			d = (unsigned int)(ch - '0');
		else if (ch >= 'a' && ch <= 'f')
			d = (unsigned int)(ch - 'a' + 10);
		else if (ch >= 'A' && ch <= 'F')
			d = (unsigned int)(ch - 'A' + 10);
		else
			return false;
		if (++n > 4)
			return false;
		v = v * 16 + d;
	}
	if (n == 0 || v == 0)
		return false;
	*out = v;
	return true;
}

/*
 * Resolve the selected PFs to cards. A card must be an NVIDIA display-class physical function
 * (an unlisted device ID is treated as its generation, D193), alone among NVIDIA display
 * functions in its slot, and its GS_HOOK_ENV_SUBSYSTEM variable, when set, must be valid. Cards
 * may share a device ID: each reply is attributed to one card by its bus address. A card whose
 * device ID already is its generation's target keeps its own identity (only the subsystem the
 * daemon's environment names is presented) unless force.<address> names identity (D194).
 */
static size_t build_cards(const struct config *cfg)
{
	const char *devices = hook.devices;

	for (size_t i = 0; i < cfg->n_bdfs; i++) {
		const struct gs_bdf *b = &cfg->bdfs[i];
		const struct gs_device *gd;
		char name[GS_BDF_STR_SIZE], other[GS_BDF_STR_SIZE];
		struct fn_info f = { 0 };
		enum fn_kind kind;

		snprintf(name, sizeof(name), "%04x:%02x:%02x.%x", b->domain, b->bus & 0xffu,
			 (b->devfn >> 3) & 0x1fu, b->devfn & 7u);
		kind = pci_fn(devices, name, true, &f);
		if (kind == FN_ABSENT || kind == FN_UNREADABLE) {
			hook_log(LOG_WARNING, "card %s: cannot read %s/%s/{vendor,device,class}; "
				 "skipped", name, devices, name);
			continue;
		}
		if (kind == FN_NVIDIA_VF) {
			hook_log(LOG_WARNING, "card %s: is a virtual function; skipped", name);
			continue;
		}
		if (kind != FN_NVIDIA_PF) {
			hook_log(LOG_WARNING, "card %s: %04x:%04x is not an NVIDIA physical function; skipped",
				 name, f.vendor, f.device);
			continue;
		}
		gd = gs_device_entry(f.device);
		if (!gs_device_listed(gd))
			hook_log(LOG_WARNING, "card %s: " GS_UNLISTED_FMT, name, f.device,
				 gs_generation_name(gd->generation), gs_device_unlisted_tail(f.device));
		if (f.base != 0x03) {
			hook_log(LOG_WARNING, "card %s: PCI base class %02x is not display; skipped",
				 name, f.base);
			continue;
		}
		switch (slot_scan(devices, b, other)) {
		case SCAN_NONE:
			break;
		case SCAN_FOUND:
			hook_log(LOG_ERR, "card %s: ambiguous slot, %s is another NVIDIA display "
				 "function; skipped", name, other);
			continue;
		case SCAN_FAILED:
			hook_log(LOG_ERR, "card %s: cannot read %s in the same slot; skipped", name,
				 other);
			continue;
		}

		const struct gs_target *t = gs_target_of(gd);
		bool identity = gs_needs_identity(gd, f.device) || (forced(cfg, b) & (1u << GS_MECH_IDENTITY));
		char var[GS_HOOK_ENV_SUBSYSTEM_SIZE];
		unsigned int sub = identity ? t->subsystem : 0;
		const char *sub_text;
		bool from_env;

		gs_hook_subsystem_var(var, sizeof(var), b->domain, b->bus, b->devfn >> 3, b->devfn & 7u);
		sub_text = secure_getenv(var);
		from_env = sub_text && *sub_text;
		if (from_env && !parse_subsystem(sub_text, &sub)) {
			hook_log(LOG_ERR, "card %s: %s=%s is not \"0x\" and 1 to 4 hex digits, not "
				 "zero; skipped", name, var, sub_text);
			continue;
		}

		struct card *c = &hook.cards[hook.n_cards++];

		c->domain = b->domain;
		c->bus = (uint8_t)b->bus;
		c->slot = (uint8_t)(b->devfn >> 3);
		c->device = (unsigned short)f.device;
		c->target = identity ? t->device : (unsigned short)f.device;
		c->target_subsystem = (unsigned short)sub;
		c->generation = gd->generation;
		c->id_unique = false; /* until mark_shared_ids() */
		memcpy(c->name, name, sizeof(name));
		if (!identity)
			hook_log(LOG_INFO, "card %s: %s (10de:%04x, %s) already has the %s's device ID; identity rewrite skipped "
				 "(force.%s=identity applies it), subsystem %s", name, gd->name, f.device, gd->die, t->name, name,
				 from_env ? sub_text : "kept");
		else if (from_env)
			hook_log(LOG_INFO, "card %s: %s (10de:%04x, %s) presented as %s (10de:%04x, subsystem 10de:%04x from %s)",
				 name, gd->name, f.device, gd->die, t->name, c->target, sub, var);
		else if (sub)
			hook_log(LOG_INFO, "card %s: %s (10de:%04x, %s) presented as %s (10de:%04x, subsystem 10de:%04x)",
				 name, gd->name, f.device, gd->die, t->name, c->target, sub);
		else
			hook_log(LOG_INFO, "card %s: %s (10de:%04x, %s) presented as %s (10de:%04x), subsystem kept",
				 name, gd->name, f.device, gd->die, t->name, c->target);
	}
	if (hook.n_cards)
		mark_shared_ids();
	return hook.n_cards;
}

/* Parse leading "<digits>." without strtoul (avoids __isoc23_strtoul@GLIBC_2.38). */
static unsigned long parse_driver_major(const char *ver)
{
	unsigned long major = 0;
	const char *p = ver;

	if (*p < '0' || *p > '9')
		return 0;
	while (*p >= '0' && *p <= '9') {
		unsigned int d = (unsigned int)(*p - '0');

		if (major > (ULONG_MAX - d) / 10)
			return 0;
		major = major * 10 + d;
		p++;
	}
	return *p == '.' ? major : 0;
}

/* Gates after the process check, in order; on any failure the hook stays inactive. */
static void decide(void)
{
	const char *path = secure_getenv(GS_HOOK_ENV_CONFIG);
	const char *root = test_env_or(GS_HOOK_TEST_ENV_SYSFS_ROOT, GS_HOOK_SYSFS_ROOT);
	char why[256], version[32];
	struct config cfg;
	bool supported = false;

	if (!path || !*path)
		path = GS_HOOK_DEFAULT_CONFIG;
	switch (load_config(path, &cfg, why, sizeof(why))) {
	case CONFIG_ABSENT:
		hook_log(LOG_INFO, "no config %s: every ioctl passes through", path);
		return;
	case CONFIG_BAD:
		hook_log(LOG_ERR, "config %s invalid (%s): every ioctl passes through", path, why);
		return;
	case CONFIG_OK:
		break;
	}
	if (cfg.n_bdfs == 0) {
		hook_log(LOG_INFO, "no bdfs in %s: every ioctl passes through", path);
		return;
	}
	if (!driver_version(version, sizeof(version), why, sizeof(why))) {
		hook_log(LOG_ERR, "driver version unknown (%s): every ioctl passes through", why);
		return;
	}
	supported = gs_major_admitted(parse_driver_major(version));
	if (!supported) {
		hook_log(LOG_ERR, "driver %s is not supported: every ioctl passes through",
			 version);
		return;
	}
	if ((size_t)snprintf(hook.devices, sizeof(hook.devices), "%s/bus/pci/devices", root) >=
		    sizeof(hook.devices) ||
	    build_cards(&cfg) == 0) {
		hook_log(LOG_ERR, "no selected card can be mapped: every ioctl passes through");
		return;
	}
	hook.active = true;
	hook_log(LOG_INFO,
		 "active for driver %s; replies are matched to cards by bus address. vGPU types and profile "
		 "memory are the target's from the vgpuConfig.xml the daemon reads; the hook changes none of them",
		 version);
}

/* The kernel's ioctl, used when dlsym() finds no next ioctl: -1 with errno set, as libc's wrapper returns. */
static int sys_ioctl(int fd, unsigned long request, ...)
{
	va_list ap;
	void *argp;

	va_start(ap, request);
	argp = va_arg(ap, void *);
	va_end(ap);
	return (int)syscall(SYS_ioctl, fd, request, argp);
}

/*
 * Re-entrancy guard for hook_init(): syslog()/fprintf()/dlsym() inside ensure_hook_init()
 * can invoke ioctl() (e.g. TCGETS on stderr or an interposer). Re-entering ensure_hook_init()
 * on the same thread would deadlock, so forward straight to the underlying ioctl while
 * hook_init() is running on the current thread.
 */
static _Thread_local bool in_hook_init;

static void hook_init(void)
{
	char comm[64];
	ssize_t n;

	in_hook_init = true;
	hook.next = (ioctl_fn)gs_dlsym(RTLD_NEXT, test_env_or(GS_HOOK_TEST_ENV_NEXT_IOCTL, "ioctl"));
	if (!hook.next) {
		const char *why = gs_dlerror();

		hook_log(LOG_ERR, "dlsym(RTLD_NEXT, \"ioctl\") failed (%s): every ioctl goes straight to the kernel",
			 why ? why : "no error text");
		hook.next = sys_ioctl;
		in_hook_init = false;
		return;
	}
	n = read_path("/proc/self/comm", comm, sizeof(comm) - 1);
	if (n > 0 && comm[n - 1] == '\n')
		comm[--n] = '\0';
	if (n > 0 && strcmp(comm, GS_HOOK_TARGET_PROCESS) == 0)
		decide();
	in_hook_init = false;
}

static void ensure_hook_init(void)
{
	int expected = HOOK_INIT_UNINIT;

	if (atomic_load_explicit(&hook_init_state, memory_order_acquire) == HOOK_INIT_DONE)
		return;
	if (atomic_compare_exchange_strong_explicit(&hook_init_state, &expected, HOOK_INIT_RUNNING,
						    memory_order_acq_rel, memory_order_acquire)) {
		hook_init();
		atomic_store_explicit(&hook_init_state, HOOK_INIT_DONE, memory_order_release);
		return;
	}
	while (atomic_load_explicit(&hook_init_state, memory_order_acquire) != HOOK_INIT_DONE)
		sched_yield();
}

__attribute__((constructor)) static void hook_ctor(void)
{
	int err = errno;

	ensure_hook_init();
	errno = err;
}

static void log_size_once(atomic_bool *flag, const char *what, uint32_t size, size_t want)
{
	if (!atomic_exchange(flag, true))
		hook_log(LOG_WARNING, "%s params are %u bytes, not %zu; replies left unchanged", what,
			 size, want);
}

/* Why an attribution failed, for one log line. */
struct query_error {
	uint32_t cmd;
	int err;         /* the ioctl failed with this errno */
	uint32_t status; /* else the RM status, when not NV_OK */
	const char *bad; /* else what was wrong with an NV_OK answer */
};

static void query_error_text(const struct query_error *e, char *buf, size_t len)
{
	if (e->bad)
		snprintf(buf, len, "query %08x: %s", e->cmd, e->bad);
	else if (e->err)
		snprintf(buf, len, "query %08x: ioctl errno %d", e->cmd, e->err);
	else
		snprintf(buf, len, "query %08x: status %#x", e->cmd, e->status);
}

/*
 * One read-only RM control on the daemon's fd and client, straight to the next ioctl (never
 * back into this wrapper). ioctl() restores the daemon's errno afterwards.
 */
static bool rm_query(int fd, uint32_t h_client, uint32_t h_object, uint32_t cmd, void *params,
		     uint32_t size, struct query_error *e)
{
	struct gs_nvos54 q = {
		.h_client = h_client,
		.h_object = h_object,
		.cmd = cmd,
		.flags = 0,
		.params = (uint64_t)(uintptr_t)params,
		.params_size = size,
		.status = QUERY_STATUS_UNSET,
	};
	int ret;

	errno = 0;
	ret = hook.next(fd, GS_NV_ESC_RM_CONTROL, &q);
	*e = (struct query_error){ .cmd = cmd, .status = q.status };
	if (ret != 0) {
		e->err = errno ? errno : EIO;
		return false;
	}
	return q.status == GS_NV_OK;
}

struct gpu_addr {
	uint32_t domain;
	uint16_t bus;
	uint16_t slot;
};

/* Subdevice handle -> gpuId (GPU_GET_ID) -> the GPU's domain, bus, slot (root GET_PCI_INFO). */
static bool subdevice_addr(int fd, uint32_t h_client, uint32_t h_subdevice, struct gpu_addr *a,
			   struct query_error *e)
{
	struct gs_gpu_id id = { 0 };
	struct gs_gpu_pci_loc loc;

	if (!rm_query(fd, h_client, h_subdevice, GS_NV2080_CTRL_CMD_GPU_GET_ID, &id, sizeof(id),
		      e))
		return false;
	loc = (struct gs_gpu_pci_loc){ .gpu_id = id.gpu_id };
	if (!rm_query(fd, h_client, h_client, GS_NV0000_CTRL_CMD_GPU_GET_PCI_INFO, &loc,
		      sizeof(loc), e))
		return false;
	if (loc.gpu_id != id.gpu_id || loc.bus > 0xff || loc.slot > 0x1f) {
		e->bad = "malformed PCI location";
		return false;
	}
	*a = (struct gpu_addr){ loc.domain, loc.bus, loc.slot };
	return true;
}

static struct card *card_at(const struct gpu_addr *a)
{
	for (size_t i = 0; i < hook.n_cards; i++) {
		struct card *c = &hook.cards[i];

		if (c->domain == a->domain && c->bus == a->bus && c->slot == a->slot)
			return c;
	}
	return NULL;
}

static uint32_t nvidia_word(unsigned short device)
{
	return ((uint32_t)device << 16) | GS_VENDOR_NVIDIA;
}

static void present(void *params, struct gs_pci_info *info, const struct card *c)
{
	info->pci_device_id = nvidia_word(c->target);
	if (c->target_subsystem) /* the vgpuConfig.xml entry names the subsystem: present it with the device */
		info->pci_sub_system_id = nvidia_word(c->target_subsystem);
	memcpy(params, info, sizeof(*info)); /* revision and pciExtDeviceId kept */
}

static void on_pci_info(int fd, const struct gs_nvos54 *io)
{
	void *params = (void *)(uintptr_t)io->params;
	const struct card *by_id = NULL;
	struct gs_pci_info info;
	struct query_error e = { 0 };
	struct gpu_addr a = { 0 };
	char why[96];

	memcpy(&info, params, sizeof(info));
	for (size_t i = 0; i < hook.n_cards && !by_id; i++)
		if (info.pci_device_id == nvidia_word(hook.cards[i].device))
			by_id = &hook.cards[i];
	if (!by_id) { /* no card has this device ID: nothing to ask the driver */
		if (!atomic_exchange(&logged_unmapped, true))
			hook_log(LOG_INFO, "GET_PCI_INFO: device word %08x is not a selected card; "
				 "unchanged", info.pci_device_id);
		return;
	}
	if (subdevice_addr(fd, io->h_client, io->h_object, &a, &e)) {
		struct card *c = card_at(&a);

		if (!c) {
			if (!atomic_exchange(&logged_pci_other, true))
				hook_log(LOG_INFO, "GET_PCI_INFO: reply from GPU %04x:%02x:%02x, not "
					 "a mapped card; unchanged", a.domain, a.bus, a.slot);
			return;
		}
		if (info.pci_device_id != nvidia_word(c->device)) {
			if (!atomic_exchange(&logged_pci_mismatch, true))
				hook_log(LOG_WARNING, "GET_PCI_INFO: reply from card %s has device "
					 "word %08x, not 10de:%04x; unchanged", c->name,
					 info.pci_device_id, c->device);
			return;
		}
		present(params, &info, c);
		if (!atomic_exchange(&c->logged_rewrite, true))
			hook_log(LOG_INFO, "GET_PCI_INFO: card %s 10de:%04x presented as 10de:%04x, "
				 "subsystem %08x%s", c->name, c->device, c->target,
				 info.pci_sub_system_id, c->target_subsystem ? "" : " (kept)");
		return;
	}
	query_error_text(&e, why, sizeof(why));
	if (by_id->id_unique) { /* only mapped cards had this ID, all with the same target and subsystem */
		char changed[REASON_LEN];
		enum scan now = id_holders(by_id->device, changed, sizeof(changed));

		if (now == SCAN_NONE) {
			present(params, &info, by_id);
			if (!atomic_exchange(&logged_pci_fallback, true))
				hook_log(LOG_WARNING, "GET_PCI_INFO: cannot attribute the reply to a "
					 "GPU (%s); 10de:%04x presented as 10de:%04x by device ID, "
					 "which only mapped cards have", why, by_id->device,
					 by_id->target);
			return;
		}
		if (!atomic_exchange(&logged_pci_fallback_refused, true))
			hook_log(LOG_WARNING, "GET_PCI_INFO: cannot attribute the reply to a GPU "
				 "(%s); unchanged, device-ID fallback refused: %s", why,
				 now == SCAN_FAILED ? "cannot scan the PCI devices" : changed);
		return;
	}
	if (!atomic_exchange(&logged_pci_unattributed, true))
		hook_log(LOG_WARNING, "GET_PCI_INFO: cannot attribute the reply to a GPU (%s); "
			 "unchanged", why);
}

/* p is the daemon's own NVOS54_PARAMETERS of an RM control the driver just completed on fd. */
static void after_rm_control(int fd, const struct gs_nvos54 *p)
{
	struct gs_nvos54 io;

	memcpy(&io, p, sizeof(io));
	if (io.status != GS_NV_OK || io.cmd != GS_NV2080_CTRL_CMD_BUS_GET_PCI_INFO)
		return;
	if (io.params_size != sizeof(struct gs_pci_info)) {
		log_size_once(&logged_pci_size, "GET_PCI_INFO", io.params_size,
			      sizeof(struct gs_pci_info));
		return;
	}
	if (io.flags & GS_NVOS54_FLAGS_FINN_SERIALIZED) {
		if (!atomic_exchange(&logged_finn, true))
			hook_log(LOG_WARNING, "FINN-serialized RM control; replies left unchanged");
		return;
	}
	if (io.params)
		on_pci_info(fd, &io);
}

/*
 * libc's variadic ioctl. The third argument is read as one void * and forwarded unchanged,
 * exactly as glibc's own wrapper does (sysdeps/unix/sysv/linux/ioctl.c: va_arg(args, void *)
 * then the syscall), so requests that take an integer or no argument reach the next ioctl
 * with the same register value glibc would have passed to the kernel.
 */
GS_HOOK_EXPORT int ioctl(int fd, unsigned long request, ...)
{
	va_list ap;
	void *argp;
	int err = errno;
	int ret;

	va_start(ap, request);
	argp = va_arg(ap, void *);
	va_end(ap);

	if (in_hook_init) {
		ioctl_fn next = hook.next ? hook.next : sys_ioctl;

		errno = err;
		return next(fd, request, argp);
	}
	ensure_hook_init();
	errno = err;
	ret = hook.next(fd, request, argp);
	if (ret < 0 || !hook.active || request != GS_NV_ESC_RM_CONTROL || !argp)
		return ret;

	/* The caller sees the driver's errno and return value, whatever happens below. */
	err = errno;
	after_rm_control(fd, argp);
	errno = err;
	return ret;
}
