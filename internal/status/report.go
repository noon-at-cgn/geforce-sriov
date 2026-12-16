// SPDX-License-Identifier: MIT

package status

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/noon-at-cgn/geforce-sriov/internal/config"
	"github.com/noon-at-cgn/geforce-sriov/internal/devices"
	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
	"github.com/noon-at-cgn/geforce-sriov/internal/unraid"
	"github.com/noon-at-cgn/geforce-sriov/internal/vm"
)

const (
	guestProbeTimeoutLinux   = 5 * time.Second
	guestProbeTimeoutWindows = 10 * time.Second
	maxGuestProbeVMs         = 8
	wfiDowngradeToken        = "gs_gb20x_gfxp_wfi: downgraded"
)

// ReportOptions configures RunReport.
type ReportOptions struct {
	OutFile      string
	WindowsVM    string
	ProbeGuests  bool
	NoGuestProbe bool
	ConfigPath   string
	Version      string
	Stdin        io.Reader
}

const (
	ipv4OctetPattern     = `(?:25[0-5]|2[0-4]\d|1\d\d|[1-9]?\d)`
	ipv4QuadPattern      = ipv4OctetPattern + `(?:\.` + ipv4OctetPattern + `){3}`
	ipv6HexPattern       = `[0-9a-fA-F]{1,4}`
	ipv6ShortTailPattern = `(?:(?:` + ipv6HexPattern + `:)*` + ipv4QuadPattern + `|` + ipv6HexPattern + `(?::` + ipv6HexPattern + `)*)`
)

var (
	reLicenLine = regexp.MustCompile(`(?i)(?:licen|ServerAddress|BackupServerAddress|ClientConfigToken|FeatureType)`)
	reUUID      = regexp.MustCompile(`\b[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}\b`)
	reMAC       = regexp.MustCompile(`\b(?:[0-9a-fA-F]{2}:){5}[0-9a-fA-F]{2}\b`)
	reIPv4      = regexp.MustCompile(`\b` + ipv4QuadPattern + `\b`)
	// Match full 8-group IPv6, full 6-group IPv4-embedded IPv6, or compressed :: IPv6
	// (including IPv4-mapped/compatible/NAT64 forms); never matches 4-field PCI BDFs like 0000:03:00.0.
	reIPv6Full   = regexp.MustCompile(`\b(?:(?:` + ipv6HexPattern + `:){7}` + ipv6HexPattern + `|(?:` + ipv6HexPattern + `:){6}` + ipv4QuadPattern + `)\b`)
	reIPv6Short  = regexp.MustCompile(`(?:\b` + ipv6HexPattern + `(?::` + ipv6HexPattern + `)*::(?:` + ipv6ShortTailPattern + `)?|::` + ipv6ShortTailPattern + `)`)
	reHomeUser   = regexp.MustCompile(`/home/[A-Za-z0-9._-]+`)
	reMacUser    = regexp.MustCompile(`(?i)/Users/[A-Za-z0-9._-]+`)
	reWinUser    = regexp.MustCompile(`(?i)\b[A-Z]:\\Users\\[^\\\s"'<>|]+`)
	reURL        = regexp.MustCompile(`(?i)https?://[^\s"'<>]+`)
	reShmemField = regexp.MustCompile(`\bshmem=([^\s,;]+)`)
	reWinHAGSVM  = regexp.MustCompile(`(Windows guest HAGS \()VM [^)]+(\):)`)
)

func isTokenIdentChar(b byte) bool {
	return (b >= 'a' && b <= 'z') ||
		(b >= 'A' && b <= 'Z') ||
		(b >= '0' && b <= '9') ||
		b == '_' || b == '-' || b == '+'
}

// replaceRedactedToken replaces standalone case-insensitive occurrences of token
// with "<redacted>" while preserving embedded technical identifiers (for example
// "7.0.14-16-pve", "pc-q35-11.0+pve2", or standard system paths like "/etc/pve/").
func replaceRedactedToken(text, token string) string {
	if token == "" {
		return text
	}
	searchText := strings.ToLower(text)
	searchTok := strings.ToLower(token)
	if len(searchText) != len(text) || len(searchTok) != len(token) {
		searchText = text
		searchTok = token
	}
	if !strings.Contains(searchText, searchTok) {
		return text
	}
	var b strings.Builder
	b.Grow(len(text))
	pos := 0
	for {
		idx := strings.Index(searchText[pos:], searchTok)
		if idx < 0 {
			b.WriteString(text[pos:])
			break
		}
		start := pos + idx
		end := start + len(searchTok)

		leftBlocked := start > 0 && isTokenIdentChar(text[start-1])
		rightBlocked := end < len(text) && isTokenIdentChar(text[end])

		pathPreserved := false
		if !leftBlocked && !rightBlocked && start > 0 && text[start-1] == '/' {
			prefix := text[:start]
			if strings.HasSuffix(prefix, "/etc/") ||
				strings.HasSuffix(prefix, "/var/lib/") ||
				strings.HasSuffix(prefix, "/var/log/") ||
				strings.HasSuffix(prefix, "/mnt/") {
				pathPreserved = true
			}
		}

		if leftBlocked || rightBlocked || pathPreserved {
			b.WriteString(text[pos:end])
		} else {
			b.WriteString(text[pos:start])
			b.WriteString("<redacted>")
		}
		pos = end
	}
	return b.String()
}

var versionLabelsBeforeQuad = []string{
	"driver_version",
	"os_build",
	"version",
	"release",
	"driver",
	"kernel",
	"build",
	"drv",
	"ver",
}

func isIPv6BoundaryBlocked(b byte) bool {
	return (b >= 'a' && b <= 'z') ||
		(b >= 'A' && b <= 'Z') ||
		(b >= '0' && b <= '9') ||
		b == '_' || b == ':'
}

func redactIPv6Short(line string) string {
	locs := reIPv6Short.FindAllStringIndex(line, -1)
	if len(locs) == 0 {
		return line
	}
	var b strings.Builder
	b.Grow(len(line))
	last := 0
	for _, loc := range locs {
		start, end := loc[0], loc[1]
		leftBlocked := start > 0 && isIPv6BoundaryBlocked(line[start-1])
		rightBlocked := end < len(line) && isIPv6BoundaryBlocked(line[end])
		b.WriteString(line[last:start])
		if leftBlocked || rightBlocked {
			b.WriteString(line[start:end])
		} else {
			b.WriteString("<ipv6>")
		}
		last = end
	}
	b.WriteString(line[last:])
	return b.String()
}

func hasVersionLabelBefore(line string, start int) bool {
	if start <= 0 {
		return false
	}
	if (line[start-1] == 'v' || line[start-1] == 'V') && (start == 1 || !isTokenIdentChar(line[start-2])) {
		return true
	}
	if start >= len("linux-") && strings.EqualFold(line[start-len("linux-"):start], "linux-") {
		labelStart := start - len("linux-")
		if labelStart == 0 || !isTokenIdentChar(line[labelStart-1]) {
			return true
		}
	}
	i := start
	for i > 0 && (line[i-1] == ' ' || line[i-1] == '\t') {
		i--
	}
	hadSpace := i < start
	hadSep := false
	if i > 0 && (line[i-1] == '=' || line[i-1] == ':') {
		hadSep = true
		i--
	}
	if !hadSpace && !hadSep {
		return false
	}
	for _, lbl := range versionLabelsBeforeQuad {
		if i >= len(lbl) && strings.EqualFold(line[i-len(lbl):i], lbl) {
			labelStart := i - len(lbl)
			if labelStart == 0 || !isTokenIdentChar(line[labelStart-1]) {
				return true
			}
		}
	}
	return false
}

