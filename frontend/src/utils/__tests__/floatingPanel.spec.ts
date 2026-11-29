import { describe, expect, it } from 'vitest'
import { getFloatingPanelPosition, getTooltipPosition, type TooltipPlacement } from '@/utils/floatingPanel'

describe('getFloatingPanelPosition', () => {
  it('移动端使用视口安全边距，不再从靠左按钮向屏幕外展开', () => {
    const position = getFloatingPanelPosition(
      { top: 160, right: 148, bottom: 200 },
      393,
      844
    )

    expect(position).toMatchObject({
      top: 208,
      bottom: null,
      left: 16,
      width: 320
    })
    expect(position.left + position.width).toBeLessThanOrEqual(393 - 16)
  })

  it('桌面端与按钮右侧对齐', () => {
    const position = getFloatingPanelPosition(
      { top: 100, right: 1000, bottom: 140 },
      1280,
      900
    )

    expect(position.left).toBe(680)
    expect(position.width).toBe(320)
  })

  it('按钮下方空间不足时改为向上展开', () => {
    const position = getFloatingPanelPosition(
      { top: 700, right: 1000, bottom: 740 },
      1280,
      800
    )

    expect(position.top).toBeNull()
    expect(position.bottom).toBe(108)
    expect(position.maxHeight).toBe(560)
  })
})

describe('getTooltipPosition', () => {
  it('将截图中的右边缘费用明细翻转到图标左侧', () => {
    const pos = getTooltipPosition(new DOMRect(1241, 241, 16, 16), { width: 214, height: 270 }, { width: 1280, height: 720 }, 'right')
    expect(pos.placement).toBe('left')
    expect(pos.left + 214).toBeLessThanOrEqual(1241 - 8)
  })

  it.each([320, 390, 768, 1280])('所有方向和角落都限制在 %ipx 视口内', width => {
    for (const height of [180, 720]) {
      for (const x of [0, width / 2, width - 16]) {
        for (const y of [0, height / 2, height - 16]) {
          for (const placement of ['top', 'bottom', 'left', 'right'] as TooltipPlacement[]) {
            for (const size of [{ width: 214, height: 270 }, { width: 900, height: 1600 }]) {
              const pos = getTooltipPosition(new DOMRect(x, y, 16, 16), size, { width, height }, placement)
              expect(pos.left).toBeGreaterThanOrEqual(8)
              expect(pos.top).toBeGreaterThanOrEqual(8)
              expect(pos.left + Math.min(size.width, pos.maxWidth)).toBeLessThanOrEqual(width - 8)
              expect(pos.top + Math.min(size.height, pos.maxHeight)).toBeLessThanOrEqual(height - 8)
            }
          }
        }
      }
    }
  })

  it('使用缩放后的可视窗口偏移，并保持箭头指向触发点', () => {
    const pos = getTooltipPosition(new DOMRect(200, 300, 16, 16), { width: 180, height: 80 }, { width: 320, height: 480, left: 100, top: 150 })
    expect(pos.left).toBeGreaterThanOrEqual(108)
    expect(pos.top).toBeGreaterThanOrEqual(158)
    expect(pos.left + pos.arrowX).toBe(208)
  })

  it('超高内容约束到触发图标一侧，滚动区域不会覆盖图标', () => {
    const anchor = new DOMRect(140, 180, 160, 24)
    const pos = getTooltipPosition(anchor, { width: 304, height: 1500 }, { width: 320, height: 720 }, 'bottom')
    expect(pos.placement).toBe('bottom')
    expect(pos.top).toBe(212)
    expect(pos.maxHeight).toBe(500)
  })
})
