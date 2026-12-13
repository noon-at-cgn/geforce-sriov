package activate

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	geforcesriov "github.com/noon-at-cgn/geforce-sriov"
	"github.com/noon-at-cgn/geforce-sriov/internal/config"
	"github.com/noon-at-cgn/geforce-sriov/internal/devices"
	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
)

const (
	vgpudDropInPath         = "/etc/systemd/system/nvidia-vgpud.service.d/geforce-sriov.conf"
	vgpudDropInTemplate     = "systemd/nvidia-vgpud.service.d/geforce-sriov.conf.in"
	vgpuMgrDropInPath       = "/etc/systemd/system/nvidia-vgpu-mgr.service.d/geforce-sriov.conf"
	vgpuMgrDropInTemplate   = "systemd/nvidia-vgpu-mgr.service.d/geforce-sriov.conf.in"
	xidLogdDropInPath       = "/etc/systemd/system/nvidia-xid-logd.service.d/geforce-sriov.conf"
	xidLogdDropInTemplate   = "systemd/nvidia-xid-logd.service.d/geforce-sriov.conf.in"
	unselectedReleaseDriver = "geforce-sriov-released"
)

// RenderVGPUDDropIn renders the embedded nvidia-vgpud drop-in template.
// When needIdentity is false, the Environment=LD_PRELOAD= line is omitted while
// retaining ConditionKernelCommandLine, ExecStartPre, and EnvironmentFile.
func RenderVGPUDDropIn(binDir, hookPath string, needIdentity bool) (string, error) {
	raw, err := geforcesriov.SystemdUnits.ReadFile(vgpudDropInTemplate)
	if err != nil {
		return "", fmt.Errorf("read embedded template %s: %w", vgpudDropInTemplate, err)
	}
	r := strings.NewReplacer(
		"@VERSION@", devices.Version,
		"@BINDIR@", binDir,
		"@HOOK@", hookPath,
	)
	rendered := r.Replace(string(raw))
	if needIdentity {
		return rendered, nil
	}
	var out []string
	for _, line := range strings.Split(rendered, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "Environment=LD_PRELOAD=") {
			continue
		}
		out = append(out, line)
	}
	return strings.Join(out, "\n"), nil
}

// RenderSkipDropIn renders an embedded ConditionKernelCommandLine=!geforce_sriov.skip
// drop-in template (such as nvidia-vgpu-mgr or nvidia-xid-logd).
func RenderSkipDropIn(templatePath string) (string, error) {
	raw, err := geforcesriov.SystemdUnits.ReadFile(templatePath)
	if err != nil {
		return "", fmt.Errorf("read embedded template %s: %w", templatePath, err)
	}
	return strings.ReplaceAll(string(raw), "@VERSION@", devices.Version), nil
}

func systemdUnitExists(host sys.Host, unitName string) bool {
	for _, dir := range []string{"/etc/systemd/system", "/usr/lib/systemd/system", "/lib/systemd/system"} {
		if _, err := host.Stat(rootRel(host, filepath.Join(dir, unitName))); err == nil {
			return true
		}
	}
	return false
}

// IsVGPUMgrActive reports whether nvidia-vgpu-mgr is currently running.
// On systemd hosts it queries nvidia-vgpu-mgr.service; on non-systemd hosts
// (such as Unraid) it scans /proc/<pid>/comm for nvidia-vgpu-mgr.
func IsVGPUMgrActive(ctx context.Context, host sys.Host) bool {
	if sys.HasSystemd(host) {
		active, _ := host.IsUnitActive(ctx, "nvidia-vgpu-mgr.service")
		return active
	}
	return len(sys.FindPIDsByComm(host, "nvidia-vgpu-mgr")) > 0
}

// CheckVGPUDaemons reports the health of both nvidia-vgpud and nvidia-vgpu-mgr.
// On systemd hosts it checks nvidia-vgpud.service (including oneshot completion)
// and nvidia-vgpu-mgr.service. On non-systemd hosts it checks /run/geforce-sriov/vgpud.ok
// (matching current boot ID) or populated VF mdev_supported_types alongside IsVGPUMgrActive.
func CheckVGPUDaemons(ctx context.Context, host sys.Host) (vgpudOK bool, mgrOK bool) {
	if sys.HasSystemd(host) {
		vgpudOK = isSystemdVGPUDHealthy(ctx, host)
		mgrOK, _ = host.IsUnitActive(ctx, "nvidia-vgpu-mgr.service")
		return vgpudOK, mgrOK
	}
	mgrOK = IsVGPUMgrActive(ctx, host)
	vgpudOK = isDirectVGPUDHealthy(host)
	return vgpudOK, mgrOK
}

