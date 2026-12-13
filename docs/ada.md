# Ada support

Details, VRAM placement modes, vGPU profiles, and screenshots for NVIDIA Ada Lovelace GPUs (GeForce RTX 40 series, RTX 2000-4500 Ada, and Ada laptops).

## Contents

- [At a glance](#at-a-glance)
- [vGPU types](#vgpu-types)
- [VM video memory](#vm-video-memory)
- [Host and guest notes](#host-and-guest-notes)
- [Screenshots](#screenshots)

## At a glance

| Item | Value |
|---|---|
| **Presented as** | RTX 6000 Ada (`10de:26b1`) |
| **PCI ID range** | `10de:2600` to `10de:28ff` ([Supported cards](devices.md)) |
| **VFs per card** | Up to 32 RM VFs with ARI active (`vf-count-cfg` + `geforce_sriov.ko`), bounded by VRAM and BAR space. Falls back to 1 to 4 VFs in legacy non-ARI mode (`--ari off` or without booter firmware) |
| **PCI capabilities** | SR-IOV (`0xBCC`), ARI (`0xC14`), and VF BAR1 sizing are enabled via local booter firmware in `/lib/firmware/geforce-sriov/booter/` (default `--ari on`). MSI-X (`0xC8`, hide bit `0x41C` bit 29) is relinked before rescan |
| **VF Resizable BAR** | `64 MiB` to `32 GiB` per VF (`--vf-bar1 auto` default) |
| **Tensor FP32 rate** | Default ON (`--tensor-fp32 on`, `tensor_fp32=on`): pre-driver 2x FP32-accumulate Tensor Core rate via `0x0082381c`/`0x00823820`, surviving PF FLR across host and all vGPU VMs with zero RM edits |
| **Host driver** | Any R580 (`580.x`) or R620 (`620.x`) proprietary vGPU host driver in CPU-RM mode (`NVreg_EnableGpuFirmware=0`) |
| **Guest setting** | `RMSetVgpuGspPluginOffloadMode=0` (Ada-only Linux guests omit the Blackwell-only `Rm4598628` dword; applied automatically by guest tools) |

```mermaid
flowchart LR
    C["Ada GPU"] -->|"ARI booter init<br/>+ geforce_sriov.ko"| SR["Standard SR-IOV + ARI + MSI-X"]
    SR -->|"libgeforce_sriov.so"| ID["RTX 6000 Ada (10de:26b1)"]
    ID --> VF["Up to 32 VFs via ARI<br/>(4 in legacy mode)"] --> VM["Linux / Windows VMs"]
```

## vGPU types

Ada cards expose RTX 6000 Ada profiles scaled to your card's physical VRAM (run `geforce-sriov vm types` to see the exact list). Q-series profiles:

| Type ID | Profile | VRAM | Example fit on 12 GB / 16 GB card |
|---:|---|---:|---|
| `941` | `RTX6000-Ada-1Q` | 1 GiB | up to 12 / up to 16 (capped by configured `--vfs`) |
| `942` | `RTX6000-Ada-2Q` | 2 GiB | up to 6 / up to 8 |
| `943` | `RTX6000-Ada-3Q` | 3 GiB | up to 4 (12 GB default) / up to 5 |
| `944` | `RTX6000-Ada-4Q` | 4 GiB | up to 3 / up to 4 (16 GB default) |
| `945` | `RTX6000-Ada-6Q` | 6 GiB | up to 2 / up to 2 |
| `946` | `RTX6000-Ada-8Q` | 8 GiB | 1 / up to 2 |
| `947` | `RTX6000-Ada-12Q` | 12 GiB | 1 / 1 |
| `948` | `RTX6000-Ada-16Q` | 16 GiB | - / 1 |
| `949` | `RTX6000-Ada-24Q` | 24 GiB | 24 GB cards (RTX 4090 / 4090 D) |

## VM video memory

Every patched `nvidia.ko` applies both `ada-slot` and `ada-placement` by default, so Ada and Blackwell VMs allocate dynamic contiguous free VRAM when each VM starts (like Ampere). This allows host display or host CUDA to share the GPU without colliding with fixed VM slots, and adding cards of another generation never requires rebuilding `nvidia.ko`.

```text
Dynamic placement:
  starts:  [####........####]   one contiguous free block large enough
  refused: [##....####....##]   same total free VRAM, split into two blocks
```

- If a VM fails to start with `Failed to alloc guest FB memory` on a shared Ada card, close host GPU apps (or temporarily stop `display-manager`), start the VM, then resume host apps.

## Host and guest notes

- **ARI >4 VFs and booter firmware:** With `--ari on` (default), `/lib/firmware/geforce-sriov/booter/` is populated from `--booter-source`, `--nvkms-source`, a local copy in `/var/lib/geforce-sriov/inputs/`, or the pinned `610.43.03` MIT/GPL `open-gpu-kernel-modules` source downloaded over HTTPS when `--download on` is active, verified against pinned SHA-256 digests, and never bundled in the repository. Once active, `vf-count-cfg` reads each PF's own PCI config space instead of clamping to 4 VFs, allowing up to 32 RM VFs on Ada. If booter firmware is absent or `--ari off` is set, Ada falls back cleanly to legacy 4-VF mode.
- **VF Resizable BAR, two-tier PF BAR1 resize, live migration, and mixed sizes:** VF ReBAR (`64 MiB` to `32 GiB`, `--vf-bar1 auto`), live migration (`--live-migration on`), and mixed-size vGPUs (`--vf-types`) all work on Ada. For host PF BAR1, `activate` runs a runtime-derived two-tier resize before `nvidia.ko` binds: a strict no-op when PF BAR1 already covers live VRAM, Tier 1 native `resource1_resize` for ReBAR-capable cards left at 256 MiB, and Tier 2 `S1`-`S6`-gated `0x610` override for early 256 MiB vBIOS or VRAM-modded Ada cards (such as 48 GB RTX 4090) after verifying multi-hop 64-bit prefetchable bridge-window headroom.
- **Full-rate 2x FP32-accumulate Tensor Cores:** Enabled by default (`--tensor-fp32 on`, `tensor_fp32=on`). When the 4-slot booter PLM permission update opens `0x00823804`, `activate` writes SM Speed-Select registers `0x0082381c` and `0x00823820` before `nvidia.ko` loads; the setting survives PF FLR and applies to both the host and all vGPU VMs with zero RM edits. Opt out with `--tensor-fp32 off`.
- **Compute partitioning (no MIG):** Ada is a single-GR architecture and does not use `--mig`. Use CUDA MPS or CUDA Green Contexts for bare-metal compute partitioning.
- **Host display:** Enabling `--host-display=console` or `desktop` always includes the `display-idx39` patch; without it, an Ada display never initializes under the vGPU host driver.
- **32-bit guest CUDA/OpenCL:** Works on Ada Linux and Windows guests once guest tools have run.
- **Known Xorg exit quirk:** Host Xorg can occasionally segfault in `libGLX_nvidia.so.0` when shutting down the X server; active desktop sessions are unaffected.
- **Legacy fallback limit:** With `--ari off` (or if booter firmware is absent), `--vfs` above 4 is refused because the card decodes PCI functions `0..7` only.

## Screenshots

<table>
  <tr>
    <td width="33%"><a href="images/ada/proxmox-host.png"><img src="images/ada/proxmox-host.png" width="100%" alt="Proxmox VE host showing two active vGPU processes on an Ada card"></a></td>
    <td width="33%"><a href="images/ada/debian-guest.png"><img src="images/ada/debian-guest.png" width="100%" alt="Debian 12 guest showing RTX6000-Ada-2Q in nvidia-smi"></a></td>
    <td width="33%"><a href="images/ada/windows11-guest.jpeg"><img src="images/ada/windows11-guest.jpeg" width="100%" alt="Windows 11 guest showing RTX 6000 Ada-2Q in GPU-Z and NVIDIA Control Panel"></a></td>
  </tr>
  <tr>
    <td>Proxmox VE host: two active vGPU VMs on an Ada card</td>
    <td>Debian 12 guest: `RTX6000-Ada-2Q` (2 GiB)</td>
    <td>Windows 11 guest: `RTX 6000 Ada-2Q` in Settings, Control Panel, and GPU-Z</td>
  </tr>
</table>
