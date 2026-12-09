package api

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/jpeg"
	"image/png"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

func TestGeminiOutputParts_MergeTextAndReasoning(t *testing.T) {
	result := generationResult{
		events: []aistudio.Event{
			{Kind: aistudio.EventReasoning, Thought: true, Text: "I think "},
			{Kind: aistudio.EventReasoning, Thought: true, Text: "therefore "},
			{Kind: aistudio.EventReasoning, Thought: true, Text: "I am."},
			{Kind: aistudio.EventThoughtSignature, ThoughtSignature: "sig_abc123"},
			{Kind: aistudio.EventText, Text: "Hello "},
			{Kind: aistudio.EventText, Text: "world!"},
		},
	}

	parts := geminiOutputParts(result)
	if len(parts) != 2 {
		t.Fatalf("expected 2 parts, got %d: %+v", len(parts), parts)
	}

	// 合并相邻思考并挂载签名
	expectedThought := map[string]any{
		"thought":          true,
		"text":             "I think therefore I am.",
		"thoughtSignature": "sig_abc123",
	}
	if !reflect.DeepEqual(parts[0], expectedThought) {
		t.Errorf("parts[0] = %+v, want %+v", parts[0], expectedThought)
	}

	// 合并相邻正文
	expectedText := map[string]any{
		"text": "Hello world!",
	}
	if !reflect.DeepEqual(parts[1], expectedText) {
		t.Errorf("parts[1] = %+v, want %+v", parts[1], expectedText)
	}
}

func TestGeminiOutputParts_StandaloneThoughtSignatureFallback(t *testing.T) {
	result := generationResult{
		events: []aistudio.Event{
			{Kind: aistudio.EventThoughtSignature, ThoughtSignature: "sig_only"},
		},
	}

	parts := geminiOutputParts(result)
	if len(parts) != 1 {
		t.Fatalf("expected 1 part, got %d: %+v", len(parts), parts)
	}
	if parts[0]["thoughtSignature"] != "sig_only" {
		t.Errorf("expected thoughtSignature 'sig_only', got %v", parts[0]["thoughtSignature"])
	}
	if _, ok := parts[0]["thought"]; ok || parts[0]["text"] != "" {
		t.Errorf("expected empty text part without thought, got %+v", parts[0])
	}
}

func TestGeminiOutputParts_WithToolCall(t *testing.T) {
	call := aistudio.FunctionCall{
		ID:        "call_1",
		Name:      "get_weather",
		Arguments: json.RawMessage(`{"location":"Tokyo"}`),
	}
	result := generationResult{
		events: []aistudio.Event{
			{Kind: aistudio.EventReasoning, Thought: true, Text: "Need weather for Tokyo."},
			{Kind: aistudio.EventThoughtSignature, ThoughtSignature: "sig_call"},
			{Kind: aistudio.EventToolCall, FunctionCall: &call},
		},
	}

	parts := geminiOutputParts(result)
	if len(parts) != 2 {
		t.Fatalf("expected 2 parts, got %d: %+v", len(parts), parts)
	}

	if parts[0]["thought"] != true || parts[0]["text"] != "Need weather for Tokyo." {
		t.Errorf("unexpected parts[0]: %+v", parts[0])
	}
	if parts[0]["thoughtSignature"] != "sig_call" {
		t.Errorf("expected sig_call on parts[0], got %v", parts[0]["thoughtSignature"])
	}
	if parts[1]["functionCall"] == nil {
		t.Errorf("expected functionCall on parts[1], got %+v", parts[1])
	}
}

