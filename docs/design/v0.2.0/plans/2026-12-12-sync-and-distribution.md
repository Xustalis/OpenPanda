# 多节点捕获与分发 Implementation Plan（计划 4 / 4）

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** 让每个节点都能写自己的情节记忆并汇入主脑，副本对策展层只读；同时把桌面分发做成签名公证的 `.dmg` 与签名安装器，并把文档与版本说明同步到实际能力。

**Architecture:** 保留单写手租约。情节层（事件）走 outbox 推送合并，本机未 flush 的内容可读；策展层（Vault 文件）只由主脑写，副本靠既有文件复制同步。桌面端用一个极薄的 `.app` 壳复用同一二进制。

**Tech Stack:** Go 1.26 零 CGO、既有 `internal/memory/replication.go` 与 `internal/core/brain_lease.go`、`codesign` / `notarytool`、Inno Setup、`signtool`。

**Spec:** [`docs/design/v0.2.0/memory-and-autonomy-redesign.md`](../memory-and-autonomy-redesign.md) §10–§11

## Global Constraints

见 [`2026-12-12-README.md`](2026-12-12-README.md)。本计划额外固定：

- 依赖计划 1 的任务 7（事件层）、任务 14（导出导入）。
- 本轮不改事件日志的哈希链拓扑：保留单写手，每节点独立链是后续独立工程。
- 签名与公证凭据只从环境变量读取（`OPENPANDA_CODESIGN_IDENTITY`、`OPENPANDA_NOTARY_PROFILE`、`OPENPANDA_WIN_CERT_PFX`），缺失时跳过并打印明确说明，不把凭据写进仓库。
- `.app` 壳不含 Go 代码，主模块保持零 CGO。

---

### Task 1: outbox 覆盖全部情节写入，本机读己之写

**Files:**
- Modify: `internal/memory/replication.go`（outbox 读写与 `ApplyOutboxOnPrimary`）
- Modify: `internal/memory/episodic.go`（`AppendWorkObservation` 在非主脑时入 outbox）
- Modify: `internal/memory/search.go`（`SearchOptions.IncludeOutbox`）
- Modify: `internal/core/memsync.go`、`cmd/panda/main.go`（把主脑判定函数注入 store）
- Test: `internal/memory/outbox_events_test.go`

**Interfaces:**
- Consumes: `EventInput` 与 `AppendEventWithOrigin`（计划 1 任务 7）、`core.BrainLeaseManager.Status`
- Produces:
  - `func (s *LongTermStore) SetPrimaryFunc(f func() bool)`
  - `func (s *LongTermStore) EnqueueOutboxEvent(ctx context.Context, idempotencyKey string, in EventInput) error`
  - outbox `kind` 增加 `event`
  - `SearchOptions.IncludeOutbox bool`（为 true 时把本机未 flush 的 outbox 事件并入候选）
  - `var ErrNotPrimaryBrain = errors.New("memory: node is a read-only replica")`

- [ ] **Step 1: 写失败测试**

`TestOutboxEventVisibleLocallyBeforeFlush`：把 `SetPrimaryFunc` 设为恒 false，写一条事件，`Search` 带 `IncludeOutbox=true` 能找到它，`memory_events` 里没有它。
`TestOutboxEventAppliedOnPrimaryOnce`：把 outbox 内容交给 `ApplyOutboxOnPrimary` 两次，主库 `memory_events` 只有一条，`VerifyChain` 通过。
`TestOutboxEventKeepsOrigin`：outbox 事件的 `origin_class` 与 `session_kind` 在主库与本机一致。
`TestPrimaryWritesEventsDirectly`：`SetPrimaryFunc` 为 true 时事件直接进 `memory_events`，outbox 为空。

- [ ] **Step 2: 运行测试确认失败**

Run: `LC_ALL=C LANG=C go test ./internal/memory/ -run TestOutbox -v`
Expected: FAIL。

- [ ] **Step 3: 实现**