// redactIPv4 replaces IPv4 addresses with "<ip>" while avoiding false positives
// on 4-part software/driver/kernel version numbers (e.g. 6.12.11.1, 0.6.4.0,
// drv=32.0.16.214).
func redactIPv4(line string) string {
	locs := reIPv4.FindAllStringIndex(line, -1)
	if len(locs) == 0 {
		return line
	}
	var b strings.Builder
	b.Grow(len(line))
	last := 0
	for _, loc := range locs {
		start, end := loc[0], loc[1]
		match := line[start:end]
		isVersion := false
		if strings.HasPrefix(match, "0.") {
			isVersion = true
		}
		if !isVersion && end+1 < len(line) && line[end] == '.' && line[end+1] >= '0' && line[end+1] <= '9' {
			isVersion = true
		}
		if !isVersion && start >= 2 && line[start-1] == '.' && line[start-2] >= '0' && line[start-2] <= '9' {
			isVersion = true
		}
		if !isVersion && hasVersionLabelBefore(line, start) {
			isVersion = true
		}
		b.WriteString(line[last:start])
		if isVersion {
			b.WriteString(match)
		} else {
			b.WriteString("<ip>")
		}
		last = end
	}
	b.WriteString(line[last:])
	return b.String()
}

func redactPrivateURLs(line string) string {
	return reURL.ReplaceAllStringFunc(line, func(u string) string {
		low := strings.ToLower(u)
		if strings.HasPrefix(low, "https://github.com/noon-at-cgn/geforce-sriov") {
			return u
		}
		return "<url>"
	})
}

// sanitizeShmemLabel preserves generic shmem identifiers ("looking-glass",
// "ivshmem", "none") while redacting custom names that may embed VM IDs or
// host-specific names (e.g. "custom-vm104-ring:256M" -> "<redacted>:256M").
func sanitizeShmemLabel(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "none"
	}
	name, size, hasSize := strings.Cut(raw, ":")
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "looking-glass", "ivshmem", "none", "<redacted>":
		return raw
	default:
		if hasSize && size != "" {
			return "<redacted>:" + size
		}
		return "<redacted>"
	}
}

// Sanitize redacts identifying host metadata (IPv4/IPv6, MACs, UUIDs, hostname,
// usernames, Windows/macOS user paths, private URLs, custom shmem names, and
// unredacted VM labels) and removes every line matching licensing patterns
// (strict public boundary).
func Sanitize(text string, redacted ...string) string {
	lines := strings.Split(text, "\n")
	kept := make([]string, 0, len(lines))
	for _, line := range lines {
		if reLicenLine.MatchString(line) {
			continue
		}
		line = redactPrivateURLs(line)
		line = reUUID.ReplaceAllString(line, "<uuid>")
		line = reIPv6Full.ReplaceAllString(line, "<ipv6>")
		line = redactIPv6Short(line)
		line = reMAC.ReplaceAllString(line, "<mac>")
		line = redactIPv4(line)
		line = reHomeUser.ReplaceAllString(line, "/home/<user>")
		line = reMacUser.ReplaceAllString(line, "/Users/<user>")
		line = reWinUser.ReplaceAllString(line, `C:\Users\<user>`)
		line = reShmemField.ReplaceAllStringFunc(line, func(m string) string {
			return "shmem=" + sanitizeShmemLabel(strings.TrimPrefix(m, "shmem="))
		})
		line = reWinHAGSVM.ReplaceAllString(line, "${1}<redacted>${2}")
		kept = append(kept, line)
	}
	out := strings.Join(kept, "\n")
	tokens := make([]string, 0, len(redacted))
	for _, s := range redacted {
		s = strings.TrimSpace(s)
		if len(s) < 3 || s == "root" || s == "localhost" {
			continue
		}
		tokens = append(tokens, s)
	}
	sort.Slice(tokens, func(i, j int) bool {
		if len(tokens[i]) != len(tokens[j]) {
			return len(tokens[i]) > len(tokens[j])
		}
		return tokens[i] < tokens[j]
	})
	for _, s := range tokens {
		out = replaceRedactedToken(out, s)
	}
	return out
}

// RunReportArgs parses CLI flags for `geforce-sriov report` and executes RunReport.
func RunReportArgs(ctx context.Context, h sys.Host, version string, args []string, stdout, stderr io.Writer) int {
	return RunReportArgsWithStdin(ctx, h, version, args, nil, stdout, stderr)
}

// RunReportArgsWithStdin parses CLI flags for `geforce-sriov report` with an interactive stdin
// stream for the guest-probing permission prompt.
func RunReportArgsWithStdin(ctx context.Context, h sys.Host, version string, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("report", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var opts ReportOptions
	opts.Version = version
	opts.Stdin = stdin
	fs.StringVar(&opts.OutFile, "out", "", "write sanitized report to FILE instead of stdout")
	fs.StringVar(&opts.WindowsVM, "windows-vm", "", "include Windows guest HAGS status for Proxmox VMID or libvirt domain")
	fs.BoolVar(&opts.ProbeGuests, "probe-guests", false, "probe running vGPU VMs via QEMU guest agent without prompting")
	fs.BoolVar(&opts.NoGuestProbe, "no-guest-probe", false, "skip probing running vGPU VMs via QEMU guest agent")
	fs.StringVar(&opts.ConfigPath, "config", "", "override config file path")

	if err := fs.Parse(reorderFlags(args, map[string]bool{
		"--out":        true,
		"--windows-vm": true,
		"--config":     true,
	})); err != nil {
		if err == flag.ErrHelp {
			return ExitOK
		}
		return ExitUsage
	}
	if opts.ProbeGuests && opts.NoGuestProbe {
		fmt.Fprintln(stderr, "geforce-sriov report: --probe-guests and --no-guest-probe cannot be used together")
		return ExitUsage
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "geforce-sriov report: unexpected argument %q\n", fs.Arg(0))
		fmt.Fprintln(stderr, "Usage: geforce-sriov report [--out FILE] [--windows-vm ID|NAME] [--probe-guests | --no-guest-probe]")
		return ExitUsage
	}
	return RunReport(ctx, h, opts, stdout, stderr)
}

type reportVMTarget struct {
	anonLabel string
	info      vm.VMInfo
}

