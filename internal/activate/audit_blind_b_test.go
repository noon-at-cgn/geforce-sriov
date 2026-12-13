// SPDX-License-Identifier: MIT

package activate

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"path/filepath"
	"strings"
	"testing"

	"github.com/noon-at-cgn/geforce-sriov/internal/config"
	"github.com/noon-at-cgn/geforce-sriov/internal/devices"
	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
)

type orderTrackHost struct {
	*sys.FakeHost
	events   []string
	lockDir  string
	failPath map[string]error
}

func (o *orderTrackHost) RootPath(elem ...string) string {
	if o.lockDir != "" && len(elem) == 3 && elem[0] == "run" && elem[1] == "geforce-sriov" && elem[2] == "lock" {
		return filepath.Join(o.lockDir, "lock")
	}
	return o.FakeHost.RootPath(elem...)
}

func (o *orderTrackHost) WriteFile(path string, data []byte, perm fs.FileMode) error {
	o.events = append(o.events, "write:"+path+"="+strings.TrimSpace(string(data)))
	if err, ok := o.failPath[path]; ok {
		return err
	}
	return o.FakeHost.WriteFile(path, data, perm)
}

func (o *orderTrackHost) Run(ctx context.Context, name string, args ...string) (sys.ExecResult, error) {
	o.events = append(o.events, "run:"+name+" "+strings.Join(args, " "))
	return o.FakeHost.Run(ctx, name, args...)
}

func TestBlindAuditB_P1_2_DisplayManagerStoppedBeforePreLoadAndHostDisplayOffBootVGA(t *testing.T) {
	pf := devices.BDF{Domain: 0, Bus: 0x03, Slot: 0, Func: 0}

	makeBootHost := func(t *testing.T) (*orderTrackHost, string) {
		t.Helper()
		fh := sys.NewFakeHost()
		_ = fh.MkdirAll("/run/systemd/system", 0o755)
		fh.UnitsActive["display-manager.service"] = true
		addFakeCard(fh, fakeCardSpec{
			bdf: pf.String(), deviceID: 0x2786, bootVGA: true, hasSRIOV: true, totalVFs: 4, hwTotalVFs: 4,
		})
		pfReal, _ := fh.Realpath("/sys/bus/pci/devices/" + pf.String())
		fbReal := filepath.Join(pfReal, "simple-framebuffer.0")
		_ = fh.MkdirAll(fbReal, 0o755)
		fh.AddSymlink("/sys/bus/platform/devices/simple-framebuffer.0", fbReal)
		fh.AddSymlink(filepath.Join(fbReal, "driver"), "/sys/bus/platform/drivers/simple-framebuffer")
		unbindPath := "/sys/bus/platform/drivers/simple-framebuffer/unbind"
		fh.AddFile(unbindPath, "")
		fh.AddFile("/sys/class/graphics/fb0/name", "simpledrmdrmfb\n")
		wireStandardExecHandler(fh, map[string][]string{pf.String(): {"0000:03:00.4"}})

		oh := &orderTrackHost{
			FakeHost: fh,
			lockDir:  t.TempDir(),
			failPath: make(map[string]error),
		}
		return oh, unbindPath
	}

	t.Run("stop_dm_runs_before_fb_unbind_and_pci_and_modprobe", func(t *testing.T) {
		oh, unbindPath := makeBootHost(t)
		cfg := config.Default()
		cfg.BDFs = []devices.BDF{pf}
		cfg.VFs = 1
		cfg.HostDisplay = config.HostDisplayDesktop

		var out bytes.Buffer
		opts := fastOpts(&out)
		opts.StopDM = true
		if err := Run(context.Background(), oh, cfg, opts); err != nil {
			t.Fatalf("Run failed: %v\nlog:\n%s", err, out.String())
		}

		stopIdx := -1
		firstDestructiveIdx := -1
		for i, ev := range oh.events {
			if ev == "run:systemctl stop display-manager.service" && stopIdx == -1 {
				stopIdx = i
			}
			if firstDestructiveIdx == -1 && (strings.Contains(ev, unbindPath) ||
				strings.Contains(ev, "geforce_sriov_plm") ||
				strings.Contains(ev, "/remove=") ||
				strings.Contains(ev, "/rescan=") ||
				strings.HasPrefix(ev, "run:modprobe nvidia")) {
				firstDestructiveIdx = i
			}
		}
		if stopIdx < 0 {
			t.Fatalf("expected systemctl stop display-manager.service, events=%v", oh.events)
		}
		if firstDestructiveIdx >= 0 && stopIdx > firstDestructiveIdx {
			t.Fatalf("display-manager was stopped AFTER destructive pre-load/FB/PCI step (stopIdx=%d, firstDestructiveIdx=%d)\nevents=%v",
				stopIdx, firstDestructiveIdx, oh.events)
		}
		if !oh.UnitsActive["display-manager.service"] {
			t.Fatalf("expected display-manager.service restarted on host_display=desktop")
		}
	})

	t.Run("host_display_off_with_boot_vga_refuses_active_dm_and_stops_when_flag_set", func(t *testing.T) {
		oh, unbindPath := makeBootHost(t)
		cfg := config.Default()
		cfg.BDFs = []devices.BDF{pf}
		cfg.VFs = 1
		cfg.HostDisplay = config.HostDisplayOff

		var out bytes.Buffer
		err := Run(context.Background(), oh, cfg, fastOpts(&out))
		assertExitCode(t, err, ExitRefused)
		if got, _ := oh.ReadFile(unbindPath); string(got) != "" {
			t.Fatalf("simple-framebuffer was unbound before ExitRefused on host_display=off: %q", string(got))
		}

		// With --stop-display-manager, stops DM cleanly and leaves it stopped for host_display=off.
		out.Reset()
		opts := fastOpts(&out)
		opts.StopDM = true
		if err := Run(context.Background(), oh, cfg, opts); err != nil {
			t.Fatalf("Run(host_display=off, StopDM=true) failed: %v\nlog:\n%s", err, out.String())
		}
		if oh.UnitsActive["display-manager.service"] {
			t.Fatalf("expected display-manager.service left stopped on host_display=off")
		}
	})

	t.Run("host_display_off_with_non_boot_vga_does_not_refuse_active_dm", func(t *testing.T) {
		fh := sys.NewFakeHost()
		_ = fh.MkdirAll("/run/systemd/system", 0o755)
		fh.UnitsActive["gdm.service"] = true
		addFakeCard(fh, fakeCardSpec{
			bdf: pf.String(), deviceID: 0x2786, bootVGA: false, hasSRIOV: true, totalVFs: 4, hwTotalVFs: 4,
		})
		cfg := config.Default()
		cfg.BDFs = []devices.BDF{pf}
		cfg.HostDisplay = config.HostDisplayOff

		var out bytes.Buffer
		if err := checkActiveDisplayManagerRefusal(context.Background(), fh, cfg, []CardInfo{InspectCard(fh, pf)}, fastOpts(&out)); err != nil {
			t.Fatalf("non-BootVGA card with host_display=off must not refuse active DM: %v", err)
		}
	})
}

