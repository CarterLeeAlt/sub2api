import { afterEach, describe, expect, it } from 'vitest'

import {
  BUILTIN_PLATFORM_CATALOG,
  resetPlatformCatalog,
  setPlatformCatalog,
  type PlatformCatalog
} from '@/constants/platformCatalog'
import {
  cnBalanceCellVisible,
  cnQuotaCellVisible,
  cnSupportsNativeResponses,
  defaultCNAdaptiveBaseUrls,
  defaultCNBaseUrl,
  defaultProviderProtocolRules,
  isHeaderOverrideCapable,
  isMultiProtocolApiKeyPlatform,
  providerAccountModes,
  providerModeLabel,
  providerNativeProtocols,
  providerRoutesByModel,
  resolveProviderAccountMode,
  type CnApiProtocol
} from '../credentialsBuilder'

function expectedIsMultiProtocol(platform: string): boolean {
  return ['zhipu', 'deepseek'].includes(platform)
}

function expectedSupportsResponses(platform: string): boolean {
  return platform === 'deepseek'
}

function expectedHeaderOverride(platform: string, type: string): boolean {
  if (['anthropic', 'openai', 'zhipu', 'deepseek'].includes(platform)) {
    return type === 'apikey'
  }
  if (platform === 'grok') return type === 'apikey' || type === 'oauth'
  return false
}

function expectedDefaultCNBaseUrl(platform: string, mode: string, protocol: CnApiProtocol = 'chat_completions'): string {
  if (protocol === 'anthropic') {
    switch (platform) {
      case 'zhipu':
        return 'https://open.bigmodel.cn/api/anthropic'
      case 'deepseek':
        return 'https://api.deepseek.com/anthropic'
      default:
        return ''
    }
  }
  switch (platform) {
    case 'zhipu':
      return mode === 'coding' ? 'https://open.bigmodel.cn/api/coding/paas/v4' : 'https://open.bigmodel.cn/api/paas/v4'
    case 'deepseek':
      return 'https://api.deepseek.com'
    default:
      return ''
  }
}

function expectedAdaptiveBaseUrls(platform: string, mode: string) {
  return {
    chat_completions: expectedDefaultCNBaseUrl(platform, mode, 'chat_completions'),
    anthropic: expectedDefaultCNBaseUrl(platform, mode, 'anthropic'),
    responses: expectedSupportsResponses(platform) ? expectedDefaultCNBaseUrl(platform, mode, 'responses') : ''
  }
}

// 各平台的接入模式；未知模式回落默认模式。
const supportedModes: Record<string, string[]> = {
  zhipu: ['payg', 'coding'],
  deepseek: ['payg'],
}

const probePlatforms = [
  ...BUILTIN_PLATFORM_CATALOG.platforms.map(spec => spec.id),
  'composite',
  '',
  'bogus'
]
const probeTypes = ['apikey', 'oauth', 'setup-token', 'upstream', 'bedrock', '']
const protocols: CnApiProtocol[] = ['adaptive', 'chat_completions', 'anthropic', 'responses']

afterEach(() => {
  resetPlatformCatalog()
})

describe('credentialsBuilder derives multi-protocol data from the platform catalog', () => {
  it('matches the supported capabilities for every platform', () => {
    for (const platform of probePlatforms) {
      expect(isMultiProtocolApiKeyPlatform(platform), platform).toBe(expectedIsMultiProtocol(platform))
      expect(cnSupportsNativeResponses(platform), platform).toBe(expectedSupportsResponses(platform))
      for (const type of probeTypes) {
        expect(isHeaderOverrideCapable(platform, type), `${platform}/${type}`).toBe(expectedHeaderOverride(platform, type))
      }
    }
  })

  it('uses the expected default endpoints for every platform, mode and protocol', () => {
    for (const [platform, modes] of Object.entries(supportedModes)) {
      for (const mode of [...modes, 'unknown-mode']) {
        const effectiveMode = modes.includes(mode) ? mode : modes[0]
        for (const protocol of protocols) {
          expect(defaultCNBaseUrl(platform, mode, protocol), `${platform}/${mode}/${protocol}`).toBe(
            expectedDefaultCNBaseUrl(platform, effectiveMode, protocol)
          )
        }
        expect(defaultCNAdaptiveBaseUrls(platform, mode), `${platform}/${mode}`).toEqual(
          expectedAdaptiveBaseUrls(platform, effectiveMode)
        )
      }
    }
    for (const platform of ['anthropic', 'openai', 'grok', 'bogus']) {
      expect(defaultCNBaseUrl(platform, 'payg', 'chat_completions')).toBe('')
    }
  })

  it('exposes routing, modes and native protocols of built-in providers', () => {
    expect(providerRoutesByModel('zhipu')).toBe(false)
    expect(providerAccountModes('zhipu')).toEqual(['payg', 'coding'])
    expect(providerAccountModes('deepseek')).toEqual(['payg'])
    expect(providerNativeProtocols('zhipu', 'coding')).toEqual(['chat_completions', 'anthropic'])
    expect(resolveProviderAccountMode('zhipu', 'coding')).toBe('coding')
    expect(resolveProviderAccountMode('deepseek', 'coding')).toBe('payg')
    expect(resolveProviderAccountMode('deepseek', undefined)).toBe('payg')
  })
})

