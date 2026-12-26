# v0.2.1 本地测试与发布清单

[English](release-v0.2.1.en.md) · [安装](install.md) · [项目现状](status.md) · [更新日志](../CHANGELOG.zh-CN.md)

v0.2.1「Cynosure」的发布日期为 2026-12-26，最低工具链维持 Go 1.26.12，数据库 schema 升至 **V106**（`curiosity_topic_consent`：为 `curiosity_threads` 增加 `source_entry_id` 并归档来源未知的旧版 `active` 主题）。正式产物、校验值与签名以 GitHub Release 为准。版本号不能证明常驻进程已切换，也不能区分同版本的源码构建。

## v0.2.1 交付范围与发布前修正

| 模块 | 改动与效果 |
| --- | --- |
| 活人感共创初始化工作室（Onboarding Studio） | 新增 `GET /api/onboarding/context`（感知本机 OS、架构、当前模型与已安装 Agent CLI）与 SSE 流式接口 `POST /api/onboarding/interview/stream`（基于 `StreamTurnsWithTools` + 3 个安全提案工具 `update_blueprint` / `suggest_replies` / `complete_setup`，含首轮仅工具调用的二次追问与无工具调用中转站的 JSON 回退）。前端重构为 3.05s/3.6s 开场动画 + 分步外壳 + 分屏实时配置蓝图（区分 `confirmed` 与 `inferred` 并附推断理由、实时 `theme` 切换、动态快捷回复、无暗提示输入框、可取消的 5s 自动进入控制台倒计时卡片与 `aria-live="polite"` 提示）。 |
| 多轮初始化对话与中转站兼容加固 | 新增 `normalizeWireTurns` / `normalizePlainWireTurns`，补齐首条非 `assistant` 约束并合并连续同角色消息，修复 DeepSeek 等 OpenAI 兼容端点在第 2 轮返回 502 的问题；工具调用架构彻底消除多轮 JSON 模式漂移。 |
| 初始化策略持久化 | `GET`/`POST /api/onboarding` 新增 `sandbox_mode`（`off` / `standard` / `strict`）与 `autonomy_tempo`（`off` / `light` / `balanced`，单模型节点自动将 `balanced` 收敛为 `light`）。 |
| 任务与协作界面重设计 | `team.tsx` / `work-board.tsx` / `team.css` 重构为可折叠多列 Agent 就绪卡片网格（官方厂商图标、状态药丸、行内检查详情、语义化检查按钮与可选安装底栏）、指标概览卡、统一 Tab 与新建任务控制栏，以及增强空状态。 |
| 自主工作、探索与 TaskSync 优化 | 侧边栏直达草稿、临近日程与承诺；草稿采用本地优先策略；探索视图区分未验证摘录与假设并展示后台池每日用量；新增迁移 **V106**（`curiosity_topic_consent`：记录 `curiosity_threads.source_entry_id` 并归档来源未知的旧版 `active` 主题）；TaskSync 中已完成/已取消任务不再发出截止信号，纯日期截止覆盖完整本地一天，受支持的 harness 交接保留任务目标。 |
| 调度器 DTN 稳定路由修复 | `ContactNextHop` 最早到达扫描在等代价时按最小节点 ID 破平，避免 DTN 托管在等价中继间抖动（通过 500 次重复测试验证）。 |
| 前端代码清理 | 删除旧版单轮初始化与旧版团队页遗留的死 CSS 选择器（`setup-flow.css` 与 `team.css`）及 5 语词典中 28 个确认无引用的旧 i18n 键，保持 5 语严格对齐。 |

## 升级说明与兼容性

- **从 `v0.2.0`（V105）升级**：启动时自动迁移至 **V106**（`curiosity_topic_consent`），无破坏性配置变更、无线协议新帧。由于 `v0.2.0` 无法直接打开 V106 数据库且自动 `pre-v0.2.0.bak` 仅针对 `schema < 88` 执行，如需保留回退至 `v0.2.0` 的路径，请在升级前先手动备份数据库。
- **从 `v0.1.x`（schema ≤ 87）升级**：首次启动会先生成 `openpanda.db.pre-v0.2.0.bak`（POSIX 下 `0600` 权限），再自动迁移至 **V106**；`v0.1.x` 二进制无法直接打开 V106 数据库。
- **自主工作默认与收敛**：默认 `tempo: light`；无已注册模型时由 `NormalizeForModels` 收敛为 `off`；单模型节点保留 `light` 并将 `balanced`/`abundant` 收敛为 `light`；显式设置 `tempo: off` 时保持 0 后台工作与 0 后台 Token。
- **工具链下限**：需要 Go **1.26.12+**、Node.js/npm（构建 Web 控制台）与 Python 3（运行适配器与语音脚本）。

