// SPDX-License-Identifier: AGPL-3.0-or-later

import { describe, it } from 'node:test'
import assert from 'node:assert/strict'
import { decidePersonaAsk, selectContextDim, type AskState } from './persona-ask-logic.ts'

const emptyState = (): AskState => ({
  repliesSinceAsk: 3,
  lastAskedAt: 0,
  settledAt: {},
  askedCount: 0,
})

describe('contextual persona Q&A selection', () => {
  it('picks dimension matching the actual turn context', () => {
    assert.equal(
      selectContextDim({ userText: '帮我看下今天安排', replyText: '今天上午九点到十一点是深度专注工作块，下午五点留了一小时人情缓冲时间。', toolNames: ['assistant_manage'] }),
      'proactive_freq',
    )
    assert.equal(
      selectContextDim({ userText: '帮我对比一下这两个架构方案哪个更好', replyText: '方案 A 结构更简单，适合短期快速验证；方案 B 扩展性更好，适合长期演进。' }),
      'taste_strictness',
    )
    assert.equal(
      selectContextDim({ userText: '解释一下 TCP 拥塞控制', replyText: 'TCP 拥塞控制通过慢启动、拥塞避免、快重传和快恢复四个阶段动态调节发送窗口。'.repeat(8) }),
      'directness',
    )
    assert.equal(
      selectContextDim({ userText: '好', replyText: '收到。' }),
      null,
    )
    assert.equal(
      selectContextDim({ userText: '帮我分析方案', replyText: 'x'.repeat(200), isError: true }),
      null,
    )
  })

  it('respects reply spacing, cooldown, and settled dimensions', () => {
    const now = 1_700_000_000_000
    const ctx = { userText: '帮我评审这个设计方案', replyText: '这个设计有三个明显问题：第一是入口冗余，第二是状态分裂，第三是缺少撤销路径。' }

    // 4th substantive reply triggers a check-in.
    const r1 = decidePersonaAsk(ctx, emptyState(), now)
    assert.equal(r1.dim, 'taste_strictness')
    assert.equal(r1.nextState.repliesSinceAsk, 0)

    // Immediately after, cooldown blocks asking again.
    const r2 = decidePersonaAsk(ctx, { ...r1.nextState, repliesSinceAsk: 5 }, now + 1000)
    assert.equal(r2.dim, null)

    // After 14 hours, if user previously marked taste_strictness "just right", do not re-ask it.
    const settledState: AskState = {
      ...r1.nextState,
      repliesSinceAsk: 5,
      settledAt: { taste_strictness: now },
    }
    const r3 = decidePersonaAsk(ctx, settledState, now + 14 * 3600 * 1000)
    assert.equal(r3.dim, null)
  })
})
