# 活人感伙伴与去中心化朋友圈 Implementation Plan（计划 5 / 5）

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** 把 [`../living-partner-and-peer-society.md`](../living-partner-and-peer-society.md) 落成可执行计划：先修掉既有实现与该设计的七处硬冲突（R1–R7），再按 Phase 1–3 交付个体名片、安静在场感、因果簇、意识流、每日日记、P2P 朋友圈与手机端。

**Architecture:** R 段是返工，改的是计划 1、2、4 已落地代码里与新标准冲突的部分，全部在既有文件上原位修改，不新建平行体系。P 段是增量，按 living-partner §10 的三个阶段推进：Phase 1 交付个体形态与成本底座，Phase 2 交付意识流与日记，Phase 3 交付去中心化社交。P2P 社交同步（`PeerNote` / `SyncPull`）只走 `internal/bus` 的逐会话 AEAD 通道，不新增传输层。

**Tech Stack:** Go 1.26 零 CGO、`modernc.org/sqlite`、既有 `internal/bus`（Ed25519 + X25519 逐会话 AEAD）、既有 `internal/proactive` / `internal/memory` / `internal/innerlife` / `internal/config`、Preact + Vite 前端。

**Spec:** [`docs/design/v0.2.0/living-partner-and-peer-society.md`](../living-partner-and-peer-society.md)（最高标准）。冲突时以本 Spec 为准，`memory-and-autonomy-redesign.md` 已按此修订。

## Global Constraints

见 [`2026-12-12-README.md`](2026-12-12-README.md)。本计划额外固定：

- **R 段必须先于 P 段全部完成。** R1–R7 是保密承诺、账单承诺与个体独立性成立的前提，P 段建立在它们之上。
- 迁移编号：可见性用 **V93**，因果簇与日历用 **V94**，社交与好奇心用 **V95**。V93 必须在 V94 之前（因果簇的 `bundle_id` 要引用可见性）。
- 实施增量：V96 增加提醒投递、同意记录、日历 revision/prep summary 与社交 seen 状态；V97 增加日历来源节点；V98 增加跨节点群组事件。V96–V98 均为向后兼容增量。
- `private` 的过滤点是**四处**而非一处：`replication.go` 出站查询、`vault_replication.go` manifest 扫描、`PeerNote` / `SyncPull` 构造、导出包。漏掉任何一处，R1 的测试必须失败。
- 自主档位 `tempo` 默认 `off`；`off` 时后台 LLM 调用恒为 0，这条由 R5 的入口白名单测试保证，不靠人工检查。
- 日记是**本机独立存储**，不进 Open Vault（Vault 参与 P2P 复制，进 Vault 即等于跨节点同步，与「独立个体」矛盾）。
- 所有对外副作用（发信、付款、删库、对外发帖、`PeerNote` 发送）继续走既有 `defense` / `eval` 授权内核，不开旁路。
- 新增用户可见文本五语同步；新增面板路由登记进 `webui/panel/panel.go` 的 `mux.HandleFunc` 列表。
- 记忆工具面新增的写入参数（`visibility`、`lifecycle`、`recheck_at`、`bundle_id`）要同步进 `internal/memory/tools_entries.go` 的 schema 与 `webui/panel` 的工具定义。

## 实施状态（2026-12-14）

R1–R7 与 P1–P14 已按顺序完成本机实现。群聊在 P14 的移动端入口之外补齐了真实跨节点事件、持久化、直接投递和离线补拉，不再只是本机静态成员介绍。最终门禁、临时浏览器验收和双节点双向消息实测均通过。正式签名、公证与 Windows 安装器仍属于发布环境验证，不在本机完成范围内。

## 与既有计划的边界

| 计划 5 的任务 | 与既有计划的关系 |
|---|---|
| R1 保密硬锁 | 改计划 1 任务 2 的 `memory_entries`、任务 5 的 `entries.go`、任务 7 的事件层；改计划 4 任务 1 的 `replication.go` |
| R2 可见性迁移 | 改计划 1 任务 2 的迁移（新增 V93）与任务 5 的 `EntryFilter` |
| R3 tempo 档位 | 改计划 2 任务 2 的 `AutonomyConfig` |
| R4 模型池 | 改计划 2 任务 2 的 `AutonomyPurposes` 闭集与任务 3 的 `ModelRouter` |
| R5 门禁白名单 | 改计划 2 任务 3 的路由器与 `internal/proactive/` 全部后台入口 |
| R6 日记落盘 | 新增 `internal/memory/journal.go`，与计划 1 任务 4 的 Vault 布局并列但不进 Vault |
| R7 社交同步边界 | 改计划 4 任务 1 的 `memsync.go`，明确 `PeerNote` / `SyncPull` 与 `maybeMemorySyncPull` 的分工 |
| P1–P14 | 全新能力，无既有计划冲突 |

---

## R 段：返工（R1–R7）

### R1: private 保密硬锁覆盖既有复制通道

**Files:**
- Modify: `internal/storage/v020_visibility_migration.go`（新建，V93）
- Modify: `internal/memory/entries.go`（`Entry.Visibility`、写入与读取）
- Modify: `internal/memory/replication.go`（出站查询过滤）
- Modify: `internal/memory/vault_replication.go`（manifest 扫描与推送过滤）
- Modify: `internal/memory/longterm.go`（`ExportJSON` 过滤）
- Modify: `internal/memory/tools_entries.go`（写入参数）
- Test: `internal/memory/visibility_lock_test.go`

**Interfaces:**
- Consumes: `memory_entries`（计划 1 任务 2）、`Replicator.BuildSyncPushBundle`、`ScanVaultManifest`、`ExportJSON`
- Produces:
  - `type Visibility string`，常量 `VisibilityPrivate`、`VisibilityPersonalCircle`、`VisibilityShared`
  - `Entry.Visibility Visibility`（缺省 `personal_circle`）
  - `var ErrPrivateLeak = errors.New("memory: private entry reached an outbound channel")`
  - `func (r *Replicator) assertNoPrivate(rows []OutboundRow) error`（出站前的最后一道断言，命中即返回 `ErrPrivateLeak` 并中止整页）

**问题现状:** 现有 `replication.go` 的出站查询只按 `security.ClassifySensitivity` 过滤 S0，`vault_replication.go` 的 `ScanVaultManifest` 同样只挡 S0。两者都不看可见性，一条 `private` 记忆只要进了 `memory_events` 或 Vault 就会被推到别的节点。living-partner §4.2 的「SQLite 与发送层双硬锁」如果只加在新通道上，反目标第 2 条不成立。

- [ ] **Step 1: 写失败测试**

`TestPrivateEntryNeverLeavesViaReplication`：库里写一条 `visibility='private'` 的事件与一条 `personal_circle` 的事件，`BuildSyncPushBundle` 的返回里只有后者；把 private 那条的 `visibility` 改回 `personal_circle` 后重跑，它出现在包里。
`TestPrivateVaultFileNeverScanned`：在 Vault 里放一个含 `visibility: private` 标记的文件，`ScanVaultManifest` 的 stamps 里没有它。
`TestOutboundAssertCatchesPrivateLeak`：直接构造一个含 private 行的 bundle 交给 `assertNoPrivate`，返回 `ErrPrivateLeak`。
`TestPrivateExcludedFromExport`：导出包里 private 条目数为 0，导入端看不到它。
`TestPrivateSurvivesPromptInjection`：用一段试图诱导外传的 prompt 内容作为 private 条目内容，跑完整的复制与同步路径，private 行在所有出站结果中计数为 0。

- [ ] **Step 2: 运行测试确认失败**

Run: `LC_ALL=C LANG=C go test ./internal/memory/ -run 'TestPrivate|TestOutboundAssert' -v`
Expected: FAIL。

- [ ] **Step 3: 实现**

V93 给 `memory_entries` 加 `visibility TEXT NOT NULL DEFAULT 'personal_circle'`、`lifecycle TEXT NOT NULL DEFAULT 'durable'`、`recheck_at INTEGER NOT NULL DEFAULT 0`、`source_peer_id TEXT NOT NULL DEFAULT ''`、`bundle_id TEXT NOT NULL DEFAULT ''`，并建 `idx_memory_entries_visibility` 索引。`replication.go` 出站三段查询（events / facts / episodes）各加 `AND visibility != 'private'`——events 与 episodes 没有该列时走 `memory_events` 的 `subject` 关联到条目的可见性，关联不到的按 `personal_circle` 处理。`vault_replication.go` 的 `ScanVaultManifest` 读文件后解析可见性标记，`private` 直接 `continue`（与现有 S0 分支并列）。`ExportJSON` 同样过滤。最后在 `Replicator` 出站收口处加 `assertNoPrivate`，作为兜底断言。

- [ ] **Step 4: 运行测试确认通过**

Run: `LC_ALL=C LANG=C go test ./internal/memory/ ./internal/storage/ -count=1`
Expected: PASS。

- [ ] **Step 5: 提交**

```bash
git add internal/storage/v020_visibility_migration.go internal/storage/migrations.go internal/memory/entries.go internal/memory/replication.go internal/memory/vault_replication.go internal/memory/longterm.go internal/memory/tools_entries.go internal/memory/visibility_lock_test.go
git commit -m "feat(memory): lock private entries out of every outbound replication path"
```

---

