// SPDX-License-Identifier: MIT

package vm

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"strings"
	"testing"
	"time"

	"github.com/noon-at-cgn/geforce-sriov/internal/config"
	"github.com/noon-at-cgn/geforce-sriov/internal/devices"
	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
)

func TestAudit064_P0_3_PrepareLibvirtRefusesActiveVFAndPreservesPlacementID(t *testing.T) {
	ctx := context.Background()
	pf, _ := devices.ParsePF("0000:01:00.0")
	vf, _ := devices.ParseBDF("0000:01:00.4")

	domXML := `<domain type='kvm'>
  <name>win11-vm2</name>
  <metadata>
    <gs:vgpu xmlns:gs='` + LibvirtMetadataURI + `' vf='0000:01:00.4' type='1517'/>
  </metadata>
</domain>`

	t.Run("refuses_when_vf_active_in_another_vm", func(t *testing.T) {
		h := sys.NewFakeHost()
		setupCardSysfs(h, pf.String(), "0x2783", []string{vf.String()})
		// Simulate VF currently held by running VM1 (bound to vfio-pci, active type 1519).
		h.AddSymlink("/sys/bus/pci/devices/"+vf.String()+"/driver", "/sys/bus/pci/drivers/vfio-pci")
		h.AddFile("/sys/bus/pci/devices/"+vf.String()+"/nvidia/current_vgpu_type", "1519\n")
		h.AddFile("/sys/bus/pci/devices/"+vf.String()+"/nvidia/vgpu_params", "orig_param=1\n")
		h.AddFile("/etc/libvirt/qemu/win11-vm2.xml", domXML)

		cfg := config.Default()
		cfg.BDFs = []devices.BDF{pf}

		var out, errBuf bytes.Buffer
		rc := RunCommand(ctx, h, cfg, []string{"prepare-libvirt", "win11-vm2"}, &out, &errBuf)
		if rc != ExitRefused {
			t.Fatalf("prepare-libvirt on active VF rc=%d, want ExitRefused (%d); stdout=%s stderr=%s", rc, ExitRefused, out.String(), errBuf.String())
		}
		if !strings.Contains(errBuf.String(), "refusing to modify active VF") {
			t.Fatalf("expected active-VF refusal message, got stderr:\n%s", errBuf.String())
		}
		if got := ReadVFCurrentType(h, vf); got != 1519 {
			t.Fatalf("active VF current_vgpu_type was mutated to %d, want untouched 1519", got)
		}
		if got := ReadVFParams(h, vf); got != "orig_param=1" {
			t.Fatalf("active VF vgpu_params was mutated to %q, want untouched orig_param=1", got)
		}
	})

	t.Run("preserves_placement_id_on_mixed_size_pf", func(t *testing.T) {
		h := sys.NewFakeHost()
		setupCardSysfs(h, pf.String(), "0x2783", []string{vf.String()})
		h.AddFile("/sys/bus/pci/devices/"+vf.String()+"/nvidia/current_vgpu_type", "1519\n")
		h.AddFile("/sys/bus/pci/devices/"+vf.String()+"/nvidia/placement_id", "8")
		h.AddFile("/etc/libvirt/qemu/win11-vm2.xml", domXML)

		cfg := config.Default()
		cfg.BDFs = []devices.BDF{pf}
		cfg.VFTypesPerCard[pf] = []int{1517, 1519}

		var out, errBuf bytes.Buffer
		rc := RunCommand(ctx, h, cfg, []string{"prepare-libvirt", "win11-vm2"}, &out, &errBuf)
		if rc != ExitOK {
			t.Fatalf("prepare-libvirt on idle VF failed: rc=%d stderr=%s", rc, errBuf.String())
		}
		if got := ReadVFCurrentType(h, vf); got != 1517 {
			t.Fatalf("idle VF current_vgpu_type = %d, want 1517", got)
		}
		rawPID, _ := h.ReadFile("/sys/bus/pci/devices/" + vf.String() + "/nvidia/placement_id")
		if string(rawPID) != "8" {
			t.Fatalf("expected placement_id preserved as 8, got %q", string(rawPID))
		}
	})
}

func TestAudit064_P1_3_ProxmoxNonGPUMappingNotFlaggedAsBrokenVGPU(t *testing.T) {
	ctx := context.Background()
	pf, _ := devices.ParsePF("0000:01:00.0")
	vf0, _ := devices.ParseBDF("0000:01:00.4")

	h := sys.NewFakeHost()
	h.HostName = "pve"
	h.LookPaths["qm"] = "/usr/sbin/qm"
	setupCardSysfs(h, pf.String(), "0x2783", []string{vf0.String()})

	h.AddFile("/etc/pve/mapping/pci.cfg", ""+
		"pci: my-nvme\n"+
		"\tmap node=pve,path=0000:05:00.0,id=144d:a80a,iommugroup=15\n\n"+
		"pci: my-vgpu\n"+
		"\tmap node=pve,path=0000:01:00.4,id=10de:2783,iommugroup=24,mdev=1\n")

	vm101Conf := "name: nvme-vm\nmachine: q35\nbios: ovmf\nostype: l26\nhostpci0: mapping=my-nvme,pcie=1\nhostpci1: mapping=my-nic,pcie=1\n"
	vm102Conf := "name: bad-vgpu-map\nmachine: q35\nbios: ovmf\nostype: l26\nhostpci0: mapping=my-vgpu,pcie=1\n"
	h.AddFile("/etc/pve/qemu-server/101.conf", vm101Conf)
	h.AddFile("/etc/pve/qemu-server/102.conf", vm102Conf)

	h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
		if name == "qm" {
			switch args[0] {
			case "list":
				return sys.ExecResult{Stdout: "VMID NAME STATUS MEM BOOTDISK PID\n101 nvme-vm stopped 4096 32.00 0\n102 bad-vgpu-map stopped 4096 32.00 0\n"}, nil
			case "status":
				return sys.ExecResult{Stdout: "status: stopped\n"}, nil
			case "config":
				if len(args) > 1 && args[1] == "102" {
					return sys.ExecResult{Stdout: vm102Conf}, nil
				}
				return sys.ExecResult{Stdout: vm101Conf}, nil
			}
		}
		return sys.ExecResult{}, nil
	}

	cfg := config.Default()
	cfg.BDFs = []devices.BDF{pf}

	// 1. vm check 101 (NVMe + unknown NIC mapping): MUST NOT emit missing mdev= ERROR!
	var out, errBuf bytes.Buffer
	rc := RunCommand(ctx, h, cfg, []string{"check", "101"}, &out, &errBuf)
	if rc != ExitOK {
		t.Fatalf("vm check 101 (non-GPU mappings) rc=%d, want 0; out=%s err=%s", rc, out.String(), errBuf.String())
	}
	if strings.Contains(out.String(), "missing mdev=") {
		t.Fatalf("vm check 101 falsely flagged non-GPU PCI mapping as missing mdev=:\n%s", out.String())
	}

	// 2. vm list: MUST NOT show 101 (nvme-vm) as ERROR(no mdev=), while still listing 102 (my-vgpu).
	out.Reset()
	errBuf.Reset()
	rc = RunCommand(ctx, h, cfg, []string{"list"}, &out, &errBuf)
	if rc != ExitOK {
		t.Fatalf("vm list rc=%d err=%s", rc, errBuf.String())
	}
	listOut := out.String()
	if strings.Contains(listOut, "mapping=my-nvme") || strings.Contains(listOut, "mapping=my-nic") {
		t.Fatalf("vm list falsely included non-GPU PCI mappings:\n%s", listOut)
	}
	if !strings.Contains(listOut, "102 (bad-vgpu-map)") || !strings.Contains(listOut, "ERROR(no mdev=)") {
		t.Fatalf("vm list should still flag mapping pointing to our vGPU VF without mdev=:\n%s", listOut)
	}

	// 3. vm check 102 (mapping pointing to our vGPU VF without mdev=): MUST still report missing mdev=.
	out.Reset()
	errBuf.Reset()
	rc = RunCommand(ctx, h, cfg, []string{"check", "102"}, &out, &errBuf)
	if rc == ExitOK || !strings.Contains(out.String(), "missing mdev=") {
		t.Fatalf("vm check 102 expected missing mdev= error, rc=%d out=%s", rc, out.String())
	}
}

