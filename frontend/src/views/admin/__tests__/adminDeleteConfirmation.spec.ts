import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { enableAutoUnmount, flushPromises, shallowMount } from '@vue/test-utils'
import { createPinia } from 'pinia'
import { type Component } from 'vue'
import AccountsView from '../AccountsView.vue'
import GroupsView from '../GroupsView.vue'
import ChannelsView from '../ChannelsView.vue'
import PromoCodesView from '../PromoCodesView.vue'
import ProxiesView from '../ProxiesView.vue'
import RedeemView from '../RedeemView.vue'
import UsersView from '../UsersView.vue'
import AnnouncementsView from '../AnnouncementsView.vue'
import ChannelMonitorView from '../ChannelMonitorView.vue'
import AdminPaymentPlansView from '../orders/AdminPaymentPlansView.vue'
import OpsAlertRulesCard from '../ops/components/OpsAlertRulesCard.vue'
import TLSFingerprintProfilesModal from '@/components/admin/TLSFingerprintProfilesModal.vue'
import ErrorPassthroughRulesModal from '@/components/admin/ErrorPassthroughRulesModal.vue'
import ScheduledTestsPanel from '@/components/admin/account/ScheduledTestsPanel.vue'
import MonitorTemplateManagerDialog from '@/components/admin/monitor/MonitorTemplateManagerDialog.vue'
import ConfirmDialog from '@/components/common/ConfirmDialog.vue'

const mocks = vi.hoisted(() => {
  const deleteRequest = vi.fn()
  const list = vi.fn()
  const all = vi.fn()
  const arrayList = vi.fn()
  const api = {
    accounts: { list, listWithEtag: vi.fn(), getBatchTodayStats: vi.fn(), getUpstreamBillingProbeSettings: vi.fn(), delete: deleteRequest },
    groups: { list, getAll: all, getAllIncludingInactive: all, getUsageSummary: all, getCapacitySummary: all, getLiveCapability: vi.fn(), getModelAllowlistCandidates: all, delete: deleteRequest },
    channels: { list, remove: deleteRequest }, promo: { list, delete: deleteRequest }, redeem: { list, delete: deleteRequest },
    users: { list, delete: deleteRequest, getBatchPlatformQuotas: vi.fn() },
    userAttributes: { listEnabledDefinitions: all, getBatchUserAttributeValues: vi.fn() },
    usage: { getBatchUsersUsage: vi.fn() },
    proxies: { list, getAll: all, getAllWithCount: all, delete: deleteRequest, batchDelete: vi.fn() },
    announcements: { list, delete: deleteRequest }, channelMonitor: { list, del: deleteRequest },
    settings: { getWebSearchEmulationConfig: vi.fn() },
    tlsFingerprintProfiles: { list: arrayList, delete: deleteRequest },
    errorPassthrough: { list: arrayList, delete: deleteRequest },
    scheduledTests: { listByAccount: arrayList, delete: deleteRequest },
    channelMonitorTemplate: { list, del: deleteRequest },
  }
  return { api, list, all, arrayList, deleteRequest, getPlans: vi.fn(), showError: vi.fn(), showSuccess: vi.fn() }
})
vi.mock('@/api/admin', () => ({ adminAPI: mocks.api, default: mocks.api }))
vi.mock('@/api', () => ({ adminAPI: mocks.api }))
vi.mock('@/api/admin/payment', () => ({ adminPaymentAPI: { getPlans: mocks.getPlans, getConfig: vi.fn().mockResolvedValue({ data: {} }), deletePlan: mocks.deleteRequest } }))
vi.mock('@/api/admin/ops', () => ({ opsAPI: { listAlertRules: mocks.arrayList, deleteAlertRule: mocks.deleteRequest } }))
vi.mock('@/stores/app', () => ({ useAppStore: () => mocks }))
vi.mock('@/stores/auth', () => ({ useAuthStore: () => ({ user: { id: 1, role: 'admin' }, token: 'test', isSimpleMode: false }) }))
vi.mock('@/utils/featureFlags', async original => ({ ...await original<typeof import('@/utils/featureFlags')>(), isChannelMonitorV1Mode: () => true }))
vi.mock('vue-i18n', async original => ({ ...await original<typeof import('vue-i18n')>(), useI18n: () => ({ t: (key: string) => key }) }))

