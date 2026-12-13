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

func TestRound2_VMCheck_StoppedAutoVMOnMIGEnabledPFNoFalseP2PWarning(t *testing.T) {
	ctx := context.Background()
	h := sys.NewFakeHost()

	pf1, _ := devices.ParseBDF("0000:01:00.0")
	pf2, _ := devices.ParseBDF("0000:02:00.0")
	vf1, _ := devices.ParseBDF("0000:01:00.4")

	// Multi-GPU P2P host with type=auto; PF1 has MIG currently enabled via nvidia-smi.
	h.AddFile("/sys/module/nvidia/version", "620.70.04\n")
	h.AddFile("/sys/module/nvidia_vgpu_vfio/parameters/default_vgpu_params", "override_bar1_size=1,frame_rate_limiter=0,linux_interrupt_optimization=1\n")

	for _, pf := range []devices.BDF{pf1, pf2} {
		h.AddFile("/sys/bus/pci/devices/"+pf.String()+"/vendor", "0x10de\n")
		h.AddFile("/sys/bus/pci/devices/"+pf.String()+"/device", "0x2bb5\n")
		h.AddFile("/sys/bus/pci/devices/"+pf.String()+"/class", "0x030000\n")
	}
	h.AddSymlink("/sys/bus/pci/devices/"+pf1.String()+"/virtfn0", "../"+vf1.String())
	h.AddSymlink("/sys/bus/pci/devices/"+vf1.String()+"/physfn", "../"+pf1.String())
	h.AddSymlink("/sys/bus/pci/devices/"+vf1.String()+"/driver", "../../../../bus/pci/drivers/nvidia")
	h.AddFile("/sys/bus/pci/devices/"+vf1.String()+"/nvidia/current_vgpu_type", "0\n")
	h.UnitsActive["nvidia-vgpu-mgr.service"] = true

	// Proxmox VM 101 stopped with VF1 attached (type=auto, mdev not typed in sysfs yet).
	h.AddFile("/etc/pve/qemu-server/101.conf", "machine: q35\nbios: ovmf\nhostpci0: 0000:01:00.4,pcie=1,mdev=nvidia-1201\n")
	h.AddFile("/etc/pve/.version", "8.3\n")
	h.LookPaths["qm"] = "/usr/sbin/qm"

	migEnabled := true
	h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
		if name == "nvidia-smi" {
			joined := strings.Join(args, " ")
			if migEnabled && strings.Contains(joined, "mig.mode.current") && strings.Contains(joined, pf1.String()) {
				return sys.ExecResult{Stdout: "Enabled\n"}, nil
			}
			return sys.ExecResult{Stdout: "Disabled\n"}, nil
		}
		if name == "qm" && len(args) >= 1 && args[0] == "status" {
			return sys.ExecResult{Stdout: "status: stopped\n"}, nil
		}
		return sys.ExecResult{}, nil
	}

	cfg := config.Default()
	cfg.BDFs = []devices.BDF{pf1, pf2}
	cfg.P2P = config.P2POn
	cfg.VFs = 2
	cfg.Type = 0 // auto

	var out, errBuf bytes.Buffer
	rc := cmdCheck(ctx, h, cfg, "", []string{"101"}, &out, &errBuf)
	if rc != ExitOK {
		t.Fatalf("cmdCheck (MIG enabled) rc=%d stdout=%s stderr=%s", rc, out.String(), errBuf.String())
	}
	if strings.Contains(out.String(), "enable_p2p_on_fractional_profile") {
		t.Fatalf("unexpected false enable_p2p_on_fractional_profile warning on MIG-enabled PF:\n%s", out.String())
	}

	// Control: with MIG disabled on PF1, missing enable_p2p_on_fractional_profile=1 MUST warn.
	migEnabled = false
	out.Reset()
	errBuf.Reset()
	_ = cmdCheck(ctx, h, cfg, "", []string{"101"}, &out, &errBuf)
	if !strings.Contains(out.String(), "enable_p2p_on_fractional_profile=1") {
		t.Fatalf("expected enable_p2p_on_fractional_profile=1 warning when MIG is disabled on PF1:\n%s", out.String())
	}
}
