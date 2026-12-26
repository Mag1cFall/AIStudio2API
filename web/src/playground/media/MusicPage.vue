<script setup lang="ts">
import { computed, onDeactivated, onUnmounted, reactive, ref, watch } from 'vue'
import { useRoute } from 'vue-router'
import { serviceURL } from '@/base'
import { useConsole } from '@/console'
import { useI18n, type TranslationKey } from '@/i18n'
import { useMediaQuery } from '../media-query'
import { fileMIME } from '../file-types'
import type { IconName } from '@/playground/ui/icons'
import UiIcon from '@/playground/ui/UiIcon.vue'
import UiDialog from '@/playground/ui/UiDialog.vue'
import CodeDialog from '../CodeDialog.vue'
import RunSettingsFrame from '../RunSettingsFrame.vue'
import ModelCard from '../ModelCard.vue'
import AddMediaButton from './AddMediaButton.vue'
import AudioFooter from './AudioFooter.vue'
import CopyPromptButton from './CopyPromptButton.vue'
import MediaLayout from './MediaLayout.vue'
import ModelEmptyState, { type Example, type Starter } from './ModelEmptyState.vue'
import MusicComposer from './MusicComposer.vue'
import RealtimeMusic from './RealtimeMusic.vue'
import RealtimeMusicSettings from './RealtimeMusicSettings.vue'
import SttButton from './SttButton.vue'
import { readImage } from './api'
import {
  musicCode,
  musicCodeOptions,
  realtimeMusicCode,
  type MusicCodeLanguage,
} from './music-code'
import { dataURL } from '../protocols'
import { useRealtimeMusic } from './realtime-music'
import { useMusic, type MusicView } from './music'

const route = useRoute()
const { t, logText } = useI18n()
const store = useConsole()
const music = useMusic()
const { state, currentModel, accepts, source } = music
const codeOpen = ref(false)
const confirmNew = ref(false)
const dragging = ref(false)
const maxAttachments = 10
// failedImageURLs 记录浏览器无法解码的图片 data URL，缩略图改显文件图标与文件名
const failedImageURLs = reactive(new Set<string>())

function imagePreviewFailed(url: string): boolean {
  return failedImageURLs.has(url)
}

function markImagePreviewFailed(url: string): void {
  failedImageURLs.add(url)
}

interface MusicStarter extends Starter {
  audio: string
}

interface MusicExample extends Example {
  audio: string
}

const zero = computed(() => ({
  starters: [
    {
      title: t('zero.music.starter1'),
      prompt: t('zero.music.starter1Prompt'),
      audio: 'https://www.gstatic.com/aistudio/lyria/zero-state/born-for-this-moment.wav',
    },
    {
      title: t('zero.music.starter2'),
      prompt: t('zero.music.starter2Prompt'),
      audio: 'https://www.gstatic.com/aistudio/lyria/zero-state/smiling-through-the-static.wav',
    },
    {
      title: t('zero.music.starter3'),
      prompt: t('zero.music.starter3Prompt'),
      audio: 'https://www.gstatic.com/aistudio/lyria/zero-state/again-and-again.wav',
    },
  ] satisfies MusicStarter[],
  examples: [
    {
      title: t('zero.music.example1'),
      prompt: t('zero.music.example1Prompt'),
      preview: 'https://www.gstatic.com/aistudio/zero-state/lyria_3_orchestra_cover.webp',
      audio: 'https://www.gstatic.com/aistudio/lyria/zero-state/lyria-song-4.mp3',
    },
    {
      title: t('zero.music.example2'),
      prompt: t('zero.music.example2Prompt'),
      preview: 'https://www.gstatic.com/aistudio/zero-state/lyria_3_synthwave_cover.webp',
      audio: 'https://www.gstatic.com/aistudio/lyria/zero-state/again-and-again.wav',
    },
  ] satisfies MusicExample[],
}))

