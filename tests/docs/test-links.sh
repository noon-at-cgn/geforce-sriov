#!/bin/sh
# SPDX-License-Identifier: MIT
# Docs link check: every relative link in the Markdown pages must point to a file that exists, and
# every #anchor must match a heading or an <a id> of the target page (GitHub's slug rules). The
# docs/PAGE.md#anchor references in the program's own messages (cmd/, internal/, scripts/,
# include/, and guest-tools/) are checked the same way.
# Designed to detect: a heading that was renamed or moved while a link, or a message printed by
# the program, still names the old anchor, so a user lands on the top of a page or on a 404.
set -u
here=$(CDPATH='' cd -- "$(dirname -- "$0")" && pwd)
root=$(CDPATH='' cd -- "$here/../.." && pwd)
cd "$root" || exit 2
command -v python3 >/dev/null 2>&1 || { echo "docs links: python3 not found" >&2; exit 2; }
exec python3 - "$root" <<'PY'
import glob, os, re, sys

root = sys.argv[1]
pages = ["README.md", "CHANGELOG.md"] + sorted(glob.glob("docs/*.md"))
pages = [p for p in pages if os.path.isfile(p)]

fence = re.compile(r"^\s*(```|~~~)")
heading = re.compile(r"^(#{1,6})\s+(.*?)\s*#*\s*$")
anchor_tag = re.compile(r"""<a\s+(?:id|name)\s*=\s*["']([^"']+)["']""", re.I)
link = re.compile(r"!?\[(?:[^\]\\]|\\.)*\]\(([^)\s]+)(?:\s+\"[^\"]*\")?\)")
code_span = re.compile(r"`[^`]*`")


def plain(text):
    text = anchor_tag.sub("", text)
    text = re.sub(r"<[^>]+>", "", text)
    text = re.sub(r"!?\[([^\]]*)\]\([^)]*\)", r"\1", text)
    text = text.replace("`", "").replace("**", "").replace("__", "")
    text = re.sub(r"(?<![\w*])\*|\*(?![\w*])", "", text)
    return text


def slug(text):
    s = plain(text).strip().lower()
    s = re.sub(r"[^\w\- ]", "", s)
    return s.replace(" ", "-")


def anchors_of(path):
    out, seen, infence = set(), {}, False
    for line in open(path, encoding="utf-8"):
        if fence.match(line):
            infence = not infence
            continue
        if infence:
            continue
        for m in anchor_tag.finditer(line):
            out.add(m.group(1))
        m = heading.match(line)
        if m:
            s = slug(m.group(2))
            n = seen.get(s, 0)
            seen[s] = n + 1
            out.add(s if n == 0 else "%s-%d" % (s, n))
    return out


cache = {}


def anchors(path):
    if path not in cache:
        cache[path] = anchors_of(path)
    return cache[path]


bad, count = [], 0


def check(src, where, target):
    global count
    if re.match(r"^[a-z][a-z0-9+.-]*:", target, re.I) or target.startswith("//"):
        return
    path, _, frag = target.partition("#")
    base = os.path.dirname(src) if path else None
    dest = src if not path else os.path.normpath(os.path.join(base, path))
    count += 1
    if not os.path.exists(dest):
        bad.append("%s:%s: %s: no such file" % (src, where, target))
        return
    if frag:
        if not dest.endswith(".md"):
            bad.append("%s:%s: %s: an anchor on a file that is not Markdown" % (src, where, target))
        elif frag not in anchors(dest):
            bad.append("%s:%s: %s: no heading or id %r in %s" % (src, where, target, frag, dest))


for page in pages:
    infence = False
    for n, line in enumerate(open(page, encoding="utf-8"), 1):
        if fence.match(line):
            infence = not infence
            continue
        if infence:
            continue
        for m in link.finditer(code_span.sub("", line)):
            check(page, n, m.group(1))

# docs/PAGE.md and docs/PAGE.md#anchor named in the program's own text.
ref = re.compile(r"\bdocs/([a-z0-9-]+\.md)(?:#([a-z0-9-]+))?")
sources = sorted(
    glob.glob("cmd/**/*.go", recursive=True)
    + glob.glob("internal/**/*.go", recursive=True)
    + glob.glob("scripts/*")
    + glob.glob("include/*.h")
    + glob.glob("guest-tools/**/*", recursive=True)
)
for path in sources:
    if not os.path.isfile(path):
        continue
    try:
        text = open(path, encoding="utf-8").read()
    except UnicodeDecodeError:
        continue
    for n, line in enumerate(text.split("\n"), 1):
        for m in ref.finditer(line):
            dest = os.path.relpath(os.path.join("docs", m.group(1)), os.path.dirname(path))
            check(path, n, dest + ("#" + m.group(2) if m.group(2) else ""))

if bad:
    print("\n".join(bad))
    print("docs links: %d problem(s) in %d link(s)" % (len(bad), count))
    sys.exit(1)
print("docs links: %d links in %d pages and the program text are all valid" % (count, len(pages)))
PY
