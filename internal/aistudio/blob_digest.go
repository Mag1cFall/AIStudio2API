package aistudio

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"hash"
	"io"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unsafe"

	"github.com/Mag1cFall/AIStudio2API/internal/base64simd"
	"github.com/Mag1cFall/AIStudio2API/internal/jsonscan"
)

// blobLazy 保存不可变附件的惰性解码与摘要缓存
// rawBase64 与 decodedLen 构造后只读；mu 保护 decoded 按需解码，shaOnce 保证 sum 只计算一次
type blobLazy struct {
	rawBase64  []byte
	decodedLen int
	mu         sync.Mutex
	decoded    []byte
	shaOnce    sync.Once
	sum        [sha256.Size]byte
}

// NewBlob 构造不可变附件；首次 SHA256 计算结果缓存在附件内，供选号、轮次摘要与上传复用
func NewBlob(mime string, data []byte) *Blob {
	return &Blob{MIME: mime, Data: data, lazy: &blobLazy{decodedLen: len(data)}}
}

// NewBlobWithBase64 构造附带已校验标准 Base64 切片的不可变附件，编码发送与 WAA 摘要直接复用该切片
func NewBlobWithBase64(mime string, data, rawBase64 []byte) *Blob {
	return &Blob{
		MIME: mime,
		Data: data,
		lazy: &blobLazy{rawBase64: rawBase64, decodedLen: len(data)},
	}
}

// NewLazyBlob 返回仅持有已校验标准 Base64 切片的不可变大附件，仅在调用 Bytes 时按需用 SIMD 解码
func NewLazyBlob(mime string, rawBase64 []byte) *Blob {
	decodedLen := exactBase64DecodedLen(rawBase64)
	return &Blob{
		MIME: mime,
		lazy: &blobLazy{rawBase64: rawBase64, decodedLen: decodedLen},
	}
}

func exactBase64DecodedLen(raw []byte) int {
	n := len(raw)
	if n == 0 {
		return 0
	}
	out := (n / 4) * 3
	if raw[n-1] == '=' {
		out--
		if n >= 2 && raw[n-2] == '=' {
			out--
		}
	}
	return out
}

// Empty 返回附件是否为空或不含有效字节
func (blob *Blob) Empty() bool {
	return blob == nil || blob.Size() == 0
}

// Size 返回附件的原始二进制字节数，不触发惰性 Base64 解码
func (blob *Blob) Size() int {
	if blob == nil {
		return 0
	}
	if len(blob.Data) > 0 {
		return len(blob.Data)
	}
	if blob.lazy != nil {
		return blob.lazy.decodedLen
	}
	return 0
}

// RawBase64 返回随不可变附件保存的已校验标准 Base64 切片，不可用或内容长度已变化时返回 nil
func (blob *Blob) RawBase64() []byte {
	if blob == nil || blob.lazy == nil || len(blob.lazy.rawBase64) == 0 {
		return nil
	}
	if len(blob.Data) > 0 && len(blob.Data) != blob.lazy.decodedLen {
		return nil
	}
	return blob.lazy.rawBase64
}

// Bytes 返回附件的原始二进制字节；惰性附件在首次调用时经 SIMD 解码一次并缓存在锁内
func (blob *Blob) Bytes() []byte {
	if blob == nil {
		return nil
	}
	if len(blob.Data) > 0 || blob.lazy == nil || len(blob.lazy.rawBase64) == 0 {
		return blob.Data
	}
	l := blob.lazy
	l.mu.Lock()
	if l.decoded == nil {
		dst := make([]byte, base64simd.DecodedLen(len(l.rawBase64)))
		n, err := base64simd.Decode(dst, l.rawBase64)
		if err == nil {
			l.decoded = dst[:n]
		} else {
			l.decoded = []byte{}
		}
	}
	decoded := l.decoded
	l.mu.Unlock()
	return decoded
}

// NewReader 返回附件原始字节的流式读取器：惰性大附件按块以 SIMD 流式解码，不分配整份原始字节缓冲
func (blob *Blob) NewReader() io.Reader {
	if blob == nil {
		return bytes.NewReader(nil)
	}
	if len(blob.Data) > 0 || blob.lazy == nil || len(blob.lazy.rawBase64) == 0 {
		return bytes.NewReader(blob.Data)
	}
	return &lazyBase64Reader{raw: blob.lazy.rawBase64}
}

