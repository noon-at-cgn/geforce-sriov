# Upgrades, kernel updates, and uninstall

How to handle host kernel updates, upgrade NVIDIA drivers (including R580 to R620), upgrade `geforce-sriov` in place, and uninstall.

## Contents

- [Host kernel updates](#host-kernel-updates)
- [Upgrading NVIDIA drivers](#upgrading-nvidia-drivers)
- [Upgrading geforce-sriov](#upgrading-geforce-sriov)
- [Uninstalling geforce-sriov](#uninstalling-geforce-sriov)

## Host kernel updates

`geforce-sriov` protects you from broken kernel updates in two layers:

```mermaid
flowchart LR
    U["apt / dnf / pacman / zypper<br/>kernel upgrade"] --> H["Distro kernel hook<br/>rebuilds nvidia.ko"]
    H -->|"OK"| B["Reboot into new kernel"]
    H -->|"Headers arrived late or<br/>DKMS overwrote module"| G["Boot self-heal guard<br/>(activate --before-daemons)"]
    G -->|"Rebuilds before modprobe nvidia"| B
```

### Layer 1: Distro upgrade hooks

`setup` automatically installs the hook for your distribution:

| Distribution | Installed hook(s) |
|---|---|
| Debian / Ubuntu / Proxmox VE | `/etc/kernel/postinst.d/geforce-sriov`, `/etc/kernel/header_postinst.d/geforce-sriov`, `/etc/apt/apt.conf.d/99geforce-sriov` |
| Fedora / RHEL (`kernel-install`) | `/etc/kernel/install.d/45-geforce-sriov.install` |
| Arch Linux (`pacman`) | `/etc/pacman.d/hooks/80-geforce-sriov.hook` |
| openSUSE (`zypper`) | `/usr/lib/zypp/plugins/commit/geforce-sriov` |

The hooks call `/usr/local/bin/geforce-sriov-kernel-hook` and log to `/var/lib/geforce-sriov/kernel-hook-logs/<kernel>.log`. They always exit `0` so package managers never break.

### Layer 2: Boot-time self-heal guard

At every boot, `geforce-sriov activate --before-daemons` (and `livepatch --load-driver`) checks whether `nvidia.ko` for the running kernel is missing or differs from the recorded SHA-256 (for example, if `dkms autoinstall` overwrote it with stock). When kernel headers and `/usr/src/nvidia-<ver>` are present, it automatically rebuilds the patched module before `modprobe nvidia` runs (extending the systemd timeout to 300 seconds). If headers are missing, it logs the exact header package to install without blocking boot.

### Manual rebuild

To rebuild for a specific kernel or every installed kernel with headers manually:

```sh
sudo geforce-sriov rebuild --kernel <kernel-release>
# Rebuild/verify every installed kernel that has headers (skips up-to-date kernels unless --force):
sudo geforce-sriov rebuild --all
# Or for the running kernel:
sudo geforce-sriov rebuild
```

## Upgrading NVIDIA drivers

To move from R580 (19.x) to R620 (21.x), or to a newer minor release:

1. Stop all VMs using vGPU VFs.
2. Run `setup` pointing at the new NVIDIA vGPU `.zip`:
   ```sh
   sudo geforce-sriov setup --bundle ~/Downloads/NVIDIA-GRID-Linux-KVM-620.70.04-620.73.04-621.40.zip
   ```
3. `setup` installs the new host driver, applies the matching patches (adding `config-accept` on R620 and updating the patched `libnvidia-vgpu.so` plugin copy), fetches the matching `open-gpu-kernel-modules` tag if host display is enabled, and rebuilds the combined guest-tools ISO.
4. Reboot the host and verify with `geforce-sriov status` and `geforce-sriov check`.
5. Start each VM and re-run the updated guest tools (`install.cmd` or `sudo sh /mnt/linux/install.sh`) to install the matching guest driver.

## Upgrading geforce-sriov

- **Within 0.6.x (in-place upgrade):** unpack the release tarball, install, and re-run `setup` (release tarballs include the pre-built static binary and require no Go; run `make && sudo make install` only when building from source or a git clone):
  ```sh
  tar xzf geforce-sriov-<version>.tar.gz && cd geforce-sriov-<version>
  sudo make install
  sudo geforce-sriov setup
  ```
- **Within 0.6.x on Unraid:** unpack the release tarball, update the binary with `./build/geforce-sriov unraid install --src .`, rebuild the bundle with `geforce-sriov unraid build --bundle <path-to-zip>`, and reboot Unraid. See [Upgrading geforce-sriov on Unraid](unraid.md#upgrading-geforce-sriov-on-unraid).
- **From 0.5.x to 0.6.x:** `0.6.x` replaces the 0.5.x C binaries and shell scripts (`geforce-sriov-driver`, `geforce-sriov-patch`) with a single Go binary. Uninstall 0.5.x first:
  ```sh
  # Stop all vGPU VMs, then:
  sudo geforce-sriov uninstall
  sudo reboot
  # Then install and run 0.6.x setup
  ```

## Uninstalling geforce-sriov

1. Stop all VMs using vGPU VFs.
2. Optionally detach VFs from VMs (`sudo geforce-sriov vm detach <VM> --all`).
3. Run uninstall and reboot:
   ```sh
   sudo geforce-sriov uninstall
   sudo reboot
   ```

To unload `geforce_sriov.ko` and `geforce_sriov_plm.ko` cleanly with `modprobe -r` when zero VFs are active (refuses if any VM holds a VF; if VFs are active on any selected GPU, warns and skips live `geforce_sriov` unload so a reboot finishes unloading safely without lowering `sriov_numvfs` while `nvidia` is bound):

```sh
sudo geforce-sriov uninstall --unload
```

`uninstall --unload` unloads only the `geforce_sriov` and `geforce_sriov_plm` helper modules and leaves `nvidia.ko` and `display-manager.service` running. Reboot afterward to finish returning to the stock `nvidia` driver.

### What uninstall removes and keeps

| Item | Action on `uninstall` |
|---|---|
| `geforce-sriov` CLI, `gsriov`/`gs` aliases (only symlinks pointing to `geforce-sriov`), `libgeforce_sriov.so`, `/usr/local/share/geforce-sriov/`, systemd units, drop-ins, kernel hooks, DKMS and direct-kbuild `geforce-sriov` / `geforce-sriov-plm` modules | Removed (`make uninstall` removes the installed binary, hook library, and share tree after running `geforce-sriov uninstall`) |
| Patched `nvidia.ko` and `.geforce-sriov` plugin copy | Replaced with versioned stock backups from `/var/lib/geforce-sriov/stock/<kernel>/<driverVersion>/` |
| `geforce-sriov`-installed host-only modules (`nvidia-uvm`, `nvidia-modeset`, `nvidia-drm`, `nvidia-peermem`) | Removed if unchanged since install (pre-existing stock modules are never deleted) |
| Modprobe rules (`/etc/modprobe.d/geforce-sriov.conf` and `/etc/modprobe.d/geforce-sriov-*.conf`), early-KMS initramfs edits (`mkinitcpio`, `initramfs-tools`, `/etc/booster.yaml`, `/etc/modules*`), AppArmor local blocks, and persistent SELinux `semanage fcontext` rules | Removed and backups restored, then initramfs is refreshed |
| Host desktop / CUDA libraries, `sandboxutils-filelist.json`, and diverted files | Removed; stock `sandboxutils-filelist.json` and diverted distro files restored (desktop and laptop hosts print post-uninstall recovery reminders) |
| Guest-tools ISO | Ejected from VMs and deleted (including the Proxmox ISO path recorded in `/var/lib/geforce-sriov/guest-tools.rec`) |
| `/etc/geforce-sriov/config` | Preserved (remove with `sudo rm -r /var/lib/geforce-sriov /etc/geforce-sriov` if no longer needed) |
| `/var/lib/geforce-sriov/{inputs,vm-backups,nvidia}` | Kept so a later reinstall is faster; delete with `rm -rf` if no longer needed |
| NVIDIA stock vGPU host driver | Kept. Because `uninstall --unload` unloads only `geforce_sriov` and `geforce_sriov_plm` (not `nvidia.ko`), run `sudo nvidia-uninstall` **only after** rebooting into the stock driver (or manually unloading `nvidia`) when zero VFs exist. |

Host `uninstall` does not touch guest VMs. Inside guests, run `uninstall.cmd` (Windows) or `sudo sh /mnt/linux/uninstall.sh` (Linux) from the guest-tools ISO.
