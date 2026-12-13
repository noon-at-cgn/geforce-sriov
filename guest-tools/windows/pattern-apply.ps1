# pattern-apply.ps1 -Rows <rows.tsv> -Version <v> -In <file> -Out <file>
# Windows PowerShell 5.1 / PowerShell 7, no modules.
# A row's version is the installed version or its major: 580 matches 580.x.y, 58x matches 580.x to 589.x.
# A file whose code is not there (a row found another number of times; a newer driver build) is skipped: a warning on
# stderr, no output file, exit 0. Bytes at a site that are neither old nor new and a bad row are refused.
# Exit: 0 ok/already/skipped, 1 usage or I/O error, 2 refused, 3 no matching row.
param(
    [Parameter(Mandatory = $true)][string]$Rows,
    [Parameter(Mandatory = $true)][string]$Version,
    [Parameter(Mandatory = $true)][string]$In,
    [Parameter(Mandatory = $true)][string]$Out
)
$ErrorActionPreference = 'Stop'

if (-not ('PatternScan' -as [type])) {
Add-Type -TypeDefinition @'
public static class PatternScan {
    // True when a and b hold the same bytes.
    public static bool Same(byte[] a, byte[] b) {
        if (a.Length != b.Length) return false;
        for (int i = 0; i < a.Length; i++) if (a[i] != b[i]) return false;
        return true;
    }
    // Wildcard mask (true = any byte). Returns all (overlapping) match offsets.
    public static int[] Find(byte[] data, byte[] pat, bool[] wild) {
        var hits = new System.Collections.Generic.List<int>();
        int n = pat.Length, first = 0;
        while (first < n && wild[first]) first++;
        if (n == 0 || first == n) return hits.ToArray();
        byte fb = pat[first];
        int last = data.Length - n;
        for (int i = 0; i <= last; i++) {
            if (data[i + first] != fb) continue;
            bool ok = true;
            for (int j = 0; j < n; j++) {
                if (!wild[j] && data[i + j] != pat[j]) { ok = false; break; }
            }
            if (ok) hits.Add(i);
        }
        return hits.ToArray();
    }
}
'@
}

function Fail([int]$code, [string]$msg) { [Console]::Error.WriteLine($msg); exit $code }

function ParseHex([string]$s) {
    $t = @($s.Trim() -split '\s+' | Where-Object { $_ -ne '' })
    $b = New-Object 'byte[]' $t.Count
    $w = New-Object 'bool[]' $t.Count
    for ($i = 0; $i -lt $t.Count; $i++) {
        if ($t[$i] -eq '??') { $w[$i] = $true }
        else { $b[$i] = [Convert]::ToByte($t[$i], 16) }
    }
    return ,@($b, $w)
}

function Sha([byte[]]$d) {
    $h = [Security.Cryptography.SHA256]::Create()
    try { return ([BitConverter]::ToString($h.ComputeHash($d)) -replace '-', '').ToLower() } finally { $h.Dispose() }
}

try {
    $inPath = (Resolve-Path -LiteralPath $In).Path
    $name = [IO.Path]::GetFileName($inPath)
    $data = [IO.File]::ReadAllBytes($inPath)
    $lines = [IO.File]::ReadAllLines((Resolve-Path -LiteralPath $Rows).Path)
} catch { Fail 1 "pattern-apply: $($_.Exception.Message)" }

# Parse rows; index counts data rows (0-based) across the whole table.
$sel = @()
$idx = 0
foreach ($line in $lines) {
    if ($line.Trim() -eq '' -or $line.TrimStart().StartsWith('#')) { continue }
    $f = $line.Split("`t")
    if ($f.Count -lt 7) { Fail 1 "pattern-apply: row $idx has $($f.Count) fields, need 7" }
    # A row whose pattern is - names a file that needs no change (driver-files.ps1 reads it); it has nothing to apply.
    if ($f[2].Trim() -ne '-' -and ($f[1].Trim() -eq $Version -or ($Version.Split('.')[0] -like $f[1].Trim().Replace('x', '?'))) -and $name -like $f[0].Trim()) {
        $sel += [pscustomobject]@{ Index = $idx; Pat = $f[2]; At = [int]$f[3]; Old = $f[4]; New = $f[5]; Count = [int]$f[6] }
    }
    $idx++
}
if ($sel.Count -eq 0) { Fail 3 "pattern-apply: no row for version '$Version' and file '$name'" }

$work = [byte[]]$data.Clone()
$plans = @()
foreach ($r in $sel) {
    $p = ParseHex $r.Pat
    $old = (ParseHex $r.Old)[0]
    $new = (ParseHex $r.New)[0]
    if ($old.Length -ne $new.Length) { Fail 2 "row $($r.Index): old/new length differ" }
    if ($r.At -lt 0 -or $r.At + $old.Length -gt $p[0].Length) { Fail 2 "row $($r.Index): 'at' outside pattern" }
    for ($k = 0; $k -lt $old.Length; $k++) { if (-not $p[1][$r.At + $k]) { Fail 2 "row $($r.Index): the changed bytes must be wildcards in the pattern, so a rerun finds the new bytes" } }
    $hits = [PatternScan]::Find($data, $p[0], $p[1])
    if ($hits.Length -ne $r.Count) { [Console]::Error.WriteLine("warning: ${In}: row $($r.Index): $($hits.Length) matches, expected $($r.Count); skipping this file, it is left unchanged"); exit 0 }
    $nOld = 0; $nNew = 0
    foreach ($h in $hits) {
        $o = $h + $r.At
        $isOld = $true; $isNew = $true
        for ($k = 0; $k -lt $old.Length; $k++) {
            if ($data[$o + $k] -ne $old[$k]) { $isOld = $false }
            if ($data[$o + $k] -ne $new[$k]) { $isNew = $false }
        }
        if ($isOld) { $nOld++ } elseif ($isNew) { $nNew++ } else { Fail 2 "row $($r.Index): bytes at 0x$($o.ToString('x')) are neither old nor new; refused" }
    }
    if ($nOld -gt 0 -and $nNew -gt 0) { Fail 2 "row $($r.Index): mixed old/new sites; refused" }
    $plans += [pscustomobject]@{ Row = $r; Hits = $hits; New = $new; Already = ($nNew -gt 0 -and $nOld -eq 0); Len = $old.Length }
}

foreach ($pl in $plans) {
    if ($pl.Already) { continue }
    foreach ($h in $pl.Hits) {
        $o = $h + $pl.Row.At
        for ($k = 0; $k -lt $pl.Len; $k++) { $work[$o + $k] = $pl.New[$k] }
    }
}

try {
    [IO.File]::WriteAllBytes($Out, $work)
    $back = [IO.File]::ReadAllBytes($Out)
} catch { Fail 1 "pattern-apply: $($_.Exception.Message)" }

# $work differs from $data only at the planned sites, so one comparison covers stray and missing bytes
if (-not [PatternScan]::Same($back, $work)) { Remove-Item -LiteralPath $Out -Force; Fail 2 'verify failed: the written file is not the planned output' }

$shaIn = Sha $data
$shaOut = Sha $back
foreach ($pl in $plans) {
    $offs = ($pl.Hits | ForEach-Object { '0x' + ($_ + $pl.Row.At).ToString('x') }) -join ','
    $tag = ''
    if ($pl.Already) { $tag = ' already' }
    "$($pl.Row.Index) $($pl.Hits.Length) $offs $shaIn $shaOut$tag"
}
exit 0
