package setup

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"

	"github.com/noon-at-cgn/geforce-sriov/internal/booter"
	"github.com/noon-at-cgn/geforce-sriov/internal/config"
	"github.com/noon-at-cgn/geforce-sriov/internal/devices"
	"github.com/noon-at-cgn/geforce-sriov/internal/driver"
	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
	"github.com/noon-at-cgn/geforce-sriov/internal/unraid"
)

func newUnraidConvergenceHost(t *testing.T, stageCUDALibs, stageDesktopLibs bool) *sys.FakeHost {
	t.Helper()
	h := sys.NewFakeHost()
	delete(h.Dirs, "/run/systemd/system")
	h.UID = 0
	h.Kernel = "6.12.24-Unraid"
	h.Boot = "unraid-conv-boot-1"
	h.AddFile("/etc/unraid-version", "version=\"7.0.1\"\n")
	h.AddFile("/proc/modules", "nvidia 100 0 - Live 0x0\next4 100 1 - Live 0x0\n")
	_ = h.MkdirAll("/boot/config", 0o755)
	h.AddFile(unraid.GoScriptPath, "#!/bin/bash\n/usr/local/sbin/emhttp &\n")
	h.AddFile(unraid.DomainCfgPath, "SERVICE=\"enable\"\nMEDIADIR=\"/mnt/user/isos\"\n")
	h.AddFile(unraid.SyslinuxCfgPath, "label Unraid OS\n  append initrd=/bzroot\n")

	addFakeGPU(h, "0000:04:00.0", 0x2d04, false, 16) // Blackwell
	realDev := "/sys/devices/pci0000:00/0000:00:01.0/0000:04:00.0"
	h.AddSymlink(realDev+"/driver", "../../../../bus/pci/drivers/nvidia")
	h.AddFile(realDev+"/sriov_numvfs", "0\n")
	bwBDF, _ := devices.ParsePF("0000:04:00.0")

	driverVer := "580.159.01"
	nvKO := []byte("PREBUILT-UNRAID-NV-KO")
	nvSum := sha256.Sum256(nvKO)
	nvSHA := hex.EncodeToString(nvSum[:])
	h.AddFileBytes("/lib/modules/"+h.Kernel+"/updates/dkms/nvidia.ko", nvKO, 0o644)
	h.AddFileBytes("/lib/modules/"+h.Kernel+"/updates/dkms/nvidia-vgpu-vfio.ko", []byte("VFIO-KO"), 0o644)
	h.AddFileBytes("/lib/modules/"+h.Kernel+"/updates/dkms/nvidia-uvm.ko", []byte("UVM-KO"), 0o644)
	h.AddFileBytes("/lib/modules/"+h.Kernel+"/updates/dkms/geforce_sriov.ko", []byte("HELPER-KO"), 0o644)
	h.AddFileBytes("/usr/lib64/libnvidia-vgpu.so."+driverVer, []byte("PLUGIN"), 0o755)
	h.AddFileBytes("/usr/local/bin/geforce-sriov", []byte("BIN"), 0o755)
	h.AddFileBytes("/usr/local/lib/geforce-sriov/libgeforce_sriov.so", []byte("HOOK"), 0o755)
	h.AddFile("/usr/bin/nvidia-vgpud", "#!/bin/sh\n")
	h.AddFile("/usr/bin/nvidia-vgpu-mgr", "#!/bin/sh\n")
	h.AddFile("/proc/999/comm", "nvidia-vgpu-mgr\n")

	var manifest strings.Builder
	if stageCUDALibs {
		cudaPath := "/usr/lib64/libcuda.so.580.159.03"
		cudaBytes := []byte("CUDA-SO")
		h.AddFileBytes(cudaPath, cudaBytes, 0o755)
		h.AddSymlink("/usr/lib64/libcuda.so.1", "libcuda.so.580.159.03")
		sum := sha256.Sum256(cudaBytes)
		manifest.WriteString("f " + hex.EncodeToString(sum[:]) + " " + cudaPath + "\n")
		manifest.WriteString("l libcuda.so.580.159.03 /usr/lib64/libcuda.so.1\n")
	}
	if stageDesktopLibs {
		eglPath := "/usr/lib64/libEGL_nvidia.so.580.159.03"
		glxPath := "/usr/lib64/libGLX_nvidia.so.580.159.03"
		eglBytes := []byte("EGL-SO")
		glxBytes := []byte("GLX-SO")
		h.AddFileBytes(eglPath, eglBytes, 0o755)
		h.AddFileBytes(glxPath, glxBytes, 0o755)
		eglSum := sha256.Sum256(eglBytes)
		glxSum := sha256.Sum256(glxBytes)
		manifest.WriteString("f " + hex.EncodeToString(eglSum[:]) + " " + eglPath + "\n")
		manifest.WriteString("f " + hex.EncodeToString(glxSum[:]) + " " + glxPath + "\n")
	}
	if manifest.Len() > 0 {
		h.AddFile("/var/lib/geforce-sriov/nvlibs-manifest", manifest.String())
	}

	wantCfg := config.Default()
	wantCfg.BDFs = []devices.BDF{bwBDF}
	wantCfg.HostCUDA = true
	wantCfg.GuestTools = false
	wantPlan := driver.BuildPatchPlan(580, []driver.CardInfo{{BDF: bwBDF, Device: devices.Entry(0x2d04), HWTotalVFs: 16}}, wantCfg)
	srcHash := driver.ComputeSourcePatchesHash(wantCfg, driverVer, "580.159.03", nil)
	rec := config.BuildRecord{
		Kernel:              h.Kernel,
		DriverVersion:       driverVer,
		ModuleSHA256:        nvSHA,
		AdaPlacement:        true,
		AdaSlot:             true,
		LiveMigration:       true,
		DCUnlocks:           true,
		HetShortfall:        true,
		P2P:                 config.P2POff,
		GrCaps:              true,
		ClientAccept:        true,
		TypeTableRows:       driver.TypeTableRowsForMajor(580),
		PatchSpecHash:       driver.ComputePatchSpecHash(wantPlan),
		SourcePatchesSHA256: srcHash,
		LinuxPkgVersion:     "580.159.03",
		LinuxPkgPath:        "/work/NVIDIA-Linux-x86_64-580.159.03-grid.run",
	}
	h.AddFileBytes(config.DriverBuildPath, config.FormatBuildRecord(rec), 0o644)
	return h
}

