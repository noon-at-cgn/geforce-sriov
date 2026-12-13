// SPDX-License-Identifier: MIT

package status

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/noon-at-cgn/geforce-sriov/internal/config"
	"github.com/noon-at-cgn/geforce-sriov/internal/devices"
	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
)

func TestBlindAudit_P1_4_LinuxGuestProbeTimeoutAndOrdering(t *testing.T) {
	if guestProbeTimeoutLinux != 5*time.Second {
		t.Fatalf("expected guestProbeTimeoutLinux=5s, got %v", guestProbeTimeoutLinux)
	}
	dmesgIdx := strings.Index(reportLinuxProbeSH, "dmesg")
	smiIdx := strings.Index(reportLinuxProbeSH, "nvidia-smi")
	if dmesgIdx < 0 || smiIdx < 0 || dmesgIdx > smiIdx {
		t.Fatalf("expected dmesg before nvidia-smi in reportLinuxProbeSH (dmesg=%d, nvidia-smi=%d)", dmesgIdx, smiIdx)
	}
	if !strings.Contains(reportLinuxProbeSH, "timeout 2 nvidia-smi") {
		t.Fatalf("expected reportLinuxProbeSH to wrap nvidia-smi with timeout 2")
	}

	// Execute reportLinuxProbeSH with a stubbed dmesg and a timeout wrapper simulating a hung nvidia-smi:
	// verify dmesg lines are still captured cleanly and timeout 2 nvidia-smi is invoked after dmesg.
	binDir := t.TempDir()
	logFile := filepath.Join(binDir, "timeout.log")
	writeStub := func(name, body string) {
		p := filepath.Join(binDir, name)
		if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body), 0o755); err != nil {
			t.Fatalf("write stub %s: %v", name, err)
		}
	}
	writeStub("dmesg", "echo '[12.34] NVRM: Xid (PCI:0000:01:00): 79, GPU has fallen off the bus.'\n")
	writeStub("nvidia-smi", "sleep 30\n")
	writeStub("timeout", "echo \"$*\" > '"+logFile+"'\nexit 124\n")

	cmd := exec.Command("/bin/sh", "-c", reportLinuxProbeSH)
	cmd.Env = []string{"PATH=" + binDir + ":/usr/bin:/bin"}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("reportLinuxProbeSH failed: %v\noutput:\n%s", err, string(out))
	}
	text := string(out)
	if !strings.Contains(text, "guest_os=linux") {
		t.Fatalf("missing guest_os=linux in output:\n%s", text)
	}
	if !strings.Contains(text, "dmesg=[12.34] NVRM: Xid (PCI:0000:01:00): 79") {
		t.Fatalf("missing guest dmesg Xid line when nvidia-smi hangs:\n%s", text)
	}
	tlog, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatalf("timeout stub was not invoked: %v", err)
	}
	if !strings.HasPrefix(strings.TrimSpace(string(tlog)), "2 nvidia-smi --query-gpu=") {
		t.Fatalf("unexpected timeout invocation: %q", string(tlog))
	}
}

