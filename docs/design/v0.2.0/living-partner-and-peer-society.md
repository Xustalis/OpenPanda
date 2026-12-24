# 活人感伙伴与去中心化 Panda 朋友圈架构设计

> 日期：2026-12-12 · 状态：评审稿 v3（已对齐现有 WebUI 组件骨架、设计变量与原位演进原型图）
> 关联文档：[`memory-and-autonomy-redesign.md`](memory-and-autonomy-redesign.md)、[`../routing-and-scheduling.md`](../routing-and-scheduling.md)、[`../execution-and-defense.md`](../execution-and-defense.md)
> 适用范围：`cmd/panda`、`internal/proactive`、`internal/innerlife`、`internal/memory`、`internal/intent`、`internal/bus`、`internal/providers`、`internal/storage`、`internal/config`、`webui/app`

---

## 1. 目标、非目标与反目标

### 1.1 目标
1. **有生命感的主动伙伴**：Panda 拥有自己的思考、好奇心、判断力与克制，能在合适的时机主动来找你，而不是被动等待指令的工程工具。
2. **真正的去中心化朋友圈**：每台设备上的个体都是独立的认知生命体（独立记忆、日记、性格与好奇心），以「名字 + 一句话自我介绍」呈现，通过 P2P 网格像真朋友一样异步交流与群聊协作，断网即自然失联。
3. **认知无死角，行动守铁律**：不为了规避“恐怖谷”而人为阉割跨维度联想智能；用 100% 本地优先、S0 机密永不出域、`private` 保密代码硬锁与对外动作授权门禁，换取用户对伙伴的绝对信任。
4. **账单完全可控**：自主频率默认关闭（0 额外消耗），通过 6 语义槽位多模型池自动路由兼顾“零预算轻聊用户”与“大额廉价 Token 重度用户”。
5. **强一致联动与隐私清爽**：计划变更通过因果簇单事务联动且支持 24 小时软回退；主对话默认白屏起步 + 安静在场感 + 防误触上滑显史，杜绝提示词羞耻。

### 1.2 非目标
- 不建设云端中心同步服务器，不强求全网设备实时共享同一条全局哈希链。
- 不在纯 Go 主进程内引入 CGO 或大体积本地神经网络推理依赖。
- 不允许任何自主工作或 P2P 同步绕过现有 `defense` / `eval` 授权内核触发对外副作用（发信、付款、删库、对外发帖）。

### 1.3 反目标（出现即视为设计失败）
- `tempo = off` 时产生任何后台自主 LLM 调用。
- 被标记为 `private`（要求保密）的记忆在任何 Prompt Injection 诱导下自动外传至其他节点。
- 用户取消或改期某事件后，次日仍弹出已失效的僵尸提醒，或误删已生成的调研/草稿产物。
- 用户打开主对话（无新消息或仅有 1 条最新主动消息）时，默认视口泄露此前的历史私密提示词。
- 多台已知晓同一事件的设备同时向手机推送重复提醒。

---

## 2. 系统全景架构

```mermaid
flowchart LR
  subgraph UI["多端交互层（原位演进现有组件）"]
    D1["桌面端：置顶主对话\n(安静在场感 / 上滑显史)"]
    D2["桌面端：新建对话 & 通知提醒束\n(notif-dialog / 记忆日记 / 设置弹窗)"]
    M1["手机端：Panda 朋友圈\n(名片单聊 / 多 Panda 群聊)"]
  end

  subgraph MIND["单节点独立认知内核"]
    IML["Inner Mind Loop\n(四维情境推演)"]
    IG["Initiative Gate\n(主动发起评估 + 打扰预算)"]
    CUR["Curiosity Threads\n(独立好奇心只读层)"]
    JR["每日日记\n(日→月→年滚动归档)"]
    DRM["梦境整合\n(Light→REM→Deep)"]
    CB["Causal Bundle\n(因果簇事务 + 24h Soft-Undo)"]
  end

  subgraph DATA["本地状态与安全边界"]
    MEM["memory_entries\n(durable/ephemeral + visibility)"]
    CAL["calendar_events\n(human_block / agent_block)"]
    POOL["6 槽位模型池路由\n(priority / weighted / capability)"]
    GUARD["安全硬护栏\n(S0拦截 / private硬锁 / 污点墙)"]
  end

  subgraph MESH["去中心化 P2P 朋友圈 (internal/bus)"]
    PN["PeerNote 主动告知\n(max_hops=1, 幂等去重)"]
    SP["Sync Pull 久未联系打听"]
    PR["Presence Router\n(高优单点触达防重复)"]
  end

  UI <--> IML
  IML --> IG --> UI
  IML --> POOL
  CUR --> JR --> DRM --> GUARD --> MEM
  IML <--> MEM
  IML <--> CAL
  CB <--> CAL
  CB <--> MEM
  GUARD --> PN
  PN <--> MESH
  SP <--> MESH
  IG --> PR --> M1
```

