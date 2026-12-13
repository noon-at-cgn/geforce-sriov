package setup

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/noon-at-cgn/geforce-sriov/internal/activate"
	"github.com/noon-at-cgn/geforce-sriov/internal/bundle"
	"github.com/noon-at-cgn/geforce-sriov/internal/config"
	"github.com/noon-at-cgn/geforce-sriov/internal/devices"
	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
	"github.com/noon-at-cgn/geforce-sriov/internal/vm"
)

func TestInstallSystemdUnits_UXNit3StaticRetypeWatchSeparatedFromEnabledUnits(t *testing.T) {
	ctx := context.Background()
	bdf, _ := devices.ParsePF("0000:03:00.0")

	t.Run("with_explicit_vf_types_reports_static_watch_separately", func(t *testing.T) {
		h := sys.NewFakeHost()
		var enabledUnits []string
		h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			if name == "systemctl" && len(args) == 2 && (args[0] == "enable" || args[0] == "reenable") {
				enabledUnits = append(enabledUnits, args[1])
			}
			return sys.ExecResult{ExitCode: 0}, nil
		}

		cfg := config.Default()
		cfg.BDFs = []devices.BDF{bdf}
		cfg.VFBAR1 = config.VFBAR1Auto
		cfg.TypePerCard[bdf] = 943

		var out bytes.Buffer
		if err := installSystemdUnits(ctx, h, HostSnapshot{}, cfg, activate.LivepatchPlan{AnyLivepatch: true}, "/usr/local/bin", defaultHookPath, &out); err != nil {
			t.Fatalf("installSystemdUnits: %v", err)
		}

		text := out.String()
		wantEnabledLine := "Installed and enabled systemd units (geforce-sriov-livepatch.service, geforce-sriov-activate.service)."
		if !strings.Contains(text, wantEnabledLine) {
			t.Fatalf("expected exact enabled units line %q, got:\n%s", wantEnabledLine, text)
		}
		wantStaticLine := "Installed static watch unit geforce-sriov-retype.path (started by activation)."
		if !strings.Contains(text, wantStaticLine) {
			t.Fatalf("expected static watch unit line %q, got:\n%s", wantStaticLine, text)
		}
		for _, u := range enabledUnits {
			if u == "geforce-sriov-retype.path" {
				t.Fatalf("must never call systemctl enable on static geforce-sriov-retype.path; enabled=%v", enabledUnits)
			}
		}
	})

	t.Run("type_auto_even_with_vfbar1_auto_no_static_watch_line", func(t *testing.T) {
		h := sys.NewFakeHost()
		cfg := config.Default()
		cfg.BDFs = []devices.BDF{bdf}
		cfg.FRL = config.FRLOff
		cfg.VFBAR1 = config.VFBAR1Auto

		var out bytes.Buffer
		if err := installSystemdUnits(ctx, h, HostSnapshot{}, cfg, activate.LivepatchPlan{AnyLivepatch: false}, "/usr/local/bin", defaultHookPath, &out); err != nil {
			t.Fatalf("installSystemdUnits: %v", err)
		}

		text := out.String()
		wantEnabledLine := "Installed and enabled systemd units (geforce-sriov-activate.service)."
		if !strings.Contains(text, wantEnabledLine) {
			t.Fatalf("expected exact enabled units line %q, got:\n%s", wantEnabledLine, text)
		}
		if strings.Contains(text, "geforce-sriov-retype.path") {
			t.Fatalf("unexpected geforce-sriov-retype.path mention when !HasAnyExplicitVFTypes:\n%s", text)
		}
	})

	t.Run("activate_ordered_in_sysinit_before_basic_and_migrates_legacy_multi_user_symlink", func(t *testing.T) {
		h := sys.NewFakeHost()
		legacyLink := "/etc/systemd/system/multi-user.target.wants/geforce-sriov-activate.service"
		h.AddSymlink(legacyLink, "/etc/systemd/system/geforce-sriov-activate.service")

		var reenables []string
		h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			if name == "systemctl" && len(args) == 2 && args[0] == "reenable" {
				reenables = append(reenables, args[1])
			}
			return sys.ExecResult{ExitCode: 0}, nil
		}

		cfg := config.Default()
		cfg.BDFs = []devices.BDF{bdf}
		var out bytes.Buffer
		if err := installSystemdUnits(ctx, h, HostSnapshot{}, cfg, activate.LivepatchPlan{AnyLivepatch: true}, "/usr/local/bin", defaultHookPath, &out); err != nil {
			t.Fatalf("installSystemdUnits: %v", err)
		}

		if _, err := h.Lstat(legacyLink); err == nil {
			t.Fatalf("expected legacy %s symlink to be removed on upgrade", legacyLink)
		}
		unitBytes, err := h.ReadFile("/etc/systemd/system/geforce-sriov-activate.service")
		if err != nil {
			t.Fatalf("read installed activate unit: %v", err)
		}
		unit := string(unitBytes)
		for _, want := range []string{
			"DefaultDependencies=no",
			"After=geforce-sriov-livepatch.service local-fs.target",
			"Before=sysinit.target basic.target multi-user.target shutdown.target",
			"WantedBy=sysinit.target",
		} {
			if !strings.Contains(unit, want) {
				t.Fatalf("installed geforce-sriov-activate.service missing %q:\n%s", want, unit)
			}
		}
		if strings.Contains(unit, "WantedBy=multi-user.target") {
			t.Fatalf("installed geforce-sriov-activate.service must not retain WantedBy=multi-user.target:\n%s", unit)
		}
		wantReenable := "geforce-sriov-livepatch.service,geforce-sriov-activate.service"
		if strings.Join(reenables, ",") != wantReenable {
			t.Fatalf("expected systemctl reenable for %s, got %v", wantReenable, reenables)
		}
	})
}