func TestAudit064_Audit5_ProxmoxMultiVFMappingPool(t *testing.T) {
	ctx := context.Background()
	pf, _ := devices.ParsePF("0000:01:00.0")
	vf0, _ := devices.ParseBDF("0000:01:00.4")
	vf1, _ := devices.ParseBDF("0000:01:00.5")

	makeHost := func(vmConfs map[string]string, running map[string]bool) *sys.FakeHost {
		h := sys.NewFakeHost()
		h.HostName = "pve"
		h.LookPaths["qm"] = "/usr/sbin/qm"
		h.UnitsActive["nvidia-vgpu-mgr.service"] = true
		setupCardSysfs(h, pf.String(), "0x2783", []string{vf0.String(), vf1.String()})
		h.AddFile("/etc/pve/mapping/pci.cfg", ""+
			"pci: my-pool\n"+
			"\tmap node=pve,path=0000:01:00.4;0000:01:00.5,id=10de:2783,mdev=1\n\n"+
			"pci: single-vf\n"+
			"\tmap node=pve,path=0000:01:00.4,id=10de:2783,mdev=1\n")
		var listLines []string
		listLines = append(listLines, "VMID NAME STATUS MEM BOOTDISK PID")
		for id, conf := range vmConfs {
			h.AddFile("/etc/pve/qemu-server/"+id+".conf", conf)
			st := "stopped"
			pid := "0"
			if running[id] {
				st = "running"
				pid = "90" + id
			}
			listLines = append(listLines, id+" vm-"+id+" "+st+" 4096 32.00 "+pid)
		}
		listOut := strings.Join(listLines, "\n") + "\n"
		h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			if name == "systemctl" && len(args) > 0 && args[0] == "is-active" {
				return sys.ExecResult{Stdout: "active\n"}, nil
			}
			if name == "qm" {
				switch args[0] {
				case "list":
					return sys.ExecResult{Stdout: listOut}, nil
				case "status":
					if len(args) > 1 && running[args[1]] {
						return sys.ExecResult{Stdout: "status: running\n"}, nil
					}
					return sys.ExecResult{Stdout: "status: stopped\n"}, nil
				case "config":
					if len(args) > 1 {
						return sys.ExecResult{Stdout: vmConfs[args[1]]}, nil
					}
				}
			}
			return sys.ExecResult{}, nil
		}
		return h
	}

	cfg := config.Default()
	cfg.BDFs = []devices.BDF{pf}
	cfg.VFBAR1 = config.VFBAR1Off

	poolConf := "name: pool-vm\nmachine: q35\nbios: ovmf\nostype: l26\nhostpci0: mapping=my-pool,pcie=1,mdev=nvidia-1521\n"

	// 1. Two VMs sharing a 2-VF pool: VM 100 running on vf1 (via mdev sysfsdev), VM 101 stopped.
	//    Both vm check 101 and vm check 100 MUST pass with 0 errors and 0 false conflict warnings,
	//    and CheckVFAttachPolicy must enforce conflict on live vf1 while allowing free vf0.
	h := makeHost(map[string]string{
		"100": poolConf,
		"101": poolConf,
		"102": "name: attach-target\nmachine: q35\nbios: ovmf\nostype: l26\n",
	}, map[string]bool{"100": true})
	mdevUUID := "11111111-2222-3333-4444-555555555555"
	h.AddSymlink("/sys/bus/mdev/devices/"+mdevUUID, "../../../devices/pci0000:00/0000:00:01.0/"+vf1.String()+"/"+mdevUUID)
	h.AddFile("/run/qemu-server/100.pid", "90100\n")
	h.AddFile("/proc/90100/cmdline", strings.Join([]string{
		"/usr/bin/kvm", "-id", "100",
		"-device", "vfio-pci,sysfsdev=/sys/bus/mdev/devices/" + mdevUUID + ",id=hostpci0,bus=ich9-pcie-port-1,addr=0x0",
	}, "\x00"))

	var out, errBuf bytes.Buffer
	rc := RunCommand(ctx, h, cfg, []string{"check", "101"}, &out, &errBuf)
	if rc != ExitOK || strings.Contains(out.String(), "ERROR") || strings.Contains(out.String(), "WARN") {
		t.Fatalf("2 VMs on 2-VF pool: vm check 101 rc=%d, want ExitOK with 0 warnings/errors; out=%s err=%s", rc, out.String(), errBuf.String())
	}
	out.Reset()
	errBuf.Reset()
	rc = RunCommand(ctx, h, cfg, []string{"check", "100"}, &out, &errBuf)
	if rc != ExitOK || strings.Contains(out.String(), "ERROR") || strings.Contains(out.String(), "WARN") {
		t.Fatalf("2 VMs on 2-VF pool: vm check 100 rc=%d, want ExitOK with 0 warnings/errors; out=%s err=%s", rc, out.String(), errBuf.String())
	}

	b := NewProxmoxBackend(h)
	allVMs, err := b.ListVMs(ctx)
	if err != nil {
		t.Fatalf("ListVMs: %v", err)
	}
	target102, err := b.GetVM(ctx, "102")
	if err != nil {
		t.Fatalf("GetVM 102: %v", err)
	}
	card := CardVFs{PF: pf, VFs: []devices.BDF{vf0, vf1}}
	if _, err := CheckVFAttachPolicy(target102, allVMs, card, vf1); err == nil || !strings.Contains(err.Error(), "currently in use by running VM '100'") {
		t.Fatalf("CheckVFAttachPolicy(live vf1) err=%v, want running-VM conflict on VM 100", err)
	}
	if _, err := CheckVFAttachPolicy(target102, allVMs, card, vf0); err != nil {
		t.Fatalf("CheckVFAttachPolicy(free vf0) unexpected error: %v", err)
	}

	// 2a. Three VMs sharing a 2-VF pool with 1 running: MUST emit pool over-subscription WARN.
	h3Warn := makeHost(map[string]string{
		"100": poolConf,
		"101": poolConf,
		"102": poolConf,
	}, map[string]bool{"100": true})
	h3Warn.AddFile("/run/qemu-server/100.pid", "90100\n")
	h3Warn.AddFile("/proc/90100/cmdline", strings.Join([]string{
		"/usr/bin/kvm", "-id", "100",
		"-device", "vfio-pci,host=" + vf0.String() + ",id=hostpci0",
	}, "\x00"))
	out.Reset()
	errBuf.Reset()
	rc = RunCommand(ctx, h3Warn, cfg, []string{"check", "102"}, &out, &errBuf)
	if rc != ExitOK || !strings.Contains(out.String(), "WARN") || !strings.Contains(out.String(), "PCI mapping 'my-pool'") {
		t.Fatalf("3 VMs on 2-VF pool (1 running): want ExitOK with pool WARN; rc=%d out=%s err=%s", rc, out.String(), errBuf.String())
	}

	// 2b. Three VMs sharing a 2-VF pool with 2 running: MUST emit pool exhaustion ERROR (ExitFail).
	h3Err := makeHost(map[string]string{
		"100": poolConf,
		"101": poolConf,
		"102": poolConf,
	}, map[string]bool{"100": true, "101": true})
	h3Err.AddFile("/run/qemu-server/100.pid", "90100\n")
	h3Err.AddFile("/proc/90100/cmdline", strings.Join([]string{
		"/usr/bin/kvm", "-id", "100",
		"-device", "vfio-pci,host=" + vf0.String() + ",id=hostpci0",
	}, "\x00"))
	h3Err.AddFile("/run/qemu-server/101.pid", "90101\n")
	h3Err.AddFile("/proc/90101/cmdline", strings.Join([]string{
		"/usr/bin/kvm", "-id", "101",
		"-device", "vfio-pci,host=" + vf1.String() + ",id=hostpci0",
	}, "\x00"))
	out.Reset()
	errBuf.Reset()
	rc = RunCommand(ctx, h3Err, cfg, []string{"check", "102"}, &out, &errBuf)
	if rc != ExitFail || !strings.Contains(out.String(), "ERROR") || !strings.Contains(out.String(), "PCI mapping 'my-pool'") {
		t.Fatalf("3 VMs on 2-VF pool (2 running): want ExitFail with pool ERROR; rc=%d out=%s err=%s", rc, out.String(), errBuf.String())
	}

	// 3. Two VMs sharing a 1-VF mapping: MUST still ERROR when other is running, and WARN when stopped.
	singleConf := "name: single-vm\nmachine: q35\nbios: ovmf\nostype: l26\nhostpci0: mapping=single-vf,pcie=1,mdev=nvidia-1521\n"
	hSingleRun := makeHost(map[string]string{"200": singleConf, "201": singleConf}, map[string]bool{"200": true})
	out.Reset()
	errBuf.Reset()
	rc = RunCommand(ctx, hSingleRun, cfg, []string{"check", "201"}, &out, &errBuf)
	if rc != ExitFail || !strings.Contains(out.String(), "currently held by running VM '200'") {
		t.Fatalf("2 VMs on 1-VF mapping (1 running): want ExitFail conflict; rc=%d out=%s err=%s", rc, out.String(), errBuf.String())
	}

	hSingleStop := makeHost(map[string]string{"200": singleConf, "201": singleConf}, map[string]bool{})
	out.Reset()
	errBuf.Reset()
	rc = RunCommand(ctx, hSingleStop, cfg, []string{"check", "201"}, &out, &errBuf)
	if rc != ExitOK || !strings.Contains(out.String(), "also referenced by stopped VM '200'") {
		t.Fatalf("2 VMs on 1-VF mapping (both stopped): want ExitOK with stopped-VM WARN; rc=%d out=%s err=%s", rc, out.String(), errBuf.String())
	}
}

