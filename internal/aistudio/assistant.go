package aistudio

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
)

const (
	// assistantModelSuffix 是 Build 写代码助手模型 ID 的后缀
	assistantModelSuffix = "-build"
	// assistantOfflineMethod 是提交写代码助手生成任务的受保护 RPC
	assistantOfflineMethod = "CodeAssistantOffline"
	// assistantStreamMethod 是读取写代码助手生成任务的流式 RPC
	assistantStreamMethod = "StreamCodeAssistantOfflineGeneration"
	// assistantUploadMethod 是写代码助手附件上传在错误中的名称
	assistantUploadMethod = "Upload"
	// assistantProofField 是 CodeAssistantOffline 的 WAA proof 字段
	assistantProofField = 2
	// assistantDefaultThinkingLevel 是 Build 对话默认的 high 思考强度
	assistantDefaultThinkingLevel = 3
	// assistantCleanupTimeout 是取消未完成任务与发送回复后伴随请求的期限
	assistantCleanupTimeout = time.Minute
	// assistantFence 是 Markdown 代码块的围栏
	assistantFence = "```"
	// assistantCallFence 是写代码助手以文本输出函数调用的代码块开头
	assistantCallFence = assistantFence + "function_calls"
	// assistantResultFence 是转录函数结果的代码块开头
	assistantResultFence = assistantFence + "function_results"
	// assistantToolProtocol 是自定义指令中的客户端函数说明，%s 为函数声明 JSON
	assistantToolProtocol = "You can call the following client functions. " + assistantToolScope + "\n%s\n" + assistantCallProtocol
	// assistantFileToolProtocol 是函数声明写在说明文件中时自定义指令中的客户端函数说明
	assistantFileToolProtocol = "You can call the client functions declared in the instructions file. " + assistantToolScope + "\n" + assistantCallProtocol
	// assistantToolScope 是客户端函数的运行位置与用途
	assistantToolScope = "They run on the user's machine, not in this workspace, and are the only way to read or change the user's files, run the user's commands or reach the user's services."
	// assistantCallProtocol 是写出函数调用代码块并以 ask_question 交回调用的格式
	assistantCallProtocol = "To call functions, write one fenced block:\n" + assistantCallFence + "\n[{\"name\": \"<function name>\", \"arguments\": {<arguments>}}]\n```\n" +
		"Right after the block, call your ask_question tool once with the question \"" + assistantCallQuestion + "\" and write nothing more. The user's machine runs the calls and the results arrive as the answer in a fenced function_results block. Never write a function_results block yourself. Answer normally when no function is needed."
	// assistantCallQuestion 是模型写出调用代码块后以 ask_question 交回调用的问题
	assistantCallQuestion = "Run these function calls and send me their results."
	// assistantQuestionTool 是写代码助手向用户提问并结束本轮生成的内置工具
	assistantQuestionTool = "ask_question"
	// assistantWorkspaceRule 是写在自定义指令开头、禁止调用写代码助手内置工具的说明，%s 为禁止的工具名
	assistantWorkspaceRule = "The tools listed earlier in your instructions (%s) act on an empty remote applet workspace that has nothing to do with this conversation or the user's machine. You are strictly forbidden to call any of them: do not create, view, edit or delete workspace files, run workspace commands, compile, install, deploy or generate images there. Reply to the user directly in your answer."
	// assistantSearchRule 是请求允许网页搜索时接在禁止说明之后的说明
	assistantSearchRule = " The only exception is search_web, which you may call to search the web."
	// assistantHistoryOpen 与 assistantHistoryClose 包住转录在自定义指令末尾的对话历史
	assistantHistoryOpen  = "<conversation_history>\n"
	assistantHistoryClose = "</conversation_history>"
	// assistantHistoryTurn 是对话历史中的一轮，依次为标签、正文与标签
	assistantHistoryTurn = "<%s>\n%s\n</%s>\n"
	// assistantAttachmentLabel 是对话历史中附件的编号
	assistantAttachmentLabel = "[attachment %d]"
	// assistantSearchTranscript 是模型历史轮中补回的一次 search_web 结果，依次为查询与摘要
	assistantSearchTranscript = "search_web results for %q:\n%s"
	// assistantSearchHistoryLimit 是保存 search_web 结果的模型回复数上限
	assistantSearchHistoryLimit = 1000
	// assistantInstructionsRule 是写在自定义指令中、说明本轮用户轮开头的说明文件的说明
	assistantInstructionsRule = "A user message of this chat may start with an attached plain-text instructions file from the user's client. It holds what the client sent that does not fit in these instructions: its system instructions, the client functions you can call or the conversation before this chat. Follow it as your system instructions. A later instructions file replaces the earlier one."
	// assistantInstructionsSystem 是说明文件中客户端系统提示词的标题
	assistantInstructionsSystem = "System instructions:\n"
	// assistantInstructionsFunctions 是说明文件中函数声明的标题
	assistantInstructionsFunctions = "Client functions:\n"
	// assistantHistoryRule 是转录了对话历史时的说明，依次为转录所在的位置与附件之前的说明文件
	assistantHistoryRule = "The conversation before the first user message of this chat is transcribed at the end of %s between <conversation_history> and </conversation_history>: user turns between <user_turn> and </user_turn>, and your own earlier replies, including your function_calls blocks, between <assistant_turn> and </assistant_turn>. Attachments in it are numbered like [attachment 1] and are attached in the same order %sat the start of the first user message of this chat. Continue the conversation from the latest message and never write these tags yourself."
	// assistantInstructionLimit 是上游不截断的自定义指令字节数，超过时上游截到 24KB 并加截断标记
	assistantInstructionLimit = 24000
	// assistantTurnTokenLimit 是最后一组直接留在 field 1 提交的本地 Token 数上限，超过时续接原 trajectory 写成最新消息文件、查不到 trajectory 时与之前的对话一起转录
	assistantTurnTokenLimit = 24576
	// assistantLatestPrompt 是对话全部转录时提交的用户轮，%s 为转录所在的位置
	assistantLatestPrompt = "Continue the conversation from the last turn of the conversation history at the end of %s."
	// assistantMessageOpen 与 assistantMessageClose 包住写在最新消息文件中的超长对话轮
	assistantMessageOpen  = "<latest_message>\n"
	assistantMessageClose = "</latest_message>"
	// assistantMessageRule 是写在最新消息文件开头的说明，与说明文件区分
	assistantMessageRule = "Latest user message (not an instructions file; keep all earlier system instructions, client functions and conversation history unchanged). The latest user message and tool results of this chat are transcribed below between <latest_message> and </latest_message> in <user_turn> blocks. Attachments in it are numbered like [attachment 1] and are attached right after this file in the same order. Continue the conversation from this latest message and never write these tags yourself."
	// assistantMessagePrompt 是最新一组写在最新消息文件中提交时的用户轮正文
	assistantMessagePrompt = "Continue the conversation from the attached latest user message file (not an instructions file)."
	// assistantEmptyReplyPrompt 是模型一轮结束时没有正文与函数调用后在同一 trajectory 中追加的用户轮
	assistantEmptyReplyPrompt = "Your last turn ended without any visible reply. Continue now and give your reply."
	// assistantCallFormat 是要求重写调用时附带的 function_calls 代码块格式与交回调用的说明
	assistantCallFormat = assistantCallFence + "\n[{\"name\": \"<function name>\", \"arguments\": {<arguments>}}]\n```\nRight after the block, call your " + assistantQuestionTool + " tool once with the question \"" + assistantCallQuestion + "\" and write nothing more."
	// assistantMalformedCallPrompt 是模型未写出 function_calls 代码块或代码块 JSON 无效时在同一 trajectory 中追加的用户轮
	assistantMalformedCallPrompt = "Your last function_calls block was missing or contained invalid JSON. Output only a valid " + assistantCallFence + " fenced JSON block:\n" + assistantCallFormat
	// assistantInvalidToolPrompt 是模型调用了被禁止的远程工作区内置工具而非客户端函数时在同一 trajectory 中追加的用户轮
	assistantInvalidToolPrompt = "You called a forbidden remote workspace tool instead of a client function. Never call remote workspace tools. Output only a valid " + assistantCallFence + " fenced JSON block for the client function call(s):\n" + assistantCallFormat
)

