// SPDX-License-Identifier: MIT

package unraid

import (
	"bytes"
	"compress/gzip"
	"context"
	"debug/elf"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"

	"github.com/noon-at-cgn/geforce-sriov/internal/activate"
	"github.com/noon-at-cgn/geforce-sriov/internal/bundle"
	"github.com/noon-at-cgn/geforce-sriov/internal/config"
	"github.com/noon-at-cgn/geforce-sriov/internal/devices"
	"github.com/noon-at-cgn/geforce-sriov/internal/driver"
	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
	"github.com/noon-at-cgn/geforce-sriov/internal/vm"
)

// InstallOptions configures makeless static binary and asset installation on Unraid.
type InstallOptions struct {
	SrcDir  string // release/checkout directory containing build/geforce-sriov, kernel/, kernel-plm/, include/, guest-tools/
	BinPath string // optional explicit path to static geforce-sriov binary
	BinDir  string // destination binary dir; defaults to /usr/local/bin
	DryRun  bool
	Out     io.Writer
	ErrOut  io.Writer
}

// BuildOptions configures `geforce-sriov unraid build`.
type BuildOptions struct {
	BundlePath    string // required NVIDIA vGPU software bundle .zip
	KDir          string // optional external/mounted kernel headers path (direct build mode when set)
	ConfigPath    string // optional explicit geforce-sriov config path for target feature/GPU selection
	CardsJSONPath string // optional JSON inventory of target host NVIDIA GPUs (used by container build)
	Image         string // Docker image when building in container (default DefaultBuildImage)
	WorkDir       string // output/scratch directory for built bundle (defaults to secure mktemp dir)
	Kernel        string // target kernel release; defaults to h.KernelRelease()
	KernelSHA256  string // optional pinned SHA-256 hex digest for downloaded kernel.org tarball
	SrcDir        string // optional source assets directory (kernel/, kernel-plm/, hook/, include/)
	BinDir        string // binary directory; defaults to /usr/local/bin
	HostCUDA      string // optional explicit override ("on" or "off") for cfg.HostCUDA
	NoSync        bool   // do not sync built bundle to USB flash
	DryRun        bool
	Force         bool
	Out           io.Writer
	ErrOut        io.Writer
}

// BuildResult summarizes a completed Unraid module/bundle build.
type BuildResult struct {
	Kernel       string
	Mode         string // "direct" or "docker"
	BundlePath   string
	BundleSHA256 string
	Synced       bool
}

// ContainerBuildOptions configures the internal `_container-build` entrypoint executed inside Docker.
type ContainerBuildOptions struct {
	Kernel         string
	KernelSHA256   string
	BundlePath     string
	SrcDir         string
	OutDir         string
	ConfigGZ       string
	ConfigFile     string
	SystemMap      string
	ModulesSymbols string
	HostModulesDir string
	CardsJSONPath  string
	KDir           string
	HostCUDA       string
	Force          bool
	Out            io.Writer
	ErrOut         io.Writer
}

type serializedBuildCard struct {
	BDF        string `json:"bdf"`
	DeviceID   uint16 `json:"device_id"`
	IsBootGPU  bool   `json:"is_boot_gpu,omitempty"`
	BAR1Size   uint64 `json:"bar1_size,omitempty"`
	HWTotalVFs int    `json:"hw_total_vfs,omitempty"`
}

func makeBuildTempDir(h sys.Host, prefix string) (string, error) {
	if _, isFake := h.(*sys.FakeHost); !isFake {
		return os.MkdirTemp("", prefix+"-*")
	}
	dir := filepath.Join("/tmp", prefix)
	if err := h.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	return dir, nil
}

// Install performs a makeless install of the static geforce-sriov binary, gsriov/gs symlinks,
// source assets into /usr/local/share/geforce-sriov, optional identity hook, and USB flash binary copy.
func Install(h sys.Host, opts InstallOptions) error {
	if opts.Out == nil {
		opts.Out = io.Discard
	}
	if opts.ErrOut == nil {
		opts.ErrOut = opts.Out
	}
	if strings.TrimSpace(opts.BinDir) == "" {
		opts.BinDir = DefaultBinDir
	}
	if err := validateBinDir(opts.BinDir); err != nil {
		return err
	}

	srcDir := strings.TrimSpace(opts.SrcDir)
	if srcDir == "" {
		srcDir = "."
	}

	binSrc := strings.TrimSpace(opts.BinPath)
	if binSrc == "" {
		for _, cand := range []string{
			filepath.Join(srcDir, "build", "geforce-sriov"),
			filepath.Join(srcDir, "geforce-sriov"),
		} {
			if fi, err := h.Stat(cand); err == nil && fi.Mode().IsRegular() && fi.Size() > 0 {
				binSrc = cand
				break
			}
		}
	}
	if binSrc == "" {
		binSrc = resolveStaticBinarySource(h, "", opts.BinDir)
	}
	if binSrc == "" {
		return fmt.Errorf("static geforce-sriov binary not found (pass --src DIR or --bin PATH)")
	}

	binData, err := h.ReadFile(binSrc)
	if err != nil || len(binData) == 0 {
		return fmt.Errorf("read binary %s: %w", binSrc, err)
	}

	prebuiltISO := findPrebuiltGuestISOInDir(h, srcDir)

	dstBin := rootRel(h, filepath.Join(opts.BinDir, "geforce-sriov"))
	if opts.DryRun {
		aliasPlan := planCLISymlinks(h, opts.BinDir)
		aliasNote := "no aliases"
		if len(aliasPlan.Installed) > 0 {
			aliasNote = "+ " + strings.Join(aliasPlan.Installed, ", ") + " symlinks"
		}
		fmt.Fprintf(opts.Out, "[dry-run] would install %s -> %s (%s)\n", binSrc, dstBin, aliasNote)
		for _, sk := range aliasPlan.Skipped {
			fmt.Fprintf(opts.Out, "[dry-run] would skip CLI alias %s\n", sk)
		}
		fmt.Fprintf(opts.Out, "[dry-run] would copy source assets from %s to %s\n", srcDir, DefaultShareDir)
		if prebuiltISO != "" {
			isoName := filepath.Base(prebuiltISO)
			fmt.Fprintf(opts.Out, "[dry-run] would install prebuilt guest-tools ISO %s -> %s\n", prebuiltISO, filepath.Join(DefaultShareDir, isoName))
		}
		if fi, serr := h.Stat(rootRel(h, "/boot/config")); serr == nil && fi.IsDir() {
			fmt.Fprintf(opts.Out, "[dry-run] would copy static binary to %s\n", FlashBinaryPath)
			fmt.Fprintf(opts.Out, "[dry-run] would persist source assets to %s\n", FlashShareArchivePath)
			if prebuiltISO != "" {
				isoName := filepath.Base(prebuiltISO)
				fmt.Fprintf(opts.Out, "[dry-run] would persist prebuilt guest-tools ISO to %s\n", filepath.Join(FlashPluginDir, isoName))
			}
		}
		return nil
	}

	if err := h.MkdirAll(filepath.Dir(dstBin), 0o755); err != nil {
		return fmt.Errorf("create %s: %w", filepath.Dir(dstBin), err)
	}
	if err := h.AtomicWriteFile(dstBin, binData, 0o755); err != nil {
		return fmt.Errorf("install %s: %w", dstBin, err)
	}
	_ = h.Chmod(dstBin, 0o755)
	aliasRes := installCLISymlinks(h, opts.BinDir)
	if len(aliasRes.Installed) > 0 {
		fmt.Fprintf(opts.Out, "Installed %s (with %s symlinks).\n", filepath.Join(opts.BinDir, "geforce-sriov"), strings.Join(aliasRes.Installed, " and "))
	} else {
		fmt.Fprintf(opts.Out, "Installed %s.\n", filepath.Join(opts.BinDir, "geforce-sriov"))
	}
	for _, sk := range aliasRes.Skipped {
		fmt.Fprintf(opts.Out, "Skipped CLI alias %s.\n", sk)
	}

	// Copy optional prebuilt hook library if present.
	hookSrc := filepath.Join(srcDir, "hook", "libgeforce_sriov.so")
	if hData, err := h.ReadFile(hookSrc); err == nil && len(hData) > 0 {
		dstHook := rootRel(h, DefaultHookPath)
		if err := h.MkdirAll(filepath.Dir(dstHook), 0o755); err != nil {
			return fmt.Errorf("create %s: %w", filepath.Dir(dstHook), err)
		}
		if err := h.AtomicWriteFile(dstHook, hData, 0o755); err != nil {
			return fmt.Errorf("install %s: %w", DefaultHookPath, err)
		}
		_ = h.Chmod(dstHook, 0o755)
		fmt.Fprintf(opts.Out, "Installed %s.\n", DefaultHookPath)
	}

	// Copy source assets needed for module builds and guest-tools ISO generation.
	shareRoot := rootRel(h, DefaultShareDir)
	assetDirs := []string{"kernel", "kernel-plm", "hook", "include", "guest-tools"}
	copiedAssets := 0
	for _, sub := range assetDirs {
		srcSub := filepath.Join(srcDir, sub)
		if fi, err := h.Stat(srcSub); err == nil && fi.IsDir() {
			var skip func(string, bool) bool
			if sub == "kernel" || sub == "kernel-plm" || sub == "hook" {
				skip = isSourceBuildArtifact
			}
			if err := copyHostTreeFiltered(h, srcSub, filepath.Join(shareRoot, sub), skip); err != nil {
				return fmt.Errorf("copy %s assets: %w", sub, err)
			}
			copiedAssets++
		}
	}
	cfgExampleSrc := filepath.Join(srcDir, "config", "config.example")
	if data, err := h.ReadFile(cfgExampleSrc); err == nil {
		_ = h.MkdirAll(shareRoot, 0o755)
		_ = h.AtomicWriteFile(filepath.Join(shareRoot, "config.example"), data, 0o644)
	}
	if copiedAssets > 0 {
		fmt.Fprintf(opts.Out, "Installed source assets to %s.\n", DefaultShareDir)
	}

	var prebuiltISOName string
	var prebuiltISOData []byte
	if prebuiltISO != "" {
		if data, rerr := h.ReadFile(prebuiltISO); rerr == nil && len(data) > 0 {
			prebuiltISOName = filepath.Base(prebuiltISO)
			prebuiltISOData = data
			dstShareISO := filepath.Join(shareRoot, prebuiltISOName)
			if err := h.MkdirAll(shareRoot, 0o755); err != nil {
				return fmt.Errorf("create %s: %w", DefaultShareDir, err)
			}
			if err := h.AtomicWriteFile(dstShareISO, data, 0o644); err != nil {
				return fmt.Errorf("install prebuilt guest-tools ISO %s: %w", filepath.Join(DefaultShareDir, prebuiltISOName), err)
			}
			pruneOtherPrebuiltISOs(h, shareRoot, prebuiltISOName)
			fmt.Fprintf(opts.Out, "Installed prebuilt guest-tools ISO to %s.\n", filepath.Join(DefaultShareDir, prebuiltISOName))
		}
	}

	// Copy static binary, share assets, and optional prebuilt guest-tools ISO to Unraid USB flash if mounted.
	if fi, err := h.Stat(rootRel(h, "/boot/config")); err == nil && fi.IsDir() {
		if _, err := writeFileIfDifferent(h, rootRel(h, FlashBinaryPath), binData, 0o755); err != nil {
			return fmt.Errorf("copy binary to flash %s: %w", FlashBinaryPath, err)
		}
		fmt.Fprintf(opts.Out, "Copied static binary to %s.\n", FlashBinaryPath)
		if copiedAssets > 0 {
			if err := syncShareToFlash(h, nil); err != nil {
				return fmt.Errorf("persist source assets to flash %s: %w", FlashShareArchivePath, err)
			}
			fmt.Fprintf(opts.Out, "Persisted source assets to %s.\n", FlashShareArchivePath)
		}
		if prebuiltISOName != "" && len(prebuiltISOData) > 0 {
			flashISO := filepath.Join(FlashPluginDir, prebuiltISOName)
			if _, err := writeFileIfDifferent(h, rootRel(h, flashISO), prebuiltISOData, 0o644); err != nil {
				return fmt.Errorf("persist prebuilt guest-tools ISO to flash %s: %w", flashISO, err)
			}
			pruneOtherPrebuiltISOs(h, rootRel(h, FlashPluginDir), prebuiltISOName)
			fmt.Fprintf(opts.Out, "Persisted prebuilt guest-tools ISO to %s.\n", flashISO)
		}
	}
	return nil
}

