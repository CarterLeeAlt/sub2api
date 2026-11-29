import { describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import OpsDashboardHeader from '../OpsDashboardHeader.vue'
import type { OpsDashboardOverview } from '@/api/admin/ops'

vi.mock('@/api', () => ({ adminAPI: { groups: { getAll: vi.fn().mockResolvedValue([]) } } }))
vi.mock('@/api/admin/ops', () => ({ opsAPI: { getRealtimeTrafficSummary: vi.fn().mockResolvedValue({ enabled: true, summary: null }) } }))
vi.mock('@/stores', () => ({ useAdminSettingsStore: () => ({ opsRealtimeMonitoringEnabled: true, setOpsRealtimeMonitoringEnabledLocal: vi.fn() }) }))
vi.mock('vue-i18n', async () => ({
  ...await vi.importActual<typeof import('vue-i18n')>('vue-i18n'),
  useI18n: () => ({
    locale: { value: 'en' },
    t: (key: string, params?: Record<string, unknown>) => params ? `${key}:${JSON.stringify(params)}` : key
  })
}))

const overview = {
  start_time: '2026-11-28T08:00:00Z', end_time: '2026-11-28T08:01:00Z', request_count_total: 0, tps: { avg: 242.7 }
} as OpsDashboardOverview
function withSpeed(speed: OpsDashboardOverview['output_tps']): OpsDashboardOverview {
  if (!speed) return overview
  const rates = { current: 0, avg: 0, peak: 0 }
  return {
    ...overview,
    delivery: {
      seconds: 60, from: overview.start_time, to: overview.end_time,
      requests: 0, attempts: 0, attempt_errors: 0, limited_attempts: 0,
      unit: 'char', speed_unit: 'token', rate: rates, qps: rates, speed, ttft: {}, output: 0,
      current_available: true, missing: false, token_coverage: null
    }
  }
}
function mountHeader(value = overview) {
  return mount(OpsDashboardHeader, {
    props: { overview: value, platform: '', groupId: null, timeRange: '1h', queryMode: 'auto', loading: false, lastUpdated: null },
    global: { stubs: { Select: true, HelpTooltip: true, BaseDialog: true, Icon: true } }
  })
}

describe('OpsDashboardHeader output TPS', () => {

  it('shows per-request P50, slower-tail percentiles and sample count separately from traffic TPS', async () => {
    const wrapper = mountHeader(withSpeed({ p5: 2.35, p10: 3.7, p50: 55, avg: 277.75, sample_count: 4 }))
    await flushPromises()
    const card = wrapper.get('[data-testid="output-tps-card"]')
    expect(card.get('[data-testid="output-tps-p50"]').text()).toBe('55.0')
    expect(card.get('[data-testid="output-tps-p5"]').text()).toBe('2.4')
    expect(card.get('[data-testid="output-tps-p10"]').text()).toBe('3.7')
    expect(card.get('[data-testid="output-tps-avg"]').text()).toBe('277.8')
    expect(card.get('[data-testid="output-tps-samples"]').text()).toContain('4')
    expect(card.text()).toContain('tok/s (P50)')
    expect(card.text()).not.toContain('242.7')
    await wrapper.setProps({ fullscreen: true, overview: withSpeed({ p5: 0.01, p10: 0.02, p50: 0.04, avg: 0.05, sample_count: 1 }) })
    expect(card.get('[data-testid="output-tps-p50"]').text()).toBe('0.0')
    expect(card.get('[data-testid="output-tps-samples"]').text()).toContain('1')
    wrapper.unmount()
  })

  it.each([undefined, null, { p5: null, p10: null, p50: null, avg: null, sample_count: 0 }])('shows missing output TPS as unavailable, not zero: %s', async (output_tps) => {
    const wrapper = mountHeader(withSpeed(output_tps))
    await flushPromises()
    for (const metric of ['p5', 'p10', 'p50', 'avg']) {
      expect(wrapper.get(`[data-testid="output-tps-${metric}"]`).text()).toBe('—')
    }
    expect(wrapper.get('[data-testid="output-tps-samples"]').text()).toContain(output_tps == null ? '—' : '0')
    wrapper.unmount()
  })

})

describe('OpsDashboardHeader historical coverage', () => {
  it('keeps valid TTFT and speed samples when some output is missing', async () => {
    const overview = withSpeed({ p50: 55, sample_count: 4 })
    const delivery = {
      ...overview.delivery!, missing: true, output: 1200, rate: { current: 0, avg: 20, peak: 100 }, ttft: { p99_ms: 233 }
    }
    const wrapper = mountHeader({ ...overview, delivery })
    const requests = wrapper.get('[data-testid="ops-requests-card"]')
    expect(requests.text()).toContain('1,200 admin.ops.chars')
    expect(requests.text()).toContain('20.0 admin.ops.charsPerSec')
    expect(requests.text()).toContain('admin.ops.partialOutputMeasurement')
    expect(wrapper.get('[data-testid="output-tps-p50"]').text()).toBe('55.0')
    expect(wrapper.get('[data-testid="ops-ttft-card"]').text()).toContain('233')
    await wrapper.get('[data-testid="ops-ttft-card"] button').trigger('click')
    expect(wrapper.emitted('openRequestDetails')).toEqual([[{ title: 'admin.ops.ttftLabel', metric: 'ttft' }]])

    await wrapper.setProps({ overview: { ...overview, delivery: { ...delivery, output: 0, speed: { sample_count: 0 }, ttft: {} } } })
    expect(wrapper.get('[data-testid="output-tps-p50"]').text()).toBe('—')
    expect(wrapper.get('[data-testid="output-tps-samples"]').text()).toContain('0')
    expect(wrapper.get('[data-testid="ops-ttft-card"] button').attributes('disabled')).toBeDefined()
    wrapper.unmount()
  })

  it('shows measured delivery metrics next to full-window request statistics', async () => {
    const measured = withSpeed({ p50: 55, sample_count: 4 })
    const wrapper = mountHeader({
      ...measured,
      start_time: '2026-11-27T08:01:00Z',
      request_count_total: 4034,
      request_count_sla: 3866,
      error_count_sla: 141,
      business_limited_count: 168,
      sla: 3725 / 3866,
      error_rate: 141 / 3866,
      delivery: {
        ...measured.delivery!,
        seconds: 9 * 3600 + 5,
        output: 64810,
        rate: { current: 0, avg: 2, peak: 10 },
        attempts: 100,
        attempt_errors: 2,
        limited_attempts: 3,
        ttft: { p99_ms: 233 }
      }
    })
    const sla = wrapper.get('[data-testid="ops-sla-card"]')
    expect(sla.text()).toContain('96.353%')
    expect(sla.text()).toContain('141')
    expect(wrapper.get('[data-testid="ops-request-errors-card"]').text()).toContain('3.65%')
    const requestCard = wrapper.get('[data-testid="ops-requests-card"]')
    expect(requestCard.text()).toContain('4,034')
    expect(requestCard.text()).toContain('6.5万 admin.ops.chars')
    expect(requestCard.text()).toContain('2.0 admin.ops.charsPerSec')
    expect(requestCard.text()).toContain('0.05')
    expect(wrapper.get('[data-testid="output-tps-p50"]').text()).toBe('55.0')
    expect(wrapper.get('[data-testid="ops-ttft-card"]').text()).toContain('233')
    const upstream = wrapper.get('[data-testid="ops-upstream-errors-card"]')
    expect(upstream.text()).toContain('2.00%')
    expect(upstream.text()).toMatch(/429\/529:\s*3/)
    expect(wrapper.text()).toContain('observedDeliveryCoverage:{"covered":"9 hr 5 sec","selected":"24 hr"}')
    expect(wrapper.get('[data-testid="ops-observed-coverage"]').text()).toContain('admin.ops.deliveryObservationScope')
    await sla.get('button').trigger('click')
    expect(wrapper.emitted('openErrorDetails')).toEqual([['request']])
    await wrapper.get('[data-testid="ops-ttft-card"] button').trigger('click')
    expect(wrapper.emitted('openRequestDetails')).toEqual([[{ title: 'admin.ops.ttftLabel', metric: 'ttft' }]])
    wrapper.unmount()
  })

  it('distinguishes a measured idle window from a window without coverage', async () => {
    const idle = withSpeed({ sample_count: 0 })
    const wrapper = mountHeader(idle)
    const requests = wrapper.get('[data-testid="ops-requests-card"]')
    expect(requests.text()).toContain('0 admin.ops.chars')
    expect(wrapper.get('[data-testid="output-tps-samples"]').text()).toContain('0')
    expect(wrapper.text()).toContain('admin.ops.idleStatus')
    expect(wrapper.get('[data-testid="ops-observed-coverage"]').text()).toContain('observedDeliveryCoverage:{"covered":"1 min","selected":"1 min"}')
    expect(wrapper.get('[data-testid="ops-observed-coverage"]').text()).toContain('admin.ops.deliveryObservationScope')
    await wrapper.setProps({ overview: { ...idle, delivery: { ...idle.delivery!, seconds: 55 } } })
    expect(requests.text()).toContain('0 admin.ops.chars')
    expect(wrapper.text()).toContain('admin.ops.observedDeliveryCoverage')
    expect(wrapper.text()).not.toContain('admin.ops.idleStatus')
    await wrapper.setProps({ overview: { ...idle, delivery: { ...idle.delivery!, seconds: 0 } } })
    expect(requests.text()).not.toContain('0 admin.ops.chars')
    expect(wrapper.get('[data-testid="output-tps-samples"]').text()).toContain('—')
    expect(wrapper.text()).toContain('admin.ops.noDeliveryCoverage')
    expect(wrapper.get('[data-testid="ops-observed-coverage"]').text()).toContain('admin.ops.deliveryObservationScope')
    wrapper.unmount()
  })

  it('keeps a fully covered period with a request or a completed upstream attempt out of the idle state', async () => {
    const idle = withSpeed({ sample_count: 0 })
    const wrapper = mountHeader({ ...idle, request_count_total: 1 })
    expect(wrapper.text()).not.toContain('admin.ops.idleStatus')
    await wrapper.setProps({ overview: { ...idle, delivery: { ...idle.delivery!, attempts: 1 } } })
    expect(wrapper.text()).not.toContain('admin.ops.idleStatus')
    expect(wrapper.get('[data-testid="ops-upstream-errors-card"]').text()).toContain('0.00%')
    wrapper.unmount()
  })
})