func TestAudit064_Audit6_ZeroBDFSysfsGuards(t *testing.T) {
	h := sys.NewFakeHost()
	// Simulate host PCI bridge at 0000:00:00.0 with driver/power/nvidia sysfs entries.
	h.AddSymlink("/sys/bus/pci/devices/0000:00:00.0/driver", "../../../../bus/pci/drivers/skl_uncore")
	h.AddFile("/sys/bus/pci/devices/0000:00:00.0/power/control", "auto\n")
	h.AddFile("/sys/bus/pci/devices/0000:00:00.0/nvidia/current_vgpu_type", "1519\n")
	h.AddFile("/sys/bus/pci/devices/0000:00:00.0/nvidia/vgpu_params", "override_bar1_size=1\n")

	zero := devices.BDF{}
	if got := ReadVFDriver(h, zero); got != "" {
		t.Fatalf("ReadVFDriver(zero) = %q, want empty", got)
	}
	if got := ReadVFCurrentType(h, zero); got != 0 {
		t.Fatalf("ReadVFCurrentType(zero) = %d, want 0", got)
	}
	if got := ReadVFPowerControl(h, zero); got != "" {
		t.Fatalf("ReadVFPowerControl(zero) = %q, want empty", got)
	}
	if got := ReadVFParams(h, zero); got != "" {
		t.Fatalf("ReadVFParams(zero) = %q, want empty", got)
	}

	// Non-zero BDF continues to read sysfs normally.
	vf, _ := devices.ParseBDF("0000:01:00.4")
	h.AddSymlink("/sys/bus/pci/devices/0000:01:00.4/driver", "../../../../bus/pci/drivers/nvidia-vgpu-vfio")
	h.AddFile("/sys/bus/pci/devices/0000:01:00.4/power/control", "on\n")
	h.AddFile("/sys/bus/pci/devices/0000:01:00.4/nvidia/current_vgpu_type", "1521\n")
	h.AddFile("/sys/bus/pci/devices/0000:01:00.4/nvidia/vgpu_params", "frame_rate_limiter=0\n")
	if got := ReadVFDriver(h, vf); got != "nvidia-vgpu-vfio" {
		t.Fatalf("ReadVFDriver(vf) = %q, want nvidia-vgpu-vfio", got)
	}
	if got := ReadVFCurrentType(h, vf); got != 1521 {
		t.Fatalf("ReadVFCurrentType(vf) = %d, want 1521", got)
	}
	if got := ReadVFPowerControl(h, vf); got != "on" {
		t.Fatalf("ReadVFPowerControl(vf) = %q, want on", got)
	}
	if got := ReadVFParams(h, vf); got != "frame_rate_limiter=0" {
		t.Fatalf("ReadVFParams(vf) = %q, want frame_rate_limiter=0", got)
	}
}

func TestAudit064_Audit6_ProxmoxRemoteOnlyClusterMappingIsolation(t *testing.T) {
	ctx := context.Background()
	pf, _ := devices.ParsePF("0000:01:00.0")
	vf0, _ := devices.ParseBDF("0000:01:00.4")

	h := sys.NewFakeHost()
	h.HostName = "pve1"
	h.LookPaths["qm"] = "/usr/sbin/qm"
	setupCardSysfs(h, pf.String(), "0x2783", []string{vf0.String()})

	// Cluster pci.cfg defines remote-vgpu ONLY for node=pve2, using the same BDF 0000:01:00.4!
	h.AddFile("/etc/pve/mapping/pci.cfg", ""+
		"pci: remote-vgpu\n"+
		"\tmap node=pve2,path=0000:01:00.4,id=10de:2783,mdev=1\n")

	vm101Conf := "name: remote-map-vm\nmachine: q35\nbios: ovmf\nostype: l26\nhostpci0: mapping=remote-vgpu,pcie=1\n"
	h.AddFile("/etc/pve/qemu-server/101.conf", vm101Conf)
	h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
		if name == "qm" {
			switch args[0] {
			case "list":
				return sys.ExecResult{Stdout: "VMID NAME STATUS MEM BOOTDISK PID\n101 remote-map-vm stopped 4096 32.00 0\n"}, nil
			case "status":
				return sys.ExecResult{Stdout: "status: stopped\n"}, nil
			case "config":
				return sys.ExecResult{Stdout: vm101Conf}, nil
			}
		}
		return sys.ExecResult{}, nil
	}

	// 1. resolveDetailPCIMappings on pve1 MUST NOT borrow pve2's 0000:01:00.4!
	detail := &VMDetail{
		VMInfo: VMInfo{
			ID: "101",
			HostPCIs: []Attachment{
				{Slot: "hostpci0", ViaMapping: true, MappingName: "remote-vgpu"},
			},
		},
	}
	resolveDetailPCIMappings(h, detail, ReadProxmoxPCIMappings(h))
	if detail.HostPCIs[0].VF != (devices.BDF{}) || len(detail.HostPCIs[0].MappingBDFs) != 0 {
		t.Fatalf("pve1 borrowed remote pve2 mapping BDFs: VF=%s MappingBDFs=%v", detail.HostPCIs[0].VF, detail.HostPCIs[0].MappingBDFs)
	}

	// 2. vm list on pve1 MUST NOT attribute remote-vgpu to pve1's local 0000:01:00.4!
	cfg := config.Default()
	cfg.BDFs = []devices.BDF{pf}
	var out, errBuf bytes.Buffer
	rc := RunCommand(ctx, h, cfg, []string{"list"}, &out, &errBuf)
	if rc != ExitOK {
		t.Fatalf("vm list rc=%d err=%s", rc, errBuf.String())
	}
	if !strings.Contains(out.String(), "No VM uses a vGPU VF yet") || !strings.Contains(out.String(), "free VFs: 0000:01:00.4") || strings.Contains(out.String(), "mapping=remote-vgpu") {
		t.Fatalf("vm list on pve1 falsely borrowed remote pve2 mapping BDF:\n%s", out.String())
	}
}

