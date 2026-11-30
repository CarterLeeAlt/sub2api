<template>
  <section class="space-y-5" :aria-label="t('admin.channels.platformPricing.title')" :aria-busy="busy">
    <div class="card p-5 sm:p-6">
      <div class="flex flex-wrap items-start justify-between gap-4">
        <div class="space-y-2">
          <div class="flex flex-wrap items-center gap-3">
            <h2 class="text-lg font-semibold text-gray-900 dark:text-white">OpenAI</h2>
            <span class="rounded-full bg-primary-50 px-2.5 py-1 text-xs text-primary-700 dark:bg-primary-900/30 dark:text-primary-300">{{ t('admin.channels.platformPricing.officialFirst') }}</span>
          </div>
          <p class="max-w-2xl text-sm text-gray-500 dark:text-gray-400">{{ t('admin.channels.platformPricing.description') }}</p>
          <p class="max-w-2xl text-xs leading-relaxed text-gray-500 dark:text-gray-400">{{ t('admin.channels.platformPricing.billingDetails') }}</p>
        </div>
        <button type="button" class="btn btn-secondary" :disabled="busy || catalog?.status === 'updating'" @click="load(true)">
          <Icon name="refresh" size="sm" :class="{ 'animate-spin': busy || catalog?.status === 'updating' }" class="mr-2" />
          {{ busy || catalog?.status === 'updating' ? t('admin.channels.platformPricing.checking') : t('admin.channels.platformPricing.checkNow') }}
        </button>
      </div>
      <dl v-if="catalog" class="mt-5 grid gap-4 border-t border-gray-100 pt-4 text-sm dark:border-dark-700 sm:grid-cols-3">
        <div><dt class="text-gray-500">{{ t('admin.channels.platformPricing.status') }}</dt><dd class="mt-1 font-medium" :class="catalog.status === 'error' ? 'text-amber-700 dark:text-amber-400' : 'text-gray-800 dark:text-gray-200'">{{ statusText }}</dd></div>
        <div><dt class="text-gray-500">{{ t('admin.channels.platformPricing.updatedAt') }}</dt><dd class="mt-1 text-gray-800 dark:text-gray-200">{{ date(catalog.updated_at) }}</dd></div>
        <div><dt class="text-gray-500">{{ t('admin.channels.platformPricing.checkedAt') }}</dt><dd class="mt-1 text-gray-800 dark:text-gray-200">{{ date(catalog.checked_at) }}</dd></div>
      </dl>
      <div v-if="catalog?.last_error" role="alert" class="mt-4 rounded-lg bg-amber-50 p-3 text-sm text-amber-800 dark:bg-amber-900/20 dark:text-amber-300">
        <p>{{ catalog.version ? t('admin.channels.platformPricing.cachedAfterFailure') : t('admin.channels.platformPricing.noOfficialCache') }}</p>
        <p class="mt-1 break-words text-xs">{{ catalog.last_error }}</p>
      </div>
      <div v-if="error" role="alert" class="mt-4 flex flex-wrap items-center gap-3 text-sm text-red-600 dark:text-red-400">
        <p>{{ error }}</p><button type="button" class="btn btn-secondary btn-sm" :disabled="busy" @click="load()">{{ t('admin.channels.platformPricing.retry') }}</button>
      </div>
      <details v-if="catalog?.usage_coverage.length" class="mt-4 text-xs text-gray-500 dark:text-gray-400">
        <summary class="cursor-pointer">{{ t('admin.channels.platformPricing.coverageSummary', { count: catalog.usage_coverage.length }) }}</summary>
        <ul class="mt-2 space-y-1">
          <li v-for="gap in catalog.usage_coverage" :key="gap.account_id">{{ gap.account_name || `#${gap.account_id}` }}：{{ t(`admin.channels.platformPricing.coverage_${gap.reason}`) }}</li>
        </ul>
      </details>
    </div>

    <div class="flex flex-wrap items-center justify-between gap-3">
      <div class="flex w-full flex-wrap items-end gap-3 sm:w-auto">
      <label class="w-full sm:w-52">
        <span class="mb-1 block text-xs text-gray-500">{{ t('admin.channels.platformPricing.source') }}</span>
        <select v-model="selectedSource" class="input w-full" :aria-label="t('admin.channels.platformPricing.source')" :disabled="!sources.length">
          <option v-if="!sources.length" value="">—</option>
          <option v-for="source in sources" :key="source" :value="source">{{ sourceName(source) }}</option>
        </select>
      </label>
      <label class="w-full sm:w-80">
        <span class="sr-only">{{ t('admin.channels.platformPricing.search') }}</span>
        <input v-model="search" type="search" class="input w-full" :placeholder="t('admin.channels.platformPricing.search')" />
      </label>
      </div>
      <p class="text-xs text-gray-500 dark:text-gray-400">{{ t('admin.channels.platformPricing.unit') }} · {{ t('admin.channels.platformPricing.count', { count: filtered.length }) }}</p>
    </div>

    <div v-if="!catalog && busy" role="status" class="card p-10 text-center text-gray-500">{{ t('admin.channels.platformPricing.loading') }}</div>
    <div v-else-if="catalog" class="card overflow-hidden">
      <p class="px-5 pt-3 text-xs text-gray-500 sm:hidden">{{ t('admin.channels.platformPricing.scrollHint') }}</p>
      <div class="overflow-x-auto">
        <table class="w-full min-w-[700px] text-left text-sm">
          <thead class="bg-gray-50 text-xs text-gray-500 dark:bg-dark-800 dark:text-gray-400">
            <tr><th class="px-5 py-3">{{ t('admin.channels.platformPricing.model') }}</th><th v-for="field in priceFields" :key="field" class="px-5 py-3 text-right">{{ t(`admin.channels.platformPricing.${field}`) }}</th><th class="px-5 py-3">{{ t('admin.channels.platformPricing.source') }}</th></tr>
          </thead>
          <tbody class="divide-y divide-gray-100 dark:divide-dark-700">
            <template v-for="model in filtered" :key="model.model">
              <tr class="align-top">
                <td class="px-5 py-4">
                  <button type="button" class="flex items-center gap-2 text-left font-medium text-gray-900 hover:text-primary-600 dark:text-gray-100 dark:hover:text-primary-400" :aria-expanded="expanded.has(model.model)" @click="toggle(model.model)">
                    <Icon :name="expanded.has(model.model) ? 'chevronDown' : 'chevronRight'" size="sm" class="shrink-0" /><span class="whitespace-nowrap">{{ model.model }}</span>
                  </button>
                  <span v-if="model.kind" class="mt-1 block pl-6 text-xs text-gray-500">{{ t(`admin.channels.platformPricing.${model.kind === 'image' ? 'imageModel' : 'chatModel'}`) }}</span>
                  <span v-if="model.aliases?.length" class="mt-1 block max-w-xs break-words pl-6 text-xs text-gray-500">{{ t('admin.channels.platformPricing.aliases') }}：{{ model.aliases.join(', ') }}</span>
                </td>
                <td v-for="field in priceFields" :key="field" class="px-5 py-4 text-right font-mono tabular-nums text-gray-800 dark:text-gray-200">
                  <div v-for="rate in baseRates(model)" :key="rate.modality" class="whitespace-nowrap leading-6"><span v-if="model.kind === 'image'" class="mr-2 font-sans text-xs text-gray-400">{{ modality(rate.modality) }}</span>{{ price(rate[field]) }}</div>
                  <span v-if="!baseRates(model).length">—</span>
                </td>
                <td class="px-5 py-4">
                  <button type="button" class="whitespace-nowrap rounded-full px-2.5 py-1 text-xs font-medium" :class="sourceClass(model.source)" :aria-expanded="expanded.has(model.model)" @click="toggle(model.model)">{{ sourceName(model.source) }}</button>
                </td>
              </tr>
              <tr v-if="expanded.has(model.model)">
                <td colspan="5" class="bg-gray-50/60 px-5 py-5 dark:bg-dark-900/40">
                  <div class="mb-4 flex flex-wrap items-start gap-x-6 gap-y-2 text-xs text-gray-600 dark:text-gray-400">
                    <p v-if="model.fallback_reason">{{ t(`admin.channels.platformPricing.${model.fallback_reason}`) }}</p>
                    <a v-if="model.source_url" :href="model.source_url" target="_blank" rel="noopener noreferrer" class="text-primary-600 underline dark:text-primary-400">{{ t('admin.channels.platformPricing.officialDocument') }}</a>
                    <p v-if="model.version" class="min-w-0 break-all">{{ t('admin.channels.platformPricing.version') }}: <span class="font-mono">{{ model.version }}</span></p>
                  </div>
                  <div class="overflow-x-auto rounded-lg border border-gray-200 dark:border-dark-600">
                    <table class="w-full whitespace-nowrap text-xs">
                      <thead class="bg-white text-gray-500 dark:bg-dark-800"><tr><th v-for="label in detailHeaders" :key="label" class="px-3 py-2">{{ t(`admin.channels.platformPricing.${label}`) }}</th></tr></thead>
                      <tbody class="divide-y divide-gray-200 text-gray-700 dark:divide-dark-700 dark:text-gray-300">
                        <tr v-for="(rate, index) in model.rates" :key="index">
                          <td class="px-3 py-2">{{ rate.tier }}</td><td class="px-3 py-2">{{ contextBand(rate) }}</td><td class="px-3 py-2">{{ modality(rate.modality) }}</td>
                          <td v-for="field in detailPriceFields" :key="field" class="px-3 py-2 font-mono">{{ price(rate[field]) }}</td>
                          <td class="px-3 py-2">{{ validity(rate) }}<span v-if="rate.timezone" class="ml-2 text-gray-400">{{ rate.timezone }}</span></td>
                          <td class="px-3 py-2">{{ rate.cache_read_endpoints?.join(', ') || '—' }}</td>
                        </tr>
                      </tbody>
                    </table>
                  </div>
                  <p class="mt-3 text-xs text-gray-500">{{ t('admin.channels.platformPricing.missingHint') }}</p>
                </td>
              </tr>
            </template>
            <tr v-if="!filtered.length"><td colspan="5" class="px-5 py-12 text-center text-gray-500">{{ t(`admin.channels.platformPricing.${catalog.models.length ? 'empty' : 'noUsedModels'}`) }}</td></tr>
          </tbody>
        </table>
      </div>
    </div>
    <details v-if="catalog?.notes.length" class="card p-5 text-sm text-gray-600 dark:text-gray-400">
      <summary class="cursor-pointer font-medium text-gray-800 dark:text-gray-200">{{ t('admin.channels.platformPricing.notes') }}</summary>
      <ul class="mt-4 list-disc space-y-3 pl-5"><li v-for="note in catalog.notes" :key="note" class="break-words">{{ plainNote(note) }}</li></ul>
      <a :href="catalog.source_url" target="_blank" rel="noopener noreferrer" class="mt-4 inline-block text-primary-600 underline dark:text-primary-400">{{ t('admin.channels.platformPricing.officialDocument') }}</a>
    </details>
  </section>
