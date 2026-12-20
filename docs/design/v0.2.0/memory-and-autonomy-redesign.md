# v0.2.0 记忆分层、检索算法与自主工作重构设计

> 日期：2026-12-12 · 状态：已批准（2026-12-12，含两项拍板：同步保留单写手；污点来源上限为隔离执行）
> 依据：[`README.md`](README.md)、[`memory-and-innerlife.md`](memory-and-innerlife.md)、[`sensory-work-and-proactive.md`](sensory-work-and-proactive.md)、[`security-brain-and-clients.md`](security-brain-and-clients.md)、[`intelligence-and-verification.md`](intelligence-and-verification.md)
> 外部参考：OpenClaw Memory Core（<https://docs.openclaw.ai/concepts/memory-architecture>、<https://docs.openclaw.ai/concepts/memory-search>、<https://docs.openclaw.ai/concepts/active-memory/how-it-works>）
> 触发：2026-12-11 对 v0.2.0 分支的代码审计（记忆、主动工作、对话、同步、打包六项）

---

## 1. 意图与动机

v0.2.0 的记忆与主动能力已经写完了骨架，但代码审计发现三处断流让它在生产里不成立：

1. **梦境整合恒定空转**。daily 日志只有两个写入点，且都走 `AppendExternal`（[core/prompt.go:719](../../internal/core/prompt.go:719)、[askengine.go:4728](../../internal/askengine/askengine.go:4728)），全部被标为不可信；`trustedDaysWithin` 只数可信来源（原 `internal/memory/dream.go:349`，现已删除并由 [`internal/memory/consolidate.go`](../../../internal/memory/consolidate.go) 的 `Consolidator` 取代），生产里恒为 0，因此没有任何候选能晋升。
2. **10 年事件日志只写不读**。`AppendEvent` 不写 `memory_fts`（[longterm.go:277](../../internal/memory/longterm.go:277)），`SearchHybrid` 取内容时只查 facts 与 episodes（[longterm.go:826](../../internal/memory/longterm.go:826)）。日志只被链校验与复制读取。
3. **记忆不参与工作**。助手自己做过什么（工具动作、任务结果、卡片反馈、用户纠正）一条都没进记忆；任务后蒸馏写的是 i18n 状态行（[core/prompt.go:718](../../internal/core/prompt.go:718)）；`BriefCompiler` 的注入审计在生产未接线（[core.go:746](../../internal/core/core.go:746)）。

同时，用户对记忆提出了三点要求：区分「关于它自己的」与「关于你的」等不同主体；记忆要真的用在自主工作与用户偏好上；不许再用关键词硬匹配。

本设计给出一次到位的重构：按 OpenClaw 的分层与来源模型重建记忆写入与召回，用真实向量加混合排序替换硬匹配，并把记忆接进自主工作的规划与执行闭环，同时修掉审计发现的全部缺陷。

## 2. 目标、非目标、反目标

**目标**

- 记忆按主体（user / self / world / project）与层级（指令 / 策展 / 情节 / 前瞻 / 审阅）分开，文件可读可手改，索引可重建。
- 长期记忆只有一个常规写手（梦境整合），外加用户显式要求这一条通道；其余一切只写情节层。
- 检索与匹配全部改为向量加 BM25 的混合排序，带时间衰减、重要度与多样性去重；决策路径上不再有关键词表。
- 记忆真实参与自主工作：规划前读「相似工作的经验、你的指令、项目事实、未兑现承诺、未解决问题」，执行后把结果与你的反馈写回。
- 修掉审计列出的全部缺陷（§12），并让 `make gate` 重新变绿。

**非目标**

- 不在纯 Go 里跑神经网络嵌入模型（与零 CGO、40 MB 常驻冲突）。
- 不把碰撞机改造成调度器；不重写 `internal/bus` 与网格协议。
- 本轮不改事件日志的哈希链拓扑：保留单写手，多节点捕获走 outbox（§10，已拍板）。
- 本轮不交付 APK。

**反目标**（做到即算失败）

- 不可信或系统来源的内容晋升进策展层。
- 检索结果因为向量模型切换或端点临时不可用而静默漏召回。
- 自主工作在授权范围外产生对外动作，或绕开现有污点与授权内核另开通道。

## 3. 约束

