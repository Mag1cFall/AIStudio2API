<script setup lang="ts">
import type { IconName } from '@/playground/ui/icons'
import UiIcon from '@/playground/ui/UiIcon.vue'
import type { LiveSource } from './live'

defineProps<{
  buttons: readonly { source: LiveSource; icon: IconName; label: string }[]
  sources: readonly LiveSource[]
  below?: boolean
  tip: (source: LiveSource) => string
  disabled: (source: LiveSource) => boolean
}>()
const emit = defineEmits<{ select: [source: LiveSource, event: MouseEvent] }>()
</script>

<template>
  <div class="streaming-buttons-container">
    <template v-for="button in buttons" :key="button.source">
      <div v-if="button.source === 'mic'" class="audio-button-wrapper">
        <UiIcon
          v-if="sources.includes('mic')"
          class="audio-enabled-icon"
          name="audioEnabled"
          :size="18"
        />
        <button
          v-tooltip="tip('mic')"
          :data-tooltip-position="below ? 'below' : undefined"
          type="button"
          ms-button
          class="ms-button-icon ms-button-primary"
          :class="{ 'ms-button-active': sources.includes('mic') }"
          :aria-label="button.label"
          :aria-pressed="sources.includes('mic')"
          :aria-disabled="disabled('mic')"
          @click="emit('select', 'mic', $event)"
        >
          <UiIcon :name="button.icon" :size="18" />
        </button>
      </div>
      <button
        v-else
        v-tooltip="tip(button.source)"
        :data-tooltip-position="below ? 'below' : undefined"
        type="button"
        ms-button
        class="ms-button-icon ms-button-primary"
        :class="{ 'ms-button-active': sources.includes(button.source) }"
        :aria-label="button.label"
        :aria-pressed="sources.includes(button.source)"
        :aria-disabled="disabled(button.source)"
        @click="disabled(button.source) || emit('select', button.source, $event)"
      >
        <UiIcon :name="button.icon" :size="18" />
      </button>
    </template>
  </div>
</template>

<style scoped>
.streaming-buttons-container {
  display: flex;
  align-items: flex-end;
  gap: 12px;
}

.audio-button-wrapper {
  position: relative;
  display: flex;
  align-items: center;
  box-sizing: border-box;
  height: 32px;
  border: 1px solid var(--color-v3-outline);
  border-radius: 12px;
  background-color: var(--color-v3-button-container);
}

.audio-button-wrapper > button {
  height: 100%;
  border: none;
}

.audio-enabled-icon {
  box-sizing: content-box;
  padding-right: 4px;
  padding-left: 8px;
  color: var(--color-v3-text-link);
  cursor: default;
}
</style>
