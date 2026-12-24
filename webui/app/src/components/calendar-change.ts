// SPDX-License-Identifier: AGPL-3.0-or-later

/** Calendar state is read by several independent surfaces (notification
 *  dialog, quiet partner view and mobile circle). A mutation in one surface
 *  broadcasts this event so the others never keep a stale Undo action. */
export const CALENDAR_CHANGED_EVENT = 'openpanda:calendar-changed'

export function notifyCalendarChanged(): void {
  if (typeof window === 'undefined') return
  window.dispatchEvent(new Event(CALENDAR_CHANGED_EVENT))
}
