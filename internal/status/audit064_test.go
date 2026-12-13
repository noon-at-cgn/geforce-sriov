// SPDX-License-Identifier: MIT

package status

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/noon-at-cgn/geforce-sriov/internal/config"
	"github.com/noon-at-cgn/geforce-sriov/internal/devices"
	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
	"github.com/noon-at-cgn/geforce-sriov/internal/vm"
)

func TestAudit064_P1_5_UninstallRemovesAllOlderDKMSVersions(t *testing.T) {
	h := sys.NewFakeHost()
	h.LookPaths["dkms"] = "/usr/sbin/dkms"
	for _, dir := range []string{
		"/var/lib/dkms/geforce-sriov/0.6.0",
		"/var/lib/dkms/geforce-sriov/0.6.3",
		"/var/lib/dkms/geforce-sriov/0.6.4",
		"/usr/src/geforce-sriov-0.6.0",
		"/usr/src/geforce-sriov-0.6.3",
		"/usr/src/geforce-sriov-0.6.4",
		"/var/lib/dkms/geforce-sriov-plm/0.6.2",
		"/var/lib/dkms/geforce-sriov-plm/0.6.4",
		"/usr/src/geforce-sriov-plm-0.6.2",
		"/usr/src/geforce-sriov-plm-0.6.4",
	} {
		_ = h.MkdirAll(dir, 0o755)
	}

	var dkmsRemoved []string
	h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
		if name == "dkms" && len(args) >= 3 && args[0] == "remove" {
			dkmsRemoved = append(dkmsRemoved, args[1])
		}
		return sys.ExecResult{}, nil
	}

	var out, errBuf bytes.Buffer
	rc := RunUninstall(context.Background(), h, UninstallOptions{}, &out, &errBuf)
	if rc != ExitOK {
		t.Fatalf("uninstall rc=%d err=%s", rc, errBuf.String())
	}
	joined := strings.Join(dkmsRemoved, ",")
	for _, want := range []string{
		"geforce-sriov/0.6.0",
		"geforce-sriov/0.6.3",
		"geforce-sriov/0.6.4",
		"geforce-sriov-plm/0.6.2",
		"geforce-sriov-plm/0.6.4",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("uninstall missed dkms remove %s; removed=%v", want, dkmsRemoved)
		}
	}
	for _, tree := range []string{
		"/usr/src/geforce-sriov-0.6.0",
		"/usr/src/geforce-sriov-0.6.3",
		"/usr/src/geforce-sriov-0.6.4",
		"/usr/src/geforce-sriov-plm-0.6.2",
		"/usr/src/geforce-sriov-plm-0.6.4",
	} {
		if _, err := h.Stat(tree); err == nil {
			t.Fatalf("expected %s removed on uninstall", tree)
		}
	}
}

func TestAudit064_P2_1_StatusMIGBadgeOnClosedR580VsR620(t *testing.T) {
	cfg := config.Default()
	cfg.BlackwellMIG = true

	got580 := formatStateFeatureBadges(cfg, 1, nil, true, 580, nil)
	if !strings.Contains(got580, "MIG=n/a (R620+)") || strings.Contains(got580, "MIG=on") {
		t.Fatalf("R580 status badges = %q, want MIG=n/a (R620+) without MIG=on", got580)
	}
	got620 := formatStateFeatureBadges(cfg, 1, nil, true, 620, nil)
	if !strings.Contains(got620, "MIG=on") {
		t.Fatalf("R620 status badges = %q, want MIG=on", got620)
	}
}

type fakeTimeoutGuestAgent struct {
	calls int
	err   error
}

func (a *fakeTimeoutGuestAgent) Kind() vm.HypervisorKind { return vm.HypervisorProxmox }

func (a *fakeTimeoutGuestAgent) Exec(ctx context.Context, vmRef string, timeout time.Duration, path string, args ...string) (vm.GuestExecResult, error) {
	a.calls++
	return vm.GuestExecResult{}, a.err
}

