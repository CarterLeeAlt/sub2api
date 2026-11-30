import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { enableAutoUnmount, flushPromises, mount } from '@vue/test-utils'
import type { Component } from 'vue'
import ModelDistributionChart from '../ModelDistributionChart.vue'
import GroupDistributionChart from '../GroupDistributionChart.vue'
import EndpointDistributionChart from '../EndpointDistributionChart.vue'
import UserBreakdownSubTable from '../UserBreakdownSubTable.vue'

const getUserBreakdown = vi.hoisted(() => vi.fn())
vi.mock('@/api/admin/dashboard', () => ({ getUserBreakdown }))
vi.mock('vue-i18n', () => ({ useI18n: () => ({ t: (key: string) => key }) }))
vi.mock('vue-chartjs', () => ({ Doughnut: { template: '<div />' } }))
enableAutoUnmount(afterEach)
beforeEach(() => vi.clearAllMocks())

const stats = { requests: 3, input_tokens: 10, output_tokens: 10, cache_creation_tokens: 0, cache_read_tokens: 0, total_tokens: 20, actual_cost: 1, cost: 2 }
const cases = [
  { name: 'model', component: ModelDistributionChart, props: { modelStats: ['a', 'b'].map(model => ({ ...stats, model })) }, field: 'model', values: ['a', 'b'] },
  { name: 'group', component: GroupDistributionChart, props: { groupStats: [1, 2].map(group_id => ({ ...stats, group_id, group_name: `Group ${group_id}` })) }, field: 'group_id', values: [1, 2] },
  { name: 'endpoint', component: EndpointDistributionChart, props: { endpointStats: ['/a', '/b'].map(endpoint => ({ ...stats, endpoint })) }, field: 'endpoint', values: ['/a', '/b'] },
]

function deferred() {
  let resolve!: (result: { users: unknown[] }) => void
  let reject!: (error: Error) => void
  const promise = new Promise<{ users: unknown[] }>((done, fail) => { resolve = done; reject = fail })
  return { promise, resolve, reject }
}
const user = (email: string) => ({ user_id: 1, email, requests: 1, total_tokens: 10, actual_cost: 1, cost: 1 })

describe.each(cases)('$name breakdown interactions', ({ component, props, field, values }) => {
  const create = () => mount(component as Component, {
    props: { ...props, startDate: '2026-01-01', endDate: '2026-01-02' },
  })

  it('keeps the selected row loading until its own request finishes and ignores older results', async () => {
    const first = deferred()
    const second = deferred()
    getUserBreakdown.mockReturnValueOnce(first.promise).mockReturnValueOnce(second.promise)
    const wrapper = create()
    await wrapper.findAll('tbody button')[0].trigger('click')
    await wrapper.findAll('tbody button')[1].trigger('click')
    expect(getUserBreakdown.mock.calls.map(([params]) => params[field])).toEqual(values)
    first.resolve({ users: [user('old@example.com')] })
    await flushPromises()
    expect(wrapper.getComponent(UserBreakdownSubTable).props('loading')).toBe(true)
    expect(wrapper.text()).not.toContain('old@example.com')
    second.resolve({ users: [user('current@example.com')] })
    await flushPromises()
    expect(wrapper.text()).toContain('current@example.com')
    expect(wrapper.getComponent(UserBreakdownSubTable).props('loading')).toBe(false)
  })

  it('does not let an older failure replace a newer successful result', async () => {
    const first = deferred()
    getUserBreakdown.mockReturnValueOnce(first.promise).mockResolvedValueOnce({ users: [user('current@example.com')] })
    const wrapper = create()
    await wrapper.findAll('tbody button')[0].trigger('click')
    await wrapper.findAll('tbody button')[1].trigger('click')
    await flushPromises()
    first.reject(new Error('older request failed'))
    await flushPromises()
    expect(wrapper.text()).toContain('current@example.com')
    expect(wrapper.find('[role="alert"]').exists()).toBe(false)
  })

  it('shows a load error distinctly from an empty result and can retry by reopening', async () => {
    getUserBreakdown.mockRejectedValueOnce(new Error('offline')).mockResolvedValueOnce({ users: [] })
    const wrapper = create()
    await wrapper.findAll('tbody button')[0].trigger('click')
    await flushPromises()
    expect(wrapper.get('[role="alert"]').text()).toBe('admin.dashboard.failedToLoad')
    expect(wrapper.text()).not.toContain('admin.dashboard.noDataAvailable')
    await wrapper.findAll('tbody button')[0].trigger('click')
    await wrapper.findAll('tbody button')[0].trigger('click')
    await flushPromises()
    expect(wrapper.find('[role="alert"]').exists()).toBe(false)
    expect(wrapper.text()).toContain('admin.dashboard.noDataAvailable')
  })

  it.each(['endDate', 'filters', 'enableBreakdown'])('invalidates open detail when %s changes', async key => {
    const pending = deferred()
    getUserBreakdown.mockReturnValueOnce(pending.promise)
    const wrapper = create()
    await wrapper.findAll('tbody button')[0].trigger('click')
    await wrapper.setProps({ [key]: key === 'endDate' ? '2026-01-03' : key === 'filters' ? { user_id: 3 } : false })
    pending.resolve({ users: [user('old@example.com')] })
    await flushPromises()
    expect(wrapper.findComponent(UserBreakdownSubTable).exists()).toBe(false)
    expect(wrapper.text()).not.toContain('old@example.com')
  })

  it('invalidates a collapsed request before the same row is reopened', async () => {
    const old = deferred()
    getUserBreakdown.mockReturnValueOnce(old.promise).mockResolvedValueOnce({ users: [user('new@example.com')] })
    const wrapper = create()
    await wrapper.findAll('tbody button')[0].trigger('click')
    await wrapper.findAll('tbody button')[0].trigger('click')
    await wrapper.findAll('tbody button')[0].trigger('click')
    await flushPromises()
    old.resolve({ users: [user('old@example.com')] })
    await flushPromises()
    expect(wrapper.text()).toContain('new@example.com')
    expect(wrapper.text()).not.toContain('old@example.com')
  })
})
