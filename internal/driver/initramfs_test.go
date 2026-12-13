package driver

import (
	"context"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
)

func TestScanEarlyKMS_DetectsAllConfigsAndBootImage(t *testing.T) {
	fh := sys.NewFakeHost()
	fh.Kernel = "6.12.1-arch1-1"
	fh.AddFile("/etc/machine-id", "abcdef0123456789\n")
	fh.AddFile("/etc/mkinitcpio.conf", ""+
		"# comment: MODULES=(nvidia)\n"+
		"MODULES=(btrfs nvidia nvidia_modeset nvidia_uvm nvidia_drm amdgpu)\n"+
		"HOOKS=(base udev autodetect)\n")
	fh.AddFile("/etc/mkinitcpio.conf.d/10-gpu.conf", ""+
		"MODULES=(\n"+
		"    vfio_pci\n"+
		"    nvidia_drm # inline comment\n"+
		")\n")
	fh.AddFile("/etc/dracut.conf.d/20-gpu.conf", ""+
		"add_drivers+=\" nvidia nvidia_modeset \"\n"+
		"force_drivers+=\" nvidia_drm \"\n")
	fh.AddFile("/usr/lib/dracut/dracut.conf.d/50-vendor-gpu.conf", "force_drivers+=\" nvidia \"\n")
	fh.AddFile("/etc/initramfs-tools/modules", "# early modules\nnvidia\nvfio\n")
	fh.AddFile("/etc/modules-load.d/99-nv.conf", "nvidia-uvm\n")
	fh.AddFile("/usr/lib/modules-load.d/50-vendor-nv.conf", "nvidia_modeset\n")
	fh.AddFile("/etc/booster.yaml", "compression: zstd\nmodules_force_load: nvidia,nvidia_drm\n")
	fh.AddFile("/efi/abcdef0123456789/6.12.1-arch1-1/initrd", "FAKE-INITRD")
	fh.LookPaths["lsinitcpio"] = "/usr/bin/lsinitcpio"
	fh.LookPaths["dracut"] = "/usr/bin/dracut"
	fh.LookPaths["mkinitcpio"] = "/usr/bin/mkinitcpio"
	fh.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
		if name == "lsinitcpio" {
			return sys.ExecResult{
				Stdout: "usr/lib/modules/6.12.1-arch1-1/updates/dkms/nvidia.ko.zst\n" +
					"usr/lib/modules/6.12.1-arch1-1/updates/dkms/nvidia_drm.ko.zst\n" +
					"usr/lib/modules/6.12.1-arch1-1/kernel/fs/btrfs/btrfs.ko.zst\n",
			}, nil
		}
		return sys.ExecResult{}, nil
	}

	res := ScanEarlyKMS(fh)
	if !res.HasEarlyKMS {
		t.Fatalf("expected HasEarlyKMS=true")
	}
	if !res.HasDracut || !res.HasMkinitcpio {
		t.Fatalf("expected HasDracut=true and HasMkinitcpio=true, got %+v", res)
	}
	if len(res.ForceDriversWarnings) != 2 || !strings.Contains(res.ForceDriversWarnings[0], "force_drivers") || !strings.Contains(res.ForceDriversWarnings[1], "vendor dracut config") {
		t.Fatalf("expected 2 force_drivers warnings (etc + vendor), got %v", res.ForceDriversWarnings)
	}
	if len(res.ImageEntries) != 1 || res.ImageEntries[0].Path != "/efi/abcdef0123456789/6.12.1-arch1-1/initrd" {
		t.Fatalf("expected BLS initrd image entry, got %+v", res.ImageEntries)
	}
	if !reflect.DeepEqual(res.ImageEntries[0].Modules, []string{"nvidia", "nvidia_drm"}) {
		t.Fatalf("unexpected image modules: %v", res.ImageEntries[0].Modules)
	}

	sources := make(map[string]int)
	for _, e := range res.Entries {
		sources[e.Source]++
	}
	for _, wantSrc := range []string{"mkinitcpio", "dracut", "initramfs-tools", "modules-load", "booster", "initramfs-image"} {
		if sources[wantSrc] == 0 {
			t.Fatalf("missing early-KMS source %q in entries %+v", wantSrc, res.Entries)
		}
	}
}

