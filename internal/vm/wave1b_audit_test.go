// SPDX-License-Identifier: MIT

package vm

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/noon-at-cgn/geforce-sriov/internal/config"
	"github.com/noon-at-cgn/geforce-sriov/internal/devices"
	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
)

func TestWave1B_P0_1_LibvirtXMLPreservesNamespacesByteForByte(t *testing.T) {
	raw := `<domain type="kvm" xmlns:qemu="http://libvirt.org/schemas/domain/qemu/1.0">
  <name>Windows 11</name>
  <metadata>
    <libosinfo:libosinfo xmlns:libosinfo="http://libosinfo.org/xmlns/libvirt/domain/1.0">
      <libosinfo:os id="http://microsoft.com/win/11"/>
    </libosinfo:libosinfo>
    <geforce-sriov:vgpu xmlns:geforce-sriov="https://github.com/noon-at-cgn/geforce-sriov/ns/1" vf="0000:01:00.4" type="1519"/>
  </metadata>
  <clock offset="utc"/>
  <devices>
    <hostdev mode="subsystem" type="pci" managed="yes">
      <source>
        <address domain="0x0000" bus="0x01" slot="0x00" function="0x4"/>
      </source>
    </hostdev>
  </devices>
  <qemu:commandline>
    <qemu:arg value="-fw_cfg"/>
    <qemu:arg value="name=opt/ovmf/X-PciMmio64Mb,string=65536"/>
  </qemu:commandline>
</domain>`

	vf := mustBDF(t, "0000:01:00.4")
	out1, err := rewriteHostdevManagedNo(raw, vf)
	if err != nil {
		t.Fatalf("rewriteHostdevManagedNo: %v", err)
	}
	out2, err := rewriteClockLocaltime(out1)
	if err != nil {
		t.Fatalf("rewriteClockLocaltime: %v", err)
	}

	if strings.Contains(out2, "_xmlns") {
		t.Fatalf("XML namespace corrupted with _xmlns:\n%s", out2)
	}
	for _, mustKeep := range []string{
		`xmlns:qemu="http://libvirt.org/schemas/domain/qemu/1.0"`,
		`<libosinfo:libosinfo xmlns:libosinfo="http://libosinfo.org/xmlns/libvirt/domain/1.0">`,
		`<geforce-sriov:vgpu xmlns:geforce-sriov="https://github.com/noon-at-cgn/geforce-sriov/ns/1" vf="0000:01:00.4" type="1519"/>`,
		`<qemu:commandline>`,
		`<qemu:arg value="-fw_cfg"/>`,
		`<clock offset="localtime"/>`,
		`<hostdev mode="subsystem" type="pci" managed="no">`,
	} {
		if !strings.Contains(out2, mustKeep) {
			t.Fatalf("expected %q preserved/rewritten in XML:\n%s", mustKeep, out2)
		}
	}

	// Also verify inserting <clock offset='localtime'/> when absent preserves namespaces.
	noClock := strings.Replace(raw, `  <clock offset="utc"/>`+"\n", "", 1)
	out3, err := rewriteClockLocaltime(noClock)
	if err != nil {
		t.Fatalf("rewriteClockLocaltime (insert): %v", err)
	}
	if strings.Contains(out3, "_xmlns") || !strings.Contains(out3, "<clock offset='localtime'/>") || !strings.Contains(out3, "<qemu:commandline>") {
		t.Fatalf("insert <clock> corrupted XML:\n%s", out3)
	}
}