func isSystemdVGPUDHealthy(ctx context.Context, host sys.Host) bool {
	if active, _ := host.IsUnitActive(ctx, "nvidia-vgpud.service"); active {
		return true
	}
	res, err := host.Run(ctx, "systemctl", "show",
		"-p", "ActiveState,SubState,Type,Result,ExecMainStatus,ExecMainStartTimestampMonotonic",
		"nvidia-vgpud.service")
	if err != nil || res.ExitCode != 0 {
		return false
	}
	props := make(map[string]string)
	for _, raw := range strings.Split(res.Stdout, "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(raw), "=")
		if ok {
			props[k] = v
		}
	}
	if props["ActiveState"] == "active" {
		return true
	}
	return props["Type"] == "oneshot" &&
		props["Result"] == "success" &&
		props["ExecMainStatus"] == "0" &&
		props["ExecMainStartTimestampMonotonic"] != "" &&
		props["ExecMainStartTimestampMonotonic"] != "0"
}

func isDirectVGPUDHealthy(host sys.Host) bool {
	if isVGPUDOKForCurrentBoot(host) {
		return true
	}
	return anyHostVFHasMdevTypes(host)
}

func isVGPUDOKForCurrentBoot(host sys.Host) bool {
	raw, err := sys.ReadTrimmed(host, rootRel(host, config.VGPUDOKPath))
	if err != nil || raw == "" {
		return false
	}
	bootID, err := host.BootID()
	if err != nil || bootID == "" {
		return true
	}
	return raw == bootID
}

func anyHostVFHasMdevTypes(host sys.Host) bool {
	pciDir := host.SysfsPath("bus", "pci", "devices")
	entries, err := host.ReadDir(pciDir)
	if err != nil {
		return false
	}
	for _, de := range entries {
		devDir := filepath.Join(pciDir, de.Name())
		if _, err := host.Lstat(filepath.Join(devDir, "physfn")); err != nil {
			continue
		}
		if mdevs, err := host.ReadDir(filepath.Join(devDir, "mdev_supported_types")); err == nil && len(mdevs) > 0 {
			return true
		}
	}
	return false
}

// vgpudTypeTableNeedsHook reports whether /var/lib/geforce-sriov/vgpud-type-table.env
// configures a scaled vgpuConfig.xml (NV_VGPU_CFG_FILE) or per-BDF synthetic subsystem
// override (GEFORCE_SRIOV_SUBSYSTEM_<addr>). Scaled vgpuConfig.xml rewrites <pgpu>
// subsystemId entries (e.g. 0x1030/0x1060), which requires libgeforce_sriov.so to be
// preloaded into nvidia-vgpud even on native target PCI ID cards (0x2230, 0x26b1, 0x2bb5)
// where PCI device-ID spoofing is not needed (hook/gs_hook.c handles !identity subsystem-only
// presentation).
func vgpudTypeTableNeedsHook(host sys.Host) bool {
	if host == nil {
		return false
	}
	for _, kv := range readEnvFileLines(host, config.VGPUDEnvPath) {
		k, v, ok := strings.Cut(kv, "=")
		if !ok || strings.TrimSpace(v) == "" {
			continue
		}
		if strings.HasPrefix(k, "GEFORCE_SRIOV_SUBSYSTEM_") || k == "NV_VGPU_CFG_FILE" {
			return true
		}
	}
	return false
}

