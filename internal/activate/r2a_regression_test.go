// SPDX-License-Identifier: MIT

package activate

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/noon-at-cgn/geforce-sriov/internal/config"
	"github.com/noon-at-cgn/geforce-sriov/internal/devices"
	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
)

// P1-1 regression: RunLivepatch acquires sys.RunLock for both plain livepatch
// and --load-driver, and holds the lock continuously across BeforeLoadDriver
// and module loading with zero unlocked race window.
func TestR2A_P1_1_RunLivepatchHoldsRunLockContinuously(t *testing.T) {
	bwBDF, _ := devices.ParsePF("0000:04:00.0")
	cfg := config.Default()
	cfg.BDFs = []devices.BDF{bwBDF}
	cfg.VFs = 1
	cfg.ForcePerCard[bwBDF] = devices.MechVFCount

	t.Run("plain_livepatch_refuses_when_lock_held", func(t *testing.T) {
		fh := sys.NewFakeHost()
		addFakeCard(fh, fakeCardSpec{bdf: bwBDF.String(), deviceID: 0x2d04, hasSRIOV: true, totalVFs: 1, hwTotalVFs: 1, ariCapable: true})
		release, err := sys.RunLock(fh)
		if err != nil {
			t.Fatalf("RunLock: %v", err)
		}
		defer release()

		var out bytes.Buffer
		err = RunLivepatch(context.Background(), fh, cfg, fastOpts(&out))
		assertExitCode(t, err, ExitBusy)
	})

	t.Run("load_driver_holds_lock_across_before_load_and_modprobe", func(t *testing.T) {
		fh := sys.NewFakeHost()
		addFakeCard(fh, fakeCardSpec{bdf: bwBDF.String(), deviceID: 0x2d04, hasSRIOV: true, totalVFs: 1, hwTotalVFs: 1, ariCapable: true})
		fh.AddFile("/proc/driver/nvidia/params", "EnableGpuFirmware: 0\n")

		lockHeldInBefore := false
		lockHeldInModprobe := false
		wireStandardExecHandler(fh, nil)
		origExec := fh.ExecHandler
		fh.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			if name == "modprobe" {
				if _, lerr := sys.RunLock(fh); errors.Is(lerr, sys.ErrBusy) {
					lockHeldInModprobe = true
				}
			}
			return origExec(name, args)
		}

		var out bytes.Buffer
		opts := fastOpts(&out)
		opts.LoadDriver = true
		opts.BeforeLoadDriver = func(_ context.Context) {
			if _, lerr := sys.RunLock(fh); errors.Is(lerr, sys.ErrBusy) {
				lockHeldInBefore = true
			}
		}
		if err := RunLivepatch(context.Background(), fh, cfg, opts); err != nil {
			t.Fatalf("RunLivepatch --load-driver failed: %v", err)
		}
		if !lockHeldInBefore {
			t.Fatalf("expected sys.RunLock held inside BeforeLoadDriver")
		}
		if !lockHeldInModprobe {
			t.Fatalf("expected sys.RunLock held continuously during modprobe")
		}
		// Lock must be released after RunLivepatch returns.
		release, err := sys.RunLock(fh)
		if err != nil {
			t.Fatalf("expected sys.RunLock released after RunLivepatch, got %v", err)
		}
		release()
	})
}

