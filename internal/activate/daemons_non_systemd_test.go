// SPDX-License-Identifier: MIT

package activate

import (
	"bytes"
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/noon-at-cgn/geforce-sriov/internal/config"
	"github.com/noon-at-cgn/geforce-sriov/internal/devices"
	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
)

func newUnraidFakeHost() *sys.FakeHost {
	h := sys.NewFakeHost()
	delete(h.Dirs, "/run/systemd/system")
	h.Kernel = "6.12.24-Unraid"
	h.Boot = "unraid-boot-id-1111"
	h.AddFile("/etc/unraid-version", "version=\"7.1.4\"\n")
	return h
}

func assertNoSystemctlCalls(t *testing.T, h *sys.FakeHost) {
	t.Helper()
	for _, c := range h.Calls {
		if c.Name == "systemctl" {
			t.Fatalf("unexpected systemctl call on non-systemd host: %s %v", c.Name, c.Args)
		}
	}
}

func TestInstallVGPUDDropInNonSystemd(t *testing.T) {
	h := newUnraidFakeHost()
	var out bytes.Buffer
	opts := Options{
		BinDir:   "/usr/local/bin",
		HookPath: "/usr/local/lib/geforce-sriov/libgeforce_sriov.so",
		Out:      &out,
	}

	// With identity hook needed.
	if err := InstallVGPUDDropIn(context.Background(), h, true, true, opts); err != nil {
		t.Fatalf("InstallVGPUDDropIn(needIdentity=true): %v", err)
	}
	assertNoSystemctlCalls(t, h)
	if _, err := h.Stat("/etc/systemd/system/nvidia-vgpud.service.d/geforce-sriov.conf"); err == nil {
		t.Fatalf("must not write systemd drop-in on non-systemd host")
	}
	raw, err := h.ReadFile(config.VGPUDLaunchEnvPath)
	if err != nil {
		t.Fatalf("expected %s to exist: %v", config.VGPUDLaunchEnvPath, err)
	}
	if !strings.Contains(string(raw), "NEED_IDENTITY=1\n") || !strings.Contains(string(raw), "HOOK_PATH=/usr/local/lib/geforce-sriov/libgeforce_sriov.so\n") {
		t.Fatalf("unexpected vgpud-launch.env content:\n%s", raw)
	}

	// Without identity hook needed.
	if err := InstallVGPUDDropIn(context.Background(), h, true, false, opts); err != nil {
		t.Fatalf("InstallVGPUDDropIn(needIdentity=false): %v", err)
	}
	raw, err = h.ReadFile(config.VGPUDLaunchEnvPath)
	if err != nil {
		t.Fatalf("read %s: %v", config.VGPUDLaunchEnvPath, err)
	}
	if !strings.Contains(string(raw), "NEED_IDENTITY=0\n") {
		t.Fatalf("expected NEED_IDENTITY=0, got:\n%s", raw)
	}

	// Zero selected cards removes vgpud-launch.env.
	if err := InstallVGPUDDropIn(context.Background(), h, false, false, opts); err != nil {
		t.Fatalf("InstallVGPUDDropIn(hasSelectedCards=false): %v", err)
	}
	if _, err := h.Stat(config.VGPUDLaunchEnvPath); err == nil {
		t.Fatalf("expected %s removed when zero GPUs selected", config.VGPUDLaunchEnvPath)
	}
	assertNoSystemctlCalls(t, h)
}

