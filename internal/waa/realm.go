package waa

import (
	"bytes"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/xml"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"math"
	"strconv"
	"strings"

	"github.com/Mag1cFall/AIStudio2API/internal/imagecodec/libwebp"
	"github.com/Mag1cFall/AIStudio2API/internal/waa/mozjs"
	_ "golang.org/x/image/bmp"
)

// digestBytes 按 SubtleCrypto.digest 的算法名计算摘要，未匹配项默认走 SHA-256
func digestBytes(name string, data []byte) []byte {
	switch name {
	case "SHA-1":
		sum := sha1.Sum(data)
		return sum[:]
	case "SHA-384":
		sum := sha512.Sum384(data)
		return sum[:]
	case "SHA-512":
		sum := sha512.Sum512(data)
		return sum[:]
	default:
		sum := sha256.Sum256(data)
		return sum[:]
	}
}

func encodingName(label string) string {
	return mozjs.EncodingName(label)
}

func decodeText(name string, data []byte, fatal bool) (string, error) {
	return mozjs.DecodeText(name, data, fatal)
}

// decodedImage 描述浏览器解码一张图片后的状态与固有像素宽高
type decodedImage struct {
	OK     bool `json:"ok"`
	Width  int  `json:"width"`
	Height int  `json:"height"`
}

func decodeDataImage(raw string) decodedImage {
	data, mimeType, ok := parseDataURL(raw)
	if !ok {
		return decodedImage{}
	}
	return decodeImageBytes(data, mimeType, false)
}

// decodeBlobImage 按浏览器规则解码 blob: 图片字节，空 MIME 允许按内容嗅探
func decodeBlobImage(data []byte, mimeType string) decodedImage {
	return decodeImageBytes(data, mimeType, true)
}

// parseDataURL 按 WHATWG Fetch 规则解析 data: URL，返回解码后的字节与小写媒体类型
func parseDataURL(raw string) ([]byte, string, bool) {
	trimmed := strings.TrimSpace(raw)
	if len(trimmed) < 5 || !strings.EqualFold(trimmed[:5], "data:") {
		return nil, "", false
	}
	rest := trimmed[5:]
	if hash := strings.IndexByte(rest, '#'); hash >= 0 {
		rest = rest[:hash]
	}
	meta, payload, ok := strings.Cut(rest, ",")
	if !ok {
		return nil, "", false
	}
	parts := strings.Split(meta, ";")
	isBase64 := false
	if len(parts) > 0 && strings.EqualFold(strings.TrimSpace(parts[len(parts)-1]), "base64") {
		isBase64 = true
		parts = parts[:len(parts)-1]
	}
	mimeType := "text/plain"
	if len(parts) > 0 {
		if candidate := strings.ToLower(strings.TrimSpace(parts[0])); candidate != "" {
			mimeType = candidate
		}
	}
	decoded := percentDecodeBytes(payload)
	if !isBase64 {
		return decoded, mimeType, true
	}
	cleaned := make([]byte, 0, len(decoded))
	for _, b := range decoded {
		if b == ' ' || b == '\t' || b == '\r' || b == '\n' || b == '\f' {
			continue
		}
		cleaned = append(cleaned, b)
	}
	if len(cleaned)%4 == 1 {
		return nil, "", false
	}
	var out []byte
	var err error
	if len(cleaned)%4 == 0 && bytes.Contains(cleaned, []byte("=")) {
		out, err = base64.StdEncoding.DecodeString(string(cleaned))
	} else {
		trimmedPad := bytes.TrimRight(cleaned, "=")
		out, err = base64.RawStdEncoding.DecodeString(string(trimmedPad))
	}
	if err != nil {
		return nil, "", false
	}
	return out, mimeType, true
}

// percentDecodeBytes 把字符串中的 %XX 十六进制转义解码为原始字节，非法转义保持原样
func percentDecodeBytes(text string) []byte {
	out := make([]byte, 0, len(text))
	for i := 0; i < len(text); i++ {
		if text[i] == '%' && i+2 < len(text) {
			hi, ok1 := fromHex(text[i+1])
			lo, ok2 := fromHex(text[i+2])
			if ok1 && ok2 {
				out = append(out, hi<<4|lo)
				i += 2
				continue
			}
		}
		out = append(out, text[i])
	}
	return out
}

func fromHex(b byte) (byte, bool) {
	switch {
	case b >= '0' && b <= '9':
		return b - '0', true
	case b >= 'a' && b <= 'f':
		return b - 'a' + 10, true
	case b >= 'A' && b <= 'F':
		return b - 'A' + 10, true
	default:
		return 0, false
	}
}