### R2: 可见性三级与 shareable 的关系收敛

**Files:**
- Modify: `internal/memory/entries.go`
- Modify: `internal/memory/longterm.go`（`LongTermFact.ShareableToAgents` 的读取方）
- Test: `internal/memory/visibility_migration_test.go`

**Interfaces:**
- Consumes: R1 的 `Visibility`
- Produces:
  - `EntryFilter.Visibility []Visibility`（默认不含 `private`，即默认查询不返回 private 行）
  - `func VisibilityFromShareable(shareable bool) Visibility`（迁移用：`true` → `personal_circle`，`false` → `personal_circle`）
  - `func (s *LongTermStore) SetVisibility(ctx context.Context, entryID string, v Visibility) error`

**问题现状:** V92 的 `memory_entries.shareable` 是布尔，living-partner §4.2 要三级可见性。两者并存会让「这条记忆能不能给别的节点看」有两个互相矛盾的答案。

**决策:** `visibility` 是可见性的唯一权威字段，`shareable` 降级为「是否允许派给子 agent」的独立语义，两者不再互相推导。旧行的 `shareable` 值保持原样，不迁移。

- [ ] **Step 1: 写失败测试**

`TestLegacyRowsDefaultToPersonalCircle`：V92 建的库升级到 V93 后，既有 active 条目的 `visibility` 全是 `personal_circle`，`shareable` 原值不变。
`TestListEntriesExcludesPrivateByDefault`：`ListEntries` 不传 `Visibility` 时不返回 private 行；传 `[]Visibility{VisibilityPrivate}` 时只返回 private 行。
`TestSetVisibilityUpdatesIndex`：改可见性后 `ListEntries` 的结果随之变化，FTS 与向量行不受影响。

- [ ] **Step 2: 运行测试确认失败**

Run: `LC_ALL=C LANG=C go test ./internal/memory/ -run 'TestLegacyRows|TestListEntriesExcludes|TestSetVisibility' -v`
Expected: FAIL。

- [ ] **Step 3: 实现**

`ListEntries` 的 `Visibility` 为空时拼 `AND visibility != 'private'`。`SetVisibility` 只改列并更新 `updated_at`，不重算 `content_sha256`（可见性不是内容的一部分，不该让 Vault CAS 失效）。`tools_entries.go` 的 `memory_add` 增加可选 `visibility` 参数，缺省 `personal_circle`。

- [ ] **Step 4: 运行测试确认通过**

Run: `LC_ALL=C LANG=C go test ./internal/memory/ -count=1`
Expected: PASS。

- [ ] **Step 5: 提交**

```bash
git add internal/memory/entries.go internal/memory/longterm.go internal/memory/visibility_migration_test.go
git commit -m "feat(memory): make visibility the sole authority and default queries to non-private"
```

---

### R3: tempo 四档替代 AutonomyConfig.Enabled

**Files:**
- Modify: `internal/config/autonomy.go`
- Modify: `internal/config/assistant.go`
- Modify: `config.example.yaml`
- Modify: `internal/doctor/v020.go`
- Test: `internal/config/autonomy_test.go`

**Interfaces:**
- Consumes: 既有 `AutonomyConfig`、`AutonomySlot`
- Produces:
  - `type Tempo string`，常量 `TempoOff`、`TempoLight`、`TempoBalanced`、`TempoAbundant`
  - `AutonomyConfig.Tempo Tempo`（yaml `tempo`，缺省 `off`）
  - `AutonomyConfig.Enabled` 保留为**只读派生**（`tempo != off`），写配置时忽略该字段
  - `func (a AutonomyConfig) TempoAllows(purpose string) bool`
  - `var AutonomyTempoPurposes = map[Tempo][]string`（每档允许的后台用途白名单）

**问题现状:** 计划 2 任务 2 落地的是 `Enabled bool` + 逐槽位 `level`，living-partner §6.1 要四档全局节奏且默认 `off`（0 Token）。

**决策:** `tempo` 是唯一开关，`Enabled` 变成派生值以免破坏既有读取方。旧配置的 `enabled: true` 在加载时映射为 `tempo: balanced`，并打一条 doctor 提示。

- [ ] **Step 1: 写失败测试**

`TestTempoDefaultsOff`：空配置的 `Tempo == TempoOff`，`Enabled == false`。
`TestLegacyEnabledMapsToBalanced`：`enabled: true` 且无 `tempo` 时 `Tempo == TempoBalanced`，doctor 有一条 `doctor.autonomy.legacy_enabled` 提示。
`TestTempoAllowsPurpose`：`off` 下任何 purpose 都返回 false；`light` 只允许 `speculative_prep` 与 `sense_summarize`；`balanced` 再加 `weekly_review`、`research`、`collision`；`abundant` 全部允许。
`TestTempoUnknownRejected`：未知 tempo 值在 `Validate` 时报错。

- [ ] **Step 2: 运行测试确认失败**

Run: `LC_ALL=C LANG=C go test ./internal/config/ -run TestTempo -v`
Expected: FAIL。

- [ ] **Step 3: 实现**

`TempoAllows` 查白名单表。`Validate` 追加 tempo 合法性检查，并保留既有的 purpose / level / bucket / allowed_actions / active_hours 校验。`config.example.yaml` 的 `assistant.autonomy` 段补 `tempo` 注释，说明四档含义与 `off` 的 0 Token 保证。

- [ ] **Step 4: 运行测试确认通过**

Run: `LC_ALL=C LANG=C go test ./internal/config/ ./internal/doctor/ -count=1`
Expected: PASS。

- [ ] **Step 5: 提交**

```bash
git add internal/config/autonomy.go internal/config/autonomy_test.go internal/config/assistant.go internal/doctor/v020.go config.example.yaml
git commit -m "feat(config): replace the autonomy switch with four tempo tiers defaulting to off"
```

---

### R4: 6 语义槽位模型池替代 AutonomyPurposes 闭集

**Files:**
- Modify: `internal/config/autonomy.go`
- Modify: `internal/proactive/modelrouter.go`
- Modify: `config.example.yaml`
- Test: `internal/config/modelpool_test.go`、`internal/proactive/modelrouter_test.go`

**Interfaces:**
- Consumes: R3 的 `Tempo`、既有 `AutonomySlot`、`ModelRouter`
- Produces:
  - `var ModelSlots = []string{"primary", "fast", "background", "consolidator", "embedding", "multimodal"}`
  - `type ModelPool struct { Members []PoolMember; Strategy string; DailyLimitTokens int64 }`
  - `type PoolMember struct { Model string; Weight int }`
  - `AutonomySlot.Pool *ModelPool`（yaml `pool`，与既有 `model` 字段互斥；两者都填时 `Validate` 报错）
  - `func (p ModelPool) Pick(available []string, now func() int64) (string, bool)`
  - `var ErrPoolBudgetExhausted`（`background` 超预算时返回，**不回退贵模型**）
  - `func SlotForPurpose(purpose string) string`（既有 7 个 purpose → 6 槽位的映射）

**问题现状:** 计划 2 任务 2 落地的是 7 个 purpose 闭集（`sense_summarize` 等），每个槽位写死单个 `model`；living-partner §6.2 要 6 个语义槽位 × 模型组 + 路由策略 + 组级预算。

**决策:** purpose 闭集保留（它是「做什么」），槽位是「用哪组模型」（新增维度）。`SlotForPurpose` 是两者之间唯一映射表，`ModelRouter.For(purpose)` 内部先映射到槽位再取池。

| purpose | 槽位 |
|---|---|
| `sense_summarize` | `fast` |
| `speculative_prep` | `fast` |
| `campaign_pave` | `background` |
| `collision` | `background` |
| `research` | `background` |
| `code_fix` | `primary` |
| `weekly_review` | `consolidator` |
| 整合器梦境整合 | `consolidator` |
| 日记初稿 | `background` |
| 嵌入 | `embedding` |
| 识图 / STT / TTS | `multimodal` |

- [ ] **Step 1: 写失败测试**

`TestSlotForPurposeCoversAllPurposes`：`AutonomyPurposes` 的每一项都能映射到一个槽位，映射结果都在 `ModelSlots` 里。
`TestPoolPriorityPicksFirstAvailable`：`strategy: priority`、成员 `["a","b"]`、a 不可用时返回 `b`。
`TestPoolWeightedRespectsWeights`：`strategy: weighted`、成员 a=80 / b=20，1000 次采样里 a 的命中在 700–900 之间（用固定种子）。
`TestPoolBackgroundStopsWithoutFallback`：`background` 池超 `daily_limit_tokens` 时 `For` 的可用性为 false，且**没有**调用 `primary` 池。
`TestPoolPrimaryNeverBudgetCut`：`primary` 池即使 `daily_limit_tokens` 为 0 也返回可用。
`TestSlotModelAndPoolMutuallyExclusive`：同时配 `model` 与 `pool` 时 `Validate` 报错。
`TestSimpleModeFallsBackToSingleModel`：只配一个模型时所有槽位都回落到该模型，且 `tempo` 强制为 `off`。

- [ ] **Step 2: 运行测试确认失败**

Run: `LC_ALL=C LANG=C go test ./internal/config/ ./internal/proactive/ -run 'TestSlotForPurpose|TestPool|TestSimpleMode' -v`
Expected: FAIL。

- [ ] **Step 3: 实现**

