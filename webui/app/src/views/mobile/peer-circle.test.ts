// SPDX-License-Identifier: AGPL-3.0-or-later

import test from 'node:test'
import assert from 'node:assert/strict'
import { setLocale } from '../../i18n/index.ts'
import { createPeerGroup, formatPeerCardSummary, type PeerCard } from './peer-circle.ts'

const peers: PeerCard[] = [
  {
    node_id: 'mac-1',
    display_name: '阿白',
    bio: '住在你的 MacBook Pro 上，擅长写代码和调度 Claude Code。',
    status_line: '刚帮你核对完周六天气',
    online: true,
    unread_count: 1,
  },
  {
    node_id: 'linux-2',
    display_name: '阿林',
    bio: '守在 Linux 服务器上，专门扛重编译和 7x24 回归测试。',
    status_line: '夜间回归测试全部通过',
    online: true,
    unread_count: 0,
  },
]

test('TestMobilePeerCircleListsCards: renders name + one-line bio + current status', () => {
  const first = peers[0]
  assert.ok(first)
  const card = formatPeerCardSummary(first)
  assert.equal(card.name, '阿白')
  assert.match(card.bio, /MacBook Pro/)
  assert.equal(card.status, '刚帮你核对完周六天气')
})

test('TestMobilePeerCircleFallbacksAreLocalized', async () => {
  const bare: PeerCard = { node_id: 'x', display_name: '', bio: '', status_line: '', online: false, unread_count: 0 }
  await setLocale('en')
  const en = formatPeerCardSummary(bare)
  assert.equal(en.status, 'Away')
  assert.equal(createPeerGroup('g', '', []).title, 'Panda Group')
  await setLocale('zh-CN')
  const zh = formatPeerCardSummary(bare)
  assert.equal(zh.status, '暂离')
  assert.equal(createPeerGroup('g', '', []).title, 'Panda 群聊')
})

test('TestMobileGroupChat: group chat members carry individual names and bios', () => {
  const grp = createPeerGroup('grp-race', '备赛群', peers)
  assert.equal(grp.title, '备赛群')
  assert.equal(grp.members.length, 2)
  assert.equal(grp.members[0]?.display_name, '阿白')
  assert.equal(grp.members[1]?.display_name, '阿林')
  assert.match(grp.members[1]?.bio ?? '', /Linux/)
})
