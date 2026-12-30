package aistudio

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	// termsDialogSource 是官网条款对话框提交 AcceptTerms 时的 field 9 来源值
	termsDialogSource = 1
	// termsOnboardingSource 是官网 onboarding 表单提交 AcceptTerms 时的 field 9 来源值
	termsOnboardingSource = 5
	// termsFollowDelay 是官网 AcceptTerms 返回到同时发出 UpdateUserPreferences、ListImportedProjects 与 ListCloudProjects 的间隔
	termsFollowDelay = 550 * time.Millisecond
	// termsDetailsDelay 是官网 ListImportedProjects 返回到按项目名列出云项目详情的间隔
	termsDetailsDelay = 450 * time.Millisecond
	// termsImportDelay 是官网 onboarding 列出云项目返回到 ImportProjects 的间隔
	termsImportDelay = 530 * time.Millisecond
	// termsImportPageSize 是官网 onboarding 列出云项目的 page size，返回 1 到 termsImportPageSize-1 个时全部导入
	termsImportPageSize = 6
	// termsProjectName 是官网为没有项目的账户新建的默认项目名称
	termsProjectName = "Default Gemini Project"
)

// termsFollower 是同意条款后照官网在页面上发送随后请求的 workerRuntime
type termsFollower interface {
	followTerms(onboarding bool, issued string, protected termsProtectedRPC, done func())
}

// termsProtectedRPC 经账户 WAA 运行时发送带 proof 的 MakerSuite RPC 并返回响应正文
// proof 写入 1-based 的 field，摘要取 binding 的 SHA-256；认证失败时不续签，与官网页面一样放弃随后的请求
type termsProtectedRPC func(ctx context.Context, method string, body []any, field int, binding string) ([]byte, error)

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

// followTerms 按 docs/protocol.md「条款同意」在后台发送官网 AcceptTerms 成功后同一页面的请求，onboarding 为 AcceptTerms 来源取 termsOnboardingSource
// issued 是官网同意后、写入 field 10 前的 X-Goog-Ext-519733851-Bin，UpdateUserPreferences、ListImportedProjects 与 page size 6 的 ListCloudProjects 带它，此后的请求带页面当前值
// done 在全部请求结束或页面已关闭时调用一次
func (runtime *goWAARuntime) followTerms(onboarding bool, issued string, protected termsProtectedRPC, done func()) {
	apiKey, visitID := runtime.headers.Get("x-goog-api-key"), runtime.headers.Get("x-aistudio-visit-id")
	sendWith := func(ctx context.Context, extension string, method string, body any) []byte {
		data, _ := json.Marshal(body)
		response, _ := runtime.sendPageRPC(ctx, apiKey, visitID, extension, pageRPC{method, string(data)})
		return response
	}
	projects := &termsProjects{runtime: runtime, onboarding: onboarding, protected: protected, details: map[string]bool{}, send: func(ctx context.Context, method string, body any) []byte {
		return sendWith(ctx, runtime.currentLoggingExtension(), method, body)
	}}
	started := runtime.startBackground(nil, func(bg context.Context) {
		defer done()
		pauseContext(bg, termsFollowDelay)
		var group sync.WaitGroup
		group.Go(func() { sendWith(bg, issued, "UpdateUserPreferences", json.RawMessage(welcomeSeenPreference)) })
		group.Go(func() {
			imported := sendWith(bg, issued, "ListImportedProjects", []any{})
			if imported == nil {
				return
			}
			names, err := importedProjectNames(imported)
			if err != nil {
				slog.Warn("同意条款后列出已导入项目失败", "error", err)
				return
			}
			projects.loaded(bg, names)
		})
		if onboarding {
			group.Go(func() {
				names := cloudProjectNames(sendWith(bg, issued, "ListCloudProjects", []any{termsImportPageSize}))
				if len(names) > 0 && len(names) < termsImportPageSize {
					pauseContext(bg, termsImportDelay)
					projects.imported(bg, projects.send(bg, "ImportProjects", []any{names}))
				}
			})
		}
		group.Wait()
	})
	if !started {
		done()
	}
}

// termsProjects 是官网页面同意条款后维护的已导入项目列表与项目详情缓存，names 与 details 归 mu
type termsProjects struct {
	runtime    *goWAARuntime
	onboarding bool
	protected  termsProtectedRPC
	send       func(context.Context, string, any) []byte
	mu         sync.Mutex
	// names 是官网页面当前的已导入项目名，ListImportedProjects 与 ImportProjects 返回时更新
	names []string
	// details 是已取得详情的项目名
	details map[string]bool
}

