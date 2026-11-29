import { afterEach, beforeEach, expect, it, vi } from 'vitest'
import { enableAutoUnmount, flushPromises, shallowMount } from '@vue/test-utils'
import AvailableChannelsView from '../AvailableChannelsView.vue'

const api = vi.hoisted(() => ({ channels: vi.fn(), rates: vi.fn() }))
vi.mock('@/api/channels', () => ({ default: { getAvailable: api.channels } }))
vi.mock('@/api/groups', () => ({ default: { getUserGroupRates: api.rates } }))
vi.mock('vue-i18n', async (original) => ({ ...await original<typeof import('vue-i18n')>(), useI18n: () => ({ t: (key: string) => key }) }))
const rows = [{ name: 'Saved channel', description: 'saved', platforms: [{ platform: 'openai', groups: [], supported_models: [] }] }]
function mountPage() {
  return shallowMount(AvailableChannelsView, { global: { stubs: {
    AppLayout: { template: '<main><slot /></main>' },
    TablePageLayout: { template: '<div><slot name="filters" /><slot name="table" /></div>' },
  } } })
}
function deferred() {
  let resolve!: (value: unknown) => void
  let reject!: (error: Error) => void
  const promise = new Promise((yes, no) => { resolve = yes; reject = no })
  return { promise, resolve, reject }
}
enableAutoUnmount(afterEach)
beforeEach(() => {
  vi.resetAllMocks()
  vi.spyOn(console, 'error').mockImplementation(() => {})
  api.channels.mockResolvedValue(rows)
  api.rates.mockResolvedValue({ 7: 0.5 })
})
afterEach(() => vi.restoreAllMocks())

it('publishes channels before rates complete and distinguishes failure from a successful empty map', async () => {
  const pending = deferred()
  api.rates.mockReturnValueOnce(pending.promise)
  const page = mountPage()
  await flushPromises()
  const table = page.findComponent({ name: 'AvailableChannelsTable' })
  expect(table.props()).toMatchObject({ rows, loading: false, userGroupRates: null })
  pending.reject(new Error('rates unavailable'))
  await flushPromises()
  expect(table.props('userGroupRates')).toBeNull()
  expect(page.text()).toContain('availableChannels.ratesLoadFailed')
  await page.get('button').trigger('click')
  await flushPromises()
  expect(table.props('userGroupRates')).toEqual({ 7: 0.5 })
  api.rates.mockRejectedValueOnce(new Error('refresh failed'))
  await page.get('button').trigger('click')
  await flushPromises()
  expect(table.props('userGroupRates')).toEqual({ 7: 0.5 })
  expect(page.text()).toContain('availableChannels.ratesRefreshFailed')
  api.rates.mockResolvedValueOnce({})
  await page.get('button').trigger('click')
  await flushPromises()
  expect(table.props('userGroupRates')).toEqual({})
  expect(page.find('[role="alert"]').exists()).toBe(false)
})

it('updates rates while channels are pending or fail and preserves channel snapshots', async () => {
  const page = mountPage()
  await flushPromises()
  const pending = deferred()
  api.channels.mockReturnValueOnce(pending.promise)
  api.rates.mockResolvedValueOnce({ 7: 0 })
  await page.get('button').trigger('click')
  await flushPromises()
  const table = page.findComponent({ name: 'AvailableChannelsTable' })
  expect(table.props()).toMatchObject({ rows, loading: false, userGroupRates: { 7: 0 } })
  pending.reject(new Error('channels failed'))
  await flushPromises()
  expect(table.props('rows')).toEqual(rows)
  expect(page.text()).toContain('availableChannels.refreshFailed')
  api.channels.mockResolvedValueOnce([])
  await page.get('button').trigger('click')
  await flushPromises()
  expect(table.props('rows')).toEqual([])
  expect(page.find('[role="alert"]').exists()).toBe(false)
})

it('distinguishes initial channel failure from empty data and supports search after recovery', async () => {
  api.channels.mockRejectedValueOnce(new Error('first read'))
  const page = mountPage()
  await flushPromises()
  const table = page.findComponent({ name: 'AvailableChannelsTable' })
  expect(table.props('emptyLabel')).toBe('availableChannels.loadFailed')
  await page.get('button').trigger('click')
  await flushPromises()
  await page.get('input').setValue('missing')
  expect(table.props('rows')).toEqual([])
  await page.get('input').setValue('openai')
  expect(table.props('rows')).toEqual(rows)
})

it.each(['success', 'failure'])('ignores stale %s after a newer visibility refresh', async (outcome) => {
  const staleChannels = deferred(), staleRates = deferred()
  api.channels.mockReturnValueOnce(staleChannels.promise)
  api.rates.mockReturnValueOnce(staleRates.promise)
  const page = mountPage()
  await flushPromises()
  vi.spyOn(document, 'visibilityState', 'get').mockReturnValue('visible')
  document.dispatchEvent(new Event('visibilitychange'))
  await flushPromises()
  if (outcome === 'success') {
    staleChannels.resolve([])
    staleRates.resolve({ 7: 999 })
  } else {
    staleChannels.reject(new Error('late'))
    staleRates.reject(new Error('late'))
  }
  await flushPromises()
  expect(page.findComponent({ name: 'AvailableChannelsTable' }).props()).toMatchObject({ rows, userGroupRates: { 7: 0.5 } })
  expect(page.find('[role="alert"]').exists()).toBe(false)
  expect(page.get('button').attributes('disabled')).toBeUndefined()
})

it('keeps the latest loading state when a superseded request finishes', async () => {
  const older = deferred(), newer = deferred()
  api.channels.mockReturnValueOnce(older.promise).mockReturnValueOnce(newer.promise)
  const page = mountPage()
  await flushPromises()
  vi.spyOn(document, 'visibilityState', 'get').mockReturnValue('visible')
  document.dispatchEvent(new Event('visibilitychange'))
  older.reject(new Error('old'))
  await flushPromises()
  expect(page.findComponent({ name: 'AvailableChannelsTable' }).props('loading')).toBe(true)
  expect(page.get('button').attributes('disabled')).toBeDefined()
  expect(page.find('[role="alert"]').exists()).toBe(false)
  newer.resolve(rows)
  await flushPromises()
  expect(page.get('button').attributes('disabled')).toBeUndefined()
})

it.each(['success', 'failure'])('invalidates channel and rate %s after leaving the page', async (outcome) => {
  const pendingChannels = deferred(), pendingRates = deferred()
  api.channels.mockReturnValueOnce(pendingChannels.promise)
  api.rates.mockReturnValueOnce(pendingRates.promise)
  const page = mountPage()
  await flushPromises()
  const state = page.vm as unknown as { channels: unknown, userGroupRates: unknown, channelsFailed: boolean, ratesFailed: boolean }
  page.unmount()
  if (outcome === 'success') {
    pendingChannels.resolve(rows)
    pendingRates.resolve({ 7: 999 })
  } else {
    pendingChannels.reject(new Error('late'))
    pendingRates.reject(new Error('late'))
  }
  await flushPromises()
  expect(state.channels).toBeNull()
  expect(state.userGroupRates).toBeNull()
  expect([state.channelsFailed, state.ratesFailed]).toEqual([false, false])
})
