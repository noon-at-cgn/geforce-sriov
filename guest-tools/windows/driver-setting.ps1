# driver-setting.ps1: the guest setting of the NVIDIA vGPU display adapter(s) of a Windows guest: RMSetVgpuGspPluginOffloadMode=0.
#   powershell -ExecutionPolicy Bypass -File driver-setting.ps1 apply [-ForcePatch] [-SkipHags]   (run as administrator; install.cmd does this)
#   powershell -ExecutionPolicy Bypass -File driver-setting.ps1 status
# On an Ampere-only guest (unless -ForcePatch is set), NVIDIA's stock guest driver needs no guest patches or this DWORD, so apply skips it.
# Without this DWORD on Ada or Blackwell the adapter shows Code 43. It must be in the adapter's display-class key AND in the nvlddmkm service key.
# Windows gives every device instance (a new VF, another PCI slot) its own class key. apply writes the value into the class key of
# every NVIDIA display device Windows knows, present or not (MatchingDeviceId pci\ven_10de*), so going back to an earlier slot
# finds it; a device instance that Windows creates later has no value until the tools run again. Only present devices are
# restarted. apply works while the device shows Code 43. uninstall.cmd offers to remove the value (Invoke-GspRemove); without
# it the adapter shows Code 43 again.
# On a Blackwell vGPU bound to NVIDIA's 21.x vGPU driver (standard time-sliced and MIG-backed profiles alike),
# install.ps1 also enables hardware-accelerated GPU scheduling (HwSchMode=2) via Invoke-HagsApply. The previous
# value is saved once; uninstall puts it back (Invoke-HagsRestore). Older 0.6.0-0.6.4 installs also set
# RmDisableVgpuHwsBypass=1; upgrading to 0.6.5+ or uninstalling restores any tool-managed legacy entry.
param(
	[ValidateSet('apply', 'status')][string]$Action,
	[switch]$ForcePatch,
	[switch]$SkipHags
)
$ErrorActionPreference = 'Stop'
$NAME = 'RMSetVgpuGspPluginOffloadMode'
$SVC = 'HKLM:\SYSTEM\CurrentControlSet\Services\nvlddmkm'
$CLASS = 'HKLM:\SYSTEM\CurrentControlSet\Control\Class\{4d36e968-e325-11ce-bfc1-08002be10318}'   # the display adapter class
# GPU scheduling on a Blackwell vGPU with a 21.x driver (both standard time-sliced and MIG-backed profiles):
# Keep hardware-accelerated GPU scheduling on (HwSchMode=2), enabling DLSS Frame Generation and Windows 11
# desktop stability when paired with the host's GB20x GFXP preemption fix and VF BAR0 HWS responder.
# Windows reads HwSchMode at boot, so a change needs a restart.
$HAGS_VALUES = @(
	[pscustomobject]@{ Key = 'HKLM:\SYSTEM\CurrentControlSet\Control\GraphicsDrivers'; Name = 'HwSchMode'; Value = 2 }
)
# Legacy scheduling values written by 0.6.0-0.6.4 guest tools. Retained here so upgrading to 0.6.5+ or
# uninstalling a 0.6.0-0.6.4 hags.xml restores any tool-managed value cleanly instead of orphaning it.
$HAGS_LEGACY_VALUES = @(
	[pscustomobject]@{ Key = "$SVC\Parameters"; Name = 'RmDisableVgpuHwsBypass'; Value = 1 }
)
$HAGS_SENTENCE = 'The tools turned hardware-accelerated GPU scheduling on (HwSchMode=2) because a Blackwell vGPU with a 21.x driver is present; this guest-wide setting affects every adapter.'
$HAGS_OFF_SENTENCE = 'The tools turned hardware-accelerated GPU scheduling off (HwSchMode=1) because a Blackwell vGPU with a 21.x driver is present; this guest-wide setting affects every adapter.'
function Get-RegVal($path, $name) { (Get-ItemProperty -LiteralPath $path -Name $name -ErrorAction SilentlyContinue).$name }
function Set-RegVal($path, $name, $value, $type) {
	if (-not (Test-Path -LiteralPath $path)) { New-Item -Path $path -Force | Out-Null }   # only for a missing key: -Force on an existing key clears its subkeys
	Set-ItemProperty -LiteralPath $path -Name $name -Value $value -Type $type
}
function Remove-RegVal($path, $name) { Remove-ItemProperty -LiteralPath $path -Name $name -ErrorAction SilentlyContinue }
function Get-RegSubkeys($path) { Get-ChildItem -LiteralPath $path -ErrorAction SilentlyContinue | ForEach-Object { $_.PSChildName } }
function Test-NvClassKey($classKey) {   # excludes Microsoft Basic Display Adapter class keys (MatchingDeviceId PCI\CC_0300, ProviderName Microsoft, basicdisplay.inf / display.inf)
	if (-not $classKey) { return $false }
	$matchId = "$(Get-RegVal $classKey 'MatchingDeviceId')"
	if ($matchId) { return ($matchId -like 'pci\ven_10de*') }
	$provider = "$(Get-RegVal $classKey 'ProviderName')"
	if ($provider) { return ($provider -like '*NVIDIA*') }
	$infPath = "$(Get-RegVal $classKey 'InfPath')"
	if ($infPath -and $infPath -match '(?:^|[\\/])(?:basic)?display\.inf$') { return $false }
	$svc = "$(Get-RegVal $classKey 'Service')"
	if ($svc -and $svc -ieq 'BasicDisplay') { return $false }
	$desc = "$(Get-RegVal $classKey 'DriverDesc')"
	if ($desc -and $desc -like '*Basic Display*') { return $false }
	$true
}
function Resolve-NvClassKey($instanceId, $hwIds, [switch]$SkipFallback) {
	if ($instanceId) {
		$enumDrv = Get-RegVal ('HKLM:\SYSTEM\CurrentControlSet\Enum\' + $instanceId) 'Driver'
		if ($enumDrv) {
			$cand = 'HKLM:\SYSTEM\CurrentControlSet\Control\Class\' + $enumDrv
			if (Test-NvClassKey $cand) { return $cand }
			return $null
		}
	}
	if ($SkipFallback) { return $null }
	$idPatterns = @()
	foreach ($h in @($hwIds)) {
		if ("$h" -match '^(PCI\\VEN_10DE&DEV_[0-9A-Fa-f]{4})') { $idPatterns += $Matches[1] }
	}
	if ("$instanceId" -match '^(PCI\\VEN_10DE&DEV_[0-9A-Fa-f]{4})') { $idPatterns += $Matches[1] }
	$idPatterns = @($idPatterns | Select-Object -Unique)
	if (-not $idPatterns.Count) { return $null }
	foreach ($k in @(Get-NvClassKeys)) {
		$m = "$(Get-RegVal $k 'MatchingDeviceId')"
		foreach ($pat in $idPatterns) {
			if ($m -like "$pat*") { return $k }
		}
	}
	$null
}
function Get-NvDisplayDevices {   # present NVIDIA display devices (also with Code 43 or pending-reboot without DEVPKEY_Device_Driver)
	param([switch]$IncludeUnbound)
	$pnpDevs = @(Get-PnpDevice -Class Display -PresentOnly -ErrorAction SilentlyContinue | Where-Object {
		$_.InstanceId -like 'PCI\VEN_10DE*' -and "$($_.Class)" -notin 'MEDIA', 'USB', 'System', 'AudioEndpoint'
	})
	if ($IncludeUnbound) {
		$seenIds = @{}
		foreach ($d in $pnpDevs) { if ($d.InstanceId) { $seenIds[$d.InstanceId] = $true } }
		$extra = @(Get-PnpDevice -PresentOnly -ErrorAction SilentlyContinue | Where-Object {
			$_.InstanceId -like 'PCI\VEN_10DE*' -and
			-not $seenIds.ContainsKey($_.InstanceId) -and
			"$($_.Class)" -notin 'MEDIA', 'USB', 'System', 'AudioEndpoint' -and (
				"$($_.Class)" -in 'Display', 'Unknown', '' -or
				"$($_.InstanceId)" -match 'DEV_(?:2[02-8B-Fb-f][0-9A-Fa-f]{2})'
			)
		})
		if ($extra.Count) { $pnpDevs = @($pnpDevs) + @($extra) }
	}
	foreach ($d in $pnpDevs) {
		$drv = (Get-PnpDeviceProperty -InstanceId $d.InstanceId -KeyName DEVPKEY_Device_Driver -ErrorAction SilentlyContinue).Data
		$classKey = if ($drv) { 'HKLM:\SYSTEM\CurrentControlSet\Control\Class\' + $drv } else { $null }
		$nonNvBound = $false
		if ($classKey -and -not (Test-NvClassKey $classKey)) { $classKey = $null; $nonNvBound = $true }
		if (-not $classKey -and -not $nonNvBound) {
			$hwIds = (Get-PnpDeviceProperty -InstanceId $d.InstanceId -KeyName DEVPKEY_Device_HardwareIds -ErrorAction SilentlyContinue).Data
			$classKey = Resolve-NvClassKey $d.InstanceId $hwIds -SkipFallback:($d.ConfigManagerErrorCode -eq 28)
		}
		if (-not $classKey -and -not $IncludeUnbound) { continue }   # no driver installed on this device yet
		[pscustomobject]@{ InstanceId = $d.InstanceId; Name = $d.FriendlyName; Status = "$($d.Status)"; ClassKey = $classKey }
	}
}
function Get-NvClassKeys {   # the class key of every NVIDIA display device instance Windows knows, present or not
	foreach ($n in @(Get-RegSubkeys $CLASS)) {
		if ($n -notmatch '^\d{4}$') { continue }   # 0000, 0001...; not Properties
		if ("$(Get-RegVal "$CLASS\$n" 'MatchingDeviceId')" -like 'pci\ven_10de*') { "$CLASS\$n" }
	}
}
function Get-GuestKeys($devs) {   # the service key, the present devices' class keys and every other NVIDIA class key, each once
	$seen = @{}   # case-insensitive, like registry paths
	foreach ($k in @($SVC) + @($devs | ForEach-Object { $_.ClassKey }) + @(Get-NvClassKeys)) {
		if ($k -and -not $seen.ContainsKey($k)) { $seen[$k] = $true; $k }
	}
}
function Restart-NvDevice($id) {
	$prevEap = $ErrorActionPreference
	$ErrorActionPreference = 'Continue'
	try {
		$o = & pnputil.exe /restart-device "$id" 2>&1
		if ($LASTEXITCODE -ne 0) { throw "pnputil /restart-device failed ($LASTEXITCODE): $o" }
	} finally { $ErrorActionPreference = $prevEap }
}
function Test-BlackwellDevice($d) {   # the Blackwell PCI ID range of the host device table (2b00 to 2fff): the vGPU ID 2BB5 and native IDs alike
	"$($d.InstanceId)" -match '^PCI\\VEN_10DE&DEV_2[B-F][0-9A-F]{2}(?:&|\\|$)'
}
function Get-HagsSentenceForValues($values) {
	$hw = $values | Where-Object Name -eq 'HwSchMode' | Select-Object -First 1
	if ($hw -and $hw.Value -eq 1) { $HAGS_OFF_SENTENCE } else { $HAGS_SENTENCE }
}
function Test-AmpereDevice($d) {   # Ampere PCI IDs: GA10x (2200 to 22ff, 2400 to 25ff; excludes 2300 to 23ff Hopper) and GA100 (20b0 to 20ff)
	"$($d.InstanceId)" -match '^PCI\\VEN_10DE&DEV_(?:2[245][0-9A-F]{2}|20[B-F][0-9A-F])(?:&|\\|$)'
}
function Test-AmpereOnlyDevices {   # at least one detected NVIDIA display device, and every one is Ampere
	param($Devs)
	$raw = if ($PSBoundParameters.ContainsKey('Devs')) { $Devs } else { Get-NvDisplayDevices }
	$list = @($raw | Where-Object { $null -ne $_ })
	if (-not $list.Count) { return $false }
	foreach ($d in $list) {
		if (-not (Test-AmpereDevice $d)) { return $false }
	}
	$true
}
function Test-DwordIs($cur, [uint32]$want) { $null -ne $cur -and ([uint32]([int64]$cur -band 0xFFFFFFFFL)) -eq $want }
function Get-GuestDwords($devs) {   # the DWORDs to hold: the GSP offload setting (Rm4598628 is Linux-only)
	@([pscustomobject]@{ Name = $NAME; Value = [uint32]0 })
}

function Get-ObjProp($obj, $prop) {
	if ($null -eq $obj) { return $null }
	$p = $obj.PSObject.Properties[$prop]
	if ($p) { $p.Value }
}

function Get-VideoControllerDriverPaths($infName) {
	try {
		foreach ($c in @(Get-CimInstance Win32_VideoController -ErrorAction SilentlyContinue)) {
			if ("$($c.InfFilename)" -ieq "$infName" -and $c.InstalledDisplayDrivers) {
				"$($c.InstalledDisplayDrivers)"
			}
		}
	} catch {}
}
function Invoke-PnpUtilEnumDrivers {
	$prevEap = $ErrorActionPreference
	$ErrorActionPreference = 'Continue'
	try {
		$o = & pnputil.exe /enum-drivers 2>&1
		if ($LASTEXITCODE -ne 0) { throw "pnputil /enum-drivers failed ($LASTEXITCODE)" }
		@($o | ForEach-Object { "$_" })
	} finally { $ErrorActionPreference = $prevEap }
}
function Test-GridInfPackage {   # fast zero-DISM check whether $InfName is NVIDIA's vGPU package (nvgridsw.inf)
	param(
		[string]$InfName,
		[string]$ClassKey,
		[hashtable]$Cache
	)
	if (-not $InfName) { return $false }
	# 1. Primary (<5 ms): direct INF inspection under %SystemRoot%\INF\$InfName (first ~150 lines) or DriverStore path in registry / Win32_VideoController.
	if ($env:SystemRoot) {
		$infFile = Join-Path (Join-Path $env:SystemRoot 'INF') $InfName
		if (Test-Path -LiteralPath $infFile -PathType Leaf) {
			try {
				$lines = @(Get-Content -LiteralPath $infFile -TotalCount 150 -ErrorAction Stop)
				if ($lines.Count -gt 0) {
					return (($lines -join "`n") -match 'nvgridsw\.(?:cat|inf)')
				}
			} catch {}
		}
	}
	if ($ClassKey) {
		foreach ($valName in 'InstalledDisplayDrivers', 'DriverStorePath') {
			$v = Get-RegVal $ClassKey $valName
			if ($v) {
				$joined = @($v) -join "`n"
				if ($joined -match 'FileRepository[\\/]nvgridsw\.inf_') { return $true }
				if ($joined -match 'FileRepository[\\/][^\\/]+\.inf_') { return $false }
			}
		}
	}
	$vcPaths = @(Get-VideoControllerDriverPaths $InfName)
	if ($vcPaths.Count -gt 0) {
		$joined = $vcPaths -join "`n"
		if ($joined -match 'FileRepository[\\/]nvgridsw\.inf_') { return $true }
		if ($joined -match 'FileRepository[\\/][^\\/]+\.inf_') { return $false }
	}
	# 2. Secondary (~50 ms): inbox pnputil /enum-drivers, locale-independent blank-line stanzas (match filenames only, never English header labels).
	$pnpLines = $null
	if ($null -ne $Cache -and $Cache.ContainsKey('pnpLines')) {
		$pnpLines = $Cache['pnpLines']
	} else {
		try {
			$pnpLines = @(Invoke-PnpUtilEnumDrivers)
		} catch {
			$pnpLines = @()
		}
		if ($null -ne $Cache) { $Cache['pnpLines'] = $pnpLines }
	}
	if ($pnpLines.Count -gt 0) {
		$raw = $pnpLines -join "`n"
		$stanzas = @($raw -split '(?:\r?\n){2,}' | Where-Object { $_ -match '\.inf(?![A-Za-z0-9_.-])' })
		if ($stanzas.Count -gt 0) {
			$infPat = '(?<![A-Za-z0-9_.-])' + [regex]::Escape($InfName) + '(?![A-Za-z0-9_.-])'
			foreach ($stanza in $stanzas) {
				if ($stanza -match $infPat -and $stanza -match '(?:^|[\s\\/:])nvgridsw\.inf(?![A-Za-z0-9_.-])') { return $true }
			}
			return $false
		}
	}
	# 3. Last-resort fallback: Get-WindowsDriver -Online (DISM), only when neither direct INF/DriverStore nor pnputil could determine.
	$gridInfs = $null
	if ($null -ne $Cache -and $Cache.ContainsKey('gridInfs')) {
		$gridInfs = $Cache['gridInfs']
	} else {
		try {
			$gridInfs = @(Get-WindowsDriver -Online | Where-Object { $_.OriginalFileName -match '(?:^|[\\/])nvgridsw\.inf$' } | ForEach-Object Driver)
		} catch {
			Write-Warning "Cannot query installed driver packages (Get-WindowsDriver failed: $_); skipping hardware-accelerated GPU scheduling check."
			if ($null -ne $Cache) { $Cache['dismError'] = "$_" }
			$gridInfs = @()
		}
		if ($null -ne $Cache) { $Cache['gridInfs'] = $gridInfs }
	}
	($gridInfs -contains $InfName)
}
function Get-HagsQualifyingDevices {   # present Blackwell adapters (also with Code 43) bound to NVIDIA's 21.x vGPU driver package
	param(
		$Devs,
		[string]$ExpectedVersion,
		[hashtable]$Cache
	)
	if ($null -eq $Cache) { $Cache = @{} }
	$expect21x = "$ExpectedVersion" -match '^62\d\.'
	foreach ($d in @($Devs)) {
		if (-not (Test-BlackwellDevice $d)) { continue }
		# When install.ps1 just installed a 62x vGPU driver from the disc and setup.exe returned reboot-pending (1/3010),
		# the registry may still hold the previous driver version (e.g. 582.53) or an empty DriverVersion/InfPath until reboot.
		if ($expect21x) { $d; continue }
		if (-not $d.ClassKey) { continue }
		# This adapter's own driver, not another NVIDIA package on the guest. 32.0.16.2140 means 621.40 (21.x), 32.0.15.8253 582.53 (19.x).
		if ((Get-RegVal $d.ClassKey 'DriverVersion') -notmatch '^\d+\.\d+\.\d*6\.2\d{3}$') { continue }
		# The bound INF decides, not the ID: a consumer or passthrough driver of the same version is not NVIDIA's vGPU driver.
		$inf = Get-RegVal $d.ClassKey 'InfPath'
		if (-not $inf) { Write-Warning "Cannot identify the NVIDIA driver package for $($d.InstanceId)."; continue }
		if (Test-GridInfPackage $inf $d.ClassKey $Cache) { $d }
	}
}
function Test-HagsNeeded {   # a present Blackwell adapter (also with Code 43) bound to NVIDIA's 21.x vGPU driver package
	param(
		$Devs,
		[string]$ExpectedVersion,
		[hashtable]$Cache
	)
	[bool]@(Get-HagsQualifyingDevices $Devs -ExpectedVersion $ExpectedVersion -Cache $Cache).Count
}
function Get-HagsSkipReason {   # human-readable explanation why present Blackwell adapter(s) did not qualify for HAGS
	param(
		$BlackwellDevs,
		[string]$ExpectedVersion,
		[hashtable]$Cache
	)
	if ($null -eq $Cache) { $Cache = @{} }
	$reasons = @()
	foreach ($d in @($BlackwellDevs)) {
		if (-not $d.ClassKey) {
			$reasons += "$($d.InstanceId): display class key is not yet bound in registry"
			continue
		}
		$ver = Get-RegVal $d.ClassKey 'DriverVersion'
		if (-not $ver) {
			$reasons += "$($d.InstanceId): DriverVersion is empty/not yet bound in registry"
			continue
		}
		if ("$ver" -notmatch '^\d+\.\d+\.\d*6\.2\d{3}$') {
			$reasons += "$($d.InstanceId): detected DriverVersion $ver (requires 21.x / 62x vGPU driver)"
			continue
		}
		$inf = Get-RegVal $d.ClassKey 'InfPath'
		if (-not $inf) {
			$reasons += "$($d.InstanceId): InfPath is missing in registry (DriverVersion $ver)"
			continue
		}
		if ($Cache.ContainsKey('dismError') -and $Cache['dismError']) {
			$reasons += "$($d.InstanceId): driver package check failed for $inf ($($Cache['dismError']))"
		} else {
			$reasons += "$($d.InstanceId): bound INF '$inf' (DriverVersion $ver) is not NVIDIA's vGPU package (nvgridsw.inf)"
		}
	}
	if ($reasons.Count) { $reasons -join '; ' } else { 'no qualifying Blackwell 21.x vGPU adapter detected' }
}
function Get-HagsRecord {   # the values as the tools found them, saved once before the first write
	Join-Path (Join-Path $env:ProgramData 'geforce-sriov') 'hags.xml'
}
function Get-RegTyped($path, $name) {   # Kind and raw Value, or nothing when the value is absent
	if (-not (Test-Path -LiteralPath $path)) { return }
	$key = Get-Item -LiteralPath $path
	try {
		if ($key.GetValueNames() -contains $name) {
			[pscustomobject]@{
				Kind = "$($key.GetValueKind($name))"
				Value = $key.GetValue($name, $null, [Microsoft.Win32.RegistryValueOptions]::DoNotExpandEnvironmentNames)
			}
		}
	} finally { $key.Dispose() }
}
function Get-HagsCurrent($values = $HAGS_VALUES) { $c = @{}; foreach ($v in $values) { $c[$v.Name] = Get-RegTyped $v.Key $v.Name }; $c }
function Test-HagsValue($v, $cur) { $null -ne $cur -and $cur.Kind -eq 'DWord' -and $cur.Value -eq $v.Value }
function Test-HagsSet($current, $values = $HAGS_VALUES) { -not @($values | Where-Object { -not (Test-HagsValue $_ $current[$_.Name]) }).Count }
function Test-HagsLegacyRecorded($record = (Get-HagsRecord)) {
	if (-not $record -or -not (Test-Path -LiteralPath $record)) { return $false }
	$legacyNames = @($HAGS_LEGACY_VALUES | ForEach-Object { $_.Name })
	foreach ($p in @(Import-Clixml -LiteralPath $record)) {
		if ($legacyNames -contains $p.Name) { return $true }
	}
	$false
}
function Get-HagsAction($needed, $undo, $recorded, $current, $values = $HAGS_VALUES, $record = (Get-HagsRecord)) {
	if ($undo) {
		if ($recorded) { return 'restore' }
	} elseif ($needed -and (-not (Test-HagsSet $current $values) -or ($recorded -and (Test-HagsLegacyRecorded $record)))) { return 'apply' }
}
function Get-HagsExpectedValue($v, $savedEntry) {
	$target = Get-ObjProp $savedEntry 'Target'
	if ($null -ne $target) {
		[pscustomobject]@{ Key = $v.Key; Name = $v.Name; Value = $target }
	} elseif ($v.Name -eq 'HwSchMode') {
		# Legacy v0.6.0 hags.xml records predate Target and always wrote HwSchMode=1.
		[pscustomobject]@{ Key = $v.Key; Name = $v.Name; Value = 1 }
	} else { $v }
}
function Save-HagsRecord($record, $current, $values = $HAGS_VALUES) {
	$found = foreach ($v in $values) {
		$c = $current[$v.Name]
		if (-not $c) { [pscustomobject]@{ Name = $v.Name; Kind = 'Absent'; Target = $v.Value }; continue }
		if ($c.Kind -eq 'Unknown' -or $null -eq $c.Value) { throw "Cannot save the current $($v.Name) value." }
		[pscustomobject]@{ Name = $v.Name; Kind = $c.Kind; Value = $c.Value; Target = $v.Value }
	}
	New-Item -ItemType Directory -Force -Path (Split-Path -Parent $record) | Out-Null
	$part = "$record.$([guid]::NewGuid().ToString('N')).part"
	try {
		$found | Export-Clixml -LiteralPath $part   # one object per value (-InputObject would store one list)
		Move-Item -LiteralPath $part -Destination $record -Force
	} finally { Remove-Item -LiteralPath $part -ErrorAction SilentlyContinue }
}
function Test-HagsPrevious($p, $cur) {   # the value reads as the saved one (Absent: no value)
	if ($p.Kind -eq 'Absent') { return $null -eq $cur }
	$null -ne $cur -and $cur.Kind -eq $p.Kind -and (@($cur.Value) -join "`n") -ceq (@($p.Value) -join "`n")
}
function Restore-HagsEntry($v, $p) {   # unchanged, kept (user-edited), restored, or failed
	$expected = Get-HagsExpectedValue $v $p
	$cur = Get-RegTyped $v.Key $v.Name
	# Already equal to the saved previous value: skip writing and do not report as restored.
	if (Test-HagsPrevious $p $cur) { return 'unchanged' }
	# Read again: a value the user changed after the tools set it is the user's.
	if (-not (Test-HagsValue $expected $cur)) { return 'kept' }
	switch ($p.Kind) {
		'Absent' { Remove-RegVal $v.Key $v.Name }
		'Binary' { Set-RegVal $v.Key $v.Name ([byte[]]$p.Value) Binary }
		'MultiString' { Set-RegVal $v.Key $v.Name ([string[]]$p.Value) MultiString }
		default { Set-RegVal $v.Key $v.Name $p.Value $p.Kind }
	}
	if (Test-HagsPrevious $p (Get-RegTyped $v.Key $v.Name)) { 'restored' } else { 'failed' }
}
function Update-HagsRecordTargets($record, $values, $current = $null) {   # preserve saved originals while updating Target and retiring legacy entries on upgrade
	$script:hagsLegacyRestored = @()
	$script:hagsLegacyKept = @()
	$script:hagsLegacyFailed = @()
	$entries = @(Import-Clixml -LiteralPath $record)
	$allValues = @($HAGS_VALUES) + @($HAGS_LEGACY_VALUES)
	$changed = $false
	$updated = @()
	$seenNames = @{}
	foreach ($p in $entries) {
		if ($p.Name) { $seenNames[$p.Name] = $true }
		$v = $values | Where-Object Name -eq $p.Name | Select-Object -First 1
		if (-not $v) {
			$lv = $HAGS_LEGACY_VALUES | Where-Object Name -eq $p.Name | Select-Object -First 1
			if ($lv) {
				switch (Restore-HagsEntry $lv $p) {
					'restored' { $script:hagsLegacyRestored += $p.Name; $changed = $true }
					'kept' { $script:hagsLegacyKept += $p.Name; $changed = $true }
					'unchanged' { $changed = $true }
					'failed' { $script:hagsLegacyFailed += $p.Name; $updated += $p }
				}
				continue
			}
			$updated += $p
			continue
		}
		$base = $allValues | Where-Object Name -eq $p.Name | Select-Object -First 1
		if (-not $base) { $base = $v }
		$oldTarget = (Get-HagsExpectedValue $base $p).Value
		if ($oldTarget -ne $v.Value -or $null -eq (Get-ObjProp $p 'Target')) {
			$changed = $true
			if ($p.Kind -eq 'Absent') { $updated += [pscustomobject]@{ Name = $p.Name; Kind = 'Absent'; Target = $v.Value } }
			else { $updated += [pscustomobject]@{ Name = $p.Name; Kind = $p.Kind; Value = $p.Value; Target = $v.Value } }
		} else { $updated += $p }
	}
	foreach ($v in $values) {
		if (-not $seenNames.ContainsKey($v.Name)) {
			$c = if ($null -ne $current) { $current[$v.Name] } else { Get-RegTyped $v.Key $v.Name }
			$changed = $true
			if (-not $c) { $updated += [pscustomobject]@{ Name = $v.Name; Kind = 'Absent'; Target = $v.Value } }
			else { $updated += [pscustomobject]@{ Name = $v.Name; Kind = $c.Kind; Value = $c.Value; Target = $v.Value } }
		}
	}
	if (-not $changed) { return }
	if (-not $updated.Count) { Remove-Item -LiteralPath $record -ErrorAction SilentlyContinue; return }
	$part = "$record.$([guid]::NewGuid().ToString('N')).part"
	try {
		$updated | Export-Clixml -LiteralPath $part
		Move-Item -LiteralPath $part -Destination $record -Force
	} finally { Remove-Item -LiteralPath $part -ErrorAction SilentlyContinue }
}
function Invoke-HagsApply($record, $recorded, $current, $values = $HAGS_VALUES) {   # the names of the values that do not read back as set (or legacy values that failed to restore)
	$script:hagsLegacyRestored = @()
	$script:hagsLegacyKept = @()
	$script:hagsLegacyFailed = @()
	# Save before writing, and only once: a second install must not save the tools' own values as the originals.
	if (-not $recorded) { Save-HagsRecord $record $current $values }
	else { Update-HagsRecordTargets $record $values $current }
	foreach ($v in $values) { if (-not (Test-HagsValue $v $current[$v.Name])) { Set-RegVal $v.Key $v.Name $v.Value DWord } }
	foreach ($v in $values) { if (-not (Test-HagsValue $v (Get-RegTyped $v.Key $v.Name))) { $v.Name } }
	foreach ($n in $script:hagsLegacyFailed) { $n }
}
function Invoke-HagsRestore($record) {   # Restored, Kept (changed since the tools set it) and Failed (did not read back) value names
	$r = [pscustomobject]@{ Restored = @(); Kept = @(); Failed = @() }
	$allValues = @($HAGS_VALUES) + @($HAGS_LEGACY_VALUES)
	foreach ($p in @(Import-Clixml -LiteralPath $record)) {
		$v = $allValues | Where-Object Name -eq $p.Name | Select-Object -First 1
		if (-not $v) { $r.Kept += $p.Name; continue }
		switch (Restore-HagsEntry $v $p) {
			'restored' { $r.Restored += $p.Name }
			'kept' { $r.Kept += $p.Name }
			'failed' { $r.Failed += $p.Name }
		}
	}
	if (-not $r.Failed.Count) { Remove-Item -LiteralPath $record }   # kept on a failure, so another uninstall can try again
	$r
}
function Format-HagsValue($cur) {
	if (-not $cur) { 'absent (default)' } elseif ($cur.Kind -eq 'DWord') { "DWORD $($cur.Value)" } else { "not a DWORD ($($cur.Kind))" }
}
function Get-HagsStatus {
	$current = Get-HagsCurrent
	$record = Get-HagsRecord
	$saved = Test-Path -LiteralPath $record
	$savedByName = @{}
	if ($saved) {
		foreach ($p in @(Import-Clixml -LiteralPath $record)) {
			if ($p.Name) { $savedByName[$p.Name] = $p }
		}
	}
	$expectedValues = @()
	foreach ($v in $HAGS_VALUES) {
		$exp = if ($saved -and $savedByName.ContainsKey($v.Name)) { Get-HagsExpectedValue $v $savedByName[$v.Name] } else { $v }
		$expectedValues += $exp
		$owner = if (-not $saved -or -not $savedByName.ContainsKey($v.Name)) { 'not managed by the tools' }
			elseif (Test-HagsValue $exp $current[$v.Name]) { 'set by the tools, previous value saved' }
			else { 'changed since install, previous value saved' }
		"$($v.Name)`: $(Format-HagsValue $current[$v.Name]); $owner"
	}
	foreach ($lv in $HAGS_LEGACY_VALUES) {
		$cur = Get-RegTyped $lv.Key $lv.Name
		$inRecord = $saved -and $savedByName.ContainsKey($lv.Name)
		if ($null -eq $cur -and -not $inRecord) { continue }
		$exp = if ($inRecord) { Get-HagsExpectedValue $lv $savedByName[$lv.Name] } else { $lv }
		$owner = if (-not $inRecord) { 'not managed by the tools' }
			elseif (Test-HagsValue $exp $cur) { 'set by the tools, previous value saved' }
			else { 'changed since install, previous value saved' }
		"$($lv.Name)`: $(Format-HagsValue $cur); $owner"
	}
	if ($saved -and (Test-HagsSet $current $expectedValues)) { Get-HagsSentenceForValues $expectedValues }
}
function Test-GuestDwordsNeeded($devs) {   # any key that does not hold every DWORD it should
	foreach ($t in @(Get-GuestKeys $devs)) {
		foreach ($w in @(Get-GuestDwords $devs)) { if (-not (Test-DwordIs (Get-RegVal $t $w.Name) $w.Value)) { return $true } }
	}
	$false
}
function Invoke-GspApply([switch]$ForcePatch, [switch]$SkipHags, [switch]$IncludeUnbound) {
	$devs = @(Get-NvDisplayDevices -IncludeUnbound:$IncludeUnbound)
	if (-not $devs.Count) { Write-Host 'No NVIDIA display adapter with an installed driver was found. Install the NVIDIA vGPU guest driver first, then run this again.'; return 1 }
	if (-not $ForcePatch -and (Test-AmpereOnlyDevices $devs)) {
		Write-Host "Ampere-only NVIDIA GPU detected: NVIDIA's stock guest driver needs no guest patches on Ampere. Skipping $NAME (pass -ForcePatch to apply it anyway)."
		return 0
	}
	$changed = @{}
	foreach ($t in @(Get-GuestKeys $devs)) {
		foreach ($w in @(Get-GuestDwords $devs)) {
			if (Test-DwordIs (Get-RegVal $t $w.Name) $w.Value) { continue }   # idempotent: already set, nothing to write
			Set-RegVal $t $w.Name $w.Value DWord; $changed[$t] = $true
			Write-Host ('Set {0}=0x{1:x} in {2}' -f $w.Name, $w.Value, $t)
		}
	}
	if (-not $changed.Count) { Write-Host "$((@(Get-GuestDwords $devs) | ForEach-Object { $_.Name }) -join ', ') already set in every key." }
	if (-not $SkipHags -and (Test-HagsNeeded $devs)) {
		$record = Get-HagsRecord
		$recorded = Test-Path -LiteralPath $record
		$current = Get-HagsCurrent
		$hagsAction = Get-HagsAction $true $false $recorded $current $HAGS_VALUES $record
		if ($hagsAction -eq 'apply') {
			$wasSet = Test-HagsSet $current $HAGS_VALUES
			$failed = @(Invoke-HagsApply $record $recorded $current $HAGS_VALUES)
			if ($failed.Count) {
				Write-Host "$($failed -join ' and ') did not read back as set, so Blackwell GPU scheduling is not configured. Run driver-setting.ps1 apply again."
				return 1
			}
			if (-not $wasSet) {
				Write-Host $HAGS_SENTENCE
				if ($script:hagsLegacyRestored.Count) {
					Write-Host "Restored legacy $($script:hagsLegacyRestored -join ', ')."
				}
				Write-Host 'Restart Windows to apply HwSchMode=2.'
			} elseif ($script:hagsLegacyRestored.Count) {
				Write-Host "Restored legacy $($script:hagsLegacyRestored -join ', '). Restart Windows to apply."
			}
		}
	}
	# a present device is restarted when its key or the service key changed, or it is not OK; one that cannot be restarted is not a
	# failure: the setting is in the registry and a computer restart applies it
	foreach ($d in $devs) {
		$keyChanged = [bool]($d.ClassKey -and $changed.ContainsKey($d.ClassKey))
		if (-not $keyChanged -and -not $changed.ContainsKey($SVC) -and $d.Status -eq 'OK') { Write-Host "$($d.Name): status OK, not restarted."; continue }
		try { Restart-NvDevice $d.InstanceId; Write-Host "$($d.Name): restarted." } catch { Write-Host "$($d.Name): could not be restarted ($_). Restart the computer to apply the setting." }
	}
	foreach ($d in @(Get-NvDisplayDevices -IncludeUnbound:$IncludeUnbound)) { Write-Host "$($d.Name): status $($d.Status)" }
	0
}
function Test-GspPresent {   # any key that holds the value
	foreach ($t in @(Get-GuestKeys @(Get-NvDisplayDevices))) { if ($null -ne (Get-RegVal $t $NAME)) { return $true } }
	$false
}
function Invoke-GspRemove {   # removes the setting from every key apply writes (plus any legacy Rm4598628 from older installs)
	foreach ($t in @(Get-GuestKeys @(Get-NvDisplayDevices))) {
		foreach ($n in $NAME, 'Rm4598628') { if ($null -ne (Get-RegVal $t $n)) { Remove-RegVal $t $n; Write-Host "Removed $n from $t" } }
	}
	0
}
function Get-GspStatus { Get-NvDisplayDevices | ForEach-Object { $cv = if ($_.ClassKey) { Get-RegVal $_.ClassKey $NAME } else { 'unbound' }; "$($_.Name) status=$($_.Status) class=$cv" }; "nvlddmkm=$(Get-RegVal $SVC $NAME)" }
switch ($Action) {
	'apply' { exit (Invoke-GspApply -ForcePatch:$ForcePatch -SkipHags:$SkipHags) }
	'status' { Get-GspStatus; Get-HagsStatus }
}