- 核心 `panda` 二进制保持零 CGO；新增依赖只能是 stdlib 与既有 module。本轮不引入近似向量索引依赖。
- 隐私分级不变：S0 永不入库；S1 不进向量、不出域；向量端点只允许回环地址（[embedder.go:199](../../internal/memory/embedder.go:199)）。
- 项目隔离墙不变：项目记忆不进入个人记忆，也不进入其他项目的 brief。
- 迁移编号从 **V92** 起（V88–V91 已被 v0.2.0 占用）。
- 每个 PR 过 `make gate`（含 `race-focused` 与 `build-variants`）；新增用户可见文本五语同步（`internal/i18n` 与 `webui/app/src/i18n` 的 parity 测试）；新增 CLI 子命令登记 `cmd/panda/dispatch.go` 与 `internal/nodecli`。

## 4. 方案选择

### 4.1 向量来源

| 方案 | 取舍 | 结论 |
|---|---|---|
| 回环嵌入端点为主，本地哈希兜底 | 配了 Ollama / OpenAI 兼容端点就有真实语义；没配退回哈希向量，零依赖不变。代价是首配多一个本地服务 | **采用** |
| 只用本地哈希向量，靠查询扩展与重排补 | 无新依赖，但跨语言与同义召回仍然弱 | 淘汰 |
| 纯 Go 小模型 | 不依赖外部服务，体积与常驻内存上涨，破坏现有约束 | 淘汰 |

### 4.2 策展层的权威存储

| 方案 | 取舍 | 结论 |
|---|---|---|
| Vault Markdown 为权威，SQLite 为索引 | 文件可读可手改、可被 Obsidian 共编，符合「没有隐藏状态」；索引可随时重建 | **采用** |
| SQLite 为权威，Markdown 为导出 | 写入路径单一，但用户手改会被覆盖或丢失，Obsidian 共编变成单向 | 淘汰 |
| 两边双写（现状） | 事实表、Hermes 文件、Vault 画像三处并存，已经出现只写不读与审计断线 | 淘汰 |

### 4.3 自主工作的执行深度

| 方案 | 取舍 | 结论 |
|---|---|---|
| 分级授权：草稿 / 可入队 / 可执行 | 复用既有 `Grant`、`ActionClass`、预算桶与隔离区；能力从写文档逐步放开到真正派任务 | **采用** |
| 一步到位全自动 | 没有授权梯度，误动作代价高 | 淘汰 |
| 维持只写文档 | 不满足「真正去完成」的要求 | 淘汰 |

## 5. 记忆分层与主体

### 5.1 层级

| 层级 | 载体 | 写手 | 注入 |
|---|---|---|---|
| 指令 | `AGENTS.md` 与工作区指令文件 | 仅人 | 维持现状：只取哈希与引用，不注入正文（`internal/scout/environment.go` 有测试守护） |
| 策展 | `vault/profile/*.md`、`vault/MEMORY.md`、`vault/projects/<name>/MEMORY.md` | 梦境整合；用户显式要求 | 会话开始时按预算注入；触发词命中时按轮注入 |
| 情节 | `memory_events`（真相）、`vault/episodes/YYYY-MM-DD.md`（由事件渲染的可读视图）、会话记录 | 工作中的助手；压缩前 flush | 仅检索时召回，不在会话开始注入 |
| 前瞻 | `intents` 表（常设意图） | 意图工具；调度 | 仅触发时 |
| 审阅 | `vault/DREAMS.md` | 梦境各阶段 | 永不注入 |

策展层与情节层的边界是硬边界：情节层内容只有通过 §7 的两道门禁才能进入策展层。情节层的真相是事件日志；每日笔记文件是由事件渲染出来的可读视图，可随时重建，因此不作为独立复制源。

### 5.2 主体

| 主体 | 内容 | 文件 | 条目写法 |
|---|---|---|---|
| `user` | 身份事实、稳定偏好、沟通风格、精力节律、领域熟悉度 | `profile/USER.md` | 祈使指令（Always / Never / Prefer），更新时原地取代 |
| `self` | 它自己的语气、价值观、审美标准、世界观、关系阶段、**它自己工作的经验与教训** | `profile/SOUL.md`、`WORLDVIEW.md`、`TASTE.md`、`RELATIONSHIP.md` | 陈述 + 证据锚点 |
| `world` | 环境事实、通用约定、外部实体、宏观信号 | `vault/MEMORY.md` | 陈述 + 证据锚点 |
| `project:<id>` | 项目架构、构建测试命令、项目约定与踩坑 | `vault/projects/<name>/MEMORY.md` | 陈述 + 证据锚点 |

