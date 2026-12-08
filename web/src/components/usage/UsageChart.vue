<script setup lang="ts">
import { computed, nextTick, onMounted, onUnmounted, ref, useTemplateRef, watch } from 'vue'

export interface ChartPalette {
  axis: string
  grid: string
  line: string
  surface: string
  text: string
}

export interface ChartAxis {
  min?: number
  max?: number
  interval?: number
  formatter: (value: number) => string
}

export interface ChartMarkLine {
  value: number
  color: string
  label: string
}

export interface ChartSeries {
  name: string
  type: 'bar' | 'line'
  stack?: string
  color: string
  data: (number | null)[]
  yAxisIndex?: 0 | 1
  barMaxWidth?: number
  markLine?: ChartMarkLine | undefined
}

export interface ChartTooltipRow {
  name: string
  color: string
  text: string
}

export interface ChartTooltipData {
  title: string
  rows: ChartTooltipRow[]
  total?: { label: string; text: string } | undefined
}

export interface ChartSpec {
  labels: string[]
  series: ChartSeries[]
  theme: ChartPalette
  leftAxis: ChartAxis
  rightAxis?: ChartAxis
  rightPadding?: number
  axisPointer: 'shadow' | 'line'
  ariaLabel: string
  tooltip: (index: number, visibleSeries: ChartSeries[]) => ChartTooltipData | null
}

const props = defineProps<{
  spec: ChartSpec
  hidden: string[]
  focused: string | null
}>()

const container = useTemplateRef<HTMLElement>('container')
const tipRef = useTemplateRef<HTMLElement>('tipRef')
const width = ref(0)
const height = ref(0)
const hoverIndex = ref<number | null>(null)
// pointerX 与 pointerY 脱离响应式图，避免指针移动每像素触发整张 SVG 重渲染
let pointerX = 0
let pointerY = 0
let tipWidth = 200
let tipHeight = 90

let resizeObserver: ResizeObserver | undefined
onMounted(() => {
  const el = container.value
  if (!el) return
  const update = () => {
    width.value = el.clientWidth
    height.value = el.clientHeight
  }
  update()
  resizeObserver = new ResizeObserver(update)
  resizeObserver.observe(el)
})
onUnmounted(() => resizeObserver?.disconnect())

const visibleSeries = computed(() =>
  props.spec.series.filter((item) => !props.hidden.includes(item.name)),
)

// niceScale 为数值轴计算整齐刻度与上限
function niceScale(maxVal: number, axis: ChartAxis): { min: number; max: number; ticks: number[] } {
  const min = axis.min ?? 0
  if (axis.interval !== undefined && axis.max !== undefined) {
    const ticks: number[] = []
    for (let v = min; v <= axis.max + axis.interval * 1e-6; v += axis.interval) {
      ticks.push(Math.round(v * 1e6) / 1e6)
    }
    return { min, max: axis.max, ticks }
  }
  if (axis.max !== undefined) {
    const step = (axis.max - min) / 5
    return {
      min,
      max: axis.max,
      ticks: Array.from({ length: 6 }, (_, i) => Math.round((min + i * step) * 1e6) / 1e6),
    }
  }
  if (maxVal <= 0) {
    return { min: 0, max: 4, ticks: [0, 1, 2, 3, 4] }
  }
  const rough = maxVal / 5
  const mag = 10 ** Math.floor(Math.log10(rough))
  const norm = rough / mag
  const step = (norm <= 1 ? 1 : norm <= 2 ? 2 : norm <= 2.5 ? 2.5 : norm <= 5 ? 5 : 10) * mag
  const max = Math.ceil(maxVal / step) * step
  const ticks: number[] = []
  for (let v = 0; v <= max + step * 1e-6; v += step) {
    ticks.push(Math.round(v * 1e6) / 1e6)
  }
  return { min: 0, max, ticks }
}

const leftMaxData = computed(() => {
  const count = props.spec.labels.length
  let peak = 0
  const stacks = new Map<string, number[]>()
  for (const s of visibleSeries.value) {
    if ((s.yAxisIndex ?? 0) !== 0) continue
    if (s.type === 'bar' && s.stack) {
      let acc = stacks.get(s.stack)
      if (!acc) {
        acc = Array.from<number>({ length: count }).fill(0)
        stacks.set(s.stack, acc)
      }
      for (let i = 0; i < count; i++) {
        const v = s.data[i] ?? 0
        if (v > 0) acc[i] = acc[i]! + v
      }
    } else {
      for (let i = 0; i < count; i++) {
        const v = s.data[i]
        if (v !== null && v !== undefined && v > peak) peak = v
      }
    }
    if (s.markLine && s.markLine.value > peak) peak = s.markLine.value
  }
  for (const acc of stacks.values()) {
    for (const v of acc) if (v > peak) peak = v
  }
  return peak
})

