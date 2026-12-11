import { cachedLoader } from '@/lazy'
import { warmStudioFonts } from '@/warmup'

// 试用页与高频弹窗的共用按需加载器，空闲预取后同步复用已解析模块，避免额外的宏任务等待
export const studioLayoutLoader = cachedLoader(() => import('./StudioLayout.vue'))
export const playgroundPageLoader = cachedLoader(() => import('./PlaygroundPage.vue'))
export const periodicTableLoader = cachedLoader(() => import('./PeriodicTable.vue'))
export const jsonEditorDialogLoader = cachedLoader(() => import('./JsonEditorDialog.vue'))
export const libraryPageLoader = cachedLoader(() => import('./LibraryPage.vue'))
export const commandPaletteLoader = cachedLoader(() => import('./shell/CommandPalette.vue'))

// prefetchStudioEntry 预取 API 试用页入口与字体，供管理端空闲预热与侧栏悬停共用
export function prefetchStudioEntry(): Promise<unknown> {
  return Promise.all([studioLayoutLoader.prefetch(), playgroundPageLoader.prefetch()]).then(() => {
    warmStudioFonts()
  })
}