// Track 1A P2-1: Unraid setup with host_cuda=off (both full and --skip-driver)
// must preserve pre-bundled host CUDA libraries (matching hostmods.go keeping
// nvidia-uvm.ko) so toggling --host-cuda on later succeeds without --bundle.
func TestUnraidSetupPreservesPrebundledCUDALibsOnHostCUDAOffAndAllowsLaterEnable(t *testing.T) {
	h := newUnraidConvergenceHost(t, true, true)
	rt := runtimeOpts{binDir: "/usr/local/bin", hookPath: "/usr/local/lib/geforce-sriov/libgeforce_sriov.so"}

	// 1. Default setup (host_cuda=off, host_display=off) must keep CUDA libs and prune desktop libs.
	var out, errOut bytes.Buffer
	rc := runWithOpts(context.Background(), h, &fakePatcher{},
		[]string{"--yes", "--host-cuda", "off", "--guest-tools", "off"},
		nil, &out, &errOut, rt,
	)
	if rc != ExitOK {
		t.Fatalf("Unraid setup host_cuda=off failed (rc=%d)\nstdout:\n%s\nstderr:\n%s", rc, out.String(), errOut.String())
	}
	if _, err := h.Stat("/usr/lib64/libcuda.so.580.159.03"); err != nil {
		t.Fatalf("expected pre-bundled libcuda.so preserved on Unraid host_cuda=off: %v", err)
	}
	if _, err := h.Lstat("/usr/lib64/libcuda.so.1"); err != nil {
		t.Fatalf("expected pre-bundled libcuda.so.1 preserved on Unraid host_cuda=off: %v", err)
	}
	if _, err := h.Stat("/var/lib/geforce-sriov/nvlibs-manifest"); err != nil {
		t.Fatalf("expected nvlibs-manifest preserved on Unraid host_cuda=off: %v", err)
	}
	if _, err := h.Stat("/usr/lib64/libEGL_nvidia.so.580.159.03"); err == nil {
		t.Fatalf("expected desktop-only libEGL_nvidia.so pruned when host_display=off")
	}

	// 2. --skip-driver with host_cuda=off must ALSO preserve pre-bundled CUDA libs on Unraid
	//    (add a leftover desktop lib to prove desktop libs are still pruned while CUDA survives).
	eglPath := "/usr/lib64/libEGL_nvidia.so.580.159.03"
	eglBytes := []byte("EGL-SO")
	h.AddFileBytes(eglPath, eglBytes, 0o755)
	eglSum := sha256.Sum256(eglBytes)
	curManifest, _ := h.ReadFile("/var/lib/geforce-sriov/nvlibs-manifest")
	h.AddFile("/var/lib/geforce-sriov/nvlibs-manifest", string(curManifest)+"f "+hex.EncodeToString(eglSum[:])+" "+eglPath+"\n")
	// Keep nvidia loaded with VFs already active so step 2 runs the --skip-driver host-lib branch cleanly.
	h.AddFile("/sys/devices/pci0000:00/0000:00:01.0/0000:04:00.0/sriov_numvfs", "4\n")
	out.Reset()
	errOut.Reset()
	rc = runWithOpts(context.Background(), h, &fakePatcher{},
		[]string{"--yes", "--skip-driver", "--host-cuda", "off", "--guest-tools", "off"},
		nil, &out, &errOut, rt,
	)
	if rc != ExitOK {
		t.Fatalf("Unraid setup --skip-driver host_cuda=off failed (rc=%d)\nstdout:\n%s\nstderr:\n%s", rc, out.String(), errOut.String())
	}
	if _, err := h.Stat("/usr/lib64/libcuda.so.580.159.03"); err != nil {
		t.Fatalf("expected pre-bundled libcuda.so preserved under Unraid --skip-driver host_cuda=off: %v", err)
	}
	if _, err := h.Stat(eglPath); err == nil {
		t.Fatalf("expected desktop-only libEGL_nvidia.so pruned under Unraid --skip-driver host_cuda=off")
	}

	// 3. Toggling --host-cuda on later without --bundle succeeds immediately using preserved libs!
	out.Reset()
	errOut.Reset()
	rc = runWithOpts(context.Background(), h, &fakePatcher{},
		[]string{"--yes", "--host-cuda", "on", "--guest-tools", "off"},
		nil, &out, &errOut, rt,
	)
	if rc != ExitOK {
		t.Fatalf("Unraid setup --host-cuda on after host_cuda=off failed (rc=%d)\nstdout:\n%s\nstderr:\n%s", rc, out.String(), errOut.String())
	}
	cfgRaw, err := h.ReadFile(config.DefaultConfigPath)
	if err != nil || !strings.Contains(string(cfgRaw), "host_cuda=on") {
		t.Fatalf("expected host_cuda=on in config, err=%v raw=%q", err, string(cfgRaw))
	}
}