// RunReport gathers host diagnostics, sanitizes them, and writes to stdout or --out.
func RunReport(ctx context.Context, h sys.Host, opts ReportOptions, stdout, stderr io.Writer) int {
	ver := opts.Version
	if ver == "" {
		ver = devices.Version
	}

	// Gather host strings and VM names to redact early so guest probes and final
	// output are sanitized consistently without leaking VM names in logs.
	redacted := collectRedactedHostStrings(h)
	cfg, _, _, _ := loadConfig(h, opts.ConfigPath)
	vmSnap := collectReportVMs(ctx, h, cfg)
	redacted = append(redacted, vmSnap.vmNames...)
	if isSafeVMNameToRedact(opts.WindowsVM) {
		redacted = append(redacted, strings.TrimSpace(opts.WindowsVM))
	}

	var buf bytes.Buffer
	writeSection := func(title string) {
		fmt.Fprintf(&buf, "\n=== %s ===\n", title)
	}

	kver, _ := h.KernelRelease()
	osName := readOSPrettyName(h)
	fmt.Fprintf(&buf, "geforce-sriov diagnostic report\n")
	fmt.Fprintf(&buf, "version: %s\n", ver)
	fmt.Fprintf(&buf, "date:    %s\n", h.Now().UTC().Format("2006-01-02T15:04:05Z"))
	fmt.Fprintf(&buf, "os:      %s\n", osName)
	fmt.Fprintf(&buf, "kernel:  %s\n", kver)

	ctx = withNvidiaSMITimeoutTracker(ctx)

	// 1. status --verbose (including optional --windows-vm, anonymized to vm#N).
	writeSection("status --verbose")
	var statusErr bytes.Buffer
	winVMLabel := ""
	if opts.WindowsVM != "" {
		winVMLabel = vmSnap.anonLabelFor(opts.WindowsVM)
	}
	var cachedCheck *CheckResult
	RunStatus(ctx, h, StatusOptions{
		Verbose:        true,
		WindowsVM:      opts.WindowsVM,
		WindowsVMLabel: winVMLabel,
		ConfigPath:     opts.ConfigPath,
		Version:        ver,
		onCheckEvaluated: func(r CheckResult) {
			cp := r
			cachedCheck = &cp
		},
	}, &buf, &statusErr)
	if statusErr.Len() > 0 {
		buf.Write(statusErr.Bytes())
	}

	// 2. check (reuse the EvaluateCheck snapshot from status --verbose to avoid duplicate nvidia-smi probes).
	writeSection("check")
	var chkErr bytes.Buffer
	if cachedCheck != nil {
		renderCheckResult(*cachedCheck, CheckOptions{ConfigPath: opts.ConfigPath}, &buf, &chkErr)
	} else {
		RunCheck(ctx, h, CheckOptions{ConfigPath: opts.ConfigPath}, &buf, &chkErr)
	}
	if chkErr.Len() > 0 {
		buf.Write(chkErr.Bytes())
	}

	// 3. Module parameters & host environment (pure sysfs/boot-config snapshot).
	writeSection("module parameters & host environment")
	writeModuleParamsAndHostEnv(ctx, h, kver, opts.ConfigPath, &buf)

	// 4. lspci -nnD (keep head so bus 0000:00 and GPU 0 are never dropped).
	writeSection("lspci -nnD")
	if res, err := runWithTimeout(ctx, h, diagCmdTimeout, "lspci", "-nnD"); err == nil && res.ExitCode == 0 {
		buf.WriteString(boundLinesHead(res.Stdout, 200))
	} else if errors.Is(err, context.DeadlineExceeded) {
		buf.WriteString("(lspci timed out after 10s)\n")
	} else {
		buf.WriteString("(lspci unavailable)\n")
	}

	// 5. nvidia-smi vgpu -q (keep head; strip VM Name, VM UUID, VM ID, Serial Number).
	writeSection("nvidia-smi vgpu -q")
	if res, err := runNvidiaSMI(ctx, h, "vgpu", "-q"); err == nil && res.ExitCode == 0 {
		buf.WriteString(stripNvidiaSMIVMIdentity(boundLinesHead(res.Stdout, 300)))
	} else if errors.Is(err, context.DeadlineExceeded) {
		buf.WriteString("(nvidia-smi vgpu -q timed out after 10s)\n")
	} else {
		buf.WriteString("(nvidia-smi vgpu -q unavailable)\n")
	}

	// 6. VM summary (reusing internal/vm backend, strictly anonymized).
	writeSection("vms")
	runningVMs := writeVMSummary(h, vmSnap, &buf)

	// 7. Guest health (strict permission gate, 5s Linux / 10s Windows timeout per VM, max 8 VMs, sanitized).
	writeSection("guest health")
	writeGuestHealthSection(ctx, h, opts, runningVMs, redacted, &buf, stderr)

	// 8. Bounded kernel / daemon logs (with gs_gb20x_gfxp_wfi collapsing).
	writeSection("dmesg (filtered)")
	if res, err := runWithTimeout(ctx, h, diagCmdTimeout, "dmesg", "--ctime"); err == nil && res.ExitCode == 0 {
		buf.WriteString(filterRelevantLogs(res.Stdout, 150))
	} else if errors.Is(err, context.DeadlineExceeded) {
		buf.WriteString("(dmesg timed out after 10s)\n")
	} else if res, err := runWithTimeout(ctx, h, diagCmdTimeout, "dmesg"); err == nil && res.ExitCode == 0 {
		buf.WriteString(filterRelevantLogs(res.Stdout, 150))
	} else if sys.HasSystemd(h) {
		if res, err := runWithTimeout(ctx, h, diagCmdTimeout, "journalctl", "-k", "-b", "--no-pager"); err == nil && res.ExitCode == 0 {
			buf.WriteString(filterRelevantLogs(res.Stdout, 150))
		} else if errors.Is(err, context.DeadlineExceeded) {
			buf.WriteString("(journalctl -k timed out after 10s)\n")
		} else {
			buf.WriteString("(dmesg unavailable)\n")
		}
	} else {
		buf.WriteString("(dmesg unavailable)\n")
	}

	if sys.HasSystemd(h) {
		writeSection("journalctl (vGPU units)")
		if res, err := runWithTimeout(ctx, h, diagCmdTimeout, "journalctl", "-b", "--no-pager", "-n", "120",
			"-u", "geforce-sriov-livepatch.service",
			"-u", "geforce-sriov-activate.service",
			"-u", "geforce-sriov-activate-finish.service",
			"-u", "geforce-sriov-retype.service",
			"-u", "nvidia-vgpud.service",
			"-u", "nvidia-vgpu-mgr.service",
			"-u", "nvidia-xid-logd.service"); err == nil && res.ExitCode == 0 {
			buf.WriteString(boundLines(res.Stdout, 150))
		} else if errors.Is(err, context.DeadlineExceeded) {
			buf.WriteString("(journalctl timed out after 10s)\n")
		} else if !writeFallbackBootAndSyslog(h, &buf) {
			buf.WriteString("(journalctl unavailable)\n")
		}
	} else {
		writeSection("boot and syslog (vGPU)")
		if !writeFallbackBootAndSyslog(h, &buf) {
			buf.WriteString("(no boot or syslog entries found)\n")
		}
	}

	sanitized := Sanitize(buf.String(), redacted...)

	if opts.OutFile != "" {
		if err := h.MkdirAll(filepath.Dir(opts.OutFile), 0o755); err != nil {
			fmt.Fprintf(stderr, "geforce-sriov report: create dir for %s: %v\n", opts.OutFile, err)
			return ExitFail
		}
		if err := h.AtomicWriteFile(opts.OutFile, []byte(sanitized), 0o644); err != nil {
			fmt.Fprintf(stderr, "geforce-sriov report: write %s: %v\n", opts.OutFile, err)
			return ExitFail
		}
		fmt.Fprintf(stdout, "Wrote sanitized diagnostic report to %s\n", opts.OutFile)
		return ExitOK
	}

	_, _ = io.WriteString(stdout, sanitized)
	return ExitOK
}

func collectRedactedHostStrings(h sys.Host) []string {
	var redacted []string
	if hostName, err := h.Hostname(); err == nil && hostName != "" {
		redacted = append(redacted, hostName)
		if short, _, ok := strings.Cut(hostName, "."); ok && short != "" {
			redacted = append(redacted, short)
		}
	}
	for _, envKey := range []string{"SUDO_USER", "USER", "LOGNAME"} {
		if u := h.Getenv(envKey); u != "" {
			redacted = append(redacted, u)
		}
	}
	return redacted
}

const maxSyslogReadBytes = 2 << 20 // 2 MiB tail cap for /var/log/syslog

func readTailBytes(h sys.Host, path string, maxBytes int64) ([]byte, error) {
	if _, isReal := h.(*sys.RealHost); isReal {
		f, err := os.Open(path)
		if err != nil {
			return nil, err
		}
		defer f.Close()
		if fi, err := f.Stat(); err == nil && fi.Size() > maxBytes {
			_, _ = f.Seek(-maxBytes, io.SeekEnd)
		}
		return io.ReadAll(io.LimitReader(f, maxBytes))
	}
	data, err := h.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		data = data[int64(len(data))-maxBytes:]
	}
	return data, nil
}

func writeFallbackBootAndSyslog(h sys.Host, out *bytes.Buffer) bool {
	wrote := false
	if data, err := readTailBytes(h, rootRel(h, unraid.BootLogPath), maxSyslogReadBytes); err == nil && len(bytes.TrimSpace(data)) > 0 {
		fmt.Fprintf(out, "--- %s ---\n", unraid.BootLogPath)
		out.WriteString(boundLines(string(data), 120))
		wrote = true
	}
	if data, err := readTailBytes(h, rootRel(h, "/var/log/syslog"), maxSyslogReadBytes); err == nil && len(bytes.TrimSpace(data)) > 0 {
		fmt.Fprintln(out, "--- /var/log/syslog (filtered) ---")
		out.WriteString(filterRelevantLogs(string(data), 120))
		wrote = true
	}
	return wrote
}

