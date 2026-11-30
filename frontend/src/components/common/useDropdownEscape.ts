import { onBeforeUnmount, watch, type Ref } from 'vue'
import { registerEscapeLayer } from '@/utils/escapeLayers'

// Register only while visible so Escape dismisses this panel before its parent dialog.
export function useDropdownEscape(
  open: Ref<boolean>,
  panel: Ref<HTMLElement | null>,
  trigger: Ref<HTMLElement | null>,
  zIndex: number,
) {
  let unregister: (() => void) | undefined
  watch(open, visible => {
    unregister?.()
    unregister = visible ? registerEscapeLayer({
      element: () => panel.value,
      zIndex: () => {
        const dialog = panel.value?.closest<HTMLElement>('[role="dialog"]')
        return dialog ? Math.max(zIndex, Number(getComputedStyle(dialog).zIndex) || 50) : zIndex
      },
      capture: true,
      dismiss: () => {
        open.value = false
        trigger.value?.focus()
      },
    }) : undefined
  })
  onBeforeUnmount(() => unregister?.())
}
