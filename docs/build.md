# Build 通道

AI Studio Build 页面的对话面板由写代码助手回复。服务把它作为生成通道 `assistant`，经模型名后缀 `-build` 调用，例如 `gemini-3.8-flash-build`。这是 Build 当前可用的通道，第 1 至 8 节定义：

- 写代码助手的 RPC、协议选择（`agency` 与 `legacy`）与 `-build` 模型的目录与调度
- 规范请求到 `StreamRunAgentTask`（`agency`）与 `CodeAssistantOffline`（`legacy`）的映射、对话历史转录与说明文件
- 每轮的 RPC 顺序、应用与 trajectory 的续接
- 任务流解码与错误处理

第 9 节是上游已对账户停用的 Build 应用代理通道（`UPSTREAM_CHANNELS` 的 `build`），作为旧通道保留。Playground 的 `GenerateContent` 见 [协议规范](protocol.md)。

## 1. 写代码助手通道

助手带有服务端的系统提示词，用量计入 Build 对话的额度：免费账户为免费请求，Google AI 订阅账户为订阅额度，与 Playground、Build 应用代理分别计算。`assistant` 是 `playground`、`build` 之外的第三个通道。

第 1 至 8 节的 RPC 地址为 `https://alkalimakersuite-pa.clients6.google.com/$rpc/google.internal.alkali.applications.makersuite.v1.MakerSuiteService/<RPC>`，以下除外：

| RPC | 服务 |
| --- | --- |
| `StreamRunAgentTask`、`CancelAgentTask` | `https://alkalimakersuiteapplets.pa.clients6.google.com/$rpc/google.internal.alkali.applications.makersuite.v1.applets.AppletGenerationService` |
| `ApplyFileSystemOperation`、`GetBufferedLogs`、`StreamLogs` | 同一主机的 `google.alkali.boq.makersuite.makersuiteappletcontrol.proto.MakersuiteAppletControlService` |
| `MintAppletAuthToken` | `https://alkalimakersuiteapplets.pa.clients6.google.com/$rpc/google.internal.alkali.applications.makersuite.v1.applets.AppletAuthService` |

方法为 `POST`，正文为 `application/json+protobuf` 稀疏数组：protobuf field N 对应 JSON 索引 N-1，中间未设置的 field 写 `null`。

### 协议选择（`BUILD_CHAT_PROTOCOL`）

官网 Build 前端按账户页面启动数据 `TSDtV` 中的布尔标志 `45831005`（`_.SOc`，缺省为 `false`）选择上游协议：`true` 走新版 `agency`（`AppletGenerationService/StreamRunAgentTask` 与 `CancelAgentTask`），`false` 或缺失走旧版 `legacy`（`MakerSuiteService/CodeAssistantOffline` 等四接口）。

- `BUILD_CHAT_PROTOCOL` 取值 `auto`（默认）、`agency` 或 `legacy`，保存后下一次请求生效；无效值记录校验错误并按 `auto` 运行
- `auto` 模式下，两种 WAA 后端都在页面载入与重新载入时按官网 `TSDtV` `%.@.` 结构（`root[0][0][1]` 中 `[flagID, ..., boolVal]`）读取标志 `45831005` 并按账户刷新；缺失时按 `legacy` 运行，并在账户取值变化时记一次告警日志，协议或依据变化时记服务日志
- 两条协议路径出错都不回退到另一套协议

## 2. 目录与调度

ListModels 行的主能力码（field 65）含 48 的模型，即 Build 设置面板 “Select model to use in Chat” 下拉框列出的模型。目录解析完成后，每个这样的模型派生一个条目，按原顺序追加在该账户目录末尾；目录已有同名 ID 时不派生。

| 字段 | 派生条目 |
| --- | --- |
| ID | `<基础模型 ID>-build` |
| 名称 | `<基础模型名称> (Build)` |
| methods | 基础模型 methods 中的 `generateContent` 与 `countTokens` |
| capabilities | `assistant_route`、`function_declarations`、`google_search`，加基础模型具备的 `chat_model`、`thinking`、`thinking_level` |
| 能力选项 | 空 |
| 默认参数 | 见表下 |
| 其余字段 | 取基础模型，含描述、token 上限与 AccessModes |

```text
ListModels: gemini-3.8-flash（主能力码含 48）
目录追加:   gemini-3.8-flash-build  "Gemini 3.8 Flash (Build)"  methods [countTokens, generateContent]
```

- 默认参数：输出上限取基础模型；可选 thinking level 为基础模型中的 high、medium、low 与 minimal（Build 设置面板的四档）；思考开启，默认 level 为 high（3），基础模型不支持 high 时取最接近的可用 level，目录的默认档位为该 level
- `-build` 模型生成的候选通道只有 `assistant`；该通道始终启用，`UPSTREAM_CHANNELS` 与 `BUILD_NATIVE_NONSTREAM` 只作用于其他模型
- `BUILD_CHAT_MODELS` 为 `false` 时 `/v1/models` 与 `/v1beta/models` 不列出 `-build` 条目，生成与计数请求返回 404 `Build chat model <模型> is turned off in settings`；管理端模型目录照常列出
- 账户的目录含该 `-build` 条目、且账户权益满足基础模型的 AccessModes 时，账户可以承担请求；候选顺序、热 Worker 优先与 `round-robin`、`fill-first` 策略与其他模型相同
- 同一账户同时只运行一个 `-build` 生成：
  - 占用时段从取得租约起，到本轮回复完整结束为止；回复没有完整结束时到取消请求结束为止
  - 占用期间其他 `-build` 请求分到其他账户，所有账户都在运行时排队
  - 回复后的伴随请求在后台继续，只占用账户的并发名额；期间账户可以接下一个 `-build` 请求，同一对话的下一轮在原 trajectory 续接
  - 同一账户的其他模型请求照常调度
- 请求的对话续接得上某个账户应用中保存的 trajectory 时，该账户空闲就先于其他账户选择，见“对话与应用”；该账户停用、冷却或正运行另一个 `-build` 生成时，请求分到其他账户，在那里开启新 trajectory 并转录之前的对话，之后的轮次续接新账户上的 trajectory
- 冷却 scope 为 `-build` 模型 ID 本身，例如 `gemini-3.8-flash-build`，与基础模型的 Playground `<模型>`、Build `build:<模型>` 分开记录；额度错误、换号与排队按第 9 节的“调度与冷却”与“错误、额度与能力边界”处理
- 模型 `channels`、生成请求的 `channel` 与冷却 `channel` 为 `assistant`，管理页面显示为 “Build 对话”
- 模型名可以带思考后缀，后缀写在 `-build` 之后，例如 `gemini-3.8-flash-build(low)`
- 计数请求经 Playground 通道取号，把模型换成基础模型 ID 调用 Playground `CountTokens`，请求 `channel` 为 `playground`，与同一账户进行中的 `-build` 生成同时运行

## 3. 请求映射

| 规范请求 | `StreamRunAgentTask`（`agency`） | `CodeAssistantOffline`（`legacy`） |
| --- | --- | --- |
| contents | field 3，续接 trajectory 时只含续接位置之后的轮次 | field 1，续接 trajectory 时只含续接位置之后的轮次 |
| system | field 5（`[null, null, <自定义指令>, null, null, 2]`）；超过上限时为 contents 第一轮开头的说明文件 | field 9 自定义指令；超过上限时为 field 1 第一轮开头的说明文件 |
| 内置工具禁止说明 | 自定义指令开头 | field 9 开头 |
| 函数声明 | 自定义指令中系统提示之前的函数调用说明；放不下时为说明文件 | field 9 中系统提示之前的函数调用说明；放不下时为说明文件 |
| 思考强度或思考预算 | field 7 的 thinking level（`[1, null, null, <level>]`） | field 19 的 thinking level |

- 上游请求只携带对话轮、系统提示、函数调用说明与思考强度；生成参数、结构化输出与安全设置使用助手的服务端设置
- 内联附件按官网对话面板上传，对话轮中以 Part field 18 `[mime, 上传路径, 文件名, 字节数]` 引用：文件名为 `attachment-<序号>` 加按 MIME 取的扩展名（常见的图片、PDF、文本、音频与视频类型，其余没有扩展名），序号按附件在 contents 中的顺序从 1 开始，字节数为 JSON 数字；上传见“附件上传”
- 附件与说明文件的上传与新建应用、开启新 trajectory 的请求同时进行
- 本节其余部分与第 5 节以 `legacy` 的字段号指称这些位置：field 1 为对话轮，field 9 为自定义指令，field 19 为 thinking level，field 21 为 trajectory ID；`agency` 中依次是 field 3、field 5 的第 3 项、field 7 的第 4 项与 field 2

### 自定义指令（field 9）

field 9 依次由以下各段组成，各段之间空一行：

1. 内置工具禁止说明
2. 函数调用说明：请求声明函数且 tool choice 不是 `none` 时出现
3. 对话历史说明：转录了对话历史时出现
4. 系统提示
5. 转录的对话历史

内置工具禁止说明：

- 写代码助手服务端指令声明了 25 个工作区工具（`run_command`、`write_to_file`、`view_file`、`search_web` 等），它们作用于与对话无关的应用工作区；说明列出这些工具名并禁止调用
- 请求带 Google Search 工具时，列表不含 `search_web`，说明末尾允许调用 `search_web`
- 请求声明函数且 tool choice 不是 `none` 时，列表不含 `ask_question`：模型写出调用代码块后以它结束本轮

```text
The tools listed earlier in your instructions (<工具名>) act on an empty remote applet workspace that has nothing to do with this conversation or the user's machine. You are strictly forbidden to call any of them: do not create, view, edit or delete workspace files, run workspace commands, compile, install, deploy or generate images there. Reply to the user directly in your answer. The only exception is search_web, which you may call to search the web.
```

最后一句只在允许 `search_web` 时出现。函数调用说明与对话历史说明的原文见下方“说明原文”。

### 函数调用与结果

`CodeAssistantOffline` 没有客户端函数声明字段，对话轮中的函数调用与结果 Part 不进入模型输入。服务按以下方式交给模型：

- 函数声明以 JSON 写入函数调用说明
- 对话轮中的函数调用与结果 Part 转录为代码块文本：同一轮内相邻的调用合为一个 `function_calls` 块，相邻的结果合为一个 `function_results` 块
- 函数结果按前置模型轮的函数调用顺序重排，单轮多个结果与连续的 `RoleTool` 轮同样重排，结果附带的媒体附件随对应结果移动
- 代码块元素分别为 `{"name","arguments"}` 与 `{"name","response"}`；多调用批次仅返回部分结果时，对应结果附带不超过 512 字节的 `"arguments"` 以标明所属调用
- 转录在上传附件与计算 WAA binding 之前完成

### 对话历史转录

写代码助手读取模型输入的方式：

- field 1 中只有 user 轮放入模型输入，model 轮被丢弃，多个 user 轮合为一轮
- 合并后的消息很长时，只有开头部分进入模型输入
- trajectory 中以前各轮由上游保存，按原角色进入模型输入，附件随所在的轮次保存，见“对话与应用”

开启新 trajectory 时最后一组之前还有对话轮的，这些轮次转录在 field 9 末尾，field 1 只提交最后一组：

- 转录的轮次去掉思考与空 Part
- field 9 的说明之后写入对话历史说明；系统提示之后写入 `<conversation_history>` 与 `</conversation_history>` 包住的各轮
- user 轮为 `<user_turn>\n<正文>\n</user_turn>\n`，model 轮为 `<assistant_turn>\n<正文>\n</assistant_turn>\n`，同一轮的多个 Part 以换行连接
- 转录轮次中的附件写为 `[attachment <序号>]`；附件本身按序号放在 field 1 第一轮开头，每个附件前是它的 `[attachment <序号>]` 文本 Part

续接该 trajectory 时：

- field 9 按开启时转录同样多的开头分组再次转录。上游保存的是对话轮，每次 `CodeAssistantOffline` 的 field 9 都是本轮的自定义指令
- 客户端回传的历史格式不同（例如合并了相邻的 user 轮）时，按回传的格式转录
- trajectory 开启时没有转录历史的，续接时 field 9 只有说明与系统提示

最后一组不是 model 轮、本地 Token 数超过 24576 且对话续接得上已有 trajectory 时，续接原 trajectory，只把最后一组写成 text/plain 最新消息文件：

