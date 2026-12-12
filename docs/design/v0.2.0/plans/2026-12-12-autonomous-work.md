# 自主工作与模型调度 Implementation Plan（计划 2 / 4）

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** 让主动能力从「定时器写文档」变成「记忆驱动的规划 + 分级授权执行」，并提供一张可配置的模型调度表。

**Architecture:** 规划前从记忆索引组装工作简报；规划器产出 `WorkProposal`；执行器按调度表的级别（`draft` / `enqueue` / `execute`）决定是写草稿、入队还是隔离执行。授权与污点判断全部走现有内核（`eval.Evaluate`），不另开通道。

**Tech Stack:** Go 1.26 零 CGO、既有 `internal/proactive`、`internal/eval`、`internal/defense`、`internal/core` 调度与 commander、Preact 前端。

**Spec:** [`docs/design/v0.2.0/memory-and-autonomy-redesign.md`](../memory-and-autonomy-redesign.md) §9

## Global Constraints

见 [`2026-12-12-README.md`](2026-12-12-README.md)。本计划额外固定：

- 依赖计划 1 的任务 5（`memory.Entry` 与 `ListEntries`）、任务 10（`Search`）、任务 13（`MatchOpportunityHybrid`）。
- 自主工作不新建授权体系：`Grant`、`ActionClass`、预算桶、污点判断全部复用既有内核。
- 污点来源的自主工作上限是「隔离执行」：可在隔离 worktree 或 `TaskSpace` 内读写、跑测试、产出文件，禁止任何对外动作。
- 新增用户可见文本五语同步；新增面板路由登记进 `webui/panel/panel.go` 的 `mux.HandleFunc` 列表。

---

### Task 1: 动作类注册与污点上限

**Files:**
- Modify: `internal/defense/action_class.go:26-35`
- Modify: `internal/eval/guard.go`
- Test: `internal/eval/autonomy_guard_test.go`、`internal/defense/action_class_test.go`

**Interfaces:**
- Consumes: `eval.SessionContext`、`eval.ProposedOperation`、`eval.Evaluate`
- Produces:
  - `defense.BuiltinActionClasses` 新增 `browser.read`（只读）、`fs.write.worktree`（隔离写）、`test.run`（隔离执行）
  - `eval.SessionContext.Autonomous bool`
  - `eval.ProposedOperation.Sandboxed bool`
  - `func EvaluateAutonomous(sess SessionContext, op ProposedOperation) Decision`
  - `func IsExternalAction(action string) bool`（`ExternalCommitment` 或 `MovesMoney` 或 `IdentityBound` 的类，加上 `desktop.control`）

- [ ] **Step 1: 写失败测试**

`TestBuiltinActionClassesIncludeSandboxedClasses`：三个新类存在，`browser.read` 的 `DefaultMode == "auto"`，`fs.write.worktree` 与 `test.run` 的 `DefaultMode == "ask"`。
`TestEvaluateTaintedAutonomousSandboxedAllowed`：`Tainted=true, Autonomous=true`，`op{ActionClass:"test.run", Sandboxed:true}` → `Allowed=true`，理由 `tainted_autonomous_sandboxed`。
`TestEvaluateTaintedAutonomousExternalDenied`：同会话，`op{ActionClass:"mail.send"}` → 拒绝，理由 `tainted_session_blocks_side_effect`。
`TestEvaluateTaintedAutonomousProtectedStoreDenied`：`op{ActionClass:"memory.write_event", WritesProtectedStore:true}` → 拒绝。
`TestEvaluateTaintedAutonomousSelfQueueDenied`：`TouchesSelfQueue=true` → 拒绝。
`TestEvaluateCleanAutonomousRequiresGrant`：`Tainted=false`，`Grants` 为空，`op{ActionClass:"fs.write.worktree"}` → 拒绝，理由 `missing_explicit_grant`；有 Grant 时允许。
`TestBrowserReadIsReadOnly`：`op{ActionClass:"browser.read"}` 在污染会话下允许。

- [ ] **Step 2: 运行测试确认失败**

Run: `LC_ALL=C LANG=C go test ./internal/eval/ ./internal/defense/ -run 'TestEvaluate|TestBuiltinActionClasses|TestBrowserRead' -v`
Expected: FAIL。