outbox 表沿用既有结构，`kind='event'` 的行把 `EventInput` 序列化进 payload 字段。`ApplyOutboxOnPrimary` 对 `event` 行调用 `AppendEventWithOrigin`，幂等键用 `event_id`。`Search` 在 `IncludeOutbox` 为 true 时把 outbox 里的事件按 `kind='event'` 追加进候选并参与排序（向量用本机现算，不入库）。`core` 在租约循环的 `OnRoleChange` 里更新 store 的主脑判定函数。

- [ ] **Step 4: 运行测试确认通过**

Run: `LC_ALL=C LANG=C go test ./internal/memory/ ./internal/core/ ./cmd/panda/ -count=1`
Expected: PASS。

- [ ] **Step 5: 提交**

```bash
git add internal/memory/replication.go internal/memory/episodic.go internal/memory/search.go internal/memory/outbox_events_test.go internal/core/memsync.go cmd/panda/main.go
git commit -m "feat(memory): queue replica episodic writes in the outbox with local read-your-writes"
```

---

### Task 2: 副本对策展层只读

**Files:**
- Modify: `internal/memory/entries.go`（`AppendEntryToVault`）
- Modify: `internal/memory/consolidate.go`（`Sweep`）
- Modify: `internal/memory/vault_replication.go`（冲突副本只在主脑产生）
- Test: `internal/memory/replica_readonly_test.go`

**Interfaces:**
- Consumes: `SetPrimaryFunc`（任务 1）
- Produces: 非主脑节点调用 `AppendEntryToVault` 或 `Consolidator.Sweep` 返回 `ErrNotPrimaryBrain`；副本上的整合器直接返回空报告与该错误，不调用模型

- [ ] **Step 1: 写失败测试**

`TestReplicaCannotWriteCurated`：`SetPrimaryFunc(false)` 后 `AppendEntryToVault` 返回 `ErrNotPrimaryBrain`，文件未变。
`TestReplicaConsolidatorIsNoop`：`SetPrimaryFunc(false)` 后 `Sweep` 返回 `ErrNotPrimaryBrain`，completer 调用次数为 0。
`TestReplicaVaultSyncDoesNotCreateConflicts`：副本拉到主脑的新版文件后覆盖本地旧版，不产生 `.conflict-sync-*` 文件。

- [ ] **Step 2: 运行测试确认失败**

Run: `LC_ALL=C LANG=C go test ./internal/memory/ -run TestReplica -v`
Expected: FAIL。

- [ ] **Step 3: 实现**

在两处入口检查主脑判定；`vault_replication.go` 的冲突分支在非主脑时不写冲突副本，直接采用远端版本。

- [ ] **Step 4: 运行测试确认通过**

Run: `LC_ALL=C LANG=C go test ./internal/memory/ ./internal/core/ -count=1`
Expected: PASS。

- [ ] **Step 5: 提交**

```bash
git add internal/memory/entries.go internal/memory/consolidate.go internal/memory/vault_replication.go internal/memory/replica_readonly_test.go
git commit -m "feat(memory): keep curated writes on the primary brain only"
```

---

### Task 3: macOS `.app` 壳、签名、公证与 `.dmg`

**Files:**
- Create: `desktop/macos/Info.plist`
- Create: `scripts/build-macos-app.sh`
- Create: `scripts/check-macos-app.sh`
- Modify: `Makefile`（新增 `package-macos-app`、`notarize-macos`）
- Modify: `.github/workflows/release.yml`（在 macOS runner 上调用 `make package-macos-app` 并上传 `.dmg`）

**Interfaces:**
- Consumes: `make build` 产出的 `bin/panda`
- Produces: `dist/OpenPanda.app` 与 `dist/panda-<version>-darwin-<arch>.dmg`；`make package-macos-app` 与 `make notarize-macos` 两个目标

- [ ] **Step 1: 写检查脚本（先失败）**

`scripts/check-macos-app.sh <app路径>` 断言：`Contents/Info.plist` 存在且含 `CFBundleIdentifier=com.openpanda.node`、`LSUIElement=true`、`CFBundleExecutable=panda`；`Contents/MacOS/panda` 存在且可执行；`codesign -dv` 能读到签名（或带 `--allow-unsigned` 时跳过并打印说明）。先对 `dist/` 里不存在的 `.app` 运行，预期非零退出。