const leftScale = computed(() => niceScale(leftMaxData.value, props.spec.leftAxis))
const rightScale = computed(() =>
  props.spec.rightAxis ? niceScale(100, props.spec.rightAxis) : null,
)

const layout = computed(() => {
  const w = width.value
  const h = height.value
  const leftLabels = leftScale.value.ticks.map((v) => props.spec.leftAxis.formatter(v))
  const maxLeftLen = Math.max(2, ...leftLabels.map((s) => s.length))
  const padLeft = 10 + Math.ceil(maxLeftLen * 6.8) + 8
  let padRight = props.spec.rightPadding ?? 8
  if (props.spec.rightAxis && rightScale.value) {
    const rightLabels = rightScale.value.ticks.map((v) => props.spec.rightAxis!.formatter(v))
    const maxRightLen = Math.max(2, ...rightLabels.map((s) => s.length))
    padRight = Math.max(padRight, 10 + Math.ceil(maxRightLen * 6.8) + 8)
  }
  const padTop = 12
  const padBottom = 24
  const plotWidth = Math.max(0, w - padLeft - padRight)
  const plotHeight = Math.max(0, h - padTop - padBottom)
  const n = props.spec.labels.length
  const bandWidth = n > 0 ? plotWidth / n : 0
  return { w, h, padLeft, padRight, padTop, padBottom, plotWidth, plotHeight, n, bandWidth }
})

const yLeft = (value: number): number => {
  const { padTop, plotHeight } = layout.value
  const { min, max } = leftScale.value
  const span = max - min || 1
  return padTop + plotHeight - ((value - min) / span) * plotHeight
}

const yRight = (value: number): number => {
  const { padTop, plotHeight } = layout.value
  const scale = rightScale.value ?? leftScale.value
  const span = scale.max - scale.min || 1
  return padTop + plotHeight - ((value - scale.min) / span) * plotHeight
}

const yFor = (series: ChartSeries, value: number): number =>
  (series.yAxisIndex ?? 0) === 1 ? yRight(value) : yLeft(value)

const xCenter = (index: number): number =>
  layout.value.padLeft + (index + 0.5) * layout.value.bandWidth

// visibleXLabels 按宽度跳过会重叠的横轴标签，与 hideOverlap 一致
const visibleXLabels = computed(() => {
  const labels = props.spec.labels
  const { n, bandWidth } = layout.value
  if (n === 0 || bandWidth <= 0) return []
  const result: { index: number; x: number; text: string }[] = []
  let lastRight = -Infinity
  for (let i = 0; i < n; i++) {
    const text = labels[i]!
    const x = xCenter(i)
    const half = (text.length * 6.4 + 10) / 2
    if (x - half >= lastRight) {
      result.push({ index: i, x, text })
      lastRight = x + half
    }
  }
  return result
})

interface BarRect {
  key: string
  seriesName: string
  x: number
  y: number
  width: number
  height: number
  color: string
}

interface BarGroup {
  name: string
  color: string
  rects: BarRect[]
}

const barGroups = computed<BarGroup[]>(() => {
  const { n, bandWidth } = layout.value
  if (n === 0 || bandWidth <= 0) return []
  const barSeries = visibleSeries.value.filter((s) => s.type === 'bar')
  if (barSeries.length === 0) return []
  const maxWidth = barSeries[0]?.barMaxWidth ?? 22
  const barWidth = Math.min(maxWidth, Math.max(2, bandWidth * 0.6))
  const stacks = new Map<string, number[]>()
  const groups: BarGroup[] = []
  for (const s of barSeries) {
    const stackKey = s.stack ?? s.name
    let base = stacks.get(stackKey)
    if (!base) {
      base = Array.from<number>({ length: n }).fill(0)
      stacks.set(stackKey, base)
    }
    const rects: BarRect[] = []
    for (let i = 0; i < n; i++) {
      const val = s.data[i]
      if (val === null || val === undefined || val <= 0) continue
      const y0 = yFor(s, base[i]!)
      const y1 = yFor(s, base[i]! + val)
      base[i] = base[i]! + val
      const rectHeight = Math.max(0.5, y0 - y1)
      rects.push({
        key: `${s.name}-${i}`,
        seriesName: s.name,
        x: xCenter(i) - barWidth / 2,
        y: y1,
        width: barWidth,
        height: rectHeight,
        color: s.color,
      })
    }
    if (rects.length > 0) groups.push({ name: s.name, color: s.color, rects })
  }
  return groups
})

interface LineGeometry {
  name: string
  color: string
  path: string
  lone: { x: number; y: number }[]
  markLine?: { y: number; color: string; lines: string[] } | undefined
}

