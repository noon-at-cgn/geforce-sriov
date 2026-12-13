#!/bin/sh
# SPDX-License-Identifier: MIT
# install.cmd and uninstall.cmd cannot run here (no cmd.exe), so their argument handling and elevation safety are checked:
# - arguments are validated against the strict option allowlist BEFORE the administrator check and UAC elevation,
# - elevation passes %GS_SELF% and allowlisted %GS_ELEV_ARGS% via environment variables ($env:GS_SELF, $env:GS_ELEV_ARGS)
#   and never interpolates raw %* or '%GS_SELF%' into PowerShell -Command (preventing single-quote command splitting and space breakage),
# - shift also shifts %0, so no .cmd reads its own path (%0, %~dp0, %~f0, ...) after its first shift.
set -u
here=$(CDPATH="" cd -- "$(dirname -- "$0")" && pwd)
cmd=$here/../../guest-tools/install.cmd
un=$here/../../guest-tools/uninstall.cmd
fail=0
ok() { echo "ok   $1"; }
bad() { echo "FAIL $1"; fail=1; }
line() { grep -n -m1 -- "$1" "$2" | cut -d: -f1; }

parse_ln=$(line '^:parse$' "$cmd")
check_ln=$(line '^:check$' "$cmd")
admin=$(line 'net session' "$cmd")
elev=$(line '^:elevate$' "$cmd")
if [ -n "$parse_ln" ] && [ -n "$check_ln" ] && [ -n "$admin" ] && [ -n "$elev" ] &&
	[ "$parse_ln" -lt "$check_ln" ] && [ "$check_ln" -lt "$admin" ] && [ "$admin" -lt "$elev" ]; then
	ok "install.cmd validates options and parses /yes before the administrator check and elevation"
else
	bad "install.cmd validates options and parses /yes before the administrator check and elevation"
fi

if grep -q 'install.cmd" %\* /uninstall' "$un"; then ok "uninstall.cmd passes its own arguments through, /uninstall last"
else bad "uninstall.cmd passes its own arguments through, /uninstall last"; fi

# Security: never interpolate raw %* or '%GS_SELF%' inside PowerShell -Command
if ! grep -q "ArgumentList '%\*'" "$cmd" && ! grep -q "'%GS_SELF%'" "$cmd" && ! grep -q '%\*' "$cmd"; then
	ok "install.cmd never interpolates raw %* or '%GS_SELF%' into PowerShell -Command"
else
	bad "install.cmd still interpolates raw %* or '%GS_SELF%' into PowerShell -Command"
fi

plain=$(sed -n '/^:elevate_plain$/,/^:usage$/p' "$cmd")
if [ -n "$plain" ] &&
	printf '%s\n' "$plain" | grep -qF '$env:GS_SELF' &&
	printf '%s\n' "$plain" | grep -qF -- "-FilePath 'cmd.exe'" &&
	printf '%s\n' "$plain" | grep -q -- '-Wait -PassThru' &&
	printf '%s\n' "$plain" | grep -q 'exit \$p\.ExitCode' &&
	printf '%s\n' "$plain" | grep -q '^if not "%GS_RC%"=="0" pause$' &&
	printf '%s\n' "$plain" | grep -q '^exit /b %GS_RC%$' &&
	! printf '%s\n' "$plain" | grep -q '^pause$'; then
	ok "a double-click elevation passes \$env:GS_SELF via cmd.exe /c, waits, propagates exit code, and avoids simultaneous pause"
else
	bad "a double-click elevation passes \$env:GS_SELF via cmd.exe /c, waits, propagates exit code, and avoids simultaneous pause"
fi

withargs=$(sed -n '/^:elevate$/,/^:elevate_plain$/p' "$cmd")
if [ -n "$withargs" ] &&
	printf '%s\n' "$withargs" | grep -qF '$env:GS_SELF' &&
	printf '%s\n' "$withargs" | grep -qF '$env:GS_ELEV_ARGS' &&
	printf '%s\n' "$withargs" | grep -qF -- "-FilePath 'cmd.exe'" &&
	printf '%s\n' "$withargs" | grep -q -- '-Wait -PassThru' &&
	printf '%s\n' "$withargs" | grep -q 'exit \$p\.ExitCode' &&
	printf '%s\n' "$withargs" | grep -q '^if not "%GS_RC%"=="0" pause$' &&
	printf '%s\n' "$withargs" | grep -q '^exit /b %GS_RC%$' &&
	! printf '%s\n' "$withargs" | grep -q '^pause$'; then
	ok "an elevation with arguments (uninstall.cmd) passes allowlisted \$env:GS_ELEV_ARGS safely, waits, and pauses only on failure"
else
	bad "an elevation with arguments (uninstall.cmd) passes allowlisted \$env:GS_ELEV_ARGS safely, waits, and pauses only on failure"
fi

