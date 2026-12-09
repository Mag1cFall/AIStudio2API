<script lang="ts">
import { api, type AdminSession } from '@/api'
import { studioLayoutLoader } from '@/playground/preload'
import { router } from '@/router'
import { pauseWarmup } from '@/warmup'

// initialSession 是页面载入时与路由分块、界面文案同时发出的会话请求
const initialSession = api.session()
// 首个页面属于 API 试用页时与路由分块同时开始加载布局
if (router.resolve(location.pathname).meta.studio) void studioLayoutLoader.prefetch()
router.beforeEach((to, from) => {
  if (from.matched.length > 0) pauseWarmup(450)
  if (to.meta.studio) void studioLayoutLoader.prefetch()
})
</script>

<script setup lang="ts">
import { defineAsyncComponent, onMounted, ref, watch } from 'vue'
import { useRoute } from 'vue-router'
import { useI18n } from '@/i18n'
import { useConsole } from '@/console'
import App from './App.vue'
import DesktopTitleBar from './components/DesktopTitleBar.vue'
import { desktopPlatform, startDesktop } from './desktop'

const StudioLayout = defineAsyncComponent(studioLayoutLoader.load)
const LoginPage = defineAsyncComponent(() => import('./components/LoginPage.vue'))
const DetailDialog = defineAsyncComponent(() => import('./components/DetailDialog.vue'))
const { t, errorText, locale } = useI18n()
const route = useRoute()
const session = ref<AdminSession | null>(null)
const error = ref('')
// leaveDialogShown 在首次触发未保存设置离开确认后保持为真，避免首屏挂载对话框分块
const leaveDialogShown = ref(false)
const {
  startConsole,
  stopConsole,
  commitDelete,
  pendingLeave,
  requestUnsavedLeave,
  confirmUnsavedLeave,
  cancelUnsavedLeave,
} = useConsole()
watch(pendingLeave, (value) => {
  if (value !== null) leaveDialogShown.value = true
})

// authenticated 在登录期间保持同一份管理数据与事件订阅
watch(
  () => session.value?.authenticated,
  (authenticated) => {
    if (authenticated) startConsole()
    else stopConsole()
  },
)

// safeRedirect 只接受以单个斜杠开头的非登录站内路径，防止跳转到外部地址
function safeRedirect(value: unknown): string | null {
  if (typeof value !== 'string') return null
  if (!value.startsWith('/') || value.startsWith('//') || value.startsWith('/\\')) return null
  if (value === '/login' || value.startsWith('/login?') || value.startsWith('/login#')) return null
  return value
}

// setSession 根据会话切换独立登录页与管理控制台，未登录时记录原地址，登录成功后回到原站内路径
function setSession(value: AdminSession): void {
  session.value = value
  if (!value.authenticated) {
    if (route.path === '/login') return
    const target = safeRedirect(location.pathname + location.search)
    void router.replace(
      target && target !== '/' ? { path: '/login', query: { redirect: target } } : '/login',
    )
    return
  }
  if (route.path === '/login') {
    const raw = Array.isArray(route.query.redirect) ? route.query.redirect[0] : route.query.redirect
    const redirect = safeRedirect(raw)
    if (redirect !== null) {
      void router.replace(redirect)
      return
    }
    const { redirect: _ignored, ...rest } = route.query
    void router.replace(Object.keys(rest).length > 0 ? { path: '/', query: rest } : '/')
  }
}

// expireSession 卸载控制台及其事件订阅
function expireSession(): void {
  setSession({ enabled: true, authenticated: false, username: '' })
}

// loadSession 在加载管理数据前确认会话
async function loadSession(request = api.session()): Promise<void> {
  error.value = ''
  try {
    setSession(await request)
  } catch (cause) {
    error.value = errorText(cause)
  }
}

// performLogout 提交等待中的账户删除并撤销当前会话
async function performLogout(): Promise<void> {
  try {
    await commitDelete()
    await api.logout()
    expireSession()
  } catch (cause) {
    error.value = errorText(cause)
  }
}

// logout 在存在未保存设置时走站内确认框，确认后再退出登录
function logout(): void {
  requestUnsavedLeave(() => {
    void performLogout()
  })
}

onMounted(() => {
  startDesktop(locale, router)
  window.addEventListener('admin-session-expired', expireSession)
  window.addEventListener('admin-session-changed', () => void loadSession())
  void loadSession(initialSession)
})
</script>

<template>
  <div class="flex h-full w-full flex-col">
    <DesktopTitleBar v-if="desktopPlatform" />
    <div class="min-h-0 flex-1">
      <div
        v-if="error"
        role="alert"
        class="fixed top-[calc(var(--desktop-titlebar,0px)+1rem)] right-4 z-50 max-w-sm rounded border border-red-500/40 bg-panel p-4 text-red-300"
      >
        {{ error }}
        <button type="button" class="ml-3 underline" @click="loadSession()">
          {{ t('app.refresh') }}
        </button>
      </div>
      <KeepAlive v-if="session?.authenticated">
        <StudioLayout
          v-if="route.meta.studio"
          :admin-username="session.enabled ? session.username : ''"
          @logout="logout"
        />
        <App v-else :admin-username="session.enabled ? session.username : ''" @logout="logout" />
      </KeepAlive>
      <LoginPage v-else-if="session" @authenticated="setSession" />
      <div v-else class="flex h-full items-center justify-center text-gray-400">
        {{ t('common.loading') }}
      </div>
      <DetailDialog
        v-if="leaveDialogShown"
        :open="pendingLeave !== null"
        :title="t('settings.unsavedBar')"
        narrow
        @close="cancelUnsavedLeave"
      >
        <p class="leading-6 text-gray-300">{{ t('settings.leaveUnsaved') }}</p>
        <div class="mt-5 flex items-center justify-end gap-2">
          <button
            type="button"
            class="rounded border border-line bg-raised px-3 py-1.5 text-sm text-gray-300 transition hover:bg-line"
            @click="cancelUnsavedLeave"
          >
            {{ t('common.cancel') }}
          </button>
          <button
            type="button"
            class="rounded bg-blue-600 px-3 py-1.5 text-sm font-medium text-white transition hover:bg-blue-500"
            @click="confirmUnsavedLeave"
          >
            {{ t('settings.leaveConfirm') }}
          </button>
        </div>
      </DetailDialog>
    </div>
  </div>
</template>
