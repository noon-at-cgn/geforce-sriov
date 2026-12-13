package driver

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
)

func TestInstallKernelHooks_Arch80MigrationAndOpenSUSEZypper(t *testing.T) {
	if PacmanHookPath != "/etc/pacman.d/hooks/80-geforce-sriov.hook" {
		t.Fatalf("PacmanHookPath = %q, want 80-geforce-sriov.hook", PacmanHookPath)
	}
	if LegacyPacmanHookPath != "/etc/pacman.d/hooks/90-geforce-sriov.hook" {
		t.Fatalf("LegacyPacmanHookPath = %q, want 90-geforce-sriov.hook", LegacyPacmanHookPath)
	}

	// 1. Arch / EndeavourOS: installs 80-geforce-sriov.hook and removes legacy 90-geforce-sriov.hook.
	fhArch := sys.NewFakeHost()
	fhArch.MkdirAll("/etc/pacman.d/hooks", 0o755)
	fhArch.AddFile(LegacyPacmanHookPath, "# legacy 90 hook\n")
	resArch, err := InstallKernelHooks(fhArch, "/usr/local/bin")
	if err != nil {
		t.Fatalf("InstallKernelHooks Arch: %v", err)
	}
	if _, err := fhArch.Stat(PacmanHookPath); err != nil {
		t.Fatalf("missing %s: %v", PacmanHookPath, err)
	}
	if _, err := fhArch.Lstat(LegacyPacmanHookPath); err == nil {
		t.Fatalf("expected legacy %s removed", LegacyPacmanHookPath)
	}
	found80 := false
	for _, p := range resArch.Installed {
		if p == PacmanHookPath {
			found80 = true
		}
	}
	if !found80 {
		t.Fatalf("expected %s in Installed (%v)", PacmanHookPath, resArch.Installed)
	}

	// 2. openSUSE Tumbleweed: installs zypper commit plugin + /etc/kernel/postinst.d/geforce-sriov.
	fhSUSE := sys.NewFakeHost()
	fhSUSE.AddFile("/etc/os-release", "ID=\"opensuse-tumbleweed\"\nID_LIKE=\"opensuse suse\"\n")
	fhSUSE.MkdirAll("/etc/zypp", 0o755)
	resSUSE, err := InstallKernelHooks(fhSUSE, "/usr/local/bin")
	if err != nil {
		t.Fatalf("InstallKernelHooks openSUSE: %v", err)
	}
	zData, err := fhSUSE.ReadFile(ZypperCommitHookPath)
	if err != nil {
		t.Fatalf("missing %s: %v", ZypperCommitHookPath, err)
	}
	if !strings.Contains(string(zData), "COMMITEND*") || !strings.Contains(string(zData), "ACK") || !strings.Contains(string(zData), "--retry") {
		t.Fatalf("unexpected zypper commit plugin contents:\n%s", string(zData))
	}
	if _, err := fhSUSE.Stat(PostinstHookPath); err != nil {
		t.Fatalf("expected %s installed on openSUSE: %v", PostinstHookPath, err)
	}
	hasZypper := false
	hasPostinst := false
	for _, p := range resSUSE.Installed {
		if p == ZypperCommitHookPath {
			hasZypper = true
		}
		if p == PostinstHookPath {
			hasPostinst = true
		}
	}
	if !hasZypper || !hasPostinst {
		t.Fatalf("openSUSE installed hooks = %v, want zypper + postinst", resSUSE.Installed)
	}
}

func TestDirectKbuildHelper_SignsWithMOKAndRefusesUnsignedOnSecureBoot(t *testing.T) {
	ctx := context.Background()
	kver := "6.12.1-1-default"

	makeBaseHost := func(sbOn, withMOK bool) *sys.FakeHost {
		fh := sys.NewFakeHost()
		fh.Kernel = kver
		fh.AddFile("/lib/modules/"+kver+"/build/Makefile", "all:\n")
		fh.AddFile("/lib/modules/"+kver+"/build/scripts/sign-file", "#!/bin/sh\n")
		fh.AddFile("/usr/src/geforce-sriov-0.6.4/Makefile", "modules:\n")
		fh.AddFile("/usr/src/geforce-sriov-0.6.4/Kbuild", "obj-m := geforce_sriov.o\n")
		fh.AddFile("/usr/src/geforce-sriov-0.6.4/geforce_sriov.c", "/* helper */\n")
		if sbOn {
			fh.AddFileBytes("/sys/firmware/efi/efivars/SecureBoot-8be4df61-93ca-11d2-aa0d-00e098032b8c", []byte{6, 0, 0, 0, 1}, 0o444)
		} else {
			fh.AddFileBytes("/sys/firmware/efi/efivars/SecureBoot-8be4df61-93ca-11d2-aa0d-00e098032b8c", []byte{6, 0, 0, 0, 0}, 0o444)
		}
		if withMOK {
			fh.AddFile("/var/lib/dkms/mok.key", "PRIV")
			fh.AddFile("/var/lib/dkms/mok.pub", "CERT")
		}
		return fh
	}

	// 1. Secure Boot ON + MOK keys present -> invokes sign-file before installing.
	fhSigned := makeBaseHost(true, true)
	var signArgs []string
	fhSigned.ExecEnvHandler = func(_ []string, dir, name string, args []string) (sys.ExecResult, error) {
		switch {
		case name == "make":
			fhSigned.AddFile(filepath.Join(dir, "geforce_sriov.ko"), "BUILT-HELPER-KO")
			return sys.ExecResult{}, nil
		case strings.HasSuffix(name, "/scripts/sign-file"):
			signArgs = append([]string{name}, args...)
			return sys.ExecResult{}, nil
		default:
			return sys.ExecResult{}, nil
		}
	}
	if err := buildAndInstallHelperDirect(ctx, fhSigned, "/usr/src/geforce-sriov-0.6.4", "geforce_sriov", DKMSModuleName, "0.6.4", kver); err != nil {
		t.Fatalf("buildAndInstallHelperDirect with MOK: %v", err)
	}
	if len(signArgs) != 5 || signArgs[1] != "sha256" || signArgs[2] != "/var/lib/dkms/mok.key" || signArgs[3] != "/var/lib/dkms/mok.pub" {
		t.Fatalf("unexpected sign-file invocation: %v", signArgs)
	}

	// 2. Secure Boot ON + NO MOK keys -> clear actionable error.
	fhNoMOK := makeBaseHost(true, false)
	fhNoMOK.ExecEnvHandler = func(_ []string, dir, name string, args []string) (sys.ExecResult, error) {
		if name == "make" {
			fhNoMOK.AddFile(filepath.Join(dir, "geforce_sriov.ko"), "BUILT-HELPER-KO")
		}
		return sys.ExecResult{}, nil
	}
	err := buildAndInstallHelperDirect(ctx, fhNoMOK, "/usr/src/geforce-sriov-0.6.4", "geforce_sriov", DKMSModuleName, "0.6.4", kver)
	if err == nil || !strings.Contains(err.Error(), "Secure Boot") || !strings.Contains(err.Error(), "MOK") {
		t.Fatalf("expected actionable Secure Boot / MOK error, got: %v", err)
	}

	// 3. Rendered kernel hook script includes MOK signing hook before compression.
	script := renderKernelHookScript("/usr/local/bin")
	if !strings.Contains(script, "scripts/sign-file") || !strings.Contains(script, "/var/lib/dkms/mok.key") {
		t.Fatalf("renderKernelHookScript missing MOK signing support")
	}
}
