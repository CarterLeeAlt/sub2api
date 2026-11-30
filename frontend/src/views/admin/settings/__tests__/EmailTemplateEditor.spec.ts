import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { enableAutoUnmount, flushPromises, mount } from '@vue/test-utils'
import EmailTemplateEditor from '../EmailTemplateEditor.vue'

const mocks = vi.hoisted(() => ({
  getEmailTemplates: vi.fn(), getEmailTemplate: vi.fn(), updateEmailTemplate: vi.fn(),
  restoreOfficialEmailTemplate: vi.fn(), previewEmailTemplate: vi.fn(), showError: vi.fn(), showSuccess: vi.fn(),
}))
vi.mock('@/api', () => ({ adminAPI: { settings: mocks } }))
vi.mock('@/stores', () => ({ useAppStore: () => mocks }))
vi.mock('vue-i18n', () => ({ useI18n: () => ({ t: (key: string) => key }) }))
enableAutoUnmount(afterEach)
const template = { subject: 'Current subject', html: '<p>Current content</p>', is_custom: true, placeholders: [] }

beforeEach(() => {
  vi.clearAllMocks()
  mocks.getEmailTemplates.mockResolvedValue({ events: [{ value: 'verification_code', label: 'Verification' }, { value: 'reset_password', label: 'Reset' }], locales: ['zh', 'en'] })
  mocks.getEmailTemplate.mockResolvedValue(template)
  mocks.previewEmailTemplate.mockImplementation(async payload => payload)
})

describe('email template editing state', () => {
  it('locks selectors, edits, restore and save until an update completes', async () => {
    let finish!: (value: unknown) => void
    mocks.updateEmailTemplate.mockImplementationOnce(() => new Promise(resolve => { finish = resolve }))
    const w = mount(EmailTemplateEditor)
    await flushPromises()
    const save = w.findAll('button').find(button => button.text() === 'admin.settings.emailTemplates.save')!
    await save.trigger('click')
    await save.trigger('click')
    expect(mocks.updateEmailTemplate).toHaveBeenCalledOnce()
    for (const control of w.findAll('select, input, textarea')) expect(control.attributes('disabled')).toBeDefined()
    const restore = w.findAll('button').find(button => button.text() === 'admin.settings.emailTemplates.restoreOfficial')!
    expect(restore.attributes('disabled')).toBeDefined()
    finish(template)
    await flushPromises()
    expect(w.get('#email-template-event').attributes('disabled')).toBeUndefined()
  })

  it('does not show the prior content under a newly selected template when loading fails', async () => {
    const w = mount(EmailTemplateEditor)
    await flushPromises()
    mocks.getEmailTemplate.mockRejectedValueOnce(new Error('load failed'))
    await w.get('#email-template-event').setValue('reset_password')
    await flushPromises()
    expect((w.get('#email-template-subject').element as HTMLInputElement).value).toBe('')
    expect((w.get('#email-template-html').element as HTMLTextAreaElement).value).toBe('')
    expect(w.findAll('button').find(button => button.text() === 'admin.settings.emailTemplates.save')!.attributes('disabled')).toBeDefined()
    expect(mocks.showError).toHaveBeenCalledOnce()
  })

  it('ignores a previous preview that arrives after another template has loaded', async () => {
    const w = mount(EmailTemplateEditor)
    await flushPromises()
    let finishPreview!: (value: unknown) => void
    mocks.previewEmailTemplate.mockImplementationOnce(() => new Promise(resolve => { finishPreview = resolve }))
    await w.findAll('button').find(button => button.text() === 'admin.settings.emailTemplates.preview')!.trigger('click')
    await w.get('#email-template-event').setValue('reset_password')
    await flushPromises()
    finishPreview({ subject: 'Obsolete preview', html: '<p>Obsolete preview</p>' })
    await flushPromises()
    expect(w.text()).not.toContain('Obsolete preview')
  })
})
