<script setup lang="ts">
import { computed, ref, useId } from 'vue'
import FloatingTooltip from './FloatingTooltip.vue'

const props = withDefaults(defineProps<{
  content?: string
  trigger?: 'hover' | 'click'
  widthClass?: string
}>(), {
  trigger: 'hover',
  widthClass: 'w-64',
})

const tooltipId = `help-${useId()}`
const visible = ref(false)
// Custom triggers bind these attributes to one native button or link.
// Click-mode triggers use a button; hover-mode links keep their navigation.
const triggerAttrs = computed(() => ({
  'aria-expanded': props.trigger === 'click' ? visible.value : undefined,
  'aria-controls': props.trigger === 'click' ? tooltipId : undefined,
  'aria-describedby': visible.value ? tooltipId : undefined,
}))
</script>

<template>
  <div
    class="group relative ml-1 inline-flex items-center align-middle"
  >
    <!-- Trigger Icon -->
    <slot name="trigger" :trigger-attrs="triggerAttrs">
      <button
        v-bind="triggerAttrs"
        type="button"
        aria-label="帮助说明"
        class="inline-flex rounded focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-primary-500/30"
      >
        <svg
          aria-hidden="true"
          class="h-4 w-4 cursor-help text-gray-400 transition-colors hover:text-primary-600 dark:text-gray-500 dark:hover:text-primary-400"
          fill="none"
          viewBox="0 0 24 24"
          stroke="currentColor"
          stroke-width="2"
        >
          <path
            stroke-linecap="round"
            stroke-linejoin="round"
            d="M13 16h-1v-4h-1m1-4h.01M21 12a9 9 0 11-18 0 9 9 0 0118 0z"
          />
        </svg>
      </button>
    </slot>

    <FloatingTooltip
      :id="tooltipId"
      :trigger="props.trigger"
      toggle-on-click
      @update:open="visible = $event"
      arrow
      class="rounded-lg bg-gray-900 p-3 text-xs leading-relaxed text-white shadow-xl ring-1 ring-white/10 selection:bg-primary-200 selection:text-gray-900 dark:bg-gray-800"
      :class="[props.widthClass, props.trigger === 'click' ? 'pr-8' : '']"
    >
      <slot>{{ content }}</slot>
    </FloatingTooltip>
  </div>
</template>
