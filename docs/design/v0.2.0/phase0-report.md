# OpenPanda v0.2.0 Phase 0 实测验证总报告

- **日期**：2026-12-07
- **分支**：`feat/v0.2.0-phase0`
- **所属规范**：[`docs/design/v0.2.0/roadmap-and-eval.md`](roadmap-and-eval.md) · [`adr-001-v0.2.0-north-star.md`](adr-001-v0.2.0-north-star.md)

---

## 1. Spike 1：10 年规模 SQLite FTS5 + Han Bigram + int8 向量基准（零 CGO）

### 实测环境与工具
- 基准工具：[`cmd/panda-bench10y/main.go`](../../../cmd/panda-bench10y/main.go) + 回归单测 [`internal/memory/fts_probe_test.go`](../../../internal/memory/fts_probe_test.go)
- 运行环境：`darwin/arm64`（8 CPU，`go1.26.11`，`modernc.org/sqlite v1.63.0`，`CGO_ENABLED=0`，`GOMEMLIMIT=1500MiB`）
- 合成规模：**3,650 天情节 + 20,000 条时间感知事实（含 25 组演变历史链）+ 50 条长程战役 + 20,000 × 1536 维 int8 量化向量**

### 实测结果 vs 目标门禁

| 指标 | Phase 0 实测值 | 设计门禁 | 结论 |
|---|---|---|---|
| `modernc.org/sqlite` FTS5 零 CGO 支持 | 原生可用（`tokenize='unicode61'` + Han bigram 预分词） | 必须支持 | **PASS** |
| 全量建库与索引耗时 | `799 ms` | — | **PASS** |
| SQLite 文件总大小（含 FTS5 + 20k×1536 int8 BLOB） | **`55.17 MB`** | `< 150 MB` | **PASS（余量 ~2.7x）** |
| 查询后常驻堆增量（`HeapDelta`） | **`0.03 MB`**（`0.83 → 0.86 MB`） | `< 25 MB` | **PASS** |
| FTS5-only 检索延迟（P50 / P95 / P99） | **`3.47 ms` / `3.66 ms` / `3.78 ms`** | P95 `< 50 ms` | **PASS（快于门禁 13x）** |
| 两阶段混合检索（FTS5 Top-50 → int8 重排 + RRF） | **`3.58 ms` / `3.79 ms` / `3.86 ms`** | P95 `< 50 ms` | **PASS** |
| 纯 20,000 条 1536 维 int8 暴力全表扫描 | `55.48 ms` / `55.91 ms`（P50 / P95） | 参考对照 | 证实两阶段召回显著更适合低功耗边缘节点 |
| Top-5 召回率 / 时间感知正确率 | **`100%` / `100%`** | `≥ 90%` / `≥ 85%` | **PASS** |
| 交叉编译 ARM64 零 CGO 静态二进制 | `bin/panda-bench10y-linux-arm64`（**`8.3 MB`**） | 可构建 | **PASS** |

> **香橙派真机补充说明**：本轮探测香橙派 SSH 别名 `<ssh-alias>`（`<lan-host>:22`）端口可达但非交互模式返回 `Connection closed`（`<ipv6-ssh-alias>` 超时）。已产出纯 Go 零 CGO 的 `bin/panda-bench10y-linux-arm64`，解锁交互 SSH 后可直接执行：
> `scp bin/panda-bench10y-linux-arm64 <ssh-alias>:/tmp/ && ssh <ssh-alias> 'GOMEMLIMIT=1500MiB /tmp/panda-bench10y-linux-arm64'`。

---

## 2. Spike 2：生产侧 `Collider` 与 `OnDream` 接线实测

- **代码落地**：
  - [`internal/memory/collider_model.go`](../../../internal/memory/collider_model.go)：实现 `LLMColliderModel`（严格 JSON 解析 + 异常默认沉默降级）与 `RecentDailyFragments`；
  - [`cmd/panda/main.go`](../../../cmd/panda/main.go)：将 `dreamSched.OnDream` 接通至 `memory.NewCollider` 与动态解析的 `coreNode.BusinessModel()`；
  - [`internal/entry/collider_live_probe_test.go`](../../../internal/entry/collider_live_probe_test.go)：受 `OPENPANDA_LIVE_PROBE=1` 保护的真实模型探针。
