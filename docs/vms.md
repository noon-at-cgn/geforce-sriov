# VMs and guests

Attach vGPU VFs to Proxmox VE, libvirt, or plain QEMU virtual machines, configure Linux and Windows guests, and manage the guest-tools ISO.

```mermaid
flowchart LR
    A["Stop VM"] --> B["geforce-sriov vm attach VM"] --> C["geforce-sriov check"] --> D["Start VM"] --> E["Run guest tools from CD"] --> F["Reboot VM & license"]
```

## Contents

- [VM command reference](#vm-command-reference)
- [Proxmox VE, libvirt, and QEMU](#proxmox-ve-libvirt-and-qemu)
- [Multi-vGPU and choosing types](#multi-vgpu-and-choosing-types)
- [VF Resizable BAR](#vf-resizable-bar)
- [Live migration and checkpointing](#live-migration-and-checkpointing)
- [Linux guests](#linux-guests)
- [Windows guests](#windows-guests)
- [Hardware-accelerated GPU scheduling](#hardware-accelerated-gpu-scheduling)
- [Guest tools ISO](#guest-tools-iso)

## VM command reference

`geforce-sriov vm` auto-detects Proxmox VE, libvirt, or plain QEMU (override with `--hypervisor proxmox|libvirt|qemu`). Every edit saves a backup under `/var/lib/geforce-sriov/vm-backups/` and prints the restore command.

| Command | Purpose |
|---|---|
| `geforce-sriov vm list [--all]` | List VMs using vGPU VFs, free VFs per GPU, and other VMs on this host (first 20 unless `--all`) |
| `geforce-sriov vm types [--gpu ADDR]` | Show available vGPU types, VRAM sizes, and max count per GPU (falls back to `vgpuConfig.xml` before reboot) |
| `geforce-sriov vm check <VM>` | Validate machine type (`q35`), firmware (`OVMF`), `mdev=`/`managed='no'`, and VF state |
| `sudo geforce-sriov vm attach <VM> [opts]` | Attach a free VF and mount the guest-tools ISO (VM must be stopped) |
| `geforce-sriov vm attach --print [opts]` | Print copy-pasteable Proxmox, libvirt, or QEMU config without changing any VM |
| `sudo geforce-sriov vm detach <VM> [opts]` | Detach one VF (`--vf ADDR`), one GPU (`--gpu ADDR`), or all VFs (`--all`) |
| `sudo geforce-sriov vm iso <VM> [opts]` | Mount (default), eject (`--eject`), or rebuild (`--build`) the guest-tools ISO |
| `sudo geforce-sriov retype <VF_ADDR>` | Reset and re-apply a single idle VF's type, power state, and `vgpu_params` (FRL cap and VF BAR1 override) |
| `sudo geforce-sriov vm prepare-libvirt <DOMAIN>` | Hook helper called by libvirt before QEMU start to apply persisted `<geforce-sriov:vgpu>` types and `vgpu_params` |

### Key options

- `vm attach`: `--vf ADDR`, `--gpu ADDR`, `--type ID`, `--localtime` (Windows clock on Proxmox VE or libvirt), `--iso PATH`, `--no-guest-tools`, `--print`.
- `vm detach`: `--vf ADDR`, `--all`, `--gpu ADDR`, `--eject-iso`.
- `vm iso`: `--eject`, `--iso PATH`, `--storage NAME`, `--build`, `--linux-driver FILE`, `--windows-driver FILE`, `--print`.

## Proxmox VE, libvirt, and QEMU

Leave VFs bound to the **`nvidia`** host driver (`nvidia-vgpu-vfio` hands them to QEMU). Never bind a VF to generic `vfio-pci`.

### Proxmox VE

`vm attach` writes a `hostpci` line with `mdev=` and `pcie=1` (this is still SR-IOV; Proxmox uses the `mdev=` syntax to select the VF's vGPU type at VM start):

```text
hostpci0: 0000:01:00.4,mdev=nvidia-1521,pcie=1
```

- **Web UI equivalent:** VM -> Hardware -> Add -> PCI Device -> Raw Device -> select VF -> pick MDev Type `nvidia-<type>` -> Advanced -> check **PCI-Express**.
- **Never** add a Proxmox `hostpci` VF without `mdev=`. Doing so binds the VF to `vfio-pci` and can require a cold power cycle to recover.
- **Windows clock:** Keep Proxmox's default localtime setting for Windows VMs and match the guest time zone to the host's to avoid NVIDIA clock-windback license errors.
- **Proxmox's built-in `pve-nvidia-sriov@` unit:** Leave it disabled so `geforce-sriov` controls VF creation order (`status` warns if it is enabled).
- **Persisting `vgpu_params` on Proxmox VE:** Proxmox clears a VF's vGPU type when a VM stops. Per-PF `vgpu_params` (`override_bar1_size=1`, `frame_rate_limiter=0`, `linux_interrupt_optimization=1`, and `enable_p2p_on_fractional_profile=1` when multi-GPU P2P is active on non-MIG profiles) are applied automatically at VF creation by `nvidia-vgpu-vfio.ko` through its `default_vgpu_params` module parameter (written to `/etc/modprobe.d/geforce-sriov-nvidia.conf` and synced live by `activate` to `/sys/module/nvidia_vgpu_vfio/parameters/default_vgpu_params`), so default `type=auto` hosts do not need `geforce-sriov-retype.path`. Note that NVIDIA's frame-rate limiter (`frame_rate_limiter`) caps all Direct3D, Vulkan, OpenGL, and desktop compositor rendering (60 FPS on Q/A profiles, 45 FPS on B profiles); `geforce-sriov 0.6.4+` defaults `frame_rate_cap=off` (`frame_rate_limiter=0`) under `best-effort` (pass `--fps-cap default` to restore the stock cap). When explicit VF types (`type=<id>` or `vf_types.<BDF>=...`) are configured, `setup` also installs `geforce-sriov-retype.path` to watch `/run/qemu-server` and restore explicit sysfs VF types (and `vgpu_params` on stock unpatched `nvidia-vgpu-vfio.ko`) after VM shutdown.

### libvirt

`vm attach` writes the VF's `current_vgpu_type` in sysfs, records the VF-to-type mapping in domain `<metadata>` (`<geforce-sriov:vgpu>`), adds an unmanaged PCI hostdev via `virsh attach-device --config` (using `virsh define` only when converting an existing `managed='yes'` hostdev or updating `--localtime`), and automatically attaches the guest-tools ISO on a Q35 SATA CD-ROM device (with `0644` permissions and SELinux `virt_content_t` context when SELinux is active):

```xml
<hostdev mode='subsystem' type='pci' managed='no'>
  <source><address domain='0x0000' bus='0x01' slot='0x00' function='0x4'/></source>
</hostdev>
```

- Always use `managed='no'` (`managed='yes'` detaches the VF from `nvidia` and breaks vGPU).
- For Windows guests, keep `<clock offset='localtime'/>` (or pass `--localtime` to `vm attach`).
- **Persisted types and managed QEMU hook:** `setup` installs a managed libvirt QEMU `prepare` hook (`/etc/libvirt/hooks/qemu` or `/etc/libvirt/hooks/qemu.d/geforce-sriov`) that runs `geforce-sriov vm prepare-libvirt <DOMAIN>` before QEMU starts so persisted `<geforce-sriov:vgpu>` types and `vgpu_params` are applied cleanly on every start. When SELinux is active, `setup` registers persistent `semanage fcontext` rules (`bin_t` for the hook and `virt_content_t` for `guest-tools.iso`) and runs `restorecon -F` (falling back to `chcon` when `semanage` is absent) so confined `virtqemud_t` executes the hook cleanly under SELinux Enforcing across policy updates. Existing custom user hooks are never overwritten; `setup` prints the one-line call to add manually.
- **Boot and shutdown persistence:** At host boot, `geforce-sriov-activate` restores sysfs types from domain `<geforce-sriov:vgpu>` metadata and syncs `default_vgpu_params` on `nvidia_vgpu_vfio` so configured `vgpu_params` are applied automatically at every VF creation. When explicit VF types (`type=<id>` or `vf_types.<BDF>=...`) are configured, `setup` also installs `geforce-sriov-retype.path` to watch `/run/libvirt/qemu` (alongside `/run/qemu-server`) and restore explicit sysfs VF types after VM shutdown.
- **ISO and validation parity:** `vm detach --eject-iso` removes the guest-tools media alongside `<geforce-sriov:vgpu>` entries, re-running `vm iso <VM>` replaces media on an existing CD-ROM device in place, and `vm check` recognizes `<os firmware='efi'>`, `<hostdev type='mdev'>`, and `<sysinfo type='fwcfg'>` while warning on QXL video, missing Hyper-V enlightenments, or unbound VFs.
- **Unraid OS:** Unraid manages VMs with libvirt and stores guest ISOs in `MEDIADIR` from `/boot/config/domain.cfg` (default `/mnt/user/isos`). See [Unraid OS](unraid.md#attach-unraid-vms) for emhttp hook setup and flash persistence.

### Plain QEMU

Run `geforce-sriov vm attach --print` to get the exact sysfs command and QEMU arguments:

1. Write the vGPU type ID to `/sys/bus/pci/devices/<VF>/nvidia/current_vgpu_type` before launching QEMU.
2. Place each VF behind its own `pcie-root-port` on `pcie.0` (the printed snippet assigns deterministic `slot=0x10`, `slot=0x11`, ... hotplug slots so multiple VFs never collide with VGA or each other).
3. Use `-rtc base=localtime` for Windows guests.

## Multi-vGPU and choosing types

- **Up to 16 vGPUs per VM** (Q-series types). Run `sudo geforce-sriov vm attach <VM> --vf <FREE_VF>` for each additional VF.
- **List types:** `geforce-sriov vm types` shows every type offered by each GPU, its VRAM size, and max simultaneous VMs.
- **Change a GPU's default type:** stop VMs on that card, then run `sudo geforce-sriov setup --type <BDF>=<ID>`. On Proxmox, also update the VM's `mdev=` field (`vm attach` updates it for you).
- **Mixed vGPU sizes on one card:** supported on GPUs without host display or host CUDA (`sudo geforce-sriov setup --vf-types <BDF>=<ID1>,<ID2>,...`). See [Configuration](configuration.md).
- **Blackwell MIG vGPU profiles (R620+):** on R620+ Blackwell GPUs with `--mig on` (default), create a `+gfx` GPU Instance and attach a MIG vGPU profile to a VM by following [Attaching a Blackwell MIG vGPU to a VM](blackwell.md#attaching-a-blackwell-mig-vgpu-to-a-vm).
- **VRAM rule:** the sum of VRAM for simultaneously running VMs must fit inside the card's physical VRAM.

## VF Resizable BAR

Zero-patch VF Resizable BAR (`--vf-bar1 auto`, enabled by default) expands each VF's BAR1 aperture above NVIDIA's stock 256 MiB limit:

- **Blackwell:** `64 MiB` to `16 GiB` per VF via standard PCIe extended capability `0x0024`.
- **Ada and Ampere:** `64 MiB` to `32 GiB` per VF via BAR0 VF BAR1 sizing (with ARI enabled).
- **Persistence:** `nvidia-vgpu-vfio.ko` applies `override_bar1_size=1` automatically at VF creation through its `default_vgpu_params` module parameter (written to `/etc/modprobe.d/geforce-sriov-nvidia.conf` and synced live by `activate` to `/sys/module/nvidia_vgpu_vfio/parameters/default_vgpu_params`), so VF BAR1 overrides persist across Proxmox VE and libvirt VM stop/start cycles without needing `geforce-sriov-retype.path` on default `type=auto` hosts. When explicit VF types (`type=<id>` or `vf_types.<BDF>=...`) are configured, `geforce-sriov-retype.path` also restores explicit sysfs VF types after VM shutdown.

```sh
# Override VF BAR1 size globally or for one GPU (power-of-two 64m..32g)
sudo geforce-sriov setup --vf-bar1 4g
sudo geforce-sriov setup --vf-bar1 0000:01:00.0=16g

# Return to stock 256 MiB VF BAR1
sudo geforce-sriov setup --vf-bar1 off
```

### Large VF BAR1 and multi-vGPU OVMF setting

For VMs with **16 GiB or larger VF BAR1** (or multi-vGPU VMs whose combined VF BARs exceed OVMF's default 64-bit PCI MMIO window), use UEFI (`bios: ovmf`) with `machine: q35` and pass a 64 GiB PCI MMIO window to OVMF:

```text
args: -fw_cfg name=opt/ovmf/X-PciMmio64Mb,string=65536
```

In libvirt XML, pass the equivalent `<sysinfo type='fwcfg'>` entry or `<qemu:arg>` pair inside `<qemu:commandline>`.

## Live migration and checkpointing

vGPU live migration and checkpoint/resume (`--live-migration on`, default) work across Ampere, Ada, and Blackwell using native hardware VAB pre-copy. Enabling this patch also removes the harmless `-EIO` log noise on plain VM shutdown.

- **Opt out at runtime or in config:** Run `sudo geforce-sriov setup --live-migration off` to write the `RmEnableKvmVgpuMigration=0` kill-switch to `/etc/modprobe.d/geforce-sriov-registry.conf`.
- **Important checkpoint rule:** When saving a VM checkpoint to disk with QMP, run `migrate "exec:cat > <file>"` while the VM is **running** (`running` to `postmigrate`). Do not pause or stop the VM before issuing the migrate command.

## Linux guests

Mount the attached `GSRIOV_TOOLS` CD and run the installer as root (from SSH or a text console `Ctrl+Alt+F3`, not inside a desktop terminal):

```sh
sudo mount -o ro /dev/sr0 /mnt
sudo sh /mnt/linux/install.sh          # interactive (y/n/a)
# or unattended:
sudo sh /mnt/linux/install.sh --yes
```

What `install.sh` handles:

- **Driver install:** Installs missing prerequisites (`gcc`, `make`, kernel headers, `dkms`, `python3`, 32-bit `glibc`) via `apt`/`dnf`/`zypper`/`pacman`, stops any running display manager, and runs NVIDIA's `.run` installer with `--kernel-module-type=proprietary --dkms`. (NVIDIA's open guest kernel module fails on CPU-RM hosts with `RmInitAdapter failed! (0x22:0x65:776)`.)
- **Generation-aware scoping:** Detects attached NVIDIA PCI devices automatically:
  - **Ampere-only guests:** Skips unnecessary offload modprobe overrides and binary patches while writing `options nvidia-drm modeset=1` to `/etc/modprobe.d/nvidia-vgpu-guest.conf` (for DRM KMS / Wayland) and keeping proprietary DKMS and `pahole.sh` fixes.
  - **Ada-only guests:** Writes `RMSetVgpuGspPluginOffloadMode=0` alongside `options nvidia-drm modeset=1` and omits the Blackwell-only `Rm4598628` dword.
  - **Blackwell, mixed-generation, or pre-attach template VMs** (or when `--force-patch` is passed): Writes `/etc/modprobe.d/nvidia-vgpu-guest.conf` with `RMSetVgpuGspPluginOffloadMode=0`, `Rm4598628=0xbf5ae9c6`, and `options nvidia-drm modeset=1`, then rebuilds the initramfs.
- **User-space patches:** On Ada, Blackwell, mixed, or `--force-patch` guests, patches `nvidia-gridd`, `libcuda.so.*`, `libnvidia-opencl.so.*`, and `nvidia_drv.so` (64-bit and 32-bit if present), saving originals under `/var/lib/geforce-sriov/driver-file/`.
- **`pahole.sh` BTF fix:** Sets the execute bit on `/usr/src/nvidia-<ver>/pahole.sh` so DKMS succeeds on guest kernels 6.12+ (Debian 13 / backports).

### Linux guest notes

- **Verify:** Reboot the VM, run `nvidia-smi` (on R580 and R620 CPU-RM hosts, `GSP Firmware Version: N/A` is verified and expected), check `/proc/driver/nvidia/params` (`RegistryDwords`), and run `sh /mnt/linux/driver-files.sh status`.
- **Guest kernel limit:** NVIDIA guest drivers `580.159.03` and `620.73.04` build up to Linux 7.0 (7.1 removed `linux/of_gpio.h`). Use an LTS kernel on rolling distros if on 7.1+.
- **X11 vs Wayland:**
  - **R620 (`620.x`) Linux vGPU guests:** GPU-accelerated Wayland compositors (DRM/GBM with atomic modesetting and explicit sync) work out of the box because `nvidia-drm` enables `modeset=1` by default and exposes `/dev/dri/card0` virtual display outputs. Requirements: a standard Linux kernel built with `CONFIG_DRM` enabled (minimal cloud kernels such as Debian `linux-image-cloud-amd64` omit `CONFIG_DRM` and must be replaced with a standard kernel such as `linux-image-amd64`), `vga: none` on the VM so the vGPU display is primary, and a `>= 2 GiB` vGPU profile.
  - **R580 (`580.x`) Linux vGPU guests:** `install.sh` enables `options nvidia-drm modeset=1` for DRM KMS on all generations, while stock R580 vGPU guest drivers still provide the best desktop acceleration under X11 (upgrade to R620 `620.x` for full out-of-the-box hardware Wayland DRM/GBM scanout).
- **32-bit CUDA/OpenCL on Blackwell:** NVIDIA's 32-bit CUDA/OpenCL libraries report no GPU on Blackwell guests; use 64-bit apps there.
- **Uninstall:** `sudo sh /mnt/linux/uninstall.sh` (add `--yes --keep-driver` to undo patches while keeping NVIDIA's driver).

## Windows guests

Open the `GSRIOV_TOOLS` CD drive in Explorer and double-click `install.cmd` (or run `install.cmd /yes` from an Administrator Command Prompt).

What `install.cmd` handles:

- **Driver install:** Installs NVIDIA's vGPU Windows guest driver from the disc (or patches/replaces an existing install via `/existing:patch` or `/existing:replace`).
- **Generation-aware scoping:** On **Ampere-only guests**, skips unnecessary offload registry overrides and binary patches while keeping Fast Startup and Windows Update driver-block hygiene (pass `/forcepatch` when building a pre-attach template image).
- **Registry settings:** On Ada, Blackwell, mixed, or `/forcepatch` guests, sets `RMSetVgpuGspPluginOffloadMode=0` under `HKLM\SYSTEM\CurrentControlSet\Services\nvlddmkm` and every known NVIDIA display class key, then restarts the adapter (`Rm4598628` is Linux-only).
- **User-space patches:** Patches `nvxdapix.dll` on R580 Ada/Blackwell drivers. On R620 (62x.xx) drivers and Ampere-only guests, zero file edits are needed.
- **Blackwell 21.x HAGS:** Enables hardware-accelerated GPU scheduling (`HwSchMode=2`) on R620 Blackwell Windows 11 24H2+ guests (both standard time-sliced and MIG-backed profiles), enabling DLSS Frame Generation and Multi Frame Generation when paired with host real-GFXP `PE_FIRO` tail-slicing (`nvidia.gs_gb20x_gfxp_wfi=1`) and the host R620+ VF BAR0 HWS compatibility responder in `nvidia-vgpu-vfio.ko` (see below).
- **Fast Startup:** Offers `powercfg /h off` when Fast Startup and hibernation are both enabled (Fast Startup causes BSODs with vGPU on Proxmox VE).
- **Windows Update driver block:** Sets Windows Group Policy `DenyDeviceIDs` for the vGPU hardware IDs only so Windows Update does not replace your vGPU driver. Pass `/allowdriverupdates` to skip or remove it.

### Windows guest notes

- **Verify:** reboot Windows, confirm status `OK` in Device Manager, or run from Admin PowerShell on the CD:
  ```powershell
  powershell -NoProfile -ExecutionPolicy Bypass -File windows\driver-setting.ps1 status
  ```
- **PCI layout changes (Code 43):** changing VF, GPU, or Proxmox `vga:` settings moves the vGPU to a new PCI slot. Re-run `install.cmd` so Windows gets the registry value on the new device key.
- **Streaming (Sunshine / Parsec):** set VM Display to `none` (`vga: none`) so streaming captures the NVIDIA display instead of the emulated VGA adapter.
- **Uninstall:** run `uninstall.cmd` (or `install.cmd /uninstall /yes /keepdriver`).

## Hardware-accelerated GPU scheduling

On a **Blackwell vGPU running NVIDIA vGPU 21.x (Windows driver 62x.xx)**, `geforce-sriov 0.6.4+` applies a host-side open-C fix (`nvidia.gs_gb20x_gfxp_wfi=1` by default in `nvidia.ko`) that provides real hardware pixel-level `GFXP` preemption on `GB202..GB207` via `PE_FIRO` tail-slicing across both standard time-sliced and MIG-backed profiles without modifying guest binaries or adding preemption registry keys. This prevents both null `PE_FIRO` `Xid 31` faults and `WFI`-mode `Xid 109` (`CTX SWITCH TIMEOUT`) timeouts on heavy UE5/DX12 workloads (falling back to `WFI` automatically if a VM started unpadded or `0x20801211` returns non-`NV_OK`; `gs_gb20x_gfxp_wfi=2` forces legacy `WFI` mode for A/B testing). For all Blackwell 21.x Windows guests (standard and MIG), `install.cmd` sets:

| Registry value | Key | Data |
|---|---|---|
| `HwSchMode` | `HKLM\SYSTEM\CurrentControlSet\Control\GraphicsDrivers` | `2` (enabled, supports DLSS Frame Generation / Multi Frame Generation) |

- **Windows 11 24H2+ requirement for Blackwell HAGS and DLSS 4 Frame Generation:** NVIDIA's signed Windows guest kernel driver (`nvlddmkm.sys` `621.40`+) gates vGPU HAGS and DLSS Frame Generation strictly on Blackwell architecture (`GB20x`) and Windows 11 24H2 or newer (OS build `26100`+). Windows 10, Windows 11 23H2 and earlier builds, and Ada (`AD10x`) or Ampere (`GA10x`) Windows vGPU guests do not expose HAGS in the guest driver.
- **Zero-regkey host VF BAR0 HWS compatibility responder (R620+ CPU-RM):** On R620+ CPU-RM hosts, `nvidia-vgpu-vfio.ko` includes a host-side VF BAR0 HWS compatibility responder (`vf_hws_bar0_compat=1`, default) that completes the guest VF BAR0 HWS doorbell handshake (`0x2110`/`0x2114`/`0x2200=4`) directly so stock unmodified Windows 11 24H2+ `621.x` Blackwell guests run HAGS, CUDA, and DLSS 4 Frame Generation cleanly without `RmDisableVgpuHwsBypass=1` or other guest registry overrides. Starting in `0.6.5`, `install.cmd` writes only `HwSchMode=2` and automatically restores any legacy tool-managed `RmDisableVgpuHwsBypass=1` value from `0.6.0`-`0.6.4` installs on upgrade or uninstall (leaving user-edited values untouched).
- `install.cmd` backs up the prior value to `%ProgramData%\geforce-sriov\hags.xml`, writes `HwSchMode=2`, and reads it back. **Restart Windows** for the value to take effect.
- Upgrading a standard or MIG Blackwell guest from `0.6.0` (`HwSchMode=1`) to `0.6.5+` (`HwSchMode=2`) updates `HwSchMode` cleanly while preserving the original pre-install backup for uninstall and cleaning up any legacy tool-managed `RmDisableVgpuHwsBypass=1` entry.
- `HwSchMode` is guest-wide (applies to every display adapter in the VM). Ada, Ampere, and 19.x guests are not modified.
- **Check from host (Proxmox VE or libvirt):** if the VM runs the QEMU guest agent, run:
  ```sh
  sudo geforce-sriov status --windows-vm <ID|NAME>
  sudo geforce-sriov report --windows-vm <ID|NAME>
  ```
  `status --windows-vm` works on both Proxmox VE (via `qm guest exec`) and libvirt (via `virsh qemu-agent-command`). It accepts `HwSchMode=2` across both standard and MIG Blackwell guests when host `gs_gb20x_gfxp_wfi` (`1` or `2`) is active (as well as `HwSchMode=1`), warns if `HwSchMode=2` is used without the host preemption fix active, and warns about a missing `RmDisableVgpuHwsBypass=1` only when host `vf_hws_bar0_compat` is inactive or absent.
- **Revert:** run `uninstall.cmd /keepdriver` and accept the scheduling restore step (values you manually changed later are left untouched).

## Guest tools ISO

The combined guest-tools ISO (label `GSRIOV_TOOLS`) is built on your host during `setup` by packing the MIT-licensed guest tools with the Linux and Windows guest drivers from your NVIDIA vGPU `.zip` (stored with SHA-256 checksums in `nvidia/MANIFEST`). The release tarball also ships a tools-only `geforce-sriov-guest-tools-<version>.iso` without NVIDIA drivers.

| Host type | Combined ISO storage location |
|---|---|
| Proxmox VE | Configured ISO storage (`guest_tools_storage`, default `local` -> `/var/lib/vz/template/iso/geforce-sriov-guest-tools.iso`, recorded in `/var/lib/geforce-sriov/guest-tools.rec`) |
| Unraid OS | `MEDIADIR` from `/boot/config/domain.cfg` (default `/mnt/user/isos/geforce-sriov-guest-tools.iso`) |
| libvirt / QEMU | `/var/lib/geforce-sriov/guest-tools.iso` |

- Guest tools run once and install **no** background service, timer, or scheduled task in the VM.
- Re-run them only after a guest driver update, a Windows PCI slot change, or a Linux kernel update without DKMS.
- To rebuild the ISO manually with new drivers:
  ```sh
  sudo geforce-sriov vm iso --build --linux-driver <file.run> --windows-driver <file.exe>
  ```
- To mount or eject on a VM later:
  ```sh
  sudo geforce-sriov vm iso <VM>
  sudo geforce-sriov vm iso <VM> --eject
  ```
