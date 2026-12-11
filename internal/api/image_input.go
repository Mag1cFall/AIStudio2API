package api

import (
	"bytes"
	"encoding/binary"
	"errors"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"log/slog"
	"path"
	"strconv"
	"strings"

	"github.com/Mag1cFall/AIStudio2API/internal/imagecodec"
	"github.com/Mag1cFall/jxl"
	gav1davif "github.com/gen2brain/gav1d/avif"
	jpeg2000 "github.com/mrjoshuak/go-jpeg2000"
	xbmp "golang.org/x/image/bmp"
	"golang.org/x/image/tiff"
)

// maxDecodedImagePixels 限制本地解码器分配的最大像素数，避免超大尺寸图片耗尽内存
const maxDecodedImagePixels = 100_000_000

func validImageDimensions(w, h int) bool {
	return w > 0 && h > 0 && int64(w)*int64(h) <= maxDecodedImagePixels
}

// imageExtensionTypes 为浏览器或操作系统未提供 MIME 时按扩展名识别的图片类型
var imageExtensionTypes = map[string]string{
	".apng": "image/png",
	".arw":  "image/x-sony-arw",
	".avif": "image/avif",
	".bmp":  "image/bmp",
	".cr2":  "image/x-canon-cr2",
	".cr3":  "image/x-canon-cr3",
	".dng":  "image/x-adobe-dng",
	".gif":  "image/gif",
	".heic": "image/heic",
	".heif": "image/heif",
	".ico":  "image/x-icon",
	".jp2":  "image/jp2",
	".j2k":  "image/jp2",
	".jpeg": "image/jpeg",
	".jpg":  "image/jpeg",
	".jxl":  "image/jxl",
	".mpo":  "image/jpeg",
	".nef":  "image/x-nikon-nef",
	".orf":  "image/x-olympus-orf",
	".pbm":  "image/x-portable-pixmap",
	".pef":  "image/x-pentax-pef",
	".pgm":  "image/x-portable-pixmap",
	".png":  "image/png",
	".pnm":  "image/x-portable-pixmap",
	".ppm":  "image/x-portable-pixmap",
	".psb":  "image/vnd.adobe.photoshop",
	".psd":  "image/vnd.adobe.photoshop",
	".raf":  "image/x-fuji-raf",
	".rw2":  "image/x-panasonic-rw2",
	".srw":  "image/x-samsung-srw",
	".svg":  "image/svg+xml",
	".tga":  "image/x-tga",
	".tif":  "image/tiff",
	".tiff": "image/tiff",
	".webp": "image/webp",
}

// canonicalImageMIME 规范化图片 MIME 别名与大小写（含 application/photoshop），其余类型原样返回
func canonicalImageMIME(mimeType string) string {
	lower := strings.ToLower(strings.TrimSpace(mimeType))
	switch lower {
	case "image/jpg", "image/pjpeg":
		return "image/jpeg"
	case "image/x-png":
		return "image/png"
	case "image/x-ms-bmp", "image/x-bmp", "image/ms-bmp":
		return "image/bmp"
	case "image/tif", "image/x-tiff":
		return "image/tiff"
	case "image/vnd.microsoft.icon", "image/ico":
		return "image/x-icon"
	case "image/tga", "image/targa", "image/x-targa":
		return "image/x-tga"
	case "image/x-portable-bitmap", "image/x-portable-graymap", "image/x-portable-anymap":
		return "image/x-portable-pixmap"
	case "image/heic-sequence":
		return "image/heic"
	case "image/heif-sequence":
		return "image/heif"
	case "image/avif-sequence":
		return "image/avif"
	case "image/dng":
		return "image/x-adobe-dng"
	case "image/x-photoshop", "application/photoshop":
		return "image/vnd.adobe.photoshop"
	}
	if strings.HasPrefix(lower, "image/") {
		return lower
	}
	return mimeType
}

