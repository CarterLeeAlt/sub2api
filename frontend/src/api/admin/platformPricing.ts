import { apiClient } from '../client'

export interface PlatformPriceRate {
  tier: string
  context: string
  context_threshold_tokens?: number
  modality: string
  input: number | null
  output: number | null
  cache_read: number | null
  cache_write_30m: number | null
  cache_write_12h: number | null
  cache_read_endpoints?: string[]
  effective_from?: string
  effective_until?: string
  timezone?: string
}

export interface PlatformModelPrice {
  model: string
  aliases?: string[]
  kind: string
  source: 'openai_official' | 'upstream_builtin' | 'unpriced'
  source_url?: string
  version?: string
  fallback_reason?: string
  rates: PlatformPriceRate[]
}

export interface PlatformPricingCatalog {
  platform: string
  currency: string
  unit: string
  source_url: string
  version: string
  checked_at: string | null
  updated_at: string | null
  status: 'never' | 'ok' | 'error' | 'updating'
  last_error: string
  check_interval_seconds: number
  models: PlatformModelPrice[]
  usage_coverage: { account_id: number; account_name: string; reason: 'open_model_set' | 'catalog_pending' }[]
  notes: string[]
}

export async function getPlatformPricing(signal?: AbortSignal): Promise<PlatformPricingCatalog> {
  const { data } = await apiClient.get<PlatformPricingCatalog>('/admin/channels/pricing/platform', {
    params: { platform: 'openai' }, signal
  })
  return data
}

export async function refreshPlatformPricing(signal?: AbortSignal): Promise<PlatformPricingCatalog> {
  const { data } = await apiClient.post<PlatformPricingCatalog>('/admin/channels/pricing/platform/refresh', null, {
    params: { platform: 'openai' }, signal, timeout: 45000
  })
  return data
}
