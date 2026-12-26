# OpenPanda v0.2.0 架构设计总纲：下一代个人认知与行动引擎

> **文档状态**：v0.2.0 的五份实施计划已在本机完成并通过门禁，尚未打 tag 或发布；更远期的 North Star 能力仍按设计文档推进。当前能力、验证范围与发布边界见 [`docs/status.md`](../../status.md)。

## 1. 为什么从 v0.1.x 迈向 v0.2.0

OpenPanda `v0.1.x` 已经构建了扎实的底层执行内核：纯 Go 零 CGO 单二进制（~40 MB 常驻内存）、Ed25519 + 逐会话 AEAD 的 P2P 网格（WS + 密封 UDP/DTN）、OS 沙箱、分级审批、worktree 隔离、10+ Agent 适配器、6 大 IM 通道（微信/飞书/钉钉/企微/QQ/Telegram）以及桌面/硬件参考驱动。

但在产品层面，`v0.1.x` 将自身定位为“纯调度器”，在日常高频使用中存在四个结构性断层：
1. **缺少替换原生工具的理由**：对于 90% 的单机日常任务，在 Claude Code / Codex / ChatGPT 前面增加一层纯调度，只增加了延迟和心智负担，而没有提供比直连更懂用户、更省心的结果。
2. **记忆太薄、周期太短**：现行 `USER.md`/`MEMORY.md` 仅为几 KB 扁平文件与内存 BM25-lite 词匹配，每日日志在 90 天后被删除，无法承载覆盖 10 年以上的个人记忆与细微偏好特调。
3. **缺少独立主体性与主动干活能力**：仅靠人下指令才推进；现有碰撞机（`internal/memory/collider.go`）在生产侧尚未接通模型与 `OnDream` 触发链路。
4. **交互偏极客运维台**：缺乏电脑随时唤出、手机无感协作的陪伴式体验。

对标四类代表性外部产品的启示：
- **Dot（已于 2025.10 关停）**：极致的长期记忆与陪伴感，但纯云端闭源导致停服即失忆，且只会聊天无法执行本地工作。
- **小豆（字节豆包）**：被动感知用户正在推进的事务（如自动搜索比赛红头文件、追踪赛区确认并推送），但没有电脑端，无法进入本地真实工作流替用户干活。
- **Meta Muse / Grok Bot**：分别验证了时间感知记忆（区分永久偏好与过时状态）与持久工作规则沉淀的价值，但受限于各自生态围墙。
- **ego-lite（`ego-browser`）**：验证了本地浏览器人机共驾范式——共享真实登录态、隔离 `TaskSpace`、语义快照与 `handOff()` 平滑交接，远胜云端黑盒沙箱。

## 2. 核心定位与本体论（双层一体）

`v0.2.0` 将 OpenPanda 重塑为**跑在用户自有设备网络上的下一代个人认知与行动引擎（Neuro-Symbolic Personal Cognitive & Action Engine）**：

- **本体定义**：他不是用户的傀儡，而是一个**与用户共同经历多年的独立智能个体**——有自己的想法、世界观、大局观、审美品味与真实经历驱动的功能性情绪；他在信息带宽与推演能力上强于人类，扎根用户本地真实生产生活，能替用户完成绝大部分工作并主动推进。
- **双层一体架构**：
  - **前台**：用户每天打开的个人认知与行动引擎（10 年记忆、三合一人格共成长、反劫持决策、跨十年长程战役、主动预制干活）。
  - **后台**：完整复用 `v0.1.x` 的 P2P 多设备网格、10+ Agent 适配器、OS 沙箱、审批与签名审计链，作为他的“神经与手脚”。
- **神经-符号混合内核**：
  - **Go 确定性符号内核（0 Token 连续运转、可观测、抗漂移、防劫持）**：维护不可变事件日志、时间感知记忆索引、统一 `Intent` 状态机、硬约束求解器、双域污点传播、`ActionClass/Grant` 授权、三独立预算桶与单主脑租约围栏。
  - **LLM 神经涌现层（薄宪法厚认知，模型无关）**：负责高维语义理解、潜台词共情、幽默打趣、审美批评与战略推演；基础模型每升级一代，整个引擎的智能同步提升，不被僵化流程锁死。