func TestAudit064_P2_5_ReportDeadQGANoFallback_VMNameScrub_UVMPeerCopy(t *testing.T) {
	// 1. Dead QGA (timeout / guest agent not running) must NOT run opposite-OS fallback.
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"deadline", context.DeadlineExceeded},
		{"not-running", errors.New("qm guest exec 104 failed: QEMU guest agent is not running")},
		{"timed-out", errors.New("qm guest exec 104 failed: guest agent command timed out")},
	} {
		t.Run("no_fallback_"+tc.name, func(t *testing.T) {
			ag := &fakeTimeoutGuestAgent{err: tc.err}
			_, ok := probeSingleGuest(context.Background(), ag, vm.VMInfo{ID: "104", IsWindows: true}, nil)
			if ok {
				t.Fatal("expected probeSingleGuest to fail")
			}
			if ag.calls != 1 {
				t.Fatalf("probeSingleGuest made %d Exec calls on %s, want 1 (no opposite-OS fallback)", ag.calls, tc.name)
			}
		})
	}

	// 2. RunReport collects nvidia_uvm uvm_peer_copy AND scrubs VM names from dmesg/journalctl.
	h := newHealthyTwoGPUHost()
	h.AddFile("/sys/module/nvidia_uvm/parameters/uvm_peer_copy", "phys\n")
	h.LookPaths["qm"] = "/usr/sbin/qm"
	h.AddFile("/etc/pve/qemu-server/205.conf", "name: private-gaming-rig\nmachine: q35\nbios: ovmf\nhostpci0: 0000:04:00.2,pcie=1,mdev=nvidia-1519\n")
	prevHandler := h.ExecHandler
	h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
		switch name {
		case "qm":
			switch args[0] {
			case "list":
				return sys.ExecResult{Stdout: "VMID NAME STATUS MEM BOOTDISK PID\n205 private-gaming-rig stopped 8192 64.00 0\n"}, nil
			case "status":
				return sys.ExecResult{Stdout: "status: stopped\n"}, nil
			case "config":
				return sys.ExecResult{Stdout: "name: private-gaming-rig\nmachine: q35\nbios: ovmf\nhostpci0: 0000:04:00.2,pcie=1,mdev=nvidia-1519\n"}, nil
			}
		case "dmesg":
			return sys.ExecResult{Stdout: "[10.0] nvidia-vgpu-vfio: domain private-gaming-rig attached\n"}, nil
		}
		if prevHandler != nil {
			return prevHandler(name, args)
		}
		return sys.ExecResult{}, nil
	}

	var out, errBuf bytes.Buffer
	rc := RunReport(context.Background(), h, ReportOptions{NoGuestProbe: true, Version: devices.Version}, &out, &errBuf)
	if rc != ExitOK {
		t.Fatalf("RunReport rc=%d err=%s", rc, errBuf.String())
	}
	txt := out.String()
	if !strings.Contains(txt, "uvm_peer_copy=phys") {
		t.Fatalf("expected nvidia_uvm uvm_peer_copy=phys in report:\n%s", txt)
	}
	if strings.Contains(txt, "private-gaming-rig") {
		t.Fatalf("expected VM name private-gaming-rig scrubbed from report logs:\n%s", txt)
	}
}

func TestAudit064_Audit6_ReportZeroBDFMappingAndMdevNoHostBridgeProbe(t *testing.T) {
	h := sys.NewFakeHost()
	// Seed host PCI bridge at 0000:00:00.0 so any unguarded probe would leak skl_uncore/power=auto.
	h.AddSymlink("/sys/bus/pci/devices/0000:00:00.0/driver", "../../../../bus/pci/drivers/skl_uncore")
	h.AddFile("/sys/bus/pci/devices/0000:00:00.0/power/control", "auto\n")
	h.AddFile("/sys/bus/pci/devices/0000:00:00.0/nvidia/current_vgpu_type", "9999\n")
	h.AddFile("/sys/bus/pci/devices/0000:00:00.0/nvidia/vgpu_params", "bogus=1\n")

	vf0, _ := devices.ParseBDF("0000:01:00.4")
	vf1, _ := devices.ParseBDF("0000:01:00.5")
	snap := reportVMSnapshot{
		backendKind: vm.HypervisorProxmox,
		attached: []reportVMTarget{
			{
				anonLabel: "vm#1",
				info: vm.VMInfo{
					ID:     "101",
					OSType: "l26",
					HostPCIs: []vm.Attachment{
						{
							Slot:        "hostpci0",
							ViaMapping:  true,
							MappingName: "custom-vgpu-pool",
							MappingBDFs: []devices.BDF{vf0, vf1},
							MdevType:    1519,
							PCIe:        true,
						},
					},
				},
			},
			{
				anonLabel: "vm#2",
				info: vm.VMInfo{
					ID:     "mdev-vm",
					OSType: "win11",
					HostPCIs: []vm.Attachment{
						{
							Slot:          "hostdev0",
							ViaMdev:       true,
							PersistedType: 1521,
						},
					},
				},
			},
		},
	}

	var out bytes.Buffer
	writeVMSummary(h, snap, &out)
	txt := out.String()
	for _, forbidden := range []string{"0000:00:00.0", "skl_uncore", "power=auto", "9999", "bogus=1", "custom-vgpu-pool"} {
		if strings.Contains(txt, forbidden) {
			t.Fatalf("writeVMSummary leaked %q:\n%s", forbidden, txt)
		}
	}
	if !strings.Contains(txt, "hostpci0=mapping(vgpu_type=1519,pcie=true,via_mapping=true,pool_vfs=2)") {
		t.Fatalf("expected clean mapping label in report summary:\n%s", txt)
	}
	if !strings.Contains(txt, "hostdev0=mdev(vgpu_type=1521,pcie=false,via_mdev=true)") {
		t.Fatalf("expected clean mdev label in report summary:\n%s", txt)
	}
}

