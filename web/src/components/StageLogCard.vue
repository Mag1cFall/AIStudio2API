<script setup lang="ts">
import { computed } from 'vue'
import { useI18n, type TranslationKey } from '@/i18n'
import {
  formatLogDuration,
  isBlockField,
  logDuration,
  type LogRow,
  type LogStageState,
} from '@/logs'
import LogLine, { useLogLineText } from './LogLine.vue'
import UiCollapse from './UiCollapse.vue'
import UiDisclosure from './UiDisclosure.vue'

const props = defineProps<{ row: LogRow }>()
const { t, locale, logText } = useI18n()
const formatLine = useLogLineText()
const stage = computed(() => props.row.stage!)
// open 是步骤列表是否展开，由日志页按行保存
const open = defineModel<boolean>('open', { required: true })

const stateKeys: Record<LogStageState, TranslationKey> = {
  running: 'state.running',
  completed: 'state.completed',
  failed: 'state.failed',
  cancelled: 'state.cancelled',
}

const progress = computed(() =>
  stage.value.steps > 0 ? `${stage.value.step}/${stage.value.steps}` : '',
)
const latest = computed(() => props.row.events.at(-1)!)
const ended = computed(() => stage.value.state !== 'running')
const blocks = computed(() => latest.value.fields?.some(isBlockField) ?? false)
const duration = computed(() => {
  const ms = logDuration(latest.value)
  return ms === undefined ? '' : formatLogDuration(ms, locale.value)
})
const mainTooltip = computed(() =>
  [
    logText(stage.value.name),
    ended.value && progress.value ? progress.value : '',
    formatLine(latest.value, { message: !ended.value, part: 'inline', duration: false }),
  ]
    .filter(Boolean)
    .join(' '),
)
const blocksTooltip = computed(() =>
  blocks.value ? formatLine(latest.value, { message: false, part: 'block' }) : '',
)
</script>

<template>
  <div class="log-op log-op-stage">
    <UiDisclosure v-model="open" />
    <span class="log-state" :class="`log-state-${stage.state}`">{{
      stage.state === 'running' && progress ? progress : t(stateKeys[stage.state])
    }}</span>
    <span
      v-tooltip.overflow="mainTooltip"
      class="log-op-main"
      :class="blocks ? 'stage-main-single' : 'stage-main-clamp'"
      ><strong class="log-op-title">{{ logText(stage.name) }}</strong
      ><span v-if="ended && progress" class="stage-progress">{{ progress }}</span
      ><span class="stage-detail"
        ><LogLine :entry="latest" :message="!ended" part="inline" :duration="false" /></span
    ></span>
    <span class="log-op-duration">{{ duration }}</span>
    <p v-if="blocks" v-tooltip.overflow="blocksTooltip" class="log-op-row stage-blocks">
      <LogLine :entry="latest" :message="false" part="block" />
    </p>
    <UiCollapse class="log-op-row log-op-detail" :open="open">
      <ol class="stage-timeline">
        <li v-for="(event, index) in row.events" :key="index">
          <time class="font-mono">{{
            new Date(event.time).toLocaleTimeString(locale, { hour12: false })
          }}</time>
          <span><LogLine :entry="event" /></span>
        </li>
      </ol>
    </UiCollapse>
  </div>
</template>

<style scoped>
.log-op-title {
  margin-inline-end: 8px;
}
.stage-progress {
  margin-inline-end: 8px;
  color: var(--color-gray-500);
  font-variant-numeric: tabular-nums;
}
.stage-main-single {
  display: block;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.stage-main-clamp {
  display: -webkit-box;
  overflow: hidden;
  -webkit-box-orient: vertical;
  -webkit-line-clamp: 2;
  line-clamp: 2;
}
.stage-detail :deep(.log-line-message) {
  color: var(--color-gray-300);
}
.stage-blocks {
  overflow: hidden;
  margin: 0;
  border-top: 2px solid transparent;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.stage-blocks :deep(.log-field-block) {
  display: inline;
  margin-inline-end: 8px;
}
/* stage-timeline 从行首开始，左边线对齐展开箭头的中线 */
.stage-timeline {
  border-left: 1px solid var(--color-line);
  padding-left: 12px;
  margin: 4px 0 4px 9px;
}
.stage-timeline li {
  display: flex;
  align-items: baseline;
  gap: 12px;
  margin-bottom: 4px;
}
.stage-timeline time {
  flex-shrink: 0;
  color: var(--color-gray-500);
  font-variant-numeric: tabular-nums;
}
.stage-timeline span {
  min-width: 0;
  white-space: pre-wrap;
  overflow-wrap: anywhere;
}
</style>
