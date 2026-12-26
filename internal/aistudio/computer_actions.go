package aistudio

import (
	"encoding/json"
	"slices"
)

// computerAction 是 Computer Use 的一个预置函数，optional 为可省略的参数
type computerAction struct {
	name        string
	description string
	required    []string
	optional    []string
}

// computerParameters 是预置函数参数的 JSON Schema，坐标为 0 到 999，按截图宽高归一化
var computerParameters = map[string]json.RawMessage{
	"x":                   json.RawMessage(`{"type":"integer","description":"Horizontal coordinate from 0 to 999, normalized to the screenshot width"}`),
	"y":                   json.RawMessage(`{"type":"integer","description":"Vertical coordinate from 0 to 999, normalized to the screenshot height"}`),
	"start_x":             json.RawMessage(`{"type":"integer","description":"Horizontal start coordinate from 0 to 999, normalized to the screenshot width"}`),
	"start_y":             json.RawMessage(`{"type":"integer","description":"Vertical start coordinate from 0 to 999, normalized to the screenshot height"}`),
	"end_x":               json.RawMessage(`{"type":"integer","description":"Horizontal end coordinate from 0 to 999, normalized to the screenshot width"}`),
	"end_y":               json.RawMessage(`{"type":"integer","description":"Vertical end coordinate from 0 to 999, normalized to the screenshot height"}`),
	"text":                json.RawMessage(`{"type":"string"}`),
	"press_enter":         json.RawMessage(`{"type":"boolean","description":"Press Enter after typing, false by default"}`),
	"seconds":             json.RawMessage(`{"type":"integer"}`),
	"key":                 json.RawMessage(`{"type":"string"}`),
	"keys":                json.RawMessage(`{"type":"array","items":{"type":"string"}}`),
	"direction":           json.RawMessage(`{"type":"string","enum":["up","down","left","right"]}`),
	"magnitude_in_pixels": json.RawMessage(`{"type":"integer","description":"Distance from 0 to 999, 300 by default"}`),
	"app_name":            json.RawMessage(`{"type":"string"}`),
	"intent":              json.RawMessage(`{"type":"string","description":"Why this action is taken"}`),
}

// sharedComputerActions 是 mobile 与 desktop 共有的预置函数
var sharedComputerActions = []computerAction{
	{"click", "Left clicks at the coordinate.", []string{"y", "x"}, nil},
	{"type", "Types text.", []string{"text"}, []string{"press_enter"}},
	{"drag_and_drop", "Drags an item from the start coordinate to the end coordinate.", []string{"start_y", "start_x", "end_y", "end_x"}, nil},
	{"wait", "Pauses execution for a specified number of seconds, 1 by default.", nil, []string{"seconds"}},
	{"press_key", "Presses the specified key and releases it.", []string{"key"}, nil},
	{"take_screenshot", "Returns a screenshot of the current screen.", nil, nil},
}

// computerActions 是 mobile 与 desktop 环境的预置函数，名称、说明与参数取自 Gemini API 的 Computer Use 文档
var computerActions = map[string][]computerAction{
	"ENVIRONMENT_MOBILE": append(slices.Clone(sharedComputerActions),
		computerAction{"open_app", "Opens an application by its name.", []string{"app_name"}, nil},
		computerAction{"list_apps", "Lists available applications on the device, returning their names and package names.", nil, nil},
		computerAction{"go_back", "Navigates back to the previous screen or webpage.", nil, nil},
		computerAction{"long_press", "Performs a long press at a coordinate on the screen, 2 seconds by default.", []string{"y", "x"}, []string{"seconds"}},
	),
	"ENVIRONMENT_DESKTOP": append(slices.Clone(sharedComputerActions),
		computerAction{"double_click", "Double clicks at the coordinate.", []string{"y", "x"}, nil},
		computerAction{"triple_click", "Triple clicks at the coordinate.", []string{"y", "x"}, nil},
		computerAction{"middle_click", "Middle clicks at the coordinate.", []string{"y", "x"}, nil},
		computerAction{"right_click", "Right clicks at the coordinate.", []string{"y", "x"}, nil},
		computerAction{"mouse_down", "Presses and holds the mouse button at the coordinate.", []string{"y", "x"}, nil},
		computerAction{"mouse_up", "Releases the mouse button at the coordinate.", []string{"y", "x"}, nil},
		computerAction{"move", "Moves the cursor to the specified position.", []string{"y", "x"}, nil},
		computerAction{"key_down", "Presses and holds the specified key.", []string{"key"}, nil},
		computerAction{"key_up", "Releases the specified key.", []string{"key"}, nil},
		computerAction{"hotkey", "Presses the specified key combination.", []string{"keys"}, nil},
		computerAction{"scroll", "Scrolls up, down, left, or right at a coordinate by a pixel distance.", []string{"y", "x", "direction"}, []string{"magnitude_in_pixels"}},
	),
}

// declaredComputerActions 把 mobile 与 desktop 环境的 Computer Use 改为声明同名的预置函数，上游的 Computer Use 只能用于 browser 环境
// 客户端已声明的同名函数与 excluded_predefined_functions 列出的函数不加入
func declaredComputerActions(tools Tools) Tools {
	if tools.ComputerUse == nil || computerActions[tools.ComputerUse.Environment] == nil {
		return tools
	}
	functions := slices.Clone(tools.Functions)
	for _, action := range computerActions[tools.ComputerUse.Environment] {
		if slices.Contains(tools.ComputerUse.ExcludedPredefinedFunctions, action.name) ||
			slices.ContainsFunc(tools.Functions, func(function FunctionDeclaration) bool { return function.Name == action.name }) {
			continue
		}
		properties := map[string]json.RawMessage{"intent": computerParameters["intent"]}
		for _, name := range slices.Concat(action.required, action.optional) {
			properties[name] = computerParameters[name]
		}
		schema := map[string]any{"type": "object", "properties": properties}
		if len(action.required) > 0 {
			schema["required"] = action.required
		}
		parameters, _ := json.Marshal(schema)
		functions = append(functions, FunctionDeclaration{Name: action.name, Description: action.description, Parameters: parameters})
	}
	tools.Functions, tools.ComputerUse = functions, nil
	return tools
}