// decodeImageBytes 解码位图（PNG/GIF/JPEG/WebP/BMP）与 SVG，返回有效性及固有像素宽高
// 不超过 256 KiB 的位图完整解码以识别损坏数据，超出时仅解头以控制内存开销
// allowSniff 为真时允许空 MIME 按内容嗅探位图与 SVG
// 依据见 aistudio/waa/waa.md「5. 提示词、事件与受保护请求 / /generate_204 与页面图片」
func decodeImageBytes(data []byte, mimeType string, allowSniff bool) decodedImage {
	if len(data) == 0 {
		return decodedImage{}
	}
	media := strings.ToLower(strings.TrimSpace(mimeType))
	if semi := strings.IndexByte(media, ';'); semi >= 0 {
		media = strings.TrimSpace(media[:semi])
	}
	if !allowSniff && !strings.HasPrefix(media, "image/") {
		return decodedImage{}
	}
	if media == "image/svg+xml" {
		return decodeSVGImage(data)
	}
	if libwebp.IsWebP(data) {
		if len(data) <= 256<<10 {
			if img, err := libwebp.DecodeBytes(data); err == nil {
				bounds := img.Bounds()
				if bounds.Dx() > 0 && bounds.Dy() > 0 {
					return decodedImage{OK: true, Width: bounds.Dx(), Height: bounds.Dy()}
				}
				return decodedImage{}
			}
		} else if cfg, err := libwebp.DecodeConfigBytes(data); err == nil && cfg.Width > 0 && cfg.Height > 0 {
			return decodedImage{OK: true, Width: cfg.Width, Height: cfg.Height}
		}
	} else if len(data) <= 256<<10 {
		if img, _, err := image.Decode(bytes.NewReader(data)); err == nil {
			bounds := img.Bounds()
			if bounds.Dx() > 0 && bounds.Dy() > 0 {
				return decodedImage{OK: true, Width: bounds.Dx(), Height: bounds.Dy()}
			}
			return decodedImage{}
		}
	} else if cfg, _, err := image.DecodeConfig(bytes.NewReader(data)); err == nil && cfg.Width > 0 && cfg.Height > 0 {
		return decodedImage{OK: true, Width: cfg.Width, Height: cfg.Height}
	}
	if allowSniff && media == "" {
		return decodeSVGImage(data)
	}
	return decodedImage{}
}

// decodeSVGImage 遍历完整 XML 校验格式良好且根元素为 svg，优先取 width/height，缺失时回退 viewBox
func decodeSVGImage(data []byte) decodedImage {
	decoder := xml.NewDecoder(bytes.NewReader(data))
	var rootFound bool
	var width, height int
	for {
		tok, err := decoder.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return decodedImage{}
		}
		start, ok := tok.(xml.StartElement)
		if !ok || rootFound {
			continue
		}
		if !strings.EqualFold(start.Name.Local, "svg") {
			return decodedImage{}
		}
		rootFound = true
		var wAttr, hAttr, viewBox string
		for _, attr := range start.Attr {
			switch strings.ToLower(attr.Name.Local) {
			case "width":
				wAttr = attr.Value
			case "height":
				hAttr = attr.Value
			case "viewbox":
				viewBox = attr.Value
			}
		}
		w, okW := parseSVGLength(wAttr)
		h, okH := parseSVGLength(hAttr)
		if okW && okH {
			width, height = w, h
		} else if vw, vh, okVB := parseSVGViewBox(viewBox); okVB {
			width, height = vw, vh
		}
	}
	if !rootFound {
		return decodedImage{}
	}
	return decodedImage{OK: true, Width: width, Height: height}
}

func parseSVGLength(raw string) (int, bool) {
	text := strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(raw), "px"))
	if text == "" || strings.HasSuffix(text, "%") {
		return 0, false
	}
	value, err := strconv.ParseFloat(text, 64)
	if err != nil || math.IsNaN(value) || math.IsInf(value, 0) || value <= 0 {
		return 0, false
	}
	return int(math.Round(value)), true
}

func parseSVGViewBox(raw string) (int, int, bool) {
	fields := strings.FieldsFunc(raw, func(r rune) bool { return r == ' ' || r == ',' || r == '\t' || r == '\n' || r == '\r' })
	if len(fields) != 4 {
		return 0, 0, false
	}
	w, errW := strconv.ParseFloat(fields[2], 64)
	h, errH := strconv.ParseFloat(fields[3], 64)
	if errW != nil || errH != nil || w <= 0 || h <= 0 {
		return 0, 0, false
	}
	return int(math.Round(w)), int(math.Round(h)), true
}
