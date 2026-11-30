import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { enableAutoUnmount, flushPromises, mount } from '@vue/test-utils'
import SetupWizardView from '../SetupWizardView.vue'

const api = vi.hoisted(() => ({ testDatabase: vi.fn(), testRedis: vi.fn(), install: vi.fn() }))
vi.mock('@/api/setup', () => api)
vi.mock('@/api/client', () => ({ buildGatewayUrl: (path: string) => path }))
vi.mock('vue-i18n', () => ({ useI18n: () => ({ t: (key: string) => key }) }))
enableAutoUnmount(afterEach)

beforeEach(() => {
  vi.resetAllMocks()
  api.testDatabase.mockResolvedValue({})
  api.testRedis.mockResolvedValue({})
})

function openSetup() {
  return mount(SetupWizardView, { global: { stubs: { Select: true, Toggle: true, Icon: true } } })
}

describe('setup connection test state', () => {
  it('shows Redis TLS only on the Redis step and invalidates a successful database test after edits', async () => {
    const wrapper = openSetup()
    expect(wrapper.text()).not.toContain('setup.redis.enableTls')
    await wrapper.get('button.btn-secondary.w-full').trigger('click')
    await flushPromises()
    expect(wrapper.get('button.btn-primary').attributes('disabled')).toBeUndefined()
    await wrapper.get('input[placeholder="localhost"]').setValue('other-host')
    expect(wrapper.get('button.btn-primary').attributes('disabled')).toBeDefined()
    expect(wrapper.get('button.btn-secondary.w-full').text()).toBe('setup.status.testConnection')
    await wrapper.get('button.btn-secondary.w-full').trigger('click')
    await flushPromises()
    await wrapper.get('button.btn-primary').trigger('click')
    expect(wrapper.text()).toContain('setup.redis.enableTls')
  })

  it.each(['database', 'redis'] as const)('ignores an old successful %s response after its settings change', async (kind) => {
    const wrapper = openSetup()
    if (kind === 'redis') {
      await wrapper.get('button.btn-secondary.w-full').trigger('click')
      await flushPromises()
      await wrapper.get('button.btn-primary').trigger('click')
    }
    const testConnection = kind === 'database' ? api.testDatabase : api.testRedis
    let resolveTest!: (value: unknown) => void
    testConnection.mockReturnValueOnce(new Promise(resolve => { resolveTest = resolve }))
    await wrapper.get('button.btn-secondary.w-full').trigger('click')
    await wrapper.get('input[placeholder="localhost"]').setValue('new-host')
    resolveTest({})
    await flushPromises()
    expect(wrapper.get('button.btn-primary').attributes('disabled')).toBeDefined()
    expect(wrapper.get('button.btn-secondary.w-full').text()).toBe('setup.status.testConnection')
    await wrapper.get('button.btn-secondary.w-full').trigger('click')
    await flushPromises()
    expect(wrapper.get('button.btn-primary').attributes('disabled')).toBeUndefined()
    expect(testConnection).toHaveBeenLastCalledWith(expect.objectContaining({ host: 'new-host' }))
  })
})
