# Glossary

Quick reference for terms used across the `geforce-sriov` docs.

| Term | Meaning |
|---|---|
| <a id="pf"></a>**PF** (Physical Function) | The physical GPU PCI device (for example `0000:01:00.0`). |
| <a id="vf"></a>**VF** (Virtual Function) | One SR-IOV slice exposed by the GPU; each VF backs one VM vGPU. |
| <a id="bdf"></a>**BDF** | Canonical PCI address `domain:bus:device.function` (e.g. `0000:01:00.0`). |
| <a id="sr-iov"></a>**SR-IOV** | PCIe hardware virtualization exposing multiple VFs from one PF. |
| <a id="ari"></a>**ARI** | Alternative Routing-ID Interpretation; allows >8 PCI functions per bus (native on Blackwell up to 32 VFs; enabled on Ada up to 32 VFs and Ampere up to 16 native or 32 with PCI helper; legacy non-ARI fallback caps Ampere/Ada at 4 VFs). |
| <a id="msi-x"></a>**MSI-X** | PCIe interrupt mechanism; relinked on Ampere/Ada PFs before rescan, native on Blackwell. |
| <a id="vf-rebar"></a>**VF ReBAR** | Zero-patch Virtual Function Resizable BAR (`--vf-bar1 auto`): `64 MiB` to `16 GiB` on Blackwell (`0x0024`), `64 MiB` to `32 GiB` on Ada and Ampere, persisted via `override_bar1_size=1` in `vgpu_params`. |
| <a id="iommu"></a>**IOMMU** | Hardware memory/DMA isolation (Intel VT-d / AMD-Vi), required for VFIO passthrough. |
| <a id="vgpu-type"></a>**vGPU type** (profile) | Fixed-VRAM vGPU configuration offered by NVIDIA's daemon (e.g. `RTX6000-Ada-3Q` = 3 GiB, `DC-8Q` = 8 GiB). Q = workstation/CUDA, A = apps, B = virtual PC (45 FPS default cap). |
| <a id="mdev"></a>**mdev** | NVIDIA's legacy mediated-device mode (Maxwell/Pascal/Turing). `geforce-sriov` uses SR-IOV, not mdev; Proxmox's `mdev=` option on a VF only selects its SR-IOV vGPU type. |
| <a id="cpu-rm"></a>**CPU-RM** / **GSP** | Running NVIDIA's Resource Manager on the host CPU (`NVreg_EnableGpuFirmware=0`) instead of GPU System Processor firmware. Required by the closed vGPU host driver. |
| <a id="livepatch"></a>**PCI bus-ops helper (`geforce_sriov.ko`)** | Out-of-tree kernel module using standard Linux `pci_bus_set_ops()` (retired `CONFIG_LIVEPATCH` in 0.6.0, zero livepatch kernel taint, cleanly unloadable with `modprobe -r` when `sriov_numvfs == 0`). The `geforce-sriov livepatch` command name is kept for compatibility. |
| <a id="identity-hook"></a>**Identity hook** | `libgeforce_sriov.so`, preloaded into `nvidia-vgpud` so GeForce cards appear under their generation's professional vGPU target PCI ID. |
| <a id="host-display"></a>**Host display** | `host_display=off\|console\|desktop` on allowed host display GPU(s) (`boot_vga=1`, unselected monitor GPUs, hybrid iGPU+dGPU PRIME, or explicit `host_display_gpu`). `console` adds KMS TTY; `desktop` adds host X11/Wayland/Vulkan/NVENC libraries. |
| <a id="activation-lock"></a>**Activation lock** | `/var/lib/geforce-sriov/prepare-attempt`, written when `activate` is interrupted mid-flight so the next run exits `5` until a cold power cycle and `--clear-lock`. |
| <a id="cold-power-cycle"></a>**Cold power cycle** | Full power-off and power-on (not a warm reboot), required to reset a wedged GPU or after toggling host console on the boot display GPU. |
| <a id="d3cold"></a>**D3cold** | PCIe power-off state on laptops that wipes SR-IOV state; disabled automatically by `activate` for listed laptop GPUs. |