func TestEnsureDaemonsDirectLDPreloadAndRestart(t *testing.T) {
	pfBDF, _ := devices.ParsePF("0000:03:00.0")
	vfBDF := "0000:03:00.4"

	// Subcase 1: needIdentity=true -> LD_PRELOAD passed to nvidia-vgpud ONLY, NEVER to nvidia-vgpu-mgr.
	t.Run("identity_ld_preload_scoping", func(t *testing.T) {
		h := newUnraidFakeHost()
		addFakeCard(h, fakeCardSpec{bdf: pfBDF.String(), deviceID: 0x2783, hasSRIOV: true, totalVFs: 4})
		addFakeVFs(h, pfBDF.String(), []string{vfBDF}, "nvidia", 0)
		h.AddFile(config.VGPUDLaunchEnvPath, "NEED_IDENTITY=1\nHOOK_PATH=/usr/local/lib/geforce-sriov/libgeforce_sriov.so\nBIN_DIR=/usr/local/bin\n")
		h.AddFile(config.VGPUDEnvPath, "NV_VGPU_CFG_FILE=/var/lib/geforce-sriov/vgpuConfig.xml\n")
		h.LookPaths["nvidia-vgpud"] = "/usr/bin/nvidia-vgpud"
		h.LookPaths["nvidia-vgpu-mgr"] = "/usr/bin/nvidia-vgpu-mgr"

		var vgpudEnv, mgrEnv []string
		h.ExecEnvHandler = func(env []string, _ string, name string, args []string) (sys.ExecResult, error) {
			if name == "sh" && len(args) >= 4 && args[3] == "/usr/bin/nvidia-vgpud" {
				vgpudEnv = append([]string(nil), env...)
				return sys.ExecResult{ExitCode: 0}, nil
			}
			if name == "sh" && len(args) >= 4 && args[3] == "/usr/bin/nvidia-vgpu-mgr" {
				mgrEnv = append([]string(nil), env...)
				h.AddFile("/proc/4321/comm", "nvidia-vgpu-mgr\n")
				return sys.ExecResult{Stdout: "4321\n", ExitCode: 0}, nil
			}
			return sys.ExecResult{ExitCode: 0}, nil
		}

		var out bytes.Buffer
		cards := []CardInfo{InspectCard(h, pfBDF)}
		if err := ensureDaemons(context.Background(), h, cards, fastOpts(&out)); err != nil {
			t.Fatalf("ensureDaemons direct failed: %v", err)
		}
		assertNoSystemctlCalls(t, h)

		hasLDPreload := func(env []string) bool {
			for _, kv := range env {
				if strings.HasPrefix(kv, "LD_PRELOAD=") {
					return true
				}
			}
			return false
		}
		hasCfgEnv := func(env []string) bool {
			for _, kv := range env {
				if kv == "NV_VGPU_CFG_FILE=/var/lib/geforce-sriov/vgpuConfig.xml" {
					return true
				}
			}
			return false
		}
		if !hasLDPreload(vgpudEnv) {
			t.Fatalf("expected LD_PRELOAD in nvidia-vgpud env, got %v", vgpudEnv)
		}
		if !hasCfgEnv(vgpudEnv) {
			t.Fatalf("expected NV_VGPU_CFG_FILE in nvidia-vgpud env, got %v", vgpudEnv)
		}
		if hasLDPreload(mgrEnv) {
			t.Fatalf("LD_PRELOAD must NEVER be passed to nvidia-vgpu-mgr, got %v", mgrEnv)
		}

		okBoot, err := sys.ReadTrimmed(h, config.VGPUDOKPath)
		if err != nil || okBoot != h.Boot {
			t.Fatalf("vgpud.ok = %q (%v), want %q", okBoot, err, h.Boot)
		}
		pidStr, err := sys.ReadTrimmed(h, config.VGPUMgrPIDPath)
		if err != nil || pidStr != "4321" {
			t.Fatalf("nvidia-vgpu-mgr.pid = %q (%v), want 4321", pidStr, err)
		}

		vgpudOK, mgrOK := CheckVGPUDaemons(context.Background(), h)
		if !vgpudOK || !mgrOK {
			t.Fatalf("CheckVGPUDaemons = (%v, %v), want (true, true)", vgpudOK, mgrOK)
		}
	})

	// Subcase 2: needIdentity=false -> LD_PRELOAD must NOT be passed to nvidia-vgpud either.
	t.Run("no_identity_omits_ld_preload", func(t *testing.T) {
		h := newUnraidFakeHost()
		addFakeCard(h, fakeCardSpec{bdf: pfBDF.String(), deviceID: 0x2230, hasSRIOV: true, totalVFs: 4})
		addFakeVFs(h, pfBDF.String(), []string{vfBDF}, "nvidia", 0)
		h.AddFile(config.VGPUDLaunchEnvPath, "NEED_IDENTITY=0\nHOOK_PATH=/usr/local/lib/geforce-sriov/libgeforce_sriov.so\n")
		h.LookPaths["nvidia-vgpud"] = "/usr/bin/nvidia-vgpud"
		h.LookPaths["nvidia-vgpu-mgr"] = "/usr/bin/nvidia-vgpu-mgr"

		var vgpudEnv []string
		h.ExecEnvHandler = func(env []string, _ string, name string, args []string) (sys.ExecResult, error) {
			if name == "sh" && len(args) >= 4 && args[3] == "/usr/bin/nvidia-vgpud" {
				vgpudEnv = append([]string(nil), env...)
			}
			if name == "sh" && len(args) >= 4 && args[3] == "/usr/bin/nvidia-vgpu-mgr" {
				h.AddFile("/proc/5555/comm", "nvidia-vgpu-mgr\n")
			}
			return sys.ExecResult{Stdout: "5555\n", ExitCode: 0}, nil
		}

		var out bytes.Buffer
		if err := ensureDaemons(context.Background(), h, []CardInfo{InspectCard(h, pfBDF)}, fastOpts(&out)); err != nil {
			t.Fatalf("ensureDaemons direct failed: %v", err)
		}
		for _, kv := range vgpudEnv {
			if strings.HasPrefix(kv, "LD_PRELOAD=") {
				t.Fatalf("expected no LD_PRELOAD when NEED_IDENTITY=0, got %v", vgpudEnv)
			}
		}
	})

	// Subcase 3: nvidia-vgpu-mgr already running; restart ONLY if mdev_supported_types is missing.
	t.Run("restart_only_when_mdev_types_missing", func(t *testing.T) {
		h := newUnraidFakeHost()
		addFakeCard(h, fakeCardSpec{bdf: pfBDF.String(), deviceID: 0x2783, hasSRIOV: true, totalVFs: 4})
		addFakeVFs(h, pfBDF.String(), []string{vfBDF}, "nvidia", 0)
		h.AddFile("/proc/7777/comm", "nvidia-vgpu-mgr\n")
		h.AddFile(config.VGPUMgrPIDPath, "7777\n")
		h.LookPaths["nvidia-vgpud"] = "/usr/bin/nvidia-vgpud"
		h.LookPaths["nvidia-vgpu-mgr"] = "/usr/bin/nvidia-vgpu-mgr"

		killed := false
		restarted := false
		h.ExecEnvHandler = func(_ []string, _ string, name string, args []string) (sys.ExecResult, error) {
			if name == "kill" {
				killed = true
				_ = h.Remove("/proc/7777/comm")
				return sys.ExecResult{ExitCode: 0}, nil
			}
			if name == "sh" && len(args) >= 4 && args[3] == "/usr/bin/nvidia-vgpu-mgr" {
				restarted = true
				h.AddFile("/proc/8888/comm", "nvidia-vgpu-mgr\n")
				vfReal, _ := h.Realpath("/sys/bus/pci/devices/" + vfBDF)
				h.AddFile(filepath.Join(vfReal, "mdev_supported_types", "nvidia-1000", "name"), "GRID\n")
				return sys.ExecResult{Stdout: "8888\n", ExitCode: 0}, nil
			}
			return sys.ExecResult{ExitCode: 0}, nil
		}

		var out bytes.Buffer
		cards := []CardInfo{InspectCard(h, pfBDF)}
		if err := ensureDaemons(context.Background(), h, cards, fastOpts(&out)); err != nil {
			t.Fatalf("ensureDaemons (missing mdev_supported_types): %v", err)
		}
		if !killed || !restarted {
			t.Fatalf("expected kill + restart when mdev_supported_types missing (killed=%v restarted=%v)", killed, restarted)
		}
		assertNoSystemctlCalls(t, h)

		// Now mdev_supported_types is populated; clear vgpud.ok to simulate rerun and confirm NO restart!
		_ = h.Remove(config.VGPUDOKPath)
		killed = false
		restarted = false
		if err := ensureDaemons(context.Background(), h, cards, fastOpts(&out)); err != nil {
			t.Fatalf("ensureDaemons (populated mdev_supported_types): %v", err)
		}
		if killed || restarted {
			t.Fatalf("must NOT restart nvidia-vgpu-mgr when mdev_supported_types is already populated")
		}
	})
}

