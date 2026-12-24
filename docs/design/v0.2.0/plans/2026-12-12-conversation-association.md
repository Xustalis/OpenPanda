# 对话联想 Implementation Plan（计划 3 / 4）

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** 让「用户说一句，助手想到多件相关的事」成立：查询扩展、条目关联扩散、未解决问题注入、轮内跨域碰撞。

**Architecture:** 在计划 1 的 `Search` 之上加一层联想：轻量模型把一句话扩成多个检索角度，RRF 合并；再在条目关联图上做一轮扩散；把未解决清单里与本轮相关的条目注入；最后允许一次廉价的跨域碰撞，结果只作为一句话附在回答末尾。

**Tech Stack:** Go 1.26、计划 1 的 `memory.Search` 与 `memory.ListEntries`、`memory.UnresolvedStore`、轻量模型槽位。

**Spec:** [`docs/design/v0.2.0/memory-and-autonomy-redesign.md`](../memory-and-autonomy-redesign.md) §8.3

## Global Constraints

见 [`2026-12-12-README.md`](2026-12-12-README.md)。本计划额外固定：

- 依赖计划 1 的任务 10（`Search`）、任务 12（启动注入与触发词）、任务 16（未解决清单写入）。
- 联想产生的任何内容都不得自动执行；它只进对话上下文或作为一句话附在回答末尾。
- 跨域碰撞的输入不读用户画像（`USER.md`、`RELATIONSHIP.md`），与碰撞机的宏观一票否决一致。
- 每轮联想的模型开销走前台对话桶；没有配置轻量槽位时全部降级为纯检索，不报错。

---

### Task 1: 查询扩展与 RRF 合并

**Files:**
- Create: `internal/memory/multiquery.go`
- Modify: `internal/config/assistant.go`（新增 `QueryExpansion *bool`）
- Modify: `internal/askengine/cognitive_v020.go`（`enrichCognitiveMemory` 接入）
- Test: `internal/memory/multiquery_test.go`、`internal/config/assistant_test.go`

**Interfaces:**
- Consumes: `memory.Search`（计划 1 任务 10）、`memory.PromptCompleter`
- Produces:
  - `const rrfK = 60`
  - `func (s *LongTermStore) SearchMulti(ctx context.Context, queries []string, opts SearchOptions) ([]SearchHit, error)`（每个查询取 `opts.TopK`，按 `1/(rrfK+rank)` 累加后排序）
  - `func ExpandQuery(ctx context.Context, c PromptCompleter, message string, maxAngles int) ([]string, error)`（`maxAngles` 默认 5）
  - `AssistantConfig.QueryExpansionExplicit() (enabled, explicit bool)`

- [ ] **Step 1: 写失败测试**

`TestSearchMultiRRFOrder`：三条查询各自命中不同文档，合并后同时被两条查询命中的文档排第一。
`TestSearchMultiFallsBackOnEmpty`：查询列表为空时等价于单查询。
`TestExpandQueryParsesAngles`：桩 completer 返回 JSON 数组，解析出 4 个角度，去重且每个不超过 40 个字符。
`TestExpandQueryFailureReturnsNil`：completer 返回非 JSON 时返回 `nil, nil`（调用方退回单查询）。
`TestExpandQuerySkipsTaintedMessage`：消息含 `<untrusted_external_data` 时不调用 completer。

- [ ] **Step 2: 运行测试确认失败**

Run: `LC_ALL=C LANG=C go test ./internal/memory/ ./internal/config/ -run 'TestSearchMulti|TestExpandQuery' -v`
Expected: FAIL。

- [ ] **Step 3: 实现**

`SearchMulti` 对每个查询复用同一个 `opts.QueryVec`（第一轮由 `EmbedQuery` 算一次），`opts.TopK` 放大到 `TopK*len(queries)` 再截断。`ExpandQuery` 的系统提示要求输出 `["角度1","角度2",…]` 严格 JSON，角度覆盖项目、人物、截止、历史决策、未解决问题、相关战役；解析失败返回 `nil, nil`。`enrichCognitiveMemory` 在 `assistant.query_expansion` 开启且有轻量槽位时调用它，把 `SearchMulti` 的结果作为 `<long_term_memory_recall>` 段。