enableAutoUnmount(afterEach)
afterEach(() => vi.restoreAllMocks())
const row = {
  id: 7, name: 'delete target', email: 'target@example.com', role: 'user', platform: 'openai',
  provider: 'anthropic', status: 'active', type: 'apikey', enabled: true, schedulable: true,
  group_ids: [], groups: [], credentials: {}, extra: {}, account_count: 0, subscription_type: 'standard',
  subscriptions: [], allowed_groups: [], balance: 10, body_override_mode: 'off', associated_monitors: 0,
  error_codes: [], keywords: [], platforms: [], config: {}, priority: 1,
  metric_type: 'error_rate', operator: '>', threshold: 1, severity: 'P1', window_minutes: 1,
  sustained_minutes: 2, cooldown_minutes: 10, model_id: 'test-model', cron_expression: '0 * * * *',
}
beforeEach(() => {
  vi.clearAllMocks()
  localStorage.clear()
  vi.spyOn(console, 'error').mockImplementation(() => {})
  mocks.list.mockResolvedValue({ items: [{ ...row }], total: 1, page: 1, page_size: 20, pages: 1 })
  mocks.all.mockResolvedValue([])
  mocks.arrayList.mockResolvedValue([{ ...row }])
  mocks.getPlans.mockResolvedValue({ data: [{ ...row, features: [] }] })
  mocks.api.accounts.listWithEtag.mockResolvedValue({ notModified: true, etag: null, data: null })
  mocks.api.accounts.getBatchTodayStats.mockResolvedValue({ stats: {} })
  mocks.api.accounts.getUpstreamBillingProbeSettings.mockResolvedValue({ enabled: false })
  mocks.api.groups.getLiveCapability.mockResolvedValue({ supported: false })
  mocks.api.settings.getWebSearchEmulationConfig.mockResolvedValue({ enabled: false })
  mocks.api.usage.getBatchUsersUsage.mockResolvedValue({ stats: {} })
  mocks.api.userAttributes.getBatchUserAttributeValues.mockResolvedValue({ values: {} })
})

async function mountView(component: Component, props: Record<string, unknown> = {}) {
  if (component === RedeemView) {
    mocks.list.mockResolvedValue({ items: [{ ...row, status: 'unused' }], total: 1, page: 1, page_size: 20, pages: 1 })
  }
  const wrapper = shallowMount(component, {
    props,
    global: {
      plugins: [createPinia()],
      stubs: {
        AppLayout: { template: '<main><slot /></main>' },
        TablePageLayout: { template: '<section><slot name="filters" /><slot name="table" /><slot name="pagination" /></section>' },
        DataTable: {
          props: ['data'],
          template: `<div><div v-for="row in data" :key="row.id" :data-row="row.id">
            <slot name="cell-select" :row="row" />
            <slot name="cell-actions" :row="row" />
          </div></div>`,
        },
        BaseDialog: { props: ['show'], template: '<section v-if="show"><slot /><slot name="footer" /></section>' },
        ConfirmDialog: false, MonitorActionsCell: false, Teleport: true,
      },
    },
  })
  if ('show' in props) await wrapper.setProps({ show: true })
  await flushPromises()
  return wrapper
}

