<script setup lang="ts">
import { computed } from 'vue'
import { useI18n } from '@/i18n'
import type { UsageReport } from '@/types'
import UiIcon from '../UiIcon.vue'
import { useUsageFormat } from './format'
import { rateTone, successRate } from './model'

const props = defineProps<{ report: UsageReport }>()
const emit = defineEmits<{ filter: [key: string] }>()

const { t } = useI18n()
const { compact, integer, usd, percent, dimensionLabel } = useUsageFormat()

const rows = computed(() => props.report.groups.api_key)
const total = computed(() => props.report.totals.requests)
</script>

<template>
  <section
    class="@container min-w-0 rounded-lg border border-line bg-panel"
    :aria-label="t('usage.keyUsage')"
  >
    <header class="flex items-center gap-2 border-b border-line px-4 py-3">
      <h3 class="text-sm font-semibold text-gray-200">{{ t('usage.keyUsage') }}</h3>
      <span class="text-xs text-gray-500 tabular-nums">{{ rows.length }}</span>
    </header>
    <div class="max-h-[min(26rem,48vh)] overflow-auto [scrollbar-gutter:stable]">
      <table class="w-full text-left text-xs whitespace-nowrap">
        <thead class="sticky top-0 z-10 bg-panel align-bottom text-gray-500">
          <tr>
            <th scope="col" class="px-4 py-2 font-normal">{{ t('usage.dimension.api_key') }}</th>
            <th scope="col" class="px-2 py-2 text-right font-normal break-keep whitespace-normal">
              {{ t('usage.requests') }}
            </th>
            <th
              scope="col"
              class="px-2 py-2 text-right font-normal break-keep whitespace-normal @max-lg:hidden"
            >
              {{ t('usage.successRate') }}
            </th>
            <th
              scope="col"
              class="px-2 py-2 text-right font-normal break-keep whitespace-normal @max-lg:hidden"
            >
              {{ t('usage.tokens') }}
            </th>
            <th
              scope="col"
              class="min-w-28 px-2 py-2 text-right font-normal break-keep whitespace-normal"
            >
              <span
                v-tooltip="t('usage.costHelp')"
                class="cursor-help underline decoration-gray-700 decoration-dotted underline-offset-4"
                >{{ t('usage.cost') }}</span
              >
            </th>
            <th scope="col" class="w-10 px-2">
              <span class="sr-only">{{ t('usage.onlyThis') }}</span>
            </th>
          </tr>
        </thead>
        <tbody>
          <tr
            v-for="row in rows"
            :key="row.key"
            class="border-t border-line/60 text-gray-300 hover:bg-raised/40"
          >
            <th scope="row" class="w-[30%] max-w-0 px-4 py-2 font-normal @max-lg:w-full">
              <span
                v-tooltip.overflow="dimensionLabel('api_key', row.key)"
                class="block truncate text-gray-200"
                >{{ dimensionLabel('api_key', row.key) }}</span
              >
              <div class="mt-1 h-1 rounded-full bg-raised">
                <div
                  class="h-1 rounded-full bg-blue-500/70"
                  :style="{ width: `${Math.max((row.requests / total) * 100, 1)}%` }"
                ></div>
              </div>
            </th>
            <td class="px-2 py-2 text-right tabular-nums">
              {{ integer(row.requests) }}
              <span class="ml-1 text-gray-500">{{ percent(row.requests / total, 0) }}</span>
            </td>
            <td
              class="px-2 py-2 text-right tabular-nums @max-lg:hidden"
              :class="rateTone(successRate(row))"
            >
              {{ percent(successRate(row)) }}
            </td>
            <td class="px-2 py-2 text-right tabular-nums @max-lg:hidden">
              {{ compact(row.total_tokens) }}
            </td>
            <td class="px-2 py-2 text-right tabular-nums">
              {{ usd(report.api_key_cost[row.key] ?? 0) }}
            </td>
            <td class="px-2 py-2 text-right">
              <button
                v-tooltip="t('usage.onlyThis')"
                type="button"
                class="rounded p-1 text-gray-500 hover:bg-raised hover:text-white"
                :aria-label="`${t('usage.onlyThis')}: ${dimensionLabel('api_key', row.key)}`"
                @click="emit('filter', row.key)"
              >
                <UiIcon name="filter" :size="13" />
              </button>
            </td>
          </tr>
        </tbody>
      </table>
    </div>
  </section>
</template>
