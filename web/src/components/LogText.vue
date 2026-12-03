<script lang="ts">
// LogText 所有实例共享同一个 ResizeObserver 与单帧读写分离批处理队列，避免 N 行各自创建观察器与交错读写引发 N 次强制同步布局
interface MeasureEntry {
  read: () => boolean
  apply: () => void
}

const entries = new Map<Element, MeasureEntry>()
const queued = new Set<MeasureEntry>()
let flushFrame = 0
let sharedResize: ResizeObserver | undefined

function flushMeasures(): void {
  flushFrame = 0
  if (queued.size === 0) return
  const batch = [...queued]
  queued.clear()
  // 先统一读完所有待测行的布局尺寸，再统一写入响应式状态，整个队列最多触发一次布局
  const overflowed: MeasureEntry[] = []
  for (const item of batch) {
    if (item.read()) overflowed.push(item)
  }
  for (const item of overflowed) item.apply()
}

function scheduleMeasure(item: MeasureEntry): void {
  queued.add(item)
  if (flushFrame === 0) flushFrame = requestAnimationFrame(flushMeasures)
}

function getSharedResize(): ResizeObserver {
  if (sharedResize === undefined) {
    sharedResize = new ResizeObserver((list) => {
      for (const entry of list) {
        const item = entries.get(entry.target)
        if (item !== undefined) queued.add(item)
      }
      if (queued.size > 0 && flushFrame === 0) flushFrame = requestAnimationFrame(flushMeasures)
    })
  }
  return sharedResize
}
</script>

<script setup lang="ts">
import { computed, onMounted, onUnmounted, useTemplateRef, watch } from 'vue'
import { useClampToggle } from '@/clamp'
import { useI18n } from '@/i18n'
import { formatLogDuration, isBlockField, logDuration } from '@/logs'
import type { AdminLog } from '@/types'
import LogLine, { useLogLineText } from './LogLine.vue'
import UiDisclosure from './UiDisclosure.vue'

const props = defineProps<{ entry: AdminLog }>()
const { locale } = useI18n()
const formatLine = useLogLineText()
// open 是是否显示全文，由日志页按行保存
const open = defineModel<boolean>('open', { required: true })
// clipped 是折叠时是否截掉过内容，由日志页按行保存
const clipped = defineModel<boolean>('clipped', { required: true })
const root = useTemplateRef<HTMLElement>('root')
const body = useTemplateRef<HTMLElement>('body')
const main = useTemplateRef<HTMLElement>('main')
const reason = useTemplateRef<HTMLElement>('reason')
// hasBlock 判断日志是否带有另起一行的错误或原因字段
const hasBlock = computed(() => props.entry.fields?.some(isBlockField) ?? false)
// blockCount 是错误或原因等长字段的数量
const blockCount = computed(() => props.entry.fields?.filter(isBlockField).length ?? 0)
// clamped 是消息当前是否折叠，收起过渡结束后才折叠；带原因与无原因的行收起时都最多两行
const clamped = useClampToggle(body, open, 2)
// duration 是日志的耗时，显示在行尾
const duration = computed(() => {
  const ms = logDuration(props.entry)
  return ms === undefined ? '' : formatLogDuration(ms, locale.value)
})
const mainTooltip = computed(() =>
  hasBlock.value ? formatLine(props.entry, { part: 'inline', duration: false }) : '',
)
const reasonTooltip = computed(() =>
  hasBlock.value ? formatLine(props.entry, { message: false, part: 'block' }) : '',
)
const fullTooltip = computed(() =>
  hasBlock.value ? '' : formatLine(props.entry, { duration: false }),
)

// readOverflow 只读 DOM 尺寸判断是否溢出，不触发写操作
function readOverflow(): boolean {
  if (clipped.value || !clamped.value) return false
  if (hasBlock.value) {
    if (
      blockCount.value > 1 ||
      mainTooltip.value.includes('\n') ||
      reasonTooltip.value.includes('\n')
    )
      return true
    const mainEl = main.value!
    const reasonEl = reason.value!
    return (
      mainEl.scrollWidth > mainEl.clientWidth ||
      reasonEl.scrollWidth > reasonEl.clientWidth ||
      reasonEl.scrollHeight > reasonEl.clientHeight + 1
    )
  }
  const element = body.value!
  return element.scrollHeight > element.clientHeight + 1
}

let observedEl: Element | null = null
function stopObserving(): void {
  if (observedEl === null) return
  entries.delete(observedEl)
  sharedResize?.unobserve(observedEl)
  observedEl = null
}

const measureEntry: MeasureEntry = {
  read: readOverflow,
  apply: () => {
    clipped.value = true
    stopObserving()
  },
}

onMounted(() => {
  if (clipped.value) return
  if (
    hasBlock.value &&
    (blockCount.value > 1 || mainTooltip.value.includes('\n') || reasonTooltip.value.includes('\n'))
  ) {
    clipped.value = true
    return
  }
  const el = root.value!
  observedEl = el
  entries.set(el, measureEntry)
  getSharedResize().observe(el)
  scheduleMeasure(measureEntry)
})
onUnmounted(() => {
  queued.delete(measureEntry)
  stopObserving()
})
watch(locale, () => {
  if (!clipped.value) scheduleMeasure(measureEntry)
})
</script>

<template>
  <div ref="root" class="log-op log-text">
    <UiDisclosure v-if="clipped" v-model="open" />
    <div
      v-if="hasBlock"
      ref="body"
      class="log-op-main log-text-body log-text-split"
      :class="{ 'log-text-clamped': clamped }"
    >
      <div ref="main" v-tooltip.overflow="mainTooltip" class="log-text-main">
        <LogLine :entry="entry" part="inline" :duration="false" title />
      </div>
      <div ref="reason" v-tooltip.overflow="reasonTooltip" class="log-text-reason">
        <LogLine :entry="entry" :message="false" part="block" />
      </div>
    </div>
    <span
      v-else
      ref="body"
      v-tooltip.overflow="fullTooltip"
      class="log-op-main log-text-body"
      :class="{ 'log-text-clamp': clamped }"
      :style="{ '--log-lines': 2 }"
      ><LogLine :entry="entry" :duration="false" title
    /></span>
    <span class="log-op-duration">{{ duration }}</span>
  </div>
</template>

<style scoped>
.log-text-body {
  grid-column: 2 / 4;
}
.log-text-clamp {
  display: -webkit-box;
  overflow: hidden;
  -webkit-box-orient: vertical;
  -webkit-line-clamp: var(--log-lines);
  line-clamp: var(--log-lines);
}
.log-text-clamped .log-text-main,
.log-text-clamped .log-text-reason {
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.log-text-clamped .log-text-reason :deep(.log-field-block) {
  display: inline;
  margin-inline-end: 8px;
}
</style>
