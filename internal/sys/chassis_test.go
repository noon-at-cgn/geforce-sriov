// SPDX-License-Identifier: MIT

package sys

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"
)

func TestIsPortableChassis(t *testing.T) {
	if IsPortableChassis(nil) {
		t.Fatalf("expected nil host to return false")
	}

	// All portable SMBIOS chassis codes must return true.
	for _, code := range []int{8, 9, 10, 11, 14, 30, 31, 32} {
		h := NewFakeHost()
		h.AddFile("/sys/class/dmi/id/chassis_type", strconv.Itoa(code)+"\n")
		if !IsPortableChassis(h) {
			t.Errorf("chassis_type=%d: IsPortableChassis = false, want true", code)
		}
	}

	// Explicit desktop/server/rackmount codes must return false even if BAT* is present (e.g. UPS/HID).
	for _, code := range []int{3, 4, 5, 6, 7, 13, 15, 17, 23, 24, 25, 28, 29} {
		h := NewFakeHost()
		h.AddFile("/sys/class/dmi/id/chassis_type", strconv.Itoa(code)+"\n")
		_ = h.MkdirAll("/sys/class/power_supply/BAT0", 0o755)
		if IsPortableChassis(h) {
			t.Errorf("chassis_type=%d with BAT0: IsPortableChassis = true, want false", code)
		}
	}

	// Missing chassis_type or generic code (2 = Unknown) falls back to /sys/class/power_supply/BAT*.
	hBat := NewFakeHost()
	_ = hBat.MkdirAll("/sys/class/power_supply/AC", 0o755)
	_ = hBat.MkdirAll("/sys/class/power_supply/BAT1", 0o755)
	if !IsPortableChassis(hBat) {
		t.Fatalf("missing chassis_type + BAT1: expected IsPortableChassis=true")
	}

	hGeneric := NewFakeHost()
	hGeneric.AddFile("/sys/class/dmi/id/chassis_type", "2\n")
	_ = hGeneric.MkdirAll("/sys/class/power_supply/BAT0", 0o755)
	if !IsPortableChassis(hGeneric) {
		t.Fatalf("chassis_type=2 + BAT0: expected IsPortableChassis=true")
	}

	// No chassis_type and only AC supply -> false.
	hACOnly := NewFakeHost()
	_ = hACOnly.MkdirAll("/sys/class/power_supply/ADP1", 0o755)
	if IsPortableChassis(hACOnly) {
		t.Fatalf("AC-only host: expected IsPortableChassis=false")
	}
}

func TestIsPortableChassisAtRoot(t *testing.T) {
	tmp := t.TempDir()
	dmiDir := filepath.Join(tmp, "class", "dmi", "id")
	if err := os.MkdirAll(dmiDir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dmiDir, "chassis_type"), []byte("10\n"), 0o644); err != nil {
		t.Fatalf("write chassis_type: %v", err)
	}
	if !IsPortableChassisAt(tmp) {
		t.Fatalf("IsPortableChassisAt(notebook) = false, want true")
	}
	if err := os.WriteFile(filepath.Join(dmiDir, "chassis_type"), []byte("3\n"), 0o644); err != nil {
		t.Fatalf("write desktop chassis_type: %v", err)
	}
	if IsPortableChassisAt(tmp) {
		t.Fatalf("IsPortableChassisAt(desktop) = true, want false")
	}
}
