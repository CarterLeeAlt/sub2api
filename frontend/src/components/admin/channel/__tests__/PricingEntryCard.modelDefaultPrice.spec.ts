import { flushPromises, shallowMount } from '@vue/test-utils'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { reactive } from 'vue'
import PricingEntryCard from '../PricingEntryCard.vue'
import type { PricingFormEntry } from '../types'
import channelsAPI from '@/api/admin/channels'
import type { ModelDefaultPricing } from '@/api/admin/channels'

vi.mock('@/api/admin/channels', () => ({
  default: { getModelDefaultPricing: vi.fn() },
}))

vi.mock('vue-i18n', async importOriginal => ({
  ...await importOriginal<typeof import('vue-i18n')>(),
  useI18n: () => ({ t: (key: string) => key }),
}))

const getModelDefaultPricing = vi.mocked(channelsAPI.getModelDefaultPricing)

function createEntry(models: string[] = []): PricingFormEntry {
  return {
    models,
    billing_mode: 'token',
    input_price: null,
    output_price: null,
    cache_write_price: null,
    cache_read_price: null,
    fast_multiplier: null,
    flex_multiplier: null,
    ultrafast_multiplier: null,
    reasoning_effort_multipliers: null,
    image_input_price: null,
    image_output_price: null,
    per_request_price: null,
    intervals: [],
    time_pricing: {
      timezone: 'Asia/Shanghai',
      weekdays_only: false,
      periods: [],
    },
  }
}

const wrappers: ReturnType<typeof shallowMount>[] = []
function renderEntry(entry = createEntry(), platform = 'openai') {
  const state = reactive(entry)
  const wrapper = shallowMount(PricingEntryCard, {
    props: { entry: state, platform, onUpdate: updated => Object.assign(state, updated) },
  })
  wrappers.push(wrapper)
  return wrapper
}

function addModels(entry: PricingFormEntry, models: string[]) {
  const wrapper = renderEntry(entry)
  wrapper.findComponent({ name: 'ModelTagInput' }).vm.$emit('update:models', models)
  return wrapper
}

const emittedEntries = (wrapper: ReturnType<typeof shallowMount>) =>
  (wrapper.emitted('update') ?? []).map(e => e[0] as PricingFormEntry)

afterEach(() => wrappers.splice(0).forEach(wrapper => wrapper.unmount()))

function delayedPricing() {
  let resolve!: (result: ModelDefaultPricing) => void
  let reject!: (error: Error) => void
  const promise = new Promise<ModelDefaultPricing>((yes, no) => { resolve = yes; reject = no })
  getModelDefaultPricing.mockReturnValueOnce(promise)
  return { resolve, reject }
}

const prices: ModelDefaultPricing = {
  found: true, input_price: 3e-6, output_price: 15e-6,
  cache_write_price: 4e-6, cache_write_1h_price: 5e-6, cache_write_12h_price: 6e-6,
  cache_read_price: 1e-6, image_input_price: 8e-6, image_output_price: 9e-6,
  reasoning_effort_multipliers: { high: 2 },
  source: 'openai_official', version: 'snapshot-current', service_tier: 'standard', context: 'short',
}

function setModels(wrapper: ReturnType<typeof shallowMount>, models: string[]) {
  wrapper.findComponent({ name: 'ModelTagInput' }).vm.$emit('update:models', models)
}

