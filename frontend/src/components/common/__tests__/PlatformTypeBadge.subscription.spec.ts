import { DOMWrapper, flushPromises, mount, type VueWrapper } from '@vue/test-utils'
import { createI18n } from 'vue-i18n'
import { afterEach, describe, expect, it, vi } from 'vitest'

import accountMessages from '@/i18n/locales/zh/admin/accounts'
import FloatingTooltip from '../FloatingTooltip.vue'
import PlatformTypeBadge from '../PlatformTypeBadge.vue'

const expiresAt = '2026-12-30T18:13:12Z'
const beforeExpiry = Date.parse('2026-12-30T18:13:11Z')
const afterExpiry = Date.parse('2026-12-30T18:13:13Z')
let wrapper: VueWrapper | undefined

function mountBadge(props: Partial<InstanceType<typeof PlatformTypeBadge>['$props']> = {}) {
  const i18n = createI18n({ legacy: false, locale: 'zh', messages: { zh: { admin: accountMessages } } })
  const badge = mount(PlatformTypeBadge, {
    attachTo: document.body,
    global: { plugins: [i18n] },
    props: { platform: 'openai', type: 'oauth', planType: 'plus', subscriptionExpiresAt: expiresAt, now: beforeExpiry, ...props }
  })
  wrapper = badge
  return badge
}

function tooltip() {
  return new DOMWrapper(document.querySelector<HTMLElement>('[role="tooltip"]')!)
}

function hover(trigger: DOMWrapper<HTMLButtonElement>) {
  return new DOMWrapper(trigger.element.parentElement!).trigger('mouseenter')
}

afterEach(() => {
  wrapper?.unmount()
  wrapper = undefined
})