type lazyBase64Reader struct {
	raw    []byte
	buf    [24 * 1024]byte
	bufOff int
	bufEnd int
}

func (r *lazyBase64Reader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if r.bufOff < r.bufEnd {
		n := copy(p, r.buf[r.bufOff:r.bufEnd])
		r.bufOff += n
		return n, nil
	}
	if len(r.raw) == 0 {
		return 0, io.EOF
	}
	const b64Chunk = 32 * 1024
	if len(p) >= len(r.buf) {
		inLen := min((len(p)/3)*4, len(r.raw))
		if inLen >= 4 {
			inLen &^= 3
			n, err := base64simd.Decode(p, r.raw[:inLen])
			if err != nil {
				return 0, err
			}
			r.raw = r.raw[inLen:]
			return n, nil
		}
	}
	inLen := min(b64Chunk, len(r.raw))
	n, err := base64simd.Decode(r.buf[:], r.raw[:inLen])
	if err != nil {
		return 0, err
	}
	r.raw = r.raw[inLen:]
	copied := copy(p, r.buf[:n])
	r.bufOff = copied
	r.bufEnd = n
	return copied, nil
}

// SHA256 返回附件原始字节的 SHA-256：不可变附件只计算一次，惰性大附件按 32 KiB 栈块流式解码计算不分配整份原始缓冲
func (blob *Blob) SHA256() [sha256.Size]byte {
	if blob == nil {
		return sha256.Sum256(nil)
	}
	if blob.lazy == nil {
		return sha256.Sum256(blob.Data)
	}
	if len(blob.Data) > 0 && len(blob.Data) != blob.lazy.decodedLen {
		return sha256.Sum256(blob.Data)
	}
	l := blob.lazy
	l.shaOnce.Do(func() {
		if len(blob.Data) > 0 {
			l.sum = sha256.Sum256(blob.Data)
			return
		}
		if len(l.rawBase64) == 0 {
			l.sum = sha256.Sum256(nil)
			return
		}
		h := sha256.New()
		const b64Chunk = 32 * 1024 // 4 的倍数，解码到 24 KiB 栈缓冲
		var decBuf [24 * 1024]byte
		raw := l.rawBase64
		for off := 0; off < len(raw); off += b64Chunk {
			end := min(off+b64Chunk, len(raw))
			n, err := base64simd.Decode(decBuf[:], raw[off:end])
			if err != nil {
				l.sum = sha256.Sum256(blob.Bytes())
				return
			}
			_, _ = h.Write(decBuf[:n])
		}
		h.Sum(l.sum[:0])
	})
	return l.sum
}

// Base64JSON 返回供 JSON 编码器与流式写出器复用已校验 Base64 或 SIMD 编码的包装值
func Base64JSON(blob *Blob) BlobBase64JSON {
	return BlobBase64JSON{blob: blob}
}

// BlobBase64JSON 包装内联媒体供 marshalWAAArray 与公开协议出站走 SIMD Base64 编码或零拷贝复用已校验 Base64
type BlobBase64JSON struct {
	blob *Blob
}

// AppendJSON 把带引号的标准 Base64 追加到 dst，已校验附件直接拷贝，其余走 SIMD 编码
func (b BlobBase64JSON) AppendJSON(dst []byte) []byte {
	if b.blob == nil {
		return append(dst, "null"...)
	}
	if raw := b.blob.RawBase64(); raw != nil {
		dst = slices.Grow(dst, len(raw)+2)
		dst = append(dst, '"')
		dst = append(dst, raw...)
		return append(dst, '"')
	}
	data := b.blob.Bytes()
	n := base64.StdEncoding.EncodedLen(len(data))
	dst = slices.Grow(dst, n+2)
	dst = append(dst, '"')
	start := len(dst)
	dst = dst[:start+n]
	base64simd.Encode(dst[start:], data)
	return append(dst, '"')
}

