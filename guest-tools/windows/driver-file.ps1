# driver-file.ps1: services ONE file of the active NVIDIA display driver package (a replacement and its undo), in a Windows guest.
#   powershell -ExecutionPolicy Bypass -File driver-file.ps1 -Name <file.dll> -Source <path>   replace the file with <path>
#   powershell -ExecutionPolicy Bypass -File driver-file.ps1 -Revert -Name <file.dll>          put the saved original back
#   powershell -ExecutionPolicy Bypass -File driver-file.ps1 -Status                            original or replaced, per saved file
# Run as administrator. The package folder is the DriverStore\FileRepository folder that the NVIDIA display adapter's drivers are
# loaded from (Win32_VideoController InstalledDisplayDrivers). The original is saved, once, to C:\ProgramData\geforce-sriov\driver-file\<driver version>\<name>
# next to <name>.sha256, so a second replace never overwrites the original with an earlier replacement.
# NVDisplay.ContainerLocalSystem is stopped while the file is written and started again in every case. The on-disk SHA-256 is checked
# afterwards; a replace that does not verify puts the original back and exits 1, a revert that does not verify exits 1.
param(
	[string]$Name,
	[string]$Source,
	[switch]$Revert,
	[switch]$Status
)
$ErrorActionPreference = 'Stop'
$SERVICE = 'NVDisplay.ContainerLocalSystem'
$DATA = Join-Path (Join-Path $env:ProgramData 'geforce-sriov') 'driver-file'
$STORE = Join-Path (Join-Path (Join-Path $env:SystemRoot 'System32') 'DriverStore') 'FileRepository'