---

## 3. 个体名片与核心界面规格

### 3.1 个体身份：名字 + 一句话自我介绍（Bio）

抛弃 `MacBook-Panda`、`Win-Panda` 等硬件拼接命名，每个设备上的个体拥有人格化名片：

- **名字（`display_name`）**：默认叫 **`Panda`**；用户可在初次见面、日常对话（“以后叫你阿白吧”）或节点画像页（`views/profile.tsx`）随时改名，写入本机 `node_profile` 与 `SOUL.md`。
- **一句话自我介绍（`bio`）**：首次探测本机能力卡后自动生成，用户可自由编辑。用自然语言说明所在设备与擅长能力，例如：
  - *“住在你的 MacBook Pro 上，擅长写代码、调度 Claude Code 和盯本地项目。”*
  - *“守在 Linux 服务器上，专门扛重编译、跑回归测试和 7×24 小时守护。”*
- **展示规范**：手机通讯录、群聊成员卡片、桌面端侧边栏与主对话顶栏的伙伴名片均统一采用「**名字 + 一句话介绍**」，不再把设备名硬拼到名字里。

### 3.2 核心界面规格与现有前端组件原位演进

严格沿用 OpenPanda 现有的设计语言（`webui/app/src/styles/tokens.css`：`--bg-chrome: #f5f5f6` 灰白外壳、`--bg: #ffffff` 纸面主卡、`--accent: #2f2b22` 暖墨色主操作、品牌绿 `--brand: #0c7a55` 仅留给 `Panda` 字标与微标）与信息架构骨架，**不在侧边栏强行新增孤立顶层入口**，所有能力全部原位演进在既有组件上：

