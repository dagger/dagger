# Report activation without reading a key into the output.
$ErrorActionPreference = 'Stop'
function Get-ActivationReport($product) {
    $states = @('Unlicensed', 'Licensed', 'Initial grace period', 'Additional grace period',
                'Non-genuine grace period', 'Notification', 'Extended grace period')
    $status = if ($null -ne $product.LicenseStatus -and $product.LicenseStatus -in (0..6)) {
        $states[$product.LicenseStatus]
    } else { 'Unknown' }
    $expires = $product.EvaluationEndDate
    if ($expires -and $expires.Year -gt 1601 -and $expires.Year -lt 9999) {
        $status += ' | Evaluation ends ' + $expires.ToUniversalTime().ToString('u')
        if ($expires -le [datetime]::Now) { throw 'The evaluation has expired. Supply a licensed VM.' }
    }
    if ($product.GracePeriodRemaining -gt 0) {
        $left = [TimeSpan]::FromMinutes($product.GracePeriodRemaining)
        $status += " | Activation remaining $($left.Days)d $($left.Hours)h $($left.Minutes)m"
    }
    $status
}

if ($MyInvocation.InvocationName -eq '.') { return }
$os = Get-CimInstance Win32_OperatingSystem
Write-Output "$($os.Caption) | $($os.Version) | $env:PROCESSOR_ARCHITECTURE"
$filter = "ApplicationID='55c92734-d682-4d71-983e-d6ec3f16059f' AND PartialProductKey IS NOT NULL AND LicenseIsAddon=FALSE"
$products = @(Get-CimInstance SoftwareLicensingProduct -Filter $filter -Property Name,LicenseStatus,EvaluationEndDate,GracePeriodRemaining)
if (!$products.Count) { throw 'No installed Windows product was found. Check activation in the Windows guest.' }
foreach ($product in $products) {
    Write-Output "$($product.Name) | $(Get-ActivationReport $product)"
}
if (1 -notin $products.LicenseStatus) {
    if ($products | Where-Object { $_.LicenseStatus -eq 2 -and $_.GracePeriodRemaining -gt 0 }) {
        Write-Warning 'Windows is in its initial grace period. Check activation in the VM with slmgr.vbs /xpr.'
    } else {
        throw 'Check activation in the guest with slmgr.vbs /xpr. Supply an activated image or a current evaluation.'
    }
}
