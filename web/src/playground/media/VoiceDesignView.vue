<script setup lang="ts">
import type { OrbState } from 'thinking-orbs/engine'
import {
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuPortal,
  DropdownMenuRoot,
  DropdownMenuTrigger,
} from 'reka-ui'
import { computed, onUnmounted, ref } from 'vue'
import { useConsole } from '@/console'
import { useI18n } from '@/i18n'
import ThinkingOrb from '@/playground/ui/ThinkingOrb.vue'
import UiIcon from '@/playground/ui/UiIcon.vue'
import { failureText } from '../request'
import { useSamplePlayer } from './sample'
import VoiceReadyView from './VoiceReadyView.vue'
import { useCustomVoices, type CustomVoice } from './voices'

// VoiceReference 是 Remix 可选的基础声音：目录预置音色或已保存的自定义声音
export interface VoiceReference {
  id: string
  name: string
  description?: string | undefined
}

// Take 是一次生成的一个试听版本
interface Take {
  id: number
  orb: OrbState
  voice: CustomVoice
  sample: string
}

const props = defineProps<{
  model: string
  name?: string | undefined
  description?: string | undefined
  references: readonly VoiceReference[]
}>()
const emit = defineEmits<{ ready: [ready: boolean]; base: [name: string]; use: [id: string] }>()
const { t } = useI18n()
const { showNotice } = useConsole()
const { samples, createVoice, improvePrompt } = useCustomVoices()
const { playingSample, loadingSample, toggleSample, stopSample } = useSamplePlayer()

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
const randomName = () => names[Math.floor(Math.random() * names.length)]!

const name = ref(props.name || randomName())
const nameMissing = ref(false)
const description = ref(props.description ?? '')
const placeholder = ref(0)
const surprise = ref(0)
const generating = ref(false)
const improving = ref(false)
const error = ref('')
const takes = ref<Take[]>([])
const picked = ref(1)
const ready = ref(false)
const baseId = ref('')
const baseName = ref('')
let controller: AbortController | undefined

const chosen = computed(() => takes.value.find((take) => take.id === picked.value)?.voice)
const readyName = computed(() => chosen.value?.display_name || name.value.trim() || 'Custom Voice')
const rotation = window.setInterval(() => {
  if (!description.value.trim()) placeholder.value = (placeholder.value + 1) % examples.length
}, 3500)
onUnmounted(() => {
  window.clearInterval(rotation)
  controller?.abort()
  stopSample()
})

// setReady 切换设计与完成界面，并通知对话框
function setReady(value: boolean): void {
  ready.value = value
  emit('ready', value)
}

// selectBase 选定或清除 Remix 的基础声音
function selectBase(reference?: VoiceReference): void {
  baseId.value = reference?.id ?? ''
  baseName.value = reference?.name ?? ''
  emit('base', baseName.value)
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
    orbs.map((_, index) =>
      createVoice(`${label} ${index + 1}`, input, props.model, signal, baseId.value),
    ),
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
            sample: samples.value[result.value.id]!,
          },
        ]
      : [],
  )
  if (created.length === 0) {
    const reason = results.find((result) => result.status === 'rejected')?.reason
    showNotice(failureText(reason, t('pg.speechUnreachable'), t('pg.generateVoiceFailed')), 'error')
    error.value = t('pg.previewFailed')
    return
  }
  takes.value = created
  picked.value = created[0]!.id
}

// improve 把描述改写得更具体
async function improve(): Promise<void> {
  const text = description.value.trim()
  if (!text || improving.value) return
  improving.value = true
  try {
    const improved = (await improvePrompt(text)).trim()
    if (improved && description.value.trim() === text) description.value = improved
  } catch (reason) {
    showNotice(failureText(reason, t('pg.speechUnreachable'), t('pg.improvePromptFailed')), 'error')
  } finally {
    improving.value = false
  }
}

// surpriseMe 与官网一致依次填入示例描述
function surpriseMe(): void {
  description.value = examples[surprise.value]!
  surprise.value = (surprise.value + 1) % examples.length
}

// confirm 选定试听版本，进入完成界面
function confirm(): void {
  stopSample()
  setReady(true)
}

// another 与官网一致清空名称与描述，回到设计界面再创建一个声音
function another(): void {
  setReady(false)
  name.value = randomName()
  description.value = ''
  takes.value = []
  picked.value = 1
  error.value = ''
  nameMissing.value = false
}
</script>