// InstallVGPUDDropIn manages nvidia-vgpud.service.d/geforce-sriov.conf as well as
// the matching ConditionKernelCommandLine=!geforce_sriov.skip drop-ins for
// nvidia-vgpu-mgr.service (always) and nvidia-xid-logd.service (when installed).
// Whenever at least one GPU is selected (hasSelectedCards), the drop-ins are
// installed so ConditionKernelCommandLine, ExecStartPre readiness checks,
// and EnvironmentFile (NV_VGPU_CFG_FILE) stay active; Environment=LD_PRELOAD=
// is included in nvidia-vgpud whenever needIdentity is true OR a scaled type table
// / subsystem override (vgpud-type-table.env) is present. The drop-ins are removed
// only when zero GPUs are selected.
//
// On non-systemd hosts it writes /var/lib/geforce-sriov/vgpud-launch.env instead
// of touching /etc/systemd/system or calling systemctl.
func InstallVGPUDDropIn(ctx context.Context, host sys.Host, hasSelectedCards, needIdentity bool, opts Options) error {
	opts = opts.withDefaults()
	needHook := needIdentity || vgpudTypeTableNeedsHook(host)
	if !sys.HasSystemd(host) {
		return installVGPUDLaunchEnv(host, hasSelectedCards, needHook, opts)
	}
	dropIn := rootRel(host, vgpudDropInPath)
	mgrDropIn := rootRel(host, vgpuMgrDropInPath)
	xidDropIn := rootRel(host, xidLogdDropInPath)

	if !hasSelectedCards {
		removed := false
		for _, pair := range [][2]string{
			{vgpudDropInPath, dropIn},
			{vgpuMgrDropInPath, mgrDropIn},
			{xidLogdDropInPath, xidDropIn},
		} {
			if _, err := host.Stat(pair[1]); err == nil {
				if opts.DryRun {
					opts.logf("[dry-run] no GPU selected; would remove %s", pair[0])
					continue
				}
				opts.logf("no GPU selected; removing %s", pair[0])
				_ = host.Remove(pair[1])
				removed = true
			}
		}
		if removed && !opts.DryRun {
			_, _ = host.Run(ctx, "systemctl", "daemon-reload")
		}
		return nil
	}

	rendered, err := RenderVGPUDDropIn(opts.BinDir, opts.HookPath, needHook)
	if err != nil {
		return &ExitError{Code: ExitFail, Msg: "failed to render nvidia-vgpud drop-in", Err: err}
	}
	mgrRendered, err := RenderSkipDropIn(vgpuMgrDropInTemplate)
	if err != nil {
		return &ExitError{Code: ExitFail, Msg: "failed to render nvidia-vgpu-mgr drop-in", Err: err}
	}

	syncDropIn := func(absPath, hostPath, content, label string) (bool, error) {
		if existing, err := host.ReadFile(hostPath); err == nil && bytes.Equal(existing, []byte(content)) {
			return false, nil
		}
		if opts.DryRun {
			opts.logf("[dry-run] would install %s", absPath)
			return false, nil
		}
		if err := host.MkdirAll(filepath.Dir(hostPath), 0o755); err != nil {
			return false, exitErr(ExitFail, "failed to create %s: %v", filepath.Dir(hostPath), err)
		}
		if err := host.AtomicWriteFile(hostPath, []byte(content), 0o644); err != nil {
			return false, exitErr(ExitFail, "failed to write %s: %v", hostPath, err)
		}
		opts.logf("installed %s%s", absPath, label)
		return true, nil
	}

	vgpudLabel := " (without LD_PRELOAD)"
	if needIdentity {
		vgpudLabel = " (with identity hook)"
	} else if needHook {
		vgpudLabel = " (with subsystem hook)"
	}
	changed := false
	c1, err := syncDropIn(vgpudDropInPath, dropIn, rendered, vgpudLabel)
	if err != nil {
		return err
	}
	changed = changed || c1

	c2, err := syncDropIn(vgpuMgrDropInPath, mgrDropIn, mgrRendered, "")
	if err != nil {
		return err
	}
	changed = changed || c2

	if systemdUnitExists(host, "nvidia-xid-logd.service") {
		xidRendered, err := RenderSkipDropIn(xidLogdDropInTemplate)
		if err != nil {
			return &ExitError{Code: ExitFail, Msg: "failed to render nvidia-xid-logd drop-in", Err: err}
		}
		c3, err := syncDropIn(xidLogdDropInPath, xidDropIn, xidRendered, "")
		if err != nil {
			return err
		}
		changed = changed || c3
	}

	if changed && !opts.DryRun {
		_, _ = host.Run(ctx, "systemctl", "daemon-reload")
	}
	return nil
}

