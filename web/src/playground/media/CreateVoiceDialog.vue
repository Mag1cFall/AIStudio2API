<script setup lang="ts">
import type { OrbState } from 'thinking-orbs/engine'
import { computed, onUnmounted, ref, watch } from 'vue'
import { useI18n } from '@/i18n'
import ThinkingOrb from '@/playground/ui/ThinkingOrb.vue'
import UiDialog from '@/playground/ui/UiDialog.vue'
import UiIcon from '@/playground/ui/UiIcon.vue'
import { copyToClipboard } from '../clipboard'
import { failureText } from '../request'
import { useSamplePlayer } from './sample'
import { useCustomVoices, type CustomVoice } from './voices'

// VoiceDialogStart 是对话框打开时的界面：选择创建方式，或直接进入 Voice Design 并预填名称与描述
export interface VoiceDialogStart {
  view: 'selector' | 'design'
  name?: string
  description?: string
}

const open = defineModel<boolean>('open', { required: true })
const props = defineProps<{ start: VoiceDialogStart; model: string }>()
const emit = defineEmits<{ use: [id: string] }>()
const { t } = useI18n()
const { createVoice } = useCustomVoices()
const { playingSample, loadingSample, toggleSample, stopSample } = useSamplePlayer()

// Take 是一次生成的一个试听版本
interface Take {
  id: number
  orb: OrbState
  voice?: CustomVoice
  sample?: string
}

// names 与 examples 是官网 Voice Design 的默认名称与示例描述
const names =
  'Night Narrator;Velvet Anchor;The Grizzled Detective;Midnight Storyteller;Golden Hour Host;Ember;Coral Reef Guide'.split(
    ';',
  )
const examples = [
  'An old lighthouse keeper telling a storm story. Weathered, gravelly bass worn down by salt and wind, slow tidal pacing that surges on the big waves and ebbs to nearly nothing. West Country burr, a habit of repeating the important words twice, quiet-like.',
  'A young football commentator at full sprint. Sharp tenor that climbs half an octave on every near-miss, rapid-fire pace, audibly out of breath between sentences. Estuary English accent, consonants clipped, with a barely-contained yelp always one syllable away.',
  "A retired jazz singer in her 70s. Smoky contralto with a worn-velvet texture, low pitch, phrasing that slides in just behind the beat. Faint New Orleans drawl, a knowing chuckle buried under the words, and vowels she stretches like taffy when she's teasing you.",
  'A calm, measured meditation instructor in their 40s. Breathy, gentle cadence, warm lower mid-range, soothing pauses, and an unhurried, reassuring presence.',
  'An upbeat, energetic tech podcast co-host in their late 20s. Bright projection, fast-paced articulateness, genuine enthusiasm, and playful banter inflections.',
  'A gritty noir detective in his 50s. Low, gravelly rasp, dry delivery, slow deliberate cadence with weary cynical undertones.',
  'A regal fantasy monarch in her 60s. Refined, commanding diction, rich resonant pitch, deliberate pauses, and authoritative warmth.',
]
const orbs: OrbState[] = ['searching', 'listening', 'working']

const view = ref<'selector' | 'design' | 'ready'>('selector')
const name = ref('')
const nameMissing = ref(false)
const description = ref('')
const placeholder = ref(0)
const surprise = ref(0)
const generating = ref(false)
const error = ref('')
const takes = ref<Take[]>([])
const picked = ref(1)
let controller: AbortController | undefined
let rotation: number | undefined

const chosen = computed(() => takes.value.find((take) => take.id === picked.value)?.voice)
const title = computed(() =>
  view.value === 'design' ? `${t('pg.createVoiceTitle')} · Voice Design` : t('pg.createVoiceTitle'),
)
const width = computed(() =>
  view.value === 'design' ? '920px' : view.value === 'ready' ? '420px' : '760px',
)

// reset 按打开方式恢复初始界面
function reset(): void {
  controller?.abort()
  stopSample()
  view.value = props.start.view
  name.value = props.start.name || names[Math.floor(Math.random() * names.length)]!
  description.value = props.start.description ?? ''
  nameMissing.value = false
  generating.value = false
  error.value = ''
  takes.value = []
  picked.value = 1
}

