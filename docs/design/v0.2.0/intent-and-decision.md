# 统一 Intent 模型、跨十年长程战役与反劫持决策引擎（v0.2.0）

> 所属规范：[`v0.2.0` 架构设计总纲](README.md) · 涉及包：`internal/intent/`、`internal/decision/`、`internal/core/`、`internal/reminders/`、`internal/plan/`。

---

## 1. 统一 `Intent` 模型与跨十年长程战役

### 1.1 收敛七套重叠概念
`v0.1.x` 及早期构想中并存着七套“待推进的事”：关切池、`UNRESOLVED.md`、Campaign、Task、Todo、`internal/reminders` 与既有持久化会话目标 `conversation_plan_goal`（Schema 77，见 [`conversation-plan-goal.md`](../../conversation-plan-goal.md)）。若再平行新建一套 Saga 表，状态同步与排期必将分裂。

`v0.2.0` 将其统一为单一 **`Intent`** 实体，直接扩展复用 `conversation_plan_goal`、`reminders` 与 `plan/queue`：

```text
Concern（关切：零承诺，0 Token 休眠，自然衰减）
   ├── 来源 A：世界侧碰撞（保留既有 UNRESOLVED.md 与 Collider，撞跨界问题与宏观灵感）
   └── 来源 B：用户侧关切（未闭环线索、被动信源、碎片念头）
        │
        │ 证据累积 / 用户确认
        ▼
Campaign（长程战役：月 ~ 十年，休眠-唤醒型活态目标，非连续执行但持续推进）
        │
        │ 拆解为具体可执行步骤
        ▼
Task / Plan（小时 ~ 天，直接复用既有 scheduler / queue / worktree / plan 交付内核）
```

### 1.2 `Intent` 核心字段（扩展复用既有存储）
```go
type Intent struct {
    ID                  string   // 复用或关联 conversation_plan_goal / task ID
    Kind                string   // "concern" | "campaign" | "task"
    Origin              string   // "world_collider" | "user_explicit" | "emergent_discovered"
    Horizon             string   // "day" | "week" | "quarter" | "year" | "decade" | "lifetime"
    Title               string
    NorthStarMD         string   // 愿景与不可妥协底线（Campaign 级）
    DoneCriteria        string   // 明确完成判据（例如“如何算减脂成功 / 比赛完赛”）
    Owner               string   // "user" | "assistant" | "joint"
    CurrentPhase        string
    KeyBottleneck       string   // 当前最卡脖子的 1 个瓶颈
    OpportunityPatterns []string // 机会捕获特征（供 FTS5/向量在日常碎片中毫秒级碰撞）
    DomainSafety        string   // "general" | "health_plan_only" | "finance_record_only"
    Salience            float64  // 活跃权重，随时间自然衰减
    StagnationDays      int
    NextReviewAt        int64    // 定期漂移复核时间
    Status              string   // "active" | "dormant" | "advancing" | "achieved" | "pivoted" | "archived"
}
```

### 1.3 长程战役的五大推进机制
针对减肥计划、长期项目、从小到大的梦想乃至跨十年目标（**不需要一个 Session 跑十年，而是休眠-唤醒-机会捕获**）：
1. **双轨诞生**：既支持用户显式设立北极星战役，也支持引擎从数月的对话、笔记与被动信源中隐式发现用户真正在意的长期愿望，经用户点头升格为 `Campaign`。
2. **日常渗透与机会捕获（Opportunistic Advancement）**：平时 **0 Token 休眠**；当用户在日常对话随口提到一个朋友、一篇论文、一条新闻，或被动信源（邮件/日历/网页监测）出现新线索时，Go 内核以毫秒级碰撞 `OpportunityPatterns`——命中即唤醒，顺势把某条沉睡半年的战役向前推一小步。
3. **停滞铺路而非机械打卡**：战役停滞过久时，不发烦人的“今日打卡提醒”，而是在主动预算内先替用户把最难迈出的第一步铺好（例如拉好最新进展、建好最小草稿或排掉一个小阻力），再找合适时机自然递给用户。
4. **冲突仲裁与目标漂移复核**：
   - 当两条战役争抢同一周的精力或截止窗口时，由决策引擎结合优先级与人情约束给出取舍建议；
   - 到达 `NextReviewAt` 时主动复核“半年后你的想法变了吗”，允许战役优雅转向（`pivoted`）或归档（`archived`），拒绝僵化推进过时目标。
