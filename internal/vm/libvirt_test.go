// SPDX-License-Identifier: MIT

package vm

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/noon-at-cgn/geforce-sriov/internal/config"
	"github.com/noon-at-cgn/geforce-sriov/internal/devices"
	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
)

func TestLibvirtDetachAndAttachISOLiveConfigDivergence(t *testing.T) {
	ctx := context.Background()

	persistGuestToolsXML := `<domain type='kvm'>
  <name>run-vm</name>
  <os><type machine='pc-q35-9.0'>hvm</type></os>
  <devices>
    <disk type='file' device='disk'><source file='/var/lib/libvirt/images/disk.qcow2'/><target dev='vda' bus='virtio'/></disk>
    <disk type='file' device='cdrom'><source file='/var/lib/geforce-sriov/guest-tools.iso'/><target dev='sda' bus='sata'/></disk>
  </devices>
</domain>`

	liveEmptyCDXML := `<domain type='kvm'>
  <name>run-vm</name>
  <os><type machine='pc-q35-9.0'>hvm</type></os>
  <devices>
    <disk type='file' device='disk'><source file='/var/lib/libvirt/images/disk.qcow2'/><target dev='vda' bus='virtio'/></disk>
    <disk type='file' device='cdrom'><target dev='sda' bus='sata'/></disk>
  </devices>
</domain>`

	liveOtherISOXML := `<domain type='kvm'>
  <name>run-vm</name>
  <os><type machine='pc-q35-9.0'>hvm</type></os>
  <devices>
    <disk type='file' device='disk'><source file='/var/lib/libvirt/images/disk.qcow2'/><target dev='vda' bus='virtio'/></disk>
    <disk type='file' device='cdrom'><source file='/var/lib/libvirt/images/virtio-win.iso'/><target dev='sda' bus='sata'/></disk>
  </devices>
</domain>`

	persistEmptyCDXML := liveEmptyCDXML

	t.Run("detach-persistent-guest-tools-when-live-slot-empty-omits-live", func(t *testing.T) {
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
					if len(sub) >= 2 && sub[1] == "--inactive" {
						return sys.ExecResult{Stdout: persistGuestToolsXML}, nil
					}
					return sys.ExecResult{Stdout: liveEmptyCDXML}, nil
				case "change-media":
					calls = append(calls, append([]string(nil), sub...))
					return sys.ExecResult{}, nil
				}
			}
			return sys.ExecResult{}, nil
		}

		b := NewLibvirtBackend(h)
		res, err := b.DetachISO(ctx, "run-vm")
		if err != nil {
			t.Fatalf("DetachISO failed: %v", err)
		}
		if !res.Changed || res.Slot != "sda" {
			t.Fatalf("unexpected DetachISO result: %+v", res)
		}
		if len(calls) != 1 {
			t.Fatalf("expected 1 change-media call, got %v", calls)
		}
		joined := strings.Join(calls[0], " ")
		if strings.Contains(joined, "--live") || !strings.Contains(joined, "--config") || !strings.Contains(joined, "--eject") {
			t.Fatalf("expected --eject --config without --live when live tray is empty, got %q", joined)
		}
	})

	t.Run("detach-persistent-guest-tools-when-live-holds-user-iso-omits-live", func(t *testing.T) {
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
					if len(sub) >= 2 && sub[1] == "--inactive" {
						return sys.ExecResult{Stdout: persistGuestToolsXML}, nil
					}
					return sys.ExecResult{Stdout: liveOtherISOXML}, nil
				case "change-media":
					calls = append(calls, append([]string(nil), sub...))
					return sys.ExecResult{}, nil
				}
			}
			return sys.ExecResult{}, nil
		}

		b := NewLibvirtBackend(h)
		res, err := b.DetachISO(ctx, "run-vm")
		if err != nil {
			t.Fatalf("DetachISO failed: %v", err)
		}
		if !res.Changed || res.Slot != "sda" {
			t.Fatalf("unexpected DetachISO result: %+v", res)
		}
		if len(calls) != 1 {
			t.Fatalf("expected 1 change-media call, got %v", calls)
		}
		joined := strings.Join(calls[0], " ")
		if strings.Contains(joined, "--live") || !strings.Contains(joined, "--config") || !strings.Contains(joined, "--eject") {
			t.Fatalf("expected --eject --config without --live so virtio-win.iso is untouched, got %q", joined)
		}
	})

	t.Run("attach-empty-persistent-slot-when-live-holds-user-iso-config-only-with-warning", func(t *testing.T) {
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
					if len(sub) >= 2 && sub[1] == "--inactive" {
						return sys.ExecResult{Stdout: persistEmptyCDXML}, nil
					}
					return sys.ExecResult{Stdout: liveOtherISOXML}, nil
				case "change-media":
					calls = append(calls, append([]string(nil), sub...))
					return sys.ExecResult{}, nil
				}
			}
			return sys.ExecResult{}, nil
		}

		b := NewLibvirtBackend(h)
		res, err := b.AttachISO(ctx, "run-vm", "/var/lib/geforce-sriov/guest-tools.iso")
		if err != nil {
			t.Fatalf("AttachISO failed: %v", err)
		}
		if !res.Changed || res.Slot != "sda" {
			t.Fatalf("unexpected AttachISO result: %+v", res)
		}
		if len(calls) != 1 {
			t.Fatalf("expected 1 change-media call, got %v", calls)
		}
		joined := strings.Join(calls[0], " ")
		if strings.Contains(joined, "--live") || !strings.Contains(joined, "--config") || !strings.Contains(joined, "--insert") {
			t.Fatalf("expected --insert --config without --live when live slot holds virtio-win.iso, got %q", joined)
		}
		if len(res.Warnings) == 0 || !strings.Contains(strings.Join(res.Warnings, "\n"), "virtio-win.iso") {
			t.Fatalf("expected warning mentioning virtio-win.iso, got %v", res.Warnings)
		}
	})

	t.Run("attach-persistent-guest-tools-when-live-slot-empty-splits-mode-flags", func(t *testing.T) {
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
					if len(sub) >= 2 && sub[1] == "--inactive" {
						return sys.ExecResult{Stdout: persistGuestToolsXML}, nil
					}
					return sys.ExecResult{Stdout: liveEmptyCDXML}, nil
				case "change-media":
					calls = append(calls, append([]string(nil), sub...))
					return sys.ExecResult{}, nil
				}
			}
			return sys.ExecResult{}, nil
		}

		b := NewLibvirtBackend(h)
		res, err := b.AttachISO(ctx, "run-vm", "/var/lib/geforce-sriov/guest-tools-new.iso")
		if err != nil {
			t.Fatalf("AttachISO failed: %v", err)
		}
		if !res.Changed || res.Slot != "sda" || len(calls) != 2 {
			t.Fatalf("expected 2 split change-media calls, got res=%+v calls=%v", res, calls)
		}
		c0 := strings.Join(calls[0], " ")
		c1 := strings.Join(calls[1], " ")
		if !strings.Contains(c0, "--update --config") || strings.Contains(c0, "--live") {
			t.Fatalf("expected first call --update --config, got %q", c0)
		}
		if !strings.Contains(c1, "--insert --live") || strings.Contains(c1, "--config") {
			t.Fatalf("expected second call --insert --live, got %q", c1)
		}
	})
}

