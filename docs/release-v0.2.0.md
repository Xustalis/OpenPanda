# v0.2.0 本地测试与发布清单

[English](release-v0.2.0.en.md) · [安装](install.md) · [项目现状](status.md) · [更新日志](../CHANGELOG.zh-CN.md)

v0.2.0「Cynosure」的发布日期为 2026-12-25，最低工具链为 Go 1.26.12，数据库 schema 升级至 **V105**。正式产物、校验值与签名以 GitHub Release 为准。版本号不能证明常驻进程已切换，也不能区分同版本的源码构建。

## 发布前 CI 验证与修正

| 问题与触发条件 | 影响与处理 |
| --- | --- |
| 池化会话 `agentSession.turn()` 返回时立即清空 `s.stderr.evSink` | 独立的 stderr copier goroutine 尚未搬运完 `{"type":"event","ev":"session"}` 时会丢失 `adapter_session_mint`（在 `-race` 与高负载下可复现）；已在清零前按结果信封 `res.SessionID` 去重补投，并新增回归测试（`88e7e717`） |
| Windows 上 `FileCalDAVCredentials` 校验 `info.Mode().Perm()&0o077 != 0` | Go 在 Windows 上为普通文件返回 `0666`，导致合法凭据文件被全部拒绝；已在 Windows 跳过 POSIX 权限位判断，并在 POSIX 平台保留拒绝策略（`88e7e717`、`954ad2b9`） |
| 并发升级多个 SQLite 句柄时，`BEGIN IMMEDIATE` 仅等待默认 5s `busy_timeout` | 在 `-race` 或慢速闪存上，重迁移（如 `phase0_baseline`、v0.2.0 回填）持锁超 5s 会让第二句柄报 `SQLITE_BUSY`；已在 `runMigration` 中对 `SQLITE_BUSY` 增加最长 30s 的有界重试（`954ad2b9`） |
| `scripts/test-installers.sh` 断言未加引号的 systemd `ExecStart` | 与 `scripts/install.sh` 中 `systemd_quote` 产出的引号格式不一致，已对齐并覆盖 Ubuntu CI（`88e7e717`） |
| `TestAcceptMirrors*` 等测试在 `startPair` 建连后再播种任务对 | 对端重连对账 goroutine 抢先回推判决导致 `UNIQUE constraint failed`；已改为先播种任务再建连 |
| Windows 下 POSIX 权限位 / shell stub 测试与 `file:///C:/...` 断言 | 补齐 `relay_defaults_test.go`、`v020_migration_test.go`、`web_research_test.go`、`caldav_test.go` 的平台跳过或条件断言，并修正 `pdf_test.go` 对 RFC 8089 前导 `/` 的预期（`88e7e717`、`954ad2b9`） |
| Inno Setup 6.7.1 未自带 `Languages\ChineseSimplified.isl` | Windows 安装器打包在发布流水线中中止；已改为 `#ifdef HaveChineseSimplified` 条件引入，仅在检测到该语言包时启用中文向导，否则使用内置 `Default.isl` 英文向导（同时为 `openpanda.iss` 补充 UTF-8 BOM 防乱码） |

## 升级说明与兼容性

- **自动备份与前向迁移**：从 `v0.1.x`（schema ≤ 87）升级时，启动迁移会先生成 `openpanda.db.pre-v0.2.0.bak`（POSIX 下 `0600` 权限）。迁移完成后 schema 为 **V105**，`v0.1.x` 二进制无法直接打开已迁移数据库。
- **配置默认与收敛**：自主工作默认 `tempo: light`。无已注册模型时由 `NormalizeForModels` 收敛为 `off`；单模型节点保留 `light`，并将 `balanced`/`abundant` 收敛为 `light`；显式设置 `tempo: off` 时保持 0 后台工作与 0 后台 Token。旧版槽位与模型池配置在启动时自动合并一次并保留备份。
- **线协议兼容**：`EdSigV2` 握手签名覆盖 `XPub` 与 `Caps` 并保留降级防护，同时通过 `AuthHopsSig` 与 `legacyMaxContextDataBytes` 维持与 `v0.1.7` 节点的兼容性。
- **工具链下限**：需要 Go **1.26.12+**、Node.js/npm（构建 Web 控制台）与 Python 3（运行适配器与语音脚本）。

