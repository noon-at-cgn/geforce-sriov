package bundle

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
)

// F-04 / R-2: Verify bundle.DownloadNVKMS respects explicit DownloadOptions.ProxyURL,
// scheme-less HTTP_PROXY/HTTPS_PROXY env vars, and NO_PROXY/no_proxy exclusions.
func TestDownloadNVKMS_ProxyURLAndNoProxy(t *testing.T) {
	body := []byte("synthetic-open-gpu-kernel-modules-tar-gz")

	var proxyHits int
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyHits++
		_, _ = w.Write(body)
	}))
	defer proxySrv.Close()

	var directHits int
	directSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		directHits++
		_, _ = w.Write(body)
	}))
	defer directSrv.Close()

	// 1. Explicit ProxyURL routes NVKMS download through proxy.
	fh1 := sys.NewFakeHost()
	dest := "/var/lib/geforce-sriov/inputs/open-gpu-kernel-modules-580.159.03.tar.gz"
	_, ver, err := DownloadNVKMS(context.Background(), fh1, "580.159.01", "580.159.03", dest, DownloadOptions{
		BaseURL:  "http://example.invalid/tags",
		ProxyURL: proxySrv.URL,
	})
	if err != nil {
		t.Fatalf("DownloadNVKMS with ProxyURL failed: %v", err)
	}
	if ver != "580.159.03" {
		t.Fatalf("ver = %q, want 580.159.03", ver)
	}
	if proxyHits != 1 {
		t.Fatalf("expected 1 proxy hit with explicit ProxyURL, got %d", proxyHits)
	}
	got, err := fh1.ReadFile(dest)
	if err != nil || string(got) != string(body) {
		t.Fatalf("unexpected downloaded NVKMS content: err=%v got=%q", err, string(got))
	}

	// 2. Scheme-less HTTP_PROXY in host env works cleanly.
	proxyHits = 0
	fh2 := sys.NewFakeHost()
	fh2.Env["HTTP_PROXY"] = strings.TrimPrefix(proxySrv.URL, "http://")
	if _, _, err := DownloadNVKMS(context.Background(), fh2, "580.159.01", "580.159.03", dest, DownloadOptions{
		BaseURL: "http://example.invalid/tags",
	}); err != nil {
		t.Fatalf("DownloadNVKMS with scheme-less HTTP_PROXY failed: %v", err)
	}
	if proxyHits != 1 {
		t.Fatalf("expected 1 proxy hit with scheme-less HTTP_PROXY, got %d", proxyHits)
	}

	// 3. NO_PROXY bypasses HTTP_PROXY and hits origin directly.
	proxyHits = 0
	directHits = 0
	fh3 := sys.NewFakeHost()
	fh3.Env["HTTP_PROXY"] = proxySrv.URL
	fh3.Env["NO_PROXY"] = "127.0.0.1,localhost"
	if _, _, err := DownloadNVKMS(context.Background(), fh3, "580.159.01", "580.159.03", dest, DownloadOptions{
		BaseURL: directSrv.URL + "/tags",
	}); err != nil {
		t.Fatalf("DownloadNVKMS with NO_PROXY failed: %v", err)
	}
	if directHits != 1 || proxyHits != 0 {
		t.Fatalf("expected NO_PROXY to bypass proxy (directHits=%d, proxyHits=%d)", directHits, proxyHits)
	}
}
