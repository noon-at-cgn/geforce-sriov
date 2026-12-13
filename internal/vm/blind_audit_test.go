// SPDX-License-Identifier: MIT

package vm

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/noon-at-cgn/geforce-sriov/internal/config"
	"github.com/noon-at-cgn/geforce-sriov/internal/devices"
	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
)

func TestBlindAudit_P1_2_ParseQMListNamelessRunningVM(t *testing.T) {
	out := strings.Join([]string{
		"      VMID NAME                 STATUS     MEM(MB)    BOOTDISK(GB) PID",
		"       100                      running    8192              64.00 12345",
		"       101                      stopped    4096              32.00 0",
		"       102                      stopped    4096              32.00",
		"       103                      paused     4096              32.00 22222",
		"       104 running              stopped    4096              32.00 0",
		"       105 win11                running    8192              64.00 33333",
	}, "\n")

	rows := parseQMList(out)
	if len(rows) != 6 {
		t.Fatalf("expected 6 rows, got %d: %+v", len(rows), rows)
	}
	want := []qmListRow{
		{id: "100", name: "", running: true},
		{id: "101", name: "", running: false},
		{id: "102", name: "", running: false},
		{id: "103", name: "", running: true},
		{id: "104", name: "running", running: false},
		{id: "105", name: "win11", running: true},
	}
	for i, w := range want {
		if rows[i] != w {
			t.Errorf("row %d: got %+v, want %+v", i, rows[i], w)
		}
	}

	// End-to-end: nameless running VM holding VF must still trigger hard refusal in CheckVFAttachPolicy.
	h := sys.NewFakeHost()
	h.LookPaths["qm"] = "/usr/sbin/qm"
	vf := mustBDF(t, "0000:01:00.4")
	h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
		if name == "qm" && len(args) >= 1 {
			switch args[0] {
			case "list":
				return sys.ExecResult{Stdout: "VMID NAME STATUS MEM(MB) BOOTDISK(GB) PID\n100 running 8192 64.00 12345\n101 target stopped 4096 32.00 0\n"}, nil
			case "config":
				if len(args) >= 2 && args[1] == "100" {
					return sys.ExecResult{Stdout: "machine: q35\nhostpci0: 0000:01:00.4,pcie=1,mdev=nvidia-1519\n"}, nil
				}
				return sys.ExecResult{Stdout: "name: target\nmachine: q35\n"}, nil
			}
		}
		return sys.ExecResult{ExitCode: 1}, nil
	}

	b := NewProxmoxBackend(h)
	vms, err := b.ListVMs(context.Background())
	if err != nil {
		t.Fatalf("ListVMs failed: %v", err)
	}
	if len(vms) != 2 || vms[0].ID != "100" || vms[0].Name != "" || !vms[0].Running {
		t.Fatalf("expected nameless running VM 100, got %+v", vms)
	}

	target, err := b.GetVM(context.Background(), "101")
	if err != nil {
		t.Fatalf("GetVM(101) failed: %v", err)
	}
	card := CardVFs{PF: mustBDF(t, "0000:01:00.0"), VFs: []devices.BDF{vf}}
	_, err = CheckVFAttachPolicy(target, vms, card, vf)
	if err == nil || !strings.Contains(err.Error(), "currently in use by running VM '100'") {
		t.Fatalf("expected running-VM hard refusal for nameless VM 100, got %v", err)
	}
}