`user` 主体单独存在且写成祈使指令，理由与 OpenClaw 相同：偏好「只是出现在上下文里」几轮之后就不再被遵守，写成指令并在查询附近重述，遵守率明显更好。更新一律原地取代，不追加矛盾条目。

`self` 主体是本设计相对 OpenClaw 新增的部分，它是「记忆用于自主工作」的落点：助手记住自己做过什么、哪类做法被采纳、哪类被改、被纠正过什么。

### 5.3 条目格式

策展层每条一行，注解放在行尾的 HTML 注释里，Obsidian 不渲染，索引解析成列：

```markdown
- Always answer in Chinese; keep technical terms in English. <!-- subject:user key:preference.language status:active observed:2026-12-12 importance:8 trigger:语言,回答,language source:ev-7f3a -->
- 修 CI 前先跑 make gate，再动依赖。 <!-- subject:self key:self.work.ci_fix status:active observed:2026-12-10 importance:9 trigger:CI,依赖,make gate source:ev-91c2,card-3b -->
```

字段：`subject`、`key`（稳定属性键，不含当前值）、`status`（active / superseded）、`observed`、`importance`（1–10，缺省为中性）、`trigger`（触发词，中文按字匹配、英文按整词）、`source`（来源事件或卡片 ID）、`project`（项目键，多个用分号）、`visibility`（`private` / `personal_circle` / `shared`，缺省 `personal_circle`）。缺省注解一律中性，不猜。

> **2026-12-13 修订**：新增 `visibility` 字段。`private` 的过滤点不止写入层——`replication.go` 出站查询、`vault_replication.go` 的 manifest 扫描、社交通道与导出包四处都要挡，落地任务见 [`plans/2026-12-13-living-partner.md`](plans/2026-12-13-living-partner.md) 的 R1。

### 5.4 索引

新增 `memory_entries` 表（V92），每条策展行一行：`entry_id`、`file`、`line_no`、`subject`、`category`、`attr_key`、`content`、`status`、`observed_at`、`superseded_by`、`importance`、`triggers`、`project_keys`、`origin_class`、`session_kind`、`source_ids`、`content_sha256`、`confidence`、`shareable`、`valid_from`、`valid_to`、`updated_at`。V93 追加 `visibility`、`lifecycle`、`recheck_at`、`source_peer_id`、`bundle_id`。

> **2026-12-13 修订**：`shareable` 与 `visibility` 语义分离。`visibility` 是可见性的唯一权威（三级），`shareable` 只表示「是否允许派给子 agent」，两者不再互相推导；旧行的 `shareable` 原值保留不迁移。默认查询不带 `private` 行。见计划 5 的 R2。

后四列沿用 `memory_facts` 的语义，偏好引擎的冲突裁决与 `BriefCompiler` 的白名单依赖它们，不重写。迁移分三步：建表、从 `memory_facts` 与 Vault 文件回填、同一发布内把所有读者切到 `memory_entries`。`memory_facts` 保留为只读快照两个发布周期，用于回滚，之后删除。

`memory_events` 增加 `origin_class`、`session_kind`、`subject` 三列并进 FTS5 与向量索引。这三列写入新事件的 payload JSON，因此受 `payload_hash` 与哈希链保护；既有行保持原样，`VerifyChain` 按 `chain_version` 兼容两种形态。`memory_episodes` 增加 `source_entry_ids`。

向量表 `memory_vectors` 已有 `model_tag` 与 `dims`；检索只比较 `model_tag` 与维度都相同的行，模型或维度不一致时后台重嵌。

## 6. 写入路径与来源

### 6.1 来源类别（闭集）

| 类别 | 含义 | 能否晋升策展层 |
|---|---|---|
| `owner` | 用户在可信通道里自己输入的内容 | 能 |
| `agent` | 助手从 owner 内容或自己的工作中推导出的内容 | 能，但需过门禁 |
| `untrusted` | 外部内容派生（网页、邮件、工具输出、群聊里的非 owner 参与者） | **结构上不能** |
| `system` | 运行时指令（心跳提示、定时任务前言、工具 schema） | **结构上不能** |

无法判定来源的内容，外部派生判 `untrusted`，含运行时指令判 `system`，绝不默认成 `owner`。

会话类型 `session_kind ∈ {interactive, background, subagent, heartbeat, cron}`，与来源类别一起写进每条事件与候选。

### 6.2 卫生规则

