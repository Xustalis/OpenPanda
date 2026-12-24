// SPDX-License-Identifier: AGPL-3.0-or-later

import { describe, it } from 'node:test'
import assert from 'node:assert/strict'
import { mergeSearchResults, organizeBySubject, organizeMemories } from './memory-organize.ts'

describe('unified memory organization', () => {
  it('prefers curated Vault facts over duplicate Hermes rows and keeps backing refs', () => {
    const groups = organizeMemories(
      {
        user: '[fact:identity:user.name] 我叫小明\n§\n[fact:preference:preference.food] 不吃香菜',
        memory: '[fact:environment:environment.os] 主机是 macOS',
        topics: [{ name: 'openpanda', content: '前端使用 Preact' }],
      },
      [
        // Same content as USER.md entry -> curated fact wins (keeps visibility & updatedAt)
        { fact_id: 'f-dup', scope: 'user', attr_key: 'preference:preference.food', category: 'preferences', content: '不吃香菜', confidence: 0.9, provenance_tier: 'owner', visibility: 'private', shareable_to_agents: false, updated_at: 10 },
        // Distinct SQLite-only distilled preference
        { fact_id: 'f-style', scope: 'user', attr_key: 'style.structure', category: 'preferences', content: '回答先给结论', confidence: 0.9, provenance_tier: 'user_direct', shareable_to_agents: true, updated_at: 20 },
      ],
      [
        { episode_id: 'ep-1', granularity: 'capture', period_key: '2026-12-08', summary: '下周准备架构评审', created_at: 30 },
      ],
    )

    assert.deepEqual(groups.map((g) => g.category), ['about', 'preferences', 'projects', 'events'])
    assert.deepEqual(groups[0]!.items.map((i) => i.text), ['我叫小明'])
    assert.deepEqual(groups[1]!.items.map((i) => i.text), ['不吃香菜', '回答先给结论'])
    const foodItem = groups[1]!.items[0]!
    assert.equal(foodItem.source.kind, 'fact')
    assert.equal(foodItem.visibility, 'private')
    assert.equal(foodItem.updatedAt, 10)
    if (foodItem.source.kind === 'fact') {
      assert.equal(foodItem.source.backingHermes?.[0]?.file, 'user')
    }
    assert.deepEqual(groups[2]!.items.map((i) => i.text), ['主机是 macOS', '前端使用 Preact'])
    assert.deepEqual(groups[3]!.items.map((i) => i.text), ['下周准备架构评审'])
  })

  it('merges remote hybrid hits using structured kind/subject metadata', () => {
    const groups = organizeMemories(
      { user: '', memory: '', topics: [] },
      [{ fact_id: 'f-1', scope: 'user', attr_key: 'style.concise', category: 'preferences', content: '说话简洁不要客套', confidence: 0.9, provenance_tier: 'user_direct', shareable_to_agents: true, updated_at: 1 }],
      [],
    )
    assert.deepEqual(groups.map((g) => g.category), ['preferences'])

    const hits = mergeSearchResults('简洁', groups, [
      { doc_id: 'f-1', scope: 'user', kind: 'entry', subject: 'user', content: '说话简洁不要客套', score: 0.9 },
      { doc_id: 'custom-episode-id', scope: 'episode', kind: 'episode', subject: 'episode', content: '去年聊过极简设计风格', score: 0.5 },
      { doc_id: 'ev-42', scope: 'world', kind: 'event', subject: 'world', content: '记录一次网关排查', score: 0.4, editable: false, deletable: false },
    ])
    assert.equal(hits.length, 3)
    assert.equal(hits[0]!.source.kind, 'fact')
    assert.equal(hits[1]!.source.kind, 'episode')
    assert.equal(hits[2]!.source.kind, 'event')
    assert.equal(hits[2]!.editable, false)
    assert.equal(hits[2]!.deletable, false)
  })
})

describe('memory subjects', () => {
  it('buckets items into the four closed subjects you / self / world / projects', () => {
    const groups = organizeMemories(
      {
        user: '[fact:identity:user.name] 我叫小明',
        memory: '工作台使用 Preact',
        topics: [{ name: 'openpanda', content: '前端使用 Preact' }],
      },
      [
        { fact_id: 'f-proj', scope: 'project:openpanda', attr_key: 'stack', category: 'projects', content: '后端是 Go', confidence: 0.9, provenance_tier: 'user_direct', shareable_to_agents: true, updated_at: 40 },
        { fact_id: 'f-self', scope: 'self', attr_key: 'voice', category: 'preferences', content: '保持冷静直接', confidence: 0.9, provenance_tier: 'owner', shareable_to_agents: false, updated_at: 45 },
        { fact_id: 'f-world', scope: 'world', attr_key: 'stack', category: 'projects', content: '主力技术栈：Go 与 TS', confidence: 0.9, provenance_tier: 'owner', shareable_to_agents: true, updated_at: 48 },
        { fact_id: 'f-style', scope: 'user', attr_key: 'style', category: 'preferences', content: '回答先给结论', confidence: 0.9, provenance_tier: 'user_direct', shareable_to_agents: true, updated_at: 50 },
      ],
      [{ episode_id: 'ep-1', granularity: 'capture', period_key: '2026-12-08', summary: '准备评审', created_at: 60 }],
    )
    const sections = organizeBySubject(groups)
    assert.deepEqual(sections.map((s) => s.subject), ['you', 'self', 'world', 'projects'])
    assert.deepEqual(sections[0]!.items.map((i) => i.text).sort(), ['我叫小明', '回答先给结论', '准备评审'].sort())
    assert.deepEqual(sections[1]!.items.map((i) => i.text), ['保持冷静直接'])
    assert.deepEqual(sections[2]!.items.map((i) => i.text).sort(), ['主力技术栈：Go 与 TS', '工作台使用 Preact'].sort())
    assert.deepEqual(sections[3]!.items.map((i) => i.text).sort(), ['前端使用 Preact', '后端是 Go'].sort())
    assert.equal(sections[0]!.items.find((i) => i.text === '回答先给结论')?.updatedAt, 50)
  })
})
