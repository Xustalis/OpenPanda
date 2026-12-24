# v0.2.0 加固批次与北极星欠账 Implementation Plan（计划 6）

> **For agentic workers:** 本计划分两部分。Part 1 是**已发生改动的定性记录**（不再重做，只补记录与提交）；Part 2 是**本轮新增任务**，按 TDD 逐项落地，步骤用 checkbox（`- [ ]`）跟踪。

**Goal:** 把 2026-12-21 工作树里那批未提交的 v0.2.0 加固改动定性并提交；同时把设计文档 Phase 1–4 明确列出、但代码里确实没有的北极星能力排成可执行任务。

**Architecture:** 不改既有架构。每一项都在既有子系统上扩展：信源接 `internal/intake`，交付接 `internal/work`，鉴权接 `webui/panel` 与 `internal/security`，加密接 `internal/memory` 与 `internal/storage`，桌面热键按设计放进**独立 module** `desktop/`，主模块保持零 CGO。

**Spec:** [`docs/design/v0.2.0/security-brain-and-clients.md`](../security-brain-and-clients.md) §1.4 / §2 / §5、[`memory-and-innerlife.md`](../memory-and-innerlife.md) §1.3、[`sensory-work-and-proactive.md`](../sensory-work-and-proactive.md) §2 / §3.4、[`roadmap-and-eval.md`](../roadmap-and-eval.md) Phase 1–4 与 §2。

---

## Global Constraints

沿用 [`2026-12-12-README.md`](2026-12-12-README.md) 的全局约束，本计划额外固定：

- **迁移编号**：V100 已被占用。编号按**实现顺序**分配，避免数据库版本号跳跃（旧二进制跳过未登记的中间版本会留下静默缺口）：**V101** 出域暂停与逐源隐私档位、**V102** 设备会话令牌、**V103** 采纳率事件与盲评扩展、**V104** 承诺账本状态（direction/source/等待/逾期，已实现）、**V105** 记忆加密元数据（最后一个实现）。新增迁移必须先读 `internal/storage/migrations.go` 取下一个空闲号，不得撞号。
- **零 CGO**：主 `go.mod` 不得引入 CGO 依赖。PDF 生成与 EventKit 桥接都必须走纯 Go 或外部进程路线；全局热键守护进程只能出现在独立 module `desktop/`。
- **i18n**：新增用户可见文本五语同步（`internal/i18n` 与 `webui/app/src/i18n`，parity 测试必须绿）。
- **CLI 目录**：新增子命令同步登记 `cmd/panda/dispatch.go` 与 `internal/nodecli`（缺一行会让目录测试失败）。
- **轨迹事件**：新增事件类型同步登记 `webui/panel/panel.go` 的 `visibleTraceTypes`、`webui/panel/events.go` 的 `traceEventTypes`、`webui/app/src/components/event-parser.ts`。
- **诊断同源**：每个新增的拒跑/降级分支都要在 `internal/doctor` 或日志里有可操作说明。
- **提交**：英文祈使句、无 AI 署名、作者 `Xustalis <fing2024@outlook.com>`；本轮只提交到 `feat/v0.2.0-phase3-4`，**不合并 main、不打 tag**。
- 本机跑 Go 测试统一加 `LC_ALL=C LANG=C`。

---

## Part 1 · 未提交改动的定性（2026-12-21 工作树，47 项）

这批改动不是新功能，而是对已交付能力的**正确性与预算口径加固**，此前没有计划文档覆盖。分组如下：