- **会话类型门禁**：`heartbeat` 与 `cron` 会话不产生长期候选，只写任务产物。
- **召回回环防护**：从记忆注入上下文的内容带结构标记，永不被再次抽取为新记忆。
- **后台工作晋升**：`background` 与 `subagent` 会话只能写情节层；它们的产物只有在用户对成品有动作（采纳 / 编辑 / 忽略）或结果被验证时，相关经验才可进入候选。助手自我评价不算。
- **污染传播**：工具结果或执行错误带网络标记时，污染本轮剩余部分；本轮后续助手消息按 `untrusted` 处理。新的用户轮次重新起算。

### 6.3 写手与现存直写通道的处置

策展层的常规写手只有梦境整合（§7）。用户显式要求是第二条通道。现有五条直写路径按下面处置：

| 现有路径 | 处置 |
|---|---|
| 面板的 `assistantCreateFact` / `assistantUpdateFact` / `assistantSaveVaultProfile` | 保留。这是用户本人在界面上的动作，来源记为 `owner` |
| `memory_add` / `memory_replace` 工具（[tools.go:16](../../internal/memory/tools.go:16)） | 保留为显式要求通道，规则见下 |
| `vault_update` 工具（[cognitive_v020.go:317](../../internal/askengine/cognitive_v020.go:317)） | 降级：模型只能写情节层候选，不再直接改画像文件 |
| `innerlife.Evolver` 的 `RecordBelief` / `RecordTaste` / `RecordMilestone` | 降级：改为暂存候选，经整合后才进 `WORLDVIEW` / `TASTE` / `RELATIONSHIP` |
| `distillOwnerTurnSemantic` 直写 `memory_facts` 与创建 emergent intent | 降级：只写情节层；emergent intent 仍可创建（它属于前瞻层），但标 `origin: agent` |

显式要求通道的规则：`memory_add` 带 `user_requested` 断言时写策展层，条目标 `asserted` 并进入周回顾待确认，用户否定即降级。断言由模型给出，因此只在干净轮次生效：污染轮次在结构上到不了这条通道。Go 层不另做「用户是否说过记住」的关键词判定，那正是要删的硬匹配。

## 7. 梦境整合（唯一常规写手）

沿用 Light → REM → Deep 三阶段，Deep 改为两道串行门禁。

**Light**：扫描情节层，去重、暂存候选、记录来源与强化次数，不碰长期记忆。

**REM**：按概念主题分组并产出反思，不写文件。

**Deep 门禁一（规则）**：候选按加权信号排序（检索相关度、被召回频次、查询多样性、近期性、跨日复现、概念丰富度），全部过阈值才算合格。`untrusted` 与 `system` 在构造提示之前就被结构剔除，不是扣分。`heartbeat` / `cron` 来源同样剔除。

**Deep 门禁二（整合模型回合）**：合格候选连同当前目标文件交给整合模型，产出整份重写稿：合并重复、按取代键退役旧条目、保持紧凑、保留来源锚点。验收条件是结构校验通过、不超预算、既有条目丢失不超过有界比例；不通过则本轮退化为只追加。写入用内容哈希乐观锁加重原子改名；冲突则本轮放弃重写、改走追加。每次被接受的重写保留前像，并把可读摘要追加到 `DREAMS.md`。

**取代规则**：同一 `key` 的新观察取代旧值；同日不同值判为歧义，留给显式纠正，不自动选一个。

**与复制的关系**：整合只改策展文件；副本对策展层只读，因此不会与 Vault 文件复制产生写冲突。

**与碰撞机的关系**：整合完成后才轮到碰撞窗口，碰撞输入不读用户画像，沉默是默认态。碰撞产物永不自动执行。

## 8. 检索与召回

### 8.1 两车道

**车道一，零模型调用，每轮可用**：

- **启动注入**：策展层按主体注入，`user` 指令始终注入，`self`、`world`、当前项目按预算注入；情节层永不启动注入。
- **排序检索**：`memory_search_10y` 与对话注入共用同一引擎。
- **触发词注入**：每条入站消息对触发词做词法加向量预筛，得分 ≥ 0.65 的条目作为隐藏上下文块注入，每轮最多 3 条，只限策展层。

**车道二，升级**：仅当消息表现出回忆意图（明确指向过去、时间措辞、询问先前决定）且车道一没有强命中时，跑一次有界的深度回忆（可调 `memory_search_10y`、`vault_read`、会话记录检索）。`off` 关闭，`always` 每轮都跑。

### 8.2 排序算法