</template>

<script setup lang="ts">
import { computed, onMounted, onUnmounted, ref, watch } from 'vue'
import { useI18n } from 'vue-i18n'
import Icon from '@/components/icons/Icon.vue'
import { getPlatformPricing, refreshPlatformPricing, type PlatformModelPrice, type PlatformPriceRate, type PlatformPricingCatalog } from '@/api/admin/platformPricing'
import { extractApiErrorMessage } from '@/utils/apiError'
import { usePageVisible } from '@/composables/usePageVisible'

const { t } = useI18n()
const catalog = ref<PlatformPricingCatalog | null>(null)
const busy = ref(false)
const error = ref('')
const search = ref('')
const selectedSource = ref<PlatformModelPrice['source'] | ''>('')
const expanded = ref(new Set<string>())
const priceFields = ['input', 'output', 'cache_read'] as const
const detailPriceFields = [...priceFields, 'cache_write_30m', 'cache_write_12h'] as const
const detailHeaders = ['tier', 'context', 'modality', ...detailPriceFields, 'validity', 'cacheEndpoints']
const sources = computed(() => (['openai_official', 'upstream_builtin', 'unpriced'] as const).filter(source => catalog.value?.models.some(model => model.source === source)))
watch(sources, values => {
  if (!values.some(source => source === selectedSource.value)) selectedSource.value = values[0] ?? ''
})
const filtered = computed(() => catalog.value?.models.filter(model => model.source === selectedSource.value && [model.model, ...model.aliases ?? []].some(name => name.toLowerCase().includes(search.value.trim().toLowerCase()))) ?? [])
const statusText = computed(() => t(`admin.channels.platformPricing.status_${catalog.value?.status ?? 'never'}`))
let controller: AbortController | undefined
let pollTimer: ReturnType<typeof setTimeout> | undefined