- **架构决策记录（ADR-001：双源关切与统一三层自进化）**：
  - **双源关切**：早期设计曾排斥“个人助理”叙事，仅面向纯基础设施与宏观问题碰撞。`v0.2.0` 正式确立以**超级个人助理**作为内核的“第一辆车”，同时保留原有“世界侧碰撞机（撞跨界问题与宏观灵感）”，将其与新增的“用户侧关切与主动推进”作为统一 `Intent` 池的两个独立来源，分别计数与分配预算。
  - **统一 `v0.2.0` 自进化内涵（与既有 `internal/self/` 合一）**：`v0.2.0` 延续并升维了原路线图的“自进化”主题——不断迭代 10 年记忆与人格属于 **L1 认知自进化**，沉淀版本化技能与工作流属于 **L2 能力自进化**，而基于既有 [`internal/self/`](../../../internal/self/) 修改 OpenPanda 本体源码则是最高门槛、唯一真正“修改自身”的 **L3 内核自修改**（详见 [`self-evolution.md`](self-evolution.md)）。

## 3. 总体架构图

```mermaid
flowchart TB
    subgraph Clients["多端交互（1套响应式前端 + 独立轻外壳 + 6大IM）"]
        Desk["电脑端 · 独立轻外壳\n(托盘 / 全局热键 / 原生通知)"]
        Mob["手机端 · 响应式 PWA + Web Push + 6大IM\n(后期可选 Capacitor 原生封装)"]
        Net["分层接入：局域网直连 · BYOS(VPS/Tailscale/Tunnel) · 复用 transit 盲中继扩展"]
    end

    subgraph Senses["感官层：全息被动信源总线（internal/intake 扩展）"]
        Cal["日历 & 提醒 (EventKit / ICS / CalDAV)"]
        Mail["邮件 / 信箱 (IMAP 只读)"]
        Dev["GitHub / 网页公告 / 宏观视野订阅 (RSS/论文/趋势)"]
        Docs["本地知识库与活跃目录 (Obsidian / 工作区)"]
    end

    subgraph SecurityGate["安全边界：双域隔离 & 三级隐私出域 & 三预算桶"]
        SenseDomain["感知域 Sensing\n(读不可信原文 → 只产出类型化结构\n禁写 / 禁外发 / S0永不出域)"]
        ActDomain["行动域 Acting\n(只读净化摘要 + 已确认记忆\n按 ActionClass + Grant 授权执行)"]
    end

    subgraph Brain["神经-符号混合认知内核（主脑节点独占写 · 副本只读）"]
        Mem["1. 10年不可变日志 & 分形 Vault\n(FTS5 + 可选 int8 向量 · 兼容 Obsidian)"]
        Soul["2. 独立内在生命 & 三合一人格\n(USER / SOUL / RELATIONSHIP / WORLDVIEW / TASTE)"]
        Intent["3. 统一 Intent 引擎\n(Concern → Campaign → Task · 复用 goal/plan)"]
        Decision["4. 反劫持决策引擎\n(生存/人情/期权硬约束 · 动态收敛 · 异构魔鬼代言人)"]
        Feedback["5. 隐式为主反馈 & 主动出口\n(行为推断 · 漏报检测 · 30秒周回顾)"]
    end

    subgraph Work["本地四维真实 Work Engine + 认知分身"]
        W1["① 软件工程 & 跨机算力 (BriefCompiler · worktree · 4060)"]
        W2["② 人机共驾浏览器 (BrowserDriver: ego-browser / CDP)"]
        W3["③ 本机电脑操控 (Computer Use: Accessibility + 视觉兜底)"]
        W4["④ 文档成品 / 每日排程 / 认知分身 / 语音与边缘外设"]
    end

    Desk & Mob --> Net --> Brain
    Senses --> SenseDomain --> Brain
    Brain --> ActDomain --> Work
    Work -- "可验证成品 & 审计回执" --> Brain
```

## 4. 文档导航

