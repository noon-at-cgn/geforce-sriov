// SPDX-License-Identifier: MIT

package sys

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestWave2A_FindPIDsByCommSkipsZombies(t *testing.T) {
	fh := NewFakeHost()
	// Live sleeping daemon -> included.
	fh.AddFile("/proc/101/comm", "nvidia-vgpu-mgr\n")
	fh.AddFile("/proc/101/stat", "101 (nvidia-vgpu-mgr) S 1 101 101 0 -1 4194304\n")
	// Zombie daemon (state Z) -> MUST be excluded.
	fh.AddFile("/proc/102/comm", "nvidia-vgpu-mgr\n")
	fh.AddFile("/proc/102/stat", "102 (nvidia-vgpu-mgr) Z 1 102 102 0 -1 4194304\n")
	// Dead daemon (state X) -> MUST be excluded.
	fh.AddFile("/proc/103/comm", "nvidia-vgpu-mgr\n")
	fh.AddFile("/proc/103/stat", "103 (nvidia-vgpu-mgr) X 1 103 103 0 -1 4194304\n")
	// Process name containing parentheses in stat -> live state R parsed after last ')'.
	fh.AddFile("/proc/104/comm", "nvidia-vgpu-mgr\n")
	fh.AddFile("/proc/104/stat", "104 (nvidia (mgr)) R 1 104 104 0 -1 4194304\n")

	got := FindPIDsByComm(fh, "nvidia-vgpu-mgr")
	want := []int{101, 104}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("FindPIDsByComm = %v, want %v", got, want)
	}
}

func TestWave2A_AtomicWriteFileSyncsParentAndReplaces(t *testing.T) {
	dir := t.TempDir()
	dst := filepath.Join(dir, "state.conf")
	if err := AtomicWriteFile(dst, []byte("first\n"), 0o644); err != nil {
		t.Fatalf("AtomicWriteFile first: %v", err)
	}
	if err := AtomicWriteFile(dst, []byte("second\n"), 0o600); err != nil {
		t.Fatalf("AtomicWriteFile second: %v", err)
	}
	got, err := os.ReadFile(dst)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if string(got) != "second\n" {
		t.Fatalf("content = %q, want second", string(got))
	}
}
