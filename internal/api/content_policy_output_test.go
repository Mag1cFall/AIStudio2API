package api

import (
	"testing"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

// TestContentPolicyWithOutputProtocolProjection 验证 provider_<policy> 终态在各公开协议中保留正文、用量与内容过滤原因
func TestContentPolicyWithOutputProtocolProjection(t *testing.T) {
	var result generationResult
	for _, event := range []aistudio.Event{
		{Kind: aistudio.EventText, Part: aistudio.Part{Text: "已生成的部分正文"}},
		{Kind: aistudio.EventUsage, Usage: &aistudio.Usage{InputTokens: 42172, OutputTokens: 682, TotalTokens: 42854}},
		{Kind: aistudio.EventFinish, FinishReason: "provider_prohibited_content", FinishMessage: "PROHIBITED_CONTENT"},
	} {
		if err := result.apply(event); err != nil {
			t.Fatalf("result.apply(%v) failed: %v", event.Kind, err)
		}
	}

	// OpenAI Chat Completions 非流式响应保留正文、usage 与 content_filter 终态
	resp := buildChatCompletion("chatcmpl_test", 1700000000, "gemini-4-argon", []generationResult{result}, nil, mediaOutput{})
	choices, ok := resp["choices"].([]any)
	if !ok || len(choices) != 1 {
		t.Fatalf("unexpected choices: %#v", resp["choices"])
	}
	choice := choices[0].(map[string]any)
	if choice["finish_reason"] != "content_filter" {
		t.Fatalf("finish_reason = %v, want content_filter", choice["finish_reason"])
	}
	if choice["provider_finish_reason"] != "provider_prohibited_content" {
		t.Fatalf("provider_finish_reason = %v, want provider_prohibited_content", choice["provider_finish_reason"])
	}
	msg := choice["message"].(map[string]any)
	if msg["content"] != "已生成的部分正文" {
		t.Fatalf("message.content = %v, want 已生成的部分正文", msg["content"])
	}
	usage := resp["usage"].(map[string]any)
	if usage["completion_tokens"] != int64(682) || usage["total_tokens"] != int64(42854) {
		t.Fatalf("unexpected usage: %#v", usage)
	}

	// Anthropic Messages 映射为 refusal
	if stopReason, _ := anthropicStop(result.finishReason, false, ""); stopReason != "refusal" {
		t.Fatalf("anthropicStop = %q, want refusal", stopReason)
	}

	// Gemini GenerateContent 映射为原生枚举 PROHIBITED_CONTENT 并保留 finishMessage
	candidate := map[string]any{}
	setGeminiCandidateEnd(candidate, result)
	if candidate["finishReason"] != "PROHIBITED_CONTENT" {
		t.Fatalf("gemini finishReason = %v, want PROHIBITED_CONTENT", candidate["finishReason"])
	}
	if candidate["finishMessage"] != "PROHIBITED_CONTENT" {
		t.Fatalf("gemini finishMessage = %v, want PROHIBITED_CONTENT", candidate["finishMessage"])
	}
}