func readOSPrettyName(h sys.Host) string {
	if sys.IsUnraid(h) {
		if ver := sys.UnraidVersion(h); ver != "" {
			return "Unraid OS " + ver
		}
	}
	data, err := h.ReadFile(rootRel(h, "/etc/os-release"))
	if err != nil {
		return "unknown"
	}
	for _, raw := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(raw, "PRETTY_NAME=") {
			return strings.Trim(strings.TrimPrefix(raw, "PRETTY_NAME="), "\"'")
		}
	}
	return "Linux"
}

func stripNvidiaSMIVMIdentity(raw string) string {
	var b strings.Builder
	for _, line := range strings.Split(raw, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "VM Name") ||
			strings.HasPrefix(trimmed, "VM UUID") ||
			strings.HasPrefix(trimmed, "VM ID") ||
			strings.HasPrefix(trimmed, "Serial Number") ||
			strings.HasPrefix(trimmed, "Board Serial Number") {
			continue
		}
		b.WriteString(line)
		b.WriteByte('\n')
	}
	return b.String()
}

type moduleParamSpec struct {
	module string
	params []string
}

var reportModuleParamSpecs = []moduleParamSpec{
	{
		module: "nvidia",
		params: []string{
			"gs_gb20x_gfxp_wfi",
			"NVreg_EnableGpuFirmware",
			"NVreg_EnableResizableBar",
			"NVreg_RegistryDwords",
			"NVreg_RegistryDwordsPerDevice",
		},
	},
	{
		module: "nvidia_vgpu_vfio",
		params: []string{"default_vgpu_params", "vf_hws_bar0_compat"},
	},
	{
		module: "nvidia_drm",
		params: []string{"modeset", "fbdev", "gpu_allow"},
	},
	{
		module: "nvidia_modeset",
		params: []string{"gpu_allow"},
	},
	{
		module: "nvidia_uvm",
		params: []string{"uvm_disable_hmm", "uvm_peer_copy"},
	},
	{
		module: "geforce_sriov",
		params: []string{"hw_totalvfs"},
	},
}

func writeModuleParamsAndHostEnv(ctx context.Context, h sys.Host, kver, configOverride string, out *bytes.Buffer) {
	fmt.Fprintf(out, "host_secure_boot=%s\n", readHostSecureBootState(h))
	fmt.Fprintf(out, "kernel_modversions=%s\n", readKernelModversionsState(h, kver))
	if cmdline, err := h.Cmdline(); err == nil && strings.TrimSpace(cmdline) != "" {
		fmt.Fprintf(out, "cmdline=%s\n", strings.TrimSpace(cmdline))
	}
	if hvVer := readHypervisorVersion(ctx, h); hvVer != "" {
		fmt.Fprintf(out, "hypervisor_version=%s\n", hvVer)
	}

	anyMod := false
	for _, spec := range reportModuleParamSpecs {
		loaded := moduleLoaded(h, spec.module)
		var vals []string
		for _, param := range spec.params {
			p := h.SysfsPath("module", spec.module, "parameters", param)
			if _, err := h.Stat(p); err != nil {
				continue
			}
			v, err := sys.ReadTrimmed(h, p)
			if err != nil {
				continue
			}
			vals = append(vals, fmt.Sprintf("%s=%s", param, v))
		}
		if !loaded && len(vals) == 0 {
			continue
		}
		anyMod = true
		if len(vals) == 0 {
			fmt.Fprintf(out, "%s: (loaded)\n", spec.module)
		} else {
			fmt.Fprintf(out, "%s: %s\n", spec.module, strings.Join(vals, " "))
		}
	}
	if !anyMod {
		out.WriteString("(no tracked kernel modules loaded)\n")
	}

	if cfgRaw, err := h.ReadFile(resolveConfigPath(h, configOverride)); err == nil && len(bytes.TrimSpace(cfgRaw)) > 0 {
		out.WriteString("--- config ---\n")
		out.WriteString(boundLinesHead(string(cfgRaw), 80))
	}
	if _, err := h.LookPath("dkms"); err == nil {
		if res, err := runWithTimeout(ctx, h, diagCmdTimeout, "dkms", "status"); err == nil && res.ExitCode == 0 {
			var filtered []string
			for _, line := range strings.Split(res.Stdout, "\n") {
				low := strings.ToLower(line)
				if strings.Contains(low, "nvidia") || strings.Contains(low, "geforce-sriov") {
					filtered = append(filtered, strings.TrimSpace(line))
				}
			}
			if len(filtered) > 0 {
				out.WriteString("--- dkms status ---\n")
				out.WriteString(strings.Join(filtered, "\n") + "\n")
			}
		}
	}
	if failed := listFailedKernelHooks(h); len(failed) > 0 {
		out.WriteString("--- failed kernel hooks ---\n")
		for _, fh := range failed {
			fmt.Fprintf(out, "%s: %s\n", fh.kernel, fh.reason)
			logPath := rootRel(h, filepath.Join(config.KernelHookLogsDir, fh.kernel+".log"))
			if data, err := readTailBytes(h, logPath, 64<<10); err == nil && len(bytes.TrimSpace(data)) > 0 {
				out.WriteString(boundLines(string(data), 30))
			}
		}
	}
}

func readHypervisorVersion(ctx context.Context, h sys.Host) string {
	for _, spec := range [][]string{
		{"pveversion"},
		{"libvirtd", "--version"},
		{"qemu-system-x86_64", "--version"},
	} {
		if _, err := h.LookPath(spec[0]); err != nil {
			continue
		}
		if res, err := runWithTimeout(ctx, h, 5*time.Second, spec[0], spec[1:]...); err == nil && res.ExitCode == 0 {
			if first := firstNonEmptyLine(res.Stdout); first != "" && first != "empty" {
				return first
			}
		}
	}
	return ""
}

func readHostSecureBootState(h sys.Host) string {
	matches, err := h.Glob(h.SysfsPath("firmware", "efi", "efivars", "SecureBoot-*"))
	if err != nil || len(matches) == 0 {
		return "unknown"
	}
	sort.Strings(matches)
	for _, p := range matches {
		data, err := h.ReadFile(p)
		if err != nil || len(data) < 5 {
			continue
		}
		switch data[len(data)-1] {
		case 1:
			return "on"
		case 0:
			return "off"
		}
	}
	return "unknown"
}

func readKernelModversionsState(h sys.Host, kver string) string {
	if kver != "" && kver != "unknown" {
		for _, cfgPath := range []string{
			rootRel(h, filepath.Join("/boot", "config-"+kver)),
			rootRel(h, filepath.Join("/lib/modules", kver, "build", ".config")),
		} {
			data, err := h.ReadFile(cfgPath)
			if err != nil {
				continue
			}
			for _, raw := range strings.Split(string(data), "\n") {
				line := strings.TrimSpace(raw)
				if line == "CONFIG_MODVERSIONS=y" {
					return "on"
				}
				if line == "# CONFIG_MODVERSIONS is not set" || line == "CONFIG_MODVERSIONS=n" {
					return "off"
				}
			}
		}
		if fi, err := h.Stat(rootRel(h, filepath.Join("/lib/modules", kver, "build", "Module.symvers"))); err == nil && fi.Size() > 0 {
			return "on"
		}
	}
	kallsymsPath := h.ProcPath("kallsyms")
	if _, isReal := h.(*sys.RealHost); isReal {
		if f, err := os.Open(kallsymsPath); err == nil {
			defer f.Close()
			sc := bufio.NewScanner(f)
			for sc.Scan() {
				line := sc.Text()
				if strings.Contains(line, " __crc_") || strings.Contains(line, " check_version") {
					return "on"
				}
			}
		}
		return "unknown"
	}
	if data, err := h.ReadFile(kallsymsPath); err == nil && len(data) > 0 {
		s := string(data)
		if strings.Contains(s, " __crc_") || strings.Contains(s, " check_version") {
			return "on"
		}
	}
	return "unknown"
}

