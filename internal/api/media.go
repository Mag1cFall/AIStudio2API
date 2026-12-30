package api

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/color/palette"
	"image/draw"
	"image/gif"
	"image/jpeg"
	"log/slog"
	"math"
	"mime"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unsafe"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/base64simd"
	"github.com/Mag1cFall/AIStudio2API/internal/imagecodec"
	jpegdecode "github.com/Mag1cFall/AIStudio2API/internal/imagecodec/jpeg"
	"github.com/Mag1cFall/AIStudio2API/internal/imagecodec/libwebp"
)

type openAIImageRequest struct {
	Model          string `json:"model"`
	Prompt         string `json:"prompt"`
	N              int    `json:"n"`
	Size           string `json:"size"`
	Quality        string `json:"quality"`
	Background     string `json:"background"`
	Complexity     string `json:"complexity"`
	ResponseFormat string `json:"response_format"`
	Stream         bool   `json:"stream"`
	// OutputFormat 与 OutputCompression 是输出图片的编码与 JPEG、WebP 压缩级别
	OutputFormat      string `json:"output_format"`
	OutputCompression *int   `json:"output_compression"`
	// FrameCount 与 FrameDurationMs 是 GIF 动图的帧数（2-16，默认 9）与每帧时长（毫秒，默认 200）
	FrameCount      *int `json:"frame_count"`
	FrameDurationMs *int `json:"frame_duration_ms"`
	// SafetyIdentifier 与 User 是调用方的终端用户标识，响应回传其中非空的一个
	SafetyIdentifier string `json:"safety_identifier"`
	User             string `json:"user"`
}

type openAISpeechRequest struct {
	Model          string          `json:"model"`
	Input          string          `json:"input"`
	Voice          json.RawMessage `json:"voice"`
	ResponseFormat string          `json:"response_format"`
	Speed          float64         `json:"speed"`
	Instructions   string          `json:"instructions"`
	Temperature    *float64        `json:"temperature"`
	// StreamFormat 为 sse 时以 speech.audio.delta 与 speech.audio.done 事件输出，省略或为 audio 时返回音频文件
	StreamFormat string `json:"stream_format"`
}

func (s *server) handleOpenAIImages(w http.ResponseWriter, r *http.Request) {
	var request openAIImageRequest
	if err := decodeJSON(r, &request); err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	s.writeOpenAIImages(w, r, request, nil, "image_generation")
}

