<script setup lang="ts">
import { computed, nextTick, ref } from 'vue'
import { useI18n } from '@/i18n'
import { reducedMotion, standardDuration, standardEasing } from '@/motion'
import QuotaDetailsHead from './QuotaDetailsHead.vue'
import { groupsOf, share, type Detail, type Group, type Row } from './quotaRows'
import { useQuotaText } from './quotaText'

// QuotaDetails 是展开后的明细：按什么时候能用分栏，栏头写时间与数量，栏里是账户或模型
const props = defineProps<{ row: Row; view: 'model' | 'account'; now: number }>()
const { t } = useI18n()
const { at, back, hint, integer, nameTip, rough, shortNames } = useQuotaText()

const groups = computed(() => groupsOf(props.row.details))
const name = computed(() => shortNames(props.row.details))

// columnClasses 依次是一栏内排一列、两列、三列时的栅格
const columnClasses = [
  '',
  'grid grid-cols-1 gap-x-8 @3xl:grid-cols-2',
  'grid grid-cols-1 gap-x-10 @md:grid-cols-2 @3xl:grid-cols-3',
]
// 已用次数随时可见。需要同时显示剩余或恢复时间时，给每一行留足宽度。
function columnsOf(group: Group): 1 | 2 | 3 {
  if (groups.value.length === 1) return 3
  if (groups.value.length > 2) return 1
  return group.status === 'available' && !counted(group) ? 2 : 1
}
// headCells 是写“剩余”的栏头列数，没有露出的行或不写剩余次数时为 0
const headCells = (group: Group) =>
  counted(group) ? Math.min(columnsOf(group), shown(group).length) : 0
// headClass 是栏头第 column 列的显示条件，与 columnClasses 的断点一致
function headClass(group: Group, column: number): string {
  if (headCells(group) === 0) return 'col-span-full flex'
  if (column === 1) return 'flex'
  return column === 2 && columnsOf(group) === 3 ? 'hidden @md:flex' : 'hidden @3xl:flex'
}

// opened 是点开“+N”后列出全部内容的栏
const opened = ref(new Set<Detail['status']>())
// limit 是一栏先露出的个数：四行，只有一栏时六行
const limit = (group: Group) => columnsOf(group) * (groups.value.length === 1 ? 6 : 4)

// 按账户查看时直接列出每个模型，未使用的也能查看单号上限。
function shown(group: Group): Detail[] {
  if (props.view === 'account' || opened.value.has(group.status)) return group.items
  return group.items.length <= limit(group) ? group.items : group.items.slice(0, limit(group) - 1)
}

// reveal 列出一栏的全部内容，高度平滑过渡
async function reveal(group: Group, event: MouseEvent): Promise<void> {
  const list = (event.currentTarget as HTMLElement).closest('ul')!
  const from = list.offsetHeight
  opened.value = new Set([...opened.value, group.status])
  await nextTick()
  if (reducedMotion()) return
  list.animate(
    { height: [`${from}px`, `${list.offsetHeight}px`], overflowY: ['hidden', 'hidden'] },
    { duration: standardDuration, easing: standardEasing },
  )
}

// together 判断一栏的恢复时刻写出来都相同，时刻写在栏头，否则各行自己写
const together = (group: Group) =>
  new Set(group.items.map((item) => at(item.until, props.now))).size === 1

function title(group: Group): string {
  if (group.status === 'available') return t('quota.now')
  if (group.status === 'unavailable') return props.row.state || t('quota.needsAction')
  return together(group) ? back(group.items[0]!.until, props.now) : t(group.label)
}

// counted 判断一栏右侧写剩余次数：可用的，与同一时刻恢复的冷却账户，其中有知道上限的
const counted = (group: Group) =>
  (group.status === 'available' || (group.status === 'cooling' && together(group))) &&
  group.items.some((item) => item.remaining)

// unknownTip 说明一个剩余为什么不知道
const unknownTip = (item: Detail) =>
  [
    hint(item),
    t(props.view === 'model' && props.row.exhausted > 0 ? 'quota.capNotGiven' : 'quota.capNone'),
  ].join('\n')