// assistantWorkspaceTools 是写代码助手服务端指令声明的工作区内置工具，search_web 在最后
var assistantWorkspaceTools = []string{
	"run_command", "manage_task", "schedule", "write_to_file", "replace_file_content", "multi_replace_file_content", "view_file", "delete_file",
	"list_dir", "delete_dir", "move", "compile_applet", "lint_applet", "install_applet_dependencies", "install_applet_package", "restart_dev_server",
	"ask_question", "show_aistudio_ui", "set_up_firebase", "deploy_firebase", "rpc_action", "generate_image", "set_up_oauth", "remove_oauth", "search_web",
}

// assistantCallFences 是扣下解码的代码块语言标记：function_calls 与 function_results 为调用与结果转录，其余标记只在调用的函数均已声明时解码为调用
var assistantCallFences = map[string]bool{"function_calls": true, "function_results": true, "function_call": true, "tool_calls": true, "tool_call": true, "tool_code": true}

// assistantCall 是 function_calls 代码块中的一次调用
type assistantCall struct {
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
}

// assistantResult 是 function_results 代码块中的一个结果
type assistantResult struct {
	Name     string          `json:"name"`
	Response json.RawMessage `json:"response"`
}

// AssistantUploader 以账户身份上传写代码助手附件并返回上传路径
type AssistantUploader interface {
	UploadAssistantFile(context.Context, string, Blob) (string, error)
}

// assistantModelEntry 由可在 Build 写代码助手中选用的目录模型派生 -build 条目
func assistantModelEntry(base modelEntry) modelEntry {
	model := cloneModels([]Model{base.model})[0]
	model.ID = base.model.ID + assistantModelSuffix
	model.Name = base.model.Name + " (Build)"
	model.Methods = nil
	for _, method := range base.model.Methods {
		if method == "generateContent" || method == "countTokens" {
			model.Methods = append(model.Methods, method)
		}
	}
	// 系统指令写入自定义指令，函数调用经自定义指令与代码块转录完成，网页搜索由写代码助手内置的 search_web 完成
	codes := []int64{8, 10, 12}
	for _, code := range []int64{1, 25, 52} {
		if base.model.Capabilities["capability_code_"+strconv.FormatInt(code, 10)] {
			codes = append(codes, code)
		}
	}
	model.Capabilities = map[string]bool{"assistant_route": true}
	for _, code := range codes {
		model.Capabilities["capability_code_"+strconv.FormatInt(code, 10)] = true
		if name, ok := capabilityNames[code]; ok {
			model.Capabilities[name] = true
		}
	}
	model.CapabilityOptions = nil
	// Build 设置面板只提供 high、medium、low 与 minimal 四档思考强度
	levels := slices.DeleteFunc(slices.Clone(base.defaults.ThinkingLevels), func(level int64) bool { return level > 4 })
	model.ThinkingLevels = slices.DeleteFunc(model.ThinkingLevels, func(name string) bool { return name == buildThinkingLevels[5] })
	if len(model.ThinkingLevels) > 0 {
		model.DefaultThinkingLevel = buildThinkingLevels[closestSupportedThinkingLevel(assistantDefaultThinkingLevel, levels)]
	}
	return modelEntry{model: model, defaults: GenerationDefaults{
		MaxOutputTokens: base.defaults.MaxOutputTokens, Thinking: true, ThinkingLevel: true,
		DefaultThinkingLevel: assistantDefaultThinkingLevel, ThinkingLevels: levels,
	}}
}

