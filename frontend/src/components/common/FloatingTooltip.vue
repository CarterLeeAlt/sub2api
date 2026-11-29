<script setup lang="ts">
import { computed, nextTick, onBeforeUnmount, onMounted, ref, useAttrs, useId, watch } from 'vue'
import { getTooltipPosition, type TooltipPlacement } from '@/utils/floatingPanel'
import { registerEscapeLayer } from '@/utils/escapeLayers'

defineOptions({ inheritAttrs: false })
// Place the panel next to its trigger content; an explicit anchor supports shared table tooltips.
const props = withDefaults(defineProps<{
  id?: string
  anchor?: HTMLElement | null
  offset?: { x: number; y: number }
  open?: boolean
  placement?: TooltipPlacement
  trigger?: 'hover' | 'click' | 'manual'
  toggleOnClick?: boolean
  arrow?: boolean
}>(), { open: undefined, placement: 'top', trigger: 'hover', arrow: false })
const emit = defineEmits<{ 'update:open': [value: boolean] }>()
const attrs = useAttrs()
const generatedId = `tooltip-${useId()}`
const marker = ref<HTMLElement | null>(null)
const panel = ref<HTMLElement | null>(null)
const surface = ref<HTMLElement | null>(null)
const localOpen = ref(false)
const visible = computed(() => props.open ?? localOpen.value)
const ready = ref(false)
const position = ref({ left: 0, top: 0, placement: props.placement, arrowX: 0, arrowY: 0, maxWidth: 0, maxHeight: 0 })
const limits = ref({ maxWidth: 'calc(100vw - 16px)', maxHeight: 'calc(100vh - 16px)' })
const arrowColor = ref('transparent')
let anchorElement: HTMLElement | null = null
let resizeObserver: ResizeObserver | undefined
let closeTimer: ReturnType<typeof setTimeout> | undefined
let frame = 0
let positionGeneration = 0
let unregisterEscape: (() => void) | undefined
let restoringFocus = false

function cancelClose() {
  clearTimeout(closeTimer)
  closeTimer = undefined
}
function setOpen(value: boolean) {
  cancelClose()
  localOpen.value = value
  emit('update:open', value)
}
function contains(target: EventTarget | null) {
  return target instanceof Node && (anchorElement?.contains(target) || panel.value?.contains(target))
}
function enter() {
  if (restoringFocus) return
  cancelClose()
  if (props.trigger === 'hover' && props.open === undefined) setOpen(true)
}
function leave(event: MouseEvent | FocusEvent) {
  if (props.trigger !== 'hover' || contains(event.relatedTarget)) return
  cancelClose()
  // Allow the pointer to cross the 8px gap and enter scrollable/copyable content.
  closeTimer = setTimeout(() => setOpen(false), 120)
}
function click(event: MouseEvent) {
  if ((props.trigger === 'click' || props.toggleOnClick) && props.open === undefined) {
    if (props.trigger === 'click') event.stopPropagation()
    setOpen(!visible.value)
  }
}
function outside(event: MouseEvent) {
  if (props.trigger === 'click' && !contains(event.target)) setOpen(false)
}
function restoreAnchorFocus() {
  if (!panel.value?.contains(document.activeElement) || !anchorElement?.isConnected) return
  const selector = 'button:not(:disabled), a[href], input:not(:disabled), select:not(:disabled), textarea:not(:disabled), [tabindex]:not([tabindex="-1"])'
  const target = anchorElement.matches(selector) ? anchorElement : anchorElement.querySelector<HTMLElement>(selector)
  restoringFocus = true
  target?.focus({ preventScroll: true })
  restoringFocus = false
}
function dismiss() {
  setOpen(false)
  restoreAnchorFocus()
}
function updatePosition() {
  if (!visible.value || !anchorElement || !surface.value) return
  if (!anchorElement.isConnected) { setOpen(false); return }
  const viewport = window.visualViewport
  const width = viewport?.width ?? (document.documentElement.clientWidth || window.innerWidth)
  const height = viewport?.height ?? window.innerHeight
  const left = viewport?.offsetLeft ?? 0
  const top = viewport?.offsetTop ?? 0
  limits.value = { maxWidth: `${Math.max(0, width - 16)}px`, maxHeight: `${Math.max(0, height - 16)}px` }
  // Apply limits before measuring, including after a viewport resize.
  Object.assign(surface.value.style, limits.value)
  let rect = anchorElement.getBoundingClientRect()
  if (rect.width > 0 && rect.height > 0 && (rect.right <= left || rect.left >= left + width || rect.bottom <= top || rect.top >= top + height)) {
    setOpen(false)
    return
  }
  if (props.offset) rect = new DOMRect(rect.left + props.offset.x, rect.top + props.offset.y, 0, 0)
  const viewportRect = { width, height, left, top }
  const measured = getTooltipPosition(rect, surface.value.getBoundingClientRect(), viewportRect, props.placement)
  limits.value = { maxWidth: `${measured.maxWidth}px`, maxHeight: `${measured.maxHeight}px` }
  Object.assign(surface.value.style, limits.value)
  position.value = getTooltipPosition(rect, surface.value.getBoundingClientRect(), viewportRect, measured.placement)
  arrowColor.value = getComputedStyle(surface.value).backgroundColor
  ready.value = true
}
function schedulePosition() {
  if (frame) return
  frame = requestAnimationFrame(() => { frame = 0; updatePosition() })
}
function stopPositioning() {
  positionGeneration++
  resizeObserver?.disconnect()
  resizeObserver = undefined
  cancelAnimationFrame(frame)
  frame = 0
  window.removeEventListener('resize', schedulePosition)
  window.removeEventListener('scroll', schedulePosition, true)
  window.visualViewport?.removeEventListener('resize', schedulePosition)
  window.visualViewport?.removeEventListener('scroll', schedulePosition)
  document.removeEventListener('click', outside, true)
  unregisterEscape?.()
  unregisterEscape = undefined
}
async function startPositioning() {
  stopPositioning()
  const generation = positionGeneration
  ready.value = false
  await nextTick()
  if (generation !== positionGeneration || !visible.value || !anchorElement || !surface.value) return
  updatePosition()
  if (!visible.value) return
  resizeObserver = new ResizeObserver(schedulePosition)
  resizeObserver.observe(anchorElement)
  resizeObserver.observe(surface.value)
  window.addEventListener('resize', schedulePosition)
  window.addEventListener('scroll', schedulePosition, true)
  window.visualViewport?.addEventListener('resize', schedulePosition)
  window.visualViewport?.addEventListener('scroll', schedulePosition)
  document.addEventListener('click', outside, true)
  unregisterEscape = registerEscapeLayer({
    element: () => panel.value,
    zIndex: () => 99999,
    capture: true,
    dismiss,
  })
}
function detachAnchor() {
  anchorElement?.removeEventListener('mouseenter', enter)
  anchorElement?.removeEventListener('mouseleave', leave)
  anchorElement?.removeEventListener('focusin', enter)
  anchorElement?.removeEventListener('focusout', leave)
  anchorElement?.removeEventListener('click', click)
}
function attachAnchor() {
  detachAnchor()
  anchorElement = props.anchor ?? marker.value?.parentElement ?? null
  anchorElement?.addEventListener('mouseenter', enter)
  anchorElement?.addEventListener('mouseleave', leave)
  anchorElement?.addEventListener('focusin', enter)
  anchorElement?.addEventListener('focusout', leave)
  anchorElement?.addEventListener('click', click)
  if (visible.value) void startPositioning()
}
watch(() => props.anchor, attachAnchor, { flush: 'post' })
watch(() => props.placement, schedulePosition)
watch(() => props.offset, schedulePosition)
watch(visible, value => { if (value) void startPositioning(); else { stopPositioning(); cancelClose() } })
onMounted(attachAnchor)
onBeforeUnmount(() => { restoreAnchorFocus(); detachAnchor(); stopPositioning(); cancelClose() })