async function load(refresh = false) {
  if (busy.value) return
  clearTimeout(pollTimer)
  controller = new AbortController()
  const signal = controller.signal
  busy.value = true
  error.value = ''
  try {
    const nextCatalog = await (refresh ? refreshPlatformPricing(signal) : getPlatformPricing(signal))
    if (signal.aborted) return
    catalog.value = nextCatalog
    if (catalog.value.status === 'updating') pollTimer = setTimeout(() => load(), 2000)
  } catch (cause) {
    if (!signal.aborted) error.value = extractApiErrorMessage(cause, t('admin.channels.platformPricing.loadError'))
  } finally {
    if (!signal.aborted) busy.value = false
  }
}

function toggle(model: string) { if (expanded.value.has(model)) expanded.value.delete(model); else expanded.value.add(model) }
function baseRates(model: PlatformModelPrice) { return model.rates.filter(rate => rate.tier === 'standard' && rate.context !== 'long') }
function price(value: number | null) { return value === null ? '—' : value.toLocaleString('en-US', { maximumFractionDigits: 8 }) }
function date(value: string | null) { return value ? new Date(value).toLocaleString('zh-CN', { hour12: false }) : '—' }
function modality(value: string) { return t(`admin.channels.platformPricing.${value === 'image' ? 'image' : 'text'}`) }
function contextBand(rate: PlatformPriceRate) { return rate.context === 'all' ? t('admin.channels.platformPricing.allContext') : `${rate.context === 'short' ? '≤' : '>'} ${rate.context_threshold_tokens?.toLocaleString('en-US')} tokens` }
function validity(rate: PlatformPriceRate) {
  if (rate.effective_until) return t('admin.channels.platformPricing.until', { date: date(rate.effective_until) })
  if (rate.effective_from) return t('admin.channels.platformPricing.from', { date: date(rate.effective_from) })
  return '—'
}
function sourceName(source: PlatformModelPrice['source']) { return t(`admin.channels.platformPricing.${source}`) }
function sourceClass(source: PlatformModelPrice['source']) {
  if (source === 'openai_official') return 'bg-emerald-50 text-emerald-700 dark:bg-emerald-900/30 dark:text-emerald-300'
  if (source === 'upstream_builtin') return 'bg-amber-50 text-amber-700 dark:bg-amber-900/30 dark:text-amber-300'
  return 'bg-gray-100 text-gray-600 dark:bg-dark-700 dark:text-gray-300'
}
function plainNote(note: string) { return note.replace(/\[([^\]]+)\]\([^)]+\)/g, '$1').replace(/\\\*/g, '*') }
onMounted(() => load())
usePageVisible(() => { void load(false) })
onUnmounted(() => { controller?.abort(); clearTimeout(pollTimer) })
</script>
