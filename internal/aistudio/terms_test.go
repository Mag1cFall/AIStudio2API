package aistudio

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/Mag1cFall/AIStudio2API/internal/camoufoxnative"
)

// termsUpstream 是按官网规则校验 AcceptTerms 的本地上游：field 12 为绑定条款原文摘要的 proof 时回 200 与 []，否则回 403 协议错误码 7
type termsUpstream struct {
	bodies []string
}

func (u *termsUpstream) serve(rpc RPCRequest) *RPCResponse {
	u.bodies = append(u.bodies, string(rpc.Body))
	status, body := http.StatusForbidden, `[7,"The caller does not have permission"]`
	var request []any
	if json.Unmarshal(rpc.Body, &request) == nil && len(request) == 12 {
		binding := fmt.Sprintf("accept_terms %v %v 0 %v", orZero(request[2]), orZero(request[6]), orZero(request[8]))
		if request[11] == termsProof(binding) {
			status, body = http.StatusOK, `[]`
		}
	}
	return &RPCResponse{StatusCode: status, Header: http.Header{"Content-Type": {JSONProtobufContentType}}, Body: io.NopCloser(bytes.NewReader([]byte(body)))}
}

func orZero(value any) any {
	if value == nil {
		return 0
	}
	return value
}

// termsProof 返回本地上游接受的 proof：以 ! 开头，带绑定原文的十六进制 SHA-256
func termsProof(binding string) string {
	return fmt.Sprintf("!%x", sha256.Sum256([]byte(binding)))
}

func (u *termsUpstream) Do(_ context.Context, rpc RPCRequest) (*RPCResponse, error) {
	return u.serve(rpc), nil
}

func (u *termsUpstream) DoProtected(context.Context, GenerateRequest, RPCRequest) (*RPCResponse, error) {
	return nil, errors.New("unexpected GenerateContent")
}

// DoProtectedTerms 在 rpc.ProofAt 处写入绑定 binding 的 proof 后交给本地上游
func (u *termsUpstream) DoProtectedTerms(_ context.Context, binding string, rpc RPCRequest) (*RPCResponse, error) {
	body := append([]byte{}, rpc.Body[:rpc.ProofAt]...)
	body = append(body, `"`+termsProof(binding)+`"`...)
	rpc.Body = append(body, rpc.Body[rpc.ProofAt+len("null"):]...)
	return u.serve(rpc), nil
}

// TestAcceptTermsSendsBoundProof 未同意条款的账户按官网 onboarding 与条款对话框提交 12 个字段的 AcceptTerms，field 12 为绑定 "accept_terms <field 3> <field 7> <field 11> <field 9>" 的 proof
// GetLoggingContext 与官网请求体取自未同意条款的新账户在官网 onboarding 的现场
func TestAcceptTermsSendsBoundProof(t *testing.T) {
	for _, test := range []struct {
		name    string
		logging string
		want    string
	}{
		{"onboarding", `[0,"D",null,null,null,0,4,0,null,0,2,"US",null,0,1,null,null,0,1]`, `["users/me",null,4,null,null,1,1,null,5,null,null,"` + termsProof("accept_terms 4 1 0 5") + `"]`},
		{"dialog", `[0,"D",null,null,null,0,4,0,null,2,2,"US",null,0,1,null,null,0,1]`, `["users/me",null,4,null,null,1,1,null,1,null,null,"` + termsProof("accept_terms 4 1 0 1") + `"]`},
		{"no-extra-terms", `[0,"D",null,null,null,0,4,0,null,0,2,"US",null,0,0]`, `["users/me",null,4,null,null,1,null,null,5,null,null,"` + termsProof("accept_terms 4 0 0 5") + `"]`},
	} {
		t.Run(test.name, func(t *testing.T) {
			upstream := &termsUpstream{}
			client := NewClient(ClientOptions{Transport: upstream, Protected: upstream})
			if err := client.acceptTerms(context.Background(), "account", []byte(test.logging)); err != nil {
				t.Fatalf("acceptTerms: %v（上游收到 %q）", err, upstream.bodies)
			}
			if len(upstream.bodies) != 1 || upstream.bodies[0] != test.want {
				t.Fatalf("上游收到 %q，期望 [%s]", upstream.bodies, test.want)
			}
		})
	}
}

// TestAcceptTermsSkipsAcceptedAccount 已同意条款的账户不发送 AcceptTerms
func TestAcceptTermsSkipsAcceptedAccount(t *testing.T) {
	upstream := &termsUpstream{}
	client := NewClient(ClientOptions{Transport: upstream, Protected: upstream})
	if err := client.acceptTerms(context.Background(), "account", []byte(`[0,"D",null,null,null,1,4,0,null,2,2,"US",null,0,1]`)); err != nil {
		t.Fatal(err)
	}
	if len(upstream.bodies) != 0 {
		t.Fatalf("上游收到 %q，期望不发送", upstream.bodies)
	}
}

