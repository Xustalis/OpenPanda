# SPDX-License-Identifier: AGPL-3.0-or-later
# Build the OpenPanda Windows installer: an Inno Setup package around the
# release .exe, the adapters, the drivers and the voice scripts.
#
# Usage (on Windows):
#   pwsh -File scripts/build-windows-installer.ps1
#   pwsh -File scripts/build-windows-installer.ps1 -Version 0.2.0 -Arch amd64
#
# Input:  dist\panda-<version>-windows-<arch>.exe  (make release-windows-<arch>, or the
#         cross-compiled artifact copied here)
# Output: dist\panda-<version>-windows-<arch>-setup.exe
#
# Env:
#   ISCC_PATH  full path to ISCC.exe (default: the Inno Setup 6 install locations, then PATH)
# Signing is delegated to scripts/sign-windows.ps1, which skips with a notice
# when OPENPANDA_WIN_CERT_PFX is not set.

param(
  [string]$Version = '',
  [string]$Arch = 'amd64'
)

$ErrorActionPreference = 'Stop'
$repo = Split-Path -Parent $PSScriptRoot
Set-Location $repo

if ([string]::IsNullOrWhiteSpace($Version)) {
  $Version = $env:VERSION
}
if ([string]::IsNullOrWhiteSpace($Version)) {
  $line = Select-String -Path (Join-Path $repo 'internal\version\version.go') -Pattern '^var Version = "(.*)"' | Select-Object -First 1
  if (-not $line) { Write-Error 'build-windows-installer: cannot determine source version'; exit 1 }
  $Version = $line.Matches[0].Groups[1].Value
}
$Version = $Version.TrimStart('v')

$exe = Join-Path $repo "dist\panda-$Version-windows-$Arch.exe"
if (-not (Test-Path -LiteralPath $exe)) {
  Write-Error "build-windows-installer: $exe is missing — build it first (make release-windows-$Arch VERSION=$Version)"
  exit 1
}

$iscc = $env:ISCC_PATH
if ([string]::IsNullOrWhiteSpace($iscc)) {
  foreach ($candidate in @(
    'C:\Program Files (x86)\Inno Setup 6\ISCC.exe',
    'C:\Program Files\Inno Setup 6\ISCC.exe'
  )) {
    if (Test-Path -LiteralPath $candidate) { $iscc = $candidate; break }
  }
}
if ([string]::IsNullOrWhiteSpace($iscc)) {
  $onPath = Get-Command ISCC.exe -ErrorAction SilentlyContinue
  if ($onPath) { $iscc = $onPath.Source }
}
if ([string]::IsNullOrWhiteSpace($iscc)) {
  Write-Error 'build-windows-installer: ISCC.exe not found — install Inno Setup 6 (choco install innosetup) or set ISCC_PATH'
  exit 1
}

# Sign the binary before it is packed: a signature inside the installer is
# what the user sees in Explorer and what SmartScreen checks first.
& (Join-Path $PSScriptRoot 'sign-windows.ps1') -Path $exe
if ($LASTEXITCODE -ne 0) { exit $LASTEXITCODE }

$stage = Join-Path ([System.IO.Path]::GetTempPath()) ('openpanda-installer-' + [guid]::NewGuid().ToString('N'))
New-Item -ItemType Directory -Path $stage | Out-Null
try {
  Copy-Item -LiteralPath $exe -Destination (Join-Path $stage 'panda.exe')
  foreach ($dir in @('adapters', 'drivers', 'extensions')) {
    $src = Join-Path $repo $dir
    if (Test-Path -LiteralPath $src) {
      $dst = Join-Path $stage $dir
      Copy-Item -LiteralPath $src -Destination $dst -Recurse
      Get-ChildItem -Path $dst -Recurse -Force -Directory -Filter '__pycache__' | Remove-Item -Recurse -Force
      Get-ChildItem -Path $dst -Recurse -Force -File | Where-Object { $_.Extension -in '.pyc', '.pyo' } | Remove-Item -Force
    }
  }
  foreach ($legal in @('LICENSE', 'NOTICE', 'THIRD_PARTY_NOTICES.md', 'COMMERCIAL.md', 'LICENSING.md')) {
    Copy-Item -LiteralPath (Join-Path $repo $legal) -Destination (Join-Path $stage $legal)
  }

  $dist = Join-Path $repo 'dist'
  $iss = Join-Path $repo 'deploy\windows\openpanda.iss'
  $isccArgs = @("/DSourceDir=$stage", "/DMyVersion=$Version", "/DMyArch=$Arch", "/O$dist")
  $isccDir = Split-Path -Parent $iscc
  $zhIsl = if ($isccDir) { Join-Path $isccDir 'Languages\ChineseSimplified.isl' } else { '' }
  if ($zhIsl -and (Test-Path -LiteralPath $zhIsl)) {
    $isccArgs += '/DHaveChineseSimplified=1'
  } else {
    Write-Host "build-windows-installer: ChineseSimplified.isl not bundled — using English wizard"
  }
  $isccArgs += $iss
  & $iscc @isccArgs
  if ($LASTEXITCODE -ne 0) {
    Write-Error "build-windows-installer: ISCC failed with exit code $LASTEXITCODE"
    exit $LASTEXITCODE
  }
}
finally {
  Remove-Item -LiteralPath $stage -Recurse -Force -ErrorAction SilentlyContinue
}

$setup = Join-Path $repo "dist\panda-$Version-windows-$Arch-setup.exe"
if (-not (Test-Path -LiteralPath $setup)) {
  Write-Error "build-windows-installer: $setup was not produced"
  exit 1
}

& (Join-Path $PSScriptRoot 'sign-windows.ps1') -Path $setup
if ($LASTEXITCODE -ne 0) { exit $LASTEXITCODE }

Write-Host "built $setup"