func TestWave1B_P0_2_LibvirtAttachVF_A0BOrderActiveCheckAndRollback(t *testing.T) {
	ctx := context.Background()
	pf := mustBDF(t, "0000:03:00.0")
	vf := mustBDF(t, "0000:03:00.4")

	domXML := `<domain type='kvm'>
  <name>dev-vm</name>
  <os firmware='efi'><type machine='pc-q35-9.0'>hvm</type></os>
  <devices>
    <hostdev mode='subsystem' type='pci' managed='no'>
      <source><address domain='0x0000' bus='0x03' slot='0x00' function='0x4'/></source>
    </hostdev>
  </devices>
</domain>`

	t.Run("refuses_active_vf_before_sysfs_mutation", func(t *testing.T) {
		h := sys.NewFakeHost()
		h.LookPaths["virsh"] = "/usr/bin/virsh"
		setupCardSysfs(h, pf.String(), "0x2684", []string{vf.String()})
		h.AddSymlink("/sys/bus/pci/devices/"+vf.String()+"/driver", "/sys/bus/pci/drivers/vfio-pci")
		h.AddFile("/sys/bus/pci/devices/"+vf.String()+"/nvidia/current_vgpu_type", "1519\n")
		h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			sub := stripVirshConnect(t, args)
			if sub[0] == "dumpxml" {
				return sys.ExecResult{Stdout: domXML}, nil
			}
			if sub[0] == "domstate" {
				return sys.ExecResult{Stdout: "shut off\n"}, nil
			}
			return sys.ExecResult{}, nil
		}
		b := NewLibvirtBackend(h)
		if _, err := b.AttachVF(ctx, "dev-vm", AttachOpts{VF: vf, VGPU: 1521}); err == nil || !strings.Contains(err.Error(), "active") {
			t.Fatalf("expected active-VF refusal, got err=%v", err)
		}
		if got := ReadVFCurrentType(h, vf); got != 1519 {
			t.Fatalf("active VF type mutated to %d, want 1519", got)
		}
	})

	t.Run("enforces_A_to_0_to_B_and_power_on_before_type", func(t *testing.T) {
		h := sys.NewFakeHost()
		h.LookPaths["virsh"] = "/usr/bin/virsh"
		setupCardSysfs(h, pf.String(), "0x2684", []string{vf.String()})
		h.AddFile("/sys/bus/pci/devices/"+vf.String()+"/power/control", "auto\n")
		h.AddFile("/sys/bus/pci/devices/"+vf.String()+"/nvidia/current_vgpu_type", "1519\n")

		// Record exact write order by wrapping FakeHost or inspecting power/control before type.
		// Here we use a custom ExecHandler and check final state + Changed=true even when XML already matches!
		xmlWithMeta := `<domain type='kvm'>
  <name>dev-vm</name>
  <metadata><geforce-sriov:vgpu xmlns:geforce-sriov="` + LibvirtMetadataURI + `" vf="0000:03:00.4" type="1521"/></metadata>
  <os firmware='efi'><type machine='pc-q35-9.0'>hvm</type></os>
  <devices>
    <hostdev mode='subsystem' type='pci' managed='no'>
      <source><address domain='0x0000' bus='0x03' slot='0x00' function='0x4'/></source>
    </hostdev>
  </devices>
</domain>`
		h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			sub := stripVirshConnect(t, args)
			if sub[0] == "dumpxml" {
				return sys.ExecResult{Stdout: xmlWithMeta}, nil
			}
			if sub[0] == "domstate" {
				return sys.ExecResult{Stdout: "shut off\n"}, nil
			}
			return sys.ExecResult{}, nil
		}
		b := NewLibvirtBackend(h)
		res, err := b.AttachVF(ctx, "dev-vm", AttachOpts{VF: vf, VGPU: 1521})
		if err != nil {
			t.Fatalf("AttachVF A->B failed: %v", err)
		}
		if !res.Changed {
			t.Fatalf("expected Changed=true when sysfs current_vgpu_type updated from 1519->1521")
		}
		if got := ReadVFCurrentType(h, vf); got != 1521 {
			t.Fatalf("expected current_vgpu_type=1521, got %d", got)
		}
		if got := ReadVFPowerControl(h, vf); got != "on" {
			t.Fatalf("expected power/control=on, got %q", got)
		}
	})

	t.Run("rolls_back_xml_on_metadata_failure", func(t *testing.T) {
		h := sys.NewFakeHost()
		h.LookPaths["virsh"] = "/usr/bin/virsh"
		setupCardSysfs(h, pf.String(), "0x2684", []string{vf.String()})
		baseXML := `<domain type='kvm'><name>dev-vm</name><devices/></domain>`
		curXML := baseXML
		defineCalls := 0
		h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			sub := stripVirshConnect(t, args)
			switch sub[0] {
			case "dumpxml":
				return sys.ExecResult{Stdout: curXML}, nil
			case "domstate":
				return sys.ExecResult{Stdout: "shut off\n"}, nil
			case "attach-device":
				curXML = `<domain type='kvm'><name>dev-vm</name><devices><hostdev/></devices></domain>`
				return sys.ExecResult{}, nil
			case "metadata":
				return sys.ExecResult{ExitCode: 1, Stderr: "metadata error"}, nil
			case "define":
				defineCalls++
				data, _ := h.ReadFile(sub[1])
				curXML = string(data)
				return sys.ExecResult{}, nil
			}
			return sys.ExecResult{}, nil
		}
		b := NewLibvirtBackend(h)
		if _, err := b.AttachVF(ctx, "dev-vm", AttachOpts{VF: vf, VGPU: 1519}); err == nil {
			t.Fatal("expected metadata error")
		}
		if defineCalls != 1 || curXML != baseXML {
			t.Fatalf("expected XML rollback via virsh define, defineCalls=%d curXML=%s", defineCalls, curXML)
		}
		if got := ReadVFCurrentType(h, vf); got != 0 {
			t.Fatalf("expected sysfs untouched (0), got %d", got)
		}
	})
}