func TestEnsureAndRemoveInitramfsOmitNVIDIA_BackupAndRestore(t *testing.T) {
	fh := sys.NewFakeHost()
	fh.LookPaths["dracut"] = "/usr/bin/dracut"
	origMk := "# Arch mkinitcpio\nMODULES=(btrfs nvidia nvidia_modeset nvidia_uvm nvidia_drm i915)\nHOOKS=(base)\n"
	origMulti := "MODULES=(\n    amdgpu\n    nvidia\n    nvidia_drm\n)\n"
	origInitTools := "# initramfs-tools\nvfio_pci\nnvidia\nnvidia_modeset\n"
	origModLoad := "nvidia_uvm\nloop\n"

	fh.AddFile("/etc/mkinitcpio.conf", origMk)
	fh.AddFile("/etc/mkinitcpio.conf.d/custom.conf", origMulti)
	fh.AddFile("/etc/initramfs-tools/modules", origInitTools)
	fh.AddFile("/etc/modules-load.d/nv.conf", origModLoad)

	res1, err := EnsureInitramfsOmitNVIDIA(fh)
	if err != nil {
		t.Fatalf("EnsureInitramfsOmitNVIDIA #1: %v", err)
	}
	if len(res1.Changed) != 5 {
		t.Fatalf("expected 5 changed files (dracut + 2 mkinitcpio + initramfs-tools + modules-load), got %v", res1.Changed)
	}
	if len(res1.Backups) != 4 {
		t.Fatalf("expected 4 backups, got %v", res1.Backups)
	}

	dracutGot, err := fh.ReadFile(DracutOmitConfigPath)
	if err != nil || string(dracutGot) != DracutOmitConfigContent {
		t.Fatalf("dracut omit file = %q (err=%v), want %q", string(dracutGot), err, DracutOmitConfigContent)
	}

	mkGot, _ := fh.ReadFile("/etc/mkinitcpio.conf")
	if string(mkGot) != "# Arch mkinitcpio\nMODULES=(btrfs i915)\nHOOKS=(base)\n" {
		t.Fatalf("stripped mkinitcpio.conf = %q", string(mkGot))
	}

	multiGot, _ := fh.ReadFile("/etc/mkinitcpio.conf.d/custom.conf")
	if strings.Contains(string(multiGot), "\n    nvidia\n") || !strings.Contains(string(multiGot), "amdgpu") {
		t.Fatalf("stripped multi-line mkinitcpio drop-in = %q", string(multiGot))
	}

	// Subsequent scan must report zero config early-KMS entries and DracutOmitActive=true.
	afterScan := ScanEarlyKMS(fh)
	if afterScan.HasEarlyKMS || !afterScan.DracutOmitActive {
		t.Fatalf("expected clean scan after EnsureInitramfsOmitNVIDIA, got %+v", afterScan)
	}

	// Idempotent second call changes nothing.
	res2, err := EnsureInitramfsOmitNVIDIA(fh)
	if err != nil {
		t.Fatalf("EnsureInitramfsOmitNVIDIA #2: %v", err)
	}
	if len(res2.Changed) != 0 || len(res2.Backups) != 0 {
		t.Fatalf("expected idempotent second EnsureInitramfsOmitNVIDIA, got %+v", res2)
	}

	// RemoveInitramfsOmitNVIDIA deletes dracut drop-in and restores original files byte-for-byte.
	remRes, err := RemoveInitramfsOmitNVIDIA(fh)
	if err != nil {
		t.Fatalf("RemoveInitramfsOmitNVIDIA: %v", err)
	}
	if len(remRes.Changed) != 5 {
		t.Fatalf("expected 5 removed/restored paths, got %v", remRes.Changed)
	}
	if _, err := fh.Stat(DracutOmitConfigPath); err == nil {
		t.Fatalf("expected %s removed", DracutOmitConfigPath)
	}
	if got, _ := fh.ReadFile("/etc/mkinitcpio.conf"); string(got) != origMk {
		t.Fatalf("mkinitcpio.conf not restored: got %q, want %q", string(got), origMk)
	}
	if got, _ := fh.ReadFile("/etc/mkinitcpio.conf.d/custom.conf"); string(got) != origMulti {
		t.Fatalf("mkinitcpio drop-in not restored: got %q, want %q", string(got), origMulti)
	}
	if got, _ := fh.ReadFile("/etc/initramfs-tools/modules"); string(got) != origInitTools {
		t.Fatalf("initramfs-tools/modules not restored: got %q, want %q", string(got), origInitTools)
	}
	if got, _ := fh.ReadFile("/etc/modules-load.d/nv.conf"); string(got) != origModLoad {
		t.Fatalf("modules-load.d/nv.conf not restored: got %q, want %q", string(got), origModLoad)
	}
}

