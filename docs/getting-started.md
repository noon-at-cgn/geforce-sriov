# Getting started

Take a clean Linux KVM host (Proxmox VE, Debian, Ubuntu, Fedora, RHEL 9 / Rocky 9 / AlmaLinux 9, Arch, openSUSE, or Unraid OS) to your first working vGPU VM.

```mermaid
flowchart LR
    A["1. BIOS & pkgs"] --> B["2. Build & install"] --> C["3. setup"] --> D["4. Reboot & check"] --> E["5. vm attach"] --> F["6. Guest tools"]
```

## Contents

- [Prerequisites and BIOS](#prerequisites-and-bios)
- [Supported versions](#supported-versions)
- [Build and install](#build-and-install)
- [Run setup](#run-setup)
- [First boot and verification](#first-boot-and-verification)
- [Attach your first VM](#attach-your-first-vm)
- [Install guest tools and license](#install-guest-tools-and-license)

## Prerequisites and BIOS

Check these before you start:

| Requirement | What to verify |
|---|---|
| **GPU** | Ampere (RTX 30), Ada (RTX 40), or Blackwell (RTX 50) desktop, workstation, or laptop GPU ([Supported cards](devices.md)) |
| **Host OS & kernel** | x86_64 Linux KVM host, kernel 5.15+ (or RHEL 9 / Rocky Linux 9 / AlmaLinux 9 `5.14.0-*.el9`) with `CONFIG_PCI_IOV` enabled (no `CONFIG_LIVEPATCH` required) |
| **BIOS / UEFI** | Enable **VT-d** (Intel) or **AMD-Vi** (AMD), plus **Above 4G Decoding**. Disable **host** Secure Boot for full PCI arming (when Secure Boot is enabled with local MOK keys, `geforce-sriov` auto-signs host modules, but Linux Kernel Lockdown blocks PCI sysfs writes; **guest VM** Secure Boot stays enabled with original NVIDIA signatures) |
| **IOMMU active** | `ls /sys/kernel/iommu_groups` shows numbered directories |
| **No open drivers** | `lsmod \| grep -E 'nouveau\|nova'` returns empty |
| **Build tools** | `gcc`, `make`, `dkms`, `pciutils`, kernel headers, plus `genisoimage` or `xorriso` (for building the guest-tools ISO). Go 1.23+ is only required when building from source |
| **Remote access** | Working SSH access and a way to hard power-cycle the host (IPMI, smart plug, or physical button) |

### Install host packages

**Proxmox VE:**

```sh
apt install pve-nvidia-vgpu-helper make pciutils
pve-nvidia-vgpu-helper setup
reboot
```

`pve-nvidia-vgpu-helper setup` installs `dkms`, `gcc`, `libc6-dev`, and `proxmox-default-headers`, and blacklists `nouveau`, `nova`, and `nova_core`. Release tarballs include the pre-built static `linux/amd64` `geforce-sriov` binary, so Go is not required on the host; install Go 1.23+ from [go.dev/dl](https://go.dev/dl/) only when building from source.

**Debian / Ubuntu:**

```sh
sudo apt install build-essential dkms pciutils genisoimage linux-headers-$(uname -r)
```

**Fedora / RHEL 9 / Rocky 9 / AlmaLinux 9 / Arch / openSUSE:** install `gcc`, `make`, `pciutils`, `xorriso`, your kernel headers (`kernel-devel`, `linux-headers` / `linux-zen-headers` / `linux-lts-headers`, or openSUSE `kernel-default-devel` / `kernel-longterm-devel` / `kernel-vanilla-devel`), and `dkms` (optional on RHEL 9 / Rocky 9; `geforce-sriov` falls back to direct kbuild when `dkms` is absent). Add `golang` (1.23+) only when building from source.

**Unraid OS (6.12 / 7.0 / 7.1+):** Unraid runs from RAM without systemd, `make`, or local kernel headers; follow the dedicated [Unraid OS](unraid.md) guide for makeless install, Docker module builds, and USB flash persistence.

If `nouveau` or `nova` is loaded on a non-Proxmox host, blacklist them and reboot:

```sh
printf 'blacklist nouveau\noptions nouveau modeset=0\nblacklist nova\nblacklist nova_core\n' | sudo tee /etc/modprobe.d/block-nouveau.conf
sudo update-initramfs -u   # or: dracut -f / mkinitcpio -P
sudo reboot
```

> [!TIP]
> Check if your GPU drives the host monitor: `cat /sys/bus/pci/devices/<BDF>/boot_vga`. A `1` means it is the boot display GPU. By default `setup` sets `--host-display=off` (matching NVIDIA's vGPU host defaults), warns during planning, and writes a pre-handoff notice to `/dev/tty0` before the local monitor blanks. Keep SSH ready or pass `--host-display=console` or `--host-display=desktop` ([Host options](host.md)).

## Supported versions

Download **NVIDIA vGPU software for Linux KVM** from the NVIDIA Licensing Portal. Leave the `.zip` unpacked or packed in your current directory, `~`, or `~/Downloads`, or pass `--bundle PATH`.

Any minor build in the **R580** (19.x) or **R620** (21.x) branch is accepted. Always pair guest drivers from the same NVIDIA vGPU release as the host driver.

| Component | Recommended R620 (vGPU 21.1) | Recommended R580 (vGPU 19.5) | Accepted range |
|---|---|---|---|
| **vGPU host driver** | `620.70.04` | `580.159.01` | Any `620.x` or `580.x` |
| **Linux guest driver** | `620.73.04` | `580.159.03` | Any `620.x` or `580.x` |
| **Windows guest driver** | `621.40` | `582.53` | `620.x` to `622.x` / `580.x` to `582.x` |
| **Public kernel source** (only if `--host-display=console` or `desktop`) | `open-gpu-kernel-modules` `620.73.04` | `open-gpu-kernel-modules` `580.159.03` | Auto-downloaded by `setup`, or `--nvkms-source PATH` |

- `setup` extracts the host `.run`, Linux guest `.run`, and Windows guest `.exe` from your vGPU zip automatically and packs the guest drivers into a local guest-tools ISO on your host.
- Linux guest drivers `580.159.03` and `620.73.04` build on guest kernels up to 7.0. On rolling distros with kernel 7.1+, boot the guest with an LTS kernel (7.0 or older).

## Build and install

Download `geforce-sriov-<version>.tar.gz` and `SHA256SUMS` from [Releases](https://github.com/noon-at-cgn/geforce-sriov/releases/latest), verify the archive with `sha256sum -c SHA256SUMS` (or `gh attestation verify geforce-sriov-<version>.tar.gz -R noon-at-cgn/geforce-sriov`), then install:

```sh
sha256sum -c SHA256SUMS
tar xzf geforce-sriov-<version>.tar.gz
cd geforce-sriov-<version>
sudo make install
```

Release tarballs include the pre-built static `linux/amd64` `geforce-sriov` binary (built by GitHub Actions with SLSA build provenance), so `sudo make install` does not require Go on the host; it compiles only the minimal C identity hook (`hook/libgeforce_sriov.so`) with host `gcc` and installs everything under `/usr/local/` along with the DKMS PCI helper source, guest-tools files, and the `gsriov` short alias (plus `gs` when no existing `gs` binary such as Ghostscript is present). To rebuild the Go binary from source (or from a git clone with Go 1.23+), run `make clean && make && sudo make install`.

> [!NOTE]
> **RHEL 9 / Rocky Linux 9 / AlmaLinux 9 `sudo` PATH:** Default EL9 `/etc/sudoers` sets `secure_path` without `/usr/local/bin`. After `sudo make install`, invoke the tool as `sudo /usr/local/bin/geforce-sriov ...`, or install under `/usr` with `sudo make PREFIX=/usr install`.

Upgrading from 0.5.x? Uninstall 0.5.x first, reboot, then install 0.6.x. See [Upgrades and uninstall](upgrade-uninstall.md).

## Run setup

```sh
# Optional: inspect detected GPUs and PCI addresses first
geforce-sriov devices

sudo geforce-sriov setup
```

The wizard inspects your GPUs, checks prerequisites, and prints a full plan before touching the host:

1. **Review the plan** (detected GPUs, VF counts, default vGPU types, scheduler, host options). Press Enter to apply, `2` to customize, or `3` to abort.
2. **Locate the vGPU bundle** if it was not auto-detected (relative paths work, or pass `--bundle ./file.zip`).
3. **Accept NVIDIA's driver license** (`yes`, or `--accept-nvidia-license` for unattended runs).
4. **Wait for the build.** `setup` installs and patches the NVIDIA host driver in CPU-RM mode (`NVreg_EnableGpuFirmware=0`), registers the `geforce_sriov` DKMS PCI helper module, populates and verifies Ada/Ampere booter firmware in `/lib/firmware/geforce-sriov/booter/` (extracted locally from `--booter-source`, `--nvkms-source`, or the pinned `610.43.03` MIT/GPL `open-gpu-kernel-modules` source downloaded when `--download on` is active, verified against pinned SHA-256 digests, and never bundled in the repository; Ada and Ampere fall back cleanly to 4-VF mode if absent or offline), installs systemd boot units and kernel-upgrade hooks, and builds the combined guest-tools ISO.

Want a dry run or non-interactive run?

```sh
# Preview without changing anything
sudo geforce-sriov setup --dry-run

# Non-interactive example
sudo geforce-sriov setup --yes --accept-nvidia-license \
  --bundle ~/Downloads/NVIDIA-GRID-Linux-KVM-620.70.04-620.73.04-621.40.zip
```

At the end of every run, `setup` prints the exact `--yes` command that reproduces your setup.

### Default VF count and vGPU type

- Each card defaults to **4 VFs**, or fewer if its VRAM holds fewer instances of its default Q-series vGPU type.
- With ARI enabled (default `--ari on`), Ada supports **1 to 32 VFs**, Ampere supports **1 to 16 native VFs** (up to 32 with `geforce_sriov.ko`), and Blackwell supports **1 to 32 VFs**, all bounded by VRAM, bus functions, and PCIe BAR space. If ARI booter firmware is unavailable or `--ari off` is set, Ampere and Ada fall back cleanly to 1 to 4 VFs.
- Workstation and datacenter features default on (`--ari on`, `--vf-bar1 auto`, `--live-migration on`, `--dc-unlocks on`, `--tensor-fp32 on` on Ampere and Ada, `--mig on` on R620+ Blackwell, `--p2p on` on multi-GPU R580+/R620+ hosts, and `--fps-cap off` uncapped under `best-effort`); host display and host CUDA default off (`--host-display=off`, `--host-cuda=off`, with `--host-display=desktop` auto-enabling `--host-cuda=on` unless `--host-cuda=off` or mixed `vf_types` is set).
- On a brand-new host where NVIDIA is not loaded yet, the first boot creates 4 VFs and generates the VRAM-scaled type table; the next boot adjusts to the exact count that fits.

## First boot and verification

Reboot when `setup` finishes (if you toggled `--host-display` on the boot display GPU, do a full power-off and power-on instead).

After boot, verify the host:

```sh
geforce-sriov status
geforce-sriov check
```

- `geforce-sriov status` gives a compact overview of the driver, CPU-RM state, GPUs, VFs, and any warnings. Add `-v` / `--verbose` for full patch rows, per-card mechanism states, and host checks.
- `geforce-sriov check` exits `0` when every selected VF is ready (type `0` is normal when no VM is using that VF).

> [!TIP]
> Need to skip geforce-sriov for one boot? Press `e` in GRUB and append `geforce_sriov.skip` to the `linux` line. Both boot units and `nvidia-vgpud` are skipped.

## Attach your first VM

Create a VM with **q35** machine type and **OVMF (UEFI)** firmware (required for Windows). Stop the VM, then attach a VF:

```sh
# List available VMs and free VFs on this host
geforce-sriov vm list

# Proxmox VE (VMID or name) or libvirt (domain name)
sudo geforce-sriov vm attach <VM>

# Plain QEMU (prints ready-to-use CLI flags and sysfs type command)
geforce-sriov vm attach --print
```

`vm attach` picks a free VF, configures the hypervisor (Proxmox `hostpciN` with `mdev=` and `pcie=1`, or libvirt `<hostdev managed='no'>`), saves a backup of the VM config, and inserts the guest-tools ISO into a CD drive.

Run `geforce-sriov check` and start the VM (`qm start <VMID>` or `virsh start <name>`). See [VMs and guests](vms.md) for multi-vGPU, custom types, and hypervisor options.

## Install guest tools and license

Run the guest tools once inside the VM from the attached CD drive (`GSRIOV_TOOLS`):

| Guest OS | Command inside the VM |
|---|---|
| **Linux** | `sudo mount -o ro /dev/sr0 /mnt && sudo sh /mnt/linux/install.sh` |
| **Windows** | Double-click `install.cmd` on the CD drive (prompts for Admin) |

What the guest tools do (asking before each step, or unattended with `--yes` / `/yes`):

1. **Install NVIDIA's vGPU guest driver** from the disc (proprietary kernel module on Linux; stock installer on Windows).
2. **Write required guest settings:** `RMSetVgpuGspPluginOffloadMode=0` on Ada and Blackwell guests, `Rm4598628=0xbf5ae9c6` on Blackwell (or mixed/pre-attach) Linux guests, and `options nvidia-drm modeset=1` on all Linux guests (Ampere-only guests skip unnecessary offload overrides and binary patches while still enabling `nvidia-drm modeset=1`; Ada-only Linux guests omit `Rm4598628`; Windows never uses `Rm4598628`).
3. **Patch user-space guest files:** patches `nvidia-gridd`, `libcuda`, `libnvidia-opencl`, and `nvidia_drv.so` on Ada/Blackwell Linux guests, and `nvxdapix.dll` on R580 Ada/Blackwell Windows guests (R620 Windows and Ampere-only guests need zero binary file edits).
4. **Windows R620 Blackwell HAGS and DLSS Frame Generation:** on R620+ hosts, `nvidia.ko` provides real hardware pixel-level `GFXP` preemption via `PE_FIRO` tail-slicing (`nvidia.gs_gb20x_gfxp_wfi=1`, with automatic `WFI` fallback if unpadded or non-`NV_OK`) and `nvidia-vgpu-vfio.ko` provides a host VF BAR0 HWS compatibility responder (`vf_hws_bar0_compat=1`) so unmodified Windows 11 24H2+ `621.x` Blackwell guests work without guest registry overrides; `install.cmd` configures `HwSchMode=2` on 21.x Blackwell guests (both standard and MIG-backed profiles) and restores any legacy tool-managed `RmDisableVgpuHwsBypass=1` value on upgrade or uninstall, enabling DLSS Frame Generation and Multi Frame Generation while keeping 3D/WGL, UE5/DX12, and CUDA working on CPU-RM hosts.
5. **Windows stability guards:** offers to turn off Fast Startup and block Windows Update from overwriting the vGPU driver.

Restart the VM when prompted, then verify:
- **Linux:** `nvidia-smi` lists the vGPU profile (`GSP Firmware Version: N/A` on CPU-RM hosts, verified on R580 and R620).
- **Windows:** Device Manager shows the NVIDIA adapter with status OK (no Code 43). On Proxmox VE or libvirt with the QEMU guest agent installed, check Windows HAGS status from the host with `sudo geforce-sriov status --windows-vm <ID|NAME>`.

### Licensing your guest

Configure your own NVIDIA vGPU license following NVIDIA's [Configuring a Licensed Client](https://docs.nvidia.com/vgpu/latest/grid-licensing-user-guide/configuring-nls-licensed-client.html) guide. Without a license, NVIDIA restricts CUDA, caps OpenGL at 15 FPS, and throttles Linux NVENC/NVDEC.