<template>
  <VoiceReadyView
    v-if="ready"
    :name="readyName"
    :voice-id="chosen?.id ?? ''"
    create-another
    @use="chosen && emit('use', chosen.id)"
    @create-another="another"
  />
  <div v-else class="design-layout">
    <div class="design-column">
      <div class="naming">
        <label class="naming-label" for="voice-name-input">{{ t('pg.voiceNameLabel') }}</label>
        <input
          id="voice-name-input"
          v-model="name"
          type="text"
          class="name-input"
          :class="{ missing: nameMissing }"
          :placeholder="t('pg.voiceNamePlaceholder')"
          @input="nameMissing = false"
        />
        <span v-if="nameMissing" class="name-hint">{{ t('pg.voiceNameMissing') }}</span>
      </div>
      <div class="column-header">
        <h2 class="column-title">{{ t('pg.describeVoice') }}</h2>
        <p class="column-subtitle">{{ t('pg.describeVoiceDetail') }}</p>
      </div>
      <div v-if="baseId" class="remix-badge">
        <UiIcon name="shuffle" :size="16" class="remix-badge-icon" />
        <span class="remix-badge-text">
          {{ t('pg.remixingBase') }} <strong>{{ baseName }}</strong>
        </span>
        <button
          v-tooltip.below="t('pg.clearBaseVoice')"
          type="button"
          ms-button
          class="ms-button-borderless ms-button-icon remix-badge-button"
          :aria-label="t('pg.clearBaseVoice')"
          @click="selectBase()"
        >
          <UiIcon name="close" :size="14" />
        </button>
      </div>
      <DropdownMenuRoot v-else-if="references.length" :modal="false">
        <DropdownMenuTrigger
          v-tooltip.below="t('pg.remixVoiceHint')"
          type="button"
          ms-button
          class="ms-button-secondary remix-button"
        >
          <UiIcon name="shuffle" :size="18" />
          {{ t('pg.remixVoice') }}
        </DropdownMenuTrigger>
        <DropdownMenuPortal>
          <DropdownMenuContent align="start" :side-offset="4" class="ms-menu-panel reference-menu">
            <DropdownMenuItem
              v-for="reference in references"
              :key="reference.id"
              class="ms-menu-item reference-item"
              @select="selectBase(reference)"
            >
              <span class="reference-name">{{ reference.name }}</span>
              <span v-if="reference.description" class="reference-description">{{
                reference.description
              }}</span>
            </DropdownMenuItem>
          </DropdownMenuContent>
        </DropdownMenuPortal>
      </DropdownMenuRoot>
      <div class="textarea-wrapper">
        <template v-if="!description.trim()">
          <div
            v-for="(example, index) in examples"
            :key="index"
            class="cycling-placeholder"
            :class="{ active: index === placeholder }"
            aria-hidden="true"
          >
            {{ example }}
          </div>
        </template>
        <textarea
          v-model="description"
          class="description-input"
          :aria-label="t('pg.describeVoiceAria')"
        ></textarea>
      </div>
      <div class="design-actions">
        <div class="design-actions-left">
          <button
            v-tooltip.below="t('pg.surpriseMe')"
            type="button"
            ms-button
            class="ms-button-borderless ms-button-icon"
            :aria-label="t('pg.surpriseMe')"
            @click="surpriseMe"
          >
            <UiIcon name="casino" :size="20" />
          </button>
          <button
            v-tooltip.below="t('pg.improvePromptHint')"
            type="button"
            ms-button
            class="ms-button-secondary"
            :disabled="improving || !description.trim()"
            @click="improve"
          >
            <UiIcon name="spark" :size="18" />
            {{ improving ? t('pg.improvingPrompt') : t('pg.improvePrompt') }}
          </button>
        </div>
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
        <ThinkingOrb state="weaving" :speed="1.8" class="orb-pulse" />
        <p class="state-text generating">{{ t('pg.generatingTakes') }}</p>
      </div>
      <div v-else-if="error" class="audition-state" role="alert">
        <UiIcon name="error" :size="32" class="error-icon" />
        <p class="state-text">{{ error }}</p>
      </div>
      <div v-else-if="!takes.length" class="audition-state">
        <ThinkingOrb state="shaping" />
        <p class="state-text">{{ t('pg.takesPlaceholder') }}</p>
      </div>
      <template v-else>
        <h2 class="column-title">{{ t('pg.pickFavorite') }}</h2>
        <div class="take-list" role="radiogroup" :aria-label="t('pg.auditionOptions')">
          <div
            v-for="take in takes"
            :key="take.id"
            class="take-card"
            :class="{ selected: picked === take.id }"
          >
            <button
              type="button"
              role="radio"
              class="take-select"
              :aria-checked="picked === take.id"
              @click="picked = take.id"
            >
              <span class="take-orb">
                <ThinkingOrb :state="take.orb" :speed="playingSample === take.sample ? 1.6 : 1" />
              </span>
              <span class="take-text">
                <span class="take-label">{{ take.voice.display_name }}</span>
                <span class="take-status">
                  {{ playingSample === take.sample ? t('pg.playingTake') : t('pg.takeReady') }}
                </span>
              </span>
            </button>
            <button
              v-tooltip.below="playingSample === take.sample ? t('pg.stop') : t('pg.playTake')"
              type="button"
              class="take-play"
              :aria-label="playingSample === take.sample ? t('pg.stop') : t('pg.playTake')"
              @click="toggleSample(take.sample)"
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
</template>