// Build builds patched NVIDIA modules, geforce_sriov.ko (+ geforce_sriov_plm.ko),
// and libgeforce_sriov.so either directly against --kdir or inside a Docker build container,
// packs a verified bundle-<kver>.tar.gz, imports it into RAM, and syncs to flash.
func Build(ctx context.Context, h sys.Host, patcher driver.Patcher, opts BuildOptions) (*BuildResult, error) {
	if opts.Out == nil {
		opts.Out = io.Discard
	}
	if opts.ErrOut == nil {
		opts.ErrOut = opts.Out
	}
	if strings.TrimSpace(opts.BinDir) == "" {
		opts.BinDir = DefaultBinDir
	}
	if err := validateBinDir(opts.BinDir); err != nil {
		return nil, err
	}
	if _, err := validateKernelSHA256(opts.KernelSHA256); err != nil {
		return nil, err
	}
	if _, _, err := parseHostCUDAOverride(opts.HostCUDA); err != nil {
		return nil, err
	}
	if strings.TrimSpace(opts.BundlePath) == "" {
		return nil, fmt.Errorf("--bundle PATH is required")
	}
	if _, err := h.Stat(opts.BundlePath); err != nil {
		return nil, fmt.Errorf("bundle %s cannot be read: %w", opts.BundlePath, err)
	}

	kver := strings.TrimSpace(opts.Kernel)
	if kver == "" {
		kver, _ = h.KernelRelease()
	}
	if kver == "" {
		return nil, fmt.Errorf("cannot determine target kernel release (pass --kernel REL)")
	}
	if err := validateKernelRelease(kver); err != nil {
		return nil, err
	}

	srcDir := strings.TrimSpace(opts.SrcDir)
	if srcDir == "" {
		srcDir = vm.FindShareDir(h)
	}
	if srcDir == "" {
		return nil, fmt.Errorf("geforce-sriov helper sources not found under %s; run 'geforce-sriov unraid install --src <DIR>' or pass --src <DIR>", DefaultShareDir)
	}
	if _, err := h.Stat(filepath.Join(srcDir, "kernel", "geforce_sriov.c")); err != nil {
		return nil, fmt.Errorf("geforce-sriov helper source %s not found; run 'geforce-sriov unraid install --src <DIR>' or pass --src <DIR>", filepath.Join(srcDir, "kernel", "geforce_sriov.c"))
	}
	workDir := strings.TrimSpace(opts.WorkDir)
	autoWorkDir := false
	if workDir == "" {
		if opts.DryRun {
			workDir = filepath.Join("/tmp", "geforce-sriov-build-"+kver)
		} else {
			td, err := makeBuildTempDir(h, "geforce-sriov-build-"+kver)
			if err != nil {
				return nil, fmt.Errorf("create build work dir: %w", err)
			}
			workDir = td
			autoWorkDir = true
		}
	}
	if autoWorkDir {
		defer func() {
			_ = h.RemoveAll(workDir)
		}()
	}

	var (
		res *BuildResult
		err error
	)
	if strings.TrimSpace(opts.KDir) != "" {
		res, err = buildDirect(ctx, h, patcher, kver, srcDir, workDir, opts)
	} else {
		res, err = buildInDocker(ctx, h, kver, srcDir, workDir, opts)
	}
	if err != nil {
		return nil, err
	}
	if autoWorkDir && res != nil && res.Synced {
		res.BundlePath = BundlePath(kver)
	}
	return res, nil
}

func buildDirect(ctx context.Context, h sys.Host, patcher driver.Patcher, kver, srcDir, workDir string, opts BuildOptions) (*BuildResult, error) {
	res := &BuildResult{
		Kernel:     kver,
		Mode:       "direct",
		BundlePath: filepath.Join(workDir, fmt.Sprintf("bundle-%s.tar.gz", kver)),
	}

	if err := driver.CheckKernelHeaders(h, kver, opts.KDir); err != nil {
		return nil, err
	}

	b, err := bundle.InspectWithHost(h, opts.BundlePath, bundle.OpenOptions{Force: opts.Force})
	if err != nil {
		return nil, fmt.Errorf("inspect bundle %s: %w", opts.BundlePath, err)
	}

	hostCUDAVal, hostCUDASet, err := parseHostCUDAOverride(opts.HostCUDA)
	if err != nil {
		return nil, err
	}
	if hostCUDASet && hostCUDAVal && b.LinuxGuest.Name == "" {
		return nil, fmt.Errorf("--host-cuda on requested, but bundle %s does not contain a Linux guest driver package for nvidia-uvm.ko and host CUDA libraries", opts.BundlePath)
	}

	if opts.DryRun {
		fmt.Fprintf(opts.Out, "[dry-run] direct build for kernel %s using KDIR=%s and bundle %s (host driver %s)\n",
			kver, opts.KDir, opts.BundlePath, b.Host.Version)
		if hostCUDASet {
			fmt.Fprintf(opts.Out, "[dry-run] host_cuda override: %s\n", strings.ToLower(strings.TrimSpace(opts.HostCUDA)))
		}
		fmt.Fprintf(opts.Out, "[dry-run] would build patched nvidia.ko, nvidia-vgpu-vfio.ko, geforce_sriov.ko, libgeforce_sriov.so, and pack %s\n", res.BundlePath)
		return res, nil
	}

	cfg := config.Default()
	hasConfigFile := false
	cfgFilePath := strings.TrimSpace(opts.ConfigPath)
	if cfgFilePath == "" {
		cfgFilePath = rootRel(h, config.DefaultConfigPath)
	}
	if data, err := h.ReadFile(cfgFilePath); err == nil {
		parsed, perr := config.Parse(data)
		if perr != nil {
			if strings.TrimSpace(opts.ConfigPath) != "" {
				return nil, fmt.Errorf("parse config %s: %w", cfgFilePath, perr)
			}
		} else {
			cfg = parsed.Config
			hasConfigFile = true
		}
	} else if strings.TrimSpace(opts.ConfigPath) != "" {
		return nil, fmt.Errorf("read config %s: %w", cfgFilePath, err)
	}

	extractDir := rootRel(h, filepath.Join(config.StateDir, "nvidia"))
	hostRunPath := filepath.Join(extractDir, b.Host.BaseName())
	if err := bundle.ExtractMember(h, b, bundle.PartHost, hostRunPath); err != nil {
		return nil, fmt.Errorf("extract host driver from bundle: %w", err)
	}
	_ = h.Chmod(hostRunPath, 0o755)

	var linuxGuestRunPath, linuxGuestVer string
	if b.LinuxGuest.Name != "" {
		linuxGuestRunPath = filepath.Join(extractDir, b.LinuxGuest.BaseName())
		if err := bundle.ExtractMember(h, b, bundle.PartLinuxGuest, linuxGuestRunPath); err != nil {
			return nil, fmt.Errorf("extract Linux guest driver from bundle: %w", err)
		}
		_ = h.Chmod(linuxGuestRunPath, 0o755)
		linuxGuestVer = b.LinuxGuest.Version
		// On a fresh unconfigured Unraid host (before `geforce-sriov setup`),
		// also build companion nvidia-uvm.ko from the bundle's Linux guest .run
		// so enabling host_cuda later requires no full Docker rebuild.
		if !hasConfigFile {
			cfg.HostCUDA = true
		}
	}
	if hostCUDASet {
		cfg.HostCUDA = hostCUDAVal
	}

	drvCards := loadBuildCards(h, opts.CardsJSONPath)
	cfg, drvCards = synthesizeBuildTargetsIfUnconfigured(cfg, drvCards)

	prepRes, err := driver.Prepare(ctx, h, driver.PrepareOptions{
		Config:               cfg,
		Cards:                drvCards,
		Kernel:               kver,
		KDir:                 opts.KDir,
		DriverVersion:        b.Host.Version,
		HostRunPath:          hostRunPath,
		LinuxGuestRunPath:    linuxGuestRunPath,
		LinuxGuestVersion:    linuxGuestVer,
		Patcher:              patcher,
		Force:                opts.Force,
		Rebuild:              true,
		SkipActiveVFCheck:    true,
		LibDir64:             true,
		SkipStockModuleBuild: true,
	})
	if err != nil {
		return nil, fmt.Errorf("driver prepare failed: %w", err)
	}
	fmt.Fprintf(opts.Out, "Prepared patched NVIDIA host driver %s for kernel %s.\n", prepRes.DriverVersion, kver)

	// Stage host CUDA/desktop userspace libraries into /usr/lib64 when enabled
	// (including fresh unconfigured builds with a Linux guest package) so the
	// Unraid bundle is self-contained without shipping the giant .run installer.
	if err := stageUnraidHostLibs(ctx, h, cfg, linuxGuestRunPath, linuxGuestVer, opts.Out); err != nil {
		return nil, err
	}

	// Clear container-only / bundle-excluded installer paths from driver-build
	// records so `setup --host-cuda on` on the Unraid host never attempts to
	// execute an unreachable container path.
	if err := sanitizeUnraidBuildRecords(h, kver); err != nil {
		return nil, err
	}

	// Build geforce_sriov.ko, optional geforce_sriov_plm.ko, and libgeforce_sriov.so against opts.KDir.
	if err := buildHelperModulesAndHook(ctx, h, srcDir, kver, opts.KDir, opts.Out); err != nil {
		return nil, err
	}

	if depRes, derr := h.Run(ctx, "depmod", "-a", kver); derr != nil || depRes.ExitCode != 0 {
		return nil, fmt.Errorf("depmod -a %s failed: %v (%s)", kver, derr, strings.TrimSpace(depRes.Stderr))
	}

	bundleBytes, sum, count, err := PackBundle(h, kver)
	if err != nil {
		return nil, fmt.Errorf("pack bundle: %w", err)
	}
	res.BundleSHA256 = sum

	if err := h.MkdirAll(workDir, 0o755); err != nil {
		return nil, fmt.Errorf("create work dir %s: %w", workDir, err)
	}
	shaPath := filepath.Join(workDir, fmt.Sprintf("bundle-%s.sha256", kver))
	if err := h.AtomicWriteFile(res.BundlePath, bundleBytes, 0o644); err != nil {
		return nil, fmt.Errorf("write %s: %w", res.BundlePath, err)
	}
	shaLine := fmt.Sprintf("%s  %s\n", sum, filepath.Base(res.BundlePath))
	if err := h.AtomicWriteFile(shaPath, []byte(shaLine), 0o644); err != nil {
		return nil, fmt.Errorf("write %s: %w", shaPath, err)
	}
	fmt.Fprintf(opts.Out, "Packed %s (%d files, sha256=%s).\n", res.BundlePath, count, sum)

	if !opts.NoSync {
		if fi, serr := h.Stat(rootRel(h, "/boot/config")); serr == nil && fi.IsDir() {
			if _, serr := Sync(ctx, h, SyncOptions{
				Kernel: kver,
				BinDir: opts.BinDir,
				Out:    opts.Out,
				ErrOut: opts.ErrOut,
			}); serr != nil {
				return nil, fmt.Errorf("sync to flash: %w", serr)
			}
			res.Synced = true
		}
	}
	return res, nil
}