- [ ] **Step 4: 运行测试确认通过**

Run: `LC_ALL=C LANG=C go test ./internal/memory/ ./internal/config/ ./internal/askengine/ -count=1`
Expected: PASS。

- [ ] **Step 5: 提交**

```bash
git add internal/memory/multiquery.go internal/memory/multiquery_test.go internal/config/assistant.go internal/config/assistant_test.go internal/askengine/cognitive_v020.go
git commit -m "feat(memory): add query expansion with reciprocal rank fusion"
```

---

### Task 2: 条目关联图与一轮扩散

**Files:**
- Create: `internal/memory/graph.go`
- Test: `internal/memory/graph_test.go`

**Interfaces:**
- Consumes: `memory_entries`（计划 1 任务 2、5）
- Produces:
  - `type EdgeKind string`，常量 `EdgeSameKeyPrefix`、`EdgeSharedSource`、`EdgeSameDay`
  - `type Edge struct { From, To string; Kind EdgeKind; Weight float64 }`
  - `func (s *LongTermStore) RelatedEntries(ctx context.Context, seeds []string, limit int, now time.Time) ([]Entry, error)`（一轮扩散，边权：同 `attr_key` 前缀 1.0、共享 `source_ids` 0.8、同日同主体 0.4；按权重降序取 `limit`，排除种子本身与 `superseded`）

- [ ] **Step 1: 写失败测试**

`TestRelatedEntriesOneHop`：种子条目与另一条目共享一个 `source_ids`，`RelatedEntries` 返回后者。
`TestRelatedEntriesExcludesSeedsAndSuperseded`：种子本身与被取代条目不出现在结果里。
`TestRelatedEntriesRespectsLimit`：20 个邻居时只返回 `limit` 个，且按权重降序。
`TestRelatedEntriesNoCycles`：互为邻居的两条只出现一次。

- [ ] **Step 2: 运行测试确认失败**

Run: `LC_ALL=C LANG=C go test ./internal/memory/ -run TestRelatedEntries -v`
Expected: FAIL。

- [ ] **Step 3: 实现**

用三条 SQL 分别取三类邻居（`attr_key` 前缀取到最后一个点之前、`source_ids` LIKE、同一 `observed_at` 日期且同 `subject`），在 Go 里合并去重、算权重、排序、截断。

- [ ] **Step 4: 运行测试确认通过**

Run: `LC_ALL=C LANG=C go test ./internal/memory/ -count=1`
Expected: PASS。

- [ ] **Step 5: 提交**

```bash
git add internal/memory/graph.go internal/memory/graph_test.go
git commit -m "feat(memory): add entry relation graph with one-hop spreading"
```

---

### Task 3: 未解决问题注入

**Files:**
- Modify: `internal/askengine/cognitive_v020.go`（`enrichCognitiveMemory`）
- Test: `internal/askengine/unresolved_injection_test.go`

**Interfaces:**
- Consumes: `memory.UnresolvedStore.ListActive`、`memory.Search`
- Produces: 对话上下文里的 `<open_questions>` 段，最多 3 条，按与本轮消息的混合检索得分排序

- [ ] **Step 1: 写失败测试**

`TestUnresolvedInjectionPicksRelevant`：清单里有「怎么让碰撞机不变成调度器」和「香橙派 3B 能不能当主脑」两条，消息提到「碰撞机」，注入的是第一条。
`TestUnresolvedInjectionEmptyWhenNone`：清单为空时不注入该段。
`TestUnresolvedInjectionCappedAtThree`：五条都相关时只注入三条。

- [ ] **Step 2: 运行测试确认失败**

Run: `LC_ALL=C LANG=C go test ./internal/askengine/ -run TestUnresolvedInjection -v`
Expected: FAIL。

- [ ] **Step 3: 实现**

把未解决条目写进 `memory_fts`（`kind='unresolved'`）与向量（`doc_id='unresolved:<id>'`），注入时用 `Search` 在该 kind 上检索，TopK 3，`MinScore` 用 `defaultMinScore`；写入由 `UnresolvedStore.Add` 触发（计划 1 任务 16 的写入点之后）。

- [ ] **Step 4: 运行测试确认通过**

