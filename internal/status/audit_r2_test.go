// SPDX-License-Identifier: MIT

package status

import (
	"context"
	"strings"
	"testing"

	"github.com/noon-at-cgn/geforce-sriov/internal/config"
	"github.com/noon-at-cgn/geforce-sriov/internal/sys"
)

func TestAuditR2_P1_1_IPv4WordBoundaryAndKernelSpacing(t *testing.T) {
	input := strings.Join([]string{
		"Failed to connect to server 192.0.2.1",
		"server=192.0.2.2",
		"nameserver 198.51.100.53",
		"ntp_server=172.16.5.9",
		"connected over 203.0.113.5",
		"resolver 198.51.100.9",
		"kernel:  6.12.11.1",
		"  kernel:            6.12.11.1",
		"driver:   580.126.20.1",
		"driver_version=32.0.16.214",
		"ver=1.2.3.4 v6.12.11.1 linux-6.12.11.1",
	}, "\n")

	got := Sanitize(input)

	for _, mustContain := range []string{
		"Failed to connect to server <ip>",
		"server=<ip>",
		"nameserver <ip>",
		"ntp_server=<ip>",
		"connected over <ip>",
		"resolver <ip>",
		"kernel:  6.12.11.1",
		"  kernel:            6.12.11.1",
		"driver:   580.126.20.1",
		"driver_version=32.0.16.214",
		"ver=1.2.3.4 v6.12.11.1 linux-6.12.11.1",
	} {
		if !strings.Contains(got, mustContain) {
			t.Errorf("Sanitize missing expected %q:\n%s", mustContain, got)
		}
	}

	for _, mustNotContain := range []string{
		"192.0.2.1",
		"192.0.2.2",
		"198.51.100.53",
		"172.16.5.9",
		"203.0.113.5",
		"198.51.100.9",
		"kernel:  <ip>",
		"  kernel:            <ip>",
	} {
		if strings.Contains(got, mustNotContain) {
			t.Errorf("Sanitize leaked or corrupted %q:\n%s", mustNotContain, got)
		}
	}
}

func TestAuditR2_P2_1_IPv6TrailingDoubleColonRedacted(t *testing.T) {
	input := strings.Join([]string{
		"route 2001:db8::/48 via fe80::1",
		"route 2001:db8:abcd::/48 dev eth0",
		"addr 2001:db8:: scope global",
		"tail 2001:db8::",
		"bracket [2001:db8::]",
		"loop ::1",
		"keep std::vector a::foo foo::dead 0000:03:00.0",
	}, "\n")

	got := Sanitize(input)

	for _, mustContain := range []string{
		"route <ipv6>/48 via <ipv6>",
		"route <ipv6>/48 dev eth0",
		"addr <ipv6> scope global",
		"tail <ipv6>",
		"bracket [<ipv6>]",
		"loop <ipv6>",
		"keep std::vector a::foo foo::dead 0000:03:00.0",
	} {
		if !strings.Contains(got, mustContain) {
			t.Errorf("Sanitize missing expected %q:\n%s", mustContain, got)
		}
	}

	for _, leaked := range []string{"2001:db8", "fe80::1"} {
		if strings.Contains(got, leaked) {
			t.Errorf("Sanitize leaked %q:\n%s", leaked, got)
		}
	}
}

func TestAuditR3_P2_1_IPv4EmbeddedIPv6Redaction(t *testing.T) {
	input := strings.Join([]string{
		"peer [::ffff:192.0.2.50]:8006",
		"mapped ::ffff:192.0.2.42",
		"mapped_upper ::FFFF:192.0.2.43",
		"translated ::ffff:0:192.0.2.44",
		"nat64 64:ff9b::198.51.100.77",
		"nat64_local 64:ff9b:1::198.51.100.78",
		"compat ::192.0.2.42",
		"full 0:0:0:0:0:ffff:203.0.113.9",
		"full_bracket [0:0:0:0:0:ffff:203.0.113.10]:8006",
		"full_2hex 00:00:00:00:00:ff:192.0.2.51",
		"cidr ::ffff:192.0.2.0/120",
		"full_cidr 0:0:0:0:0:ffff:203.0.113.0/120",
		"mac aa:bb:cc:dd:ee:ff",
		"pci 0000:03:00.0",
		"cpp std::vector a::foo foo::dead",
		"kernel:  6.12.11.1",
		"driver_version=32.0.16.2140",
	}, "\n")

	got := Sanitize(input)

	for _, mustContain := range []string{
		"peer [<ipv6>]:8006",
		"mapped <ipv6>",
		"mapped_upper <ipv6>",
		"translated <ipv6>",
		"nat64 <ipv6>",
		"nat64_local <ipv6>",
		"compat <ipv6>",
		"full <ipv6>",
		"full_bracket [<ipv6>]:8006",
		"full_2hex <ipv6>",
		"cidr <ipv6>/120",
		"full_cidr <ipv6>/120",
		"mac <mac>",
		"pci 0000:03:00.0",
		"cpp std::vector a::foo foo::dead",
		"kernel:  6.12.11.1",
		"driver_version=32.0.16.2140",
	} {
		if !strings.Contains(got, mustContain) {
			t.Errorf("Sanitize missing expected %q:\n%s", mustContain, got)
		}
	}

	for _, leaked := range []string{
		"192.0.2",
		".0.2.42",
		".0.2.43",
		".0.2.44",
		".0.2.50",
		".0.2.51",
		"198.51.100",
		".51.100.77",
		".51.100.78",
		"203.0.113",
		".0.113.9",
		".0.113.10",
		"64:ff9b",
		"::ffff",
		"::FFFF",
		"aa:bb:cc:dd:ee:ff",
	} {
		if strings.Contains(got, leaked) {
			t.Errorf("Sanitize leaked %q:\n%s", leaked, got)
		}
	}
}

type deadlineCaptureHost struct {
	*sys.FakeHost
	sawDeadline bool
}

func (d *deadlineCaptureHost) Run(ctx context.Context, name string, args ...string) (sys.ExecResult, error) {
	if name == "qm" {
		if _, ok := ctx.Deadline(); ok {
			d.sawDeadline = true
		}
		return sys.ExecResult{Stdout: "      VMID NAME STATUS MEM(MB) BOOTDISK(GB) PID\n"}, nil
	}
	return d.FakeHost.Run(ctx, name, args...)
}

func TestAuditR2_P2_2_CollectReportVMsAppliesTimeout(t *testing.T) {
	base := sys.NewFakeHost()
	base.LookPaths["qm"] = "/usr/sbin/qm"
	h := &deadlineCaptureHost{FakeHost: base}

	snap := collectReportVMs(context.Background(), h, config.Config{})
	if snap.listErr != nil {
		t.Fatalf("collectReportVMs unexpected error: %v", snap.listErr)
	}
	if !h.sawDeadline {
		t.Fatalf("expected collectReportVMs to pass a context with deadline to backend.ListVMs")
	}
}
