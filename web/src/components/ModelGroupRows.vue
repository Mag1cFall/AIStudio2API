<script setup lang="ts">
import { ref, watch } from 'vue'
import { useI18n } from '@/i18n'
import { useAppendList } from '@/rows'
import UiIcon from './UiIcon.vue'
import UiSelect from './UiSelect.vue'

interface GroupRow {
  name: string
  models: string[]
  draft: string
}

const props = defineProps<{
  value: string
  models: string[]
  namePlaceholder: string
  modelPlaceholder: string
  addLabel: string
}>()
const emit = defineEmits<{ change: [value: string] }>()
const { t } = useI18n()
const reveal = useAppendList('list')

// dragging 与 over 是拖动源与悬停目标，group 为 -1 表示无
const dragging = ref({ group: -1, pos: -1 })
const over = ref({ group: -1, pos: -1 })

const fieldClass =
  'w-full min-w-0 rounded-md border border-line bg-canvas px-2.5 py-1.5 text-xs text-white transition focus:border-blue-500 focus:outline-none'
const chipButtonClass =
  'rounded p-0.5 text-gray-500 opacity-0 transition group-hover/chip:opacity-100 group-focus-within/chip:opacity-100 hover:bg-raised hover:text-white disabled:!opacity-0 [@media(hover:none)]:opacity-100'

