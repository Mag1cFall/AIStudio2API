package aistudio

import (
	"encoding/json"
	"testing"
	"time"
)

// TestEncodeFunctionDeclaration_MCPEdgeSchemas 验证真实 MCP 工具 Schema（空 type 数组、单值/多值 type 数组、Draft-07 元组 items 等）不会以 400 失败
func TestEncodeFunctionDeclaration_MCPEdgeSchemas(t *testing.T) {
	cases := []struct {
		name   string
		schema string
	}{
		{"empty_type_array_root", `{"type":"object","properties":{"payload":{"type":[]}}}`},
		{"empty_type_array_with_unknown_keyword", `{"type":"object","properties":{"payload":{"type":[],"exclusiveMaximum":10}}}`},
		{"single_type_array_with_unknown_keyword", `{"type":"object","properties":{"count":{"type":["integer","null"],"exclusiveMaximum":10}}}`},
		{"multi_type_array_with_unknown_keyword", `{"type":"object","properties":{"id":{"type":["string","integer","null"],"exclusiveMaximum":10}}}`},
		{"draft07_tuple_items", `{"type":"object","properties":{"coords":{"type":"array","items":[{"type":"number"},{"type":"number"}],"minItems":2}}}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			decl := FunctionDeclaration{
				Name:        "mcp_tool_" + tc.name,
				Description: "MCP tool schema regression test",
				Parameters:  json.RawMessage(tc.schema),
			}
			wire, err := encodeFunctionDeclaration(decl)
			if err != nil {
				t.Fatalf("encodeFunctionDeclaration(%s) failed: %v", tc.name, err)
			}
			if len(wire) < 3 {
				t.Fatalf("unexpected wire declaration: %#v", wire)
			}
			params, ok := wire[2].([]any)
			if !ok || len(params) == 0 || schemaWireNeedsBuild(params) {
				t.Fatalf("invalid playground schema wire: %#v", wire[2])
			}
		})
	}
}

// TestQuotaAndAuthHardening 验证额度分类优先级、多单位重置解析、空凭证/同名最新 Cookie 寿命与拒绝字节边界
func TestQuotaAndAuthHardening(t *testing.T) {
	now := time.Unix(1_700_000_000, 0).UTC()
	errPlanWithDelay := &RPCError{
		StatusCode:   429,
		Code:         8,
		Message:      "You have reached your usage limit. Please try again later.",
		PerUserQuota: true,
		RetryDelay:   90 * time.Second,
	}
	cd, ok := QuotaCooldownForError(errPlanWithDelay, now)
	if !ok {
		t.Fatal("expected quota cooldown for 429")
	}
	if cd.Kind != PlanLimitKind {
		t.Fatalf("expected kind %q even when RetryDelay > 0, got %q", PlanLimitKind, cd.Kind)
	}
	if !cd.Until.Equal(now.Add(90 * time.Second)) {
		t.Fatalf("expected RetryDelay deadline, got %v", cd.Until)
	}

	errMultiUnitReset := &RPCError{
		StatusCode: 429,
		Code:       8,
		Message:    "You have reached your usage limit; resets in 1 day, 2 hours and 30 seconds",
	}
	cdMulti, ok := QuotaCooldownForError(errMultiUnitReset, now)
	if !ok || cdMulti.Kind != PlanLimitKind {
		t.Fatalf("expected plan limit cooldown, got %#v", cdMulti)
	}
	wantMulti := now.Add(26*time.Hour + 30*time.Second)
	if !cdMulti.Until.Equal(wantMulti) {
		t.Fatalf("expected %v, got %v", wantMulti, cdMulti.Until)
	}

	errZeroWithReset := &RPCError{
		StatusCode: 429,
		Code:       8,
		Message:    "Quota exceeded for metric: limit: 0, resets in 5 minutes",
	}
	cdZero, ok := QuotaCooldownForError(errZeroWithReset, now)
	if !ok || cdZero.Kind != "无配额" {
		t.Fatalf("expected zero quota kind to be preserved, got %#v", cdZero)
	}

	var partial CooldownState
	partial.RejectedUntil = now.Add(5 * time.Minute)
	if partial.rejects(128, now) {
		t.Fatal("zero RejectedSize must not reject valid payloads")
	}
	partial.RejectedSize = 100
	if partial.rejects(0, now) {
		t.Fatal("unknown zero request size must not be rejected")
	}

	var st StorageState
	if got := st.BoundCookieLifetime(BoundSession{}, now); got != 0 {
		t.Fatalf("empty BoundSession credentials must return 0 lifetime, got %v", got)
	}
	st.Cookies = []StateCookie{
		{Name: "__Secure-1PSIDRTS", Domain: ".google.com", Path: "/", Value: "fresh", Expires: float64(now.Add(30 * time.Minute).Unix())},
		{Name: "__Secure-1PSIDRTS", Domain: ".google.com", Path: "/expired", Value: "old", Expires: float64(now.Add(-5 * time.Minute).Unix())},
	}
	if got := st.BoundCookieLifetime(BoundSession{Credentials: []string{"__Secure-1PSIDRTS"}}, now); got < 29*time.Minute {
		t.Fatalf("expected fresh cookie lifetime to win over stale duplicate, got %v", got)
	}
}
