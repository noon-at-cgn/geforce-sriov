// SPDX-License-Identifier: MIT

package main

import (
	"context"
	"fmt"
	"io"
	"strconv"
	"strings"

	"github.com/noon-at-cgn/geforce-sriov/internal/activate"
	"github.com/noon-at-cgn/geforce-sriov/internal/config"
	"github.com/noon-at-cgn/geforce-sriov/internal/devices"
	"github.com/noon-at-cgn/geforce-sriov/internal/driver"
	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
)

const bootHealTimeoutUSec = 300_000_000 // 300s EXTEND_TIMEOUT_USEC for kbuild

// bootHealIfNeeded is the self-healing host update guard invoked by
// `geforce-sriov livepatch --load-driver` right BEFORE `modprobe nvidia`.
//
// If nvidia.ko* for the running kernel is missing OR its SHA-256 differs from
// driver-builds/<kver>'s module_sha256 (for example, `dkms autoinstall`
// overwrote it with stock or a new kernel booted after headers arrived), AND
// both /lib/modules/<kver>/build and /usr/src/nvidia-<ver> exist, it rebuilds
// the patched module automatically before `modprobe nvidia` runs.
//
// If headers are absent, it logs a single crisp line naming the exact header
// package and returns cleanly so boot is never blocked.
func bootHealIfNeeded(
	ctx context.Context,
	h sys.Host,
	cfg config.Config,
	patcher driver.Patcher,
	out, errOut io.Writer,
) (rebuilt bool, err error) {
	kver, kerr := h.KernelRelease()
	if kerr != nil || kver == "" {
		return false, nil
	}

	// Only heal hosts that have an existing geforce-sriov driver-build record.
	rec, hasKernelRec := readBuildRecord(h, config.DriverBuildPathForKernel(kver))
	baseRec, hasAnyRec := readBuildRecord(h, config.DriverBuildPath)
	if !hasKernelRec && !hasAnyRec {
		return false, nil
	}
	if !hasKernelRec && baseRec.Kernel == kver {
		rec = baseRec
		hasKernelRec = true
	}

	// Fast path: check whether nvidia.ko matches its recorded SHA-256 + XZ compatibility
	// AND whether any staged helper modules (geforce_sriov / geforce_sriov_plm) are
	// missing for kver (common on non-DKMS hosts after a kernel upgrade).
	modPath, _ := driver.FindInstalledModule(h, kver, "nvidia")
	xzIncompatiblePath := ""
	nvidiaUpToDate := false
	if hasKernelRec && modPath != "" && rec.ModuleSHA256 != "" {
		if sum, serr := sys.FileSHA256(h, modPath); serr == nil && sum == rec.ModuleSHA256 {
			if xzOK, badPath := driver.InstalledXZModulesCompatible(h, kver, nil); xzOK {
				nvidiaUpToDate = true
			} else {
				xzIncompatiblePath = badPath
			}
		}
	}

	needPLM := hostNeedsPLMHelperFromSysfs(h, cfg)
	helpersMissing := missingStagedHelperModules(h, kver, needPLM)
	if nvidiaUpToDate && !helpersMissing {
		return false, nil
	}

	// Drift or missing module detected. Check whether kernel headers exist.
	buildMakefile := h.RootPath("lib", "modules", kver, "build", "Makefile")
	if _, serr := h.Stat(buildMakefile); serr != nil {
		pkg := headerPackageName(kver)
		fmt.Fprintf(errOut,
			"geforce-sriov: boot auto-rebuild skipped for kernel %s: headers missing; install %s and run 'sudo geforce-sriov rebuild'\n",
			kver, pkg)
		return false, nil
	}

	// Extend systemd timeout before kbuild begins.
	_ = h.SystemdNotify(fmt.Sprintf("EXTEND_TIMEOUT_USEC=%d", bootHealTimeoutUSec))

	if !nvidiaUpToDate {
		// Check whether /usr/src/nvidia-<ver> exists.
		driverVer := rec.DriverVersion
		if driverVer == "" {
			driverVer = baseRec.DriverVersion
		}
		if driverVer == "" {
			if detected, derr := driver.DetectInstalledDriverVersion(h); derr == nil {
				driverVer = detected
			}
		}
		if driverVer == "" {
			fmt.Fprintf(errOut,
				"geforce-sriov: boot auto-rebuild skipped for kernel %s: no /usr/src/nvidia-* source tree found\n",
				kver)
			return false, nil
		}
		srcDir := h.RootPath("usr", "src", "nvidia-"+driverVer)
		if !driver.HasCompleteDriverSource(h, srcDir) {
			if detected, derr := driver.DetectInstalledDriverVersion(h); derr == nil {
				driverVer = detected
			} else {
				fmt.Fprintf(errOut,
					"geforce-sriov: boot auto-rebuild skipped for kernel %s: %s not found or incomplete\n",
					kver, srcDir)
				return false, nil
			}
		}

		if xzIncompatiblePath != "" {
			fmt.Fprintf(out, "geforce-sriov: %s uses an incompatible XZ check type (in-kernel decompression requires CRC32); rebuilding before loading driver\n", xzIncompatiblePath)
		} else {
			fmt.Fprintf(out, "geforce-sriov: nvidia.ko for kernel %s is missing or changed; rebuilding before loading driver\n", kver)
		}

		linuxGuestPath := rec.LinuxPkgPath
		if linuxGuestPath == "" {
			linuxGuestPath = baseRec.LinuxPkgPath
		}
		linuxGuestVer := rec.LinuxPkgVersion
		if linuxGuestVer == "" {
			linuxGuestVer = baseRec.LinuxPkgVersion
		}
		nvkmsPath := rec.NVKMSPath
		if nvkmsPath == "" {
			nvkmsPath = baseRec.NVKMSPath
		}
		nvkmsVer := rec.NVKMSVersion
		if nvkmsVer == "" {
			nvkmsVer = baseRec.NVKMSVersion
		}

		cards := toDriverCardsCtx(ctx, h, activate.ScanNVIDIAGPUs(h))
		_, prepErr := driver.Prepare(ctx, h, driver.PrepareOptions{
			Config:            cfg,
			Cards:             cards,
			Kernel:            kver,
			DriverVersion:     driverVer,
			LinuxGuestRunPath: linuxGuestPath,
			LinuxGuestVersion: linuxGuestVer,
			NVKMSSourcePath:   nvkmsPath,
			NVKMSVersion:      nvkmsVer,
			Patcher:           patcher,
			Rebuild:           true,
		})
		if prepErr != nil {
			fmt.Fprintf(errOut, "geforce-sriov: boot auto-rebuild for kernel %s failed: %v\n", kver, prepErr)
			return false, prepErr
		}
	} else {
		fmt.Fprintf(out, "geforce-sriov: helper kernel module(s) for kernel %s are missing; rebuilding before loading driver\n", kver)
	}

	// Rebuild staged helper modules (geforce_sriov and, when needed, geforce_sriov_plm)
	// whenever helpers are missing OR nvidia.ko was rebuilt on a non-DKMS host.
	_, dkmsErr := h.LookPath("dkms")
	if helpersMissing || dkmsErr != nil {
		if helperErr := driver.RebuildHelperModulesForKernel(h, kver, needPLM, func(format string, args ...any) {
			fmt.Fprintf(out, "geforce-sriov: "+format+"\n", args...)
		}); helperErr != nil {
			fmt.Fprintf(errOut, "geforce-sriov: boot auto-rebuild helper modules for kernel %s failed: %v\n", kver, helperErr)
			return false, helperErr
		}
	}

	fmt.Fprintf(out, "geforce-sriov: boot auto-rebuild for kernel %s succeeded\n", kver)
	return true, nil
}