func TestBlindAudit_P1_3_LibvirtNonFileCDROMSources(t *testing.T) {
	ctx := context.Background()

	xmlDoc := `<domain type='kvm'>
  <name>pool-vm</name>
  <os><type machine='pc-q35-9.0'>hvm</type></os>
  <devices>
    <disk type='volume' device='cdrom'>
      <source pool='isos' volume='virtio-win.iso'/>
      <target dev='sda' bus='sata'/>
    </disk>
    <disk type='block' device='cdrom'>
      <source dev='/dev/sr0'/>
      <target dev='sdb' bus='sata'/>
    </disk>
    <disk type='network' device='cdrom'>
      <source protocol='http' name='/isos/ubuntu.iso'/>
      <target dev='sdc' bus='sata'/>
    </disk>
  </devices>
</domain>`

	detail, err := ParseLibvirtDomainXML("pool-vm", xmlDoc)
	if err != nil {
		t.Fatalf("ParseLibvirtDomainXML failed: %v", err)
	}
	if len(detail.Drives) != 3 {
		t.Fatalf("expected 3 drives, got %d", len(detail.Drives))
	}
	for _, d := range detail.Drives {
		if !d.IsCDROM {
			t.Errorf("drive %s: expected IsCDROM=true", d.Slot)
		}
		if d.IsEmpty {
			t.Errorf("drive %s (%s): non-file CD-ROM was falsely marked IsEmpty=true", d.Slot, d.Value)
		}
		if d.HoldsGuestTools {
			t.Errorf("drive %s (%s): non-guest-tools CD-ROM falsely marked HoldsGuestTools=true", d.Slot, d.Value)
		}
	}

	// AttachISO must NOT try to change-media --insert on any occupied volume/block/network drive;
	// it must attach a new drive on the next free Q35 SATA slot (sdd).
	h := sys.NewFakeHost()
	h.LookPaths["virsh"] = "/usr/bin/virsh"
	var gotSub string
	var gotArgs []string
	h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
		if name == "virsh" {
			sub := stripVirshConnect(t, args)
			switch sub[0] {
			case "dumpxml":
				return sys.ExecResult{Stdout: xmlDoc}, nil
			case "domstate":
				return sys.ExecResult{Stdout: "shut off\n"}, nil
			case "attach-disk", "change-media":
				gotSub = sub[0]
				gotArgs = append([]string(nil), sub...)
				return sys.ExecResult{}, nil
			}
		}
		return sys.ExecResult{}, nil
	}
	b := NewLibvirtBackend(h)
	res, err := b.AttachISO(ctx, "pool-vm", DefaultGuestISOPath)
	if err != nil {
		t.Fatalf("AttachISO failed: %v", err)
	}
	if gotSub != "attach-disk" || res.Slot != "sdd" {
		t.Fatalf("expected attach-disk on free slot sdd, got %s %v (slot=%s)", gotSub, gotArgs, res.Slot)
	}

	// Volume-backed and network-backed guest-tools ISOs must be recognized by IsGuestToolsISO.
	gtVolXML := `<domain type='kvm'>
  <name>vol-gt</name>
  <devices>
    <disk type='volume' device='cdrom'>
      <source pool='isos' volume='geforce-sriov-guest-tools-0.6.4.iso'/>
      <target dev='sda' bus='sata'/>
    </disk>
  </devices>
</domain>`
	dVol, err := ParseLibvirtDomainXML("vol-gt", gtVolXML)
	if err != nil || !dVol.ISOAttached || dVol.ISOSlot != "sda" || !dVol.Drives[0].HoldsGuestTools || dVol.Drives[0].IsEmpty {
		t.Fatalf("volume guest-tools ISO not recognized: err=%v detail=%+v", err, dVol)
	}

	gtNetXML := `<domain type='kvm'>
  <name>net-gt</name>
  <devices>
    <disk type='network' device='cdrom'>
      <source protocol='http' name='/isos/geforce-sriov-guest-tools.iso'/>
      <target dev='sdb' bus='sata'/>
    </disk>
  </devices>
</domain>`
	dNet, err := ParseLibvirtDomainXML("net-gt", gtNetXML)
	if err != nil || !dNet.ISOAttached || dNet.ISOSlot != "sdb" || !dNet.Drives[0].HoldsGuestTools || dNet.Drives[0].IsEmpty {
		t.Fatalf("network guest-tools ISO not recognized: err=%v detail=%+v", err, dNet)
	}
}

