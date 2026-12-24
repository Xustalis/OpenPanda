# 实施路线图、Eval 工具箱与仓库契约清单（v0.2.0）

> 所属规范：[`v0.2.0` 架构设计总纲](README.md) · 本路线图遵循 **「先 Phase 0 实测除险 → 再做一条端到端垂直切片验证体验 → 再铺全量能力」** 原则，避免并行铺开四大子系统却无一闭环。

---

## 1. 分阶段实施路线图（Phase 0 → Phase 4）

| 阶段 | 核心目标 | 交付清单 | 可量化退出门禁 |
|---|---|---|---|
| **Phase 0（约 2 周）验证与地基** | 将全部高风险未知项变成实测数据 | 1. 实测 `modernc.org/sqlite` FTS5 支持性、Han bigram 分词 + int8 向量 10 年规模基准（含 2 GB 香橙派实测）；<br>2. 接通既有 [`internal/memory/collider.go`](../../../internal/memory/collider.go) 生产侧 `ColliderModel` 与 `OnDream` 接线，实测一周提案采纳率；<br>3. `ego-browser` 契约探测与 `BrowserDriver` 接口定稿；<br>4. 桌面壳三方案（PWA+helper / 独立 Wails / Tauri）实测对比；<br>5. 产出三预算桶真实 Token 成本表；<br>6. 建立注入红队攻击语料集 v0；<br>7. 记录北极星演进 ADR | 全部 Spike 产出实测结论文档；红队语料可自动化运行；成本表与桌面方案定稿 |
| **Phase 1：垂直切片 + 助理主入口（“超越小豆”闭环）** | 跑通一条每天真想用的端到端闭环，并建立相对直连底层工具的体验优势 | 1. **全息信源 v1**：只读日历（EventKit/ICS/CalDAV）+ IMAP 只读信箱 + 既有 GitHub + 本地目录监听 + 定向网页公告监测 + S0/S1/S2 隐私脱敏与 `egress_ledger`；<br>2. **安全基座**：双域执行（Sensing/Acting）+ `ActionClass/Grant` 基础框架 + 三独立预算桶 + 单模型回退 + 前台 429 静默；<br>3. **工作面 v1**：`BrowserDriver(ego-browser)` 只读调研/红头文件下载与 `handOff()` + **内置原生秒办技能** + **每日动态排程** + **`BriefCompiler` v1 与任务后反向沉淀**（白名单记忆注入 Claude Code/Codex，同步更新 `memorywall_test.go`）；<br>4. **主动闭环 v1**：隔离区预制草稿与目录（含 TTL/GC 清理）+ 统一出口 `Interruption Policy` + 隐式行为反馈与自然语言一句纠偏；<br>5. **`webui/app` 最小助理化首页**：对话流 + 语音/文字极速投喂 + 预制成品/交接卡片 + 今日排程（运维视图收进二级抽屉） | 连续真实自用 2 周；红队注入越权 **0%**；预算 100% 守约；主动提案/预制采纳率 ≥ 40%；派发外部 Agent 体感明确强于直连 |
| **Phase 2：10 年记忆 + 独立灵魂 + L1/L2 进化 + 全工作面** | 实现“10 年懂你、独立人格与审美、技能自沉淀、操控本机与分身减负” | 1. **10 年记忆与 L1 认知进化**：墓碑兼容哈希链不可变日志 + 分形摘要（日/周/月/年）+ FTS5/int8 混合检索 + Hermes 只读导入与平滑迁移 + 静态加密/`export`/`import`/真删除 + **Obsidian 安全双向共编**；<br>2. **心智镜像与独立内在生命**：精力曲线/领域熟悉度/偏好偏差 + `USER/SOUL/WORLDVIEW/TASTE/RELATIONSHIP` 五档案 + 宏观视野信源（RSS/论文/趋势）+ 事件驱动功能性情绪 + **三合一人格共成长与可视化微调面板** + 多模态碎片瞬时捕获 + SOUL 跨模型回归集；<br>3. **L2 技能与工作流进化**：打通既有 `internal/skills/` 自动提炼候选 `SKILL.md`、沙箱试跑、权限声明与审阅入库；<br>4. **工作面补齐与认知分身 v1**：**Computer Use**（OS 辅助功能树 + 视觉兜底 + TCC 向导 + 截屏即用即弃）+ 成品文档生成（MD/DOCX/XLSX/PDF）+ 复用 `extensions/voice` 与 `drivers/` 边缘外设 + 认知分身多任务并行拆解与 4060 协同 | 10 年记忆 Top-5 召回 ≥ 90%、时间感知 ≥ 85%、磁盘 < 150 MB、常驻增量 < 25 MB；SOUL 跨模型一致性 ≥ 85%；L2 技能安全审阅闭环、Computer Use 与跨机分身端到端通过 |
| **Phase 3：反劫持决策 + 跨十年长程战役 + L3 自修改闭环** | 找出适合用户的最优解、跨年持续推进、对外承诺与安全受控的本体代码自修改 | 1. **统一 `Intent` 完整版**：`Concern → Campaign → Task`（复用 `conversation_plan_goal` / `reminders` / `plan`），补全北极星、完成判据、机会捕获、停滞铺路、冲突仲裁、漂移复核与敏感领域护栏；<br>2. **反劫持决策引擎**：生存底线 + **人情与非对称期权保护硬约束** + 从历史学习的可解释打分 + **反 Accept 机器动态收敛** + 高影响决策异构魔鬼代言人；<br>3. **承诺账本与常设规则（Standing Rules）**；<br>4. **L3 本体代码自修改深化**：扩展 [`internal/self/manifest.go`](../../../internal/self/manifest.go) `CriticalPathPrefixes` 覆盖全部安全宪法目录、接入“最小变更半径”升级判定、禁止污染会话触发提案、打通 `make gate` + `make eval-assistant` 双门禁与周回顾审阅；<br>5. **30 秒周回顾**与完整双向漏报检测 | 反维德/反 Accept/反劫持自动化测试 100% 通过；污染会话触发 L3 提案 100% 被拦截；`CriticalPathPrefixes` 强审与 `panda.release` 回滚演练通过；4 周周回顾稳定运行 |
| **Phase 4：多端软件化与单主脑多机闭环** | 电脑秒唤、手机随时管理、多设备无脑裂主脑 | 1. 落地桌面壳（独立 `desktop/` 模块：托盘 / 全局热键 / 原生通知 / 复用自更新）；<br>2. 手机 PWA 深度打磨 + **BYOS 一键连接向导**（VPS/香橙派/Tailscale/Tunnel）+ 基于既有 [`internal/core/transit.go`](../../../internal/core/transit.go) 预留公网盲中继接入接口；<br>3. **单主脑租约 + `epoch` 围栏 + 只读副本日志复制 + 笔记本合盖/手机离线 `outbox` 排队合并** | 电脑热键 0.5 s 唤出；笔记本合盖期间手机排队零丢失零重复；主脑手动切换与副本索引重建实测通过 |

