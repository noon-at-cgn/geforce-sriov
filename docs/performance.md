# Performance

Bare-metal host vs. vGPU VM benchmarks measured across compute, AI, media, high-FPS graphics present latency, Linux Wayland, and Windows 11 Frame Generation, plus notes on sharing a single card between host and VMs.

`geforce-sriov` only acts at boot, VF creation, and VM start; it adds zero code to the GPU execution path.

## Blackwell benchmark results

**Test setup:** RTX 5060 Ti 16 GB (Blackwell) on a Proxmox VE host (dual Xeon E5-2696 v4), 8 vCPUs / 16 GB RAM per side, NVIDIA host `580.159.01` / guest `580.159.03`, vsync off, median of 3 runs. Host ran on the full 16 GB card; VM was Debian 12 on an 8 GB `RTX PRO 6000 Blackwell DC-8Q` vGPU (second VM powered off).

| Benchmark | Host | VM (60 FPS cap on) | VM (`--fps-cap=off`, default) | VM % of host (cap on / off) |
|---|---:|---:|---:|---|
| Blender OptiX `monster` (samples/min) | 2095.5 | 2120.4 | - | 101% |
| Blender OptiX `junkshop` (samples/min) | 1208.6 | 1212.4 | - | 100% |
| Blender OptiX `classroom` (samples/min) | 1201.0 | 1202.3 | - | 100% |
| Blender CUDA `monster` (samples/min) | 1273.6 | 1274.0 | - | 100% |
| Blender CUDA `junkshop` (samples/min) | 636.1 | 638.9 | - | 100% |
| Blender CUDA `classroom` (samples/min) | 580.9 | 580.1 | - | 100% |
| llama.cpp `Llama-3.1-8B Q4_K_M` `pp512` (tok/s) | 3744 | 3753 | - | 100% |
| llama.cpp `Llama-3.1-8B Q4_K_M` `tg128` (tok/s) | 85.1 | 86.2 | - | 101% |
| FFmpeg NVDEC + NVENC H.264 1080p p4 (FPS) | 589 | 590 | - | 100% |
| FFmpeg NVDEC + NVENC HEVC 1080p p4 (FPS) | 511 | 512 | - | 100% |
| Superposition 1080p Extreme, OpenGL (FPS) | 60.4 | 58.4 | 60.0 | 97% / 99% |

- **Compute, AI, transcoding, and heavy 3D match bare metal** (99% to 101%, within run-to-run noise).
- **60 FPS frame-rate cap off by default:** NVIDIA's stock `best-effort` limiter caps all Direct3D, Vulkan, OpenGL, and desktop/compositor rendering to 60 FPS (45 FPS on B profiles). `geforce-sriov` defaults `frame_rate_cap=off` (`frame_rate_limiter=0`) under `best-effort` so VMs run uncapped; re-enable NVIDIA's cap with `sudo geforce-sriov setup --fps-cap=default` ([Schedulers and FPS cap](configuration.md#schedulers-and-fps-cap)).

## High-FPS present latency and frame pacing

vGPU execution carries no intrinsic millisecond present cost. Microsecond-level frame pacing holds across Linux Xorg, Linux Wayland, and Windows 11 guests:

| Workload | Guest stack | Measured result | Notes |
|---|---|---|---|
| Uncomposited OpenGL (`1920x1080`, `vsync=0`) | Ada vGPU, uncomposited Xorg | `12,572 to 13,008 FPS` | `66.3 to 68.6 us` per frame; `52.3 us` present call |
| Uncomposited Vulkan (`1920x1080`, `vsync=0`) | Ada vGPU, uncomposited Xorg | `5,755 to 6,376 FPS` | `145.1 us` per frame; `24.1 us` present call; within roughly `5%` of bare metal (`6,690 FPS`) |
| Windowed OpenGL with `linux_interrupt_optimization=1` | Ada vGPU, Xorg | `12,971 FPS` (`105.3 us` p99) | Cuts p99 frame time by `57.6%` (`248.5 us` down to `105.3 us`) by enabling NVIDIA's RM interrupt event FD |
| Wayland DRM/GBM (`vsync=0`) | Linux guest, R620 DRM/GBM | `5,492.4 FPS` | `0` holds above `100 ms`; `glmark2-es2-wayland` score `3593` |
| D3D12 + DLSS Frame Generation / Multi-Frame Generation | Windows 11, Blackwell vGPU | Scales cleanly to `360 FPS` | Smooth scaling across `60`, `120`, `180`, `240`, `300`, and `360 FPS` (`2.77 ms` median frame time) |

### Redirecting X11 compositors and `linux_interrupt_optimization`

An older `~133 FPS` ceiling observed under a redirecting X11 compositor comes from stock NVIDIA Xorg waiting in `clock_nanosleep` and `sched_yield` when the default `linux_interrupt_optimization=0` is combined with X11 compositor redirection, not from vGPU or `geforce-sriov` overhead.

To avoid that wait path on high-refresh-rate workloads, use one of the following:

- **R620 Linux Wayland (DRM/GBM)** or **Windows guests**, which do not go through X11 compositor redirection.
- **Uncomposited or fullscreen X11** (unredirected presentation).
- **`linux_interrupt_optimization=1`** (NVIDIA vGPU parameter), which enables NVIDIA's RM interrupt event FD and eliminates the polling stall in windowed OpenGL.

## Host + VMs sharing one GPU

The host can run its desktop (`--host-display=desktop`) and CUDA/NVENC/NVDEC (`--host-cuda=on`) at the same time VMs run on VFs of the same card. Below: Proxmox VE running a host desktop on an RTX 5060 Ti, host CUDA across both GPUs, and active vGPU VMs on each card:

<a href="images/host.png"><img src="images/host.png" width="100%" alt="Proxmox VE host running host desktop on RTX 5060 Ti, host CUDA on two GPUs, and active vGPU VMs"></a>

See [Host options](host.md) to configure host display or host CUDA.