// detectBinaryImageMIME 根据文件头魔数识别二进制图片格式，识别到明确魔数时返回规范 MIME，否则返回空字符串
func detectBinaryImageMIME(prefix []byte, declared, name string) string {
	if len(prefix) < 4 {
		return ""
	}
	ext := strings.ToLower(path.Ext(name))
	normDeclared := canonicalImageMIME(declared)
	switch {
	case len(prefix) >= 8 && bytes.Equal(prefix[:8], []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}):
		return "image/png"
	case prefix[0] == 0xff && prefix[1] == 0xd8 && prefix[2] == 0xff:
		return "image/jpeg"
	case len(prefix) >= 6 && (bytes.HasPrefix(prefix, []byte("GIF87a")) || bytes.HasPrefix(prefix, []byte("GIF89a"))):
		return "image/gif"
	case len(prefix) >= 12 && bytes.Equal(prefix[:4], []byte("RIFF")) && bytes.Equal(prefix[8:12], []byte("WEBP")):
		return "image/webp"
	case len(prefix) >= 18 && prefix[0] == 'B' && prefix[1] == 'M' && validBMPHeaderSize(binary.LittleEndian.Uint32(prefix[14:18])):
		return "image/bmp"
	case bytes.HasPrefix(prefix, []byte("FUJIFILMCCD-RAW")):
		return "image/x-fuji-raf"
	case prefix[0] == 'I' && prefix[1] == 'I' && prefix[2] == 'U' && prefix[3] == 0x00:
		return "image/x-panasonic-rw2"
	case prefix[0] == 'I' && prefix[1] == 'I' && prefix[2] == 'R' && (prefix[3] == 'O' || prefix[3] == 'S'):
		return "image/x-olympus-orf"
	case (prefix[0] == 'I' && prefix[1] == 'I' && prefix[2] == 0x2a && prefix[3] == 0x00) ||
		(prefix[0] == 'M' && prefix[1] == 'M' && prefix[2] == 0x00 && prefix[3] == 0x2a):
		if len(prefix) >= 12 && prefix[0] == 'I' && bytes.Equal(prefix[8:12], []byte{'C', 'R', 0x02, 0x00}) {
			return "image/x-canon-cr2"
		}
		if isCameraRawMIME(normDeclared) {
			return normDeclared
		}
		if rawMIME := imageExtensionTypes[ext]; isCameraRawMIME(rawMIME) {
			return rawMIME
		}
		if hasTIFFTag(prefix, 0xC612) {
			return "image/x-adobe-dng"
		}
		return "image/tiff"
	case len(prefix) >= 6 && prefix[0] == 0x00 && prefix[1] == 0x00 && prefix[2] == 0x01 && prefix[3] == 0x00 &&
		binary.LittleEndian.Uint16(prefix[4:6]) >= 1:
		return "image/x-icon"
	case len(prefix) >= 6 && bytes.Equal(prefix[:4], []byte("8BPS")) && prefix[4] == 0x00 && (prefix[5] == 0x01 || prefix[5] == 0x02):
		return "image/vnd.adobe.photoshop"
	case len(prefix) >= 12 && bytes.Equal(prefix[:12], []byte{0x00, 0x00, 0x00, 0x0c, 'J', 'X', 'L', ' ', '\r', '\n', 0x87, '\n'}):
		return "image/jxl"
	case prefix[0] == 0xff && prefix[1] == 0x0a && (normDeclared == "image/jxl" || ext == ".jxl"):
		return "image/jxl"
	case len(prefix) >= 12 && bytes.Equal(prefix[:12], []byte{0x00, 0x00, 0x00, 0x0c, 'j', 'P', ' ', ' ', '\r', '\n', 0x87, '\n'}):
		return "image/jp2"
	case prefix[0] == 0xff && prefix[1] == 0x4f && prefix[2] == 0xff && prefix[3] == 0x51:
		return "image/jp2"
	case len(prefix) >= 12 && bytes.Equal(prefix[4:8], []byte("ftyp")):
		return detectISOBMFFImageMIME(prefix, normDeclared)
	case isPNMPrefix(prefix, normDeclared == "image/x-portable-pixmap" || ext == ".pbm" || ext == ".pgm" || ext == ".ppm" || ext == ".pnm"):
		return "image/x-portable-pixmap"
	}
	return ""
}

// validBMPHeaderSize 判断 BMP 信息头字节数是否为标准 DIB 头部大小
func validBMPHeaderSize(size uint32) bool {
	switch size {
	case 12, 40, 52, 56, 64, 108, 124:
		return true
	}
	return false
}

// hasTIFFTag 在 prefix 范围内检查 TIFF 首个 IFD 是否包含指定标签（如 DNGVersion 0xC612）
func hasTIFFTag(prefix []byte, target uint16) bool {
	if len(prefix) < 8 {
		return false
	}
	var order binary.ByteOrder = binary.LittleEndian
	if prefix[0] == 'M' {
		order = binary.BigEndian
	}
	offset := int(order.Uint32(prefix[4:8]))
	if offset < 8 || offset+2 > len(prefix) {
		return false
	}
	count := int(order.Uint16(prefix[offset : offset+2]))
	for i := 0; i < count; i++ {
		entry := offset + 2 + i*12
		if entry+2 > len(prefix) {
			break
		}
		if order.Uint16(prefix[entry:entry+2]) == target {
			return true
		}
	}
	return false
}

