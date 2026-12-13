package vm

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/noon-at-cgn/geforce-sriov/internal/config"
	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
)

// Track 1B P2-1: BuildGuestISO with an explicit custom OutputPath (--iso <path>)
// must NOT overwrite /var/lib/geforce-sriov/guest-tools.rec (neither on xorriso
// build nor on prebuilt fallback), and `vm iso --build --iso <storage>:iso/...`
// must exit with ExitUsage directing the user to --storage.
func TestBuildGuestISO_CustomOutputPathPreservesGuestToolsRecAndRejectsVolID(t *testing.T) {
	ctx := context.Background()
	const managedRec = "local:iso/geforce-sriov-guest-tools.iso\t/var/lib/vz/template/iso/geforce-sriov-guest-tools.iso\n"

	t.Run("custom_output_path_xorriso_preserves_rec", func(t *testing.T) {
		h := sys.NewFakeHost()
		h.LookPaths["xorriso"] = "/usr/bin/xorriso"
		h.AddFile("/usr/local/share/geforce-sriov/guest-tools/README.txt", "guest tools\n")
		h.AddFile(GuestToolsRecordFile, managedRec)

		h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			if name == "xorriso" {
				for i := 0; i < len(args)-1; i++ {
					if args[i] == "-o" {
						h.AddFile(args[i+1], "custom-iso-bytes")
					}
				}
			}
			return sys.ExecResult{ExitCode: 0}, nil
		}

		res, err := BuildGuestISO(ctx, h, config.Config{}, BuildISOOpts{
			GuestToolsDir: "/usr/local/share/geforce-sriov/guest-tools",
			OutputPath:    "/tmp/my-custom-tools.iso",
		})
		if err != nil {
			t.Fatalf("BuildGuestISO custom OutputPath failed: %v", err)
		}
		if res.Location.Path != "/tmp/my-custom-tools.iso" {
			t.Fatalf("unexpected Location.Path: %q", res.Location.Path)
		}
		gotRec, err := h.ReadFile(GuestToolsRecordFile)
		if err != nil || string(gotRec) != managedRec {
			t.Fatalf("guest-tools.rec was clobbered by custom OutputPath! err=%v got=%q want=%q", err, string(gotRec), managedRec)
		}
	})

	t.Run("custom_output_path_prebuilt_fallback_preserves_rec", func(t *testing.T) {
		h := sys.NewFakeHost()
		h.AddFile("/usr/local/share/geforce-sriov/geforce-sriov-guest-tools-0.6.4.iso", "prebuilt-iso-bytes")
		h.AddFile(GuestToolsRecordFile, managedRec)

		res, err := BuildGuestISO(ctx, h, config.Config{}, BuildISOOpts{
			OutputPath: "/tmp/my-prebuilt-copy.iso",
		})
		if err != nil {
			t.Fatalf("BuildGuestISO prebuilt fallback custom OutputPath failed: %v", err)
		}
		if res.Tool != "prebuilt" || res.Location.Path != "/tmp/my-prebuilt-copy.iso" {
			t.Fatalf("unexpected prebuilt fallback result: %+v", res)
		}
		if _, err := h.Stat("/tmp/my-prebuilt-copy.iso"); err != nil {
			t.Fatalf("expected custom ISO written: %v", err)
		}
		gotRec, err := h.ReadFile(GuestToolsRecordFile)
		if err != nil || string(gotRec) != managedRec {
			t.Fatalf("guest-tools.rec was clobbered by prebuilt fallback custom OutputPath! err=%v got=%q want=%q", err, string(gotRec), managedRec)
		}
	})

	t.Run("managed_location_writes_rec", func(t *testing.T) {
		h := sys.NewFakeHost()
		h.LookPaths["xorriso"] = "/usr/bin/xorriso"
		h.AddFile("/usr/local/share/geforce-sriov/guest-tools/README.txt", "guest tools\n")
		h.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			if name == "xorriso" {
				for i := 0; i < len(args)-1; i++ {
					if args[i] == "-o" {
						h.AddFile(args[i+1], "managed-iso-bytes")
					}
				}
			}
			return sys.ExecResult{ExitCode: 0}, nil
		}

		res, err := BuildGuestISO(ctx, h, config.Config{}, BuildISOOpts{
			GuestToolsDir: "/usr/local/share/geforce-sriov/guest-tools",
		})
		if err != nil {
			t.Fatalf("BuildGuestISO managed location failed: %v", err)
		}
		volID, isoPath, ok := ReadGuestToolsRecord(h)
		if !ok || volID != res.Location.VolID || isoPath != res.Location.Path {
			t.Fatalf("ReadGuestToolsRecord = (%q, %q, %v), want (%q, %q, true)", volID, isoPath, ok, res.Location.VolID, res.Location.Path)
		}
	})

	t.Run("cmdISO_build_rejects_proxmox_volid_in_iso_flag", func(t *testing.T) {
		h := sys.NewFakeHost()
		h.LookPaths["qm"] = "/usr/sbin/qm"
		h.LookPaths["xorriso"] = "/usr/bin/xorriso"
		h.AddFile("/usr/local/share/geforce-sriov/guest-tools/README.txt", "guest tools\n")

		var out, errOut bytes.Buffer
		rc := RunCommand(ctx, h, config.Config{}, []string{"iso", "--build", "--iso", "local:iso/custom.iso"}, &out, &errOut)
		if rc != ExitUsage {
			t.Fatalf("expected ExitUsage for --build --iso local:iso/custom.iso, got rc=%d (stderr=%s)", rc, errOut.String())
		}
		if !strings.Contains(errOut.String(), "--storage") {
			t.Fatalf("expected stderr to advise --storage, got: %s", errOut.String())
		}
		if _, err := h.Stat("local:iso/custom.iso"); err == nil {
			t.Fatalf("must not create relative file local:iso/custom.iso")
		}
	})
}