type reportVMSnapshot struct {
	backendKind vm.HypervisorKind
	detectErr   error
	listErr     error
	attached    []reportVMTarget
	labelByRef  map[string]string
	vmNames     []string
}

func isSafeVMNameToRedact(name string) bool {
	name = strings.TrimSpace(name)
	if len(name) < 3 {
		return false
	}
	allDigits := true
	for i := 0; i < len(name); i++ {
		if name[i] < '0' || name[i] > '9' {
			allDigits = false
			break
		}
	}
	if allDigits {
		return false
	}
	switch strings.ToLower(name) {
	case "root", "localhost", "linux", "windows", "nvidia", "proxmox", "unraid",
		"libvirt", "qemu", "kvm", "vgpu", "sriov", "host", "guest", "driver",
		"kernel", "active", "running", "stopped", "none", "unknown":
		return false
	}
	return true
}

func (s reportVMSnapshot) anonLabelFor(ref string) string {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return ""
	}
	if lbl, ok := s.labelByRef[ref]; ok {
		return lbl
	}
	return "<redacted>"
}

func reportLocalHostShortName(h sys.Host) string {
	if h == nil {
		return ""
	}
	hn, err := h.Hostname()
	if err != nil {
		return ""
	}
	node := strings.TrimSpace(hn)
	if dot := strings.IndexByte(node, '.'); dot > 0 {
		node = node[:dot]
	}
	return node
}

func readReportVFParentPF(h sys.Host, bdf devices.BDF) (devices.BDF, bool) {
	if bdf == (devices.BDF{}) {
		return devices.BDF{}, false
	}
	target, err := h.Readlink(h.SysfsPath("bus", "pci", "devices", bdf.String(), "physfn"))
	if err != nil {
		return devices.BDF{}, false
	}
	pf, err := devices.ParsePF(filepath.Base(target))
	if err != nil {
		return devices.BDF{}, false
	}
	return pf, true
}

func isReportNvidiaVendor(h sys.Host, bdf devices.BDF) bool {
	if bdf == (devices.BDF{}) {
		return false
	}
	raw, err := sys.ReadTrimmed(h, h.SysfsPath("bus", "pci", "devices", bdf.String(), "vendor"))
	if err != nil || raw == "" {
		return false
	}
	v, err := strconv.ParseUint(strings.TrimPrefix(strings.ToLower(raw), "0x"), 16, 16)
	return err == nil && uint16(v) == devices.VendorNVIDIA
}

func isReportNvidiaSRIOVVF(h sys.Host, bdf devices.BDF) bool {
	if bdf == (devices.BDF{}) {
		return false
	}
	if _, err := h.Readlink(h.SysfsPath("bus", "pci", "devices", bdf.String(), "physfn")); err != nil {
		return false
	}
	return isReportNvidiaVendor(h, bdf)
}

func isReportNvidiaMdev(
	h sys.Host,
	uuid string,
	parentBDF devices.BDF,
	ownedVFs map[devices.BDF]bool,
	ownedPFs map[devices.BDF]bool,
) bool {
	uuid = strings.TrimSpace(uuid)
	if uuid != "" {
		mdevPath := h.SysfsPath("bus", "mdev", "devices", uuid)
		if typeLink, err := h.Readlink(filepath.Join(mdevPath, "mdev_type")); err == nil && typeLink != "" {
			return strings.HasPrefix(strings.ToLower(filepath.Base(typeLink)), "nvidia-")
		}
		if parentBDF == (devices.BDF{}) {
			if target, err := h.Readlink(mdevPath); err == nil && target != "" {
				if bdf, err := devices.ParseBDF(filepath.Base(filepath.Dir(filepath.Clean(target)))); err == nil {
					parentBDF = bdf
				}
			}
		}
		if parentBDF == (devices.BDF{}) {
			if rp, err := h.Realpath(mdevPath); err == nil && rp != "" {
				if bdf, err := devices.ParseBDF(filepath.Base(filepath.Dir(filepath.Clean(rp)))); err == nil {
					parentBDF = bdf
				}
			}
		}
	}
	if parentBDF != (devices.BDF{}) {
		if ownedVFs[parentBDF] || ownedPFs[parentBDF] || isReportNvidiaVendor(h, parentBDF) {
			return true
		}
		if pf, ok := readReportVFParentPF(h, parentBDF); ok && ownedPFs[pf] {
			return true
		}
	}
	return false
}

func reportMappingLocalBDFs(m vm.ProxmoxPCIMapping, localNode string) []devices.BDF {
	if localNode == "" || len(m.Entries) == 0 {
		return m.BDFs
	}
	var out []devices.BDF
	for _, ent := range m.Entries {
		if ent.Node == "" || strings.EqualFold(ent.Node, localNode) {
			out = append(out, ent.BDFs...)
		}
	}
	return out
}

// isReportVGPUAttachment reports whether a VM PCI attachment represents an
// NVIDIA vGPU VF/mdev/mapping rather than an unrelated PCI passthrough device
// (such as an HBA, NIC, NVMe drive, Intel GVT-g mdev, or whole-GPU PF passthrough).
func isReportVGPUAttachment(
	h sys.Host,
	a vm.Attachment,
	ownedVFs map[devices.BDF]bool,
	ownedPFs map[devices.BDF]bool,
	pciMappings map[string]vm.ProxmoxPCIMapping,
	localNode string,
) bool {
	if a.MdevType > 0 || a.PersistedType > 0 {
		return true
	}
	if a.ViaMdev || strings.TrimSpace(a.MdevUUID) != "" {
		return isReportNvidiaMdev(h, a.MdevUUID, a.VF, ownedVFs, ownedPFs)
	}
	if a.VF != (devices.BDF{}) {
		if ownedVFs[a.VF] || isReportNvidiaSRIOVVF(h, a.VF) {
			return true
		}
		if pf, ok := readReportVFParentPF(h, a.VF); ok && ownedPFs[pf] {
			return true
		}
	}
	if a.ViaMapping {
		cands := a.MappingBDFs
		if len(cands) == 0 {
			if m, ok := pciMappings[a.MappingName]; ok {
				cands = reportMappingLocalBDFs(m, localNode)
			}
		}
		for _, bdf := range cands {
			if bdf == (devices.BDF{}) {
				continue
			}
			if ownedVFs[bdf] || isReportNvidiaSRIOVVF(h, bdf) {
				return true
			}
			if pf, ok := readReportVFParentPF(h, bdf); ok && ownedPFs[pf] {
				return true
			}
		}
	}
	return false
}

