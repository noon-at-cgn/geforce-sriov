# Supported cards

All Ampere, Ada, and Blackwell GPUs are supported across desktop, workstation, and laptop models. Run `geforce-sriov devices` to inspect GPUs installed on your host, or `geforce-sriov devices --supported` for the built-in 217-GPU table and generation ranges.

## Contents

- [Generations and targets](#generations-and-targets)
- [Status of every row](#status-of-every-row)
- [Unlisted cards](#unlisted-cards)
- [Mixing generations on one host](#mixing-generations-on-one-host)
- [Full device table (217 GPUs)](#full-device-table-217-gpus)

## Generations and targets

```mermaid
flowchart LR
    A["Ampere (RTX 30 / A-series)"] --> AT["RTX A6000 (10de:2230) · up to 16 native (32 helper; 4 legacy)"]
    D["Ada (RTX 40 / Ada RTX)"] --> DT["RTX 6000 Ada (10de:26b1) · up to 32 ARI (4 legacy)"]
    B["Blackwell (RTX 50 / RTX PRO)"] --> BT["RTX PRO 6000 Blackwell (10de:2bb5) · up to 32 VFs"]
```

| Generation | Listed GPUs | PCI ID range | Presented to NVIDIA vGPU as | Max VFs | Guide |
|---|---:|---|---|---|----|
| **Ampere** | 114 (64 desktop, 50 laptop) | `10de:2200..22ff`, `10de:2400..25ff` (excludes Hopper `2300..23ff`) | RTX A6000 (`10de:2230`) | 16 native (32 helper; 4 legacy) | [Ampere](ampere.md) |
| **Ada** | 62 (36 desktop, 26 laptop) | `10de:2600` to `10de:28ff` | RTX 6000 Ada (`10de:26b1`) | 32 via ARI (4 legacy) | [Ada](ada.md) |
| **Blackwell** | 41 (19 desktop, 22 laptop) | `10de:2b00` to `10de:2fff` | RTX PRO 6000 Blackwell (`10de:2bb5`) | 32 | [Blackwell](blackwell.md) |

- **Excluded:** Turing and earlier (GTX 16xx, RTX 20xx, Pascal, Maxwell) do not support NVIDIA SR-IOV. Use [polloloco/vgpu-proxmox](https://gitlab.com/polloloco/vgpu-proxmox) (mdev) for those cards.
- **Laptop GPUs:** All listed laptop and embedded GPUs work through the same path with automatic D3cold power protection ([Laptop support](laptops.md)).

## Status of every row

Every listed card is supported on any R580 (`580.x`) or R620 (`620.x`) host driver build with matching guest drivers ([Supported versions](getting-started.md#supported-versions)).

- The PCI bus-ops helper (`geforce_sriov.ko`) re-validates every PCI capability header (`0xBCC` SR-IOV, `0xC14` ARI, `0xC8` MSI-X on legacy Ampere/Ada) on the live card before touching config space.
- Per-card mechanisms (hidden-cap reveal, identity rewrite, VF-count raise) are skipped automatically when the hardware already exposes them natively ([Mechanisms per GPU](configuration.md#mechanisms-per-gpu)).
- Always choose vGPU profiles whose combined VRAM fits within your card's physical VRAM.

Have one of these cards? Run `sudo geforce-sriov report` and file a [compatibility report](compatibility.md) whether it works or not.

## Unlisted cards

The device table is not a hard allowlist. Any NVIDIA GPU not in the 217-row table is inferred from its PCI device ID range:

| PCI device ID range | Inferred generation | Max VFs | Target |
|---|---|---|---|
| `10de:2200..22ff`, `10de:2400..25ff` (excludes Hopper `2300..23ff`) | Ampere | 16 native (32 helper; 4 legacy) | RTX A6000 (`10de:2230`) |
| `10de:2600` to `10de:28ff` | Ada | 32 via ARI (4 legacy) | RTX 6000 Ada (`10de:26b1`) |
| `10de:2b00` to `10de:2fff` | Blackwell | 32 | RTX PRO 6000 Blackwell (`10de:2bb5`) |

IDs between ranges fall into the next generation above (and above `2fff` into Blackwell). `geforce_sriov.ko`, the identity hook, `activate`, `status`, and `check` log a warning (`10de:XXXX is not in the tested list; it is treated as GENERATION`) and still validate all hardware headers safely.

## Mixing generations on one host

Ampere, Ada, and Blackwell GPUs can run together in the same server (up to 32 selected GPUs):

- One patched `nvidia.ko` serves all selected generations at once.
- Pass `--gpu <BDF>` for each card if you only want a subset of GPUs selected.
- Use per-GPU flags for profiles and VF counts (`--type <BDF>=<ID>`, `--vfs <BDF>=N`) because vGPU type IDs differ per generation and per-card VRAM limits vary.
- Leave unselected GPUs for full PCIe passthrough via `vfio-pci` (`driver_override` udev rule). See [Unselected NVIDIA GPUs](host.md#unselected-nvidia-gpus).

## Full device table (217 GPUs)

Synced directly with `include/gs_devices.h` and `geforce-sriov devices --supported`:

<details>
<summary>Click to expand all 217 listed NVIDIA GPUs</summary>

| PCI ID | Generation | Die | Form | Model |
|---|---|---|---|---|
| `10de:2200` | Ampere | GA102 | desktop | GA102 |
| `10de:2203` | Ampere | GA102 | desktop | GeForce RTX 3090 Ti |
| `10de:2204` | Ampere | GA102 | desktop | GeForce RTX 3090 |
| `10de:2205` | Ampere | GA102 | desktop | GeForce RTX 3080 Ti 20GB |
| `10de:2206` | Ampere | GA102 | desktop | GeForce RTX 3080 |
| `10de:2207` | Ampere | GA102 | desktop | GeForce RTX 3070 Ti |
| `10de:2208` | Ampere | GA102 | desktop | GeForce RTX 3080 Ti |
| `10de:220a` | Ampere | GA102 | desktop | GeForce RTX 3080 12GB |
| `10de:220d` | Ampere | GA102 | desktop | CMP 90HX |
| `10de:2216` | Ampere | GA102 | desktop | GeForce RTX 3080 LHR |
| `10de:222b` | Ampere | GA102 | desktop | GeForce RTX 3090 Engineering Sample |
| `10de:222f` | Ampere | GA102 | desktop | GeForce RTX 3080 11GB / 12GB Engineering Sample |
| `10de:2230` | Ampere | GA102GL | desktop | RTX A6000 |
| `10de:2231` | Ampere | GA102GL | desktop | RTX A5000 |
| `10de:2232` | Ampere | GA102GL | desktop | RTX A4500 |
| `10de:2233` | Ampere | GA102GL | desktop | RTX A5500 |
| `10de:2235` | Ampere | GA102GL | desktop | A40 |
| `10de:2236` | Ampere | GA102GL | desktop | A10 |
| `10de:2237` | Ampere | GA102GL | desktop | A10G |
| `10de:2238` | Ampere | GA102GL | desktop | A10M |
| `10de:223f` | Ampere | GA102GL | desktop | GA102GL |
| `10de:2414` | Ampere | GA103 | desktop | GeForce RTX 3060 Ti |
| `10de:2480` | Ampere | GA104 | desktop | Reserved Dev ID A |
| `10de:2482` | Ampere | GA104 | desktop | GeForce RTX 3070 Ti |
| `10de:2483` | Ampere | GA104 | desktop | GA104 |
| `10de:2484` | Ampere | GA104 | desktop | GeForce RTX 3070 |
| `10de:2486` | Ampere | GA104 | desktop | GeForce RTX 3060 Ti |
| `10de:2487` | Ampere | GA104 | desktop | GeForce RTX 3060 |
| `10de:2488` | Ampere | GA104 | desktop | GeForce RTX 3070 LHR |
| `10de:2489` | Ampere | GA104 | desktop | GeForce RTX 3060 Ti LHR |
| `10de:248a` | Ampere | GA104 | desktop | CMP 70HX |
| `10de:248c` | Ampere | GA104 | desktop | GeForce RTX 3070 Ti |
| `10de:248d` | Ampere | GA104 | desktop | GeForce RTX 3070 |
| `10de:248e` | Ampere | GA104 | desktop | GeForce RTX 3060 Ti |
| `10de:249c` | Ampere | GA104 | laptop | GeForce RTX 3080 Laptop GPU |
| `10de:249d` | Ampere | GA104 | laptop | GeForce RTX 3070 Laptop GPU |
| `10de:24a0` | Ampere | GA104 | laptop | GeForce RTX 3070 Ti Laptop GPU |
| `10de:24ac` | Ampere | GA104 | desktop | GeForce RTX 30x0 Engineering Sample |
| `10de:24ad` | Ampere | GA104 | desktop | GeForce RTX 3060 Engineering Sample |
| `10de:24af` | Ampere | GA104 | desktop | GeForce RTX 3070 Engineering Sample |
| `10de:24b0` | Ampere | GA104 | desktop | RTX A4000 |
| `10de:24b1` | Ampere | GA104GL | desktop | RTX A4000H |
| `10de:24b6` | Ampere | GA104 | laptop | RTX A5000 Laptop GPU |
| `10de:24bf` | Ampere | GA104 | desktop | GeForce RTX 3070 Engineering Sample |
| `10de:24c0` | Ampere | GA104 | desktop | Initial Dev ID B |
| `10de:24c7` | Ampere | GA104 | desktop | GeForce RTX 3060 8GB |
| `10de:24c8` | Ampere | GA104 | desktop | GeForce RTX 3070 GDDR6X |
| `10de:24c9` | Ampere | GA104 | desktop | GeForce RTX 3060 Ti GDDR6X |
| `10de:24dc` | Ampere | GA104 | laptop | GeForce RTX 3080 Laptop GPU |
| `10de:24dd` | Ampere | GA104 | laptop | GeForce RTX 3070 Laptop GPU |
| `10de:24e0` | Ampere | GA104 | laptop | GeForce RTX 3070 Ti Laptop GPU |
| `10de:2501` | Ampere | GA106 | desktop | GeForce RTX 3060 |
| `10de:2503` | Ampere | GA106 | desktop | GeForce RTX 3060 |
| `10de:2504` | Ampere | GA106 | desktop | GeForce RTX 3060 LHR |
| `10de:2505` | Ampere | GA106 | desktop | GA106 |
| `10de:2507` | Ampere | GA106 | desktop | GeForce RTX 3050 |
| `10de:2508` | Ampere | GA106 | desktop | GeForce RTX 3050 OEM |
| `10de:2509` | Ampere | GA106 | desktop | GeForce RTX 3060 12GB Rev. 2 |
| `10de:2520` | Ampere | GA106 | laptop | GeForce RTX 3060 Laptop GPU |
| `10de:2523` | Ampere | GA106 | laptop | GeForce RTX 3050 Ti Laptop GPU |
| `10de:252f` | Ampere | GA106 | desktop | GeForce RTX 3060 Engineering Sample |
| `10de:2531` | Ampere | GA106 | desktop | RTX A2000 |
| `10de:2544` | Ampere | GA106 | desktop | GeForce RTX 3060 |
| `10de:2560` | Ampere | GA106 | laptop | GeForce RTX 3060 Laptop GPU |
| `10de:2571` | Ampere | GA106 | desktop | RTX A2000 12GB |
| `10de:2582` | Ampere | GA107 | desktop | GeForce RTX 3050 8GB |
| `10de:2583` | Ampere | GA107 | desktop | GeForce RTX 3050 4GB |
| `10de:2584` | Ampere | GA107 | desktop | GeForce RTX 3050 6GB |
| `10de:25a0` | Ampere | GA107 | laptop | GeForce RTX 3050 Ti Laptop GPU |
| `10de:25a2` | Ampere | GA107 | laptop | GeForce RTX 3050 Laptop GPU |
| `10de:25a3` | Ampere | GA107 | desktop | GA107 |
| `10de:25a4` | Ampere | GA107 | desktop | GA107 |
| `10de:25af` | Ampere | GA107 | desktop | GeForce RTX 3050 Engineering Sample |
| `10de:25b0` | Ampere | GA107GL | desktop | RTX A1000 |
| `10de:25b2` | Ampere | GA107GL | desktop | RTX A400 |
| `10de:25b6` | Ampere | GA107GL | desktop | A2 / A16 |
| `10de:25b9` | Ampere | GA107 | laptop | RTX A1000 Laptop GPU |
| `10de:25ba` | Ampere | GA107 | laptop | RTX A2000 8GB Laptop GPU |
| `10de:25ec` | Ampere | GA107 | laptop | GeForce RTX 3050 6GB Laptop GPU |
| `10de:2681` | Ada | AD102 | desktop | RTX TITAN Ada |
| `10de:2684` | Ada | AD102 | desktop | GeForce RTX 4090 |
| `10de:2685` | Ada | AD102 | desktop | GeForce RTX 4090 D |
| `10de:2689` | Ada | AD102 | desktop | GeForce RTX 4070 Ti SUPER |
| `10de:26af` | Ada | AD102 | desktop | PG137 |
| `10de:26b1` | Ada | AD102GL | desktop | RTX 6000 Ada Generation |
| `10de:26b2` | Ada | AD102GL | desktop | RTX 5000 Ada Generation |
| `10de:26b3` | Ada | AD102GL | desktop | RTX 5880 Ada Generation |
| `10de:26b5` | Ada | AD102GL | desktop | L40 |
| `10de:26b7` | Ada | AD102GL | desktop | L20 |
| `10de:26b8` | Ada | AD102GL | desktop | L40G |
| `10de:26b9` | Ada | AD102GL | desktop | L40S |
| `10de:26ba` | Ada | AD102GL | desktop | L20 |
| `10de:26bb` | Ada | AD102GL | desktop | L30 |
| `10de:26f5` | Ada | AD102GL | desktop | L40 CNX |
| `10de:2702` | Ada | AD103 | desktop | GeForce RTX 4080 SUPER |
| `10de:2703` | Ada | AD103 | desktop | GeForce RTX 4080 SUPER |
| `10de:2704` | Ada | AD103 | desktop | GeForce RTX 4080 |
| `10de:2705` | Ada | AD103 | desktop | GeForce RTX 4070 Ti SUPER |
| `10de:2709` | Ada | AD103 | desktop | GeForce RTX 4070 |
| `10de:2717` | Ada | AD103 | laptop | GeForce RTX 4090 Laptop GPU |
| `10de:2757` | Ada | AD103 | laptop | GeForce RTX 4090 Laptop GPU |
| `10de:2782` | Ada | AD104 | desktop | GeForce RTX 4070 Ti |
| `10de:2783` | Ada | AD104 | desktop | GeForce RTX 4070 SUPER |
| `10de:2785` | Ada | AD104 | desktop | AC AD104 20GB |
| `10de:2786` | Ada | AD104 | desktop | GeForce RTX 4070 |
| `10de:2788` | Ada | AD104 | desktop | GeForce RTX 4060 Ti |
| `10de:27b0` | Ada | AD104GL | desktop | RTX 4000 SFF Ada Generation |
| `10de:27b1` | Ada | AD104 | desktop | RTX 4500 Ada Generation |
| `10de:27b2` | Ada | AD104 | desktop | RTX 4000 Ada Generation |
| `10de:27b6` | Ada | AD104GL | desktop | L2 |
| `10de:27b7` | Ada | AD104GL | desktop | L16 |
| `10de:27b8` | Ada | AD104GL | desktop | L4 |
| `10de:27e0` | Ada | AD104 | laptop | GeForce RTX 4080 Laptop GPU |
| `10de:2803` | Ada | AD106 | desktop | GeForce RTX 4060 Ti |
| `10de:2805` | Ada | AD106 | desktop | GeForce RTX 4060 Ti 16GB |
| `10de:2808` | Ada | AD106 | desktop | GeForce RTX 4060 |
| `10de:2820` | Ada | AD106 | laptop | GeForce RTX 4070 Laptop GPU |
| `10de:2860` | Ada | AD106 | laptop | GeForce RTX 4070 Laptop GPU |
| `10de:2882` | Ada | AD107 | desktop | GeForce RTX 4060 |
| `10de:28a0` | Ada | AD107 | laptop | GeForce RTX 4060 Laptop GPU |
| `10de:28a1` | Ada | AD107 | laptop | GeForce RTX 4050 Laptop GPU |
| `10de:28b0` | Ada | AD107 | desktop | RTX 2000 / 2000E Ada Generation |
| `10de:28b8` | Ada | AD107 | laptop | RTX 2000 Ada Laptop GPU |
| `10de:28e0` | Ada | AD107 | laptop | GeForce RTX 4060 Laptop GPU |
| `10de:28e1` | Ada | AD107 | laptop | GeForce RTX 4050 Laptop GPU |
| `10de:2420` | Ampere | GA103M | laptop | GeForce RTX 3080 Ti Mobile |
| `10de:2438` | Ampere | GA103GLM | laptop | RTX A5500 Laptop GPU |
| `10de:2460` | Ampere | GA103M | laptop | GeForce RTX 3080 Ti Laptop GPU |
| `10de:249f` | Ampere | GA104M | laptop | GA104M |
| `10de:24a4` | Ampere | GA104M | laptop | GA104M |
| `10de:24b7` | Ampere | GA104 | laptop | RTX A4000 Mobile |
| `10de:24b8` | Ampere | GA104 | laptop | RTX A3000 Mobile |
| `10de:24b9` | Ampere | GA104 | laptop | RTX A3000 12GB Laptop GPU |
| `10de:24ba` | Ampere | GA104 | laptop | RTX A4500 Laptop GPU |
| `10de:24bb` | Ampere | GA104 | laptop | RTX A3000 Laptop GPU |
| `10de:24df` | Ampere | GA104M | laptop | GA104M |
| `10de:24fa` | Ampere | GA104 | laptop | RTX A4500 Embedded GPU |
| `10de:2521` | Ampere | GA106M | laptop | GeForce RTX 3060 Laptop GPU |
| `10de:2561` | Ampere | GA106M | laptop | GeForce RTX 3060 Laptop GPU |
| `10de:2563` | Ampere | GA106 | laptop | GeForce RTX 3050 Ti Mobile / Max-Q |
| `10de:25a5` | Ampere | GA107 | laptop | GeForce RTX 3050 Mobile |
| `10de:25a6` | Ampere | GA107 | laptop | GeForce MX570 |
| `10de:25a7` | Ampere | GA107 | laptop | GeForce MX570 |
| `10de:25a9` | Ampere | GA107 | laptop | GeForce RTX 2050 |
| `10de:25aa` | Ampere | GA107M | laptop | GeForce MX570 A |
| `10de:25ab` | Ampere | GA107 | laptop | GeForce RTX 3050 4GB Laptop GPU |
| `10de:25ac` | Ampere | GA107 | laptop | GeForce RTX 3050 6GB Laptop GPU |
| `10de:25ad` | Ampere | GA107 | laptop | GeForce RTX 2050 |
| `10de:25b5` | Ampere | GA107GLM | laptop | RTX A4 Mobile |
| `10de:25b8` | Ampere | GA107 | laptop | RTX A2000 Mobile |
| `10de:25bb` | Ampere | GA107 | laptop | RTX A500 Laptop GPU |
| `10de:25bc` | Ampere | GA107 | laptop | RTX A1000 6GB Laptop GPU |
| `10de:25bd` | Ampere | GA107 | laptop | RTX A500 Laptop GPU |
| `10de:25e0` | Ampere | GA107 | laptop | GeForce RTX 3050 Ti Mobile |
| `10de:25e2` | Ampere | GA107 | laptop | GeForce RTX 3050 Mobile |
| `10de:25e5` | Ampere | GA107 | laptop | GeForce RTX 3050 Mobile |
| `10de:25ed` | Ampere | GA107 | laptop | GeForce RTX 2050 |
| `10de:25f9` | Ampere | GA107 | laptop | RTX A1000 Embedded GPU |
| `10de:25fa` | Ampere | GA107 | laptop | RTX A2000 Embedded GPU |
| `10de:25fb` | Ampere | GA107 | laptop | RTX A500 Embedded GPU |
| `10de:2730` | Ada | AD103 | laptop | RTX 5000 Ada Generation Laptop GPU |
| `10de:2770` | Ada | AD103 | laptop | RTX 5000 Ada Generation Embedded GPU |
| `10de:27a0` | Ada | AD104 | laptop | GeForce RTX 4080 Max-Q / Mobile |
| `10de:27ba` | Ada | AD104 | laptop | RTX 4000 Ada Generation Laptop GPU |
| `10de:27bb` | Ada | AD104 | laptop | RTX 3500 Ada Generation Laptop GPU |
| `10de:27fa` | Ada | AD104GLM | laptop | RTX 4000 Ada Generation Embedded GPU |
| `10de:27fb` | Ada | AD104 | laptop | RTX 3500 Ada Generation Embedded GPU |
| `10de:2822` | Ada | AD106M | laptop | GeForce RTX 3050 A Laptop GPU |
| `10de:2838` | Ada | AD106 | laptop | RTX 3000 Ada Generation Laptop GPU |
| `10de:2878` | Ada | AD106GLM | laptop | RTX 3000 Ada Generation Embedded GPU |
| `10de:28a3` | Ada | AD107M | laptop | GeForce RTX 3050 A Laptop GPU |
| `10de:28b9` | Ada | AD107 | laptop | RTX 1000 Ada Generation Laptop GPU |
| `10de:28ba` | Ada | AD107 | laptop | RTX 500 Ada Generation Laptop GPU |
| `10de:28bb` | Ada | AD107 | laptop | RTX 500 Ada Generation Laptop GPU |
| `10de:28e3` | Ada | AD107 | laptop | GeForce RTX 3050 A Laptop GPU |
| `10de:28f8` | Ada | AD107GLM | laptop | RTX 2000 Ada Generation Embedded GPU |
| `10de:2b85` | Blackwell | GB202 | desktop | GeForce RTX 5090 |
| `10de:2b87` | Blackwell | GB202 | desktop | GeForce RTX 5090 D |
| `10de:2b8c` | Blackwell | GB202 | desktop | GeForce RTX 5090 D v2 |
| `10de:2bb1` | Blackwell | GB202GL | desktop | RTX PRO 6000 Blackwell Workstation Edition |
| `10de:2bb3` | Blackwell | GB202GL | desktop | RTX PRO 5000 Blackwell |
| `10de:2bb4` | Blackwell | GB202GL | desktop | RTX PRO 6000 Blackwell Max-Q Workstation Edition |
| `10de:2bb5` | Blackwell | GB202GL | desktop | RTX PRO 6000 Blackwell Server Edition |
| `10de:2c02` | Blackwell | GB203 | desktop | GeForce RTX 5080 |
| `10de:2c05` | Blackwell | GB203 | desktop | GeForce RTX 5070 Ti |
| `10de:2c18` | Blackwell | GB203M | laptop | GeForce RTX 5090 Laptop GPU |
| `10de:2c19` | Blackwell | GB203M | laptop | GeForce RTX 5080 Laptop GPU |
| `10de:2c2c` | Blackwell | GB203 | desktop | GB6-256(N22W-ES-A1) |
| `10de:2c31` | Blackwell | GB203GL | desktop | RTX PRO 4500 Blackwell |
| `10de:2c33` | Blackwell | GB203GL | desktop | RTX PRO 4000 Blackwell SFF Edition |
| `10de:2c34` | Blackwell | GB203GL | desktop | RTX PRO 4000 Blackwell |
| `10de:2c38` | Blackwell | GB203GLM | laptop | RTX PRO 5000 Blackwell Generation Laptop GPU |
| `10de:2c39` | Blackwell | GB203GLM | laptop | RTX PRO 4000 Blackwell Generation Laptop GPU |
| `10de:2c58` | Blackwell | GB203M | laptop | GeForce RTX 5090 Laptop GPU |
| `10de:2c59` | Blackwell | GB203M | laptop | GeForce RTX 5080 Laptop GPU |
| `10de:2c77` | Blackwell | GB203GLM | laptop | RTX PRO 5000 Blackwell Embedded GPU |
| `10de:2c79` | Blackwell | GB203GLM | laptop | RTX PRO 4000 Blackwell Embedded GPU |
| `10de:2d04` | Blackwell | GB206 | desktop | GeForce RTX 5060 Ti |
| `10de:2d05` | Blackwell | GB206 | desktop | GeForce RTX 5060 |
| `10de:2d18` | Blackwell | GB206M | laptop | GeForce RTX 5070 Laptop GPU |
| `10de:2d19` | Blackwell | GB206M | laptop | GeForce RTX 5060 Laptop GPU |
| `10de:2d2c` | Blackwell | GB206 | desktop | GB6-128 (N22Y-ES-A1) |
| `10de:2d30` | Blackwell | GB206GL | desktop | RTX PRO 2000 Blackwell |
| `10de:2d39` | Blackwell | GB206GLM | laptop | RTX PRO 2000 Blackwell Generation Laptop GPU |
| `10de:2d58` | Blackwell | GB206M | laptop | GeForce RTX 5070 Laptop GPU |
| `10de:2d59` | Blackwell | GB206M | laptop | GeForce RTX 5060 Laptop GPU |
| `10de:2d79` | Blackwell | GB206GLM | laptop | RTX PRO 2000 Blackwell Embedded GPU |
| `10de:2d83` | Blackwell | GB207 | desktop | GeForce RTX 5050 |
| `10de:2d98` | Blackwell | GB207M | laptop | GeForce RTX 5050 Laptop GPU |
| `10de:2db8` | Blackwell | GB207GLM | laptop | RTX PRO 1000 Blackwell Generation Laptop GPU |
| `10de:2db9` | Blackwell | GB207GLM | laptop | RTX PRO 500 Blackwell Generation Laptop GPU |
| `10de:2dd8` | Blackwell | GB207M | laptop | GeForce RTX 5050 Laptop GPU |
| `10de:2df9` | Blackwell | GB207GLM | laptop | RTX PRO 500 Blackwell Embedded GPU |
| `10de:2f04` | Blackwell | GB205 | desktop | GeForce RTX 5070 |
| `10de:2f18` | Blackwell | GB205M | laptop | GeForce RTX 5070 Ti Laptop GPU |
| `10de:2f38` | Blackwell | GB205GLM | laptop | RTX PRO 3000 Blackwell Generation Laptop GPU |
| `10de:2f58` | Blackwell | GB205M | laptop | GeForce RTX 5070 Ti Laptop GPU |

</details>
