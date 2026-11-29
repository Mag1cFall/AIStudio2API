import type { Model, ServiceConfig } from '@/types'

// hiddenModels 返回 HIDE_MODELS 中的模型 ID，与服务端一致去掉 models/ 前缀
export function hiddenModels(value: string): Set<string> {
  return new Set(
    value
      .split(',')
      .map((id) => id.trim().replace(/^models\//, ''))
      .filter(Boolean),
  )
}

// buildChatModel 判断模型是否为经 Build 写代码助手回答的 -build 模型，按模型 ID 的 -build 后缀判断
export function buildChatModel(model: Pick<Model, 'id'>): boolean {
  return model.id.endsWith('-build')
}

// apiVisible 判断模型是否在公开 API 中提供：没有在模型目录中隐藏，-build 模型另需打开 Build 对话模型
export function apiVisible(model: Pick<Model, 'id'>, config: ServiceConfig | null): boolean {
  if (config === null) return true
  if (buildChatModel(model) && !config.build_chat_models) return false
  return !hiddenModels(config.hide_models).has(model.id)
}
