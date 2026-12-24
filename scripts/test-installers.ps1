# SPDX-License-Identifier: AGPL-3.0-or-later

# test-installers.ps1 — exercise scripts/install.ps1 the way a Windows user does.
#
# Why: nothing in CI ever ran the Windows installer. installers.yml only
# *builds* the release archives and verifies their checksums, and the
# cross-platform gate job only compiles and tests Go. So every Windows-only
# branch in install.ps1 — architecture detection, the curl.exe/InvokeWebRequest
# split, Expand-Archive, registry PATH persistence, schtasks registration —
# shipped unexecuted, and a PowerShell parse error would be found by the first
# user rather than by CI.
#
# The release layout is staged locally and addressed through file:// URLs, so
# this needs no published release and no network.
#
# The zip is written by hand with forward-slash entry names rather than with
# Compress-Archive: PowerShell 5.1's Compress-Archive writes backslash entry
# names, which is not what the release (built on Linux with zip/python) looks
# like, and the whole point is to feed the installer a release-shaped archive.
#
# Usage: powershell -ExecutionPolicy Bypass -File scripts\test-installers.ps1

[CmdletBinding()]
param()

$ErrorActionPreference = "Stop"
$ProgressPreference = "SilentlyContinue"

$Root = Split-Path -Parent (Split-Path -Parent $MyInvocation.MyCommand.Path)
Set-Location $Root

$Version = "0.0.0-test"

$nativeArch = if ($env:PROCESSOR_ARCHITEW6432) { $env:PROCESSOR_ARCHITEW6432 } else { $env:PROCESSOR_ARCHITECTURE }
$arch = switch ($nativeArch) {
    "AMD64" { "amd64" }
    "ARM64" { "arm64" }
    default { Write-Host "test-installers: unsupported host arch $nativeArch" -ForegroundColor Red; exit 1 }
}

$Pass = 0
$Fail = 0
function Ok($m)  { $script:Pass++; Write-Host "  ok    $m" -ForegroundColor Green }
function Bad($m) { $script:Fail++; Write-Host "  FAIL  $m" -ForegroundColor Red }

function To-FileUri([string]$Path) {
    # C:\a\b → file:///C:/a/b — curl.exe accepts this form.
    return "file:///" + ($Path -replace '\\', '/')
}

$Work = Join-Path ([System.IO.Path]::GetTempPath()) ("openpanda-installer-test-" + [guid]::NewGuid().ToString("N"))
New-Item -ItemType Directory -Path $Work | Out-Null