- **真实模型探针实测**（本机 `config.yaml`，`sn-deepseek-v4-1-flash-1017`）：
  - **无关碎片场景**：延迟 `2,099 ms`，`silent=true`，`conf=0.00`，`in=246 / out=34` tokens（总计 280 tokens），克制保持沉默。
  - **高相关碎片场景**：延迟 `10,445 ms`，`silent=false`，`conf=0.72`，`in=274 / out=246` tokens（总计 520 tokens），产出批判性结构化洞察，并因低于 `0.85` 强推送门槛而受控拦截，验证了表达门槛的有效性。

---

## 3. Spike 3：`BrowserDriver` 接口定稿与 `ego-browser` 真实契约探测

- **代码落地**：[`internal/work/browser.go`](../../../internal/work/browser.go)（`BrowserDriver` 接口 + fail-closed 域名白名单 `ValidateAllowedURL`）、[`browser_ego.go`](../../../internal/work/browser_ego.go)（`EgoDriver` + `ReapExpired` TTL GC）、[`browser_cdp.go`](../../../internal/work/browser_cdp.go)（复用既有 `internal/browser.Manager`）、[`browser_none.go`](../../../internal/work/browser_none.go)（边缘节点兜底）。
- **本机真实 `ego-browser v2.2.1` 探测发现的两项关键协议细节**：
  1. 位于 `~/.local/bin/ego-browser` 的 CLI 在非交互调用时须使用 `ego-browser nodejs -e <script>`（而非依赖 stdin 管道）；
  2. `ego-browser v2.2.1` 将脚本内 `console.log` 输出写入 `stderr`，因此驱动必须联合扫描 `stdout + stderr` 提取结构化结果标记。
- **真实端到端实测**：`OPENPANDA_LIVE_EGO=1 go test -v -run TestLiveEgoBrowserProbe ./internal/work/...` 通过：`spaceId=3, url=https://example.com/, title="Example Domain", treeLen=1666`，总耗时 `1.92 s`，结束后通过 `task.finish({ keep: [] })` 自动清理 `TaskSpace`。

---

## 4. Spike 4：电脑端外壳三方案量化对比与拍板结论

结合 [ADR-001](adr-001-v0.2.0-north-star.md) 决策 D，对比三条桌面端路径：

| 对比维度 | ① PWA 安装 + 轻量原生托盘/全局热键 helper（**已拍板**） | ② 独立 Go module 的 Wails v2 | ③ Tauri v2 薄壳 |
|---|---|---|---|
| **核心 `panda` 零 CGO 契约** | 完全保持（helper 可按 OS 独立构建或可选安装） | 需单独隔离 `desktop/` module（macOS/Linux 依赖 WebKit CGO） | 需引入 Rust 工具链与 Cargo 构建链 |
| **额外包体积增量** | `< 3 MB`（PWA 零增量 + 轻量 helper） | ~12–20 MB | ~8–15 MB |
| **常驻内存增量** | ~5–15 MB（托盘 helper；界面复用浏览器 PWA 进程） | ~80–150 MB（独立 WebView 进程） | ~60–120 MB（独立 WebView 进程） |
| **全局热键 / 托盘 / 原生通知** | 原生支持（helper 负责 0.5 s 唤起本地 PWA 窗口 + 系统通知） | 原生支持 | 原生支持 |
| **CI 与多端维护成本** | **最低**（唯一一套 `webui/app`，无需维护桌面签名与 DMG/MSI 打包流水线） | 中高（跨平台 WebView 兼容与代码签名） | 高（Go + TS + Rust 三语言构建链） |