func TestNeedsPLMHelper(t *testing.T) {
	adaBDF, _ := devices.ParsePF("0000:03:00.0")
	ampBDF, _ := devices.ParsePF("0000:02:00.0")
	bwBDF, _ := devices.ParsePF("0000:04:00.0")

	adaCard := activate.CardInfo{BDF: adaBDF, Device: devices.Device{Generation: devices.GenAda}}
	ampCard := activate.CardInfo{BDF: ampBDF, Device: devices.Device{Generation: devices.GenAmpere}}
	bwCard := activate.CardInfo{BDF: bwBDF, Device: devices.Device{Generation: devices.GenBlackwell}}

	cases := []struct {
		name       string
		cards      []activate.CardInfo
		ari        bool
		tensorFP32 bool
		want       bool
	}{
		{"ada_ari_on_tensor_off", []activate.CardInfo{adaCard}, true, false, true},
		{"ada_ari_off_tensor_on", []activate.CardInfo{adaCard}, false, true, true},
		{"ampere_both_on", []activate.CardInfo{ampCard}, true, true, true},
		{"ada_both_off", []activate.CardInfo{adaCard}, false, false, false},
		{"blackwell_only_both_on", []activate.CardInfo{bwCard}, true, true, false},
		{"mixed_blackwell_and_ada", []activate.CardInfo{bwCard, adaCard}, true, true, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := config.Default()
			cfg.ARI = tc.ari
			cfg.TensorFP32 = tc.tensorFP32
			if got := needsPLMHelper(tc.cards, cfg); got != tc.want {
				t.Fatalf("needsPLMHelper(%s) = %v, want %v", tc.name, got, tc.want)
			}
		})
	}
}

