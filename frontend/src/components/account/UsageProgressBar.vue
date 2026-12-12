<template>
  <div :title="officialDetails || undefined">
    <!-- Progress bar row -->
    <div data-test="progress-bar-row" class="flex items-center gap-1">
      <!-- Label badge -->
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
      <span v-if="displayRemaining" class="shrink-0 whitespace-nowrap text-[11px] leading-4 tabular-nums font-medium">
        <span :class="textClass">{{ displayPercent }} left</span>
        <span v-if="shouldShowResetTime" class="text-gray-400"> / {{ formatResetTime }}</span>
      </span>

      <template v-else>
        <!-- Percentage -->
        <span :class="['shrink-0 text-right text-[11px] leading-4 tabular-nums font-medium', precisePercent ? 'min-w-[32px]' : 'w-[32px]', textClass]">
          {{ displayPercent }}
        </span>

        <!-- Reset time -->
        <span v-if="shouldShowResetTime" class="shrink-0 text-[11px] leading-4 tabular-nums text-gray-400">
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
      <div class="flex flex-wrap items-center gap-1 text-[11px] leading-4 text-gray-500 dark:text-gray-400">
        <span class="whitespace-nowrap rounded bg-gray-100 px-1.5 py-0.5 dark:bg-gray-800">
          {{ formatRequests }} req
        </span>
        <span class="whitespace-nowrap rounded bg-gray-100 px-1.5 py-0.5 dark:bg-gray-800">
          {{ formatTokens }}
        </span>
        <span class="whitespace-nowrap rounded bg-gray-100 px-1.5 py-0.5 dark:bg-gray-800" :title="t('usage.accountBilled')">
          A ${{ formatAccountCost }}
        </span>
        <span
          v-if="windowStats?.user_cost != null"
          class="whitespace-nowrap rounded bg-gray-100 px-1.5 py-0.5 dark:bg-gray-800"
          :title="t('usage.userBilled')"
        >
          U ${{ formatUserCost }}
        </span>
        <span
          v-if="displayedTotalCost != null"
          data-test="estimated-total-cost"
          class="whitespace-nowrap rounded bg-slate-100 px-1.5 py-0.5 text-slate-700 ring-1 ring-inset ring-slate-200/90 dark:bg-slate-800 dark:text-slate-200 dark:ring-slate-700"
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
import { useI18n } from 'vue-i18n'
import type { OpenAIQuotaEstimate, WindowStats } from '@/types'
import { formatCompactNumber } from '@/utils/format'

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
    showNowWhenIdle?: boolean
    remainingCapacity?: boolean
    displayRemaining?: boolean
    /** fixed: 最小宽度居中徽章；auto: 限宽截断左对齐（监控页组合标签） */
    labelWidth?: 'fixed' | 'auto'
    precisePercent?: boolean
  }>(),
  { labelWidth: 'fixed' }
)

const { t } = useI18n()

const hasWindowStats = computed(() =>
  Boolean(props.windowStats && props.windowStats.requests > 0)
)

const now = ref(new Date())
const resetTime = computed(() => props.resetsAt ? new Date(props.resetsAt).getTime() : NaN)
const isWindowExpired = computed(() => resetTime.value <= now.value.getTime())
let clockTimer: ReturnType<typeof setTimeout> | undefined

function refreshClock() {
  clearTimeout(clockTimer)
  now.value = new Date()
  const remaining = resetTime.value - now.value.getTime()
  if (remaining > 0) {
    // Keep the minute countdown and update official estimates at the reset instant.
    const delay = props.officialQuota ? Math.min(60_000, remaining) : 60_000
    clockTimer = setTimeout(refreshClock, delay)
  }
}

function refreshClockWhenVisible() {
  if (!document.hidden && props.resetsAt) refreshClock()
}

onMounted(() => {
  refreshClock()
  document.addEventListener('visibilitychange', refreshClockWhenVisible)
})
onUnmounted(() => {
  clearTimeout(clockTimer)
  document.removeEventListener('visibilitychange', refreshClockWhenVisible)
})
watch([resetTime, () => Boolean(props.officialQuota)], refreshClock)

const officialWindowExpired = computed(() =>
  isWindowExpired.value || props.officialQuota?.reason === 'window_expired'
)

const displayedTotalCost = computed(() => {
  if (props.estimatedTotalCost == null) return null
  if (props.officialQuota) return officialWindowExpired.value ? null : props.officialQuota.total_usd ?? null
  return props.estimatedTotalCost
})

function formatQuotaUsd(cost: number) {
  return cost.toFixed(cost > 0 && cost < 0.01 ? 4 : 2)
}

const officialDetails = computed(() => {
  const quota = props.officialQuota
  if (!quota) {
    return props.estimatedTotalCost != null ? t('admin.accounts.usageWindow.estimatedTotalCostTooltip') : ''
  }
  if (officialWindowExpired.value) {
    return t('admin.accounts.usageWindow.quotaEstimateReasons.window_expired')
  }

  const lines: string[] = []
  const hasEstimate = quota.total_usd != null
  if (quota.total_usd != null) {
    const cost = quota.total_usd.toFixed(2)
    lines.push(quota.lower_usd != null && quota.upper_usd != null
      ? t('admin.accounts.usageWindow.officialCapacityWithRange', {
        cost, lower: quota.lower_usd.toFixed(2), upper: quota.upper_usd.toFixed(2)
      })
      : t('admin.accounts.usageWindow.officialCapacity', { cost }))
  }
  if (hasEstimate || quota.window_requests > 0) {
    lines.push(t('admin.accounts.usageWindow.officialWindowCost', {
      cost: formatQuotaUsd(quota.window_cost_usd), count: quota.window_requests
    }))
  }

  const notes: string[] = []
  if (hasEstimate && quota.reason === 'observation_stale') {
    notes.push(t('admin.accounts.usageWindow.officialCapacityStale'))
  } else if (hasEstimate && quota.reason === 'boundary_overlap') {
    notes.push(t('admin.accounts.usageWindow.officialCapacityBoundaryOverlap'))
  } else if (hasEstimate && quota.reason === 'pending_usage') {
    notes.push(t('admin.accounts.usageWindow.officialCapacityPending'))
  } else if (quota.reason) {
    notes.push(t(`admin.accounts.usageWindow.quotaEstimateReasons.${quota.reason}`))
  }
  if (quota.incomplete_requests > 0) {
    notes.push(t('admin.accounts.usageWindow.officialWindowIncomplete', { count: quota.incomplete_requests }))
  }
  // An estimate leaves one line for status notices and pricing gaps.
  return (hasEstimate && notes.length ? [...lines, notes.join(' · ')] : [...lines, ...notes]).join('\n')
})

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

// Keep short labels aligned, but let longer labels reserve space before the bar.
const labelSizeClass = computed(() =>
  props.labelWidth === 'auto'
    ? 'max-w-[72px] shrink-0 truncate rounded px-1 text-left text-[11px] leading-4 font-medium'
    : 'min-w-[32px] shrink-0 whitespace-nowrap rounded px-1 text-center text-[11px] leading-4 font-medium'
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
  if (props.precisePercent && props.utilization > 0 && props.utilization < 100) {
    return props.utilization < 0.01 ? '<0.01%' : `${props.utilization.toFixed(2)}%`
  }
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

  const diffMs = resetTime.value - now.value.getTime()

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