// writeOpenAIImages 按 n 生成图片并写入 OpenAI 图像响应，inputs 作为前置参考图与说明拼入提示词
// 流式模式下每张结果图发送一条 <event>.completed 事件
func (s *server) writeOpenAIImages(w http.ResponseWriter, r *http.Request, request openAIImageRequest, inputs []aistudio.Part, event string) {
	if strings.TrimSpace(request.Prompt) == "" {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "prompt is required")
		return
	}
	if request.N == 0 {
		request.N = 1
	}
	if request.N < 1 || request.N > maxImageCount {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", fmt.Sprintf("n must be between 1 and %d", maxImageCount))
		return
	}
	models, err := s.service.Models(r.Context())
	if err != nil {
		if shouldWriteRequestError(r, err) {
			writeOpenAIRequestError(w, err)
		}
		return
	}
	if request.Model == "" {
		request.Model = defaultCatalogModel(models, func(model aistudio.Model) bool {
			return model.Capabilities["image_route"] && slices.Contains(model.Methods, "generateContent")
		})
	}
	if request.Model == "" {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "model is required")
		return
	}
	if !request.Stream {
		var stopKeepalive func()
		w, stopKeepalive = s.nonstreamKeepalive(w, r)
		defer stopKeepalive()
	}
	search := s.prepareSearch(aistudio.GenerateRequest{Model: request.Model})
	model, _ := LookupPublicModel(models, search.Model)
	imageConfig, err := openAIImageConfig(request.Size, request.Quality, request.Background, request.OutputFormat, model)
	if err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	target, _ := openAIImageSize(request.Size)
	format, compression, err := openAIImageEncoding(request.OutputFormat, request.OutputCompression)
	if err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	gifFrames, gifDelayCS, err := openAIGIFOptions(format, request.FrameCount, request.FrameDurationMs)
	if err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	promptText := request.Prompt
	if format == "image/gif" {
		promptText += "\n\n" + gifAnimationInstruction(gifFrames)
	}
	var stream *streamKeepalive
	if request.Stream {
		stream = keepStreamAlive(w, sseHeartbeat)
		defer stream.stop()
	}
	// streamed 在流式响应头已由心跳写出时以 SSE 错误事件写出 err 并返回 true
	streamed := func(err error) bool {
		if stream == nil || !stream.stop() {
			return false
		}
		writeOpenAISSEError(stream, err)
		return true
	}
	created := time.Now().Unix()
	// convert 把一次生成的图片转换为响应项，返回最后一张图片的尺寸与背景
	convert := func(result generationResult) (items []map[string]any, size image.Point, background string, err error) {
		appendImage := func(media aistudio.Blob, itemSize image.Point, itemBackground string) {
			size, background = itemSize, itemBackground
			item := map[string]any{}
			if request.Stream {
				item["type"] = event + ".completed"
				item["b64_json"] = aistudio.Base64JSON(&media)
				item["created_at"] = created
				item["output_format"] = openAIImageFormatName(format)
				item["size"], item["quality"], item["background"] = fmt.Sprintf("%dx%d", size.X, size.Y), openAIImageQuality(request.Quality, imageConfig, size), background
				item["usage"] = openAIImageUsage(result.usage)
				if identifier := cmp.Or(request.SafetyIdentifier, request.User); identifier != "" {
					item["safety_identifier"] = identifier
				}
			} else if request.ResponseFormat == "url" {
				encoded := string(media.RawBase64())
				if encoded == "" {
					encoded = base64simd.EncodeToString(media.Bytes())
				}
				item["url"] = "data:" + media.MIME + ";base64," + encoded
			} else {
				item["b64_json"] = aistudio.Base64JSON(&media)
			}
			if result.text.Len() > 0 {
				item["revised_prompt"] = result.text.String()
			}
			items = append(items, item)
		}
		if format == "image/gif" {
			var frames []aistudio.Blob
			for _, media := range result.media {
				if strings.HasPrefix(media.MIME, "image/") {
					frames = append(frames, media)
				}
			}
			if len(frames) > 0 {
				if len(frames) < gifFrames {
					recordShortGIFFrames(r.Context(), gifFrames, len(frames))
				}
				anim, itemSize, err := encodeAnimatedGIF(frames, target, gifDelayCS)
				if err != nil {
					return nil, size, background, err
				}
				appendImage(anim, itemSize, openAIImageBackground(frames[0].MIME, format))
			}
		} else {
			hasSVG := format == "image/svg+xml" && slices.ContainsFunc(result.media, func(item aistudio.Blob) bool {
				return strings.EqualFold(item.MIME, "image/svg+xml")
			})
			for _, media := range result.media {
				if !strings.HasPrefix(media.MIME, "image/") {
					continue
				}
				isSVG := strings.EqualFold(media.MIME, "image/svg+xml")
				if hasSVG && !isSVG {
					continue
				}
				bg := openAIImageBackground(media.MIME, format)
				var itemSize image.Point
				if isSVG {
					itemSize = svgDimensions(media.Bytes())
					if itemSize == (image.Point{}) {
						itemSize = target
					}
				} else {
					media, itemSize, err = fitImage(media, target, format, compression)
					if err != nil {
						return nil, size, background, err
					}
				}
				appendImage(media, itemSize, bg)
			}
		}
		if len(items) == 0 {
			message := "AI Studio did not return an image"
			if reason := result.finishReason; reason != "" && reason != "stop" {
				message += ": finish reason " + reason
			}
			return nil, size, background, errors.New(message)
		}
		return items, size, background, nil
	}
	// mu 保护 outputs、convertErr 与流式输出，并使图片逐张转换，同时只有一张解码后的图片在内存中
	var mu sync.Mutex
	var convertErr error
	type imageOutput struct {
		items      []map[string]any
		size       image.Point
		background string
	}
	outputs := make([]imageOutput, request.N)
	results, err := s.generateImages(r.Context(), aistudio.GenerateRequest{
		Unary: true,
		Model: search.Model,
		Tools: search.Tools,
		Contents: []aistudio.Content{{
			Role: aistudio.RoleUser, Parts: append(inputs, aistudio.Part{Text: promptText}),
		}},
		Config: aistudio.GenerationConfig{
			ResponseModalities: []aistudio.ResponseModality{aistudio.ResponseModalityImage, aistudio.ResponseModalityText},
			ReasoningEffort:    request.Complexity,
			ImageConfig:        imageConfig,
		},
	}, request.N, request.Stream, func(index int, result generationResult) error {
		mu.Lock()
		defer mu.Unlock()
		items, size, background, err := convert(result)
		if err != nil {
			convertErr = cmp.Or(convertErr, err)
			return err
		}
		if stream == nil {
			outputs[index] = imageOutput{items: items, size: size, background: background}
			return nil
		}
		if err := stream.open(); err != nil {
			return err
		}
		for _, item := range items {
			if err := writeSSE(stream, item["type"].(string), officialOrder("openai", item)); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		switch {
		case !shouldWriteRequestError(r, err) || streamed(err):
		case err == convertErr:
			writeOpenAIFailure(w, http.StatusBadGateway, "upstream_error", err)
		default:
			writeOpenAIRequestError(w, err)
		}
		return
	}
	if request.Stream {
		return
	}
	data := make([]map[string]any, 0, len(outputs))
	usages := make([]*aistudio.Usage, 0, len(results))
	for index, output := range outputs {
		data = append(data, output.items...)
		usages = append(usages, results[index].usage)
	}
	last := outputs[len(outputs)-1]
	body := map[string]any{
		"created": created, "data": data, "background": last.background, "output_format": openAIImageFormatName(format),
		"quality": openAIImageQuality(request.Quality, imageConfig, last.size), "size": fmt.Sprintf("%dx%d", last.size.X, last.size.Y), "usage": openAIImageUsage(usages...),
	}
	if identifier := cmp.Or(request.SafetyIdentifier, request.User); identifier != "" {
		body["safety_identifier"] = identifier
	}
	writeJSON(w, http.StatusOK, officialOrder("openai", body))
}

// maxImageCount 是 OpenAI Images n 的上限
const maxImageCount = 10

// generateImages 按 count 并发生成图片并按序返回结果，每次生成结束时在各自的协程中调用 finish
// 任一生成或 finish 失败时返回首个错误；partial 为 true 时已发往上游的其余生成照常完成并调用 finish，否则取消其余生成
func (s *server) generateImages(ctx context.Context, request aistudio.GenerateRequest, count int, partial bool, finish func(int, generationResult) error) ([]generationResult, error) {
	request.ID = newID("image")
	images := s.startChatChoices(ctx, request, count, false)
	defer images.cancel()
	images.partial = partial && count > 1
	if err := images.err; err != nil {
		images.settle(ctx)
		return nil, err
	}
	results, err := images.run(func(index int, stream eventStream) (generationResult, error) {
		result, err := collectStreamEvents(images.ctx, stream, nil, false)
		if err == nil {
			err = finish(index, result)
			result.media, result.events = nil, nil
		}
		return result, err
	})
	images.settle(ctx)
	images.record(ctx, results)
	return results, err
}

func defaultCatalogModel(models []aistudio.Model, match func(aistudio.Model) bool) string {
	for _, model := range models {
		if match(model) {
			return model.ID
		}
	}
	return ""
}

// openAIImageAspectRatios 为模型目录未列出宽高比时的候选宽高比
var openAIImageAspectRatios = []string{"1:1", "2:3", "3:2", "3:4", "4:3", "4:5", "5:4", "9:16", "16:9", "21:9"}

// imageBackground 校验图片背景取值并转为小写的 auto、opaque 或 transparent，接受 Gemini 的 BACKGROUND_ 前缀，空值原样返回
func imageBackground(value string) (string, error) {
	switch value = strings.TrimPrefix(strings.ToLower(strings.TrimSpace(value)), "background_"); value {
	case "", "auto", "opaque", "transparent":
		return value, nil
	}
	return "", fmt.Errorf("background must be auto, opaque or transparent")
}

// openAIImageBackground 返回响应中的 background：上游以 PNG 返回的图片带透明通道，输出编码保留它时为 transparent，其余为 opaque
func openAIImageBackground(upstreamMIME, outputMIME string) string {
	if strings.HasPrefix(upstreamMIME, "image/png") && outputMIME != "image/jpeg" {
		return "transparent"
	}
	return "opaque"
}

// openAIImageConfig 将 OpenAI 图片参数映射为上游 ImageConfig
// 支持自定义像素尺寸的模型在 size 位于 [256, 4096] 且为 64 倍数、且未被 quality 提高分辨率时直传 WxH
// output_format 为 svg 时开启 svg_layering，为 gif 且未指定 size 与 quality 时默认分辨率 1K
func openAIImageConfig(size string, quality string, background string, outputFormat string, model aistudio.Model) (*aistudio.ImageConfig, error) {
	config := &aistudio.ImageConfig{}
	target, err := openAIImageSize(size)
	if err != nil {
		return nil, err
	}
	if config.Background, err = imageBackground(background); err != nil {
		return nil, err
	}
	switch strings.ToLower(strings.TrimSpace(outputFormat)) {
	case "svg":
		config.Task = "svg_layering"
	case "png":
		config.OutputMIME = "image/png"
	case "jpeg", "jpg":
		if config.Background != "transparent" {
			config.OutputMIME = "image/jpeg"
		}
	}
	options := model.CapabilityOptions
	resolutions := options["image_output_resolutions"]
	var requested string
	switch strings.ToLower(strings.TrimSpace(quality)) {
	case "", "auto":
	case "low", "standard":
		requested = "1K"
	case "medium", "hd":
		requested = "2K"
	case "high", "xhigh", "max":
		requested = "4K"
	default:
		return nil, fmt.Errorf("quality must be auto, low, medium, high, xhigh, max, standard or hd")
	}
	if requested == "" && target == (image.Point{}) && strings.EqualFold(strings.TrimSpace(outputFormat), "gif") {
		requested = "1K"
	}
	if requested != "" && len(resolutions) > 0 {
		pixels, _ := imageResolutionPixels(requested)
		requested = aistudio.NearestOption(pixels, resolutions, imageResolutionPixels)
	}
	customSize := target != (image.Point{}) &&
		(model.Capabilities["capability_code_102"] || model.Capabilities["capability_code_103"]) &&
		target.X >= 256 && target.Y >= 256 && target.X <= 4096 && target.Y <= 4096 &&
		target.X%64 == 0 && target.Y%64 == 0
	if target != (image.Point{}) {
		requestedPixels, _ := imageResolutionPixels(requested)
		if customSize && requestedPixels <= math.Sqrt(float64(target.X)*float64(target.Y)) {
			config.ImageSize = fmt.Sprintf("%dx%d", target.X, target.Y)
		} else {
			ratios := options["image_aspect_ratios"]
			if len(ratios) == 0 {
				ratios = openAIImageAspectRatios
			}
			config.AspectRatio = aistudio.NearestOption(math.Log(float64(target.X))-math.Log(float64(target.Y)), ratios, aistudio.AspectRatioLog)
			config.ImageSize = imageResolutionCovering(math.Sqrt(float64(target.X)*float64(target.Y)), resolutions)
		}
	}
	if requested != "" && !strings.Contains(config.ImageSize, "x") {
		current, _ := imageResolutionPixels(config.ImageSize)
		if pixels, _ := imageResolutionPixels(requested); pixels > current {
			config.ImageSize = requested
		}
	}
	if *config == (aistudio.ImageConfig{}) {
		return nil, nil
	}
	return config, nil
}

// openAIImageSize 解析 OpenAI size 的 WIDTHxHEIGHT，auto 或省略时为零
func openAIImageSize(size string) (image.Point, error) {
	size = strings.ToLower(strings.TrimSpace(size))
	if size == "" || size == "auto" {
		return image.Point{}, nil
	}
	widthText, heightText, ok := strings.Cut(size, "x")
	width, widthErr := strconv.Atoi(widthText)
	height, heightErr := strconv.Atoi(heightText)
	if !ok || widthErr != nil || heightErr != nil || width <= 0 || height <= 0 {
		return image.Point{}, fmt.Errorf("size must be auto or WIDTHxHEIGHT")
	}
	return image.Pt(width, height), nil
}

// imageResolutionCovering 返回分辨率选项中边长不小于 edge 的最小一档，edge 超过全部选项时返回最大一档，没有选项时为空
func imageResolutionCovering(edge float64, resolutions []string) string {
	covering, coveringPixels := "", math.Inf(1)
	largest, largestPixels := "", 0.0
	for _, option := range resolutions {
		pixels, ok := imageResolutionPixels(option)
		switch {
		case !ok:
		case pixels >= edge && pixels < coveringPixels:
			covering, coveringPixels = option, pixels
		case pixels > largestPixels:
			largest, largestPixels = option, pixels
		}
	}
	return cmp.Or(covering, largest)
}

// openAIImageQuality 计算响应的 quality：请求的 low/medium/high/xhigh/max 原样返回
// 其余情况按配置分辨率（未指定或为 WxH 时按输出总像素 >8M/>2M 分档）映射为 high、medium 或 low
func openAIImageQuality(quality string, config *aistudio.ImageConfig, size image.Point) string {
	switch quality = strings.ToLower(strings.TrimSpace(quality)); quality {
	case "low", "medium", "high", "xhigh", "max":
		return quality
	}
	resolution := ""
	if config != nil {
		resolution = config.ImageSize
	}
	if pixels := size.X * size.Y; resolution == "" || strings.EqualFold(resolution, "auto") || strings.Contains(resolution, "x") {
		switch {
		case pixels > 8<<20:
			resolution = "4K"
		case pixels > 2<<20:
			resolution = "2K"
		}
	}
	switch resolution {
	case "4K", "8K":
		return "high"
	case "2K":
		return "medium"
	}
	return "low"
}

// openAIImageEncoding 解析 output_format 为 MIME、output_compression 为 JPEG/WebP 质量（默认 PNG、100）
func openAIImageEncoding(format string, compression *int) (string, int, error) {
	quality := 100
	if compression != nil {
		if *compression < 0 || *compression > 100 {
			return "", 0, fmt.Errorf("output_compression must be between 0 and 100")
		}
		quality = *compression
	}
	switch strings.ToLower(strings.TrimSpace(format)) {
	case "", "png":
		return "image/png", quality, nil
	case "jpeg", "jpg":
		return "image/jpeg", quality, nil
	case "webp":
		return "image/webp", quality, nil
	case "gif":
		return "image/gif", quality, nil
	case "svg":
		return "image/svg+xml", quality, nil
	}
	return "", 0, fmt.Errorf("output_format must be png, jpeg, webp, gif or svg")
}

// openAIGIFOptions 校验并返回 GIF 帧数（2-16，默认 9）与帧间隔（单位 10 ms）
// frame_duration_ms 默认 200 ms，按 10 ms 四舍五入并限制在 [1, 65535]
func openAIGIFOptions(format string, frameCount, frameDurationMs *int) (int, int, error) {
	if frameCount != nil && (*frameCount < 2 || *frameCount > 16) {
		return 0, 0, fmt.Errorf("frame_count must be between 2 and 16")
	}
	if frameDurationMs != nil && *frameDurationMs <= 0 {
		return 0, 0, fmt.Errorf("frame_duration_ms must be positive")
	}
	if format != "image/gif" {
		return 0, 0, nil
	}
	count := 9
	if frameCount != nil {
		count = *frameCount
	}
	durationMs := 200
	if frameDurationMs != nil {
		durationMs = *frameDurationMs
	}
	delayCS := min(max((durationMs+5)/10, 1), 65535)
	return count, delayCS, nil
}

func gifAnimationInstruction(count int) string {
	return fmt.Sprintf("Generate a %d-frame looping animation as %d separate images in this single response (one image per frame, identical framing, background, and size).", count, count)
}

func recordShortGIFFrames(ctx context.Context, requested, returned int) {
	detail := fmt.Sprintf("请求 %d 帧，上游返回 %d 帧", requested, returned)
	slog.Warn(detail, "requested", requested, "returned", returned)
	if ctx != nil {
		SetAccessLogTrailingError(ctx, errors.New(detail))
	}
}

// encodeAnimatedGIF 把单次响应中的一帧或多帧图片统一尺寸并合成为 GIF89a（多帧循环），带透明像素时保留透明索引
func encodeAnimatedGIF(frames []aistudio.Blob, size image.Point, delayCS int) (aistudio.Blob, image.Point, error) {
	decoded := make([]image.Image, 0, len(frames))
	var canvas image.Point
	transparent := false
	for _, frame := range frames {
		img, err := decodeImage(frame.Bytes())
		if err != nil {
			return aistudio.Blob{}, image.Point{}, fmt.Errorf("decode %s frame: %w", frame.MIME, err)
		}
		if canvas == (image.Point{}) {
			bounds := img.Bounds().Size()
			if size != (image.Point{}) && bounds.X >= size.X && bounds.Y >= size.Y {
				canvas = size
			} else {
				canvas = bounds
			}
		}
		if img.Bounds().Size() != canvas {
			img = coverImage(img, canvas)
		}
		if !transparent {
			transparent = imageHasTransparency(img)
		}
		decoded = append(decoded, img)
	}
	pal := color.Palette(palette.Plan9)
	disposal := byte(gif.DisposalNone)
	if transparent {
		pal = make(color.Palette, 256)
		copy(pal[:255], palette.Plan9[:255])
		pal[255] = color.RGBA{}
		disposal = gif.DisposalBackground
	}
	rect := image.Rect(0, 0, canvas.X, canvas.Y)
	anim := gif.GIF{
		Image:     make([]*image.Paletted, len(decoded)),
		Delay:     make([]int, len(decoded)),
		Disposal:  make([]byte, len(decoded)),
		LoopCount: 0,
		Config:    image.Config{ColorModel: pal, Width: canvas.X, Height: canvas.Y},
	}
	for i, img := range decoded {
		p := image.NewPaletted(rect, pal)
		if transparent {
			opaquePal := pal[:255]
			draw.FloydSteinberg.Draw(p, rect, img, img.Bounds().Min)
			bounds := img.Bounds()
			for y := 0; y < canvas.Y; y++ {
				for x := 0; x < canvas.X; x++ {
					_, _, _, a := img.At(bounds.Min.X+x, bounds.Min.Y+y).RGBA()
					if a < 0x8000 {
						p.SetColorIndex(x, y, 255)
					} else if p.ColorIndexAt(x, y) == 255 {
						p.SetColorIndex(x, y, uint8(opaquePal.Index(img.At(bounds.Min.X+x, bounds.Min.Y+y))))
					}
				}
			}
		} else {
			draw.FloydSteinberg.Draw(p, rect, img, img.Bounds().Min)
		}
		anim.Image[i] = p
		if len(decoded) > 1 {
			anim.Delay[i] = delayCS
			anim.Disposal[i] = disposal
		}
	}
	var buf bytes.Buffer
	if err := gif.EncodeAll(&buf, &anim); err != nil {
		return aistudio.Blob{}, image.Point{}, fmt.Errorf("encode animated gif: %w", err)
	}
	return aistudio.Blob{MIME: "image/gif", Data: buf.Bytes()}, canvas, nil
}

func imageHasTransparency(img image.Image) bool {
	if opaque, ok := img.(interface{ Opaque() bool }); ok {
		return !opaque.Opaque()
	}
	b := img.Bounds()
	for y := b.Min.Y; y < b.Max.Y; y++ {
		for x := b.Min.X; x < b.Max.X; x++ {
			if _, _, _, a := img.At(x, y).RGBA(); a < 0xffff {
				return true
			}
		}
	}
	return false
}

func openAIImageFormatName(mimeType string) string {
	if strings.EqualFold(mimeType, "image/svg+xml") {
		return "svg"
	}
	return strings.TrimPrefix(mimeType, "image/")
}

// openAIImageUsage 合计上游用量为 OpenAI 图片用量，输入与输出的图片与文本 token 取上游按模态细分的 IMAGE 与 TEXT 计数
func openAIImageUsage(usages ...*aistudio.Usage) map[string]any {
	var input, output, total, inputText, inputImages, outputText, outputImages int64
	for _, usage := range usages {
		if usage == nil {
			continue
		}
		input += usage.InputTokens
		output += usage.OutputTokens
		total += usage.TotalTokens
		if usage.Details != nil {
			inputText += modalityTokens(usage.Details.PromptTokensDetails, "TEXT")
			inputImages += modalityTokens(usage.Details.PromptTokensDetails, "IMAGE")
			outputText += modalityTokens(usage.Details.CandidatesTokensDetails, "TEXT")
			outputImages += modalityTokens(usage.Details.CandidatesTokensDetails, "IMAGE")
		}
	}
	return map[string]any{
		"input_tokens":          input,
		"input_tokens_details":  map[string]any{"image_tokens": inputImages, "text_tokens": inputText},
		"output_tokens":         output,
		"output_tokens_details": map[string]any{"image_tokens": outputImages, "text_tokens": outputText},
		"total_tokens":          total,
	}
}

// imageConfig 只读图片头，返回宽高与颜色模型
func imageConfig(raw []byte) (image.Config, error) {
	if libwebp.IsWebP(raw) {
		return libwebp.DecodeConfigBytes(raw)
	}
	config, _, err := image.DecodeConfig(bytes.NewReader(raw))
	return config, err
}

// fitImage 把图片居中裁切缩放为 size 并编码为 mimeType，返回实际尺寸；size 为零或图片任一边小于 size 时保持原尺寸，不放大
func fitImage(media aistudio.Blob, size image.Point, mimeType string, compression int) (aistudio.Blob, image.Point, error) {
	raw := media.Bytes()
	config, err := imageConfig(raw)
	if err != nil {
		return media, image.Point{}, fmt.Errorf("decode %s output: %w", media.MIME, err)
	}
	bounds := image.Pt(config.Width, config.Height)
	resize := size != (image.Point{}) && bounds != size && bounds.X >= size.X && bounds.Y >= size.Y
	if !resize && media.MIME == mimeType && (mimeType == "image/png" || compression == 100) {
		return media, bounds, nil
	}
	decoded, err := decodeImage(raw)
	if err != nil {
		return media, image.Point{}, fmt.Errorf("decode %s output: %w", media.MIME, err)
	}
	if resize {
		decoded = coverImage(decoded, size)
	}
	encoded, err := encodeImage(decoded, mimeType, compression)
	if err != nil {
		return media, image.Point{}, fmt.Errorf("convert %s output to %s: %w", media.MIME, mimeType, err)
	}
	return aistudio.Blob{MIME: mimeType, Data: encoded}, decoded.Bounds().Size(), nil
}

// decodeImage 以 imagecodec/jpeg 解码 JPEG、libwebp 解码 WebP，其余格式经 image.Decode 解码
func decodeImage(data []byte) (image.Image, error) {
	if bytes.HasPrefix(data, []byte("\xff\xd8")) {
		return jpegdecode.Decode(data)
	}
	if libwebp.IsWebP(data) {
		return libwebp.DecodeBytes(data)
	}
	decoded, _, err := image.Decode(bytes.NewReader(data))
	return decoded, err
}

// coverImage 从图片中央取与 size 同宽高比的最大区域，缩放为 size
func coverImage(source image.Image, size image.Point) image.Image {
	crop := source.Bounds()
	if crop.Dx()*size.Y > crop.Dy()*size.X {
		width := crop.Dy() * size.X / size.Y
		crop.Min.X += (crop.Dx() - width) / 2
		crop.Max.X = crop.Min.X + width
	} else {
		height := crop.Dx() * size.Y / size.X
		crop.Min.Y += (crop.Dy() - height) / 2
		crop.Max.Y = crop.Min.Y + height
	}
	return imagecodec.Scale(source, crop, size)
}

// encodeImage 将图片编码为 PNG、JPEG 或 WebP；quality 用于 JPEG/WebP，YCbCr 转 PNG 前先转为 RGBA
func encodeImage(img image.Image, mimeType string, quality int) ([]byte, error) {
	var encoded bytes.Buffer
	var err error
	switch mimeType {
	case "image/jpeg":
		err = jpeg.Encode(&encoded, img, &jpeg.Options{Quality: quality})
	case "image/webp":
		err = libwebp.Encode(&encoded, img, quality)
	default:
		if ycbcr, ok := img.(*image.YCbCr); ok {
			img = imagecodec.YCbCrToRGBA(ycbcr)
		}
		err = imagecodec.EncodePNG(&encoded, img)
	}
	return encoded.Bytes(), err
}

// imageResolutionPixels 返回 512、1K 等图片分辨率的长边像素
func imageResolutionPixels(value string) (float64, bool) {
	value = strings.ToUpper(strings.TrimSpace(value))
	scale := 1
	if strings.HasSuffix(value, "K") {
		scale = 1024
	}
	number, err := strconv.Atoi(strings.TrimSuffix(value, "K"))
	if err != nil || number <= 0 {
		return 0, false
	}
	return float64(number * scale), true
}

func (s *server) handleOpenAISpeech(w http.ResponseWriter, r *http.Request) {
	var request openAISpeechRequest
	if err := decodeJSON(r, &request); err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	if request.Model == "" || strings.TrimSpace(request.Input) == "" {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "model and input are required")
		return
	}
	voice, err := openAIVoice(request.Voice)
	if err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	if request.Speed != 0 && (request.Speed < 0.25 || request.Speed > 4) {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "speed must be between 0.25 and 4.0")
		return
	}
	format := strings.ToLower(strings.TrimSpace(request.ResponseFormat))
	if format == "" {
		format = "mp3"
	}
	if err := speechFormatError(format); err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	streamFormat := strings.TrimSpace(request.StreamFormat)
	if streamFormat != "" && streamFormat != "audio" && streamFormat != "sse" {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "stream_format must be audio or sse")
		return
	}
	part := aistudio.Part{Text: strings.TrimSpace(request.Input)}
	style := strings.TrimSpace(request.Instructions)
	if request.Speed != 0 && request.Speed != 1 {
		style = strings.TrimSpace(fmt.Sprintf("%s Speak at %g times the normal speaking rate.", style, request.Speed))
	}
	if style != "" {
		part.SpeechMetadata = &aistudio.SpeechMetadata{Style: style}
	}
	encoder := &speechEncoder{format: format}
	events, err := s.generate(r.Context(), aistudio.GenerateRequest{
		ID:    newID("speech"),
		Unary: streamFormat != "sse" && !encoder.streams(),
		Model: request.Model,
		Contents: []aistudio.Content{{
			Role: aistudio.RoleUser, Parts: []aistudio.Part{part},
		}},
		Config: aistudio.GenerationConfig{
			ResponseModalities: []aistudio.ResponseModality{aistudio.ResponseModalityAudio},
			SpeechConfig:       &aistudio.SpeechConfig{VoiceName: voice},
			Temperature:        request.Temperature,
		},
	})
	if err != nil {
		if shouldWriteRequestError(r, err) {
			writeOpenAIRequestError(w, err)
		}
		return
	}
	if streamFormat == "sse" {
		streamSpeech(w, r, events, encoder)
		return
	}
	writeSpeech(w, r, events, encoder)
}