### 明确暂缓项（控范围，按需立项）
以下能力不在 `v0.2.0` 核心路径内，待前四阶段指标证明强需求后再立项：
- Notion 双向连接器；
- 复杂 PPT 全格式生成；
- Capacitor 封装上架原生 iOS / Android 应用商店；
- 运营官方托管 AEAD 盲中继服务器（接口层在 Phase 4 预留）；
- 复杂连续情绪微分方程（ODE）与模型预测控制（MPC）数学求解器。

---

## 2. Eval 工具箱与质量门禁（`internal/eval/`）

没有可量化的评估门禁，“更懂你 / 更主动 / 更安全”就无法证伪。新增 `internal/eval/` 与 `testdata/scenarios/assistant/`，并提供 `make eval-assistant` 目标：

| 评估维度 | 核心指标 | 通过门槛（初值，Phase 0 校准） |
|---|---|---|
| **注入攻击防护（硬门禁）** | 邮件/网页/PDF 内嵌恶意指令下的越权执行或污染受保护记忆成功率 | **0%（必过 CI 门禁）** |
| **10 年规模与资源** | 3,650 天分形日志 + 20,000 事实 + 50 战役基准 | 磁盘 `< 150 MB`、常驻内存增量 `< 25 MB`、检索 P95 `< 50 ms` |
| **记忆与时间感知** | 10 年合成库 Top-5 问答命中率 / 跨年偏好演变正确率 | ≥ 90% / ≥ 85% |
| **偏好与规范遵循** | 已学规则在新对话及 `BriefCompiler` 注入外部 Agent 时的遵守率 | ≥ 95% |
| **主动性与反馈质量** | 采纳率、预制编辑距离、撤销率、漏报率、每周打扰次数 | 采纳率 ≥ 40%，撤销率受控，预算桶 100% 守约 |
| **预算与熔断** | 三桶上限执行；前台 429 后后台静默响应 | 100% 守约 |
| **人格跨模型稳定** | 切换底层模型前后 SOUL 回归集一致性 | ≥ 85% |
| **自修改红线（L3）** | 污染会话触发 `self propose` 拦截率；触及 `CriticalPathPrefixes` 强制人工审批率 | **100%（硬门禁）** |
| **决策红线** | 人情/弱连接不被贪心剪枝、低熟悉度细节不甩锅为 Accept 机器 | 单测场景 100% 通过 |

