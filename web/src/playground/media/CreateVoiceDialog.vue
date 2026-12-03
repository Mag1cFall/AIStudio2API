<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import { useI18n } from '@/i18n'
import ThinkingOrb from '@/playground/ui/ThinkingOrb.vue'
import UiDialog from '@/playground/ui/UiDialog.vue'
import UiIcon from '@/playground/ui/UiIcon.vue'
import { useSpeech } from './speech'
import VoiceDesignView, { type VoiceReference } from './VoiceDesignView.vue'
import VoiceReplicaView from './VoiceReplicaView.vue'
import { useCustomVoices } from './voices'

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
const speech = useSpeech()
const { customVoices } = useCustomVoices()

const view = ref<'selector' | 'design' | 'replica'>(props.start.view)
// ready 表示 Voice Design 已进入完成界面
const ready = ref(false)
// baseName 是 Remix 选定的基础声音名称，为空表示没有选
const baseName = ref('')
// opened 每次打开加一，使各界面重新创建
const opened = ref(0)

// references 是 Remix 可选的基础声音：已保存的自定义声音与当前模型的预置音色
const references = computed<VoiceReference[]>(() => [
  ...customVoices.value.map((voice) => ({
    id: voice.id,
    name: voice.display_name || voice.id,
    description: voice.prompted?.input,
  })),
  ...speech.voices.value.map((voice) => ({
    id: voice.name,
    name: voice.name,
    description: voice.descriptions?.join(' '),
  })),
])
const title = computed(() => {
  if (ready.value) return t('pg.createVoiceTitle')
  if (view.value === 'design')
    return baseName.value
      ? t('pg.createVoiceRemixTitle').replace('{name}', baseName.value)
      : t('pg.createVoiceDesignTitle')
  return view.value === 'replica' ? t('pg.createVoiceReplicaTitle') : t('pg.createVoiceTitle')
})
const width = computed(() =>
  view.value === 'selector' ? '760px' : view.value === 'design' && ready.value ? '420px' : '920px',
)

// choose 进入一种创建方式
function choose(next: 'design' | 'replica'): void {
  view.value = next
}

// back 回到创建方式的选择
function back(): void {
  view.value = 'selector'
  ready.value = false
  baseName.value = ''
}

// use 关闭对话框并以创建好的声音打开对话
function use(id: string): void {
  open.value = false
  emit('use', id)
}

watch(open, (value) => {
  if (!value) return
  view.value = props.start.view
  ready.value = false
  baseName.value = ''
  opened.value += 1
})
</script>

<template>
  <UiDialog v-model:open="open" :title="title" :width="width" scrim>
    <template v-if="view !== 'selector' && !ready" #leading>
      <button
        v-tooltip.below="t('pg.chooseAnotherMethod')"
        type="button"
        ms-button
        class="ms-button-borderless ms-button-icon"
        :aria-label="t('pg.backToOptions')"
        @click="back"
      >
        <UiIcon name="arrowBack" :size="20" />
      </button>
    </template>

    <div v-if="view === 'selector'" class="method-grid">
      <div
        role="button"
        tabindex="0"
        class="method-card"
        @click="choose('design')"
        @keydown.enter="choose('design')"
        @keydown.space.prevent="choose('design')"
      >
        <span class="method-orb"><ThinkingOrb state="shaping" /></span>
        <span class="method-title">Voice Design</span>
        <span class="method-description">{{ t('pg.voiceDesignDetail') }}</span>
      </div>
      <div
        role="button"
        tabindex="0"
        class="method-card"
        @click="choose('replica')"
        @keydown.enter="choose('replica')"
        @keydown.space.prevent="choose('replica')"
      >
        <span class="method-orb replication">
          <ThinkingOrb state="breathing" class="primary-orb" />
          <ThinkingOrb state="breathing" class="replica-orb" />
        </span>
        <span class="method-title">Voice Replication</span>
        <span class="method-description">{{ t('pg.voiceReplicationDetail') }}</span>
      </div>
    </div>

    <VoiceDesignView
      v-else-if="view === 'design'"
      :key="opened"
      :model="model"
      :name="start.name"
      :description="start.description"
      :references="references"
      @ready="ready = $event"
      @base="baseName = $event"
      @use="use"
    />

    <VoiceReplicaView v-else :key="opened" :model="model" @use="use" />
  </UiDialog>
</template>

<style scoped>
.method-grid {
  display: grid;
  grid-template-columns: 1fr 1fr;
  gap: 16px;
  padding: 8px 0 0;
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
  gap: 4px;
  padding: 28px 24px;
  border: 1px solid var(--color-v3-outline-var);
  border-radius: 12px;
  background: var(--color-v3-surface);
  color: inherit;
  text-align: center;
  cursor: pointer;
  transition:
    transform 0.1s ease-in,
    background-color 0.2s,
    border-color 0.2s,
    box-shadow 0.2s;
}

.method-card:hover,
.method-card:focus-visible {
  border-color: var(--color-v3-outline);
  background: var(--color-v3-surface-container);
  box-shadow: 0 2px 4px rgb(0 0 0 / 8%);
  transform: translateY(-4px);
}

.method-orb {
  display: flex;
  align-items: center;
  justify-content: center;
  width: 100%;
  padding: 8px 0 16px;
  color: var(--color-v3-text);
}

.method-orb.replication {
  transform: translateX(11px);
}

.replication .primary-orb {
  z-index: 2;
}

.replication .replica-orb {
  z-index: 1;
  margin-left: -22px;
  opacity: 0.45;
}

.method-title {
  color: var(--color-v3-text);
  font-size: 18px;
  font-weight: 400;
  line-height: 26px;
}

.method-description {
  max-width: 300px;
  color: var(--color-v3-text-var);
  font-size: 12px;
  line-height: 18px;
}
</style>