func installVGPUDLaunchEnv(host sys.Host, hasSelectedCards, needIdentity bool, opts Options) error {
	envPath := rootRel(host, config.VGPUDLaunchEnvPath)
	if !hasSelectedCards {
		if _, err := host.Stat(envPath); err == nil {
			if opts.DryRun {
				opts.logf("[dry-run] no GPU selected; would remove %s", config.VGPUDLaunchEnvPath)
				return nil
			}
			opts.logf("no GPU selected; removing %s", config.VGPUDLaunchEnvPath)
			_ = host.Remove(envPath)
		}
		return nil
	}

	needVal := "0"
	label := " (without LD_PRELOAD)"
	if needIdentity {
		needVal = "1"
		label = " (with identity hook)"
	}
	content := fmt.Sprintf("NEED_IDENTITY=%s\nHOOK_PATH=%s\nBIN_DIR=%s\n", needVal, opts.HookPath, opts.BinDir)
	if existing, err := host.ReadFile(envPath); err == nil && bytes.Equal(existing, []byte(content)) {
		return nil
	}
	if opts.DryRun {
		opts.logf("[dry-run] would install %s", config.VGPUDLaunchEnvPath)
		return nil
	}
	if err := host.MkdirAll(filepath.Dir(envPath), 0o755); err != nil {
		return exitErr(ExitFail, "failed to create %s: %v", filepath.Dir(envPath), err)
	}
	if err := host.AtomicWriteFile(envPath, []byte(content), 0o644); err != nil {
		return exitErr(ExitFail, "failed to write %s: %v", envPath, err)
	}
	opts.logf("installed %s%s", config.VGPUDLaunchEnvPath, label)
	return nil
}

type vgpudConfigSnapshot struct {
	dropInExists bool
	dropInData   []byte
	envExists    bool
	envData      []byte
	xmlExists    bool
	xmlData      []byte
}

func snapshotVGPUDConfigState(host sys.Host) vgpudConfigSnapshot {
	dropPath := config.VGPUDLaunchEnvPath
	if sys.HasSystemd(host) {
		dropPath = vgpudDropInPath
	}
	read := func(p string) (bool, []byte) {
		data, err := host.ReadFile(rootRel(host, p))
		if err != nil {
			return false, nil
		}
		return true, data
	}
	var s vgpudConfigSnapshot
	s.dropInExists, s.dropInData = read(dropPath)
	s.envExists, s.envData = read(config.VGPUDEnvPath)
	s.xmlExists, s.xmlData = read(config.TypeTableXMLPath)
	return s
}

func vgpudConfigStateEqual(a, b vgpudConfigSnapshot) bool {
	return a.dropInExists == b.dropInExists && bytes.Equal(a.dropInData, b.dropInData) &&
		a.envExists == b.envExists && bytes.Equal(a.envData, b.envData) &&
		a.xmlExists == b.xmlExists && bytes.Equal(a.xmlData, b.xmlData)
}

// ensureDaemons starts nvidia-vgpud and nvidia-vgpu-mgr cleanly when not yet active.
// If nvidia-vgpu-mgr was already running without registered vGPU types (e.g. nvidia-vgpud
// ran earlier in boot with 0 VFs or stock vgpuConfig.xml, leaving VFs without
// nvidia/current_vgpu_type), it re-runs nvidia-vgpud and restarts nvidia-vgpu-mgr so
// nvidia-vgpu-vfio creates the VF sysfs nodes.
func ensureDaemons(ctx context.Context, host sys.Host, cards []CardInfo, opts Options) error {
	return ensureDaemonsWithRefresh(ctx, host, cards, false, opts)
}

