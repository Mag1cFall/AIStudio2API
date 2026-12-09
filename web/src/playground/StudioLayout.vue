<script lang="ts">
import { warmStudioFonts } from '@/warmup'

// 标题与等宽字体在布局块求值时开始载入，不等首次排版用到字体时才发起
warmStudioFonts()
</script>

<script setup lang="ts">
import '@fontsource-variable/inter-tight'
import '@fontsource-variable/google-sans-code'
import '@/playground/styles/tokens.css'
import '@/hljs.css'
import '@/playground/styles/base.css'
import {
  computed,
  defineAsyncComponent,
  nextTick,
  onActivated,
  onDeactivated,
  onMounted,
  onUnmounted,
  provide,
  ref,
  shallowReactive,
  useTemplateRef,
  watch,
} from 'vue'
import { RouterView, routeLocationKey, useRoute } from 'vue-router'
import { useNoticeClamp } from '@/clamp'
import { useConsole } from '@/console'
import { useI18n } from '@/i18n'
import { schedulePrefetchQueue } from '@/warmup'
import AutoDismissRow from '@/components/AutoDismissRow.vue'
import PageBoundary from '@/components/PageBoundary.vue'
import UiDisclosure from '@/components/UiDisclosure.vue'
import UiIcon from '@/playground/ui/UiIcon.vue'
import type { PaletteMode } from '@/playground/shell/CommandPalette.vue'
import LeftNav from '@/playground/shell/LeftNav.vue'
import AgentModelPanel from '@/playground/AgentModelPanel.vue'
import ModelSelector from '@/playground/ModelSelector.vue'
import { useMediaQuery } from '@/playground/media-query'
import {
  commandPaletteLoader,
  jsonEditorDialogLoader,
  libraryPageLoader,
  periodicTableLoader,
} from '@/playground/preload'
import { editable } from '@/playground/shortcuts'
import { useTabTitle } from '@/playground/tab-title'

const CommandPalette = defineAsyncComponent(commandPaletteLoader.load)

defineProps<{ adminUsername: string }>()
const emit = defineEmits<{ logout: [] }>()
const { t, logText } = useI18n()
const { notice, closeNotice } = useConsole()

// noticeText 是按界面语言显示的提示正文，服务文案翻译表到达后随之更新
const noticeText = computed(() => logText(notice.message))
const noticeBody = useTemplateRef<HTMLElement>('noticeBody')
// noticeOpen、noticeClamped、noticeClipped 管理提示正文的展开收起与三行超行判定
const {
  open: noticeOpen,
  clamped: noticeClamped,
  clipped: noticeClipped,
  sync: updateNoticeClipped,
} = useNoticeClamp(noticeBody, noticeText)

// studioRoute 在管理端显示期间保留试用页及其子组件的路由
const route = useRoute()
const studioRoute = shallowReactive({ ...route })
provide(routeLocationKey, studioRoute)
watch(
  () => route.fullPath,
  () => {
    if (route.meta.studio) Object.assign(studioRoute, route)
  },
)
useTabTitle(route)

// narrow 与官网一致，960 px 以下导航为抽屉
const narrow = useMediaQuery('(max-width: 960px)')
const expanded = ref(!narrow.value)
watch(narrow, (value) => {
  expanded.value = !value
})

// closeDrawer 在窄屏导航跳转后收起抽屉
function closeDrawer(): void {
  if (narrow.value) expanded.value = false
}

const paletteOpen = ref(false)
const paletteShown = ref(false)
const paletteMode = ref<PaletteMode>('root')

// openPalette 收起窄屏抽屉并打开命令面板
function openPalette(mode: PaletteMode): void {
  closeDrawer()
  paletteShown.value = true
  paletteMode.value = mode
  paletteOpen.value = true
}

// onKeydown 处理官网全局快捷键：Ctrl+/ 打开命令面板，Ctrl+Shift+/ 打开快捷键列表；输入框获得焦点时 Ctrl+/ 不打开
function onKeydown(event: KeyboardEvent): void {
  if (event.code !== 'Slash' || !(event.ctrlKey || event.metaKey) || event.altKey) return
  if (!event.shiftKey && editable(event.target)) return
  event.preventDefault()
  openPalette(event.shiftKey ? 'shortcuts' : 'root')
}

let cancelStudioPrefetch: (() => void) | undefined

onMounted(() => {
  cancelStudioPrefetch = schedulePrefetchQueue(
    [
      periodicTableLoader.prefetch,
      jsonEditorDialogLoader.prefetch,
      libraryPageLoader.prefetch,
      commandPaletteLoader.prefetch,
    ],
    { initialDelay: 1100, stepDelay: 120 },
  )
})

onUnmounted(() => {
  cancelStudioPrefetch?.()
})

onActivated(() => {
  document.documentElement.classList.add('studio')
  window.addEventListener('keydown', onKeydown)
  void nextTick(updateNoticeClipped)
})

onDeactivated(() => {
  document.documentElement.classList.remove('studio')
  window.removeEventListener('keydown', onKeydown)
})
</script>

