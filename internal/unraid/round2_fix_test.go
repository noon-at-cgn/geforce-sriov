// SPDX-License-Identifier: MIT

package unraid

import (
	"slices"
	"strings"
	"testing"

	"github.com/noon-at-cgn/geforce-sriov/internal/driver"
	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
)

func TestCollectBundlePaths_IncludesSandboxUtilsFileList(t *testing.T) {
	rel := strings.TrimPrefix(driver.SandboxUtilsFileListPath, "/")
	if !isAllowedBundlePath(rel) {
		t.Fatalf("isAllowedBundlePath(%q) = false, want true", rel)
	}

	h := sys.NewFakeHost()
	h.Kernel = "6.12.24-Unraid"
	h.AddFile(driver.SandboxUtilsFileListPath, `[{"name":"libcuda.so.620.70.04","type":"LIB","category":["cuda"]}]`+"\n")

	paths := collectBundlePaths(h, h.Kernel)
	if !slices.Contains(paths, driver.SandboxUtilsFileListPath) {
		t.Fatalf("collectBundlePaths missing %s; got %v", driver.SandboxUtilsFileListPath, paths)
	}

	archive, _, count, _, err := packPathsToTarGz(h, paths)
	if err != nil || count == 0 {
		t.Fatalf("packPathsToTarGz failed: count=%d err=%v", count, err)
	}
	dst := sys.NewFakeHost()
	if _, err := ExtractBundle(dst, archive); err != nil {
		t.Fatalf("ExtractBundle failed: %v", err)
	}
	got, err := dst.ReadFile(driver.SandboxUtilsFileListPath)
	if err != nil || !strings.Contains(string(got), "libcuda.so.620.70.04") {
		t.Fatalf("expected %s extracted cleanly, got %q (err=%v)", driver.SandboxUtilsFileListPath, string(got), err)
	}
}