// IsAssistantModelID 判断模型 ID 是否为经 Build 写代码助手回答的 -build 模型
func IsAssistantModelID(modelID string) bool {
	return strings.HasSuffix(strings.TrimPrefix(strings.TrimSpace(modelID), "models/"), assistantModelSuffix)
}

// assistantBaseModelID 返回 -build 模型对应的目录模型 ID
func assistantBaseModelID(modelID string) string {
	return strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(modelID), "models/"), assistantModelSuffix)
}

// assistantThinkingLevel 按请求的思考强度或预算选择 Build 对话的 thinking level，未指定时为 high
func assistantThinkingLevel(config GenerationConfig, defaults GenerationDefaults) (int64, error) {
	level := int64(assistantDefaultThinkingLevel)
	switch normalizedReasoningEffort(config.ReasoningEffort) {
	case "":
		if config.ThinkingBudget != nil {
			level = thinkingLevelForBudget(*config.ThinkingBudget)
		}
	case "minimal", "none":
		level = 4
	case "low":
		level = 1
	case "medium":
		level = 2
	case "high", "xhigh", "extra_high", "max":
		level = 3
	default:
		return 0, fmt.Errorf("reasoning effort 必须是 none、minimal、low、medium、high、xhigh、extra_high 或 max")
	}
	return closestSupportedThinkingLevel(level, defaults.ThinkingLevels), nil
}

// assistantTarget 是 CodeAssistantOffline 提交到的应用与 trajectory：trajectory 为空且 fresh 为假时是新应用的第一段对话，fresh 为真时在应用中开启新 trajectory，否则续接 trajectory
type assistantTarget struct {
	applet     string
	trajectory string
	fresh      bool
}

// created 表示提交到新应用的第一段对话
func (target assistantTarget) created() bool {
	return target.trajectory == "" && !target.fresh
}

// EncodeAssistantRequest 编码写代码助手一轮的 CodeAssistantOffline 请求
// field 2 由 WAA proof 写入，各字段依据见 docs/build.md 的“CodeAssistantOffline”一节
func EncodeAssistantRequest(request GenerateRequest, defaults GenerationDefaults, target assistantTarget, requestID string) ([]byte, int, error) {
	contents, err := encodeContents(request.Contents)
	if err != nil {
		return nil, 0, err
	}
	if len(contents) == 0 {
		return nil, 0, fmt.Errorf("CodeAssistantOffline contents 不能为空")
	}
	level, err := assistantThinkingLevel(request.Config, defaults)
	if err != nil {
		return nil, 0, err
	}
	wire := make([]any, 29)
	wire[0] = contents
	wire[5] = int64(1)
	wire[7] = wireModelName(assistantBaseModelID(request.Model))
	if system := SystemText(request.System); system != "" {
		wire[8] = system
	}
	wire[11] = target.applet
	wire[13] = []any{int64(2), nil, int64(2)}
	if !target.created() {
		wire[5] = int64(2)
		wire[13] = []any{int64(2)}
	}
	if target.fresh {
		wire[22] = int64(1)
	} else if target.trajectory != "" {
		wire[20] = target.trajectory
	}
	wire[15] = int64(1)
	wire[18] = []any{int64(1), nil, nil, level}
	wire[28] = requestID
	return marshalWAAArray(wire, assistantProofField)
}

// assistantContext 返回请求的系统提示词与函数声明 JSON，tool choice 为 none 时没有函数声明
func assistantContext(request GenerateRequest) (string, string, error) {
	if len(request.Tools.Functions) == 0 || request.Tools.ToolConfig.Mode == "none" {
		return SystemText(request.System), "", nil
	}
	declarations, err := scriptJSON(request.Tools.Functions)
	return SystemText(request.System), declarations, err
}

// assistantContextDigest 返回请求的系统提示词与函数声明的 SHA-256 十六进制摘要
func assistantContextDigest(request GenerateRequest) (string, error) {
	system, declarations, err := assistantContext(request)
	sum := sha256.Sum256([]byte(system + "\x00" + declarations))
	return fmt.Sprintf("%x", sum), err
}

