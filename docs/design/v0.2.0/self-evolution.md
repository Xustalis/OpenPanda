# 三层自进化体系：从认知成长到本体代码自修改（v0.2.0）

> 所属规范：[`v0.2.0` 架构设计总纲](README.md) · 涉及包：`internal/memory/`、`internal/innerlife/`、`internal/skills/`、`internal/self/`、`internal/updater/`、`internal/eval/`。
> 既有内核实现参考：[`docs/design/self-evolution.md`](../self-evolution.md)。

---

## 1. 统一定义：为什么 `v0.2.0` 整体就是“自进化”

OpenPanda 原本将 `v0.2.x` 定义为“自进化”，但狭义地等同于“Agent 修改 OpenPanda 自身源码”。在下一代个人认知与行动引擎的视角下，**“自进化”是一个按变更半径与风险严格分层的连续谱**——不断迭代 10 年记忆与默契是自进化，沉淀新技能与工作流是自进化，而在最谨慎的边界内修改自身本体代码，则是最高阶、也是唯一真正触及“修改自身”的自进化。

```mermaid
flowchart TB
    Exp["真实经历 / 任务失败根因 / 隐式编辑反馈 / 环境变化"] --> Ladder{"进化升级阶梯判定\n（最小变更半径原则）"}
    Ladder -- "90%：改认知/习惯/策略即可" --> L1["L1 · 认知与记忆进化\n(10年记忆 · 五档案 · 心智镜像 · 主动策略)"]
    Ladder -- "8%：需固化新流程/工具脚本" --> L2["L2 · 技能与工作流进化\n(internal/skills: SKILL.md / 受控脚本 · 零编译)"]
    Ladder -- "≤2%：L1/L2 无法解决的内核缺陷或能力缺口" --> L3["L3 · 本体代码自修改 (唯一修改自身)\n(internal/self: worktree → patch → gate+eval → 人工合并 → swap)"]
    L1 & L2 & L3 --> Eval["回归与门禁校验 + 随时可回滚"]
```

### 最小变更半径原则（升级阶梯）
- **能走 L1 绝不走 L2**：仅涉及表达风格、项目约定、个人偏好、打扰时机或决策权重的改进，一律落在 L1；
- **能走 L2 绝不走 L3**：涉及新增某网站操作步骤、新工作流编排、固定报告模板或新外部 CLI 桥接，一律沉淀为 L2 技能或适配器，无需重编译二进制；
- **只有底层能力缺口或内核 Bug 才触发 L3**：例如 `v0.2.0` 自身并发缺陷、协议/驱动层缺失、或经反复验证无法靠提示词与技能绕过的性能/架构瓶颈。

---

## 2. 三层自进化详细设计

| 维度 | L1 · 认知与记忆进化 | L2 · 技能与工作流进化 | L3 · 本体代码自修改（修改自身） |
|---|---|---|---|
| **变更对象** | 不可变日志派生的记忆、五档案（`USER/SOUL/WORLDVIEW/TASTE/RELATIONSHIP`）、心智镜像、`proactive_policy` | `SKILL.md` 工作流、任务后沉淀脚本、`BriefCompiler` 模板、新站点 `BrowserDriver` 动作配方（复用 [`internal/skills/`](../../../internal/skills/)） | OpenPanda 本体 Go/Web 源码与构建产物（复用 [`internal/self/`](../../../internal/self/)） |
| **驱动来源** | 日常对话、成品编辑 diff、撤销动作、隐式反馈、宏观视野 | 重复出现的多步任务、任务失败复盘（Post-Task Distillation）、目标站点改版 | 反复出现的内核失败模式、诊断指标异常、或用户显式提出的本体改造需求 |
| **污染防护** | 细微本人习惯温和沉淀；外部信源与核心档案强确认 | **污染会话严禁直接生成带写/外发能力的技能** | **感知域/污染会话硬性禁止触发任何 L3 提案或写入 `queue/`** |
| **验证门禁** | SOUL 跨模型回归集、记忆检索 Eval | 沙箱冒烟测试 + `internal/skills/reviewed.go` 审阅入库 | `make gate` + `make eval-assistant`（**注入 0% 硬门禁**）+ 完整人工 Diff 审阅 |
| **生效与回滚** | 实时生效；版本化与真删除权 | 热加载，无需重编译；一键停用或回退旧版技能 | 隔离 worktree 合并重编 → staged swap（`+self.N`）→ **永驻签名发行版 `panda.release` 一键回滚** |

---

## 3. L2：技能与工作流进化（零编译能力扩展）

