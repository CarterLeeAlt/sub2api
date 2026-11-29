import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { enableAutoUnmount, mount } from '@vue/test-utils'
import { nextTick, ref } from 'vue'
import BaseDialog from '../BaseDialog.vue'
import HelpTooltip from '../HelpTooltip.vue'
import FloatingTooltip from '../FloatingTooltip.vue'

enableAutoUnmount(afterEach)
beforeEach(() => vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout', 'requestAnimationFrame', 'cancelAnimationFrame'] }))
afterEach(async () => {
  await vi.runAllTimersAsync()
  document.body.innerHTML = ''
  vi.restoreAllMocks()
  vi.useRealTimers()
})
const pressEscape = () => document.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true, cancelable: true }))

describe('stacked dialog Escape handling', () => {
  it('closes only the most recently opened dialog, then allows the parent to close', async () => {
    const parent = mount(BaseDialog, { props: { show: true, title: 'Parent' } })
    const child = mount(BaseDialog, { props: { show: true, title: 'Child' } })
    pressEscape()
    expect(child.emitted('close')).toHaveLength(1)
    expect(parent.emitted('close')).toBeUndefined()
    await child.setProps({ show: false })
    pressEscape()
    expect(parent.emitted('close')).toHaveLength(1)
  })

  it('does not dismiss a parent behind a child that disallows Escape', () => {
    const parent = mount(BaseDialog, { props: { show: true, title: 'Parent' } })
    const child = mount(BaseDialog, { props: { show: true, title: 'Child', closeOnEscape: false } })
    pressEscape()
    expect(child.emitted('close')).toBeUndefined()
    expect(parent.emitted('close')).toBeUndefined()
    child.unmount()
    pressEscape()
    expect(parent.emitted('close')).toHaveLength(1)
  })

  it('closes help first, preserves the draft, then closes the editor and restores focus', async () => {
    const wrapper = mount({
      components: { BaseDialog, HelpTooltip },
      setup: () => ({ show: ref(false), draft: ref('unsaved') }),
      template: `<button id="editor-opener" @click="show = true">Edit</button>
        <BaseDialog :show="show" title="Editor" @close="show = false">
          <input id="draft" v-model="draft" /><HelpTooltip trigger="click" content="Help" />
        </BaseDialog>`,
    }, { attachTo: document.body })
    const opener = wrapper.get('#editor-opener').element as HTMLButtonElement
    opener.focus()
    opener.click()
    await nextTick()
    await nextTick()
    const trigger = document.querySelector<HTMLButtonElement>('[aria-label="帮助说明"]')!
    trigger.focus()
    trigger.click()
    await nextTick()
    await nextTick()
    const tooltip = document.querySelector<HTMLElement>('[role="tooltip"]')!
    tooltip.querySelector('button')!.focus()
    pressEscape()
    await nextTick()
    await vi.runAllTimersAsync()
    expect(tooltip.style.display).toBe('none')
    expect(document.querySelector('[role="dialog"]')).not.toBeNull()
    expect(document.querySelector<HTMLInputElement>('#draft')!.value).toBe('unsaved')
    expect(document.activeElement).toBe(trigger)
    pressEscape()
    await nextTick()
    await vi.runAllTimersAsync()
    expect(document.querySelector('[role="dialog"]')).toBeNull()
    expect(document.activeElement).toBe(opener)
  })

  it('routes Escape through a child tooltip, child dialog and parent dialog one at a time', async () => {
    const parent = mount(BaseDialog, { props: { show: true, title: 'Parent' } })
    const child = mount(BaseDialog, {
      props: { show: true, title: 'Child', zIndex: 60 },
      slots: { default: HelpTooltip },
    })
    await child.getComponent(HelpTooltip).trigger('mouseenter')
    await nextTick()
    pressEscape()
    await nextTick()
    expect(child.emitted('close')).toBeUndefined()
    expect(parent.emitted('close')).toBeUndefined()
    pressEscape()
    expect(child.emitted('close')).toHaveLength(1)
    expect(parent.emitted('close')).toBeUndefined()
    await child.setProps({ show: false })
    pressEscape()
    expect(parent.emitted('close')).toHaveLength(1)
  })

  it('respects visual z-index and keys already consumed by an inner control', async () => {
    const high = mount(BaseDialog, { props: { show: true, title: 'High', zIndex: 80 } })
    const low = mount(BaseDialog, { props: { show: true, title: 'Low', zIndex: 40 } })
    await nextTick()
    const consumed = new KeyboardEvent('keydown', { key: 'Escape', cancelable: true })
    consumed.preventDefault()
    document.dispatchEvent(consumed)
    expect(high.emitted('close')).toBeUndefined()
    pressEscape()
    expect(high.emitted('close')).toHaveLength(1)
    expect(low.emitted('close')).toBeUndefined()
  })

  it('dismisses only the visually topmost controlled tooltip and removes listeners on unmount', async () => {
    const add = vi.spyOn(document, 'addEventListener')
    const remove = vi.spyOn(document, 'removeEventListener')
    const addWindow = vi.spyOn(window, 'addEventListener')
    const removeWindow = vi.spyOn(window, 'removeEventListener')
    const wrapper = mount({
      components: { FloatingTooltip },
      setup: () => ({ first: ref(true), second: ref(true) }),
      template: `<div><button>Anchor</button>
        <FloatingTooltip v-model:open="first" trigger="manual">First</FloatingTooltip>
        <FloatingTooltip v-model:open="second" trigger="manual">Second</FloatingTooltip></div>`,
    }, { attachTo: document.body })
    await nextTick()
    await nextTick()
    pressEscape()
    await nextTick()
    await vi.runAllTimersAsync()
    const panels = Array.from(document.querySelectorAll<HTMLElement>('[role="tooltip"]'))
    expect(panels[0]!.style.display).not.toBe('none')
    expect(panels[1]!.style.display).toBe('none')
    wrapper.unmount()
    const handler = add.mock.calls.find(([type]) => type === 'keydown')?.[1]
    expect(handler).toBeDefined()
    expect(remove.mock.calls.some(([type, listener]) => type === 'keydown' && listener === handler)).toBe(true)
    const captureHandler = addWindow.mock.calls.find(([type, , capture]) => type === 'keydown' && capture === true)?.[1]
    expect(captureHandler).toBeDefined()
    expect(removeWindow.mock.calls.some(([type, listener, capture]) => type === 'keydown' && listener === captureHandler && capture === true)).toBe(true)
    expect(document.querySelector('[role="tooltip"]')).toBeNull()
    add.mockRestore()
    remove.mockRestore()
  })

  it('restores focus and removes Escape ownership when an open dialog is unmounted', async () => {
    const opener = document.createElement('button')
    document.body.append(opener)
    opener.focus()
    const dialog = mount(BaseDialog, { props: { show: true, title: 'Transient' } })
    await nextTick()
    dialog.unmount()
    expect(document.activeElement).toBe(opener)
    const event = new KeyboardEvent('keydown', { key: 'Escape', cancelable: true })
    document.dispatchEvent(event)
    expect(event.defaultPrevented).toBe(false)
    opener.remove()
  })

  it.each(['before', 'after'])('allows independent dropdown listeners registered %s the dialog to run', order => {
    const documentHandler = vi.fn()
    const windowHandler = vi.fn()
    const attach = () => {
      document.addEventListener('keydown', documentHandler)
      window.addEventListener('keydown', windowHandler)
    }
    if (order === 'before') attach()
    const dialog = mount(BaseDialog, { props: { show: true, title: 'Protected editor', closeOnEscape: false } })
    if (order === 'after') attach()
    try {
      pressEscape()
      expect(documentHandler).toHaveBeenCalledTimes(1)
      expect(windowHandler).toHaveBeenCalledTimes(1)
      expect(dialog.emitted('close')).toBeUndefined()
    } finally {
      document.removeEventListener('keydown', documentHandler)
      window.removeEventListener('keydown', windowHandler)
    }
  })

  it.each(['document-before', 'document-after', 'window-bubble', 'document-capture'])(
    'keeps the parent dropdown and draft when help closes with a %s listener', async location => {
      const capture = location === 'document-capture'
      const target = location === 'window-bubble' ? window : document
      const legacyHandler = vi.fn((event: Event) => { if (capture) event.stopPropagation() })
      const attach = () => target.addEventListener('keydown', legacyHandler, capture)
      if (location !== 'document-after') attach()
      const parent = mount(BaseDialog, {
        props: { show: true, title: 'Editor' },
        slots: { default: '<input value="unsaved draft" /><HelpTooltip trigger="click" content="Help" />' },
        global: { components: { HelpTooltip } },
      })
      if (location === 'document-after') attach()
      try {
        await parent.findComponent(HelpTooltip).trigger('click')
        await nextTick()
        pressEscape()
        await nextTick()
        await vi.runAllTimersAsync()
        expect(legacyHandler).not.toHaveBeenCalled()
        expect(parent.emitted('close')).toBeUndefined()
        expect(document.querySelector<HTMLInputElement>('[role="dialog"] input')!.value).toBe('unsaved draft')
        expect(document.querySelector<HTMLElement>('[role="tooltip"]')!.style.display).toBe('none')
        pressEscape()
        expect(legacyHandler).toHaveBeenCalledTimes(1)
        if (capture) expect(parent.emitted('close')).toBeUndefined()
        else expect(parent.emitted('close')).toHaveLength(1)
      } finally {
        target.removeEventListener('keydown', legacyHandler, capture)
      }
    },
  )
})