// detectHostKernelConfig locates the host kernel config in priority order:
//  1. /proc/config.gz (gzip-compressed, when CONFIG_IKCONFIG=y)
//  2. /usr/src/linux-<kver>/.config (plain text, standard on Unraid 7.x)
//  3. /lib/modules/<kver>/build/.config (plain text symlink/fallback)
func detectHostKernelConfig(h sys.Host, kver string) (path string, isGzip bool, ok bool) {
	procCfg := h.ProcPath("config.gz")
	if fi, err := h.Stat(procCfg); err == nil && !fi.IsDir() {
		return procCfg, true, true
	}
	if kver != "" {
		for _, cand := range []string{
			rootRel(h, filepath.Join("/usr/src", "linux-"+kver, ".config")),
			rootRel(h, filepath.Join("/lib/modules", kver, "build", ".config")),
		} {
			if fi, err := h.Stat(cand); err == nil && !fi.IsDir() {
				return cand, false, true
			}
		}
	}
	return "", false, false
}

// detectHostSystemMap locates the host kernel System.map for Module.symvers synthesis.
func detectHostSystemMap(h sys.Host, kver string) (string, bool) {
	if kver == "" {
		return "", false
	}
	for _, cand := range []string{
		rootRel(h, filepath.Join("/usr/src", "linux-"+kver, "System.map")),
		rootRel(h, filepath.Join("/lib/modules", kver, "build", "System.map")),
		rootRel(h, filepath.Join("/boot", "System.map-"+kver)),
	} {
		if fi, err := h.Stat(cand); err == nil && !fi.IsDir() {
			return cand, true
		}
	}
	return "", false
}

// detectHostModulesSymbols locates /lib/modules/<kver>/modules.symbols for Module.symvers synthesis.
func detectHostModulesSymbols(h sys.Host, kver string) (string, bool) {
	if kver == "" {
		return "", false
	}
	cand := rootRel(h, filepath.Join("/lib/modules", kver, "modules.symbols"))
	if fi, err := h.Stat(cand); err == nil && !fi.IsDir() {
		return cand, true
	}
	return "", false
}

func buildInDocker(ctx context.Context, h sys.Host, kver, srcDir, workDir string, opts BuildOptions) (*BuildResult, error) {
	if _, err := h.LookPath("docker"); err != nil {
		return nil, fmt.Errorf("docker not found in PATH; install/enable Docker on Unraid or pass --kdir PATH to build directly")
	}

	image := strings.TrimSpace(opts.Image)
	if image == "" {
		image = DefaultBuildImage
	}

	binPath := resolveStaticBinarySource(h, "", opts.BinDir)
	if binPath == "" {
		return nil, fmt.Errorf("static geforce-sriov binary not found; run 'geforce-sriov unraid install' first")
	}

	cfgHostPath, cfgIsGZ, cfgOK := detectHostKernelConfig(h, kver)
	if !cfgOK {
		return nil, fmt.Errorf("kernel config not found for %s (checked /proc/config.gz, /usr/src/linux-%s/.config, and /lib/modules/%s/build/.config); cannot build matching kernel modules without the host kernel .config (pass --kdir PATH to use external headers)", kver, kver, kver)
	}

	absHostPath := func(label, p string, resolveSymlink bool) (string, error) {
		if p == "" {
			return "", nil
		}
		if filepath.IsAbs(p) {
			clean := filepath.Clean(p)
			if resolveSymlink {
				if rp, err := h.Realpath(clean); err == nil && filepath.IsAbs(rp) {
					return filepath.Clean(rp), nil
				}
			}
			return clean, nil
		}
		abs, err := filepath.Abs(p)
		if err != nil {
			return "", fmt.Errorf("resolve absolute path for %s %q: %w", label, p, err)
		}
		return abs, nil
	}

	absBundle, err := absHostPath("--bundle", opts.BundlePath, false)
	if err != nil {
		return nil, err
	}
	absBin, err := absHostPath("binary", binPath, false)
	if err != nil {
		return nil, err
	}
	absWork, err := absHostPath("--work-dir", workDir, false)
	if err != nil {
		return nil, err
	}
	absSrc, err := absHostPath("--src", srcDir, false)
	if err != nil {
		return nil, err
	}
	absKernelCfg, err := absHostPath("kernel config", cfgHostPath, true)
	if err != nil {
		return nil, err
	}

	bundleOut := filepath.Join(absWork, fmt.Sprintf("bundle-%s.tar.gz", kver))
	res := &BuildResult{
		Kernel:     kver,
		Mode:       "docker",
		BundlePath: bundleOut,
	}

	dockerArgs := []string{
		"run", "--rm",
		"-v", absBundle + ":/in/bundle.zip:ro",
		"-v", absBin + ":/in/geforce-sriov:ro",
		"-v", absWork + ":/out:rw",
	}
	if absSrc != "" {
		dockerArgs = append(dockerArgs, "-v", absSrc+":/in/src:ro")
	}
	if cfgIsGZ {
		dockerArgs = append(dockerArgs, "-v", absKernelCfg+":/in/config.gz:ro")
	} else {
		dockerArgs = append(dockerArgs, "-v", absKernelCfg+":/in/kernel.config:ro")
	}

	hasSystemMap := false
	if sysMapPath, ok := detectHostSystemMap(h, kver); ok {
		absSysMap, err := absHostPath("System.map", sysMapPath, true)
		if err != nil {
			return nil, err
		}
		hasSystemMap = true
		dockerArgs = append(dockerArgs, "-v", absSysMap+":/in/System.map:ro")
	}
	hasModulesSymbols := false
	if modSymsPath, ok := detectHostModulesSymbols(h, kver); ok {
		absModSyms, err := absHostPath("modules.symbols", modSymsPath, true)
		if err != nil {
			return nil, err
		}
		hasModulesSymbols = true
		dockerArgs = append(dockerArgs, "-v", absModSyms+":/in/modules.symbols:ro")
	}

	cfgPath := strings.TrimSpace(opts.ConfigPath)
	if cfgPath == "" {
		cfgPath = rootRel(h, config.DefaultConfigPath)
	}
	if _, err := h.Stat(cfgPath); err == nil {
		absCfg, err := absHostPath("config", cfgPath, false)
		if err != nil {
			return nil, err
		}
		dockerArgs = append(dockerArgs, "-v", absCfg+":/etc/geforce-sriov/config:ro")
	} else if strings.TrimSpace(opts.ConfigPath) != "" {
		return nil, fmt.Errorf("config file %s not found: %w", cfgPath, err)
	}

	// Mount host /lib/modules/<kver> read-only when present so CONFIG_MODVERSIONS=y
	// kernels can extract real module symbol CRCs during Module.symvers synthesis.
	hasHostMods := false
	hostModsPath := rootRel(h, filepath.Join("/lib/modules", kver))
	if fi, err := h.Stat(hostModsPath); err == nil && fi.IsDir() {
		absHostMods, err := absHostPath("host modules", hostModsPath, true)
		if err == nil && absHostMods != "" {
			hasHostMods = true
			dockerArgs = append(dockerArgs, "-v", absHostMods+":/in/host-modules:ro")
		}
	}

	// Pass host GPU PCI inventory into the container so fresh-host builds (before
	// /etc/geforce-sriov/config lists bdfs=) accurately enable vf-count-cfg,
	// BlackwellMIG, and multi-GPU P2P.
	scannedHostCards := scanSerializedBuildCards(h)
	cardsJSONHostPath := filepath.Join(absWork, "cards.json")
	hasCardsJSON := len(scannedHostCards) > 0
	if hasCardsJSON {
		dockerArgs = append(dockerArgs, "-v", cardsJSONHostPath+":/in/cards.json:ro")
	}

	dockerArgs = append(dockerArgs, image,
		"/in/geforce-sriov", "unraid", "_container-build",
		"--kernel", kver,
		"--bundle", "/in/bundle.zip",
		"--out", "/out",
	)
	if absSrc != "" {
		dockerArgs = append(dockerArgs, "--src", "/in/src")
	}
	if cfgIsGZ {
		dockerArgs = append(dockerArgs, "--config-gz", "/in/config.gz")
	} else {
		dockerArgs = append(dockerArgs, "--config-file", "/in/kernel.config")
	}
	if hasSystemMap {
		dockerArgs = append(dockerArgs, "--system-map", "/in/System.map")
	}
	if hasModulesSymbols {
		dockerArgs = append(dockerArgs, "--modules-symbols", "/in/modules.symbols")
	}
	if hasHostMods {
		dockerArgs = append(dockerArgs, "--host-modules", "/in/host-modules")
	}
	if hasCardsJSON {
		dockerArgs = append(dockerArgs, "--cards-json", "/in/cards.json")
	}
	if ksha, err := validateKernelSHA256(opts.KernelSHA256); err == nil && ksha != "" {
		dockerArgs = append(dockerArgs, "--kernel-sha256", ksha)
	}
	if hostCUDAVal, hostCUDASet, err := parseHostCUDAOverride(opts.HostCUDA); err == nil && hostCUDASet {
		if hostCUDAVal {
			dockerArgs = append(dockerArgs, "--host-cuda", "on")
		} else {
			dockerArgs = append(dockerArgs, "--host-cuda", "off")
		}
	}
	if opts.Force {
		dockerArgs = append(dockerArgs, "--force")
	}

	if opts.DryRun {
		fmt.Fprintf(opts.Out, "[dry-run] docker %s\n", strings.Join(dockerArgs, " "))
		fmt.Fprintf(opts.Out, "[dry-run] would verify and import %s into RAM (sync=%t)\n", bundleOut, !opts.NoSync)
		return res, nil
	}

	if infoRes, infoErr := h.Run(ctx, "docker", "info"); infoErr != nil || infoRes.ExitCode != 0 {
		return nil, fmt.Errorf("docker daemon is not running or unreachable; start the Unraid array / Docker service, or pass --kdir PATH to build directly (%v)", infoErr)
	}

	if err := h.MkdirAll(absWork, 0o755); err != nil {
		return nil, fmt.Errorf("create work dir %s: %w", absWork, err)
	}
	if hasCardsJSON {
		rawCards, jerr := json.Marshal(scannedHostCards)
		if jerr != nil {
			return nil, fmt.Errorf("marshal host GPU inventory for container build: %w", jerr)
		}
		if werr := h.AtomicWriteFile(cardsJSONHostPath, rawCards, 0o644); werr != nil {
			return nil, fmt.Errorf("write %s before docker build: %w", cardsJSONHostPath, werr)
		}
	}

	fmt.Fprintf(opts.Out, "Building modules for kernel %s inside Docker image %s...\n", kver, image)
	code, err := h.RunStreaming(ctx, "docker", dockerArgs...)
	if err != nil || code != 0 {
		return nil, fmt.Errorf("docker build container failed (exit %d): %v", code, err)
	}

	impRes, err := Import(ctx, h, bundleOut, ImportOptions{
		Kernel: kver,
		BinDir: opts.BinDir,
		NoSync: opts.NoSync,
		Out:    opts.Out,
		ErrOut: opts.ErrOut,
	})
	if err != nil {
		return nil, fmt.Errorf("import built bundle: %w", err)
	}
	res.BundleSHA256 = impRes.SHA256
	res.Synced = impRes.Synced
	return res, nil
}

