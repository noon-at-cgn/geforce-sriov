package activate

import (
	"fmt"
	"path/filepath"
	"sort"
	"strings"

	"github.com/noon-at-cgn/geforce-sriov/internal/devices"
	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
)

// TensorFP32StatePath is the runtime state file recording per-GPU Ampere/Ada
// 2x FP32-accumulate Tensor Core rate outcomes for `geforce-sriov status`.
//
// Format: one line per Ampere/Ada PF, sorted by PCI address:
//
//	<bdf>=active
//	<bdf>=skipped:<reason>
//	<bdf>=off
const TensorFP32StatePath = "/run/geforce-sriov/tensor-fp32.state"

// recordTensorFP32State atomically updates bdf's entry in TensorFP32StatePath
// while preserving entries for any other GPUs on the host.
func recordTensorFP32State(host sys.Host, bdf devices.BDF, state string) error {
	if host == nil || state == "" {
		return nil
	}
	p := rootRel(host, TensorFP32StatePath)
	entries := readTensorFP32StateMap(host, p)
	entries[bdf.String()] = state

	keys := make([]string, 0, len(entries))
	for k := range entries {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	var b strings.Builder
	for _, k := range keys {
		fmt.Fprintf(&b, "%s=%s\n", k, entries[k])
	}
	if err := host.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	return host.AtomicWriteFile(p, []byte(b.String()), 0o644)
}

// ReadTensorFP32State parses TensorFP32StatePath into a map of BDF -> state string.
func ReadTensorFP32State(host sys.Host) map[devices.BDF]string {
	out := make(map[devices.BDF]string)
	if host == nil {
		return out
	}
	raw := readTensorFP32StateMap(host, rootRel(host, TensorFP32StatePath))
	for k, v := range raw {
		if bdf, err := devices.ParseBDF(k); err == nil {
			out[bdf] = v
		}
	}
	return out
}

func readTensorFP32StateMap(host sys.Host, path string) map[string]string {
	entries := make(map[string]string)
	data, err := host.ReadFile(path)
	if err != nil {
		return entries
	}
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		if k != "" && v != "" {
			entries[k] = v
		}
	}
	return entries
}
