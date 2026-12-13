#!/bin/sh
# SPDX-License-Identifier: MIT
# guest-tools/linux/driver-file.sh on temp files: replace+verify, a second replace keeps the first
# original, revert restores the digest, a mismatch restores the original, a write the system refuses leaves the original and
# says so once, a put-back that fails says so once, status format, two files of one name in different folders each keep
# their own original, and the driver version comes from the user-space libcuda when no module is loaded.
set -u
here=$(CDPATH="" cd -- "$(dirname -- "$0")" && pwd)
tool=$here/../../guest-tools/linux/driver-file.sh
run() { /bin/sh "$tool" "$@"; }
t=$(mktemp -d)
trap 'rm -rf "$t"' EXIT INT TERM
export GS_DRIVER_VERSION=999.1 GS_STATE_DIR="$t/state"
fail=0
ok() { echo "ok   $1"; }
bad() { echo "FAIL $1"; fail=1; }
sum() { sha256sum "$1" | cut -d' ' -f1; }

mkdir -p "$t/drv" "$t/stub"
inst=$t/drv/libnvidia-test.so
printf 'original\n' >"$inst"
chmod 640 "$inst"
printf 'patched one\n' >"$t/p1"
printf 'patched two\n' >"$t/p2"
o=$(sum "$inst") p1=$(sum "$t/p1") p2=$(sum "$t/p2")
saved=$GS_STATE_DIR/999.1$inst

# 1. replace + verify, original saved with .sha256 under its installed path, mode kept, no temp left
run replace "$inst" "$t/p1" >/dev/null
if [ "$(sum "$inst")" = "$p1" ] && [ "$(sum "$saved")" = "$o" ] && [ "$(cut -d' ' -f1 <"$saved.sha256")" = "$o" ] &&
	[ "$(stat -c %a "$inst")" = 640 ] && [ "$(ls -A "$t/drv")" = libnvidia-test.so ]; then
	ok "replace installs the source, saves the original, keeps the mode"
else bad "replace installs the source, saves the original, keeps the mode"; fi

# status: replaced; saved lists the installed path
want="999.1 $inst replaced original=$o current=$p1"
if [ "$(run status)" = "$want" ] && [ "$(run saved)" = "$inst" ]; then ok "status replaced, saved lists the path"; else bad "status replaced, saved lists the path"; fi

# 2. second replace keeps the first original
run replace "$inst" "$t/p2" >/dev/null
if [ "$(sum "$inst")" = "$p2" ] && [ "$(sum "$saved")" = "$o" ]; then ok "second replace keeps the first original"
else bad "second replace keeps the first original"; fi

# 3. revert restores the digest
run revert "$inst" >/dev/null
if [ "$(sum "$inst")" = "$o" ] && [ "$(run status)" = "999.1 $inst original original=$o current=$o" ]; then ok "revert restores the original digest"
else bad "revert restores the original digest"; fi

# 4. mismatch: a mv that corrupts its target makes the verify fail; the original comes back (exit 1)
cat >"$t/stub/mv" <<'EOF'
#!/bin/sh
/bin/mv "$@" || exit 1
for last; do :; done
[ -f "$GS_CORRUPT_ONCE" ] && { rm -f "$GS_CORRUPT_ONCE"; printf x >>"$last"; }
exit 0
EOF
chmod +x "$t/stub/mv"
: >"$t/corrupt"
PATH=$t/stub:$PATH GS_CORRUPT_ONCE=$t/corrupt run replace "$inst" "$t/p1" >"$t/out" 2>&1
rc=$?
if [ "$rc" = 1 ] && [ "$(sum "$inst")" = "$o" ] && grep -q 'failed; its original was put back' "$t/out"; then ok "hash mismatch restores the original and exits 1"
else bad "hash mismatch restores the original and exits 1 (rc=$rc)"; fi

# 4b. The system refuses the write (an immutable file: chattr +i in the clone). The file never changed: one line
# says so, with no put-back attempted and no "restored" next to a "FAILED".
mkdir -p "$t/stub2"
cat >"$t/stub2/mv" <<'EOF'
#!/bin/sh
for last; do :; done
if [ -f "$GS_CORRUPT_ONCE" ]; then rm -f "$GS_CORRUPT_ONCE"; /bin/mv "$@" || exit 1; printf x >>"$last"; exit 0; fi
echo "mv: cannot move to '$last': Operation not permitted" >&2
exit 1
EOF
chmod +x "$t/stub2/mv"
PATH=$t/stub2:$PATH GS_CORRUPT_ONCE=$t/none run replace "$inst" "$t/p1" >"$t/out" 2>&1
rc=$?
if [ "$rc" = 1 ] && [ "$(sum "$inst")" = "$o" ] && grep -q 'failed; the file was not changed and still is the original' "$t/out" &&
	[ "$(grep -c '^driver-file:' "$t/out")" = 1 ] && ! grep -q -e 'put back' -e 'restored' -e 'FAILED' "$t/out" &&
	[ -z "$(find "$t/drv" -name '.*.gs-new.*')" ]; then ok "a refused write: the original stays, one line says so, exit 1"
else bad "a refused write: the original stays, one line says so, exit 1 (rc=$rc): $(cat "$t/out")"; fi

