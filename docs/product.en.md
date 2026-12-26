# OpenPanda v0.1.x product direction

[简体中文](product.md)

**Not another AI — the one that runs them all.**

Tell Panda what needs to get done. It routes the work across your existing devices and agents, separates returning output from passing verification, and brings back a verifiable result.

## When to add Panda

If your current agent or harness handles the whole job, keep it. Panda is for people who already have several agents or devices but still do the handoffs themselves. Your laptop may have the code and conversation, while a build machine has the test environment. Both can do their part; you still have to collect and check the result.

Panda's choice is to **bring back cross-device work as one job, using agents you already have on machines you manage**. Where work runs can change. Its goal, permissions and artifacts need clear ownership. Scheduling and node relays do not require a Panda-hosted service. External model APIs and agent services still handle data according to their own policies.

## What v0.1.x prioritizes (Define → Execute → Verify)

1. **Define what done means.** Let users state the outcome and acceptance criteria. Respect an explicit device constraint. Otherwise, prefer the simplest eligible route rather than distributing work for its own sake.
2. **Dispatch, gate and recover.** Select executors by tools, environment and authorization; pause irreversible actions for explicit human approval. Resume or retry only when safe. When a permission or capability is missing, or a step cannot safely replay, explain the blocker and identify the decision a person needs to make.
3. **Verify and deliver.** Returning an output is not the same as passing verification. Show actual execution location, steps, artifacts, verification and remaining work at the origin. For independent pass criteria, use `panda task add --accept` to supply checks the executor actually runs. Keep not run, not verified and failed verification distinct. Refreshes, reconnects and retries must not mix evidence from different attempts.

Desktop and mesh improvements are prioritized by how much they help that path. In the long run, we believe distributed intelligence emerges from collaboration across the nodes people actually own rather than a single cloud data center; satellites and larger intermittent-link networks represent the engineering limit of that same problem and remain long-term directions, not v0.1.x deployment commitments.

## v0.2.0 "Cynosure": memory, autonomous work and a living partner (2026-12-25)

The v0.1.x line is define → execute → verify. v0.2.0 adds four groups of capability on top of it.

1. **Memory tiers.** What Panda knows about you, about itself, about the world and about each project is kept apart in files you can read and edit. The episodic layer is the event log; only content that passes the origin gate and the consolidator reaches the curated tier. Retrieval is vector plus BM25 with time decay, importance and diversity, and no keyword table decides anything.
2. **Autonomous work in levels.** Four tempo tiers default to `light` (speculative prep, sense summarization and ephemeral state rechecks; zero registered models clamp to `off`, while a single registered model keeps `light` and clamps `balanced`/`abundant` to `light` via `NormalizeForModels`); an explicit `off` still guarantees zero background tokens. Six semantic slots route through model pools, strategies and per-pool budgets. Planning reads a work brief assembled from memory first, and execution goes through the existing authorization kernel. A missing Grant downgrades the work, a tainted source is capped at sandboxed execution, and an exhausted budget stops it.
3. **Causal calendar bundles.** Text and screenshot schedules become events, reminders and preparation tasks bound to one causal bundle. Rescheduling and cancellation are atomic and conflict-checked, with a 24-hour undo that never overwrites work finished during the undo window.
4. **Living partner and peer circle.** Every device has a name and one-line bio, and the partner conversation does not expose old history by default. PeerNote, consent-first redacted sharing, delivery deduplication and cross-node group chat use the existing encrypted bus. The mobile view provides partner cards, reminders, approvals, group messages and voice input.

The designs are [`design/v0.2.0/memory-and-autonomy-redesign.md`](design/v0.2.0/memory-and-autonomy-redesign.md) and [`design/v0.2.0/living-partner-and-peer-society.md`](design/v0.2.0/living-partner-and-peer-society.md); their implementation plans are in `plans/` beside them. The local implementation and gate are complete, while release signing and the Windows installer still require release-environment verification.

### v0.2.1 experience & collaboration polish (2026-12-26)

Building on the v0.2.0 cognitive and autonomy kernel, v0.2.1 polishes first-run onboarding and daily collaboration: the **living-agent co-creation onboarding studio** perceives the local environment and installed agents via `GET /api/onboarding/context`, streams tool-calling dialogue to update a live blueprint separating confirmed from inferred fields (approval, sandbox, autonomy tempo and live theme switching), and closes with a cancellable 5-second auto-enter countdown; **Tasks & Collaboration** is redesigned into a collapsible multi-column Agent Readiness card grid with metric cards and a unified control bar; **autonomous work, Exploration and TSync** gain direct sidebar entry points, excerpt-vs-hypothesis separation, daily background pool visibility and a DTN equal-cost tie-break fix.

## A task to judge the experience by

From a laptop, ask Panda to run a project's tests and bring back the failing cases and raw output without changing the source. Try it locally first, then name a paired build machine that has the required tools and an agent. Check the actual executor, output and verification in the original conversation. If the job cannot recover after an interruption, it should be clear what ran, what evidence is missing and who needs to act next.

This is an acceptance scenario for v0.1.x, not a new test report. See [project status](status.en.md) for verified paths, environments and limits, and the [execution guide](agent-execution.en.md) and [routing rules](routing-layers.md) for details.