func TestAudit064_Audit7_P1_ReportExcludesNonVGPUPassthroughVMsFromSummaryAndQGAProbe(t *testing.T) {
	h := newHealthyTwoGPUHost()
	h.LookPaths["qm"] = "/usr/sbin/qm"

	// Seed an Intel NIC (0x8086) and SAS HBA (0x1000) in sysfs (non-NVIDIA PCI devices).
	h.AddFile("/sys/bus/pci/devices/0000:08:00.0/vendor", "0x8086\n")
	h.AddFile("/sys/bus/pci/devices/0000:08:00.0/device", "0x1521\n")
	h.AddFile("/sys/bus/pci/devices/0000:09:00.0/vendor", "0x1000\n")
	h.AddFile("/sys/bus/pci/devices/0000:09:00.0/device", "0x0097\n")

	// VM 101: OPNsense router with ONLY an Intel NIC passthrough (must be excluded and NEVER QGA-probed).
	h.AddFile("/etc/pve/qemu-server/101.conf", strings.Join([]string{
		"name: opnsense-fw",
		"machine: q35",
		"bios: ovmf",
		"ostype: l26",
		"hostpci0: 0000:08:00.0,pcie=1",
	}, "\n")+"\n")
	// VM 102: TrueNAS with ONLY a SAS HBA passthrough (must be excluded and NEVER QGA-probed).
	h.AddFile("/etc/pve/qemu-server/102.conf", strings.Join([]string{
		"name: truenas-storage",
		"machine: q35",
		"bios: ovmf",
		"ostype: l26",
		"hostpci0: 0000:09:00.0,pcie=1",
	}, "\n")+"\n")
	// VM 103: Real vGPU VM that ALSO has an unrelated HBA on hostpci1 (must include ONLY hostpci0 and probe VM 103).
	h.AddFile("/etc/pve/qemu-server/103.conf", strings.Join([]string{
		"name: gpu-workstation",
		"machine: q35",
		"bios: ovmf",
		"ostype: l26",
		"hostpci0: 0000:04:00.2,pcie=1,mdev=nvidia-1519",
		"hostpci1: 0000:09:00.0,pcie=1",
	}, "\n")+"\n")

	probedVMs := make(map[string]int)
	h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
		if name == "qm" && len(args) >= 1 {
			switch args[0] {
			case "list":
				return sys.ExecResult{Stdout: strings.Join([]string{
					"VMID NAME STATUS MEM BOOTDISK PID",
					"101 opnsense-fw running 4096 32.00 1101",
					"102 truenas-storage running 16384 64.00 1102",
					"103 gpu-workstation running 8192 64.00 1103",
				}, "\n") + "\n"}, nil
			case "guest":
				if len(args) >= 3 && args[1] == "exec" {
					probedVMs[args[2]]++
					return sys.ExecResult{Stdout: `{"exited":1,"exitcode":0,"out-data":"guest_os=linux\nnvidia_version=580.159.03\n"}`}, nil
				}
			}
		}
		return sys.ExecResult{ExitCode: 1}, nil
	}

	var out, errBuf bytes.Buffer
	rc := RunReport(context.Background(), h, ReportOptions{ProbeGuests: true, Version: devices.Version}, &out, &errBuf)
	if rc != ExitOK {
		t.Fatalf("RunReport rc=%d err=%s", rc, errBuf.String())
	}
	txt := out.String()

	if probedVMs["101"] != 0 || probedVMs["102"] != 0 {
		t.Fatalf("non-vGPU VMs were probed via QGA! probedVMs=%v", probedVMs)
	}
	if probedVMs["103"] != 1 {
		t.Fatalf("expected real vGPU VM 103 probed once, got probedVMs=%v", probedVMs)
	}

	vmsIdx := strings.Index(txt, "=== vms ===")
	guestIdx := strings.Index(txt, "=== guest health ===")
	if vmsIdx < 0 || guestIdx < 0 || guestIdx <= vmsIdx {
		t.Fatalf("missing === vms === or === guest health === sections:\n%s", txt)
	}
	vmsSection := txt[vmsIdx:guestIdx]
	if !strings.Contains(vmsSection, "vm#1:") || !strings.Contains(vmsSection, "hostpci0=0000:04:00.2") {
		t.Fatalf("expected real vGPU VM as vm#1 in === vms ===:\n%s", vmsSection)
	}
	for _, forbidden := range []string{"vm#2:", "vm#3:", "0000:08:00.0", "0000:09:00.0", "hostpci1="} {
		if strings.Contains(vmsSection, forbidden) {
			t.Fatalf("=== vms === leaked non-vGPU VM or attachment %q:\n%s", forbidden, vmsSection)
		}
	}
}

