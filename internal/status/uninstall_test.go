// SPDX-License-Identifier: MIT

package status

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/noon-at-cgn/geforce-sriov/internal/config"
	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
)

func TestUninstallUnloadDoesNotKillDisplayManagerAndWarnsRebootForPatchedNvidia(t *testing.T) {
	ctx := context.Background()

	t.Run("active_vfs_with_stop_display_manager_never_kills_desktop", func(t *testing.T) {
		h := newHealthyTwoGPUHost()
		h.AddFile("/run/systemd/system/.keep", "")
		h.AddFile("/sys/module/nvidia/refcnt", "2\n")
		h.AddFile("/sys/module/geforce_sriov/refcnt", "0\n")
		h.AddFile("/sys/module/geforce_sriov_plm/refcnt", "0\n")
		h.UnitsActive["display-manager.service"] = true
		h.UnitsActive["nvidia-vgpud.service"] = true

		var calls []string
		h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			calls = append(calls, name+" "+strings.Join(args, " "))
			return sys.ExecResult{ExitCode: 0}, nil
		}

		var out, errBuf bytes.Buffer
		rc := RunUninstallArgs(ctx, h, []string{"--unload", "--stop-display-manager"}, &out, &errBuf)
		if rc != ExitOK {
			t.Fatalf("uninstall rc=%d stdout=%s stderr=%s", rc, out.String(), errBuf.String())
		}
		for _, c := range calls {
			if strings.Contains(c, "display-manager.service") {
				t.Fatalf("uninstall --unload must never stop display-manager.service; calls:\n%s", strings.Join(calls, "\n"))
			}
			if c == "modprobe -r geforce_sriov" {
				t.Fatalf("must not unload geforce_sriov while VFs are active; calls:\n%s", strings.Join(calls, "\n"))
			}
		}
		if !strings.Contains(out.String(), "sudo reboot") || !strings.Contains(out.String(), "nvidia-uninstall") {
			t.Fatalf("expected reboot + nvidia-uninstall reminder in stdout:\n%s", out.String())
		}
	})

	t.Run("zero_vfs_with_loaded_nvidia_still_emits_reboot_notice_and_stops_vgpu_daemons", func(t *testing.T) {
		h := sys.NewFakeHost()
		h.Kernel = "6.12.0"
		h.AddFile("/run/systemd/system/.keep", "")
		h.AddFile("/sys/module/nvidia/refcnt", "1\n")
		h.AddFile("/sys/module/geforce_sriov/refcnt", "0\n")
		h.AddFile("/sys/module/geforce_sriov_plm/refcnt", "0\n")
		h.AddFile(config.DefaultConfigPath, "bdfs=0000:03:00.0\nvfs=4\n")
		addFakeGPU(h, "0000:03:00.0", "0x10de", "0x2684", "4", "0", false)
		h.UnitsActive["display-manager.service"] = true
		h.UnitsActive["nvidia-vgpud.service"] = true
		h.UnitsActive["nvidia-vgpu-mgr.service"] = true

		var calls []string
		h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			calls = append(calls, name+" "+strings.Join(args, " "))
			return sys.ExecResult{ExitCode: 0}, nil
		}

		var out, errBuf bytes.Buffer
		rc := RunUninstallArgs(ctx, h, []string{"--unload", "--stop-display-manager"}, &out, &errBuf)
		if rc != ExitOK {
			t.Fatalf("uninstall rc=%d stdout=%s stderr=%s", rc, out.String(), errBuf.String())
		}
		allCalls := strings.Join(calls, "\n")
		if strings.Contains(allCalls, "systemctl stop display-manager.service") {
			t.Fatalf("must never stop display-manager.service during helper-only unload; calls:\n%s", allCalls)
		}
		for _, wantCall := range []string{
			"systemctl stop nvidia-vgpud.service",
			"systemctl stop nvidia-vgpu-mgr.service",
			"modprobe -r geforce_sriov",
			"modprobe -r geforce_sriov_plm",
		} {
			if !strings.Contains(allCalls, wantCall) {
				t.Errorf("expected %q in calls:\n%s", wantCall, allCalls)
			}
		}
		stdoutText := out.String()
		if !strings.Contains(stdoutText, "patched nvidia.ko is still loaded") || !strings.Contains(stdoutText, "sudo reboot") || !strings.Contains(stdoutText, "nvidia-uninstall") {
			t.Fatalf("expected reboot reminder when patched nvidia.ko remains loaded after --unload:\n%s", stdoutText)
		}
	})

	t.Run("modprobe_remove_failure_emits_reboot_notice", func(t *testing.T) {
		h := sys.NewFakeHost()
		h.Kernel = "6.12.0"
		h.AddFile("/sys/module/geforce_sriov/refcnt", "1\n")
		h.AddFile(config.DefaultConfigPath, "bdfs=0000:03:00.0\nvfs=4\n")
		addFakeGPU(h, "0000:03:00.0", "0x10de", "0x2684", "4", "0", false)

		h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			if name == "modprobe" && len(args) >= 2 && args[0] == "-r" && args[1] == "geforce_sriov" {
				return sys.ExecResult{ExitCode: 1, Stderr: "Module geforce_sriov is in use"}, errors.New("exit status 1")
			}
			return sys.ExecResult{ExitCode: 0}, nil
		}

		var out, errBuf bytes.Buffer
		rc := RunUninstallArgs(ctx, h, []string{"--unload"}, &out, &errBuf)
		if rc != ExitOK {
			t.Fatalf("uninstall rc=%d stdout=%s stderr=%s", rc, out.String(), errBuf.String())
		}
		if !strings.Contains(out.String(), "sudo reboot") {
			t.Fatalf("expected reboot notice when modprobe -r geforce_sriov fails:\n%s", out.String())
		}
	})
}