try {
    # ── Stage a release tree ────────────────────────────────────────────────
    $Dist = Join-Path $Work "dist"
    $Stage = Join-Path $Work "stage/openpanda"
    New-Item -ItemType Directory -Path (Join-Path $Stage "bin") -Force | Out-Null
    New-Item -ItemType Directory -Path (Join-Path $Stage "adapters") -Force | Out-Null
    New-Item -ItemType Directory -Path (Join-Path $Stage "extensions/voice") -Force | Out-Null
    New-Item -ItemType Directory -Path (Join-Path $Stage "drivers") -Force | Out-Null
    New-Item -ItemType Directory -Path $Dist -Force | Out-Null

    $Archive = "panda-$Version-windows-$arch.zip"

    Write-Host "-> building panda.exe for windows/$arch"
    $ldflags = "-s -w -X github.com/Xustalis/OpenPanda/internal/version.Version=$Version"
    & go build -ldflags $ldflags -o (Join-Path $Stage "bin/panda.exe") ./cmd/panda
    if ($LASTEXITCODE -ne 0) { Write-Host "test-installers: go build failed" -ForegroundColor Red; exit 1 }

    Copy-Item adapters/*.py (Join-Path $Stage "adapters") -Force
    Copy-Item extensions/voice/*.py (Join-Path $Stage "extensions/voice") -Force
    Get-ChildItem -Path "drivers" -File -Filter "panda-*" |
        ForEach-Object { Copy-Item -LiteralPath $_.FullName (Join-Path $Stage "drivers") -Force }
    Copy-Item config.example.yaml $Stage -Force
    Get-ChildItem config/capabilities.example-*.yaml -ErrorAction SilentlyContinue |
        ForEach-Object { Copy-Item $_.FullName $Stage -Force }
    foreach ($legal in @("LICENSE", "NOTICE", "THIRD_PARTY_NOTICES.md", "COMMERCIAL.md", "LICENSING.md")) {
        Copy-Item -LiteralPath $legal $Stage -Force
    }

    # ── Zip it with forward-slash entry names ──────────────────────────────
    Add-Type -AssemblyName System.IO.Compression
    Add-Type -AssemblyName System.IO.Compression.FileSystem
    $zipPath = Join-Path $Dist $Archive
    $stageParent = Split-Path -Parent $Stage
    $zipStream = [System.IO.File]::Open($zipPath, [System.IO.FileMode]::Create)
    try {
        $zip = New-Object System.IO.Compression.ZipArchive($zipStream, [System.IO.Compression.ZipArchiveMode]::Create)
        try {
            foreach ($file in Get-ChildItem -Recurse -File $Stage) {
                $rel = $file.FullName.Substring($stageParent.Length + 1) -replace '\\', '/'
                $entry = $zip.CreateEntry($rel, [System.IO.Compression.CompressionLevel]::Optimal)
                $es = $entry.Open()
                try {
                    $fs = [System.IO.File]::OpenRead($file.FullName)
                    try { $fs.CopyTo($es) } finally { $fs.Dispose() }
                } finally { $es.Dispose() }
            }
        } finally { $zip.Dispose() }
    } finally { $zipStream.Dispose() }

    $hash = (Get-FileHash -Algorithm SHA256 $zipPath).Hash.ToLowerInvariant()
    "$hash  $Archive" | Set-Content -NoNewline (Join-Path $Dist "checksums.txt")
    # The installer also queries this when no version is pinned.
    '{"tag_name": "v' + $Version + '"}' | Set-Content -NoNewline (Join-Path $Dist "latest.json")

    $Base = To-FileUri $Dist
    $Api = "$Base/latest.json"

    # ── 1. Fresh install, resolving "latest" through the API stub ───────────
    Write-Host "-> install (latest)"
    $Prefix = Join-Path $Work "prefix"
    $env:OPENPANDA_RELEASE_BASE = $Base
    $env:OPENPANDA_RELEASE_API = $Api
    & powershell -NoProfile -ExecutionPolicy Bypass -File (Join-Path $Root "scripts/install.ps1") -Prefix $Prefix -NoService 2>&1 |
        Tee-Object -FilePath (Join-Path $Work "run1.log") | Out-Null
    $code = $LASTEXITCODE
    if ($code -eq 0) { Ok "installer exited 0" } else {
        Bad "installer exited $code"
        Get-Content (Join-Path $Work "run1.log") -Tail 20 | ForEach-Object { Write-Host "        $_" }
    }

    $Exe = Join-Path $Prefix "bin/panda.exe"
    if (Test-Path $Exe) { Ok "installed $Exe" } else { Bad "$Exe missing" }

    if (Test-Path $Exe) {
        $out = & $Exe version 2>&1 | Out-String
        if ($out -match [regex]::Escape($Version)) { Ok "installed binary reports '$($out.Trim())'" }
        else { Bad "binary reports '$($out.Trim())', expected $Version" }
    }

    $adapterCount = @(Get-ChildItem (Join-Path $Prefix "adapters") -ErrorAction SilentlyContinue).Count
    if ($adapterCount -gt 0) { Ok "adapters/ extracted ($adapterCount files)" } else { Bad "adapters/ empty" }

    $driverCount = @(Get-ChildItem (Join-Path $Prefix "drivers") -ErrorAction SilentlyContinue).Count
    if ($driverCount -gt 0) { Ok "drivers/ extracted ($driverCount files)" } else { Bad "drivers/ empty" }

    $voiceCount = @(Get-ChildItem (Join-Path $Prefix "extensions/voice") -ErrorAction SilentlyContinue).Count
    if ($voiceCount -gt 0) { Ok "extensions/voice/ extracted ($voiceCount files)" } else { Bad "extensions/voice/ empty" }

    foreach ($legal in @("LICENSE", "NOTICE", "THIRD_PARTY_NOTICES.md", "COMMERCIAL.md", "LICENSING.md")) {
        if (Test-Path (Join-Path $Prefix $legal)) { Ok "$legal extracted" } else { Bad "$legal missing" }
    }

    $userPath = [Environment]::GetEnvironmentVariable("Path", "User")
    $binDir = Join-Path $Prefix "bin"
    if (($userPath -split ";") -contains $binDir) { Ok "user PATH carries $binDir" }
    else { Bad "user PATH does not carry $binDir" }

    # ── 2. Re-run over an existing install (upgrade path, idempotency) ──────
    Write-Host "-> re-install (idempotency)"
    & powershell -NoProfile -ExecutionPolicy Bypass -File (Join-Path $Root "scripts/install.ps1") -Prefix $Prefix -NoService 2>&1 |
        Tee-Object -FilePath (Join-Path $Work "run2.log") | Out-Null
    if ($LASTEXITCODE -eq 0) { Ok "second install exited 0" } else {
        Bad "second install exited $LASTEXITCODE"
        Get-Content (Join-Path $Work "run2.log") -Tail 20 | ForEach-Object { Write-Host "        $_" }
    }
    $userPath2 = [Environment]::GetEnvironmentVariable("Path", "User")
    $entries = @($userPath2 -split ";" | Where-Object { $_ -eq $binDir })
    if ($entries.Count -le 1) { Ok "user PATH did not accumulate duplicates" }
    else { Bad "user PATH now lists $binDir $($entries.Count) times" }

    # ── 3. Explicit -Version (skips the API entirely) ───────────────────────
    Write-Host "-> install (pinned version)"
    $PinnedPrefix = Join-Path $Work "prefix-pinned"
    & powershell -NoProfile -ExecutionPolicy Bypass -File (Join-Path $Root "scripts/install.ps1") `
        -Prefix $PinnedPrefix -Version $Version -NoService 2>&1 |
        Tee-Object -FilePath (Join-Path $Work "run3.log") | Out-Null
    if ($LASTEXITCODE -eq 0) { Ok "pinned install exited 0" } else {
        Bad "pinned install exited $LASTEXITCODE"
        Get-Content (Join-Path $Work "run3.log") -Tail 20 | ForEach-Object { Write-Host "        $_" }
    }

    # ── 4. A wrong checksum must abort the install ──────────────────────────
    # If this path succeeded, the mandatory verification would be decoration.
    Write-Host "-> install (tampered checksum, must refuse)"
    $BadDist = Join-Path $Work "bad"
    New-Item -ItemType Directory -Path $BadDist -Force | Out-Null
    Copy-Item $zipPath (Join-Path $BadDist $Archive) -Force
    ("{0}  {1}" -f ("0" * 64), $Archive) | Set-Content -NoNewline (Join-Path $BadDist "checksums.txt")
    $env:OPENPANDA_RELEASE_BASE = To-FileUri $BadDist
    & powershell -NoProfile -ExecutionPolicy Bypass -File (Join-Path $Root "scripts/install.ps1") `
        -Prefix (Join-Path $Work "prefix-bad") -Version $Version -NoService 2>&1 |
        Tee-Object -FilePath (Join-Path $Work "run4.log") | Out-Null
    $log4 = Get-Content (Join-Path $Work "run4.log") -Raw
    if ($LASTEXITCODE -ne 0 -and $log4 -match "SHA-256 mismatch") {
        Ok "installer refused the mismatched checksum"
    } elseif ($LASTEXITCODE -eq 0) {
        Bad "installer accepted a mismatched SHA-256"
    } else {
        Bad "installer refused, but not for the checksum"
        Get-Content (Join-Path $Work "run4.log") -Tail 20 | ForEach-Object { Write-Host "        $_" }
    }

    # ── 5. Unknown version must fail cleanly, not half-install ─────────────
    Write-Host "-> install (missing release, must fail)"
    $env:OPENPANDA_RELEASE_BASE = To-FileUri (Join-Path $Work "empty")
    $env:OPENPANDA_RELEASE_API = (To-FileUri (Join-Path $Work "empty")) + "/latest.json"
    & powershell -NoProfile -ExecutionPolicy Bypass -File (Join-Path $Root "scripts/install.ps1") `
        -Prefix (Join-Path $Work "prefix-missing") -Version "9.9.9" -NoService 2>&1 |
        Tee-Object -FilePath (Join-Path $Work "run5.log") | Out-Null
    if ($LASTEXITCODE -ne 0) { Ok "installer failed for a nonexistent release" }
    else { Bad "installer reported success for a nonexistent release" }
    if (-not (Test-Path (Join-Path $Work "prefix-missing/bin/panda.exe"))) {
        Ok "no binary left behind by the failed run"
    } else {
        Bad "a failed run left a binary behind"
    }

    # ── 6. Logon-task registration (-Yes) ───────────────────────────────────
    # The path that keeps a Windows node alive across logons — and the task
    # name is a contract, not a detail: `panda uninstall` deletes
    # OpenPandaNode, so a rename here would leave the task registered forever,
    # relaunching a daemon whose binary is gone at every logon.
    #
    # Registering an ONLOGON task for the current user needs no elevation, but
    # a hardened runner can still refuse. That is reported as a skip with the
    # reason rather than a failure, because install.ps1 itself warns instead of
    # failing there — the suite must not be stricter than the thing it tests.
    Write-Host "-> install (-Yes, logon task registration)"
    $SvcPrefix = Join-Path $Work "prefix-service"
    # Sections 4 and 5 pointed the download base at a tampered tree and at an
    # empty directory on purpose. -Version only skips the API lookup, so
    # without this the archive 404s and section 6 fails for a reason that has
    # nothing to do with the logon task it is here to test.
    $env:OPENPANDA_RELEASE_BASE = $Base
    & powershell -NoProfile -ExecutionPolicy Bypass -File (Join-Path $Root "scripts/install.ps1") `
        -Prefix $SvcPrefix -Version $Version -Yes 2>&1 |
        Tee-Object -FilePath (Join-Path $Work "run6.log") | Out-Null
    if ($LASTEXITCODE -eq 0) { Ok "install with -Yes exited 0" } else {
        Bad "install with -Yes exited $LASTEXITCODE"
        Get-Content (Join-Path $Work "run6.log") -Tail 20 | ForEach-Object { Write-Host "        $_" }
    }

    # Read the task back. Both calls are defensive on purpose: schtasks writes
    # its "task does not exist" complaint to stderr, and this script runs with
    # $ErrorActionPreference = "Stop" — so a redirected native stderr can
    # surface as a terminating error (NativeCommandError) instead of the skip
    # this branch is trying to report, aborting the whole suite on the one path
    # that is supposed to degrade gracefully. stderr therefore goes to $null,
    # and $LASTEXITCODE carries the verdict.
    $taskXml = ""
    $registered = $false
    try {
        $taskXml = (& schtasks.exe /Query /TN "OpenPandaNode" /XML 2>$null | Out-String)
        $registered = ($LASTEXITCODE -eq 0)
    } catch { $registered = $false }

    if (-not $registered) {
        Write-Host "  skip  logon task not registered (install.ps1 warns rather than fails here)" -ForegroundColor Yellow
    } else {
        Ok "logon task OpenPandaNode registered"
        # The task has to point at *this* prefix: a task left over from an
        # earlier install keeps launching the old binary after an upgrade, and
        # nothing else in the suite would notice. It references the generated
        # panda-daemon.cmd wrapper (console-less tasks lose stdout, so the
        # wrapper appends it to daemon.log); the wrapper in turn bakes the
        # absolute exe path — the chain task→wrapper→binary is what must point
        # at this prefix. Two normalisations are not cosmetic — schtasks can
        # emit UTF-16, which decodes to NUL-interleaved text if the console
        # encoding is single-byte (that would fail the match on a perfectly
        # healthy task), and Windows paths are case-insensitive.
        $flat = ($taskXml -replace "`0", "").ToLowerInvariant()
        $expectedExe = (Join-Path $SvcPrefix "bin\panda.exe").ToLowerInvariant()
        $expectedWrapper = (Join-Path $SvcPrefix "bin\panda-daemon.cmd").ToLowerInvariant()
        if ($flat.Contains($expectedWrapper)) {
            Ok "logon task starts the installed daemon wrapper"
            $baked = (Get-Content (Join-Path $SvcPrefix "bin\panda-daemon.cmd") -Raw).ToLowerInvariant()
            if ($baked.Contains($expectedExe)) {
                Ok "daemon wrapper references the installed binary"
            } else {
                Bad "daemon wrapper does not reference $SvcPrefix\bin\panda.exe"
            }
        } else {
            Bad "logon task does not reference $SvcPrefix\bin\panda-daemon.cmd"
        }
    }

    # Clean up the way the product's own uninstall does — the task points inside
    # $Work, which the finally block deletes.
    try { & schtasks.exe /Delete /TN "OpenPandaNode" /F 2>$null | Out-Null } catch {}

    # ── 7. Timeout contract (source guard) ────────────────────────────────
    # Sections 1-6 exercise only file:// success paths; none of them can see a
    # stalled transfer. The limits are easy to "improve" back into a hang:
    # curl treats exit 28 (what --speed-limit produces) as a transient error,
    # so --retry re-runs the whole transfer with a fresh timer, and a larger
    # --max-time reopens the unbounded wait. Assert the shape of the limits in
    # the installer source the same way nodecli guards its command catalog.
    Write-Host "-> timeout contract"
    $installerSource = Get-Content (Join-Path $Root "scripts/install.ps1") -Raw
    $curlArgLines = @($installerSource -split "`n" | Where-Object { $_ -match '\$curlArgs\s*=' })

    if ($curlArgLines.Count -ne 2) {
        Bad "expected 2 curl argument constructions, found $($curlArgLines.Count)"
    } elseif (@($curlArgLines | Where-Object { $_ -match '"--retry"' }).Count -ne 0) {
        Bad "curl downloads still use --retry; a timeout would be retried with a fresh timer"
    } else {
        Ok "curl downloads do not retry timeouts"
        if (@($curlArgLines | Where-Object { $_ -match 'CurlTransferLimits|CurlJsonLimits' }).Count -eq 2) {
            Ok "both download paths use the shared limit sets"
        } else {
            Bad "a download path bypasses the shared limit sets"
        }
    }

    if ($installerSource -match 'CurlTransferLimits\s*=\s*@\("--max-time",\s*"(\d+)"') {
        $archiveMax = [int]$Matches[1]
        if ($archiveMax -gt 300) { Bad "archive --max-time is $archiveMax s (over the 300 s ceiling)" }
        else { Ok "archive --max-time is $archiveMax s" }
    } else { Bad "could not read the archive --max-time" }

    if ($installerSource -match 'CurlTransferLimits\s*=\s*@\(.*"--speed-time",\s*"(\d+)"') {
        $floorTime = [int]$Matches[1]
        if ($floorTime -gt 60) { Bad "--speed-time is $floorTime s (over the 60 s ceiling)" }
        else { Ok "--speed-time is $floorTime s" }
    } else { Bad "could not read --speed-time" }

    if ($installerSource -notmatch 'ReadWriteTimeout') { Bad ".NET fallback lost its body-read timeout" }
    else { Ok ".NET fallback bounds body reads" }

    if ($installerSource -notmatch 'ProxyOverride' -or $installerSource -notmatch 'NO_PROXY') {
        Bad "system-proxy bypass (ProxyOverride / NO_PROXY) is missing"
    } else { Ok "system-proxy bypass is present" }

    # ── Summary ────────────────────────────────────────────────────────────
    Write-Host ""
    if ($Fail -ne 0) {
        Write-Host "test-installers: FAILED ($Fail failed, $Pass passed)" -ForegroundColor Red
        exit 1
    }
    Write-Host "test-installers: OK ($Pass checks passed on windows/$arch)" -ForegroundColor Green
    # Exit explicitly. `pwsh -Command ". script.ps1"` hands the process the
    # script's $LASTEXITCODE when the script does not exit on its own, and
    # section 5 deliberately leaves it non-zero (it asserts the installer
    # fails), so a passing suite reported success and then failed the step.
    exit 0
}
finally {
    # The logon task points inside $Work, which is about to be deleted: if the
    # run threw before section 6's own cleanup, the task would survive pointing
    # at a binary that no longer exists — the exact residue this suite exists
    # to prove the product does not leave behind. Wrapped because
    # $ErrorActionPreference is "Stop", which turns a missing schtasks.exe into
    # a terminating error that 2>&1 alone would not absorb.
    try { & schtasks.exe /Delete /TN "OpenPandaNode" /F 2>&1 | Out-Null } catch {}
    # Best effort: the test added $Prefix\bin to the *user* PATH. On a
    # disposable runner that is harmless, but on a developer's machine it must
    # not survive the test.
    try {
        $cur = [Environment]::GetEnvironmentVariable("Path", "User")
        if ($cur) {
            $kept = @($cur -split ";" | Where-Object { $_ -and $_ -notlike "$Work*" })
            if (($kept -join ";") -ne $cur) {
                [Environment]::SetEnvironmentVariable("Path", ($kept -join ";"), "User")
            }
        }
    } catch {}
    Remove-Item -Recurse -Force $Work -ErrorAction SilentlyContinue
}
