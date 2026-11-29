import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { enableAutoUnmount, mount } from '@vue/test-utils'
import { nextTick } from 'vue'
import HelpTooltip from '@/components/common/HelpTooltip.vue'

enableAutoUnmount(afterEach)

function getTooltipElement(): HTMLDivElement {
  const tooltip = document.body.querySelector('[role="tooltip"]')
  if (!(tooltip instanceof HTMLDivElement)) {
    throw new Error('tooltip element not found')
  }
  return tooltip
}

describe('HelpTooltip', () => {
  beforeEach(() => vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout', 'requestAnimationFrame', 'cancelAnimationFrame'] }))
  afterEach(async () => {
    await vi.runAllTimersAsync()
    document.body.innerHTML = ''
    vi.useRealTimers()
  })

  it('keeps the existing hover interaction by default', async () => {
    const wrapper = mount(HelpTooltip, {
      attachTo: document.body,
      props: {
        content: 'hover details',
      },
    })

    const trigger = wrapper.get('.group')
    const tooltip = getTooltipElement()

    expect(tooltip.style.display).toBe('none')

    await trigger.trigger('mouseenter')
    await nextTick()
    expect(tooltip.style.display).not.toBe('none')

    await trigger.trigger('mouseleave')
    await vi.runAllTimersAsync()
    await nextTick()
    expect(tooltip.style.display).toBe('none')

    wrapper.unmount()
  })

  it('keeps a hover tooltip open while the pointer moves between the trigger and the tooltip', async () => {
    const wrapper = mount(HelpTooltip, {
      attachTo: document.body,
      props: {
        content: 'copyable details',
      },
    })

    const trigger = wrapper.get('.group')
    const tooltip = getTooltipElement()

    await trigger.trigger('mouseenter')
    await nextTick()
    expect(tooltip.style.display).not.toBe('none')

    await trigger.trigger('mouseleave', { relatedTarget: tooltip })
    await nextTick()
    expect(tooltip.style.display).not.toBe('none')

    tooltip.dispatchEvent(new MouseEvent('mouseleave', { relatedTarget: trigger.element }))
    await nextTick()
    expect(tooltip.style.display).not.toBe('none')

    tooltip.dispatchEvent(new MouseEvent('mouseleave', { relatedTarget: null }))
    await vi.runAllTimersAsync()
    await nextTick()
    expect(tooltip.style.display).toBe('none')

    wrapper.unmount()
  })

  it('lets the native hover help button toggle after focus has opened the tooltip', async () => {
    const wrapper = mount(HelpTooltip, { attachTo: document.body, props: { content: 'hover details' } })
    const trigger = wrapper.get('button')
    ;(trigger.element as HTMLButtonElement).focus()
    await nextTick()
    expect(getTooltipElement().style.display).not.toBe('none')
    await trigger.trigger('click')
    await vi.runAllTimersAsync()
    expect(getTooltipElement().style.display).toBe('none')
    await trigger.trigger('click')
    await nextTick()
    expect(getTooltipElement().style.display).not.toBe('none')
    wrapper.unmount()
  })

  it('supports click-to-toggle details and closes on outside click', async () => {
    const wrapper = mount(HelpTooltip, {
      attachTo: document.body,
      props: {
        content: 'click details',
        trigger: 'click',
      },
    })

    const trigger = wrapper.get('.group')
    const tooltip = getTooltipElement()

    expect(tooltip.style.display).toBe('none')

    await trigger.trigger('click')
    await nextTick()
    expect(tooltip.style.display).not.toBe('none')
    expect(tooltip.textContent).toContain('click details')

    const closeButton = tooltip.querySelector('button[aria-label="关闭提示"]')
    if (!(closeButton instanceof HTMLButtonElement)) {
      throw new Error('close button not found')
    }
    closeButton.click()
    await nextTick()
    await vi.runAllTimersAsync()
    expect(tooltip.style.display).toBe('none')

    await trigger.trigger('click')
    await nextTick()
    expect(tooltip.style.display).not.toBe('none')

    document.body.dispatchEvent(new MouseEvent('click', { bubbles: true }))
    await nextTick()
    await vi.runAllTimersAsync()
    expect(tooltip.style.display).toBe('none')

    wrapper.unmount()
  })

  it('uses one native button with expanded state and a stable content association', async () => {
    const wrapper = mount(HelpTooltip, { attachTo: document.body, props: { trigger: 'click', content: 'details' } })
    const trigger = wrapper.get('button')
    const tooltip = getTooltipElement()
    expect(trigger.attributes('type')).toBe('button')
    expect(trigger.attributes('aria-label')).toBe('帮助说明')
    expect(wrapper.attributes('tabindex')).toBeUndefined()
    expect(trigger.attributes('aria-expanded')).toBe('false')
    expect(trigger.attributes('aria-controls')).toBe(tooltip.id)
    ;(trigger.element as HTMLButtonElement).focus()
    await trigger.trigger('click')
    await nextTick()
    expect(trigger.attributes('aria-expanded')).toBe('true')
    expect(trigger.attributes('aria-describedby')).toBe(tooltip.id)
    const close = tooltip.querySelector('button')!
    close.focus()
    close.click()
    await vi.runAllTimersAsync()
    expect(document.activeElement).toBe(trigger.element)
    expect(trigger.attributes('aria-expanded')).toBe('false')
    expect(trigger.attributes('aria-describedby')).toBeUndefined()
    wrapper.unmount()
  })

  it('binds custom button and link semantics without a second tab stop or nested buttons', async () => {
    const wrapper = mount(HelpTooltip, {
      attachTo: document.body,
      props: { trigger: 'click', content: 'custom details' },
      slots: { trigger: '<template #default="{ triggerAttrs }"><button v-bind="triggerAttrs" type="button" aria-label="支付帮助">?</button></template>' },
    })
    expect(wrapper.findAll('button')).toHaveLength(1)
    const trigger = wrapper.get('button')
    await trigger.trigger('click')
    await nextTick()
    expect(trigger.attributes('aria-expanded')).toBe('true')
    expect(trigger.attributes('aria-controls')).toBe(getTooltipElement().id)
    expect(trigger.attributes('aria-label')).toBe('支付帮助')
    wrapper.unmount()

    const link = mount(HelpTooltip, {
      attachTo: document.body,
      props: { content: 'homepage' },
      slots: { trigger: '<template #default="{ triggerAttrs }"><a v-bind="triggerAttrs" href="#homepage">Homepage</a></template>' },
    })
    expect(link.findAll('button')).toHaveLength(0)
    expect(link.attributes('tabindex')).toBeUndefined()
    await link.get('a').trigger('focusin')
    await nextTick()
    expect(link.get('a').attributes('aria-describedby')).toBe(getTooltipElement().id)
    expect(link.get('a').attributes('href')).toBe('#homepage')
    link.unmount()
  })
})