- [ ] **Step 2: 写构建脚本**

`scripts/build-macos-app.sh`：建 `OpenPanda.app/Contents/{MacOS,Resources}`，拷入 `bin/panda` 与 `drivers/`、`adapters/`、`extensions/`，写入 `Info.plist`（`LSUIElement=true` 让托盘不占 Dock）。有 `OPENPANDA_CODESIGN_IDENTITY` 时执行 `codesign --force --options runtime --sign "$OPENPANDA_CODESIGN_IDENTITY"`；没有时 ad-hoc 签名并打印「未配置签名身份，产物不能分发」。最后 `hdiutil create` 打 `.dmg`。

- [ ] **Step 3: 运行构建与检查**

Run: `make build && bash scripts/build-macos-app.sh && bash scripts/check-macos-app.sh dist/OpenPanda.app --allow-unsigned`
Expected: 构建成功；检查脚本输出全部断言通过。

- [ ] **Step 4: 加 Makefile 目标与 workflow**

`package-macos-app: build` 调构建脚本；`notarize-macos: package-macos-app` 在有 `OPENPANDA_NOTARY_PROFILE` 时执行 `xcrun notarytool submit --wait` 与 `xcrun stapler staple`，否则打印跳过原因。`release.yml` 的 macOS 步骤调用 `make package-macos-app` 并把 `.dmg` 加进上传列表。

- [ ] **Step 5: 提交**

```bash
git add desktop/macos/Info.plist scripts/build-macos-app.sh scripts/check-macos-app.sh Makefile .github/workflows/release.yml
git commit -m "feat(release): package a signed macOS app bundle and dmg"
```

---

### Task 4: Windows 签名安装器

**Files:**
- Create: `deploy/windows/openpanda.iss`
- Create: `scripts/build-windows-installer.ps1`
- Create: `scripts/sign-windows.ps1`
- Modify: `Makefile`（新增 `package-windows-installer`）
- Modify: `.github/workflows/release.yml`（新增 `windows-installer` job）

**Interfaces:**
- Consumes: `dist/panda-<version>-windows-amd64.exe`
- Produces: `dist/panda-<version>-windows-amd64-setup.exe`；`make package-windows-installer` 目标（在 Windows 上运行）

- [ ] **Step 1: 写 Inno Setup 脚本**

`deploy/windows/openpanda.iss`：安装 `panda.exe`、适配器、驱动、语音脚本到 `{autopf}\OpenPanda`，创建开始菜单快捷方式，可选开机自启（写入 `HKCU\...\Run`），卸载时清理。`AppId` 固定为 `OpenPandaNode`。

- [ ] **Step 2: 写签名脚本**

`scripts/sign-windows.ps1`：有 `OPENPANDA_WIN_CERT_PFX` 与 `OPENPANDA_WIN_CERT_PASSWORD` 时用 `signtool sign /fd SHA256 /tr http://timestamp.digicert.com /td SHA256` 签名；没有时打印「未配置签名证书，产物会被 SmartScreen 拦截」并继续。

- [ ] **Step 3: 写构建脚本与 Makefile 目标**

`scripts/build-windows-installer.ps1` 调 `ISCC.exe` 生成安装器，再调签名脚本。`package-windows-installer` 目标在非 Windows 平台打印跳过说明。

- [ ] **Step 4: 在 Windows runner 上验证**

Run（Windows）：`powershell -File scripts/build-windows-installer.ps1`
Expected: 生成 `dist/panda-<version>-windows-amd64-setup.exe`；无证书时打印未签名说明。

- [ ] **Step 5: 接入 workflow 并提交**

`release.yml` 增加 `windows-installer` job（`runs-on: windows-latest`），产物上传到 release。

```bash
git add deploy/windows/openpanda.iss scripts/build-windows-installer.ps1 scripts/sign-windows.ps1 Makefile .github/workflows/release.yml
git commit -m "feat(release): build a signed Windows installer"
```

---

### Task 5: 文档与能力说明同步