func TestRefreshInitramfs_DistroAndBLSAware(t *testing.T) {
	ctx := context.Background()

	t.Run("proxmox_update_initramfs_plus_boot_tool", func(t *testing.T) {
		fh := sys.NewFakeHost()
		fh.LookPaths["update-initramfs"] = "/usr/sbin/update-initramfs"
		fh.LookPaths["proxmox-boot-tool"] = "/usr/sbin/proxmox-boot-tool"
		fh.AddFile("/etc/kernel/proxmox-boot-uuids", "ABCD-1234\n")
		var ran []string
		fh.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			ran = append(ran, name+" "+strings.Join(args, " "))
			return sys.ExecResult{}, nil
		}
		res, err := RefreshInitramfs(fh)
		if err != nil {
			t.Fatalf("RefreshInitramfs: %v", err)
		}
		want := []string{"update-initramfs -u -k all", "proxmox-boot-tool refresh"}
		if !reflect.DeepEqual(ran, want) || res.Tool != "update-initramfs" {
			t.Fatalf("ran=%v tool=%q, want %v", ran, res.Tool, want)
		}
	})

	t.Run("endeavouros_reinstall_kernels", func(t *testing.T) {
		fh := sys.NewFakeHost()
		fh.LookPaths["reinstall-kernels"] = "/usr/bin/reinstall-kernels"
		fh.LookPaths["dracut"] = "/usr/bin/dracut"
		var ran []string
		fh.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			ran = append(ran, strings.TrimSpace(name+" "+strings.Join(args, " ")))
			return sys.ExecResult{}, nil
		}
		res, err := RefreshInitramfs(fh)
		if err != nil {
			t.Fatalf("RefreshInitramfs: %v", err)
		}
		if !reflect.DeepEqual(ran, []string{"reinstall-kernels"}) || res.Tool != "reinstall-kernels" {
			t.Fatalf("ran=%v tool=%q, want [reinstall-kernels]", ran, res.Tool)
		}
	})

	t.Run("dracut_nil_kernels_iterates_installed_bls_targets", func(t *testing.T) {
		fh := sys.NewFakeHost()
		fh.LookPaths["dracut"] = "/usr/bin/dracut"
		fh.AddFile("/etc/machine-id", "aabbccddeeff\n")
		fh.AddFile("/lib/modules/6.12.10-arch1-1/modules.dep", "")
		blsImg := filepath.Join("/efi", "aabbccddeeff", "6.12.10-arch1-1", "initrd")
		fh.AddFile(blsImg, "OLD-BLS")
		var ran []string
		fh.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			ran = append(ran, name+" "+strings.Join(args, " "))
			return sys.ExecResult{}, nil
		}
		res, err := RefreshInitramfs(fh)
		if err != nil {
			t.Fatalf("RefreshInitramfs: %v", err)
		}
		want := []string{"dracut --force " + blsImg + " 6.12.10-arch1-1"}
		if !reflect.DeepEqual(ran, want) || res.Tool != "dracut" {
			t.Fatalf("ran=%v tool=%q, want %v", ran, res.Tool, want)
		}
	})

	t.Run("endeavouros_dracut_rebuild", func(t *testing.T) {
		fh := sys.NewFakeHost()
		fh.LookPaths["dracut-rebuild"] = "/usr/bin/dracut-rebuild"
		fh.LookPaths["dracut"] = "/usr/bin/dracut"
		var ran []string
		fh.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			ran = append(ran, strings.TrimSpace(name+" "+strings.Join(args, " ")))
			return sys.ExecResult{}, nil
		}
		res, err := RefreshInitramfs(fh)
		if err != nil {
			t.Fatalf("RefreshInitramfs: %v", err)
		}
		if !reflect.DeepEqual(ran, []string{"dracut-rebuild"}) || res.Tool != "dracut-rebuild" {
			t.Fatalf("ran=%v tool=%q, want [dracut-rebuild]", ran, res.Tool)
		}
	})

	t.Run("dracut_bls_and_opensuse_exact_target_paths", func(t *testing.T) {
		fh := sys.NewFakeHost()
		fh.LookPaths["dracut"] = "/usr/bin/dracut"
		fh.AddFile("/etc/machine-id", "112233445566\n")
		blsInitrd := filepath.Join("/efi", "112233445566", "6.12.5-arch1-1", "initrd")
		suseInitrd := "/boot/initrd-6.12.5-1-default"
		fh.AddFile(blsInitrd, "OLD-BLS")
		fh.AddFile(suseInitrd, "OLD-SUSE")
		var ran []string
		fh.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			ran = append(ran, name+" "+strings.Join(args, " "))
			return sys.ExecResult{}, nil
		}
		res, err := RefreshInitramfsForKernels(ctx, fh, []string{"6.12.5-arch1-1", "6.12.5-1-default"}, false)
		if err != nil {
			t.Fatalf("RefreshInitramfsForKernels: %v", err)
		}
		want := []string{
			"dracut --force " + blsInitrd + " 6.12.5-arch1-1",
			"dracut --force " + suseInitrd + " 6.12.5-1-default",
		}
		if !reflect.DeepEqual(ran, want) || res.Tool != "dracut" {
			t.Fatalf("ran=%v tool=%q, want %v", ran, res.Tool, want)
		}
	})

	t.Run("dracut_default_uses_regenerate_all", func(t *testing.T) {
		fh := sys.NewFakeHost()
		fh.LookPaths["dracut"] = "/usr/bin/dracut"
		var ran []string
		fh.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			ran = append(ran, name+" "+strings.Join(args, " "))
			return sys.ExecResult{}, nil
		}
		if _, err := RefreshInitramfs(fh); err != nil {
			t.Fatalf("RefreshInitramfs: %v", err)
		}
		if !reflect.DeepEqual(ran, []string{"dracut --regenerate-all --force"}) {
			t.Fatalf("ran=%v, want [dracut --regenerate-all --force]", ran)
		}
	})

	t.Run("arch_mkinitcpio_and_booster_and_unraid_skip", func(t *testing.T) {
		fhMk := sys.NewFakeHost()
		fhMk.LookPaths["mkinitcpio"] = "/usr/bin/mkinitcpio"
		resMk, err := RefreshInitramfsForKernels(ctx, fhMk, nil, true)
		if err != nil || resMk.Tool != "mkinitcpio" || !reflect.DeepEqual(resMk.Commands, []string{"mkinitcpio -P"}) {
			t.Fatalf("mkinitcpio dry-run = %+v (err=%v)", resMk, err)
		}

		fhBoost := sys.NewFakeHost()
		fhBoost.Kernel = "6.12.8-arch1-1"
		fhBoost.LookPaths["booster"] = "/usr/bin/booster"
		resBoost, err := RefreshInitramfsForKernels(ctx, fhBoost, nil, true)
		if err != nil || resBoost.Tool != "booster" ||
			!reflect.DeepEqual(resBoost.Commands, []string{"booster build --force --kernel-version 6.12.8-arch1-1 /boot/booster-6.12.8-arch1-1.img"}) {
			t.Fatalf("booster dry-run = %+v (err=%v)", resBoost, err)
		}

		fhUnraid := sys.NewFakeHost()
		fhUnraid.AddFile("/etc/unraid-version", "version=\"7.0.0\"\n")
		fhUnraid.LookPaths["dracut"] = "/usr/bin/dracut"
		resUnraid, err := RefreshInitramfs(fhUnraid)
		if err != nil || resUnraid.Tool != "" || len(resUnraid.Commands) != 0 {
			t.Fatalf("Unraid must skip RefreshInitramfs, got %+v (err=%v)", resUnraid, err)
		}
	})
}

