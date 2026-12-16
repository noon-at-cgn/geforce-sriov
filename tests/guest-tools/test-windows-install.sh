#!/bin/sh
# SPDX-License-Identifier: MIT
# guest-tools/windows/install.ps1 under PowerShell 7 on Linux with in-memory stand-ins for the registry, the device
# lookup, pattern-apply, NVIDIA's installer and uninstaller (real temp files for the driver package and the disc):
# interactive y/n/a answers with one question for the driver files, unattended (-Yes) with the explanations as a log,
# unsupported driver version, a file that does not match (nothing changes), the newest installer by version, the
# disc's driver (checked against its MANIFEST), replace / patch / skip of an installed driver (-Existing, the defaults),
# Fast Startup turned off once and back on by uninstall, the block on driver installs for the vGPU device (by its hardware
# IDs; lifted for NVIDIA's installer and for a device without a driver, /allowdriverupdates, only what the tools added),
# and uninstall with and without -KeepDriver (NVIDIA's uninstaller or pnputil, the setting offered).
# GS_PWSH names another pwsh binary.
set -u
here=$(CDPATH="" cd -- "$(dirname -- "$0")" && pwd)
pwsh=${GS_PWSH:-pwsh}
command -v "$pwsh" >/dev/null 2>&1 || { echo "windows install: FAILED, needs pwsh (PowerShell 7); set GS_PWSH"; exit 1; }
t=$(mktemp -d) || exit 1
trap 'rm -rf "$t"' EXIT INT TERM
GS_DIR=$here/../../guest-tools/windows GS_TMP=$t
export GS_DIR GS_TMP
cat >"$t/t.ps1" <<'EOF2'
$root = $env:GS_TMP
$env:ProgramData = Join-Path $root 'pd'
$env:SystemRoot = Join-Path $root 'win'
. (Join-Path $env:GS_DIR 'install.ps1')
$realGetNvHardwareIds = ${function:Get-NvHardwareIds}
$realTestNvDeviceWithoutDriver = ${function:Test-NvDeviceWithoutDriver}
$fail = 0
function Check($ok, $what) { if (-not $ok) { Write-Host "install: $what"; $script:fail = 1 } }
function Stop-NvService {}
function Start-NvService {}
function Grant-FileAccess($p) {}
# registry and devices: values in $global:reg ("key|name"), keys that hold no value in $global:keys
$global:reg = @{}; $global:keys = @{}; $global:removedKeys = @()
function Get-RegVal($p, $n) { $global:reg["$p|$n"] }
function Set-RegVal($p, $n, $v, $type) { $global:reg["$p|$n"] = $v; $global:keys[$p] = $true }
function Remove-RegVal($p, $n) { $global:reg.Remove("$p|$n") }
function KeyPaths { @($global:keys.Keys) + @($global:reg.Keys | ForEach-Object { $_.Split('|')[0] }) }
function Test-RegKey($p) { [bool]@(KeyPaths | Where-Object { $_ -eq $p -or $_.StartsWith("$p\") }).Count }
function Get-RegSubkeys($p) { @(KeyPaths | ForEach-Object { if ($_.StartsWith("$p\")) { $_.Substring($p.Length + 1).Split('\')[0] } }) | Sort-Object -Unique }
function Remove-RegKey($p) { $global:keys.Remove($p); $global:removedKeys += $p }
function Get-NvDisplayDevices { [pscustomobject]@{ InstanceId = 'PCI\VEN_10DE&DEV_0000\0'; Name = 'NVIDIA Example'; Status = 'OK'; ClassKey = 'HKLM:\Example\Class\0001' } }
function Restart-NvDevice($id) {}
# the vGPU device's hardware IDs, the registry value names of a key, a device without a driver, pnputil /scan-devices
$HWIDS = @('PCI\VEN_10DE&DEV_0000&SUBSYS_000010DE&REV_A1', 'PCI\VEN_10DE&DEV_0000&SUBSYS_000010DE', 'PCI\VEN_10DE&DEV_0000')
function Get-NvHardwareIds { $HWIDS }
function Get-RegValueNames($p) { foreach ($k in @($global:reg.Keys)) { if ($k.StartsWith("$p|")) { $k.Substring($p.Length + 1) } } }
$global:undriven = $false; $global:scans = 0
function Test-NvDeviceWithoutDriver { $global:undriven }
function Invoke-DeviceScan { $global:scans++; if ($global:hasDriver) { $global:undriven = $false }; 0 }
# NVIDIA's installer and uninstaller: Start-Program records each run (with whether example.dll was patched then); the installer
# installs the version in its name, the uninstaller removes the driver
$global:hasDriver = $true; $global:runs = @(); $global:runRc = 0; $global:extractRc = 0; $global:noSetupExe = $false; $global:lastExtractDir = $null; $global:extractPreExisted = $null; $global:pendingVer = $null; $global:unStr = '"C:\nv\RunDll32.EXE" NVI2.DLL,UninstallPackage Display.Driver'
function Test-NvidiaDriver { $global:hasDriver }
function Get-DriverUninstallString { $global:unStr }
$dl = Join-Path $root 'dl'; New-Item -ItemType Directory -Path $dl | Out-Null
function Start-Program($file, $argv) {
	$global:runs += "$file $argv patched=$(Patched $f1)"
	if ("$argv" -like '-y -gm2 -nr -InstallPath=*') {
		if ("$argv" -match '-InstallPath="([^"]+)"') {
			$dir = $Matches[1].Replace('\\', '\')
			$global:lastExtractDir = $dir
			$global:extractPreExisted = Test-Path -LiteralPath $dir
			$global:pendingVer = (Split-Path -Leaf $file) -replace '_.*$', ''
			if ($global:extractRc -ne 0) { return $global:extractRc }
			New-Item -ItemType Directory -Force -Path $dir | Out-Null
			if (-not $global:noSetupExe) { [IO.File]::WriteAllText((Join-Path $dir 'setup.exe'), 'setup') }
			return 0
		}
		return 2
	}
	if ("$argv" -eq '-s -n -noeula -nofinish') {
		if ($global:runRc -notin 0, 1, 3010) { return $global:runRc }
		$global:hasDriver = $true; $global:ver = $global:pendingVer; $global:blockAtInstall = $null -ne $global:reg["$DEVINST|DenyDeviceIDs"]
		return $global:runRc
	}
	if ("$argv" -like '*-silent' -or "$argv" -like '/delete-driver*') {
		if ($global:runRc -notin 0, 1, 3010) { return $global:runRc }
		$global:hasDriver = $false
		return $global:runRc
	}
	$global:runRc }
# driver package and rows (the rows name the major, so a replaced driver of another 999 build is patched too)
$pkgDir = Join-Path $root 'pkg'; New-Item -ItemType Directory -Path $pkgDir | Out-Null
$script:ROWS = Join-Path $root 'rows.tsv'
Set-Content -LiteralPath $script:ROWS -Value "example.dll`t999`t00`t0`t00`t01`t1`nexample2.dll`t999`t00`t0`t00`t01`t1`nnochange.dll`t997`t-`t-`t-`t-`t-"
$global:ver = '999.1'
function Get-NvidiaVersion { $global:ver }
function Get-ActivePackage { [pscustomobject]@{ Folder = $pkgDir; Version = "32.0.15.$global:ver"; Inf = 'oem1.inf'; Device = 'example' } }
$global:mismatch = $false; $global:nocode = $false
function Invoke-PatternApply($v, $in, $out) {
	if ($global:mismatch -and $in -like '*example2.dll') { $script:patternError = 'row 1: bytes at 0x0 are neither old nor new; refused'; return 2 }
	if ($global:nocode -and $in -like '*example2.dll') { $script:patternError = "warning: ${in}: row 1: 0 matches, expected 1; skipping this file, it is left unchanged"; return 0 }
	$b = [IO.File]::ReadAllBytes($in); $m = [Text.Encoding]::ASCII.GetBytes('PATCHED')
	if (-not [Text.Encoding]::ASCII.GetString($b).EndsWith('PATCHED')) { $b = $b + $m }
	[IO.File]::WriteAllBytes($out, $b); 0 }
$global:answers = @()
function Read-Answer($prompt) { Write-Host "${prompt}: " -NoNewline   # as Read-Host shows it
	if ($global:answers.Count -eq 0) { throw 'asked with no answer left' }; $a = $global:answers[0]; $global:answers = @($global:answers | Select-Object -Skip 1); $a }
$f1 = Join-Path $pkgDir 'example.dll'; $f2 = Join-Path $pkgDir 'example2.dll'
$disc = Join-Path $root 'disc'; $script:DISC_DIR = $disc
function Reset { Remove-Item -Recurse -Force $DATA, $FAST_STARTUP_RECORD, $DRIVER_BLOCK_RECORD, (Get-HagsRecord), $disc -ErrorAction SilentlyContinue; $global:reg = @{}; $global:keys = @{}; $global:runs = @(); $global:removedKeys = @()
	$global:hasDriver = $true; $global:ver = '999.1'; $global:runRc = 0; $global:extractRc = 0; $global:noSetupExe = $false; $global:lastExtractDir = $null; $global:extractPreExisted = $null; $global:pendingVer = $null; $global:mismatch = $false; $global:nocode = $false; $global:undriven = $false; $global:scans = 0
	$script:doYes = $false; $script:doUninstall = $false; $script:doKeep = $false; $script:doExisting = ''; $script:doAllowUpdates = $false; $script:doForcePatch = $false
	Get-ChildItem -LiteralPath $dl | Remove-Item -Force
	[IO.File]::WriteAllText($f1, 'one'); [IO.File]::WriteAllText($f2, 'two') }
function MkDisc($v) {   # the disc's nvidia\ folder with the Windows driver and its MANIFEST line
	$w = Join-Path $disc 'windows'; New-Item -ItemType Directory -Force -Path $w | Out-Null
	$exe = Join-Path $w "$($v)_grid_win10_win11_server2022_server_2025_dch_64bit_international.exe"; [IO.File]::WriteAllText($exe, "driver $v")
	Set-Content -LiteralPath (Join-Path $disc 'MANIFEST') -Value "windows`t$v`t$(Get-Sha256 $exe)"
	$exe }
function Text($f1x, $ans) { $global:answers = $ans; $o = (& $f1x 6>&1 | Out-String); $o }
function Patched($f) { (Get-Content -LiteralPath $f -Raw).EndsWith('PATCHED') }
$SETKEY = "$SVC|$NAME"

# y / n: the setting is applied, the driver files (one question for the set) are skipped
Reset
$o = Text { Invoke-Install } @('y', 'n', '')
Check ($global:reg[$SETKEY] -eq 0 -and -not (Patched $f1) -and -not (Patched $f2)) 'y/n did not apply only the setting'
Check ($o -like '*Skipped:*The driver files stay as NVIDIA shipped them*' -and $o -like '*guest kernel driver is not modified*' -and $o -like '*nothing of theirs keeps running*') 'the summary does not say what was skipped'
Check ($o -notlike '*What should the tools do*') 'an installed driver with nothing to replace it with was asked about'

# y / y: one question patches both files
Reset
$o = Text { Invoke-Install } @('y', 'y', '')
Check ((Patched $f1) -and (Patched $f2) -and ([regex]::Matches($o, 'this step\?').Count -eq 2)) 'one question did not patch every file'

# a: yes to every remaining step, no more questions
Reset
$o = Text { Invoke-Install } @('a')
Check ($global:reg[$SETKEY] -eq 0 -and (Patched $f1) -and (Patched $f2) -and $global:answers.Count -eq 0) 'a did not apply every step'

# n to everything: nothing changes
Reset
$o = Text { Invoke-Install } @('n', 'n', 'n')
Check (-not $global:reg.Count -and -not (Patched $f1) -and $o -like '*GPU will not work*') 'n changed something or did not say what will not work'

# end of input counts as no: Read-Host gives $null, nothing changes
Reset
$answer = ${function:Read-Answer}
function Read-Answer($prompt) { $null }
$o = Text { Invoke-Install } @()
Check (-not $global:reg.Count -and -not (Patched $f1) -and -not (Patched $f2) -and $script:rc -eq 0) 'end of input did not count as no'
${function:Read-Answer} = $answer

# unattended: no question, explanations printed, exit code 0; a second run changes nothing
Reset; $doYes = $true
$o = Text { Invoke-Install } @()
Check ($global:reg[$SETKEY] -eq 0 -and (Patched $f1) -and (Patched $f2) -and $o -like '*Solves:*' -and $script:rc -eq 0) 'unattended did not apply every step with a log'
$o = Text { Invoke-Install } @()
Check ($o -like '*Already set*' -and $o -like '*example.dll already patched*' -and $script:rc -eq 0) 'a second unattended run did not leave everything alone'
Check ($o -notlike '*Rm4598628*') 'a non-Blackwell run mentioned Rm4598628'

# a Blackwell vGPU: sets RMSetVgpuGspPluginOffloadMode=0 only (never Linux-only Rm4598628)
function Get-NvDisplayDevices { [pscustomobject]@{ InstanceId = 'PCI\VEN_10DE&DEV_2BB5\0'; Name = 'NVIDIA Blackwell'; Status = 'OK'; ClassKey = 'HKLM:\Example\Class\0001' } }
Reset; $doYes = $true
$o = Text { Invoke-Install } @()
Check ($o -notlike '*Rm4598628*' -and $global:reg[$SETKEY] -eq 0 -and -not $global:reg.ContainsKey("$SVC|Rm4598628")) 'a Blackwell Windows run mentioned or set Linux-only Rm4598628'
function Get-NvDisplayDevices { [pscustomobject]@{ InstanceId = 'PCI\VEN_10DE&DEV_0000\0'; Name = 'NVIDIA Example'; Status = 'OK'; ClassKey = 'HKLM:\Example\Class\0001' } }

# hardware-accelerated GPU scheduling: two Blackwell vGPUs bound to the 21.x vGPU driver next to an Ada get one write of
# HwSchMode=2 (no RmDisableVgpuHwsBypass), one record, the sentence once and a restart; a second run changes nothing; uninstall puts it back
$MODEKEY = 'HKLM:\SYSTEM\CurrentControlSet\Control\GraphicsDrivers|HwSchMode'
$HWSKEY = 'HKLM:\SYSTEM\CurrentControlSet\Services\nvlddmkm\Parameters|RmDisableVgpuHwsBypass'
function Get-WindowsDriver { param([switch]$Online) [pscustomobject]@{ Driver = 'oem7.inf'; OriginalFileName = 'C:\x\nvgridsw.inf' } }
function Get-RegTyped($p, $n) { if ($global:reg.ContainsKey("$p|$n")) { [pscustomobject]@{ Kind = 'DWord'; Value = $global:reg["$p|$n"] } } }
$setRegVal = ${function:Set-RegVal}
function Set-RegVal($p, $n, $v, $type) { $global:wrote += "$p|$n"; if ($n -ne $global:stuck) { & $setRegVal $p $n $v $type } }
function Get-NvDisplayDevices {
	[pscustomobject]@{ InstanceId = 'PCI\VEN_10DE&DEV_2BB5\0'; Name = 'NVIDIA Blackwell'; Status = 'OK'; ClassKey = 'HKLM:\Example\Class\0001' }
	[pscustomobject]@{ InstanceId = 'PCI\VEN_10DE&DEV_26B1\0'; Name = 'NVIDIA Ada'; Status = 'OK'; ClassKey = 'HKLM:\Example\Class\0002' }
	[pscustomobject]@{ InstanceId = 'PCI\VEN_10DE&DEV_2BB5\1'; Name = 'NVIDIA Blackwell 2'; Status = 'OK'; ClassKey = 'HKLM:\Example\Class\0003' } }
function Hags($bwVersion) {   # Reset, the adapters' drivers, an unattended install
	Reset; $script:doYes = $true; $global:wrote = @(); $global:stuck = $null
	foreach ($n in '0001', '0002', '0003') { $global:reg["HKLM:\Example\Class\$n|InfPath"] = 'oem7.inf'; $global:reg["HKLM:\Example\Class\$n|DriverVersion"] = '32.0.16.2140' }
	foreach ($n in '0001', '0003') { $global:reg["HKLM:\Example\Class\$n|DriverVersion"] = $bwVersion } }
function Writes($k) { @($global:wrote | Where-Object { $_ -eq $k }).Count }
Hags '32.0.16.2140'
$o = Text { Invoke-Install } @()
Check ($global:reg[$MODEKEY] -eq 2 -and -not $global:reg.ContainsKey($HWSKEY) -and $global:reg[$SETKEY] -eq 0 -and -not $global:reg.ContainsKey("$SVC|Rm4598628") -and (Writes $MODEKEY) -eq 1 -and (Writes $HWSKEY) -eq 0 -and (Test-Path -LiteralPath (Get-HagsRecord))) 'a mixed-adapter Blackwell guest did not get one write of HwSchMode=2 only and one record without RmDisableVgpuHwsBypass or Rm4598628'
Check ([regex]::Matches($o, [regex]::Escape($HAGS_SENTENCE)).Count -eq 1 -and $o -like '*Restart Windows to finish*' -and $o -like '*Done:*Blackwell GPU scheduling setting (HwSchMode=2)*' -and $o -notlike '*Applied registry settings:*RmDisableVgpuHwsBypass*' -and $script:rc -eq 0) 'the scheduling step did not say what it configured and that a restart is needed'
$first = Get-Content -LiteralPath (Get-HagsRecord) -Raw; $global:wrote = @()
$o = Text { Invoke-Install } @()
Check (-not (Writes $MODEKEY) -and -not (Writes $HWSKEY) -and $o -like '*Already in place:*Blackwell GPU scheduling setting (HwSchMode=2)*' -and (Get-Content -LiteralPath (Get-HagsRecord) -Raw) -eq $first) 'a second run touched the scheduling value or its record'
$doUninstall = $true; $doKeep = $true
$o = Text { Invoke-Install } @()
Check (-not $global:reg.ContainsKey($MODEKEY) -and -not $global:reg.ContainsKey($HWSKEY) -and -not (Test-Path -LiteralPath (Get-HagsRecord)) -and $o -like '*previous HwSchMode value restored*') 'uninstall did not remove the scheduling value the tools added'
# a value that does not read back: exit code 1, no success claimed, the record kept for undo
Hags '32.0.16.2140'; $global:stuck = 'HwSchMode'
$o = Text { Invoke-Install } @()
Check ($script:rc -eq 1 -and $o -like '*HwSchMode did not read back as set*' -and $o -notlike "*$HAGS_SENTENCE*" -and $o -notlike '*Done:*Blackwell GPU scheduling setting*' -and (Test-Path -LiteralPath (Get-HagsRecord))) 'a scheduling value that does not read back was reported as done'
# Blackwell on 19.x next to a 21.x Ada: nothing written to HAGS, no Rm4598628, explicit non-silent WARNING + Skipped in Summary
Hags '32.0.15.8253'
$o = Text { Invoke-Install } @()
Check (-not (Writes $MODEKEY) -and -not (Writes $HWSKEY) -and $global:reg[$SETKEY] -eq 0 -and -not $global:reg.ContainsKey("$SVC|Rm4598628") -and -not (Test-Path -LiteralPath (Get-HagsRecord)) -and $o -like '*WARNING: Skipping Blackwell HAGS setting*' -and $o -like '*32.0.15.8253*' -and $o -like '*Skipped:*Blackwell GPU scheduling setting*') 'Blackwell on 19.x either wrote HAGS/Rm4598628 or skipped HAGS silently without a WARNING and Summary entry'
${function:Set-RegVal} = $setRegVal

# unrecognized driver version: exit code 0 with a warning, the setting is written, the files are not touched
Reset; $doYes = $true; $global:ver = '998.1'
$o = Text { Invoke-Install } @()
Check ($script:rc -eq 0 -and $global:reg[$SETKEY] -eq 0 -and -not (Patched $f1) -and $o -like '*not recognized; the guest tools have nothing to apply*') 'an unrecognized version did not warn and go on'

# a supported version whose files need no change (a row with the pattern -): exit 0, the setting is written, no file is
# touched, and the summary says the file needs no change rather than that the version is not recognized
Reset; $doYes = $true; $global:ver = '997.1'
$o = Text { Invoke-Install } @()
Check ($script:rc -eq 0 -and $global:reg[$SETKEY] -eq 0 -and -not (Patched $f1) -and $o -like '*nochange.dll needs no change on driver 997.1*' -and $o -notlike '*not recognized*') 'a no-change version was not supported with nothing changed'

# a file that does not match its rows: nothing changes, not even the setting; the file is named with the reason
Reset; $doYes = $true; $global:mismatch = $true
$o = Text { Invoke-Install } @()
Check ($script:rc -eq 1 -and -not $global:reg.Count -and -not (Patched $f1) -and $o -like '*example2.dll: row 1: bytes at 0x0 are neither old nor new; refused*' -and $o -like '*nothing was changed*') 'a file that does not match changed something or was not named'

# a file without the code of its rows (a newer build): it is skipped and named, the setting and the other file are applied
Reset; $doYes = $true; $global:nocode = $true
$o = Text { Invoke-Install } @()
Check ($script:rc -eq 0 -and $global:reg[$SETKEY] -eq 0 -and (Patched $f1) -and -not (Patched $f2) -and $o -like '*example2.dll (does not match the expected binary pattern for driver 999.1 (row 1: 0 matches, expected 1); left unchanged)*') "a file without the code was not skipped and named, or the other file was not patched: $o"

# invalid or empty answer to [y]es / [n]o / [a]ll prints a one-line hint and re-prompts
Reset
$o = Text { Invoke-Install } @('', 'wat', 'n', 'n', 'n')
Check ($script:rc -eq 0 -and ([regex]::Matches($o, 'Answer y, n, or a\.')).Count -eq 2) "invalid answer did not print hint: $o"

# no driver and none on the disc: a package elsewhere (the current folder) is never offered or run
Reset; $global:hasDriver = $false
[IO.File]::WriteAllText((Join-Path $dl '999.115_grid_win10_win11_server2022_dch_64bit_international.exe'), 'x')
Push-Location $dl
$o = Text { Invoke-Install } @()
Pop-Location
Check (-not $global:runs.Count -and $script:rc -eq 1 -and $o -like '*this disc carries no NVIDIA guest driver*') 'a package outside the disc was offered or run'

# the disc's driver, a person answers: Enter extracts silently (-y -gm2 -nr -InstallPath=...) under SystemRoot\Temp, runs setup.exe
# with -s -n -noeula -nofinish, cleans up the temp dir, then runs the other steps; n does not; a failing installer stops the run
Reset; $global:hasDriver = $false; $exe = MkDisc '999.1'
$o = Text { Invoke-Install } @('', 'a')
$sysTemp = Join-Path $env:SystemRoot 'Temp'
Check ($global:runs.Count -eq 2 -and $global:runs[0] -like "$exe -y -gm2 -nr -InstallPath=*" -and $global:runs[1] -like "*setup.exe -s -n -noeula -nofinish *" -and $global:extractPreExisted -eq $false -and $global:lastExtractDir.StartsWith($sysTemp) -and -not (Test-Path -LiteralPath $global:lastExtractDir) -and $o -like "*Install NVIDIA's guest driver 999.1 from this disc now? ``[Y/n``]*") 'no driver: the disc driver was not extracted silently under SystemRoot\Temp, run via setup.exe and cleaned up'
Check ($global:reg[$SETKEY] -eq 0 -and (Patched $f1) -and $o -like '*Restart Windows to finish*') 'no driver: the steps after the installer did not run'
Reset; $global:hasDriver = $false; $exe = MkDisc '999.1'
$o = Text { Invoke-Install } @('n')
Check (-not $global:runs.Count -and $script:rc -eq 1 -and $o -like "*NVIDIA's guest driver is not installed*") 'n ran the installer or did not stop'
Reset; $global:hasDriver = $false; $global:runRc = 7; $exe = MkDisc '999.1'
$o = Text { Invoke-Install } @('')
Check ($script:rc -eq 7 -and -not $global:reg.Count -and -not (Test-Path -LiteralPath $global:lastExtractDir) -and $o -like '*installer failed (exit 7)*') 'a failing installer did not stop the run with its exit code or left the temp dir behind'
# reboot-required exit codes (1 and 3010) succeed and request a restart; extraction failure and missing setup.exe fail cleanly
foreach ($rebootRc in 1, 3010) {
	Reset; $global:hasDriver = $false; $doYes = $true; $global:runRc = $rebootRc; $exe = MkDisc '999.1'
	$o = Text { Invoke-Install } @()
	Check ($script:rc -eq 0 -and (Patched $f1) -and $global:reg[$SETKEY] -eq 0 -and -not (Test-Path -LiteralPath $global:lastExtractDir) -and $o -like '*asks for a restart*') "setup.exe exit $rebootRc was not accepted as reboot-required success"
}
Reset; $global:hasDriver = $false; $doYes = $true; $global:extractRc = 12; $exe = MkDisc '999.1'
$o = Text { Invoke-Install } @()
Check ($script:rc -eq 12 -and $global:runs.Count -eq 1 -and -not $global:reg.Count -and -not (Test-Path -LiteralPath $global:lastExtractDir) -and $o -like '*Extracting NVIDIA''s installer failed (exit 12)*') 'an SFX extraction failure did not stop with its exit code'
Reset; $global:hasDriver = $false; $doYes = $true; $global:noSetupExe = $true; $exe = MkDisc '999.1'
$o = Text { Invoke-Install } @()
Check ($script:rc -eq 1 -and $global:runs.Count -eq 1 -and -not $global:reg.Count -and -not (Test-Path -LiteralPath $global:lastExtractDir) -and $o -like '*extracted without setup.exe*') 'extraction without setup.exe did not fail cleanly and remove temp dir'

# the disc's driver: -Yes installs it (MANIFEST checked), then every step; a changed file is not used
Reset; $global:hasDriver = $false; $doYes = $true
$exe = MkDisc '999.1'
$o = Text { Invoke-Install } @()
Check ($global:runs.Count -eq 2 -and $global:runs[0] -like "$exe -y -gm2 -nr -InstallPath=*" -and $global:runs[1] -like "*setup.exe -s -n -noeula -nofinish *" -and (Patched $f1) -and $global:reg[$SETKEY] -eq 0 -and $script:rc -eq 0) '-Yes did not install the disc driver and run every step'
Check ($o -like '*Verifying driver installer checksum (*may take 2-3 minutes over virtual CD-ROM)*') 'Get-DiscDriver did not print checksum verification progress message'
Reset; $global:hasDriver = $false; $doYes = $true
$exe = MkDisc '999.1'; Add-Content -LiteralPath $exe -Value 'changed'
$o = Text { Invoke-Install } @()
Check (-not $global:runs.Count -and $o -like '*does not match the SHA-256*') 'a disc driver that does not match its MANIFEST was run'

# an installed driver of another version and the disc's: -Yes replaces it (originals back before NVIDIA's uninstaller with
# -silent, then the disc's installer) and patches the new driver
Reset; $doYes = $true
$null = Text { Invoke-Install } @()
$exe = MkDisc '999.3'
$global:runs = @()
$o = Text { Invoke-Install } @()
Check ($global:runs.Count -eq 3 -and $global:runs[0] -eq 'C:\nv\RunDll32.EXE NVI2.DLL,UninstallPackage Display.Driver -silent patched=False' -and $global:runs[1] -like "$exe -y -gm2 -nr -InstallPath=*" -and $global:runs[2] -like "*setup.exe -s -n -noeula -nofinish *") 'replace did not put the originals back, remove the driver with -silent, then extract and install the disc driver'
Check ($o -like '*replace (the versions differ)*' -and (Patched $f1) -and $global:ver -eq '999.3') 'the replaced driver was not patched'

# a person answers: versions differ -> [R/p/s], s leaves the driver alone; the same version -> [r/P/s], Enter patches
Reset; $exe = MkDisc '999.3'
$o = Text { Invoke-Install } @('s', 'y', '')
Check ($o -like '*NVIDIA driver 999.1 is installed; this disc carries 999.3.*' -and $o -like '*`[R/p/s`]*' -and -not $global:runs.Count -and -not (Patched $f1) -and $global:reg[$SETKEY] -eq 0) 's did not leave the driver alone'
Reset; $exe = MkDisc '999.1'
$o = Text { Invoke-Install } @('', 'a')
Check ($o -like '*`[r/P/s`]*' -and -not $global:runs.Count -and (Patched $f1)) 'the same version did not default to patch'

# -Existing replace with the same version replaces; without a disc driver it stops and changes nothing
Reset; $doYes = $true; $doExisting = 'replace'; $exe = MkDisc '999.1'
$o = Text { Invoke-Install } @()
Check ($global:runs.Count -eq 3) '-Existing replace did not replace a driver of the same version'
Reset; $doYes = $true; $doExisting = 'replace'
$o = Text { Invoke-Install } @()
Check ($script:rc -eq 1 -and -not $global:reg.Count -and $o -like '*no NVIDIA driver to replace it with*') '-Existing replace without a disc driver did not stop'

# Fast Startup: with hibernation and Fast Startup on in the registry, the step runs powercfg /h off once and names it in the
# summary; a second run keeps it; uninstall runs powercfg /h on. With either off or missing (a Proxmox VM without hibernation),
# neither install nor uninstall changes it, and neither names Fast Startup.
$global:hib = @()
function Set-Hibernation($on) { $global:hib += [bool]$on; $global:reg["$POWER|HibernateEnabled"] = [int][bool]$on; 0 }
function FastStartup($hibValue, $hibDefault, $bootValue) {   # $null: the value is missing (PowerShell names are case-blind: no $hiberboot here)
	Reset; $global:hib = @()
	if ($null -ne $hibValue) { $global:reg["$POWER|HibernateEnabled"] = $hibValue }
	if ($null -ne $hibDefault) { $global:reg["$POWER|HibernateEnabledDefault"] = $hibDefault }
	if ($null -ne $bootValue) { $global:reg["$HIBERBOOT|HiberbootEnabled"] = $bootValue } }
FastStartup 1 $null 1
$o = Text { Invoke-Install } @('a')
Check ($global:hib.Count -eq 1 -and -not $global:hib[0] -and (Test-Path -LiteralPath $FAST_STARTUP_RECORD) -and $o -like '*Done:*Windows Fast Startup turned off (powercfg /h off; hibernation is off too)*' -and $o -like '*blue screen and a disabled vGPU*') 'hibernation on: Fast Startup was not turned off once with a summary line'
$doYes = $true; $o = Text { Invoke-Install } @()
Check ($global:hib.Count -eq 1 -and $o -like '*Already in place:*Windows Fast Startup off*') 'a second run turned Fast Startup off again'
$doUninstall = $true; $o = Text { Invoke-Install } @()
Check ($global:hib.Count -eq 2 -and $global:hib[1] -and -not (Test-Path -LiteralPath $FAST_STARTUP_RECORD) -and $global:reg["$POWER|HibernateEnabled"] -eq 1 -and $o -like '*Windows Fast Startup on again (powercfg /h on)*') 'uninstall did not turn hibernation on again'
# HibernateEnabledDefault stands in for a missing HibernateEnabled.
FastStartup $null 1 1; $doYes = $true
$o = Text { Invoke-Install } @()
Check ($global:hib.Count -eq 1 -and -not $global:hib[0]) 'HibernateEnabledDefault 1 did not count as hibernation on'
# Off or missing: hibernation off, hibernation missing, Fast Startup off, Fast Startup missing, a 0 that HibernateEnabled sets over the default.
foreach ($case in @(@(0, $null, 1), @($null, $null, 1), @(1, $null, 0), @(1, $null, $null), @(0, 1, 1))) {
	FastStartup $case[0] $case[1] $case[2]; $doYes = $true
	$o = Text { Invoke-Install } @()
	Check (-not $global:hib.Count -and $o -notlike '*Fast Startup*') "Fast Startup step ran or was named with HibernateEnabled=$($case[0]) HibernateEnabledDefault=$($case[1]) HiberbootEnabled=$($case[2])"
	$doUninstall = $true; $o = Text { Invoke-Install } @()
	Check (-not $global:hib.Count -and $o -notlike '*powercfg*') 'Fast Startup changed although the tools never turned it off'
}

# uninstall, interactive: n keeps the driver, n keeps the files, y removes the setting
Reset; $doYes = $true; $null = Text { Invoke-Install } @()
$doYes = $false; $doUninstall = $true; $global:runs = @()
$o = Text { Invoke-Install } @('n', 'n', 'y')
Check ((Patched $f1) -and (Patched $f2) -and $null -eq $global:reg[$SETKEY] -and -not $global:runs.Count -and $o -like "*Remove NVIDIA's guest driver too? ``[Y/n``]*") 'interactive uninstall did not follow each answer'

# uninstall -Yes: the originals go back, the setting is removed, then NVIDIA's uninstaller runs with -silent
Reset; $doYes = $true; $null = Text { Invoke-Install } @()
$doUninstall = $true; $global:runs = @()
$o = Text { Invoke-Install } @()
Check (-not (Patched $f1) -and -not (Patched $f2) -and -not $global:reg.Count -and $global:runs.Count -eq 1 -and $global:runs[0] -like '*-silent patched=False' -and $o -like '*Restart Windows*' -and $script:rc -eq 0) 'unattended uninstall did not restore the files, remove the setting and then the driver'

# uninstall -Yes -KeepDriver: our changes go, the driver stays
Reset; $doYes = $true; $null = Text { Invoke-Install } @()
$doUninstall = $true; $doKeep = $true; $global:runs = @()
$o = Text { Invoke-Install } @()
Check (-not (Patched $f1) -and -not $global:reg.Count -and -not $global:runs.Count) '-KeepDriver removed the driver'

# without NVIDIA's uninstaller entry the driver's INF is removed with pnputil
Reset; $doYes = $true; $null = Text { Invoke-Install } @()
$doUninstall = $true; $global:runs = @(); $global:unStr = $null
$o = Text { Invoke-Install } @()
Check ($global:runs.Count -eq 1 -and $global:runs[0] -like 'pnputil.exe /delete-driver oem1.inf /uninstall /force *') 'the pnputil fallback did not remove the INF'
# driver installs for the vGPU device: -Yes blocks them by the device's hardware IDs (most specific first), with
# DenyDeviceIDs=1 and DenyDeviceIDsRetroactive=0; a second run keeps the block and changes nothing
$BLK = "$DEVINST|DenyDeviceIDs"; $RETRO = "$DEVINST|DenyDeviceIDsRetroactive"
function ListIds { @(Get-RegValueNames $DEVINST_LIST | Sort-Object | ForEach-Object { $global:reg["$DEVINST_LIST|$_"] }) }
Reset; $doYes = $true
$o = Text { Invoke-Install } @()
Check ($global:reg[$BLK] -eq 1 -and $global:reg[$RETRO] -eq 0 -and ((ListIds) -join ',') -eq ($HWIDS -join ',') -and $global:reg["$DEVINST_LIST|1"] -eq $HWIDS[0] -and
	(Test-Path -LiteralPath $DRIVER_BLOCK_RECORD) -and $o -like '*Done:*driver installs for the NVIDIA vGPU device blocked*' -and $script:rc -eq 0) '-Yes did not block driver installs for the vGPU device by its hardware IDs'
$before = ($global:reg.Keys | Sort-Object | ForEach-Object { "$_=$($global:reg[$_])" }) -join ';'
$o = Text { Invoke-Install } @()
Check ((($global:reg.Keys | Sort-Object | ForEach-Object { "$_=$($global:reg[$_])" }) -join ';') -eq $before -and $o -like '*Already in place:*driver installs for the NVIDIA vGPU device blocked*') 'a second run changed the block'

# interactive: the question defaults to yes (Enter); n leaves the policy alone and the summary says so
Reset
$o = Text { Invoke-Install } @('y', 'y', '')
Check ($global:reg[$BLK] -eq 1 -and $o -like '*Block driver installs for the NVIDIA vGPU device? `[Y/n`]*') 'Enter did not block driver installs'
Reset
$o = Text { Invoke-Install } @('y', 'y', 'n')
Check ($null -eq $global:reg[$BLK] -and -not @(Get-RegValueNames $DEVINST_LIST).Count -and -not (Test-Path -LiteralPath $DRIVER_BLOCK_RECORD) -and $o -like '*Skipped:*Windows Update may replace the driver*') 'n changed the policy'

# /allowdriverupdates: no block; on a host with the tools' block, it is lifted
Reset; $doYes = $true; $doAllowUpdates = $true
$o = Text { Invoke-Install } @()
Check ($null -eq $global:reg[$BLK] -and -not @(Get-RegValueNames $DEVINST_LIST).Count -and $script:rc -eq 0) '/allowdriverupdates blocked driver installs'
Reset; $doYes = $true; $null = Text { Invoke-Install } @()
$doAllowUpdates = $true
$o = Text { Invoke-Install } @()
Check ($null -eq $global:reg[$BLK] -and $null -eq $global:reg[$RETRO] -and -not @(Get-RegValueNames $DEVINST_LIST).Count -and -not (Test-Path -LiteralPath $DRIVER_BLOCK_RECORD) -and $o -like '*allowed again*') '/allowdriverupdates did not lift the block'

# a replace lifts the block before NVIDIA's installer runs and sets it again afterwards
Reset; $doYes = $true; $null = Text { Invoke-Install } @()
$exe = MkDisc '999.3'; $global:runs = @(); $global:blockAtInstall = $null
$o = Text { Invoke-Install } @()
Check ($global:runs.Count -eq 3 -and $global:blockAtInstall -eq $false -and $global:reg[$BLK] -eq 1 -and ((ListIds) -join ',') -eq ($HWIDS -join ',') -and $o -like "*Lifted the tools' block*" -and $o -notlike '*block on driver installs is lifted*') 'replace did not lift the block for the installer and set it again'

# a present NVIDIA device without a driver (a new PCI layout): the block is lifted, devices are scanned, the block set again
Reset; $doYes = $true; $null = Text { Invoke-Install } @()
$global:undriven = $true
$o = Text { Invoke-Install } @()
Check ($global:scans -eq 1 -and $global:reg[$BLK] -eq 1 -and $o -like '*driver on a new NVIDIA device*') 'a device without a driver did not get the block lifted and a scan'

# only what the tools added: the owner's own list entry, DenyDeviceIDs=1 and DenyDeviceIDsRetroactive=0 stay through install and
# uninstall, and the keys that still hold values stay
Reset; $doYes = $true
$global:reg["$DEVINST_LIST|1"] = 'USB\VID_1234&PID_5678'; $global:reg[$BLK] = 1; $global:reg[$RETRO] = 0
$null = Text { Invoke-Install } @()
Check ($global:reg["$DEVINST_LIST|1"] -eq 'USB\VID_1234&PID_5678' -and $global:reg["$DEVINST_LIST|2"] -eq $HWIDS[0] -and $global:reg[$RETRO] -eq 0 -and
	-not @(Get-Content -LiteralPath $DRIVER_BLOCK_RECORD | Where-Object { $_ -like "set`t*" }).Count) 'the block changed the owner''s own policy values'
$doUninstall = $true
$o = Text { Invoke-Install } @()
Check ($global:reg["$DEVINST_LIST|1"] -eq 'USB\VID_1234&PID_5678' -and @(Get-RegValueNames $DEVINST_LIST).Count -eq 1 -and $global:reg[$BLK] -eq 1 -and $global:reg[$RETRO] -eq 0 -and
	-not $global:removedKeys.Count -and -not (Test-Path -LiteralPath $DRIVER_BLOCK_RECORD) -and $o -like '*driver installs for the NVIDIA vGPU device allowed again*') 'uninstall did not remove only what the tools added'

# the owner's own DenyDeviceIDsRetroactive=1 would remove the installed driver: no ID is added and the summary says why
Reset; $doYes = $true; $global:reg[$RETRO] = 1
$o = Text { Invoke-Install } @()
Check (-not @(Get-RegValueNames $DEVINST_LIST).Count -and $null -eq $global:reg[$BLK] -and $global:reg[$RETRO] -eq 1 -and -not (Test-Path -LiteralPath $DRIVER_BLOCK_RECORD) -and
	$o -like '*existing retroactive restriction would remove the installed driver*' -and $o -like '*Skipped:*DenyDeviceIDsRetroactive is 1, which would remove the installed driver*' -and $script:rc -eq 0) 'DenyDeviceIDsRetroactive=1: the IDs were added or the reason was not printed'

# uninstall puts back a policy value only while it still holds what the tools wrote
Reset; $doYes = $true; $null = Text { Invoke-Install } @()
$global:reg[$RETRO] = 1; $doUninstall = $true
$o = Text { Invoke-Install } @()
Check ($null -eq $global:reg[$BLK] -and $global:reg[$RETRO] -eq 1 -and -not @(Get-RegValueNames $DEVINST_LIST).Count) 'uninstall changed a policy value the owner set after the tools'
# no DeviceInstall key before: the keys the tools created are gone again after /allowdriverupdates and after uninstall
foreach ($lift in 'allow', 'uninstall') {
	Reset; $doYes = $true; $null = Text { Invoke-Install } @()
	Check ((Test-RegKey $DEVINST_LIST) -and $global:reg[$BLK] -eq 1) "the block did not create the policy keys ($lift)"
	if ($lift -eq 'allow') { $doAllowUpdates = $true } else { $doUninstall = $true }
	$o = Text { Invoke-Install } @()
	Check (-not (Test-RegKey $DEVINST_ROOT) -and ($global:removedKeys -join ',') -eq (@($DEVINST_LIST, $DEVINST, $DEVINST_ROOT) -join ',')) "lifting the block ($lift) left a policy key the tools created"
}
# a key the owner had stays, also when empty: an empty DenyDeviceIDs, an empty DeviceInstall
Reset; $doYes = $true; $global:keys[$DEVINST_LIST] = $true; $null = Text { Invoke-Install } @()
$doUninstall = $true; $o = Text { Invoke-Install } @()
Check ((Test-RegKey $DEVINST_LIST) -and -not @(Get-RegValueNames $DEVINST_LIST).Count -and -not $global:removedKeys.Count) 'uninstall removed the owner''s empty DenyDeviceIDs key'
Reset; $doYes = $true; $global:keys[$DEVINST_ROOT] = $true; $null = Text { Invoke-Install } @()
$doUninstall = $true; $o = Text { Invoke-Install } @()
Check ((Test-RegKey $DEVINST_ROOT) -and -not (Test-RegKey $DEVINST) -and ($global:removedKeys -join ',') -eq "$DEVINST_LIST,$DEVINST") 'uninstall removed the owner''s empty DeviceInstall key'
Reset; $doYes = $true; $null = Text { Invoke-Install } @()
$global:reg["$DEVINST|DenyUnspecified"] = 1; $doUninstall = $true; $o = Text { Invoke-Install } @()
Check (($global:removedKeys -join ',') -eq $DEVINST_LIST -and $global:reg["$DEVINST|DenyUnspecified"] -eq 1) 'uninstall removed a policy key that still holds a value'

# a run that lifted the block and ends before the block step says so: a device without a driver and none installed, a failing installer
Reset; $doYes = $true; $null = Text { Invoke-Install } @()
$global:undriven = $true; $global:hasDriver = $false
$o = Text { Invoke-Install } @()
Check ($script:rc -eq 1 -and $null -eq $global:reg[$BLK] -and $o -like '*Skipped:*the block on driver installs is lifted; run install.cmd again*') 'an early end after a lift did not say the block is lifted'
Reset; $doYes = $true; $null = Text { Invoke-Install } @()
$global:hasDriver = $false; $global:runRc = 7; $exe = MkDisc '999.1'
$o = Text { Invoke-Install } @()
Check ($script:rc -eq 7 -and $o -like '*installer failed (exit 7)*' -and $o -like '*Skipped:*the block on driver installs is lifted; run install.cmd again*') 'a failing installer after a lift did not say the block is lifted'

# ---- GPU generation scoping: Ampere-only zero-patch skip, -ForcePatch, Ada-only, Blackwell, mixed Ampere+Blackwell, no-PCI fallback

# Ampere-only guest: skips RMSetVgpuGspPluginOffloadMode=0 and driver-rows.tsv patching, keeps Fast Startup disable + Windows Update driver-block hygiene
function Get-NvDisplayDevices {
	[pscustomobject]@{ InstanceId = 'PCI\VEN_10DE&DEV_2204&SUBSYS_000010DE\0'; Name = 'NVIDIA RTX A6000'; Status = 'OK'; ClassKey = 'HKLM:\Example\Class\0001' }
	[pscustomobject]@{ InstanceId = 'PCI\VEN_10DE&DEV_25B6&SUBSYS_000010DE\1'; Name = 'NVIDIA A16'; Status = 'OK'; ClassKey = 'HKLM:\Example\Class\0002' }
}
FastStartup 1 $null 1; $doYes = $true
$o = Text { Invoke-Install } @()
Check ($script:rc -eq 0 -and $null -eq $global:reg[$SETKEY] -and -not (Patched $f1) -and -not (Patched $f2) -and $null -eq $global:reg[$MODEKEY]) 'Ampere-only guest wrote registry setting or patched driver files'
Check ($global:hib.Count -eq 1 -and -not $global:hib[0] -and (Test-Path -LiteralPath $FAST_STARTUP_RECORD) -and $global:reg[$BLK] -eq 1) 'Ampere-only guest did not keep Fast Startup disable and Windows Update driver-block hygiene'
Check ($o -like '*Ampere-only NVIDIA GPU detected*' -and $o -like '*stock guest driver needs no guest patches*') 'Ampere-only guest did not print the plain no-patch message'

# Ampere-only guest with -ForcePatch: applies RMSetVgpuGspPluginOffloadMode=0 and patches driver-rows.tsv
Reset; $doYes = $true; $doForcePatch = $true
$o = Text { Invoke-Install } @()
Check ($script:rc -eq 0 -and $global:reg[$SETKEY] -eq 0 -and (Patched $f1) -and (Patched $f2) -and $global:reg[$BLK] -eq 1) '-ForcePatch on Ampere-only did not apply setting and driver files'

# Ada-only guest (21.x vGPU driver): skips HwSchMode, keeps RMSetVgpuGspPluginOffloadMode=0 and driver-rows.tsv patching
function Get-NvDisplayDevices {
	[pscustomobject]@{ InstanceId = 'PCI\VEN_10DE&DEV_26B1&SUBSYS_000010DE\0'; Name = 'NVIDIA RTX6000-Ada-2Q'; Status = 'OK'; ClassKey = 'HKLM:\Example\Class\0001' }
}
Reset; $doYes = $true
$global:reg['HKLM:\Example\Class\0001|InfPath'] = 'oem7.inf'
$global:reg['HKLM:\Example\Class\0001|DriverVersion'] = '32.0.16.2140'
$o = Text { Invoke-Install } @()
Check ($script:rc -eq 0 -and $global:reg[$SETKEY] -eq 0 -and (Patched $f1) -and (Patched $f2) -and $null -eq $global:reg[$MODEKEY] -and $null -eq $global:reg[$HWSKEY] -and -not (Test-Path -LiteralPath (Get-HagsRecord))) 'Ada-only guest did not skip HAGS while keeping setting and driver files'

# Blackwell-only guest (21.x vGPU driver, non-MIG DC-4Q): applies HwSchMode=2 (HAGS on, no RmDisableVgpuHwsBypass), RMSetVgpuGspPluginOffloadMode=0 and driver-rows.tsv patching (also overwrites prior HwSchMode=1 and restores it on uninstall)
function Get-NvDisplayDevices {
	[pscustomobject]@{ InstanceId = 'PCI\VEN_10DE&DEV_2BB5&SUBSYS_204E10DE\0'; Name = 'NVIDIA RTX PRO 6000 Blackwell DC-4Q'; Status = 'OK'; ClassKey = 'HKLM:\Example\Class\0001' }
}
Reset; $doYes = $true
$global:reg[$MODEKEY] = 1
$global:reg['HKLM:\Example\Class\0001|InfPath'] = 'oem7.inf'
$global:reg['HKLM:\Example\Class\0001|DriverVersion'] = '32.0.16.2140'
$o = Text { Invoke-Install } @()
Check ($script:rc -eq 0 -and $global:reg[$MODEKEY] -eq 2 -and -not $global:reg.ContainsKey($HWSKEY) -and $global:reg[$SETKEY] -eq 0 -and (Patched $f1) -and (Patched $f2) -and $o -like '*Blackwell GPU scheduling setting (HwSchMode=2)*') 'Blackwell-only non-MIG guest did not apply HwSchMode=2 only, setting and driver files'
$doUninstall = $true; $doKeep = $true
$ou = Text { Invoke-Install } @()
Check ($script:rc -eq 0 -and $global:reg[$MODEKEY] -eq 1 -and -not $global:reg.ContainsKey($HWSKEY) -and -not (Test-Path -LiteralPath (Get-HagsRecord)) -and $ou -like '*previous HwSchMode value restored*') 'Blackwell-only non-MIG undo did not restore prior HwSchMode=1'

# Blackwell MIG guest (21.x vGPU driver: DC-4-24Q pre-license, DC-4-4Q post-license, DC-1-2Q): applies HwSchMode=2 only, idempotent, clean undo
foreach ($migName in 'NVIDIA RTX PRO 6000 Blackwell DC-4-24Q', 'NVIDIA RTX Pro 6000 Blackwell DC-4-4Q', 'NVIDIA RTX PRO 6000 Blackwell DC-1-2Q') {
	$script:curMigName = $migName
	function Get-NvDisplayDevices {
		[pscustomobject]@{ InstanceId = 'PCI\VEN_10DE&DEV_2BB5&SUBSYS_204E10DE\0'; Name = $script:curMigName; Status = 'OK'; ClassKey = 'HKLM:\Example\Class\0001' }
	}
	Reset; $doYes = $true
	$global:reg['HKLM:\Example\Class\0001|InfPath'] = 'oem7.inf'
	$global:reg['HKLM:\Example\Class\0001|DriverVersion'] = '32.0.16.2140'
	$o = Text { Invoke-Install } @()
	Check ($script:rc -eq 0 -and $global:reg[$MODEKEY] -eq 2 -and -not $global:reg.ContainsKey($HWSKEY) -and $global:reg[$SETKEY] -eq 0 -and $o -like '*Blackwell GPU scheduling setting (HwSchMode=2)*' -and (Test-Path -LiteralPath (Get-HagsRecord))) "Blackwell MIG ($migName) did not set HwSchMode=2 only"
	$firstMig = Get-Content -LiteralPath (Get-HagsRecord) -Raw
	$o2 = Text { Invoke-Install } @()
	Check ($script:rc -eq 0 -and $global:reg[$MODEKEY] -eq 2 -and -not $global:reg.ContainsKey($HWSKEY) -and $o2 -like '*Already in place:*Blackwell GPU scheduling setting (HwSchMode=2)*' -and (Get-Content -LiteralPath (Get-HagsRecord) -Raw) -eq $firstMig) "Blackwell MIG ($migName) second run was not idempotent"
	$doUninstall = $true; $doKeep = $true
	$ou = Text { Invoke-Install } @()
	Check ($script:rc -eq 0 -and -not $global:reg.ContainsKey($MODEKEY) -and -not $global:reg.ContainsKey($HWSKEY) -and -not (Test-Path -LiteralPath (Get-HagsRecord)) -and $ou -like '*previous HwSchMode value restored*') "Blackwell MIG ($migName) undo did not restore HwSchMode cleanly"
}

# Blackwell MIG guest upgrade from 0.6.0 (hags.xml with Target=1 + RmDisableVgpuHwsBypass=1, original Absent): updates to HwSchMode=2, restores legacy RmDisableVgpuHwsBypass, drops it from hags.xml, and uninstall restores Absent
function Get-NvDisplayDevices {
	[pscustomobject]@{ InstanceId = 'PCI\VEN_10DE&DEV_2BB5&SUBSYS_204E10DE\0'; Name = 'NVIDIA RTX Pro 6000 Blackwell DC-4-4Q'; Status = 'OK'; ClassKey = 'HKLM:\Example\Class\0001' }
}
Reset; $doYes = $true
$global:reg['HKLM:\Example\Class\0001|InfPath'] = 'oem7.inf'
$global:reg['HKLM:\Example\Class\0001|DriverVersion'] = '32.0.16.2140'
$legacyVals = @(
	[pscustomobject]@{ Key = 'HKLM:\SYSTEM\CurrentControlSet\Control\GraphicsDrivers'; Name = 'HwSchMode'; Value = 1 }
	[pscustomobject]@{ Key = "$SVC\Parameters"; Name = 'RmDisableVgpuHwsBypass'; Value = 1 }
)
$null = Invoke-HagsApply (Get-HagsRecord) $false (Get-HagsCurrent $legacyVals) $legacyVals
$o = Text { Invoke-Install } @()
Check ($script:rc -eq 0 -and $global:reg[$MODEKEY] -eq 2 -and -not $global:reg.ContainsKey($HWSKEY) -and $o -like '*Blackwell GPU scheduling setting (HwSchMode=2)*' -and $o -like '*legacy RmDisableVgpuHwsBypass value restored*') 'Blackwell MIG upgrade from 0.6.0 Target=1 did not write HwSchMode=2 and restore legacy RmDisableVgpuHwsBypass'
$migratedRec = @(Import-Clixml -LiteralPath (Get-HagsRecord))
Check ($migratedRec.Count -eq 1 -and $migratedRec[0].Name -eq 'HwSchMode' -and $migratedRec[0].Target -eq 2) 'Blackwell MIG upgrade did not drop legacy RmDisableVgpuHwsBypass from hags.xml'
$doUninstall = $true; $doKeep = $true
$ou = Text { Invoke-Install } @()
Check ($script:rc -eq 0 -and -not $global:reg.ContainsKey($MODEKEY) -and -not $global:reg.ContainsKey($HWSKEY) -and -not (Test-Path -LiteralPath (Get-HagsRecord))) 'Blackwell MIG uninstall after 0.6.0 -> 0.6.5 upgrade did not restore original Absent'

# Blackwell MIG guest on 19.x (582.53): untouched HAGS
function Get-NvDisplayDevices {
	[pscustomobject]@{ InstanceId = 'PCI\VEN_10DE&DEV_2BB5&SUBSYS_204E10DE\0'; Name = 'NVIDIA RTX Pro 6000 Blackwell DC-4-4Q'; Status = 'OK'; ClassKey = 'HKLM:\Example\Class\0001' }
}
Reset; $doYes = $true
$global:reg['HKLM:\Example\Class\0001|InfPath'] = 'oem7.inf'
$global:reg['HKLM:\Example\Class\0001|DriverVersion'] = '32.0.15.8253'
$o = Text { Invoke-Install } @()
Check ($script:rc -eq 0 -and $null -eq $global:reg[$MODEKEY] -and $null -eq $global:reg[$HWSKEY] -and -not (Test-Path -LiteralPath (Get-HagsRecord))) 'Blackwell MIG on 19.x touched HAGS values'

# Mixed standard + MIG Blackwell 21.x guest: unified HwSchMode=2 only
function Get-NvDisplayDevices {
	[pscustomobject]@{ InstanceId = 'PCI\VEN_10DE&DEV_2BB5&SUBSYS_204E10DE\0'; Name = 'NVIDIA RTX PRO 6000 Blackwell DC-4Q'; Status = 'OK'; ClassKey = 'HKLM:\Example\Class\0001' }
	[pscustomobject]@{ InstanceId = 'PCI\VEN_10DE&DEV_2BB5&SUBSYS_204E10DE\1'; Name = 'NVIDIA RTX Pro 6000 Blackwell DC-4-4Q'; Status = 'OK'; ClassKey = 'HKLM:\Example\Class\0002' }
}
Reset; $doYes = $true
$global:reg['HKLM:\Example\Class\0001|InfPath'] = 'oem7.inf'; $global:reg['HKLM:\Example\Class\0001|DriverVersion'] = '32.0.16.2140'
$global:reg['HKLM:\Example\Class\0002|InfPath'] = 'oem7.inf'; $global:reg['HKLM:\Example\Class\0002|DriverVersion'] = '32.0.16.2140'
$o = Text { Invoke-Install } @()
Check ($script:rc -eq 0 -and $global:reg[$MODEKEY] -eq 2 -and -not $global:reg.ContainsKey($HWSKEY) -and $o -like '*Blackwell GPU scheduling setting (HwSchMode=2)*') 'Mixed standard + MIG Blackwell guest did not set HwSchMode=2 only'

# Mixed Ampere + Blackwell guest: does not skip patches; applies HwSchMode=2 (on 21.x Blackwell), RMSetVgpuGspPluginOffloadMode=0 and driver-rows.tsv patching
function Get-NvDisplayDevices {
	[pscustomobject]@{ InstanceId = 'PCI\VEN_10DE&DEV_2204&SUBSYS_000010DE\0'; Name = 'NVIDIA RTX A6000'; Status = 'OK'; ClassKey = 'HKLM:\Example\Class\0001' }
	[pscustomobject]@{ InstanceId = 'PCI\VEN_10DE&DEV_2BB5&SUBSYS_204E10DE\1'; Name = 'NVIDIA RTX PRO 6000 Blackwell'; Status = 'OK'; ClassKey = 'HKLM:\Example\Class\0002' }
}
Reset; $doYes = $true
$global:reg['HKLM:\Example\Class\0002|InfPath'] = 'oem7.inf'
$global:reg['HKLM:\Example\Class\0002|DriverVersion'] = '32.0.16.2140'
$o = Text { Invoke-Install } @()
Check ($script:rc -eq 0 -and $global:reg[$MODEKEY] -eq 2 -and -not $global:reg.ContainsKey($HWSKEY) -and $global:reg[$SETKEY] -eq 0 -and (Patched $f1) -and (Patched $f2) -and $o -notlike '*Ampere-only*') 'Mixed Ampere + Blackwell guest skipped patches or missed HAGS'

# No-PCI-device fallback: does not trigger Ampere-only skip; still patches driver-rows.tsv
function Get-NvDisplayDevices { @() }
Reset; $doYes = $true
$o = Text { Invoke-Install } @()
Check ((Patched $f1) -and (Patched $f2) -and $o -notlike '*Ampere-only*') 'no-PCI-device fallback triggered Ampere-only skip or missed driver files'

# ---- v0.6.3 hardening: exit 3010 pending-reboot race, non-silent Blackwell HAGS skip warnings, interactive HAGS decline, summary polish ----

# Save Get-ActivePackage to restore after pending-reboot tests
$savedGetActivePkg = ${function:Get-ActivePackage}
$savedGetNvVer = ${function:Get-NvidiaVersion}

# 1. Fresh Blackwell VM installing 621.40 from disc with setup.exe exit 3010 and Get-ActivePackage returning $null (registry DriverVersion/InfPath empty):
#    MUST NOT abort before Invoke-SettingStep; applies RMSetVgpuGspPluginOffloadMode=0, HwSchMode=2 (no RmDisableVgpuHwsBypass), Fast Startup, and driver-update block; notes single reboot completes installation.
function Get-NvDisplayDevices {
	[pscustomobject]@{ InstanceId = 'PCI\VEN_10DE&DEV_2BB5&SUBSYS_204E10DE\0'; Name = 'NVIDIA RTX PRO 6000 Blackwell'; Status = 'Error'; ClassKey = 'HKLM:\Example\Class\0001' }
}
function Get-ActivePackage { $null }
FastStartup 1 $null 1; $global:hasDriver = $false; $doYes = $true; $global:runRc = 3010
$exe = MkDisc '621.40'
$o = Text { Invoke-Install } @()
Check ($script:rc -eq 0 -and $global:reg[$SETKEY] -eq 0 -and $global:reg[$MODEKEY] -eq 2 -and -not $global:reg.ContainsKey($HWSKEY) -and (Test-Path -LiteralPath (Get-HagsRecord))) "fresh Blackwell 621.40 exit 3010 did not apply RMSetVgpuGspPluginOffloadMode=0 + HwSchMode=2 only: rc=$script:rc"
Check ($global:hib.Count -eq 1 -and -not $global:hib[0] -and $global:reg[$BLK] -eq 1) 'fresh Blackwell 621.40 exit 3010 skipped Fast Startup or driver-update block'
Check ($o -like '*single reboot completes installation*' -and $o -like '*RMSetVgpuGspPluginOffloadMode=0*' -and $o -like '*HwSchMode=2*' -and $o -notlike '*Applied registry settings:*RmDisableVgpuHwsBypass*' -and $o -like '*windows\driver-setting.ps1 status*' -and $o -like '*nvidia-smi*') "fresh Blackwell 621.40 exit 3010 summary missed settings, single-reboot note, or verify commands: $o"

# 2. Upgraded Blackwell VM (582.53 -> 621.40) with exit 3010: registry still holds old 32.0.15.8253, Get-ActivePackage still reports stale 582.53:
#    MUST still apply HwSchMode=2 + RMSetVgpuGspPluginOffloadMode=0 (no RmDisableVgpuHwsBypass), defer driver-files instead of patching old 582.53, exit 0.
$global:stalePkg = $true
function Get-ActivePackage { [pscustomobject]@{ Folder = $pkgDir; Version = '32.0.15.8253'; Inf = 'oem12.inf'; Device = 'example' } }
function Get-NvidiaVersion($v) { if ($v -eq '32.0.15.8253') { '582.53' } else { $global:ver } }
Reset; $doYes = $true; $global:hasDriver = $true; $global:ver = '582.53'; $global:runRc = 3010
$global:reg['HKLM:\Example\Class\0001|DriverVersion'] = '32.0.15.8253'
$global:reg['HKLM:\Example\Class\0001|InfPath'] = 'oem7.inf'
$exe = MkDisc '621.40'
$o = Text { Invoke-Install } @()
Check ($script:rc -eq 0 -and $global:reg[$SETKEY] -eq 0 -and $global:reg[$MODEKEY] -eq 2 -and -not $global:reg.ContainsKey($HWSKEY) -and -not (Patched $f1) -and $o -like '*single reboot completes installation*') "upgraded Blackwell 582.53->621.40 exit 3010 did not apply HAGS/GSP cleanly: rc=$script:rc"

# 3. Fresh R580 VM (582.53) with exit 3010 and Get-ActivePackage returning $null:
#    Still applies RMSetVgpuGspPluginOffloadMode=0 + Fast Startup + driver-update block, and prints reminder to reboot and re-run install.cmd once so file patching finishes.
function Get-ActivePackage { $null }
${function:Get-NvidiaVersion} = $savedGetNvVer
function Get-NvDisplayDevices {
	[pscustomobject]@{ InstanceId = 'PCI\VEN_10DE&DEV_26B1&SUBSYS_000010DE\0'; Name = 'NVIDIA RTX6000-Ada-2Q'; Status = 'Error'; ClassKey = 'HKLM:\Example\Class\0001' }
}
FastStartup 1 $null 1; $global:hasDriver = $false; $doYes = $true; $global:runRc = 3010
$exe = MkDisc '582.53'
$o = Text { Invoke-Install } @()
Check ($script:rc -eq 0 -and $global:reg[$SETKEY] -eq 0 -and $global:hib.Count -eq 1 -and $global:reg[$BLK] -eq 1 -and $o -like '*re-run install.cmd once*file patching finishes*') "R580 exit 3010 did not apply setting/hygiene or print re-run reminder: $o"

# Restore Get-ActivePackage
${function:Get-ActivePackage} = $savedGetActivePkg

# 4. Non-silent Blackwell HAGS skip warnings: consumer INF (nv_dispi) and empty DriverVersion both emit explicit WARNING + Skipped in Summary
function Get-NvDisplayDevices {
	[pscustomobject]@{ InstanceId = 'PCI\VEN_10DE&DEV_2BB5&SUBSYS_204E10DE\0'; Name = 'NVIDIA RTX PRO 6000 Blackwell'; Status = 'OK'; ClassKey = 'HKLM:\Example\Class\0001' }
}
Reset; $doYes = $true
$global:reg['HKLM:\Example\Class\0001|DriverVersion'] = '32.0.16.2140'
$global:reg['HKLM:\Example\Class\0001|InfPath'] = 'oem99.inf'
$o = Text { Invoke-Install } @()
Check ($script:rc -eq 0 -and $null -eq $global:reg[$MODEKEY] -and $o -like '*WARNING: Skipping Blackwell HAGS setting*' -and $o -like '*oem99.inf*' -and $o -like '*Skipped:*Blackwell GPU scheduling setting*') "Blackwell consumer INF skip did not emit WARNING + Summary entry: $o"

Reset; $doYes = $true
$o = Text { Invoke-Install } @()
Check ($script:rc -eq 0 -and $null -eq $global:reg[$MODEKEY] -and $o -like '*WARNING: Skipping Blackwell HAGS setting*' -and $o -like '*DriverVersion is empty*' -and $o -like '*Skipped:*Blackwell GPU scheduling setting*') "Blackwell missing DriverVersion skip did not emit WARNING + Summary entry: $o"

# 5. Interactive: declining HAGS ('n') then accepting driver setting ('y') must NOT silently write HAGS via Invoke-GspApply
Reset
$global:reg['HKLM:\Example\Class\0001|DriverVersion'] = '32.0.16.2140'
$global:reg['HKLM:\Example\Class\0001|InfPath'] = 'oem7.inf'
$o = Text { Invoke-Install } @('n', 'y', 'n', 'n')
Check ($script:rc -eq 0 -and $global:reg[$SETKEY] -eq 0 -and $null -eq $global:reg[$MODEKEY] -and $null -eq $global:reg[$HWSKEY] -and -not (Test-Path -LiteralPath (Get-HagsRecord))) 'declining HAGS interactively still wrote HAGS during Invoke-GspApply'

# 6. P1-1: Real Get-NvDisplayDevices when DEVPKEY_Device_Driver is empty on fresh reboot-pending (3010) installs:
#    re-source driver-setting.ps1 to test the real Get-NvDisplayDevices & Resolve-NvClassKey with mocked PnP cmdlets.
. (Join-Path $env:GS_DIR 'driver-setting.ps1')
function Get-RegVal($p, $n) { $global:reg["$p|$n"] }
function Set-RegVal($p, $n, $v, $type) { $global:reg["$p|$n"] = $v; $global:keys[$p] = $true }
function Remove-RegVal($p, $n) { $global:reg.Remove("$p|$n") }
function Get-RegSubkeys($p) { @(KeyPaths | ForEach-Object { if ($_.StartsWith("$p\")) { $_.Substring($p.Length + 1).Split('\')[0] } }) | Sort-Object -Unique }
function Get-RegTyped($p, $n) { if ($global:reg.ContainsKey("$p|$n")) { [pscustomobject]@{ Kind = 'DWord'; Value = $global:reg["$p|$n"] } } }
function Restart-NvDevice($id) {}
function Get-PnpDeviceProperty {
	param($InstanceId, $KeyName)
	if ($KeyName -eq 'DEVPKEY_Device_Driver') { return [pscustomobject]@{ Data = $null } }
	if ($KeyName -eq 'DEVPKEY_Device_HardwareIds') { return [pscustomobject]@{ Data = @($global:pnpHwId) } }
	[pscustomobject]@{ Data = $null }
}
function Get-ActivePackage { $null }

# 6a. Fresh Blackwell 621.40 exit 3010 with empty DEVPKEY_Device_Driver and NO class key yet:
#     MUST still apply HwSchMode=2 (no RmDisableVgpuHwsBypass) and RMSetVgpuGspPluginOffloadMode=0 (in nvlddmkm service key).
$global:pnpHwId = 'PCI\VEN_10DE&DEV_2BB5&SUBSYS_204E10DE'
function Get-PnpDevice { [pscustomobject]@{ InstanceId = 'PCI\VEN_10DE&DEV_2BB5&SUBSYS_204E10DE\0'; FriendlyName = '3D Video Controller'; Status = 'Error'; Class = 'Unknown' } }
FastStartup 1 $null 1; $global:hasDriver = $false; $doYes = $true; $global:runRc = 3010
$exe = MkDisc '621.40'
$o = Text { Invoke-Install } @()
Check ($script:rc -eq 0 -and $global:reg[$SETKEY] -eq 0 -and $global:reg[$MODEKEY] -eq 2 -and -not $global:reg.ContainsKey($HWSKEY) -and (Test-Path -LiteralPath (Get-HagsRecord))) "P1-1 fresh Blackwell 621.40 3010 with empty DEVPKEY_Device_Driver missed HAGS or GSP DWORD: rc=$script:rc out=$o"
Check ($null -eq $global:reg[$BLK] -and -not (Test-Path -LiteralPath $DRIVER_BLOCK_RECORD) -and $o -like '*deferring the driver-install block*') "Audit #5 P1 fresh 3010 unbound device wrote DenyDeviceIDs before reboot: blk=$($global:reg[$BLK]) out=$o"
Check ($o -like '*has not created the display adapter class key yet*' -and $o -notlike '*single reboot completes installation*') "Wave 1B P1-17 fresh 621.40 with unbound class key falsely claimed single reboot completion: $o"

# 6b. Fresh Blackwell 621.40 exit 3010 with empty DEVPKEY_Device_Driver where Enum\...\Driver exists:
#     resolves the class key from Enum registry and writes RMSetVgpuGspPluginOffloadMode=0 there too.
FastStartup 1 $null 1; $global:hasDriver = $false; $doYes = $true; $global:runRc = 3010
$global:reg['HKLM:\SYSTEM\CurrentControlSet\Enum\PCI\VEN_10DE&DEV_2BB5&SUBSYS_204E10DE\0|Driver'] = '{4d36e968-e325-11ce-bfc1-08002be10318}\0002'
$exe = MkDisc '621.40'
$o = Text { Invoke-Install } @()
Check ($script:rc -eq 0 -and $global:reg["$CLASS\0002|$NAME"] -eq 0 -and $global:reg[$MODEKEY] -eq 2 -and -not $global:reg.ContainsKey($HWSKEY)) "P1-1 Enum Driver fallback did not write class key or HAGS: rc=$script:rc out=$o"

# 6c. Fresh Ampere 582.53 exit 3010 with empty DEVPKEY_Device_Driver:
#     MUST still detect Ampere-only and skip RMSetVgpuGspPluginOffloadMode=0.
$global:pnpHwId = 'PCI\VEN_10DE&DEV_2204&SUBSYS_000010DE'
function Get-PnpDevice { [pscustomobject]@{ InstanceId = 'PCI\VEN_10DE&DEV_2204&SUBSYS_000010DE\0'; FriendlyName = '3D Video Controller'; Status = 'Error'; Class = 'Unknown' } }
FastStartup 1 $null 1; $global:hasDriver = $false; $doYes = $true; $global:runRc = 3010
$exe = MkDisc '582.53'
$o = Text { Invoke-Install } @()
Check ($script:rc -eq 0 -and -not $global:reg.ContainsKey($SETKEY) -and $o -like '*Ampere-only NVIDIA GPU detected*') "P1-1 fresh Ampere 3010 with empty DEVPKEY_Device_Driver failed Ampere auto-skip: rc=$script:rc out=$o"

# 7. Wave 1B P0-6: invoking pattern-apply.ps1 twice in the same PowerShell process must NOT crash with duplicate PatternScan type!
$pRows = Join-Path $root 'dup-rows.tsv'
$pIn   = Join-Path $root 'dup-in.bin'
$pOut1 = Join-Path $root 'dup-out1.bin'
$pOut2 = Join-Path $root 'dup-out2.bin'
Set-Content -LiteralPath $pRows -Value "dup-in.bin`t58x`t11 ?? ?? 22`t1`tAA BB`tCC DD`t1" -Encoding ASCII
[IO.File]::WriteAllBytes($pIn, [byte[]](0x11, 0xAA, 0xBB, 0x22))
& (Join-Path $env:GS_DIR 'pattern-apply.ps1') -Rows $pRows -Version '582.53' -In $pIn -Out $pOut1 | Out-Null
$rc1 = $LASTEXITCODE
& (Join-Path $env:GS_DIR 'pattern-apply.ps1') -Rows $pRows -Version '582.53' -In $pIn -Out $pOut2 | Out-Null
$rc2 = $LASTEXITCODE
$b1 = if (Test-Path -LiteralPath $pOut1) { [BitConverter]::ToString([IO.File]::ReadAllBytes($pOut1)) } else { '' }
$b2 = if (Test-Path -LiteralPath $pOut2) { [BitConverter]::ToString([IO.File]::ReadAllBytes($pOut2)) } else { '' }
Check ($rc1 -eq 0 -and $rc2 -eq 0 -and $b1 -eq '11-CC-DD-22' -and $b2 -eq '11-CC-DD-22') "Wave 1B P0-6 repeated in-process pattern-apply.ps1 failed: rc1=$rc1 rc2=$rc2 b1=$b1 b2=$b2"

# 8. Wave 1B P2-9: Real Test-NvDeviceWithoutDriver ignores unbound NVIDIA HDA Audio (Class=MEDIA, Code 28)
${function:Get-NvHardwareIds} = $realGetNvHardwareIds
${function:Test-NvDeviceWithoutDriver} = $realTestNvDeviceWithoutDriver
function Get-PnpDevice { [pscustomobject]@{ InstanceId = 'PCI\VEN_10DE&DEV_22BC&SUBSYS_000010DE\0'; FriendlyName = 'High Definition Audio'; Status = 'Error'; Class = 'MEDIA'; ConfigManagerErrorCode = 28 } }
Check (-not (Test-NvDeviceWithoutDriver)) "Wave 1B P2-9 Test-NvDeviceWithoutDriver matched unbound NVIDIA HDA Audio"

# 9. Audit #5 P1: Real Get-NvHardwareIds excludes unbound pending-reboot devices, and Invoke-Install never writes DenyDeviceIDs=1 before reboot
$global:pnpHwId = 'PCI\VEN_10DE&DEV_2BB5&SUBSYS_204E10DE'
function Get-PnpDevice { [pscustomobject]@{ InstanceId = 'PCI\VEN_10DE&DEV_2BB5&SUBSYS_204E10DE\0'; FriendlyName = 'Microsoft Basic Display Adapter'; Status = 'OK'; Class = 'Display'; ConfigManagerErrorCode = 0 } }
function Get-PnpDeviceProperty {
	param($InstanceId, $KeyName)
	if ($KeyName -eq 'DEVPKEY_Device_Driver') { return [pscustomobject]@{ Data = '{4d36e968-e325-11ce-bfc1-08002be10318}\0002' } }
	if ($KeyName -eq 'DEVPKEY_Device_HardwareIds') { return [pscustomobject]@{ Data = @('PCI\VEN_10DE&DEV_2BB5&SUBSYS_204E10DE&REV_A1', 'PCI\VEN_10DE&DEV_2BB5') } }
	[pscustomobject]@{ Data = $null }
}
Reset; $doYes = $true; $global:hasDriver = $false; $global:runRc = 3010
# Simulate a BasicDisplay class key on the current device (and a stale NVIDIA class key 0001 from an earlier slot)
$global:reg["$CLASS\0001|MatchingDeviceId"] = 'pci\ven_10de&dev_2bb5&subsys_204e10de'
$global:reg["$CLASS\0002|InfPath"] = 'display.inf'
$global:reg["$CLASS\0002|Service"] = 'BasicDisplay'
$global:reg["$CLASS\0002|DriverDesc"] = 'Microsoft Basic Display Adapter'
$script:setupRebootPending = $true
Check (-not @(Get-NvHardwareIds).Count) "Audit #5 P1 real Get-NvHardwareIds returned IDs for BasicDisplay-bound device"
Check (Test-NvDeviceWithoutDriver) "Audit #5 P1 real Test-NvDeviceWithoutDriver did not detect NVIDIA VF bound to BasicDisplay/display.inf (ConfigManagerErrorCode=0)"
$exe = MkDisc '621.40'
$o = Text { Invoke-Install } @()
Check ($script:rc -eq 0 -and $null -eq $global:reg[$BLK] -and -not (Test-Path -LiteralPath $DRIVER_BLOCK_RECORD) -and $o -like '*deferring the driver-install block*') "Audit #5 P1 BasicDisplay pending-reboot install wrote DenyDeviceIDs=1 before reboot: rc=$script:rc blk=$($global:reg[$BLK]) out=$o"

# 10. Audit #5 P1: Re-run on a VM with a stale DenyDeviceIDs=1 block whose VF fell back to Microsoft Basic Display Adapter (ConfigManagerErrorCode=0)
#     MUST lift the stale DenyDeviceIDs block and run pnputil /scan-devices, and keep DenyDeviceIDs lifted while still unbound.
Reset; $doYes = $true; $global:hasDriver = $true; $global:ver = '621.40'
$global:reg["$CLASS\0001|MatchingDeviceId"] = 'pci\ven_10de&dev_2bb5&subsys_204e10de'
$global:reg["$CLASS\0002|InfPath"] = 'basicdisplay.inf'
$global:reg["$CLASS\0002|ProviderName"] = 'Microsoft'
$global:reg["$CLASS\0002|MatchingDeviceId"] = 'pci\cc_0300'
Add-DriverBlock @('PCI\VEN_10DE&DEV_2BB5&SUBSYS_204E10DE&REV_A1')
Check ($global:reg[$BLK] -eq 1 -and (Test-Path -LiteralPath $DRIVER_BLOCK_RECORD)) "Audit #5 P1 test setup did not seed stale DenyDeviceIDs block"
function Get-ActivePackage { [pscustomobject]@{ Folder = $pkgDir; Version = '32.0.16.2140'; Device = 'RTX'; Inf = 'oem1.inf' } }
$o = Text { Invoke-Install } @()
Check ($global:scans -eq 1 -and $null -eq $global:reg[$BLK] -and -not (Test-Path -LiteralPath $DRIVER_BLOCK_RECORD) -and $o -like "*Lifted the tools' block*new NVIDIA device*" -and $o -like '*does not have the NVIDIA driver bound yet*') "Audit #5 P1 BasicDisplay fallback did not lift stale DenyDeviceIDs and scan: scans=$global:scans blk=$($global:reg[$BLK]) out=$o"

# 11. Wave 1B P1-17: replace flow after 3010 uninstall with DELETE_PENDING service stops cleanly before setup.exe!
function Get-NvDisplayDevices { param([switch]$IncludeUnbound) @([pscustomobject]@{ InstanceId = 'PCI\VEN_10DE&DEV_2BB5&SUBSYS_204E10DE\0'; Name = 'RTX'; Status = 'OK'; ClassKey = "$CLASS\0000" }) }
function Get-ActivePackage { if ($global:hasDriver) { [pscustomobject]@{ Folder = $pkgDir; Version = $global:ver; Device = 'RTX'; Inf = 'oem1.inf' } } }
function Test-NvServicePresent { $true }
Reset; $doYes = $true; $global:hasDriver = $true; $global:ver = '582.53'; $global:runRc = 3010
$exe = MkDisc '621.40'
$o = Text { Invoke-Install } @()
Check ($script:rc -eq 0 -and $script:restart -and $o -like '*pending deletion*' -and -not ($global:runs | Where-Object { $_ -like '*setup.exe*' })) "Wave 1B P1-17 replace did not pause for DELETE_PENDING service before setup.exe: rc=$script:rc runs=$($global:runs -join ';') out=$o"

# 12. Audit #6 P2-1: Code 28 unbound NVIDIA VF with a sibling/stale NVIDIA $CLASS\0000 key MUST NOT borrow $CLASS\0000,
#     MUST stay unbound (ClassKey=$null), and Invoke-Install MUST keep DenyDeviceIDs lifted/deferred.
. (Join-Path $env:GS_DIR 'driver-setting.ps1')
function Get-RegVal($p, $n) { $global:reg["$p|$n"] }
function Set-RegVal($p, $n, $v, $type) { $global:reg["$p|$n"] = $v; $global:keys[$p] = $true }
function Remove-RegVal($p, $n) { $global:reg.Remove("$p|$n") }
function Get-RegSubkeys($p) { @(KeyPaths | ForEach-Object { if ($_.StartsWith("$p\")) { $_.Substring($p.Length + 1).Split('\')[0] } }) | Sort-Object -Unique }
function Get-RegTyped($p, $n) { if ($global:reg.ContainsKey("$p|$n")) { [pscustomobject]@{ Kind = 'DWord'; Value = $global:reg["$p|$n"] } } }
function Restart-NvDevice($id) {}
${function:Get-NvHardwareIds} = $realGetNvHardwareIds
${function:Test-NvDeviceWithoutDriver} = $realTestNvDeviceWithoutDriver

# 12a. Multi-GPU VM: VF #0 bound to NVIDIA ($CLASS\0000), VF #1 in Code 28 (DEVPKEY_Device_Driver=$null, Enum\...\Driver=$null)
function Get-PnpDevice {
	param([string]$Class, [switch]$PresentOnly)
	$all = @(
		[pscustomobject]@{ InstanceId = 'PCI\VEN_10DE&DEV_2BB5&SUBSYS_204E10DE\0'; FriendlyName = 'NVIDIA RTX PRO 6000 Blackwell'; Status = 'OK'; Class = 'Display'; ConfigManagerErrorCode = 0 }
		[pscustomobject]@{ InstanceId = 'PCI\VEN_10DE&DEV_2BB5&SUBSYS_204E10DE\1'; FriendlyName = '3D Video Controller'; Status = 'Error'; Class = 'Unknown'; ConfigManagerErrorCode = 28 }
	)
	if ($Class) { $all | Where-Object { $_.Class -eq $Class } } else { $all }
}
function Get-PnpDeviceProperty {
	param($InstanceId, $KeyName)
	if ($KeyName -eq 'DEVPKEY_Device_Driver') {
		if ($InstanceId -like '*\0') { return [pscustomobject]@{ Data = '{4d36e968-e325-11ce-bfc1-08002be10318}\0000' } }
		return [pscustomobject]@{ Data = $null }
	}
	if ($KeyName -eq 'DEVPKEY_Device_HardwareIds') { return [pscustomobject]@{ Data = @('PCI\VEN_10DE&DEV_2BB5&SUBSYS_204E10DE&REV_A1', 'PCI\VEN_10DE&DEV_2BB5') } }
	[pscustomobject]@{ Data = $null }
}
Reset; $doYes = $true; $global:hasDriver = $true; $global:ver = '621.40'
$global:reg["$CLASS\0000|MatchingDeviceId"] = 'pci\ven_10de&dev_2bb5&subsys_204e10de'
$global:reg["$CLASS\0000|InfPath"] = 'oem7.inf'
$global:reg["$CLASS\0000|DriverVersion"] = '32.0.16.2140'
Add-DriverBlock @('PCI\VEN_10DE&DEV_2BB5&SUBSYS_204E10DE&REV_A1')
$devs12a = @(Get-NvDisplayDevices -IncludeUnbound)
$dev1 = $devs12a | Where-Object { $_.InstanceId -like '*\1' } | Select-Object -First 1
Check ($devs12a.Count -eq 2 -and $null -ne $dev1 -and $null -eq $dev1.ClassKey) "Audit #6 P2-1 multi-GPU Code 28 VF borrowed sibling class key: dev1=$($dev1.ClassKey)"
Check (Test-NvDeviceWithoutDriver) "Audit #6 P2-1 multi-GPU Test-NvDeviceWithoutDriver returned false for Code 28 VF"
function Get-ActivePackage { [pscustomobject]@{ Folder = $pkgDir; Version = '32.0.16.2140'; Device = 'RTX'; Inf = 'oem7.inf' } }
$o = Text { Invoke-Install } @()
Check ($global:scans -eq 1 -and $null -eq $global:reg[$BLK] -and -not (Test-Path -LiteralPath $DRIVER_BLOCK_RECORD) -and $o -like "*Lifted the tools' block*new NVIDIA device*" -and $o -like '*does not have the NVIDIA driver bound yet*') "Audit #6 P2-1 multi-GPU Code 28 VF lifted and immediately re-applied DenyDeviceIDs=1: scans=$global:scans blk=$($global:reg[$BLK]) out=$o"

# 12b. Single-GPU VM: Code 28 with stale $CLASS\0000 on pending-reboot 3010 install
function Get-PnpDevice {
	param([string]$Class, [switch]$PresentOnly)
	$all = @(
		[pscustomobject]@{ InstanceId = 'PCI\VEN_10DE&DEV_2BB5&SUBSYS_204E10DE\9'; FriendlyName = '3D Video Controller'; Status = 'Error'; Class = 'Display'; ConfigManagerErrorCode = 28 }
	)
	if ($Class) { $all | Where-Object { $_.Class -eq $Class } } else { $all }
}
function Get-PnpDeviceProperty {
	param($InstanceId, $KeyName)
	if ($KeyName -eq 'DEVPKEY_Device_Driver') { return [pscustomobject]@{ Data = $null } }
	if ($KeyName -eq 'DEVPKEY_Device_HardwareIds') { return [pscustomobject]@{ Data = @('PCI\VEN_10DE&DEV_2BB5&SUBSYS_204E10DE&REV_A1', 'PCI\VEN_10DE&DEV_2BB5') } }
	[pscustomobject]@{ Data = $null }
}
function Get-ActivePackage { $null }
FastStartup 1 $null 1; $global:hasDriver = $false; $doYes = $true; $global:runRc = 3010
$global:reg["$CLASS\0000|MatchingDeviceId"] = 'pci\ven_10de&dev_2bb5&subsys_204e10de'
Check (-not @(Get-NvHardwareIds).Count) "Audit #6 P2-1 single-GPU Code 28 with stale class key returned HWIDs"
$exe = MkDisc '621.40'
$o = Text { Invoke-Install } @()
Check ($script:rc -eq 0 -and $null -eq $global:reg[$BLK] -and -not (Test-Path -LiteralPath $DRIVER_BLOCK_RECORD) -and $o -like '*deferring the driver-install block*' -and $o -like '*has not created the display adapter class key yet*') "Audit #6 P2-1 single-GPU Code 28 + stale class key wrote DenyDeviceIDs or claimed single reboot: rc=$script:rc blk=$($global:reg[$BLK]) out=$o"

# ---- Audit #8 P1: legacy v0.6.0 hags.xml (no Target property) ----
function Get-NvDisplayDevices {
	param([switch]$IncludeUnbound)
	[pscustomobject]@{ InstanceId = 'PCI\VEN_10DE&DEV_2BB5&SUBSYS_204E10DE\0'; Name = 'NVIDIA RTX PRO 6000 Blackwell DC-4Q'; Status = 'OK'; ClassKey = 'HKLM:\Example\Class\0001' }
}
function Get-ActivePackage { [pscustomobject]@{ Folder = $pkgDir; Version = '32.0.16.2140'; Device = 'RTX'; Inf = 'oem7.inf' } }

# 13a. Legacy v0.6.0 hags.xml (no Target property) with HwSchMode=1 currently set:
#      Get-HagsStatus recognizes it as tools-managed + emits $HAGS_OFF_SENTENCE,
#      and direct Invoke-HagsRestore restores original HwSchMode=2 cleanly.
Reset; $doYes = $true
$global:reg['HKLM:\Example\Class\0001|InfPath'] = 'oem7.inf'
$global:reg['HKLM:\Example\Class\0001|DriverVersion'] = '32.0.16.2140'
$global:reg[$MODEKEY] = 1
$global:reg[$HWSKEY] = 1
$recPath = Get-HagsRecord
New-Item -ItemType Directory -Force -Path (Split-Path -Parent $recPath) | Out-Null
@(
	[pscustomobject]@{ Name = 'HwSchMode'; Kind = 'DWord'; Value = 2 }
	[pscustomobject]@{ Name = 'RmDisableVgpuHwsBypass'; Kind = 'Absent' }
) | Export-Clixml -LiteralPath $recPath
$st13 = (Get-HagsStatus) -join "`n"
Check ($st13 -like '*HwSchMode: DWORD 1; set by the tools, previous value saved*' -and $st13 -like '*RmDisableVgpuHwsBypass: DWORD 1; set by the tools, previous value saved*' -and $st13 -like "*$HAGS_OFF_SENTENCE*") "Audit #8 P1 legacy no-Target hags.xml Get-HagsStatus failed: $st13"
$res13 = Invoke-HagsRestore $recPath
Check ($res13.Restored -contains 'HwSchMode' -and $res13.Restored -contains 'RmDisableVgpuHwsBypass' -and -not $res13.Kept.Count -and -not $res13.Failed.Count -and $global:reg[$MODEKEY] -eq 2 -and -not $global:reg.ContainsKey($HWSKEY) -and -not (Test-Path -LiteralPath $recPath)) "Audit #8 P1 legacy no-Target hags.xml direct Invoke-HagsRestore failed: restored=$($res13.Restored -join ',') kept=$($res13.Kept -join ',') mode=$($global:reg[$MODEKEY])"

# 13b. Legacy v0.6.0 hags.xml (no Target property) upgraded via Invoke-HagsApply:
#      Update-HagsRecordTargets rewrites HwSchMode Target=2 preserving original Value=2, restores legacy RmDisableVgpuHwsBypass
#      and drops it from hags.xml, and subsequent Invoke-HagsRestore restores original Value=2 cleanly.
Reset; $doYes = $true
$global:reg['HKLM:\Example\Class\0001|InfPath'] = 'oem7.inf'
$global:reg['HKLM:\Example\Class\0001|DriverVersion'] = '32.0.16.2140'
$global:reg[$MODEKEY] = 1
$global:reg[$HWSKEY] = 1
$recPath = Get-HagsRecord
New-Item -ItemType Directory -Force -Path (Split-Path -Parent $recPath) | Out-Null
@(
	[pscustomobject]@{ Name = 'HwSchMode'; Kind = 'DWord'; Value = 2 }
	[pscustomobject]@{ Name = 'RmDisableVgpuHwsBypass'; Kind = 'Absent' }
) | Export-Clixml -LiteralPath $recPath
$failed13b = @(Invoke-HagsApply $recPath $true (Get-HagsCurrent) $HAGS_VALUES)
$migrated = @(Import-Clixml -LiteralPath $recPath)
$migHw = $migrated | Where-Object Name -eq 'HwSchMode'
$migHws = $migrated | Where-Object Name -eq 'RmDisableVgpuHwsBypass'
Check (-not $failed13b.Count -and $global:reg[$MODEKEY] -eq 2 -and -not $global:reg.ContainsKey($HWSKEY) -and $migHw.Target -eq 2 -and $migHw.Value -eq 2 -and $null -eq $migHws) "Audit #8 P1 legacy no-Target hags.xml Update-HagsRecordTargets failed: hwTarget=$($migHw.Target) hwVal=$($migHw.Value) hwsPresent=$($global:reg.ContainsKey($HWSKEY))"
$res13b = Invoke-HagsRestore $recPath
Check (-not $res13b.Kept.Count -and -not $res13b.Failed.Count -and $global:reg[$MODEKEY] -eq 2 -and -not $global:reg.ContainsKey($HWSKEY) -and -not (Test-Path -LiteralPath $recPath)) "Audit #8 P1 post-upgrade Invoke-HagsRestore failed: restored=$($res13b.Restored -join ',') kept=$($res13b.Kept -join ',')"

# ---- v0.6.5 HwSchMode-only & legacy RmDisableVgpuHwsBypass upgrade/uninstall matrix ----

# 14a. Fresh 0.6.5 install writes ONLY HwSchMode=2 (no RmDisableVgpuHwsBypass in registry or hags.xml).
Reset; $doYes = $true
$global:reg['HKLM:\Example\Class\0001|InfPath'] = 'oem7.inf'
$global:reg['HKLM:\Example\Class\0001|DriverVersion'] = '32.0.16.2140'
$o14a = Text { Invoke-Install } @()
$rec14a = @(Import-Clixml -LiteralPath (Get-HagsRecord))
Check ($script:rc -eq 0 -and $global:reg[$MODEKEY] -eq 2 -and -not $global:reg.ContainsKey($HWSKEY) -and $rec14a.Count -eq 1 -and $rec14a[0].Name -eq 'HwSchMode' -and $o14a -notlike '*Applied registry settings:*RmDisableVgpuHwsBypass*') "v0.6.5 14a fresh install wrote RmDisableVgpuHwsBypass: rc=$script:rc recCount=$($rec14a.Count)"

# 14b. 0.6.4 -> 0.6.5 upgrade where RmDisableVgpuHwsBypass=1 is still tool-managed (HwSchMode already 2):
#      MUST remove RmDisableVgpuHwsBypass, drop it from hags.xml, keep HwSchMode=2, request restart, and be idempotent on rerun.
Reset; $doYes = $true
$global:reg['HKLM:\Example\Class\0001|InfPath'] = 'oem7.inf'
$global:reg['HKLM:\Example\Class\0001|DriverVersion'] = '32.0.16.2140'
$global:reg[$MODEKEY] = 2
$global:reg[$HWSKEY] = 1
$recPath = Get-HagsRecord
New-Item -ItemType Directory -Force -Path (Split-Path -Parent $recPath) | Out-Null
@(
	[pscustomobject]@{ Name = 'HwSchMode'; Kind = 'Absent'; Target = 2 }
	[pscustomobject]@{ Name = 'RmDisableVgpuHwsBypass'; Kind = 'Absent'; Target = 1 }
) | Export-Clixml -LiteralPath $recPath
$o14b = Text { Invoke-Install } @()
$rec14b = @(Import-Clixml -LiteralPath $recPath)
Check ($script:rc -eq 0 -and $global:reg[$MODEKEY] -eq 2 -and -not $global:reg.ContainsKey($HWSKEY) -and $rec14b.Count -eq 1 -and $rec14b[0].Name -eq 'HwSchMode' -and $script:restart -and $o14b -like '*legacy RmDisableVgpuHwsBypass value restored*') "v0.6.5 14b upgrade did not clean tool-managed RmDisableVgpuHwsBypass=1: rc=$script:rc hws=$($global:reg[$HWSKEY]) recCount=$($rec14b.Count) out=$o14b"
$first14b = Get-Content -LiteralPath $recPath -Raw
$o14b2 = Text { Invoke-Install } @()
Check ($script:rc -eq 0 -and -not $script:restart -and (Get-Content -LiteralPath $recPath -Raw) -eq $first14b -and $o14b2 -like '*Already in place:*Blackwell GPU scheduling setting (HwSchMode=2)*') "v0.6.5 14b second run after upgrade was not idempotent: out=$o14b2"

# 14c. 0.6.4 -> 0.6.5 upgrade where user edited RmDisableVgpuHwsBypass (0 or 2):
#      MUST preserve the user-edited registry value, drop the legacy entry from hags.xml, and keep HwSchMode=2.
foreach ($userVal in 0, 2) {
	Reset; $doYes = $true
	$global:reg['HKLM:\Example\Class\0001|InfPath'] = 'oem7.inf'
	$global:reg['HKLM:\Example\Class\0001|DriverVersion'] = '32.0.16.2140'
	$global:reg[$MODEKEY] = 2
	$global:reg[$HWSKEY] = $userVal
	$recPath = Get-HagsRecord
	New-Item -ItemType Directory -Force -Path (Split-Path -Parent $recPath) | Out-Null
	@(
		[pscustomobject]@{ Name = 'HwSchMode'; Kind = 'Absent'; Target = 2 }
		[pscustomobject]@{ Name = 'RmDisableVgpuHwsBypass'; Kind = 'Absent'; Target = 1 }
	) | Export-Clixml -LiteralPath $recPath
	$o14c = Text { Invoke-Install } @()
	$rec14c = @(Import-Clixml -LiteralPath $recPath)
	Check ($script:rc -eq 0 -and $global:reg[$MODEKEY] -eq 2 -and $global:reg[$HWSKEY] -eq $userVal -and $rec14c.Count -eq 1 -and $rec14c[0].Name -eq 'HwSchMode' -and $o14c -like '*legacy RmDisableVgpuHwsBypass as it is (changed since install)*') "v0.6.5 14c upgrade did not preserve user-edited RmDisableVgpuHwsBypass=${userVal}: rc=$script:rc got=$($global:reg[$HWSKEY]) recCount=$($rec14c.Count) out=$o14c"
}

# 14d. Direct uninstall of a legacy 0.6.4 hags.xml (without upgrading first):
#      MUST cleanly restore BOTH HwSchMode and RmDisableVgpuHwsBypass and remove hags.xml.
Reset; $doYes = $true
$global:reg['HKLM:\Example\Class\0001|InfPath'] = 'oem7.inf'
$global:reg['HKLM:\Example\Class\0001|DriverVersion'] = '32.0.16.2140'
$global:reg[$MODEKEY] = 2
$global:reg[$HWSKEY] = 1
$recPath = Get-HagsRecord
New-Item -ItemType Directory -Force -Path (Split-Path -Parent $recPath) | Out-Null
@(
	[pscustomobject]@{ Name = 'HwSchMode'; Kind = 'DWord'; Value = 1; Target = 2 }
	[pscustomobject]@{ Name = 'RmDisableVgpuHwsBypass'; Kind = 'Absent'; Target = 1 }
) | Export-Clixml -LiteralPath $recPath
$doUninstall = $true; $doKeep = $true
$o14d = Text { Invoke-Install } @()
Check ($script:rc -eq 0 -and $global:reg[$MODEKEY] -eq 1 -and -not $global:reg.ContainsKey($HWSKEY) -and -not (Test-Path -LiteralPath $recPath) -and $o14d -like '*previous HwSchMode value restored*' -and $o14d -like '*previous RmDisableVgpuHwsBypass value restored*') "v0.6.5 14d direct uninstall of legacy 0.6.4 hags.xml failed: rc=$script:rc mode=$($global:reg[$MODEKEY]) hwsPresent=$($global:reg.ContainsKey($HWSKEY)) out=$o14d"

exit $fail
EOF2
"$pwsh" -NoProfile -File "$t/t.ps1" || { echo "windows install: FAILED"; exit 1; }
echo "windows install: all passed"
