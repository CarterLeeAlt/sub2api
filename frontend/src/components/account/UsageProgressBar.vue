<template>
  <div :title="officialDetails || undefined">
    <!-- Progress bar row -->
    <div data-test="progress-bar-row" class="flex items-center gap-1">
      <!-- Label badge (label-width: fixed = 定宽居中, auto = 限宽截断左对齐) -->
      <span :class="[labelSizeClass, labelClass]">
        {{ label }}
      </span>

      <!-- Progress bar container -->
      <div class="h-1.5 w-8 shrink-0 overflow-hidden rounded-full bg-gray-200 dark:bg-gray-700">
        <div
          :class="['h-full transition-all duration-300', barClass]"
          :style="{ width: barWidth }"
        ></div>
      </div>

      <!-- Codex-style remaining quota display -->
      <span v-if="displayRemaining" class="shrink-0 whitespace-nowrap text-[10px] font-medium">
        <span :class="textClass">{{ displayPercent }} left</span>
        <span v-if="shouldShowResetTime" class="text-gray-400"> / {{ formatResetTime }}</span>
      </span>

      <template v-else>
        <!-- Percentage -->
        <span :class="['w-[32px] shrink-0 text-right text-[10px] font-medium', textClass]">
          {{ displayPercent }}
        </span>

        <!-- Reset time -->
        <span v-if="shouldShowResetTime" class="shrink-0 text-[10px] text-gray-400">
          {{ formatResetTime }}
        </span>
      </template>
    </div>

    <!-- Window stats row (below progress bar; hidden when there are no requests) -->
    <div
      v-if="hasWindowStats"
      data-test="window-stats-row"
      class="mt-0.5 flex items-center"
    >
      <div class="flex items-center gap-1.5 text-[9px] text-gray-500 dark:text-gray-400">
        <span class="rounded bg-gray-100 px-1.5 py-0.5 dark:bg-gray-800">
          {{ formatRequests }} req
        </span>
        <span class="rounded bg-gray-100 px-1.5 py-0.5 dark:bg-gray-800">
          {{ formatTokens }}
        </span>
        <span class="rounded bg-gray-100 px-1.5 py-0.5 dark:bg-gray-800" :title="t('usage.accountBilled')">
          A ${{ formatAccountCost }}
        </span>
        <span
          v-if="windowStats?.user_cost != null"
          class="rounded bg-gray-100 px-1.5 py-0.5 dark:bg-gray-800"
          :title="t('usage.userBilled')"
        >
          U ${{ formatUserCost }}
        </span>
        <span
          v-if="displayedTotalCost != null"
          data-test="estimated-total-cost"
          :class="['rounded px-1.5 py-0.5 font-medium', estimatedTotalCostClass]"
          :title="officialDetails || t('admin.accounts.usageWindow.estimatedTotalCostTooltip')"
        >
          {{ t('admin.accounts.usageWindow.estimatedTotalCost', { cost: displayedTotalCost.toFixed(2) }) }}
        </span>
      </div>
    </div>
  </div>
</template>

<script setup lang="ts">
import { computed, onMounted, onUnmounted, ref, watch } from 'vue'
import { useIntervalFn } from '@vueuse/core'
import { useI18n } from 'vue-i18n'
import type { AccountUsageInfo, OpenAIQuotaEstimate, WindowStats } from '@/types'
import { formatCompactNumber, formatDateTime } from '@/utils/format'

const props = withDefaults(
  defineProps<{
    label: string
    utilization: number // Percentage (0-100+)
    utilizationUnknown?: boolean
    resetsAt?: string | null
    color: 'indigo' | 'emerald' | 'purple' | 'amber'
    windowStats?: WindowStats | null
    estimatedTotalCost?: number | null
    officialQuota?: OpenAIQuotaEstimate
    officialConsumption?: AccountUsageInfo['openai_consumption']
    showNowWhenIdle?: boolean
    remainingCapacity?: boolean
    displayRemaining?: boolean
    /** fixed: 定宽居中徽章（账号页纵向对齐）；auto: 限宽截断左对齐（监控页组合标签） */
    labelWidth?: 'fixed' | 'auto'
  }>(),
  { labelWidth: 'fixed' }
)

const { t } = useI18n()

const hasWindowStats = computed(() =>
  Boolean(props.windowStats && props.windowStats.requests > 0)
)

const displayedTotalCost = computed(() => {
  if (props.estimatedTotalCost == null) return null
  if (props.officialQuota) return props.officialQuota.total_usd ?? null
  return props.estimatedTotalCost
})

const estimatedTotalCostClass = computed(() => {
  if (props.officialQuota?.historical) {
    return 'bg-amber-50 text-amber-700 ring-1 ring-inset ring-amber-200/80 dark:bg-amber-900/30 dark:text-amber-300 dark:ring-amber-800/70'
  }
  return 'bg-sky-50 text-sky-700 ring-1 ring-inset ring-sky-200/80 dark:bg-sky-900/30 dark:text-sky-300 dark:ring-sky-800/70'
})

