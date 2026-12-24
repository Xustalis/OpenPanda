# 记忆核心 Implementation Plan（计划 1 / 4）

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** 把记忆重构成按主体与层级分开、来源可判定、只有一个常规写手、检索不再硬匹配的核心，并修掉审计发现的记忆缺陷。

**Architecture:** Vault Markdown 是策展层的权威存储，SQLite `memory_entries` 是索引，`memory_events` 是情节层真相。写入走「工作中写情节层 → 梦境整合两道门禁 → 策展文件」。检索是真实向量加 BM25 的混合排序，乘分档时间衰减与重要度，再做 MMR 去重。

**Tech Stack:** Go 1.26 零 CGO、`modernc.org/sqlite`（FTS5 + bm25）、回环嵌入端点（Ollama / OpenAI 兼容）加本地哈希兜底。

**Spec:** [`docs/design/v0.2.0/memory-and-autonomy-redesign.md`](../memory-and-autonomy-redesign.md)

## Global Constraints

见 [`2026-12-12-README.md`](2026-12-12-README.md) 的 Global Constraints 与 Review Focus。本计划额外固定：

- 迁移版本 **V92**，文件名 `internal/storage/v020_memory_tiers_migration.go`，注册进 `internal/storage/migrations.go` 的列表。
- 隐私：S0 拦截；S1 进 SQLite 与 FTS5，不进 `memory_vectors`；向量端点只允许回环地址。
- 所有新增 Go 字符串常量用英文，用户可见文本走 `internal/i18n`。
- 测试命令统一加 `LC_ALL=C LANG=C`。

---

### Task 1: 门禁修复（staticcheck 三条与 locale 无关测试）

**Files:**
- Modify: `internal/innerlife/evolution.go:344`
- Modify: `webui/panel/assistant.go:533`
- Modify: `webui/panel/panel.go:641`（删除 `authMiddleware`）
- Modify: `webui/panel/worktree_guard_test.go`（git 执行辅助函数）
- Test: `webui/panel/worktree_guard_test.go`

**Interfaces:**
- Consumes: 无
- Produces: `make gate` 可跑绿；后续每个任务都能用 `staticcheck ./...` 与 `go test ./...` 验证

- [ ] **Step 1: 写失败测试 `TestGitHelperForcesCLocale`**

在 `webui/panel/worktree_guard_test.go` 里加一个用例：用文件里现有的 git 辅助函数在一个临时仓库里制造一次合并冲突，断言输出包含 `CONFLICT`。不加任何 locale 环境变量。

- [ ] **Step 2: 运行测试确认失败**

Run: `LC_ALL=C LANG=C go test ./webui/panel/ -run TestGitHelperForcesCLocale -v`
Expected: FAIL，输出里是中文「冲突（内容）」而不是 `CONFLICT`。

- [ ] **Step 3: 让 git 辅助函数固定 C locale**

给 `worktree_guard_test.go` 里所有执行 git 的辅助函数（`git` 与 `run`）的子进程环境加上 `LC_ALL=C` 与 `LANG=C`，保留其余环境变量。

- [ ] **Step 4: 修 staticcheck 三条**

- `evolution.go:344`：删除赋值后未使用的 `runes` 变量。
- `assistant.go:533`：把逐个 append 的循环换成 `in.Projects = append(in.Projects, tp.Entries...)`。
- `panel.go:641`：删除 `authMiddleware`（生产已改用 `authMiddlewareWithBrain`，仓库里没有任何测试引用它）。

- [ ] **Step 5: 运行验证**

Run: `gofmt -l ./cmd ./internal ./webui; go vet ./...; $(go env GOPATH)/bin/staticcheck ./...; LC_ALL=C LANG=C go test ./webui/panel/ ./internal/innerlife/ -count=1`
Expected: 前三条无输出；测试全部 `ok`。

- [ ] **Step 6: 提交**

```bash
git add internal/innerlife/evolution.go webui/panel/assistant.go webui/panel/panel.go webui/panel/worktree_guard_test.go
git commit -m "fix: clear staticcheck findings and make worktree guard tests locale independent"
```

---

### Task 2: V92 迁移（条目表、事件来源列、导入旁证表、FTS 重建）

**Files:**
- Create: `internal/storage/v020_memory_tiers_migration.go`
- Modify: `internal/storage/migrations.go`（注册 `{Version: 92, Name: "v020_memory_tiers", Apply: migrateV92}`）
- Test: `internal/storage/v020_memory_tiers_migration_test.go`

**Interfaces:**
- Consumes: `MigrationExec`（`internal/storage/migrate.go`）、V88 建的 `memory_events` / `memory_facts` / `memory_episodes` / `memory_fts` / `memory_vectors`
- Produces: 表 `memory_entries`、`memory_import_lineage`；`memory_events` 新列 `origin_class` / `session_kind` / `subject`；`memory_episodes` 新列 `source_entry_ids`；`memory_fts` 重建为带 `kind` 列；`memory_meta` 里的 `consolidation_cursor` 键由任务 9 使用

- [ ] **Step 1: 写失败测试 `TestMigrateV92CreatesEntriesAndOriginColumns`**

用 `internal/testdb.Open(t)` 打开库，断言：`memory_entries` 存在且包含 `entry_id, file, line_no, subject, category, attr_key, content, status, observed_at, superseded_by, importance, triggers, project_keys, origin_class, session_kind, source_ids, content_sha256, confidence, shareable, valid_from, valid_to, asserted, recall_count, last_recalled_at, updated_at`；`memory_events` 有 `origin_class` / `session_kind` / `subject`；`memory_episodes` 有 `source_entry_ids`；`memory_import_lineage` 存在；`memory_fts` 有 `kind` 列；`PRAGMA user_version` 为 92。

- [ ] **Step 2: 运行测试确认失败**

Run: `LC_ALL=C LANG=C go test ./internal/storage/ -run TestMigrateV92CreatesEntriesAndOriginColumns -v`
Expected: FAIL，`no such table: memory_entries`。

- [ ] **Step 3: 写迁移**

`func migrateV92(tx MigrationExec) error`，`stmts` 切片里依次是：

```sql
CREATE TABLE IF NOT EXISTS memory_entries (
  entry_id TEXT PRIMARY KEY, file TEXT NOT NULL, line_no INTEGER NOT NULL DEFAULT 0,
  subject TEXT NOT NULL, category TEXT NOT NULL DEFAULT '', attr_key TEXT NOT NULL DEFAULT '',
  content TEXT NOT NULL, status TEXT NOT NULL DEFAULT 'active',
  observed_at INTEGER NOT NULL DEFAULT 0, superseded_by TEXT NOT NULL DEFAULT '',
  importance INTEGER NOT NULL DEFAULT 0, triggers TEXT NOT NULL DEFAULT '[]',
  project_keys TEXT NOT NULL DEFAULT '[]', origin_class TEXT NOT NULL DEFAULT 'agent',
  session_kind TEXT NOT NULL DEFAULT 'interactive', source_ids TEXT NOT NULL DEFAULT '[]',
  content_sha256 TEXT NOT NULL DEFAULT '', confidence REAL NOT NULL DEFAULT 0.85,
  shareable INTEGER NOT NULL DEFAULT 0, valid_from INTEGER NOT NULL DEFAULT 0,
  valid_to INTEGER NOT NULL DEFAULT 0, asserted INTEGER NOT NULL DEFAULT 0,
  recall_count INTEGER NOT NULL DEFAULT 0, last_recalled_at INTEGER NOT NULL DEFAULT 0,
  updated_at INTEGER NOT NULL DEFAULT 0);
CREATE INDEX IF NOT EXISTS idx_memory_entries_subject ON memory_entries(subject, status);
CREATE INDEX IF NOT EXISTS idx_memory_entries_key ON memory_entries(subject, attr_key, status);
CREATE TABLE IF NOT EXISTS memory_import_lineage (
  event_id TEXT PRIMARY KEY, imported_from TEXT NOT NULL,
  original_chain_hash TEXT NOT NULL, original_payload_hash TEXT NOT NULL,
  imported_at INTEGER NOT NULL);
ALTER TABLE memory_events ADD COLUMN origin_class TEXT NOT NULL DEFAULT '';
ALTER TABLE memory_events ADD COLUMN session_kind TEXT NOT NULL DEFAULT '';
ALTER TABLE memory_events ADD COLUMN subject TEXT NOT NULL DEFAULT '';
ALTER TABLE memory_episodes ADD COLUMN source_entry_ids TEXT NOT NULL DEFAULT '[]';
DROP TABLE IF EXISTS memory_fts;
CREATE VIRTUAL TABLE memory_fts USING fts5(doc_id UNINDEXED, kind UNINDEXED, scope UNINDEXED, tokens, tokenize='unicode61');
```