// writeSpeech 把编码后的音频作为响应正文，已能确定的部分收到即写出
// 写出首段后出错时直接断开连接，客户端据此得知音频不完整
func writeSpeech(w http.ResponseWriter, r *http.Request, events <-chan aistudio.Event, encoder *speechEncoder) {
	started := false
	var encodeErr error
	_, err := collectStreamEvents(r.Context(), eventStream{ch: events}, func(event aistudio.Event) error {
		if !audioEvent(event) {
			return nil
		}
		data, err := encoder.write(*event.InlineData)
		if err != nil || len(data) == 0 {
			encodeErr = err
			return err
		}
		if !started {
			started = true
			w.Header().Set("Content-Type", encoder.contentType)
		}
		if _, err := w.Write(data); err != nil {
			return err
		}
		return flushResponse(w)
	}, true)
	var rest []byte
	if err == nil {
		rest, err = encoder.close()
		encodeErr = err
	}
	switch {
	case err != nil && started:
		SetAccessLogError(r.Context(), err)
		if connection, _, hijackErr := http.NewResponseController(w).Hijack(); hijackErr == nil {
			_ = connection.Close()
		}
		return
	case encodeErr != nil:
		writeOpenAIFailure(w, http.StatusBadGateway, "upstream_error", err)
		return
	case err != nil:
		if shouldWriteRequestError(r, err) {
			writeOpenAIRequestError(w, err)
		}
		return
	case !started:
		w.Header().Set("Content-Type", encoder.contentType)
		w.Header().Set("Content-Length", strconv.Itoa(len(rest)))
	}
	_, _ = w.Write(rest)
}