// detectISOBMFFImageMIME 从 ISO BMFF ftyp 盒的主品牌与兼容品牌列表识别 AVIF、HEIC、HEIF 与 Canon CR3
func detectISOBMFFImageMIME(prefix []byte, normDeclared string) string {
	boxSize := int(binary.BigEndian.Uint32(prefix[:4]))
	if boxSize < 12 || boxSize > len(prefix) {
		boxSize = len(prefix)
	}
	checkBrand := func(brand []byte) string {
		switch string(brand) {
		case "avif", "avis":
			return "image/avif"
		case "crx ":
			return "image/x-canon-cr3"
		case "heic", "heix", "hevc", "hevx":
			return "image/heic"
		case "mif1", "msf1", "heif", "heis", "hevm", "hevs":
			if normDeclared == "image/heic" {
				return "image/heic"
			}
			return "image/heif"
		}
		return ""
	}
	if found := checkBrand(prefix[8:12]); found != "" {
		// mif1 常把具体品牌放在兼容品牌列表（如 avif/heic），优先检查兼容品牌
		if found == "image/heif" {
			for offset := 16; offset+4 <= boxSize; offset += 4 {
				if compat := checkBrand(prefix[offset : offset+4]); compat == "image/avif" || compat == "image/heic" {
					return compat
				}
			}
		}
		return found
	}
	for offset := 16; offset+4 <= boxSize; offset += 4 {
		if found := checkBrand(prefix[offset : offset+4]); found != "" {
			return found
		}
	}
	return ""
}

// isPNMPrefix 判断数据头是否为合法 PNM（P4-P6 二进制或显式声明时的 P1-P3 文本）
func isPNMPrefix(prefix []byte, allowASCII bool) bool {
	if len(prefix) < 7 || prefix[0] != 'P' {
		return false
	}
	kind := prefix[1]
	if kind < '4' || kind > '6' {
		if !allowASCII || kind < '1' || kind > '3' {
			return false
		}
	}
	if !isPNMSpace(prefix[2]) {
		return false
	}
	_, _, _, _, _, ok := parsePNMHeader(prefix)
	return ok
}

// needsImageTranscode 判断图片是否需在本地转码或提取预览（PNG/JPEG/WebP/HEIC/HEIF 返回 false）
func needsImageTranscode(mimeType string, sample []byte) bool {
	norm := canonicalImageMIME(mimeType)
	if isCameraRawMIME(norm) {
		return true
	}
	switch norm {
	case "image/gif", "image/bmp", "image/tiff", "image/x-icon", "image/x-tga", "image/x-portable-pixmap",
		"image/avif", "image/jxl", "image/jp2", "image/vnd.adobe.photoshop":
		return true
	}
	detected := detectBinaryImageMIME(sample, mimeType, "")
	if isCameraRawMIME(detected) {
		return true
	}
	switch detected {
	case "image/gif", "image/bmp", "image/tiff", "image/x-icon", "image/x-portable-pixmap",
		"image/avif", "image/jxl", "image/jp2", "image/vnd.adobe.photoshop":
		return true
	}
	return false
}

// transcodeExtraImage 将扩展图片格式转为 PNG，或提取相机 RAW 的内嵌 JPEG 预览
// 第三方解码器失败或触发 panic 时捕获并返回 false，由调用方按原样处理
func transcodeExtraImage(mimeType string, data []byte) (outMIME string, outBytes []byte, ok bool) {
	defer func() {
		if r := recover(); r != nil {
			slog.Warn("本地图片解码发生异常，已跳过转码", "mime", mimeType, "panic", r)
			outMIME, outBytes, ok = "", nil, false
		}
	}()
	norm := canonicalImageMIME(mimeType)
	if detected := detectBinaryImageMIME(data, norm, ""); detected != "" {
		norm = detected
	} else if bytes.HasSuffix(data, []byte("TRUEVISION-XFILE.\x00")) {
		norm = "image/x-tga"
	}
	if isCameraRawMIME(norm) {
		if preview, extracted := extractRAWPreview(data); extracted {
			return "image/jpeg", preview, true
		}
		// 无内嵌 JPEG 的线性 DNG 回退尝试按 TIFF 解码
		if img, err := decodeBoundedTIFF(data); err == nil && img != nil {
			if pngBytes, encoded := encodeNormalizedPNG(img); encoded {
				return "image/png", pngBytes, true
			}
		}
		return "", nil, false
	}
	var (
		img image.Image
		err error
	)
	switch norm {
	case "image/bmp":
		img, err = decodeBoundedBMP(data)
	case "image/tiff":
		if isTIFFRawContainer(data) {
			if preview, extracted := extractRAWPreview(data); extracted {
				return "image/jpeg", preview, true
			}
		}
		img, err = decodeBoundedTIFF(data)
	case "image/x-icon":
		if rawPNG, extracted := extractICOPNG(data); extracted {
			return "image/png", rawPNG, true
		}
		img, err = decodeICOImage(data)
	case "image/x-tga":
		img, err = decodeTGA(data)
	case "image/x-portable-pixmap":
		img, err = decodePNM(data)
	case "image/vnd.adobe.photoshop":
		img, err = decodePSD(data)
	case "image/avif":
		img, err = decodeBoundedAVIF(data)
	case "image/jxl":
		img, err = decodeBoundedJXL(data)
	case "image/jp2":
		img, err = decodeBoundedJP2(data)
	default:
		return "", nil, false
	}
	if err != nil || img == nil {
		return "", nil, false
	}
	pngBytes, encoded := encodeNormalizedPNG(img)
	if !encoded {
		return "", nil, false
	}
	return "image/png", pngBytes, true
}