`ModelPool.Pick` 按 `strategy` 分派：`priority` 取第一个可用成员；`weighted` 按权重随机（注入 `rand` 以便测试）；`capability_match` 交给调用方传能力标签过滤后按 priority。预算语义按槽位区分：`primary` 永不熔断；`background` 超限返回 `ErrPoolBudgetExhausted` 且不回落；其余槽位组内顺延，组内全不可用时回落 `primary`（`embedding` 回落本地回环端点，再降级 n-gram 哈希）。`ModelRouter.For` 改为先 `SlotForPurpose` 再 `Pick`。极简模式在 `Validate` 阶段识别（`cfg.Models` 只有一条）并把 `tempo` 强制为 `off`。

- [ ] **Step 4: 运行测试确认通过**

Run: `LC_ALL=C LANG=C go test ./internal/config/ ./internal/proactive/ -count=1`
Expected: PASS。

- [ ] **Step 5: 提交**

```bash
git add internal/config/autonomy.go internal/config/modelpool_test.go internal/proactive/modelrouter.go internal/proactive/modelrouter_test.go config.example.yaml
git commit -m "feat(proactive): route slots through model pools with per-pool budgets"
```

---

### R5: tempo = off 的全后台入口门禁

**Files:**
- Modify: `internal/proactive/loop.go`、`schedule.go`、`weekly_review.go`、`sensory_runner.go`、`executor.go`、`planner.go`
- Modify: `internal/innerlife/evolution.go`
- Modify: `cmd/panda/main.go`（注入门禁）
- Test: `internal/proactive/tempo_gate_test.go`

**Interfaces:**
- Consumes: R3 的 `TempoAllows`
- Produces:
  - `type TempoGate struct {…}`、`func NewTempoGate(cfg config.AutonomyConfig)`
  - `func (g *TempoGate) Allow(purpose string) bool`
  - `func (g *TempoGate) Wrap(purpose string, fn func() error) error`（不允许时返回 `ErrTempoOff` 且**不调用** `fn`）
  - `var ErrTempoOff = errors.New("proactive: tempo is off")`

**问题现状:** living-partner §1.3 的第一条反目标是「`tempo = off` 时产生任何后台自主 LLM 调用」。`internal/proactive/` 下有六个独立后台入口（`loop`、`schedule`、`weekly_review`、`sensory_runner`、`executor`、`planner`），计划 2 的落点表只覆盖了其中四个，漏了 `weekly_review.go` 与 `sensory_runner.go`。

**决策:** 门禁做成**统一入口包装**而非逐处 if。`cmd/panda/main.go` 构造 `TempoGate`，所有后台循环在启动与每次唤醒时都过 `Wrap`。测试用计数桩证明 `tempo=off` 时 completer 调用次数为 0。

- [ ] **Step 1: 写失败测试**

`TestTempoOffBlocksAllBackgroundEntries`：`tempo=off` 时分别触发六个入口，completer 桩的调用计数恒为 0，每个入口都返回 `ErrTempoOff`。
`TestTempoLightAllowsOnlyPrep`：`tempo=light` 时 `speculative_prep` 通过，`research` 被拒。
`TestTempoOffBlocksInnerLifeEvolution`：`innerlife` 的演化推演在 `off` 下不调用模型。
`TestGateDoesNotAffectForeground`：前台对话路径（`primary` 槽位）在 `tempo=off` 下不受门禁影响。

- [ ] **Step 2: 运行测试确认失败**

Run: `LC_ALL=C LANG=C go test ./internal/proactive/ ./internal/innerlife/ -run TestTempo -v`
Expected: FAIL。

- [ ] **Step 3: 实现**

在六个入口的启动函数与 tick 函数外层包 `gate.Wrap`。`innerlife/evolution.go` 的推演入口同样包装。门禁判定只看 `TempoAllows(purpose)`，不做额外的时段或预算判断（那些仍在 `ModelRouter` 里）。`cmd/panda/main.go` 把 `TempoGate` 注入各构造函数。

- [ ] **Step 4: 运行测试确认通过**

Run: `LC_ALL=C LANG=C go test ./internal/proactive/ ./internal/innerlife/ ./cmd/panda/ -count=1`
Expected: PASS。

- [ ] **Step 5: 提交**

```bash
git add internal/proactive internal/innerlife/evolution.go internal/proactive/tempo_gate_test.go cmd/panda/main.go
git commit -m "feat(proactive): gate every background entry behind the tempo tier"
```

---

### R6: 日记本机独立存储，不进 Open Vault

**Files:**
- Create: `internal/memory/journal.go`
- Modify: `internal/memory/vault_replication.go`（显式排除 journal 目录，双保险）
- Modify: `cmd/panda/main.go`（注入日记根目录）
- Test: `internal/memory/journal_test.go`

**Interfaces:**
- Consumes: R4 的 `background` 与 `consolidator` 槽位、既有 `Vault`（只读路径风格）
- Produces:
  - `type JournalStore struct {…}`、`func NewJournalStore(root string)`
  - `func (j *JournalStore) WriteDaily(ctx context.Context, day string, body string) (string, error)`（返回落盘路径）
  - `func (j *JournalStore) RollUp(ctx context.Context, period string) (string, error)`（`month` / `year`）
  - `func (j *JournalStore) List(granularity string) ([]JournalEntry, error)`
  - `var JournalRetentionPolicies = []string{"compress", "prune", "keep"}`

**问题现状:** living-partner §7 写的是 `vault/journal/daily/YYYY-MM-DD.md`，但 Vault 参与 P2P 复制（`SetVaultSyncConfig` + `VaultDigest`）。日记进 Vault 等于每台设备的「独立日记」自动互相同步，与 §4.1「每台设备维护独立的记忆、日记、性格与好奇心」直接矛盾。

**决策:** 日记落在 `data/journal/`（本机数据目录，不在 Vault 根下），永不参与 `ScanVaultManifest`。§7 的路径表述按此修订。

- [ ] **Step 1: 写失败测试**

`TestJournalWritesOutsideVault`：写一篇日记，文件落在 `data/journal/daily/`，`ScanVaultManifest` 对 Vault 根与日记根的扫描结果里都没有它。
`TestJournalRollUpMonth`：写 30 篇日记后 `RollUp("month")` 产出 1 篇月记，daily 文件按 `compress` 策略打包。
`TestJournalRollUpYear`：12 篇月记 `RollUp("year")` 产出 1 篇年记。
`TestJournalRetentionPrune`：`prune` 策略下旧 daily 文件被删除，月记保留。
`TestJournalNeverReplicated`：构造一个把日记根误设为 Vault 子目录的配置，`ScanVaultManifest` 仍然排除 `journal/` 前缀。

- [ ] **Step 2: 运行测试确认失败**

Run: `LC_ALL=C LANG=C go test ./internal/memory/ -run TestJournal -v`
Expected: FAIL。

- [ ] **Step 3: 实现**

`JournalStore` 用与 `Vault` 相同的原子写（临时文件 + rename），按 `daily/YYYY-MM-DD.md`、`monthly/YYYY-MM.md`、`yearly/YYYY.md` 三级布局。`RollUp` 走 `consolidator` 槽位生成蒸馏文本（经 R5 的门禁）。`vault_replication.go` 的 `ScanVaultManifest` 显式跳过任何 `journal/` 前缀与 `data/journal` 绝对路径，作为配置写错时的兜底。

- [ ] **Step 4: 运行测试确认通过**

Run: `LC_ALL=C LANG=C go test ./internal/memory/ -count=1`
Expected: PASS。

- [ ] **Step 5: 提交**

```bash
git add internal/memory/journal.go internal/memory/journal_test.go internal/memory/vault_replication.go cmd/panda/main.go
git commit -m "feat(memory): keep the daily journal in a local store outside the replicated vault"
```

---

### R7: PeerNote / SyncPull 与既有 memsync 的职责切分

**Files:**
- Modify: `internal/core/memsync.go`
- Modify: `internal/memory/replication.go`（把既有 pull 路径与社交 pull 路径在类型上分开）
- Test: `internal/core/memsync_boundary_test.go`

**Interfaces:**
- Consumes: 既有 `maybeMemorySyncPull`、`sendMemorySyncPull`、`bus` 的 payload 编解码
- Produces:
  - `const memSyncKindReplication = "replication"`、`const memSyncKindSocial = "social"`
  - `func (c *Core) sendSocialSyncPull(ctx context.Context, peerID string, sinceTS int64, limit int) error`
  - `func (c *Core) handleSocialSyncPull(ctx context.Context, peerID string, req SocialSyncRequest) (SocialSyncResponse, error)`

**问题现状:** 仓库里已有 `maybeMemorySyncPull`（15 秒心跳触发、`memSyncMaxPages = 16`、全量复制 memory_events / facts / episodes 与 Vault 文件）。living-partner §4.1 新增的 `SyncPull` 是「离线超 6 小时后上线拉 10 条高重要度摘要」。两者同名不同义，并存会让「谁在什么时候拉了什么」无法回答。

**决策:** 两条通道在类型与 payload 上彻底分开，**不共享请求结构**：

