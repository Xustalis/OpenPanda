# 全息信源、本地四维 Work Engine 与主动干活闭环（v0.2.0）

> 所属规范：[`v0.2.0` 架构设计总纲](README.md) · 涉及包：`internal/intake/`、`internal/work/`、`internal/proxy/`、`internal/commander/`、`internal/proactive/`、`internal/askengine/`。

---

## 1. 三层无缝能力栈：让用户有理由替代直接开底层工具

1. **Layer 1 · 内置原生秒办技能（`internal/askengine/native_skills.go`）**：
   - 高频日常工作（联网深研与来源交叉验证、本地 Vault/Obsidian 读写整理、每日动态排程、碎片想法即时归档、待办与长程战役推进）由内建工具毫秒/秒级直办，避免每件小事都重型拉起外部 CLI。
2. **Layer 2 · 记忆与品味编译器（`internal/commander/brief_compiler.go`）**：
   - 升级 [`internal/memory/injector.go`](../../../internal/memory/injector.go)：派发任务给 Claude Code / Codex / Grok Build 等外部 Agent 前，本地编译 600~1200 tokens 的 `<cognitive_proxy_brief>`（保留 P1-23 数据围栏）。
   - **严格守住记忆隔离墙（[`internal/memory/isolation.go`](../../../internal/memory/isolation.go)）**：不破坏隔离，而是建立**白名单出口契约**——仅将明确标记为 `shareable_to_agents` 的工作习惯与审美规则（借鉴 Grok Bot：代码风格、测试约束、禁用项）以及**当前项目自身**的历史踩坑记录编入 brief，并同步扩展 `memorywall_test.go` 校验该出口白名单。
   - **效果**：通过 OpenPanda 调起的 Claude Code / Codex 天生带着你的项目记忆与工作规范，返工率显著低于直接裸开终端。
   - **任务后反向沉淀（Post-Task Distillation，借鉴 Grok Build 双向项目连续性）**：外部 Agent 完成任务并验收后，从其变更摘要与踩坑记录中提炼可复用的项目级惯例与按日工作日志，受项目隔离墙约束仅写回对应 `projects/<name>/MEMORY.md` 与项目日记（绝不越墙污染全局个人记忆）。
3. **Layer 3 · 异步总管交付精修（`internal/entry/summarize.go`）**：
   - 外部 Agent 或多机后台跑完并通过独立验收后，不再直接甩回杂乱终端日志，而是按 `RELATIONSHIP.md` 的默契风格先给结论、再附可复核证据与产出路径、最后只列出真正需要你拍板的关键分岔点。

---

## 2. 全息被动信源总线（扩展 `internal/intake`）

除用户主动对话外，外部信源是获取用户真实生活与工作上下文最丰富的渠道。将现有仅接 GitHub Webhook 的 [`internal/intake/event.go`](../../../internal/intake/event.go) 升级为**个人全息信源总线**，第一阶段全部选用**无需云端应用审核、只读优先**的本地或用户自有接入方式：

| 信源 | 接入方式（Phase 1 无需审核） | 典型价值 |
|---|---|---|
| **日历与提醒** | macOS EventKit / ICS 订阅 / CalDAV / 飞书自建应用 | 感知会议/截止日/考试比赛节点，驱动每日动态排程 |
| **邮件与信箱** | IMAP + 应用专用密码（只读 scope） | 识别比赛官方通知、截止日期、重要回信与协作阻塞 |
| **GitHub** | 复用现有 `internal/intake/github.go` | 感知 Issue / PR Review / CI 失败并触发隔离区修复 |
| **本地目录与 Obsidian** | `workspace_watch.go`（`mtime + sha256` 增量监听） | 察觉用户近期新建/高频编辑的目录与笔记（如正在筹备某比赛） |
| **定向网页公告监测** | `web_watch.go`（围绕活跃 Intent 创建） | 持续盯住比赛官网红头文件、赛区公示、开源 Release |
| **宏观视野订阅** | RSS / Atom / GitHub Trending / ArXiv / 关注主题列表 | 支撑独立世界观与大局观演化：行业风向变化时提醒调整战役优先级 |
| **6 大 IM 通道** | 复用现有 [`internal/channel/`](../../../internal/channel/) | 微信/飞书/钉钉/企微/QQ/Telegram 双向消息、文章/语音转发投喂与审批入口 |

