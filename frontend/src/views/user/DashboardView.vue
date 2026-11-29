<template>
  <AppLayout>
    <div class="space-y-6">
      <div v-if="loading && !stats" class="flex items-center justify-center py-12"><LoadingSpinner /></div>
      <div v-if="statsFailed" role="alert" class="flex flex-wrap items-center gap-3 text-sm">
        <span>{{ t(stats ? 'dashboard.statsRefreshFailed' : 'dashboard.statsLoadFailed') }}</span>
        <button type="button" class="btn btn-secondary" :disabled="loading" @click="loadStats">{{ t('common.refresh') }}</button>
      </div>
      <div v-if="quotasFailed" role="alert" class="flex flex-wrap items-center gap-3 text-sm">
        <span>{{ t(platformQuotas === null ? 'dashboard.quotasLoadFailed' : 'dashboard.quotasRefreshFailed') }}</span>
        <button type="button" class="btn btn-secondary" :disabled="loadingQuotas" @click="loadPlatformQuotas">{{ t('common.refresh') }}</button>
      </div>
      <UserDashboardStats v-if="stats" :stats="stats" :balance="user?.balance || 0" :is-simple="authStore.isSimpleMode" :platform-quotas="platformQuotas" />
      <UserDashboardCharts v-model:startDate="startDate" v-model:endDate="endDate" v-model:granularity="granularity" :loading="loadingCharts" :trend="chartSnapshot?.trend ?? []" :models="chartSnapshot?.models ?? []" :has-snapshot="chartSnapshot !== null" :snapshot-label="chartSnapshotLabel" :matches-query="chartMatchesQuery" :failed="chartsFailed" @dateRangeChange="loadCharts" @granularityChange="loadCharts" @refresh="refreshAll" />
      <div class="grid grid-cols-1 gap-6 lg:grid-cols-3">
        <div class="lg:col-span-2"><UserDashboardRecentUsage :data="recentUsage" :loading="loadingUsage" /></div>
        <div class="lg:col-span-1"><UserDashboardQuickActions /></div>
      </div>
    </div>
  </AppLayout>
</template>

<script setup lang="ts">
import { ref, computed, onMounted } from 'vue'; import { useAuthStore } from '@/stores/auth'; import { usageAPI, type UserDashboardStats as UserStatsType } from '@/api/usage'
import AppLayout from '@/components/layout/AppLayout.vue'; import LoadingSpinner from '@/components/common/LoadingSpinner.vue'
import UserDashboardStats from '@/components/user/dashboard/UserDashboardStats.vue'; import UserDashboardCharts from '@/components/user/dashboard/UserDashboardCharts.vue'
import UserDashboardRecentUsage from '@/components/user/dashboard/UserDashboardRecentUsage.vue'; import UserDashboardQuickActions from '@/components/user/dashboard/UserDashboardQuickActions.vue'
import type { UsageLog, TrendDataPoint, ModelStat, PlatformQuotaItem } from '@/types'
import { getMyPlatformQuotas } from '@/api/user'
import { useI18n } from 'vue-i18n'
import { formatDateLocalInput } from '@/utils/format'
import { usePageVisible } from '@/composables/usePageVisible'
import { useLatestRequest } from '@/composables/useLatestRequest'

const authStore = useAuthStore(); const user = computed(() => authStore.user)
const { t } = useI18n()
const statsFailed = ref(false)
const chartsFailed = ref(false)
const quotasFailed = ref(false)
const loadingQuotas = ref(false)
const stats = ref<UserStatsType | null>(null); const loading = ref(false); const loadingUsage = ref(false); const loadingCharts = ref(false)
const recentUsage = ref<UsageLog[]>([])
const platformQuotas = ref<PlatformQuotaItem[] | null>(null)
const chartSnapshot = ref<{ start_date: string, end_date: string, granularity: string, trend: TrendDataPoint[], models: ModelStat[] } | null>(null)

const startDate = ref(formatDateLocalInput(new Date(Date.now() - 6 * 86400000))); const endDate = ref(formatDateLocalInput(new Date())); const granularity = ref('day')
const chartMatchesQuery = computed(() => chartSnapshot.value !== null && chartSnapshot.value.start_date === startDate.value && chartSnapshot.value.end_date === endDate.value && chartSnapshot.value.granularity === granularity.value)
const chartSnapshotLabel = computed(() => chartSnapshot.value ? t('dashboard.chartSnapshot', { start: chartSnapshot.value.start_date, end: chartSnapshot.value.end_date, granularity: t(`dashboard.${chartSnapshot.value.granularity}`) }) : '')

const beginStatsRequest = useLatestRequest()
const loadStats = async () => {
  if (loading.value) return
  const current = beginStatsRequest()
  loading.value = true
  try {
    await authStore.refreshUser()
    if (!current()) return
    const data = await usageAPI.getDashboardStats()
    if (!current()) return
    stats.value = data
    statsFailed.value = false
  } catch (error) {
    if (!current()) return
    statsFailed.value = true
    console.error('Failed to load dashboard stats:', error)
  } finally {
    if (current()) loading.value = false
  }
}
const beginChartsRequest = useLatestRequest()
const loadCharts = async () => {
  const current = beginChartsRequest()
  loadingCharts.value = true
  const query = { start_date: startDate.value, end_date: endDate.value, granularity: granularity.value as 'day' | 'hour' }
  try {
    const [trend, models] = await Promise.all([
      usageAPI.getDashboardTrend(query),
      usageAPI.getDashboardModels({ start_date: query.start_date, end_date: query.end_date }),
    ])
    if (!current()) return
    chartSnapshot.value = { ...query, trend: trend.trend || [], models: models.models || [] }
    chartsFailed.value = false
  } catch (error) {
    if (!current()) return
    chartsFailed.value = true
    console.error('Failed to load charts:', error)
  } finally {
    if (current()) loadingCharts.value = false
  }
}
const beginRecentRequest = useLatestRequest()
const loadRecent = async () => {
  const current = beginRecentRequest()
  loadingUsage.value = true
  try {
    const res = await usageAPI.getByDateRange(startDate.value, endDate.value)
    if (current()) recentUsage.value = res.items.slice(0, 5)
  } catch (error) {
    if (current()) console.error('Failed to load recent usage:', error)
  } finally {
    if (current()) loadingUsage.value = false
  }
}
const beginQuotasRequest = useLatestRequest()
const loadPlatformQuotas = async () => {
  const current = beginQuotasRequest()
  loadingQuotas.value = true
  try {
    const data = await getMyPlatformQuotas()
    if (!current()) return
    platformQuotas.value = data.platform_quotas ?? []
    quotasFailed.value = false
  } catch (error) {
    if (!current()) return
    quotasFailed.value = true
    console.warn('Failed to load platform quotas:', error)
  } finally {
    if (current()) loadingQuotas.value = false
  }
}
const refreshAll = () => { loadStats(); loadCharts(); loadRecent(); loadPlatformQuotas() }

onMounted(() => { refreshAll() })
usePageVisible(refreshAll)
</script>
