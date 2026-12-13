#!/bin/sh
# SPDX-License-Identifier: MIT
# Docs contents check: a long page (docs/*.md with more than 4 second-level
# sections or more than 150 lines) must have a "## Contents" section as its first second-level
# section, and the entries of its list must be the page's other "##" headings, in order, each
# linked to that heading's anchor (GitHub's slug rules). A short page needs none, and one that
# has one is held to the same match.
# Designed to detect: a long page without a contents list, or a section that was added, renamed,
# moved or removed while the list still names the old one.
set -u
here=$(CDPATH='' cd -- "$(dirname -- "$0")" && pwd)
root=$(CDPATH='' cd -- "$here/../.." && pwd)
cd "$root" || exit 2
command -v python3 >/dev/null 2>&1 || { echo "docs contents: python3 not found" >&2; exit 2; }
exec python3 - <<'PY'
import glob, os, re, sys

pages = sorted(glob.glob("docs/*.md"))
pages = [p for p in pages if os.path.isfile(p)]
MAX_SECTIONS, MAX_LINES = 4, 150

fence = re.compile(r"^\s*(```|~~~)")
heading = re.compile(r"^(#{1,6})\s+(.*?)\s*#*\s*$")
anchor_tag = re.compile(r"""<a\s+(?:id|name)\s*=\s*["']([^"']+)["']""", re.I)
entry = re.compile(r"^- \[((?:[^\]\\]|\\.)*)\]\(#([^)\s]+)\)\s*$")


def plain(text):
    text = anchor_tag.sub("", text)
    text = re.sub(r"<[^>]+>", "", text)
    text = re.sub(r"!?\[([^\]]*)\]\([^)]*\)", r"\1", text)
    text = text.replace("`", "").replace("**", "").replace("__", "")
    text = re.sub(r"(?<![\w*])\*|\*(?![\w*])", "", text)
    return text.strip()


def slug(text):
    s = re.sub(r"[^\w\- ]", "", plain(text).lower())
    return s.replace(" ", "-")


bad, checked = [], 0
for page in pages:
    lines = open(page, encoding="utf-8").read().splitlines()
    seen, sections, infence = {}, [], False
    for i, line in enumerate(lines):
        if fence.match(line):
            infence = not infence
            continue
        if infence:
            continue
        m = heading.match(line)
        if not m:
            continue
        s = slug(m.group(2))
        n = seen.get(s, 0)
        seen[s] = n + 1
        if len(m.group(1)) == 2:
            sections.append((i, plain(m.group(2)), s if n == 0 else "%s-%d" % (s, n)))
    has = bool(sections) and sections[0][1] == "Contents"
    others = sections[1:] if has else sections
    long_page = len(others) > MAX_SECTIONS or len(lines) > MAX_LINES
    if not has:
        if long_page:
            bad.append("%s: %d sections and %d lines, and no '## Contents' as its first section" % (page, len(others), len(lines)))
        elif any(t == "Contents" for _, t, _ in sections):
            bad.append("%s: '## Contents' is not the first second-level section" % page)
        continue
    checked += 1
    end = sections[1][0] if len(sections) > 1 else len(lines)
    listed, infence = [], False
    for line in lines[sections[0][0] + 1:end]:
        if fence.match(line):
            infence = not infence
        if infence:
            continue
        m = entry.match(line)
        if m:
            listed.append((plain(m.group(1)), m.group(2)))
    want = [(t, s) for _, t, s in others]
    if listed != want:
        got, exp = [a for _, a in listed], [s for _, s in want]
        for s in exp:
            if s not in got:
                bad.append("%s: Contents lacks the section '#%s'" % (page, s))
        for s in got:
            if s not in exp:
                bad.append("%s: Contents lists '#%s', which is not a section of the page" % (page, s))
        if sorted(got) == sorted(exp) and got != exp:
            bad.append("%s: Contents lists the sections in another order than the page" % page)
        if got == exp:
            for (lt, _), (wt, ws) in zip(listed, want):
                if lt != wt:
                    bad.append("%s: Contents names '#%s' as '%s', the heading is '%s'" % (page, ws, lt, wt))

if bad:
    print("docs contents: %d problem(s):" % len(bad), file=sys.stderr)
    for b in bad:
        print("  " + b, file=sys.stderr)
    sys.exit(1)
print("docs contents: %d pages checked, every long page has a Contents that matches its sections" % checked)
PY
