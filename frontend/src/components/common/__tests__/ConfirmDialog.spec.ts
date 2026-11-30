import { afterEach, describe, expect, it, vi } from 'vitest'
import { enableAutoUnmount, flushPromises, mount } from '@vue/test-utils'
import ConfirmDialog from '../ConfirmDialog.vue'

enableAutoUnmount(afterEach)
vi.mock('vue-i18n', () => ({ useI18n: () => ({ t: (key: string) => key }) }))

describe('ConfirmDialog pending operations', () => {
  it('blocks duplicate confirmation and cancellation until the pending operation finishes', async () => {
    const wrapper = mount(ConfirmDialog, {
      attachTo: document.body,
      props: { show: true, title: 'Delete account', message: 'Confirm deletion', confirmText: 'Delete', cancelText: 'Cancel' },
    })
    await flushPromises()
    const buttons = () => Array.from(document.querySelectorAll<HTMLButtonElement>('.modal-footer button'))
    buttons()[1].click()
    await wrapper.setProps({ loading: true })
    for (const button of buttons()) {
      expect(button.disabled).toBe(true)
      button.click()
    }
    document.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true, cancelable: true }))
    await flushPromises()
    expect(wrapper.emitted('confirm')).toHaveLength(1)
    expect(wrapper.emitted('cancel')).toBeUndefined()
    expect(document.querySelector('.modal-header button')).toBeNull()
    expect(buttons()[1].textContent).toContain('common.processing')
    await wrapper.setProps({ loading: false })
    buttons()[1].click()
    expect(wrapper.emitted('confirm')).toHaveLength(2)
    buttons()[0].click()
    expect(wrapper.emitted('cancel')).toHaveLength(1)
  })
})