// generate 与官网一致以同一描述并行创建三个声音，作为三个试听版本
async function generate(): Promise<void> {
  const label = name.value.trim()
  if (!label) {
    nameMissing.value = true
    return
  }
  const input = description.value.trim()
  if (!input || generating.value) return
  stopSample()
  controller?.abort()
  controller = new AbortController()
  const signal = controller.signal
  generating.value = true
  error.value = ''
  const results = await Promise.allSettled(
    orbs.map((_, index) => createVoice(`${label} ${index + 1}`, input, props.model, signal)),
  )
  if (signal.aborted) return
  generating.value = false
  const created = results.flatMap((result, index): Take[] =>
    result.status === 'fulfilled'
      ? [
          {
            id: index + 1,
            orb: orbs[index]!,
            voice: result.value,
            sample: `data:${result.value.sample_audio!.mime_type};base64,${result.value.sample_audio!.data}`,
          },
        ]
      : [],
  )
  if (created.length === 0) {
    const reason = results.find((result) => result.status === 'rejected')?.reason
    error.value = failureText(reason, t('pg.speechUnreachable'))
    return
  }
  takes.value = created
  picked.value = created[0]!.id
}

// surpriseMe 与官网一致依次填入示例描述
function surpriseMe(): void {
  description.value = examples[surprise.value]!
  surprise.value = (surprise.value + 1) % examples.length
}

// confirm 选定试听版本，进入完成界面
function confirm(): void {
  stopSample()
  view.value = 'ready'
}

// another 与官网一致清空名称与描述，再创建一个声音
function another(): void {
  view.value = 'design'
  name.value = names[Math.floor(Math.random() * names.length)]!
  description.value = ''
  takes.value = []
  error.value = ''
}

// use 关闭对话框并以选定的声音打开对话
function use(): void {
  const voice = chosen.value
  open.value = false
  if (voice) emit('use', voice.id)
}

watch(open, (value) => {
  if (value) reset()
  else {
    controller?.abort()
    stopSample()
  }
})
rotation = window.setInterval(() => {
  if (!description.value.trim()) placeholder.value = (placeholder.value + 1) % examples.length
}, 3500)
onUnmounted(() => {
  window.clearInterval(rotation)
  controller?.abort()
})
</script>

