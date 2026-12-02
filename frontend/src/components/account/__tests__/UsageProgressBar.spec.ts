import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { mount } from '@vue/test-utils'
import UsageProgressBar from '../UsageProgressBar.vue'
import zhAccounts from '@/i18n/locales/zh/admin/accounts'
import type { OpenAIQuotaEstimate } from '@/types'
import { formatDateTime } from '@/utils/format'

vi.mock('vue-i18n', async () => {
  const actual = await vi.importActual<typeof import('vue-i18n')>('vue-i18n')
  return {
    ...actual,
    useI18n: () => ({
      t: (key: string, params?: Record<string, string | number>) => {
        if (key === 'admin.accounts.usageWindow.estimatedTotalCost' && params?.cost != null) {
          return `T $${params.cost}`
        }
        if (['officialCapacityCostDelta', 'officialCapacityHistorical', 'officialCapacityRange', 'officialCapacityLowerBound'].some(name => key === `admin.accounts.usageWindow.${name}`)) {
          const name = key.split('.').at(-1) as keyof typeof zhAccounts.accounts.usageWindow
          return String(zhAccounts.accounts.usageWindow[name]).replace(/\{(\w+)\}/g, (_, param: string) => String(params?.[param] ?? ''))
        }
        return key
      }
    })
  }
})

