<script setup lang="ts">
import type { OrbState } from 'thinking-orbs/engine'
import { useI18n } from '@/i18n'
import ThinkingOrb from '@/playground/ui/ThinkingOrb.vue'
import UiIcon from '@/playground/ui/UiIcon.vue'
import { copyToClipboard } from '../clipboard'

// VoiceReadyView 是声音创建完成的界面：名称、说明与使用、复制 ID、再创建一个声音三个操作
withDefaults(
  defineProps<{
    name: string
    voiceId: string
    subtitle?: string
    orb?: OrbState
    speed?: number
    createAnother?: boolean
  }>(),
  { subtitle: '', orb: 'breathing', speed: 1, createAnother: false },
)
defineEmits<{ use: []; createAnother: [] }>()
const { t } = useI18n()
</script>

<template>
  <div class="ready-state">
    <div class="ready-orb" aria-hidden="true"><ThinkingOrb :state="orb" :speed="speed" /></div>
    <h2 class="ready-title">{{ t('pg.voiceReady').replace('{name}', name) }}</h2>
    <p class="ready-subtitle">{{ subtitle || t('pg.voiceReadyDetail') }}</p>
    <slot />
    <div class="ready-actions">
      <button type="button" ms-button class="ms-button-primary" @click="$emit('use')">
        {{ t('pg.useVoice') }}
      </button>
      <button
        type="button"
        ms-button
        class="ms-button-secondary"
        :disabled="!voiceId"
        @click="copyToClipboard(voiceId)"
      >
        <UiIcon name="copy" :size="18" />
        {{ t('pg.copyVoiceID') }}
      </button>
      <button
        v-if="createAnother"
        type="button"
        ms-button
        class="ms-button-borderless"
        @click="$emit('createAnother')"
      >
        {{ t('pg.createAnotherVoice') }}
      </button>
    </div>
  </div>
</template>

<style scoped>
.ready-state {
  display: flex;
  flex-direction: column;
  align-items: center;
  justify-content: center;
  width: 100%;
  padding: 16px 0 8px;
  text-align: center;
}

.ready-orb {
  display: flex;
  align-items: center;
  justify-content: center;
  width: 45px;
  height: 45px;
  margin-bottom: 12px;
}

.ready-orb > * {
  transform: scale(0.7);
}

.ready-title {
  margin: 0 0 6px;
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
  align-items: center;
  justify-content: center;
  gap: 8px;
}
</style>
