package setup

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/noon-at-cgn/geforce-sriov/internal/booter"
	"github.com/noon-at-cgn/geforce-sriov/internal/config"
	"github.com/noon-at-cgn/geforce-sriov/internal/devices"
	"github.com/noon-at-cgn/geforce-sriov/internal/driver"
	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
	"github.com/noon-at-cgn/geforce-sriov/internal/unraid"
)

// A-02 + A-12: Verify ensureBooterFirmware isolates FakeHost from real
// /lib/firmware, downloads the pinned tarball when --download=on with SHA-256
// verification, parses/formats --booter-source and --proxy, and never emits a
// self-sabotaging --nvkms-source hint.
func TestEnsureBooterFirmware_DownloadsAndIsolatesFakeHost(t *testing.T) {
	// 1. ParseFlags & FormatReproducibleCommand support --booter-source and --proxy.
	hFlags := sys.NewFakeHost()
	flags, err := ParseFlags(hFlags, []string{
		"--yes",
		"--booter-source", "/opt/cache/NVIDIA-kernel-module-source-610.43.03.tar.xz",
		"--proxy", "http://proxy.example:3128",
	})
	if err != nil {
		t.Fatalf("ParseFlags(--booter-source, --proxy): %v", err)
	}
	if flags.BooterSource != "/opt/cache/NVIDIA-kernel-module-source-610.43.03.tar.xz" {
		t.Fatalf("BooterSource = %q", flags.BooterSource)
	}
	if flags.Proxy != "http://proxy.example:3128" {
		t.Fatalf("Proxy = %q", flags.Proxy)
	}
	planCmd := &SetupPlan{
		Config:       config.Default(),
		BooterSource: flags.BooterSource,
		Proxy:        flags.Proxy,
		Download:     true,
	}
	repro := FormatReproducibleCommand(planCmd)
	if !strings.Contains(repro, "--booter-source /opt/cache/NVIDIA-kernel-module-source-610.43.03.tar.xz") {
		t.Fatalf("FormatReproducibleCommand missing --booter-source: %s", repro)
	}
	if !strings.Contains(repro, "--proxy http://proxy.example:3128") {
		t.Fatalf("FormatReproducibleCommand missing --proxy: %s", repro)
	}

	// 2. When --download=on and a test HTTP server serves a realistic tar archive,
	//    ensureBooterFirmware downloads it into /var/lib/geforce-sriov/inputs/
	//    with SHA-256 verification and attempts extraction strictly via sys.Host.
	tarballBody := buildSyntheticBooterTar(t, booter.FamilyAD102, 57600)
	sum := sha256.Sum256(tarballBody)
	wantSHA := hex.EncodeToString(sum[:])

	var hits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		_, _ = w.Write(tarballBody)
	}))
	defer srv.Close()

	fh := sys.NewFakeHost()
	addFakeGPU(fh, "0000:03:00.0", 0x2783, false, 4) // Ada
	addFakeGPU(fh, "0000:05:00.0", 0x2204, false, 0) // Ampere
	snap := detectHost(context.Background(), fh, Flags{SkipDriver: true})
	plan, err := buildInitialPlan(fh, snap, Flags{SkipDriver: true})
	if err != nil {
		t.Fatalf("buildInitialPlan: %v", err)
	}

	var out bytes.Buffer
	if err := ensureBooterFirmware(context.Background(), fh, snap, plan, "", &out, runtimeOpts{
		booterDownloadOpts: booter.DownloadOptions{
			Client:         srv.Client(),
			URL:            srv.URL + "/" + booter.PinnedTarballName,
			ExpectedSHA256: wantSHA,
		},
	}); err != nil {
		t.Fatalf("ensureBooterFirmware auto-download path should fall back with note rather than error, got: %v", err)
	}
	if hits != 1 {
		t.Fatalf("expected booter tarball downloaded exactly once across Ada+Ampere, got %d hits", hits)
	}
	cachedPath := filepath.Join(config.InputsDir, booter.PinnedTarballName)
	gotBytes, rerr := fh.ReadFile(cachedPath)
	if rerr != nil {
		t.Fatalf("expected downloaded tarball cached at %s in FakeHost: %v", cachedPath, rerr)
	}
	if !bytes.Equal(gotBytes, tarballBody) {
		t.Fatalf("cached booter tarball bytes mismatch")
	}
	txt := out.String()
	if strings.Contains(txt, "--nvkms-source") {
		t.Fatalf("ensureBooterFirmware output must never mention --nvkms-source:\n%s", txt)
	}
	if !strings.Contains(txt, "Downloading "+booter.PinnedSourceVersion+" ARI booter firmware source") {
		t.Fatalf("expected download progress message, got:\n%s", txt)
	}
	if !strings.Contains(txt, "--booter-source") {
		t.Fatalf("expected --booter-source remediation note when synthetic archive fails extraction, got:\n%s", txt)
	}

	// 3. When --download=off, ensureBooterFirmware must NOT hit the server.
	hits = 0
	dlOff := false
	planOff, err := buildInitialPlan(fh, snap, Flags{SkipDriver: true, Download: &dlOff})
	if err != nil {
		t.Fatalf("buildInitialPlan(--download=off): %v", err)
	}
	_ = fh.Remove(cachedPath)
	out.Reset()
	if err := ensureBooterFirmware(context.Background(), fh, snap, planOff, "", &out, runtimeOpts{
		booterDownloadOpts: booter.DownloadOptions{
			Client:         srv.Client(),
			URL:            srv.URL + "/" + booter.PinnedTarballName,
			ExpectedSHA256: wantSHA,
		},
	}); err != nil {
		t.Fatalf("ensureBooterFirmware(--download=off) unexpected error: %v", err)
	}
	if hits != 0 {
		t.Fatalf("expected 0 download hits when --download=off, got %d", hits)
	}
	if strings.Contains(out.String(), "--nvkms-source") {
		t.Fatalf("download-off note must never mention --nvkms-source:\n%s", out.String())
	}
}

