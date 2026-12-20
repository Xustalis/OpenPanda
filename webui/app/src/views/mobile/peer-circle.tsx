// SPDX-License-Identifier: AGPL-3.0-or-later

import { useCallback, useEffect, useMemo, useRef, useState } from 'preact/hooks'
import {
  api,
  type AssistantJournalResponse,
  type AssistantMemoryFact,
  type AssistantMindResponse,
  type AssistantPeerCircleResponse,
  type CalendarEventItem,
  type CalendarUndoToken,
  type PeerCircleGroup,
  type PeerCircleGroupMessage,
} from '../../api/client'
import { PandaMark } from '../../brand/panda'
import { CALENDAR_CHANGED_EVENT, notifyCalendarChanged } from '../../components/calendar-change'
import { Icon } from '../../components/icons'
import { toast, toastError } from '../../components/toast'
import { VoiceInput } from '../../components/voice-input'
import { busSubscribeChange, useLocaleRerender } from '../../hooks'
import { t } from '../../i18n'
import { formatPeerCardSummary } from './peer-circle'

/** Cross-device Panda Peer Circle view (desktop two-pane + mobile strip):
 *  - peer/group switcher with live presence & pending privacy share reviews
 *  - selected partner quiet card plus the next high-priority reminder
 *  - persistent multi-Panda group transcript with voice-first composer
 *  - single-hop peer_notes for one-to-one updates (private memories never leave) */
