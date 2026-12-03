<script setup lang="ts" generic="T">
import { useI18n } from '@/i18n'
import { useAppendList } from '@/rows'
import UiIcon from './UiIcon.vue'

defineProps<{
  rows: readonly T[]
  addLabel: string
}>()
const emit = defineEmits<{ add: []; remove: [index: number] }>()
const { t } = useI18n()
const reveal = useAppendList('list')

// append 追加一行并把它滚入列表、聚焦
function append(): void {
  emit('add')
  void reveal(true)
}
</script>

<template>
  <div class="space-y-2">
    <div ref="list" class="append-list space-y-2">
      <div
        v-for="(row, index) in rows"
        :key="index"
        class="grid grid-cols-[minmax(0,1fr)_auto_minmax(0,1fr)_auto] items-center gap-1.5"
      >
        <slot name="left" :row="row" :index="index" />
        <UiIcon name="chevronRight" :size="14" class="text-gray-500" />
        <slot name="right" :row="row" :index="index" />
        <button
          v-tooltip="t('common.delete')"
          type="button"
          class="rounded-md p-1.5 text-gray-500 transition hover:bg-raised hover:text-gray-200"
          :aria-label="t('common.delete')"
          @click="emit('remove', index)"
        >
          <UiIcon name="trash" :size="14" />
        </button>
      </div>
    </div>
    <button
      type="button"
      class="flex items-center gap-1.5 rounded-md border border-dashed border-line px-2.5 py-1.5 text-xs text-gray-400 transition hover:border-gray-600 hover:text-gray-200"
      @click="append"
    >
      <UiIcon name="add" :size="13" />
      {{ addLabel }}
    </button>
  </div>
</template>