const expectedEstimatedTotalCostClasses = [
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

describe('UsageProgressBar', () => {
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
    expect(estimatedCost.attributes('title')).toBe('admin.accounts.usageWindow.estimatedTotalCostTooltip')
    expect(estimatedCost.classes().sort()).toEqual(expectedEstimatedTotalCostClasses)

    // 统计行应位于对应进度条下方，避免把 7d 统计错看成上方 5h 窗口数据
    const children = wrapper.element.children
    expect(children[0]?.getAttribute('data-test')).toBe('progress-bar-row')
    expect(children[1]?.getAttribute('data-test')).toBe('window-stats-row')
  })

  it.each(['ready', 'collecting', 'pending', 'historical'])('保持原统计行，将 %s 的估算范围与缺口放入悬停提示', (status) => {
    const priced = status === 'ready' || status === 'historical'
    const wrapper = mount(UsageProgressBar, {
      props: {
        label: '7d', utilization: 60, color: 'emerald',
        windowStats: { requests: 12, tokens: 100, cost: 12.34, user_cost: 5.6 },
        estimatedTotalCost: priced ? 50 : undefined,
        officialQuota: {
          status, reason: status === 'pending' ? 'pending_usage' : status === 'ready' ? '' : 'insufficient_samples',
          total_usd: priced ? 50 : undefined, lower_usd: priced ? 47.62 : undefined, upper_usd: priced ? 52.63 : undefined,
          samples: 3, percent_delta: 20, cost_delta_usd: 10,
          sample_from: '2026-03-16T22:00:00Z', sample_to: '2026-03-16T23:00:00Z', updated_at: '2026-03-16T23:00:00Z',
          window_cost_usd: 10, window_requests: 12, incomplete_requests: status === 'pending' ? 1 : 0, historical: status === 'historical'
        }
      }
    })
    const title = wrapper.attributes('title')
    expect(title).toContain('officialWindowCost')
    expect(title.includes('量化估计范围 $47.62～$52.63')).toBe(priced)
    expect(title.includes(zhAccounts.accounts.usageWindow.officialCapacityHistorical)).toBe(status === 'historical')
    expect(title.includes('pending_usage')).toBe(status === 'pending')
    expect(title.includes('officialConsumptionIncomplete')).toBe(status === 'pending')
    expect(title).toContain('quotaObservedAt')
    expect(wrapper.text()).toContain('12 req')
    expect(wrapper.text()).toContain('A $12.34')
    expect(wrapper.text()).toContain('U $5.60')
    expect(wrapper.text()).not.toContain('officialWindowCost')
    expect(wrapper.text()).not.toContain('pending_usage')
    expect(wrapper.find('details').exists()).toBe(false)
    expect(wrapper.find('[data-test="estimated-total-cost"]').exists()).toBe(priced)
    if (priced) {
      const estimatedCost = wrapper.get('[data-test="estimated-total-cost"]')
      expect(estimatedCost.text()).toBe('T $50.00')
      expect(estimatedCost.attributes('title')).toBe(title)
      expect(estimatedCost.classes().sort()).toEqual(expectedEstimatedTotalCostClasses)
    }
    wrapper.unmount()
  })

  it('三次低增量观测的 T 照常显示，尚不可确定的区间上限在提示中说明', () => {
    const wrapper = mount(UsageProgressBar, {
      props: {
        label: '7d', utilization: 41, color: 'emerald',
        windowStats: { requests: 3, tokens: 100, cost: 0.5 }, estimatedTotalCost: 50,
        officialQuota: { status: 'ready', reason: 'low_percent_delta', total_usd: 50, lower_usd: 25,
          samples: 3, percent_delta: 1, cost_delta_usd: 0.5, window_cost_usd: 0.5, window_requests: 3, incomplete_requests: 0 }
      }
    })
    expect(wrapper.get('[data-test="estimated-total-cost"]').text()).toBe('T $50.00')
    expect(wrapper.attributes('title')).toContain('量化估计下限 $25.00')
    expect(wrapper.attributes('title')).toContain('low_percent_delta')
    expect(wrapper.attributes('title')).toContain('配对观测间已计价官方消耗增量 $0.5000')
    expect(wrapper.text()).not.toContain('Infinity')
    wrapper.unmount()
  })

  it.each([undefined, null, { requests: 0, tokens: 0, cost: 0 }, { requests: 0, tokens: 500, cost: 0 }])('无请求（含 requests=0 且 tokens>0）时不渲染统计行与孤立 T 徽标，悬停提示保留官方估值', (windowStats) => {
    const wrapper = mount(UsageProgressBar, {
      props: {
        label: '7d', utilization: 0, color: 'emerald', windowStats, estimatedTotalCost: 66.23,
        officialQuota: {
          status: 'collecting', reason: 'insufficient_samples', historical: true, total_usd: 66.23,
          samples: 3, percent_delta: 40, cost_delta_usd: 20,
          window_cost_usd: 0, window_requests: 0, incomplete_requests: 0
        }
      }
    })
    expect(wrapper.find('[data-test="estimated-total-cost"]').exists()).toBe(false)
    expect(wrapper.text()).not.toContain('T $')
    expect(wrapper.text()).not.toContain('req')
    expect(wrapper.text()).not.toContain('A $')
    expect(wrapper.text()).not.toContain('U $')
    const title = wrapper.attributes('title')
    expect(title).toContain(zhAccounts.accounts.usageWindow.officialCapacityHistorical)
    expect(title).toContain('officialCapacity')
    expect(title).toContain('officialWindowCost')
    wrapper.unmount()
  })

  it('未传入 estimatedTotalCost 时（如 5h 窗口）不新增 T 徽标，仅在悬停提示展示官方估值', () => {
    const wrapper = mount(UsageProgressBar, {
      props: {
        label: '5h', utilization: 25, color: 'indigo',
        officialQuota: {
          status: 'ready', reason: '', total_usd: 17,
          samples: 3, percent_delta: 20, cost_delta_usd: 3.4,
          window_cost_usd: 3.4, window_requests: 3, incomplete_requests: 0
        }
      }
    })
    expect(wrapper.find('[data-test="estimated-total-cost"]').exists()).toBe(false)
    expect(wrapper.attributes('title')).toContain('officialCapacity')
    wrapper.unmount()
  })

  it('官方对象无金额时，即使传入旧估算也不显示 T 或旧口径提示', () => {
    const wrapper = mount(UsageProgressBar, {
      props: {
        label: '7d', utilization: 1, color: 'emerald', estimatedTotalCost: 50,
        windowStats: { requests: 1, tokens: 100, cost: 0.5 },
        officialQuota: { status: 'collecting', reason: 'insufficient_samples', samples: 1,
          percent_delta: 0, cost_delta_usd: 0, window_cost_usd: 0.5, window_requests: 1, incomplete_requests: 0 }
      }
    })
    expect(wrapper.find('[data-test="estimated-total-cost"]').exists()).toBe(false)
    const title = wrapper.attributes('title')
    expect(title).not.toContain('estimatedTotalCostTooltip')
    expect(title).toContain('insufficient_samples')
    wrapper.unmount()
  })

  it.each([
    { total: 0, lower: 0, upper: 5, reason: '' },
    { total: 50, lower: 0, upper: 100, reason: '' },
    { total: 50, lower: 25, upper: undefined, reason: 'low_percent_delta' }
  ])('显示 ready 官方金额与合法边界，不受旧估算影响 (%o)', ({ total, lower, upper, reason }) => {
    const wrapper = mount(UsageProgressBar, {
      props: {
        label: '5h', utilization: 1, color: 'indigo',
        windowStats: { requests: 3, tokens: 100, cost: 0.5 }, estimatedTotalCost: 999,
        officialQuota: {
          status: 'ready', reason, total_usd: total, lower_usd: lower, upper_usd: upper,
          samples: 3, percent_delta: 1, cost_delta_usd: 0.5,
          window_cost_usd: 0.5, window_requests: 3, incomplete_requests: 0
        }
      }
    })
    expect(wrapper.get('[data-test="estimated-total-cost"]').text()).toBe(`T $${total.toFixed(2)}`)
    expect(wrapper.attributes('title')).toContain(upper == null
      ? '量化估计下限 $25.00'
      : `量化估计范围 $${lower.toFixed(2)}～$${upper.toFixed(2)}`)
    expect(wrapper.attributes('title')).not.toContain('estimatedTotalCostTooltip')
    expect(wrapper.text()).not.toContain('999')
    wrapper.unmount()
  })

  it('响应官方采集中、历史估计、当前估计与旧路径切换，提示保留样本时间', async () => {
    const collecting: OpenAIQuotaEstimate = {
      status: 'collecting', reason: 'insufficient_samples', samples: 1,
      percent_delta: 0, cost_delta_usd: 0, window_cost_usd: 0, window_requests: 0, incomplete_requests: 0
    }
    const wrapper = mount(UsageProgressBar, {
      props: {
        label: '7d', utilization: 40, color: 'emerald',
        windowStats: { requests: 3, tokens: 100, cost: 10 }, estimatedTotalCost: 999, officialQuota: collecting
      }
    })
    expect(wrapper.find('[data-test="estimated-total-cost"]').exists()).toBe(false)
    const sampleFrom = '2026-03-15T22:00:00Z'
    const sampleTo = '2026-03-16T23:00:00Z'
    const historical: OpenAIQuotaEstimate = {
      ...collecting, total_usd: 50, historical: true, samples: 3, percent_delta: 20, cost_delta_usd: 10,
      sample_from: sampleFrom, sample_to: sampleTo, updated_at: '2026-03-17T00:00:00Z'
    }
    await wrapper.setProps({ officialQuota: historical })
    await wrapper.trigger('mouseenter')
    expect(wrapper.get('[data-test="estimated-total-cost"]').text()).toBe('T $50.00')
    const title = wrapper.attributes('title')
    expect(title).toContain(zhAccounts.accounts.usageWindow.officialCapacityHistorical)
    expect(title).toContain(`${formatDateTime(sampleFrom)} — ${formatDateTime(sampleTo)}`)
    expect(title).toContain(formatDateTime(historical.updated_at))
    expect(wrapper.get('[data-test="estimated-total-cost"]').attributes('title')).toBe(title)
    await wrapper.setProps({ officialQuota: { ...historical, status: 'ready', reason: '', historical: false, total_usd: 0, lower_usd: 0 } })
    expect(wrapper.get('[data-test="estimated-total-cost"]').text()).toBe('T $0.00')
    expect(wrapper.attributes('title')).not.toContain(zhAccounts.accounts.usageWindow.officialCapacityHistorical)
    await wrapper.setProps({ officialQuota: collecting })
    expect(wrapper.find('[data-test="estimated-total-cost"]').exists()).toBe(false)
    await wrapper.setProps({ officialQuota: undefined })
    expect(wrapper.get('[data-test="estimated-total-cost"]').text()).toBe('T $999.00')
    expect(wrapper.attributes('title')).toBe('admin.accounts.usageWindow.estimatedTotalCostTooltip')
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

  it('labelWidth 默认 fixed：标签保持定宽居中，百分比列不变', () => {
    const wrapper = mount(UsageProgressBar, {
      props: { label: '5h', utilization: 30, color: 'indigo' }
    })

    const label = wrapper.get('.gap-1 > span')
    expect(label.classes()).toContain('w-[32px]')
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