| 组 | 涉及文件 | 内容 |
|---|---|---|
| 深度回忆车道 | `internal/askengine/deeprecall.go`、`askengine.go`、`internal/entry/recall_intent.go`（新） | 分类器只在 JSON 指令上打 `recall_intent` 标记，纯文本回答永远不带标记，导致车道二在单模型装机上等于关闭。新增确定性时间指代兜底 `wantsDeepRecall`；车道二改用 `deepRecallCompleter`（light 槽位 → 主力模型），查询扩展与轮内碰撞仍在没有专用 light 模型时保持关闭，避免每轮多一次前台调用。会话转录检索改用与 FTS 同源的 Han 二元组打分并全局排序后截断，不再按遍历顺序取前 N。 |
| 记忆检索修复 | `internal/memory/search.go`、`consolidate.go`、`episodic.go`、`search_fixes_test.go`（新） | 停用词处理、查询 token 覆盖率、降级 embedder 识别、项目作用域命中过滤；整合器对显式标记的单条候选放行、其余仍要求复现。 |
| 自主预算与策略反馈 | `internal/config/autonomy_smart.go`、`internal/proactive/*`、`policy_feedback_test.go`（新） | `allocateAutonomyBudget` 让各用途上限之和**精确等于**用户配置的总预算（原实现按权重取整后与配置值对不上，且 `0` 在 BudgetManager 里表示"不设上限"）；`NewBudgetManagerForAutonomy` 从槽位上限推导共享桶；新增 `PolicySuppressed` / `SourceAllowed` / `DraftAlignmentHint` 策略反馈读口。 |
| 决策与意图 | `internal/decision/calibration.go`、`internal/intent/retrieval.go`、`review_due_test.go`（新） | 保护关系列表与人工确认、`review_due` 覆盖。 |
| 控制台 | `webui/panel/assistant.go`、`proactive_diag.go`、`proposals.go`、`webui/app/src/views/autonomy-settings.*` | 自主策略解释返回空数组而非 nil、策略预算往返精确、关系端点、Grant scope JSON 校验、诊断心跳。 |

- [x] **Step 1: 逐组审阅 diff 并确认无越界改动**（2026-12-21，只读审阅 `git diff`，未改动工作树内容）
- [x] **Step 2: 补齐本记录**（本文件）
- [ ] **Step 3: 提交到 `feat/v0.2.0-phase3-4`**，提交信息覆盖上表五组

---

## Part 2 · 本轮新增任务

### 本轮实际进展（2026-12-21，第二轮）

第二轮补上了第一轮因供应商 429 中断的任务。**完整 `make gate` 通过**（0 处 FAIL，含 race 腿）。逐项状态：

| Task | 状态 | 提交 |
|---|---|---|
| 1 文档漂移 | 完成 | `2d6dd225` |
| 2 race 偶发失败 | 完成（两个测试缺陷，已定位修复） | `bd1c76f6` |
| 3 PDF 交付产物 | 完成，真实浏览器验证过 | `cc529041`、`ad7802e8` |
| 4 CalDAV 只读桥接 | 完成 | `c23a5195` |
| 5 macOS EventKit | 完成，但**已授权路径未验证**（本机 TCC 拒绝） | `c23a5195` |
| 6 出域暂停与 `local_only` | **组件与迁移完成，未接线** | `e805ee90`、`b6ceddd0` |
| 7 设备会话令牌与吊销 | **组件与迁移完成，未接线** | `e805ee90`、`b6ceddd0` |
| 8 记忆静态加密 | **仅导出侧完成**；线上库未做，需产品决策 | `4e6b10dd`、`77553347` |
| 9 二次确认与空闲锁 | 未开始 | — |
| 10 全局热键守护 | 未实现（本机 SDK 的 Carbon API 不可用） | — |
| 11 BYOS 向导 | 未开始 | — |
| 12 盲评与采纳率工具 | 完成，本机自测跑通 | `7816a247`、`ac7e2719` |

**必须记住的三条边界**：

- **Task 6/7 在生产中不生效**。闸门 `Decide` 没有被任何模型调用点调用（7 处待接），设备鉴权没有进中间件链，所以「暂停某供应商」和「拒绝未配对 LAN 客户端」目前都不会发生。接线被卡在一个安全默认值上：设备闸门按请求 `RemoteAddr` 判定，而 128 个现有 panel 测试用 `httptest.NewRequest`（默认非回环地址），按现状接线会全部被拒；改按绑定地址判定则要决定 `Cfg` 缺失时是放行还是拒绝。
- **Task 5 的已授权路径没有真机验证**：本机拒绝日历访问，只验证到 JXA 加载 EventKit、读到授权状态、抛出拒绝标记；从真实日历解析事件只经注入的 runner 覆盖。
- **Task 4/5 目前发 `calendar_ics`**，因为 `validSourceKinds` 没有 `caldav` / `eventkit` 行；后果是按信源暂停出域时无法区分 CalDAV 与本地 ICS。