func TestLibvirtAttachVF_ISOOnlyChangedAndBackupPropagation(t *testing.T) {
	ctx := context.Background()
	vf, err := devices.ParseBDF("0000:01:00.4")
	if err != nil {
		t.Fatalf("ParseBDF: %v", err)
	}

	alreadyAttachedXML := `<domain type='kvm'>
  <name>win-iso</name>
  <metadata>
    <geforce-sriov:vgpu xmlns:geforce-sriov='https://github.com/noon-at-cgn/geforce-sriov/ns/1' vf='0000:01:00.4' type='1100'/>
  </metadata>
  <os><type machine='pc-q35-9.0'>hvm</type></os>
  <clock offset='localtime'/>
  <devices>
    <disk type='file' device='disk'><source file='/var/lib/libvirt/images/disk.qcow2'/><target dev='vda' bus='virtio'/></disk>
    <disk type='file' device='cdrom'><target dev='sda' bus='sata'/></disk>
    <hostdev mode='subsystem' type='pci' managed='no'>
      <source><address domain='0x0000' bus='0x01' slot='0x00' function='0x4'/></source>
    </hostdev>
  </devices>
</domain>`

	t.Run("iso_only_failure_keeps_changed_false", func(t *testing.T) {
		h := sys.NewFakeHost()
		h.LookPaths["virsh"] = "/usr/bin/virsh"
		h.AddFile("/sys/bus/pci/devices/0000:01:00.4/nvidia/current_vgpu_type", "1100\n")
		h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			if name == "virsh" {
				sub := stripVirshConnect(t, args)
				switch sub[0] {
				case "domstate":
					return sys.ExecResult{Stdout: "shut off\n"}, nil
				case "dumpxml":
					return sys.ExecResult{Stdout: alreadyAttachedXML}, nil
				case "change-media":
					return sys.ExecResult{ExitCode: 1, Stderr: "error: media attach failed"}, errors.New("exit status 1")
				}
			}
			return sys.ExecResult{}, nil
		}

		b := NewLibvirtBackend(h)
		res, err := b.AttachVF(ctx, "win-iso", AttachOpts{
			VF:      vf,
			VGPU:    1100,
			ISOPath: "/var/lib/geforce-sriov/guest-tools.iso",
		})
		if err != nil {
			t.Fatalf("AttachVF returned error: %v", err)
		}
		if res.Changed {
			t.Fatalf("expected Changed=false when only ISO attach was needed and AttachISO failed, got %+v", res)
		}
		if len(res.Warnings) == 0 || !strings.Contains(strings.Join(res.Warnings, "\n"), "guest-tools ISO not attached") {
			t.Fatalf("expected ISO attach warning, got %v", res.Warnings)
		}
	})

	t.Run("iso_only_success_propagates_backup_and_sets_changed_true", func(t *testing.T) {
		h := sys.NewFakeHost()
		h.LookPaths["virsh"] = "/usr/bin/virsh"
		h.AddFile("/sys/bus/pci/devices/0000:01:00.4/nvidia/current_vgpu_type", "1100\n")
		h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			if name == "virsh" {
				sub := stripVirshConnect(t, args)
				switch sub[0] {
				case "domstate":
					return sys.ExecResult{Stdout: "shut off\n"}, nil
				case "dumpxml":
					return sys.ExecResult{Stdout: alreadyAttachedXML}, nil
				case "change-media":
					return sys.ExecResult{ExitCode: 0}, nil
				}
			}
			return sys.ExecResult{}, nil
		}

		b := NewLibvirtBackend(h)
		res, err := b.AttachVF(ctx, "win-iso", AttachOpts{
			VF:      vf,
			VGPU:    1100,
			ISOPath: "/var/lib/geforce-sriov/guest-tools.iso",
		})
		if err != nil {
			t.Fatalf("AttachVF returned error: %v", err)
		}
		if !res.Changed {
			t.Fatalf("expected Changed=true when ISO-only attach succeeded, got %+v", res)
		}
		if res.BackupPath == "" || res.RestoreCmd == "" {
			t.Fatalf("expected BackupPath and RestoreCmd propagated from AttachISO, got BackupPath=%q RestoreCmd=%q", res.BackupPath, res.RestoreCmd)
		}
	})
}