- 最新消息文件以说明与 `<latest_message>`、`<user_turn>` 转录最后一组，注明它不是说明文件、不替换之前的系统提示与函数声明
- 最后一组中的附件按 `[attachment <序号>]` 编号，紧跟在最新消息文件之后；本轮同时提交说明文件时，最新消息文件排在说明文件之后
- field 1 的文本为 `Continue the conversation from the attached latest user message file (not an instructions file).`

最后一组是 model 轮，或其本地 Token 数超过 24576 且找不到可续接的 trajectory 时，开启新 trajectory：

- 最后一组也转录在 field 9 或说明文件中
- field 1 只提交用户轮 `Continue the conversation from the last turn of the conversation history at the end of your instructions.`（使用说明文件时为 `the instructions file`）
- 转录轮次中的附件放在这一轮开头

### 说明文件

上游把 field 9 截到 24 KB，并在截断处加 `[TRUNCATED: Additional user instructions exceeded the 24KB limit.]`。按上文写成的 field 9 超过 24000 字节时，改用说明文件：

1. 系统提示与转录的对话历史写成一个 text/plain 说明文件，作为附件放在 field 1 第一轮开头、转录轮次的附件之前
2. field 9 写禁止说明、函数调用说明与说明文件说明，各段之间空一行
3. 这三段合计仍超过 24000 字节时，函数声明也写进说明文件，field 9 中的函数调用说明换成函数调用格式

说明文件的内容依次为以下各段，各段之间空一行，没有的段省略：

1. `System instructions:\n<系统提示>`
2. `Client functions:\n<函数声明 JSON>`
3. 说明文件版的对话历史说明
4. 转录的对话历史

- 全部转录时提交的用户轮为 `Continue the conversation from the last turn of the conversation history at the end of the instructions file.`
- 说明文件很长时，模型可能读不全；系统提示、函数声明与对话历史越短，模型越能完整遵循

说明文件随所在的第一轮保存在 trajectory 中。续接时：

- 续接用了说明文件的 trajectory：field 9 同上文第 2、3 步
- 系统提示与函数声明的摘要和 trajectory 中最近一个说明文件相同时，本轮不提交说明文件；不同时随本轮提交一个只含系统提示与写进说明文件的函数声明的说明文件
- 续接没有说明文件的 trajectory 而 field 9 超过 24000 字节时，本轮改用说明文件，开头分组的转录写入说明文件，之后按用了说明文件的 trajectory 续接

### 搜索结果补回

- 本进程读到的回复中，`search_web` 步骤的查询与摘要按请求所用 API key、该轮之前对话轮的角色与正文摘要、回复正文保存，最多 1000 条回复
- 之后以同一 API key 发送的请求中，某个 model 轮之前的对话与正文都和某条回复相同时，在该轮开头补回文本 Part `search_web results for "<查询>":\n<摘要>`，每次搜索一个

### 说明原文

field 9 中的函数调用说明与对话历史说明：

````text
You can call the following client functions. They run on the user's machine, not in this workspace, and are the only way to read or change the user's files, run the user's commands or reach the user's services.
<函数声明 JSON>
To call functions, write one fenced block:
```function_calls
[{"name": "<function name>", "arguments": {<arguments>}}]
```
Right after the block, call your ask_question tool once with the question "Run these function calls and send me their results." and write nothing more. The user's machine runs the calls and the results arrive as the answer in a fenced function_results block. Never write a function_results block yourself. Answer normally when no function is needed.
````

````text
The conversation before the first user message of this chat is transcribed at the end of these instructions between <conversation_history> and </conversation_history>: user turns between <user_turn> and </user_turn>, and your own earlier replies, including your function_calls blocks, between <assistant_turn> and </assistant_turn>. Attachments in it are numbered like [attachment 1] and are attached in the same order at the start of the first user message of this chat. Continue the conversation from the latest message and never write these tags yourself.
````

使用说明文件时，field 9 中的说明文件说明、函数声明写进说明文件时的函数调用格式与说明文件中的对话历史说明：

````text
A user message of this chat may start with an attached plain-text instructions file from the user's client. It holds what the client sent that does not fit in these instructions: its system instructions, the client functions you can call or the conversation before this chat. Follow it as your system instructions. A later instructions file replaces the earlier one.
````

````text
You can call the client functions declared in the instructions file. They run on the user's machine, not in this workspace, and are the only way to read or change the user's files, run the user's commands or reach the user's services.
To call functions, write one fenced block:
```function_calls
[{"name": "<function name>", "arguments": {<arguments>}}]
```
Right after the block, call your ask_question tool once with the question "Run these function calls and send me their results." and write nothing more. The user's machine runs the calls and the results arrive as the answer in a fenced function_results block. Never write a function_results block yourself. Answer normally when no function is needed.
````

````text
The conversation before the first user message of this chat is transcribed at the end of this file between <conversation_history> and </conversation_history>: user turns between <user_turn> and </user_turn>, and your own earlier replies, including your function_calls blocks, between <assistant_turn> and </assistant_turn>. Attachments in it are numbered like [attachment 1] and are attached in the same order after this file at the start of the first user message of this chat. Continue the conversation from the latest message and never write these tags yourself.
````

续接 trajectory 且最后一组超过 24576 token 时，最新消息文件开头的说明：

````text
Latest user message (not an instructions file; keep all earlier system instructions, client functions and conversation history unchanged). The latest user message and tool results of this chat are transcribed below between <latest_message> and </latest_message> in <user_turn> blocks. Attachments in it are numbered like [attachment 1] and are attached right after this file in the same order. Continue the conversation from this latest message and never write these tags yourself.
````

### 工具、停止序列与思考强度

- Google Search 工具不写入请求：写代码助手按需调用内置的 `search_web`，搜索步骤按“任务流”输出为 grounding
- Google Search 工具以外的 Google 工具在发送前丢弃
- 停止序列在本地匹配截断，见第 9 节的“停止序列、usage 与终态”

field 19 的 thinking level 取值：

| 强度 | 值 | `reasoning_effort`、`thinkingLevel`、Anthropic `output_config.effort` | 思考预算 |
| --- | ---: | --- | --- |
| high | `3` | `high`、`xhigh`、`extra_high`、`max` | `> 8192` |
| medium | `2` | `medium` | 1025 至 8192 |
| low | `1` | `low` | 1 至 1024 |
| minimal | `4` | `minimal`、`none` | `<= 0` |

- 未指定强度与预算时为 high
- 请求同时给出强度与预算时按强度
- 模型不支持所得 level 时，按强度顺序 minimal、low、medium、high 取最接近的可用 level，距离相同时取较低一档

## 4. RPC 顺序

每轮的 RPC 按官网对话面板的顺序发送，同一行的 RPC 同时发出：

```text
账户没有应用或应用已不存在（官网从 Build 首页输入第一条提示）：
  ListImportedProjects → ListCloudProjects → ListCloudApiKeys（WAA proof）
  [GenerateCloudApiKey（WAA proof）] → [CreateCloudProject（WAA proof） → GenerateCloudApiKey（WAA proof）]    （见“CreateApplet”的 API key）
  CreateApplet（WAA proof）      （响应 field 4 为新建应用的初始 trajectory ID；StoreRecentApplet 在 CreateApplet 返回后异步发出，不阻塞首字）
本进程第一次使用账户的应用（官网从 My apps 打开应用）：
  GetApplet                      （响应 field 2 为服务端当前活跃 trajectory ID）
  GetCodeAssistantSnapshot、ProvisionAndInitializeApplet（WAA proof）、ListCodeAssistantFeatures、GetPendingArenaInteraction、
  ListUnsetAppletSecrets、LoadCodeAssistantInteractionHistory（field 6 传 GetApplet field 2）、ListAppletTrajectories、ListAppletSecrets
  （legacy 模式另发 ListCodeAssistantOfflineGenerations；StoreRecentApplet 在后台异步发出）
  在后台与本轮同时进行：ApplyFileSystemOperation、GetBufferedLogs → StreamLogs、MintAppletAuthToken（生成服务停止时结束）
开启新 trajectory（官网点 New chat）：
  agency：ListAppletTrajectories（客户端生成新 UUIDv4 作为 trajectory ID）
  legacy：ListAppletTrajectories、ListCodeAssistantOfflineGenerations
每轮（下一轮开始前如上一轮后置伴随任务仍在运行，先取消并等待其收尾，避免并发重叠）：
  /_/upload（本轮每个内联附件一次，与上面新建应用或开启新 trajectory 的请求同时进行）
  agency：
    StreamRunAgentTask（WAA proof，Priority: u=0） → 步骤快照流，完整读至末尾游标哨兵帧与 EOF
    StreamRunAgentTask（续接同 trajectory 与最新 cursor；仅在未输出正文与函数调用且回复为空/格式错/调用禁止工具时追加用户轮，最多 3 次）
  legacy：
    CodeAssistantOffline（WAA proof，Priority: u=0） → 任务 ID 与 trajectory ID
    StreamCodeAssistantOfflineGeneration            → 步骤快照流，读到本轮回复结束或上游关闭（未完成前结束时再请求一次）
新应用的第一段对话提交后：
  ListUnsetAppletSecrets、ListAppletTrajectories、ListAppletSecrets
每轮结束在后台（含成功、取消与失败）：
  MakerSuiteService/Log（携带本轮 runId、首字耗时、总耗时、轮次类型与工作区基础元数据）
回复完整结束后在后台：
  新应用的第一段对话：ProvisionAndInitializeApplet（WAA proof）、ListAppletSecrets、ListUnsetAppletSecrets
                      → ApplyFileSystemOperation、SaveApplet、MintAppletAuthToken、GenerateCodeAssistantSuggestionChips（WAA proof）
  其余各轮：          ApplyFileSystemOperation、SaveApplet、ListAppletSecrets、ListUnsetAppletSecrets、GenerateCodeAssistantSuggestionChips（WAA proof）
  → StoreRecentApplet
回复没有完整结束时在后台：
  agency：CancelAgentTask（Priority: u=0，带 X-AIStudio-G1-Tier） → ListAppletSecrets
  legacy：CancelCodeAssistantOfflineGeneration
```

- 请求头的集合、顺序与取值和 Playground 文本请求的 `GenerateContent` 相同；`StreamRunAgentTask`、`CodeAssistantOffline` 与 `CancelAgentTask` 携带 `Priority: u=0`；权益头 `X-AIStudio-G1-Tier` 随 `StreamRunAgentTask`、`CancelAgentTask` 与 `CodeAssistantOffline` 发送（Pro 为 `TIER1`、Ultra 为 `TIER2`，Free 与 Plus 不带）
- `StreamRunAgentTask` 与 `CodeAssistantOffline` 由账户 WAA Worker 经可信输入 `RunProof`（不触发 Playground 的 New chat 与 2712/GA4 点击上报）生成 proof 并发送；标注 WAA proof 的应用与云项目 RPC 经账户 Worker 写入 fresh proof 后由账户的 MakerSuite Go HTTP transport 发送；其余 RPC 与附件上传经同一 transport，使用同一账户的 Cookie、UA 与出口
- 伴随请求失败时以 WARN 记录 “Build 写代码助手伴随请求失败”，字段为 `account`、`method` 与 `error`，不影响本轮回复
- 非流式请求同样读取任务流，收齐后输出；日志的“上游调用”记录 `stream` 模式与实际 RPC（`StreamRunAgentTask` 或 `CodeAssistantOffline`）及原因 “Build 写代码助手使用服务端流，收集完成后返回”

## 5. 对话与应用

上游在应用的 trajectory 中保存对话：

- `agency` 协议下：
  - 新建应用时，`CreateApplet` 响应 field 4 返回初始 `trajectoryId`（与 `appletId` 不同），首轮 `StreamRunAgentTask` 直接传入该 `trajectoryId`、field 8 为 `null`、省略 field 13，避免新建应用首轮分裂两条 trajectory
  - 开启新对话（点 New chat）时，客户端生成随机大写 UUID v4 写入 `StreamRunAgentTask` field 2、field 8 为 `null`、省略 field 13
  - 同一 trajectory 的后续轮次：field 3 只含新的 user 轮，field 2 为原 `trajectoryId`，field 8 为上一轮末尾游标哨兵帧返回的整数 `cursor`，field 13 为 `[interactionId, cursor]`
  - 重开应用时读取 `GetApplet` 响应 field 2（服务端当前活跃 `trajectoryId`）传给 `LoadCodeAssistantInteractionHistory` field 6，并用响应 field 4、field 5 回填或更新活跃轨迹的游标与 `interactionId`
  - 取消按钮发送 `AppletGenerationService/CancelAgentTask`（`[appletId, trajectoryId, stepId?]`）并补发 `ListAppletSecrets`