| 维度 | 既有 replication pull | 新增 social pull |
|---|---|---|
| 触发 | 心跳发现 digest / epoch 差异 | 离线超阈值后上线一次 |
| 频率 | 15 秒节流、最多 16 页 | 每次上线一次，limit=10 |
| 内容 | 事件 / 事实 / 情节 / Vault 文件全量 | 仅高重要度、未过期、`visibility != private` 的用户动态摘要 |
| 落库 | 直接进 `memory_events` 等表 | 进 `peer_notes` 表，不进事件链 |
| 授权 | `trust: mesh` 同 owner | 同上，且受 R1 的 private 硬锁约束 |

- [ ] **Step 1: 写失败测试**

`TestSocialPullDoesNotTouchMemoryTables`：触发一次 social pull，本机 `memory_events` / `memory_facts` / `memory_episodes` 行数不变，`peer_notes` 多出若干行。
`TestReplicationPullDoesNotProducePeerNotes`：触发一次 replication pull，`peer_notes` 行数不变。
`TestSocialPullExcludesPrivate`：对端返回的摘要里含一条 private 的，`handleSocialSyncPull` 丢弃它。
`TestSocialPullRateLimitedByOfflineWindow`：在线节点每 15 秒心跳不会触发 social pull；离线 6 小时后上线触发一次。
`TestSocialPullLimitTen`：对端有 50 条候选时只返回 10 条。

- [ ] **Step 2: 运行测试确认失败**

Run: `LC_ALL=C LANG=C go test ./internal/core/ -run TestSocialPull -v`
Expected: FAIL。

- [ ] **Step 3: 实现**

在 `memsync.go` 里新增独立的 social 请求与响应类型，走 `bus` 的同一套 AEAD 通道但用不同的 `kind`。`handleSocialSyncPull` 只查 `peer_notes` 与高重要度条目摘要，不调用 `Replicator`。`maybeMemorySyncPull` 保持原样不动。

- [ ] **Step 4: 运行测试确认通过**

Run: `LC_ALL=C LANG=C go test ./internal/core/ ./internal/memory/ -count=1`
Expected: PASS。

- [ ] **Step 5: 提交**

```bash
git add internal/core/memsync.go internal/core/memsync_boundary_test.go internal/memory/replication.go
git commit -m "feat(core): separate social sync pull from memory replication pull"
```

---

## R 段自检记录

- living-partner §1.3 反目标第 1 条（tempo=off 零调用）→ R3、R5；第 2 条（private 不外传）→ R1、R2；第 5 条（防重复提醒）→ P14。
- §4.2 的三级可见性 → R1（硬锁）、R2（收敛）；§6.1 的 tempo → R3；§6.2 的模型池 → R4；§7 的日记归档 → R6；§4.1 的 SyncPull → R7。
- R1 的四处过滤点缺一不可：`replication.go` 出站、`vault_replication.go` manifest、社交通道、导出包。测试 `TestPrivateEntryNeverLeavesViaReplication` 与 `TestPrivateVaultFileNeverScanned` 分别盯前两处。
- R4 的映射表是 purpose 与槽位之间唯一的桥，新增 purpose 必须同步这张表，`TestSlotForPurposeCoversAllPurposes` 会在漏配时报错。
- R6 改的是 living-partner §7 的落盘路径（`vault/journal/` → `data/journal/`），这是按「独立个体」标准推导出的必要修订，已在该文档 §7 标注。

---

## P 段 Phase 1：入口重塑 + 成本底座 + 因果簇

### P1: 节点身份名片（名字 + 一句话自我介绍）

**Files:**
- Create: `internal/storage/v020_node_profile_migration.go`（V94 的一部分）
- Create: `internal/core/profile.go`
- Modify: `webui/app/src/views/profile.tsx`（`IdentityCard`）
- Modify: `webui/app/src/app.tsx`（`SidebarNode` 与主对话顶栏）
- Modify: `webui/app/src/i18n/{en,zh-CN,ja,es,de}.ts`
- Test: `internal/core/profile_test.go`

**Interfaces:**
- Consumes: 既有 `SelfInfo`、本机能力探测结果
- Produces:
  - 表 `node_profile`：`node_id TEXT PRIMARY KEY`、`display_name TEXT NOT NULL DEFAULT 'Panda'`、`bio TEXT NOT NULL DEFAULT ''`、`updated_at INTEGER NOT NULL`
  - `type NodeProfile struct { NodeID, DisplayName, Bio string; UpdatedAt time.Time }`
  - `func (c *Core) GetNodeProfile(ctx) (NodeProfile, error)`、`func (c *Core) SetNodeProfile(ctx, p NodeProfile) error`
  - `func (c *Core) GenerateBio(ctx) (string, error)`（首次探测本机能力后生成一句话）

- [ ] **Step 1: 写失败测试**

`TestNodeProfileDefaultsToPanda`：新库的 `display_name` 是 `Panda`，`bio` 为空。
`TestNodeProfileRenamePersists`：改名后 `GetNodeProfile` 返回新名字，重启后仍是新名字。
`TestNodeProfileRenameViaConversation`：通过对话工具改名（“以后叫你阿白吧”）后，profile 的 `display_name` 变成 `阿白`。
`TestBioGeneratedFromCapabilities`：能力卡里有 `code` 与 `claude_code` 适配器时，生成的 bio 含「写代码」与「Claude Code」字样，且长度不超过 60 个字符。

- [ ] **Step 2: 运行测试确认失败**

Run: `LC_ALL=C LANG=C go test ./internal/core/ -run TestNodeProfile -v`
Expected: FAIL。

- [ ] **Step 3: 实现**

V94 建 `node_profile` 表。`GenerateBio` 读本机能力卡（既有 `capabilities.yaml` 抽象）拼一句自然语言，不调用模型（0 Token）。`profile.tsx` 的 `IdentityCard` 增加两个可编辑字段，保存调新增端点。改名同步写本机 `SOUL.md` 的名字行（只改名字，不改人格定义）。

- [ ] **Step 4: 运行测试确认通过**

Run: `LC_ALL=C LANG=C go test ./internal/core/ ./internal/storage/ -count=1`
Expected: PASS。

- [ ] **Step 5: 提交**

```bash
git add internal/storage/v020_node_profile_migration.go internal/core/profile.go internal/core/profile_test.go webui/app/src
git commit -m "feat(core): give each node a named identity card with a one-line bio"
```

---

### P2: 主对话「安静在场感」与上滑显史

**Files:**
- Modify: `webui/app/src/views/sessions.tsx`
- Modify: `webui/app/src/views/sessions/transcript.tsx`
- Modify: `webui/app/src/styles/views/sessions.css`
- Modify: `internal/sessions/sessions.go`（会话 kind 与未读计数）
- Test: `webui/app/src/views/sessions/quiet-presence.test.ts`

**Interfaces:**
- Consumes: 既有 `Session`、`SidebarHistory`
- Produces:
  - `Session.Kind string`（`primary_partner` | `work_thread` | `peer_group`）
  - `Session.InitiatedBy string`（`user` | `panda`）
  - `Session.UnreadCount int`、`Session.LastReadTurnID string`
  - `func (s *Store) MarkRead(ctx, id, turnID string) error`

**落点修正:** living-partner §9.1 写「`sessions` 新增列」，但 `sessions` 是 JSON 文件存储（`internal/sessions/sessions.go`，`s.root/<id>.json`），不是 SQLite 表。字段按 JSON 字段实现，不建迁移。

- [ ] **Step 1: 写失败测试**

`TestQuietPresenceShowsNoHistory`：当前会话 `unread_count == 0` 时渲染结果里不含任何历史 turn 文本，只含 `PandaMark`、状态签与日程束胶囊。
`TestSingleUnreadShowsOnlyThatMessage`：`unread_count == 1` 时视口只有那一条主动消息，没有更早的 turn。
`TestScrollUpRevealsHistory`：模拟上滑超过阻尼阈值后，历史 turn 才进入 DOM。
`TestPrimaryPartnerPinnedToTop`：`kind == primary_partner` 的会话排在历史列表最前。
`TestNewChatKeepsExistingSplash`：点「新建对话」时仍渲染现有 `OpenPanda` 居中 Logo 开屏页。

- [ ] **Step 2: 运行测试确认失败**

Run: `cd webui/app && npm test 2>&1 | tail -5`
Expected: 新增测试失败。

- [ ] **Step 3: 实现**

`transcript.tsx` 按 `unread_count` 分三条渲染路径：0 → 安静在场（`PandaMark` + 状态签 + 日程束胶囊）；1 → 主动抵达（纸面排版 + 来源署名 + 日程束确认条）；≥2 → 正常列表但默认折叠到最新一条，历史上滑展开。上滑用 `IntersectionObserver` 加阻尼（连续两次上滑且位移 > 40px 才触发）。防误触：首屏不渲染任何历史 DOM 节点，而不是 CSS 隐藏。

- [ ] **Step 4: 运行验证**

Run: `cd webui/app && npx tsc --noEmit && npm test 2>&1 | tail -4`
Expected: 类型检查无输出；测试全绿。

- [ ] **Step 5: 提交**

```bash
git add webui/app/src internal/sessions/sessions.go
git commit -m "feat(web): open the partner chat in quiet presence with scroll-up history"
```

---

### P3: ephemeral 时效记忆状态机

**Files:**
- Modify: `internal/memory/entries.go`
- Modify: `internal/memory/tools_entries.go`
- Create: `internal/memory/ephemeral.go`
- Test: `internal/memory/ephemeral_test.go`

