import { afterEach, describe, expect, it, vi } from 'vitest'
import { mount } from '@vue/test-utils'
import { nextTick } from 'vue'
import BaseDialog from '../BaseDialog.vue'

vi.mock('vue-i18n', () => ({
  useI18n: () => ({ t: (key: string) => key })
}))

describe('BaseDialog', () => {
  it('focuses an enabled input when the first form field is disabled', async () => {
    const wrapper = mount(BaseDialog, {
      attachTo: document.body,
      props: { show: true, title: 'Editor', showCloseButton: false },
      slots: { default: '<input disabled /><input id="editable-field" />' },
    })
    await nextTick()
    expect(document.activeElement).toBe(document.getElementById('editable-field'))
    wrapper.unmount()
  })

  it('keeps Tab and Shift-Tab inside the dialog, skipping hidden and disabled fields', async () => {
    const wrapper = mount(BaseDialog, {
      attachTo: document.body,
      props: { show: true, title: 'Editor', showCloseButton: false },
      slots: { default: '<input disabled /><div style="display: none"><button>Hidden</button></div><input id="first-field" /><button id="last-field">Save</button>' },
    })
    await nextTick()
    const first = document.getElementById('first-field')!
    const last = document.getElementById('last-field')!
    expect(document.activeElement).toBe(first)
    first.dispatchEvent(new KeyboardEvent('keydown', { key: 'Tab', shiftKey: true, bubbles: true, cancelable: true }))
    expect(document.activeElement).toBe(last)
    last.dispatchEvent(new KeyboardEvent('keydown', { key: 'Tab', bubbles: true, cancelable: true }))
    expect(document.activeElement).toBe(first)
    wrapper.unmount()
  })

  it('focuses an empty dialog and retains keyboard focus until it closes', async () => {
    const wrapper = mount(BaseDialog, {
      props: { show: true, title: 'Loading', showCloseButton: false },
      slots: { default: 'Loading' },
    })
    await nextTick()
    const panel = document.querySelector('.modal-content')!
    expect(document.activeElement).toBe(panel)
    const tab = new KeyboardEvent('keydown', { key: 'Tab', bubbles: true, cancelable: true })
    panel.dispatchEvent(tab)
    expect(tab.defaultPrevented).toBe(true)
    expect(document.activeElement).toBe(panel)
    wrapper.unmount()
  })

  afterEach(() => {
    document.body.innerHTML = ''
    document.body.classList.remove('modal-open')
  })

  it('resets body scroll position when reopened', async () => {
    const wrapper = mount(BaseDialog, {
      attachTo: document.body,
      props: { show: false, title: 'Details' },
      slots: { default: '<div style="height: 2000px">content</div>' },
      global: { stubs: { Icon: true } }
    })

    await wrapper.setProps({ show: true })
    await nextTick()
    const body = document.body.querySelector<HTMLElement>('.modal-body')
    expect(body).not.toBeNull()
    body!.scrollTop = 480

    await wrapper.setProps({ show: false })
    await wrapper.setProps({ show: true })
    await nextTick()

    expect(document.body.querySelector<HTMLElement>('.modal-body')?.scrollTop).toBe(0)
    wrapper.unmount()
  })
})