// loaded 记下 ListImportedProjects 返回的已导入项目：没有时新建默认项目，有时列出详情，onboarding 时再列出已取得详情的项目的 API key
func (projects *termsProjects) loaded(ctx context.Context, names []string) {
	projects.mu.Lock()
	projects.names = names
	projects.mu.Unlock()
	if len(names) == 0 {
		projects.createDefault(ctx)
		return
	}
	pauseContext(ctx, termsDetailsDelay)
	projects.keys(ctx, projects.list(ctx, names, false))
}

// imported 记下 ImportProjects 返回的项目：其中此前未导入的项目带 field 7 列出详情，同时按更新后的已导入项目列出尚无详情的项目，返回后 onboarding 时再列出已取得详情的项目的 API key
func (projects *termsProjects) imported(ctx context.Context, response []byte) {
	var root []any
	if json.Unmarshal(response, &root) != nil {
		return
	}
	names := projectEntryNames(valueAt(root, 1))
	projects.mu.Lock()
	known := projects.names
	merged := append(slices.Clone(names), slices.DeleteFunc(slices.Clone(known), func(name string) bool { return slices.Contains(names, name) })...)
	projects.names = merged
	projects.mu.Unlock()
	fresh := slices.DeleteFunc(slices.Clone(names), func(name string) bool { return slices.Contains(known, name) })
	if len(fresh) == 0 {
		return
	}
	var group sync.WaitGroup
	group.Go(func() { projects.list(ctx, fresh, true) })
	group.Go(func() { projects.keys(ctx, projects.list(ctx, merged, false)) })
	group.Wait()
}

// list 列出 names 中尚未取得详情的项目详情，flagged 为真时带官网新导入项目的 field 7，返回 names 中已取得详情的项目；没有要列出的项目时返回 nil
// 与官网页面一样，详情请求失败的项目不在返回值中；详情中有项目关联结算账户时照官网改写页面日志上下文
func (projects *termsProjects) list(ctx context.Context, names []string, flagged bool) []string {
	projects.mu.Lock()
	missing := slices.DeleteFunc(slices.Clone(names), func(name string) bool { return projects.details[name] })
	projects.mu.Unlock()
	if len(missing) == 0 {
		return nil
	}
	body := []any{nil, nil, nil, 1, nil, missing}
	if flagged {
		body = append(body, 1)
	}
	response := projects.send(ctx, "ListCloudProjects", body)
	projects.mu.Lock()
	for _, name := range cloudProjectNames(response) {
		projects.details[name] = true
	}
	listed := slices.DeleteFunc(slices.Clone(names), func(name string) bool { return !projects.details[name] })
	projects.mu.Unlock()
	if billedProject(response) {
		projects.runtime.billedProject()
	}
	return listed
}

// keys 在 onboarding 时以带 proof 的 ListCloudApiKeys 列出 names 的 API key，names 为空时不发送
func (projects *termsProjects) keys(ctx context.Context, names []string) {
	if !projects.onboarding || len(names) == 0 {
		return
	}
	if _, err := projects.protected(ctx, "ListCloudApiKeys", []any{100, nil, 1, names, nil}, 5, strings.Join(slices.Sorted(slices.Values(names)), ",")); err != nil {
		slog.Warn("同意条款后列出 API key 失败", "error", err)
	}
}

// createDefault 照官网为没有已导入项目的账户新建默认云项目
func (projects *termsProjects) createDefault(ctx context.Context) {
	if _, err := projects.protected(ctx, "CreateCloudProject", []any{nil, termsProjectName, 1}, 1, ""); err != nil {
		slog.Warn("同意条款后新建默认云项目失败", "error", err)
	}
}

