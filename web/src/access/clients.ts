import claudeCodeIcon from '@lobehub/icons-static-svg/icons/claudecode-color.svg?raw'
import codexIcon from '@lobehub/icons-static-svg/icons/codex-color.svg?raw'
import openCodeIcon from '@lobehub/icons-static-svg/icons/opencode.svg?raw'
import openClawIcon from '@lobehub/icons-static-svg/icons/openclaw-color.svg?raw'
import magpieIcon from '@lobehub/icons-static-svg/icons/magpie.svg?raw'
import deepSeekIcon from '@lobehub/icons-static-svg/icons/deepseek-color.svg?raw'
import antigravityIcon from '@lobehub/icons-static-svg/icons/antigravity-color.svg?raw'
import cherryIcon from '@lobehub/icons-static-svg/icons/cherrystudio-color.svg?raw'
import sillyTavernIcon from '@lobehub/icons-static-svg/icons/sillytavern-color.svg?raw'
import openWebuiIcon from '@lobehub/icons-static-svg/icons/openwebui.svg?raw'
import lobeHubIcon from '@lobehub/icons-static-svg/icons/lobehub-color.svg?raw'
import newApiIcon from '@lobehub/icons-static-svg/icons/newapi-color.svg?raw'
import type { TranslationKey } from '@/i18n'
import type { Model } from '@/types'
import ompIcon from './icons/omp.svg?raw'
import piIcon from './icons/pi.svg?raw'

// Shell 是写环境变量的终端
export type Shell = 'unix' | 'windows'

// Protocol 是客户端连接本服务使用的接入协议
export type Protocol = 'chat' | 'responses' | 'anthropic' | 'gemini'

// protocolNames 是各接入协议的显示名称
export const protocolNames: Record<Protocol, string> = {
  chat: 'OpenAI Chat Completions',
  responses: 'OpenAI Responses',
  anthropic: 'Anthropic Messages',
  gemini: 'Gemini API',
}

// ClientInput 是生成客户端配置所需的服务地址、API key、所选模型、Claude Code 四档模型、全部对话模型、实时目录、终端、接入协议与界面文案；masked 为真时用于屏幕展示脱敏
export interface ClientInput {
  origin: string
  key: string
  masked?: boolean
  model: Model | undefined
  modelID: string
  tiers: { fable: string; opus: string; sonnet: string; haiku: string }
  models: Model[]
  catalog: Model[]
  shell: Shell
  protocol: Protocol
  t: (key: TranslationKey) => string
}

// ClientField 是在客户端界面中填写的一个字段：客户端当前语言下的字段名与要填的值，choice 表示从选项中选择
export interface ClientField {
  label: string
  value: string
  choice?: boolean
}

// ClientStep 是客户端配置的一步：code 为要写入文件或在终端运行的内容，fields 为在客户端界面中填写的字段，alternative 表示与上一步为并列替代方式
export type ClientStep =
  | {
      kind: 'code'
      text: TranslationKey
      file?: string
      language: string
      code: string
      alternative?: boolean
    }
  | { kind: 'fields'; text: TranslationKey; fields: ClientField[]; alternative?: boolean }

// ClientLink 是一键导入客户端的链接
export interface ClientLink {
  label: TranslationKey
  href: string
}

// Client 是接入页的一个客户端：分组、图标、可用协议（第一个为默认）、说明、主页与生成配置的方法，noModel 表示配置不使用所选模型，importsAll 表示一次配置接入全部协议
export interface Client {
  id: string
  name: string
  icon: string
  group: 'agent' | 'chat' | 'gateway'
  protocols: Protocol[]
  importsAll?: boolean
  summary: TranslationKey
  homepage: string
  noModel?: boolean
  tiers?: boolean
  shell?: boolean
  docker?: boolean
  steps: (input: ClientInput) => ClientStep[]
  links?: (input: ClientInput) => ClientLink[]
}

// keyVariable 是客户端从环境变量读取 key 时使用的变量名
const keyVariable = 'AISTUDIO2API_KEY'

// providerID 是写入客户端配置的提供商 ID
const providerID = 'aistudio2api'

// everyProtocol 是四种接入协议，Chat Completions 为默认
const everyProtocol: Protocol[] = ['chat', 'responses', 'anthropic', 'gemini']