# 4c. the replace changed the file and the put-back is refused too: one line says the put-back failed and names revert.
: >"$t/corrupt"
PATH=$t/stub2:$PATH GS_CORRUPT_ONCE=$t/corrupt run replace "$inst" "$t/p1" >"$t/out" 2>&1
rc=$?
if [ "$rc" = 1 ] && [ "$(sum "$inst")" != "$o" ] && grep -q 'putting back its original from .* failed too; run: sh .* revert ' "$t/out" &&
	[ "$(grep -c '^driver-file:' "$t/out")" = 1 ] && ! grep -q 'was put back' "$t/out"; then ok "a failed put-back: one line says so and names revert, exit 1"
else bad "a failed put-back: one line says so and names revert, exit 1 (rc=$rc): $(cat "$t/out")"; fi
run revert "$inst" >/dev/null
if [ "$(sum "$inst")" = "$o" ]; then ok "revert after a failed put-back restores the original"; else bad "revert after a failed put-back restores the original"; fi

# revert with a damaged saved original fails
printf 'modified\n' >"$saved"
run revert "$inst" >/dev/null 2>&1
rc=$?
if [ "$rc" = 1 ]; then ok "damaged saved original: revert exits 1"; else bad "damaged saved original: revert exits 1 (rc=$rc)"; fi

# replace with a damaged saved original changes nothing
run replace "$inst" "$t/p1" >"$t/out" 2>&1
rc=$?
if [ "$rc" = 1 ] && [ "$(sum "$inst")" = "$o" ] && grep -q 'nothing was changed' "$t/out"; then ok "damaged saved original: replace stops and changes nothing"
else bad "damaged saved original: replace stops and changes nothing (rc=$rc)"; fi

# usage and missing input exit 2; missing file is reported
run bogus >/dev/null 2>&1; rc=$?
if [ "$rc" = 2 ]; then ok "usage exits 2"; else bad "usage exits 2"; fi
rm -f "$inst"
if [ "$(run status)" = "999.1 $inst missing original=$o current=-" ]; then ok "status missing"; else bad "status missing"; fi

# a file that already is the source: nothing to do, and it is never saved as the original
rm -rf "$GS_STATE_DIR"
cp "$t/p1" "$inst"
run replace "$inst" "$t/p1" >/dev/null
rc=$?
if [ "$rc" = 0 ] && [ ! -e "$saved" ]; then ok "a file that already is the source is not saved as the original"
else bad "a file that already is the source is not saved as the original (rc=$rc)"; fi

# two files of one name in different folders (64-bit and 32-bit library): each keeps its own original
rm -rf "$GS_STATE_DIR"
mkdir -p "$t/lib64" "$t/lib32"
printf 'sixty-four\n' >"$t/lib64/libx.so.1"
printf 'thirty-two\n' >"$t/lib32/libx.so.1"
o64=$(sum "$t/lib64/libx.so.1") o32=$(sum "$t/lib32/libx.so.1")
run replace "$t/lib64/libx.so.1" "$t/p1" >/dev/null && run replace "$t/lib32/libx.so.1" "$t/p2" >/dev/null
st=$(run status)
run revert "$t/lib32/libx.so.1" >/dev/null
r32=$(sum "$t/lib32/libx.so.1") c64=$(sum "$t/lib64/libx.so.1")
run revert "$t/lib64/libx.so.1" >/dev/null
if [ "$(echo "$st" | grep -c ' replaced ')" = 2 ] && [ "$(run saved | wc -l)" = 2 ] && [ "$r32" = "$o32" ] && [ "$c64" = "$p1" ] &&
	[ "$(sum "$t/lib64/libx.so.1")" = "$o64" ]; then ok "two files of one name keep separate originals; each reverts on its own"
else bad "two files of one name keep separate originals; each reverts on its own"; fi

# the version: the name of the real 64-bit libcuda the loader lists (libcuda.so.1 -> libcuda.so.580.159.03), so it is
# known after a kernel update that left no loadable module; no libcuda and no module: exit 2
mkdir -p "$t/ld" "$t/cuda"
printf 'cuda\n' >"$t/cuda/libcuda.so.580.159.03"
ln -s libcuda.so.580.159.03 "$t/cuda/libcuda.so.1"
printf '#!/bin/sh\nprintf "\\tlibcuda.so.1 (libc6) => /nowhere/libcuda.so.1\\n\\tlibcuda.so.1 (libc6,x86-64) => %s/cuda/libcuda.so.1\\n"\n' "$t" >"$t/ld/ldconfig"
chmod +x "$t/ld/ldconfig"
v=$(env -u GS_DRIVER_VERSION PATH="$t/ld:$PATH" /bin/sh "$tool" version 2>/dev/null)
if [ "$v" = 580.159.03 ]; then ok "the version is read from the 64-bit libcuda the loader lists"
else bad "the version is read from the 64-bit libcuda the loader lists (got '$v')"; fi
printf '#!/bin/sh\nexit 0\n' >"$t/ld/ldconfig"
printf '#!/bin/sh\nexit 9\n' >"$t/ld/nvidia-smi"
chmod +x "$t/ld/nvidia-smi"
env -u GS_DRIVER_VERSION GS_SYSMOD="$t/nosys" PATH="$t/ld:$PATH" /bin/sh "$tool" version >/dev/null 2>&1
rc=$?
if [ "$rc" = 2 ]; then ok "no libcuda, no module and no nvidia-smi answer: version exits 2"
else bad "no libcuda, no module and no nvidia-smi answer: version exits 2 (rc=$rc)"; fi

[ "$fail" = 0 ] || { echo "linux driver-file: FAILED"; exit 1; }
echo "linux driver-file: all passed"
