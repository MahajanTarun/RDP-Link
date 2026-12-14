# Windows build script (run on Windows with Python 3.12 + PyInstaller)
#
#   powershell -ExecutionPolicy Bypass -File packaging\build-windows.ps1
#
# Produces dist\windows\rdp-link.exe (desktop launcher + guest viewer) and,
# when a C toolchain is available, a screen-capturing office-rdp.exe.
param([switch]$NoOpen)
$ErrorActionPreference = "Stop"
$Root = Split-Path -Parent (Split-Path -Parent $MyInvocation.MyCommand.Path)
$AppDir = Join-Path $Root "app"
$Dist = Join-Path $Root "dist\windows"
New-Item -ItemType Directory -Force -Path $Dist | Out-Null

Push-Location $AppDir
python -m pip install --upgrade pyinstaller
python -m PyInstaller --noconfirm --clean --onefile --name rdp-link `
  --hidden-import office_viewer `
  --add-data "receiver;receiver" `
  --exclude-module pytest --exclude-module unittest `
  --exclude-module pydoc_data --exclude-module test `
  --exclude-module numpy `
  ubuntu_rdp_manager.py
if ($LASTEXITCODE -ne 0) { Pop-Location; throw "PyInstaller failed ($LASTEXITCODE)" }
Pop-Location

Copy-Item (Join-Path $AppDir "dist\rdp-link.exe") (Join-Path $Dist "rdp-link.exe") -Force

# Build the Go agent. CGO gives real GDI screen capture and input injection;
# without a compiler the stub build still serves the API but cannot capture.
$OfficeBin = Join-Path $Dist "office-rdp.exe"
$RendezvousBin = Join-Path $Dist "office-rdp-rendezvous.exe"
$env:GOOS = "windows"
$env:GOARCH = "amd64"
if (Get-Command gcc -ErrorAction SilentlyContinue) {
    $env:CGO_ENABLED = "1"
    $env:CGO_LDFLAGS = "-static-libgcc -static-libstdc++ -static"
    # A dependency links -lssp. Newer MinGW builds have no separate libssp
    # (its functions moved into the runtime), so give the linker an empty one.
    # Ask g++, which does the linking: PATH can hold two different toolchains.
    $ssp = (& g++ -print-file-name=libssp.a | Out-String).Trim()
    Write-Host "libssp: $ssp"
    if (-not [IO.Path]::IsPathRooted($ssp) -or -not (Test-Path $ssp)) {
        $sspDir = Join-Path ([IO.Path]::GetTempPath()) "rdplink-ssp"
        New-Item -ItemType Directory -Force $sspDir | Out-Null
        & ar rc (Join-Path $sspDir "libssp.a")
        $env:CGO_LDFLAGS += " -L$($sspDir -replace '\\','/')"
    }
} else {
    Write-Warning "No gcc found: building office-rdp.exe without screen capture."
    $env:CGO_ENABLED = "0"
}
Push-Location $Root
go build -ldflags "-s -w" -o $OfficeBin ./cmd/office-rdp
if ($LASTEXITCODE -ne 0) { Pop-Location; throw "go build office-rdp failed ($LASTEXITCODE)" }
go build -ldflags "-s -w" -o $RendezvousBin ./cmd/rendezvous
if ($LASTEXITCODE -ne 0) { Pop-Location; throw "go build rendezvous failed ($LASTEXITCODE)" }
Pop-Location

Write-Host "Built Go binaries:" $OfficeBin, $RendezvousBin

# Build NSIS installer if makensis is available.
$NSIS = Get-Command makensis -ErrorAction SilentlyContinue
if ($NSIS) {
    Push-Location (Join-Path $Root "packaging\windows")
    makensis installer.nsi
    if ($LASTEXITCODE -ne 0) { Pop-Location; throw "makensis failed ($LASTEXITCODE)" }
    Pop-Location
    Write-Host "Built installer: $Root\dist\windows\RDPLink-setup.exe"
}

Write-Host "Built: $Dist\rdp-link.exe"
