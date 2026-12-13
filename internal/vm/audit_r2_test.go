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

func TestAuditR2_P1_2_DetachZeroVFsPreservesCompanionAudioAndUSB(t *testing.T) {
	h := sys.NewFakeHost()
	pf := mustBDF(t, "0000:01:00.0")
	audio := mustBDF(t, "0000:01:00.1")
	usb := mustBDF(t, "0000:01:00.2")
	vf := mustBDF(t, "0000:01:00.4")

	// PF and its physical companion functions exist in sysfs (0 active VFs).
	h.AddFile("/sys/bus/pci/devices/0000:01:00.0/vendor", "0x10de\n")
	h.AddFile("/sys/bus/pci/devices/0000:01:00.0/class", "0x030000\n")
	h.AddFile("/sys/bus/pci/devices/0000:01:00.0/sriov_offset", "4\n")
	h.AddFile("/sys/bus/pci/devices/0000:01:00.1/vendor", "0x10de\n")
	h.AddFile("/sys/bus/pci/devices/0000:01:00.1/class", "0x040300\n")
	h.AddFile("/sys/bus/pci/devices/0000:01:00.2/vendor", "0x10de\n")
	h.AddFile("/sys/bus/pci/devices/0000:01:00.2/class", "0x0c0330\n")

	if vfBelongsToPF(h, audio, pf) {
		t.Fatalf("vfBelongsToPF falsely matched companion HD Audio %s", audio)
	}
	if vfBelongsToPF(h, usb, pf) {
		t.Fatalf("vfBelongsToPF falsely matched companion USB-C %s", usb)
	}
	if !vfBelongsToPF(h, vf, pf) {
		t.Fatalf("vfBelongsToPF failed to match unmaterialized VF %s", vf)
	}

	opts := DetachOpts{FilterPFs: []devices.BDF{pf}}
	audioAtt := Attachment{Slot: "hostpci1", VF: audio, PCIe: true}
	usbAtt := Attachment{Slot: "hostpci2", VF: usb, PCIe: true}
	vfAtt := Attachment{Slot: "hostpci0", VF: vf, PCIe: true, MdevType: 1519}

	if attachmentMatchesDetach(h, audioAtt, opts) {
		t.Fatalf("attachmentMatchesDetach would destructively detach HD Audio %s", audio)
	}
	if attachmentMatchesDetach(h, usbAtt, opts) {
		t.Fatalf("attachmentMatchesDetach would destructively detach USB-C %s", usb)
	}
	if !attachmentMatchesDetach(h, vfAtt, opts) {
		t.Fatalf("attachmentMatchesDetach failed to match vGPU VF %s", vf)
	}
}

func TestAuditR2_P1_3_DetachAllHandlesMultiVFMappingAndLibvirtMdevWithZeroVFs(t *testing.T) {
	ctx := context.Background()
	pf := mustBDF(t, "0000:01:00.0")

	t.Run("proxmox multi-VF mapping with 0 active VFs", func(t *testing.T) {
		h := sys.NewFakeHost()
		h.HostName = "pve"
		h.LookPaths["qm"] = "/usr/sbin/qm"
		h.AddFile("/sys/bus/pci/devices/0000:01:00.0/vendor", "0x10de\n")
		h.AddFile("/sys/bus/pci/devices/0000:01:00.0/device", "0x2783\n")
		h.AddFile("/sys/bus/pci/devices/0000:01:00.0/sriov_totalvfs", "16\n")
		h.AddFile("/sys/bus/pci/devices/0000:01:00.0/sriov_numvfs", "0\n")
		h.AddFile("/etc/pve/mapping/pci.cfg", strings.Join([]string{
			"pci: vgpu-pool",
			"\tmap node=pve,path=0000:01:00.4;0000:01:00.5,id=10de:2783",
			"pci: nvme-pool",
			"\tmap node=pve,path=0000:05:00.0,id=144d:a80a",
		}, "\n")+"\n")

		var deletedArg string
		h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			if name == "qm" && len(args) >= 1 {
				switch args[0] {
				case "list":
					return sys.ExecResult{Stdout: "      VMID NAME STATUS MEM(MB) BOOTDISK(GB) PID\n       101 win11 stopped 8192 64.00 0\n"}, nil
				case "config":
					return sys.ExecResult{Stdout: "digest: d1\nname: win11\nmachine: q35\nhostpci0: mapping=vgpu-pool,pcie=1,mdev=nvidia-1519\nhostpci1: mapping=nvme-pool,pcie=1\n"}, nil
				case "set":
					deletedArg = strings.Join(args, " ")
					return sys.ExecResult{}, nil
				}
			}
			return sys.ExecResult{ExitCode: 1}, nil
		}

		var out, errBuf bytes.Buffer
		rc := RunCommand(ctx, h, config.Config{}, []string{"detach", "101", "--all"}, &out, &errBuf)
		if rc != 0 {
			t.Fatalf("vm detach --all failed (rc=%d): stdout=%s stderr=%s", rc, out.String(), errBuf.String())
		}
		if !strings.Contains(deletedArg, "--delete hostpci0") || strings.Contains(deletedArg, "hostpci1") {
			t.Fatalf("expected only hostpci0 (vgpu-pool) deleted, got qm args: %q", deletedArg)
		}
		if strings.Contains(out.String(), "0000:00:00.0") {
			t.Fatalf("output leaked zero BDF:\n%s", out.String())
		}
	})

	t.Run("libvirt mdev hostdev with 0 active VFs", func(t *testing.T) {
		h := sys.NewFakeHost()
		h.LookPaths["virsh"] = "/usr/bin/virsh"
		domXML := `<domain type='kvm'>
  <name>mdev-vm</name>
  <devices>
    <hostdev mode='subsystem' type='mdev' managed='no' model='vfio-pci'>
      <source>
        <address uuid='11111111-2222-3333-4444-555555555555'/>
      </source>
    </hostdev>
  </devices>
</domain>`
		detached := false
		h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			if name == "virsh" {
				joined := strings.Join(args, " ")
				switch {
				case strings.Contains(joined, "domstate"):
					return sys.ExecResult{Stdout: "shut off\n"}, nil
				case strings.Contains(joined, "dumpxml"):
					return sys.ExecResult{Stdout: domXML}, nil
				case strings.Contains(joined, "detach-device"):
					detached = true
					return sys.ExecResult{}, nil
				}
			}
			return sys.ExecResult{ExitCode: 1}, nil
		}

		b := NewLibvirtBackend(h)
		res, err := b.DetachVF(ctx, "mdev-vm", DetachOpts{All: true, FilterPFs: []devices.BDF{pf}})
		if err != nil {
			t.Fatalf("DetachVF mdev failed: %v", err)
		}
		if !res.Changed || !detached || len(res.Removed) != 1 || !res.Removed[0].ViaMdev {
			t.Fatalf("expected mdev hostdev to be detached, got res=%+v detached=%v", res, detached)
		}
	})
}