describe('admin asynchronous delete confirmation', () => {
  it.each([
    ['accounts', AccountsView, {}], ['groups', GroupsView, {}], ['channels', ChannelsView, {}],
    ['promo codes', PromoCodesView, {}], ['proxies', ProxiesView, {}], ['redeem codes', RedeemView, {}],
    ['users', UsersView, {}], ['announcements', AnnouncementsView, {}], ['channel monitors', ChannelMonitorView, {}],
    ['payment plans', AdminPaymentPlansView, {}], ['alert rules', OpsAlertRulesCard, {}],
    ['TLS profiles', TLSFingerprintProfilesModal, { show: false }],
    ['error rules', ErrorPassthroughRulesModal, { show: false }],
    ['scheduled tests', ScheduledTestsPanel, { show: false, accountId: 1, modelOptions: [] }],
    ['monitor templates', MonitorTemplateManagerDialog, { show: false }],
  ] as const)('locks %s deletion, preserves its target after failure, and closes after retry', async (_name, component, props) => {
    let fail!: (error: unknown) => void
    mocks.deleteRequest.mockImplementationOnce(() => new Promise((_resolve, reject) => { fail = reject }))
    const wrapper = await mountView(component, props)
    if (component === UsersView) {
      await wrapper.findAll('button').find(button => button.text() === 'common.more')!.trigger('click')
    }
    const openButton = wrapper.findAll('button').find(button =>
      button.text() === 'common.delete' || ['common.delete', 'admin.scheduledTests.deletePlan'].includes(button.attributes('title'))
    )
    expect(openButton).toBeDefined()
    await openButton!.trigger('click')
    const dialog = wrapper.findAllComponents(ConfirmDialog).find(dialog => dialog.props('show'))!
    expect(dialog).toBeDefined()
    const confirm = dialog.findAll('button').find(button => ['common.delete', 'common.confirm'].includes(button.text()))!
    const cancel = dialog.findAll('button').find(button => button.text() === 'common.cancel')!
    await confirm.trigger('click')
    await confirm.trigger('click')
    await cancel.trigger('click')
    dialog.vm.$emit('confirm')
    await flushPromises()
    expect(mocks.deleteRequest.mock.calls).toEqual([[7]])
    expect(dialog.props('show')).toBe(true)
    expect(dialog.props('loading')).toBe(true)
    expect(confirm.attributes('disabled')).toBeDefined()
    expect(cancel.attributes('disabled')).toBeDefined()
    fail(new Error('Delete unavailable'))
    await flushPromises()
    expect(dialog.props('show')).toBe(true)
    expect(dialog.props('loading')).toBe(false)
    expect(mocks.showError).toHaveBeenCalled()
    mocks.deleteRequest.mockResolvedValueOnce({})
    await confirm.trigger('click')
    await flushPromises()
    expect(mocks.deleteRequest.mock.calls).toEqual([[7], [7]])
    expect(dialog.props('show')).toBe(false)
    expect(dialog.props('loading')).toBe(false)
  })

  it('retries the confirmed proxies and keeps a selection made after confirmation opened', async () => {
    const batchDelete = mocks.api.proxies.batchDelete
    let fail!: (error: Error) => void
    batchDelete.mockImplementationOnce(() => new Promise((_resolve, reject) => { fail = reject }))
    mocks.list.mockResolvedValue({ items: [row, { ...row, id: 8 }], total: 2, page: 1, page_size: 20, pages: 1 })
    const wrapper = await mountView(ProxiesView)
    const first = wrapper.get<HTMLInputElement>('[data-row="7"] input[type="checkbox"]')
    const second = wrapper.get<HTMLInputElement>('[data-row="8"] input[type="checkbox"]')
    await first.setValue(true)
    await wrapper.get('button[title="admin.proxies.batchDeleteAction"]').trigger('click')
    const dialog = wrapper.findAllComponents(ConfirmDialog).find(dialog => dialog.props('show'))!
    await second.setValue(true)
    const confirm = dialog.findAll('button').find(button => button.text() === 'common.delete')!
    await confirm.trigger('click')
    dialog.vm.$emit('confirm')
    await flushPromises()
    expect(batchDelete.mock.calls).toEqual([[[7]]])
    fail(new Error('Delete unavailable'))
    await flushPromises()
    expect(dialog.props('show')).toBe(true)
    batchDelete.mockResolvedValueOnce({ deleted_ids: [7], skipped: [] })
    await confirm.trigger('click')
    await flushPromises()
    expect(batchDelete.mock.calls).toEqual([[[7]], [[7]]])
    expect(dialog.props('show')).toBe(false)
    expect(first.element.checked).toBe(false)
    expect(second.element.checked).toBe(true)
  })
})