- 所有 OAuth/IMAP 凭证存入既有 [`internal/security/key_vault.go`](../../../internal/security/key_vault.go)，支持一键吊销；
- 所有外部信源入站先经**本地 0 Token 确定性过滤**（白名单/关键词/关联活跃 Intent），过滤掉绝大部分噪音后，仅进入**感知域（Sensing）**做结构化提取（详见 [`security-brain-and-clients.md`](security-brain-and-clients.md) §1.1）。

---

## 3. 本地四维真实 Work Engine（Artifact-First，进入真实生产生活）

OpenPanda 坚持本地优先而非云端玩具沙箱，核心价值是**真正进入用户本地电脑与多设备工作流，产出可直接拿走的真实产物（代码分支、测试报告、下载好的文件、填好 90% 的网页表单、可提交文档与排好的日程）**：

### 3.1 工作面 A：软件工程与跨机算力
- 复用并放大既有优势：`BriefCompiler` 注入 + 隔离 `worktree` 多 Agent 并行协同（如 Claude Code 编写 + Codex 审查 + 自动执行 `make gate` 独立验收）；
- 重算力任务（模型训练、消融实验、重编译）经 P2P AEAD 网格透明派发至局域网/远端高性能节点（如 Windows RTX 4060 或 Linux 服务器）并回传结构化实验报告。

### 3.2 工作面 B：人机共驾浏览器（`BrowserDriver` 抽象 + 一等集成 `ego-browser`）
- 定义统一抽象接口 `internal/work/browser.go`（`BrowserDriver`），内置三种实现：**`ego`（一等首选）**、**`chrome-cdp`（标准兜底）**、**`none`**，配套契约测试与假驱动，避免单点绑死第三方 CLI 版本。
- 深度发挥 **`ego-browser`（ego-lite）** 的人机共驾范式：
  - 在隔离 `TaskSpace` 中共享用户真实登录态并行工作（不干扰用户当前活跃标签页）；
  - 使用语义快照（Accessibility Role / `@ref` / iframe / shadow DOM）稳定完成深度检索、官网红头文件下载、需登录态页面信息提取与表单预填；
  - **强安全边界**：任务级**域名白名单**，登录态站点默认**只读浏览**；凡涉及最终提交、支付、登录二次验证或 CAPTCHA，一律调用 `handOff()` 将已筹备 90% 的页面平滑交接给用户本人操作，绝不违规绕过。

### 3.3 工作面 C：本机电脑操控（Computer Use 生产化）
- 升级既有 [`drivers/panda-screen`](../../../drivers/panda-screen) 与 [`drivers/panda-input`](../../../drivers/panda-input)，构建 `internal/work/computer_use.go`：
  - 借鉴 Claude Code / Codex 的 Computer Use：**OS 辅助功能语义树优先（macOS Accessibility / Windows UIA）+ 局部视觉定位兜底**，稳定操作无 API 的本地桌面软件与跨应用文件流转；
  - **权限与隐私硬红线**：首次启用提供 macOS TCC（辅助功能/屏幕录制）分步授权向导；严格继承既有的“屏幕截取任务与输出仅 `mesh` 信任级内可见”规则；截图默认**本地即用即弃，不入记忆、不出域**。

