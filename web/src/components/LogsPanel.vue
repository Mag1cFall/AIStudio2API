<script setup lang="ts">
import { computed, nextTick, onActivated, onMounted, onUnmounted, reactive, ref, watch } from 'vue'
import { useI18n, type TranslationKey } from '@/i18n'
import { clearSearchOnEscape } from '@/keyboard'
import type { AdminLog } from '@/types'
import UiIcon from './UiIcon.vue'
import UiSelect, { keepSelected } from './UiSelect.vue'
import RequestLogCard from './RequestLogCard.vue'
import StageLogCard from './StageLogCard.vue'
import LogText from './LogText.vue'
import { groupLogs, requestSources, type LogRow } from '@/logs'
import { reducedMotion, standardEase, type CollapseResize } from '@/motion'
import { useQueryParam, useQueryText } from '@/url'

const props = defineProps<{
  logs: AdminLog[]
}>()

defineEmits<{
  clear: []
}>()

const { t, logText, locale } = useI18n()
const levels = ['ALL', 'INFO', 'WARN', 'ERROR'] as const
const level = useQueryParam('level', levels, 'ALL')
const source = useQueryText('source', 'ALL')
const search = useQueryText('q')
const autoScroll = ref(true)
const output = ref<HTMLElement>()
// levelRuler 叠放三个级别文字，宽度为当前语言最宽的级别文字
const levelRuler = ref<HTMLElement>()
// levelWidth 是级别列宽度，单位 px；页面停用时观察到的 0 宽度不记录
const levelWidth = ref(0)
const levelResize = new ResizeObserver(([entry]) => {
  const width = Math.ceil(entry!.borderBoxSize[0]!.inlineSize)
  if (width > 0) levelWidth.value = width
})
watch(levelRuler, (element) => {
  levelResize.disconnect()
  if (element) levelResize.observe(element)
})
// customSourceWidth 是用户手动调整后的来源列宽度，未调整时为 null 并由容器宽度自适应
const customSourceWidth = ref<number | null>(null)
const resizingSource = ref(false)
const minSourceWidth = 96
// metricsWidth 是一行放下请求指标所需的消息列宽度，单位 px
const metricsWidth = 694
// messageMinWidth 是拖动来源列时保留给消息列的最小宽度，单位 px
const messageMinWidth = 360
// outputWidth 是日志区的 clientWidth，outputHeight 是可视高度，由尺寸观察在每次布局之后记录
const outputWidth = ref(0)
const outputHeight = ref(800)
// maxSourceWidth 返回来源列可拖到的最大宽度：当前日志区宽度减去时间、级别、列间距与消息列保留的宽度
function maxSourceWidth(): number {
  return Math.max(minSourceWidth, outputWidth.value - 200 - messageMinWidth)
}

// currentSourceWidth 返回当前生效的来源列像素宽度，用于读屏属性与拖动起点
const currentSourceWidth = computed(() => customSourceWidth.value ?? fittedSourceWidth())
// outputResize 在布局之后记录日志区宽度与高度，页面停用时观察到的 0 宽度不记录；宽度变化时清空已缓存行高以重新测量折行高度
const outputResize = new ResizeObserver(() => {
  const el = output.value
  if (!el || el.clientWidth === 0) return
  const widthChanged = outputWidth.value > 0 && outputWidth.value !== el.clientWidth
  outputWidth.value = el.clientWidth
  if (el.clientHeight > 0) outputHeight.value = el.clientHeight
  if (widthChanged && rowHeights.size > 0) {
    rowHeights.clear()
    syncRowHeights()
  }
})
let resizeStartX = 0
let resizeStartWidth = 0

// sources 是日志中出现过的来源与当前选中的来源，来源集合不变时沿用原数组，来源下拉不随每批日志重新渲染
const sources = computed<string[]>((previous) => {
  const next = keepSelected(
    Array.from(new Set(props.logs.map((entry) => entry.source).filter(Boolean))).sort(),
    source.value,
    'ALL',
  )
  return previous?.length === next.length && previous.every((item, index) => item === next[index])
    ? previous
    : next
})

// sourceKeys 是服务自身各来源的显示文案键，其余来源为账户名
const sourceKeys: Partial<Record<string, TranslationKey>> = {
  service: 'logs.sources.service',
  auth: 'logs.sources.auth',
  request: 'logs.sources.request',
}