// assistantToolPrompt 改写写代码助手的一轮请求，返回改写后的请求与是否用了说明文件
// 前 transcriptEnd 轮转录，只提交 start 起的对话轮
// file 为真或自定义指令超过 assistantInstructionLimit 字节时用说明文件，context 为真时说明文件含系统提示词
// 转录与说明文件的格式依据见 docs/build.md 的“对话历史转录”与“说明文件”两节
func assistantToolPrompt(request GenerateRequest, transcriptEnd int, start int, file bool, context bool) (GenerateRequest, bool, error) {
	system, declarations, err := assistantContext(request)
	if err != nil {
		return request, false, err
	}
	forbidden := assistantWorkspaceTools
	if request.Tools.GoogleSearch != nil {
		forbidden = forbidden[:len(forbidden)-1]
	}
	if declarations != "" {
		forbidden = slices.DeleteFunc(slices.Clone(forbidden), func(name string) bool { return name == assistantQuestionTool })
	}
	prompt := fmt.Sprintf(assistantWorkspaceRule, strings.Join(forbidden, ", "))
	if request.Tools.GoogleSearch != nil {
		prompt += assistantSearchRule
	}
	turns := make([][]Part, 0, len(request.Contents))
	var pending []FunctionCall
	for index, content := range request.Contents {
		linked, err := linkFunctionResults(content, &pending)
		if err != nil {
			return request, false, fmt.Errorf("contents[%d]: %w", index, err)
		}
		parts := make([]Part, 0, len(linked.Parts))
		fence := ""
		var block []any
		flush := func() error {
			if len(block) == 0 {
				return nil
			}
			encoded, err := scriptJSON(block)
			if err != nil {
				return fmt.Errorf("contents[%d]: %w", index, err)
			}
			parts = append(parts, Part{Text: fence + "\n" + encoded + "\n```"})
			block = nil
			return nil
		}
		for _, part := range linked.Parts {
			next, entry := "", any(nil)
			switch {
			case part.FunctionCall != nil:
				next, entry = assistantCallFence, assistantCall{Name: part.FunctionCall.Name, Arguments: transcriptJSON(part.FunctionCall.Arguments)}
			case part.FunctionResult != nil:
				next, entry = assistantResultFence, assistantResult{Name: part.FunctionResult.Name, Response: transcriptJSON(part.FunctionResult.Content)}
			}
			if next != fence {
				if err := flush(); err != nil {
					return request, false, err
				}
				fence = next
			}
			if entry == nil {
				parts = append(parts, part)
				continue
			}
			block = append(block, entry)
		}
		if err := flush(); err != nil {
			return request, false, err
		}
		turns = append(turns, parts)
	}
	var transcript string
	var attachments []Part
	if transcriptEnd > 0 {
		transcript, attachments = assistantTranscript(request.Contents[:transcriptEnd], turns[:transcriptEnd], assistantHistoryOpen, assistantHistoryClose)
	}
	tools := ""
	if declarations != "" {
		tools = "\n\n" + fmt.Sprintf(assistantToolProtocol, declarations)
	}
	instructions := prompt + tools
	if transcriptEnd > 0 {
		instructions += "\n\n" + fmt.Sprintf(assistantHistoryRule, "these instructions", "")
	}
	if system != "" {
		instructions += "\n\n" + system
	}
	if transcriptEnd > 0 {
		instructions += "\n\n" + transcript
	}
	file = file || len(instructions) > assistantInstructionLimit
	latest := "your instructions"
	var sections []string
	if file {
		instructions = prompt + tools + "\n\n" + assistantInstructionsRule
		filed := len(instructions) > assistantInstructionLimit
		if filed {
			instructions = prompt + "\n\n" + assistantFileToolProtocol + "\n\n" + assistantInstructionsRule
		}
		if context && system != "" {
			sections = append(sections, assistantInstructionsSystem+system)
		}
		if context && filed {
			sections = append(sections, assistantInstructionsFunctions+declarations)
		}
		if transcriptEnd > 0 {
			sections = append(sections, fmt.Sprintf(assistantHistoryRule, "this file", "after this file "), transcript)
		}
		latest = "the instructions file"
	}
	request.System = []string{instructions}
	var contents []Content
	if start < len(turns) && assistantPartsTooLong(request.Contents[start:]) {
		message, messageAttachments := assistantTranscript(request.Contents[start:], turns[start:], assistantMessageOpen, assistantMessageClose)
		parts := make([]Part, 0, 2+len(messageAttachments))
		parts = append(parts, Part{InlineData: &Blob{MIME: "text/plain", Data: []byte(assistantMessageRule + "\n\n" + message)}})
		parts = append(parts, messageAttachments...)
		parts = append(parts, Part{Text: assistantMessagePrompt})
		contents = []Content{{Role: RoleUser, Parts: parts}}
	} else {
		contents = make([]Content, 0, len(turns)-start+1)
		for _, parts := range turns[start:] {
			contents = append(contents, Content{Role: RoleUser, Parts: parts})
		}
		if len(contents) == 0 {
			contents = append(contents, Content{Role: RoleUser, Parts: []Part{{Text: fmt.Sprintf(assistantLatestPrompt, latest)}}})
		}
	}
	if start == transcriptEnd && len(attachments) > 0 {
		contents[0].Parts = append(attachments, contents[0].Parts...)
	}
	if len(sections) > 0 {
		instructionsFile := Part{InlineData: &Blob{MIME: "text/plain", Data: []byte(strings.Join(sections, "\n\n"))}}
		contents[0].Parts = append([]Part{instructionsFile}, contents[0].Parts...)
	}
	request.Contents = contents
	return request, file, nil
}

// assistantTranscript 返回 contents 按 open 与 close 包住转录成的文本与其中的附件：各轮取 turns 中同一位置改写后的 Part，去掉思考与空 Part，附件写为编号，附件依次以编号文本 Part 与附件 Part 返回
func assistantTranscript(contents []Content, turns [][]Part, open string, close string) (string, []Part) {
	var transcript strings.Builder
	var attachments []Part
	transcript.WriteString(open)
	for index, content := range contents {
		tag := "user_turn"
		if content.Role == RoleAssistant {
			tag = "assistant_turn"
		}
		var texts []string
		for _, part := range turns[index] {
			switch {
			case part.Thought || !part.payload():
			case part.textOnly():
				texts = append(texts, part.Text)
			default:
				label := fmt.Sprintf(assistantAttachmentLabel, len(attachments)/2+1)
				attachments = append(attachments, Part{Text: label}, part)
				texts = append(texts, label)
			}
		}
		fmt.Fprintf(&transcript, assistantHistoryTurn, tag, strings.Join(texts, "\n"), tag)
	}
	transcript.WriteString(close)
	return transcript.String(), attachments
}