func TestAudit064_Audit7_P2_EvaluateCheckUsesSupportedTypesWhenVRAMFull(t *testing.T) {
	t.Run("full-vram-creatable-empty-passes-ready", func(t *testing.T) {
		h := newHealthyTwoGPUHost()
		// Multi-VF PF with explicit configured type 1521 whose VRAM is full:
		// creatable_vgpu_types is empty (or only lists smaller type 1519),
		// while supported_vgpu_types lists 1521 and current_vgpu_type is 1521.
		h.AddFile(config.DefaultConfigPath, "bdfs=0000:04:00.0\nvfs=2\ntype.0000:04:00.0=1521\n")
		supported := "ID      Name\n1519    NVIDIA RTX PRO 6000-2Q\n1521    NVIDIA RTX PRO 6000-4Q\n"
		for _, vf := range []string{"0000:04:00.2", "0000:04:00.3"} {
			dev := "/sys/bus/pci/devices/" + vf
			h.AddFile(dev+"/nvidia/supported_vgpu_types", supported)
			h.AddFile(dev+"/nvidia/creatable_vgpu_types", "ID      Name\n")
			h.AddFile(dev+"/nvidia/current_vgpu_type", "1521\n")
		}

		res := EvaluateCheck(context.Background(), h, CheckOptions{})
		if !res.Ready || res.ExitCode != ExitOK {
			t.Fatalf("expected READY on full-VRAM PF with supported+active type 1521, got Ready=%v ExitCode=%d items=%+v",
				res.Ready, res.ExitCode, res.Items)
		}
	})

	t.Run("narrowed-creatable-idle-vf-warns-instead-of-not-offered-fail", func(t *testing.T) {
		h := newHealthyTwoGPUHost()
		h.AddFile(config.DefaultConfigPath, "bdfs=0000:04:00.0\nvfs=2\ntype.0000:04:00.0=1522\n")
		supported := "ID      Name\n1519    NVIDIA RTX PRO 6000-2Q\n1522    NVIDIA RTX PRO 6000-8Q\n"
		narrowedCreatable := "ID      Name\n1519    NVIDIA RTX PRO 6000-2Q\n"
		for i, vf := range []string{"0000:04:00.2", "0000:04:00.3"} {
			dev := "/sys/bus/pci/devices/" + vf
			h.AddFile(dev+"/nvidia/supported_vgpu_types", supported)
			h.AddFile(dev+"/nvidia/creatable_vgpu_types", narrowedCreatable)
			if i == 0 {
				h.AddFile(dev+"/nvidia/current_vgpu_type", "0\n")
			} else {
				h.AddFile(dev+"/nvidia/current_vgpu_type", "1522\n")
			}
		}

		res := EvaluateCheck(context.Background(), h, CheckOptions{})
		if !res.Ready || res.ExitCode != ExitOK {
			t.Fatalf("expected READY (with non-fatal WARN on idle VF), got Ready=%v ExitCode=%d items=%+v",
				res.Ready, res.ExitCode, res.Items)
		}
		foundWarn := false
		for _, it := range res.Items {
			if strings.Contains(it.Detail, "is not offered") {
				t.Fatalf("must not fail with 'is not offered' when type 1522 is in supported_vgpu_types: %+v", it)
			}
			if it.Subject == "0000:04:00.2" && it.Warn {
				foundWarn = true
			}
		}
		if !foundWarn {
			t.Fatalf("expected non-fatal WARN on idle VF 0000:04:00.2, items=%+v", res.Items)
		}
	})

	t.Run("truly-unsupported-type-still-fails", func(t *testing.T) {
		h := newHealthyTwoGPUHost()
		h.AddFile(config.DefaultConfigPath, "bdfs=0000:04:00.0\nvfs=2\ntype.0000:04:00.0=9999\n")
		supported := "ID      Name\n1519    NVIDIA RTX PRO 6000-2Q\n1521    NVIDIA RTX PRO 6000-4Q\n"
		for _, vf := range []string{"0000:04:00.2", "0000:04:00.3"} {
			dev := "/sys/bus/pci/devices/" + vf
			h.AddFile(dev+"/nvidia/supported_vgpu_types", supported)
			h.AddFile(dev+"/nvidia/creatable_vgpu_types", "")
			h.AddFile(dev+"/nvidia/current_vgpu_type", "1521\n")
		}

		res := EvaluateCheck(context.Background(), h, CheckOptions{})
		if res.Ready || res.ExitCode != ExitFail {
			t.Fatalf("expected NOT READY on unsupported type 9999, got Ready=%v ExitCode=%d", res.Ready, res.ExitCode)
		}
		found := false
		for _, it := range res.Items {
			if !it.OK && !it.Warn && strings.Contains(it.Detail, "configured vGPU type 9999 is not offered on 0000:04:00.0") {
				found = true
			}
		}
		if !found {
			t.Fatalf("expected 'not offered' failure item, got %+v", res.Items)
		}
	})
}

