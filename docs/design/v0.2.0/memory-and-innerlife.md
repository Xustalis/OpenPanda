# 10 年分形记忆、开放 Vault 与独立内在生命（v0.2.0）

> 所属规范：[`v0.2.0` 架构设计总纲](README.md) · 涉及包：`internal/memory/`、`internal/cognition/`、`internal/innerlife/`、`internal/storage/`。

---

## 1. 10 年不可变记忆与开放本地 Vault

### 1.1 核心原则：不可变事件日志为真相源，防 10 年“传话游戏”失真
`v0.1.x` 的 [`memory-lifecycle.md`](../../memory-lifecycle.md) 采用“日日志超过 30 天归档、超过 90 天删除”，且长期记忆仅为几 KB 扁平文件。如果简单改为“日→周→月→年”逐层 LLM 摘要后删掉原文，10 年累计会导致严重的“传话游戏”失真与幻觉固化。

`v0.2.0` 的存储架构分为**不可变真相源**与**可重建派生物**两层：
1. **不可变事件日志（Truth Source）**：对话要点、关键决策、信源结构化摘要、任务与审计回执以追加写、带哈希链的方式持久化（超过 30 天做 gzip 冷归档，10 年纯文本压缩后仅几十 MB），永不静默删除。
2. **分形摘要与索引（Rebuildable Views）**：
   - **日（近 30 天全量）→ 周（>30 天）→ 月（>6 个月）→ 年（跨年编年史）**分形摘要；
   - 每条摘要携带来源事件指针（`source_event_ids`）与生成模型版本（`generator_model`），随时可随更强模型局部重建纠错；
   - 高价值长期事实走显式确认或可信本人对话沉淀，不靠多轮摘要自动晋升。

### 1.2 本地开放 Vault 结构与 Obsidian 安全双向共编
不嵌入闭源的 Obsidian 客户端。默认以开放的本地 Markdown 目录（`~/.openpanda/vault/`，标准 Markdown + YAML frontmatter + `[[双链]]`）运行，**未安装 Obsidian 的用户零依赖开箱即用**（通过 OpenPanda 自带界面浏览、搜索与编辑）。

```text
~/.openpanda/vault/
├── profile/
│   ├── USER.md              # 对你的细腻理解（习惯、节奏、禁忌、长期目标、带时间线演变）
│   ├── SOUL.md              # 他自身长出的性格、思考风格、幽默感与独立主见
│   ├── WORLDVIEW.md         # 对技术、产品、宏观趋势逐渐形成的世界观（带支撑经历）
│   ├── TASTE.md             # 共同沉淀的审美品味矩阵（代码/设计/文字/做事标准）
│   └── RELATIONSHIP.md      # 双向默契、共同经历里程碑与互动边界
├── facts/                   # 带时间感知的结构化事实与工作规则（按主题分文件）
├── episodes/                # 10 年分形纪事（daily / weekly / monthly / yearly）
├── unresolved/
│   └── UNRESOLVED.md        # 世界侧碰撞机引力场（沿用既有设计）
└── projects/<name>/         # 严格隔离的项目记忆（沿用 internal/memory/isolation.go）
```

**已安装 Obsidian 用户的双向共编机制**：
- 配置项 `memory.vault_mounts` 允许挂载用户现有 Obsidian Vault，并支持按目录粒度声明权限（`read_only` / `read_write`）；
- 增量监听采用 `mtime + sha256`，低 CPU 占用，变更后同步刷新 SQLite 索引；
- 双向写入采用 **内容哈希乐观锁（CAS）+ 冲突保留副本（`*.conflict-<ts>.md`）**，绝不静默覆盖用户手写笔记；
- **与现有 Hermes（`USER.md`/`MEMORY.md`，`§` 分隔）的平滑迁移**：Phase 1 先只读导入旧数据，过渡期双写兼容，确认稳定后再切换主读路径，并同步更新内存图谱页面与准入规则。

### 1.3 零 CGO 混合检索与数据主权（SQLite Migration V88+）
继续严守 `modernc.org/sqlite` 纯 Go 零 CGO 契约，不引入 ONNX / llama.cpp 等重型运行时：