// MarshalJSON 支持标准 json.Marshal 路径走 SIMD 编码或直接复用已校验 Base64
func (b BlobBase64JSON) MarshalJSON() ([]byte, error) {
	return b.AppendJSON(nil), nil
}

// WriteJSONStringTo 把引号包裹的标准 Base64 直接流式写入 w，已校验大附件零拷贝直写，其余按 24 KiB 栈块 SIMD 编码
func (b BlobBase64JSON) WriteJSONStringTo(w io.Writer) error {
	if b.blob == nil {
		_, err := w.Write([]byte("null"))
		return err
	}
	quote := [1]byte{'"'}
	if _, err := w.Write(quote[:]); err != nil {
		return err
	}
	if raw := b.blob.RawBase64(); raw != nil {
		if _, err := w.Write(raw); err != nil {
			return err
		}
		_, err := w.Write(quote[:])
		return err
	}
	data := b.blob.Bytes()
	const rawChunk = 24 * 1024
	var encBuf [32 * 1024]byte
	for off := 0; off < len(data); off += rawChunk {
		end := min(off+rawChunk, len(data))
		n := base64.StdEncoding.EncodedLen(end - off)
		base64simd.Encode(encBuf[:n], data[off:end])
		if _, err := w.Write(encBuf[:n]); err != nil {
			return err
		}
	}
	_, err := w.Write(quote[:])
	return err
}

// hashInlineBlob 按 24 KiB 分块以 SIMD 编码并流式写入 SHA-256，防止纯文本路径栈帧膨胀
func hashInlineBlob(h hash.Hash, data []byte) {
	const rawChunk = 24 * 1024
	var encBuf [32 * 1024]byte
	for off := 0; off < len(data); off += rawChunk {
		end := min(off+rawChunk, len(data))
		n := base64.StdEncoding.EncodedLen(end - off)
		base64simd.Encode(encBuf[:n], data[off:end])
		_, _ = h.Write(encBuf[:n])
	}
}

// bindingDigest 流式计算 GenerateContent 与 CreateDecision 各 Part 绑定文本（空格连接）的 SHA-256 小写十六进制摘要
func bindingDigest(contents []Content) (string, error) {
	if len(contents) == 0 {
		return "", fmt.Errorf("GenerateContent contents 不能为空")
	}
	h := sha256.New()
	var space = [1]byte{' '}
	written := 0
	for _, content := range contents {
		for _, part := range content.Parts {
			if written > 0 {
				_, _ = h.Write(space[:])
			}
			written++
			switch {
			case part.Text != "":
				_, _ = h.Write(unsafe.Slice(unsafe.StringData(part.Text), len(part.Text)))
			case part.InlineData != nil:
				if raw := part.InlineData.RawBase64(); raw != nil {
					_, _ = h.Write(raw)
				} else {
					hashInlineBlob(h, part.InlineData.Bytes())
				}
			case part.File != nil:
				_, _ = h.Write(unsafe.Slice(unsafe.StringData(part.File.ID), len(part.File.ID)))
			}
		}
	}
	var sum [sha256.Size]byte
	h.Sum(sum[:0])
	return hex.EncodeToString(sum[:]), nil
}

// generateTurnMeta 保存单轮对话供 pageElements 计算页面高度与轮数所需的轻量信息
type generateTurnMeta struct {
	isModel bool
	text    string
}

// GenerateBodyMeta 保存 GenerateContent 编码或单遍扫描时提取的轻量元数据，供运行时直接读取
type GenerateBodyMeta struct {
	Model               string
	ThinkingLevel       int64
	SystemRaw           json.RawMessage
	ToolsRaw            json.RawMessage
	Contents            []json.RawMessage
	Turns               []generateTurnMeta
	LastUserPrompt      string
	HasLastUserPrompt   bool
	LastUserAttachments int
	LastUserInlineImgs  int
	LastUserFileIDs     []string
	FunctionResult      string
	HasFunctionResult   bool
	// FunctionCountBody 仅在末轮为函数结果时保存发往 CountTokens 的真实 [model, 倒数两轮] 正文，不含摘要占位
	FunctionCountBody []byte
	SubmitRounds      int
}

type bodyMetaContextKey struct{}