func TestAudit064_Audit8_P2_ReportExcludesNonNvidiaMdevAndWholePFMapping(t *testing.T) {
	t.Run("D1-libvirt-intel-gvtg-mdev-excluded-and-not-probed", func(t *testing.T) {
		h := newHealthyTwoGPUHost()
		h.LookPaths["virsh"] = "/usr/bin/virsh"

		// Seed Intel iGPU 0000:00:02.0 (vendor 0x8086) with an Intel GVT-g mdev.
		const intelUUID = "11111111-2222-3333-4444-555555555555"
		const nvUUID = "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
		h.AddFile("/sys/bus/pci/devices/0000:00:02.0/vendor", "0x8086\n")
		h.AddFile("/sys/bus/pci/devices/0000:00:02.0/device", "0x9a49\n")
		h.AddSymlink("/sys/bus/mdev/devices/"+intelUUID, "../../../devices/pci0000:00/0000:00:02.0/"+intelUUID)
		h.AddSymlink("/sys/bus/mdev/devices/"+intelUUID+"/mdev_type", "../mdev_supported_types/i915-GVTg_V5_4")

		// Seed NVIDIA vGPU mdev on owned VF 0000:04:00.2.
		h.AddSymlink("/sys/bus/mdev/devices/"+nvUUID, "../../../devices/pci0000:00/0000:04:00.2/"+nvUUID)
		h.AddSymlink("/sys/bus/mdev/devices/"+nvUUID+"/mdev_type", "../mdev_supported_types/nvidia-1519")

		probed := make(map[string]int)
		h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			if name == "virsh" {
				// Strip leading "-c qemu:///system" added by virshArgs.
				sub := args
				if len(sub) >= 2 && sub[0] == "-c" {
					sub = sub[2:]
				}
				if len(sub) >= 1 {
					switch sub[0] {
					case "list":
						return sys.ExecResult{Stdout: "intel-gvtg-vm\nnv-mdev-vm\n"}, nil
					case "domstate":
						return sys.ExecResult{Stdout: "running\n"}, nil
					case "dumpxml":
						dom := sub[len(sub)-1]
						if dom == "intel-gvtg-vm" {
							return sys.ExecResult{Stdout: `<domain type='kvm'><name>intel-gvtg-vm</name><devices><hostdev mode='subsystem' type='mdev' model='vfio-pci'><source><address uuid='` + intelUUID + `'/></source></hostdev><channel type='unix'><target type='virtio' name='org.qemu.guest_agent.0'/></channel></devices></domain>`}, nil
						}
						if dom == "nv-mdev-vm" {
							return sys.ExecResult{Stdout: `<domain type='kvm'><name>nv-mdev-vm</name><devices><hostdev mode='subsystem' type='mdev' model='vfio-pci'><source><address uuid='` + nvUUID + `'/></source></hostdev><channel type='unix'><target type='virtio' name='org.qemu.guest_agent.0'/></channel></devices></domain>`}, nil
						}
					case "qemu-agent-command":
						if len(sub) >= 2 {
							probed[sub[1]]++
						}
						if len(sub) >= 3 && strings.Contains(sub[2], "guest-exec-status") {
							return sys.ExecResult{Stdout: `{"return":{"exited":true,"exitcode":0,"out-data":"Z3Vlc3Rfb3M9bGludXgK"}}`}, nil
						}
						return sys.ExecResult{Stdout: `{"return":{"pid":42}}`}, nil
					}
				}
			}
			return sys.ExecResult{ExitCode: 1}, nil
		}

		var out, errBuf bytes.Buffer
		rc := RunReport(context.Background(), h, ReportOptions{ProbeGuests: true, Version: devices.Version}, &out, &errBuf)
		if rc != ExitOK {
			t.Fatalf("RunReport rc=%d err=%s", rc, errBuf.String())
		}
		if probed["intel-gvtg-vm"] != 0 {
			t.Fatalf("Intel GVT-g mdev VM was QGA-probed! probed=%v", probed)
		}
		if probed["nv-mdev-vm"] == 0 {
			t.Fatalf("expected NVIDIA mdev VM to be QGA-probed, probed=%v", probed)
		}
		txt := out.String()
		vmsIdx := strings.Index(txt, "=== vms ===")
		guestIdx := strings.Index(txt, "=== guest health ===")
		if vmsIdx < 0 || guestIdx < 0 || guestIdx <= vmsIdx {
			t.Fatalf("missing === vms === / === guest health ===:\n%s", txt)
		}
		vmsSection := txt[vmsIdx:guestIdx]
		if !strings.Contains(vmsSection, "vm#1:") || !strings.Contains(vmsSection, "vgpu_type=1519") {
			t.Fatalf("expected NVIDIA mdev VM as vm#1 in === vms ===:\n%s", vmsSection)
		}
		if strings.Contains(vmsSection, "vm#2:") || strings.Contains(vmsSection, "0000:00:02.0") {
			t.Fatalf("Intel GVT-g mdev VM leaked into === vms ===:\n%s", vmsSection)
		}
	})

	t.Run("D2-proxmox-whole-pf-mapping-without-mdev-excluded-and-not-probed", func(t *testing.T) {
		h := newHealthyTwoGPUHost()
		h.HostName = "pve"
		h.LookPaths["qm"] = "/usr/sbin/qm"

		// Seed a second SR-IOV-capable NVIDIA PF 0000:05:00.0 passed through whole-PF via mapping.
		h.AddFile("/sys/bus/pci/devices/0000:05:00.0/vendor", "0x10de\n")
		h.AddFile("/sys/bus/pci/devices/0000:05:00.0/device", "0x2783\n")
		h.AddFile("/sys/bus/pci/devices/0000:05:00.0/sriov_totalvfs", "16\n")
		h.AddFile("/sys/bus/pci/devices/0000:05:00.0/sriov_numvfs", "0\n")

		// Proxmox PCI resource mappings:
		//   gpu-full-other: whole NVIDIA PF 0000:05:00.0 (no mdev= on VM)
		//   gpu-full-owned: whole owned NVIDIA PF 0000:04:00.0 (no mdev= on VM)
		//   vgpu-vf-pool:   NVIDIA SR-IOV VF 0000:04:00.2
		h.AddFile("/etc/pve/mapping/pci.cfg", strings.Join([]string{
			"pci: gpu-full-other",
			"\tmap node=pve,path=0000:05:00.0,id=10de:2783",
			"",
			"pci: gpu-full-owned",
			"\tmap node=pve,path=0000:04:00.0,id=10de:2d04",
			"",
			"pci: vgpu-vf-pool",
			"\tmap node=pve,path=0000:04:00.2,id=10de:2d04",
		}, "\n")+"\n")

		// VM 201: whole-GPU PF mapping without mdev= (must be excluded & NOT probed).
		h.AddFile("/etc/pve/qemu-server/201.conf", "name: full-gpu-passthrough\nmachine: q35\nbios: ovmf\nostype: l26\nhostpci0: mapping=gpu-full-other,pcie=1\n")
		// VM 202: owned PF mapping without mdev= (must be excluded & NOT probed).
		h.AddFile("/etc/pve/qemu-server/202.conf", "name: owned-pf-passthrough\nmachine: q35\nbios: ovmf\nostype: l26\nhostpci0: mapping=gpu-full-owned,pcie=1\n")
		// VM 203: VF pool mapping (must be included & probed).
		h.AddFile("/etc/pve/qemu-server/203.conf", "name: vgpu-vf-mapped\nmachine: q35\nbios: ovmf\nostype: l26\nhostpci0: mapping=vgpu-vf-pool,pcie=1\n")
		// VM 204: legacy PF mapping WITH mdev=nvidia-1519 (must be included & probed).
		h.AddFile("/etc/pve/qemu-server/204.conf", "name: vgpu-pf-mdev\nmachine: q35\nbios: ovmf\nostype: l26\nhostpci0: mapping=gpu-full-owned,pcie=1,mdev=nvidia-1519\n")

		probed := make(map[string]int)
		h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			if name == "qm" && len(args) >= 1 {
				switch args[0] {
				case "list":
					return sys.ExecResult{Stdout: strings.Join([]string{
						"VMID NAME STATUS MEM BOOTDISK PID",
						"201 full-gpu-passthrough running 8192 64.00 1201",
						"202 owned-pf-passthrough running 8192 64.00 1202",
						"203 vgpu-vf-mapped running 8192 64.00 1203",
						"204 vgpu-pf-mdev running 8192 64.00 1204",
					}, "\n") + "\n"}, nil
				case "guest":
					if len(args) >= 3 && args[1] == "exec" {
						probed[args[2]]++
						return sys.ExecResult{Stdout: `{"exited":1,"exitcode":0,"out-data":"guest_os=linux\nnvidia_version=580.159.03\n"}`}, nil
					}
				}
			}
			return sys.ExecResult{ExitCode: 1}, nil
		}

		var out, errBuf bytes.Buffer
		rc := RunReport(context.Background(), h, ReportOptions{ProbeGuests: true, Version: devices.Version}, &out, &errBuf)
		if rc != ExitOK {
			t.Fatalf("RunReport rc=%d err=%s", rc, errBuf.String())
		}
		if probed["201"] != 0 || probed["202"] != 0 {
			t.Fatalf("whole-PF mapping VMs without mdev= were QGA-probed! probed=%v", probed)
		}
		if probed["203"] != 1 || probed["204"] != 1 {
			t.Fatalf("expected VF-pool VM 203 and PF+mdev VM 204 probed once each, got probed=%v", probed)
		}
		txt := out.String()
		vmsIdx := strings.Index(txt, "=== vms ===")
		guestIdx := strings.Index(txt, "=== guest health ===")
		if vmsIdx < 0 || guestIdx < 0 || guestIdx <= vmsIdx {
			t.Fatalf("missing === vms === / === guest health ===:\n%s", txt)
		}
		vmsSection := txt[vmsIdx:guestIdx]
		if !strings.Contains(vmsSection, "vm#1:") || !strings.Contains(vmsSection, "vm#2:") {
			t.Fatalf("expected vm#1 and vm#2 in === vms ===:\n%s", vmsSection)
		}
		if strings.Contains(vmsSection, "vm#3:") || strings.Contains(vmsSection, "0000:05:00.0") {
			t.Fatalf("whole-PF mapping VM leaked into === vms ===:\n%s", vmsSection)
		}
	})
}

