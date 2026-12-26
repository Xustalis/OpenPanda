# Docs

OpenPanda project docs that are intentionally part of the public source tree.

## User guides

- [v0.1.x product direction](product.en.md) · [简体中文](product.md). Not another AI — when to add Panda on top of existing agents, the define → execute → verify loop, and the first-task acceptance scenario.

- [conversation-plan-goal.md](conversation-plan-goal.md) — persistent read-only planning, version confirmation and background goals shared by Web, CLI and TUI. (中文 · [English](conversation-plan-goal.en.md))

- [memory-lifecycle.md](memory-lifecycle.md) — long-term admission, categories, stable-key updates, memory graph, daily history, dreaming and project isolation. (中文 · [English](memory-lifecycle.en.md))

- [`release-v0.2.1.md`](release-v0.2.1.md) — v0.2.1「Cynosure」活人感共创初始化、任务与协作重设计、发布门禁与覆盖边界。 (中文 · [English](release-v0.2.1.en.md))

- [`release-v0.2.0.md`](release-v0.2.0.md) — v0.2.0「Cynosure」升级说明、发布前 CI 修正、回退步骤、发布门禁与覆盖边界。 (中文 · [English](release-v0.2.0.en.md))

- [`release-v0.1.6.md`](release-v0.1.6.md) — v0.1.6 local testing, installation, restart/rollback, release checks and coverage boundaries. (中文 · [English](release-v0.1.6.en.md))

- [`agent-execution.md`](agent-execution.md) — agent/subagent native model selection, concurrency/delegation limits, hot reload and safe parallel scope rules. Ships in `v0.1.6`; the settings it describes are in the release line. (中文 · [English](agent-execution.en.md) · [日本語](agent-execution.ja.md) · [Español](agent-execution.es.md) · [Deutsch](agent-execution.de.md))

- [`status.md`](status.md) — where the project stands: capability-by-capability status, what is verified vs. only built, the two plan entry points, and the known limits (trust model, i18n, actuator real-hardware validation, multi-hop). The 2026-12-26 entry records `v0.2.1` ("Cynosure": living-agent onboarding studio, redesigned Tasks & Collaboration UI, autonomous work / Exploration / TSync refinements, DTN tie-break fix, schema V106); earlier dated entries retain `v0.2.0` and `v0.1.x` history. (中文 · [English](status.en.md))
- [`install.md`](install.md) — install guide: one-line script, Homebrew, Windows, source builds, auto-start services, uninstall/purge, release process, install troubleshooting. (中文 · [English](install.en.md))
- [`faq.md`](faq.md) — FAQ by scenario: first steps, model configuration errors, agent adapters, task scheduling (tier-2 authorization, review, scope drift), sessions and interaction (side channel, rewind, file viewer, artifact preview, workspace map, hooks), multi-device networking (incl. the computer-use boundary), data locations, upgrades. (中文 · [English](faq.en.md))
- [`routing-layers.md`](routing-layers.md) — the three-layer routing contract (device pin / executor adapter / coordinator model), the two different things named "opencode", queue-forward fallback rules, and the mesh-secret diagnostics. (中文)
- [`protocol.md`](protocol.md) — P2P bus protocol distilled from `internal/bus`: WS + sealed-UDP transports, negotiated per-session AEAD and binary data frames, message envelope, hello/heartbeat/delegation/result/artifact/DTN/punch/pair frames, frame caps, the HMAC-membership + Ed25519-identity hello auth, LAN discovery beacons, trust-zone clamping, and the mesh-only rule for screen-capture tasks and their output. (中文 · [English](protocol.en.md))
- [`../SECURITY.md`](../SECURITY.md) — trust model (single shared secret, negotiated session AEAD + gated plaintext fallback, encrypted UDP/DTN planes, mesh-exclusive display content), deployment red lines, and the vulnerability reporting channel. (中文 · [English](../SECURITY.en.md) · [日本語](../SECURITY.ja.md) · [Español](../SECURITY.es.md) · [Deutsch](../SECURITY.de.md))
- [`windows-sandbox.md`](windows-sandbox.md) — Windows AppContainer task sandbox: temporary ACL grants, toolchain compatibility, strict read-policy refusals, hardlinks, loopback, pinned paths and recovery. (中文 · [English](windows-sandbox.en.md))
- [`design/`](design/README.md) — public architectural notes distilled from the implementation (routing/scoring/negotiation, entry/commander/defense/skills, self-evolution), plus the proposed [`v0.2.0` Personal Cognitive & Action Engine](design/v0.2.0/README.md) design set.
- [`design/v0.2.0/memory-and-autonomy-redesign.md`](design/v0.2.0/memory-and-autonomy-redesign.md) — the approved v0.2.0 design for memory tiers, hybrid retrieval and autonomous work, with its four implementation plans under `design/v0.2.0/plans/`. (中文)

The repository root also carries the public policy and legal texts (SECURITY,
CLA, TERMS, COMMERCIAL, CONTRIBUTING, CODE_OF_CONDUCT), the licensing note
[`LICENSING.md`](../LICENSING.md), the AI-agent working notes
([`CLAUDE.md`](../CLAUDE.md) / [`AGENTS.md`](../AGENTS.md)). The maintainer's historical
design drafts, test runbooks and point-in-time reports live outside the
repository under a local `author/docs/` tree; they are not tracked by git and
are not part of the public source tree.
