<template>
  <div ref="containerRef" class="relative">
    <template v-if="isAdmin">
      <button
        ref="triggerRef"
        type="button"
        :aria-expanded="dropdownOpen"
        @click="toggleDropdown"
        class="flex items-center gap-1.5 rounded-lg px-2 py-1 text-xs transition-colors"
        :class="[
          hasUpdate
            ? 'bg-amber-100 text-amber-700 hover:bg-amber-200 dark:bg-amber-900/30 dark:text-amber-400 dark:hover:bg-amber-900/50'
            : 'bg-gray-100 text-gray-600 hover:bg-gray-200 dark:bg-dark-800 dark:text-dark-400 dark:hover:bg-dark-700'
        ]"
        :title="versionWarning || statusMessage"
      >
        <span v-if="currentVersion" class="font-medium">v{{ currentVersion }}</span>
        <span v-else class="h-3 w-12 animate-pulse rounded bg-gray-200 dark:bg-dark-600"></span>
        <span v-if="hasUpdate" class="relative flex h-2 w-2">
          <span class="absolute inline-flex h-full w-full animate-ping rounded-full bg-amber-400 opacity-75"></span>
          <span class="relative inline-flex h-2 w-2 rounded-full bg-amber-500"></span>
        </span>
      </button>

      <transition name="dropdown">
        <div
          v-if="dropdownOpen"
          ref="dropdownRef"
          class="absolute left-0 z-50 mt-2 w-72 overflow-hidden whitespace-normal rounded-xl border border-gray-200 bg-white shadow-lg dark:border-dark-700 dark:bg-dark-800"
        >
          <div class="flex items-center justify-between border-b border-gray-100 px-4 py-3 dark:border-dark-700">
            <span class="text-sm font-medium text-gray-700 dark:text-dark-300">{{ t('version.currentVersion') }}</span>
            <button
              type="button"
              @click="refreshVersion"
              class="rounded-lg p-1.5 text-gray-400 transition-colors hover:bg-gray-100 hover:text-gray-600 dark:hover:bg-dark-700 dark:hover:text-dark-200"
              :disabled="loading"
              :title="t('version.refresh')"
            >
              <Icon name="refresh" size="sm" :stroke-width="2" :class="{ 'animate-spin': loading }" />
            </button>
          </div>

          <div class="p-4">
            <div v-if="loading" class="flex items-center justify-center py-6">
              <svg class="h-6 w-6 animate-spin text-primary-500" fill="none" viewBox="0 0 24 24">
                <circle class="opacity-25" cx="12" cy="12" r="10" stroke="currentColor" stroke-width="4" />
                <path class="opacity-75" fill="currentColor" d="M4 12a8 8 0 018-8V0C5.373 0 0 5.373 0 12h4zm2 5.291A7.962 7.962 0 014.582 9H0c0 3.042 1.135 5.824 3 7.938l3-2.647z" />
              </svg>
            </div>

            <template v-else>
              <div class="mb-4 text-center">
                <div class="inline-flex items-center gap-2">
                  <span v-if="currentVersion" class="text-2xl font-bold text-gray-900 dark:text-white">v{{ currentVersion }}</span>
                  <span v-else class="text-2xl font-bold text-gray-400 dark:text-dark-500">--</span>
                  <span v-if="!hasUpdate && !versionWarning && !noRelease" class="flex h-5 w-5 items-center justify-center rounded-full bg-green-100 dark:bg-green-900/30">
                    <Icon name="check" size="xs" :stroke-width="2" class="text-green-600 dark:text-green-400" />
                  </span>
                </div>
                <div v-if="buildIdentity" class="mt-1 font-mono text-xs text-gray-500 dark:text-dark-400">{{ buildIdentity }}</div>
                <p class="mt-1 text-xs text-gray-500 dark:text-dark-400" :title="versionWarning || statusMessage">
                  {{ statusMessage }}
                </p>
              </div>

              <a v-if="noRelease" href="https://github.com/Wei-Shaw/sub2api" target="_blank" rel="noopener noreferrer"
                class="flex justify-center text-sm text-primary-600 hover:underline dark:text-primary-400">
                {{ t('version.viewRepository') }}
              </a>
              <div v-else-if="hasUpdate" class="space-y-2">
                <div class="flex items-start gap-3 rounded-lg border border-amber-200 bg-amber-50 p-3 dark:border-amber-800/50 dark:bg-amber-900/20">
                  <Icon name="download" size="sm" :stroke-width="2" class="mt-0.5 flex-shrink-0 text-amber-600 dark:text-amber-400" />
                  <div class="min-w-0 flex-1">
                    <p class="text-sm font-medium text-amber-700 dark:text-amber-300">{{ t('version.updateAvailable') }}</p>
                    <p class="mt-1 text-xs leading-4 text-amber-600/80 dark:text-amber-400/80">{{ t('version.manualUpdateHint') }}</p>
                  </div>
                </div>
                <a
                  v-if="releaseInfo?.html_url && releaseInfo.html_url !== '#'"
                  :href="releaseInfo.html_url"
                  target="_blank"
                  rel="noopener noreferrer"
                  class="flex items-center justify-center gap-1 text-xs text-gray-500 transition-colors hover:text-gray-700 dark:text-dark-400 dark:hover:text-dark-200"
                >
                  {{ t('version.viewChangelog') }}
                  <Icon name="externalLink" size="xs" :stroke-width="2" />
                </a>
              </div>
              <a
                v-else-if="releaseInfo?.html_url && releaseInfo.html_url !== '#'"
                :href="releaseInfo.html_url"
                target="_blank"
                rel="noopener noreferrer"
                class="flex items-center justify-center gap-2 py-2 text-sm text-gray-500 transition-colors hover:text-gray-700 dark:text-dark-400 dark:hover:text-dark-200"
              >
                {{ t('version.viewRelease') }}
                <Icon name="externalLink" size="xs" :stroke-width="2" />
              </a>
            </template>
          </div>
        </div>
      </transition>
    </template>

    <span v-else-if="version" class="text-xs text-gray-500 dark:text-dark-400">v{{ version }}</span>
  </div>
