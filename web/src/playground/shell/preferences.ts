import { preference } from '@/preference'
import type { Tool } from '@/playground/catalog'

const isText = (value: unknown) => typeof value === 'string'
const isFlag = (value: unknown) => typeof value === 'boolean'

// microphone 是 User settings 中所选麦克风的设备 ID，空字符串为系统默认设备
export const microphone = preference('studio_microphone', '', isText)

export type SubmitKey = 'ctrl-enter' | 'enter'

export const submitKey = preference<SubmitKey>(
  'studio_submit_key',
  'ctrl-enter',
  (value) => value === 'ctrl-enter' || value === 'enter',
)

// lastChatModel 是上次为对话选用的模型 ID，新对话沿用它，空字符串为目录默认模型
export const lastChatModel = preference('studio_chat_model', '', isText)

// groundingTools 是新对话默认开启的搜索与地图工具，取自上次对它们的开关
export const groundingTools = preference<Tool[]>('studio_grounding_tools', [], Array.isArray)

// navExpanded、toolsOpen、advancedOpen 是左侧导航、工具与高级设置两个分组的展开状态
export const navExpanded = preference('studio_nav_expanded', true, isFlag)
export const toolsOpen = preference('studio_tools_open', true, isFlag)
export const advancedOpen = preference('studio_advanced_open', false, isFlag)

// audioInput 返回按所选麦克风打开音频输入的约束，设备不可用时浏览器改用其他设备
export function audioInput(): MediaTrackConstraints | true {
  return microphone.value === '' ? true : { deviceId: microphone.value }
}