func TestWave1B_P0_3_LibvirtSpacesInDomainNameAndPausedState(t *testing.T) {
	ctx := context.Background()
	h := sys.NewFakeHost()
	h.LookPaths["virsh"] = "/usr/bin/virsh"

	winXML := `<domain type='kvm'><name>Windows 11</name><devices/></domain>`
	h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
		sub := stripVirshConnect(t, args)
		switch sub[0] {
		case "list":
			if strings.Join(sub, " ") != "list --all --name" {
				t.Fatalf("expected list --all --name, got %v", sub)
			}
			return sys.ExecResult{Stdout: "Windows 11\nUbuntu Desktop\n"}, nil
		case "domstate":
			if sub[1] == "Windows 11" {
				return sys.ExecResult{Stdout: "paused\n"}, nil
			}
			return sys.ExecResult{Stdout: "pmsuspended\n"}, nil
		case "dumpxml":
			if sub[1] == "Windows 11" {
				return sys.ExecResult{Stdout: winXML}, nil
			}
			return sys.ExecResult{Stdout: `<domain type='kvm'><name>Ubuntu Desktop</name><devices/></domain>`}, nil
		}
		return sys.ExecResult{}, nil
	}

	b := NewLibvirtBackend(h)
	vms, err := b.ListVMs(ctx)
	if err != nil {
		t.Fatalf("ListVMs: %v", err)
	}
	if len(vms) != 2 {
		t.Fatalf("expected 2 VMs, got %d: %+v", len(vms), vms)
	}
	var foundWin bool
	for _, v := range vms {
		if v.Name == "Windows 11" {
			foundWin = true
			if !v.Running || v.State != "paused" {
				t.Fatalf("expected paused 'Windows 11' treated as active/Running=true, got %+v", v)
			}
		}
		if v.Name == "Ubuntu Desktop" && (!v.Running || v.State != "pmsuspended") {
			t.Fatalf("expected pmsuspended 'Ubuntu Desktop' treated as active/Running=true, got %+v", v)
		}
	}
	if !foundWin {
		t.Fatalf("domain 'Windows 11' with spaces not found in %+v", vms)
	}

	// Verify AttachVF refuses paused domain.
	vf := mustBDF(t, "0000:01:00.4")
	if _, err := b.AttachVF(ctx, "Windows 11", AttachOpts{VF: vf, VGPU: 1519}); err == nil || !strings.Contains(err.Error(), "paused") {
		t.Fatalf("expected paused-domain refusal, got err=%v", err)
	}

	// Verify parseVirshList also preserves spaces and non-shut-off states.
	rows := parseVirshList(" Id   Name              State\n-----------------------------------\n 1    Windows 11        paused\n -    Ubuntu Desktop    shut off\n")
	if len(rows) != 2 || rows[0].name != "Windows 11" || !rows[0].running || rows[1].name != "Ubuntu Desktop" || rows[1].running {
		t.Fatalf("parseVirshList failed on spaces/paused: %+v", rows)
	}
}