- **Task 1（文档漂移）已完成**，随 Part 1 一起提交。
- **Task 2（race 偶发失败）已完成定位与修复**，见下方「Task 2 结论」。
- **Task 3–9、11、12 未实现**。本轮曾把 Task 3/4/5/6/7/12 分给并行子代理，全部因供应商返回 `429 Token Plan 用量上限` 中断，只留下无法编译的半成品（测试引用未定义的实现、`pdf_test.go` 有语法错误），已删除。**本计划不把任何未实现项记为完成。**
- **Task 6/7/12 只有迁移落地**（V101 `egress_pauses` + `source_privacy_tiers`、V102 `device_sessions`、V103 `proactive_feedback_events` + `blind_eval_runs` 扩展列），**没有任何行为代码**。表是 additive 的，未接入时行为与现在完全一致。
- **Task 10（全局热键守护）未实现**。本轮写过一个独立 module 的实现，但本机 SDK 的 Carbon 头文件里 `RunApplicationEventLoop` 只有注释没有声明、`HotKeyRef` 已更名为 `EventHotKeyRef`，无法编译；且全局热键必须在真实桌面会话里实测。**不交付编译不过的模块**，需要先定方案（例如改用 `NSEvent` 全局监视器或独立的小型 Objective-C/Swift helper）。注意 `desktop/` 目录已存在且含被跟踪的 `desktop/macos/Info.plist`，新增文件时不要整目录替换。



### 本轮实际进展（2026-12-22，第三轮 · 全面审查 + personal agent 形态补强）

**审查基线**：`go build ./...`、`go vet`、`go test ./internal/... ./cmd/... ./webui/...` 全绿（含 `internal/core` 与 `webui/panel`）。上一表里「Task 6/7 未接线」已过时：`entry.checkEgress` 已在 `Complete/Stream/CompleteBounded` 生效，`SetDefaultEgressPolicy` 在 `cmd/panda/main.go`、`cmd/panda/web.go`、`webui/cmd/panel/main.go` 安装，设备闸门在 `webui/panel/panel.go` 挂载。

本轮修掉的真实缺口（均带测试，未改架构）：

| 缺口 | 修复 | 测试 |
|---|---|---|
| 出域账本把一切调用记为 `conversation`/`autonomous`，按信源汇总永远缺席 | `recordEgressCall(ctx, …)`：有 ctx 信源时优先记 `Kind`/`ID` | `TestClientEgressLedgerRecordsContextSource` |
| `strict` 隐私档只在文案里存在，判定不生效 | `EgressCall.Sensitivity` + `Decide` 的 strict 分支（S1 未脱敏拒绝、S0 恒拒绝）+ `entry.checkEgress(ctx, sensitivity)` 从负载扫描敏感度；已启用 `RedactS1` 的客户端线上负载视为 S2 | `TestEgressPolicyStrictTierRequiresRedaction`、`TestClientStrictTierRefusesUnredactedS1` |
| `conversation`（hook 记账名）与 `chat`（策略词汇）互不识别，暂停一个不拦另一个 | `security.SourceAliases` / `CanonicalSource`；`SetPause/SetTier/Decide/TierOf/PausedForSource` 都按归一后的 key 读写 | `TestEgressPolicyChatAliasCoversConversation` |
| `CompleteBounded` 不调用 `sanitizeOutboundRequest`，却因 `RedactS1` 被当成已脱敏而放行 S1 | `checkEgress(ctx, sensitivity, redacted)`：只有真正会净化的路径才传 true，`CompleteBounded` 恒传 false，strict 下拒绝 S1 | `TestCompleteBoundedStrictRefusesUnredactedS1` |
| 语义蒸馏（L1 学习）无信源标签，绕过按信源暂停 | 调用 ctx 附加 `EgressSource{Kind:"chat"}` | 既有 distill 测试 + 代码路径 |
| 出域暂停/隐私档在 `panda doctor` 无解释（违反诊断同源） | `egressChecks` + 五语文案 | `TestDoctorReportsEgressPausesAndPrivacyTiers` |
| 采纳率只有 CLI 可见，控制台无反馈信号 | `GET /api/assistant/eval/adoption` + `eval-diagnostics` 展示（分母与门禁必现） | `TestAssistantPersonalityAndSensoryEndpoints` |
| 隐私/暂停没有任何控制台入口（个人 agent 不可控） | `PrivacyEgressCard`（系统页）+ 五语文案 + API 客户端 | web `parity`、`tsc --noEmit`、`npm test`（627）、`npm run build` |

