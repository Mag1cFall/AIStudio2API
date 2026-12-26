package api

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

type sseCaptureWriter struct {
	header http.Header
	buf    bytes.Buffer
}

func (w *sseCaptureWriter) Header() http.Header {
	if w.header == nil {
		w.header = http.Header{}
	}
	return w.header
}
func (w *sseCaptureWriter) WriteHeader(int) {}
func (w *sseCaptureWriter) Write(p []byte) (int, error) {
	return w.buf.Write(p)
}
func (w *sseCaptureWriter) Flush()            {}
func (w *sseCaptureWriter) FlushError() error { return nil }

func TestSSEChunkByteExact(t *testing.T) {
	const sampleText = "Hello world <tag> & \"quotes\" 中文输出 0123456789abcdefghijklmnopqrstuvwxyz"
	// 按官方标准 JSON 字符串编码手写字面量（HTML 字符转义与引号/反斜杠转义独立于被测编码器）
	const wantTextJSON = `"Hello world \u003ctag\u003e \u0026 \"quotes\" 中文输出 0123456789abcdefghijklmnopqrstuvwxyz"`

	t.Run("openai_chat_delta", func(t *testing.T) {
		w := &sseCaptureWriter{}
		sw := newChatStreamWriter(w, "chatcmpl-123", 1700000000, "gemini-2.5-flash", false)
		if err := sw.writeDelta(0, "content", sampleText); err != nil {
			t.Fatal(err)
		}
		// OpenAI Chat chunk 官方字段顺序：id, object, created, model, choices[index, delta{content}, finish_reason]
		want := `data: {"id":"chatcmpl-123","object":"chat.completion.chunk","created":1700000000,"model":"gemini-2.5-flash","choices":[{"index":0,"delta":{"content":` + wantTextJSON + `},"finish_reason":null}]}` + "\n\n"
		if got := w.buf.String(); got != want {
			t.Fatalf("openai delta mismatch:\ngot  %s\nwant %s", got, want)
		}
	})

	t.Run("anthropic_text_delta", func(t *testing.T) {
		w := &sseCaptureWriter{}
		sw := &anthropicStreamWriter{sseOut: w}
		if err := sw.sendDelta("text_delta", "text", sampleText); err != nil {
			t.Fatal(err)
		}
		// Anthropic content_block_delta 官方字段顺序：type, index, delta{type, text}
		want := "event: content_block_delta\n" +
			`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":` + wantTextJSON + `}}` + "\n\n"
		if got := w.buf.String(); got != want {
			t.Fatalf("anthropic delta mismatch:\ngot  %s\nwant %s", got, want)
		}
	})

	t.Run("gemini_sse_and_array_text_chunk", func(t *testing.T) {
		usage := &aistudio.Usage{InputTokens: 12, OutputTokens: 34, TotalTokens: 46, ReasoningTokens: 5}
		w := &sseCaptureWriter{}
		ka := keepStreamAlive(w, geminiHeartbeat)
		defer ka.stop()
		gs := &geminiStream{w: ka, keepalive: ka}
		if err := gs.writeTextPart(0, sampleText, true, "sig-abc", "gemini-2.5-flash", "resp-1", "tok-1", usage); err != nil {
			t.Fatal(err)
		}
		// Gemini 官方字段顺序：candidates[content{parts[text, thought, thoughtSignature], role}, index], usageMetadata, modelVersion, responseId, turnToken
		wantSSE := `data: {"candidates":[{"content":{"parts":[{"text":` + wantTextJSON + `,"thought":true,"thoughtSignature":"sig-abc"}],"role":"model"},"index":0}],"usageMetadata":{"promptTokenCount":12,"candidatesTokenCount":34,"totalTokenCount":46,"thoughtsTokenCount":5},"modelVersion":"gemini-2.5-flash","responseId":"resp-1","turnToken":"tok-1"}` + "\n\n"
		if got := w.buf.String(); got != wantSSE {
			t.Fatalf("gemini sse mismatch:\ngot  %s\nwant %s", got, wantSSE)
		}

		wArr := &sseCaptureWriter{}
		gsArr := &geminiStream{w: wArr}
		if err := gsArr.writeTextPart(0, sampleText, false, "", "gemini-2.5-flash", "resp-1", "", nil); err != nil {
			t.Fatal(err)
		}
		wantArr := `[{"candidates":[{"content":{"parts":[{"text":` + wantTextJSON + `}],"role":"model"},"index":0}],"modelVersion":"gemini-2.5-flash","responseId":"resp-1"}`
		if gotArr := wArr.buf.String(); gotArr != wantArr {
			t.Fatalf("gemini array mismatch:\ngot  %s\nwant %s", gotArr, wantArr)
		}
	})

	t.Run("responses_text_delta", func(t *testing.T) {
		w := &sseCaptureWriter{}
		ka := keepStreamAlive(w, sseHeartbeat)
		defer ka.stop()
		msg := map[string]any{"id": "msg_001"}
		rw := &responsesStreamWriter{
			w:      ka,
			output: &responsesOutput{message: msg, items: []map[string]any{msg}},
		}
		if err := rw.textDelta(sampleText); err != nil {
			t.Fatal(err)
		}
		// Responses output_text.delta 官方字段顺序：type, item_id, output_index, content_index, delta, sequence_number, logprobs
		want := "event: response.output_text.delta\n" +
			`data: {"type":"response.output_text.delta","item_id":"msg_001","output_index":0,"content_index":0,"delta":` + wantTextJSON + `,"sequence_number":0,"logprobs":[]}` + "\n\n"
		if got := w.buf.String(); got != want {
			t.Fatalf("responses delta mismatch:\ngot  %s\nwant %s", got, want)
		}
	})

	t.Run("official_order_encodes_blob_base64", func(t *testing.T) {
		raw := bytes.Repeat([]byte("0123456789abcdef"), 2048) // 32 KiB 跨越 24 KiB 分块编码边界
		wantB64 := base64.StdEncoding.EncodeToString(raw)
		wantExact := `{"candidates":[{"content":{"parts":[{"text":` + wantTextJSON + `},{"inlineData":{"mimeType":"image/png","data":"` + wantB64 + `"}}],"role":"model"},"index":0}],"modelVersion":"gemini-2.5-flash"}`

		for _, tc := range []struct {
			name string
			blob *aistudio.Blob
		}{
			{name: "raw_simd_stream", blob: aistudio.NewBlob("image/png", raw)},
			{name: "cached_base64_passthrough", blob: aistudio.NewBlobWithBase64("image/png", raw, []byte(wantB64))},
		} {
			t.Run(tc.name, func(t *testing.T) {
				payload := officialOrder("gemini", map[string]any{
					"modelVersion": "gemini-2.5-flash",
					"candidates": []any{map[string]any{
						"index": 0,
						"content": map[string]any{
							"role": "model",
							"parts": []map[string]any{
								{"text": sampleText},
								{"inlineData": map[string]any{"data": aistudio.Base64JSON(tc.blob), "mimeType": "image/png"}},
							},
						},
					}},
				})
				// 1. 流式 writeJSON 输出（含结尾换行）与官方顺序逐字节相同
				rec := httptest.NewRecorder()
				writeJSON(rec, http.StatusOK, payload)
				if got := rec.Body.String(); got != wantExact+"\n" {
					t.Fatalf("writeJSON mismatch:\ngot  len=%d prefix=%q\nwant len=%d prefix=%q", len(got), got[:min(len(got), 160)], len(wantExact)+1, wantExact[:min(len(wantExact), 160)])
				}
				// 2. json.Marshal 输出与官方顺序逐字节相同
				gotMarshal, err := json.Marshal(payload)
				if err != nil {
					t.Fatal(err)
				}
				if string(gotMarshal) != wantExact {
					t.Fatalf("json.Marshal mismatch:\ngot  len=%d\nwant len=%d", len(gotMarshal), len(wantExact))
				}
			})
		}
	})
}