func TestUninstallRemovesDirectKbuildHelperModulesAndRunsDepmod(t *testing.T) {
	ctx := context.Background()

	setupDirectHost := func() *sys.FakeHost {
		h := sys.NewFakeHost()
		h.Kernel = "6.12.0-rocky"
		// No dkms in LookPaths -> non-DKMS direct-kbuild host.
		h.AddFile("/lib/modules/6.12.0-rocky/extra/geforce_sriov.ko.xz", "elf-pci")
		h.AddFile("/lib/modules/6.12.0-rocky/extra/geforce_sriov_plm.ko.xz", "elf-plm")
		h.AddFile("/lib/modules/6.12.1-rocky/extra/geforce_sriov.ko.zst", "elf-pci-2")
		h.AddFile("/lib/modules/6.12.1-rocky/extra/other_vendor.ko.xz", "unrelated")
		return h
	}

	t.Run("dry_run_lists_direct_helpers_without_deleting", func(t *testing.T) {
		h := setupDirectHost()
		var out, errBuf bytes.Buffer
		rc := RunUninstall(ctx, h, UninstallOptions{DryRun: true}, &out, &errBuf)
		if rc != ExitOK {
			t.Fatalf("dry-run uninstall rc=%d stderr=%s", rc, errBuf.String())
		}
		text := out.String()
		for _, want := range []string{
			"/lib/modules/6.12.0-rocky/extra/geforce_sriov.ko.xz",
			"/lib/modules/6.12.0-rocky/extra/geforce_sriov_plm.ko.xz",
			"/lib/modules/6.12.1-rocky/extra/geforce_sriov.ko.zst",
		} {
			if !strings.Contains(text, want) {
				t.Errorf("dry-run missing %s:\n%s", want, text)
			}
			if !pathExists(h, want) {
				t.Errorf("dry-run must not delete %s", want)
			}
		}
	})

	t.Run("removes_direct_helpers_preserves_unrelated_and_runs_depmod", func(t *testing.T) {
		h := setupDirectHost()
		var calls []string
		h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			calls = append(calls, name+" "+strings.Join(args, " "))
			return sys.ExecResult{ExitCode: 0}, nil
		}

		var out, errBuf bytes.Buffer
		rc := RunUninstall(ctx, h, UninstallOptions{}, &out, &errBuf)
		if rc != ExitOK {
			t.Fatalf("uninstall rc=%d stdout=%s stderr=%s", rc, out.String(), errBuf.String())
		}
		for _, gone := range []string{
			"/lib/modules/6.12.0-rocky/extra/geforce_sriov.ko.xz",
			"/lib/modules/6.12.0-rocky/extra/geforce_sriov_plm.ko.xz",
			"/lib/modules/6.12.1-rocky/extra/geforce_sriov.ko.zst",
		} {
			if pathExists(h, gone) {
				t.Errorf("expected direct-kbuild helper %s to be removed", gone)
			}
		}
		if !pathExists(h, "/lib/modules/6.12.1-rocky/extra/other_vendor.ko.xz") {
			t.Errorf("unrelated module must not be removed")
		}
		allCalls := strings.Join(calls, "\n")
		for _, wantDepmod := range []string{
			"depmod -a 6.12.0-rocky",
			"depmod -a 6.12.1-rocky",
			"depmod -a",
		} {
			if !strings.Contains(allCalls, wantDepmod) {
				t.Errorf("expected %q in depmod calls:\n%s", wantDepmod, allCalls)
			}
		}
	})
}