func decodeBoundedBMP(data []byte) (image.Image, error) {
	cfg, err := xbmp.DecodeConfig(bytes.NewReader(data))
	if err != nil || !validImageDimensions(cfg.Width, cfg.Height) {
		return nil, errors.New("invalid bmp dimensions")
	}
	if len(data) >= 34 && binary.LittleEndian.Uint32(data[14:18]) >= 40 && binary.LittleEndian.Uint32(data[30:34]) == 0 {
		pixelOff := int64(binary.LittleEndian.Uint32(data[10:14]))
		bpp := int64(binary.LittleEndian.Uint16(data[28:30]))
		rowBytes := ((int64(cfg.Width)*bpp + 31) / 32) * 4
		if bpp > 0 && pixelOff+rowBytes*int64(cfg.Height) > int64(len(data)) {
			return nil, errors.New("bmp pixel data truncated")
		}
	}
	return xbmp.Decode(bytes.NewReader(data))
}

func decodeBoundedTIFF(data []byte) (image.Image, error) {
	cfg, err := tiff.DecodeConfig(bytes.NewReader(data))
	if err != nil || !validImageDimensions(cfg.Width, cfg.Height) {
		return nil, errors.New("invalid tiff dimensions")
	}
	return tiff.Decode(bytes.NewReader(data))
}

func decodeBoundedAVIF(data []byte) (image.Image, error) {
	cfg, err := gav1davif.DecodeConfig(bytes.NewReader(data))
	if err != nil || !validImageDimensions(cfg.Width, cfg.Height) {
		return nil, errors.New("invalid avif dimensions")
	}
	return gav1davif.Decode(bytes.NewReader(data), gav1davif.Options{
		AutoRotate:     true,
		FrameSizeLimit: maxDecodedImagePixels,
	})
}

func decodeBoundedJXL(data []byte) (image.Image, error) {
	cfg, err := jxl.DecodeConfig(bytes.NewReader(data))
	if err != nil || !validImageDimensions(cfg.Width, cfg.Height) {
		return nil, errors.New("invalid jxl dimensions")
	}
	return jxl.Decode(bytes.NewReader(data), jxl.Options{
		FrameSizeLimit: maxDecodedImagePixels,
	})
}

func decodeBoundedJP2(data []byte) (image.Image, error) {
	meta, err := jpeg2000.DecodeMetadata(bytes.NewReader(data))
	if err != nil || !validImageDimensions(meta.Width, meta.Height) {
		return nil, errors.New("invalid jp2 dimensions")
	}
	return jpeg2000.Decode(bytes.NewReader(data))
}

func encodeNormalizedPNG(img image.Image) ([]byte, bool) {
	var buf bytes.Buffer
	if err := imagecodec.EncodePNG(&buf, img); err != nil {
		return nil, false
	}
	return buf.Bytes(), true
}

