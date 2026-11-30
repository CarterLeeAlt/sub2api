import { afterEach, describe, expect, it, vi } from 'vitest'
import { enableAutoUnmount, mount } from '@vue/test-utils'
import Pagination from '../Pagination.vue'

vi.mock('vue-i18n', () => ({ useI18n: () => ({ t: (key: string) => key }) }))
enableAutoUnmount(afterEach)

function mountPagination() {
  return mount(Pagination, {
    props: { total: 200, page: 1, pageSize: 20, showJump: true, showPageSizeSelector: false },
    global: { stubs: { Icon: true } }
  })
}

describe('pagination jump input', () => {
  it.each(['click', 'enter'])('jumps to the entered numeric page using %s', async (action) => {
    const wrapper = mountPagination()
    const input = wrapper.get('input[type="number"]')
    await input.setValue('3')
    if (action === 'click') await wrapper.get('.btn').trigger('click')
    else await input.trigger('keydown', { key: 'Enter' })
    expect(wrapper.emitted('update:page')).toEqual([[3]])
    expect((input.element as HTMLInputElement).value).toBe('')
  })

  it('clamps an entered page to the last page', async () => {
    const wrapper = mountPagination()
    await wrapper.get('input').setValue('99')
    await wrapper.get('.btn').trigger('click')
    expect(wrapper.emitted('update:page')).toEqual([[10]])
  })

  it('ignores an empty jump input', async () => {
    const wrapper = mountPagination()
    await wrapper.get('.btn').trigger('click')
    expect(wrapper.emitted('update:page')).toBeUndefined()
  })

  it('disables both directions for an empty result and keeps one valid page', () => {
    const wrapper = mount(Pagination, { props: { total: 0, page: 1, pageSize: 20, showPageSizeSelector: false } })
    const buttons = wrapper.findAll('button')
    expect(buttons.filter(button => (button.element as HTMLButtonElement).disabled)).toHaveLength(4)
    expect(wrapper.get('[aria-current="page"]').text()).toBe('1')
  })

  it('does not submit its surrounding form when navigating or confirming a jump', async () => {
    const submit = vi.fn((event: Event) => event.preventDefault())
    const form = document.createElement('form')
    form.addEventListener('submit', submit)
    document.body.append(form)
    const wrapper = mount(Pagination, {
      attachTo: form,
      props: { total: 200, page: 1, pageSize: 20, showJump: true, showPageSizeSelector: false },
    })
    for (const button of wrapper.findAll('button')) (button.element as HTMLButtonElement).click()
    await wrapper.get('input').setValue('3')
    const event = new KeyboardEvent('keydown', { key: 'Enter', bubbles: true, cancelable: true })
    wrapper.get('input').element.dispatchEvent(event)
    expect(event.defaultPrevented).toBe(true)
    expect(submit).not.toHaveBeenCalled()
    wrapper.unmount()
    form.remove()
  })
})
