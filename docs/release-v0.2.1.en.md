# v0.2.1 local test and release checklist

[中文](release-v0.2.1.md) · [Install](install.en.md) · [Status](status.en.md) · [Changelog](../CHANGELOG.md)

v0.2.1 “Cynosure” is dated 2026-12-26, keeps the Go 1.26.12 toolchain floor, and advances database schema to **V106** (`curiosity_topic_consent`: adds `curiosity_threads.source_entry_id` and archives legacy `active` curiosity rows with unknown `NULL` provenance). Official assets, checksums and signatures are published on GitHub Release. A version string alone neither proves that a resident process has switched nor distinguishes same-version source builds.

## v0.2.1 scope and pre-release fixes

| Area | Change and effect |
| --- | --- |
| Living-Agent Co-Creation Onboarding Studio | Added `GET /api/onboarding/context` (perceives local OS, architecture, active model and installed Agent CLIs) and SSE endpoint `POST /api/onboarding/interview/stream` (`StreamTurnsWithTools` with 3 safe proposal tools: `update_blueprint`, `suggest_replies`, `complete_setup`, 2-pass follow-up when Pass 1 emits only tool calls, and JSON fallback for relays without tool calling). Rebuilt the frontend with a paced 3.05s/3.6s splash opening, stepped shell, split-canvas live Configuration Blueprint (`confirmed` vs. `inferred` with rationale, live `theme` switching, dynamic quick replies, zero-placeholder composer, cancellable 5s auto-enter countdown with `aria-live="polite"`). |
| Multi-turn onboarding and relay compatibility | Added `normalizeWireTurns` / `normalizePlainWireTurns` to enforce a non-`assistant` leading turn and coalesce consecutive same-role turns, fixing 502 rejections on DeepSeek and OpenAI-compatible relays on turn 2+; tool calling eliminates multi-turn JSON-mode drift. |
| Onboarding policy persistence | `GET`/`POST /api/onboarding` now persists `sandbox_mode` (`off` / `standard` / `strict`) and `autonomy_tempo` (`off` / `light` / `balanced`, clamped to `light` on single-model nodes). |
| Tasks & Collaboration UI redesign | Redesigned `team.tsx` / `work-board.tsx` / `team.css` with a collapsible multi-column Agent Readiness card grid (official vendor icons, status pills, inline check details, semantic Check actions and optional-install bar), metric overview cards, a unified tab and New Task control bar, and an enhanced empty state. |
| Autonomous work, Exploration and TSync refinements | Sidebar opens drafts, upcoming events and commitments directly; local-first draft adoption; Exploration separates unverified excerpts from hypotheses and displays daily background pool usage; adds migration **V106** (`curiosity_topic_consent`: adds `curiosity_threads.source_entry_id` and archives legacy `active` rows with unknown provenance); completed/cancelled TSync tasks stop raising deadline signals, date-only deadlines cover the full local day, and supported harness handoffs preserve task goals. |
| Scheduler DTN tie-break fix | `ContactNextHop` earliest-arrival scan now breaks equal-cost ties by lowest node id so DTN custody stops flapping between equal relays (verified by a 500-run test). |
| Frontend cleanup | Removed dead legacy CSS selectors (`setup-flow.css` and `team.css`) and 28 verified-unused legacy i18n keys across all five web locales while preserving strict 5-locale parity. |

## Upgrade notes and compatibility

- **Upgrading from `v0.2.0` (V105)**: startup automatically migrates to **V106** (`curiosity_topic_consent`), with no breaking config changes and no new wire frames. Because `v0.2.0` cannot open a V106 database and automatic `pre-v0.2.0.bak` only runs for `schema < 88`, back up the database before upgrading if you need a rollback path to `v0.2.0`.
- **Upgrading from `v0.1.x` (schema ≤ 87)**: startup creates `openpanda.db.pre-v0.2.0.bak` (`0600` on POSIX) before migrating to **V106**. A `v0.1.x` binary cannot open a V106 database directly.
- **Autonomy defaults and clamping**: autonomous work defaults to `tempo: light`. Zero registered models clamp to `off` via `NormalizeForModels`; single-model nodes keep `light` and clamp `balanced`/`abundant` to `light`; explicit `tempo: off` keeps zero background work and tokens.
- **Toolchain floor**: requires Go **1.26.12+**, Node.js/npm (console build) and Python 3 (adapters and voice scripts).