func TestAudit064_Audit6_BuildGuestISOCustomOutputSkipsStateDir(t *testing.T) {
	ctx := context.Background()
	h := sys.NewFakeHost()
	h.LookPaths["xorriso"] = "/usr/bin/xorriso"

	toolsDir := "/opt/guest-tools"
	h.AddFile(toolsDir+"/README.txt", "readme\n")
	linuxRun := "/tmp/inputs/NVIDIA-Linux-x86_64-580.105.08-grid.run"
	h.AddFile(linuxRun, "fake-linux-run")

	var capturedArgs []string
	h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
		if name == "xorriso" {
			capturedArgs = append([]string(nil), args...)
			for i := 0; i < len(args)-1; i++ {
				if args[i] == "-o" {
					h.AddFile(args[i+1], "fake-iso-bytes")
				}
			}
			return sys.ExecResult{ExitCode: 0}, nil
		}
		return sys.ExecResult{}, nil
	}

	customOut := "/tmp/unpriv-out/custom-tools.iso"
	res, err := BuildGuestISO(ctx, h, config.Config{}, BuildISOOpts{
		GuestToolsDir: toolsDir,
		OutputPath:    customOut,
		LinuxDriver:   &GuestDriverFile{Path: linuxRun, Version: "580.105.08"},
	})
	if err != nil {
		t.Fatalf("BuildGuestISO custom OutputPath failed: %v", err)
	}
	if res.Location.Path != customOut {
		t.Fatalf("Location.Path = %q, want %q", res.Location.Path, customOut)
	}
	if _, err := h.Stat("/var/lib/geforce-sriov"); err == nil {
		t.Fatalf("custom OutputPath unexpectedly created /var/lib/geforce-sriov")
	}
	for _, arg := range capturedArgs {
		if (strings.HasPrefix(arg, "MANIFEST.txt=") || strings.HasPrefix(arg, "nvidia/MANIFEST=")) && strings.Contains(arg, "/var/lib/geforce-sriov") {
			t.Fatalf("custom OutputPath staged temp manifest inside /var/lib/geforce-sriov: %q", arg)
		}
	}
}

func TestAudit064_Audit7_P2_ProxmoxGuestAgentPerlIntBooleans(t *testing.T) {
	ctx := context.Background()

	t.Run("truncated-int-booleans-preserve-nonzero-exitcode", func(t *testing.T) {
		h := sys.NewFakeHost()
		h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			if name == "qm" {
				return sys.ExecResult{
					ExitCode: 0,
					Stdout:   `{"exited":1,"exitcode":1,"out-truncated":1,"err-truncated":0,"out-data":"partial output\n","err-data":"boom\n"}`,
				}, nil
			}
			return sys.ExecResult{ExitCode: 1}, nil
		}

		res, err := NewProxmoxGuestAgent(h).Exec(ctx, "104", 5*time.Second, "/bin/sh", "-c", "false")
		if err != nil {
			t.Fatalf("ProxmoxGuestAgent.Exec failed on Perl 0/1 truncated booleans: %v", err)
		}
		if res.ExitCode != 1 {
			t.Fatalf("ExitCode = %d, want 1 (must not fall through to 0)", res.ExitCode)
		}
		if !res.OutTruncated || res.ErrTruncated {
			t.Fatalf("OutTruncated=%v ErrTruncated=%v, want true/false", res.OutTruncated, res.ErrTruncated)
		}
		if res.Stdout != "partial output\n" || res.Stderr != "boom\n" {
			t.Fatalf("unexpected stdout/stderr: %q / %q", res.Stdout, res.Stderr)
		}
	})

	t.Run("json-booleans-also-accepted", func(t *testing.T) {
		h := sys.NewFakeHost()
		h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			return sys.ExecResult{
				ExitCode: 0,
				Stdout:   `{"exited":true,"exitcode":2,"out-truncated":false,"err-truncated":true,"out-data":"ok"}`,
			}, nil
		}
		res, err := NewProxmoxGuestAgent(h).Exec(ctx, "104", 5*time.Second, "/bin/true")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if res.ExitCode != 2 || res.OutTruncated || !res.ErrTruncated || res.Stdout != "ok" {
			t.Fatalf("unexpected result: %+v", res)
		}
	})

	t.Run("malformed-json-returns-error-not-exit0", func(t *testing.T) {
		h := sys.NewFakeHost()
		h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			return sys.ExecResult{ExitCode: 0, Stdout: `{"exited":1,"out-truncated":"invalid"}`}, nil
		}
		if _, err := NewProxmoxGuestAgent(h).Exec(ctx, "104", 5*time.Second, "/bin/true"); err == nil {
			t.Fatal("expected parse error on malformed JSON envelope, got nil")
		}
	})
}

func TestAudit064_Audit7_P2_FindPrebuiltGuestISOPrefersExactVersionAndSemverFallback(t *testing.T) {
	t.Run("prefers-exact-devices-version-over-higher-and-lower", func(t *testing.T) {
		h := sys.NewFakeHost()
		dir := "/usr/local/share/geforce-sriov"
		h.AddFile(dir+"/geforce-sriov-guest-tools-0.6.3.iso", "iso-063")
		h.AddFile(dir+"/geforce-sriov-guest-tools-"+devices.Version+".iso", "iso-cur")
		h.AddFile(dir+"/geforce-sriov-guest-tools-0.6.5.iso", "iso-065")
		h.AddFile(dir+"/geforce-sriov-guest-tools-0.6.10.iso", "iso-0610")

		got := FindPrebuiltGuestISO(h)
		want := dir + "/geforce-sriov-guest-tools-" + devices.Version + ".iso"
		if got != want {
			t.Fatalf("FindPrebuiltGuestISO() = %q, want exact current version %q", got, want)
		}
	})

	t.Run("prefers-exact-version-in-later-candidate-dir-over-stale-in-earlier-dir", func(t *testing.T) {
		h := sys.NewFakeHost()
		h.AddFile("/usr/local/share/geforce-sriov/geforce-sriov-guest-tools-0.6.3.iso", "iso-063")
		h.AddFile("/usr/share/geforce-sriov/geforce-sriov-guest-tools-"+devices.Version+".iso", "iso-cur")

		got := FindPrebuiltGuestISO(h)
		want := "/usr/share/geforce-sriov/geforce-sriov-guest-tools-" + devices.Version + ".iso"
		if got != want {
			t.Fatalf("FindPrebuiltGuestISO() = %q, want %q", got, want)
		}
	})

	t.Run("fallback-uses-semver-order-0.6.10-over-0.6.4", func(t *testing.T) {
		h := sys.NewFakeHost()
		dir := "/usr/local/share/geforce-sriov"
		// Ensure exact devices.Version is absent by using 0.5.3, 0.5.9, and 0.5.10,
		// plus verify compareGuestISONames directly on 0.6.10 vs 0.6.4!
		h.AddFile(dir+"/geforce-sriov-guest-tools-0.5.3.iso", "iso-053")
		h.AddFile(dir+"/geforce-sriov-guest-tools-0.5.9.iso", "iso-059")
		h.AddFile(dir+"/geforce-sriov-guest-tools-0.5.10.iso", "iso-0510")

		got := FindPrebuiltGuestISO(h)
		want := dir + "/geforce-sriov-guest-tools-0.5.10.iso"
		if got != want {
			t.Fatalf("FindPrebuiltGuestISO() fallback = %q, want %q", got, want)
		}
		if compareGuestISONames("geforce-sriov-guest-tools-0.6.10.iso", "geforce-sriov-guest-tools-0.6.4.iso") <= 0 {
			t.Fatal("expected semver 0.6.10 > 0.6.4")
		}
		if compareGuestISONames("geforce-sriov-guest-tools-0.6.10.iso", "geforce-sriov-guest-tools-0.6.10-rc1.iso") <= 0 {
			t.Fatal("expected release 0.6.10 > prerelease 0.6.10-rc1")
		}
	})
}

