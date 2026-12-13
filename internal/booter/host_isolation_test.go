package booter

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
)

func TestHostIsolation_FakeHostNeverReadsRealFS(t *testing.T) {
	// Place a valid ELF64 GSP file on the real filesystem under a temp dir,
	// and point a FakeHost at the exact same path without adding it to FakeHost.
	realDir := t.TempDir()
	realGsp := filepath.Join(realDir, PinnedGspGa10xName)
	gspBytes := buildSyntheticGspELF(t, map[string][]byte{
		".fwimage":           make([]byte, 4096),
		".fwsignature_ad10x": make([]byte, 4096),
		".fwsignature_ga10x": make([]byte, 4096),
	})
	if err := os.WriteFile(realGsp, gspBytes, 0o644); err != nil {
		t.Fatalf("write real gsp: %v", err)
	}

	fh := sys.NewFakeHost()
	// FakeHost does NOT have realGsp; ValidateGspImageWithHost MUST NOT read real disk.
	if _, err := ValidateGspImageWithHost(fh, realGsp, FamilyAD102); err == nil {
		t.Fatalf("ValidateGspImageWithHost leaked real filesystem file %s into FakeHost", realGsp)
	}

	// VerifyInstalledWithHost MUST fail on an empty FakeHost even if real FirmwareDir exists.
	if err := VerifyInstalledWithHost(fh, FirmwareDir, FamilyAD102); err == nil {
		t.Fatalf("VerifyInstalledWithHost leaked real host %s into empty FakeHost", FirmwareDir)
	}

	// Add the GSP file inside FakeHost under /lib/firmware/nvidia/580.159.01/
	// and verify EnsureGspImageWithHost stages it cleanly inside FakeHost memory.
	nvPath := filepath.Join(NvidiaFirmwareDir, "580.159.01", PinnedGspGa10xName)
	fh.AddFileBytes(nvPath, gspBytes, 0o644)
	info, err := EnsureGspImageWithHost(fh, FirmwareDir, FamilyAD102)
	if err != nil {
		t.Fatalf("EnsureGspImageWithHost failed on FakeHost: %v", err)
	}
	if !info.Staged || info.Source != nvPath || info.Path != filepath.Join(FirmwareDir, PinnedGspGa10xName) {
		t.Fatalf("unexpected staged GSP info: %+v", info)
	}
	if _, ok := fh.Files[filepath.Join(FirmwareDir, PinnedGspGa10xName)]; !ok {
		t.Fatalf("expected staged GSP blob in FakeHost.Files")
	}

	// Verify ExtractWithHost fails closed against FakeHost when source only exists on real disk.
	if _, err := ExtractWithHost(fh, realDir, FirmwareDir, FamilyAD102); err == nil {
		t.Fatalf("ExtractWithHost leaked real filesystem dir %s into FakeHost", realDir)
	}
}

