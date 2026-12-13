package setup

import (
	"archive/tar"
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/noon-at-cgn/geforce-sriov/internal/activate"
	"github.com/noon-at-cgn/geforce-sriov/internal/booter"
	"github.com/noon-at-cgn/geforce-sriov/internal/bundle"
	"github.com/noon-at-cgn/geforce-sriov/internal/config"
	"github.com/noon-at-cgn/geforce-sriov/internal/devices"
	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
	"github.com/noon-at-cgn/geforce-sriov/internal/vm"
)

// Track 1A P0: Native target PCI ID cards (RTX A6000 0x2230, RTX 6000 Ada 0x26b1,
// RTX PRO 6000 Blackwell 0x2bb5) have lpPlan.AnyIdentity == false, yet scaled
// vgpuConfig.xml uses synthetic subsystem IDs (0x1030/0x1060) that REQUIRE
// libgeforce_sriov.so in LD_PRELOAD. Verify BOTH systemd and Unraid setup
// enable LD_PRELOAD / NEED_IDENTITY=1 for native target PCI ID hosts!
func TestInstallVGPUDDropIn_NativeTargetPCIIDsKeepLDPreload(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name  string
		devID uint16
	}{
		{"RTX-A6000-0x2230", 0x2230},
		{"RTX-6000-Ada-0x26b1", 0x26b1},
		{"RTX-PRO-6000-Blackwell-0x2bb5", 0x2bb5},
	}

	for _, tc := range cases {
		t.Run(tc.name+"/systemd", func(t *testing.T) {
			fh := sys.NewFakeHost()
			addFakeGPU(fh, "0000:01:00.0", tc.devID, false, 16)
			snap := detectHost(ctx, fh, Flags{SkipDriver: true})
			plan, err := buildInitialPlan(fh, snap, Flags{SkipDriver: true})
			if err != nil {
				t.Fatalf("buildInitialPlan: %v", err)
			}
			selected := selectedActivateCards(snap, plan.Config)
			lpPlan := activate.PlanLivepatch(plan.Config, selected)
			if lpPlan.AnyIdentity {
				t.Fatalf("expected lpPlan.AnyIdentity=false for native target PCI ID 0x%04x", tc.devID)
			}

			var out bytes.Buffer
			if err := installSystemdUnits(ctx, fh, snap, plan.Config, lpPlan, defaultBinDir, defaultHookPath, &out); err != nil {
				t.Fatalf("installSystemdUnits: %v", err)
			}
			dropIn, err := fh.ReadFile("/etc/systemd/system/nvidia-vgpud.service.d/geforce-sriov.conf")
			if err != nil {
				t.Fatalf("read nvidia-vgpud drop-in: %v", err)
			}
			if !strings.Contains(string(dropIn), "Environment=LD_PRELOAD="+defaultHookPath) {
				t.Fatalf("Track 1A P0 regression: native target 0x%04x systemd drop-in stripped LD_PRELOAD:\n%s", tc.devID, string(dropIn))
			}
		})

		t.Run(tc.name+"/unraid", func(t *testing.T) {
			fh := sys.NewFakeHost()
			delete(fh.Dirs, "/run/systemd/system")
			fh.AddFile("/etc/unraid-version", "version=\"7.1.4\"\n")
			addFakeGPU(fh, "0000:01:00.0", tc.devID, false, 16)
			snap := detectHost(ctx, fh, Flags{SkipDriver: true})
			plan, err := buildInitialPlan(fh, snap, Flags{SkipDriver: true})
			if err != nil {
				t.Fatalf("buildInitialPlan: %v", err)
			}
			selected := selectedActivateCards(snap, plan.Config)
			lpPlan := activate.PlanLivepatch(plan.Config, selected)
			if lpPlan.AnyIdentity {
				t.Fatalf("expected lpPlan.AnyIdentity=false for native target PCI ID 0x%04x", tc.devID)
			}

			var out bytes.Buffer
			if err := installNonSystemdInit(ctx, fh, plan.Config, lpPlan, defaultBinDir, defaultHookPath, &out); err != nil {
				t.Fatalf("installNonSystemdInit: %v", err)
			}
			launchEnv, err := fh.ReadFile(config.VGPUDLaunchEnvPath)
			if err != nil {
				t.Fatalf("read %s: %v", config.VGPUDLaunchEnvPath, err)
			}
			if !strings.Contains(string(launchEnv), "NEED_IDENTITY=1") {
				t.Fatalf("Track 1A P0 regression: native target 0x%04x Unraid launch env set NEED_IDENTITY=0:\n%s", tc.devID, string(launchEnv))
			}
		})
	}
}