func TestAudit064_Audit10_P1_PLMPinnedOmitsClearLockHintsInStatusAndCheck(t *testing.T) {
	ctx := context.Background()

	t.Run("plm_pinned_prepare_attempt_omits_clear_lock_in_status_and_check", func(t *testing.T) {
		h := newHealthyTwoGPUHost()
		curBoot, _ := h.BootID()
		h.AddFileBytes(config.PrepareAttemptPath, config.FormatPrepareAttempt(config.PrepareAttempt{
			BootID: curBoot,
			Reason: "plm-pinned:0000:03:00.0: geforce_sriov_plm pinned (unquiesced firmware/DMA); cold power cycle required",
		}), 0o644)
		h.AddFile("/sys/module/geforce_sriov_plm/refcnt", "1\n")

		var statusOut, statusErr bytes.Buffer
		_ = RunStatus(ctx, h, StatusOptions{}, &statusOut, &statusErr)
		st := statusOut.String()
		if strings.Contains(st, "--clear-lock") || strings.Contains(st, "--force") {
			t.Fatalf("status must NOT suggest --clear-lock/--force on plm-pinned lock:\n%s", st)
		}
		if !strings.Contains(strings.ToLower(st), "cold power cycle") {
			t.Fatalf("status must instruct cold power cycle on plm-pinned lock:\n%s", st)
		}

		var checkOut, checkErr bytes.Buffer
		rc := RunCheck(ctx, h, CheckOptions{}, &checkOut, &checkErr)
		if rc == ExitOK {
			t.Fatalf("check must fail when plm-pinned lock is active")
		}
		ct := checkOut.String()
		if strings.Contains(ct, "--clear-lock") || strings.Contains(ct, "--force") {
			t.Fatalf("check must NOT suggest --clear-lock/--force on plm-pinned lock:\n%s", ct)
		}
		if !strings.Contains(strings.ToLower(ct), "cold power cycle") {
			t.Fatalf("check must instruct cold power cycle on plm-pinned lock:\n%s", ct)
		}
	})

	t.Run("plm_module_loaded_without_prepare_attempt_warns_cold_cycle_without_clear_lock", func(t *testing.T) {
		h := newHealthyTwoGPUHost()
		h.AddFile("/sys/module/geforce_sriov_plm/refcnt", "1\n")

		var statusOut, statusErr bytes.Buffer
		_ = RunStatus(ctx, h, StatusOptions{}, &statusOut, &statusErr)
		st := statusOut.String()
		if strings.Contains(st, "--clear-lock") {
			t.Fatalf("status must NOT suggest --clear-lock when geforce_sriov_plm is loaded:\n%s", st)
		}
		if !strings.Contains(strings.ToLower(st), "cold power cycle") {
			t.Fatalf("status must instruct cold power cycle when geforce_sriov_plm is loaded:\n%s", st)
		}

		var checkOut, checkErr bytes.Buffer
		rc := RunCheck(ctx, h, CheckOptions{}, &checkOut, &checkErr)
		if rc == ExitOK {
			t.Fatalf("check must fail when geforce_sriov_plm is loaded")
		}
		if strings.Contains(checkOut.String(), "--clear-lock") || !strings.Contains(strings.ToLower(checkOut.String()), "cold power cycle") {
			t.Fatalf("unexpected check output when geforce_sriov_plm is loaded:\n%s", checkOut.String())
		}
	})

	t.Run("non_plm_prepare_attempt_keeps_clear_lock_hint", func(t *testing.T) {
		h := newHealthyTwoGPUHost()
		curBoot, _ := h.BootID()
		h.AddFileBytes(config.PrepareAttemptPath, config.FormatPrepareAttempt(config.PrepareAttempt{
			BootID: curBoot,
			Reason: "remove-rescan:0000:03:00.0",
		}), 0o644)

		var statusOut, statusErr bytes.Buffer
		_ = RunStatus(ctx, h, StatusOptions{}, &statusOut, &statusErr)
		if !strings.Contains(statusOut.String(), "--clear-lock") {
			t.Fatalf("non-plm prepare-attempt should keep --clear-lock hint in status:\n%s", statusOut.String())
		}

		var checkOut, checkErr bytes.Buffer
		_ = RunCheck(ctx, h, CheckOptions{}, &checkOut, &checkErr)
		if !strings.Contains(checkOut.String(), "--clear-lock") {
			t.Fatalf("non-plm prepare-attempt should keep --clear-lock hint in check:\n%s", checkOut.String())
		}
	})
}