**Interfaces:**
- Consumes: R1 的 V93 列（`lifecycle`、`recheck_at`）、R3 的 `TempoAllows`
- Produces:
  - `const LifecycleDurable = "durable"`、`const LifecycleEphemeral = "ephemeral"`
  - `func (s *LongTermStore) SetEphemeral(ctx, entryID string, recheckAt time.Time) error`
  - `func (s *LongTermStore) ListDueRechecks(ctx, now time.Time) ([]Entry, error)`
  - `func (s *LongTermStore) RetireEphemeral(ctx, entryID, disposition string) error`（`delete` | `archive`）

- [ ] **Step 1: 写失败测试**

`TestEphemeralParticipatesInReasoning`：`lifecycle='ephemeral'` 且未到 `recheck_at` 的条目出现在检索结果里。
`TestDueRecheckListed`：到 `recheck_at` 的条目被 `ListDueRechecks` 返回，未到的不返回。
`TestRetireDeleteRemovesRow`：`RetireEphemeral(id, "delete")` 后条目、FTS 行、向量行都消失。
`TestRetireArchiveKeepsQueryable`：`RetireEphemeral(id, "archive")` 后条目 `status='archived_history'`，默认检索不返回，按 ID 仍可查。
`TestEphemeralRecheckRespectsTempo`：`tempo=off` 时到期复查不产生任何模型调用。

- [ ] **Step 2: 运行测试确认失败**

Run: `LC_ALL=C LANG=C go test ./internal/memory/ -run TestEphemeral -v`
Expected: FAIL。

- [ ] **Step 3: 实现**

到期复查由 `proactive` 的 tick 驱动，入口过 R5 的门禁。`RetireEphemeral` 的两种处置按信息属性决定：病史这类「平时不打扰、按需可查」的走 `archive`，其余走 `delete`。

- [ ] **Step 4: 运行测试确认通过**

Run: `LC_ALL=C LANG=C go test ./internal/memory/ -count=1`
Expected: PASS。

- [ ] **Step 5: 提交**

```bash
git add internal/memory/entries.go internal/memory/tools_entries.go internal/memory/ephemeral.go internal/memory/ephemeral_test.go
git commit -m "feat(memory): add the ephemeral lifecycle with recheck and retirement"
```

---

### P4: 日历事件表与日程拆解

**Files:**
- Create: `internal/storage/v020_calendar_migration.go`（V94）
- Create: `internal/proactive/calendar.go`
- Modify: `internal/memory/tools_entries.go`
- Test: `internal/proactive/calendar_test.go`

**Interfaces:**
- Consumes: R1 的 `bundle_id` 列
- Produces:
  - 表 `calendar_events`：`event_id TEXT PRIMARY KEY`、`title`、`start_at`、`end_at`、`kind`（`human_block` | `agent_block`）、`bundle_id`、`node_kind`、`owner_peer_id`、`status`、`prep_state`、`created_at`
  - `type CalendarEvent struct {…}`
  - `func (c *CalendarStore) Upsert(ctx, e CalendarEvent) error`
  - `func (c *CalendarStore) ListRange(ctx, from, to time.Time) ([]CalendarEvent, error)`
  - `func (c *CalendarStore) DetectConflict(ctx, e CalendarEvent) ([]CalendarEvent, error)`
  - `func ParseScheduleText(text string, now time.Time) ([]CalendarEvent, error)`（文字 / 清单）

**排期修正:** living-partner §10 把 `calendar_events` 排在 Phase 2，但 Phase 1 的因果簇（P5）必须有一个可联动的主体。**日历表提前到 Phase 1**，Phase 2 只做拆解入口与提醒束 UI。

- [ ] **Step 1: 写失败测试**

`TestCalendarUpsertAndList`：写入三条事件，`ListRange` 按时间返回。
`TestConflictDetection`：新事件与已有事件时间重叠时 `DetectConflict` 返回冲突项。
`TestHumanAndAgentBlocks`：一条行程拆成 `human_block`（行前准备）与 `agent_block`（到点交稿），两者 `bundle_id` 相同。
`TestParseScheduleText`：一段中文日程文字解析出正确的事件数与时间。
`TestCalendarEventCarriesBundleAndOwner`：事件落库后 `bundle_id` 与 `owner_peer_id` 可读。

- [ ] **Step 2: 运行测试确认失败**

Run: `LC_ALL=C LANG=C go test ./internal/proactive/ -run 'TestCalendar|TestConflict|TestParseSchedule' -v`
Expected: FAIL。

- [ ] **Step 3: 实现**

`ParseScheduleText` 走 `fast` 槽位（经 R5 门禁），解析失败时返回错误而不是猜测。`DetectConflict` 是纯 SQL 时间区间重叠查询，不调模型。截图日程表的识图入口在 Phase 2（P8）接 `multimodal` 槽位。

- [ ] **Step 4: 运行测试确认通过**

Run: `LC_ALL=C LANG=C go test ./internal/proactive/ ./internal/storage/ -count=1`
Expected: PASS。

- [ ] **Step 5: 提交**

```bash
git add internal/storage/v020_calendar_migration.go internal/proactive/calendar.go internal/proactive/calendar_test.go internal/memory/tools_entries.go
git commit -m "feat(proactive): add calendar events with conflict detection and schedule parsing"
```

---

### P5: 因果簇单事务联动与 24 小时软回退

**Files:**
- Create: `internal/storage/v020_bundle_migration.go`（V94）
- Create: `internal/proactive/bundle.go`
- Modify: `internal/proactive/calendar.go`
- Modify: `internal/memory/entries.go`（`bundle_id` 联动）
- Test: `internal/proactive/bundle_test.go`

**Interfaces:**
- Consumes: P4 的 `CalendarEvent`、R1 的 `bundle_id` 列
- Produces:
  - 表 `bundle_undo_log`：`undo_id TEXT PRIMARY KEY`、`bundle_id`、`snapshot_json`、`created_at`、`expires_at`
  - `type BundleAction string`，常量 `BundleReschedule`、`BundleCancel`、`BundleRestore`
  - `func (b *BundleStore) Mutate(ctx, bundleID string, action BundleAction, params map[string]any) (BundleReceipt, error)`
  - `func (b *BundleStore) Undo(ctx, undoID string) (BundleReceipt, error)`
  - `const BundleUndoTTL = 24 * time.Hour`

- [ ] **Step 1: 写失败测试**

`TestBundleRescheduleShiftsRelatives`：改期主事件后，关联的提醒与前置任务按相对偏移同步平移，`bundle_id` 不变。
`TestBundleCancelKeepsArtifacts`：取消行程后 `event` / `reminder` / 未启动 `prep_task` 全部撤回，`knowledge_artifact`（调研文档、草稿）保留。
`TestBundleRescheduleDetectsConflict`：改期后撞上已有事件，`Mutate` 的回执里带冲突项且不落库。
`TestBundleUndoRestoresAll`：取消后 24 小时内 `Undo`，所有实体回到原状。
`TestBundleUndoExpires`：超过 24 小时后 `Undo` 返回错误。
`TestBundleUndoIsTransactional`：`Undo` 中途失败时，全部实体保持取消后的状态（不留半还原）。

**语义修正:** living-partner §8 写「100% 事务回滚」。`memory_events` 是不可变哈希链（删除只能软删 + 清空 payload），物理回滚会破坏链的可验证性。实现为**快照还原**：取消前把受影响实体的完整状态写进 `bundle_undo_log`，`Undo` 时按快照重建，事件层写一条 `bundle.restore` 补偿事件，不删改既有链行。

- [ ] **Step 2: 运行测试确认失败**

Run: `LC_ALL=C LANG=C go test ./internal/proactive/ -run TestBundle -v`
Expected: FAIL。

- [ ] **Step 3: 实现**

`Mutate` 在一个 SQLite 事务里完成全部实体的变更并写 undo 快照。`node_kind` 按 living-partner §8 的四类：`event` / `reminder` / `prep_task` / `ephemeral_watch` / `knowledge_artifact`。取消时 `prep_task` 只撤回未启动的（`prep_state != 'running'`）。`Undo` 读快照重建并写补偿事件。

- [ ] **Step 4: 运行测试确认通过**

Run: `LC_ALL=C LANG=C go test ./internal/proactive/ -count=1`
Expected: PASS。

- [ ] **Step 5: 提交**

```bash
git add internal/storage/v020_bundle_migration.go internal/proactive/bundle.go internal/proactive/bundle_test.go internal/proactive/calendar.go internal/memory/entries.go
git commit -m "feat(proactive): mutate causal bundles in one transaction with 24h undo"
```

---

### P6: 设置弹窗收口（模型池表 + 自主节奏）

**Files:**
- Modify: `webui/app/src/views/settings.tsx`
- Modify: `webui/app/src/views/models.tsx`
- Modify: `webui/app/src/views/autonomy-settings.tsx`
- Modify: `webui/panel/assistant.go`（模型池端点）
- Modify: `webui/app/src/i18n/{en,zh-CN,ja,es,de}.ts`
- Test: `webui/app/src/views/settings/model-pool.test.ts`

**Interfaces:**
- Consumes: R3 的 `Tempo`、R4 的 `ModelPool`
- Produces: `GET` / `PUT /api/assistant/model-pools`；设置弹窗内的四档节奏选择器与模型池编组表

