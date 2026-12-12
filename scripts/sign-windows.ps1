# SPDX-License-Identifier: AGPL-3.0-or-later
# Authenticode-sign one Windows file with the certificate in the environment.
#
# Usage:
#   pwsh -File scripts/sign-windows.ps1 -Path dist\panda-0.1.7-windows-amd64-setup.exe
#
# Env:
#   OPENPANDA_WIN_CERT_PFX       the signing certificate as a .pfx, base64-encoded
#   OPENPANDA_WIN_CERT_PASSWORD  the .pfx password
#
# Without them nothing is signed: the script says so and exits 0, because an
# unsigned build is a build with a warning, not a failed build. No credential
# is ever read from the repository, and the decoded .pfx is deleted again
# before the script returns.

param(
  [Parameter(Mandatory = $true)]
  [string]$Path
)

$ErrorActionPreference = 'Stop'

if (-not (Test-Path -LiteralPath $Path)) {
  Write-Error "sign-windows: $Path does not exist"
  exit 1
}

$pfx = $env:OPENPANDA_WIN_CERT_PFX
$password = $env:OPENPANDA_WIN_CERT_PASSWORD
if ([string]::IsNullOrWhiteSpace($pfx) -or [string]::IsNullOrEmpty($password)) {
  Write-Host "未配置签名证书（OPENPANDA_WIN_CERT_PFX / OPENPANDA_WIN_CERT_PASSWORD），产物会被 SmartScreen 拦截：$Path"
  exit 0
}

$signtool = $env:SIGNTOOL_PATH
if ([string]::IsNullOrWhiteSpace($signtool)) {
  $candidates = @(
    'C:\Program Files (x86)\Windows Kits\10\bin\*\x64\signtool.exe',
    'C:\Program Files\Windows Kits\10\bin\*\x64\signtool.exe'
  )
  foreach ($pattern in $candidates) {
    $found = Get-ChildItem -Path $pattern -ErrorAction SilentlyContinue | Sort-Object FullName -Descending | Select-Object -First 1
    if ($found) { $signtool = $found.FullName; break }
  }
}
if ([string]::IsNullOrWhiteSpace($signtool)) {
  $onPath = Get-Command signtool.exe -ErrorAction SilentlyContinue
  if ($onPath) { $signtool = $onPath.Source }
}
if ([string]::IsNullOrWhiteSpace($signtool)) {
  Write-Error "sign-windows: signtool.exe not found (set SIGNTOOL_PATH)"
  exit 1
}

$temp = Join-Path ([System.IO.Path]::GetTempPath()) ("openpanda-sign-" + [guid]::NewGuid().ToString('N') + '.pfx')
try {
  [System.IO.File]::WriteAllBytes($temp, [System.Convert]::FromBase64String($pfx))
  & $signtool sign /fd SHA256 /tr http://timestamp.digicert.com /td SHA256 /f $temp /p $password $Path
  if ($LASTEXITCODE -ne 0) {
    Write-Error "sign-windows: signtool failed with exit code $LASTEXITCODE"
    exit $LASTEXITCODE
  }
  Write-Host "signed: $Path"
}
finally {
  Remove-Item -LiteralPath $temp -Force -ErrorAction SilentlyContinue
}
