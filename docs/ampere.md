# Ampere support

Details, vGPU profiles, and screenshots for NVIDIA Ampere GPUs (GeForce RTX 30 series, RTX A2000/A4000, and Ampere laptops).

## Contents

- [At a glance](#at-a-glance)
- [vGPU types](#vgpu-types)
- [Host and guest notes](#host-and-guest-notes)
- [Screenshots](#screenshots)

## At a glance

| Item | Value |
|---|---|
| **Presented as** | RTX A6000 (`10de:2230`) |
| **PCI ID range** | `10de:2200..22ff`, `10de:2400..25ff` (excludes Hopper `2300..23ff`; [Supported cards](devices.md)) |
| **VFs per card** | Up to 16 native VFs with ARI active (up to 32 with `geforce_sriov.ko`), bounded by VRAM and BAR space. Falls back to 1 to 4 VFs in legacy non-ARI mode (`--ari off` or without booter firmware) |
| **PCI capabilities** | SR-IOV (`0xBCC`), ARI (`0xC14`), and VF BAR1 sizing are enabled via local booter firmware in `/lib/firmware/geforce-sriov/booter/` (default `--ari on`). MSI-X (`0xC8`, hide bit `0x41C` bit 29) is relinked before rescan. Ampere hosts requesting 16 or fewer VFs with ARI active need no `geforce_sriov.ko` helper module |
| **VF Resizable BAR** | `64 MiB` to `32 GiB` per VF (`--vf-bar1 auto` default) |
| **Tensor FP32 rate** | Default ON (`--tensor-fp32 on`, `tensor_fp32=on`): pre-driver 2x FP32-accumulate Tensor Core rate via `0x0082381c`/`0x00823820`, surviving PF FLR across host and all vGPU VMs with zero RM edits |
| **Host driver** | Any R580 (`580.x`) or R620 (`620.x`) proprietary vGPU host driver in CPU-RM mode (`NVreg_EnableGpuFirmware=0`) |
| **Guest setting** | Ampere-only guests skip unnecessary offload overrides and binary patches (Linux guest tools still write `options nvidia-drm modeset=1` and keep proprietary DKMS and `pahole.sh` fixes; Windows keeps Fast Startup and update-block hygiene) |

```mermaid
flowchart LR
    C["Ampere GPU"] -->|"ARI booter init<br/>(or legacy PCI helper)"| SR["Standard SR-IOV + ARI + MSI-X"]
    SR -->|"libgeforce_sriov.so"| ID["RTX A6000 (10de:2230)"]
    ID --> VF["Up to 16 native VFs<br/>(32 with helper; 4 legacy)"] --> VM["Linux / Windows VMs"]
```

## vGPU types

Ampere cards expose RTX A6000 profiles scaled to your card's physical VRAM (run `geforce-sriov vm types` to see the exact list). Q-series profiles:

| Type ID | Profile | VRAM | Example fit on 10 GB / 20 GB card |
|---:|---|---:|---|
| `524` | `RTXA6000-1Q` | 1 GiB | up to 10 / up to 20 (capped by configured `--vfs`) |
| `525` | `RTXA6000-2Q` | 2 GiB | up to 5 (10 GB default at 4 VFs) / up to 10 |
| `526` | `RTXA6000-3Q` | 3 GiB | up to 3 / up to 6 |
| `527` | `RTXA6000-4Q` | 4 GiB | up to 2 / up to 5 (20 GB default at 4 VFs) |
| `528` | `RTXA6000-6Q` | 6 GiB | 1 / up to 3 |
| `529` | `RTXA6000-8Q` | 8 GiB | 1 / up to 2 |
| `530` | `RTXA6000-12Q` | 12 GiB | - / 1 |
| `531` | `RTXA6000-16Q` | 16 GiB | - / 1 |
| `532` | `RTXA6000-24Q` | 24 GiB | 24 GB cards (RTX 3090 / 3090 Ti) |

Set a custom profile with `sudo geforce-sriov setup --type <BDF>=<ID>` (or `--vf-types` for mixed sizes on a VM-only GPU, including odd-VRAM 10 GB and 20 GB cards).

## Host and guest notes

- **ARI >4 VFs without a helper module:** With `--ari on` (default), `/lib/firmware/geforce-sriov/booter/` is populated from `--booter-source`, `--nvkms-source`, a local copy in `/var/lib/geforce-sriov/inputs/`, or the pinned `610.43.03` MIT/GPL `open-gpu-kernel-modules` source downloaded over HTTPS when `--download on` is active, verified against pinned SHA-256 digests, and never bundled in the repository. Once initialized, Ampere exposes 16 native VFs in standard PCI config space and needs no `geforce_sriov.ko` helper module when requesting 16 or fewer VFs (up to 32 VFs with `geforce_sriov.ko`). If booter firmware is absent or `--ari off` is set, Ampere falls back cleanly to legacy 4-VF mode.
- **VF Resizable BAR, two-tier PF BAR1 resize, and live migration:** VF ReBAR (`--vf-bar1 auto`, up to 32 GiB per VF) and live migration (`--live-migration on`, native VAB pre-copy) both default on. For host PF BAR1, `activate` runs a runtime-derived two-tier resize before `nvidia.ko` binds: a strict no-op when PF BAR1 already covers live VRAM, Tier 1 native `resource1_resize` for ReBAR-capable cards left at 256 MiB, and Tier 2 `S1`-`S6`-gated `0x610` override for early 256 MiB vBIOS or VRAM-modded Ampere cards (such as 20 GB RTX 3080) after verifying multi-hop 64-bit prefetchable bridge-window headroom.
- **Full-rate 2x FP32-accumulate Tensor Cores:** Enabled by default (`--tensor-fp32 on`, `tensor_fp32=on`). When the 4-slot booter PLM permission update opens `0x00823804`, `activate` writes SM Speed-Select registers `0x0082381c` and `0x00823820` before `nvidia.ko` loads; the setting survives PF FLR and applies to both the host and all vGPU VMs with zero RM edits. Opt out with `--tensor-fp32 off`.
- **Compute partitioning (no MIG):** Ampere is a single-GR architecture and does not use `--mig`. Use CUDA MPS or CUDA Green Contexts for bare-metal compute partitioning.
- **Mixed hosts:** Ampere shares one patched `nvidia.ko` with Ada and Blackwell cards. Use per-GPU flags (`--type <BDF>=<ID>`, `--vfs <BDF>=N`) when mixing generations.
- **Host display:** Turning `--host-display=console` or `desktop` on adds the `display-idx39` host patch automatically across all boot GPU generations. Cold power cycle after toggling console output.
- **Guests:** Use stock R580 or R620 vGPU guest drivers matching the host release and run the [guest tools](vms.md). Ampere-only guests skip unnecessary offload overrides and binary patches automatically.
- <a id="known-limits"></a>**Legacy fallback limit:** With `--ari off` (or if booter firmware is absent), `--vfs` above 4 is refused because the card decodes PCI functions `0..7` only.

## Screenshots

<table>
  <tr>
    <td width="33%"><a href="images/ampere/proxmox-host.png"><img src="images/ampere/proxmox-host.png" width="100%" alt="Proxmox VE host with two Ampere cards and three active 4Q vGPUs"></a></td>
    <td width="33%"><a href="images/ampere/debian-guest.png"><img src="images/ampere/debian-guest.png" width="100%" alt="Debian 12 guest showing RTXA6000-4Q in nvidia-smi"></a></td>
    <td width="33%"><a href="images/ampere/windows11-guest.jpg"><img src="images/ampere/windows11-guest.jpg" width="100%" alt="Windows 11 guest showing RTXA6000-4Q in GPU-Z and NVIDIA Control Panel"></a></td>
  </tr>
  <tr>
    <td>Proxmox VE host: two Ampere GPUs running three 4 GiB vGPU VMs</td>
    <td>Debian 12 guest: `RTXA6000-4Q` running CUDA</td>
    <td>Windows 11 guest: `RTXA6000-4Q` in Settings, Control Panel, and GPU-Z</td>
  </tr>
</table>
