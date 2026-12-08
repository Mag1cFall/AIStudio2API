<script setup lang="ts">
import { ref, watch } from 'vue'
import { useI18n } from '@/i18n'
import UiSelect from './UiSelect.vue'

const props = defineProps<{ id: string; inputClass: string }>()
const model = defineModel<string>({ required: true })

const { t } = useI18n()
const units: Record<string, number> = {
  h: 3600,
  m: 60,
  s: 1,
  ms: 1e-3,
  us: 1e-6,
  µs: 1e-6,
  ns: 1e-9,
}

// seconds 把 Go 时长（如 2m0s、1h30m、500ms）换算为秒
function seconds(value: string): number {
  return [...value.matchAll(/(\d+(?:\.\d+)?)(ms|us|µs|ns|h|m|s)/g)].reduce(
    (total, [, amount, unit]) => total + Number(amount) * units[unit!]!,
    0,
  )
}

// formatAmount 把秒数按当前单位格式化为编辑框文字，换算不出整数时保留精确小数不改写原值
function formatAmount(totalSeconds: number, currentUnit: 'm' | 's'): string {
  const value = totalSeconds / units[currentUnit]!
  return Number.isInteger(value) ? String(value) : String(Number(value.toFixed(4)))
}

// unit 是编辑时使用的单位，初始为整分钟时用分钟，否则用秒
const unit = ref<'m' | 's'>(seconds(model.value) > 0 && seconds(model.value) % 60 === 0 ? 'm' : 's')
// draft 是输入框当前文字，允许暂时清空或键入非法值而不破坏已保存时长
const draft = ref(formatAmount(seconds(model.value), unit.value))

watch(
  () => model.value,
  (next) => {
    const parsed = Number(draft.value)
    const nextSeconds = seconds(next)
    if (
      draft.value.trim() === '' ||
      !Number.isFinite(parsed) ||
      Math.abs(parsed * units[unit.value]! - nextSeconds) > 1e-4
    ) {
      draft.value = formatAmount(nextSeconds, unit.value)
    }
  },
)

// onInput 在键入合法正数时立即写回 Go 时长，空值与非正数不写入
function onInput(raw: string): void {
  draft.value = raw
  if (raw.trim() === '') return
  const parsed = Number(raw)
  if (!Number.isFinite(parsed) || parsed <= 0) return
  if (unit.value === 'm' && !Number.isInteger(parsed)) {
    const total = Math.round(parsed * 60)
    if (total > 0) model.value = `${total}s`
    return
  }
  model.value = `${parsed}${unit.value}`
}

// onBlur 在失焦时把空值或非正数恢复为当前合法时长
function onBlur(): void {
  draft.value = formatAmount(seconds(model.value), unit.value)
}

// changeUnit 只切换显示单位，不改写已保存时长
function changeUnit(next: 'm' | 's'): void {
  unit.value = next
  draft.value = formatAmount(seconds(model.value), next)
}
</script>

<template>
  <div class="flex gap-2">
    <div class="min-w-0 flex-1">
      <input
        :id="props.id"
        type="number"
        min="1"
        :step="unit === 'm' ? 'any' : '1'"
        :value="draft"
        :class="inputClass"
        @input="onInput(($event.target as HTMLInputElement).value)"
        @blur="onBlur"
      />
    </div>
    <div class="w-28 shrink-0">
      <UiSelect
        :model-value="unit"
        :class="inputClass"
        :aria-label="t('settings.timeUnit')"
        @update:model-value="changeUnit($event as 'm' | 's')"
      >
        <option value="s">{{ t('settings.unitSeconds') }}</option>
        <option value="m">{{ t('settings.unitMinutes') }}</option>
      </UiSelect>
    </div>
  </div>
</template>