const officialDetails = computed(() => {
  const lines: string[] = []
  const quota = props.officialQuota
  if (quota) {
    if (quota.historical) lines.push(t('admin.accounts.usageWindow.officialCapacityHistorical'))
    if (quota.sample_from && quota.sample_to) {
      lines.push(`${formatDateTime(quota.sample_from)} — ${formatDateTime(quota.sample_to)}`)
    }
    lines.push(t('admin.accounts.usageWindow.officialWindowCost', { cost: quota.window_cost_usd.toFixed(4), count: quota.window_requests }))
    if (quota.total_usd != null) {
      lines.push(t('admin.accounts.usageWindow.officialCapacity', { cost: quota.total_usd.toFixed(2) }))
      if (quota.lower_usd != null && quota.upper_usd != null) {
        lines.push(t('admin.accounts.usageWindow.officialCapacityRange', { lower: quota.lower_usd.toFixed(2), upper: quota.upper_usd.toFixed(2) }))
      } else if (quota.lower_usd != null) {
        lines.push(t('admin.accounts.usageWindow.officialCapacityLowerBound', { lower: quota.lower_usd.toFixed(2) }))
      }
      lines.push(t('admin.accounts.usageWindow.officialCapacitySamples', { count: quota.samples, percent: quota.percent_delta.toFixed(1) }))
      lines.push(t('admin.accounts.usageWindow.officialCapacityCostDelta', { cost: quota.cost_delta_usd.toFixed(4) }))
      lines.push(t('admin.accounts.usageWindow.officialCapacityMeaning'))
    }
    if (quota.updated_at) lines.push(`${t('admin.accounts.usageWindow.quotaObservedAt')} ${formatDateTime(quota.updated_at)}`)
    if (quota.reason) lines.push(t(`admin.accounts.usageWindow.quotaEstimateReasons.${quota.reason}`))
    if (quota.incomplete_requests) lines.push(t('admin.accounts.usageWindow.officialConsumptionIncomplete', { count: quota.incomplete_requests }))
  }
  if (!quota && props.estimatedTotalCost != null) {
    lines.push(t('admin.accounts.usageWindow.estimatedTotalCostTooltip'))
  }
  const consumption = props.officialConsumption
  if (consumption?.error) {
    lines.push(t('admin.accounts.usageWindow.officialConsumptionUnavailable'))
  } else if (consumption) {
    if (!consumption.requests) {
      lines.push(t('admin.accounts.usageWindow.officialConsumptionEmpty'))
    } else {
      lines.push(`${t('admin.accounts.usageWindow.officialConsumption')} $${consumption.cost_usd.toFixed(4)}`)
      if (consumption.first_completed_at) lines.push(t('admin.accounts.usageWindow.officialConsumptionSince', { date: formatDateTime(consumption.first_completed_at) }))
      if (consumption.incomplete_requests) lines.push(t('admin.accounts.usageWindow.officialConsumptionIncomplete', { count: consumption.incomplete_requests }))
    }
  }
  return lines.join('\n')
})

// Reactive clock for countdown — only runs when a reset time is shown,
// to avoid creating many idle timers across large account lists.
const now = ref(new Date())
const { pause: pauseClock, resume: resumeClock } = useIntervalFn(
  () => {
    now.value = new Date()
  },
  60_000,
  { immediate: false },
)
if (props.resetsAt) resumeClock()
const refreshClockWhenVisible = () => {
  if (!document.hidden && props.resetsAt) now.value = new Date()
}
onMounted(() => document.addEventListener('visibilitychange', refreshClockWhenVisible))
onUnmounted(() => document.removeEventListener('visibilitychange', refreshClockWhenVisible))
watch(
  () => props.resetsAt,
  (val) => {
    if (val) {
      now.value = new Date()
      resumeClock()
    } else {
      pauseClock()
    }
  },
)

// Label background colors
const labelClass = computed(() => {
  const colors = {
    indigo: 'bg-indigo-100 text-indigo-700 dark:bg-indigo-900/40 dark:text-indigo-300',
    emerald: 'bg-emerald-100 text-emerald-700 dark:bg-emerald-900/40 dark:text-emerald-300',
    purple: 'bg-purple-100 text-purple-700 dark:bg-purple-900/40 dark:text-purple-300',
    amber: 'bg-amber-100 text-amber-700 dark:bg-amber-900/40 dark:text-amber-300'
  }
  return colors[props.color]
})

const displayedUtilization = computed(() => {
  const utilization = Math.min(Math.max(props.utilization, 0), 100)
  return props.displayRemaining ? 100 - utilization : utilization
})

