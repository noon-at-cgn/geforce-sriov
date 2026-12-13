#!/bin/sh
# SPDX-License-Identifier: MIT
# Run the jobs of .github/workflows/ci.yml on this host, in Docker, for one commit.
#
#   tests/ci-local.sh [<commit>] [job...]
#
# <commit> defaults to HEAD of the repository this script lives in. It is exported with
# git archive into a fresh temporary directory, so the working tree is never touched and
# an uncommitted change is never tested by mistake. Jobs: go hook shell units module dist
# (default: go hook shell units module, in that order). Exit status is 0 only if every job passed.
#
# Images (both labeled gs-local-ci=1, built once, reused):
#   gs-local-ci:ubuntu-go  ubuntu:24.04 (the runner of ci.yml) + Go 1.23, gcc, clang, shellcheck,
#                          dash, systemd, PowerShell 7.
#   gs-local-ci:kmod       debian:trixie + gcc + the Proxmox kernel headers of the RUNNING kernel
#                          (or, if that package is gone, the newest 7.0.x one; a notice says so).
# Nothing is installed on the host and no job loads a module or touches a PCI device.
# Remove the images with:  docker rmi gs-local-ci:ubuntu-go gs-local-ci:kmod
set -eu

here=$(cd "$(dirname "$0")/.." && pwd)
commit=HEAD
case "${1:-}" in ''|go|hook|shell|units|module|dist) ;; *) commit=$1; shift ;; esac
[ "$#" -gt 0 ] || set -- go hook shell units module

command -v docker >/dev/null || { echo "ci-local: docker is required" >&2; exit 2; }
sha=$(git -C "$here" rev-parse --short=12 "$commit^{commit}")
work=$(mktemp -d "${TMPDIR:-/tmp}/geforce-sriov-ci-$sha.XXXXXX")
trap 'rm -rf "$work"' EXIT INT TERM
mkdir "$work/src"
git -C "$here" archive "$commit" | tar -x -C "$work/src"
echo "ci-local: commit $sha exported to $work/src"

ubuntu_img=gs-local-ci:ubuntu-go
kmod_img=gs-local-ci:kmod
kver=$(uname -r)