func TestAuditR2_P1_4_LibvirtAttachLocaltimeDumpXMLFailureRollsBack(t *testing.T) {
	ctx := context.Background()
	h := sys.NewFakeHost()
	h.LookPaths["virsh"] = "/usr/bin/virsh"
	vf := mustBDF(t, "0000:01:00.4")

	preAttachXML := `<domain type='kvm'>
  <name>win11</name>
  <clock offset='utc'/>
  <devices/>
</domain>`

	dumpCalls := 0
	defineCalls := 0
	var definedXML string
	h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
		if name != "virsh" {
			return sys.ExecResult{ExitCode: 1}, nil
		}
		joined := strings.Join(args, " ")
		switch {
		case strings.Contains(joined, "domstate"):
			return sys.ExecResult{Stdout: "shut off\n"}, nil
		case strings.Contains(joined, "dumpxml"):
			dumpCalls++
			if dumpCalls == 1 {
				return sys.ExecResult{Stdout: preAttachXML}, nil
			}
			// Post-attach dumpXML fails transiently.
			return sys.ExecResult{ExitCode: 1, Stderr: "transient dumpxml failure"}, nil
		case strings.Contains(joined, "attach-device"):
			return sys.ExecResult{}, nil
		case strings.Contains(joined, "define"):
			defineCalls++
			// Read the XML being defined to confirm it is the rollback, not a silent stale localtime overwrite.
			for i, a := range args {
				if a == "define" && i+1 < len(args) {
					if data, err := h.ReadFile(args[i+1]); err == nil {
						definedXML = string(data)
					}
				}
			}
			return sys.ExecResult{}, nil
		}
		return sys.ExecResult{ExitCode: 1}, nil
	}

	b := NewLibvirtBackend(h)
	_, err := b.AttachVF(ctx, "win11", AttachOpts{VF: vf, VGPU: 1519, SetLocaltime: true})
	if err == nil {
		t.Fatalf("expected AttachVF to fail when post-attach dumpXML fails before localtime rewrite")
	}
	if defineCalls != 1 {
		t.Fatalf("expected exactly 1 rollback virsh define call, got %d", defineCalls)
	}
	if strings.Contains(definedXML, "offset='localtime'") {
		t.Fatalf("AttachVF defined stale pre-attach XML with localtime instead of rolling back:\n%s", definedXML)
	}
}