func ensureDaemonsWithRefresh(ctx context.Context, host sys.Host, cards []CardInfo, refreshVGPUD bool, opts Options) error {
	if !sys.HasSystemd(host) {
		return ensureDaemonsDirectWithRefresh(ctx, host, cards, refreshVGPUD, opts)
	}
	var vgpudActive bool
	if opts.DryRun {
		vgpudActive, _ = host.IsUnitActive(ctx, "nvidia-vgpud.service")
	} else {
		vgpudActive = isSystemdVGPUDHealthy(ctx, host)
	}
	missingSysfs := anyVFMissingTypeSysfs(host, cards)
	if vgpudActive && !missingSysfs && !refreshVGPUD {
		opts.logf("nvidia-vgpud.service already active")
	} else {
		action := "start"
		if vgpudActive {
			action = "restart"
		}
		if opts.DryRun {
			opts.logf("[dry-run] systemctl %s nvidia-vgpud.service", action)
		} else {
			if action == "restart" {
				opts.logf("restarting nvidia-vgpud.service (refreshing registered vGPU types)")
			} else {
				opts.logf("starting nvidia-vgpud.service")
			}
			res, err := host.Run(ctx, "systemctl", action, "nvidia-vgpud.service")
			if err != nil || res.ExitCode != 0 {
				return exitErr(ExitFail, "failed to %s nvidia-vgpud.service (exit %d): %s",
					action, res.ExitCode, strings.TrimSpace(res.Stderr))
			}
		}
	}

	mgrActive, _ := host.IsUnitActive(ctx, "nvidia-vgpu-mgr.service")
	if !mgrActive {
		if opts.DryRun {
			opts.logf("[dry-run] systemctl start nvidia-vgpu-mgr.service")
			return nil
		}
		opts.logf("starting nvidia-vgpu-mgr.service")
		res, err := host.Run(ctx, "systemctl", "start", "nvidia-vgpu-mgr.service")
		if err != nil || res.ExitCode != 0 {
			return exitErr(ExitFail, "failed to start nvidia-vgpu-mgr.service (exit %d): %s",
				res.ExitCode, strings.TrimSpace(res.Stderr))
		}
		return nil
	}

	if anyVFMissingTypeSysfs(host, cards) {
		if opts.DryRun {
			opts.logf("[dry-run] systemctl restart nvidia-vgpu-mgr.service (VF sysfs missing)")
			return nil
		}
		opts.logf("restarting nvidia-vgpu-mgr.service (VF vGPU sysfs missing after nvidia-vgpud)")
		res, err := host.Run(ctx, "systemctl", "restart", "nvidia-vgpu-mgr.service")
		if err != nil || res.ExitCode != 0 {
			return exitErr(ExitFail, "failed to restart nvidia-vgpu-mgr.service (exit %d): %s",
				res.ExitCode, strings.TrimSpace(res.Stderr))
		}
		return nil
	}

	opts.logf("nvidia-vgpu-mgr.service already active")
	return nil
}

// anyVFMissingTypeSysfs reports whether any selected card has enabled VFs that lack
// nvidia/current_vgpu_type (meaning nvidia-vgpu-mgr started before nvidia-vgpud registered types).
func anyVFMissingTypeSysfs(host sys.Host, cards []CardInfo) bool {
	for _, card := range cards {
		for _, vf := range ListVFs(host, card.BDF) {
			curPath := host.SysfsPath("bus", "pci", "devices", vf.String(), "nvidia", "current_vgpu_type")
			if _, err := host.Stat(curPath); err != nil {
				return true
			}
		}
	}
	return false
}

// anyVFMissingMdevTypes reports whether any selected card has enabled VFs whose
// mdev_supported_types directory is absent or empty.
func anyVFMissingMdevTypes(host sys.Host, cards []CardInfo) bool {
	for _, card := range cards {
		for _, vf := range ListVFs(host, card.BDF) {
			mdevDir := host.SysfsPath("bus", "pci", "devices", vf.String(), "mdev_supported_types")
			entries, err := host.ReadDir(mdevDir)
			if err != nil || len(entries) == 0 {
				return true
			}
		}
	}
	return false
}

type vgpudLaunchConfig struct {
	NeedIdentity bool
	HookPath     string
	BinDir       string
}

func readVGPUDLaunchConfig(host sys.Host, opts Options) vgpudLaunchConfig {
	cfg := vgpudLaunchConfig{
		HookPath: opts.HookPath,
		BinDir:   opts.BinDir,
	}
	data, err := host.ReadFile(rootRel(host, config.VGPUDLaunchEnvPath))
	if err != nil {
		return cfg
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
		k = strings.TrimSpace(k)
		v = strings.Trim(strings.TrimSpace(v), `"'`)
		switch k {
		case "NEED_IDENTITY":
			cfg.NeedIdentity = v == "1" || strings.EqualFold(v, "true") || strings.EqualFold(v, "yes")
		case "HOOK_PATH":
			if v != "" {
				cfg.HookPath = v
			}
		case "BIN_DIR":
			if v != "" {
				cfg.BinDir = v
			}
		}
	}
	return cfg
}

func readEnvFileLines(host sys.Host, absPath string) []string {
	data, err := host.ReadFile(rootRel(host, absPath))
	if err != nil {
		return nil
	}
	var out []string
	for _, raw := range strings.Split(string(data), "\n") {
		line := strings.TrimSpace(strings.TrimSuffix(raw, "\r"))
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		if k == "" {
			continue
		}
		v = strings.Trim(strings.TrimSpace(v), `"'`)
		out = append(out, k+"="+v)
	}
	return out
}