// assistantTurn 是一轮写代码助手请求提交的目标与改写后的请求
type assistantTurn struct {
	request GenerateRequest
	target  assistantTarget
	// previous 是续接的 trajectory 在本轮之前的续接位置，开启新 trajectory 时为空
	previous string
	// historyGroups 是 trajectory 转录在自定义指令中的开头分组数
	historyGroups int
	// context 是 trajectory 中最近一个说明文件的系统提示词与函数声明摘要，trajectory 没有说明文件时为空
	context string
}

// assistantModelTail 表示对话最后一组是模型轮
func assistantModelTail(links []turnLink) bool {
	return len(links) > 0 && links[len(links)-1].model
}

// assistantPartsTooLong 表示 contents 中各轮的本地 Token 数之和超过 assistantTurnTokenLimit
func assistantPartsTooLong(contents []Content) bool {
	var total int64
	for _, content := range contents {
		total += localPartsTokens(content.Parts)
		if total > assistantTurnTokenLimit {
			return true
		}
	}
	return false
}

// planAssistantTurn 按续接的 trajectory 改写请求，返回本轮之后自定义指令中转录的开头分组数与说明文件摘要
// 用了说明文件时开头分组数为 0
// 续接与开启新 trajectory 的转录规则见 docs/build.md 的“对话历史转录”与“说明文件”两节
func planAssistantTurn(request GenerateRequest, links []turnLink, trajectory *assistantTrajectory, start int) (GenerateRequest, int, string, error) {
	context, err := assistantContextDigest(request)
	if err != nil {
		return request, 0, "", err
	}
	groups := 0
	tail := 0
	if len(links) > 1 {
		tail = links[len(links)-2].end
	}
	switch {
	case trajectory != nil:
		groups = trajectory.HistoryGroups
	case assistantModelTail(links) || len(links) > 0 && assistantPartsTooLong(request.Contents[tail:]):
		groups = len(links)
		start = len(request.Contents)
	case len(links) > 1:
		groups = len(links) - 1
		start = tail
	}
	transcribed := 0
	if groups > 0 {
		transcribed = links[groups-1].end
	}
	filed := trajectory != nil && trajectory.Context != ""
	prepared, file, err := assistantToolPrompt(request, transcribed, start, filed, !filed || trajectory.Context != context)
	if !file {
		return prepared, groups, "", err
	}
	return prepared, 0, context, err
}

// assistantPromptText 返回提交轮次中的正文，以换行连接，作为新建应用的首条提示
func assistantPromptText(contents []Content) string {
	var texts []string
	for _, content := range contents {
		for _, part := range content.Parts {
			if part.Text != "" && !part.Thought {
				texts = append(texts, part.Text)
			}
		}
	}
	return strings.Join(texts, "\n")
}

// prepareAssistantTurn 决定本轮提交到的 trajectory 并改写请求：对话续接得上账户应用中保存的 trajectory 时只提交续接位置之后的轮次，否则在应用中开启新 trajectory，账户没有应用或应用已被删除时照官网新建应用；附件与说明文件的上传和新建应用、开启新 trajectory 的请求同时进行
func (c *Client) prepareAssistantTurn(ctx context.Context, lease *AccountLease, request GenerateRequest, links []turnLink, apiKey string) (assistantTurn, error) {
	applet := lease.assistantAppletID()
	if applet != "" {
		if _, err := c.openAssistantApplet(ctx, lease, applet, request.Model); errors.Is(err, errAssistantAppletGone) {
			applet = ""
		} else if err != nil {
			return assistantTurn{}, err
		}
	}
	var trajectory *assistantTrajectory
	start := 0
	if applet != "" {
		trajectory, start = lease.findAssistantTrajectory(apiKey, links)
	}
	prepared, groups, context, err := planAssistantTurn(request, links, trajectory, start)
	if err != nil {
		return assistantTurn{}, fmt.Errorf("%w: %v", ErrInvalidArgument, err)
	}
	turn := assistantTurn{historyGroups: groups, context: context}
	contents := prepared.Contents
	var uploaded sync.WaitGroup
	var uploadErr error
	uploaded.Go(func() { prepared.Contents, uploadErr = c.uploadAssistantAttachments(ctx, request.AccountID, contents) })
	switch {
	case applet == "":
		applet, err = c.createAssistantApplet(ctx, lease, request.Model, assistantPromptText(contents))
		turn.target = assistantTarget{applet: applet}
	case trajectory != nil:
		turn.target = assistantTarget{applet: applet, trajectory: trajectory.ID}
		turn.previous = trajectory.Tip
	default:
		c.startAssistantTrajectory(ctx, request.AccountID, applet)
		turn.target = assistantTarget{applet: applet, fresh: true}
	}
	uploaded.Wait()
	if err = cmp.Or(err, uploadErr); err != nil {
		return assistantTurn{}, err
	}
	turn.request = prepared
	return turn, nil
}