build_ubuntu() {
	docker image inspect "$ubuntu_img" >/dev/null 2>&1 && return 0
	echo "ci-local: building $ubuntu_img"
	docker build --label gs-local-ci=1 -t "$ubuntu_img" - <<'EOF'
FROM golang:1.23-bookworm AS go-toolchain
FROM ubuntu:24.04
COPY --from=go-toolchain /usr/local/go /usr/local/go
ENV PATH="/usr/local/go/bin:${PATH}"
ENV DEBIAN_FRONTEND=noninteractive
# powershell: the runner image of GitHub has it, and the Windows guest-tools suites run the real .ps1 files under pwsh.
RUN apt-get update && apt-get install -y --no-install-recommends \
	build-essential clang shellcheck dash systemd kmod git patch python3 xorriso ca-certificates curl \
	&& curl -fsSL https://packages.microsoft.com/config/ubuntu/24.04/packages-microsoft-prod.deb -o /tmp/ms.deb \
	&& dpkg -i /tmp/ms.deb && rm /tmp/ms.deb && apt-get update && apt-get install -y --no-install-recommends powershell \
	&& rm -rf /var/lib/apt/lists/*
EOF
}

build_kmod() {
	docker image inspect "$kmod_img" >/dev/null 2>&1 && return 0
	echo "ci-local: building $kmod_img for $kver"
	docker build --label gs-local-ci=1 --build-arg KVER="$kver" -t "$kmod_img" - <<'EOF'
FROM debian:trixie
ARG KVER
ENV DEBIAN_FRONTEND=noninteractive
RUN apt-get update && apt-get install -y --no-install-recommends \
	build-essential make gcc bc flex bison libelf-dev libssl-dev kmod curl ca-certificates gnupg \
	&& curl -fsSL -o /usr/share/keyrings/proxmox-archive-keyring.gpg \
	   https://enterprise.proxmox.com/debian/proxmox-archive-keyring-trixie.gpg \
	&& echo "deb [signed-by=/usr/share/keyrings/proxmox-archive-keyring.gpg] http://download.proxmox.com/debian/pve trixie pve-no-subscription" \
	   > /etc/apt/sources.list.d/pve.list \
	&& apt-get update \
	&& if apt-get install -y --no-install-recommends "proxmox-headers-$KVER"; then \
	     echo "$KVER" > /headers-version; \
	   else \
	     pkg=$(apt-cache search --names-only '^proxmox-headers-7\.0\.[0-9]+-[0-9]+-pve$' | cut -d' ' -f1 | sort -V | tail -n1); \
	     echo "NOTICE: proxmox-headers-$KVER unavailable, using $pkg" >&2; \
	     apt-get install -y --no-install-recommends "$pkg" && echo "${pkg#proxmox-headers-}" > /headers-version; \
	   fi \
	&& rm -rf /var/lib/apt/lists/*
EOF
}

run_ubuntu() {
	docker run --rm --label gs-local-ci=1 --user "$(id -u):$(id -g)" \
		-e HOME=/tmp -e GOCACHE=/tmp/go-cache -e GOPATH=/tmp/gopath \
		--tmpfs /tmp:exec,mode=1777 \
		-v "$work/src:/src" -w /src "$ubuntu_img" sh -ec "$1"
}

job_go() {
	run_ubuntu '
RUNNER_TEMP=/tmp/rt; mkdir -p "$RUNNER_TEMP"
unformatted=$(gofmt -l .)
if [ -n "$unformatted" ]; then
	echo "Files not formatted with gofmt:"
	printf "%s\n" "$unformatted"
	exit 1
fi
CGO_ENABLED=0 go vet ./...
make all
go test -race -count=1 ./...
make install DESTDIR="$RUNNER_TEMP/stage" PREFIX=/usr
find "$RUNNER_TEMP/stage" -type f | sort
test -x "$RUNNER_TEMP/stage/usr/bin/geforce-sriov"
test -L "$RUNNER_TEMP/stage/usr/bin/gs"
test -L "$RUNNER_TEMP/stage/usr/bin/gsriov"
test -f "$RUNNER_TEMP/stage/usr/lib/geforce-sriov/libgeforce_sriov.so"
test -f "$RUNNER_TEMP/stage/usr/share/geforce-sriov/kernel/dkms.conf"
test -f "$RUNNER_TEMP/stage/usr/share/geforce-sriov/kernel-plm/dkms.conf"
test -f "$RUNNER_TEMP/stage/usr/share/geforce-sriov/include/gs_devices.h"
test -f "$RUNNER_TEMP/stage/usr/share/geforce-sriov/config.example"
test -f "$RUNNER_TEMP/stage/usr/share/geforce-sriov/guest-tools/iso.sha256"
test ! -e "$RUNNER_TEMP/stage/usr/share/geforce-sriov/guest-tools/.gitattributes"
"$RUNNER_TEMP/stage/usr/bin/geforce-sriov" --version
"$RUNNER_TEMP/stage/usr/bin/gs" --version
"$RUNNER_TEMP/stage/usr/bin/gsriov" --version
"$RUNNER_TEMP/stage/usr/bin/geforce-sriov" --help >/dev/null
"$RUNNER_TEMP/stage/usr/bin/geforce-sriov" devices --supported >/dev/null
make uninstall DESTDIR="$RUNNER_TEMP/stage" PREFIX=/usr
test ! -e "$RUNNER_TEMP/stage/usr/bin/geforce-sriov"
test ! -L "$RUNNER_TEMP/stage/usr/bin/gs"
test ! -L "$RUNNER_TEMP/stage/usr/bin/gsriov"
test ! -e "$RUNNER_TEMP/stage/usr/lib/geforce-sriov"
test ! -e "$RUNNER_TEMP/stage/usr/share/geforce-sriov"'
}

job_hook() {
	run_ubuntu '
for cc in gcc clang; do
	echo "== hook ($cc)"
	make CC="$cc" -C hook clean check
	readelf -d hook/libgeforce_sriov.so | grep -Eq "NEEDED.*\[libdl\.so\.2\]" || {
		echo "missing DT_NEEDED: libdl.so.2 in hook/libgeforce_sriov.so (required for glibc <= 2.33)" >&2
		exit 1
	}
	readelf -V hook/libgeforce_sriov.so | awk "
		/Name:[[:space:]]*GLIBC_/ {
			for (i = 1; i <= NF; i++) {
				if (\$i ~ /^GLIBC_/) {
					v = \$i; sub(/^GLIBC_/, \"\", v)
					if (v == \"PRIVATE\") { bad = 1; next }
					n = split(v, p, \".\")
					if ((p[1] + 0) > 2 || ((p[1] + 0) == 2 && (n >= 2 ? p[2] + 0 : 0) > 33)) {
						printf \"glibc ABI ceiling exceeded (max GLIBC_2.33): GLIBC_%s\\n\", v > \"/dev/stderr\"
						bad = 1
					}
				}
			}
		}
		END { exit bad }
	"
done
echo "== hook (gcc UBSan + ASan/UBSan harness)"
export UBSAN_OPTIONS=print_stacktrace=1
make CC=gcc -C hook clean check \
	CFLAGS="-O1 -g -fsanitize=undefined -fno-sanitize-recover=undefined -fno-omit-frame-pointer" \
	LDFLAGS="-fsanitize=undefined"
gcc -std=c11 -D_GNU_SOURCE -Wall -Wextra -Werror -Iinclude -Ihook/tests \
	-O1 -g -fsanitize=address,undefined -fno-sanitize-recover=undefined -fno-omit-frame-pointer \
	-o hook/build/run_hook_tests hook/tests/run_hook_tests.c
hook/build/run_hook_tests \
	"$PWD/hook/build/libgeforce_sriov_test.so" \
	"$PWD/hook/build/fake_driver.so" \
	"$PWD/hook/build/nvidia-vgpud" \
	"$PWD/hook/build/nvidia-vgpu-mgr"'
}

job_shell() {
	run_ubuntu '
shellcheck -x -S warning scripts/*.sh guest-tools/linux/*.sh tests/ci-local.sh tests/distro/*.sh tests/docs/*.sh
shellcheck -x -S warning -e SC2034,SC2115,SC2209 tests/guest-tools/*.sh
for f in scripts/*.sh guest-tools/linux/*.sh tests/ci-local.sh tests/distro/*.sh tests/docs/*.sh tests/guest-tools/*.sh; do
	dash -n "$f"
done
for t in tests/guest-tools/test-*.sh tests/docs/test-*.sh; do
	[ "$t" = "tests/guest-tools/test-linux-real-libraries.sh" ] && continue
	echo "=== $t ==="
	sh "$t"
done'
}

job_units() {
	run_ubuntu '
RUNNER_TEMP=/tmp/rt; mkdir -p "$RUNNER_TEMP/units"
make install DESTDIR="$RUNNER_TEMP/stage" PREFIX=/usr
stage="$RUNNER_TEMP/stage"
ver=$(sed -n "s/^VERSION := //p" Makefile)
render_unit() {
	sed \
		-e "s|@VERSION@|$ver|g" \
		-e "s|@BINDIR@|$stage/usr/bin|g" \
		-e "s|@HOOK@|$stage/usr/lib/geforce-sriov/libgeforce_sriov.so|g" \
		-e "s|@STATE@|/var/lib/geforce-sriov|g" \
		-e "s|@START_TIMEOUT@|900|g" \
		"$1" >"$2"
	! grep -q "@[A-Z_][A-Z_]*@" "$2"
}
for f in systemd/*.service.in systemd/*.path.in; do
	render_unit "$f" "$RUNNER_TEMP/units/$(basename "$f" .in)"
done
for f in systemd/*/*.conf.in; do
	rel=${f#systemd/}
	out="$RUNNER_TEMP/units/${rel%.in}"
	mkdir -p "$(dirname "$out")"
	render_unit "$f" "$out"
	svc=${rel%%.d/*}
	printf "[Unit]\nDescription=stub %s\n[Service]\nExecStart=/bin/true\n" "$svc" >"$RUNNER_TEMP/units/$svc"
done
mkdir -p "$RUNNER_TEMP/units/display-manager.service.d" "$RUNNER_TEMP/units/pve-guests.service.d"
render_unit systemd/geforce-sriov-display-manager.conf.in "$RUNNER_TEMP/units/display-manager.service.d/geforce-sriov.conf"
render_unit systemd/geforce-sriov-vm-autostart.conf.in "$RUNNER_TEMP/units/pve-guests.service.d/geforce-sriov.conf"
printf "[Unit]\nDescription=stub display-manager\n[Service]\nExecStart=/bin/true\n" >"$RUNNER_TEMP/units/display-manager.service"
printf "[Unit]\nDescription=stub pve-guests\n[Service]\nExecStart=/bin/true\n" >"$RUNNER_TEMP/units/pve-guests.service"
test -f "$RUNNER_TEMP/units/geforce-sriov-livepatch.service"
test -f "$RUNNER_TEMP/units/geforce-sriov-activate.service"
test -f "$RUNNER_TEMP/units/geforce-sriov-activate-finish.service"
test -f "$RUNNER_TEMP/units/geforce-sriov-retype.service"
test -f "$RUNNER_TEMP/units/geforce-sriov-retype.path"
test -f "$RUNNER_TEMP/units/nvidia-vgpud.service.d/geforce-sriov.conf"
test -f "$RUNNER_TEMP/units/nvidia-vgpu-mgr.service.d/geforce-sriov.conf"
test -f "$RUNNER_TEMP/units/nvidia-xid-logd.service.d/geforce-sriov.conf"
test -f "$RUNNER_TEMP/units/display-manager.service.d/geforce-sriov.conf"
test -f "$RUNNER_TEMP/units/pve-guests.service.d/geforce-sriov.conf"
systemd-analyze verify "$RUNNER_TEMP"/units/*.service "$RUNNER_TEMP"/units/*.path'
}

job_dist() {
	run_ubuntu '
RUNNER_TEMP=/tmp/rt; mkdir -p "$RUNNER_TEMP"
ver=$(sed -n "s/^VERSION := //p" Makefile)
make all iso
tarball="geforce-sriov-$ver.tar.gz"
rm -rf "$RUNNER_TEMP/dist-tree" "$RUNNER_TEMP/destdir"
mkdir -p "$RUNNER_TEMP/dist-tree/geforce-sriov-$ver"
cp -a . "$RUNNER_TEMP/dist-tree/geforce-sriov-$ver/"
rm -rf "$RUNNER_TEMP/dist-tree/geforce-sriov-$ver/dist"
tar -C "$RUNNER_TEMP/dist-tree" --sort=name --mtime=@0 --owner=0 --group=0 --numeric-owner \
	--mode=u+rw,go=rX -cf - "geforce-sriov-$ver" | gzip -n >"$RUNNER_TEMP/$tarball"
sh tests/docs/test-no-nvidia-files.sh "$RUNNER_TEMP/$tarball"
env PATH="/usr/bin:/bin" sh -ec "
	! command -v go
	make -C \"\$1\" install DESTDIR=\"\$2\"
" _ "$RUNNER_TEMP/dist-tree/geforce-sriov-$ver" "$RUNNER_TEMP/destdir"
"$RUNNER_TEMP/destdir/usr/local/bin/geforce-sriov" --version | grep -qF "$ver"
test -f "$RUNNER_TEMP/destdir/usr/local/lib/geforce-sriov/libgeforce_sriov.so"
test ! -e "$RUNNER_TEMP/destdir/usr/local/share/geforce-sriov/guest-tools/.gitattributes"'
}

job_module() {
	docker run --rm --label gs-local-ci=1 --user "$(id -u):$(id -g)" -e HOME=/tmp -v "$work/src:/src" -w /src "$kmod_img" sh -ec '
echo "kernel headers: $(cat /headers-version) (running kernel: '"$kver"')"
kdir=/usr/src/linux-headers-$(cat /headers-version)
test -d "$kdir"
make module KDIR="$kdir"
test -f kernel/geforce_sriov.ko
test -f kernel-plm/geforce_sriov_plm.ko'
}

status=0
results=
for j in "$@"; do
	case "$j" in
	go|hook|shell|units|dist) build_ubuntu ;;
	module) build_kmod ;;
	*) echo "ci-local: unknown job $j" >&2; exit 2 ;;
	esac
	echo "::: job $j"
	t0=$(date +%s)
	# Each job starts from a pristine export, as a fresh runner checkout would.
	rm -rf "$work/src"; mkdir "$work/src"; git -C "$here" archive "$commit" | tar -x -C "$work/src"
	"job_$j" && r=PASS || { r=FAIL; status=1; }
	results="$results
$r $j $(( $(date +%s) - t0 ))s"
done
echo "::: summary for $sha$results"
exit "$status"
