# Only for trusted commands in a disposable guest. The caller supplies a
# random directory name. No user command is interpolated into PowerShell.
param([string]$JobName, [switch]$Prepare)
$ErrorActionPreference = 'Stop'
if ($JobName -notmatch '^dg[a-z0-9]{12}$') { throw 'Invalid job' }
$root = "C:\dgvm\$JobName"
if ($Prepare) {
    New-Item -Type Directory $root | Out-Null
    icacls.exe $root /inheritance:r /grant:r '*S-1-5-18:(OI)(CI)F' '*S-1-5-32-544:(OI)(CI)F' | Out-Null
    if ($LASTEXITCODE) { throw 'Cannot protect command inputs' }
    return
}
$work = "$root\work"
$plan = Get-Content "$root\plan.json" -Raw -Encoding UTF8 | ConvertFrom-Json
if ($plan.windows_version -and [Environment]::OSVersion.Version.ToString(3) -ne $plan.windows_version) {
    throw "Windows version mismatch. Expected $($plan.windows_version), found $([Environment]::OSVersion.Version.ToString(3))"
}
$password = [System.Security.SecureString]::new()
foreach ($character in ("aA1!" + [guid]::NewGuid().ToString('N')).ToCharArray()) {
    $password.AppendChar($character)
}
$password.MakeReadOnly()
$user = New-LocalUser -Name $JobName -Password $password
try {
    $group = Get-LocalGroup -SID 'S-1-5-32-545'
    if (!(Get-LocalGroupMember -Group $group | Where-Object { $_.SID -eq $user.SID })) {
        Add-LocalGroupMember -Group $group -Member $user
    }
    New-Item -Type Directory $work | Out-Null
    $sid = "*$($user.SID)"
    icacls.exe $root /inheritance:r /grant:r '*S-1-5-18:(OI)(CI)F' '*S-1-5-32-544:(OI)(CI)F' "${sid}:RX" | Out-Null
    if ($LASTEXITCODE) { throw 'Cannot protect job files' }
    if ($plan.export_workspace) {
        New-Item -Type Directory "$root\result" | Out-Null
        icacls.exe "$root\result" /grant:r "${sid}:(OI)(CI)M" | Out-Null
        if ($LASTEXITCODE) { throw 'Cannot prepare Windows output' }
    }
    icacls.exe $work /inheritance:r /grant:r '*S-1-5-18:(OI)(CI)F' '*S-1-5-32-544:(OI)(CI)F' "${sid}:(OI)(CI)M" | Out-Null
    if ($LASTEXITCODE) { throw 'Cannot protect workspace' }
    icacls.exe "$env:PUBLIC\Documents" /deny "${sid}:(WD,AD)" | Out-Null
    if ($LASTEXITCODE) { throw 'Cannot protect Public Documents' }
    for ($i=0; $i -lt $plan.commands.Count; $i++) {
        $lastStep = [int]($i -eq $plan.commands.Count - 1)
        $export = [int]($lastStep -and $plan.export_workspace)
        $options = @{
            FilePath = 'C:\dgvm\step.exe'
            ArgumentList = "$root\$i.json $i $lastStep $export"
            WorkingDirectory = $work
            RedirectStandardOutput = "$root\$i.out"
            RedirectStandardError = "$root\$i.err"
            PassThru = $true
        }
        if (!$plan.commands[$i].system) {
            icacls.exe "$root\$i.json" /grant:r "${sid}:R" | Out-Null
            if ($LASTEXITCODE) { throw 'Cannot stage command' }
            if ($plan.commands[$i].overlay) {
                icacls.exe "$root\$i.tar" /grant:r "${sid}:R" | Out-Null
                if ($LASTEXITCODE) { throw 'Cannot stage input' }
            }
            $options.Credential = [pscredential]::new("$env:COMPUTERNAME\$JobName",$password)
            $options.LoadUserProfile = $true
        } elseif (!$plan.exclusive) {
            throw 'System commands require a private VM'
        }
        $process = Start-Process @options
        $null = $process.Handle
        $process.WaitForExit()
        if ($process.ExitCode -ne 0) {
            throw "Command $i failed. $(Get-Content "$root\$i.err" -Raw)"
        }
        $process.Dispose()
        Remove-Item -LiteralPath "$root\$i.json" -Force
        if ($plan.commands[$i].overlay) { Remove-Item -LiteralPath "$root\$i.tar" -Force }
    }
    $last = $plan.commands.Count - 1
    $data = [string](Get-Content "$root\$last.out" -Raw)
    Write-Output "result=$($data.Trim())"
} finally {
    # Any cleanup failure makes the provider discard the VM.
    $wait = [Diagnostics.Stopwatch]::StartNew()
    do {
        $guestProfile = Get-CimInstance Win32_UserProfile -Filter "SID='$($user.SID.Value)'"
        if (!$guestProfile.Loaded) { break }
        Start-Sleep -Milliseconds 100
    } while ($wait.Elapsed.TotalSeconds -lt 10)
    if ($guestProfile.Loaded) { throw 'Profile still loaded' }
    if ($guestProfile) { Remove-CimInstance -InputObject $guestProfile }
    icacls.exe "$env:PUBLIC\Documents" /remove:d $sid | Out-Null
    if ($LASTEXITCODE) { throw 'Cannot restore Public Documents' }
    Remove-LocalUser -SID $user.SID
    if (!$plan.export_workspace) { Remove-Item -LiteralPath $root -Recurse -Force }
}
