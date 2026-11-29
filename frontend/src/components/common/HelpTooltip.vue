<script setup lang="ts">
import FloatingTooltip from './FloatingTooltip.vue'

const props = withDefaults(defineProps<{
  content?: string
  trigger?: 'hover' | 'click'
  widthClass?: string
}>(), {
  trigger: 'hover',
  widthClass: 'w-64',
})

</script>

<template>
  <div
    class="group relative ml-1 inline-flex items-center align-middle"
    tabindex="0"
  >
    <!-- Trigger Icon -->
    <slot name="trigger">
      <svg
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
    </slot>

    <FloatingTooltip
      :trigger="props.trigger"
      arrow
      class="rounded-lg bg-gray-900 p-3 text-xs leading-relaxed text-white shadow-xl ring-1 ring-white/10 selection:bg-primary-200 selection:text-gray-900 dark:bg-gray-800"
      :class="[props.widthClass, props.trigger === 'click' ? 'pr-8' : '']"
    >
      <slot>{{ content }}</slot>
    </FloatingTooltip>
  </div>
</template>
