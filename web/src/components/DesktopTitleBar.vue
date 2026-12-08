<script setup lang="ts">
import { onMounted, onUnmounted, ref } from 'vue'
import { desktopPlatform, sendDesktop } from '@/desktop'
import { useI18n } from '@/i18n'
import UiIcon from './UiIcon.vue'

const { t } = useI18n()
const mac = desktopPlatform === 'darwin'
const maximised = ref(false)
// --desktop-titlebar 是标题栏高度，贴顶的浮层从它的下沿开始
document.documentElement.style.setProperty('--desktop-titlebar', '36px')

// updateMaximised 按窗口是否占满可用屏幕区域切换最大化与还原按钮
function updateMaximised(): void {
  maximised.value =
    window.outerWidth >= window.screen.availWidth && window.outerHeight >= window.screen.availHeight
}

onMounted(() => {
  updateMaximised()
  window.addEventListener('resize', updateMaximised)
})
onUnmounted(() => window.removeEventListener('resize', updateMaximised))
</script>

<template>
  <header
    data-wails-region="caption"
    class="desktop-drag flex h-[36px] shrink-0 items-center border-b border-line bg-panel select-none"
    @dblclick="mac || sendDesktop('toggle-maximise')"
  >
    <div v-if="!mac" class="desktop-no-drag ml-auto flex h-full">
      <button
        type="button"
        data-wails-region="minimize"
        :aria-label="t('window.minimise')"
        class="flex h-full w-[44px] items-center justify-center text-gray-400 transition hover:bg-raised hover:text-white"
        @click="sendDesktop('minimise')"
      >
        <UiIcon name="windowMinimise" :size="14" />
      </button>
      <button
        type="button"
        data-wails-region="maximize"
        :aria-label="maximised ? t('window.restore') : t('window.maximise')"
        class="flex h-full w-[44px] items-center justify-center text-gray-400 transition hover:bg-raised hover:text-white"
        @click="sendDesktop('toggle-maximise')"
      >
        <UiIcon :name="maximised ? 'windowRestore' : 'windowMaximise'" :size="12" />
      </button>
      <button
        type="button"
        data-wails-region="close"
        :aria-label="t('window.close')"
        class="flex h-full w-[44px] items-center justify-center text-gray-400 transition hover:bg-[#c42b1c] hover:text-[#fff] active:bg-[#c42b1c]/90"
        @click="sendDesktop('close')"
      >
        <UiIcon name="close" :size="15" />
      </button>
    </div>
  </header>
</template>

<style scoped>
.desktop-drag {
  --wails-draggable: drag;
}

.desktop-no-drag {
  --wails-draggable: no-drag;
}
</style>