// acceptingPage 是上游对 AcceptTerms 返回 200 与 [] 的 SpiderMonkey 页面
type acceptingPage struct {
	*goWAARuntime
}

func (acceptingPage) SendProtected(context.Context, string, http.Header, protectedBody) (*camoufoxnative.ProtectedResponse, error) {
	return &camoufoxnative.ProtectedResponse{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {JSONProtobufContentType}}, Body: io.NopCloser(strings.NewReader("[]"))}, nil
}

// TestAcceptedTermsLoggingExtension 经 Worker 发送的 AcceptTerms 成功后页面不重新请求 GetLoggingContext，此后请求的 X-Goog-Ext-519733851-Bin 与官网同一页面一致
// 两组前后扩展头取自未同意条款的账户在官网 onboarding 同意前的 AcceptTerms 与同意后同一页面的 GenerateContent、CountTokens
func TestAcceptedTermsLoggingExtension(t *testing.T) {
	for _, test := range []struct {
		logging, before, after string
	}{
		{`[0,"RCH",1,null,null,0,4,0,null,0,1,"CH",null,0,1,null,null,0,1]`, "CAASA1JDSBgBMAA4BEAAUABYAWICQ0hwAHgBkAEAmAEB", "CAASA1JDSBgBMAE4BEAAUARYAWICQ0hwAXgBkAEAmAEB"},
		{`[0,"D",null,null,null,0,4,0,null,0,2,"MY",null,0,1,null,null,0,1]`, "CAASAUQwADgEQABQAFgCYgJNWXAAeAGQAQCYAQE=", "CAASAUQwATgEQABQBFgCYgJNWXABeAGQAQCYAQE="},
	} {
		logging, err := newPageLogging([]byte(test.logging))
		if err != nil {
			t.Fatal(err)
		}
		runtime := &goWAARuntime{headers: http.Header{}}
		runtime.logging.Store(logging)
		worker := &NativeWorker{runtime: acceptingPage{runtime}}
		headers, _ := worker.ProtocolHeaders(context.Background(), "")
		if got := headers.Get("X-Goog-Ext-519733851-Bin"); got != test.before {
			t.Fatalf("同意前扩展头 %s，期望 %s", got, test.before)
		}
		response, err := worker.SendProtected(context.Background(), ProtectedRequest{URL: makerSuiteRPCURL + "AcceptTerms", Headers: headers, Body: []byte(`["users/me"]`), Proof: "!proof"})
		if err != nil {
			t.Fatal(err)
		}
		response.Body.Close()
		headers, _ = worker.ProtocolHeaders(context.Background(), "")
		if got := headers.Get("X-Goog-Ext-519733851-Bin"); got != test.after {
			t.Fatalf("同意后扩展头 %s，期望 %s", got, test.after)
		}
		if request, _, err := acceptTermsBody(runtime.PageCatalog().Logging); err != nil || request != nil {
			t.Fatalf("同意后的日志上下文仍需同意条款：%v %v", request, err)
		}
	}
}

// TestTermsFollowLoggingExtensions 同意条款后各阶段的 X-Goog-Ext-519733851-Bin 与官网同一页面一致
// 期望值取自官网 onboarding 现场：AcceptTerms、官网同意后立即发出的 UpdateUserPreferences 等三条、写入条款版本之后的请求，
// 以及日志上下文 field 1 为真的账户列出带结算账户的项目详情之后的 ListCloudApiKeys
func TestTermsFollowLoggingExtensions(t *testing.T) {
	for _, test := range []struct {
		logging, before, issued, accepted, billed string
	}{
		{`[0,"B",null,null,null,0,4,0,null,0,3,"JP",null,0,1,null,null,0,1]`, "CAASAUIwADgEQABQAFgDYgJKUHAAeAGQAQCYAQE=", "CAASAUIwATgEQABQAFgDYgJKUHABeAGQAQCYAQE=", "CAASAUIwATgEQABQBFgDYgJKUHABeAGQAQCYAQE=", ""},
		{`[1,"L",null,null,null,0,4,0,null,0,null,"JP",null,0,1,null,null,0,1]`, "CAESAUwwADgEQABQAGICSlBwAHgBkAEAmAEB", "CAESAUwwATgEQABQAGICSlBwAXgBkAEAmAEB", "CAESAUwwATgEQABQBGICSlBwAXgBkAEAmAEB", "CAASAUIwATgEQABQBFgDYgJKUHABeAGQAQCYAQE="},
	} {
		encode := func(body []byte) string {
			if body == nil {
				return ""
			}
			logging, err := newPageLogging(body)
			if err != nil {
				t.Fatal(err)
			}
			return logging.extension
		}
		accepted := acceptedLoggingContext([]byte(test.logging))
		for name, pair := range map[string][2]string{
			"同意前":     {encode([]byte(test.logging)), test.before},
			"同意后立即":   {encode(issuedLoggingContext([]byte(test.logging))), test.issued},
			"写入条款版本后": {encode(accepted), test.accepted},
			"发现结算账户后": {encode(billedLoggingContext(accepted)), test.billed},
		} {
			if pair[0] != pair[1] {
				t.Errorf("%s %s 扩展头 %s，期望 %s", test.logging, name, pair[0], pair[1])
			}
		}
	}
}

