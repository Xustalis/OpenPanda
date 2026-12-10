// SPDX-License-Identifier: AGPL-3.0-or-later

import { describe, it } from 'node:test'
import assert from 'node:assert/strict'
import { mergeSearchResults, organizeMemories } from './memory-organize.ts'

describe('unified memory organization', () => {
  it('merges Hermes files, topics, SQLite facts, and episodes into 4 deduplicated groups', () => {
    const groups = organizeMemories(
      {
        user: '[fact:identity:user.name] 我叫小明\n§\n[fact:preference:preference.food] 不吃香菜',
        memory: '[fact:environment:environment.os] 主机是 macOS',
        topics: [{ name: 'openpanda', content: '前端使用 Preact' }],
      },
      [
        // Duplicate of USER.md mirrored fact -> should merge, not duplicate
        { fact_id: 'f-dup', scope: 'user', attr_key: 'preference:preference.food', category: 'preferences', content: '不吃香菜', confidence: 0.9, provenance_tier: 'user_direct', shareable_to_agents: false, updated_at: 10 },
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
    // Mirrored fact ID attached to the Hermes row so deleting deletes both
    const foodItem = groups[1]!.items[0]!
    assert.equal(foodItem.source.kind, 'hermes')
    if (foodItem.source.kind === 'hermes') {
      assert.deepEqual(foodItem.source.factIds, ['f-dup'])
    }
    assert.deepEqual(groups[2]!.items.map((i) => i.text), ['主机是 macOS', '前端使用 Preact'])
    assert.deepEqual(groups[3]!.items.map((i) => i.text), ['下周准备架构评审'])
  })

  it('omits empty groups and merges remote hybrid hits with local matches', () => {
    const groups = organizeMemories(
      { user: '', memory: '', topics: [] },
      [{ fact_id: 'f-1', scope: 'user', attr_key: 'style.concise', category: 'preferences', content: '说话简洁不要客套', confidence: 0.9, provenance_tier: 'user_direct', shareable_to_agents: true, updated_at: 1 }],
      [],
    )
    assert.deepEqual(groups.map((g) => g.category), ['preferences'])

    const hits = mergeSearchResults('简洁', groups, [
      { doc_id: 'f-1', scope: 'user', content: '说话简洁不要客套', score: 0.9 },
      { doc_id: 'ep-old', scope: 'episode', content: '去年聊过极简设计风格', score: 0.5 },
    ])
    assert.equal(hits.length, 2)
    assert.equal(hits[0]!.source.kind, 'fact')
    assert.equal(hits[1]!.source.kind, 'episode')
  })
})
