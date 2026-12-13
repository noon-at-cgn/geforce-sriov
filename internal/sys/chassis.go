// SPDX-License-Identifier: MIT

package sys

import (
	"strconv"
	"strings"
)

// IsPortableChassis reports whether the host appears to be a laptop, notebook,
// portable, handheld, tablet, convertible, or detachable system.
//
// It inspects SMBIOS /sys/class/dmi/id/chassis_type first:
//   - Portable codes (8, 9, 10, 11, 14, 30, 31, 32) return true.
//   - Explicit desktop, tower, server, rackmount, and blade codes
//     (3, 4, 5, 6, 7, 13, 15, 17, 23, 24, 25, 28, 29) return false immediately
//     without falling through to /sys/class/power_supply/BAT*, which may expose
//     UPS, RAID BBU, or HID peripheral batteries on non-portable hosts.
//   - When chassis_type is absent or generic (e.g. 1/2), it falls back to
//     checking whether /sys/class/power_supply contains any BAT* entry.
func IsPortableChassis(h Host) bool {
	if h == nil {
		return false
	}
	if raw, err := ReadTrimmed(h, h.SysfsPath("class", "dmi", "id", "chassis_type")); err == nil && raw != "" {
		if code, err := strconv.Atoi(raw); err == nil {
			switch code {
			case 8, 9, 10, 11, 14, 30, 31, 32:
				return true
			case 3, 4, 5, 6, 7, 13, 15, 17, 23, 24, 25, 28, 29:
				return false
			}
		}
	}
	if entries, err := h.ReadDir(h.SysfsPath("class", "power_supply")); err == nil {
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), "BAT") {
				return true
			}
		}
	}
	return false
}

// IsPortableChassisAt evaluates IsPortableChassis against a custom sysfs root
// directory (defaults to "/sys" when sysfsRoot is empty).
func IsPortableChassisAt(sysfsRoot string) bool {
	return IsPortableChassis(NewRealHost(sysfsRoot, ""))
}