// decodeAnyImage 解码标准格式及本地支持的全部扩展图片格式，用于编辑遮罩等需要读取像素的路径
func decodeAnyImage(data []byte) (img image.Image, err error) {
	defer func() {
		if r := recover(); r != nil {
			slog.Warn("本地遮罩图片解码发生异常", "panic", r)
			img, err = nil, errors.New("image decode panic")
		}
	}()
	if decoded, decErr := decodeImage(data); decErr == nil {
		return decoded, nil
	}
	detected := detectBinaryImageMIME(data, "", "")
	if isCameraRawMIME(detected) {
		if preview, ok := extractRAWPreview(data); ok {
			return decodeImage(preview)
		}
	}
	switch detected {
	case "image/bmp":
		return decodeBoundedBMP(data)
	case "image/tiff":
		return decodeBoundedTIFF(data)
	case "image/x-icon":
		return decodeICOImage(data)
	case "image/vnd.adobe.photoshop":
		return decodePSD(data)
	case "image/avif":
		return decodeBoundedAVIF(data)
	case "image/jxl":
		return decodeBoundedJXL(data)
	case "image/jp2":
		return decodeBoundedJP2(data)
	}
	if decoded, decErr := decodeTGA(data); decErr == nil {
		return decoded, nil
	}
	if decoded, decErr := decodePNM(data); decErr == nil {
		return decoded, nil
	}
	return nil, errors.New("unsupported image format")
}

type icoEntry struct {
	width, height int
	payload       []byte
}

// selectLargestICOEntry 解析 ICO 目录并返回像素面积最大的图标条目
func selectLargestICOEntry(data []byte) (icoEntry, error) {
	if len(data) < 6 || binary.LittleEndian.Uint16(data[0:2]) != 0 || binary.LittleEndian.Uint16(data[2:4]) != 1 {
		return icoEntry{}, errors.New("invalid ico header")
	}
	count := int(binary.LittleEndian.Uint16(data[4:6]))
	if count == 0 || 6+count*16 > len(data) {
		return icoEntry{}, errors.New("invalid ico directory")
	}
	var best icoEntry
	bestArea := -1
	for i := 0; i < count; i++ {
		off := 6 + i*16
		w := int(data[off])
		if w == 0 {
			w = 256
		}
		h := int(data[off+1])
		if h == 0 {
			h = 256
		}
		size := int(binary.LittleEndian.Uint32(data[off+8 : off+12]))
		imgOff := int(binary.LittleEndian.Uint32(data[off+12 : off+16]))
		if size <= 0 || imgOff < 6+count*16 || imgOff+size > len(data) {
			continue
		}
		if w*h > bestArea {
			bestArea = w * h
			best = icoEntry{width: w, height: h, payload: data[imgOff : imgOff+size]}
		}
	}
	if bestArea < 0 {
		return icoEntry{}, errors.New("no valid ico entry")
	}
	return best, nil
}

// extractICOPNG 在 ICO 最大条目直接嵌入 PNG 时返回原 PNG 字节
func extractICOPNG(data []byte) ([]byte, bool) {
	entry, err := selectLargestICOEntry(data)
	if err != nil || len(entry.payload) < 8 {
		return nil, false
	}
	if bytes.Equal(entry.payload[:8], []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}) {
		return entry.payload, true
	}
	return nil, false
}

