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

// P1-1 regression: plain `geforce-sriov livepatch` (without --load-driver)
// must also acquire sys.RunLock and return ExitBusy when another instance runs.
func TestR2A_P1_1_PlainLivepatchAcquiresRunLock(t *testing.T) {
	h := sys.NewFakeHost()
	h.AddFile(config.DefaultConfigPath, "bdfs=0000:03:00.0\n")
	release, err := sys.RunLock(h)
	if err != nil {
		t.Fatalf("RunLock: %v", err)
	}
	defer release()

	var out, errBuf bytes.Buffer
	rc := run(context.Background(), h, &stubPatcher{}, []string{"livepatch"}, strings.NewReader(""), &out, &errBuf)
	if rc != status.ExitBusy {
		t.Fatalf("expected ExitBusy (%d) for plain livepatch when RunLock held, got %d (stderr=%s)", status.ExitBusy, rc, errBuf.String())
	}
}
