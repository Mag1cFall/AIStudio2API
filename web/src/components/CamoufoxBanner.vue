<script setup lang="ts">
import { computed } from 'vue'
import { useDownloadProgress } from '@/camoufox'
import { useI18n } from '@/i18n'
import type { PreparationStatus } from '@/types'
import CamoufoxProgressBar from './CamoufoxProgressBar.vue'

const props = defineProps<{ camoufox: PreparationStatus }>()
const emit = defineEmits<{ retry: [] }>()
const { t, logText } = useI18n()
const { percent, sizeText } = useDownloadProgress(() => props.camoufox)
// label 是下载或解压阶段的文字
const label = computed(() =>
  t(props.camoufox.download ? 'camoufox.downloading' : 'camoufox.preparing'),
)
</script>

<template>
  <Transition name="notice" mode="out-in">
    <div
      v-if="camoufox.preparing"
      key="preparing"
      role="status"
      class="pointer-events-auto w-full rounded border border-blue-500/50 bg-panel px-4 py-3 text-sm text-blue-200 shadow-xl sm:w-96"
    >
      <div class="flex h-5 items-center justify-between gap-x-4">
        <span v-tooltip.overflow="label" class="min-w-0 truncate whitespace-nowrap">{{
          label
        }}</span>
        <span
          v-if="sizeText"
          class="shrink-0 font-mono text-xs whitespace-nowrap text-blue-300 tabular-nums"
        >
          {{ sizeText }}<template v-if="percent !== null"> · {{ percent }}%</template>
        </span>
      </div>
      <CamoufoxProgressBar class="mt-2" :label="label" :percent="percent" :size-text="sizeText" />
    </div>
    <div
      v-else-if="camoufox.error"
      key="error"
      role="alert"
      class="pointer-events-auto flex w-full max-w-full items-start gap-3 rounded border border-red-500/50 bg-panel px-4 py-3 text-sm text-red-300 shadow-xl sm:w-96"
    >
      <p class="min-w-0 flex-1 break-words">
        {{ t('camoufox.failed').replace('{reason}', logText(camoufox.error)) }}
      </p>
      <button
        type="button"
        class="shrink-0 rounded border border-red-500/40 px-3 py-1 text-xs font-medium text-red-200 transition hover:bg-red-500/20"
        @click="emit('retry')"
      >
        {{ t('camoufox.retry') }}
      </button>
    </div>
  </Transition>
</template>
