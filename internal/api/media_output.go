package api

import (
	"encoding/hex"
	"errors"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unsafe"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

// mediaOutput 决定 Chat 与 Messages 正文引用生成媒体的方式
type mediaOutput struct {
	// base 是媒体 URL 使用的服务地址，为空时以 data URI 内联
	base  string
	store *mediaStore
}

// mediaStore 按内容 SHA-256 命名保存生成媒体，总大小超过 limit 字节时按修改时间从旧到新回收
// mu 仅串行化 trim 目录扫描与删除，文件写入与时间戳刷新直接操作文件系统
type mediaStore struct {
	dir   string
	limit int64
	mu    sync.Mutex
}

// mediaFile 是媒体目录中的一个文件，修改时间为最近一次使用的时间
type mediaFile struct {
	name string
	size int64
	used time.Time
}

// save 写入媒体文件，已存在的文件只刷新使用时间，写入新文件后按上限回收
func (store *mediaStore) save(name string, data []byte) error {
	path := filepath.Join(store.dir, name)
	if _, err := os.Stat(path); err == nil {
		store.touch(name)
		return nil
	}
	if err := os.MkdirAll(store.dir, 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		return err
	}
	if err := store.trim(); err != nil {
		slog.Warn("媒体目录回收失败", "dir", store.dir, "error", err)
	}
	return nil
}

// touch 把媒体目录中文件的修改时间刷新为当前时间，指向目录外的名称不处理
func (store *mediaStore) touch(name string) {
	if !filepath.IsLocal(name) {
		return
	}
	now := time.Now()
	if err := os.Chtimes(filepath.Join(store.dir, name), now, now); err != nil && !errors.Is(err, fs.ErrNotExist) {
		slog.Warn("刷新媒体文件使用时间失败", "file", name, "error", err)
	}
}

func (store *mediaStore) trim() error {
	store.mu.Lock()
	defer store.mu.Unlock()
	entries, err := os.ReadDir(store.dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	files := make([]mediaFile, 0, len(entries))
	var total int64
	for _, entry := range entries {
		if !entry.Type().IsRegular() {
			continue
		}
		info, err := entry.Info()
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		files = append(files, mediaFile{name: entry.Name(), size: info.Size(), used: info.ModTime()})
		total += info.Size()
	}
	slices.SortFunc(files, func(a, b mediaFile) int { return a.used.Compare(b.used) })
	var removeErr error
	for _, file := range files {
		if total <= store.limit {
			break
		}
		if err := os.Remove(filepath.Join(store.dir, file.name)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			removeErr = errors.Join(removeErr, err)
			continue
		}
		total -= file.size
	}
	return removeErr
}

var mediaExtensions = map[string]string{
	"image/jpeg":    ".jpg",
	"image/png":     ".png",
	"image/webp":    ".webp",
	"image/gif":     ".gif",
	"image/svg+xml": ".svg",
	"audio/mpeg":    ".mp3",
	"audio/wav":     ".wav",
	"video/mp4":     ".mp4",
}

var mediaTypes = map[string]string{".jpg": "image/jpeg", ".png": "image/png", ".webp": "image/webp", ".gif": "image/gif", ".svg": "image/svg+xml"}

// mediaOutputFor 按当前设置与请求地址返回本次请求的媒体输出方式
func (s *server) mediaOutputFor(r *http.Request) mediaOutput {
	if s.config.MediaLinks == nil {
		return mediaOutput{}
	}
	enabled, base := s.config.MediaLinks()
	if !enabled {
		return mediaOutput{}
	}
	if base == "" {
		base = requestOrigin(r)
	}
	return mediaOutput{base: strings.TrimRight(base, "/"), store: s.media}
}

func (output mediaOutput) save(media aistudio.Blob) error {
	if output.base == "" || media.Empty() {
		return nil
	}
	return output.store.save(mediaFileName(media), media.Bytes())
}

func (output mediaOutput) saveEvents(events []aistudio.Event) error {
	for _, event := range events {
		if event.Kind == aistudio.EventMedia && event.InlineData != nil {
			if err := output.save(*event.InlineData); err != nil {
				return err
			}
		}
	}
	return nil
}

// markdown 把媒体 Part 写成 Markdown 图片或链接，内联媒体在 URL 模式下指向媒体目录
func (output mediaOutput) markdown(part aistudio.Part) string {
	var mimeType, url string
	switch {
	case part.InlineData != nil:
		mimeType = part.InlineData.MIME
		if output.base != "" {
			url = output.base + "/media/" + mediaFileName(*part.InlineData)
		}
	case part.ExternalMedia != nil:
		mimeType, url = part.ExternalMedia.MIME, part.ExternalMedia.URL
	default:
		return ""
	}
	prefix := "[media]("
	if strings.HasPrefix(mimeType, "image/") {
		prefix = "![media]("
	}
	if url != "" || part.InlineData == nil {
		return prefix + url + ")"
	}
	// Base64 直接写入结果，它自带的首尾引号换成逗号与右括号
	head := prefix + "data:" + mimeType + ";base64"
	text := aistudio.Base64JSON(part.InlineData).AppendJSON([]byte(head))
	text[len(head)], text[len(text)-1] = ',', ')'
	return unsafe.String(unsafe.SliceData(text), len(text))
}

// mediaFileName 生成 "<sha256><扩展名>" 文件名，未知 MIME 使用 .bin
func mediaFileName(media aistudio.Blob) string {
	sum := media.SHA256()
	extension := ".bin"
	mimeType, _, _ := strings.Cut(media.MIME, ";")
	if value, ok := mediaExtensions[strings.ToLower(strings.TrimSpace(mimeType))]; ok {
		extension = value
	}
	return hex.EncodeToString(sum[:]) + extension
}

// handleMedia 返回 URL 模式下保存的生成媒体并刷新它的使用时间
func (s *server) handleMedia(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	http.ServeFileFS(w, r, os.DirFS(s.config.MediaDir), r.PathValue("file"))
	s.media.touch(r.PathValue("file"))
}

// assistantImagePattern 匹配正文中的 Markdown 图片：data URL 到 Base64 之前为止，本服务 /media/ 的 64 位十六进制 jpg/png/webp 为整个图片
var assistantImagePattern = regexp.MustCompile(`!\[[^\]]*\]\((?:data:image/[A-Za-z0-9.+-]+;base64,|https?://[^\s)]+/media/([0-9a-f]{64}(\.(?:jpg|png|webp)))\))`)

// base64Characters 是标准与 URL-safe Base64 及换行的全部字符
const base64Characters = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/-_=\r\n"

// restoreAssistantImages 把 assistant 正文中的 data URL 图片与指向本服务媒体目录的图片恢复为图片输入
func (s *server) restoreAssistantImages(contents []aistudio.Content) error {
	candidate := func(part aistudio.Part) bool {
		return !part.Thought && (strings.Contains(part.Text, "data:image/") || strings.Contains(part.Text, "/media/"))
	}
	for index := range contents {
		if contents[index].Role != aistudio.RoleAssistant || !slices.ContainsFunc(contents[index].Parts, candidate) {
			continue
		}
		parts := make([]aistudio.Part, 0, len(contents[index].Parts))
		for _, part := range contents[index].Parts {
			if !candidate(part) {
				parts = append(parts, part)
				continue
			}
			restored, err := s.assistantImageParts(part)
			if err != nil {
				return err
			}
			parts = append(parts, restored...)
		}
		contents[index].Parts = parts
	}
	return nil
}

// markdownContainer 匹配行首的缩进、引用与列表标记
var markdownContainer = regexp.MustCompile(`^(?:[ \t>]|(?:[-*+]|\d{1,9}[.)])[ \t])*`)

// markdownCode 返回 Markdown 正文中围栏代码块与行内代码的起止位置，按先后排列；没有闭合的围栏与反引号不算代码
func markdownCode(text string) [][2]int {
	if !strings.Contains(text, "`") && !strings.Contains(text, "~~~") {
		return nil
	}
	var spans [][2]int
	// inline 在一个段落中按等长的反引号配对行内代码
	inline := func(start, end int) {
		for start < end {
			open := strings.IndexByte(text[start:end], '`')
			if open < 0 {
				return
			}
			open += start
			width := leadingRun(text[open:end], '`')
			start = open + width
			for next := start; next < end; {
				offset := strings.IndexByte(text[next:end], '`')
				if offset < 0 {
					break
				}
				next += offset
				run := leadingRun(text[next:end], '`')
				next += run
				if run == width {
					spans = append(spans, [2]int{open, next})
					start = next
					break
				}
			}
		}
	}
	paragraph, fence, width, opened := 0, byte(0), 0, 0
	for start := 0; start < len(text); {
		end := len(text)
		if offset := strings.IndexByte(text[start:], '\n'); offset >= 0 {
			end = start + offset + 1
		}
		line := text[start:min(end, start+256)]
		if fence == 0 {
			line = line[len(markdownContainer.FindString(line)):]
		} else {
			line = strings.TrimLeft(line, " \t>")
		}
		switch run := fenceRun(line); {
		case fence != 0:
			if run >= width && line[0] == fence && strings.TrimSpace(line[run:]) == "" {
				spans = append(spans, [2]int{opened, end})
				fence, paragraph = 0, end
			}
		case run > 0 && !(line[0] == '`' && strings.Contains(line[run:], "`")):
			inline(paragraph, start)
			fence, width, opened = line[0], run, start
		case strings.TrimSpace(line) == "":
			inline(paragraph, start)
			paragraph = end
		}
		start = end
	}
	if fence != 0 {
		paragraph = opened
	}
	inline(paragraph, len(text))
	return spans
}

// fenceRun 返回行首围栏标记的长度，不是围栏时为 0
func fenceRun(line string) int {
	if line == "" || line[0] != '`' && line[0] != '~' {
		return 0
	}
	if run := leadingRun(line, line[0]); run >= 3 {
		return run
	}
	return 0
}

// leadingRun 返回 text 开头连续的 character 个数
func leadingRun(text string, character byte) int {
	count := 0
	for count < len(text) && text[count] == character {
		count++
	}
	return count
}

// assistantImageParts 把正文拆为文本与内联图片并保持原顺序，代码中的写法、已回收的媒体链接与不能解码为图片的 data URL 保持原文本
func (s *server) assistantImageParts(part aistudio.Part) ([]aistudio.Part, error) {
	text := part.Text
	parts := make([]aistudio.Part, 0)
	position := 0
	code := markdownCode(text)
	for _, match := range assistantImagePattern.FindAllStringSubmatchIndex(text, -1) {
		if slices.ContainsFunc(code, func(span [2]int) bool { return match[0] >= span[0] && match[0] < span[1] }) {
			continue
		}
		end := match[1]
		var image aistudio.Part
		if match[2] < 0 {
			size := strings.IndexByte(text[end:], ')')
			if size <= 0 || strings.TrimLeft(text[end:end+size], base64Characters) != "" {
				continue
			}
			end += size
			url := match[0] + strings.IndexByte(text[match[0]:], ']') + len("](")
			var err error
			if image, err = fileOrInlinePart(text[url:end], ""); err != nil {
				continue
			}
			if config, err := imageConfig(image.InlineData.Bytes()); err != nil || config.Width <= 0 || config.Height <= 0 {
				continue
			}
			end++
		} else {
			name := text[match[2]:match[3]]
			data, err := os.ReadFile(filepath.Join(s.config.MediaDir, name))
			if s.config.MediaDir == "" || errors.Is(err, fs.ErrNotExist) {
				continue
			}
			if err != nil {
				return nil, err
			}
			s.media.touch(name)
			image = aistudio.Part{InlineData: &aistudio.Blob{MIME: mediaTypes[text[match[4]:match[5]]], Data: data}}
		}
		if match[0] > position {
			parts = append(parts, aistudio.Part{Text: text[position:match[0]]})
		}
		parts = append(parts, image)
		position = end
	}
	if position == 0 {
		return []aistudio.Part{part}, nil
	}
	if position < len(text) {
		parts = append(parts, aistudio.Part{Text: text[position:]})
	}
	return parts, nil
}