// sourceName 返回来源的显示名
function sourceName(source: string): string {
  const key = sourceKeys[source]
  return key === undefined ? source : t(key)
}

// sourceLabel 是来源列文字，请求卡片依次列出用到的账户
function sourceLabel(row: LogRow): string {
  return row.entry.request
    ? requestSources(row).map(sourceName).join(' → ')
    : sourceName(row.entry.source)
}

// matchText 判断文字的原文或界面语言译文是否含搜索词
function matchText(text: string, query: string): boolean {
  return text.toLowerCase().includes(query) || logText(text).toLowerCase().includes(query)
}

function matchLog(entry: AdminLog, query: string): boolean {
  if (matchText(entry.message, query)) return true
  if (entry.source.toLowerCase().includes(query)) return true
  if (sourceName(entry.source).toLowerCase().includes(query)) return true
  if (entry.event.toLowerCase().includes(query)) return true
  if (entry.stage && matchText(entry.stage.name, query)) return true
  for (const field of entry.fields ?? []) {
    if (matchText(field.value, query)) return true
    const label = t(`logs.field.${field.key}` as TranslationKey) ?? field.key
    if (label.toLowerCase().includes(query)) return true
  }
  if (entry.request) {
    const req = entry.request
    if (req.id.toLowerCase().includes(query)) return true
    if (req.model?.toLowerCase().includes(query)) return true
    if (req.path?.toLowerCase().includes(query)) return true
    if (req.status !== undefined && String(req.status).includes(query)) return true
    if (req.error?.toLowerCase().includes(query)) return true
    if (req.error && logText(req.error).toLowerCase().includes(query)) return true
    if (req.finish_reason?.toLowerCase().includes(query)) return true
  }
  return false
}

// previousRows 是上次分组的行，事件不变的行沿用原对象，未变化的行不重新渲染
let previousRows = new Map<string, LogRow>()
const rows = computed(() => {
  const next = groupLogs(props.logs, previousRows)
  previousRows = new Map(next.map((row) => [row.key, row]))
  return next
})
// filteredLogs 按级别、来源与搜索筛选日志行，请求卡片的警告、错误与搜索和阶段卡片的任一步骤命中即显示，请求卡片的信息按最终级别筛选
const filteredLogs = computed(() => {
  const query = search.value.trim().toLowerCase()
  return rows.value.filter(({ entry, events, stage }) => {
    const levelEvents = level.value === 'INFO' && !stage ? [entry] : events
    return (
      (level.value === 'ALL' || levelEvents.some((event) => event.level === level.value)) &&
      (source.value === 'ALL' || events.some((event) => event.source === source.value)) &&
      (query === '' || events.some((event) => matchLog(event, query)))
    )
  })
})

const displayLimit = ref(200)
// pinnedKey 自动滚动关闭时固定为窗口首行的日志行，新日志只追加在末尾
const pinnedKey = ref<string>()
const firstVisible = computed(() => {
  const list = filteredLogs.value
  if (pinnedKey.value !== undefined)
    return Math.max(
      0,
      list.findIndex((row) => row.key === pinnedKey.value),
    )
  return Math.max(0, list.length - displayLimit.value)
})
const visibleLogs = computed(() => filteredLogs.value.slice(firstVisible.value))

// 虚拟窗口：超过 virtualThreshold 行时只挂载视口附近行，避免首屏与长日志 DOM 爆炸
const virtualThreshold = 60
const estimatedRowHeight = 32
const virtualOverscan = 14
// rowHeights 是已测量行的精确设备像素对齐高度，单位 CSS px；条目比当前列表多出 1000 条时删去已不在列表中的行
const rowHeights = new Map<string, number>()
const rowHeightsVersion = ref(0)
const scrollTop = ref(0)
// measuredDpr 记录当前行高缓存对应的设备像素比，缩放比变化时清空重测
let measuredDpr = 0
// animatingRows 记录正在执行展开或收起过渡的行及其清理定时器，过渡期间不覆盖行高缓存
const animatingRows = new Map<string, number>()

// snapDevPx 把 CSS 像素值对齐到当前设备像素比的整数设备像素
function snapDevPx(px: number): number {
  const dpr = window.devicePixelRatio || 1
  return Math.round(px * dpr) / dpr
}

