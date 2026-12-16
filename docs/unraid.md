# Unraid OS

Run `geforce-sriov` natively on Unraid OS 6.12, 7.0, and 7.1 (`6.12.x-Unraid`) with RAM-rootfs flash persistence, Slackware RC scripts, emhttp libvirt hook integration, and headerless Docker module builds. Newer Unraid 7.3 and 7.4 releases ship Linux `6.18.x-Unraid`, where host module compatibility depends on NVIDIA vGPU driver support for the 6.18 kernel series.

## Contents

- [How Unraid support works](#how-unraid-support-works)
- [Prerequisites](#prerequisites)
- [Install and build modules](#install-and-build-modules)
- [Configure and activate](#configure-and-activate)
- [Attach Unraid VMs](#attach-unraid-vms)
- [Upgrading geforce-sriov on Unraid](#upgrading-geforce-sriov-on-unraid)
- [Unraid OS kernel upgrades](#unraid-os-kernel-upgrades)
- [Rescue boot and troubleshooting](#rescue-boot-and-troubleshooting)
- [Uninstall](#uninstall)

## How Unraid support works

Unraid boots from a FAT32 USB flash drive into a RAM root filesystem without systemd, `make`, `gcc`, `dkms`, or full local kernel headers. `geforce-sriov` handles these differences automatically whenever `/etc/unraid-version` is present or the kernel release ends with `-Unraid`:

- **No systemd required:** `activate`, `setup`, `status`, `report`, and `uninstall` never call `systemctl` or `journalctl`. `nvidia-vgpud` runs directly with its launch environment in `/var/lib/geforce-sriov/vgpud-launch.env` (scoping `LD_PRELOAD` exclusively to `nvidia-vgpud` whenever PCI identity rewriting or scaled `vgpuConfig.xml` subsystem overrides are active, never to `nvidia-vgpu-mgr`), and `nvidia-vgpu-mgr` runs detached with `/run/geforce-sriov/nvidia-vgpu-mgr.pid`.
- **FAT32-safe USB flash persistence:** `geforce-sriov unraid sync` packs RAM-resident kernel modules, `libgeforce_sriov.so`, derived booter firmware, NVIDIA host userspace binaries/libraries, and `/var/lib/geforce-sriov/` metadata into `/boot/config/plugins/geforce-sriov/bundle-<kernel>.tar.gz` alongside `.sha256` and `.manifest` files (and persists `/usr/local/share/geforce-sriov/` as `share.tar.gz`, plus the prebuilt guest-tools ISO), preserving symlinks and POSIX modes (including setuid bits) while excluding giant `.run`/`.zip` installers, stock module backups, combined guest ISOs, scratch build trees, and transient locks. Flash files are written atomically only when their SHA-256 digest changes.
- **Boot-time restore before `emhttp`:** A managed `# BEGIN geforce-sriov` / `# END geforce-sriov` block in `/boot/config/go` (inserted immediately before `/usr/local/sbin/emhttp`) copies the static binary from FAT32 `/boot` into `/usr/local/bin/geforce-sriov`, sets `0755`, and runs `geforce-sriov unraid boot`, restoring source assets, the prebuilt guest-tools ISO, config, bundle, modprobe files, `/etc/rc.d/rc.geforce-sriov`, and the emhttp `disks_mounted` and `started` event hooks before activating VFs.
- **Modprobe mirror:** `SyncModprobe` mirrors `geforce-sriov.conf` and `geforce-sriov-{nvidia,registry,autoload}.conf` into `/boot/config/modprobe.d/` and scans `/boot/config/modprobe.d/` for conflicting `NVreg_EnableGpuFirmware=1` or `ForceP2P=` lines.
- **Emhttp array-start hooks:** `/usr/local/emhttp/plugins/geforce-sriov/event/disks_mounted` (primary hook, running before `rc.libvirt` autostart VMs) and `/usr/local/emhttp/plugins/geforce-sriov/event/started` (idempotent fallback) install the managed libvirt QEMU `prepare` hook and stage the prebuilt guest-tools ISO into `MEDIADIR` (when none exists yet) after `libvirt.img` mounts `/etc/libvirt`, never overwriting custom user hooks or an existing combined ISO.

## Prerequisites

- Unraid OS 6.12, 7.0, or 7.1 (`6.12.x-Unraid`) on x86_64 with VT-d / AMD-Vi and Above 4G Decoding enabled in BIOS. For Unraid 7.3+ / 7.4 (`6.18.x-Unraid`), verify that your chosen NVIDIA vGPU host driver release supports Linux 6.18 before upgrading.
- Remove any conflicting NVIDIA driver plugin (such as the Unraid Nvidia-Driver plugin) and ensure `nouveau` is not loaded (`lsmod | grep nouveau` returns empty).
- Start an Unraid array or cache pool and enable Docker in the Unraid WebGUI if building kernel modules on the Unraid host (`dockerd` does not run until an array or pool is started). If Docker is unavailable on the Unraid host, build the bundle on another Linux host and import it with `geforce-sriov unraid import` (see below), or supply pre-prepared kernel headers with `--kdir PATH`.
- Download your **NVIDIA vGPU software for Linux KVM** `.zip` bundle (R580 or R620, roughly 2.3 GiB) onto an Unraid share (`/mnt/user/...`) or cache pool. Do not download the `.zip` into `/tmp` on hosts with 8 GiB or less of RAM: Unraid sizes its RAM root filesystem to roughly 50% of system RAM, leaving too little space for the archive, build scratch files, and extracted modules.

## Install and build modules

Unpack the release tarball (which includes the static `linux/amd64` binary and prebuilt guest-tools ISO) and run the makeless Unraid installer:

```sh
tar xzf geforce-sriov-<version>.tar.gz
cd geforce-sriov-<version>
./build/geforce-sriov unraid install --src .
```

`unraid install` installs `/usr/local/bin/geforce-sriov` (with `gsriov` and `gs` symlinks), copies source assets and the prebuilt `geforce-sriov-guest-tools-<version>.iso` into `/usr/local/share/geforce-sriov/`, and persists the static binary, `share.tar.gz`, and the prebuilt guest-tools ISO to `/boot/config/plugins/geforce-sriov/`.

Next, build patched NVIDIA modules (`nvidia.ko`, `nvidia-vgpu-vfio.ko`), `geforce_sriov.ko` (plus `geforce_sriov_plm.ko`), and `libgeforce_sriov.so` for your running Unraid kernel:

```sh
# Default: ephemeral Docker build container using the host kernel .config, System.map, and modules.symbols
geforce-sriov unraid build \
  --bundle /mnt/user/isos/NVIDIA-GRID-Linux-KVM-620.70.04-620.73.04-621.40.zip

# Alternative: direct build against external or mounted kernel headers
geforce-sriov unraid build \
  --bundle /mnt/user/isos/NVIDIA-GRID-Linux-KVM-620.70.04-620.73.04-621.40.zip \
  --kdir /path/to/linux-headers
```

`unraid build` automatically locates the running kernel configuration (checking `/proc/config.gz`, `/usr/src/linux-<kernel>/.config`, and `/lib/modules/<kernel>/build/.config`), mounts `System.map` and `modules.symbols` into the build container to synthesize `Module.symvers` cleanly after `make modules_prepare`, validates the built modules via `ABICheck`, packs `bundle-<kernel>.tar.gz` and `bundle-<kernel>.sha256`, imports them into RAM, runs `depmod` and `ldconfig`, and syncs to USB flash. Pass `--host-cuda on|off` (or set `host_cuda=on` in `/etc/geforce-sriov/config`) to include or exclude `nvidia-uvm.ko` and host CUDA libraries in the built bundle.

### Offline cross-build and import

If Docker is disabled on Unraid (for example before starting an array or on a host without a cache pool), build the bundle on another x86_64 Linux machine that has Docker, then import it on Unraid:

1. Copy the kernel metadata files from Unraid to the build machine (replace `<kernel>` with `uname -r`, for example `6.12.24-Unraid`):
   ```sh
   scp root@unraid:/usr/src/linux-<kernel>/.config ./kernel.config
   scp root@unraid:/usr/src/linux-<kernel>/System.map ./System.map
   scp root@unraid:/lib/modules/<kernel>/modules.symbols ./modules.symbols
   ```
2. On the build machine, unpack the `geforce-sriov` release tarball and run the container build entrypoint:
   ```sh
   mkdir -p ./out
   docker run --rm \
     -v "$PWD/NVIDIA-GRID-Linux-KVM-*.zip:/in/bundle.zip:ro" \
     -v "$PWD/geforce-sriov-<version>/build/geforce-sriov:/in/geforce-sriov:ro" \
     -v "$PWD/geforce-sriov-<version>:/in/src:ro" \
     -v "$PWD/kernel.config:/in/kernel.config:ro" \
     -v "$PWD/System.map:/in/System.map:ro" \
     -v "$PWD/modules.symbols:/in/modules.symbols:ro" \
     -v "$PWD/out:/out:rw" \
     debian:bookworm-slim \
     /in/geforce-sriov unraid _container-build \
       --kernel <kernel> \
       --bundle /in/bundle.zip \
       --src /in/src \
       --config-file /in/kernel.config \
       --system-map /in/System.map \
       --modules-symbols /in/modules.symbols \
       --out /out
   ```
3. Copy `out/bundle-<kernel>.tar.gz` and `out/bundle-<kernel>.sha256` onto an Unraid share (such as `/mnt/user/isos/`) and import them on Unraid:
   ```sh
   geforce-sriov unraid import /mnt/user/isos/bundle-<kernel>.tar.gz
   ```

## Configure and activate

Run `setup` to select GPUs, configure VF counts and options, write `/etc/rc.d/rc.geforce-sriov`, and sync USB flash persistence:

```sh
geforce-sriov setup
```

`setup` detects the prebuilt modules on the headerless Unraid host, skips DKMS and systemd hooks, writes `/etc/geforce-sriov/config` and `/var/lib/geforce-sriov/vgpud-launch.env`, mirrors `/boot/config/modprobe.d/`, updates `/boot/config/go`, and runs `geforce-sriov unraid sync`.

Verify host and flash status after rebooting:

```sh
geforce-sriov status
geforce-sriov unraid status
geforce-sriov check
```

Use `/etc/rc.d/rc.geforce-sriov {start|stop|restart|status}` to manage activation and `nvidia-vgpu-mgr` manually.

## Attach Unraid VMs

Unraid manages VMs with libvirt. `geforce-sriov vm` auto-detects `virsh` and places the guest-tools ISO into `MEDIADIR` from `/boot/config/domain.cfg` (default `/mnt/user/isos/geforce-sriov-guest-tools.iso`). Because stock Unraid does not ship `xorriso` or `genisoimage`, `unraid install` and `unraid boot` automatically persist and restore the prebuilt `geforce-sriov-guest-tools-<version>.iso` so `vm iso` and `vm attach` work out of the box.

```sh
# List VMs and free VFs
geforce-sriov vm list

# Attach a free VF and guest-tools ISO to a stopped Unraid VM
geforce-sriov vm attach "<VM Name>"

# Validate VM configuration
geforce-sriov vm check "<VM Name>"
```

When the Unraid array starts and `libvirt.img` mounts `/etc/libvirt`, the emhttp `disks_mounted` and `started` hooks install the managed libvirt QEMU `prepare` hook automatically (preserving any custom `/etc/libvirt/hooks/qemu` script). See [VMs and guests](vms.md#libvirt) for libvirt XML details, Windows localtime, and OVMF 64-bit MMIO notes.

## Upgrading geforce-sriov on Unraid

To upgrade `geforce-sriov` within `0.6.x` on Unraid:

1. Stop all VMs using vGPU VFs.
2. Unpack the new release tarball and update the installed binary on RAM and USB flash:
   ```sh
   tar xzf geforce-sriov-<version>.tar.gz && cd geforce-sriov-<version>
   ./build/geforce-sriov unraid install --src .
   ```
3. Rebuild and sync the kernel bundle (this refreshes the patched `nvidia.ko` and `/boot/config/modprobe.d/geforce-sriov-registry.conf`):
   ```sh
   geforce-sriov unraid build --bundle /mnt/user/isos/NVIDIA-GRID-Linux-KVM-*.zip
   ```
4. Reboot Unraid so the updated kernel modules and modprobe settings take effect.

## Unraid OS kernel upgrades

Bundles on USB flash are keyed strictly by kernel release (`bundle-<kernel>.tar.gz`). When you upgrade Unraid OS to a newer kernel:

1. On the first boot into the new kernel, `geforce-sriov unraid boot` detects that no bundle exists for the new kernel release, logs a clear warning to `/var/log/geforce-sriov-boot.log`, and exits `0` immediately so the Unraid WebGUI and array start normally.
2. Rebuild and sync the bundle for the new kernel:
   ```sh
   geforce-sriov unraid build --bundle /mnt/user/isos/NVIDIA-GRID-Linux-KVM-*.zip
   /etc/rc.d/rc.geforce-sriov start
   ```

## Rescue boot and troubleshooting

- **Skip activation for one boot:** At the Unraid syslinux boot menu, press `Tab` on **Unraid OS** and append `geforce_sriov.skip` to the `append` line (or edit `/boot/syslinux/syslinux.cfg` manually; `geforce-sriov` never modifies `syslinux.cfg`). `unraid boot` honors `geforce_sriov.skip` and exits `0` without loading modules or activating VFs.
- **Boot and daemon logs:** Inspect `/var/log/geforce-sriov-boot.log` and `/var/log/syslog`. `geforce-sriov report` automatically includes bounded tails of both files alongside `os: Unraid OS <version>` without calling `journalctl`.
- **Flash out of sync:** If `geforce-sriov status` warns that USB flash persistence is out of sync after a manual change, run `geforce-sriov unraid sync`.
- **General recovery:** See [Recovery and troubleshooting](recovery.md) for cold power cycle rules and VF troubleshooting.

## Uninstall

```sh
geforce-sriov uninstall
```

On Unraid, `uninstall` removes the managed `# BEGIN geforce-sriov` block from `/boot/config/go` (leaving all user lines intact), deletes `/boot/config/modprobe.d/geforce-sriov.conf`, `/boot/config/modprobe.d/geforce-sriov-*.conf`, `/boot/config/plugins/geforce-sriov/`, `/etc/rc.d/rc.geforce-sriov`, `/usr/local/emhttp/plugins/geforce-sriov/`, and any restored prebuilt guest-tools ISO under `/usr/local/share/geforce-sriov/`, restores stock files, and makes zero `systemctl` calls. Reboot Unraid to finish returning to a clean state.
