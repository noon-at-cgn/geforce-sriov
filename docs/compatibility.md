# Compatibility reports

Share whether `geforce-sriov` works on your hardware using one command. Reports of broken or partial setups are just as helpful as working ones.

## How to submit

1. After rebooting and running a VM (or hitting a failure), generate a sanitized report on the host:
   ```sh
   sudo geforce-sriov report
   # Or save to a file:
   sudo geforce-sriov report --out report.txt
   # Include a running Windows VM's HAGS registry state (Proxmox VMID or libvirt domain):
   sudo geforce-sriov report --windows-vm <ID|NAME>
   # Control guest-agent diagnostics without prompting:
   sudo geforce-sriov report --probe-guests
   sudo geforce-sriov report --no-guest-probe
   ```
2. Copy the full plain-text output from `geforce-sriov diagnostic report` to the end (or attach the file written by `--out`).
3. Open a [compatibility report](https://github.com/noon-at-cgn/geforce-sriov/issues/new?template=compatibility-report.yml), paste the block, and add a line describing your guest OS, vGPU profile, and whether guest tools succeeded.

> [!NOTE]
> For software bugs unrelated to specific hardware (CLI errors, bad messages, doc typos), use a [bug report](https://github.com/noon-at-cgn/geforce-sriov/issues/new?template=bug-report.yml) instead.

## What `report` includes and strips

`geforce-sriov report` is read-only and never modifies the host or any guest VM.

| Included | Automatically redacted |
|---|---|
| Host OS, kernel, hypervisor version, kernel `cmdline`, Secure Boot, `CONFIG_MODVERSIONS`, `dkms status`, failed kernel hook logs | IP and MAC addresses |
| GPU details from `status --verbose` and `lspci -nnD` (up to 200 lines), VF and BAR1 state, and `check` results | Hardware serial numbers |
| Driver version, build record, `/etc/geforce-sriov/config`, and live sysfs module parameters | GPU UUIDs |
| Filtered kernel logs (`dmesg`, up to 150 lines; repetitive `gs_gb20x_gfxp_wfi` lines collapsed) | Hostname and usernames |
| Active vGPUs (`nvidia-smi vgpu -q`, up to 300 lines) and recent `journalctl` output for `geforce-sriov` and NVIDIA vGPU units (or boot and syslog on Unraid) | All NVIDIA licensing lines |
| Anonymized Proxmox VE and libvirt VM summaries (`state`, `os`, `machine`, `bios`, `video`, `shmem`, `hyperv`, `kvm_hidden`, `qga`, `mmio64`, `iso`, attached VFs, live `vgpu_type`, `bar1`, `vgpu_params`) | VM names, disks, networks, descriptions |

### Optional permission-gated guest diagnostics

When running vGPU VMs are detected on Proxmox VE or libvirt, `geforce-sriov report` asks for explicit permission (`[y/N]`, defaulting to No) before querying any VM through the QEMU guest agent (5-second timeout for Linux VMs, 10-second timeout for Windows VMs). Non-interactive invocations skip guest probing unless `--probe-guests` is passed; pass `--no-guest-probe` to skip without prompting.

- **Read-only Windows fields:** OS build, display adapters (model, PCI ID, status, error code, driver version, INF), `RMSetVgpuGspPluginOffloadMode`, `HwSchMode`, `RmDisableVgpuHwsBypass`, Fast Startup (`HiberbootEnabled`), and recent `nvlddmkm`/`Display`/`dxgkrnl` Event IDs.
- **Read-only Linux fields:** kernel release, distro ID, NVIDIA driver version, `nvidia_drm` (`modeset`/`fbdev`), `drm_display_helper` and `/dev/dri/card*`, non-license `NVreg_RegistryDwords`, session type (`wayland`/`x11`/`tty`), and recent guest `NVRM`/`Xid` kernel log lines.
- **Never collected:** license files, tokens, license server URLs, usernames, hostnames, IPs, MACs, or user files. All guest output passes through the same sanitizer as host logs.

Review the output before posting; do not paste passwords, keys, or license details into GitHub issues.

## Verified desktop and Clang/LLD host notes

- **GeForce RTX 5070 (`10de:2f04`, `GB205`) on CachyOS (Clang/LLD):** Verified in [Issue #13](https://github.com/noon-at-cgn/geforce-sriov/issues/13) with an integrated GPU driving the host desktop and the discrete Blackwell GPU running host CUDA alongside vGPU VMs.
- **Clang and LLD kernels (CachyOS, custom LLVM builds):** `geforce-sriov` detects `CONFIG_CC_IS_CLANG` and `CONFIG_LD_IS_LLD` automatically from the target kernel headers and passes the matching `LLVM=1 CC=clang LD=ld.lld` (or `CC=clang`) toolchain flags to kbuild, DKMS, and helper modules.
- **Dual-GPU hosts with an iGPU driving the host desktop:** Pass `--host-display off --host-cuda on` during `setup` so the iGPU owns the display manager and desktop compositor while the NVIDIA GPU remains available for both host CUDA workloads and vGPU guests, or pass `--host-display desktop --host-display-gpu <BDF>` for NVIDIA PRIME offload or monitors attached to the NVIDIA dGPU.
- **openSUSE, Ubuntu/Debian AppArmor, and Secure Boot hosts:** `geforce-sriov` includes native `zypper` commit hooks and `kernel-default-devel` mapping for openSUSE Tumbleweed/Leap, managed `/etc/apparmor.d/local/usr.sbin.libvirtd` and `usr.sbin.virtqemud` rules for confined `libvirtd`/`virtqemud`, early-KMS initramfs stripping (`mkinitcpio`, `initramfs-tools`, `/etc/booster.yaml`) with BLS-aware regeneration, and automatic MOK module signing when local MOK keys are present (see [Host options](host.md#initramfs-secure-boot-apparmor-selinux-and-distros)).
- **Unraid OS (6.12 / 7.0 / 7.1+):** `geforce-sriov report` detects `/etc/unraid-version` (`os: Unraid OS <version>`) and collects `/var/log/geforce-sriov-boot.log` alongside filtered `/var/log/syslog` entries without requiring systemd or `journalctl`. See [Unraid OS](unraid.md).

See [Community reports](community-reports.md) for the full list of setups verified by users.
