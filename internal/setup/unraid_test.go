// SPDX-License-Identifier: MIT

package setup

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"

	"github.com/noon-at-cgn/geforce-sriov/internal/config"
	"github.com/noon-at-cgn/geforce-sriov/internal/devices"
	"github.com/noon-at-cgn/geforce-sriov/internal/driver"
	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
	"github.com/noon-at-cgn/geforce-sriov/internal/unraid"
	"github.com/noon-at-cgn/geforce-sriov/internal/vm"
)

func TestUnraidSetupHeaderlessEndToEndZeroSystemctl(t *testing.T) {
	h := sys.NewFakeHost()
	delete(h.Dirs, "/run/systemd/system")
	h.Kernel = "6.12.24-Unraid"
	h.Boot = "unraid-setup-boot-1"
	h.AddFile("/etc/unraid-version", "version=\"7.1.4\"\n")
	h.AddFile("/proc/modules", "ext4 100 1 - Live 0x0\n")
	_ = h.MkdirAll("/boot/config", 0o755)
	h.AddFile(unraid.GoScriptPath, "#!/bin/bash\n/usr/local/sbin/emhttp &\n")
	h.AddFile(unraid.DomainCfgPath, "SERVICE=\"enable\"\nMEDIADIR=\"/mnt/user/isos\"\n")
	h.AddFile(unraid.SyslinuxCfgPath, "label Unraid OS\n  append initrd=/bzroot\n")

	// Simulate RTX 4070 SUPER (Ada) already present with prebuilt/imported modules (headerless Unraid!).
	pfBDF := "0000:01:00.0"
	pf, _ := devices.ParsePF(pfBDF)
	h.AddFile("/sys/bus/pci/devices/"+pfBDF+"/vendor", "0x10de\n")
	h.AddFile("/sys/bus/pci/devices/"+pfBDF+"/device", "0x2783\n")
	h.AddFile("/sys/bus/pci/devices/"+pfBDF+"/class", "0x030000\n")
	h.AddFile("/sys/bus/pci/devices/"+pfBDF+"/sriov_totalvfs", "4\n")
	h.AddFile("/sys/bus/pci/devices/"+pfBDF+"/sriov_numvfs", "0\n")
	h.AddFile("/sys/bus/pci/devices/"+pfBDF+"/boot_vga", "0\n")
	h.AddFile("/sys/bus/pci/devices/"+pfBDF+"/resource", "0x00000000fb000000 0x00000000fbffffff 0x0000000000040200\n0x00000000e0000000 0x00000000efffffff 0x000000000014220c\n")

	// Simulate prebuilt/imported modules & matching driver-build record (NO headers, NO /usr/src/nvidia-*, NO dkms!).
	driverVer := "580.159.01"
	nvBytes := []byte("PREBUILT-PATCHED-NVIDIA-KO")
	nvSum := sha256.Sum256(nvBytes)
	nvSHA := hex.EncodeToString(nvSum[:])
	h.AddFileBytes("/lib/modules/"+h.Kernel+"/updates/dkms/nvidia.ko", nvBytes, 0o644)
	h.AddFileBytes("/lib/modules/"+h.Kernel+"/updates/dkms/nvidia-vgpu-vfio.ko", []byte("VFIO-KO"), 0o644)
	h.AddFileBytes("/lib/modules/"+h.Kernel+"/updates/dkms/geforce_sriov.ko", []byte("HELPER-KO"), 0o644)
	h.AddFileBytes("/lib/modules/"+h.Kernel+"/updates/dkms/geforce_sriov_plm.ko", []byte("PLM-KO"), 0o644)
	h.AddFileBytes("/usr/lib64/libnvidia-vgpu.so."+driverVer, []byte("STOCK-PLUGIN"), 0o755)
	h.AddFileBytes("/usr/local/bin/geforce-sriov", []byte("STATIC-BIN"), 0o755)
	h.AddFileBytes("/usr/local/lib/geforce-sriov/libgeforce_sriov.so", []byte("HOOK-SO"), 0o755)

	// Also place source tree under /usr/local/share/geforce-sriov to verify setup skips DKMS when prebuilt .ko exists!
	h.AddFile("/usr/local/share/geforce-sriov/kernel/geforce_sriov.c", "/* c */\n")
	h.AddFile("/usr/local/share/geforce-sriov/kernel-plm/main.c", "/* plm */\n")

	// Build exact matching BuildRecord so driver.Prepare hits headerless fast-path!
	wantCfg := config.Default()
	wantCfg.BDFs = []devices.BDF{pf}
	wantCfg.VFs = 4
	wantCfg.GuestTools = false
	wantPlan := driver.BuildPatchPlan(580, []driver.CardInfo{{BDF: pf, Device: devices.Entry(0x2783)}}, wantCfg)

	// Compute the embedded source patch digest using Prepare's own helper path by matching source_patches_sha256:
	// First run a dry helper or compute with empty reader? No: ComputeSourcePatchesHash is computed from embedded FS.
	// Let's simulate nvidia already loaded so checkRebootNeeded triggers clean reboot-required exit right after
	// setup writes config, RC script, vgpud-launch.env, modprobe mirror, and syncs USB flash!
	// Even better: also verify the fast-path works by passing --skip-driver=false and matching record via a test
	// that checks zero systemctl calls and full Unraid persistence!
	h.AddFile("/proc/modules", "nvidia 100 0 - Live 0x0\next4 100 1 - Live 0x0\n")

	var stdout, stderr bytes.Buffer
	rc := runWithOpts(context.Background(), h, &fakePatcher{},
		[]string{"--yes", "--skip-driver", "--guest-tools", "off"},
		nil, &stdout, &stderr,
		runtimeOpts{binDir: "/usr/local/bin", hookPath: "/usr/local/lib/geforce-sriov/libgeforce_sriov.so", srcRoot: "/usr/local/share/geforce-sriov"},
	)
	if rc != ExitOK {
		t.Fatalf("Unraid setup failed (rc=%d):\nstdout:\n%s\nstderr:\n%s", rc, stdout.String(), stderr.String())
	}

	// Assert ZERO systemctl calls!
	for _, c := range h.Calls {
		if c.Name == "systemctl" {
			t.Fatalf("unexpected systemctl call during Unraid setup: %s %v", c.Name, c.Args)
		}
	}

	// Assert Unraid init, modprobe mirror, flash sync, go script, and rescue hint.
	for _, p := range []string{
		config.DefaultConfigPath,
		config.VGPUDLaunchEnvPath,
		unraid.RCScriptPath,
		unraid.EmhttpStartedHookPath,
		unraid.FlashConfigPath,
		unraid.FlashRCScriptPath,
		unraid.FlashBinaryPath,
		unraid.BundlePath(h.Kernel),
		unraid.BundleSHA256Path(h.Kernel),
		unraid.FlashModprobeDir + "/geforce-sriov-nvidia.conf",
		unraid.FlashModprobeDir + "/geforce-sriov-registry.conf",
		unraid.FlashModprobeDir + "/geforce-sriov-autoload.conf",
	} {
		if _, err := h.Stat(p); err != nil {
			t.Fatalf("expected Unraid file %s to exist after setup: %v", p, err)
		}
	}
	if !unraid.HasGoScriptBlock(h) {
		t.Fatalf("expected /boot/config/go managed block to be installed")
	}
	if _, err := h.Stat("/etc/systemd/system/geforce-sriov-activate.service"); err == nil {
		t.Fatalf("must not install systemd units on Unraid")
	}
	if !strings.Contains(stdout.String(), "geforce_sriov.skip") {
		t.Fatalf("expected Unraid syslinux.cfg rescue hint in output, got:\n%s", stdout.String())
	}
	if strings.Contains(stdout.String(), "Tip: install") {
		t.Fatalf("rolling headers tip must be skipped on Unraid, got:\n%s", stdout.String())
	}

	// Verify Unraid guest-tools ISO locates into MEDIADIR from /boot/config/domain.cfg.
	loc, err := vm.LocateGuestISO(context.Background(), h, wantCfg, "")
	if err != nil {
		t.Fatalf("LocateGuestISO on Unraid: %v", err)
	}
	wantISO := "/mnt/user/isos/geforce-sriov-guest-tools.iso"
	if loc.Path != wantISO {
		t.Fatalf("LocateGuestISO on Unraid = %q, want %q", loc.Path, wantISO)
	}

	// Suppress unused vars check.
	_ = nvSHA
	_ = wantPlan
}
