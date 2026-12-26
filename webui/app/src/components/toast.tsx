// SPDX-License-Identifier: AGPL-3.0-or-later

import { useEffect, useRef, useState } from 'preact/hooks'
import { t } from '../i18n'
import { Icon } from './icons'
import { onModalLayerChange } from './modal-layer'

// Global toast — the one place every view reports outcome feedback through
// (P1: "错误友好化 + 全局 toast"). Action errors and confirmations flow
// through here instead of each view improvising its own inline error
// paragraph, so feedback looks and behaves the same everywhere.

export type ToastKind = 'error' | 'success' | 'info' | 'memory'

interface ToastItem {
  id: number
  kind: ToastKind
  message: string
  leaving?: boolean
}

let nextId = 1
let push: ((item: ToastItem) => void) | null = null

/** Show a toast. Errors stay until dismissed (the user must know what broke);
 *  success/info auto-dismiss so they never linger as noise. */
export function toast(message: string, kind: ToastKind = 'info'): void {
  push?.({ id: nextId++, kind, message })
}

/** Show an error from an unknown catch — unwraps Error, caps length. */
export function toastError(e: unknown): void {
  const msg = e instanceof Error ? e.message : String(e)
  toast(msg.length > 300 ? msg.slice(0, 300) + '…' : msg, 'error')
}

/** Mount once in the app shell. */
export function ToastHost({ placement = 'bottom-right' }: { placement?: 'bottom-right' | 'top-center' }) {
  const [items, setItems] = useState<ToastItem[]>([])
  const hostRef = useRef<HTMLDivElement>(null)
  const homeRef = useRef<HTMLDivElement>(null)

  function dismiss(id: number) {
    if (window.matchMedia('(prefers-reduced-motion: reduce)').matches) {
      setItems(cur => cur.filter(item => item.id !== id))
    } else {
      setItems(cur => cur.map(item => item.id === id ? { ...item, leaving: true } : item))
    }
  }

  // Settings is a modal <dialog>, which lives in the browser's top layer —
  // above every z-index, so a fixed host with z-index: 120 paints underneath
  // it and an error raised from inside Settings is invisible. The host is a
  // manual popover so it can join that layer, and every new toast re-shows it:
  // the most recently shown popover sits above a dialog opened earlier.
  const raise = () => {
    const el = hostRef.current
    if (!el) return
    try {
      if (el.matches(':popover-open')) el.hidePopover()
      el.showPopover()
    } catch {
      /* older engines: keep the plain fixed layer */
    }
  }

  // Being in the top layer is not enough. `showModal()` also makes the rest of
  // the document inert, and inertness follows the DOM tree, not the layer: a
  // toast raised from inside Settings painted on top of the sheet and then
  // swallowed every click, so its ✕ did nothing and only a reload cleared it
  // (2026-11-19). The host therefore moves itself into the topmost modal
  // dialog for as long as one is open — inside that subtree it is live — and
  // moves back to its own slot in the shell when the last one closes.
  useEffect(() => {
    const home = homeRef.current
    if (!home) return
    return onModalLayerChange((layer) => {
      const el = hostRef.current
      if (!el) return
      const target = layer ?? home
      if (el.parentElement === target) return
      // Moving a shown popover re-inserts it, and re-insertion drops the
      // popover state: a toast that is still up has to be shown again.
      const wasOpen = el.matches(':popover-open')
      if (wasOpen) el.hidePopover()
      target.appendChild(el)
      if (wasOpen) raise()
    })
  }, [])

  useEffect(() => {
    push = (item) => {
      setItems((cur) => item.kind === 'memory'
        ? [...cur.filter(t => t.kind !== 'memory'), item]
        : [...cur, item])
      raise()
      if (item.kind !== 'error') {
        setTimeout(() => dismiss(item.id), 3500)
      }
    }
    return () => {
      push = null
    }
  }, [])

  return (
    // A dedicated slot of exactly one child: the host leaves this node while a
    // modal is up, and Preact must not read the moved node's position as a
    // place to insert a sibling. `display: contents` keeps the shell's grid
    // untouched.
    <div ref={homeRef} class="toast-home">
      <div
        ref={hostRef}
        {...{ popover: 'manual' }}
        class={`toast-host toast-host-${placement}`}
        role="status"
        aria-live="polite"
      >
        {items.map((item) => (
          <div key={item.id} class={`toast toast-${item.kind}${item.leaving ? ' leaving' : ''}`}
            onAnimationEnd={e => {
              if (e.animationName === 'toast-out') setItems(cur => cur.filter(i => i.id !== item.id))
            }}>
            {item.kind === 'memory' && <Icon name="lightbulb" size={19} class="memory-bulb" />}
            <span class="toast-msg">{item.message}</span>
            {item.kind === 'error' && (
              <button
                class="toast-close"
                aria-label={t('common.close')}
                onClick={() => dismiss(item.id)}
              >
                ×
              </button>
            )}
          </div>
        ))}
      </div>
    </div>
  )
}