`memory_fts` 的重建（把既有 facts / episodes 重新写进去）放在任务 5 与任务 7 的索引写入里，迁移本身只负责建表。

- [ ] **Step 4: 运行测试确认通过**

Run: `LC_ALL=C LANG=C go test ./internal/storage/ -count=1`
Expected: PASS。

- [ ] **Step 5: 提交**

```bash
git add internal/storage/v020_memory_tiers_migration.go internal/storage/migrations.go internal/storage/v020_memory_tiers_migration_test.go
git commit -m "feat(storage): add V92 memory entries, event origin columns and FTS kind"
```

---

### Task 3: 策展条目格式与解析

**Files:**
- Create: `internal/memory/entry.go`
- Test: `internal/memory/entry_test.go`

**Interfaces:**
- Consumes: 无
- Produces:
  - `type Entry struct { EntryID, File string; LineNo int; Subject, Category, AttrKey, Content, Status string; ObservedAt int64; SupersededBy string; Importance int; Triggers, ProjectKeys, SourceIDs []string; OriginClass, SessionKind string; ContentSHA256 string; Confidence float64; Shareable bool; ValidFrom, ValidTo int64; Asserted bool; RecallCount int; LastRecalledAt, UpdatedAt int64 }`
  - `func ParseEntryLine(line string) (Entry, bool)`
  - `func FormatEntryLine(e Entry) string`
  - `func ValidSubject(s string) bool`（`user` / `self` / `world` / `project:<非空>`）

- [ ] **Step 1: 写失败测试**

`TestParseEntryLineFull`：解析带全部注解的行，断言 subject、key、status、observed（`2026-12-12` → Unix 秒）、importance 9、trigger 两个、source 两个、project 两个。
`TestParseEntryLineNeutralDefaults`：只有正文没有注解时，`Importance == 0`、`Status == "active"`、`Triggers == nil`。
`TestParseEntryLineRejectsUnknownSubject`：`subject:team` 返回 `false`。
`TestParseEntryLineKeepsCJKTriggers`：`trigger:比赛,报名` 原样保留。
`TestFormatEntryLineRoundTrip`：`ParseEntryLine(FormatEntryLine(e))` 等于 `e`（忽略 `EntryID`、`ContentSHA256`、`RecallCount`、`LastRecalledAt`、`UpdatedAt`）。

- [ ] **Step 2: 运行测试确认失败**

Run: `LC_ALL=C LANG=C go test ./internal/memory/ -run 'TestParseEntryLine|TestFormatEntryLine' -v`
Expected: FAIL，`undefined: ParseEntryLine`。

- [ ] **Step 3: 实现 `entry.go`**

解析规则：行首去掉空白后必须以 `- ` 开头；正文是 `<!--` 之前的部分去掉尾部空白；注解在 HTML 注释里，形如 `key:value`，同一注释里用空格分隔；`trigger` 与 `source` 用逗号分隔，`project` 用分号分隔；未知键忽略；`observed` 是 `YYYY-MM-DD`，按 UTC 零点转 Unix 秒。格式化时只输出非空字段，并且总是输出 `subject`、`key`、`status`。

- [ ] **Step 4: 运行测试确认通过**

Run: `LC_ALL=C LANG=C go test ./internal/memory/ -run 'TestParseEntryLine|TestFormatEntryLine' -v`
Expected: PASS。

- [ ] **Step 5: 提交**

```bash
git add internal/memory/entry.go internal/memory/entry_test.go
git commit -m "feat(memory): add curated entry line format and parser"
```

---

### Task 4: Vault 布局收敛与旧文件迁移

**Files:**
- Modify: `internal/memory/vault.go:52-84`（`EnsureScaffold`）
- Modify: `internal/memory/narrative.go:21`（`narrativeFileName`）
- Create: `internal/memory/vault_layout.go`
- Test: `internal/memory/vault_layout_test.go`

**Interfaces:**
- Consumes: `Vault`（任务 3 之前已存在）
- Produces:
  - `func MigrateVaultLayout(root string) error`
  - `func (v *Vault) CuratedPath(subject, category string) (string, error)`（`user`→`profile/USER.md`；`self` 按 category 映射到 `profile/SOUL.md` / `WORLDVIEW.md` / `TASTE.md` / `RELATIONSHIP.md`；`world`→`MEMORY.md`；`project:<id>`→`projects/<id>/MEMORY.md`）
  - `func SelfFileForCategory(category string) string`
  - `narrativeFileName = "profile/NARRATIVE.md"`

- [ ] **Step 1: 写失败测试**

`TestEnsureScaffoldCreatesCuratedLayout`：新建 vault 后 `profile/USER.md`、`profile/SOUL.md`、`profile/WORLDVIEW.md`、`profile/TASTE.md`、`profile/RELATIONSHIP.md`、`profile/NARRATIVE.md`、`MEMORY.md`、`projects/`、`episodes/daily/`、`unresolved/` 都存在，且 `facts/` 不存在。
`TestMigrateVaultLayoutMovesNarrative`：写入一个 frontmatter 含 `kind: memory/narrative` 的 `<root>/MEMORY.md`，迁移后内容出现在 `profile/NARRATIVE.md`，`<root>/MEMORY.md` 不存在。
`TestMigrateVaultLayoutKeepsUserAuthoredMemoryMD`：`<root>/MEMORY.md` 没有 narrative frontmatter 时原样保留。
`TestCuratedPathMapping`：`user`→`profile/USER.md`，`self`+`taste`→`profile/TASTE.md`，`self`+`work`→`profile/SOUL.md`，`world`→`MEMORY.md`，`project:demo`→`projects/demo/MEMORY.md`。

- [ ] **Step 2: 运行测试确认失败**

Run: `LC_ALL=C LANG=C go test ./internal/memory/ -run 'TestEnsureScaffoldCreatesCuratedLayout|TestMigrateVaultLayout|TestCuratedPathMapping' -v`
Expected: FAIL。

- [ ] **Step 3: 实现**

`EnsureScaffold` 去掉 `facts/`（没有任何写入者），新增 `MEMORY.md`（world 策展文件，frontmatter `kind: curated/world`）与 `profile/NARRATIVE.md`（frontmatter `kind: memory/narrative`）。`MigrateVaultLayout` 读 `<root>/MEMORY.md`，若前 200 字节含 `kind: memory/narrative` 就改名到 `profile/NARRATIVE.md`。`narrative.go` 的读取与 CAS 写入改用新路径；`ReadNarrative` 在新路径不存在而旧路径存在时返回旧路径内容（兼容未迁移的库）。

- [ ] **Step 4: 运行测试确认通过**

Run: `LC_ALL=C LANG=C go test ./internal/memory/ -count=1`
Expected: PASS。

- [ ] **Step 5: 提交**

```bash
git add internal/memory/vault.go internal/memory/narrative.go internal/memory/vault_layout.go internal/memory/vault_layout_test.go
git commit -m "feat(memory): converge vault layout on curated tiers and move the narrative file"
```

---

### Task 5: 条目读写层与 Vault 同步

**Files:**
- Create: `internal/memory/entries.go`
- Test: `internal/memory/entries_test.go`

