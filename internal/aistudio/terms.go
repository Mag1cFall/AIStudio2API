package aistudio

import (
	"fmt"
	"strings"
)

const (
	// termsDialogSource 是官网条款对话框提交 AcceptTerms 时的 field 9 来源值
	termsDialogSource = 1
	// termsOnboardingSource 是官网 onboarding 表单提交 AcceptTerms 时的 field 9 来源值
	termsOnboardingSource = 5
)

// acceptTermsBody 按 docs/protocol.md「条款同意」检查 GetLoggingContext 响应，返回不订阅邮件的 AcceptTerms 请求数组与 proof 绑定原文
// 无需同意时返回 nil；请求数组的 field 12 留给 proof
// GetLoggingContext 响应下标（field N 对应 N-1）：
//   - [5] (field 6)：是否已同意条款；为空或为 true 时无需提交
//   - [6] (field 7)：主条款版本号；为空时不触发，非 0 时复制到 AcceptTerms [2] (field 3)
//   - [9] (field 10)：onboarding 状态；为空或 0 时来源取 termsOnboardingSource，否则取 termsDialogSource
//   - [14] (field 15)：附加条款版本号；非 0 时复制到 AcceptTerms [6] (field 7)
func acceptTermsBody(raw []byte) ([]any, string, error) {
	value, err := decodeJSONValue(raw)
	if err != nil {
		return nil, "", withMethod(err, "GetLoggingContext")
	}
	root, err := rawArray(value, "$", value)
	if err != nil {
		return nil, "", withMethod(err, "GetLoggingContext")
	}
	if isJSONNull(rawAt(root, 5)) || isJSONNull(rawAt(root, 6)) {
		return nil, "", nil
	}
	accepted, err := rawBool(root[5], "$[5]", value)
	if err != nil {
		return nil, "", withMethod(err, "GetLoggingContext")
	}
	if accepted {
		return nil, "", nil
	}
	// AcceptTerms 请求槽位（field N 对应 N-1）：
	// [0]="users/me"，[2]=field 7，[3..4] 邮件订阅留空，[5]=1，[6]=field 15，[8]=来源，[10] 版本留空，[11]=proof
	request := []any{"users/me", nil, nil, nil, nil, 1, nil, nil, termsDialogSource, nil, nil, nil}
	for _, field := range []struct{ source, target int }{{6, 2}, {14, 6}} {
		if isJSONNull(rawAt(root, field.source)) {
			continue
		}
		number, err := rawInt64(root[field.source], fmt.Sprintf("$[%d]", field.source), value)
		if err != nil {
			return nil, "", withMethod(err, "GetLoggingContext")
		}
		if number != 0 {
			request[field.target] = number
		}
	}
	onboarded := rawAt(root, 9)
	if isJSONNull(onboarded) {
		request[8] = termsOnboardingSource
	} else if version, err := rawInt64(onboarded, "$[9]", value); err != nil {
		return nil, "", withMethod(err, "GetLoggingContext")
	} else if version == 0 {
		request[8] = termsOnboardingSource
	}
	return request, acceptTermsBinding(request), nil
}

// acceptTermsBinding 返回官网 AcceptTerms 的 proof 绑定原文 "accept_terms <field 3> <field 7> <field 11> <field 9>"，省略的字段写 0
func acceptTermsBinding(request []any) string {
	values := make([]string, 0, 4)
	for _, index := range []int{2, 6, 10, 8} {
		value := request[index]
		if value == nil {
			value = 0
		}
		values = append(values, fmt.Sprint(value))
	}
	return "accept_terms " + strings.Join(values, " ")
}
