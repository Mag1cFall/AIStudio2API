import { computed } from 'vue'
import type { TranslationKey } from '@/i18n'
import type { IconName } from '@/playground/ui/icons'
import { hasCode, isAgent, toolCodes, toolCompatible, type Tool } from './catalog'
import { usePlayground } from './session'
import { groundingTools } from './shell/preferences'

interface ToolDefinition {
  id: Tool
  label: TranslationKey
  tooltip: TranslationKey
  icon: IconName
  editable?: boolean
}

// toolDefinitions 是官网工具分组的开关顺序
const toolDefinitions: ToolDefinition[] = [
  {
    id: 'structured_output',
    label: 'pg.structuredOutput',
    tooltip: 'pg.structuredOutputTip',
    icon: 'structuredOutput',
    editable: true,
  },
  { id: 'code_execution', label: 'pg.agentMode', tooltip: 'pg.agentModeTip', icon: 'code' },
  {
    id: 'function_declarations',
    label: 'pg.functionCalling',
    tooltip: 'pg.functionCallingTip',
    icon: 'functionCalling',
    editable: true,
  },
  { id: 'google_search', label: 'pg.googleSearch', tooltip: 'pg.googleSearchTip', icon: 'google' },
  { id: 'google_maps', label: 'pg.googleMaps', tooltip: 'pg.googleMapsTip', icon: 'maps' },
  { id: 'image_search', label: 'pg.imageSearch', tooltip: 'pg.imageSearchTip', icon: 'modeImage' },
  { id: 'url_context', label: 'pg.urlContext', tooltip: 'pg.urlContextTip', icon: 'link' },
]

// remembered 是开关状态沿用到新对话的工具
const remembered: Tool[] = ['google_search', 'google_maps', 'image_search']

// agentCodeExecution 是 agent 的代码执行开关：与官网 agent 页面一样称为代码执行
const agentCodeExecution = { label: 'pg.codeExecution', tooltip: 'pg.codeExecutionTip' } as const

export function useTools() {
  const { session, currentModel } = usePlayground()
  const tools = computed(() =>
    toolDefinitions
      .filter((tool) => hasCode(currentModel.value, toolCodes[tool.id]))
      .map((tool) => ({
        ...tool,
        ...(tool.id === 'code_execution' && isAgent(currentModel.value) && agentCodeExecution),
        enabled: session.settings.tools.includes(tool.id),
        disabled: !toolCompatible(currentModel.value, tool.id, session.settings.tools),
      })),
  )

  function setTool(id: Tool, enabled: boolean): void {
    const current = session.settings.tools.filter((tool) => tool !== id)
    session.settings.tools = enabled ? [...current, id] : current
    if (remembered.includes(id) && !isAgent(currentModel.value))
      groundingTools.value = [
        ...groundingTools.value.filter((tool) => tool !== id),
        ...(enabled ? [id] : []),
      ]
  }

  return { tools, setTool }
}
