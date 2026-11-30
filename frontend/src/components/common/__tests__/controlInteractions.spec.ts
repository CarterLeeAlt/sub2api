import { afterEach, describe, expect, it, vi } from 'vitest'
import { enableAutoUnmount, mount } from '@vue/test-utils'
import { h, nextTick } from 'vue'
import BaseDialog from '../BaseDialog.vue'
import DateRangePicker from '../DateRangePicker.vue'
import ProxySelector from '../ProxySelector.vue'
import AutoRefreshButton from '../AutoRefreshButton.vue'
import Select from '../Select.vue'
import type { Proxy } from '@/types'

vi.mock('vue-i18n', () => ({ useI18n: () => ({ t: (key: string) => key }) }))
vi.mock('@/api/admin', () => ({ adminAPI: { proxies: { testProxy: vi.fn() } } }))
enableAutoUnmount(afterEach)
afterEach(() => { document.body.innerHTML = '' })

const proxies = [1, 2].map(id => ({ id, name: `Proxy ${id}`, host: 'localhost', port: 8080, protocol: 'http' } as Proxy))

describe('common control keyboard and form interactions', () => {
  it.each([
    { name: 'date range', component: DateRangePicker, props: { startDate: '2026-01-01', endDate: '2026-01-02' }, trigger: '.date-picker-trigger' },
    { name: 'proxy', component: ProxySelector, props: { modelValue: null, proxies }, trigger: '.select-trigger' },
    { name: 'auto refresh', component: AutoRefreshButton, props: { enabled: false, countdown: 30, intervalSeconds: 30, intervals: [15, 30] }, trigger: 'button' },
  ])('Escape closes only the $name panel and restores its trigger focus', async ({ component, props, trigger }) => {
    const dialog = mount(BaseDialog, {
      props: { show: true, title: 'Editor' },
      slots: { default: () => h(component, props) },
      global: { stubs: { Transition: true } },
      attachTo: document.body,
    })
    await nextTick()
    const control = dialog.getComponent(component)
    const button = control.get(trigger).element as HTMLButtonElement
    button.focus()
    button.click()
    await nextTick()
    await nextTick()
    expect(button.getAttribute('aria-expanded')).toBe('true')
    document.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true, cancelable: true }))
    await nextTick()
    expect(button.getAttribute('aria-expanded')).toBe('false')
    expect(document.activeElement).toBe(button)
    expect(dialog.emitted('close')).toBeUndefined()
    document.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true, cancelable: true }))
    expect(dialog.emitted('close')).toHaveLength(1)
  })

  it('selects a proxy with arrows and Enter, preserves input method composition, and restores focus', async () => {
    const wrapper = mount(ProxySelector, { props: { modelValue: null, proxies }, attachTo: document.body, global: { stubs: { Transition: true } } })
    await wrapper.get('.select-trigger').trigger('keydown', { key: 'ArrowDown' })
    const input = wrapper.get('input')
    await input.trigger('keydown', { key: 'Enter', isComposing: true })
    expect(wrapper.emitted('update:modelValue')).toBeUndefined()
    await input.trigger('keydown', { key: 'ArrowDown' })
    const enter = new KeyboardEvent('keydown', { key: 'Enter', bubbles: true, cancelable: true })
    input.element.dispatchEvent(enter)
    await nextTick()
    expect(enter.defaultPrevented).toBe(true)
    expect(wrapper.emitted('update:modelValue')).toEqual([[1]])
    expect(document.activeElement).toBe(wrapper.get('.select-trigger').element)
  })

  it('allows keyboard selection of no proxy after a search with no matches', async () => {
    const wrapper = mount(ProxySelector, { props: { modelValue: 1, proxies } })
    await wrapper.get('.select-trigger').trigger('click')
    await wrapper.get('input').setValue('missing')
    await wrapper.get('input').trigger('keydown', { key: 'Enter' })
    expect(wrapper.emitted('update:modelValue')).toEqual([[null]])
  })

  it('keeps keyboard activation of a proxy test button from selecting that proxy', async () => {
    const wrapper = mount(ProxySelector, { props: { modelValue: null, proxies } })
    await wrapper.get('.select-trigger').trigger('click')
    await wrapper.findAll('.test-btn')[0].trigger('keydown', { key: 'Enter' })
    expect(wrapper.emitted('update:modelValue')).toBeUndefined()
    await wrapper.findAll('[role="option"]')[1].trigger('keydown', { key: ' ' })
    expect(wrapper.emitted('update:modelValue')).toEqual([[1]])
  })

  it('closes the proxy panel when focus leaves it using Tab', async () => {
    const wrapper = mount(ProxySelector, { props: { modelValue: null, proxies }, attachTo: document.body, global: { stubs: { Transition: true } } })
    const next = document.createElement('button')
    document.body.append(next)
    await wrapper.get('.select-trigger').trigger('click')
    await nextTick()
    next.focus()
    await nextTick()
    expect(wrapper.find('.select-dropdown').exists()).toBe(false)
    expect(document.activeElement).toBe(next)
  })

  it.each(['', '2026-01-03', '2999-01-01'])('does not apply an incomplete, reversed or future date range (%s)', async start => {
    const wrapper = mount(DateRangePicker, { props: { startDate: '2026-01-01', endDate: '2026-01-02' } })
    await wrapper.get('.date-picker-trigger').trigger('click')
    await wrapper.findAll('input')[0].setValue(start)
    expect((wrapper.get('.date-picker-apply').element as HTMLButtonElement).disabled).toBe(true)
    await wrapper.get('.date-picker-apply').trigger('click')
    expect(wrapper.emitted('change')).toBeUndefined()
  })

  it('does not submit a form from date presets, apply, or auto-refresh controls', async () => {
    const submit = vi.fn((event: Event) => event.preventDefault())
    const wrapper = mount({
      render: () => h('form', { onSubmit: submit }, [
        h(DateRangePicker, { startDate: '2026-01-01', endDate: '2026-01-02' }),
        h(AutoRefreshButton, { enabled: false, countdown: 30, intervalSeconds: 30, intervals: [15, 30] }),
      ]),
    }, { attachTo: document.body })
    await wrapper.get('.date-picker-trigger').trigger('click')
    for (const button of wrapper.findAll('.date-picker-preset')) (button.element as HTMLButtonElement).click()
    const applyButton = wrapper.get('.date-picker-apply').element as HTMLButtonElement
    applyButton.click()
    await wrapper.getComponent(AutoRefreshButton).get('button').trigger('click')
    for (const button of wrapper.getComponent(AutoRefreshButton).findAll('button')) {
      expect((button.element as HTMLButtonElement).type).toBe('button')
    }
    expect(submit).not.toHaveBeenCalled()
  })

  it('applies a complete date range using Enter without submitting the form', async () => {
    const wrapper = mount(DateRangePicker, { props: { startDate: '2026-01-01', endDate: '2026-01-02' } })
    await wrapper.get('.date-picker-trigger').trigger('click')
    const input = wrapper.get('input')
    const composing = new KeyboardEvent('keydown', { key: 'Enter', isComposing: true, bubbles: true, cancelable: true })
    input.element.dispatchEvent(composing)
    expect(composing.defaultPrevented).toBe(false)
    expect(wrapper.emitted('change')).toBeUndefined()
    const enter = new KeyboardEvent('keydown', { key: 'Enter', bubbles: true, cancelable: true })
    input.element.dispatchEvent(enter)
    expect(enter.defaultPrevented).toBe(true)
    expect(wrapper.emitted('change')).toEqual([[{ startDate: '2026-01-01', endDate: '2026-01-02', preset: null }]])
  })

  it.each([false, true])('returns focus to the Select trigger before %s Shift-Tab leaves a teleported panel', async shiftKey => {
    const wrapper = mount(Select, {
      props: { modelValue: 1, options: [{ value: 1, label: 'One' }], searchable: true },
      attachTo: document.body,
      global: { stubs: { Transition: true } },
    })
    await wrapper.get('.select-trigger').trigger('click')
    await nextTick()
    const input = document.querySelector<HTMLInputElement>('.select-search-input')!
    expect(document.activeElement).toBe(input)
    const tab = new KeyboardEvent('keydown', { key: 'Tab', shiftKey, bubbles: true, cancelable: true })
    input.dispatchEvent(tab)
    expect(tab.defaultPrevented).toBe(false)
    expect(document.activeElement).toBe(wrapper.get('.select-trigger').element)
    await nextTick()
    expect(document.querySelector('.select-dropdown-portal')).toBeNull()
  })
})