func TestBuildGuestISO_EscapesManifestGraftPathsWithEquals(t *testing.T) {
	ctx := context.Background()
	h := sys.NewFakeHost()
	h.RootDir = "/tmp/root=eq"
	h.LookPaths["xorriso"] = "/usr/bin/xorriso"

	toolsDir := h.RootPath("usr", "local", "share", "geforce-sriov", "guest-tools")
	h.AddFile(toolsDir+"/README.txt", "readme\n")
	linuxRun := h.RootPath("var", "lib", "geforce-sriov", "inputs", "NVIDIA-Linux-x86_64-580.105.08-grid.run")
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

	res, err := BuildGuestISO(ctx, h, config.Config{}, BuildISOOpts{
		GuestToolsDir: toolsDir,
		OutputPath:    h.RootPath("var", "lib", "geforce-sriov", "guest-tools.iso"),
		LinuxDriver:   &GuestDriverFile{Path: linuxRun, Version: "580.105.08"},
	})
	if err != nil {
		t.Fatalf("BuildGuestISO failed: %v", err)
	}
	if res == nil || res.Location.Path == "" {
		t.Fatalf("unexpected BuildGuestISO result: %+v", res)
	}

	var foundTxt, foundNV bool
	for _, a := range capturedArgs {
		if strings.HasPrefix(a, "MANIFEST.txt=") {
			foundTxt = true
			if !strings.Contains(a, `root\=eq`) {
				t.Errorf("MANIFEST.txt graft path did not escape '=': %q", a)
			}
		}
		if strings.HasPrefix(a, "nvidia/MANIFEST=") {
			foundNV = true
			if !strings.Contains(a, `root\=eq`) {
				t.Errorf("nvidia/MANIFEST graft path did not escape '=': %q", a)
			}
		}
	}
	if !foundTxt || !foundNV {
		t.Fatalf("expected both MANIFEST.txt and nvidia/MANIFEST graft args, got %v", capturedArgs)
	}
}

