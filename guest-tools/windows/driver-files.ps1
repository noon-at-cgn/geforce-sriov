# driver-files.ps1: one step for the installed NVIDIA display driver (the Windows twin of linux/driver-files.sh).
#   powershell -ExecutionPolicy Bypass -File driver-files.ps1 -Apply | -Revert | -Status
# -Apply:  reads the driver version, runs pattern-apply.ps1 with the rows of ..\driver-rows.tsv on each file of the
#          active driver package that has a row for that version and, when the file changes, installs the result with
#          driver-file.ps1 (the original is saved there). Every file is checked first: a file that does not hold the code
#          of its rows (a newer build) is named in a warning and left as it is; when the code is there but not as the
#          rows expect, each such file is named and no file changes. A file whose row for the version has the pattern - needs no
#          change: the version is supported and that file is left as it is.
# -Revert: puts the saved originals of the active driver version back.   -Status: driver-file.ps1 -Status.
# Run as administrator. Exit: 0 done or nothing to do (also for a driver version this release does not recognize), 1 failed, 2 usage.
param(
	[switch]$Apply,
	[switch]$Revert,
	[switch]$Status
)
$ErrorActionPreference = 'Stop'
$HERE = Split-Path -Parent $MyInvocation.MyCommand.Path
$ROWS = Join-Path (Split-Path -Parent $HERE) 'driver-rows.tsv'
$doApply = $Apply; $doRevert = $Revert; $doStatus = $Status   # driver-file.ps1 has its own -Revert and -Status; dot-sourcing resets them
. (Join-Path $HERE 'driver-file.ps1')