func withBodyMeta(ctx context.Context, meta *GenerateBodyMeta) context.Context {
	if meta == nil {
		return ctx
	}
	return context.WithValue(ctx, bodyMetaContextKey{}, meta)
}

func bodyMetaFrom(ctx context.Context) *GenerateBodyMeta {
	meta, _ := ctx.Value(bodyMetaContextKey{}).(*GenerateBodyMeta)
	return meta
}

// buildGenerateBodyMeta 在编码 GenerateContent 时直接从结构体构造轻量元数据，不扫描或保留大媒体 Base64 字节
// turns 是各轮在已编码正文中的字节，不含附件的轮次直接引用，为 nil 时逐轮编码
func buildGenerateBodyMeta(request GenerateRequest, wire []any, turns []json.RawMessage) *GenerateBodyMeta {
	meta := &GenerateBodyMeta{
		Model: wireModelName(request.Model),
		Turns: make([]generateTurnMeta, 0, len(request.Contents)),
	}
	if len(wire) > 3 {
		if config, ok := wire[3].([]any); ok && len(config) > 16 {
			if thinking, ok := config[16].([]any); ok && len(thinking) > 3 {
				if level, ok := thinking[3].(int64); ok {
					meta.ThinkingLevel = catalogThinkingLevel(level)
				}
			}
		}
	}
	if len(wire) > 5 && wire[5] != nil {
		if raw, err := marshalWAASmall(wire[5]); err == nil {
			meta.SystemRaw = raw
		}
	}
	if len(wire) > 6 && wire[6] != nil {
		if raw, err := marshalWAASmall(wire[6]); err == nil {
			meta.ToolsRaw = raw
		}
	}
	userRounds := 0
	var contentsRaw []json.RawMessage
	if wireContents, ok := wire[1].([]any); ok {
		contentsRaw = make([]json.RawMessage, 0, len(wireContents))
		srcIdx := 0
		for i, item := range wireContents {
			var srcContent *Content
			for srcIdx < len(request.Contents) && len(request.Contents[srcIdx].Parts) == 0 {
				srcIdx++
			}
			if srcIdx < len(request.Contents) {
				srcContent = &request.Contents[srcIdx]
				srcIdx++
			}
			if turns != nil && srcContent != nil && !slices.ContainsFunc(srcContent.Parts, func(part Part) bool { return part.InlineData != nil || part.File != nil }) {
				contentsRaw = append(contentsRaw, turns[i])
			} else {
				contentsRaw = append(contentsRaw, compactContentFingerprint(srcContent, item))
			}
			content, ok := item.([]any)
			if !ok {
				meta.Turns = append(meta.Turns, generateTurnMeta{})
				continue
			}
			var role string
			if len(content) > 1 {
				role, _ = content[1].(string)
			}
			if role == "user" {
				userRounds++
			}
			isLast := i == len(wireContents)-1
			parts, _ := content[0].([]any)
			var turnTexts []string
			var promptTexts []string
			for _, rawPart := range parts {
				part, ok := rawPart.([]any)
				if !ok {
					continue
				}
				if len(part) > 1 {
					if text, ok := part[1].(string); ok {
						isThought := len(part) > 12 && part[12] == int64(1)
						if !isThought && text != "" {
							turnTexts = append(turnTexts, text)
						}
						if isLast && role == "user" {
							if clean := strings.ReplaceAll(text, "\x00", ""); clean != "" {
								promptTexts = append(promptTexts, clean)
							}
						}
					}
				}
				if isLast && role == "user" {
					if len(part) > 2 && part[2] != nil {
						meta.LastUserAttachments++
						if inline, ok := part[2].([]any); ok && len(inline) > 0 {
							if mime, ok := inline[0].(string); ok && strings.HasPrefix(strings.ToLower(mime), "image/") {
								meta.LastUserInlineImgs++
							}
						}
					}
					if len(part) > 6 && part[6] != nil {
						meta.LastUserAttachments++
					}
					if len(part) > 5 && part[5] != nil {
						meta.LastUserAttachments++
						if ref, ok := part[5].([]any); ok && len(ref) > 0 {
							if fileID, ok := ref[0].(string); ok && fileID != "" {
								meta.LastUserFileIDs = append(meta.LastUserFileIDs, fileID)
							}
						}
					}
					if len(parts) == 1 && len(part) > 11 && part[11] != nil {
						if result, ok := part[11].([]any); ok && len(result) > 1 {
							if rawWire, err := marshalWAASmall(result[1]); err == nil {
								if decoded, err := decodeWireStruct(rawWire, "functionResponse.response", rawWire); err == nil {
									meta.FunctionResult = string(decoded)
									meta.HasFunctionResult = true
								}
							}
						}
					}
				}
			}
			meta.Turns = append(meta.Turns, generateTurnMeta{isModel: role == "model", text: strings.Join(turnTexts, "")})
			if isLast && role == "user" && len(promptTexts) > 0 {
				meta.LastUserPrompt = strings.Join(promptTexts, " ")
				meta.HasLastUserPrompt = true
			}
		}
		if meta.HasFunctionResult && len(wireContents) >= 2 {
			if raw, err := marshalWAASmall([]any{meta.Model, wireContents[len(wireContents)-2:]}); err == nil {
				meta.FunctionCountBody = raw
			}
		}
	}
	meta.Contents = contentsRaw
	meta.SubmitRounds = max(userRounds-1, 1)
	return meta
}