// TestBilledProject 官网列出的已导入项目详情中有项目关联结算账户时为真，page size 6 的列表不带结算账户名
func TestBilledProject(t *testing.T) {
	details := `[[["projects/100000000001","sample-project-1",null,["billingAccounts/000000-000000-000001",1,null,5],null,50],["projects/100000000002","gen-lang-client-0000000001","Default Gemini Project",[],1,20]]]`
	listed := `[[["projects/100000000001","sample-project-1",null,[null,null,null,5],null,50],["projects/100000000002","gen-lang-client-0000000001","Default Gemini Project",[],1,20]]]`
	if !billedProject([]byte(details)) || billedProject([]byte(listed)) {
		t.Fatal("结算账户判断与官网不一致")
	}
	if names := cloudProjectNames([]byte(listed)); !slices.Equal(names, []string{"projects/100000000001", "projects/100000000002"}) {
		t.Fatalf("项目名 %v", names)
	}
	imported := `[null,null,null,null,[["projects/100000000001"],["projects/100000000002",1],["projects/100000000003"]]]`
	if names, err := importedProjectNames([]byte(imported)); err != nil || !slices.Equal(names, []string{"projects/100000000001", "projects/100000000002", "projects/100000000003"}) {
		t.Fatalf("已导入项目名 %v %v", names, err)
	}
}

// TestImportedProjectNames ListImportedProjects 响应明确没有项目时为空列表，响应无法按官网结构解析时返回错误而不当作没有项目
func TestImportedProjectNames(t *testing.T) {
	for _, raw := range []string{`[]`, `[null,null,null,null,[]]`} {
		if names, err := importedProjectNames([]byte(raw)); err != nil || len(names) != 0 {
			t.Errorf("%s 的已导入项目 %v %v，期望空列表", raw, names, err)
		}
	}
	for _, raw := range []string{`null`, `<html></html>`, `{"projects":[]}`, `[null,null,null,null,"projects/100000000001"]`, `[null,null,null,null,[{"name":"projects/100000000001"}]]`, `[null,null,null,null,[[100000000001]]]`} {
		if names, err := importedProjectNames([]byte(raw)); err == nil {
			t.Errorf("%s 的已导入项目 %v，期望解析错误", raw, names)
		}
	}
}

// TestTermsKeysFollowDetails 与官网页面一样，onboarding 列出 API key 时只带已取得详情的已导入项目，详情请求失败时不列出 API key
func TestTermsKeysFollowDetails(t *testing.T) {
	for _, test := range []struct {
		details string
		keys    [][]string
	}{
		{"", nil},
		{`[[["projects/100000000002","sample-project-2",null,[],1,20]]]`, [][]string{{"projects/100000000002"}}},
		{`[[["projects/100000000001","sample-project-1",null,[],1,20],["projects/100000000002","sample-project-2",null,[],1,20]]]`, [][]string{{"projects/100000000001", "projects/100000000002"}}},
	} {
		synctest.Test(t, func(t *testing.T) {
			var keys [][]string
			projects := &termsProjects{onboarding: true, details: map[string]bool{}, send: func(context.Context, string, any) []byte {
				if test.details == "" {
					return nil
				}
				return []byte(test.details)
			}, protected: func(_ context.Context, method string, body []any, _ int, _ string) ([]byte, error) {
				if method != "ListCloudApiKeys" {
					t.Fatalf("受保护请求 %s", method)
				}
				keys = append(keys, body[3].([]string))
				return []byte(`[]`), nil
			}}
			projects.loaded(t.Context(), []string{"projects/100000000001", "projects/100000000002"})
			if !slices.EqualFunc(keys, test.keys, slices.Equal) {
				t.Errorf("详情 %q 之后列出 API key 的项目 %v，期望 %v", test.details, keys, test.keys)
			}
		})
	}
}