// ContainerBuild runs inside the ephemeral Docker build container invoked by `unraid build`:
// ensures build tools, prepares kernel headers from /in/kernel.config or /in/config.gz,
// synthesizes Module.symvers from System.map + modules.symbols when needed, builds patched
// NVIDIA + helper kernel modules + libgeforce_sriov.so, validates via ABICheck, and writes
// bundle-<kver>.tar.gz + bundle-<kver>.sha256 into opts.OutDir.
func ContainerBuild(ctx context.Context, h sys.Host, patcher driver.Patcher, opts ContainerBuildOptions) error {
	if opts.Out == nil {
		opts.Out = io.Discard
	}
	if opts.ErrOut == nil {
		opts.ErrOut = opts.Out
	}
	if opts.Kernel == "" {
		return fmt.Errorf("--kernel is required")
	}
	if err := validateKernelRelease(opts.Kernel); err != nil {
		return err
	}
	if _, err := validateKernelSHA256(opts.KernelSHA256); err != nil {
		return err
	}
	if _, _, err := parseHostCUDAOverride(opts.HostCUDA); err != nil {
		return err
	}
	if opts.BundlePath == "" {
		return fmt.Errorf("--bundle is required")
	}
	if opts.OutDir == "" {
		opts.OutDir = "/out"
	}

	// Ensure minimal kbuild toolchain is installed inside container.
	if err := ensureContainerToolchain(ctx, h, opts.Out); err != nil {
		return err
	}

	kdir := strings.TrimSpace(opts.KDir)
	if kdir == "" {
		var err error
		kdir, err = prepareContainerKernelHeaders(ctx, h, opts)
		if err != nil {
			return err
		}
	}

	_, err := Build(ctx, h, patcher, BuildOptions{
		BundlePath:    opts.BundlePath,
		KDir:          kdir,
		CardsJSONPath: opts.CardsJSONPath,
		WorkDir:       opts.OutDir,
		Kernel:        opts.Kernel,
		SrcDir:        opts.SrcDir,
		HostCUDA:      opts.HostCUDA,
		NoSync:        true,
		Force:         opts.Force,
		Out:           opts.Out,
		ErrOut:        opts.ErrOut,
	})
	return err
}

func hasLibDW(h sys.Host) bool {
	for _, p := range []string{
		"/usr/lib/x86_64-linux-gnu/libdw.so.1",
		"/usr/lib64/libdw.so.1",
		"/lib/x86_64-linux-gnu/libdw.so.1",
		"/usr/lib/libdw.so.1",
		"/usr/include/elfutils/libdw.h",
	} {
		if _, err := h.Stat(p); err == nil {
			return true
		}
	}
	return false
}

func ensureContainerToolchain(ctx context.Context, h sys.Host, out io.Writer) error {
	needInstall := false
	for _, tool := range []string{"gcc", "make", "bc", "flex", "bison", "curl", "xz", "depmod", "patch", "readelf"} {
		if _, err := h.LookPath(tool); err != nil {
			needInstall = true
			break
		}
	}
	if !needInstall && !hasLibDW(h) {
		if _, err := h.LookPath("apt-get"); err == nil {
			needInstall = true
		}
	}
	if !needInstall {
		return nil
	}
	if _, err := h.LookPath("apt-get"); err != nil {
		return fmt.Errorf("required build tools missing and apt-get not available in build image")
	}
	fmt.Fprintln(out, "Installing build toolchain inside container...")
	env := []string{"DEBIAN_FRONTEND=noninteractive", "PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"}
	if res, err := h.RunWithEnv(ctx, env, "", "apt-get", "update"); err != nil || res.ExitCode != 0 {
		return fmt.Errorf("apt-get update failed: %v (%s)", err, strings.TrimSpace(res.Stderr))
	}
	pkgs := []string{
		"install", "-y", "--no-install-recommends",
		"build-essential", "bc", "flex", "bison", "libelf-dev", "libdw-dev", "libssl-dev",
		"curl", "ca-certificates", "xz-utils", "kmod", "perl", "patch", "cpio", "zstd", "gzip",
	}
	if res, err := h.RunWithEnv(ctx, env, "", "apt-get", pkgs...); err != nil || res.ExitCode != 0 {
		return fmt.Errorf("apt-get install toolchain failed: %v (%s)", err, strings.TrimSpace(res.Stderr))
	}
	return nil
}

var (
	validKernelReleaseRe = regexp.MustCompile(`^[0-9]+\.[0-9]+(\.[0-9]+)?(-[A-Za-z0-9._+-]+)?$`)
	validSHA256HexRe     = regexp.MustCompile(`^[0-9a-fA-F]{64}$`)
)

func validateKernelRelease(kver string) error {
	if kver == "" {
		return fmt.Errorf("kernel release is empty")
	}
	if strings.Contains(kver, "..") || !validKernelReleaseRe.MatchString(kver) {
		return fmt.Errorf("invalid kernel release %q", kver)
	}
	return nil
}

func parseHostCUDAOverride(raw string) (val bool, set bool, err error) {
	s := strings.ToLower(strings.TrimSpace(raw))
	switch s {
	case "":
		return false, false, nil
	case "on":
		return true, true, nil
	case "off":
		return false, true, nil
	default:
		return false, false, fmt.Errorf("--host-cuda must be on or off (got %q)", raw)
	}
}

func validateKernelSHA256(sum string) (string, error) {
	s := strings.TrimSpace(sum)
	if s == "" {
		return "", nil
	}
	if !validSHA256HexRe.MatchString(s) {
		return "", fmt.Errorf("invalid --kernel-sha256 %q: expected 64 hex characters", sum)
	}
	return strings.ToLower(s), nil
}

// parseKernelOrgSHA256Sums extracts the expected SHA-256 hex digest for filename
// (e.g. "linux-6.12.24.tar.xz") from kernel.org's clearsigned sha256sums.asc.
func parseKernelOrgSHA256Sums(data []byte, filename string) (string, error) {
	for _, raw := range strings.Split(string(data), "\n") {
		line := strings.TrimSpace(strings.TrimSuffix(raw, "\r"))
		if strings.HasPrefix(line, "-----BEGIN PGP SIGNATURE-----") {
			break
		}
		if line == "" || strings.HasPrefix(line, "-----") || strings.HasPrefix(line, "Hash:") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) != 2 || !validSHA256HexRe.MatchString(fields[0]) {
			continue
		}
		if strings.TrimPrefix(fields[1], "*") == filename {
			return strings.ToLower(fields[0]), nil
		}
	}
	return "", fmt.Errorf("sha256sums.asc does not contain an entry for %s", filename)
}

// parseKernelBaseAndLocal splits "6.12.24-Unraid" into base="6.12.24", local="-Unraid", major="6".
func parseKernelBaseAndLocal(kver string) (base, local, major string) {
	if idx := strings.IndexByte(kver, '-'); idx >= 0 {
		base = kver[:idx]
		local = kver[idx:]
	} else {
		base = kver
	}
	if dot := strings.IndexByte(base, '.'); dot >= 0 {
		major = base[:dot]
	}
	return base, local, major
}

// parseConfigLocalVersion extracts the unquoted CONFIG_LOCALVERSION value from a kernel .config.
func parseConfigLocalVersion(cfgText string) string {
	for _, raw := range strings.Split(cfgText, "\n") {
		line := strings.TrimSpace(strings.TrimSuffix(raw, "\r"))
		if strings.HasPrefix(line, "#") {
			continue
		}
		if val, ok := strings.CutPrefix(line, "CONFIG_LOCALVERSION="); ok {
			return strings.Trim(strings.TrimSpace(val), `"`)
		}
	}
	return ""
}

// resolveMakeLocalVersion computes the LOCALVERSION= value for kbuild so
// include/config/kernel.release matches kver exactly without duplicating
// CONFIG_LOCALVERSION already set in .config.
func resolveMakeLocalVersion(kver, cfgText string) string {
	_, wantLocal, _ := parseKernelBaseAndLocal(kver)
	cfgLocal := parseConfigLocalVersion(cfgText)
	if cfgLocal == wantLocal {
		return ""
	}
	if cfgLocal != "" && strings.HasPrefix(wantLocal, cfgLocal) {
		return strings.TrimPrefix(wantLocal, cfgLocal)
	}
	return wantLocal
}