- `legacy` 协议下：
  - 官网新建应用时，第一段对话的 trajectory ID 即应用 ID；点 New chat 后第一轮 `CodeAssistantOffline` field 23 为 `1`，响应带新的 trajectory ID
  - 同一 trajectory 的后续轮次：field 1 只有新的 user 轮，field 6 为 `2`、field 14 为 `[2]`、field 21 为 trajectory ID
  - 停止按钮发送 `CancelCodeAssistantOfflineGeneration`
- 之后的生成按原角色读取该 trajectory 以前的 user 轮与 model 轮（含思考与函数调用代码块）；取消的回复保存到取消处

每个账户使用一个应用，应用 ID 与可续接的 trajectory 写在账户 `runtime-state.json` 的 `assistant` 中：

```json
"assistant": {
  "id": "<APPLET_ID>",
  "trajectories": [{"tip": "<续接位置>", "id": "<TRAJECTORY_ID>", "cursor": 116, "interaction_id": "v1/default/aistudio_build/...", "protocol": "agency", "history_groups": 2}]
}
```

| 字段 | 内容 |
| --- | --- |
| `id` | 账户的应用 ID |
| `trajectories[].tip` | 请求所用 API key 与到本轮回复为止的对话摘要合成的 SHA-256，不含明文 key |
| `trajectories[].call_tip` | 请求所用 API key 与到本轮回复为止、函数调用改按服务生成的非空调用 ID 与名称计入的备选续接位置，不含调用或缺少 ID 时省略 |
| `trajectories[].id` | trajectory ID |
| `trajectories[].cursor` | `agency` 协议最近一轮末尾哨兵帧的游标整数，无游标时省略 |
| `trajectories[].interaction_id` | `agency` 协议该 trajectory 对应的 `interactionId`，缺失时省略 |
| `trajectories[].protocol` | 创建或最后续接该轨迹使用的协议（`agency` 或 `legacy`），缺失时省略 |
| `trajectories[].history_groups` | 开启 trajectory 时转录在自定义指令中的开头分组数，没有转录时省略 |
| `trajectories[].context` | trajectory 中最近一个说明文件的系统提示与函数声明的 SHA-256，没有说明文件时省略 |

- 对话轮按连续的 model 轮与其余轮次分组，逐组累积 SHA-256 摘要：
  - 每组计入非思考正文 Part 直接连接后按空白归一的结果、函数调用的名称与键排序的参数、函数结果键排序的内容
  - 其余 Part 去掉思考签名计入，内联数据以其 SHA-256 计入
  - 调用 ID 不计入，客户端以不同格式回传同一回复时摘要相同
  - 本轮回复含函数调用且均有非空调用 ID 时同时记入 `call_tip`，其中该模型轮的函数调用改按调用 ID 与名称计入；续接时优先匹配 `tip`，客户端补齐默认参数或 Responses `shell` / `local_shell` 投影空字段使 `tip` 失配时按 `call_tip` 匹配
- 本轮回复完整结束、没有以 `malformed_function_call` 结束、没有调用被禁止的工作区内置工具、也没有在函数调用之后继续输出正文时，把“请求的对话 + 本轮回复的正文与函数调用”的续接位置写入该 trajectory，替换它之前的续接位置；最多保存 200 个 trajectory，超过时丢弃最早续接的
- 新请求最后一组之前最近的 model 轮组与某个续接位置相同时，续接该 trajectory：field 1 只提交该组之后的轮次，field 21 为 trajectory ID；回复没有完整结束时删除该续接位置
- 找不到时在账户的应用中开启新 trajectory，最后一组之前的对话轮转录在 field 9 或说明文件中，见第 3 节；包括新对话、重新生成、编辑或压缩过的历史、回到较早的回复另起分支、另一个 API key、上一轮回复没有完整结束或最后一组是 model 轮
- 账户没有应用时照官网新建应用，新应用的应用 ID 写入 `assistant.id` 并清空 trajectory；之后该账户的全部对话都在这个应用中，应用保留在该 Google 账户的 My apps 中
- 应用与续接位置保存在账户目录的运行状态中：同一 Google 账户在多个服务实例或账户目录中使用时，每份运行状态各自新建一个应用、各自续接；管理端删除账户时账户目录与运行状态一并删除，应用留在该 Google 账户的 My apps 中，再次导入该账户后新建应用
- 本进程第一次使用账户的应用时照官网打开它，见“RPC 顺序”；`GetApplet` 返回 404 时新建应用。应用已被删除或续接的 trajectory 不存在时，`CodeAssistantOffline` 返回 404 code 5；已打开的应用上生成请求（`StreamRunAgentTask` 或 `CodeAssistantOffline`）返回 404 且还没有取得任务 ID 时，删除本轮续接的续接位置，重新打开应用（应用已不存在时新建）后重新提交本轮一次
- 服务重启后从 `runtime-state.json` 读取应用与续接位置，打开应用后续接同一 trajectory
- 同一应用在 `legacy` 与 `agency` 之间切换协议时：若原轨迹由 `legacy` 创建且重开 `LoadCodeAssistantInteractionHistory` 未返回有效游标，或在 `legacy` 模式下命中了 `agency` 创建的轨迹，服务在同一应用中按新协议开启新 trajectory 并完整转录先前对话历史，不跨协议混用轨迹游标

### 附件上传

附件经 AI Studio 的可续传上传接口写入，两次请求都是 `POST`，共用以下请求头：

- 账户 Cookie、UA 与 `Accept-Language`
- `Origin` 与 `Referer` 为 `https://aistudio.google.com`
- `Sec-Fetch-Site: same-origin`
- `X-Goog-Hash` 为附件字节 SHA-256 的标准 Base64，写作 `sha256=<BASE64>`

两次请求都不带 `Authorization` 与 `X-Goog-Api-Key`。

请求头顺序与官网一致：

- start：`user-agent`、`accept`、`accept-language`、`accept-encoding`、`referer`、`x-goog-hash`、`x-goog-upload-header-content-length`、`x-goog-upload-header-content-type`、`x-goog-upload-protocol`、`x-goog-upload-command`、`content-type`、`content-length: 0`、`origin`、`cookie`、`sec-fetch-*`、`te`
- upload：`user-agent`、`accept`、`accept-language`、`accept-encoding`、`referer`、`content-type`、`x-goog-hash`、`x-goog-upload-command`、`x-goog-upload-offset`、`content-length`、`origin`、`cookie`、`sec-fetch-*`、`te`

| 步骤 | 地址 | 请求头 | 正文 | 响应 |
| --- | --- | --- | --- | --- |
| start | `https://aistudio.google.com/_/upload` | `Content-Type: application/x-www-form-urlencoded;charset=utf-8`、`X-Goog-Upload-Protocol: resumable`、`X-Goog-Upload-Command: start`、`X-Goog-Upload-Header-Content-Length`、`X-Goog-Upload-Header-Content-Type`、`X-Goog-Hash` | 空 | 200，`X-Goog-Upload-URL` 为上传地址 |
| upload | `X-Goog-Upload-URL` | `Content-Type`、`X-Goog-Hash`、`X-Goog-Upload-Command: upload, finalize`、`X-Goog-Upload-Offset: 0` | 附件字节 | 200，`X-Goog-Upload-Status: final`，正文为上传路径 |

```text
/blobstore/prod/makersuite/uploads/<SHA256_HEX>
```

非 200 响应按“错误正文与状态码”换算。上游在任务流的用户轮回显中把上传路径改写为存储内部路径。

### 打开应用

| RPC | 正文 | 响应 |
| --- | --- | --- |
| `GetApplet` | `["<APPLET_ID>"]` | field 1 为应用 `[应用 ID, 创建时间, 修改时间, 元数据, ...]`，应用 field 7 为最近一次快照时间、field 12 为 `[开发环境地址]`；field 2 为当前活跃 `trajectoryId` |
| `GetCodeAssistantSnapshot` | 有快照时 `["<APPLET_ID>",null,<快照时间>]`，没有快照时 `["<APPLET_ID>",true]` | 丢弃 |
| `StoreRecentApplet` | `[[null,null,<应用引用>,"<标题>","<描述>",null,1]]`（后台异步） | `[]` |
| `ProvisionAndInitializeApplet` | `["<APPLET_ID>",1,null,"<WAA_PROOF>"]`，proof 写入 field 4，binding 为应用 ID | field 1 为 `[开发环境地址]` |
| `ListUnsetAppletSecrets`、`ListAppletTrajectories`、`GetPendingArenaInteraction` | `["<APPLET_ID>"]` | 丢弃 |
| `ListCodeAssistantFeatures` | `[1]` | 丢弃 |
| `LoadCodeAssistantInteractionHistory` | `["<APPLET_ID>",100,null,null,null,"<ACTIVE_TRAJECTORY_ID>"]`（`GetApplet` 无 field 2 时退回 `<APPLET_ID>`） | 读取 field 4（`cursor`）与 field 5（`[interactionId, cursor]`）回填活跃轨迹 |
| `ListCodeAssistantOfflineGenerations` | `[null,null,[1,2],["<APPLET_ID>"]]`（仅 `legacy` 模式发送） | 丢弃 |
| `ListAppletSecrets` | `["applets/<APPLET_ID>",100]` | 丢弃 |
| `ApplyFileSystemOperation` | `[[[null,null,null,null,["."]]],null,null,null,"<APPLET_ID>"]` | 丢弃 |
| `GetBufferedLogs`、`StreamLogs` | `[null,null,null,"<APPLET_ID>"]` | 丢弃 |
| `MintAppletAuthToken` | `["<APPLET_ID>","<开发环境地址>"]`，没有开发环境地址时不发送 | 丢弃 |

应用引用为 `[8,null,null,null,null,null,null,null,["<APPLET_ID>"]]`。元数据为 `[标题, 描述, 首条提示, null, 模板, ...]`；`GetApplet` 缺少应用 ID 或元数据时返回协议错误 “缺少应用 ID 或元数据”。

### CreateApplet

新建应用前照官网 Build 首页取得应用使用的 Gemini API key：

1. `ListImportedProjects` 正文 `[]`，响应 field 5 为 `[[项目名, 1]...]`
2. `ListCloudProjects` 正文 `[null,null,null,1,null,[项目名...]]`，响应 field 1 的每行为 `[项目名, 项目 ID, 显示名, ...]`，行 field 6 为 `20` 的是免费层项目
3. `ListCloudApiKeys` 正文 `[100,null,1,[项目名...],"<WAA_PROOF>"]`，proof 写入 field 5，binding 为项目名排序后以逗号连接；响应 field 1 的每行 field 3 为 key、field 6 为所属项目名
4. 按以下顺序选择 key，取到即停：
   1. 属于免费层项目的 key
   2. 在第一个免费层项目中 `GenerateCloudApiKey`
   3. 没有免费层项目或生成失败时，先 `CreateCloudProject`，再在新项目中生成
   4. 其他项目的第一个 key
   5. 没有任何 key 时照官网不带 key 新建应用，以 WARN 记录 “Build 写代码助手没有可用的 Gemini API key，新建应用不带 key”

| RPC | 正文 | proof | 响应 |
| --- | --- | --- | --- |
| `CreateCloudProject` | `["<WAA_PROOF>","Default Gemini Project",1]` | field 1，binding 为空字符串 | field 2 为项目 ID |
| `GenerateCloudApiKey` | `["<项目 ID>","<WAA_PROOF>",null,"Default Gemini Key"]` | field 2，proof 直接绑定项目 ID | field 1 的 field 3 为 key |

`CreateCloudProject` 与 `GenerateCloudApiKey` 失败时以 WARN 记录 “Build 写代码助手新建云项目失败” 或 “Build 写代码助手生成 API key 失败” 并继续下一步。

```json
[null,["Untitled","Generated by Gemini.","<首条提示>",null,"default"],null,null,1,"<API_KEY>",null,"<WAA_PROOF>"]
```

| field | 内容 |
| ---: | --- |
| 2 | 应用元数据 `[标题, 描述, 首条提示, null, 模板]`，首条提示为本轮 field 1 中的非思考正文以换行连接 |
| 5 | `1` |
| 6 | 上一步取得的 API key，没有 key 时为 `null` |
| 8 | WAA proof，binding 为 `Untitled` 与首条提示以空格连接 |

上游据首条提示生成应用的标题与描述。响应：

