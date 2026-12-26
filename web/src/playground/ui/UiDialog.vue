<script setup lang="ts">
import {
  DialogClose,
  DialogContent,
  DialogOverlay,
  DialogPortal,
  DialogRoot,
  DialogTitle,
  VisuallyHidden,
} from 'reka-ui'
import { ref, watch } from 'vue'
import { useI18n } from '@/i18n'
import UiIcon from './UiIcon.vue'

const open = defineModel<boolean>('open', { required: true })
// headerless 的对话框不显示标题栏，标题只供读屏
// scrim 的对话框以 30% 不透明的页面底色盖住整个页面
// media 的对话框供看图片与视频，窗口窄时几乎占满屏幕宽度，内容左右贴边；--dialog-max-width 是对话框的最大宽度，内容可引用
withDefaults(
  defineProps<{
    title: string
    width?: string
    closable?: boolean
    headerless?: boolean
    scrim?: boolean
    media?: boolean
  }>(),
  { width: '560px', closable: true, headerless: false, scrim: false, media: false },
)
const { t } = useI18n()
// shown 在首次打开后保持为真，对话框首次打开前不挂载浮层与内容
const shown = ref(open.value)
watch(open, (value) => (shown.value ||= value))
</script>

<template>
  <DialogRoot v-model:open="open">
    <DialogPortal v-if="shown">
      <DialogOverlay class="ms-dialog-overlay" :class="{ 'ms-dialog-scrim': scrim }" />
      <DialogContent
        class="ms-dialog"
        :class="{ 'ms-dialog-media': media }"
        :style="{ width }"
        :aria-describedby="undefined"
      >
        <VisuallyHidden v-if="headerless" as-child>
          <DialogTitle>{{ title }}</DialogTitle>
        </VisuallyHidden>
        <div v-else class="ms-dialog-header">
          <span v-if="$slots.leading" class="ms-dialog-header-leading"
            ><slot name="leading"
          /></span>
          <DialogTitle class="ms-dialog-title">{{ title }}</DialogTitle>
          <span v-if="$slots.header" class="ms-dialog-header-actions"><slot name="header" /></span>
          <DialogClose
            v-if="closable"
            type="button"
            ms-button
            class="ms-button-borderless ms-button-icon"
            :aria-label="t('common.close')"
          >
            <UiIcon name="close" :size="20" />
          </DialogClose>
        </div>
        <div class="ms-dialog-content"><slot /></div>
        <div v-if="$slots.actions" class="ms-dialog-actions"><slot name="actions" /></div>
      </DialogContent>
    </DialogPortal>
  </DialogRoot>
</template>

<style scoped>
.ms-dialog-overlay {
  position: fixed;
  z-index: 900;
  inset: 0;
}

.ms-dialog-scrim {
  background-color: var(--color-v3-surface);
  opacity: 0.3;
}

.ms-dialog {
  --dialog-max-width: 80vw;

  position: fixed;
  z-index: 901;
  top: 50%;
  left: 50%;
  display: flex;
  flex-direction: column;
  max-width: var(--dialog-max-width);
  max-height: calc(100dvh - 48px);
  border: 1px solid var(--color-v3-outline-var);
  border-radius: 12px;
  background-color: var(--color-v3-surface-container);
  box-shadow: var(--shadow-v3-md);
  color: var(--color-v3-text);
  transform: translate(-50%, -50%);
  animation: ms-dialog-enter 150ms cubic-bezier(0, 0, 0.2, 1);
}

@media screen and (max-width: 600px) {
  .ms-dialog {
    --dialog-max-width: calc(100vw - 32px);
  }

  .ms-dialog-media .ms-dialog-content {
    padding-inline: 0;
  }
}

.ms-dialog-media {
  --dialog-max-width: max(80vw, min(100vw - 32px, 1000px));
}

/* 媒体对话框打开时，左右滑动与放大后拖到头不触发浏览器的前进与后退 */
:global(:root:has(.ms-dialog-media)) {
  overscroll-behavior-x: none;
}

.ms-dialog-header {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 8px;
  margin-bottom: 1px;
  padding: 24px 16px 16px;
  color: var(--mat-sys-on-surface);
  font-size: 16px;
  font-weight: 500;
  line-height: 24px;
}

.ms-dialog-header-leading {
  display: flex;
  margin-left: -8px;
}

.ms-dialog-header-leading + .ms-dialog-title {
  margin-right: auto;
}

.ms-dialog-header-actions {
  display: flex;
  margin-right: -8px;
  margin-left: auto;
}

.ms-dialog-title {
  margin: 0;
  font: inherit;
}

.ms-dialog-content {
  min-height: 0;
  overflow: auto;
  padding: 0 16px 24px;
  color: var(--mat-sys-on-surface-variant);
  line-height: 17.5px;
}

.ms-dialog-actions {
  display: flex;
  justify-content: flex-end;
  gap: 12px;
  padding: 0 16px 24px;
  border-top: 1px solid transparent;
}

@keyframes ms-dialog-enter {
  from {
    opacity: 0;
    transform: translate(-50%, -50%) scale(0.8);
  }
}
</style>
