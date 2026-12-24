// SPDX-License-Identifier: AGPL-3.0-or-later

import { t } from '../../i18n/index.ts'

export interface PeerCard {
  node_id: string
  display_name: string
  bio: string
  status_line: string
  online: boolean
  unread_count: number
}

export interface PeerGroupChat {
  group_id: string
  title: string
  members: PeerCard[]
}

/**
 * Formats a peer card for the mobile Peer Circle view:
 * strictly "name + one-line bio + current status" (never hardware-concatenated names).
 */
export function formatPeerCardSummary(peer: PeerCard): {
  name: string
  bio: string
  status: string
} {
  return {
    name: peer.display_name.trim() || 'Panda',
    bio: peer.bio.trim() || t('partner.defaultBio'),
    status: peer.status_line.trim() || (peer.online ? t('partner.statusOnline') : t('partner.statusAway')),
  }
}

/**
 * Builds a multi-Panda group chat roster with each member's display_name & bio.
 */
export function createPeerGroup(
  groupId: string,
  title: string,
  peers: PeerCard[],
): PeerGroupChat {
  return {
    group_id: groupId,
    title: title.trim() || t('partner.groupDefaultTitle'),
    members: peers.map((p) => ({
      ...p,
      display_name: p.display_name.trim() || 'Panda',
    })),
  }
}
