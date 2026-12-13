#!/bin/sh
# SPDX-License-Identifier: MIT
# guest-tools/linux/driver-files.sh with a stub pattern_apply.py and a stub ldconfig (the real driver-file.sh, temp
# files, a stub systemctl): a supported version applies and status shows replaced, an unsupported version stops and
# changes nothing, an already patched file is left alone, revert restores the originals; the libraries are every file
# the loader resolves (64-bit and 32-bit), OpenCL and the X driver may be absent, the X driver is patched also when
# libraries it loads are missing (a note names them), a file whose code is there but not as its rows expect stops every
# change (plan lists each such file), a file without the code of its rows is skipped with a warning while the others
# are patched, and a failed replace puts back every file the run replaced.
set -u
here=$(CDPATH="" cd -- "$(dirname -- "$0")" && pwd)
src=$here/../../guest-tools/linux
t=$(mktemp -d)
trap 'rm -rf "$t"' EXIT INT TERM
fail=0
ok() { echo "ok   $1"; }
bad() { echo "FAIL $1"; fail=1; }
sum() { sha256sum "$1" | cut -d' ' -f1; }

# The tool folder: the real scripts, with a stand-in for pattern_apply.py. Version 999.2 has no row; otherwise the
# stand-in appends PATCHED to each input file that lacks it.
mkdir -p "$t/tools/linux" "$t/bin" "$t/lib64" "$t/lib32"
cp "$src/driver-files.sh" "$src/driver-file.sh" "$t/tools/linux/"
cat >"$t/tools/linux/pattern_apply.py" <<'PY'
import shutil, sys
_, rows, ver, *files = sys.argv
if ver == "999.2":
    sys.exit(3)
for src, dst in zip(files[::2], files[1::2]):
    shutil.copyfile(src, dst)
    if not open(src, "rb").read().endswith(b"PATCHED\n"):
        open(dst, "ab").write(b"PATCHED\n")
PY
printf '%s\t999\t00\t0\t00\t01\t1\n' nvidia-gridd 'libcuda.so.*' 'libnvidia-opencl.so.*' nvidia_drv.so >"$t/tools/driver-rows.tsv"
cat >"$t/bin/systemctl" <<EOF2
#!/bin/sh
[ "\$1" = restart ] && echo "\$*" >>"$t/restarts"
exit 0
EOF2
# ldconfig -p as the loader prints it: the fixture $t/ldconfig.out
printf '#!/bin/sh\ncat "%s/ldconfig.out" 2>/dev/null\n' "$t" >"$t/bin/ldconfig"
chmod +x "$t/bin/systemctl" "$t/bin/ldconfig"
export PATH=$t/bin:$PATH GS_STATE_DIR=$t/state GS_GRIDD=$t/gridd GS_DRIVER_VERSION=999.1 GS_XMODDIRS=$t/xnone:$t/xnone2
# /bin/sh by path, as in test-linux-driver-file.sh: the stub mv below must replace mv, which a shell with a built-in mv
# (an agent's in-process `sh`) would never look up in PATH, so a bare `sh` could skip the failure this test simulates.
run() { /bin/sh "$t/tools/linux/driver-files.sh" "$@"; }
# ldconf <entry>...: the fixture lists libcrypto.so.3 and each "<soname> <abi> <dir>" entry
ldconf() {
	printf '7 libs found in cache `/etc/ld.so.cache'"'"'\n\tlibcrypto.so.3 (libc6,x86-64) => /usr/lib/x86_64-linux-gnu/libcrypto.so.3\n' >"$t/ldconfig.out"
	for e in "$@"; do
		set -- $e
		printf '\t%s (%s) => %s/%s\n' "$1" "$2" "$3" "$1" >>"$t/ldconfig.out"
	done
}
# lib <dir> <name> <content>: <dir>/<name>.so.999.1 and the loader's <name>.so.1 symlink to it
lib() { printf '%s\n' "$3" >"$1/$2.so.999.1"; ln -sf "$2.so.999.1" "$1/$2.so.1"; }
fresh() {
	rm -rf "$t/state"
	printf 'gridd\n' >"$t/gridd"
	lib "$t/lib64" libcuda cuda
}
fresh
ldconf "libcuda.so.1 libc6,x86-64 $t/lib64" "libcuda.so libc6,x86-64 $t/lib64"
og=$(sum "$t/gridd") oc=$(sum "$t/lib64/libcuda.so.999.1")