// providerApis 是 pi、omp、dsh 与 OpenClaw 配置的 api 字段在各协议下的取值
const providerApis: Record<Protocol, string> = {
  chat: 'openai-completions',
  responses: 'openai-responses',
  anthropic: 'anthropic-messages',
  gemini: 'google-generative-ai',
}

// openCodePackages 是 OpenCode 各协议使用的 AI SDK 包
const openCodePackages: Record<Protocol, string> = {
  chat: '@ai-sdk/openai-compatible',
  responses: '@ai-sdk/openai',
  anthropic: '@ai-sdk/anthropic',
  gemini: '@ai-sdk/google',
}

// ccFormats 是 CC Switch 深度链接的 apiFormat 在各协议下的取值
const ccFormats: Record<Protocol, string> = {
  chat: 'openai_chat',
  responses: 'openai_responses',
  anthropic: 'anthropic',
  gemini: 'gemini_native',
}

// stripSvgTitle 去掉图标库内联 SVG 中的 <title>，避免悬停弹出错名原生提示与重复朗读文字
function stripSvgTitle(svg: string): string {
  return svg.replace(/<title>[\s\S]*?<\/title>/g, '')
}

// homeFile 按终端返回用户目录下的配置文件路径
function homeFile(shell: Shell, relative: string): string {
  return shell === 'windows' ? `%USERPROFILE%\\${relative.replaceAll('/', '\\')}` : `~/${relative}`
}

// cherryTypes 是 Cherry Studio 各协议的提供商类型 ID（用于一键导入深度链接）与手动抽屉中的端点名称键
const cherryTypes: Record<Protocol, { id: string; endpoint: TranslationKey }> = {
  chat: { id: 'openai', endpoint: 'access.field.cherryEndpointChat' },
  responses: { id: 'openai-response', endpoint: 'access.field.cherryEndpointResponses' },
  anthropic: { id: 'anthropic', endpoint: 'access.field.cherryEndpointAnthropic' },
  gemini: { id: 'gemini', endpoint: 'access.field.cherryEndpointGemini' },
}

// lobeProviders 是 LobeHub 各协议的服务商名称与 Docker 环境变量前缀
const lobeProviders: Record<Protocol, { name: string; prefix: string }> = {
  gemini: { name: 'Google', prefix: 'GOOGLE' },
  chat: { name: 'OpenAI', prefix: 'OPENAI' },
  responses: { name: 'OpenAI', prefix: 'OPENAI' },
  anthropic: { name: 'Anthropic', prefix: 'ANTHROPIC' },
}

// newApiChannels 是 New API 各协议的渠道类型
const newApiChannels: Record<Protocol, string> = {
  gemini: 'Gemini',
  chat: 'OpenAI',
  responses: 'OpenAI',
  anthropic: 'Anthropic',
}

// protocolURL 是各协议的 API 地址：OpenAI 两种协议带 /v1，Gemini 带 /v1beta，Anthropic 为服务地址
function protocolURL(input: ClientInput): string {
  return {
    chat: `${input.origin}/v1`,
    responses: `${input.origin}/v1`,
    anthropic: input.origin,
    gemini: `${input.origin}/v1beta`,
  }[input.protocol]
}

// openCodeURL 是 OpenCode 提供商的 baseURL，AI SDK 的 Anthropic 提供商在 baseURL 后直接拼 /messages
function openCodeURL(input: ClientInput): string {
  return input.protocol === 'anthropic' ? `${input.origin}/v1` : protocolURL(input)
}

// quoteEnv 按终端以单引号包裹环境变量值，避免密钥中的 $、反引号或双引号被终端改写
function quoteEnv(shell: Shell, value: string): string {
  return shell === 'windows'
    ? `'${value.replaceAll("'", "''")}'`
    : `'${value.replaceAll("'", "'\\''")}'`
}

// envBlock 按终端写出设置环境变量的命令，最后一行是随后运行的命令
function envBlock(shell: Shell, variables: [string, string][], command: string): string {
  const lines = variables.map(([name, value]) =>
    shell === 'windows'
      ? `$env:${name} = ${quoteEnv(shell, value)}`
      : `export ${name}=${quoteEnv(shell, value)}`,
  )
  return [...lines, command].join('\n')
}

// envStep 是在终端设置环境变量后运行命令的一步
function envStep(
  input: ClientInput,
  text: TranslationKey,
  variables: [string, string][],
  command: string,
): ClientStep {
  return {
    kind: 'code',
    text,
    language: 'bash',
    code: envBlock(input.shell, variables, command),
  }
}