// streamSpeech 以 speech.audio.delta 写出编码后的音频，已能确定的部分收到即写出，最后写出带用量的 speech.audio.done
func streamSpeech(w http.ResponseWriter, r *http.Request, events <-chan aistudio.Event, encoder *speechEncoder) {
	stream, err := openStream(w, sseHeartbeat)
	defer stream.stop()
	if err != nil {
		return
	}
	w = stream
	delta := func(audio string) error {
		if audio == "" {
			return nil
		}
		return writeSSE(w, "", map[string]any{"type": "speech.audio.delta", "audio": audio})
	}
	result, err := collectStreamEvents(r.Context(), eventStream{ch: events}, func(event aistudio.Event) error {
		if !audioEvent(event) {
			return nil
		}
		audio, err := encoder.writeBase64(*event.InlineData)
		if err != nil {
			return err
		}
		return delta(audio)
	}, true)
	if err == nil {
		var audio string
		if audio, err = encoder.closeBase64(); err == nil {
			err = delta(audio)
		}
	}
	if err != nil {
		if shouldWriteRequestError(r, err) {
			writeOpenAISSEError(w, err)
		}
		return
	}
	usage := aistudio.Usage{}
	if result.usage != nil {
		usage = *result.usage
	}
	_ = writeSSE(w, "", map[string]any{"type": "speech.audio.done", "usage": map[string]any{
		"input_tokens": usage.InputTokens, "output_tokens": usage.OutputTokens, "total_tokens": usage.TotalTokens,
	}})
}