func TestAudit064_Audit9_P1_VMAttachRejectsPFNonVFAndGPUMismatch(t *testing.T) {
	ctx := context.Background()
	pf1, _ := devices.ParsePF("0000:01:00.0")
	vf1, _ := devices.ParseBDF("0000:01:00.4")
	pf2, _ := devices.ParsePF("0000:02:00.0")
	vf2, _ := devices.ParseBDF("0000:02:00.4")

	h := sys.NewFakeHost()
	h.HostName = "pve"
	h.LookPaths["qm"] = "/usr/sbin/qm"

	// Two configured NVIDIA GPUs with active VFs.
	setupCardSysfs(h, pf1.String(), "0x2783", []string{vf1.String()})
	h.AddFile("/sys/bus/pci/devices/"+pf1.String()+"/class", "0x030000\n")
	h.AddFile("/sys/bus/pci/devices/"+pf1.String()+"/sriov_totalvfs", "4\n")
	setupCardSysfs(h, pf2.String(), "0x2d04", []string{vf2.String()})
	h.AddFile("/sys/bus/pci/devices/"+pf2.String()+"/class", "0x030000\n")
	h.AddFile("/sys/bus/pci/devices/"+pf2.String()+"/sriov_totalvfs", "4\n")

	// Companion HD Audio function on PF1's slot.
	h.AddFile("/sys/bus/pci/devices/0000:01:00.1/vendor", "0x10de\n")
	h.AddFile("/sys/bus/pci/devices/0000:01:00.1/device", "0x22bc\n")
	h.AddFile("/sys/bus/pci/devices/0000:01:00.1/class", "0x040300\n")

	// Unconfigured third NVIDIA physical GPU PF (not in cfg.BDFs).
	h.AddFile("/sys/bus/pci/devices/0000:03:00.0/vendor", "0x10de\n")
	h.AddFile("/sys/bus/pci/devices/0000:03:00.0/device", "0x2684\n")
	h.AddFile("/sys/bus/pci/devices/0000:03:00.0/class", "0x030000\n")
	h.AddFile("/sys/bus/pci/devices/0000:03:00.0/sriov_totalvfs", "4\n")

	// Unrelated NVMe / NIC host PCI device.
	h.AddFile("/sys/bus/pci/devices/0000:05:00.0/vendor", "0x144d\n")
	h.AddFile("/sys/bus/pci/devices/0000:05:00.0/device", "0xa80a\n")
	h.AddFile("/sys/bus/pci/devices/0000:05:00.0/class", "0x010802\n")

	// Non-NVIDIA NIC SR-IOV VF (has physfn symlink, but non-display / non-NVIDIA).
	h.AddFile("/sys/bus/pci/devices/0000:06:00.0/vendor", "0x8086\n")
	h.AddFile("/sys/bus/pci/devices/0000:06:00.0/class", "0x020000\n")
	h.AddSymlink("/sys/bus/pci/devices/0000:06:00.2/physfn", "../0000:06:00.0")
	h.AddFile("/sys/bus/pci/devices/0000:06:00.2/vendor", "0x8086\n")
	h.AddFile("/sys/bus/pci/devices/0000:06:00.2/class", "0x020000\n")

	vm101Conf := "name: test-vm\nmachine: q35\nbios: ovmf\nostype: l26\n"
	h.AddFile("/etc/pve/qemu-server/101.conf", vm101Conf)

	var qmSetCalls []string
	h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
		if name == "qm" && len(args) > 0 {
			switch args[0] {
			case "list":
				return sys.ExecResult{Stdout: "VMID NAME STATUS MEM BOOTDISK PID\n101 test-vm stopped 4096 32.00 0\n"}, nil
			case "status":
				return sys.ExecResult{Stdout: "status: stopped\n"}, nil
			case "config":
				return sys.ExecResult{Stdout: vm101Conf}, nil
			case "set":
				qmSetCalls = append(qmSetCalls, strings.Join(args, " "))
				return sys.ExecResult{}, nil
			}
		}
		return sys.ExecResult{}, nil
	}

	cfg := config.Default()
	cfg.BDFs = []devices.BDF{pf1, pf2}
	cfg.TypePerCard[pf1] = 1521
	cfg.TypePerCard[pf2] = 1601
	cfg.GuestTools = false

	refusedCases := []struct {
		name    string
		argv    []string
		wantSub string
	}{
		{"configured_pf", []string{"attach", "101", "--vf", "0000:01:00.0"}, "physical GPU function"},
		{"unconfigured_pf", []string{"attach", "101", "--vf", "0000:03:00.0"}, "physical GPU function"},
		{"companion_audio", []string{"attach", "101", "--vf", "0000:01:00.1"}, "not an SR-IOV VF"},
		{"unrelated_nvme", []string{"attach", "101", "--vf", "0000:05:00.0"}, "not an SR-IOV VF"},
		{"nic_sriov_vf", []string{"attach", "101", "--vf", "0000:06:00.2"}, "non-display PCI device"},
		{"gpu_and_pf_same", []string{"attach", "101", "--gpu", "0000:01:00.0", "--vf", "0000:01:00.0"}, "physical GPU function"},
		{"gpu_pf1_vf_from_pf2", []string{"attach", "101", "--gpu", "0000:01:00.0", "--vf", "0000:02:00.4"}, "belongs to GPU 0000:02:00.0, not --gpu 0000:01:00.0"},
		{"inactive_unmaterialized_vf", []string{"attach", "101", "--vf", "0000:01:00.7"}, "not an active NVIDIA SR-IOV VF"},
		{"print_rejects_pf", []string{"attach", "101", "--print", "--vf", "0000:01:00.0"}, "physical GPU function"},
		{"print_rejects_audio", []string{"attach", "101", "--print", "--vf", "0000:01:00.1"}, "not an SR-IOV VF"},
		{"print_rejects_nvme", []string{"attach", "101", "--print", "--vf", "0000:05:00.0"}, "not an SR-IOV VF"},
		{"print_rejects_gpu_mismatch", []string{"attach", "101", "--print", "--gpu", "0000:01:00.0", "--vf", "0000:02:00.4"}, "belongs to GPU 0000:02:00.0, not --gpu 0000:01:00.0"},
	}

	for _, tc := range refusedCases {
		t.Run(tc.name, func(t *testing.T) {
			qmSetCalls = nil
			var out, errBuf bytes.Buffer
			rc := RunCommand(ctx, h, cfg, tc.argv, &out, &errBuf)
			if rc != ExitRefused {
				t.Fatalf("argv=%v rc=%d, want ExitRefused (%d); stdout=%q stderr=%q", tc.argv, rc, ExitRefused, out.String(), errBuf.String())
			}
			if !strings.Contains(errBuf.String(), tc.wantSub) {
				t.Fatalf("argv=%v stderr=%q, want substring %q", tc.argv, errBuf.String(), tc.wantSub)
			}
			if len(qmSetCalls) != 0 {
				t.Fatalf("argv=%v mutated VM config via qm set: %v", tc.argv, qmSetCalls)
			}
		})
	}

	// Positive controls:
	// 1. Offline/unactivated --print with a plausible unmaterialized VF on matching --gpu still works.
	t.Run("print_allows_unmaterialized_vf_matching_gpu", func(t *testing.T) {
		qmSetCalls = nil
		var out, errBuf bytes.Buffer
		rc := RunCommand(ctx, h, cfg, []string{"attach", "101", "--print", "--gpu", "0000:01:00.0", "--vf", "0000:01:00.7"}, &out, &errBuf)
		if rc != ExitOK {
			t.Fatalf("--print unmaterialized VF rc=%d, want ExitOK; stderr=%q", rc, errBuf.String())
		}
		if !strings.Contains(out.String(), "0000:01:00.7") || !strings.Contains(out.String(), "mdev=nvidia-1521") {
			t.Fatalf("--print snippet missing VF/type: %q", out.String())
		}
		if len(qmSetCalls) != 0 {
			t.Fatalf("--print must never invoke qm set: %v", qmSetCalls)
		}
	})

	// 2. Real mutating attach with an active NVIDIA VF matching --gpu succeeds.
	t.Run("mutating_attach_valid_active_vf_matching_gpu", func(t *testing.T) {
		qmSetCalls = nil
		var out, errBuf bytes.Buffer
		rc := RunCommand(ctx, h, cfg, []string{"attach", "101", "--gpu", "0000:01:00.0", "--vf", "0000:01:00.4"}, &out, &errBuf)
		if rc != ExitOK {
			t.Fatalf("valid attach rc=%d, want ExitOK; out=%q stderr=%q", rc, out.String(), errBuf.String())
		}
		if len(qmSetCalls) != 1 || !strings.Contains(qmSetCalls[0], "0000:01:00.4") {
			t.Fatalf("expected 1 qm set call for 0000:01:00.4, got %v", qmSetCalls)
		}
	})
}