### 3.4 工作面 D：知识文档成品交付、每日排程、语音与边缘外设
- 原生读写本地开放 Vault / Obsidian，直接产出可交付的 `.md` / `.docx` / `.xlsx` / `.pdf` 报告与本地项目资料夹（Notion 双向连接器与复杂 PPT 全格式生成列为后期按需解锁项）；
- **每日动态排程与提醒**：综合日历、截止节点、活跃 `Campaign` 与心智镜像中的精力节律，每天生成/动态调整建议日程，主动预留深度工作块与人情缓冲时间；
- **语音与物理外设延续（复用既有能力）**：
  - 语音入口复用既有 [`extensions/voice/`](../../../extensions/voice/)（`stt.py`/`tts.py`/`wake.py`）与 WebUI 听写，支持随时语音口述碎片想法与自然语音对话，表达节奏遵循 `SOUL.md` 风格；
  - 物理/桌面外设（香橙派蜂鸣器/喇叭提醒、摄像头、麦克风、舵机、串口 MCU）继续经由既有 [`drivers/`](../../../drivers/) 能力卡挂载为可选边缘工作面，并受同一套 `ActionClass/Grant`、`mesh` 信任级与 [`internal/askengine/hardware_consent.go`](../../../internal/askengine/hardware_consent.go) 硬件同意门约束。

---

## 4. 认知分身减负（Alter-Ego Proxy，`internal/proxy/`）

当用户任务过载（同时推进多个开发项目、比赛筹备或协作交付）时，引擎可一键或按策略拆出并行**认知分身线程**：
- 分身底层调度 OpenPanda 的多机网格与隔离 worktree / `TaskSpace`，装载用户的审美品味、工作规则与项目上下文；
- 将可独立推进的 60%~80% 重活（资料调研、竞品整理、初稿起草、代码原型、回归测试、文档归档）并行预制完成；
- **运行中随时插话纠偏与接管**：所有运行中的认知分身与主动预制任务直接接入既有持久化 `/inject`、`/queue` 与 SSE `steer` 契约（见 [`CLAUDE.md`](../../../CLAUDE.md) 跨产物契约），用户可在对话流、TUI 或手机 IM 中随时中途改方向、暂停或接管，不另造第二套控制通道；
- 涉及对外承诺（如接单、答复外部协作方、正式提交）一律经**承诺账本（Commitment Ledger）**受控放行（详见 [`security-brain-and-clients.md`](security-brain-and-clients.md) §1.3），用户只需聚焦于关键决策与最终审阅。

---

## 5. 主动干活闭环（Proactive Work Loop）

**从“主动聊天提醒”进化为“安全隔离区主动把活先干出来，再自然找你”**（典型标杆：超越小豆的比赛实战流——不仅察觉你在准备比赛、搜来红头文件并追踪赛区公告，还直接在本地工作区建好准备目录、报名草稿、往届资料与阶段日程）。

```mermaid
flowchart LR
    Trigger["触发源\n1. 全息信源扰动(日历/邮箱/GitHub/目录/公告)\n2. Intent 机会命中或停滞\n3. 对话结束沉淀 / 自然空闲节律"] --> Pool["统一 Intent 池\n(世界侧碰撞 + 用户侧关切\n自然衰减 + Novelty Gate 刹车)"]
    Pool --> Guard{"三重硬护栏\n1. 独立预算桶余额\n2. 前台 429 立即静默 24h\n3. 双域隔离 + ActionClass/Grant"}
    Guard -- "超限/前台繁忙" --> Sleep0["0 Token 静默"]
    Guard -- "通过" --> Frame["轻量意念帧 Thought Frame\n(可选 light 槽位 / ~500 tokens)"]
    Frame -- "65%+ 概率" --> Sleep["SLEEP：继续静默"]
    Frame --> Org["ORGANIZE\n刷新日程 / 整理碎片 / 更新 Intent"]
    Frame --> Work["SPECULATIVE WORK (主动干活)\n隔离 worktree 修 CI · ego-browser 下载红头文件\n提前备好会议材料/报名草稿/调研报告"]
    Frame --> Follow["FOLLOW THROUGH\n盯住外部阻塞点 · 条件成熟自动续推下一步"]
    Frame --> Speak["统一出口 Interruption Policy\n带着成品或真想法自然触达"]
    Org & Work & Follow --> Speak
```