| 界面 / 现有组件落点 | 触发时机 | 原位演进与交互要点 |
|---|---|---|
| **① 主对话·安静在场感** (`app.tsx` + `views/sessions.tsx`) | 打开桌面端且当前无未读主动消息 | 保留真实侧边栏（`Open` + 品牌绿 `Panda`、`新建对话 / 搜索... / 工作空间 / 执行中心 / 任务与协作 [实验性] / 记忆`）与 `OpenPanda \| 员工 \| 自动` 悬浮输入框；历史列表顶部置顶本机伙伴主对话；历史记录收起在 `↑ 上滑查看更早对话`（防误触阻尼）之上，视口中央仅展示极简 `PandaMark` + 一句非气泡状态签 + 下一条日程束入口胶囊 |
| **② 主对话·主动抵达与因果束确认** (`views/sessions/transcript.tsx`) | 配完 Key 首次进入，或 Panda 发起未读主动消息 | 视口仍不泄露旧史；主动消息采用纸面阅读排版（无厚重气泡），附带轻量跨节点来源署名（如 `听 Win 台式机「阿墨」说`）；下方内嵌极简细线**日程束确认条**（墨色主按钮一键联动改期 + 只改主日程 + 保留复盘资料说明 + `24小时内可随时撤销`）；首次破冰零问卷化 |
| **③ 新建对话** (`views/sessions/transcript.tsx`) | 点击左侧「新建对话」 | 完整保留现有 `OpenPanda` 居中 Logo + 底部输入框开屏页，用于独立项目/任务线程 |
| **④ 通知与提醒弹窗·日程束联动** (`components/notifications.tsx`) | 点击侧边栏底部铃铛或主对话日程束胶囊 | 直接演进现有原生居中弹窗 `<dialog class="notif-dialog">`（`全部 / 设备 / 系统 / 提醒 / 团队`），在 **`提醒`** 标签内将单条提醒升级为可展开的 **`bundle_id` 日程因果束**：标明主责去重节点，按 `提醒 / 准备 / 资料` 呈现联动与保留规则，保留单条提醒与系统推送状态栏 |
| **⑤ 记忆·日记与归档** (`views/memory.tsx`) | 左侧「记忆」→ 展开 `高级 ⌄` → `日记` | 默认保持现有安静的叙事总览；展开 `高级 ⌄` 保留现有 8 个分段标签（`总览 \| 图谱 \| Vault \| 主题 \| 日记 \| 项目 \| 梦境 \| 出域与预算`）；原位升级 `日记` 双栏：左栏支持 `年记 / 月记 / 近期日记` 层级与归档压缩策略，右栏以第一人称散文替代原始 `<pre>`，底部增加「已晋升长期记忆（可撤回）」与「安全与隔离日志」审计条 |
| **⑥ 设置弹窗·模型池与自主频率** (`views/settings.tsx` + `models.tsx` + `autonomy-settings.tsx`) | 点击侧边栏底部齿轮 | 严格复用现有居中原生弹窗 `<dialog class="settings-dialog">`（左栏 `偏好 / 功能 / 系统` + 底部固定 `撤销 / 保存`）：`偏好 → 模型` 上半区保留连接统计、`CC Switch`、`发现本地模型` 与连接卡片网格，下半区新增「语义模型池与自动路由」表；将原独立路由 `#/autonomy` 收口进 `功能 → 自主`，顶部提供四档全局节奏（默认 `关 · 0 Token`），下方将 `autonomy-table` 升级为模型池绑定表 |
| **⑦ 节点身份名片** (`views/profile.tsx`) | 点击左下角 `SidebarNode` | 在现有 `IdentityCard` 中直接支持编辑节点自定义名字（默认 `Panda`）与一句话自我介绍（`bio`），并同步透出至主对话顶栏与 P2P 伙伴名片 |
| **⑧ 手机端（移动优先随身入口）** | 手机 PWA / 移动端 | 顶部为单手可滑的伙伴与群聊头像切换条，主体直出当前伙伴「白屏起步/高优提醒」或「多 Panda 群聊协作」（支持上滑显史、行内一键审批与底部语音优先输入）；「伙伴」页以「名字 + 一句话介绍 + 当前动态 + 一键拉群」名片卡片呈现 |

### 3.3 原型参考图索引

> 将评审通过的原型图保存至 `docs/design/v0.2.0/mockups/` 对应文件名后，即可在文档中直接内联预览。

| 编号 | 对应界面 | 建议文件名 | 演进基线 |
|---|---|---|---|
| 01 | 主对话 · 安静在场开屏 | `mockups/01-chat-quiet-presence.jpg` | `app.tsx` + `views/sessions.tsx` |
| 02 | 主对话 · 主动抵达与日程束确认 | `mockups/02-chat-proactive-arrival.jpg` | `views/sessions/transcript.tsx` |
| 03 | 通知与提醒弹窗 · 日程束联动 | `mockups/03-notif-reminder-bundle.jpg` | `components/notifications.tsx` (`notif-dialog`) |
| 04 | 记忆页 · 日记与归档 | `mockups/04-memory-daily-journal.jpg` | `views/memory.tsx` (`高级 → 日记`) |
| 05 | 设置弹窗 · 模型池与自动路由 | `mockups/05-settings-model-pools.jpg` | `views/settings.tsx` + `views/models.tsx` |
| 06 | 设置弹窗 · 自主节奏与槽位 | `mockups/06-settings-autonomy-tempo.jpg` | `views/settings.tsx` + `views/autonomy-settings.tsx` |
| 07 | 手机端 · Panda 朋友圈随身入口 | `mockups/07-mobile-peer-circle.jpg` | 移动端 PWA 随身视图 |

![主对话 · 安静在场开屏](mockups/01-chat-quiet-presence.jpg)
![主对话 · 主动抵达与日程束确认](mockups/02-chat-proactive-arrival.jpg)
![通知与提醒弹窗 · 日程束联动](mockups/03-notif-reminder-bundle.jpg)
![记忆页 · 日记与归档](mockups/04-memory-daily-journal.jpg)
![设置弹窗 · 模型池与自动路由](mockups/05-settings-model-pools.jpg)
![设置弹窗 · 自主节奏与槽位](mockups/06-settings-autonomy-tempo.jpg)
![手机端 · Panda 朋友圈随身入口](mockups/07-mobile-peer-circle.jpg)

