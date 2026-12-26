<script setup lang="ts">
import {
  computed,
  nextTick,
  onActivated,
  onDeactivated,
  onMounted,
  onUnmounted,
  ref,
  watch,
} from 'vue'
import { useI18n } from '@/i18n'
import { truncateCodePoints } from '@/text'
import ChatTurn from './ChatTurn.vue'
import ItemsScrollbar, { type ScrollbarItem } from './ItemsScrollbar.vue'
import { usePlayground } from './session'
import { editable } from './shortcuts'
import type { Part } from './types'

defineProps<{ sideBySide?: boolean }>()
const { t } = useI18n()
const { session } = usePlayground()

const scroller = ref<HTMLElement>()
const content = ref<HTMLElement>()
const scrollbar = ref<InstanceType<typeof ItemsScrollbar>>()

const streamingIndex = computed(() => (session.running ? session.turns.length - 1 : -1))
// renderBatch 是打开对话后每帧渲染的轮次数，长对话从末尾一批开始逐帧向前补齐，每帧翻倍到 maxRenderBatch
let renderBatch = 1
const maxRenderBatch = 12
const firstShown = ref(0)
let filling = 0
let fillFrame = 0
// codeFont 是代码块的字体，首批轮次等它载入或载入失败后才排版，代码按最终字体换行，之后不因字体晚到而改变高度
const codeFont = '1em "Google Sans Code Variable"'

// scheduleFill 在下一帧绘制之后的任务中向前多渲染一批，每批轮次的排版各在一帧里完成
function scheduleFill(first = false): void {
  fillFrame = requestAnimationFrame(() => (filling = window.setTimeout(() => void fill(first))))
}

// fill 从末尾向前逐批补齐轮次：首批等待代码字体就绪并填满首屏后滚到底部
// 后续批次在用户已停止跟随且停在临时顶部（scrollTop <= 1）时补偿新增高度以保持视口稳定
async function fill(first: boolean): Promise<void> {
  if (first) await document.fonts.load(codeFont).catch(() => [])
  const prevHeight = scroller.value?.scrollHeight ?? 0
  const prevTop = scroller.value?.scrollTop ?? 0
  firstShown.value = Math.max(0, firstShown.value - renderBatch)
  if (!first) renderBatch = Math.min(maxRenderBatch, renderBatch * 2)
  await nextTick()
  // 等待字体与更新期间切换对话时组件已卸载，补齐随之结束
  if (!scroller.value) return
  const element = scroller.value
  if (first) {
    if (firstShown.value > 0 && element.scrollHeight <= element.clientHeight) return fill(true)
    follow()
  } else if (detached && prevTop <= 1 && element.scrollTop <= 1) {
    const added = element.scrollHeight - prevHeight
    if (added > 0) {
      element.scrollTop += added
      lastTop = element.scrollTop
    }
  }
  if (firstShown.value > 0) scheduleFill()
}
// detached 表示用户向上滚动后停止自动跟随，回到底部时恢复
// lastTop 为判断向上滚动的基准位置（跟随时取跟随目标，其余取当前位置），lastHeight 为当时的可见高度
let detached = false
let lastTop = 0
let lastHeight = 0
watch(
  () => session.turns,
  (turns) => {
    cancelAnimationFrame(fillFrame)
    window.clearTimeout(filling)
    detached = false
    renderBatch = 1
    // 长对话的末尾一批也在下一帧之后渲染，不与打开对话时的页面更新挤在同一个任务里；正在生成的末尾轮次尚无内容，不计入已有轮次
    const settled = session.running ? turns.length - 1 : turns.length
    firstShown.value = settled > renderBatch ? turns.length : 0
    if (firstShown.value > 0) scheduleFill(true)
    else void nextTick(() => follow(true))
  },
  { immediate: true },
)
// responseTurn 表示用户轮次只含函数响应，显示在上一轮的函数调用块内
const responseTurn = (index: number): boolean => {
  const turn = session.turns[index]
  return (
    turn?.role === 'user' &&
    turn.parts.length > 0 &&
    turn.parts.every((part) => part.functionResponse !== undefined)
  )
}
const responses = (index: number): Part[] | undefined =>
  responseTurn(index + 1) ? session.turns[index + 1]!.parts : undefined
// scrollbarItems 与官网一致：每组连续的用户轮次一个导航点，提示为第一段文字的前 39 个字符
const scrollbarItems = computed<ScrollbarItem[]>(() => {
  const items: ScrollbarItem[] = []
  let group: string | null = null
  for (const [index, turn] of session.turns.entries()) {
    if (turn.role !== 'user' || responseTurn(index)) {
      group = null
      continue
    }
    const text = turn.parts.find((part) => part.text)?.text ?? ''
    if (group === null) {
      group = turn.id
      items.push({
        id: turn.id,
        label: text ? truncateCodePoints(text, 39, '...') : t('pg.userTurn'),
      })
    }
  }
  return items
})

let scrollingTimer = 0
const scrolled = ref(false)
const scrollable = ref(false)
const atBottom = ref(true)
const userScrolling = ref(false)

// measure 更新对话是否可滚动以及是否处于底部（1px 误差内）
function measure(): void {
  const element = scroller.value!
  scrollable.value = element.scrollHeight > element.clientHeight
  atBottom.value = element.scrollTop >= element.scrollHeight - element.clientHeight - 1
}

// follow 滚到底部；已解除自动跟随时跳过，force 为 true 时重新跟随
function follow(force = false): void {
  const element = scroller.value
  if (!element) return
  if (force) detached = false
  if (detached) return
  const max = element.scrollHeight - element.clientHeight
  lastTop = max
  lastHeight = element.clientHeight
  if (element.scrollTop >= max - 1) return
  element.scrollTop = max
  atBottom.value = true
}

