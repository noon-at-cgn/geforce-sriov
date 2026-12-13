// SPDX-License-Identifier: GPL-2.0-only
/*
 * Firmware loading and integrity verification for geforce_sriov_plm.
 *
 * Strict SHA-256 and exact-size verification is enforced for the 3 chip-specific
 * derived blobs (booter_load, gsp_boot, gsp_boot_desc). For gsp_ga10x.bin,
 * either the pinned 610.43.03 SHA-256 OR any valid ELF64 containing .fwimage
 * (<= 128 MiB) and the chip's 4096-byte .fwsignature_{ad10x,ga10x} section is
 * accepted, with clear logging of which file was loaded.
 *
 * Adapted from Zagitta/gpu-unlock (GPL-2.0-only).
 */
#include <linux/device.h>
#include <linux/firmware.h>
#include <linux/module.h>
#include <linux/pci.h>
#include <linux/string.h>

#include "diagnostic.h"
#include "firmware.h"
#include "recipes.h"
#include "sha256.h"

#define PLM_BOOTER_MAGIC 0x314c5442u
#define PLM_FW_PATH_MAX  256

static bool fw_prefix_valid(const char *prefix)
{
	if (!prefix || !*prefix || prefix[0] == '/')
		return false;
	if (strstr(prefix, ".."))
		return false;
	return strlen(prefix) < PLM_FW_PATH_MAX - 64;
}

static int build_fw_path(char out[PLM_FW_PATH_MAX], const char *prefix, const char *name)
{
	int n;

	if (!fw_prefix_valid(prefix) || !name || !*name)
		return -EINVAL;
	n = snprintf(out, PLM_FW_PATH_MAX, "%s/%s", prefix, name);
	if (n <= 0 || n >= PLM_FW_PATH_MAX)
		return -ENAMETOOLONG;
	return 0;
}

/*
 * CONFIG_FW_CACHE attaches name records to devres even on request_firmware().
 * Scope each request so devres is empty before nvidia probes the card later.
 * Callers must hold pci_dev_lock(pdev) and verify !pdev->driver so no bound or
 * probing driver can race with devres_open_group()/devres_release_group().
 */
static int request_scoped(struct device *dev, const struct firmware **fw, const char *name)
{
	void *group;
	int ret;

	device_lock_assert(dev);
	if (dev->driver) {
		dev_err(dev, "geforce_sriov_plm: refusing firmware request %s while driver %s is bound\n",
			name, dev->driver->name);
		return -EBUSY;
	}
	group = devres_open_group(dev, NULL, GFP_KERNEL);
	if (!group) {
		dev_err(dev, "geforce_sriov_plm: asset request failed: %s error=%d\n",
			name, -ENOMEM);
		return -ENOMEM;
	}
	ret = request_firmware(fw, name, dev);
	devres_release_group(dev, group);
	if (ret)
		dev_err(dev, "geforce_sriov_plm: firmware request failed: %s (error=%d)\n",
			name, ret);
	return ret;
}

static int verify_pinned_blob(struct device *dev, const char *path,
			      const struct firmware *fw, size_t want_size,
			      const u8 want_sha[PLM_SHA256_DIGEST_SIZE])
{
	u8 got[PLM_SHA256_DIGEST_SIZE];

	if (fw->size != want_size) {
		dev_err(dev, "geforce_sriov_plm: %s size mismatch (%zu B, expected %zu B)\n",
			path, fw->size, want_size);
		return PLM_DIAG(-EINVAL);
	}
	plm_sha256(fw->data, fw->size, got);
	if (memcmp(got, want_sha, PLM_SHA256_DIGEST_SIZE) != 0) {
		dev_err(dev, "geforce_sriov_plm: %s SHA-256 mismatch (got %*phN, expected %*phN)\n",
			path, PLM_SHA256_DIGEST_SIZE, got, PLM_SHA256_DIGEST_SIZE, want_sha);
		return PLM_DIAG(-EINVAL);
	}
	return 0;
}