// tips 是官网音乐编辑器的两组提示，每次打开编辑器各随机取一条
const tips: { title: TranslationKey; icon: IconName; items: TranslationKey[] }[] = [
  {
    title: 'pg.musicTipStructure',
    icon: 'modeSpeech',
    items: [
      'pg.musicTipStructure1',
      'pg.musicTipStructure2',
      'pg.musicTipStructure3',
      'pg.musicTipStructure4',
      'pg.musicTipStructure5',
    ],
  },
  {
    title: 'pg.musicTipDetails',
    icon: 'modeMusic',
    items: [
      'pg.musicTipDetails1',
      'pg.musicTipDetails2',
      'pg.musicTipDetails3',
      'pg.musicTipDetails4',
      'pg.musicTipDetails5',
      'pg.musicTipDetails6',
      'pg.musicTipDetails7',
    ],
  },
]
const tipIndex = ref(tips.map((tip) => Math.floor(Math.random() * tip.items.length)))
const viewOptions: { value: MusicView; icon: IconName; label: TranslationKey }[] = [
  { value: 'text', icon: 'editNote', label: 'pg.musicText' },
  { value: 'composer', icon: 'layout', label: 'pg.musicComposer' },
]
// handset 与官网一致，768 px 及以下视图切换只显示图标
const handset = useMediaQuery('(max-width: 768px)')
const toggle = ref<HTMLElement>()
const indicator = ref('')
function placeIndicator(): void {
  const button = toggle.value?.querySelector<HTMLElement>('[aria-checked="true"]')
  indicator.value = button
    ? `transform: translate(${button.offsetLeft}px, ${button.offsetTop}px); width: ${button.offsetWidth}px; height: ${button.offsetHeight}px`
    : ''
}
const toggleResize = new ResizeObserver(placeIndicator)
watch(toggle, (element, previous) => {
  if (previous) toggleResize.unobserve(previous)
  if (element) toggleResize.observe(element)
})
const realtime = computed(() => currentModel.value?.methods.includes('bidiGenerateMusic') ?? false)
const realtimeMusic = useRealtimeMusic()
const canRun = computed(() => currentModel.value !== undefined && state.prompt.trim() !== '')
const fileName = computed(() => {
  const name = state.title.trim() || state.audio?.name || 'music'
  return /\.(wav|mp3)$/.test(name)
    ? name
    : `${name}.${state.audio?.name.split('.').at(-1) ?? 'mp3'}`
})

function openEditor(prompt = '', audio?: string): void {
  tipIndex.value = tips.map((tip) => Math.floor(Math.random() * tip.items.length))
  music.edit(
    prompt,
    audio ? { url: audio, name: audio.split('/').at(-1)!, sample: true } : undefined,
  )
}

// requestNewSession 与官网一致：已有提示词、图片或音频时先确认再清空
function requestNewSession(): void {
  if (!state.editing || realtime.value) return
  if (state.prompt !== '' || state.attachments.length > 0 || state.audio !== undefined)
    confirmNew.value = true
  else music.newSession()
}

function confirmNewSession(): void {
  confirmNew.value = false
  music.newSession()
}

// addFiles 加入当前模型接受的图片与音频
async function addFiles(files: File[]): Promise<void> {
  const accepted = files.filter((file) => music.acceptsFile(fileMIME(file)))
  for (const file of accepted.slice(0, maxAttachments - state.attachments.length))
    state.attachments.push({ ...(await readImage(file)), name: file.name })
}

function onDrop(event: DragEvent): void {
  dragging.value = false
  void addFiles([...event.dataTransfer!.files])
}

function appendText(text: string): void {
  state.prompt = state.prompt ? `${state.prompt.trimEnd()} ${text}` : text
}

function onKeydown(event: KeyboardEvent): void {
  if (
    event.key === 'Enter' &&
    (event.ctrlKey || event.metaKey) &&
    !event.isComposing &&
    !event.repeat
  ) {
    event.preventDefault()
    void music.run()
  }
}