// json 把配置写为两空格缩进的 JSON
function json(value: unknown): string {
  return JSON.stringify(value, null, 2)
}

// limits 返回模型的上下文与输出 token 上限，目录没有时取 Gemini 对话模型的常见值
function limits(model: Model | undefined): { context: number; output: number } {
  return {
    context: model?.input_token_limit ?? 1048576,
    output: model?.output_token_limit ?? 65536,
  }
}

// gatewayModels 是 new-api Gemini 渠道能转发的模型：渠道按模型名把请求发到 generateContent、embedContent 或 Imagen 的 predict
function gatewayModels(catalog: Model[]): string[] {
  return catalog
    .filter((model) =>
      model.methods.some((method) =>
        ['generateContent', 'embedContent', 'predict'].includes(method),
      ),
    )
    .map((model) => model.id)
}

// ccSwitch 返回 CC Switch 导入提供商的深度链接，参数按 CC Switch 深度链接协议 v1 以 URLSearchParams 编码
function ccSwitch(app: string, params: Record<string, string>): ClientLink {
  const query = new URLSearchParams({ resource: 'provider', app, name: 'AIStudio2API', ...params })
  return { label: 'access.importCCSwitch', href: `ccswitch://v1/import?${query.toString()}` }
}

// magpieLink 返回 Magpie 的导入链接，模型由 Magpie 从本服务的 /v1/models 读取，各智能体按自己的协议使用对应的 base URL
function magpieLink(input: ClientInput): string {
  const query = new URLSearchParams({
    name: 'AIStudio2API',
    chat: `${input.origin}/v1`,
    responses: `${input.origin}/v1`,
    anthropic: input.origin,
    gemini: `${input.origin}/v1beta`,
  })
  if (input.masked) return `magpie://import?${query.toString()}&key=${input.key}`
  query.set('key', input.key)
  return `magpie://import?${query.toString()}`
}

// base64 把 UTF-8 文本编码为标准 Base64
function base64(text: string): string {
  return btoa(String.fromCharCode(...new TextEncoder().encode(text)))
}

// cherryHost 是 Cherry Studio 各提供商类型的 API 地址：OpenAI 两种类型带 /v1，Gemini 与 Anthropic 为服务地址
function cherryHost(input: ClientInput): string {
  return input.protocol === 'chat' || input.protocol === 'responses'
    ? `${input.origin}/v1`
    : input.origin
}

// claudeVariables 是 Claude Code 使用的环境变量：Anthropic 地址、key、主模型、fable、opus、sonnet、haiku 四档模型与主模型的上下文窗口
function claudeVariables(input: ClientInput): [string, string][] {
  return [
    ['ANTHROPIC_BASE_URL', input.origin],
    ['ANTHROPIC_AUTH_TOKEN', input.key],
    ['ANTHROPIC_MODEL', input.modelID],
    ['ANTHROPIC_DEFAULT_FABLE_MODEL', input.tiers.fable],
    ['ANTHROPIC_DEFAULT_OPUS_MODEL', input.tiers.opus],
    ['ANTHROPIC_DEFAULT_SONNET_MODEL', input.tiers.sonnet],
    ['ANTHROPIC_DEFAULT_HAIKU_MODEL', input.tiers.haiku],
    ['CLAUDE_CODE_MAX_CONTEXT_TOKENS', String(limits(input.model).context)],
  ]
}