// P1-2 regression: configureCardsVFs active-VM skip logic checks override_bar1_size=1,
// FRLDefault divergence, and unreadable vgpu_params (perr != nil) while still skipping
// active VFs whose live state matches config.
func TestR2A_P1_2_ActiveVFDivergenceChecks(t *testing.T) {
	pf := devices.BDF{Domain: 0, Bus: 0x04, Slot: 0, Func: 0}
	vf := "0000:04:00.2"

	setupActiveVF := func(vgpuParams string, removeParams bool) (*sys.FakeHost, []CardInfo) {
		fh := sys.NewFakeHost()
		_ = fh.MkdirAll("/run/systemd/system", 0o755)
		addFakeCard(fh, fakeCardSpec{bdf: pf.String(), deviceID: 0x2684, driver: "nvidia", hasSRIOV: true, totalVFs: 2, numVFs: 1})
		addFakeVFs(fh, pf.String(), []string{vf}, "nvidia", 943)
		vfReal, _ := fh.Realpath("/sys/bus/pci/devices/" + vf)
		paramsFile := filepath.Join(vfReal, "nvidia", "vgpu_params")
		if removeParams {
			_ = fh.Remove(paramsFile)
		} else {
			fh.AddFile(paramsFile, vgpuParams)
		}
		fh.AddFile("/proc/9001/cmdline", "/usr/bin/qemu-system-x86_64\x00-device\x00vfio-pci,host="+vf+"\x00")
		return fh, []CardInfo{InspectCard(fh, pf)}
	}

	t.Run("refuses_missing_override_bar1_size_when_vf_bar1_enabled", func(t *testing.T) {
		fh, cards := setupActiveVF("frame_rate_limiter=0,linux_interrupt_optimization=1\n", false)
		cfg := config.Default()
		cfg.BDFs = []devices.BDF{pf}
		cfg.TypePerCard[pf] = 943
		cfg.FRL = config.FRLOff
		cfg.VFBAR1 = config.VFBAR1Auto

		var out bytes.Buffer
		err := configureCardsVFs(context.Background(), fh, cfg, cards, fastOpts(&out))
		assertExitCode(t, err, ExitRefused)
	})

	t.Run("refuses_stale_override_bar1_size_when_vf_bar1_off", func(t *testing.T) {
		fh, cards := setupActiveVF("linux_interrupt_optimization=1,override_bar1_size=1\n", false)
		cfg := config.Default()
		cfg.BDFs = []devices.BDF{pf}
		cfg.TypePerCard[pf] = 943
		cfg.FRL = config.FRLDefault
		cfg.VFBAR1 = config.VFBAR1Off

		var out bytes.Buffer
		err := configureCardsVFs(context.Background(), fh, cfg, cards, fastOpts(&out))
		assertExitCode(t, err, ExitRefused)
	})

	t.Run("refuses_stale_frl_off_when_config_is_frl_default", func(t *testing.T) {
		fh, cards := setupActiveVF("frame_rate_limiter=0,linux_interrupt_optimization=1,override_bar1_size=1\n", false)
		cfg := config.Default()
		cfg.BDFs = []devices.BDF{pf}
		cfg.TypePerCard[pf] = 943
		cfg.FRL = config.FRLDefault
		cfg.VFBAR1 = config.VFBAR1Auto

		var out bytes.Buffer
		err := configureCardsVFs(context.Background(), fh, cfg, cards, fastOpts(&out))
		assertExitCode(t, err, ExitRefused)
	})

	t.Run("refuses_unreadable_vgpu_params_when_overrides_configured", func(t *testing.T) {
		fh, cards := setupActiveVF("", true)
		cfg := config.Default()
		cfg.BDFs = []devices.BDF{pf}
		cfg.TypePerCard[pf] = 943
		cfg.FRL = config.FRLDefault
		cfg.VFBAR1 = config.VFBAR1Auto

		var out bytes.Buffer
		err := configureCardsVFs(context.Background(), fh, cfg, cards, fastOpts(&out))
		assertExitCode(t, err, ExitRefused)
	})

	t.Run("skips_cleanly_when_type_and_params_match", func(t *testing.T) {
		fh, cards := setupActiveVF("linux_interrupt_optimization=1,override_bar1_size=1\n", false)
		cfg := config.Default()
		cfg.BDFs = []devices.BDF{pf}
		cfg.TypePerCard[pf] = 943
		cfg.FRL = config.FRLDefault
		cfg.VFBAR1 = config.VFBAR1Auto

		var out bytes.Buffer
		if err := configureCardsVFs(context.Background(), fh, cfg, cards, fastOpts(&out)); err != nil {
			t.Fatalf("expected matching active VF skipped cleanly, got: %v", err)
		}
		if !strings.Contains(out.String(), "skipping active VM VF") {
			t.Fatalf("expected skipping active VM VF log, got:\n%s", out.String())
		}
	})
}

// P2-1 regression: active display manager refusal (!opts.StopDM) MUST fire BEFORE
// handoffFirmwareFB unbinds simple-framebuffer in activate.Run, loadDriverForActivation,
// and ensurePFBAR1SizeWithRestore.
func TestR2A_P2_1_DisplayManagerRefusalRunsBeforeFirmwareFBUnbind(t *testing.T) {
	pf := devices.BDF{Domain: 0, Bus: 0x03, Slot: 0, Func: 0}

	setupBootGPUWithSimpleFB := func() (*sys.FakeHost, CardInfo, string) {
		fh := sys.NewFakeHost()
		_ = fh.MkdirAll("/run/systemd/system", 0o755)
		fh.UnitsActive["sddm.service"] = true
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
		return fh, InspectCard(fh, pf), unbindPath
	}

	t.Run("activate_Run_refuses_before_unbinding_simple_framebuffer", func(t *testing.T) {
		fh, _, unbindPath := setupBootGPUWithSimpleFB()
		cfg := config.Default()
		cfg.BDFs = []devices.BDF{pf}
		cfg.HostDisplay = config.HostDisplayDesktop

		var out bytes.Buffer
		err := Run(context.Background(), fh, cfg, fastOpts(&out))
		assertExitCode(t, err, ExitRefused)
		if got, _ := fh.ReadFile(unbindPath); string(got) != "" {
			t.Fatalf("simple-framebuffer was unbound before ExitRefused: unbind=%q", string(got))
		}
	})

	t.Run("loadDriverForActivation_refuses_before_unbinding_simple_framebuffer", func(t *testing.T) {
		fh, card, unbindPath := setupBootGPUWithSimpleFB()
		cfg := config.Default()
		cfg.BDFs = []devices.BDF{pf}
		cfg.HostDisplay = config.HostDisplayConsole

		var out bytes.Buffer
		_, err := loadDriverForActivation(context.Background(), fh, cfg, []CardInfo{card}, fastOpts(&out))
		assertExitCode(t, err, ExitRefused)
		if got, _ := fh.ReadFile(unbindPath); string(got) != "" {
			t.Fatalf("simple-framebuffer was unbound in loadDriverForActivation before ExitRefused: unbind=%q", string(got))
		}
	})
}