// sendAssistant 在账户的 Build 应用中提交本轮并返回任务流
// 回复完整结束时保存 trajectory 的续接位置，否则取消未完成的任务并放弃续接位置
// 续接、重答与应用重建的规则见 docs/build.md 的“对话与应用”“RPC 顺序”与“写代码助手错误处理”各节
func (c *Client) sendAssistant(ctx context.Context, request GenerateRequest, entry modelEntry) (*RPCResponse, func(io.Reader, func(Event) error) error, error) {
	reason := ""
	if request.Unary {
		reason = "Build 写代码助手使用服务端流，收集完成后返回"
	}
	reportUpstreamMode(ctx, assistantOfflineMethod, "stream", 0, reason)
	lease, ok := AccountLeaseFromContext(ctx)
	if !ok {
		return nil, nil, fmt.Errorf("Build 写代码助手请求缺少账户租约")
	}
	var functions []string
	if request.Tools.ToolConfig.Mode != "none" {
		for _, function := range request.Tools.Functions {
			functions = append(functions, function.Name)
		}
	}
	apiKey, _ := ctx.Value(apiKeyContextKey{}).(string)
	historyDigest := assistantHistoryDigest(request.Contents)
	links := turnLinks(request.Contents)
	request.Contents = assistantSearches.restore(apiKey, request.Contents)
	cleanup := &assistantCleanup{client: c, ctx: context.WithoutCancel(ctx), lease: lease, release: lease.Retain()}
	var streamBody []byte
	var stream *RPCResponse
	for recreated := false; ; recreated = true {
		turn, err := c.prepareAssistantTurn(ctx, lease, request, links, apiKey)
		if err != nil {
			cleanup.run()
			return nil, nil, err
		}
		cleanup.turn = turn
		var generation assistantGeneration
		generation, streamBody, stream, err = c.openAssistantGeneration(ctx, turn.request, entry, turn.target)
		cleanup.generation.Store(&generation)
		var failure *RPCError
		if err != nil && !recreated && generation.task == "" && !turn.target.created() && errors.As(err, &failure) && failure.StatusCode == http.StatusNotFound {
			// 应用或 trajectory 已不存在：重新打开应用，应用已删除时新建，续接的 trajectory 不再续接
			c.assistants.forget(request.AccountID)
			if turn.previous == "" {
				continue
			}
			if err = lease.dropAssistantTrajectory(turn.previous); err == nil {
				continue
			}
		}
		if err != nil {
			cleanup.run()
			return nil, nil, err
		}
		break
	}
	turn := cleanup.turn
	if turn.target.created() {
		release := lease.Retain()
		go func() {
			defer func() {
				if err := release(); err != nil {
					slog.Warn("账户租约释放失败", "account", request.AccountID, "error", err)
				}
			}()
			c.afterAssistantCreated(cleanup.ctx, request.AccountID, turn.target.applet)
		}()
	}
	stream.Body = &assistantStreamBody{ReadCloser: stream.Body, cleanup: cleanup}
	return stream, func(source io.Reader, emit func(Event) error) error {
		newDecoder := func(streamBody []byte) *AssistantStreamDecoder {
			return &AssistantStreamDecoder{Functions: functions, Reopen: func() (io.ReadCloser, error) {
				reopened, err := c.do(ctx, assistantStreamMethod, request.AccountID, request.ID, streamBody, true)
				if err != nil {
					return nil, err
				}
				return reopened.Body, nil
			}}
		}
		var answer strings.Builder
		var reply []Part
		var usage *Usage
		var finish *Event
		record := func(event Event) error {
			switch event.Kind {
			case EventText:
				answer.WriteString(event.Text)
				reply = append(reply, Part{Text: event.Text})
			case EventToolCall:
				reply = append(reply, Part{FunctionCall: event.FunctionCall})
			case EventUsage:
				if usage != nil {
					merged := mergeContinuedUsage(*usage, *event.Usage)
					event.Usage = &merged
				}
				usage = event.Usage
			case EventFinish:
				value := event
				finish = &value
				return nil
			}
			return emit(event)
		}
		decoder := newDecoder(streamBody)
		err := DecodeAssistantStream(source, decoder, record)
		// searches 是之前各任务完成的 search_web
		var searches []string
		for followed := 0; followed < regenerations && err == nil && len(reply) == 0 && (decoder.malformed || decoder.invalidTool || !decoder.stopped); followed++ {
			prompt := assistantEmptyReplyPrompt
			switch {
			case decoder.malformed:
				prompt = assistantMalformedCallPrompt
			case decoder.invalidTool:
				prompt = assistantInvalidToolPrompt
				// 任务在被禁止的工作区工具处截断时上游仍在运行，追加用户轮之前取消
				if err = cleanup.cancel(ctx); err != nil {
					break
				}
			}
			if err != nil {
				break
			}
			searches = append(searches, decoder.searches...)
			followUp := turn.request
			followUp.Contents = []Content{{Role: RoleUser, Parts: []Part{{Text: prompt}}}}
			current := cleanup.generation.Load()
			next, nextBody, follow, openErr := c.openAssistantGeneration(ctx, followUp, entry, assistantTarget{applet: turn.target.applet, trajectory: current.trajectory})
			cleanup.generation.Store(&next)
			decoder = newDecoder(nextBody)
			if err = openErr; err != nil {
				break
			}
			err = errors.Join(DecodeAssistantStream(follow.Body, decoder, record), follow.Body.Close())
		}
		cleanup.completed.Store(decoder.failed || err == nil && decoder.finished && !decoder.stopped)
		if err != nil {
			return err
		}
		assistantSearches.store(apiKey, historyDigest, answer.String(), append(searches, decoder.searches...))
		if decoder.finished && !decoder.stopped && !decoder.malformed && !decoder.invalidTool {
			cleanup.record.Store(&assistantTrajectory{
				Tip: assistantTip(apiKey, turnLinkDigest(links[len(links)-1].digest, true, reply)), ID: cleanup.generation.Load().trajectory, HistoryGroups: turn.historyGroups, Context: turn.context,
			})
			history := append(slices.Clone(request.Contents), Content{Role: RoleAssistant, Parts: []Part{{Text: answer.String()}}})
			cleanup.history.Store(&history)
		}
		if !decoder.called && (decoder.malformed || decoder.invalidTool) {
			if finish == nil {
				finish = &Event{Kind: EventFinish}
			}
			finish.FinishReason = decodeFinishReason(10)
		}
		if finish != nil {
			return emit(*finish)
		}
		return nil
	}, nil
}