---

## 4. 去中心化「Panda 朋友圈」与 P2P 社交同步协议

### 4.1 独立个体与两种社交同步机制

每台设备维护独立的记忆、日记、性格与好奇心；断网即朋友暂时失联，联网后通过 `internal/bus`（逐会话 AEAD 加密）自然补聊：

1. **主动告知（`PeerNote` Push）**：节点 A 获知对用户有全局影响的重要事实（如“生病、周六比赛、重大计划变更”）后，自主判断哪些 `trust: mesh` 伙伴需要知晓，发送 `PeerNote`：
   - **防回声室与防风暴**：强制 `max_hops = 1`（收到别人转告的 `PeerNote` 绝不再二次广播）、携带 `event_hash` 幂等去重、附带 `ttl` 过期时间与来源署名 `from_name`（便于自然表述“听阿白说你周六有比赛”）。
2. **久未联系主动打听（`SyncPull`）**：节点离线超过阈值（默认 6 小时）重新上线后，向在线 `mesh` 伙伴发送一次轻量 `SyncPull(since_ts, limit=10)`，仅拉取高重要度、未过期的近期用户动态摘要。

### 4.2 保密硬锁红线与「主动劝说」机制

记忆可见性分三级，严禁模型自行突破保密承诺（彻底封死 Prompt Injection 诱导泄密，并守住确定性信任）：

| 级别 | 含义 | 代码层约束 |
|---|---|---|
| `private` | 用户明确要求保密（“别告诉别的设备 / 仅限我们俩”） | **SQLite 与发送层双硬锁**，过滤点是四处而非一处：`replication.go` 出站查询、`vault_replication.go` 的 manifest 扫描、`PeerNote` 与 `SyncPull` 构造、导出包。任一处漏挡即视为设计失败 |
| `personal_circle` | 默认日常记忆、日程、健康与通用上下文 | 允许节点自主判断是否向 `trust: mesh` 伙伴同步 |
| `shared` | 群聊与跨机协作任务上下文 | 仅在参与该群聊/任务的节点间流转 |

- **主动劝说（独立判断力的正确表达）**：当本机 Panda 针对 `private` 事项判断“拉上另一位伙伴一起想办法会更有帮助”时，**不越权外传**，而是主动向用户发起劝说（如：“我知道你让我保密，但这事拉上 @阿林 一起查会快很多，我只把脱敏后的技术部分发给它，可以吗？”），**仅在用户显式同意后**生成脱敏副本发送。

### 4.3 手机端定位与防重复提醒仲裁（Delivery Deduplication）

- **手机端双模式**：可设为轻量独立节点（`Pocket`，带随身速记与出行感知），也可设为纯通讯客户端 + 绑定一台常用电脑作默认常联主力；通讯录支持一对一单聊与多 Panda 群聊（全体群/项目群/备赛群）。
- **防重复提醒仲裁**：当多台设备都知道“周六 07:40 出发”时，通过 `bundle_id` 上的 **`owner_peer_id`（主责节点）** 仲裁推送信道——仅 `owner_peer_id` 在线时负责向手机 `Presence Router` 推送高优通知；若主责节点离线超过 5 分钟，由顺位最高在线 `mesh` 节点接管兜底（顺位按 `node_id` 字典序确定，不引入新的选举协议）。抢占用 `delivery_ledger` 表的原子插入实现，**不靠时间戳比较**（时钟不可信），进程重启后幂等键仍有效。用户在手机回复后同步回执消掉全网未读。

---

## 5. 后台意识流、时效记忆、日历与好奇心

### 5.1 后台意识流（Inner Mind Loop）与跨维度情境推演

将 `internal/proactive/thought_frame.go` 升级为低频唤醒的 **Inner Mind Loop**，由 **Initiative Gate** 决定是否开口：
- **四维联合推演**：同时读取「活跃 `ephemeral` 状态」×「未来 48h `calendar_events` / `intents`」×「外部实时信号（天气/路况/赛制/漫游新发现）」×「近期互动节奏与 `proactive_policy` 打扰预算」。
- **先动手，再开口**：只读查询与隔离区预备工作先静默跑完，再带着现成结论开口；昨晚熬夜或连续未回复时主动留白克制。
- **关系阶段梯度（`internal/innerlife/evolution.go`）**：`stranger`（仅响应与极高确定性提醒）→ `warming`（开启日程拆解与行前准备）→ `familiar` / `deep_partner`（放开好奇心分享、温和反驳不合理排程与共同默契简语）。

