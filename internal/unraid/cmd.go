// SPDX-License-Identifier: MIT

package unraid

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"

	"github.com/noon-at-cgn/geforce-sriov/internal/activate"
	"github.com/noon-at-cgn/geforce-sriov/internal/driver"
	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
)

const (
	exitOK      = 0
	exitFail    = 1
	exitUsage   = 2
	exitRefused = 3
	exitBusy    = 4
)

func acquireUnraidLock(h sys.Host, cmdName string, stderr io.Writer) (func(), int) {
	unlock, err := sys.RunLock(h)
	if err != nil {
		if errors.Is(err, sys.ErrBusy) {
			fmt.Fprintf(stderr, "geforce-sriov unraid %s: another geforce-sriov operation is already running\n", cmdName)
			return nil, exitBusy
		}
		fmt.Fprintf(stderr, "geforce-sriov unraid %s: failed to acquire lock: %v\n", cmdName, err)
		return nil, exitFail
	}
	return unlock, exitOK
}

// PrintHelp writes CLI help for `geforce-sriov unraid`.
func PrintHelp(w io.Writer) {
	fmt.Fprint(w, `Usage: geforce-sriov unraid <subcommand> [options]

Manage Unraid OS USB flash persistence, headerless module builds, and boot hooks.

Subcommands:
  install [--src DIR] [--bin PATH] [--dry-run]
      Install static geforce-sriov binary, gsriov/gs symlinks, source assets, and flash copy (no make required)
  build --bundle PATH [--kdir PATH] [--config PATH] [--host-cuda on|off] [--image IMG] [--work-dir DIR] [--no-sync] [--dry-run]
      Build patched kernel modules and libgeforce_sriov.so (via Docker or --kdir), import into RAM, and sync to flash
  sync [--kernel REL] [--dry-run]
      Pack RAM modules/libs/state into FAT32-safe bundle-<kver>.tar.gz and update USB flash only when changed
  boot [--dry-run]
      Restore binary, config, bundle, RC script, and emhttp hook from USB flash and activate vGPUs
  import <bundle.tar.gz> [--allow-unverified] [--no-sync] [--dry-run]
      Verify SHA-256 and extract a prebuilt bundle archive into RAM, run depmod/ldconfig, and sync to flash
  status
      Show Unraid version, flash bundle verification, /boot/config/go hook, and sync status
`)
}

// RunCommand dispatches `geforce-sriov unraid <subcommand> [args...]`.
func RunCommand(ctx context.Context, h sys.Host, patcher driver.Patcher, args []string, stdout, stderr io.Writer) int {
	if stdout == nil {
		stdout = io.Discard
	}
	if stderr == nil {
		stderr = stdout
	}
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" {
		PrintHelp(stdout)
		return exitOK
	}
	if args[0] == "help" {
		if len(args) > 1 {
			return RunCommand(ctx, h, patcher, []string{args[1], "--help"}, stdout, stderr)
		}
		PrintHelp(stdout)
		return exitOK
	}

	sub := args[0]
	rest := args[1:]

	switch sub {
	case "install":
		return cmdInstall(h, rest, stdout, stderr)
	case "build":
		return cmdBuild(ctx, h, patcher, rest, stdout, stderr)
	case "sync":
		return cmdSync(ctx, h, rest, stdout, stderr)
	case "boot":
		return cmdBoot(ctx, h, rest, stdout, stderr)
	case "import":
		return cmdImport(ctx, h, rest, stdout, stderr)
	case "status":
		return cmdStatus(h, rest, stdout, stderr)
	case "emhttp-started":
		return cmdEmhttpStarted(ctx, h, rest, stdout, stderr)
	case "stop-daemons":
		return cmdStopDaemons(ctx, h, rest, stdout, stderr)
	case "_container-build":
		return cmdContainerBuild(ctx, h, patcher, rest, stdout, stderr)
	default:
		fmt.Fprintf(stderr, "geforce-sriov unraid: unknown subcommand %q\n\n", sub)
		PrintHelp(stderr)
		return exitUsage
	}
}