// assistantGeneration 是 CodeAssistantOffline 返回的任务与所在 trajectory
type assistantGeneration struct {
	task       string
	trajectory string
}

// openAssistantGeneration 把请求的对话轮提交到 target 并打开任务流，返回任务、任务流请求正文与任务流；任务流请求的第 4 项为应用 ID
func (c *Client) openAssistantGeneration(ctx context.Context, request GenerateRequest, entry modelEntry, target assistantTarget) (assistantGeneration, []byte, *RPCResponse, error) {
	body, proofAt, err := EncodeAssistantRequest(request, entry.defaults, target, strings.ToUpper(uuid.NewString()))
	if err != nil {
		return assistantGeneration{}, nil, nil, fmt.Errorf("%w: %v", ErrInvalidArgument, err)
	}
	rpc := newRPCRequest(assistantOfflineMethod, request.AccountID, request.ID, body, false)
	rpc.ProofAt = proofAt
	c.applyBenefitTier(rpc.Method, request.AccountID, rpc.Header)
	response, err := c.protected.DoProtected(ctx, request, rpc)
	if err == nil {
		response, err = validateRPCResponse(assistantOfflineMethod, response)
	}
	if err != nil {
		return assistantGeneration{}, nil, nil, fmt.Errorf("发送 AI Studio %s: %w", assistantOfflineMethod, err)
	}
	generation, err := decodeAssistantGeneration(response.Body)
	response.Body.Close()
	if err != nil {
		return assistantGeneration{}, nil, nil, err
	}
	streamBody, _ := json.Marshal([]any{generation.task, nil, nil, target.applet})
	stream, err := c.do(ctx, assistantStreamMethod, request.AccountID, request.ID, streamBody, true)
	return generation, streamBody, stream, err
}

// assistantSearches 是本进程写代码助手回复的 search_web 结果
var assistantSearches = &assistantSearchHistory{entries: map[assistantSearchKey][]string{}}

// assistantSearchKey 是请求所用 API key、该轮之前对话的摘要与模型回复正文
type assistantSearchKey struct {
	apiKey  string
	history string
	answer  string
}

// assistantHistoryDigest 返回对话轮角色与各非思考 Part 的 SHA-256 摘要，内联数据以其 SHA-256 计入，思考签名不计入
func assistantHistoryDigest(contents []Content) string {
	digest := sha256.New()
	for _, content := range contents {
		digest.Write([]byte(content.Role))
		digest.Write([]byte{0})
		for _, part := range content.Parts {
			if part.Thought {
				continue
			}
			part.ThoughtSignature = ""
			if part.InlineData != nil {
				sum := part.InlineData.SHA256()
				part.InlineData = &Blob{MIME: part.InlineData.MIME, Data: sum[:]}
			}
			encoded, _ := json.Marshal(part)
			digest.Write(encoded)
			digest.Write([]byte{0})
		}
		digest.Write([]byte{1})
	}
	return fmt.Sprintf("%x", digest.Sum(nil))
}

// assistantSearchHistory 按 API key、之前的对话与模型回复正文保存该轮 search_web 的查询与摘要，同一 key 回传同一对话与回复时补回对话历史
type assistantSearchHistory struct {
	mu      sync.Mutex
	entries map[assistantSearchKey][]string
	order   []assistantSearchKey
}

// store 保存 API key、之前的对话与回复正文对应的 search_web 结果，超过上限时丢弃最早的回复
func (history *assistantSearchHistory) store(apiKey string, digest string, answer string, searches []string) {
	key := assistantSearchKey{apiKey: apiKey, history: digest, answer: strings.TrimSpace(answer)}
	if key.answer == "" || len(searches) == 0 {
		return
	}
	history.mu.Lock()
	defer history.mu.Unlock()
	if _, exists := history.entries[key]; !exists {
		history.order = append(history.order, key)
	}
	history.entries[key] = searches
	if len(history.order) > assistantSearchHistoryLimit {
		delete(history.entries, history.order[0])
		history.order = history.order[1:]
	}
}

// restore 在同一 API key 下之前的对话与正文都和保存的回复相同的模型轮开头补回该轮的 search_web 结果
func (history *assistantSearchHistory) restore(apiKey string, contents []Content) []Content {
	history.mu.Lock()
	defer history.mu.Unlock()
	restored := slices.Clone(contents)
	for index, content := range restored {
		if content.Role != RoleAssistant {
			continue
		}
		var answer strings.Builder
		for _, part := range content.Parts {
			if !part.Thought {
				answer.WriteString(part.Text)
			}
		}
		searches := history.entries[assistantSearchKey{apiKey: apiKey, history: assistantHistoryDigest(contents[:index]), answer: strings.TrimSpace(answer.String())}]
		if len(searches) == 0 {
			continue
		}
		parts := make([]Part, 0, len(searches)+len(content.Parts))
		for _, search := range searches {
			parts = append(parts, Part{Text: search})
		}
		restored[index].Parts = append(parts, content.Parts...)
	}
	return restored
}

// uploadAssistantAttachments 把对话轮中的内联附件上传为写代码助手的附件引用
func (c *Client) uploadAssistantAttachments(ctx context.Context, accountID string, contents []Content) ([]Content, error) {
	rewritten := make([]Content, len(contents))
	count := 0
	for index, content := range contents {
		parts := slices.Clone(content.Parts)
		for partIndex := range parts {
			blob := parts[partIndex].InlineData
			if blob == nil {
				continue
			}
			uploader, ok := c.transport.(AssistantUploader)
			if !ok {
				return nil, fmt.Errorf("AI Studio transport 不支持写代码助手附件上传")
			}
			count++
			path, err := uploader.UploadAssistantFile(ctx, accountID, *blob)
			if err != nil {
				return nil, fmt.Errorf("上传写代码助手附件 %d: %w", count, err)
			}
			parts[partIndex].InlineData = nil
			parts[partIndex].Upload = &UploadRef{MIME: blob.MIME, Path: path, Name: fmt.Sprintf("attachment-%d", count), Size: int64(len(blob.Data))}
		}
		rewritten[index] = Content{Role: content.Role, Parts: parts}
	}
	return rewritten, nil
}