function code(language: MusicCodeLanguage): string {
  if (realtime.value)
    return realtimeMusicCode(language, {
      baseURL: serviceURL,
      model: state.model,
      prompts: realtimeMusic.activePrompts(),
      config: realtimeMusic.configFrame(),
    })
  return musicCode(language, {
    baseURL: serviceURL,
    model: state.model,
    prompt: state.prompt,
    attachments: state.attachments,
  })
}

watch(
  () => store.models.value,
  () => music.ensureModel(typeof route.query.model === 'string' ? route.query.model : undefined),
  { immediate: true },
)
watch(() => state.view, placeIndicator, { flush: 'post' })
onDeactivated(() => {
  music.stop()
  realtimeMusic.stop()
})
onUnmounted(() => {
  music.stop()
  toggleResize.disconnect()
})
</script>

<template>
  <MediaLayout fade-title>
    <template #actions>
      <div
        v-if="state.editing && !realtime"
        ref="toggle"
        class="toggle-group"
        :class="{ 'labels-hidden': handset }"
        role="radiogroup"
        :aria-label="t('pg.viewMode')"
      >
        <div
          aria-hidden="true"
          class="slide-indicator"
          :class="{ ready: indicator !== '' }"
          :style="indicator"
        ></div>
        <button
          v-for="option in viewOptions"
          :key="option.value"
          v-tooltip.below="handset ? t(option.label) : undefined"
          type="button"
          ms-button
          role="radio"
          class="toggle-button ms-button-borderless"
          :class="{ 'ms-button-active': state.view === option.value }"
          :aria-checked="state.view === option.value"
          :tabindex="state.view === option.value ? 0 : -1"
          @click="music.setView(option.value)"
        >
          <UiIcon :name="option.icon" :size="18" />
          <span class="toggle-label">{{ t(option.label) }}</span>
        </button>
      </div>
      <CopyPromptButton
        :text="() => state.prompt"
        :disabled="realtime || state.prompt === ''"
        :disabled-message="t('pg.enterPromptToCopy')"
      />
      <button
        v-tooltip.below="state.editing ? t('pg.newSession') : t('pg.alreadyNewChat')"
        type="button"
        ms-button
        class="ms-button-borderless ms-button-icon"
        :aria-label="t('pg.newSession')"
        :aria-disabled="!state.editing || realtime"
        @click="requestNewSession"
      >
        <UiIcon name="add" :size="20" />
      </button>
    </template>

    <RealtimeMusic v-if="realtime" :key="state.model" :model="state.model" />
    <div v-else-if="!state.editing" class="usage-zero-state-container">
      <ModelEmptyState
        kind="music"
        clickable-title
        :title="t('pg.musicEmptyTitle').replace('{model}', currentModel?.name ?? 'Lyria')"
        :description="t('pg.musicEmptyDescription')"
        :starters="zero.starters"
        :examples="zero.examples"
        @starter="openEditor($event.prompt, ($event as MusicStarter).audio)"
        @example="openEditor($event.prompt, ($event as MusicExample).audio)"
        @title="openEditor()"
      />
    </div>
    <div v-else-if="state.view === 'composer'" class="composer-area">
      <MusicComposer />
    </div>
    <div
      v-else
      class="prompt-input-area"
      data-file-drop-target
      :class="{ dragging }"
      @dragenter.prevent.stop="dragging = true"
      @dragover.prevent.stop="dragging = true"
      @dragleave.self="dragging = false"
      @drop.prevent.stop="onDrop"
    >
      <div class="dragging-overlay">
        <UiIcon name="upload" :size="24" />
        {{ t('pg.dropFiles') }}
      </div>
      <div class="prompt-input-container">
        <textarea
          v-model="state.prompt"
          class="textarea"
          :placeholder="t(source ? 'pg.describeSongEdit' : 'pg.describeMusic')"
          :aria-label="t('pg.promptInput')"
          @keydown="onKeydown"
        ></textarea>
        <div class="prompt-media-container">
          <div class="prompt-media-list">
            <div v-if="source" class="media-item">
              <div v-tooltip.below="t('pg.songEditTip')" class="media-fallback">
                <UiIcon name="modeMusic" :size="24" class="thumbnail-icon" />
                <span class="media-fallback-name">{{ state.title || t('pg.untitledMusic') }}</span>
              </div>
              <button
                type="button"
                ms-button
                class="ms-button-borderless ms-button-icon ms-button-small remove-media"
                :aria-label="t('pg.newSong')"
                @click="music.detachSource()"
              >
                <UiIcon name="close" :size="14" />
              </button>
            </div>
            <div v-for="(image, index) in state.attachments" :key="index" class="media-item">
              <img
                v-if="image.mimeType.startsWith('image/') && !imagePreviewFailed(dataURL(image))"
                :src="dataURL(image)"
                :alt="image.name"
                @error="markImagePreviewFailed(dataURL(image))"
              />
              <div v-else v-tooltip.below="image.name" class="media-fallback">
                <UiIcon
                  :name="image.mimeType.startsWith('audio/') ? 'modeMusic' : 'document'"
                  :size="24"
                  class="thumbnail-icon"
                />
                <span class="media-fallback-name">{{ image.name }}</span>
              </div>
              <button
                type="button"
                ms-button
                class="ms-button-borderless ms-button-icon ms-button-small remove-media"
                :aria-label="t('pg.removeMedia')"
                @click="state.attachments.splice(index, 1)"
              >
                <UiIcon name="close" :size="14" />
              </button>
            </div>
          </div>
          <div class="prompt-input-buttons-container">
            <AddMediaButton
              v-if="accepts.image || accepts.audio"
              icon="addCircle"
              multiple
              v-bind="accepts"
              :label="t(accepts.audio ? 'pg.uploadFiles' : 'pg.addImages')"
              :disabled="state.attachments.length >= maxAttachments"
              @files="addFiles"
            />
            <SttButton @text="appendText" />
          </div>
        </div>
      </div>
      <div class="pro-tips-container">
        <div v-for="(tip, index) in tips" :key="tip.title" class="pro-tip-card">
          <div class="pro-tip-header">
            <UiIcon :name="tip.icon" :size="16" />
            <span class="pro-tip-title">{{ t(tip.title) }}</span>
          </div>
          <div class="pro-tip-content">{{ t(tip.items[tipIndex[index]!]!) }}</div>
        </div>
      </div>
    </div>

    <p v-if="state.error" role="alert" class="music-error">{{ logText(state.error) }}</p>
    <AudioFooter
      v-if="state.editing && !realtime"
      :audio="state.audio?.url ?? ''"
      :running="state.running"
      :can-run="canRun"
      :run-label="t('pg.generate')"
      :file-name="fileName"
      @run="music.run()"
      @stop="music.stop()"
    >
      <template #title>
        <input
          v-if="state.audio && !state.audio.sample"
          v-model="state.title"
          ms-input
          type="text"
          class="song-title"
          :aria-label="t('pg.songTitle')"
          :placeholder="t('pg.untitledMusic')"
        />
      </template>
    </AudioFooter>

    <template #settings="{ open, narrow, close }">
      <RunSettingsFrame
        :open="open"
        :narrow="narrow"
        :resettable="realtime"
        @close="close"
        @code="codeOpen = true"
        @reset="realtimeMusic.resetConfig()"
      >
        <div class="field-group">
          <ModelCard
            :model="currentModel"
            kind="music"
            :has-content="state.editing"
            @select="state.model = $event.id"
          />
        </div>
        <RealtimeMusicSettings v-if="realtime" />
      </RunSettingsFrame>
    </template>
  </MediaLayout>
  <CodeDialog v-model:open="codeOpen" :options="musicCodeOptions" :code="code" />
  <UiDialog v-model:open="confirmNew" :title="t('pg.newSessionTitle')" width="420px">
    <p class="confirm-text">{{ t('pg.newSessionBody') }}</p>
    <template #actions>
      <button type="button" ms-button class="ms-button-borderless" @click="confirmNew = false">
        {{ t('common.cancel') }}
      </button>
      <button type="button" ms-button class="ms-button-primary" @click="confirmNewSession">
        {{ t('pg.newSession') }}
      </button>
    </template>
  </UiDialog>