const usesRemainingSemantics = computed(() => {
  return Boolean(props.remainingCapacity || props.displayRemaining)
})

// Label badge width mode: fixed 定宽保证账号页纵向对齐；auto 限宽截断适配
// 监控页「Pro/7 天」类组合标签。百分比列在两种模式下保持不变。
const labelSizeClass = computed(() =>
  props.labelWidth === 'auto'
    ? 'max-w-[72px] shrink-0 truncate rounded px-1 text-left text-[10px] font-medium'
    : 'w-[32px] shrink-0 rounded px-1 text-center text-[10px] font-medium'
)

// Progress bar color based on the displayed utilization
const barClass = computed(() => {
  if (props.displayRemaining) {
    if (displayedUtilization.value <= 10) {
      return 'bg-red-500'
    } else if (displayedUtilization.value <= 20) {
      return 'bg-amber-500'
    }
    return 'bg-green-500'
  }
  if (usesRemainingSemantics.value) {
    if (displayedUtilization.value <= 20) {
      return 'bg-red-500'
    } else if (displayedUtilization.value <= 50) {
      return 'bg-amber-500'
    }
    return 'bg-green-500'
  }
  if (props.utilization >= 90) {
    return 'bg-red-500'
  } else if (props.utilization >= 75) {
    return 'bg-amber-500'
  } else {
    return 'bg-green-500'
  }
})

// Text color based on the displayed utilization
const textClass = computed(() => {
  if (props.displayRemaining) {
    if (displayedUtilization.value <= 10) {
      return 'text-red-600 dark:text-red-400'
    } else if (displayedUtilization.value <= 20) {
      return 'text-amber-600 dark:text-amber-400'
    }
    return 'text-gray-600 dark:text-gray-400'
  }
  if (usesRemainingSemantics.value) {
    if (displayedUtilization.value <= 20) {
      return 'text-red-600 dark:text-red-400'
    } else if (displayedUtilization.value <= 50) {
      return 'text-amber-600 dark:text-amber-400'
    }
    return 'text-gray-600 dark:text-gray-400'
  }
  if (props.utilization >= 90) {
    return 'text-red-600 dark:text-red-400'
  } else if (props.utilization >= 75) {
    return 'text-amber-600 dark:text-amber-400'
  } else {
    return 'text-gray-600 dark:text-gray-400'
  }
})

// Bar width (capped at 100%)
const barWidth = computed(() => {
  if (props.utilizationUnknown) return '0%'
  return `${displayedUtilization.value}%`
})

// Display percentage (cap at 999% for readability)
const displayPercent = computed(() => {
  if (props.utilizationUnknown) return '—'
  const percent = Math.round(
    usesRemainingSemantics.value
      ? displayedUtilization.value
      : props.utilization
  )
  return percent > 999 ? '>999%' : `${percent}%`
})

const shouldShowResetTime = computed(() => {
  if (props.utilizationUnknown) return false
  if (props.resetsAt) return true
  return Boolean(props.showNowWhenIdle && props.utilization <= 0)
})

// Format reset time
const formatResetTime = computed(() => {
  if (!props.resetsAt) {
    // Idle rolling window without a known reset time: treat as immediately available.
    return props.showNowWhenIdle && props.utilization <= 0 ? t('usage.resetNow') : '-'
  }

  const date = new Date(props.resetsAt)
  const diffMs = date.getTime() - now.value.getTime()

  // resetsAt 已过期：utilization>0 说明后端窗口数据还没刷新（active poll 没回写），
  // 显示「待刷新」以区别于真正可用的「现在」。
  if (diffMs <= 0) {
    return props.utilization > 0 ? t('usage.resetPending') : t('usage.resetNow')
  }

  const diffHours = Math.floor(diffMs / (1000 * 60 * 60))
  const diffMins = Math.floor((diffMs % (1000 * 60 * 60)) / (1000 * 60))

  if (diffHours >= 24) {
    const days = Math.floor(diffHours / 24)
    return `${days}d ${diffHours % 24}h`
  } else if (diffHours > 0) {
    return `${diffHours}h ${diffMins}m`
  } else {
    return `${diffMins}m`
  }
})

// Window stats formatters
const formatRequests = computed(() => {
  if (!props.windowStats) return ''
  return formatCompactNumber(props.windowStats.requests, { allowBillions: false })
})

const formatTokens = computed(() => {
  if (!props.windowStats) return ''
  return formatCompactNumber(props.windowStats.tokens)
})

const formatAccountCost = computed(() => {
  if (!props.windowStats) return '0.00'
  return props.windowStats.cost.toFixed(2)
})

const formatUserCost = computed(() => {
  if (!props.windowStats || props.windowStats.user_cost == null) return '0.00'
  return props.windowStats.user_cost.toFixed(2)
})

</script>
