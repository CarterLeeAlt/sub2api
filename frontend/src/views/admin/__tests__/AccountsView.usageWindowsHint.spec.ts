import { beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'

import AccountsView from '../AccountsView.vue'

const {
  listAccounts,
  listWithEtag,
  getBatchTodayStats,
  getBatchUsage,
  getAllProxies,
  getAllGroups
} = vi.hoisted(() => ({
  listAccounts: vi.fn(),
  listWithEtag: vi.fn(),
  getBatchTodayStats: vi.fn(),
  getBatchUsage: vi.fn(),
  getAllProxies: vi.fn(),
  getAllGroups: vi.fn()
}))

vi.mock('@/api/admin', () => ({
  adminAPI: {
    accounts: {
      list: listAccounts,
      listWithEtag,
      getBatchTodayStats,
      getBatchUsage,
      getUpstreamBillingProbeSettings: vi.fn().mockResolvedValue({ enabled: true, interval_minutes: 30 }),
      delete: vi.fn(),
      batchClearError: vi.fn(),
      batchRefresh: vi.fn(),
      toggleSchedulable: vi.fn()
    },
    proxies: {
      getAllWithCount: getAllProxies
    },
    groups: {
      getAll: getAllGroups
    }
  }
}))

vi.mock('@/stores/app', () => ({
  useAppStore: () => ({
    showError: vi.fn(),
    showSuccess: vi.fn(),
    showInfo: vi.fn()
  })
}))

vi.mock('@/stores/auth', () => ({
  useAuthStore: () => ({
    token: 'test-token'
  })
}))

vi.mock('vue-i18n', async () => {
  const actual = await vi.importActual<typeof import('vue-i18n')>('vue-i18n')
  return {
    ...actual,
    useI18n: () => ({
      t: (key: string) => key
    })
  }
})

// Render the per-column header slots so we can assert the usage-window header hint.
const DataTableStub = {
  props: ['columns', 'data'],
  template: `
    <div data-test="data-table">
      <template v-for="column in columns" :key="column.key">
        <div v-if="column.key === 'usage'" data-test="usage-header">
          <slot :name="'header-' + column.key" :column="column" />
        </div>
        <div v-if="column.key === 'upstream_billing_rate'" data-test="upstream-billing-header">
          <slot :name="'header-' + column.key" :column="column" />
        </div>
      </template>
      <div v-for="row in data" :key="row.id">
        <div data-test="account-rate"><slot name="cell-rate_multiplier" :row="row" /></div>
        <slot name="cell-usage" :row="row" />
      </div>
    </div>
  `
}

// Expose the content passed to HelpTooltip without dealing with its <Teleport>.
const HelpTooltipStub = {
  props: ['content', 'widthClass'],
  template: '<span data-test="usage-windows-hint">{{ content }}</span>'
}

const AccountUsageCellStub = {
  props: ['account', 'requestBatchedUsage'],
  emits: ['account-updated'],
  methods: {
    requestUsage() {
      this.requestBatchedUsage?.(this.account)
    },
    emitSavedAccount() {
      this.$emit('account-updated', {
        ...this.account,
        credentials: {
          ...(this.account.credentials ?? {}),
          account_scheduling_threshold: 100
        },
        updated_at: '2026-08-17T06:05:25Z'
      })
    }
  },
  template: `
    <div>
      <span data-test="account-threshold">{{ account.credentials?.account_scheduling_threshold ?? 'default' }}</span>
      <button data-test="request-usage" @click="requestUsage">request</button>
      <button data-test="save-account" @click="emitSavedAccount">save</button>
    </div>
  `
}

function mountView() {
  return mount(AccountsView, {
    global: {
      stubs: {
        AppLayout: { template: '<div><slot /></div>' },
        TablePageLayout: {
          template: '<div><slot name="filters" /><slot name="table" /><slot name="pagination" /></div>'
        },
        DataTable: DataTableStub,
        HelpTooltip: HelpTooltipStub,
        Pagination: true,
        ConfirmDialog: true,
        AccountTableActions: { template: '<div><slot name="beforeCreate" /><slot name="after" /></div>' },
        AccountTableFilters: {
          props: ['groups'],
          template: '<div data-test="account-filters" :data-group-count="groups.length"></div>'
        },
        AccountBulkActionsBar: true,
        AccountActionMenu: true,
        ImportDataModal: true,
        ReAuthAccountModal: true,
        AccountTestModal: true,
        AccountStatsModal: true,
        ScheduledTestsPanel: true,
        SyncFromCrsModal: true,
        TempUnschedStatusModal: true,
        ErrorPassthroughRulesModal: true,
        TLSFingerprintProfilesModal: true,
        CreateAccountModal: true,
        EditAccountModal: true,
        BulkEditAccountModal: true,
        PlatformTypeBadge: true,
        AccountCapacityCell: true,
        AccountStatusIndicator: true,
        AccountTodayStatsCell: true,
        AccountGroupsCell: true,
        AccountUsageCell: AccountUsageCellStub,
        Icon: true
      }
    }
  })
}

describe('admin AccountsView usage windows hint', () => {
  beforeEach(() => {
    localStorage.clear()

    listAccounts.mockReset()
    listWithEtag.mockReset()
    getBatchTodayStats.mockReset()
    getBatchUsage.mockReset()
    getAllProxies.mockReset()
    getAllGroups.mockReset()

    listAccounts.mockResolvedValue({
      items: [],
      total: 0,
      page: 1,
      page_size: 20,
      pages: 0
    })
    listWithEtag.mockResolvedValue({
      notModified: true,
      etag: null,
      data: null
    })
    getBatchTodayStats.mockResolvedValue({ stats: {} })
    getBatchUsage.mockResolvedValue({ usage: {}, errors: {}, account_updates: {} })
    getAllProxies.mockResolvedValue([])
    getAllGroups.mockResolvedValue([])
  })

  it('keeps groups available when loading proxies fails', async () => {
    getAllProxies.mockRejectedValue(new Error('proxy service unavailable'))
    getAllGroups.mockResolvedValue([{ id: 7, name: 'production' }])

    const wrapper = mountView()
    await flushPromises()

    expect(wrapper.get('[data-test="account-filters"]').attributes('data-group-count')).toBe('1')
  })

  it('renders an explanatory tooltip next to the usage windows column header', async () => {
    const wrapper = mountView()
    await flushPromises()

    const header = wrapper.find('[data-test="usage-header"]')
    expect(header.exists()).toBe(true)
    // Column label is still shown alongside the help icon.
    expect(header.text()).toContain('admin.accounts.columns.usageWindows')

    const hint = wrapper.find('[data-test="usage-windows-hint"]')
    expect(hint.exists()).toBe(true)
    expect(hint.text()).toBe('admin.accounts.usageWindowsHint')
  })

  it('keeps Ollama Cloud in the single usage column and ignores legacy column preferences', async () => {
    localStorage.setItem('account-hidden-columns', JSON.stringify(['ollama_cloud_usage']))
    const wrapper = mountView()
    await flushPromises()

    const columns = wrapper.getComponent(DataTableStub).props('columns') as Array<{ key: string }>
    expect(columns.filter(column => column.key === 'usage')).toHaveLength(1)
    expect(columns.some(column => column.key === 'ollama_cloud_usage')).toBe(false)
  })

  it('renders the upstream billing trust warning next to the declared-rate column', async () => {
    const wrapper = mountView()
    await flushPromises()

    const header = wrapper.find('[data-test="upstream-billing-header"]')
    expect(header.exists()).toBe(true)
    expect(header.text()).toContain('admin.accounts.columns.upstreamBillingRate')
    expect(wrapper.findAll('[data-test="usage-windows-hint"]').some(node =>
      node.text() === 'admin.accounts.upstreamBilling.trustWarning'
    )).toBe(true)
    const columns = wrapper.getComponent(DataTableStub).props('columns') as Array<{ key: string; sortable: boolean }>
    expect(columns.find(column => column.key === 'upstream_billing_rate')?.sortable).toBe(true)
  })

  it('shows account multipliers with enough precision to match declared rates', async () => {
    listAccounts.mockResolvedValueOnce({
      items: [{
        id: 7,
        name: 'precision-account',
        platform: 'gemini',
        type: 'apikey',
        status: 'active',
        schedulable: true,
        rate_multiplier: 0.065,
        extra: {
          upstream_billing_probe_enabled: true,
          upstream_billing_rate_sync_enabled: true
        },
        created_at: '2026-07-13T00:00:00Z',
        updated_at: '2026-07-13T00:00:00Z'
      }],
      total: 1,
      page: 1,
      page_size: 20,
      pages: 1
    })

    const wrapper = mountView()
    await flushPromises()

    expect(wrapper.get('[data-test="account-rate"]').text()).toBe('0.065x')
    const indicator = wrapper.get('[data-testid="account-rate-sync-indicator"]')
    expect(indicator.attributes('title')).toBe('admin.accounts.upstreamBilling.syncedRateTooltip')
  })

  it('ignores a late usage row captured before an account override save', async () => {
    const staleAccount = {
      id: 41,
      name: 'codex-account',
      platform: 'openai',
      type: 'oauth',
      status: 'active',
      schedulable: true,
      credentials: {},
      created_at: '2026-08-17T06:00:00Z',
      updated_at: '2026-08-17T06:00:00Z'
    }
    listAccounts.mockResolvedValueOnce({
      items: [staleAccount],
      total: 1,
      page: 1,
      page_size: 20,
      pages: 1
    })

    let resolveUsage!: (value: unknown) => void
    getBatchUsage.mockReturnValueOnce(new Promise(resolve => {
      resolveUsage = resolve
    }))

    const wrapper = mountView()
    await flushPromises()
    await wrapper.get('[data-test="request-usage"]').trigger('click')
    await vi.waitFor(() => expect(getBatchUsage).toHaveBeenCalledWith([41], false, expect.any(AbortSignal)))

    await wrapper.get('[data-test="save-account"]').trigger('click')
    expect(wrapper.get('[data-test="account-threshold"]').text()).toBe('100')

    resolveUsage({
      usage: { '41': { plan_type: 'team' } },
      errors: {},
      account_updates: { '41': staleAccount }
    })
    await flushPromises()

    expect(wrapper.get('[data-test="account-threshold"]').text()).toBe('100')
  })

  it('queries one backend-sized batch at a time and continues after a failed batch', async () => {
    const accounts = Array.from({ length: 13 }, (_, index) => ({
      id: index + 1, name: `account-${index}`, platform: 'openai', type: 'oauth',
      status: 'active', schedulable: true, credentials: {},
      created_at: '2026-08-17T06:00:00Z', updated_at: '2026-08-17T06:00:00Z'
    }))
    listAccounts.mockResolvedValueOnce({ items: accounts, total: 13, page: 1, page_size: 20, pages: 1 })
    let rejectFirst!: (reason: Error) => void
    getBatchUsage.mockReturnValueOnce(new Promise((_resolve, reject) => { rejectFirst = reject }))
    const wrapper = mountView()
    await flushPromises()
    await Promise.all(wrapper.findAll('[data-test="request-usage"]').map(button => button.trigger('click')))
    await vi.waitFor(() => expect(getBatchUsage).toHaveBeenCalledTimes(1))
    expect(getBatchUsage).toHaveBeenNthCalledWith(1, [1, 2, 3, 4, 5, 6], false, expect.any(AbortSignal))
    rejectFirst(new Error('upstream temporarily unavailable'))
    await vi.waitFor(() => expect(getBatchUsage).toHaveBeenCalledTimes(3))
    expect(getBatchUsage).toHaveBeenNthCalledWith(2, [7, 8, 9, 10, 11, 12], false, expect.any(AbortSignal))
    expect(getBatchUsage).toHaveBeenNthCalledWith(3, [13], false, expect.any(AbortSignal))
    wrapper.unmount()
  })

  it('refreshes every ten seconds by default and stops on unmount', async () => {
    vi.useFakeTimers()
    listAccounts.mockResolvedValueOnce({ items: [{ id: 1, name: 'quota', platform: 'openai', type: 'oauth', credentials: {}, extra: {}, updated_at: '2026-01-01' }], total: 1, pages: 1 })
    const wrapper = mountView()
    try {
      await flushPromises()
      await vi.advanceTimersByTimeAsync(9_999)
      expect(listWithEtag).not.toHaveBeenCalled()
      await vi.advanceTimersByTimeAsync(1)
      expect(listWithEtag).toHaveBeenCalledTimes(1)
      await vi.advanceTimersByTimeAsync(10_000)
      expect(listWithEtag).toHaveBeenCalledTimes(2)
      wrapper.unmount()
      await vi.advanceTimersByTimeAsync(60_000)
      expect(listWithEtag).toHaveBeenCalledTimes(2)
    } finally { wrapper.unmount(); vi.useRealTimers() }
  })
})
