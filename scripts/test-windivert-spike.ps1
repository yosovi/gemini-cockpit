# Run in an elevated (Administrator) PowerShell to verify live WinDivert per-app proxy interception
# without touching Windows System Proxy or Clash TUN.
$ErrorActionPreference = "Stop"

$Root = Split-Path -Parent $PSScriptRoot
$LogFile = Join-Path $Root "bin\wd-spike.log"
New-Item -ItemType Directory -Force -Path (Split-Path -Parent $LogFile) | Out-Null
Start-Transcript -Path $LogFile -Force | Out-Null

try {
    $isAdmin = ([Security.Principal.WindowsPrincipal][Security.Principal.WindowsIdentity]::GetCurrent()).IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)
    if (-not $isAdmin) {
        throw "Please run this script in an Administrator PowerShell (UAC required for WinDivert64.sys)."
    }

    Write-Host "==> Environment Check" -ForegroundColor Cyan
    $ie = Get-ItemProperty "HKCU:\Software\Microsoft\Windows\CurrentVersion\Internet Settings"
    Write-Host "    System ProxyEnable = $($ie.ProxyEnable)"
    $tun = Get-NetAdapter -Name "Mihomo" -ErrorAction SilentlyContinue
    if ($tun) {
        Write-Host "    Mihomo TUN Status  = $($tun.Status)"
    } else {
        Write-Host "    Mihomo TUN Status  = Not Found (OFF)"
    }
    $p7890 = Get-NetTCPConnection -LocalPort 7890 -State Listen -ErrorAction SilentlyContinue
    Write-Host "    Port 7890 Listen   = $([bool]$p7890)"
    Write-Host "    HTTP_PROXY env     = '$env:HTTP_PROXY' / HTTPS_PROXY='$env:HTTPS_PROXY'"

    $Core = Join-Path $Root "bin\gemini-cockpit-core.exe"
    if (-not (Test-Path $Core)) {
        throw "Missing $Core. Run .\scripts\build.ps1 first."
    }

    $tmpDir = Join-Path $env:TEMP ("cockpit-wd-spike-" + [guid]::NewGuid().ToString("N"))
    $env:GEMINI_COCKPIT_DATA_DIR = $tmpDir
    $proc = Start-Process -FilePath $Core -ArgumentList "--port 19950 --auto-proxy" -PassThru -WindowStyle Hidden
    try {
        Start-Sleep -Milliseconds 1800
        $rt = Get-Content (Join-Path $tmpDir "runtime.json") -Raw | ConvertFrom-Json
        $hdr = @{ Authorization = "Bearer $($rt.token)" }

        # Temporarily include curl.exe so we test unpatched direct TLS SNI interception cleanly
        Invoke-RestMethod -Method Patch -Uri "http://127.0.0.1:19950/api/config" -Headers $hdr -ContentType "application/json" `
            -Body '{"target_processes":["curl.exe","Gemini.exe","GeminiConnector.exe","GeminiAppLauncher.exe"]}' | Out-Null
        Invoke-RestMethod -Method Post -Uri "http://127.0.0.1:19950/api/proxy/stop" -Headers $hdr | Out-Null
        Start-Sleep -Milliseconds 300
        Invoke-RestMethod -Method Post -Uri "http://127.0.0.1:19950/api/proxy/start" -Headers $hdr | Out-Null
        Start-Sleep -Milliseconds 300

        Write-Host "==> Sending direct HTTPS requests via curl.exe (NO --proxy flag)..." -ForegroundColor Cyan
        $env:HTTP_PROXY = ""
        $env:HTTPS_PROXY = ""
        $env:ALL_PROXY = ""
        curl.exe --noproxy "*" -sS -o NUL -w "gemini.google.com/app -> HTTP %{http_code} (%{time_total}s)`n" --max-time 15 https://gemini.google.com/app
        curl.exe --noproxy "*" -sS -o NUL -w "accounts.google.com   -> HTTP %{http_code} (%{time_total}s)`n" --max-time 15 https://accounts.google.com

        Write-Host "==> Captured WinDivert + gVisor logs:" -ForegroundColor Cyan
        $logs = Invoke-RestMethod -Uri "http://127.0.0.1:19950/api/proxy/logs" -Headers $hdr
        $logs.logs | Format-Table timestamp, process, host, port, protocol, status, latency_ms, error -AutoSize

        Write-Host "==> Proxy status:" -ForegroundColor Cyan
        $st = Invoke-RestMethod -Uri "http://127.0.0.1:19950/api/status" -Headers $hdr
        $st.proxy | Format-List
    } finally {
        try {
            $rt = Get-Content (Join-Path $tmpDir "runtime.json") -Raw | ConvertFrom-Json
            Invoke-RestMethod -Method Post -Uri "http://127.0.0.1:19950/api/shutdown" -Headers @{ Authorization = "Bearer $($rt.token)" } | Out-Null
        } catch {}
        Start-Sleep -Milliseconds 600
        if ($proc -and -not $proc.HasExited) { Stop-Process -Id $proc.Id -Force -ErrorAction SilentlyContinue }
        Remove-Item -Recurse -Force $tmpDir -ErrorAction SilentlyContinue
    }
    Write-Host "==> Saved full transcript to $LogFile" -ForegroundColor Green
} finally {
    Stop-Transcript | Out-Null
}