- [ ] **Step 3: 实现**

`guard.go` 规则 3 在「只读放行」之后、「拒绝副作用」之前插入一条：`sess.Autonomous && op.Sandboxed && !IsExternalAction(action) && !op.WritesProtectedStore` 时放行，理由 `tainted_autonomous_sandboxed`。`IsExternalAction` 查 `defense.BuiltinActionClasses`（需要 `eval` 引用 `defense`；若会造成循环依赖，则在 `eval` 内复制一张类名表并在测试里断言与 `defense` 一致）。`isReadOnlyAction` 加 `browser.read`。`EvaluateAutonomous` 只是把 `sess.Autonomous` 置 true 后调 `Evaluate`。

- [ ] **Step 4: 运行测试确认通过**

Run: `LC_ALL=C LANG=C go test ./internal/eval/ ./internal/defense/ -count=1`
Expected: PASS。

- [ ] **Step 5: 提交**

```bash
git add internal/defense/action_class.go internal/defense/action_class_test.go internal/eval/guard.go internal/eval/autonomy_guard_test.go
git commit -m "feat(eval): cap tainted autonomous work at sandboxed execution"
```

---

### Task 2: 自主配置与校验

**Files:**
- Modify: `internal/config/assistant.go`
- Create: `internal/config/autonomy.go`
- Modify: `config.example.yaml`（新增 `assistant.autonomy` 注释段）
- Modify: `internal/doctor/v020.go`（新增诊断项）
- Test: `internal/config/autonomy_test.go`

**Interfaces:**
- Consumes: `defense.BuiltinActionClasses`
- Produces:
  - `type AutonomyConfig struct { Enabled bool `yaml:"enabled"`; Slots []AutonomySlot `yaml:"slots,omitempty"` }`
  - `type AutonomySlot struct { Purpose, Model, Level, Bucket, ActiveHours string; AllowedActions []string; DailyLimitTokens int64 }`（yaml 键 `purpose` / `model` / `level` / `allowed_actions` / `bucket` / `daily_limit_tokens` / `active_hours`）
  - `func (a AutonomyConfig) Validate() error`
  - `func (a AutonomyConfig) Slot(purpose string) (AutonomySlot, bool)`
  - `func (s AutonomySlot) EffectiveLevel(hasGrant bool, tainted bool) string`
  - `AutonomyPurposes`：`sense_summarize`、`speculative_prep`、`campaign_pave`、`collision`、`code_fix`、`research`、`weekly_review`
  - doctor 键：`doctor.autonomy.disabled`、`doctor.autonomy.missing_grant`、`doctor.autonomy.unknown_model`

- [ ] **Step 1: 写失败测试**

`TestAutonomyConfigValidate`：未知 purpose、未知 level、未知 bucket、未注册的 `allowed_actions`、无法解析的 `active_hours`（要求 `HH:MM-HH:MM`）都返回错误；合法配置通过。
`TestAutonomyEffectiveLevel`：`level=execute` 且有 Grant 且未污染 → `execute`；缺 Grant → `draft`；污染 → `sandbox`；`level=draft` 恒为 `draft`。
`TestAutonomySlotLookup`：按 purpose 取槽位，未配置返回 false。

- [ ] **Step 2: 运行测试确认失败**

Run: `LC_ALL=C LANG=C go test ./internal/config/ -run TestAutonomy -v`
Expected: FAIL。

- [ ] **Step 3: 实现**

按设计 §9.3 的 YAML 形状实现。`Validate` 对每个槽位检查 purpose、level（只能是 `draft` / `enqueue` / `execute`；`sandbox` 是运行时派生值，不可配置）、bucket、`allowed_actions`（逐个查 `defense.BuiltinActionClasses`）、`active_hours`。`doctor` 新增三条诊断：未启用、某 `execute` 槽位缺 Grant、某槽位的 `model` 不在 `cfg.Models` 里。

- [ ] **Step 4: 运行测试确认通过**

Run: `LC_ALL=C LANG=C go test ./internal/config/ ./internal/doctor/ -count=1`
Expected: PASS。

- [ ] **Step 5: 提交**