（第四轮已补齐）`IdeaQualityGate.EvaluateAndAdjustThreshold` 已有生产调用（`quality_gate_runner.go`），CALDAV/EventKit 已分别标记 `caldav`/`eventkit`。

**2026-12-22 用户决定**：`assistant.autonomy.tempo` 默认从 `off` 改为 `light`（`EffectiveTempo`/`Normalize` 的空值回退、`config.example.yaml` 与状态/产品文档同步；显式 `off` 仍为 0 后台 Token；无模型仍强制 `off`、单模型上限 `light`；配置加载失败路径显式回退 `TempoOff` 保持 fail-closed）。

### 本轮实际进展（2026-12-23，第四轮 · 收口提交 + 个人助理形态补强）

2026-12-22 工作树按主题提交为三个提交（均在 `feat/v0.2.0-phase3-4`，不合并 main、不打 tag）：

1. `8a798851` `feat(commitments): add ledger V104, extraction and cross-node replication` —— `internal/commitments`（提取、去重、期限解析、跟进草稿）、`CommitmentLedger` 独立文件、V104 迁移与节点间复制、`PausedForSource`、CalDAV/EventKit 独立信源标记。
2. `df98ff62` `feat(proactive): attribute egress sources, explain autonomy and audit idea quality` —— 出域信源归因与 strict 档、设备闸门与隐私路由接线、采纳率端点、质量门禁生产调用与收件箱评分、`discovery_explain`（`planEligibility`/`ExplainAutonomy` + `todo_due` + 等待/逾期承诺跟进）、IMAP/TaskSync 信源与承诺串联、自主任务动作上限与污点只读约束、tempo 默认 `light`。
3. `f17e28f3` `feat(console): add commitment ledger, privacy and device-pair controls` —— 承诺账本页、隐私出域卡、设备配对卡、采纳率诊断与收件箱评分。

随后两项增量（`dace9fc9`、`c294ed6f`）：

- **更聪明的期限解析**（`internal/commitments`）：`parseDue` 支持中文/英文星期（`周五前`、`本周五`、`下周三`、`下下周一`、`by Friday`、`next Monday`）、周末、`本周/下周`、`N天内`、`月底`、`今晚/明晚/明早`，以及中文时段时钟（`下午三点`、`三点四十五分`、`明晚八点半`、`下午2:30`），并显式排除“有一点忙”这类非时钟的“一点”，见 `duetime_test.go`。
- **静默收件箱显示自主发现阻塞原因**（`webui/app`）：`inboxSilenceReasons` 把 `autonomy.blockers` 与既有 silence reasons 合并去重，复用五语 `autonomy.reason.*` 文案。

验证：`go build ./...`、`go vet ./...`、`go test ./...` 全绿；`webui/app` `tsc --noEmit` 与 630 项单测通过。未复跑：完整 `make gate-all`（含 race）、`make site-check`、`scripts/check-docs.sh`、TUI PTY 检查。

### 第五轮增量（2026-12-23 · 隐式承诺提取 + 承诺诊断）

- `b1b20783` `feat(commitments): extract implicit commitments with a routed model` —— 模型辅助承诺提取：`internal/commitments/model_extract.go`（`BuildModelExtractPrompt`/`ParseModelExtractions`/`ExtractAndStoreWithModel`，`settings` 的 `commitments.model_scan` 内容哈希缓存）与 `internal/proactive/commitment_model.go`。确定性提取之后，当 `ResolveRouter` 可用且 tempo 允许 `ephemeral_recheck` 时，对内容哈希变化且最新的信源（每次最多 3 个）调用路由模型；提示词用 `memory.FenceData` 做数据围栏并先 `security.Redact`，系统提示要求严格 JSON 数组，解析器校验方向、清洗摘要（去邮箱/电话、拒 S0）、限幅置信度 0.35–0.78、解析 ISO/本地/自然语言期限，并对照确定性结果与账本已有摘要去重；候选一律经 `RecordExtracted` 记为 proposed。遵守信源暂停、`local_only`（非本地回退模型时跳过）、槽位时段与预算；被拒/失败的调用不写哈希，下次扫描重试；回复 `[]` 也写缓存避免重复计费。
- `a7011120` `feat(doctor): report commitment ledger state` —— `internal/doctor/v020.go` 的 `commitmentChecks`：逾期（带未完成总数）、待确认候选、已跟踪未完成分别以说明性 `pass` 行输出；`internal/i18n/v020.go` 五语与 `webui/app/src/i18n` 五语同步 `doctor.commitments.*` 标签。
- `2cc2783a` `fix(commitments): drop implausible model hits and explain idle extraction` —— 模型自评置信度 `<0.35` 或 `>1` 的条目不再被抬到 0.35 记录（缺省 0 仍取 0.55）；支持对象包裹的 JSON 数组；空 `Ref` 的信源改按内容哈希作缓存键，避免相互遮蔽，且不回查空引用的账本摘要；`panda doctor` 在有承诺但日程没有 `ephemeral_recheck` 槽位或 `fast` 模型池时输出 `doctor.commitments.deterministic_only`（五语同步 CLI 与控制台）。