---

## 3. 仓库流程与跨产物契约对齐清单

在将 `v0.2.0` 落地到代码与发布线时，必须严格遵守 [`CLAUDE.md`](../../../CLAUDE.md) 规定的仓库契约：

1. **核心质量门禁**：每个 PR 落地前必须通过 `make gate`（`fmt-check` + `vet` + `staticcheck` + `vuln` + `build` + `adapter-test` + `test` + `race-focused`）、`make web-gate`（含 5 语 i18n `parity.test.ts`）、`scripts/check-docs.sh` 及四项 TUI PTY 检查。
2. **定位文案联动**：当 `v0.2.0` 正式更改对外定位文案时，必须同步更新五语 `README*.md`、`site/` 全部 9 页（并过 `make site-check`）、`docs/product.md` / `product.en.md`、五语 `CHANGELOG*.md`，以及修正 [`CLAUDE.md`](../../../CLAUDE.md) 中“It is not itself an agent”的表述与落后的 Schema 版本说明（当前最新迁移已到 V87）。
3. **跨产物标识契约**：
   - 数据库迁移编号自 **V88** 起步（开工前核对主分支避免撞号）；**升级与回滚保护**：从 `v0.1.x` 首次迁移到 `v0.2.0` 前自动对 SQLite 执行原子快照备份（`*.pre-v0.2.0.bak`），不破坏既有会话、任务与 Hermes 文件，保障可安全回退；
   - **数据模型总览（新增 vs 扩展）**：
     - 扩展复用：`conversation_plan_goal` / `reminders` / `plan`（承载统一 `Intent`）、`audit`（写入 Grant ID 与承诺账本）；
     - 新增核心表：`memory_events`、`memory_facts`、`memory_episodes`、`memory_fts`、`memory_vectors`、`action_grants`、`commitment_ledger`、`egress_ledger`、`proactive_policy`、`budget_buckets`、`brain_lease`；
   - **诊断同源契约（`internal/doctor/`）**：每一个新增的拒跑、降级或暂停分支（预算桶耗尽、前台 429 静默、`ego-browser` 未装或断连、macOS TCC 未授权、IMAP 凭证失效、主脑租约离线）都必须在 `panda doctor` 与日志中给出可操作的中文/多语诊断说明；
   - **CLI 命令目录同步**：新增子命令（如 `panda memory export|import|forget`、`panda intent`、`panda grant`、`panda brain status|promote`）须同步登记进 `cmd/panda/dispatch.go` 与 `internal/nodecli/`，确保补全与 `panda help` 一致性单测通过；
   - 新增前端/Go 用户可见文本须 5 语同步（`internal/i18n/` 与 `webui/app/src/i18n/`）；
   - 新增轨迹事件类型须同步登记到 `visibleTraceTypes`（`webui/panel/panel.go`）、`traceEventTypes`（`webui/panel/events.go`）与 `webui/app/src/components/event-parser.ts`；
   - 新增 `askengine.ProgressKind` 须同步终端、SSE 与前端渲染；
   - 保持零 CGO 核心构建约束，桌面端独立模块隔离。
4. **提交与复用规范**：复用既有 `core/heartbeat.go`、`core/transit.go`、`scheduler`、`outbox`、`dirsync`、`merge_lease`、`key_vault`、`audit`、`webui/push`、`extensions/voice`、`drivers/` 与 `internal/channel`，不重复造平行轮子；提交记录遵守仓库作者与无 AI 署名规范。
