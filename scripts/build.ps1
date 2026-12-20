# Build script for Gemini Desktop Cockpit
$ErrorActionPreference = "Stop"
$Root = Split-Path -Parent $PSScriptRoot

Write-Host "==> 1. Verifying WinDivert files" -ForegroundColor Cyan
$WdSrc = Join-Path $Root "assets\windivert\WinDivert-2.2.2-A\x64"
$WdDst = Join-Path $Root "bin\windivert"
if (-not (Test-Path (Join-Path $WdSrc "WinDivert.dll")) -or -not (Test-Path (Join-Path $WdSrc "WinDivert64.sys"))) {
    & (Join-Path $PSScriptRoot "fetch-windivert.ps1")
}
New-Item -ItemType Directory -Force -Path $WdDst | Out-Null
Copy-Item -Force (Join-Path $WdSrc "WinDivert.dll") $WdDst
Copy-Item -Force (Join-Path $WdSrc "WinDivert64.sys") $WdDst

Write-Host "==> 2. Testing and building Go core (CGO_ENABLED=0)" -ForegroundColor Cyan
Push-Location (Join-Path $Root "core")
$env:CGO_ENABLED = "0"
go test -v ./...
if ($LASTEXITCODE -ne 0) { Pop-Location; throw "Go tests failed" }
New-Item -ItemType Directory -Force -Path (Join-Path $Root "bin") | Out-Null
go build -trimpath -ldflags="-s -w" -o (Join-Path $Root "bin\gemini-cockpit-core.exe") .\cmd\cockpit-core
if ($LASTEXITCODE -ne 0) { Pop-Location; throw "Go build failed" }
Pop-Location

Write-Host "==> 3. Building Electron desktop UI" -ForegroundColor Cyan
Push-Location (Join-Path $Root "desktop")
if (-not (Test-Path "node_modules")) {
    npm install
    if ($LASTEXITCODE -ne 0) { Pop-Location; throw "npm install failed" }
}
npm run build
if ($LASTEXITCODE -ne 0) { Pop-Location; throw "Vite build failed" }
Pop-Location

Write-Host "==> Build complete!" -ForegroundColor Green
Write-Host "    Core : $(Join-Path $Root 'bin\gemini-cockpit-core.exe')"
Write-Host "    Run  : cd desktop && npx electron ."