// Track 1A P2-1 + Track 3 P2-2: Unraid host-libs preflight must run BEFORE
// writeConfigWithBackup (leaving /etc/geforce-sriov/config untouched on failure),
// and hasPrebundledUnraidHostLibs must check CUDA and desktop libraries separately.
func TestUnraidHostLibsPreflightBeforeConfigWriteAndManifestGranularity(t *testing.T) {
	t.Run("missing_libs_leaves_config_untouched", func(t *testing.T) {
		h := newUnraidConvergenceHost(t, false, false)
		bwBDF, _ := devices.ParsePF("0000:04:00.0")
		origCfg := config.Default()
		origCfg.BDFs = []devices.BDF{bwBDF}
		origCfg.HostCUDA = false
		origCfg.GuestTools = false
		origBytes, err := config.Format(origCfg)
		if err != nil {
			t.Fatalf("Format origCfg: %v", err)
		}
		h.AddFileBytes(config.DefaultConfigPath, origBytes, 0o644)

		rt := runtimeOpts{binDir: "/usr/local/bin", hookPath: "/usr/local/lib/geforce-sriov/libgeforce_sriov.so"}

		// 1. Full CLI run refuses without mutating config.
		var out, errOut bytes.Buffer
		rc := runWithOpts(context.Background(), h, &fakePatcher{},
			[]string{"--yes", "--host-cuda", "on", "--guest-tools", "off"},
			nil, &out, &errOut, rt,
		)
		if rc != ExitRefused && rc != ExitFail {
			t.Fatalf("expected non-zero refusal/failure when Unraid host CUDA libs are missing, got rc=%d\nstdout:\n%s\nstderr:\n%s", rc, out.String(), errOut.String())
		}
		afterBytes, err := h.ReadFile(config.DefaultConfigPath)
		if err != nil || !bytes.Equal(afterBytes, origBytes) {
			t.Fatalf("config was mutated despite missing Unraid host libs! err=%v\nbefore:\n%s\nafter:\n%s", err, origBytes, afterBytes)
		}

		// 2. Direct applyPlan invocation ALSO fails before writeConfigWithBackup mutates config!
		snap := detectHost(context.Background(), h, Flags{Yes: true})
		plan := &SetupPlan{
			Config: origCfg,
			Yes:    true,
		}
		plan.Config.HostCUDA = true
		out.Reset()
		errOut.Reset()
		rc = applyPlan(context.Background(), h, &fakePatcher{}, snap, plan, &out, &errOut, rt)
		if rc != ExitFail {
			t.Fatalf("expected applyPlan ExitFail when Unraid host CUDA libs are missing, got rc=%d\nstdout:\n%s\nstderr:\n%s", rc, out.String(), errOut.String())
		}
		afterApply, err := h.ReadFile(config.DefaultConfigPath)
		if err != nil || !bytes.Equal(afterApply, origBytes) {
			t.Fatalf("applyPlan mutated config before Unraid host-libs preflight! err=%v\nbefore:\n%s\nafter:\n%s", err, origBytes, afterApply)
		}
		if _, err := h.Stat(config.DefaultConfigPath + ".bak"); err == nil {
			t.Fatalf("config.bak must not be created when Unraid host-libs preflight fails")
		}
	})

	t.Run("hasPrebundledUnraidHostLibs_separates_cuda_and_desktop", func(t *testing.T) {
		// CUDA-only manifest must NOT satisfy WantHostDesktop().
		hCUDA := newUnraidConvergenceHost(t, true, false)
		cfgCUDAOnly := config.Default()
		cfgCUDAOnly.HostCUDA = true
		cfgCUDAOnly.HostDisplay = config.HostDisplayOff
		if !hasPrebundledUnraidHostLibs(hCUDA, cfgCUDAOnly, "580.159.03") {
			t.Fatalf("expected CUDA-only manifest to satisfy HostCUDA=true")
		}
		cfgDeskOnly := config.Default()
		cfgDeskOnly.HostCUDA = false
		cfgDeskOnly.HostDisplay = config.HostDisplayDesktop
		if hasPrebundledUnraidHostLibs(hCUDA, cfgDeskOnly, "580.159.03") {
			t.Fatalf("CUDA-only nvlibs-manifest must NOT satisfy HostDisplay=desktop")
		}
		cfgBoth := config.Default()
		cfgBoth.HostCUDA = true
		cfgBoth.HostDisplay = config.HostDisplayDesktop
		if hasPrebundledUnraidHostLibs(hCUDA, cfgBoth, "580.159.03") {
			t.Fatalf("CUDA-only nvlibs-manifest must NOT satisfy HostCUDA+HostDisplay=desktop")
		}

		// Desktop-only manifest must NOT satisfy HostCUDA=true.
		hDesk := newUnraidConvergenceHost(t, false, true)
		if !hasPrebundledUnraidHostLibs(hDesk, cfgDeskOnly, "580.159.03") {
			t.Fatalf("expected desktop-only manifest to satisfy HostDisplay=desktop")
		}
		if hasPrebundledUnraidHostLibs(hDesk, cfgCUDAOnly, "580.159.03") {
			t.Fatalf("desktop-only nvlibs-manifest must NOT satisfy HostCUDA=true")
		}
		if hasPrebundledUnraidHostLibs(hDesk, cfgBoth, "580.159.03") {
			t.Fatalf("desktop-only nvlibs-manifest must NOT satisfy HostCUDA+HostDisplay=desktop")
		}

		// Both CUDA and desktop present satisfies all combinations.
		hBoth := newUnraidConvergenceHost(t, true, true)
		if !hasPrebundledUnraidHostLibs(hBoth, cfgBoth, "580.159.03") {
			t.Fatalf("expected combined CUDA+desktop manifest to satisfy both")
		}
	})
}