// scheduleRowRemeasure 在展开或收起过渡结束后重新测量行高，过渡期间屏蔽该行的高度写入
function scheduleRowRemeasure(key: string, duration: number): void {
  const prev = animatingRows.get(key)
  if (prev !== undefined) window.clearTimeout(prev)
  if (duration <= 0) {
    animatingRows.delete(key)
    void nextTick(syncRowHeights)
    return
  }
  const timer = window.setTimeout(() => {
    animatingRows.delete(key)
    syncRowHeights()
  }, duration + 50)
  animatingRows.set(key, timer)
}

// virtualState 计算视口可见区间及上下占位高度，仅在超出阈值时启用
const virtualState = computed(() => {
  const list = visibleLogs.value
  const n = list.length
  if (n <= virtualThreshold) {
    return {
      rows: list,
      topSpacer: 0,
      bottomSpacer: 0,
      virtual: false,
    }
  }
  // 依赖版本号使测量更新后重新计算占位
  void rowHeightsVersion.value
  const viewH = Math.max(400, outputHeight.value)
  if (autoScroll.value) {
    // 跟随末尾时从最后一行倒推填满视口 + overscan
    let acc = 0
    const targetH = viewH + virtualOverscan * estimatedRowHeight
    let start = n
    while (start > 0 && acc < targetH) {
      start--
      acc += rowHeights.get(list[start]!.key) ?? estimatedRowHeight
    }
    let topSpacer = 0
    for (let i = 0; i < start; i++) topSpacer += rowHeights.get(list[i]!.key) ?? estimatedRowHeight
    return {
      rows: list.slice(start),
      topSpacer: snapDevPx(topSpacer),
      bottomSpacer: 0,
      virtual: true,
    }
  }
  // 自由滚动时按累计高度计算视口可见区间
  const offsets = new Float64Array(n + 1)
  for (let i = 0; i < n; i++) {
    offsets[i + 1] = offsets[i]! + (rowHeights.get(list[i]!.key) ?? estimatedRowHeight)
  }
  const totalH = offsets[n]!
  const top = Math.max(0, scrollTop.value)
  const bottom = top + viewH
  // 二分查找首行
  let lo = 0
  let hi = n
  while (lo < hi) {
    const mid = (lo + hi) >>> 1
    if (offsets[mid + 1]! <= top) lo = mid + 1
    else hi = mid
  }
  const start = Math.max(0, lo - virtualOverscan)
  let end = lo
  while (end < n && offsets[end]! < bottom) end++
  end = Math.min(n, end + virtualOverscan)
  return {
    rows: list.slice(start, end),
    topSpacer: snapDevPx(offsets[start]!),
    bottomSpacer: snapDevPx(Math.max(0, totalH - offsets[end]!)),
    virtual: true,
  }
})

let heightMeasureFrame = 0
// syncRowHeights 在绘制后批量读取当前已渲染行的真实高度，更新估算缓存；自由滚动时以视口内第一行为锚点补偿滚动位置，屏幕上已有的行不移动
function syncRowHeights(): void {
  if (!virtualState.value.virtual) return
  if (heightMeasureFrame !== 0) return
  heightMeasureFrame = requestAnimationFrame(() => {
    heightMeasureFrame = 0
    const el = output.value
    if (!el) return
    const dpr = window.devicePixelRatio || 1
    let changed = false
    if (measuredDpr !== 0 && measuredDpr !== dpr && rowHeights.size > 0) {
      rowHeights.clear()
      changed = true
    }
    measuredDpr = dpr
    const domRows = el.querySelectorAll<HTMLElement>('.log-entry')
    const viewTop = el.getBoundingClientRect().top
    let anchor: HTMLElement | undefined
    let anchorTop = 0
    for (const node of domRows) {
      const key = node.dataset.logKey
      if (!key) continue
      const rect = node.getBoundingClientRect()
      if (anchor === undefined && rect.bottom > viewTop) {
        anchor = node
        anchorTop = rect.top
      }
      if (animatingRows.has(key)) continue
      const h = snapDevPx(rect.height)
      const cached = rowHeights.get(key)
      if (h > 0 && (cached === undefined || Math.abs(cached - h) > 1e-3)) {
        rowHeights.set(key, h)
        changed = true
      }
    }
    if (!changed) return
    const list = visibleLogs.value
    if (rowHeights.size > list.length + 1000) {
      const live = new Set(list.map((row) => row.key))
      for (const key of rowHeights.keys()) if (!live.has(key)) rowHeights.delete(key)
    }
    rowHeightsVersion.value++
    if (autoScroll.value) {
      scrollToBottom()
      return
    }
    if (anchor === undefined) return
    const row = anchor
    void nextTick(() => {
      if (!row.isConnected) return
      const delta = row.getBoundingClientRect().top - anchorTop
      if (Math.abs(delta) > 0.05) {
        el.scrollTop = snapDevPx(el.scrollTop + delta)
        scrollTop.value = el.scrollTop
      }
    })
  })
}
watch(() => virtualState.value.rows, syncRowHeights, { flush: 'post' })