func TestBlindAudit_P2_1_LibvirtInactiveXMLISOAttachAndDetach(t *testing.T) {
	ctx := context.Background()

	liveXML := `<domain type='kvm'>
  <name>run-vm</name>
  <os><type machine='pc-q35-9.0'>hvm</type></os>
  <devices>
    <disk type='file' device='disk'><source file='/var/lib/libvirt/images/disk.qcow2'/><target dev='vda' bus='virtio'/></disk>
  </devices>
</domain>`
	inactiveXML := `<domain type='kvm'>
  <name>run-vm</name>
  <os><type machine='pc-q35-9.0'>hvm</type></os>
  <devices>
    <disk type='file' device='disk'><source file='/var/lib/libvirt/images/disk.qcow2'/><target dev='vda' bus='virtio'/></disk>
    <disk type='file' device='cdrom'><source file='/var/lib/libvirt/images/geforce-sriov-guest-tools.iso'/><target dev='sda' bus='sata'/></disk>
  </devices>
</domain>`

	t.Run("rerun-attach-sees-inactive-config-cdrom", func(t *testing.T) {
		h := sys.NewFakeHost()
		h.LookPaths["virsh"] = "/usr/bin/virsh"
		var mutated bool
		h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			if name == "virsh" {
				sub := stripVirshConnect(t, args)
				switch sub[0] {
				case "domstate":
					return sys.ExecResult{Stdout: "running\n"}, nil
				case "dumpxml":
					if len(sub) >= 2 && sub[1] == "--inactive" {
						return sys.ExecResult{Stdout: inactiveXML}, nil
					}
					return sys.ExecResult{Stdout: liveXML}, nil
				case "attach-disk", "change-media":
					mutated = true
					return sys.ExecResult{}, nil
				}
			}
			return sys.ExecResult{}, nil
		}
		b := NewLibvirtBackend(h)
		res, err := b.AttachISO(ctx, "run-vm", "/var/lib/libvirt/images/geforce-sriov-guest-tools.iso")
		if err != nil {
			t.Fatalf("AttachISO rerun failed: %v", err)
		}
		if res.Changed || res.Slot != "sda" || mutated {
			t.Fatalf("expected idempotent no-op on persistent sda, got res=%+v mutated=%v", res, mutated)
		}
	})

	t.Run("update-and-detach-config-only-cdrom-omits-live-and-backs-up-inactive", func(t *testing.T) {
		h := sys.NewFakeHost()
		h.LookPaths["virsh"] = "/usr/bin/virsh"
		var calls [][]string
		h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			if name == "virsh" {
				sub := stripVirshConnect(t, args)
				switch sub[0] {
				case "list":
					return sys.ExecResult{Stdout: "run-vm\n"}, nil
				case "domstate":
					return sys.ExecResult{Stdout: "running\n"}, nil
				case "dumpxml":
					if len(sub) >= 2 && sub[1] == "--inactive" {
						return sys.ExecResult{Stdout: inactiveXML}, nil
					}
					return sys.ExecResult{Stdout: liveXML}, nil
				case "change-media":
					calls = append(calls, append([]string(nil), sub...))
					return sys.ExecResult{}, nil
				}
			}
			return sys.ExecResult{}, nil
		}
		b := NewLibvirtBackend(h)

		// Updating to a new path on a config-only drive must NOT pass --live.
		updRes, err := b.AttachISO(ctx, "run-vm", "/mnt/isos/geforce-sriov-guest-tools-new.iso")
		if err != nil {
			t.Fatalf("AttachISO update failed: %v", err)
		}
		if !updRes.Changed || updRes.Slot != "sda" {
			t.Fatalf("unexpected update result: %+v", updRes)
		}
		if len(calls) != 1 {
			t.Fatalf("expected 1 change-media call, got %v", calls)
		}
		joinedUpd := strings.Join(calls[0], " ")
		if strings.Contains(joinedUpd, "--live") || !strings.Contains(joinedUpd, "--config") || !strings.Contains(joinedUpd, "--update") {
			t.Fatalf("expected --update --config without --live, got %q", joinedUpd)
		}
		// Backup must contain the persistent (inactive) XML.
		bdata, err := h.ReadFile(updRes.BackupPath)
		if err != nil || !strings.Contains(string(bdata), "geforce-sriov-guest-tools.iso") {
			t.Fatalf("backup did not capture inactive XML: err=%v data=%q", err, string(bdata))
		}

		// EjectAllGuestToolsISOs must discover the persistent ISO on the running VM and eject without --live.
		calls = nil
		n, errs := EjectAllGuestToolsISOs(ctx, b)
		if n != 1 || len(errs) != 0 {
			t.Fatalf("EjectAllGuestToolsISOs: n=%d errs=%v", n, errs)
		}
		if len(calls) != 1 {
			t.Fatalf("expected 1 eject call, got %v", calls)
		}
		joinedEj := strings.Join(calls[0], " ")
		if strings.Contains(joinedEj, "--live") || !strings.Contains(joinedEj, "--config") || !strings.Contains(joinedEj, "--eject") {
			t.Fatalf("expected --eject --config without --live for config-only drive, got %q", joinedEj)
		}
	})

	t.Run("live-and-persistent-cdrom-keeps-live-flag", func(t *testing.T) {
		h := sys.NewFakeHost()
		h.LookPaths["virsh"] = "/usr/bin/virsh"
		var calls [][]string
		h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			if name == "virsh" {
				sub := stripVirshConnect(t, args)
				switch sub[0] {
				case "domstate":
					return sys.ExecResult{Stdout: "running\n"}, nil
				case "dumpxml":
					return sys.ExecResult{Stdout: inactiveXML}, nil
				case "change-media":
					calls = append(calls, append([]string(nil), sub...))
					return sys.ExecResult{}, nil
				}
			}
			return sys.ExecResult{}, nil
		}
		b := NewLibvirtBackend(h)
		if _, err := b.DetachISO(ctx, "run-vm"); err != nil {
			t.Fatalf("DetachISO failed: %v", err)
		}
		if len(calls) != 1 {
			t.Fatalf("expected 1 eject call, got %v", calls)
		}
		joined := strings.Join(calls[0], " ")
		if !strings.Contains(joined, "--live") || !strings.Contains(joined, "--config") {
			t.Fatalf("expected both --live and --config when drive exists in live XML, got %q", joined)
		}
	})
}