function Get-NvidiaVersion($driverVersion) {   # 32.0.15.8253 -> 582.53, the form of NVIDIA's version numbers
	if ("$driverVersion" -notmatch '^\d+\.\d+\.(\d+)\.(\d+)$') { return $null }
	$d = ($Matches[1] + $Matches[2].PadLeft(4, '0'))
	$d = $d.Substring($d.Length - 5)
	"$($d.Substring(0, 3)).$($d.Substring(3))"
}
function Get-VersionRows($version) {   # the rows of a literal Windows file name for this version: Name, and Unchanged when the pattern is -
	@(Get-Content -LiteralPath $ROWS | Where-Object { $_.Trim() -and -not $_.TrimStart().StartsWith('#') } |
		ForEach-Object { $c = $_ -split "`t"; if (($c[1] -eq $version -or ($version.Split('.')[0] -like $c[1].Replace('x', '?'))) -and $c[0] -notmatch '[*?]' -and $c[0] -match '\.(dll|exe|sys)$') { [pscustomobject]@{ Name = $c[0]; Unchanged = ($c[2].Trim() -eq '-') } } })
}
function Get-RowFiles($version) {   # the literal file names that have a row to apply for this version
	@(Get-VersionRows $version | Where-Object { -not $_.Unchanged } | ForEach-Object { $_.Name } | Select-Object -Unique)
}
function Get-UnchangedFiles($version) {   # the literal file names this version supports without a change
	@(Get-VersionRows $version | Where-Object { $_.Unchanged } | ForEach-Object { $_.Name } | Select-Object -Unique)
}
function Invoke-PatternApply($version, $in, $out) {   # pattern-apply.ps1's exit code; its message is kept in $script:patternError
	$sw = New-Object IO.StringWriter; $prev = [Console]::Error; [Console]::SetError($sw)
	try { & (Join-Path $HERE 'pattern-apply.ps1') -Rows $ROWS -Version $version -In $in -Out $out | Out-Null; $r = $LASTEXITCODE }
	finally { [Console]::SetError($prev) }
	$script:patternError = $sw.ToString().Trim()
	$r
}
function Set-Unrecognized($plan) {   # the driver version has no row: a warning, and nothing to do
	Write-Host "warning: NVIDIA driver $($plan.Version): this driver version is not recognized; the guest tools have nothing to apply"
	$plan.Rc = 0; $plan.Items = @(); $plan.Already = @(); $plan.Unchanged = @(); $plan.Mismatch = @(); $plan.Skipped = @(); $plan.Unrecognized = $true
	$plan
}
# Get-DriversPlan: Rc 0 and the files that change (Name, Out), those already patched, those that need no change (Unchanged)
# and those skipped because they do not hold the code of their rows (Skipped: Name, Reason, a warning), with Unrecognized and
# nothing to do when the version has no row (a warning); Rc 1 a failure, with Mismatch listing each file whose
# rows do not match (Name, Reason): every file is checked. Nothing is installed.
function Get-DriversPlan($tmp) {
	$plan = [pscustomobject]@{ Rc = 0; Version = $null; Items = @(); Already = @(); Unchanged = @(); Mismatch = @(); Skipped = @(); Unrecognized = $false }
	$pkg = Get-ActivePackage
	if (-not $pkg) { $plan.Rc = 1; return $plan }
	$ver = Get-NvidiaVersion $pkg.Version
	if (-not $ver) { Write-Host "driver-files: cannot read the NVIDIA driver version '$($pkg.Version)'."; $plan.Rc = 1; return $plan }
	$plan.Version = $ver
	$names = @(Get-RowFiles $ver)
	$plan.Unchanged = @(Get-UnchangedFiles $ver)
	if (-not $names.Count -and -not $plan.Unchanged.Count) { return (Set-Unrecognized $plan) }
	foreach ($n in $names) {
		$f = Join-Path $pkg.Folder $n
		if (-not (Test-Path -LiteralPath $f -PathType Leaf)) { Write-Host "$n is not in the active driver package."; $plan.Rc = 1; return $plan }
		$out = Join-Path $tmp $n
		$rc = Invoke-PatternApply $ver $f $out
		if ($rc -eq 3) { return (Set-Unrecognized $plan) }   # pattern-apply.ps1 has no row for the version either
		if ($rc -eq 2) { $plan.Mismatch += [pscustomobject]@{ Name = $n; Reason = "$script:patternError" }; $plan.Rc = 1; continue }
		if ($rc -ne 0) { Write-Host "pattern-apply failed for $n (exit $rc); nothing was changed."; $plan.Rc = 1; return $plan }
		if (-not (Test-Path -LiteralPath $out -PathType Leaf)) {   # pattern-apply.ps1 skipped it: its rows did not match
			$why = ("$script:patternError" -replace '^warning: .*?: (row \d+: )', '$1') -replace '; skipping this file, it is left unchanged$', ''
			$plan.Skipped += [pscustomobject]@{ Name = $n; Reason = $why }; continue
		}
		if ((Get-Sha256 $f) -ieq (Get-Sha256 $out)) { $plan.Already += $n } else { $plan.Items += [pscustomobject]@{ Name = $n; Out = $out } }
	}
	$plan
}
function New-TempDir {
	$tmp = Join-Path ([IO.Path]::GetTempPath()) ("gs-" + [guid]::NewGuid().ToString('N'))
	New-Item -ItemType Directory -Path $tmp | Out-Null
	$tmp
}
function Invoke-DriversApply {
	$tmp = New-TempDir
	try {
		$plan = Get-DriversPlan $tmp
		foreach ($m in $plan.Mismatch) { Write-Host "$($m.Name): $($m.Reason)" }
		if ($plan.Mismatch.Count) { Write-Host "The files above do not match the rows of driver $($plan.Version); nothing was changed." }
		if ($plan.Rc -ne 0) { return $plan.Rc }
		foreach ($s in $plan.Skipped) { Write-Host "warning: $($s.Name) does not match the expected binary pattern for driver $($plan.Version) ($($s.Reason)); left unchanged" }
		foreach ($n in $plan.Already) { Write-Host "already applied: $n" }
		foreach ($n in $plan.Unchanged) { Write-Host "no change needed: $n (driver $($plan.Version))" }
		if (-not $plan.Items.Count) { Write-Host 'nothing to do'; return 0 }
		foreach ($i in $plan.Items) { if ((Invoke-Replace $i.Name $i.Out) -ne 0) { return 1 } }
		0
	} finally { Remove-Item -LiteralPath $tmp -Recurse -Force -ErrorAction SilentlyContinue }
}
function Get-SavedDriverFiles {   # names of the saved originals of the active driver version
	$pkg = Get-ActivePackage
	if (-not $pkg) { return @() }
	$dir = Get-SavedDir $pkg.Version
	if (-not (Test-Path -LiteralPath $dir)) { return @() }
	@(Get-ChildItem -LiteralPath $dir -File | Where-Object { $_.Name -notlike '*.sha256' -and $_.Name -notlike '*.target' } | ForEach-Object { $_.Name })
}
function Invoke-DriversRevert {
	if (-not (Get-ActivePackage)) { return 1 }
	$saved = @(Get-SavedDriverFiles)
	if (-not $saved.Count) { Write-Host 'Nothing saved for this driver version.'; return 0 }
	foreach ($n in $saved) { if ((Invoke-Revert $n) -ne 0) { return 1 } }
	0
}
if ($MyInvocation.InvocationName -ne '.') {   # dot-sourced (the tests do), only the functions are defined
	try {
		if ($doStatus) { Get-DriverFileStatus; exit 0 }
		elseif ($doRevert) { exit (Invoke-DriversRevert) }
		elseif ($doApply) { exit (Invoke-DriversApply) }
		else { Write-Host 'usage: driver-files.ps1 -Apply | -Revert | -Status'; exit 2 }
	} catch { Write-Host "driver-files: $_"; exit 1 }
}