func TestAudit064_Audit10_P2_ProxmoxWindowsOmittedLocaltimeDefault(t *testing.T) {
	ctx := context.Background()
	pf, _ := devices.ParsePF("0000:01:00.0")
	vf, _ := devices.ParseBDF("0000:01:00.4")

	newPveHost := func(vmConf string) *sys.FakeHost {
		h := sys.NewFakeHost()
		h.HostName = "pve"
		h.LookPaths["qm"] = "/usr/sbin/qm"
		setupCardSysfs(h, pf.String(), "0x2783", []string{vf.String()})
		h.AddFile("/sys/bus/pci/devices/"+pf.String()+"/class", "0x030000\n")
		h.AddFile("/sys/bus/pci/devices/"+pf.String()+"/sriov_totalvfs", "4\n")
		h.AddFile("/etc/pve/qemu-server/101.conf", vmConf)
		h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			if name == "qm" && len(args) > 0 {
				switch args[0] {
				case "list":
					return sys.ExecResult{Stdout: "VMID NAME STATUS MEM BOOTDISK PID\n101 win11 stopped 8192 64.00 0\n"}, nil
				case "status":
					return sys.ExecResult{Stdout: "status: stopped\n"}, nil
				case "config":
					return sys.ExecResult{Stdout: vmConf}, nil
				case "set":
					return sys.ExecResult{}, nil
				}
			}
			return sys.ExecResult{}, nil
		}
		return h
	}

	cfg := config.Default()
	cfg.BDFs = []devices.BDF{pf}
	cfg.TypePerCard[pf] = 1521
	cfg.GuestTools = false

	t.Run("omitted_localtime_on_proxmox_win11_has_zero_localtime_warnings", func(t *testing.T) {
		conf := strings.Join([]string{
			"name: win11",
			"machine: q35",
			"bios: ovmf",
			"ostype: win11",
			"hostpci0: 0000:01:00.4,pcie=1,mdev=nvidia-1521",
		}, "\n") + "\n"
		h := newPveHost(conf)

		var out, errBuf bytes.Buffer
		rc := RunCommand(ctx, h, cfg, []string{"check", "101"}, &out, &errBuf)
		if rc != ExitOK {
			t.Fatalf("vm check 101 rc=%d out=%s err=%s", rc, out.String(), errBuf.String())
		}
		if strings.Contains(strings.ToLower(out.String()), "localtime") {
			t.Fatalf("default Proxmox Windows VM (omitted localtime:) must NOT warn about localtime:\n%s", out.String())
		}

		// vm attach without --localtime on a default Windows VM must also emit 0 localtime hints.
		confNoPCI := "name: win11\nmachine: q35\nbios: ovmf\nostype: win11\n"
		hAttach := newPveHost(confNoPCI)
		b := NewProxmoxBackend(hAttach)
		res, err := b.AttachVF(ctx, "101", AttachOpts{VF: vf, VGPU: 1521})
		if err != nil {
			t.Fatalf("AttachVF failed: %v", err)
		}
		for _, w := range res.Warnings {
			if strings.Contains(strings.ToLower(w), "localtime") {
				t.Fatalf("AttachVF on default Proxmox Windows VM emitted false localtime hint: %q", w)
			}
		}
	})

	t.Run("explicit_localtime_0_on_proxmox_win11_still_warns", func(t *testing.T) {
		conf := strings.Join([]string{
			"name: win11",
			"machine: q35",
			"bios: ovmf",
			"ostype: win11",
			"localtime: 0",
			"hostpci0: 0000:01:00.4,pcie=1,mdev=nvidia-1521",
		}, "\n") + "\n"
		h := newPveHost(conf)

		var out, errBuf bytes.Buffer
		rc := RunCommand(ctx, h, cfg, []string{"check", "101"}, &out, &errBuf)
		if rc != ExitOK {
			t.Fatalf("vm check 101 rc=%d out=%s err=%s", rc, out.String(), errBuf.String())
		}
		if !strings.Contains(strings.ToLower(out.String()), "localtime") {
			t.Fatalf("explicit localtime: 0 on Proxmox Windows VM MUST warn about localtime:\n%s", out.String())
		}

		confNoPCI := "name: win11\nmachine: q35\nbios: ovmf\nostype: win11\nlocaltime: 0\n"
		hAttach := newPveHost(confNoPCI)
		b := NewProxmoxBackend(hAttach)
		res, err := b.AttachVF(ctx, "101", AttachOpts{VF: vf, VGPU: 1521})
		if err != nil {
			t.Fatalf("AttachVF failed: %v", err)
		}
		sawHint := false
		for _, w := range res.Warnings {
			if strings.Contains(strings.ToLower(w), "localtime") {
				sawHint = true
			}
		}
		if !sawHint {
			t.Fatalf("AttachVF on Proxmox Windows VM with localtime: 0 must emit localtime hint; warnings=%v", res.Warnings)
		}
	})
}

type placementResetHost struct {
	*sys.FakeHost
	pidWrites []string
}

func (p *placementResetHost) WriteFile(path string, data []byte, perm fs.FileMode) error {
	if strings.HasSuffix(path, "/nvidia/current_vgpu_type") {
		// Mirror real NVIDIA kernel behavior: changing current_vgpu_type resets placement_id to 65535.
		pidPath := strings.TrimSuffix(path, "/current_vgpu_type") + "/placement_id"
		_ = p.FakeHost.WriteFile(pidPath, []byte("65535\n"), 0o644)
	}
	if strings.HasSuffix(path, "/nvidia/placement_id") {
		p.pidWrites = append(p.pidWrites, strings.TrimSpace(string(data)))
	}
	return p.FakeHost.WriteFile(path, data, perm)
}

