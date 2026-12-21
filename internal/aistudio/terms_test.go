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
	"testing"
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
