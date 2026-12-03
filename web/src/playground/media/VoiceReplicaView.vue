<script setup lang="ts">
import type { OrbState } from 'thinking-orbs/engine'
import { computed, onUnmounted, ref } from 'vue'
import { useConsole } from '@/console'
import { useI18n } from '@/i18n'
import ThinkingOrb from '@/playground/ui/ThinkingOrb.vue'
import UiIcon from '@/playground/ui/UiIcon.vue'
import { useSamplePlayer } from './sample'
import VoiceReadyView from './VoiceReadyView.vue'
import {
  MicrophoneError,
  startRecording,
  type MicrophoneProblem,
  type Recorder,
  type RecordedAudio,
} from './voice-recorder'
import { useCustomVoices, type CustomVoice } from './voices'

const props = defineProps<{ model: string }>()
const emit = defineEmits<{ use: [id: string] }>()
const { t } = useI18n()
const { showNotice } = useConsole()
const { samples, replicateVoice } = useCustomVoices()
const { playingSample, toggleSample, stopSample } = useSamplePlayer()

// names 是官网复刻视图的默认名称
const names =
  'My Studio Voice;Echo;Personal Voice;My Clone;Signature Voice;Narrator Me;My Persona'.split(';')
// previewLine 是复刻声音试听音频中说的台词，与官网相同
const previewLine = 'Hi there! I am your newly replicated voice ready for text-to-speech.'
const randomName = () => names[Math.floor(Math.random() * names.length)]!

const name = ref(randomName())
const sample = ref<RecordedAudio>()
const consent = ref<RecordedAudio>()
const recording = ref<'sample' | 'consent' | ''>('')
const starting = ref(false)
const elapsed = ref(0)
const problem = ref<MicrophoneProblem>()
const replicating = ref(false)
const voice = ref<CustomVoice>()
let recorder: Recorder | undefined
let timer: number | undefined
let controller: AbortController | undefined

const micText = computed(() => (problem.value ? t(`pg.mic.${problem.value}`) : ''))
const preview = computed(() => (voice.value ? samples.value[voice.value.id] : undefined))
const status = computed(() => {
  if (replicating.value) return t('pg.replicaAnalyzing')
  if (sample.value && consent.value)
    return name.value.trim() ? t('pg.replicaReady') : t('pg.replicaNameFirst')
  if (problem.value) return t('pg.replicaMicUnavailable')
  return sample.value ? t('pg.replicaWaitVerify') : t('pg.replicaWaitSample')
})
const orb = computed<OrbState>(() => {
  if (replicating.value) return 'weaving'
  const playing = playingSample.value
  return playing && (playing === sample.value?.url || playing === consent.value?.url)
    ? 'listening'
    : 'connecting'
})

// disposed 表示组件已卸载
let disposed = false
onUnmounted(() => {
  disposed = true
  window.clearInterval(timer)
  controller?.abort()
  void recorder?.stop().catch(() => undefined)
  stopSample()
})

// clock 把秒数写成 m:ss
function clock(seconds: number): string {
  return `${Math.floor(seconds / 60)}:${String(seconds % 60).padStart(2, '0')}`
}

// finishRecording 停止当前录音并保存到对应的位置，没有录到声音时提示检查麦克风
async function finishRecording(): Promise<void> {
  const kind = recording.value
  const current = recorder
  window.clearInterval(timer)
  recorder = undefined
  recording.value = ''
  if (!current) return
  try {
    const audio = await current.stop()
    problem.value = undefined
    if (kind === 'sample') sample.value = audio
    else consent.value = audio
  } catch (error) {
    problem.value = error instanceof MicrophoneError ? error.problem : 'failed'
  }
}

// record 开始录音，正在录同一段时结束录音；确认录音只在已有样本时开始
async function record(kind: 'sample' | 'consent'): Promise<void> {
  if (recording.value) {
    if (recording.value === kind) await finishRecording()
    return
  }
  if (starting.value || (kind === 'consent' && !sample.value)) return
  stopSample()
  starting.value = true
  problem.value = undefined
  try {
    recorder = await startRecording()
  } catch (error) {
    problem.value = error instanceof MicrophoneError ? error.problem : 'failed'
    return
  } finally {
    starting.value = false
  }
  if (disposed) {
    void recorder?.stop().catch(() => undefined)
    return
  }
  elapsed.value = 0
  recording.value = kind
  timer = window.setInterval(() => (elapsed.value += 1), 1000)
}