验证：`go build ./...`、`go vet ./...`、`go test ./...` 全绿（含 `internal/commitments`、`internal/proactive`、`internal/doctor` 新测试与 `internal/i18n` 键一致性）；`webui/app` `tsc --noEmit`、630 项单测、`npm run build` 通过；`bash scripts/check-docs.sh` 与 `make site-check`（52/52）通过。未复跑：完整 `make gate-all`（含 race 腿）与四项 TUI PTY 检查。

### 第六轮（2026-12-23 · 发布门禁与打包干跑）

- `make -k gate-all` exit 0：fmt-check、vet、staticcheck（2026.2.2，无发现）、govulncheck（0 可达漏洞）、build、build-variants、eval-assistant（红队 20 项 0 越权、SOUL 20/20、偏好对抗 8/8；未设置 `OPENPANDA_EVAL_EMBED_ENDPOINT`，真实嵌入器项跳过）、适配器契约 137 项（1 跳过）、安装回归 6 项、执行诊断 2 项、实时 DAG 指标 11 项、`go test ./...`、`race-focused`（core 336.5s、askengine 184.1s、webui/panel 359.2s、commander 35.8s 等实测通过）、`web-gate`（typecheck、630 项单测 0 失败、vite build）与四项 TUI PTY 契约全部通过。
- 静态检查与站点：`go mod tidy -diff` 无输出、`scripts/check-actions-pinned.sh` OK、`scripts/check-docs.sh` OK、`make site-check` 52/52。
- 打包与安装器干跑：`make package VERSION=0.0.0-test`（9 个归档 + `OpenPanda.app` + `checksums.txt`），`scripts/verify-release.sh 0.0.0-test` 全 OK，`scripts/check-macos-app.sh dist/OpenPanda.app --allow-unsigned` 全部检查通过（ad-hoc 签名），本地 HTTP `scripts/install.sh --no-service` 隔离 HOME 安装完成 SHA-256 校验与 `panda v0.0.0-test Constellation` 自检（测试包未签名，如实提示无 `checksums.txt.sig`）。
- 未验证：真实发布密钥签名/公证、Windows 安装器（ISCC/signtool）、Windows/Linux 实机、真实多机与真实模型调用。
- **版本代号**：2026-12-23 决定把 v0.2.0 的代号从沿用 0.1.x 的 **Constellation** 改为 **Cynosure**（现成英文词：北极星的古典称呼，也指引路人与被仰望的中心）；同步 `internal/version/version.go`、五语 README、状态与产品文档，历史 0.1.x 记录保持 Constellation。

### Task 1: 文档版本漂移（V99 → V100）

**Files:** `CHANGELOG.md`、`CHANGELOG.zh-CN.md`、`CHANGELOG.ja.md`、`CHANGELOG.es.md`、`CHANGELOG.de.md`

五语 CHANGELOG 的 schema 行仍写 V99，而 `internal/storage/migrations.go` 已到 V100、`docs/status.md` 与 `CLAUDE.md` 已写 V100。

- [x] **Step 1:** 五语同步改为 V100，并补上 V100 的索引清单
- [x] **Step 2:** `scripts/check-docs.sh` 与 `make site-check` 通过（2026-12-23 复核：`check-docs: OK`、`52/52 checks passed`）