func TestBlindAuditB_P1_6_EnsureDaemonsRefreshesVGPUDAndMgrWhenVFTypesMissing(t *testing.T) {
	pfBDF, _ := devices.ParsePF("0000:03:00.0")
	vfBDF := "0000:03:00.4"

	t.Run("systemd_oneshot_already_exited_0_but_vf_sysfs_missing_reruns_vgpud_and_restarts_mgr", func(t *testing.T) {
		fh := sys.NewFakeHost()
		_ = fh.MkdirAll("/run/systemd/system", 0o755)
		addFakeCard(fh, fakeCardSpec{bdf: pfBDF.String(), deviceID: 0x2783, hasSRIOV: true, totalVFs: 4})
		addFakeVFs(fh, pfBDF.String(), []string{vfBDF}, "nvidia", 0)
		vfReal, _ := fh.Realpath("/sys/bus/pci/devices/" + vfBDF)
		_ = fh.Remove(filepath.Join(vfReal, "nvidia", "current_vgpu_type"))

		fh.UnitsActive["nvidia-vgpud.service"] = false
		fh.UnitsActive["nvidia-vgpu-mgr.service"] = true

		restartedVGPUD := false
		restartedMgr := false
		fh.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			if name == "systemctl" && len(args) >= 1 {
				switch args[0] {
				case "show":
					return sys.ExecResult{
						Stdout: "ActiveState=inactive\nSubState=dead\nType=oneshot\nResult=success\nExecMainStatus=0\nExecMainStartTimestampMonotonic=98765\n",
					}, nil
				case "restart":
					if len(args) >= 2 && args[1] == "nvidia-vgpud.service" {
						restartedVGPUD = true
					}
					if len(args) >= 2 && args[1] == "nvidia-vgpu-mgr.service" {
						restartedMgr = true
						fh.AddFile(filepath.Join(vfReal, "nvidia", "current_vgpu_type"), "0\n")
					}
				}
			}
			return sys.ExecResult{}, nil
		}

		var out bytes.Buffer
		cards := []CardInfo{InspectCard(fh, pfBDF)}
		if err := ensureDaemons(context.Background(), fh, cards, fastOpts(&out)); err != nil {
			t.Fatalf("ensureDaemons: %v", err)
		}
		if !restartedVGPUD || !restartedMgr {
			t.Fatalf("expected nvidia-vgpud AND nvidia-vgpu-mgr restarted when VF sysfs missing (restartedVGPUD=%v restartedMgr=%v)\nlog:\n%s",
				restartedVGPUD, restartedMgr, out.String())
		}
	})

	t.Run("systemd_config_changed_reruns_vgpud_without_restarting_healthy_mgr", func(t *testing.T) {
		fh := sys.NewFakeHost()
		_ = fh.MkdirAll("/run/systemd/system", 0o755)
		addFakeCard(fh, fakeCardSpec{bdf: pfBDF.String(), deviceID: 0x2783, hasSRIOV: true, totalVFs: 4})
		addFakeVFs(fh, pfBDF.String(), []string{vfBDF}, "nvidia", 0)
		fh.UnitsActive["nvidia-vgpud.service"] = true
		fh.UnitsActive["nvidia-vgpu-mgr.service"] = true

		restartedVGPUD := false
		restartedMgr := false
		fh.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			if name == "systemctl" && len(args) >= 2 && args[0] == "restart" {
				if args[1] == "nvidia-vgpud.service" {
					restartedVGPUD = true
				}
				if args[1] == "nvidia-vgpu-mgr.service" {
					restartedMgr = true
				}
			}
			return sys.ExecResult{}, nil
		}

		var out bytes.Buffer
		cards := []CardInfo{InspectCard(fh, pfBDF)}
		if err := ensureDaemonsWithRefresh(context.Background(), fh, cards, true, fastOpts(&out)); err != nil {
			t.Fatalf("ensureDaemonsWithRefresh: %v", err)
		}
		if !restartedVGPUD {
			t.Fatalf("expected nvidia-vgpud restarted when config/drop-in changed")
		}
		if restartedMgr {
			t.Fatalf("must not restart nvidia-vgpu-mgr when VF sysfs is already populated")
		}
	})

	t.Run("direct_vgpud_ok_set_for_boot_but_mdev_types_missing_reruns_vgpud_and_restarts_mgr", func(t *testing.T) {
		h := newUnraidFakeHost()
		addFakeCard(h, fakeCardSpec{bdf: pfBDF.String(), deviceID: 0x2783, hasSRIOV: true, totalVFs: 4})
		addFakeVFs(h, pfBDF.String(), []string{vfBDF}, "nvidia", 0)
		h.AddFile(config.VGPUDOKPath, h.Boot+"\n")
		h.AddFile("/proc/7777/comm", "nvidia-vgpu-mgr\n")
		h.AddFile(config.VGPUMgrPIDPath, "7777\n")
		h.LookPaths["nvidia-vgpud"] = "/usr/bin/nvidia-vgpud"
		h.LookPaths["nvidia-vgpu-mgr"] = "/usr/bin/nvidia-vgpu-mgr"

		ranVGPUD := false
		restartedMgr := false
		h.ExecEnvHandler = func(_ []string, _ string, name string, args []string) (sys.ExecResult, error) {
			if name == "kill" {
				_ = h.Remove("/proc/7777/comm")
				return sys.ExecResult{}, nil
			}
			if name == "sh" && len(args) >= 4 && args[3] == "/usr/bin/nvidia-vgpud" {
				ranVGPUD = true
				return sys.ExecResult{}, nil
			}
			if name == "sh" && len(args) >= 4 && args[3] == "/usr/bin/nvidia-vgpu-mgr" {
				restartedMgr = true
				h.AddFile("/proc/8888/comm", "nvidia-vgpu-mgr\n")
				vfReal, _ := h.Realpath("/sys/bus/pci/devices/" + vfBDF)
				h.AddFile(filepath.Join(vfReal, "mdev_supported_types", "nvidia-1000", "name"), "GRID\n")
				return sys.ExecResult{Stdout: "8888\n"}, nil
			}
			return sys.ExecResult{}, nil
		}

		var out bytes.Buffer
		cards := []CardInfo{InspectCard(h, pfBDF)}
		if err := ensureDaemons(context.Background(), h, cards, fastOpts(&out)); err != nil {
			t.Fatalf("ensureDaemons direct: %v", err)
		}
		if !ranVGPUD || !restartedMgr {
			t.Fatalf("expected nvidia-vgpud re-run AND nvidia-vgpu-mgr restart when mdev_supported_types missing despite vgpud.ok (ranVGPUD=%v restartedMgr=%v)",
				ranVGPUD, restartedMgr)
		}
	})
}