func TestAudit064_Audit6_LibvirtAttachISOReInsertsEjectedLiveMedia(t *testing.T) {
	ctx := context.Background()
	isoPath := "/var/lib/geforce-sriov/guest-tools.iso"
	inactiveXML := `<domain type='kvm'>
  <name>win11</name>
  <devices>
    <disk type='file' device='cdrom'>
      <driver name='qemu' type='raw'/>
      <source file='` + isoPath + `'/>
      <target dev='sda' bus='sata'/>
      <readonly/>
    </disk>
  </devices>
</domain>`

	t.Run("ejected_live_tray_reinserts_live", func(t *testing.T) {
		liveXML := `<domain type='kvm'>
  <name>win11</name>
  <devices>
    <disk type='file' device='cdrom'>
      <driver name='qemu' type='raw'/>
      <target dev='sda' bus='sata'/>
      <readonly/>
    </disk>
  </devices>
</domain>`
		h := sys.NewFakeHost()
		h.LookPaths["virsh"] = "/usr/bin/virsh"
		var calls [][]string
		h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			if name != "virsh" {
				return sys.ExecResult{}, nil
			}
			calls = append(calls, append([]string(nil), args...))
			for i, a := range args {
				if a == "domstate" {
					return sys.ExecResult{Stdout: "running\n"}, nil
				}
				if a == "dumpxml" {
					for _, b := range args[i+1:] {
						if b == "--inactive" {
							return sys.ExecResult{Stdout: inactiveXML}, nil
						}
					}
					return sys.ExecResult{Stdout: liveXML}, nil
				}
				if a == "change-media" {
					return sys.ExecResult{Stdout: "Successfully inserted media.\n"}, nil
				}
			}
			return sys.ExecResult{}, nil
		}

		b := &LibvirtBackend{h: h}
		res, err := b.AttachISO(ctx, "win11", isoPath)
		if err != nil {
			t.Fatalf("AttachISO failed: %v", err)
		}
		if !res.Changed || res.Slot != "sda" {
			t.Fatalf("AttachISO = %+v, want Changed=true Slot=sda", res)
		}
		foundChange := false
		for _, c := range calls {
			joined := strings.Join(c, " ")
			if strings.Contains(joined, "change-media win11 sda "+isoPath+" --insert --live") {
				foundChange = true
			}
		}
		if !foundChange {
			t.Fatalf("expected virsh change-media win11 sda %s --insert --live; calls=%v", isoPath, calls)
		}
	})

	t.Run("live_holds_other_iso_warns_without_replacing", func(t *testing.T) {
		liveXML := `<domain type='kvm'>
  <name>win11</name>
  <devices>
    <disk type='file' device='cdrom'>
      <driver name='qemu' type='raw'/>
      <source file='/var/lib/libvirt/images/windows11.iso'/>
      <target dev='sda' bus='sata'/>
      <readonly/>
    </disk>
  </devices>
</domain>`
		h := sys.NewFakeHost()
		h.LookPaths["virsh"] = "/usr/bin/virsh"
		calledChangeMedia := false
		h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			if name != "virsh" {
				return sys.ExecResult{}, nil
			}
			for i, a := range args {
				if a == "domstate" {
					return sys.ExecResult{Stdout: "running\n"}, nil
				}
				if a == "dumpxml" {
					for _, b := range args[i+1:] {
						if b == "--inactive" {
							return sys.ExecResult{Stdout: inactiveXML}, nil
						}
					}
					return sys.ExecResult{Stdout: liveXML}, nil
				}
				if a == "change-media" {
					calledChangeMedia = true
				}
			}
			return sys.ExecResult{}, nil
		}

		b := &LibvirtBackend{h: h}
		res, err := b.AttachISO(ctx, "win11", isoPath)
		if err != nil {
			t.Fatalf("AttachISO failed: %v", err)
		}
		if res.Changed || calledChangeMedia {
			t.Fatalf("AttachISO should not overwrite live non-tools ISO: res=%+v calledChangeMedia=%v", res, calledChangeMedia)
		}
		if len(res.Warnings) == 0 || !strings.Contains(res.Warnings[0], "windows11.iso") {
			t.Fatalf("expected non-destructive warning mentioning windows11.iso, got %+v", res.Warnings)
		}
	})
}

