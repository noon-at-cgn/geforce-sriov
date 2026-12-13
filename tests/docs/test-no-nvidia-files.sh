#!/bin/sh
# SPDX-License-Identifier: MIT
# No file of NVIDIA's is in git or in the release tarball: tests/docs/test-no-nvidia-files.sh [TARBALL]
# The names checked: NVIDIA's driver packages (NVIDIA-Linux-*.run), its Windows guest driver (*_grid_win*.exe), its Linux
# guest packages (*.deb, *.rpm), its vGPU software download (NVIDIA-GRID-*.zip), extracted NVIDIA objects
# (nv-kernel.o_binary, vgpuConfig.xml), and any file over 20 MB. Without an
# argument the files of git are checked (a tree without git is skipped); with the release tarball its members are, and the
# guest tools ISO it carries must have the SHA-256 its guest-tools/iso.sha256 pins (the ISO built on a host, with the
# user's own NVIDIA drivers, is never made here).
# Designed to detect: an NVIDIA file committed or packed by mistake (for example a driver copied into the tree for a test),
# and a release whose guest tools ISO is not the pinned tools-only one.
set -u
here=$(CDPATH='' cd -- "$(dirname -- "$0")" && pwd)
root=$(CDPATH='' cd -- "$here/../.." && pwd)
command -v python3 >/dev/null 2>&1 || { echo "no-nvidia-files: python3 not found" >&2; exit 2; }
tarball=${1:-}
if [ -n "$tarball" ]; then
	case $tarball in /*) ;; *) tarball=$PWD/$tarball ;; esac
fi
cd "$root" || exit 2
if [ -z "$tarball" ] && ! git rev-parse --is-inside-work-tree >/dev/null 2>&1; then
	echo "no-nvidia-files: skipped, $root is not a git checkout"
	exit 0
fi
exec python3 - "$tarball" <<'PY'
import fnmatch, hashlib, os, subprocess, sys, tarfile

LIMIT = 20 * 1024 * 1024
PATTERNS = [
    "NVIDIA-Linux-*.run",
    "*_grid_win*.exe",
    "*.deb",
    "*.rpm",
    "NVIDIA-GRID-*.zip",
    "nv-kernel.o_binary",
    "vgpuConfig.xml",
]


def bad(members):
    """The (name, reason) of each member that must not be there; members are (path, size)."""
    out = []
    for path, size in members:
        base = path.rsplit("/", 1)[-1]
        for pat in PATTERNS:
            if fnmatch.fnmatchcase(base, pat):
                out.append((path, "an NVIDIA file name (%s)" % pat))
                break
        else:
            if size > LIMIT:
                out.append((path, "larger than 20 MB (%d bytes)" % size))
    return out


# The check itself first: each pattern and the size limit catch what they are for, and a file of ours passes.
probe = [("x/NVIDIA-Linux-x86_64-580.159.03-grid.run", 1), ("582.53_grid_win10_win11_dch_64bit_international.exe", 1),
         ("a/nvidia-linux-grid-580_580.159.03_amd64.deb", 1), ("b.rpm", 1),
         ("NVIDIA-GRID-Linux-KVM-580.159.01-580.159.03-582.53.zip", 1),
         ("kernel/nv-kernel.o_binary", 1), ("etc/vgpuConfig.xml", 1), ("big.bin", LIMIT + 1)]
if len(bad(probe)) != len(probe) or bad([("guest-tools/linux/install.sh", 100), ("docs/vms.md", LIMIT)]):
    print("no-nvidia-files: the check's own probe failed")
    sys.exit(1)

tarball = sys.argv[1]
problems = []
if tarball:
    with tarfile.open(tarball, "r:gz") as t:
        files = [m for m in t.getmembers() if m.isfile()]
        problems = bad([(m.name, m.size) for m in files])
        top = files[0].name.split("/", 1)[0] if files else ""
        version = top[len("geforce-sriov-"):]
        iso = "%s/geforce-sriov-guest-tools-%s.iso" % (top, version)
        names = {m.name for m in files}
        if iso not in names:
            problems.append((iso, "missing: the release carries the guest tools ISO"))
        else:
            pin = t.extractfile("%s/guest-tools/iso.sha256" % top).read().decode().strip()
            have = hashlib.sha256(t.extractfile(iso).read()).hexdigest()
            if have != pin:
                problems.append((iso, "SHA-256 %s, but guest-tools/iso.sha256 pins %s" % (have, pin)))
    what = tarball
else:
    names = subprocess.run(["git", "ls-files", "-z"], check=True, capture_output=True).stdout.decode().split("\0")
    problems = bad([(n, os.path.getsize(n)) for n in names if n and os.path.isfile(n)])
    what = "git ls-files"

for path, why in problems:
    print("no-nvidia-files: %s: %s" % (path, why))
if problems:
    print("no-nvidia-files: %d file(s) of %s must not be there" % (len(problems), what))
    sys.exit(1)
print("no-nvidia-files: %s holds no NVIDIA file" % what)
PY
