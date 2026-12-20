// SPDX-License-Identifier: AGPL-3.0-or-later

export type AutonomyTempo = 'off' | 'light' | 'balanced' | 'abundant'

export type SemanticSlot =
  | 'primary'
  | 'fast'
  | 'background'
  | 'consolidator'
  | 'embedding'
  | 'multimodal'

export const SEMANTIC_SLOTS: SemanticSlot[] = [
  'primary',
  'fast',
  'background',
  'consolidator',
  'embedding',
  'multimodal',
]

export interface PoolMember {
  model: string
  weight?: number
  capabilities?: string[]
}

export interface ModelPoolConfig {
  members: PoolMember[]
  strategy: 'priority' | 'weighted' | 'quota_aware' | 'capability_match'
  daily_limit_tokens?: number
}

export interface ModelPoolsPayload {
  tempo: AutonomyTempo
  model_pools: Partial<Record<SemanticSlot, ModelPoolConfig>>
}

export function defaultTempo(): AutonomyTempo {
  return 'off'
}

export function tempoHint(tempo: AutonomyTempo): string {
  switch (tempo) {
    case 'off':
      return '0 Token'
    case 'light':
      return '关键日程行前准备 + 时效状态复查'
    case 'balanced':
      return '日常关怀 + 预备 + 每日日记 + 适度漫游'
    case 'abundant':
      return '高频推演 + 深度漫游 + 积极 P2P 交流'
  }
}

export function budgetCutHint(slot: SemanticSlot, pool?: ModelPoolConfig): string {
  if (slot === 'primary') {
    return '前台主槽位永不受后台预算熔断影响'
  }
  if (slot === 'background' && (pool?.daily_limit_tokens ?? 0) > 0) {
    return '超预算立即休眠，不回退贵模型'
  }
  return '组内顺延回退'
}

export function groupPoolMembers(
  pools: Partial<Record<SemanticSlot, ModelPoolConfig>>,
  slot: SemanticSlot,
  members: PoolMember[],
  strategy: ModelPoolConfig['strategy'] = 'weighted',
  dailyLimitTokens = 0,
): Partial<Record<SemanticSlot, ModelPoolConfig>> {
  return {
    ...pools,
    [slot]: {
      members: members.map((m) => ({ ...m })),
      strategy,
      daily_limit_tokens: dailyLimitTokens,
    },
  }
}

// Keep provider tags and existing capability metadata when editing weights.
export function parsePoolMembers(raw: string, previous: PoolMember[]): PoolMember[] {
  return raw.split(',').map(s => s.trim()).filter(Boolean).map(value => {
    const match = /^(.*):([0-9]+)$/.exec(value)
    const model = (match?.[1] ?? value).trim()
    const capabilities = previous.find(m => m.model === model)?.capabilities
    return { model, ...(match ? { weight: Number(match[2]) } : {}), ...(capabilities ? { capabilities } : {}) }
  }).filter(m => m.model)
}