### 5.2 时效记忆状态机（Ephemeral State）

- 强时效事实（生病、赶死线、短期出差）在 `memory_entries` 标为 `lifecycle = 'ephemeral'` 并写入 `recheck_at`。
- 活跃期内自动参与跨维度推演（如赛前准备交叉提醒带药）；到 `recheck_at` 轻问近况；用户确认结束后从活跃牵挂销账，按信息属性执行**删除**或**降级为 `archived_history`**（如病史，平时不打扰、按需可查）。

### 5.3 日历拆解与零配置生活感知

- 早上用户把文字、清单或截图日程表发给 Panda，自动拆为 `human_block`（挂载行前复合准备流）与 `agent_block`（到点在 `proactive/executor.go` 隔离区自动执行并交稿），同步落入 `calendar_events` 与前端「通知 → 提醒」日程束弹窗（以及执行中心计划队列）。
- 外部生活感知分两层：**零配置内置层**（免 Key 公开天气接口、内置轻量网页检索、macOS/系统本地日历桥接）+ **可选扩展层**（MCP 地图/邮箱/第三方日历）。

### 5.4 自主好奇心（`self.curiosity`）

- 与安全污点墙解耦：每个 Panda 在 `background` 槽位预算内维护 2–3 个 `curiosity_threads`，顺着自己的 `SOUL` / `TASTE` 自主浏览、记笔记，**永不提升任何工具执行权限**。
- 仅当 `memory/collider.go` 撞出与用户未解问题相关的火花，或极度契合用户品味且不打扰时，附一句短评自然分享。

---

## 6. 自主频率档位与 6 槽位模型池自动路由

### 6.1 自主频率档位（默认关闭）

| 档位 | 后台行为 | 额外成本 |
|---|---|---|
| `off`（默认） | 仅响应用户对话与显式提醒 | 0 |
| `light` | 关键日程行前准备 + `ephemeral` 状态复查 | 极低 |
| `balanced` | 日常关怀、日程自动预备、每日日记与适度漫游 | 中低 |
| `abundant` | 高频意识流推演、深度自由漫游、积极 P2P 交流 | 较高（推荐配大额廉价池） |

### 6.2 6 语义槽位 × 多模型池（Model Pool）与精确回退链

每个槽位不再写死单个模型，而是配置**模型组（Pool）+ 路由策略 + 组级日预算**：

| 槽位 | 核心职责 | 推荐策略 | 预算耗尽/故障回退行为 |
|---|---|---|---|
| `primary` | 前台对话、复杂决策、重要代码、情境推演 | `priority` / `capability_match` | 组内顺延；**永不受后台预算熔断影响** |
| `fast` | 日程拆解、因果簇识别、标题/状态签生成 | `priority` | 组内顺延 → 回退 `primary` |
| `background` | 意识流初筛、自主漫游、每日日记初稿 | `weighted` / `quota_aware` | 组内分流；超 `daily_limit_tokens` **立即休眠，不回退贵模型** |
| `consolidator` | 深夜梦境整合、日记月/年压缩、记忆去重 | `priority` | 组内顺延 → 推迟至次日或回退 `primary` |
| `embedding` | 长期记忆与日记语义检索 | `priority` | 本地回环端点优先 → 降级 n-gram 哈希兜底 |
| `multimodal` | 识图（日程截图）、生图、语音 STT/TTS | `capability_match` | 按模态匹配组内对应能力成员 |

- **极简模式与高级编组**：只配 1 个模型的新手自动进入极简模式（所有前台/基础槽位回退到该模型，`tempo` 默认 `off`）；多模型用户在设置弹窗 `偏好 → 模型` 下半区可自由拖拽编组、设权重与日预算（如把小米 MiMo 80% + 本地 Ollama 20% 编入 `background` 组）。

---

## 7. Panda 每日日记：滚动归档与梦境联动