// 已用次数单独展示，恢复时间相同时仍只在栏头写一次。
function note(group: Group, item: Detail): string {
  if (item.until > 0) return together(group) ? '' : at(item.until, props.now)
  return props.view === 'model' ? item.reason : ''
}
</script>

<template>
  <div class="@container border-t border-line/60 bg-canvas/60 py-3 pr-4 pl-9.5 text-xs">
    <QuotaDetailsHead class="pb-3" :row="row" :view="view" :now="now" />
    <div class="flex flex-wrap gap-x-6 gap-y-4">
      <section
        v-for="group in groups"
        :key="group.status"
        class="min-w-0 basis-full @md:basis-[calc(50%-0.75rem)] @3xl:basis-0"
        :class="[
          group.status === 'available' ? '@3xl:grow-[1.45]' : '@3xl:grow',
          groups.length === 1 ? 'grow' : '',
        ]"
        :data-status="group.status"
      >
        <h4
          class="border-b border-line/60 pb-2 whitespace-nowrap text-gray-500"
          :class="columnClasses[columnsOf(group) - 1]"
        >
          <span
            v-for="column in headCells(group) || 1"
            :key="column"
            class="min-w-0 items-center gap-1.5"
            :class="headClass(group, column)"
          >
            <template v-if="column === 1">
              <span class="size-2 shrink-0 rounded-full" :class="group.color"></span>
              <span v-tooltip.overflow="title(group)" class="truncate">{{ title(group) }}</span>
              <span class="text-gray-200 tabular-nums">{{ integer(group.items.length) }}</span>
            </template>
            <span v-if="headCells(group)" class="ml-auto pl-1">{{ t('quota.left') }}</span>
          </span>
        </h4>
        <ul
          class="pt-1 sm:max-h-69 sm:overflow-y-auto"
          :class="columnClasses[columnsOf(group) - 1]"
        >
          <li
            v-for="item in shown(group)"
            :key="item.key"
            class="@container flex min-h-8 flex-wrap items-center justify-end gap-x-2 gap-y-0.5 py-1"
          >
            <span
              v-tooltip="nameTip(item)"
              class="min-w-0 flex-1 basis-28 truncate text-gray-200"
              >{{ name(item) }}</span
            >
            <span
              v-tooltip="hint(item)"
              class="shrink-0 whitespace-nowrap text-gray-400 tabular-nums"
            >
              {{ t('quota.used') }}
              <span class="font-medium text-gray-200">{{ integer(item.requests) }}</span>
              <span v-if="view === 'account' && item.forecast" class="ml-2 text-blue-300"
                >{{ t('quota.predicted') }} ≈{{ integer(item.forecast.value) }}</span
              >
              <template v-else-if="view === 'account' && item.reqCap">
                / {{ item.reqCap.estimated || item.reqCap.since ? '≈' : ''
                }}{{ integer(item.reqCap.value) }}
              </template>
            </span>
            <span v-if="counted(group)" class="flex shrink-0 items-center gap-2">
              <template v-if="item.remaining">
                <span
                  v-if="item.status === 'available'"
                  class="h-1 w-8 shrink-0 overflow-hidden rounded-full bg-raised @min-[21rem]:w-16"
                  ><span
                    class="block h-full rounded-full bg-green-500"
                    :style="{ width: `${share(item)! * 100}%` }"
                  ></span
                ></span>
                <span v-tooltip="hint(item)" class="min-w-8 text-right text-gray-200 tabular-nums"
                  >{{ item.forecast ? '≈' : '' }}{{ rough(item.remaining.count) }}</span
                >
              </template>
              <span v-else v-tooltip="unknownTip(item)" class="text-gray-500">{{
                t('quota.unknown')
              }}</span>
            </span>
            <span v-else-if="note(group, item)" class="shrink-0 text-gray-500 tabular-nums">{{
              note(group, item)
            }}</span>
          </li>
          <li v-if="shown(group).length < group.items.length">
            <button
              type="button"
              class="flex h-8 items-center text-gray-500 tabular-nums hover:text-gray-200"
              @click="reveal(group, $event)"
            >
              +{{ integer(group.items.length - shown(group).length) }}
            </button>
          </li>
        </ul>
      </section>
    </div>
  </div>
</template>
