package activate

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"path/filepath"
	"strings"
	"testing"

	"github.com/noon-at-cgn/geforce-sriov/internal/config"
	"github.com/noon-at-cgn/geforce-sriov/internal/devices"
	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
)

// recordingHost wraps sys.FakeHost to track sysfs writes and simulate per-path errors.
type recordingHost struct {
	*sys.FakeHost
	lockDir   string
	writes    []string
	failPaths map[string]error
}

func (r *recordingHost) RootPath(elem ...string) string {
	if r.lockDir != "" && len(elem) == 3 && elem[0] == "run" && elem[1] == "geforce-sriov" && elem[2] == "lock" {
		return filepath.Join(r.lockDir, "lock")
	}
	return r.FakeHost.RootPath(elem...)
}

func (r *recordingHost) WriteFile(path string, data []byte, perm fs.FileMode) error {
	r.writes = append(r.writes, path+"="+strings.TrimSpace(string(data)))
	if err, ok := r.failPaths[path]; ok {
		return err
	}
	return r.FakeHost.WriteFile(path, data, perm)
}

func newCapkeeperTestHost(t *testing.T, pf string, vfs []string, initType int) *recordingHost {
	t.Helper()
	fh := sys.NewFakeHost()
	addFakeCard(fh, fakeCardSpec{
		bdf:        pf,
		deviceID:   0x2d04,
		hasSRIOV:   true,
		totalVFs:   len(vfs),
		numVFs:     len(vfs),
		hwTotalVFs: len(vfs),
		driver:     "nvidia",
	})
	addFakeVFs(fh, pf, vfs, "nvidia", initType)
	fh.UnitsActive["nvidia-vgpu-mgr.service"] = true
	return &recordingHost{
		FakeHost:  fh,
		lockDir:   t.TempDir(),
		failPaths: make(map[string]error),
	}
}

func TestCapkeeper_Defect2B_NeverPretypesStoppedVMsOnTypeAuto(t *testing.T) {
	bwBDF, _ := devices.ParsePF("0000:04:00.0")
	rh := newCapkeeperTestHost(t, "0000:04:00.0", []string{"0000:04:00.2", "0000:04:00.3"}, 0)

	// Stopped Proxmox VMs referencing same or different types on a type=auto PF
	// must NEVER cause capkeeper to write current_vgpu_type!
	rh.AddFile("/etc/pve/qemu-server/104.conf", "machine: q35\nhostpci0: 0000:04:00.2,mdev=nvidia-1525,pcie=1\n")
	rh.AddFile("/etc/pve/qemu-server/9612.conf", "machine: q35\nhostpci0: 0000:04:00.3,mdev=nvidia-1519,pcie=1\n")

	cfg := config.Default()
	cfg.BDFs = []devices.BDF{bwBDF}
	cfg.FRLPerCard[bwBDF] = config.FRLOff

	var out bytes.Buffer
	if err := RunRetype(context.Background(), rh, cfg, "", &out); err != nil {
		t.Fatalf("capkeeper RunRetype failed: %v\nout=%s", err, out.String())
	}

	for _, w := range rh.writes {
		if strings.Contains(w, "current_vgpu_type") {
			t.Fatalf("expected 0 current_vgpu_type writes on type=auto card, got write %q (all=%v)", w, rh.writes)
		}
	}
	if out.Len() != 0 {
		t.Fatalf("expected silent no-op on idle type=auto card, got:\n%s", out.String())
	}
	for _, vf := range []string{"0000:04:00.2", "0000:04:00.3"} {
		if got, _ := sys.ReadTrimmed(rh, "/sys/bus/pci/devices/"+vf+"/nvidia/current_vgpu_type"); got != "0" {
			t.Fatalf("VF %s type changed unexpectedly to %q", vf, got)
		}
	}
}