func TestAudit064_Audit10_P2_PrepareLibvirtStalePlacementIDOnTypeChange(t *testing.T) {
	ctx := context.Background()
	pf, _ := devices.ParsePF("0000:01:00.0")
	vf0, _ := devices.ParseBDF("0000:01:00.4")
	vf1, _ := devices.ParseBDF("0000:01:00.5")

	// Scaled vgpuConfig.xml for 12 GiB Ada (0x26B1, subsys 0x100C):
	//   - type 1521: 8 GiB (stride 8 -> placement 0)
	//   - type 1519: 4 GiB (stride 4 -> placement 8 when paired with 8 GiB at 0)
	//   - type 1517: 2 GiB (stride 2)
	const scaledXML = `<?xml version="1.0" encoding="utf-8"?>
<vgpuconfig>
  <vgpuType id="1522" name="NVIDIA RTX6000-Ada-12Q"><profileSize>0x300000000</profileSize></vgpuType>
  <vgpuType id="1521" name="NVIDIA RTX6000-Ada-8Q"><profileSize>0x200000000</profileSize></vgpuType>
  <vgpuType id="1519" name="NVIDIA RTX6000-Ada-4Q"><profileSize>0x100000000</profileSize></vgpuType>
  <vgpuType id="1517" name="NVIDIA RTX6000-Ada-2Q"><profileSize>0x80000000</profileSize></vgpuType>
  <pgpu hostVgpuMode="sriov">
    <devId vendorId="0x10de" deviceId="0x26B1" subsystemVendorId="0x10de" subsystemId="0x100C"></devId>
    <supportedVgpu vgpuId="1522"><maxVgpus>1</maxVgpus></supportedVgpu>
    <supportedVgpu vgpuId="1521"><maxVgpus>1</maxVgpus></supportedVgpu>
    <supportedVgpu vgpuId="1519"><maxVgpus>3</maxVgpus></supportedVgpu>
    <supportedVgpu vgpuId="1517"><maxVgpus>6</maxVgpus></supportedVgpu>
  </pgpu>
</vgpuconfig>`

	newMixedHost := func(curType, curPID string, domType int) (*placementResetHost, config.Config) {
		fh := sys.NewFakeHost()
		setupCardSysfs(fh, pf.String(), "0x2783", []string{vf0.String(), vf1.String()})
		fh.AddFile("/sys/bus/pci/devices/"+vf0.String()+"/nvidia/current_vgpu_type", curType+"\n")
		fh.AddFile("/sys/bus/pci/devices/"+vf0.String()+"/nvidia/placement_id", curPID+"\n")
		fh.AddFile("/sys/bus/pci/devices/"+vf1.String()+"/nvidia/current_vgpu_type", "0\n")
		fh.AddFile("/sys/bus/pci/devices/"+vf1.String()+"/nvidia/placement_id", "65535\n")
		fh.AddFile(config.TypeTableXMLPath, scaledXML)
		fh.AddFileBytes(config.TypeTableRecordPath, config.FormatTypeTableRecord(config.TypeTableRecord{
			CardMemoryGiB: map[devices.BDF]int{pf: 12},
		}), 0o644)
		domXML := `<domain type='kvm'>
  <name>win11</name>
  <metadata>
    <gs:vgpu xmlns:gs='` + LibvirtMetadataURI + `' vf='0000:01:00.4' type='` + strings.TrimSpace(string([]byte{byte('0' + domType/1000), byte('0' + (domType/100)%10), byte('0' + (domType/10)%10), byte('0' + domType%10)})) + `'/>
  </metadata>
</domain>`
		fh.AddFile("/etc/libvirt/qemu/win11.xml", domXML)

		cfg := config.Default()
		cfg.BDFs = []devices.BDF{pf}
		cfg.VFs = 2
		// Configured mixed layout: VF0 = 1521 (8Q -> placement 0), VF1 = 1519 (4Q -> placement 8).
		cfg.VFTypesPerCard[pf] = []int{1521, 1519}
		return &placementResetHost{FakeHost: fh}, cfg
	}

	t.Run("type_change_matching_vf_types_recomputes_placement_instead_of_reusing_stale_pid", func(t *testing.T) {
		// VF0 previously held smaller type 1517 at stale placement_id "2";
		// domain requests 1521 (matches vf_types[0]=1521, whose solved placement is "0").
		h, cfg := newMixedHost("1517", "2", 1521)
		var out, errBuf bytes.Buffer
		rc := RunCommand(ctx, h, cfg, []string{"prepare-libvirt", "win11"}, &out, &errBuf)
		if rc != ExitOK {
			t.Fatalf("prepare-libvirt failed: rc=%d stderr=%s", rc, errBuf.String())
		}
		if got := ReadVFCurrentType(h, vf0); got != 1521 {
			t.Fatalf("current_vgpu_type = %d, want 1521", got)
		}
		if len(h.pidWrites) != 1 || h.pidWrites[0] != "0" {
			t.Fatalf("expected fresh solved placement_id write [0] (never stale 2), got %v", h.pidWrites)
		}
	})

	t.Run("type_change_differing_from_vf_types_leaves_placement_to_rm", func(t *testing.T) {
		// VF0 previously held 1519 at stale placement_id "0004";
		// domain requests 1517, which DIFFERS from cfg.VFTypesPerCard[pf][0]=1521.
		// prepare-libvirt must NOT copy stale "0004" and must NOT apply 1521's solved placement!
		h, cfg := newMixedHost("1519", "0004", 1517)
		var out, errBuf bytes.Buffer
		rc := RunCommand(ctx, h, cfg, []string{"prepare-libvirt", "win11"}, &out, &errBuf)
		if rc != ExitOK {
			t.Fatalf("prepare-libvirt failed: rc=%d stderr=%s", rc, errBuf.String())
		}
		if got := ReadVFCurrentType(h, vf0); got != 1517 {
			t.Fatalf("current_vgpu_type = %d, want 1517", got)
		}
		if len(h.pidWrites) != 0 {
			t.Fatalf("expected 0 placement_id writes when entry.Type != vf_types[vfIdx], got %v", h.pidWrites)
		}
	})

	t.Run("unchanged_type_preserves_existing_placement_id", func(t *testing.T) {
		// VF0 already holds 1521 with placement_id "0000": must not rewrite or fail.
		h, cfg := newMixedHost("1521", "0000", 1521)
		var out, errBuf bytes.Buffer
		rc := RunCommand(ctx, h, cfg, []string{"prepare-libvirt", "win11"}, &out, &errBuf)
		if rc != ExitOK {
			t.Fatalf("prepare-libvirt failed: rc=%d stderr=%s", rc, errBuf.String())
		}
		if len(h.pidWrites) != 0 {
			t.Fatalf("unchanged type with matching placement_id should not rewrite placement_id, got %v", h.pidWrites)
		}
	})
}

func TestAudit064_Audit11_P2_VMAttachRejectsNegativeType(t *testing.T) {
	ctx := context.Background()
	pf, _ := devices.ParsePF("0000:01:00.0")
	vf, _ := devices.ParseBDF("0000:01:00.4")

	domXML := `<domain type='kvm'>
  <name>win11</name>
  <os><type arch='x86_64' machine='pc-q35-8.2'>hvm</type></os>
  <devices></devices>
</domain>`

	h := sys.NewFakeHost()
	h.LookPaths["virsh"] = "/usr/bin/virsh"
	setupCardSysfs(h, pf.String(), "0x2783", []string{vf.String()})
	h.AddFile("/sys/bus/pci/devices/"+pf.String()+"/class", "0x030000\n")
	h.AddFile("/sys/bus/pci/devices/"+pf.String()+"/sriov_totalvfs", "4\n")
	h.AddFile("/sys/bus/pci/devices/"+vf.String()+"/nvidia/current_vgpu_type", "0\n")

	var mutations []string
	h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
		if name == "virsh" && len(args) > 0 {
			switch args[0] {
			case "dumpxml":
				return sys.ExecResult{Stdout: domXML}, nil
			case "domstate":
				return sys.ExecResult{Stdout: "shut off\n"}, nil
			case "list":
				return sys.ExecResult{Stdout: "win11\n"}, nil
			case "define":
				mutations = append(mutations, strings.Join(args, " "))
				return sys.ExecResult{}, nil
			}
		}
		return sys.ExecResult{}, nil
	}

	cfg := config.Default()
	cfg.BDFs = []devices.BDF{pf}
	cfg.GuestTools = false

	for _, argv := range [][]string{
		{"attach", "win11", "--vf", vf.String(), "--type", "-1"},
		{"attach", "win11", "--vf", vf.String(), "--type", "-42"},
		{"attach", "win11", "--print", "--vf", vf.String(), "--type", "-1"},
	} {
		mutations = nil
		var out, errBuf bytes.Buffer
		rc := RunCommand(ctx, h, cfg, argv, &out, &errBuf)
		if rc != ExitUsage {
			t.Fatalf("argv=%v rc=%d, want ExitUsage (%d); stdout=%q stderr=%q", argv, rc, ExitUsage, out.String(), errBuf.String())
		}
		if !strings.Contains(errBuf.String(), "--type must be a positive integer") {
			t.Fatalf("argv=%v stderr=%q, want '--type must be a positive integer'", argv, errBuf.String())
		}
		if len(mutations) != 0 {
			t.Fatalf("argv=%v mutated libvirt domain via virsh define: %v", argv, mutations)
		}
	}

	// Defensive LibvirtBackend.AttachVF check also rejects negative VGPU directly.
	b := NewLibvirtBackend(h)
	if _, err := b.AttachVF(ctx, "win11", AttachOpts{VF: vf, VGPU: -1}); err == nil {
		t.Fatal("LibvirtBackend.AttachVF with VGPU=-1 unexpectedly succeeded")
	}
	if len(mutations) != 0 {
		t.Fatalf("LibvirtBackend.AttachVF with VGPU=-1 mutated domain: %v", mutations)
	}
}