func collectReportVMs(ctx context.Context, h sys.Host, cfg config.Config) reportVMSnapshot {
	snap := reportVMSnapshot{
		labelByRef: make(map[string]string),
	}
	backend, err := vm.DetectBackend(h, "")
	if err != nil {
		snap.detectErr = err
		return snap
	}
	snap.backendKind = backend.Kind()
	listCtx, cancel := context.WithTimeout(ctx, diagCmdTimeout)
	defer cancel()
	vms, err := backend.ListVMs(listCtx)
	if err != nil {
		snap.listErr = err
		return snap
	}

	cards := vm.DiscoverCards(h, cfg)
	ownedVFs := make(map[devices.BDF]bool)
	ownedPFs := make(map[devices.BDF]bool)
	for _, c := range cards {
		ownedPFs[c.PF] = true
		for _, vf := range c.VFs {
			ownedVFs[vf] = true
		}
	}
	for _, pf := range cfg.BDFs {
		ownedPFs[pf] = true
	}
	pciMappings := vm.ReadProxmoxPCIMappings(h)
	localNode := reportLocalHostShortName(h)

	attached := 0
	for _, v := range vms {
		if isSafeVMNameToRedact(v.Name) {
			snap.vmNames = append(snap.vmNames, strings.TrimSpace(v.Name))
		}
		vgpuPCIs := make([]vm.Attachment, 0, len(v.HostPCIs))
		for _, a := range v.HostPCIs {
			if isReportVGPUAttachment(h, a, ownedVFs, ownedPFs, pciMappings, localNode) {
				vgpuPCIs = append(vgpuPCIs, a)
			}
		}
		if len(vgpuPCIs) == 0 && !v.ISOAttached {
			continue
		}
		v.HostPCIs = vgpuPCIs
		attached++
		anonLabel := fmt.Sprintf("vm#%d", attached)
		snap.attached = append(snap.attached, reportVMTarget{
			anonLabel: anonLabel,
			info:      v,
		})
		if v.ID != "" {
			snap.labelByRef[v.ID] = anonLabel
		}
		if v.Name != "" {
			snap.labelByRef[v.Name] = anonLabel
		}
	}
	return snap
}

func writeVMSummary(h sys.Host, snap reportVMSnapshot, out *bytes.Buffer) []reportVMTarget {
	if snap.detectErr != nil {
		fmt.Fprintf(out, "hypervisor: unknown (%v)\n", snap.detectErr)
		return nil
	}
	fmt.Fprintf(out, "hypervisor: %s\n", snap.backendKind)
	if snap.listErr != nil {
		fmt.Fprintf(out, "(could not list VMs: %v)\n", snap.listErr)
		return nil
	}

	var runningVGPUVMs []reportVMTarget
	for _, target := range snap.attached {
		v := target.info
		anonLabel := target.anonLabel
		state := "stopped"
		if v.Running {
			state = "running"
		}
		if v.Running && len(v.HostPCIs) > 0 {
			runningVGPUVMs = append(runningVGPUVMs, target)
		}
		osLabel := v.OSType
		if osLabel == "" {
			if v.IsWindows {
				osLabel = "windows"
			} else {
				osLabel = "unknown"
			}
		}
		videoLabel := v.VideoModel
		if videoLabel == "" {
			videoLabel = "unset"
		}
		shmemLabel := sanitizeShmemLabel(v.Shmem)

		var pcis []string
		for _, a := range v.HostPCIs {
			if a.VF == (devices.BDF{}) {
				vgpuType := a.PersistedType
				if vgpuType == 0 {
					vgpuType = a.MdevType
				}
				attrs := []string{
					fmt.Sprintf("vgpu_type=%d", vgpuType),
					fmt.Sprintf("pcie=%t", a.PCIe),
				}
				if a.Managed != nil {
					attrs = append(attrs, fmt.Sprintf("managed=%t", *a.Managed))
				}
				if a.ViaMdev {
					attrs = append(attrs, "via_mdev=true")
				}
				if a.ViaMapping {
					attrs = append(attrs, "via_mapping=true")
					if len(a.MappingBDFs) > 0 {
						attrs = append(attrs, fmt.Sprintf("pool_vfs=%d", len(a.MappingBDFs)))
					}
				}
				targetLabel := "unresolved"
				switch {
				case a.ViaMapping:
					targetLabel = "mapping"
				case a.ViaMdev:
					targetLabel = "mdev"
				}
				pcis = append(pcis, fmt.Sprintf("%s=%s(%s)", a.Slot, targetLabel, strings.Join(attrs, ",")))
				continue
			}
			vgpuType := vm.ReadVFCurrentType(h, a.VF)
			if vgpuType == 0 {
				vgpuType = a.PersistedType
			}
			if vgpuType == 0 {
				vgpuType = a.MdevType
			}
			drv := vm.ReadVFDriver(h, a.VF)
			if drv == "" {
				drv = "none"
			}
			attrs := []string{
				fmt.Sprintf("vgpu_type=%d", vgpuType),
				"drv=" + drv,
			}
			if pwr := vm.ReadVFPowerControl(h, a.VF); pwr != "" {
				attrs = append(attrs, "power="+pwr)
			}
			if bar1 := vm.ReadVFBAR1Size(h, a.VF); bar1 > 0 {
				attrs = append(attrs, "bar1="+formatByteSize(bar1))
			}
			if params := vm.ReadVFParams(h, a.VF); params != "" {
				attrs = append(attrs, "vgpu_params="+params)
			}
			attrs = append(attrs, fmt.Sprintf("pcie=%t", a.PCIe))
			if a.Managed != nil {
				attrs = append(attrs, fmt.Sprintf("managed=%t", *a.Managed))
			}
			if a.ViaMdev {
				attrs = append(attrs, "via_mdev=true")
			}
			if a.ViaMapping {
				attrs = append(attrs, "via_mapping=true")
			}
			pcis = append(pcis, fmt.Sprintf("%s=%s(%s)", a.Slot, a.VF, strings.Join(attrs, ",")))
		}
		fmt.Fprintf(out, "  %s: state=%s os=%s machine=%s bios=%s video=%s shmem=%s hyperv=%t kvm_hidden=%t qga=%t mmio64=%t iso=%t pcis=[%s]\n",
			anonLabel, state, osLabel, v.Machine, v.BIOS, videoLabel, shmemLabel,
			v.HasHyperV, v.KVMHidden, v.HasQGA, v.HasOVMFMMIO64, v.ISOAttached, strings.Join(pcis, ", "))
	}
	if len(snap.attached) == 0 {
		out.WriteString("  (no VMs with vGPU VFs or guest-tools ISO)\n")
	}
	return runningVGPUVMs
}

// --- Guest health probing (strict user permission gate, read-only, 3s Linux / 10s Windows per VM, sanitized) ---