func TestCapkeeper_Defect2B_TypeAutoPreservesTypedVFAndAppliesParams(t *testing.T) {
	bwBDF, _ := devices.ParsePF("0000:04:00.0")
	rh := newCapkeeperTestHost(t, "0000:04:00.0", []string{"0000:04:00.2", "0000:04:00.3"}, 0)

	// VF0 is already typed 1525 (idle), VF1 is cur==0 with stopped VM config asking for 1519.
	rh.AddFile("/sys/devices/pci0000:00/0000:00:04.0/0000:04:00.2/nvidia/current_vgpu_type", "1525\n")
	rh.AddFile("/sys/devices/pci0000:00/0000:00:04.0/0000:04:00.2/nvidia/vgpu_params", "\n")
	rh.AddFile("/etc/pve/qemu-server/9612.conf", "machine: q35\nhostpci0: 0000:04:00.3,mdev=nvidia-1519,pcie=1\n")

	cfg := config.Default()
	cfg.BDFs = []devices.BDF{bwBDF}
	cfg.FRLPerCard[bwBDF] = config.FRLOff

	var out bytes.Buffer
	if err := RunRetype(context.Background(), rh, cfg, "", &out); err != nil {
		t.Fatalf("capkeeper RunRetype failed: %v", err)
	}

	// VF1 must NOT be pre-typed from stopped VM config.
	if got, _ := sys.ReadTrimmed(rh, "/sys/bus/pci/devices/0000:04:00.3/nvidia/current_vgpu_type"); got != "0" {
		t.Fatalf("VF1 must remain type 0 on type=auto PF, got %q", got)
	}
	// VF0 must keep type 1525 AND receive its configured vgpu_params defensively.
	if got, _ := sys.ReadTrimmed(rh, "/sys/bus/pci/devices/0000:04:00.2/nvidia/current_vgpu_type"); got != "1525" {
		t.Fatalf("VF0 must keep type 1525, got %q", got)
	}
	if raw, _ := rh.ReadFile("/sys/bus/pci/devices/0000:04:00.2/nvidia/vgpu_params"); string(raw) != "frame_rate_limiter=0,linux_interrupt_optimization=1,override_bar1_size=1\n" {
		t.Fatalf("VF0 expected vgpu_params applied, got %q", string(raw))
	}
}

func TestCapkeeper_Defect2B_TypeAutoSingleStoppedVMNeverPretyped(t *testing.T) {
	bwBDF, _ := devices.ParsePF("0000:04:00.0")
	rh := newCapkeeperTestHost(t, "0000:04:00.0", []string{"0000:04:00.2", "0000:04:00.3"}, 0)

	// Even a single unambiguous stopped VM on a type=auto card must NOT be pre-typed:
	// nvidia-vgpu-vfio.ko default_vgpu_params handles vgpu_params at VM start!
	rh.AddFile("/etc/pve/qemu-server/200.conf", "machine: q35\nhostpci0: 0000:04:00.2,mdev=nvidia-1525,pcie=1\n")
	rh.AddFile("/etc/pve/qemu-server/201.conf", "machine: q35\nhostpci0: 0000:04:00.3,mdev=nvidia-1525,pcie=1\n")

	cfg := config.Default()
	cfg.BDFs = []devices.BDF{bwBDF}
	cfg.FRLPerCard[bwBDF] = config.FRLOff

	var out bytes.Buffer
	if err := RunRetype(context.Background(), rh, cfg, "", &out); err != nil {
		t.Fatalf("capkeeper RunRetype failed: %v", err)
	}
	for _, vf := range []string{"0000:04:00.2", "0000:04:00.3"} {
		if got, _ := sys.ReadTrimmed(rh, "/sys/bus/pci/devices/"+vf+"/nvidia/current_vgpu_type"); got != "0" {
			t.Fatalf("type=auto VF %s must stay type 0, got %q", vf, got)
		}
	}
}

func TestCapkeeper_ExplicitConfigOverridesPVETypes(t *testing.T) {
	bwBDF, _ := devices.ParsePF("0000:04:00.0")
	rh := newCapkeeperTestHost(t, "0000:04:00.0", []string{"0000:04:00.2", "0000:04:00.3"}, 0)

	// Stopped Proxmox VMs ask for 1519 and 1521, but explicit cfg pins card to 1525.
	rh.AddFile("/etc/pve/qemu-server/104.conf", "machine: q35\nhostpci0: 0000:04:00.2,mdev=nvidia-1519,pcie=1\n")
	rh.AddFile("/etc/pve/qemu-server/105.conf", "machine: q35\nhostpci0: 0000:04:00.3,mdev=nvidia-1521,pcie=1\n")

	cfg := config.Default()
	cfg.BDFs = []devices.BDF{bwBDF}
	cfg.TypePerCard[bwBDF] = 1525
	cfg.FRLPerCard[bwBDF] = config.FRLOff

	var out bytes.Buffer
	if err := RunRetype(context.Background(), rh, cfg, "", &out); err != nil {
		t.Fatalf("capkeeper RunRetype failed: %v", err)
	}

	for _, vf := range []string{"0000:04:00.2", "0000:04:00.3"} {
		if got, _ := sys.ReadTrimmed(rh, "/sys/bus/pci/devices/"+vf+"/nvidia/current_vgpu_type"); got != "1525" {
			t.Fatalf("VF %s expected explicit cfg type 1525 (overriding pveTypes), got %q", vf, got)
		}
	}
}