<template>
  <UiDialog v-model:open="open" :title="title" :width="width" scrim>
    <template v-if="view === 'design'" #leading>
      <button
        type="button"
        ms-button
        class="ms-button-borderless ms-button-icon"
        :aria-label="t('common.goBack')"
        @click="view = 'selector'"
      >
        <UiIcon name="arrowBack" :size="20" />
      </button>
    </template>

    <div v-if="view === 'selector'" class="method-grid">
      <button type="button" class="method-card" @click="view = 'design'">
        <span class="method-orb"><ThinkingOrb state="shaping" /></span>
        <span class="method-title">Voice Design</span>
        <span class="method-description">{{ t('pg.voiceDesignDetail') }}</span>
      </button>
      <div
        v-tooltip.below="t('pg.voiceReplicationUnavailable')"
        class="method-card disabled"
        aria-disabled="true"
        :aria-description="t('pg.voiceReplicationUnavailable')"
      >
        <span class="method-orb"><ThinkingOrb state="listening" /></span>
        <span class="method-title">Voice Replication</span>
        <span class="method-description">{{ t('pg.voiceReplicationDetail') }}</span>
      </div>
    </div>

    <div v-else-if="view === 'design'" class="design-layout">
      <div class="design-column">
        <label class="naming">
          <span class="naming-label">{{ t('pg.voiceNameLabel') }}</span>
          <input
            v-model="name"
            type="text"
            class="name-input"
            :class="{ missing: nameMissing }"
            placeholder="e.g. Night Narrator"
            @input="nameMissing = false"
          />
          <span v-if="nameMissing" class="name-hint">{{ t('pg.voiceNameMissing') }}</span>
        </label>
        <div class="column-header">
          <h2 class="column-title">{{ t('pg.describeVoice') }}</h2>
          <p class="column-subtitle">{{ t('pg.describeVoiceDetail') }}</p>
        </div>
        <textarea
          v-model="description"
          class="description-input"
          :placeholder="examples[placeholder]"
          :aria-label="t('pg.describeVoice')"
        ></textarea>
        <div class="design-actions">
          <button
            v-tooltip.below="t('pg.surpriseMe')"
            type="button"
            ms-button
            class="ms-button-borderless ms-button-icon"
            :aria-label="t('pg.surpriseMe')"
            @click="surpriseMe"
          >
            <UiIcon name="spark" :size="20" />
          </button>
          <button
            type="button"
            ms-button
            class="ms-button-primary"
            :disabled="generating || !description.trim()"
            @click="generate"
          >
            {{
              generating
                ? t('pg.generatingVoice')
                : takes.length
                  ? t('pg.regenerateVoice')
                  : t('pg.generateVoice')
            }}
          </button>
        </div>
      </div>
      <div class="design-column audition" :class="{ empty: generating || error || !takes.length }">
        <div v-if="generating" class="audition-state">
          <ThinkingOrb state="working" />
          <p class="pulsing">{{ t('pg.generatingTakes') }}</p>
        </div>
        <div v-else-if="error" class="audition-state" role="alert">
          <UiIcon name="error" :size="24" class="error-icon" />
          <p>{{ error }}</p>
        </div>
        <div v-else-if="!takes.length" class="audition-state">
          <ThinkingOrb state="breathing" />
          <p>{{ t('pg.takesPlaceholder') }}</p>
        </div>
        <template v-else>
          <h2 class="column-title">{{ t('pg.pickFavorite') }}</h2>
          <div class="take-list" role="radiogroup">
            <div
              v-for="take in takes"
              :key="take.id"
              class="take-card"
              :class="{ selected: picked === take.id, playing: playingSample === take.sample }"
            >
              <button
                type="button"
                role="radio"
                class="take-select"
                :aria-checked="picked === take.id"
                @click="picked = take.id"
              >
                <span class="take-orb"><ThinkingOrb :state="take.orb" /></span>
                <span class="take-text">
                  <span class="take-label">{{ take.voice?.display_name }}</span>
                  <span class="take-status">
                    {{
                      playingSample === take.sample
                        ? t('pg.playingTake')
                        : t('pg.takeBase').replace('{voice}', take.voice?.base_voice ?? '')
                    }}
                  </span>
                </span>
              </button>
              <button
                v-tooltip.below="playingSample === take.sample ? t('pg.stop') : t('pg.playTake')"
                type="button"
                class="take-play"
                :aria-label="playingSample === take.sample ? t('pg.stop') : t('pg.playTake')"
                @click="toggleSample(take.sample!)"
              >
                <UiIcon
                  :name="
                    loadingSample === take.sample
                      ? 'spinner'
                      : playingSample === take.sample
                        ? 'stopFill'
                        : 'playFill'
                  "
                  :size="16"
                />
              </button>
            </div>
          </div>
          <div class="take-actions">
            <button type="button" ms-button class="ms-button-primary" @click="confirm">
              {{ t('pg.continue') }}
            </button>
          </div>
        </template>
      </div>
    </div>

    <div v-else class="ready-state">
      <ThinkingOrb state="breathing" />
      <h2 class="ready-title">
        {{ t('pg.voiceReady').replace('{name}', chosen?.display_name ?? '') }}
      </h2>
      <p class="ready-subtitle">{{ t('pg.voiceReadyDetail') }}</p>
      <div class="ready-actions">
        <button type="button" ms-button class="ms-button-primary" @click="use">
          {{ t('pg.useVoice') }}
        </button>
        <button
          type="button"
          ms-button
          class="ms-button-secondary"
          :disabled="!chosen"
          @click="copyToClipboard(chosen!.id)"
        >
          <UiIcon name="copy" :size="18" />
          {{ t('pg.copyVoiceID') }}
        </button>
        <button type="button" ms-button class="ms-button-borderless" @click="another">
          {{ t('pg.createAnotherVoice') }}
        </button>
      </div>
    </div>
  </UiDialog>
</template>

<style scoped>
.method-grid {
  display: grid;
  grid-template-columns: 1fr 1fr;
  gap: 16px;
}

@media screen and (max-width: 600px) {
  .method-grid {
    grid-template-columns: 1fr;
  }
}

.method-card {
  display: flex;
  flex-direction: column;
  align-items: center;
  justify-content: center;
  gap: 8px;
  min-height: 216px;
  padding: 24px;
  border: 1px solid var(--color-v3-outline-var);
  border-radius: 12px;
  background: transparent;
  color: inherit;
  font: inherit;
  text-align: center;
  cursor: pointer;
  transition: all 0.2s cubic-bezier(0.23, 1, 0.32, 1);
}

.method-card:not(.disabled):hover,
.method-card:focus-visible {
  border-color: var(--color-v3-outline-active);
  background: var(--color-v3-surface-container-high);
}

.method-card.disabled {
  cursor: default;
  opacity: 0.5;
}

.method-orb,
.take-orb {
  display: flex;
  align-items: center;
  justify-content: center;
}

.method-title {
  color: var(--color-v3-text);
  font-size: 18px;
  line-height: 24px;
}

.method-description {
  max-width: 300px;
  color: var(--color-v3-text-var);
  font-size: 12px;
  line-height: 18px;
}

.design-layout {
  display: grid;
  grid-template-columns: 1fr 1fr;
  gap: 24px;
  min-height: 460px;
}