# supported version: both files patched (libcuda through the loader's libcuda.so.1 symlink, which stays), status shows
# replaced, service restarted; no OpenCL library is a note, not an error
msg=$(run apply 2>&1)
rc=$?
st=$(run status)
case $msg in *"libnvidia-opencl.so.1 is not installed"*) m=1 ;; *) m=0 ;; esac
if [ "$rc" = 0 ] && [ "$m" = 1 ] && [ "$(tail -n1 "$t/gridd")" = PATCHED ] && [ "$(tail -n1 "$t/lib64/libcuda.so.999.1")" = PATCHED ] &&
	[ -L "$t/lib64/libcuda.so.1" ] && [ "$(echo "$st" | grep -c ' replaced ')" = 2 ] && [ "$(wc -l <"$t/restarts")" = 1 ]; then
	ok "supported version applies through the loader's symlink, status shows replaced, service restarted"
else bad "supported version applies through the loader's symlink, status shows replaced, service restarted (rc=$rc)"; fi

# already applied: nothing changes, no restart
pg=$(sum "$t/gridd")
run apply >/dev/null 2>&1
if [ "$(sum "$t/gridd")" = "$pg" ] && [ "$(wc -l <"$t/restarts")" = 1 ]; then ok "already applied does nothing"
else bad "already applied does nothing"; fi

# revert: the originals come back, service restarted
run revert >/dev/null 2>&1
if [ "$(sum "$t/gridd")" = "$og" ] && [ "$(sum "$t/lib64/libcuda.so.999.1")" = "$oc" ] && [ "$(wc -l <"$t/restarts")" = 2 ]; then ok "revert restores the originals"
else bad "revert restores the originals"; fi

# unrecognized version: a warning, exit 0, nothing changed, nothing saved
rm -rf "$t/state"
msg=$(GS_DRIVER_VERSION=999.2 run apply 2>&1)
rc=$?
case $msg in *"warning:"*"this driver version is not recognized; the guest tools have nothing to apply"*) m=1 ;; *) m=0 ;; esac
if [ "$rc" = 0 ] && [ "$m" = 1 ] && [ "$(sum "$t/gridd")" = "$og" ] && [ ! -e "$t/state" ] && [ "$(wc -l <"$t/restarts")" = 2 ]; then ok "an unrecognized version warns, exits 0 and changes nothing"
else bad "an unrecognized version warns, exits 0 and changes nothing (rc=$rc)"; fi

# the 32-bit folder: libcuda and libnvidia-opencl of both ABIs are patched, each keeps its own original; a stale
# ldconfig entry whose file is gone is not a file the loader resolves
fresh
lib "$t/lib64" libnvidia-opencl ocl
lib "$t/lib32" libcuda cuda32
lib "$t/lib32" libnvidia-opencl ocl32
ldconf "libcuda.so.1 libc6,x86-64 $t/lib64" "libcuda.so.1 libc6 $t/lib32" "libcuda.so.1 libc6 $t/gone" \
	"libnvidia-opencl.so.1 libc6,x86-64 $t/lib64" "libnvidia-opencl.so.1 libc6 $t/lib32"
run apply >/dev/null 2>&1
rc=$?
n=0
for f in lib64/libcuda lib32/libcuda lib64/libnvidia-opencl lib32/libnvidia-opencl; do
	[ "$(tail -n1 "$t/$f.so.999.1")" = PATCHED ] && n=$((n + 1))
