<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import { useI18n } from '@/i18n'
import UiDialog from '@/playground/ui/UiDialog.vue'
import UiIcon from '@/playground/ui/UiIcon.vue'
import { attachmentKind, attachmentURL, downloadAttachment, viewer } from '../attachment'

const { t } = useI18n()
const item = computed(() => viewer.items[viewer.index])
const kind = computed(() => (item.value ? attachmentKind(item.value.part) : ''))
const src = computed(() =>
  viewer.open && item.value && kind.value !== 'text' ? attachmentURL(item.value.part) : '',
)
const several = computed(() => viewer.items.length > 1)
const title = computed(() => {
  const name = item.value?.name ?? ''
  return several.value ? `${name} (${viewer.index + 1} / ${viewer.items.length})` : name
})
// width 按官网 ms-view-media-dialog 区分各媒体弹窗宽度，可翻看时宽度固定，翻页按钮的位置不随图片大小移动，最宽到对话框的上限
const width = computed(() => {
  if (several.value) return 'var(--dialog-max-width)'
  if (kind.value === 'image') return 'fit-content'
  return { audio: '560px', text: '800px' }[kind.value as string] ?? 'var(--dialog-max-width)'
})

// zoomable 表示图片原尺寸大于显示尺寸，单击在适合窗口与原尺寸之间切换
const zoomable = ref(false)
const zoomed = ref(false)
watch(src, () => (zoomable.value = zoomed.value = false))
function measure(event: Event): void {
  const image = event.currentTarget as HTMLImageElement
  zoomable.value = image.naturalWidth > image.clientWidth
}

function step(offset: number): void {
  const index = viewer.index + offset
  if (index >= 0 && index < viewer.items.length) viewer.index = index
}

function onKeydown(event: KeyboardEvent): void {
  if (event.target instanceof HTMLMediaElement) return
  if (event.key === 'ArrowLeft') step(-1)
  else if (event.key === 'ArrowRight') step(1)
}

// swipeStart 是单指触摸的起点，放大查看、双指缩放、拖动播放进度与横向滚动代码时没有
let swipeStart: Touch | undefined
function onTouchStart(event: TouchEvent): void {
  const target = event.target as HTMLElement
  const free =
    event.touches.length === 1 &&
    !zoomed.value &&
    window.visualViewport!.scale === 1 &&
    !(target instanceof HTMLMediaElement) &&
    target.scrollWidth <= target.clientWidth
  swipeStart = free ? event.touches[0] : undefined
}
// onTouchEnd 在横向滑过 48 px 且明显大于纵向时翻页
function onTouchEnd(event: TouchEvent): void {
  if (swipeStart === undefined) return
  const end = event.changedTouches[0]!
  const x = end.clientX - swipeStart.clientX
  const y = end.clientY - swipeStart.clientY
  swipeStart = undefined
  if (Math.abs(x) > 48 && Math.abs(x) > 2 * Math.abs(y)) step(x < 0 ? 1 : -1)
}

watch(
  () => viewer.open,
  (open) => {
    if (open) window.addEventListener('keydown', onKeydown)
    else window.removeEventListener('keydown', onKeydown)
  },
)
</script>

