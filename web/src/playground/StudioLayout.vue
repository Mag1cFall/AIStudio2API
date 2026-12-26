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
import { hostPaused } from '@/hostPause'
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
import MediaViewDialog from '@/playground/media/MediaViewDialog.vue'
import { useMediaQuery } from '@/playground/media-query'
import { noticeDock } from '@/playground/notice-dock'
import {
  commandPaletteLoader,
  jsonEditorDialogLoader,
  libraryPageLoader,
  periodicTableLoader,
} from '@/playground/preload'
import { navExpanded } from '@/playground/shell/preferences'
import { editable } from '@/playground/shortcuts'
import { useTabTitle } from '@/playground/tab-title'

const CommandPalette = defineAsyncComponent(commandPaletteLoader.load)

defineProps<{ adminUsername: string }>()
const emit = defineEmits<{ logout: [] }>()
const { t, logText } = useI18n()
const { notice, noticeAction, showNotice, undoNotice, closeNotice } = useConsole()

const noticeText = computed(() => logText(notice.message))
// docked 表示提示排在页面留出的位置，不盖住内容；几秒后自动消失的提示浮在页面上方
const docked = computed(() => noticeDock.value !== null && notice.tone !== 'success')
// covered 返回页面上是否开着弹窗、侧滑面板或窄屏的运行设置
const covered = () =>
  document.querySelector('.ms-dialog-overlay, .ms-panel-overlay, .settings-overlay') !== null
// raised 表示提示出现时页面被它们盖住，关闭之前提示浮在它们上方
const raised = ref(false)
watch(
  () => notice.id,
  () => (raised.value = covered()),
)
// held 表示在浮着的提示上按下还没松开：按下先关掉弹窗，松开之前提示留在原处，按下的按钮才收到点击
const held = ref(false)
function hold(): void {
  held.value = raised.value && covered()
  window.addEventListener('pointerup', release, { once: true })
  window.addEventListener('pointercancel', release, { once: true })
}
// release 在这次松开的点击派发之后执行
function release(): void {
  window.setTimeout(() => (held.value = false))
}
const noticeBody = useTemplateRef<HTMLElement>('noticeBody')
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

// pausedNotice 是说明手机系统暂停了 Termux 的提示编号，恢复回应或离开试用页时收起
let pausedNotice = 0
watch(
  () => hostPaused.value && route.meta.studio === true,
  (paused) => {
    if (paused) {
      showNotice(
        t('app.hostPausedNotice')
          .replace('{title}', t('app.hostPaused'))
          .replace('{help}', t('app.hostPausedHelp')),
        'error',
      )
      pausedNotice = notice.id
    } else if (pausedNotice !== 0) closeNotice(pausedNotice)
  },
  { immediate: true },
)

// narrow 与官网一致，960 px 以下导航为抽屉
const narrow = useMediaQuery('(max-width: 960px)')
// drawerOpen 是窄屏导航抽屉的开合，宽屏的展开状态随浏览器保存
const drawerOpen = ref(false)
const expanded = computed({
  get: () => (narrow.value ? drawerOpen.value : navExpanded.value),
  set: (value) => ((narrow.value ? drawerOpen : navExpanded).value = value),
})
watch(narrow, () => (drawerOpen.value = false))

function closeDrawer(): void {
  if (narrow.value) expanded.value = false
}

const paletteOpen = ref(false)
const paletteShown = ref(false)
const paletteMode = ref<PaletteMode>('root')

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
    <MediaViewDialog />

    <Teleport :to="noticeDock" :disabled="!docked">
      <div class="notice-stack" :class="{ docked, raised, held }" @pointerdown.capture="hold">
        <Transition name="studio-notice">
          <AutoDismissRow
            v-if="notice.message"
            tag="div"
            :active="notice.tone === 'success'"
            :duration="noticeAction ? 6000 : 3200"
            :bar="noticeAction !== undefined"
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
              <button v-if="noticeAction" type="button" class="undo-button" @click="undoNotice">
                {{ t('common.undo') }}
              </button>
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
    </Teleport>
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

/* 层级与页头相同，不被页头下沿的渐变盖住 */
.notice-stack.docked:not(.raised),
:global(
  body:not(:has(.ms-dialog-overlay, .ms-panel-overlay, .settings-overlay))
    .notice-stack.docked:not(.held)
) {
  position: relative;
  z-index: 2;
  inset: auto;
  width: auto;
  margin: 0 8px;
  transform: none;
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

.undo-button {
  flex: none;
  margin-left: 12px;
  padding: 0;
  border: none;
  background: none;
  color: var(--color-v3-text-link);
  cursor: pointer;
  font-size: 14px;
  font-weight: 500;
  line-height: 20px;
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
