package aistudio

import (
	"net/http"
	"testing"
	"time"
)

func TestAssistantQuotaDetection(t *testing.T) {
	for _, msg := range []string{
		"Quota exceeded. Please try again later.",
		"You exceeded your current quota, please check your plan.",
		"Resource has been exhausted (e.g. check quota).",
		"RESOURCE_EXHAUSTED",
		"You have reached your usage limit.",
		"Rate limit exceeded.",
		"Too many requests, please slow down.",
	} {
		if !assistantQuotaMessage(msg) {
			t.Errorf("expected quota match for %q", msg)
		}
	}
	for _, msg := range []string{
		"Internal error encountered.",
		"Model failed to generate response.",
		"Your account must be verified before it can continue using the Gemini API.",
	} {
		if assistantQuotaMessage(msg) {
			t.Errorf("unexpected quota match for %q", msg)
		}
	}
	for _, reason := range []string{"RESOURCE_EXHAUSTED", "QUOTA_EXCEEDED", "RATE_LIMIT_EXCEEDED"} {
		if !assistantQuotaReason(reason) {
			t.Errorf("expected quota reason match for %q", reason)
		}
	}
	for _, reason := range []string{"ACCOUNT_VERIFICATION_REQUIRED", "INTERNAL", ""} {
		if assistantQuotaReason(reason) {
			t.Errorf("unexpected quota reason match for %q", reason)
		}
	}
}

func TestAssistantQuotaErrorTriggersCooldown(t *testing.T) {
	now := time.Date(2026, 12, 10, 2, 0, 0, 0, time.UTC)
	err := &RPCError{
		Method:     assistantStreamMethod,
		StatusCode: http.StatusTooManyRequests,
		Code:       8,
		Message:    "生成步骤失败: Quota exceeded. Please try again later.",
	}
	cooldown, ok := QuotaCooldownForError(err, now)
	if !ok {
		t.Fatalf("expected quota cooldown for assistant 429 error")
	}
	if !cooldown.Escalate || cooldown.Global {
		t.Fatalf("expected per-model escalating cooldown, got %+v", cooldown)
	}
	if regenerable(t.Context(), err, nil, false) {
		t.Fatalf("assistant 429 quota error should not trigger same-account regeneration")
	}
}