# Live PowerShell syntax & space/single-quote safety test when pwsh is available.
if command -v pwsh >/dev/null 2>&1; then
	ps_out=$(GS_SELF="C:\\Users\\O'Connor\\My Tools\\install.cmd" GS_ELEV_ARGS=" /uninstall" pwsh -NoProfile -Command '
		$q = [char]34
		$withArgs = "/c " + $q + $q + $env:GS_SELF + $q + $env:GS_ELEV_ARGS + $q
		$plain = "/c " + $q + $q + $env:GS_SELF + $q + $q
		Write-Output $withArgs
		Write-Output $plain
	' 2>&1)
	want1="/c \"\"C:\\Users\\O'Connor\\My Tools\\install.cmd\" /uninstall\""
	want2="/c \"\"C:\\Users\\O'Connor\\My Tools\\install.cmd\"\""
	if printf '%s\n' "$ps_out" | grep -qxF "$want1" && printf '%s\n' "$ps_out" | grep -qxF "$want2"; then
		ok "elevation cmd.exe /c quoting preserves paths with spaces and single quotes safely"
	else
		bad "elevation cmd.exe /c quoting failed: $ps_out"
	fi
fi

for f in "$here"/../../guest-tools/*.cmd; do
	n=$(basename "$f")
	first=$(line '^[[:space:]]*shift' "$f")
	late=$(awk -v s="${first:-0}" 's && NR > s && /%~?[a-zA-Z$:]*0/ { print NR": "$0 }' "$f")
	if [ -z "$late" ]; then ok "$n reads its own path (%0, %~dp0) only before its first shift"
	else bad "$n reads its own path after shift: $late"; fi
done
run=$(sed -n '/^:run/,$p' "$cmd")
if grep -q '^set "GS_HERE=%~dp0"' "$cmd" && printf '%s\n' "$run" | grep -q '"%GS_HERE%windows\\install.ps1"'; then ok "install.cmd runs install.ps1 from the folder it read before parsing its arguments"
else bad "install.cmd runs install.ps1 from the folder it read before parsing its arguments"; fi

for pair in \
	'/keepdriver GS_KEEP -KeepDriver' \
	'/allowdriverupdates GS_ALLOW -AllowDriverUpdates' \
	'/forcepatch GS_FORCE -ForcePatch' \
	'/existing:patch GS_EXISTING -Existing patch' \
	'/existing:replace GS_EXISTING -Existing replace' \
	'/uninstall GS_UN -Uninstall'; do
	flag=${pair%% *}
	rest=${pair#* }
	guard=${rest%% *}
	arg=${rest#* }
	if grep -qF "if /i \"%~1\"==\"$flag\" if not defined $guard (set \"GS_ARGS=%GS_ARGS% $arg\"" "$cmd"; then ok "install.cmd deduplicates and passes $flag to install.ps1 as $arg"
	else bad "install.cmd deduplicates and passes $flag to install.ps1 as $arg"; fi
done

if grep -qF 'if /i "%~1"=="/existing:patch" if /i "%GS_EXISTING_VAL%"=="replace" goto usage' "$cmd" &&
	grep -qF 'if /i "%~1"=="/existing:replace" if /i "%GS_EXISTING_VAL%"=="patch" goto usage' "$cmd"; then
	ok "install.cmd rejects conflicting /existing:patch and /existing:replace with usage"
else
	bad "install.cmd rejects conflicting /existing:patch and /existing:replace with usage"
fi

# an unknown option (once /quiet) is a usage error, exit 2, as with install.sh: every known option is in the check, and
# the check comes before an option is passed on
known=$(grep -m1 'for %%O in (' "$cmd" | sed 's/.*for %%O in (\([^)]*\)).*/\1/')
check=$(line 'if not defined GS_OK goto usage' "$cmd")
pass=$(line 'if /i "%~1"=="/yes" if not defined GS_YES (set' "$cmd")
usage=$(sed -n '/^:usage$/,/^:run$/p' "$cmd")
if [ "$known" = "/yes /uninstall /keepdriver /allowdriverupdates /forcepatch /existing:patch /existing:replace" ] && [ -n "$check" ] && [ -n "$pass" ] &&
	[ "$check" -lt "$pass" ] && printf '%s\n' "$usage" | grep -q '^echo usage: install.cmd' &&
	printf '%s\n' "$usage" | grep -q '^exit /b 2$'; then ok "install.cmd refuses an unknown option with the usage line and exit 2"
else bad "install.cmd refuses an unknown option with the usage line and exit 2"; fi

# as install.sh: /existing with /uninstall and /keepdriver without /uninstall are usage errors, checked once every argument is read
checks=$(sed -n '/^:check$/,/^:elevate$/p' "$cmd")
if grep -q '^if "%~1"=="" goto check$' "$cmd" &&
	grep -qF 'set GS_UN=1' "$cmd" && grep -qF 'set GS_KEEP=1' "$cmd" &&
	grep -qF 'set GS_EXISTING=1' "$cmd" && grep -qF 'set GS_FORCE=1' "$cmd" &&
	printf '%s\n' "$checks" | grep -qxF 'if defined GS_UN if defined GS_EXISTING goto usage' &&
	printf '%s\n' "$checks" | grep -qxF 'if defined GS_UN if defined GS_FORCE goto usage' &&
	printf '%s\n' "$checks" | grep -qxF 'if defined GS_KEEP if not defined GS_UN goto usage' &&
	printf '%s\n' "$checks" | grep -qx 'goto run'; then ok "install.cmd refuses /existing or /forcepatch with /uninstall and /keepdriver without /uninstall (usage, exit 2)"
else bad "install.cmd refuses /existing or /forcepatch with /uninstall and /keepdriver without /uninstall (usage, exit 2)"; fi

[ "$fail" = 0 ] || { echo "install cmd: FAILED"; exit 1; }
echo "install cmd: all passed"