</template>

<style scoped>
.toggle-group {
  position: relative;
  display: flex;
  align-items: center;
  margin-right: 4px;
  padding: 2px;
  border: 1px solid var(--color-v3-outline-var);
  border-radius: 9999px;
  background: var(--color-v3-surface-container);
}

.slide-indicator {
  position: absolute;
  z-index: 0;
  top: 0;
  left: 0;
  visibility: hidden;
  border-radius: 9999px;
  background: var(--color-v3-surface-container-highest);
  pointer-events: none;
  transition:
    transform 0.2s cubic-bezier(0.4, 0, 0.2, 1),
    width 0.2s cubic-bezier(0.4, 0, 0.2, 1),
    height 0.2s cubic-bezier(0.4, 0, 0.2, 1);
}

.slide-indicator.ready {
  visibility: visible;
}

[ms-button].toggle-button {
  position: relative;
  z-index: 1;
  gap: 4px;
  border: none;
  background: transparent;
  color: var(--color-v3-text-var);
  transition:
    color 0.2s ease,
    box-shadow 0.2s ease;
}

.toggle-group.labels-hidden .toggle-label {
  position: absolute;
  width: 1px;
  height: 1px;
  margin: -1px;
  padding: 0;
  overflow: hidden;
  clip: rect(0, 0, 0, 0);
  white-space: nowrap;
}