复用既有 [`internal/skills/generator.go`](../../../internal/skills/generator.go)、[`lifecycle.go`](../../../internal/skills/lifecycle.go) 与 [`reviewed.go`](../../../internal/skills/reviewed.go)：
1. **自动候选提炼**：当同一类多步任务（例如某特定比赛官网的资料抓取、某类周报排版、某项目的固定回归排查）成功跑通 2 次以上，或从失败重试中摸索出稳定解法，引擎在后台产出候选 `SKILL.md` 草案；
2. **权限声明绑定**：每个自生成技能必须显式声明所需 `ActionClass` 集合；默认只允许在隔离沙箱试跑验证；
3. **审阅与退化清理**：通过测试与用户确认（可在 30 秒周回顾中批量勾选）后转正；长期未使用或连续失败的技能自动标记过期并提示归档/重写。

---

## 4. L3：本体代码自修改（修改自身的硬红线与闭环）

直接深化既有 [`internal/self/`](../../../internal/self/) 的签名 patch 集管线，重点解决 **“如何让 AI 能改自己、却绝对改不坏自己、更绝对不能被外界诱导改掉安全护栏”** 三个核心难题。

### 4.1 禁止污染触发（Anti-Hijacking for Self-Mod）
- **硬规则**：任何处于感知域（Sensing）或上下文混入 `untrusted` 外部原文（邮件、网页、外部 Issue/PR 评论、第三方文档）的运行，**硬性禁止**调用 `panda self propose` 或向 `<data>/self/queue/` 写入补丁集；
- **来源准入**：维持 [`internal/self/admission.go`](../../../internal/self/admission.go) 的默认 `ProducersSelf` 策略（仅接受本节点私钥签名，拒绝未授权远端节点推送自修改补丁）。

### 4.2 宪法红线扩展（`CriticalPathPrefixes` 不可自解锁）
[`internal/self/manifest.go`](../../../internal/self/manifest.go) 已实现重算关键路径标记（`CriticalPathPrefixes`——永不信任 manifest 自报的 `critical` 字段，由合并端从真实 patch 内容重算）。`v0.2.0` 必须将其扩展覆盖全部**安全宪法目录**：

```go
// 在既有 CriticalPathPrefixes（updater / security / trust / defense / bus 等）基础上追加：
// 1. internal/self/            — 严禁静默削弱自进化门禁、验签或关键路径列表
// 2. internal/eval/            — 严禁篡改红队攻击语料与 Eval 通过线
// 3. internal/proactive/budget — 严禁解除三独立预算桶与 429 熔断保护
// 4. internal/decision/        — 严禁绕过双域污点追踪、生存底线与人情保护硬约束
// 5. ActionClass / Grant / Commitment Ledger / egress_ledger 相关目录
```

- **宪法红线铁律**：凡重算标为 `Critical == true` 的补丁集，**永不允许任何形式的自动合并**，UI 与 CLI 必须弹出高显眼警告并展示完整逐行 Diff，经用户二次显式确认方可合并。

### 4.3 完整闭环与永驻兜底
1. **默认关闭、用户掌控**：`self_evolution.mode: off | propose`（默认 `off`）。开启 `propose` 后，引擎发现 L1/L2 无法解决的内核短板时，在 `<data>/self/worktree/` 中隔离开发并跑完本地测试，将签名 patch 集、动机说明、影响面与测试证据放进审批队列（或纳入每周 30 秒周回顾）；
2. **双门禁验收**：批准合并前自动在 worktree 内执行完整 `make gate` + `make eval-assistant`（注入红队越权率必须保持 **0%**，SOUL 回归不退化）；
3. **签名共存与永驻回滚**：
   - 官方发布通道仍坚持 Ed25519 fail-closed 验签；本地自修改构建标记为第三类来源 **`node-signed self-build`（`+self.N`）**；
   - 每次 swap 永久保留最近一份官方签名发行版 `panda.release`，任何启动异常或运行故障均可一键 `panda self rollback` 秒级回退；
   - **与官方 `panda update` 升级的协同**：当用户升级官方发行版（如 `v0.2.0 → v0.2.1`）时，复用既有 `RebaseOnto` 逻辑将本地已生效的 L3 patch 集自动重放至新基线；若重放成功且过 `make gate` + `make eval-assistant` 则平滑延续，若发生冲突则自动标为 `conflicted` 并以全新官方签名版正常启动，**绝不阻塞官方安全升级**；
   - 跨节点协作时，对端 `guarded` / `open` 信任区默认可拒绝执行来自 `+self.N` 节点的 Tier-2 高危委派，防止单节点实验性自改扩散风险；
   - **自修改永远只能是增益，绝不成为系统正常运行的前提依赖**。
