import { onBeforeUnmount, onMounted, ref } from 'vue'

export function useChartDarkMode() {
  const readTheme = () => typeof document !== 'undefined' && document.documentElement.classList.contains('dark')
  const isDarkMode = ref(readTheme())
  const update = () => { isDarkMode.value = readTheme() }
  let observer: MutationObserver | undefined
  onMounted(() => {
    update()
    observer = new MutationObserver(update)
    observer.observe(document.documentElement, { attributes: true, attributeFilter: ['class'] })
  })
  onBeforeUnmount(() => observer?.disconnect())
  return isDarkMode
}