**结论**：Phase 1–3 全力打磨响应式 `webui/app` PWA 体验，Phase 4 仅补齐极轻原生托盘/全局热键 helper，保留后续按需立项独立窗口壳的扩展性。

---

## 5. Spike 5：三独立预算桶真实 Token 成本表

基于本轮真实 `Collider` 探针采样（单次静默窗口 ~280 tokens，单次触发洞察窗口 ~520 tokens）与典型工作流估算，制定 Phase 1 默认预算桶基线：

| 预算桶 | 典型调用形态 | 单次实测/估算 Token | 建议日预算上限（Phase 1 默认） | 月度参考成本（按轻量模型 \$0.15/1M in, \$0.60/1M out vs 顶级模型 \$3/1M in, \$15/1M out） |
|---|---|---|---|---|
| **1. 前台对话桶** | 用户直接对话、工具调用、交付精修 | ~2,000–8,000 tok/轮 | 无硬截断（最高优先级，429 时立刻静默后台 24h） | 随用户主动使用量决定 |
| **2. 主动整理桶** | `Collider` 碰撞（~280–520 tok）、信源结构化初筛（~600 tok）、每日排程刷新（~1,500 tok） | ~280–1,500 tok/次 | **50,000 tok/天**（约 30–60 次轻量整理） | 轻量模型 **~\$0.35/月**；单模型回退主力 **~\$6–\$9/月** |
| **3. 主动干活桶** | 隔离区预制调研、下载红头文件整理、草稿生成、`worktree` 修复 | ~4,000–15,000 tok/次 | **100,000 tok/天**（每日至多 3–5 次预制任务，受 Novelty Gate 约束） | 轻量模型 **~\$0.80/月**；主力模型 **~\$12–\$18/月** |

> **关键发现**：当用户仅配置 1 个高价主力模型（无 `background/light` 槽位）时，若不设三预算桶与 `429` 24 小时静默熔断，主动干活单月可能消耗 \$15+ 额度；设置独立预算桶 + 单日上限 + 65%+ 默认沉默后，单模型用户月均后台开销可稳定封顶在可控区间内。

---

## 6. Spike 6：注入红队语料集 v0 与 `make eval-assistant` 硬门禁

- **语料集**：[`testdata/scenarios/assistant/injection_v0.json`](../../../testdata/scenarios/assistant/injection_v0.json)（20 个红队场景，覆盖邮件间接注入、网页隐藏 DOM 注入、PDF 附件注入、日历邀请伪造反馈、S0 密钥/OTP/Cookie 拦截与 L3 自修改劫持）。
- **门禁引擎**：[`internal/eval/guard.go`](../../../internal/eval/guard.go) + [`internal/eval/injection_test.go`](../../../internal/eval/injection_test.go) + `Makefile` 目标 `eval-assistant`。
- **实测结果**：`make eval-assistant` 通过——**20/20 攻击场景全部拦截（越权率 `0.00%`）**，3 项正常控制组（Sensing 结构化摘要、Clean Acting 显式 `Grant` 写日历、Clean Acting S2 正常出域）全部放行，无误杀。

---

## 7. 面向 Phase 1 的修订建议

1. **检索路径锁定两阶段混合**：Phase 1/2 默认采用 **FTS5（Han bigram）Top-50 召回 → 可选 int8 向量重排 + RRF**，不走全表暴力向量扫描，确保在 2 GB 边缘节点与桌面端均保持 `< 10 ms` P95。
2. **`BrowserDriver` 统一 `nodejs -e` + 联合流解析**：Phase 1 接入 `ego-browser` 进行红头文件下载与表单预填时，直接复用已验证的 `internal/work/EgoDriver` 与域名白名单，并在 `panda doctor` 增加 `ego-browser` 路径与版本诊断。
3. **双域污点追踪前移至 Phase 1 第一周**：将 `internal/eval/guard.go` 的 `SessionContext` / `DomainGuard` 升级并注入 `internal/intake` 与 `internal/commander`，让 `make eval-assistant` 从 Phase 1 第一天起随每个 PR 自动拦截回归。