## 切换常驻进程与回退

原子替换后，已运行进程仍执行旧映像。升级或重启前先用 `panda queue --state running` 确认队列空闲，同时检查 Web/TUI 是否仍有入口模型轮次或 Side 请求。`panda service restart` 仅重启控制台服务；daemon 是独立服务。

| daemon 所在平台 | 已注册服务的重启方式 |
| --- | --- |
| macOS | `launchctl kickstart -k "gui/$(id -u)/com.openpanda.node"` |
| Linux | `systemctl --user restart openpanda.service` |
| Windows PowerShell | `schtasks /End /TN OpenPandaNode` 后 `schtasks /Run /TN OpenPandaNode` |

只对实际已注册的服务执行对应命令。手动启动的进程应先正常退出，再从新路径启动。

**回退步骤**：停止 daemon 与控制台服务，将旧版备份二进制与配套 `adapters/`、`drivers/`、`extensions/voice/` 原子恢复回原位。从 `v0.2.1` 回退至 `v0.2.0` 需同时恢复升级前的 V105 数据库备份（`v0.2.0` 二进制无法打开 V106 数据库）；若需回退至 `v0.1.x`，必须同时恢复 `openpanda.db.pre-v0.2.0.bak`（以及升级前的配置文件备份），切勿用旧二进制直接打开 V106 库，也不要在 SQLite 运行中只复制主库文件作为快照。

## 发布前验证记录与检查项

2026-12-26 本机验证（macOS arm64，Go 1.26.12）：

1. **构建与静态检查**：`make fmt-check`、`make vet`、`make staticcheck`、`make vuln`（0 个可达漏洞）、`make build`、`make build-variants`（原生 lite 与 linux/arm `GOARM=7`）通过。
2. **测试与竞争检测**：`make test-go`、`make race-focused`（含 `core`、`askengine`、`webui/panel` 等并发重点包）、`make adapter-test`（140 项通过、1 项跳过）、`make web-gate`（`tsc --noEmit`、657 项单测通过、`vite build`）以及四项 TUI PTY 契约（`tui-pty-test`、`tui-pty-exit-test`、`tui-pty-side-test`、`tui-pty-sidebar-test`）全部通过。
3. **文档与站点**：`sh scripts/check-docs.sh`（`OK`）与 `make site-check`（53/53）通过。
4. **打包与校验（发版前/CI）**：`make package VERSION=0.2.1`、`sh scripts/verify-release.sh 0.2.1`、`scripts/render-homebrew-formula.sh 0.2.1`、`scripts/check-macos-app.sh dist/OpenPanda.app --allow-unsigned` 与隔离环境 `panda version --json`（确认 `"version": "0.2.1"`、`"schema": 106`）。

## 发布流程与顺序

严格遵循仓库门禁顺序：

1. 通过 PR 合并到 `main`，确保 PR 的全部必需 CI 检查通过；
2. 等待 `main` 分支同一合并提交 SHA 的 push-triggered `Gate` 工作流全绿；
3. 再创建并推送带注释标签 `v0.2.1`，触发 `.github/workflows/release.yml` 构建全部 CLI 归档、macOS `.dmg`、Windows 安装器、`checksums.txt`、`checksums.txt.sig` 与 Homebrew formula；
4. 确认 Release 资产与 GitHub Pages 站点（`.github/workflows/pages.yml`）均发布成功。

## 覆盖边界与已知限制

- **桌面安装包签名**：若仓库 Secrets 未配置 `OPENPANDA_CODESIGN_IDENTITY`、`OPENPANDA_NOTARY_PROFILE`、`OPENPANDA_WIN_CERT_PFX`，则 macOS `.dmg` 为 ad-hoc 签名、Windows `-setup.exe` 未签名，首次打开需按系统提示放行。
- **本机未覆盖项**：正式发布密钥签名与公证、Windows 安装器构建（需 Windows 的 ISCC/signtool）、Windows/Linux 实机运行、新一轮真实多设备跨网回归以及公网官网部署尚未在本机执行。
- **可选依赖与长期门禁**：`extensions/voice/*.py` 运行依赖用户环境中的 `numpy` 与音频设备；EventKit 已授权路径、全部第三方模型中转商与长期自用门禁仍见 [项目现状](status.md)。
