# Blackwell support

Details, multi-VF setup (up to 32 VFs), Windows 21.x HAGS notes, and screenshots for NVIDIA Blackwell GPUs (GeForce RTX 50 series, RTX PRO Blackwell, and Blackwell laptops).

## Contents

- [At a glance](#at-a-glance)
- [Multi-VF scaling (up to 32 VFs)](#multi-vf-scaling-up-to-32-vfs)
- [Attaching a Blackwell MIG vGPU to a VM](#attaching-a-blackwell-mig-vgpu-to-a-vm)
- [Host and guest notes](#host-and-guest-notes)
- [Screenshots](#screenshots)

## At a glance

| Item | Value |
|---|---|
| **Presented as** | RTX PRO 6000 Blackwell Server Edition (`10de:2bb5`) |
| **PCI ID range** | `10de:2b00` to `10de:2fff` ([Supported cards](devices.md)) |
| **VFs per card** | 1 to 32 (default 4, or fewer if VRAM holds fewer instances). Hardware decodes ARI function numbers |
| **PCI capabilities** | SR-IOV, ARI, MSI-X, and VF ReBAR (`0x0024`) are already visible in standard PCI config space (no hidden-cap reveal or booter extraction needed) |
| **VF Resizable BAR** | `64 MiB` to `16 GiB` per VF via PCIe extended capability `0x0024` (`--vf-bar1 auto` default) |
| **Host driver** | Any R580 (`580.x`) or R620 (`620.x`) proprietary vGPU host driver in CPU-RM mode (`NVreg_EnableGpuFirmware=0`) |
| **Required registry value** | `Rm4598628=0xbf5ae9c6` on host and Linux guests (configured automatically by `setup` and Linux guest tools; Windows `nvlddmkm.sys` does not use it) |

```mermaid
flowchart LR
    C["Blackwell GPU<br/>(standard SR-IOV + ARI + 0x0024 ReBAR)"] -->|"geforce_sriov.ko<br/>(pci_bus_set_ops, TotalVFs 1..32)"| RES["Bus rescan grows<br/>PCIe BAR window"]
    RES -->|"libgeforce_sriov.so"| ID["RTX PRO 6000 Blackwell<br/>(10de:2bb5)"]
    ID --> VF["Up to 32 VFs"] --> VM["Linux / Windows VMs<br/>(H.264, HEVC, AV1)"]
```

## Multi-VF scaling (up to 32 VFs)

Blackwell GeForce cards advertise `TotalVFs=1` in hardware, while decoding full ARI function numbers. `geforce-sriov` raises that limit in two steps:

1. `geforce_sriov.ko` uses standard Linux `pci_bus_set_ops()` (no `CONFIG_LIVEPATCH`, zero livepatch kernel taint, cleanly unloadable via `modprobe -r` when `sriov_numvfs == 0`) to report your configured VF count (1 to 32) via `vfcount_bdfs` / `vfcount_vfs`, without patching `TotalVFs` in `nvidia.ko`.
2. At boot, `activate` removes the GPU's functions and rescans the parent bus once so Linux grows the bridge MMIO window to fit all VF BARs (without touching the root port itself).

### What limits your VF count

The actual VF count is the minimum of:
- Your configured `--vfs` value (default `4`, max `32`).
- How many instances of your chosen vGPU profile (or the smallest offered profile) fit in physical VRAM.
- Available free functions on the PCIe bus (functions 1..255 with ARI forwarding on the root port; functions 1..7 without ARI forwarding).
- Available MMIO BAR space above the card. If the grown window is still too small, enable **Above 4G Decoding** in BIOS, add `pci=realloc` to the kernel cmdline, or lower `--vfs <BDF>=N`.

> [!NOTE]
> Changing a Blackwell card's VF count takes effect on the next reboot (no `nvidia.ko` rebuild is needed because `geforce_sriov.ko` supplies the VF count via module parameters).

## Attaching a Blackwell MIG vGPU to a VM

On R620 (`620.x`+) hosts with `--mig on` (default on Blackwell `GB202..GB207`), you can partition a Blackwell GPU into hardware-isolated MIG GPU Instances and attach a MIG vGPU VF to a VM without rebooting:

1. **Enable resetless MIG mode** (stop running vGPU VMs on that card first):
   ```sh
   sudo nvidia-smi -i <BDF> -mig 1
   ```
2. **List available GPU Instance profiles:**
   ```sh
   nvidia-smi mig -i <BDF> -lgip
   ```
   Choose a `+gfx` profile (such as `MIG 1g.16gb+gfx`) for graphics and compute vGPU VMs.
3. **Create a GPU Instance and Compute Instance:**
   ```sh
   sudo nvidia-smi mig -i <BDF> -cgi <PROFILE_ID> -C
   ```
4. **Check available MIG vGPU types:**
   ```sh
   geforce-sriov vm types --gpu <BDF>
   ```
   You can also inspect `/sys/bus/pci/devices/<VF-BDF>/nvidia/creatable_vgpu_types` directly. `geforce-sriov` generates scaled Universal MIG profiles in `/var/lib/geforce-sriov/vgpuConfig.xml` matching your card's VRAM.
5. **Attach the VF with the MIG type ID** (with the target VM stopped):
   ```sh
   sudo geforce-sriov vm attach <VMID> --gpu <BDF> --type <MIG_TYPE_ID>
   ```
   On multi-GR cards such as `GB202` and `GB203`, you can also pin a VF to a specific GPU Instance through `/sys/bus/pci/devices/<VF-BDF>/nvidia/gpu_instance_id` to keep host and VM GPU Instances separated.
6. **Return cleanly to standard time-sliced vGPU mode** (with MIG VMs stopped):
   ```sh
   sudo nvidia-smi mig -i <BDF> -dci && sudo nvidia-smi mig -i <BDF> -dgi && sudo nvidia-smi -i <BDF> -mig 0
   ```

### Enabling MIG on a GPU also serving host display

When the target Blackwell GPU also drives `--host-display=console` or `--host-display=desktop`, stopping the display manager alone leaves the `nvidia_drm` framebuffer console (`/dev/fb0`, `nvidia-drmdrmfb`, bound to a `vtcon` console) pinned in VRAM. Because `nvidia-drmdrmfb` holds active VRAM allocations on that GPU, GPU Instance creation (`nvidia-smi mig -cgi`) fails with `NV_ERR_STATE_IN_USE` until DRM releases the device.

Before enabling MIG on a GPU that serves host display, stop the display manager, unbind any `vtcon` framebuffer console, and unload `nvidia_drm` and `nvidia_modeset` (this is safe even while VFs exist because `nvidia.ko` and `nvidia-vgpu-vfio.ko` stay loaded):

```sh
sudo systemctl stop display-manager
for vt in /sys/class/vtconsole/vtcon*; do
    grep -q "frame buffer device" "$vt/name" 2>/dev/null && echo 0 | sudo tee "$vt/bind" >/dev/null
done
sudo modprobe -r nvidia_drm nvidia_modeset
```

Then run `nvidia-smi -i <BDF> -mig 1` and `nvidia-smi mig -i <BDF> -cgi <PROFILE_ID> -C`. After disabling MIG (`nvidia-smi -i <BDF> -mig 0`), restore host display:

```sh
sudo modprobe nvidia_drm
sudo systemctl start display-manager
```

## Host and guest notes

- **VF Resizable BAR, host PF BAR1 resize, and live migration:** Zero-patch VF ReBAR (`64 MiB` to `16 GiB` via PCIe ext cap `0x0024`) and vGPU live migration (`--live-migration on`) are enabled by default. For host PF BAR1, `activate` uses Tier 1 native `resource1_resize` before `nvidia.ko` binds if firmware left BAR1 below live VRAM (strict no-op when BAR1 already covers VRAM). For 16 GiB VF BAR1 or multi-vGPU VMs, set OVMF `X-PciMmio64Mb=65536` ([VMs and guests](vms.md#vf-resizable-bar)).
- **Datacenter features:** Blackwell supports all 15/15 NVML GPM v3 metrics with zero extra patches, and `--dc-unlocks on` (default) adds PCIe outbound atomics (`dc-bw-atomics`), PCIe completion timeout widening (`dc-bw-cto`, `260-900 ms` on `580.178+` and `R620+`), bare-metal Workstation OpenGL caps (`dc-gr-ws-caps`, `dc-gr-ws-caps-nocaps4`, and `dc-w2-present-pace`, `MAXCLIPS=8`), unlimited host NVENC sessions (`dc-nvenc-unlimited`), full CUDA P0 memory clocks (`dc-cuda-p0-clocks`), GPUDirect RDMA/GDS/GDRCopy (with automatic `nvidia-peermem.ko` build when IB/RDMA headers are present), NVML `-ac`, and Quadro brand capability ([Host options](host.md#datacenter-and-workstation-features)).
- **Blackwell Universal MIG (`--mig on|off`):** Enabled by default on R620+ Blackwell (`GB202..GB207`) hosts (256 bytes across 11 rows: `mig-gpu-prop`, `mig-validate`, `mig-skyline`, `mig-gb206-table`, `mig-ugpu-mask`, `mig-swizzid-skip`, `mig-smc-devid`, `mig-gi-create`, `mig-gi-delete`, `mig-vf-gi-fallback`, and `mig-rollback-status`; omitted on R580 and non-Blackwell hosts). Supports resetless `nvidia-smi -mig 1` / `-mig 0` toggling, `+gfx` GPU Instances (`nvidia-smi mig -lgip`, `nvidia-smi mig -cgi <profile> -C`), CPU-RM MIG vGPU VF creation and teardown, stock unmodified Linux and Windows guest attachment (`mig-vf-gi-fallback`), clean rollback error propagation (`mig-rollback-status`), and VRAM-scaled Universal MIG profiles in `/var/lib/geforce-sriov/vgpuConfig.xml` (`FULL+gfx`, `HALF+gfx`, and `QUARTER+gfx` tiers, each with a `maxInstancePerGI=1` anchor). Opt out with `--mig off`. Ampere and Ada are single-GR architectures and use CUDA MPS or CUDA Green Contexts instead.
- **Automatic host registry key:** `setup` always writes `options nvidia NVreg_RegistryDwords="Rm4598628=0xbf5ae9c6"` to `/etc/modprobe.d/geforce-sriov-registry.conf` on CPU-RM hosts (across all GPU generations, so adding a Blackwell card later works without changing modprobe settings).
- **Headless vGPU PF CHID reservation (`RmRcWatchdog=0;RMDisableScrubOnFree=1`):** On headless managed SR-IOV vGPU PFs (`host_display=off` and `host_cuda=off`) and mixed-size cards (`vf_types`), `geforce-sriov` adds per-device `RmRcWatchdog=0;RMDisableScrubOnFree=1` in `/etc/modprobe.d/geforce-sriov-registry.conf` via `NVreg_RegistryDwordsPerDevice` (merged into one `pci=<BDF>;...` stanza per GPU). Disabling those two permanent host RM channels keeps CHID 0 and all channel slots free so full-capacity exact-divisor profiles (for example `4x4Q`, `2x8Q`, or `1x16Q`) and mixed-size `placementId=0` VMs start without `NV_ERR_NO_MEMORY (0x51)`, while host-display GPUs (including hybrid iGPU PRIME offload), host-CUDA GPUs, and unselected secondary GPUs keep RC watchdog and VRAM scrub-on-free enabled. Enabling `host_display!=off` or `host_cuda=on` on the same GPU consumes host PF CHIDs, so leave one VF unused or choose a non-power-of-2 profile when sharing a GPU with host display or host CUDA.
- **Automatic guest settings:** Linux guest tools write `RMSetVgpuGspPluginOffloadMode=0;Rm4598628=0xbf5ae9c6` on Blackwell guests (with `GSP Firmware Version: N/A` verified on R580 and R620). Windows guest tools write `RMSetVgpuGspPluginOffloadMode=0` (`Rm4598628` is Linux-only) and apply the 21.x HAGS values below.
- **Windows R620 (21.x) HAGS, real pixel-level `GFXP` preemption, and DLSS Frame Generation:** On R620+ (`620.x`+) host drivers, `geforce-sriov 0.6.4+` builds the host `nvidia.ko` with `hags-gb20x-gfxp-wfi.patch` (`nvidia.gs_gb20x_gfxp_wfi=1` by default at `/sys/module/nvidia/parameters/gs_gb20x_gfxp_wfi`), which provides real hardware pixel-level `GFXP` preemption on `GB202..GB207` via `PE_FIRO` tail-slicing: it pads the `PREEMPT` context buffer (`0x20800a32`) with the `PE_FIRO` `SETUP` buffer size and alignment and tail-slices `vMemPtrs[8]` on `0x20801211`, eliminating both `Xid 31` null-buffer faults and `WFI`-mode `Xid 109` (`CTX SWITCH TIMEOUT`) crashes on heavy UE5/DX12 titles with zero binary patches and zero guest preemption registry keys (falling back to `WFI` automatically if a VM booted unpadded or `0x20801211` returns non-`NV_OK`; `gs_gb20x_gfxp_wfi=2` forces legacy `WFI` mode for A/B testing, and the patch is skipped automatically on R580 host drivers). On R620+ CPU-RM hosts, `nvidia-vgpu-vfio.ko` also enables the host VF BAR0 HWS compatibility responder (`vf_hws_bar0_compat=1`) so unmodified Windows 11 24H2+ `621.x` Blackwell guests work with HAGS, CUDA, and DLSS 4 Frame Generation without guest registry overrides. Across all Blackwell Windows 21.x guests (both standard time-sliced and MIG-backed profiles), `install.cmd` configures Hardware-Accelerated GPU Scheduling (`HwSchMode=2`) only, backing up the prior value for automatic restore on uninstall, cleanly upgrading existing `0.6.0` guests (`HwSchMode=1` to `HwSchMode=2`), and restoring any legacy tool-managed `RmDisableVgpuHwsBypass=1` value from `0.6.0`-`0.6.4` installs. Restart Windows after running `install.cmd`, and verify from Proxmox VE or libvirt with `sudo geforce-sriov status --windows-vm <ID|NAME>` ([VMs and guests](vms.md#hardware-accelerated-gpu-scheduling)).
- **AV1 hardware encode/decode:** Works inside VMs and via host CUDA (`av1_nvenc`, `av1_cuvid`, `-hwaccel cuda`), alongside H.264 and HEVC.
- **Host display:** `--host-display=console` or `desktop` works directly on Blackwell with NVIDIA's display modules (and includes `display-idx39` in the driver build so swapping to an Ada or Ampere boot GPU needs no rebuild).
- **Default profiles (derived at runtime):** `geforce-sriov` does not hardcode profile IDs. It reads your card's VRAM and NVIDIA's `vgpuConfig.xml` and picks the largest Q-series profile that fits the configured VF count (or the smallest Q-series profile that fits if fewer fit). Because the smallest Q-series profile on `10de:2bb5` is `DC-3Q` (3 GiB, ID `1519`), a 16 GB card derives `1521` (`DC-4Q`, 4 instances) and an 8 GB card derives `1519` (`DC-3Q`, 2 instances). Run `geforce-sriov vm types` to see every profile on your card.
- **32-bit guest CUDA/OpenCL:** Not supported by NVIDIA's 32-bit libraries on Blackwell guests; use 64-bit applications.

## Screenshots

<table>
  <tr>
    <td width="33%"><a href="images/host.png"><img src="images/host.png" width="100%" alt="Proxmox VE host running host desktop, host CUDA on two GPUs, and two vGPU VMs"></a></td>
    <td width="33%"><a href="images/blackwell-linux-guest.png"><img src="images/blackwell-linux-guest.png" width="100%" alt="Debian 12 guest running XFCE on RTX PRO 6000 Blackwell DC-8Q"></a></td>
    <td width="33%"><a href="images/blackwell-windows-guest.jpg"><img src="images/blackwell-windows-guest.jpg" width="100%" alt="Windows 11 guest with RTX PRO 6000 Blackwell DC-8Q in GPU-Z and NVIDIA Control Panel"></a></td>
  </tr>
  <tr>
    <td>Proxmox VE host: host desktop, host CUDA on both GPUs, and two vGPU VMs</td>
    <td>Debian 12 guest: XFCE desktop + `nvidia-smi` showing `DC-8Q` (8 GiB)</td>
    <td>Windows 11 guest: `DC-8Q` (8 GiB) in Settings, GPU-Z, and NVIDIA Control Panel</td>
  </tr>
</table>
