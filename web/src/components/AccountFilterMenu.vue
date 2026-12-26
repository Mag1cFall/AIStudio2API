<script setup lang="ts">
import { computed } from 'vue'
import { useI18n } from '@/i18n'
import type { Account } from '@/types'
import FilterMenu from './FilterMenu.vue'
import { tierBadgeClass } from './ImportFilterBar.vue'

defineOptions({ inheritAttrs: false })

const props = defineProps<{
  accounts: Account[]
  selected: string[]
  // 仅模型绑定使用。未指定时保留其他账户菜单原有的全选语义。
  autoAccountIds?: string[] | undefined
  disabled?: boolean
  // field 表示触发器使用表单下拉框的样式
  field?: boolean
  // noneLabel 与 clearLabel 是未选账户时的按钮文字与清除选择的文字，默认表示可用全部账户
  noneLabel?: string
  clearLabel?: string
  // mark 返回账户名称后的标记文字与悬停说明，没有标记时返回 undefined
  mark?: (id: string) => { text: string; tip: string } | undefined
}>()
const emit = defineEmits<{ change: [ids: string[]] }>()

const { t } = useI18n()

const byID = computed(() => new Map(props.accounts.map((account) => [account.id, account])))

function label(id: string): string {
  return byID.value.get(id)?.label ?? id
}

function tier(id: string): string {
  const value = byID.value.get(id)?.benefit_tier ?? ''
  return value === 'Unknown' ? '' : value
}

function note(id: string): string {
  return byID.value.get(id)?.note ?? ''
}

function keywords(id: string): string {
  return [label(id), tier(id), note(id)].join(' ')
}

const options = computed(() => {
  const eligible = props.autoAccountIds
  if (!eligible) return props.accounts.map((account) => account.id)
  return eligible.filter((id) => {
    const account = byID.value.get(id)
    return account?.enabled && ['Pro', 'Ultra'].includes(account.benefit_tier)
  })
})
const automatic = computed(() => props.autoAccountIds !== undefined && !props.selected.length)
const checked = computed(() => {
  if (automatic.value) return options.value
  if (!props.autoAccountIds) return props.selected
  return props.selected.filter((id) => options.value.includes(id))
})
const triggerLabel = computed(() => {
  if (automatic.value)
    return t('models.autoAccounts').replace('{count}', String(checked.value.length))
  if (checked.value.length) return label(checked.value[0]!)
  if (props.autoAccountIds) return t('models.noEligibleAccounts')
  return props.noneLabel ?? t('settings.keyAccountsAll')
})
const triggerBadge = computed(() =>
  !automatic.value && checked.value.length > 1 ? '+' + (checked.value.length - 1) : '',
)
const resetLabel = computed(() => {
  if (automatic.value) return ''
  if (props.autoAccountIds) return t('models.restoreAccounts')
  return props.clearLabel ?? t('settings.keyAccountsClear')
})
</script>

<template>
  <FilterMenu
    v-bind="$attrs"
    :field="field"
    :label="triggerLabel"
    :badge="triggerBadge"
    :options="options"
    :selected="checked"
    :format="keywords"
    :search-label="t('settings.accountSearch')"
    :empty-label="
      autoAccountIds && !options.length ? t('models.noEligibleAccounts') : t('settings.accountNone')
    "
    :clear-label="resetLabel"
    :has-binding="selected.length > 0"
    :disabled="disabled"
    @change="emit('change', $event)"
  >
    <template #option="{ value }">
      <span class="min-w-0 flex-1">
        <span class="flex min-w-0 items-center gap-1.5">
          <span v-tooltip.overflow="label(value)" class="min-w-0 truncate">{{ label(value) }}</span>
          <span
            v-if="tier(value)"
            class="shrink-0 rounded border px-1.5 text-xs font-medium"
            :class="tierBadgeClass(tier(value))"
            >{{ tier(value) }}</span
          >
          <span
            v-if="props.mark?.(value)"
            v-tooltip="props.mark!(value)!.tip"
            class="shrink-0 text-xs text-gray-500"
            >{{ props.mark!(value)!.text }}</span
          >
        </span>
        <span
          v-if="note(value)"
          v-tooltip.overflow="note(value)"
          class="mt-0.5 block truncate text-gray-500"
          >{{ note(value) }}</span
        >
      </span>
    </template>
  </FilterMenu>
</template>