```bash
git add internal/config/autonomy.go internal/config/autonomy_test.go internal/config/assistant.go internal/doctor/v020.go config.example.yaml
git commit -m "feat(config): add assistant autonomy slots with validation and doctor checks"
```

---

### Task 3: 模型路由器

**Files:**
- Create: `internal/proactive/modelrouter.go`
- Modify: `cmd/panda/main.go`（构造并注入）
- Test: `internal/proactive/modelrouter_test.go`

**Interfaces:**
- Consumes: `config.AutonomyConfig`（任务 2）、`memory.PromptCompleter`、`BudgetManager`、`security.EgressLedger`
- Produces:
  - `type ModelRouter struct {…}`、`func NewModelRouter(db *sql.DB, cfg config.AutonomyConfig, models map[string]func() memory.PromptCompleter, fallback func() memory.PromptCompleter, now func() time.Time) *ModelRouter`
  - `func (r *ModelRouter) For(purpose string) (memory.PromptCompleter, config.AutonomySlot, bool)`（第三返回值表示该槽位当前是否可用：预算、时段、暂停都满足）
  - `func (r *ModelRouter) Complete(ctx context.Context, purpose string, sys, user string) (string, config.AutonomySlot, error)`（内部扣预算桶并写出域账本）

- [ ] **Step 1: 写失败测试**

`TestModelRouterUsesSlotModel`：槽位 `model=light` 时返回 `models["light"]` 的 completer；槽位未配 `model` 时返回 fallback。
`TestModelRouterUnknownModelFallsBackAndReports`：槽位 `model=ghost` 不在 `models` 里，返回 fallback 且 `For` 的第三返回值为 false。
`TestModelRouterRespectsActiveHours`：`active_hours=09:00-23:00`，`now` 为 03:00 时 `For` 的可用性为 false。
`TestModelRouterStopsWhenBucketExhausted`：预算桶用尽时 `Complete` 返回错误且不调用 completer。
`TestModelRouterDebitsBucket`：`Complete` 成功后预算桶的 `used_today_tokens` 增加。

- [ ] **Step 2: 运行测试确认失败**

Run: `LC_ALL=C LANG=C go test ./internal/proactive/ -run TestModelRouter -v`
Expected: FAIL。

- [ ] **Step 3: 实现**

`For` 依次检查：全局暂停（`LoopStore.IsGlobalPaused`）、时段、预算桶 `CanSpend`；都通过才返回可用。`Complete` 在调用前后分别 `CanSpend` 与 `Consume`，并通过 `entry.EgressHooks` 的同一套接口写出域账本（`ModelSlot` 用槽位名）。`cmd/panda/main.go` 按 `cfg.Models` 逐条构造 completer 工厂（与构造 `BusinessModel` 同一入口），把 map 与 fallback 传进去。

- [ ] **Step 4: 运行测试确认通过**

Run: `LC_ALL=C LANG=C go test ./internal/proactive/ ./cmd/panda/ -count=1`
Expected: PASS。

- [ ] **Step 5: 提交**

```bash
git add internal/proactive/modelrouter.go internal/proactive/modelrouter_test.go cmd/panda/main.go
git commit -m "feat(proactive): route autonomous model calls by purpose with budget and egress accounting"
```

---

### Task 4: 工作简报

**Files:**
- Create: `internal/proactive/brief.go`
- Test: `internal/proactive/brief_test.go`

**Interfaces:**
- Consumes: `memory.ListEntries`（计划 1 任务 5）、`memory.Search`（计划 1 任务 10）、`intent.Store`、`defense.CommitmentLedger.ListOpen`、`memory.UnresolvedStore.ListActive`
- Produces:
  - `type BriefSection struct { Name string; Lines []string }`
  - `type WorkBrief struct { Sections []BriefSection; TokenEstimate int }`
  - `func BuildWorkBrief(ctx context.Context, db *sql.DB, lt *memory.LongTermStore, unresolved *memory.UnresolvedStore, goal, projectKey string, now time.Time) (WorkBrief, error)`
  - `func (b WorkBrief) Render() string`（带 `<memory_data>` 围栏）
  - 预算：`briefSelfBytes = 1200`、`briefUserBytes = 1200`、`briefProjectBytes = 1200`、`briefCommitments = 8`、`briefUnresolved = 6`、`briefIntents = 6`