// onScroll 在向上滚动超过 1 + grown（容忍子像素舍入与视口增高）时解除自动跟随，回到底部时恢复
function onScroll(): void {
  const element = scroller.value!
  const max = element.scrollHeight - element.clientHeight
  const rawTop = Math.max(0, element.scrollTop)
  const bottom = rawTop >= max - 1
  const grown = Math.max(0, element.clientHeight - lastHeight)
  if (lastTop <= max && lastTop - rawTop > 1 + grown) detached = true
  if (bottom) detached = false
  if (detached || bottom || rawTop > lastTop) lastTop = bottom ? max : rawTop
  lastHeight = element.clientHeight
  scrolled.value = rawTop > 0
  atBottom.value = bottom
  userScrolling.value = true
  window.clearTimeout(scrollingTimer)
  scrollingTimer = window.setTimeout(() => (userScrolling.value = false), 200)
}

// edge 是滚动区上沿在页面中的位置
let edge = 0
// keepPlace 在滚动区上沿移动时同样移动滚动位置，正在看的内容留在原处；停在对话开头时不移动，第一条保持完整
function keepPlace(): void {
  const element = scroller.value!
  const { top } = element.getBoundingClientRect()
  if (lastTop > 0 && top !== edge) element.scrollTop = lastTop = Math.max(0, lastTop + top - edge)
  edge = top
}

// resize 在内容或容器尺寸变化时跟随到底部，编辑轮次时不跳转滚动位置
const resize = new ResizeObserver(() => {
  keepPlace()
  if (!content.value?.querySelector('.edit-textarea')) follow()
  measure()
})
function observe(): void {
  resize.observe(content.value!)
  resize.observe(scroller.value!)
}
// 可见高度由尺寸观察的首次回调经 follow 记录，挂载时不读取布局
onMounted(observe)
onDeactivated(() => resize.disconnect())
onActivated(() => {
  if (!scroller.value) return
  scroller.value.scrollTop = lastTop
  observe()
})
watch(
  () => session.running,
  (running) => {
    if (running) void nextTick(() => follow(true))
  },
)

// onScrollerKeydown 与官网一致：Alt 加上下方向键聚焦右侧轮次导航
function onScrollerKeydown(event: KeyboardEvent): void {
  if (editable(event.target)) return
  if (
    (event.key === 'ArrowUp' || event.key === 'ArrowDown') &&
    event.altKey &&
    !event.shiftKey &&
    !event.ctrlKey &&
    !event.metaKey
  ) {
    event.preventDefault()
    scrollbar.value?.focusActive()
  }
}

onUnmounted(() => {
  window.clearTimeout(scrollingTimer)
  cancelAnimationFrame(fillFrame)
  window.clearTimeout(filling)
  resize.disconnect()
})
</script>

<template>
  <div class="ms-chat-session" :class="{ 'side-by-side': sideBySide }">
    <div
      ref="scroller"
      class="chat-scroller"
      tabindex="-1"
      :style="{ '--ms-autoscroll-container-scrolled': scrolled ? 1 : 0 }"
      @scroll.passive="onScroll"
      @keydown="onScrollerKeydown"
    >
      <div ref="content" class="chat-session-content">
        <template v-for="(turn, index) in session.turns" :key="turn.id">
          <ChatTurn
            v-if="index >= firstShown && !responseTurn(index)"
            :turn="turn"
            :index="index"
            :streaming="index === streamingIndex"
            :show-label="index === 0 || session.turns[index - 1]?.role !== turn.role"
            :responses="responses(index)"
          />
        </template>
      </div>
    </div>
    <ItemsScrollbar
      v-if="scrollable && session.turns.length > 0"
      ref="scrollbar"
      :items="scrollbarItems"
      :scroller="scroller"
      :scrolling="userScrolling"
    />
    <div v-if="scrollable && !atBottom && session.turns.length > 0" class="bottom-overlay"></div>
  </div>
</template>

<style scoped>
.ms-chat-session {
  position: relative;
  display: flex;
  flex: 1;
  flex-direction: column;
  min-height: 0;
}

.chat-scroller {
  --ms-autoscroll-container-padding-top: 20px;

  flex: 1;
  min-height: 0;
  margin-top: 12px;
  overflow-y: auto;
  padding-top: var(--ms-autoscroll-container-padding-top);
  container-type: inline-size;
  outline: none;
  scrollbar-width: none;
}

.chat-scroller::-webkit-scrollbar {
  display: none;
}

@media screen and (max-width: 768px) {
  .chat-scroller {
    --ms-autoscroll-container-padding-top: 12px;
  }
}

.side-by-side .chat-scroller {
  --ms-autoscroll-container-padding-top: 12px;

  margin-top: 0;
  padding: var(--ms-autoscroll-container-padding-top) 20px 0;
}

@media screen and (max-width: 768px) {
  .side-by-side .chat-scroller {
    padding: var(--ms-autoscroll-container-padding-top) 16px 0;
  }
}

/* 轮次之间的 8 px 间距由 gap 给出，补入轮次时已有轮次的样式不变 */
.chat-session-content {
  display: flex;
  flex-direction: column;
  gap: 8px;
  max-width: 1000px;
  margin: 0 auto;
  padding: 0 20px 24px;
}

.side-by-side .chat-session-content {
  padding: 0 0 24px;
}

.bottom-overlay {
  position: absolute;
  z-index: 2;
  right: 0;
  bottom: 0;
  left: 0;
  height: 60px;
  background: linear-gradient(to top, var(--color-v3-surface) 0, transparent 95%);
  pointer-events: none;
}
</style>
