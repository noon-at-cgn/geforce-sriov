package unraid

import (
	"bytes"
	"context"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
)

// Track 3 P2-3: unraid install must exclude build outputs (*.so, *.o, *.ko, *.mod*,
// Module.symvers, modules.order, .*.cmd, build/, .tmp_versions/) when copying
// hook/, kernel/, and kernel-plm/ source trees to /usr/local/share/geforce-sriov/,
// and buildHelperModulesAndHook must invoke `make clean all` for libgeforce_sriov.so
// so coarse-mtime filesystems never skip recompilation.
func TestUnraidInstallExcludesBuildArtifactsAndHookUsesMakeCleanAll(t *testing.T) {
	t.Run("install_excludes_build_outputs_from_share_tree", func(t *testing.T) {
		h := newFakeUnraidHost()
		srcDir := "/src/geforce-sriov"
		h.AddFileBytes(filepath.Join(srcDir, "geforce-sriov"), []byte("BIN"), 0o755)
		// hook/
		h.AddFile(filepath.Join(srcDir, "hook", "Makefile"), "all:\n")
		h.AddFile(filepath.Join(srcDir, "hook", "gs_hook.c"), "/* c */\n")
		h.AddFileBytes(filepath.Join(srcDir, "hook", "libgeforce_sriov.so"), []byte("PREBUILT-SO"), 0o755)
		h.AddFileBytes(filepath.Join(srcDir, "hook", "gs_hook.o"), []byte("OBJ"), 0o644)
		h.AddFileBytes(filepath.Join(srcDir, "hook", "build", "run_hook_tests"), []byte("TESTBIN"), 0o755)
		// kernel/
		h.AddFile(filepath.Join(srcDir, "kernel", "Makefile"), "all:\n")
		h.AddFile(filepath.Join(srcDir, "kernel", "geforce_sriov.c"), "/* k */\n")
		h.AddFileBytes(filepath.Join(srcDir, "kernel", "geforce_sriov.ko"), []byte("STALE-KO"), 0o644)
		h.AddFile(filepath.Join(srcDir, "kernel", "geforce_sriov.mod.c"), "/* mod */\n")
		h.AddFile(filepath.Join(srcDir, "kernel", "Module.symvers"), "0x0\n")
		h.AddFile(filepath.Join(srcDir, "kernel", "modules.order"), "geforce_sriov.o\n")
		h.AddFile(filepath.Join(srcDir, "kernel", ".geforce_sriov.ko.cmd"), "cmd\n")
		// kernel-plm/
		h.AddFile(filepath.Join(srcDir, "kernel-plm", "Makefile"), "all:\n")
		h.AddFile(filepath.Join(srcDir, "kernel-plm", "main.c"), "/* plm */\n")
		h.AddFileBytes(filepath.Join(srcDir, "kernel-plm", "geforce_sriov_plm.ko"), []byte("STALE-PLM"), 0o644)
		h.AddFile(filepath.Join(srcDir, "kernel-plm", ".tmp_versions", "geforce_sriov_plm.mod"), "x\n")
		// include/
		h.AddFile(filepath.Join(srcDir, "include", "gs_devices.h"), "/* h */\n")

		var out bytes.Buffer
		if err := Install(h, InstallOptions{SrcDir: srcDir, Out: &out}); err != nil {
			t.Fatalf("Install failed: %v", err)
		}

		// Prebuilt hook is still installed to DefaultHookPath.
		if _, err := h.Stat(DefaultHookPath); err != nil {
			t.Fatalf("expected %s installed: %v", DefaultHookPath, err)
		}

		// Source files MUST be copied into /usr/local/share/geforce-sriov/.
		for _, want := range []string{
			filepath.Join(DefaultShareDir, "hook", "Makefile"),
			filepath.Join(DefaultShareDir, "hook", "gs_hook.c"),
			filepath.Join(DefaultShareDir, "kernel", "Makefile"),
			filepath.Join(DefaultShareDir, "kernel", "geforce_sriov.c"),
			filepath.Join(DefaultShareDir, "kernel-plm", "Makefile"),
			filepath.Join(DefaultShareDir, "kernel-plm", "main.c"),
			filepath.Join(DefaultShareDir, "include", "gs_devices.h"),
		} {
			if _, err := h.Stat(want); err != nil {
				t.Fatalf("expected source file %s in share dir: %v", want, err)
			}
		}

		// Build artifacts MUST NOT be copied into /usr/local/share/geforce-sriov/.
		for _, forbid := range []string{
			filepath.Join(DefaultShareDir, "hook", "libgeforce_sriov.so"),
			filepath.Join(DefaultShareDir, "hook", "gs_hook.o"),
			filepath.Join(DefaultShareDir, "hook", "build"),
			filepath.Join(DefaultShareDir, "kernel", "geforce_sriov.ko"),
			filepath.Join(DefaultShareDir, "kernel", "geforce_sriov.mod.c"),
			filepath.Join(DefaultShareDir, "kernel", "Module.symvers"),
			filepath.Join(DefaultShareDir, "kernel", "modules.order"),
			filepath.Join(DefaultShareDir, "kernel", ".geforce_sriov.ko.cmd"),
			filepath.Join(DefaultShareDir, "kernel-plm", "geforce_sriov_plm.ko"),
			filepath.Join(DefaultShareDir, "kernel-plm", ".tmp_versions"),
		} {
			if _, err := h.Lstat(forbid); err == nil {
				t.Fatalf("build artifact %s must NOT be copied into %s", forbid, DefaultShareDir)
			}
		}
	})

	t.Run("buildHelperModulesAndHook_skips_stale_so_and_runs_make_clean_all", func(t *testing.T) {
		h := newFakeUnraidHost()
		h.AddFile("/src/kernel/geforce_sriov.c", "/* stub */\n")
		h.AddFile("/src/kernel/Makefile", "all:\n")
		h.AddFile("/src/hook/Makefile", "all:\n")
		h.AddFile("/src/hook/gs_hook.c", "/* stub */\n")
		// Simulate an older install that left a stale prebuilt .so in /src/hook/.
		h.AddFileBytes("/src/hook/libgeforce_sriov.so", []byte("STALE-PREBUILT-SO"), 0o755)
		h.LookPaths["readelf"] = "/usr/bin/readelf"

		okELF := buildSyntheticVerneedELF([]string{"GLIBC_2.2.5", "GLIBC_2.33"})
		okReadelfD := " 0x0000000000000001 (NEEDED)             Shared library: [libdl.so.2]\n"

		var hookMakeArgs []string
		stalePresentAtMake := false
		h.ExecEnvHandler = func(_ []string, dir, name string, args []string) (sys.ExecResult, error) {
			switch name {
			case "make":
				if strings.HasSuffix(dir, "/hook") {
					hookMakeArgs = append([]string(nil), args...)
					if _, err := h.Stat(filepath.Join(dir, "libgeforce_sriov.so")); err == nil {
						stalePresentAtMake = true
					}
					h.AddFileBytes(filepath.Join(dir, "libgeforce_sriov.so"), okELF, 0o755)
					return sys.ExecResult{}, nil
				}
				h.AddFileBytes(filepath.Join(dir, "geforce_sriov.ko"), []byte("FRESH_KO"), 0o644)
				return sys.ExecResult{}, nil
			case "readelf":
				if len(args) >= 1 && args[0] == "-V" {
					return sys.ExecResult{Stdout: "0x0010:   Name: GLIBC_2.33  Flags: none  Version: 2\n"}, nil
				}
				if len(args) >= 1 && args[0] == "-d" {
					return sys.ExecResult{Stdout: okReadelfD}, nil
				}
			}
			return sys.ExecResult{}, nil
		}

		var out bytes.Buffer
		if err := buildHelperModulesAndHook(context.Background(), h, "/src", "6.12.24-Unraid", "/kdir", &out); err != nil {
			t.Fatalf("buildHelperModulesAndHook failed: %v", err)
		}
		if stalePresentAtMake {
			t.Fatalf("stale libgeforce_sriov.so must NOT be staged into hook build scratch dir")
		}
		wantArgs := []string{"clean", "all"}
		if !reflect.DeepEqual(hookMakeArgs, wantArgs) {
			t.Fatalf("hook make args = %v, want %v", hookMakeArgs, wantArgs)
		}
	})
}