<style scoped>
.design-layout {
  display: grid;
  grid-template-columns: 1fr 1fr;
  align-items: stretch;
  gap: 20px;
  width: 100%;
}

@media screen and (max-width: 600px) {
  .design-layout {
    grid-template-columns: 1fr;
  }
}

.design-column {
  display: flex;
  flex-direction: column;
  min-width: 0;
  height: 100%;
}

.naming {
  display: flex;
  flex-direction: column;
  gap: 4px;
  width: 100%;
  margin: 16px 0 12px;
}

.naming-label,
.column-title {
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

.name-input.missing {
  border-color: var(--color-error);
}

.name-hint {
  margin-top: 2px;
  color: var(--color-error);
  font-size: 12px;
  line-height: 18px;
}

.column-header {
  margin-bottom: 12px;
}

.column-header .column-title {
  margin-bottom: 4px;
}

.column-subtitle {
  margin: 0;
  color: var(--color-v3-text-var);
  font-size: 12px;
  line-height: 18px;
}

.remix-badge {
  display: inline-flex;
  align-items: center;
  align-self: flex-start;
  gap: 8px;
  margin-bottom: 12px;
  padding: 4px 10px 4px 12px;
  border: 1px solid var(--color-v3-outline-var);
  border-radius: 9999px;
  background: var(--color-v3-surface-container);
  color: var(--color-v3-text);
  font-size: 13px;
}

.remix-badge-icon {
  color: var(--color-v3-text-var);
}

.remix-badge-text {
  line-height: 1.2;
}

.remix-badge-button {
  width: 20px;
  min-width: 20px;
  height: 20px;
  min-height: 20px;
  padding: 0;
}

.remix-button {
  align-self: flex-start;
  margin-bottom: 12px;
}

.reference-name {
  color: var(--color-v3-text);
  font-size: 14px;
  line-height: 21px;
}

.reference-description {
  color: var(--color-v3-text-var);
  font-size: 12px;
  line-height: 18px;
}

.textarea-wrapper {
  position: relative;
  display: flex;
  flex: 1;
  flex-direction: column;
  box-sizing: border-box;
  width: 100%;
  min-height: 272px;
  padding: 14px 16px;
  overflow: hidden;
  border: 1px solid var(--color-v3-outline-var);
  border-radius: 12px;
  background: var(--color-v3-surface);
  transition: border-color 0.15s ease;
}

.textarea-wrapper:focus-within {
  border-color: var(--color-v3-outline-accent);
}

.cycling-placeholder {
  position: absolute;
  inset: 14px 16px;
  color: var(--color-v3-text-var);
  font-size: 14px;
  line-height: 21px;
  opacity: 0;
  pointer-events: none;
  transform: translate3d(0, 4px, 0);
}

.cycling-placeholder.active {
  animation: placeholder-enter 0.4s cubic-bezier(0, 0, 0.2, 1) 0.2s both;
}

@keyframes placeholder-enter {
  from {
    opacity: 0;
    transform: translate3d(0, 4px, 0);
  }

  to {
    opacity: 0.75;
    transform: translateZ(0);
  }
}

.description-input {
  flex: 1;
  width: 100%;
  min-height: 244px;
  max-height: 320px;
  border: none;
  outline: none;
  background: transparent;
  color: var(--color-v3-text);
  font: inherit;
  font-size: 14px;
  line-height: 21px;
  resize: none;
}

.design-actions {
  display: flex;
  align-items: center;
  justify-content: space-between;
  width: 100%;
  margin-top: 12px;
}

.design-actions-left {
  display: flex;
  align-items: center;
  gap: 4px;
}

.audition {
  box-sizing: border-box;
  min-height: 420px;
  padding: 16px;
  border: 1px solid var(--color-v3-outline-var);
  border-radius: 16px;
  background: var(--color-v3-surface-left-nav);
}

.audition.empty {
  align-items: center;
  justify-content: center;
}

.audition-state {
  display: flex;
  flex-direction: column;
  align-items: center;
  justify-content: center;
  gap: 12px;
  color: var(--color-v3-text-var);
  text-align: center;
}

.orb-pulse {
  animation: orb-pulse 2s ease-in-out infinite;
}

@keyframes orb-pulse {
  0%,
  100% {
    transform: scale(1);
  }

  50% {
    transform: scale(1.08);
  }
}

.state-text {
  max-width: 320px;
  margin: 0;
  color: var(--color-v3-text-var);
  font-size: 14px;
  line-height: 21px;
}

.state-text.generating {
  color: var(--color-v3-text);
  font-weight: 500;
  animation: text-pulse 1.8s ease-in-out infinite;
}

@keyframes text-pulse {
  0%,
  100% {
    opacity: 1;
  }

  50% {
    opacity: 0.55;
  }
}

.error-icon {
  color: var(--color-v3-accent-3);
}

.take-list {
  display: flex;
  flex-direction: column;
  gap: 12px;
  width: 100%;
  margin: 12px 0 24px;
}

.take-card {
  display: flex;
  align-items: center;
  box-sizing: border-box;
  width: 100%;
  min-height: 76px;
  padding: 14px 20px;
  border: 1px solid var(--color-v3-outline-var);
  border-radius: 16px;
  background: var(--color-v3-surface);
  cursor: pointer;
  transition:
    border-color 0.15s ease,
    background-color 0.15s ease;
  animation: take-enter 0.35s cubic-bezier(0.23, 1, 0.32, 1) forwards;
}

.take-card:nth-child(2) {
  animation-delay: 0.08s;
}

.take-card:nth-child(3) {
  animation-delay: 0.16s;
}

@keyframes take-enter {
  from {
    opacity: 0;
    transform: translateY(8px);
  }

  to {
    opacity: 1;
    transform: translateY(0);
  }
}

.take-card:hover {
  border-color: var(--color-v3-outline);
}

.take-card.selected {
  border: 1.5px solid var(--color-v3-outline-accent);
}

.take-select {
  display: flex;
  flex: 1;
  align-items: center;
  min-width: 0;
  margin: 0;
  padding: 0;
  border: 0;
  outline: none;
  background: transparent;
  color: inherit;
  font: inherit;
  text-align: left;
  cursor: pointer;
}

.take-orb {
  display: flex;
  flex-shrink: 0;
  align-items: center;
  justify-content: center;
  width: 48px;
  height: 48px;
  margin-right: 16px;
}

.take-orb > * {
  transform: scale(0.75);
}

.take-text {
  display: flex;
  flex: 1;
  flex-direction: column;
  gap: 2px;
  justify-content: center;
}

.take-label {
  color: var(--color-v3-text);
  font-size: 16px;
  font-weight: 500;
  line-height: 22px;
}

.take-status {
  color: var(--color-v3-text-var);
  font-size: 14px;
  line-height: 20px;
}

.take-play {
  display: inline-flex;
  flex-shrink: 0;
  align-items: center;
  justify-content: center;
  width: 32px;
  min-width: 32px;
  height: 32px;
  min-height: 32px;
  padding: 0;
  border: 1px solid var(--color-v3-outline-var);
  border-radius: 50%;
  background: transparent;
  color: var(--color-v3-text);
  cursor: pointer;
  transition:
    border-color 0.15s ease,
    background-color 0.15s ease;
}

.take-play:hover {
  border-color: var(--color-v3-outline);
  background: var(--color-v3-surface-container);
}

.take-actions {
  display: flex;
  justify-content: flex-end;
  width: 100%;
  margin-top: auto;
}
</style>

<style>
.reference-menu {
  max-width: min(480px, calc(100vw - 32px));
  max-height: 320px;
  overflow-y: auto;
}

.reference-menu .reference-item {
  flex-direction: column;
  align-items: flex-start;
  gap: 2px;
  height: auto;
  padding-block: 8px;
  white-space: normal;
}
</style>
