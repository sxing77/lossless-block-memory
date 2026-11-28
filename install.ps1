# Lossless Block Memory (lbm) — Windows One-Click Installer
# Installs lbm.exe into %LOCALAPPDATA%\lbm, adds it to User PATH, initializes Global Brain,
# and optionally installs global hooks for Antigravity, Codex, Claude Code, and OpenCode.
param(
    [switch]$SkipGlobalHooks,
    [switch]$Rebuild
)

$ErrorActionPreference = "Stop"
$RepoDir = Split-Path -Parent $MyInvocation.MyCommand.Path
$InstallDir = Join-Path $env:LOCALAPPDATA "lbm"
$TargetExe = Join-Path $InstallDir "lbm.exe"

if ($Rebuild -or -not (Test-Path (Join-Path $RepoDir "lbm.exe"))) {
    Write-Host "[1/4] Building lbm.exe from source..." -ForegroundColor Cyan
    Push-Location $RepoDir
    try {
        $env:CGO_ENABLED = "0"
        go build -ldflags="-s -w" -o lbm.exe ./cmd/lbm
    } finally {
        Pop-Location
    }
}

Write-Host "[2/4] Installing lbm.exe -> $TargetExe" -ForegroundColor Cyan
New-Item -ItemType Directory -Path $InstallDir -Force | Out-Null
Copy-Item -Path (Join-Path $RepoDir "lbm.exe") -Destination $TargetExe -Force

# Add to User PATH if not already present
$userPath = [Environment]::GetEnvironmentVariable("Path", "User")
if (-not $userPath) { $userPath = "" }
$parts = $userPath -split ";" | Where-Object { $_ -ne "" }
if ($parts -notcontains $InstallDir) {
    $newPath = ($parts + $InstallDir) -join ";"
    [Environment]::SetEnvironmentVariable("Path", $newPath, "User")
    Write-Host "Added $InstallDir to User PATH (restart terminal to pick up `lbm`)" -ForegroundColor Green
}
if (($env:Path -split ";") -notcontains $InstallDir) {
    $env:Path = "$InstallDir;$env:Path"
}

Write-Host "[3/4] Initializing Global Brain (~/.lbm/global)..." -ForegroundColor Cyan
& $TargetExe init --global

if (-not $SkipGlobalHooks) {
    Write-Host "[4/4] Installing global hooks for Antigravity, Codex, Claude Code, OpenCode..." -ForegroundColor Cyan
    & $TargetExe install-hooks all --global --lbm-bin "$TargetExe"
} else {
    Write-Host "[4/4] Skipped global hooks (-SkipGlobalHooks)." -ForegroundColor Yellow
}

Write-Host "`nDone! Now any repo cloned with .lbm/ + portable hooks will work automatically across all agents." -ForegroundColor Green
