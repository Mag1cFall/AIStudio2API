package api

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

// TestGeminiInlineDataCompatibility 验证不同 SDK 的内联媒体字段与 Base64 形式
func TestGeminiInlineDataCompatibility(t *testing.T) {
	want := []byte{0xfb, 0xff, 0xef}
	for _, test := range []struct {
		name string
		raw  string
	}{
		{name: "camel case", raw: `[{"inlineData":{"mimeType":"image/png","data":"+//v"}}]`},
		{name: "snake case", raw: `[{"inline_data":{"mime_type":"image/png","data":"-__v"}}]`},
		{name: "data URL", raw: `[{"inlineData":{"mimeType":"image/png","data":"data:image/png;base64,+//v"}}]`},
	} {
		t.Run(test.name, func(t *testing.T) {
			raw, err := geminiCamelKeys([]byte(test.raw))
			if err != nil {
				t.Fatal(err)
			}
			var input []geminiPart
			if err := json.Unmarshal(raw, &input); err != nil {
				t.Fatal(err)
			}
			parts, hasResult, err := mapGeminiParts(input)
			if err != nil {
				t.Fatal(err)
			}
			if hasResult || len(parts) != 1 || parts[0].InlineData == nil {
				t.Fatalf("mapped parts=%#v hasResult=%v", parts, hasResult)
			}
			if parts[0].InlineData.MIME != "image/png" || !bytes.Equal(parts[0].InlineData.Data, want) {
				t.Fatalf("inline data=%#v", parts[0].InlineData)
			}
		})
	}
}

// TestSpeechWAV 验证原生 WAV 的 PCM 输出、容器合并与音频元数据
func TestSpeechWAV(t *testing.T) {
	pcm := []byte{1, 2, 3, 4}
	wav := pcmWAV(pcm, 24000, 1)
	media := aistudio.Blob{MIME: "audio/wav", Data: wav}
	data, mime, err := encodeSpeechResponse(media, "pcm")
	if err != nil || !bytes.Equal(data, pcm) || mime != "audio/l16;rate=24000;channels=1" {
		t.Fatalf("pcm=%v mime=%s err=%v", data, mime, err)
	}
	data, mime, err = encodeSpeechResponse(media, "wav")
	if err != nil || !bytes.Equal(data, wav) || mime != "audio/wav" {
		t.Fatalf("wav mime=%s err=%v", mime, err)
	}
	joined, err := joinedAudio([]aistudio.Blob{media, media})
	if err != nil || !bytes.Equal(joined.Data, []byte{1, 2, 3, 4, 1, 2, 3, 4}) {
		t.Fatalf("joined=%v err=%v", joined.Data, err)
	}
	if _, err := wavPCM(aistudio.Blob{MIME: "audio/wav", Data: wav[:20]}); err == nil {
		t.Fatal("truncated WAV accepted")
	}
	content, err := interactionMedia(media, "pcm")
	if err != nil || content["mime_type"] != "audio/l16" || content["sample_rate"] != 24000 || content["channels"] != 1 {
		t.Fatalf("interaction audio=%v err=%v", content, err)
	}
}

// TestOpenAIVideoContentParts 验证 video_url 与 input_video 支持 data URL、file_id 与 YouTube 链接
func TestOpenAIVideoContentParts(t *testing.T) {
	parts, err := openAIContentParts(json.RawMessage(`[
		{"type":"video_url","video_url":{"url":"data:video/mp4;base64,+//v"}},
		{"type":"input_video","file_id":"file-123"},
		{"type":"video_url","video_url":"https://www.youtube.com/watch?v=rOVtjJkqtiA"}
	]`))
	if err != nil || len(parts) != 3 {
		t.Fatalf("parts=%#v err=%v", parts, err)
	}
	if parts[0].InlineData == nil || parts[0].InlineData.MIME != "video/mp4" || !bytes.Equal(parts[0].InlineData.Data, []byte{0xfb, 0xff, 0xef}) {
		t.Fatalf("inline video=%#v", parts[0])
	}
	if parts[1].File == nil || parts[1].File.ID != "file-123" {
		t.Fatalf("file video=%#v", parts[1])
	}
	if parts[2].ExternalMedia == nil || parts[2].ExternalMedia.URL != "https://www.youtube.com/watch?v=rOVtjJkqtiA" {
		t.Fatalf("youtube video=%#v", parts[2])
	}
}

// TestGeminiResponseFormatImageMIME 核对 responseFormat.image.mimeType 与 imageConfig.task 按 Discovery 枚举解析为规范值，非法 mimeType 返回错误
func TestGeminiResponseFormatImageMIME(t *testing.T) {
	for _, tc := range []struct {
		name, config, wantMIME, wantTask, wantErr string
	}{
		{"PNG", `"responseFormat":{"image":{"mimeType":"IMAGE_PNG"}}`, "image/png", "", ""},
		{"JPEG", `"responseFormat":{"image":{"mimeType":"image_jpeg"}}`, "image/jpeg", "", ""},
		{"unspecified", `"responseFormat":{"image":{"mimeType":"MIME_TYPE_UNSPECIFIED"}}`, "", "", ""},
		{"last mime overrides", `"responseFormat":[{"image":{"mimeType":"IMAGE_PNG"}},{"image":{"mimeType":"IMAGE_JPEG"}}]`, "image/jpeg", "", ""},
		{"PNG with transparent", `"imageConfig":{"background":"TRANSPARENT"},"responseFormat":{"image":{"mimeType":"IMAGE_PNG"}}`, "image/png", "", ""},
		{"upscale task", `"imageConfig":{"task":"UPSCALE"}`, "", "upscale", ""},
		{"task unspecified", `"imageConfig":{"task":"TASK_UNSPECIFIED"}`, "", "", ""},
		{"invalid mime", `"responseFormat":{"image":{"mimeType":"IMAGE_WEBP"}}`, "", "", `generationConfig.responseFormat.image.mimeType "IMAGE_WEBP" is not supported`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var input geminiRequest
			if err := json.Unmarshal([]byte(`{"contents":[{"role":"user","parts":[{"text":"draw"}]}],"generationConfig":{`+tc.config+`}}`), &input); err != nil {
				t.Fatal(err)
			}
			req, err := input.toGenerateRequest("test", "gemini-nano-banana-3")
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err=%v want containing %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected err: %v", err)
			}
			gotMIME, gotTask := "", ""
			if req.Config.ImageConfig != nil {
				gotMIME, gotTask = req.Config.ImageConfig.OutputMIME, req.Config.ImageConfig.Task
			}
			if gotMIME != tc.wantMIME || gotTask != tc.wantTask {
				t.Fatalf("OutputMIME=%q Task=%q want %q %q", gotMIME, gotTask, tc.wantMIME, tc.wantTask)
			}
		})
	}
}