func TestDecodeGeminiJSONLargeBase64PreExtract(t *testing.T) {
	pngRaw := make([]byte, 150*1024)
	copy(pngRaw, []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'})
	for i := 8; i < len(pngRaw); i++ {
		pngRaw[i] = byte(i*29 + 3)
	}
	b64 := base64.StdEncoding.EncodeToString(pngRaw)

	t.Run("snake_case_and_lazy_blob", func(t *testing.T) {
		body := []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"},{"inline_data":{"mime_type":"image/png","data":"` + b64 + `"}}]}]}`)
		req := httptest.NewRequest(http.MethodPost, "/v1beta/models/gemini-2.5-flash:generateContent", bytes.NewReader(body))
		var decoded geminiRequest
		if err := decodeGeminiJSON(req, &decoded); err != nil {
			t.Fatalf("decodeGeminiJSON: %v", err)
		}
		parts, _, err := mapGeminiParts(decoded.Contents[0].Parts)
		if err != nil {
			t.Fatalf("geminiParts: %v", err)
		}
		if len(parts) != 2 || parts[1].InlineData == nil {
			t.Fatalf("unexpected parts: %d", len(parts))
		}
		blob := parts[1].InlineData
		if blob.Size() != len(pngRaw) || string(blob.RawBase64()) != b64 || !bytes.Equal(blob.Bytes(), pngRaw) {
			t.Fatalf("blob mismatch size=%d rawLen=%d", blob.Size(), len(blob.RawBase64()))
		}
	})

	t.Run("marker_collision_fallback", func(t *testing.T) {
		body := []byte(`{"contents":[{"role":"user","parts":[{"text":"literal \"__aisb64_0__\" text"},{"inlineData":{"mimeType":"image/png","data":"` + b64 + `"}}]}]}`)
		req := httptest.NewRequest(http.MethodPost, "/v1beta/models/gemini-2.5-flash:generateContent", bytes.NewReader(body))
		var decoded geminiRequest
		if err := decodeGeminiJSON(req, &decoded); err != nil {
			t.Fatalf("decodeGeminiJSON: %v", err)
		}
		parts, _, err := mapGeminiParts(decoded.Contents[0].Parts)
		if err != nil {
			t.Fatalf("geminiParts: %v", err)
		}
		if parts[0].Text != `literal "__aisb64_0__" text` || !bytes.Equal(parts[1].InlineData.Bytes(), pngRaw) {
			t.Fatalf("collision fallback mismatch: text=%q", parts[0].Text)
		}
	})

	t.Run("corrupted_base64_rejected", func(t *testing.T) {
		bad := "!" + b64[1:]
		body := []byte(`{"contents":[{"role":"user","parts":[{"inlineData":{"mimeType":"image/png","data":"` + bad + `"}}]}]}`)
		req := httptest.NewRequest(http.MethodPost, "/v1beta/models/gemini-2.5-flash:generateContent", bytes.NewReader(body))
		var decoded geminiRequest
		if err := decodeGeminiJSON(req, &decoded); err != nil {
			t.Fatalf("decodeGeminiJSON: %v", err)
		}
		if _, _, err := mapGeminiParts(decoded.Contents[0].Parts); err == nil {
			t.Fatal("expected error for corrupted large base64")
		}
	})

	t.Run("function_response_parts_fast_path", func(t *testing.T) {
		shotRaw := make([]byte, 90*1024)
		copy(shotRaw, []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'})
		for i := 8; i < len(shotRaw); i++ {
			shotRaw[i] = byte(i*19 + 7)
		}
		shotB64 := base64.StdEncoding.EncodeToString(shotRaw)
		body := []byte(`{"contents":[{"role":"user","parts":[{"inlineData":{"mimeType":"image/png","data":"` + b64 + `"}}]},{"role":"model","parts":[{"functionCall":{"name":"screenshot","args":{}}}]},{"role":"user","parts":[{"functionResponse":{"name":"screenshot","response":{"ok":true},"parts":[{"inlineData":{"mimeType":"image/png","data":"` + shotB64 + `"}}]}}]}]}`)
		req := httptest.NewRequest(http.MethodPost, "/v1beta/models/gemini-2.5-flash:generateContent", bytes.NewReader(body))
		var decoded geminiRequest
		if err := decodeGeminiJSON(req, &decoded); err != nil {
			t.Fatalf("decodeGeminiJSON: %v", err)
		}
		if !decoded.Contents[0].Parts[0].InlineData.preValidated || !decoded.Contents[2].Parts[0].FunctionResponse.Parts[0].InlineData.preValidated {
			t.Fatal("expected fast path preValidated=true for both content inlineData and functionResponse.parts inlineData")
		}
		parts0, _, err := mapGeminiParts(decoded.Contents[0].Parts)
		if err != nil || !bytes.Equal(parts0[0].InlineData.Bytes(), pngRaw) {
			t.Fatalf("turn0 inline mismatch: err=%v", err)
		}
		parts2, _, err := mapGeminiParts(decoded.Contents[2].Parts)
		if err != nil || len(parts2) != 2 || !bytes.Equal(parts2[1].InlineData.Bytes(), shotRaw) {
			t.Fatalf("functionResponse.parts inline mismatch: err=%v len=%d", err, len(parts2))
		}
	})

	t.Run("function_response_opaque_data_fallback_clean", func(t *testing.T) {
		opaqueRaw := bytes.Repeat([]byte("MCP_TOOL_IMAGE_DATA_"), 4500) // ~90 KiB -> >64 KiB base64
		opaqueB64 := base64.StdEncoding.EncodeToString(opaqueRaw)
		body := []byte(`{"contents":[{"role":"user","parts":[{"text":"check"},{"inlineData":{"mimeType":"image/png","data":"` + b64 + `"}}]},{"role":"model","parts":[{"functionCall":{"name":"fetch_img","args":{}}}]},{"role":"user","parts":[{"functionResponse":{"name":"fetch_img","response":{"data":"` + opaqueB64 + `","mimeType":"image/png"}}}]}]}`)
		req := httptest.NewRequest(http.MethodPost, "/v1beta/models/gemini-2.5-flash:generateContent", bytes.NewReader(body))
		var decoded geminiRequest
		if err := decodeGeminiJSON(req, &decoded); err != nil {
			t.Fatalf("decodeGeminiJSON: %v", err)
		}
		if decoded.Contents[0].Parts[1].InlineData.preValidated {
			t.Fatal("fallback path must not inherit preValidated=true from failed fast path")
		}
		genReq, err := decoded.toGenerateRequestWithImage("req-1", "gemini-2.5-flash", nil)
		if err != nil {
			t.Fatalf("toGenerateRequestWithImage: %v", err)
		}
		blob := genReq.Contents[0].Parts[1].InlineData
		if blob == nil || string(blob.RawBase64()) != b64 || !bytes.Equal(blob.Bytes(), pngRaw) {
			t.Fatalf("inline blob corrupted after fallback: blob=%v", blob)
		}
	})
}

// TestLongStringMatchesStdJSON 核对流式直写的长字符串与 encoding/json 相同，多字节字符、无效字节与需要转义的字符落在分段处时也相同
func TestLongStringMatchesStdJSON(t *testing.T) {
	for _, unit := range []string{"中", "😀", "é", "\xff", "\xe4\xb8", "\u2028", "<", "a"} {
		for offset := range 5 {
			text := strings.Repeat("x", offset) + strings.Repeat(unit, 3*orderedStringChunk/len(unit))
			var got, want bytes.Buffer
			if err := officialOrder("openai", map[string]any{"content": text}).WriteJSONTo(&got); err != nil {
				t.Fatal(err)
			}
			if err := json.NewEncoder(&want).Encode(map[string]any{"content": text}); err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(got.Bytes(), want.Bytes()) {
				t.Fatalf("%q 偏移 %d 的输出与 encoding/json 不同", unit, offset)
			}
		}
	}
}
