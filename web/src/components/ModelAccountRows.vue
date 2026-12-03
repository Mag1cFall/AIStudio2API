<script setup lang="ts">
import { ref, watch } from 'vue'
import { parseAccountBindings } from '@/accountBindings'
import type { Account } from '@/types'
import AccountFilterMenu from './AccountFilterMenu.vue'
import AppendRows from './AppendRows.vue'
import UiSelect from './UiSelect.vue'

// Row 是一行模型与它可用的账户 ID
interface Row {
  model: string
  ids: string[]
}

const props = defineProps<{
  value: string
  models: string[]
  accounts: Account[]
  modelPlaceholder: string
  addLabel: string
}>()
const emit = defineEmits<{ change: [value: string] }>()

const fieldClass =
  'w-full min-w-0 rounded-md border border-line bg-canvas px-2.5 py-1.5 text-xs text-white transition focus:border-blue-500 focus:outline-none'

// parse 与服务端一致解析 MODEL_ACCOUNTS，模型 ID 去掉 models/ 前缀
function parse(value: string): Row[] {
  return [...parseAccountBindings(value)].map(([model, ids]) => ({
    model: model.replace(/^models\//, ''),
    ids,
  }))
}

// serialize 只写回已选模型且已选账户的行
function serialize(rows: Row[]): string {
  return rows
    .filter((row) => row.model !== '' && row.ids.length > 0)
    .map((row) => `${row.model}:${row.ids.join('|')}`)
    .join(',')
}

const rows = ref<Row[]>(parse(props.value))
watch(
  () => props.value,
  (value) => {
    if (value !== serialize(rows.value)) rows.value = parse(value)
  },
)

// modelChoices 是一行可选的模型：去掉其他行已选的模型，保留本行不在目录中的取值
function modelChoices(index: number): string[] {
  const current = rows.value[index]!.model
  const taken = new Set(rows.value.map((row) => row.model).filter((_, other) => other !== index))
  const choices = props.models.filter((model) => !taken.has(model))
  return current === '' || choices.includes(current) ? choices : [current, ...choices]
}

// update 修改一行的模型或账户并写回
function update(index: number, change: Partial<Row>): void {
  Object.assign(rows.value[index]!, change)
  emit('change', serialize(rows.value))
}

// remove 删除一行并写回
function remove(index: number): void {
  rows.value.splice(index, 1)
  emit('change', serialize(rows.value))
}
</script>

<template>
  <AppendRows
    :rows="rows"
    :add-label="addLabel"
    @add="rows.push({ model: '', ids: [] })"
    @remove="remove"
  >
    <template #left="{ row, index }">
      <UiSelect
        :model-value="row.model"
        :class="fieldClass"
        :aria-label="modelPlaceholder"
        @update:model-value="update(index, { model: String($event) })"
      >
        <option value="" disabled>{{ modelPlaceholder }}</option>
        <option v-for="model in modelChoices(index)" :key="model" :value="model">
          {{ model }}
        </option>
      </UiSelect>
    </template>
    <template #right="{ row, index }">
      <AccountFilterMenu
        field
        :class="fieldClass"
        :accounts="accounts"
        :selected="row.ids"
        @change="update(index, { ids: $event })"
      />
    </template>
  </AppendRows>
</template>