done
saved=$(run saved | wc -l)
run revert >/dev/null 2>&1
if [ "$rc" = 0 ] && [ "$n" = 4 ] && [ "$saved" = 5 ] && [ "$(cat "$t/lib32/libcuda.so.999.1")" = cuda32 ] &&
	[ "$(cat "$t/lib64/libcuda.so.999.1")" = cuda ] && [ "$(cat "$t/lib32/libnvidia-opencl.so.999.1")" = ocl32 ]; then
	ok "the 64-bit and the 32-bit libcuda and libnvidia-opencl are patched and reverted, each on its own"
else bad "the 64-bit and the 32-bit libcuda and libnvidia-opencl are patched and reverted, each on its own (rc=$rc n=$n saved=$saved)"; fi

# a failed replace (the 32-bit libcuda) puts back every file the run replaced (nvidia-gridd, the 64-bit libcuda): exit 1
fresh
cat >"$t/bin/mv" <<'EOF'
#!/bin/sh
for last; do :; done
[ "$last" = "$GS_FAIL_MV" ] && { : >"$GS_FAIL_HIT"; exit 1; }
exec /bin/mv "$@"
EOF
chmod +x "$t/bin/mv"
rm -f "$t/mv-hit"
msg=$(GS_FAIL_MV=$t/lib32/libcuda.so.999.1 GS_FAIL_HIT=$t/mv-hit run apply 2>&1)
rc=$?
rm -f "$t/bin/mv"
# The fault simulation itself: a run that never reached the stub tests nothing, and says so rather than blaming the tool.
if [ -e "$t/mv-hit" ]; then ok "the failure simulation reached the stub mv"
else bad "the failure simulation reached the stub mv (it was skipped: mv resolved to $(command -v mv))"; fi
case $msg in *"were put back, so nothing was changed"*) m=1 ;; *) m=0 ;; esac
if [ "$rc" = 1 ] && [ "$m" = 1 ] && [ "$(sum "$t/gridd")" = "$og" ] && [ "$(sum "$t/lib64/libcuda.so.999.1")" = "$oc" ] &&
	[ "$(cat "$t/lib32/libcuda.so.999.1")" = cuda32 ]; then ok "a failed replace puts back every file the run replaced and exits 1"
else bad "a failed replace puts back every file the run replaced and exits 1 (rc=$rc)"; fi

# libcuda that the loader does not have: exit 1 with a message, nothing changed (also nvidia-gridd, which is present)
fresh
ldconf
msg=$(run apply 2>&1)
rc=$?
case $msg in *"no installed file found for the driver-rows entry 'libcuda.so.*'"*) m=1 ;; *) m=0 ;; esac
if [ "$rc" = 1 ] && [ "$m" = 1 ] && [ "$(cat "$t/gridd")" = gridd ] && [ ! -e "$t/state" ]; then ok "a supported version without libcuda exits 1 and changes nothing"
else bad "a supported version without libcuda exits 1 and changes nothing (rc=$rc)"; fi
run plan >/dev/null 2>&1
[ $? = 1 ] && ok "plan exits 1 as well, so install.sh reports the failure" || bad "plan exits 1 as well, so install.sh reports the failure"

# the X driver module: found in the second X module dir and patched; absent (headless guest) is skipped with a note, no error
fresh
ldconf "libcuda.so.1 libc6,x86-64 $t/lib64"
mkdir -p "$t/x1" "$t/x2"
printf 'xdrv\n' >"$t/x2/nvidia_drv.so"
export GS_XMODDIRS=$t/x1:$t/x2
msg=$(run apply 2>&1)
rc=$?
if [ "$rc" = 0 ] && [ "$(tail -n1 "$t/x2/nvidia_drv.so")" = PATCHED ] && run status | grep -q 'nvidia_drv.so replaced '; then ok "the X module nvidia_drv.so is found in the X module dirs and patched"
else bad "the X module nvidia_drv.so is found in the X module dirs and patched (rc=$rc)"; fi
run revert >/dev/null 2>&1
[ "$(cat "$t/x2/nvidia_drv.so")" = xdrv ] && ok "the X module is restored by revert" || bad "the X module is restored by revert"