// hostNeedsPLMHelper reports whether geforce_sriov_plm.ko should be built/maintained
// for this host (either already staged in /usr/src/geforce-sriov-plm-* or required by
// any selected Ampere/Ada card for ARI, VF BAR1, or Tensor FP32).
func hostNeedsPLMHelper(h sys.Host, cfg config.Config, cards []driver.CardInfo) bool {
	if len(driver.InstalledDKMSVersions(h, driver.DKMSPLMModuleName)) > 0 {
		return true
	}
	for _, c := range cards {
		if len(cfg.BDFs) > 0 && !cfg.HasCard(c.BDF) {
			continue
		}
		if c.Device.Generation == devices.GenAmpere || c.Device.Generation == devices.GenAda {
			if cfg.ARI || cfg.TensorFP32 || cfg.VFBAR1Enabled(c.BDF) {
				return true
			}
		}
	}
	return false
}

// hostNeedsPLMHelperFromSysfs is the subprocess-free variant of hostNeedsPLMHelper
// used on bootHealIfNeeded's fast path.
func hostNeedsPLMHelperFromSysfs(h sys.Host, cfg config.Config) bool {
	if len(driver.InstalledDKMSVersions(h, driver.DKMSPLMModuleName)) > 0 {
		return true
	}
	for _, c := range activate.ScanNVIDIAGPUs(h) {
		if len(cfg.BDFs) > 0 && !cfg.HasCard(c.BDF) {
			continue
		}
		if c.Device.Generation == devices.GenAmpere || c.Device.Generation == devices.GenAda {
			if cfg.ARI || cfg.TensorFP32 || cfg.VFBAR1Enabled(c.BDF) {
				return true
			}
		}
	}
	return false
}