export function MobilePeerCircleView() {
  useLocaleRerender()
  const [data, setData] = useState<AssistantPeerCircleResponse | null>(null)
  const [loading, setLoading] = useState(true)
  const [selfNodeId, setSelfNodeId] = useState('')
  const [loadError, setLoadError] = useState('')
  const [selection, setSelection] = useState('')
  const [creatingGroup, setCreatingGroup] = useState(false)
  const [noteText, setNoteText] = useState('')
  const [groupText, setGroupText] = useState('')
  const [sendingNote, setSendingNote] = useState(false)
  const [sendingGroup, setSendingGroup] = useState(false)
  const [changing, setChanging] = useState(false)
  const [nextEvent, setNextEvent] = useState<CalendarEventItem | null>(null)
  const [undoTokens, setUndoTokens] = useState<CalendarUndoToken[]>([])
  const [shares, setShares] = useState<Awaited<ReturnType<typeof api.pendingShares>>>([])
  const [reviewing, setReviewing] = useState(false)
  const [journal, setJournal] = useState<AssistantJournalResponse | null>(null)
  const [mind, setMind] = useState<AssistantMindResponse | null>(null)
  const [shareFacts, setShareFacts] = useState<AssistantMemoryFact[]>([])
  const [selectedFactId, setSelectedFactId] = useState('')
  const [proposing, setProposing] = useState(false)
  const aliveRef = useRef(true)
  const genRef = useRef(0)

  const refresh = useCallback(() => {
    const gen = ++genRef.current
    void Promise.allSettled([
      api.pendingShares(),
      api.assistantPeerCircle(),
      api.assistantCalendar(),
      api.assistantJournal(),
      api.assistantMind(),
      api.self(),
      api.assistantMemoryFacts(),
    ]).then(([shareResult, circleResult, calendarResult, journalResult, mindResult, selfResult, factsResult]) => {
      if (!aliveRef.current || gen !== genRef.current) return
      const localId = selfResult.status === 'fulfilled' ? (selfResult.value.node_id ?? '') : ''
      if (localId) setSelfNodeId(localId)
      if (journalResult.status === 'fulfilled') setJournal(journalResult.value)
      if (mindResult.status === 'fulfilled') setMind(mindResult.value)
      if (factsResult.status === 'fulfilled') {
        const publicFacts = (factsResult.value.facts ?? []).filter((f) => f.visibility !== 'private')
        setShareFacts(publicFacts)
        setSelectedFactId((cur) => publicFacts.some((f) => f.fact_id === cur) ? cur : (publicFacts[0]?.fact_id ?? ''))
      }
      setShares(shareResult.status === 'fulfilled' ? shareResult.value : [])
      if (circleResult.status === 'fulfilled') {
        setLoadError('')
        const res = circleResult.value
        setData(res)
        setSelection((current) => {
          const validPeer = res.peers?.some((peer) => `peer:${peer.node_id}` === current)
          const validGroup = res.groups?.some((group) => `group:${group.group_id}` === current)
          if (current && (validPeer || validGroup)) return current
          const selfId = localId || ''
          const hasIsSelf = Boolean(res.peers?.some((peer) => peer.is_self === true))
          const remote = res.peers?.find((peer) =>
            hasIsSelf ? peer.is_self !== true : selfId !== '' && peer.node_id !== selfId,
          )
          return remote ? `peer:${remote.node_id}` : res.peers?.[0] ? `peer:${res.peers[0].node_id}` : res.groups?.[0] ? `group:${res.groups[0].group_id}` : ''
        })
      } else {
        setLoadError(circleResult.reason instanceof Error ? circleResult.reason.message : String(circleResult.reason))
      }
      if (calendarResult.status === 'fulfilled') {
        const events = [...(calendarResult.value.events ?? [])].sort((a, b) => a.start_at.localeCompare(b.start_at))
        const nowMs = Date.now()
        setNextEvent(events.find((event) => event.status === 'active' && Date.parse(event.start_at) > nowMs && (event.node_kind === 'event' || event.node_kind === 'reminder')) ?? null)
        setUndoTokens(calendarResult.value.undo_tokens ?? [])
      }
      setLoading(false)
    })
  }, [])

  useEffect(() => {
    aliveRef.current = true
    refresh()
    window.addEventListener(CALENDAR_CHANGED_EVENT, refresh)
    let lastAsst: string | undefined
    const stop = busSubscribeChange((ev) => {
      if (ev.kinds.includes('reconnect')) {
        lastAsst = ev.assistantFP
        refresh()
        return
      }
      if (lastAsst === undefined) {
        lastAsst = ev.assistantFP
        return
      }
      if (ev.assistantFP !== lastAsst) {
        lastAsst = ev.assistantFP
        refresh()
      }
    })
    return () => {
      aliveRef.current = false
      window.removeEventListener(CALENDAR_CHANGED_EVENT, refresh)
      stop()
    }
  }, [refresh])

  const peers = data?.peers ?? []
  const groups = data?.groups ?? []
  const activePeer = selection.startsWith('peer:')
    ? peers.find((peer) => peer.node_id === selection.slice(5)) ?? null
    : null
  const activeGroup = selection.startsWith('group:')
    ? groups.find((group) => group.group_id === selection.slice(6)) ?? null
    : null
  const groupMessages = useMemo(
    () => (data?.group_messages ?? []).filter((message) => message.group_id === activeGroup?.group_id),
    [data?.group_messages, activeGroup?.group_id],
  )
  const isSelfPeer = Boolean(
    activePeer && (activePeer.is_self ?? (selfNodeId !== '' && activePeer.node_id === selfNodeId)),
  )
  const recipients = activePeer && !isSelfPeer ? [activePeer] : []
  const nextUndo = nextEvent ? undoTokens.find((token) => token.bundle_id === nextEvent.bundle_id) : undefined
  const latestJournal = journal?.daily && journal.daily.length > 0 ? journal.daily[0] : undefined

  async function review(share: typeof shares[number], approve: boolean) {
    if (reviewing) return
    setReviewing(true)
    try {
      const result = await api.reviewShare(share.persuasion_id, share.digest, approve)
      if (result.sent) toast(t('partner.sent'), 'success')
    } catch (error) {
      toastError(error)
    } finally {
      setReviewing(false)
      refresh()
    }
  }

  async function startGroup() {
    if (peers.length < 2 || creatingGroup) return
    setCreatingGroup(true)
    try {
      const res = await api.assistantCreatePeerGroup({
        title: t('partner.circleTitle'),
        peer_ids: peers.map((peer) => peer.node_id),
      })
      setSelection(`group:${res.group_id}`)
      if (res.pending_peers.length > 0) toast(t('partner.unsent'), 'info')
      else toast(t('partner.created'), 'success')
      refresh()
    } catch (err) {
      toastError(err)
    } finally {
      setCreatingGroup(false)
    }
  }

  async function sendNote(e: Event) {
    e.preventDefault()
    const summary = noteText.trim()
    if (!summary || sendingNote || recipients.length === 0) return
    setSendingNote(true)
    try {
      const results = await Promise.allSettled(recipients.map((peer) =>
        api.assistantSendPeerNote({ summary, importance: 3, to_peer_id: peer.node_id })))
      const sent = results.filter((result) => result.status === 'fulfilled' && (result.value.sent_peers === 1 || result.value.queued)).length
      if (sent === recipients.length) {
        setNoteText('')
        toast(t('partner.sent'), 'success')
      } else toast(t('partner.unsent'), 'error')
      refresh()
    } catch (err) {
      toastError(err)
    } finally {
      setSendingNote(false)
    }
  }

  async function sendGroupMessage(e: Event) {
    e.preventDefault()
    const text = groupText.trim()
    if (!text || !activeGroup || sendingGroup) return
    setSendingGroup(true)
    try {
      const res = await api.assistantSendPeerGroupMessage({ group_id: activeGroup.group_id, text })
      setGroupText('')
      if (res.pending_peers.length > 0) toast(t('partner.unsent'), 'info')
      else toast(t('partner.sent'), 'success')
      refresh()
    } catch (err) {
      toastError(err)
    } finally {
      setSendingGroup(false)
    }
  }

  async function mutateReminder(action: 'reschedule' | 'cancel', deltaSeconds?: number) {
    if (!nextEvent || changing) return
    setChanging(true)
    try {
      // Omit event_id so rescheduling shifts the whole causal bundle (including
      // reminder rows, which reject single-event moves with HTTP 400).
      const res = await api.assistantMutateBundle(nextEvent.bundle_id, action, deltaSeconds, undefined, nextEvent.delivery_key)
      notifyCalendarChanged()
      if (res.receipt.conflicts?.length) toast(t('partner.blockedConflict'), 'info')
      else toast(t('partner.bundleUndoHint'), 'success')
      refresh()
    } catch (err) {
      toastError(err)
    } finally {
      setChanging(false)
    }
  }

  async function proposeShare(peerId: string, peerName?: string) {
    if (!selectedFactId || proposing) return
    setProposing(true)
    try {
      await api.assistantPersuadePropose({ entry_id: selectedFactId, peer_id: peerId, peer_name: peerName })
      if (!aliveRef.current) return
      toast(t('partner.shareMemoryProposed'), 'success')
      refresh()
    } catch (err) {
      if (aliveRef.current) toastError(err)
    } finally {
      if (aliveRef.current) setProposing(false)
    }
  }

  async function undoReminder(token: CalendarUndoToken) {
    if (changing) return
    setChanging(true)
    try {
      await api.assistantUndoBundle(token.undo_id)
      notifyCalendarChanged()
      toast(t('inbox.saved'), 'success')
      refresh()
    } catch (err) {
      toastError(err)
    } finally {
      setChanging(false)
    }
  }

  return (
    <section class="pc-page">
      <header class="pc-head">
        <div>
          <div class="pc-head-title">
            <PandaMark size={24} />
            <h1>{t('partner.circleTitle')}</h1>
          </div>
          <p class="pc-head-sub">{t('partner.devices')}</p>
        </div>
        <button type="button" class="btn small primary" disabled={creatingGroup || peers.length < 2} onClick={() => void startGroup()}>
          <Icon name="users" size={14} />
          <span>{creatingGroup ? t('partner.creating') : t('partner.circleGroup')}</span>
        </button>
      </header>

      {loadError && (
        <div role="alert" class="rb-conflict">
          <span class="rb-conflict-body">
            <Icon name="alert" size={14} />
            <span>{loadError}</span>
          </span>
          <button type="button" class="btn small" onClick={refresh}>{t('common.retry')}</button>
        </div>
      )}

      {(latestJournal || mind) && (
        <article class="pc-peer-card pc-local-feed">
          <div class="pc-card-title">
            <Icon name="sparkles" size={15} />
            <span>{t('partner.localFeedTitle')}</span>
          </div>
          {mind && (
            <p class="dim pc-local-meta">
              {t('partner.localStage', {
                stage: t(`autonomy.stage.${mind.mind.stage}`, mind.mind.stage),
                turns: mind.mind.turn_count,
              })}
            </p>
          )}
          {mind?.mind.worldview && mind.mind.worldview.length > 0 && (
            <div class="pc-local-block">
              <span class="pc-privacy-pill">{t('partner.localWorldview')}</span>
              <p class="pc-peer-bio">{mind.mind.worldview.slice(0, 2).join(t('partner.listSep'))}</p>
            </div>
          )}
          {latestJournal && (
            <div class="pc-local-block">
              <span class="pc-privacy-pill">{t('partner.localJournal')} · {latestJournal.period_key}</span>
              <p class="pc-peer-bio">{latestJournal.content.slice(0, 260)}</p>
            </div>
          )}
        </article>
      )}

      {shares.map((share) => (
        <details key={share.persuasion_id || share.digest} class="pc-peer-card">
          <summary>{t('partner.preview')} · <bdi>{share.peer_id}</bdi></summary>
          <p dir="auto" class="pc-share-text">{share.proposed_summary}</p>
          <button type="button" class="btn small primary" disabled={reviewing} onClick={() => void review(share, true)}>{t('partner.approve')}</button>
          <button type="button" class="btn small" disabled={reviewing} onClick={() => void review(share, false)}>{t('common.cancel')}</button>
        </details>
      ))}

      {loading && !data && !loadError && (
        <p class="dim">{t('common.loading')}</p>
      )}

      {!loading && !loadError && peers.length === 0 && groups.length === 0 && (
        <article class="pc-card">
          <div class="pc-card-body">
            <p class="dim">{t('partner.circleEmpty')}</p>
          </div>
        </article>
      )}

      {(peers.length > 0 || groups.length > 0) && (
        <div class="pc-strip" role="tablist" aria-label={t('partner.circleTitle')}>
          {peers.map((peer) => {
            const card = formatPeerCardSummary(peer)
            const key = `peer:${peer.node_id}`
            return (
              <button key={key} type="button" role="tab" aria-selected={selection === key} class={`pc-pill${selection === key ? ' on' : ''}`} onClick={() => setSelection(key)}>
                <span class={`pc-dot${peer.online ? ' online' : ''}`} aria-hidden="true" />
                <span>{card.name}</span>
              </button>
            )
          })}
          {groups.map((group) => {
            const key = `group:${group.group_id}`
            return (
              <button key={key} type="button" role="tab" aria-selected={selection === key} class={`pc-pill group${selection === key ? ' on' : ''}`} onClick={() => setSelection(key)}>
                <Icon name="users" size={12} />
                <span>{group.title}</span>
              </button>
            )
          })}
        </div>
      )}

      {activeGroup ? (
        <GroupChat
          group={activeGroup}
          messages={groupMessages}
          text={groupText}
          sending={sendingGroup}
          onText={setGroupText}
          onSend={sendGroupMessage}
        />
      ) : activePeer ? (
        <>
          <article class="pc-card">
            {(() => {
              const card = formatPeerCardSummary(activePeer)
              return (
                <>
                  <header class="pc-card-head">
                    <div class="pc-card-title"><Icon name="devices" size={15} /><span>{card.name}</span></div>
                    <span class="dim">{card.status}</span>
                  </header>
                  <div class="pc-card-body"><p class="pc-peer-bio">{card.bio}</p></div>
                </>
              )
            })()}
          </article>

          <article class="pc-card pc-reminder">
            <header class="pc-card-head">
              <div class="pc-card-title"><Icon name="clock" size={15} /><span>{nextEvent?.title ?? t('partner.quietLine')}</span></div>
              {nextEvent?.start_at && <span class="dim">{new Date(nextEvent.start_at).toLocaleString()}</span>}
            </header>
            {nextEvent && (
              <div class="pc-card-body">
                <div class="pc-reminder-actions">
                  <button type="button" class="btn small primary" disabled={changing} onClick={() => void mutateReminder('reschedule', 3600)}>{t('partner.hour')}</button>
                  <button type="button" class="btn small" disabled={changing} onClick={() => void mutateReminder('reschedule', 86400)}>{t('partner.day')}</button>
                  <button type="button" class="btn small" disabled={changing} onClick={() => void mutateReminder('cancel')}>{t('partner.bundleCancel')}</button>
                  {nextUndo && <button type="button" class="btn small" disabled={changing} onClick={() => void undoReminder(nextUndo)}>{t('partner.bundleUndo')}</button>}
                </div>
                <small class="dim">{t('partner.keepDrafts')} · {t('partner.bundleUndoHint')}</small>
              </div>
            )}
          </article>

          <article class="pc-card">
            <header class="pc-card-head">
              <div class="pc-card-title"><Icon name="message" size={15} /><span>{t('partner.circleNotes')}</span></div>
              <span class="pc-privacy-pill"><Icon name="shield" size={12} /><span>{t('partner.oneHop')}</span></span>
            </header>
            <div class="pc-card-body">
              {isSelfPeer ? (
                <div class="pc-solo-hint">
                  <p class="pc-peer-bio">{t('nodes.pair.hint')}</p>
                  <a href="#/workspace" class="btn small">
                    <Icon name="devices" size={13} />
                    <span>{t('nav.workspace')}</span>
                  </a>
                </div>
              ) : (
                <>
                  <div class="dim">{recipients.map((peer) => peer.display_name || peer.node_id).join(' · ')}</div>
                  <form class="pc-compose" onSubmit={sendNote}>
                    <input type="text" class="input" placeholder={t('partner.compose')} disabled={sendingNote} value={noteText} onInput={(e) => setNoteText((e.currentTarget as HTMLInputElement).value)} />
                    <VoiceInput disabled={sendingNote} onText={(text) => setNoteText((current) => `${current}${current && !current.endsWith(' ') ? ' ' : ''}${text}`)} />
                    <button type="submit" class="btn small primary" disabled={sendingNote || !noteText.trim()}>
                      <Icon name="send" size={13} />
                      <span>{sendingNote ? t('partner.sending') : t('partner.share')}</span>
                    </button>
                  </form>
                  {shareFacts.length > 0 && activePeer && (
                    <div class="pc-compose">
                      <select
                        class="input"
                        value={selectedFactId}
                        disabled={proposing}
                        aria-label={t('partner.shareMemoryPick')}
                        onChange={(e) => setSelectedFactId((e.currentTarget as HTMLSelectElement).value)}
                      >
                        {shareFacts.map((fact) => (
                          <option key={fact.fact_id} value={fact.fact_id}>
                            {fact.content.slice(0, 64)}
                          </option>
                        ))}
                      </select>
                      <button
                        type="button"
                        class="btn small"
                        disabled={proposing || !selectedFactId}
                        onClick={() => void proposeShare(activePeer.node_id, activePeer.display_name)}
                      >
                        <Icon name="shield" size={13} />
                        <span>{t('partner.shareMemoryPropose')}</span>
                      </button>
                    </div>
                  )}
                </>
              )}
              {(data?.notes ?? []).length === 0 ? (
                !isSelfPeer && <p class="pc-peer-bio">{t('partner.quietLine')}</p>
              ) : (
                <div class="pc-notes">
                  {(data?.notes ?? []).map((note) => (
                    <div key={note.note_id} class="pc-note-row">
                      <div class="pc-note-meta"><span>{note.from_name || note.from_peer_id}</span></div>
                      <div class="pc-note-text">{note.summary}</div>
                    </div>
                  ))}
                </div>
              )}
            </div>
          </article>
        </>
      ) : null}
    </section>
  )
}

