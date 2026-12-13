# Community reports

Hardware setups verified by users through [compatibility reports](compatibility.md). Each issue link holds the full attached host output.

| Issue | GPU | Host | Kernel | geforce-sriov | Result |
|---|---|---|---|---|---|
| [#1](https://github.com/noon-at-cgn/geforce-sriov/issues/1) | RTX 4070 Ti SUPER 16 GB (`10de:2705`, Ada) | Unraid 7.1.4 | `6.12.24-Unraid` | `0.2.0` | Works (boot GPU, 2 VFs, Win 11 `6Q`) |
| [#2](https://github.com/noon-at-cgn/geforce-sriov/issues/2) | RTX 3080 20 GB (`10de:2206`, Ampere) | Proxmox VE 9.2 | `7.0.14-28-pve` | `0.2.1` | Works (4 VFs, after clean proprietary reinstall) |
| [#4](https://github.com/noon-at-cgn/geforce-sriov/issues/4) | RTX 3090 24 GB (`10de:2204`, Ampere) | Proxmox VE 9.0 | `7.0.14-28-pve` | `0.2.1` | Works (1 VF, Win 11 `8Q`) |
| [#5](https://github.com/noon-at-cgn/geforce-sriov/issues/5) | RTX 3080 20 GB (`10de:2206`, Ampere) | Proxmox VE 9.2 | `7.0.14-22-pve` | `0.4.3` | Works (Dell PowerEdge T440, 4 VFs `2Q`) |
| [#13](https://github.com/noon-at-cgn/geforce-sriov/issues/13) | RTX 5070 12 GB (`10de:2f04`, `GB205`, Blackwell) | CachyOS (Clang/LLD) | CachyOS LLVM kernel | `0.6.3` | Works (iGPU host display, `--host-display off --host-cuda on`) |
| [#15](https://github.com/noon-at-cgn/geforce-sriov/issues/15) | RTX 4060 Ti 8 GB (`10de:2803`, AD106, Ada) | Arch Linux (QEMU 11.1.4 + libvirt 12.10.0) | `6.18.65-1-vfio-r580` / `6.18.65-1-vfio-lts` | `0.6.2`-`0.6.3` | Works with caveats (3 VFs type 942 `2Q`, 2 Ubuntu 24.04 + 1 Win 11 guests concurrent, host desktop + CUDA on the same card) |

## Notes from community reports

- **Proprietary host module required:** Reports #2 and #4 caught NVIDIA's installer defaulting to the open kernel module; `geforce-sriov` now forces `--kernel-module-type=proprietary` automatically.
- **Native Unraid OS support:** Report #1 originally ran `0.2.0` with a custom boot script and verified Windows 11 CUDA/graphics and VM restart isolation; `0.6.4` adds native Unraid OS 6.12 / 7.x support ([Unraid OS](unraid.md)).
- **Clang/LLD kernels and iGPU host desktops:** Report #13 verified GeForce RTX 5070 (`GB205`) on CachyOS with a Clang/LLD kernel and an integrated GPU driving the desktop; `geforce-sriov` auto-detects Clang/LLD kernel toolchains and recommends `--host-display off --host-cuda on` when an iGPU drives the host display.
- **Three concurrent `2Q` guests on a GeForce RTX 4060 Ti:** Report #15 split one RTX 4060 Ti (`10de:2803`, AD106) into 3 active vGPUs of type 942 (`2Q`, 2048 MiB each) on Arch Linux with QEMU + libvirt, while SDDM/Hyprland and host CUDA kept using the physical card; two Ubuntu 24.04 guests and one Windows 11 guest ran concurrently, presenting as RTX 6000 Ada (`10de:26b1`) in the guests. The reporter's FPS numbers are explicitly daily-use empirical observations rather than a controlled benchmark, and the 0.6.2 and 0.6.3 runs used different install options; read the report before quoting numbers. Follow-up testing on #15 also caught P2P kernel patches applying on single-GPU R620 hosts, which `0.6.4` fixes by gating P2P patches strictly to multi-GPU configurations.

Want to add your hardware? Run `sudo geforce-sriov report` and open a [compatibility report](compatibility.md).
