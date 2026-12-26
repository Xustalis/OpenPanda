// SPDX-License-Identifier: AGPL-3.0-or-later

import type { ProactiveDiagnosticsResponse } from '../api/client'
import { locale, t } from '../i18n'
import { explorationSummary } from './proactive-inbox.ts'

export function Exploration({ diag }: { diag: ProactiveDiagnosticsResponse | null }) {
  const snapshot = diag?.diagnostics.exploration
  if (!snapshot) return <p class="dim">{t('inbox.statusUnknown')}</p>
  const { topics, background } = snapshot
  const { observed, status } = explorationSummary(snapshot, diag?.delivery?.runner_active)
  const number = new Intl.NumberFormat(locale())
  return (
    <section class="card memory-card exploration">
      <header class="memory-card-head">
        <span class="memory-card-name">{t('inbox.observations', { n: observed, total: topics.length })}</span>
        <span class="dim">{t('inbox.explore.' + status)}</span>
      </header>
      <div class="explore-content">
        <p class="dim">{t('inbox.explorePrivacy')}</p>
        <ol class="explore-path">
          {topics.map((item) => (
            <li key={item.topic} class={item.observation ? 'observed' : ''}>
              <div class="explore-meta">
                <span>{t(item.interest ? 'inbox.sharedInterest' : 'inbox.publicTopic')}</span>
                {!!item.visited && <time dateTime={new Date(item.visited * 1000).toISOString()}>
                  {new Date(item.visited * 1000).toLocaleString(locale(), { dateStyle: 'medium', timeStyle: 'short' })}
                </time>}
              </div>
              <h3>{item.topic}</h3>
              {item.observation ? (
                <details>
                  <summary>{t('inbox.unverified')}</summary>
                  <blockquote>{item.observation}</blockquote>
                  {item.hypothesis && <p><strong>{t('inbox.hypothesis')}</strong> {item.hypothesis}</p>}
                </details>
              ) : <span class="dim">{t('inbox.noObservation')}</span>}
            </li>
          ))}
        </ol>
        {background && (
          <div class="explore-budget">
            <label for="explore-tokens">{t('inbox.backgroundUsage')}</label>
            <span>{number.format(background.used)} / {number.format(background.limit)} tokens</span>
            {background.limit > 0 && <progress id="explore-tokens" value={Math.min(background.used, background.limit)} max={background.limit} />}
          </div>
        )}
      </div>
    </section>
  )
}