const arrowStyle = computed(() => {
  const { placement, arrowX, arrowY } = position.value
  return {
    backgroundColor: arrowColor.value,
    left: placement === 'left' ? 'calc(100% - 4px)' : placement === 'right' ? '-4px' : `${arrowX - 4}px`,
    top: placement === 'top' ? 'calc(100% - 4px)' : placement === 'bottom' ? '-4px' : `${arrowY - 4}px`,
  }
})
</script>

<template>
  <span ref="marker" hidden aria-hidden="true"></span>
  <Teleport to="body">
    <Transition enter-active-class="transition-opacity duration-150" enter-from-class="opacity-0" leave-active-class="transition-opacity duration-100" leave-to-class="opacity-0">
    <div
      ref="panel"
      :id="id ?? generatedId"
      v-show="visible"
      role="tooltip"
      class="floating-tooltip fixed z-[99999]"
      :data-placement="position.placement"
      :style="{ left: `${position.left}px`, top: `${position.top}px`, visibility: ready ? 'visible' : 'hidden' }"
      @mouseenter="enter"
      @mouseleave="leave"
      @focusin="enter"
      @focusout="leave"
    >
      <div ref="surface" v-bind="attrs" class="floating-tooltip-content" :style="[attrs.style as any, limits]">
        <slot />
        <button v-if="trigger === 'click' && open === undefined" type="button" class="absolute right-1.5 top-1.5 rounded p-1 text-gray-300 hover:bg-white/10 hover:text-white" aria-label="关闭提示" @click.stop="dismiss">
          <svg class="h-3.5 w-3.5" fill="none" viewBox="0 0 24 24" stroke="currentColor" stroke-width="2"><path stroke-linecap="round" stroke-linejoin="round" d="M6 18L18 6M6 6l12 12" /></svg>
        </button>
      </div>
      <span v-if="arrow" class="pointer-events-none absolute h-2 w-2 rotate-45" :style="arrowStyle" aria-hidden="true"></span>
    </div>
    </Transition>
  </Teleport>
</template>

<style scoped>
.floating-tooltip-content {
  box-sizing: border-box;
  min-width: 0;
  overflow: auto;
  overflow-wrap: anywhere;
  white-space: normal;
}
</style>