### Task 2: 定位 `make gate` 的 race 偶发失败

**结论（2026-12-21，已定位并修复）：不是数据竞争。** `go test -race -count=8 ./internal/core ./webui/panel` 全程 **0 处 DATA RACE**，但抓到两个真实的测试缺陷，二者都会在 `-race` 拉长时序后偶发失败：

1. **`TestRejectReplayedHello`**：`replayHelloTS` 是**包级变量，进程启动时取一次时间**，而 `bus.MaxHelloAge` 只有 5 分钟。core 包在 `-race` 下要跑十分钟以上，排在后面的迭代签出的 hello 已经过期，于是**第一次合法呈现就被拒**（`expected hello reply, got "hello_reject"`）。这正是原报告里那次「偶发失败」的机制。修法：时间戳改为**每次运行内取一次**（三次呈现仍共用同一个 ts，重放语义不变）。
2. **`TestPlanParallelHarnessSessions/claude_code`**：假 CLI 用 `write_text` 先建文件再写内容，对端只等 `exists()` 就读，读到空串后 `int('')` 崩溃——**测试夹具里并行假 agent 之间的读早于写竞争**。修法：写端改为临时文件 + `os.replace` 原子发布。

复现时我漏带了 Makefile 的 `-timeout 15m`，两个包因此在默认 10 分钟超时——**那是我的复现方式造成的，不是产品问题**。

**Files:** 无（只读复现）

前一轮 `make gate` 的 race-focused 腿在 `internal/core` 与 `webui/panel` 失败一次，单独复跑与整腿 `-count=1` 复跑均通过，原因未定位。

- [x] **Step 1:** `go test -race -count=8 ./internal/core ./webui/panel`，完整日志留档（`/tmp/openpanda-race-repro.log`）
- [x] **Step 2:** 已复现并定位到两个测试缺陷，均已修复（见上方结论）；`TestPlanParallelHarnessSessions` 修复后 `-race -count=4` 通过

### Task 3: PDF 交付产物

**Files:** `internal/work/deliverable.go`、`internal/work/pdf.go`（新）、`internal/work/pdf_test.go`（新）

现状只有 print-ready HTML（`WritePrintableHTMLDeliverable`）。设计要求 `.md/.docx/.xlsx/.pdf` 成品。约束是零 CGO，因此**不引入 wkhtmltopdf 之类 CGO 依赖**：走纯 Go PDF 写出，标题/小节/表格与既有 HTML 交付同构。

- [ ] **Step 1:** 写失败测试：`BuildDeliverablePack` 请求 `pdf` 格式时产出可被解析的 PDF（魔数 `%PDF-`、页数 ≥ 1、含标题与表格文本）
- [ ] **Step 2:** 实现纯 Go PDF 写出；无法排版的富文本按既有 HTML 交付的同一套结构降级
- [ ] **Step 3:** `make gate` 相关包测试通过；`go mod tidy` 后依赖树无 CGO

### Task 4: CalDAV 只读桥接

**Files:** `internal/intake/caldav.go`（新）、`caldav_test.go`（新）、`sensory.go`

现状只有本地 `*.ics`（`calendar_ics.go`）。新增只读 CalDAV：PROPFIND 发现日历集合、`calendar-query` REPORT 拉时间窗内 VEVENT，复用既有 ICS 解析与 `sanitized_summary` 脱敏。凭证走既有 `internal/security/key_vault.go`，支持一键吊销。

- [ ] **Step 1:** 用 `httptest` 起一个假 CalDAV 服务写失败测试（发现、日历查询、鉴权失败、超时）
- [ ] **Step 2:** 实现客户端；网络出口沿用既有信源白名单与出域账本
- [ ] **Step 3:** 接入 `sensory` 信源注册表，`panda doctor` 给出凭证失效诊断

### Task 5: macOS EventKit 桥接

**Files:** `drivers/panda-eventkit`（新）、`internal/intake/eventkit_darwin.go`（新）、非 darwin 的空实现

零 CGO 约束下不能链接 EventKit。走外部进程：`osascript -l JavaScript` + `ObjC.import('EventKit')` 读取本机日历，输出 ICS 片段交给既有解析器。TCC 日历权限只能由用户在 GUI 会话里授出，脚本要如实报错而不是静默返回空。

