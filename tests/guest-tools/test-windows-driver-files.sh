#!/bin/sh
# SPDX-License-Identifier: MIT
# guest-tools/windows/driver-files.ps1 under PowerShell 7 on Linux, with a stand-in for pattern-apply.ps1 and for
# Win32_VideoController (the real driver-file.ps1 writes real temp files): apply, status and revert find the adapter
# through the one lookup, a supported version applies and status shows replaced, an unrecognized version warns and
# changes nothing, an already patched file is left alone, revert restores the original, and with the real
# pattern-apply.ps1 a file without the code of its rows is skipped with a warning, while a file whose code is there but
# not as its row expects is named with the reason and no file changes.
# GS_PWSH names another pwsh binary.
set -u
here=$(CDPATH="" cd -- "$(dirname -- "$0")" && pwd)
pwsh=${GS_PWSH:-pwsh}
command -v "$pwsh" >/dev/null 2>&1 || { echo "windows driver-files: FAILED, needs pwsh (PowerShell 7); set GS_PWSH"; exit 1; }
t=$(mktemp -d) || exit 1
trap 'rm -rf "$t"' EXIT INT TERM
GS_DIR=$here/../../guest-tools/windows GS_TMP=$t
export GS_DIR GS_TMP
cat >"$t/t.ps1" <<'EOF2'
$root = $env:GS_TMP
$env:ProgramData = Join-Path $root 'pd'
$env:SystemRoot = Join-Path $root 'win'
. (Join-Path $env:GS_DIR 'driver-files.ps1')
$fail = 0
function Check($ok, $what) { if (-not $ok) { Write-Host "driver-files: $what"; $script:fail = 1 } }
function Quiet($sb) { & $sb 6>$null }
function Stop-NvService {}
function Start-NvService {}
function Grant-FileAccess($p) {}
$rows = Join-Path $root 'rows.tsv'
$script:ROWS = $rows
Set-Content -LiteralPath $rows -Value "# example`nexample.dll`t599.91`t6e 6f ??`t2`t20`t21`t1`nmajor.dll`t997`t00`t0`t00`t01`t1`nnochange.dll`t599.93`t-`t-`t-`t-`t-"
# The one adapter lookup, as on a guest whose driver was staged outside a normal install: Win32_VideoController is all
# there is (no PnP cmdlets, no DriverDatabase registry key, no pnputil); InstalledDisplayDrivers names the package folder.
$pkgDir = Join-Path $STORE 'nvgridsw.inf_amd64_bbbb'; New-Item -ItemType Directory -Path $pkgDir | Out-Null
$global:nv = [pscustomobject]@{ Name = 'NVIDIA test'; PNPDeviceID = 'PCI\VEN_10DE&DEV_26B1\3&0'; DriverVersion = '32.0.15.9991'; InfFilename = 'oem7.inf'
	InstalledDisplayDrivers = 'C:\WINDOWS\System32\DriverStore\FileRepository\nvgridsw.inf_amd64_bbbb\nvldumdx.dll,C:\WINDOWS\System32\DriverStore\FileRepository\nvgridsw.inf_amd64_bbbb\nvldumdx.dll' }
function Get-CimInstance { [pscustomobject]@{ Name = 'Basic'; PNPDeviceID = 'ROOT\BASICDISPLAY\0000'; DriverVersion = '10.0.26100.1'; InstalledDisplayDrivers = $null }; $global:nv }
Check ((Get-NvidiaVersion '32.0.15.8253') -eq '582.53') 'the driver version was not mapped to the NVIDIA form'
$pkg = Get-ActivePackage
Check ($pkg.Folder -eq $pkgDir -and $pkg.Version -eq '32.0.15.9991' -and $pkg.Inf -eq 'oem7.inf') 'the package folder, version and INF were not found from Win32_VideoController'
$global:nv.InstalledDisplayDrivers = $null
$msg = (& { Get-ActivePackage } 6>&1 | Out-String)
Check ($msg -like '*NVIDIA test has no driver package in the DriverStore*' -and (Quiet { Invoke-DriversApply }) -eq 1) 'an adapter without a driver did not fail with a clear message'
$global:nv.PNPDeviceID = 'ROOT\OTHER\0'
$msg = (& { Invoke-DriversRevert } 6>&1 | Out-String)
Check ($msg -like '*No NVIDIA display adapter was found*') 'a guest without an NVIDIA adapter did not say so'
$global:nv.PNPDeviceID = 'PCI\VEN_10DE&DEV_26B1\3&0'
$global:nv.InstalledDisplayDrivers = 'C:\WINDOWS\System32\DriverStore\FileRepository\nvgridsw.inf_amd64_bbbb\nvldumdx.dll'
# stand-in for pattern-apply.ps1: appends PATCHED to a file that lacks it
function Invoke-PatternApply($v, $in, $out) {
	$b = [IO.File]::ReadAllBytes($in); $m = [Text.Encoding]::ASCII.GetBytes('PATCHED')
	if (-not [Text.Encoding]::ASCII.GetString($b).EndsWith('PATCHED')) { $b = $b + $m }
	[IO.File]::WriteAllBytes($out, $b); 0 }