func TestCheckVGPUDaemonsNonSystemdBootIDAndMdevFallback(t *testing.T) {
	pfBDF, _ := devices.ParsePF("0000:03:00.0")
	vfBDF := "0000:03:00.4"

	h := newUnraidFakeHost()
	addFakeCard(h, fakeCardSpec{bdf: pfBDF.String(), deviceID: 0x2783, hasSRIOV: true, totalVFs: 4})
	addFakeVFs(h, pfBDF.String(), []string{vfBDF}, "nvidia", 0)
	h.AddFile("/proc/333/comm", "nvidia-vgpu-mgr\n")

	// Stale boot ID in vgpud.ok and no mdev_supported_types -> vgpudOK=false, mgrOK=true.
	h.AddFile(config.VGPUDOKPath, "old-boot-id\n")
	vgpudOK, mgrOK := CheckVGPUDaemons(context.Background(), h)
	if vgpudOK || !mgrOK {
		t.Fatalf("stale boot id: got (%v, %v), want (false, true)", vgpudOK, mgrOK)
	}

	// Populated mdev_supported_types satisfies vgpudOK even without current boot marker.
	vfReal, _ := h.Realpath("/sys/bus/pci/devices/" + vfBDF)
	h.AddFile(filepath.Join(vfReal, "mdev_supported_types", "nvidia-1000", "name"), "GRID\n")
	vgpudOK, mgrOK = CheckVGPUDaemons(context.Background(), h)
	if !vgpudOK || !mgrOK {
		t.Fatalf("populated mdev_supported_types: got (%v, %v), want (true, true)", vgpudOK, mgrOK)
	}
	assertNoSystemctlCalls(t, h)
}