func findDaemonBinary(host sys.Host, name string, fallbacks ...string) string {
	if p, err := host.LookPath(name); err == nil && p != "" {
		return p
	}
	for _, fb := range fallbacks {
		if _, err := host.Stat(rootRel(host, fb)); err == nil {
			return fb
		}
	}
	return name
}

func buildDaemonEnv(host sys.Host, extra []string, dropKeys ...string) []string {
	drop := make(map[string]bool, len(dropKeys))
	for _, k := range dropKeys {
		drop[k] = true
	}
	overKeys := make(map[string]bool, len(extra))
	for _, kv := range extra {
		if k, _, ok := strings.Cut(kv, "="); ok && k != "" {
			overKeys[k] = true
		}
	}

	var base []string
	if _, isFake := host.(*sys.FakeHost); !isFake {
		base = os.Environ()
	}

	out := make([]string, 0, len(base)+len(extra))
	for _, kv := range base {
		if k, _, ok := strings.Cut(kv, "="); ok {
			if drop[k] || overKeys[k] {
				continue
			}
		}
		out = append(out, kv)
	}
	for _, kv := range extra {
		if k, _, ok := strings.Cut(kv, "="); ok && drop[k] {
			continue
		}
		out = append(out, kv)
	}
	return out
}

func ensureDaemonsDirect(ctx context.Context, host sys.Host, cards []CardInfo, opts Options) error {
	return ensureDaemonsDirectWithRefresh(ctx, host, cards, false, opts)
}

func ensureDaemonsDirectWithRefresh(ctx context.Context, host sys.Host, cards []CardInfo, refreshVGPUD bool, opts Options) error {
	launchCfg := readVGPUDLaunchConfig(host, opts)
	needHook := launchCfg.NeedIdentity || vgpudTypeTableNeedsHook(host)

	missingDirectVFTypes := anyVFMissingMdevTypes(host, cards) || anyVFMissingTypeSysfs(host, cards)
	if isVGPUDOKForCurrentBoot(host) && !missingDirectVFTypes && !refreshVGPUD {
		opts.logf("nvidia-vgpud already completed on this boot")
	} else if opts.DryRun {
		if needHook && launchCfg.HookPath != "" {
			opts.logf("[dry-run] LD_PRELOAD=%s nvidia-vgpud", launchCfg.HookPath)
		} else {
			opts.logf("[dry-run] nvidia-vgpud")
		}
	} else {
		extra := readEnvFileLines(host, config.VGPUDEnvPath)
		var env []string
		if needHook && launchCfg.HookPath != "" {
			extra = append(extra, "LD_PRELOAD="+launchCfg.HookPath)
			env = buildDaemonEnv(host, extra)
			opts.logf("running nvidia-vgpud (with identity hook %s)", launchCfg.HookPath)
		} else {
			env = buildDaemonEnv(host, extra, "LD_PRELOAD")
			opts.logf("running nvidia-vgpud")
		}
		vgpudBin := findDaemonBinary(host, "nvidia-vgpud", "/usr/bin/nvidia-vgpud", "/usr/sbin/nvidia-vgpud")
		vgpudCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		// Redirect stdio away from inherited Go pipes so a daemonizing nvidia-vgpud
		// cannot hold stdout/stderr open and hang RunWithEnv indefinitely.
		logPath := "/var/log/nvidia-vgpud.log"
		res, err := host.RunWithEnv(vgpudCtx, env, "", "sh", "-c", `exec "$1" </dev/null >"$2" 2>&1`, "_", vgpudBin, logPath)
		if err != nil || res.ExitCode != 0 {
			detail := strings.TrimSpace(res.Stderr)
			if detail == "" {
				if logData, rerr := host.ReadFile(rootRel(host, logPath)); rerr == nil {
					detail = strings.TrimSpace(string(logData))
				}
			}
			return exitErr(ExitFail, "nvidia-vgpud failed (exit %d): %s",
				res.ExitCode, detail)
		}
		bootID, _ := host.BootID()
		if bootID == "" {
			bootID = "ok"
		}
		okPath := rootRel(host, config.VGPUDOKPath)
		if err := host.MkdirAll(filepath.Dir(okPath), 0o755); err == nil {
			_ = host.AtomicWriteFile(okPath, []byte(bootID+"\n"), 0o644)
		}
	}

	mgrActive := IsVGPUMgrActive(ctx, host)
	if !mgrActive {
		if opts.DryRun {
			opts.logf("[dry-run] start nvidia-vgpu-mgr daemon")
			return nil
		}
		return startVGPUMgrDirect(ctx, host, opts)
	}

	if anyVFMissingMdevTypes(host, cards) || anyVFMissingTypeSysfs(host, cards) {
		if opts.DryRun {
			opts.logf("[dry-run] restart nvidia-vgpu-mgr daemon (VF mdev_supported_types missing)")
			return nil
		}
		opts.logf("restarting nvidia-vgpu-mgr (VF vGPU types missing after nvidia-vgpud)")
		if err := StopVGPUMgrDirect(ctx, host, opts); err != nil {
			return err
		}
		return startVGPUMgrDirect(ctx, host, opts)
	}

	opts.logf("nvidia-vgpu-mgr already active")
	return nil
}