func TestAudit064_Audit10_P2_LibvirtSnippetsShellQuoteSpaces(t *testing.T) {
	ctx := context.Background()
	h := sys.NewFakeHost()
	vf, _ := devices.ParseBDF("0000:01:00.4")
	b := &LibvirtBackend{h: h}

	isoWithSpaces := "/mnt/user/My ISOs/geforce-sriov guest tools.iso"
	winDom := &VMInfo{
		ID:      "Windows 11",
		Machine: "pc-q35-9.0",
	}

	attachSnip := b.PrintAttachSnippet(winDom, vf, 1521, isoWithSpaces)
	for _, want := range []string{
		"virsh attach-device 'Windows 11' hostdev.xml --config",
		"virsh attach-disk 'Windows 11' '/mnt/user/My ISOs/geforce-sriov guest tools.iso' sdd --type cdrom --mode readonly --targetbus sata --config",
	} {
		if !strings.Contains(attachSnip, want) {
			t.Fatalf("PrintAttachSnippet missing quoted command %q:\n%s", want, attachSnip)
		}
	}

	isoSnip := b.PrintISOSnippet(winDom, isoWithSpaces)
	wantISO := "virsh attach-disk 'Windows 11' '/mnt/user/My ISOs/geforce-sriov guest tools.iso' sdd --type cdrom --mode readonly --targetbus sata --config"
	if !strings.Contains(isoSnip, wantISO) {
		t.Fatalf("PrintISOSnippet missing quoted command %q:\n%s", wantISO, isoSnip)
	}

	// Placeholder <DOMAIN> and safe bare domain names stay unquoted.
	nilSnip := b.PrintAttachSnippet(nil, vf, 1521, "/var/lib/geforce-sriov/guest-tools.iso")
	if !strings.Contains(nilSnip, "virsh attach-device <DOMAIN> hostdev.xml --config") {
		t.Fatalf("placeholder <DOMAIN> should remain unquoted:\n%s", nilSnip)
	}
	if !strings.Contains(nilSnip, "virsh attach-disk <DOMAIN> /var/lib/geforce-sriov/guest-tools.iso sdd") {
		t.Fatalf("safe ISO path should remain unquoted:\n%s", nilSnip)
	}

	// AttachVF localtime hints on Windows domain with spaces must quote virsh edit argument.
	h2 := sys.NewFakeHost()
	h2.LookPaths["virsh"] = "/usr/bin/virsh"
	domXML := `<domain type='kvm'>
  <name>Windows 11</name>
  <os><type arch='x86_64' machine='pc-q35-9.0'>hvm</type></os>
  <features><hyperv mode='custom'/></features>
  <clock offset='utc'/>
  <metadata>
    <gs:vgpu xmlns:gs='` + LibvirtMetadataURI + `' vf='0000:01:00.4' type='1521'/>
  </metadata>
  <devices>
    <hostdev mode='subsystem' type='pci' managed='no'>
      <source><address domain='0x0000' bus='0x01' slot='0x00' function='0x4'/></source>
    </hostdev>
  </devices>
</domain>`
	h2.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
		if name == "virsh" {
			for _, a := range args {
				if a == "domstate" {
					return sys.ExecResult{Stdout: "shut off\n"}, nil
				}
				if a == "dumpxml" {
					return sys.ExecResult{Stdout: domXML}, nil
				}
			}
		}
		return sys.ExecResult{}, nil
	}
	b2 := &LibvirtBackend{h: h2}
	res, err := b2.AttachVF(ctx, "Windows 11", AttachOpts{VF: vf, VGPU: 1521})
	if err != nil {
		t.Fatalf("AttachVF idempotent failed: %v", err)
	}
	sawEdit := false
	for _, w := range res.Warnings {
		if strings.Contains(w, "virsh edit 'Windows 11'") {
			sawEdit = true
		}
	}
	if !sawEdit {
		t.Fatalf("expected shell-quoted \"virsh edit 'Windows 11'\" in warnings, got %v", res.Warnings)
	}
}