func speechFormatError(format string) error {
	if _, ok := audioContentTypes[format]; ok || format == "wav" || format == "pcm" {
		return nil
	}
	return fmt.Errorf("response_format must be mp3, opus, aac, flac, wav or pcm")
}

// outputImageFormat 是响应层要求的图片输出格式与压缩率，Compression 为 nil 表示默认质量
type outputImageFormat struct {
	MIME        string
	Compression *int
}

// convertImageEvent 按目标格式与压缩率转换非 SVG 图片事件，原生编码已一致且未指定压缩率时原样返回
func convertImageEvent(event aistudio.Event, format outputImageFormat) (aistudio.Event, error) {
	media := event.InlineData
	if event.Kind != aistudio.EventMedia || media == nil || !strings.HasPrefix(media.MIME, "image/") || strings.EqualFold(media.MIME, "image/svg+xml") {
		return event, nil
	}
	target := format.MIME
	if target == "" {
		if format.Compression == nil || (!strings.HasPrefix(media.MIME, "image/jpeg") && !strings.HasPrefix(media.MIME, "image/webp")) {
			return event, nil
		}
		target = media.MIME
	}
	if strings.HasPrefix(media.MIME, target) && (format.Compression == nil || target == "image/png") {
		return event, nil
	}
	quality := jpeg.DefaultQuality
	if format.Compression != nil {
		quality = *format.Compression
	}
	converted, _, err := fitImage(*media, image.Point{}, target, quality)
	if err != nil {
		return event, err
	}
	event.InlineData = &converted
	return event, nil
}