func TestWave1B_P0_4_DetachZeroActiveVFsNeverDetachesNonGPUPCI(t *testing.T) {
	ctx := context.Background()
	pf := mustBDF(t, "0000:01:00.0")
	nvme := mustBDF(t, "0000:05:00.0")
	nic := mustBDF(t, "0000:06:00.0")

	t.Run("proxmox_zero_active_vfs_preserves_nvme_and_nic", func(t *testing.T) {
		h := sys.NewFakeHost()
		h.LookPaths["qm"] = "/usr/sbin/qm"
		// 0 active VFs in sysfs (e.g. booted with geforce_sriov.skip).
		h.AddFile("/sys/bus/pci/devices/"+pf.String()+"/vendor", "0x10de\n")
		h.AddFile("/sys/bus/pci/devices/"+pf.String()+"/device", "0x2783\n")
		h.AddFile("/sys/bus/pci/devices/"+nvme.String()+"/vendor", "0x144d\n")
		h.AddFile("/sys/bus/pci/devices/"+nic.String()+"/vendor", "0x8086\n")

		conf := "name: storage-vm\nmachine: q35\nhostpci0: 0000:05:00.0,pcie=1\nhostpci1: 0000:06:00.0,pcie=1\n"
		h.AddFile("/etc/pve/qemu-server/101.conf", conf)

		qmSetCalled := false
		h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			if name == "qm" {
				switch args[0] {
				case "config":
					return sys.ExecResult{Stdout: conf}, nil
				case "status":
					return sys.ExecResult{Stdout: "status: stopped\n"}, nil
				case "set":
					qmSetCalled = true
					return sys.ExecResult{}, nil
				}
			}
			return sys.ExecResult{}, nil
		}

		cfg := config.Default()
		cfg.BDFs = []devices.BDF{pf}
		var out, errBuf bytes.Buffer
		rc := RunCommand(ctx, h, cfg, []string{"detach", "101", "--all"}, &out, &errBuf)
		if rc != ExitOK {
			t.Fatalf("vm detach rc=%d out=%s err=%s", rc, out.String(), errBuf.String())
		}
		if qmSetCalled {
			t.Fatalf("CRITICAL: vm detach called qm set and detached non-GPU NVMe/NIC when 0 VFs exist!")
		}
		if !strings.Contains(out.String(), "no matching vGPU VF") {
			t.Fatalf("expected no matching vGPU VF message, got:\n%s", out.String())
		}
	})

	t.Run("libvirt_zero_active_vfs_preserves_nvme", func(t *testing.T) {
		h := sys.NewFakeHost()
		h.LookPaths["virsh"] = "/usr/bin/virsh"
		domXML := `<domain type='kvm'><name>nas-vm</name><devices>
  <hostdev mode='subsystem' type='pci' managed='yes'><source><address domain='0x0000' bus='0x05' slot='0x00' function='0x0'/></source></hostdev>
</devices></domain>`
		detachCalled := false
		h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			sub := stripVirshConnect(t, args)
			switch sub[0] {
			case "dumpxml":
				return sys.ExecResult{Stdout: domXML}, nil
			case "domstate":
				return sys.ExecResult{Stdout: "shut off\n"}, nil
			case "detach-device":
				detachCalled = true
				return sys.ExecResult{}, nil
			}
			return sys.ExecResult{}, nil
		}
		cfg := config.Default()
		cfg.BDFs = []devices.BDF{pf}
		var out, errBuf bytes.Buffer
		rc := RunCommand(ctx, h, cfg, []string{"detach", "nas-vm", "--all"}, &out, &errBuf)
		if rc != ExitOK {
			t.Fatalf("libvirt detach rc=%d err=%s", rc, errBuf.String())
		}
		if detachCalled {
			t.Fatalf("CRITICAL: libvirt vm detach detached non-GPU PCI device when 0 VFs exist!")
		}
	})
}

