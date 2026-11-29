import { beforeEach, describe, expect, it, vi } from 'vitest'
import { ref } from 'vue'
import type { OpsDashboardOverview } from '@/api/admin/ops'
import { flushPromises, mount, shallowMount } from '@vue/test-utils'
import OpsDashboardHeader from '../OpsDashboardHeader.vue'
import OpsRequestDetailsModal from '../OpsRequestDetailsModal.vue'
import { resetAccountNameCacheForTests } from '../../utils/accountNameMap'

const { listRequestDetails, listAccounts, viewport } = vi.hoisted(() => ({
  listRequestDetails: vi.fn(),
  listAccounts: vi.fn(),
  viewport: { desktop: true },
}))

vi.mock('@vueuse/core', () => ({ useMediaQuery: () => ref(viewport.desktop) }))
vi.mock('@/api/admin/ops', () => ({ opsAPI: { listRequestDetails } }))
vi.mock('@/api/admin/accounts', () => ({ accountsAPI: { list: listAccounts } }))
vi.mock('@/api', () => ({ adminAPI: { groups: { getAll: vi.fn().mockResolvedValue([]) } } }))
vi.mock('@/stores', () => ({
  useAppStore: () => ({ showError: vi.fn() }),
  useAdminSettingsStore: () => ({ opsRealtimeMonitoringEnabled: false }),
}))
vi.mock('@/composables/useClipboard', () => ({ useClipboard: () => ({ copyToClipboard: vi.fn() }) }))
vi.mock('vue-i18n', async (importOriginal) => ({
  ...await importOriginal<typeof import('vue-i18n')>(),
  useI18n: () => ({ t: (key: string) => key, locale: ref('zh-CN') }),
}))

async function openDetails(metric?: 'ttft') {
  const wrapper = mount(OpsRequestDetailsModal, {
    props: { modelValue: false, timeRange: '1h', preset: { title: 'Details', metric } },
    global: { stubs: { BaseDialog: { template: '<div><slot /></div>' }, Pagination: true } },
  })
  await wrapper.setProps({ modelValue: true })
  await flushPromises()
  return wrapper
}