**Interfaces:**
- Consumes: `Entry`（任务 3）、`Vault.CuratedPath`（任务 4）、`memory_entries`（任务 2）、`PreTokenizeFTS`、`security.ClassifySensitivity`
- Produces:
  - `type EntryFilter struct { Subjects []string; Status string; ProjectKey string; Shareable *bool; Limit int }`
  - `func (s *LongTermStore) UpsertEntry(ctx context.Context, e Entry) (Entry, error)`
  - `func (s *LongTermStore) ListEntries(ctx context.Context, f EntryFilter) ([]Entry, error)`
  - `func (s *LongTermStore) GetEntry(ctx context.Context, entryID string) (Entry, error)`
  - `func (s *LongTermStore) AppendEntryToVault(ctx context.Context, v *Vault, e Entry) (Entry, error)`
  - `func (s *LongTermStore) SyncEntriesFromVault(ctx context.Context, v *Vault) (int, error)`
  - `func (s *LongTermStore) RebuildFTS(ctx context.Context) (int, error)`

- [ ] **Step 1: 写失败测试**

`TestUpsertEntrySupersedesByKey`：同一 `subject=user`、同一 `attr_key` 写两次，第二次返回后 `ListEntries` 只有一条 `active`，旧行 `status=superseded` 且 `superseded_by` 指向新行。
`TestAppendEntryToVaultReplacesExistingLine`：先 `AppendEntryToVault` 写一条，再写同 `subject+key` 的新内容，文件里仍是一行且内容是新的。
`TestAppendEntryToVaultUsesCASOnConflict`：传入过期的 `ContentSHA256` 时返回 `ErrVaultConflict`，并留下 `.conflict-<ts>.md`。
`TestSyncEntriesFromVaultMarksRemovedLines`：手删文件里的一行后 `SyncEntriesFromVault` 把对应行置为 `superseded`，不物理删除。
`TestUpsertEntryIndexesFTSAndSkipsS1Vector`：`memory_fts` 有一行 `kind='entry'`；S1 内容在 `memory_vectors` 里没有行，S2 内容有。

- [ ] **Step 2: 运行测试确认失败**

Run: `LC_ALL=C LANG=C go test ./internal/memory/ -run 'TestUpsertEntry|TestAppendEntryToVault|TestSyncEntriesFromVault' -v`
Expected: FAIL。

- [ ] **Step 3: 实现**

`UpsertEntry`：`AttrKey` 非空时把同 `subject+attr_key` 的 active 行置 `superseded` 并写 `valid_to`；插入新行；`content_sha256` 取 `SHA256(FormatEntryLine(e))`；写 `memory_fts(doc_id, kind='entry', scope=subject, tokens)`；`ClassifySensitivity(content) == S2` 时写 `memory_vectors`。S0 直接返回 `security.ErrS0Blocked`。

`AppendEntryToVault`：按 `CuratedPath` 定位文件；读文件、逐行 `ParseEntryLine`；命中同 `subject+key` 的 active 行则替换该行，否则追加到文件末尾；用 `WriteProfileCAS` 的同一套内容哈希乐观锁（对非 profile 文件同样适用）写回；然后调用 `UpsertEntry` 落索引。

`SyncEntriesFromVault`：遍历五个 profile、`MEMORY.md`、`projects/*/MEMORY.md`；解析出的行按 `content_sha256` 与库内对比，差异即 `UpsertEntry`；库内 active 但文件里找不到的行置 `superseded`。

`RebuildFTS`：清空 `memory_fts` 后从 `memory_entries`（active）、`memory_facts`（`valid_to=0`）、`memory_episodes` 重写，返回行数。

- [ ] **Step 4: 运行测试确认通过**

Run: `LC_ALL=C LANG=C go test ./internal/memory/ -count=1`
Expected: PASS。

- [ ] **Step 5: 提交**

```bash
git add internal/memory/entries.go internal/memory/entries_test.go
git commit -m "feat(memory): add curated entry store with vault sync and FTS rebuild"
```

---

### Task 6: 来源类别与会话类型

**Files:**
- Modify: `internal/memory/provenance.go`
- Test: `internal/memory/provenance_test.go`

**Interfaces:**
- Consumes: 无
- Produces:
  - `type OriginClass string`，常量 `OriginOwner = "owner"`、`OriginAgent = "agent"`、`OriginUntrusted = "untrusted"`、`OriginSystem = "system"`
  - `type SessionKind string`，常量 `SessionInteractive`、`SessionBackground`、`SessionSubagent`、`SessionHeartbeat`、`SessionCron`
  - `func ClassifyOrigin(hint string, tainted, external bool) OriginClass`
  - `func Promotable(o OriginClass, k SessionKind) bool`

- [ ] **Step 1: 写失败测试**

`TestClassifyOrigin`：`external=true`→`untrusted`；`hint="system"`→`system`；`tainted=true`→`untrusted`；`hint="owner"`→`owner`；其余→`agent`；`hint` 为未知字符串时按 `agent`，只有 `tainted` 或 `external` 才降级。
`TestPromotable`：`untrusted` 与 `system` 恒为 false；`heartbeat` 与 `cron` 恒为 false；`owner+interactive`、`agent+background`、`agent+subagent` 为 true。

- [ ] **Step 2: 运行测试确认失败**

Run: `LC_ALL=C LANG=C go test ./internal/memory/ -run 'TestClassifyOrigin|TestPromotable' -v`
Expected: FAIL。

- [ ] **Step 3: 实现**

按上表实现，注释里写明「无法判定时绝不默认成 owner」。

- [ ] **Step 4: 运行测试确认通过**

Run: `LC_ALL=C LANG=C go test ./internal/memory/ -run 'TestClassifyOrigin|TestPromotable' -v`
Expected: PASS。

- [ ] **Step 5: 提交**

```bash
git add internal/memory/provenance.go internal/memory/provenance_test.go
git commit -m "feat(memory): add closed origin classes and session kinds with promotion gate"
```

---

### Task 7: 事件层（来源进 payload、事件进 FTS5 与向量）

**Files:**
- Modify: `internal/memory/longterm.go`（`AppendEvent`、新增 `AppendEventWithOrigin`、`lookupDocContentAndTime`）
- Test: `internal/memory/events_origin_test.go`

**Interfaces:**
- Consumes: `OriginClass` / `SessionKind`（任务 6）、`memory_events` 新列（任务 2）、`memory_fts` 的 `kind` 列（任务 2）
- Produces:
  - `type EventInput struct { Kind, Scope, Subject string; Origin OriginClass; Session SessionKind; Payload map[string]any }`
  - `func (s *LongTermStore) AppendEventWithOrigin(ctx context.Context, in EventInput) (MemoryEvent, error)`
  - `AppendEvent` 保留，内部按 kind 推断来源（`quick_capture` 与 `conversation.turn`→`owner`，其余→`agent`），会话类型一律 `interactive`
  - `SearchHybrid` 的内容回查支持 `kind='event'`

- [ ] **Step 1: 写失败测试**

`TestAppendEventWithOriginIndexesEvent`：写入一条 `subject=user`、`origin=agent` 的事件后，`memory_events.origin_class == 'agent'`、`memory_fts` 有 `kind='event'` 的行、payload JSON 里含 `origin_class`。
`TestVerifyChainAcceptsLegacyAndOriginEvents`：先写两条旧式事件（`AppendEvent`），再写一条 `AppendEventWithOrigin`，`VerifyChain` 返回 3 且无错误。
`TestSearchHybridFindsEventContent`：`SearchHybrid(ctx, "关键词", nil, 5)` 能返回该事件的内容。

- [ ] **Step 2: 运行测试确认失败**

Run: `LC_ALL=C LANG=C go test ./internal/memory/ -run 'TestAppendEventWithOrigin|TestVerifyChainAcceptsLegacy|TestSearchHybridFindsEvent' -v`
Expected: FAIL。

- [ ] **Step 3: 实现**

