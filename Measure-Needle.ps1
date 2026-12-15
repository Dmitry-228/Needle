param([int]$Samples = 15, [int]$IntervalSeconds = 2)
for ($i = 0; $i -lt $Samples; $i++) {
    $p = Get-Process -Name Needle -ErrorAction SilentlyContinue | Select-Object -First 1
    if (-not $p) { Write-Output "Needle.exe is not running"; exit 1 }
    [pscustomobject]@{
        Time = Get-Date -Format "HH:mm:ss"
        WorkingSetMB = [math]::Round($p.WorkingSet64 / 1MB, 1)
        PrivateMB = [math]::Round($p.PrivateMemorySize64 / 1MB, 1)
        CPUSeconds = [math]::Round($p.CPU, 2)
    }
    if ($i -lt $Samples - 1) { Start-Sleep -Seconds $IntervalSeconds }
}