1. **分块**：策展层按条目；事件按条；长 Markdown 按标题分块，标题单独成块时并入后续内容块。
2. **向量路**：查询与文档都做 int8 量化，余弦相似度。端点优先，失败退回本地哈希向量。
3. **关键词路**：FTS5 BM25。「查询词」定义为预分词之后的 FTS token（中文为相邻二元组，英文为词）。先要求全部 token 命中；只有在正文与文件名都没命中时，才放宽为任一 token 并做语言相关的词扩展。文件名与路径单独索引，完整路径与基名排在部分匹配之前。
4. **合并**：把关键词得分按比例缩放，最强关键词匹配不超过最强语义得分，其余按 BM25 比例分享。`rel = 0.7 × sem + 0.3 × kw_scaled`。
5. **固定排序**：`final = rel × decay × importance`。衰减按层级分档：策展层恒为 1；事件日志半衰期 180 天；每日笔记与临时片段半衰期 30 天。`importance` 缺省中性（5），乘数为 `importance / 5`，因此高重要度的旧事件仍能被检出。阈值 `minScore` 作用在衰减之前的 `rel` 上。
6. **多样性**：MMR 重排，`λ = 0.7`，不改分数、不改资格。
7. **向量一致性**：只比较 `model_tag` 与维度相同的向量行。端点不可用时退回兜底向量，兜底向量必须写自己的 `model_tag`，不得挂在端点模型名下。写入时若发现某行的 `model_tag` 或维度与当前嵌入器不一致，立即排入后台重嵌队列。
8. **兜底向量**：去掉 16 组手写概念簇，只保留 n-gram 哈希投影，并在 `model_tag` 里标明是降级的词法近似。它不再承载任何人工关键词语义。
9. **延迟预算**：每轮记忆相关检索合计 ≤ 150 ms。查询向量每轮只算一次，触发词预筛、意图唤醒、对话注入、工具检索共用。向量比较走两阶段：FTS5 取 Top-200 候选，向量只在候选内重排；候选不足时再退回全表扫描。

### 8.3 查询扩展（可选，默认在配置了 light 槽位时开启）

轻量模型从用户一句话生成 3–5 个检索角度（项目、人物、截止、历史决策、未解决问题、相关战役），并行检索后用 RRF 合并去重。前台每轮约 150 tokens。

### 8.4 去掉硬匹配

范围是决策路径上的全部关键词判定，不只是下面四行。

| 位置 | 现状 | 替换 |
|---|---|---|
| 意图机会匹配 | `strings.Contains`（[intent.go:190](../../internal/intent/intent.go:190)） | 意图标题、北极星、机会特征、完成判据做向量加 FTS 混合检索，按 `rel` 阈值唤醒 |
| 每轮蒸馏 | `cognitive_v020.go` 里 19 处 `containsAnyCue` 调用：偏好、记住我、人格滑杆、漏报、情绪、领域、偏好张力、承诺、取消与爽约 | 全部删除。语义蒸馏在 light 槽位产出结构化候选，输出 schema 增加人格滑杆、漏报、取消与爽约对应字段；Go 层只做 schema、来源、敏感度校验 |
| 梦境准入 | `ClassifyFact` 正则白名单当分类器（[facts.go:59](../../internal/memory/facts.go:59)） | 模型给出 `subject` / `category` / `key`；正则只保留为键格式与临时内容校验器。无模型时的降级分类标记 `classifier: legacy_regex`，可审计可关闭 |
| 领域熟悉度 | 七个领域的关键词表 | 由蒸馏输出的 `domain_familiarity` 字段驱动 |

规则仍然存在，但只做校验与门禁（键格式、敏感度、来源、污染），不做匹配。

## 9. 记忆用于自主工作

### 9.1 工作简报

自主规划前，从同一套索引组装一份有界的工作简报，内容是：相似过去工作的 `self` 经验（被采纳的做法、被改的地方、失败原因）、`user` 指令、当前项目事实、未兑现承诺、未解决问题、活跃意图。注入方式与 `BriefCompiler` 一致：带数据围栏，标注为数据而非指令。

**受众只有本地规划模型**。委派给外部 Agent 的 prompt 仍然只带 `BriefCompiler` 的白名单内容（`shareable` 的非项目事实加当前项目事实），隔离墙不变。

### 9.2 自主工作闭环

发现 → 规划 → 授权检查 → 执行 → 产物卡片 → 反馈写回。

