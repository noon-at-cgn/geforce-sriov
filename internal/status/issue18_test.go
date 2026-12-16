package status

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/noon-at-cgn/geforce-sriov/internal/config"
	"github.com/noon-at-cgn/geforce-sriov/internal/driver"
)

func findCHIDWarnings(res CheckResult) []CheckItem {
	var out []CheckItem
	for _, it := range res.Items {
		if strings.HasSuffix(it.Subject, "-chid") {
			out = append(out, it)
		}
	}
	return out
}

func TestIssue18_CheckHeadlessCHIDSuppression(t *testing.T) {
	t.Run("minimal_fakehost_without_params_line_no_false_warn", func(t *testing.T) {
		h := newHealthyTwoGPUHost()
		res := EvaluateCheck(context.Background(), h, CheckOptions{})
		if !res.Ready || res.ExitCode != ExitOK {
			t.Fatalf("expected READY, got Ready=%v ExitCode=%d", res.Ready, res.ExitCode)
		}
		if warns := findCHIDWarnings(res); len(warns) != 0 {
			t.Fatalf("minimal FakeHost without RegistryDwordsPerDevice line must not warn, got %+v", warns)
		}
	})

	t.Run("warns_when_headless_pf_missing_live_suppression", func(t *testing.T) {
		h := newHealthyTwoGPUHost()
		h.AddFile("/proc/driver/nvidia/params", ""+
			"EnableGpuFirmware: 0\n"+
			"RegistryDwords: \"Rm4598628=0xbf5ae9c6\"\n"+
			"RegistryDwordsPerDevice: \"\"\n")

		res := EvaluateCheck(context.Background(), h, CheckOptions{})
		if !res.Ready || res.ExitCode != ExitOK {
			t.Fatalf("CHID warning must be non-blocking, got Ready=%v ExitCode=%d", res.Ready, res.ExitCode)
		}
		warns := findCHIDWarnings(res)
		if len(warns) != 2 {
			t.Fatalf("expected 2 non-blocking CHID warnings (one per headless PF), got %+v", warns)
		}
		for _, w := range warns {
			if w.OK || !w.Warn || !strings.Contains(w.Detail, "RmRcWatchdog=0") || !strings.Contains(w.Fix, "setup --skip-driver") {
				t.Fatalf("unexpected warning item: %+v", w)
			}
		}

		// DaemonReady mode must skip CHID warnings.
		dr := EvaluateCheck(context.Background(), h, CheckOptions{DaemonReady: true})
		if len(findCHIDWarnings(dr)) != 0 {
			t.Fatalf("--daemon-ready must skip CHID warnings, got %+v", findCHIDWarnings(dr))
		}
	})

	t.Run("unraid_fix_hint_mentions_unraid_sync", func(t *testing.T) {
		h := newHealthyTwoGPUHost()
		h.AddFile("/etc/unraid-version", "version=\"7.0.1\"\n")
		h.AddFile("/proc/driver/nvidia/params", ""+
			"EnableGpuFirmware: 0\n"+
			"RegistryDwords: \"Rm4598628=0xbf5ae9c6\"\n"+
			"RegistryDwordsPerDevice: \"\"\n")

		res := EvaluateCheck(context.Background(), h, CheckOptions{})
		warns := findCHIDWarnings(res)
		if len(warns) == 0 || !strings.Contains(warns[0].Fix, "unraid sync") {
			t.Fatalf("expected Unraid fix hint mentioning unraid sync, got %+v", warns)
		}
	})

	t.Run("clean_when_per_device_or_global_sets_both_keys", func(t *testing.T) {
		// Short BDF + full BDF + case-insensitive keys + hex values + per-device overriding global.
		h := newHealthyTwoGPUHost()
		h.AddFile("/proc/driver/nvidia/params", ""+
			"EnableGpuFirmware: 0\n"+
			"RegistryDwords: \"Rm4598628=0xbf5ae9c6;RmRcWatchdog=1\"\n"+
			"RegistryDwordsPerDevice: \"pci=03:00;rmrcwatchdog=0x0;RMDisableScrubOnFree=0x1;pci=0000:04:00.0;RmRcWatchdog=0;RMDisableScrubOnFree=1\"\n")

		res := EvaluateCheck(context.Background(), h, CheckOptions{})
		if warns := findCHIDWarnings(res); len(warns) != 0 {
			t.Fatalf("expected clean check with live per-device suppression, got %+v", warns)
		}

		// Global RegistryDwords sets both keys (e.g. >1024B hoisted server) -> also clean.
		hGlobal := newHealthyTwoGPUHost()
		hGlobal.AddFile("/proc/driver/nvidia/params", ""+
			"EnableGpuFirmware: 0\n"+
			"RegistryDwords: \"Rm4598628=0xbf5ae9c6;RmRcWatchdog=0;RMDisableScrubOnFree=1\"\n"+
			"RegistryDwordsPerDevice: \"\"\n")
		resG := EvaluateCheck(context.Background(), hGlobal, CheckOptions{})
		if warns := findCHIDWarnings(resG); len(warns) != 0 {
			t.Fatalf("expected clean check with global suppression, got %+v", warns)
		}

		// Per-device re-enabling RmRcWatchdog=1 overrides global RmRcWatchdog=0 -> warns on that GPU only.
		hOverride := newHealthyTwoGPUHost()
		hOverride.AddFile("/proc/driver/nvidia/params", ""+
			"EnableGpuFirmware: 0\n"+
			"RegistryDwords: \"Rm4598628=0xbf5ae9c6;RmRcWatchdog=0;RMDisableScrubOnFree=1\"\n"+
			"RegistryDwordsPerDevice: \"pci=0000:04:00.0;RmRcWatchdog=1\"\n")
		resO := EvaluateCheck(context.Background(), hOverride, CheckOptions{})
		warnsO := findCHIDWarnings(resO)
		if len(warnsO) != 1 || warnsO[0].Subject != "0000:04:00.0-chid" {
			t.Fatalf("expected 1 warning on 0000:04:00.0 where per-device overrides global, got %+v", warnsO)
		}
	})

	t.Run("clean_when_host_display_or_host_cuda_active", func(t *testing.T) {
		h := newHealthyTwoGPUHost()
		h.AddFile(config.DefaultConfigPath, ""+
			"bdfs=0000:03:00.0,0000:04:00.0\n"+
			"vfs=2\n"+
			"host_cuda=on\n"+
			"type.0000:03:00.0=943\n"+
			"type.0000:04:00.0=1519\n")
		h.AddFile("/proc/driver/nvidia/params", ""+
			"EnableGpuFirmware: 0\n"+
			"RegistryDwords: \"Rm4598628=0xbf5ae9c6\"\n"+
			"RegistryDwordsPerDevice: \"\"\n")

		res := EvaluateCheck(context.Background(), h, CheckOptions{})
		if warns := findCHIDWarnings(res); len(warns) != 0 {
			t.Fatalf("host_cuda=on GPUs must not warn on missing headless CHID suppression, got %+v", warns)
		}
	})

	t.Run("sysfs_per_device_fallback_used_when_proc_has_global_only", func(t *testing.T) {
		h := newHealthyTwoGPUHost()
		h.AddFile("/proc/driver/nvidia/params", ""+
			"EnableGpuFirmware: 0\n"+
			"RegistryDwords: \"Rm4598628=0xbf5ae9c6\"\n")
		h.AddFile("/sys/module/nvidia/parameters/NVreg_RegistryDwordsPerDevice",
			"pci=0000:03:00.0;RmRcWatchdog=0;RMDisableScrubOnFree=1;pci=0000:04:00.0;RmRcWatchdog=0;RMDisableScrubOnFree=1\n")

		globalRaw, perDevRaw, avail := readLiveNvidiaRegistryDwords(h)
		if !avail || globalRaw != "Rm4598628=0xbf5ae9c6" || !strings.Contains(perDevRaw, "pci=0000:03:00.0") {
			t.Fatalf("expected sysfs per-device fallback alongside proc global, got avail=%v global=%q perDev=%q", avail, globalRaw, perDevRaw)
		}
		res := EvaluateCheck(context.Background(), h, CheckOptions{})
		if warns := findCHIDWarnings(res); len(warns) != 0 {
			t.Fatalf("expected clean check when sysfs NVreg_RegistryDwordsPerDevice supplies suppression, got %+v", warns)
		}

		// Partial sysfs coverage: only 03:00.0 suppressed -> must warn only on 04:00.0.
		h.AddFile("/sys/module/nvidia/parameters/NVreg_RegistryDwordsPerDevice",
			"pci=0000:03:00.0;RmRcWatchdog=0;RMDisableScrubOnFree=1\n")
		resPartial := EvaluateCheck(context.Background(), h, CheckOptions{})
		warnsPartial := findCHIDWarnings(resPartial)
		if len(warnsPartial) != 1 || warnsPartial[0].Subject != "0000:04:00.0-chid" {
			t.Fatalf("expected 1 warning on 0000:04:00.0 only, got %+v", warnsPartial)
		}
	})
}