func TestDownloadPinnedTarball_SHA256AndProxy(t *testing.T) {
	body := []byte("synthetic-booter-tarball-bytes-for-sha256-test")
	wantSHA := sha256Hex(body)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.Header.Get("User-Agent"), "geforce-sriov/") {
			http.Error(w, "missing user agent", http.StatusBadRequest)
			return
		}
		_, _ = w.Write(body)
	}))
	defer srv.Close()

	// 1. Matching SHA-256 succeeds and writes atomically to FakeHost.
	fh := sys.NewFakeHost()
	dest := "/var/lib/geforce-sriov/inputs/" + PinnedTarballName
	if err := DownloadPinnedTarball(context.Background(), fh, dest, DownloadOptions{
		Client:         srv.Client(),
		URL:            srv.URL + "/" + PinnedTarballName,
		ExpectedSHA256: wantSHA,
	}); err != nil {
		t.Fatalf("DownloadPinnedTarball failed: %v", err)
	}
	got, err := fh.ReadFile(dest)
	if err != nil {
		t.Fatalf("expected downloaded file in FakeHost: %v", err)
	}
	if string(got) != string(body) {
		t.Fatalf("downloaded content mismatch")
	}

	// 2. Mismatched SHA-256 fails closed without writing file.
	fh2 := sys.NewFakeHost()
	err = DownloadPinnedTarball(context.Background(), fh2, dest, DownloadOptions{
		Client:         srv.Client(),
		URL:            srv.URL + "/" + PinnedTarballName,
		ExpectedSHA256: strings.Repeat("0", 64),
	})
	if err == nil || !errors.Is(err, ErrPinnedMismatch) {
		t.Fatalf("expected ErrPinnedMismatch on wrong SHA-256, got: %v", err)
	}
	if _, statErr := fh2.Stat(dest); statErr == nil {
		t.Fatalf("mismatched download must not be written to %s", dest)
	}

	// 3. Explicit proxy URL and FakeHost HTTP_PROXY route requests through proxy.
	var proxyHit bool
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyHit = true
		_, _ = w.Write(body)
	}))
	defer proxySrv.Close()

	fh3 := sys.NewFakeHost()
	if err := DownloadPinnedTarball(context.Background(), fh3, dest, DownloadOptions{
		URL:            "http://example.invalid/" + PinnedTarballName,
		ExpectedSHA256: wantSHA,
		ProxyURL:       proxySrv.URL,
	}); err != nil {
		t.Fatalf("DownloadPinnedTarball with ProxyURL failed: %v", err)
	}
	if !proxyHit {
		t.Fatalf("expected request to traverse explicit ProxyURL")
	}

	proxyHit = false
	fh4 := sys.NewFakeHost()
	fh4.Env["http_proxy"] = proxySrv.URL
	if err := DownloadPinnedTarball(context.Background(), fh4, dest, DownloadOptions{
		URL:            "http://example.invalid/" + PinnedTarballName,
		ExpectedSHA256: wantSHA,
	}); err != nil {
		t.Fatalf("DownloadPinnedTarball with FakeHost http_proxy failed: %v", err)
	}
	if !proxyHit {
		t.Fatalf("expected request to traverse FakeHost http_proxy")
	}

	// 4. Scheme-less HTTP_PROXY=host:port works cleanly (prefixes http://).
	proxyHit = false
	fh5 := sys.NewFakeHost()
	fh5.Env["HTTP_PROXY"] = strings.TrimPrefix(proxySrv.URL, "http://")
	if err := DownloadPinnedTarball(context.Background(), fh5, dest, DownloadOptions{
		URL:            "http://example.invalid/" + PinnedTarballName,
		ExpectedSHA256: wantSHA,
	}); err != nil {
		t.Fatalf("DownloadPinnedTarball with scheme-less HTTP_PROXY failed: %v", err)
	}
	if !proxyHit {
		t.Fatalf("expected request to traverse scheme-less HTTP_PROXY")
	}

	// 5. NO_PROXY / no_proxy bypasses HTTP_PROXY cleanly (exact host, domain suffix, CIDR).
	var directHit bool
	directSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		directHit = true
		_, _ = w.Write(body)
	}))
	defer directSrv.Close()

	proxyHit = false
	fh6 := sys.NewFakeHost()
	fh6.Env["HTTP_PROXY"] = proxySrv.URL
	fh6.Env["NO_PROXY"] = "127.0.0.0/8,download.nvidia.com"
	if err := DownloadPinnedTarball(context.Background(), fh6, dest, DownloadOptions{
		URL:            directSrv.URL + "/" + PinnedTarballName,
		ExpectedSHA256: wantSHA,
	}); err != nil {
		t.Fatalf("DownloadPinnedTarball with NO_PROXY CIDR failed: %v", err)
	}
	if !directHit || proxyHit {
		t.Fatalf("expected NO_PROXY CIDR to bypass proxy (directHit=%v, proxyHit=%v)", directHit, proxyHit)
	}

	// Unit check domain/host/wildcard NO_PROXY matching via hostEnvProxyFunc.
	fh7 := sys.NewFakeHost()
	fh7.Env["HTTPS_PROXY"] = "proxy.corp.local:3128"
	fh7.Env["no_proxy"] = ".nvidia.com,internal.local:8443"
	pf := hostEnvProxyFunc(fh7)
	reqBypass, _ := http.NewRequest(http.MethodGet, "https://download.nvidia.com/foo", nil)
	if u, err := pf(reqBypass); err != nil || u != nil {
		t.Fatalf("expected .nvidia.com in no_proxy to bypass proxy, got u=%v err=%v", u, err)
	}
	reqProxy, _ := http.NewRequest(http.MethodGet, "https://github.com/foo", nil)
	if u, err := pf(reqProxy); err != nil || u == nil || u.String() != "http://proxy.corp.local:3128" {
		t.Fatalf("expected scheme-less HTTPS_PROXY to resolve to http://proxy.corp.local:3128, got u=%v err=%v", u, err)
	}
}