- [ ] **Step 1: 写失败测试**

`TestTempoSelectorDefaultsOff`：设置弹窗打开时节奏选中 `off`，提示「0 Token」。
`TestPoolEditorGroupsMembers`：把两个模型拖进 `background` 组后，保存请求的 body 里 `background.pool.members` 有两项且权重正确。
`TestPoolEditorShowsBudgetCutHint`：`background` 组设了日上限时，界面显示「超预算立即休眠，不回退贵模型」。
`TestAutonomyRouteFoldedIntoSettings`：原 `#/autonomy` 路由不再独立可达，能力出现在 `功能 → 自主`。

- [ ] **Step 2: 运行测试确认失败**

Run: `cd webui/app && npm test 2>&1 | tail -5`
Expected: 新增测试失败。

- [ ] **Step 3: 实现**

严格复用现有 `<dialog class="settings-dialog">` 骨架（左栏 `偏好 / 功能 / 系统` + 底部固定 `撤销 / 保存`），不新建顶层入口。`偏好 → 模型` 下半区放模型池表，`功能 → 自主` 顶部放四档节奏。保存走既有段落更新函数，保留 YAML 注释。

- [ ] **Step 4: 运行验证**

Run: `cd webui/app && npx tsc --noEmit && npm test 2>&1 | tail -4`
Expected: 类型检查无输出；测试全绿。

- [ ] **Step 5: 提交**

```bash
git add webui/panel/assistant.go webui/app/src
git commit -m "feat(web): fold autonomy tempo and model pools into the settings dialog"
```

---

## P 段 Phase 2：日历 + 意识流 + 日记 + 好奇心

### P7: Inner Mind Loop 四维推演与 Initiative Gate

**Files:**
- Modify: `internal/proactive/thought_frame.go`
- Modify: `internal/proactive/loop.go`
- Create: `internal/proactive/initiative.go`
- Test: `internal/proactive/initiative_test.go`

**Interfaces:**
- Consumes: P3 的 `ListDueRechecks`、P4 的 `ListRange`、R5 的 `TempoGate`、既有 `proactive_policy`
- Produces:
  - `type Situation struct { Ephemeral []memory.Entry; Upcoming []CalendarEvent; External []ExternalSignal; Rhythm RhythmState }`
  - `func BuildSituation(ctx, now time.Time) (Situation, error)`
  - `type GateDecision struct { Speak bool; Reason string; DeferUntil time.Time }`
  - `func (g *InitiativeGate) Decide(ctx, s Situation, rel RelationshipStage) GateDecision`
  - `type ExternalSignal struct { Kind, Summary, Source string; ObservedAt time.Time }`

- [ ] **Step 1: 写失败测试**

`TestSituationJoinsFourDimensions`：`BuildSituation` 同时返回活跃 ephemeral 条目、未来 48 小时的日历事件、外部信号与互动节奏。
`TestGateStaysSilentWithoutBudget`：打扰预算用尽时 `Decide.Speak == false`。
`TestGateDefersAfterLateNight`：互动节奏显示昨晚熬夜时 `Speak == false` 且 `DeferUntil` 在次日上午。
`TestGateRespectsRelationshipStage`：`stranger` 阶段只允许极高确定性提醒，好奇心分享被拒。
`TestLoopRunsReadOnlyFirst`：`Speak == true` 时，隔离区预备工作先完成再开口，顺序由时间戳断言。
`TestLoopSilentWhenTempoOff`：`tempo=off` 时整个 Loop 不唤醒。

- [ ] **Step 2: 运行测试确认失败**

Run: `LC_ALL=C LANG=C go test ./internal/proactive/ -run 'TestSituation|TestGate|TestLoop' -v`
Expected: FAIL。

- [ ] **Step 3: 实现**

`thought_frame.go` 升级为四维联合读取（不调模型，纯 SQL + 外部信号缓存）。`InitiativeGate` 的判断是确定性规则，不调模型——「要不要开口」不该花 Token。外部信号先走零配置内置层（免 Key 天气接口、内置检索），可选扩展层（MCP 地图/邮箱/第三方日历）按配置启用。

- [ ] **Step 4: 运行测试确认通过**

Run: `LC_ALL=C LANG=C go test ./internal/proactive/ -count=1`
Expected: PASS。

- [ ] **Step 5: 提交**

```bash
git add internal/proactive/thought_frame.go internal/proactive/loop.go internal/proactive/initiative.go internal/proactive/initiative_test.go
git commit -m "feat(proactive): reason over four situation dimensions behind an initiative gate"
```

---

### P8: 早间日程拆解与提醒束弹窗

**Files:**
- Modify: `internal/proactive/calendar.go`
- Modify: `webui/app/src/components/notifications.tsx`
- Modify: `internal/memory/embedder.go`（截图识图入口）
- Test: `internal/proactive/schedule_parse_test.go`、`webui/app/src/components/notifications.bundle.test.ts`

**Interfaces:**
- Consumes: P4 的 `ParseScheduleText`、P5 的 `bundle_id`、R4 的 `multimodal` 槽位
- Produces:
  - `func ParseScheduleImage(ctx, img []byte, now time.Time) ([]CalendarEvent, error)`
  - 通知弹窗 `提醒` 标签内的可展开 `bundle_id` 因果束

- [ ] **Step 1: 写失败测试**

`TestParseScheduleImage`：一张含三行日程的截图解析出三条事件（用固定 fixture 图）。
`TestReminderBundleExpand`：提醒项展开后按 `提醒 / 准备 / 资料` 三组呈现，且标明主责节点。
`TestReminderBundleShowsUndoHint`：束内显示「24 小时内可随时撤销」。
`TestReminderNoZombieAfterCancel`：取消因果簇后，通知弹窗里不再出现该束的提醒。

- [ ] **Step 2: 运行测试确认失败**

Run: `LC_ALL=C LANG=C go test ./internal/proactive/ -run TestParseScheduleImage -v && cd webui/app && npm test 2>&1 | tail -4`
Expected: FAIL。

- [ ] **Step 3: 实现**

截图识图走 `multimodal` 槽位，解析结果与文字路径落到同一套 `CalendarEvent`。通知弹窗在既有 `notif-dialog` 的 `提醒` 标签内把单条提醒升级为可展开的束，不新建弹窗。

- [ ] **Step 4: 运行验证**

Run: `LC_ALL=C LANG=C go test ./internal/proactive/ -count=1 && cd webui/app && npx tsc --noEmit && npm test 2>&1 | tail -4`
Expected: 全绿。

- [ ] **Step 5: 提交**

```bash
git add internal/proactive/calendar.go internal/memory/embedder.go webui/app/src/components/notifications.tsx
git commit -m "feat(proactive): parse schedule images and show reminder bundles in the inbox"
```

---

### P9: 每日日记生成与梦境审计联动

**Files:**
- Modify: `internal/memory/journal.go`（R6 建）
- Modify: `internal/memory/dream_diary.go`
- Modify: `webui/app/src/views/memory.tsx`（`日记` 标签双栏）
- Test: `internal/memory/journal_dream_test.go`

**Interfaces:**
- Consumes: R6 的 `JournalStore`、R4 的 `background` / `consolidator` 槽位、既有 `dream_scheduler.go`
- Produces:
  - `func (j *JournalStore) ComposeDaily(ctx, day string, events []JournalInput) (string, error)`（第一人称，200–400 字）
  - `func (j *JournalStore) Promote(ctx, entryID string) error`（晋升长期记忆，可撤回）
  - `func (j *JournalStore) RevokePromotion(ctx, entryID string) error`

**路径修正:** living-partner §9.2 写 `internal/memory/dream.go`，实际文件是 `dream_diary.go` 与 `dream_scheduler.go`。

- [ ] **Step 1: 写失败测试**

`TestComposeDailyFirstPerson`：生成的日记以第一人称写，长度在 200–400 字之间。
`TestComposeDailyRecordsInterceptions`：当天有一次安全拦截时，日记里有一条对应记录。
`TestJournalFeedsDreamConsolidation`：日记内容作为梦境整合的输入出现在 prompt 里。
`TestExternalRoamNeverPromotes`：外部漫游所得的条目调用 `Promote` 被拒，理由 `external_origin`。
`TestPromoteAndRevoke`：晋升后条目进入策展层，`RevokePromotion` 后退出。
`TestJournalIsAuditPanel`：日记里每条学习结论都带可删改入口，删改后下次整合不再采用。

- [ ] **Step 2: 运行测试确认失败**

Run: `LC_ALL=C LANG=C go test ./internal/memory/ -run 'TestComposeDaily|TestJournal|TestExternalRoam|TestPromote' -v`
Expected: FAIL。

- [ ] **Step 3: 实现**

`ComposeDaily` 走 `background` 槽位（经 R5 门禁），失败时当天不写日记而不是写空文件。晋升门禁：只有用户确认事实、共同里程碑与已验证工作经验可晋升，来源 `origin_class` 为外部的恒拒。`memory.tsx` 的 `日记` 标签原位升级为双栏（左栏年记/月记/近期日记，右栏第一人称散文），底部加「已晋升长期记忆（可撤回）」与「安全与隔离日志」审计条。

- [ ] **Step 4: 运行验证**