$dll = Join-Path $pkgDir 'example.dll'
[IO.File]::WriteAllText($dll, 'original'); $h0 = Get-Sha256 $dll

Check ((Get-RowFiles '997.7') -contains 'major.dll') 'a row with a major did not match another build of it'
Check (@(Get-RowFiles '998.1').Count -eq 0) 'a row matched another major'
Check ((Get-RowFiles '599.91') -contains 'example.dll') 'the row file did not give the file for the version'
# apply, status and revert all find the adapter through that one lookup
Check ((Quiet { Invoke-DriversApply }) -eq 0) 'apply did not succeed'
Check ((Get-Content -LiteralPath $dll -Raw) -eq 'originalPATCHED' -and -not (Test-Path -LiteralPath "$dll.gs-new")) 'the file was not patched, or the temporary file was left'
Check ((@(Get-DriverFileStatus) -join "`n") -like '*example.dll replaced*') 'status does not say replaced'

$h1 = Get-Sha256 $dll
Check ((Quiet { Invoke-DriversApply }) -eq 0 -and (Get-Sha256 $dll) -eq $h1) 'an already patched file was changed'

Check ((Quiet { Invoke-DriversRevert }) -eq 0 -and (Get-Sha256 $dll) -eq $h0) 'revert did not restore the original'

$global:nv.DriverVersion = '32.0.15.9992'
$rc = Quiet { Invoke-DriversApply }
Check ($rc -eq 0 -and (Get-Sha256 $dll) -eq $h0) 'an unrecognized version did not exit 0 and leave the file alone'
$msg = (& { Invoke-DriversApply } 6>&1 | Out-String)
Check ($msg -like '*warning:*this driver version is not recognized; the guest tools have nothing to apply*') 'the unrecognized warning is missing'
$global:nv.DriverVersion = '32.0.15.9991'

# a supported version whose files need no change (row with the pattern -): exit 0 with a note, no file is planned or touched;
# it is not the unrecognized version
Check (@(Get-RowFiles '599.93').Count -eq 0 -and (Get-UnchangedFiles '599.93') -contains 'nochange.dll') 'a no-change row was taken as a row to apply'
$global:nv.DriverVersion = '32.0.15.9993'
$tmpd = New-TempDir
$plan = Get-DriversPlan $tmpd
Check ($plan.Rc -eq 0 -and $plan.Items.Count -eq 0 -and $plan.Unchanged -contains 'nochange.dll') "a no-change version did not plan as supported: Rc $($plan.Rc)"
$msg = (& { Invoke-DriversApply } 6>&1 | Out-String)
Check ((Quiet { Invoke-DriversApply }) -eq 0 -and $msg -like '*no change needed: nochange.dll (driver 599.93)*' -and (Get-Sha256 $dll) -eq $h0) 'a no-change version did not exit 0 with its note and nothing changed'
$global:nv.DriverVersion = '32.0.15.9991'

# a damaged saved original stops the replace (the other hash checks of driver-file.ps1 are in test-windows-tools.sh)
$saved = Join-Path (Get-SavedDir '32.0.15.9991') 'example.dll'
$s1 = Join-Path $root 's1.dll'
[IO.File]::WriteAllText($s1, 'source one')

[IO.File]::WriteAllText($saved, 'modified')
$rc = Quiet { Invoke-Replace 'example.dll' $s1 }
$msg = (& { Invoke-Replace 'example.dll' $s1 } 6>&1 | Out-String)
Check ($rc -eq 1 -and (Get-Sha256 $dll) -eq $h0 -and $msg -like '*Nothing was changed*') 'a damaged saved original did not stop the replace with nothing changed'

