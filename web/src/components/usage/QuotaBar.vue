<script setup lang="ts">
import { useI18n } from '@/i18n'
import { segments, type Row } from './quotaRows'

// QuotaBar 是可用、冷却、用尽与不可用数量的彩条，以及“可用 / 总数”
defineProps<{ row: Row }>()
const { t } = useI18n()

const tip = (row: Row) =>
  segments
    .filter((segment) => row[segment.status] > 0)
    .map((segment) => `${t(segment.label)} ${row[segment.status]}`)
    .join(' · ')
</script>

<template>
  <span class="flex items-center gap-2.5">
    <span
      v-tooltip="tip(row)"
      class="flex h-2 w-24 shrink-0 gap-px overflow-hidden rounded-full bg-raised @max-4xl:w-14"
    >
      <span
        v-for="segment in segments"
        v-show="row[segment.status] > 0"
        :key="segment.status"
        :class="segment.color"
        :style="{ flexGrow: row[segment.status] }"
      ></span>
    </span>
    <span class="text-sm whitespace-nowrap tabular-nums"
      ><span
        class="font-semibold"
        :class="row.available === 0 ? 'text-red-400' : 'text-gray-200'"
        >{{ row.available }}</span
      ><span class="text-gray-500"> / {{ row.total }}</span></span
    >
  </span>
</template>