func TestBlindAuditB_P2_1_RunRetypeAcquiresRunLock(t *testing.T) {
	bwBDF, _ := devices.ParsePF("0000:04:00.0")
	vfBDF := "0000:04:00.2"
	fh := sys.NewFakeHost()
	addFakeCard(fh, fakeCardSpec{
		bdf: bwBDF.String(), deviceID: 0x2d04, hasSRIOV: true, totalVFs: 2, numVFs: 1, hwTotalVFs: 2, driver: "nvidia",
	})
	addFakeVFs(fh, bwBDF.String(), []string{vfBDF}, "nvidia", 0)
	fh.UnitsActive["nvidia-vgpu-mgr.service"] = true

	cfg := config.Default()
	cfg.BDFs = []devices.BDF{bwBDF}
	cfg.Type = 1521

	release, err := sys.RunLock(fh)
	if err != nil {
		t.Fatalf("acquire test RunLock: %v", err)
	}
	defer release()

	// Capkeeper mode (vfFilter == "") returns nil quietly on ErrBusy without mutating VF sysfs.
	var out bytes.Buffer
	if err := RunRetype(context.Background(), fh, cfg, "", &out); err != nil {
		t.Fatalf("capkeeper RunRetype under busy lock must return nil, got: %v", err)
	}
	if cur := readVFCurrentType(fh, devices.BDF{Domain: 0, Bus: 0x04, Slot: 0, Func: 2}); cur != 0 {
		t.Fatalf("capkeeper mutated VF type while lock held: cur=%d", cur)
	}

	// Explicit single-VF mode returns ExitBusy without mutating VF sysfs.
	err = RunRetype(context.Background(), fh, cfg, vfBDF, &out)
	assertExitCode(t, err, ExitBusy)
	if cur := readVFCurrentType(fh, devices.BDF{Domain: 0, Bus: 0x04, Slot: 0, Func: 2}); cur != 0 {
		t.Fatalf("single-VF RunRetype mutated VF type while lock held: cur=%d", cur)
	}
}