func audioEvent(event aistudio.Event) bool {
	return event.Kind == aistudio.EventMedia && event.InlineData != nil && strings.HasPrefix(event.InlineData.MIME, "audio/")
}

func joinedAudio(values []aistudio.Blob) (aistudio.Blob, error) {
	var joined aistudio.Blob
	for _, media := range values {
		if strings.HasPrefix(strings.ToLower(media.MIME), "audio/wav") || strings.HasPrefix(strings.ToLower(media.MIME), "audio/x-wav") {
			var err error
			media, err = wavPCM(media)
			if err != nil {
				return aistudio.Blob{}, err
			}
		}
		if !strings.HasPrefix(media.MIME, "audio/") {
			continue
		}
		if joined.MIME == "" {
			joined.MIME = media.MIME
		}
		if joined.MIME != media.MIME {
			return aistudio.Blob{}, fmt.Errorf("AI Studio returned multiple audio formats")
		}
		joined.Data = append(joined.Data, media.Bytes()...)
	}
	if len(joined.Data) == 0 {
		return aistudio.Blob{}, fmt.Errorf("AI Studio did not return audio")
	}
	return joined, nil
}

func encodeSpeechResponse(media aistudio.Blob, format string) ([]byte, string, error) {
	baseType, _, err := mime.ParseMediaType(media.MIME)
	if err != nil {
		return nil, "", fmt.Errorf("AI Studio returned invalid audio MIME %q", media.MIME)
	}
	switch {
	case format == "wav" && (baseType == "audio/wav" || baseType == "audio/x-wav"):
		return media.Bytes(), "audio/wav", nil
	case format == "mp3" && baseType == "audio/mpeg":
		return media.Bytes(), "audio/mpeg", nil
	case format == "pcm" && baseType != "audio/wav" && baseType != "audio/x-wav" && baseType != "audio/mpeg":
		return media.Bytes(), media.MIME, nil
	}
	audio, err := mediaPCM(media)
	if err != nil {
		return nil, "", err
	}
	switch format {
	case "pcm":
		return audio.Data, fmt.Sprintf("audio/l16;rate=%d;channels=%d", audio.SampleRate, audio.Channels), nil
	case "wav":
		return pcmWAV(audio.Data, audio.SampleRate, audio.Channels), "audio/wav", nil
	}
	data, _, err := encodeAudio(audio, audioOutput{Format: format})
	return data, audioContentTypes[format], err
}