| 文档 | 核心范围 |
|---|---|
| [`personal-agent-acceptance.md`](personal-agent-acceptance.md) | 开发分支的任务接管、首次对话、主动工作与真实 Harness 联调验收 |
| [`memory-and-innerlife.md`](memory-and-innerlife.md) | 10 年不可变事件日志与分形摘要、开放本地 Vault 与 Obsidian 安全双向共编、零 CGO FTS5/int8 混合检索、心智镜像、独立内在生命（世界观/大局观/审美/情绪）与三合一人格共成长 |
| [`intent-and-decision.md`](intent-and-decision.md) | 统一 `Intent` 模型（`Concern → Campaign → Task` 跨十年长程战役）、反劫持决策引擎（生存底线/人情与非对称期权硬约束、反 Accept 机器动态收敛、异构魔鬼代言人） |
| [`sensory-work-and-proactive.md`](sensory-work-and-proactive.md) | 三层无缝能力栈与 `BriefCompiler`、全息被动信源总线、本地四维 Work Engine（代码算力、`BrowserDriver`/`ego-browser`、Computer Use、文档交付与每日排程）、认知分身、主动预制干活闭环与低摩擦双向反馈 |
| [`security-brain-and-clients.md`](security-brain-and-clients.md) | 双域执行防注入、`ActionClass/Grant` 与承诺账本、云端模型必然参与下的三级隐私与出域账本、三独立预算桶与单模型兼容、单主脑租约与副本架构、多端体验与分层远程接入 |
| [`self-evolution.md`](self-evolution.md) | 统一三层自进化体系：L1 认知记忆进化、L2 技能工作流进化（零编译）、L3 本体代码自修改（最小变更半径、防污染触发、安全宪法 `CriticalPathPrefixes` 扩展与 `panda.release` 永驻兜底） |
| [`intelligence-and-verification.md`](intelligence-and-verification.md) | 智能侧机制与可证伪验证：偏好理解管线、决策回放校准、长程战役状态机、分身边界、想法质量门禁、盲评对照，以及故障转移/真删除/限流等工程修补（覆盖其他文档中的冲突条款） |
| [`roadmap-and-eval.md`](roadmap-and-eval.md) | Phase 0（2 周验证）→ Phase 4 务实路线图、明确暂缓清单、Eval 工具箱与硬门禁、仓库代码/文档/迁移流程契约清单 |

## 5. 核心需求覆盖对账表

| 设计目标 | 对应规范 | 目标阶段 |
|---|---|---|
| 比直连底层 Agent 更强：原生秒办 + 记忆特调编译注入 + 异步精修交付 | [`sensory-work-and-proactive.md`](sensory-work-and-proactive.md) §1 | Phase 1–2 |
| 10 年+ 超长记忆、低占用（50~150 MB）、记住细微偏好、无 Obsidian 也能用且兼容双向共编 | [`memory-and-innerlife.md`](memory-and-innerlife.md) §1–§2 | Phase 0 / 2 |
| 独立个体：性格、世界观、大局观、审美品味、喜怒哀乐、打趣与从陌生到熟稔三合一共成长 | [`memory-and-innerlife.md`](memory-and-innerlife.md) §3 | Phase 2 |
| 跨数月到数十年的长程目标推进（非连续执行但持续推进、停滞铺路、漂移复核） | [`intent-and-decision.md`](intent-and-decision.md) §1 | Phase 1 / 3 |
| 适合用户的最优解：反甩锅/Accept 机器、保护人情与非对称期权、防污染劫持 | [`intent-and-decision.md`](intent-and-decision.md) §2 | Phase 1 / 3 |
| 不只 Chat 更会 Work：代码/4060 算力、`ego-browser`、Computer Use、成品文档、每日排程、认知分身 | [`sensory-work-and-proactive.md`](sensory-work-and-proactive.md) §3–§4 | Phase 1–2 |
| 全息被动信源 + 隔离区主动预制干活（超越小豆的本地闭环）+ 隐式为主双向反馈 | [`sensory-work-and-proactive.md`](sensory-work-and-proactive.md) §2, §5–§6 | Phase 1 / 3 |
| 云端隐私最小化与出域账本、双域安全、单模型与三预算桶、单主脑租约、多端与 BYOS | [`security-brain-and-clients.md`](security-brain-and-clients.md) §1–§5 | Phase 0–4 |
| 统一三层自进化：L1 记忆人格迭代 + L2 技能沉淀 + L3 安全受控的本体代码自修改 | [`self-evolution.md`](self-evolution.md) §1–§4 | Phase 2–4 |

## 6. 已拍板决策（Resolved Decisions）

详见 [`adr-001-v0.2.0-north-star.md`](adr-001-v0.2.0-north-star.md)：

1. **主脑故障转移默认策略（已修订，见 [`intelligence-and-verification.md`](intelligence-and-verification.md) §8）**：默认改为**手动确认切换**，自动模式需显式开启且要求副本日志零落后；原方案为**自动故障转移**（主脑离线超过阈值 `T` 且副本满足近期同步新鲜度门槛时，自动 `epoch + 1` 接管以保障 7×24 不断档；旧主脑重连发现 `epoch` 落后后自动降级为只读副本并回滚未确认草稿；设置中保留“仅手动确认切换”选项）。
2. **电脑端软件起步形态（已拍板）**：采用 **“PWA 安装 + 轻量原生托盘/全局热键 helper”** 起步，保持核心 `panda` 二进制零 CGO、最低维护成本与最快交付。