// hasStagedHelperMakefile reports whether /usr/src/<pkg>-<ver>/Makefile is staged on h.
func hasStagedHelperMakefile(h sys.Host, pkg string) bool {
	cur := h.RootPath("usr", "src", pkg+"-"+devices.Version, "Makefile")
	if _, err := h.Stat(cur); err == nil {
		return true
	}
	for _, v := range driver.InstalledDKMSVersions(h, pkg) {
		if _, err := h.Stat(h.RootPath("usr", "src", pkg+"-"+v, "Makefile")); err == nil {
			return true
		}
	}
	return false
}

// missingStagedHelperModules reports whether any staged helper module (geforce_sriov,
// or geforce_sriov_plm when needPLM is true) is missing from /lib/modules/<kver>.
func missingStagedHelperModules(h sys.Host, kver string, needPLM bool) bool {
	if hasStagedHelperMakefile(h, driver.DKMSModuleName) {
		if p, _ := driver.FindInstalledModule(h, kver, "geforce_sriov"); p == "" {
			return true
		}
	}
	if needPLM && hasStagedHelperMakefile(h, driver.DKMSPLMModuleName) {
		if p, _ := driver.FindInstalledModule(h, kver, "geforce_sriov_plm"); p == "" {
			return true
		}
	}
	return false
}

func headerPackageName(kver string) string {
	return driver.HeaderPackageName(kver)
}

func readBuildRecord(h sys.Host, logicalPath string) (config.BuildRecord, bool) {
	data, err := h.ReadFile(h.RootPath(strings.TrimPrefix(logicalPath, "/")))
	if err != nil {
		return config.BuildRecord{}, false
	}
	rec, err := config.ParseBuildRecord(data)
	if err != nil {
		return config.BuildRecord{}, false
	}
	return rec, true
}

func readModuleHWTotalVFs(h sys.Host) map[devices.BDF]int {
	if h == nil {
		return nil
	}
	raw, err := sys.ReadTrimmed(h, h.SysfsPath("module", "geforce_sriov", "parameters", "hw_totalvfs"))
	if err != nil || raw == "" {
		return nil
	}
	out := make(map[devices.BDF]int)
	for _, entry := range strings.Split(raw, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		lhs, rhs, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		bdf, err := devices.ParsePF(strings.TrimSpace(lhs))
		if err != nil {
			continue
		}
		n, err := strconv.Atoi(strings.TrimSpace(rhs))
		if err != nil || n < 0 {
			continue
		}
		out[bdf] = n
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func toDriverCards(h sys.Host, actCards []activate.CardInfo) []driver.CardInfo {
	return toDriverCardsCtx(context.Background(), h, actCards)
}

func toDriverCardsCtx(ctx context.Context, h sys.Host, actCards []activate.CardInfo) []driver.CardInfo {
	hwMap := readModuleHWTotalVFs(h)
	out := make([]driver.CardInfo, 0, len(actCards))
	for _, c := range actCards {
		hwTotal := c.HWTotalVFs
		if mVal, ok := hwMap[c.BDF]; ok && mVal > 0 {
			hwTotal = mVal
		}
		if hwTotal == 0 && c.HasSRIOV && !c.Device.Generation.HiddenCaps() {
			hwTotal = c.TotalVFs
		}
		out = append(out, driver.CardInfo{
			BDF:        c.BDF,
			Device:     c.Device,
			IsBootGPU:  c.BootVGA,
			FBTotalMiB: c.FBTotalMiB,
			BAR1Size:   c.BAR1Size,
			HWTotalVFs: hwTotal,
		})
	}
	driver.PopulateCardsFBTotalMiB(ctx, h, out)
	return out
}