- [ ] **Step 1:** 非 darwin 构建标签下编译为空实现并有测试
- [ ] **Step 2:** darwin 实现；未授权时返回可操作错误（指向系统设置）
- [ ] **Step 3:** 本机实测一次（需要用户在系统设置里授权日历访问）

### Task 6: 逐源/逐供应商出域暂停与全局 `local_only`

**Files:** `internal/security/`、`internal/config/`、`webui/panel/`（新文件）、迁移 **V101**（已落地：`egress_pauses` + `source_privacy_tiers`）

现状 `local_only` 只作用于后台自主模型选择（`internal/config/autonomy_smart.go`）。设计要求：近 30 天按供应商/信源的 token 与脱敏汇总、**一键按信源或供应商暂停**、隐私档位 `standard | strict | local_only`，且 `local_only` 对用户点名的来源生效并在 UI 如实说明能力降级。

- [x] **Step 1:** V101 迁移已落地（`internal/storage/v101_egress_policy.go`）
- [ ] **Step 2:** 失败测试：暂停某供应商后，发往它的出域调用被拒并记审计；`local_only` 来源只走本地模型
- [ ] **Step 3:** 出域调用点统一过闸门
- [ ] **Step 3:** 面板 30 天汇总 + 暂停开关；五语文案

### Task 7: 逐设备 LAN 会话令牌与单设备吊销

**Files:** `webui/panel/`（认证层，新文件）、`cmd/panda/`（新文件）、`internal/nodecli`（登记行由主会话统一补）、迁移 **V102**（已落地：`device_sessions`）

设计 §1.4：非回环连接必须经短码配对签发的设备会话令牌，拒绝匿名局域网访问；主脑可随时吊销单个已配对终端。当前 `exposure_mode` 默认 `lan` 且只有共享 `panel_token`。

- [x] **Step 1:** V102 迁移已落地（`internal/storage/v102_device_sessions.go`）
- [ ] **Step 2:** 失败测试：非回环请求无令牌被拒；令牌被吊销后立即失效；回环行为不变
- [ ] **Step 3:** 令牌签发/校验/吊销；短码配对复用既有配对通道
- [ ] **Step 3:** `panda` 子命令登记进 `dispatch.go` 与 `nodecli`；面板设备列表与吊销按钮

### Task 8: 记忆静态加密（encryption at rest）

**本轮只交付了导出侧切片（已提交 `4e6b10dd`）**：`internal/security/memcrypt.go` 提供口令派生密钥（标准库 `crypto/pbkdf2`，SHA-256，600k 轮，每份归档独立盐）+ AES-256-GCM 分块密封；`panda memory export --encrypt` 写密封归档，`import` 自动识别并解密。分块各自带计数器 nonce（重排或拼接即认证失败），末尾空块使截断可检测。**线上库完全不受影响**——密封包在导出流外面，错误口令只损失一份读不出的归档，不会损坏记忆库。已端到端验证：本机导出两种格式，加密件以 `OPMX1` 开头，普通件仍是可读 JSON；导入未对真实库运行（它会写库），解密往返由单测覆盖。

**线上库加密仍未实现，原因是它需要一个产品决策而不只是代码**：

- 读面是 8 个文件 13 处 `memory_events.payload_json`（检索、整合、日记、情节、复制、重嵌、碰撞、导出），接漏一处就会静默损坏十年记忆；
- `replication.go` 会写入对端传来的 `payload_json`，需要明确是要求对端也加密、还是本机落库前解密；
- **守护进程启动时如何取得密钥没有答案**：无头守护进程不能弹口令提示，只能选环境变量、系统钥匙串或启动时解锁，这直接决定安全强度与可用性；
- 存量行需要原地加密与可回退路径，且 `payload_hash` 是对明文算的，必须保证解密后再校验哈希链。

在这四点定下来之前不动线上库。

**Files:** `internal/memory/`、`internal/storage/`（迁移 **V105**，最后一个实现）、`cmd/panda/memory*.go`

设计 `memory-and-innerlife.md` §1.3：口令派生密钥的静态加密 + 定期哈希链完整性校验。当前全仓无加密层。