// Track 1A P1: Interactive wizard editGPUConfig must compute maxVFs using
// planned ARI state (ARIActive=true when plan.Config.ARI && c.ARICapable)
// so users can select 8..32 VFs on fresh consumer Ampere & Ada GPUs before
// geforce_sriov_plm has armed ARI live.
func TestEditGPUConfig_PlannedARIMaxVFsOnFreshAmpereAndAda(t *testing.T) {
	cases := []struct {
		name       string
		devID      uint16
		ariCfg     bool
		ariCapable bool
		wantPrompt string
		inputVFs   string
		wantVFs    int
	}{
		{
			name:       "RTX-4090-fresh-ARI-planned",
			devID:      0x2684,
			ariCfg:     true,
			ariCapable: true,
			wantPrompt: "(1..32)",
			inputVFs:   "8",
			wantVFs:    8,
		},
		{
			name:       "RTX-3090-fresh-ARI-planned",
			devID:      0x2204,
			ariCfg:     true,
			ariCapable: true,
			wantPrompt: "(1..32)",
			inputVFs:   "12",
			wantVFs:    12,
		},
		{
			name:       "RTX-4090-ARI-disabled-caps-at-4",
			devID:      0x2684,
			ariCfg:     false,
			ariCapable: true,
			wantPrompt: "(1..4)",
			inputVFs:   "4",
			wantVFs:    4,
		},
		{
			name:       "RTX-4090-non-ARI-bridge-caps-at-4",
			devID:      0x2684,
			ariCfg:     true,
			ariCapable: false,
			wantPrompt: "(1..4)",
			inputVFs:   "4",
			wantVFs:    4,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			bdf, _ := devices.ParsePF("0000:01:00.0")
			card := activate.CardInfo{
				BDF:        bdf,
				Device:     devices.Entry(tc.devID),
				ARICapable: tc.ariCapable,
				ARIActive:  false, // fresh pre-ARI boot state
			}
			snap := HostSnapshot{
				Cards:      []activate.CardInfo{card},
				CardsByBDF: map[devices.BDF]activate.CardInfo{bdf: card},
			}
			cfg := config.Default()
			cfg.BDFs = []devices.BDF{bdf}
			cfg.ARI = tc.ariCfg
			plan := &SetupPlan{Config: cfg}

			// Answers: VF count, type (Enter=auto), scheduler (Enter=best-effort), FRL cap (Enter=default).
			in := bufio.NewReader(strings.NewReader(tc.inputVFs + "\n\n\n\n"))
			var out bytes.Buffer
			if err := editGPUConfig(sys.NewFakeHost(), snap, plan, bdf, in, &out); err != nil {
				t.Fatalf("editGPUConfig: %v", err)
			}
			if !strings.Contains(out.String(), tc.wantPrompt) {
				t.Fatalf("expected prompt %q in output:\n%s", tc.wantPrompt, out.String())
			}
			if got := plan.Config.VFsFor(bdf); got != tc.wantVFs {
				t.Fatalf("VFsFor(%s) = %d, want %d\noutput:\n%s", bdf, got, tc.wantVFs, out.String())
			}
		})
	}
}