static int validate_booter(const struct firmware *fw, struct plm_booter_hdr *out,
			   const struct plm_booter_expect *expect)
{
	const u8 *data = fw->data;
	u32 magic, version, image_size, sig_bytes;
	struct plm_booter_hdr hdr;

	if (fw->size < 72)
		return PLM_DIAG(-EINVAL);
	memcpy(&magic, data, sizeof(magic));
	memcpy(&version, data + 4, sizeof(version));
	if (magic != PLM_BOOTER_MAGIC || version != 1)
		return PLM_DIAG(-EINVAL);
	memcpy(&hdr, data + 8, sizeof(hdr));
	memcpy(&image_size, data + 8 + sizeof(hdr), sizeof(image_size));
	memcpy(&sig_bytes, data + 12 + sizeof(hdr), sizeof(sig_bytes));
	if (!hdr.ucode_id || hdr.num_apps != 1 || sig_bytes != hdr.sig_bytes ||
	    image_size != expect->image_size ||
	    fw->size != 72u + image_size + sig_bytes)
		return PLM_DIAG(-EINVAL);
	if (hdr.ucode_id != expect->ucode_id || hdr.engine_id != 1 ||
	    hdr.num_sigs != expect->num_sigs ||
	    sig_bytes != expect->sig_bytes || hdr.os_code_off != 0 ||
	    hdr.os_code_size != 256 || hdr.os_data_off != expect->os_data_off ||
	    hdr.os_data_size != expect->os_data_size || hdr.app_code_off != 256 ||
	    hdr.app_code_size != expect->app_code_size || hdr.app_data_off != 256 ||
	    hdr.app_data_size != 0 || hdr.patch_loc != expect->patch_loc)
		return PLM_DIAG(-EINVAL);
	*out = hdr;
	return 0;
}

static void release_bundle(struct plm_firmware_bundle *assets)
{
	release_firmware(assets->gsp);
	release_firmware(assets->boot);
	memset(assets, 0, sizeof(*assets));
}

static int prepare_family(struct pci_dev *pdev, struct plm_firmware_bundle *assets,
			  const struct plm_fw_desc *load, const char *fw_prefix)
{
	const struct firmware *desc = NULL;
	char path[PLM_FW_PATH_MAX];
	u8 gsp_sha[PLM_SHA256_DIGEST_SIZE];
	bool pinned_gsp;
	int ret;

	ret = build_fw_path(path, fw_prefix, load->gsp);
	if (ret)
		return ret;
	ret = request_scoped(&pdev->dev, &assets->gsp, path);
	if (ret)
		return ret;

	ret = plm_elf_section(assets->gsp->data, assets->gsp->size,
			      ".fwimage", &assets->image_span);
	if (ret) {
		dev_err(&pdev->dev, "geforce_sriov_plm: %s invalid ELF64 or missing .fwimage (%d)\n",
			path, ret);
		return ret;
	}
	ret = plm_elf_section(assets->gsp->data, assets->gsp->size,
			      load->signature_section, &assets->sig_span);
	if (ret) {
		dev_err(&pdev->dev, "geforce_sriov_plm: %s missing ELF section %s (%d)\n",
			path, load->signature_section, ret);
		return ret;
	}
	if (!assets->image_span.size || assets->image_span.size > 128ull << 20 ||
	    assets->sig_span.size != 4096) {
		dev_err(&pdev->dev, "geforce_sriov_plm: %s unsupported section sizes (fwimage=%llu sig=%llu)\n",
			path, (unsigned long long)assets->image_span.size,
			(unsigned long long)assets->sig_span.size);
		return -EINVAL;
	}

	plm_sha256(assets->gsp->data, assets->gsp->size, gsp_sha);
	pinned_gsp = assets->gsp->size == PLM_PINNED_GSP_SIZE &&
		     memcmp(gsp_sha, plm_pinned_gsp_sha256, PLM_SHA256_DIGEST_SIZE) == 0;
	if (pinned_gsp) {
		dev_info(&pdev->dev, "geforce_sriov_plm: loaded %s (pinned 610.43.03, %zu B, fwimage=%llu B)\n",
			 path, assets->gsp->size, (unsigned long long)assets->image_span.size);
	} else {
		dev_info(&pdev->dev, "geforce_sriov_plm: loaded %s (compatible host ELF64, %zu B, fwimage=%llu B, %s=4096 B, sha256=%*phN)\n",
			 path, assets->gsp->size, (unsigned long long)assets->image_span.size,
			 load->signature_section, PLM_SHA256_DIGEST_SIZE, gsp_sha);
	}

	ret = plm_radix_plan_calc(assets->image_span.size, &assets->radix);
	if (ret)
		return ret;

	ret = build_fw_path(path, fw_prefix, load->boot);
	if (ret)
		return ret;
	ret = request_scoped(&pdev->dev, &assets->boot, path);
	if (ret)
		return ret;
	ret = verify_pinned_blob(&pdev->dev, path, assets->boot,
				 load->boot_size, load->boot_sha256);
	if (ret)
		return ret;

	ret = build_fw_path(path, fw_prefix, load->desc);
	if (ret)
		return ret;
	ret = request_scoped(&pdev->dev, &desc, path);
	if (ret)
		return ret;
	ret = verify_pinned_blob(&pdev->dev, path, desc,
				 load->desc_size, load->desc_sha256);
	if (!ret)
		ret = plm_boot_desc_parse(desc->data, desc->size,
					  assets->boot->size, &assets->boot_desc);
	release_firmware(desc);
	return ret;
}