func TestBlindAuditB_P2_4_ReleaseUnselectedGPUsResetsUnbindLockOnError(t *testing.T) {
	selBDF, _ := devices.ParsePF("0000:03:00.0")
	unselBDF := "0000:05:00.0"

	for _, tc := range []struct {
		name     string
		failPath string
	}{
		{"driver_override_error", "/sys/bus/pci/devices/" + unselBDF + "/driver_override"},
		{"unbind_error", "/sys/bus/pci/drivers/nvidia/unbind"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fh := sys.NewFakeHost()
			addFakeCard(fh, fakeCardSpec{bdf: selBDF.String(), deviceID: 0x2783, driver: "nvidia"})
			// Unlisted NVIDIA GPU (deviceID 0x1b80) bound to nvidia.
			addFakeCard(fh, fakeCardSpec{bdf: unselBDF, deviceID: 0x1b80, driver: "nvidia"})
			lockPath := "/proc/driver/nvidia/gpus/" + unselBDF + "/unbindLock"
			ovrPath := "/sys/bus/pci/devices/" + unselBDF + "/driver_override"
			fh.AddFile(lockPath, "0\n")
			fh.AddFile(ovrPath, "\n")
			fh.AddFile("/sys/bus/pci/drivers/nvidia/unbind", "")

			oh := &orderTrackHost{
				FakeHost: fh,
				failPath: map[string]error{
					tc.failPath: errors.New("simulated EBUSY"),
				},
			}
			cfg := config.Default()
			cfg.BDFs = []devices.BDF{selBDF}
			var out bytes.Buffer
			releaseUnselectedGPUs(context.Background(), oh, cfg, fastOpts(&out))

			if got, err := sys.ReadTrimmed(fh, lockPath); err != nil || got != "0" {
				t.Fatalf("unbindLock left stuck after %s: got=%q err=%v", tc.name, got, err)
			}
		})
	}
}