```json
["<APPLET_ID>",["<APPLET_ID>",["1794569358",319443000],["1794569358",319443000],["<标题>","<描述>","<首条提示>",null,"default",null,null,null,[1],null,[1]],...],null,"<INITIAL_TRAJECTORY_ID>"]
```

服务读取 field 2 中的应用与 field 4 中的初始 `trajectoryId`；缺少应用 ID 或元数据时返回协议错误 “缺少应用 ID 或元数据”。`StoreRecentApplet` 在 `CreateApplet` 返回后记录当前时刻（精确到毫秒），以 `[[[<秒>,<纳秒>],null,<应用引用>,"Untitled","Generated by Gemini."]]` 在后台异步发送，不阻塞首轮生成。

### StreamRunAgentTask（`agency`）

新应用首轮与开启新对话（9 元数组）：

```json
["<APPLET_ID>","<TRAJECTORY_ID>",[[[[null,"What is 6*7?"]],"user"]],"<WAA_PROOF>",[null,null,"<SYSTEM>",null,null,2],"models/gemini-4-hydrogen",[1,null,null,3],null,"<UUID>"]
```

续接已有 trajectory（13 元数组）：

```json
["<APPLET_ID>","<TRAJECTORY_ID>",[[[[null,"<新的 user 轮>"]],"user"]],"<WAA_PROOF>",[null,null,"<SYSTEM>",null,null,2],"models/gemini-4-hydrogen",[1,null,null,3],116,"<UUID>",null,null,null,["<INTERACTION_ID>",116]]
```

| field | 内容 |
| ---: | --- |
| 1 | 应用 ID |
| 2 | `trajectoryId`（新应用首轮为 `CreateApplet` field 4；新对话为客户端生成的大写 UUID v4；续接为原 `trajectoryId`） |
| 3 | 对话轮，编码与 Playground `GenerateContent` 的 contents 相同 |
| 4 | WAA proof，binding 为 `<APPLET_ID>` 与 contents 各 Part（按 `_.$n` 取文本/Base64/Drive ID，Upload 取空）以空格连接 |
| 5 | 选项数组 `[null,null,"<自定义指令>",null,null,2]`（`2` 为默认 React 框架） |
| 6 | `models/<基础模型 ID>` |
| 7 | 思考配置 `[1,null,null,<thinking level>]` |
| 8 | 续接游标整数（首轮与新对话为 `null`） |
| 9 | 每个请求新生成的大写 UUID v4（`runId`） |
| 13 | 续接上下文 `["<INTERACTION_ID>", <cursor>]`（首轮与新对话省略） |

响应为单次流式正文，每条消息为 `[步骤列表, trajectoryId, cursorStr, null, [interactionId, cursorStr]]`，末尾含 `step[11]=null, status=1` 游标哨兵帧。服务完整读完消息流与 EOF，避免向服务端发 `RST_STREAM(CANCEL)`。

### CodeAssistantOffline（`legacy`）

```json
[[[[[null,"What is 6*7?"]],"user"]],"<WAA_PROOF>",null,null,null,1,null,"models/gemini-3.8-flash","<SYSTEM>",null,null,"<APPLET_ID>",null,[2,null,2],null,1,null,null,[1,null,null,3],null,null,null,null,null,null,null,null,null,"<UUID>"]
```

| field | 内容 |
| ---: | --- |
| 1 | 对话轮，编码与 Playground `GenerateContent` 的 contents 相同：`[[Part...], role]`，role 为 `user` 或 `model` |
| 2 | WAA proof |
| 6 | 新应用的第一段对话为 `1`，其余为 `2` |
| 8 | `models/<基础模型 ID>` |
| 9 | 自定义指令：内置工具禁止说明、函数调用说明、对话历史说明、系统提示与转录的对话历史；超过 24000 字节时为禁止说明、函数调用说明（放不下时为函数调用格式）与说明文件的说明 |
| 12 | 应用 ID |
| 14 | 新应用的第一段对话为 `[2,null,2]`，其余为 `[2]` |
| 16 | `1` |
| 19 | 思考配置 `[1,null,null,<thinking level>]` |
| 21 | 续接时为 trajectory ID |
| 23 | 开启新 trajectory 时为 `1` |
| 29 | 每个请求新生成的大写 UUID v4 |

开启新 trajectory 与续接时：

```json
[[[[[null,"<新的 user 轮>"]],"user"]],"<WAA_PROOF>",null,null,null,2,null,"models/gemini-3.8-flash","<SYSTEM>",null,null,"<APPLET_ID>",null,[2],null,1,null,null,[1,null,null,3],null,null,null,1,null,null,null,null,null,"<UUID>"]
[[[[[null,"<新的 user 轮>"]],"user"]],"<WAA_PROOF>",null,null,null,2,null,"models/gemini-3.8-flash","<SYSTEM>",null,null,"<APPLET_ID>",null,[2],null,1,null,null,[1,null,null,3],null,"<TRAJECTORY_ID>",null,null,null,null,null,null,null,"<UUID>"]
```

WAA binding 与 Playground `GenerateContent` 相同：contents 各 Part 依次取文本、内联数据的标准 Base64 或 Drive file ID，其余 Part 取空字符串，以单个空格连接；proof 写入 field 2。Camoufox 后端的页面输入框写入 contents 各 Part 的文本，以空格连接。

响应：

```json
["<GENERATION_ID>","<TRAJECTORY_ID>"]
```

服务读取任务 ID 与 trajectory ID；缺失或为空时返回协议错误 “缺少任务 ID” 或 “缺少 trajectory ID”。

### StreamCodeAssistantOfflineGeneration

```json
["<GENERATION_ID>",null,null,"<APPLET_ID>"]
```

响应为流式正文，格式见“任务流”。

### 回复后

| RPC | 正文 |
| --- | --- |
| `Log` | `[[["<RUN_ID>",[[null,<USER_CONTENT>,<TTFT_OR_NULL>,<TOTAL_DUR>,<MODEL_SUMMARY>,<TURN_TYPE>]],"<APPLET_ID>",[<元数据>,[["metadata.json","<BASE64>",null]]]]]]`（每轮成功/取消/失败均在后台发送） |
| `SaveApplet` | `["<APPLET_ID>",<元数据>]` |
| `StoreRecentApplet` | `[[[<秒>,<纳秒>],null,<应用引用>,"<标题>","<描述>"]]` |
| `GenerateCodeAssistantSuggestionChips` | `[<对话>,"<WAA_PROOF>","<标题>","<描述>",null,"<APPLET_ID>"]` |

- `SaveApplet` 的元数据取打开或新建应用时读到的元数据并补齐到 11 项，field 6 为应用 ID、field 7 与 field 8 清空为 `null`
- `GenerateCodeAssistantSuggestionChips` 的对话为请求的对话加本轮回复中各轮的非思考正文，每轮为 `[[[null,"<正文>"]...],"user"|"model"]`；proof 写入 field 2，binding 为这些正文以空格连接
- 同一账户的下一轮 `-build` 请求发出前，如上一轮后置伴随任务仍在运行，先取消并等待其收尾，避免后置写操作与下一轮生成并发重叠

其余伴随请求的正文见“打开应用”。

### 取消

- `agency`：`AppletGenerationService/CancelAgentTask`，正文 `["<APPLET_ID>","<TRAJECTORY_ID>",<STEP_ID?>]`（携带 `Priority: u=0` 与 `X-AIStudio-G1-Tier`），随后补发 `ListAppletSecrets`
- `legacy`：`MakerSuiteService/CancelCodeAssistantOfflineGeneration`，正文 `["<GENERATION_ID>","<APPLET_ID>"]`

- 任务流正文关闭时结束请求，包括正常读完、客户端断开与停止序列截断；回复完整结束时写入续接位置并发送回复后的伴随请求，否则删除本轮续接的续接位置；每轮无论成功、取消或失败都在后台发送 `MakerSuiteService/Log`；生成服务停止时尚未发出的伴随请求不再发送
- 已启动任务、流没有正常解码完成且任务没有以失败步骤结束时，在后台以独立的 1 分钟期限发送取消请求；任务已在上游结束（`FAILED_PRECONDITION` 或 `NOT_FOUND`）视为已停止；其他失败以 WARN 记录 “Build 写代码助手取消任务失败”，字段为 `account`、`method`、`applet` 与 `error`

## 6. 任务流

响应根数组的 field 1 是消息列表，之后可带 google.rpc 状态 `[code, message, details?]`。下例为 `legacy` 的一次完整纯问答，消息 1 是用户轮回显，消息 2 是完成的模型轮：

```json
[[
  [null,null,[[[[[null,"What is the capital of France?"]],"user"]],null,null,null,null,null,["1792220560",486323906],["1792220562",547770000],null,null,["<APPLET_ID>",["1792220558",913217000]],0,1,"models/gemini-4-argon",null,null,"<GENERATION_ID>"]],"<TRAJECTORY_ID>"],
  [null,null,[[[[[null,"Paris"]],"model"]],null,null,null,null,null,["1792220560",486643491],["1792220571",188407749],null,null,["<APPLET_ID>",["1792220571",308506000]],1,1,"models/gemini-4-argon",null,["19942","45"],"<GENERATION_ID>"]],"<TRAJECTORY_ID>"]
]]
```

`legacy` 的消息为 `[null, null, [步骤...], trajectory ID]`，`agency` 的消息为 `[[步骤...], trajectory ID, 游标, 是否还有后续分段, [交互 ID, 游标]]`，两者的步骤字段相同。每条消息带若干步骤的当前快照，同一条消息可以同时含用户轮回显与模型轮。步骤字段：

| field | 内容 |
| ---: | --- |
| 1 | 对话轮列表 `[[[Part...], role]]` |
| 3 | 应用文件修改 |
| 7、8 | 时间戳 `["<秒>", <纳秒>]` |
| 10 | 工具动作，例如编译应用；其中 field 19 为 `search_web` 搜索 `[查询, 域名, 摘要, [[标题, 地址]...]]`，field 22 为 `[标题, null, 说明, [[参数名, 值]...]]`，参数 `tag` 为 `ask_question` 时参数 `questions` 是 `[{"question","options"}]` 的 JSON |
| 11 | `[应用 ID, 时间戳]` |
| 12 | 步骤序号，用户轮为 0 |
| 6 | 失败原因 `[消息, 详情]`，详情为 `[消息, 调试信息, 内部错误详情, 通用额度, 每用户额度]` |
| 13 | 状态：`1` 完成，`2` 进行中，`3` 出错后继续，`4` 失败 |
| 14 | `models/<模型 ID>` |
| 16 | 用量 `[未命中缓存的输入, 输出, 缓存命中]`，数值为十进制字符串，缺项为 0 |
| 17 | 任务 ID |

Part 的 field 2 为文本，field 13 为 `1` 或 `true` 时是思考。只修改应用文件或执行工具的步骤没有模型轮。

解码：

1. 消息列表中每出现一个完整元素立即解码；消息的步骤列表为 `null` 时跳过
2. 每个步骤读取序号与状态，缺失或类型不符时返回带路径的协议错误；`agency` 的步骤可以没有序号，其中状态为 `1`、没有对话轮与工具动作的是流末尾的游标帧，跳过。field 6 非空时：
   - 状态为 `3` 的步骤跳过
   - 其余步骤在本轮已输出函数调用时，回复在调用处结束
   - 否则返回上游错误 “生成步骤失败: <消息>”，详情中与消息不同的文字以 `；` 接在后面，带额度标记或额度提示文案时为 HTTP 429

   状态为 `1` 且带用量的步骤按序号记录用量，同一序号以最后一次为准