func TestAudit064_Audit12_P2_RewriteClockLocaltimeStripsIncompatibleAttrs(t *testing.T) {
	cases := []struct {
		name    string
		in      string
		wantSub []string
		forbid  []string
	}{
		{
			name: "variable_with_adjustment_and_basis_and_timers",
			in: `<domain type='kvm'>
  <name>win11</name>
  <clock offset='variable' adjustment='-14400' basis='utc'>
    <timer name='rtc' tickpolicy='catchup'/>
    <timer name='hypervclock' present='yes'/>
  </clock>
</domain>`,
			wantSub: []string{
				"<clock offset='localtime'>",
				"<timer name='rtc' tickpolicy='catchup'/>",
				"<timer name='hypervclock' present='yes'/>",
			},
			forbid: []string{"basis=", "adjustment=", "timezone=", "variable"},
		},
		{
			name: "timezone_with_double_quotes_self_closing",
			in: `<domain type='kvm'>
  <name>win11</name>
  <clock timezone="America/New_York" offset="timezone"/>
</domain>`,
			wantSub: []string{`<clock offset="localtime"/>`},
			forbid:  []string{"timezone=", "basis=", "adjustment="},
		},
		{
			name: "basis_first_before_offset",
			in: `<domain type='kvm'>
  <name>win11</name>
  <clock basis='utc' adjustment='3600' offset='variable'/>
</domain>`,
			wantSub: []string{`<clock offset='localtime'/>`},
			forbid:  []string{"basis=", "adjustment=", "timezone=", "variable"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := rewriteClockLocaltime(tc.in)
			if err != nil {
				t.Fatalf("rewriteClockLocaltime failed: %v", err)
			}
			for _, want := range tc.wantSub {
				if !strings.Contains(got, want) {
					t.Errorf("result missing %q:\n%s", want, got)
				}
			}
			for _, bad := range tc.forbid {
				if strings.Contains(got, bad) {
					t.Errorf("result still contains forbidden %q:\n%s", bad, got)
				}
			}
		})
	}
}