// pcmWAV 为 16 位小端 PCM 数据封装标准 44 字节 RIFF WAVE 头（音频格式 1、位深 16）
func pcmWAV(pcm []byte, sampleRate int, channels int) []byte {
	buffer := bytes.NewBuffer(make([]byte, 0, 44+len(pcm)))
	buffer.WriteString("RIFF")
	_ = binary.Write(buffer, binary.LittleEndian, uint32(36+len(pcm)))
	buffer.WriteString("WAVEfmt ")
	_ = binary.Write(buffer, binary.LittleEndian, uint32(16))
	_ = binary.Write(buffer, binary.LittleEndian, uint16(1))
	_ = binary.Write(buffer, binary.LittleEndian, uint16(channels))
	_ = binary.Write(buffer, binary.LittleEndian, uint32(sampleRate))
	_ = binary.Write(buffer, binary.LittleEndian, uint32(sampleRate*channels*2))
	_ = binary.Write(buffer, binary.LittleEndian, uint16(channels*2))
	_ = binary.Write(buffer, binary.LittleEndian, uint16(16))
	buffer.WriteString("data")
	_ = binary.Write(buffer, binary.LittleEndian, uint32(len(pcm)))
	buffer.Write(pcm)
	return buffer.Bytes()
}

// wavPCM 提取 RIFF WAVE 的 PCM16 数据并保留采样率与声道
func wavPCM(media aistudio.Blob) (aistudio.Blob, error) {
	data := media.Bytes()
	if len(data) < 12 || string(data[:4]) != "RIFF" || string(data[8:12]) != "WAVE" {
		return aistudio.Blob{}, fmt.Errorf("AI Studio returned invalid WAV audio")
	}
	end := uint64(binary.LittleEndian.Uint32(data[4:8])) + 8
	if end > uint64(len(data)) || end < 12 {
		return aistudio.Blob{}, fmt.Errorf("AI Studio returned truncated WAV audio")
	}
	var pcm []byte
	var rate uint32
	var channels uint16
	for offset := uint64(12); offset+8 <= end; {
		kind := string(data[offset : offset+4])
		size := uint64(binary.LittleEndian.Uint32(data[offset+4 : offset+8]))
		start := offset + 8
		if size > end-start {
			return aistudio.Blob{}, fmt.Errorf("AI Studio returned a truncated WAV chunk")
		}
		chunk := data[start : start+size]
		switch kind {
		case "fmt ":
			if len(chunk) < 16 || binary.LittleEndian.Uint16(chunk[:2]) != 1 || binary.LittleEndian.Uint16(chunk[14:16]) != 16 {
				return aistudio.Blob{}, fmt.Errorf("AI Studio WAV audio must use PCM16")
			}
			channels = binary.LittleEndian.Uint16(chunk[2:4])
			rate = binary.LittleEndian.Uint32(chunk[4:8])
		case "data":
			pcm = append(pcm, chunk...)
		}
		offset = start + size + size%2
	}
	if rate == 0 || channels == 0 || len(pcm) == 0 || len(pcm)%(int(channels)*2) != 0 {
		return aistudio.Blob{}, fmt.Errorf("AI Studio WAV audio is missing valid PCM data or format")
	}
	return aistudio.Blob{MIME: fmt.Sprintf("audio/l16;rate=%d;channels=%d", rate, channels), Data: pcm}, nil
}

// jsonSlice 在反序列化时直接切片引用输入 JSON 缓冲，调用方不得修改底层字节
type jsonSlice []byte

func (slice *jsonSlice) UnmarshalJSON(data []byte) error {
	*slice = data
	return nil
}

func (slice jsonSlice) hasValue() bool {
	trimmed := bytes.TrimSpace(slice)
	return len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null"))
}

// hasString 判断字段是否含非空字符串；非字符串值也返回 true，留给后续解码报类型错误
func (slice jsonSlice) hasString() bool {
	trimmed := bytes.TrimSpace(slice)
	return len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null")) && !bytes.Equal(trimmed, []byte(`""`))
}

// stringBytes 返回 JSON 字符串的内容字节，不含反斜杠转义时零拷贝切片返回，null 返回 nil
func (slice jsonSlice) stringBytes() ([]byte, error) {
	trimmed := bytes.TrimSpace(slice)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, nil
	}
	if len(trimmed) >= 2 && trimmed[0] == '"' && trimmed[len(trimmed)-1] == '"' && bytes.IndexByte(trimmed[1:len(trimmed)-1], '\\') < 0 {
		return trimmed[1 : len(trimmed)-1], nil
	}
	var value string
	if err := json.Unmarshal(trimmed, &value); err != nil {
		return nil, err
	}
	return []byte(value), nil
}

