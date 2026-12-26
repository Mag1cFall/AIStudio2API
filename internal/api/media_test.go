package api

import (
	"bytes"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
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

// TestGeminiResponseFormatImageMIME 核对 responseFormat.image.mimeType 与 imageConfig.task 按 Discovery 枚举解析为规范值，WebP 不发给上游、由输出格式转换，非法 mimeType 返回错误
func TestGeminiResponseFormatImageMIME(t *testing.T) {
	for _, tc := range []struct {
		name, config, wantMIME, wantTask, wantErr string
	}{
		{"PNG", `"responseFormat":{"image":{"mimeType":"IMAGE_PNG"}}`, "image/png", "", ""},
		{"JPEG", `"responseFormat":{"image":{"mimeType":"image_jpeg"}}`, "image/jpeg", "", ""},
		{"unspecified", `"responseFormat":{"image":{"mimeType":"MIME_TYPE_UNSPECIFIED"}}`, "", "", ""},
		{"last mime overrides", `"responseFormat":[{"image":{"mimeType":"IMAGE_PNG"}},{"image":{"mimeType":"IMAGE_JPEG"}}]`, "image/jpeg", "", ""},
		{"PNG with transparent", `"imageConfig":{"background":"TRANSPARENT"},"responseFormat":{"image":{"mimeType":"IMAGE_PNG"}}`, "image/png", "", ""},
		{"PNG mime string", `"responseFormat":{"image":{"mimeType":"image/png"}}`, "image/png", "", ""},
		{"imageOutputOptions PNG", `"imageConfig":{"imageOutputOptions":{"mimeType":"image/png"}}`, "image/png", "", ""},
		{"outputMimeType JPEG", `"imageConfig":{"outputMimeType":"image/jpeg","outputCompressionQuality":85}`, "image/jpeg", "", ""},
		{"responseFormat overrides imageConfig mime", `"imageConfig":{"outputMimeType":"image/jpeg"},"responseFormat":{"image":{"mimeType":"IMAGE_PNG"}}`, "image/png", "", ""},
		{"upscale task", `"imageConfig":{"task":"UPSCALE"}`, "", "upscale", ""},
		{"svg_layering task", `"imageConfig":{"task":"SVG_LAYERING"}`, "", "svg_layering", ""},
		{"task unspecified", `"imageConfig":{"task":"TASK_UNSPECIFIED"}`, "", "", ""},
		{"invalid task", `"imageConfig":{"task":"PAINT"}`, "", "", "task must be upscale or svg_layering"},
		{"invalid compression", `"imageConfig":{"outputCompressionQuality":101}`, "", "", "outputCompressionQuality must be between 0 and 100"},
		{"WebP converted from upstream output", `"responseFormat":{"image":{"mimeType":"IMAGE_WEBP"}}`, "", "", ""},
		{"invalid mime", `"responseFormat":{"image":{"mimeType":"IMAGE_BMP"}}`, "", "", `generationConfig.responseFormat.image.mimeType "IMAGE_BMP" is not supported`},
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
			wantFormat := tc.wantMIME
			if strings.Contains(tc.config, "IMAGE_WEBP") {
				wantFormat = "image/webp"
			}
			gotFormat := ""
			if format, err := input.GenerationConfig.imageFormat(); err != nil {
				t.Fatal(err)
			} else if format != nil {
				gotFormat = format.MIME
			}
			if gotFormat != wantFormat {
				t.Fatalf("输出格式 %q，应为 %q", gotFormat, wantFormat)
			}
		})
	}
}

// TestGeminiImageCompressionQualityZero 验证 compressionQuality 为 0 不被当作未指定，编出的 WebP 小于默认质量 75
func TestGeminiImageCompressionQualityZero(t *testing.T) {
	zero := 0
	withMIME := geminiGenerationConfig{
		ImageConfig: &geminiImageConfig{
			ImageOutputOptions: &geminiImageOutputOptions{MIMEType: "image/webp", CompressionQuality: &zero},
		},
	}
	gotWithMIME, err := withMIME.imageFormat()
	if err != nil || gotWithMIME == nil || gotWithMIME.MIME != "image/webp" || gotWithMIME.Compression == nil || *gotWithMIME.Compression != 0 {
		t.Fatalf("imageFormat(webp,0)=%+v err=%v", gotWithMIME, err)
	}

	onlyQuality := geminiGenerationConfig{
		ImageConfig: &geminiImageConfig{
			ImageOutputOptions: &geminiImageOutputOptions{CompressionQuality: &zero},
		},
	}
	gotOnlyQuality, err := onlyQuality.imageFormat()
	if err != nil || gotOnlyQuality == nil || gotOnlyQuality.MIME != "" || gotOnlyQuality.Compression == nil || *gotOnlyQuality.Compression != 0 {
		t.Fatalf("imageFormat(quality 0 only)=%+v err=%v", gotOnlyQuality, err)
	}

	img := image.NewRGBA(image.Rect(0, 0, 64, 64))
	for y := 0; y < 64; y++ {
		for x := 0; x < 64; x++ {
			img.Set(x, y, color.RGBA{uint8(x * 4), uint8(y * 4), uint8(x ^ y), 255})
		}
	}
	var pngBuf bytes.Buffer
	if err := png.Encode(&pngBuf, img); err != nil {
		t.Fatal(err)
	}
	encodeWebP := func(format outputImageFormat) []byte {
		ev := aistudio.Event{Kind: aistudio.EventMedia, InlineData: aistudio.NewBlob("image/png", pngBuf.Bytes())}
		out, err := convertImageEvent(ev, format)
		if err != nil {
			t.Fatalf("convertImageEvent(%+v): %v", format, err)
		}
		return out.InlineData.Bytes()
	}

	q75 := 75
	rawQ0 := encodeWebP(*gotWithMIME)
	rawQ75 := encodeWebP(outputImageFormat{MIME: "image/webp", Compression: &q75})
	rawDefault := encodeWebP(outputImageFormat{MIME: "image/webp"})
	if bytes.Equal(rawQ0, rawQ75) {
		t.Fatalf("quality 0 WebP matches quality 75 (%d bytes)", len(rawQ0))
	}
	if len(rawQ0) >= len(rawQ75) {
		t.Fatalf("quality 0 WebP len=%d not smaller than quality 75 len=%d", len(rawQ0), len(rawQ75))
	}
	if !bytes.Equal(rawDefault, rawQ75) {
		t.Fatalf("nil compression WebP len=%d differs from quality 75 len=%d", len(rawDefault), len(rawQ75))
	}
	decoded, err := decodeImage(rawQ0)
	if err != nil || decoded.Bounds().Dx() != 64 || decoded.Bounds().Dy() != 64 {
		t.Fatalf("decode quality 0 WebP failed: bounds=%v err=%v", decoded, err)
	}

	// 只指定 compressionQuality=0 不指定 MIME 时，已有 WebP 应按质量 0 重编码而非原样跳过
	reencoded, err := convertImageEvent(aistudio.Event{Kind: aistudio.EventMedia, InlineData: aistudio.NewBlob("image/webp", rawQ75)}, *gotOnlyQuality)
	if err != nil {
		t.Fatalf("convertImageEvent(quality 0 only): %v", err)
	}
	if bytes.Equal(reencoded.InlineData.Bytes(), rawQ75) || len(reencoded.InlineData.Bytes()) >= len(rawQ75) {
		t.Fatalf("quality 0 only did not re-encode WebP: got %d bytes vs input %d bytes", len(reencoded.InlineData.Bytes()), len(rawQ75))
	}
}