// pinWindow 自动滚动关闭时固定当前窗口首行，开启时恢复跟随末尾
function pinWindow(): void {
  pinnedKey.value = autoScroll.value ? undefined : visibleLogs.value[0]?.key
}

function loadOlder(): void {
  displayLimit.value = visibleLogs.value.length + 200
  pinnedKey.value = undefined
  pinWindow()
}

watch([level, source, search], () => {
  displayLimit.value = 200
  pinnedKey.value = undefined
  pinWindow()
})

// logGridStyle 设置来源列与级别列宽度，未手动拖动时首帧即按容器宽自适应（output 内边距 16 px，170 + 694 - 16 = 848）
const logGridStyle = computed(() => ({
  '--log-source-width':
    customSourceWidth.value === null
      ? 'clamp(136px, calc(100cqw - 848px), 224px)'
      : `${customSourceWidth.value}px`,
  '--log-level-width': `${levelWidth.value}px`,
}))

function levelLabel(value: (typeof levels)[number]): string {
  const keys = {
    ALL: 'logs.all',
    INFO: 'logs.info',
    WARN: 'logs.warn',
    ERROR: 'logs.error',
  } as const
  return t(keys[value])
}

// glide 是进行中的滚到末尾动画帧，没有动画时为 0
let glide = 0
// pinFrame 是等待中的滚到末尾动画帧，没有时为 0
let pinFrame = 0

// scrollToBottom 在下一帧绘制前滚到末尾，布局随这一帧完成，不在更新日志的任务中强制同步布局
function scrollToBottom(): void {
  if (!autoScroll.value || glide !== 0 || pinFrame !== 0) return
  pinFrame = requestAnimationFrame(() => {
    pinFrame = 0
    output.value!.scrollTop = output.value!.scrollHeight
  })
}

// glideToBottom 从最多一屏之外以先快后慢的缓动滚到末尾，距末尾不超过 followScroll 恢复跟随的 10 px 或减少动态效果时直接到底
function glideToBottom(): void {
  const element = output.value!
  cancelAnimationFrame(glide)
  glide = 0
  const end = element.scrollHeight - element.clientHeight
  if (end - element.scrollTop <= 10 || reducedMotion()) {
    element.scrollTop = end
    return
  }
  const start = Math.max(element.scrollTop, end - element.clientHeight)
  const duration = Math.min(360, 160 + Math.sqrt(end - start) * 6)
  element.scrollTop = start
  // began 是动画第一帧的时间戳，帧时间戳可能早于本函数执行的时刻
  let began: number | undefined
  const step = (now: number) => {
    began ??= now
    const progress = Math.min(1, (now - began) / duration)
    const target = element.scrollHeight - element.clientHeight
    element.scrollTop = snapDevPx(start + (target - start) * (1 - (1 - progress) ** 4))
    glide = progress < 1 ? requestAnimationFrame(step) : 0
  }
  glide = requestAnimationFrame(step)
}

// openRows 是展开详情的请求与阶段日志行和显示全文的普通日志行
const openRows = reactive(new Set<string>())
// clippedRows 是消息超过两行而被折叠的普通日志行
const clippedRows = reactive(new Set<string>())
// revealMargin 是展开详情滚入视野后与日志区边缘保留的距离
const revealMargin = 8

function setRowOpen(key: string, open: boolean): void {
  if (open) openRows.add(key)
  else openRows.delete(key)
  if (virtualState.value.virtual && !animatingRows.has(key)) void nextTick(syncRowHeights)
}

// expandable 判断日志行能否展开
function expandable(row: LogRow): boolean {
  return Boolean(row.entry.request || row.stage) || clippedRows.has(row.key)
}