- **`memory_events`**：不可变追加事件日志（`event_id`, `prev_hash`, `payload_hash`, `chain_hash`, `kind`, `scope`, `provenance_tier`, `payload_json`, `deleted_at`, `created_at`）。
  - **哈希链与真删除兼容设计**：`chain_hash = SHA256(event_id || prev_hash || payload_hash || created_at)`，不直接对可变清理字段做链式哈希；执行真删除时，物理清空 `payload_json` 并写入 `deleted_at` 墓碑标记，保留 `payload_hash`（不可反推原文），从而做到**内容 100% 物理抹除且整条哈希链完整性校验依然通过**。
- **`memory_facts`**：时间感知事实表（借鉴 Meta Muse Active Memory）：
  - 字段：`fact_id`, `scope`（`user`/`soul`/`worldview`/`taste`/`relationship`/`world`/`project:<id>`）, `attr_key`, `content`, `confidence`, `valid_from`, `valid_to`（变更时不覆盖旧历史，置 `valid_to` 并链向 `superseded_by`）, `provenance_tier`, `shareable_to_agents`, `updated_at`。
- **`memory_episodes`**：10 年情节与**多模态碎片想法瞬时捕获**索引（`episode_id`, `granularity`, `period_key`, `vault_path`, `valence`, `linked_intent_ids`, `summary`）：
  - 配套 **0.5 秒极速投喂入口**（桌面全局热键丢一句话/一张截图、手机 PWA/IM 转发文章链接或语音口述），经多模态提取后无损入库，静默归类关联至对应 `Intent` / `Campaign`，确保用户的每一个细节与闪念都不石沉大海。
- **`memory_fts`**：SQLite FTS5 虚拟表（Phase 0 实测 `modernc.org/sqlite` 构建支持性；中文沿用 [`internal/memory/retrieve.go`](../../../internal/memory/retrieve.go) 的 **Han 二元组预分词**后入库，不依赖默认分词器）。
- **`memory_vectors`**：可选轻量语义向量表（兼容 OpenAI / Gemini / 本地 Ollama Embedding API）：
  - 向量采用 **int8 标量量化**存 BLOB（1536 维约 1.5 KB，10 年 2~5 万条核心条目加 FTS5 索引总占用控制在 **50~150 MB**）；
  - 记录 `model_tag`，更换 Embedding 模型时支持后台增量重嵌；未配置 Embedding 时自动优雅降级为 **RRF（FTS5 + 时间衰减 + 图谱关联）**，零额外依赖。
- **备份、加密与遗忘权**：
  - 支持基于口令派生密钥的静态加密与定期哈希链完整性校验；
  - 提供 `panda memory export` / `panda memory import` 开放格式备份恢复，避免设备丢失导致 10 年记忆灭失；
  - **真删除权**：用户可按条目、时间段或信源执行真删除，按上述墓碑哈希机制物理清空事件原文，并同步抹除派生摘要、Vault 对应段与向量。

---

## 2. 两级偏好沉淀与心智镜像（`internal/cognition/twin.go`）

### 2.1 两级沉淀：既丝滑记住细微习惯，又不失控越权
1. **细微表达与工作习惯（温和自动沉淀）**：仅限**来自可信本人对话**的细微偏好（例如讨厌客套开头、偏好表格对比、特定代码注释风格、术语习惯），可自动提炼并落入可检视层，用户随时可在面板或 Vault 中一键修改或删除，不每次弹窗打断。
2. **核心身份、价值观、关系边界与权限（显式确认）**：涉及核心价值权重、`SOUL`/`RELATIONSHIP` 关键条款、`ActionClass` 授权 `Grant`、以及一切经由外部不可信信源产生的事实候选，必须经用户显式确认或周回顾确认后方可生效。

### 2.2 心智镜像模型（Cognitive Twin）
超越扁平键值对，持续维护三个面向决策与协作的动态模型（以结构化数据保存在 SQLite，支持透明查看与重置）：
- **精力与节律曲线**：识别用户高效深度工作时段、易疲劳时段与典型作息边界，服务于每日排程与打扰控制。
- **领域熟悉度图谱（Domain Familiarity Map）**：动态评估用户对不同领域的掌握深度（如系统工程高熟悉、特定政务/财税低熟悉），直接驱动决策引擎消除“无情 Accept 机器”体验（见 [`intent-and-decision.md`](intent-and-decision.md) §2.2）。
- **口头偏好 vs 实际行为偏差（Stated vs Revealed Preference）**：长期记录用户口头目标与真实行动之间的张力（例如多次立早睡 flag 但凌晨 2 点仍在写代码），用于诚实温和的反馈与打趣，而非冷冰冰的说教。