// A-03: Verify Ampere consumer GPUs (RTX 3090 0x2204, RTX 3060 0x2504) reject
// --ari off with >4 VFs and auto-flip inherited ari=off, matching Ada, while
// native Pro Ampere (RTX A6000 0x2230) and Blackwell (RTX 5060 Ti 0x2d04) allow it.
func TestAmpereAdaBlackwell_ARIGateForOver4VFs(t *testing.T) {
	ctx := context.Background()

	// Consumer GPUs that MUST refuse `--ari off --vfs 8` and auto-flip inherited `ari=off`.
	consumerCases := []struct {
		name      string
		devID     uint16
		sysfsTVFs int // even if sysfs reports 16 (e.g. previously spliced/active), consumer Ampere still needs ARI
	}{
		{name: "Ampere-RTX3090-cold", devID: 0x2204, sysfsTVFs: 0},
		{name: "Ampere-RTX3090-sysfs16", devID: 0x2204, sysfsTVFs: 16},
		{name: "Ampere-RTX3060-cold", devID: 0x2504, sysfsTVFs: 0},
		{name: "Ada-RTX4070SUPER", devID: 0x2783, sysfsTVFs: 4},
	}

	for _, tc := range consumerCases {
		t.Run(tc.name+"/explicit-ari-off-refused", func(t *testing.T) {
			fh := sys.NewFakeHost()
			addFakeGPU(fh, "0000:01:00.0", tc.devID, false, tc.sysfsTVFs)
			flags, err := ParseFlags(fh, []string{"--yes", "--skip-driver", "--ari", "off", "--vfs", "8"})
			if err != nil {
				t.Fatalf("ParseFlags: %v", err)
			}
			snap := detectHost(ctx, fh, flags)
			if _, err := buildInitialPlan(fh, snap, flags); err == nil || !strings.Contains(err.Error(), "--ari off cannot be combined with >4 VFs") {
				t.Fatalf("expected --ari off >4 VFs refusal for %s, got: %v", tc.name, err)
			}

			// validatePlanPreApply must also refuse ari=off + 8 VFs (interactive wizard guard).
			planBad := &SetupPlan{Config: config.Default()}
			bdf, _ := devices.ParsePF("0000:01:00.0")
			planBad.Config.BDFs = []devices.BDF{bdf}
			planBad.Config.VFs = 8
			planBad.Config.ARI = false
			if err := validatePlanPreApply(fh, snap, planBad); err == nil || !strings.Contains(err.Error(), "ari=off cannot be combined with >4 VFs") {
				t.Fatalf("validatePlanPreApply must reject ari=off + 8 VFs for %s, got: %v", tc.name, err)
			}
		})

		t.Run(tc.name+"/inherited-ari-off-auto-flipped", func(t *testing.T) {
			fh := sys.NewFakeHost()
			addFakeGPU(fh, "0000:01:00.0", tc.devID, false, tc.sysfsTVFs)
			fh.AddFile(config.DefaultConfigPath, "bdfs=0000:01:00.0\nvfs=4\nari=off\n")
			flags, err := ParseFlags(fh, []string{"--yes", "--skip-driver", "--vfs", "8"})
			if err != nil {
				t.Fatalf("ParseFlags: %v", err)
			}
			snap := detectHost(ctx, fh, flags)
			plan, err := buildInitialPlan(fh, snap, flags)
			if err != nil {
				t.Fatalf("buildInitialPlan inherited ari=off for %s: %v", tc.name, err)
			}
			if !plan.Config.ARI {
				t.Fatalf("expected inherited ari=off auto-flipped to ari=on for %s with 8 VFs", tc.name)
			}
			joinedWarns := strings.Join(plan.Warnings, "\n")
			if !strings.Contains(joinedWarns, "automatically enabling ari=on") {
				t.Fatalf("expected auto-enable ari=on warning for %s, got: %v", tc.name, plan.Warnings)
			}
		})
	}

	// Native Pro Ampere (GA102GL) and Blackwell (GB206) MUST allow `--ari off --vfs 8`.
	nativeCases := []struct {
		name      string
		devID     uint16
		sysfsTVFs int
	}{
		{name: "ProAmpere-RTXA6000", devID: 0x2230, sysfsTVFs: 16},
		{name: "Blackwell-RTX5060Ti", devID: 0x2d04, sysfsTVFs: 16},
	}
	for _, tc := range nativeCases {
		t.Run(tc.name+"/ari-off-allowed", func(t *testing.T) {
			fh := sys.NewFakeHost()
			addFakeGPU(fh, "0000:01:00.0", tc.devID, false, tc.sysfsTVFs)
			flags, err := ParseFlags(fh, []string{"--yes", "--skip-driver", "--ari", "off", "--vfs", "8"})
			if err != nil {
				t.Fatalf("ParseFlags: %v", err)
			}
			snap := detectHost(ctx, fh, flags)
			plan, err := buildInitialPlan(fh, snap, flags)
			if err != nil {
				t.Fatalf("expected --ari off --vfs 8 allowed for %s, got: %v", tc.name, err)
			}
			if plan.Config.ARI {
				t.Fatalf("expected ARI to remain false for %s", tc.name)
			}
		})
	}
}

