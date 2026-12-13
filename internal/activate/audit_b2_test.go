// SPDX-License-Identifier: MIT

package activate

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/noon-at-cgn/geforce-sriov/internal/booter"
	"github.com/noon-at-cgn/geforce-sriov/internal/config"
	"github.com/noon-at-cgn/geforce-sriov/internal/devices"
	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
)

// TestNativeTargetCardWithScaledTypeTableGetsLDPreload verifies Track 1A P0:
// native target PCI ID cards (0x2230 RTX A6000, 0x26b1 RTX 6000 Ada, 0x2bb5 RTX PRO 6000 BSE)
// have lpPlan.AnyIdentity == false, yet scaled vgpuConfig.xml rewrites <pgpu subsystemId=...>
// and requires LD_PRELOAD=libgeforce_sriov.so for GEFORCE_SRIOV_SUBSYSTEM_<addr> presentation
// on both systemd and Unraid/non-systemd hosts.
func TestNativeTargetCardWithScaledTypeTableGetsLDPreload(t *testing.T) {
	t.Run("systemd_RTX_A6000_0x2230_dropin_gets_LD_PRELOAD", func(t *testing.T) {
		fh := sys.NewFakeHost()
		pfBDF, _ := devices.ParsePF("0000:03:00.0")
		addFakeCard(fh, fakeCardSpec{
			bdf:         pfBDF.String(),
			deviceID:    0x2230, // Native RTX A6000 target PCI ID
			hasSRIOV:    true,
			totalVFs:    16,
			hwTotalVFs:  16,
			ariCapable:  true,
			sriovOffset: 4,
			sriovStride: 1,
		})
		vfMap := map[string][]string{
			pfBDF.String(): {"0000:03:00.4", "0000:03:00.5"},
		}
		wireStandardExecHandler(fh, vfMap)

		cfg := config.Default()
		cfg.BDFs = []devices.BDF{pfBDF}
		cfg.VFs = 2

		cards := []CardInfo{InspectCard(fh, pfBDF)}
		lp := PlanLivepatch(cfg, cards)
		if lp.AnyIdentity {
			t.Fatalf("expected lp.AnyIdentity == false for native RTX A6000 (0x2230)")
		}

		var out bytes.Buffer
		opts := fastOpts(&out)
		opts.GenerateTypeTable = func(context.Context) error {
			fh.AddFile(config.TypeTableXMLPath, "<vgpuconfig><pgpu><devId deviceId=\"0x2230\" subsystemId=\"0x1030\"/></pgpu></vgpuconfig>\n")
			fh.AddFile(config.VGPUDEnvPath,
				"NV_VGPU_CFG_FILE="+config.TypeTableXMLPath+"\n"+
					"GEFORCE_SRIOV_SUBSYSTEM_"+pfBDF.EnvSuffix()+"=0x1030\n")
			return nil
		}

		if err := Run(context.Background(), fh, cfg, opts); err != nil {
			t.Fatalf("Run failed on native RTX A6000 host: %v\nlog:\n%s", err, out.String())
		}

		dropInBytes, err := fh.ReadFile(vgpudDropInPath)
		if err != nil {
			t.Fatalf("expected %s to exist: %v", vgpudDropInPath, err)
		}
		dropIn := string(dropInBytes)
		wantPreload := "Environment=LD_PRELOAD=" + opts.withDefaults().HookPath
		if !strings.Contains(dropIn, wantPreload) {
			t.Fatalf("native RTX A6000 with scaled vgpuConfig.xml MUST include %q in drop-in:\n%s", wantPreload, dropIn)
		}
		if !strings.Contains(dropIn, "EnvironmentFile=-/var/lib/geforce-sriov/vgpud-type-table.env") {
			t.Fatalf("drop-in missing EnvironmentFile for vgpud-type-table.env:\n%s", dropIn)
		}
	})

	t.Run("unraid_RTX_6000_Ada_0x26b1_gets_NEED_IDENTITY_and_LD_PRELOAD", func(t *testing.T) {
		h := newUnraidFakeHost()
		pfBDF, _ := devices.ParsePF("0000:05:00.0")
		vfBDF := "0000:05:00.4"
		addFakeCard(h, fakeCardSpec{
			bdf:         pfBDF.String(),
			deviceID:    0x26b1, // Native RTX 6000 Ada target PCI ID
			hasSRIOV:    true,
			totalVFs:    12,
			hwTotalVFs:  12,
			ariCapable:  true,
			sriovOffset: 4,
			sriovStride: 1,
		})
		h.LookPaths["nvidia-vgpud"] = "/usr/bin/nvidia-vgpud"
		h.LookPaths["nvidia-vgpu-mgr"] = "/usr/bin/nvidia-vgpu-mgr"
		h.AddFile("/usr/lib/nvidia/sriov-manage", "#!/bin/sh\n")
		wireStandardExecHandler(h, map[string][]string{pfBDF.String(): {vfBDF}})
		baseExec := h.ExecHandler

		var vgpudEnv, mgrEnv []string
		h.ExecEnvHandler = func(env []string, _ string, name string, args []string) (sys.ExecResult, error) {
			if name == "sh" && len(args) >= 4 && args[3] == "/usr/bin/nvidia-vgpud" {
				vgpudEnv = append([]string(nil), env...)
				return sys.ExecResult{}, nil
			}
			if name == "sh" && len(args) >= 4 && args[3] == "/usr/bin/nvidia-vgpu-mgr" {
				mgrEnv = append([]string(nil), env...)
				h.AddFile("/proc/9001/comm", "nvidia-vgpu-mgr\n")
				return sys.ExecResult{Stdout: "9001\n"}, nil
			}
			return baseExec(name, args)
		}

		cfg := config.Default()
		cfg.BDFs = []devices.BDF{pfBDF}
		cfg.VFs = 1

		cards := []CardInfo{InspectCard(h, pfBDF)}
		lp := PlanLivepatch(cfg, cards)
		if lp.AnyIdentity {
			t.Fatalf("expected lp.AnyIdentity == false for native RTX 6000 Ada (0x26b1)")
		}

		var out bytes.Buffer
		opts := fastOpts(&out)
		opts.GenerateTypeTable = func(context.Context) error {
			h.AddFile(config.TypeTableXMLPath, "<vgpuconfig><pgpu><devId deviceId=\"0x26B1\" subsystemId=\"0x1030\"/></pgpu></vgpuconfig>\n")
			h.AddFile(config.VGPUDEnvPath,
				"NV_VGPU_CFG_FILE="+config.TypeTableXMLPath+"\n"+
					"GEFORCE_SRIOV_SUBSYSTEM_"+pfBDF.EnvSuffix()+"=0x1030\n")
			return nil
		}

		if err := Run(context.Background(), h, cfg, opts); err != nil {
			t.Fatalf("Run failed on Unraid native RTX 6000 Ada host: %v\nlog:\n%s", err, out.String())
		}

		launchEnvBytes, err := h.ReadFile(config.VGPUDLaunchEnvPath)
		if err != nil {
			t.Fatalf("expected %s to exist: %v", config.VGPUDLaunchEnvPath, err)
		}
		if !strings.Contains(string(launchEnvBytes), "NEED_IDENTITY=1\n") {
			t.Fatalf("expected NEED_IDENTITY=1 for native RTX 6000 Ada with scaled vgpuConfig.xml, got:\n%s", string(launchEnvBytes))
		}

		hasEnvPrefix := func(env []string, prefix string) bool {
			for _, kv := range env {
				if strings.HasPrefix(kv, prefix) {
					return true
				}
			}
			return false
		}
		if !hasEnvPrefix(vgpudEnv, "LD_PRELOAD="+opts.withDefaults().HookPath) {
			t.Fatalf("expected LD_PRELOAD in Unraid nvidia-vgpud env for native RTX 6000 Ada, got %v", vgpudEnv)
		}
		if !hasEnvPrefix(vgpudEnv, "GEFORCE_SRIOV_SUBSYSTEM_"+pfBDF.EnvSuffix()+"=0x1030") {
			t.Fatalf("expected GEFORCE_SRIOV_SUBSYSTEM override in Unraid nvidia-vgpud env, got %v", vgpudEnv)
		}
		if hasEnvPrefix(mgrEnv, "LD_PRELOAD=") {
			t.Fatalf("LD_PRELOAD must NEVER be passed to nvidia-vgpu-mgr, got %v", mgrEnv)
		}
	})

	t.Run("unraid_direct_launch_adds_LD_PRELOAD_when_subsystem_env_present_even_with_stale_NEED_IDENTITY_0", func(t *testing.T) {
		h := newUnraidFakeHost()
		pfBDF, _ := devices.ParsePF("0000:03:00.0")
		vfBDF := "0000:03:00.4"
		addFakeCard(h, fakeCardSpec{bdf: pfBDF.String(), deviceID: 0x2230, hasSRIOV: true, totalVFs: 4})
		addFakeVFs(h, pfBDF.String(), []string{vfBDF}, "nvidia", 0)
		// Stale launch env with NEED_IDENTITY=0, alongside scaled vgpud-type-table.env.
		h.AddFile(config.VGPUDLaunchEnvPath, "NEED_IDENTITY=0\nHOOK_PATH=/usr/local/lib/geforce-sriov/libgeforce_sriov.so\n")
		h.AddFile(config.VGPUDEnvPath, "NV_VGPU_CFG_FILE=/var/lib/geforce-sriov/vgpuConfig.xml\nGEFORCE_SRIOV_SUBSYSTEM_0000_03_00_0=0x1030\n")
		h.LookPaths["nvidia-vgpud"] = "/usr/bin/nvidia-vgpud"
		h.LookPaths["nvidia-vgpu-mgr"] = "/usr/bin/nvidia-vgpu-mgr"

		var vgpudEnv []string
		h.ExecEnvHandler = func(env []string, _ string, name string, args []string) (sys.ExecResult, error) {
			if name == "sh" && len(args) >= 4 && args[3] == "/usr/bin/nvidia-vgpud" {
				vgpudEnv = append([]string(nil), env...)
			}
			if name == "sh" && len(args) >= 4 && args[3] == "/usr/bin/nvidia-vgpu-mgr" {
				h.AddFile("/proc/5556/comm", "nvidia-vgpu-mgr\n")
			}
			return sys.ExecResult{Stdout: "5556\n"}, nil
		}

		var out bytes.Buffer
		if err := ensureDaemons(context.Background(), h, []CardInfo{InspectCard(h, pfBDF)}, fastOpts(&out)); err != nil {
			t.Fatalf("ensureDaemons direct failed: %v", err)
		}
		foundPreload := false
		for _, kv := range vgpudEnv {
			if kv == "LD_PRELOAD=/usr/local/lib/geforce-sriov/libgeforce_sriov.so" {
				foundPreload = true
			}
		}
		if !foundPreload {
			t.Fatalf("expected LD_PRELOAD when GEFORCE_SRIOV_SUBSYSTEM_* is present in vgpud-type-table.env, got %v", vgpudEnv)
		}
	})
}

