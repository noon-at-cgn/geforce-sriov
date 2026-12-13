// SPDX-License-Identifier: MIT

package status

import (
	"context"
	"fmt"
	"path/filepath"
	"sort"
	"strings"

	"github.com/noon-at-cgn/geforce-sriov/internal/activate"
	"github.com/noon-at-cgn/geforce-sriov/internal/config"
	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
)

var laptopSleepTargets = []string{
	"sleep.target",
	"suspend.target",
	"hibernate.target",
	"hybrid-sleep.target",
}

// isLaptopHost reports whether this host is a laptop (by configured d3cold=off,
// selected laptop GPU in the device catalog, SMBIOS portable chassis_type, or
// main system battery BAT* in /sys/class/power_supply).
func isLaptopHost(h sys.Host, cfg config.Config, cards []activate.CardInfo) bool {
	if cfg.D3ColdOff {
		return true
	}
	if len(cards) > 0 {
		for _, c := range cards {
			if cfg.HasCard(c.BDF) && c.Present && c.Device.Laptop {
				return true
			}
		}
	} else {
		for _, pf := range cfg.BDFs {
			if card := activate.InspectCard(h, pf); card.Present && card.Device.Laptop {
				return true
			}
		}
	}
	return sys.IsPortableChassis(h)
}

// evaluateLaptopPowerChecks verifies the two documented laptop host safeguards
// (sleep target masking and NVreg_DynamicPowerManagement=0) on laptop hosts.
// Returns nil on non-laptop hosts so desktop/server output is unchanged.
func evaluateLaptopPowerChecks(ctx context.Context, h sys.Host, cfg config.Config, cards []activate.CardInfo) []CheckItem {
	if !isLaptopHost(h, cfg, cards) {
		return nil
	}

	var items []CheckItem

	if sys.HasSystemd(h) {
		var unmasked []string
		for _, target := range laptopSleepTargets {
			if !isSystemdUnitMasked(ctx, h, target) {
				unmasked = append(unmasked, target)
			}
		}
		if len(unmasked) > 0 {
			items = append(items, CheckItem{
				OK:      false,
				Warn:    true,
				Subject: "laptop-sleep",
				Detail:  fmt.Sprintf("laptop sleep targets are not masked (%s); host suspend resets SR-IOV state and crashes running vGPU VMs", strings.Join(unmasked, ", ")),
				Fix:     "sudo systemctl mask sleep.target suspend.target hibernate.target hybrid-sleep.target",
			})
		} else {
			items = append(items, CheckItem{
				OK:      true,
				Subject: "laptop-sleep",
				Detail:  "sleep, suspend, hibernate, and hybrid-sleep targets are masked",
			})
		}
	}

	items = append(items, checkLaptopDynamicPowerManagement(h))
	return items
}

func isSystemdUnitMasked(ctx context.Context, h sys.Host, unit string) bool {
	for _, base := range []string{"/etc/systemd/system", "/run/systemd/system"} {
		if target, err := h.Readlink(rootRel(h, filepath.Join(base, unit))); err == nil && target == "/dev/null" {
			return true
		}
	}
	if _, err := h.LookPath("systemctl"); err == nil {
		// systemctl is-enabled exits with status 1 when a unit is masked or
		// masked-runtime; inspect trimmed stdout whenever systemctl executed.
		if res, err := runWithTimeout(ctx, h, diagCmdTimeout, "systemctl", "is-enabled", unit); err == nil || res.ExitCode >= 0 {
			state := strings.TrimSpace(res.Stdout)
			if state == "masked" || state == "masked-runtime" {
				return true
			}
		}
	}
	return false
}

