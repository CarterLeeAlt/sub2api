import { flushPromises, mount } from '@vue/test-utils'
import { createI18n } from 'vue-i18n'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import PlatformPricingPanel from '../PlatformPricingPanel.vue'
import zh from '@/i18n/locales/zh'
import { getPlatformPricing, refreshPlatformPricing, type PlatformPricingCatalog } from '@/api/admin/platformPricing'

vi.mock('@/api/admin/platformPricing', () => ({ getPlatformPricing: vi.fn(), refreshPlatformPricing: vi.fn() }))

const fixture = (): PlatformPricingCatalog => ({
  platform: 'openai', currency: 'USD', unit: 'per_million_tokens', source_url: 'https://developers.openai.com/api/docs/pricing.md',
  version: 'official-version', checked_at: '2026-11-29T13:00:00Z', updated_at: '2026-11-29T12:00:00Z', status: 'ok', last_error: '', check_interval_seconds: 600, notes: [], usage_coverage: [],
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
afterEach(() => { wrappers.splice(0).forEach(w => w.unmount()); vi.useRealTimers(); vi.restoreAllMocks() })

describe('platform pricing', () => {
  it('shows actual provenance, nullable prices, model details and search', async () => {
    const wrapper = render()
    await flushPromises()
    expect(wrapper.text()).toContain('OpenAI 官方')
    expect(wrapper.text()).toContain('上游内置 · 兜底')
    expect(wrapper.text()).toContain('暂无价格')
    expect(wrapper.text()).not.toContain('gpt-fallback')
    await wrapper.get('select').setValue('upstream_builtin')
    await wrapper.findAll('button').find(b => b.text() === '上游内置 · 兜底')!.trigger('click')
    expect(wrapper.text()).toContain('官方当前价目表没有该型号')
    expect(wrapper.text()).toContain('builtin-version')
    const fallbackRow = wrapper.findAll('tr').find(row => row.text().includes('gpt-fallback'))!
    expect(fallbackRow.findAll('td')[1].text()).toBe('0')
    expect(fallbackRow.findAll('td')[3].text()).toBe('—')
    await wrapper.get('select').setValue('openai_official')
    await wrapper.get('input[type=search]').setValue('gpt-6-astra')
    expect(wrapper.text()).not.toContain('gpt-fallback')
    await wrapper.get('input[type=search]').setValue('nonexistent')
    expect(wrapper.text()).toContain('没有匹配的模型价格')
  })

  it('searches aliases only within the selected effective source', async () => {
    const data = fixture()
    data.models[0].aliases = ['team-chat']
    vi.mocked(getPlatformPricing).mockResolvedValue(data)
    const wrapper = render()
    await flushPromises()
    await wrapper.get('input[type=search]').setValue('TEAM-chat')
    expect(wrapper.text()).toContain('gpt-6-astra')
    expect(wrapper.text()).toContain('对外别名')
    await wrapper.get('select').setValue('upstream_builtin')
    expect(wrapper.text()).not.toContain('gpt-6-astra')
    expect(wrapper.text()).toContain('没有匹配的模型价格')
    await wrapper.get('input[type=search]').setValue('')
    expect(wrapper.text()).toContain('gpt-fallback')
    await wrapper.get('select').setValue('unpriced')
    expect(wrapper.text()).toContain('gpt-unknown')
    expect(wrapper.text()).not.toContain('gpt-fallback')
    expect(wrapper.find('tbody tr').findAll('td').slice(1, 4).map(cell => cell.text())).toEqual(['—', '—', '—'])
  })

  it('offers only effective sources and removes a fallback selection after official coverage arrives', async () => {
    const data = fixture()
    data.models = [data.models[1]]
    vi.mocked(getPlatformPricing).mockResolvedValue(data)
    const wrapper = render()
    await flushPromises()
    expect(wrapper.findAll('option').map(option => option.attributes('value'))).toEqual(['upstream_builtin'])
    const refreshed = fixture()
    refreshed.models = [refreshed.models[0]]
    vi.mocked(refreshPlatformPricing).mockResolvedValue(refreshed)
    await wrapper.findAll('button').find(button => button.text() === '检查官方价格更新')!.trigger('click')
    await flushPromises()
    expect(wrapper.findAll('option').map(option => option.attributes('value'))).toEqual(['openai_official'])
    expect(wrapper.text()).toContain('gpt-6-astra')
    expect(wrapper.text()).not.toContain('gpt-fallback')
  })

  it('distinguishes an empty in-use set from a search miss and explains coverage without listing defaults', async () => {
    vi.mocked(getPlatformPricing).mockResolvedValue({ ...fixture(), models: [], usage_coverage: [
      { account_id: 11, account_name: '开放账号', reason: 'open_model_set' },
      { account_id: 12, account_name: '目录同步中', reason: 'catalog_pending' }
    ] })
    const wrapper = render()
    await flushPromises()
    expect(wrapper.text()).toContain('暂无可确认的在用 OpenAI 型号')
    expect(wrapper.text()).toContain('2 个账号的型号覆盖说明')
    expect(wrapper.text()).toContain('独立消耗记录中已用且当前仍获准')
    expect(wrapper.text()).toContain('账号上游模型目录尚未就绪')
    expect(wrapper.get('select').attributes('disabled')).toBeDefined()
    expect(wrapper.text()).not.toContain('gpt-6-astra')
    expect(wrapper.text()).not.toContain('上游内置 · 兜底')
  })

  it('retains official provenance on a failed update and recovers', async () => {
    const wrapper = render()
    await flushPromises()
    vi.mocked(refreshPlatformPricing).mockResolvedValue({ ...fixture(), status: 'error', last_error: 'HTTP 503' })
    await wrapper.findAll('button').find(b => b.text() === '检查官方价格更新')!.trigger('click')
    await flushPromises()
    expect(wrapper.get('[role=alert]').text()).toContain('继续使用最近成功保存的官方价目表')
    expect(wrapper.text()).toContain('OpenAI 官方')
    vi.mocked(refreshPlatformPricing).mockResolvedValue(fixture())
    await wrapper.findAll('button').find(b => b.text() === '检查官方价格更新')!.trigger('click')
    await flushPromises()
    expect(wrapper.find('[role=alert]').exists()).toBe(false)
    expect(wrapper.text()).toContain('官方价目表已更新')
  })

  it('offers retry on request failure and distinguishes lack of an official cache', async () => {
    vi.mocked(getPlatformPricing).mockRejectedValueOnce(new Error('network unavailable'))
    const wrapper = render()
    await flushPromises()
    expect(wrapper.find('[role=alert]').exists()).toBe(true)
    vi.mocked(getPlatformPricing).mockResolvedValue({ ...fixture(), version: '', status: 'error', last_error: 'HTTP 403', updated_at: null })
    await wrapper.findAll('button').find(b => b.text() === '重新加载')!.trigger('click')
    await flushPromises()
    expect(wrapper.text()).toContain('官方价目表暂不可用')
  })

  it('disables duplicate updates and aborts requests when leaving the page', async () => {
    const wrapper = render()
    await flushPromises()
    vi.mocked(refreshPlatformPricing).mockImplementation(() => new Promise(() => {}))
    const button = wrapper.findAll('button').find(b => b.text() === '检查官方价格更新')!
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
    expect(wrapper.text()).toContain('正在检查官方价目表')
    await vi.advanceTimersByTimeAsync(2000)
    await flushPromises()
    expect(wrapper.text()).toContain('官方价目表已更新')
    await vi.advanceTimersByTimeAsync(2000)
    expect(getPlatformPricing).toHaveBeenCalledTimes(2)
  })

  it('reads the server cache when visible, retaining search and expansion without requesting an official update', async () => {
    const wrapper = render()
    await flushPromises()
    await wrapper.get('input[type=search]').setValue('gpt-6-astra')
    await wrapper.findAll('button').find(button => button.text() === 'gpt-6-astra')!.trigger('click')
    const next = fixture()
    next.models[0].rates[0].input = 11
    vi.mocked(getPlatformPricing).mockResolvedValue(next)
    const visibility = vi.spyOn(document, 'visibilityState', 'get').mockReturnValue('hidden')
    document.dispatchEvent(new Event('visibilitychange'))
    await flushPromises()
    expect(getPlatformPricing).toHaveBeenCalledTimes(1)
    visibility.mockReturnValue('visible')
    document.dispatchEvent(new Event('visibilitychange'))
    await flushPromises()
    expect(getPlatformPricing).toHaveBeenCalledTimes(2)
    expect(refreshPlatformPricing).not.toHaveBeenCalled()
    expect(wrapper.get<HTMLInputElement>('input[type=search]').element.value).toBe('gpt-6-astra')
    expect(wrapper.findAll('button').find(button => button.text() === 'gpt-6-astra')!.attributes('aria-expanded')).toBe('true')
    expect(wrapper.text()).toContain('11')
  })

  it('retains the last catalog when visibility refresh fails and removes the listener on unmount', async () => {
    const wrapper = render()
    await flushPromises()
    vi.mocked(getPlatformPricing).mockRejectedValue(new Error('offline'))
    vi.spyOn(document, 'visibilityState', 'get').mockReturnValue('visible')
    document.dispatchEvent(new Event('visibilitychange'))
    await flushPromises()
    expect(wrapper.text()).toContain('gpt-6-astra')
    expect(wrapper.get('[role=alert]').text()).toContain('offline')
    wrapper.unmount()
    document.dispatchEvent(new Event('visibilitychange'))
    await flushPromises()
    expect(getPlatformPricing).toHaveBeenCalledTimes(2)
    expect(refreshPlatformPricing).not.toHaveBeenCalled()
  })

  it('does not publish or restart polling after an aborted read resolves', async () => {
    vi.useFakeTimers()
    let resolve!: (value: PlatformPricingCatalog) => void
    vi.mocked(getPlatformPricing).mockReturnValue(new Promise(done => { resolve = done }))
    const wrapper = render()
    wrapper.unmount()
    resolve({ ...fixture(), status: 'updating' })
    await flushPromises()
    await vi.advanceTimersByTimeAsync(10000)
    expect(getPlatformPricing).toHaveBeenCalledTimes(1)
  })

  it('ignores visibility notifications while a read or manual refresh is in progress', async () => {
    let resolveRead!: (value: PlatformPricingCatalog) => void
    vi.mocked(getPlatformPricing).mockReturnValueOnce(new Promise(done => { resolveRead = done }))
    const wrapper = render()
    vi.spyOn(document, 'visibilityState', 'get').mockReturnValue('visible')
    document.dispatchEvent(new Event('visibilitychange'))
    await flushPromises()
    expect(getPlatformPricing).toHaveBeenCalledTimes(1)
    resolveRead(fixture())
    await flushPromises()
    let resolveRefresh!: (value: PlatformPricingCatalog) => void
    vi.mocked(refreshPlatformPricing).mockReturnValueOnce(new Promise(done => { resolveRefresh = done }))
    await wrapper.findAll('button').find(button => button.text() === '检查官方价格更新')!.trigger('click')
    document.dispatchEvent(new Event('visibilitychange'))
    await flushPromises()
    expect(getPlatformPricing).toHaveBeenCalledTimes(1)
    expect(refreshPlatformPricing).toHaveBeenCalledTimes(1)
    resolveRefresh(fixture())
    await flushPromises()
    document.dispatchEvent(new Event('visibilitychange'))
    await flushPromises()
    expect(getPlatformPricing).toHaveBeenCalledTimes(2)
    expect(refreshPlatformPricing).toHaveBeenCalledTimes(1)
  })
})