# the real pattern-apply.ps1: a file without the row's code is skipped (a warning, no output file, exit 0); the plan
# lists it with the reason, and apply warns, leaves it as it is and exits 0
. (Join-Path $env:GS_DIR 'driver-files.ps1')
function Get-CimInstance { [pscustomobject]@{ Name = 'Basic'; PNPDeviceID = 'ROOT\BASICDISPLAY\0000'; DriverVersion = '10.0.26100.1'; InstalledDisplayDrivers = $null }; $global:nv }
$script:ROWS = Join-Path $root 'rows.tsv'   # dot-sourcing set $ROWS (and $rows, the same variable) to the disc's rows file
[IO.File]::WriteAllText($dll, 'xyz')
$tmpd = New-TempDir
$plan = Get-DriversPlan $tmpd
Check ($plan.Rc -eq 0 -and $plan.Mismatch.Count -eq 0 -and $plan.Skipped.Count -eq 1 -and $plan.Skipped[0].Name -eq 'example.dll' -and $plan.Skipped[0].Reason -eq 'row 0: 0 matches, expected 1') "a file without the code was not planned as skipped: $($plan.Skipped | Out-String)"
$msg = (& { Invoke-DriversApply } 6>&1 | Out-String)
Check ((Get-Content -LiteralPath $dll -Raw) -eq 'xyz' -and $msg -like '*warning: example.dll does not match the expected binary pattern for driver 599.91 (row 0: 0 matches, expected 1); left unchanged*') "a skipped file was not named in a warning, or it changed: $msg"
Check ((Quiet { Invoke-DriversApply }) -eq 0) 'a skipped file did not exit 0'
# the real pattern-apply.ps1: the code is there but the bytes at the site are neither old nor new: refused (exit 2), the
# reason is in the plan, and apply names the file with the reason, changes nothing and exits 1
[IO.File]::WriteAllText($dll, 'nothing')
$tmpd = New-TempDir
$plan = Get-DriversPlan $tmpd
Check ($plan.Rc -eq 1 -and $plan.Mismatch.Count -eq 1 -and $plan.Mismatch[0].Name -eq 'example.dll' -and $plan.Mismatch[0].Reason -eq 'row 0: bytes at 0x2 are neither old nor new; refused') "the real refusal did not reach the plan: $($plan.Mismatch | Out-String)"
$msg = (& { Invoke-DriversApply } 6>&1 | Out-String)
Check ((Get-Content -LiteralPath $dll -Raw) -eq 'nothing' -and $msg -like '*example.dll: row 0: bytes at 0x2 are neither old nor new; refused*' -and $msg -like '*nothing was changed*') 'a mismatch was not named, or a file changed'
Check ((Quiet { Invoke-DriversApply }) -eq 1) 'a mismatch did not exit 1'
# a supported version whose file is not in the package: exit 1, nothing changed
Remove-Item -LiteralPath $dll -Force
$msg = (& { Invoke-DriversApply } 6>&1 | Out-String)
Check ((Quiet { Invoke-DriversApply }) -eq 1 -and $msg -like '*example.dll is not in the active driver package*') 'a row file missing from the package did not exit 1'

# Blind-audit Slice 3 P1-1: real driver-rows.tsv must never match Linux literal rows (nvidia-gridd, nvidia_drv.so)
# on 580.xx or 620.xx Windows guests.
$script:ROWS = Join-Path (Split-Path -Parent $env:GS_DIR) 'driver-rows.tsv'
$r580 = @(Get-RowFiles '580.88')
Check ($r580.Count -eq 1 -and $r580[0] -eq 'nvxdapix.dll') "580.88 Windows row files included non-Windows entries: $($r580 -join ', ')"
$r620 = @(Get-RowFiles '620.14')
$u620 = @(Get-UnchangedFiles '620.14')
Check ($r620.Count -eq 0 -and $u620.Count -eq 1 -and $u620[0] -eq 'nvxdapix.dll') "620.14 Windows row files included non-Windows entries: apply=$($r620 -join ',') unchanged=$($u620 -join ',')"
$nvx = Join-Path $pkgDir 'nvxdapix.dll'
[IO.File]::WriteAllBytes($nvx, [byte[]](0..63))
$global:nv.DriverVersion = '32.0.15.8088'
$tmpd = New-TempDir
$plan580 = Get-DriversPlan $tmpd
Check ($plan580.Rc -eq 0 -and $plan580.Version -eq '580.88' -and $plan580.Skipped.Count -eq 1 -and $plan580.Skipped[0].Name -eq 'nvxdapix.dll') "580.88 Windows Get-DriversPlan failed or looked up Linux rows: Rc=$($plan580.Rc)"
$global:nv.DriverVersion = '32.0.16.2014'
$tmpd = New-TempDir
$plan620 = Get-DriversPlan $tmpd
Check ($plan620.Rc -eq 0 -and $plan620.Version -eq '620.14' -and $plan620.Items.Count -eq 0 -and $plan620.Unchanged.Count -eq 1 -and $plan620.Unchanged[0] -eq 'nvxdapix.dll') "620.14 Windows Get-DriversPlan failed or looked up Linux rows: Rc=$($plan620.Rc)"
exit $fail
EOF2
"$pwsh" -NoProfile -File "$t/t.ps1" || { echo "windows driver-files: FAILED"; exit 1; }
echo "windows driver-files: all passed"
