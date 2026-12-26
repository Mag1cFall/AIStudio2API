<script lang="ts">
import { reactive, shallowRef } from 'vue'
import type { GeneratedImage } from '@/types'

// images 是已读取的生成图片，离开本页后保留，再次进入时先显示；removed 是等待撤销、正在删除与已删除的图片 ID
const images = shallowRef<GeneratedImage[]>()
const removed = reactive(new Set<string>())
</script>

<script setup lang="ts">
import { computed, onMounted, onUnmounted, ref } from 'vue'
import { RouterLink } from 'vue-router'
import { api } from '@/api'
import { useConsole } from '@/console'
import { useI18n } from '@/i18n'
import UiGradientSpinner from '@/playground/ui/UiGradientSpinner.vue'
import UiIcon from '@/playground/ui/UiIcon.vue'
import { downloadAttachment, generatedName, viewAttachment, type ViewerItem } from './attachment'
import { fileSize } from './bytes'
import LibraryTabs from './LibraryTabs.vue'
import { promptMediaURL } from './media-store'
import { forgetImage } from './session'

const { t, locale, errorText } = useI18n()
const { showNotice } = useConsole()
const error = ref('')

const shown = computed(() => images.value?.filter((image) => !removed.has(image.id)) ?? [])
const total = computed(() => shown.value.reduce((sum, image) => sum + image.size, 0))
const summary = computed(() =>
  t('pg.imagesSummary')
    .replace('{count}', String(shown.value.length))
    .replace('{size}', fileSize(total.value, locale.value)),
)
// itemOf 按图片 ID 给出大图查看项
const itemOf = computed(
  () =>
    new Map(
      images.value?.map((image): [string, ViewerItem] => [
        image.id,
        {
          part: { inlineData: { mimeType: image.mime_type, data: '', mediaId: image.id } },
          name: generatedName(image.mime_type, Date.parse(image.created_at)),
        },
      ]),
    ),
)

function view(image: GeneratedImage): void {
  void viewAttachment(
    shown.value.map((entry) => itemOf.value.get(entry.id)!),
    itemOf.value.get(image.id)!.part,
  )
}

// remove 先从列表隐藏图片，提示消失前可撤销，之后从全部对话中删除并释放空间
function remove(image: GeneratedImage): void {
  removed.add(image.id)
  showNotice(t('pg.imageDeleted'), 'success', {
    undo: () => removed.delete(image.id),
    done: async (closing) => {
      try {
        await api.deleteGeneratedImage(image.id, closing)
        forgetImage(image.id)
      } catch (cause) {
        removed.delete(image.id)
        showNotice(errorText(cause), 'error')
      }
    },
  })
}

async function load(): Promise<void> {
  error.value = ''
  try {
    images.value = await api.generatedImages()
  } catch (cause) {
    if (shown.value.length > 0) showNotice(errorText(cause), 'error')
    else error.value = errorText(cause)
  }
}
onMounted(load)

// batch 是每次加入页面的图片数，滚到末尾附近时再加入一批
const batch = 60
const limit = ref(batch)
const sentinel = new IntersectionObserver(
  ([entry]) => {
    if (entry!.isIntersecting) limit.value += batch
  },
  { rootMargin: '1000px' },
)
function observe(element: unknown): void {
  sentinel.disconnect()
  if (element instanceof HTMLElement) sentinel.observe(element)
}
onUnmounted(() => sentinel.disconnect())
</script>

