import type { Account } from '@/types'

export interface OpenAIHealth {
  kind: string
  message: string
  source?: string
  observed_at?: string
}

const AUTH_HEALTH_KINDS = new Set(['auth_invalid', 'auth_refresh_required', 'account_error'])

export function isOpenAIAuthHealth(health?: OpenAIHealth | null): boolean {
  return Boolean(health?.kind && AUTH_HEALTH_KINDS.has(health.kind))
}

export function isOpenAIHealthActiveForSource(
  health: OpenAIHealth | null | undefined,
  allowedSources: readonly string[],
  latestSuccessAt?: string | null
): boolean {
  if (!health?.kind) return false
  if (isOpenAIAuthHealth(health)) return true
  if (health.source && !allowedSources.includes(health.source)) return false
  if (health.observed_at && latestSuccessAt) {
    const failedAt = Date.parse(health.observed_at)
    const succeededAt = Date.parse(latestSuccessAt)
    if (Number.isFinite(failedAt) && Number.isFinite(succeededAt) && succeededAt >= failedAt) {
      return false
    }
  }
  return true
}

export function openAIHealth(account: Account): OpenAIHealth | null {
  const health = account.extra?.openai_upstream_health as OpenAIHealth | undefined
  if (health?.kind) return health
  if (account.platform === 'openai' && account.type === 'oauth' && account.status === 'error') {
    return { kind: 'account_error', message: account.error_message || '' }
  }
  return null
}

// 按功能来源与最新完整成功时间过滤非认证瞬时故障；若账号本身处于 error 状态，
// 即使 extra 中滞留了其他来源的瞬时故障也不得掩盖 account_error。
export function openAIHealthForSource(
  account: Account,
  allowedSources: readonly string[],
  latestSuccessAt?: string | null
): OpenAIHealth | null {
  const health = account.extra?.openai_upstream_health as OpenAIHealth | undefined
  if (health?.kind && isOpenAIHealthActiveForSource(health, allowedSources, latestSuccessAt)) {
    return health
  }
  if (account.platform === 'openai' && account.type === 'oauth' && account.status === 'error') {
    return { kind: 'account_error', message: account.error_message || '' }
  }
  return null
}

export function openAIErrorKind(error: unknown): string {
  const value = error as { code?: string; reason?: string }
  const code = typeof value?.code === 'string' ? value.code : value?.reason
  return code?.startsWith('OPENAI_UPSTREAM_') ? code.slice('OPENAI_UPSTREAM_'.length).toLowerCase() : 'request_failed'
}

export function openAIHealthLabel(kind?: string): string {
  return `admin.accounts.openaiHealth.${['auth_invalid', 'auth_refresh_required', 'permission_denied', 'quota_exhausted', 'rate_limited', 'network_error', 'account_error'].includes(kind || '') ? kind : 'request_failed'}`
}
