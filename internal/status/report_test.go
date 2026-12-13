// SPDX-License-Identifier: MIT

package status

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestReportLinuxProbeJournalctlOmitsGuestHostname(t *testing.T) {
	if !strings.Contains(reportLinuxProbeSH, "journalctl -k -o cat -n 200 --no-pager") {
		t.Fatalf("expected reportLinuxProbeSH journalctl fallback to pass -o cat (hostname-free), got:\n%s", reportLinuxProbeSH)
	}

	// Execute the shell probe with an empty dmesg and a stub journalctl verifying -o cat is passed
	// and that no guest hostname leaks into emitted dmesg= lines.
	binDir := t.TempDir()
	argsFile := filepath.Join(binDir, "journalctl.args")
	writeStub := func(name, body string) {
		p := filepath.Join(binDir, name)
		if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body), 0o755); err != nil {
			t.Fatalf("write stub %s: %v", name, err)
		}
	}
	writeStub("dmesg", "exit 1\n")
	writeStub("journalctl", "printf '%s\\n' \"$*\" > '"+argsFile+"'\n"+
		"case \" $* \" in\n"+
		"  *\" -o cat \"*) echo 'NVRM: Xid (PCI:0000:01:00): 31, Ch 00000004' ;;\n"+
		"  *) echo 'Dec 13 07:00:00 private-guest-host kernel: NVRM: Xid (PCI:0000:01:00): 31' ;;\n"+
		"esac\n")

	cmd := exec.Command("/bin/sh", "-c", reportLinuxProbeSH)
	cmd.Env = []string{"PATH=" + binDir + ":/usr/bin:/bin"}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("reportLinuxProbeSH failed: %v\noutput:\n%s", err, string(out))
	}
	text := string(out)
	if strings.Contains(text, "private-guest-host") {
		t.Fatalf("guest hostname leaked into probe output:\n%s", text)
	}
	if !strings.Contains(text, "dmesg=NVRM: Xid (PCI:0000:01:00): 31, Ch 00000004") {
		t.Fatalf("expected journalctl -o cat kernel line in output:\n%s", text)
	}
	rawArgs, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatalf("journalctl stub was not invoked: %v", err)
	}
	if !strings.Contains(string(rawArgs), "-o cat") {
		t.Fatalf("journalctl invoked without -o cat: %q", string(rawArgs))
	}
}
