import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { enableAutoUnmount, flushPromises, mount } from '@vue/test-utils'
import AdminOrdersView from '../AdminOrdersView.vue'
import AdminRefundDialog from '@/components/admin/payment/AdminRefundDialog.vue'

const mocks = vi.hoisted(() => ({
  getOrders: vi.fn(), getOrder: vi.fn(), cancelOrder: vi.fn(), retryRecharge: vi.fn(),
  refundOrder: vi.fn(), showError: vi.fn(), showSuccess: vi.fn(),
}))
vi.mock('@/api/admin/payment', () => ({ adminPaymentAPI: mocks, default: mocks }))
vi.mock('@/stores/app', () => ({ useAppStore: () => mocks }))
vi.mock('vue-i18n', async () => ({
  ...await vi.importActual<typeof import('vue-i18n')>('vue-i18n'),
  useI18n: () => ({ t: (key: string) => key }),
}))
enableAutoUnmount(afterEach)

const orders = ['COMPLETED', 'COMPLETED', 'PENDING', 'FAILED'].map((status, index) => ({
  id: index + 1, user_id: index + 10, status, amount: 100, pay_amount: 100,
  fee_rate: 0, payment_type: 'stripe', out_trade_no: `order-${index + 1}`,
  order_type: 'balance', created_at: '2026-09-01', expires_at: '2026-09-02',
}))
const mountView = () => mount(AdminOrdersView, {
  global: { stubs: {
    AppLayout: { template: '<main><slot /></main>' },
    OrderTable: {
      props: ['orders'],
      template: '<div><div v-for="row in orders" :key="row.id" :data-order="row.id"><slot name="actions" :row="row" /></div></div>',
    },
    BaseDialog: {
      props: ['show'], emits: ['close'],
      template: '<div v-if="show" data-test="detail"><slot /><button data-test="close-detail" @click="$emit(\'close\')">Close</button></div>',
    },
    AdminRefundDialog: true, Select: true, Pagination: true, Icon: true, OrderStatusBadge: true,
  } },
})
const action = (wrapper: ReturnType<typeof mountView>, id: number, text: string) =>
  wrapper.get(`[data-order="${id}"]`).findAll('button').find(button => button.text() === text)!

beforeEach(() => {
  vi.clearAllMocks()
  mocks.getOrders.mockResolvedValue({ data: { items: orders, total: orders.length } })
})

describe('admin order action isolation', () => {
  it('keeps the latest detail when an earlier detail request finishes later', async () => {
    let finishOld!: (value: unknown) => void
    mocks.getOrder.mockImplementationOnce(() => new Promise(resolve => { finishOld = resolve }))
    mocks.getOrder.mockResolvedValueOnce({ data: { order: orders[1], auditLogs: [] } })
    const wrapper = mountView()
    await flushPromises()
    await action(wrapper, 1, 'common.view').trigger('click')
    await action(wrapper, 2, 'common.view').trigger('click')
    await flushPromises()
    finishOld({ data: { order: orders[0], auditLogs: [{ id: 1, action: 'obsolete audit', created_at: '2026-09-01' }] } })
    await flushPromises()
    expect(wrapper.get('[data-test="detail"]').text()).toContain('#2')
    expect(wrapper.get('[data-test="detail"]').text()).not.toContain('obsolete audit')
  })

  it('keeps a refund bound to its order despite a late detail response and submits once', async () => {
    let finishDetail!: (value: unknown) => void
    let finishRefund!: (value: unknown) => void
    mocks.getOrder.mockImplementationOnce(() => new Promise(resolve => { finishDetail = resolve }))
    mocks.refundOrder.mockImplementationOnce(() => new Promise(resolve => { finishRefund = resolve }))
    const wrapper = mountView()
    await flushPromises()
    await action(wrapper, 1, 'common.view').trigger('click')
    await wrapper.get('[data-test="close-detail"]').trigger('click')
    await action(wrapper, 2, 'payment.admin.refund').trigger('click')
    finishDetail({ data: { order: orders[0], auditLogs: [] } })
    await flushPromises()
    const refund = wrapper.findComponent(AdminRefundDialog)
    expect(refund.props('order')?.id).toBe(2)
    const payload = { amount: 25, reason: 'requested', deduct_balance: true, force: false }
    refund.vm.$emit('confirm', payload)
    refund.vm.$emit('confirm', payload)
    await flushPromises()
    expect(mocks.refundOrder).toHaveBeenCalledOnce()
    expect(mocks.refundOrder).toHaveBeenCalledWith(2, payload)
    expect(refund.props('submitting')).toBe(true)
    finishRefund({ data: { success: true } })
    await flushPromises()
    expect(refund.props('show')).toBe(false)
  })

  it.each([
    [3, 'payment.orders.cancel', 'cancelOrder'],
    [4, 'payment.admin.retry', 'retryRecharge'],
  ] as const)('blocks repeated %s actions while pending and allows retry after failure', async (id, text, method) => {
    let reject!: (error: unknown) => void
    mocks[method].mockImplementationOnce(() => new Promise((_resolve, fail) => { reject = fail }))
    const wrapper = mountView()
    await flushPromises()
    const button = action(wrapper, id, text)
    await button.trigger('click')
    await button.trigger('click')
    expect(mocks[method]).toHaveBeenCalledOnce()
    expect(button.attributes('disabled')).toBeDefined()
    reject(new Error('request failed'))
    await flushPromises()
    expect(button.attributes('disabled')).toBeUndefined()
    expect(mocks.showError).toHaveBeenCalledOnce()
    mocks[method].mockResolvedValueOnce({ data: {} })
    await button.trigger('click')
    await flushPromises()
    expect(mocks[method]).toHaveBeenCalledTimes(2)
    expect(mocks.showSuccess).toHaveBeenCalledOnce()
  })
})