// parse 把逗号分隔的 组名:模型1|模型2 拆成行，按最后一个冒号分隔并去重
function parse(value: string): GroupRow[] {
  return value
    .split(',')
    .map((item) => item.trim())
    .filter(Boolean)
    .map((item) => {
      const index = item.lastIndexOf(':')
      const name = item.slice(0, Math.max(index, 0)).trim()
      const raw = index < 0 ? '' : item.slice(index + 1)
      const models: string[] = []
      for (const piece of raw.split('|')) {
        const model = piece.trim().replace(/^models\//, '')
        if (model && !models.includes(model)) models.push(model)
      }
      return { name, models, draft: '' }
    })
}

function serialize(rows: GroupRow[]): string {
  return rows
    .map((row) => ({ name: row.name.trim(), models: row.models.filter(Boolean) }))
    .filter((row) => row.name !== '' && row.models.length > 0)
    .map((row) => `${row.name}:${row.models.join('|')}`)
    .join(',')
}

const rows = ref<GroupRow[]>(parse(props.value))
watch(
  () => props.value,
  (value) => {
    if (value !== serialize(rows.value)) rows.value = parse(value)
  },
)

function availableModels(row: GroupRow): string[] {
  return props.models.filter((model) => !row.models.includes(model))
}

function emitChange(): void {
  emit('change', serialize(rows.value))
}

function setName(index: number, value: string): void {
  rows.value[index]!.name = value
  emitChange()
}

function addModel(index: number, model: string): void {
  const row = rows.value[index]!
  const cleaned = model.trim()
  if (!cleaned || row.models.includes(cleaned)) return
  row.models.push(cleaned)
  row.draft = ''
  emitChange()
}

function removeModel(index: number, pos: number): void {
  rows.value[index]!.models.splice(pos, 1)
  emitChange()
}

function moveModel(index: number, from: number, to: number): void {
  const models = rows.value[index]!.models
  if (to < 0 || to >= models.length || to === from) return
  models.splice(to, 0, ...models.splice(from, 1))
  emitChange()
}

function append(): void {
  rows.value.push({ name: '', models: [], draft: '' })
  void reveal(true)
}

function remove(index: number): void {
  rows.value.splice(index, 1)
  emitChange()
}

function drop(index: number, pos: number): void {
  if (dragging.value.group === index) moveModel(index, dragging.value.pos, pos)
  endDrag()
}

function endDrag(): void {
  dragging.value = { group: -1, pos: -1 }
  over.value = { group: -1, pos: -1 }
}
</script>

<template>
  <div class="space-y-2">
    <div
      v-if="rows.length > 0"
      ref="list"
      class="max-h-[22rem] space-y-2 overflow-y-auto [scrollbar-width:thin]"
    >
      <div
        v-for="(row, index) in rows"
        :key="index"
        role="group"
        :aria-label="row.name || namePlaceholder"
        class="rounded-md border border-line bg-canvas/40 p-2"
      >
        <div class="flex items-center gap-1.5">
          <input
            :value="row.name"
            :class="fieldClass"
            :placeholder="namePlaceholder"
            :aria-label="namePlaceholder"
            autocomplete="off"
            spellcheck="false"
            @input="setName(index, ($event.target as HTMLInputElement).value)"
            @blur="setName(index, ($event.target as HTMLInputElement).value.trim())"
          />
          <button
            v-tooltip="t('settings.removeModelGroup')"
            type="button"
            class="rounded-md p-1.5 text-gray-500 transition hover:bg-raised hover:text-gray-200"
            :aria-label="`${t('settings.removeModelGroup')}: ${row.name || namePlaceholder}`"
            @click="remove(index)"
          >
            <UiIcon name="trash" :size="14" />
          </button>
        </div>
        <ol
          class="mt-2 flex max-h-28 flex-wrap items-center gap-x-1 gap-y-1.5 overflow-y-auto [scrollbar-width:thin]"
        >
          <li
            v-for="(model, pos) in row.models"
            :key="model"
            class="flex min-w-0 items-center gap-1"
            @dragover.prevent="dragging.group === index && (over = { group: index, pos })"
            @dragleave="over = { group: -1, pos: -1 }"
            @drop.prevent="drop(index, pos)"
          >
            <UiIcon v-if="pos > 0" name="chevronRight" :size="12" class="text-gray-600" />
            <span
              draggable="true"
              class="group/chip inline-flex max-w-full min-w-0 cursor-grab items-center gap-1 rounded border bg-raised/70 py-0.5 pr-0.5 pl-1.5 text-xs text-gray-200 active:cursor-grabbing"
              :class="
                over.group === index && over.pos === pos && dragging.pos !== pos
                  ? 'border-blue-500'
                  : 'border-line'
              "
              @dragstart="dragging = { group: index, pos }"
              @dragend="endDrag"
            >
              <span class="text-gray-500 tabular-nums">{{ pos + 1 }}</span>
              <span v-tooltip.overflow="model" class="min-w-0 truncate">{{ model }}</span>
              <button
                v-tooltip="t('settings.moveEarlier')"
                type="button"
                :class="chipButtonClass"
                :aria-label="`${t('settings.moveEarlier')}: ${model}`"
                :disabled="pos === 0"
                @click="moveModel(index, pos, pos - 1)"
              >
                <UiIcon name="chevronLeft" :size="11" />
              </button>
              <button
                v-tooltip="t('settings.moveLater')"
                type="button"
                :class="chipButtonClass"
                :aria-label="`${t('settings.moveLater')}: ${model}`"
                :disabled="pos === row.models.length - 1"
                @click="moveModel(index, pos, pos + 1)"
              >
                <UiIcon name="chevronRight" :size="11" />
              </button>
              <button
                v-tooltip="t('common.delete')"
                type="button"
                class="rounded p-0.5 text-gray-500 transition hover:bg-raised hover:text-white"
                :aria-label="`${t('common.delete')}: ${model}`"
                @click="removeModel(index, pos)"
              >
                <UiIcon name="close" :size="11" />
              </button>
            </span>
          </li>
          <li class="flex items-center gap-1" :class="row.models.length > 0 ? 'ml-1.5' : ''">
            <UiSelect
              :model-value="row.draft"
              class="max-w-full rounded border border-dashed border-line px-1.5 py-0.5 text-xs text-gray-400 hover:text-gray-200"
              :aria-label="modelPlaceholder"
              aria-haspopup="listbox"
              @update:model-value="addModel(index, String($event))"
            >
              <option value="" disabled>{{ modelPlaceholder }}</option>
              <option v-for="model in availableModels(row)" :key="model" :value="model">
                {{ model }}
              </option>
            </UiSelect>
          </li>
        </ol>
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