function GroupChat(props: {
  group: PeerCircleGroup
  messages: PeerCircleGroupMessage[]
  text: string
  sending: boolean
  onText(value: string | ((current: string) => string)): void
  onSend(e: Event): Promise<void>
}) {
  return (
    <article class="pc-card pc-group">
      <header class="pc-card-head">
        <div class="pc-card-title"><Icon name="users" size={15} /><span>{props.group.title} ({props.group.members.length})</span></div>
      </header>
      <div class="pc-card-body">
        <div class="pc-roster">
          {props.group.members.map((member) => {
            const card = formatPeerCardSummary(member)
            return (
              <div key={member.node_id} class="pc-roster-row">
                <div class="pc-roster-top"><strong>{card.name}</strong><span class="dim">{card.status}</span></div>
                <div class="dim">{card.bio}</div>
              </div>
            )
          })}
        </div>
        <div class="pc-group-messages" aria-live="polite">
          {props.messages.length === 0 ? (
            <p class="pc-peer-bio">{t('partner.quietLine')}</p>
          ) : props.messages.map((message) => (
            <div key={message.message_id} class="pc-group-message">
              <div class="pc-note-meta"><span>{message.from_name || message.from_peer_id}</span><time>{new Date(message.sent_at * 1000).toLocaleTimeString()}</time></div>
              <div class="pc-note-text">{message.text}</div>
            </div>
          ))}
        </div>
        <form class="pc-compose pc-group-composer" onSubmit={(e) => void props.onSend(e)}>
          <input type="text" class="input" placeholder={t('partner.groupCompose')} disabled={props.sending} value={props.text} onInput={(e) => props.onText((e.currentTarget as HTMLInputElement).value)} />
          <VoiceInput disabled={props.sending} onText={(text) => props.onText((current) => `${current}${current && !current.endsWith(' ') ? ' ' : ''}${text}`)} />
          <button type="submit" class="btn small primary" disabled={props.sending || !props.text.trim()}>
            <Icon name="send" size={13} />
            <span>{props.sending ? t('partner.sending') : t('partner.groupSend')}</span>
          </button>
        </form>
      </div>
    </article>
  )
}