const lines = computed<LineGeometry[]>(() => {
  const { n, bandWidth } = layout.value
  if (n === 0 || bandWidth <= 0) return []
  return visibleSeries.value
    .filter((s) => s.type === 'line')
    .map((s) => {
      const segments: string[] = []
      const lone: { x: number; y: number }[] = []
      let run: { x: number; y: number }[] = []
      const flush = () => {
        if (run.length === 1) {
          lone.push(run[0]!)
        } else if (run.length > 1) {
          segments.push(
            run
              .map((pt, idx) => `${idx === 0 ? 'M' : 'L'}${pt.x.toFixed(1)},${pt.y.toFixed(1)}`)
              .join(' '),
          )
        }
        run = []
      }
      for (let i = 0; i < n; i++) {
        const val = s.data[i]
        if (val === null || val === undefined) {
          flush()
          continue
        }
        run.push({ x: xCenter(i), y: yFor(s, val) })
      }
      flush()
      const markLine = s.markLine
        ? {
            y: yFor(s, s.markLine.value),
            color: s.markLine.color,
            lines: s.markLine.label.split('\n'),
          }
        : undefined
      return { name: s.name, color: s.color, path: segments.join(' '), lone, markLine }
    })
})

const hoverDots = computed(() => {
  const idx = hoverIndex.value
  if (idx === null) return []
  const cx = xCenter(idx)
  const dots: { name: string; color: string; x: number; y: number }[] = []
  for (const s of visibleSeries.value) {
    if (s.type !== 'line') continue
    const val = s.data[idx]
    if (val === null || val === undefined) continue
    dots.push({ name: s.name, color: s.color, x: cx, y: yFor(s, val) })
  }
  return dots
})

const tooltipData = computed(() => {
  const idx = hoverIndex.value
  if (idx === null || props.spec.labels.length === 0) return null
  return props.spec.tooltip(idx, visibleSeries.value)
})

const tooltipThemeStyle = computed(() => ({
  backgroundColor: props.spec.theme.surface,
  borderColor: props.spec.theme.line,
  color: props.spec.theme.text,
}))

// positionTooltip 用合成层位移直接定位提示框，避免指针移动触发 Vue 重渲染
function positionTooltip(): void {
  const tip = tipRef.value
  if (!tip) return
  const pad = 12
  let left = pointerX + pad
  if (left + tipWidth > width.value - 4) left = pointerX - tipWidth - pad
  left = Math.max(4, Math.min(left, Math.max(4, width.value - tipWidth - 4)))
  let top = pointerY - tipHeight / 2
  top = Math.max(4, Math.min(top, Math.max(4, height.value - tipHeight - 4)))
  tip.style.transform = `translate3d(${Math.round(left)}px, ${Math.round(top)}px, 0)`
}

watch(tooltipData, (value) => {
  if (!value) return
  void nextTick(() => {
    const tip = tipRef.value
    if (!tip) return
    tipWidth = tip.offsetWidth || 200
    tipHeight = tip.offsetHeight || 90
    positionTooltip()
  })
})

function seriesOpacity(name: string): number {
  return props.focused === null || props.focused === name ? 1 : 0.15
}

function onPointerMove(event: PointerEvent): void {
  const el = container.value
  const { padLeft, plotWidth, n, bandWidth } = layout.value
  if (!el || n === 0 || plotWidth <= 0 || bandWidth <= 0) return
  const rect = el.getBoundingClientRect()
  pointerX = event.clientX - rect.left
  pointerY = event.clientY - rect.top
  if (pointerX < padLeft || pointerX > padLeft + plotWidth) {
    hoverIndex.value = null
    return
  }
  hoverIndex.value = Math.max(0, Math.min(n - 1, Math.floor((pointerX - padLeft) / bandWidth)))
  positionTooltip()
}

function onPointerLeave(): void {
  hoverIndex.value = null
}
</script>

