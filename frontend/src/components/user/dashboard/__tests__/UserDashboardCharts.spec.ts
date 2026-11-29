import { afterEach, expect, it, vi } from 'vitest'
import { enableAutoUnmount, shallowMount } from '@vue/test-utils'
import UserDashboardCharts from '../UserDashboardCharts.vue'

vi.mock('vue-i18n', async (original) => ({ ...await original<typeof import('vue-i18n')>(), useI18n: () => ({ t: (key: string) => key }) }))
enableAutoUnmount(afterEach)
const props = { loading: false, startDate: '2026-01-01', endDate: '2026-01-02', granularity: 'day', trend: [], models: [], hasSnapshot: false, snapshotLabel: '', matchesQuery: false, failed: true }

it('shows initial failure without presenting an empty chart as a successful query', () => {
  const wrapper = shallowMount(UserDashboardCharts, { props })
  expect(wrapper.get('[role="alert"]').text()).toBe('dashboard.chartsLoadFailed')
  expect(wrapper.findComponent({ name: 'TokenUsageTrend' }).exists()).toBe(false)
  expect(wrapper.text()).not.toContain('dashboard.noDataAvailable')
})

it('keeps chart components mounted while refreshing a saved snapshot and explains query mismatch', async () => {
  const wrapper = shallowMount(UserDashboardCharts, { props: { ...props, hasSnapshot: true, failed: false, matchesQuery: true, snapshotLabel: 'Saved range' } })
  const trend = wrapper.findComponent({ name: 'TokenUsageTrend' })
  const instance = trend.vm
  await wrapper.setProps({ loading: true, matchesQuery: false })
  expect(wrapper.findComponent({ name: 'TokenUsageTrend' }).vm).toBe(instance)
  expect(trend.props('loading')).toBe(false)
  expect(wrapper.text()).toContain('Saved range')
  expect(wrapper.text()).toContain('dashboard.chartDifferentQuery')
  await wrapper.setProps({ loading: false, failed: true })
  expect(wrapper.get('[role="alert"]').text()).toBe('dashboard.chartsRefreshFailed')
  expect(wrapper.findComponent({ name: 'TokenUsageTrend' }).vm).toBe(instance)
  await wrapper.setProps({ failed: false, matchesQuery: true })
  expect(wrapper.text()).toContain('dashboard.noDataAvailable')
  expect(wrapper.find('[role="alert"]').exists()).toBe(false)
})