# libraries the X driver loads are missing (ldd says "not found"): it is patched like the others, and the note and the
# plan name the missing libraries
fresh
printf '#!/bin/sh\nprintf "\\tlibc.so.6 => /lib/libc.so.6\\n\\tlibcrypto.so.3 => not found\\n\\tlibfoo.so.1 => not found\\n"\n' >"$t/bin/ldd"
chmod +x "$t/bin/ldd"
plan=$(run plan 2>/dev/null)
msg=$(run apply 2>&1)
rc=$?
rm -f "$t/bin/ldd"
case $msg in *"the X driver $t/x2/nvidia_drv.so needs these libraries, which are not installed: libcrypto.so.3 libfoo.so.1; install them with your package manager"*) m=1 ;; *) m=0 ;; esac
if [ "$rc" = 0 ] && [ "$m" = 1 ] && [ "$(tail -n1 "$t/x2/nvidia_drv.so")" = PATCHED ] && [ "$(tail -n1 "$t/gridd")" = PATCHED ] &&
	printf '%s\n' "$plan" | grep -q "^needs	$t/x2/nvidia_drv.so	libcrypto.so.3 libfoo.so.1$"; then ok "missing X driver libraries: the X driver is patched and the note names them"
else bad "missing X driver libraries: the X driver is patched and the note names them (rc=$rc)"; fi
run revert >/dev/null 2>&1

# a file whose code is there but not as its rows expect (the stand-in refuses a file holding MISMATCH): plan lists it
# with the reason and exits 1, apply changes no file at all, also not the files that match
fresh
printf 'MISMATCH\n' >>"$t/x2/nvidia_drv.so"
cp "$t/tools/linux/pattern_apply.py" "$t/pattern_apply.keep"
cat >"$t/tools/linux/pattern_apply.py" <<'PY'
import shutil, sys
_, rows, ver, *files = sys.argv
for src, dst in zip(files[::2], files[1::2]):
    if b"MISMATCH" in open(src, "rb").read():
        print("refused: line 4: bytes at +16 are neither old nor new in every match", file=sys.stderr)
        sys.exit(2)
for src, dst in zip(files[::2], files[1::2]):
    shutil.copyfile(src, dst)
    open(dst, "ab").write(b"PATCHED\n")
PY
plan=$(run plan 2>/dev/null)
prc=$?
msg=$(run apply 2>&1)
rc=$?
cp "$t/pattern_apply.keep" "$t/tools/linux/pattern_apply.py"
case $msg in *"$t/x2/nvidia_drv.so: line 4: bytes at +16 are neither old nor new in every match"*"nothing was changed"*) m=1 ;; *) m=0 ;; esac
if [ "$prc" = 1 ] && [ "$rc" = 1 ] && [ "$m" = 1 ] && [ "$(sum "$t/gridd")" = "$og" ] && [ ! -e "$t/state" ] &&
	printf '%s\n' "$plan" | grep -q "^mismatch	$t/x2/nvidia_drv.so	line 4: bytes at +16 are neither old nor new in every match$" &&
	printf '%s\n' "$plan" | grep -q "^patch	$t/gridd$"; then ok "a file that does not match: plan lists it, apply changes nothing"
else bad "a file that does not match: plan lists it, apply changes nothing (plan rc=$prc, apply rc=$rc)"; fi
printf 'xdrv\n' >"$t/x2/nvidia_drv.so"

# a file without the code of its rows (the stand-in skips a file holding NOCODE, as pattern_apply.py does: a warning,
# no output file, exit 0): plan lists it as skipped with the reason, apply patches the other files and leaves it as it is
fresh
printf 'NOCODE\n' >>"$t/x2/nvidia_drv.so"
cat >"$t/tools/linux/pattern_apply.py" <<'PY'
import shutil, sys
_, rows, ver, *files = sys.argv
for src, dst in zip(files[::2], files[1::2]):
    if b"NOCODE" in open(src, "rb").read():
        print(f"warning: {src}: line 4: 0 matches, expected 1; skipping this file, it is left unchanged", file=sys.stderr)
        continue
    shutil.copyfile(src, dst)
    open(dst, "ab").write(b"PATCHED\n")