3. 跳过 role 不是 `model` 的对话轮。模型轮的 Part 以（步骤序号，Part 序号）定位，同一步骤内多个模型轮的 Part 序号连续编号
4. Part 文本是该位置的完整快照：以上一次快照开头时输出新增部分，与上一次相同时不输出；不以上一次快照开头时返回协议错误 “步骤正文不是上一次快照的延续”
5. 思考 Part 的增量输出为 reasoning，其余为 text；text 来自与上一段 text 不同的步骤、且是该 Part 的第一段增量时，前面加 `\n\n`
6. 请求声明了函数时，按代码块的语言标记处理：
   - 语言标记为 `function_calls`、`function_results`、`function_call`、`tool_calls`、`tool_call` 与 `tool_code` 的代码块暂缓，到以换行加 ```` ``` ```` 结束时再判定，流结束时补上结尾；围栏可以出现在行中
   - 其他代码块按原文输出为 text；可能是围栏开头的结尾反引号暂缓输出
   - 判定取代码块中的第一个 JSON 值。解码失败时修正后再解码一次：字符串中不合法转义（如 `\x27`，以及 `\u` 之后不是 4 位十六进制的 Windows 路径 `C:\users`）的反斜杠按字面字符，原始控制字符（如多行代码中的换行）按转义，去掉 `}` 或 `]` 前的尾随逗号
   - 值为调用数组或单个调用对象时，每个元素输出为一个函数调用：调用 ID 为新的 UUID，`arguments` 为 `null`、空串或缺失时为 `{}`，字符串形式的 JSON 对象自动解包，非 JSON 对象视为无效调用
   - `function_calls` 块接受任意函数名；其余标记的块只在函数均已声明时解码为调用，否则按原文输出
   - `function_results` 块不输出；输出函数调用之后紧随其后仅隔空白的连续调用代码块一并解码，其余非空白正文与 `function_results` 不输出并立即截断
   - 无法解码的 `function_calls` 块不输出，回复记为 `malformed_function_call`
7. 状态为 `1` 的步骤先解码 `field 1` 对话轮，再按工具处理 `field 10`：
   - `search_web`：查询记入 `webSearchQueries`，每个 `[标题, 地址]` 记为一个网页来源块；同一步骤只记录一次
   - `ask_question` 且本轮还没有输出函数调用：各问题输出为正文，选项各占一行 `- <选项>`
   - `ask_question` 的问题为说明中交回函数调用的那句时不输出；此时本轮还没有输出函数调用且没有待闭合的调用代码块，则记为 `malformed_function_call`
   - 请求声明了函数且本轮还没有输出函数调用时，步骤执行了 `search_web` 与 `ask_question` 以外的工作区内置工具，则停止读取该任务后续步骤
8. 状态为 `1` 的步骤含模型轮时，回复记为已完成。本轮在以下情况结束，之后不再读取后续消息与流尾状态：
   - `legacy` 的消息中最后一个步骤状态为 `1`、含非思考正文且 field 10 为空：本轮回复结束；`agency` 读到游标帧与流结束
   - 输出函数调用之后模型继续输出非空白正文、调用了被禁止的工作区内置工具、或发出交回函数调用的 `ask_question` 而没有函数调用：本轮任务在该步骤处结束，任务流关闭后取消生成任务
   - 输出函数调用之后的步骤失败：本轮回复同样在调用处结束；任务已经结束，不再取消
9. 消息列表结束后读取流尾状态：code 0 为成功，其他 code 按“错误正文与状态码”的表换算 HTTP 状态。上游有时在模型步骤仍为状态 `2` 时正常结束消息列表：
   - 此时重连任务流一次：`legacy` 以同一任务 ID 与应用再请求 `StreamCodeAssistantOfflineGeneration`，`agency` 以同一 trajectory、最新游标与空的对话轮再请求 `StreamRunAgentTask`；`agency` 的消息标明还有后续分段时同样重连，最多 3 次。已完成的任务立即返回状态为 `1` 的最终快照与用量，按同一组规则继续解码，已输出的正文与函数调用不重复输出
   - 重新打开的任务流仍在模型步骤完成前结束时，已解出函数调用或写出正文则以已有内容结束本轮，任务流关闭后取消生成任务
   - 这种情况下本轮不写入续接位置，下一轮开启新 trajectory 并转录历史
10. 本轮回复结束或流关闭时回复已完成：依次输出暂缓的文本、记录的搜索 grounding、用量之和，再以 `stop` 结束（无法解码的 `function_calls` 块或调用了被禁止的工作区内置工具且没有解出函数调用时为 `malformed_function_call`）；回复没有完成、也没有函数调用与正文时返回协议错误 “流结束前没有完成的模型回复”

一次任务结束时客户端还没有收到正文与函数调用，且回复属于下表情况时，在同一 trajectory 中追加用户轮：

| 回复 | 追加的用户轮 |
| --- | --- |
| 没有正文、问题与函数调用（例如只有思考） | `Your last turn ended without any visible reply. Continue now and give your reply.` |
| `function_calls` 代码块缺失或无法解码 | 要求只输出 `function_calls` 代码块并调用 `ask_question` |
| 调用了被禁止的工作区内置工具 | 先取消被截断的任务，再要求改用客户端函数并只输出 `function_calls` 代码块 |

- 追加后读取新任务的任务流，按同一组规则解码，最多 3 次
- 用量的输入与缓存取最后一次，输出为各次之和
- 客户端已经收到正文或函数调用时，以当前结果结束本轮

用量之和：输入为各步骤未命中缓存的输入与缓存命中之和，缓存为缓存命中之和，输出为输出之和，总数为输入加输出。

最后一个步骤完成后，上游在数秒到数分钟后才关闭流；finish 在本轮回复结束时输出。

## 7. 错误

### 错误正文与状态码

HTTP 非 200 响应解码为协议错误，保留 HTTP 状态、google.rpc code、消息与 `ErrorInfo` 元数据。错误正文有两种形状：

```json
[7, "The caller does not have permission"]
[null, [7, "The caller does not have permission"]]
```

流尾状态（任务流与 `ProxyStreamedCall`）的 code 为 0 表示成功，其他 code 按下表换算 HTTP 状态：

| code | HTTP |
| ---: | ---: |
| 3、9 | 400 |
| 4 | 504 |
| 5 | 404 |
| 7 | 403 |
| 8 | 429 |
| 13 | 500 |
| 14 | 503 |
| 16 | 401 |
| 其他 | 502 |

### 写代码助手错误处理

| 情况 | 处理 |
| --- | --- |
| 上游 RPC 或附件上传返回非 200 | 换号与冷却 |
| 流尾状态非 0 | 换号与冷却 |
| 伴随请求失败 | WARN 日志 |
| 步骤失败 | HTTP 502、429 或 403 |
| 应用 ID、任务 ID、trajectory ID 缺失 | 协议错误，HTTP 502 |
| 流结构不符 | 协议错误，HTTP 502 |
| 流关闭时没有完成的回复、函数调用与正文 | 协议错误，HTTP 502 |

- 上游 RPC 指应用与云项目 RPC、`StreamRunAgentTask`、`CodeAssistantOffline` 与任务流。非 200 响应与流尾状态按“错误正文与状态码”解码与换算，冷却 scope 为 `-build` 模型 ID；首个语义事件之后的错误以流内 error 结束
- `StreamRunAgentTask` 或 `CodeAssistantOffline` 返回 404 时，先按“对话与应用”重新打开或新建应用
- 伴随请求失败只记录日志，本轮回复照常返回
- 步骤失败指步骤 field 6 非空、状态不是 `3` 且本轮还没有输出函数调用：输入被策略拦截（消息以 `The prompt could not be submitted` 开头）时与 Playground 一致返回输入拒绝（`PromptFeedbackError`，原因 `prohibited_content`），不换号重试，Gemini 入口返回 200 与 `promptFeedback`，其余协议返回 400 `invalid_prompt`；其余默认返回 HTTP 502，消息为 “生成步骤失败: <上游消息>”，按 5xx 处理；`agency` 流中出现先发通用失败帧、后续帧（`step[11]=null`）带 `detail[5]=="ACCOUNT_VERIFICATION_REQUIRED"` 与验证链接时，合并两帧并映射为 HTTP 403 / google.rpc code 7（`Metadata["link"]` 保留验证页地址），按账户需要验证处理而不报 502
- 步骤失败带额度标记或额度提示文案时为 HTTP 429：通用额度与无每用户标记的额度提示按短期限额冷却，每用户额度或套餐上限提示按无恢复时间的套餐限额递增冷却

## 8. 实现位置

| 路径 | 职责 |
| --- | --- |
| `internal/aistudio/assistant.go` | 写代码助手的目录条目派生、附件改写、双协议请求编码、协议选择、提交目标、追加用户轮与取消 |
| `internal/aistudio/assistant_stream.go` | 写代码助手 `agency`/`legacy` 任务流解码（含函数调用代码块、提问与网页搜索步骤）与验证错误映射 |
| `internal/aistudio/assistant_applet.go` | 账户应用的打开、新建、云项目与 API key、应用 RPC 的 proof、每轮 `Log` 与后置伴随让位 |
| `internal/aistudio/assistant_session.go` | 账户运行状态中的应用与续接位置（含 `cursor`、`interaction_id`、`protocol`）、对话所在账户 |
| `internal/camoufoxnative/page_flags.go` | 官网页面 `TSDtV` 布尔标志 `45831005` 官方结构解析 |
| `internal/aistudio/runtime_native.go` | Build 受保护生成 RPC 的 `RunProof` 与 `Priority: u=0` |
| `internal/aistudio/transport_http.go` | 写代码助手附件上传 |
| `internal/aistudio/models.go` | 能力码 48 与 `-build` 条目追加 |
| `internal/aistudio/channel.go` | `assistant` 通道与单账户串行 |
| `internal/aistudio/service.go` | binding、proof field 与热更新协议模式 |
| `internal/aistudio/upload.go` | 保留内联附件 |
| `internal/app/runtime.go` | 对话所在账户优先与 `BUILD_CHAT_PROTOCOL` 热配置传递 |
| `internal/config/config.go` | `BUILD_CHAT_PROTOCOL` 解析与校验 |

## 9. Build 应用代理通道（已停用）

**上游已对账户停用 Build 应用的 MakerSuite 代理通道，`UPSTREAM_CHANNELS` 默认只启用 `playground`。** 本节描述的 `build` 通道作为旧通道保留，在 `UPSTREAM_CHANNELS` 中加入 `build` 后按本节调度；上游对账户返回 `PROXY_GENERATION_DISABLED` 时请求失败，见“参数拒绝改经 Playground”。

AI Studio 的 Build 应用经官网宿主页调用 MakerSuite 代理 RPC 访问 Gemini API。免费账户在 Build 应用与 Playground 上的调用计入同一模型的同一份每日请求次数。服务把 Build 作为与 Playground 对等的生成通道，生成请求按账户与通道的组合调度。

本节定义代理 RPC 的 wire、请求头与 WAA，模型目录与资格、调度与冷却，Gemini API JSON 的逐字段映射与响应解码，错误与额度处理，以及通道的配置与显示。

### 9.1 官网机制与通道配置

Build 应用运行在 `*.scf.usercontent.goog` 的 blob 沙箱 iframe 中，官网按以下顺序把它的 Gemini API 调用交给宿主页：

1. 宿主页向 iframe 发送 `bootstrap` 消息与 `MessagePort`
2. iframe 内的 shim 接管匹配 `https://generativelanguage.googleapis.com/.*`、`https://ai.studio/.*` 与 `applet:.*` 的 `fetch`
3. shim 通过端口发送 `fetch`、`websocket_open`、`get_host_url`、`get_model_quota` 等消息
4. 用户选择付费 API key 时，宿主页携带该 key 直连 Gemini API；未选择时宿主页调用 MakerSuite 代理 RPC

AIStudio2API 实现无 key 的 MakerSuite 代理分支。

宿主页转发前检查用户激活：`navigator.userActivation.hasBeenActive` 为真，同时满足累计 30 次可信 `mousemove`、5 次可信 `keydown` 或处于移动设备中的任一条件。未满足时 iframe 的 `fetch` 保持等待。

这项检查在页面桥接层执行，代理 RPC 的字段与请求头与激活状态无关。服务由账户 Worker 直接发送代理 RPC，实现以本节的 RPC wire 为准。

| Gemini API 请求 | 代理 RPC |
| --- | --- |
| `:streamGenerateContent` | `ProxyStreamedCall` |
| 其他方法 | `ProxyUnaryCall` |
| Files 与缓存上传 | `ProxyUnaryFileApiCall` |
| Live WebSocket | 宿主页 WebChannel 转发 |

服务接入 `ProxyStreamedCall` 与 `ProxyUnaryCall` 上的生成、embedding 和模型目录，以及宿主页 WebChannel 转发的 Live 与实时音乐。`ProxyUnaryFileApiCall` 的处理见“能力路由与边界”。

#### 配置与显示

`UPSTREAM_CHANNELS` 列出启用的生成通道：

| 值 | 通道 |
| --- | --- |
| `playground` | 官网 Playground 的 `GenerateContent` |
| `build` | Build 应用代理的 Gemini API 调用 |

