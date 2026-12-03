<script setup lang="ts">
import {
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuPortal,
  DropdownMenuRoot,
  DropdownMenuTrigger,
} from 'reka-ui'
import { useI18n } from '@/i18n'
import UiIcon from '@/playground/ui/UiIcon.vue'

defineProps<{
  running: boolean
  editable?: boolean
  editing?: boolean
  hideEdit?: boolean
  copyable?: boolean
}>()
const emit = defineEmits<{
  edit: []
  rerun: []
  delete: []
  branch: []
  copyText: []
  copyMarkdown: []
}>()
const { t } = useI18n()
</script>

<template>
  <div class="actions hover-or-edit">
    <button
      v-if="editable"
      v-tooltip.below="editing ? t('pg.stopEditing') : t('pg.edit')"
      type="button"
      ms-button
      class="toggle-edit-button ms-button-borderless ms-button-icon"
      :style="{ visibility: hideEdit ? 'hidden' : undefined }"
      :aria-label="editing ? t('pg.stopEditing') : t('pg.edit')"
      :aria-disabled="running"
      @mousedown.prevent
      @click="!running && emit('edit')"
    >
      <UiIcon :name="editing ? 'check' : 'edit'" :size="20" />
    </button>
    <button
      v-tooltip.below="t('pg.rerun')"
      type="button"
      ms-button
      class="ms-button-borderless ms-button-icon"
      :aria-label="t('pg.rerun')"
      :aria-disabled="running"
      @click="!running && emit('rerun')"
    >
      <UiIcon name="spark" :size="20" />
    </button>
    <DropdownMenuRoot :modal="false">
      <DropdownMenuTrigger
        v-tooltip.below="t('pg.moreOptions')"
        ms-button
        class="ms-button-borderless ms-button-icon"
        :aria-label="t('pg.moreOptions')"
      >
        <UiIcon name="more" :size="20" />
      </DropdownMenuTrigger>
      <DropdownMenuPortal>
        <DropdownMenuContent align="end" :side-offset="4" class="ms-menu-panel">
          <DropdownMenuItem class="ms-menu-item" :disabled="running" @select="emit('delete')">
            <UiIcon name="delete" :size="18" />
            <span class="ms-menu-item-text">{{ t('common.delete') }}</span>
          </DropdownMenuItem>
          <DropdownMenuItem class="ms-menu-item" :disabled="running" @select="emit('branch')">
            <UiIcon name="branch" :size="18" />
            <span class="ms-menu-item-text">{{ t('pg.branch') }}</span>
          </DropdownMenuItem>
          <template v-if="copyable">
            <DropdownMenuItem class="ms-menu-item" @select="emit('copyText')">
              <UiIcon name="copy" :size="18" />
              <span class="ms-menu-item-text">{{ t('pg.copyText') }}</span>
            </DropdownMenuItem>
            <DropdownMenuItem class="ms-menu-item" @select="emit('copyMarkdown')">
              <UiIcon name="markdownCopy" :size="18" />
              <span class="ms-menu-item-text">{{ t('pg.copyMarkdown') }}</span>
            </DropdownMenuItem>
          </template>
        </DropdownMenuContent>
      </DropdownMenuPortal>
    </DropdownMenuRoot>
  </div>
</template>