func cmdInstall(h sys.Host, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("unraid install", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var opts InstallOptions
	opts.Out = stdout
	opts.ErrOut = stderr
	fs.StringVar(&opts.SrcDir, "src", "", "release or checkout directory containing build/geforce-sriov and source assets")
	fs.StringVar(&opts.BinPath, "bin", "", "explicit path to static geforce-sriov binary")
	fs.StringVar(&opts.BinDir, "bin-dir", DefaultBinDir, "destination directory for geforce-sriov binary")
	fs.BoolVar(&opts.DryRun, "dry-run", false, "show planned installation without modifying files")
	if err := fs.Parse(args); err != nil {
		if err == flag.ErrHelp {
			return exitOK
		}
		return exitUsage
	}
	if !opts.DryRun && h.Geteuid() != 0 {
		fmt.Fprintln(stderr, "geforce-sriov unraid install: root privileges required")
		return exitRefused
	}
	if !opts.DryRun {
		unlock, rc := acquireUnraidLock(h, "install", stderr)
		if rc != exitOK {
			return rc
		}
		defer unlock()
	}
	if err := Install(h, opts); err != nil {
		fmt.Fprintf(stderr, "geforce-sriov unraid install: %v\n", err)
		return exitFail
	}
	return exitOK
}

func cmdBuild(ctx context.Context, h sys.Host, patcher driver.Patcher, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("unraid build", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var opts BuildOptions
	opts.Out = stdout
	opts.ErrOut = stderr
	fs.StringVar(&opts.BundlePath, "bundle", "", "path to NVIDIA vGPU software .zip bundle (required)")
	fs.StringVar(&opts.KDir, "kdir", "", "optional external/mounted kernel headers path for direct build")
	fs.StringVar(&opts.ConfigPath, "config", "", "optional path to geforce-sriov config file for target feature/GPU selection")
	fs.StringVar(&opts.HostCUDA, "host-cuda", "", "override host CUDA build setting (on|off) to include or exclude nvidia-uvm.ko and host CUDA libraries")
	fs.StringVar(&opts.Image, "image", DefaultBuildImage, "Docker build image when --kdir is omitted")
	fs.StringVar(&opts.WorkDir, "work-dir", "", "output/scratch directory for built bundle")
	fs.StringVar(&opts.Kernel, "kernel", "", "target kernel release (default: uname -r)")
	fs.StringVar(&opts.KernelSHA256, "kernel-sha256", "", "optional pinned SHA-256 hex digest for downloaded kernel.org tarball")
	fs.StringVar(&opts.SrcDir, "src", "", "geforce-sriov source assets directory")
	fs.BoolVar(&opts.NoSync, "no-sync", false, "do not sync built bundle to USB flash")
	fs.BoolVar(&opts.DryRun, "dry-run", false, "print build plan without building")
	fs.BoolVar(&opts.Force, "force", false, "allow future non-admitted driver majors")
	if err := fs.Parse(args); err != nil {
		if err == flag.ErrHelp {
			return exitOK
		}
		return exitUsage
	}
	if _, _, err := parseHostCUDAOverride(opts.HostCUDA); err != nil {
		fmt.Fprintf(stderr, "geforce-sriov unraid build: %v\n", err)
		return exitUsage
	}
	if strings.TrimSpace(opts.BundlePath) == "" {
		fmt.Fprintln(stderr, "geforce-sriov unraid build: --bundle PATH is required")
		return exitUsage
	}
	if !opts.DryRun && h.Geteuid() != 0 {
		fmt.Fprintln(stderr, "geforce-sriov unraid build: root privileges required")
		return exitRefused
	}
	if !opts.DryRun {
		unlock, rc := acquireUnraidLock(h, "build", stderr)
		if rc != exitOK {
			return rc
		}
		defer unlock()
	}
	res, err := Build(ctx, h, patcher, opts)
	if err != nil {
		fmt.Fprintf(stderr, "geforce-sriov unraid build: %v\n", err)
		return exitFail
	}
	if !opts.DryRun {
		fmt.Fprintf(stdout, "Unraid build complete (%s, kernel %s, bundle %s, sha256=%s, synced=%t).\n",
			res.Mode, res.Kernel, res.BundlePath, res.BundleSHA256, res.Synced)
		if isKernelModuleLoaded(h, "nvidia") {
			fmt.Fprintln(stdout, "Note: nvidia is currently loaded; reboot Unraid to activate the updated kernel modules and modprobe settings.")
		}
	}
	return exitOK
}

func cmdSync(ctx context.Context, h sys.Host, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("unraid sync", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var opts SyncOptions
	opts.Out = stdout
	opts.ErrOut = stderr
	fs.StringVar(&opts.Kernel, "kernel", "", "target kernel release (default: uname -r)")
	fs.BoolVar(&opts.DryRun, "dry-run", false, "show what would be synced without writing flash")
	if err := fs.Parse(args); err != nil {
		if err == flag.ErrHelp {
			return exitOK
		}
		return exitUsage
	}
	if !opts.DryRun && h.Geteuid() != 0 {
		fmt.Fprintln(stderr, "geforce-sriov unraid sync: root privileges required")
		return exitRefused
	}
	if !opts.DryRun {
		unlock, rc := acquireUnraidLock(h, "sync", stderr)
		if rc != exitOK {
			return rc
		}
		defer unlock()
	}
	res, err := Sync(ctx, h, opts)
	if err != nil {
		fmt.Fprintf(stderr, "geforce-sriov unraid sync: %v\n", err)
		return exitFail
	}
	if !opts.DryRun {
		if res.BundleWritten {
			fmt.Fprintf(stdout, "Synced %s (%d files, sha256=%s).\n", res.BundlePath, res.FileCount, res.BundleSHA256)
		} else {
			fmt.Fprintf(stdout, "Flash bundle %s is already up to date (%d files, sha256=%s).\n", res.BundlePath, res.FileCount, res.BundleSHA256)
		}
	}
	return exitOK
}

func cmdBoot(ctx context.Context, h sys.Host, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("unraid boot", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var opts BootOptions
	opts.Out = stdout
	opts.ErrOut = stderr
	fs.BoolVar(&opts.DryRun, "dry-run", false, "show planned boot restore steps without mutating")
	if err := fs.Parse(args); err != nil {
		if err == flag.ErrHelp {
			return exitOK
		}
		return exitUsage
	}
	if !opts.DryRun && h.Geteuid() != 0 {
		fmt.Fprintln(stderr, "geforce-sriov unraid boot: root privileges required")
		return exitRefused
	}
	// Boot() itself acquires sys.RunLock for restore steps 1..6 and releases it
	// before invoking rc.geforce-sriov start (which runs geforce-sriov activate).
	if _, err := Boot(ctx, h, opts); err != nil {
		if errors.Is(err, sys.ErrBusy) {
			fmt.Fprintln(stderr, "geforce-sriov unraid boot: another geforce-sriov operation is already running")
			return exitBusy
		}
		fmt.Fprintf(stderr, "geforce-sriov unraid boot: %v\n", err)
		return exitFail
	}
	return exitOK
}

func cmdImport(ctx context.Context, h sys.Host, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("unraid import", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var opts ImportOptions
	opts.Out = stdout
	opts.ErrOut = stderr
	fs.StringVar(&opts.Kernel, "kernel", "", "target kernel release (default: uname -r)")
	fs.BoolVar(&opts.NoSync, "no-sync", false, "do not sync imported bundle to USB flash")
	fs.BoolVar(&opts.AllowUnverified, "allow-unverified", false, "allow importing a bundle without a matching .sha256 sidecar")
	fs.BoolVar(&opts.DryRun, "dry-run", false, "verify archive without extracting")
	if err := fs.Parse(reorderUnraidFlags(args, map[string]bool{"--kernel": true})); err != nil {
		if err == flag.ErrHelp {
			return exitOK
		}
		return exitUsage
	}
	if fs.NArg() != 1 {
		fmt.Fprintln(stderr, "Usage: geforce-sriov unraid import <bundle.tar.gz> [--allow-unverified] [--no-sync] [--dry-run]")
		return exitUsage
	}
	if !opts.DryRun && h.Geteuid() != 0 {
		fmt.Fprintln(stderr, "geforce-sriov unraid import: root privileges required")
		return exitRefused
	}
	if !opts.DryRun {
		unlock, rc := acquireUnraidLock(h, "import", stderr)
		if rc != exitOK {
			return rc
		}
		defer unlock()
	}
	res, err := Import(ctx, h, fs.Arg(0), opts)
	if err != nil {
		fmt.Fprintf(stderr, "geforce-sriov unraid import: %v\n", err)
		return exitFail
	}
	if !opts.DryRun {
		fmt.Fprintf(stdout, "Imported %d file(s) for kernel %s (sha256=%s, flash synced=%t).\n",
			res.Extracted, res.Kernel, res.SHA256, res.Synced)
		if isKernelModuleLoaded(h, "nvidia") {
			fmt.Fprintln(stdout, "Note: nvidia is currently loaded; reboot Unraid to activate the updated kernel modules and modprobe settings.")
		}
	}
	return exitOK
}

func isKernelModuleLoaded(h sys.Host, name string) bool {
	if h == nil {
		return false
	}
	data, err := h.ReadFile(h.ProcPath("modules"))
	if err != nil {
		return false
	}
	alt := strings.ReplaceAll(name, "-", "_")
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) > 0 && (fields[0] == name || fields[0] == alt) {
			return true
		}
	}
	return false
}

func cmdStatus(h sys.Host, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("unraid status", flag.ContinueOnError)
	fs.SetOutput(stderr)
	if err := fs.Parse(args); err != nil {
		if err == flag.ErrHelp {
			return exitOK
		}
		return exitUsage
	}
	st := CheckStatus(h)
	ver := st.UnraidVersion
	if ver == "" {
		ver = "not detected"
	}
	fmt.Fprintf(stdout, "Unraid OS:       %s\n", ver)
	fmt.Fprintf(stdout, "Kernel:          %s\n", st.Kernel)
	fmt.Fprintf(stdout, "Flash mounted:   %t (%s)\n", st.FlashPresent, FlashPluginDir)
	fmt.Fprintf(stdout, "Flash binary:    %t (%s)\n", st.BinaryPresent, FlashBinaryPath)
	fmt.Fprintf(stdout, "Flash bundle:    present=%t valid_sha=%t in_sync=%t (%s)\n",
		st.BundlePresent, st.BundleSHAValid, st.BundleInSync, st.BundlePath)
	fmt.Fprintf(stdout, "Flash config:    in_sync=%t\n", st.ConfigInSync)
	fmt.Fprintf(stdout, "Modprobe mirror: in_sync=%t\n", st.ModprobeInSync)
	fmt.Fprintf(stdout, "Go boot hook:    %t (%s)\n", st.GoBlockPresent, GoScriptPath)
	fmt.Fprintf(stdout, "RC script:       %t (%s)\n", st.RCScriptPresent, RCScriptPath)
	fmt.Fprintf(stdout, "Emhttp hooks:    %t (%s, %s)\n", st.EmhttpHookExists, EmhttpDisksMountedHookPath, EmhttpStartedHookPath)
	if st.NeedsSync() {
		if !st.BundlePresent {
			fmt.Fprintln(stdout, "\nNo flash bundle exists for this kernel yet. Run: geforce-sriov unraid build --bundle <PATH> (or geforce-sriov unraid import <bundle.tar.gz>)")
		} else {
			fmt.Fprintln(stdout, "\nFlash persistence is out of sync. Run: geforce-sriov unraid sync")
		}
	}
	return exitOK
}

func cmdEmhttpStarted(ctx context.Context, h sys.Host, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("unraid emhttp-started", flag.ContinueOnError)
	fs.SetOutput(stderr)
	if err := fs.Parse(args); err != nil {
		if err == flag.ErrHelp {
			return exitOK
		}
		return exitUsage
	}
	if h.Geteuid() != 0 {
		fmt.Fprintln(stderr, "geforce-sriov unraid emhttp-started: root privileges required")
		return exitRefused
	}
	if err := HandleEmhttpStarted(ctx, h, DefaultBinDir, stdout, stderr); err != nil {
		fmt.Fprintf(stderr, "geforce-sriov unraid emhttp-started: %v\n", err)
		return exitFail
	}
	return exitOK
}

func cmdStopDaemons(ctx context.Context, h sys.Host, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("unraid stop-daemons", flag.ContinueOnError)
	fs.SetOutput(stderr)
	if err := fs.Parse(args); err != nil {
		if err == flag.ErrHelp {
			return exitOK
		}
		return exitUsage
	}
	if h.Geteuid() != 0 {
		fmt.Fprintln(stderr, "geforce-sriov unraid stop-daemons: root privileges required")
		return exitRefused
	}
	if err := activate.StopVGPUMgrDirect(ctx, h, activate.Options{Out: stdout, ErrOut: stderr}); err != nil {
		fmt.Fprintf(stderr, "geforce-sriov unraid stop-daemons: %v\n", err)
		return exitFail
	}
	return exitOK
}

func cmdContainerBuild(ctx context.Context, h sys.Host, patcher driver.Patcher, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("unraid _container-build", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var opts ContainerBuildOptions
	opts.Out = stdout
	opts.ErrOut = stderr
	fs.StringVar(&opts.Kernel, "kernel", "", "target kernel release")
	fs.StringVar(&opts.KernelSHA256, "kernel-sha256", "", "optional pinned SHA-256 hex digest for downloaded kernel.org tarball")
	fs.StringVar(&opts.BundlePath, "bundle", "", "path to NVIDIA vGPU bundle")
	fs.StringVar(&opts.SrcDir, "src", "", "geforce-sriov source directory")
	fs.StringVar(&opts.OutDir, "out", "/out", "output directory for bundle archive")
	fs.StringVar(&opts.ConfigGZ, "config-gz", "", "path to gzipped kernel config (e.g. /proc/config.gz)")
	fs.StringVar(&opts.ConfigFile, "config-file", "", "path to plain (or gzipped) kernel .config file")
	fs.StringVar(&opts.SystemMap, "system-map", "", "path to host System.map for Module.symvers synthesis")
	fs.StringVar(&opts.ModulesSymbols, "modules-symbols", "", "path to host modules.symbols for Module.symvers synthesis")
	fs.StringVar(&opts.HostModulesDir, "host-modules", "", "optional host /lib/modules/<kver> directory for CONFIG_MODVERSIONS CRC extraction")
	fs.StringVar(&opts.CardsJSONPath, "cards-json", "", "optional JSON inventory of target host NVIDIA GPUs")
	fs.StringVar(&opts.KDir, "kdir", "", "optional pre-prepared kernel headers directory")
	fs.StringVar(&opts.HostCUDA, "host-cuda", "", "override host CUDA build setting (on|off)")
	fs.BoolVar(&opts.Force, "force", false, "allow future non-admitted driver majors")
	if err := fs.Parse(args); err != nil {
		if err == flag.ErrHelp {
			return exitOK
		}
		return exitUsage
	}
	if _, _, err := parseHostCUDAOverride(opts.HostCUDA); err != nil {
		fmt.Fprintf(stderr, "geforce-sriov unraid _container-build: %v\n", err)
		return exitUsage
	}
	if err := ContainerBuild(ctx, h, patcher, opts); err != nil {
		fmt.Fprintf(stderr, "geforce-sriov unraid _container-build: %v\n", err)
		return exitFail
	}
	return exitOK
}

func reorderUnraidFlags(args []string, takesValue map[string]bool) []string {
	var flags, pos []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			pos = append(pos, args[i:]...)
			break
		}
		if strings.HasPrefix(a, "-") && a != "-" {
			flags = append(flags, a)
			if !strings.Contains(a, "=") && takesValue[a] && i+1 < len(args) {
				i++
				flags = append(flags, args[i])
			}
			continue
		}
		pos = append(pos, a)
	}
	return append(flags, pos...)
}
