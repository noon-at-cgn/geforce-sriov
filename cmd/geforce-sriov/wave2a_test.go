// SPDX-License-Identifier: MIT

package main

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/noon-at-cgn/geforce-sriov/internal/config"
	"github.com/noon-at-cgn/geforce-sriov/internal/status"
	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
)

// P0-4: livepatch --load-driver acquires sys.RunLock before bootHealIfNeeded.
func TestWave2A_P0_4_LivepatchBootHealAcquiresRunLock(t *testing.T) {
	h := sys.NewFakeHost()
	h.AddFile(config.DefaultConfigPath, "bdfs=0000:03:00.0\n")
	unlock, err := sys.RunLock(h)
	if err != nil {
		t.Fatalf("RunLock: %v", err)
	}
	defer unlock()

	var out, errBuf bytes.Buffer
	rc := run(context.Background(), h, &stubPatcher{}, []string{"livepatch", "--load-driver"}, strings.NewReader(""), &out, &errBuf)
	if rc != status.ExitBusy {
		t.Fatalf("expected ExitBusy (%d) when RunLock held before bootHealIfNeeded, got %d (stderr=%s)", status.ExitBusy, rc, errBuf.String())
	}
}

// P1-17: runRebuild fails closed on syntax error in /etc/geforce-sriov/config or
// missing explicit --config path instead of silently falling back to config.Default().
func TestWave2A_P1_17_RebuildFailsClosedOnBadConfig(t *testing.T) {
	t.Run("broken_default_config", func(t *testing.T) {
		h := sys.NewFakeHost()
		h.AddFile(config.DefaultConfigPath, "not-a-valid-line-without-equals\n")
		var out, errBuf bytes.Buffer
		rc := run(context.Background(), h, &stubPatcher{}, []string{"rebuild", "--dry-run"}, strings.NewReader(""), &out, &errBuf)
		if rc != status.ExitRefused {
			t.Fatalf("expected ExitRefused on broken default config, got rc=%d stderr=%s", rc, errBuf.String())
		}
	})

	t.Run("missing_explicit_config", func(t *testing.T) {
		h := sys.NewFakeHost()
		var out, errBuf bytes.Buffer
		rc := run(context.Background(), h, &stubPatcher{}, []string{"rebuild", "--dry-run", "--config", "/etc/geforce-sriov/does-not-exist"}, strings.NewReader(""), &out, &errBuf)
		if rc != status.ExitRefused {
			t.Fatalf("expected ExitRefused on missing explicit --config, got rc=%d stderr=%s", rc, errBuf.String())
		}
	})
}

// P2-13: retype accepts --config PATH.
func TestWave2A_P2_13_RetypeAcceptsConfigFlag(t *testing.T) {
	h := sys.NewFakeHost()
	h.AddFile("/tmp/custom-gs.conf", "bdfs=0000:03:00.0\n")
	var out, errBuf bytes.Buffer
	rc := run(context.Background(), h, &stubPatcher{}, []string{"retype", "--config", "/tmp/custom-gs.conf"}, strings.NewReader(""), &out, &errBuf)
	if rc != status.ExitOK {
		t.Fatalf("retype --config rc=%d, want 0 (stderr=%s)", rc, errBuf.String())
	}
}
