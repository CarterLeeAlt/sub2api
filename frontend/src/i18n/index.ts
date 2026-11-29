import { createI18n } from 'vue-i18n'

const DEFAULT_LOCALE = 'zh'

export const i18n = createI18n({
  legacy: false,
  locale: DEFAULT_LOCALE,
  fallbackLocale: DEFAULT_LOCALE,
  messages: {},
  // 禁用 HTML 消息警告 - 引导步骤使用富文本内容（driver.js 支持 HTML）
  // 这些内容是内部定义的，不存在 XSS 风险
  warnHtmlMessage: false
})

export async function initI18n(): Promise<void> {
  const { default: messages } = await import('./locales/zh')
  i18n.global.setLocaleMessage(DEFAULT_LOCALE, messages)
  i18n.global.locale.value = DEFAULT_LOCALE
  document.documentElement.setAttribute('lang', 'zh-CN')
}

export function getLocale(): 'zh' {
  return DEFAULT_LOCALE
}

export const availableLocales = [
  { code: 'zh', name: '中文', flag: '🇨🇳' }
] as const

export default i18n