- **发现来源**：感知信号、碰撞产物、停滞战役、用户指令里的愿望、到期承诺、`self` 记忆里反复出现的失败模式。
- **规划**：产出 `WorkProposal`，含目标、理由、证据、步骤、所需 `ActionClass`、预估 token、风险与需用户拍板项。
- **授权检查**：走现有内核（`checkRuntimeToolGuard` 与 `eval.Evaluate`），不另开通道。内核新增一条自主策略（已拍板 2026-12-12：污点来源上限为隔离执行）：
  - 来源为 `untrusted` 或本轮带污点时，级别上限为「隔离执行」——可以在隔离 worktree 或 `TaskSpace` 内读写、跑测试、产出文件，但禁止任何对外动作（发信、提交网页、付款、对外承诺）。
  - 来源为 `owner` 或干净的 `agent` 时，可按调度表与 `Grant` 走到 `execute`。
  - 现有 `eval.Evaluate` 规则 3 对污点会话一律拒绝副作用，需要扩成「拒绝对外副作用，允许隔离区内副作用」。
- **执行**：`level: execute` 时走既有 scheduler 与 commander，产物落在隔离区。
- **反馈写回**：产物卡片被采纳、编辑或忽略时，写一条 `self` 主体的情节事件；被采纳或编辑过的经验才进入晋升候选。

### 9.3 模型调度表

`assistant.autonomy` 配置，UI 提供表单：

```yaml
assistant:
  autonomy:
    tempo: off                        # off | light | balanced | abundant
    slots:
      - purpose: sense_summarize        # 感知摘要
        model: light                    # 模型注册表里的 id；缺省回退主力模型
        level: draft                     # draft | enqueue | execute
        allowed_actions: []
        bucket: organize
        daily_limit_tokens: 20000
        active_hours: "09:00-23:00"
      - purpose: speculative_prep        # 预制准备材料
        model: light
        level: draft
        allowed_actions: [browser.read]
        bucket: work
        daily_limit_tokens: 60000
      - purpose: code_fix                # 隔离区修 CI / 依赖
        model: primary
        level: execute
        allowed_actions: [fs.write.worktree, test.run]
        bucket: work
        daily_limit_tokens: 100000
```

> **2026-12-13 修订（按 living-partner §6 为准）**：
>
> - 全局开关由 `enabled: false` 改为 `tempo: off | light | balanced | abundant`，缺省 `off`（0 Token）。`enabled` 降级为只读派生值（`tempo != off`），旧配置的 `enabled: true` 加载时映射为 `tempo: balanced` 并打 doctor 提示。见计划 5 的 R3。
> - 每个槽位可改配 `pool`（模型组）替代单个 `model`，两者互斥。组内支持 `priority` / `weighted` / `capability_match` 三种路由策略与组级 `daily_limit_tokens`。见计划 5 的 R4。
> - 用途（purpose）与槽位（slot）是两个维度：purpose 是「做什么」，slot 是「用哪组模型」。`SlotForPurpose` 是两者之间唯一的映射表，新增 purpose 必须同步它。
> - 预算熔断按槽位区分：`primary` 永不熔断；`background` 超预算立即休眠且**不回退贵模型**；其余槽位组内顺延，全不可用时回落 `primary`。

约束：

- `allowed_actions` 只能引用 `defense.BuiltinActionClasses` 里已注册的类。现有 8 类是 `mail.send`、`calendar.write`、`browser.submit`、`fs.delete`、`money.pay`、`social.post`、`commitment.accept`、`desktop.control`。上例用到的 `browser.read`、`fs.write.worktree`、`test.run` 需要先注册进表，并补上工具到动作类的映射（`classifyToolCallOperation`），否则授权检查查不到它们。
- `level: execute` 的每一项 `allowed_actions` 都必须已有用户确认的 `Grant`，否则该槽位按 `draft` 处理并在日志与 `panda doctor` 说明原因。
- `model` 引用 `models:` 注册表里的条目；未配置时回退主力模型。新增 `light` 与 `background` 两个槽位别名。
- 每次模型调用按 `purpose` 走统一的模型路由器，路由器同时负责预算桶扣费与出域账本。
- 表单只暴露用途、模型、级别、动作、预算、时段六项；`Grant` 本身仍只能在授权页或周回顾里创建。
- `tempo = off` 时所有后台入口（`loop` / `schedule` / `weekly_review` / `sensory_runner` / `executor` / `planner` 与 `innerlife` 推演）一律不产生模型调用，由统一的 `TempoGate` 包装保证，不靠逐处 if。见计划 5 的 R5。

## 10. 同步拓扑

