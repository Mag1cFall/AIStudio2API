package api

import (
	"context"
	"encoding/json"
	"errors"
	"image"
	"io"
	"mime"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/imagecodec"
)

var ErrPromptNotFound = errors.New("prompt not found")

var ErrInvalidPageToken = errors.New("invalid page_token")

var promptIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

type PromptSummary struct {
	ID          string    `json:"id"`
	Title       string    `json:"title"`
	Model       string    `json:"model"`
	Description string    `json:"description"`
	Created     time.Time `json:"created_at"`
	Updated     time.Time `json:"updated_at"`
	// Turns 是保存时对话的消息条数，没有记录时为空
	Turns *int `json:"turns,omitempty"`
	// Tokens 是保存时整段对话的 token 数，没有记录时为空
	Tokens *int `json:"tokens,omitempty"`
}

// Prompt 是一份保存的对话，Data 为管理端写入的对话内容
type Prompt struct {
	PromptSummary
	Data json.RawMessage `json:"data"`
}

// GeneratedImage 是保存的对话中由模型生成的一张图片
type GeneratedImage struct {
	ID       string `json:"id"`
	MIMEType string `json:"mime_type"`
	// Size 是删除后释放的字节数
	Size    int64     `json:"size"`
	Created time.Time `json:"created_at"`
	// PromptID 与 PromptTitle 是最近更新的一份包含它的对话
	PromptID    string `json:"prompt_id"`
	PromptTitle string `json:"prompt_title"`
}

type SystemInstructionPreset struct {
	ID    string `json:"id"`
	Title string `json:"title"`
	Text  string `json:"text"`
}

// PromptStore 保存 Playground 对话、附件媒体与系统指令预设
type PromptStore interface {
	Prompts(ctx context.Context, pageSize int, pageToken string) ([]PromptSummary, string, error)
	Prompt(context.Context, string) (Prompt, error)
	SavePrompt(context.Context, Prompt) (PromptSummary, error)
	RenamePrompt(ctx context.Context, id, title, description string) (PromptSummary, error)
	CopyPrompt(ctx context.Context, source, id, title string) (PromptSummary, error)
	DeletePrompt(context.Context, string) error
	SaveMedia(ctx context.Context, mimeType string, content io.Reader) (string, error)
	OpenMedia(ctx context.Context, id string) (*os.File, string, error)
	GeneratedImages(context.Context) ([]GeneratedImage, error)
	DeleteGeneratedImage(ctx context.Context, id string) error
	SystemInstructions(context.Context) ([]SystemInstructionPreset, error)
	SaveSystemInstruction(context.Context, SystemInstructionPreset) error
	DeleteSystemInstruction(context.Context, string) error
}

func (s *server) registerPrompts(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/prompts/system-instructions", s.handleSystemInstructions)
	mux.HandleFunc("PUT /api/prompts/system-instructions/{id}", s.handleSaveSystemInstruction)
	mux.HandleFunc("DELETE /api/prompts/system-instructions/{id}", s.handleDeleteSystemInstruction)
	mux.HandleFunc("POST /api/prompts/media", s.handleUploadPromptMedia)
	mux.HandleFunc("GET /api/prompts/media", s.handleGeneratedImages)
	mux.HandleFunc("GET /api/prompts/media/{id}", s.handlePromptMedia)
	mux.HandleFunc("DELETE /api/prompts/media/{id}", s.handleDeleteGeneratedImage)
	mux.HandleFunc("GET /api/prompts", s.handlePrompts)
	mux.HandleFunc("GET /api/prompts/{id}", s.handlePrompt)
	mux.HandleFunc("PUT /api/prompts/{id}", s.handleSavePrompt)
	mux.HandleFunc("PATCH /api/prompts/{id}", s.handleRenamePrompt)
	mux.HandleFunc("POST /api/prompts/{id}/copy", s.handleCopyPrompt)
	mux.HandleFunc("DELETE /api/prompts/{id}", s.handleDeletePrompt)
	mux.HandleFunc("POST /api/prompts/title", s.handleGenerateTitle)
}

func (s *server) handleGenerateTitle(w http.ResponseWriter, r *http.Request) {
	service, ok := s.service.(aistudio.TitleService)
	if !ok {
		writeAdminError(w, http.StatusNotImplemented, "title_unavailable", "生成服务不支持生成标题")
		return
	}
	var request struct {
		Model  string `json:"model"`
		Prompt string `json:"prompt"`
		Answer string `json:"answer"`
	}
	if err := decodeJSON(r, &request); err != nil {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	title, err := service.GenerateTitle(r.Context(), aistudio.TitleRequest{Model: request.Model, Prompt: request.Prompt, Answer: request.Answer})
	if err != nil {
		writeAdminUpstreamError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"title": title})
}