func TestTryBuildGuestISO_SkipDriverPreservesExistingISO(t *testing.T) {
	ctx := context.Background()
	const pveISOPath = "/var/lib/vz/template/iso/" + vm.GuestToolsISOName
	const existingBytes = "EXISTING-COMBINED-1.3GB-ISO-SENTINEL"

	makePVEHost := func() (*sys.FakeHost, *int, *[]string) {
		h := sys.NewFakeHost()
		h.LookPaths["pvesm"] = "/usr/sbin/pvesm"
		h.LookPaths["xorriso"] = "/usr/bin/xorriso"
		h.AddFile("/usr/local/share/geforce-sriov/guest-tools/README.txt", "readme\n")
		xorrisoCalls := 0
		var lastArgs []string
		h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			switch name {
			case "pvesm":
				if len(args) > 0 && args[0] == "status" {
					return sys.ExecResult{Stdout: "Name  Type Status Total Used Avail %\nlocal dir active 100 10 90 10%\n"}, nil
				}
				if len(args) > 0 && args[0] == "path" {
					return sys.ExecResult{Stdout: pveISOPath + "\n"}, nil
				}
			case "xorriso":
				xorrisoCalls++
				lastArgs = append([]string(nil), args...)
				for i, a := range args {
					if a == "-o" && i+1 < len(args) {
						h.AddFile(args[i+1], "REBUILT-ISO-DATA")
					}
				}
				return sys.ExecResult{}, nil
			}
			return sys.ExecResult{}, nil
		}
		return h, &xorrisoCalls, &lastArgs
	}

	t.Run("skip_driver_without_bundle_preserves_existing_proxmox_iso", func(t *testing.T) {
		h, xorrisoCalls, _ := makePVEHost()
		h.AddFile(pveISOPath, existingBytes)

		cfg := config.Default()
		cfg.GuestTools = true
		cfg.GuestToolsStorage = "local"
		plan := &SetupPlan{Config: cfg, SkipDriver: true}
		snap := HostSnapshot{Hypervisor: vm.HypervisorProxmox}

		var out bytes.Buffer
		loc := tryBuildGuestISO(ctx, h, snap, plan, "/usr/local/share/geforce-sriov", "", "", "", &out)
		if *xorrisoCalls != 0 {
			t.Fatalf("expected xorriso not to run when preserving existing ISO, got %d calls", *xorrisoCalls)
		}
		got, err := h.ReadFile(pveISOPath)
		if err != nil || string(got) != existingBytes {
			t.Fatalf("existing ISO was modified: got %q (err=%v), want %q", string(got), err, existingBytes)
		}
		wantMsg := "Kept existing guest-tools ISO at " + pveISOPath + " (--skip-driver without --bundle)."
		if !strings.Contains(out.String(), wantMsg) {
			t.Fatalf("expected keep message %q, got:\n%s", wantMsg, out.String())
		}
		if loc == nil || loc.VMRef() != "local:iso/"+vm.GuestToolsISOName {
			t.Fatalf("expected returned GuestISOLocation for closing next-steps, got %+v", loc)
		}
	})

	t.Run("skip_driver_without_bundle_preserves_existing_non_proxmox_iso", func(t *testing.T) {
		h := sys.NewFakeHost()
		h.LookPaths["xorriso"] = "/usr/bin/xorriso"
		h.AddFile("/usr/local/share/geforce-sriov/guest-tools/README.txt", "readme\n")
		h.AddFile(vm.DefaultGuestISOPath, existingBytes)
		xorrisoCalls := 0
		h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			if name == "xorriso" {
				xorrisoCalls++
			}
			return sys.ExecResult{}, nil
		}

		cfg := config.Default()
		cfg.GuestTools = true
		plan := &SetupPlan{Config: cfg, SkipDriver: true}
		snap := HostSnapshot{Hypervisor: vm.HypervisorLibvirt}

		var out bytes.Buffer
		loc := tryBuildGuestISO(ctx, h, snap, plan, "/usr/local/share/geforce-sriov", "", "", "", &out)
		if xorrisoCalls != 0 {
			t.Fatalf("expected xorriso not to run, got %d calls", xorrisoCalls)
		}
		got, err := h.ReadFile(vm.DefaultGuestISOPath)
		if err != nil || string(got) != existingBytes {
			t.Fatalf("existing ISO was modified: got %q (err=%v)", string(got), err)
		}
		wantMsg := "Kept existing guest-tools ISO at " + vm.DefaultGuestISOPath + " (--skip-driver without --bundle)."
		if !strings.Contains(out.String(), wantMsg) {
			t.Fatalf("expected keep message %q, got:\n%s", wantMsg, out.String())
		}
		if loc == nil || loc.Path != vm.DefaultGuestISOPath {
			t.Fatalf("expected returned GuestISOLocation %s, got %+v", vm.DefaultGuestISOPath, loc)
		}
	})

	t.Run("skip_driver_when_iso_missing_still_builds", func(t *testing.T) {
		h, xorrisoCalls, _ := makePVEHost()
		// No existing ISO at pveISOPath.

		cfg := config.Default()
		cfg.GuestTools = true
		cfg.GuestToolsStorage = "local"
		plan := &SetupPlan{Config: cfg, SkipDriver: true}
		snap := HostSnapshot{Hypervisor: vm.HypervisorProxmox}

		var out bytes.Buffer
		loc := tryBuildGuestISO(ctx, h, snap, plan, "/usr/local/share/geforce-sriov", "", "", "", &out)
		if *xorrisoCalls != 1 {
			t.Fatalf("expected xorriso to build missing ISO, got %d calls", *xorrisoCalls)
		}
		if loc == nil || loc.Path != pveISOPath {
			t.Fatalf("expected built ISO location %s, got %+v", pveISOPath, loc)
		}
		if !strings.Contains(out.String(), "Built combined guest-tools ISO at "+pveISOPath+".") {
			t.Fatalf("expected built message, got:\n%s", out.String())
		}
	})

	t.Run("skip_driver_with_bundle_rebuilds_existing_iso_with_drivers", func(t *testing.T) {
		h, xorrisoCalls, lastArgs := makePVEHost()
		h.AddFile(pveISOPath, existingBytes)
		h.AddFile("/tmp/NVIDIA-Linux-x86_64-620.73.04-grid.run", "fake-linux-driver")
		h.AddFile("/tmp/620.73_grid_win10_win11_64bit_international.exe", "fake-win-driver")

		cfg := config.Default()
		cfg.GuestTools = true
		cfg.GuestToolsStorage = "local"
		plan := &SetupPlan{
			Config:     cfg,
			SkipDriver: true,
			BundlePath: "/tmp/vgpu-bundle.zip",
			Bundle: &bundle.Bundle{
				Path:         "/tmp/vgpu-bundle.zip",
				LinuxGuest:   bundle.Member{Name: "NVIDIA-Linux-x86_64-620.73.04-grid.run", Version: "620.73.04"},
				WindowsGuest: bundle.Member{Name: "620.73_grid_win10_win11_64bit_international.exe", Version: "620.73"},
			},
		}
		snap := HostSnapshot{Hypervisor: vm.HypervisorProxmox}

		var out bytes.Buffer
		loc := tryBuildGuestISO(ctx, h, snap, plan, "/usr/local/share/geforce-sriov",
			"/tmp/NVIDIA-Linux-x86_64-620.73.04-grid.run", "620.73.04",
			"/tmp/620.73_grid_win10_win11_64bit_international.exe", &out)
		if *xorrisoCalls != 1 {
			t.Fatalf("expected xorriso to rebuild ISO when --bundle is provided, got %d calls", *xorrisoCalls)
		}
		if loc == nil || loc.Path != pveISOPath {
			t.Fatalf("expected rebuilt ISO location %s, got %+v", pveISOPath, loc)
		}
		got, err := h.ReadFile(pveISOPath)
		if err != nil || string(got) != "REBUILT-ISO-DATA" {
			t.Fatalf("expected rebuilt ISO bytes, got %q (err=%v)", string(got), err)
		}
		joined := strings.Join(*lastArgs, " ")
		if !strings.Contains(joined, "nvidia/linux/NVIDIA-Linux-x86_64-620.73.04-grid.run=") ||
			!strings.Contains(joined, "nvidia/windows/620.73_grid_win10_win11_64bit_international.exe=") {
			t.Fatalf("expected driver grafts in rebuilt ISO, got args:\n%s", joined)
		}
	})

	t.Run("dry_run_skip_driver_reports_keep_vs_build", func(t *testing.T) {
		h, _, _ := makePVEHost()
		cfg := config.Default()
		cfg.GuestTools = true
		cfg.GuestToolsStorage = "local"
		plan := &SetupPlan{Config: cfg, SkipDriver: true, DryRun: true}
		snap := HostSnapshot{Hypervisor: vm.HypervisorProxmox}

		// Missing ISO -> would build.
		var outMissing, errMissing bytes.Buffer
		if rc := runDryPlan(ctx, h, snap, plan, &outMissing, &errMissing, "/usr/local/bin"); rc != ExitOK {
			t.Fatalf("dry-run missing ISO rc=%d stderr=%s", rc, errMissing.String())
		}
		if !strings.Contains(outMissing.String(), "[dry-run] Would build combined guest-tools ISO at "+pveISOPath+".") {
			t.Fatalf("expected dry-run build message, got:\n%s", outMissing.String())
		}

		// Existing ISO -> would keep.
		h.AddFile(pveISOPath, existingBytes)
		var outKeep, errKeep bytes.Buffer
		if rc := runDryPlan(ctx, h, snap, plan, &outKeep, &errKeep, "/usr/local/bin"); rc != ExitOK {
			t.Fatalf("dry-run existing ISO rc=%d stderr=%s", rc, errKeep.String())
		}
		wantKeep := "[dry-run] Would keep existing guest-tools ISO at " + pveISOPath + " (--skip-driver without --bundle)."
		if !strings.Contains(outKeep.String(), wantKeep) {
			t.Fatalf("expected dry-run keep message %q, got:\n%s", wantKeep, outKeep.String())
		}
	})
}