5. **敏感领域护栏**：健康（如减脂/作息）与财务类战役严格限定为计划拆解、记录与提醒（`health_plan_only` / `finance_record_only`），**绝不冒充医疗诊断或投资结论**。

---

## 2. 反劫持决策引擎（`internal/decision`）

> 目标：给出的不是冷冰冰的“教科书问题最优解”，而是**“适合你这个人的最优解”**——同时克服三大死穴：**反选择甩锅与 Accept 机器**、**反冷血维德式贪心剪枝**、**防污染与认知劫持**。

### 2.1 硬约束 + 可解释打分（拒绝脱离数据的“数学表演”）
不在缺乏数据来源时强行套用黑盒 MPC（模型预测控制）或手填玄学效用权重，而是采用 **“Go 确定性硬约束 + LLM 生成候选 + 从历史学习的渐进打分”**：

1. **Go 内核确定性硬约束（不可被模型绕过）**：
   - **生存底线约束（Ruin Avoidance）**：一票否决会导致不可逆崩盘、严重违约或长期健康透支的激进方案（克服“维德式不择手段但极易暴毙”的缺陷）。
   - **人情与社会资本保护公理（Anti-Cold-Pruning Invariant）**：人类是群居生物，人际信任、承诺兑现、人情往来与弱连接交友具有极高长尾价值。所有涉及**人情、关系维护、已许诺事项**的候选均带**硬保护下限**，引擎**严禁**以“短期 ROI 低 / 偏离主线效率”为由擅自替用户推脱或建议一刀切砍掉。
   - **非对称期权价值保护（Serendipity Option Value）**：对低成本、风险封顶、但未来可能带来非线性大机会的探索（认识有趣的人、参加黑客松、顺手帮朋友小忙），默认保留探索配额，禁止短视贪心剪枝。
2. **渐进权重学习与可解释输出**：
   - 候选方案在效率、精力摩擦、长期战役推进度、社会资本与期权价值五个维度上的偏好权重，**从用户真实的采纳、修改与否决历史中缓慢学习**（有界更新），而不是拍脑袋写死。
   - 每条重要建议必须同时输出：**“为什么推荐它（结合你过往的哪条规律）”**与**“这个选择最可能在什么情况下出错”**。

### 2.2 动态交互收敛协议（反甩锅 & 反 Accept 机器）
在 `internal/decision/autonomy_router.go` 中，基于三维函数 `F(领域熟悉度, 动作可逆性, 后果半径)`（领域熟悉度来自心智镜像 [`memory-and-innerlife.md`](memory-and-innerlife.md) §2.2）决定交互形态：

| 场景分类 | 典型例子 | 引擎行为（禁止逼用户盲点 Accept） |
|---|---|---|
| **可逆 + 执行细节 / 用户不熟领域** | 技术子方案选型、目录结构整理、常规依赖修复 | **直接收敛出单一最优方案并先推进**，事后附一句“为什么这么选”与一键撤回/换路，不弹窗甩 3 个选项 |
| **可逆 + 中等战略分岔** | 两个功能先后排期、方案路线取舍 | **给出明确主推单一方案**（不骑墙甩锅），附一句核心代价说明，用户可直接推翻 |
| **不可逆 / 高代价 / 底层价值观取舍** | 对外重大承诺、架构不可逆迁移、职业/人际关键选择 | 将专业晦涩的选项**翻译为用户懂的真实生活代价与 3 个月后影响**，附反方压测后由用户拍板 |

### 2.3 防污染与反认知劫持双防线
当一个极度懂用户的引擎说“按我这几年对你的了解，选 B 更好”时，若其上下文被恶意网页、邮件或单家模型偏置污染，危险程度远高于普通 Prompt Injection。

1. **双域隔离 + 会话级污点传播**（详架构见 [`security-brain-and-clients.md`](security-brain-and-clients.md) §1.1）：任何包含 `untrusted` 外部原文的推理运行，其输出一律继承污染标记，Go 内核硬性禁止该输出修改用户价值权重、`SOUL`/`RELATIONSHIP` 档案或授权记录。
2. **高影响力决策的异构魔鬼代言人（Cross-Model Devil's Advocate）**：
   - 仅在高影响力个人决策时触发（控成本）；
   - 若用户配置了多家模型供应商，自动交叉调用第二家模型以独立“魔鬼代言人”视角审查首轮建议——专门排查**单源偏置、外部文本诱导痕迹、隐性假设盲区与最坏反例**，并将反方质询结果诚实呈现给用户。