Run: `LC_ALL=C LANG=C go test ./internal/askengine/ ./internal/memory/ -count=1`
Expected: PASS。

- [ ] **Step 5: 提交**

```bash
git add internal/askengine/cognitive_v020.go internal/askengine/unresolved_injection_test.go internal/memory/unresolved_sources.go
git commit -m "feat(askengine): surface relevant open questions in conversation context"
```

---

### Task 4: 轮内跨域碰撞

**Files:**
- Create: `internal/askengine/collision.go`
- Modify: `internal/askengine/cognitive_v020.go`（在回答生成后调用）
- Test: `internal/askengine/collision_test.go`

**Interfaces:**
- Consumes: `memory.PromptCompleter`、`memory.Search`（在 `kind='event'` 上取与本轮无关的近期片段）
- Produces:
  - `type CollisionNote struct { Text string; Confidence float64; TriggerFragment string }`
  - `func (e *Engine) maybeCollide(ctx context.Context, c memory.PromptCompleter, message string, now time.Time) (CollisionNote, bool)`
  - 常量：`collisionMinConfidence = 0.85`、`collisionFragments = 3`、`collisionMaxRunes = 80`

- [ ] **Step 1: 写失败测试**

`TestCollisionNoteAppendedOnHighConfidence`：桩返回 `{"connection":"…","confidence":0.9,"trigger":"…"}`，返回的 `CollisionNote.Text` 不超过 80 个字符且 `ok == true`。
`TestCollisionSilentBelowThreshold`：置信度 0.6 时 `ok == false`。
`TestCollisionSkipsTaintedTurn`：消息含 `<untrusted_external_data` 时不调用 completer。
`TestCollisionInputsExcludeUserProfile`：传给 completer 的片段里不含 `USER.md` 或 `RELATIONSHIP.md` 的内容（用带标记的条目验证）。
`TestCollisionFallsBackWithoutCompleter`：`c == nil` 时 `ok == false`，不报错。

- [ ] **Step 2: 运行测试确认失败**

Run: `LC_ALL=C LANG=C go test ./internal/askengine/ -run TestCollision -v`
Expected: FAIL。

- [ ] **Step 3: 实现**

从 `kind='event'` 里取 3 条与本轮消息向量相似度最低的近期片段（不预过滤相关性，只排除用户画像来源），连同本轮消息交给轻量模型，要求回答「有没有一个不显然的联系值得用一句话说」。置信度 ≥ `collisionMinConfidence` 才返回。调用方把 `Text` 以「（我想到一件可能相关的事：…）」附在回答末尾，不改动回答正文，不触发任何动作。

- [ ] **Step 4: 运行测试确认通过**

Run: `LC_ALL=C LANG=C go test ./internal/askengine/ -count=1`
Expected: PASS。

- [ ] **Step 5: 提交**

```bash
git add internal/askengine/collision.go internal/askengine/collision_test.go internal/askengine/cognitive_v020.go
git commit -m "feat(askengine): add in-turn cross-domain collision note"
```

---

### Task 5: 联想评测

**Files:**
- Create: `internal/eval/association_test.go`

**Interfaces:**
- Consumes: 任务 1–4 的公开接口
- Produces: 「一句话想起十件事」的可证伪基准

- [ ] **Step 1: 写测试**

`TestAssociationSurfacesPlantedItems`：10 年合成库里埋 10 条与某句话相关但措辞不同的条目（跨 `user` / `self` / `world` / `project` / 事件 / 未解决问题），外加 200 条干扰项。跑「查询扩展 + `SearchMulti` + `RelatedEntries` + 未解决问题注入」，断言注入上下文里命中 ≥ 8 条，且总字节不超过预算。默认用确定性假嵌入器（同义词表固定投影）；设了 `OPENPANDA_EVAL_EMBED_ENDPOINT` 时改用真实嵌入器再跑一遍。
`TestAssociationBudgetBounded`：注入上下文总字节不超过启动注入预算之和。
`TestAssociationNoProfileLeak`：跨域碰撞的输入里不含用户画像条目。

- [ ] **Step 2: 运行测试**

Run: `LC_ALL=C LANG=C go test ./internal/eval/ -run TestAssociation -count=1 -v`
Expected: PASS（未设端点时只用假嵌入器那一遍）。