func TestApply_SkipDriverWithBundleExtractsAndRebuildsISO(t *testing.T) {
	ctx := context.Background()
	h := sys.NewFakeHost()
	h.UID = 0
	h.LookPaths["virsh"] = "/usr/bin/virsh"
	h.LookPaths["xorriso"] = "/usr/bin/xorriso"

	addFakeGPU(h, "0000:01:00.0", 0x2b85, false, 4)
	h.AddFile("/sys/bus/pci/devices/0000:01:00.0/ari_enabled", "1\n")
	h.AddFile("/usr/local/share/geforce-sriov/guest-tools/README.txt", "readme\n")
	// Pre-existing ISO should be overwritten because --bundle IS explicitly passed.
	h.AddFile(vm.DefaultGuestISOPath, "OLD-ISO-BYTES")
	// Loaded nvidia forces reboot-needed exit right after modprobe/ISO so we don't need full activation mocks.
	h.AddFile("/proc/modules", "nvidia 12345 0 - Live 0x0\n")
	h.AddFileBytes("/bundles/NVIDIA-GRID-Linux-KVM-620.70.04-620.73.04-620.73.zip",
		makeZipBundleBytes(t, "620.70.04", "620.73.04", "620.73"), 0o644)

	var xorrisoArgs []string
	h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
		if name == "xorriso" {
			xorrisoArgs = append([]string(nil), args...)
			for i, a := range args {
				if a == "-o" && i+1 < len(args) {
					h.AddFile(args[i+1], "NEW-COMBINED-ISO")
				}
			}
		}
		return sys.ExecResult{ExitCode: 0}, nil
	}

	var out, errOut bytes.Buffer
	rc := Run(ctx, h, &fakePatcher{}, []string{
		"--yes",
		"--skip-driver",
		"--bundle", "/bundles/NVIDIA-GRID-Linux-KVM-620.70.04-620.73.04-620.73.zip",
	}, nil, &out, &errOut)
	if rc != ExitOK {
		t.Fatalf("setup --skip-driver --bundle failed (rc=%d): stderr=%s\nstdout=%s", rc, errOut.String(), out.String())
	}
	got, err := h.ReadFile(vm.DefaultGuestISOPath)
	if err != nil || string(got) != "NEW-COMBINED-ISO" {
		t.Fatalf("expected rebuilt ISO at %s, got %q (err=%v)", vm.DefaultGuestISOPath, string(got), err)
	}
	joined := strings.Join(xorrisoArgs, " ")
	if !strings.Contains(joined, "nvidia/linux/NVIDIA-Linux-x86_64-620.73.04-grid.run=") ||
		!strings.Contains(joined, "nvidia/windows/620.73_grid_win10_win11_64bit_international.exe=") {
		t.Fatalf("expected both guest drivers grafted from --bundle under --skip-driver, got:\n%s", joined)
	}
}
