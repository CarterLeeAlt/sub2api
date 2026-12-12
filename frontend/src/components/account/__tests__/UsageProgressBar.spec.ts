import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { mount } from '@vue/test-utils'
import { createI18n } from 'vue-i18n'
import UsageProgressBar from '../UsageProgressBar.vue'
import zhAccounts from '@/i18n/locales/zh/admin/accounts'
import type { OpenAIQuotaEstimate } from '@/types'

const { global: i18n } = createI18n({
  legacy: false, locale: 'zh', missingWarn: false, messages: { zh: { admin: zhAccounts } }
})

vi.mock('vue-i18n', async () => {
  const actual = await vi.importActual<typeof import('vue-i18n')>('vue-i18n')
  return {
    ...actual,
    useI18n: () => ({
      t: (key: string, params: Record<string, string | number> = {}) =>
        key.startsWith('admin.accounts.usageWindow.') ? i18n.t(key, params) : key
    })
  }
})

const expectedEstimatedTotalCostClasses = [
  'whitespace-nowrap',
  'rounded',
  'bg-slate-100',
  'px-1.5',
  'py-0.5',
  'text-slate-700',
  'ring-1',
  'ring-inset',
  'ring-slate-200/90',
  'dark:bg-slate-800',
  'dark:text-slate-200',
  'dark:ring-slate-700'
].sort()

const readyQuota: OpenAIQuotaEstimate = {
  status: 'ready', reason: '', total_usd: 50, lower_usd: 47.62, upper_usd: 52.63,
  samples: 3, percent_delta: 20, cost_delta_usd: 10,
  sample_from: '2026-03-16T22:00:00Z', sample_to: '2026-03-16T23:00:00Z', updated_at: '2026-03-16T23:00:00Z',
  window_cost_usd: 10, window_requests: 12, incomplete_requests: 0
}
const expiryNotice = '本周期已到期，等待刷新'
const estimatedTotalCostTooltip = zhAccounts.accounts.usageWindow.estimatedTotalCostTooltip

