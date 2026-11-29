interface EscapeLayer {
  element: () => HTMLElement | null
  zIndex: () => number
  dismiss: () => void
  capture?: boolean
}

const layers: EscapeLayer[] = []

function compareLayers(first: EscapeLayer, second: EscapeLayer) {
  const difference = first.zIndex() - second.zIndex()
  if (difference) return difference
  const firstElement = first.element()
  const secondElement = second.element()
  if (firstElement && secondElement) {
    const position = firstElement.compareDocumentPosition(secondElement)
    // Teleported panels with equal z-index paint in DOM order.
    if (!(position & Node.DOCUMENT_POSITION_DISCONNECTED)) {
      if (position & Node.DOCUMENT_POSITION_FOLLOWING) return -1
      if (position & Node.DOCUMENT_POSITION_PRECEDING) return 1
    }
  }
  return layers.indexOf(first) - layers.indexOf(second)
}

function dismissTop(event: KeyboardEvent, capture: boolean) {
  if (event.key !== 'Escape' || event.defaultPrevented || event.isComposing) return
  const top = [...layers].sort(compareLayers).at(-1)
  if (!top || Boolean(top.capture) !== capture) return
  // A tooltip shields its parents before their independent listeners run.
  // Dialog dismissal leaves legacy dropdown/document/window handlers intact.
  if (capture) {
    event.preventDefault()
    event.stopImmediatePropagation()
  }
  top.dismiss()
}

const handleCaptureEscape = (event: KeyboardEvent) => dismissTop(event, true)
const handleEscape = (event: KeyboardEvent) => dismissTop(event, false)

export function registerEscapeLayer(layer: EscapeLayer) {
  if (layers.length === 0) {
    window.addEventListener('keydown', handleCaptureEscape, true)
    document.addEventListener('keydown', handleEscape)
  }
  layers.push(layer)
  return () => {
    const index = layers.indexOf(layer)
    if (index !== -1) layers.splice(index, 1)
    if (layers.length === 0) {
      window.removeEventListener('keydown', handleCaptureEscape, true)
      document.removeEventListener('keydown', handleEscape)
    }
  }
}
