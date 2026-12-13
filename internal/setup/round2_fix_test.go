// SPDX-License-Identifier: MIT

package setup

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/noon-at-cgn/geforce-sriov/internal/activate"
	"github.com/noon-at-cgn/geforce-sriov/internal/config"
	"github.com/noon-at-cgn/geforce-sriov/internal/devices"
	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
	"github.com/noon-at-cgn/geforce-sriov/internal/vm"
)

func TestRound2_AppArmorVirtqemudAndInactiveKernelGating(t *testing.T) {
	t.Run("modular_virtqemud_updated_and_reloaded_when_active", func(t *testing.T) {
		h := sys.NewFakeHost()
		_ = h.MkdirAll("/etc/libvirt", 0o755)
		h.AddFile("/sys/kernel/security/apparmor/profiles", "virtqemud (enforce)\n")
		h.AddFile(vm.AppArmorVirtqemudProfilePath, "# virtqemud profile\n")
		h.AddFile(vm.AppArmorVirtqemudLocalPath, "# existing rule\n/srv/vms/** r,\n")
		h.LookPaths["apparmor_parser"] = "/sbin/apparmor_parser"

		var reloaded []string
		h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			if name == "apparmor_parser" && len(args) == 2 && args[0] == "-r" {
				reloaded = append(reloaded, args[1])
			}
			return sys.ExecResult{}, nil
		}

		var out bytes.Buffer
		installAppArmorLibvirtLocal(h, "/usr/local/bin", &out)

		got, err := h.ReadFile(vm.AppArmorVirtqemudLocalPath)
		if err != nil {
			t.Fatalf("read %s: %v", vm.AppArmorVirtqemudLocalPath, err)
		}
		txt := string(got)
		if !strings.Contains(txt, "/srv/vms/** r,") || !strings.Contains(txt, vm.AppArmorBeginMarker) || !strings.Contains(txt, "/usr/local/bin/geforce-sriov PUx,") {
			t.Fatalf("unexpected %s content:\n%s", vm.AppArmorVirtqemudLocalPath, txt)
		}
		if len(reloaded) != 1 || reloaded[0] != vm.AppArmorVirtqemudProfilePath {
			t.Fatalf("expected apparmor_parser -r %s, got %v", vm.AppArmorVirtqemudProfilePath, reloaded)
		}
	})

	t.Run("disabled_kernel_apparmor_writes_dropin_without_invoking_parser", func(t *testing.T) {
		h := sys.NewFakeHost()
		_ = h.MkdirAll("/etc/libvirt", 0o755)
		h.AddFile("/sys/module/apparmor/parameters/enabled", "N\n")
		h.AddFile(vm.AppArmorLibvirtProfilePath, "# libvirtd profile\n")
		h.AddFile(vm.AppArmorVirtqemudProfilePath, "# virtqemud profile\n")
		h.LookPaths["apparmor_parser"] = "/sbin/apparmor_parser"

		parserCalled := false
		h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			if name == "apparmor_parser" {
				parserCalled = true
				return sys.ExecResult{ExitCode: 1, Stderr: "interface file missing"}, nil
			}
			return sys.ExecResult{}, nil
		}

		var out bytes.Buffer
		installAppArmorLibvirtLocal(h, "/usr/local/bin", &out)

		if parserCalled {
			t.Fatalf("apparmor_parser must NOT be called when kernel AppArmor is inactive")
		}
		for _, localPath := range []string{vm.AppArmorLibvirtLocalPath, vm.AppArmorVirtqemudLocalPath} {
			got, err := h.ReadFile(localPath)
			if err != nil || !strings.Contains(string(got), vm.AppArmorBeginMarker) {
				t.Fatalf("expected local drop-in written to %s even when AppArmor disabled: err=%v", localPath, err)
			}
		}
		if strings.Contains(out.String(), "Warning:") {
			t.Fatalf("did not expect spurious warning when AppArmor is inactive, got:\n%s", out.String())
		}
	})
}