- [ ] **Step 1:** 失败测试：加密开启后事件原文与 Vault 文件在磁盘上不可读；错误口令拒绝打开；`VerifyChain` 仍通过
- [ ] **Step 2:** 口令派生（Argon2id）+ AES-256-GCM；密钥只驻留内存，不落盘
- [ ] **Step 3:** 存量库迁移路径（加密开关、备份后原地加密、可回退）；`memory export/import` 兼容
- [ ] **Step 4:** `panda doctor` 诊断"已加密但未提供口令"

### Task 9: 敏感操作二次确认与空闲自动锁

**Files:** `webui/panel`、`internal/security`、`webui/app`

设计 §1.4：导出/真删除 10 年记忆、创建或放宽 `Grant`、开启 L3 自修改、查看完整 `egress_ledger` 详情，均需本机口令或系统生物认证二次确认；共享设备支持空闲自动锁屏。

- [ ] **Step 1:** 失败测试：上述端点在未二次确认时被拒；确认后放行并记审计
- [ ] **Step 2:** 口令确认复用 Task 8 的口令体系；Touch ID 走 `osascript`/LocalAuthentication 外部进程，零 CGO
- [ ] **Step 3:** 空闲自动锁（可配超时），锁定后敏感端点一律拒绝

### Task 10: 全局热键守护进程（独立 module）

**Files:** `desktop/`（新 module）、`cmd/panda/tray.go`

设计 Phase 4 与 `phase0-report.md`：0.5 秒唤起。现状 `cmd/panda/tray.go:193` 只是让用户自己去系统设置绑热键。主模块保持零 CGO，热键实现放独立 module。

- [ ] **Step 1:** `desktop/` 独立 `go.mod`，不进主模块依赖树
- [ ] **Step 2:** macOS 实现全局热键与唤起；无权限时如实报错
- [ ] **Step 3:** 实测唤起耗时并记录（门禁要求 0.5 s）

### Task 11: BYOS 一键连接向导

**Files:** `cmd/panda`、`internal/nodecli`、`webui/app`

设计 §5.3 第 2 档：引导拥有 VPS / 香橙派 / Tailscale / Cloudflare Tunnel 的用户填入凭证，一键打通 7×24 私有远程访问。第 3 档（公网盲中继端点）设计明确**只预留接口、暂缓运营**，本轮不实现托管中继。

- [ ] **Step 1:** 向导状态机 + 凭证校验（每种接入方式一个可验证的连通性探测）
- [ ] **Step 2:** 面板与 CLI 两处入口；失败时给出可操作诊断
- [ ] **Step 3:** 文档同步

### Task 12: 盲评与采纳率采集/统计工具

**Files:** `internal/eval/`、`cmd/panda/`（新文件）、`webui/app/src/components/eval-diagnostics.tsx`、迁移 **V103**（已落地：`proactive_feedback_events` + `blind_eval_runs` 扩展列）

现状 `blind_eval_runs` 表与写入/统计函数都在（`internal/eval/blind_eval.go`），但本机 0 行数据，门禁指标（盲评、采纳率 ≥ 40%）无任何记录。

- [x] **Step 1:** V103 迁移已落地（`internal/storage/v103_adoption_events.go`）
- [ ] **Step 2:** 补采纳率口径：从 `proactive` 的采纳/编辑/撤销记录算采纳率，与盲评分开统计
- [ ] **Step 2:** `panda` 子命令输出汇总（盲评胜负比、采纳率、样本量、时间窗）
- [ ] **Step 3:** 本机自测跑通采集链路，**输出必须标注为本机合成/自测数据，不得冒充门禁达标**

---

## 验收与边界

- 每完成一个 Task：相关包 `go test`（`LC_ALL=C LANG=C`）+ `gofmt -l` + `go vet`；涉及前端时跑 `make web-gate`；涉及文档时跑 `scripts/check-docs.sh` 与 `make site-check`。
- 全部完成后跑一次完整 `make gate`，并把完整日志留档。
- **不合并 main、不打 v0.2.0 tag**；发布阻塞项（签名/公证 dmg、Windows 安装器实跑、公开站点）不在本计划范围。
- 真实使用门禁（连续自用 2 周、盲评 ≥ 60%、采纳率 ≥ 40%、主脑切换与合盖排队实测）**无法由本计划产出**，只能在工具就绪后由真实使用累积；文档必须如实标注为未验证。