func TestIssue18_CheckHostUseCHIDContention(t *testing.T) {
	setupSingleGPU := func(cfgText string, maxInst string) *CheckResult {
		h := newHealthyTwoGPUHost()
		h.AddFile(config.DefaultConfigPath, cfgText)
		h.AddFile("/sys/bus/pci/devices/0000:03:00.0/boot_vga", "1\n")
		h.AddFile("/sys/bus/pci/devices/0000:03:00.4/mdev_supported_types/nvidia-1521/description",
			"num_heads=4, frl_config=60, framebuffer=4096M, max_resolution=7680x4320, max_instance="+maxInst+"\n")
		res := EvaluateCheck(context.Background(), h, CheckOptions{})
		return &res
	}

	t.Run("warns_on_desktop_plus_power_of_2_full_capacity", func(t *testing.T) {
		res := setupSingleGPU(
			"bdfs=0000:03:00.0\nvfs=4\nhost_display=desktop\ntype.0000:03:00.0=1521\n",
			"4",
		)
		warns := findCHIDWarnings(*res)
		if len(warns) != 1 || !warns[0].Warn || !strings.Contains(warns[0].Detail, "power-of-2") || !strings.Contains(warns[0].Detail, "0x51") {
			t.Fatalf("expected power-of-2 host display CHID contention warning, got %+v", warns)
		}
	})

	t.Run("warns_on_host_cuda_plus_1x_full_capacity", func(t *testing.T) {
		res := setupSingleGPU(
			"bdfs=0000:03:00.0\nvfs=1\nhost_cuda=on\ntype.0000:03:00.0=1521\n",
			"1",
		)
		warns := findCHIDWarnings(*res)
		if len(warns) != 1 || !warns[0].Warn {
			t.Fatalf("expected host_cuda 1/1 power-of-2 CHID contention warning, got %+v", warns)
		}
		if strings.Contains(warns[0].Fix, "leave 1 VF unused") {
			t.Fatalf("max_instance=1 must not advise 'leave 1 VF unused', got %q", warns[0].Fix)
		}
		if !strings.Contains(warns[0].Fix, "host_display=off and host_cuda=off") {
			t.Fatalf("max_instance=1 fix should advise disabling host display/CUDA, got %q", warns[0].Fix)
		}
	})

	t.Run("vfio_v2_vgpuConfig_xml_and_type_auto_fallback", func(t *testing.T) {
		// Real R620 / VFIO-v2 host: NO mdev_supported_types dir, default type=auto
		// (cardType==0) with live current_vgpu_type=1521 on VF 0000:04:00.2 and
		// maxVgpus=4 in /usr/share/nvidia/vgpu/vgpuConfig.xml.
		h := newHealthyTwoGPUHost()
		_ = h.Remove(config.TypeTableXMLPath)
		h.AddFile(config.DefaultConfigPath, "bdfs=0000:04:00.0\nvfs=4\nhost_display=desktop\n")
		h.AddFile("/sys/bus/pci/devices/0000:04:00.0/boot_vga", "1\n")
		h.AddFile("/sys/bus/pci/devices/0000:04:00.2/nvidia/current_vgpu_type", "1521\n")
		h.AddFile("/usr/share/nvidia/vgpu/vgpuConfig.xml", `<?xml version="1.0"?>
<vgpuconfig>
  <vgpuType id="1521" name="NVIDIA RTX PRO 6000 Blackwell DC-4Q">
    <framebuffer>0x100000000</framebuffer>
  </vgpuType>
  <pgpu>
    <devId deviceId="0x2bb5" subsystemId="0x204e"/>
    <supportedVgpu vgpuId="1521"><maxVgpus>4</maxVgpus></supportedVgpu>
  </pgpu>
</vgpuconfig>`)

		res := EvaluateCheck(context.Background(), h, CheckOptions{})
		warns := findCHIDWarnings(res)
		if len(warns) != 1 || !warns[0].Warn || !strings.Contains(warns[0].Detail, "type 1521") || !strings.Contains(warns[0].Detail, "(4/4 VFs)") {
			t.Fatalf("expected VFIO-v2 vgpuConfig.xml + type=auto CHID contention warning, got %+v", warns)
		}
	})

	t.Run("silent_on_non_power_of_2_profile", func(t *testing.T) {
		res := setupSingleGPU(
			"bdfs=0000:03:00.0\nvfs=6\nhost_display=desktop\ntype.0000:03:00.0=1521\n",
			"6",
		)
		if warns := findCHIDWarnings(*res); len(warns) != 0 {
			t.Fatalf("non-power-of-2 max_instance=6 must not warn, got %+v", warns)
		}
	})

	t.Run("silent_when_leaving_one_vf_unused", func(t *testing.T) {
		res := setupSingleGPU(
			"bdfs=0000:03:00.0\nvfs=3\nhost_display=desktop\ntype.0000:03:00.0=1521\n",
			"4",
		)
		if warns := findCHIDWarnings(*res); len(warns) != 0 {
			t.Fatalf("vfs=3 < max_instance=4 must not warn, got %+v", warns)
		}
	})

	t.Run("skipped_in_daemon_ready_mode", func(t *testing.T) {
		h := newHealthyTwoGPUHost()
		h.AddFile(config.DefaultConfigPath, "bdfs=0000:03:00.0\nvfs=4\nhost_display=desktop\ntype.0000:03:00.0=1521\n")
		h.AddFile("/sys/bus/pci/devices/0000:03:00.0/boot_vga", "1\n")
		h.AddFile("/sys/bus/pci/devices/0000:03:00.4/mdev_supported_types/nvidia-1521/description",
			"framebuffer=4096M, max_instance=4\n")
		res := EvaluateCheck(context.Background(), h, CheckOptions{DaemonReady: true})
		if warns := findCHIDWarnings(res); len(warns) != 0 {
			t.Fatalf("--daemon-ready must skip CHID contention warnings, got %+v", warns)
		}
	})
}

