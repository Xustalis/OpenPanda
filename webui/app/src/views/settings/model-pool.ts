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