func TestAudit064_Audit12_P2_UninstallRemovesCustomPrefixCLIAliasesViaProcSelfExe(t *testing.T) {
	ctx := context.Background()

	t.Run("removes_custom_prefix_aliases_and_preserves_foreign_gs", func(t *testing.T) {
		h := sys.NewFakeHost()
		// No GEFORCE_SRIOV_BINDIR set: direct invocation of /opt/gs/bin/geforce-sriov uninstall.
		h.AddSymlink("/proc/self/exe", "/opt/gs/bin/geforce-sriov")
		h.AddFile("/opt/gs/bin/geforce-sriov", "bin")
		h.AddSymlink("/opt/gs/bin/gsriov", "geforce-sriov")
		h.AddSymlink("/opt/gs/bin/gs", "/opt/gs/bin/geforce-sriov")
		// Foreign ghostscript binary in /usr/bin/gs must remain untouched.
		h.AddFile("/usr/bin/gs", "ghostscript")
		// Foreign symlink in /usr/local/bin/gs pointing elsewhere must remain untouched.
		h.AddSymlink("/usr/local/bin/gs", "/usr/bin/ghostscript")

		var out, errBuf bytes.Buffer
		rc := RunUninstall(ctx, h, UninstallOptions{}, &out, &errBuf)
		if rc != ExitOK {
			t.Fatalf("uninstall rc=%d stdout=%s stderr=%s", rc, out.String(), errBuf.String())
		}
		for _, gone := range []string{"/opt/gs/bin/gsriov", "/opt/gs/bin/gs"} {
			if _, err := h.Lstat(gone); err == nil {
				t.Errorf("expected custom-PREFIX CLI alias %s to be removed", gone)
			}
		}
		if !pathExists(h, "/usr/bin/gs") {
			t.Errorf("foreign /usr/bin/gs must not be removed")
		}
		if _, err := h.Lstat("/usr/local/bin/gs"); err != nil {
			t.Errorf("foreign symlink /usr/local/bin/gs must not be removed")
		}
	})

	t.Run("handles_deleted_proc_self_exe_suffix", func(t *testing.T) {
		h := sys.NewFakeHost()
		h.AddSymlink("/proc/self/exe", "/custom/prefix/bin/geforce-sriov (deleted)")
		h.AddSymlink("/custom/prefix/bin/gsriov", "geforce-sriov")
		h.AddSymlink("/custom/prefix/bin/gs", "geforce-sriov")

		var out, errBuf bytes.Buffer
		rc := RunUninstall(ctx, h, UninstallOptions{}, &out, &errBuf)
		if rc != ExitOK {
			t.Fatalf("uninstall rc=%d stdout=%s stderr=%s", rc, out.String(), errBuf.String())
		}
		for _, gone := range []string{"/custom/prefix/bin/gsriov", "/custom/prefix/bin/gs"} {
			if _, err := h.Lstat(gone); err == nil {
				t.Errorf("expected CLI alias %s to be removed even with (deleted) suffix", gone)
			}
		}
	})
}