现状是单主脑加只读副本（[brain_lease.go:43](../../internal/core/brain_lease.go:43)），与「一切皆节点」的设计相反。审计认为这是数据模型问题：事件日志是单条全局哈希链，两个节点各自追加必然分叉。

**已拍板（2026-12-12）：本轮保留单写手租约。** 把「每个节点完成自己的工作」落到情节层——所有节点的情节写入都进本地 outbox，向主脑推送并按并集合并（现有 `EnqueueOutboxCapture` 只覆盖速记，扩展到全部情节写入）。未 flush 的 outbox 内容在本机可读，保证本地读己之写。副本对策展层只读。

**后续独立工程**：改成每节点独立链加并集合并。代价是放弃「一条链」的可验证性，换成每节点链加定期交叉签名。不阻塞本轮各项。

> **2026-12-13 修订（按 living-partner §4 为准）**：
>
> living-partner 要求「每台设备维护独立的记忆、日记、性格与好奇心」，这与单主脑全量复制并不等价。本轮按下列三条收敛，不推翻上面的租约决策：
>
> - **日记独立**。日记落 `data/journal/`，不进 Open Vault（Vault 参与复制，进 Vault 即等于跨节点同步）。见计划 5 的 R6。
> - **社交通道独立**。`PeerNote` 与 `SyncPull` 走 `internal/bus` 的同一套 AEAD 通道但用独立的请求类型，只承载高重要度摘要，落 `peer_notes` 表，**不进事件链**；既有 `maybeMemorySyncPull`（15 秒心跳、全量复制）保持原样。两条通道在类型上彻底分开，不共享请求结构。见计划 5 的 R7。
> - **保密优先于同步**。`private` 条目在四条出站路径（replication 出站、vault manifest、社交通道、导出包）全部拦截，这是比「保留单写手」更硬的约束。见计划 5 的 R1。
>
> 「每节点独立事件链」仍属后续独立工程，不在本轮。

**导出与密钥**：导出包不带设备 HMAC 密钥。导入时事件按来源去重后重新链接进本地链，原始链哈希作为旁证存进单独的表。这样便携备份不含伪造凭证，导入端也不需要信任对方的密钥。导出包同时排除 `visibility = 'private'` 的条目。

## 11. 分发形态

- **macOS**：把 `panda tray` 包进一个极薄的 `.app` 壳（复用同一二进制），签名、公证、打成 `.dmg`。登录项、辅助功能与屏幕录制授权、原生通知都以 `.app` 为单位。主模块保持零 CGO。
- **Windows**：给现有 `.exe` 加 Authenticode 签名与安装器，替代 `install.ps1`。
- **Android**：本轮不做，维持 PWA 加 Web Push 加 IM。

## 12. 审计缺陷修复清单

| # | 缺陷 | 修复 |
|---|---|---|
| 1 | 梦境整合恒定空转 | §6 来源分级 + §7 两道门禁；可信与不可信写入分开 |
| 2 | 事件日志只写不读 | §5.4 事件进 FTS5 与向量；§8.2 第 5 条给事件 180 天半衰期，避免旧事件被衰减吃掉 |
| 3 | 真删除不级联事实 | `memory_entries.source_ids` 记录来源事件，删除按来源级联 |
| 4 | 导出丢事件 | 导出带来源与链信息；导入按来源去重并重新链接（§10） |
| 5 | 任务后蒸馏写状态行 | 改为有界的经验提取，写 `project:<id>`，带任务与证据锚点 |
| 6 | brief 注入审计未接线 | 生产改用 `CompileWithAudit(taskID, …)`，覆盖 `core.go` 与 `proxy/alter_ego.go` 两处构造点，`brief_applied_prefs` 每次派发写入 |
| 7 | `UNRESOLVED.md` 无写入者 | 失败任务、用户纠正、矛盾记忆、反复主题四个来源自动写入 |
| 8 | 硬匹配 | §8.4 全部替换，范围含 `cognitive_v020.go` 的 19 处关键词判定 |
| 9 | 向量模型切换静默漏召回 | §8.2 第 7 条按 `model_tag` 与维度过滤，维度不一致即触发重嵌；兜底向量不挂端点模型名 |
| 10 | `BriefCompiler` 不按任务相关性挑 | 按任务与项目的混合检索得分挑选，保留白名单与隔离墙 |
| 11 | 14 个 assistant 客户端方法无前端调用 | 建卡片收件箱（预览 / 编辑 / 采纳 / 忽略）、速记、暂停主动、一句纠偏、决策回写、想法评分、盲评、事实增改、感官扫描的界面；i18n 键已备好，组件缺失 |
| 12 | staticcheck 3 条 | 修掉，让 `make gate` 变绿 |
| 13 | 三个测试依赖 git 英文输出 | 测试改为不依赖 locale |
| 14 | 主动工作只能写文档 | §9.2 分级授权 + 真正派任务 |
| 15 | 碰撞机恒不运行 | 碰撞机有输入（`RecentDailyFragments`），让它空转的是 `UNRESOLVED.md` 为空时 `RunWindow` 直接返回（[collider.go:149](../../internal/memory/collider.go:149)）；缺陷 7 修好后才有重力场 |

