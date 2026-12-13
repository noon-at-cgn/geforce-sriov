package booter

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"time"

	"github.com/noon-at-cgn/geforce-sriov/internal/devices"
	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
)

const (
	defaultBooterDownloadTimeout  = 10 * time.Minute
	defaultBooterMaxDownloadBytes = 256 << 20 // 256 MiB safety bound for NVIDIA-kernel-module-source-610.43.03.tar.xz
)

// DownloadOptions configures DownloadPinnedTarball.
type DownloadOptions struct {
	Client         *http.Client
	URL            string // optional override for tests (default: PinnedTarballURL)
	ExpectedSHA256 string // optional override for tests (default: PinnedTarballSHA256)
	ProxyURL       string // optional explicit proxy URL (overrides environment)
	MaxBytes       int64
}

// DownloadPinnedTarball downloads the pinned MIT/GPL booter source tarball
// (NVIDIA-kernel-module-source-610.43.03.tar.xz), verifies its SHA-256 digest
// fail-closed, and writes it atomically to destPath through h.
func DownloadPinnedTarball(ctx context.Context, h sys.Host, destPath string, opts DownloadOptions) error {
	h = defaultHost(h)
	dlURL := strings.TrimSpace(opts.URL)
	if dlURL == "" {
		dlURL = PinnedTarballURL
	}
	if opts.URL == "" && !strings.HasPrefix(dlURL, "https://") {
		return fmt.Errorf("refusing non-HTTPS booter download URL %q", dlURL)
	}
	wantSHA := strings.ToLower(strings.TrimSpace(opts.ExpectedSHA256))
	if wantSHA == "" {
		wantSHA = PinnedTarballSHA256
	}

	client := opts.Client
	if client == nil {
		var err error
		client, err = newHTTPClient(h, opts.ProxyURL)
		if err != nil {
			return err
		}
	}

	maxBytes := opts.MaxBytes
	if maxBytes <= 0 {
		maxBytes = defaultBooterMaxDownloadBytes
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, dlURL, nil)
	if err != nil {
		return fmt.Errorf("build booter download request for %s: %w", dlURL, err)
	}
	req.Header.Set("User-Agent", "geforce-sriov/"+devices.Version)

	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("download %s: %w", dlURL, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("download %s: unexpected HTTP status %s", dlURL, resp.Status)
	}

	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if err != nil {
		return fmt.Errorf("read %s: %w", dlURL, err)
	}
	if int64(len(data)) > maxBytes {
		return fmt.Errorf("download %s exceeded maximum size of %d bytes", dlURL, maxBytes)
	}

	gotSHA := sha256Hex(data)
	if gotSHA != wantSHA {
		return fmt.Errorf("%w: downloaded %s sha256=%s, want %s", ErrPinnedMismatch, dlURL, gotSHA, wantSHA)
	}

	if err := h.MkdirAll(filepath.Dir(destPath), 0o755); err != nil {
		return fmt.Errorf("create directory for %s: %w", destPath, err)
	}
	if err := h.AtomicWriteFile(destPath, data, 0o644); err != nil {
		return fmt.Errorf("write %s: %w", destPath, err)
	}
	return nil
}

func newHTTPClient(h sys.Host, proxyOverride string) (*http.Client, error) {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	if p := strings.TrimSpace(proxyOverride); p != "" {
		u, err := parseProxyURL(p)
		if err != nil {
			return nil, fmt.Errorf("invalid proxy URL %q: %w", p, err)
		}
		tr.Proxy = http.ProxyURL(u)
	} else {
		tr.Proxy = hostEnvProxyFunc(h)
	}
	return &http.Client{
		Transport: tr,
		Timeout:   defaultBooterDownloadTimeout,
	}, nil
}

func parseProxyURL(raw string) (*url.URL, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil, fmt.Errorf("empty proxy URL")
	}
	if !strings.Contains(s, "://") {
		s = "http://" + s
	}
	u, err := url.Parse(s)
	if err != nil {
		return nil, err
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https", "socks5", "socks5h":
	default:
		return nil, fmt.Errorf("unsupported proxy scheme %q", u.Scheme)
	}
	if u.Host == "" {
		return nil, fmt.Errorf("missing proxy host")
	}
	return u, nil
}

func hostEnvProxyFunc(h sys.Host) func(*http.Request) (*url.URL, error) {
	if h == nil || isRealHost(h) {
		return http.ProxyFromEnvironment
	}
	return func(req *http.Request) (*url.URL, error) {
		if req == nil || req.URL == nil {
			return nil, nil
		}
		noProxy := strings.TrimSpace(h.Getenv("NO_PROXY"))
		if noProxy == "" {
			noProxy = strings.TrimSpace(h.Getenv("no_proxy"))
		}
		if noProxy != "" && shouldBypassProxy(req.URL, noProxy) {
			return nil, nil
		}
		var keys []string
		if strings.EqualFold(req.URL.Scheme, "https") {
			keys = []string{"HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy"}
		} else {
			keys = []string{"HTTP_PROXY", "http_proxy"}
		}
		for _, k := range keys {
			if raw := strings.TrimSpace(h.Getenv(k)); raw != "" {
				u, err := parseProxyURL(raw)
				if err != nil {
					return nil, fmt.Errorf("invalid %s=%q: %w", k, raw, err)
				}
				return u, nil
			}
		}
		return nil, nil
	}
}

func shouldBypassProxy(u *url.URL, noProxy string) bool {
	if u == nil {
		return false
	}
	host := strings.ToLower(u.Hostname())
	if host == "" {
		return false
	}
	port := u.Port()
	if port == "" {
		switch strings.ToLower(u.Scheme) {
		case "http":
			port = "80"
		case "https":
			port = "443"
		}
	}
	ip := net.ParseIP(host)

	for _, part := range strings.Split(noProxy, ",") {
		entry := strings.TrimSpace(part)
		if entry == "" {
			continue
		}
		if entry == "*" {
			return true
		}
		if ip != nil {
			if _, cidr, err := net.ParseCIDR(entry); err == nil && cidr.Contains(ip) {
				return true
			}
		}
		entryHost := entry
		entryPort := ""
		if h, p, err := net.SplitHostPort(entry); err == nil {
			entryHost = h
			entryPort = p
		}
		entryHost = strings.ToLower(strings.Trim(entryHost, "[]"))
		if entryPort != "" && entryPort != port {
			continue
		}
		if ip != nil {
			if eip := net.ParseIP(entryHost); eip != nil && eip.Equal(ip) {
				return true
			}
			continue
		}
		trimmed := strings.TrimPrefix(entryHost, ".")
		if trimmed == "" {
			continue
		}
		if host == trimmed || strings.HasSuffix(host, "."+trimmed) {
			return true
		}
	}
	return false
}
