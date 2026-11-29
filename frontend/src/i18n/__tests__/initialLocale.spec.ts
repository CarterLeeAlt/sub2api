import { afterEach, describe, expect, it, vi } from 'vitest'

describe('Chinese interface initialization', () => {
  afterEach(() => {
    localStorage.clear()
    vi.restoreAllMocks()
  })

  it.each([null, 'en', 'zh', 'invalid'])(
    'uses Chinese messages and request language with saved preference %s',
    async (saved) => {
      vi.resetModules()
      localStorage.clear()
      if (saved) localStorage.setItem('sub2api_locale', saved)
      vi.spyOn(navigator, 'language', 'get').mockReturnValue('en-US')

      const { i18n, initI18n, getLocale, availableLocales } = await import('../index')
      expect(getLocale()).toBe('zh')
      await initI18n()

      expect(i18n.global.locale.value).toBe('zh')
      expect(i18n.global.fallbackLocale.value).toBe('zh')
      expect(i18n.global.t('common.cancel')).toBe('取消')
      expect(i18n.global.availableLocales).toEqual(['zh'])
      expect(availableLocales.map(({ code }) => code)).toEqual(['zh'])
      expect(document.documentElement.lang).toBe('zh-CN')
    }
  )
})
