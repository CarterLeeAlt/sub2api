import { createPinia } from 'pinia'
import { mount } from '@vue/test-utils'
import { expect, it, vi } from 'vitest'
import GroupBadge from '../GroupBadge.vue'

vi.mock('vue-i18n', async (original) => ({ ...await original<typeof import('vue-i18n')>(), useI18n: () => ({ t: (key: string) => key }) }))

it.each([
  [{ userRateMultiplier: null }, '2x'],
  [{ userRateMultiplier: 0 }, '0x'],
  [{ subscriptionType: 'subscription' as const }, 'groups.subscription'],
  [{ subscriptionType: 'subscription' as const, daysRemaining: 5 }, 'admin.users.daysRemaining'],
  [{ subscriptionType: 'subscription' as const, alwaysShowRate: true }, '2x'],
  [{ showRate: false }, 'Group'],
])('preserves shared caller semantics for %j', (extra, expected) => {
  const wrapper = mount(GroupBadge, { props: { name: 'Group', rateMultiplier: 2, ...extra }, global: { plugins: [createPinia()], stubs: { PlatformIcon: true } } })
  expect(wrapper.text()).toContain(expected)
  if ('showRate' in extra) expect(wrapper.text()).toBe('Group')
  wrapper.unmount()
})
