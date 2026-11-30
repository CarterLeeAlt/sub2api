import { afterEach, describe, expect, it, vi } from 'vitest'
import { enableAutoUnmount, mount } from '@vue/test-utils'
import { h, nextTick, onBeforeMount, type Ref } from 'vue'
import { useChartDarkMode } from '../useChartDarkMode'

enableAutoUnmount(afterEach)
afterEach(() => {
  document.documentElement.classList.remove('dark', 'chart-theme-test')
  vi.restoreAllMocks()
})

function mountTheme() {
  let dark!: Ref<boolean>
  const wrapper = mount({
    setup() {
      dark = useChartDarkMode()
      return () => h('output', dark.value ? 'dark' : 'light')
    },
  })
  return { wrapper, get dark() { return dark.value } }
}

async function setDark(dark: boolean) {
  document.documentElement.classList.toggle('dark', dark)
  await nextTick()
  await nextTick()
}

describe('useChartDarkMode', () => {
  it.each([false, true])('reads the existing dark class on initial mount (%s)', dark => {
    document.documentElement.classList.toggle('dark', dark)
    const state = mountTheme()
    expect(state.dark).toBe(dark)
    expect(state.wrapper.text()).toBe(dark ? 'dark' : 'light')
  })

  it('reacts to both directions repeatedly while leaving unrelated root classes intact', async () => {
    const { wrapper } = mountTheme()
    document.documentElement.classList.add('chart-theme-test')
    for (const dark of [true, false, true, false]) {
      await setDark(dark)
      expect(wrapper.text()).toBe(dark ? 'dark' : 'light')
      expect(document.documentElement.classList.contains('chart-theme-test')).toBe(true)
    }
  })

  it('synchronizes a theme change between setup and mounting', () => {
    const wrapper = mount({
      setup() {
        const dark = useChartDarkMode()
        onBeforeMount(() => document.documentElement.classList.add('dark'))
        return () => h('output', dark.value ? 'dark' : 'light')
      },
    })
    return nextTick().then(() => expect(wrapper.text()).toBe('dark'))
  })

  it('disconnects on unmount without stopping another mounted chart', async () => {
    const disconnect = vi.spyOn(MutationObserver.prototype, 'disconnect')
    const first = mountTheme()
    const second = mountTheme()
    await setDark(true)
    expect(first.dark).toBe(true)
    expect(second.dark).toBe(true)
    first.wrapper.unmount()
    expect(disconnect).toHaveBeenCalledTimes(1)
    await setDark(false)
    expect(first.dark).toBe(true)
    expect(second.wrapper.text()).toBe('light')
    second.wrapper.unmount()
    expect(disconnect).toHaveBeenCalledTimes(2)
  })
})
