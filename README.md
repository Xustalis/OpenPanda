# 🐼 OpenPanda

**Not another AI — the one that runs them all.**

Tell Panda what needs to get done. It routes the work across your existing devices and coding agents, enforces human approvals and independent verification, and brings back the result.

Self-hosted · peer-to-peer · no vendor relay · ~40 MB RSS · macOS / Linux / Windows

[English](README.md) · [简体中文](README.zh-CN.md) · [日本語](README.ja.md) · [Español](README.es.md) · [Deutsch](README.de.md)

[Website](https://xustalis.github.io/OpenPanda/) · [Documentation](docs/README.md)

[![Release](https://img.shields.io/github/v/release/Xustalis/OpenPanda?label=release&color=blue)](https://github.com/Xustalis/OpenPanda/releases)
[![License: AGPL v3](https://img.shields.io/badge/License-AGPL_v3-blue.svg)](LICENSE)
![Go](https://img.shields.io/badge/Go-%E2%89%A51.26-00ADD8)
![Python](https://img.shields.io/badge/Python-%E2%89%A53.10-3776AB)
![Platforms](https://img.shields.io/badge/platforms-macOS%20%7C%20Linux%20%7C%20Windows-lightgrey)
![Memory](https://img.shields.io/badge/Memory%20Footprint-~40MB%20RSS-brightgreen)
![No Vendor Relay](https://img.shields.io/badge/Vendor%20Relay-None-success)

---

## ▶ Demo

![OpenPanda 50-second multi-device workflow](site/media/openpanda-demo.gif)

1. **The bottleneck** — juggling multiple AI windows and separate machines by hand, then manually checking whether "done" actually passed.
2. **One entry, parallel dispatch** — give OpenPanda one compound instruction; it decomposes the plan and routes stages across online devices and agents in parallel.
3. **Approval & verification** — risky actions pause for explicit human approval, and execution output is separated from independent verification before a task closes as done.

---

## ⚡ Why OpenPanda

You already use Claude Code, Codex, OpenCode, or other terminal agents. Each one runs inside a single terminal on a single machine, and none of them independently verifies whether a handoff actually passed. Keep your existing agent if it already handles the whole job. Add OpenPanda when work spans machines and tools you manage, and you want **defined acceptance → cross-device execution → independent verification** kept in one task.

OpenPanda strictly separates *returning an output* from *passing verification*:

- **Gate irreversible actions** — reversible steps run autonomously; destructive or external operations pause for explicit human approval inside an OS sandbox.
- **Never close unverified work** — runs without verification evidence do not silently settle as `done`; failures re-dispatch with the cause attached.
- **Survive disconnects** — peer-to-peer links run over your own network with no vendor relay; interrupted links buffer and resume without losing task custody.

```
┌─────────────────────────────────────────────────────────────┐
│                      You: One Command                       │
│           (Terminal TUI / Web Console / CLI Script)         │
└──────────────────────────────┬──────────────────────────────┘
                               │
                  ┌────────────▼────────────┐
                  │     🐼 OpenPanda        │
                  │   Route, Orchestrate,   │
                  │     Verify & Secure     │
                  └────────────┬────────────┘
                               │ Direct P2P links (WS + sealed UDP, no vendor relay)
     ┌─────────────────────────┼─────────────────────────┐
     │                         │                         │
┌────▼──────────────┐   ┌──────▼────────────┐   ┌────────▼────────────┐
│  MacBook (Worker) │   │  Linux Build Box  │   │  Raspberry Pi / SBC │
│  - Claude Code    │   │  - Codex / Docker │   │  - 24/7 Daemons     │
└───────────────────┘   └───────────────────┘   └─────────────────────┘
```

**Bundled adapters:** Claude Code, OpenAI Codex, OpenCode, Grok Build, DeepSeek Harness, Antigravity, Hermes, Pi, ZCode, OpenClaw, plus a generic bridge for any headless stdin/stdout CLI.

---

## 🚀 Quick Start

Install the single static Go binary (~40 MB RSS, no external runtime dependencies):

```bash
# macOS / Linux
curl -fsSL https://raw.githubusercontent.com/Xustalis/OpenPanda/main/scripts/install.sh | sh

# macOS (Homebrew)
brew install Xustalis/openpanda/openpanda
```

Windows (PowerShell): `irm https://raw.githubusercontent.com/Xustalis/OpenPanda/main/scripts/install.ps1 | iex`

Initialize and start:

```bash
panda init      # auto-detects hardware & installed agents; prompts for model config
panda           # interactive terminal TUI
panda web       # local web console
```

Pair a second machine on your network:

```bash
panda pair <peer-address>   # confirm the short code on device B with `panda pair confirm`
```

From source: `git clone` then `make build` (Go ≥ 1.26.12, no CGO). Upgrade in place: `panda update`.

---

## ✨ Capabilities

### Orchestration & Verification
- **Intent classification & persistent plans** — distinguishes chat, local queries, and executable work; multi-stage plans require confirmation before execution and goals resume across conversation rounds.
- **Supervision & independent checks** — judges completion against real executed commands and declared acceptance contracts (`panda task add --accept`), separating `done`, `unverified`, and `blocked`.
- **Multi-model failover & circuit breakers** — manages multiple model providers per node with health breakers, automatic fallback on quota/401/403 errors, loop detection, and live per-agent model/concurrency config.
- **Parallel multi-harness runs** — `panda task add --agents a,b --mode parallel` fans one instruction out to multiple agents and collects their verdicts; same-project parallel tasks run in path-scoped isolated worktrees.
- **Tiered approval & OS sandbox** — reversible operations proceed automatically; irreversible actions suspend for human approval; strict OS sandboxing, network allowlists, and secret redaction protect every run.

### Multi-Device P2P Mesh
- **LAN auto-discovery & Bluetooth-style pairing** — Ed25519 node identity, fingerprint admission, and negotiated per-session AEAD encryption over WebSocket + sealed UDP with NAT traversal.
- **Capability-based routing & hard pins** — nodes advertise hardware and installed agents via capability cards; `--nodes` hard-pins a target while `--preferred` allows tracked fallback.
- **Worktree-traveling & multi-hop relay** — file tasks carry their checkout to the executing node and pull chunked, resumable artifacts back across multi-hop relays on partial meshes.
- **Trust zones & actuator drivers** — per-peer trust tiers (`mesh`, `guarded`, `open`) clamp inbound/outbound exposure; reference drivers cover screen capture, GUI input, camera, mic, servo, notify, and serial MCU.

### Memory, Skills & Interfaces
- **Dual-layer memory & self-evolving skills** — separates user preferences (`USER.md`) from project facts (`MEMORY.md`), with session trees (`/fork`), auto-compaction, and reusable `SKILL.md` playbooks (`panda skill hub`).
- **Curated memory tiers** — what Panda knows about you, about itself, about the world and about each project lives as readable Markdown in a Vault; a consolidator is its only regular writer, and the event log is the truth under it.
- **Hybrid retrieval** — vectors plus BM25 with time decay, importance and diversity, query expansion and one hop of a relation graph; no keyword table decides anything.
- **Autonomous work in three levels** — draft, enqueue or execute per purpose, with its own model schedule, budget and hours; a tainted source is capped at sandboxed execution, and every action passes the same authorization kernel as a conversation.
- **Living Partner, causal calendar and peer circle** — every node has a name and one-line bio; quiet partner chat, bundle-bound schedules with conflict checks and 24-hour undo, consent-first sharing, delivery deduplication and direct multi-Panda group chat run over the encrypted mesh, with a mobile voice-first view.
- **Multiple entry points** — Bubble Tea TUI, zero-config Web Console (SSE live traces, workspace topology, kanban, Web Push), scriptable CLI (`panda ask`), `panda mcp` stdio server, experimental `panda rpc`, and `panda voice`.

---

## 🛠️ CLI Cheat Sheet

| Command | Description |
|---|---|
| `panda` | Launch the interactive terminal TUI |
| `panda ask "<query>"` | One-shot query, tool call, or task dispatch (`--agents a,b --mode parallel`) |
| `panda web` | Start the web console and open the browser (`--lan` to share on LAN) |
| `panda model` | Multi-model registry: `status`, `add`, `switch`, `test` |
| `panda nodes` | List online devices and capabilities; `nodes trust <id> mesh\|guarded\|open` |
| `panda pair` | Pair a new device over the LAN via short-code confirmation |
| `panda queue` | Inspect pending, running, and review tasks (`--watch` for live updates) |
| `panda approve <id>` | Approve a pending Tier-2 action |
| `panda plan run <file.yaml>` | Run multi-stage, multi-device pipelines (`plan example` writes a starter) |
| `panda task artifact <id>` | List or extract task output artifacts (`--list`, `--file`, `--out`) |
| `panda session` | List, fork, and resume conversation sessions (`session tree`) |
| `panda card` | Show, rescan, and edit this node's capability card |
| `panda skill` | Browse, import, and install `SKILL.md` playbooks |
| `panda mcp` · `panda rpc` | Expose node tools over MCP stdio · NDJSON embedding surface |
| `panda update` | Check for updates or self-update in place |
| `panda doctor` | Diagnose PATH, config, adapters, and database health |

---

## 🏗️ Architecture

```
┌─────────────────────────────────────────────────────────────┐
│ cmd/panda      Terminal TUI · Web Console · CLI · Voice     │
├─────────────────────────────────────────────────────────────┤
│ askengine      Intent classification · management tools     │
│ entry/plan     Prompt build · multi-stage decomposition     │
│ commander      3-Tier execution: Native · Agent · Manual    │
│ defense        Tiered gating · circuit breakers · anti-loop │
│ memory/skills  Dual-layer memory + self-evolving SKILL.md   │
├─────────────────────────────────────────────────────────────┤
│ sessions       Conversation trees · forking · compaction    │
│ auth/updater   Subscription OAuth (PKCE) · self-update      │
│ scheduler      Capability scoring · latency-weighted routes │
│ trust          Per-peer trust zones (mesh/guarded/open)     │
│ bus/ledger     WS + sealed-UDP transport · session AEAD ·   │
│                Ed25519 identity · capability cards          │
│ artifact       Chunked, resumable output bundles            │
│ security       Sandbox · net allowlists · secret redaction  │
│ storage        Pure Go SQLite (WAL mode)                    │
└─────────────────────────────────────────────────────────────┘
```

---

## Status

| Track | Description | Status |
|---|---|---|
| **Task delivery** | Dispatch to installed agents, track execution, recover safely, and return results with independent verification | v0.1.x product priority |
| **Multi-device collaboration** | Cross-node routing and scheduling over a P2P mesh (per-session AEAD, pairing, trust zones, multi-hop relays, path-scoped parallel worktrees) | ✅ Shipped in v0.1.x |

Capability-by-capability detail — what is verified, what is only built, and known limits — lives in [docs/status.en.md](docs/status.en.md); unreleased work is tracked in [CHANGELOG.md](CHANGELOG.md).

---

## 📜 Release history

Newest first. Full release notes live in [CHANGELOG.md](CHANGELOG.md).

| Version | Theme |
|---|---|
| **v0.2.1** — "Cynosure" | Living-agent co-creation onboarding (env perception, SSE reasoning & tool-calling blueprint, live theme switch), redesigned Tasks & Collaboration UI, exploration & draft-delivery refinements, DTN tie-break fix. |
| **v0.2.0** — "Cynosure" | Curated memory tiers with origin gate, autonomous work schedule (`tempo: light` default) & quiet inbox, Living Partner presence, Peer Circle & peer groups, unified console UI (schema 105). |
| **v0.1.7** — "Constellation" | Durable goals resume across rounds; plans require confirmation before execution; TaskSync adds device authorization and signed delivery (schema 77). |
| **v0.1.6** — "Constellation" | Honest completion and recovery integrity, stage acceptance contracts, critical-path scheduling, Claude Code relay discovery, hard device pins, unified console surface, Go 1.26.11 floor. |
| **v0.1.5** — "Constellation" | Single `network.exposure_mode` switch (loopback by default), explicit `verification: unverified` labelling, local fast-path imperatives, live agent execution config, bounded tool loops, nine-page site. |
| **v0.1.4** — "Constellation" | Deterministic workspace scout, evidence-based completion judging, structured pre-dispatch/mid-run clarification, docked console side surfaces, user-level auto-start service, lifecycle hooks. |
| **v0.1.3** — "Constellation" | Resilient console SSE reconnects and cursor-based timelines, pre-first-output grace window for silent thinking runs, additive index migration (v65). |
| **v0.1.2** — "Constellation" | Five conversation permission modes (`auto`/`manual`/`accept-edits`/`plan`/`bypass`), `panda task add --accept` orchestrator checks, grouped model connections, auto-start PATH fix. |
| **v0.1.1** — "Constellation" | Native OpenAI Responses & Google Gemini entry clients, CLI/TUI team & node parity, atomic cross-process writes, strict sandbox enforcement, console request/stream caps. |
| **v0.1.0** — "Constellation" | First stable release-grade cut with hardened installers, multi-hop relay artifact pulls, hello identity pinning, strict secret read denial, console dictation, per-agent model pins. |
| **v0.0.12** (preview) — "Constellation" | Parallel same-project worktrees, live task steering (`/queue`/`/inject`), consolidated Control/Workspace/Profile console, cross-process leases, dispensation-attempt fencing. |
| **v0.0.11** — "Rendezvous" | Negotiated per-session AEAD, Bluetooth-style `panda pair`, signed discovery beacons, multi-hop data-plane relay, computer-use drivers (`screen_capture`/`gui_input`), retrievable artifacts. |
| **v0.0.10** — "Apoapsis" | LAN discovery with fingerprint admission & TOFU pinning, worktree-traveling delegation, actuator drivers, session trees/forking, `panda rpc`, OAuth, OS sandboxing, AGPL-3.0 dual license. |
| **v0.0.9** (stable) — "Periapsis" | Hybrid WS + sealed-UDP/DTN transport, NAT hole punching, latency-weighted routing, Ed25519 identity, lite builds, remembered approvals. |
| **v0.0.8** (stable baseline) | Single-machine multi-agent orchestration baseline: intent classification, dispatch, supervision loop, model failover, tiered approval. |

---

## 🗺️ Roadmap

| Version | Theme |
|---|---|
| **v0.0.x** — the kernel | Completed kernel foundation: P2P mesh, pairing, session AEAD, trust zones, worktree delegation, actuator drivers, session trees, and OS sandboxing. |
| **v0.1.x** — task delivery | **A task stays one job even when its execution moves.** Prioritize capability-aware dispatch, safe recovery, and verified delivery with clear open items. See [docs/product.en.md](docs/product.en.md). |
| **v0.2.x** — self-evolution | **OpenPanda iterates on itself.** Agent-produced patch sets through a build → gate → human-merge pipeline, node-signed self-builds, and `self_evolution.mode` with signed-release fallback. |

---

## 🔭 Vision

We believe AGI will not live solely as a monolithic brain inside one cloud data center — it emerges when heterogeneous nodes collaborate across the devices and tools people actually own. Today, OpenPanda focuses on making that local-first execution and verification loop dependable on everyday developer machines. Deep-space and intermittent-link networks (DTN) illustrate the same coordination problem at its engineering limit: different nodes, different capabilities, links that come and go. That remains a long-term direction, not a supported deployment or evidence of flight testing.

---

## 📚 Documentation

Full documentation lives under [`docs/`](docs/README.md): [product direction](docs/product.en.md), [project status](docs/status.en.md), [install guide](docs/install.en.md), [FAQ](docs/faq.en.md), [bus protocol](docs/protocol.en.md), [agent execution guide](docs/agent-execution.en.md) (5 languages), and [conversation plans & goals](docs/conversation-plan-goal.en.md).

---

## 🤝 Contributing

1. Read [CONTRIBUTING.md](CONTRIBUTING.md), [SECURITY.en.md](SECURITY.en.md) (canonical Chinese: [SECURITY.md](SECURITY.md)), and [CODE_OF_CONDUCT.md](CODE_OF_CONDUCT.md).
2. Run `make gate` locally before opening a PR.
3. Non-trivial contributions require CLA assent — see [CLA.md](CLA.md) (docs/typos and `adapters/` are exempt).

---

## 📄 License

OpenPanda is dual-licensed:

- **Community** — [GNU Affero General Public License v3.0 or later](LICENSE) (`AGPL-3.0-or-later`)
- **Commercial** — proprietary terms for closed-source embedding or hosted use; see [COMMERCIAL.md](COMMERCIAL.md)

See [LICENSING.md](LICENSING.md) for trademark notices and prior MIT-licensed releases. Use of OpenPanda is subject to [TERMS.md](TERMS.md) ([中文](TERMS.zh-CN.md) · [日本語](TERMS.ja.md) · [Español](TERMS.es.md) · [Deutsch](TERMS.de.md)).