static struct plm_firmware_bundle *
claim_bundle(struct plm_shared_fw *shared, const struct plm_fw_desc *fw)
{
	struct plm_firmware_bundle *slot;
	unsigned int i;

	slot = (struct plm_firmware_bundle *)plm_bundle_find(shared, fw);
	if (slot)
		return slot;
	for (i = 0; i < PLM_SHARED_SLOTS; i++) {
		if (!shared->bundle[i].key) {
			shared->bundle[i].key = fw;
			return &shared->bundle[i];
		}
	}
	return NULL;
}

static int ensure_booter(struct pci_dev *pdev, struct plm_shared_fw *shared,
			 const struct plm_booter_desc *desc, const char *fw_prefix)
{
	struct plm_loaded_booter *slot = NULL;
	const struct firmware *fw = NULL;
	struct plm_booter_hdr hdr;
	char path[PLM_FW_PATH_MAX];
	unsigned int i;
	int ret;

	if (plm_booter_find(shared, desc))
		return 0;
	for (i = 0; i < PLM_SHARED_SLOTS; i++) {
		if (!shared->booter[i].key) {
			slot = &shared->booter[i];
			break;
		}
	}
	if (!slot)
		return -ENOSPC;
	ret = build_fw_path(path, fw_prefix, desc->file);
	if (ret)
		return ret;
	ret = request_scoped(&pdev->dev, &fw, path);
	if (ret)
		return ret;
	ret = verify_pinned_blob(&pdev->dev, path, fw, desc->file_size, desc->sha256);
	if (!ret)
		ret = validate_booter(fw, &hdr, &desc->expect);
	if (ret) {
		dev_err(&pdev->dev, "geforce_sriov_plm: invalid SEC2 Booter bundle %s (error=%d)\n",
			path, ret);
		release_firmware(fw);
		return ret;
	}
	slot->key = desc;
	slot->fw = fw;
	slot->hdr = hdr;
	return 0;
}

int plm_fw_load_shared(const struct plm_device *device, struct plm_shared_fw *shared,
		       const char *fw_prefix)
{
	const struct plm_family *family;
	struct plm_firmware_bundle *assets;
	int ret;

	if (!device || !device->pdev || !device->family ||
	    !device->family->fw || !device->family->booter)
		return -ENODEV;
	family = device->family;
	if (!family->booter->program || plm_program_check(family->booter->program))
		return -EINVAL;
	assets = claim_bundle(shared, family->fw);
	if (!assets)
		return -ENOSPC;
	if (assets->prepared)
		return assets->error;
	ret = prepare_family(device->pdev, assets, family->fw, fw_prefix);
	if (ret)
		goto out;
	ret = ensure_booter(device->pdev, shared, family->booter, fw_prefix);
out:
	if (ret)
		release_bundle(assets);
	assets->key = family->fw;
	assets->error = ret;
	assets->prepared = true;
	return ret;
}

void plm_fw_release_shared(struct plm_shared_fw *shared)
{
	unsigned int i;

	for (i = 0; i < PLM_SHARED_SLOTS; i++) {
		release_bundle(&shared->bundle[i]);
		release_firmware(shared->booter[i].fw);
	}
	memset(shared, 0, sizeof(*shared));
}

MODULE_FIRMWARE(PLM_DEFAULT_FW_PREFIX "/gsp_ga10x.bin");
MODULE_FIRMWARE(PLM_DEFAULT_FW_PREFIX "/booter_load_ad102.bin");
MODULE_FIRMWARE(PLM_DEFAULT_FW_PREFIX "/gsp_boot_ad102.bin");
MODULE_FIRMWARE(PLM_DEFAULT_FW_PREFIX "/gsp_boot_desc_ad102.bin");
MODULE_FIRMWARE(PLM_DEFAULT_FW_PREFIX "/booter_load_ga102.bin");
MODULE_FIRMWARE(PLM_DEFAULT_FW_PREFIX "/gsp_boot_ga102.bin");
MODULE_FIRMWARE(PLM_DEFAULT_FW_PREFIX "/gsp_boot_desc_ga102.bin");