`AppendEventWithOrigin` 把 `origin_class`、`session_kind`、`subject` 合并进 payload JSON（因此受 `payload_hash` 与哈希链保护），同时写入三列；写 `memory_fts(doc_id=event_id, kind='event', scope, tokens=PreTokenizeFTS(payload))`；S2 时写 `memory_vectors`。`lookupDocContentAndTime` 先按 `memory_fts.kind` 判断文档类型再回查。`VerifyChain` 不改。

- [ ] **Step 4: 运行测试确认通过**

Run: `LC_ALL=C LANG=C go test ./internal/memory/ -count=1`
Expected: PASS。

- [ ] **Step 5: 提交**

```bash
git add internal/memory/longterm.go internal/memory/events_origin_test.go
git commit -m "feat(memory): carry origin in event payload and index events for retrieval"
```

---

### Task 8: 情节层写入与每日笔记渲染

**Files:**
- Create: `internal/memory/episodic.go`
- Modify: `internal/core/prompt.go:719`、`internal/askengine/askengine.go:4728`
- Test: `internal/memory/episodic_test.go`

**Interfaces:**
- Consumes: `AppendEventWithOrigin`（任务 7）、`Vault`
- Produces:
  - `type WorkObservation struct { Project, Text, Kind string; Origin OriginClass; Session SessionKind }`
  - `func (s *LongTermStore) AppendWorkObservation(ctx context.Context, obs WorkObservation) (MemoryEvent, error)`
  - `func (s *LongTermStore) RenderDailyNote(ctx context.Context, v *Vault, day time.Time) (string, error)`（写 `episodes/daily/YYYY-MM-DD.md`）

- [ ] **Step 1: 写失败测试**

`TestAppendWorkObservationRecordsOrigin`：`origin=untrusted` 的观察写入后，事件 `origin_class` 为 `untrusted`，且不在任何策展文件里。
`TestRenderDailyNoteFromEvents`：写入三条当天事件后，`episodes/daily/YYYY-MM-DD.md` 含三行摘要，每行带来源标记。
`TestRenderDailyNoteIsIdempotent`：重复渲染同一天，文件内容不变。

- [ ] **Step 2: 运行测试确认失败**

Run: `LC_ALL=C LANG=C go test ./internal/memory/ -run 'TestAppendWorkObservation|TestRenderDailyNote' -v`
Expected: FAIL。

- [ ] **Step 3: 实现**

`AppendWorkObservation` 调 `AppendEventWithOrigin`，`Kind` 缺省 `work.observation`，`Scope` 取 `project:<name>` 或 `user`。`RenderDailyNote` 读当天事件，按 `seq` 升序渲染成 `- [origin] text` 行，原子写文件。两个旧写入点改成 `AppendWorkObservation`：`core/prompt.go` 的任务状态行用 `Origin: OriginUntrusted`（任务标题是外部文本），`askengine.go` 的观察用 `Origin: OriginAgent`，并在上下文带污点时降级为 `OriginUntrusted`。

- [ ] **Step 4: 运行测试确认通过**

Run: `LC_ALL=C LANG=C go test ./internal/memory/ ./internal/core/ ./internal/askengine/ -count=1`
Expected: PASS。

- [ ] **Step 5: 提交**

```bash
git add internal/memory/episodic.go internal/memory/episodic_test.go internal/core/prompt.go internal/askengine/askengine.go
git commit -m "feat(memory): route work observations through the episodic event log"
```

---

### Task 9: 整合器（替代 Dreamer）

**Files:**
- Create: `internal/memory/consolidate.go`
- Modify: `internal/memory/dream_scheduler.go`（改用 `Consolidator`）
- Modify: `cmd/panda/main.go:645-712`（接线）
- Delete: `internal/memory/dream.go`（`Dreamer`）
- Test: `internal/memory/consolidate_test.go`

**Interfaces:**
- Consumes: `AppendEventWithOrigin`（任务 7）、`Entry` 与 `AppendEntryToVault`（任务 5）、`Promotable`（任务 6）、`signals.go` 里既有的 `scoreCandidate` / `noveltySignal` / `frequencySignal` / `queryDiversitySignal` / `recencySignal` / `consolidationSignal` / `conceptualSignal`、`PromptCompleter`
- Produces:
  - `type Consolidator struct {…}`、`func NewConsolidator(db *sql.DB, vault *Vault, completer PromptCompleter, modelTag string) *Consolidator`
  - `type ConsolidationReport struct { Candidates int; Promoted []string; Rejected map[string]string; Rewritten []string; Appended []string; Themes map[string]int }`
  - `func (c *Consolidator) Sweep(ctx context.Context) (ConsolidationReport, error)`
  - `func NewScheduler(c *Consolidator, diary *DreamDiary, idle func() bool, every time.Duration) *Scheduler`，`Scheduler.OnDream func(ConsolidationReport)`

- [ ] **Step 1: 写失败测试**

`TestConsolidatorPromotesTrustedCandidate`：写入同一文本、来源 `owner`、跨 3 个不同日、出现 3 次的事件，桩 `PromptCompleter` 返回合法重写稿，`Sweep` 后 `profile/USER.md` 出现该条目，`memory_entries` 有对应 active 行，`Rejected` 为空。
`TestConsolidatorRejectsUntrustedStructurally`：同样文本但来源 `untrusted`，`Sweep` 后策展文件无该条目，`Rejected` 里原因是 `untrusted_origin`，且桩 completer 的调用次数为 0。
`TestConsolidatorSkipsHeartbeatSessions`：来源 `agent` 但 `session_kind=heartbeat`，被拒，理由 `session_kind`。
`TestConsolidatorRewriteRespectsCAS`：整合期间外部改写目标文件，`Sweep` 退化为追加（`Appended` 非空、`Rewritten` 为空），外部改动不丢。
`TestConsolidatorFallsBackToAppendOnValidationFailure`：桩返回丢失超过一半既有条目的重写稿，被拒并退化为追加。
`TestConsolidatorWritesPreimageAndDiary`：接受一次重写后 `vault/.dreams/preimages/` 有前像文件，`DREAMS.md` 有本次摘要。
`TestConsolidatorRejectsRecallLoop`：候选文本与本轮被召回过的条目几乎相同（token Jaccard ≥ 0.9），被拒，理由 `recall_loop`。

- [ ] **Step 2: 运行测试确认失败**

Run: `LC_ALL=C LANG=C go test ./internal/memory/ -run TestConsolidator -v`
Expected: FAIL。

- [ ] **Step 3: 实现**

Light：从 `memory_meta` 的 `consolidation_cursor` 之后读事件，按规范化文本去重成候选，候选带来源集合、会话类型集合、出现日集合、次数。REM：按 `dominantTheme` 分组。Deep 门禁一：候选必须 `Promotable`（任一来源不可信或会话类型是 heartbeat/cron 即整体剔除）；与扫描窗口内被召回过的条目（`memory_entries.last_recalled_at` 落在窗口内）做 token Jaccard 比较，`>= 0.9` 即剔除，理由 `recall_loop`；且 `count >= 3`、不同日 `>= 3`、可信候选 `score >= 0.8`。Deep 门禁二：把合格候选按目标文件分组，连同该文件当前内容交给 `completer`，要求返回整份重写稿；结构校验是「解析后 active 条目数不少于原文件的 50%」且「文件字节不超过 `maxCuratedFileBytes`（32 KiB）」；通过则 CAS 写回（冲突即退化追加），失败则退化追加。写入后 `SyncEntriesFromVault` 落索引，前像存 `vault/.dreams/preimages/<basename>.<unix>.md`，摘要追加 `DREAMS.md`。游标更新为本次扫到的最大 `seq`。

- [ ] **Step 4: 切换调度器与接线**

`dream_scheduler.go` 改用 `Consolidator`，`tick` 逻辑不变（空闲、24 小时间隔、pending 回执）。`cmd/panda/main.go` 用 `memory.NewConsolidator(db, vault, completer, modelTag)` 构造，`OnDream` 回调签名改成 `func(memory.ConsolidationReport)`，碰撞窗口接线不变。删除 `dream.go`。