// toggleRow 点击可展开日志行的详情以外部分时展开或收起，点击行内控件与选中文字时不切换
function toggleRow(row: LogRow, event: MouseEvent): void {
  if (!expandable(row)) return
  if ((event.target as Element).closest('button, a, input, textarea, select, .ui-collapse')) return
  const selection = getSelection()!
  if (!selection.isCollapsed && (event.currentTarget as Element).contains(selection.anchorNode))
    return
  setRowOpen(row.key, !openRows.has(row.key))
}

// scrollAlong 以与详情高度过渡相同的缓动把日志区滚动 shift，被尚未撑开的高度截住时继续跟到过渡结束，过渡时长为 0 时直接到位
function scrollAlong(shift: number, duration: number): void {
  const element = output.value!
  cancelAnimationFrame(glide)
  glide = 0
  const start = element.scrollTop
  const target = start + shift
  if (duration === 0) {
    element.scrollTop = snapDevPx(target)
    return
  }
  const began = performance.now()
  const step = (now: number) => {
    const progress = Math.min(1, (now - began) / duration)
    element.scrollTop = snapDevPx(start + shift * standardEase(progress))
    const settling = Math.abs(element.scrollTop - target) > 1 && now - began < duration + 100
    glide = progress < 1 || settling ? requestAnimationFrame(step) : 0
  }
  glide = requestAnimationFrame(step)
}

// followDetails 在详情展开时随过渡把整行滚入视野且不把被点击的标题滚出顶部，收起时把已滚出顶部的标题带回顶部，并在过渡结束后同步该行高度缓存
function followDetails(event: Event): void {
  const element = output.value!
  const target = event.target as Element
  const heading = target.parentElement!
  const entry = target.closest<HTMLElement>('.log-entry')!
  const { delta, duration } = (event as CustomEvent<CollapseResize>).detail
  if (entry.dataset.logKey) scheduleRowRemeasure(entry.dataset.logKey, duration)
  const view = element.getBoundingClientRect()
  const top = heading.getBoundingClientRect().top - view.top - revealMargin
  const shift =
    delta > 0
      ? Math.max(
          0,
          Math.min(entry.getBoundingClientRect().bottom - view.bottom + revealMargin, top),
        )
      : Math.min(0, top)
  if (shift !== 0) scrollAlong(shift, duration)
}

// cancelGlide 在用户滚轮或按下指针时取消进行中的缓动滚动
function cancelGlide(): void {
  cancelAnimationFrame(glide)
  glide = 0
}

// followScroll 在日志区离开末尾时关闭自动滚动，回到末尾时开启；新日志已撑高内容而跟随的滚动尚未执行时不判断
function followScroll(): void {
  const element = output.value!
  scrollTop.value = element.scrollTop
  if (glide !== 0 || pinFrame !== 0) return
  const distance = element.scrollHeight - element.scrollTop - element.clientHeight
  if (autoScroll.value && distance > 40) autoScroll.value = false
  else if (!autoScroll.value && distance <= 10) autoScroll.value = true
}

// clock 以本地 24 小时制“时:分:秒”显示日志时间
function clock(time: string): string {
  const date = new Date(time)
  return [date.getHours(), date.getMinutes(), date.getSeconds()]
    .map((value) => String(value).padStart(2, '0'))
    .join(':')
}

function clampSourceWidth(value: number): number {
  return Math.min(maxSourceWidth(), Math.max(minSourceWidth, value))
}

// fittedSourceWidth 返回来源列的默认宽度：消息列留够一行指标后的剩余宽度，最多 224 px
function fittedSourceWidth(): number {
  return Math.min(224, Math.max(136, outputWidth.value - 170 - metricsWidth))
}

function startSourceResize(event: PointerEvent): void {
  if (event.button !== 0) return
  const handle = event.currentTarget as HTMLElement
  handle.setPointerCapture(event.pointerId)
  resizeStartX = event.clientX
  resizeStartWidth = currentSourceWidth.value
  resizingSource.value = true
  event.preventDefault()
}

function moveSourceResize(event: PointerEvent): void {
  if (!resizingSource.value) return
  customSourceWidth.value = clampSourceWidth(resizeStartWidth + event.clientX - resizeStartX)
}

function resizeSourceWithKeyboard(event: KeyboardEvent): void {
  if (event.key !== 'ArrowLeft' && event.key !== 'ArrowRight') return
  event.preventDefault()
  customSourceWidth.value = clampSourceWidth(
    currentSourceWidth.value + (event.key === 'ArrowRight' ? 16 : -16),
  )
}

