# v0.2.0 local test and release checklist

[中文](release-v0.2.0.md) · [Install](install.en.md) · [Status](status.en.md) · [Changelog](../CHANGELOG.md)

v0.2.0 “Cynosure” is dated 2026-12-25, raises the toolchain floor to Go 1.26.12, and migrates the database schema to **V105**. Official assets, checksums and signatures are published on GitHub Release. A version string alone neither proves that a resident process has switched nor distinguishes same-version source builds.

## Pre-release CI findings and fixes

| Trigger | Effect and fix |
| --- | --- |
| Pooled `agentSession.turn()` cleared `s.stderr.evSink` immediately on return | A fast stdout result could finish before the separate stderr copier goroutine forwarded `{"type":"event","ev":"session"}`, dropping `adapter_session_mint` (reproduced under `-race` and load). `turn()` now delivers `res.SessionID` deduplicated before clearing the sink, covered by a regression test (`88e7e717`) |
| `FileCalDAVCredentials` rejected `info.Mode().Perm()&0o077 != 0` on Windows | Go reports `0666` for ordinary files on Windows, rejecting every valid credential file. The POSIX mode check is now skipped on Windows while remaining enforced on POSIX hosts (`88e7e717`, `954ad2b9`) |
| Concurrent SQLite handles running heavy migrations waited only for the 5s `busy_timeout` | Under `-race` or slow flash storage, a heavy migration (`phase0_baseline`, v0.2.0 backfill) could hold the write lock past 5s and fail the second handle with `SQLITE_BUSY`. `runMigration` now retries `BEGIN IMMEDIATE` on `SQLITE_BUSY` for up to 30s (`954ad2b9`) |
| `scripts/test-installers.sh` grepped for an unquoted systemd `ExecStart` path | Aligned the assertion with the quoted path produced by `systemd_quote` in `scripts/install.sh`; verified green on Ubuntu CI (`88e7e717`) |
| `TestAcceptMirrors*` and isolated approval tests seeded tasks after `startPair` | Reconnect verdict reconciliation could push the task row before the second store insert, hitting `UNIQUE constraint failed`. Tests now seed both rows before `startPair` |
| Windows POSIX-mode / shell-stub tests and `file:///C:/...` assertion | Added Windows skips or guards to `relay_defaults_test.go`, `v020_migration_test.go`, `web_research_test.go` and `caldav_test.go`, and updated `pdf_test.go` for the RFC 8089 leading `/` (`88e7e717`, `954ad2b9`) |
| Inno Setup 6.7.1 does not bundle `Languages\ChineseSimplified.isl` | Windows installer compilation aborted in release CI. Guarded the entry behind `#ifdef HaveChineseSimplified` so builds use `ChineseSimplified.isl` when installed and fall back to built-in `Default.isl` otherwise (with UTF-8 BOM on `openpanda.iss`) |

## Upgrade notes and compatibility

- **Automatic backup and forward migration**: upgrading from `v0.1.x` (schema ≤ 87) writes `openpanda.db.pre-v0.2.0.bak` (`0600` on POSIX) before migrating to **V105**. A `v0.1.x` binary cannot open a V105 database directly.
- **Autonomy defaults and clamping**: autonomous work defaults to `tempo: light`. Nodes with zero registered models clamp to `off` via `NormalizeForModels`; single-model nodes keep `light` and clamp `balanced`/`abundant` to `light`; explicit `tempo: off` keeps zero background work and tokens. Legacy slot and pool configs merge once on startup with a backup.
- **Wire compatibility**: `EdSigV2` hello signatures cover `XPub` and `Caps` with downgrade protection while keeping `v0.1.7` peer compatibility via `AuthHopsSig` and `legacyMaxContextDataBytes`.
- **Toolchain floor**: requires Go **1.26.12+**, Node.js/npm (console build) and Python 3 (adapters and voice scripts).

## Resident processes and rollback

An already-running process keeps its old executable after atomic replacement. Confirm `panda queue --state running` is empty and check for active Web/TUI model turns and Side requests first. `panda service restart` restarts the console service only; the daemon is a separate service.

| Daemon platform | Restart an already registered service |
| --- | --- |
| macOS | `launchctl kickstart -k "gui/$(id -u)/com.openpanda.node"` |
| Linux | `systemctl --user restart openpanda.service` |
| Windows PowerShell | `schtasks /End /TN OpenPandaNode` then `schtasks /Run /TN OpenPandaNode` |

Use only the command for the actual registered service. Exit manually started processes normally and launch from the new path.

**Rollback**: stop the daemon and console service, restore the backed-up binary together with matching `adapters/`, `drivers/` and `extensions/voice/` files. If the database was migrated to V105, restore `openpanda.db.pre-v0.2.0.bak` (and the pre-upgrade config backup). Do not open a V105 database with a `v0.1.x` binary, and do not copy only the live SQLite main file as a backup.

## Release verification checklist

1. **Build and static checks**: `make fmt-check`, `go mod tidy -diff`, `go vet ./...` (including `GOOS=linux` and `GOOS=windows`), `staticcheck ./...`, `govulncheck ./...` (zero reachable vulnerabilities).
2. **Tests and race detector**: `make test-go`, `make race-focused`, `make test-python`, `make web-gate`, and all four TUI PTY contracts (`tui-pty-test`, `tui-pty-exit-test`, `tui-pty-side-test`, `tui-pty-sidebar-test`).
3. **Cross-platform and installers**: macOS/Windows test suites, Ubuntu/Windows installer regressions (`scripts/test-installers.sh` / `test-installers.ps1`), `sh scripts/check-docs.sh`, `make site-check`, `sh scripts/check-actions-pinned.sh`.
4. **Packaging and verification**: `make package VERSION=0.2.0`, `sh scripts/verify-release.sh 0.2.0`, `scripts/render-homebrew-formula.sh 0.2.0`, `scripts/check-macos-app.sh dist/OpenPanda.app --allow-unsigned`.
5. **Isolated E2E smoke**: verify `panda version --json` (`schema: 105`), `init` (`0600`), `detect --json`, `channel status`, `mcp` tool surface, `daemon` and a multi-stage `plan run`.

## Release ordering

Follow the repository release gate strictly:

1. Merge via PR into `main` only after every required CI check on the PR is green;
2. Wait for the push-triggered `Gate` workflow on `main` for that exact merge commit SHA to pass;
3. Create and push the annotated tag `v0.2.0` to trigger `.github/workflows/release.yml` (CLI archives, macOS `.dmg`, Windows installer, `checksums.txt`, `checksums.txt.sig` and Homebrew formula);
4. Confirm both the GitHub Release assets and GitHub Pages deployment (`.github/workflows/pages.yml`) succeed.

## Coverage boundaries and known limits

- **Desktop installer signing**: when `OPENPANDA_CODESIGN_IDENTITY`, `OPENPANDA_NOTARY_PROFILE` and `OPENPANDA_WIN_CERT_PFX` are absent from repository secrets, the macOS `.dmg` is ad-hoc signed and the Windows `-setup.exe` is unsigned.
- **Optional dependencies and real-device scope**: `extensions/voice/*.py` passed syntax checks, while runtime use depends on `numpy` and local audio hardware; real multi-device networking, authorized EventKit paths, all third-party model relays and long-term daily-use gates remain tracked in [Project status](status.en.md).
- **CI runner capacity**: GitHub Actions `macos-latest` / `macos-15` arm64 runners can time out in queue during peak load and must be rerun green before merging and tagging.
