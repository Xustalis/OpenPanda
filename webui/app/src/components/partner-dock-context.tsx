// SPDX-License-Identifier: AGPL-3.0-or-later

import { useEffect, useState } from 'preact/hooks'
import { api, type AssistantPulse } from '../api/client'
import { useAliveRef, useAssistantChange } from '../hooks'
import { t } from '../i18n'
import { navigate } from '../nav'
import { Icon } from './icons'

/** Compact PersonalAgent live context card rendered inside Dock's start pane
 *  for the pinned primary_partner thread (leaving work threads focused on
 *  machine/worktree/git branch as designed). */
export function PartnerDockContext() {
  const [pulse, setPulse] = useState<AssistantPulse | null>(null)
  const aliveRef = useAliveRef()

  const load = () => {
    api.assistantPulse().then((p) => {
      if (aliveRef.current) setPulse(p)
    }).catch(() => {})
  }

  useEffect(() => {
    load()
  }, [])

  useAssistantChange(load)

  if (!pulse) return null
  const commitments = pulse.commitments ?? []
  const cards = pulse.cards ?? []
  const schedule = pulse.schedule ?? []
  const reminders = pulse.reminders ?? []
  const todos = pulse.todos ?? []
  const conflicts = pulse.preference_conflicts ?? []
  const intents = (pulse.intents ?? []).filter((it) => it.status === 'active' || it.status === 'advancing' || it.status === 'review_due')
  const colliderCount = (pulse.collider_proposals ?? []).filter((p) => p.status === 'pending' || p.status === 'pushed').length
  const subplanCount = pulse.subplans?.length ?? 0
  const proposalCount = intents.length + colliderCount + subplanCount
  const emotions = (pulse.innerlife ?? []).filter((em) => em.enabled && em.level >= 0.25)

  return (
    <section class="dock-facts partner-dock-ctx">
      <p class="dock-section-title">
        <Icon name="sparkles" size={14} />
        <span>{t('partner.dockTitle')}</span>
        {pulse.relationship_stage && (
          <span class="partner-dock-stage">{t(`autonomy.stage.${pulse.relationship_stage}`, pulse.relationship_stage)}</span>
        )}
      </p>

      {pulse.weekly_notice && (
        <p class="partner-dock-notice">{pulse.weekly_notice}</p>
      )}

      {emotions.length > 0 && (
        <div class="partner-dock-moods">
          {emotions.slice(0, 3).map((em) => (
            <span key={em.emotion} class="qp-pulse-chip is-mood">
              {t(`partner.emotion.${em.emotion}`, em.emotion)} · {Math.round(em.level * 100)}%
            </span>
          ))}
        </div>
      )}

      {conflicts.length > 0 && (
        <button type="button" class="partner-dock-row is-warn" onClick={() => navigate({ view: 'memory' })}>
          <Icon name="alert" size={13} />
          <span>{t('partner.pulseConflicts', { n: conflicts.length })}</span>
          <Icon name="chevron-right" size={12} />
        </button>
      )}

      {cards.length > 0 && (
        <button type="button" class="partner-dock-row" onClick={() => navigate({ view: 'inbox', tab: 'cards' })}>
          <Icon name="bell" size={13} />
          <span>{t('partner.pulseCards', { n: cards.length })}</span>
          <Icon name="chevron-right" size={12} />
        </button>
      )}

      {reminders.length > 0 && (
        <button type="button" class="partner-dock-row" onClick={() => navigate({ view: 'inbox' })}>
          <Icon name="clock" size={13} />
          <span>{t('partner.pulseReminders', { n: reminders.length })}</span>
          <Icon name="chevron-right" size={12} />
        </button>
      )}

      {todos.length > 0 && (
        <div class="partner-dock-group">
          <div class="partner-dock-group-head">
            <span>{t('nav.todos')}</span>
            <button type="button" class="intel-link" onClick={() => navigate({ view: 'control', tab: 'queue' })}>
              {todos.length}
            </button>
          </div>
          {todos.slice(0, 3).map((td) => (
            <div key={td.id} class="partner-dock-line">
              <span class="partner-dock-dot is-todo" />
              <span>{td.title}</span>
            </div>
          ))}
        </div>
      )}

      {commitments.length > 0 && (
        <div class="partner-dock-group">
          <div class="partner-dock-group-head">
            <span>{t('nav.commitments')}</span>
            <button type="button" class="intel-link" onClick={() => navigate({ view: 'inbox', tab: 'commitments' })}>
              {commitments.length}
            </button>
          </div>
          {commitments.slice(0, 3).map((c) => (
            <div key={c.commitment_id} class="partner-dock-line">
              <span class="partner-dock-dot" />
              <span>{c.summary}</span>
            </div>
          ))}
        </div>
      )}

      {proposalCount > 0 && (
        <div class="partner-dock-group">
          <div class="partner-dock-group-head">
            <span>{t('inbox.tabProposals')}</span>
            <button type="button" class="intel-link" onClick={() => navigate({ view: 'inbox', tab: 'proposals' })}>
              {proposalCount}
            </button>
          </div>
          {intents.slice(0, 2).map((it) => (
            <div key={it.id} class="partner-dock-line">
              <span class="partner-dock-dot is-intent" />
              <span>{it.title}</span>
            </div>
          ))}
        </div>
      )}

      {schedule.length > 0 && (
        <div class="partner-dock-group">
          <div class="partner-dock-group-head">
            <span>{t('partner.dockSchedule')}</span>
          </div>
          {schedule.slice(0, 3).map((sb, i) => (
            <div key={i} class="partner-dock-line">
              <span class="mono partner-dock-hour">{sb.start}</span>
              <span>{sb.title}</span>
            </div>
          ))}
        </div>
      )}
    </section>
  )
}