// remove 删除样本或确认录音
function remove(kind: 'sample' | 'consent'): void {
  stopSample()
  if (kind === 'sample') sample.value = undefined
  else consent.value = undefined
  voice.value = undefined
}

// replicate 以两段录音创建复刻声音
async function replicate(): Promise<void> {
  if (!sample.value || !consent.value || replicating.value) return
  stopSample()
  controller = new AbortController()
  const { signal } = controller
  replicating.value = true
  try {
    voice.value = await replicateVoice(
      name.value.trim(),
      props.model,
      sample.value.data,
      consent.value.data,
      signal,
    )
  } catch (error) {
    if (signal.aborted) return
    showNotice(error instanceof Error ? error.message : t('pg.replicaFailed'), 'error')
  } finally {
    replicating.value = false
  }
}

// startOver 清空录音与结果，重新开始
function startOver(): void {
  stopSample()
  sample.value = undefined
  consent.value = undefined
  voice.value = undefined
  name.value = randomName()
}
</script>

<template>
  <div class="replica-grid">
    <div class="left-column">
      <div class="naming">
        <label class="naming-label" for="voice-name-input">{{ t('pg.voiceNameLabel') }}</label>
        <input
          id="voice-name-input"
          v-model="name"
          type="text"
          class="name-input"
          :placeholder="t('pg.replicaNamePlaceholder')"
          :disabled="replicating || !!voice"
        />
      </div>

      <section class="flow">
        <h3 class="flow-title">{{ t('pg.replicaSampleTitle') }}</h3>
        <p class="flow-description">{{ t('pg.replicaSampleDetail') }}</p>
        <template v-if="recording === 'sample'">
          <div class="script-box">
            <span class="script-caption">{{ t('pg.replicaScriptCaption') }}</span>
            <p class="script-text">{{ t('pg.replicaScript') }}</p>
          </div>
          <button type="button" class="recording-box" @click="record('sample')">
            <span class="recording-dot"></span>
            <span class="recording-text">{{
              t('pg.recordingTimed').replace('{time}', clock(elapsed))
            }}</span>
            <span class="stop-pill">{{ t('pg.stopRecording') }}</span>
          </button>
        </template>
        <div v-else-if="sample" class="audio-card">
          <div class="audio-card-left">
            <UiIcon name="mic" :size="20" class="audio-card-icon" />
            <div class="audio-card-info">
              <span class="audio-card-title">{{ t('pg.recordedSample') }}</span>
              <span class="audio-card-subtitle">{{ clock(sample.seconds) }}</span>
            </div>
          </div>
          <div class="audio-card-actions">
            <button
              type="button"
              class="audio-play"
              :aria-label="playingSample === sample.url ? t('pg.pause') : t('pg.play')"
              @click="toggleSample(sample.url)"
            >
              <UiIcon :name="playingSample === sample.url ? 'pause' : 'playFill'" :size="16" />
            </button>
            <button
              v-tooltip.below="t('pg.removeSample')"
              type="button"
              ms-button
              class="ms-button-borderless ms-button-icon"
              :aria-label="t('pg.removeSample')"
              :disabled="replicating || !!voice"
              @click="remove('sample')"
            >
              <UiIcon name="delete" :size="20" />
            </button>
          </div>
        </div>
        <template v-else>
          <div class="step-row">
            <button
              type="button"
              class="step-button"
              :class="{ error: problem }"
              :disabled="starting"
              @click="record('sample')"
            >
              <UiIcon :name="problem ? 'warning' : 'mic'" :size="18" />
              {{ t('pg.recordVoice') }}
            </button>
          </div>
          <div v-if="problem" class="mic-error" role="alert">
            <UiIcon name="warning" :size="16" />
            <span>{{ micText }}</span>
          </div>
        </template>
      </section>

      <section class="flow" :class="{ disabled: !sample }">
        <h3 class="flow-title">{{ t('pg.replicaVerifyTitle') }}</h3>
        <p class="flow-description">{{ t('pg.replicaVerifyDetail') }}</p>
        <div class="script-box quote">
          <p class="script-text">{{ t('pg.replicaConsent') }}</p>
        </div>
        <button
          v-if="recording === 'consent'"
          type="button"
          class="recording-box"
          @click="record('consent')"
        >
          <span class="recording-dot"></span>
          <span class="recording-text">{{
            t('pg.recordingTime').replace('{time}', clock(elapsed))
          }}</span>
          <span class="stop-pill">{{ t('pg.stopRecording') }}</span>
        </button>
        <div v-else-if="consent" class="audio-card">
          <div class="audio-card-left">
            <UiIcon name="verified" :size="20" class="audio-card-icon" />
            <div class="audio-card-info">
              <span class="audio-card-title">{{ t('pg.verificationRecorded') }}</span>
              <span class="audio-card-subtitle">{{ clock(consent.seconds) }}</span>
            </div>
          </div>
          <div class="audio-card-actions">
            <button
              type="button"
              class="audio-play"
              :aria-label="playingSample === consent.url ? t('pg.pause') : t('pg.play')"
              @click="toggleSample(consent.url)"
            >
              <UiIcon :name="playingSample === consent.url ? 'pause' : 'playFill'" :size="16" />
            </button>
            <button
              v-tooltip.below="t('pg.removeVerification')"
              type="button"
              ms-button
              class="ms-button-borderless ms-button-icon"
              :aria-label="t('pg.removeVerification')"
              :disabled="replicating || !!voice"
              @click="remove('consent')"
            >
              <UiIcon name="delete" :size="20" />
            </button>
          </div>
        </div>
        <template v-else>
          <div class="step-row">
            <button
              type="button"
              class="step-button"
              :class="{ error: problem && sample }"
              :disabled="!sample || starting"
              @click="record('consent')"
            >
              <UiIcon :name="problem && sample ? 'warning' : 'recordVoiceOver'" :size="18" />
              {{ t('pg.recordVerification') }}
            </button>
          </div>
          <div v-if="problem && sample" class="mic-error" role="alert">
            <UiIcon name="warning" :size="16" />
            <span>{{ micText }}</span>
          </div>
        </template>
      </section>

      <div class="cta">
        <button
          v-if="voice"
          type="button"
          ms-button
          class="ms-button-secondary cta-button"
          @click="startOver"
        >
          {{ t('pg.startOver') }}
        </button>
        <button
          v-else
          type="button"
          ms-button
          class="ms-button-primary cta-button"
          :disabled="!sample || !consent || !name.trim() || replicating"
          @click="replicate"
        >
          {{ replicating ? t('pg.replicatingVoice') : t('pg.replicateVoice') }}
        </button>
      </div>
    </div>

    <div class="right-column">
      <div v-if="voice && preview" class="result">
        <VoiceReadyView
          :name="voice.display_name ?? name"
          :voice-id="voice.id"
          :subtitle="t('pg.replicaResultDetail')"
          :orb="playingSample === preview ? 'composing' : 'connecting'"
          :speed="playingSample === preview ? 1.6 : 1"
          @use="emit('use', voice.id)"
        >
          <div class="audition-card">
            <button
              type="button"
              class="audition-play"
              :aria-label="playingSample === preview ? t('pg.pausePreview') : t('pg.playPreview')"
              @click="toggleSample(preview)"
            >
              <UiIcon :name="playingSample === preview ? 'pause' : 'playFill'" :size="20" />
            </button>
            <span class="audition-text">“{{ previewLine }}”</span>
          </div>
        </VoiceReadyView>
      </div>
      <div v-else class="visualizer">
        <div class="visualizer-orb">
          <ThinkingOrb :state="orb" :speed="replicating ? 1.8 : 1" />
        </div>
        <p class="visualizer-status" :class="{ pulsing: replicating }">{{ status }}</p>
        <div class="checklist">
          <div class="check-item" :class="{ completed: sample }">
            <span class="check-indicator">
              <UiIcon v-if="sample" name="check" :size="16" />
              <span v-else class="empty-dot"></span>
            </span>
            <span>{{ t('pg.replicaChecklistSample') }}</span>
          </div>
          <div class="check-item" :class="{ completed: consent }">
            <span class="check-indicator">
              <UiIcon v-if="consent" name="check" :size="16" />
              <span v-else class="empty-dot"></span>
            </span>
            <span>{{ t('pg.replicaChecklistVerification') }}</span>
          </div>
        </div>
      </div>
    </div>
  </div>