// decodeICOImage 解码 ICO 最大条目（内嵌 PNG 或 BMP DIB 加 1 位 AND 透明掩码）
// ICO 的 DIB 头高度为 XOR 图与 AND 掩码之和（2 倍实高），拼装 14 字节 BMP 文件头时须折半
func decodeICOImage(data []byte) (image.Image, error) {
	entry, err := selectLargestICOEntry(data)
	if err != nil {
		return nil, err
	}
	if len(entry.payload) >= 8 && bytes.Equal(entry.payload[:8], []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}) {
		return png.Decode(bytes.NewReader(entry.payload))
	}
	dib := entry.payload
	if len(dib) < 40 {
		return nil, errors.New("invalid ico dib")
	}
	headerSize := int(binary.LittleEndian.Uint32(dib[0:4]))
	if headerSize < 40 || headerSize > len(dib) {
		return nil, errors.New("unsupported ico dib header")
	}
	width := int(int32(binary.LittleEndian.Uint32(dib[4:8])))
	rawHeight := int(int32(binary.LittleEndian.Uint32(dib[8:12])))
	height := rawHeight / 2
	if height < 0 {
		height = -height
	}
	if !validImageDimensions(width, height) {
		return nil, errors.New("invalid ico dimensions")
	}
	bpp := int(binary.LittleEndian.Uint16(dib[14:16]))
	if bpp != 1 && bpp != 4 && bpp != 8 && bpp != 24 && bpp != 32 {
		return nil, errors.New("unsupported ico bpp")
	}
	colorsUsed := int(binary.LittleEndian.Uint32(dib[32:36]))
	if colorsUsed == 0 && bpp <= 8 {
		colorsUsed = 1 << bpp
	}
	xorStart := int64(headerSize) + int64(colorsUsed)*4
	xorRow := ((int64(width)*int64(bpp) + 31) / 32) * 4
	compression := binary.LittleEndian.Uint32(dib[16:20])
	if (compression == 0 || compression == 3) && (xorStart < int64(headerSize) || xorStart+xorRow*int64(height) > int64(len(dib))) {
		return nil, errors.New("ico dib pixel data truncated")
	}
	pixelOffset := 14 + int(xorStart)
	bmpBuf := make([]byte, 14+len(dib))
	bmpBuf[0], bmpBuf[1] = 'B', 'M'
	binary.LittleEndian.PutUint32(bmpBuf[2:6], uint32(len(bmpBuf)))
	binary.LittleEndian.PutUint32(bmpBuf[10:14], uint32(pixelOffset))
	copy(bmpBuf[14:], dib)
	binary.LittleEndian.PutUint32(bmpBuf[14+8:14+12], uint32(int32(rawHeight/2)))
	decoded, err := xbmp.Decode(bytes.NewReader(bmpBuf))
	if err != nil {
		return nil, err
	}
	andOffset := int(xorStart + xorRow*int64(height))
	andRow := ((width + 31) / 32) * 4
	applyANDMask := func(out *image.NRGBA) {
		if andOffset+andRow*height > len(dib) {
			return
		}
		for y := 0; y < height; y++ {
			srcY := height - 1 - y
			if rawHeight < 0 {
				srcY = y
			}
			maskRow := dib[andOffset+srcY*andRow:]
			for x := 0; x < width; x++ {
				if (maskRow[x/8] & (0x80 >> uint(x%8))) != 0 {
					out.SetNRGBA(x, y, color.NRGBA{})
				}
			}
		}
	}
	if bpp == 32 && (compression == 0 || compression == 3) {
		// x/image/bmp 对 40 字节头的 32 位 DIB 强制写入 0xFF Alpha，这里从原始 BGRA 像素拷回真实 Alpha，全为 0 时回退使用 AND 掩码
		out := image.NewNRGBA(image.Rect(0, 0, width, height))
		draw.Draw(out, out.Bounds(), decoded, decoded.Bounds().Min, draw.Src)
		hasAlpha := false
		for y := 0; y < height; y++ {
			srcY := height - 1 - y
			if rawHeight < 0 {
				srcY = y
			}
			row := dib[int(xorStart)+srcY*int(xorRow):]
			dst := out.Pix[y*out.Stride:]
			for x := 0; x < width; x++ {
				a := row[x*4+3]
				if a != 0 {
					hasAlpha = true
				}
				dst[x*4+3] = a
			}
		}
		if !hasAlpha {
			for i := 3; i < len(out.Pix); i += 4 {
				out.Pix[i] = 0xff
			}
			applyANDMask(out)
		}
		return out, nil
	}
	if andOffset+andRow*height > len(dib) {
		return decoded, nil
	}
	out := image.NewNRGBA(image.Rect(0, 0, width, height))
	draw.Draw(out, out.Bounds(), decoded, decoded.Bounds().Min, draw.Src)
	applyANDMask(out)
	return out, nil
}