func TestBlindAudit_P2_4_WedgedGPUTimeoutShortCircuitAndSingleCheck(t *testing.T) {
	ctx := context.Background()
	pf1, err := devices.ParseBDF("0000:01:00.0")
	if err != nil {
		t.Fatal(err)
	}
	pf2, err := devices.ParseBDF("0000:02:00.0")
	if err != nil {
		t.Fatal(err)
	}

	t.Run("readLiveHeterogeneousMode-short-circuits-on-timeout", func(t *testing.T) {
		h := sys.NewFakeHost()
		calls := 0
		h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			if name == "nvidia-smi" {
				calls++
				return sys.ExecResult{}, context.DeadlineExceeded
			}
			return sys.ExecResult{}, nil
		}
		if mode, ok := readLiveHeterogeneousMode(ctx, h, pf1); ok || mode != "" {
			t.Fatalf("expected unavailable on timeout, got %q %v", mode, ok)
		}
		if calls != 1 {
			t.Fatalf("expected exactly 1 nvidia-smi call on timeout (no -ghm fallback), got %d", calls)
		}
	})

	t.Run("readLiveHeterogeneousMode-keeps-ghm-fallback-on-nonzero-exit", func(t *testing.T) {
		h := sys.NewFakeHost()
		calls := 0
		h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			if name == "nvidia-smi" {
				calls++
				if len(args) >= 1 && args[0] == "-q" {
					return sys.ExecResult{ExitCode: 1}, nil
				}
				return sys.ExecResult{Stdout: "vGPU Heterogeneous Mode : Enabled\n"}, nil
			}
			return sys.ExecResult{}, nil
		}
		mode, ok := readLiveHeterogeneousMode(ctx, h, pf1)
		if !ok || mode != "Enabled" {
			t.Fatalf("expected Enabled from -ghm fallback, got %q %v", mode, ok)
		}
		if calls != 2 {
			t.Fatalf("expected 2 nvidia-smi calls (-q then -ghm), got %d", calls)
		}
	})

	setupDualGPUHost := func(h *sys.FakeHost) {
		h.Kernel = "6.8.12-test"
		h.AddFile("/etc/geforce-sriov/config", strings.Join([]string{
			"bdfs=0000:01:00.0,0000:02:00.0",
			"vfs=2",
			"host_cuda=on",
		}, "\n")+"\n")
		h.AddFile("/sys/module/nvidia/version", "620.70.04\n")
		h.AddFile("/sys/module/nvidia/parameters/NVreg_EnableGpuFirmware", "0\n")
		for _, pf := range []devices.BDF{pf1, pf2} {
			base := "/sys/bus/pci/devices/" + pf.String()
			h.AddFile(base+"/vendor", "0x10de\n")
			h.AddFile(base+"/device", "0x2783\n")
			h.AddFile(base+"/class", "0x030000\n")
			h.AddFile(base+"/sriov_totalvfs", "16\n")
			h.AddFile(base+"/sriov_numvfs", "2\n")
			h.AddSymlink(base+"/driver", "/sys/bus/pci/drivers/nvidia")
			for i, fn := range []string{"4", "5"} {
				vfStr := pf.String()[:len(pf.String())-1] + fn
				h.AddSymlink(base+"/virtfn"+string(rune('0'+i)), "../"+vfStr)
				h.AddFile("/sys/bus/pci/devices/"+vfStr+"/vendor", "0x10de\n")
				h.AddSymlink("/sys/bus/pci/devices/"+vfStr+"/driver", "/sys/bus/pci/drivers/nvidia")
				h.AddFile("/sys/bus/pci/devices/"+vfStr+"/power/control", "on\n")
				h.AddFile("/sys/bus/pci/devices/"+vfStr+"/nvidia/current_vgpu_type", "1519\n")
			}
		}
	}

	t.Run("RunReport-wedged-gpu-short-circuits-after-first-timeout", func(t *testing.T) {
		h := sys.NewFakeHost()
		setupDualGPUHost(h)
		smiCalls := 0
		h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			if name == "nvidia-smi" {
				smiCalls++
				return sys.ExecResult{}, context.DeadlineExceeded
			}
			return sys.ExecResult{ExitCode: 1}, nil
		}

		var out, errBuf bytes.Buffer
		rc := RunReport(ctx, h, ReportOptions{NoGuestProbe: true}, &out, &errBuf)
		if rc != ExitOK {
			t.Fatalf("RunReport failed (rc=%d): stderr=%s", rc, errBuf.String())
		}
		if smiCalls != 1 {
			t.Fatalf("expected RunReport to stop calling nvidia-smi after first timeout (1 call), got %d", smiCalls)
		}
		txt := out.String()
		if !strings.Contains(txt, "=== status --verbose ===") || !strings.Contains(txt, "=== check ===") {
			t.Fatalf("RunReport missing expected sections:\n%s", txt)
		}
		if !strings.Contains(txt, "(nvidia-smi vgpu -q timed out after 10s)") {
			t.Fatalf("RunReport missing nvidia-smi vgpu -q timeout note:\n%s", txt)
		}
	})

	t.Run("RunReport-evaluates-check-only-once-on-healthy-host", func(t *testing.T) {
		h := sys.NewFakeHost()
		setupDualGPUHost(h)
		schedCalls := 0
		h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			if name == "nvidia-smi" {
				joined := strings.Join(args, " ")
				if strings.Contains(joined, "-ss") {
					schedCalls++
					return sys.ExecResult{Stdout: "Scheduler Policy : Best Effort\n"}, nil
				}
				if len(args) >= 1 && args[0] == "-q" {
					return sys.ExecResult{Stdout: "vGPU Heterogeneous Mode : Enabled\n"}, nil
				}
				return sys.ExecResult{Stdout: "Live Migration : Supported\n"}, nil
			}
			return sys.ExecResult{ExitCode: 1}, nil
		}

		var out, errBuf bytes.Buffer
		rc := RunReport(ctx, h, ReportOptions{NoGuestProbe: true}, &out, &errBuf)
		if rc != ExitOK {
			t.Fatalf("RunReport failed (rc=%d): stderr=%s", rc, errBuf.String())
		}
		// 2 GPUs, EvaluateCheck runs once -> exactly 2 scheduler probes, NOT 4.
		if schedCalls != 2 {
			t.Fatalf("expected EvaluateCheck to run once across 2 GPUs (2 -ss probes), got %d\nreport:\n%s", schedCalls, out.String())
		}
		_ = config.SchedBestEffort
	})
}