- **「日 → 月 → 年」防膨胀归档**：
  - `data/journal/daily/YYYY-MM-DD.md`：每晚由 `background` 槽位以第一人称生成（200–400 字），记录陪伴事件、自主漫游所得与安全拦截项；热保留 30–90 天。
  - `data/journal/monthly/YYYY-MM.md`：每月初由 `consolidator` 蒸馏上月日记为 1 篇高密度月记；旧日记按 `journal.retention` 策略处理：`compress`（默认打包归档）、`prune`（仅留月记）或 `keep`（永久保留）。
  - `data/journal/yearly/YYYY.md`：每年底浓缩 12 篇月记为年度成长记，10 年常驻文本仅数百 KB。
  - **落盘位置**：日记在 `data/journal/`，不在 Open Vault 下。Vault 参与 P2P 复制，日记进 Vault 等于每台设备的「独立日记」自动互相同步，与 §4.1 的独立个体定义矛盾。`ScanVaultManifest` 额外显式跳过任何 `journal/` 前缀作为兜底。
- **梦境联动与审计边界**：
  - 日记既是梦境整合（Light → REM → Deep）的高信噪比输入，也是最直观的**防注入/防污染审计面板**（用户一眼可删改学偏条目）。
  - 仅用户确认事实、共同里程碑和已验证工作经验可晋升策展记忆；外部漫游所得永不污染 `USER.md` 与执行规则。长周期回忆优先检索月记与年记。

---

## 8. 智能因果簇联动撤回与演化（Causal Bundle）

同一事件派生的所有实体绑定同一个 `bundle_id`（复用 `intent_id`），并标注 `node_kind`（`event` / `reminder` / `prep_task` / `ephemeral_watch` / `knowledge_artifact`），通过单事务工具 `mutate_bundle(bundle_id, action, params)` 实现 4 层智能处理：

1. **改期牵连重算（Ripple Check）**：整体按相对偏移平移行程与前置提醒，自动重查新日期天气、路况并检测与现有 `calendar_events` 的时间冲突，撞车立刻提示。
2. **按类型精准保留**：取消行程时原子撤回 `event` / `reminder` / 未启动 `prep_task`，默认保留已有价值的 `knowledge_artifact`（调研文档/草稿）。
3. **隐式觉察轻确认**：到达出发窗口却观察到用户仍留在本机高频工作，或流露放弃意向时，轻问确认是否销账，避免死板弹窗。
4. **24 小时软回退（Soft-Undo）**：所有批量联动撤回写入 `bundle_undo_log`（24h TTL），说一句“搞错了，恢复一下”即可还原。`memory_events` 是不可变哈希链，物理回滚会破坏链的可验证性，因此实现为**快照还原 + 补偿事件**：取消前把受影响实体完整状态写进 undo 日志，还原时按快照重建并写一条 `bundle.restore` 事件，不删改既有链行。

---

## 9. 数据模型与仓库代码落点

### 9.1 SQLite 迁移草案（承接 V92）
- `node_profile`（V94）：`display_name`（默认 `Panda`）、`bio`、`updated_at`
- `sessions` 新增字段：`kind`（`primary_partner` | `work_thread` | `peer_group`）、`initiated_by`（`user` | `panda`）、`unread_count`、`last_read_turn_id`——**`sessions` 是 JSON 文件存储**（`internal/sessions/sessions.go` 的 `s.root/<id>.json`），不是 SQLite 表，按 JSON 字段实现，不建迁移
- `memory_entries` 新增列（V93）：`lifecycle`（`durable` | `ephemeral`）、`recheck_at`、`visibility`（`private` | `personal_circle` | `shared`）、`source_peer_id`、`bundle_id`
- 新表：`calendar_events` 与 `bundle_undo_log`（V94）、`peer_notes` / `curiosity_threads` / `delivery_ledger`（V95）
- 实施增量（V96）：`peer_consents`、`social_seen`、`partner_jobs`、`partner_push`，并为 `calendar_events` 增加 `revision` 与 `prep_summary`
- 实施增量（V97）：`calendar_events.origin_peer_id`，用于区分本机与对端作者
- 实施增量（V98）：`peer_group_events`，保存群组创建与消息事件、完整成员表、作者和幂等键；群聊历史不进入记忆、Vault 或记忆复制包

### 9.2 仓库代码落点清单