watch(
  () => props.logs,
  () => scrollToBottom(),
)
watch(autoScroll, (enabled) => {
  displayLimit.value = Math.max(200, visibleLogs.value.length)
  pinWindow()
  if (enabled) void nextTick(glideToBottom)
})
onMounted(() => outputResize.observe(output.value!))
onActivated(() => {
  const element = output.value!
  element.scrollTop = autoScroll.value ? element.scrollHeight : scrollTop.value
  scrollToBottom()
})
onUnmounted(() => {
  cancelAnimationFrame(glide)
  cancelAnimationFrame(pinFrame)
  cancelAnimationFrame(heightMeasureFrame)
  for (const timer of animatingRows.values()) window.clearTimeout(timer)
  animatingRows.clear()
  levelResize.disconnect()
  outputResize.disconnect()
})
</script>

<template>
  <section class="flex min-h-0 flex-1 flex-col bg-canvas">
    <div
      class="flex min-h-10 flex-wrap items-center gap-x-3 gap-y-2 border-b border-line bg-panel px-4 py-1"
    >
      <div class="flex items-center gap-2" role="group" :aria-label="t('logs.level')">
        <span class="hidden text-xs text-gray-400 sm:inline">{{ t('logs.level') }}:</span>
        <div class="flex rounded border border-line bg-canvas p-0.5">
          <button
            v-for="item in levels"
            :key="item"
            class="rounded px-2 py-0.5 text-xs leading-5 transition"
            :class="
              level === item
                ? item === 'ERROR'
                  ? 'bg-red-600 text-white'
                  : item === 'WARN'
                    ? 'bg-yellow-600 text-white'
                    : 'bg-blue-600 text-white'
                : 'text-gray-400 hover:text-gray-200'
            "
            type="button"
            :aria-pressed="level === item"
            @click="level = item"
          >
            {{ levelLabel(item) }}
          </button>
        </div>
      </div>
      <label class="flex items-center gap-2 text-xs text-gray-400">
        <span class="sr-only sm:not-sr-only">{{ t('logs.source') }}:</span>
        <UiSelect
          v-model="source"
          class="max-w-48 rounded border border-line bg-canvas px-2 py-0.5 text-gray-200 outline-none"
        >
          <option value="ALL">{{ t('logs.allSources') }}</option>
          <option v-for="item in sources" :key="item" :value="item">{{ sourceName(item) }}</option>
        </UiSelect>
      </label>
      <input
        v-model="search"
        type="search"
        :placeholder="t('logs.search')"
        :aria-label="t('logs.search')"
        class="min-w-32 flex-1 rounded border border-line bg-canvas px-2 py-0.5 text-xs leading-5 text-gray-200 outline-none focus:border-blue-500 sm:w-64 sm:flex-none"
        @keydown.esc="
          clearSearchOnEscape($event, () => {
            search = ''
          })
        "
      />
      <div class="flex items-center gap-2 sm:ml-auto">
        <button
          v-tooltip="t('logs.clear')"
          class="rounded px-2 py-1 text-gray-400 transition hover:bg-line hover:text-white"
          type="button"
          :aria-label="t('logs.clear')"
          @click="$emit('clear')"
        >
          <UiIcon name="trash" :size="14" />
        </button>
        <button
          class="flex items-center gap-1.5 rounded border px-2 py-0.5 text-xs transition"
          :class="
            autoScroll
              ? 'border-blue-500/30 bg-blue-500/10 text-blue-400'
              : 'border-line text-gray-500 hover:text-gray-300'
          "
          type="button"
          :aria-pressed="autoScroll"
          @click="autoScroll = !autoScroll"
        >
          <span
            class="size-1.5 rounded-full"
            :class="autoScroll ? 'bg-blue-400' : 'bg-gray-600'"
          ></span>
          {{ t('logs.autoScroll') }}
        </button>
      </div>
    </div>

    <div
      ref="output"
      class="min-h-0 flex-1 overflow-auto [scrollbar-gutter:stable] bg-canvas p-2 text-[13px] leading-5"
      @scroll.passive="followScroll"
      @wheel.passive="cancelGlide"
      @pointerdown.passive="cancelGlide"
      @collapse-resize="followDetails"
    >
      <div v-if="filteredLogs.length === 0" class="mt-10 text-center text-gray-600 italic">
        {{ t('logs.waiting') }}
      </div>
      <div v-else class="log-table" :style="logGridStyle">
        <span ref="levelRuler" class="log-ruler" aria-hidden="true">
          <span
            v-for="value in levels.slice(1)"
            :key="value"
            class="log-level"
            :class="`log-level-${value.toLowerCase()}`"
            >{{ levelLabel(value) }}</span
          >
        </span>
        <div
          class="source-resizer"
          :class="{ 'is-resizing': resizingSource }"
          role="separator"
          tabindex="0"
          aria-orientation="vertical"
          :aria-label="t('logs.source')"
          :aria-valuemin="minSourceWidth"
          :aria-valuemax="maxSourceWidth()"
          :aria-valuenow="currentSourceWidth"
          @pointerdown="startSourceResize"
          @pointermove="moveSourceResize"
          @pointerup="resizingSource = false"
          @pointercancel="resizingSource = false"
          @keydown="resizeSourceWithKeyboard"
        ></div>
        <div
          v-if="firstVisible > 0"
          class="flex items-center justify-center py-2 border-b border-line bg-panel/60 text-xs my-1 rounded"
        >
          <button
            type="button"
            class="rounded border border-line bg-canvas px-3 py-1 leading-5 text-gray-400 hover:border-blue-500 hover:text-blue-400 transition"
            @click="loadOlder"
          >
            {{ t('logs.loadOlder').replace('{count}', String(firstVisible)) }}
          </button>
        </div>
        <div
          v-if="virtualState.topSpacer > 0"
          :style="{ height: `${virtualState.topSpacer}px` }"
          aria-hidden="true"
        ></div>
        <div
          v-for="row in virtualState.rows"
          :key="row.key"
          v-memo="[row, openRows.has(row.key), clippedRows.has(row.key), locale]"
          :data-log-key="row.key"
          class="log-entry log-grid border-l-2 px-2 py-1 select-text"
          :class="{
            'log-expandable': expandable(row),
            'border-l-transparent': row.entry.level === 'INFO',
            'log-entry-warn border-l-yellow-500': row.entry.level === 'WARN',
            'log-entry-error border-l-red-500': row.entry.level === 'ERROR',
          }"
          @click="toggleRow(row, $event)"
        >
          <span class="log-time font-mono">{{ clock(row.events[0]!.time) }}</span>
          <span class="log-level" :class="`log-level-${row.entry.level.toLowerCase()}`">{{
            levelLabel(row.entry.level)
          }}</span>
          <span v-tooltip="sourceLabel(row)" class="log-cell log-source">{{
            sourceLabel(row)
          }}</span>
          <div class="log-cell log-message">
            <RequestLogCard
              v-if="row.entry.request"
              :row="row"
              :open="openRows.has(row.key)"
              @update:open="setRowOpen(row.key, $event)"
            />
            <StageLogCard
              v-else-if="row.stage"
              :row="row"
              :open="openRows.has(row.key)"
              @update:open="setRowOpen(row.key, $event)"
            />
            <LogText
              v-else
              :entry="row.entry"
              :open="openRows.has(row.key)"
              :clipped="clippedRows.has(row.key)"
              @update:open="setRowOpen(row.key, $event)"
              @update:clipped="clippedRows.add(row.key)"
            />
          </div>
        </div>
        <div
          v-if="virtualState.bottomSpacer > 0"
          :style="{ height: `${virtualState.bottomSpacer}px` }"
          aria-hidden="true"
        ></div>
      </div>
    </div>
  </section>