// compactContentFingerprint 生成供 StartsNewChat 与 Camoufox 前缀比对的紧凑单轮指纹
// 内联媒体与带 inlineMIME 的 Drive FileRef 统一归一化为 [mime, "#sha256:..."]，使跨轮指纹一致且不留附件原文
func compactContentFingerprint(src *Content, item any) json.RawMessage {
	if content, ok := item.([]any); ok && len(content) > 0 {
		if parts, ok := content[0].([]any); ok {
			var normalizedParts []any
			for j, rawPart := range parts {
				var srcPart *Part
				if src != nil && j < len(src.Parts) {
					srcPart = &src.Parts[j]
				}
				normPart, changed := normalizeFingerprintPart(srcPart, rawPart)
				if changed {
					if normalizedParts == nil {
						normalizedParts = slices.Clone(parts)
					}
					normalizedParts[j] = normPart
				}
			}
			if normalizedParts != nil {
				cloned := slices.Clone(content)
				cloned[0] = normalizedParts
				item = cloned
			}
		}
	}
	buf, err := appendWAAFingerprintValue(make([]byte, 0, 128), item)
	if err != nil {
		return nil
	}
	return buf
}

func inlineFingerprintBlob(mime string, sum [sha256.Size]byte) []any {
	return []any{strings.ToLower(strings.TrimSpace(mime)), "#sha256:" + hex.EncodeToString(sum[:])}
}

func normalizeFingerprintPart(src *Part, rawPart any) (any, bool) {
	part, ok := rawPart.([]any)
	if !ok {
		return rawPart, false
	}
	if len(part) > 2 {
		if inline, ok := part[2].([]any); ok && len(inline) >= 2 {
			if b, ok := inline[1].(BlobBase64JSON); ok && b.blob != nil {
				mime, _ := inline[0].(string)
				cloned := slices.Clone(part)
				cloned[2] = inlineFingerprintBlob(mime, b.blob.SHA256())
				return cloned, true
			}
		}
	}
	if src != nil && src.File != nil && src.File.inlineMIME != "" && len(part) > 5 && part[5] != nil {
		cloned := slices.Clone(part)
		cloned[5] = nil
		cloned[2] = inlineFingerprintBlob(src.File.inlineMIME, src.File.inlineSHA256)
		for len(cloned) > 3 && cloned[len(cloned)-1] == nil {
			cloned = cloned[:len(cloned)-1]
		}
		return cloned, true
	}
	return rawPart, false
}