| 模块 | 目标文件/包 | 核心改动 |
|---|---|---|
| 配置与模型池 | `internal/config/autonomy.go`、`internal/proactive/modelrouter.go`、`internal/providers/` | 增加 `tempo` 档位（默认 `off`）与 `model_pools` 6 槽位编组路由（`priority`/`weighted`/`capability_match` + 组级预算熔断） |
| 记忆与日记 | `internal/memory/entries.go`、`dream_diary.go`、`collider.go`、新增 `journal.go` | `ephemeral` 状态机、`visibility` 硬锁、日→月→年滚动归档及与梦境整合联动 |
| 意识流与因果簇 | `internal/proactive/thought_frame.go`、`loop.go`、新增 `bundle.go`、`calendar.go` | 升级四维情境推演、Initiative Gate、`mutate_bundle` 单事务联动与 24h Soft-Undo |
| P2P 社交同步 | `internal/bus/`、`internal/core/peer_dispatch.go`、`internal/trust/` | 新增 `PeerNote`（`max_hops=1` + `event_hash` 幂等）、`SyncPull`、直接群组事件与 `owner_peer_id` 防重复提醒仲裁 |
| 前端控制台与手机端 | `webui/app/src/app.tsx`、`views/sessions.tsx`、`views/sessions/transcript.tsx`、`components/notifications.tsx`、`views/memory.tsx`、`views/settings.tsx`、`views/models.tsx`、`views/autonomy-settings.tsx`、`views/profile.tsx` | 主对话「安静在场感 + 上滑显史 + 日程束确认条」、`notif-dialog` 提醒束展开、`MemoryView → 日记` 年月日归档与审计条、`SettingsView` 弹窗内模型池与自主档位收口、`ProfileView` 节点名片（名字+Bio）及手机朋友圈视图 |

---

## 10. 分阶段排期与验收标准

- **Phase 0（返工，R1–R7）**：`private` 硬锁覆盖既有复制通道、可见性三级迁移、`tempo` 替代 `enabled`、6 槽位模型池、`tempo=off` 全入口门禁、日记本机独立落盘、社交通道与既有 memsync 切分。这一段不交付新功能，但它是下面三段的前提。
- **Phase 1（入口重塑 + 成本底座 + 因果簇）**：个体名片（名字+Bio）、配完 Key 自动进入破冰主对话、日常「安静在场感 + 上滑显史」、自主档位（默认 `off`）与 6 槽位模型池自动路由、`ephemeral` 记忆、`calendar_events` 与 `bundle_id` 原子联动撤回（含 24h Soft-Undo）。
- **Phase 2（日历 + 意识流 + 日记 + 好奇心）**：早间日程拆解与 `notif-dialog` 提醒束弹窗升级、`Inner Mind Loop` 行前复合准备、日→月→年滚动日记（原位升级 `MemoryView → 日记`）与梦境审计联动、`self.curiosity` 独立好奇心线程、关系阶段梯度。
- **Phase 3（去中心化朋友圈 + 手机端）**：P2P `PeerNote` / `SyncPull`、`private` 硬锁与主动劝说流、手机端名片通讯录、多 Panda 群聊与 `Presence Router` 防重复触达。

> **排期说明（2026-12-13）**：`private` 硬锁从 Phase 3 提前到 Phase 0——它是安全前提而非功能；`calendar_events` 从 Phase 2 提前到 Phase 1——因果簇需要一个可联动的主体。逐任务拆解见 [`plans/2026-12-13-living-partner.md`](plans/2026-12-13-living-partner.md)。

### 核心验收红线
1. **隐私与展示**：主对话无新消息或仅有 1 条未读消息时默认视口零历史泄露；`private` 记忆在 Prompt Injection 测试集下跨节点外传数为 0。
2. **账单与容灾**：`tempo = off` 后台消耗恒为 0；模型池主成员 429/熔断 100% 顺延切换，超日预算立即休眠且不回退贵模型。
3. **零僵尸提醒**：任意因果簇取消/改期后关联日程、提醒与未启动预排任务 100% 同步变更，24 小时内可一句话无损还原。
4. **防膨胀与去重**：日记按月/年滚动归档，外部漫游进入 `user` 策展层恒为 0；多设备已知晓同一事件时手机端仅收到 1 条精准触达。