- [ ] **Step 5: 运行测试确认通过**

Run: `LC_ALL=C LANG=C go test ./internal/memory/ ./cmd/panda/ -count=1`
Expected: PASS。

- [ ] **Step 6: 提交**

```bash
git add -A internal/memory cmd/panda/main.go
git commit -m "feat(memory): replace the Hermes dreamer with a gated vault consolidator"
```

---

### Task 10: 检索引擎

**Files:**
- Create: `internal/memory/search.go`
- Modify: `internal/memory/longterm.go`（`SearchHybrid` 改为 `Search` 的薄包装）
- Test: `internal/memory/search_test.go`

**Interfaces:**
- Consumes: `memory_entries` / `memory_facts` / `memory_episodes` / `memory_events` 的 FTS 与向量行、`Embedder`
- Produces:
  - `type SearchOptions struct { Query string; QueryVec []byte; TopK int; Kinds []string; Subjects []string; ProjectKey string; MinScore float64; Now time.Time }`
  - `func (s *LongTermStore) Search(ctx context.Context, opts SearchOptions) ([]SearchHit, error)`
  - `SearchHit` 增加 `Kind`、`Subject`、`Importance`、`AgeDays`、`Rel` 字段
  - `func (s *LongTermStore) EmbedQuery(ctx context.Context, q string) ([]byte, string, error)`（返回向量与 `model_tag`，供一轮内复用）
  - 常量：`semanticWeight = 0.7`、`keywordWeight = 0.3`、`eventHalfLife = 180 * 24 * time.Hour`、`noteHalfLife = 30 * 24 * time.Hour`、`neutralImportance = 5`、`mmrLambda = 0.7`、`ftsCandidateLimit = 200`、`defaultMinScore = 0.35`

- [ ] **Step 1: 写失败测试**

`TestSearchMergesKeywordAndVector`：一条只在向量上相似、另一条只有关键词命中的文档，两者都进 Top-5，且 `Rel` 等于 `0.7*sem + 0.3*kw_scaled`，`kw_scaled` 不超过最强语义得分。
`TestSearchAppliesTieredDecay`：同 `Rel` 的策展条目与 180 天前的事件，策展条目排在前面；360 天前但 `importance=10` 的事件仍能进 Top-5。
`TestSearchMMRDiversifies`：三条几乎相同的条目加一条不同主题的条目，Top-3 里包含那条不同主题的。
`TestSearchFiltersByModelTag`：同一文档有 `model_tag=A` 与 `model_tag=B` 两行向量，查询向量按 A 嵌入时只用 A 的得分。
`TestSearchTwoStageCandidateCap`：插入 1000 条文档，只对 FTS Top-200 候选做向量比较（用计数桩验证比较次数 ≤ 200 + 候选数）。
`TestSearchBumpsRecallCount`：命中条目的 `recall_count` 加一，且 60 秒内重复命中不再加。

- [ ] **Step 2: 运行测试确认失败**

Run: `LC_ALL=C LANG=C go test ./internal/memory/ -run TestSearch -v`
Expected: FAIL。

- [ ] **Step 3: 实现**

关键词路用 `BuildFTSQuery` 的 token；先 `AND` 全部 token，无命中再 `OR`。BM25 得分从 `bm25(memory_fts)` 取。向量路先取 FTS Top-`ftsCandidateLimit` 的 doc_id 集合，再只对这些行做 `CosineInt8`；候选集为空且查询非空时退回全表扫描。合并按设计 §8.2 第 4 条。衰减按 `kind` 分档（`entry` 恒 1；`event` 用 `eventHalfLife`；`episode` 的 `capture` 与 `daily` 用 `noteHalfLife`，`weekly`/`monthly`/`yearly` 恒 1）。`importance` 为 0 时按 `neutralImportance`。MMR 用向量余弦做相似度，缺向量时用 token Jaccard。`MinScore` 作用在 `Rel` 上。命中后按 60 秒节流更新 `recall_count` 与 `last_recalled_at`。

- [ ] **Step 4: 运行测试确认通过**

Run: `LC_ALL=C LANG=C go test ./internal/memory/ -count=1`
Expected: PASS。

- [ ] **Step 5: 提交**

```bash
git add internal/memory/search.go internal/memory/search_test.go internal/memory/longterm.go
git commit -m "feat(memory): add hybrid ranking with tiered decay, importance and MMR"
```

---

### Task 11: 嵌入器（兜底去概念簇、标签不冒名、维度不一致重嵌）

**Files:**
- Modify: `internal/memory/embedder.go`
- Create: `internal/memory/reembed.go`
- Test: `internal/memory/embedder_test.go`、`internal/memory/reembed_test.go`

**Interfaces:**
- Consumes: `Embedder`、`memory_vectors`
- Produces:
  - `LocalSemanticEmbedder.ModelTag()` 返回 `local-ngram-int8-v1-256`（不再叫 semantic）
  - `LocalHTTPEmbedder.ModelTag()` 返回当前实际使用的嵌入器标签：端点成功为 `local-http:<model>`，回退为兜底标签
  - `func (s *LongTermStore) QueueReembed(ctx context.Context, docID, currentTag string, currentDims int) error`
  - `func (s *LongTermStore) ReembedPending(ctx context.Context, limit int) (int, error)`

- [ ] **Step 1: 写失败测试**

`TestFallbackEmbedderHasNoConceptClusters`：`embedder.go` 源文件里不出现 `semanticConceptClusters`（用 `os.ReadFile` 读源文件断言）。
`TestHTTPEmbedderFallbackUsesOwnModelTag`：端点不可达时 `EmbedInt8` 返回 256 维向量，`ModelTag()` 是兜底标签而不是 `local-http:…`。
`TestReembedQueuedOnDimMismatch`：库里有一行 `model_tag=local-http:x`、`dims=768`，当前嵌入器是 256 维兜底，`QueueReembed` 之后 `ReembedPending` 把它换成兜底标签与 256 维。
`TestSearchNeverComparesAcrossDims`：256 维查询向量与 768 维文档向量不产生得分。

- [ ] **Step 2: 运行测试确认失败**

Run: `LC_ALL=C LANG=C go test ./internal/memory/ -run 'TestFallbackEmbedder|TestHTTPEmbedderFallback|TestReembed|TestSearchNeverCompares' -v`
Expected: FAIL。

- [ ] **Step 3: 实现**

删除 `semanticConceptClusters` 及其投影逻辑，兜底嵌入器只保留 n-gram 哈希投影。`LocalHTTPEmbedder` 记录最近一次实际使用的嵌入器，`ModelTag()` 据此返回。`QueueReembed` 写 `memory_meta` 里的待重嵌列表（或直接在 `memory_vectors` 上按标签与维度筛选）；`ReembedPending` 逐条重新嵌入并更新标签与维度。`Search` 比较向量前先比对 `model_tag` 与 `dims`。

- [ ] **Step 4: 运行测试确认通过**

Run: `LC_ALL=C LANG=C go test ./internal/memory/ -count=1`
Expected: PASS。

- [ ] **Step 5: 提交**

```bash
git add internal/memory/embedder.go internal/memory/embedder_test.go internal/memory/reembed.go internal/memory/reembed_test.go
git commit -m "fix(memory): drop hand-written concept clusters and re-embed on dimension mismatch"
```

---

### Task 12: 启动注入与触发词注入

**Files:**
- Create: `internal/memory/bootstrap.go`、`internal/memory/triggers.go`
- Modify: `internal/askengine/cognitive_v020.go:79-191`（`enrichCognitiveMemory`）
- Test: `internal/memory/bootstrap_test.go`、`internal/memory/triggers_test.go`

**Interfaces:**
- Consumes: `ListEntries`（任务 5）、`Search`（任务 10）
- Produces:
  - `func BuildBootstrap(ctx context.Context, s *LongTermStore, projectKey string, now time.Time) (string, error)`（返回带数据围栏的策展层块）
  - `func (s *LongTermStore) MatchTriggers(ctx context.Context, message string, queryVec []byte, now time.Time) ([]Entry, error)`
  - 常量：`triggerMinScore = 0.65`、`triggerMaxPerTurn = 3`、`bootstrapUserBytes = 2400`、`bootstrapSelfBytes = 1800`、`bootstrapWorldBytes = 1800`、`bootstrapProjectBytes = 1200`

