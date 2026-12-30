package aistudio

import (
	"cmp"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

var videoOffsetPattern = regexp.MustCompile(`^([0-9]+)(?:\.([0-9]{1,9}))?s$`)

// mediaProcessingCodes 是 Part field 40 视频处理方式的枚举值
var mediaProcessingCodes = map[string]int64{"MEDIA_PROCESSING_UNSPECIFIED": 0, "STATIC": 1, "AGENTIC": 2, "AUTO": 3}

// documentLayers 与 spreadsheetLayers 是 Part field 45 与 46 内容层的枚举值
var (
	documentLayers    = map[string]int64{"CONTENT_LAYER_UNSPECIFIED": 0, "PAGE_IMAGE": 1, "PAGE_TEXT": 2}
	spreadsheetLayers = map[string]int64{"CONTENT_LAYER_UNSPECIFIED": 0, "DATA": 1, "FORMULAS": 2, "VISUAL": 3}
)

// modelMediaSettings 按模型能力改写各附件的分辨率与视频处理方式，返回改写后的 contents 与请求级分辨率
// 不能按附件设置分辨率的模型以全部附件共同的分辨率作请求级分辨率；没有指定处理方式的视频与不支持 AUTO 的模型上的 AUTO 取官网的默认方式，不支持 AGENTIC 的模型省略 STATIC
func modelMediaSettings(contents []Content, resolution string, defaults GenerationDefaults) ([]Content, string) {
	if !defaults.PartMediaResolution {
		resolution = cmp.Or(resolution, partMediaResolution(contents))
	}
	contents = slices.Clone(contents)
	for index := range contents {
		parts := contents[index].Parts
		if !slices.ContainsFunc(parts, func(part Part) bool {
			return part.MediaResolution != "" || part.MediaProcessing != "" || isVideoPart(part)
		}) {
			continue
		}
		parts = slices.Clone(parts)
		for number := range parts {
			if !defaults.PartMediaResolution {
				parts[number].MediaResolution = ""
			}
			if !defaults.AutoMediaProcessing && parts[number].MediaProcessing == "AUTO" {
				parts[number].MediaProcessing = ""
			}
			if parts[number].MediaProcessing == "" && isVideoPart(parts[number]) {
				parts[number].MediaProcessing = videoProcessing(parts[number], defaults)
			}
			if !defaults.AgenticVideo && parts[number].MediaProcessing == "STATIC" {
				parts[number].MediaProcessing = ""
			}
		}
		contents[index].Parts = parts
	}
	return contents, resolution
}

// isVideoPart 判断附件是否为视频
func isVideoPart(part Part) bool {
	switch {
	case part.InlineData != nil:
		return strings.HasPrefix(part.InlineData.MIME, "video/")
	case part.File != nil:
		return strings.HasPrefix(part.File.MIME, "video/")
	default:
		return part.ExternalMedia != nil && strings.HasPrefix(part.ExternalMedia.MIME, "video/")
	}
}

// videoProcessing 返回没有指定处理方式的视频使用的方式，截取与帧率只在 STATIC 下有效
func videoProcessing(part Part, defaults GenerationDefaults) string {
	switch {
	case part.autoYouTubeAgentic && defaults.AgenticVideo:
		return "AGENTIC"
	case part.VideoMetadata != nil && defaults.DefaultMediaProcessing != "":
		return "STATIC"
	default:
		return defaults.DefaultMediaProcessing
	}
}

func mediaOffset(value string) (int64, int64, error) {
	match := videoOffsetPattern.FindStringSubmatch(value)
	if match == nil {
		return 0, 0, fmt.Errorf("offset %q 必须是秒数加 s 的 Duration，例如 \"2.5s\"", value)
	}
	seconds, err := strconv.ParseInt(match[1], 10, 64)
	if err != nil {
		return 0, 0, fmt.Errorf("offset %q: %w", value, err)
	}
	var nanos int64
	if match[2] != "" {
		nanos, _ = strconv.ParseInt(match[2]+strings.Repeat("0", 9-len(match[2])), 10, 64)
	}
	return seconds, nanos, nil
}

// mediaOffsetWire 把 Duration 字符串编码为 google.protobuf.Duration 的 [seconds, nanos]，nanos 为 0 时省略第二槽
func mediaOffsetWire(value string) ([]any, error) {
	seconds, nanos, err := mediaOffset(value)
	if err != nil {
		return nil, err
	}
	if nanos == 0 {
		return []any{seconds}, nil
	}
	return []any{seconds, nanos}, nil
}

// validateMediaParts 在取得账户前校验视频与音频截取的 Duration 格式、终点晚于起点，以及处理方式与内容层取值
func validateMediaParts(contents []Content) error {
	for _, content := range contents {
		for _, part := range content.Parts {
			if _, ok := mediaProcessingCodes[part.MediaProcessing]; part.MediaProcessing != "" && !ok {
				return fmt.Errorf("未知 mediaProcessing %q", part.MediaProcessing)
			}
			if _, err := mediaMetadataFields(part); err != nil {
				return err
			}
			if video := part.VideoMetadata; video != nil {
				if err := validateOffsets(video.StartOffset, video.EndOffset); err != nil {
					return err
				}
			}
			if audio := part.AudioMetadata; audio != nil {
				if err := validateOffsets(audio.StartOffset, audio.EndOffset); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// clipEnd 返回截取终点，为 0 秒时与没有设置相同，读到结尾
func clipEnd(end string) string {
	if seconds, nanos, err := mediaOffset(end); err == nil && seconds == 0 && nanos == 0 {
		return ""
	}
	return end
}

// validateOffsets 校验同时给出的截取终点晚于起点，两者格式已校验
func validateOffsets(start, end string) error {
	end = clipEnd(end)
	if start == "" || end == "" {
		return nil
	}
	startSeconds, startNanos, _ := mediaOffset(start)
	endSeconds, endNanos, _ := mediaOffset(end)
	if endSeconds < startSeconds || endSeconds == startSeconds && endNanos <= startNanos {
		return fmt.Errorf("endOffset %s 必须晚于 startOffset %s", end, start)
	}
	return nil
}

// videoMetadataWire 把视频截取与帧率编码为 [起点 Duration, 终点 Duration, 帧率]，都未设置时为 nil
func videoMetadataWire(video *VideoMetadata) ([]any, error) {
	if video == nil {
		return nil, nil
	}
	metadata, err := offsetsWire(video.StartOffset, clipEnd(video.EndOffset))
	if err == nil && video.FPS != nil {
		metadata = setWireField(metadata, 2, *video.FPS)
	}
	return metadata, err
}

// offsetsWire 把截取起止编码为 [起点 Duration, 终点 Duration]，都为空时为 nil
func offsetsWire(offsets ...string) ([]any, error) {
	var wire []any
	for index, offset := range offsets {
		if offset == "" {
			continue
		}
		value, err := mediaOffsetWire(offset)
		if err != nil {
			return nil, err
		}
		wire = setWireField(wire, index, value)
	}
	return wire, nil
}

// contentLayersWire 把内容层枚举名编码为 codes 中的编号，没有内容层时为 nil
func contentLayersWire(layers []string, codes map[string]int64) (any, error) {
	if len(layers) == 0 {
		return nil, nil
	}
	wire := make([]any, len(layers))
	for index, layer := range layers {
		code, ok := codes[layer]
		if !ok {
			return nil, fmt.Errorf("未知 contentLayers %q", layer)
		}
		wire[index] = code
	}
	return wire, nil
}

// mediaMetadataFields 编码媒体 Part 的 field 16 视频、45 文档、46 电子表格与 47 音频元数据，按 JSON 索引返回已设置的各项
func mediaMetadataFields(part Part) (map[int][]any, error) {
	fields := map[int][]any{}
	var err error
	if fields[15], err = videoMetadataWire(part.VideoMetadata); err != nil {
		return nil, err
	}
	if document := part.DocumentMetadata; document != nil {
		layers, err := contentLayersWire(document.ContentLayers, documentLayers)
		if err != nil {
			return nil, err
		}
		fields[44] = trimWireNil([]any{zeroNil(document.StartPage), zeroNil(document.EndPage), layers})
	}
	if sheet := part.SpreadsheetMetadata; sheet != nil {
		layers, err := contentLayersWire(sheet.ContentLayers, spreadsheetLayers)
		if err != nil {
			return nil, err
		}
		fields[45] = trimWireNil([]any{emptyNil(sheet.VisibleCells), zeroNil(sheet.SheetIndex), layers})
	}
	if audio := part.AudioMetadata; audio != nil {
		if fields[46], err = offsetsWire(audio.StartOffset, clipEnd(audio.EndOffset)); err != nil {
			return nil, err
		}
	}
	maps.DeleteFunc(fields, func(_ int, value []any) bool { return len(value) == 0 })
	return fields, nil
}

// attachmentNotes 在每个带选区的用户附件之后插入一句说明，用于上游附件消息只有 MIME、数据与地址的 Interaction 与 Decision 模型
// 模型从整份附件中拿不到的设置返回错误，写明第几个附件与改法
func attachmentNotes(contents []Content) ([]Content, error) {
	contents = slices.Clone(contents)
	position := 0
	for index, content := range contents {
		parts := make([]Part, 0, len(content.Parts))
		for _, part := range content.Parts {
			parts = append(parts, part)
			if content.Role == RoleAssistant || part.InlineData == nil && part.File == nil && part.ExternalMedia == nil {
				continue
			}
			position++
			selection, err := attachmentSelection(part, position)
			if err != nil {
				return nil, err
			}
			if selection != "" {
				parts = append(parts, Part{Text: "When answering, read only " + selection + " above and ignore the rest of it."})
			}
		}
		contents[index].Parts = parts
	}
	return contents, nil
}

// attachmentSelection 返回附件设置选中的部分，没有选区时为空；position 是附件在请求中的序号，从 1 起
func attachmentSelection(part Part, position int) (string, error) {
	if _, err := mediaMetadataFields(part); err != nil {
		return "", err
	}
	if video := part.VideoMetadata; video != nil {
		if video.FPS != nil && *video.FPS > 1 {
			return "", fmt.Errorf("第 %d 个附件要求每秒读取 %v 帧，但所选模型不能提高抽帧速度，短暂出现的画面会漏掉。请去掉这项设置，或换用支持它的模型", position, *video.FPS)
		}
		if period := offsetRange(video.StartOffset, video.EndOffset); period != "" {
			return "the part " + period + " of the video", nil
		}
	}
	if audio := part.AudioMetadata; audio != nil {
		if period := offsetRange(audio.StartOffset, audio.EndOffset); period != "" {
			return "the part " + period + " of the audio", nil
		}
	}
	if document := part.DocumentMetadata; document != nil {
		return documentSelection(*document), nil
	}
	if sheet := part.SpreadsheetMetadata; sheet != nil {
		if sheet.SheetIndex > 1 || sheet.SheetIndex == 1 && sheet.VisibleCells == "" || slices.Contains(sheet.ContentLayers, "FORMULAS") || slices.Contains(sheet.ContentLayers, "VISUAL") {
			return "", fmt.Errorf("第 %d 个附件指定了工作表、公式或外观，但所选模型只能读到各工作表连在一起的单元格内容。请只上传需要的工作表，或换用支持它的模型", position)
		}
		if sheet.VisibleCells != "" {
			return "cells " + sheet.VisibleCells + " of the spreadsheet", nil
		}
	}
	return "", nil
}

// offsetRange 把截取起止写成 from 00:10 to 00:20，都没有设置时为空，两者格式已校验
func offsetRange(start, end string) string {
	end = clipEnd(end)
	switch {
	case start == "" && end == "":
		return ""
	case end == "":
		return "from " + offsetClock(start) + " to the end"
	default:
		return "from " + offsetClock(cmp.Or(start, "0s")) + " to " + offsetClock(end)
	}
}

// offsetClock 把 Duration 字符串写成 MM:SS 或 H:MM:SS，不足一秒的部分写成小数
func offsetClock(value string) string {
	seconds, nanos, _ := mediaOffset(value)
	clock := fmt.Sprintf("%02d:%02d", seconds/60%60, seconds%60)
	if seconds >= 3600 {
		clock = fmt.Sprintf("%d:%s", seconds/3600, clock)
	}
	if nanos != 0 {
		clock += strings.TrimRight(fmt.Sprintf(".%09d", nanos), "0")
	}
	return clock
}

// documentSelection 返回文档设置选中的页码与内容层，没有选区时为空
func documentSelection(document DocumentMetadata) string {
	layer := ""
	if image, text := slices.Contains(document.ContentLayers, "PAGE_IMAGE"), slices.Contains(document.ContentLayers, "PAGE_TEXT"); image != text {
		layer = "the text"
		if image {
			layer = "the page images"
		}
	}
	pages := ""
	switch start, end := document.StartPage, document.EndPage; {
	case start == 0 && end == 0:
	case end == 0:
		pages = fmt.Sprintf("page %d and the pages after it", start)
	case max(start, 1) == end:
		pages = fmt.Sprintf("page %d", end)
	default:
		pages = fmt.Sprintf("pages %d to %d", max(start, 1), end)
	}
	switch {
	case layer != "" && pages != "":
		return layer + " of " + pages + " of the document"
	case layer != "" || pages != "":
		return layer + pages + " of the document"
	default:
		return ""
	}
}

// zeroNil 将 0 转为 nil，用于省略未设置的整数字段
func zeroNil(value int64) any {
	if value == 0 {
		return nil
	}
	return value
}

// encodeMediaPart 为媒体 Part 写入元数据、field 20 分辨率与 field 40 处理方式，再写入思考签名
func encodeMediaPart(wire []any, part Part) ([]any, error) {
	fields, err := mediaMetadataFields(part)
	if err != nil {
		return nil, err
	}
	for index, value := range fields {
		wire = setWireField(wire, index, value)
	}
	resolution, err := encodeMediaResolution(part.MediaResolution)
	if err != nil {
		return nil, err
	}
	if resolution != nil {
		wire = setWireField(wire, 19, []any{resolution})
	}
	if part.MediaProcessing != "" {
		code, ok := mediaProcessingCodes[part.MediaProcessing]
		if !ok {
			return nil, fmt.Errorf("未知 mediaProcessing %q", part.MediaProcessing)
		}
		if code != 0 {
			wire = setWireField(wire, 39, code)
		}
	}
	return setPartThoughtSignature(wire, part.ThoughtSignature), nil
}