func TestAuditR2_P1_5_RewriteHostdevManagedNoIgnoresUSBHostdev(t *testing.T) {
	ariVF := mustBDF(t, "0000:02:00.0")
	raw := `<domain type='kvm'>
  <name>ari-vm</name>
  <devices>
    <hostdev mode='subsystem' type='usb' managed='yes'>
      <source>
        <address bus='2' device='5'/>
      </source>
    </hostdev>
    <hostdev mode='subsystem' type='pci' managed='yes'>
      <source>
        <address domain='0x0000' bus='0x02' slot='0x00' function='0x0'/>
      </source>
    </hostdev>
  </devices>
</domain>`

	got, err := rewriteHostdevManagedNo(raw, ariVF)
	if err != nil {
		t.Fatalf("rewriteHostdevManagedNo error: %v", err)
	}
	if !strings.Contains(got, `<hostdev mode='subsystem' type='usb' managed='yes'>`) {
		t.Fatalf("USB hostdev was corrupted:\n%s", got)
	}
	if !strings.Contains(got, `<hostdev mode='subsystem' type='pci' managed='no'>`) {
		t.Fatalf("PCI hostdev was not rewritten to managed='no':\n%s", got)
	}

	// parseLibvirtPCIAddr must reject incomplete addresses without slot/function.
	if _, ok := parseLibvirtPCIAddr("", "2", "", ""); ok {
		t.Fatalf("parseLibvirtPCIAddr accepted USB-style bus-only address")
	}
}

func TestAuditR2_P2_3_LibvirtListVMsErrorAndDetachPartialRollback(t *testing.T) {
	ctx := context.Background()

	t.Run("ListVMs returns error when both virsh and xml dir fail", func(t *testing.T) {
		h := sys.NewFakeHost()
		h.LookPaths["virsh"] = "/usr/bin/virsh"
		h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			return sys.ExecResult{ExitCode: 1, Stderr: "failed to connect to libvirtd"}, nil
		}
		b := NewLibvirtBackend(h)
		if _, err := b.ListVMs(ctx); err == nil {
			t.Fatalf("expected ListVMs to return an error when both virsh and /etc/libvirt/qemu fail")
		}
	})

	t.Run("DetachVF rolls back first detach if second fails", func(t *testing.T) {
		h := sys.NewFakeHost()
		h.LookPaths["virsh"] = "/usr/bin/virsh"
		vf0 := mustBDF(t, "0000:01:00.4")
		vf1 := mustBDF(t, "0000:01:00.5")
		domXML := `<domain type='kvm'>
  <name>multi</name>
  <metadata><geforce-sriov:vgpu xmlns:geforce-sriov="` + LibvirtMetadataURI + `" vf="0000:01:00.4" type="1519"/></metadata>
  <devices>
    <hostdev mode='subsystem' type='pci' managed='no'>
      <source><address domain='0x0000' bus='0x01' slot='0x00' function='0x4'/></source>
    </hostdev>
    <hostdev mode='subsystem' type='pci' managed='no'>
      <source><address domain='0x0000' bus='0x01' slot='0x00' function='0x5'/></source>
    </hostdev>
  </devices>
</domain>`
		detachCalls := 0
		rolledBack := false
		h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			if name != "virsh" {
				return sys.ExecResult{ExitCode: 1}, nil
			}
			joined := strings.Join(args, " ")
			switch {
			case strings.Contains(joined, "domstate"):
				return sys.ExecResult{Stdout: "shut off\n"}, nil
			case strings.Contains(joined, "dumpxml"):
				return sys.ExecResult{Stdout: domXML}, nil
			case strings.Contains(joined, "detach-device"):
				detachCalls++
				if detachCalls == 1 {
					return sys.ExecResult{}, nil
				}
				return sys.ExecResult{ExitCode: 1, Stderr: "second detach failed"}, nil
			case strings.Contains(joined, "define"):
				rolledBack = true
				return sys.ExecResult{}, nil
			}
			return sys.ExecResult{ExitCode: 1}, nil
		}

		b := NewLibvirtBackend(h)
		_, err := b.DetachVF(ctx, "multi", DetachOpts{
			All:      true,
			OwnedVFs: map[devices.BDF]bool{vf0: true, vf1: true},
		})
		if err == nil {
			t.Fatalf("expected error on 2nd detach failure")
		}
		if !rolledBack {
			t.Fatalf("expected DetachVF to roll back domain XML via virsh define after partial multi-VF detach failure")
		}
	})

	t.Run("domainState PID cmdline boundary does not confuse win with win11", func(t *testing.T) {
		h := sys.NewFakeHost()
		h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			return sys.ExecResult{ExitCode: 1}, nil
		}
		h.AddFile("/run/libvirt/qemu/win.pid", "1234\n")
		h.AddFile("/proc/1234/cmdline", "/usr/bin/qemu-system-x86_64\x00-name\x00guest=win11,debug-threads=on\x00")
		b := NewLibvirtBackend(h)
		if _, active := b.domainState(ctx, "win"); active {
			t.Fatalf("domainState falsely treated PID of guest=win11 as active for domain 'win'")
		}
		h.AddFile("/proc/1234/cmdline", "/usr/bin/qemu-system-x86_64\x00-name\x00guest=win,debug-threads=on\x00")
		if _, active := b.domainState(ctx, "win"); !active {
			t.Fatalf("domainState failed to match exact guest=win,debug-threads=on")
		}
	})
}