func startVGPUMgrDirect(ctx context.Context, host sys.Host, opts Options) error {
	mgrBin := findDaemonBinary(host, "nvidia-vgpu-mgr", "/usr/bin/nvidia-vgpu-mgr", "/usr/sbin/nvidia-vgpu-mgr")
	opts.logf("starting nvidia-vgpu-mgr daemon")
	// Never pass LD_PRELOAD to nvidia-vgpu-mgr.
	env := buildDaemonEnv(host, nil, "LD_PRELOAD")
	logPath := "/var/log/nvidia-vgpu-mgr.log"
	res, err := host.RunWithEnv(ctx, env, "", "sh", "-c", `nohup "$1" >"$2" 2>&1 </dev/null & echo $!`, "_", mgrBin, logPath)
	if err != nil || res.ExitCode != 0 {
		return exitErr(ExitFail, "failed to start nvidia-vgpu-mgr (exit %d): %s",
			res.ExitCode, strings.TrimSpace(res.Stderr))
	}

	pid := 0
	deadline := host.Now().Add(opts.VFActiveWait)
	for {
		if pids := sys.FindPIDsByComm(host, "nvidia-vgpu-mgr"); len(pids) > 0 {
			pid = pids[0]
			break
		}
		if !host.Now().Before(deadline) {
			break
		}
		host.Sleep(opts.PollInterval)
	}
	if pid == 0 {
		detail := strings.TrimSpace(res.Stderr)
		if detail == "" {
			if logData, rerr := host.ReadFile(rootRel(host, logPath)); rerr == nil {
				detail = strings.TrimSpace(string(logData))
			}
		}
		if detail != "" {
			return exitErr(ExitFail, "nvidia-vgpu-mgr exited immediately after launch (see %s): %s", logPath, detail)
		}
		return exitErr(ExitFail, "nvidia-vgpu-mgr did not stay running after launch (check %s)", logPath)
	}

	pidPath := rootRel(host, config.VGPUMgrPIDPath)
	if err := host.MkdirAll(filepath.Dir(pidPath), 0o755); err == nil {
		_ = host.AtomicWriteFile(pidPath, []byte(strconv.Itoa(pid)+"\n"), 0o644)
	}
	return nil
}