// Track 3 P2-4: Explicit --booter-source PATH must be validated/extracted BEFORE
// Steps 1-3 mutate /etc/geforce-sriov/config, systemd units, or host state.
func TestSetupExplicitBooterSourcePreflightLeavesConfigUntouched(t *testing.T) {
	setupAdaHost := func(withExistingCfg bool) (*sys.FakeHost, []byte) {
		h := newWave2ASetupHost("7.0.14-16-pve")
		addFakeGPU(h, "0000:03:00.0", 0x2783, false, 4) // Ada
		h.AddFile("/proc/modules", "nvidia 1 0\n")
		var orig []byte
		if withExistingCfg {
			orig = []byte("gpus=0000:03:00.0\nari=off\n")
			h.AddFileBytes(config.DefaultConfigPath, orig, 0o644)
		}
		return h, orig
	}

	t.Run("missing_booter_source_leaves_config_and_units_untouched", func(t *testing.T) {
		h, _ := setupAdaHost(false)
		var out, errOut bytes.Buffer
		rc := Run(context.Background(), h, &fakePatcher{}, []string{
			"--yes", "--skip-driver", "--guest-tools", "off",
			"--booter-source", "/nonexistent/booter.tar",
		}, nil, &out, &errOut)
		if rc != ExitFail {
			t.Fatalf("expected ExitFail on missing --booter-source, got rc=%d (stderr=%s)", rc, errOut.String())
		}
		if !strings.Contains(errOut.String(), "--booter-source") {
			t.Fatalf("expected --booter-source error in stderr, got: %s", errOut.String())
		}
		if _, err := h.Stat(config.DefaultConfigPath); err == nil {
			t.Fatalf("config %s must NOT be created on invalid --booter-source", config.DefaultConfigPath)
		}
		if _, err := h.Stat("/etc/systemd/system/geforce-sriov-activate.service"); err == nil {
			t.Fatalf("systemd units must NOT be installed on invalid --booter-source")
		}
	})

	t.Run("recompiled_620_booter_source_leaves_existing_config_untouched", func(t *testing.T) {
		h, orig := setupAdaHost(true)
		badTar := buildSyntheticBooterTar(t, booter.FamilyAD102, 57600)
		badTarPath := "/opt/NVIDIA-kernel-module-source-620.70.04.tar"
		h.AddFileBytes(badTarPath, badTar, 0o644)

		var out, errOut bytes.Buffer
		rc := Run(context.Background(), h, &fakePatcher{}, []string{
			"--yes", "--skip-driver", "--guest-tools", "off", "--ari", "on",
			"--booter-source", badTarPath,
		}, nil, &out, &errOut)
		if rc != ExitFail {
			t.Fatalf("expected ExitFail on recompiled 620 --booter-source, got rc=%d (stderr=%s)", rc, errOut.String())
		}
		if !strings.Contains(errOut.String(), booter.ErrRecompiled620Ucode.Error()) {
			t.Fatalf("expected ErrRecompiled620Ucode in stderr, got: %s", errOut.String())
		}
		got, err := h.ReadFile(config.DefaultConfigPath)
		if err != nil || !bytes.Equal(got, orig) {
			t.Fatalf("existing config was mutated on 620 --booter-source! err=%v got=%q want=%q", err, string(got), string(orig))
		}
		if _, err := h.Stat("/etc/systemd/system/geforce-sriov-activate.service"); err == nil {
			t.Fatalf("systemd units must NOT be installed on 620 --booter-source")
		}
	})

	t.Run("dry_run_rejects_unreadable_booter_source", func(t *testing.T) {
		h, _ := setupAdaHost(false)
		var out, errOut bytes.Buffer
		rc := Run(context.Background(), h, &fakePatcher{}, []string{
			"--yes", "--dry-run", "--skip-driver", "--guest-tools", "off",
			"--booter-source", "/nonexistent/booter.tar",
		}, nil, &out, &errOut)
		if rc != ExitFail {
			t.Fatalf("expected --dry-run ExitFail on unreadable --booter-source, got rc=%d (stderr=%s)", rc, errOut.String())
		}
	})
}
