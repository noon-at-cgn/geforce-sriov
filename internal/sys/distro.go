// SPDX-License-Identifier: MIT

package sys

import (
	"sort"
	"strconv"
	"strings"
)

// HasSystemd reports whether the host is booted under systemd (/run/systemd/system is a directory).
func HasSystemd(h Host) bool {
	if h == nil {
		return false
	}
	fi, err := h.Stat(h.RootPath("run", "systemd", "system"))
	return err == nil && fi.IsDir()
}

// IsUnraid reports whether the host is running Unraid OS
// (/etc/unraid-version exists or the running kernel release ends with "-Unraid").
func IsUnraid(h Host) bool {
	if h == nil {
		return false
	}
	if _, err := h.Stat(h.RootPath("etc", "unraid-version")); err == nil {
		return true
	}
	if kver, err := h.KernelRelease(); err == nil && strings.HasSuffix(kver, "-Unraid") {
		return true
	}
	return false
}

// UnraidVersion parses version="..." from /etc/unraid-version, returning "" if absent or malformed.
func UnraidVersion(h Host) string {
	if h == nil {
		return ""
	}
	data, err := h.ReadFile(h.RootPath("etc", "unraid-version"))
	if err != nil {
		return ""
	}
	for _, raw := range strings.Split(string(data), "\n") {
		line := strings.TrimSpace(strings.TrimSuffix(raw, "\r"))
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		if strings.TrimSpace(k) == "version" {
			return strings.Trim(strings.TrimSpace(v), `"'`)
		}
	}
	return ""
}

func parseOSRelease(h Host) map[string]string {
	if h == nil {
		return nil
	}
	var data []byte
	var err error
	for _, p := range []string{
		h.RootPath("etc", "os-release"),
		h.RootPath("usr", "lib", "os-release"),
	} {
		data, err = h.ReadFile(p)
		if err == nil {
			break
		}
	}
	if err != nil {
		return nil
	}
	fields := make(map[string]string)
	for _, raw := range strings.Split(string(data), "\n") {
		line := strings.TrimSpace(strings.TrimSuffix(raw, "\r"))
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		key := strings.TrimSpace(k)
		val := strings.Trim(strings.TrimSpace(v), `"'`)
		if key != "" {
			fields[key] = val
		}
	}
	return fields
}

func isOpenSUSEToken(tok string) bool {
	switch strings.ToLower(strings.TrimSpace(tok)) {
	case "opensuse", "opensuse-tumbleweed", "opensuse-leap", "opensuse-slowroll", "opensuse-microos", "sles", "sled", "suse":
		return true
	default:
		return false
	}
}

// IsOpenSUSE reports whether the host is running openSUSE (Tumbleweed, Leap,
// Slowroll, MicroOS) or SLES/SLED based on /etc/os-release (or /usr/lib/os-release
// / /etc/SuSE-release).
func IsOpenSUSE(h Host) bool {
	if h == nil {
		return false
	}
	fields := parseOSRelease(h)
	if len(fields) > 0 {
		if isOpenSUSEToken(fields["ID"]) {
			return true
		}
		for _, like := range strings.Fields(fields["ID_LIKE"]) {
			if isOpenSUSEToken(like) {
				return true
			}
		}
		return false
	}
	_, err := h.Stat(h.RootPath("etc", "SuSE-release"))
	return err == nil
}

// IsOpenSUSETumbleweed reports whether the host is running rolling openSUSE
// Tumbleweed or Slowroll.
func IsOpenSUSETumbleweed(h Host) bool {
	if h == nil {
		return false
	}
	fields := parseOSRelease(h)
	if len(fields) == 0 {
		return false
	}
	id := strings.ToLower(fields["ID"])
	if id == "opensuse-tumbleweed" || id == "opensuse-slowroll" {
		return true
	}
	return IsOpenSUSE(h) && strings.Contains(strings.ToLower(fields["PRETTY_NAME"]), "tumbleweed")
}

// OpenSUSEHeaderPackage returns the openSUSE/SLES kernel headers package name
// corresponding to kernel release kver (for example "kernel-default-devel").
func OpenSUSEHeaderPackage(kver string) string {
	lk := strings.ToLower(strings.TrimSpace(kver))
	switch {
	case strings.Contains(lk, "-longterm"):
		return "kernel-longterm-devel"
	case strings.Contains(lk, "-vanilla"):
		return "kernel-vanilla-devel"
	case strings.Contains(lk, "-preempt"):
		return "kernel-preempt-devel"
	case strings.Contains(lk, "-rt"):
		return "kernel-rt-devel"
	case strings.Contains(lk, "-pae"):
		return "kernel-pae-devel"
	default:
		return "kernel-default-devel"
	}
}

// procStateFromStat parses the single-character process state field from
// /proc/<pid>/stat (the first token after the last ')'). Returns 0 if malformed.
func procStateFromStat(stat string) byte {
	idx := strings.LastIndexByte(stat, ')')
	if idx < 0 || idx+2 >= len(stat) {
		return 0
	}
	rest := strings.TrimSpace(stat[idx+1:])
	if len(rest) == 0 {
		return 0
	}
	return rest[0]
}

// FindPIDsByComm scans /proc/<pid>/comm for live processes whose comm matches comm
// (accounting for the 15-byte Linux TASK_COMM_LEN limit), skipping zombie ('Z')
// and dead ('X'/'x') tasks, and returns matching PIDs sorted ascending.
func FindPIDsByComm(h Host, comm string) []int {
	if h == nil || comm == "" {
		return nil
	}
	entries, err := h.ReadDir(h.ProcPath())
	if err != nil {
		return nil
	}
	shortComm := comm
	if len(shortComm) > 15 {
		shortComm = shortComm[:15]
	}
	var pids []int
	for _, de := range entries {
		pid, err := strconv.Atoi(de.Name())
		if err != nil || pid <= 0 {
			continue
		}
		got, err := ReadTrimmed(h, h.ProcPath(de.Name(), "comm"))
		if err != nil {
			continue
		}
		if got != comm && got != shortComm {
			continue
		}
		if stat, serr := ReadTrimmed(h, h.ProcPath(de.Name(), "stat")); serr == nil {
			switch procStateFromStat(stat) {
			case 'Z', 'X', 'x':
				continue
			}
		}
		pids = append(pids, pid)
	}
	sort.Ints(pids)
	return pids
}