describe('Ops request latency details', () => {
  beforeEach(() => {
    vi.clearAllMocks()
    resetAccountNameCacheForTests()
    viewport.desktop = true
    listRequestDetails.mockResolvedValue({
      items: [
        { kind: 'success', created_at: '2026-09-10T00:00:00Z', duration_ms: 12000, first_token_ms: 800, account_id: 101 },
        { kind: 'success', created_at: '2026-09-10T00:00:01Z', duration_ms: 9000, first_token_ms: 0, account_id: 102 },
        { kind: 'success', created_at: '2026-09-10T00:00:02Z', duration_ms: 5000, first_token_ms: null, account_id: 999 },
      ],
      total: 3,
    })
    listAccounts.mockResolvedValue({
      items: [
        { id: 101, name: 'acc-alpha' },
        { id: 102, name: 'acc-beta' },
      ],
      total: 2,
    })
  })

  it('opens details for the dashboard’s TTFT samples', async () => {
    const overview = {
      start_time: '2026-09-10T00:00:00Z',
      end_time: '2026-09-10T01:00:00Z',
      request_count_total: 1,
      delivery: { seconds: 3600, unit: 'char', output: 0, rate: { avg: 0 }, ttft: { p99_ms: 800 }, speed: { sample_count: 0 } },
    } as OpsDashboardOverview
    const wrapper = shallowMount(OpsDashboardHeader, {
      props: { overview, platform: '', groupId: null, timeRange: '1h', queryMode: 'auto', loading: false, lastUpdated: null },
    })
    await flushPromises()
    const button = wrapper.findAll('button').find((item) =>
      item.text() === 'admin.ops.requestDetails.details' &&
      item.element.parentElement?.textContent?.includes('TTFT'),
    )
    expect(button).toBeDefined()
    await button!.trigger('click')
    expect(wrapper.emitted('openRequestDetails')).toEqual([[
      { title: 'admin.ops.ttftLabel', metric: 'ttft' },
    ]])
    wrapper.unmount()
  })

  it.each([true, false])('shows TTFT rather than total duration (desktop: %s)', async (desktop) => {
    viewport.desktop = desktop
    const wrapper = await openDetails('ttft')
    expect(listRequestDetails).toHaveBeenCalledWith(expect.objectContaining({ metric: 'ttft', sort: 'created_at_desc' }))
    expect(wrapper.text()).toContain('admin.ops.ttftLabel')
    expect(wrapper.text()).toContain('800 ms')
    expect(wrapper.text()).toContain('0 ms')
    expect(wrapper.text()).not.toContain('12000 ms')
    expect(wrapper.text()).not.toContain('9000 ms')
    expect(wrapper.text()).not.toContain('5000 ms')
    if (desktop) expect(wrapper.findAll('tbody tr')[2].findAll('td')[5].text()).toBe('-')
    else expect(wrapper.text()).toContain('admin.ops.ttftLabel: -')
    wrapper.unmount()
  })

  it('shows account names with id fallback in the account column', async () => {
    const wrapper = await openDetails('ttft')
    expect(wrapper.text()).toContain('admin.ops.requestDetails.table.account')
    const accountCells = wrapper.findAll('tbody tr').map(tr => tr.findAll('td')[4].text())
    expect(accountCells).toEqual(['acc-alpha', 'acc-beta', '#999'])
    // 999 不在账号映射里，应触发一次强制刷新重建缓存
    expect(listAccounts).toHaveBeenCalledTimes(2)
    wrapper.unmount()
  })

  it('keeps total duration for duration details', async () => {
    const wrapper = await openDetails()
    expect(listRequestDetails).toHaveBeenCalledWith(expect.objectContaining({ sort: 'created_at_desc' }))
    expect(wrapper.text()).toContain('admin.ops.requestDetails.table.duration')
    expect(wrapper.text()).toContain('12000 ms')
    expect(wrapper.text()).not.toContain('800 ms')
    await wrapper.get('thead th:nth-child(6) button').trigger('click')
    expect(listRequestDetails).toHaveBeenLastCalledWith(expect.objectContaining({ sort: 'duration_desc' }))
    wrapper.unmount()
  })

  it('sorts the complete TTFT result on the server and keeps the sort across pagination and detail return', async () => {
    const wrapper = await openDetails('ttft')
    const pagination = () => wrapper.getComponent({ name: 'Pagination' })
    const timeHeader = () => wrapper.get('thead th:first-child')
    const latencyHeader = () => wrapper.get('thead th:nth-child(6)')

    expect(timeHeader().attributes('aria-sort')).toBe('descending')
    await timeHeader().get('button').trigger('click')
    await flushPromises()
    expect(timeHeader().attributes('aria-sort')).toBe('ascending')
    expect(listRequestDetails).toHaveBeenLastCalledWith(expect.objectContaining({ metric: 'ttft', sort: 'created_at_asc', page: 1 }))

    pagination().vm.$emit('update:page', 2)
    await flushPromises()
    expect(listRequestDetails).toHaveBeenLastCalledWith(expect.objectContaining({ metric: 'ttft', sort: 'created_at_asc', page: 2 }))

    await latencyHeader().get('button').trigger('click')
    await flushPromises()
    expect(latencyHeader().attributes('aria-sort')).toBe('descending')
    expect(listRequestDetails).toHaveBeenLastCalledWith(expect.objectContaining({ metric: 'ttft', sort: 'ttft_desc', page: 1 }))
    await latencyHeader().get('button').trigger('click')
    await flushPromises()
    expect(latencyHeader().attributes('aria-sort')).toBe('ascending')
    expect(listRequestDetails).toHaveBeenLastCalledWith(expect.objectContaining({ metric: 'ttft', sort: 'ttft_asc', page: 1 }))

    await wrapper.setProps({ modelValue: false })
    await wrapper.setProps({ modelValue: true, resumeState: true })
    expect(latencyHeader().attributes('aria-sort')).toBe('ascending')
    await wrapper.setProps({ modelValue: false, resumeState: false })
    await wrapper.setProps({ modelValue: true })
    await flushPromises()
    expect(timeHeader().attributes('aria-sort')).toBe('descending')
    expect(listRequestDetails).toHaveBeenLastCalledWith(expect.objectContaining({ metric: 'ttft', sort: 'created_at_desc', page: 1 }))
    wrapper.unmount()
  })
})
