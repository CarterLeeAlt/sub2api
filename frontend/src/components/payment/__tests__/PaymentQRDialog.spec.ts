import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { enableAutoUnmount, flushPromises, mount } from '@vue/test-utils'
import PaymentQRDialog from '../PaymentQRDialog.vue'

enableAutoUnmount(afterEach)

const pollOrderStatus = vi.hoisted(() => vi.fn())
const cancelOrder = vi.hoisted(() => vi.fn())
const verifyOrder = vi.hoisted(() => vi.fn())
const showError = vi.hoisted(() => vi.fn())
const toCanvas = vi.hoisted(() => vi.fn())

vi.mock('vue-i18n', async () => {
  const actual = await vi.importActual<typeof import('vue-i18n')>('vue-i18n')
  return {
    ...actual,
    useI18n: () => ({
      t: (key: string) => key,
    }),
  }
})

vi.mock('@/stores/payment', () => ({
  usePaymentStore: () => ({
    pollOrderStatus,
  }),
}))

vi.mock('@/stores', () => ({
  useAppStore: () => ({
    showError,
  }),
}))

vi.mock('@/api/payment', () => ({
  paymentAPI: {
    cancelOrder,
    verifyOrder,
  },
}))

vi.mock('qrcode', () => ({
  default: {
    toCanvas,
  },
}))

const paidOrder = {
  id: 42,
  user_id: 9,
  amount: 100,
  pay_amount: 108,
  currency: 'CNY',
  fee_rate: 8,
  payment_type: 'alipay',
  out_trade_no: 'sub2_202606250001',
  status: 'COMPLETED',
  order_type: 'subscription',
  created_at: '2026-06-25T10:00:00Z',
  expires_at: '2099-01-01T10:30:00Z',
  refund_amount: 0,
}

describe('PaymentQRDialog currency display', () => {
  beforeEach(() => {
    vi.useFakeTimers()
    pollOrderStatus.mockReset().mockResolvedValue(paidOrder)
    cancelOrder.mockReset()
    verifyOrder.mockReset()
    showError.mockReset()
    toCanvas.mockReset().mockResolvedValue(undefined)
  })

  afterEach(() => {
    vi.useRealTimers()
  })

  it('uses order currency for pay_amount and USD for credited amount', async () => {
    const wrapper = mount(PaymentQRDialog, {
      props: {
        show: false,
        orderId: 42,
        qrCode: '',
        expiresAt: '2099-01-01T10:30:00Z',
        paymentType: 'alipay',
      },
      global: {
        stubs: {
          BaseDialog: {
            props: ['show'],
            template: '<div v-if="show"><slot /><slot name="footer" /></div>',
          },
          Icon: true,
        },
      },
    })

    await wrapper.setProps({ show: true })
    await flushPromises()
    await vi.advanceTimersByTimeAsync(3000)
    await flushPromises()

    expect(pollOrderStatus).toHaveBeenCalledWith(42)
    expect(wrapper.text()).toContain('$100.00')
    expect(wrapper.text()).toContain('¥108.00')
  })

  function openDialog() {
    return mount(PaymentQRDialog, {
      props: { show: true, orderId: 42, qrCode: '', expiresAt: '2099-01-01T10:30:00Z', paymentType: 'custom' },
      global: { stubs: { BaseDialog: { props: ['show'], template: '<div v-if="show"><slot /><slot name="footer" /></div>' }, Icon: true } }
    })
  }

  it('starts an initially open dialog and ignores pending responses after closing and reopening', async () => {
    let resolveOld!: (order: unknown) => void
    pollOrderStatus.mockReturnValueOnce(new Promise(resolve => { resolveOld = resolve }))
    const wrapper = openDialog()
    await vi.advanceTimersByTimeAsync(6000)
    expect(pollOrderStatus).toHaveBeenCalledOnce()
    await wrapper.setProps({ show: false })
    await wrapper.setProps({ show: true, orderId: 43 })
    resolveOld(paidOrder)
    await flushPromises()
    expect(wrapper.emitted('success')).toBeUndefined()
    expect(wrapper.text()).toContain('payment.qr.waitingPayment')
    await vi.advanceTimersByTimeAsync(3000)
    expect(pollOrderStatus).toHaveBeenLastCalledWith(43)
    expect(wrapper.emitted('success')).toHaveLength(1)
  })

  it.each([
    ['FAILED', 'payment.result.failed'],
    ['CANCELLED', 'payment.qr.cancelled'],
    ['EXPIRED', 'payment.qr.expired'],
  ])('shows the actual %s terminal state and stops waiting', async (status, message) => {
    pollOrderStatus.mockResolvedValue({ ...paidOrder, status })
    const wrapper = openDialog()
    await vi.advanceTimersByTimeAsync(3000)
    expect(wrapper.text()).toContain(message)
    expect(wrapper.text()).not.toContain('payment.qr.waitingPayment')
    expect(wrapper.text()).not.toContain('payment.qr.payInNewWindowHint')
    expect(wrapper.find('.animate-spin').exists()).toBe(false)
    expect(vi.getTimerCount()).toBe(0)
  })
})
