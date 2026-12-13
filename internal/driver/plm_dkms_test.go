package driver

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/noon-at-cgn/geforce-sriov/internal/devices"
	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
)

func TestInstallAndRemoveDKMSPLMHelper(t *testing.T) {
	ctx := context.Background()
	ver := devices.Version
	const kver = "7.0.14-16-pve"
	const srcRoot = "/usr/local/share/geforce-sriov"

	fh := sys.NewFakeHost()
	fh.LookPaths["dkms"] = "/usr/sbin/dkms"

	// Missing main.c fails clearly.
	if err := InstallDKMSPLMHelper(ctx, fh, srcRoot, kver, false); err == nil || !strings.Contains(err.Error(), "main.c") {
		t.Fatalf("expected error naming missing main.c, got %v", err)
	}

	// Populate kernel-plm source files plus an unrelated file that must not be staged.
	fh.AddFile(srcRoot+"/kernel-plm/main.c", "/* main v1 */\n")
	fh.AddFile(srcRoot+"/kernel-plm/plm_tx.c", "/* plm_tx v1 */\n")
	fh.AddFile(srcRoot+"/kernel-plm/plm_tx.h", "/* header v1 */\n")
	fh.AddFile(srcRoot+"/kernel-plm/Kbuild", "obj-m := geforce_sriov_plm.o\n")
	fh.AddFile(srcRoot+"/kernel-plm/Makefile", "all:\n")
	fh.AddFile(srcRoot+"/kernel-plm/dkms.conf", "PACKAGE_NAME=\"geforce-sriov-plm\"\nPACKAGE_VERSION=\"0.0.1\"\n")
	fh.AddFile(srcRoot+"/kernel-plm/README.txt", "ignore me\n")

	var calls []string
	added := false
	fh.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
		cmd := name + " " + strings.Join(args, " ")
		calls = append(calls, cmd)
		if name == "dkms" && len(args) > 0 && args[0] == "add" {
			if added {
				return sys.ExecResult{
					ExitCode: 3,
					Stderr:   fmt.Sprintf("Error! DKMS tree already contains: %s-%s\n", DKMSPLMModuleName, ver),
				}, nil
			}
			added = true
		}
		return sys.ExecResult{ExitCode: 0}, nil
	}

	// 1. Initial install stages sources, normalizes PACKAGE_VERSION, and passes --force.
	if err := InstallDKMSPLMHelper(ctx, fh, srcRoot, kver, false); err != nil {
		t.Fatalf("initial InstallDKMSPLMHelper: %v", err)
	}
	dstDir := "/usr/src/" + DKMSPLMModuleName + "-" + ver
	for _, wantFile := range []string{"main.c", "plm_tx.c", "plm_tx.h", "Kbuild", "Makefile", "dkms.conf"} {
		if _, err := fh.Stat(dstDir + "/" + wantFile); err != nil {
			t.Fatalf("expected staged file %s/%s: %v", dstDir, wantFile, err)
		}
	}
	if _, err := fh.Stat(dstDir + "/README.txt"); err == nil {
		t.Fatalf("unexpected non-source README.txt staged into %s", dstDir)
	}
	confData, _ := fh.ReadFile(dstDir + "/dkms.conf")
	if !strings.Contains(string(confData), fmt.Sprintf("PACKAGE_VERSION=%q", ver)) {
		t.Fatalf("expected normalized PACKAGE_VERSION=%q in dkms.conf, got:\n%s", ver, string(confData))
	}
	if !strings.Contains(strings.Join(calls, "\n"), "dkms build --force -m "+DKMSPLMModuleName+" -v "+ver+" -k "+kver) {
		t.Fatalf("expected initial build with --force, calls=%v", calls)
	}

	// 2. Idempotent re-run with unchanged sources omits --force.
	calls = nil
	if err := InstallDKMSPLMHelper(ctx, fh, srcRoot, kver, false); err != nil {
		t.Fatalf("idempotent InstallDKMSPLMHelper: %v", err)
	}
	if strings.Contains(strings.Join(calls, "\n"), "--force") {
		t.Fatalf("expected idempotent re-run without --force, calls=%v", calls)
	}

	// 3. Source change triggers --force rebuild & install.
	fh.AddFile(srcRoot+"/kernel-plm/plm_tx.c", "/* plm_tx v2 */\n")
	calls = nil
	if err := InstallDKMSPLMHelper(ctx, fh, srcRoot, kver, false); err != nil {
		t.Fatalf("source-changed InstallDKMSPLMHelper: %v", err)
	}
	if !strings.Contains(strings.Join(calls, "\n"), "dkms install --force -m "+DKMSPLMModuleName+" -v "+ver+" -k "+kver) {
		t.Fatalf("expected --force on source change, calls=%v", calls)
	}
	gotTx, _ := fh.ReadFile(dstDir + "/plm_tx.c")
	if string(gotTx) != "/* plm_tx v2 */\n" {
		t.Fatalf("expected updated plm_tx.c staged, got %q", string(gotTx))
	}

	// 4. Explicit force=true triggers --force even with unchanged sources.
	calls = nil
	if err := InstallDKMSPLMHelper(ctx, fh, srcRoot, kver, true); err != nil {
		t.Fatalf("force=true InstallDKMSPLMHelper: %v", err)
	}
	if !strings.Contains(strings.Join(calls, "\n"), "dkms build --force -m "+DKMSPLMModuleName) {
		t.Fatalf("expected --force when force=true, calls=%v", calls)
	}

	// 5. RemoveDKMSPLMHelper runs dkms remove and deletes /usr/src/geforce-sriov-plm-<ver>.
	calls = nil
	if err := RemoveDKMSPLMHelper(ctx, fh); err != nil {
		t.Fatalf("RemoveDKMSPLMHelper: %v", err)
	}
	if !strings.Contains(strings.Join(calls, "\n"), "dkms remove "+DKMSPLMModuleName+"/"+ver+" --all") {
		t.Fatalf("expected dkms remove call, calls=%v", calls)
	}
	if _, err := fh.Stat(dstDir); err == nil {
		t.Fatalf("expected %s removed after RemoveDKMSPLMHelper", dstDir)
	}
}
