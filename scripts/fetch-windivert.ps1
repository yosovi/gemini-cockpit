$ErrorActionPreference = "Stop"
$Root = Split-Path -Parent $PSScriptRoot
$Dest = Join-Path $Root "assets\windivert"
New-Item -ItemType Directory -Force -Path $Dest | Out-Null

$Zip = Join-Path $Dest "WinDivert-2.2.2-A.zip"
$Url = "https://github.com/basil00/WinDivert/releases/download/v2.2.2/WinDivert-2.2.2-A.zip"
$ExpectedHash = "63cb41763bb4b20f600b6de04e991a9c2be73279e317d4d82f237b150c5f3f15"

if (-not (Test-Path $Zip)) {
    curl.exe -fSL -o $Zip $Url
    if ($LASTEXITCODE -ne 0) {
        throw "Failed to download $Url"
    }
}

$ActualHash = (Get-FileHash -Algorithm SHA256 $Zip).Hash.ToLower()
if ($ActualHash -ne $ExpectedHash) {
    Remove-Item -Force $Zip -ErrorAction SilentlyContinue
    throw "SHA-256 mismatch! Expected=$ExpectedHash Actual=$ActualHash"
}

Expand-Archive -Force -Path $Zip -DestinationPath $Dest
$Sig = Get-AuthenticodeSignature (Join-Path $Dest "WinDivert-2.2.2-A\x64\WinDivert64.sys")
Write-Host "WinDivert64.sys signature status: $($Sig.Status)"
if ($Sig.Status -ne "Valid") {
    throw "WinDivert64.sys signature is not Valid!"
}
Write-Host "WinDivert 2.2.2 verified and extracted." -ForegroundColor Green
