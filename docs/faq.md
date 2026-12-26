# 常见问题（FAQ）

安装相关排错见 [`install.md`](install.md#疑难排查)；这里按使用场景汇总高频问题。

## 入门

**已经在用 Agent 或 harness，什么时候值得加 Panda？**

现有工具跑得通就继续用。Panda 适合需要在自己管理的设备与不同 Agent 间交接工作，又希望从原对话拿回结果、验证和阻塞原因的人。更多取舍见 [v0.1.x 产品主线](product.md)。

**装好之后第一步做什么？**

```bash
panda init      # 交互式生成 config.yaml 与能力卡（节点名自动取主机名，只询问是否现在配置模型）
panda repl      # 交互式命令行（裸 `panda` 也可以）
panda web       # 或者打开 Web 控制台（自动登录）
```

`panda doctor` 可以随时自检：二进制、PATH、配置、数据库、API key、适配器、agent CLI 是否就绪。首次打开 `panda web` 会启动对话式初始化工作室，自动感知本机系统、模型与已安装 Agent CLI，并在聊天中实时配置偏好、审批、沙箱、自主节奏与外观主题。

**`panda` 和 `panda daemon` 什么关系？**

裸 `panda` / `panda repl` 是交互式使用；`panda daemon` 是后台常驻进程，负责任务调度、节点心跳与提醒。日常单机问答用 REPL/web 即可；要接收远程委派任务或跑提醒，需要 daemon（可注册开机自启，见 [`install.md`](install.md#开机自启-手动控制)）。注意 `panda web` 自己也会启动一个完整节点并占用 WS 与 UDP 发现端口，同一台机器上再起 `panda daemon` 会让两者争抢 7836/7837。日常选一个入口即可，daemon 更适合无头常驻和远程委派。

## 模型配置

**支持哪些模型服务？**

支持官方及兼容端点。`api_type` 可选 `anthropic`（Messages）、`openai`（Chat Completions）、`responses`（OpenAI Responses）或 `google`（Gemini）。初始化时自行选择服务、凭据和模型名，不内置要求使用某一家供应商；agent CLI 的原生认证与入口模型配置分开。

**报错「未配置模型 API key」？**

配置三选一：`panda init` 引导填写；`panda web` 设置页（系统 → 设置）填写并保存（保存即热生效，无需重启）；环境变量 `OPENPANDA_MODEL_API_KEY`。

**报错「API key 无效或无权限」？**

key 本身无效或无该模型权限——去服务商控制台核对，更新 `model.api_key` 后重试。

**报错「模型接口不存在」？**

`base_url` 或 `model` 名称写错。用 `panda web` 设置页的「测试连通」按钮逐项排查；DeepSeek 的 Anthropic 端点是 `https://api.deepseek.com/anthropic`（不带 `/v1`）。

**报错「模型服务限流 / 暂时不可用」？**

入口模型自带指数退避自动重试，仍失败说明持续限流或服务故障，稍后再试即可。

## 智能体（agents）

**什么是 agent 适配器？**

OpenPanda 自己不执行长程任务，而是委派给设备上安装的 agent CLI（Claude Code、Codex、OpenCode 等）；适配器（`adapters/*.py`）是统一协议的桥接脚本。`panda agents` 查看本机已装/缺失的 agent，缺失项会给出安装命令。

**适配器报「python3 not found」？**

适配器需要 Python 3；`python3 --version` 确认，macOS 可 `brew install python3`。

**`panda agents` 显示某 agent 未安装，但我不想装？**

不装也完全可用——调度器只把任务路由到声明了该 agent 的设备。能力卡里删掉对应条目即可。

**凭证（API key）如何给 agent？**

默认 `injection.model: auto`——agent 自带登录态/key 就直接用；没有自有凭证的 agent 会复用 panda 配置的模型。注入面由适配器注册表驱动：凡声明了 model-env 映射的 adapter 都可注入（Claude Code、Codex、OpenCode、Grok Build、DeepSeek Harness、OpenClaw、ZCode、Hermes、Pi；Claude Code 限定 DeepSeek Anthropic 端点），`panda agents` 会标出各 agent 的注入支持。策略用 `panda config set injection auto|always|never` 切换。

## 任务与调度

**任务一直 `pending`？**

依次检查：daemon 是否在跑（`panda nodes` 看 running 列）；能力卡是否存在（`panda doctor` 的 adapters 行）；目标 agent 是否已安装。

**什么是 tier-2 授权？**

命令分两级：tier-1（可逆：读文件、跑构建）与 tier-2（不可逆：git push、删除）。tier-2 命令默认被拒绝——`panda ask --authorize "..."`、REPL `/authorize` 或能力卡 `tier: 1` 声明放行。被拒绝的任务会进 `review` 队列说明原因。

**任务进了 `review` 状态？**

不可逆操作或超出预算的监督循环会暂停等待人工审批：`panda queue` 查看，`panda task approve <id>` / `reject <id>` 决定，Web 控制台任务卡上有同样的按钮。

**什么是 scope drift？**

入口模型为每个任务声明允许操作的文件范围（scope）；执行中越界写文件会被拦截并转 review。如果合法操作被误拦，检查任务描述里是否明确列出了要改的文件路径。

**一件事要跨几台机器做怎么办？**

那是「计划」（plan）而不是单个任务：几个前后相接的阶段，每段路由到适合它的机器，被依赖阶段的产物会自动打包搬到下一段。两个入口——写成文件（`panda plan example` 生成模板，`panda plan run x.yaml --dry-run` 先看路由结果），或者直接一句话说出来（`panda ask "写个训练脚本，在有显卡的机器上跑，最后把结论发回来"`），入口模型判断需要换机器时会自己拆成 plan。`panda plan show <id>` 看每段状态与产物接线。

注意：计划的任何阶段都不携带 tier-2 同意，所以流水线里的不可逆动作一定停在 `review` 等你批，不会因为你授权过整句话就直接执行。

**并行阶段之间能互相通气吗？**

能。同一 plan 的兄弟阶段、或同一父任务的子任务之间有一个有界的「消息板」：agent 可以留一条短消息（一行状态、一个避免重复挖掘的发现、一个产出文件的指针），对方在**下一次监督轮次**读到，不阻塞任何运行中的 agent。消息分三档粒度（`status` / `report` / `artifact_ref`），每任务每 episode 默认最多 8 条（`messages.budget` 可调），24 小时后过期。`panda task board <id>` 查看某个任务能读到的板。两点边界：它是同一协作域内的信道而非私聊——定向消息在发送方所在节点对同域成员可见；投递尽力而为，丢帧靠下一次发送自愈。设计细节见维护者的设计笔记，不在本仓库内。

**能不能用说话的方式发任务？**

`panda voice` 是免手入口（桌宠 / 移动场景）：唤醒词 → 转写 → 走和 `panda ask` 完全相同的路径 → 打印并朗读回答，与 REPL / `ask --continue` 共用同一条持久会话（在一台设备上说，回终端接着问）。需要本地语音依赖：`pip install openwakeword faster-whisper SpeechRecognition pyaudio numpy`（默认后端不需要密钥）；缺依赖时会直接打印原因并退出。`--once` 只处理一句，`--mute` 只打印不朗读。语音入口没有 `--authorize`，不可逆命令一律进 `review`。

## 会话与交互

**侧边对话是什么？**

`/side`（或 `/btw`）在线程旁开一个独立会话：它拿到与主线程相同的工具面（读工作区、查实时状态、写记忆/卡片、派任务或计划），动作照常经过同一套权限与审批门，但对话本身是独立的——主线程历史只作参考，侧边的问答不写回主线程。会话存在节点上，刷新、换设备、甚至面板重启后都还在；提问在后台继续，关掉页面也会把回答落盘。TUI、CLI 和 Web 控制台的侧边栏都可用；`+` 或 TUI 的 `/side close` 丢弃整段侧边对话，Esc 只返回主线程、不丢弃。

**回答完一轮后想撤销文件改动？**

`/rewind` 列出该会话的检查点（每个完成的回答一个），选中后恢复快照里的跟踪文件、删除快照之后 agent 新建的未跟踪文件，并把 transcript 截断到对应轮次。被 `.gitignore` 的构建产物不会被删除；快照在回答完成时同步生成，大工作树上会有一点延迟，压缩过历史后轮次编号可能漂移。会话删除时检查点一并清理。

**回复里的文件路径能点吗？**

能。控制台把可识别的工作区路径渲染成链接，点击在旁侧打开只读查看器并滚到行；终端里 `panda read path:line` 同样查看，`/edit path:line` 交给编辑器。识别是保守的：带斜杠的路径，或已知源码扩展名的裸文件名。

**任务产物怎么预览？**

控制台在第二个 HTTP origin 上渲染，带严格 CSP 且 iframe 不带 `allow-same-origin`，所以产物里的脚本碰不到控制台。点击产物里的元素会生成一个 CSS 选择器草稿，绑定到产物哈希后带回输入框。

**工作区地图和执行前提问是什么？**

每个 agent 任务开始前会拿到一份工作区地图（git 状态、目录结构、语言分布、关键文件、项目自己的构建/验证命令），分类模型也看同一份，所以 scope 与轮次预算从真实仓库出发。请求大而模糊时，入口模型会先问最多四个有界选择题；大任务执行前会停在「执行 / 只读分析 / 取消」。运行中的 agent 也可以提同样结构的问题。

**生命周期 hooks 怎么用？**

在配置里打开 `hooks.enabled` 并绑定事件（`task_submitted`、`task_started`、`task_done`、`task_failed`、`task_review`）。命令只拿到白名单环境（没有模型凭据），被判为 tier-2 的命令默认拒绝（`hooks.allow_tier2` 显式放行），每次执行写审计行。任务值通过 `PANDA_HOOK_*` 传入，不进入 shell 解析器；模板里写 `{title}` 即可。`panda hooks list|test` 查看与试跑。

## 多设备

**多台设备怎么组网？**

每台设备安装后 `panda init`，然后两条组网路径任选：**蓝牙式配对**——一台上 `panda pair <对端地址>` 发起并显示短配对码，另一台 `panda pair confirm` 核对同一码确认，共享密钥经加密通道自动下发，不用手抄；**LAN 发现 + 指纹准入**——同一局域网内 `panda nodes` 会列出发现的待准入设备，`panda nodes admit <id>` 按指纹确认入伙，`nodes verify` 可把 Ed25519 指纹人工钉死。手工方式仍然可用：在 `network` 段配置对端地址（`peers`）与共享密钥（`shared_secret`，只经 `OPENPANDA_SHARED_SECRET` 注入更安全），各自跑 `panda daemon` 即可。`panda nodes` 查看节点目录、在线状态与信任档。

**在云服务器上装 panda，是不是所有能访问这台机器的设备都能连上它？**

Web 控制台默认只绑 `127.0.0.1:7840`，公网访问不到。`network.exposure_mode`
新装默认 `lan`：总线绑 `0.0.0.0:7836`、LAN 发现绑 `:7837`，同一局域网的设备可以
直接发现并配对本机。但在有公网 IP 的机器上，`0.0.0.0` 也就对公网监听——云主机请
改成 `public`（强制稳定 `shared_secret` 与 `panel_token`、关闭发现、拒绝明文
拨号），或改成 `loopback` 再把 `listen_addr` 绑到 overlay 网卡。无论哪种模式，
daemon 启动都会自动生成并写回 `shared_secret`，端口一定在监听；陌生设备能连上
端口、能探到节点存在，但过不了 HMAC 成员校验，也下发不了任务——真正的边界是
「持有共享密钥即为成员」，没有按设备或被授权人的准入名单。密钥一旦泄露，默认
`mesh` 信任档会自动接受委派任务，等价于远程执行。`--lan` 会把控制台也绑到
`0.0.0.0`，此时明文 HTTP 仅靠 Bearer token 保护，不要直接用在公网。收窄绑定、
安全组、TLS 反代与信任档的完整步骤见 `SECURITY.md` 的「云服务器 / 公网 IP 部署」
和 `docs/install.md`。

**同一台机器能跑两个节点吗？**

同一节点身份有单例锁，第二个 daemon 会诊断后退出。需要多身份时用 VM 节点（`node.kind: vm` + 显式 `node.identity`）。

**能让它看屏幕、点鼠标吗（computer use）？**

能，但有明确的边界。带桌面会话的节点会广告 `hardware:screen_capture`（截屏）与 `hardware:gui_input`（点击/输入/按键/滚动，tier 2 因不可逆）两个执行器——`panda detect` 自动探测 bundled `drivers/panda-screen`、`drivers/panda-input`（Windows 上解析同目录的 `panda-*.ps1`，经 `pwsh -File` 运行，无需 git-bash）；无头守护进程（没有 GUI 会话）不广告这两项，避免把 GUI 任务路由到必败节点。典型链路是「截屏任务 → 执行节点的 agent 读取截图理解画面 → `gui_input` 动作 → 截图产物回传」：视觉理解发生在执行节点的 agent 内部，编排模型本身不看图。截图产物可被 `panda task artifact <id>` 或控制台任务详情的产物区预览/下载。安全默认值：屏幕内容只在 mesh 档链路上移动——非 mesh 来源的截屏任务在准入即拒，产物拉取/推送也只放给 mesh 对端，截屏产物作为下游任务的输入交接时同样受限（`ArtifactRef.screen` 溯源标记沿阶段级联）（`network.trust.send.guarded.screen` 是同所有者场景的显式开关）。macOS 上驱动还会要求系统设置里的「录屏」「辅助功能」授权，缺失时任务如实报错而非静默失败。

## 数据与维护

**数据存在哪里？**

用户级目录，与安装位置无关：macOS `~/Library/Application Support/openpanda`，Linux `~/.local/share/openpanda`，Windows `%LOCALAPPDATA%\openpanda-data`（刻意与安装目录 `%LOCALAPPDATA%\OpenPanda` 区分，避免大小写不敏感的 NTFS 把两者折叠成同一目录）。`memory/`、`projects/`、`skills/` 是用户资产，卸载默认保留。CLI 自身状态（REPL 历史、会话镜像、Web 日志）走平台状态目录：Linux `${XDG_STATE_HOME:-~/.local/state}/openpanda`，macOS `~/Library/Application Support/openpanda/state`，Windows `%LOCALAPPDATA%\openpanda-data\state`。

当 `storage.work_path` 指向一个用户工作区（含 daemon 在代码目录启动时自动采纳的情形）时，运行时暂存——每任务目录、计划阶段、落地的远程项目副本——集中放在该工作区的 `.openpanda/` 下，而不是在项目里摊出 `tasks/`、`plans/`、`projects/` 三个可见目录；git 仓库还会自动写入 `.git/info/exclude` 保持 `git status` 干净（不碰用户的 `.gitignore`）。默认布局下（work_path 即数据目录）暂存仍留在数据目录顶层，与 `openpanda.db` 并列。

**如何升级？**

`panda web` → 系统 → 更新：检查新版本（附 changelog 摘要）→ 下载 → 空闲时应用。daemon 会在日志里提示新版本（无法自我应用，需打开 Web 控制台操作）。一键脚本用户也可直接重跑安装命令。更新默认走验签通道：二进制内置官方发布公钥，无需配置；无内置公钥的旧自编译构建被 fail-closed 拒绝时，设 `OPENPANDA_UPDATE_PUBKEY=<SECURITY.md 中的官方公钥>` 或一次性 `OPENPANDA_UPDATE_UNSIGNED=1` 即可升入签名通道。

**如何彻底卸载？**

`panda uninstall` 白名单删除并自动备份；`--purge` 连用户数据一起删；`--dry-run` 只看计划不动手。

**Web 控制台打不开 / token 丢了？**

回环模式重新 `panda web` 即可（URL 自带临时 token，前端读取后立即从地址栏清除）。对外监听需要 `OPENPANDA_PANEL_TOKEN`；所有 `/api/*` 请求（含 SSE 事件流）仅接受 `Authorization: Bearer` 头鉴权，URL 中的 `?token=` 会被拒绝——避免 token 落入浏览器历史或代理日志。

**REPL 里会话上下文能存多久？**

终端对话和 Web 控制台是同一套会话：按线程保存在 `<data>/sessions/`，启动时自动接上当前项目最近更新的那条（`panda --resume <id>` 指定、`--new` 开新对话）；回放预算超出时把较早历史归纳为 running digest（自动压缩），原始消息仍保留在会话中；模型不可达时只裁剪本次模型回放，不删除原始记录。`/new` 开始新对话（旧线程保留），`/history` 查看，`/sessions` 切换，`panda ask --continue` 接续；长线程还可用 `panda session fork` 在任意轮次分叉。旧版 `~/.local/state/openpanda/conversations/*.json` 在首次启动时导入成会话并改名为 `.json.migrated`，原文件保留。


**模型长时间没有输出，应该怎么办？**

先看对话中的当前阶段、耗时、最后活动及任务详情，区分入口模型等待、执行器运行和外部网络/认证错误。供应商提供的思考摘要单独展示；不返回摘要的模型也会显示调用阶段，但不会伪造思维链。刷新可恢复已保存的进度、部分回答与停止按钮；停止针对同一个操作 ID。认证、余额或端点错误应先修复环境，再重试。旧版本未保存的摘要或已删除的消息无法补回。

**任务结束后在哪里验收？**

留在原对话查看交付报告、最近的真实执行步骤、变更文件、验收状态及待确认事项，长报告和完整过程可以展开。`done` 不等于独立验收通过，没有验收记录会标注；空报告不会被伪装成完整交付。TUI 的后台完成也会留下结果块。导出 Markdown 保留已保存的交付正文。升级源码后仍需构建并重启实际运行的服务；旧进程不会自动加载修复。
