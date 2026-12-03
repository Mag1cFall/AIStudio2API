<script setup lang="ts">
import { ref } from 'vue'
import { useI18n } from '@/i18n'
import UiIcon from '@/playground/ui/UiIcon.vue'
import MediaViewDialog from './MediaViewDialog.vue'

// src 是视频地址
const props = defineProps<{ src: string }>()
const { t } = useI18n()
const element = ref<HTMLVideoElement>()
const playing = ref(false)
const largeView = ref(false)
// portrait 为视频是否竖屏，加载后按视频实际宽高确定
const portrait = ref(false)

// toggle 播放或暂停
function toggle(): void {
  const video = element.value!
  if (video.paused) void video.play()
  else video.pause()
}

// openLargeView 暂停预览并在对话框中打开大图查看
function openLargeView(): void {
  element.value!.pause()
  largeView.value = true
}

// save 下载视频文件
function save(): void {
  const link = document.createElement('a')
  link.href = props.src
  link.download = 'video.mp4'
  link.click()
}
</script>

<template>
  <div class="gallery-video" :class="portrait ? 'nine-by-sixteen' : 'sixteen-by-nine'">
    <div class="video-container">
      <video
        ref="element"
        class="video"
        :src="src"
        loop
        playsinline
        @loadedmetadata="portrait = element!.videoHeight > element!.videoWidth"
        @play="playing = true"
        @pause="playing = false"
        @click="toggle"
      ></video>
      <div class="bottom-controls-container">
        <button
          v-tooltip="playing ? t('pg.pauseVideo') : t('pg.playVideo')"
          type="button"
          ms-button
          class="ms-button-borderless ms-button-icon"
          :aria-label="playing ? t('pg.pauseVideo') : t('pg.playVideo')"
          @click="toggle"
        >
          <UiIcon :name="playing ? 'pauseCircle' : 'playCircle'" :size="20" />
        </button>
        <span class="spacer"></span>
        <button
          v-tooltip="t('pg.largeView')"
          type="button"
          ms-button
          class="ms-button-borderless ms-button-icon ms-button-small"
          :aria-label="t('pg.largeView')"
          @click="openLargeView"
        >
          <UiIcon name="fullscreen" :size="20" />
        </button>
        <button
          v-tooltip="t('pg.download')"
          type="button"
          ms-button
          class="ms-button-borderless ms-button-icon ms-button-small"
          :aria-label="t('pg.downloadVideo')"
          @click="save"
        >
          <UiIcon name="download" :size="20" />
        </button>
      </div>
    </div>
    <MediaViewDialog
      v-model:open="largeView"
      :title="t('pg.generatedVideo')"
      :src="src"
      @download="save"
    />
  </div>
</template>

<style scoped>
.gallery-video {
  width: 100%;
}

.sixteen-by-nine {
  max-width: 520px;
}

.nine-by-sixteen {
  max-width: 300px;
}

.sixteen-by-nine .video {
  aspect-ratio: 16 / 9;
}

.nine-by-sixteen .video {
  aspect-ratio: 9 / 16;
}

.video-container {
  position: relative;
  display: flex;
  overflow: clip;
  border-radius: 8px;
}

.video {
  width: 100%;
  transition: scale 0.2s ease-in-out;
}

.gallery-video:hover .video {
  scale: 1.05;
}

.bottom-controls-container {
  position: absolute;
  right: 0;
  bottom: 0;
  left: 0;
  display: flex;
  align-items: center;
  gap: 4px;
  padding: 8px;
  background: linear-gradient(180deg, transparent, rgb(0 0 0 / 20%) 30%, rgb(0 0 0 / 33%));
}

.bottom-controls-container .spacer {
  flex: 1;
}

.bottom-controls-container button {
  background: transparent;
  color: #fff;
}
</style>