func TestBlindAudit_P2_2_VMCheckSkipsCrossVMConflictForZeroBDF(t *testing.T) {
	ctx := context.Background()
	h := sys.NewFakeHost()
	h.HostName = "pve"
	h.LookPaths["qm"] = "/usr/sbin/qm"

	pf := mustBDF(t, "0000:01:00.0")
	h.AddFile("/sys/bus/pci/devices/0000:01:00.0/vendor", "0x10de\n")
	h.AddFile("/sys/bus/pci/devices/0000:01:00.0/device", "0x2783\n")
	h.AddFile("/sys/bus/pci/devices/0000:01:00.0/sriov_totalvfs", "16\n")
	h.AddFile("/sys/bus/pci/devices/0000:01:00.0/sriov_numvfs", "0\n")
	// Neither mapping resolves on this node, so both VMs carry a zero BDF attachment.
	h.AddFile("/etc/pve/mapping/pci.cfg", "pci: vgpu-other-node\n\tmap node=other,path=0000:01:00.4,id=10de:2783\npci: nvme-other-node\n\tmap node=other,path=0000:05:00.0,id=144d:a80a\n")

	h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
		if name == "qm" && len(args) >= 1 {
			switch args[0] {
			case "list":
				return sys.ExecResult{Stdout: "VMID NAME STATUS MEM(MB) BOOTDISK(GB) PID\n101 target-vm stopped 8192 64.00 0\n102 nvme-running running 8192 64.00 12345\n"}, nil
			case "config":
				if len(args) >= 2 && args[1] == "101" {
					return sys.ExecResult{Stdout: "name: target-vm\nmachine: q35\nhostpci0: mapping=vgpu-other-node,pcie=1,mdev=nvidia-1519\n"}, nil
				}
				return sys.ExecResult{Stdout: "name: nvme-running\nmachine: q35\nhostpci0: mapping=nvme-other-node,pcie=1\n"}, nil
			}
		}
		return sys.ExecResult{ExitCode: 1}, nil
	}

	cfg := config.Config{BDFs: []devices.BDF{pf}}
	var out, errBuf bytes.Buffer
	rc := RunCommand(ctx, h, cfg, []string{"check", "101"}, &out, &errBuf)
	combined := out.String() + errBuf.String()
	if strings.Contains(combined, "0000:00:00.0") {
		t.Fatalf("vm check emitted false zero-BDF conflict (rc=%d):\n%s", rc, combined)
	}
	if strings.Contains(combined, "currently held by running VM '102'") {
		t.Fatalf("vm check emitted false cross-VM conflict against unrelated VM 102:\n%s", combined)
	}
}
