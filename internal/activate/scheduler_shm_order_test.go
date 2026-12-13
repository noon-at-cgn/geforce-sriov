// SPDX-License-Identifier: MIT

package activate

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/noon-at-cgn/geforce-sriov/internal/config"
	"github.com/noon-at-cgn/geforce-sriov/internal/devices"
	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
)

// TestLiveSchedulerAndHeterogeneousModeOrdering verifies that live transitions
// between Fixed Share uniform mode and Best Effort mixed-size mode coordinate
// VF zeroing, set-scheduler-state, and -shm 0/-shm 1 in the exact RM-required order.
func TestLiveSchedulerAndHeterogeneousModeOrdering(t *testing.T) {
	adaBDF := mustParseBDF(t, "0000:03:00.0")
	vfs3 := []string{"0000:03:00.4", "0000:03:00.5", "0000:03:00.6"}

	t.Run("fixed-share to mixed-size zeroes VFs then switches scheduler before -shm 1", func(t *testing.T) {
		fh := sys.NewFakeHost()
		addFakeCard(fh, fakeCardSpec{bdf: "0000:03:00.0", deviceID: 0x2783, hasSRIOV: true, totalVFs: 3, numVFs: 3, driver: "nvidia"})
		addFakeVFs(fh, "0000:03:00.0", vfs3, "nvidia", 941)
		for _, vf := range vfs3 {
			fh.AddFile("/sys/bus/pci/devices/"+vf+"/nvidia/placement_id", "65535\n")
		}
		fh.AddFile(config.TypeTableXMLPath, scaledAda12GXML)

		schedState := "Fixed Share"
		hetState := "Disabled"

		fh.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			if name != "nvidia-smi" {
				return sys.ExecResult{}, nil
			}
			joined := strings.Join(args, " ")
			switch {
			case strings.Contains(joined, "--query-gpu=pci.bus_id,memory.total"):
				return sys.ExecResult{Stdout: "00000000:03:00.0, 12282\n"}, nil
			case strings.Contains(joined, "-q -i"):
				return sys.ExecResult{Stdout: "    vGPU Heterogeneous Mode               : " + hetState + "\n"}, nil
			case strings.Contains(joined, "-ghm"):
				return sys.ExecResult{Stdout: "vGPU Heterogeneous Mode : " + hetState + "\n"}, nil
			case strings.Contains(joined, "-ss"):
				return sys.ExecResult{Stdout: "    Scheduler Policy : " + schedState + "\n"}, nil
			case strings.Contains(joined, "set-scheduler-state"):
				for _, vf := range vfs3 {
					if cur := readVFCurrentType(fh, mustParseBDF(t, vf)); cur != 0 {
						return sys.ExecResult{ExitCode: 1, Stderr: fmt.Sprintf("NV_ERR_IN_USE: %s still typed (%d)", vf, cur)}, nil
					}
				}
				if strings.Contains(joined, "-p 1") {
					schedState = "Best Effort"
				} else if strings.Contains(joined, "-p 2") {
					schedState = "Equal Share"
				} else if strings.Contains(joined, "-p 3") {
					schedState = "Fixed Share"
				}
				return sys.ExecResult{}, nil
			case strings.Contains(joined, "-shm 1"):
				for _, vf := range vfs3 {
					if cur := readVFCurrentType(fh, mustParseBDF(t, vf)); cur != 0 {
						return sys.ExecResult{ExitCode: 1, Stderr: fmt.Sprintf("NV_ERR_IN_USE: %s still typed (%d)", vf, cur)}, nil
					}
				}
				if schedState == "Fixed Share" {
					return sys.ExecResult{ExitCode: 1, Stderr: "NV_ERR_NOT_SUPPORTED: heterogeneous mode rejected under Fixed Share"}, nil
				}
				hetState = "Enabled"
				return sys.ExecResult{}, nil
			}
			return sys.ExecResult{}, nil
		}

		rec := &eventRecordHost{FakeHost: fh}
		cfg := config.Default()
		cfg.BDFs = []devices.BDF{adaBDF}
		cfg.VFs = 3
		cfg.Scheduler = config.SchedBestEffort
		cfg.VFTypesPerCard[adaBDF] = []int{942, 944, 945}

		var out bytes.Buffer
		if err := configureCardsVFs(context.Background(), rec, cfg, []CardInfo{InspectCard(rec, adaBDF)}, fastOpts(&out)); err != nil {
			t.Fatalf("fixed-share -> mixed-size transition failed: %v\nlog:\n%s\nevents:\n%v", err, out.String(), rec.events)
		}

		if schedState != "Best Effort" {
			t.Fatalf("final live scheduler = %q, want %q", schedState, "Best Effort")
		}
		if hetState != "Enabled" {
			t.Fatalf("final heterogeneous mode = %q, want %q", hetState, "Enabled")
		}

		lastZeroIdx := -1
		schedSetIdx := -1
		shm1Idx := -1
		firstAssignIdx := -1
		zeroCount := 0
		for i, ev := range rec.events {
			switch {
			case strings.Contains(ev, `current_vgpu_type="0"`):
				lastZeroIdx = i
				zeroCount++
			case strings.Contains(ev, "set-scheduler-state") && strings.Contains(ev, "-p 1"):
				if schedSetIdx < 0 {
					schedSetIdx = i
				}
			case strings.Contains(ev, "-shm 1"):
				if shm1Idx < 0 {
					shm1Idx = i
				}
			case strings.Contains(ev, ":current_vgpu_type=") && !strings.Contains(ev, `="0"`):
				if firstAssignIdx < 0 {
					firstAssignIdx = i
				}
			}
		}

		if zeroCount != 3 {
			t.Fatalf("expected all 3 VFs zeroed, got %d; events=%v", zeroCount, rec.events)
		}
		if schedSetIdx < 0 || shm1Idx < 0 || firstAssignIdx < 0 {
			t.Fatalf("missing expected events (lastZero=%d schedSet=%d shm1=%d firstAssign=%d); events=%v",
				lastZeroIdx, schedSetIdx, shm1Idx, firstAssignIdx, rec.events)
		}
		if !(lastZeroIdx < schedSetIdx && schedSetIdx < shm1Idx && shm1Idx < firstAssignIdx) {
			t.Fatalf("wrong event order: want zero(%d) < set-scheduler-state(%d) < -shm 1(%d) < assign(%d)\nevents:\n%v",
				lastZeroIdx, schedSetIdx, shm1Idx, firstAssignIdx, rec.events)
		}
	})

	t.Run("mixed-size to fixed-share zeroes VFs then runs -shm 0 before switching scheduler", func(t *testing.T) {
		fh := sys.NewFakeHost()
		addFakeCard(fh, fakeCardSpec{bdf: "0000:03:00.0", deviceID: 0x2783, hasSRIOV: true, totalVFs: 3, numVFs: 3, driver: "nvidia"})
		addFakeVFs(fh, "0000:03:00.0", vfs3, "nvidia", 942)
		fh.AddFile("/sys/bus/pci/devices/0000:03:00.5/nvidia/current_vgpu_type", "944\n")
		fh.AddFile("/sys/bus/pci/devices/0000:03:00.6/nvidia/current_vgpu_type", "945\n")

		schedState := "Best Effort"
		hetState := "Enabled"

		fh.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			if name != "nvidia-smi" {
				return sys.ExecResult{}, nil
			}
			joined := strings.Join(args, " ")
			switch {
			case strings.Contains(joined, "-q -i"):
				return sys.ExecResult{Stdout: "    vGPU Heterogeneous Mode               : " + hetState + "\n"}, nil
			case strings.Contains(joined, "-ghm"):
				return sys.ExecResult{Stdout: "vGPU Heterogeneous Mode : " + hetState + "\n"}, nil
			case strings.Contains(joined, "-ss"):
				return sys.ExecResult{Stdout: "    Scheduler Policy : " + schedState + "\n"}, nil
			case strings.Contains(joined, "-shm 0"):
				for _, vf := range vfs3 {
					if cur := readVFCurrentType(fh, mustParseBDF(t, vf)); cur != 0 {
						return sys.ExecResult{ExitCode: 1, Stderr: fmt.Sprintf("NV_ERR_IN_USE: %s still typed (%d)", vf, cur)}, nil
					}
				}
				hetState = "Disabled"
				return sys.ExecResult{}, nil
			case strings.Contains(joined, "set-scheduler-state"):
				for _, vf := range vfs3 {
					if cur := readVFCurrentType(fh, mustParseBDF(t, vf)); cur != 0 {
						return sys.ExecResult{ExitCode: 1, Stderr: fmt.Sprintf("NV_ERR_IN_USE: %s still typed (%d)", vf, cur)}, nil
					}
				}
				if strings.Contains(joined, "-p 3") && hetState == "Enabled" {
					return sys.ExecResult{ExitCode: 1, Stderr: "NV_ERR_NOT_SUPPORTED: Fixed Share rejected while heterogeneous mode is Enabled"}, nil
				}
				if strings.Contains(joined, "-p 3") {
					schedState = "Fixed Share"
				}
				return sys.ExecResult{}, nil
			}
			return sys.ExecResult{}, nil
		}

		rec := &eventRecordHost{FakeHost: fh}
		cfg := config.Default()
		cfg.BDFs = []devices.BDF{adaBDF}
		cfg.VFs = 3
		cfg.Scheduler = config.SchedFixedShare
		cfg.Type = 944

		var out bytes.Buffer
		if err := configureCardsVFs(context.Background(), rec, cfg, []CardInfo{InspectCard(rec, adaBDF)}, fastOpts(&out)); err != nil {
			t.Fatalf("mixed-size -> fixed-share transition failed: %v\nlog:\n%s\nevents:\n%v", err, out.String(), rec.events)
		}

		if hetState != "Disabled" {
			t.Fatalf("final heterogeneous mode = %q, want %q", hetState, "Disabled")
		}
		if schedState != "Fixed Share" {
			t.Fatalf("final live scheduler = %q, want %q", schedState, "Fixed Share")
		}
		for _, vf := range vfs3 {
			if cur := readVFCurrentType(fh, mustParseBDF(t, vf)); cur != 944 {
				t.Fatalf("%s: expected uniform type 944 after transition, got %d", vf, cur)
			}
		}

		lastZeroIdx := -1
		shm0Idx := -1
		schedSetIdx := -1
		firstAssignIdx := -1
		zeroCount := 0
		for i, ev := range rec.events {
			switch {
			case strings.Contains(ev, `current_vgpu_type="0"`):
				lastZeroIdx = i
				zeroCount++
			case strings.Contains(ev, "-shm 0"):
				if shm0Idx < 0 {
					shm0Idx = i
				}
			case strings.Contains(ev, "set-scheduler-state") && strings.Contains(ev, "-p 3"):
				if schedSetIdx < 0 {
					schedSetIdx = i
				}
			case strings.Contains(ev, `:current_vgpu_type="944"`):
				if firstAssignIdx < 0 {
					firstAssignIdx = i
				}
			}
		}

		if zeroCount != 3 {
			t.Fatalf("expected all 3 VFs zeroed, got %d; events=%v", zeroCount, rec.events)
		}
		if shm0Idx < 0 || schedSetIdx < 0 || firstAssignIdx < 0 {
			t.Fatalf("missing expected events (lastZero=%d shm0=%d schedSet=%d firstAssign=%d); events=%v",
				lastZeroIdx, shm0Idx, schedSetIdx, firstAssignIdx, rec.events)
		}
		if !(lastZeroIdx < shm0Idx && shm0Idx < schedSetIdx && schedSetIdx < firstAssignIdx) {
			t.Fatalf("wrong event order: want zero(%d) < -shm 0(%d) < set-scheduler-state(%d) < assign(%d)\nevents:\n%v",
				lastZeroIdx, shm0Idx, schedSetIdx, firstAssignIdx, rec.events)
		}
	})
}