func TestAudit064_Audit11_P2_VMSubcommandsHelpExitsZero(t *testing.T) {
	ctx := context.Background()
	h := sys.NewFakeHost()
	cfg := config.Default()

	subcommands := []string{
		"list",
		"check",
		"attach",
		"detach",
		"iso",
		"types",
		"prepare-libvirt",
	}

	for _, sub := range subcommands {
		for _, helpFlag := range []string{"--help", "-h"} {
			t.Run(sub+"_"+helpFlag, func(t *testing.T) {
				var out, errBuf bytes.Buffer
				rc := RunCommand(ctx, h, cfg, []string{sub, helpFlag}, &out, &errBuf)
				if rc != ExitOK {
					t.Fatalf("vm %s %s rc=%d, want ExitOK (0); stdout=%q stderr=%q", sub, helpFlag, rc, out.String(), errBuf.String())
				}
				combined := out.String() + errBuf.String()
				if !strings.Contains(combined, "Usage of vm "+sub) {
					t.Fatalf("vm %s %s output missing usage banner: %q", sub, helpFlag, combined)
				}
			})
		}

		t.Run(sub+"_unknown_flag_still_exits_usage", func(t *testing.T) {
			var out, errBuf bytes.Buffer
			rc := RunCommand(ctx, h, cfg, []string{sub, "--no-such-flag"}, &out, &errBuf)
			if rc != ExitUsage {
				t.Fatalf("vm %s --no-such-flag rc=%d, want ExitUsage (%d)", sub, rc, ExitUsage)
			}
		})
	}
}

func TestAudit064_Audit12_P2_BuildGuestISOValidatesDriverFilenames(t *testing.T) {
	ctx := context.Background()

	newBaseHost := func() *sys.FakeHost {
		h := sys.NewFakeHost()
		h.LookPaths["xorriso"] = "/usr/bin/xorriso"
		h.AddFile("/src/guest-tools/README.txt", "guest tools\n")
		h.AddFile("/src/guest-tools/linux/install.sh", "#!/bin/sh\n")
		h.AddFile("/drivers/nvidia-grid.run", "renamed-linux")
		h.AddFile("/drivers/NVIDIA-Linux-x86_64-580.159.03-vgpu-kvm.run", "host-driver")
		h.AddFile("/drivers/582.53-win11.exe", "renamed-win-dash")
		h.AddFile("/drivers/582.53_win11.exe", "renamed-win-no-grid")
		h.AddFile("/drivers/nvidia-win.exe", "renamed-win-generic")
		h.AddFile("/drivers/NVIDIA-Linux-x86_64-580.159.03-grid.run", "valid-linux")
		h.AddFile("/drivers/582.53_grid_win10_win11_server2022_64bit_international.exe", "valid-win")
		return h
	}

	rejectCases := []struct {
		name    string
		argv    []string
		wantErr string
	}{
		{
			name:    "renamed_linux_run",
			argv:    []string{"iso", "--build", "--guest-tools-dir", "/src/guest-tools", "--linux-driver", "/drivers/nvidia-grid.run"},
			wantErr: "NVIDIA-Linux-x86_64-<version>-grid.run",
		},
		{
			name:    "host_kvm_run_passed_as_linux_guest",
			argv:    []string{"iso", "--build", "--guest-tools-dir", "/src/guest-tools", "--linux-driver", "/drivers/NVIDIA-Linux-x86_64-580.159.03-vgpu-kvm.run"},
			wantErr: "NVIDIA-Linux-x86_64-<version>-grid.run",
		},
		{
			name:    "windows_exe_passed_as_linux_guest",
			argv:    []string{"iso", "--build", "--guest-tools-dir", "/src/guest-tools", "--linux-driver", "/drivers/582.53_grid_win10_win11_server2022_64bit_international.exe"},
			wantErr: "NVIDIA-Linux-x86_64-<version>-grid.run",
		},
		{
			name:    "renamed_windows_dash",
			argv:    []string{"iso", "--build", "--guest-tools-dir", "/src/guest-tools", "--windows-driver", "/drivers/582.53-win11.exe"},
			wantErr: "<version>_grid_win*.exe",
		},
		{
			name:    "renamed_windows_missing_grid_win",
			argv:    []string{"iso", "--build", "--guest-tools-dir", "/src/guest-tools", "--windows-driver", "/drivers/582.53_win11.exe"},
			wantErr: "<version>_grid_win*.exe",
		},
		{
			name:    "renamed_windows_generic",
			argv:    []string{"iso", "--build", "--guest-tools-dir", "/src/guest-tools", "--windows-driver", "/drivers/nvidia-win.exe"},
			wantErr: "<version>_grid_win*.exe",
		},
	}

	for _, tc := range rejectCases {
		t.Run(tc.name, func(t *testing.T) {
			h := newBaseHost()
			xorrisoCalled := false
			h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
				if name == "xorriso" {
					xorrisoCalled = true
				}
				return sys.ExecResult{}, nil
			}
			var out, errBuf bytes.Buffer
			rc := RunCommand(ctx, h, config.Default(), tc.argv, &out, &errBuf)
			if rc != ExitUsage {
				t.Fatalf("rc=%d, want ExitUsage (%d); stdout=%q stderr=%q", rc, ExitUsage, out.String(), errBuf.String())
			}
			if !strings.Contains(errBuf.String(), tc.wantErr) {
				t.Fatalf("stderr=%q, want pattern hint %q", errBuf.String(), tc.wantErr)
			}
			if xorrisoCalled {
				t.Fatal("xorriso must not be invoked when driver filename is invalid")
			}
		})
	}

	t.Run("direct_BuildGuestISO_wraps_ErrInvalidDriverFilename", func(t *testing.T) {
		h := newBaseHost()
		_, err := BuildGuestISO(ctx, h, config.Default(), BuildISOOpts{
			GuestToolsDir: "/src/guest-tools",
			WindowsDriver: &GuestDriverFile{Path: "/drivers/582.53_win11.exe"},
		})
		if !errors.Is(err, ErrInvalidDriverFilename) {
			t.Fatalf("err=%v, want errors.Is(_, ErrInvalidDriverFilename)", err)
		}
	})

	t.Run("explicit_windows_version_normalizes_renamed_disc_filename", func(t *testing.T) {
		h := newBaseHost()
		var capturedArgs []string
		var capturedNVManifest string
		h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			capturedArgs = append([]string(nil), args...)
			var outPath string
			for i, a := range args {
				if a == "-o" && i+1 < len(args) {
					outPath = args[i+1]
				}
				if strings.HasPrefix(a, "nvidia/MANIFEST=") {
					if b, err := h.ReadFile(strings.TrimPrefix(a, "nvidia/MANIFEST=")); err == nil {
						capturedNVManifest = string(b)
					}
				}
			}
			if outPath != "" {
				h.AddFile(outPath, "ISO9660-DATA")
			}
			return sys.ExecResult{}, nil
		}
		_, err := BuildGuestISO(ctx, h, config.Default(), BuildISOOpts{
			GuestToolsDir: "/src/guest-tools",
			WindowsDriver: &GuestDriverFile{Path: "/drivers/582.53_win11.exe", Version: "582.53"},
		})
		if err != nil {
			t.Fatalf("BuildGuestISO with explicit Windows version failed: %v", err)
		}
		joined := strings.Join(capturedArgs, " ")
		wantGraft := "nvidia/windows/582.53_grid_win64.exe=/drivers/582.53_win11.exe"
		if !strings.Contains(joined, wantGraft) {
			t.Fatalf("expected normalized Windows graft %q, got args: %s", wantGraft, joined)
		}
		if !strings.Contains(capturedNVManifest, "windows\t582.53\t") {
			t.Fatalf("expected windows\\t582.53\\t in nvidia/MANIFEST, got %q", capturedNVManifest)
		}
	})
}
