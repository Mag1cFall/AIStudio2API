<script setup lang="ts">
import {
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuPortal,
  DropdownMenuRoot,
  DropdownMenuTrigger,
} from 'reka-ui'
import { computed, ref } from 'vue'
import { useI18n, type TranslationKey } from '@/i18n'
import UiIcon from '@/playground/ui/UiIcon.vue'
import {
  attachmentURL,
  conversationMedia,
  downloadAttachment,
  loadAttachmentBlob,
  markDeletedMedia,
  MissingMedia,
  viewAttachment,
} from './attachment'
import { usePlayground } from './session'
import type { Part } from './types'
import { upscaleOptions } from './upscale'

const props = defineProps<{
  part: Part
  generated?: boolean
}>()
const { t } = useI18n()
const { session, currentModel, upscale } = usePlayground()
const failed = ref(false)
const menuOpen = ref(false)
// size 是原图的宽高，载入前为 0
const size = ref({ width: 0, height: 0 })
const options = computed(() =>
  props.generated ? upscaleOptions(currentModel.value, size.value.width, size.value.height) : [],
)
const dimensions = ({ width, height }: { width: number; height: number }) => `${width} × ${height}`

function measure(event: Event): void {
  const { naturalWidth: width, naturalHeight: height } = event.currentTarget as HTMLImageElement
  size.value = { width, height }
}

const media = () => conversationMedia(session.turns, props.part)

function view(): void {
  void viewAttachment(media(), props.part)
}

function download(): void {
  downloadAttachment(media().find((item) => item.part === props.part)!)
}

// onError 在图片载入失败时显示占位，生成图片已在别处删除时标记为已删除
function onError(): void {
  failed.value = true
  if (props.generated)
    loadAttachmentBlob(props.part).catch((error: unknown) => {
      if (error instanceof MissingMedia) markDeletedMedia(props.part)
    })
}
</script>

<template>
  <span v-if="part.deletedMedia !== undefined || failed" class="image-missing">
    <UiIcon :name="part.deletedMedia === undefined ? 'warning' : 'delete'" :size="18" />
    {{ t(part.deletedMedia === undefined ? 'pg.imageUnavailable' : 'pg.imageDeleted') }}
  </span>
  <!-- image-container 与官网 ms-image-chunk 一致：点击图片打开大图，悬停时右下角显示提高分辨率、下载与查看大图 -->
  <span v-else class="image-container" :class="{ generated, 'menu-open': menuOpen }">
    <button type="button" class="image-button" :aria-label="t('pg.preview')" @click="view">
      <img
        class="loaded-image"
        :src="attachmentURL(part)"
        :alt="part.fileName ?? ''"
        @load="measure"
        @error="onError"
      />
    </button>
    <span class="image-controls">
      <DropdownMenuRoot v-if="options.length > 0" v-model:open="menuOpen" :modal="false">
        <DropdownMenuTrigger
          ms-button
          class="upscale-button ms-button-borderless"
          :disabled="session.running"
        >
          <UiIcon name="upscale" :size="18" />
          {{ t('pg.upscale') }}
          <UiIcon :name="menuOpen ? 'chevronUp' : 'chevronDown'" :size="18" />
        </DropdownMenuTrigger>
        <DropdownMenuPortal>
          <DropdownMenuContent align="start" class="ms-menu-panel upscale-menu">
            <div class="upscale-menu-header">
              <span>{{ t('pg.upscale') }}</span>
              <span>{{ t('pg.upscaleFrom').replace('{size}', dimensions(size)) }}</span>
            </div>
            <DropdownMenuItem
              v-for="option in options"
              :key="option.size"
              class="ms-menu-item upscale-option"
              @select="upscale(part, option.size)"
            >
              <span class="upscale-badge" :class="{ experimental: option.size === '8K' }">{{
                option.size
              }}</span>
              <span class="upscale-details">
                <span class="upscale-dimensions"
                  >{{ dimensions(option)
                  }}<span v-if="option.size === '8K'" class="upscale-experimental">{{
                    t('pg.experimental')
                  }}</span></span
                >
                <span class="upscale-description">{{
                  t(`pg.upscale${option.size}` as TranslationKey)
                }}</span>
              </span>
            </DropdownMenuItem>
            <div class="upscale-menu-footer">
              <UiIcon name="checkCircle" :size="16" class="upscale-footer-icon" />
              {{ t('pg.upscaleNote') }}
            </div>
          </DropdownMenuContent>
        </DropdownMenuPortal>
      </DropdownMenuRoot>
      <button
        v-tooltip.below="t('pg.download')"
        type="button"
        ms-button
        class="ms-button-borderless ms-button-icon ms-button-small"
        :aria-label="t('pg.download')"
        @click="download"
      >
        <UiIcon name="download" :size="18" />
      </button>
      <button
        v-tooltip.below="t('pg.largeView')"
        type="button"
        ms-button
        class="ms-button-borderless ms-button-icon ms-button-small"
        :aria-label="t('pg.largeView')"
        @click="view"
      >
        <UiIcon name="fullscreen" :size="18" />
      </button>
    </span>
  </span>