// decodeTGA 解码无调色板的未压缩（type 2/3）与 RLE（type 10/11）8 位灰度及 16/24/32 位真彩 TGA
// 像素字节序为 BGR(A)，头第 17 字节 bit5 表示左上原点、低 4 位表示 Alpha 位数
func decodeTGA(data []byte) (image.Image, error) {
	if len(data) < 18 {
		return nil, errors.New("tga too short")
	}
	idLen := int(data[0])
	colorMapType := data[1]
	imageType := data[2]
	if colorMapType != 0 {
		return nil, errors.New("tga color map unsupported")
	}
	rle := imageType == 10 || imageType == 11
	gray := imageType == 3 || imageType == 11
	if imageType != 2 && imageType != 3 && imageType != 10 && imageType != 11 {
		return nil, errors.New("unsupported tga image type")
	}
	width := int(binary.LittleEndian.Uint16(data[12:14]))
	height := int(binary.LittleEndian.Uint16(data[14:16]))
	bpp := int(data[16])
	desc := data[17]
	if width <= 0 || height <= 0 || int64(width)*int64(height) > maxDecodedImagePixels {
		return nil, errors.New("invalid tga dimensions")
	}
	bytesPerPixel := bpp / 8
	if (gray && bpp != 8) || (!gray && bpp != 16 && bpp != 24 && bpp != 32) {
		return nil, errors.New("unsupported tga bpp")
	}
	pos := 18 + idLen
	if pos >= len(data) {
		return nil, errors.New("tga truncated")
	}
	pixels := int64(width) * int64(height)
	remaining := int64(len(data) - pos)
	var raw []byte
	if !rle {
		need := pixels * int64(bytesPerPixel)
		if remaining < need {
			return nil, errors.New("tga pixel data truncated")
		}
		raw = data[pos : pos+int(need)]
	} else {
		minRLE := ((pixels + 127) / 128) * int64(1+bytesPerPixel)
		if remaining < minRLE {
			return nil, errors.New("tga rle truncated")
		}
		raw = make([]byte, int(pixels)*bytesPerPixel)
		written := 0
		for written < int(pixels) {
			if pos >= len(data) {
				return nil, errors.New("tga rle truncated")
			}
			hdr := data[pos]
			pos++
			count := int(hdr&0x7f) + 1
			if written+count > int(pixels) {
				return nil, errors.New("tga rle overflow")
			}
			if hdr&0x80 != 0 {
				if pos+bytesPerPixel > len(data) {
					return nil, errors.New("tga rle packet truncated")
				}
				px := data[pos : pos+bytesPerPixel]
				pos += bytesPerPixel
				for i := 0; i < count; i++ {
					copy(raw[(written+i)*bytesPerPixel:], px)
				}
			} else {
				need := count * bytesPerPixel
				if pos+need > len(data) {
					return nil, errors.New("tga raw packet truncated")
				}
				copy(raw[written*bytesPerPixel:], data[pos:pos+need])
				pos += need
			}
			written += count
		}
	}
	topOrigin := desc&0x20 != 0
	hasAlphaBits := desc&0x0f != 0
	img := image.NewNRGBA(image.Rect(0, 0, width, height))
	for y := 0; y < height; y++ {
		dstY := y
		if !topOrigin {
			dstY = height - 1 - y
		}
		for x := 0; x < width; x++ {
			off := (y*width + x) * bytesPerPixel
			var c color.NRGBA
			switch bpp {
			case 8:
				v := raw[off]
				c = color.NRGBA{R: v, G: v, B: v, A: 0xff}
			case 16:
				v := binary.LittleEndian.Uint16(raw[off : off+2])
				c = color.NRGBA{
					R: uint8(((v >> 10) & 0x1f) * 255 / 31),
					G: uint8(((v >> 5) & 0x1f) * 255 / 31),
					B: uint8((v & 0x1f) * 255 / 31),
					A: 0xff,
				}
			case 24:
				c = color.NRGBA{R: raw[off+2], G: raw[off+1], B: raw[off], A: 0xff}
			case 32:
				alpha := raw[off+3]
				if !hasAlphaBits {
					alpha = 0xff
				}
				c = color.NRGBA{R: raw[off+2], G: raw[off+1], B: raw[off], A: alpha}
			}
			img.SetNRGBA(x, dstY, c)
		}
	}
	return img, nil
}

func isPNMSpace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\r' || b == '\n'
}

// parsePNMHeader 解析 P1-P6 头部，返回类型字节、宽、高、最大灰度与像素起始偏移
func parsePNMHeader(data []byte) (kind byte, width, height, maxVal, pos int, ok bool) {
	if len(data) < 5 || data[0] != 'P' || data[1] < '1' || data[1] > '6' {
		return 0, 0, 0, 0, 0, false
	}
	kind = data[1]
	pos = 2
	nextToken := func() (string, bool) {
		for pos < len(data) {
			if data[pos] == '#' {
				for pos < len(data) && data[pos] != '\n' {
					pos++
				}
			} else if isPNMSpace(data[pos]) {
				pos++
			} else {
				break
			}
		}
		start := pos
		for pos < len(data) && !isPNMSpace(data[pos]) && data[pos] != '#' {
			pos++
		}
		if pos == start {
			return "", false
		}
		return string(data[start:pos]), true
	}
	wStr, ok1 := nextToken()
	hStr, ok2 := nextToken()
	if !ok1 || !ok2 {
		return 0, 0, 0, 0, 0, false
	}
	w, err1 := strconv.Atoi(wStr)
	h, err2 := strconv.Atoi(hStr)
	if err1 != nil || err2 != nil || w <= 0 || h <= 0 || int64(w)*int64(h) > maxDecodedImagePixels {
		return 0, 0, 0, 0, 0, false
	}
	maxVal = 1
	if kind != '1' && kind != '4' {
		mStr, ok3 := nextToken()
		if !ok3 {
			return 0, 0, 0, 0, 0, false
		}
		mv, err3 := strconv.Atoi(mStr)
		if err3 != nil || mv <= 0 || mv > 65535 {
			return 0, 0, 0, 0, 0, false
		}
		maxVal = mv
	}
	if pos >= len(data) || !isPNMSpace(data[pos]) {
		return 0, 0, 0, 0, 0, false
	}
	// 二进制 P4-P6 头部后恰有一个空白分隔字节
	pos++
	return kind, w, h, maxVal, pos, true
}