// decodeBase64Bytes 解码标准/URL Base64（支持有/无填充与 Data URL 前缀），标准 4 字节对齐输入优先走 base64simd
func decodeBase64Bytes(raw []byte) ([]byte, error) {
	raw = bytes.TrimSpace(raw)
	if bytes.HasPrefix(raw, []byte("data:")) {
		if idx := bytes.IndexByte(raw, ','); idx != -1 {
			raw = raw[idx+1:]
		}
	}
	if len(raw) == 0 {
		return []byte{}, nil
	}
	isURL := false
	if index := bytes.IndexAny(raw, "+/-_"); index >= 0 && (raw[index] == '-' || raw[index] == '_') {
		isURL = true
	}
	if !isURL && len(raw)&3 == 0 {
		dst := make([]byte, base64simd.DecodedLen(len(raw)))
		if n, err := base64simd.Decode(dst, raw); err == nil {
			return dst[:n], nil
		}
	}
	encoding := base64.StdEncoding
	if isURL {
		encoding = base64.URLEncoding
	}
	if !bytes.HasSuffix(raw, []byte("=")) {
		encoding = encoding.WithPadding(base64.NoPadding)
	}
	dst := make([]byte, encoding.DecodedLen(len(raw)))
	n, err := encoding.Decode(dst, raw)
	if err != nil {
		return nil, err
	}
	return dst[:n], nil
}

func decodeBase64Flexible(s string) ([]byte, error) {
	if len(s) == 0 {
		return []byte{}, nil
	}
	return decodeBase64Bytes(unsafe.Slice(unsafe.StringData(s), len(s)))
}

// lazyBlobThreshold 是启用惰性 Base64 解码的最小 Base64 字节数（64 KiB，约 48 KiB 原始数据）
const lazyBlobThreshold = 64 * 1024

// decodePreValidatedBlob 封装已通过 base64simd.Validate 校验的标准 Base64 负载
// 仅解码前 684 字节（513 字节原文）识别 MIME；无需本地转码时延迟解码，否则全量解码并转码
func decodePreValidatedBlob(mime, displayName string, raw []byte) (*aistudio.Blob, error) {
	headB64Len := min(len(raw)&^3, 684)
	var head [516]byte
	n, _ := base64simd.Decode(head[:], raw[:headB64Len])
	sample := head[:n]
	resolved := attachmentMIME(mime, displayName, sample)
	if !needsImageTranscode(resolved, sample) {
		return aistudio.NewLazyBlob(resolved, raw), nil
	}
	dst := make([]byte, base64simd.DecodedLen(len(raw)))
	dn, _ := base64simd.Decode(dst, raw)
	mimeType, normalized := normalizeImagePayload(resolved, dst[:dn])
	if len(normalized) == dn && mimeType == resolved {
		return aistudio.NewBlobWithBase64(mimeType, normalized, raw), nil
	}
	return aistudio.NewBlob(mimeType, normalized), nil
}

// decodeInlineBlob 解析内联 Base64 或 Data URL 附件并规范化图片负载
// 超过 lazyBlobThreshold 且通过标准 Base64 校验时走延迟解码快路径，需本地转码的图片仍全量解码
func decodeInlineBlob(mime, displayName string, raw []byte) (*aistudio.Blob, error) {
	trimmed := bytes.TrimSpace(raw)
	if bytes.HasPrefix(trimmed, []byte("data:")) {
		if idx := bytes.IndexByte(trimmed, ','); idx != -1 {
			trimmed = trimmed[idx+1:]
		}
	}
	if len(trimmed) > lazyBlobThreshold && base64simd.Validate(trimmed) {
		return decodePreValidatedBlob(mime, displayName, trimmed)
	}
	data, err := decodeBase64Bytes(trimmed)
	if err != nil {
		return nil, err
	}
	resolved := attachmentMIME(mime, displayName, data)
	mimeType, normalized := normalizeImagePayload(resolved, data)
	if len(normalized) == len(data) && mimeType == resolved && len(trimmed) > 0 && base64simd.Validate(trimmed) {
		return aistudio.NewBlobWithBase64(mimeType, normalized, trimmed), nil
	}
	return aistudio.NewBlob(mimeType, normalized), nil
}

// normalizeImagePayload 规范化上游 GenerateContent 不直接接受的图片负载
// GIF 首帧按逻辑画布原尺寸画在白底上转为质量 92 的 JPEG（与官网一致），其余不接受格式转为 PNG 或提取内嵌 JPEG 预览
func normalizeImagePayload(mimeType string, data []byte) (string, []byte) {
	lowerMIME := canonicalImageMIME(mimeType)
	if lowerMIME == "image/gif" || (len(data) >= 3 && string(data[:3]) == "GIF") {
		if frame, config, ok := decodeGIFFrame(data); ok {
			if encoded, err := gifJPEG(frame, config); err == nil {
				return "image/jpeg", encoded
			}
		}
	}
	if convertedMIME, converted, ok := transcodeExtraImage(lowerMIME, data); ok {
		return convertedMIME, converted
	}
	return lowerMIME, data
}

// gifJPEG 将首帧按逻辑画布原尺寸画在白底上，编码为质量 92 的 JPEG
func gifJPEG(frame *image.Paletted, config image.Config) ([]byte, error) {
	canvas := image.NewRGBA(image.Rect(0, 0, config.Width, config.Height))
	draw.Draw(canvas, canvas.Bounds(), image.White, image.Point{}, draw.Src)
	draw.Draw(canvas, frame.Bounds(), frame, frame.Bounds().Min, draw.Over)
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, canvas, &jpeg.Options{Quality: 92}); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// decodeGIFFrame 解码 GIF 的首帧与逻辑画布配置，画布尺寸超出 maxDecodedImagePixels 上限时返回 false
func decodeGIFFrame(data []byte) (*image.Paletted, image.Config, bool) {
	config, err := gif.DecodeConfig(bytes.NewReader(data))
	if err != nil || !validImageDimensions(config.Width, config.Height) {
		return nil, image.Config{}, false
	}
	img, err := gif.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, image.Config{}, false
	}
	return img.(*image.Paletted), config, true
}
