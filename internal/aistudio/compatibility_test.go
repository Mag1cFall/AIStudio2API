package aistudio

import (
	"encoding/json"
	"strings"
	"testing"
)

// TestAttachYouTubeMediaPreservesText 验证普通文本与非空白字符在附加 YouTube 媒体时不被截断为空
func TestAttachYouTubeMediaPreservesText(t *testing.T) {
	content := Content{
		Role: RoleUser,
		Parts: []Part{
			{Text: "  normal text with space  "},
			{Text: "https://www.youtube.com/watch?v=dQw4w9WgXcQ"},
		},
	}
	attached := attachYouTubeMedia(content)
	if len(attached.Parts) != 2 {
		t.Fatalf("expected 2 parts (1 text + 1 external media), got %d: %#v", len(attached.Parts), attached.Parts)
	}
	if attached.Parts[0].Text != "  normal text with space  " {
		t.Fatalf("unexpected text: %q", attached.Parts[0].Text)
	}
	if attached.Parts[1].ExternalMedia == nil {
		t.Fatalf("expected external media part")
	}
	for _, text := range []string{"  https://example.com/article  ", "  https://youtube.com/playlist?list=abc  "} {
		got := attachYouTubeMedia(Content{Role: RoleUser, Parts: []Part{{Text: text}}})
		if len(got.Parts) != 1 || got.Parts[0].Text != text {
			t.Errorf("ordinary text changed: %#v", got)
		}
	}
}

// TestYouTubeLinksUseAgenticForSupportedModels 验证 YouTube 链接转换出的视频在模型支持 agentic_video 时自动使用 AGENTIC，其余模型与显式处理方式保持原值
func TestYouTubeLinksUseAgenticForSupportedModels(t *testing.T) {
	defaultsFor := func(t *testing.T, extraCaps ...int64) GenerationDefaults {
		t.Helper()
		row := listModelRowWithField79("gemini-youtube-test", nil, extraCaps...)
		raw, err := json.Marshal([]any{[]any{row}})
		if err != nil {
			t.Fatal(err)
		}
		catalog, err := parseModelCatalog(strings.NewReader(string(raw)))
		if err != nil {
			t.Fatal(err)
		}
		entry, ok := catalog.entries["gemini-youtube-test"]
		if !ok {
			t.Fatal("模型目录缺少测试模型")
		}
		return entry.defaults
	}
	findMedia := func(contents []Content) *Part {
		for index := range contents {
			for partIndex := range contents[index].Parts {
				if contents[index].Parts[partIndex].ExternalMedia != nil {
					return &contents[index].Parts[partIndex]
				}
			}
		}
		return nil
	}

	attached := attachYouTubeLinks([]Content{{Role: RoleUser, Parts: []Part{{Text: "总结 https://youtu.be/jNQXAC9IVRw"}}}})
	supported := defaultsFor(t, 69)
	if !supported.AgenticVideo {
		t.Fatalf("能力码 69 未启用 AgenticVideo: %+v", supported)
	}
	settings, _ := modelMediaSettings(attached, "", supported)
	if media := findMedia(settings); media == nil || media.MediaProcessing != "AGENTIC" {
		t.Fatalf("支持 agentic_video 的模型 mediaProcessing=%v", media)
	}
	if media := findMedia(attached); media == nil || media.MediaProcessing != "" {
		t.Fatalf("modelMediaSettings 修改了输入 contents: %#v", media)
	}

	unsupported := defaultsFor(t)
	if unsupported.AgenticVideo {
		t.Fatalf("模型不应启用 AgenticVideo: %+v", unsupported)
	}
	settings, _ = modelMediaSettings(attached, "", unsupported)
	if media := findMedia(settings); media == nil || media.MediaProcessing != "" {
		t.Fatalf("不支持 agentic_video 的模型 mediaProcessing=%v", media)
	}

	explicit := []Content{{Role: RoleUser, Parts: []Part{
		{ExternalMedia: &ExternalMedia{MIME: "video/*", URL: "https://www.youtube.com/watch?v=jNQXAC9IVRw"}, MediaProcessing: "STATIC", autoYouTubeAgentic: true},
		{ExternalMedia: &ExternalMedia{MIME: "video/*", URL: "https://www.youtube.com/watch?v=dQw4w9WgXcQ"}},
	}}}
	settings, _ = modelMediaSettings(explicit, "", supported)
	if settings[0].Parts[0].MediaProcessing != "STATIC" {
		t.Fatalf("显式 mediaProcessing=%q, want STATIC", settings[0].Parts[0].MediaProcessing)
	}
	if settings[0].Parts[1].MediaProcessing != "" {
		t.Fatalf("显式附件 mediaProcessing=%q, want empty", settings[0].Parts[1].MediaProcessing)
	}
}

// TestAttachYouTubeMediaVideoIDs 验证文本中只有 11 位视频 ID 的链接转为视频，链接在汉字与全角标点处结束，其余链接保留为文本
func TestAttachYouTubeMediaVideoIDs(t *testing.T) {
	for _, test := range []struct{ text, media, rest string }{
		{"用一句话总结https://youtu.be/jNQXAC9IVRw这个视频", "https://www.youtube.com/watch?v=jNQXAC9IVRw", "用一句话总结这个视频"},
		{"看看 https://www.youtube.com/watch?v=jNQXAC9IVRw，讲了什么", "https://www.youtube.com/watch?v=jNQXAC9IVRw", "看看 ，讲了什么"},
		{"Embed players with `https://www.youtube.com/embed/${videoId}`.", "", "Embed players with `https://www.youtube.com/embed/${videoId}`."},
		{"Template: https://www.youtube.com/watch?v=VIDEO_ID", "", "Template: https://www.youtube.com/watch?v=VIDEO_ID"},
		{"See https://youtu.be/abc", "", "See https://youtu.be/abc"},
	} {
		got := attachYouTubeMedia(Content{Role: RoleUser, Parts: []Part{{Text: test.text}}})
		var media, rest string
		for _, part := range got.Parts {
			if part.ExternalMedia != nil {
				media = part.ExternalMedia.URL
			}
			rest += part.Text
		}
		if media != test.media || rest != test.rest {
			t.Errorf("%q: media=%q text=%q", test.text, media, rest)
		}
	}
}
