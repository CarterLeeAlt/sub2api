import { onBeforeUnmount, ref, watch } from 'vue'
import { getUserBreakdown, type UserBreakdownParams } from '@/api/admin/dashboard'
import type { UserBreakdownItem } from '@/types'

export function useUserBreakdown(params: () => UserBreakdownParams, enabled: () => boolean) {
  const expandedKey = ref<string | null>(null)
  const breakdownItems = ref<UserBreakdownItem[]>([])
  const breakdownLoading = ref(false)
  const breakdownError = ref(false)
  let request = 0

  function reset() {
    request++
    expandedKey.value = null
    breakdownItems.value = []
    breakdownLoading.value = false
    breakdownError.value = false
  }

  async function toggleBreakdown(key: string, selection: UserBreakdownParams) {
    const collapse = expandedKey.value === key
    reset()
    if (collapse || !enabled()) return
    expandedKey.value = key
    breakdownLoading.value = true
    const current = request
    try {
      const result = await getUserBreakdown({ ...params(), ...selection })
      if (current === request) breakdownItems.value = result.users || []
    } catch {
      if (current === request) breakdownError.value = true
    } finally {
      if (current === request) breakdownLoading.value = false
    }
  }

  watch([params, enabled], reset, { deep: true, flush: 'sync' })
  onBeforeUnmount(reset)
  return { expandedKey, breakdownItems, breakdownLoading, breakdownError, toggleBreakdown }
}
