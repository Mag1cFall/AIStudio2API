package api

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

// customToolParameters 是 custom 工具作为函数声明时唯一的字符串参数
var customToolParameters = json.RawMessage(`{"type":"object","properties":{"input":{"type":"string","description":"The raw input passed to the tool"}},"required":["input"]}`)

// clientToolDeclarations 是 Responses 客户端执行工具对应的固定函数声明
var clientToolDeclarations = map[string]aistudio.FunctionDeclaration{
	"local_shell": {
		Name:        "local_shell",
		Description: "Runs a command on the user's machine and returns its output.",
		Parameters:  json.RawMessage(`{"type":"object","properties":{"command":{"type":"array","items":{"type":"string"},"description":"The program and its arguments"},"working_directory":{"type":"string","description":"The working directory to run the command in"},"timeout_ms":{"type":"integer","description":"The timeout for the command in milliseconds"}},"required":["command"]}`),
	},
	"shell": {
		Name:        "shell",
		Description: "Runs shell commands in the user's environment and returns their output.",
		Parameters:  json.RawMessage(`{"type":"object","properties":{"commands":{"type":"array","items":{"type":"string"},"description":"Shell commands to run in order"},"timeout_ms":{"type":"integer","description":"The timeout for the commands in milliseconds"},"max_output_length":{"type":"integer","description":"The maximum number of output characters to return"}},"required":["commands"]}`),
	},
	"video_metadata": {
		Name:        "video_metadata",
		Description: "Returns the duration in seconds, frame rate, size and audio presence of a video in the conversation, identified by its video_id.",
		Parameters:  json.RawMessage(`{"type":"object","properties":{"video_id":{"type":"string","description":"The video_id of the video"}},"required":["video_id"]}`),
	},
	"video_read": {
		Name:        "video_read",
		Description: "Reads an interval of a video in the conversation, identified by its video_id, and returns timestamped frames and audio.",
		Parameters:  json.RawMessage(`{"type":"object","properties":{"video_id":{"type":"string","description":"The video_id of the video"},"start_seconds":{"type":"number","description":"The start of the interval in seconds"},"end_seconds":{"type":"number","description":"The end of the interval in seconds"},"modalities":{"type":"array","items":{"type":"string","enum":["frames","audio"]},"description":"The media to read"},"frames":{"type":"object","properties":{"fps":{"type":"number","description":"Frames per second to sample"}},"description":"Frame sampling options"}},"required":["video_id","start_seconds","end_seconds","modalities"]}`),
	},
	"apply_patch": {
		Name:        "apply_patch",
		Description: "Creates, updates or deletes a file. diff uses the V4A format: for create_file every line of the new file starts with +; for update_file each hunk starts with @@ and every line starts with a space for context, - for a removed line or + for an added line.",
		Parameters:  json.RawMessage(`{"type":"object","properties":{"type":{"type":"string","enum":["create_file","update_file","delete_file"],"description":"The file operation"},"path":{"type":"string","description":"The file path"},"diff":{"type":"string","description":"The V4A diff for create_file and update_file"}},"required":["type","path"]}`),
	},
}

// computerAction 是 computer_call 单个动作的参数 Schema
const computerAction = `{"type":"object","properties":{"type":{"type":"string","enum":["click","double_click","drag","keypress","move","screenshot","scroll","type","wait"]},"button":{"type":"string","enum":["left","right","wheel","back","forward"]},"x":{"type":"integer"},"y":{"type":"integer"},"path":{"type":"array","items":{"type":"object","properties":{"x":{"type":"integer"},"y":{"type":"integer"}},"required":["x","y"]}},"keys":{"type":"array","items":{"type":"string"}},"scroll_x":{"type":"integer"},"scroll_y":{"type":"integer"},"text":{"type":"string"}},"required":["type"]}`

// computerToolDeclaration 将 computer_use_preview 与 computer 工具声明为名为 computer 的函数
// computer_use_preview 参数为单个动作并在说明中写入屏幕尺寸与环境；computer 参数为顺序执行的 actions 数组
func computerToolDeclaration(tool responsesTool) aistudio.FunctionDeclaration {
	description := "Controls the user's computer with the mouse and keyboard. screenshot captures the screen, click presses button at x and y, double_click double-clicks at x and y, drag holds the left button along path, keypress presses keys together, move moves the mouse to x and y, scroll scrolls by scroll_x and scroll_y at x and y, type types text, wait pauses briefly."
	if tool.Type == "computer_use_preview" {
		var environment string
		_ = json.Unmarshal(tool.Environment, &environment)
		description = fmt.Sprintf("The %s screen is %dx%d pixels; x and y are pixel positions from the top-left corner. ", environment, tool.DisplayWidth, tool.DisplayHeight) + description
		return aistudio.FunctionDeclaration{Name: "computer", Description: description, Parameters: json.RawMessage(computerAction)}
	}
	return aistudio.FunctionDeclaration{Name: "computer", Description: description + " The actions run in order.", Parameters: json.RawMessage(`{"type":"object","properties":{"actions":{"type":"array","items":` + computerAction + `}},"required":["actions"]}`)}
}