</template>

<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, ref } from 'vue'
import { useI18n } from 'vue-i18n'
import { useAuthStore, useAppStore } from '@/stores'
import Icon from '@/components/icons/Icon.vue'
import { formatBuildIdentity } from '@/utils/buildIdentity'
import { useDropdownEscape } from './useDropdownEscape'

const buildIdentity = formatBuildIdentity(import.meta.env.VITE_BUILD_COMMIT)
const { t } = useI18n()
const props = defineProps<{ version?: string }>()
const authStore = useAuthStore()
const appStore = useAppStore()
const isAdmin = computed(() => authStore.isAdmin)
const dropdownOpen = ref(false)
const dropdownRef = ref<HTMLElement | null>(null)
const containerRef = ref<HTMLElement | null>(null)
const triggerRef = ref<HTMLButtonElement | null>(null)
useDropdownEscape(dropdownOpen, dropdownRef, triggerRef, 50)
const loading = computed(() => appStore.versionLoading)
const currentVersion = computed(() => appStore.currentVersion || props.version || '')
const latestVersion = computed(() => appStore.latestVersion)
const hasUpdate = computed(() => appStore.hasUpdate)
const releaseInfo = computed(() => appStore.releaseInfo)
const versionWarning = computed(() => appStore.versionWarning)
const noRelease = computed(() => appStore.versionWarningCode === 'no_release')
const statusMessage = computed(() => {
  if (noRelease.value) return t('version.noRelease')
  if (versionWarning.value) {
    return releaseInfo.value ? t('version.cachedResult', { version: latestVersion.value }) : t('version.checkFailed')
  }
  return t('version.latestVersion') + ': v' + latestVersion.value
})

function toggleDropdown() {
  dropdownOpen.value = !dropdownOpen.value
}

function refreshVersion() {
  if (isAdmin.value) appStore.fetchVersion(true)
}

function handleClickOutside(event: MouseEvent) {
  const target = event.target as Node
  if (containerRef.value && !containerRef.value.contains(target)) {
    dropdownOpen.value = false
  }
}

onMounted(() => {
  if (isAdmin.value) appStore.fetchVersion(false)
  document.addEventListener('click', handleClickOutside)
})

onBeforeUnmount(() => document.removeEventListener('click', handleClickOutside))
</script>

<style scoped>
.dropdown-enter-active,
.dropdown-leave-active {
  transition: all 0.2s ease;
}

.dropdown-enter-from,
.dropdown-leave-to {
  opacity: 0;
  transform: scale(0.95) translateY(-4px);
}
</style>