func TestUnraidDisplayOffScreenNoteAndGuards(t *testing.T) {
	h := newUnraidFakeHost()
	h.AddFile("/dev/tty0", "")
	pfBDF, _ := devices.ParsePF("0000:01:00.0")
	var out bytes.Buffer
	writeBootDisplayOffScreenNote(h, CardInfo{BDF: pfBDF, BootVGA: true}, fastOpts(&out))
	got, _ := h.ReadFile("/dev/tty0")
	if !strings.Contains(string(got), "Unraid WebGUI") {
		t.Fatalf("expected Unraid WebGUI hint in /dev/tty0 note, got:\n%s", got)
	}

	// stopDisplayManagerIfNeeded and syncKeeperWatch must be no-ops with zero systemctl calls.
	dmStopped, err := stopDisplayManagerIfNeeded(context.Background(), h, fastOpts(&out))
	if err != nil || dmStopped {
		t.Fatalf("stopDisplayManagerIfNeeded on non-systemd = (%v, %v), want (false, nil)", dmStopped, err)
	}
	h.AddFile("/etc/systemd/system/"+retypePath, "[Unit]\n")
	syncKeeperWatch(context.Background(), h, config.Default(), fastOpts(&out))
	assertNoSystemctlCalls(t, h)
}

func TestStopVGPUMgrDirectChecksProcCommForPIDFile(t *testing.T) {
	// Stale PID file pointing at a reused unrelated PID (comm=sshd): MUST NOT kill it!
	h := newUnraidFakeHost()
	h.AddFile(config.VGPUMgrPIDPath, "4321\n")
	h.AddFile("/proc/4321/comm", "sshd\n")

	var out bytes.Buffer
	if err := StopVGPUMgrDirect(context.Background(), h, fastOpts(&out)); err != nil {
		t.Fatalf("StopVGPUMgrDirect stale pid: %v", err)
	}
	for _, c := range h.Calls {
		if c.Name == "kill" {
			t.Fatalf("must NOT kill unrelated process 4321 (comm=sshd), calls=%+v", h.Calls)
		}
	}
	if _, err := h.Stat(config.VGPUMgrPIDPath); err == nil {
		t.Fatalf("expected stale PID file removed")
	}

	// Valid PID file matching comm=nvidia-vgpu-mgr: MUST send SIGTERM.
	h2 := newUnraidFakeHost()
	h2.AddFile(config.VGPUMgrPIDPath, "5678\n")
	h2.AddFile("/proc/5678/comm", "nvidia-vgpu-mgr\n")
	h2.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
		if name == "kill" {
			delete(h2.Files, "/proc/5678/comm")
		}
		return sys.ExecResult{ExitCode: 0}, nil
	}
	if err := StopVGPUMgrDirect(context.Background(), h2, fastOpts(&out)); err != nil {
		t.Fatalf("StopVGPUMgrDirect valid pid: %v", err)
	}
	killed5678 := false
	for _, c := range h2.Calls {
		if c.Name == "kill" && len(c.Args) == 2 && c.Args[0] == "-TERM" && c.Args[1] == "5678" {
			killed5678 = true
		}
	}
	if !killed5678 {
		t.Fatalf("expected kill -TERM 5678, calls=%+v", h2.Calls)
	}
}
