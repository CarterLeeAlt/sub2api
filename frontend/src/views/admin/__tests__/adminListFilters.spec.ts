import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { enableAutoUnmount, flushPromises, mount } from '@vue/test-utils'
import { createPinia } from 'pinia'
import { type Component, defineComponent } from 'vue'
import GroupsView from '../GroupsView.vue'
import ChannelsView from '../ChannelsView.vue'
import RedeemView from '../RedeemView.vue'
import PromoCodesView from '../PromoCodesView.vue'
import AdminOrdersView from '../orders/AdminOrdersView.vue'
import Select from '@/components/common/Select.vue'

const mocks = vi.hoisted(() => ({
  groups: vi.fn(), channels: vi.fn(), redeem: vi.fn(), promo: vi.fn(), orders: vi.fn(),
  showError: vi.fn(),
}))
vi.mock('@/api/admin', () => ({ adminAPI: {
  groups: {
    list: mocks.groups, getAll: vi.fn().mockResolvedValue([]),
    getUsageSummary: vi.fn().mockResolvedValue([]), getCapacitySummary: vi.fn().mockResolvedValue([]),
    getLiveCapability: vi.fn().mockResolvedValue({ supported: false }),
    getModelAllowlistCandidates: vi.fn().mockResolvedValue([]),
  },
  channels: { list: mocks.channels }, redeem: { list: mocks.redeem }, promo: { list: mocks.promo },
  settings: { getWebSearchEmulationConfig: vi.fn().mockResolvedValue({ enabled: false }) },
} }))
vi.mock('@/api/admin/payment', () => ({ adminPaymentAPI: { getOrders: mocks.orders } }))
vi.mock('@/stores/app', () => ({ useAppStore: () => ({ showError: mocks.showError, showSuccess: vi.fn(), showInfo: vi.fn() }) }))
vi.mock('vue-i18n', async () => ({
  ...await vi.importActual<typeof import('vue-i18n')>('vue-i18n'),
  useI18n: () => ({ t: (key: string) => key }),
}))

enableAutoUnmount(afterEach)
afterEach(() => vi.useRealTimers())
const Pagination = defineComponent({
  props: ['page'], emits: ['update:page'],
  template: '<button data-test="next-page" @click="$emit(\'update:page\', page + 1)">Next</button>',
})
const mountView = (component: Component) => mount(component, {
  global: {
    plugins: [createPinia()],
    stubs: {
      AppLayout: { template: '<main><slot /></main>' },
      TablePageLayout: { template: '<section><slot name="filters" /><slot name="table" /><slot name="pagination" /></section>' },
      BaseDialog: { props: ['show'], template: '<section v-if="show"><slot /><slot name="footer" /></section>' },
      Pagination, DataTable: true, OrderTable: true, ConfirmDialog: true, EmptyState: true,
      PlatformPricingPanel: true, Icon: true, PlatformIcon: true, GroupCapacityBadge: true,
      GroupRateMultipliersModal: true, GroupRPMOverridesModal: true, VueDraggable: true,
      Teleport: true,
    },
  },
})

beforeEach(() => {
  vi.clearAllMocks()
  localStorage.clear()
  const page = { items: [], total: 100, page: 1, page_size: 20, pages: 5 }
  for (const api of [mocks.groups, mocks.channels, mocks.redeem, mocks.promo]) api.mockResolvedValue(page)
  mocks.orders.mockResolvedValue({ data: page })
})

describe('admin list filter pagination', () => {
  it.each([
    ['groups platform', GroupsView, mocks.groups, 0],
    ['groups status', GroupsView, mocks.groups, 1],
    ['groups exclusive', GroupsView, mocks.groups, 2],
    ['channels status', ChannelsView, mocks.channels, 0],
    ['redeem type', RedeemView, mocks.redeem, 0],
    ['redeem status', RedeemView, mocks.redeem, 1],
    ['promo status', PromoCodesView, mocks.promo, 0],
    ['orders status', AdminOrdersView, mocks.orders, 0],
    ['orders payment method', AdminOrdersView, mocks.orders, 1],
    ['orders type', AdminOrdersView, mocks.orders, 2],
  ] as const)('returns %s filters to page one', async (_name, component, request, index) => {
    const wrapper = mountView(component)
    await flushPromises()
    await wrapper.get('[data-test="next-page"]').trigger('click')
    await flushPromises()
    const requestedPage = () => component === AdminOrdersView ? request.mock.lastCall?.[0].page : request.mock.lastCall?.[0]
    expect(requestedPage()).toBe(2)

    const select = wrapper.findAllComponents(Select)[index]!
    await select.get('button.select-trigger').trigger('click')
    await select.findAll('[role="option"]')[1]!.trigger('click')
    await flushPromises()

    expect(requestedPage()).toBe(1)
    expect(mocks.showError).not.toHaveBeenCalled()
  })

  it('returns an order keyword search to page one after its debounce', async () => {
    vi.useFakeTimers()
    const wrapper = mountView(AdminOrdersView)
    await flushPromises()
    await wrapper.get('[data-test="next-page"]').trigger('click')
    await flushPromises()
    await wrapper.get('input[type="text"]').setValue('invoice')
    await vi.advanceTimersByTimeAsync(300)
    await flushPromises()
    expect(mocks.orders).toHaveBeenLastCalledWith(expect.objectContaining({ page: 1, keyword: 'invoice' }))
  })
})