// readKernelConfig reads a kernel .config file, automatically decompressing gzip
// input (detected by the 0x1f 0x8b magic header) and handling plain text .config directly.
func readKernelConfig(ctx context.Context, h sys.Host, cfgPath string, allowGzipFallback bool) (string, error) {
	data, err := h.ReadFile(cfgPath)
	if err != nil {
		if allowGzipFallback {
			cfgRes, gerr := h.Run(ctx, "gzip", "-dc", cfgPath)
			if gerr == nil && cfgRes.ExitCode == 0 {
				return cfgRes.Stdout, nil
			}
			return "", fmt.Errorf("decompress %s failed: %v (%s)", cfgPath, gerr, strings.TrimSpace(cfgRes.Stderr))
		}
		return "", fmt.Errorf("read kernel config %s: %w", cfgPath, err)
	}
	if len(data) >= 2 && data[0] == 0x1f && data[1] == 0x8b {
		gr, err := gzip.NewReader(bytes.NewReader(data))
		if err != nil {
			return "", fmt.Errorf("decompress gzip kernel config %s: %w", cfgPath, err)
		}
		defer gr.Close()
		plain, err := io.ReadAll(gr)
		if err != nil {
			return "", fmt.Errorf("read gzip kernel config %s: %w", cfgPath, err)
		}
		return string(plain), nil
	}
	return string(data), nil
}

// SynthesizeModuleSymvers builds a valid 5-column Linux Module.symvers from
// System.map and optional modules.symbols when `make modules_prepare` runs
// without a pre-existing Module.symvers.
//
// Each line has the 5-column format required by Linux 6.12+ modpost read_dump()
// (4 tab delimiters, with an empty 5th namespace column when unnamespaced):
//
//	0x<8-hex-crc>\t<symbol>\t<module>\t<export_type>\t<namespace>
//
// For vmlinux symbols in System.map:
//   - __ksymtab_<sym> in [__start___ksymtab, __stop___ksymtab) -> EXPORT_SYMBOL
//   - __ksymtab_<sym> in [__start___ksymtab_gpl, __stop___ksymtab_gpl) -> EXPORT_SYMBOL_GPL
//   - __ksymtab_<sym> in [__start___ksymtab_gpl_future, __stop___ksymtab_gpl_future) -> EXPORT_SYMBOL_GPL
//   - __crc_<sym> supplies the 32-bit CRC when CONFIG_MODVERSIONS=y; otherwise 0x00000000.
//
// For loadable module symbols in modules.symbols ("alias symbol:<sym> <mod>"):
//   - Added when not already exported by vmlinux, using CRC from __crc_<sym> or 0x00000000.
func SynthesizeModuleSymvers(systemMapText, modulesSymbolsText string) (string, int) {
	type ksymCandidate struct {
		sym  string
		addr uint64
	}
	type symversEntry struct {
		mod        string
		exportType string
	}

	var (
		startSym, stopSym       uint64
		hasStartSym, hasStopSym bool
		startGPL, stopGPL       uint64
		hasStartGPL, hasStopGPL bool
		startFut, stopFut       uint64
		hasStartFut, hasStopFut bool
	)

	crcs := make(map[string]uint32)
	var ksymCands []ksymCandidate

	for _, raw := range strings.Split(systemMapText, "\n") {
		fields := strings.Fields(raw)
		if len(fields) < 3 {
			continue
		}
		addr, err := strconv.ParseUint(fields[0], 16, 64)
		if err != nil {
			continue
		}
		name := fields[2]
		switch name {
		case "__start___ksymtab":
			startSym, hasStartSym = addr, true
		case "__stop___ksymtab":
			stopSym, hasStopSym = addr, true
		case "__start___ksymtab_gpl":
			startGPL, hasStartGPL = addr, true
		case "__stop___ksymtab_gpl":
			stopGPL, hasStopGPL = addr, true
		case "__start___ksymtab_gpl_future":
			startFut, hasStartFut = addr, true
		case "__stop___ksymtab_gpl_future":
			stopFut, hasStopFut = addr, true
		default:
			if sym, ok := strings.CutPrefix(name, "__crc_"); ok && sym != "" {
				crcs[sym] = uint32(addr)
			} else if sym, ok := strings.CutPrefix(name, "__ksymtab_"); ok && sym != "" && name != "__ksymtab_strings" {
				ksymCands = append(ksymCands, ksymCandidate{sym: sym, addr: addr})
			}
		}
	}

	hasSymBounds := hasStartSym && hasStopSym
	hasGPLBounds := hasStartGPL && hasStopGPL
	hasFutBounds := hasStartFut && hasStopFut
	hasAnyBounds := hasSymBounds || hasGPLBounds || hasFutBounds

	entries := make(map[string]symversEntry, len(ksymCands))
	for _, cand := range ksymCands {
		var expType string
		switch {
		case hasSymBounds && cand.addr >= startSym && cand.addr < stopSym:
			expType = "EXPORT_SYMBOL"
		case hasGPLBounds && cand.addr >= startGPL && cand.addr < stopGPL:
			expType = "EXPORT_SYMBOL_GPL"
		case hasFutBounds && cand.addr >= startFut && cand.addr < stopFut:
			expType = "EXPORT_SYMBOL_GPL"
		case !hasAnyBounds:
			expType = "EXPORT_SYMBOL"
		default:
			continue
		}
		entries[cand.sym] = symversEntry{
			mod:        "vmlinux",
			exportType: expType,
		}
	}

	for _, raw := range strings.Split(modulesSymbolsText, "\n") {
		line := strings.TrimSpace(strings.TrimSuffix(raw, "\r"))
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 3 || fields[0] != "alias" {
			continue
		}
		sym, ok := strings.CutPrefix(fields[1], "symbol:")
		if !ok || sym == "" {
			continue
		}
		mod := fields[2]
		if mod == "" {
			continue
		}
		if _, exists := entries[sym]; !exists {
			entries[sym] = symversEntry{
				mod:        mod,
				exportType: "EXPORT_SYMBOL",
			}
		}
	}

	if len(entries) == 0 {
		return "", 0
	}

	syms := make([]string, 0, len(entries))
	for sym := range entries {
		syms = append(syms, sym)
	}
	sort.Strings(syms)

	var b strings.Builder
	b.Grow(len(syms) * 48)
	for _, sym := range syms {
		e := entries[sym]
		crc := crcs[sym]
		fmt.Fprintf(&b, "0x%08x\t%s\t%s\t%s\t\n", crc, sym, e.mod, e.exportType)
	}
	return b.String(), len(syms)
}

// kernelOrgTarballBase normalizes upstream kernel.org tarball version names:
// ".0" releases (e.g. "6.18.0") are published as "linux-6.18.tar.xz", never "linux-6.18.0.tar.xz".
func kernelOrgTarballBase(base string) string {
	if strings.Count(base, ".") == 2 && strings.HasSuffix(base, ".0") {
		return strings.TrimSuffix(base, ".0")
	}
	return base
}

func prepareContainerKernelHeaders(ctx context.Context, h sys.Host, opts ContainerBuildOptions) (string, error) {
	kver := opts.Kernel
	out := opts.Out
	if out == nil {
		out = io.Discard
	}
	if err := validateKernelRelease(kver); err != nil {
		return "", err
	}
	base, _, major := parseKernelBaseAndLocal(kver)
	if base == "" || major == "" {
		return "", fmt.Errorf("cannot parse kernel version %q", kver)
	}
	tarBase := kernelOrgTarballBase(base)
	ksrcRoot := "/tmp/ksrc"
	if _, isFake := h.(*sys.FakeHost); !isFake {
		var err error
		ksrcRoot, err = os.MkdirTemp("", "geforce-sriov-ksrc-*")
		if err != nil {
			return "", fmt.Errorf("create kernel source temp dir: %w", err)
		}
	}
	ksrcDir := filepath.Join(ksrcRoot, "linux-"+tarBase)
	if _, err := h.Stat(filepath.Join(ksrcDir, "Makefile")); err != nil {
		tarName := fmt.Sprintf("linux-%s.tar.xz", tarBase)
		tarball := filepath.Join(ksrcRoot, tarName)
		url := fmt.Sprintf("https://cdn.kernel.org/pub/linux/kernel/v%s.x/%s", major, tarName)
		if err := h.MkdirAll(ksrcRoot, 0o700); err != nil {
			return "", err
		}
		wantSHA, err := validateKernelSHA256(opts.KernelSHA256)
		if err != nil {
			return "", err
		}
		if wantSHA == "" {
			sumsPath := filepath.Join(ksrcRoot, "sha256sums.asc")
			sumsURL := fmt.Sprintf("https://cdn.kernel.org/pub/linux/kernel/v%s.x/sha256sums.asc", major)
			fmt.Fprintf(out, "Downloading kernel.org checksums (%s)...\n", sumsURL)
			if res, err := h.Run(ctx, "curl", "-fsSL", "-o", sumsPath, sumsURL); err != nil || res.ExitCode != 0 {
				return "", fmt.Errorf("download kernel checksums %s failed: %v (%s)", sumsURL, err, strings.TrimSpace(res.Stderr))
			}
			sumsData, err := h.ReadFile(sumsPath)
			if err != nil {
				return "", fmt.Errorf("read kernel checksums %s: %w", sumsPath, err)
			}
			wantSHA, err = parseKernelOrgSHA256Sums(sumsData, tarName)
			if err != nil {
				return "", fmt.Errorf("verify kernel checksums %s: %w", sumsURL, err)
			}
		}
		fmt.Fprintf(out, "Downloading Linux %s kernel source (%s)...\n", tarBase, url)
		if res, err := h.Run(ctx, "curl", "-fsSL", "-o", tarball, url); err != nil || res.ExitCode != 0 {
			return "", fmt.Errorf("download kernel source %s failed: %v (%s)", url, err, strings.TrimSpace(res.Stderr))
		}
		gotSHA, err := sys.FileSHA256(h, tarball)
		if err != nil {
			_ = h.Remove(tarball)
			return "", fmt.Errorf("hash downloaded kernel source %s: %w", tarball, err)
		}
		if gotSHA != wantSHA {
			_ = h.Remove(tarball)
			return "", fmt.Errorf("kernel source %s SHA-256 mismatch: got %s, want %s", tarName, gotSHA, wantSHA)
		}
		if res, err := h.Run(ctx, "tar", "--no-same-owner", "-xf", tarball, "-C", ksrcRoot); err != nil || res.ExitCode != 0 {
			return "", fmt.Errorf("extract %s failed: %v (%s)", tarball, err, strings.TrimSpace(res.Stderr))
		}
	}

	var configText string
	cfgSrc := strings.TrimSpace(opts.ConfigFile)
	allowGZFallback := false
	if cfgSrc == "" {
		cfgSrc = strings.TrimSpace(opts.ConfigGZ)
		allowGZFallback = cfgSrc != ""
	}
	if cfgSrc != "" {
		var err error
		configText, err = readKernelConfig(ctx, h, cfgSrc, allowGZFallback)
		if err != nil {
			return "", err
		}
		if err := h.AtomicWriteFile(filepath.Join(ksrcDir, ".config"), []byte(configText), 0o644); err != nil {
			return "", err
		}
	} else if existing, err := h.ReadFile(filepath.Join(ksrcDir, ".config")); err == nil && len(bytes.TrimSpace(existing)) > 0 {
		configText = string(existing)
	} else {
		return "", fmt.Errorf("no kernel config provided for %s (pass --config-file or --config-gz); refusing to fall back to upstream defconfig", kver)
	}

	jobs := runtime.NumCPU()
	if jobs < 1 {
		jobs = 1
	}
	fmt.Fprintf(out, "Running make olddefconfig and modules_prepare for %s...\n", kver)
	makeLocal := resolveMakeLocalVersion(kver, configText)
	makeBaseArgs := []string{fmt.Sprintf("-j%d", jobs), "LOCALVERSION=" + makeLocal}
	if res, err := h.RunWithEnv(ctx, nil, ksrcDir, "make", append(append([]string(nil), makeBaseArgs...), "olddefconfig")...); err != nil || res.ExitCode != 0 {
		return "", fmt.Errorf("make olddefconfig failed: %v (%s)", err, strings.TrimSpace(res.Stderr))
	}
	if res, err := h.RunWithEnv(ctx, nil, ksrcDir, "make", append(append([]string(nil), makeBaseArgs...), "modules_prepare")...); err != nil || res.ExitCode != 0 {
		return "", fmt.Errorf("make modules_prepare failed: %v (%s)", err, strings.TrimSpace(res.Stderr))
	}
	if rel, err := sys.ReadTrimmed(h, filepath.Join(ksrcDir, "include", "config", "kernel.release")); err == nil && rel != "" && rel != kver {
		return "", fmt.Errorf("prepared kernel.release %q does not match target kernel %q", rel, kver)
	}

	symversPath := filepath.Join(ksrcDir, "Module.symvers")
	if _, err := h.Stat(symversPath); err != nil {
		sysMapPath := strings.TrimSpace(opts.SystemMap)
		modSymsPath := strings.TrimSpace(opts.ModulesSymbols)
		if sysMapPath != "" || modSymsPath != "" {
			var sysMapText, modSymsText string
			if sysMapPath != "" {
				data, rerr := h.ReadFile(sysMapPath)
				if rerr != nil {
					return "", fmt.Errorf("read System.map %s: %w", sysMapPath, rerr)
				}
				sysMapText = string(data)
			}
			if modSymsPath != "" {
				data, rerr := h.ReadFile(modSymsPath)
				if rerr != nil {
					return "", fmt.Errorf("read modules.symbols %s: %w", modSymsPath, rerr)
				}
				modSymsText = string(data)
			}
			symvers, count := SynthesizeModuleSymversWithModules(ctx, h, sysMapText, modSymsText, configText, opts.HostModulesDir, out)
			if count > 0 {
				if err := h.AtomicWriteFile(symversPath, []byte(symvers), 0o644); err != nil {
					return "", fmt.Errorf("write synthesized %s: %w", symversPath, err)
				}
				fmt.Fprintf(out, "Synthesized %s (%d exported symbols).\n", symversPath, count)
			}
		}
	}

	return ksrcDir, nil
}