func checkLaptopDynamicPowerManagement(h sys.Host) CheckItem {
	liveKnown, liveZero, liveRaw := readLiveDynamicPowerManagement(h)
	configured := hasModprobeDynamicPowerManagementZero(h) || hasCmdlineDynamicPowerManagementZero(h)

	if liveKnown {
		if liveZero {
			return CheckItem{
				OK:      true,
				Subject: "laptop-d3cold",
				Detail:  "NVreg_DynamicPowerManagement=0 is active",
			}
		}
		if configured {
			return CheckItem{
				OK:      false,
				Warn:    true,
				Subject: "laptop-d3cold",
				Detail:  fmt.Sprintf("loaded nvidia module has DynamicPowerManagement=%s (NVreg_DynamicPowerManagement=0 is configured in modprobe.d; reboot to apply)", liveRaw),
				Fix:     "sudo reboot",
			}
		}
		return CheckItem{
			OK:      false,
			Warn:    true,
			Subject: "laptop-d3cold",
			Detail:  fmt.Sprintf("NVreg_DynamicPowerManagement=0 is not configured (active DynamicPowerManagement=%s); NVIDIA runtime D3cold resets SR-IOV state on idle laptops", liveRaw),
			Fix:     "add 'options nvidia NVreg_DynamicPowerManagement=0' to /etc/modprobe.d/nvidia-no-d3.conf and reboot",
		}
	}

	if configured {
		return CheckItem{
			OK:      true,
			Subject: "laptop-d3cold",
			Detail:  "NVreg_DynamicPowerManagement=0 is configured",
		}
	}

	return CheckItem{
		OK:      false,
		Warn:    true,
		Subject: "laptop-d3cold",
		Detail:  "NVreg_DynamicPowerManagement=0 is not configured; NVIDIA runtime D3cold resets SR-IOV state on idle laptops",
		Fix:     "add 'options nvidia NVreg_DynamicPowerManagement=0' to /etc/modprobe.d/nvidia-no-d3.conf and reboot",
	}
}

func readLiveDynamicPowerManagement(h sys.Host) (known bool, isZero bool, raw string) {
	if data, err := h.ReadFile(h.ProcPath("driver", "nvidia", "params")); err == nil {
		for _, line := range strings.Split(string(data), "\n") {
			if strings.HasPrefix(line, "DynamicPowerManagement:") {
				val := strings.TrimSpace(strings.TrimPrefix(line, "DynamicPowerManagement:"))
				return true, isZeroParamValue(val), val
			}
		}
	}
	if val, err := sys.ReadTrimmed(h, h.SysfsPath("module", "nvidia", "parameters", "NVreg_DynamicPowerManagement")); err == nil && val != "" {
		return true, isZeroParamValue(val), val
	}
	return false, false, ""
}

func hasModprobeDynamicPowerManagementZero(h sys.Host) bool {
	modprobeDir := rootRel(h, "/etc/modprobe.d")
	entries, err := h.ReadDir(modprobeDir)
	if err != nil {
		return false
	}
	var confNames []string
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".conf") {
			continue
		}
		confNames = append(confNames, e.Name())
	}
	sort.Strings(confNames)

	seen := false
	lastZero := false
	for _, name := range confNames {
		data, err := h.ReadFile(filepath.Join(modprobeDir, name))
		if err != nil {
			continue
		}
		for _, rawLine := range strings.Split(string(data), "\n") {
			line, _, _ := strings.Cut(rawLine, "#")
			fields := strings.Fields(line)
			if len(fields) < 3 || fields[0] != "options" || fields[1] != "nvidia" {
				continue
			}
			for _, tok := range fields[2:] {
				if k, v, ok := strings.Cut(tok, "="); ok && k == "NVreg_DynamicPowerManagement" {
					seen = true
					lastZero = isZeroParamValue(v)
				}
			}
		}
	}
	return seen && lastZero
}

func hasCmdlineDynamicPowerManagementZero(h sys.Host) bool {
	cmdline, err := h.Cmdline()
	if err != nil || strings.TrimSpace(cmdline) == "" {
		return false
	}
	seen := false
	lastZero := false
	for _, tok := range strings.Fields(cmdline) {
		if k, v, ok := strings.Cut(tok, "="); ok && k == "nvidia.NVreg_DynamicPowerManagement" {
			seen = true
			lastZero = isZeroParamValue(v)
		}
	}
	return seen && lastZero
}

func isZeroParamValue(v string) bool {
	v = strings.TrimSpace(v)
	return v == "0" || strings.EqualFold(v, "0x0") || strings.EqualFold(v, "0x00")
}