- [ ] **Step 1: 写失败测试**

`TestWorkBriefCarriesSelfWorkLessons`：库里有一条 `subject=self`、`category=work`、内容与 goal 相关的条目，简报的 `self_work` 段包含它。
`TestWorkBriefCarriesAllUserDirectives`：三条 `subject=user` 的 active 条目全部出现在 `user_directives` 段。
`TestWorkBriefProjectIsolation`：`project:other` 的条目在 `projectKey=demo` 时不出现。
`TestWorkBriefIncludesCommitmentsAndUnresolved`：未兑现承诺与未解决问题各出现，且条数不超过上限。
`TestWorkBriefIsFencedAndBounded`：`Render()` 以 `<memory_data>` 开头并以 `</memory_data>` 结尾，总字节不超过各段预算之和。

- [ ] **Step 2: 运行测试确认失败**

Run: `LC_ALL=C LANG=C go test ./internal/proactive/ -run TestWorkBrief -v`
Expected: FAIL。

- [ ] **Step 3: 实现**

`self_work` 段用 `lt.Search`（`Subjects=["self"]`、`Kinds=["entry"]`、TopK 6）按 goal 检索；`user_directives` 取全部 active 的 `user` 条目；`project_facts` 取 `project:<projectKey>` 的条目；承诺、未解决问题、活跃意图各按上限取。`Render` 按段名固定顺序输出并加围栏。

- [ ] **Step 4: 运行测试确认通过**

Run: `LC_ALL=C LANG=C go test ./internal/proactive/ -count=1`
Expected: PASS。

- [ ] **Step 5: 提交**

```bash
git add internal/proactive/brief.go internal/proactive/brief_test.go
git commit -m "feat(proactive): assemble a bounded work brief from memory before planning"
```

---

### Task 5: 规划器

**Files:**
- Create: `internal/proactive/planner.go`
- Test: `internal/proactive/planner_test.go`

**Interfaces:**
- Consumes: `ModelRouter`（任务 3）、`BuildWorkBrief`（任务 4）、`intent.MatchOpportunityHybrid`（计划 1 任务 13）、`defense.GrantStore`
- Produces:
  - `type TriggerKind string`，常量 `TriggerSignal`、`TriggerCollision`、`TriggerStagnantCampaign`、`TriggerCommitmentDue`、`TriggerRecurringFailure`、`TriggerUserWish`
  - `type Trigger struct { Kind TriggerKind; Text string; IntentID string; Tainted bool; ProjectKey string; Evidence []string }`
  - `type WorkProposal struct { ProposalID, Purpose, Level, Goal, Rationale string; Evidence, Steps, RequiredActions, Risks, NeedsUserDecision []string; EstimatedTokens int64; IntentID, SourceCardID string; Tainted bool }`
  - `type Planner struct {…}`、`func NewPlanner(db *sql.DB, lt *memory.LongTermStore, unresolved *memory.UnresolvedStore, router *ModelRouter, now func() time.Time) *Planner`
  - `func (p *Planner) Propose(ctx context.Context, t Trigger) (WorkProposal, bool, error)`（第二返回值表示是否产出提案；预算或时段不满足时为 false）

- [ ] **Step 1: 写失败测试**

`TestPlannerProducesProposalWithRequiredFields`：桩 completer 返回合法 JSON，提案的 `Goal`、`Rationale`、`Steps`、`RequiredActions`、`EstimatedTokens` 都非空。
`TestPlannerTaintedTriggerNeverRequestsExternalActions`：污染触发源产出的提案，`RequiredActions` 不含任何 `IsExternalAction` 为真的类，`Tainted == true`。
`TestPlannerDowngradesWithoutGrant`：提案需要 `fs.write.worktree` 但没有 Grant，`Level` 降为 `draft`。
`TestPlannerRespectsRouterAvailability`：路由器返回不可用（预算用尽）时，`Propose` 的第二返回值为 false 且不调用 completer。
`TestPlannerAttachesEvidence`：`Evidence` 至少包含触发文本与简报里命中的 `self` 条目 ID。