<template>
  <div class="library-images">
    <div class="view">
      <div class="header-row">
        <LibraryTabs />
        <span v-if="shown.length > 0" class="summary">{{ summary }}</span>
      </div>
      <div v-if="images === undefined && error === ''" class="state">
        <UiGradientSpinner />
      </div>
      <div v-else-if="error !== '' && shown.length === 0" class="state" role="alert">
        <p>{{ error }}</p>
        <button type="button" ms-button class="ms-button-primary" @click="load">
          {{ t('pg.retry') }}
        </button>
      </div>
      <div v-else-if="shown.length === 0" class="state">
        <p>{{ t('pg.imagesEmpty') }}</p>
        <RouterLink to="/prompts/new_image" ms-button class="ms-button-primary">
          <UiIcon name="add" :size="18" />
          {{ t('pg.newImage') }}
        </RouterLink>
      </div>
      <ul v-else class="grid">
        <li v-for="image in shown.slice(0, limit)" :key="image.id" class="tile">
          <button
            type="button"
            class="thumbnail"
            :aria-label="`${t('pg.preview')} ${itemOf.get(image.id)!.name}`"
            @click="view(image)"
          >
            <img :src="`${promptMediaURL(image.id)}?thumbnail`" alt="" loading="lazy" />
          </button>
          <div class="controls">
            <button
              v-tooltip.below="t('pg.download')"
              type="button"
              ms-button
              class="ms-button-borderless ms-button-icon ms-button-small"
              :aria-label="t('pg.download')"
              @click="downloadAttachment(itemOf.get(image.id)!)"
            >
              <UiIcon name="download" :size="18" />
            </button>
            <button
              v-tooltip.below="t('common.delete')"
              type="button"
              ms-button
              class="ms-button-borderless ms-button-icon ms-button-small"
              :aria-label="t('common.delete')"
              @click="remove(image)"
            >
              <UiIcon name="delete" :size="18" />
            </button>
          </div>
          <div class="caption">
            <RouterLink
              v-tooltip.overflow="image.prompt_title || t('pg.untitled')"
              :to="`/prompts/${encodeURIComponent(image.prompt_id)}`"
              class="prompt-link"
              >{{ image.prompt_title || t('pg.untitled') }}</RouterLink
            >
            <span v-if="image.size > 0" class="size">{{ fileSize(image.size, locale) }}</span>
          </div>
        </li>
        <li v-if="shown.length > limit" :key="limit" :ref="observe" class="sentinel"></li>
      </ul>
    </div>
  </div>
</template>

<style scoped>
.library-images {
  height: 100%;
  overflow-y: auto;
  padding: 0 24px;
  scrollbar-gutter: stable both-edges;
}

.view {
  display: flex;
  flex-direction: column;
  min-height: 100%;
  max-width: 960px;
  margin: 0 auto;
  padding: 60px 0 24px;
}

.header-row {
  display: flex;
  flex-wrap: wrap;
  gap: 8px;
  align-items: center;
  justify-content: space-between;
  min-height: 40px;
  margin-bottom: 32px;
}

.summary {
  color: var(--color-v3-text-var);
  font-variant-numeric: tabular-nums;
}

.state {
  display: flex;
  flex: 1;
  flex-direction: column;
  gap: 12px;
  align-items: center;
  justify-content: center;
}

.state p {
  margin: 0;
  color: var(--color-v3-text-var);
}

.grid {
  display: grid;
  grid-template-columns: repeat(auto-fill, minmax(180px, 1fr));
  gap: 16px;
  margin: 0;
  padding: 0;
  list-style: none;
}

@media screen and (max-width: 768px) {
  .grid {
    grid-template-columns: repeat(2, minmax(0, 1fr));
    gap: 12px;
  }
}

.tile {
  position: relative;
  min-width: 0;
}

.thumbnail {
  display: block;
  width: 100%;
  aspect-ratio: 1;
  padding: 0;
  overflow: clip;
  border: none;
  border-radius: 8px;
  background: var(--color-v3-surface-container);
  cursor: pointer;
}

.thumbnail:focus-visible {
  outline: 2px solid var(--color-v3-outline-accent);
  outline-offset: 2px;
}

.thumbnail img {
  display: block;
  width: 100%;
  height: 100%;
  object-fit: cover;
}

.controls {
  position: absolute;
  top: 6px;
  right: 6px;
  display: flex;
  gap: 4px;
  border-radius: 16px;
  background: var(--color-v3-surface-container-high);
  opacity: 0;
}

.tile:is(:hover, :focus-within) .controls {
  opacity: 1;
}

@media (hover: none) {
  .controls {
    opacity: 1;
  }
}

.caption {
  display: flex;
  gap: 8px;
  align-items: baseline;
  margin-top: 6px;
  font-size: 12px;
  line-height: 18px;
}

.prompt-link {
  flex: 1;
  min-width: 0;
  overflow: hidden;
  color: var(--color-v3-text);
  text-overflow: ellipsis;
  white-space: nowrap;
}

.prompt-link:not(:hover) {
  text-decoration: none;
}

.size {
  flex: none;
  color: var(--color-v3-text-var);
  font-variant-numeric: tabular-nums;
}
</style>
