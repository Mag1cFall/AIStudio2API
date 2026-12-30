package aistudio

import (
	"encoding/json"
	"strconv"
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
	attached := attachYouTubeMedia(content, false)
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
		got := attachYouTubeMedia(Content{Role: RoleUser, Parts: []Part{{Text: text}}}, false)
		if len(got.Parts) != 1 || got.Parts[0].Text != text {
			t.Errorf("ordinary text changed: %#v", got)
		}
	}
}

// TestYouTubeLinksUseAgenticForSupportedModels 验证链接处理方式设为 agentic 时，YouTube 链接转换出的视频在模型支持 agentic_video 时使用 AGENTIC，其余模型与显式处理方式保持原值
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

	attached := attachYouTubeLinks([]Content{{Role: RoleUser, Parts: []Part{{Text: "总结 https://youtu.be/jNQXAC9IVRw"}}}}, true)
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

// TestVideoProcessingMatchesOfficial 验证没有指定处理方式的视频按官网发送：默认开启 107 的模型为 AUTO，默认开启 69 的为 AGENTIC，两种都支持而都不默认开启的为 STATIC，其余模型不发送，包括请求写明的 STATIC
// 截取只在 STATIC 下有效，带截取的视频用 STATIC；链接处理方式不是 agentic 时，YouTube 链接转换出的视频与其余视频相同
func TestVideoProcessingMatchesOfficial(t *testing.T) {
	link := attachYouTubeLinks([]Content{{Role: RoleUser, Parts: []Part{{Text: "https://youtu.be/jNQXAC9IVRw"}}}}, false)[0].Parts[0]
	agentic := attachYouTubeLinks([]Content{{Role: RoleUser, Parts: []Part{{Text: "https://youtu.be/jNQXAC9IVRw"}}}}, true)[0].Parts[0]
	video := func(part Part) Part {
		part.File = &FileRef{ID: "file", MIME: "video/mp4"}
		return part
	}
	image := Part{InlineData: NewBlob("image/png", []byte("x"))}
	parts := []Part{link, agentic, video(Part{}), video(Part{VideoMetadata: &VideoMetadata{StartOffset: "5s"}}), video(Part{MediaProcessing: "STATIC"}), video(Part{MediaProcessing: "AUTO"}), image}
	for _, test := range []struct {
		name     string
		caps     []int64
		defaults []int64
		want     []string
	}{
		{"默认 AUTO", []int64{69, 107}, []int64{107}, []string{"AUTO", "AGENTIC", "AUTO", "STATIC", "STATIC", "AUTO", ""}},
		{"默认 AGENTIC", []int64{69, 107}, []int64{69}, []string{"AGENTIC", "AGENTIC", "AGENTIC", "STATIC", "STATIC", "AUTO", ""}},
		{"都不默认开启", []int64{69, 107}, nil, []string{"STATIC", "AGENTIC", "STATIC", "STATIC", "STATIC", "AUTO", ""}},
		{"都不支持", nil, nil, []string{"", "", "", "", "", "", ""}},
	} {
		capabilities := map[string]bool{}
		for _, code := range test.caps {
			capabilities["capability_code_"+strconv.FormatInt(code, 10)] = true
			if name, ok := capabilityNames[code]; ok {
				capabilities[name] = true
			}
		}
		for _, code := range test.defaults {
			capabilities["default_capability_code_"+strconv.FormatInt(code, 10)] = true
		}
		defaults, err := decodeGenerationDefaults(nil, "", nil, capabilities, InteractionRouting{})
		if err != nil {
			t.Fatal(err)
		}
		contents, _ := modelMediaSettings([]Content{{Role: RoleUser, Parts: parts}}, "", defaults)
		for index, part := range contents[0].Parts {
			if part.MediaProcessing != test.want[index] {
				t.Errorf("%s 第 %d 个附件 mediaProcessing=%q，应为 %q", test.name, index+1, part.MediaProcessing, test.want[index])
			}
		}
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
		got := attachYouTubeMedia(Content{Role: RoleUser, Parts: []Part{{Text: test.text}}}, false)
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

// TestFileMIMEFilledPerRequest 验证只写文件 ID 的视频按上传时的 MIME 取处理方式，已写的 MIME 保留；多个请求共用的 FileRef 不被改写
func TestFileMIMEFilledPerRequest(t *testing.T) {
	account := &Account{ID: "a@example.com", Config: AccountConfig{Enabled: true}, State: AccountReady}
	pool := NewAccountPool([]*Account{account}, 1)
	account.runtime.Resources = map[string]ResourceBinding{"video": {Kind: "drive-file", Name: "v.mp4", MIME: "video/mp4", Size: 1, Purpose: "user_data"}}
	pool.resources["video"] = account.ID
	shared := []Content{{Role: RoleUser, Parts: []Part{{File: &FileRef{ID: "video"}}, {File: &FileRef{ID: "video", MIME: "video/webm"}}}}}
	filled := pool.withFileMIME(t.Context(), shared)
	if got := []string{filled[0].Parts[0].File.MIME, filled[0].Parts[1].File.MIME}; got[0] != "video/mp4" || got[1] != "video/webm" {
		t.Fatalf("补写后的 MIME = %q", got)
	}
	if shared[0].Parts[0].File.MIME != "" {
		t.Fatalf("共用的 FileRef 被改写为 %q", shared[0].Parts[0].File.MIME)
	}
	settings, _ := modelMediaSettings(filled, "", GenerationDefaults{AgenticVideo: true, AutoMediaProcessing: true, DefaultMediaProcessing: "AUTO"})
	if got := settings[0].Parts[0].MediaProcessing; got != "AUTO" {
		t.Fatalf("只写文件 ID 的视频 mediaProcessing = %q", got)
	}
}
