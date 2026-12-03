package camoufoxnative

import (
	"encoding/json"
	"regexp"
	"strings"
)

// buildAgencyFlagID 是官网前端决定 Build 对话走 agency（StreamRunAgentTask）还是旧接口（CodeAssistantOffline）的标志号
const buildAgencyFlagID = 45831005

// pageWIZScriptPattern 匹配官网页面以 application/json 脚本内联的 WIZ 数据
var pageWIZScriptPattern = regexp.MustCompile(`(?s)<script type="application/json"[^>]*>(\{.*?\})</script>`)

// pageTSDtVExpression 从官网页面读取 WIZ 数据中的 TSDtV 字符串，与官网前端读取 TSDtV 的方式相同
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

// BuildAgencyFromTSDtV 读取 TSDtV 中标志 45831005 的布尔取值，标志缺失或取值不是布尔时返回 nil
// TSDtV 以 %.@. 开头，其后是数组，root[0][0][1] 的每一项为 [标志号, null, 取值, ...]
func BuildAgencyFromTSDtV(tsdtv string) *bool {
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
		var id int64
		if len(flag) < 3 || json.Unmarshal(flag[0], &id) != nil || id != buildAgencyFlagID {
			continue
		}
		var value bool
		if json.Unmarshal(flag[2], &value) != nil {
			return nil
		}
		return &value
	}
	return nil
}

// BuildAgencyFromHTML 读取官网页面 HTML 内联的 WIZ 数据 TSDtV 中标志 45831005 的布尔取值，缺失或取值不是布尔时返回 nil
func BuildAgencyFromHTML(body []byte) *bool {
	for _, match := range pageWIZScriptPattern.FindAllSubmatch(body, -1) {
		var data struct {
			TSDtV string `json:"TSDtV"`
		}
		if json.Unmarshal(match[1], &data) == nil && data.TSDtV != "" {
			return BuildAgencyFromTSDtV(data.TSDtV)
		}
	}
	return nil
}
