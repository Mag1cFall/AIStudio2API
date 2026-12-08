<script setup lang="ts">
import { ref, watch } from 'vue'
import AppendRows from './AppendRows.vue'
import UiSelect from './UiSelect.vue'

interface Option {
  value: string
  label: string
}

const props = defineProps<{
  value: string
  leftOptions?: Option[]
  leftPlaceholder: string
  rightOptions: Option[]
  rightPlaceholder: string
  addLabel: string
}>()
const emit = defineEmits<{ change: [value: string] }>()

const fieldClass =
  'w-full min-w-0 rounded-md border border-line bg-canvas px-2.5 py-1.5 text-xs text-white transition focus:border-blue-500 focus:outline-none'

// parse 把逗号分隔的 左:右 拆成行，按最后一个冒号分隔
function parse(value: string): [string, string][] {
  return value
    .split(',')
    .map((item) => item.trim())
    .filter(Boolean)
    .map((item) => {
      const index = item.lastIndexOf(':')
      return [item.slice(0, Math.max(index, 0)).trim(), item.slice(index + 1).trim()]
    })
}

// serialize 只写回左右都已填写的行
function serialize(rows: [string, string][]): string {
  return rows
    .map(([left, right]) => [left.trim(), right.trim()] as const)
    .filter(([left, right]) => left !== '' && right !== '')
    .map(([left, right]) => `${left}:${right}`)
    .join(',')
}

const rows = ref<[string, string][]>(parse(props.value))
watch(
  () => props.value,
  (value) => {
    if (value !== serialize(rows.value)) rows.value = parse(value)
  },
)

// withCurrent 在选项中补上行内已有但不在列表中的取值，例如带思考后缀的模型
function withCurrent(options: Option[], value: string): Option[] {
  return value === '' || options.some((option) => option.value === value)
    ? options
    : [{ value, label: value }, ...options]
}

// update 修改一行的左值或右值并写回
function update(index: number, side: 0 | 1, value: string): void {
  rows.value[index]![side] = value
  emit('change', serialize(rows.value))
}

// remove 删除一行并写回
function remove(index: number): void {
  rows.value.splice(index, 1)
  emit('change', serialize(rows.value))
}
</script>

<template>
  <AppendRows :rows="rows" :add-label="addLabel" @add="rows.push(['', ''])" @remove="remove">
    <template #left="{ row, index }">
      <UiSelect
        v-if="leftOptions"
        :model-value="row[0]"
        :class="fieldClass"
        :aria-label="leftPlaceholder"
        @update:model-value="update(index, 0, String($event))"
      >
        <option value="" disabled>{{ leftPlaceholder }}</option>
        <option
          v-for="option in withCurrent(leftOptions, row[0])"
          :key="option.value"
          :value="option.value"
        >
          {{ option.label }}
        </option>
      </UiSelect>
      <input
        v-else
        :value="row[0]"
        :class="fieldClass"
        :placeholder="leftPlaceholder"
        :aria-label="leftPlaceholder"
        autocomplete="off"
        spellcheck="false"
        @input="update(index, 0, ($event.target as HTMLInputElement).value)"
        @blur="update(index, 0, ($event.target as HTMLInputElement).value.trim())"
      />
    </template>
    <template #right="{ row, index }">
      <UiSelect
        :model-value="row[1]"
        :class="fieldClass"
        :aria-label="rightPlaceholder"
        @update:model-value="update(index, 1, String($event))"
      >
        <option value="" disabled>{{ rightPlaceholder }}</option>
        <option
          v-for="option in withCurrent(rightOptions, row[1])"
          :key="option.value"
          :value="option.value"
        >
          {{ option.label }}
        </option>
      </UiSelect>
    </template>
  </AppendRows>
</template>