func buildHelperModulesAndHook(ctx context.Context, h sys.Host, srcDir, kver, kdir string, out io.Writer) error {
	destDir := rootRel(h, filepath.Join("/lib/modules", kver, "updates/dkms"))
	if err := h.MkdirAll(destDir, 0o755); err != nil {
		return err
	}
	tc := driver.DetectKernelToolchain(h, kdir)

	// Build geforce_sriov.ko from srcDir/kernel (required).
	kernelSrc := filepath.Join(srcDir, "kernel")
	if _, err := h.Stat(filepath.Join(kernelSrc, "geforce_sriov.c")); err != nil {
		return fmt.Errorf("geforce_sriov.c not found in %s: %w", kernelSrc, err)
	}
	{
		work, err := makeBuildTempDir(h, "gs-mod-build-"+kver)
		if err != nil {
			return fmt.Errorf("create kernel helper scratch dir: %w", err)
		}
		if err := copyHostTreeFiltered(h, kernelSrc, work, isSourceBuildArtifact); err != nil {
			_ = h.RemoveAll(work)
			return fmt.Errorf("stage kernel helper source: %w", err)
		}
		defer func() { _ = h.RemoveAll(work) }()
		if hdr, err := h.ReadFile(filepath.Join(srcDir, "include", "gs_devices.h")); err == nil {
			_ = h.AtomicWriteFile(filepath.Join(work, "gs_devices.h"), hdr, 0o644)
		}
		args := append([]string{"KDIR=" + kdir}, tc.MakeArgs()...)
		if res, err := h.RunWithEnv(ctx, nil, work, "make", args...); err != nil || res.ExitCode != 0 {
			return fmt.Errorf("build geforce_sriov.ko failed: %v (%s)", err, strings.TrimSpace(res.Stderr))
		}
		koBytes, err := h.ReadFile(filepath.Join(work, "geforce_sriov.ko"))
		if err != nil {
			return fmt.Errorf("read built geforce_sriov.ko: %w", err)
		}
		if err := h.AtomicWriteFile(filepath.Join(destDir, "geforce_sriov.ko"), koBytes, 0o644); err != nil {
			return err
		}
		fmt.Fprintf(out, "Built geforce_sriov.ko for kernel %s.\n", kver)
	}

	// Build geforce_sriov_plm.ko from srcDir/kernel-plm.
	plmSrc := filepath.Join(srcDir, "kernel-plm")
	if _, err := h.Stat(filepath.Join(plmSrc, "main.c")); err == nil {
		work, err := makeBuildTempDir(h, "gs-plm-build-"+kver)
		if err != nil {
			return fmt.Errorf("create PLM helper scratch dir: %w", err)
		}
		if err := copyHostTreeFiltered(h, plmSrc, work, isSourceBuildArtifact); err != nil {
			_ = h.RemoveAll(work)
			return fmt.Errorf("stage PLM helper source: %w", err)
		}
		defer func() { _ = h.RemoveAll(work) }()
		args := append([]string{"KDIR=" + kdir}, tc.MakeArgs()...)
		if res, err := h.RunWithEnv(ctx, nil, work, "make", args...); err != nil || res.ExitCode != 0 {
			return fmt.Errorf("build geforce_sriov_plm.ko failed: %v (%s)", err, strings.TrimSpace(res.Stderr))
		}
		koBytes, err := h.ReadFile(filepath.Join(work, "geforce_sriov_plm.ko"))
		if err != nil {
			return fmt.Errorf("read built geforce_sriov_plm.ko: %w", err)
		}
		if err := h.AtomicWriteFile(filepath.Join(destDir, "geforce_sriov_plm.ko"), koBytes, 0o644); err != nil {
			return err
		}
		fmt.Fprintf(out, "Built geforce_sriov_plm.ko for kernel %s.\n", kver)
	}

	// Always rebuild libgeforce_sriov.so when hook source is present so upgrades
	// never strand a stale binary from an earlier geforce-sriov release.
	hookSrc := filepath.Join(srcDir, "hook")
	if _, err := h.Stat(filepath.Join(hookSrc, "Makefile")); err == nil {
		work, err := makeBuildTempDir(h, "gs-hook-build-"+kver)
		if err != nil {
			return fmt.Errorf("create hook scratch dir: %w", err)
		}
		if err := copyHostTreeFiltered(h, hookSrc, filepath.Join(work, "hook"), isSourceBuildArtifact); err != nil {
			_ = h.RemoveAll(work)
			return fmt.Errorf("stage hook source: %w", err)
		}
		if _, ierr := h.Stat(filepath.Join(srcDir, "include")); ierr == nil {
			_ = copyHostTree(h, filepath.Join(srcDir, "include"), filepath.Join(work, "include"))
		}
		defer func() { _ = h.RemoveAll(work) }()
		if res, err := h.RunWithEnv(ctx, nil, filepath.Join(work, "hook"), "make", "clean", "all"); err != nil || res.ExitCode != 0 {
			return fmt.Errorf("build libgeforce_sriov.so failed: %v (%s)", err, strings.TrimSpace(res.Stderr))
		}
		soPath := filepath.Join(work, "hook", "libgeforce_sriov.so")
		soBytes, err := h.ReadFile(soPath)
		if err != nil {
			return fmt.Errorf("read built libgeforce_sriov.so: %w", err)
		}
		if err := verifyHookGlibcCeiling(ctx, h, soPath, soBytes); err != nil {
			return err
		}
		dstHook := rootRel(h, DefaultHookPath)
		if err := h.MkdirAll(filepath.Dir(dstHook), 0o755); err != nil {
			return err
		}
		if err := h.AtomicWriteFile(dstHook, soBytes, 0o755); err != nil {
			return err
		}
		_ = h.Chmod(dstHook, 0o755)
		fmt.Fprintf(out, "Built %s (glibc ABI <= GLIBC_%d.%d verified).\n", DefaultHookPath, maxUnraidGlibcMajor, maxUnraidGlibcMinor)
	}
	return nil
}

const (
	// Unraid OS 6.12 (Slackware 15.0) ships glibc 2.33. Any GLIBC_2.34+ symbol
	// requirement in libgeforce_sriov.so causes ld.so to silently ignore
	// LD_PRELOAD and break consumer GPU identity matching on Unraid 6.12.
	maxUnraidGlibcMajor = 2
	maxUnraidGlibcMinor = 33
)

var (
	glibcVersionTokenRe = regexp.MustCompile(`GLIBC_([0-9]+)\.([0-9]+)(?:\.([0-9]+))?`)
	readelfGlibcTokenRe = regexp.MustCompile(`GLIBC_(?:PRIVATE|[0-9]+\.[0-9]+(?:\.[0-9]+)?)`)
	readelfNeededRe     = regexp.MustCompile(`(?m)\(NEEDED\)\s+Shared library:\s+\[([^\]]+)\]`)
)

const requiredHookNeededLibDL = "libdl.so.2"

func exceedsGlibcCeiling(ver string, maxMajor, maxMinor int) bool {
	if strings.TrimSpace(ver) == "GLIBC_PRIVATE" {
		return true
	}
	m := glibcVersionTokenRe.FindStringSubmatch(ver)
	if len(m) < 3 {
		return false
	}
	maj, err1 := strconv.Atoi(m[1])
	min, err2 := strconv.Atoi(m[2])
	if err1 != nil || err2 != nil {
		return false
	}
	if maj != maxMajor {
		return maj > maxMajor
	}
	return min > maxMinor
}

