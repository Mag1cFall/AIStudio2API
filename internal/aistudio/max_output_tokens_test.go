package aistudio

import (
	"bytes"
	"encoding/json"
	"testing"
)

// TestMaxOutputTokensCapabilityGating 验证仅在模型具备 capability_code_64 时序列化 maxOutputTokens
func TestMaxOutputTokensCapabilityGating(t *testing.T) {
	buildCatalog := func(caps []int64, field79 any) modelEntry {
		row := make([]any, 79)
		row[0] = "models/gemini-nano-banana-test"
		row[3] = "gemini-nano-banana-test"
		row[6] = 8192
		row[7] = []any{"generateContent"}
		row[64] = caps
		row[78] = field79
		payload, err := json.Marshal([]any{[]any{row}})
		if err != nil {
			t.Fatal(err)
		}
		catalog, err := parseModelCatalog(bytes.NewReader(payload))
		if err != nil {
			t.Fatal(err)
		}
		entry, ok := catalog.lookup("gemini-nano-banana-test")
		if !ok {
			t.Fatal("missing model in parsed catalog")
		}
		return entry
	}

	requested := int64(1024)
	req := GenerateRequest{
		Model:    "gemini-nano-banana-test",
		Contents: []Content{{Role: RoleUser, Parts: []Part{{Text: "A red apple"}}}},
		Config:   GenerationConfig{MaxOutputTokens: &requested},
	}

	t.Run("GenerateContent includes maxOutputTokens with capability 64", func(t *testing.T) {
		entry := buildCatalog([]int64{21, 64}, nil)
		body, _, err := EncodeGenerateContentRequest(req, entry.defaults, RequestContext{})
		if err != nil {
			t.Fatal(err)
		}
		var wire []any
		if err := json.Unmarshal(body, &wire); err != nil {
			t.Fatal(err)
		}
		cfg := wire[3].([]any)
		if len(cfg) <= 3 || cfg[3] != float64(1024) {
			t.Fatalf("config[3]=%v, want 1024", cfg)
		}
	})

	t.Run("GenerateContent omits maxOutputTokens without capability 64", func(t *testing.T) {
		entry := buildCatalog([]int64{21}, nil)
		body, _, err := EncodeGenerateContentRequest(req, entry.defaults, RequestContext{})
		if err != nil {
			t.Fatal(err)
		}
		var wire []any
		if err := json.Unmarshal(body, &wire); err != nil {
			t.Fatal(err)
		}
		cfg := wire[3].([]any)
		if len(cfg) > 3 && cfg[3] != nil {
			t.Fatalf("config[3]=%v, want nil", cfg[3])
		}
	})

	t.Run("Build includes maxOutputTokens with capability 64", func(t *testing.T) {
		entry := buildCatalog([]int64{21, 64}, nil)
		_, body, err := EncodeBuildGenerateRequest(req, entry.defaults, true, false)
		if err != nil {
			t.Fatal(err)
		}
		var payload map[string]any
		if err := json.Unmarshal(body, &payload); err != nil {
			t.Fatal(err)
		}
		cfg := payload["generationConfig"].(map[string]any)
		if cfg["maxOutputTokens"] != float64(1024) {
			t.Fatalf("generationConfig.maxOutputTokens=%v, want 1024", cfg["maxOutputTokens"])
		}
	})

	t.Run("Build omits maxOutputTokens without capability 64", func(t *testing.T) {
		entry := buildCatalog([]int64{21}, nil)
		_, body, err := EncodeBuildGenerateRequest(req, entry.defaults, true, false)
		if err != nil {
			t.Fatal(err)
		}
		var payload map[string]any
		if err := json.Unmarshal(body, &payload); err != nil {
			t.Fatal(err)
		}
		if cfg, ok := payload["generationConfig"].(map[string]any); ok {
			if _, exists := cfg["maxOutputTokens"]; exists {
				t.Fatalf("unexpected generationConfig.maxOutputTokens=%v", cfg["maxOutputTokens"])
			}
		}
	})

	t.Run("CreateInteraction includes maxOutputTokens with capability 64", func(t *testing.T) {
		entry := buildCatalog([]int64{21, 64}, []any{nil, nil, 1, 2})
		body, _, _, err := EncodeCreateInteractionRequest(req, entry.model)
		if err != nil {
			t.Fatal(err)
		}
		var wire []any
		if err := json.Unmarshal(body, &wire); err != nil {
			t.Fatal(err)
		}
		cfg := wire[3].([]any)[17].([]any)[1].([]any)
		if len(cfg) <= 7 || cfg[7] != float64(1024) {
			t.Fatalf("interaction config[7]=%v, want 1024", cfg)
		}
	})

	t.Run("CreateInteraction omits maxOutputTokens without capability 64", func(t *testing.T) {
		entry := buildCatalog([]int64{21}, []any{nil, nil, 1, 2})
		body, _, _, err := EncodeCreateInteractionRequest(req, entry.model)
		if err != nil {
			t.Fatal(err)
		}
		var wire []any
		if err := json.Unmarshal(body, &wire); err != nil {
			t.Fatal(err)
		}
		target := wire[3].([]any)[17].([]any)
		if len(target) > 1 && target[1] != nil {
			cfg := target[1].([]any)
			if len(cfg) > 7 && cfg[7] != nil {
				t.Fatalf("interaction config[7]=%v, want nil", cfg[7])
			}
		}
	})

	t.Run("CreateInteractionStream omits maxOutputTokens without capability 64", func(t *testing.T) {
		entry := buildCatalog([]int64{21}, []any{nil, nil, nil, 2})
		body, _, _, err := EncodeCreateInteractionStreamRequest(req, entry.defaults)
		if err != nil {
			t.Fatal(err)
		}
		var wire []any
		if err := json.Unmarshal(body, &wire); err != nil {
			t.Fatal(err)
		}
		target := wire[3].([]any)[17].([]any)
		if len(target) > 1 && target[1] != nil {
			cfg := target[1].([]any)
			if len(cfg) > 7 && cfg[7] != nil {
				t.Fatalf("interaction stream config[7]=%v, want nil", cfg[7])
			}
		}
	})
}