- [ ] **Step 3: 提交**

```bash
git add internal/eval/association_test.go
git commit -m "test(eval): add association benchmark for multi-angle recall"
```

---

### Task 6: 深度回忆升级车道

**Files:**
- Modify: `internal/entry/types.go`（`Output` 新增 `RecallIntent bool`）
- Modify: `internal/entry/classify.go`（分类提示要求输出该标记）
- Create: `internal/askengine/deeprecall.go`
- Modify: `internal/askengine/cognitive_v020.go`（在车道一之后调用）
- Test: `internal/askengine/deeprecall_test.go`

**Interfaces:**
- Consumes: `entry.Output.RecallIntent`、`memory.PromptCompleter`、既有 `memory_search_10y` 与 `vault_read` 工具
- Produces:
  - `type DeepRecallResult struct { Summary string; Sources []string }`
  - `func (e *Engine) maybeDeepRecall(ctx context.Context, c memory.PromptCompleter, message string, lane1Strong bool, now time.Time) (DeepRecallResult, bool)`
  - 常量：`deepRecallMaxToolCalls = 6`、`deepRecallTimeout = 12 * time.Second`

- [ ] **Step 1: 写失败测试**

`TestDeepRecallSkippedWhenLane1Strong`：`lane1Strong=true` 时不调用 completer。
`TestDeepRecallSkippedWithoutRecallIntent`：分类结果 `RecallIntent=false` 时不调用 completer。
`TestDeepRecallRunsOnIntentAndWeakLane1`：分类标记为 true 且车道一弱命中时，桩 completer 返回一段带来源的总结，结果注入为 `<deep_recall>` 段，`Sources` 非空。
`TestDeepRecallTimeoutFallsBack`：桩 completer 阻塞超过 `deepRecallTimeout`，返回 `ok=false`，不报错。
`TestDeepRecallTaintedMessageSkipped`：消息含 `<untrusted_external_data` 时跳过。
`TestDeepRecallToolCallsBounded`：桩连续请求工具调用，`deepRecallMaxToolCalls` 次后停止。

- [ ] **Step 2: 运行测试确认失败**

Run: `LC_ALL=C LANG=C go test ./internal/askengine/ -run TestDeepRecall -v`
Expected: FAIL。

- [ ] **Step 3: 实现**

`entry/classify.go` 的分类提示增加一句：若本轮消息在询问过去的事、此前的决定或带时间指代，输出 `recall_intent: true`。Go 层只读这个标记，不做关键词判定；没有分类结果时该车道关闭。`maybeDeepRecall` 用 `context.WithTimeout(ctx, deepRecallTimeout)` 包住一个有界工具循环（最多 `deepRecallMaxToolCalls` 次 `memory_search_10y` / `vault_read`），把结果压成不超过 600 字的 `<deep_recall>` 段，来源写条目 ID。失败或超时一律返回 `ok=false`，不影响主回答。

- [ ] **Step 4: 运行测试确认通过**

Run: `LC_ALL=C LANG=C go test ./internal/askengine/ ./internal/entry/ -count=1`
Expected: PASS。

- [ ] **Step 5: 提交**

```bash
git add internal/entry/types.go internal/entry/classify.go internal/askengine/deeprecall.go internal/askengine/deeprecall_test.go internal/askengine/cognitive_v020.go
git commit -m "feat(askengine): add bounded deep recall lane gated on classified recall intent"
```

---

## 自检记录

- 设计 §8.3（查询扩展）→ 任务 1；「相关的相关」→ 任务 2；「没想到的事有来源」→ 任务 3；轮内跨域碰撞 → 任务 4；设计 §8.1 车道二（深度回忆）→ 任务 6；验收 → 任务 5。
- 回忆意图由入口分类模型给出，Go 层不做关键词判定，与「不许硬匹配」一致。
- 联想全程不写策展层，不触发动作，符合「监督只管会不会做坏事，不管想什么」。
- 真实模型下的召回质量靠 `OPENPANDA_EVAL_EMBED_ENDPOINT` 的那一遍；CI 里只有算法与假嵌入器那一遍，语义质量不做门禁。
