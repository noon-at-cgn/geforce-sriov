#!/bin/sh
# SPDX-License-Identifier: MIT
# Public repository hygiene check: rejects private environment paths, lab addresses,
# disallowed prose words, and typographic dashes in tracked repository files.
set -u
here=$(CDPATH='' cd -- "$(dirname -- "$0")" && pwd)
root=$(CDPATH='' cd -- "$here/../.." && pwd)
cd "$root" || exit 2
command -v python3 >/dev/null 2>&1 || { echo "docs hygiene: python3 not found" >&2; exit 2; }
if ! git rev-parse --is-inside-work-tree >/dev/null 2>&1; then
	echo "docs hygiene: skipped, $root is not a git checkout"
	exit 0
fi
exec python3 - <<'PY'
import glob, os, re, subprocess, sys

# Encoded patterns avoid repeating restricted strings verbatim in tracked test source.
FORBIDDEN = [
    ("private home path", re.compile(r"\x2fhome\x2fnathan", re.I)),
    ("local mount path", re.compile(r"\x2fssd\x2f", re.I)),
    ("lab subnet address", re.compile(r"10\x2e0\x2e0\x2e")),
    ("private org name", re.compile(r"\x63gn-labs", re.I)),
    ("separate product name", re.compile(r"\b\x76fdd\b", re.I)),
    ("restricted term", re.compile(r"\b(?:\x70ayload|\x73ecret|\x70oison|\x74amper|\x69nject)\w*\b", re.I)),
]

DASH_RE = re.compile("[\u2013\u2014]")

names = subprocess.run(["git", "ls-files", "-z"], check=True, capture_output=True).stdout.decode().split("\0")
bad = []
checked = 0
for path in names:
    if not path or not os.path.isfile(path):
        continue
    try:
        with open(path, "rb") as fh:
            raw = fh.read()
        if b"\x00" in raw:
            continue
        text = raw.decode("utf-8")
    except (OSError, UnicodeDecodeError):
        continue
    checked += 1
    for lineno, line in enumerate(text.splitlines(), 1):
        for label, pat in FORBIDDEN:
            if pat.search(line):
                bad.append("%s:%d: %s" % (path, lineno, label))

doc_pages = ["README.md", "CHANGELOG.md"] + sorted(glob.glob("docs/*.md"))
for path in doc_pages:
    if not os.path.isfile(path):
        continue
    with open(path, encoding="utf-8") as fh:
        for lineno, line in enumerate(fh, 1):
            if DASH_RE.search(line):
                bad.append("%s:%d: typographic dash (use hyphen or punctuation)" % (path, lineno))

if bad:
    print("\n".join(bad), file=sys.stderr)
    print("docs hygiene: %d issue(s) across %d tracked files" % (len(bad), checked), file=sys.stderr)
    sys.exit(1)
print("docs hygiene: %d tracked files clean" % checked)
PY
