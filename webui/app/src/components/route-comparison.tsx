// SPDX-License-Identifier: AGPL-3.0-or-later

import { useMemo } from 'preact/hooks'
import type { ScoredCandidate } from '../api/client'
import { t } from '../i18n'
import { buildRouteComparison } from './route-comparison'

/** Plain-language "Why this device?" card showing candidate comparison bars,
 *  top advantage chips, and online signal strength instead of raw floats. */
export function RouteComparison({
  candidates,
  chosenId,
  action,
}: {
  candidates?: ScoredCandidate[]
  chosenId?: string
  action?: string
}) {
  const model = useMemo(
    () => buildRouteComparison(candidates, chosenId, action),
    [candidates, chosenId, action],
  )

  return (
    <div class="rc-card" data-testid="route-comparison">
      <span class="rc-title">{t('viz.route.title')}</span>
      {model.kind === 'empty' && <p class="rc-empty">{t('viz.route.noCandidates')}</p>}
      {model.kind === 'single' && model.candidates.length === 0 && (
        <p class="rc-empty">{t('viz.route.singleDevice')}</p>
      )}
      {model.candidates.length > 0 && (
        <div class="rc-list">
          {model.candidates.map((c) => (
            <div key={c.nodeId} class={`rc-row${c.chosen ? ' is-chosen' : ''}`}>
              <div class="rc-row-head">
                <span class="rc-name" title={c.nodeId}>{c.name}</span>
                {c.chosen && <span class="rc-win">{t('viz.route.selected')}</span>}
                <span
                  class="rc-fresh"
                  aria-label={t('viz.route.signalAria', { bars: c.signalBars })}
                  title={c.ageParam !== undefined ? t(c.ageKey, { n: c.ageParam }) : t(c.ageKey)}
                >
                  <span class="rc-signal" aria-hidden="true">
                    {[1, 2, 3, 4].map((b) => (
                      <i key={b} class={b <= c.signalBars ? 'is-on' : undefined} />
                    ))}
                  </span>
                  <span>{c.ageParam !== undefined ? t(c.ageKey, { n: c.ageParam }) : t(c.ageKey)}</span>
                </span>
              </div>

              <div class="rc-bar-track" aria-hidden="true">
                {c.factors.map((f) => (
                  <span
                    key={f.key}
                    class={`rc-seg is-${f.key}`}
                    style={{ width: `${f.barPct.toFixed(1)}%` }}
                    title={t(f.labelKey)}
                  />
                ))}
              </div>

              {c.topFactors.length > 0 && (
                <div class="rc-chips">
                  {c.topFactors.map((f) => (
                    <span key={f.key} class="rc-chip">{t(f.labelKey)}</span>
                  ))}
                </div>
              )}
            </div>
          ))}
          {model.kind === 'single' && (
            <p class="rc-empty">{t('viz.route.singleDevice')}</p>
          )}
        </div>
      )}
    </div>
  )
}