## 13. 验收

- `make gate` 全绿；`make eval-assistant` 扩展后覆盖下列各项。
- **来源门禁**：不可信与系统来源晋升数恒为 0；心跳与定时会话不产生长期候选。
- **检索基准**：10 年合成库含近义、被覆盖、中英同义样本，Top-5 召回 ≥ 90%，时间感知 ≥ 85%，在衰减开启的情况下测。`cmd/panda-bench10y`（[`cmd/panda-bench10y/main.go`](../../../cmd/panda-bench10y/main.go)）已不再使用随机向量：设置了 `OPENPANDA_EVAL_EMBED_ENDPOINT` 时使用 `memory.NewLocalHTTPEmbedder`，否则退回零依赖的 `memory.NewLocalSemanticEmbedder`（n-gram 语义回退向量）。
- **基准运行环境**：语义质量基准需要回环嵌入端点，作为本地与夜间门禁；CI 没有端点时用确定性假嵌入器测算法本身（合并、衰减、重要度、MMR、`model_tag` 过滤），不测语义质量。兜底向量模式只断言一个更低的降级阈值。
- **删除级联**：删除事件后，来源事实、派生摘要、向量、Vault 文件全部消失，回执可核对。
- **导出往返**：导出再导入后事件、事实、情节数量一致，本地链校验通过。
- **记忆用于工作**：给定一段历史（某类任务被采纳与被改的记录），工作简报包含对应 `self` 经验与 `user` 指令；指令遵守率 ≥ 95%。
- **无硬匹配**：决策路径中不再存在关键词表；用改写过的同义输入做行为测试，结果与原句一致。
- **自主授权**：污点来源的自主工作无法产生对外动作；`level: execute` 在缺少 `Grant` 时必然降级为草稿；预算桶超限即暂停。

## 14. 留给实现者的决定

- 迁移 V92 的具体列定义与回填顺序。
- `rel` 的语义与关键词权重（0.7 / 0.3）是否需要按基准调参。
- 整合模型用哪个槽位（建议 `light`，无则主力）。
- 触发词预筛的具体实现（独立 FTS 表或复用 `memory_fts`）。
- `.app` 壳用 Swift 还是 shell 脚本生成（不影响主模块）。

## 15. 本轮已做出的决定（供核对）

这些是评审提出、设计层面可以自行判断的问题，已按下面的方式定下：

1. **五处直写通道的处置**见 §6.3：面板编辑保留为用户动作；`memory_add` 保留为显式要求通道；`vault_update`、innerlife 写入、语义蒸馏直写全部降级为情节层候选。
2. **`user_requested` 断言由模型给出**，Go 层不做关键词判定；污染轮次结构上到不了这条通道，条目标 `asserted` 并进周回顾。
3. **新列进 payload JSON 从而进哈希链**，既有行按 `chain_version` 兼容，不改历史哈希。
4. **导出包不带设备 HMAC 密钥**，导入时重新链接。
5. **工作简报只给本地规划模型**，外部 Agent 仍走 `BriefCompiler` 白名单。
6. **`memory_entries` 保留 `confidence` / `shareable` / `valid_from` / `valid_to`**，偏好引擎与白名单不改语义。
7. **情节层保留 10 年不删**（`vault/episodes/` 不适用旧的 30/90 天窗口），删除走真删除权。旧 `memory/daily/` 冻结后只读。
8. **Hermes 与 `topics/` 废弃并迁入 Vault**，导入器保留一个发布周期。
9. **本轮不引入近似向量索引依赖**，用两阶段候选集与每轮一次查询向量守住 150 ms 预算。
10. **兜底向量去掉 16 组概念簇**，只留 n-gram 哈希投影并标明降级。
11. **指令层维持现状**，不把 `AGENTS.md` 正文注入 prompt。
