<script setup lang="ts">
import {
  DialogClose,
  DialogContent,
  DialogOverlay,
  DialogPortal,
  DialogRoot,
  DialogTitle,
} from 'reka-ui'
import { nextTick, onBeforeUnmount, ref, useTemplateRef, watch } from 'vue'
import { useI18n } from '@/i18n'
import { reducedMotion } from '@/motion'
import UiIcon from './UiIcon.vue'

const open = defineModel<boolean>('open', { required: true })
// back 表示标题前显示返回按钮，点按时发出 back
const props = withDefaults(defineProps<{ title: string; width?: string; back?: boolean }>(), {
  width: '550px',
  back: false,
})
const emit = defineEmits<{ back: [] }>()
const { t } = useI18n()
// shown 在首次打开后保持为真，面板首次打开前不挂载浮层与内容
const shown = ref(open.value)
const header = useTemplateRef<HTMLElement>('header')
const actions = useTemplateRef<HTMLElement>('actions')
// layoutWidth 是面板当前生效的布局宽度，收窄过渡期间暂留宽尺寸，结束后再落定目标宽度
const layoutWidth = ref(props.width)
// contentWidth 在面板收窄过渡期间把内容区锁定为目标宽度，避免逐帧重排与收尾跳变
const contentWidth = ref<string>()
// exitFrom 与 exitActionsShift 记录宽度过渡被关闭打断时的即时水平偏移，让退场从当前位置平滑滑出
const exitFrom = ref<string>()
const exitActionsShift = ref<string>()
let resizeSeq = 0
let resizeAnims: Animation[] = []
let exitResetTimer = 0

// cancelResize 结束进行中的宽度合成动画并同步目标宽度
function cancelResize(): void {
  window.clearTimeout(exitResetTimer)
  resizeSeq++
  for (const animation of resizeAnims) animation.cancel()
  resizeAnims = []
  exitFrom.value = undefined
  exitActionsShift.value = undefined
  layoutWidth.value = props.width
  contentWidth.value = undefined
}

watch(open, (value) => {
  shown.value ||= value
  if (value) {
    cancelResize()
    return
  }
  const panel = header.value?.parentElement
  if (resizeAnims.length > 0 && panel && !reducedMotion()) {
    const currentLeft = panel.getBoundingClientRect().left
    const currentLayout = panel.offsetWidth
    const fromX = currentLeft - (window.innerWidth - currentLayout)
    resizeSeq++
    for (const animation of resizeAnims) animation.cancel()
    resizeAnims = []
    exitFrom.value = `${fromX}px`
    exitActionsShift.value = `${-fromX}px`
    window.clearTimeout(exitResetTimer)
    exitResetTimer = window.setTimeout(cancelResize, 320)
    return
  }
  cancelResize()
})

// 宽度变化时用 GPU 合成层的 translateX 过渡左缘位置，右侧操作区同步反向抵消以固定在右缘
watch(
  () => props.width,
  async (next, previous) => {
    if (next === previous) return
    const panel = header.value?.parentElement
    if (!open.value || !shown.value || !panel || reducedMotion()) {
      cancelResize()
      return
    }
    const viewport = window.innerWidth
    const prevPx = Math.min(Number.parseFloat(previous ?? '550') || 550, viewport)
    const nextPx = Math.min(Number.parseFloat(next) || 550, viewport)
    // 无进行中动画时由起止宽度直接计算左右位移
    let beforeLeft = viewport - prevPx
    let currentLayout = prevPx
    if (resizeAnims.length > 0) {
      beforeLeft = panel.getBoundingClientRect().left
      currentLayout = panel.offsetWidth
    }
    const afterLeft = viewport - nextPx
    if (Math.abs(beforeLeft - afterLeft) < 1) {
      cancelResize()
      return
    }
    const seq = ++resizeSeq
    for (const animation of resizeAnims) animation.cancel()
    resizeAnims = []

    const expanding = nextPx >= currentLayout
    let startX: number
    let endX: number
    if (expanding) {
      layoutWidth.value = next
      contentWidth.value = undefined
      const layoutLeft = viewport - nextPx
      startX = beforeLeft - layoutLeft
      endX = 0
    } else {
      layoutWidth.value = `${currentLayout}px`
      // 扣除面板左右各 1px 边框，保持内容区与收窄后实际内宽一致
      contentWidth.value = `${Math.max(0, nextPx - 2)}px`
      const layoutLeft = viewport - currentLayout
      startX = beforeLeft - layoutLeft
      endX = afterLeft - layoutLeft
    }

    await nextTick()
    if (seq !== resizeSeq || !open.value) return
    const timing: KeyframeAnimationOptions = {
      duration: 300,
      easing: 'cubic-bezier(0.4, 0, 0.2, 1)',
      fill: 'forwards',
    }
    const panelAnim = panel.animate(
      [{ transform: `translateX(${startX}px)` }, { transform: `translateX(${endX}px)` }],
      timing,
    )
    const running = [panelAnim]
    if (actions.value) {
      running.push(
        actions.value.animate(
          [{ transform: `translateX(${-startX}px)` }, { transform: `translateX(${-endX}px)` }],
          timing,
        ),
      )
    }
    resizeAnims = running
    panelAnim.onfinish = () => {
      if (seq !== resizeSeq) return
      if (expanding) {
        for (const animation of resizeAnims) animation.cancel()
        resizeAnims = []
        return
      }
      layoutWidth.value = next
      contentWidth.value = undefined
      void nextTick(() => {
        if (seq !== resizeSeq) return
        for (const animation of resizeAnims) animation.cancel()
        resizeAnims = []
      })
    }
  },
)