describe('credentialsBuilder usage windows', () => {
  it('shows quota for Zhipu Coding Plan and balance for DeepSeek', () => {
    const account = (platform: string, account_mode: string) => ({ platform, type: 'apikey', credentials: { account_mode } })
    expect(cnQuotaCellVisible(account('zhipu', 'coding'))).toBe(true)
    expect(cnQuotaCellVisible(account('zhipu', 'payg'))).toBe(false)
    expect(cnBalanceCellVisible(account('zhipu', 'payg'))).toBe(false)
    expect(cnQuotaCellVisible(account('deepseek', 'payg'))).toBe(false)
    expect(cnBalanceCellVisible(account('deepseek', 'payg'))).toBe(true)
  })

  it('labels provider modes', () => {
    const t = (key: string) => key
    expect(providerModeLabel('payg', t)).toBe('admin.accounts.cnProviders.accountMode.payg')
    expect(providerModeLabel('coding', t)).toBe('admin.accounts.cnProviders.accountMode.coding')
    expect(providerModeLabel('standard', t)).toBe('standard')
  })
})

describe('credentialsBuilder picks up newly registered providers from the catalog', () => {
  const serverCatalog: PlatformCatalog = {
    platforms: [
      ...BUILTIN_PLATFORM_CATALOG.platforms,
      {
        id: 'acme_router',
        display_name: 'Acme Router',
        gateway: 'openai',
        cn_provider: false,
        multi_protocol: {
          default_mode: 'standard',
          routing: 'by_model',
          modes: [
            {
              mode: 'standard',
              base_urls: {
                chat_completions: 'https://api.acme-router.example/provider/v1',
                anthropic: 'https://api.acme-router.example/provider'
              },
              protocol_rules: [
                { pattern: 'claude-*', protocol: 'anthropic' },
                { pattern: 'bad-*', protocol: 'not-a-protocol' }
              ]
            }
          ]
        }
      }
    ],
    composite_precedence: [...BUILTIN_PLATFORM_CATALOG.composite_precedence, 'acme_router']
  }

  it('treats the new provider as a multi-protocol API-key platform', () => {
    expect(isMultiProtocolApiKeyPlatform('acme_router')).toBe(false)
    setPlatformCatalog(serverCatalog)

    expect(isMultiProtocolApiKeyPlatform('acme_router')).toBe(true)
    expect(isHeaderOverrideCapable('acme_router', 'apikey')).toBe(true)
    expect(isHeaderOverrideCapable('acme_router', 'oauth')).toBe(false)
    expect(cnSupportsNativeResponses('acme_router')).toBe(false)
    expect(providerNativeProtocols('acme_router')).toEqual(['chat_completions', 'anthropic'])
    expect(providerRoutesByModel('acme_router')).toBe(true)
    expect(resolveProviderAccountMode('acme_router', 'payg')).toBe('standard')
    expect(defaultCNBaseUrl('acme_router', 'standard', 'anthropic')).toBe('https://api.acme-router.example/provider')
    expect(defaultCNBaseUrl('acme_router', 'standard', 'responses')).toBe('https://api.acme-router.example/provider/v1')
    expect(defaultCNAdaptiveBaseUrls('acme_router', 'standard')).toEqual({
      chat_completions: 'https://api.acme-router.example/provider/v1',
      anthropic: 'https://api.acme-router.example/provider',
      responses: ''
    })
    // 非法协议的规则被丢弃。
    expect(defaultProviderProtocolRules('acme_router', 'standard')).toEqual([
      { pattern: 'claude-*', protocol: 'anthropic' }
    ])
  })
})