- 默认值为 `playground`；逗号分隔，去除空白并转小写；至少一个且不重复，其他值在配置校验时报错
- 列表顺序即同一账户内的通道顺序
- 配置来源为 `.env`、管理页面设置中的“上游通道”（至少保留一个，保存为 `playground,build` 顺序）或 `PUT /api/config` 的 `upstream_channels`；保存值在下一次启动生成服务时生效

`BUILD_NATIVE_NONSTREAM` 默认为 `true`，作用于 Gemini、Chat、Responses、Anthropic、Interactions、图片和语音端点的非流式请求：

- 开启时，这些请求在每个账户上优先使用 Build 通道，执行 `ProxyUnaryCall` 与 `:generateContent`
- 以下情况由同一账户的其余可用通道执行：Build 通道未启用、该账户的 Build 目录不支持模型、该账户的 Build 额度冷却、Build 已对该账户停用生成
- 文件引用与专用能力按其 Playground 路由执行
- 关闭时按通道顺序调度，选中 Build 的非流式请求仍执行单次调用

非流式请求的上游调用方式：

- Playground `GenerateContent` 的响应为 repeated 流帧，完整收集后转换为公开非流式响应
- 日志的“上游调用”记录实际通道、`native` / `stream` 模式和 RPC
- 启用 Build 通道时，非流式请求使用流式传输的，以 WARN “上游调用回退流式”记录原因
- Build 明确返回单次方法不支持时，尝试该通道的 `ProxyStreamedCall`
- 参数错误按“错误、额度与能力边界”处理

通道在以下位置显示：

| 位置 | 字段 |
| --- | --- |
| `GET /v1/models`（OpenAI 格式）、`GET /v1beta/models`（Gemini 格式）、管理端 `GET /api/models` 与管理页面模型列表 | 模型对象的 `channels` |
| `GET /api/requests` 与管理页面请求列表 | 请求当前尝试的 `channel` |
| 请求日志 `request.channel` 与管理页面日志 | 请求实际使用的通道 |
| `GET /api/cooldowns` 与管理页面冷却列表 | `channel` 与去掉 `build:` 前缀的 `model_id` |

### 9.2 代理 RPC 与 WAA

两个 RPC 位于 MakerSuite 服务：

```text
https://alkalimakersuite-pa.clients6.google.com/$rpc/google.internal.alkali.applications.makersuite.v1.MakerSuiteService/ProxyStreamedCall
https://alkalimakersuite-pa.clients6.google.com/$rpc/google.internal.alkali.applications.makersuite.v1.MakerSuiteService/ProxyUnaryCall
```

#### 请求

| protobuf field | 内容 |
| ---: | --- |
| 1 | Gemini API 路径 |
| 2 | 请求体 JSON 字符串；GET 为查询参数的 JSON 对象 |
| 3 | WAA proof；模型目录请求为 `null` |
| 4 | HTTP 方法，只用于 `ProxyUnaryCall` |

```json
["/v1beta/models/<MODEL_ID>:streamGenerateContent", "<GEMINI_API_JSON>", "<WAA_PROOF>"]
["/v1beta/models/<MODEL_ID>:generateContent", "<GEMINI_API_JSON>", "<WAA_PROOF>", "POST"]
```

非流式请求以及 AccessModes 非空且 Free 权益不能使用的模型，经 `ProxyUnaryCall` 与 `:generateContent`；其余流式请求经 `ProxyStreamedCall` 与 `:streamGenerateContent`。

#### 请求头

代理 RPC 的请求头集合、顺序与取值和 Playground 文本请求的 `GenerateContent` 相同，包括 `content-type`、`x-goog-api-key`、`x-goog-authuser`、`x-user-agent`、`x-aistudio-visit-id`、`x-goog-ext-519733851-bin`、`authorization` 与账户 Cookie。

- Build 代理请求生成图片时同样携带 `x-goog-ext-519733851-bin`；Playground 图片请求不带该头
- 权益头 `X-AIStudio-G1-Tier` 只随 `ProxyUnaryCall` 发送：Pro 为 `TIER1`、Ultra 为 `TIER2`、Plus 为 `TIER0`，Free 不带
- 需订阅权益的模型经 `ProxyStreamedCall` 调用时上游返回 HTTP 403 与 Code 7，因此这类模型经 `ProxyUnaryCall` 调用，见“请求”

#### WAA

proof 位于 field 3，由账户的同一个 WAA Worker 生成，与 Playground 共用 VM。binding 为 field 1 与 field 2 以单个空格连接：

```text
/v1beta/models/<MODEL_ID>:streamGenerateContent {"contents":[...],"generationConfig":{...}}
```

摘要为 binding 的 SHA-256 小写十六进制。受保护请求由 Worker 发送，Camoufox 后端经页面原生 `fetch`，SpiderMonkey 后端经账户固定出口的 Go HTTP。

#### 响应

`ProxyUnaryCall` 成功响应为一个 ProxyResponse：

```json
["<GenerateContentResponse JSON>"]
```

`ProxyStreamedCall` 响应的 field 1 为 repeated ProxyResponse；流中出错时响应列表之后带 google.rpc 状态 `[code, message]`：

```json
[[["<GenerateContentResponse JSON>"], ["<GenerateContentResponse JSON>"]]]
[[["<GenerateContentResponse JSON>"]], [8, "<MESSAGE>"]]
```

ProxyResponse 的索引 `0` 是 JSON 字符串正文，索引 `2` 是 Base64 字节正文，两者取其一。每个正文是一段完整的 Gemini API `GenerateContentResponse`。流式解码器在响应列表中每出现一个完整元素时立即解码。

#### embedding

`POST /v1/embeddings`、`:embedContent` 与 `:batchEmbedContents` 都经 `ProxyUnaryCall` 调用上游 `:batchEmbedContents`；上游的 `:embedContent` 与 `/v1beta/openai/embeddings` 返回 404。

```json
["/v1beta/models/<MODEL_ID>:batchEmbedContents", "{\"requests\":[{\"content\":{\"role\":\"user\",\"parts\":[{\"text\":\"hello\"}]},\"taskType\":\"RETRIEVAL_QUERY\",\"outputDimensionality\":256,\"model\":\"models/<MODEL_ID>\"}]}", "<WAA_PROOF>", "POST"]
```

- 每条请求都带 `model`，`taskType`、`title`、`outputDimensionality` 有值时写入
- 上游单批最多 100 条；更多输入按顺序分批发送，各批取 fresh proof，向量与 `tokenCount` 按输入顺序合并
- 响应为 `{"embeddings":[{"values":[...]}],"tokenCount":"<N>"}`；向量数与输入数不一致时返回协议错误；`tokenCount` 计为请求的输入 token

#### countTokens

Build 计数经 `ProxyUnaryCall` 调用 `/v1beta/models/<模型>:countTokens`，请求体为：

```text
{"generateContentRequest":{model,contents,systemInstruction?,tools?,generationConfig?{mediaResolution}}}
```

- `contents`、`systemInstruction` 与 `tools` 的编码与生成请求相同，见“Gemini API 请求映射”
- 响应读取 `totalTokens`、`systemInstructionsTokens`、`contentTokens`、`toolTokens` 与 `promptTokensDetails`；缺少 `totalTokens` 时返回协议错误

#### Live 与实时音乐

Build 应用的 Gemini Live WebSocket 由宿主页经 WebChannel 转发：

```text
https://webchannel-alkalimakersuite-pa.clients6.google.com/v1/proxy:proxyBidiStreamedCall
```

握手、前向 POST、backchannel、terminate 的 query、form 与帧格式和 Playground `BidiGenerateContent` 相同，见 [协议规范](protocol.md)。每条客户端消息为 `[路径, Gemini Live JSON, WAA proof]`：proof 位于 field 3，binding 为路径与 JSON 文本以空格连接，setup 和之后的每条消息各取一次 fresh proof。

| 方法 | 路径 |
| --- | --- |
| `bidiGenerateContent` | `/ws/google.ai.generativelanguage.v1beta.GenerativeService.BidiGenerateContent` |
| `bidiGenerateMusic` | `/ws/google.ai.generativelanguage.v1alpha.GenerativeService.BidiGenerateMusic` |

Live setup 与 Playground setup 的语义一致：

```json
{"setup":{"model":"models/<MODEL_ID>","generationConfig":{"responseModalities":["AUDIO"],"speechConfig":{"voiceConfig":{"prebuiltVoiceConfig":{"voiceName":"Zephyr"}}},"mediaResolution":"MEDIA_RESOLUTION_MEDIUM"},"tools":[{"functionDeclarations":[...]}],"sessionResumption":{"handle":"<SESSION_TOKEN>"},"contextWindowCompression":{"triggerTokens":"104857","slidingWindow":{"targetTokens":"52428"}},"inputAudioTranscription":{},"outputAudioTranscription":{}}}
```

- `tools` 只在声明函数时出现，函数参数写入 `parametersJsonSchema`；无 session token 时 `sessionResumption` 为 `{}`
- 输出模态为 audio，不接受 translation 与 transcription
- 实时音乐 setup 只有 `{"setup":{"model":"models/<MODEL_ID>"}}`，不接受 tools、translation、transcription 与 text 输出

| 公开客户端帧 | Gemini Live JSON |
| --- | --- |
| `text` | `{"realtimeInput":{"text":"..."}}` |
| `audio` | `realtimeInput.audio`，`mimeType` 为 `audio/pcm;rate=16000` |
| `image` | `realtimeInput.video`，`mimeType` 为 `image/jpeg` |
| `media_end` | `{"realtimeInput":{"audioStreamEnd":true}}` |
| `tool_response` | `toolResponse.functionResponses[{id,name,response}]`，非对象结果包装为 `{"result":...}` |
| `music_prompts` | `clientContent.weightedPrompts` |
| `music_config` | `musicGenerationConfig` |
| `playback` | `playbackControl`：`PLAY`、`PAUSE`、`STOP`、`RESET_CONTEXT` |

Live 会话只接受前五种帧，实时音乐会话只接受后三种。

backchannel envelope 的 payload 是 ProxyResponse 列表，每个元素的索引 `0` 是一条 Gemini Live 服务端 JSON；`["noop"]`、`["close"]` 与 `{"__sm__":{"status":...}}` 和 Playground 相同：

```json
[[3,[["{\"serverContent\":{\"outputTranscription\":{\"text\":\"Hello\"}}}"]]]]
```

| 服务端字段 | 公开事件 |
| --- | --- |
| `setupComplete` | `setup_complete` |
| `serverContent.modelTurn.parts[].text` | `text`；`thought` 为真时为 `provider`，`raw` 为 `{"kind":"reasoning","text":...}` |
| `serverContent.modelTurn.parts[].inlineData` | `media`，Live 音频为 `audio/pcm;rate=24000` |
| `serverContent.audioChunks[]` | `media`，实时音乐为 `audio/l16;rate=48000;channels=2` |
| `serverContent.inputTranscription`、`outputTranscription` | `input_transcription`、`output_transcription` |
| `serverContent.interrupted`、`generationComplete`、`turnComplete` | `interrupted`、`generation_complete`、`turn_complete` |
| `toolCall.functionCalls[]` | 每个调用一条 `tool_call` |
| `toolCallCancellation.ids` | `tool_call_cancellation` |
| `usageMetadata` | `usage`，`raw` 为 Gemini API JSON |
| `goAway` | `go_away` |
| `sessionResumptionUpdate` | `session_resumption` |
| 其他 | `provider` |

- native audio 模型在轮次结束后经 `sessionResumptionUpdate` 下发 `newHandle`

一条消息内的事件顺序与 Playground 相同：setup、模型内容、转写、打断与完成标志、函数调用、usage、go away、恢复令牌。

### 9.3 模型、资格与调度

#### Build 目录

账户同步模型目录时，Playground `ListModels` 成功后，Build 通道启用的账户再经 `ProxyUnaryCall` 读取 Gemini API 模型列表：

```json
["/v1beta/models", "{\"pageSize\":\"200\"}", null, "GET"]
```

响应含 `nextPageToken` 时把它写入查询对象的 `pageToken` 继续读取，最多 10 页。每个模型条目映射为：

| Gemini API 字段 | 目录字段 |
| --- | --- |
| `name` | 去掉 `models/` 的 ID |
| `displayName`、`description` | 名称与描述 |
| `inputTokenLimit`、`outputTokenLimit` | token 上限 |
| `supportedGenerationMethods` | methods；含 `generateContent` 时设置聊天能力 |
| `thinking` | 思考能力 |
| `modelStage` | 模型阶段 |

