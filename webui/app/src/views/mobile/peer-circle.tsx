// SPDX-License-Identifier: AGPL-3.0-or-later

import { useEffect, useState } from 'preact/hooks'
import { api, type AssistantPeerCircleResponse } from '../../api/client'
import { PandaMark } from '../../brand/panda'
import { t } from '../../i18n'
import { createPeerGroup, formatPeerCardSummary, type PeerCard, type PeerGroupChat } from './peer-circle'

/** Mobile-first Panda Peer Circle PWA view:
 *  - Top one-hand horizontal peer/group avatar switcher strip
 *  - Selected partner quiet presence / peer cards ("name + one-line bio + status + one-tap group")
 *  - Multi-Panda group chat roster with individual names & bios
 *  - Recent single-hop peer_notes feed */
export function MobilePeerCircleView() {
  const [data, setData] = useState<AssistantPeerCircleResponse | null>(null)
  const [activeId, setActiveId] = useState<string>('')
  const [group, setGroup] = useState<PeerGroupChat | null>(null)

  useEffect(() => {
    api.assistantPeerCircle()
      .then((res) => {
        setData(res)
        if (res.peers?.length) setActiveId(res.peers[0]?.node_id ?? '')
      })
      .catch(() => setData({ ok: true, peers: [], notes: [] }))
  }, [])

  const peers: PeerCard[] = data?.peers ?? []
  const notes = data?.notes ?? []
  const activePeer = peers.find((p) => p.node_id === activeId) ?? peers[0] ?? null

  function startGroup() {
    if (peers.length === 0) return
    setGroup(createPeerGroup('grp-' + Date.now(), t('partner.circleTitle'), peers))
  }

  return (
    <section style="max-width:720px;margin:0 auto;padding:16px;display:flex;flex-direction:column;gap:14px;">
      <header style="display:flex;align-items:center;justify-content:space-between;gap:10px;">
        <div style="display:flex;align-items:center;gap:8px;">
          <PandaMark size={24} />
          <h1 style="margin:0;font-size:16px;font-weight:600;">{t('partner.circleTitle')}</h1>
        </div>
        <button type="button" class="btn small primary" onClick={startGroup}>
          {t('partner.circleGroup')}
        </button>
      </header>

      <div style="display:flex;gap:8px;overflow-x:auto;padding-bottom:4px;">
        {peers.map((p) => {
          const card = formatPeerCardSummary(p)
          const selected = !group && activePeer?.node_id === p.node_id
          return (
            <button
              key={p.node_id}
              type="button"
              class={`btn small${selected ? ' primary' : ''}`}
              style="flex:0 0 auto;border-radius:999px;"
              onClick={() => {
                setGroup(null)
                setActiveId(p.node_id)
              }}
            >
              {card.name}
            </button>
          )
        })}
      </div>

      {group ? (
        <div class="card" style="padding:16px;display:grid;gap:10px;">
          <div style="font-weight:600;font-size:14px;">{group.title} ({group.members.length})</div>
          {group.members.map((m) => {
            const card = formatPeerCardSummary(m)
            return (
              <div key={m.node_id} style="padding:8px 10px;border:1px solid var(--line);border-radius:8px;">
                <div style="font-weight:600;font-size:13px;">{card.name}</div>
                <div class="dim" style="font-size:12px;">{card.bio}</div>
              </div>
            )
          })}
        </div>
      ) : activePeer ? (
        <div class="card" style="padding:18px;display:grid;gap:8px;">
          {(() => {
            const card = formatPeerCardSummary(activePeer)
            return (
              <>
                <div style="display:flex;align-items:center;justify-content:space-between;">
                  <strong style="font-size:15px;">{card.name}</strong>
                  <span class="dim" style="font-size:12px;">{card.status}</span>
                </div>
                <p class="dim" style="margin:0;font-size:13px;line-height:1.6;">{card.bio}</p>
              </>
            )
          })()}
        </div>
      ) : null}

      <div class="card" style="padding:14px;display:grid;gap:8px;">
        <div style="font-size:12px;font-weight:600;">{t('partner.circleNotes')}</div>
        {notes.length === 0 ? (
          <p class="dim" style="margin:0;font-size:12px;">{t('partner.quietLine')}</p>
        ) : (
          notes.map((n) => (
            <div key={n.note_id} style="padding:8px 0;border-top:1px solid var(--line);font-size:13px;">
              <div class="dim" style="font-size:11px;">听「{n.from_name || n.from_peer_id}」说</div>
              <div>{n.summary}</div>
            </div>
          ))
        )}
      </div>
    </section>
  )
}