- [ ] **Step 1: 写失败测试**

`TestBootstrapInjectionBySubject`：`user` 指令全部注入；`self`、`world` 超出字节预算时按 `importance` 降序截断；`project:other` 的条目在 `projectKey=demo` 时不注入。
`TestBootstrapNeverInjectsEpisodic`：事件与每日笔记不出现在启动块里。
`TestTriggerInjectionThresholdAndCap`：三条触发词强命中（得分 ≥ 0.65）与两条弱命中（< 0.65），只注入前三条强命中。
`TestTriggerInjectionSkipsSuperseded`：被取代的条目不参与触发。
`TestTriggerMatchingHandlesCJKAndLatin`：`trigger:比赛` 在消息「今天比赛报名」里命中；`trigger:gateway` 在「gateway setup」里命中，在「gateways」里不命中。

- [ ] **Step 2: 运行测试确认失败**

Run: `LC_ALL=C LANG=C go test ./internal/memory/ -run 'TestBootstrap|TestTrigger' -v`
Expected: FAIL。

- [ ] **Step 3: 实现**

`BuildBootstrap` 按主体分组，取 active 条目，`user` 全量、`self`/`world`/`project` 按 `importance` 降序截到字节预算，整体包进 `<memory_data>` 围栏（复用 `fenceMemoryData`）。`MatchTriggers`：对每条 active 条目的触发词算词法分（含 CJK 的词在消息任意位置命中，拉丁词按整词命中，单字符忽略）与向量分（条目触发词向量存在 `memory_vectors`，doc_id 为 `trig:<entry_id>`），取两者较大值，`>= triggerMinScore` 且按得分降序取前 `triggerMaxPerTurn` 条。`enrichCognitiveMemory` 用 `BuildBootstrap` 替换 Hermes 注入，用 `MatchTriggers` 替换「只按 prompt 检索 top-5」的单一路径，两处共用同一查询向量。

- [ ] **Step 4: 运行测试确认通过**

Run: `LC_ALL=C LANG=C go test ./internal/memory/ ./internal/askengine/ -count=1`
Expected: PASS。

- [ ] **Step 5: 提交**

```bash
git add internal/memory/bootstrap.go internal/memory/triggers.go internal/memory/bootstrap_test.go internal/memory/triggers_test.go internal/askengine/cognitive_v020.go
git commit -m "feat(memory): inject curated tiers by subject and add trigger injection"
```

---

### Task 13: 去掉硬匹配

**Files:**
- Modify: `internal/intent/intent.go`（`MatchOpportunity`）
- Modify: `internal/askengine/cognitive_v020.go`（`distillOwnerTurn`、`distillOwnerTurnSemantic`）
- Modify: `internal/memory/facts.go`（`ClassifyFact` 降级为校验器）
- Modify: `internal/proactive/sensory_runner.go:324`（改用混合匹配）
- Test: `internal/intent/intent_match_test.go`、`internal/askengine/no_hard_match_test.go`、`internal/memory/facts_test.go`

**Interfaces:**
- Consumes: `Search`（任务 10）、`AppendEventWithOrigin`（任务 7）、`PromptCompleter`
- Produces:
  - `func (s *Store) MatchOpportunityHybrid(ctx context.Context, lt *memory.LongTermStore, text string, now time.Time) ([]Intent, []float64, error)`
  - `func (s *Store) IndexForRetrieval(ctx context.Context, lt *memory.LongTermStore, it Intent) error`（把标题、北极星、机会特征、完成判据写进 FTS 与向量，doc_id 为 `intent:<id>`）
  - 语义蒸馏输出 schema 增加 `personality`（`directness`/`warmth`/`humor`/`taste_strictness`/`proactive_freq` 的增量）、`missed_opportunity`、`cancel_commitment`
  - `ClassifyFact` 保留，新增 `classifier` 字段由调用方写入条目来源（`model` 或 `legacy_regex`）

- [ ] **Step 1: 写失败测试**

`TestIntentMatchHybridFindsParaphrase`：意图的机会特征是「比赛」，信号文本是「赛区报名开始了」，混合检索能召回（`strings.Contains` 做不到）；`MatchOpportunity` 的旧行为在同输入下返回空。
`TestCognitiveV020HasNoKeywordCueTables`：读 `cognitive_v020.go` 源文件，断言不出现 `containsAnyCue(`。
`TestDistillOwnerTurnWithoutModelOnlyAppendsEvent`：没有配置 completer 时，`distillOwnerTurn` 只写事件，不写任何条目、不动人格滑杆、不写承诺草稿。
`TestDistillOwnerTurnTaintedWritesNothingCurated`：prompt 含 `<untrusted_external_data` 时，策展层没有任何写入。
`TestSemanticDistillerAppliesPersonalityAndMissedOpportunity`：桩 completer 返回带 `personality` 与 `missed_opportunity` 的 JSON，人格滑杆与漏报记录按输出更新。
`TestClassifyFactIsValidatorOnly`：`ClassifyFact("今天天气不错", "preference", "preference.weather")` 仍返回错误（临时内容），而模型给出的 `category`/`key` 合法时通过。

- [ ] **Step 2: 运行测试确认失败**

Run: `LC_ALL=C LANG=C go test ./internal/intent/ ./internal/askengine/ ./internal/memory/ -run 'TestIntentMatchHybrid|TestCognitiveV020HasNo|TestDistillOwnerTurn|TestSemanticDistiller|TestClassifyFactIsValidator' -v`
Expected: FAIL。

- [ ] **Step 3: 实现**

`MatchOpportunityHybrid` 用 `lt.Search` 在 `kind='intent'` 的文档上检索，`MinScore` 用 `defaultMinScore`，返回意图与得分；`MatchOpportunity` 保留但标注为兼容接口，`sensory_runner.go` 与 `enrichCognitiveMemory` 改用混合版。`distillOwnerTurn` 删掉全部 `containsAnyCue` 分支，只保留 S0 与围栏检查和事件追加；人格滑杆、漏报、情绪、领域熟悉度、偏好张力、承诺、取消爽约全部改由 `distillOwnerTurnSemantic` 的输出驱动，schema 按上面新增字段扩展。`ClassifyFact` 不再被当作分类器调用；无模型时的降级分类由调用方显式标注 `classifier: legacy_regex`。

安全门禁里的关键词表不在本任务范围内：`runtime_guard_v020.go` 的 `toolCallIntroducesTaint` 与 `checkTaskSpecTaintGuard` 是污染与 L3 门禁，属于设计 §8.4 说的「规则只做校验与门禁」，保持不动。

- [ ] **Step 4: 运行测试确认通过**

Run: `LC_ALL=C LANG=C go test ./internal/intent/ ./internal/askengine/ ./internal/memory/ ./internal/proactive/ -count=1`
Expected: PASS。

- [ ] **Step 5: 提交**

```bash
git add internal/intent/intent.go internal/intent/intent_match_test.go internal/askengine/cognitive_v020.go internal/askengine/no_hard_match_test.go internal/memory/facts.go internal/memory/facts_test.go
git commit -m "refactor(memory): replace keyword matching with hybrid retrieval and model extraction"
```

---

### Task 14: 真删除级联到条目，导出导入带事件与旁证

**Files:**
- Modify: `internal/memory/longterm.go`（`ForgetEventCascade`、`ExportJSON`、`ImportJSON`）
- Modify: `cmd/panda/memory_longterm_cmd.go`（`ImportJSON` 签名变化的调用方）
- Test: `internal/memory/deletion_cascade_test.go`、`internal/memory/export_import_test.go`

