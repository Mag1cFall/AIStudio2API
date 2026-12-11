<script setup lang="ts">
import { computed } from 'vue'
import type { IconName } from '@/icons'
import UiIcon from '../UiIcon.vue'

const props = defineProps<{
  label: string
  icon: IconName
  value: string
  raw: number | null
  help: string
  details: { label: string; value: string; tone?: string | undefined }[]
  delta?:
    | {
        text: string
        tone: 'good' | 'bad' | 'neutral'
        direction: 'up' | 'down' | null
        help: string
      }
    | undefined
  spark: number[]
  color: string
  tone?: string | undefined
}>()

// sparkPath 把序列归一化到 100×28 视口，上下各留 2 px 防描边裁切
const sparkPath = computed(() => {
  const values = props.spark
  if (values.length < 2) return ''
  const high = Math.max(...values)
  const low = Math.min(...values)
  const span = high - low || 1
  return values
    .map((value, index) => {
      const x = (index / (values.length - 1)) * 100
      const y = 26 - ((value - low) / span) * 24
      return `${index === 0 ? 'M' : 'L'}${x.toFixed(2)},${y.toFixed(2)}`
    })
    .join(' ')
})
const deltaClass = computed(() => {
  if (props.delta === undefined) return ''
  return { good: 'text-green-400', bad: 'text-red-400', neutral: 'text-gray-500' }[props.delta.tone]
})
</script>

<template>
  <article class="flex min-w-0 flex-col rounded-lg border border-line bg-panel p-4">
    <div class="flex flex-wrap items-center gap-x-2 gap-y-1 text-xs text-gray-500">
      <span class="flex min-w-0 items-center gap-2">
        <UiIcon :name="icon" :size="14" class="shrink-0" />
        <span
          v-tooltip="help"
          class="cursor-help underline decoration-gray-700 decoration-dotted underline-offset-4"
          >{{ label }}</span
        >
      </span>
      <span
        v-if="delta"
        v-tooltip="delta.help"
        class="ml-auto flex shrink-0 items-center tabular-nums"
        :class="deltaClass"
      >
        <UiIcon v-if="delta.direction" :name="delta.direction" :size="12" />{{ delta.text }}
        <span class="sr-only">{{ delta.help }}</span>
      </span>
    </div>
    <data
      v-tooltip.overflow="value"
      :value="raw ?? ''"
      class="mt-2 block truncate text-2xl font-semibold tracking-tight tabular-nums"
      :class="tone ?? 'text-white'"
      >{{ value }}</data
    >
    <p class="mt-1 text-xs text-gray-500">
      <template v-for="(detail, index) in details" :key="detail.label">
        <span v-if="index > 0" aria-hidden="true"> · </span>{{ detail.label }}
        <span v-if="detail.value" class="tabular-nums" :class="detail.tone ?? 'text-gray-300'">{{
          detail.value
        }}</span>
      </template>
    </p>
    <svg
      v-if="sparkPath"
      class="mt-auto h-7 w-full pt-2"
      viewBox="0 0 100 28"
      preserveAspectRatio="none"
      aria-hidden="true"
    >
      <path
        :d="sparkPath"
        fill="none"
        :stroke="color"
        stroke-width="1.5"
        vector-effect="non-scaling-stroke"
      />
    </svg>
  </article>
</template>