## Resident processes and rollback

An already-running process keeps its old executable after atomic replacement. Confirm `panda queue --state running` is empty and check for active Web/TUI model turns and Side requests first. `panda service restart` restarts the console service only; the daemon is a separate service.

| Daemon platform | Restart an already registered service |
| --- | --- |
| macOS | `launchctl kickstart -k "gui/$(id -u)/com.openpanda.node"` |
| Linux | `systemctl --user restart openpanda.service` |
| Windows PowerShell | `schtasks /End /TN OpenPandaNode` then `schtasks /Run /TN OpenPandaNode` |

Use only the command for the actual registered service. Exit manually started processes normally and launch from the new path.

**Rollback**: stop the daemon and console service, then restore the backed-up binary together with matching `adapters/`, `drivers/` and `extensions/voice/` files. Rolling back from `v0.2.1` to `v0.2.0` requires restoring a pre-upgrade V105 database backup (a `v0.2.0` binary cannot open a V106 database). Rolling back to `v0.1.x` requires restoring `openpanda.db.pre-v0.2.0.bak` (and the pre-upgrade config backup). Do not open a V106 database with an older binary, and do not copy only the live SQLite main file as a backup.

## Pre-release verification record and checklist

Local verification on 2026-12-26 (macOS arm64, Go 1.26.12):

1. **Build and static checks**: `make fmt-check`, `make vet`, `make staticcheck`, `make vuln` (0 reachable vulnerabilities), `make build` and `make build-variants` (native lite and linux/arm `GOARM=7`) passed.
2. **Tests and race detector**: `make test-go`, `make race-focused` (including `core`, `askengine` and `webui/panel`), `make adapter-test` (140 passed, 1 skipped), `make web-gate` (`tsc --noEmit`, 657 unit tests passed, `vite build`) and all four TUI PTY contracts (`tui-pty-test`, `tui-pty-exit-test`, `tui-pty-side-test`, `tui-pty-sidebar-test`) passed.
3. **Docs and site**: `sh scripts/check-docs.sh` (`OK`) and `make site-check` (53/53) passed.
4. **Packaging and verification (release CI / pre-tag)**: `make package VERSION=0.2.1`, `sh scripts/verify-release.sh 0.2.1`, `scripts/render-homebrew-formula.sh 0.2.1`, `scripts/check-macos-app.sh dist/OpenPanda.app --allow-unsigned` and isolated `panda version --json` (`"version": "0.2.1"`, `"schema": 106`).

## Release ordering

Follow the repository release gate strictly:

1. Merge via PR into `main` only after every required CI check on the PR is green;
2. Wait for the push-triggered `Gate` workflow on `main` for that exact merge commit SHA to pass;
3. Create and push the annotated tag `v0.2.1` to trigger `.github/workflows/release.yml` (CLI archives, macOS `.dmg`, Windows installer, `checksums.txt`, `checksums.txt.sig` and Homebrew formula);
4. Confirm both the GitHub Release assets and GitHub Pages deployment (`.github/workflows/pages.yml`) succeed.

## Coverage boundaries and known limits

- **Desktop installer signing**: when `OPENPANDA_CODESIGN_IDENTITY`, `OPENPANDA_NOTARY_PROFILE` and `OPENPANDA_WIN_CERT_PFX` are absent from repository secrets, the macOS `.dmg` is ad-hoc signed and the Windows `-setup.exe` is unsigned.
- **Not verified locally**: release-key signing and notarization, Windows installer build (requires ISCC/signtool on Windows), Windows/Linux runtime on real machines, a fresh multi-device WAN rerun and public site deployment.
- **Optional dependencies and long-term gates**: `extensions/voice/*.py` requires `numpy` and local audio hardware at runtime; authorized EventKit paths, all third-party model relays and long-term daily-use gates remain tracked in [Project status](status.en.md).