onBeforeUnmount(cancelResize)

// focusInitial 打开面板时把焦点交给内容中带 autofocus 的元素，没有时保留默认的首个可聚焦元素
function focusInitial(event: Event): void {
  const field = (event.target as HTMLElement).querySelector<HTMLElement>('[autofocus]')
  if (!field) return
  event.preventDefault()
  field.focus()
}
</script>

<template>
  <DialogRoot v-model:open="open">
    <DialogPortal v-if="shown">
      <DialogOverlay class="ms-panel-overlay" />
      <DialogContent
        class="ms-panel"
        :style="{ width: layoutWidth, '--panel-exit-from': exitFrom }"
        :aria-describedby="undefined"
        @open-auto-focus="focusInitial"
      >
        <div ref="header" class="ms-panel-header" :class="{ 'has-back': back }">
          <button
            v-if="back"
            v-tooltip.below="t('common.goBack')"
            type="button"
            ms-button
            class="ms-button-borderless ms-button-icon ms-button-small"
            :aria-label="t('common.goBack')"
            @click="emit('back')"
          >
            <UiIcon name="arrowBack" :size="20" />
          </button>
          <DialogTitle class="ms-panel-title">{{ title }}</DialogTitle>
          <div
            ref="actions"
            class="ms-panel-actions"
            :style="exitActionsShift ? { transform: `translateX(${exitActionsShift})` } : undefined"
          >
            <slot name="status" />
            <DialogClose
              type="button"
              ms-button
              class="ms-button-borderless ms-button-icon ms-button-small"
              :aria-label="t('common.closePanel')"
            >
              <UiIcon name="close" :size="20" />
            </DialogClose>
          </div>
        </div>
        <div
          class="ms-panel-content"
          :style="contentWidth ? { width: contentWidth, maxWidth: '100%' } : undefined"
        >
          <slot />
        </div>
      </DialogContent>
    </DialogPortal>
  </DialogRoot>
</template>

<style scoped>
.ms-panel-overlay {
  position: fixed;
  z-index: 900;
  inset: 0;
  backdrop-filter: blur(8px);
  background-color: var(--color-v3-overlay-background);
}

.ms-panel {
  position: fixed;
  z-index: 901;
  top: var(--desktop-titlebar, 0px);
  right: 0;
  bottom: 0;
  display: flex;
  flex-direction: column;
  max-width: 100dvw;
  contain: layout style;
  border: 1px solid var(--color-v3-outline-var);
  background-color: var(--color-v3-surface);
  color: var(--color-v3-text);
  box-shadow: var(--shadow-v3-md);
  animation: ms-panel-enter 300ms ease-in-out;
}

.ms-panel[data-state='closed'] {
  animation: ms-panel-exit 300ms ease-in-out forwards;
}

.ms-panel-header {
  display: flex;
  align-items: center;
  gap: 8px;
  padding: 18px 12px 18px 20px;
}

/* has-back 为带返回按钮的标题栏：按钮距面板左边 12px，与官网 Selected model 面板相同 */
.ms-panel-header.has-back {
  padding-left: 12px;
}

.ms-panel-title {
  flex: 1;
  margin: 0;
  font-size: 16px;
  font-weight: 600;
  line-height: 24px;
}

.ms-panel-actions {
  display: flex;
  flex-shrink: 0;
  align-items: center;
  gap: 8px;
}

.ms-panel-content {
  display: flex;
  flex: 1;
  flex-direction: column;
  min-height: 0;
  overflow: auto;
  padding: 0 16px 24px;
  color: var(--mat-sys-on-surface-variant);
  line-height: 17.5px;
}

@keyframes ms-panel-enter {
  from {
    transform: translateX(100%);
  }
}

@keyframes ms-panel-exit {
  from {
    transform: translateX(var(--panel-exit-from, 0px));
  }

  to {
    transform: translateX(100%);
  }
}
</style>