Build 目录只保存在账户内存中，每次同步重新读取。读取失败时该账户本轮目录同步记为失败，进入待重试集合，按 30 秒周期重试。

#### 通道资格

账户的 Build 通道可以承担模型 M 的请求，需要同时满足：

1. 请求是普通生成：方法为 `generateContent`，没有 capability 限定、资源绑定、专用 scope 或 Playground 固定要求
2. `UPSTREAM_CHANNELS` 启用 `build`
3. 账户的 Build 目录包含 M 且 methods 含 `generateContent`
4. M 出现在任一账户的 Playground 目录时：M 不是 Interactions 或转录模型，且账户权益满足 M 的 AccessModes
5. M 只在 Build 目录中时：M 不是只能配合 Computer Use 工具的模型

以下请求只使用 Playground：

- Playground 目录中的 Live 与 Robotics 模型
- 转录
- Interactions 模型
- 带 Drive 文件引用的生成
- 带多说话人 `mode` 的 TTS

Playground 目录中模型的 CountTokens 使用 Playground。各 Part 的 `mediaResolution` 不同时经 Build 计数；Build 未启用时与生成一样经 Playground 发送，各 Part 按模型默认分辨率计数。

带 File Search 工具的生成只经 Build 通道，没有可用的 Build 账户或 Build 拒绝请求时返回对应错误。

`MODEL_CHANNELS` 限定的模型只经所列通道调用。限定为 `build` 的模型收到带文件引用或只有 Playground 支持的参数的 `generateContent` 请求时，在选择账户前返回 400，错误写明该模型限定的通道。

Playground 目录没有的 embedding（`embedContent`）、Live（`bidiGenerateContent`）、实时音乐（`bidiGenerateMusic`）模型及这类模型的计数（`countTokens`）只经 Build 通道调用：`UPSTREAM_CHANNELS` 启用 `build`，且账户的 Build 目录包含该模型与方法时，账户可以承担请求。`aqa` 等其他方法不进入 Build 通道。

#### 公开目录

公开目录是已启用通道的并集。

Build 独有、且至少一个启用账户可经 Build 调用的模型加入公开目录：

| 类型 | methods |
| --- | --- |
| 可生成模型 | Build 目录中的 methods |
| embedding | `batchEmbedContents, embedContent` |
| Live | `bidiGenerateContent` |
| 实时音乐 | `bidiGenerateMusic` |

- embedding、Live 与实时音乐模型的 methods 为上表方法，Build 目录列出 `countTokens` 时另含 `countTokens`
- Build 未启用时这些模型不在目录中，请求返回模型不存在
- 模型出现在 Playground 目录时，Build 请求使用 Playground 目录的默认参数与能力
- Build 独有模型的默认输出上限为 `outputTokenLimit`，思考能力取 `thinking`
- 每个模型的 `channels` 列出至少一个启用账户可调用它的通道；启用账户的权益都不满足 AccessModes 时不含 `channels`

#### 调度与冷却

候选单位为账户与通道的组合，组合按账户 ID 升序、同一账户内按 `UPSTREAM_CHANNELS` 顺序排列。调度先尝试已有热 Worker 的账户，再按需启动待机账户的 Worker，规则见 [开发与贡献](development.md)。

| 策略 | 组合推进 |
| --- | --- |
| `round-robin` | 每个模型记录上次选中的账户与通道，从其后的组合开始 |
| `fill-first` | 始终从首个可用组合开始 |

- 并发槽位、Worker 与 WAA 按账户共享，两个通道占用同一组请求槽位
- 冷却按通道记录：Playground 为 `<模型>`，Build 为 `build:<模型>`；Live 媒体输入的 scope 为 `bidi-media:<模型>`，经 Build 时为 `build:bidi-media:<模型>`；全局 `*` 冷却对两个通道都生效
- 账户只有在其全部支持的通道都冷却时才视为该模型冷却
- 一个通道返回额度错误后写入该通道冷却；同一账户另一通道可用时，请求在同一账户的另一通道重试，不计为已尝试账户
- 全部候选组合冷却时，最早恢复时间在 1 分钟内且不晚于请求期限的请求排队等待，一个请求累计排队不超过 1 分钟，更晚的请求返回 HTTP 429 `rate_limit_exceeded`，消息给出最早恢复时间，`Retry-After` 为距最早恢复的秒数
- 生成成功在该通道的 scope（`<模型>` 或 `build:<模型>`）上写入 `verified`

#### 附件与文件引用

| 输入 | Build | Playground |
| --- | --- | --- |
| 内联附件 | 直接写入 `inlineData` | 上传到生成账户的 Drive，以 file ID 引用 |
| YouTube 链接 | `fileData` | external media Part |
| Drive 文件引用 | 不接受 | 使用文件所属账户 |

Playground 上同一账户相同内容的内联附件复用已上传的文件。带 Drive 文件引用的生成固定走 Playground。文件所属账户没有可调度的 Playground 候选，或其冷却在 1 分钟后才恢复时，文件临时复制到其他账户，由该账户的 Playground 生成，请求结束后回收副本。

### 9.4 Gemini API 请求映射

Build 请求与 Playground 共用同一预处理：工具可用性校验、模型媒体默认值、TTS 台词处理、参数校验与目录默认值。停止序列在本地匹配截断，见“停止序列、usage 与终态”。请求体顶层字段：

| 字段 | 取值 |
| --- | --- |
| `contents` | 规范 contents |
| `systemInstruction` | 每段系统指令一个 text Part |
| `tools` | 工具声明 |
| `toolConfig` | 工具配置，见表下 |
| `generationConfig` | 生成参数 |
| `safetySettings` | 安全设置 |
| `serviceTier` | `SERVICE_TIER_<请求值大写>` |
| `store`、`labels` | 请求值 |

- `toolConfig` 只在 `tools` 非空时出现，含以下字段：
  - `includeServerSideToolInvocations: true`：声明了内置工具（Google 工具、MCP、File Search），同时声明了函数或请求 `includeServerSideToolInvocations`，工具选择不是 `none`，且不是图片路由
  - `retrievalConfig {latLng?, languageCode?}`：请求带检索位置或语言
  - `functionCallingConfig {mode, allowedFunctionNames?}`：声明函数且工具选择不是 `none` 时按工具选择写入，见“tools”
- `safetySettings` 默认为骚扰、仇恨、色情、危险四类 `OFF`，请求中的类别按名称覆盖或追加；图片路由只发送请求中的类别

```json
{
  "contents": [{"role": "user", "parts": [{"text": "Reply OK"}]}],
  "systemInstruction": {"parts": [{"text": "你是诊断助手"}]},
  "generationConfig": {
    "maxOutputTokens": 512,
    "temperature": 0.2,
    "thinkingConfig": {"includeThoughts": true, "thinkingLevel": "LOW"}
  },
  "safetySettings": [
    {"category": "HARM_CATEGORY_HARASSMENT", "threshold": "OFF"},
    {"category": "HARM_CATEGORY_HATE_SPEECH", "threshold": "OFF"},
    {"category": "HARM_CATEGORY_SEXUALLY_EXPLICIT", "threshold": "OFF"},
    {"category": "HARM_CATEGORY_DANGEROUS_CONTENT", "threshold": "OFF"}
  ]
}
```

#### contents

user 与 tool 角色写为 `user`，assistant 写为 `model`，没有 part 的 content 省略。`YOUTUBE_LINKS=true` 时 user 文本中的 YouTube 链接先转为 external media part。

| 规范 Part | Gemini API Part |
| --- | --- |
| text | `text`；带说话人或风格时附 `speechMetadata {speaker, style}`；思考文本带 `thought: true` |
| inline data | `inlineData {mimeType, data, displayName?}`，data 为标准 Base64 |
| external media | `fileData {mimeType, fileUri, displayName?}` |
| Drive file | 返回参数错误 |
| function call | `functionCall {name, args, id?}` |
| function result | `functionResponse {name, response, id?}` |
| executable code | `executableCode {id?, language, code}` |
| code execution result | `codeExecutionResult {id?, outcome, output?}` |
| 服务端工具调用与结果 | `toolCall {id, toolType?, toolName?, args?}`、`toolResponse {id, toolType?, response?}` |
| 只有签名 | `text: ""` |

- thought signature 写入 Part 的 `thoughtSignature`；函数调用没有签名时写 `skip_thought_signature_validator`
- function result 缺少名称时，按 call ID 关联当前轮尚未返回结果的调用，未匹配且只剩一个调用时使用其名称
- 函数参数与结果是 JSON 对象时原样写入，其他 JSON 值封装为 `{"result":<VALUE>}`
- 代码执行失败时 `output` 为错误输出
- Part 的分辨率写为 `mediaResolution {level}`

#### tools

| 工具 | Gemini API |
| --- | --- |
| 函数声明 | `{"functionDeclarations":[{"name","description?","behavior?","parametersJsonSchema?","responseJsonSchema?"}]}`，JSON Schema 原样发送 |
| Google Search、Image Search | `{"googleSearch":{searchTypes?, timeRangeFilter?}}` |
| Code Execution | `{"codeExecution":{}}` |
| URL Context | `{"urlContext":{}}` |
| Google Maps | `{"googleMaps":{"enableWidget"?:true}}` |
| Computer Use | `{"computerUse":{environment?,excludedPredefinedFunctions?,disabledSafetyPolicies?,enablePromptInjectionDetection?}}` |
| MCP | `{"mcpServers":[{name,streamableHttpTransport{url,headers?,timeout?,sseReadTimeout?,terminateOnClose?}}]}` |
| File Search | `{"fileSearch":<请求值>}` |

- `behavior` 为 `BLOCKING` 或 `NON_BLOCKING`，请求未指定或为 `UNSPECIFIED` 时省略
- 请求 Image Search 时 `googleSearch` 带 `searchTypes {imageSearch, webSearch?}`；时间范围写 `timeRangeFilter {startTime, endTime}`，时间为 RFC 3339 UTC

工具选择决定 `tools` 与 `toolConfig.functionCallingConfig`：

| 工具选择 | `tools` | `functionCallingConfig.mode` |
| --- | --- | --- |
| 默认、`auto` | 发送 | 见表下 |
| `required` | 发送 | `ANY` |
| `validated` | 发送 | `VALIDATED` |
| `none` | 省略 | 不发送 |
| 其他取值 | 参数错误 | 参数错误 |

- `functionCallingConfig` 只在声明了函数时出现
- 默认或 `auto` 时：有函数带 strict 为 `VALIDATED`；请求限定了可调用的函数名为 `AUTO`；两者都没有时不发送 `functionCallingConfig`
- `required` 且请求限定了函数名时写入 `allowedFunctionNames`

#### generationConfig

| 字段 | 取值 |
| --- | --- |
| `maxOutputTokens` | 请求值或目录默认值 |
| `temperature`、`topP`、`topK`、`seed` | 请求值或目录默认值 |
| `responseMimeType` | 请求值 |
| `responseSchema` | protobuf JSON 形式的 Schema |
| `responseFormat` | `{"text":{"mimeType":"APPLICATION_JSON","schema":<Schema>}}` |
| `responseModalities` | 大写模态名 |
| `mediaResolution` | 请求级分辨率 |
| `imageConfig` | `{aspectRatio?, imageSize?}` |
| `speechConfig` | 声音与语言 |
| `audioTranscriptionConfig` | 请求的逐词时间与说话人设置 |
| `enableEnhancedCivicAnswers` | 请求为真时发送 |
| `thinkingConfig` | `includeThoughts`、`thinkingBudget`、`thinkingLevel` |

- `maxOutputTokens` 按模型上限校验；带语音配置且未显式设置时不发送
- 结构化输出约束为原样 JSON Schema 时发送 `responseFormat`，同时省略 `responseMimeType`
- `speechConfig`：单声音为 `voiceConfig.prebuiltVoiceConfig.voiceName` 或 `voiceConfig.voice`；多说话人为 `multiSpeakerVoiceConfig.speakerVoiceConfigs[{speaker, voiceConfig}]`；语言为 `languageCode`
- `includeThoughts` 在请求要求输出思考时为 true
- `responseSchema` 复用 Playground 的 Schema 校验与规范化：嵌套 `type` 使用大写枚举，字符串 `const` 转为 `enum`，null 联合转为 `nullable`
- `responseModalities` 为图片模型补 `IMAGE`、`TEXT`，为 TTS 与音乐模型补 `AUDIO`
- 可设置分辨率的图片模型的 `imageSize` 默认 `1K`
- `thinkingConfig` 只在模型支持思考时发送

