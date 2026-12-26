<script setup lang="ts">
import { computed, ref } from 'vue'
import { useI18n } from '@/i18n'
import CopyButton from '../CopyButton.vue'
import DisclosureChevron from '../DisclosureChevron.vue'
import UiCollapse from '../UiCollapse.vue'
import UiIcon from '../UiIcon.vue'
import type { Row } from './quotaRows'
import { useQuotaText } from './quotaText'

// QuotaOthers 是今天没有请求、也不知道剩余次数的模型，只列名称，按哪些账户能用分组
const props = defineProps<{ rows: Row[] }>()
const { t } = useI18n()
const { fill } = useQuotaText()
const open = ref(false)

const groups = computed(() => {
  const down = props.rows.filter((row) => row.available === 0)
  const up = props.rows.filter((row) => row.available > 0)
  const free = (row: Row) => row.details.some((detail) => detail.tier === 'Free')
  return [
    { label: t('quota.othersAll'), rows: up.filter(free) },
    { label: t('quota.othersPaid'), rows: up.filter((row) => !free(row)) },
    { label: t('quota.noUsable'), rows: down },
  ].filter((group) => group.rows.length > 0)
})
const summary = computed(() => {
  const down = props.rows.filter((row) => row.available === 0).length
  const count = props.rows.length
  if (down === count) return fill(t('quota.othersNone'), { count })
  return fill(t(down > 0 ? 'quota.othersDown' : 'quota.others'), { count, down })
})
</script>

<template>
  <button
    type="button"
    class="flex w-full items-center justify-center gap-1 border-t border-line px-4 py-2 text-xs text-gray-400 hover:bg-raised/40 hover:text-gray-200"
    :aria-expanded="open"
    @click="open = !open"
  >
    {{ summary }}
    <DisclosureChevron :open="open" :turn="180"
      ><UiIcon name="chevronDown" :size="12"
    /></DisclosureChevron>
  </button>
  <UiCollapse :open="open">
    <div
      class="max-h-[min(26rem,48vh)] space-y-3 overflow-y-auto border-t border-line/60 px-4 py-3"
    >
      <section v-for="group in groups" :key="group.label">
        <h4 class="text-xs text-gray-500">
          {{ group.label }} <span class="tabular-nums">{{ group.rows.length }}</span>
        </h4>
        <ul class="mt-1 grid grid-cols-1 gap-x-6 @xl:grid-cols-3">
          <li
            v-for="row in group.rows"
            :key="row.id"
            class="group/model flex h-7 min-w-0 items-center gap-1"
          >
            <span v-tooltip="row.id" class="truncate text-xs text-gray-200">{{ row.name }}</span>
            <CopyButton
              class="opacity-0 group-hover/model:opacity-100 focus-visible:opacity-100 [@media(hover:none)]:opacity-100"
              :text="row.id"
              :label="t('accounts.modelsCopyId')"
            />
          </li>
        </ul>
      </section>
    </div>
  </UiCollapse>
</template>