// shellSkills 把 shell 工具本地环境中的 skills 名称、路径与说明写入函数说明
func shellSkills(declaration aistudio.FunctionDeclaration, environment json.RawMessage) aistudio.FunctionDeclaration {
	var local struct {
		Skills []struct {
			Name        string `json:"name"`
			Description string `json:"description"`
			Path        string `json:"path"`
		} `json:"skills"`
	}
	if json.Unmarshal(environment, &local) != nil || len(local.Skills) == 0 {
		return declaration
	}
	declaration.Description += "\n\nSkills available in the local environment:"
	for _, skill := range local.Skills {
		declaration.Description += fmt.Sprintf("\n- %s (%s): %s", skill.Name, skill.Path, skill.Description)
	}
	return declaration
}

// customToolDeclaration 将 custom 工具声明为只接收字符串 input 的函数，语法格式写入描述
func customToolDeclaration(name string, description string, format json.RawMessage) aistudio.FunctionDeclaration {
	var spec struct {
		Type       string `json:"type"`
		Syntax     string `json:"syntax"`
		Definition string `json:"definition"`
		Grammar    *struct {
			Syntax     string `json:"syntax"`
			Definition string `json:"definition"`
		} `json:"grammar"`
	}
	_ = json.Unmarshal(format, &spec)
	if spec.Grammar != nil {
		spec.Syntax, spec.Definition = spec.Grammar.Syntax, spec.Grammar.Definition
	}
	if spec.Type == "grammar" && spec.Definition != "" {
		if description != "" {
			description += "\n\n"
		}
		description += "The input must match this " + spec.Syntax + " grammar:\n" + spec.Definition
	}
	return aistudio.FunctionDeclaration{Name: name, Description: description, Parameters: customToolParameters}
}

func customToolArguments(input string) json.RawMessage {
	encoded, _ := json.Marshal(map[string]string{"input": input})
	return encoded
}

// customToolInput 取出函数参数中的 input 字符串，缺失时返回参数原文
func customToolInput(arguments json.RawMessage) string {
	var value struct {
		Input *string `json:"input"`
	}
	if json.Unmarshal(arguments, &value) == nil && value.Input != nil {
		return *value.Input
	}
	return string(arguments)
}

// functionCallArguments 返回历史调用参数，非 JSON object 的原文包装为 _raw 字段
func functionCallArguments(arguments string) json.RawMessage {
	if arguments == "" {
		return json.RawMessage(`{}`)
	}
	if strings.HasPrefix(strings.TrimLeft(arguments, " \t\r\n"), "{") && json.Valid([]byte(arguments)) {
		return json.RawMessage(arguments)
	}
	encoded, _ := json.Marshal(map[string]string{"_raw": arguments})
	return encoded
}

// responsesToolKind 返回函数名对应的 Responses 工具类型，普通函数返回 function
func responsesToolKind(tools []responsesTool, name string) string {
	for _, tool := range tools {
		switch tool.Type {
		case "custom":
			if tool.Name == name {
				return "custom"
			}
		case "local_shell", "shell", "apply_patch":
			if tool.Type == name {
				return tool.Type
			}
		case "video_read":
			if tool.Execution == "client" && (name == "video_read" || name == "video_metadata") {
				return name
			}
		case "computer_use_preview", "computer":
			if name == "computer" {
				return tool.Type
			}
		case "tool_search":
			if tool.Execution == "client" && name == clientToolSearch {
				return "tool_search"
			}
		case "namespace":
			for _, inner := range tool.Tools {
				if inner.Type == "custom" && namespacedName(tool.Name, inner.Name) == name {
					return "custom"
				}
			}
		}
	}
	return "function"
}

// localShellAction 将 local_shell 函数参数补全为 Responses exec 动作（缺省 env 置空对象）
func localShellAction(arguments json.RawMessage) map[string]any {
	action := map[string]any{}
	_ = json.Unmarshal(arguments, &action)
	action["type"] = "exec"
	if action["env"] == nil {
		action["env"] = map[string]string{}
	}
	return action
}

// shellAction 把 shell 函数参数补成带空上限字段的动作
func shellAction(arguments json.RawMessage) map[string]any {
	action := map[string]any{"timeout_ms": nil, "max_output_length": nil}
	_ = json.Unmarshal(arguments, &action)
	return action
}

func localShellArguments(action json.RawMessage) json.RawMessage {
	values := map[string]json.RawMessage{}
	_ = json.Unmarshal(action, &values)
	delete(values, "type")
	encoded, _ := json.Marshal(values)
	return encoded
}

func rawObjectArguments(raw json.RawMessage) json.RawMessage {
	if !rawJSONConfigured(raw) {
		return json.RawMessage(`{}`)
	}
	return raw
}

func chatCustomTool(tools []openAITool, name string) bool {
	for _, tool := range tools {
		if tool.Type == "custom" && tool.Custom.Name == name {
			return true
		}
	}
	return false
}