PY
plan=$(run plan 2>/dev/null)
prc=$?
msg=$(run apply 2>&1)
rc=$?
cp "$t/pattern_apply.keep" "$t/tools/linux/pattern_apply.py"
case $msg in *"warning: $t/x2/nvidia_drv.so does not match the expected binary pattern for driver 999.1 (line 4: 0 matches, expected 1); left unchanged"*) m=1 ;; *) m=0 ;; esac
if [ "$prc" = 0 ] && [ "$rc" = 0 ] && [ "$m" = 1 ] && [ "$(tail -n1 "$t/gridd")" = PATCHED ] &&
	[ "$(cat "$t/x2/nvidia_drv.so")" = "$(printf 'xdrv\nNOCODE')" ] &&
	printf '%s\n' "$plan" | grep -q "^skipped	$t/x2/nvidia_drv.so	line 4: 0 matches, expected 1$" &&
	printf '%s\n' "$plan" | grep -q "^patch	$t/gridd$"; then ok "a file without the code of its rows: plan lists it as skipped, apply warns and patches the others"
else bad "a file without the code of its rows: plan lists it as skipped, apply warns and patches the others (plan rc=$prc, apply rc=$rc: $plan / $msg)"; fi
run revert >/dev/null 2>&1
printf 'xdrv\n' >"$t/x2/nvidia_drv.so"

fresh
ldconf "libcuda.so.1 libc6,x86-64 $t/lib64"
export GS_XMODDIRS=$t/xnone
msg=$(run apply 2>&1)
rc=$?
case $msg in *"nvidia_drv.so is not installed"*) m=1 ;; *) m=0 ;; esac
if [ "$rc" = 0 ] && [ "$m" = 1 ] && [ "$(tail -n1 "$t/gridd")" = PATCHED ] && [ "$(cat "$t/x2/nvidia_drv.so")" = xdrv ]; then ok "an absent X module is skipped with a note and the other files are patched"
else bad "an absent X module is skipped with a note and the other files are patched (rc=$rc)"; fi

# a supported version whose files need no change (rows with the pattern -): plan lists them as unchanged, apply exits 0
# with a note and changes and saves nothing; it is not the unrecognized version
fresh
printf '%s\t998\t-\t-\t-\t-\t-\n' nvidia-gridd 'libcuda.so.*' >>"$t/tools/driver-rows.tsv"
plan=$(GS_DRIVER_VERSION=998.1 run plan 2>/dev/null)
prc=$?
msg=$(GS_DRIVER_VERSION=998.1 run apply 2>&1)
rc=$?
if [ "$prc" = 0 ] && [ "$rc" = 0 ] && [ "$plan" = "$(printf 'unchanged\tnvidia-gridd\nunchanged\tlibcuda.so.*')" ] &&
	case $msg in *"no change needed: nvidia-gridd (driver 998.1)"*"nothing to do"*) true ;; *) false ;; esac &&
	[ "$(cat "$t/gridd")" = gridd ] && [ ! -e "$t/state" ]; then ok "a version whose files need no change: unchanged, exit 0, nothing changed"
else bad "a version whose files need no change: unchanged, exit 0, nothing changed (plan rc=$prc, apply rc=$rc: $plan / $msg)"; fi
plan=$(GS_DRIVER_VERSION=997.1 run plan 2>/dev/null)
msg=$(GS_DRIVER_VERSION=997.1 run apply 2>&1)
[ $? = 0 ] && [ "$plan" = "$(printf 'unrecognized\t997.1')" ] && case $msg in *"not recognized"*"nothing to do"*) true ;; *) false ;; esac &&
	ok "an unknown version warns and exits 0" || bad "an unknown version warns and exits 0 ($plan / $msg)"

[ "$fail" = 0 ] || { echo "linux driver-files: FAILED"; exit 1; }
echo "linux driver-files: all passed"
