# Build PuTTY (putty.exe, puttytel.exe) and PuTTY Manager (puttymgr.exe)
# into ..\bin. Layout:
#   <root>\src    this source tree
#   <root>\build  CMake build directory (created on first run)
#   <root>\bin    binaries
#   <root>\log    session logs (default log_dir of the manager in bin)
#
#   .\build.ps1              build everything, restart the manager if it was running
#   .\build.ps1 -NoPutty     manager only
#   .\build.ps1 -NoManager   PuTTY only
param([switch]$NoPutty, [switch]$NoManager)
$ErrorActionPreference = 'Stop'

$src   = $PSScriptRoot
$root  = Split-Path $src -Parent
$build = Join-Path $root 'build'
$bin   = Join-Path $root 'bin'
New-Item -ItemType Directory -Force $build, $bin, (Join-Path $root 'log') | Out-Null

$cmake = 'C:\Program Files\CMake\bin\cmake.exe'
$c = Get-Command cmake -ErrorAction SilentlyContinue
if ($c) { $cmake = $c.Source }

# Copy an exe into bin. A running PuTTY window keeps its exe locked;
# Windows allows renaming it, so move it aside instead of failing.
function Install-Exe([string]$from, [string]$name) {
    $dst = Join-Path $bin $name
    Get-ChildItem $bin -Filter "$name.old-*" -ErrorAction SilentlyContinue |
        ForEach-Object { Remove-Item $_.FullName -ErrorAction SilentlyContinue }
    if (Test-Path $dst) {
        try { Remove-Item $dst -ErrorAction Stop }
        catch { Rename-Item $dst ("$name.old-" + (Get-Date -Format 'yyyyMMddHHmmss')) }
    }
    Copy-Item $from $dst
    Write-Host "installed $dst"
}

if (-not $NoPutty) {
    if (-not (Test-Path (Join-Path $build 'CMakeCache.txt'))) {
        & $cmake -S $src -B $build -G 'Visual Studio 17 2022'
        if ($LASTEXITCODE) { throw 'cmake configure failed' }
    }
    & $cmake --build $build --target putty puttytel --config Release
    if ($LASTEXITCODE) { throw 'PuTTY build failed' }
    Install-Exe (Join-Path $build 'Release\putty.exe') 'putty.exe'
    Install-Exe (Join-Path $build 'Release\puttytel.exe') 'puttytel.exe'
}

if (-not $NoManager) {
    Push-Location (Join-Path $src 'puttymgr')
    try {
        go build -trimpath -ldflags '-s -w' -o (Join-Path $build 'puttymgr.exe') .
        if ($LASTEXITCODE) { throw 'manager build failed' }
    } finally { Pop-Location }

    $mgr = Join-Path $bin 'puttymgr.exe'
    $wasRunning = $false
    if (Test-Path $mgr) {
        $out = & $mgr stop
        $wasRunning = ($out -match '^stopped')
    }
    Install-Exe (Join-Path $build 'puttymgr.exe') 'puttymgr.exe'
    if ($wasRunning) { & $mgr start }
}