const reportWindowsProbePS = `$ErrorActionPreference='SilentlyContinue';` +
	`$cv=Get-ItemProperty -Path 'HKLM:\SOFTWARE\Microsoft\Windows NT\CurrentVersion' -Name 'CurrentBuild','UBR';` +
	`$build=if($cv){"$($cv.CurrentBuild).$($cv.UBR)"}else{'unknown'};` +
	`$g=Get-ItemProperty -Path 'HKLM:\SYSTEM\CurrentControlSet\Control\GraphicsDrivers' -Name 'HwSchMode';` +
	`$ns=Get-ItemProperty -Path 'HKLM:\SYSTEM\CurrentControlSet\Services\nvlddmkm' -Name 'RMSetVgpuGspPluginOffloadMode';` +
	`$n=Get-ItemProperty -Path 'HKLM:\SYSTEM\CurrentControlSet\Services\nvlddmkm\Parameters' -Name 'RmDisableVgpuHwsBypass','RMSetVgpuGspPluginOffloadMode';` +
	`$p=Get-ItemProperty -Path 'HKLM:\SYSTEM\CurrentControlSet\Control\Session Manager\Power' -Name 'HiberbootEnabled';` +
	`$hwVal=if($null -ne $g -and $null -ne $g.HwSchMode){[string]$g.HwSchMode}else{'absent'};` +
	`$byVal=if($null -ne $n -and $null -ne $n.RmDisableVgpuHwsBypass){[string]$n.RmDisableVgpuHwsBypass}else{'absent'};` +
	`$offVal=if($null -ne $ns -and $null -ne $ns.RMSetVgpuGspPluginOffloadMode){[string]$ns.RMSetVgpuGspPluginOffloadMode}elseif($null -ne $n -and $null -ne $n.RMSetVgpuGspPluginOffloadMode){[string]$n.RMSetVgpuGspPluginOffloadMode}else{'absent'};` +
	`$hibVal=if($null -ne $p -and $null -ne $p.HiberbootEnabled){[string]$p.HiberbootEnabled}else{'absent'};` +
	`$hagsXml=Test-Path (Join-Path $env:ProgramData 'geforce-sriov\hags.xml');` +
	`"guest_os=windows"; "os_build=$build"; "HwSchMode=$hwVal"; "RmDisableVgpuHwsBypass=$byVal"; "service_RMSetVgpuGspPluginOffloadMode=$offVal"; "hags_xml=$hagsXml"; "HiberbootEnabled=$hibVal";` +
	`$clsByKey=@{};` +
	`foreach ($k in @(Get-ChildItem 'HKLM:\SYSTEM\CurrentControlSet\Control\Class\{4d36e968-e325-11ce-bfc1-08002be10318}' | Where-Object { $_.PSChildName -match '^\d{4}$' })) {` +
	` $pr=Get-ItemProperty $k.PSPath;` +
	` $clsByKey[$k.PSChildName]=$pr;` +
	` if ($pr.MatchingDeviceId -match 'ven_10de' -or $pr.ProviderName -match 'NVIDIA') {` +
	`  $co=if($null -ne $pr.RMSetVgpuGspPluginOffloadMode){[string]$pr.RMSetVgpuGspPluginOffloadMode}else{'absent'};` +
	`  "class_$($k.PSChildName)_RMSetVgpuGspPluginOffloadMode=$co"` +
	` }` +
	`};` +
	`foreach ($d in @(Get-PnpDevice -Class Display -PresentOnly)) {` +
	` $pci=if($d.InstanceId -match '(VEN_[0-9A-Fa-f]{4}&DEV_[0-9A-Fa-f]{4})'){$Matches[1].ToUpper()}else{'NON_PCI'};` +
	` $enumPr=Get-ItemProperty -Path ("HKLM:\SYSTEM\CurrentControlSet\Enum\" + $d.InstanceId) -Name 'Driver';` +
	` $pr=$null; if ($enumPr -and $enumPr.Driver -match '\\(\d{4})$') { $pr=$clsByKey[$Matches[1]] };` +
	` $dv=if($pr -and $pr.DriverVersion){[string]$pr.DriverVersion}else{'unknown'};` +
	` $inf=if($pr -and $pr.InfPath){[string]$pr.InfPath}else{'unknown'};` +
	` "adapter=$($d.FriendlyName) | pci=$pci | status=$($d.Status) | err=$($d.ConfigManagerErrorCode) | drv=$dv | inf=$inf"` +
	`};` +
	`foreach ($ev in @(Get-WinEvent -FilterHashtable @{LogName='System'; ProviderName=@('nvlddmkm','Display','dxgkrnl')} -MaxEvents 10)) {` +
	` "event=$($ev.TimeCreated.ToUniversalTime().ToString('yyyy-MM-ddTHH:mm:ssZ')) | provider=$($ev.ProviderName) | id=$($ev.Id) | level=$($ev.LevelDisplayName)"` +
	`}`

const reportLinuxProbeSH = `echo "guest_os=linux";` +
	`echo "kernel=$(uname -r 2>/dev/null || echo unknown)";` +
	`distro_id=unknown; distro_ver=unknown;` +
	`if [ -r /etc/os-release ]; then distro_id=$(grep -m1 '^ID=' /etc/os-release | cut -d= -f2- | tr -d '"'); distro_ver=$(grep -m1 '^VERSION_ID=' /etc/os-release | cut -d= -f2- | tr -d '"'); fi;` +
	`echo "distro=${distro_id}:${distro_ver}";` +
	`echo "nvidia_version=$(cat /sys/module/nvidia/version 2>/dev/null || echo unloaded)";` +
	`echo "nvidia_drm_modeset=$(cat /sys/module/nvidia_drm/parameters/modeset 2>/dev/null || echo absent)";` +
	`echo "nvidia_drm_fbdev=$(cat /sys/module/nvidia_drm/parameters/fbdev 2>/dev/null || echo absent)";` +
	`if [ -d /sys/module/drm_display_helper ]; then echo "drm_display_helper=yes"; else echo "drm_display_helper=no"; fi;` +
	`cards=$(ls /dev/dri/card* 2>/dev/null | tr '\n' ',' | sed 's/,$//'); echo "dri_cards=${cards:-none}";` +
	`if [ -r /etc/modprobe.d/nvidia-vgpu-guest.conf ]; then grep -E 'RMSetVgpuGspPluginOffloadMode|Rm4598628' /etc/modprobe.d/nvidia-vgpu-guest.conf 2>/dev/null | grep -vi 'licen' | head -n 4 | sed 's/^/guest_modprobe=/'; fi;` +
	`if command -v systemctl >/dev/null 2>&1; then echo "nvidia_gridd=$(systemctl is-active nvidia-gridd.service 2>/dev/null || echo inactive)"; fi;` +
	`if [ -r /proc/driver/nvidia/params ]; then grep -i '^RegistryDwords' /proc/driver/nvidia/params 2>/dev/null | grep -vi 'licen' | head -n 4 | sed 's/^/nv_param=/'; fi;` +
	`sess=tty;` +
	`if command -v loginctl >/dev/null 2>&1; then for sid in $(loginctl list-sessions --no-legend 2>/dev/null | awk '{print $1}'); do t=$(loginctl show-session "$sid" -p Type --value 2>/dev/null); if [ "$t" = "wayland" ] || [ "$t" = "x11" ]; then sess="$t"; break; fi; done; fi;` +
	`if [ "$sess" = "tty" ]; then if ls /run/user/*/wayland-* >/dev/null 2>&1; then sess=wayland; elif ls /tmp/.X11-unix/X* >/dev/null 2>&1; then sess=x11; fi; fi;` +
	`echo "session_type=$sess";` +
	`klog=$(dmesg 2>/dev/null | grep -Ei 'NVRM|Xid|nvidia-drm' | grep -vi 'licen' | tail -n 10);` +
	`if [ -z "$klog" ] && command -v journalctl >/dev/null 2>&1; then klog=$(journalctl -k -o cat -n 200 --no-pager 2>/dev/null | grep -Ei 'NVRM|Xid|nvidia-drm' | grep -vi 'licen' | tail -n 10); fi;` +
	`if [ -n "$klog" ]; then printf '%s\n' "$klog" | sed 's/^/dmesg=/'; fi;` +
	`if command -v nvidia-smi >/dev/null 2>&1; then if command -v timeout >/dev/null 2>&1; then timeout 2 nvidia-smi --query-gpu=name,driver_version --format=csv,noheader 2>/dev/null | head -n 4 | sed 's/^/gpu=/'; else nvidia-smi --query-gpu=name,driver_version --format=csv,noheader 2>/dev/null | head -n 4 | sed 's/^/gpu=/'; fi; fi`

func writeGuestHealthSection(
	ctx context.Context,
	h sys.Host,
	opts ReportOptions,
	runningVMs []reportVMTarget,
	redacted []string,
	out *bytes.Buffer,
	stderr io.Writer,
) {
	if len(runningVMs) == 0 {
		out.WriteString("  (no running vGPU VMs)\n")
		return
	}
	if opts.NoGuestProbe {
		out.WriteString("  skipped (--no-guest-probe)\n")
		return
	}

	probeCount := len(runningVMs)
	if probeCount > maxGuestProbeVMs {
		probeCount = maxGuestProbeVMs
	}

	if !opts.ProbeGuests {
		if !h.IsTTY(0) || opts.Stdin == nil {
			out.WriteString("  skipped (non-interactive; pass --probe-guests to include guest diagnostics)\n")
			return
		}
		if !promptGuestProbePermission(probeCount, opts.Stdin, stderr) {
			out.WriteString("  skipped (declined by user)\n")
			return
		}
	}

	agent, err := vm.DetectGuestAgent(h, "")
	if err != nil {
		out.WriteString("  (QEMU guest agent CLI unavailable)\n")
		return
	}

	for i := 0; i < probeCount; i++ {
		target := runningVMs[i]
		lines, ok := probeSingleGuest(ctx, agent, target.info, redacted)
		if !ok {
			fmt.Fprintf(out, "  %s: (guest agent unreachable or timed out)\n", target.anonLabel)
			continue
		}
		fmt.Fprintf(out, "  %s:\n", target.anonLabel)
		for _, line := range lines {
			fmt.Fprintf(out, "    %s\n", line)
		}
	}
	if len(runningVMs) > maxGuestProbeVMs {
		fmt.Fprintf(out, "  (capped at %d of %d running vGPU VMs)\n", maxGuestProbeVMs, len(runningVMs))
	}
}

