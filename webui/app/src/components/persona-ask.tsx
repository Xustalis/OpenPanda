// SPDX-License-Identifier: AGPL-3.0-or-later

import { useEffect, useState } from 'preact/hooks'
import { api, type AssistantPersonalitySliders } from '../api/client'
import { t } from '../i18n'
import { decidePersonaAsk, type AskState, type PersonaDim } from './persona-ask-logic'

/** Personality is learned through occasional, context-matched conversation
 *  questions — never by forcing the user to tweak numeric sliders. After a
 *  substantive finished reply, this whispers one plain question with three
 *  natural answers; clicking adjusts the stored style gently and disappears. */

const STATE_KEY = 'openpanda.persona.state.v2'
const STEP = 10

function loadState(): AskState {
  try {
    const raw = localStorage.getItem(STATE_KEY)
    if (raw) {
      const parsed = JSON.parse(raw) as Partial<AskState>
      return {
        repliesSinceAsk: Number(parsed.repliesSinceAsk) || 0,
        lastAskedAt: Number(parsed.lastAskedAt) || 0,
        settledAt: parsed.settledAt && typeof parsed.settledAt === 'object' ? parsed.settledAt : {},
        askedCount: Number(parsed.askedCount) || 0,
      }
    }
  } catch {
    // private mode or corrupt storage
  }
  return { repliesSinceAsk: 0, lastAskedAt: 0, settledAt: {}, askedCount: 0 }
}

function saveState(next: AskState) {
  try {
    localStorage.setItem(STATE_KEY, JSON.stringify(next))
  } catch {
    // private mode
  }
}

export function PersonaAsk(props: {
  replyKey: string
  userText: string
  replyText: string
  toolNames?: string[]
  isError?: boolean
}) {
  const [dim, setDim] = useState<PersonaDim | null>(null)
  const [thanks, setThanks] = useState<string | null>(null)

  useEffect(() => {
    setThanks(null)
    const { dim: chosen, nextState } = decidePersonaAsk(
      {
        userText: props.userText,
        replyText: props.replyText,
        toolNames: props.toolNames,
        isError: props.isError,
      },
      loadState(),
      Date.now(),
    )
    saveState(nextState)
    setDim(chosen)
  }, [props.replyKey])

  if (thanks) return <div class="persona-ask is-thanks" role="status">{thanks}</div>
  if (!dim) return null

  async function answer(delta: number) {
    const d = dim
    setDim(null)
    if (!d) return
    if (delta === 0) {
      const st = loadState()
      st.settledAt = { ...st.settledAt, [d]: Date.now() }
      saveState(st)
      setThanks(t('persona.thanksKeep'))
    } else {
      try {
        const cur = (await api.assistantPersonality()).personality
        const next: AssistantPersonalitySliders = {
          ...cur,
          [d]: Math.max(0, Math.min(100, cur[d] + delta)),
        }
        await api.assistantSavePersonality(next)
      } catch {
        // Learning is best-effort; never interrupt the conversation.
      }
      setThanks(t('persona.thanks'))
    }
    window.setTimeout(() => setThanks(null), 2600)
  }

  return (
    <div class="persona-ask" role="group" aria-label={t(`persona.${dim}.q`)}>
      <span class="persona-q">{t(`persona.${dim}.q`)}</span>
      <div class="persona-chips">
        <button type="button" class="persona-chip" onClick={() => answer(-STEP)}>{t(`persona.${dim}.less`)}</button>
        <button type="button" class="persona-chip" onClick={() => answer(0)}>{t(`persona.${dim}.ok`)}</button>
        <button type="button" class="persona-chip" onClick={() => answer(STEP)}>{t(`persona.${dim}.more`)}</button>
        <button type="button" class="persona-skip" aria-label={t('persona.skip')} onClick={() => setDim(null)}>×</button>
      </div>
    </div>
  )
}