// StopVGPUMgrDirect stops any running nvidia-vgpu-mgr process on non-systemd hosts
// (sending SIGTERM, waiting for exit, then re-verifying /proc/<pid>/comm before SIGKILL
// and waiting for exit) and removes its PID file.
func StopVGPUMgrDirect(ctx context.Context, host sys.Host, opts Options) error {
	opts = opts.withDefaults()
	pidSet := make(map[int]bool)
	for _, pid := range sys.FindPIDsByComm(host, "nvidia-vgpu-mgr") {
		if pid > 0 {
			pidSet[pid] = true
		}
	}
	if rawPID, err := sys.ReadTrimmed(host, rootRel(host, config.VGPUMgrPIDPath)); err == nil && rawPID != "" {
		if pid, convErr := strconv.Atoi(rawPID); convErr == nil && pid > 0 {
			if comm, cerr := sys.ReadTrimmed(host, host.ProcPath(strconv.Itoa(pid), "comm")); cerr == nil && comm == "nvidia-vgpu-mgr" {
				pidSet[pid] = true
			}
		}
	}
	if len(pidSet) > 0 {
		pids := make([]int, 0, len(pidSet))
		for pid := range pidSet {
			pids = append(pids, pid)
		}
		sort.Ints(pids)
		args := []string{"-TERM"}
		for _, pid := range pids {
			args = append(args, strconv.Itoa(pid))
		}
		_, _ = host.Run(ctx, "kill", args...)

		deadline := host.Now().Add(opts.VFActiveWait)
		for IsVGPUMgrActive(ctx, host) && host.Now().Before(deadline) {
			host.Sleep(opts.PollInterval)
		}
		// Re-verify /proc/<pid>/comm via FindPIDsByComm right before SIGKILL so a
		// recycled PID is never signalled.
		if remaining := sys.FindPIDsByComm(host, "nvidia-vgpu-mgr"); len(remaining) > 0 {
			killArgs := []string{"-KILL"}
			for _, pid := range remaining {
				if comm, cerr := sys.ReadTrimmed(host, host.ProcPath(strconv.Itoa(pid), "comm")); cerr == nil && comm == "nvidia-vgpu-mgr" {
					killArgs = append(killArgs, strconv.Itoa(pid))
				}
			}
			if len(killArgs) > 1 {
				_, _ = host.Run(ctx, "kill", killArgs...)
				killWait := 2 * time.Second
				if opts.VFActiveWait > 0 && opts.VFActiveWait < killWait {
					killWait = opts.VFActiveWait
				}
				killDeadline := host.Now().Add(killWait)
				for IsVGPUMgrActive(ctx, host) && host.Now().Before(killDeadline) {
					host.Sleep(opts.PollInterval)
				}
			}
		}
	}
	_ = host.Remove(rootRel(host, config.VGPUMgrPIDPath))
	return nil
}

// releaseUnselectedGPUs cleanly releases unselected, unlisted NVIDIA GPUs that NVIDIA's
// vGPU host driver cannot initialize (best-effort; never fails activation).
func releaseUnselectedGPUs(ctx context.Context, host sys.Host, cfg config.Config, opts Options) {
	if moduleLoaded(host, "nvidia_vgpu_vfio") {
		return
	}
	all := ScanNVIDIAGPUs(host)
	for _, c := range all {
		if c.NumVFs > 0 {
			return // never unbind any PF once VFs exist on the host
		}
	}

	for _, c := range all {
		if cfg.HasCard(c.BDF) || c.Driver != "nvidia" {
			continue
		}
		if _, listed := devices.Lookup(c.DeviceID); listed {
			continue
		}
		ovrPath := host.SysfsPath("bus", "pci", "devices", c.BDF.String(), "driver_override")
		if ovr, err := sys.ReadTrimmed(host, ovrPath); err == nil && ovr != "" && ovr != "(null)" {
			continue // respect user driver_override
		}
		if opts.DryRun {
			opts.logf("[dry-run] %s (10de:%04x): would release unselected unsupported NVIDIA GPU", c.BDF, c.DeviceID)
			continue
		}
		// Only release if NVIDIA's unbindLock can be acquired (no active client holds the GPU).
		lockPath := host.ProcPath("driver", "nvidia", "gpus", c.BDF.String(), "unbindLock")
		locked := false
		if _, err := host.Stat(lockPath); err == nil {
			if err := host.WriteFile(lockPath, []byte("1"), 0o644); err != nil {
				continue
			}
			if val, err := sys.ReadTrimmed(host, lockPath); err != nil || val != "1" {
				_ = host.WriteFile(lockPath, []byte("0"), 0o644)
				continue
			}
			locked = true
		}
		if err := host.WriteFile(ovrPath, []byte(unselectedReleaseDriver), 0o644); err != nil {
			if locked {
				_ = host.WriteFile(lockPath, []byte("0"), 0o644)
			}
			continue
		}
		unbindPath := host.SysfsPath("bus", "pci", "drivers", "nvidia", "unbind")
		if err := host.WriteFile(unbindPath, []byte(c.BDF.String()), 0o644); err != nil {
			_ = host.WriteFile(ovrPath, []byte("\n"), 0o644)
			if locked {
				_ = host.WriteFile(lockPath, []byte("0"), 0o644)
			}
			continue
		}
		opts.logf("%s (10de:%04x): released unselected GPU (driver_override=%s)", c.BDF, c.DeviceID, unselectedReleaseDriver)
	}
}