// decodePNM 解码 PBM/PGM/PPM（P1-P6）图片
func decodePNM(data []byte) (image.Image, error) {
	kind, width, height, maxVal, pos, ok := parsePNMHeader(data)
	if !ok {
		return nil, errors.New("invalid pnm header")
	}
	pixels := int64(width) * int64(height)
	remaining := int64(len(data) - pos)
	step := 1
	if maxVal > 255 {
		step = 2
	}
	switch kind {
	case '1':
		if remaining < pixels {
			return nil, errors.New("p1 truncated")
		}
	case '2':
		if remaining < pixels*2-1 {
			return nil, errors.New("p2 truncated")
		}
	case '3':
		if remaining < pixels*6-1 {
			return nil, errors.New("p3 truncated")
		}
	case '4':
		if remaining < int64((width+7)/8)*int64(height) {
			return nil, errors.New("p4 truncated")
		}
	case '5':
		if remaining < pixels*int64(step) {
			return nil, errors.New("p5 truncated")
		}
	case '6':
		if remaining < pixels*3*int64(step) {
			return nil, errors.New("p6 truncated")
		}
	}
	img := image.NewRGBA(image.Rect(0, 0, width, height))
	scale := func(v int) uint8 {
		if maxVal == 255 {
			return uint8(v)
		}
		return uint8(v * 255 / maxVal)
	}
	readASCIIInt := func() (int, error) {
		for pos < len(data) {
			if data[pos] == '#' {
				for pos < len(data) && data[pos] != '\n' {
					pos++
				}
			} else if isPNMSpace(data[pos]) {
				pos++
			} else {
				break
			}
		}
		start := pos
		for pos < len(data) && !isPNMSpace(data[pos]) && data[pos] != '#' {
			pos++
		}
		if pos == start {
			return 0, errors.New("pnm truncated")
		}
		return strconv.Atoi(string(data[start:pos]))
	}
	switch kind {
	case '1':
		for y := 0; y < height; y++ {
			for x := 0; x < width; x++ {
				for pos < len(data) && isPNMSpace(data[pos]) {
					pos++
				}
				if pos >= len(data) {
					return nil, errors.New("p1 truncated")
				}
				v := uint8(255)
				if data[pos] == '1' {
					v = 0
				}
				pos++
				img.SetRGBA(x, y, color.RGBA{R: v, G: v, B: v, A: 0xff})
			}
		}
	case '2':
		for y := 0; y < height; y++ {
			for x := 0; x < width; x++ {
				v, err := readASCIIInt()
				if err != nil {
					return nil, err
				}
				g := scale(v)
				img.SetRGBA(x, y, color.RGBA{R: g, G: g, B: g, A: 0xff})
			}
		}
	case '3':
		for y := 0; y < height; y++ {
			for x := 0; x < width; x++ {
				r, err1 := readASCIIInt()
				g, err2 := readASCIIInt()
				b, err3 := readASCIIInt()
				if err1 != nil || err2 != nil || err3 != nil {
					return nil, errors.New("p3 truncated")
				}
				img.SetRGBA(x, y, color.RGBA{R: scale(r), G: scale(g), B: scale(b), A: 0xff})
			}
		}
	case '4':
		rowBytes := (width + 7) / 8
		for y := 0; y < height; y++ {
			row := data[pos+y*rowBytes:]
			for x := 0; x < width; x++ {
				v := uint8(255)
				if (row[x/8] & (0x80 >> uint(x%8))) != 0 {
					v = 0
				}
				img.SetRGBA(x, y, color.RGBA{R: v, G: v, B: v, A: 0xff})
			}
		}
	case '5':
		for y := 0; y < height; y++ {
			for x := 0; x < width; x++ {
				v := int(data[pos])
				if step == 2 {
					v = int(binary.BigEndian.Uint16(data[pos : pos+2]))
				}
				pos += step
				g := scale(v)
				img.SetRGBA(x, y, color.RGBA{R: g, G: g, B: g, A: 0xff})
			}
		}
	case '6':
		for y := 0; y < height; y++ {
			for x := 0; x < width; x++ {
				readCh := func() uint8 {
					v := int(data[pos])
					if step == 2 {
						v = int(binary.BigEndian.Uint16(data[pos : pos+2]))
					}
					pos += step
					return scale(v)
				}
				img.SetRGBA(x, y, color.RGBA{R: readCh(), G: readCh(), B: readCh(), A: 0xff})
			}
		}
	}
	return img, nil
}
