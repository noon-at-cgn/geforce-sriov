# Configuration and CLI

Reference for `/etc/geforce-sriov/config`, all `geforce-sriov` commands, `setup` flags, schedulers, FPS cap, and systemd units.

## Contents

- [CLI commands and exit codes](#cli-commands-and-exit-codes)
- [Setup flags](#setup-flags)
- [Configuration file](#configuration-file)
- [VF counts, types, and mixed sizes](#vf-counts-types-and-mixed-sizes)
- [VF Resizable BAR, live migration, and datacenter features](#vf-resizable-bar-live-migration-and-datacenter-features)
- [Schedulers and FPS cap](#schedulers-and-fps-cap)
- [Mechanisms per GPU](#mechanisms-per-gpu)
- [Systemd units and modprobe files](#systemd-units-and-modprobe-files)

## CLI commands and exit codes

All host, VM, rebuild, and patch operations live in one static Go binary: `geforce-sriov`. `make install` also creates the `gsriov` symlink (and `gs` when no existing `gs` binary such as Ghostscript is present).

### Main commands (`geforce-sriov --help`)

| Command | Root? | What it does |
|---|---|---|
| `geforce-sriov setup [opts]` | Yes | Interactive wizard or non-interactive host configuration and driver build |
| `geforce-sriov status [-v] [--windows-vm ID] [--gpu ADDR]` | Optional | Short host/GPU/VF status (warns on stale `nvidia.ko` patch specs; `-v` adds patch rows, per-card mechanism states, multi-line modprobe files, full checks) |
| `geforce-sriov check [--gpu ADDR] [--daemon-ready]` | Optional | Read-only readiness check before starting VMs (including stale patch-spec and CHID checks) |
| `geforce-sriov activate [opts]` | Yes | Load PCI helper/driver, enable VFs, configure types, VF BAR1, FPS cap, scheduler, display |
| `geforce-sriov rebuild [--all \| --kernel REL] [--force] [--dry-run]` | Yes | Rebuild patched `nvidia.ko` for the running kernel, a named kernel, or all installed kernels with headers |
| `geforce-sriov vm <list\|check\|attach\|detach\|iso\|types\|prepare-libvirt>` | Varies | Manage VM VF attachments, vGPU types, libvirt prepare hook, and guest-tools ISOs ([VMs](vms.md)) |
| `geforce-sriov unraid <install\|build\|sync\|boot\|import\|status>` | Yes | Manage native Unraid OS installs, Docker module builds, and USB flash persistence ([Unraid OS](unraid.md)) |
| `geforce-sriov report [--out FILE] [--windows-vm ID] [--probe-guests \| --no-guest-probe]` | Recommended | Sanitized diagnostic block for bug and compatibility reports |
| `geforce-sriov devices [--supported]` | No | List installed NVIDIA GPUs (`--supported` prints the 217-GPU catalog and generation ID ranges) |
| `geforce-sriov uninstall [--unload [--stop-display-manager]] [--dry-run]` | Yes | Restore stock driver/plugin and remove geforce-sriov |

### Advanced commands (`geforce-sriov --help-all`)

| Command | Root? | What it does |
|---|---|---|
| `geforce-sriov livepatch [--load-driver] [--dry-run]` | Yes | Load the `geforce_sriov` PCI bus-ops helper (`pci_bus_set_ops()`, no `CONFIG_LIVEPATCH`; with `--load-driver`, syncs `geforce-sriov-registry.conf` and runs boot auto-rebuild guard first) |
| `geforce-sriov retype [VF_ADDR]` (alias: `capkeeper`) | Yes | Reset one idle VF or run the Proxmox/libvirt FRL and VF-BAR1 `vgpu_params` capkeeper |
| `geforce-sriov patch <inspect\|apply\|revert\|ada\|p2p\|abi-check>` | No | Standalone ELF binary patcher and module ABI verifier ([Technical reference](technical-reference.md)) |
| `geforce-sriov version` (`--version`, `-V`) | No | Print installed version |

Global read-only inspection flags: `--sysfs-root PATH`, `--root-dir PATH`. Override config path with `GEFORCE_SRIOV_CONFIG=/path/to/config` (ignored by boot units).

### Exit codes

| Code | Meaning |
|---|---|
| `0` | Success / host ready (`status` returns `0` even with warnings, `2` on usage error, and `3` on config error) |
| `1` | Failure or not ready (`check` not ready or runtime error) |
| `2` | Invalid command or CLI flag usage |
| `3` | Refused before changing anything (precondition failed, config error, non-TTY without `--yes`) |
| `4` | Busy (another `geforce-sriov` process holds `/run/geforce-sriov/lock`) |
| `5` | Activation lock set or cold power cycle required ([Recovery](recovery.md)) |

## Setup flags

Run `sudo geforce-sriov setup` again at any time to change settings, switch driver versions, or add/remove GPUs. Relative paths work for `--bundle`, `--nvkms-source`, and `--booter-source`.

| Flag | Values | Purpose |
|---|---|---|
| `--bundle PATH` | `.zip` or folder | NVIDIA vGPU software download (auto-searched in `.`, `~`, `~/Downloads`) |
| `--nvkms-source PATH` | `.tar.gz` or folder | Local `open-gpu-kernel-modules` source (for `--host-display=console\|desktop`) |
| `--booter-source PATH` | `.tar.xz`/`.tar.gz` or folder | Local pinned `610.43.03` booter source tarball or folder for Ampere/Ada ARI firmware |
| `--proxy URL` | HTTP/HTTPS URL | Explicit proxy URL for source and booter downloads (overrides environment proxy) |
| `--gpu ADDR` | `0000:bb:ss.0` (repeatable or comma-separated) | Select specific GPU(s) instead of all detected GPUs |
| `--vfs N\|ADDR=N` | `1..32` | VF count globally or per GPU (up to 32 on Blackwell and ARI-enabled Ada/Ampere; 16 native on ARI-enabled Ampere; 4 in legacy non-ARI mode) |
| `--type ID\|ADDR=ID\|default` | Type ID or `default` | vGPU type globally or per GPU (`ADDR=default` restores auto choice) |
| `--vf-types ADDR=ID,ID,...` | Comma-separated IDs or `ADDR=default` | Mixed vGPU type IDs per VF on one GPU |
| `--scheduler P\|ADDR=P\|default` | `best-effort`, `equal-share`, `fixed-share` | Scheduler globally or per GPU (`ADDR=default` follows global setting) |
| `--fps-cap M\|ADDR=M` | `off` (default under `best-effort`) or `default` | Frame-rate cap under `best-effort` (caps all D3D/Vulkan/OpenGL/compositor rendering; bare `default\|off` applies to all selected GPUs) |
| `--host-display MODE` | `off` (default), `console`, or `desktop` | `off` = headless; `console` = TTY/KMS on boot GPU; `desktop` = console + host X11/Wayland/Vulkan libs (auto-enables `--host-cuda=on` unless `--host-cuda=off` or mixed `vf_types` is set) |
| `--host-display-gpu ADDR\|auto` | `auto` (default) or `0000:bb:ss.0` | Explicit NVIDIA display GPU PCI address(es) for hybrid iGPU+dGPU PRIME or multi-GPU display hosts |
| `--host-fbdev MODE` | `auto` (default), `on`, or `off` | `nvidia_drm` `fbdev` parameter (`auto` sets `1` for `console` and `0` for `desktop`) |
| `--host-cuda on\|off` | `on` (when `--host-display=desktop`) or `off` | Build `nvidia-uvm` and install host CUDA/NVENC/NVDEC libraries (orthogonal to `--host-display`) |
| `--ari on\|off` | `on` (default) or `off` | PCIe ARI 8-bit function routing for >4 VFs on Ada and Ampere (`off` forces legacy 4-VF mode) |
| `--vf-bar1 MODE\|ADDR=MODE` | `auto` (default), `off`, or `64m..32g` | Zero-patch VF Resizable BAR aperture globally or per GPU (`ADDR=default` clears per-card override) |
| `--live-migration on\|off` | `on` (default) or `off` | vGPU live migration and checkpoint/resume (`off` sets `RmEnableKvmVgpuMigration=0`) |
| `--p2p off\|on\|cross` | `on` (default on multi-GPU R580+/R620+), `cross`, or `off` | Host Type 2 BAR1 peer-to-peer on multi-GPU R580+/R620+ hosts (`on` = same-gen; `cross` = cross-gen + host `libcuda` patch with backup; both explicit CUDA P2P `cuMemcpyPeer` and UVM Managed Memory BAR1 P2P work on R580 and R620+) |
| `--dc-unlocks on\|off` | `on` (default) or `off` | Bare-metal datacenter and workstation features (GPUDirect RDMA/GDS/GDRCopy plus optional `nvidia-peermem.ko` when IB/RDMA headers are present, unlimited NVENC, NVML `-ac`, Quadro brand, bare-metal host Workstation OpenGL caps, Blackwell outbound atomics, and Blackwell PCIe completion timeout widening) |
| `--tensor-fp32 on\|off` | `on` (default) or `off` | Pre-driver 2x FP32-accumulate Tensor Core rate on Ampere (`GA10x`) and Ada (`AD10x`), surviving PF FLR across host and all vGPU VMs with zero RM edits (no effect on Blackwell) |
| `--mig on\|off` | `on` (default on R620+ Blackwell) or `off` | Blackwell Universal MIG (`GB202..GB207`, R620+ only; zero MIG rows on R580 or Ampere/Ada) |
| `--openc-scheduler on\|off` | `off` (default) or `on` | Select CPU-RM scheduler fix: `off` = zero-timer binary patch; `on` = open-C handler (`cprm-nostall-nvc.patch`) |
| `--guest-tools on\|off` | `on` (default) or `off` | Build and install the combined guest-tools ISO |
| `--storage NAME` | Proxmox storage ID (default `local`) | Target Proxmox ISO storage for guest-tools ISO |
| `--download on\|off` | `on` (default) or `off` | Allow downloading matching `open-gpu-kernel-modules` and pinned `610.43.03` booter firmware sources over HTTPS |
| `--mechanisms ADDR=MECHS` | `livepatch,identity,vfcount` or `none` | Force per-card mechanisms even when hardware skips them |
| `-y`, `--yes` | flag | Run non-interactively (required when stdin is not a terminal) |
| `--dry-run` | flag | Print the plan (including `/etc/modprobe.d/geforce-sriov-registry.conf` preview and warnings) without changing the host |
| `--accept-nvidia-license` | flag | Accept NVIDIA's driver license non-interactively |
| `--skip-driver` | flag | Update config, units, and activation without rebuilding the host driver |
| `--stop-display-manager` | flag | Stop `display-manager.service` during driver install/activation |
| `--force` | flag | Allow non-admitted future driver majors or override non-fatal checks |

## Configuration file

`/etc/geforce-sriov/config` uses strict `key=value` lines (max 64 KiB, 512 keys, no duplicate keys) shared by the Go CLI and the C identity hook. Both parsers trim leading and trailing horizontal whitespace (spaces and tabs), allow horizontal whitespace around `=`, accept trailing `\r` (CRLF), ignore empty lines and full-line or inline `#` comments, and reject whitespace inside keys or values as well as control characters (`\v`, `\f`, `\0`, or embedded `\r`). The Go CLI normalizes whitespace on write and warns on unknown keys.

| Key | Default | Values & meaning |
|---|---|---|
| `bdfs` | *(required)* | Comma-separated PF addresses (`0000:01:00.0,0000:02:00.0`, max 32) |
| `vfs` / `vfs.<BDF>` | `4` (or max that fits VRAM) | VF count `1..32` globally or per GPU (`vfs.<BDF>` wins) |
| `type` / `type.<BDF>` | auto (largest Q type fitting all VFs) | vGPU type ID globally or per GPU |
| `vf_types.<BDF>` | *(unset)* | Per-VF mixed type IDs, e.g. `vf_types.0000:01:00.0=1519,1519,1521,1521` |
| `scheduler` / `scheduler.<BDF>` | `best-effort` | `best-effort`, `equal-share`, or `fixed-share` |
| `frame_rate_cap` / `frame_rate_cap.<BDF>` | `off` (under `best-effort`) | `off` (default under `best-effort`, uncapped) or `default` (60 FPS Q/A, 45 FPS B across D3D/Vulkan/OpenGL/compositor) |
| `host_display` | `off` | `off` (headless), `console` (boot GPU TTY/KMS), or `desktop` (console + X11/Wayland/Vulkan libs) |
| `host_display_gpu` | `auto` | Optional comma-separated NVIDIA display GPU PF BDF(s) for hybrid iGPU+dGPU or multi-GPU display hosts |
| `host_fbdev` | `auto` | `auto` (`console` = `fbdev=1`, `desktop` = `fbdev=0`), `on` (`fbdev=1`), or `off` (`fbdev=0`) |
| `host_cuda` | `off` (`on` on fresh `desktop`) | `on` or `off` (builds `nvidia-uvm`, installs CUDA/NVENC/NVDEC; works with any `host_display` mode) |
| `ari` | `on` | `on` or `off` (PCIe ARI 8-bit function routing for >4 VFs on Ada/Ampere; native on Blackwell) |
| `vf_bar1` / `vf_bar1.<BDF>` | `auto` | `auto` (sizes VF BAR1 up to root-port budget and sets `override_bar1_size=1`), `off` (stock 256M), or power-of-two `64m..32g` |
| `live_migration` | `on` | `on` or `off` (vGPU live migration; `off` writes `RmEnableKvmVgpuMigration=0`) |
| `p2p` | `on` | `on` (same-gen Type 2 BAR1 P2P on multi-GPU R580+/R620+), `cross` (cross-gen BAR1 P2P + host `libcuda` patch on multi-GPU R580+/R620+), or `off`; both explicit CUDA P2P and UVM Managed Memory BAR1 P2P work on R580 and R620+ |
| `dc_unlocks` | `on` | `on` or `off` (datacenter and workstation RM features: RDMA/GDS/GDRCopy + optional `nvidia-peermem.ko`, unlimited NVENC, NVML `-ac`, Quadro brand, bare-metal Workstation OpenGL caps, Blackwell atomics, and Blackwell PCIe completion timeout widening) |
| `tensor_fp32` | `on` | `on` or `off` (Ampere `GA10x` / Ada `AD10x` pre-driver 2x FP32-accumulate Tensor Core rate via `0x0082381c`/`0x00823820`; survives PF FLR across host and all vGPU VMs; no effect on Blackwell) |
| `mig` | `on` | `on` or `off` (Blackwell `GB202..GB207` Universal MIG on R620+; zero MIG rows on R580 or Ampere/Ada) |
| `openc_scheduler` | `off` | `off` (default zero-timer binary `scheduler` / `nopmudis` patch in `nv-kernel.o_binary`) or `on` (opt-in open-C `cprm-nostall-nvc.patch` handler via `--openc-scheduler on`) |
| `msix` | `on` | `on` or `off` (Ampere/Ada hidden MSI-X reveal; no effect on Blackwell) |
| `force.<BDF>` | *(unset)* | Comma-separated mechanism overrides: `livepatch`, `identity`, `vfcount` |
| `guest_tools` | `on` | `on` or `off` (install/auto-mount guest-tools ISO) |
| `guest_tools_storage` | `local` | Proxmox ISO storage name |
| `sriov_manage` | *(unset; native sysfs)* | Optional override path to NVIDIA's SR-IOV enable helper (`activate` enables VFs natively via sysfs unless set) |

> [!NOTE]
> Laptop D3cold protection is applied automatically by `activate` for listed laptops without requiring a config flag (`d3cold=off` can still force it for unlisted laptops).

## VF counts, types, and mixed sizes

### VF count limits

Each GPU's usable VF count is the minimum of:

1. **Architecture limit:** Up to 32 VFs on Blackwell (native ARI), up to 32 RM VFs on Ada with ARI enabled, and up to 16 native VFs on Ampere with ARI enabled (up to 32 with `geforce_sriov.ko`). With `--ari off` (or if Ada/Ampere booter firmware is unavailable), Ampere and Ada fall back to 4 VFs (functions `4..7`).
2. **VRAM limit:** Never more VFs than the card's VRAM can hold of its smallest offered vGPU type (or its configured type), so all VFs can run simultaneously.
3. **PCIe topology and BAR window:** Free bus functions behind the root port and available MMIO window above the card. `geforce-sriov status` reports which limit applies.

> [!NOTE]
> Changing `vfs` takes effect on the next reboot. On Blackwell, and on ARI-enabled Ada and Ampere cards using `vf-count-cfg`, changing the VF count updates `geforce_sriov.ko` parameters without rebuilding `nvidia.ko`. Ampere hosts requesting 16 or fewer VFs with ARI active need no `geforce_sriov.ko` helper module at all.

### Scaled vGPU type table

NVIDIA's stock `vgpuConfig.xml` assumes 48 GB (RTX A6000 / RTX 6000 Ada) or 96 GB (RTX PRO 6000 Blackwell) cards. `geforce-sriov` generates a VRAM-scaled copy at `/var/lib/geforce-sriov/vgpuConfig.xml` that drops profiles larger than your card's VRAM, adds odd-VRAM 1:1 anchors (`10G`, `20G`, `32G`, `48G`, `64G`, `96G`), scales non-MIG instance counts to fit, and emits scaled Blackwell Universal MIG (`+gfx`) profiles with `maxInstancePerGI=1` anchors per GI tier so `creatable_vgpu_types` populates cleanly when `-mig 1` is active. Run `geforce-sriov vm types` to see the exact list for your GPUs.

### Mixed sizes

Assign different vGPU profiles to individual VFs on one card across Ampere, Ada, and Blackwell, including odd-VRAM cards (`10G`, `20G`, `32G`, `48G`, `64G`, `96G`):

```sh
sudo geforce-sriov setup --vf-types 0000:01:00.0=1519,1519,1521,1521
```

`activate` solves heterogeneous placement slots automatically, assigns profiles in descending profile-size order, and switches NVIDIA's `-shm 0` / `-shm 1` heterogeneous mode safely only while zero VFs hold a type. Clear mixed sizes with `--vf-types <BDF>=default`.

Mixed-size mode is refused when combined with any of the following:
- `host_cuda=on` (host CUDA allocates CHID 0 and collides with mixed-size placement 0).
- `host_display=console` or `desktop` on the same boot GPU (same CHID 0 collision; on a multi-GPU host, another VM-only GPU can still use `vf_types`).
- `scheduler=fixed-share` (NVIDIA R580 and R620 forbid `fixed-share` in heterogeneous mode; use `best-effort` or `equal-share`).

> [!NOTE]
> **Full-capacity power-of-2 profiles and host CHID reservation (Ampere, Ada, and Blackwell):** Exact-divisor profiles that fill 100% of a card's runlist slots (such as `1x16Q`, `2x8Q`, `4x4Q`, or `8x2Q`) and mixed-size `placementId=0` layouts leave zero spare channel IDs (`CHID`) on `GR0` and async `CE` runlists. For managed headless vGPU PFs (`host_display=off` and `host_cuda=off`) and mixed-size cards across Ampere, Ada, and Blackwell, `geforce-sriov` writes per-device `RmRcWatchdog=0;RMDisableScrubOnFree=1` in `/etc/modprobe.d/geforce-sriov-registry.conf` so host RM does not occupy `CHID 0`. When `host_display!=off` or `host_cuda=on` shares the same GPU, RC watchdog and VRAM scrub-on-free stay enabled, so leave 1 VF unused or pick a non-power-of-2 profile if the final VM fails with `NV_ERR_NO_MEMORY (0x51)` (`Failed to reserve channel using placementID`).

## VF Resizable BAR, live migration, and datacenter features

Workstation and datacenter features default ON with opt-out flags, while consumer host features (`--host-display`, `--host-cuda`) default OFF:

- **Zero-patch VF Resizable BAR (`--vf-bar1 auto|off|<size>`) and two-tier host PF BAR1 resize:** VF BAR1 defaults to `auto`, sizing each VF from `64 MiB` to `16 GiB` on Blackwell (PCIe extended capability `0x0024`) and `64 MiB` to `32 GiB` on Ada and Ampere, applying `override_bar1_size=1` automatically across VM stop/start cycles via `nvidia_vgpu_vfio` `default_vgpu_params` (with `geforce-sriov-retype.path` installed only when explicit VF types are configured). Set `--vf-bar1 off` to keep NVIDIA's stock 256 MiB VF BAR1. For 16 GiB+ VF BAR1 or multi-vGPU VMs, see the OVMF `X-PciMmio64Mb` note in [VMs and guests](vms.md#vf-resizable-bar). For host PF BAR1, `activate` runs a runtime-derived two-tier resize before `nvidia.ko` binds (strict no-op when BAR1 already covers live VRAM; Tier 1 native `resource1_resize`; Tier 2 `S1`-`S6`-gated `0x610` on Ampere and Ada for early 256 MiB vBIOS or VRAM-modded cards, with multi-hop 64-bit prefetchable bridge-window verification).
- **vGPU live migration (`--live-migration on|off`):** Defaults to `on` across Ampere, Ada, and Blackwell with native hardware VAB pre-copy. Opt out with `--live-migration off` (writes `RmEnableKvmVgpuMigration=0`). See [Live migration and checkpointing](vms.md#live-migration-and-checkpointing).
- **Datacenter and workstation features (`--dc-unlocks on|off`):** Defaults to `on`, enabling GPUDirect RDMA/GDS/GDRCopy (with automatic standalone `nvidia-peermem.ko` build when source and InfiniBand/RDMA headers are present), unlimited concurrent NVENC sessions (>8), NVML applications clocks (`-ac`), Quadro brand capability, bare-metal host Workstation OpenGL caps (`dc-gr-ws-caps`, `MAXCLIPS=8`), Blackwell PCIe outbound atomics (`dc-bw-atomics`), and Blackwell PCIe completion timeout widening (`dc-bw-cto`, `260-900 ms` on `580.178+` and `R620+`). Opt out with `--dc-unlocks off`. See [Datacenter and workstation features](host.md#datacenter-and-workstation-features).
- **Full-rate 2x FP32-accumulate Tensor Cores (`--tensor-fp32 on|off`):** Defaults to `on` on Ampere (`GA10x`) and Ada (`AD10x`), enabling full-rate FP32-accumulate Tensor Core throughput before `nvidia.ko` loads. The register writes survive PF FLR and apply to both the host and every vGPU VM with zero RM edits. Opt out with `--tensor-fp32 off` (`tensor_fp32=off`). No effect on Blackwell.
- **Host BAR1 P2P (`--p2p on|cross|off`):** Defaults to `on` on multi-GPU R580+/R620+ hosts (skipped automatically on single-GPU hosts). Both explicit CUDA P2P (`cuMemcpyPeer`) and UVM Managed Memory BAR1 P2P (`cuMemAllocManaged`, `cuMemAdvise`, `cuMemPrefetchAsync`) work on R580 and R620+. Opt out with `--p2p off`. See [Host GPU-to-GPU P2P](host.md#host-gpu-to-gpu-p2p).
- **Blackwell Universal MIG (`--mig on|off`):** Defaults to `on` on R620+ hosts with a selected Blackwell GPU (`GB202..GB207`), applying 256 bytes across 11 rows (`M1`-`M4`, `M5v2`, `M6` `mig-swizzid-skip`, `M7` `mig-smc-devid`, `M8` `mig-gi-create`/`mig-gi-delete`, `M9` `mig-vf-gi-fallback`, and `M10` `mig-rollback-status`) for resetless `-mig 1`/`-mig 0` toggling, CPU-RM MIG vGPU VF creation, and stock unmodified guest MIG GI/CI resolution alongside VRAM-scaled Universal MIG profiles in `vgpuConfig.xml`. Opt out with `--mig off` (`mig=off`); skipped on R580. Ampere and Ada are single-GR architectures and receive zero MIG patches; use CUDA MPS or CUDA Green Contexts for compute partitioning on those GPUs.

## Schedulers and FPS cap

| Scheduler | How GPU time is shared | FPS cap | Host display / CUDA allowed? |
|---|---|---|---|
| `best-effort` (default) | Idle time goes to busy VMs; one VM can use 100% | `off` (default, uncapped) or `default` (60 FPS Q/A, 45 FPS B) | Yes |
| `equal-share` | Equal time slice across running VMs | Always off | No (VMs only) |
| `fixed-share` | Fixed slice based on vGPU profile size | Always off | No (VMs only) |

Examples:

```sh
# Re-enable NVIDIA's 60 FPS cap (45 FPS on B profiles) on all best-effort GPUs
sudo geforce-sriov setup --fps-cap=default

# Keep all other GPUs uncapped (default) while capping one GPU
sudo geforce-sriov setup --fps-cap=0000:01:00.0=default

# Explicitly remove an inherited cap on one GPU
sudo geforce-sriov setup --fps-cap=0000:01:00.0=off

# Use equal-share on a VM-only second GPU
sudo geforce-sriov setup --scheduler 0000:02:00.0=equal-share
```

Non-default schedulers are written via NVIDIA's `RmPVMRL` registry key in `/etc/modprobe.d/geforce-sriov-registry.conf`. Host display and host CUDA require `best-effort` on that GPU.

## Mechanisms per GPU

`geforce-sriov` probes each GPU's real hardware capabilities and skips mechanisms a card does not need:

| Mechanism | Automatically applied when | Skipped when |
|---|---|---|
| `livepatch` | Legacy non-ARI Ampere/Ada card hides SR-IOV/ARI/MSI-X from standard PCI chain | Card exposes SR-IOV in its standard PCI capability chain (Blackwell, Pro cards, or ARI-enabled Ampere/Ada) |
| `identity` | Card's PCI device ID differs from its generation's vGPU target | Card already has its generation's vGPU target PCI ID |
| `vfcount` | Standard-chain SR-IOV card (Blackwell, ARI-enabled Ada, or ARI-enabled Ampere >16 VFs) reports fewer `TotalVFs` than requested | Hardware `TotalVFs` already meets or exceeds requested VF count (for example Ampere `<= 16` VFs with ARI active) |

Run `geforce-sriov status --verbose` to see each mechanism (`active`, `not needed`, or `active - forced by force.<BDF>=<mech>`) per GPU. Override with `--mechanisms <BDF>=livepatch,identity,vfcount` (or `force.<BDF>=...` in config).

## Systemd units and modprobe files

| Unit / file | Role |
|---|---|
| `geforce-sriov-livepatch.service` | Runs `geforce-sriov livepatch` early at boot before udev (loads `geforce_sriov.ko` via `pci_bus_set_ops()` only when a selected card needs it) |
| `geforce-sriov-activate.service` | Boot phase 1 (`--before-daemons`): ARI/VF-BAR1 pre-load setup, PCI rescan, boot self-heal rebuild guard, `modprobe nvidia`, VFs enabled, scaled `vgpuConfig.xml` written |
| `geforce-sriov-activate-finish.service` | Boot phase 2 (`--after-daemons`): VF power gate, mixed-size `-shm`/placement, sysfs types, `nvidia_vgpu_vfio` `default_vgpu_params` sync (FRL + `override_bar1_size=1` + `linux_interrupt_optimization=1` + `enable_p2p_on_fractional_profile=1` on multi-GPU non-MIG P2P hosts), scheduler, host display/UVM; ordered before display greeters and `docker`, `containerd`, `podman`, `ollama`, and `nvidia-cdi-refresh` |
| `geforce-sriov-retype.path` & `.service` | Installed on Proxmox and libvirt hosts only when explicit VF types (`type=<id>` or `vf_types.<BDF>=...`) are configured: watches `/run/qemu-server` and `/run/libvirt/qemu` to restore explicit sysfs VF types (and `vgpu_params` on stock unpatched `nvidia-vgpu-vfio.ko`) when a VM stops. Default `type=auto` hosts apply per-PF `vgpu_params` automatically via `nvidia_vgpu_vfio` `default_vgpu_params` without this unit |
| `nvidia-vgpud.service.d/geforce-sriov.conf` | Sets the skip guard, `ExecStartPre=geforce-sriov check --daemon-ready`, type-table env, and `LD_PRELOAD=/usr/local/lib/geforce-sriov/libgeforce_sriov.so` (enabled whenever any selected card needs PCI identity rewriting or scaled `vgpuConfig.xml` subsystem overrides; never passed to `nvidia-vgpu-mgr`) |
| `nvidia-vgpu-mgr.service.d/geforce-sriov.conf` & `nvidia-xid-logd.service.d/geforce-sriov.conf` | Rescue-boot `ConditionKernelCommandLine=!geforce_sriov.skip` guards keeping NVIDIA daemons stopped on `geforce_sriov.skip` boots |
| `display-manager.service.d/geforce-sriov.conf` (and non-alias greeter drop-ins) | Orders `display-manager.service` and enabled non-alias greeters (`sddm`, `gdm`, `gdm3`, `lightdm`, `greetd`, `ly`, `cosmic-greeter`, `lemurs`) after activation, skips startup when `prepare-attempt` is set, and rate-limits restarts |
| `pve-guests.service.d/` & `libvirt-guests.service.d/` | Orders VM autostart after activation finishes (never blocks boot on failure) |
| `/etc/modprobe.d/geforce-sriov.conf` & `/etc/modprobe.d/geforce-sriov-*.conf` | Persists `nvidia_modeset` and `nvidia_drm` `gpu_allow`/`modeset`/`fbdev` options when host display is enabled (`geforce-sriov.conf`), sets `NVreg_EnableGpuFirmware=0` (CPU-RM), `options nvidia_vgpu_vfio default_vgpu_params=...` (per-PF `override_bar1_size=1`, `frame_rate_limiter=0`, `linux_interrupt_optimization=1`, and `enable_p2p_on_fractional_profile=1` on multi-GPU P2P hosts for non-MIG VFs, applied automatically at VF creation), `NVreg_EnableResizableBar=1` when `dc_unlocks=on` or multi-GPU P2P is active, `NVreg_RestrictProfilingToAdminUsers=0` when `host_cuda=on` or `dc_unlocks=on`, `uvm_disable_hmm=1` when `nvidia_uvm` is active, blocks early udev auto-load of `nvidia`, sets `Rm4598628=0xbf5ae9c6`, sets `RMPcieP2PType=1;RMForceStaticBar1=1` (and per-device static-BAR1 reservation when BAR1 <= VRAM) on multi-GPU R580+/R620+ P2P hosts, sets `RmEnableKvmVgpuMigration=0` when `live_migration=off`, sets `RmPVMRL` (schedulers), and sets per-device `RmRcWatchdog=0;RMDisableScrubOnFree=1` via `NVreg_RegistryDwordsPerDevice` (hoisted to global `NVreg_RegistryDwords` on all-headless rigs before reaching the Linux 1024-byte `charp` limit) for headless managed vGPU PFs and mixed-size cards |
