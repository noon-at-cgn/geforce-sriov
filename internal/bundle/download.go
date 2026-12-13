package bundle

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

	"github.com/noon-at-cgn/geforce-sriov/internal/config"
	"github.com/noon-at-cgn/geforce-sriov/internal/devices"
	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
)

const (
	defaultDownloadTimeout  = 10 * time.Minute
	defaultMaxDownloadBytes = 256 << 20 // 256 MiB safety bound for open-gpu-kernel-modules tarball
)

// KeptInputs records kept driver/NVKMS input files in /var/lib/geforce-sriov/inputs/index.
type KeptInputs struct {
	NVKMSPath        string
	NVKMSVersion     string
	CompanionPath    string
	CompanionVersion string
}

// ReadKeptInputs reads /var/lib/geforce-sriov/inputs/index (or <inputsDir>/index).
func ReadKeptInputs(h sys.Host, inputsDir string) (KeptInputs, error) {
	if inputsDir == "" {
		inputsDir = h.RootPath(strings.TrimPrefix(config.InputsDir, "/"))
	}
	indexPath := filepath.Join(inputsDir, "index")
	data, err := h.ReadFile(indexPath)
	if err != nil {
		return KeptInputs{}, err
	}
	var k KeptInputs
	for _, raw := range strings.Split(string(data), "\n") {
		line := strings.TrimSpace(strings.TrimSuffix(raw, "\r"))
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, val, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		key = strings.TrimSpace(key)
		val = strings.TrimSpace(val)
		switch key {
		case "nvkms", "nvkms_path":
			k.NVKMSPath = val
		case "nvkms_version":
			k.NVKMSVersion = val
		case "companion", "companion_path":
			k.CompanionPath = val
		case "companion_version":
			k.CompanionVersion = val
		}
	}
	return k, nil
}

// WriteKeptInputs writes <inputsDir>/index atomically.
func WriteKeptInputs(h sys.Host, inputsDir string, k KeptInputs) error {
	if inputsDir == "" {
		inputsDir = h.RootPath(strings.TrimPrefix(config.InputsDir, "/"))
	}
	if err := h.MkdirAll(inputsDir, 0o755); err != nil {
		return err
	}
	var b strings.Builder
	if k.NVKMSPath != "" {
		b.WriteString("nvkms=" + k.NVKMSPath + "\n")
	}
	if k.NVKMSVersion != "" {
		b.WriteString("nvkms_version=" + k.NVKMSVersion + "\n")
	}
	if k.CompanionPath != "" {
		b.WriteString("companion=" + k.CompanionPath + "\n")
	}
	if k.CompanionVersion != "" {
		b.WriteString("companion_version=" + k.CompanionVersion + "\n")
	}
	return h.AtomicWriteFile(filepath.Join(inputsDir, "index"), []byte(b.String()), 0o644)
}

// HasKeptNVKMS reports whether /var/lib/geforce-sriov/inputs/ holds a kept
// open-gpu-kernel-modules NVKMS source matching targetMajor.
//
// B1 invariant: any kept NVKMS tarball whose major differs from targetMajor
// (for example, a kept 580.159.03 tarball during a 580->620 upgrade) is ignored
// and returns ("", false).
func HasKeptNVKMS(h sys.Host, targetMajor int) (string, bool) {
	if targetMajor <= 0 {
		return "", false
	}
	inputsDir := h.RootPath(strings.TrimPrefix(config.InputsDir, "/"))
	kept, err := ReadKeptInputs(h, inputsDir)
	if err != nil || kept.NVKMSPath == "" || kept.NVKMSVersion == "" {
		return "", false
	}
	if devices.VersionMajor(kept.NVKMSVersion) != targetMajor {
		return "", false
	}
	p := kept.NVKMSPath
	if !strings.HasPrefix(p, "/") {
		p = filepath.Join(inputsDir, p)
	}
	if _, err := h.Stat(p); err != nil {
		return "", false
	}
	return p, true
}