</template>

<style scoped>
.image-container {
  position: relative;
  display: inline-block;
  max-width: 100%;
  overflow: clip;
  border: 1px solid var(--color-v3-outline-var);
  border-radius: 4px;
  vertical-align: top;
}

.image-container.generated {
  margin: 4px 0 8px;
}

.image-button {
  display: block;
  max-width: 100%;
  padding: 0;
  border: none;
  background: none;
}

.image-button:focus-visible {
  outline: 2px solid var(--color-v3-outline-accent);
  outline-offset: -2px;
}

.loaded-image {
  display: block;
  max-width: 100%;
  max-height: min(30vh, 358px);
  cursor: pointer;
  object-fit: cover;
}

.image-controls {
  position: absolute;
  right: 6px;
  bottom: 6px;
  display: flex;
  gap: 4px;
  border-radius: 16px;
  background: var(--color-v3-surface-container-high);
  opacity: 0;
}

.image-container:is(:hover, :focus-within, .menu-open) .image-controls {
  opacity: 1;
}

.upscale-button {
  gap: 4px;
  padding: 0 8px;
}

@media (hover: none) {
  .image-controls {
    opacity: 1;
  }
}

.image-missing {
  display: inline-flex;
  align-items: center;
  gap: 8px;
  margin: 4px 0 8px;
  padding: 12px 16px;
  border: 1px solid var(--color-v3-outline-var);
  border-radius: 8px;
  color: var(--color-v3-text-var);
}
</style>

<style>
.upscale-menu {
  width: 280px;
}

.upscale-menu-header {
  display: flex;
  justify-content: space-between;
  gap: 8px;
  padding: 4px 16px 8px;
  color: var(--color-v3-text-var);
  font-size: 12px;
  font-variant-numeric: tabular-nums;
  line-height: 16px;
}

.ms-menu-item.upscale-option {
  height: auto;
  min-height: 52px;
  font-weight: 400;
}

.upscale-badge {
  display: inline-flex;
  flex-shrink: 0;
  align-items: center;
  justify-content: center;
  min-width: 34px;
  height: 24px;
  border: 1px solid var(--color-v3-outline);
  border-radius: 6px;
  font-size: 12px;
}

.upscale-badge.experimental {
  border-color: var(--color-v3-accent-1);
  color: var(--color-v3-accent-1);
}

.upscale-details {
  display: flex;
  flex-direction: column;
  gap: 2px;
}

.upscale-dimensions {
  display: flex;
  align-items: center;
  gap: 8px;
  font-size: 13px;
  font-variant-numeric: tabular-nums;
  line-height: 21px;
}

.upscale-experimental {
  color: var(--color-v3-accent-1);
  font-size: 12px;
}

.upscale-description {
  color: var(--color-v3-text-var);
  font-size: 12px;
  line-height: 16px;
}

.upscale-menu-footer {
  display: flex;
  gap: 8px;
  margin-top: 4px;
  padding: 12px 16px 4px;
  border-top: 1px solid var(--color-v3-outline-var);
  color: var(--color-v3-text-var);
  font-size: 12px;
  line-height: 16px;
}

.upscale-footer-icon {
  margin-top: 1px;
  color: var(--color-v3-accent-4);
}
</style>