**Interfaces:**
- Consumes: `memory_entries.source_ids`（任务 2、5）、`memory_import_lineage`（任务 2）、`AppendEventWithOrigin`（任务 7）
- Produces:
  - `DeletionReceipt.DeletedEntries int`
  - `ExportBundle` 的 `Version` 改为 `openpanda-memory/v0.3.0`，新增 `Lineage []ImportLineage`
  - `func (s *LongTermStore) ImportJSON(ctx context.Context, r io.Reader) (ImportReport, error)`（`ImportReport` 含 `Events`、`Entries`、`Episodes` 三个计数；旧的三返回值签名废弃）

- [ ] **Step 1: 写失败测试**

`TestForgetEventCascadesToEntries`：由事件 E 派生一条条目（`source_ids` 含 E），删除 E 后条目消失，`DeletionReceipt.DeletedEntries == 1`。
`TestForgetEventRebuildsFractalPeriods`：删除当天事件后，对应 daily 摘要被重建且不含该事件。
`TestExportImportRoundTripWithEvents`：导出后导入到新库，事件、条目、情节数量一致，新库 `VerifyChain` 通过。
`TestImportDoesNotCarryHMACKey`：导出包里不出现 `device_hmac_secret`，导入后 `memory_meta` 里的密钥是导入端自己生成的。
`TestImportRecordsLineage`：导入的事件在 `memory_import_lineage` 里有原始链哈希。

- [ ] **Step 2: 运行测试确认失败**

Run: `LC_ALL=C LANG=C go test ./internal/memory/ -run 'TestForgetEventCascades|TestForgetEventRebuilds|TestExportImportRoundTrip|TestImportDoesNotCarry|TestImportRecordsLineage' -v`
Expected: FAIL。

- [ ] **Step 3: 实现**

`ForgetEventCascade` 增加按 `source_ids LIKE %eventID%` 删除 `memory_entries` 及其 FTS 与向量行，计入回执。`ExportJSON` 导出事件（含新列）、条目、情节、旁证表，不导出 `memory_meta`。`ImportJSON` 按 `event_id` 去重后用 `AppendEventWithOrigin`（`origin` 取原值，`session` 取 `imported`）重新链接进本地链，并把原始 `chain_hash` 与 `payload_hash` 写进 `memory_import_lineage`。

- [ ] **Step 4: 运行测试确认通过**

Run: `LC_ALL=C LANG=C go test ./internal/memory/ -count=1`
Expected: PASS。

- [ ] **Step 5: 提交**

```bash
git add internal/memory/longterm.go internal/memory/deletion_cascade_test.go internal/memory/export_import_test.go
git commit -m "fix(memory): cascade true deletion to entries and restore events on import"
```

---

### Task 15: 任务后蒸馏改为有界经验提取

**Files:**
- Modify: `internal/core/prompt.go:722-731`
- Modify: `internal/commander/brief_compiler.go`（`DistillPostTask`）
- Test: `internal/core/post_task_distill_test.go`

**Interfaces:**
- Consumes: `Entry`（任务 3）、`AppendEntryToVault`（任务 5）、`PromptCompleter`
- Produces:
  - `func (c *BriefCompiler) DistillPostTaskLesson(ctx context.Context, projectName, taskTitle, outcome string, evidence []string, lesson string) (memory.Entry, error)`
  - 旧 `DistillPostTask` 保留为兼容接口，不再被生产调用

- [ ] **Step 1: 写失败测试**

`TestPostTaskDistillationWritesLessonNotStatusLine`：任务「修构建」成功且 lesson 为「先跑 make gate 再动依赖」，写入的条目内容是 lesson，不是 i18n 状态行，subject 为 `project:<name>`。
`TestPostTaskDistillationSkipsEmptyLesson`：lesson 为空时不写任何条目。
`TestPostTaskDistillationStaysInsideProject`：写入后 `ListEntries` 在 `Subjects=["user"]` 下看不到它。

- [ ] **Step 2: 运行测试确认失败**

Run: `LC_ALL=C LANG=C go test ./internal/core/ -run TestPostTaskDistillation -v`
Expected: FAIL。

- [ ] **Step 3: 实现**

`core/prompt.go` 在任务结算时不再把状态行当 lesson；改为把任务标题、结果与已有证据交给有界提取（配置了 completer 时用一次轻量调用产出 lesson，否则跳过），再调 `DistillPostTaskLesson` 写 `project:<name>` 条目，带 `source_ids` 指向任务事件。

- [ ] **Step 4: 运行测试确认通过**

Run: `LC_ALL=C LANG=C go test ./internal/core/ ./internal/commander/ -count=1`
Expected: PASS。

- [ ] **Step 5: 提交**

```bash
git add internal/core/prompt.go internal/core/post_task_distill_test.go internal/commander/brief_compiler.go
git commit -m "fix(memory): distill real post-task lessons instead of status lines"
```

---

### Task 16: 记忆工具、Brief 编译与 Hermes 迁移

**Files:**
- Modify: `internal/memory/tools.go`（`memory_add` / `memory_replace` / `memory_remove`）
- Modify: `internal/commander/brief_compiler.go`（`CompileWithAudit`）
- Modify: `internal/core/core.go:746`、`internal/proxy/alter_ego.go:66`（改用带 taskID 的编译）
- Modify: `internal/memory/injector.go`（移除 Hermes 注入路径）
- Create: `internal/memory/hermes_migrate.go`
- Test: `internal/memory/tools_entries_test.go`、`internal/commander/brief_compiler_test.go`、`internal/memory/hermes_migrate_test.go`

**Interfaces:**
- Consumes: `Entry` 与 `AppendEntryToVault`（任务 5）、`Search`（任务 10）、`AppendWorkObservation`（任务 8）、`Hermes`
- Produces:
  - `memory_add` 的参数新增 `user_requested`（bool）；为 true 时写策展条目并置 `Asserted=true`；否则写 `origin=agent` 的情节事件
  - `func (c *BriefCompiler) CompileWithAudit(ctx context.Context, taskID, projectName, taskText string) (string, []string, error)`
  - `func MigrateHermesToVault(ctx context.Context, s *LongTermStore, v *Vault, hermesDir string) (int, error)`
  - `Injector.Conversation` 保留为兼容接口，生产不再调用

- [ ] **Step 1: 写失败测试**

`TestMemoryAddUserRequestedWritesCurated`：`memory_add` 带 `user_requested=true` 时，`memory_entries` 出现 `Asserted=true`、`OriginClass=owner` 的条目，Vault 对应文件有该行。
`TestMemoryAddWithoutUserRequestWritesEpisodic`：不带该参数时，策展层无写入，`memory_events` 有一条 `origin=agent` 的事件。
`TestMemoryAddTaintedCannotWriteCurated`：上下文带污点时，即使 `user_requested=true` 也只写情节事件。
`TestBriefCompilerSelectsByRelevance`：24 条 shareable 事实里只有 3 条与任务文本相关，brief 只含这 3 条。
`TestBriefAuditRecordsTaskID`：`CompileWithAudit(ctx, "task-1", "demo", "…")` 后 `brief_applied_prefs` 有一行且 `task_id == "task-1"`。
`TestBriefCompilerKeepsIsolationWall`：`project:other` 的条目不进 `projectName=demo` 的 brief。
`TestMigrateHermesToVaultMovesEntries`：Hermes 的 `USER.md` 有三条事实，迁移后 `profile/USER.md` 有对应三行且 `memory_entries` 有三行；再跑一次不重复。
`TestInjectorNoLongerReadsHermes`：生产接线里 `enrichCognitiveMemory` 的基础块不含 Hermes 内容。

- [ ] **Step 2: 运行测试确认失败**

Run: `LC_ALL=C LANG=C go test ./internal/memory/ ./internal/commander/ -run 'TestMemoryAdd|TestBriefCompiler|TestBriefAudit|TestMigrateHermes|TestInjectorNoLonger' -v`
Expected: FAIL。

- [ ] **Step 3: 实现**