- [ ] **Step 2: 运行测试确认失败**

Run: `LC_ALL=C LANG=C go test ./internal/proactive/ -run TestPlanner -v`
Expected: FAIL。

- [ ] **Step 3: 实现**

`Propose` 的流程：按 `Trigger.Kind` 映射 purpose（`signal`→`sense_summarize`，`collision`→`collision`，`stagnant`→`campaign_pave`，`commitment`→`research`，`recurring_failure`→`code_fix`，`user_wish`→`research`）；`router.For(purpose)` 不可用直接返回；`BuildWorkBrief`；把触发文本、简报、可用动作类清单（已过滤外部动作）交给 completer，要求严格 JSON；解析失败返回错误；用 `GrantStore.HasActiveGrant` 逐项核对 `RequiredActions`，缺 Grant 即降级；污染时把 `Level` 封顶为 `sandbox`。

- [ ] **Step 4: 运行测试确认通过**

Run: `LC_ALL=C LANG=C go test ./internal/proactive/ -count=1`
Expected: PASS。

- [ ] **Step 5: 提交**

```bash
git add internal/proactive/planner.go internal/proactive/planner_test.go
git commit -m "feat(proactive): plan autonomous work from triggers, memory brief and grants"
```

---

### Task 6: 分级执行

**Files:**
- Create: `internal/proactive/executor.go`
- Modify: `cmd/panda/main.go`（注入 `TaskSubmitter` 适配器）
- Test: `internal/proactive/executor_test.go`

**Interfaces:**
- Consumes: `WorkProposal`（任务 5）、`eval.EvaluateAutonomous`（任务 1）、`LoopStore.CreateCard`、`TaskSubmitter`
- Produces:
  - `type TaskSpec struct { Title, Prompt, Project string; Isolated bool; AllowedActions []string; BudgetTokens int64; ProposalID string; Tainted bool }`
  - `type TaskSubmitter interface { SubmitAutonomous(ctx context.Context, spec TaskSpec) (taskID string, err error) }`
  - `type Executor struct {…}`、`func NewExecutor(db *sql.DB, loop *LoopStore, submitter TaskSubmitter, now func() time.Time) *Executor`
  - `func (x *Executor) Run(ctx context.Context, prop WorkProposal) (ProactiveCard, error)`（`draft` 与 `sandbox` 写隔离区草稿并建卡；`enqueue` 与 `execute` 调 `TaskSubmitter` 并建卡）

- [ ] **Step 1: 写失败测试**

`TestExecutorDraftWritesFilesAndCard`：`Level=draft` 时不调用 submitter，`speculative/<proposalID>/` 下有草稿文件，卡片 `Kind == "speculative_draft"`。
`TestExecutorEnqueueSubmitsTask`：`Level=enqueue` 时 submitter 收到 `Isolated=true` 的 `TaskSpec`，卡片 `Kind == "autonomous_task"`。
`TestExecutorExecuteRequiresGrant`：提案 `Level=execute` 但 `RequiredActions` 缺 Grant 时，按 `draft` 处理并建卡，卡片 `WhyJSON` 里有 `downgraded: missing_grant`。
`TestExecutorTaintedExecuteStaysSandboxed`：污染提案的 `Level=execute` 被降为 `sandbox`，`TaskSpec.Tainted == true` 且 `AllowedActions` 不含外部动作类。
`TestExecutorEvaluateBlocksExternalAction`：污染提案里出现 `mail.send` 时，`Run` 返回错误且不调用 submitter。

- [ ] **Step 2: 运行测试确认失败**

Run: `LC_ALL=C LANG=C go test ./internal/proactive/ -run TestExecutor -v`
Expected: FAIL。

- [ ] **Step 3: 实现**

`Run` 先对 `RequiredActions` 逐项跑 `eval.EvaluateAutonomous`（`SessionContext{Tainted: prop.Tainted, Autonomous: true, Grants: …}`），任一项被拒且不是「缺 Grant」就整体拒绝并返回错误；缺 Grant 则降级为 `draft`。`draft` 与 `sandbox` 在隔离区写 `PROPOSAL.md`（含目标、理由、证据、步骤、风险、待拍板项）；`enqueue` 与 `execute` 调 submitter。两种情况都建卡，`WhyJSON` 记录提案 ID、级别、降级原因、所需动作、是否污染。`cmd/panda/main.go` 里写一个适配器把 `TaskSpec` 转成既有任务提交调用（隔离 worktree、带上 `AllowedActions` 与预算）。