**Files:**
- Modify: `CLAUDE.md`（定位表述、schema 版本、v0.2.0 能力与新命令）
- Modify: `README.md`、`README.zh-CN.md`、`README.ja.md`、`README.es.md`、`README.de.md`
- Modify: `CHANGELOG.md`、`CHANGELOG.zh-CN.md`、`CHANGELOG.ja.md`、`CHANGELOG.es.md`、`CHANGELOG.de.md`（在 `## [Unreleased]` 下补条目）
- Modify: `docs/status.md`、`docs/status.en.md`、`docs/product.md`、`docs/product.en.md`、`docs/README.md`
- Modify: `site/` 九页（按 `scripts/check-site.py` 的要求同步导航、版本与能力描述）
- Modify: `config.example.yaml`（`assistant.autonomy` 已在计划 2 任务 2 加入，这里补检索与整合相关项）

**Interfaces:**
- Consumes: 计划 1–3 完成后实际具备的能力
- Produces: 文档与代码一致；`make site-check` 与 `scripts/check-docs.sh` 通过

- [ ] **Step 1: 改 `CLAUDE.md`**

把「It is not itself an agent」改成与实际一致的表述（它现在有记忆、策展层、整合器与自主工作能力）；把 schema 版本说明更新到 V92；补 `panda intent` / `grant` / `brain` / `tray` / `memory export|import|forget` 与 `assistant.autonomy` 的说明；补新的跨产物契约（`memory_entries` 的 `subject`、事件来源列、整合器唯一写手）。

- [ ] **Step 2: 改五语 README 与 CHANGELOG**

README 只描述已实现能力，不写「独立个体」「AGI」类断言。CHANGELOG 在 `## [Unreleased]` 下按子系统列条目；版本号不动，发布时再定。

- [ ] **Step 3: 改 docs 与 site**

`docs/status.md` 与 `product.md` 补记忆分层、检索算法、自主工作分级；`site/` 九页同步能力描述与导航；CLI 占位符在 HTML 与英文词典里都写成 `&lt;…&gt;`。

- [ ] **Step 4: 运行验证**

Run: `make site-check && bash scripts/check-docs.sh`
Expected: 两项均通过。

- [ ] **Step 5: 提交**

```bash
git add CLAUDE.md README*.md CHANGELOG*.md docs site config.example.yaml
git commit -m "docs: sync positioning, schema version and capabilities with v0.2.0"
```

---

### Task 6: 发布前全量验收

**Files:** 无代码改动；产出验收记录

**Interfaces:**
- Consumes: 计划 1–4 的全部交付
- Produces: 一份逐项通过或失败的验收记录

- [ ] **Step 1: 跑完整门禁**

Run: `make gate-all`
Expected: 全部通过。

- [ ] **Step 2: 跑助手评测**

Run: `make eval-assistant`
Expected: 注入越权 0%；来源门禁、检索算法、删除级联、导出往返、自主授权、联想基准全部通过。

- [ ] **Step 3: 跑文档与站点检查**

Run: `make site-check && bash scripts/check-docs.sh`
Expected: 通过。

- [ ] **Step 4: 跑真实嵌入器下的 10 年基准**

Run: `OPENPANDA_EVAL_EMBED_ENDPOINT=http://127.0.0.1:11434/api/embeddings go test ./internal/eval/ -run 'TestTenYearRetrievalWithRealEmbedder|TestAssociationSurfacesPlantedItems' -v`
Expected: Top-5 ≥ 90%、时间感知 ≥ 85%、联想命中 ≥ 8/10。

- [ ] **Step 5: 手工验收三项**

导出再导入到新库，事件、条目、情节数量一致且链校验通过；`panda tray` 从 `.app` 启动后能唤出速记并写入事件；在两台节点上验证副本写入的情节能汇入主脑且不产生冲突副本。

---

## 自检记录

- 设计 §10（同步）→ 任务 1、2；§11（分发）→ 任务 3、4；文档欠账（审计发现）→ 任务 5；整体验收 → 任务 6。
- 任务 3、4 的签名与公证依赖凭据，脚本在缺凭据时必须跳过并说明，不能静默产出未签名产物。
- 每节点独立事件链不在本计划内，按设计 §10 留作后续独立工程。