</template>

<style scoped>
/* 日志区窄于 52rem 时每行改为时间、级别、来源在上，消息在下占满整行 */
.log-table {
  --log-level-column: max(3.5rem, var(--log-level-width));
  position: relative;
  width: 100%;
  min-width: 0;
  container: log-table / inline-size;
}

.log-entry {
  --log-row-bg: var(--color-canvas);
  background-color: var(--log-row-bg);
  border-bottom: 1px solid color-mix(in oklab, var(--color-line) 50%, var(--color-canvas));
  contain: layout style paint;
}

.log-entry-warn {
  --log-row-bg: color-mix(in oklab, var(--color-yellow-500) 5%, var(--color-canvas));
}

.log-entry-error {
  --log-row-bg: color-mix(in oklab, var(--color-red-500) 10%, var(--color-canvas));
}

.log-entry:hover {
  background-color: color-mix(in oklab, var(--color-line) 22%, var(--log-row-bg));
}

.log-expandable {
  cursor: pointer;
}

.log-expandable :deep(.ui-collapse) {
  cursor: auto;
}

.log-grid {
  display: grid;
  grid-template-columns: 4.5rem var(--log-level-column) var(--log-source-width) minmax(0, 1fr);
  column-gap: 0.5rem;
  align-items: start;
}