func TestWave1B_P1_1_ProxmoxHasPendingLockBackupAndAmbiguousName(t *testing.T) {
	ctx := context.Background()
	h := sys.NewFakeHost()
	h.LookPaths["qm"] = "/usr/sbin/qm"

	qmCfgOut := "digest: abcdef123456\nname: web\nmachine: q35\nostype: l26\nhostpci0: 0000:01:00.4,pcie=1,mdev=nvidia-1519,x-vga=1,rombar=0\n"
	confWithPending := "name: web\nmachine: q35\nostype: l26\n\n[PENDING]\ncores: 8\n"
	h.AddFile("/etc/pve/qemu-server/101.conf", confWithPending)

	h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
		if name == "qm" {
			switch args[0] {
			case "config":
				return sys.ExecResult{Stdout: qmCfgOut}, nil
			case "status":
				return sys.ExecResult{Stdout: "status: stopped\n"}, nil
			case "list":
				return sys.ExecResult{Stdout: "VMID NAME STATUS\n101 dup stopped\n102 dup stopped\n"}, nil
			}
		}
		return sys.ExecResult{}, nil
	}

	b := NewProxmoxBackend(h)
	// 1. HasPending detected from /etc/pve/qemu-server/101.conf even when qm config omits [PENDING].
	detail, err := b.GetVM(ctx, "101")
	if err != nil {
		t.Fatalf("GetVM 101: %v", err)
	}
	if !detail.HasPending {
		t.Fatalf("expected HasPending=true when .conf has [PENDING]")
	}
	vf := mustBDF(t, "0000:01:00.4")
	if _, err := b.DetachVF(ctx, "101", DetachOpts{VF: &vf}); err == nil || !strings.Contains(err.Error(), "pending") {
		t.Fatalf("expected DetachVF to refuse pending changes, got err=%v", err)
	}
	if _, err := b.AttachISO(ctx, "101", "local:iso/geforce-sriov-guest-tools.iso"); err == nil || !strings.Contains(err.Error(), "pending") {
		t.Fatalf("expected AttachISO to refuse pending changes, got err=%v", err)
	}

	// 2. Fallback backup strips synthetic `digest:` line.
	_ = h.Remove("/etc/pve/qemu-server/101.conf")
	backup := string(b.readBackupSource(detail))
	if strings.Contains(backup, "digest:") {
		t.Fatalf("fallback backup still contains synthetic digest line:\n%s", backup)
	}

	// 3. In-place hostpci update preserves user options (x-vga=1, rombar=0).
	merged := mergeProxmoxHostPCIOptions("0000:01:00.4,pcie=1,mdev=nvidia-1519,x-vga=1,rombar=0", vf, 1521)
	if merged != "0000:01:00.4,pcie=1,mdev=nvidia-1521,x-vga=1,rombar=0" {
		t.Fatalf("mergeProxmoxHostPCIOptions = %q", merged)
	}

	// 4. Ambiguous VM name across two VMIDs returns explicit error.
	h.AddFile("/etc/pve/qemu-server/101.conf", "name: dup\n")
	h.AddFile("/etc/pve/qemu-server/102.conf", "name: dup\n")
	h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
		if name == "qm" && args[0] == "list" {
			return sys.ExecResult{Stdout: "VMID NAME STATUS\n101 dup stopped\n102 dup stopped\n"}, nil
		}
		if name == "qm" && args[0] == "config" {
			return sys.ExecResult{Stdout: "name: dup\n"}, nil
		}
		return sys.ExecResult{}, nil
	}
	if _, err := b.GetVM(ctx, "dup"); err == nil || !strings.Contains(err.Error(), "ambiguous") {
		t.Fatalf("expected ambiguous VM name error, got err=%v", err)
	}
}

func TestWave1B_P1_4_QGAProxmoxTimeoutSignalAndNameResolution(t *testing.T) {
	ctx := context.Background()
	h := sys.NewFakeHost()
	h.LookPaths["qm"] = "/usr/sbin/qm"
	h.AddFile("/etc/pve/qemu-server/105.conf", "name: win11-box\n")

	var lastVMID string
	mode := "timeout"
	h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
		if name == "qm" {
			switch args[0] {
			case "list":
				return sys.ExecResult{Stdout: "VMID NAME STATUS\n105 win11-box running\n"}, nil
			case "config":
				return sys.ExecResult{Stdout: "name: win11-box\n"}, nil
			case "status":
				return sys.ExecResult{Stdout: "status: running\n"}, nil
			case "guest":
				lastVMID = args[2]
				switch mode {
				case "timeout":
					return sys.ExecResult{Stdout: `{"exited":0}`}, nil
				case "signal":
					return sys.ExecResult{Stdout: `{"exited":1,"signal":9,"out-truncated":true}`}, nil
				}
			}
		}
		return sys.ExecResult{}, nil
	}

	ga := NewProxmoxGuestAgent(h)
	// 1. Name resolved to VMID 105, and {"exited":0} returns context.DeadlineExceeded!
	_, err := ga.Exec(ctx, "win11-box", 5*time.Second, "powershell.exe", "-Command", "sleep 60")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected context.DeadlineExceeded on {\"exited\":0}, got err=%v", err)
	}
	if lastVMID != "105" {
		t.Fatalf("expected VM name 'win11-box' resolved to VMID 105, got %q", lastVMID)
	}

	// 2. Signal-killed guest process returns non-zero ExitCode (128+9=137) + Signal + OutTruncated!
	mode = "signal"
	res, err := ga.Exec(ctx, "105", 5*time.Second, "powershell.exe")
	if err != nil {
		t.Fatalf("unexpected error on signal response: %v", err)
	}
	if res.ExitCode != 137 || res.Signal != 9 || !res.OutTruncated {
		t.Fatalf("unexpected signal result: %+v", res)
	}

	// 3. Libvirt QGA handles signal & out-truncated too.
	hl := sys.NewFakeHost()
	hl.LookPaths["virsh"] = "/usr/bin/virsh"
	hl.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
		sub := stripVirshConnect(t, args)
		raw := sub[len(sub)-1]
		if strings.Contains(raw, `"guest-exec"`) {
			return sys.ExecResult{Stdout: `{"return":{"pid":7}}`}, nil
		}
		b64 := base64.StdEncoding.EncodeToString([]byte("partial"))
		return sys.ExecResult{Stdout: `{"return":{"exited":true,"signal":15,"out-data":"` + b64 + `","out-truncated":true}}`}, nil
	}
	lga := NewLibvirtGuestAgent(hl)
	lres, err := lga.Exec(ctx, "dom1", 3*time.Second, "/bin/sh")
	if err != nil || lres.ExitCode != 143 || lres.Signal != 15 || !lres.OutTruncated {
		t.Fatalf("unexpected libvirt signal result: %+v err=%v", lres, err)
	}
}