// DownloadOptions configures DownloadNVKMS (primarily for custom HTTP clients,
// explicit proxy URLs, and local test servers).
type DownloadOptions struct {
	Client   *http.Client
	BaseURL  string // optional override for tests (e.g. httptest.Server URL)
	ProxyURL string // optional explicit proxy URL (overrides environment)
	MaxBytes int64
}

// DownloadNVKMS fetches NVIDIA's public open-gpu-kernel-modules tarball matching
// hostVer (and optional linuxGuestVer) and writes it atomically to destPath.
//
// Returns the resolved download URL and version tag.
func DownloadNVKMS(ctx context.Context, h sys.Host, hostVer, linuxGuestVer, destPath string, opts DownloadOptions) (urlStr string, version string, err error) {
	version, err = ResolveNVKMSVersion(hostVer, linuxGuestVer)
	if err != nil {
		return "", "", err
	}
	if opts.BaseURL != "" {
		urlStr = strings.TrimRight(opts.BaseURL, "/") + "/" + version + ".tar.gz"
	} else {
		urlStr = OpenGPUKernelModulesURL(version)
	}

	if opts.BaseURL == "" && !strings.HasPrefix(urlStr, "https://") {
		return "", "", fmt.Errorf("refusing non-HTTPS download URL %q", urlStr)
	}

	client := opts.Client
	if client == nil {
		client, err = newDownloadHTTPClient(h, opts.ProxyURL)
		if err != nil {
			return urlStr, version, err
		}
	}
	maxBytes := opts.MaxBytes
	if maxBytes <= 0 {
		maxBytes = defaultMaxDownloadBytes
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, urlStr, nil)
	if err != nil {
		return urlStr, version, fmt.Errorf("build download request for %s: %w", urlStr, err)
	}
	req.Header.Set("User-Agent", "geforce-sriov/"+devices.Version)

	resp, err := client.Do(req)
	if err != nil {
		return urlStr, version, fmt.Errorf("download %s: %w", urlStr, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return urlStr, version, fmt.Errorf("download %s: unexpected HTTP status %s", urlStr, resp.Status)
	}

	if err := h.MkdirAll(filepath.Dir(destPath), 0o755); err != nil {
		return urlStr, version, fmt.Errorf("create directory for %s: %w", destPath, err)
	}

	limited := io.LimitReader(resp.Body, maxBytes+1)
	data, err := io.ReadAll(limited)
	if err != nil {
		return urlStr, version, fmt.Errorf("read %s: %w", urlStr, err)
	}
	if int64(len(data)) > maxBytes {
		return urlStr, version, fmt.Errorf("download %s exceeded maximum size of %d bytes", urlStr, maxBytes)
	}

	if err := h.AtomicWriteFile(destPath, data, 0o644); err != nil {
		return urlStr, version, fmt.Errorf("write %s: %w", destPath, err)
	}
	return urlStr, version, nil
}

func newDownloadHTTPClient(h sys.Host, proxyOverride string) (*http.Client, error) {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	if p := strings.TrimSpace(proxyOverride); p != "" {
		u, err := parseDownloadProxyURL(p)
		if err != nil {
			return nil, fmt.Errorf("invalid proxy URL %q: %w", p, err)
		}
		tr.Proxy = http.ProxyURL(u)
	} else {
		tr.Proxy = hostEnvDownloadProxyFunc(h)
	}
	return &http.Client{
		Transport: tr,
		Timeout:   defaultDownloadTimeout,
	}, nil
}

func parseDownloadProxyURL(raw string) (*url.URL, error) {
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

func hostEnvDownloadProxyFunc(h sys.Host) func(*http.Request) (*url.URL, error) {
	if h == nil {
		return http.ProxyFromEnvironment
	}
	if _, isReal := h.(*sys.RealHost); isReal {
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
		if noProxy != "" && shouldBypassDownloadProxy(req.URL, noProxy) {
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
				u, err := parseDownloadProxyURL(raw)
				if err != nil {
					return nil, fmt.Errorf("invalid %s=%q: %w", k, raw, err)
				}
				return u, nil
			}
		}
		return nil, nil
	}
}

func shouldBypassDownloadProxy(u *url.URL, noProxy string) bool {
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
