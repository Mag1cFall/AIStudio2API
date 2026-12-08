<script setup lang="ts">
import { onActivated, onBeforeUnmount, onDeactivated, ref, useTemplateRef, watch } from 'vue'

// active 为真时开始倒计时，到时发出 dismiss；resetKey 变化时重新计时，bar 为假时不显示底部倒计时条
const props = withDefaults(
  defineProps<{
    active: boolean
    duration?: number
    tag?: string
    bar?: boolean
    resetKey?: string | number
  }>(),
  { duration: 12000, tag: 'li', bar: true, resetKey: 0 },
)
const emit = defineEmits<{ dismiss: [] }>()

const progressBar = useTemplateRef<HTMLElement>('bar')
const hovered = ref(false)
const focused = ref(false)
// shown 是所在页面是否显示，切到管理端其他页面时为假
const shown = ref(true)
const visible = ref(document.visibilityState === 'visible')
let animation: Animation | undefined
// pausedAt 记录页面切走时已走过的毫秒数，切回后从该位置继续倒计时
let pausedAt = 0

// stop 取消当前倒计时动画，避免旧动画在重置或失活后触发 dismiss
function stop(): void {
  if (animation === undefined) return
  animation.onfinish = null
  animation.cancel()
  animation = undefined
}

// sync 在悬停、聚焦、页面不可见或所在页面切走时暂停倒计时，其余时候继续
function sync(): void {
  if (animation === undefined) return
  if (hovered.value || focused.value || !visible.value || !shown.value) animation.pause()
  else animation.play()
}

// start 从 elapsed 毫秒处开始或恢复倒计时动画
function start(elapsed: number): void {
  const element = progressBar.value
  stop()
  if (!props.active || !shown.value || element === null) return
  const current = element.animate([{ transform: 'scaleX(1)' }, { transform: 'scaleX(0)' }], {
    duration: props.duration,
    easing: 'linear',
    fill: 'forwards',
  })
  if (elapsed > 0) current.currentTime = Math.min(elapsed, props.duration)
  animation = current
  current.onfinish = () => {
    if (animation === current) emit('dismiss')
  }
  sync()
}

watch(
  [() => props.active, () => props.duration, () => props.resetKey, progressBar],
  () => {
    pausedAt = 0
    start(0)
  },
  { flush: 'post', immediate: true },
)
watch(
  shown,
  (active) => {
    if (!active) {
      if (typeof animation?.currentTime === 'number') pausedAt = animation.currentTime
      stop()
    } else if (props.active) {
      start(pausedAt)
    }
  },
  { flush: 'post' },
)
watch([hovered, focused, visible], sync)

// onFocusOut 在焦点移出整行时结束聚焦
function onFocusOut(event: FocusEvent): void {
  focused.value = (event.currentTarget as HTMLElement).contains(event.relatedTarget as Node | null)
}

// onVisibility 记录浏览器标签页是否可见
function onVisibility(): void {
  visible.value = document.visibilityState === 'visible'
}
document.addEventListener('visibilitychange', onVisibility)
onBeforeUnmount(() => {
  document.removeEventListener('visibilitychange', onVisibility)
  stop()
})
onActivated(() => (shown.value = true))
onDeactivated(() => (shown.value = false))
</script>

<template>
  <component
    :is="tag"
    class="relative"
    @pointerenter="hovered = true"
    @pointerleave="hovered = false"
    @focusin="focused = true"
    @focusout="onFocusOut"
  >
    <slot />
    <span
      v-if="active"
      ref="bar"
      class="pointer-events-none absolute inset-x-0 bottom-0 origin-left"
      :class="props.bar ? 'h-0.5 bg-blue-400/60' : 'invisible h-0'"
      aria-hidden="true"
    ></span>
  </component>
</template>