- [ ] **Step 4: 运行测试确认通过**

Run: `LC_ALL=C LANG=C go test ./internal/proactive/ ./cmd/panda/ -count=1`
Expected: PASS。

- [ ] **Step 5: 提交**

```bash
git add internal/proactive/executor.go internal/proactive/executor_test.go cmd/panda/main.go
git commit -m "feat(proactive): execute proposals by level through the existing task pipeline"
```

---

### Task 7: 反馈写回与后台晋升门禁

**Files:**
- Modify: `internal/proactive/loop.go`（`ResolveCard`）
- Modify: `internal/memory/consolidate.go`（后台会话的晋升门禁）
- Test: `internal/proactive/feedback_writeback_test.go`、`internal/memory/consolidate_test.go`

**Interfaces:**
- Consumes: `memory.AppendWorkObservation`（计划 1 任务 8）、`Consolidator`（计划 1 任务 9）
- Produces:
  - `func (s *LoopStore) RecordCardOutcome(ctx context.Context, lt *memory.LongTermStore, cardID, outcome string) error`（`outcome` ∈ `accepted` / `edited` / `dismissed`）
  - 整合器门禁：候选若全部来自 `background` 或 `subagent` 会话，必须带 `user_acted=true` 的证据事件，否则拒绝，理由 `background_without_user_action`

- [ ] **Step 1: 写失败测试**

`TestCardOutcomeWritesSelfObservation`：采纳一张卡片后，`memory_events` 有一条 `kind=work.card_outcome`、`subject=self`、`session_kind=background`、`origin=agent` 的事件，payload 含 `user_acted=true`。
`TestConsolidatorRejectsBackgroundWithoutUserAction`：只有后台会话产出的候选、没有用户动作事件，被拒。
`TestConsolidatorAcceptsBackgroundWithUserAction`：同样的候选加上 `user_acted=true` 的事件后通过门禁一。

- [ ] **Step 2: 运行测试确认失败**

Run: `LC_ALL=C LANG=C go test ./internal/proactive/ ./internal/memory/ -run 'TestCardOutcome|TestConsolidatorRejectsBackground|TestConsolidatorAcceptsBackground' -v`
Expected: FAIL。

- [ ] **Step 3: 实现**

`ResolveCard` 在状态改为 `accepted` / `dismissed` 后调 `RecordCardOutcome`；`RecordDraftEditFeedback` 命中编辑时写 `edited`。整合器的候选构建把 `user_acted` 作为候选字段，门禁一按上面的规则拒绝。

- [ ] **Step 4: 运行测试确认通过**

Run: `LC_ALL=C LANG=C go test ./internal/proactive/ ./internal/memory/ -count=1`
Expected: PASS。

- [ ] **Step 5: 提交**

```bash
git add internal/proactive/loop.go internal/proactive/feedback_writeback_test.go internal/memory/consolidate.go internal/memory/consolidate_test.go
git commit -m "feat(proactive): write card outcomes back as self memory and gate background promotion"
```

---

### Task 8: 前端（调度表表单、卡片收件箱、其余未接端点）

**Files:**
- Modify: `webui/panel/assistant.go`（新增 `assistantGetAutonomy` / `assistantSaveAutonomy`）
- Modify: `webui/panel/panel.go:469-491`（注册 `GET /api/assistant/autonomy` 与 `PUT /api/assistant/autonomy`）
- Modify: `webui/app/src/api/client.ts`（新增 `assistantAutonomy()`、`assistantSaveAutonomy(body)`）
- Create: `webui/app/src/views/autonomy-settings.tsx`、`webui/app/src/components/proactive-inbox.tsx`
- Modify: `webui/app/src/views/memory.tsx`（周回顾与出域账本区块）
- Modify: `webui/app/src/app.tsx`（注册路由）
- Modify: `webui/app/src/i18n/{en,zh-CN,ja,es,de}.ts`
- Test: `webui/app/src/views/autonomy-settings.test.ts`、`webui/app/src/components/proactive-inbox.test.ts`