thinking level 由 Playground 枚举换算：Low=`LOW`、Medium=`MEDIUM`、High=`HIGH`、Minimal=`MINIMAL`。`reasoning_effort`、预算与等级之间的换算规则与 Playground 相同。

TTS 台词按模型能力编码：

- 模型带 `speech_metadata` 能力时，`说话人: 台词` 文本按多说话人配置拆成带 `speechMetadata` 的分段
- 其他 TTS 模型把分段的说话人与风格折叠回台词文本
- Build 代理请求的 `multiSpeakerVoiceConfig` 只含 `speakerVoiceConfigs`；带 `mode` 的请求走 Playground

以下字段只属于 Playground 请求，Build 请求体只含本节列出的 Gemini API 字段：账户时区、GenerateContent 与 generation config 的固定槽、可设置分辨率图片模型的默认工具槽。

### 9.5 响应、终止与 usage

每段 `GenerateContentResponse` 解码为规范事件：

| 字段 | 事件 |
| --- | --- |
| `text`（`thought` 为假） | text |
| `text`（`thought: true`） | reasoning |
| `inlineData`（`thought` 为假） | media，Base64 解码为字节 |
| `fileData` | media，外部 URI |
| `executableCode` | executable code |
| `codeExecutionResult` | code execution result；`OUTCOME_OK` 时 `output` 为输出，否则为错误 |
| `functionCall` | tool call，`args` 缺失时为 `{}` |
| `toolCall`、`toolResponse` | 服务端工具调用与结果 |
| text Part 的 `audioTranscription` | 正文的转录元数据（`text`、`speakerLabel`、`words`） |
| 只有 `thoughtSignature` 的 Part | thought signature |
| `citationMetadata.citationSources` | citation（`uri`、`title`、`license`、`startIndex`、`endIndex`） |
| `groundingMetadata` | grounding |
| `urlContextMetadata.urlMetadata` | grounding 的 URL 读取结果（`retrievedUrl`、`urlRetrievalStatus`） |
| `usageMetadata` | usage |
| `modelVersion` | 事件的 provider model |
| `responseId` | 该帧全部事件的上游 responseId |
| `turnToken` | 该帧全部事件的轮次令牌 |
| `debugInfo` | 该帧全部事件的调试信息 |
| 候选的 `detailedFinishReason` | finish 的细分结束原因 |
| 候选与 `promptFeedback` 的 `safetyRatings` | finish 与输入拒绝的安全评级 |
| `finishReason` | usage 与 finish |

- Part 的 `thoughtSignature` 附在该 Part 产生的事件上
- 带 `thought: true` 的 `inlineData` 是图片模型思考过程中的草图，作为带 thought 标记的媒体事件
- `groundingMetadata` 读取的字段见下方“grounding 字段”
- `usageMetadata` 的 `totalTokenCount` 大于 0 时记录，并写入该帧全部事件作为帧用量：`promptTokenCount` 为输入，`candidatesTokenCount` 为输出，`thoughtsTokenCount` 为思考，`toolUsePromptTokenCount` 为工具；缺少 `candidatesTokenCount` 时输出为总数减去其余三项
- 第一次出现 `finishReason` 时，该帧的内容事件标记为结束帧，随后发出最近的 usage 与 finish；终止原因为去掉 `FINISH_REASON_` 前缀后的小写枚举名，与 Playground 的规范终止原因一致，`UNSPECIFIED` 为 `unspecified`
- 没有 candidate 且带 `promptFeedback.blockReason` 时返回 prompt feedback 错误，原因为去掉 `BLOCK_REASON_` 前缀的小写枚举名
- candidate 数量不是 1、正文不是 JSON 或 Base64 无效时返回带路径的协议错误；流结束时没有 `finishReason` 与读取中断相同，报告为上游流中断与已接收帧数

#### grounding 字段

| `groundingMetadata` 字段 | 读取内容 |
| --- | --- |
| `webSearchQueries`、`imageSearchQueries` | 搜索查询 |
| `searchEntryPoint` | `renderedContent`、`sdkBlob` |
| `groundingChunks[].web` | `uri`、`title`、`domain`、`siteName`、`searchResultMapping` |
| `groundingChunks[].image` | `sourceUri`、`imageUri`、`title`、`domain` |
| `groundingChunks[].retrievedContext` | 检索来源 |
| `groundingChunks[].maps` | `uri`、`title`、`text`、`placeId`、`placeAnswerSources` |
| `groundingChunks[]` | `origin`、`referenceId` |
| `groundingSupports[].segment` | `partIndex`、`startIndex`、`endIndex`、`text` |
| `groundingSupports[]` | `groundingChunkIndices`、`confidenceScores`、`renderedParts`、`origin` |
| `googleMapsWidgetContextToken` | 地图组件令牌 |

#### 停止序列、usage 与终态

Build 与 Playground 的事件流经过同一处理：

1. 停止序列不发送给上游；本地在 text 事件中匹配，命中时截断正文并关闭上游流，终态为 `stop_sequence`
2. 带停止序列的请求并行调用同账户的 Playground `CountTokens`，命中时用计数的输入总数加已输出内容构造 usage；计数失败时省略 usage
3. 上游没有返回 usage 时在本地统计输入、工具声明、思考与输出
4. usage 在 finish 之前发出

### 9.6 错误、额度与能力边界

HTTP 非 200 响应与 `ProxyStreamedCall` 流尾状态按第 7 节“错误正文与状态码”解码与换算。

- HTTP 429 按元数据或消息识别分钟限额与每日限额：分钟限额冷却到窗口重置，每日限额冷却到下一个额度日；非全局限额写入 `build:<模型>`，全局限额写入账户 `*`；列出的额度项上限全部为 `limit: 0` 时冷却类型为“无配额”
- HTTP 400、Code 3 按下文“参数拒绝改经 Playground”处理
- 流尾错误按第 7 节换算后的 HTTP 状态处理；首个上游语义事件之前的 401、403、404、429 与 5xx 进入换号、换通道与冷却流程，之后的错误以流内 error 结束
- HTTP 403 与 Code 7 保留账户与模型资格，请求切换到其他账户
- 模型不存在返回 404 Code 5；只能配合 Computer Use 的模型在纯文本请求时返回 400 Code 3，这类模型不进入 Build 通道

#### 参数拒绝改经 Playground

Build 返回 HTTP 400、Code 3，请求可经 Playground 完成，且 Playground 通道启用时，请求改经 Playground 重试，之后不再发往 Build：

1. 该账户的 Playground 可用时由同一账户执行，冷却时换其他账户
2. 需要 Build 的结构化输出改用 Playground 载体
3. Playground 返回首个事件后，对被拒账户按 `build:<模型>` 递增冷却 1、5、15、30、60 分钟；该范围成功一次后从 1 分钟开始
4. Playground 同样拒绝时返回 Playground 的错误

以下情况返回 Build 的错误：

- 只启用 Build 通道
- 带 File Search 的请求
- 错误为 `PROXY_GENERATION_DISABLED`（HTTP 400、Code 3）：上游已对该账户停用 Build 代理生成，错误原样返回客户端，也不写入冷却

#### 能力路由与边界

| 能力 | 处理 |
| --- | --- |
| Live WebSocket | Playground `BidiGenerateContent` 或 Build WebChannel |
| Files 与缓存上传 | 未接入 |
| embedding | 上游 `batchEmbedContents` |
| Interactions | Playground `CreateInteractionStream` |
| Free 账户的订阅图片模型 | 按 AccessModes 排除 |
| 付费 API key 直连 | 未接入 |

- Live 与实时音乐按模型所在目录选择通道，见“通道资格”；附件处理见“附件与文件引用”；embedding 见“embedding”
- Files 与缓存上传对应 `ProxyUnaryFileApiCall`
- Build 代理的 `/v1beta/interactions` 返回 404，Interactions 只经 Playground
- Free 账户调用订阅图片模型时上游返回 403

### 9.7 实现位置

| 路径 | 职责 |
| --- | --- |
| `internal/config/config.go` | `UPSTREAM_CHANNELS` 解析与校验 |
| `internal/app/channels.go` | 配置到调度池通道的转换 |
| `internal/aistudio/channel.go` | 通道定义、资格与排序 |
| `internal/aistudio/accounts.go` | 候选分类、租约通道、全部冷却错误 |
| `internal/aistudio/build.go` | Build 生成编解码与目录 |
| `internal/aistudio/generate.go` | 通道分派、共用预处理、停止序列与 usage |
| `internal/aistudio/service.go` | 受保护发送 |
| `internal/aistudio/upload.go` | Build 通道与写代码助手通道保留内联附件 |
| `internal/aistudio/build_count.go` | countTokens 编码、发送与解码 |
| `internal/aistudio/build_embed.go` | embedding 编码、分批、发送、解码与换号 |
| `internal/aistudio/build_bidi.go` | Build Live 与实时音乐 |
| `internal/aistudio/webchannel.go` | WebChannel 会话 |
| `internal/app/embeddings.go` | embedding 候选、通道日志与输入 token |
| `internal/api/embeddings.go`、`internal/api/live.go` | embedding 端点与实时音乐帧 |
| `internal/app/runtime.go` | 重试与冷却 |
| `internal/app/admin.go`、`internal/api` | 冷却、请求、日志与模型目录中的通道字段 |
| `web/src` | 通道设置与显示 |

- `channel.go`：通道定义、冷却 scope、通道资格、组合排序、公开目录 `channels`、`-build` 生成的通道与单账户串行
- `build.go`：请求编码、代理 wire、binding、响应与流尾解码、Build 目录
- `service.go`：受保护发送、Build 与写代码助手的 binding 和 proof field
- `build_bidi.go`：Build Live 与实时音乐的代理外层、客户端帧编码与 backchannel 解码
- `webchannel.go`：WebChannel 会话按租约通道选择地址、proof field、帧编码与解码
- `internal/api/embeddings.go`、`internal/api/live.go`：OpenAI 与 Gemini embedding 端点、实时音乐客户端帧
- `runtime.go`：重试、冷却写入、同账户换通道、文件引用复制、写代码助手对话所在账户优先
- `web/src`：设置页通道选择与各列表的通道显示

#### 协议实现

新增一个 Build 代理方法或把现有公开能力接到 Build 时，按以下顺序落点：

1. 在 `internal/aistudio/build.go` 定义 Gemini API 路径、HTTP 方法、JSON 请求体与 `ProxyStreamedCall` 或 `ProxyUnaryCall` 外层；binding 始终取最终路径和最终 JSON 文本，避免编码后再改正文
2. 在 `internal/aistudio/channel.go` 声明候选资格与 Playground 固定条件；文件归属、专用 scope、模型方法和账户权益必须在取得租约前确定
3. 在 `internal/aistudio/generate.go` 复用规范请求预处理，并为 Build 编码器只映射 Gemini API 公开字段；Playground 私有槽位留在 Playground 编码器
4. 在 `DecodeBuildStream` 或 `DecodeBuildUnary` 把完整 Gemini API 响应转成规范事件；流式外层按完整 ProxyResponse 元素切分，不能按网络 chunk 猜测 JSON 边界
5. 把错误映射到统一的 HTTP 状态、重试阶段与通道冷却 scope；首个语义事件之后的错误只能作为流内终态
6. 将模型 `channels`、请求 `channel` 与冷却 `channel` 暴露到管理 API 和页面，使实际路由可以直接观察

#### 最小验收矩阵

| 范围 | 必须确认的结果 |
| --- | --- |
| 通道选择 | `playground`、`build` 单独启用和同时启用时，目录与实际路由一致 |
| 通道冷却 | 一个通道进入模型冷却后，同一账户的另一个通道仍可承担请求；全局冷却同时作用于两者 |
| 协议 | Chat、Responses、Anthropic 与 Gemini 的非流式、流式正文和终态一致 |
| 内容 | system、多轮、函数、Google 工具、图片输入、TTS 与图片输出按模型能力编码 |
| 生命周期 | 取消、客户端断开、停止序列与流尾错误都释放租约和账户并发槽位 |
| 可观测性 | 模型目录、请求列表、请求日志和冷却列表显示同一个实际通道 |
| embedding 与实时 | embedding、Live 与实时音乐经 Build 返回预期向量、音频与终态，请求日志通道为 `build` |

调试代理正文时先保存最终 Gemini API JSON、外层数组和解码后的 google.rpc 状态。HTTP 200 只表示代理 RPC 到达；业务通过条件是收到预期内容、合法 usage 和唯一终态。