// TestGeminiOutputParts_SignedBoundaries 保留相邻内容的签名边界
func TestGeminiOutputParts_SignedBoundaries(t *testing.T) {
	for _, kind := range []aistudio.EventKind{aistudio.EventText, aistudio.EventReasoning} {
		parts := geminiOutputParts(generationResult{events: []aistudio.Event{
			{Kind: kind, Text: "first", ThoughtSignature: "sig-a"},
			{Kind: kind, Text: "second", ThoughtSignature: "sig-b"},
		}})
		if len(parts) != 2 || parts[0]["text"] != "first" || parts[1]["text"] != "second" || parts[0]["thoughtSignature"] != "sig-a" || parts[1]["thoughtSignature"] != "sig-b" {
			t.Fatalf("kind=%s signed parts=%+v", kind, parts)
		}
	}
}

// TestGeminiOutputParts_TrailingSignatures 保留尾部签名与已有签名的顺序
func TestGeminiOutputParts_TrailingSignatures(t *testing.T) {
	parts := geminiOutputParts(generationResult{events: []aistudio.Event{
		{Kind: aistudio.EventText, Text: "answer", ThoughtSignature: "sig-a"},
		{Kind: aistudio.EventThoughtSignature, ThoughtSignature: "sig-b"},
	}})
	want := []map[string]any{
		{"text": "answer", "thoughtSignature": "sig-a"},
		{"text": "", "thoughtSignature": "sig-b"},
	}
	if !reflect.DeepEqual(parts, want) {
		t.Fatalf("parts=%+v want=%+v", parts, want)
	}
}

// TestGeminiOutputParts_SignedAudio 保留 PCM 音频片段的独立签名
func TestGeminiOutputParts_SignedAudio(t *testing.T) {
	var result generationResult
	for _, sig := range []string{"audio-a", "audio-b"} {
		if err := result.apply(aistudio.Event{Kind: aistudio.EventMedia, ThoughtSignature: sig, InlineData: &aistudio.Blob{MIME: "audio/l16;rate=24000", Data: []byte{1, 2}}}); err != nil {
			t.Fatal(err)
		}
	}
	parts := geminiOutputParts(result)
	if len(parts) != 2 || parts[0]["thoughtSignature"] != "audio-a" || parts[1]["thoughtSignature"] != "audio-b" {
		t.Fatalf("signed audio=%+v", parts)
	}
}

