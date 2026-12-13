// SPDX-License-Identifier: MIT

package unraid

import (
	"fmt"
	"path/filepath"
	"testing"

	"github.com/noon-at-cgn/geforce-sriov/internal/devices"
)

func TestAudit064_P1_6_CollectBundlePathsIncludesLibCUDAP2PBackup(t *testing.T) {
	h := newFakeUnraidHost()
	h.Kernel = "6.12.24-Unraid"
	h.AddFile("/var/lib/geforce-sriov/libcuda-p2p-backup", "target=/usr/lib64/libcuda.so.580.159.03\nbackup=/var/lib/geforce-sriov/libcuda-p2p-backup.orig\n")
	h.AddFile("/var/lib/geforce-sriov/libcuda-p2p-backup.orig", "stock-libcuda-bytes")

	paths := collectBundlePaths(h, h.Kernel)
	have := make(map[string]bool, len(paths))
	for _, p := range paths {
		have[p] = true
	}
	for _, want := range []string{
		"/var/lib/geforce-sriov/libcuda-p2p-backup",
		"/var/lib/geforce-sriov/libcuda-p2p-backup.orig",
	} {
		if !have[want] {
			t.Fatalf("collectBundlePaths omitted %s; got %v", want, paths)
		}
	}
}

func TestAudit064_Audit8_P2_UnraidPrebuiltGuestISOSemverAndExactVersion(t *testing.T) {
	t.Run("prefers-exact-current-version-on-rollback-and-prunes-stale", func(t *testing.T) {
		h := newFakeUnraidHost()
		exactName := fmt.Sprintf("geforce-sriov-guest-tools-%s.iso", devices.Version)
		newerName := "geforce-sriov-guest-tools-0.9.9.iso"
		shareDir := rootRel(h, DefaultShareDir)
		flashDir := rootRel(h, FlashPluginDir)

		h.AddFile(filepath.Join(shareDir, exactName), "exact-iso")
		h.AddFile(filepath.Join(shareDir, newerName), "newer-iso")
		h.AddFile(filepath.Join(flashDir, newerName), "newer-iso")

		got := findPrebuiltGuestISOInDir(h, shareDir)
		if filepath.Base(got) != exactName {
			t.Fatalf("findPrebuiltGuestISOInDir = %q, want exact %q", got, exactName)
		}

		var changed []string
		if err := syncPrebuiltGuestISOToFlash(h, &changed); err != nil {
			t.Fatalf("syncPrebuiltGuestISOToFlash: %v", err)
		}
		if _, err := h.Stat(filepath.Join(flashDir, exactName)); err != nil {
			t.Fatalf("expected %s synced to flash: %v", exactName, err)
		}
		if _, err := h.Stat(filepath.Join(flashDir, newerName)); err == nil {
			t.Fatalf("expected stale %s pruned from flash", newerName)
		}
	})

	t.Run("semver-fallback-picks-0.6.10-over-0.6.9-and-preserves-on-restore", func(t *testing.T) {
		h := newFakeUnraidHost()
		oldName := "geforce-sriov-guest-tools-0.6.9.iso"
		newName := "geforce-sriov-guest-tools-0.6.10.iso"
		shareDir := rootRel(h, DefaultShareDir)
		flashDir := rootRel(h, FlashPluginDir)

		h.AddFile(filepath.Join(flashDir, oldName), "iso-069")
		h.AddFile(filepath.Join(flashDir, newName), "iso-0610")
		h.AddFile(filepath.Join(shareDir, oldName), "iso-069")

		got := findPrebuiltGuestISOInDir(h, flashDir)
		if filepath.Base(got) != newName {
			t.Fatalf("findPrebuiltGuestISOInDir = %q, want semver-newest %q", got, newName)
		}

		restored, err := restorePrebuiltGuestISOFromFlash(h)
		if err != nil {
			t.Fatalf("restorePrebuiltGuestISOFromFlash: %v", err)
		}
		if filepath.Base(restored) != newName {
			t.Fatalf("restored = %q, want %q", restored, newName)
		}
		if _, err := h.Stat(filepath.Join(shareDir, newName)); err != nil {
			t.Fatalf("expected %s restored to shareDir: %v", newName, err)
		}
		if _, err := h.Stat(filepath.Join(shareDir, oldName)); err == nil {
			t.Fatalf("expected older %s pruned from shareDir", oldName)
		}
	})
}
