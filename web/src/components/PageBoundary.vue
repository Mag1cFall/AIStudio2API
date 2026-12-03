<script setup lang="ts">
import { ErrorCodes, onErrorCaptured, ref, watch } from 'vue'

// page 标识显示中的页面，切换后清除出错状态
const props = defineProps<{ page: string }>()
defineSlots<{ default(props: { error: Error | null }): unknown }>()

// drawingFailed 判断 onErrorCaptured 的 info 是否来自 setup 函数或渲染函数，这两处出错时页面画不出来
// 生产构建的 info 是 https://vuejs.org/error-reference/#runtime-<错误码>，开发构建的是错误来源的文字
function drawingFailed(info: string): boolean {
  return (
    info === 'setup function' ||
    info === 'render function' ||
    info.endsWith(`#runtime-${ErrorCodes.SETUP_FUNCTION}`) ||
    info.endsWith(`#runtime-${ErrorCodes.RENDER_FUNCTION}`)
  )
}

// error 是显示中的页面在 setup 或渲染函数里抛出的错误，插槽用它代替页面内容
const error = ref<Error | null>(null)
watch(
  () => props.page,
  () => (error.value = null),
)

// 记录之后错误仍向上传播，由 Vue 上报到控制台；其余来源（事件处理器、watcher、生命周期钩子）的错误不影响页面绘制，不记录
// 已挂载却不在文档中的组件属于 KeepAlive 缓存里没有显示的页面
onErrorCaptured((cause, instance, info) => {
  if (!drawingFailed(info) || instance?.$el?.isConnected === false) return
  error.value = cause instanceof Error ? cause : new Error(String(cause))
})
</script>

<template>
  <slot :error="error" />
</template>
