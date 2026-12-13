// SPDX-License-Identifier: MIT

package elfpatch

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/noon-at-cgn/geforce-sriov/internal/devices"
)

func sha256HexBytes(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func loadRegularFile(path string) ([]byte, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if !info.Mode().IsRegular() || info.Size() <= 0 {
		return nil, fmt.Errorf("%s: not a nonempty regular input file", path)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if len(data) == 0 {
		return nil, fmt.Errorf("%s: not a nonempty regular input file", path)
	}
	return data, nil
}

// writeNewOutput creates a brand-new file exclusively (O_CREAT|O_EXCL, mode 0644),
// writes all bytes, fsyncs the file and parent directory, and removes the file on
// any write/sync failure. Refuses to overwrite existing files or symlinks.
func writeNewOutput(path string, data []byte) error {
	if path == "" {
		return fmt.Errorf("output: empty path")
	}
	base := filepath.Base(path)
	if base == "" || base == "." || base == ".." || strings.HasSuffix(path, "/") {
		return fmt.Errorf("%s: does not name a file (empty, '.' or '..' final component)", path)
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			return fmt.Errorf("%s: already exists; refusing to replace an existing file or symlink", path)
		}
		return fmt.Errorf("%s: cannot create: %w", path, err)
	}
	cleanup := func() {
		_ = f.Close()
		_ = os.Remove(path)
	}
	if _, err := f.Write(data); err != nil {
		cleanup()
		return fmt.Errorf("%s: write failed: %w", path, err)
	}
	if err := f.Sync(); err != nil {
		cleanup()
		return fmt.Errorf("%s: fsync failed: %w", path, err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(path)
		return fmt.Errorf("%s: close failed: %w", path, err)
	}
	if dir, err := os.Open(filepath.Dir(path)); err == nil {
		err = dir.Sync()
		_ = dir.Close()
		if err != nil && !errors.Is(err, syscall.EINVAL) && !errors.Is(err, syscall.ENOTSUP) && !errors.Is(err, syscall.EOPNOTSUPP) {
			return fmt.Errorf("%s: directory fsync failed: %w", path, err)
		}
	}
	return nil
}

func printPatchUsage(w io.Writer) {
	io.WriteString(w, "Usage: geforce-sriov patch inspect INPUT\n"+
		"       geforce-sriov patch apply INPUT NEWOUTPUT\n"+
		"       geforce-sriov patch revert PATCHED STOCK NEWOUTPUT\n"+
		"       geforce-sriov patch ada list|inspect INPUT [--row NAME]|apply INPUT NEWOUTPUT [--row NAME]\n"+
		"       geforce-sriov patch p2p list|inspect INPUT [--mode on|cross]|apply INPUT NEWOUTPUT [--mode on|cross]\n"+
		"       geforce-sriov patch abi-check --core CORE.ko --module MOD.ko [--module MOD2.ko ...] [--kernel-symvers Module.symvers] [--vermagic STRING] [--vermagic-only]\n")
}

func printAdaReport(w io.Writer, site *PatchSite, inputHash, outputHash string) {
	patchedInt := 0
	if site.Patched {
		patchedInt = 1
	}
	fmt.Fprintf(w, "revision=%s\npatched=%d\ninput_sha256=%s\noutput_sha256=%s\nfile_offset=0x%x\n",
		site.Name, patchedInt, inputHash, outputHash, site.FileOffset)
	if site.Function != "" {
		fmt.Fprintf(w, "function=%s\nfunction_offset=0x%x\n", site.Function, site.funcOffset)
	}
}

func runABICheckCLI(args []string, stdout, stderr io.Writer) int {
	var opts abiCheckOpts
	for i := 0; i < len(args); i++ {
		opt := args[i]
		if opt == "--vermagic-only" {
			opts.vermagicOnly = true
			continue
		}
		i++
		if i >= len(args) || args[i] == "" {
			io.WriteString(stderr, "Usage: geforce-sriov patch abi-check --core CORE.ko --module MOD.ko [--module MOD2.ko ...] [--kernel-symvers Module.symvers] [--vermagic STRING] [--vermagic-only]\n")
			return 2
		}
		switch opt {
		case "--core":
			if opts.corePath != "" {
				return 2
			}
			opts.corePath = args[i]
		case "--module":
			opts.modules = append(opts.modules, args[i])
		case "--kernel-symvers":
			if opts.symversPath != "" {
				return 2
			}
			opts.symversPath = args[i]
		case "--vermagic":
			if opts.wantVermagic != "" {
				return 2
			}
			opts.wantVermagic = args[i]
		default:
			io.WriteString(stderr, "Usage: geforce-sriov patch abi-check --core CORE.ko --module MOD.ko [--module MOD2.ko ...] [--kernel-symvers Module.symvers] [--vermagic STRING] [--vermagic-only]\n")
			return 2
		}
	}
	if opts.corePath == "" || len(opts.modules) == 0 {
		io.WriteString(stderr, "Usage: geforce-sriov patch abi-check --core CORE.ko --module MOD.ko [--module MOD2.ko ...] [--kernel-symvers Module.symvers] [--vermagic STRING] [--vermagic-only]\n")
		return 2
	}
	rc, err := runABICheck(opts, stdout)
	if err != nil && rc != 0 && !strings.HasPrefix(err.Error(), "abi-check failed:") {
		fmt.Fprintf(stderr, "abi-check: %s\n", err)
	}
	return rc
}

func runAdaCLI(args []string, stdout, stderr io.Writer) int {
	if len(args) == 1 && args[0] == "list" {
		for _, r := range adaRevisions {
			fmt.Fprintf(stdout, "%s: %s\n", r.name, r.artifact)
		}
		return 0
	}
	if len(args) < 1 || (args[0] != "inspect" && args[0] != "apply") {
		printPatchUsage(stderr)
		return 2
	}
	isApply := args[0] == "apply"

	var rowName string
	var pos []string

	for i := 1; i < len(args); i++ {
		switch {
		case args[i] == "--row" && i+1 < len(args) && rowName == "":
			i++
			rowName = args[i]
		case strings.HasPrefix(args[i], "--"):
			printPatchUsage(stderr)
			return 2
		default:
			pos = append(pos, args[i])
		}
	}

	wantPos := 1
	if isApply {
		wantPos = 2
	}
	if len(pos) != wantPos {
		printPatchUsage(stderr)
		return 2
	}

	data, err := loadRegularFile(pos[0])
	if err != nil {
		fmt.Fprintf(stderr, "geforce-sriov-patch: %s\n", err)
		return 1
	}

	var rows []adaRevision
	if rowName != "" {
		found := false
		for _, r := range adaRevisions {
			if r.name == rowName {
				rows = []adaRevision{r}
				found = true
				break
			}
		}
		if !found {
			fmt.Fprintf(stderr, "geforce-sriov-patch: no revision named %s\n", rowName)
			return 3
		}
	} else {
		rows = adaRevisions[:adaChainCount]
	}

	site, err := admitAdaRows(rows, data, isApply)
	if err != nil {
		fmt.Fprintf(stderr, "geforce-sriov-patch: %s\n", err)
		return 3
	}

	inHash := sha256HexBytes(data)
	if !isApply {
		printAdaReport(stdout, site, inHash, inHash)
		return 0
	}

	var outData []byte
	var outHash string
	if site.Name == "plugin-gr-caps" {
		outData, outHash, err = PatchGrCaps(data)
		if err != nil {
			fmt.Fprintf(stderr, "geforce-sriov-patch: %s\n", err)
			return 3
		}
	} else {
		outData = append([]byte(nil), data...)
		if err := applySingleSiteEdit(outData, site); err != nil {
			fmt.Fprintf(stderr, "geforce-sriov-patch: %s\n", err)
			return 3
		}
		outHash = sha256HexBytes(outData)
	}
	site.Patched = true

	if err := writeNewOutput(pos[1], outData); err != nil {
		fmt.Fprintf(stderr, "geforce-sriov-patch: %s\n", err)
		return 1
	}
	printAdaReport(stdout, site, inHash, outHash)
	io.WriteString(stdout, "Created new output only; no installation or loading performed.\n")
	return 0
}

func runP2PCLI(args []string, stdout, stderr io.Writer) int {
	if len(args) == 1 && args[0] == "list" {
		for _, r := range adaRevisions {
			if strings.HasPrefix(r.name, "p2p-") {
				fmt.Fprintf(stdout, "%s: %s\n", r.name, r.artifact)
			}
		}
		return 0
	}
	if len(args) < 1 || (args[0] != "inspect" && args[0] != "apply") {
		printPatchUsage(stderr)
		return 2
	}
	isApply := args[0] == "apply"

	mode := P2POn
	modeSet := false
	var pos []string
	for i := 1; i < len(args); i++ {
		switch {
		case args[i] == "--mode" && i+1 < len(args) && !modeSet:
			i++
			mode = args[i]
			modeSet = true
		case strings.HasPrefix(args[i], "--mode=") && !modeSet:
			mode = strings.TrimPrefix(args[i], "--mode=")
			modeSet = true
		case strings.HasPrefix(args[i], "--"):
			printPatchUsage(stderr)
			return 2
		default:
			pos = append(pos, args[i])
		}
	}
	normMode, err := normalizeP2PPlan(mode)
	if err != nil || normMode == P2POff {
		fmt.Fprintf(stderr, "geforce-sriov-patch: --mode must be on or cross (got %q)\n", mode)
		return 2
	}
	wantPos := 1
	if isApply {
		wantPos = 2
	}
	if len(pos) != wantPos {
		printPatchUsage(stderr)
		return 2
	}

	data, err := loadRegularFile(pos[0])
	if err != nil {
		fmt.Fprintf(stderr, "geforce-sriov-patch: %s\n", err)
		return 1
	}
	inHash := sha256HexBytes(data)

	if !isApply {
		obj, err := openTextObj(data, true)
		if err != nil {
			fmt.Fprintf(stderr, "geforce-sriov-patch: %s\n", err)
			return 3
		}
		rows := P2PSameGenRows
		if normMode == P2PCross {
			rows = P2PCrossGenRows
		}
		fmt.Fprintf(stdout, "mode=%s\ninput_sha256=%s\n", normMode, inHash)
		for _, name := range rows {
			site, err := locateObjectRow(obj, name)
			if err != nil {
				if name == "p2p-vgx-bar1" && errors.Is(err, errNotFound) && hasR580StaticBar1WithoutVGX(obj) {
					fmt.Fprintf(stdout, "row=%s skipped=1 reason=not_present_on_early_r580\n", name)
					continue
				}
				fmt.Fprintf(stderr, "geforce-sriov-patch: row %s: %s\n", name, err)
				return 3
			}
			patchedInt := 0
			if site.Patched {
				patchedInt = 1
			}
			fmt.Fprintf(stdout, "row=%s patched=%d file_offset=0x%x width=%d function=%s\n",
				site.Name, patchedInt, site.FileOffset, site.Width, site.Function)
		}
		return 0
	}

	res, err := PatchObjectP2POnly(data, normMode)
	if err != nil {
		fmt.Fprintf(stderr, "geforce-sriov-patch: %s\n", err)
		return 3
	}
	if err := CompareText(data, res.Data, res.Sites); err != nil {
		fmt.Fprintf(stderr, "geforce-sriov-patch: %s\n", err)
		return 3
	}
	outHash := sha256HexBytes(res.Data)
	if err := writeNewOutput(pos[1], res.Data); err != nil {
		fmt.Fprintf(stderr, "geforce-sriov-patch: %s\n", err)
		return 1
	}
	fmt.Fprintf(stdout, "mode=%s\nsites=%d\ninput_sha256=%s\noutput_sha256=%s\n",
		normMode, len(res.Sites), inHash, outHash)
	io.WriteString(stdout, "Created new output only; no installation or loading performed.\n")
	return 0
}

// RunCLI executes the `geforce-sriov patch ...` CLI subcommands with exit code
// and output parity against the C geforce-sriov-patch tool:
//
//	0 = success, 1 = I/O or internal error, 2 = usage error, 3 = refusal/ABI failure.
func RunCLI(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		printPatchUsage(stderr)
		return 2
	}
	if len(args) == 1 && (args[0] == "--help" || args[0] == "-h") {
		printPatchUsage(stdout)
		return 0
	}
	if len(args) == 1 && args[0] == "--version" {
		fmt.Fprintf(stdout, "geforce-sriov-patch %s\n", devices.Version)
		return 0
	}

	switch args[0] {
	case "abi-check":
		return runABICheckCLI(args[1:], stdout, stderr)
	case "ada":
		return runAdaCLI(args[1:], stdout, stderr)
	case "p2p":
		return runP2PCLI(args[1:], stdout, stderr)
	case "inspect":
		if len(args) != 2 {
			printPatchUsage(stderr)
			return 2
		}
		data, err := loadRegularFile(args[1])
		if err != nil {
			fmt.Fprintf(stderr, "geforce-sriov-patch: %s\n", err)
			return 1
		}
		site, err := inspectScheduler(data)
		if err != nil {
			fmt.Fprintf(stderr, "geforce-sriov-patch: %s\n", err)
			return 3
		}
		h := sha256HexBytes(data)
		patchedInt := 0
		if site.Patched {
			patchedInt = 1
		}
		fmt.Fprintf(stdout, "revision=scheduler\npatched=%d\ninput_sha256=%s\noutput_sha256=%s\nfunction=%s\nfunction_offset=0x%x\nfile_offset=0x%x\n",
			patchedInt, h, h, site.Function, site.funcOffset, site.FileOffset)
		return 0

	case "apply":
		if len(args) != 3 {
			printPatchUsage(stderr)
			return 2
		}
		data, err := loadRegularFile(args[1])
		if err != nil {
			fmt.Fprintf(stderr, "geforce-sriov-patch: %s\n", err)
			return 1
		}
		site, err := inspectScheduler(data)
		if err != nil {
			fmt.Fprintf(stderr, "geforce-sriov-patch: %s\n", err)
			return 3
		}
		if site.Patched {
			fmt.Fprintf(stderr, "geforce-sriov-patch: anchor scheduler.state: already patched\n")
			return 3
		}
		inHash := sha256HexBytes(data)
		outData := append([]byte(nil), data...)
		if err := applySingleSiteEdit(outData, site); err != nil {
			fmt.Fprintf(stderr, "geforce-sriov-patch: %s\n", err)
			return 3
		}
		outHash := sha256HexBytes(outData)
		if err := writeNewOutput(args[2], outData); err != nil {
			fmt.Fprintf(stderr, "geforce-sriov-patch: %s\n", err)
			return 1
		}
		fmt.Fprintf(stdout, "revision=scheduler\npatched=1\ninput_sha256=%s\noutput_sha256=%s\nfunction=%s\nfunction_offset=0x%x\nfile_offset=0x%x\n",
			inHash, outHash, site.Function, site.funcOffset, site.FileOffset)
		io.WriteString(stdout, "Created new output only. Rebuild NVIDIA module separately; no installation or loading performed.\n")
		return 0

	case "revert":
		if len(args) != 4 {
			printPatchUsage(stderr)
			return 2
		}
		patched, err := loadRegularFile(args[1])
		if err != nil {
			fmt.Fprintf(stderr, "geforce-sriov-patch: %s\n", err)
			return 1
		}
		stock, err := loadRegularFile(args[2])
		if err != nil {
			fmt.Fprintf(stderr, "geforce-sriov-patch: %s\n", err)
			return 1
		}
		site, err := inspectScheduler(patched)
		if err != nil {
			fmt.Fprintf(stderr, "geforce-sriov-patch: %s\n", err)
			return 3
		}
		reverted, err := RevertScheduler(patched, stock)
		if err != nil {
			fmt.Fprintf(stderr, "geforce-sriov-patch: %s\n", err)
			return 3
		}
		if err := writeNewOutput(args[3], reverted); err != nil {
			fmt.Fprintf(stderr, "geforce-sriov-patch: %s\n", err)
			return 1
		}
		fmt.Fprintf(stdout, "revision=scheduler\npatched=0\ninput_sha256=%s\noutput_sha256=%s\nfunction=%s\nfunction_offset=0x%x\nfile_offset=0x%x\n",
			sha256HexBytes(patched), sha256HexBytes(reverted), site.Function, site.funcOffset, site.FileOffset)
		io.WriteString(stdout, "Created new output only. Rebuild NVIDIA module separately; no installation or loading performed.\n")
		return 0

	default:
		printPatchUsage(stderr)
		return 2
	}
}
