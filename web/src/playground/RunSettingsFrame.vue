<script setup lang="ts">
import { computed, nextTick, onActivated, onMounted, onUnmounted, ref, watch } from 'vue'
import { useConsole } from '@/console'
import { useI18n } from '@/i18n'
import UiIcon from '@/playground/ui/UiIcon.vue'
import '@/playground/styles/run-settings.css'

const props = withDefaults(
  defineProps<{
    open: boolean
    narrow: boolean
    resettable?: boolean
    codeButton?: boolean
    title?: string | undefined
  }>(),
  { resettable: true, codeButton: true, title: '' },
)
const emit = defineEmits<{ close: []; code: []; reset: [] }>()
const { t, locale } = useI18n()
// loading 是管理端各项数据的首次载入状态，模型目录到达前面板不显示设置
const loading = useConsole().loading
const header = ref<HTMLElement | null>(null)
const heading = ref<HTMLElement | null>(null)
// headingText 是运行设置标题栏显示的标题
const headingText = computed(() => props.title || t('pg.runSettings'))
// compact 表示标题放不下时获取代码按钮只显示图标
const compact = ref(false)
let fitSeq = 0
let lastHeaderWidth = 0
let resizeObserver: ResizeObserver | undefined

// fit 先显示获取代码按钮的文字，下一帧标题因此被截断时改为只显示图标
async function fit(): Promise<void> {
  const seq = ++fitSeq
  const current = heading.value
  if (current === null || current.clientWidth === 0) return
  compact.value = false
  await nextTick()
  await new Promise((resolve) => requestAnimationFrame(resolve))
  if (seq !== fitSeq) return
  const element = heading.value
  if (element === null || element.clientWidth === 0) return
  compact.value = element.scrollWidth > element.clientWidth
}

// refit 在挂载、页面重新激活、宽度变化、网页字体载入完成与语言或标题变化后重新测量标题
function refit(): void {
  void fit()
}

onMounted(() => {
  refit()
  document.fonts.addEventListener('loadingdone', refit)
  if (header.value) {
    resizeObserver = new ResizeObserver((entries) => {
      const width = Math.round(entries[0]?.contentRect.width ?? 0)
      if (width === lastHeaderWidth) return
      lastHeaderWidth = width
      if (width > 0) refit()
    })
    resizeObserver.observe(header.value)
  }
})
onActivated(refit)
onUnmounted(() => {
  document.fonts.removeEventListener('loadingdone', refit)
  resizeObserver?.disconnect()
})
watch(
  [locale, () => props.title, () => props.open, () => props.codeButton, () => props.resettable],
  refit,
)
</script>

<template>
  <aside class="ms-run-settings" :class="{ expanded: open, narrow }" :inert="!open">
    <div ref="header" class="overlay-header">
      <h2 ref="heading" v-tooltip.overflow="headingText" class="header-label">
        {{ headingText }}
      </h2>
      <div class="right">
        <button
          v-if="codeButton"
          v-tooltip.below="t('pg.getCodeTip')"
          type="button"
          ms-button
          class="ms-button-borderless ms-button-small"
          :class="{ 'ms-button-icon': compact }"
          :aria-label="t('pg.getCode')"
          @click="emit('code')"
        >
          <UiIcon name="code" :size="18" />
          <template v-if="!compact">{{ t('pg.getCode') }}</template>
        </button>
        <button
          v-if="resettable"
          v-tooltip.below="t('pg.resetSettings')"
          type="button"
          ms-button
          class="ms-button-borderless ms-button-icon ms-button-small"
          :aria-label="t('pg.resetSettings')"
          @click="emit('reset')"
        >
          <UiIcon name="resetSettings" :size="18" />
        </button>
        <button
          v-tooltip.below="t('pg.closeSettings')"
          type="button"
          ms-button
          class="ms-button-borderless ms-button-icon ms-button-small"
          :aria-label="t('pg.closeSettings')"
          @click="emit('close')"
        >
          <UiIcon name="close" :size="18" />
        </button>
      </div>
    </div>
    <div class="scrollable-area">
      <slot v-if="!loading.models" />
    </div>
  </aside>
</template>

<style scoped>
.ms-run-settings {
  display: flex;
  flex-direction: column;
  flex-shrink: 0;
  width: 300px;
  height: 100%;
  overflow: hidden;
  border-left: 1px solid var(--color-v3-outline-var);
  color: var(--color-run-settings-text);
  user-select: none;
  transition:
    width 200ms ease-in,
    opacity 200ms ease-in,
    border-left-width 200ms ease-in;
}

.ms-run-settings:not(.narrow) > * {
  min-width: 299px;
}

.ms-run-settings:not(.expanded):not(.narrow) {
  width: 0;
  border-left-width: 0;
  opacity: 0;
}

.ms-run-settings.narrow {
  position: fixed;
  z-index: 5;
  top: var(--desktop-titlebar, 0px);
  right: 0;
  bottom: 0;
  height: auto;
  backdrop-filter: blur(3px);
  background: var(--color-v3-surface-container);
  opacity: 0;
  pointer-events: none;
  transform: translate(100%);
  transition:
    transform 0.2s cubic-bezier(0.4, 0, 0.2, 0),
    opacity 0.2s cubic-bezier(0.4, 0, 0.2, 0);
}

.ms-run-settings.narrow.expanded {
  opacity: 1;
  pointer-events: auto;
  transform: translate(0);
}

.overlay-header {
  display: flex;
  gap: 8px;
  align-items: center;
  justify-content: space-between;
  padding: 16px 16px 0;
}

.header-label {
  min-width: 0;
  margin: 0;
  overflow: hidden;
  font-size: 12px;
  font-weight: 400;
  line-height: 18px;
  text-overflow: ellipsis;
  white-space: nowrap;
}

.right {
  display: flex;
  flex-shrink: 0;
  align-items: center;
  margin-left: auto;
}

.scrollable-area {
  display: flex;
  flex: 1;
  flex-direction: column;
  min-height: 0;
  overflow: hidden auto;
  padding: 16px;
  scrollbar-gutter: stable;
}
</style>