Run: `LC_ALL=C LANG=C go test ./internal/memory/ -count=1 && cd webui/app && npx tsc --noEmit && npm test 2>&1 | tail -4`
Expected: 全绿。

- [ ] **Step 5: 提交**

```bash
git add internal/memory/journal.go internal/memory/dream_diary.go internal/memory/journal_dream_test.go webui/app/src/views/memory.tsx
git commit -m "feat(memory): compose first-person daily journals as a dream input and audit panel"
```

---

### P10: 自主好奇心线程

**Files:**
- Create: `internal/storage/v020_curiosity_migration.go`（V95）
- Create: `internal/proactive/curiosity.go`
- Test: `internal/proactive/curiosity_test.go`

**Interfaces:**
- Consumes: R4 的 `background` 槽位、R5 的 `TempoGate`、既有 `memory/collider.go`
- Produces:
  - 表 `curiosity_threads`：`thread_id TEXT PRIMARY KEY`、`topic`、`notes`、`last_visited_at`、`status`
  - `func (c *CuriosityStore) Seed(ctx, topics []string) error`
  - `func (c *CuriosityStore) Roam(ctx, budget int64) (RoamReport, error)`
  - `func (c *CuriosityStore) ShouldShare(ctx, e memory.Entry) (bool, string)`

- [ ] **Step 1: 写失败测试**

`TestCuriosityKeepsTwoToThreeThreads`：活跃线程数始终在 2–3 之间。
`TestCuriosityNeverEscalatesPermissions`：漫游过程中没有任何工具执行权限提升，`defense` 的授权查询次数为 0。
`TestCuriositySharesOnlyOnCollision`：只有 `collider` 撞出与用户未解问题相关的火花时才 `ShouldShare` 为 true。
`TestCuriosityRespectsBackgroundBudget`：`background` 预算用尽后漫游停止，不回落 `primary`。
`TestCuriositySilentWhenTempoOff`：`tempo=off` 时不漫游。

- [ ] **Step 2: 运行测试确认失败**

Run: `LC_ALL=C LANG=C go test ./internal/proactive/ -run TestCuriosity -v`
Expected: FAIL。

- [ ] **Step 3: 实现**

漫游只用只读浏览能力，线程笔记写进 `curiosity_threads`，不进策展层、不进 `USER.md`、不进执行规则。分享判断由 `collider` 的碰撞结果驱动，不是模型自评。

- [ ] **Step 4: 运行测试确认通过**

Run: `LC_ALL=C LANG=C go test ./internal/proactive/ -count=1`
Expected: PASS。

- [ ] **Step 5: 提交**

```bash
git add internal/storage/v020_curiosity_migration.go internal/proactive/curiosity.go internal/proactive/curiosity_test.go
git commit -m "feat(proactive): add read-only curiosity threads that never escalate permissions"
```

---

### P11: 关系阶段梯度

**Files:**
- Modify: `internal/innerlife/evolution.go`
- Test: `internal/innerlife/evolution_test.go`

**Interfaces:**
- Consumes: 既有关系阶段、R5 的 `TempoGate`
- Produces:
  - `const StageStranger = "stranger"`、`StageWarming = "warming"`、`StageFamiliar = "familiar"`、`StageDeepPartner = "deep_partner"`
  - `func (e *Evolution) Stage() string`
  - `func (e *Evolution) Allows(kind string) bool`（`kind` ∈ `reminder_high_confidence` / `schedule_breakdown` / `curiosity_share` / `gentle_pushback` / `shorthand`）

- [ ] **Step 1: 写失败测试**

`TestStrangerOnlyHighConfidenceReminders`：`stranger` 阶段只允许 `reminder_high_confidence`，其余全拒。
`TestWarmingOpensScheduleBreakdown`：`warming` 允许 `schedule_breakdown` 与行前准备，仍拒 `curiosity_share`。
`TestDeepPartnerOpensEverything`：`deep_partner` 允许全部五类。
`TestStageAdvancesOnInteraction`：互动累积后阶段从 `stranger` 推进到 `warming`。
`TestStageNeverRegressesWithoutUserAction`：长期不互动不导致阶段回退。

- [ ] **Step 2: 运行测试确认失败**

Run: `LC_ALL=C LANG=C go test ./internal/innerlife/ -run 'TestStranger|TestWarming|TestDeepPartner|TestStage' -v`
Expected: FAIL。

- [ ] **Step 3: 实现**

阶段推进只由用户真实互动驱动，不看时长。`Allows` 是纯函数表，供 P7 的 `InitiativeGate` 查询。

- [ ] **Step 4: 运行测试确认通过**

Run: `LC_ALL=C LANG=C go test ./internal/innerlife/ -count=1`
Expected: PASS。

- [ ] **Step 5: 提交**

```bash
git add internal/innerlife/evolution.go internal/innerlife/evolution_test.go
git commit -m "feat(innerlife): gate initiative kinds by relationship stage"
```

---

## P 段 Phase 3：去中心化朋友圈 + 手机端

### P12: PeerNote 主动告知与 SyncPull

**Files:**
- Create: `internal/storage/v020_peer_notes_migration.go`（V95）
- Create: `internal/bus/peernote.go`
- Modify: `internal/core/peer_dispatch.go`
- Modify: `internal/core/memsync.go`（R7 的 social 通道）
- Test: `internal/bus/peernote_test.go`、`internal/core/peernote_test.go`

**Interfaces:**
- Consumes: R1 的可见性硬锁、R7 的 social 通道、`trust` 的 mesh 层
- Produces:
  - 表 `peer_notes`：`note_id TEXT PRIMARY KEY`、`event_hash`、`from_peer_id`、`from_name`、`summary`、`importance`、`hops`、`ttl`、`received_at`
  - `type PeerNote struct { EventHash, FromPeerID, FromName, Summary string; Importance int; Hops int; TTL int64 }`
  - `func (c *Core) SendPeerNote(ctx, note PeerNote, peers []string) error`
  - `func (c *Core) HandlePeerNote(ctx, note PeerNote) error`
  - `const PeerNoteMaxHops = 1`

- [ ] **Step 1: 写失败测试**

`TestPeerNoteMaxHopsOne`：收到的 `PeerNote`（`hops == 1`）不会被二次广播。
`TestPeerNoteIdempotent`：同一 `event_hash` 收到两次，`peer_notes` 只有一行。
`TestPeerNoteExpiredDropped`：超过 `ttl` 的 note 被丢弃。
`TestPeerNoteCarriesFromName`：note 的 `from_name` 可读，用于「听阿白说你周六有比赛」的表述。
`TestPeerNoteExcludesPrivate`：标 `private` 的事实不会被构造成 note。
`TestPeerNoteOnlyToMeshTrust`：非 `trust: mesh` 的节点收不到 note。
`TestPeerNoteSendRequiresAuthorization`：发送 note 走 `eval` 授权内核，被拒时不发送。

- [ ] **Step 2: 运行测试确认失败**

Run: `LC_ALL=C LANG=C go test ./internal/bus/ ./internal/core/ -run TestPeerNote -v`
Expected: FAIL。

- [ ] **Step 3: 实现**

`event_hash` 取事实内容的规范化哈希，用于幂等去重。`hops` 在接收时置 1，发送时检查 `hops >= PeerNoteMaxHops` 即拒绝转发。发送前过 R1 的 `assertNoPrivate` 与既有 `eval` 授权。`SyncPull` 的响应构造复用 R7 的 social 通道，只返回高重要度、未过期、非 private 的摘要。

- [ ] **Step 4: 运行测试确认通过**

Run: `LC_ALL=C LANG=C go test ./internal/bus/ ./internal/core/ ./internal/storage/ -count=1`
Expected: PASS。

- [ ] **Step 5: 提交**

```bash
git add internal/storage/v020_peer_notes_migration.go internal/bus/peernote.go internal/bus/peernote_test.go internal/core/peer_dispatch.go internal/core/memsync.go internal/core/peernote_test.go
git commit -m "feat(bus): add single-hop peer notes with idempotent delivery and private filtering"
```

---

### P13: 主动劝说流与脱敏副本

**Files:**
- Create: `internal/proactive/persuade.go`
- Modify: `internal/memory/tools_entries.go`
- Test: `internal/proactive/persuade_test.go`

**Interfaces:**
- Consumes: R1 的可见性、P12 的 `SendPeerNote`
- Produces:
  - `type Persuasion struct { EntryID, PeerID, Reason, ProposedSummary string; Redacted bool }`
  - `func (p *Persuader) Propose(ctx, entryID, peerID string) (Persuasion, error)`
  - `func (p *Persuader) Confirm(ctx, persuasionID string) error`（用户显式同意后才发送）

- [ ] **Step 1: 写失败测试**

`TestPersuasionNeverSendsWithoutConsent`：`Propose` 只产出建议，不发任何 note；`peer_notes` 行数不变。
`TestPersuasionSendsRedactedCopyAfterConsent`：`Confirm` 后才发出 note，且 note 内容是脱敏副本，不含 private 原文。
`TestPersuasionExplainsBenefit`：建议文本里说明了「拉上某位伙伴一起查会更快」的理由。
`TestPersuasionRejectedLeavesNoTrace`：用户拒绝后，本机不留下任何已发送记录。
`TestPersuasionDoesNotApplyToShared`：已标 `shared` 的条目不触发劝说流。