// A-04: Verify helper module build runs BEFORE writing /etc/geforce-sriov/config
// and enabling systemd units so a failure never leaves a half-configured host.
func TestApply_HelperBuildFailureLeavesNoConfigOrUnits(t *testing.T) {
	fh := sys.NewFakeHost()
	fh.UID = 0
	fh.Kernel = "5.14.0-427.el9.x86_64"
	addFakeGPU(fh, "0000:04:00.0", 0x2d04, false, 16) // Blackwell
	fh.AddFile("/proc/modules", "ext4 100 1 - Live 0x0\n")

	// Pre-populate a matching prepared driver-build so driver.Prepare hits the
	// already-prepared fast-path, while dkms AND kernel headers are both absent
	// so helper module installation MUST fail.
	kver := fh.Kernel
	driverVer := "580.159.01"
	nvKO := []byte("PREBUILT-NV-KO")
	nvSum := sha256.Sum256(nvKO)
	nvSHA := hex.EncodeToString(nvSum[:])
	fh.AddFileBytes("/lib/modules/"+kver+"/extra/nvidia.ko", nvKO, 0o644)
	fh.AddFileBytes("/lib/modules/"+kver+"/extra/nvidia-vgpu-vfio.ko", []byte("VFIO-KO"), 0o644)
	fh.AddFileBytes("/usr/lib64/libnvidia-vgpu.so."+driverVer, []byte("PLUGIN"), 0o755)
	fh.AddFile("/usr/local/share/geforce-sriov/kernel/geforce_sriov.c", "/* helper */\n")
	fh.AddFile("/usr/local/share/geforce-sriov/kernel/Kbuild", "obj-m := geforce_sriov.o\n")
	fh.AddFile("/usr/local/share/geforce-sriov/kernel/Makefile", "modules:\n")
	fh.AddFile("/usr/local/share/geforce-sriov/kernel/dkms.conf", "PACKAGE_VERSION=\"@VERSION@\"\n")
	fh.AddFile("/usr/local/share/geforce-sriov/include/gs_devices.h", "/* devices */\n")

	bwBDF, _ := devices.ParsePF("0000:04:00.0")
	wantCfg := config.Default()
	wantCfg.BDFs = []devices.BDF{bwBDF}
	wantCfg.GuestTools = false
	wantPlan := driver.BuildPatchPlan(580, []driver.CardInfo{{BDF: bwBDF, Device: devices.Entry(0x2d04), HWTotalVFs: 16}}, wantCfg)
	srcHash := driver.ComputeSourcePatchesHash(wantCfg, driverVer, "", nil)
	rec := config.BuildRecord{
		Kernel:              kver,
		DriverVersion:       driverVer,
		ModuleSHA256:        nvSHA,
		AdaPlacement:        true,
		AdaSlot:             true,
		LiveMigration:       true,
		DCUnlocks:           true,
		HetShortfall:        true,
		P2P:                 config.P2POff,
		GrCaps:              true,
		TypeTableRows:       driver.TypeTableRowsForMajor(580),
		PatchSpecHash:       driver.ComputePatchSpecHash(wantPlan),
		SourcePatchesSHA256: srcHash,
	}
	fh.AddFileBytes(config.DriverBuildPath, config.FormatBuildRecord(rec), 0o644)
	fh.AddFile("/usr/bin/nvidia-vgpud", "#!/bin/sh\n")
	fh.AddFile("/usr/local/lib/geforce-sriov/libgeforce_sriov.so", "HOOK")

	var out, errOut bytes.Buffer
	rc := runWithOpts(context.Background(), fh, &fakePatcher{},
		[]string{"--yes", "--guest-tools", "off"},
		nil, &out, &errOut,
		runtimeOpts{binDir: "/usr/local/bin", hookPath: "/usr/local/lib/geforce-sriov/libgeforce_sriov.so", srcRoot: "/usr/local/share/geforce-sriov"},
	)
	if rc != ExitFail {
		t.Fatalf("expected ExitFail when dkms and kernel headers are both missing, got rc=%d stdout=%s stderr=%s", rc, out.String(), errOut.String())
	}
	if _, err := fh.Stat(config.DefaultConfigPath); err == nil {
		t.Fatalf("half-configured host: %s was written despite helper build failure", config.DefaultConfigPath)
	}
	if _, err := fh.Stat("/etc/systemd/system/geforce-sriov-activate.service"); err == nil {
		t.Fatalf("half-configured host: systemd activate unit was written despite helper build failure")
	}
	if _, err := fh.Stat("/etc/systemd/system/geforce-sriov-livepatch.service"); err == nil {
		t.Fatalf("half-configured host: systemd livepatch unit was written despite helper build failure")
	}
}

