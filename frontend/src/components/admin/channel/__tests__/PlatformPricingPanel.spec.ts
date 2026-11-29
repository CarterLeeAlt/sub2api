import { flushPromises, mount } from '@vue/test-utils'
import { createI18n } from 'vue-i18n'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import PlatformPricingPanel from '../PlatformPricingPanel.vue'
import zh from '@/i18n/locales/zh'
import { getPlatformPricing, refreshPlatformPricing, type PlatformPricingCatalog } from '@/api/admin/platformPricing'

vi.mock('@/api/admin/platformPricing', () => ({ getPlatformPricing: vi.fn(), refreshPlatformPricing: vi.fn() }))

const fixture = (): PlatformPricingCatalog => ({
  platform: 'openai', currency: 'USD', unit: 'per_million_tokens', source_url: 'https://developers.openai.com/api/docs/pricing.md',
  version: 'official-version', checked_at: '2026-11-29T13:00:00Z', updated_at: '2026-11-29T12:00:00Z', status: 'ok', last_error: '', check_interval_seconds: 600, notes: [],
  models: [
    { model: 'gpt-6-astra', kind: 'chat', source: 'openai_official', version: 'official-version', source_url: 'https://developers.openai.com/api/docs/pricing.md', rates: [{ tier: 'standard', context: 'short', context_threshold_tokens: 272000, modality: 'text', input: 10, output: 50, cache_read: 1, cache_write_30m: 12.5, cache_write_12h: 25 }] },
    { model: 'gpt-fallback', kind: 'chat', source: 'upstream_builtin', fallback_reason: 'model_not_in_official_catalog', version: 'builtin-version', rates: [{ tier: 'standard', context: 'all', modality: 'text', input: 0, output: 2, cache_read: null, cache_write_30m: null, cache_write_12h: null }] },
    { model: 'gpt-unknown', kind: '', source: 'unpriced', rates: [] }
  ]
})

const wrappers: ReturnType<typeof mount>[] = []
function render() {
  const wrapper = mount(PlatformPricingPanel, { global: { plugins: [createI18n({ legacy: false, locale: 'zh-CN', messages: { 'zh-CN': zh } })] } })
  wrappers.push(wrapper)
  return wrapper
}
beforeEach(() => { vi.clearAllMocks(); vi.mocked(getPlatformPricing).mockResolvedValue(fixture()) })
afterEach(() => { wrappers.splice(0).forEach(w => w.unmount()); vi.useRealTimers() })

describe('platform pricing', () => {
  it('shows actual provenance, nullable prices, model details and search', async () => {
    const wrapper = render()
    await flushPromises()
    expect(wrapper.text()).toContain('OpenAI 官方')
    expect(wrapper.text()).toContain('上游内置 · 兜底')
    expect(wrapper.text()).toContain('暂无价格')
    await wrapper.findAll('button').find(b => b.text() === '上游内置 · 兜底')!.trigger('click')
    expect(wrapper.text()).toContain('官方当前价目表没有该型号')
    expect(wrapper.text()).toContain('builtin-version')
    const fallbackRow = wrapper.findAll('tr').find(row => row.text().includes('gpt-fallback'))!
    expect(fallbackRow.findAll('td')[1].text()).toBe('0')
    expect(fallbackRow.findAll('td')[3].text()).toBe('—')
    await wrapper.get('input[type=search]').setValue('gpt-6-astra')
    expect(wrapper.text()).not.toContain('gpt-fallback')
    await wrapper.get('input[type=search]').setValue('nonexistent')
    expect(wrapper.text()).toContain('没有匹配的模型价格')
  })

  it('retains official provenance on a failed update and recovers', async () => {
    const wrapper = render()
    await flushPromises()
    vi.mocked(refreshPlatformPricing).mockResolvedValue({ ...fixture(), status: 'error', last_error: 'HTTP 503' })
    await wrapper.findAll('button').find(b => b.text() === '立即检查更新')!.trigger('click')
    await flushPromises()
    expect(wrapper.get('[role=alert]').text()).toContain('继续使用最近成功保存的官方价格')
    expect(wrapper.text()).toContain('OpenAI 官方')
    vi.mocked(refreshPlatformPricing).mockResolvedValue(fixture())
    await wrapper.findAll('button').find(b => b.text() === '立即检查更新')!.trigger('click')
    await flushPromises()
    expect(wrapper.find('[role=alert]').exists()).toBe(false)
    expect(wrapper.text()).toContain('官方价格已同步')
  })

  it('offers retry on request failure and distinguishes lack of an official cache', async () => {
    vi.mocked(getPlatformPricing).mockRejectedValueOnce(new Error('network unavailable'))
    const wrapper = render()
    await flushPromises()
    expect(wrapper.find('[role=alert]').exists()).toBe(true)
    vi.mocked(getPlatformPricing).mockResolvedValue({ ...fixture(), version: '', status: 'error', last_error: 'HTTP 403', updated_at: null })
    await wrapper.findAll('button').find(b => b.text() === '重新加载')!.trigger('click')
    await flushPromises()
    expect(wrapper.text()).toContain('官方价格暂不可用')
  })

  it('disables duplicate updates and aborts requests when leaving the page', async () => {
    const wrapper = render()
    await flushPromises()
    vi.mocked(refreshPlatformPricing).mockImplementation(() => new Promise(() => {}))
    const button = wrapper.findAll('button').find(b => b.text() === '立即检查更新')!
    await button.trigger('click')
    expect(button.attributes('disabled')).toBeDefined()
    await button.trigger('click')
    expect(refreshPlatformPricing).toHaveBeenCalledOnce()
    const signal = vi.mocked(refreshPlatformPricing).mock.calls[0][0]!
    wrapper.unmount()
    expect(signal.aborted).toBe(true)
  })

  it('checks an in-progress background update and stops once it completes', async () => {
    vi.useFakeTimers()
    vi.mocked(getPlatformPricing).mockResolvedValueOnce({ ...fixture(), status: 'updating' }).mockResolvedValue(fixture())
    const wrapper = render()
    await flushPromises()
    expect(wrapper.text()).toContain('正在检查官方价格')
    await vi.advanceTimersByTimeAsync(2000)
    await flushPromises()
    expect(wrapper.text()).toContain('官方价格已同步')
    await vi.advanceTimersByTimeAsync(2000)
    expect(getPlatformPricing).toHaveBeenCalledTimes(2)
  })
})
