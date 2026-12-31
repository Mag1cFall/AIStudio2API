package aistudio

import "testing"

// TestEncodeBuildGenerateRequest_StreamingIncludesThoughtsWhenHideThinking 验证 Build 流式请求在 HideThinking=true 时
// 仍向上游开启 includeThoughts 以触发首事件保活，非流式则保持按 HideThinking 关闭。
func TestEncodeBuildGenerateRequest_StreamingIncludesThoughtsWhenHideThinking(t *testing.T) {
	defaults := GenerationDefaults{
		Thinking:             true,
		ThinkingLevel:        true,
		DefaultThinkingLevel: 3,
		ThinkingLevels:       []int64{1, 2, 3, 5},
	}
	cfg := GenerationConfig{
		ReasoningEffort: "high",
		HideThinking:    true,
	}
	streamCfg, err := encodeBuildGenerationConfig(cfg, defaults, false)
	if err != nil {
		t.Fatalf("encodeBuildGenerationConfig(stream) failed: %v", err)
	}
	tc, _ := streamCfg["thinkingConfig"].(map[string]any)
	if tc == nil || tc["includeThoughts"] != true {
		t.Fatalf("expected includeThoughts=true for streaming build request, got %#v", streamCfg["thinkingConfig"])
	}

	unaryCfg, err := encodeBuildGenerationConfig(cfg, defaults, true)
	if err != nil {
		t.Fatalf("encodeBuildGenerationConfig(unary) failed: %v", err)
	}
	utc, _ := unaryCfg["thinkingConfig"].(map[string]any)
	if utc == nil || utc["includeThoughts"] != false {
		t.Fatalf("expected includeThoughts=false for unary build request with HideThinking=true, got %#v", unaryCfg["thinkingConfig"])
	}
}
