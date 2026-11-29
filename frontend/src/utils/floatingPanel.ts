export interface FloatingPanelPosition {
  top: number | null
  bottom: number | null
  left: number
  width: number
  maxHeight: number
}

export interface FloatingPanelOptions {
  viewportPadding?: number
  gap?: number
  maxWidth?: number
  maxHeightRatio?: number
  mobileBreakpoint?: number
  minComfortableHeight?: number
}

export type TooltipPlacement = 'top' | 'bottom' | 'left' | 'right'

/** Viewport coordinates throughout; fixed elements must not add document scroll offsets. */
export function getTooltipPosition(
  anchor: Pick<DOMRect, 'left' | 'right' | 'top' | 'bottom' | 'width' | 'height'>,
  size: { width: number; height: number },
  viewport: { width: number; height: number; left?: number; top?: number },
  preferred: TooltipPlacement = 'top',
) {
  const padding = 8
  const gap = 8
  const leftEdge = (viewport.left ?? 0) + padding
  const topEdge = (viewport.top ?? 0) + padding
  const rightEdge = (viewport.left ?? 0) + viewport.width - padding
  const bottomEdge = (viewport.top ?? 0) + viewport.height - padding
  const viewportWidth = Math.max(0, rightEdge - leftEdge)
  const viewportHeight = Math.max(0, bottomEdge - topEdge)
  const naturalWidth = Math.min(size.width, viewportWidth)
  const naturalHeight = Math.min(size.height, viewportHeight)
  const opposite: Record<TooltipPlacement, TooltipPlacement> = { top: 'bottom', bottom: 'top', left: 'right', right: 'left' }
  const candidates: TooltipPlacement[] = [preferred, opposite[preferred], ...(preferred === 'top' || preferred === 'bottom' ? ['right', 'left'] as const : ['bottom', 'top'] as const)]
  const space = {
    top: Math.max(0, anchor.top - gap - topEdge),
    bottom: Math.max(0, bottomEdge - anchor.bottom - gap),
    left: Math.max(0, anchor.left - gap - leftEdge),
    right: Math.max(0, rightEdge - anchor.right - gap),
  }
  const horizontal = (side: TooltipPlacement) => side === 'left' || side === 'right'
  const area = (side: TooltipPlacement) => horizontal(side)
    ? Math.min(naturalWidth, space[side]) * naturalHeight
    : naturalWidth * Math.min(naturalHeight, space[side])
  const placement = candidates.find(side => space[side] >= (horizontal(side) ? naturalWidth : naturalHeight))
    ?? candidates.reduce((best, side) => area(side) > area(best) ? side : best)
  const maxWidth = horizontal(placement) ? Math.min(viewportWidth, space[placement]) : viewportWidth
  const maxHeight = horizontal(placement) ? viewportHeight : Math.min(viewportHeight, space[placement])
  const width = Math.min(naturalWidth, maxWidth)
  const height = Math.min(naturalHeight, maxHeight)
  const positions = {
    top: { left: anchor.left + (anchor.width - width) / 2, top: anchor.top - gap - height },
    bottom: { left: anchor.left + (anchor.width - width) / 2, top: anchor.bottom + gap },
    left: { left: anchor.left - gap - width, top: anchor.top + (anchor.height - height) / 2 },
    right: { left: anchor.right + gap, top: anchor.top + (anchor.height - height) / 2 },
  }
  const clamp = (value: number, min: number, max: number) => Math.max(min, Math.min(value, Math.max(min, max)))
  const left = clamp(positions[placement].left, leftEdge, rightEdge - width)
  const top = clamp(positions[placement].top, topEdge, bottomEdge - height)
  return {
    left, top, placement, maxWidth, maxHeight,
    arrowX: clamp(anchor.left + anchor.width / 2 - left, 10, width - 10),
    arrowY: clamp(anchor.top + anchor.height / 2 - top, 10, height - 10),
  }
}

/**
 * 计算挂载到 body 的浮层位置，避免触发按钮靠近视口边缘时浮层被挤到屏幕外。
 */
export const getFloatingPanelPosition = (
  triggerRect: Pick<DOMRect, 'top' | 'right' | 'bottom'>,
  viewportWidth: number,
  viewportHeight: number,
  options: FloatingPanelOptions = {}
): FloatingPanelPosition => {
  const viewportPadding = options.viewportPadding ?? 16
  const gap = options.gap ?? 8
  const maxWidth = options.maxWidth ?? 320
  const maxHeightRatio = options.maxHeightRatio ?? 0.7
  const mobileBreakpoint = options.mobileBreakpoint ?? 768
  const minComfortableHeight = options.minComfortableHeight ?? 240

  const availableWidth = Math.max(0, viewportWidth - viewportPadding * 2)
  const width = Math.min(maxWidth, availableWidth)
  const left = viewportWidth < mobileBreakpoint
    ? viewportPadding
    : Math.max(
        viewportPadding,
        Math.min(triggerRect.right - width, viewportWidth - width - viewportPadding)
      )

  const preferredMaxHeight = Math.max(0, Math.floor(viewportHeight * maxHeightRatio))
  const spaceBelow = Math.max(0, viewportHeight - triggerRect.bottom - gap - viewportPadding)
  const spaceAbove = Math.max(0, triggerRect.top - gap - viewportPadding)
  const openAbove = spaceBelow < Math.min(minComfortableHeight, preferredMaxHeight) && spaceAbove > spaceBelow
  const maxHeight = Math.min(preferredMaxHeight, openAbove ? spaceAbove : spaceBelow)

  return {
    top: openAbove ? null : triggerRect.bottom + gap,
    bottom: openAbove ? viewportHeight - triggerRect.top + gap : null,
    left,
    width,
    maxHeight
  }
}