@media screen and (max-width: 760px) {
  .design-layout {
    grid-template-columns: 1fr;
  }
}

.design-column {
  display: flex;
  flex-direction: column;
  gap: 12px;
  min-width: 0;
}

.naming {
  display: flex;
  flex-direction: column;
  gap: 6px;
}

.naming-label {
  color: var(--color-v3-text-var);
  font-size: 12px;
  line-height: 18px;
}

.name-input,
.description-input {
  box-sizing: border-box;
  width: 100%;
  padding: 8px 12px;
  border: 1px solid var(--color-v3-outline-var);
  border-radius: 8px;
  outline: none;
  background: transparent;
  color: var(--color-v3-text);
  font: inherit;
  font-size: 14px;
  line-height: 21px;
}

.name-input:focus,
.description-input:focus {
  border-color: var(--color-v3-outline-accent);
}

.name-input.missing {
  border-color: var(--color-error);
}

.name-hint {
  color: var(--color-error);
  font-size: 12px;
  line-height: 16px;
}

.column-header {
  display: flex;
  flex-direction: column;
  gap: 4px;
}

.column-title {
  margin: 0;
  color: var(--color-v3-text);
  font-size: 16px;
  font-weight: 500;
  line-height: 24px;
}

.column-subtitle {
  margin: 0;
  color: var(--color-v3-text-var);
  font-size: 12px;
  line-height: 18px;
}

.description-input {
  flex: 1;
  min-height: 200px;
  max-height: 320px;
  resize: vertical;
}

.design-actions {
  display: flex;
  align-items: center;
  justify-content: space-between;
}

.audition {
  padding: 16px;
  border: 1px solid var(--color-v3-outline-var);
  border-radius: 12px;
}

.audition.empty {
  align-items: center;
  justify-content: center;
}

.audition-state {
  display: flex;
  flex-direction: column;
  align-items: center;
  gap: 12px;
  max-width: 320px;
  color: var(--color-v3-text-var);
  font-size: 13px;
  line-height: 20px;
  text-align: center;
}

.audition-state p {
  margin: 0;
}

.error-icon {
  color: var(--color-error);
}

.pulsing {
  animation: voice-pulse 1.6s ease-in-out infinite;
}

@keyframes voice-pulse {
  50% {
    opacity: 0.5;
  }
}

.take-list {
  display: flex;
  flex-direction: column;
  gap: 8px;
}

.take-card {
  display: flex;
  align-items: center;
  gap: 8px;
  padding: 8px 12px 8px 8px;
  border: 1px solid var(--color-v3-outline-var);
  border-radius: 12px;
}

.take-card.selected {
  border-color: var(--color-v3-outline-accent);
  background: var(--color-v3-surface-container-high);
}

.take-select {
  display: flex;
  flex: 1;
  align-items: center;
  gap: 12px;
  min-width: 0;
  padding: 0;
  border: 0;
  background: transparent;
  color: inherit;
  font: inherit;
  text-align: left;
  cursor: pointer;
}

.take-orb > * {
  transform: scale(0.75);
}

.take-text {
  display: flex;
  flex-direction: column;
  min-width: 0;
}

.take-label {
  color: var(--color-v3-text);
  font-size: 14px;
  font-weight: 500;
  line-height: 20px;
}

.take-status {
  overflow: hidden;
  color: var(--color-v3-text-var);
  font-size: 12px;
  line-height: 16px;
  text-overflow: ellipsis;
  white-space: nowrap;
}

.take-play {
  display: flex;
  flex: none;
  align-items: center;
  justify-content: center;
  width: 32px;
  height: 32px;
  padding: 0;
  border: 1px solid var(--color-v3-outline-var);
  border-radius: 50%;
  background: transparent;
  color: var(--color-v3-text-var);
  cursor: pointer;
}

.take-play:hover {
  background: var(--color-v3-surface-container-highest);
  color: var(--color-v3-outline-accent);
}

.take-actions {
  display: flex;
  justify-content: flex-end;
  margin-top: auto;
}

.ready-state {
  display: flex;
  flex-direction: column;
  align-items: center;
  padding: 8px 0;
  text-align: center;
}

.ready-title {
  margin: 12px 0 6px;
  color: var(--color-v3-text);
  font-size: 20px;
  font-weight: 400;
  line-height: 28px;
}

.ready-subtitle {
  max-width: 320px;
  margin: 0 0 24px;
  color: var(--color-v3-text-var);
  font-size: 12px;
  line-height: 18px;
}

.ready-actions {
  display: flex;
  flex-wrap: wrap;
  justify-content: center;
  gap: 8px;
}
</style>