function Get-ActivePackage {   # the package folder, driver version and INF (oemNN.inf) of the NVIDIA display adapter, or $null (the reason is printed)
	$all = @(Get-CimInstance Win32_VideoController | Where-Object { $_.PNPDeviceID -like 'PCI\VEN_10DE*' })
	if (-not $all.Count) { Write-Host 'No NVIDIA display adapter was found.'; return $null }
	$c = @($all | Where-Object { "$($_.InstalledDisplayDrivers)" -match '\\FileRepository\\([^\\]+)\\' }) | Select-Object -First 1
	if (-not $c) { Write-Host "$($all[0].Name) has no driver package in the DriverStore."; return $null }
	$null = "$($c.InstalledDisplayDrivers)" -match '\\FileRepository\\([^\\]+)\\'
	$folder = Join-Path $STORE $Matches[1]
	if (-not (Test-Path -LiteralPath $folder -PathType Container)) { Write-Host "The driver folder $folder of $($c.Name) does not exist."; return $null }
	[pscustomobject]@{ Folder = $folder; Version = "$($c.DriverVersion)"; Device = $c.Name; Inf = "$($c.InfFilename)" }
}
function Get-Sha256($path) { (Get-FileHash -LiteralPath $path -Algorithm SHA256).Hash.ToLowerInvariant() }
function Grant-FileAccess($path) {   # the file or folder belongs to TrustedInstaller: take it over, let administrators write it
	$prevEap = $ErrorActionPreference
	$ErrorActionPreference = 'Continue'
	try {
		$o = & takeown.exe /f "$path" /a 2>&1; if ($LASTEXITCODE -ne 0) { throw "takeown failed ($LASTEXITCODE): $o" }
		$o = & icacls.exe "$path" /grant '*S-1-5-32-544:F' 2>&1; if ($LASTEXITCODE -ne 0) { throw "icacls failed ($LASTEXITCODE): $o" }
	} finally { $ErrorActionPreference = $prevEap }
}
function Install-File($tmp, $target) {   # [IO.File]::Replace is one same-volume replace; the old file stays at a unique backup name until it has succeeded
	$old = "$target.gs-old-$PID-$([guid]::NewGuid().ToString('N').Substring(0,8))"
	try { [System.IO.File]::Replace($tmp, $target, $old) }
	catch {
		if (-not (Test-Path -LiteralPath $target) -and (Test-Path -LiteralPath $old)) { Move-Item -LiteralPath $old -Destination $target }   # never leave the package without the file
		throw
	}
	Remove-Item -LiteralPath $old -Force -ErrorAction SilentlyContinue
}
function Stop-NvService {
	$s = Get-Service -Name $SERVICE -ErrorAction SilentlyContinue
	if (-not $s) { Write-Host "$SERVICE does not exist, not stopped."; return }
	if ($s.Status -ne 'Stopped') { Stop-Service -Name $SERVICE -Force; $s.WaitForStatus('Stopped', [timespan]::FromSeconds(60)) }
}
function Start-NvService {
	$s = Get-Service -Name $SERVICE -ErrorAction SilentlyContinue
	if (-not $s) { return }
	if ($s.Status -ne 'Running') { Start-Service -Name $SERVICE; $s.WaitForStatus('Running', [timespan]::FromSeconds(60)) }
}
function Set-PackageFile($from, $target, $want) {   # service stopped, file written, service started, hash verified: $true when it is $want
	$ok = $false
	try {
		Stop-NvService
		Grant-FileAccess $target
		Grant-FileAccess (Split-Path -Parent $target)   # the folder too: the temporary file is created in it and the old file is renamed in it
		$tmp = "$target.gs-new"
		try { Copy-Item -LiteralPath $from -Destination $tmp -Force; Install-File $tmp $target }
		finally { Remove-Item -LiteralPath $tmp -Force -ErrorAction SilentlyContinue }
	} catch { Write-Host "Writing $target failed: $_" }
	finally {
		try { Start-NvService } catch { Write-Host "$SERVICE could not be started: $_" }
	}
	if (Test-Path -LiteralPath $target) { $ok = ((Get-Sha256 $target) -ieq $want) }
	$ok
}
function Get-SavedDir($version) { Join-Path $DATA $version }
function Test-FileName($n) {
	if (-not $n -or $n -ne [System.IO.Path]::GetFileName($n) -or $n -match '[\\/:*?"<>|]' -or $n -eq '.' -or $n -eq '..') { throw "-Name must be a file name without a folder: '$n'" }
}
function Save-Original($pkg, $target) {   # once: the file in the package when nothing is saved yet. Returns the saved path
	$dir = Get-SavedDir $pkg.Version
	$leaf = Split-Path -Leaf $target
	$saved = Join-Path $dir $leaf
	if (Test-Path -LiteralPath $saved) { return $saved }   # the original is already kept; the file in the package may be a replacement
	New-Item -ItemType Directory -Path $dir -Force | Out-Null
	# the hash and the path first, the copy last: a saved original without its .sha256 never exists
	Set-Content -LiteralPath "$saved.sha256" -Value (Get-Sha256 $target) -Encoding ASCII
	Set-Content -LiteralPath "$saved.target" -Value $target -Encoding UTF8
	Copy-Item -LiteralPath $target -Destination "$saved.part" -Force
	Move-Item -LiteralPath "$saved.part" -Destination $saved -Force
	Write-Host "Saved the original $leaf to $saved."
	$saved
}
function Read-SavedHash($saved) { (Get-Content -LiteralPath "$saved.sha256" -TotalCount 1).Trim().ToLowerInvariant() }
function Invoke-Replace($name, $src) {
	Test-FileName $name
	if (-not $src -or -not (Test-Path -LiteralPath $src -PathType Leaf)) { Write-Host "-Source is not a file: '$src'"; return 1 }
	$pkg = Get-ActivePackage
	if (-not $pkg) { return 1 }
	$target = Join-Path $pkg.Folder $name
	if (-not (Test-Path -LiteralPath $target -PathType Leaf)) { Write-Host "$name is not in the active driver package $($pkg.Folder)."; return 1 }
	$want = Get-Sha256 $src
	if ((Get-Sha256 $target) -ieq $want) { Write-Host "$name already has the SHA-256 of the source."; return 0 }   # before the save: a patched file is never kept as the original
	$saved = Save-Original $pkg $target
	$orig = Read-SavedHash $saved
	if ((Get-Sha256 $saved) -ine $orig) { Write-Host "The saved original $saved does not match its SHA-256 $orig. Nothing was changed."; return 1 }
	Write-Host "Replacing $name in $($pkg.Folder) (driver $($pkg.Version))."
	if (Set-PackageFile $src $target $want) { Write-Host "$name replaced, SHA-256 $want verified."; return 0 }
	Write-Host "The SHA-256 of $name is not $want after the copy. Restoring the original."
	if (Set-PackageFile $saved $target $orig) { Write-Host "The original $name is back, SHA-256 $orig verified." } else { Write-Host "The original $name could NOT be restored. Copy it from $saved by hand." }
	1
}
function Invoke-Revert($name) {
	Test-FileName $name
	$pkg = Get-ActivePackage
	if (-not $pkg) { return 1 }
	$saved = Join-Path (Get-SavedDir $pkg.Version) $name
	if (-not (Test-Path -LiteralPath $saved -PathType Leaf) -or -not (Test-Path -LiteralPath "$saved.sha256")) { Write-Host "No saved original of $name for driver $($pkg.Version)."; return 1 }
	$orig = Read-SavedHash $saved
	if ((Get-Sha256 $saved) -ine $orig) { Write-Host "The saved original $saved does not match its SHA-256 $orig. Nothing was changed."; return 1 }
	$target = Join-Path $pkg.Folder $name
	if (Set-PackageFile $saved $target $orig) { Write-Host "$name restored, SHA-256 $orig verified."; return 0 }
	Write-Host "The SHA-256 of $name is not $orig after the copy."
	1
}
function Get-DriverFileStatus {   # one line per saved file: <version> <name> original|replaced|missing
	if (-not (Test-Path -LiteralPath $DATA)) { return }
	foreach ($v in @(Get-ChildItem -LiteralPath $DATA -Directory)) {
		foreach ($f in @(Get-ChildItem -LiteralPath $v.FullName -File | Where-Object { $_.Name -notlike '*.sha256' -and $_.Name -notlike '*.target' })) {
			$orig = Read-SavedHash $f.FullName
			$tf = "$($f.FullName).target"
			$target = $null
			if (Test-Path -LiteralPath $tf) { $target = (Get-Content -LiteralPath $tf -TotalCount 1).Trim() }
			if (-not $target -or -not (Test-Path -LiteralPath $target)) { $state = 'missing'; $cur = '-' }
			else { $cur = Get-Sha256 $target; if ($cur -ieq $orig) { $state = 'original' } else { $state = 'replaced' } }
			"$($v.Name) $($f.Name) $state original=$orig current=$cur"
		}
	}
}
if ($MyInvocation.InvocationName -ne '.') {   # dot-sourced (the tests do), only the functions are defined
	try {
		if ($Status) { Get-DriverFileStatus; exit 0 }
		elseif ($Revert) { exit (Invoke-Revert $Name) }
		elseif ($Name -and $Source) { exit (Invoke-Replace $Name $Source) }
		else { Write-Host 'usage: driver-file.ps1 -Name <file.dll> -Source <path> | -Revert -Name <file.dll> | -Status'; exit 2 }
	} catch { Write-Host "driver-file: $_"; exit 1 }
}