// F-04 / R-2: Verify --proxy URL wires through resolveNVKMSSource -> bundle.DownloadNVKMS,
// AND explicit --booter-source PATH errors (missing file or recompiled 620 tar)
// are NEVER silently swallowed!
func TestApply_ProxyWiresNVKMSAndExplicitBooterSourcePropagatesError(t *testing.T) {
	ctx := context.Background()

	// 1. resolveNVKMSSource with plan.Proxy routes NVKMS download through proxy.
	var proxyHits int
	nvkmsBody := []byte("synthetic-nvkms-tar-gz")
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyHits++
		_, _ = w.Write(nvkmsBody)
	}))
	defer proxySrv.Close()

	fh := sys.NewFakeHost()
	plan := &SetupPlan{
		Config:   config.Default(),
		Download: true,
		Proxy:    proxySrv.URL,
	}
	dlOpts := bundle.DownloadOptions{
		BaseURL:  "http://example.invalid/tags",
		ProxyURL: plan.Proxy,
	}
	var out, errOut bytes.Buffer
	gotPath, gotVer, code := resolveNVKMSSource(ctx, fh, plan, "580.159.01", "580.159.03", false, &out, &errOut, dlOpts)
	if code != ExitOK {
		t.Fatalf("resolveNVKMSSource with proxy failed (code=%d): stderr=%s", code, errOut.String())
	}
	if proxyHits != 1 {
		t.Fatalf("expected NVKMS download to traverse proxy once, got %d", proxyHits)
	}
	if gotVer != "580.159.03" || gotPath == "" {
		t.Fatalf("unexpected NVKMS result: path=%q ver=%q", gotPath, gotVer)
	}

	// 2. Explicit --booter-source pointing to a missing file MUST return an error (never swallowed).
	fh2 := sys.NewFakeHost()
	addFakeGPU(fh2, "0000:03:00.0", 0x2783, false, 4) // Ada
	snap2 := detectHost(ctx, fh2, Flags{SkipDriver: true})
	planMissing, err := buildInitialPlan(fh2, snap2, Flags{SkipDriver: true, BooterSource: "/nonexistent/booter.tar"})
	if err != nil {
		t.Fatalf("buildInitialPlan: %v", err)
	}
	out.Reset()
	if err := ensureBooterFirmware(ctx, fh2, snap2, planMissing, "", &out, runtimeOpts{}); err == nil || !strings.Contains(err.Error(), "--booter-source") {
		t.Fatalf("expected explicit --booter-source missing-file error, got: %v", err)
	}

	// 3. Explicit --booter-source pointing to a valid .tar carrying recompiled 620.70.04
	//    bindata MUST fail loudly with booter.ErrRecompiled620Ucode (never swallowed).
	badTar := buildSyntheticBooterTar(t, booter.FamilyAD102, 57600)
	badTarPath := "/opt/NVIDIA-kernel-module-source-620.70.04.tar"
	fh2.AddFileBytes(badTarPath, badTar, 0o644)
	plan620, err := buildInitialPlan(fh2, snap2, Flags{SkipDriver: true, BooterSource: badTarPath})
	if err != nil {
		t.Fatalf("buildInitialPlan: %v", err)
	}
	out.Reset()
	err = ensureBooterFirmware(ctx, fh2, snap2, plan620, "", &out, runtimeOpts{})
	if err == nil || !errors.Is(err, booter.ErrRecompiled620Ucode) {
		t.Fatalf("expected explicit --booter-source to propagate ErrRecompiled620Ucode, got: %v", err)
	}
}

