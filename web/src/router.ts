import { createRouter, createWebHistory, type RouteRecordRaw } from 'vue-router'
import App from './App.vue'
import { basePath } from './base'
import { afterTask } from './lazy'
import { libraryPageLoader, playgroundPageLoader } from './playground/preload'

declare module 'vue-router' {
  // RouteMeta 中 studio 表示 API 试用页，其余路由为管理端主页面
  interface RouteMeta {
    studio?: boolean
  }
}

// studio 为 API 试用页的路由信息，路径与官网 Playground 相同
const studio = { studio: true }

const routes: RouteRecordRaw[] = [
  { path: '/', name: 'console', component: App },
  { path: '/login', name: 'login', component: App },
  {
    path: '/prompts/new_chat',
    name: 'prompt',
    component: playgroundPageLoader.load,
    meta: studio,
  },
  {
    path: '/prompts/new_image',
    name: 'image',
    component: () => import('@/playground/media/ImageRoute.vue').then(afterTask),
    meta: studio,
  },
  // 视频页与官网一样转到对话页，以目录别名 omni-featured 选中当前的 Omni 模型
  {
    path: '/prompts/new_video',
    redirect: (to) => ({
      path: '/prompts/new_chat',
      query: { ...to.query, model: 'omni-featured' },
    }),
  },
  {
    path: '/generate-speech',
    name: 'speech',
    component: () => import('@/playground/media/SpeechPage.vue').then(afterTask),
    meta: studio,
  },
  {
    path: '/new_music',
    name: 'music',
    component: () => import('@/playground/media/MusicPage.vue').then(afterTask),
    meta: studio,
  },
  {
    path: '/live',
    name: 'live',
    component: () => import('@/playground/media/LivePage.vue').then(afterTask),
    meta: studio,
  },
  {
    path: '/library',
    name: 'library',
    component: libraryPageLoader.load,
    meta: studio,
  },
  {
    path: '/library/images',
    name: 'images',
    component: () => import('@/playground/LibraryImages.vue').then(afterTask),
    meta: studio,
  },
  {
    path: '/prompts/:id',
    name: 'saved',
    component: () => import('@/playground/PromptRoute.vue').then(afterTask),
    meta: studio,
  },
  { path: '/:pathMatch(.*)*', redirect: '/' },
]

export const router = createRouter({ history: createWebHistory(basePath), routes })
