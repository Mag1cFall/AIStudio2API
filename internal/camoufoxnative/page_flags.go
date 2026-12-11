package camoufoxnative

import (
	"encoding/json"
	"regexp"
	"strings"
)

// buildAgencyFlagID 是官网前端决定 Build 对话走 agency（StreamRunAgentTask）还是旧接口（CodeAssistantOffline）的标志号
const buildAgencyFlagID = 45831005

// interactionModelsFlagID 是官网前端为目录中没有 field 79 的模型补上 Interaction 选路的模型名单标志号
const interactionModelsFlagID = 45898955

// interactionBackgroundFlagID 是名单中的模型是否走后台任务的标志号
const interactionBackgroundFlagID = 45898956

// defaultPromptModelFlagID 是官网新对话页没有用户偏好时选用的默认对话模型标志号
const defaultPromptModelFlagID = 45863024

var pageWIZScriptPattern = regexp.MustCompile(`(?s)<script type="application/json"[^>]*>(\{.*?\})</script>`)

const pageTSDtVExpression = `(() => {
  if (window.WIZ_global_data && typeof window.WIZ_global_data.TSDtV === "string") return window.WIZ_global_data.TSDtV;
  for (const script of document.querySelectorAll('script[type="application/json"]')) {
    try {
      const data = JSON.parse(script.textContent || "");
      if (data && typeof data.TSDtV === "string") return data.TSDtV;
    } catch {}
  }
  return "";
})()`

// pageFlag 返回 TSDtV 中标志 id 的条目，没有该标志时为 nil
// TSDtV 以 %.@. 开头，其后是数组，root[0][0][1] 的每一项为 [标志号, null, 布尔取值, null, 字符串取值, null, 键名, [消息取值]]
func pageFlag(tsdtv string, id int64) []json.RawMessage {
	rest, ok := strings.CutPrefix(strings.TrimSpace(tsdtv), "%.@.")
	if !ok {
		return nil
	}
	var root [][][]json.RawMessage
	if json.Unmarshal([]byte("["+rest), &root) != nil || len(root) == 0 || len(root[0]) == 0 || len(root[0][0]) < 2 {
		return nil
	}
	var flags [][]json.RawMessage
	if json.Unmarshal(root[0][0][1], &flags) != nil {
		return nil
	}
	for _, flag := range flags {
		var flagID int64
		if len(flag) >= 3 && json.Unmarshal(flag[0], &flagID) == nil && flagID == id {
			return flag
		}
	}
	return nil
}

func pageTSDtV(body []byte) string {
	for _, match := range pageWIZScriptPattern.FindAllSubmatch(body, -1) {
		var data struct {
			TSDtV string `json:"TSDtV"`
		}
		if json.Unmarshal(match[1], &data) == nil && data.TSDtV != "" {
			return data.TSDtV
		}
	}
	return ""
}

// BuildAgencyFromTSDtV 读取 TSDtV 中标志 45831005 的布尔取值，标志缺失或取值不是布尔时返回 nil
func BuildAgencyFromTSDtV(tsdtv string) *bool {
	flag := pageFlag(tsdtv, buildAgencyFlagID)
	var value bool
	if flag == nil || json.Unmarshal(flag[2], &value) != nil {
		return nil
	}
	return &value
}

// InteractionModelsFromTSDtV 读取 TSDtV 中标志 45898955 的模型名（models/<ID>）与标志 45898956 的布尔取值
// 名单缺失时返回 nil
func InteractionModelsFromTSDtV(tsdtv string) ([]string, bool) {
	flag := pageFlag(tsdtv, interactionModelsFlagID)
	if len(flag) < 8 {
		return nil, false
	}
	var values []string
	var message [][]string
	if json.Unmarshal(flag[7], &values) != nil || len(values) == 0 || json.Unmarshal([]byte(values[0]), &message) != nil || len(message) == 0 {
		return nil, false
	}
	var background bool
	if flag := pageFlag(tsdtv, interactionBackgroundFlagID); flag != nil {
		_ = json.Unmarshal(flag[2], &background)
	}
	return message[0], background
}

// DefaultPromptModelFromTSDtV 读取 TSDtV 中标志 45863024 的默认对话模型名（models/<ID>），缺失或非字符串时为空
func DefaultPromptModelFromTSDtV(tsdtv string) string {
	flag := pageFlag(tsdtv, defaultPromptModelFlagID)
	if len(flag) < 5 {
		return ""
	}
	var value string
	if json.Unmarshal(flag[4], &value) != nil {
		return ""
	}
	return strings.TrimSpace(value)
}

// BuildAgencyFromHTML 从官网页面 HTML 内联的 TSDtV 中读取标志 45831005，缺失或非布尔时返回 nil
func BuildAgencyFromHTML(body []byte) *bool {
	return BuildAgencyFromTSDtV(pageTSDtV(body))
}

// InteractionModelsFromHTML 从官网页面 HTML 内联的 TSDtV 中读取标志 45898955 的模型名单与标志 45898956 的布尔取值
func InteractionModelsFromHTML(body []byte) ([]string, bool) {
	return InteractionModelsFromTSDtV(pageTSDtV(body))
}

// DefaultPromptModelFromHTML 从官网页面 HTML 内联的 TSDtV 中读取标志 45863024 的默认对话模型名（models/<ID>）
func DefaultPromptModelFromHTML(body []byte) string {
	return DefaultPromptModelFromTSDtV(pageTSDtV(body))
}
