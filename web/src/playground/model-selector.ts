import { ref, shallowRef } from 'vue'
import { readPreference, writePreference } from '@/preference'
import type { Model } from '@/types'
import type { PageKind } from './media/kinds'

// ModelChoice 是打开模型选择面板的页面：页面类型、已选模型、当前会话是否有内容与在本页面使用所选模型的处理；对话页另提供会话为 agent 选择的模型与设置它的处理
export interface ModelChoice {
  kind: PageKind
  selected: string
  hasContent: () => boolean
  select: (model: Model) => void
  agentModel?: () => string
  setAgentModel?: (id: string) => void
}

export const modelChoice = shallowRef<ModelChoice>()
export const modelSelectorOpen = ref(false)
export const agentModelOpen = ref(false)
export const agentModelTarget = shallowRef<Model>()

export function openModelSelector(choice: ModelChoice): void {
  modelChoice.value = choice
  modelSelectorOpen.value = true
}

export function openAgentModel(agent: Model, choice: ModelChoice): void {
  modelChoice.value = choice
  agentModelTarget.value = agent
  modelSelectorOpen.value = false
  agentModelOpen.value = true
}

export function agentModelID(agent: Model, choice: ModelChoice | undefined): string {
  return choice?.agentModel?.() || (agent.agent_model ?? '')
}

const starredKey = 'playground_starred_models'

export const starredModels = ref(new Set(readPreference<string[]>(starredKey, [], Array.isArray)))

export function toggleStar(model: Model): void {
  const next = new Set(starredModels.value)
  if (next.has(model.id)) next.delete(model.id)
  else next.add(model.id)
  starredModels.value = next
  writePreference(starredKey, [...next])
}
