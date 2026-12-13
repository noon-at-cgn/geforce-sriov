// SPDX-License-Identifier: MIT

package sys

import (
	"reflect"
	"testing"
)

func TestHasSystemdDefaultAndRemoved(t *testing.T) {
	h := NewFakeHost()
	if !HasSystemd(h) {
		t.Fatalf("expected NewFakeHost to report HasSystemd=true by default")
	}
	delete(h.Dirs, "/run/systemd/system")
	if HasSystemd(h) {
		t.Fatalf("expected HasSystemd=false after deleting /run/systemd/system")
	}
	// Regular file at /run/systemd/system must not count as a directory.
	h.AddFile("/run/systemd/system", "not a dir")
	if HasSystemd(h) {
		t.Fatalf("expected HasSystemd=false when /run/systemd/system is a regular file")
	}
}

func TestIsUnraidAndVersion(t *testing.T) {
	h := NewFakeHost()
	if IsUnraid(h) {
		t.Fatalf("expected default FakeHost to report IsUnraid=false")
	}
	if v := UnraidVersion(h); v != "" {
		t.Fatalf("expected empty UnraidVersion, got %q", v)
	}

	// Detect via /etc/unraid-version.
	h.AddFile("/etc/unraid-version", "# Unraid release\nversion=\"7.1.4\"\n")
	if !IsUnraid(h) {
		t.Fatalf("expected IsUnraid=true with /etc/unraid-version present")
	}
	if got := UnraidVersion(h); got != "7.1.4" {
		t.Fatalf("UnraidVersion = %q, want 7.1.4", got)
	}

	// Single-quoted and unquoted versions.
	h.AddFile("/etc/unraid-version", "version='6.12.14'\r\n")
	if got := UnraidVersion(h); got != "6.12.14" {
		t.Fatalf("UnraidVersion single-quoted = %q, want 6.12.14", got)
	}
	h.AddFile("/etc/unraid-version", "version=7.0.1\n")
	if got := UnraidVersion(h); got != "7.0.1" {
		t.Fatalf("UnraidVersion unquoted = %q, want 7.0.1", got)
	}

	// Detect via -Unraid kernel release even without /etc/unraid-version.
	h2 := NewFakeHost()
	h2.Kernel = "6.12.24-Unraid"
	if !IsUnraid(h2) {
		t.Fatalf("expected IsUnraid=true for kernel %q", h2.Kernel)
	}
	if got := UnraidVersion(h2); got != "" {
		t.Fatalf("expected empty UnraidVersion without /etc/unraid-version, got %q", got)
	}
}

func TestFindPIDsByComm(t *testing.T) {
	h := NewFakeHost()
	h.AddFile("/proc/1/comm", "init\n")
	h.AddFile("/proc/420/comm", "nvidia-vgpu-mgr\n")
	h.AddFile("/proc/123/comm", "nvidia-vgpu-mgr\n")
	h.AddFile("/proc/999/comm", "nvidia-vgpud\n")
	h.AddFile("/proc/self/comm", "nvidia-vgpu-mgr\n")
	h.AddFile("/proc/notapid/comm", "nvidia-vgpu-mgr\n")

	got := FindPIDsByComm(h, "nvidia-vgpu-mgr")
	want := []int{123, 420}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("FindPIDsByComm = %v, want %v", got, want)
	}

	if got := FindPIDsByComm(h, "nonexistent"); len(got) != 0 {
		t.Fatalf("FindPIDsByComm(nonexistent) = %v, want empty", got)
	}
}

func TestOpenSUSEDetectionAndHeaderPackage(t *testing.T) {
	cases := []struct {
		name           string
		osRelease      string
		wantOpenSUSE   bool
		wantTumbleweed bool
	}{
		{
			name:           "tumbleweed",
			osRelease:      "ID=\"opensuse-tumbleweed\"\nID_LIKE=\"opensuse suse\"\nPRETTY_NAME=\"openSUSE Tumbleweed\"\n",
			wantOpenSUSE:   true,
			wantTumbleweed: true,
		},
		{
			name:           "leap",
			osRelease:      "ID=\"opensuse-leap\"\nID_LIKE=\"suse opensuse\"\nVERSION_ID=\"15.6\"\n",
			wantOpenSUSE:   true,
			wantTumbleweed: false,
		},
		{
			name:           "opensuse-generic",
			osRelease:      "ID=opensuse\n",
			wantOpenSUSE:   true,
			wantTumbleweed: false,
		},
		{
			name:           "sles",
			osRelease:      "ID=\"sles\"\nID_LIKE=\"suse\"\n",
			wantOpenSUSE:   true,
			wantTumbleweed: false,
		},
		{
			name:           "fedora",
			osRelease:      "ID=fedora\nVERSION_ID=42\n",
			wantOpenSUSE:   false,
			wantTumbleweed: false,
		},
		{
			name:           "debian",
			osRelease:      "ID=debian\n",
			wantOpenSUSE:   false,
			wantTumbleweed: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := NewFakeHost()
			h.AddFile("/etc/os-release", tc.osRelease)
			if got := IsOpenSUSE(h); got != tc.wantOpenSUSE {
				t.Fatalf("IsOpenSUSE = %v, want %v", got, tc.wantOpenSUSE)
			}
			if got := IsOpenSUSETumbleweed(h); got != tc.wantTumbleweed {
				t.Fatalf("IsOpenSUSETumbleweed = %v, want %v", got, tc.wantTumbleweed)
			}
		})
	}

	// Fallback to /usr/lib/os-release and /etc/SuSE-release.
	hUsr := NewFakeHost()
	hUsr.AddFile("/usr/lib/os-release", "ID=opensuse-tumbleweed\n")
	if !IsOpenSUSE(hUsr) || !IsOpenSUSETumbleweed(hUsr) {
		t.Fatalf("expected /usr/lib/os-release fallback to detect openSUSE Tumbleweed")
	}

	hLegacy := NewFakeHost()
	hLegacy.AddFile("/etc/SuSE-release", "openSUSE 15.6\n")
	if !IsOpenSUSE(hLegacy) {
		t.Fatalf("expected /etc/SuSE-release fallback to detect openSUSE")
	}

	if IsOpenSUSE(nil) || IsOpenSUSETumbleweed(nil) {
		t.Fatalf("expected nil host to return false")
	}

	headerCases := []struct {
		kver string
		want string
	}{
		{"6.12.1-1-default", "kernel-default-devel"},
		{"6.6.60-1-longterm", "kernel-longterm-devel"},
		{"6.12.0-rc5-vanilla", "kernel-vanilla-devel"},
		{"6.12.1-1-preempt", "kernel-preempt-devel"},
		{"6.12.1-1-rt", "kernel-rt-devel"},
		{"6.12.1-1-pae", "kernel-pae-devel"},
		{"6.12.1", "kernel-default-devel"},
	}
	for _, tc := range headerCases {
		if got := OpenSUSEHeaderPackage(tc.kver); got != tc.want {
			t.Errorf("OpenSUSEHeaderPackage(%q) = %q, want %q", tc.kver, got, tc.want)
		}
	}
}