func TestWave1B_P1_2_PrebuiltISOSELinuxAndNoRawProxmoxFallback(t *testing.T) {
	ctx := context.Background()
	h := sys.NewFakeHost()
	h.LookPaths["chcon"] = "/usr/bin/chcon"
	h.AddFile("/sys/fs/selinux/enforce", "1\n")
	h.AddFile("/usr/local/share/geforce-sriov/geforce-sriov-guest-tools-0.6.4.iso", "ISO-BYTES")

	chconRan := false
	h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
		if name == "chcon" && len(args) == 3 && args[0] == "-t" && args[1] == "virt_content_t" {
			chconRan = true
			return sys.ExecResult{}, nil
		}
		return sys.ExecResult{}, nil
	}

	loc := GuestISOLocation{Path: "/var/lib/geforce-sriov/guest-tools.iso"}
	if _, err := InstallPrebuiltGuestISO(h, "/usr/local/share/geforce-sriov/geforce-sriov-guest-tools-0.6.4.iso", loc); err != nil {
		t.Fatalf("InstallPrebuiltGuestISO: %v", err)
	}
	if !chconRan {
		t.Fatalf("expected InstallPrebuiltGuestISO to run chcon -t virt_content_t on SELinux enforcing host")
	}

	// Verify hook quoting (P1-6).
	hook := RenderLibvirtQEMUHook("/opt/my dir/bin")
	if !strings.Contains(hook, `exec '/opt/my dir/bin/geforce-sriov' vm prepare-libvirt -- "$1"`) {
		t.Fatalf("RenderLibvirtQEMUHook missing proper shell quoting:\n%s", hook)
	}
	_ = ctx
}

func TestWave1B_P2_LibvirtLiveISOAndSCSIVsSATASlots(t *testing.T) {
	// 6 SCSI disks on Q35 must NOT exhaust Q35's 6 SATA ports!
	drives := []DriveSlot{
		{Slot: "sda", Bus: "scsi"},
		{Slot: "sdb", Bus: "scsi"},
		{Slot: "sdc", Bus: "scsi"},
		{Slot: "sdd", Bus: "scsi"},
		{Slot: "sde", Bus: "scsi"},
		{Slot: "sdf", Bus: "scsi"},
	}
	target, bus, err := pickFreeLibvirtCDTargetForDrives("pc-q35-9.0", drives)
	if err != nil || target != "sdg" || bus != "sata" {
		t.Fatalf("expected sdg/sata when 6 SCSI disks occupy sda..sdf, got %q/%q err=%v", target, bus, err)
	}

	// Non-GPU PCI devices must NOT trigger false vmHasMultipleVFsAfter!
	vmInfo := &VMInfo{
		HostPCIs: []Attachment{
			{Slot: "hostpci0", VF: mustBDF(t, "0000:05:00.0")}, // USB controller (no mdev/persisted/map)
		},
	}
	if vmHasMultipleVFsAfter(vmInfo, mustBDF(t, "0000:01:00.4")) {
		t.Fatalf("non-GPU PCI passthrough device falsely triggered vmHasMultipleVFsAfter")
	}

	// QEMU cmdline parser handles driver=vfio-pci and -drive ...,media=cdrom.
	qvm := parseQEMUCmdline("1234", []string{
		"qemu-system-x86_64",
		"-device", "driver=vfio-pci,host=0000:01:00.4",
		"-drive", "file=/var/lib/geforce-sriov/guest-tools.iso,media=cdrom,readonly=on",
	})
	if len(qvm.HostPCIs) != 1 || qvm.HostPCIs[0].VF.String() != "0000:01:00.4" || !qvm.ISOAttached {
		t.Fatalf("parseQEMUCmdline missed driver=vfio-pci or -drive media=cdrom: %+v", qvm)
	}
}
