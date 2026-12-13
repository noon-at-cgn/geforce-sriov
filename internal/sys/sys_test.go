package sys

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestFakeHostFSAndSymlinks(t *testing.T) {
	h := NewFakeHost()
	if err := h.WriteFile("/etc/geforce-sriov/config", []byte("bdfs=0000:03:00.0\n"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	got, err := ReadTrimmed(h, "/etc/geforce-sriov/config")
	if err != nil || got != "bdfs=0000:03:00.0" {
		t.Fatalf("ReadTrimmed = %q, %v", got, err)
	}

	if err := h.Symlink("/etc/geforce-sriov/config", "/etc/geforce-sriov/link"); err != nil {
		t.Fatalf("Symlink: %v", err)
	}
	target, err := h.Readlink("/etc/geforce-sriov/link")
	if err != nil || target != "/etc/geforce-sriov/config" {
		t.Fatalf("Readlink = %q, %v", target, err)
	}
	lfi, err := h.Lstat("/etc/geforce-sriov/link")
	if err != nil || lfi.Mode()&fs.ModeSymlink == 0 {
		t.Fatalf("Lstat symlink failed: %v, %v", lfi, err)
	}
	rp, err := h.Realpath("/etc/geforce-sriov/link")
	if err != nil || rp != "/etc/geforce-sriov/config" {
		t.Fatalf("Realpath = %q, %v", rp, err)
	}
	viaLink, err := h.ReadFile("/etc/geforce-sriov/link")
	if err != nil || string(viaLink) != "bdfs=0000:03:00.0\n" {
		t.Fatalf("ReadFile via symlink = %q, %v", viaLink, err)
	}

	entries, err := h.ReadDir("/etc/geforce-sriov")
	if err != nil || len(entries) != 2 {
		t.Fatalf("ReadDir = %v, %v", entries, err)
	}
	matches, err := h.Glob("/etc/geforce-sriov/*")
	if err != nil || len(matches) != 2 {
		t.Fatalf("Glob = %v, %v", matches, err)
	}

	if err := h.Rename("/etc/geforce-sriov/config", "/etc/geforce-sriov/config.bak"); err != nil {
		t.Fatalf("Rename: %v", err)
	}
	if _, err := h.Stat("/etc/geforce-sriov/config"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("expected old path gone, got %v", err)
	}
	if err := h.RemoveAll("/etc/geforce-sriov"); err != nil {
		t.Fatalf("RemoveAll: %v", err)
	}
	if _, err := h.Stat("/etc/geforce-sriov/config.bak"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("expected dir removed, got %v", err)
	}
}

func TestFakeHostExecSleepLockAndSHA(t *testing.T) {
	h := NewFakeHost()
	h.AddFile("/tmp/test.bin", "hello world")
	sum, err := FileSHA256(h, "/tmp/test.bin")
	if err != nil {
		t.Fatalf("FileSHA256: %v", err)
	}
	wantSum := sha256.Sum256([]byte("hello world"))
	if sum != hex.EncodeToString(wantSum[:]) {
		t.Fatalf("sha256 = %s, want %x", sum, wantSum)
	}

	h.ExecHandler = func(name string, args []string) (ExecResult, error) {
		return ExecResult{Stdout: "ok\n", ExitCode: 0}, nil
	}
	res, err := h.Run(context.Background(), "nvidia-smi", "-L")
	if err != nil || res.Stdout != "ok\n" || len(h.Calls) != 1 || h.Calls[0].Name != "nvidia-smi" {
		t.Fatalf("Run unexpected: res=%+v err=%v calls=%+v", res, err, h.Calls)
	}

	start := h.Now()
	h.Sleep(5 * time.Second)
	if h.SleepDuration != 5*time.Second || !h.Now().Equal(start.Add(5*time.Second)) {
		t.Fatalf("Sleep tracking broken: dur=%v now=%v", h.SleepDuration, h.Now())
	}

	rel, err := RunLock(h)
	if err != nil {
		t.Fatalf("RunLock: %v", err)
	}
	if _, err := RunLock(h); !errors.Is(err, ErrBusy) {
		t.Fatalf("second RunLock = %v, want ErrBusy", err)
	}
	rel()
	rel2, err := RunLock(h)
	if err != nil {
		t.Fatalf("RunLock after release: %v", err)
	}
	rel2()
}

func TestRealHostAtomicWriteAndFlock(t *testing.T) {
	dir := t.TempDir()
	h := NewRealHost("", dir)

	target := filepath.Join(dir, "sample.conf")
	if err := h.AtomicWriteFile(target, []byte("ari=on\n"), 0o640); err != nil {
		t.Fatalf("AtomicWriteFile: %v", err)
	}
	fi, err := h.Stat(target)
	if err != nil {
		t.Fatalf("Stat: %v", err)
	}
	if fi.Mode().Perm() != 0o640 {
		t.Fatalf("perm = %o, want 0640", fi.Mode().Perm())
	}
	got, err := ReadTrimmed(h, target)
	if err != nil || got != "ari=on" {
		t.Fatalf("ReadTrimmed = %q, %v", got, err)
	}

	// Verify no temp files left behind.
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 1 {
		t.Fatalf("expected 1 file in dir, got %d (%v)", len(entries), err)
	}

	// Test real flock contention via RunLock.
	rel, err := RunLock(h)
	if err != nil {
		t.Fatalf("real RunLock: %v", err)
	}
	if _, err := RunLock(h); !errors.Is(err, ErrBusy) {
		t.Fatalf("real second RunLock = %v, want ErrBusy", err)
	}
	rel()
	rel2, err := RunLock(h)
	if err != nil {
		t.Fatalf("real RunLock after release: %v", err)
	}
	rel2()

	// KernelRelease via syscall.Uname.
	krel, err := UnameRelease(h)
	if err != nil || krel == "" {
		t.Fatalf("UnameRelease = %q, %v", krel, err)
	}
}

func TestRealHostRun(t *testing.T) {
	h := NewRealHost("", "")
	res, err := h.Run(context.Background(), "sh", "-c", "printf hello; printf err >&2")
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Stdout != "hello" || res.Stderr != "err" || res.ExitCode != 0 {
		t.Fatalf("unexpected Run result: %+v", res)
	}

	resFail, err := h.Run(context.Background(), "sh", "-c", "exit 7")
	if err == nil || resFail.ExitCode != 7 {
		t.Fatalf("expected exit 7, got res=%+v err=%v", resFail, err)
	}
}

func TestAtomicWriteFileChmodToleranceOnVFATOnly(t *testing.T) {
	origStatfs := statfsType
	origChmod := chmodFile
	t.Cleanup(func() {
		statfsType = origStatfs
		chmodFile = origChmod
	})

	// 1. VFAT (MSDOS_SUPER_MAGIC = 0x4d44) tolerates EPERM and ENOTSUP on Chmod.
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"vfat_eperm", &os.PathError{Op: "chmod", Path: "tmp", Err: syscall.EPERM}},
		{"vfat_enotsup", &os.PathError{Op: "chmod", Path: "tmp", Err: syscall.ENOTSUP}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			statfsType = func(string) (uint64, error) { return msdosSuperMagic, nil }
			chmodFile = func(*os.File, fs.FileMode) error { return tc.err }

			target := filepath.Join(dir, "go")
			if err := AtomicWriteFile(target, []byte("#!/bin/bash\n"), 0o755); err != nil {
				t.Fatalf("expected VFAT AtomicWriteFile to tolerate %v, got: %v", tc.err, err)
			}
			got, err := os.ReadFile(target)
			if err != nil || string(got) != "#!/bin/bash\n" {
				t.Fatalf("file content = %q (%v)", got, err)
			}
		})
	}

	// 2. VFAT still fails on unrelated errors like EIO.
	t.Run("vfat_eio_fails", func(t *testing.T) {
		dir := t.TempDir()
		statfsType = func(string) (uint64, error) { return msdosSuperMagic, nil }
		chmodFile = func(*os.File, fs.FileMode) error { return syscall.EIO }

		if err := AtomicWriteFile(filepath.Join(dir, "fail"), []byte("x"), 0o644); !errors.Is(err, syscall.EIO) {
			t.Fatalf("expected EIO failure on VFAT, got: %v", err)
		}
	})

	// 3. Non-VFAT filesystems (ext4, tmpfs, xfs, btrfs) MUST still fail on EPERM and clean up temp file.
	for _, tc := range []struct {
		name  string
		magic uint64
	}{
		{"ext4", 0xef53},
		{"tmpfs", 0x01021994},
		{"xfs", 0x58465342},
		{"btrfs", 0x9123683e},
	} {
		t.Run(tc.name+"_eperm_fails", func(t *testing.T) {
			dir := t.TempDir()
			statfsType = func(string) (uint64, error) { return tc.magic, nil }
			chmodFile = func(*os.File, fs.FileMode) error { return syscall.EPERM }

			err := AtomicWriteFile(filepath.Join(dir, "nope"), []byte("x"), 0o644)
			if !errors.Is(err, syscall.EPERM) {
				t.Fatalf("expected EPERM on %s, got: %v", tc.name, err)
			}
			if entries, rerr := os.ReadDir(dir); rerr != nil || len(entries) != 0 {
				t.Fatalf("expected temp file cleaned up on failure, got %d entries (%v)", len(entries), rerr)
			}
		})
	}
}