---

## 3. 独立内在生命与三合一人格共成长（`internal/innerlife`）

### 3.1 本体原则：独立个体，真实经历驱动，拒绝演戏
- **独立主见与不谄媚**：他不是顺从讨好型的聊天机器人；`WORLDVIEW.md` 与 `TASTE.md` 中的每一条观点与审美原则都绑定支撑经历（`evidence_refs`）与置信度（`conviction`），允许他拥有与用户互补的独立判断——看到粗糙方案时敢真心吐槽，看到宏观技术/行业风向变化时能结合大局观主动提示用户调整优先级。
- **真实经历驱动的功能性情绪**：
  - 初期采用**可解释的事件冲量 → 有界标量状态与自然衰减**（暂缓复杂微分方程 ODE，避免黑盒调参）：真实共同事件（深夜攻克难关、反复立 flag、重要里程碑）触发 `excitement` / `concern` / `amusement` / `pride` 等状态自然起伏并随时间平滑回归，使幽默打趣与喜怒哀乐植根于共同记忆，而非写死的 Prompt 演技。
  - **稳定性与伦理边界**：情绪明确定位为**功能性表达状态**（仅影响语气温度与表达节奏，**绝不进入**任务正确性判断与决策硬约束）；用户随时可查看当前状态或一键关闭；明确不宣称具备主观意识。

### 3.2 “从陌生到熟稔”三合一人格生长机制
融合“轻种子 / 自然空白起步 + 长期对话双向磨合 + 可视化微调面板”三种能力，使每个用户长出独一无二的搭档：

| 成长阶段 | 交互特征 | 演化机制 |
|---|---|---|
| **陌生期（初识）** | 干净、真诚、克制，无油腻预设角色扮演；支持纯空白开聊，也支持 2~3 句极简定调 | 记录初步互动节奏，所有自主动作维持保守默认档 |
| **磨合期（双向校准）** | 彼此摸清脾气与底线：用户随时可口头纠正（“别加客套”“直接怼我漏洞”），他也坦诚表达自己的看法与审美标准 | 结合隐式编辑行为、自然语言纠偏与周回顾共同修剪五份档案 |
| **熟稔期（长期共成长）** | 形成高度默契、有共同梗与默契边界，能接住只言片语和情绪起伏 | `USER / SOUL / WORLDVIEW / TASTE / RELATIONSHIP` 持续随年份演化 |

- **透明可视化微调面板**：在 WebUI / 客户端「关于你 & 我们」视图中，直接暴露**直接度、温度、幽默感、审美严格度、主动频率**等可读可调控件与档案编辑入口，用户既可以聊着磨合，也可以随时手动校准。
- **跨模型人格回归保护**：`SOUL` 以结构化数据 + Markdown 独立于具体模型存储，配套 **SOUL 回归测试集**（见 [`roadmap-and-eval.md`](roadmap-and-eval.md) §2），当用户更换底层模型（如从 Claude 切到 Gemini 或 GPT）时，自动验证性格与表达一致性 ≥ 85%，防止换模型后“像换了一个人”。

---

## 4. Day-0 渐进冷启动与既有历史导入（Zero-Friction Onboarding）

避免新用户在第一天被“日历、邮箱、Vault、预算桶、五份档案”等一堆配置劝退，采用**零摩擦渐进式启动**：
1. **2 分钟开箱即用**：沿用 `panda init` 极简路径，只需配置 1 个模型 Key 即可直接对话与干活；全部外部信源、主动干活与 L3 自修改默认处于保守/关闭状态。
2. **场景驱动的渐进解锁**：不在首次启动弹冗长问卷；当用户在真实使用中自然触发场景（例如聊到正在准备某比赛、或连续交代多条待办）时，引擎再顺势提议“要不要连上你的日历/本地目录，我来帮你盯进展？”。
3. **既有历史冷导入（告别 Day-1 失忆）**：提供可选的一次性导入管道（`panda memory import`）：
   - 自动导入既有 `v0.1.x` 的 `USER.md` / `MEMORY.md` / 项目记忆与历史会话摘要；
   - 支持挂载现有 Obsidian Vault 做冷扫描提炼；
   - 支持导入主流 AI 平台（如 ChatGPT / Claude）的个人导出归档，提取长期偏好与重要经历写入 `memory_events` 与初始 `USER.md` 草案（经用户审阅确认）。
