import { afterEach, describe, expect, it, vi } from 'vitest'
import { mount } from '@vue/test-utils'
import ProtocolRulesEditor from '../ProtocolRulesEditor.vue'
import type { AccountProtocolRule } from '../credentialsBuilder'
import { BUILTIN_PLATFORM_CATALOG, resetPlatformCatalog, setPlatformCatalog } from '@/constants/platformCatalog'

vi.mock('vue-i18n', async () => {
  const actual = await vi.importActual<typeof import('vue-i18n')>('vue-i18n')
  return {
    ...actual,
    useI18n: () => ({ t: (key: string) => key })
  }
})

function mountEditor(rows: AccountProtocolRule[], platform = 'deepseek', plan = 'payg') {
  return mount(ProtocolRulesEditor, {
    props: { rows, platform, plan },
    global: { stubs: { Icon: true } }
  })
}

describe('ProtocolRulesEditor protocol sets', () => {
  afterEach(resetPlatformCatalog)
  it('toggles additional protocols in protocol order', async () => {
    const rows: AccountProtocolRule[] = [{ pattern: 'gpt-*', protocol: 'anthropic' }]
    const wrapper = mountEditor(rows)

    expect(wrapper.find('[data-testid="protocol-extra-0-anthropic"]').exists()).toBe(false)
    const responses = wrapper.get('[data-testid="protocol-extra-0-responses"]')
    expect(responses.attributes('aria-pressed')).toBe('false')

    await responses.trigger('click')
    await wrapper.get('[data-testid="protocol-extra-0-chat_completions"]').trigger('click')
    expect(rows[0].extraProtocols).toEqual(['chat_completions', 'responses'])
    expect(wrapper.get('[data-testid="protocol-extra-0-responses"]').attributes('aria-pressed')).toBe('true')

    await wrapper.get('[data-testid="protocol-extra-0-responses"]').trigger('click')
    await wrapper.get('[data-testid="protocol-extra-0-chat_completions"]').trigger('click')
    expect(rows[0]).toEqual({ pattern: 'gpt-*', protocol: 'anthropic' })
  })

  it('swaps the preferred protocol within the set and replaces it otherwise', async () => {
    const rows: AccountProtocolRule[] = [
      { pattern: 'gpt-*', protocol: 'responses', extraProtocols: ['chat_completions'] },
      { pattern: 'grok-*', protocol: 'chat_completions' }
    ]
    const wrapper = mountEditor(rows)

    await wrapper.get('[data-testid="protocol-select-0"]').setValue('chat_completions')
    expect(rows[0]).toEqual({ pattern: 'gpt-*', protocol: 'chat_completions', extraProtocols: ['responses'] })

    await wrapper.get('[data-testid="protocol-select-0"]').setValue('anthropic')
    expect(rows[0]).toEqual({ pattern: 'gpt-*', protocol: 'anthropic', extraProtocols: ['responses'] })

    await wrapper.get('[data-testid="protocol-select-1"]').setValue('responses')
    expect(rows[1]).toEqual({ pattern: 'grok-*', protocol: 'responses' })
  })

  it('describes the model-list fallback only for providers with a model catalog', () => {
    expect(mountEditor([]).get('[data-testid="protocol-fallback"]').text())
      .toContain('admin.accounts.protocolRules.fallback')
    setPlatformCatalog({
      ...BUILTIN_PLATFORM_CATALOG,
      platforms: BUILTIN_PLATFORM_CATALOG.platforms.map(spec => spec.id === 'deepseek'
        ? { ...spec, multi_protocol: { ...spec.multi_protocol!, model_catalog: true } }
        : spec)
    })
    expect(mountEditor([]).get('[data-testid="protocol-fallback"]').text())
      .toContain('admin.accounts.protocolRules.catalogFallback')
  })
})
