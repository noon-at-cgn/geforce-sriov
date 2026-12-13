// SPDX-License-Identifier: MIT

package config

import (
	"fmt"
	"strings"
	"testing"
)

func TestWave2A_ConfigMaxKeysD3ColdAndValidation(t *testing.T) {
	if MaxConfigKeys != 512 {
		t.Fatalf("MaxConfigKeys = %d, want 512", MaxConfigKeys)
	}

	// d3cold accepts auto, on, and off symmetrically.
	for _, tc := range []struct {
		val     string
		wantOff bool
	}{
		{val: "off", wantOff: true},
		{val: "on", wantOff: false},
		{val: "auto", wantOff: false},
	} {
		res, err := Parse([]byte("d3cold=" + tc.val + "\n"))
		if err != nil {
			t.Fatalf("Parse(d3cold=%s): %v", tc.val, err)
		}
		if res.Config.D3ColdOff != tc.wantOff {
			t.Fatalf("d3cold=%s: D3ColdOff = %v, want %v", tc.val, res.Config.D3ColdOff, tc.wantOff)
		}
	}

	// Validate rejects global frame_rate_cap=off + equal-share even when BDFs is empty.
	cfg := Default()
	cfg.BDFs = nil
	cfg.FRL = FRLOff
	cfg.Scheduler = SchedEqualShare
	if err := cfg.Validate(); err == nil {
		t.Fatalf("expected Validate to reject global frame_rate_cap=off with equal-share when BDFs is empty")
	}

	// Format rejects invalid FRL value instead of silently dropping it.
	badFRL := Default()
	badFRL.FRL = FRLMode("bogus")
	if _, err := Format(badFRL); err == nil {
		t.Fatalf("expected Format to reject invalid FRL %q", badFRL.FRL)
	}

	// Parse warns when key count exceeds MaxConfigKeys.
	var b strings.Builder
	for i := 0; i <= MaxConfigKeys; i++ {
		fmt.Fprintf(&b, "custom_key_%03d=1\n", i)
	}
	res, err := Parse([]byte(b.String()))
	if err != nil {
		t.Fatalf("Parse(>MaxConfigKeys): %v", err)
	}
	foundLimitWarn := false
	for _, w := range res.Warnings {
		if strings.Contains(w, "exceeds hook limit") {
			foundLimitWarn = true
			break
		}
	}
	if !foundLimitWarn {
		t.Fatalf("expected warning about exceeding hook key limit %d, got %v", MaxConfigKeys, res.Warnings)
	}
}
