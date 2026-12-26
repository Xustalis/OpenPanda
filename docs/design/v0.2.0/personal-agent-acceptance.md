# Personal Agent 验收与恢复

本文对应开发分支。发布版本的能力以发行说明为准。

## 一件事由谁完成

| 操作 | 预期行为 | 验证入口 |
|---|---|---|
| 点名两人做一份动画 | 选一人或分工。只有明确要求多版时才分别交付 | `TestTeamDeliveryOnce`、`TestTaskSubmitAndTaskJSONShareDuplicateGuard` |
| 允许其他已授权员工接手 | 仅本轮生效，首选可用时备用员工不抢单 | `TestTurnBackupsRequireExistingAuthorization`、`TestTaskRankingHonoursPreferredHarnessAndRoster` |
| 询问 DeepSeek Harness 无法启动的原因 | 读取本机 CLI 状态及最近一次本机执行记录。没有可用日志时不推断故障原因 | `TestHarnessDiagnosisIsNotRepositoryReview` |
| 遇到启动前拒绝 | 在许可范围内自动换人。已经调用工具、外部操作结果未知等情况先核实 | `TestDSHNoAdapterFallsThroughOnlyBeforeWork`、`TestAgentSessionTimeoutDoesNotReplayCompletedSideEffects` |
| 输入「换 Codex 继续」或从任务执行卡片转交 | 保留目标和补充指令，隔离原生会话。任务详情可查看交接记录 | `TestSwitchEmployeePreservesGoalWithoutNativeSession` |
| 输入「让另一台电脑接手」 | 设备获准且能力匹配才能接手。当前只支持尚未开展工作的任务和部分只读任务 | `TestExplicitDeviceHandoff`、`TestDeviceHandoffFencesLateCorrection` |
| 缺少支持安装的员工 | 在任务详情确认安装，登录与连接检查通过后重试原任务 | `TestMissingHarnessParksAndResumesOriginalTaskOnce` |

交接记录中的检查结果只说明交接前发生了什么。验收还要核对最终文件、命令、交付标准和未完成事项。同机切换沿用外层执行租约，清空上个员工的原生会话。跨设备转交会轮换执行尝试 ID，在同一事务中核对消息版本、执行者和任务配置。命令行参数、旧模型自述和隐藏路径不进入交接摘要。

若工作区已改动、仍有子任务、存在未处理附件或无法确认上次操作是否生效，跨设备交接会暂停。检查原工作区和外部系统的结果再决定如何继续。看到转交请求已发出时，仍需查看实际执行者和交付结果。

## 初始化与后台工作

首次进入时先选语言。对话每轮只发送当前输入，可以在确认前修改或移除建议。确认后才保存，最多再问一次。名字、偏好、常做的事和兴趣按私人记忆保存，给 Panda 取的名字写入设备资料。

联网探索仅使用公开话题及已共享的兴趣。当前实现把将兴趣的可见性改为共享视为可用于公开检索，私人兴趣不会进入选题。迁移到数据库 V106 时，缺少可追溯来源的旧活跃主题会归档并保留。来源授权被撤回时，新一轮采集前重新核查。模型的推测不能自行变成已验证知识。

从多个信源合并生成草稿时，检查每个贡献来源的授权。外部提交仍受操作权限约束。测试入口包括 `TestMergedDraftRechecksEverySource`、`TestCuriosityRevokedInterestAndRepeatedHypotheses` 和 `TestAskTurnsScopedPreemptsCuriosityBeforeAdmission`。

## 重跑验证

在仓库根目录按顺序执行。完整检查中的 Web 构建会生成浏览器测试读取的静态资源。

```sh
make gate-all
make site-check
```

浏览器检查使用 Chrome 和 Playwright CLI。测试为每种语言单独创建上下文，拦截 API 调用，覆盖连接失败重试、记忆确认、跳过、保存中断与进入同一个伙伴话题。模型响应、写入与连接均由测试数据提供。

```sh
npx --yes --package @playwright/cli playwright-cli -s=pa-check open about:blank --browser=chrome
npx --yes --package @playwright/cli playwright-cli -s=pa-check run-code --filename=tests/onboarding.browser.js
npx --yes --package @playwright/cli playwright-cli -s=pa-check close
```

真实切换测试需要 POSIX 环境、可运行的 dsh 和已登录的目标 CLI。每次会向目标模型发送一条只读短请求，可能产生用量。测试使用临时 dsh 配置触发指定供应商未注册的错误，同时验证实际启动顺序、错误种类和备用模型的回答。测试没有覆盖真实项目的长时间执行。

```sh
OPENPANDA_TEST_LIVE_NATIVE_SWITCH=1 OPENPANDA_TEST_SWITCH_TARGET=claude_code go test ./internal/commander -run '^TestLiveNativeHarnessSwitch$' -count=1 -v
OPENPANDA_TEST_LIVE_NATIVE_SWITCH=1 OPENPANDA_TEST_SWITCH_TARGET=codex go test ./internal/commander -run '^TestLiveNativeHarnessSwitch$' -count=1 -v
```

## 仍需单独验证

- 在两台物理设备上检查断连、租约过期和包含编辑中工作区的恢复。本机双节点测试使用实际 WebSocket 和模拟员工。
- 在全新系统验证能力卡创建、登录、安装后自动续跑的完整链路。当前自动安装范围为注册表支持的 npm 软件包，安装完成后仍可能需要用户登录。
- 用真实授权的多信源数据验证跨天准备效果、提醒频率和采纳率。自动验证公开知识、完整的外部连接器和长期学习质量仍需独立验收。