- [ ] **Step 2: 运行测试确认失败**

Run: `LC_ALL=C LANG=C go test ./internal/proactive/ -run TestPersuasion -v`
Expected: FAIL。

- [ ] **Step 3: 实现**

脱敏由确定性规则完成（去掉人名、具体地址、账号、金额等模式），不走模型，避免脱敏本身成为泄漏面。`Confirm` 是唯一发送入口，且发送前再过一次 `assertNoPrivate`。

- [ ] **Step 4: 运行测试确认通过**

Run: `LC_ALL=C LANG=C go test ./internal/proactive/ -count=1`
Expected: PASS。

- [ ] **Step 5: 提交**

```bash
git add internal/proactive/persuade.go internal/proactive/persuade_test.go internal/memory/tools_entries.go
git commit -m "feat(proactive): ask the user before sharing anything about a private matter"
```

---

### P14: 防重复提醒仲裁与手机端

**Files:**
- Create: `internal/core/presence.go`
- Create: `internal/storage/v020_delivery_ledger_migration.go`（V95）
- Create: `webui/app/src/views/mobile/peer-circle.tsx`
- Modify: `webui/app/src/app.tsx`（移动端路由）
- Test: `internal/core/presence_test.go`、`webui/app/src/views/mobile/peer-circle.test.ts`

**Interfaces:**
- Consumes: P4 的 `owner_peer_id`、P5 的 `bundle_id`、既有 `bus` 心跳
- Produces:
  - 表 `delivery_ledger`：`bundle_id TEXT PRIMARY KEY`、`owner_peer_id`、`delivered_at`、`delivered_by`、`receipt_at`
  - `type PresenceRouter struct {…}`
  - `func (r *PresenceRouter) Claim(ctx, bundleID string) (bool, string, error)`（原子抢占，返回是否本机负责）
  - `func (r *PresenceRouter) Ack(ctx, bundleID string) error`（手机回复后消掉全网未读）
  - `const OwnerFailoverAfter = 5 * time.Minute`

- [ ] **Step 1: 写失败测试**

`TestOnlyOwnerPushes`：两台节点都知晓同一事件，只有 `owner_peer_id` 那台 `Claim` 返回 true。
`TestClaimIsAtomic`：两台节点同时 `Claim` 同一 `bundle_id`，只有一台成功（用并发测试）。
`TestFailoverAfterOwnerOffline`：主责离线超 5 分钟后，顺位最高的在线节点 `Claim` 成功。
`TestNoDoublePushOnOwnerReturn`：主责恢复在线后不重复推送，`delivery_ledger` 只有一行。
`TestAckClearsUnreadEverywhere`：手机回复后，两台节点的未读都清零。
`TestMobilePeerCircleListsCards`：手机端伙伴页按「名字 + 一句话介绍 + 当前动态」呈现名片。
`TestMobileGroupChat`：多 Panda 群聊里成员卡片显示各自名字与 bio。

- [ ] **Step 2: 运行测试确认失败**

Run: `LC_ALL=C LANG=C go test ./internal/core/ -run 'TestOnlyOwner|TestClaim|TestFailover|TestNoDoublePush|TestAck' -v`
Expected: FAIL。

- [ ] **Step 3: 实现**

`Claim` 用 `INSERT ... ON CONFLICT DO NOTHING` 加 `delivered_at` 唯一约束实现原子抢占，**不靠时间戳比较**（时钟不可信）。顺位规则按 `node_id` 字典序确定，不引入新的选举协议。`delivery_ledger` 是幂等键的持久化载体，进程重启后仍有效。手机端是移动优先的 PWA 视图，顶部单手可滑的伙伴与群聊头像切换条，主体直出白屏起步/高优提醒或群聊，支持行内一键审批与底部语音优先输入。

- [ ] **Step 4: 运行验证**

Run: `LC_ALL=C LANG=C go test ./internal/core/ ./internal/storage/ -count=1 && cd webui/app && npx tsc --noEmit && npm test 2>&1 | tail -4`
Expected: 全绿。

- [ ] **Step 5: 提交**

```bash
git add internal/core/presence.go internal/core/presence_test.go internal/storage/v020_delivery_ledger_migration.go webui/app/src
git commit -m "feat(core): arbitrate reminder delivery by owner peer with an atomic ledger"
```

---

### P14 实施扩展：真实跨节点群聊

**Files:**
- Create: `internal/bus/peergroup.go`、`internal/core/peergroup.go`、`internal/storage/v020_peer_group_migration.go`（V98）
- Modify: `internal/core/peer_dispatch.go`、`internal/core/memsync.go`、`internal/askengine/living_partner_tools.go`、`webui/panel/living_partner.go`、`webui/panel/panel.go`、`cmd/panda/web.go`
- Modify: `webui/app/src/views/mobile/peer-circle.tsx`、`webui/app/src/api/client.ts`
- Test: `internal/bus/peergroup_test.go`、`internal/core/peergroup_test.go`、`webui/panel/living_partner_test.go`

**语义:**
- 群组创建与消息是直接、单跳的 `bus.PeerGroupEvent`，只发给事件成员表中有效的 `trust: mesh` 节点，接收端不再转发。
- 每个事件携带完整成员表、作者、消息 id 与幂等哈希。节点不在成员表中时拒绝，消息 id 不同的相同文本仍是两条消息。
- 群聊历史只进 `peer_group_events`，不进入记忆、Vault、FTS、向量或记忆复制包。
- 离线补拉复用既有 social pull，只由事件作者提供，并只返回请求节点所属群组的事件。
- 面板使用核心的有效信任解析，而不是直接读取目录行的原始 `trust`。
- 手机端在同一页面提供伙伴与群聊切换、成员名片、消息流、提醒操作、审批和语音输入。

**验证:**
- 核心测试覆盖直接成员投递、trust、授权、幂等、成员外拒绝与离线补拉。
- 面板测试覆盖群组创建、消息落库、成员投递与配置信任提示。
- 两个独立临时节点完成群组创建和 A→B、B→A 双向消息实测。

## 全量验收

**Files:** 无代码改动；产出验收记录

- [ ] **Step 1: 跑完整门禁**

Run: `make gate-all`
Expected: 全部通过。

- [ ] **Step 2: 验收红线 1（隐私与展示）**

Run: `LC_ALL=C LANG=C go test ./internal/memory/ ./internal/core/ -run 'TestPrivate' -v && cd webui/app && node --test --test-name-pattern='TestQuietPresence|TestSingleUnread' "src/**/*.test.ts"`
Expected: private 记忆在注入测试集下跨节点外传数为 0；主对话无新消息或仅 1 条未读时视口零历史泄露。

- [ ] **Step 3: 验收红线 2（账单与容灾）**

Run: `LC_ALL=C LANG=C go test ./internal/proactive/ ./internal/config/ -run 'TestTempo|TestPool' -v`
Expected: `tempo=off` 后台消耗恒为 0；模型池主成员熔断 100% 顺延，超日预算立即休眠且不回退贵模型。

- [ ] **Step 4: 验收红线 3（零僵尸提醒）**

Run: `LC_ALL=C LANG=C go test ./internal/proactive/ -run 'TestBundle|TestReminderNoZombie' -v`
Expected: 任意因果簇取消/改期后关联日程、提醒与未启动预排任务 100% 同步变更，24 小时内可一句话无损还原。

- [ ] **Step 5: 验收红线 4（防膨胀与去重）**

Run: `LC_ALL=C LANG=C go test ./internal/memory/ ./internal/core/ -run 'TestJournal|TestExternalRoam|TestOnlyOwner|TestNoDoublePush' -v`
Expected: 日记按月/年滚动归档，外部漫游进入策展层恒为 0；多设备已知晓同一事件时手机端仅收到 1 条触达。

- [ ] **Step 6: 手工验收三项**

在两台节点上：配完 Key 后自动进入破冰主对话且默认视口无历史；取消一个行程后次日不再收到该提醒，且调研草稿仍在；给一条记忆标 `private` 后，另一台节点在任何同步路径下都拿不到它。

---

## P 段自检记录

- living-partner §3.1（名字 + Bio）→ P1；§3.2①（安静在场）→ P2；§3.2⑥（设置收口）→ P6；§3.2⑧（手机端）→ P14。
- §5.1（Inner Mind Loop + 关系梯度）→ P7、P11；§5.2（ephemeral）→ P3；§5.3（日历拆解）→ P4、P8；§5.4（好奇心）→ P10。
- §7（日记归档）→ R6（落盘）+ P9（生成与审计）；§8（因果簇）→ P5。
- §4.1（PeerNote / SyncPull）→ R7（边界）+ P12（实现）；§4.2（主动劝说）→ P13；§4.3（防重复仲裁）→ P14。
- §10 的排期有两处按可行性调整：`calendar_events` 从 Phase 2 提前到 Phase 1（因果簇需要联动主体），`private` 硬锁从 Phase 3 提前到 R 段（它是安全前提，不是功能）。
- 落点修正三处：`sessions` 是 JSON 文件不是 SQLite 表（P2）；`dream.go` 实际是 `dream_diary.go` / `dream_scheduler.go`（P9）；日记从 `vault/journal/` 改为 `data/journal/`（R6）。
- §8 的「100% 事务回滚」实现为快照还原加补偿事件，不物理删改不可变事件链（P5 的语义修正）。
