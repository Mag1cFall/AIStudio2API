package api

import (
	"bytes"
	"context"
	"encoding/xml"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"mime/multipart"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

// imageEditMultipartMemory 是图片编辑表单在内存中保留的字节数，超出部分写入临时文件
const imageEditMultipartMemory = 32 << 20

const imageEditMaskInstruction = "The previous image is an edit mask for the first image: white pixels mark the area to edit and black pixels mark the area to keep. Apply the following edit only inside the white area and keep everything else unchanged."

// handleOpenAIImageEdits 将 multipart 的 image 或 image[] 与 mask 作为参考图片，随提示词按 OpenAI Images 参数生成编辑结果
func (s *server) handleOpenAIImageEdits(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseMultipartForm(imageEditMultipartMemory); err != nil {
		if r.MultipartForm != nil {
			_ = r.MultipartForm.RemoveAll()
		}
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	defer r.MultipartForm.RemoveAll()
	request := openAIImageRequest{
		Model: r.FormValue("model"), Prompt: r.FormValue("prompt"), Size: r.FormValue("size"),
		Quality: r.FormValue("quality"), Background: r.FormValue("background"), Complexity: r.FormValue("complexity"),
		ResponseFormat: r.FormValue("response_format"), OutputFormat: r.FormValue("output_format"),
		SafetyIdentifier: r.FormValue("safety_identifier"), User: r.FormValue("user"),
	}
	request.Stream, _ = strconv.ParseBool(r.FormValue("stream"))
	if value := strings.TrimSpace(r.FormValue("output_compression")); value != "" {
		compression, err := strconv.Atoi(value)
		if err != nil {
			writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "output_compression must be an integer")
			return
		}
		request.OutputCompression = &compression
	}
	if value := strings.TrimSpace(r.FormValue("frame_count")); value != "" {
		frames, err := strconv.Atoi(value)
		if err != nil {
			writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "frame_count must be an integer")
			return
		}
		request.FrameCount = &frames
	}
	if value := strings.TrimSpace(r.FormValue("frame_duration_ms")); value != "" {
		duration, err := strconv.Atoi(value)
		if err != nil {
			writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "frame_duration_ms must be an integer")
			return
		}
		request.FrameDurationMs = &duration
	}
	if value := strings.TrimSpace(r.FormValue("n")); value != "" {
		count, err := strconv.Atoi(value)
		if err != nil {
			writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "n must be an integer")
			return
		}
		request.N = count
	}
	var inputs []aistudio.Part
	for _, header := range append(r.MultipartForm.File["image"], r.MultipartForm.File["image[]"]...) {
		data, err := readMultipartFile(header)
		if err != nil {
			writeOpenAIError(w, http.StatusBadRequest, "invalid_request", err.Error())
			return
		}
		if len(data) == 0 {
			writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "image must not be empty")
			return
		}
		mimeType, data := normalizeImagePayload(attachmentMIME(header.Header.Get("Content-Type"), header.Filename, data), data)
		inputs = append(inputs, aistudio.Part{InlineData: &aistudio.Blob{MIME: mimeType, Data: data}})
	}
	if len(inputs) == 0 {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "image is required")
		return
	}
	if masks := r.MultipartForm.File["mask"]; len(masks) > 0 {
		data, err := readMultipartFile(masks[0])
		if err == nil {
			data, err = imageEditMask(data)
		}
		if err != nil {
			writeOpenAIError(w, http.StatusBadRequest, "invalid_request", err.Error())
			return
		}
		inputs = append(inputs, aistudio.Part{InlineData: &aistudio.Blob{MIME: "image/png", Data: data}}, aistudio.Part{Text: imageEditMaskInstruction})
	}
	s.writeOpenAIImages(w, r, request, inputs, "image_edit")
}

func readMultipartFile(header *multipart.FileHeader) ([]byte, error) {
	file, err := header.Open()
	if err != nil {
		return nil, err
	}
	defer file.Close()
	return io.ReadAll(file)
}

// responsesImageMask 是 image_generation 工具的编辑遮罩，image_url 为 data URL 或 http(s) URL
type responsesImageMask struct {
	ImageURL string `json:"image_url,omitempty"`
	FileID   string `json:"file_id,omitempty"`
}