// TestBeforeLoadDriverRunsBeforeHelperModprobes verifies Track 1A P1 / F-03:
// opts.BeforeLoadDriver (boot-heal) MUST execute BEFORE armCardsPreLoadCtx
// (`modprobe geforce_sriov_plm`) and BEFORE ensureLivepatch (`modprobe geforce_sriov`),
// so a freshly booted non-DKMS kernel heals helper modules before modprobing them.
func TestBeforeLoadDriverRunsBeforeHelperModprobes(t *testing.T) {
	fh := sys.NewFakeHost()
	pfBDF, _ := devices.ParsePF("0000:01:00.0")
	addFakeCard(fh, fakeCardSpec{
		bdf:        pfBDF.String(),
		deviceID:   0x2684, // RTX 4090 (Ada hidden-cap -> needs PLM + geforce_sriov)
		hasSRIOV:   false,
		ariCapable: true,
	})
	fh.AddFile("/usr/lib/nvidia/sriov-manage", "#!/bin/sh\n")

	// Mock PCI accessor with locked XVE PLMs so armCardsPreLoadCtx invokes modprobe geforce_sriov_plm.
	mockAcc := newMockPCIAccessor()
	mockAcc.initCard(pfBDF, nil, map[uint32]uint32{
		booter.RegPMCBoot42: 0x192000a1,
		booter.PLMSriovARI:  0x00000003, // locked -> triggers geforce_sriov_plm
		booter.PLMVFBAR1:    0x00000003,
		booter.PLMFeatOvr:   0x00000003,
	})
	withMockPCIAccessor(t, mockAcc)
	withMockPLMBooterPreparer(t, mockPLMBooterPreparer{})

	var events []string
	vfMap := map[string][]string{
		pfBDF.String(): {"0000:01:00.4", "0000:01:00.5"},
	}
	wireStandardExecHandler(fh, vfMap)
	origHandler := fh.ExecHandler
	fh.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
		if name == "modprobe" && len(args) > 0 && args[0] != "-r" {
			events = append(events, "modprobe:"+args[0])
			if args[0] == "geforce_sriov_plm" {
				// Simulate PLM unlock succeeding.
				mockAcc.bar0[pfBDF][booter.PLMSriovARI] = booter.PLMOpen
				mockAcc.bar0[pfBDF][booter.PLMVFBAR1] = booter.PLMOpen
				mockAcc.bar0[pfBDF][booter.PLMFeatOvr] = booter.PLMOpen
				return sys.ExecResult{}, nil
			}
		}
		if name == "modinfo" && len(args) > 0 && args[0] == "geforce_sriov_plm" {
			return sys.ExecResult{Stdout: "filename: /lib/modules/test/extra/geforce_sriov_plm.ko\n"}, nil
		}
		return origHandler(name, args)
	}

	cfg := config.Default()
	cfg.BDFs = []devices.BDF{pfBDF}
	cfg.VFs = 2

	var out bytes.Buffer
	opts := fastOpts(&out)
	opts.Stage = StageBeforeDaemons
	opts.BeforeLoadDriver = func(context.Context) {
		events = append(events, "BeforeLoadDriver")
	}

	if err := Run(context.Background(), fh, cfg, opts); err != nil {
		t.Fatalf("Run failed: %v\nlog:\n%s", err, out.String())
	}

	idxOf := func(ev string) int {
		for i, got := range events {
			if got == ev {
				return i
			}
		}
		return -1
	}
	healIdx := idxOf("BeforeLoadDriver")
	plmIdx := idxOf("modprobe:geforce_sriov_plm")
	lpIdx := idxOf("modprobe:geforce_sriov")
	nvIdx := idxOf("modprobe:nvidia")

	if healIdx < 0 {
		t.Fatalf("BeforeLoadDriver was never called; events=%v", events)
	}
	if plmIdx < 0 || lpIdx < 0 || nvIdx < 0 {
		t.Fatalf("expected plm, geforce_sriov, and nvidia modprobes; events=%v", events)
	}
	if !(healIdx < plmIdx && healIdx < lpIdx && healIdx < nvIdx) {
		t.Fatalf("BeforeLoadDriver (idx=%d) MUST run before geforce_sriov_plm (%d), geforce_sriov (%d), and nvidia (%d); events=%v",
			healIdx, plmIdx, lpIdx, nvIdx, events)
	}
}

// TestOSPLMBooterPreparerHostIsolation verifies F-07:
// osPLMBooterPreparer.Prepare delegates to booter.VerifyInstalledWithHost and
// booter.EnsureGspImageFromWithHost so an empty FakeHost never leaks real host /lib/firmware.
func TestOSPLMBooterPreparerHostIsolation(t *testing.T) {
	fh := sys.NewFakeHost()
	_, err := (osPLMBooterPreparer{}).Prepare(fh, booter.FamilyAD102, "620.70.04")
	if err == nil {
		t.Fatalf("expected osPLMBooterPreparer.Prepare to fail on empty FakeHost (must not leak real host /lib/firmware)")
	}
}