func TestBoosterEarlyKMS_StripBackupRestoreAndExclusions(t *testing.T) {
	t.Run("inline_and_yaml_list_mixed_and_restore", func(t *testing.T) {
		fh := sys.NewFakeHost()
		orig := strings.Join([]string{
			"compression: zstd",
			"modules_force_load: btrfs,nvidia,nvidia_modeset,nvidia_uvm,nvidia_drm,nvidia_vgpu_vfio # keep btrfs",
			"modules:",
			"  - vfio_pci",
			"  - nvidia-drm",
			"  - -nvidia",
			"universal: false",
			"",
		}, "\n")
		fh.AddFile("/etc/booster.yaml", orig)

		scan0 := ScanEarlyKMS(fh)
		if !scan0.HasEarlyKMS || len(scan0.Entries) != 2 {
			t.Fatalf("expected 2 booster entries before strip, got %+v", scan0.Entries)
		}

		res1, err := EnsureInitramfsOmitNVIDIA(fh)
		if err != nil {
			t.Fatalf("EnsureInitramfsOmitNVIDIA #1: %v", err)
		}
		if !reflect.DeepEqual(res1.Changed, []string{"/etc/booster.yaml"}) || len(res1.Backups) != 1 {
			t.Fatalf("unexpected res1 = %+v", res1)
		}

		gotBytes, err := fh.ReadFile("/etc/booster.yaml")
		if err != nil {
			t.Fatalf("read stripped /etc/booster.yaml: %v", err)
		}
		got := string(gotBytes)
		if !strings.Contains(got, "modules_force_load: btrfs # keep btrfs\n") {
			t.Fatalf("expected btrfs + comment preserved in inline form, got:\n%s", got)
		}
		if !strings.Contains(got, "modules:\n  - vfio_pci\n"+initramfsCommentPrefix+"  - nvidia-drm\n  - -nvidia\n") {
			t.Fatalf("expected YAML list to comment nvidia-drm while keeping vfio_pci and -nvidia exclusion, got:\n%s", got)
		}

		if scan1 := ScanEarlyKMS(fh); scan1.HasEarlyKMS {
			t.Fatalf("expected clean scan after stripping /etc/booster.yaml, got %+v", scan1)
		}

		// Idempotent second call.
		res2, err := EnsureInitramfsOmitNVIDIA(fh)
		if err != nil || len(res2.Changed) != 0 || len(res2.Backups) != 0 {
			t.Fatalf("expected idempotent second call, got res=%+v err=%v", res2, err)
		}

		// Restore byte-for-byte on uninstall.
		remRes, err := RemoveInitramfsOmitNVIDIA(fh)
		if err != nil {
			t.Fatalf("RemoveInitramfsOmitNVIDIA: %v", err)
		}
		if !reflect.DeepEqual(remRes.Changed, []string{"/etc/booster.yaml"}) {
			t.Fatalf("expected /etc/booster.yaml restored, got %+v", remRes)
		}
		restored, _ := fh.ReadFile("/etc/booster.yaml")
		if string(restored) != orig {
			t.Fatalf("restored /etc/booster.yaml mismatch:\ngot:\n%q\nwant:\n%q", string(restored), orig)
		}
	})

	t.Run("nvidia_only_inline_and_block_comment_headers_and_brackets", func(t *testing.T) {
		src := strings.Join([]string{
			"compression: zstd",
			"modules_force_load: [nvidia, nvidia_drm]",
			"modules:",
			"  - nvidia",
			"  - nvidia_uvm",
			"extra_files: busybox",
			"",
		}, "\n")
		got, changed := stripNvidiaFromBooster(src)
		if !changed {
			t.Fatalf("expected changed=true")
		}
		want := strings.Join([]string{
			"compression: zstd",
			initramfsCommentPrefix + "modules_force_load: [nvidia, nvidia_drm]",
			initramfsCommentPrefix + "modules:",
			initramfsCommentPrefix + "  - nvidia",
			initramfsCommentPrefix + "  - nvidia_uvm",
			"extra_files: busybox",
			"",
		}, "\n")
		if got != want {
			t.Fatalf("stripNvidiaFromBooster mismatch:\ngot:\n%q\nwant:\n%q", got, want)
		}

		// Exclusion-only directive (-nvidia) must remain untouched.
		excl := "modules: -nvidia,btrfs\n"
		if out, ch := stripNvidiaFromBooster(excl); ch || out != excl {
			t.Fatalf("expected exclusion-only booster config unchanged, got ch=%v out=%q", ch, out)
		}
	})
}