// imageGenerationMask 读取编辑遮罩图片并转为黑白灰度 PNG，ImageURL 为空时按 FileID 从文件服务下载
func (s *server) imageGenerationMask(ctx context.Context, mask responsesImageMask) ([]byte, error) {
	if mask.ImageURL == "" {
		service, ok := s.service.(aistudio.FileService)
		if !ok {
			return nil, fmt.Errorf("file content is unavailable")
		}
		media, err := service.DownloadFile(ctx, mask.FileID)
		if err != nil {
			return nil, err
		}
		defer media.Body.Close()
		data, err := io.ReadAll(media.Body)
		if err != nil {
			return nil, err
		}
		return imageEditMask(data)
	}
	part, err := fileOrInlinePart(mask.ImageURL, "")
	if err != nil {
		return nil, err
	}
	contents := []aistudio.Content{{Parts: []aistudio.Part{part}}}
	if err := inlineRemoteMedia(ctx, contents); err != nil {
		return nil, err
	}
	if contents[0].Parts[0].InlineData == nil {
		return nil, fmt.Errorf("image_url must be a data URL or an http(s) URL")
	}
	return imageEditMask(contents[0].Parts[0].InlineData.Bytes())
}

// withImageMask 将遮罩与说明插入最后一条 user 轮末个媒体之后，该轮无媒体时插在开头，无 user 轮时追加新轮
func withImageMask(contents []aistudio.Content, mask []byte) []aistudio.Content {
	masked := []aistudio.Part{{InlineData: &aistudio.Blob{MIME: "image/png", Data: mask}}, {Text: imageEditMaskInstruction}}
	index := len(contents) - 1
	for index >= 0 && contents[index].Role != aistudio.RoleUser {
		index--
	}
	if index < 0 {
		return append(slices.Clone(contents), aistudio.Content{Role: aistudio.RoleUser, Parts: masked})
	}
	position := 0
	for offset, part := range contents[index].Parts {
		if part.InlineData != nil || part.File != nil || part.ExternalMedia != nil {
			position = offset + 1
		}
	}
	edited := slices.Clone(contents)
	edited[index].Parts = slices.Concat(contents[index].Parts[:position], masked, contents[index].Parts[position:])
	return edited
}

// imageEditMask 把 OpenAI 遮罩中完全透明的像素转换为白色、其余像素转换为黑色，返回灰度 PNG
func imageEditMask(data []byte) ([]byte, error) {
	source, err := decodeAnyImage(data)
	if err != nil {
		return nil, fmt.Errorf("mask must be a valid image: %w", err)
	}
	bounds := source.Bounds()
	mask := image.NewGray(bounds)
	for y := bounds.Min.Y; y < bounds.Max.Y; y++ {
		for x := bounds.Min.X; x < bounds.Max.X; x++ {
			if _, _, _, alpha := source.At(x, y).RGBA(); alpha == 0 {
				mask.SetGray(x, y, color.Gray{Y: 255})
			}
		}
	}
	var encoded bytes.Buffer
	if err := png.Encode(&encoded, mask); err != nil {
		return nil, err
	}
	return encoded.Bytes(), nil
}

func normalizeImageTask(value string) (string, error) {
	switch normalized := strings.ToLower(strings.TrimSpace(value)); normalized {
	case "", "task_unspecified":
		return "", nil
	case "upscale", "svg_layering":
		return normalized, nil
	default:
		return "", fmt.Errorf("task must be upscale or svg_layering")
	}
}

// imageRoleInstruction 校验参考图角色并返回紧跟图片的编辑说明
func imageRoleInstruction(value string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "", "reference_type_unspecified":
		return "", nil
	case "base_image":
		return "The previous image is the base image to edit.", nil
	case "mask":
		return strings.Replace(imageEditMaskInstruction, "for the first image", "for the base image", 1), nil
	default:
		return "", fmt.Errorf("reference_type must be base_image or mask")
	}
}

// svgDimensions 优先从 SVG 根元素的 width/height（无单位或 px）、其次从 viewBox 解析整数像素尺寸
func svgDimensions(data []byte) image.Point {
	var root struct {
		Width   string `xml:"width,attr"`
		Height  string `xml:"height,attr"`
		ViewBox string `xml:"viewBox,attr"`
	}
	if err := xml.Unmarshal(data, &root); err != nil {
		return image.Point{}
	}
	parsePx := func(raw string) int {
		value, err := strconv.ParseFloat(strings.TrimSuffix(strings.TrimSpace(raw), "px"), 64)
		if err != nil || value <= 0 {
			return 0
		}
		return int(value + 0.5)
	}
	if width, height := parsePx(root.Width), parsePx(root.Height); width > 0 && height > 0 {
		return image.Pt(width, height)
	}
	if fields := strings.Fields(strings.ReplaceAll(root.ViewBox, ",", " ")); len(fields) == 4 {
		if width, height := parsePx(fields[2]), parsePx(fields[3]); width > 0 && height > 0 {
			return image.Pt(width, height)
		}
	}
	return image.Point{}
}