// clients 是接入页列出的客户端，配置写法取自各客户端文档与本服务 agent-clients 的实测
export const clients: Client[] = [
  {
    id: 'claude-code',
    name: 'Claude Code',
    icon: stripSvgTitle(claudeCodeIcon),
    group: 'agent',
    protocols: ['anthropic'],
    summary: 'access.client.claude',
    homepage: 'https://github.com/anthropics/claude-code',
    tiers: true,
    shell: true,
    steps: (input) => [
      envStep(input, 'access.step.envRun', claudeVariables(input), 'claude'),
      {
        kind: 'code',
        text: 'access.step.settingsFile',
        file: homeFile(input.shell, '.claude/settings.json'),
        language: 'json',
        code: json({ env: Object.fromEntries(claudeVariables(input)) }),
        alternative: true,
      },
    ],
    links: (input) => [
      ccSwitch('claude', {
        endpoint: input.origin,
        apiKey: input.key,
        apiFormat: 'anthropic',
        model: input.modelID,
        opusModel: input.tiers.opus,
        sonnetModel: input.tiers.sonnet,
        haikuModel: input.tiers.haiku,
      }),
    ],
  },
  {
    id: 'codex',
    name: 'Codex',
    icon: stripSvgTitle(codexIcon),
    group: 'agent',
    protocols: ['responses'],
    summary: 'access.client.codex',
    homepage: 'https://github.com/openai/codex',
    shell: true,
    steps: (input) => [
      {
        kind: 'code',
        text: 'access.step.configFile',
        file: homeFile(input.shell, '.codex/config.toml'),
        language: 'ini',
        code: [
          `model = "${input.modelID}"`,
          `model_provider = "${providerID}"`,
          `model_context_window = ${limits(input.model).context}`,
          '',
          `[model_providers.${providerID}]`,
          'name = "AIStudio2API"',
          `base_url = "${input.origin}/v1"`,
          `env_key = "${keyVariable}"`,
          'wire_api = "responses"',
        ].join('\n'),
      },
      envStep(input, 'access.step.keyRun', [[keyVariable, input.key]], 'codex'),
    ],
    links: (input) => [
      ccSwitch('codex', {
        endpoint: `${input.origin}/v1`,
        apiKey: input.key,
        apiFormat: 'openai_responses',
        model: input.modelID,
      }),
    ],
  },
  {
    id: 'opencode',
    name: 'OpenCode',
    icon: stripSvgTitle(openCodeIcon),
    group: 'agent',
    protocols: everyProtocol,
    summary: 'access.client.opencode',
    homepage: 'https://opencode.ai',
    steps: (input) => {
      const modelEntries =
        input.models.length > 0
          ? input.models.map((model) => [
              model.id,
              {
                name: model.name,
                limit: { context: limits(model).context, output: limits(model).output },
              },
            ])
          : [
              [
                input.modelID,
                {
                  name: input.modelID,
                  limit: { context: limits(undefined).context, output: limits(undefined).output },
                },
              ],
            ]
      return [
        {
          kind: 'code',
          text: 'access.step.configFile',
          file: homeFile(input.shell, '.config/opencode/opencode.json'),
          language: 'json',
          code: json({
            $schema: 'https://opencode.ai/config.json',
            provider: {
              [providerID]: {
                npm: openCodePackages[input.protocol],
                name: 'AIStudio2API',
                options: { baseURL: openCodeURL(input), apiKey: input.key },
                models: Object.fromEntries(modelEntries),
              },
            },
            model: `${providerID}/${input.modelID}`,
          }),
        },
      ]
    },
    links: (input) => [
      ccSwitch('opencode', {
        endpoint: openCodeURL(input),
        apiKey: input.key,
        apiFormat: ccFormats[input.protocol],
        model: input.modelID,
      }),
    ],
  },
  {
    id: 'openclaw',
    name: 'OpenClaw',
    icon: stripSvgTitle(openClawIcon),
    group: 'agent',
    protocols: everyProtocol,
    summary: 'access.client.openclaw',
    homepage: 'https://github.com/openclaw/openclaw',
    steps: (input) => [
      {
        kind: 'code',
        text: 'access.step.configFile',
        file: homeFile(input.shell, '.openclaw/openclaw.json'),
        language: 'json',
        code: json({
          agents: { defaults: { model: { primary: `${providerID}/${input.modelID}` } } },
          models: {
            providers: {
              [providerID]: {
                baseUrl: protocolURL(input),
                apiKey: input.key,
                api: providerApis[input.protocol],
                models: [
                  {
                    id: input.modelID,
                    name: input.model?.name ?? input.modelID,
                    reasoning: true,
                    contextWindow: limits(input.model).context,
                    maxTokens: limits(input.model).output,
                  },
                ],
              },
            },
          },
        }),
      },
    ],
    links: (input) => [
      ccSwitch('openclaw', {
        endpoint: protocolURL(input),
        apiKey: input.key,
        apiFormat: ccFormats[input.protocol],
        model: input.modelID,
      }),
    ],
  },
  {
    id: 'magpie',
    name: 'Magpie',
    icon: stripSvgTitle(magpieIcon),
    group: 'agent',
    protocols: everyProtocol,
    importsAll: true,
    summary: 'access.client.magpie',
    homepage: 'https://usemagpie.ai',
    noModel: true,
    steps: (input) => [
      {
        kind: 'code',
        text: 'access.step.magpieImport',
        file: input.t('access.shell'),
        language: 'bash',
        code: `magpie import -y "${magpieLink(input)}"`,
      },
      {
        kind: 'fields',
        text: 'access.step.magpieManual',
        fields: [
          { label: input.t('access.field.magpieName'), value: 'AIStudio2API' },
          { label: input.t('access.field.magpieOpenAI'), value: `${input.origin}/v1` },
          { label: 'OpenAI Responses', value: `${input.origin}/v1` },
          { label: input.t('access.field.magpieAnthropic'), value: input.origin },
          { label: input.t('access.field.magpieGemini'), value: `${input.origin}/v1beta` },
          { label: input.t('access.field.magpieKey'), value: input.key },
        ],
        alternative: true,
      },
    ],
    links: (input) => [{ label: 'access.importMagpie', href: magpieLink(input) }],
  },
  {
    id: 'pi',
    name: 'pi',
    icon: stripSvgTitle(piIcon),
    group: 'agent',
    protocols: everyProtocol,
    summary: 'access.client.pi',
    homepage: 'https://github.com/earendil-works/pi',
    shell: true,
    steps: (input) => [
      {
        kind: 'code',
        text: 'access.step.configFile',
        file: homeFile(input.shell, '.pi/agent/models.json'),
        language: 'json',
        code: json({
          providers: {
            [providerID]: {
              baseUrl: protocolURL(input),
              api: providerApis[input.protocol],
              apiKey: `$${keyVariable}`,
              models: [
                {
                  id: input.modelID,
                  name: input.model?.name ?? input.modelID,
                  reasoning: true,
                  input: ['text', 'image'],
                  contextWindow: limits(input.model).context,
                  maxTokens: limits(input.model).output,
                },
              ],
            },
          },
        }),
      },
      envStep(
        input,
        'access.step.keyRun',
        [[keyVariable, input.key]],
        `pi --provider ${providerID} --model ${input.modelID}`,
      ),
    ],
    links: (input) => [
      ccSwitch('pi', {
        endpoint: protocolURL(input),
        apiKey: input.key,
        apiFormat: ccFormats[input.protocol],
        model: input.modelID,
      }),
    ],
  },
  {
    id: 'omp',
    name: 'omp',
    icon: stripSvgTitle(ompIcon),
    group: 'agent',
    protocols: everyProtocol,
    summary: 'access.client.omp',
    homepage: 'https://github.com/can1357/oh-my-pi',
    shell: true,
    steps: (input) => [
      {
        kind: 'code',
        text: 'access.step.configFile',
        file: homeFile(input.shell, '.omp/agent/models.yml'),
        language: 'yaml',
        code: [
          'providers:',
          `  ${providerID}:`,
          `    baseUrl: ${protocolURL(input)}`,
          `    api: ${providerApis[input.protocol]}`,
          `    apiKey: ${keyVariable}`,
          '    models:',
          `      - id: ${input.modelID}`,
          ...(input.protocol === 'gemini'
            ? []
            : [
                `  ${providerID}-gemini:`,
                `    baseUrl: ${input.origin}/v1beta`,
                '    api: google-generative-ai',
                `    apiKey: ${keyVariable}`,
                '    models:',
                `      - id: ${input.modelID}`,
              ]),
        ].join('\n'),
      },
      {
        kind: 'code',
        text: 'access.step.ompSearch',
        file: homeFile(input.shell, '.omp/agent/config.yml'),
        language: 'yaml',
        code: [
          'modelRoles:',
          `  web: ${providerID}${input.protocol === 'gemini' ? '' : '-gemini'}/${input.modelID}`,
        ].join('\n'),
      },
      envStep(
        input,
        'access.step.keyRun',
        [[keyVariable, input.key]],
        `omp --provider ${providerID} --model ${input.modelID}`,
      ),
    ],
    links: (input) => [
      ccSwitch('omp', {
        endpoint: protocolURL(input),
        apiKey: input.key,
        apiFormat: ccFormats[input.protocol],
        model: input.modelID,
      }),
    ],
  },
  {
    id: 'dsh',
    name: 'dsh',
    icon: stripSvgTitle(deepSeekIcon),
    group: 'agent',
    protocols: everyProtocol,
    summary: 'access.client.dsh',
    homepage: 'https://github.com/deepseek-ai/deepseek-harness',
    shell: true,
    steps: (input) => [
      {
        kind: 'code',
        text: 'access.step.patchFile',
        file: homeFile(input.shell, '.dsh/cordis.patch.yml'),
        language: 'yaml',
        code: [
          '- id: llm-pi-ai',
          '  config:',
          '    providers:',
          `      ${providerID}:`,
          `        api: ${providerApis[input.protocol]}`,
          `        baseURL: ${protocolURL(input)}`,
          `        apiKeyEnv: ${keyVariable}`,
          '        models:',
          `          - id: ${input.modelID}`,
          `            contextWindow: ${limits(input.model).context}`,
          '- id: agent-default-model',
          '  config:',
          `    provider: ${providerID}`,
          `    model: ${input.modelID}`,
        ].join('\n'),
      },
      envStep(input, 'access.step.keyRun', [[keyVariable, input.key]], 'dsh web'),
    ],
    links: (input) =>
      input.protocol === 'gemini'
        ? []
        : [
            ccSwitch('dsh', {
              endpoint: protocolURL(input),
              apiKey: input.key,
              apiFormat: ccFormats[input.protocol],
              model: input.modelID,
            }),
          ],
  },
  {
    id: 'agy',
    name: 'Antigravity CLI',
    icon: stripSvgTitle(antigravityIcon),
    group: 'agent',
    protocols: ['gemini'],
    summary: 'access.client.agy',
    homepage: 'https://github.com/google-antigravity/antigravity-cli',
    noModel: true,
    shell: true,
    steps: (input) => [
      {
        kind: 'code',
        text: 'access.step.configFile',
        file: homeFile(input.shell, '.gemini/antigravity-cli/settings.json'),
        language: 'json',
        code: json({ modelProvider: 'gemini' }),
      },
      envStep(
        input,
        'access.step.envRun',
        [
          ['GEMINI_API_KEY', input.key],
          ['GOOGLE_GEMINI_BASE_URL', input.origin],
        ],
        'agy',
      ),
    ],
    links: (input) => [
      ccSwitch('agy', {
        endpoint: input.origin,
        apiKey: input.key,
        apiFormat: 'gemini_native',
      }),
    ],
  },
  {
    id: 'cherry-studio',
    name: 'Cherry Studio',
    icon: stripSvgTitle(cherryIcon),
    group: 'chat',
    protocols: ['chat', 'responses', 'gemini', 'anthropic'],
    summary: 'access.client.cherry',
    homepage: 'https://cherryai.com',
    noModel: true,
    steps: (input) => [
      {
        kind: 'fields',
        text: 'access.step.cherry',
        fields: [
          { label: input.t('access.field.cherryName'), value: 'AIStudio2API' },
          {
            label: input.t('access.field.cherryEndpoint'),
            value: input.t(cherryTypes[input.protocol].endpoint),
            choice: true,
          },
          { label: input.t('access.field.cherryKey'), value: input.key },
          {
            label: input.t(
              input.protocol === 'anthropic'
                ? 'access.field.cherryAnthropicHost'
                : 'access.field.cherryHost',
            ),
            value: cherryHost(input),
          },
        ],
      },
    ],
    links: (input) => [
      {
        label: 'access.importCherry',
        href: `cherrystudio://providers/api-keys?v=1&data=${encodeURIComponent(
          base64(
            JSON.stringify({
              id: providerID,
              baseUrl: cherryHost(input),
              apiKey: input.key,
              name: 'AIStudio2API',
              type: cherryTypes[input.protocol].id,
            }),
          ),
        )}`,
      },
    ],
  },
  {
    id: 'sillytavern',
    name: 'SillyTavern',
    icon: stripSvgTitle(sillyTavernIcon),
    group: 'chat',
    protocols: ['gemini', 'chat'],
    summary: 'access.client.sillytavern',
    homepage: 'https://github.com/SillyTavern/SillyTavern',
    docker: true,
    steps: (input) =>
      input.protocol === 'gemini'
        ? [
            {
              kind: 'fields',
              text: 'access.step.sillytavernGemini',
              fields: [
                { label: 'API', value: input.t('access.field.stChat'), choice: true },
                {
                  label: input.t('access.field.stSource'),
                  value: 'Google AI Studio',
                  choice: true,
                },
                { label: input.t('access.field.stUrl'), value: input.origin },
                { label: input.t('access.field.stPassword'), value: input.key },
              ],
            },
            {
              kind: 'fields',
              text: 'access.step.sillytavernModel',
              fields: [{ label: input.t('access.field.stModel'), value: input.modelID }],
            },
          ]
        : [
            {
              kind: 'fields',
              text: 'access.step.sillytavern',
              fields: [
                { label: 'API', value: input.t('access.field.stChat'), choice: true },
                {
                  label: input.t('access.field.stSource'),
                  value: input.t('access.field.stCustom'),
                  choice: true,
                },
                { label: input.t('access.field.stCustomUrl'), value: `${input.origin}/v1` },
                { label: input.t('access.field.stCustomKey'), value: input.key },
                { label: input.t('access.field.stCustomModel'), value: input.modelID },
              ],
            },
          ],
  },
  {
    id: 'open-webui',
    name: 'Open WebUI',
    icon: stripSvgTitle(openWebuiIcon),
    group: 'chat',
    protocols: ['chat', 'responses'],
    summary: 'access.client.openWebui',
    homepage: 'https://github.com/open-webui/open-webui',
    noModel: true,
    docker: true,
    steps: (input) => [
      {
        kind: 'fields',
        text: 'access.step.openWebui',
        fields: [
          { label: 'URL', value: `${input.origin}/v1` },
          { label: input.t('access.field.webuiKey'), value: input.key },
          ...(input.protocol === 'responses'
            ? [
                {
                  label: input.t('access.field.webuiApiType'),
                  value: input.t('access.field.webuiResponses'),
                  choice: true,
                },
              ]
            : []),
        ],
      },
      ...(input.protocol === 'chat'
        ? [
            {
              kind: 'code' as const,
              text: 'access.step.dockerEnv' as const,
              file: 'Docker',
              language: 'bash' as const,
              code: [`OPENAI_API_BASE_URL=${input.origin}/v1`, `OPENAI_API_KEY=${input.key}`].join(
                '\n',
              ),
              alternative: true,
            },
          ]
        : []),
    ],
  },
  {
    id: 'lobechat',
    name: 'LobeHub',
    icon: stripSvgTitle(lobeHubIcon),
    group: 'chat',
    protocols: ['gemini', 'chat', 'responses', 'anthropic'],
    summary: 'access.client.lobechat',
    homepage: 'https://github.com/lobehub/lobehub',
    noModel: true,
    docker: true,
    steps: (input) => {
      const provider = lobeProviders[input.protocol]
      const url =
        input.protocol === 'chat' || input.protocol === 'responses'
          ? `${input.origin}/v1`
          : input.origin
      return [
        {
          kind: 'fields',
          text: 'access.step.lobechat',
          fields: [
            { label: input.t('access.field.lobeProvider'), value: provider.name, choice: true },
            { label: input.t('access.field.lobeKey'), value: input.key },
            { label: input.t('access.field.lobeUrl'), value: url },
            ...(input.protocol === 'responses'
              ? [
                  {
                    label: input.t('access.field.lobeResponses'),
                    value: input.t('access.field.lobeOn'),
                    choice: true,
                  },
                ]
              : []),
          ],
        },
        ...(input.protocol === 'responses'
          ? []
          : [
              {
                kind: 'code' as const,
                text: 'access.step.dockerEnv' as const,
                file: 'Docker',
                language: 'bash' as const,
                code: [
                  `${provider.prefix}_API_KEY=${input.key}`,
                  `${provider.prefix}_PROXY_URL=${url}`,
                ].join('\n'),
                alternative: true,
              },
            ]),
      ]
    },
  },
  {
    id: 'new-api',
    name: 'New API',
    icon: stripSvgTitle(newApiIcon),
    group: 'gateway',
    protocols: everyProtocol,
    summary: 'access.client.newApi',
    homepage: 'https://github.com/QuantumNous/new-api',
    noModel: true,
    docker: true,
    steps: (input) => {
      const models =
        input.protocol === 'gemini'
          ? gatewayModels(input.catalog)
          : input.models.map((model) => model.id)
      const modelsLabel = input.t('access.field.newapiModels')
      return [
        {
          kind: 'fields',
          text: 'access.step.newApi',
          fields: [
            {
              label: input.t('access.field.newapiProvider'),
              value: newApiChannels[input.protocol],
              choice: true,
            },
            { label: input.t('access.field.newapiUrl'), value: input.origin },
            { label: input.t('access.field.newapiKey'), value: input.key },
            {
              label: models.length > 0 ? `${modelsLabel} (${models.length})` : modelsLabel,
              value: models.join(','),
            },
          ],
        },
      ]
    },
  },
]
