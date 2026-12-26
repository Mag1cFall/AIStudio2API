package api

import (
	"encoding/json"
	"fmt"
	"strings"
)

// setInteractionProcessing 把 Interactions 媒体内容的 processing 写入 part：取值为处理方式名，或带截取与提取设置的 static 对象
// 视频的处理方式写入 mediaProcessing；音频与文档只有 static 一种，只写入截取、页码与工作表设置
func (part *geminiPart) setInteractionProcessing(kind string, raw json.RawMessage) error {
	var config struct {
		Type        string   `json:"type"`
		StartOffset string   `json:"start_offset"`
		EndOffset   string   `json:"end_offset"`
		FPS         *float64 `json:"fps"`
		PageOptions *struct {
			StartPage     int64    `json:"start_page"`
			EndPage       int64    `json:"end_page"`
			ContentLayers []string `json:"content_layers"`
		} `json:"page_options"`
		SpreadsheetOptions *struct {
			VisibleCells  string   `json:"visible_cells"`
			SheetIndex    int64    `json:"sheet_index"`
			ContentLayers []string `json:"content_layers"`
		} `json:"spreadsheet_options"`
	}
	if json.Unmarshal(raw, &config.Type) != nil {
		if err := json.Unmarshal(raw, &config); err != nil {
			return fmt.Errorf("%s processing: %w", kind, err)
		}
	}
	if kind != "video" && config.Type != "" && config.Type != "static" {
		return fmt.Errorf("未知 mediaProcessing %q", config.Type)
	}
	switch kind {
	case "video":
		part.MediaProcessing = strings.ToUpper(config.Type)
		if config.StartOffset != "" || config.EndOffset != "" || config.FPS != nil {
			part.VideoMetadata = &geminiVideoMetadata{StartOffset: config.StartOffset, EndOffset: config.EndOffset, FPS: config.FPS}
		}
	case "audio":
		if config.StartOffset != "" || config.EndOffset != "" {
			part.AudioMetadata = &geminiAudioMetadata{StartOffset: config.StartOffset, EndOffset: config.EndOffset}
		}
	case "document":
		if pages := config.PageOptions; pages != nil {
			part.DocumentMetadata = &geminiDocumentMetadata{StartPage: pages.StartPage, EndPage: pages.EndPage, ContentLayers: upperNames(pages.ContentLayers)}
		}
		if sheet := config.SpreadsheetOptions; sheet != nil {
			part.SpreadsheetMetadata = &geminiSpreadsheetMetadata{VisibleCells: sheet.VisibleCells, SheetIndex: sheet.SheetIndex, ContentLayers: upperNames(sheet.ContentLayers)}
		}
	}
	return nil
}

// upperNames 把 Interactions 的小写枚举值转为 Gemini API 枚举名
func upperNames(values []string) []string {
	names := make([]string, len(values))
	for index, value := range values {
		names[index] = strings.ToUpper(value)
	}
	return names
}