// importedProjectNames 返回 ListImportedProjects 响应 field 5 中各项 field 1 的项目名，field 5 为空时返回空列表，响应不是这一结构时返回错误
// 与官网解码一致，根值须为数组，null 也是错误
func importedProjectNames(raw []byte) ([]string, error) {
	value, err := decodeJSONValue(raw)
	if err != nil {
		return nil, withMethod(err, "ListImportedProjects")
	}
	if isJSONNull(value) {
		return nil, &ProtocolEvidenceError{Method: "ListImportedProjects", Path: "$", Detail: "期望数组", Raw: cloneEvidence(value, value)}
	}
	root, err := rawArray(value, "$", value)
	if err != nil {
		return nil, withMethod(err, "ListImportedProjects")
	}
	names := []string{}
	if isJSONNull(rawAt(root, 4)) {
		return names, nil
	}
	entries, err := rawArray(root[4], "$[4]", value)
	if err != nil {
		return nil, withMethod(err, "ListImportedProjects")
	}
	for index, entry := range entries {
		path := fmt.Sprintf("$[4][%d]", index)
		item, err := rawArray(entry, path, value)
		if err != nil {
			return nil, withMethod(err, "ListImportedProjects")
		}
		name, err := rawString(rawAt(item, 0), path+"[0]", value)
		if err != nil {
			return nil, withMethod(err, "ListImportedProjects")
		}
		names = append(names, name)
	}
	return names, nil
}

// projectEntryNames 返回 ImportProjects 响应 field 2 中各项 field 1 的项目名
func projectEntryNames(list any) []string {
	entries, _ := list.([]any)
	names := []string{}
	for _, entry := range entries {
		item, _ := entry.([]any)
		if name, _ := valueAt(item, 0).(string); name != "" {
			names = append(names, name)
		}
	}
	return names
}

// cloudProjectNames 返回 ListCloudProjects 响应中的项目名
func cloudProjectNames(raw []byte) []string {
	names := []string{}
	for _, row := range nestedRows(raw) {
		if name, _ := valueAt(row, 0).(string); name != "" {
			names = append(names, name)
		}
	}
	return names
}

// billedProject 判断 ListCloudProjects 详情中是否有项目关联了结算账户且结算状态不为 2
// 项目 field 4 为结算信息：field 1 为结算账户名，field 2 为状态
func billedProject(raw []byte) bool {
	for _, row := range nestedRows(raw) {
		billing, _ := valueAt(row, 3).([]any)
		name, _ := valueAt(billing, 0).(string)
		if state, _ := valueAt(billing, 1).(float64); name != "" && state != 2 {
			return true
		}
	}
	return false
}

// billedLoggingContext 返回官网在已导入项目中发现结算账户后在页内改写的 GetLoggingContext 响应，field 1 不为真时返回 nil
// field 1 置 false、field 2 置 "B"、field 11 置 3
func billedLoggingContext(raw []byte) []byte {
	var root []json.RawMessage
	if json.Unmarshal(raw, &root) != nil || len(root) == 0 {
		return nil
	}
	if first := string(root[0]); first != "true" && first != "1" {
		return nil
	}
	for len(root) < 11 {
		root = append(root, json.RawMessage("null"))
	}
	root[0], root[1], root[10] = json.RawMessage("false"), json.RawMessage(`"B"`), json.RawMessage("3")
	body, err := json.Marshal(root)
	if err != nil {
		return nil
	}
	return body
}

// acceptedLoggingContext 返回官网 AcceptTerms 成功后在页内改写的 GetLoggingContext 响应，无需同意时返回 nil
// field 6 置 true；请求带 field 7（日志上下文 field 15）时 field 14 置 true；field 10 为空或 0 时置为 field 7 的条款版本
func acceptedLoggingContext(raw []byte) []byte {
	return termsLoggingContext(raw, true)
}

// issuedLoggingContext 返回官网 AcceptTerms 成功后、写入 field 10 之前的 GetLoggingContext 响应，无需同意时返回 nil
func issuedLoggingContext(raw []byte) []byte {
	return termsLoggingContext(raw, false)
}

// termsLoggingContext 按 acceptedLoggingContext 改写 GetLoggingContext 响应，version 为假时不写 field 10
func termsLoggingContext(raw []byte, version bool) []byte {
	request, _, err := acceptTermsBody(raw)
	var root []json.RawMessage
	if err != nil || request == nil || json.Unmarshal(raw, &root) != nil {
		return nil
	}
	for len(root) < 14 {
		root = append(root, json.RawMessage("null"))
	}
	root[5] = json.RawMessage("true")
	if request[6] != nil {
		root[13] = json.RawMessage("true")
	}
	if version && request[8] == termsOnboardingSource {
		root[9] = root[6]
	}
	body, err := json.Marshal(root)
	if err != nil {
		return nil
	}
	return body
}