// buildSyntheticBooterTar constructs an uncompressed .tar archive containing
// syntactically valid NVIDIA MIT/GPL bindata C files for family with the given
// IMAGE_PROD byte size (e.g., 57600 triggers booter.ErrRecompiled620Ucode on AD102).
func buildSyntheticBooterTar(t *testing.T, family booter.ChipFamily, imageSize int) []byte {
	t.Helper()
	booterRel, gspRel, err := booter.SourceFilenames(family)
	if err != nil {
		t.Fatalf("SourceFilenames: %v", err)
	}
	makeArrBytes := func(label string, data []byte) string {
		var b strings.Builder
		fmt.Fprintf(&b, "/* COMPRESSION: NO\n * DATA SIZE (bytes): %d\n */\nstatic const NvU8 BINDATA_LABEL_%s_data[] = {", len(data), label)
		for i, v := range data {
			if i > 0 {
				b.WriteByte(',')
			}
			fmt.Fprintf(&b, "0x%02x", v)
		}
		b.WriteString("};\n")
		return b.String()
	}
	header := make([]byte, 36)
	binary.LittleEndian.PutUint32(header[8:12], 0)                  // dmemOff
	binary.LittleEndian.PutUint32(header[12:16], uint32(imageSize)) // dmemSize
	binary.LittleEndian.PutUint32(header[16:20], 1)                 // numApps
	patchLoc := make([]byte, 4)
	patchMeta := make([]byte, 12)
	binary.LittleEndian.PutUint32(patchMeta[0:4], 1)  // fuse
	binary.LittleEndian.PutUint32(patchMeta[4:8], 1)  // engine
	binary.LittleEndian.PutUint32(patchMeta[8:12], 1) // ucode
	numSigs := make([]byte, 4)
	binary.LittleEndian.PutUint32(numSigs[0:4], 1)

	booterC := makeArrBytes("IMAGE_PROD", make([]byte, imageSize)) +
		makeArrBytes("HEADER_PROD", header) +
		makeArrBytes("SIG_PROD", make([]byte, 384)) +
		makeArrBytes("PATCH_LOC", patchLoc) +
		makeArrBytes("PATCH_META", patchMeta) +
		makeArrBytes("NUM_SIGS", numSigs)
	gspDesc := make([]byte, 84)
	binary.LittleEndian.PutUint32(gspDesc[0*4:], 5)
	binary.LittleEndian.PutUint32(gspDesc[14*4:], 1)
	binary.LittleEndian.PutUint32(gspDesc[19*4:], 256)
	for _, idx := range [...]int{1, 3, 8, 10, 12} {
		binary.LittleEndian.PutUint32(gspDesc[idx*4:], 0)
		binary.LittleEndian.PutUint32(gspDesc[(idx+1)*4:], 16)
	}
	gspC := makeArrBytes("UCODE_IMAGE_PROD", make([]byte, 256)) + makeArrBytes("UCODE_DESC_PROD", gspDesc)

	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for name, content := range map[string]string{
		"NVIDIA-kernel-module-source/" + booterRel: booterC,
		"NVIDIA-kernel-module-source/" + gspRel:    gspC,
	} {
		if err := tw.WriteHeader(&tar.Header{
			Name:     name,
			Mode:     0o644,
			Size:     int64(len(content)),
			Typeflag: tar.TypeReg,
		}); err != nil {
			t.Fatalf("tar WriteHeader: %v", err)
		}
		if _, err := tw.Write([]byte(content)); err != nil {
			t.Fatalf("tar Write: %v", err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("tar Close: %v", err)
	}
	return buf.Bytes()
}

// F-05: Verify installLibvirtQEMUHook on Unraid checks /proc/mounts and refuses
// to write /etc/libvirt/hooks/qemu into an unmounted rootfs/tmpfs /etc/libvirt
// before array start, while installing normally once libvirt.img is mounted.
func TestInstallLibvirtQEMUHook_UnraidTmpfsMountGuard(t *testing.T) {
	// 1. Unraid with /etc/libvirt existing on unmounted rootfs/tmpfs -> MUST skip writing into tmpfs!
	fhUnmounted := sys.NewFakeHost()
	fhUnmounted.AddFile("/etc/unraid-version", "version=\"7.1.4\"\n")
	_ = fhUnmounted.MkdirAll("/etc/libvirt", 0o755)
	fhUnmounted.AddFile("/proc/mounts", "rootfs / rootfs rw 0 0\ntmpfs /etc/libvirt tmpfs rw 0 0\n")

	var out bytes.Buffer
	if err := installLibvirtQEMUHook(fhUnmounted, "/usr/local/bin", &out); err != nil {
		t.Fatalf("installLibvirtQEMUHook(unmounted): %v", err)
	}
	if _, err := fhUnmounted.Stat(vm.LibvirtHookMainPath); err == nil {
		t.Fatalf("F-05 regression: %s was written into unmounted tmpfs /etc/libvirt", vm.LibvirtHookMainPath)
	}
	if !strings.Contains(out.String(), "started") || !strings.Contains(out.String(), "libvirt.img") {
		t.Fatalf("expected skip note mentioning started hook & libvirt.img, got:\n%s", out.String())
	}

	// 2. Unraid with /etc/libvirt backed by loop-mounted libvirt.img (btrfs) -> installs hook cleanly!
	fhMounted := sys.NewFakeHost()
	fhMounted.AddFile("/etc/unraid-version", "version=\"7.1.4\"\n")
	_ = fhMounted.MkdirAll("/etc/libvirt", 0o755)
	fhMounted.AddFile("/proc/mounts", "rootfs / rootfs rw 0 0\n/dev/loop2 /etc/libvirt btrfs rw,noatime 0 0\n")

	out.Reset()
	if err := installLibvirtQEMUHook(fhMounted, "/usr/local/bin", &out); err != nil {
		t.Fatalf("installLibvirtQEMUHook(mounted): %v", err)
	}
	hookData, err := fhMounted.ReadFile(vm.LibvirtHookMainPath)
	if err != nil {
		t.Fatalf("expected %s installed when /etc/libvirt is mounted: %v", filepath.Base(vm.LibvirtHookMainPath), err)
	}
	if !strings.Contains(string(hookData), vm.LibvirtHookMarker) {
		t.Fatalf("installed libvirt hook missing managed marker:\n%s", string(hookData))
	}
}