describe('PlatformTypeBadge subscription expiration', () => {
  it('shows a single Singapore date and time colored by accuracy without a trailing chip', () => {
    const badge = mountBadge({ subscriptionExpiresSource: 'subscriptions_active_until' })
    const trigger = badge.get('button')
    expect(trigger.findAll('span:not([hidden])').map(span => span.text())).toEqual(['到期 2026-12-31 02:13:12'])
    expect(trigger.classes()).toEqual(expect.arrayContaining(['whitespace-nowrap', 'tabular-nums', 'text-emerald-600', 'dark:text-emerald-400']))
    expect(trigger.text()).not.toContain('UTC+8')
    expect(trigger.text()).not.toContain('精准')
    expect(badge.findComponent(FloatingTooltip).exists()).toBe(true)
  })

  it.each([
    ['2026-12-30T18:13:12Z', '2026-12-30 18:13:12', 'UTC+0'],
    ['2026-12-30T18:13:12+00:00', '2026-12-30 18:13:12', 'UTC+0'],
    ['2026-12-30T18:13:12-00:00', '2026-12-30 18:13:12', 'UTC+0'],
    ['2026-12-31T02:13:12+08:00', '2026-12-31 02:13:12', 'UTC+8'],
    ['2026-12-30T13:13:12-05:00', '2026-12-30 13:13:12', 'UTC-5'],
    ['2026-12-30T23:43:12+05:30', '2026-12-30 23:43:12', 'UTC+5:30'],
    ['2026-12-30T14:43:12.123456789-03:30', '2026-12-30 14:43:12', 'UTC-3:30']
  ])('preserves the original wall time and offset for %s', async (raw, original, offset) => {
    const badge = mountBadge({ subscriptionExpiresAt: raw })
    await hover(badge.get('button'))

    expect(tooltip().isVisible()).toBe(true)
    expect(tooltip().text()).toContain('新加坡时间：2026-12-31 02:13:12 (UTC+8)')
    expect(tooltip().text()).toContain(`原始账单时间：${original} (${offset})`)
    expect(tooltip().text()).toContain(`原始字段值：${raw}`)
  })

  it('renders midnight as 00:00:00 on the new day', () => {
    const badge = mountBadge({ subscriptionExpiresAt: '2026-12-30T16:00:00Z' })
    expect(badge.get('button').text()).toContain('到期 2026-12-31 00:00:00')
  })

  it.each(['2026-12-30', '2026-12-30T18:13:12', '2026-12-30 18:13'])('keeps the original value when %s lacks a complete timestamp', async raw => {
    const badge = mountBadge({ subscriptionExpiresAt: raw })
    const trigger = badge.get('button')
    expect(trigger.text()).toContain(`到期 ${raw}`)

    await hover(trigger)
    expect(tooltip().text()).toContain('新加坡时间：无法换算')
    expect(tooltip().text()).toContain(`原始账单时间：${raw} (未含完整时间或时区偏移)`)
    expect(tooltip().text()).not.toContain('UTC+8')
  })

  it.each([
    ['2026-12-30T18:13+05:30', 'UTC+5:30'],
    ['2026-12-30T18:13Z', 'UTC+0']
  ])('displays the offset on %s without inventing seconds', async (raw, offset) => {
    const badge = mountBadge({ subscriptionExpiresAt: raw })
    await hover(badge.get('button'))
    expect(tooltip().text()).toContain('新加坡时间：无法换算')
    expect(tooltip().text()).toContain(`原始账单时间：2026-12-30 18:13 (${offset})`)
    expect(tooltip().text()).toContain(`原始字段值：${raw}`)
  })

  it.each(['not-a-date', '2026-02-30T18:13:12Z', '2026-12-30T24:00:00Z', '2026-12-30T18:13:12+08:70', '2026-02-30', ''])('hides invalid expiration %j', raw => {
    expect(mountBadge({ subscriptionExpiresAt: raw }).find('button').exists()).toBe(false)
  })

  it.each(['free', 'basic', 'X Basic', ''])('hides the expiration for plan %j', planType => {
    expect(mountBadge({ planType }).find('button').exists()).toBe(false)
  })

  it.each([
    ['subscriptions_active_until', '精准', 'text-emerald-600', 'dark:text-emerald-400', '订阅账单的有效截止时间'],
    ['entitlement_renews_at', '较准', 'text-blue-600', 'dark:text-blue-400', '来自权益记录的续费或取消时间（通常与账单时间一致）'],
    ['entitlement_expires_at', '约值', 'text-amber-600', 'dark:text-amber-400', '权益记录的到期时间'],
    ['', '约值', 'text-amber-600', 'dark:text-amber-400', '未记录可识别的时间来源'],
    [undefined, '约值', 'text-amber-600', 'dark:text-amber-400', '未记录可识别的时间来源'],
    ['id_token_active_until', '参考', 'text-gray-500', 'dark:text-gray-400', '登录令牌的订阅有效期']
  ])('colors the expiration line and shows tooltip accuracy details for %j', async (source, label, lightColor, darkColor, description) => {
    const badge = mountBadge({ subscriptionExpiresSource: source })
    const trigger = badge.get('button')
    expect(trigger.text()).toBe('到期 2026-12-31 02:13:12')
    expect(trigger.classes()).toEqual(expect.arrayContaining([lightColor, darkColor]))

    await hover(trigger)
    expect(tooltip().text()).toContain(`准确度 / 来源说明：${label} · `)
    expect(tooltip().text()).toContain(description)
  })

  it.each(['failed', 'cf_blocked', 'rate_limited'])('marks an expiration as needing a check after %s, only once it is past', async status => {
    const badge = mountBadge({ subscriptionExpiresSource: 'subscriptions_active_until', subscriptionCheckStatus: status })
    expect(badge.get('button').classes()).toContain('text-emerald-600')

    await badge.setProps({ now: Date.parse(expiresAt) })
    expect(badge.get('button').classes()).toContain('text-emerald-600')

    await badge.setProps({ now: afterExpiry })
    const trigger = badge.get('button')
    expect(trigger.text()).toBe('到期 2026-12-31 02:13:12')
    expect(trigger.classes()).toEqual(expect.arrayContaining(['text-red-600', 'dark:text-red-400']))
    await hover(trigger)
    expect(tooltip().text()).toContain('待核对 · 来自订阅账单的有效截止时间。记录的时间已过')
  })

  it('uses the last successful check relative to expiration without treating deactivation as a failed check', async () => {
    const badge = mountBadge({
      now: afterExpiry,
      subscriptionExpiresSource: 'entitlement_renews_at',
      subscriptionCheckStatus: 'ok',
      subscriptionCheckedAt: '2026-12-30T18:13:11Z'
    })
    expect(badge.get('button').classes()).toContain('text-red-600')

    await badge.setProps({ subscriptionCheckedAt: expiresAt })
    expect(badge.get('button').classes()).toContain('text-blue-600')

    await badge.setProps({ subscriptionCheckedAt: undefined, subscriptionCheckStatus: undefined })
    expect(badge.get('button').classes()).toContain('text-red-600')

    await badge.setProps({ subscriptionCheckedAt: undefined, subscriptionCheckStatus: 'deactivated' })
    expect(badge.get('button').classes()).toContain('text-blue-600')
  })

  it('supports hover, focus, click and dismissal through FloatingTooltip', async () => {
    const badge = mountBadge({ subscriptionWillRenew: false, subscriptionCheckedAt: '2026-12-30T16:10:20Z' })
    const trigger = badge.get('button')
    expect(tooltip().isVisible()).toBe(false)

    trigger.element.focus()
    expect(document.activeElement).toBe(trigger.element)
    await flushPromises()
    expect(tooltip().isVisible()).toBe(true)
    expect(trigger.attributes('aria-describedby')).toBe(tooltip().attributes('id'))
    expect(tooltip().text()).toContain('自动续费：否')
    expect(tooltip().text()).toContain('最近核对：2026-12-31 00:10:20 (UTC+8)')

    await trigger.trigger('keydown', { key: 'Escape' })
    expect(trigger.attributes('aria-describedby')).toBeUndefined()
    await vi.waitFor(() => expect(tooltip().isVisible()).toBe(false))

    await trigger.trigger('click')
    expect(tooltip().isVisible()).toBe(true)
    await trigger.trigger('click')
    expect(tooltip().isVisible()).toBe(true)

    trigger.element.blur()
    await vi.waitFor(() => expect(tooltip().isVisible()).toBe(false))
    await hover(trigger)
    expect(tooltip().isVisible()).toBe(true)
    await badge.setProps({ subscriptionWillRenew: true })
    expect(tooltip().text()).toContain('自动续费：是')
    await badge.setProps({ subscriptionWillRenew: undefined, subscriptionCheckedAt: undefined })
    expect(tooltip().text()).not.toMatch(/自动续费|最近核对/)
  })

  it('keeps the expiration available for paid Grok accounts without OpenAI accuracy text', async () => {
    const badge = mountBadge({ platform: 'grok', planType: 'supergrok', subscriptionExpiresSource: 'id_token_active_until' })
    const trigger = badge.get('button')
    expect(trigger.text()).toBe('到期 2026-12-31 02:13:12')
    expect(trigger.classes()).toEqual(expect.arrayContaining(['text-gray-600', 'dark:text-gray-400']))

    await hover(trigger)
    expect(tooltip().text()).not.toContain('准确度 / 来源说明')
  })

  it('applies independent rounded-md corners to every badge across row 1 and row 2 without adding horizontal gaps', () => {
    const badge = mountBadge({ privacyMode: 'training_off' })
    const rows = badge.findAll(':scope > div')
    expect(rows.length).toBeGreaterThanOrEqual(2)
    expect(badge.classes()).toContain('items-start')
    expect(badge.classes()).toContain('gap-0.5')

    for (const row of rows.slice(0, 2)) {
      expect(row.classes()).not.toContain('overflow-hidden')
      expect(row.classes()).not.toContain('rounded-md')
      expect(row.classes().some(cls => cls.startsWith('gap-'))).toBe(false)
      const tags = row.findAll(':scope > span')
      expect(tags).toHaveLength(2)
      for (const tag of tags) {
        expect(tag.classes()).toContain('rounded-md')
      }
    }
  })
})