// extractELFVerneedGlibcVersions parses the ELF SHT_GNU_VERNEED (.gnu.version_r)
// section directly and returns every unique GLIBC_* version required by soBytes.
func extractELFVerneedGlibcVersions(soBytes []byte) ([]string, error) {
	ef, err := elf.NewFile(bytes.NewReader(soBytes))
	if err != nil {
		return nil, fmt.Errorf("parse built libgeforce_sriov.so as ELF: %w", err)
	}
	defer ef.Close()

	verSec := ef.SectionByType(elf.SHT_GNU_VERNEED)
	if verSec == nil {
		return nil, nil
	}
	if int(verSec.Link) >= len(ef.Sections) {
		return nil, fmt.Errorf("libgeforce_sriov.so SHT_GNU_VERNEED links invalid string section %d", verSec.Link)
	}
	strData, err := ef.Sections[verSec.Link].Data()
	if err != nil {
		return nil, fmt.Errorf("read libgeforce_sriov.so dynamic string table: %w", err)
	}
	verData, err := verSec.Data()
	if err != nil {
		return nil, fmt.Errorf("read libgeforce_sriov.so SHT_GNU_VERNEED: %w", err)
	}

	readCStr := func(off uint32) string {
		if int(off) >= len(strData) {
			return ""
		}
		rest := strData[off:]
		if nul := bytes.IndexByte(rest, 0); nul >= 0 {
			rest = rest[:nul]
		}
		return string(rest)
	}

	seen := make(map[string]bool)
	var versions []string
	bo := ef.ByteOrder

	const verneedSize = 16
	const vernauxSize = 16
	for off := 0; off+verneedSize <= len(verData); {
		vnCnt := int(bo.Uint16(verData[off+2 : off+4]))
		vnAux := int(bo.Uint32(verData[off+8 : off+12]))
		vnNext := int(bo.Uint32(verData[off+12 : off+16]))

		auxOff := off + vnAux
		for i := 0; i < vnCnt && auxOff >= 0 && auxOff+vernauxSize <= len(verData); i++ {
			vnaName := bo.Uint32(verData[auxOff+8 : auxOff+12])
			vnaNext := int(bo.Uint32(verData[auxOff+12 : auxOff+16]))
			name := readCStr(vnaName)
			if strings.HasPrefix(name, "GLIBC_") && !seen[name] {
				seen[name] = true
				versions = append(versions, name)
			}
			if vnaNext <= 0 {
				break
			}
			auxOff += vnaNext
		}

		if vnNext <= 0 {
			break
		}
		off += vnNext
	}
	sort.Strings(versions)
	return versions, nil
}

// extractELFNeededLibraries parses the ELF .dynamic (SHT_DYNAMIC) section and
// returns all DT_NEEDED shared library SONAMEs required by soBytes.
func extractELFNeededLibraries(soBytes []byte) ([]string, error) {
	ef, err := elf.NewFile(bytes.NewReader(soBytes))
	if err != nil {
		return nil, fmt.Errorf("parse built libgeforce_sriov.so as ELF: %w", err)
	}
	defer ef.Close()

	libs, err := ef.ImportedLibraries()
	if err != nil {
		return nil, fmt.Errorf("read libgeforce_sriov.so DT_NEEDED libraries: %w", err)
	}
	return libs, nil
}

// parseReadelfVerneedGlibcVersions extracts unique GLIBC_* version tokens
// (including GLIBC_PRIVATE) from `readelf -V` output.
func parseReadelfVerneedGlibcVersions(text string) []string {
	matches := readelfGlibcTokenRe.FindAllString(text, -1)
	if len(matches) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(matches))
	var out []string
	for _, m := range matches {
		if !seen[m] {
			seen[m] = true
			out = append(out, m)
		}
	}
	sort.Strings(out)
	return out
}

// parseReadelfNeededLibraries extracts unique DT_NEEDED library names from `readelf -d` output.
func parseReadelfNeededLibraries(text string) []string {
	matches := readelfNeededRe.FindAllStringSubmatch(text, -1)
	if len(matches) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(matches))
	var out []string
	for _, m := range matches {
		if len(m) >= 2 && m[1] != "" && !seen[m[1]] {
			seen[m[1]] = true
			out = append(out, m[1])
		}
	}
	sort.Strings(out)
	return out
}

func hasNeededLibrary(libs []string, want string) bool {
	for _, lib := range libs {
		if lib == want {
			return true
		}
	}
	return false
}

// verifyHookGlibcCeiling enforces that libgeforce_sriov.so requires no GLIBC_2.34+
// or GLIBC_PRIVATE symbol versions AND carries DT_NEEDED: libdl.so.2 (checking ELF
// SHT_GNU_VERNEED + SHT_DYNAMIC directly and cross-checking with `readelf -V` and
// `readelf -d` whenever readelf is available).
func verifyHookGlibcCeiling(ctx context.Context, h sys.Host, soPath string, soBytes []byte) error {
	elfVers, err := extractELFVerneedGlibcVersions(soBytes)
	if err != nil {
		return err
	}
	badSet := make(map[string]bool)
	for _, v := range elfVers {
		if exceedsGlibcCeiling(v, maxUnraidGlibcMajor, maxUnraidGlibcMinor) {
			badSet[v] = true
		}
	}

	elfNeeded, err := extractELFNeededLibraries(soBytes)
	if err != nil {
		return err
	}
	missingLibDL := !hasNeededLibrary(elfNeeded, requiredHookNeededLibDL)

	if _, lpErr := h.LookPath("readelf"); lpErr == nil {
		res, rerr := h.Run(ctx, "readelf", "-V", soPath)
		if rerr != nil || res.ExitCode != 0 {
			return fmt.Errorf("verify libgeforce_sriov.so ABI with readelf -V failed: %v (%s)", rerr, strings.TrimSpace(res.Stderr))
		}
		for _, v := range parseReadelfVerneedGlibcVersions(res.Stdout) {
			if exceedsGlibcCeiling(v, maxUnraidGlibcMajor, maxUnraidGlibcMinor) {
				badSet[v] = true
			}
		}

		dRes, derr := h.Run(ctx, "readelf", "-d", soPath)
		if derr != nil || dRes.ExitCode != 0 {
			return fmt.Errorf("verify libgeforce_sriov.so DT_NEEDED with readelf -d failed: %v (%s)", derr, strings.TrimSpace(dRes.Stderr))
		}
		if !hasNeededLibrary(parseReadelfNeededLibraries(dRes.Stdout), requiredHookNeededLibDL) {
			missingLibDL = true
		}
	}

	if len(badSet) > 0 {
		bad := make([]string, 0, len(badSet))
		for v := range badSet {
			bad = append(bad, v)
		}
		sort.Strings(bad)
		return fmt.Errorf("libgeforce_sriov.so requires disallowed glibc symbol version(s) %s (Unraid 6.12 requires <= GLIBC_%d.%d and no GLIBC_PRIVATE); check hook/gs_hook.c symbol version compatibility",
			strings.Join(bad, ", "), maxUnraidGlibcMajor, maxUnraidGlibcMinor)
	}
	if missingLibDL {
		return fmt.Errorf("libgeforce_sriov.so is missing required DT_NEEDED %s (Unraid 6.12 glibc 2.33 requires %s for dlsym/dlerror under BIND_NOW); check hook/Makefile LIB_LDLIBS",
			requiredHookNeededLibDL, requiredHookNeededLibDL)
	}
	return nil
}

// unraidLibDir64Host directs driver.SyncHostLibs to install userspace libraries
// into Slackware64 / Unraid's canonical /usr/lib64 directory even when running
// inside a Debian multiarch Docker build container.
type unraidLibDir64Host struct {
	sys.Host
}

func (u *unraidLibDir64Host) Run(ctx context.Context, name string, args ...string) (sys.ExecResult, error) {
	if name == "ldconfig" && len(args) == 1 && args[0] == "-p" {
		return sys.ExecResult{
			Stdout: "1 libs found in cache '/etc/ld.so.cache'\n\tlibnvidia-ml.so.1 (libc6,x86-64) => /usr/lib64/libnvidia-ml.so.1\n",
		}, nil
	}
	return u.Host.Run(ctx, name, args...)
}

func stageUnraidHostLibs(ctx context.Context, h sys.Host, cfg config.Config, linuxGuestRunPath, linuxGuestVer string, out io.Writer) error {
	if linuxGuestRunPath == "" || (!cfg.HostCUDA && !cfg.WantHostDesktop()) {
		return nil
	}
	if err := h.MkdirAll(rootRel(h, "/usr/lib64"), 0o755); err != nil {
		return fmt.Errorf("create /usr/lib64 for Unraid host libraries: %w", err)
	}
	libHost := &unraidLibDir64Host{Host: h}
	nvRes, err := driver.SyncHostLibs(ctx, libHost, driver.NVLibsOptions{
		HostCUDA:      cfg.HostCUDA,
		HostDesktop:   cfg.WantHostDesktop(),
		LinuxGuestRun: linuxGuestRunPath,
		DriverVersion: linuxGuestVer,
	})
	if err != nil {
		return fmt.Errorf("stage host CUDA/desktop libraries: %w", err)
	}
	for _, w := range nvRes.Warnings {
		fmt.Fprintf(out, "Warning: %s\n", w)
	}
	if len(nvRes.Installed) > 0 {
		fmt.Fprintf(out, "Staged %d host CUDA/desktop library file(s) into /usr/lib64 for Unraid bundle.\n", len(nvRes.Installed))
	}
	return nil
}

// isUnreachableUnraidBuildPath reports whether a recorded installer/source path
// is container-internal or excluded from Unraid portable bundles (for example
// *.run, /work/..., /in/..., /out/..., /tmp/..., or /var/lib/geforce-sriov/nvidia/...).
func isUnreachableUnraidBuildPath(p string) bool {
	trimmed := strings.TrimSpace(p)
	if trimmed == "" {
		return false
	}
	clean := filepath.Clean(trimmed)
	if isExcludedFromBundle(clean) {
		return true
	}
	for _, pref := range []string{"/work/", "/in/", "/out/", "/tmp/"} {
		if strings.HasPrefix(clean, pref) || clean == strings.TrimSuffix(pref, "/") {
			return true
		}
	}
	return false
}

// sanitizeUnraidBuildRecords clears unreachable container-only and bundle-excluded
// installer paths (linux_pkg_path, nvkms_path) from driver-build records while
// preserving driver/package versions, so `setup --host-cuda on` on Unraid never
// fails trying to execute a missing container-internal .run path.
func sanitizeUnraidBuildRecords(h sys.Host, kver string) error {
	paths := []string{config.DriverBuildPath}
	if kver != "" {
		paths = append(paths, config.DriverBuildPathForKernel(kver))
	}
	for _, logical := range paths {
		full := rootRel(h, logical)
		raw, err := h.ReadFile(full)
		if err != nil {
			continue
		}
		rec, err := config.ParseBuildRecord(raw)
		if err != nil {
			continue
		}
		changed := false
		if rec.LinuxPkgPath != "" && isUnreachableUnraidBuildPath(rec.LinuxPkgPath) {
			rec.LinuxPkgPath = ""
			changed = true
		}
		if rec.NVKMSPath != "" && isUnreachableUnraidBuildPath(rec.NVKMSPath) {
			rec.NVKMSPath = ""
			changed = true
		}
		if !changed {
			continue
		}
		if err := h.AtomicWriteFile(full, config.FormatBuildRecord(rec), 0o644); err != nil {
			return fmt.Errorf("sanitize %s: %w", logical, err)
		}
	}
	return nil
}