</template>

<style scoped>
.replica-grid {
  display: grid;
  grid-template-columns: 1fr 1fr;
  align-items: stretch;
  gap: 20px;
  width: 100%;
}

@media screen and (max-width: 600px) {
  .replica-grid {
    grid-template-columns: 1fr;
  }
}

.left-column {
  display: flex;
  flex-direction: column;
  justify-content: space-between;
  gap: 20px;
  min-width: 0;
}

.naming {
  display: flex;
  flex-direction: column;
  gap: 4px;
  width: 100%;
}

.naming-label,
.flow-title {
  margin: 0;
  color: var(--color-v3-text);
  font-size: 16px;
  font-weight: 500;
  line-height: 24px;
}

.name-input {
  box-sizing: border-box;
  width: 100%;
  height: 42px;
  padding: 0 14px;
  border: 1px solid var(--color-v3-outline-var);
  border-radius: 12px;
  outline: none;
  background: var(--color-v3-surface);
  color: var(--color-v3-text);
  font: inherit;
  font-size: 14px;
  line-height: 21px;
}

.name-input:focus {
  border-color: var(--color-v3-outline-accent);
}

.name-input:disabled {
  color: var(--color-v3-text-var);
  cursor: not-allowed;
  opacity: 0.7;
}

.flow {
  display: flex;
  flex-direction: column;
}