.toggle-label {
  font-size: 12px;
  font-weight: 400;
  line-height: 16px;
}

[ms-button].toggle-button.ms-button-active,
[ms-button].toggle-button:hover:not(.ms-button-active) {
  background: transparent;
  color: var(--color-v3-text);
}

.usage-zero-state-container {
  display: flex;
  flex-grow: 1;
  flex-direction: column;
  align-items: center;
  justify-content: safe center;
  width: 100%;
  min-height: 0;
  padding-inline: 20px;
  padding-bottom: 150px;
  overflow-y: auto;
}

@media screen and (max-width: 600px) {
  .usage-zero-state-container {
    justify-content: flex-start;
    padding-inline: 0;
    padding-bottom: 0;
  }
}

.composer-area {
  display: flex;
  flex-direction: column;
  flex-grow: 1;
  align-self: center;
  width: 100%;
  max-width: 1000px;
  margin: 12px 40px;
  padding: 12px;
  overflow-y: auto;
  animation: fade-in 0.2s ease;
  container-type: inline-size;
}

@keyframes fade-in {
  from {
    opacity: 0;
  }

  to {
    opacity: 1;
  }
}

.prompt-input-area {
  position: relative;
  display: flex;
  flex-direction: column;
  flex-grow: 1;
  align-self: center;
  justify-content: start;
  gap: 12px;
  box-sizing: border-box;
  width: 100%;
  max-width: 800px;
  margin: 40px;
  padding: 12px;
  overflow-y: auto;
  animation: fade-in 0.2s ease;
}

@media screen and (max-width: 600px) {
  .prompt-input-area,
  .composer-area {
    margin: 0;
  }
}

.dragging-overlay {
  position: absolute;
  z-index: 10;
  inset: 0;
  display: flex;
  visibility: hidden;
  flex-direction: column;
  align-items: center;
  justify-content: center;
  gap: 8px;
  border: 4px dashed var(--color-v3-text-link);
  border-radius: 12px;
  backdrop-filter: blur(5px);
  background-color: var(--color-v3-overlay-background);
  font-size: 14px;
  font-weight: 500;
  pointer-events: none;
}

.prompt-input-area.file-drop-target-active .dragging-overlay,
.prompt-input-area.dragging .dragging-overlay {
  visibility: visible;
}

