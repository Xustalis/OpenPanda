// SPDX-License-Identifier: AGPL-3.0-or-later

export type PersonaDim =
  | 'directness'
  | 'warmth'
  | 'humor'
  | 'taste_strictness'
  | 'proactive_freq'

export interface TurnContext {
  userText: string
  replyText: string
  toolNames?: string[]
  isError?: boolean
}

export interface AskState {
  repliesSinceAsk: number
  lastAskedAt: number
  /** Per-dimension timestamp of when the user marked it "just right". */
  settledAt: Partial<Record<PersonaDim, number>>
  /** Dimensions already asked in the current rotation order. */
  askedCount: number
}

const MIN_REPLY_CHARS = 28
const MIN_REPLIES_BETWEEN = 4
const GLOBAL_COOLDOWN_MS = 12 * 3600 * 1000
const SETTLED_COOLDOWN_MS = 14 * 24 * 3600 * 1000

const PROACTIVE_TOOLS = new Set(['assistant_manage', 'intent_manage', 'reminder_set', 'commitment_manage'])
const CRITIQUE_CUE = /建议|方案|对比|评审|设计|架构|取舍|好不好|哪个更好|怎么选|优化|缺点|问题|review|compare|tradeoff|design|option|recommend|critique/i
const CASUAL_CUE = /哈哈|笑死|累|开心|心情|聊聊|早安|晚安|周末|吃饭|咖啡|猫|狗|电影|游戏|lol|haha|tired|happy|chat|weekend|coffee/i

/** Pick the single personality dimension most relevant to what just happened in
 *  this turn, or null if the turn does not warrant a check-in. */
export function selectContextDim(ctx: TurnContext): PersonaDim | null {
  if (ctx.isError) return null
  const reply = ctx.replyText.trim()
  if (reply.length < MIN_REPLY_CHARS) return null

  const tools = ctx.toolNames ?? []
  if (tools.some((name) => PROACTIVE_TOOLS.has(name))) {
    return 'proactive_freq'
  }
  if (tools.includes('decision_evaluate') || CRITIQUE_CUE.test(ctx.userText)) {
    return 'taste_strictness'
  }
  if (CASUAL_CUE.test(ctx.userText)) {
    return ctx.userText.length % 2 === 0 ? 'warmth' : 'humor'
  }
  if (reply.length >= 260 || reply.includes('\n- ') || reply.includes('\n1.')) {
    return 'directness'
  }
  return 'warmth'
}

/** Decide whether to show a quiet one-line check-in after this finished turn.
 *  Returns the chosen dimension (respecting cooldowns and settled preferences)
 *  plus the updated persisted state. */
export function decidePersonaAsk(
  ctx: TurnContext,
  state: AskState,
  now: number,
): { dim: PersonaDim | null; nextState: AskState } {
  const candidate = selectContextDim(ctx)
  if (!candidate) {
    return { dim: null, nextState: state }
  }

  const repliesSinceAsk = state.repliesSinceAsk + 1
  const nextBase: AskState = { ...state, repliesSinceAsk }

  if (repliesSinceAsk < MIN_REPLIES_BETWEEN) {
    return { dim: null, nextState: nextBase }
  }
  if (state.lastAskedAt > 0 && now - state.lastAskedAt < GLOBAL_COOLDOWN_MS) {
    return { dim: null, nextState: nextBase }
  }

  // If the contextually chosen dimension was recently marked "just right", skip
  // asking rather than falling back to an unrelated question.
  const settled = state.settledAt[candidate] ?? 0
  if (settled > 0 && now - settled < SETTLED_COOLDOWN_MS) {
    return { dim: null, nextState: nextBase }
  }

  return {
    dim: candidate,
    nextState: {
      ...state,
      repliesSinceAsk: 0,
      lastAskedAt: now,
      askedCount: state.askedCount + 1,
    },
  }
}