## 切换常驻进程与回退

原子替换后，已运行进程仍执行旧映像。升级或重启前先用 `panda queue --state running` 确认队列空闲，同时检查 Web/TUI 是否仍有入口模型轮次或 Side 请求。`panda service restart` 仅重启控制台服务；daemon 是独立服务。

| daemon 所在平台 | 已注册服务的重启方式 |
| --- | --- |
| macOS | `launchctl kickstart -k "gui/$(id -u)/com.openpanda.node"` |
| Linux | `systemctl --user restart openpanda.service` |
| Windows PowerShell | `schtasks /End /TN OpenPandaNode` 后 `schtasks /Run /TN OpenPandaNode` |

只对实际已注册的服务执行对应命令。手动启动的进程应先正常退出，再从新路径启动。

**回退步骤**：停止 daemon 与控制台服务，将旧版备份二进制与配套 `adapters/`、`drivers/`、`extensions/voice/` 原子恢复回原位；若数据库已升至 V105，需恢复 `openpanda.db.pre-v0.2.0.bak`（以及升级前的配置文件备份），切勿用旧二进制直接打开 V105 库，也不要在 SQLite 运行中只复制主库文件作为快照。

## 发布前验证项

1. **构建与静态检查**：`make fmt-check`、`go mod tidy -diff`、`go vet ./...`（含 `GOOS=linux`、`GOOS=windows`）、`staticcheck ./...`、`govulncheck ./...`（无可达漏洞）。
2. **测试与竞争检测**：`make test-go`、`make race-focused`、`make test-python`、`make web-gate`、四项 TUI PTY 契约（`tui-pty-test`、`tui-pty-exit-test`、`tui-pty-side-test`、`tui-pty-sidebar-test`）。
3. **跨平台与安装器**：macOS/Windows 全量测试、Ubuntu/Windows 安装器回归（`scripts/test-installers.sh` / `test-installers.ps1`）、`sh scripts/check-docs.sh`、`make site-check`、`sh scripts/check-actions-pinned.sh`。
4. **打包与校验**：`make package VERSION=0.2.0`、`sh scripts/verify-release.sh 0.2.0`、`scripts/render-homebrew-formula.sh 0.2.0`、`scripts/check-macos-app.sh dist/OpenPanda.app --allow-unsigned`。
5. **端到端自检**：隔离环境下验证 `panda version --json`（`schema: 105`）、`init`（`0600` 权限）、`detect --json`、`channel status`、`mcp` 工具面、`daemon` 与多阶段 `plan run`。

## 发布流程与顺序

严格遵循仓库门禁顺序：

1. 通过 PR 合并到 `main`，确保 PR 的全部必需 CI 检查通过；
2. 等待 `main` 分支同一合并提交 SHA 的 push-triggered `Gate` 工作流全绿；
3. 再创建并推送带注释标签 `v0.2.0`，触发 `.github/workflows/release.yml` 构建全部 CLI 归档、macOS `.dmg`、Windows 安装器、`checksums.txt`、`checksums.txt.sig` 与 Homebrew formula；
4. 确认 Release 资产与 GitHub Pages 站点（`.github/workflows/pages.yml`）均发布成功。

## 覆盖边界与已知限制

- **桌面安装包签名**：若仓库 Secrets 未配置 `OPENPANDA_CODESIGN_IDENTITY`、`OPENPANDA_NOTARY_PROFILE`、`OPENPANDA_WIN_CERT_PFX`，则 macOS `.dmg` 为 ad-hoc 签名、Windows `-setup.exe` 未签名，首次打开需按系统提示放行。
- **可选依赖与真机范围**：`extensions/voice/*.py` 已做语法检查，但实际运行依赖用户环境中的 `numpy` 与音频设备；真实多设备跨网、EventKit 已授权路径、全部第三方模型中转商及长期自用门禁仍见 [项目现状](status.md)。
- **CI runner 容量**：GitHub Actions `macos-latest` / `macos-15` arm64 runner 在高峰期可能触发排队超时取消，需确认重跑通过后再合并与打标签。
