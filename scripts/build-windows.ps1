# Сборка Print54 для Windows и NSIS-установщика.
# Запускать на Windows 10/11 x64 из PowerShell:
#   .\scripts\build-windows.ps1
#
# Требования: Go 1.27+, Node.js/npm, NSIS 3 (makensis) в PATH или в Program Files\NSIS.
# WebView2 Evergreen Bootstrapper по умолчанию скачивается в dist\cache для
# встраивания в установщик; можно указать локальный файл через -WebView2Bootstrapper
# или отключить загрузку через -NoDownloadWebView2.
[CmdletBinding()]
param(
    [string]$Version = "0.0.0",
    [string]$WebView2Bootstrapper = "",
    [switch]$SkipDeps,
    [switch]$NoDownloadWebView2
)

Set-StrictMode -Version Latest
$ErrorActionPreference = "Stop"

if ($Version -notmatch '^[0-9]+(\.[0-9]+){0,2}$') {
    throw "Версия '$Version' должна состоять из 1-3 групп цифр через точку, например 0.1.0."
}

$versionParts = $Version.Split('.')
while ($versionParts.Count -lt 4) { $versionParts += '0' }
$VersionQuad = ($versionParts[0..3] | ForEach-Object { [int]$_ }) -join '.'

$Root = Split-Path -Parent $PSScriptRoot
Set-Location $Root

function Find-CommandPath {
    param([string]$Name, [string[]]$Candidates)
    $cmd = Get-Command $Name -ErrorAction SilentlyContinue
    if ($cmd) {
        if ($cmd.Path) { return $cmd.Path }
        return $cmd.Source
    }
    foreach ($candidate in $Candidates) {
        if ($candidate -and (Test-Path $candidate)) { return $candidate }
    }
    return $null
}

function Invoke-Native {
    param([string]$FilePath, [string[]]$Arguments)
    & $FilePath @Arguments
    if ($LASTEXITCODE -ne 0) {
        throw "Команда '$FilePath' завершилась с кодом $LASTEXITCODE."
    }
}

$go = Find-CommandPath "go" @()
if (-not $go) { throw "Не найден Go. Установите Go 1.27+ и добавьте его в PATH." }
$npm = Find-CommandPath "npm.cmd" @()
if (-not $npm) { $npm = Find-CommandPath "npm" @() }
if (-not $npm) { throw "Не найден npm. Установите Node.js и добавьте его в PATH." }
$makensis = Find-CommandPath "makensis" @(
    "${env:ProgramFiles(x86)}\NSIS\makensis.exe",
    "${env:ProgramFiles}\NSIS\makensis.exe"
)
if (-not $makensis) {
    throw "Не найден makensis (NSIS 3). Установите NSIS: winget install NSIS.NSIS, затем перезапустите терминал."
}

$dist = Join-Path $Root "dist\windows"
$stage = Join-Path $dist "stage"
if (Test-Path $stage) { Remove-Item -Recurse -Force $stage }
New-Item -ItemType Directory -Path $stage -Force | Out-Null

Write-Host "==> Версия: $Version"
Write-Host "==> Установка npm-зависимостей"
if (-not $SkipDeps) {
    Invoke-Native $npm @("ci")
} else {
    Write-Host "    пропущено (-SkipDeps)"
}

Write-Host "==> Сборка frontend desktop GUI"
Invoke-Native $npm @("run", "build:desktop-ui")

$env:CGO_ENABLED = "0"
$env:GOOS = "windows"
$env:GOARCH = "amd64"

Write-Host "==> Сборка Print Service (windows/amd64)"
$serviceOut = Join-Path $stage "printservice.exe"
Push-Location (Join-Path $Root "desktop\service")
try {
    Invoke-Native $go @("build", "-trimpath", "-ldflags", "-s -w", "-o", $serviceOut, ".\cmd\printservice")
} finally {
    Pop-Location
}

Write-Host "==> Сборка Desktop GUI (windows/amd64)"
$guiOut = Join-Path $stage "print54-desktop.exe"
Push-Location (Join-Path $Root "desktop\app")
try {
    Invoke-Native $go @("build", "-trimpath", "-ldflags", "-s -w -H=windowsgui", "-o", $guiOut, ".")
} finally {
    Pop-Location
}

Copy-Item (Join-Path $Root "packaging\windows\installer.nsi") (Join-Path $stage "installer.nsi")
Copy-Item (Join-Path $Root "packaging\icons\print54.ico") (Join-Path $stage "print54.ico")

$bootstrapperName = "MicrosoftEdgeWebview2Setup.exe"
$bootstrapperDest = Join-Path $stage $bootstrapperName
if ($WebView2Bootstrapper -ne "") {
    $bootstrapperPath = (Resolve-Path $WebView2Bootstrapper).Path
    Copy-Item $bootstrapperPath $bootstrapperDest
} elseif (-not $NoDownloadWebView2) {
    $cacheDir = Join-Path $Root "dist\cache"
    New-Item -ItemType Directory -Path $cacheDir -Force | Out-Null
    $cacheFile = Join-Path $cacheDir $bootstrapperName
    if (-not (Test-Path $cacheFile)) {
        Write-Host "==> Загрузка Microsoft Edge WebView2 Evergreen Bootstrapper"
        try {
            [Net.ServicePointManager]::SecurityProtocol = [Net.SecurityProtocolType]::Tls12
            Invoke-WebRequest -Uri "https://go.microsoft.com/fwlink/p/?LinkId=2124703" -OutFile $cacheFile -UseBasicParsing
        } catch {
            Write-Warning "Не удалось скачать WebView2 bootstrapper: $($_.Exception.Message)"
            if (Test-Path $cacheFile) { Remove-Item $cacheFile -Force }
        }
    }
    if ((Test-Path $cacheFile) -and ((Get-Item $cacheFile).Length -gt 100000)) {
        Copy-Item $cacheFile $bootstrapperDest
    } elseif (Test-Path $cacheFile) {
        Write-Warning "Файл WebView2 bootstrapper выглядит повреждённым и не будет встроен в установщик."
        Remove-Item $cacheFile -Force
    }
}

$hasBootstrapper = Test-Path $bootstrapperDest
if (-not $hasBootstrapper) {
    Write-Warning "Установщик будет собран без встроенного WebView2 Runtime; при установке он предложит скачать runtime."
}

Write-Host "==> Сборка NSIS-установщика"
$defines = @("/DAPP_VERSION=$Version", "/DAPP_VERSION_QUAD=$VersionQuad")
if ($hasBootstrapper) { $defines += "/DWEBVIEW2_BOOTSTRAPPER" }
Push-Location $stage
try {
    Invoke-Native $makensis ($defines + @("installer.nsi"))
} finally {
    Pop-Location
}

$installerName = "Print54-Setup-$Version.exe"
$installerSrc = Join-Path $stage $installerName
if (-not (Test-Path $installerSrc)) {
    throw "NSIS не создал $installerName."
}
$installerOut = Join-Path $dist $installerName
Move-Item $installerSrc $installerOut -Force

Write-Host ""
Write-Host "Готово:"
Write-Host "  $installerOut"