// handlePrompts 按更新时间倒序返回一页对话，page_size 缺省时返回 page_token 之后的全部
func (s *server) handlePrompts(w http.ResponseWriter, r *http.Request) {
	pageSize := 0
	if value := r.URL.Query().Get("page_size"); value != "" {
		size, err := strconv.Atoi(value)
		if err != nil || size < 1 {
			writeAdminError(w, http.StatusBadRequest, "invalid_request", "page_size 必须是正整数")
			return
		}
		pageSize = size
	}
	prompts, next, err := s.config.Prompts.Prompts(r.Context(), pageSize, r.URL.Query().Get("page_token"))
	if errors.Is(err, ErrInvalidPageToken) {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, "prompt_store_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, struct {
		Prompts       []PromptSummary `json:"prompts"`
		NextPageToken string          `json:"next_page_token,omitempty"`
	}{prompts, next})
}

func (s *server) handlePrompt(w http.ResponseWriter, r *http.Request) {
	prompt, err := s.config.Prompts.Prompt(r.Context(), r.PathValue("id"))
	if err != nil {
		writePromptError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, prompt)
}

func (s *server) handleSavePrompt(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !promptIDPattern.MatchString(id) {
		writeAdminError(w, http.StatusBadRequest, "invalid_prompt_id", "Prompt ID must be 1 to 64 letters, digits, '-' or '_'")
		return
	}
	var body struct {
		Title       string          `json:"title"`
		Model       string          `json:"model"`
		Description string          `json:"description"`
		Turns       *int            `json:"turns"`
		Tokens      *int            `json:"tokens"`
		Data        json.RawMessage `json:"data"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	if len(body.Data) == 0 || body.Data[0] != '{' {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", "data must be a JSON object")
		return
	}
	saved, err := s.config.Prompts.SavePrompt(r.Context(), Prompt{
		PromptSummary: PromptSummary{ID: id, Title: body.Title, Model: body.Model, Description: body.Description, Turns: body.Turns, Tokens: body.Tokens},
		Data:          body.Data,
	})
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, "prompt_store_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, saved)
}

func (s *server) handleRenamePrompt(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Title       string `json:"title"`
		Description string `json:"description"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	saved, err := s.config.Prompts.RenamePrompt(r.Context(), r.PathValue("id"), body.Title, body.Description)
	if err != nil {
		writePromptError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, saved)
}

func (s *server) handleCopyPrompt(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ID    string `json:"id"`
		Title string `json:"title"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	if !promptIDPattern.MatchString(body.ID) {
		writeAdminError(w, http.StatusBadRequest, "invalid_prompt_id", "Prompt ID must be 1 to 64 letters, digits, '-' or '_'")
		return
	}
	saved, err := s.config.Prompts.CopyPrompt(r.Context(), r.PathValue("id"), body.ID, body.Title)
	if err != nil {
		writePromptError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, saved)
}

func (s *server) handleDeletePrompt(w http.ResponseWriter, r *http.Request) {
	if err := s.config.Prompts.DeletePrompt(r.Context(), r.PathValue("id")); err != nil {
		writePromptError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleUploadPromptMedia 流式保存对话附件媒体并返回按内容计算的媒体 ID
func (s *server) handleUploadPromptMedia(w http.ResponseWriter, r *http.Request) {
	mimeType := strings.TrimSpace(r.Header.Get("Content-Type"))
	if parsed, params, err := mime.ParseMediaType(mimeType); err == nil && parsed != "" {
		if formatted := mime.FormatMediaType(parsed, params); formatted != "" {
			mimeType = formatted
		} else {
			mimeType = parsed
		}
	} else {
		mimeType = "application/octet-stream"
	}
	id, err := s.config.Prompts.SaveMedia(r.Context(), mimeType, r.Body)
	if err != nil {
		var maxBytes *http.MaxBytesError
		if errors.As(err, &maxBytes) {
			writeAdminError(w, http.StatusRequestEntityTooLarge, "file_too_large", "Attachment exceeds 512 MB")
			return
		}
		writeAdminError(w, http.StatusInternalServerError, "prompt_store_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"id": id})
}

// thumbnailSide 是缩略图短边的像素上限
const thumbnailSide = 480

// thumbnailSlots 限制同时生成的缩略图数，一张 4K 原图解码后占 64 MiB
var thumbnailSlots = make(chan struct{}, 2)

// promptThumbnail 把图片等比缩小到短边为 thumbnailSide 的 WebP，短边不足时不缩小，无法解码时返回 nil
func promptThumbnail(file io.Reader) []byte {
	data, err := io.ReadAll(file)
	if err != nil {
		return nil
	}
	decoded, err := decodeImage(data)
	if err != nil {
		return nil
	}
	size := decoded.Bounds().Size()
	if side := min(size.X, size.Y); side > thumbnailSide {
		size = image.Pt(size.X*thumbnailSide/side, size.Y*thumbnailSide/side)
		decoded = imagecodec.Scale(decoded, decoded.Bounds(), size)
	}
	encoded, err := encodeImage(decoded, "image/webp", 80)
	if err != nil {
		return nil
	}
	return encoded
}

// handlePromptMedia 流式返回已保存的对话附件媒体，支持浏览器 Range 播放与跳转；带 thumbnail 参数时返回缩略图，媒体 ID 由内容得出，缩略图由浏览器长期缓存
func (s *server) handlePromptMedia(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	file, mimeType, err := s.config.Prompts.OpenMedia(r.Context(), id)
	if err != nil {
		writePromptError(w, err)
		return
	}
	defer file.Close()
	if r.URL.Query().Has("thumbnail") {
		select {
		case thumbnailSlots <- struct{}{}:
		case <-r.Context().Done():
			return
		}
		thumbnail := promptThumbnail(file)
		<-thumbnailSlots
		if thumbnail != nil {
			w.Header().Set("Content-Type", "image/webp")
			w.Header().Set("Cache-Control", "private, max-age=31536000, immutable")
			_, _ = w.Write(thumbnail)
			return
		}
		if _, err := file.Seek(0, io.SeekStart); err != nil {
			writeAdminError(w, http.StatusInternalServerError, "prompt_store_failed", err.Error())
			return
		}
	}
	info, err := file.Stat()
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, "prompt_store_failed", err.Error())
		return
	}
	w.Header().Set("Content-Type", mimeType)
	w.Header().Set("X-Frame-Options", "SAMEORIGIN")
	if mimeType == "application/pdf" || strings.HasPrefix(mimeType, "application/pdf;") {
		w.Header().Set("Content-Security-Policy", "frame-ancestors 'self'")
	} else {
		w.Header().Set("Content-Security-Policy", "sandbox; frame-ancestors 'self'")
	}
	if info.Size() == 0 {
		w.Header().Set("Content-Length", "0")
		w.WriteHeader(http.StatusOK)
		return
	}
	http.ServeContent(w, r, id, info.ModTime(), file)
}

// handleGeneratedImages 按生成时间倒序列出保存的对话中模型生成的图片
func (s *server) handleGeneratedImages(w http.ResponseWriter, r *http.Request) {
	images, err := s.config.Prompts.GeneratedImages(r.Context())
	if err != nil {
		writePromptError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string][]GeneratedImage{"images": images})
}

// handleDeleteGeneratedImage 从全部对话中移除模型生成的一张图片
func (s *server) handleDeleteGeneratedImage(w http.ResponseWriter, r *http.Request) {
	if err := s.config.Prompts.DeleteGeneratedImage(r.Context(), r.PathValue("id")); err != nil {
		writePromptError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *server) handleSystemInstructions(w http.ResponseWriter, r *http.Request) {
	presets, err := s.config.Prompts.SystemInstructions(r.Context())
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, "prompt_store_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, struct {
		Presets []SystemInstructionPreset `json:"presets"`
	}{presets})
}

func (s *server) handleSaveSystemInstruction(w http.ResponseWriter, r *http.Request) {
	var preset SystemInstructionPreset
	if err := decodeJSON(r, &preset); err != nil {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	preset.ID = r.PathValue("id")
	if err := s.config.Prompts.SaveSystemInstruction(r.Context(), preset); err != nil {
		writeAdminError(w, http.StatusInternalServerError, "prompt_store_failed", err.Error())
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *server) handleDeleteSystemInstruction(w http.ResponseWriter, r *http.Request) {
	if err := s.config.Prompts.DeleteSystemInstruction(r.Context(), r.PathValue("id")); err != nil {
		writeAdminError(w, http.StatusInternalServerError, "prompt_store_failed", err.Error())
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func writePromptError(w http.ResponseWriter, err error) {
	if errors.Is(err, ErrPromptNotFound) {
		writeAdminError(w, http.StatusNotFound, "prompt_not_found", "Prompt not found")
		return
	}
	writeAdminError(w, http.StatusInternalServerError, "prompt_store_failed", err.Error())
}
