<script setup lang="ts">
import { computed } from 'vue'
import { useI18n } from '@/i18n'
import CopyButton from '../CopyButton.vue'
import type { Row } from './quotaRows'
import { useQuotaText } from './quotaText'

// QuotaDetailsHead 是展开后的第一行：模型写可复制的 ID、单个账户每天的上限与最近的下调，账户写档位与今日的 Google 搜索次数
const props = defineProps<{ row: Row; view: 'model' | 'account'; now: number }>()
const { t } = useI18n()
const { capParts, caps, fill, hint, integer, recovery } = useQuotaText()

// parts 是各档位的上限，窄时只列知道的；first 是第一个知道上限的序号，窄时它前面没有分隔点
const parts = computed(() => capParts(props.row))
const forecastOnly = computed(
  () => parts.value.length > 0 && parts.value.every((part) => part.forecast),
)
const first = computed(() => parts.value.findIndex(({ known }) => known))

// lowered 把下调的文案分成百分比之前与之后两段
const lowered = (short: boolean) => t(short ? 'quota.loweredShort' : 'quota.lowered').split('{pct}')
</script>

<template>
  <div
    class="flex flex-wrap items-center justify-between gap-x-6 gap-y-1 text-xs text-gray-500 tabular-nums"
  >
    <template v-if="view === 'model'">
      <span class="-my-1 flex min-w-0 items-center"
        ><code class="truncate text-gray-200">{{ row.id }}</code
        ><CopyButton :text="row.id" :label="t('accounts.modelsCopyId')"
      /></span>
      <span v-tooltip="caps(row)"
        ><span v-if="forecastOnly">{{ t('quota.forecastLabel') }}</span>
        <template v-else
          ><span class="whitespace-nowrap @max-lg:hidden">{{ t('quota.capLabel') }}</span
          ><span class="whitespace-nowrap @lg:hidden">{{
            t('quota.capLabelShort')
          }}</span></template
        >&ensp;<span
          v-for="(part, index) in parts"
          :key="part.who"
          :class="part.known ? '' : '@max-lg:hidden'"
          ><span v-if="index" :class="index <= first ? '@max-lg:hidden' : ''"> · </span
          ><span class="whitespace-nowrap"
            >{{ part.who }}
            <span v-if="part.forecast && !forecastOnly">{{ t('quota.predicted') }} </span
            ><span :class="part.forecast ? 'text-blue-300' : 'text-gray-200'">{{ part.cap }}</span
            ><span v-if="part.forecast" class="ml-1.5 text-gray-400"
              >·
              {{
                fill(t('quota.forecastSamples'), { count: integer(part.forecast.samples) })
              }}</span
            ></span
          ></span
        ><template v-if="row.capChange < 0">
          ·
          <span
            v-for="short in [false, true]"
            :key="String(short)"
            class="whitespace-nowrap"
            :class="short ? '@lg:hidden' : '@max-lg:hidden'"
            >{{ lowered(short)[0] }}<span class="text-gray-200">{{ -row.capChange }}%</span
            >{{ lowered(short)[1] }}</span
          ></template
        ></span
      >
    </template>
    <template v-else>
      <span class="text-gray-200">{{ row.tier }}</span>
      <span v-if="row.search" v-tooltip="hint(row.search)"
        ><span class="whitespace-nowrap"
          >{{ row.search.label
          }}<span :class="row.search.until ? '@max-lg:hidden' : ''"
            >&ensp;{{ t('quota.today') }}</span
          >
          {{ ' ' }}<span class="text-gray-200">{{ integer(row.search.requests) }}</span></span
        ><template v-if="row.search.until">
          ·
          <span class="whitespace-nowrap"
            ><span class="@max-lg:hidden"
              >{{ t('quota.statusExhausted') }}{{ t('quota.comma') }}</span
            >{{ recovery(row.search.until, now) }}</span
          ></template
        ></span
      >
    </template>
  </div>
</template>
