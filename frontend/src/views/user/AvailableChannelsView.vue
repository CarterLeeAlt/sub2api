<template>
  <AppLayout>
    <TablePageLayout>
      <template #filters>
        <div class="flex flex-col justify-between gap-4 lg:flex-row lg:items-start">
          <div class="flex flex-1 flex-wrap items-center gap-3">
            <div class="relative w-full sm:w-80">
              <Icon
                name="search"
                size="md"
                class="absolute left-3 top-1/2 -translate-y-1/2 text-gray-400 dark:text-gray-500"
              />
              <input
                v-model="searchQuery"
                type="text"
                :placeholder="t('availableChannels.searchPlaceholder')"
                class="input pl-10"
              />
            </div>
          </div>

          <div class="flex w-full flex-shrink-0 flex-wrap items-center justify-end gap-3 lg:w-auto">
            <button
              @click="refreshAll"
              :disabled="loading"
              class="btn btn-secondary"
              :title="t('common.refresh', 'Refresh')"
            >
              <Icon name="refresh" size="md" :class="loading ? 'animate-spin' : ''" />
            </button>
          </div>
        </div>
        <p v-if="channelsFailed" role="alert" class="mt-3 text-sm text-amber-700 dark:text-amber-400">{{ t(channels === null ? 'availableChannels.loadFailed' : 'availableChannels.refreshFailed') }}</p>
        <p v-if="ratesFailed" role="alert" class="mt-3 text-sm text-amber-700 dark:text-amber-400">{{ t(userGroupRates === null ? 'availableChannels.ratesLoadFailed' : 'availableChannels.ratesRefreshFailed') }}</p>
      </template>

      <template #table>
        <AvailableChannelsTable
          :columns="columnLabels"
          :rows="filteredChannels"
          :loading="loadingChannels && channels === null"
          :user-group-rates="userGroupRates"
          pricing-key-prefix="availableChannels.pricing"
          :no-pricing-label="t('availableChannels.noPricing')"
          :no-models-label="t('availableChannels.noModels')"
          :empty-label="t(channelsFailed && channels === null ? 'availableChannels.loadFailed' : 'availableChannels.empty')"
        />
      </template>
    </TablePageLayout>
  </AppLayout>
</template>

<script setup lang="ts">
import { computed, onMounted, ref } from 'vue'
import { useLatestRequest } from '@/composables/useLatestRequest'
import { usePageVisible } from '@/composables/usePageVisible'
import { useI18n } from 'vue-i18n'
import AppLayout from '@/components/layout/AppLayout.vue'
import TablePageLayout from '@/components/layout/TablePageLayout.vue'
import Icon from '@/components/icons/Icon.vue'
import AvailableChannelsTable from '@/components/channels/AvailableChannelsTable.vue'
import userChannelsAPI, { type UserAvailableChannel } from '@/api/channels'
import userGroupsAPI from '@/api/groups'

const { t } = useI18n()

const channels = ref<UserAvailableChannel[] | null>(null)
const userGroupRates = ref<Record<number, number> | null>(null)
const loadingChannels = ref(false)
const loadingRates = ref(false)
const loading = computed(() => loadingChannels.value || loadingRates.value)
const channelsFailed = ref(false)
const ratesFailed = ref(false)
const searchQuery = ref('')

const columnLabels = computed(() => ({
  name: t('availableChannels.columns.name'),
  description: t('availableChannels.columns.description'),
  platform: t('availableChannels.columns.platform'),
  groups: t('availableChannels.columns.groups'),
  supportedModels: t('availableChannels.columns.supportedModels'),
}))

/**
 * 搜索过滤：
 * - 命中渠道名/描述 → 整个渠道（所有 platforms）都保留
 * - 否则按 platform/group/model 维度在 sections 里过滤，保留有匹配的 section
 * - 所有 sections 都不匹配时，渠道本身被过滤掉
 */
const filteredChannels = computed(() => {
  const q = searchQuery.value.trim().toLowerCase()
  if (!q) return channels.value ?? []
  return (channels.value ?? [])
    .map((ch) => {
      const nameHit = ch.name.toLowerCase().includes(q)
      const descHit = (ch.description || '').toLowerCase().includes(q)
      if (nameHit || descHit) return ch
      const matchingSections = ch.platforms.filter(
        (p) =>
          p.platform.toLowerCase().includes(q) ||
          p.groups.some((g) => g.name.toLowerCase().includes(q)) ||
          p.supported_models.some((m) => m.name.toLowerCase().includes(q)),
      )
      if (matchingSections.length === 0) return null
      return { ...ch, platforms: matchingSections }
    })
    .filter((ch): ch is UserAvailableChannel => ch !== null)
})

const beginChannelsRequest = useLatestRequest()
async function loadChannels() {
  const current = beginChannelsRequest()
  loadingChannels.value = true
  try {
    const list = await userChannelsAPI.getAvailable()
    if (!current()) return
    channels.value = list
    channelsFailed.value = false
  } catch (err: unknown) {
    if (!current()) return
    channelsFailed.value = true
    console.error('Failed to load available channels:', err)
  } finally {
    if (current()) loadingChannels.value = false
  }
}

const beginRatesRequest = useLatestRequest()
async function loadRates() {
  const current = beginRatesRequest()
  loadingRates.value = true
  try {
    const rates = await userGroupsAPI.getUserGroupRates()
    if (!current()) return
    userGroupRates.value = rates
    ratesFailed.value = false
  } catch (err: unknown) {
    if (!current()) return
    ratesFailed.value = true
    console.error('Failed to load user group rates:', err)
  } finally {
    if (current()) loadingRates.value = false
  }
}

const refreshAll = () => { void loadChannels(); void loadRates() }
onMounted(refreshAll)
usePageVisible(refreshAll)
</script>