.flow-title {
  margin-bottom: 6px;
}

.flow-description {
  margin: 0 0 16px;
  color: var(--color-v3-text-var);
  font-size: 12px;
  line-height: 18px;
}

.flow.disabled .flow-title {
  color: var(--color-v3-text-var);
}

.flow.disabled .flow-description {
  opacity: 0.85;
}

.script-box {
  margin-bottom: 12px;
  padding: 14px 18px;
  border-left: 3px solid var(--color-v3-outline-var);
  border-radius: 6px;
  background: var(--color-v3-surface-container-highest);
}

.script-box.quote {
  margin-bottom: 16px;
}

.script-caption {
  display: block;
  margin-bottom: 6px;
  color: var(--color-v3-text-var);
  font-size: 11px;
  font-weight: 600;
  letter-spacing: 0.04em;
  text-transform: uppercase;
}

.script-text {
  margin: 0;
  color: var(--color-v3-text-var);
  font-size: 13px;
  font-style: italic;
  line-height: 1.5;
}

.step-row {
  display: flex;
  gap: 12px;
  width: 100%;
}

.step-button {
  display: inline-flex;
  flex: 1;
  align-items: center;
  justify-content: center;
  gap: 8px;
  width: 100%;
  height: 48px;
  padding: 0 16px;
  border: 1px dashed var(--color-v3-outline);
  border-radius: 12px;
  background: transparent;
  color: var(--color-v3-text);
  font: inherit;
  font-size: 14px;
  font-weight: 500;
  cursor: pointer;
  transition:
    background 0.15s ease,
    border-color 0.15s ease;
}

.step-button:hover:not(:disabled) {
  background: var(--color-v3-surface-container);
}

.step-button:disabled {
  border-color: var(--color-v3-outline-var);
  color: var(--color-v3-text-var);
  cursor: default;
  opacity: 0.6;
}

.step-button.error :deep(svg) {
  color: var(--color-error);
}

.mic-error {
  display: flex;
  align-items: flex-start;
  gap: 6px;
  margin-top: 8px;
  color: var(--color-error);
  font-size: 12px;
  line-height: 18px;
}

.mic-error :deep(svg) {
  flex-shrink: 0;
  margin-top: 1px;
}

.recording-box {
  display: flex;
  align-items: center;
  gap: 12px;
  box-sizing: border-box;
  width: 100%;
  min-height: 48px;
  padding: 12px 16px;
  border: 1px solid var(--color-v3-accent-3);
  border-radius: 12px;
  background: color-mix(in srgb, var(--color-v3-accent-3) 4%, transparent);
  font: inherit;
  text-align: left;
  cursor: pointer;
  transition: background 0.15s ease;
}

.recording-box:hover {
  background: color-mix(in srgb, var(--color-v3-accent-3) 8%, transparent);
}

.recording-dot {
  position: relative;
  display: inline-flex;
  flex-shrink: 0;
  align-items: center;
  justify-content: center;
  box-sizing: border-box;
  width: 18px;
  height: 18px;
  border: 1.5px solid var(--color-v3-accent-3);
  border-radius: 50%;
  animation: recording-pulse 1.5s ease-in-out infinite;
}

.recording-dot::after {
  width: 8px;
  height: 8px;
  border-radius: 50%;
  background: var(--color-v3-accent-3);
  content: '';
}

@keyframes recording-pulse {
  50% {
    opacity: 0.45;
  }
}

.recording-text {
  color: var(--color-v3-accent-3);
  font-size: 13.5px;
  font-weight: 500;
}

.stop-pill {
  margin-left: auto;
  padding: 4px 12px;
  border-radius: 9999px;
  background: var(--color-v3-accent-3);
  color: var(--color-v3-text-on-button-reverse);
  font-size: 12px;
  font-weight: 500;
  white-space: nowrap;
}