<template>
  <UiDialog v-model:open="viewer.open" :title="title" :width="width" media>
    <template #header>
      <button
        v-tooltip.below="t('pg.download')"
        type="button"
        ms-button
        class="ms-button-borderless ms-button-icon"
        :aria-label="t('pg.download')"
        @click="item && downloadAttachment(item)"
      >
        <UiIcon name="download" :size="20" />
      </button>
    </template>
    <div
      class="viewer"
      :class="{ several }"
      :data-kind="kind"
      @touchstart.passive="onTouchStart"
      @touchend.passive="onTouchEnd"
    >
      <button
        v-if="several"
        type="button"
        class="step previous"
        :aria-label="t('pg.previousMedia')"
        :disabled="viewer.index === 0"
        @click="step(-1)"
      >
        <UiIcon name="chevronLeft" :size="24" />
      </button>
      <div v-if="kind === 'image'" class="image-container" :class="{ zoomed }">
        <img
          :key="src"
          class="main-image"
          :class="{ zoomable }"
          :src="src"
          :alt="item?.name"
          @load="measure"
          @click="zoomed = zoomable && !zoomed"
        />
      </div>
      <div v-else-if="kind === 'audio'" class="audio-container">
        <audio class="main-audio" :src="src" controls></audio>
      </div>
      <pre v-else-if="kind === 'text'" class="main-code" tabindex="0">{{ viewer.text }}</pre>
      <iframe v-else-if="kind === 'pdf'" class="main-pdf" :src="src" :title="item?.name"></iframe>
      <div v-else class="video-container">
        <video class="main-video" :src="src" controls playsinline></video>
      </div>
      <button
        v-if="several"
        type="button"
        class="step next"
        :aria-label="t('pg.nextMedia')"
        :disabled="viewer.index === viewer.items.length - 1"
        @click="step(1)"
      >
        <UiIcon name="chevronRight" :size="24" />
      </button>
    </div>
  </UiDialog>
</template>

<style scoped>
.viewer {
  /* --media-width 是对话框里放得下的最大宽度：对话框上限减去边框与左右内边距 */
  --media-width: calc(var(--dialog-max-width) - 34px);
}

.viewer.several {
  position: relative;
  display: flex;
  align-items: center;
  justify-content: center;
  height: calc(80dvh - 97px);
}

.viewer.several:is([data-kind='audio'], [data-kind='text'], [data-kind='pdf']) {
  padding: 0 52px;
}

.viewer.several > :not(.step) {
  flex: 1;
  min-width: 0;
}

/* 箭头叠在图片上，深色圆底配白色图标与浅色描边，深浅图片上都能看清 */
.step {
  position: absolute;
  z-index: 1;
  top: calc(50% - 20px);
  display: flex;
  align-items: center;
  justify-content: center;
  width: 40px;
  height: 40px;
  border: 1px solid rgb(255 255 255 / 45%);
  border-radius: 50%;
  background-color: rgb(0 0 0 / 55%);
  color: #fff;
  cursor: pointer;
}

.step:is(:hover, :focus-visible) {
  background-color: rgb(0 0 0 / 75%);
}

.step:disabled {
  opacity: 0.35;
  cursor: default;
}

.step.previous {
  left: 8px;
}

.step.next {
  right: 8px;
}

@media screen and (max-width: 600px) {
  .viewer {
    --media-width: calc(var(--dialog-max-width) - 2px);
  }

  .viewer.several:is([data-kind='text'], [data-kind='pdf']) {
    padding: 0;
  }
}

.image-container {
  display: grid;
  max-height: calc(80dvh - 97px);
  place-items: center;
}

.main-image {
  display: block;
  max-width: var(--media-width);
  max-height: calc(80dvh - 97px);
}

.main-image.zoomable {
  cursor: zoom-in;
}

.image-container.zoomed {
  max-width: var(--media-width);
  overflow: auto;
  place-items: safe center;
}

.zoomed .main-image {
  max-width: none;
  max-height: none;
  cursor: zoom-out;
}

.audio-container {
  display: flex;
  align-items: center;
  justify-content: center;
  padding: 16px;
}

.main-audio {
  width: 100%;
  max-width: 500px;
}

.main-code {
  max-height: 60vh;
  margin: 0;
  padding: 8px;
  overflow: auto;
  border-radius: 8px;
  background-color: var(--color-v3-surface-container);
  color: var(--color-v3-text);
  font-family: 'Google Sans Code', monospace;
  font-size: 13px;
  line-height: 1.5;
}

.main-pdf {
  display: block;
  width: 100%;
  height: calc(80dvh - 97px);
  border: none;
  border-radius: 8px;
  background: #fff;
}

.video-container {
  display: flex;
  max-width: 100%;
  width: 100%;
  max-height: calc(80dvh - 72px);
  padding: 12px 4px;
}

.main-video {
  width: 100%;
  border-radius: 12px;
  object-fit: contain;
}
</style>