.log-cell {
  min-width: 0;
  white-space: pre-wrap;
  overflow-wrap: anywhere;
}

.log-message {
  padding-left: 0.5rem;
}

/* 时间、级别与来源为浅色小字，时间为等宽数字 */
.log-time {
  color: var(--color-gray-500);
  font-variant-numeric: tabular-nums;
  text-align: right;
}

.log-level {
  color: var(--color-gray-500);
  white-space: nowrap;
}

.log-ruler {
  position: absolute;
  display: grid;
  visibility: hidden;
  pointer-events: none;
}

.log-level-warn {
  color: var(--color-yellow-400);
  font-weight: 600;
}

.log-level-error {
  color: var(--color-red-400);
  font-weight: 600;
}

.log-source {
  overflow: hidden;
  color: var(--color-gray-500);
  text-overflow: ellipsis;
  white-space: nowrap;
}

.source-resizer {
  position: absolute;
  z-index: 10;
  top: 0;
  bottom: 0;
  left: calc(6rem + var(--log-level-column) + var(--log-source-width) + 2px);
  width: 0.75rem;
  cursor: col-resize;
  overflow-anchor: none;
  touch-action: none;
  user-select: none;
}

.source-resizer::after {
  position: absolute;
  top: 0;
  bottom: 0;
  left: 50%;
  width: 1px;
  background: var(--color-line);
  content: '';
  transition: background-color 120ms ease;
}

.source-resizer:hover::after,
.source-resizer:focus-visible::after,
.source-resizer.is-resizing::after {
  background: var(--color-blue-500);
}

.source-resizer:focus-visible {
  outline: none;
}

@container log-table (width < 52rem) {
  .log-grid {
    grid-template-columns: 4.5rem max(3.25rem, var(--log-level-width)) minmax(0, 1fr);
    column-gap: 0.5rem;
    row-gap: 0.25rem;
  }

  .log-message {
    grid-column: 1 / -1;
    padding: 0 0 0.25rem;
  }

  .source-resizer {
    display: none;
  }
}
</style>

<style>
/* log-op 是日志页每一行的消息列：展开箭头、状态标签、标题与字段、行尾耗时四列，其后各行与状态标签左缘对齐，展开的详情从行首开始 */
.log-op {
  display: grid;
  grid-template-columns: 20px auto minmax(0, 1fr) auto;
  column-gap: 8px;
  align-items: start;
}
.log-op > .ui-disclosure {
  grid-column: 1;
}
.log-op-main {
  grid-column: 3;
  min-width: 0;
  white-space: pre-wrap;
  overflow-wrap: anywhere;
}
.log-op-row {
  grid-column: 2 / -1;
  min-width: 0;
}
.log-op-detail {
  grid-column: 1 / -1;
}
.log-op-title {
  color: var(--color-fg);
  font-weight: 600;
  overflow-wrap: anywhere;
}
.log-op-duration {
  grid-column: 4;
  color: var(--color-fg);
  font-variant-numeric: tabular-nums;
  white-space: nowrap;
  text-align: end;
}

/* log-state 是状态标签：请求为 HTTP 状态或处理中，阶段为进度或状态名，按文字宽度收紧 */
.log-state {
  grid-column: 2;
  justify-self: start;
  display: inline-flex;
  align-items: center;
  justify-content: center;
  height: 20px;
  padding: 0 6px;
  border: 1px solid currentColor;
  border-radius: 4px;
  font-size: 13px;
  font-variant-numeric: tabular-nums;
  line-height: 18px;
  white-space: nowrap;
}
.log-state-running {
  color: var(--color-blue-400);
}
.log-state-completed,
.log-state-tool_calls {
  color: var(--color-green-400);
  background: color-mix(in oklab, var(--color-green-400) 8%, transparent);
}
.log-state-limited,
.log-state-blocked,
.log-state-cancelled {
  color: var(--color-yellow-400);
}
.log-state-failed {
  color: var(--color-red-400);
}
</style>