func TestRound2_ArchRollingHeadersByKernelFlavor(t *testing.T) {
	cases := []struct {
		name      string
		osRelease string
		kernelRel string
		pkgbase   string
		wantPkg   string
	}{
		{"arch_zen", "ID=arch\n", "6.14.3-zen1-1-zen", "", "linux-zen-headers"},
		{"endeavouros_lts", "ID=endeavouros\nID_LIKE=arch\n", "6.12.22-1-lts", "", "linux-lts-headers"},
		{"manjaro_hardened", "ID=manjaro\nID_LIKE=arch\n", "6.14.2-hardened1-1-hardened", "", "linux-hardened-headers"},
		{"arch_cachyos", "ID=arch\n", "6.14.4-2-cachyos", "", "linux-cachyos-headers"},
		{"arch_cachyos_lts", "ID=cachyos\n", "6.12.22-2-cachyos-lts", "", "linux-cachyos-lts-headers"},
		{"arch_default", "ID=arch\n", "6.14.3-arch1-1", "", "linux-headers"},
		{"arch_pkgbase_override", "ID=arch\n", "6.14.3-custom", "linux-rt-lts", "linux-rt-lts-headers"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := sys.NewFakeHost()
			h.AddFile("/etc/os-release", tc.osRelease)
			if tc.pkgbase != "" {
				h.AddFile("/lib/modules/"+tc.kernelRel+"/pkgbase", tc.pkgbase+"\n")
			}
			h.LookPaths["pacman"] = "/usr/bin/pacman"
			var queried string
			h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
				if name == "pacman" && len(args) == 2 && args[0] == "-Q" {
					queried = args[1]
					return sys.ExecResult{ExitCode: 1}, nil
				}
				return sys.ExecResult{}, nil
			}

			tip := checkRollingHeadersMeta(context.Background(), h, vm.HypervisorLibvirt, tc.kernelRel)
			if queried != tc.wantPkg {
				t.Fatalf("pacman -Q queried %q, want %q", queried, tc.wantPkg)
			}
			if !strings.Contains(tip, "pacman -S "+tc.wantPkg) {
				t.Fatalf("expected tip containing %q, got %q", "pacman -S "+tc.wantPkg, tip)
			}
		})
	}
}

func TestRound2_WizardNonP2PIOMMUACSReBARSummaryHints(t *testing.T) {
	bdf, _ := devices.ParseBDF("0000:01:00.0")
	vf, _ := devices.ParseBDF("0000:01:00.4")
	card := activate.CardInfo{
		BDF:       bdf,
		Present:   true,
		BAR1Known: true,
		BAR1Size:  256 << 20,
		Device:    devices.Device{Name: "RTX 4090", Generation: devices.GenAda, Listed: true},
	}

	// Subcase 1: empty /sys/kernel/iommu_groups -> IOMMU disabled warning + single-GPU 256 MiB ReBAR note
	h1 := sys.NewFakeHost()
	_ = h1.MkdirAll("/sys/kernel/iommu_groups", 0o755)
	iommuDisabled, shared := probeIOMMUAndVFACS(h1, []activate.CardInfo{card})
	if !iommuDisabled || len(shared) != 0 {
		t.Fatalf("expected IOMMUDisabled=true for empty iommu_groups, got disabled=%v shared=%v", iommuDisabled, shared)
	}

	snap := HostSnapshot{
		Cards:          []activate.CardInfo{card},
		CardsByBDF:     map[devices.BDF]activate.CardInfo{bdf: card},
		HypervisorName: "libvirt / QEMU",
		IOMMUDisabled:  iommuDisabled,
	}
	cfg := config.Default()
	cfg.BDFs = []devices.BDF{bdf}
	plan := &SetupPlan{Config: cfg}
	var out bytes.Buffer
	printPlan(&out, snap, plan)
	txt := out.String()
	if !strings.Contains(txt, "Warning: IOMMU is not active") {
		t.Fatalf("expected IOMMU disabled warning in wizard summary, got:\n%s", txt)
	}
	if !strings.Contains(txt, "has BAR1 256 MiB (Resizable BAR / Above 4G Decoding appears disabled in BIOS)") {
		t.Fatalf("expected single-GPU 256 MiB ReBAR note in wizard summary, got:\n%s", txt)
	}

	// Subcase 2: active IOMMU + VF sharing group with peer -> ACS warning
	h2 := sys.NewFakeHost()
	_ = h2.MkdirAll("/sys/kernel/iommu_groups/12", 0o755)
	h2.AddSymlink("/sys/bus/pci/devices/"+bdf.String()+"/virtfn0", "../"+vf.String())
	_ = h2.MkdirAll("/sys/bus/pci/devices/"+vf.String()+"/iommu_group/devices", 0o755)
	h2.AddFile("/sys/bus/pci/devices/"+vf.String()+"/iommu_group/devices/"+vf.String(), "")
	h2.AddFile("/sys/bus/pci/devices/"+vf.String()+"/iommu_group/devices/0000:01:00.1", "")

	iommuDisabled2, shared2 := probeIOMMUAndVFACS(h2, []activate.CardInfo{card})
	if iommuDisabled2 || len(shared2[bdf]) != 1 {
		t.Fatalf("expected shared VF IOMMU group detected, got disabled=%v shared=%v", iommuDisabled2, shared2)
	}
	snap2 := snap
	snap2.IOMMUDisabled = false
	snap2.SharedVFIOMMU = shared2
	var out2 bytes.Buffer
	printPlan(&out2, snap2, plan)
	if !strings.Contains(out2.String(), "shares its IOMMU group with 0000:01:00.1") {
		t.Fatalf("expected ACS shared IOMMU group warning in wizard summary, got:\n%s", out2.String())
	}
}