// A-05: Verify Unraid setup --host-cuda on recognizes pre-bundled host CUDA
// libraries without trying to re-extract a nonexistent Docker linux_pkg_path,
// and fails cleanly with an actionable Unraid message when host CUDA libs are absent.
func TestApply_UnraidHostCUDAUsesPrebundledLibsWithoutMissingRun(t *testing.T) {
	setupUnraidHost := func(stageLibCUDA bool, linuxPkgPath string) *sys.FakeHost {
		h := sys.NewFakeHost()
		delete(h.Dirs, "/run/systemd/system")
		h.UID = 0
		h.Kernel = "6.12.24-Unraid"
		h.Boot = "unraid-a05-boot-1"
		h.AddFile("/etc/unraid-version", "version=\"7.1.4\"\n")
		// Simulate nvidia already loaded so setup exits cleanly with reboot-needed right after step 3.
		h.AddFile("/proc/modules", "nvidia 100 0 - Live 0x0\next4 100 1 - Live 0x0\n")
		_ = h.MkdirAll("/boot/config", 0o755)
		h.AddFile(unraid.GoScriptPath, "#!/bin/bash\n/usr/local/sbin/emhttp &\n")
		h.AddFile(unraid.DomainCfgPath, "SERVICE=\"enable\"\nMEDIADIR=\"/mnt/user/isos\"\n")
		h.AddFile(unraid.SyslinuxCfgPath, "label Unraid OS\n  append initrd=/bzroot\n")

		addFakeGPU(h, "0000:04:00.0", 0x2d04, false, 16) // Blackwell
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

		if stageLibCUDA {
			h.AddFileBytes("/usr/lib64/libcuda.so.580.159.03", []byte("CUDA-SO"), 0o755)
			h.AddSymlink("/usr/lib64/libcuda.so.1", "libcuda.so.580.159.03")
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
			LinuxPkgPath:        linuxPkgPath,
		}
		h.AddFileBytes(config.DriverBuildPath, config.FormatBuildRecord(rec), 0o644)
		return h
	}

	// 1. Pre-bundled host CUDA libs staged + nonexistent Docker linux_pkg_path -> succeeds cleanly!
	hOK := setupUnraidHost(true, "/work/NVIDIA-Linux-x86_64-580.159.03-grid.run")
	var out, errOut bytes.Buffer
	rc := runWithOpts(context.Background(), hOK, &fakePatcher{},
		[]string{"--yes", "--host-cuda", "on", "--guest-tools", "off"},
		nil, &out, &errOut,
		runtimeOpts{binDir: "/usr/local/bin", hookPath: "/usr/local/lib/geforce-sriov/libgeforce_sriov.so"},
	)
	if rc != ExitOK {
		t.Fatalf("expected ExitOK with pre-bundled Unraid host CUDA libs, got rc=%d\nstdout:\n%s\nstderr:\n%s", rc, out.String(), errOut.String())
	}
	if !strings.Contains(out.String(), "Using pre-bundled Unraid host CUDA/desktop libraries") {
		t.Fatalf("expected pre-bundled Unraid host CUDA message, got:\n%s", out.String())
	}

	// 2. Missing pre-bundled host CUDA libs + no local .run -> refused cleanly with actionable Unraid message!
	hMiss := setupUnraidHost(false, "")
	out.Reset()
	errOut.Reset()
	rc = runWithOpts(context.Background(), hMiss, &fakePatcher{},
		[]string{"--yes", "--host-cuda", "on", "--guest-tools", "off"},
		nil, &out, &errOut,
		runtimeOpts{binDir: "/usr/local/bin", hookPath: "/usr/local/lib/geforce-sriov/libgeforce_sriov.so"},
	)
	if rc != ExitRefused && rc != ExitFail {
		t.Fatalf("expected non-zero refusal/failure when Unraid host CUDA libs are missing, got rc=%d stdout=%s stderr=%s", rc, out.String(), errOut.String())
	}
	if !strings.Contains(errOut.String(), "unraid build --bundle PATH --host-cuda on") {
		t.Fatalf("expected actionable Unraid rebuild message, got:\n%s", errOut.String())
	}
}