<template>
  <div
    ref="container"
    class="relative h-full w-full select-none"
    @pointermove="onPointerMove"
    @pointerleave="onPointerLeave"
  >
    <svg
      v-if="layout.w > 0 && layout.h > 0"
      :width="layout.w"
      :height="layout.h"
      role="img"
      :aria-label="spec.ariaLabel"
      class="block overflow-visible"
    >
      <g>
        <template v-for="tick in leftScale.ticks" :key="`l-${tick}`">
          <line
            :x1="layout.padLeft"
            :x2="layout.w - layout.padRight"
            :y1="yLeft(tick)"
            :y2="yLeft(tick)"
            :stroke="tick === 0 ? spec.theme.line : spec.theme.grid"
            stroke-width="1"
          />
          <text
            :x="layout.padLeft - 8"
            :y="yLeft(tick)"
            dy="0.32em"
            text-anchor="end"
            font-size="11"
            :fill="spec.theme.axis"
          >
            {{ spec.leftAxis.formatter(tick) }}
          </text>
        </template>
      </g>

      <g v-if="spec.rightAxis && rightScale">
        <text
          v-for="tick in rightScale.ticks"
          :key="`r-${tick}`"
          :x="layout.w - layout.padRight + 8"
          :y="yRight(tick)"
          dy="0.32em"
          text-anchor="start"
          font-size="11"
          :fill="spec.theme.axis"
        >
          {{ spec.rightAxis.formatter(tick) }}
        </text>
      </g>

      <g>
        <text
          v-for="item in visibleXLabels"
          :key="`x-${item.index}`"
          :x="item.x"
          :y="layout.padTop + layout.plotHeight + 16"
          text-anchor="middle"
          font-size="11"
          :fill="spec.theme.axis"
        >
          {{ item.text }}
        </text>
      </g>

      <rect
        v-if="hoverIndex !== null && spec.axisPointer === 'shadow'"
        :x="layout.padLeft + hoverIndex * layout.bandWidth"
        :y="layout.padTop"
        :width="layout.bandWidth"
        :height="layout.plotHeight"
        :fill="spec.theme.axis"
        fill-opacity="0.12"
      />
      <line
        v-else-if="hoverIndex !== null"
        :x1="xCenter(hoverIndex)"
        :x2="xCenter(hoverIndex)"
        :y1="layout.padTop"
        :y2="layout.padTop + layout.plotHeight"
        :stroke="spec.theme.line"
        stroke-width="1"
        stroke-dasharray="3 3"
      />

      <g
        v-for="group in barGroups"
        :key="group.name"
        :fill="group.color"
        :opacity="seriesOpacity(group.name)"
        class="transition-opacity duration-150"
      >
        <rect
          v-for="bar in group.rects"
          :key="bar.key"
          :x="bar.x"
          :y="bar.y"
          :width="bar.width"
          :height="bar.height"
        />
      </g>

      <g
        v-for="line in lines"
        :key="line.name"
        :opacity="seriesOpacity(line.name)"
        class="transition-opacity duration-150"
      >
        <path
          v-if="line.path"
          :d="line.path"
          fill="none"
          :stroke="line.color"
          stroke-width="2"
          stroke-linejoin="round"
          stroke-linecap="round"
        />
        <circle
          v-for="(pt, idx) in line.lone"
          :key="`lone-${idx}`"
          :cx="pt.x"
          :cy="pt.y"
          r="2.5"
          :fill="line.color"
        />
        <template v-if="line.markLine">
          <line
            :x1="layout.padLeft"
            :x2="layout.w - layout.padRight"
            :y1="line.markLine.y"
            :y2="line.markLine.y"
            :stroke="line.markLine.color"
            stroke-opacity="0.6"
            stroke-width="1"
            stroke-dasharray="4 4"
          />
          <text
            :x="layout.w - layout.padRight + 6"
            :y="line.markLine.y - (line.markLine.lines.length - 1) * 6"
            font-size="11"
            :fill="spec.theme.axis"
          >
            <tspan
              v-for="(text, idx) in line.markLine.lines"
              :key="idx"
              :x="layout.w - layout.padRight + 6"
              :dy="idx === 0 ? '0.32em' : '1.2em'"
            >
              {{ text }}
            </tspan>
          </text>
        </template>
      </g>

      <circle
        v-for="dot in hoverDots"
        :key="`dot-${dot.name}`"
        :cx="dot.x"
        :cy="dot.y"
        r="3.5"
        :fill="dot.color"
        :stroke="spec.theme.surface"
        stroke-width="1.5"
        :opacity="seriesOpacity(dot.name)"
      />
    </svg>

    <div
      v-if="tooltipData"
      ref="tipRef"
      class="pointer-events-none absolute top-0 left-0 z-10 min-w-[180px] rounded border px-2.5 py-2 text-xs shadow-lg"
      :style="tooltipThemeStyle"
    >
      <div class="mb-1" :style="{ color: spec.theme.axis }">{{ tooltipData.title }}</div>
      <div
        v-for="row in tooltipData.rows"
        :key="row.name"
        class="flex justify-between gap-3 leading-5"
      >
        <span class="flex items-center">
          <span
            class="mr-1.5 inline-block h-2 w-2 shrink-0 rounded-[2px]"
            :style="{ backgroundColor: row.color }"
          ></span>
          {{ row.name }}
        </span>
        <span class="tabular-nums">{{ row.text }}</span>
      </div>
      <div
        v-if="tooltipData.total"
        class="mt-1 flex justify-between gap-3 border-t pt-1 leading-5"
        :style="{ borderColor: spec.theme.line }"
      >
        <span>{{ tooltipData.total.label }}</span>
        <span class="tabular-nums">{{ tooltipData.total.text }}</span>
      </div>
    </div>
  </div>
</template>