func appendWAAFingerprintValue(dst []byte, v any) ([]byte, error) {
	switch x := v.(type) {
	case BlobBase64JSON:
		if x.blob == nil {
			return append(dst, "null"...), nil
		}
		sum := x.blob.SHA256()
		var hexBuf [sha256.Size * 2]byte
		hex.Encode(hexBuf[:], sum[:])
		dst = append(dst, `"#sha256:`...)
		dst = append(dst, hexBuf[:]...)
		return append(dst, '"'), nil
	case []any:
		if x == nil {
			return append(dst, "null"...), nil
		}
		dst = append(dst, '[')
		for i, item := range x {
			if i > 0 {
				dst = append(dst, ',')
			}
			var err error
			dst, err = appendWAAFingerprintValue(dst, item)
			if err != nil {
				return nil, err
			}
		}
		return append(dst, ']'), nil
	default:
		return appendWAAJSONValue(dst, v)
	}
}

func marshalWAASmall(v any) ([]byte, error) {
	return appendWAAJSONValue(make([]byte, 0, estimateWAAJSON(v)), v)
}

// rebuildWireArray 把若干已编码的 JSON 元素切片拼回紧凑 JSON 数组，不二次转义
func rebuildWireArray(items []json.RawMessage) json.RawMessage {
	total := 2 + max(len(items)-1, 0)
	for _, it := range items {
		total += len(it)
	}
	out := make([]byte, 0, total)
	out = append(out, '[')
	for i, it := range items {
		if i > 0 {
			out = append(out, ',')
		}
		out = append(out, it...)
	}
	out = append(out, ']')
	return out
}

// normalizeParsedInlinePart 将解析路径的内联媒体 part[2] 归一化为 [mime, "#sha256:..."]
// 形式与 buildGenerateBodyMeta 一致
func normalizeParsedInlinePart(part []json.RawMessage) (json.RawMessage, bool) {
	if len(part) <= 2 || isJSONNull(part[2]) {
		return nil, false
	}
	inline, ok := wireArray(part[2])
	if !ok || len(inline) < 2 {
		return nil, false
	}
	var mime, b64 string
	if json.Unmarshal(inline[0], &mime) != nil || json.Unmarshal(inline[1], &b64) != nil {
		return nil, false
	}
	decoded, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		return nil, false
	}
	fp, err := marshalWAASmall(inlineFingerprintBlob(mime, sha256.Sum256(decoded)))
	if err != nil {
		return nil, false
	}
	cloned := slices.Clone(part)
	cloned[2] = fp
	return rebuildWireArray(cloned), true
}