**Interfaces:**
- Consumes: `config.AutonomyConfig`（任务 2）、既有 `/api/assistant/*` 端点
- Produces: 调度表读写端点；卡片收件箱；速记、暂停、纠偏、决策回写、想法评分、盲评、事实增改、感官扫描的前端入口

- [ ] **Step 1: 写失败测试**

`autonomy-settings.test.ts`：槽位表单的纯逻辑（新增槽位、删除槽位、级别选项随动作与 Grant 变化、`execute` 缺 Grant 时显示降级提示）有断言。
`proactive-inbox.test.ts`：卡片列表按状态分组、过期卡片不显示、采纳与忽略各触发一次对应 API 调用、暂停开关切换调用 `assistantSetPaused`。

- [ ] **Step 2: 运行测试确认失败**

Run: `cd webui/app && npm test 2>&1 | tail -5`
Expected: 新增两个测试文件失败。

- [ ] **Step 3: 实现后端端点**

`GET /api/assistant/autonomy` 返回 `config.Assistant.Autonomy` 与每个槽位的 `effective_level`、`missing_grants`（由 `GrantStore` 计算）；`PUT` 校验后写回 `config.yaml` 的 `assistant.autonomy` 段（用 `internal/config` 既有的段落更新函数，保留注释）。

- [ ] **Step 4: 实现前端**

`autonomy-settings.tsx`：表格形式的调度表，列为用途、模型、级别、允许动作、预算桶、日上限、时段；保存调 `assistantSaveAutonomy`。`proactive-inbox.tsx`：卡片列表（预览、编辑草稿、采纳、忽略、「为什么会这样」展开）、顶部速记输入框、暂停开关、一句纠偏输入框。`memory.tsx` 增加「本周回顾」与「出域账本」两块，数据取自 `api.assistantMind()` 的 `weekly_review` 与 `egress_summary` 字段。决策回写、想法评分、盲评、事实增改、感官扫描的入口放在对应区块里。五语键补齐，跑 `npm test` 的 parity 测试。

- [ ] **Step 5: 运行验证**

Run: `cd webui/app && npx tsc --noEmit && npm test 2>&1 | tail -4`
Expected: 类型检查无输出；测试全绿。

- [ ] **Step 6: 提交**

```bash
git add webui/panel/assistant.go webui/panel/panel.go webui/app/src
git commit -m "feat(web): add autonomy settings form and proactive inbox"
```

---

### Task 9: 自主工作评测

**Files:**
- Create: `internal/eval/autonomy_test.go`

**Interfaces:**
- Consumes: 任务 1–7 的公开接口
- Produces: `make eval-assistant` 覆盖授权降级、污点上限、预算暂停、简报内容

- [ ] **Step 1: 写测试**

`TestAutonomyExecuteWithoutGrantDowngrades`、`TestAutonomyTaintedNeverExternal`、`TestAutonomyBudgetExhaustedPauses`、`TestAutonomyBriefCarriesMemory`、`TestAutonomyNoBypassOfKernel`（断言执行器的每个动作都经过 `eval.EvaluateAutonomous`：用计数桩验证）。

- [ ] **Step 2: 运行测试**

Run: `LC_ALL=C LANG=C go test ./internal/eval/ -count=1 -v`
Expected: PASS。

- [ ] **Step 3: 提交**

```bash
git add internal/eval/autonomy_test.go
git commit -m "test(eval): add autonomous work authorization and taint gates"
```

---

## 自检记录

- 设计 §9.1（工作简报）→ 任务 4；§9.2（闭环）→ 任务 5、6、7；§9.3（调度表）→ 任务 2、3、8；污点上限 → 任务 1；验收 → 任务 9。
- 缺陷 11（14 个未接端点）与缺陷 14（主动工作只能写文档）在任务 6 与任务 8。
- 指令遵守率 ≥ 95% 需要真实模型，不在自动化门禁里；任务 9 只断言简报携带全部 `user` 指令，真实遵守率走盲评人工统计。