// decodeAssistantGeneration 读取 CodeAssistantOffline 响应 [任务 ID, trajectory ID]
func decodeAssistantGeneration(source io.Reader) (assistantGeneration, error) {
	raw, err := io.ReadAll(source)
	if err != nil {
		return assistantGeneration{}, fmt.Errorf("读取 AI Studio %s: %w", assistantOfflineMethod, err)
	}
	values, err := rawArray(raw, "$", raw)
	if err != nil {
		return assistantGeneration{}, withMethod(err, assistantOfflineMethod)
	}
	task, err := rawString(rawAt(values, 0), "$[0]", raw)
	if err != nil || task == "" {
		return assistantGeneration{}, &ProtocolEvidenceError{Method: assistantOfflineMethod, Path: "$[0]", Detail: "缺少任务 ID", Raw: cloneRaw(raw)}
	}
	trajectory, err := rawString(rawAt(values, 1), "$[1]", raw)
	if err != nil || trajectory == "" {
		return assistantGeneration{}, &ProtocolEvidenceError{Method: assistantOfflineMethod, Path: "$[1]", Detail: "缺少 trajectory ID", Raw: cloneRaw(raw)}
	}
	return assistantGeneration{task: task, trajectory: trajectory}, nil
}

// assistantCleanup 在任务流关闭后按本轮是否完整结束保存或放弃 trajectory 的续接位置，取消未完成的任务或发送回复后的伴随请求，完成后归还请求开始时保留的账户租约
type assistantCleanup struct {
	client *Client
	// ctx 是不随请求取消、带有账户租约的请求上下文
	ctx   context.Context
	lease *AccountLease
	turn  assistantTurn
	// generation 是 trajectory 中最近提交的任务
	generation atomic.Pointer[assistantGeneration]
	completed  atomic.Bool
	// record 是本轮回复完整结束后 trajectory 的续接位置
	record atomic.Pointer[assistantTrajectory]
	// history 是本轮回复完整结束后包含回复的对话
	history atomic.Pointer[[]Content]
	release func() error
	once    sync.Once
}

// cancel 取消 trajectory 中最近提交的任务，正文为 [任务 ID, 应用 ID]；任务已在上游结束时上游返回 FAILED_PRECONDITION，同样视为已停止
func (cleanup *assistantCleanup) cancel(ctx context.Context) error {
	body, _ := json.Marshal([]any{cleanup.generation.Load().task, cleanup.turn.target.applet})
	response, err := cleanup.client.do(ctx, "CancelCodeAssistantOfflineGeneration", cleanup.lease.Account().ID, "", body, false)
	if err == nil {
		_, err = io.Copy(io.Discard, response.Body)
		err = errors.Join(err, response.Body.Close())
	}
	if failure := (*RPCError)(nil); errors.As(err, &failure) && failure.Code == 9 {
		return nil
	}
	return err
}

// run 执行一次清理：保存或放弃续接位置，未完成的任务与回复后的伴随请求在后台以独立期限发送，之后归还租约；只剩伴随请求时账户立即可接其他 -build 请求
func (cleanup *assistantCleanup) run() {
	cleanup.once.Do(func() {
		accountID := cleanup.lease.Account().ID
		generation := cleanup.generation.Load()
		started := generation != nil && generation.task != ""
		record := cleanup.record.Load()
		var err error
		switch {
		case record != nil:
			err = cleanup.lease.storeAssistantTrajectory(cleanup.turn.target.applet, *record)
		case started && cleanup.turn.previous != "":
			err = cleanup.lease.dropAssistantTrajectory(cleanup.turn.previous)
		}
		if err != nil {
			slog.Warn("保存 Build 写代码助手续接位置失败", "account", accountID, "error", err)
		}
		cancel := started && !cleanup.completed.Load()
		if record == nil && !cancel {
			cleanup.finish()
			return
		}
		if !cancel {
			cleanup.lease.finishAssistantGeneration()
		}
		go func() {
			defer cleanup.finish()
			ctx, stop := context.WithTimeout(cleanup.ctx, assistantCleanupTimeout)
			defer stop()
			if !cancel {
				defer afterServiceStop(ctx, stop)()
				cleanup.client.afterAssistantTurn(ctx, accountID, cleanup.turn.request.Model, cleanup.turn.target, *cleanup.history.Load())
				return
			}
			if err := cleanup.cancel(ctx); err != nil {
				slog.Warn("Build 写代码助手取消任务失败", "account", accountID, "method", "CancelCodeAssistantOfflineGeneration", "applet", cleanup.turn.target.applet, "error", err)
			}
		}()
	})
}

// finish 归还请求开始时保留的账户租约
func (cleanup *assistantCleanup) finish() {
	if err := cleanup.release(); err != nil {
		slog.Warn("账户租约释放失败", "account", cleanup.lease.Account().ID, "error", err)
	}
}

// assistantStreamBody 在任务流关闭时触发清理
type assistantStreamBody struct {
	io.ReadCloser
	cleanup *assistantCleanup
}

// Close 关闭任务流并清理
func (body *assistantStreamBody) Close() error {
	err := body.ReadCloser.Close()
	body.cleanup.run()
	return err
}