describe('PricingEntryCard default price auto-fill', () => {
  beforeEach(() => {
    vi.clearAllMocks()
    getModelDefaultPricing.mockResolvedValue({ found: true, input_price: 3e-6, output_price: 15e-6 })
  })

  it('auto-fills the default price when a model is added to an empty entry', async () => {
    const wrapper = addModels(createEntry(), ['claude-opus-4-8'])
    await flushPromises()

    expect(getModelDefaultPricing).toHaveBeenCalledTimes(1)
    expect(getModelDefaultPricing).toHaveBeenCalledWith('claude-opus-4-8', 'openai')
    expect(emittedEntries(wrapper).at(-1)).toMatchObject({
      models: ['claude-opus-4-8'],
      input_price: 3,
      output_price: 15,
    })
  })

  it('does not overwrite prices when appending a model to an entry that already has one', async () => {
    const entry = createEntry(['claude-opus-4-7'])
    const wrapper = addModels(entry, ['claude-opus-4-7', 'claude-opus-4-8'])
    await flushPromises()

    expect(getModelDefaultPricing).not.toHaveBeenCalled()
    expect(emittedEntries(wrapper).at(-1)).toMatchObject({
      models: ['claude-opus-4-7', 'claude-opus-4-8'],
    })
    for (const emitted of emittedEntries(wrapper)) {
      expect(emitted.input_price).toBeNull()
      expect(emitted.output_price).toBeNull()
      expect(emitted.cache_write_price).toBeNull()
      expect(emitted.cache_read_price).toBeNull()
    }
  })

  it('does not auto-fill a shared price when several models are added to an empty entry at once', async () => {
    const wrapper = addModels(createEntry(), ['claude-opus-4-7', 'claude-opus-4-8'])
    await flushPromises()

    expect(getModelDefaultPricing).not.toHaveBeenCalled()
    expect(emittedEntries(wrapper).at(-1)).toMatchObject({
      models: ['claude-opus-4-7', 'claude-opus-4-8'],
      input_price: null,
      output_price: null,
    })
  })

  it('keeps manual prices untouched when a model is appended', async () => {
    const entry = { ...createEntry(['claude-opus-4-7']), input_price: '1.5' }
    const wrapper = addModels(entry, ['claude-opus-4-7', 'claude-opus-4-8'])
    await flushPromises()

    expect(getModelDefaultPricing).not.toHaveBeenCalled()
    for (const emitted of emittedEntries(wrapper)) {
      expect(emitted.input_price).toBe('1.5')
    }
  })

  it.each([
    ['input_price', 'inputPrice', 'openai'], ['output_price', 'outputPrice', 'openai'],
    ['cache_write_price', 'cacheWrite30mPrice', 'openai'], ['cache_write_1h_price', 'cacheWrite1hPrice', 'anthropic'],
    ['cache_write_12h_price', 'cacheWrite12hPrice', 'openai'], ['cache_read_price', 'cacheReadPrice', 'openai'],
    ['image_input_price', 'imageInputPrice', 'openai'], ['image_output_price', 'imageTokenPrice', 'openai'],
  ] as const)('protects edits, zero and explicit clearing of %s while filling untouched fields', async (field, label, platform) => {
    for (const value of ['123', '0', '']) {
      const pending = delayedPricing()
      const wrapper = renderEntry(createEntry(), platform)
      setModels(wrapper, ['model-a'])
      const input = wrapper.findAll('.pricing-default-grid > div')
        .find(element => element.get('label').text() === `admin.channels.form.${label}`)!.get('input')
      await input.setValue('123')
      await input.setValue(value)
      pending.resolve(prices)
      await flushPromises()
      const entry = wrapper.props('entry') as PricingFormEntry
      expect(entry[field]).toBe(value === '' ? null : value)
      expect(entry[field === 'input_price' ? 'output_price' : 'input_price']).toBe(field === 'input_price' ? 15 : 3)
      expect(entry.models).toEqual(['model-a'])
    }
  })

  it('preserves reasoning edits and clearing without suppressing token auto-fill', async () => {
    for (const clear of [false, true]) {
      const pending = delayedPricing()
      const wrapper = renderEntry()
      setModels(wrapper, ['model-a'])
      await wrapper.get('[data-reasoning-effort="high"]').setValue('0.5')
      if (clear) await wrapper.get('[data-testid="reasoning-effort-multipliers"] button').trigger('click')
      pending.resolve(prices)
      await flushPromises()
      expect(wrapper.props('entry').reasoning_effort_multipliers).toEqual(clear ? null : { high: '0.5' })
      expect(wrapper.props('entry').input_price).toBe(3)
    }
  })

  it.each(['append', 'remove', 'append then remove', 'mode', 'mode round trip', 'platform round trip', 'replacement', 'remove entry', 'unmount'])(
    'discards delayed prices after %s', async operation => {
      const pending = delayedPricing()
      const wrapper = renderEntry()
      setModels(wrapper, ['model-a'])
      if (operation === 'append' || operation === 'append then remove') setModels(wrapper, ['model-a', 'model-b'])
      if (operation === 'remove') setModels(wrapper, [])
      if (operation === 'append then remove') setModels(wrapper, ['model-a'])
      if (operation.startsWith('mode')) {
        wrapper.findComponent({ name: 'Select' }).vm.$emit('update:modelValue', 'image')
        if (operation === 'mode round trip') wrapper.findComponent({ name: 'Select' }).vm.$emit('update:modelValue', 'token')
      }
      if (operation === 'platform round trip') { await wrapper.setProps({ platform: 'anthropic' }); await wrapper.setProps({ platform: 'openai' }) }
      if (operation === 'replacement') await wrapper.setProps({ entry: reactive(createEntry(['model-a'])) })
      if (operation === 'remove entry') await wrapper.get('button').trigger('click')
      if (operation === 'unmount') wrapper.unmount()
      const before = emittedEntries(wrapper).length
      pending.resolve(prices)
      await flushPromises()
      expect(emittedEntries(wrapper)).toHaveLength(before)
      expect(wrapper.find('[data-testid="default-pricing-lookup"]').exists()).toBe(false)
      if (operation === 'append') expect(wrapper.props('entry').models).toEqual(['model-a', 'model-b'])
    })

  it('accepts the latest model request and ignores the older success', async () => {
    const first = delayedPricing()
    const second = delayedPricing()
    const wrapper = renderEntry()
    setModels(wrapper, ['model-a'])
    setModels(wrapper, [])
    setModels(wrapper, ['model-b'])
    second.resolve({ found: true, input_price: 7e-6 })
    await flushPromises()
    first.resolve(prices)
    await flushPromises()
    expect(wrapper.props('entry')).toMatchObject({ models: ['model-b'], input_price: 7, output_price: null })
  })

  it.each(['per_request', 'image', 'video'] as const)('does not auto-fill token prices for %s', async billing_mode => {
    const wrapper = renderEntry({ ...createEntry(), billing_mode })
    setModels(wrapper, ['model-a'])
    await flushPromises()
    expect(getModelDefaultPricing).not.toHaveBeenCalled()
  })

  it.each(['not found', 'failure'])('keeps the draft on %s', async outcome => {
    const pending = delayedPricing()
    const wrapper = renderEntry()
    setModels(wrapper, ['model-a'])
    if (outcome === 'failure') pending.reject(new Error('offline'))
    else pending.resolve({ found: false })
    await flushPromises()
    expect(wrapper.props('entry')).toMatchObject({ models: ['model-a'], input_price: null })
    expect(emittedEntries(wrapper)).toHaveLength(1)
  })

  it('does not overwrite an existing image price when selecting the first model', async () => {
    const wrapper = renderEntry({ ...createEntry(), image_input_price: 0 })
    setModels(wrapper, ['model-a'])
    await flushPromises()
    expect(getModelDefaultPricing).not.toHaveBeenCalled()
    expect(wrapper.props('entry').image_input_price).toBe(0)
  })

  it.each(['openai', 'anthropic', 'antigravity', 'grok', 'zhipu', 'deepseek', undefined])(
    'passes the explicit platform %s without inferring it from the model name', async platform => {
      const wrapper = renderEntry()
      await wrapper.setProps({ platform })
      setModels(wrapper, ['gpt-6-astra'])
      await flushPromises()
      expect(getModelDefaultPricing).toHaveBeenCalledWith('gpt-6-astra', platform)
    })

  it('keeps unavailable fields empty, fills free prices and shows conditional cache provenance without serializing it', async () => {
    getModelDefaultPricing.mockResolvedValueOnce({
      ...prices, input_price: 0, output_price: null, cache_write_price: null,
      cache_write_1h_price: null, cache_write_12h_price: null, cache_read_price: null,
      image_input_price: null, image_output_price: 0, cache_read_endpoints: ['/v1/responses'],
    })
    const wrapper = renderEntry()
    setModels(wrapper, ['gpt-6-astra'])
    await flushPromises()
    expect(wrapper.props('entry')).toMatchObject({ input_price: 0, output_price: null, cache_read_price: null, image_input_price: null, image_output_price: 0 })
    const lookup = wrapper.get('[data-testid="default-pricing-lookup"]')
    expect(lookup.text()).toContain('snapshot-current')
    expect(lookup.text()).toContain('admin.channels.platformPricing.openai_official')
    expect(lookup.text()).toContain('admin.channels.form.defaultPricingCacheEndpoints')
    for (const entry of emittedEntries(wrapper)) {
      expect(entry).not.toHaveProperty('source')
      expect(entry).not.toHaveProperty('version')
      expect(entry).not.toHaveProperty('cache_read_endpoints')
    }
  })

  it.each(['models', 'mode', 'platform', 'replacement', 'removal'])('clears previous query metadata after changing %s', async change => {
    getModelDefaultPricing.mockResolvedValueOnce(prices)
    const wrapper = renderEntry()
    setModels(wrapper, ['gpt-6-astra'])
    await flushPromises()
    expect(wrapper.get('[data-testid="default-pricing-lookup"]').text()).toContain('snapshot-current')
    if (change === 'models') setModels(wrapper, ['gpt-6-astra', 'another-model'])
    if (change === 'mode') wrapper.findComponent({ name: 'Select' }).vm.$emit('update:modelValue', 'image')
    if (change === 'platform') await wrapper.setProps({ platform: 'anthropic' })
    if (change === 'replacement') await wrapper.setProps({ entry: reactive(createEntry(['gpt-6-astra'])) })
    if (change === 'removal') await wrapper.get('button').trigger('click')
    await flushPromises()
    expect(wrapper.find('[data-testid="default-pricing-lookup"]').exists()).toBe(false)
  })

  it('shows unpriced metadata without filling fields when no Standard base price exists', async () => {
    getModelDefaultPricing.mockResolvedValueOnce({ found: false, source: 'unpriced', version: 'snapshot-unpriced', service_tier: 'standard', context: 'short' })
    const wrapper = renderEntry()
    setModels(wrapper, ['unknown-model'])
    await flushPromises()
    expect(wrapper.get('[data-testid="default-pricing-lookup"]').text()).toContain('admin.channels.form.defaultPricingUnavailable')
    expect(wrapper.props('entry').input_price).toBeNull()
    expect(emittedEntries(wrapper)).toHaveLength(1)
  })
})