func TestBoosterInitramfs_PkgbaseRegenerateAndImageScan(t *testing.T) {
	ctx := context.Background()

	t.Run("regenerate_images_preferred_when_kernels_nil", func(t *testing.T) {
		fh := sys.NewFakeHost()
		fh.LookPaths["booster"] = "/usr/bin/booster"
		fh.AddFile("/usr/lib/booster/regenerate_images", "#!/bin/sh\n")
		fh.AddFile("/lib/modules/6.12.8-2-cachyos/pkgbase", "linux-cachyos\n")
		var ran []string
		fh.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			ran = append(ran, strings.TrimSpace(name+" "+strings.Join(args, " ")))
			return sys.ExecResult{}, nil
		}

		res, err := RefreshInitramfsForKernels(ctx, fh, nil, false)
		if err != nil {
			t.Fatalf("RefreshInitramfsForKernels(nil): %v", err)
		}
		if res.Tool != "booster" || !reflect.DeepEqual(ran, []string{"/usr/lib/booster/regenerate_images"}) {
			t.Fatalf("ran=%v tool=%q, want [/usr/lib/booster/regenerate_images]", ran, res.Tool)
		}

		// Explicit kernel list still uses booster build with pkgbase target.
		ran = nil
		res2, err := RefreshInitramfsForKernels(ctx, fh, []string{"6.12.8-2-cachyos"}, false)
		if err != nil {
			t.Fatalf("RefreshInitramfsForKernels(explicit): %v", err)
		}
		wantExplicit := []string{"booster build --force --kernel-version 6.12.8-2-cachyos /boot/booster-linux-cachyos.img"}
		if res2.Tool != "booster" || !reflect.DeepEqual(ran, wantExplicit) {
			t.Fatalf("explicit ran=%v tool=%q, want %v", ran, res2.Tool, wantExplicit)
		}
	})

	t.Run("nil_kernels_without_regenerate_images_iterates_installed_pkgbase", func(t *testing.T) {
		fh := sys.NewFakeHost()
		fh.LookPaths["booster"] = "/usr/bin/booster"
		fh.AddFile("/lib/modules/6.12.8-arch1-1/pkgbase", "linux\n")
		fh.AddFile("/lib/modules/6.6.65-1-lts/pkgbase", "linux-lts\n")
		fh.AddFile("/boot/booster-linux.img", "OLD-IMG")
		fh.AddFile("/boot/booster-linux-lts.img", "OLD-LTS")
		var ran []string
		fh.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			ran = append(ran, strings.TrimSpace(name+" "+strings.Join(args, " ")))
			return sys.ExecResult{}, nil
		}

		res, err := RefreshInitramfsForKernels(ctx, fh, nil, false)
		if err != nil {
			t.Fatalf("RefreshInitramfsForKernels: %v", err)
		}
		want := []string{
			"booster build --force --kernel-version 6.12.8-arch1-1 /boot/booster-linux.img",
			"booster build --force --kernel-version 6.6.65-1-lts /boot/booster-linux-lts.img",
		}
		if res.Tool != "booster" || !reflect.DeepEqual(ran, want) {
			t.Fatalf("ran=%v tool=%q, want %v", ran, res.Tool, want)
		}
	})

	t.Run("candidate_images_and_scan_detect_booster_pkgbase_and_kver_images", func(t *testing.T) {
		fh := sys.NewFakeHost()
		fh.Kernel = "6.12.8-2-cachyos"
		fh.AddFile("/lib/modules/6.12.8-2-cachyos/pkgbase", "linux-cachyos\n")
		fh.AddFile("/boot/booster-linux-cachyos.img", "FAKE-BOOSTER-PKGBASE")
		fh.AddFile("/boot/booster-6.12.8-2-cachyos.img", "FAKE-BOOSTER-KVER")
		fh.LookPaths["booster"] = "/usr/bin/booster"
		fh.ExecHandler = func(name string, args []string) (sys.ExecResult, error) {
			if name == "booster" && len(args) == 2 && args[0] == "ls" {
				if strings.HasSuffix(args[1], "booster-linux-cachyos.img") {
					return sys.ExecResult{Stdout: "usr/lib/modules/nvidia.ko.zst\nusr/lib/modules/nvidia_drm.ko.zst\n"}, nil
				}
				return sys.ExecResult{Stdout: "usr/lib/modules/btrfs.ko.zst\n"}, nil
			}
			return sys.ExecResult{}, nil
		}

		cands := candidateInitramfsImages(fh, fh.Kernel)
		if !reflect.DeepEqual(cands, []string{"/boot/booster-6.12.8-2-cachyos.img", "/boot/booster-linux-cachyos.img"}) {
			t.Fatalf("candidateInitramfsImages = %v", cands)
		}

		scan := ScanEarlyKMS(fh)
		if !scan.HasEarlyKMS || len(scan.ImageEntries) != 1 || scan.ImageEntries[0].Path != "/boot/booster-linux-cachyos.img" {
			t.Fatalf("expected booster-linux-cachyos.img detected by ScanEarlyKMS, got %+v", scan.ImageEntries)
		}
		if !reflect.DeepEqual(scan.ImageEntries[0].Modules, []string{"nvidia", "nvidia_drm"}) {
			t.Fatalf("unexpected booster image modules: %v", scan.ImageEntries[0].Modules)
		}
	})
}
