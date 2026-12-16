# Host options

Use the same GPU on your Linux host for a console, graphical desktop, or CUDA/NVENC while VMs run on its VFs. NVIDIA does not officially support host display or host CUDA on a vGPU card; both are optional and off by default.

## Contents

- [Host display modes](#host-display-modes)
- [Host CUDA and NVENC](#host-cuda-and-nvenc)
- [Host CUDA in a container](#host-cuda-in-a-container)
- [Datacenter and workstation features](#datacenter-and-workstation-features)
- [Host GPU-to-GPU P2P](#host-gpu-to-gpu-p2p)
- [Unselected NVIDIA GPUs](#unselected-nvidia-gpus)
- [Initramfs, Secure Boot, AppArmor, SELinux, and Distros](#initramfs-secure-boot-apparmor-selinux-and-distros)

## Host display modes

One 3-state setting controls host monitor output: `--host-display=off|console|desktop` (config key `host_display`), paired with optional `--host-display-gpu=ADDR[,ADDR...]|auto` (`host_display_gpu`) and `--host-fbdev=auto|on|off` (`host_fbdev`). By default, `host_display_gpu=auto` targets the boot display NVIDIA GPU (`boot_vga=1`), any unselected NVIDIA GPU driving a host monitor, secondary NVIDIA GPUs with connected displays under `desktop`, and the selected NVIDIA dGPU for PRIME render offload on hybrid Intel/AMD iGPU (`boot_vga=1`) + NVIDIA dGPU (`boot_vga=0`) systems while keeping headless vGPU-only cards isolated via `nvidia_drm.gpu_allow`.

| Mode | What runs on the host display GPU(s) | Extra inputs needed |
|---|---|---|
| `off` (default) | Headless. `setup` warns when a selected boot GPU is headless, and `activate` writes a pre-handoff notice to `/dev/tty0` before the local monitor blanks or freezes on startup text. Unselected NVIDIA GPUs with `boot_vga=1` or connected monitors remain active. Reach the host over SSH or the Proxmox VE web UI. | None |
| `console` | Linux text console / TTY via `nvidia-modeset` and `nvidia-drm` (KMS, `fbdev=1` under `host_fbdev=auto`). No host X11/Wayland libs. | Linux guest `.run` (from your vGPU zip) + matching `open-gpu-kernel-modules` source (auto-downloaded or `--nvkms-source`) |
| `desktop` | Console + NVIDIA Xorg, Wayland (EGL/Wayland2/GBM), GLX, Vulkan (ICD + implicit layers in `/usr/share/vulkan/`), NVENC/NVDEC (`libnvidia-encode`/`libnvcuvid`), 32-bit multilib compatibility libraries (when present), Wine/Proton NGX DLLs, and `nvidia-settings`. Defaults `--host-cuda=on` unless `--host-cuda=off` or mixed `vf_types` is set. | Same as `console` |

```sh
# Keep Linux console on the boot GPU
sudo geforce-sriov setup --host-display=console

# Full X11 / Wayland desktop on the boot GPU (auto-enables host CUDA)
sudo geforce-sriov setup --host-display=desktop

# Hybrid Intel/AMD iGPU (boot_vga=1) + NVIDIA dGPU PRIME or external monitor
sudo geforce-sriov setup --host-display=desktop --host-display-gpu=0000:01:00.0

# Opt into nvidia_drm fbdev=1 on a desktop host (default is auto: console=1, desktop=0)
sudo geforce-sriov setup --host-display=desktop --host-fbdev=on

# Switch back to headless
sudo geforce-sriov setup --host-display=off
```

### Important rules for host display

- **Power cycle or reboot on display mode change:** Switching between `off` and `console`/`desktop` on a selected boot display GPU rebuilds NVIDIA's modules; power the machine fully **off and on** afterwards (not just a reboot). Switching `fbdev` between `1` and `0` (`console` vs `desktop`, or `--host-fbdev on|off`) requires a reboot whenever `nvidia_drm` is already loaded with the opposite `fbdev` setting.
- **DRM framebuffer mode (`host_fbdev`):** Under `host_fbdev=auto` (default), `console` loads `nvidia_drm` with `modeset=1 fbdev=1` to keep the kernel text TTY active, while `desktop` loads `nvidia_drm` with `modeset=1 fbdev=0` to avoid `fbcon`/`nvkms` VT-switch hangs (text VTs remain blank when the display manager is stopped, while Xorg and Wayland remain fully GPU-accelerated). Pass `--host-fbdev=on` or `--host-fbdev=off` to override explicitly.
- **Hybrid iGPU + NVIDIA dGPU and multi-GPU X11:** On hybrid iGPU (`boot_vga=1` Intel/AMD) + NVIDIA dGPU (`boot_vga=0`) or multi-GPU display hosts, `geforce-sriov` scopes `/usr/share/X11/xorg.conf.d/nvidia-drm-outputclass.conf` cleanly (omitting `ProbeAllGpus "false"`) while kernel `nvidia_drm.gpu_allow` (persisted in `/etc/modprobe.d/geforce-sriov.conf`) keeps headless vGPU-only GPUs isolated. On Optimus laptops where external HDMI or USB-C outputs are wired to the NVIDIA dGPU (or when you want PRIME render offload), pass `--host-display=desktop` (and optionally `--host-display-gpu=<BDF>`). For headless iGPU desktops that only want host CUDA on the NVIDIA dGPU, pass `--host-display=off --host-cuda=on`.
- **Flatpak GPU applications (`FLATPAK_GL_DRIVERS`):** Flatpak reads `/sys/module/nvidia/version` (`vgpu-kvm` host version, which is not published on Flathub) and otherwise falls back to CPU `llvmpipe` rendering. Because `client-accept.patch` accepts same-major Flathub NVIDIA GL runtimes, install the closest same-major Flathub extension (for example `flatpak install flathub org.freedesktop.Platform.GL.nvidia-580-126-09` on R580 or the matching `nvidia-620-...` runtime on R620) and set `FLATPAK_GL_DRIVERS=nvidia-<major>-<minor>-<patch>` (matching the installed extension suffix) in `/etc/environment` or via `flatpak override --env=FLATPAK_GL_DRIVERS=...` so Flatpak apps (Steam, OBS Studio, Blender, browsers) use hardware OpenGL, Vulkan, and NVENC/NVDEC.
- **Host sleep and suspend with active VFs:** While SR-IOV VFs are present (`sriov_numvfs > 0`), `sriov-suspend-guard.patch` refuses host suspend and hibernate (`-EBUSY`) even when zero VMs are running because PCIe sleep resets SR-IOV state. Shut the host down instead of suspending while SR-IOV VFs are active.
- **NVENC/NVDEC without host CUDA:** `--host-display=desktop --host-cuda=off` (and mixed-size VF desktop hosts) still installs `libnvidia-encode` and `libnvcuvid` alongside `libnvidia-fbc` and `libvdpau_nvidia` so OBS Studio, Sunshine, and browser VA-API (`nvidia-vaapi-driver`) keep hardware video encode and decode.
- **Wayland greeters and display managers:** `geforce-sriov-activate-finish.service` orders before `display-manager.service`, `sddm`, `gdm`, `gdm3`, `lightdm`, `greetd`, `ly`, `cosmic-greeter`, `lemurs`, and `plymouth-quit-wait`, and `setup` installs drop-ins for every enabled non-alias greeter unit.
- **32-bit compatibility libraries (Steam / Proton):** If 32-bit multilib is not yet installed during `setup`, `geforce-sriov` warns cleanly; after enabling multilib (`dpkg --add-architecture i386 && apt install libc6:i386`, `dnf install glibc.i686`, or Arch `[multilib]` `lib32-glibc`), run `sudo geforce-sriov setup --skip-driver` to sync 32-bit libraries without rebuilding the driver.
- **Scheduler constraint:** Host display only runs under the `best-effort` scheduler (NVIDIA's default). `equal-share` and `fixed-share` starve the host display server and are refused on the boot display GPU.
- **VRAM usage:** A host desktop consumes several hundred MiB of VRAM. If a VM with a large vGPU profile fails to start with `Failed to alloc guest FB memory`, stop the desktop (`sudo systemctl stop display-manager`), start the VM, then restart the desktop, or pick a smaller profile.
- **Dynamic VRAM placement:** Every patched `nvidia.ko` includes the `ada-placement` patch by default so Ada and Blackwell VMs allocate from contiguous free VRAM instead of colliding with host display or host CUDA reservations ([Ada support](ada.md#vm-video-memory)).
- **Existing files:** Any distro package file in the path of NVIDIA's host libraries is diverted via `dpkg-divert` (or backed up to `/var/lib/geforce-sriov/backup/`) and restored when you turn the feature off or uninstall.
- **Display manager during activation:** If a graphical session holds the GPU, `setup` and `activate` prompt to stop it (or pass `--stop-display-manager`).

## Host CUDA and NVENC

`host_cuda` is independent of `host_display` and works on headless (`off`), `console`, and `desktop` hosts alike:

```sh
sudo geforce-sriov setup --host-cuda=on
```

What `--host-cuda=on` installs (from the Linux guest `.run` inside your vGPU zip):

- Builds and loads `nvidia-uvm.ko` (with `uvm_disable_hmm=1` and `NVreg_RestrictProfilingToAdminUsers=0` configured automatically so non-root profiling tools can access GPU performance counters).
- Installs CUDA (`libcuda`), NVENC (`libnvidia-encode`), NVDEC (`libnvcuvid`), OptiX (`libnvoptix`, `libnvidia-rtcore`, `nvoptix.bin`), OpenCL (`libnvidia-opencl`), and the CUDA utilities `nvidia-cuda-mps-control`, `nvidia-cuda-mps-server`, and `nvidia-persistenced` (left stopped).
- Supports H.264 and HEVC encode/decode on Ada and Blackwell, plus AV1 encode/decode on Blackwell.
- Applies the `client_accept` source patch so the vGPU host kernel module accepts the matching Linux companion user-space libraries.

Notes:
- Host CUDA runs on GPUs using `best-effort`. GPUs set to `equal-share` or `fixed-share` serve VMs only.
- On NVIDIA's vGPU host driver, `nvidia-smi` lists vGPU VM processes (not host CUDA PIDs), though host allocations still appear in `memory.used`.
- Turn off anytime with `sudo geforce-sriov setup --host-cuda=off` (rebuilds without `nvidia-uvm` and restores diverted files).

## Host CUDA in a container

Docker, Podman (via `nvidia-container-toolkit` / CDI), and LXC containers on the host can use host CUDA and NVENC:

- **Docker / Podman / CDI (`nvidia-ctk cdi generate`):** When the host vGPU driver version differs from the Linux guest package version (for example `620.70.04` host with `620.73.04` companion libraries), `geforce-sriov 0.6.4+` installs the real host libraries under `<lib>.so.<hostVer>` (matching `/proc/driver/nvidia/version`) with manifest-tracked `<lib>.so.<guestVer> -> <lib>.so.<hostVer>` compatibility symlinks, synthesizes `/usr/share/nvidia/files.d/sandboxutils-filelist.json` (merging stock `vgpu-kvm` entries with host-aligned entries for all installed companion libraries while backing up the original file for rollback), and provisions `/dev/nvidia<N>` and `/dev/nvidia-caps/nvidia-cap*` automatically via `nvidia-modprobe` before `docker`, `containerd`, `podman`, `ollama`, and `nvidia-cdi-refresh` start. Both `libnvidia-container` (`docker run --gpus all`) and `nvidia-container-toolkit >= 1.17` / `nvidia-ctk cdi generate` (`nvsandboxutils` and `nvml` modes) discover and mount host CUDA, NVENC/NVDEC, OptiX, OpenCL, Vulkan, and GL libraries out of the box.
- **LXC containers (Proxmox VE):** Pass through the GPU device nodes and install matching user-space libraries (`--no-kernel-modules`):

1. Find your card's minor number: `grep 'Device Minor' /proc/driver/nvidia/gpus/<BDF>/information`.
2. Pass the device nodes into the container:
   - Always: `/dev/nvidia<N>`, `/dev/nvidiactl`, `/dev/nvidia-uvm`, `/dev/nvidia-uvm-tools`
   - For NVENC/NVDEC (when using minor != 0): also `/dev/nvidia0`
   - For host graphics (`host_display=console|desktop` only): `/dev/nvidia-modeset`
3. Install the matching Linux companion `.run` (kept in `/var/lib/geforce-sriov/inputs/`) inside the container with `--no-kernel-modules`.

Example for a privileged Proxmox VE container (CT 200) on GPU minor `1` (R620 `620.73.04`):

```sh
pct set 200 \
  --dev0 /dev/nvidia1,mode=0666 \
  --dev1 /dev/nvidiactl,mode=0666 \
  --dev2 /dev/nvidia-uvm,mode=0666 \
  --dev3 /dev/nvidia-uvm-tools,mode=0666
pct push 200 NVIDIA-Linux-x86_64-620.73.04-grid.run /root/nvidia.run
pct exec 200 -- sh /root/nvidia.run --no-kernel-modules --silent
```

## Datacenter and workstation features

Several datacenter and workstation capabilities work on the host with zero extra patches, and `geforce-sriov` enables a small set of surgical datacenter features by default (`--dc-unlocks on`, opt out with `--dc-unlocks off`).

### Zero-patch features (always available)

- **Blackwell GPM v3:** All 15/15 NVML GPU Performance Monitoring metrics on Blackwell.
- **Management and scheduling tools:** CUDA compute modes (`nvidia-smi -c`), locked graphics and memory clocks (`-lgc` / `-lmc`), persistence mode (`-pm`), process accounting (`-am`), CUDA MPS, CUDA Green Contexts, and Windows C-series TCC/MCDM mode in guests.

### Surgical features (`--dc-unlocks on`, default)

| Capability | Details |
|---|---|
| **GPUDirect RDMA, GDS, and GDRCopy** | Enables bare-metal peer memory access for RDMA NICs, GPUDirect Storage, and GDRCopy. When `nvidia-peermem` source and Linux InfiniBand/RDMA peer-memory headers (`include/rdma/peer_mem.h` or `ib_peer_mem.h` under `KDIR` or `/usr/src/ofa_kernel`) are present, `geforce-sriov` automatically builds and installs open-source `nvidia-peermem.ko` linked against `nvidia.ko`'s `Module.symvers` (skipped cleanly on standard hosts without IB/RDMA headers). |
| **Unlimited concurrent NVENC sessions** | Removes NVIDIA's 8-session consumer NVENC/Vulkan Video cap (`dc-nvenc-unlimited`). |
| **Full CUDA P0 memory clocks** | Removes the bare-metal CUDA P2 memory downclock (`dc-cuda-p0-clocks`) while preserving idle P8 power states and thermal/power limits. |
| **NVML applications clocks** | Enables `nvidia-smi -ac` / NVML applications clocks queries and control. |
| **Quadro brand and bare-metal Workstation OpenGL caps** | Exposes Quadro brand capability (`dc-brand-quadro`) and enables bare-metal host `OBJGR` Workstation OpenGL `MAXCLIPS=8`, workstation GR cap preservation, and present pacing (`dc-gr-ws-caps`, `dc-gr-ws-caps-nocaps4`, `dc-w2-present-pace`, across all admitted R580 and R620+ builds). |
| **Blackwell PCIe outbound atomics and CTO widening** | Enables Blackwell PCIe outbound atomic operations (`dc-bw-atomics`) and widens PCIe completion timeout to `260-900 ms` (`dc-bw-cto`, auto-applied on `580.178+` and mandatory on `R620+`). |

> [!NOTE]
> **Kernel GPL symbol rules (`dma-buf` and GDS `nvidia-fs.ko`):** Linux exports `dma_buf_export` as `EXPORT_SYMBOL_GPL` only, so `dma-buf` (`attr 124`) requires NVIDIA's `Dual MIT/GPL` open kernel modules on all kernels. Starting with Linux 6.6, the kernel also blocks `nvidia-fs.ko` (GPUDirect Storage, installed separately via NVIDIA's CUDA `nvidia-gds` package) from loading against proprietary `nvidia.ko`. On closed `nvidia.ko`, GPUDirect RDMA (`nvidia-peermem.ko`) and GDRCopy work across kernels, while kernel-mode GDS (`nvidia-fs.ko`) requires either a Linux kernel older than 6.6 or an open kernel module.

To disable all surgical datacenter features and return to stock behavior:

```sh
sudo geforce-sriov setup --dc-unlocks off
```

### Blackwell Universal MIG (`--mig`)

`--mig on` (default on R620+ Blackwell hosts; opt out with `--mig off`) enables Universal MIG on **Blackwell (`GB202..GB207`) only** using 256 bytes across 11 rows (`mig-gpu-prop`, `mig-validate`, `mig-skyline`, `mig-gb206-table`, `mig-ugpu-mask`, `mig-swizzid-skip`, `mig-smc-devid`, `mig-gi-create`, `mig-gi-delete`, `mig-vf-gi-fallback`, and `mig-rollback-status`), supporting resetless `nvidia-smi -mig 1`/`-mig 0` toggling, `+gfx` GPU Instances, MIG vGPU VF attachment, and VRAM-scaled Universal MIG profiles in `vgpuConfig.xml`. On a GPU that also drives `--host-display`, release the display manager, `vtcon` framebuffer console, and `nvidia_drm`/`nvidia_modeset` before enabling MIG ([Enabling MIG on a GPU also serving host display](blackwell.md#enabling-mig-on-a-gpu-also-serving-host-display)). Zero MIG rows are applied on R580 hosts or Ampere/Ada-only hosts. Ampere and Ada are single-GR architectures; use CUDA MPS or CUDA Green Contexts to partition compute on Ampere and Ada GPUs.

## Host GPU-to-GPU P2P

Host Type 2 BAR1 peer-to-peer (P2P) lets multi-GPU hosts transfer data directly between GPUs over PCIe BAR1 without host-memory bounce copies. It defaults to **`on` on multi-GPU R580 (`580.x`) and R620+ (`620.x`) hosts** (single-GPU hosts skip P2P edits automatically). Both explicit CUDA P2P (`cuMemcpyPeer`) and UVM Managed Memory BAR1 P2P (`cuMemAllocManaged`, `cuMemAdvise`, `cuMemPrefetchAsync`) work on R580 and R620+.

| Mode | Flag / config | What it enables |
|---|---|---|
| `on` (default on multi-GPU R580+/R620+) | `--p2p on` (`p2p=on`) | Same-generation Type 2 BAR1 P2P kernel rows (`E1`-`E6`, `E8`-`E10`, including `p2p-sriov-gfid`) and `RMPcieP2PType=1;RMForceStaticBar1=1`. Requires zero `libcuda` changes. Skipped automatically on single-GPU hosts. |
| `cross` | `--p2p cross` (`p2p=cross`) | Adds cross-generation kernel rows (`p2p-cross-gen`, `E7a`/`E7b`) plus a pattern-located 1-byte host `libcuda.so` silicon-class patch with automatic backup and verified SHA-256 revert (multi-GPU R580+/R620+). |
| `off` | `--p2p off` (`p2p=off`) | Stock behavior: zero P2P kernel patches, zero P2P modprobe keys, stock `libcuda.so`. |

```sh
# Use cross-generation host BAR1 P2P (for example Ada + Blackwell on R580 or R620+)
sudo geforce-sriov setup --p2p cross --host-cuda on

# Opt out of P2P and restore any patched host libcuda.so from backup
sudo geforce-sriov setup --p2p off
```

### P2P prerequisites

- **At least two GPUs selected:** Single-GPU hosts skip P2P edits automatically (`setup` and `check` stay silent for default `p2p=on` on single-GPU hosts and warn only when `--p2p cross` is requested with fewer than 2 GPUs).
- **Resizable BAR (ReBAR) and Above 4G Decoding enabled in BIOS:** Every participating GPU needs a BAR1 aperture of at least 1 GiB (full VRAM BAR1). When `dc_unlocks=on` or multi-GPU P2P is active, `geforce-sriov` emits `NVreg_EnableResizableBar=1` in `/etc/modprobe.d/geforce-sriov-nvidia.conf` and runs its integrated runtime-derived two-tier host PF BAR1 resize before `nvidia.ko` binds (a strict no-op whenever PF BAR1 already covers live VRAM; Tier 1 native `resource1_resize` for ReBAR-capable cards left at 256 MiB by firmware; Tier 2 `S1`-`S6`-gated `0x610` override on Ampere and Ada for early 256 MiB vBIOS or VRAM-modded cards after checking multi-hop 64-bit prefetchable bridge-window headroom). On cards where physical BAR1 equals total VRAM (for example 16 GiB BAR1 on a 16 GiB RTX 5060 Ti), `geforce-sriov` automatically adds a per-device `RMForceStaticBar1=1;RMIncreaseRsvdMemorySizeMB=<MB>;RMPcieP2PType=1` clause in `/etc/modprobe.d/geforce-sriov-registry.conf` (merged with any per-device `RmPVMRL` scheduler setting and headless vGPU PF `RmRcWatchdog=0;RMDisableScrubOnFree=1` CHID suppression).
- **PCIe ACS (optional):** Type-2 BAR1 P2P works with stock BIOS ACS enabled via the root complex. Disabling ACS in BIOS (or clearing ACS redirect bits on an upstream switch or root port) is optional and only needed for direct switch or peer routing without traversing the root complex.
- **Never set `ForceP2P=0x211`:** `p2p-status-clean` initializes `p2pOverride` to `0xffffffff` so RM computes P2P status accurately without `ForceP2P`.
- **Safe `libcuda` backup and revert (`--p2p cross`):** Before modifying host `libcuda.so.*`, `geforce-sriov` saves an exact backup and SHA-256 metadata in `/var/lib/geforce-sriov/libcuda-p2p-backup`. Switching back to `--p2p off`/`--p2p on` or running `geforce-sriov uninstall` restores the exact original stock file and verifies its SHA-256.

## Unselected NVIDIA GPUs

`geforce-sriov-activate` loads `nvidia` after udev settles. Any NVIDIA GPU not listed in `bdfs` is left untouched by SR-IOV activation:

- **Keep an unselected GPU for full PCIe passthrough:** bind it to `vfio-pci` via a per-BDF udev `driver_override` rule (preferred when two cards share a PCI ID) or `vfio-pci.ids=` (only if no selected GPU shares that ID).
- **Incompatible unselected GPU:** if `nvidia` binds an older/unsupported NVIDIA card outside the device table and `RmInitAdapter` fails, `activate` unbinds it and sets `driver_override=geforce-sriov-released` until next reboot so it does not spam the kernel log. Undo manually with:
  ```sh
  echo > /sys/bus/pci/devices/<BDF>/driver_override
  echo <BDF> > /sys/bus/pci/drivers_probe
  ```
- Never list `nvidia` in `/etc/modules`, `/etc/modules-load.d/`, or the initramfs; it must load after `geforce_sriov.ko`.

## Initramfs, Secure Boot, AppArmor, SELinux, and Distros

- **Early-KMS initramfs protection:** Never embed `nvidia` in the initramfs or load it via `/etc/modules` or `/etc/modules-load.d/` (it must load after `geforce_sriov.ko` and `geforce_sriov_plm.ko`). During `setup`, `geforce-sriov` installs `/etc/dracut.conf.d/99-geforce-sriov.conf` on `dracut` hosts, backs up and strips early-KMS `nvidia*` entries from `mkinitcpio`, `initramfs-tools`, `/etc/booster.yaml`, `/etc/modules`, and `/etc/modules-load.d/`, and refreshes the active boot initramfs using multi-kernel / BLS-aware tools (`update-initramfs -k all` + `proxmox-boot-tool`, `dracut-rebuild`, `reinstall-kernels`, `dracut --regenerate-all`, `limine-mkinitcpio`, `mkinitcpio`, or `booster`). `geforce-sriov check` inspects both configuration files and active boot images (including `/boot/booster-<pkgbase>.img`), and `uninstall` restores all backups cleanly.
- **Conflicting distro NVIDIA packages:** Before installing a vGPU bundle, `setup` detects conflicting distro-managed `nvidia*` / `nvidia-open*` packages (`dpkg-query`, `rpm`, `pacman`, `zypper`) and prints the exact distro removal command so future system upgrades never overwrite the vGPU host driver.
- **UEFI Secure Boot and Kernel Lockdown:** `setup` and `check` inspect UEFI Secure Boot and `/sys/kernel/security/lockdown`. When Secure Boot is enabled and a local MOK signing keypair is present (`/var/lib/dkms/mok.{key,pub}`, `/var/lib/shim-signed/mok/MOK.{priv,der}`, `/etc/pki/akmods/`, `/root/mok/`, or `/etc/dkms/framework.conf`), `geforce-sriov` signs built kernel modules automatically via `sign-file`. Note that Linux Kernel Lockdown (`integrity` or `confidentiality`) blocks userspace `LOCKDOWN_PCI_ACCESS` writes to `/sys/bus/pci/devices/.../config` and `resource0` needed for ARI, VF-ReBAR, and PF BAR1 arming; disable Secure Boot in UEFI BIOS or boot without kernel lockdown for full PCI arming.
- **AppArmor (Ubuntu, Debian, openSUSE `libvirtd` and modular `virtqemud`):** When `/etc/apparmor.d/usr.sbin.libvirtd` or `/etc/apparmor.d/usr.sbin.virtqemud` is present, `setup` adds a managed `# BEGIN geforce-sriov` .. `# END geforce-sriov` block to the matching `/etc/apparmor.d/local/usr.sbin.<daemon>` file and reloads the profile with `apparmor_parser -r` when AppArmor is active in the running kernel so confined `libvirtd` / `virtqemud` executes `/etc/libvirt/hooks/qemu` cleanly. `check` verifies rule presence for every installed profile and `uninstall` strips only the managed block.
- **SELinux Enforcing (Fedora, RHEL 9, Rocky Linux 9, AlmaLinux 9):** `geforce-sriov` works cleanly with `SELinux=Enforcing`. When SELinux is active, `setup` registers persistent `semanage fcontext` rules (`bin_t` for `/etc/libvirt/hooks/qemu` or `/etc/libvirt/hooks/qemu.d/geforce-sriov`, and `virt_content_t` for `guest-tools.iso`) and runs `restorecon -F` (falling back to `chcon` when `semanage` is absent) so `selinux-policy` updates never revert hook or ISO contexts, and `uninstall` removes those persistent rules cleanly.
- **openSUSE (Tumbleweed and Leap) and Arch/EndeavourOS hooks:** `geforce-sriov` maps openSUSE kernel headers (`kernel-default-devel` / `kernel-longterm-devel` / `kernel-vanilla-devel`), installs `/usr/lib/zypp/plugins/commit/geforce-sriov` for `zypper dup` rebuilds, and orders the Arch `pacman` hook at `/etc/pacman.d/hooks/80-geforce-sriov.hook` so it runs after `70-dkms-install.hook` and before `90-dracut-install.hook`, `90-booster-install.hook`, and `90-mkinitcpio-install.hook`.
- **EL9 kernel compatibility (`5.14.0-*.el9`):** Both `geforce_sriov.ko` and `geforce_sriov_plm.ko` support RHEL 9, Rocky Linux 9, and AlmaLinux 9 kernels (`RHEL_MAJOR >= 9`, including the backported `<linux/aperture.h>` interface) and build cleanly via direct kbuild even when `dkms` is not installed.
- **EL9 `sudo secure_path`:** RHEL 9, Rocky Linux 9, and AlmaLinux 9 ship `/etc/sudoers` with `Defaults secure_path = /sbin:/bin:/usr/sbin:/usr/bin`, which omits `/usr/local/bin`. Run `sudo /usr/local/bin/geforce-sriov ...`, or install into `/usr` with `sudo make PREFIX=/usr install`.