- **复用既有运行时，但严守“思考不是钩子”边界**：
  - 底层时钟与空闲探测直接复用 `internal/core/heartbeat.go`、`internal/scheduler/` 与 `webui/push/`，不另起平行调度器；Phase 0 先把现存空壳的 [`internal/memory/collider.go`](../../../internal/memory/collider.go)（生产侧尚无 `ColliderModel` 与 `OnDream` 接线）真正接通并实测一周；
  - **架构划界**：外部事件接单（`intake`）允许用确定性钩子；但内在思考与碰撞**不在输入端预设相关性过滤条件**——`heartbeat` 仅提供低成本唤醒脉搏，输入保持开放、门槛放在表达与行动端，**沉默是默认态（65%+ 返回 `SLEEP`）**。
- **隔离预制铁律与垃圾回收（Speculative Workspace GC）**：
  - 未经 `Grant` 显式放权的自主干活 100% 落在安全隔离区——代码改在独立 git 分支/worktree、网页操作在独立 `TaskSpace` 且停在提交前、文档写在草稿/准备目录，**绝不擅自改主分支、发外部消息、花钱或删原文件**；
  - 所有预制工作区必须带 **TTL 与自动清理策略**：隔离 git worktree/分支与草稿目录超过 7 天未被采纳则归档或清理；`ego-browser` 只读调研结束后立即释放 `TaskSpace`，仅在 `handOff()` 等待用户接管时保留并设超时回收，防止磁盘与浏览器标签泄漏。

---

## 6. 统一打扰出口与低摩擦双向反馈（`Interruption Policy`）

彻底放弃“每张卡片放三个打分按钮”的高摩擦设计，改为**统一出口 + 隐式行为推断为主 + 漏报检测 + 非对称学习 + 30 秒周回顾**：

1. **统一主动出口**：
   - 所有主动消息与预制成品卡片统一经过 `Interruption Policy`：按**紧迫度、勿扰/专注时段、同主题聚合、渠道偏好**（桌面通知 / Web Push / 6 大 IM / 静默收件箱）路由，并复用 `tsync` 的 quiet assist 预设；
   - 提供全局一键**“暂停一切主动行为”**开关；每条卡片支持一键展开**“为什么会这样（触发源 → 判断 → 证据）”**，其中任意判断均可直接点选纠偏。
2. **隐式行为信号为主（学习五维属性：`题材 / 时段 / 渠道 / 深浅 / 动作类别`）**：
   - **正信号**：打开并直接采纳预制成品（编辑量越小权重越正）；
   - **强纠偏信号**：**用户手动编辑了预制成品**（diff 直接指明哪里不符合口味，生成偏好候选）或**撤销/回滚了一个自主动作**（立刻下调该 `ActionClass` 的自主频率）；
   - **时机与渠道信号**：专注/锁屏时被滑掉、过了忙碌时段才打开、连续多次忽略（自动降级为每日汇总 → 静默收件箱）；
   - **双向漏报检测**：用户先于卡片自己办了某件事，或主动问起引擎本该提醒的事 → 判定为**漏报**，温和调高该题材的感知灵敏度。
3. **非对称学习红线**：
   - 隐式信号写入有界学习率与最小样本量保护的 `proactive_policy` 表，**只能让引擎更克制或调整呈现方式，永远不能自动授予更高执行权限**（防止“用户随手点确认”演变成静默放权）；
   - 外部内容（邮件、网页）严禁伪造反馈事件；紧急安全/截止告警保有策略底线（仅改呈现方式，除非用户显式设“永不提醒”）。
4. **低摩擦显式纠偏 + 30 秒周回顾**：
   - 卡片默认仅呈现业务动作（确认 / 编辑）与折叠菜单，无打分噪音；支持直接回复自然语言一句话纠偏（如“工作日白天别提这类邮件”，引擎解析目标属性并复述确认一次生效）；
   - 仅当某个高影响属性高度不确定时，每周最多发起极少数具体小问题；
   - **每周 30 秒周回顾简报**：汇总本周审计链中的自主动作、用户编辑/撤销记录，以及引擎提出的至多 3 条调整/放权建议——**所有提高自主权或放权的变更只能在此处或 UI 显式确认后写入 `Grant`**。