func isSourceBuildArtifact(name string, isDir bool) bool {
	if isDir {
		return name == "build" || name == ".tmp_versions"
	}
	if name == "Module.symvers" || name == "modules.order" ||
		name == ".Module.symvers.cmd" || name == ".modules.order.cmd" {
		return true
	}
	if strings.HasPrefix(name, ".") && strings.HasSuffix(name, ".cmd") {
		return true
	}
	for _, suf := range []string{".so", ".o", ".ko", ".ko.xz", ".ko.zst", ".ko.gz", ".mod", ".mod.c", ".mod.o"} {
		if strings.HasSuffix(name, suf) {
			return true
		}
	}
	return false
}

func copyHostTree(h sys.Host, srcDir, dstDir string) error {
	return copyHostTreeFiltered(h, srcDir, dstDir, nil)
}

func copyHostTreeFiltered(h sys.Host, srcDir, dstDir string, skip func(name string, isDir bool) bool) error {
	if err := h.MkdirAll(dstDir, 0o755); err != nil {
		return err
	}
	entries, err := h.ReadDir(srcDir)
	if err != nil {
		return err
	}
	for _, de := range entries {
		src := filepath.Join(srcDir, de.Name())
		dst := filepath.Join(dstDir, de.Name())
		lfi, err := h.Lstat(src)
		if err != nil {
			return err
		}
		if skip != nil && skip(de.Name(), lfi.IsDir()) {
			continue
		}
		if lfi.Mode()&fs.ModeSymlink != 0 {
			target, err := h.Readlink(src)
			if err != nil {
				return err
			}
			_ = h.Remove(dst)
			if err := h.Symlink(target, dst); err != nil {
				return err
			}
			continue
		}
		if lfi.IsDir() {
			if err := copyHostTreeFiltered(h, src, dst, skip); err != nil {
				return err
			}
			continue
		}
		data, err := h.ReadFile(src)
		if err != nil {
			return err
		}
		perm := lfi.Mode().Perm()
		if perm == 0 {
			perm = 0o644
		}
		if err := h.AtomicWriteFile(dst, data, perm); err != nil {
			return err
		}
	}
	return nil
}

func scanSerializedBuildCards(h sys.Host) []serializedBuildCard {
	scanned := activate.ScanNVIDIAGPUs(h)
	if len(scanned) == 0 {
		return nil
	}
	out := make([]serializedBuildCard, 0, len(scanned))
	for _, c := range scanned {
		out = append(out, serializedBuildCard{
			BDF:        c.BDF.String(),
			DeviceID:   c.DeviceID,
			IsBootGPU:  c.BootVGA,
			BAR1Size:   c.BAR1Size,
			HWTotalVFs: c.HWTotalVFs,
		})
	}
	return out
}

func loadBuildCards(h sys.Host, cardsJSONPath string) []driver.CardInfo {
	if p := strings.TrimSpace(cardsJSONPath); p != "" {
		if raw, err := h.ReadFile(p); err == nil {
			var serialized []serializedBuildCard
			if jerr := json.Unmarshal(raw, &serialized); jerr == nil && len(serialized) > 0 {
				var out []driver.CardInfo
				for _, sc := range serialized {
					bdf, berr := devices.ParsePF(sc.BDF)
					if berr != nil {
						continue
					}
					dev := devices.Entry(sc.DeviceID)
					if dev.ID == 0 {
						dev.ID = sc.DeviceID
					}
					out = append(out, driver.CardInfo{
						BDF:        bdf,
						Device:     dev,
						IsBootGPU:  sc.IsBootGPU,
						BAR1Size:   sc.BAR1Size,
						HWTotalVFs: sc.HWTotalVFs,
					})
				}
				if len(out) > 0 {
					return out
				}
			}
		}
	}
	var drvCards []driver.CardInfo
	for _, c := range activate.ScanNVIDIAGPUs(h) {
		drvCards = append(drvCards, driver.CardInfo{
			BDF:        c.BDF,
			Device:     c.Device,
			IsBootGPU:  c.BootVGA,
			BAR1Size:   c.BAR1Size,
			HWTotalVFs: c.HWTotalVFs,
		})
	}
	return drvCards
}

// synthesizeBuildTargetsIfUnconfigured ensures fresh Unraid builds (before
// /etc/geforce-sriov/config lists bdfs=) and off-box cross-builds still select
// the target hardware's patch rows (vf-count-cfg for Ada, BlackwellMIG for
// Blackwell R620+, and P2P for multi-GPU hosts).
func synthesizeBuildTargetsIfUnconfigured(cfg config.Config, cards []driver.CardInfo) (config.Config, []driver.CardInfo) {
	if len(cfg.BDFs) > 0 {
		return cfg, cards
	}
	if len(cards) > 0 {
		for _, c := range cards {
			if c.Device.ID != 0 {
				cfg.BDFs = append(cfg.BDFs, c.BDF)
			}
		}
		if len(cfg.BDFs) > 0 {
			return cfg, cards
		}
	}
	// Off-box cross-build with no NVIDIA GPUs visible and no config: synthesize a
	// portable universal card set (Ada + Blackwell) so the built bundle includes
	// vf-count-cfg, BlackwellMIG (R620+), and multi-GPU P2P cleanly.
	adaBDF := devices.BDF{Domain: 0, Bus: 0x01, Slot: 0, Func: 0}
	bwBDF := devices.BDF{Domain: 0, Bus: 0x02, Slot: 0, Func: 0}
	synth := []driver.CardInfo{
		{
			BDF:        adaBDF,
			Device:     devices.Device{Generation: devices.GenAda, Name: "portable-ada"},
			HWTotalVFs: 1,
		},
		{
			BDF:        bwBDF,
			Device:     devices.Device{Generation: devices.GenBlackwell, Name: "portable-blackwell"},
			HWTotalVFs: 1,
		},
	}
	cfg.BDFs = []devices.BDF{adaBDF, bwBDF}
	return cfg, synth
}

func configHasModversions(configText string) bool {
	for _, raw := range strings.Split(configText, "\n") {
		line := strings.TrimSpace(strings.TrimSuffix(raw, "\r"))
		if line == "CONFIG_MODVERSIONS=y" {
			return true
		}
	}
	return false
}

// SynthesizeModuleSymversWithModules extends SynthesizeModuleSymvers for
// CONFIG_MODVERSIONS=y kernels by extracting real __crc_* symbol CRCs from
// installed .ko/.ko.xz/.ko.zst/.ko.gz modules under modDir. When
// CONFIG_MODVERSIONS is disabled (stock Unraid), CRCs stay 0x00000000.
func SynthesizeModuleSymversWithModules(ctx context.Context, h sys.Host, systemMapText, modulesSymbolsText, configText, modDir string, out io.Writer) (string, int) {
	if out == nil {
		out = io.Discard
	}
	modversions := configHasModversions(configText)
	if !modversions {
		return SynthesizeModuleSymvers(systemMapText, modulesSymbolsText)
	}
	modCRCs := make(map[string]uint32)
	if modDir != "" {
		extractModuleCRCsFromDir(ctx, h, modDir, modCRCs)
	}
	baseText, count := SynthesizeModuleSymvers(systemMapText, modulesSymbolsText)
	if count == 0 {
		return "", 0
	}
	replaced := 0
	zeroLoadable := 0
	var b strings.Builder
	b.Grow(len(baseText))
	for _, raw := range strings.Split(baseText, "\n") {
		if raw == "" {
			continue
		}
		cols := strings.Split(raw, "\t")
		if len(cols) >= 4 && cols[0] == "0x00000000" {
			if crc, ok := modCRCs[cols[1]]; ok && crc != 0 {
				cols[0] = fmt.Sprintf("0x%08x", crc)
				replaced++
			} else if cols[2] != "vmlinux" {
				zeroLoadable++
			}
			b.WriteString(strings.Join(cols, "\t"))
			b.WriteByte('\n')
			continue
		}
		b.WriteString(raw)
		b.WriteByte('\n')
	}
	fmt.Fprintf(out, "CONFIG_MODVERSIONS=y: extracted %d loadable-module symbol CRC(s)", replaced)
	if zeroLoadable > 0 {
		fmt.Fprintf(out, " (warning: %d loadable-module symbol(s) lacked extracted CRCs and kept 0x00000000)", zeroLoadable)
	}
	fmt.Fprintln(out, ".")
	return b.String(), count
}

func extractModuleCRCsFromDir(ctx context.Context, h sys.Host, modDir string, out map[string]uint32) {
	var walk func(dir string)
	walk = func(dir string) {
		entries, err := h.ReadDir(dir)
		if err != nil {
			return
		}
		for _, de := range entries {
			full := filepath.Join(dir, de.Name())
			if de.IsDir() {
				if de.Name() == "build" || de.Name() == "source" {
					continue
				}
				walk(full)
				continue
			}
			ext := moduleExt(de.Name())
			if ext == "" {
				continue
			}
			koBytes, err := driver.ReadDecompressedModule(ctx, h, full, ext)
			if err != nil || len(koBytes) == 0 {
				continue
			}
			extractModuleCRCsFromELF(koBytes, out)
		}
	}
	walk(modDir)
}

func moduleExt(name string) string {
	for _, ext := range []string{".ko.zst", ".ko.xz", ".ko.gz", ".ko"} {
		if strings.HasSuffix(name, ext) {
			return ext
		}
	}
	return ""
}

func extractModuleCRCsFromELF(koBytes []byte, out map[string]uint32) {
	ef, err := elf.NewFile(bytes.NewReader(koBytes))
	if err != nil {
		return
	}
	defer ef.Close()
	if syms, err := ef.Symbols(); err == nil {
		for _, s := range syms {
			if sym, ok := strings.CutPrefix(s.Name, "__crc_"); ok && sym != "" {
				if s.Value != 0 {
					out[sym] = uint32(s.Value)
				}
			}
		}
	}
	// Also parse __versions section if present (records imported symbol CRCs: 8-byte u64 CRC + 56-byte NUL-padded name).
	if sec := ef.Section("__versions"); sec != nil {
		if data, derr := sec.Data(); derr == nil {
			const entrySize = 64
			for off := 0; off+entrySize <= len(data); off += entrySize {
				crc := uint32(binary.LittleEndian.Uint64(data[off : off+8]))
				rawName := data[off+8 : off+entrySize]
				if nul := bytes.IndexByte(rawName, 0); nul >= 0 {
					rawName = rawName[:nul]
				}
				name := string(rawName)
				if name != "" && crc != 0 {
					if _, exists := out[name]; !exists {
						out[name] = crc
					}
				}
			}
		}
	}
}
