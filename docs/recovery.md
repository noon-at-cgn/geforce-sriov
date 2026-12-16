# Recovery and troubleshooting

Fast path to diagnose host issues, clear locks, recover a wedged GPU, or skip `geforce-sriov` on boot.

```mermaid
flowchart TD
    S["Problem"] --> R{"SSH works &<br/>all GPUs in lspci?"}
    R -->|No| COLD["Cold power cycle<br/>(full off, then on)"]
    R -->|Yes| ST["geforce-sriov status"]
    COLD --> ST
    ST --> LOCK{"Exit 5 / activation<br/>lock set?"}
    LOCK -->|Yes| CLR["Cold power cycle, then:<br/>activate --clear-lock && activate"]
    LOCK -->|No| SYM["Match symptom in table below"]
```

## Contents

- [The one rule](#the-one-rule)
- [Skip geforce-sriov on one boot](#skip-geforce-sriov-on-one-boot)
- [Symptoms and fixes](#symptoms-and-fixes)
- [The activation lock](#the-activation-lock)
- [Where to check logs](#where-to-check-logs)

## The one rule

If a GPU disappears from `lspci`, stops answering config reads, or the host hangs: **power the machine completely off and back on (cold power cycle)**.

- **Do not** run a warm reboot loop.
- **Do not** manually echo `1` to PCI `remove` / `rescan` or rebind `nvidia` by hand while VFs exist.
- **Never** run `nvidia-uninstall` or `sriov-manage -d` while VFs are active or VMs are running.

### Reboot vs. cold power cycle

| Situation | Action needed |
|---|---|
| GPU missing from `lspci`, host hung, or Xid 79 / fallen off bus | **Cold power cycle** |
| Exit code `5` (activation lock set after interrupted run) | **Cold power cycle**, then `activate --clear-lock` |
| VF was accidentally bound to generic `vfio-pci` (Proxmox `hostpci` without `mdev=`) | Fix VM config (`vm attach`), then **cold power cycle** |
| Toggled `host_display` between `off` and `console`/`desktop` on boot GPU | **Cold power cycle** |
| Changed `vfs`, `ari`, `msix`, upgraded driver, or ran `uninstall` | Normal **reboot** |
| `activate` refused (exit `3`) because a VM or process held the GPU | No reboot: stop the VM/process and re-run `activate` |

## Skip geforce-sriov on one boot

To boot once without loading `geforce_sriov`, VFs, or `nvidia-vgpud`:

1. At GRUB, press `e` on your boot entry.
2. Append `geforce_sriov.skip` to the `linux` kernel command line.
3. Press `Ctrl+X` or `F10` to boot.

On a skipped boot, `nvidia` is not auto-loaded (run `sudo modprobe nvidia` if you want it) and `geforce-sriov check` reports `NOT READY`.

On Unraid OS, press `Tab` at the syslinux menu (or edit `/boot/syslinux/syslinux.cfg` manually) to append `geforce_sriov.skip`; see [Unraid OS rescue boot](unraid.md#rescue-boot-and-troubleshooting).

To disable individual hardware workarounds on Ampere/Ada without skipping everything, edit `/etc/geforce-sriov/config` (`ari=off` or `msix=off`) and reboot.

## Symptoms and fixes

### Host, boot, and driver

| Symptom | Fix |
|---|---|
| Monitor on boot GPU goes blank at boot | Expected with `host_display=off` (a pre-handoff notice is written to `/dev/tty0` before handover). Use SSH/Proxmox VE UI, or switch to `sudo geforce-sriov setup --host-display=console` (or `desktop`) and cold power cycle. |
| `nvidia.ko` missing or stock after kernel update | Boot self-heal rebuilds it automatically if headers exist. Otherwise install kernel headers and run `sudo geforce-sriov rebuild`, then reboot. |
| `activate` refuses: `nvidia` loaded before PCI helper | Remove `nvidia` from `/etc/modules`, `/etc/modules-load.d/`, and initramfs, rebuild initramfs, and reboot. |
| `setup` says `nvidia` is blacklisted in `/proc/cmdline` | Remove `nvidia` from any `module_blacklist=` entry in your bootloader configuration, update GRUB/systemd-boot, and reboot. |
| `activate` refuses: BAR0 unassigned or insufficient MMIO space | Enable **Above 4G Decoding** in BIOS, or add `pci=realloc` to the kernel cmdline. Lowering `vfs.<BDF>` or setting `--vf-bar1 256m` / `off` also reduces BAR space needed. |
| `status` warns `pve-nvidia-sriov@` is enabled | Disable Proxmox's unit (`systemctl disable pve-nvidia-sriov@<BDF>.service`) and reboot so `geforce-sriov` manages VF creation. |
| VFs exist, `nvidia-smi vgpu -s` shows no types | Check `journalctl -b -u nvidia-vgpud -u nvidia-vgpu-mgr`. On R620, ensure `status -v` lists `type-table-accept` and `config-accept`; otherwise run `sudo geforce-sriov rebuild` and reboot. |
| VF stuck on `vfio-pci` instead of `nvidia` | Stop VM, run `sudo geforce-sriov vm attach <VM>` (adds `mdev=` on Proxmox or `managed='no'` on libvirt), then cold power cycle. |
| Ada or Ampere falls back to 4 VFs with `ari=on` | Check whether `/lib/firmware/geforce-sriov/booter/` contains firmware blobs matching their pinned SHA-256 digests and confirm `pci=noari` is absent from `/proc/cmdline`. Run `sudo geforce-sriov setup` with `--download on` (default; pass `--proxy URL` if behind a proxy), or supply the pinned `610.43.03` MIT/GPL `open-gpu-kernel-modules` tarball via `--booter-source PATH` (or place it in `/var/lib/geforce-sriov/inputs/`), then reboot. Without those blobs, Ada and Ampere fall back cleanly to 4-VF mode. |
| Different GPU detected at configured BDF | Re-run `sudo geforce-sriov setup` to update `/var/lib/geforce-sriov/selection`. |

### VMs and guests

| Symptom | Fix |
|---|---|
| Windows guest shows **Code 43** | Re-run `install.cmd` from the guest-tools CD (re-applies `RMSetVgpuGspPluginOffloadMode=0` to the current PCI slot). If Code 43 persists after moving PCI slots, uninstall hidden NVIDIA display adapters in Device Manager and run `install.cmd` again. |
| Linux guest fails `RmInitAdapter (0x22:0x65:776)` | Guest installed NVIDIA's open kernel module. Run `sudo sh /mnt/linux/install.sh --existing=replace` (proprietary kernel module required). |
| Single VF fails to start VM (`Cannot attach gpu` / `0x22:0x65`) | Stop that VM and run `sudo geforce-sriov retype <VF_BDF>`, then start the VM again. |
| Last VM on a full-capacity or mixed-size card fails `NV_ERR_NO_MEMORY (0x51)` (`Failed to reserve channel using placementID`) | Per-runlist `CHID 0` is occupied by host RM (applies across Ampere, Ada, and Blackwell). Run `geforce-sriov check` to confirm `/etc/modprobe.d/geforce-sriov-registry.conf` sets `RmRcWatchdog=0;RMDisableScrubOnFree=1` for headless vGPU PFs (and reboot after upgrading). If `host_display!=off` or `host_cuda=on` shares that GPU, leave 1 VF unused or pick a non-power-of-2 profile. |
| Blackwell Windows 21.x guest CUDA fails or 3D/WGL triggers GPU faults | Verify the host runs `0.6.4+` (`gs_gb20x_gfxp_wfi=1` real-GFXP `PE_FIRO` tail-slicing and `vf_hws_bar0_compat=1`), run `install.cmd` (configures `HwSchMode=2` and removes any legacy tool-managed `RmDisableVgpuHwsBypass=1`), and restart Windows. Verify with `sudo geforce-sriov status --windows-vm <VMID>`. |
| Windows license drops after 20 min (`Clock windback`) | Ensure VM uses localtime (`qm set <VMID> --delete localtime` on Proxmox, `<clock offset='localtime'/>` on libvirt), match Windows time zone to host, remove any `RealTimeIsUniversal` registry tweak, and cold-restart Windows. |
| Guest stuck at 60 FPS (45 FPS on B types) | Stop VMs on that card and run `sudo geforce-sriov setup --fps-cap=off` (or `--fps-cap=<BDF>=off`). |
| Linux guest DKMS fails with `pahole.sh: Permission denied` | Run `sudo chmod +x /usr/src/nvidia-*/pahole.sh && sudo dpkg --configure -a` inside the guest (new guest tools set this automatically). |
| Linux guest driver fails to compile (`linux/of_gpio.h` missing) | Guest is on kernel 7.1+. Boot an LTS kernel (7.0 or older) inside the guest. |
| Ada VM fails `Failed to alloc guest FB memory` with host display/CUDA | Close host GPU apps (or temporarily `systemctl stop display-manager`), start the VM, then restart the desktop. |
| VM with 16 GiB+ VF BAR1 or multiple vGPUs fails PCI allocation | Set `bios: ovmf`, `machine: q35`, and `args: -fw_cfg name=opt/ovmf/X-PciMmio64Mb,string=65536` on the VM ([VF Resizable BAR](vms.md#vf-resizable-bar)). |
| QMP checkpoint save fails on paused VM | Run QMP `migrate "exec:cat > <file>"` while the VM is running (`running` to `postmigrate`); do not pause or stop the VM first. |

## The activation lock

If `activate` is interrupted mid-flight (power loss, crash, or kill), it leaves `/var/lib/geforce-sriov/prepare-attempt` behind and exits `5` on future runs so it does not touch a GPU in an unknown state.

Recovery steps:

```sh
# 1. Cold power cycle the host first, then check state:
geforce-sriov status

# 2. Clear the lock and activate:
sudo geforce-sriov activate --clear-lock
sudo geforce-sriov activate
```

## Where to check logs

```sh
# Full sanitized diagnostic dump (safe to paste in GitHub issues)
sudo geforce-sriov report

# Boot activation and PCI helper units
journalctl -b -u geforce-sriov-livepatch -u geforce-sriov-activate -u geforce-sriov-activate-finish

# NVIDIA vGPU daemons (VM start refusals appear here)
journalctl -b -u nvidia-vgpud -u nvidia-vgpu-mgr

# Kernel GPU and PCI helper messages
journalctl -k -b | grep -E 'geforce_sriov|NVRM|nvidia-modeset|nvidia-vgpu-vfio|AER'

# Automatic kernel-update rebuild logs
ls -l /var/lib/geforce-sriov/kernel-hook-logs/

# Unraid OS (non-systemd) boot and daemon logs
tail -n 120 /var/log/geforce-sriov-boot.log
grep -E 'geforce_sriov|NVRM|nvidia|vgpu' /var/log/syslog | tail -n 120
```

Expected harmless warnings at VM start: `nvidia-vgpu-vfio` messages about unsupported P2P or power-management queries are normal when a guest boots.