<template>
  <div class="makersuite-layout">
    <LeftNav
      :expanded="expanded"
      :narrow="narrow"
      :admin-username="adminUsername"
      @toggle="expanded = !expanded"
      @navigate="closeDrawer"
      @logout="emit('logout')"
    />
    <div v-if="narrow && expanded" class="sidebar-overlay" @click="expanded = false"></div>
    <main class="layout-main" :class="{ 'nav-hidden': !expanded }">
      <button
        v-if="!expanded"
        v-tooltip="narrow ? t('nav.open') : t('nav.expand')"
        type="button"
        ms-button
        class="floating-toggle-button ms-button-primary ms-button-icon"
        :aria-label="narrow ? t('nav.open') : t('nav.expand')"
        @click="expanded = true"
      >
        <UiIcon name="menu" :size="20" />
      </button>
      <PageBoundary v-slot="{ error: pageError }" :page="route.fullPath">
        <div v-if="pageError" class="page-error" role="alert">
          <UiIcon name="error" :size="20" class="icon" />
          <div class="page-error-text">
            <p>{{ t('app.panelCrashed') }}</p>
            <p v-tooltip.overflow="pageError.message" class="page-error-detail">
              {{ pageError.message }}
            </p>
          </div>
        </div>
        <RouterView
          v-else-if="
            route.meta.studio || studioRoute.name === 'prompt' || studioRoute.name === 'saved'
          "
          :route="studioRoute"
        />
      </PageBoundary>
    </main>

    <CommandPalette v-if="paletteShown" v-model:open="paletteOpen" v-model:mode="paletteMode" />
    <ModelSelector />
    <AgentModelPanel />

    <div class="notice-stack">
      <Transition name="studio-notice">
        <AutoDismissRow
          v-if="notice.message"
          tag="div"
          :active="notice.tone === 'success'"
          :duration="3200"
          :bar="false"
          :reset-key="notice.id"
          role="status"
          class="callout"
          :class="`${notice.tone}-callout`"
          @dismiss="closeNotice(notice.id)"
        >
          <div class="main-content">
            <UiIcon :name="notice.tone === 'error' ? 'error' : 'check'" :size="20" class="icon" />
            <UiDisclosure v-if="noticeClipped" v-model="noticeOpen" class="notice-disclosure" />
            <div ref="noticeBody" class="message" :class="noticeClamped ? 'clamped' : 'expanded'">
              {{ noticeText }}
            </div>
          </div>
          <button
            type="button"
            ms-button
            class="dismiss-button ms-button-borderless ms-button-icon"
            :aria-label="t('common.close')"
            @click="closeNotice()"
          >
            <UiIcon name="close" :size="20" />
          </button>
        </AutoDismissRow>
      </Transition>
    </div>
  </div>
</template>

<style scoped>
.makersuite-layout {
  display: flex;
  width: 100%;
  height: 100%;
  min-height: 0;
  background: var(--color-v3-surface);
}

.sidebar-overlay {
  position: fixed;
  z-index: 4;
  inset: 0;
  background: var(--color-overlay-background);
}

.layout-main {
  position: relative;
  display: flex;
  flex: 1;
  flex-direction: column;
  min-width: 0;
  min-height: 0;
  background: var(--color-v3-surface);
}

.layout-main.nav-hidden {
  --ms-header-padding-left: 56px;
}

/* page-error 在页面出错时代替页面内容，宽度固定、明细单行省略 */
.page-error {
  display: flex;
  align-items: flex-start;
  width: min(560px, calc(100% - 32px));
  margin: 96px auto 0;
  padding: 16px;
  border: 1px solid var(--color-v3-outline);
  border-radius: 6px;
  background: var(--color-v3-surface-container);
  color: var(--color-v3-text);
  font-size: 14px;
  line-height: 20px;
}

.page-error .icon {
  flex: none;
  color: var(--color-v3-accent-3);
}

.page-error-text {
  min-width: 0;
}

.page-error-detail {
  margin-top: 4px;
  overflow: hidden;
  color: var(--color-v3-text-var);
  text-overflow: ellipsis;
  white-space: nowrap;
}

.floating-toggle-button {
  position: absolute;
  z-index: 3;
  top: 16px;
  left: 20px;
}

@media screen and (max-width: 480px) {
  .layout-main.nav-hidden {
    --ms-header-padding-left: 44px;
  }

  .floating-toggle-button {
    left: 8px;
  }
}

.notice-stack {
  position: fixed;
  z-index: 1000;
  top: calc(var(--desktop-titlebar, 0px) + 42px);
  left: 50%;
  display: flex;
  flex-direction: column;
  align-items: center;
  gap: 8px;
  width: min(672px, calc(100vw - 16px));
  transform: translateX(-50%);
  pointer-events: none;
}

.callout {
  position: relative;
  display: flex;
  align-items: flex-start;
  max-width: min(100%, 400px);
  border: 1px solid var(--color-v3-outline);
  border-radius: 6px;
  background: var(--color-v3-surface-container);
  color: var(--color-v3-text);
  pointer-events: auto;
}

:root:not([data-theme='dark']) .callout {
  box-shadow: var(--shadow-v3-lg);
}

.main-content {
  display: flex;
  flex-grow: 1;
  align-items: flex-start;
  min-width: 200px;
  margin-right: 4px;
  padding: 12px 40px 12px 12px;
  overflow: hidden;
}

.icon {
  flex: none;
  margin-right: 12px;
}

.notice-disclosure {
  margin: -2px 4px -2px -6px;
}

.success-callout .icon {
  color: var(--color-v3-accent-4);
}

.error-callout .icon {
  color: var(--color-v3-accent-3);
}

/* message 是提示正文，默认最多显示三行，展开后限高滚动 */
.message {
  flex: 1;
  min-width: 0;
  font-size: 14px;
  line-height: 20px;
  overflow-wrap: anywhere;
}

.message.clamped {
  display: -webkit-box;
  overflow: hidden;
  -webkit-box-orient: vertical;
  -webkit-line-clamp: 3;
  line-clamp: 3;
}

.message.expanded {
  max-height: 40vh;
  overflow-y: auto;
}

.studio-notice-enter-active,
.studio-notice-leave-active {
  transition:
    opacity 160ms ease,
    transform 160ms ease;
}

.studio-notice-enter-from,
.studio-notice-leave-to {
  opacity: 0;
  transform: translateY(-8px);
}

.dismiss-button {
  position: absolute;
  top: 6px;
  right: 6px;
}
</style>