func TestNB3NativeRequest(t *testing.T) {
	const png = `"responseFormat":{"image":{"mimeType":"IMAGE_PNG"}}`
	const img = `"inlineData":{"mimeType":"image/png","data":"aQ=="}`
	const base = `{` + img + `,"imageMetadata":{"referenceType":"BASE_IMAGE"}}`
	const mask = `{` + img + `,"imageMetadata":{"referenceType":"MASK"}}`
	const prompt = `{"text":"draw"}`
	for _, tc := range []struct {
		name, config, parts, bad string
		native                   bool
	}{
		{"PNG", png, prompt, "", true},
		{"mask", png, base + "," + mask, "hard mask", false},
		{"SVG", `"imageConfig":{"task":"SVG_LAYERING"}`, prompt, "SVG_LAYERING", false},
		{"LOW", `"thinkingConfig":{"thinkingLevel":"LOW"}`, prompt, "thinkingLevel", false},
		{"JPEG transparent", `"imageConfig":{"background":"TRANSPARENT"},"responseFormat":{"image":{"mimeType":"IMAGE_JPEG"}}`, prompt, "TRANSPARENT", false},
		{"base alone", png, base, "MASK", false},
		{"upscale with text", `"imageConfig":{"task":"UPSCALE"}`, prompt, "UPSCALE", false},
		{"default", `"imageConfig":{"imageSize":"1K"}`, prompt, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var input geminiRequest
			err := json.Unmarshal([]byte(`{"contents":[{"role":"user","parts":[`+tc.parts+`]}],"generationConfig":{`+tc.config+`}}`), &input)
			if err != nil {
				t.Fatal(err)
			}
			req, err := input.toGenerateRequest("test", "gemini-nano-banana-3")
			if tc.bad != "" {
				if err == nil || !strings.Contains(err.Error(), tc.bad) {
					t.Fatalf("want %s, got %v", tc.bad, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if tc.native {
				wire, _, _, err := aistudio.EncodeCreateInteractionStreamRequest(req, aistudio.GenerationDefaults{})
				if err != nil {
					t.Fatal(err)
				}
				var envelope []json.RawMessage
				if err := json.Unmarshal(wire, &envelope); err != nil || len(envelope) < 4 {
					t.Fatal("invalid interaction envelope")
				}
				var interaction []json.RawMessage
				if err := json.Unmarshal(envelope[3], &interaction); err != nil || len(interaction) < 55 {
					t.Fatal("missing output format")
				}
				if string(interaction[54]) != "[null,null,[2]]" {
					t.Fatalf("image output format: %s", interaction[54])
				}
			}
		})
	}
}

type nativeImageFixture struct {
	aistudio.Service
	image *aistudio.Blob
	calls int
}

func (f *nativeImageFixture) Generate(_ context.Context, request aistudio.GenerateRequest) (<-chan aistudio.Event, error) {
	f.calls++
	events := make(chan aistudio.Event, 2)
	if f.image != nil {
		events <- aistudio.Event{Kind: aistudio.EventMedia, Part: aistudio.Part{InlineData: f.image}}
	}
	events <- aistudio.Event{Kind: aistudio.EventFinish, FinishReason: "stop"}
	close(events)
	return events, nil
}

func TestNB3NativeHTTP(t *testing.T) {
	var pngData, jpegData bytes.Buffer
	sample := image.NewRGBA(image.Rect(0, 0, 3, 2))
	if err := png.Encode(&pngData, sample); err != nil {
		t.Fatal(err)
	}
	if err := jpeg.Encode(&jpegData, sample, nil); err != nil {
		t.Fatal(err)
	}
	const pngConfig = `"responseFormat":{"image":{"mimeType":"IMAGE_PNG"}}`
	for _, tc := range []struct {
		name, config  string
		media         *aistudio.Blob
		status, calls int
	}{
		{"native PNG", pngConfig, aistudio.NewBlob("image/png", pngData.Bytes()), 200, 1},
		{"JPEG", pngConfig, aistudio.NewBlob("image/jpeg", jpegData.Bytes()), 502, 1},
		{"relabeled JPEG", pngConfig, aistudio.NewBlob("image/png", jpegData.Bytes()), 502, 1},
		{"missing image", pngConfig, nil, 502, 1},
		{"invalid thinking", `"thinkingConfig":{"thinkingLevel":"LOW"}`, nil, 400, 0},
		{"invalid background", `"imageConfig":{"background":"TRANSPARENT"},"responseFormat":{"image":{"mimeType":"IMAGE_JPEG"}}`, nil, 400, 0},
		{"SVG", `"imageConfig":{"task":"SVG_LAYERING"}`, nil, 400, 0},
		{"upscale prompt", `"imageConfig":{"task":"UPSCALE"}`, nil, 400, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			service := &nativeImageFixture{image: tc.media}
			h := NewHandler(service, Config{APIKeys: func() string { return "fixture" }})
			r := httptest.NewRequest(http.MethodPost, "/v1beta/models/gemini-nano-banana-3:generateContent", strings.NewReader(`{"contents":[{"role":"user","parts":[{"text":"draw"}]}],"generationConfig":{`+tc.config+`}}`))
			r.Header.Set("x-goog-api-key", "fixture")
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if w.Code != tc.status || service.calls != tc.calls {
				t.Fatalf("status %d calls %d body %s", w.Code, service.calls, w.Body.String())
			}
			if tc.status == 200 && !strings.Contains(w.Body.String(), base64.StdEncoding.EncodeToString(pngData.Bytes())) {
				t.Fatal("native bytes changed")
			}
			if tc.status != 200 && (strings.Contains(w.Body.String(), "inlineData") || !strings.Contains(w.Body.String(), `"error"`)) {
				t.Fatal(w.Body.String())
			}
		})
	}
}