// A-10: Verify setup's immediate-activate GenerateTypeTable reads
// /sys/module/geforce_sriov/parameters/hw_totalvfs and runs post-discovery
// SyncModprobe to refresh static BAR1 reservations after live VRAM discovery.
func TestImmediateGenerateTypeTable_UsesHWTotalVFsAndPostDiscoverySyncModprobe(t *testing.T) {
	fh := sys.NewFakeHost()
	adaBDF, _ := devices.ParsePF("0000:03:00.0")
	bwBDF, _ := devices.ParsePF("0000:04:00.0")
	addFakeGPU(fh, adaBDF.String(), 0x2783, false, 4) // Ada RTX 4070 SUPER
	addFakeGPU(fh, bwBDF.String(), 0x2d04, false, 16) // Blackwell RTX 5060 Ti

	// Expose hw_totalvfs module parameter and verify readModuleHWTotalVFs parses it.
	fh.AddFile("/sys/module/geforce_sriov/parameters/hw_totalvfs", "0000:03:00.0=1,0000:04:00.0=16\n")
	hwMap := readModuleHWTotalVFs(fh)
	if hwMap[adaBDF] != 1 || hwMap[bwBDF] != 16 {
		t.Fatalf("readModuleHWTotalVFs = %+v, want {03:00.0:1, 04:00.0:16}", hwMap)
	}

	// Minimal stock vgpuConfig.xml covering Ada (0x26B1/0x0) and Blackwell (0x2BB1/0x2088)
	// so GenerateTypeTable succeeds and refreshes modprobe static BAR1 reservations.
	fh.AddFile(config.StockVGPUConfigXML, `<?xml version="1.0" encoding="utf-8"?>
<vgpuconfig>
  <vgpuType id="941" name="NVIDIA L40-2Q">
    <profileSize>0x80000000</profileSize>
    <framebuffer>0x78000000</framebuffer>
    <fbReservation>0x8000000</fbReservation>
  </vgpuType>
  <vgpuType id="1541" name="NVIDIA RTX PRO 6000-2Q">
    <profileSize>0x80000000</profileSize>
    <framebuffer>0x74000000</framebuffer>
    <fbReservation>0xc000000</fbReservation>
  </vgpuType>
  <pgpus>
    <pgpu>
      <devId vendorId="0x10DE" deviceId="0x26B1" subsystemVendorId="0x10DE" subsystemId="0x0"/>
      <supportedVgpu vgpuId="941"><maxVgpus>24</maxVgpus></supportedVgpu>
    </pgpu>
    <pgpu>
      <devId vendorId="0x10DE" deviceId="0x2BB5" subsystemVendorId="0x10DE" subsystemId="0x204E"/>
      <supportedVgpu vgpuId="1541"><maxVgpus>48</maxVgpus></supportedVgpu>
    </pgpu>
  </pgpus>
</vgpuconfig>
`)

	// Existing stale registry modprobe file before live VRAM discovery.
	fh.AddFile(driver.ModprobeRegistryPath, "options nvidia NVreg_RegistryDwords=\"RMIncreaseRsvdMemorySizeMB=1024;\"\n")

	// Live post-load nvidia-smi returns actual VRAM (12282 MiB on Ada, 16303 MiB on Blackwell).
	fh.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
		if name == "nvidia-smi" {
			return sys.ExecResult{
				ExitCode: 0,
				Stdout:   "00000000:03:00.0, 12282\n00000000:04:00.0, 16303\n",
			}, nil
		}
		return sys.ExecResult{ExitCode: 0}, nil
	}

	cfg := config.Default()
	cfg.BDFs = []devices.BDF{adaBDF, bwBDF}
	cfg.P2P = config.P2POn

	genFn := buildImmediateGenerateTypeTable(fh, cfg, nil, "580.159.01")
	if err := genFn(context.Background()); err != nil {
		t.Fatalf("buildImmediateGenerateTypeTable failed: %v", err)
	}

	regAfter, err := fh.ReadFile(driver.ModprobeRegistryPath)
	if err != nil {
		t.Fatalf("read %s: %v", driver.ModprobeRegistryPath, err)
	}
	if strings.Contains(string(regAfter), "RMIncreaseRsvdMemorySizeMB=1024;") {
		t.Fatalf("expected post-discovery SyncModprobe to update stale %s, still got:\n%s", driver.ModprobeRegistryPath, string(regAfter))
	}
}