.audio-card {
  display: flex;
  align-items: center;
  justify-content: space-between;
  box-sizing: border-box;
  width: 100%;
  padding: 14px 18px;
  border: 1px solid var(--color-v3-outline-var);
  border-radius: 12px;
}

.audio-card-left {
  display: flex;
  align-items: center;
  gap: 14px;
  min-width: 0;
}

.audio-card-icon {
  flex-shrink: 0;
  color: var(--color-v3-text-var);
}

.audio-card-info {
  display: flex;
  flex-direction: column;
  gap: 2px;
  min-width: 0;
}

.audio-card-title {
  overflow: hidden;
  color: var(--color-v3-text);
  font-size: 14px;
  font-weight: 500;
  line-height: 21px;
  text-overflow: ellipsis;
  white-space: nowrap;
}

.audio-card-subtitle {
  color: var(--color-v3-text-var);
  font-size: 12px;
  line-height: 21px;
}

.audio-card-actions {
  display: flex;
  align-items: center;
  gap: 8px;
}

.audio-play {
  display: flex;
  align-items: center;
  justify-content: center;
  width: 28px;
  height: 28px;
  padding: 0;
  border: 1px solid var(--color-v3-outline-var);
  border-radius: 50%;
  background: transparent;
  color: var(--color-v3-text);
  cursor: pointer;
  transition: background 0.15s ease;
}

.audio-play:hover {
  background: var(--color-v3-surface-container);
}

.cta {
  width: 100%;
  margin-top: auto;
  padding-top: 8px;
}

.cta-button {
  display: flex;
  align-items: center;
  justify-content: center;
  width: 100%;
  height: 44px;
  border-radius: 12px;
  font-size: 14px;
  font-weight: 500;
}

.cta-button:disabled {
  border: 1px solid var(--color-v3-outline-var);
  background: transparent;
  color: var(--color-v3-text-var);
  opacity: 0.7;
}

.right-column {
  display: flex;
  flex-direction: column;
  height: 100%;
}

.visualizer,
.result {
  display: flex;
  flex: 1;
  flex-direction: column;
  align-items: center;
  justify-content: center;
  box-sizing: border-box;
  width: 100%;
  min-height: 420px;
  border: 1px solid var(--color-v3-outline-var);
  border-radius: 16px;
  background: var(--color-v3-surface-left-nav);
  text-align: center;
}

.visualizer {
  padding: 24px;
}

.result {
  padding: 16px;
}

.visualizer-orb {
  display: flex;
  align-items: center;
  justify-content: center;
  margin-bottom: 16px;
}

.visualizer-status {
  margin: 0 0 20px;
  color: var(--color-v3-text);
  font-size: 15px;
  font-weight: 500;
  line-height: 21px;
}

.visualizer-status.pulsing {
  animation: status-pulse 1.8s ease-in-out infinite;
}

@keyframes status-pulse {
  50% {
    opacity: 0.55;
  }
}

.checklist {
  display: flex;
  flex-direction: column;
  gap: 12px;
}

.check-item {
  display: flex;
  align-items: center;
  gap: 10px;
  color: var(--color-v3-text-var);
  font-size: 13px;
  line-height: 21px;
}

.check-item.completed {
  color: var(--color-v3-text);
  font-weight: 500;
}

.check-indicator {
  display: flex;
  align-items: center;
  justify-content: center;
  width: 16px;
  height: 16px;
  color: var(--color-v3-outline-accent);
}

.empty-dot {
  box-sizing: border-box;
  width: 14px;
  height: 14px;
  border: 1.5px solid var(--color-v3-outline);
  border-radius: 50%;
}

.audition-card {
  display: flex;
  align-items: center;
  gap: 8px;
  box-sizing: border-box;
  width: 100%;
  max-width: 500px;
  margin: 0 auto 16px;
  padding: 12px 16px;
  border-radius: 12px;
  background: var(--color-v3-surface-container);
}

.audition-play {
  display: flex;
  align-items: center;
  justify-content: center;
  width: 36px;
  height: 36px;
  padding: 0;
  border: 0;
  border-radius: 50%;
  background: transparent;
  color: var(--color-v3-outline-accent);
  cursor: pointer;
}

.audition-text {
  color: var(--color-v3-text);
  font-size: 13px;
  font-style: italic;
  line-height: 21px;
  text-align: left;
}
</style>
