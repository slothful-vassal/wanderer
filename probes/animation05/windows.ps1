$ErrorActionPreference = 'Stop'
$PSNativeCommandUseErrorActionPreference = $false
$probe = $PSScriptRoot

# Use only the successful pilot's package setup, including pinned archive
# hashes, MinGW (not MSYS2), relocation and the verified GLib link flags.
# Dot-source this phase to retain its validated local tools and directories.
. "$probe/../photo-windows.ps1" -Phase Packages
Invoke-Checked $pc --atleast-version=8.16 vips
Assert-VipsRelocation $pc $vips
if (((Invoke-Checked $pc --libs '--' vips) -join ' ') -cmatch '(?<!\S)-lintl(?!\S)') {
    throw 'Unexpected -lintl in Worker dynamic vips link flags'
}
Write-Host "Windows $([Environment]::OSVersion.Version) $env:NATIVE_TARGET"

$app = (New-Item -ItemType Directory -Path (Join-Path $work 'app')).FullName
$scratch = (New-Item -ItemType Directory -Path (Join-Path $work 'scratch')).FullName
$worker = Join-Path $app 'photo-worker.exe'
$check = Join-Path $work 'photo-check.exe'
Set-Location (Join-Path $probe '../../db/photo-worker')
Invoke-Checked $go mod download
$env:GOPROXY = 'off'
Invoke-Checked $go mod verify
$env:CGO_ENABLED = '1'
$env:CGO_LDFLAGS = "-L$($imports.Replace('\', '/')) -static-libgcc"
Invoke-Checked $go build -trimpath -o $worker .
$env:CGO_ENABLED = '0'
Invoke-Checked $go build -trimpath -o $check (Join-Path $probe 'check.go')

# Separate the executable directory and process working directory from all
# build tools. A CLI child inherits only the verified DLL PATH and a fresh
# working directory (Windows still has its standard system search locations).
if (@(Get-ChildItem -LiteralPath $app -Force).Count -ne 1) {
    throw 'Unexpected files beside Worker executable'
}
$env:Path = $dllDir
$env:TEMP = $scratch
$env:TMP = $scratch
Set-Location $scratch
Invoke-Checked $check -dll-dir $dllDir $worker (Join-Path $probe 'corpus')