func TestV065_BuildRecordPatchSpecStalenessAndVerboseModprobe(t *testing.T) {
	ctx := context.Background()

	makeBuildRec := func(patchSpecHash, srcHash string) string {
		rec := config.BuildRecord{
			Kernel:              "7.0.14-16-pve",
			DriverVersion:       "620.70.04",
			ModuleSHA256:        shaHex("patched-nvidia-ko-bytes"),
			VFCountCfg:          true,
			LiveMigration:       true,
			DCUnlocks:           true,
			BlackwellMIG:        true,
			HetShortfall:        true,
			P2P:                 config.P2POff,
			PatchSpecHash:       patchSpecHash,
			SourcePatchesSHA256: srcHash,
		}
		return string(config.FormatBuildRecord(rec))
	}

	matchingPlan := driver.PatchPlan{
		Major:         620,
		VFCountCfg:    true,
		LiveMigration: true,
		DCUnlocks:     true,
		BlackwellMIG:  true,
		HetShortfall:  true,
		P2P:           config.P2POff,
	}
	matchingPatchSpec := driver.ComputePatchSpecHash(matchingPlan)
	matchingCfg := config.Default()
	matchingCfg.HostDisplay = config.HostDisplayOff
	matchingCfg.HostCUDA = false
	matchingCfg.P2P = config.P2POff
	matchingSrcHash := driver.ComputeSourcePatchesHash(matchingCfg, "620.70.04", "", nil)

	t.Run("stale_064_patch_spec_warns_in_status_and_check", func(t *testing.T) {
		h := newHealthyTwoGPUHost()
		recTxt := makeBuildRec("0000000000000000000000000000000000000000000000000000000000000640", matchingSrcHash)
		h.AddFile(config.DriverBuildPath, recTxt)
		h.AddFile(config.DriverBuildPathForKernel(h.Kernel), recTxt)

		res := EvaluateCheck(ctx, h, CheckOptions{})
		if !res.Ready || res.ExitCode != ExitOK {
			t.Fatalf("stale patch spec warning must be non-blocking, got Ready=%v ExitCode=%d", res.Ready, res.ExitCode)
		}
		foundWarn := false
		for _, it := range res.Items {
			if it.Subject == "driver-module" && !it.OK && it.Warn && strings.Contains(it.Detail, "older binary patch spec") {
				foundWarn = true
			}
		}
		if !foundWarn {
			t.Fatalf("expected non-blocking WARN driver-module for stale 0.6.4 PatchSpecHash, got %+v", res.Items)
		}

		// DaemonReady skips the staleness warning.
		dr := EvaluateCheck(ctx, h, CheckOptions{DaemonReady: true})
		for _, it := range dr.Items {
			if it.Subject == "driver-module" && it.Warn {
				t.Fatalf("--daemon-ready must skip stale patch spec warning, got %+v", it)
			}
		}

		// Status output surfaces warning and rebuild next action.
		var out, errBuf bytes.Buffer
		rc := RunStatusArgs(ctx, h, "0.6.5", nil, &out, &errBuf)
		if rc != ExitOK {
			t.Fatalf("status rc=%d err=%s", rc, errBuf.String())
		}
		txt := out.String()
		if !strings.Contains(txt, "older binary patch spec") || !strings.Contains(txt, "sudo geforce-sriov rebuild") {
			t.Fatalf("expected stale patch spec warning and rebuild hint in status output:\n%s", txt)
		}
	})

	t.Run("stale_source_patches_sha256_warns", func(t *testing.T) {
		h := newHealthyTwoGPUHost()
		recTxt := makeBuildRec(matchingPatchSpec, "0000000000000000000000000000000000000000000000000000000000000640")
		h.AddFile(config.DriverBuildPath, recTxt)
		h.AddFile(config.DriverBuildPathForKernel(h.Kernel), recTxt)

		res := EvaluateCheck(ctx, h, CheckOptions{})
		foundWarn := false
		for _, it := range res.Items {
			if it.Subject == "driver-module" && !it.OK && it.Warn && strings.Contains(it.Detail, "older kernel source patches") {
				foundWarn = true
			}
		}
		if !foundWarn {
			t.Fatalf("expected non-blocking WARN driver-module for stale SourcePatchesSHA256, got %+v", res.Items)
		}
	})

	t.Run("matching_065_build_record_is_clean", func(t *testing.T) {
		h := newHealthyTwoGPUHost()
		recTxt := makeBuildRec(matchingPatchSpec, matchingSrcHash)
		h.AddFile(config.DriverBuildPath, recTxt)
		h.AddFile(config.DriverBuildPathForKernel(h.Kernel), recTxt)

		res := EvaluateCheck(ctx, h, CheckOptions{})
		for _, it := range res.Items {
			if it.Subject == "driver-module" && (!it.OK || it.Warn) {
				t.Fatalf("matching 0.6.5 BuildRecord must report OK driver-module, got %+v", it)
			}
		}
	})

	t.Run("status_verbose_prints_all_registry_modprobe_lines", func(t *testing.T) {
		h := newHealthyTwoGPUHost()
		h.AddFile(driver.ModprobeRegistryPath, ""+
			"options nvidia NVreg_RegistryDwords=\"Rm4598628=0xbf5ae9c6\"\n"+
			"options nvidia NVreg_RegistryDwordsPerDevice=\"pci=0000:03:00.0;RmRcWatchdog=0;RMDisableScrubOnFree=1\"\n")

		var out, errBuf bytes.Buffer
		rc := RunStatusArgs(ctx, h, "0.6.5", []string{"--verbose"}, &out, &errBuf)
		if rc != ExitOK {
			t.Fatalf("status --verbose rc=%d err=%s", rc, errBuf.String())
		}
		txt := out.String()
		if !strings.Contains(txt, "NVreg_RegistryDwords=\"Rm4598628=0xbf5ae9c6\"") ||
			!strings.Contains(txt, "NVreg_RegistryDwordsPerDevice=\"pci=0000:03:00.0;RmRcWatchdog=0;RMDisableScrubOnFree=1\"") {
			t.Fatalf("status --verbose must print ALL lines of geforce-sriov-registry.conf, got:\n%s", txt)
		}
	})
}
