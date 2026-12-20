$ErrorActionPreference = "Continue"
$Root = Split-Path -Parent $PSScriptRoot
$LogFile = Join-Path $Root "bin\wd-spike.log"
New-Item -ItemType Directory -Force -Path (Split-Path -Parent $LogFile) | Out-Null
Start-Transcript -Path $LogFile -Force | Out-Null

$tunWasUp = $false
$proc = $null
$tmpDir = $null

try {
    $isAdmin = ([Security.Principal.WindowsPrincipal][Security.Principal.WindowsIdentity]::GetCurrent()).IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)
    Write-Host "==> IsAdmin: $isAdmin"
    if (-not $isAdmin) { throw "Not running elevated." }

    $tunBefore = Get-NetAdapter -Name "Mihomo" -ErrorAction SilentlyContinue
    if ($tunBefore -and $tunBefore.Status -eq "Up") {
        $tunWasUp = $true
        Write-Host "==> Temporarily disabling Mihomo virtual adapter..."
        Disable-NetAdapter -Name "Mihomo" -Confirm:$false -ErrorAction Stop
        Start-Sleep -Milliseconds 1500
    }

    $tunAfter = Get-NetAdapter -Name "Mihomo" -ErrorAction SilentlyContinue
    Write-Host "==> Mihomo status during test: $(if ($tunAfter) { $tunAfter.Status } else { 'None' })"
    $ie = Get-ItemProperty "HKCU:\Software\Microsoft\Windows\CurrentVersion\Internet Settings"
    Write-Host "==> Windows ProxyEnable: $($ie.ProxyEnable)"
    Write-Host "==> Default routes during test:"
    Get-NetRoute -DestinationPrefix "0.0.0.0/0" | Select-Object InterfaceAlias, NextHop, RouteMetric | Format-Table -AutoSize
    $p7890 = Get-NetTCPConnection -LocalPort 7890 -State Listen -ErrorAction SilentlyContinue
    Write-Host "==> Port 7890 still listening: $([bool]$p7890)"

    $env:HTTP_PROXY = ""
    $env:HTTPS_PROXY = ""
    $env:ALL_PROXY = ""

    Write-Host "==> Baseline (WITHOUT WinDivert): curl.exe --noproxy '*' https://gemini.google.com/app (expect timeout/fail)"
    curl.exe --noproxy "*" -sS -o NUL -w "baseline -> HTTP %{http_code} (%{time_total}s)`n" --max-time 5 https://gemini.google.com/app

    $Core = Join-Path $Root "bin\gemini-cockpit-core.exe"
    $tmpDir = Join-Path $env:TEMP ("cockpit-wd-spike-" + [guid]::NewGuid().ToString("N"))
    $env:GEMINI_COCKPIT_DATA_DIR = $tmpDir
    $proc = Start-Process -FilePath $Core -ArgumentList "--port 19950 --auto-proxy" -PassThru -WindowStyle Hidden
    Start-Sleep -Milliseconds 2000

    $rt = Get-Content (Join-Path $tmpDir "runtime.json") -Raw | ConvertFrom-Json
    $hdr = @{ Authorization = "Bearer $($rt.token)" }

    Invoke-RestMethod -Method Patch -Uri "http://127.0.0.1:19950/api/config" -Headers $hdr -ContentType "application/json" `
        -Body '{"target_processes":["curl.exe","Gemini.exe","GeminiConnector.exe","GeminiAppLauncher.exe"]}' | Out-Null
    Invoke-RestMethod -Method Post -Uri "http://127.0.0.1:19950/api/proxy/stop" -Headers $hdr | Out-Null
    Start-Sleep -Milliseconds 300
    Invoke-RestMethod -Method Post -Uri "http://127.0.0.1:19950/api/proxy/start" -Headers $hdr | Out-Null
    Start-Sleep -Milliseconds 400

    $stBefore = Invoke-RestMethod -Uri "http://127.0.0.1:19950/api/status" -Headers $hdr
    Write-Host "==> Engine running=$($stBefore.proxy.running) admin=$($stBefore.proxy.is_admin) err=$($stBefore.proxy.last_error) upstream=$($stBefore.proxy.active_upstream)"

    Write-Host "==> WITH WinDivert (NO TUN, NO System Proxy): curl.exe --noproxy '*'"
    curl.exe --noproxy "*" -sS -o NUL -w "gemini.google.com/app -> HTTP %{http_code} (%{time_total}s)`n" --max-time 15 https://gemini.google.com/app
    curl.exe --noproxy "*" -sS -o NUL -w "accounts.google.com   -> HTTP %{http_code} (%{time_total}s)`n" --max-time 15 https://accounts.google.com

    Write-Host "==> WinDivert + gVisor captured logs:"
    $logs = Invoke-RestMethod -Uri "http://127.0.0.1:19950/api/proxy/logs" -Headers $hdr
    $logs.logs | Format-Table timestamp, process, host, port, protocol, status, latency_ms, error -AutoSize

    Write-Host "==> Final proxy status:"
    $stAfter = Invoke-RestMethod -Uri "http://127.0.0.1:19950/api/status" -Headers $hdr
    $stAfter.proxy | Format-List
} finally {
    try {
        if ($tmpDir -and (Test-Path (Join-Path $tmpDir "runtime.json"))) {
            $rt = Get-Content (Join-Path $tmpDir "runtime.json") -Raw | ConvertFrom-Json
            Invoke-RestMethod -Method Post -Uri "http://127.0.0.1:19950/api/shutdown" -Headers @{ Authorization = "Bearer $($rt.token)" } | Out-Null
        }
    } catch {}
    Start-Sleep -Milliseconds 600
    if ($proc -and -not $proc.HasExited) { Stop-Process -Id $proc.Id -Force -ErrorAction SilentlyContinue }
    if ($tmpDir) { Remove-Item -Recurse -Force $tmpDir -ErrorAction SilentlyContinue }

    if ($tunWasUp) {
        Write-Host "==> Restoring Mihomo virtual adapter..."
        Enable-NetAdapter -Name "Mihomo" -Confirm:$false -ErrorAction SilentlyContinue
        Start-Sleep -Milliseconds 1000
        $tunRestored = Get-NetAdapter -Name "Mihomo" -ErrorAction SilentlyContinue
        Write-Host "==> Mihomo status restored: $(if ($tunRestored) { $tunRestored.Status } else { 'None' })"
    }
    Stop-Transcript | Out-Null
}