func promptGuestProbePermission(vmCount int, stdin io.Reader, stderr io.Writer) bool {
	if stderr == nil {
		stderr = io.Discard
	}
	fmt.Fprintf(stderr, "geforce-sriov report: found %d running vGPU VM(s) eligible for read-only QEMU guest agent diagnostics (up to 10s timeout per VM).\n", vmCount)
	fmt.Fprintln(stderr, "What will be read:")
	fmt.Fprintln(stderr, "  - Windows: OS build, display adapters (model/PCI ID/status/error code/driver version/INF), RMSetVgpuGspPluginOffloadMode, HwSchMode, RmDisableVgpuHwsBypass, Fast Startup (HiberbootEnabled), and recent nvlddmkm/Display/dxgkrnl Event IDs.")
	fmt.Fprintln(stderr, "  - Linux: kernel release, distro ID, nvidia driver version, nvidia_drm (modeset/fbdev), drm_display_helper & /dev/dri/card*, non-license NVreg_RegistryDwords, session type (wayland/x11/tty), and recent guest NVRM/Xid dmesg lines.")
	fmt.Fprintln(stderr, "Never collected: license files, tokens, license server URLs, usernames, hostnames, IPs, MACs, or user files (all output is sanitized).")
	fmt.Fprintf(stderr, "Probe %d running vGPU VM(s) via QEMU guest agent for read-only driver diagnostics? [y/N]: ", vmCount)

	reader := bufio.NewReader(stdin)
	line, err := reader.ReadString('\n')
	if err != nil && strings.TrimSpace(line) == "" {
		return false
	}
	ans := strings.ToLower(strings.TrimSpace(line))
	return ans == "y" || ans == "yes"
}

func isGuestAgentUnreachableError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return true
	}
	msg := strings.ToLower(err.Error())
	for _, tok := range []string{
		"timed out",
		"timeout",
		"deadline exceeded",
		"guest agent is not running",
		"agent is not connected",
		"channel is not connected",
		"not configured",
		"not responding",
		"qmp command 'guest-ping' failed",
		"domain is not running",
	} {
		if strings.Contains(msg, tok) {
			return true
		}
	}
	return false
}

func probeSingleGuest(ctx context.Context, agent vm.GuestAgent, info vm.VMInfo, redacted []string) ([]string, bool) {
	tryWindows := func() (vm.GuestExecResult, error) {
		return agent.Exec(ctx, info.ID, guestProbeTimeoutWindows,
			"powershell.exe", "-NoProfile", "-NonInteractive", "-Command", reportWindowsProbePS)
	}
	tryLinux := func() (vm.GuestExecResult, error) {
		return agent.Exec(ctx, info.ID, guestProbeTimeoutLinux,
			"/bin/sh", "-c", reportLinuxProbeSH)
	}

	var res vm.GuestExecResult
	var err error
	if info.IsWindows {
		res, err = tryWindows()
		if (err != nil || strings.TrimSpace(res.Stdout) == "") && !isGuestAgentUnreachableError(err) {
			if lres, lerr := tryLinux(); lerr == nil && strings.TrimSpace(lres.Stdout) != "" {
				res, err = lres, nil
			}
		}
	} else {
		res, err = tryLinux()
		if (err != nil || strings.TrimSpace(res.Stdout) == "") && !isGuestAgentUnreachableError(err) {
			if wres, werr := tryWindows(); werr == nil && strings.TrimSpace(wres.Stdout) != "" {
				res, err = wres, nil
			}
		}
	}
	if err != nil || strings.TrimSpace(res.Stdout) == "" {
		return nil, false
	}

	var out []string
	for _, rawLine := range strings.Split(res.Stdout, "\n") {
		line := strings.TrimSpace(strings.TrimSuffix(rawLine, "\r"))
		if line == "" {
			continue
		}
		clean := Sanitize(line, redacted...)
		if clean == "" {
			continue
		}
		out = append(out, clean)
	}
	if len(out) == 0 {
		return nil, false
	}
	return out, true
}

var relevantLogTokens = []string{
	"geforce_sriov",
	"NVRM",
	"nvidia",
	"vgpu",
	"AER",
	"DMAR",
	"vfio",
	"Xid",
	"decompression failed",
	"Unknown symbol",
	"disagrees about version",
}

func filterRelevantLogs(raw string, maxLines int) string {
	var matched []string
	for _, line := range strings.Split(raw, "\n") {
		for _, tok := range relevantLogTokens {
			if strings.Contains(line, tok) {
				matched = append(matched, line)
				break
			}
		}
	}
	if len(matched) == 0 {
		return "(no matching lines)\n"
	}
	matched = collapseWFIDowngradeLines(matched)
	if len(matched) > maxLines {
		matched = matched[len(matched)-maxLines:]
	}
	return strings.Join(matched, "\n") + "\n"
}

// collapseWFIDowngradeLines deduplicates repetitive `gs_gb20x_gfxp_wfi` per-context
// bind lines (`downgraded`, `wfi_fallback`, or `real_gfxp`) when they exceed 8
// occurrences, keeping the first 3, one summary line, and the last 5.
func isRepetitiveGFXPWFILine(line string) bool {
	return strings.Contains(line, wfiDowngradeToken) ||
		strings.Contains(line, "gs_gb20x_gfxp_wfi: wfi_fallback") ||
		strings.Contains(line, "gs_gb20x_gfxp_wfi: real_gfxp")
}

func collapseWFIDowngradeLines(lines []string) []string {
	var wfiIdx []int
	for i, line := range lines {
		if isRepetitiveGFXPWFILine(line) {
			wfiIdx = append(wfiIdx, i)
		}
	}
	total := len(wfiIdx)
	if total <= 8 {
		return lines
	}

	omitCount := total - 8
	firstOmitted := wfiIdx[3]
	dropSet := make(map[int]bool, omitCount)
	for _, idx := range wfiIdx[3 : total-5] {
		dropSet[idx] = true
	}

	out := make([]string, 0, len(lines)-omitCount+1)
	for i, line := range lines {
		if i == firstOmitted {
			out = append(out, fmt.Sprintf("[... omitted %d repetitive gs_gb20x_gfxp_wfi downgrade lines (total %d) ...]", omitCount, total))
			continue
		}
		if dropSet[i] {
			continue
		}
		out = append(out, line)
	}
	return out
}

func boundLines(raw string, maxLines int) string {
	lines := strings.Split(strings.TrimRight(raw, "\n"), "\n")
	if len(lines) == 1 && lines[0] == "" {
		return "(empty)\n"
	}
	if len(lines) > maxLines {
		lines = lines[len(lines)-maxLines:]
	}
	return strings.Join(lines, "\n") + "\n"
}

func boundLinesHead(raw string, maxLines int) string {
	lines := strings.Split(strings.TrimRight(raw, "\n"), "\n")
	if len(lines) == 1 && lines[0] == "" {
		return "(empty)\n"
	}
	if len(lines) > maxLines {
		omitted := len(lines) - maxLines
		lines = append(lines[:maxLines], fmt.Sprintf("[... omitted %d trailing line(s) ...]", omitted))
	}
	return strings.Join(lines, "\n") + "\n"
}