describe('UsageProgressBar', () => {
  it.each([
    [0.021136, '0.02%'],
    [1.983255, '1.98%'],
    [0.000001, '<0.01%'],
    [0, '0%'],
    [100, '100%'],
  ])('preserves quota utilization %s with precisePercent', (utilization, expected) => {
    const wrapper = mount(UsageProgressBar, {
      props: { label: 'Claude', utilization, color: 'amber', precisePercent: true }
    })
    expect(wrapper.text()).toContain(expected)
    wrapper.unmount()
  })

  it('keeps default percentage rounding for other usage bars', () => {
    const wrapper = mount(UsageProgressBar, {
      props: { label: '5h', utilization: 0.021136, color: 'amber' }
    })
    expect(wrapper.text()).toContain('0%')
    wrapper.unmount()
  })

  beforeEach(() => {
    vi.useFakeTimers()
    vi.setSystemTime(new Date('2026-03-17T00:00:00Z'))
  })

  afterEach(() => {
    vi.useRealTimers()
  })

  it('预计总费用以紧凑 T 标签显示，并保留说明提示', () => {
    const wrapper = mount(UsageProgressBar, {
      props: {
        label: '7d',
        utilization: 18,
        color: 'emerald',
        windowStats: {
          requests: 113,
          tokens: 9_600_000,
          cost: 22.42,
          user_cost: 22.42
        },
        estimatedTotalCost: 124.54
      }
    })

    const estimatedCost = wrapper.get('[data-test="estimated-total-cost"]')
    expect(estimatedCost.text()).toBe('T $124.54')
    expect(estimatedCost.attributes('title')).toBe(estimatedTotalCostTooltip)
    expect(estimatedCost.classes().sort()).toEqual(expectedEstimatedTotalCostClasses)

    // 统计行应位于对应进度条下方，避免把 7d 统计错看成上方 5h 窗口数据
    const children = wrapper.element.children
    expect(children[0]?.getAttribute('data-test')).toBe('progress-bar-row')
    expect(children[1]?.getAttribute('data-test')).toBe('window-stats-row')
  })

  it('保留统计行，正常估值在进度条和 T 徽标均只有两行悬停提示', () => {
    const wrapper = mount(UsageProgressBar, {
      props: {
        label: '7d', utilization: 60, color: 'emerald',
        windowStats: { requests: 12, tokens: 100, cost: 12.34, user_cost: 5.6 },
        estimatedTotalCost: 50, officialQuota: readyQuota
      }
    })
    const title = wrapper.attributes('title')
    expect(title.split('\n')).toEqual(['本周期预估满额：$50.00（范围 $47.62～$52.63）', '本周期官方消耗：$10.00（12 次）'])
    expect(wrapper.text()).toContain('12 req')
    expect(wrapper.text()).toContain('A $12.34')
    expect(wrapper.text()).toContain('U $5.60')
    expect(wrapper.text()).not.toContain('本周期官方消耗')
    expect(wrapper.find('details').exists()).toBe(false)
    const estimatedCost = wrapper.get('[data-test="estimated-total-cost"]')
    expect(estimatedCost.text()).toBe('T $50.00')
    expect(estimatedCost.attributes('title')).toBe(title)
    expect(estimatedCost.classes().sort()).toEqual(expectedEstimatedTotalCostClasses)
    wrapper.unmount()
  })

  it.each([
    ['', 2, '本周期有 2 次未完整计价'],
    ['observation_stale', 0, '超过 30 分钟未采样，沿用本周期最近估值'],
    ['boundary_overlap', 0, '含跨采样边界请求'],
    ['pending_usage', 0, '有请求待入账，完成后自动更新'],
    ['observation_stale', 2, '超过 30 分钟未采样，沿用本周期最近估值 · 本周期有 2 次未完整计价'],
    ['unverified_observation', 0, '观测边界未核实，暂不估算']
  ] as const)('有本周期估值时保留 T，状态与计价缺口共用第三行 (%s / %s)', (reason, incomplete, notice) => {
    const wrapper = mount(UsageProgressBar, {
      props: {
        label: '7d', utilization: 60, color: 'emerald',
        windowStats: { requests: 12, tokens: 100, cost: 12.34 }, estimatedTotalCost: 50,
        officialQuota: { ...readyQuota, reason, incomplete_requests: incomplete }
      }
    })
    const badge = wrapper.get('[data-test="estimated-total-cost"]')
    expect(badge.text()).toBe('T $50.00')
    expect(badge.attributes('title').split('\n')).toEqual([
      '本周期预估满额：$50.00（范围 $47.62～$52.63）', '本周期官方消耗：$10.00（12 次）', notice
    ])
    wrapper.unmount()
  })

  it.each([undefined, null, { requests: 0, tokens: 0, cost: 0 }, { requests: 0, tokens: 500, cost: 0 }])('无请求（含 requests=0 且 tokens>0）时不渲染统计行与孤立 T 徽标，悬停提示保留官方估值', (windowStats) => {
    const wrapper = mount(UsageProgressBar, {
      props: {
        label: '7d', utilization: 0, color: 'emerald', windowStats, estimatedTotalCost: 66.23,
        officialQuota: { ...readyQuota, total_usd: 66.23, lower_usd: undefined, upper_usd: undefined, window_cost_usd: 0, window_requests: 0 }
      }
    })
    expect(wrapper.find('[data-test="estimated-total-cost"]').exists()).toBe(false)
    expect(wrapper.text()).not.toContain('T $')
    expect(wrapper.text()).not.toContain('req')
    expect(wrapper.text()).not.toContain('A $')
    expect(wrapper.text()).not.toContain('U $')
    expect(wrapper.attributes('title').split('\n')).toEqual(['本周期预估满额：$66.23', '本周期官方消耗：$0.00（0 次）'])
    wrapper.unmount()
  })

  it('未传入 estimatedTotalCost 时（如 5h 窗口）不新增 T 徽标，仅在悬停提示展示官方估值', () => {
    const wrapper = mount(UsageProgressBar, {
      props: {
        label: '5h', utilization: 25, color: 'indigo',
        windowStats: { requests: 3, tokens: 100, cost: 4 },
        officialQuota: { ...readyQuota, total_usd: 17, lower_usd: undefined, upper_usd: undefined, window_cost_usd: 3.4, window_requests: 3 }
      }
    })
    expect(wrapper.find('[data-test="estimated-total-cost"]').exists()).toBe(false)
    expect(wrapper.attributes('title').split('\n')).toEqual(['本周期预估满额：$17.00', '本周期官方消耗：$3.40（3 次）'])
    wrapper.unmount()
  })

  it.each([
    ['low_percent_delta', 0.0034, '0.0034', '本周期用量上涨不足 3 个百分点，暂不估算满额'],
    ['no_growth', 0.01, '0.01', '本周期暂无新涨幅，继续采样'],
    ['insufficient_samples', 5.67, '5.67', '本周期样本积累中，用量上涨满 3 个百分点后估算']
  ] as const)('采集中显示本周期消耗和原因，无 T 徽标 (%s)', (reason, cost, formattedCost, notice) => {
    const wrapper = mount(UsageProgressBar, {
      props: {
        label: '7d', utilization: 1, color: 'emerald', estimatedTotalCost: 50,
        windowStats: { requests: 1, tokens: 100, cost: 0.5 },
        officialQuota: { status: 'collecting', reason, samples: 1,
          percent_delta: 0, cost_delta_usd: 0, window_cost_usd: cost, window_requests: 1, incomplete_requests: 0 }
      }
    })
    expect(wrapper.find('[data-test="estimated-total-cost"]').exists()).toBe(false)
    expect(wrapper.attributes('title').split('\n')).toEqual([`本周期官方消耗：$${formattedCost}（1 次）`, notice])
    wrapper.unmount()
  })

  it.each([
    { total: 0, lower: 0, upper: 5, capacity: '本周期预估满额：$0.00（范围 $0.00～$5.00）' },
    { total: 50, lower: 0, upper: 100, capacity: '本周期预估满额：$50.00（范围 $0.00～$100.00）' },
    { total: 50, lower: 25, upper: undefined, capacity: '本周期预估满额：$50.00' },
    { total: 50, lower: undefined, upper: 75, capacity: '本周期预估满额：$50.00' }
  ])('显示官方金额，仅在两端齐备时显示范围 (%o)', ({ total, lower, upper, capacity }) => {
    const wrapper = mount(UsageProgressBar, {
      props: {
        label: '7d', utilization: 1, color: 'indigo', resetsAt: 'invalid',
        windowStats: { requests: 3, tokens: 100, cost: 0.5 }, estimatedTotalCost: 999,
        officialQuota: {
          ...readyQuota, total_usd: total, lower_usd: lower, upper_usd: upper,
          window_cost_usd: 0.5, window_requests: 3
        }
      }
    })
    expect(wrapper.get('[data-test="estimated-total-cost"]').text()).toBe(`T $${total.toFixed(2)}`)
    expect(wrapper.attributes('title').split('\n')).toEqual([capacity, '本周期官方消耗：$0.50（3 次）'])
    expect(wrapper.text()).not.toContain('999')
    wrapper.unmount()
  })

  it('后端标记窗口到期时只显示到期原因，并隐藏 T 徽标', async () => {
    const wrapper = mount(UsageProgressBar, {
      props: {
        label: '7d', utilization: 40, color: 'emerald',
        windowStats: { requests: 3, tokens: 100, cost: 10 }, estimatedTotalCost: 50,
        resetsAt: '2026-03-17T02:00:00Z', officialQuota: readyQuota
      }
    })
    expect(wrapper.get('[data-test="estimated-total-cost"]').text()).toBe('T $50.00')
    await wrapper.setProps({
      officialQuota: { ...readyQuota, status: 'collecting', reason: 'window_expired', total_usd: undefined, incomplete_requests: 2 }
    })
    expect(wrapper.find('[data-test="estimated-total-cost"]').exists()).toBe(false)
    expect(wrapper.attributes('title')).toBe(expiryNotice)
    wrapper.unmount()
  })

  it('复用倒计时时钟，在不到一分钟的重置时刻隐藏过期 T，收到新窗口后恢复', async () => {
    const wrapper = mount(UsageProgressBar, {
      props: {
        label: '7d', utilization: 40, color: 'emerald',
        windowStats: { requests: 3, tokens: 100, cost: 10 }, estimatedTotalCost: 50,
        resetsAt: '2026-03-17T00:00:30Z', officialQuota: readyQuota
      }
    })
    await vi.advanceTimersByTimeAsync(29_999)
    expect(wrapper.get('[data-test="estimated-total-cost"]').text()).toBe('T $50.00')
    await vi.advanceTimersByTimeAsync(1)
    expect(wrapper.find('[data-test="estimated-total-cost"]').exists()).toBe(false)
    expect(wrapper.attributes('title')).toBe(expiryNotice)
    expect(wrapper.text()).toContain('usage.resetPending')
    await wrapper.setProps({ resetsAt: '2026-03-24T00:00:30Z', officialQuota: { ...readyQuota, total_usd: 60 } })
    expect(wrapper.get('[data-test="estimated-total-cost"]').text()).toBe('T $60.00')
    expect(wrapper.attributes('title')).toContain('本周期预估满额：$60.00')
    await wrapper.setProps({ officialQuota: undefined })
    expect(wrapper.get('[data-test="estimated-total-cost"]').text()).toBe('T $50.00')
    expect(wrapper.attributes('title')).toBe(estimatedTotalCostTooltip)
    wrapper.unmount()
  })

  it('采样窗口暂无请求时仅显示原因，收到未完整计价的请求后显示三行', async () => {
    const collecting: OpenAIQuotaEstimate = {
      status: 'collecting', reason: 'insufficient_samples', samples: 1, percent_delta: 0, cost_delta_usd: 0,
      window_cost_usd: 0, window_requests: 0, incomplete_requests: 0
    }
    const wrapper = mount(UsageProgressBar, {
      props: { label: '7d', utilization: 0, color: 'emerald', officialQuota: collecting }
    })
    expect(wrapper.attributes('title')).toBe('本周期样本积累中，用量上涨满 3 个百分点后估算')
    await wrapper.setProps({ officialQuota: { ...collecting, reason: 'incomplete_usage', window_requests: 2, incomplete_requests: 1 } })
    expect(wrapper.attributes('title').split('\n')).toEqual([
      '本周期官方消耗：$0.00（2 次）', '本周期有未计价请求，从下一有效样本重新积累', '本周期有 1 次未完整计价'
    ])
    wrapper.unmount()
  })

  it('showNowWhenIdle=true 且利用率为 0 但有未来 resetsAt 时显示倒计时', () => {
    const wrapper = mount(UsageProgressBar, {
      props: {
        label: '5h',
        utilization: 0,
        resetsAt: '2026-03-17T02:30:00Z',
        showNowWhenIdle: true,
        color: 'indigo'
      }
    })

    expect(wrapper.text()).toContain('2h 30m')
    expect(wrapper.text()).not.toContain('usage.resetNow')
  })

  it('showNowWhenIdle=true 但利用率大于 0 时显示倒计时', () => {
    const wrapper = mount(UsageProgressBar, {
      props: {
        label: '7d',
        utilization: 12,
        resetsAt: '2026-03-17T02:30:00Z',
        showNowWhenIdle: true,
        color: 'emerald'
      }
    })

    expect(wrapper.text()).toContain('2h 30m')
    expect(wrapper.text()).not.toContain('usage.resetNow')
    expect(wrapper.text()).not.toContain('usage.resetPending')
  })

  it('showNowWhenIdle=false 时保持原有倒计时行为', () => {
    const wrapper = mount(UsageProgressBar, {
      props: {
        label: '1d',
        utilization: 0,
        resetsAt: '2026-03-17T02:30:00Z',
        showNowWhenIdle: false,
        color: 'indigo'
      }
    })

    expect(wrapper.text()).toContain('2h 30m')
    expect(wrapper.text()).not.toContain('usage.resetNow')
  })

  it('refreshes an active window countdown when a background tab becomes visible', async () => {
    const wrapper = mount(UsageProgressBar, {
      props: {
        label: '5h',
        utilization: 12,
        resetsAt: '2026-03-17T02:30:00Z',
        color: 'indigo'
      }
    })

    expect(wrapper.text()).toContain('2h 30m')
    // Background tabs can throttle the periodic timer while time advances.
    vi.setSystemTime(new Date('2026-03-17T01:00:00Z'))
    document.dispatchEvent(new Event('visibilitychange'))
    await wrapper.vm.$nextTick()

    expect(wrapper.text()).toContain('1h 30m')
    wrapper.unmount()
  })

  it('resetsAt 已过期且利用率大于 0 时显示「待刷新」', () => {
    const wrapper = mount(UsageProgressBar, {
      props: {
        label: '5h',
        utilization: 53,
        // 早于 fake system time 2026-03-17T00:00:00Z
        resetsAt: '2026-03-16T22:00:00Z',
        color: 'indigo'
      }
    })

    expect(wrapper.text()).toContain('usage.resetPending')
    expect(wrapper.text()).not.toContain('usage.resetNow')
  })

  it('resetsAt 已过期且利用率为 0 时仍显示「现在」', () => {
    const wrapper = mount(UsageProgressBar, {
      props: {
        label: '5h',
        utilization: 0,
        resetsAt: '2026-03-16T22:00:00Z',
        color: 'indigo'
      }
    })

    expect(wrapper.text()).toContain('usage.resetNow')
    expect(wrapper.text()).not.toContain('usage.resetPending')
  })

  it('剩余容量模式在 100% 时显示满格绿色', () => {
    const wrapper = mount(UsageProgressBar, {
      props: {
        label: 'Req',
        utilization: 100,
        remainingCapacity: true,
        color: 'indigo'
      }
    })

    expect(wrapper.text()).toContain('100%')
    expect(wrapper.get('.h-1\\.5 > div').attributes('style')).toContain('width: 100%')
    expect(wrapper.get('.h-1\\.5 > div').classes()).toContain('bg-green-500')
  })

  it('剩余容量模式在低量和耗尽时缩短并变红', async () => {
    const wrapper = mount(UsageProgressBar, {
      props: {
        label: 'Req',
        utilization: 15,
        remainingCapacity: true,
        color: 'indigo'
      }
    })

    expect(wrapper.text()).toContain('15%')
    expect(wrapper.get('.h-1\\.5 > div').attributes('style')).toContain('width: 15%')
    expect(wrapper.get('.h-1\\.5 > div').classes()).toContain('bg-red-500')

    await wrapper.setProps({ utilization: 0 })

    expect(wrapper.text()).toContain('0%')
    expect(wrapper.get('.h-1\\.5 > div').attributes('style')).toContain('width: 0%')
    expect(wrapper.get('.h-1\\.5 > div').classes()).toContain('bg-red-500')
  })

  it('Codex 剩余模式同步反转文字、条宽和颜色，并组合显示重置时间', () => {
    const wrapper = mount(UsageProgressBar, {
      props: {
        label: '7d',
        utilization: 86,
        resetsAt: '2026-03-22T12:00:00Z',
        displayRemaining: true,
        color: 'emerald'
      }
    })

    expect(wrapper.text()).toContain('14% left / 5d 12h')
    expect(wrapper.get('.h-1\\.5 > div').attributes('style')).toContain('width: 14%')
    expect(wrapper.get('.h-1\\.5 > div').classes()).toContain('bg-amber-500')
    expect(wrapper.get('.text-amber-600').text()).toBe('14% left')
  })

  it('Codex 剩余模式在剩余量充足时显示对应的绿色条宽', () => {
    const wrapper = mount(UsageProgressBar, {
      props: {
        label: '5h',
        utilization: 40,
        displayRemaining: true,
        color: 'indigo'
      }
    })

    expect(wrapper.text()).toContain('60% left')
    expect(wrapper.get('.h-1\\.5 > div').attributes('style')).toContain('width: 60%')
    expect(wrapper.get('.h-1\\.5 > div').classes()).toContain('bg-green-500')
    expect(wrapper.get('.text-gray-600').text()).toBe('60% left')
  })

  it('Codex 剩余模式沿用原有反向阈值，20% 仍为黄色', () => {
    const wrapper = mount(UsageProgressBar, {
      props: {
        label: '7d',
        utilization: 80,
        displayRemaining: true,
        color: 'emerald'
      }
    })

    expect(wrapper.text()).toContain('20% left')
    expect(wrapper.get('.h-1\\.5 > div').classes()).toContain('bg-amber-500')
    expect(wrapper.get('.text-amber-600').text()).toBe('20% left')
  })

  it('Codex 剩余模式在 10% 及以下显示红色', async () => {
    const wrapper = mount(UsageProgressBar, {
      props: {
        label: '7d',
        utilization: 90,
        displayRemaining: true,
        color: 'emerald'
      }
    })

    expect(wrapper.text()).toContain('10% left')
    expect(wrapper.get('.h-1\\.5 > div').classes()).toContain('bg-red-500')
    expect(wrapper.get('.text-red-600').text()).toBe('10% left')

    await wrapper.setProps({ utilization: 89 })

    expect(wrapper.text()).toContain('11% left')
    expect(wrapper.get('.h-1\\.5 > div').classes()).toContain('bg-amber-500')
    expect(wrapper.get('.text-amber-600').text()).toBe('11% left')
  })

  it('默认利用率模式仍把超限显示为满格红色', () => {
    const wrapper = mount(UsageProgressBar, {
      props: {
        label: '5h',
        utilization: 120,
        color: 'indigo'
      }
    })

    expect(wrapper.text()).toContain('120%')
    expect(wrapper.get('.h-1\\.5 > div').attributes('style')).toContain('width: 100%')
    expect(wrapper.get('.h-1\\.5 > div').classes()).toContain('bg-red-500')
  })

  it('默认利用率模式按 75/90 阈值提前预警分级', () => {
    const mountAt = (utilization: number) =>
      mount(UsageProgressBar, {
        props: { label: '5h', utilization, color: 'indigo' }
      })

    // 条形配色：74 绿 / 75 与 89 黄 / 90 红
    expect(mountAt(74).get('.h-1\\.5 > div').classes()).toContain('bg-green-500')
    expect(mountAt(75).get('.h-1\\.5 > div').classes()).toContain('bg-amber-500')
    expect(mountAt(89).get('.h-1\\.5 > div').classes()).toContain('bg-amber-500')
    expect(mountAt(90).get('.h-1\\.5 > div').classes()).toContain('bg-red-500')

    // 百分比文本同步分级
    expect(mountAt(74).get('.h-1\\.5 + span').classes()).toContain('text-gray-600')
    expect(mountAt(75).get('.h-1\\.5 + span').classes()).toContain('text-amber-600')
    expect(mountAt(89).get('.h-1\\.5 + span').classes()).toContain('text-amber-600')
    expect(mountAt(90).get('.h-1\\.5 + span').classes()).toContain('text-red-600')
  })

  it('labelWidth 默认 fixed：标签保持最小宽度且不换行，百分比列不变', () => {
    const wrapper = mount(UsageProgressBar, {
      props: { label: '5h', utilization: 30, color: 'indigo' }
    })

    const label = wrapper.get('.gap-1 > span')
    expect(label.classes()).toContain('min-w-[32px]')
    expect(label.classes()).toContain('whitespace-nowrap')
    expect(label.classes()).toContain('text-center')
    expect(label.classes()).not.toContain('max-w-[72px]')

    const percent = wrapper.get('.h-1\\.5 + span')
    expect(percent.classes()).toContain('w-[32px]')
    expect(percent.classes()).toContain('text-right')
  })

  it('labelWidth=auto 时标签限宽截断左对齐，百分比列保持不变', () => {
    const wrapper = mount(UsageProgressBar, {
      props: {
        label: 'Pro/7 天',
        utilization: 30,
        color: 'purple',
        labelWidth: 'auto'
      }
    })

    const label = wrapper.get('.gap-1 > span')
    expect(label.text()).toBe('Pro/7 天')
    expect(label.classes()).toContain('max-w-[72px]')
    expect(label.classes()).toContain('truncate')
    expect(label.classes()).toContain('text-left')
    expect(label.classes()).not.toContain('w-[32px]')
    expect(label.classes()).not.toContain('text-center')

    const percent = wrapper.get('.h-1\\.5 + span')
    expect(percent.classes()).toContain('w-[32px]')
    expect(percent.classes()).toContain('text-right')
  })
})
