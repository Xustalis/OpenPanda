# 🐼 OpenPanda

**不是又一个 AI，是替你管住所有 AI 的那个。**

你交代要办什么，Panda 调度你已有的设备和 Agent 跨机推进，守住高危审批与独立验收红线，再把可复核的结果带回原对话。

本地优先 · 点对点直连 · 无厂商中转 · ~40 MB 常驻内存 · macOS / Linux / Windows

[English](README.md) · [简体中文](README.zh-CN.md) · [日本語](README.ja.md) · [Español](README.es.md) · [Deutsch](README.de.md)

[官网](https://xustalis.github.io/OpenPanda/) · [文档](docs/README.md)

[![Release](https://img.shields.io/github/v/release/Xustalis/OpenPanda?label=release&color=blue)](https://github.com/Xustalis/OpenPanda/releases)
[![License: AGPL v3](https://img.shields.io/badge/License-AGPL_v3-blue.svg)](LICENSE)
![Go](https://img.shields.io/badge/Go-%E2%89%A51.26-00ADD8)
![Python](https://img.shields.io/badge/Python-%E2%89%A53.10-3776AB)
![Platforms](https://img.shields.io/badge/%E5%B9%B3%E5%8F%B0-macOS%20%7C%20Linux%20%7C%20Windows-lightgrey)
![Memory](https://img.shields.io/badge/%E5%86%85%E5%AD%98%E5%B8%B8%E9%A9%BB-~40MB%20RSS-brightgreen)
![无厂商中转](https://img.shields.io/badge/%E5%8E%82%E5%95%86%E4%B8%AD%E8%BD%AC-%E6%97%A0-success)

---

## ▶ 演示

![OpenPanda 50 秒跨设备闭环工作流](site/media/openpanda-demo.gif)

1. **日常痛点** —— 在多个 AI 窗口与不同电脑间手工复制接力，干完后还得自己核对测试到底过没过。
2. **统一入口、跨机并行** —— 一句话交给 OpenPanda，自动拆解计划并按能力派发至多台在线设备并行推进。
3. **审批与独立验收** —— 高危操作强制停靠等待人工确认，执行结果与独立复核证据分离呈现，全部验收过关才结案。

---

## ⚡ 为什么需要 OpenPanda

你手上已经装好了 Claude Code、Codex、OpenCode 等终端 Agent，但它们各自锁在单台机器的单个终端里，也没人替你独立复核“已完成”到底靠不靠谱。如果现有 Agent 已经能跑完全程，就继续用它；当工作需要跨越你管理的设备和不同工具，而你想在同一件事里走完 **交代标准 → 跨机执行 → 独立签收** 时，再加一层 OpenPanda。

OpenPanda 把「交回结果」和「通过验收」彻底拆开：

- **高危先拦** —— 可逆操作自动推进；不可逆或高危操作在 OS 沙箱保护下停等人工确认。
- **未核不结** —— 缺少验证证据的运行不会悄悄标成 `done`；未通过验收时携带失败原因自动重派。
- **断线不乱** —— 节点间在自有网络点对点直连，无厂商中转；弱网断线自动暂存与安全恢复，不丢任务状态。

```
┌─────────────────────────────────────────────────────────────┐
│                       你：发送一条指令                       │
│             （终端 TUI / 网页控制台 / CLI 脚本）            │
└──────────────────────────────┬──────────────────────────────┘
                               │
                  ┌────────────▼────────────┐
                  │     🐼 OpenPanda        │
                  │   意图解析 · 智能路由   │
                  │   双向监督 · 安全风控   │
                  └────────────┬────────────┘
                               │ 点对点直连（WS + 密封 UDP，无云端中转）
     ┌─────────────────────────┼─────────────────────────┐
     │                         │                         │
┌────▼──────────────┐   ┌──────▼────────────┐   ┌────────▼────────────┐
│  MacBook（工作节点）│   │  Linux 编译服务器  │   │  树莓派 / SBC 开发板│
│  - Claude Code    │   │  - Codex / Docker │   │  - 7×24h 自动化守护 │
└───────────────────┘   └───────────────────┘   └─────────────────────┘
```

**内置适配器：** Claude Code、OpenAI Codex、OpenCode、Grok Build、DeepSeek Harness、Antigravity、Hermes、Pi、ZCode、OpenClaw，另有通用桥接器可接入任意无头 stdin/stdout CLI。

---

## 🚀 快速开始

安装单个静态 Go 二进制文件（~40 MB 常驻内存，零外部运行时依赖）：

```bash
# macOS / Linux
curl -fsSL https://raw.githubusercontent.com/Xustalis/OpenPanda/main/scripts/install.sh | sh

# macOS (Homebrew)
brew install Xustalis/openpanda/openpanda
```

Windows (PowerShell)：`irm https://raw.githubusercontent.com/Xustalis/OpenPanda/main/scripts/install.ps1 | iex`

初始化并启动：

```bash
panda init      # 自动探测硬件与已装 Agent；仅引导配置模型
panda           # 交互式终端 TUI
panda web       # 启动本地网页控制台
```

配对网络中的第二台设备：

```bash
panda pair <对端地址>   # 在设备 B 运行 `panda pair confirm` 核对短码即可加入
```

源码构建：`git clone` 后运行 `make build`（需 Go ≥ 1.26.12，无 CGO）。原地升级：`panda update`。

---

## ✨ 核心能力

### 编排与独立验收
- **意图识别与持久计划** —— 区分闲聊、本地管理查询与可执行任务；多阶段计划经人工确认后执行，目标可跨会话轮次恢复。
- **监督循环与验收契约** —— 基于实际执行命令与显式验收条件（`panda task add --accept`）判定完成，严格区分 `done`、`unverified` 与 `blocked`。
- **多模型故障转移与熔断** —— 单节点管理多个模型供应商并带健康熔断，遇配额耗尽或 401/403 自动切换备用模型；支持按 Agent 热改模型与并发上限。
- **多 Harness 并行** —— `panda task add --agents a,b --mode parallel` 把一条指令并发派给多个 Agent 并回收结论；同项目并行任务通过路径作用域与隔离 worktree 防冲突。
- **分级审批与 OS 沙箱** —— 可逆操作自主执行，不可逆操作挂起等待授权；内置 OS 沙箱、网络白名单与敏感信息脱敏。

### 多设备 P2P 网格
- **局域网发现与蓝牙式配对** —— Ed25519 节点身份、指纹准入与逐会话 AEAD 加密，覆盖 WebSocket 与带 NAT 穿透的密封 UDP 数据面。
- **能力卡路由与硬绑定** —— 节点自动上报硬件与已装工具能力卡；`--nodes` 硬绑定目标节点，`--preferred` 作为可回退软偏好。
- **工作树随行与多跳中继** —— 文件任务携代码工作树前往执行节点，产物分块断点回传，在部分连通网格中可经多跳中继转发。
- **信任分档与硬件驱动** —— 按对端设置 `mesh` / `guarded` / `open` 信任级别约束数据暴露；内置截屏、GUI 输入、摄像头、麦克风、舵机、通知与串口 MCU 参考驱动。

### 记忆、技能与多入口
- **双层记忆与自进化技能** —— 严格分离用户偏好（`USER.md`）与项目事实（`MEMORY.md`），支持会话树分支（`/fork`）、自动压缩与 `SKILL.md` 技能库（`panda skill hub`）。
- **策展记忆分层** —— 关于你、关于它自己、关于世界和每个项目的记忆，都以可读 Markdown 存在 Vault 里；常规写手只有整合器，事件日志是它下面的真相。
- **混合检索** —— 向量加 BM25，带时间衰减、重要度与多样性去重，再加查询扩展与一轮关联扩散；决策路径上没有关键词表。
- **三级自主工作** —— 按用途分草稿、入队、执行三档，各有模型、预算和时段；带污点的来源上限是隔离执行，每个动作都过与对话相同的授权内核。意识流运行器已在 tempo 门禁后接入日历、PeerNote、ephemeral 与好奇心触发源，`off` 时不运行后台工作。
- **活人感伙伴、因果日历与朋友圈** —— 每台设备有名字和一句话介绍；安静伙伴对话、带冲突检查与 24 小时撤销的因果日程束、同意式分享、防重复提醒和跨节点多 Panda 群聊都走加密网格，手机端提供语音优先入口。
- **多形态交互入口** —— Bubble Tea 终端 TUI、零配置网页控制台（SSE 实时轨迹、设备拓扑、看板、Web Push）、脚本化 CLI（`panda ask`）、`panda mcp` stdio 服务、实验性 `panda rpc` 与 `panda voice`。

---

## 🛠️ 常用命令

| 命令 | 说明 |
|---|---|
| `panda` | 启动交互式终端 TUI |
| `panda ask "<指令>"` | 单次提问、调用工具或派发任务（支持 `--agents a,b --mode parallel`） |
| `panda web` | 启动网页控制台并自动打开浏览器（`--lan` 局域网共享） |
| `panda model` | 多模型注册中心：`status`、`add`、`switch`、`test` |
| `panda nodes` | 查看在线设备与能力卡；`nodes trust <id> mesh\|guarded\|open` |
| `panda pair` | 通过短码双向确认配对局域网设备 |
| `panda queue` | 查看待办、运行中与待复核任务（`--watch` 实时跟踪） |
| `panda approve <id>` | 批准挂起的高危（Tier-2）操作 |
| `panda plan run <file.yaml>` | 运行多阶段跨设备流水线（`plan example` 生成模板） |
| `panda task artifact <id>` | 列出或提取任务输出产物（`--list`、`--file`、`--out`） |
| `panda session` | 列出、分叉与恢复会话（`session tree` 查看会话树） |
| `panda card` | 查看、重新扫描或编辑本机能力卡 |
| `panda skill` | 浏览、导入并安装 `SKILL.md` 工作流技能 |
| `panda mcp` · `panda rpc` | 以 MCP stdio 暴露本机工具 · NDJSON 嵌入式调用接口 |
| `panda update` | 检查更新或原地自升级 |
| `panda doctor` | 诊断 PATH、配置、适配器与数据库健康状态 |

---

## 🏗️ 架构概览

```
┌─────────────────────────────────────────────────────────────┐
│ cmd/panda      终端 TUI · 网页控制台 · CLI · 语音入口        │
├─────────────────────────────────────────────────────────────┤
│ askengine      意图分类 · 管理工具                           │
│ entry/plan     提示词构建 · 多阶段任务拆解                   │
│ commander      三层执行器：Native · Agent · Manual           │
│ defense        分级审批 · 熔断器 · 死循环防护                │
│ memory/skills  双层记忆隔离 + 自进化 SKILL.md                │
├─────────────────────────────────────────────────────────────┤
│ sessions       会话树 · 分叉 · 自动压缩                      │
│ auth/updater   订阅 OAuth (PKCE) · 原地自升级                │
│ scheduler      能力卡评分 · 延迟加权路由                     │
│ trust          逐节点信任分区（mesh/guarded/open）           │
│ bus/ledger     WS + 密封 UDP 传输 · 会话 AEAD ·              │
│                Ed25519 身份 · 能力卡                         │
│ artifact       分块可断点续传的产物包                        │
│ security       OS 沙箱 · 网络白名单 · 密钥脱敏               │
│ storage        纯 Go SQLite（WAL 模式）                      │
└─────────────────────────────────────────────────────────────┘
```

---

## 📊 项目状态

| 主线 | 说明 | 状态 |
|---|---|---|
| **任务交付** | 派给现有 Agent，跟踪执行、安全恢复，并带回带独立验证的结果 | v0.1.x 产品主线 |
| **多设备协同** | P2P 网格跨节点路由与调度（逐会话 AEAD、配对、信任分档、多跳中继、路径作用域并行 worktree） | ✅ 已随 v0.1.x 发布 |

逐项能力边界（已验证、仅构建通过、已知限制）见 [docs/status.md](docs/status.md)；未发版变更记录在 [CHANGELOG.zh-CN.md](CHANGELOG.zh-CN.md)。

---

## 📜 版本历史

按最新版本倒序排列，完整更新条目见 [CHANGELOG.zh-CN.md](CHANGELOG.zh-CN.md)。

| 版本 | 主题 |
|---|---|
| **v0.2.1** — "Cynosure" | 活体 Agent 协同初始化（环境感知、SSE 思考链与工具调用蓝图、实时主题切换）、任务与协作页面重设计、自主探索与本地采纳改进、DTN 裁决修复。 |
| **v0.2.0** — "Cynosure" | 策展记忆分层与来源闸门、自主工作日程（默认 `tempo: light`）与静默收件箱、Living Partner 陪伴界面、同行圈与同行群聊、控制台视觉体系重构（schema 105）。 |
| **v0.1.7** — "Constellation" | 会话目标支持跨轮次恢复，计划经确认后执行；TaskSync 增加设备授权与签名交付（schema 77）。 |
| **v0.1.6** — "Constellation" | 完成与恢复完整性、阶段验收契约与关键路径调度、Claude Code 中转发现、硬绑定与软偏好分离、统一控制台界面、Go 1.26.11 下限。 |
| **v0.1.5** — "Constellation" | 单一 `network.exposure_mode` 开关（默认仅回环）、未核实运行显式标记 `verification: unverified`、本地快路径、热改 Agent 执行配置、九页官网。 |
| **v0.1.4** — "Constellation" | 确定性工作区侦察、基于证据的完成判定、派发前与运行中结构化澄清、控制台侧边停靠区、用户级自启动服务、生命周期钩子。 |
| **v0.1.3** — "Constellation" | 控制台 SSE 断线重连与游标时间线、静默思考宽限窗口、增量索引迁移（v65）。 |
| **v0.1.2** — "Constellation" | 五种会话权限模式（`auto`/`manual`/`accept-edits`/`plan`/`bypass`）、`panda task add --accept` 编排器自检、按连接分组的模型注册表、自启动 PATH 修复。 |
| **v0.1.1** — "Constellation" | 原生 OpenAI Responses 与 Google Gemini 入口客户端、终端与控制台团队/节点对齐、跨进程原子写入、严格沙箱拒绝、控制台流控上限。 |
| **v0.1.0** — "Constellation" | 首个稳定发布线，含加固安装器、跨中继多跳产物拉取、握手身份钉扎、严格模式密钥读取拒绝、控制台语音听写、按 Agent 固定模型。 |
| **v0.0.12**（预览）— "Constellation" | 同项目路径作用域并行 worktree、运行中任务引导（`/queue`/`/inject`）、控制台合并为控制/工作空间/档案页、跨进程租约与尝试围栏。 |
| **v0.0.11** — "Rendezvous" | 逐会话协商 AEAD、蓝牙式 `panda pair`、签名发现信标、多跳数据面中继、桌面操作驱动（`screen_capture`/`gui_input`）、可提取产物包。 |
| **v0.0.10** — "Apoapsis" | 局域网发现与指纹准入/TOFU 钉扎、工作树随行委派、硬件参考驱动、会话树分叉、`panda rpc`、订阅 OAuth、OS 沙箱、AGPL-3.0 双许可。 |
| **v0.0.9**（稳定）— "Periapsis" | 混合 WS + 密封 UDP/DTN 传输、NAT 打洞、延迟加权路由、Ed25519 节点身份、轻量构建、记住审批。 |
| **v0.0.8**（稳定基线） | 单机多 Agent 编排基线：意图分类、任务派发、监督循环、模型故障转移、分级审批。 |

---

## 🗺️ 路线图

| 版本 | 主题 |
|---|---|
| **v0.0.x** — 内核打磨 | 已完成的内核基座：P2P 网格、配对与会话 AEAD、信任分档、工作树随行委派、硬件参考驱动、会话树与 OS 沙箱。 |
| **v0.1.x** — 任务交付 | **执行可以换地方，一件任务仍然是一件事。** 优先做好按能力派发、安全恢复与带验证证据的交付闭环，详见 [docs/product.md](docs/product.md)。 |
| **v0.2.x** — 自进化 | **OpenPanda 自我迭代。** Agent 产出 patch 集经 build → gate → 人工合并管线落地，支持节点自签与 `self_evolution.mode`，始终保留签名发行版兜底。 |

---

## 🔭 愿景

我们相信，AGI 不在云端某座巨大数据中心里造神，而在属于每个人的设备网络与每个节点的协作里。当前版本先脚踏实地服务开发者手里的异构设备和 Agent，把跨机执行与独立验收打磨扎实。深空卫星与弱网容迟网络（DTN）把同一个协作问题推到了工程极限——各节点能力不同、链路随时中断，但任务仍需可靠推进与交代。这是我们的远期方向，当前版本不构成卫星部署或在轨执行的验证承诺。

---

## 📚 文档

完整文档集在 [`docs/`](docs/README.md) 下：[产品主线](docs/product.md)、[项目现状](docs/status.md)、[安装指南](docs/install.md)、[FAQ](docs/faq.md)、[总线协议](docs/protocol.md)、[Agent 执行配置指南](docs/agent-execution.md)（五语版）与[会话计划与目标](docs/conversation-plan-goal.md)。

---

## 🤝 参与贡献

1. 提交 PR 前请查阅 [CONTRIBUTING.zh-CN.md](CONTRIBUTING.zh-CN.md)、[SECURITY.md](SECURITY.md) 与 [CODE_OF_CONDUCT.zh-CN.md](CODE_OF_CONDUCT.zh-CN.md)。
2. 本地运行 `make gate` 确保全部检查通过。
3. 非琐碎贡献需签署 CLA，详见 [CLA.zh-CN.md](CLA.zh-CN.md)（文档纠错与 `adapters/` 改动豁免）。

---

## 📄 许可证

OpenPanda 采用双许可证模式：

- **社区版** —— [GNU Affero 通用公共许可证 3.0 或更高版本](LICENSE)（`AGPL-3.0-or-later`）
- **商业版** —— 面向闭源集成或托管服务的专有授权，详见 [COMMERCIAL.zh-CN.md](COMMERCIAL.zh-CN.md)

商标声明及变更前 MIT 历史版本说明见 [LICENSING.md](LICENSING.md)。使用须遵守 [TERMS.zh-CN.md](TERMS.zh-CN.md)（[English](TERMS.md)）。
