package promptdb

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/api"
)

// storedPart 是对话片段中与媒体有关的字段
type storedPart struct {
	InlineData *struct {
		MIMEType string `json:"mimeType"`
		MediaID  string `json:"mediaId"`
	} `json:"inlineData"`
}

// GeneratedImages 按生成时间倒序列出各对话模型轮次中的图片，同一张图片只列一次；Size 为删除后释放的字节数，图片同时是某个对话的附件时为 0
func (s *Store) GeneratedImages(ctx context.Context) ([]api.GeneratedImage, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, title, data FROM prompts WHERE EXISTS (
SELECT 1 FROM prompt_media pm JOIN media m ON m.id = pm.media_id WHERE pm.prompt_id = prompts.id AND m.mime LIKE 'image/%')
ORDER BY updated DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type storedTurns struct {
		Turns []struct {
			Role    string          `json:"role"`
			Created float64         `json:"created"`
			Upscale json.RawMessage `json:"upscale"`
			Parts   []storedPart    `json:"parts"`
		} `json:"turns"`
	}
	images := []api.GeneratedImage{}
	listed := map[string]bool{}
	attached := map[string]bool{}
	for rows.Next() {
		var id, title string
		var data []byte
		if err := rows.Scan(&id, &title, &data); err != nil {
			return nil, err
		}
		var prompt struct {
			storedTurns
			Compare storedTurns `json:"compare"`
		}
		if err := json.Unmarshal(data, &prompt); err != nil {
			return nil, fmt.Errorf("读取对话 %s 的图片: %w", id, err)
		}
		for _, turn := range slices.Concat(prompt.Turns, prompt.Compare.Turns) {
			for _, part := range turn.Parts {
				if part.InlineData == nil || part.InlineData.MediaID == "" || !strings.HasPrefix(part.InlineData.MIMEType, "image/") {
					continue
				}
				media := part.InlineData.MediaID
				if turn.Role != "model" {
					// 提高分辨率的轮次引用的是生成的原图，删除图片时一并标记
					attached[media] = attached[media] || turn.Upscale == nil
				} else if !listed[media] {
					listed[media] = true
					images = append(images, api.GeneratedImage{ID: media, MIMEType: part.InlineData.MIMEType, Created: time.UnixMilli(int64(turn.Created)), PromptID: id, PromptTitle: title})
				}
			}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i := range images {
		if attached[images[i].ID] {
			continue
		}
		if info, err := os.Stat(filepath.Join(s.mediaDir, images[i].ID)); err == nil {
			images[i].Size = info.Size()
		}
	}
	slices.SortStableFunc(images, func(a, b api.GeneratedImage) int { return b.Created.Compare(a.Created) })
	return images, nil
}

// DeleteGeneratedImage 把全部对话模型轮次中的一张图片换成已删除标记，没有对话再引用时删除文件，没有这张图片时返回 api.ErrPromptNotFound
func (s *Store) DeleteGeneratedImage(ctx context.Context, id string) error {
	s.mediaMu.Lock()
	defer s.mediaMu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	rows, err := tx.QueryContext(ctx, `SELECT p.id, p.data FROM prompts p JOIN prompt_media pm ON pm.prompt_id = p.id WHERE pm.media_id = ?`, id)
	if err != nil {
		return err
	}
	changed := map[string][]byte{}
	for rows.Next() {
		var prompt string
		var data []byte
		if err := rows.Scan(&prompt, &data); err != nil {
			_ = rows.Close()
			return err
		}
		replaced, found, err := markDeletedImages(data, func(media string) bool { return media == id })
		if err != nil {
			_ = rows.Close()
			return err
		}
		if found {
			changed[prompt] = replaced
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if len(changed) == 0 {
		return api.ErrPromptNotFound
	}
	for prompt, data := range changed {
		if _, err := tx.ExecContext(ctx, `UPDATE prompts SET data = ? WHERE id = ?`, data, prompt); err != nil {
			return err
		}
		refs, err := promptMediaRefs(data)
		if err != nil {
			return err
		}
		if slices.Contains(refs, id) {
			continue
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM prompt_media WHERE prompt_id = ? AND media_id = ?`, prompt, id); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.deleteUnreferencedMediaLocked(ctx, []string{id}, time.Now().Add(-orphanMediaGrace).UnixMilli())
	return nil
}

// markDeletedImages 把模型轮次与提高分辨率的轮次中 deleted 返回真的图片换成只含 deletedMedia（原 MIME 类型）的片段，返回新的对话内容与是否有变化
func markDeletedImages(data []byte, deleted func(id string) bool) ([]byte, bool, error) {
	var prompt map[string]json.RawMessage
	if err := json.Unmarshal(data, &prompt); err != nil {
		return nil, false, fmt.Errorf("解析对话图片: %w", err)
	}
	found := false
	if raw, ok := prompt["compare"]; ok {
		compare, changed, err := markDeletedImages(raw, deleted)
		if err != nil {
			return nil, false, err
		}
		if changed {
			prompt["compare"], found = compare, true
		}
	}
	var turns []map[string]json.RawMessage
	if raw, ok := prompt["turns"]; ok {
		if err := json.Unmarshal(raw, &turns); err != nil {
			return nil, false, fmt.Errorf("解析对话图片: %w", err)
		}
	}
	for _, turn := range turns {
		if string(turn["role"]) != `"model"` && turn["upscale"] == nil {
			continue
		}
		var parts []json.RawMessage
		if err := json.Unmarshal(turn["parts"], &parts); err != nil {
			return nil, false, fmt.Errorf("解析对话图片: %w", err)
		}
		changed := false
		for i, raw := range parts {
			var part storedPart
			if err := json.Unmarshal(raw, &part); err != nil {
				return nil, false, fmt.Errorf("解析对话图片: %w", err)
			}
			if part.InlineData == nil || !strings.HasPrefix(part.InlineData.MIMEType, "image/") || !deleted(part.InlineData.MediaID) {
				continue
			}
			marker, err := json.Marshal(map[string]string{"deletedMedia": part.InlineData.MIMEType})
			if err != nil {
				return nil, false, err
			}
			parts[i], changed = marker, true
		}
		if !changed {
			continue
		}
		raw, err := json.Marshal(parts)
		if err != nil {
			return nil, false, err
		}
		turn["parts"], found = raw, true
	}
	if !found {
		return data, false, nil
	}
	raw, err := json.Marshal(turns)
	if err != nil {
		return nil, false, err
	}
	prompt["turns"] = raw
	marked, err := json.Marshal(prompt)
	return marked, true, err
}
