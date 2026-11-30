import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { mount, type VueWrapper } from '@vue/test-utils'
import { nextTick, ref } from 'vue'
import FloatingTooltip from '../FloatingTooltip.vue'

let wrapper: VueWrapper | undefined
let observers: Array<{ callback: ResizeObserverCallback; disconnect: ReturnType<typeof vi.fn> }>
let anchorRect: DOMRect
let surfaceRect: DOMRect

beforeEach(() => {
  vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout', 'requestAnimationFrame', 'cancelAnimationFrame'] })
  observers = []
  anchorRect = new DOMRect(970, 300, 16, 16)
  surfaceRect = new DOMRect(0, 0, 220, 180)
  vi.stubGlobal('ResizeObserver', class {
    disconnect = vi.fn()
    observe = vi.fn()
    constructor(public callback: ResizeObserverCallback) { observers.push(this) }
  })
  vi.spyOn(HTMLElement.prototype, 'getBoundingClientRect').mockImplementation(function (this: HTMLElement) {
    return this.classList.contains('floating-tooltip-content') ? surfaceRect : anchorRect
  })
})
afterEach(async () => {
  wrapper?.unmount()
  wrapper = undefined
  await vi.runAllTimersAsync()
  vi.restoreAllMocks()
  vi.unstubAllGlobals()
  vi.useRealTimers()
  document.body.innerHTML = ''
})

async function mountTooltip(trigger = 'hover') {
  wrapper = mount({
    components: { FloatingTooltip },
    template: `<div class="anchor"><button>Details</button><FloatingTooltip placement="right" trigger="${trigger}" arrow>Details content</FloatingTooltip></div>`,
  }, { attachTo: document.body })
  await wrapper.trigger(trigger === 'click' ? 'click' : 'mouseenter')
  await nextTick()
  return document.querySelector('[role="tooltip"]') as HTMLElement
}

describe('FloatingTooltip', () => {
  it('受控点击由按钮切换一次，外部点击通过更新事件关闭', async () => {
    wrapper = mount({
      components: { FloatingTooltip },
      setup: () => ({ open: ref(false), anchor: ref<HTMLElement | null>(null) }),
      template: `<div><button ref="anchor" @click.stop="open = !open">More</button>
        <FloatingTooltip v-model:open="open" :anchor="anchor" trigger="click">Details</FloatingTooltip></div>`,
    }, { attachTo: document.body })
    const panel = document.querySelector<HTMLElement>('[role="tooltip"]')!
    await wrapper.get('button').trigger('click')
    await nextTick()
    expect(panel.style.display).not.toBe('none')
    await wrapper.get('button').trigger('click')
    await vi.runAllTimersAsync()
    expect(panel.style.display).toBe('none')
    await wrapper.get('button').trigger('click')
    await nextTick()
    document.body.click()
    await vi.runAllTimersAsync()
    expect(panel.style.display).toBe('none')
  })

  it('测量实际内容后翻转，并随滚动和内容尺寸变化重新定位', async () => {
    const tooltip = await mountTooltip()
    expect(tooltip.dataset.placement).toBe('left')
    expect(parseFloat(tooltip.style.left)).toBe(742)
    anchorRect = new DOMRect(450, 200, 16, 16)
    window.dispatchEvent(new Event('scroll'))
    await vi.runAllTimersAsync()
    expect(tooltip.dataset.placement).toBe('right')
    expect(parseFloat(tooltip.style.left)).toBe(474)
    surfaceRect = new DOMRect(0, 0, 600, 500)
    observers.at(-1)!.callback([], {} as ResizeObserver)
    await vi.runAllTimersAsync()
    expect(parseFloat(tooltip.style.left) + 600).toBeLessThanOrEqual(window.innerWidth - 8)
    expect(parseFloat(tooltip.style.top)).toBeGreaterThanOrEqual(8)
  })

  it('跨过间隙移入内容后保持显示，移出、Escape、重新打开均正常', async () => {
    const tooltip = await mountTooltip()
    await wrapper!.trigger('mouseleave')
    await vi.advanceTimersByTimeAsync(60)
    tooltip.dispatchEvent(new MouseEvent('mouseenter'))
    await vi.runAllTimersAsync()
    expect(tooltip.style.display).not.toBe('none')
    tooltip.dispatchEvent(new MouseEvent('mouseleave'))
    await vi.runAllTimersAsync()
    expect(tooltip.style.display).toBe('none')
    await wrapper!.trigger('focusin')
    await nextTick()
    expect(tooltip.style.display).not.toBe('none')
    document.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape' }))
    await vi.runAllTimersAsync()
    expect(tooltip.style.display).toBe('none')
  })

  it('点击模式允许在浮层内操作，只在点击外部或关闭按钮时关闭', async () => {
    const tooltip = await mountTooltip('click')
    tooltip.dispatchEvent(new MouseEvent('click', { bubbles: true }))
    await nextTick()
    expect(tooltip.style.display).not.toBe('none')
    document.body.click()
    await vi.runAllTimersAsync()
    expect(tooltip.style.display).toBe('none')
    await wrapper!.trigger('click')
    await nextTick()
    tooltip.querySelector('button')!.click()
    await vi.runAllTimersAsync()
    expect(tooltip.style.display).toBe('none')
  })

  it('打开后立即卸载不会留下测量监听或页面浮层', async () => {
    await mountTooltip()
    wrapper!.unmount()
    wrapper = undefined
    await vi.runAllTimersAsync()
    expect(document.querySelector('[role="tooltip"]')).toBeNull()
    expect(observers.length).toBeGreaterThan(0)
    for (const observer of observers) expect(observer.disconnect).toHaveBeenCalled()
  })

  it('显式 anchor 更换后移除旧触发监听，并保留受控 open 契约', async () => {
    const first = document.createElement('button')
    const second = document.createElement('button')
    document.body.append(first, second)
    wrapper = mount(FloatingTooltip, { attachTo: document.body, props: { anchor: first }, slots: { default: 'Shared' } })
    await wrapper.setProps({ anchor: second })
    first.dispatchEvent(new MouseEvent('mouseenter'))
    await nextTick()
    const tooltip = document.querySelector<HTMLElement>('[role="tooltip"]')!
    expect(tooltip.style.display).toBe('none')
    second.dispatchEvent(new MouseEvent('mouseenter'))
    await nextTick()
    await nextTick()
    expect(tooltip.style.display).not.toBe('none')
    await wrapper.setProps({ open: true, trigger: 'manual' })
    document.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape' }))
    await nextTick()
    expect(wrapper.emitted('update:open')?.at(-1)).toEqual([false])
    expect(tooltip.style.display).not.toBe('none')
    await wrapper.setProps({ open: false })
    await vi.runAllTimersAsync()
    expect(tooltip.style.display).toBe('none')
  })
})