// parseGenerateBodyMeta 单遍解析 GenerateContent 正文，提取与 buildGenerateBodyMeta 同形的轻量元数据与归一化轮次指纹
func parseGenerateBodyMeta(body []byte) *GenerateBodyMeta {
	fields, ok := wireArray(body)
	if !ok || len(fields) < 2 {
		return nil
	}
	meta := &GenerateBodyMeta{
		ThinkingLevel: bodyThinkingLevel(fields),
		SystemRaw:     rawField(fields, 5),
		ToolsRaw:      rawField(fields, 6),
	}
	_ = json.Unmarshal(fields[0], &meta.Model)
	contents, ok := wireArray(fields[1])
	if !ok {
		return meta
	}
	meta.Contents = slices.Clone(contents)
	meta.Turns = make([]generateTurnMeta, 0, len(contents))
	userRounds := 0
	for i, raw := range contents {
		content, ok := wireArray(raw)
		if !ok {
			meta.Turns = append(meta.Turns, generateTurnMeta{})
			continue
		}
		var role string
		if len(content) > 1 {
			_ = json.Unmarshal(content[1], &role)
		}
		if role == "user" {
			userRounds++
		}
		isLast := i == len(contents)-1
		parts, _ := wireArray(rawAt(content, 0))
		var normParts []json.RawMessage
		var turnTexts []string
		var promptTexts []string
		for pi, rawPart := range parts {
			part, ok := wireArray(rawPart)
			if !ok {
				continue
			}
			if np, changed := normalizeParsedInlinePart(part); changed {
				if normParts == nil {
					normParts = slices.Clone(parts)
				}
				normParts[pi] = np
			}
			if len(part) > 1 && !isJSONNull(part[1]) {
				var text string
				if json.Unmarshal(part[1], &text) == nil {
					isThought := len(part) > 12 && string(bytes.TrimSpace(part[12])) == "1"
					if !isThought && text != "" {
						turnTexts = append(turnTexts, text)
					}
					if isLast && role == "user" {
						if clean := strings.ReplaceAll(text, "\x00", ""); clean != "" {
							promptTexts = append(promptTexts, clean)
						}
					}
				}
			}
			if isLast && role == "user" {
				if len(part) > 2 && !isJSONNull(part[2]) {
					meta.LastUserAttachments++
					if inline, ok := wireArray(part[2]); ok && len(inline) > 0 {
						var mime string
						if json.Unmarshal(inline[0], &mime) == nil && strings.HasPrefix(strings.ToLower(mime), "image/") {
							meta.LastUserInlineImgs++
						}
					}
				}
				if len(part) > 6 && !isJSONNull(part[6]) {
					meta.LastUserAttachments++
				}
				if len(part) > 5 && !isJSONNull(part[5]) {
					meta.LastUserAttachments++
					if ref, ok := wireArray(part[5]); ok && len(ref) > 0 {
						var fileID string
						if json.Unmarshal(ref[0], &fileID) == nil && fileID != "" {
							meta.LastUserFileIDs = append(meta.LastUserFileIDs, fileID)
						}
					}
				}
				if len(parts) == 1 && len(part) > 11 && !isJSONNull(part[11]) {
					if result, ok := wireArray(part[11]); ok && len(result) > 1 {
						if decoded, err := decodeWireStruct(result[1], "functionResponse.response", body); err == nil {
							meta.FunctionResult = string(decoded)
							meta.HasFunctionResult = true
						}
					}
				}
			}
		}
		if normParts != nil {
			clonedContent := slices.Clone(content)
			clonedContent[0] = rebuildWireArray(normParts)
			meta.Contents[i] = rebuildWireArray(clonedContent)
		}
		meta.Turns = append(meta.Turns, generateTurnMeta{isModel: role == "model", text: strings.Join(turnTexts, "")})
		if isLast && role == "user" && len(promptTexts) > 0 {
			meta.LastUserPrompt = strings.Join(promptTexts, " ")
			meta.HasLastUserPrompt = true
		}
	}
	if meta.HasFunctionResult && len(contents) >= 2 {
		if raw, err := json.Marshal([]any{meta.Model, contents[len(contents)-2:]}); err == nil {
			meta.FunctionCountBody = raw
		}
	}
	meta.SubmitRounds = max(userRounds-1, 1)
	return meta
}

// estimateWAAJSON 粗略预估 wire 数组序列化所需字节数，供一次性预分配切片减少扩容拷贝
func estimateWAAJSON(v any) int {
	switch x := v.(type) {
	case nil:
		return 4
	case string:
		return len(x) + 4
	case BlobBase64JSON:
		if x.blob == nil {
			return 4
		}
		if raw := x.blob.RawBase64(); raw != nil {
			return len(raw) + 2
		}
		return base64.StdEncoding.EncodedLen(x.blob.Size()) + 2
	case []byte:
		return base64.StdEncoding.EncodedLen(len(x)) + 2
	case []any:
		n := 2 + len(x)
		for _, item := range x {
			n += estimateWAAJSON(item)
		}
		return n
	case int, int64, float64, bool:
		return 8
	default:
		return 32
	}
}