.prompt-input-container {
  position: relative;
  display: flex;
  flex-direction: column;
  justify-content: space-between;
  min-height: 200px;
  border: 1px solid var(--color-v3-outline);
  border-radius: 8px;
  transition: border-color 0.2s ease;
}

.prompt-input-container:focus-within {
  border-color: var(--color-v3-outline-accent);
}

.textarea {
  min-height: min(30%, 10lh);
  max-height: 360px;
  margin: 24px;
  padding: 2px;
  border: none;
  outline: none;
  background: transparent;
  color: var(--color-v3-text);
  font: inherit;
  font-size: 14px;
  line-height: 21px;
  resize: none;
  field-sizing: content;
}

@media screen and (max-width: 480px) {
  .textarea {
    margin: 12px;
  }
}

.prompt-media-container {
  display: flex;
  flex-shrink: 0;
  align-items: center;
  justify-content: space-between;
  gap: 8px;
  padding: 8px 16px;
  overflow-x: auto;
  border-top: 1px solid var(--color-v3-outline);
  border-bottom-right-radius: 8px;
  border-bottom-left-radius: 8px;
  background-color: var(--color-v3-surface-container-high);
}

.prompt-media-list {
  display: flex;
  flex-grow: 1;
  gap: 8px;
  overflow-x: auto;
}

.media-item {
  position: relative;
  flex-shrink: 0;
}

.media-item img {
  width: 48px;
  height: 48px;
  border-radius: 8px;
  object-fit: cover;
}

.media-fallback {
  display: flex;
  align-items: center;
  gap: 6px;
  height: 48px;
  max-width: 168px;
  padding: 0 10px 0 8px;
  border-radius: 8px;
  background-color: var(--color-v3-surface-container-highest);
  color: var(--color-v3-text);
}

.thumbnail-icon {
  display: flex;
  flex-shrink: 0;
  align-items: center;
  justify-content: center;
  width: 24px;
  height: 24px;
  pointer-events: none;
}

.media-fallback-name {
  overflow: hidden;
  font-size: 12px;
  line-height: normal;
  text-overflow: ellipsis;
  white-space: nowrap;
}

.remove-media {
  position: absolute;
  top: -6px;
  right: -6px;
  width: 20px;
  height: 20px;
  background: var(--color-v3-surface);
}

.prompt-input-buttons-container {
  display: flex;
  align-items: center;
  gap: 8px;
}

.pro-tips-container {
  display: flex;
  gap: 12px;
}

@media screen and (max-width: 480px) {
  .pro-tips-container {
    flex-direction: column;
  }
}

.pro-tip-card {
  display: flex;
  flex: 1;
  flex-direction: column;
  gap: 4px;
  padding: 12px;
  border: 1px solid var(--color-v3-outline-var);
  border-radius: 8px;
  background-color: var(--color-v3-surface-container-high);
}

.pro-tip-header {
  display: flex;
  align-items: center;
  gap: 4px;
  color: var(--color-v3-text-var);
  font-size: 12px;
  letter-spacing: 0.5px;
  line-height: 18px;
}

.pro-tip-content {
  color: var(--color-v3-text-var);
  font-size: 14px;
  line-height: 21px;
}

.song-title {
  flex-basis: 100%;
  padding-inline-start: 6px;
  border: none;
  outline: none;
  background: transparent;
  color: var(--color-v3-text-var);
  font-size: 14px;
  font-weight: 500;
  line-height: 21px;
  text-overflow: ellipsis;
  white-space: nowrap;
  cursor: text;
}

.song-title:hover,
.song-title:focus-visible {
  color: var(--color-v3-text);
}

.confirm-text {
  margin: 0;
  color: var(--color-v3-text-var);
}

.music-error {
  max-width: 800px;
  margin: 8px auto;
  padding: 8px 12px;
  border: 1px solid var(--color-v3-outline-var);
  border-radius: 8px;
  color: var(--color-error);
  font-size: 14px;
  line-height: 21px;
}
</style>