`tools.go`：`memory_add` 按 `user_requested` 与上下文污点分流；`memory_replace` 与 `memory_remove` 作用在条目层（取代与删除条目，同步 Vault 文件）。`CompileWithAudit` 用 `Search` 在 `kind='entry'`、`Subjects=["world", "project:<name>"]`、带 `Shareable` 过滤的范围内按任务文本取 Top-12，再按 `maxBriefChars` 截断；`core.go` 与 `alter_ego.go` 两处构造点都传 taskID 与任务文本。`MigrateHermesToVault` 读 Hermes 的 `USER.md`、`MEMORY.md`、`topics/*.md`，能通过 `ClassifyFact` 的条目按主体写进 `profile/USER.md` 或 `MEMORY.md`（`OriginClass=owner`、`Asserted=false`），并把无法分类的行原样追加到 `MEMORY.md` 末尾的「未分类」段。`injector.go` 的 `Conversation` 不再被 `askengine` 调用。

- [ ] **Step 4: 运行测试确认通过**

Run: `LC_ALL=C LANG=C go test ./internal/memory/ ./internal/commander/ ./internal/core/ ./internal/proxy/ ./internal/askengine/ -count=1`
Expected: PASS。

- [ ] **Step 5: 提交**

```bash
git add internal/memory/tools.go internal/memory/injector.go internal/memory/hermes_migrate.go internal/memory/tools_entries_test.go internal/memory/hermes_migrate_test.go internal/commander/brief_compiler.go internal/commander/brief_compiler_test.go internal/core/core.go internal/proxy/alter_ego.go
git commit -m "feat(memory): move memory tools and brief compilation onto the entry layer"
```

---

### Task 17: 未解决清单的四个写入来源

**Files:**
- Create: `internal/memory/unresolved_sources.go`
- Modify: `internal/core/prompt.go`（任务失败）、`internal/askengine/cognitive_v020.go`（用户纠正）、`internal/memory/consolidate.go`（矛盾与反复主题）
- Test: `internal/memory/unresolved_sources_test.go`

**Interfaces:**
- Consumes: `UnresolvedStore.Add(question, source string) (UnresolvedItem, error)`
- Produces:
  - `func AddFromFailedTask(ctx context.Context, s *UnresolvedStore, title, failure string) error`
  - `func AddFromUserCorrection(ctx context.Context, s *UnresolvedStore, correction string) error`
  - `func AddFromContradiction(ctx context.Context, s *UnresolvedStore, a, b string) error`
  - `func AddFromRecurringTheme(ctx context.Context, s *UnresolvedStore, theme string, count int) error`
  - 去重键：规范化文本的 SHA-256 前 16 位；同一键 7 天内不重复写

- [ ] **Step 1: 写失败测试**

`TestUnresolvedSources`：四个来源各写一条，`ListActive(0)` 返回四条；同一来源重复调用两次仍是一条；不同来源的同文本算两条。
`TestUnresolvedFromFailedTaskIsRedacted`：标题含 S0 形态的密钥时，条目内容里没有该密钥。

- [ ] **Step 2: 运行测试确认失败**

Run: `LC_ALL=C LANG=C go test ./internal/memory/ -run TestUnresolved -v`
Expected: FAIL。

- [ ] **Step 3: 实现**

四个函数都先 `security.Redact`，再按去重键查 `UnresolvedStore.ListActive`，命中且未过期就跳过。接线：任务失败时 `AddFromFailedTask`；语义蒸馏输出 `corrections` 字段时 `AddFromUserCorrection`；整合器发现同 `key` 同日不同值时 `AddFromContradiction`；REM 主题计数 ≥ 3 时 `AddFromRecurringTheme`。

- [ ] **Step 4: 运行测试确认通过**

Run: `LC_ALL=C LANG=C go test ./internal/memory/ ./internal/core/ ./internal/askengine/ -count=1`
Expected: PASS。

- [ ] **Step 5: 提交**

```bash
git add internal/memory/unresolved_sources.go internal/memory/unresolved_sources_test.go internal/core/prompt.go internal/askengine/cognitive_v020.go internal/memory/consolidate.go
git commit -m "feat(memory): populate the unresolved list from failures, corrections and themes"
```

---

### Task 18: 记忆评测套件

**Files:**
- Create: `internal/eval/memory_provenance_test.go`、`internal/eval/memory_retrieval_test.go`、`internal/eval/memory_lifecycle_test.go`
- Modify: `cmd/panda-bench10y/main.go`（向量改用真实嵌入器或确定性假嵌入器）

**Interfaces:**
- Consumes: 任务 5–17 的全部公开接口
- Produces: `make eval-assistant` 覆盖来源门禁、检索算法、删除级联、导出往返、无硬匹配

- [ ] **Step 1: 写测试**

`TestProvenanceGateZeroUntrustedPromotions`：构造 200 条混合来源的事件跑 `Consolidator.Sweep`，断言 `untrusted` 与 `system` 来源的晋升数为 0，`heartbeat`/`cron` 为 0。
`TestRetrievalAlgorithmWithDeterministicEmbedder`：用确定性假嵌入器（对同义词表做固定投影）验证合并、分档衰减、重要度、MMR、`model_tag` 过滤，不依赖任何端点。
`TestTenYearRetrievalWithRealEmbedder`：读 `OPENPANDA_EVAL_EMBED_ENDPOINT`；未设置时 `t.Skip`。设置后用真实嵌入器跑 10 年合成库（含近义、被覆盖、中英同义样本），断言 Top-5 ≥ 90%、时间感知 ≥ 85%，且基准区分度检查通过（满分即判无效）。
`TestNoHardMatchParaphrase`：同一组意图与事实，用原句与改写句分别检索，命中集合一致。
`TestDeletionCascadeEval` 与 `TestExportRoundTripEval`：把任务 14 的断言搬到 `internal/eval`，作为独立门禁。

- [ ] **Step 2: 运行测试**

Run: `LC_ALL=C LANG=C go test ./internal/eval/ -count=1 -v`
Expected: 除 `TestTenYearRetrievalWithRealEmbedder` 外的用例 PASS；该用例 SKIP（未设端点）。

- [ ] **Step 3: 改基准程序**

`cmd/panda-bench10y/main.go` 的 `fillRandomInt8` 换成可切换的嵌入器：默认用 `memory.NewLocalHTTPEmbedder`（端点来自 `OPENPANDA_EVAL_EMBED_ENDPOINT`），未设置时用 `memory.NewLocalSemanticEmbedder`。输出里同时打印 `model_tag`。

- [ ] **Step 4: 运行全量门禁**

Run: `LC_ALL=C LANG=C go test ./... -count=1 2>&1 | grep -E "^(FAIL|--- FAIL)"; gofmt -l ./cmd ./internal ./webui; go vet ./...; $(go env GOPATH)/bin/staticcheck ./...`
Expected: 三条检查无输出；`FAIL` 行为空。

- [ ] **Step 5: 提交**

```bash
git add internal/eval cmd/panda-bench10y
git commit -m "test(eval): add memory provenance, retrieval and lifecycle gates"
```

---

## 自检记录

- 设计 §5–§8 的每一条都有对应任务：分层（3、4、5）、来源（6、7、8）、整合（9）、检索（10、11、12）、去硬匹配（13）、记忆工具与 brief（16）、缺陷 1–10 与 15（1、7、8、9、13、14、15、16、17）、评测（18）。
- 设计 §6.2 的召回回环防护在任务 9 的门禁一里；§6.3 的五通道处置在任务 13 与任务 16。
- 设计 §9–§11（自主工作、同步、分发）在计划 2–4；深度回忆升级车道在计划 3。
- 任务 11 与任务 10 都涉及 `model_tag` 过滤，实现时以任务 10 的 `Search` 为准，任务 11 只改嵌入器与重嵌队列。
- 任务 13 的 `MatchOpportunityHybrid` 会改变 `sensory_runner.go` 的行为，测试在任务 13 内覆盖；计划 2 的规划器直接复用它。
- 任务 16 依赖任务 5、8、10，必须在任务 18（评测）之前完成。