// appendWAAJSONValue 将 wire 值按与 json.NewEncoder 逐字节一致的格式追加到 dst
// 字节切片与 BlobBase64JSON 走 SIMD Base64 编码或直接复用已校验原始切片
func appendWAAJSONValue(dst []byte, v any) ([]byte, error) {
	switch x := v.(type) {
	case nil:
		return append(dst, "null"...), nil
	case string:
		return jsonscan.AppendString(dst, x), nil
	case bool:
		return strconv.AppendBool(dst, x), nil
	case int:
		return strconv.AppendInt(dst, int64(x), 10), nil
	case int64:
		return strconv.AppendInt(dst, x, 10), nil
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return nil, fmt.Errorf("json: unsupported value: %v", x)
		}
		encoded, err := json.Marshal(x)
		if err != nil {
			return nil, err
		}
		return append(dst, encoded...), nil
	case BlobBase64JSON:
		if x.blob == nil {
			return append(dst, "null"...), nil
		}
		if raw := x.blob.RawBase64(); raw != nil {
			dst = slices.Grow(dst, len(raw)+2)
			dst = append(dst, '"')
			dst = append(dst, raw...)
			return append(dst, '"'), nil
		}
		data := x.blob.Bytes()
		n := base64.StdEncoding.EncodedLen(len(data))
		dst = slices.Grow(dst, n+2)
		dst = append(dst, '"')
		off := len(dst)
		dst = dst[:off+n]
		base64simd.Encode(dst[off:off+n], data)
		return append(dst, '"'), nil
	case []byte:
		if x == nil {
			return append(dst, "null"...), nil
		}
		n := base64.StdEncoding.EncodedLen(len(x))
		dst = slices.Grow(dst, n+2)
		dst = append(dst, '"')
		off := len(dst)
		dst = dst[:off+n]
		base64simd.Encode(dst[off:off+n], x)
		return append(dst, '"'), nil
	case []any:
		if x == nil {
			return append(dst, "null"...), nil
		}
		dst = append(dst, '[')
		for i, item := range x {
			if i > 0 {
				dst = append(dst, ',')
			}
			var err error
			dst, err = appendWAAJSONValue(dst, item)
			if err != nil {
				return nil, err
			}
		}
		return append(dst, ']'), nil
	default:
		encoded, err := json.Marshal(v)
		if err != nil {
			return nil, err
		}
		return append(dst, encoded...), nil
	}
}

type waaPartsBuilder struct {
	parts [][]byte
	cur   []byte
}

func (b *waaPartsBuilder) flush() {
	if len(b.cur) > 0 {
		b.parts = append(b.parts, b.cur)
		b.cur = nil
	}
}

func (b *waaPartsBuilder) appendValue(v any) error {
	switch x := v.(type) {
	case BlobBase64JSON:
		if x.blob == nil {
			b.cur = append(b.cur, "null"...)
			return nil
		}
		if raw := x.blob.RawBase64(); len(raw) >= 4096 {
			b.cur = append(b.cur, '"')
			b.flush()
			b.parts = append(b.parts, raw)
			b.cur = make([]byte, 0, 256)
			b.cur = append(b.cur, '"')
			return nil
		}
		var err error
		b.cur, err = appendWAAJSONValue(b.cur, x)
		return err
	case []any:
		if x == nil {
			b.cur = append(b.cur, "null"...)
			return nil
		}
		b.cur = append(b.cur, '[')
		for i, item := range x {
			if i > 0 {
				b.cur = append(b.cur, ',')
			}
			if err := b.appendValue(item); err != nil {
				return err
			}
		}
		b.cur = append(b.cur, ']')
		return nil
	default:
		var err error
		b.cur, err = appendWAAJSONValue(b.cur, v)
		return err
	}
}

// marshalWAAArrayParts 将 wire 编码为分段切片，>= 4 KiB 的已校验 Base64 附件直接零拷贝引用
// field（1-based）对应的 proof 占位 null 单独成段，并返回其段下标
func marshalWAAArrayParts(wire []any, field int) ([][]byte, int, error) {
	b := waaPartsBuilder{
		parts: make([][]byte, 0, 8),
		cur:   make([]byte, 0, 512),
	}
	b.cur = append(b.cur, '[')
	proofPart := -1
	for index, item := range wire {
		if index > 0 {
			b.cur = append(b.cur, ',')
		}
		if index == field-1 {
			b.flush()
			proofPart = len(b.parts)
			b.parts = append(b.parts, []byte("null"))
			b.cur = make([]byte, 0, 256)
			continue
		}
		if err := b.appendValue(item); err != nil {
			return nil, -1, err
		}
	}
	b.cur = append(b.cur, ']')
	b.flush()
	return b.parts, proofPart, nil
}

// hasLargeRawBase64 判断 contents 中是否包含可走零拷贝分段写出的大已校验 Base64 附件
func hasLargeRawBase64(contents []Content) bool {
	for _, content := range contents {
		for _, part := range content.Parts {
			if part.InlineData != nil && len(part.InlineData.RawBase64()) >= 4096 {
				return true
			}
		}
	}
	return false
}