func TestCapkeeper_ExplicitVFTypesWithoutVFParamsStillRestores(t *testing.T) {
	bwBDF, _ := devices.ParsePF("0000:04:00.0")
	rh := newCapkeeperTestHost(t, "0000:04:00.0", []string{"0000:04:00.2", "0000:04:00.3"}, 0)

	cfg := config.Default()
	cfg.BDFs = []devices.BDF{bwBDF}
	cfg.VFTypesPerCard[bwBDF] = []int{1525, 1519}
	cfg.VFBAR1 = config.VFBAR1Off
	cfg.FRL = config.FRLDefault

	var out bytes.Buffer
	if err := RunRetype(context.Background(), rh, cfg, "", &out); err != nil {
		t.Fatalf("capkeeper RunRetype failed: %v", err)
	}
	if got, _ := sys.ReadTrimmed(rh, "/sys/bus/pci/devices/0000:04:00.2/nvidia/current_vgpu_type"); got != "1525" {
		t.Fatalf("VF0 expected restored vf_types[0]=1525, got %q", got)
	}
	if got, _ := sys.ReadTrimmed(rh, "/sys/bus/pci/devices/0000:04:00.3/nvidia/current_vgpu_type"); got != "1519" {
		t.Fatalf("VF1 expected restored vf_types[1]=1519, got %q", got)
	}
}

func TestCapkeeper_SingleVFAssignErrorWarnsAndContinues(t *testing.T) {
	bwBDF, _ := devices.ParsePF("0000:04:00.0")
	rh := newCapkeeperTestHost(t, "0000:04:00.0", []string{"0000:04:00.2", "0000:04:00.3"}, 0)

	// Simulate -EIO on VF0's current_vgpu_type write while VF1 succeeds.
	rh.failPaths["/sys/bus/pci/devices/0000:04:00.2/nvidia/current_vgpu_type"] = errors.New("input/output error")

	cfg := config.Default()
	cfg.BDFs = []devices.BDF{bwBDF}
	cfg.TypePerCard[bwBDF] = 1525
	cfg.FRLPerCard[bwBDF] = config.FRLOff

	var out bytes.Buffer
	if err := RunRetype(context.Background(), rh, cfg, "", &out); err != nil {
		t.Fatalf("capkeeper RunRetype must warn and return nil on single-VF error, got err=%v", err)
	}

	if !strings.Contains(out.String(), "warning:") || !strings.Contains(out.String(), "0000:04:00.2") || !strings.Contains(out.String(), "input/output error") {
		t.Fatalf("expected warning naming failed VF 0000:04:00.2 and error, got:\n%s", out.String())
	}
	// Remaining VF1 must still be restored and configured!
	if got, _ := sys.ReadTrimmed(rh, "/sys/bus/pci/devices/0000:04:00.3/nvidia/current_vgpu_type"); got != "1525" {
		t.Fatalf("expected VF1 restored to 1525 despite VF0 error, got %q", got)
	}
	if raw, _ := rh.ReadFile("/sys/bus/pci/devices/0000:04:00.3/nvidia/vgpu_params"); string(raw) != "frame_rate_limiter=0,linux_interrupt_optimization=1,override_bar1_size=1\n" {
		t.Fatalf("expected VF1 vgpu_params applied despite VF0 error, got %q", string(raw))
	}

	// Contrast: single-VF repairSingleVF MUST still return an error strictly.
	out.Reset()
	if err := RunRetype(context.Background(), rh, cfg, "0000:04:00.2", &out); err == nil {
		t.Fatalf("repairSingleVF must strictly return error on EIO, got nil")
	}
}
