// SPDX-License-Identifier: AGPL-3.0-or-later

import { t } from '../i18n'
import type { ProactiveSilenceReason } from '../api/client'

/** Translate one backend silence reason. Every code the server emits has a
 *  matching `autonomy.reason.<code>` key in all five dictionaries. */
export function silenceReasonText(reason: ProactiveSilenceReason): string {
  const params: Record<string, string | number> = {}
  for (const [key, value] of Object.entries(reason.params ?? {})) {
    if (typeof value === 'string' || typeof value === 'number') params[key] = value
  }
  return t(`autonomy.reason.${reason.code}`, params)
}
