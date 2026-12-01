import { beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import OpenAIQuotaResetCell from '../OpenAIQuotaResetCell.vue'
import ConfirmDialog from '@/components/common/ConfirmDialog.vue'
import type { Account } from '@/types'
import { refreshOpenAIQuota, resetOpenAIQuota, accountsAPI } from '@/api/admin/accounts'

vi.mock('@/api/admin/accounts', () => ({
  refreshOpenAIQuota: vi.fn(),
  resetOpenAIQuota: vi.fn(),
  accountsAPI: { getById: vi.fn() },
}))

// 组件读取全局 PAT 重置额度开关；spec 的账号均非 PAT，保持关闭即可还原默认交互。
vi.mock('@/stores/adminSettings', () => ({
  useAdminSettingsStore: () => ({
    openaiCodexPATResetCreditsEnabled: false,
  }),
}))

vi.mock('vue-i18n', async () => {
  const actual = await vi.importActual<typeof import('vue-i18n')>('vue-i18n')
  return {
    ...actual,
    useI18n: () => ({
      t: (key: string, params?: Record<string, unknown>) =>
        params?.time ? `${key}:${params.time}` : params?.count ? `${key}:${params.count}` : key,
    }),
  }
})

// 缓存水合会丢弃已过期的重置卡，因此缓存类用例必须使用未来时间。
const FUTURE_EXPIRY_EARLY = '2099-07-03T04:05:06Z'
const FUTURE_EXPIRY_LATE = '2099-07-05T04:05:06Z'
const PAST_EXPIRY = '2020-07-03T04:05:06Z'
const FRESH_FETCHED_AT = new Date(Date.now() - 5 * 60 * 1000).toISOString()
const STALE_FETCHED_AT = new Date(Date.now() - 31 * 60 * 1000).toISOString()

function makeAccount(overrides: Partial<Account>): Account {
  return {
    id: 1,
    name: 'acc',
    platform: 'openai',
    type: 'oauth',
    proxy_id: null,
    concurrency: 3,
    priority: 50,
    status: 'active',
    error_message: null,
    last_used_at: null,
    expires_at: null,
    auto_pause_on_expired: false,
    created_at: '2026-01-01T00:00:00Z',
    updated_at: '2026-01-01T00:00:00Z',
    schedulable: true,
    rate_limited_at: null,
    rate_limit_reset_at: null,
    overload_until: null,
    temp_unschedulable_until: null,
    temp_unschedulable_reason: null,
    session_window_start: null,
    session_window_end: null,
    session_window_status: null,
    ...overrides,
  }
}

// 第二个按钮(橙色)是 reset 按钮::disabled="resetting||loading||!canReset" :title="resetButtonTitle"
const resetButton = (wrapper: ReturnType<typeof mount>) =>
  wrapper.findAll('button')[1]

beforeEach(() => {
  vi.mocked(refreshOpenAIQuota).mockReset()
  vi.mocked(resetOpenAIQuota).mockReset()
  vi.mocked(accountsAPI.getById).mockReset().mockRejectedValue(new Error('unavailable'))
})

describe('OpenAIQuotaResetCell — 外审 F6:影子禁用重置', () => {
  it('expires a previously fresh snapshot while the page stays open', async () => {
    vi.useFakeTimers()
    const wrapper = mount(OpenAIQuotaResetCell, { props: { account: makeAccount({ extra: {
      codex_reset_credit_snapshot: { available_count: 2, fetched_at: new Date(Date.now() - 29 * 60_000).toISOString() }
    } }) } })
    try {
      expect(resetButton(wrapper).attributes('disabled')).toBeUndefined()
      await vi.advanceTimersByTimeAsync(90_000)
      expect(resetButton(wrapper).attributes('disabled')).toBeDefined()
      expect(wrapper.get('[data-testid="reset-credit-cache-stale"]').text()).toContain('openaiQuotaReset.stale')
      expect(refreshOpenAIQuota).not.toHaveBeenCalled()
    } finally { wrapper.unmount(); vi.useRealTimers() }
  })

  it('shows an actual pending query then replaces it with its failure', async () => {
    let reject!: (error: unknown) => void
    vi.mocked(refreshOpenAIQuota).mockReturnValueOnce(new Promise((_resolve, fail) => { reject = fail }))
    const wrapper = mount(OpenAIQuotaResetCell, { props: { account: makeAccount({}) } })
    await wrapper.findAll('button')[0].trigger('click')
    expect(wrapper.get('[data-testid="reset-credit-cache-stale"]').text()).toContain('openaiQuotaReset.refreshing')
    reject({ status: 502, message: 'network unavailable' })
    await flushPromises()
    expect(wrapper.find('[data-testid="reset-credit-cache-stale"]').exists()).toBe(false)
    expect(wrapper.get('[data-testid="openai-health-error"]').text()).toContain('network unavailable')
    wrapper.unmount()
  })

  it('persists the invalid-account message across remounts and hides the stale-only badge', async () => {
    const account = makeAccount({ status: 'error', error_message: 'Encountered invalidated oauth token', extra: {
      openai_upstream_health: { kind: 'auth_invalid', message: 'Encountered invalidated oauth token' },
      codex_reset_credit_snapshot: { available_count: 3, fetched_at: STALE_FETCHED_AT },
    } })
    for (let i = 0; i < 2; i++) {
      const wrapper = mount(OpenAIQuotaResetCell, { props: { account } })
      expect(wrapper.get('summary').text()).toBe('admin.accounts.openaiHealth.auth_invalid')
      expect(wrapper.get('details').text()).toContain('Encountered invalidated oauth token')
      expect(wrapper.find('[data-testid="reset-credit-cache-stale"]').exists()).toBe(false)
      expect(resetButton(wrapper).attributes('disabled')).toBeDefined()
      wrapper.unmount()
    }
  })

  it('reloads canonical account state after an upstream authentication failure', async () => {
    const account = makeAccount({})
    const updated = { ...account, status: 'error' as const, error_message: 'revoked' }
    vi.mocked(refreshOpenAIQuota).mockRejectedValue({ code: 'OPENAI_UPSTREAM_AUTH_INVALID', message: 'revoked' })
    vi.mocked(accountsAPI.getById).mockResolvedValue(updated)
    const wrapper = mount(OpenAIQuotaResetCell, { props: { account } })
    await wrapper.findAll('button')[0].trigger('click')
    await flushPromises()
    expect(wrapper.get('summary').text()).toBe('admin.accounts.openaiHealth.auth_invalid')
    expect(wrapper.emitted('account-updated')?.[0]).toEqual([updated])
    wrapper.unmount()
  })
  it('影子账号(parent_account_id 非空)的 reset 按钮被禁用且提示在母账号重置', () => {
    const account = makeAccount({ parent_account_id: 100 })
    const wrapper = mount(OpenAIQuotaResetCell, { props: { account } })

    const btn = resetButton(wrapper)
    expect(btn.attributes('disabled')).toBeDefined()
    expect(btn.attributes('title')).toBe('admin.accounts.openaiQuotaReset.resetTooltipShadow')
    wrapper.unmount()
  })

  it('普通账号(无 parent_account_id)未查询时禁用原因是「需先查询」而非影子提示', () => {
    const account = makeAccount({ parent_account_id: null })
    const wrapper = mount(OpenAIQuotaResetCell, { props: { account } })

    const btn = resetButton(wrapper)
    // 未加载数据时本就 disabled(无次数),但提示语必须是 needQuery,不得是 shadow 提示。
    expect(btn.attributes('title')).toBe('admin.accounts.openaiQuotaReset.resetTooltipNeedQuery')
    wrapper.unmount()
  })

  it('从账号 extra 缓存恢复重置卡次数和到期时间', () => {
    const account = makeAccount({
      parent_account_id: null,
      extra: {
        codex_reset_credit_snapshot: {
          available_count: 2,
          credits: [
            { expires_at: FUTURE_EXPIRY_LATE },
            { expires_at: FUTURE_EXPIRY_EARLY },
          ],
          fetched_at: FRESH_FETCHED_AT,
        },
      },
    })
    const wrapper = mount(OpenAIQuotaResetCell, { props: { account } })

    expect(refreshOpenAIQuota).not.toHaveBeenCalled()
    expect(wrapper.text()).toContain('admin.accounts.openaiQuotaReset.count')
    expect(wrapper.text()).toContain('admin.accounts.openaiQuotaReset.expiresAt:')
    expect(wrapper.text()).toContain('+1')
    expect(resetButton(wrapper).attributes('disabled')).toBeUndefined()
    wrapper.unmount()
  })

  it('缓存中的重置卡全部过期时显示零次,不点亮重置入口', () => {
    const account = makeAccount({
      parent_account_id: null,
      extra: {
        codex_reset_credit_snapshot: {
          available_count: 1,
          credits: [{ expires_at: PAST_EXPIRY }],
          fetched_at: FRESH_FETCHED_AT,
        },
      },
    })
    const wrapper = mount(OpenAIQuotaResetCell, { props: { account } })

    expect(wrapper.text()).not.toContain('admin.accounts.openaiQuotaReset.expiresAt:')
    expect(wrapper.text()).toContain('admin.accounts.openaiQuotaReset.count0')
    const btn = resetButton(wrapper)
    expect(btn.attributes('disabled')).toBeDefined()
    expect(btn.attributes('title')).toBe('admin.accounts.openaiQuotaReset.resetTooltipNoCredits')
    wrapper.unmount()
  })

  it('仅返回数量时保留数量且不伪造到期时间', () => {
    const account = makeAccount({
      parent_account_id: null,
      extra: {
        codex_reset_credit_snapshot: {
          available_count: 2,
          fetched_at: FRESH_FETCHED_AT,
        },
      },
    })
    const wrapper = mount(OpenAIQuotaResetCell, { props: { account } })

    expect(wrapper.text()).toContain('admin.accounts.openaiQuotaReset.count2')
    expect(wrapper.text()).not.toContain('admin.accounts.openaiQuotaReset.expiresAt:')
    expect(wrapper.find('[data-testid="reset-credit-cache-stale"]').exists()).toBe(false)
    expect(resetButton(wrapper).attributes('disabled')).toBeUndefined()
    wrapper.unmount()
  })

  it('新鲜快照明确返回零次时显示有业务含义的零,但不点亮重置入口', () => {
    const account = makeAccount({
      parent_account_id: null,
      extra: {
        codex_reset_credit_snapshot: {
          available_count: 0,
          fetched_at: FRESH_FETCHED_AT,
        },
      },
    })
    const wrapper = mount(OpenAIQuotaResetCell, { props: { account } })

    expect(wrapper.text()).toContain('admin.accounts.openaiQuotaReset.count0')
    expect(wrapper.find('[data-testid="reset-credit-cache-stale"]').exists()).toBe(false)
    expect(resetButton(wrapper).attributes('disabled')).toBeDefined()
    expect(resetButton(wrapper).attributes('title')).toBe(
      'admin.accounts.openaiQuotaReset.resetTooltipNoCredits'
    )
    wrapper.unmount()
  })

  it('超过 30 分钟只显示更新时间和明确的过期状态,不显示旧值或允许重置', () => {
    const account = makeAccount({
      parent_account_id: null,
      extra: {
        codex_reset_credit_snapshot: {
          available_count: 1,
          credits: [{ expires_at: FUTURE_EXPIRY_EARLY }],
          fetched_at: STALE_FETCHED_AT,
        },
      },
    })
    const wrapper = mount(OpenAIQuotaResetCell, { props: { account } })

    expect(wrapper.text()).not.toContain('admin.accounts.openaiQuotaReset.count1')
    expect(wrapper.text()).not.toContain('admin.accounts.openaiQuotaReset.expiresAt:')
    expect(wrapper.text()).toContain('admin.accounts.openaiQuotaReset.updatedAt:')
    expect(wrapper.get('[data-testid="reset-credit-cache-stale"]').text()).toBe(
      'admin.accounts.openaiQuotaReset.stale'
    )
    expect(resetButton(wrapper).attributes('disabled')).toBeDefined()
    expect(resetButton(wrapper).attributes('title')).toBe(
      'admin.accounts.openaiQuotaReset.resetTooltipNeedQuery'
    )
    wrapper.unmount()
  })

  it('旧快照没有 fetched_at 时继续水合并标记陈旧', () => {
    const account = makeAccount({
      parent_account_id: null,
      extra: {
        codex_reset_credit_snapshot: {
          available_count: 1,
          credits: [{ expires_at: FUTURE_EXPIRY_EARLY }],
        },
      },
    })
    const wrapper = mount(OpenAIQuotaResetCell, { props: { account } })

    expect(wrapper.text()).not.toContain('admin.accounts.openaiQuotaReset.count1')
    expect(wrapper.text()).not.toContain('admin.accounts.openaiQuotaReset.expiresAt:')
    expect(wrapper.find('[data-testid="reset-credit-cache-stale"]').exists()).toBe(true)
    expect(wrapper.text()).not.toContain('admin.accounts.openaiQuotaReset.updatedAt:')
    expect(resetButton(wrapper).attributes('disabled')).toBeDefined()
    wrapper.unmount()
  })

  it('同一账号的 extra 快照变化会重新水合', async () => {
    const account = makeAccount({
      parent_account_id: null,
      extra: {
        codex_reset_credit_snapshot: {
          available_count: 0,
          fetched_at: FRESH_FETCHED_AT,
        },
      },
    })
    const wrapper = mount(OpenAIQuotaResetCell, { props: { account } })
    expect(wrapper.text()).toContain('admin.accounts.openaiQuotaReset.count0')

    await wrapper.setProps({
      account: makeAccount({
        id: account.id,
        parent_account_id: null,
        extra: {
          codex_reset_credit_snapshot: {
            available_count: 2,
            fetched_at: FRESH_FETCHED_AT,
          },
        },
      }),
    })

    expect(wrapper.text()).toContain('admin.accounts.openaiQuotaReset.count2')
    expect(resetButton(wrapper).attributes('disabled')).toBeUndefined()
    wrapper.unmount()
  })

  it('缓存次数向未过期的明细数量收敛', () => {
    const account = makeAccount({
      parent_account_id: null,
      extra: {
        codex_reset_credit_snapshot: {
          available_count: 3,
          credits: [
            { expires_at: PAST_EXPIRY },
            { expires_at: FUTURE_EXPIRY_EARLY },
          ],
          fetched_at: FRESH_FETCHED_AT,
        },
      },
    })
    const wrapper = mount(OpenAIQuotaResetCell, { props: { account } })

    expect(wrapper.text()).toContain('admin.accounts.openaiQuotaReset.count1')
    expect(wrapper.text()).not.toContain('+1')
    expect(resetButton(wrapper).attributes('disabled')).toBeUndefined()
    wrapper.unmount()
  })

  it('查询后默认折叠为最早到期时间,点击 +N 展开完整列表', async () => {
    vi.mocked(refreshOpenAIQuota).mockResolvedValue({
      rate_limit_reset_credits: {
        available_count: 3,
        credits: [
          { expires_at: '2026-07-05T04:05:06Z' },
          { expires_at: '2026-07-03T04:05:06Z' },
          { expires_at: 'not-a-date' },
        ],
      },
      fetched_at: 1770000000,
      cache_persisted: true,
    })

    const account = makeAccount({ parent_account_id: null })
    const wrapper = mount(OpenAIQuotaResetCell, { props: { account } })

    await wrapper.findAll('button')[0].trigger('click')
    await flushPromises()

    expect(refreshOpenAIQuota).toHaveBeenCalledWith(1)
    expect(wrapper.text()).toContain('admin.accounts.openaiQuotaReset.expiresAt:')
    expect(wrapper.text()).toContain('+2')
    expect(wrapper.text()).not.toContain('not-a-date')

    const toggle = wrapper.find('[data-testid="reset-credit-expiry-toggle"]')
    expect(toggle.exists()).toBe(true)
    expect(toggle.attributes('aria-expanded')).toBe('false')
    await toggle.trigger('click')

    expect(toggle.attributes('aria-expanded')).toBe('true')
    expect(wrapper.find('[data-testid="reset-credit-expiry-details"]').exists()).toBe(true)
    expect(wrapper.text()).toContain('not-a-date')
    expect(wrapper.text()).not.toContain('undefined')
    wrapper.unmount()
  })

  it('只有一张重置卡时不显示展开按钮', async () => {
    vi.mocked(refreshOpenAIQuota).mockResolvedValue({
      rate_limit_reset_credits: {
        available_count: 1,
        credits: [
          { expires_at: '2026-07-03T04:05:06Z' },
        ],
      },
      fetched_at: 1770000000,
      cache_persisted: true,
    })

    const account = makeAccount({ parent_account_id: null })
    const wrapper = mount(OpenAIQuotaResetCell, { props: { account } })

    await wrapper.findAll('button')[0].trigger('click')
    await flushPromises()

    expect(wrapper.find('[data-testid="reset-credit-expiry-toggle"]').exists()).toBe(false)
    expect(wrapper.find('[data-testid="reset-credit-expiry-details"]').exists()).toBe(false)
    expect(wrapper.text()).toContain('admin.accounts.openaiQuotaReset.expiresAt:')
    wrapper.unmount()
  })

  // 快照写库被拒绝(上游未返回到期明细)不得吞掉这次成功的上游读取,
  // 否则次数永远显示不出来、重置入口被永久禁用。
  it('快照持久化失败时仍显示实时次数并给出警告', async () => {
    vi.mocked(refreshOpenAIQuota).mockResolvedValue({
      rate_limit_reset_credits: { available_count: 2 },
      fetched_at: 1770000000,
      cache_persisted: false,
    })

    const account = makeAccount({ parent_account_id: null })
    const wrapper = mount(OpenAIQuotaResetCell, { props: { account } })

    await wrapper.findAll('button')[0].trigger('click')
    await flushPromises()

    expect(wrapper.text()).toContain('admin.accounts.openaiQuotaReset.count2')
    expect(wrapper.text()).toContain('admin.accounts.openaiQuotaReset.refreshCachePersistFailed')
    expect(wrapper.text()).toContain('admin.accounts.openaiQuotaReset.updatedAt:')
    expect(wrapper.find('[data-testid="reset-credit-cache-stale"]').exists()).toBe(false)
    expect(resetButton(wrapper).attributes('disabled')).toBeUndefined()
    wrapper.unmount()
  })

  it('查询失败后不再显示此前的新鲜次数或到期明细', async () => {
    vi.mocked(refreshOpenAIQuota).mockRejectedValue(new Error('query failed'))
    const account = makeAccount({
      parent_account_id: null,
      extra: {
        codex_reset_credit_snapshot: {
          available_count: 1,
          credits: [{ expires_at: FUTURE_EXPIRY_EARLY }],
          fetched_at: FRESH_FETCHED_AT,
        },
      },
    })
    const wrapper = mount(OpenAIQuotaResetCell, { props: { account } })
    expect(wrapper.text()).toContain('admin.accounts.openaiQuotaReset.count1')

    await wrapper.findAll('button')[0].trigger('click')
    await flushPromises()

    expect(wrapper.text()).not.toContain('admin.accounts.openaiQuotaReset.count1')
    expect(wrapper.text()).not.toContain('admin.accounts.openaiQuotaReset.expiresAt:')
    expect(wrapper.find('[data-testid="reset-credit-cache-stale"]').exists()).toBe(false)
    expect(wrapper.get('summary').text()).toBe('admin.accounts.openaiHealth.request_failed')
    expect(resetButton(wrapper).attributes('disabled')).toBeDefined()
    expect(wrapper.text()).toContain('query failed')
    wrapper.unmount()
  })

  it('查询响应缺少重置次数字段时保持未知,不得把字段缺失显示为零', async () => {
    vi.mocked(refreshOpenAIQuota).mockResolvedValue({
      fetched_at: 1770000000,
      cache_persisted: false,
    })
    const account = makeAccount({ parent_account_id: null })
    const wrapper = mount(OpenAIQuotaResetCell, { props: { account } })

    await wrapper.findAll('button')[0].trigger('click')
    await flushPromises()

    expect(wrapper.text()).not.toContain('admin.accounts.openaiQuotaReset.count0')
    expect(wrapper.text()).toContain('admin.accounts.openaiQuotaReset.refreshCountUnavailable')
    expect(wrapper.text()).not.toContain('admin.accounts.openaiQuotaReset.refreshCachePersistFailed')
    expect(resetButton(wrapper).attributes('disabled')).toBeDefined()
    wrapper.unmount()
  })

  it('重置成功后直接使用响应中的最新缓存并回传恢复后的账号', async () => {
    const recoveredAccount = makeAccount({
      parent_account_id: null,
      status: 'active',
      error_message: null,
    })
    vi.mocked(resetOpenAIQuota).mockResolvedValue({
      code: 'reset',
      windows_reset: 1,
      cache_refreshed: true,
      account_state_recovered: true,
      quota: {
        credits: { has_credits: true, unlimited: false, balance: '999.25' },
        rate_limit_reset_credits: {
          available_count: 0,
          credits: [],
        },
        fetched_at: 1770000000,
      },
      account: recoveredAccount,
    })
    const account = makeAccount({
      parent_account_id: null,
      extra: {
        codex_reset_credit_snapshot: {
          available_count: 1,
          credits: [{ expires_at: FUTURE_EXPIRY_EARLY }],
          fetched_at: FRESH_FETCHED_AT,
        },
      },
    })
    const wrapper = mount(OpenAIQuotaResetCell, { props: { account } })

    await resetButton(wrapper).trigger('click')
    wrapper.findComponent(ConfirmDialog).vm.$emit('confirm')
    await flushPromises()

    expect(resetOpenAIQuota).toHaveBeenCalledWith(1, expect.any(String))
    expect(refreshOpenAIQuota).not.toHaveBeenCalled()
    expect(wrapper.text()).not.toContain('admin.accounts.openaiQuotaReset.expiresAt:')
    expect(wrapper.text()).toContain('admin.accounts.openaiQuotaReset.resetSuccess')
    expect(wrapper.emitted('account-updated')).toEqual([[recoveredAccount]])
    wrapper.unmount()
  })

  it.each([
    ['no_credit', 'resetNoCredit'],
    ['nothing_to_reset', 'resetNotNeeded'],
    ['already_redeemed', 'resetAlreadyRedeemed'],
  ])('展示 %s 的实际结果并保留待查询状态', async (code, message) => {
    vi.mocked(resetOpenAIQuota).mockResolvedValue({ code, windows_reset: 0, cache_refreshed: false, account_state_recovered: false })
    const account = makeAccount({ parent_account_id: null, extra: {
      codex_reset_credit_snapshot: { available_count: 1, credits: [{ expires_at: FUTURE_EXPIRY_EARLY }], fetched_at: FRESH_FETCHED_AT },
    } })
    const wrapper = mount(OpenAIQuotaResetCell, { props: { account } })
    await resetButton(wrapper).trigger('click')
    wrapper.findComponent(ConfirmDialog).vm.$emit('confirm')
    await flushPromises()
    expect(wrapper.text()).toContain(`admin.accounts.openaiQuotaReset.${message}`)
    expect(wrapper.text()).not.toContain('admin.accounts.openaiQuotaReset.resetSuccess')
    expect(resetButton(wrapper).attributes('disabled')).toBeDefined()
    expect(wrapper.emitted('account-updated')).toBeUndefined()
    wrapper.unmount()
  })

  // 缓存回读失败不影响「账号状态已恢复」这一主目标:恢复后的账号行必须照常回传,
  // 否则列表会继续显示已经不存在的限流状态。
  it('缓存刷新失败时仍回传恢复后的账号并把次数标为未知', async () => {
    const recoveredAccount = makeAccount({
      parent_account_id: null,
      status: 'active',
      rate_limit_reset_at: null,
    })
    vi.mocked(resetOpenAIQuota).mockResolvedValue({
      code: 'reset',
      windows_reset: 1,
      cache_refreshed: false,
      account_state_recovered: true,
      warning_code: 'reset_credit_cache_refresh_failed',
      account: recoveredAccount,
    })
    const account = makeAccount({
      parent_account_id: null,
      extra: {
        codex_reset_credit_snapshot: {
          available_count: 1,
          credits: [{ expires_at: FUTURE_EXPIRY_EARLY }],
          fetched_at: FRESH_FETCHED_AT,
        },
      },
    })
    const wrapper = mount(OpenAIQuotaResetCell, { props: { account } })

    await resetButton(wrapper).trigger('click')
    wrapper.findComponent(ConfirmDialog).vm.$emit('confirm')
    await flushPromises()

    expect(refreshOpenAIQuota).not.toHaveBeenCalled()
    // 次数和同代到期明细都未知,重置入口保持禁用直到重新查询。
    expect(wrapper.text()).not.toContain('admin.accounts.openaiQuotaReset.count1')
    expect(wrapper.text()).not.toContain('admin.accounts.openaiQuotaReset.expiresAt:')
    expect(wrapper.get('[data-testid="reset-credit-cache-stale"]').exists()).toBe(true)
    expect(wrapper.text()).toContain('admin.accounts.openaiQuotaReset.resetCacheRefreshFailed')
    expect(resetButton(wrapper).attributes('disabled')).toBeDefined()
    expect(wrapper.emitted('account-updated')).toEqual([[recoveredAccount]])
    wrapper.unmount()
  })

  it('账号状态恢复失败时停止后续步骤并提示手动恢复', async () => {
    vi.mocked(resetOpenAIQuota).mockResolvedValue({
      code: 'reset',
      windows_reset: 1,
      cache_refreshed: false,
      account_state_recovered: false,
      warning_code: 'account_state_recovery_failed',
    })
    const account = makeAccount({
      parent_account_id: null,
      extra: {
        codex_reset_credit_snapshot: {
          available_count: 1,
          credits: [{ expires_at: FUTURE_EXPIRY_EARLY }],
          fetched_at: FRESH_FETCHED_AT,
        },
      },
    })
    const wrapper = mount(OpenAIQuotaResetCell, { props: { account } })

    await resetButton(wrapper).trigger('click')
    wrapper.findComponent(ConfirmDialog).vm.$emit('confirm')
    await flushPromises()

    expect(refreshOpenAIQuota).not.toHaveBeenCalled()
    expect(wrapper.text()).toContain('admin.accounts.openaiQuotaReset.resetAccountRecoveryFailed')
    expect(resetButton(wrapper).attributes('disabled')).toBeDefined()
    expect(wrapper.emitted('account-updated')).toBeUndefined()
    wrapper.unmount()
  })

  it('忽略其他来源（如 account_test）或早于最新成功快照的非认证 429，不误报错也不吞掉到期时间', () => {
    const accountFromOtherSource = makeAccount({
      parent_account_id: null,
      extra: {
        openai_upstream_health: {
          kind: 'rate_limited',
          source: 'account_test',
          message: 'The usage limit has been reached',
          observed_at: '2026-11-30T20:53:18Z',
        },
        codex_reset_credit_snapshot: {
          available_count: 2,
          credits: [{ expires_at: FUTURE_EXPIRY_EARLY }],
          fetched_at: FRESH_FETCHED_AT,
        },
      },
    })
    const wrapper1 = mount(OpenAIQuotaResetCell, { props: { account: accountFromOtherSource } })
    expect(wrapper1.find('[data-testid="openai-health-error"]').exists()).toBe(false)
    expect(wrapper1.text()).toContain('admin.accounts.openaiQuotaReset.expiresAt:')
    expect(resetButton(wrapper1).attributes('disabled')).toBeUndefined()
    wrapper1.unmount()

    const newerFailureTime = new Date(new Date(FRESH_FETCHED_AT).getTime() + 60_000).toISOString()
    const accountFromResetSource = makeAccount({
      parent_account_id: null,
      extra: {
        openai_upstream_health: {
          kind: 'rate_limited',
          source: 'reset_credits',
          message: 'rate limited',
          observed_at: newerFailureTime,
        },
        codex_reset_credit_snapshot: {
          available_count: 2,
          credits: [{ expires_at: FUTURE_EXPIRY_EARLY }],
          fetched_at: FRESH_FETCHED_AT,
        },
      },
    })
    const wrapper2 = mount(OpenAIQuotaResetCell, { props: { account: accountFromResetSource } })
    expect(wrapper2.get('[data-testid="openai-health-error"]').text()).toContain('rate_limited')
    expect(wrapper2.text()).not.toContain('admin.accounts.openaiQuotaReset.expiresAt:')
    wrapper2.unmount()

    const olderFailureTime = new Date(new Date(FRESH_FETCHED_AT).getTime() - 60_000).toISOString()
    const accountRecovered = makeAccount({
      parent_account_id: null,
      extra: {
        openai_upstream_health: {
          kind: 'rate_limited',
          source: 'reset_credits',
          message: 'stale rate limit',
          observed_at: olderFailureTime,
        },
        codex_reset_credit_snapshot: {
          available_count: 2,
          credits: [{ expires_at: FUTURE_EXPIRY_EARLY }],
          fetched_at: FRESH_FETCHED_AT,
        },
      },
    })
    const wrapper3 = mount(OpenAIQuotaResetCell, { props: { account: accountRecovered } })
    expect(wrapper3.find('[data-testid="openai-health-error"]').exists()).toBe(false)
    expect(wrapper3.text()).toContain('admin.accounts.openaiQuotaReset.expiresAt:')
    wrapper3.unmount()

    // 部分失败快照（incomplete: true）即使 fetched_at 晚于故障时间，也不得压掉真实 reset_credits 故障。
    const accountIncomplete = makeAccount({
      parent_account_id: null,
      extra: {
        openai_upstream_health: {
          kind: 'request_failed',
          source: 'reset_credits',
          message: 'details malformed',
          observed_at: olderFailureTime,
        },
        codex_reset_credit_snapshot: {
          available_count: 2,
          incomplete: true,
          fetched_at: FRESH_FETCHED_AT,
        },
      },
    })
    const wrapper4 = mount(OpenAIQuotaResetCell, { props: { account: accountIncomplete } })
    expect(wrapper4.get('[data-testid="openai-health-error"]').text()).toContain('details malformed')
    expect(resetButton(wrapper4).attributes('disabled')).toBeDefined()
    wrapper4.unmount()

    // 部分失败快照（incomplete: true）即使无持久化故障，也不得恢复次数或启用重置按钮。
    const accountIncompleteCleared = makeAccount({
      parent_account_id: null,
      extra: {
        codex_reset_credit_snapshot: {
          available_count: 2,
          incomplete: true,
          fetched_at: FRESH_FETCHED_AT,
        },
      },
    })
    const wrapper4b = mount(OpenAIQuotaResetCell, { props: { account: accountIncompleteCleared } })
    expect(resetButton(wrapper4b).attributes('disabled')).toBeDefined()
    wrapper4b.unmount()

    // status: 'error' 账号即使带有非重置卡来源的瞬时故障，仍必须回退显示 account_error。
    const errorAccountWithTestLimit = makeAccount({
      parent_account_id: null,
      status: 'error',
      error_message: 'account disabled',
      extra: {
        openai_upstream_health: {
          kind: 'rate_limited',
          source: 'account_test',
          message: 'limit',
          observed_at: '2026-11-30T20:53:18Z',
        },
        codex_reset_credit_snapshot: {
          available_count: 2,
          credits: [{ expires_at: FUTURE_EXPIRY_EARLY }],
          fetched_at: FRESH_FETCHED_AT,
        },
      },
    })
    const wrapper5 = mount(OpenAIQuotaResetCell, { props: { account: errorAccountWithTestLimit } })
    expect(wrapper5.get('[data-testid="openai-health-error"]').text()).toContain('account disabled')
    expect(resetButton(wrapper5).attributes('disabled')).toBeDefined()
    wrapper5.unmount()
  })

  it('同账号手动查询失败后，后续收到更新的完整成功快照会自动清除本地残留 error', async () => {
    vi.mocked(refreshOpenAIQuota).mockRejectedValueOnce({ status: 502, message: 'temporary failure' })
    const initialAccount = makeAccount({
      id: 707,
      parent_account_id: null,
      extra: {
        codex_reset_credit_snapshot: {
          available_count: 2,
          credits: [{ expires_at: FUTURE_EXPIRY_EARLY }],
          fetched_at: FRESH_FETCHED_AT,
        },
      },
    })
    vi.mocked(accountsAPI.getById).mockResolvedValueOnce(initialAccount)
    const wrapper = mount(OpenAIQuotaResetCell, { props: { account: initialAccount } })
    await wrapper.findAll('button')[0].trigger('click')
    await flushPromises()
    expect(wrapper.get('[data-testid="openai-health-error"]').text()).toContain('temporary failure')
    expect(resetButton(wrapper).attributes('disabled')).toBeDefined()

    // 同一份旧快照重新传入时不得恢复旧次数或清错。
    await wrapper.setProps({
      account: makeAccount({
        id: 707,
        parent_account_id: null,
        extra: {
          codex_reset_credit_snapshot: {
            available_count: 2,
            credits: [{ expires_at: FUTURE_EXPIRY_EARLY }],
            fetched_at: FRESH_FETCHED_AT,
          },
        },
      }),
    })
    await flushPromises()
    expect(wrapper.get('[data-testid="openai-health-error"]').text()).toContain('temporary failure')
    expect(resetButton(wrapper).attributes('disabled')).toBeDefined()

    // 服务端时间戳严格更新（即使早于浏览器本地时钟）的完整快照到达时，清错并恢复展示。
    const recoveredFetchedAt = new Date(new Date(FRESH_FETCHED_AT).getTime() + 5_000).toISOString()
    await wrapper.setProps({
      account: makeAccount({
        id: 707,
        parent_account_id: null,
        extra: {
          codex_reset_credit_snapshot: {
            available_count: 2,
            credits: [{ expires_at: FUTURE_EXPIRY_EARLY }],
            fetched_at: recoveredFetchedAt,
          },
        },
      }),
    })
    await flushPromises()
    expect(wrapper.find('[data-testid="openai-health-error"]').exists()).toBe(false)
    expect(wrapper.text()).toContain('admin.accounts.openaiQuotaReset.expiresAt:')
    expect(resetButton(wrapper).attributes('disabled')).toBeUndefined()
    wrapper.unmount()
  })
})
