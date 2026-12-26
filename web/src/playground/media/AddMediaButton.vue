<script setup lang="ts">
import { computed, ref } from 'vue'
import {
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuPortal,
  DropdownMenuRoot,
  DropdownMenuTrigger,
} from 'reka-ui'
import { useI18n } from '@/i18n'
import { audioAccept, imageAccept } from '@/playground/file-types'
import type { IconName } from '@/playground/ui/icons'
import UiIcon from '@/playground/ui/UiIcon.vue'
import CameraDialog from '../CameraDialog.vue'

// image 与 audio 是当前模型接受的文件类型
const props = withDefaults(
  defineProps<{
    icon: IconName
    label: string
    image: boolean
    audio: boolean
    disabled?: boolean
    multiple?: boolean
  }>(),
  { disabled: false, multiple: false },
)
const emit = defineEmits<{ files: [files: File[]] }>()
const { t } = useI18n()
const input = ref<HTMLInputElement>()
const camera = ref<InstanceType<typeof CameraDialog>>()
const accept = computed(() =>
  [props.image ? imageAccept : '', props.audio ? audioAccept : ''].filter(Boolean).join(','),
)

function onChange(): void {
  const files = [...input.value!.files!]
  input.value!.value = ''
  emit('files', files)
}

function onCapture(photo: Blob): void {
  emit('files', [
    new File([photo], `Camera ${new Date().toLocaleString()}.jpg`, { type: 'image/jpeg' }),
  ])
}
</script>

<template>
  <DropdownMenuRoot>
    <DropdownMenuTrigger as-child :disabled="disabled">
      <button
        v-tooltip.below="label"
        type="button"
        ms-button
        class="ms-button-primary ms-button-icon add-icon"
        :aria-label="label"
        :aria-disabled="disabled"
      >
        <UiIcon :name="icon" :size="20" />
      </button>
    </DropdownMenuTrigger>
    <DropdownMenuPortal>
      <DropdownMenuContent side="top" align="start" :side-offset="4" class="ms-menu-panel">
        <DropdownMenuItem class="ms-menu-item" @select="input?.click()">
          <UiIcon name="upload" :size="18" />
          <span class="ms-menu-item-text">{{
            t(audio ? 'pg.uploadFiles' : 'pg.uploadImage')
          }}</span>
        </DropdownMenuItem>
        <DropdownMenuItem v-if="image" class="ms-menu-item" @select="camera?.start()">
          <UiIcon name="camera" :size="18" />
          <span class="ms-menu-item-text">{{ t('pg.camera') }}</span>
        </DropdownMenuItem>
      </DropdownMenuContent>
    </DropdownMenuPortal>
  </DropdownMenuRoot>
  <input
    ref="input"
    type="file"
    class="file-input"
    :accept="accept"
    :multiple="multiple"
    @change="onChange"
  />
  <CameraDialog ref="camera" @capture="onCapture" />
</template>

<style scoped>
.file-input {
  display: none;
}

.add-icon {
  width: 32px;
  height: 32px;
}
</style>
