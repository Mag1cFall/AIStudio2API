package api

import (
	"bytes"
	"encoding/binary"
	"errors"
	"image"
	"image/jpeg"
)

// isCameraRawMIME 判断规范 MIME 是否属于相机原始格式
func isCameraRawMIME(mimeType string) bool {
	switch mimeType {
	case "image/x-adobe-dng", "image/x-canon-cr2", "image/x-canon-cr3",
		"image/x-nikon-nef", "image/x-sony-arw", "image/x-fuji-raf",
		"image/x-panasonic-rw2", "image/x-olympus-orf", "image/x-pentax-pef",
		"image/x-samsung-srw", "image/x-dcraw":
		return true
	}
	return false
}

// extractRAWPreview 从 DNG、CR2、CR3、NEF、ARW、RAF、RW2、ORF、PEF、SRW 中提取最大的标准 JPEG 预览图并保留方向信息
func extractRAWPreview(data []byte) ([]byte, bool) {
	if len(data) < 16 {
		return nil, false
	}
	// 1. Fujifilm RAF：固定头部偏移 84/88 给出内嵌 JPEG 的偏移与长度
	if bytes.HasPrefix(data, []byte("FUJIFILMCCD-RAW")) && len(data) >= 92 {
		off := int64(binary.BigEndian.Uint32(data[84:88]))
		ln := int64(binary.BigEndian.Uint32(data[88:92]))
		if off >= 92 && ln >= 4 && off+ln <= int64(len(data)) {
			cand := data[off : off+ln]
			if isStandardJPEG(cand) {
				return cand, true
			}
		}
		return nil, false
	}
	// 2. Canon CR3（ISO BMFF ftypcrx）：读取 uuid/PRVW 预览 JPEG 并从 moov/CMT1 补写 EXIF Orientation
	if len(data) >= 12 && bytes.Equal(data[4:8], []byte("ftyp")) && bytes.Equal(data[8:12], []byte("crx ")) {
		return extractCR3Preview(data)
	}
	// 3. TIFF 系列 RAW（DNG、CR2、NEF、ARW、RW2、ORF、PEF、SRW）
	return extractTIFFRAWPreview(data)
}

// extractCR3Preview 解析 Canon CR3 顶层 ISO BMFF 盒，提取预览 JPEG 与主图方向
// Canon 预览 uuid（eaf42b5e-1c98-4b88-b9fb-b7dc406e4d16）内 PRVW 盒偏移 +16 为 JPEG 长度、+20 起为正文
// moov 盒内的 CMT1 含主图 EXIF IFD0，用于补写预览图缺失的 Orientation
func extractCR3Preview(data []byte) ([]byte, bool) {
	var preview []byte
	var orientation uint16
	pos := int64(0)
	n := int64(len(data))
	for pos+8 <= n {
		size := int64(binary.BigEndian.Uint32(data[pos : pos+4]))
		kind := string(data[pos+4 : pos+8])
		hdr := int64(8)
		if size == 1 {
			if pos+16 > n {
				break
			}
			size = int64(binary.BigEndian.Uint64(data[pos+8 : pos+16]))
			hdr = 16
		} else if size == 0 {
			size = n - pos
		}
		if size < hdr || pos+size > n {
			break
		}
		body := data[pos+hdr : pos+size]
		switch kind {
		case "uuid":
			if len(body) > 24 && bytes.Equal(body[:16], []byte{0xea, 0xf4, 0x2b, 0x5e, 0x1c, 0x98, 0x4b, 0x88, 0xb9, 0xfb, 0xb7, 0xdc, 0x40, 0x6e, 0x4d, 0x16}) {
				if idx := bytes.Index(body, []byte("PRVW")); idx >= 4 && idx+20 <= len(body) {
					jlen := int(binary.BigEndian.Uint32(body[idx+16 : idx+20]))
					start := idx + 20
					if jlen >= 4 && start+jlen <= len(body) && isStandardJPEG(body[start:start+jlen]) {
						preview = body[start : start+jlen]
					}
				}
			}
		case "moov":
			if idx := bytes.Index(body, []byte("CMT1")); idx >= 4 && idx+12 <= len(body) {
				boxSize := int(binary.BigEndian.Uint32(body[idx-4 : idx]))
				if boxSize > 8 && idx-4+boxSize <= len(body) {
					if o := readTIFFOrientation(body[idx+4 : idx-4+boxSize]); o >= 1 && o <= 8 {
						orientation = o
					}
				}
			}
		}
		pos += size
	}
	if len(preview) == 0 {
		return nil, false
	}
	return ensureJPEGOrientation(preview, orientation), true
}

// isTIFFRawContainer 判断 TIFF 头字节流是否具备典型相机 RAW 特征（如 DNGVersion、CR2、RW2、ORF 或带 SubIFD 缩略图结构）
func isTIFFRawContainer(data []byte) bool {
	if len(data) < 12 {
		return false
	}
	if data[0] == 'I' && data[1] == 'I' && (data[2] == 'U' && data[3] == 0x00 || data[2] == 'R' && (data[3] == 'O' || data[3] == 'S')) {
		return true
	}
	if data[0] == 'I' && data[1] == 'I' && data[2] == 0x2a && data[3] == 0x00 && bytes.Equal(data[8:12], []byte{'C', 'R', 0x02, 0x00}) {
		return true
	}
	if hasTIFFTag(data[:min(len(data), 4096)], 0xC612) {
		return true
	}
	// NEF/ARW/PEF 等 TIFF RAW 的 IFD0 通常同时包含 SubIFD(0x014a) 与 NewSubfileType(0x00fe)
	return hasTIFFTag(data[:min(len(data), 4096)], 0x014a) && hasTIFFTag(data[:min(len(data), 4096)], 0x00fe)
}

// extractTIFFRAWPreview 遍历 TIFF/RW2/ORF 的全部 IFD 与 SubIFD，提取像素面积最大的合法标准 JPEG 预览图
func extractTIFFRAWPreview(data []byte) ([]byte, bool) {
	order, firstIFD, ok := parseTIFFHeader(data)
	if !ok {
		return nil, false
	}
	var (
		best        []byte
		bestPixels  int
		orientation uint16
	)
	visited := make(map[uint32]bool)
	queue := []uint32{firstIFD}
	consider := func(off, ln uint32) {
		if ln < 64 || int64(off)+int64(ln) > int64(len(data)) {
			return
		}
		cand := data[off : off+ln]
		if !bytes.HasPrefix(cand, []byte{0xff, 0xd8, 0xff}) {
			return
		}
		cfg, err := jpeg.DecodeConfig(bytes.NewReader(cand))
		if err != nil || !validImageDimensions(cfg.Width, cfg.Height) {
			return
		}
		pixels := cfg.Width * cfg.Height
		if pixels > bestPixels || (pixels == bestPixels && len(cand) > len(best)) {
			best = cand
			bestPixels = pixels
		}
	}

	for len(queue) > 0 && len(visited) < 64 {
		ifdOff := queue[0]
		queue = queue[1:]
		if ifdOff == 0 || visited[ifdOff] || int64(ifdOff)+2 > int64(len(data)) {
			continue
		}
		visited[ifdOff] = true
		count := int(order.Uint16(data[ifdOff : ifdOff+2]))
		if int64(ifdOff)+2+int64(count)*12 > int64(len(data)) {
			continue
		}
		var (
			compression      uint32
			jpegOff, jpegLen uint32
			stripOff         uint32
			stripLen         uint32
			stripCount       uint32
		)
		for i := 0; i < count; i++ {
			e := int(ifdOff) + 2 + i*12
			tag := order.Uint16(data[e : e+2])
			typ := order.Uint16(data[e+2 : e+4])
			cnt := order.Uint32(data[e+4 : e+8])
			valBytes := data[e+8 : e+12]
			val := tiffSingleUint32(order, typ, cnt, valBytes)
			switch tag {
			case 0x0103: // Compression
				compression = val
			case 0x0112: // Orientation
				if ifdOff == firstIFD && orientation == 0 && val >= 1 && val <= 8 {
					orientation = uint16(val)
				}
			case 0x0201: // JPEGInterchangeFormat
				jpegOff = val
			case 0x0202: // JPEGInterchangeFormatLength
				jpegLen = val
			case 0x0111: // StripOffsets
				if cnt == 1 {
					stripOff = val
					stripCount = 1
				}
			case 0x0117: // StripByteCounts
				if cnt == 1 {
					stripLen = val
				}
			case 0x002e: // Panasonic RW2 JpgFromRaw
				if cnt >= 64 {
					rawOff := order.Uint32(valBytes)
					consider(rawOff, cnt)
				}
			case 0x014a: // SubIFDs
				if cnt == 1 {
					queue = append(queue, val)
				} else if cnt > 1 && cnt <= 32 {
					arrOff := int64(order.Uint32(valBytes))
					if arrOff >= 8 && arrOff+int64(cnt)*4 <= int64(len(data)) {
						for j := uint32(0); j < cnt; j++ {
							queue = append(queue, order.Uint32(data[arrOff+int64(j)*4:arrOff+int64(j)*4+4]))
						}
					}
				}
			case 0x8769: // ExifIFD
				if val >= 8 {
					queue = append(queue, val)
				}
			}
		}
		if jpegOff > 0 && jpegLen > 0 {
			consider(jpegOff, jpegLen)
		}
		if stripCount == 1 && stripOff > 0 && stripLen > 0 && (compression == 6 || compression == 7 || (int64(stripOff)+3 <= int64(len(data)) && bytes.HasPrefix(data[stripOff:], []byte{0xff, 0xd8, 0xff}))) {
			consider(stripOff, stripLen)
		}
		nextPos := int64(ifdOff) + 2 + int64(count)*12
		if nextPos+4 <= int64(len(data)) {
			if next := order.Uint32(data[nextPos : nextPos+4]); next != 0 {
				queue = append(queue, next)
			}
		}
	}
	if len(best) == 0 {
		return nil, false
	}
	return ensureJPEGOrientation(best, orientation), true
}

// parseTIFFHeader 解析 TIFF 字节序与首个 IFD 偏移
// 接受标准 TIFF(42)、Panasonic RW2(85) 与 Olympus ORF(0x4f52/0x5352) 魔数
func parseTIFFHeader(data []byte) (binary.ByteOrder, uint32, bool) {
	if len(data) < 8 {
		return nil, 0, false
	}
	var order binary.ByteOrder
	switch {
	case data[0] == 'I' && data[1] == 'I':
		order = binary.LittleEndian
	case data[0] == 'M' && data[1] == 'M':
		order = binary.BigEndian
	default:
		return nil, 0, false
	}
	magic := order.Uint16(data[2:4])
	if magic != 42 && magic != 85 && magic != 0x4f52 && magic != 0x5352 {
		return nil, 0, false
	}
	return order, order.Uint32(data[4:8]), true
}

func tiffSingleUint32(order binary.ByteOrder, typ uint16, cnt uint32, valBytes []byte) uint32 {
	if cnt != 1 {
		return order.Uint32(valBytes)
	}
	switch typ {
	case 3: // SHORT
		return uint32(order.Uint16(valBytes[:2]))
	case 1: // BYTE
		return uint32(valBytes[0])
	default:
		return order.Uint32(valBytes)
	}
}

func readTIFFOrientation(data []byte) uint16 {
	order, firstIFD, ok := parseTIFFHeader(data)
	if !ok || int64(firstIFD)+2 > int64(len(data)) {
		return 0
	}
	count := int(order.Uint16(data[firstIFD : firstIFD+2]))
	if int64(firstIFD)+2+int64(count)*12 > int64(len(data)) {
		return 0
	}
	for i := 0; i < count; i++ {
		e := int(firstIFD) + 2 + i*12
		if order.Uint16(data[e:e+2]) == 0x0112 {
			return uint16(tiffSingleUint32(order, order.Uint16(data[e+2:e+4]), order.Uint32(data[e+4:e+8]), data[e+8:e+12]))
		}
	}
	return 0
}

func isStandardJPEG(data []byte) bool {
	if len(data) < 64 || !bytes.HasPrefix(data, []byte{0xff, 0xd8, 0xff}) {
		return false
	}
	cfg, err := jpeg.DecodeConfig(bytes.NewReader(data))
	return err == nil && validImageDimensions(cfg.Width, cfg.Height)
}

// ensureJPEGOrientation 当提取出的预览 JPEG 不含 EXIF Orientation 且原 RAW 方向不为 1 时，在 SOI 后插入最小 EXIF APP1 方向段
func ensureJPEGOrientation(jpg []byte, orientation uint16) []byte {
	if orientation <= 1 || orientation > 8 || len(jpg) < 4 {
		return jpg
	}
	// 检查前 64 KB 是否已有 Exif APP1 且含 Orientation 标签
	pos := 2
	limit := min(len(jpg), 65536)
	for pos+4 <= limit && jpg[pos] == 0xff {
		marker := jpg[pos+1]
		if marker == 0xda || marker == 0xd9 {
			break
		}
		segLen := int(binary.BigEndian.Uint16(jpg[pos+2 : pos+4]))
		if segLen < 2 || pos+2+segLen > len(jpg) {
			break
		}
		if marker == 0xe1 && segLen > 14 && bytes.Equal(jpg[pos+4:pos+10], []byte("Exif\x00\x00")) {
			if readTIFFOrientation(jpg[pos+10:pos+2+segLen]) >= 1 {
				return jpg
			}
		}
		pos += 2 + segLen
	}
	// 构造最小 34 字节 EXIF APP1（FF E1 + len(32) + "Exif\0\0" + MM 00 2A + IFD0 1 条 Orientation）
	var app1 [34]byte
	app1[0], app1[1] = 0xff, 0xe1
	binary.BigEndian.PutUint16(app1[2:4], 32)
	copy(app1[4:10], "Exif\x00\x00")
	copy(app1[10:14], []byte{'M', 'M', 0x00, 0x2a})
	binary.BigEndian.PutUint32(app1[14:18], 8)
	binary.BigEndian.PutUint16(app1[18:20], 1)
	binary.BigEndian.PutUint16(app1[20:22], 0x0112)
	binary.BigEndian.PutUint16(app1[22:24], 3) // SHORT
	binary.BigEndian.PutUint32(app1[24:28], 1)
	binary.BigEndian.PutUint16(app1[28:30], orientation)
	out := make([]byte, len(jpg)+len(app1))
	out[0], out[1] = jpg[0], jpg[1]
	copy(out[2:], app1[:])
	copy(out[2+len(app1):], jpg[2:])
	return out
}

// decodePSD 解码 PSD（v1）与 PSB（v2）已合并的 Image Data 段（Raw 或 PackBits RLE）
// 支持 8/16 位灰度、RGB 与 CMYK，16 位通道取高 8 位输出
// 仅当 Layer Info 或 Lr16/Lr32 图层数为负，或存在 Mtrn/Mt16/Mt32 块时，将首个额外通道视为合并图透明通道
// 图像资源 1057 标明 hasRealMergedData=0 时直接返回错误，不读取占位合并图
func decodePSD(data []byte) (image.Image, error) {
	if len(data) < 26 || !bytes.Equal(data[0:4], []byte("8BPS")) {
		return nil, errors.New("invalid psd signature")
	}
	version := binary.BigEndian.Uint16(data[4:6])
	if version != 1 && version != 2 {
		return nil, errors.New("unsupported psd version")
	}
	channels := int(binary.BigEndian.Uint16(data[12:14]))
	height := int(binary.BigEndian.Uint32(data[14:18]))
	width := int(binary.BigEndian.Uint32(data[18:22]))
	depth := int(binary.BigEndian.Uint16(data[22:24]))
	colorMode := int(binary.BigEndian.Uint16(data[24:26]))
	if !validImageDimensions(width, height) {
		return nil, errors.New("invalid psd dimensions")
	}
	if depth != 8 && depth != 16 {
		return nil, errors.New("unsupported psd bit depth")
	}
	var baseCh int
	switch colorMode {
	case 1: // 灰度
		baseCh = 1
	case 3: // RGB
		baseCh = 3
	case 4: // CMYK
		baseCh = 4
	default:
		return nil, errors.New("unsupported psd color mode")
	}
	if channels < baseCh {
		return nil, errors.New("psd channel count too small")
	}
	pos := int64(26)
	readSection32 := func() ([]byte, error) {
		if pos+4 > int64(len(data)) {
			return nil, errors.New("psd section truncated")
		}
		ln := int64(binary.BigEndian.Uint32(data[pos : pos+4]))
		start := pos + 4
		end := start + ln
		if end > int64(len(data)) {
			return nil, errors.New("psd section out of range")
		}
		pos = end
		return data[start:end], nil
	}
	// Color Mode Data
	if _, err := readSection32(); err != nil {
		return nil, err
	}
	// Image Resources：检查资源 1057（Version Info），未保存合并图像时拒绝解码
	resSection, err := readSection32()
	if err != nil {
		return nil, err
	}
	if !psdResourcesHasMergedData(resSection) {
		return nil, errors.New("psd has no real merged data")
	}

	// Layer and Mask Info（PSD v1 为 4 字节长度，PSB v2 为 8 字节长度）
	var layerSection []byte
	if version == 1 {
		layerSection, err = readSection32()
		if err != nil {
			return nil, err
		}
	} else {
		if pos+8 > int64(len(data)) {
			return nil, errors.New("psb layer section truncated")
		}
		ln := int64(binary.BigEndian.Uint64(data[pos : pos+8]))
		start := pos + 8
		end := start + ln
		if end > int64(len(data)) {
			return nil, errors.New("psb layer section out of range")
		}
		pos = end
		layerSection = data[start:end]
	}

	// 仅图层数为负或存在合并透明标记块（Mtrn/Mt16/Mt32）时首个额外通道才是合并图透明度，其余为选区或专色通道
	hasAlpha := channels > baseCh && psdHasMergedAlpha(version, layerSection)

	if pos+2 > int64(len(data)) {
		return nil, errors.New("psd image data truncated")
	}
	compression := binary.BigEndian.Uint16(data[pos : pos+2])
	pos += 2
	if compression != 0 && compression != 1 {
		return nil, errors.New("unsupported psd compression")
	}

	bpc := depth / 8
	rowBytes := width * bpc
	useCh := baseCh
	if hasAlpha {
		useCh = baseCh + 1
	}

	// PackBits 行字节数表（按全部通道 * 高度排列）；分配像素缓冲前先校验剩余字节足够
	var rleRowCounts []int
	if compression == 0 {
		if int64(len(data))-pos < int64(useCh)*int64(height)*int64(rowBytes) {
			return nil, errors.New("psd raw image data truncated")
		}
	} else {
		totalRows := int64(channels) * int64(height)
		entrySize := int64(2)
		if version == 2 {
			entrySize = 4
		}
		if totalRows*entrySize > int64(len(data))-pos {
			return nil, errors.New("psd rle count table truncated")
		}
		minRowRLE := ((rowBytes + 127) / 128) * 2
		rleRowCounts = make([]int, useCh*height)
		var totalCompressed int64
		for i := 0; i < useCh*height; i++ {
			off := pos + int64(i)*entrySize
			var clen int
			if version == 1 {
				clen = int(binary.BigEndian.Uint16(data[off : off+2]))
			} else {
				clen = int(binary.BigEndian.Uint32(data[off : off+4]))
			}
			if clen < minRowRLE {
				return nil, errors.New("psd rle row too short")
			}
			rleRowCounts[i] = clen
			totalCompressed += int64(clen)
		}
		pos += totalRows * entrySize
		if totalCompressed > int64(len(data))-pos {
			return nil, errors.New("psd rle image data truncated")
		}
	}

	// 单行复用缓冲，逐通道写入最终输出像素（100 MB 级大图不额外复制平面数据）
	rowBuf := make([]byte, rowBytes)
	readRow := func(ch, y int) ([]byte, error) {
		if compression == 0 {
			end := pos + int64(rowBytes)
			if end > int64(len(data)) {
				return nil, errors.New("psd raw image data truncated")
			}
			slice := data[pos:end]
			pos = end
			return slice, nil
		}
		clen := rleRowCounts[ch*height+y]
		end := pos + int64(clen)
		if clen < 0 || end > int64(len(data)) {
			return nil, errors.New("psd rle row truncated")
		}
		src := data[pos:end]
		pos = end
		if err := decodePackBitsRow(src, rowBuf); err != nil {
			return nil, err
		}
		return rowBuf, nil
	}

	rect := image.Rect(0, 0, width, height)
	if colorMode == 1 && !hasAlpha {
		gray := image.NewGray(rect)
		for y := 0; y < height; y++ {
			row, err := readRow(0, y)
			if err != nil {
				return nil, err
			}
			dst := gray.Pix[y*gray.Stride:]
			if bpc == 1 {
				copy(dst[:width], row)
			} else {
				for x := 0; x < width; x++ {
					dst[x] = row[x*2]
				}
			}
		}
		return gray, nil
	}

	out := image.NewNRGBA(rect)
	for i := 3; i < len(out.Pix); i += 4 {
		out.Pix[i] = 0xff
	}
	switch colorMode {
	case 1: // 灰度 + Alpha
		for y := 0; y < height; y++ {
			row, err := readRow(0, y)
			if err != nil {
				return nil, err
			}
			dst := out.Pix[y*out.Stride:]
			for x := 0; x < width; x++ {
				v := row[x*bpc]
				dst[x*4], dst[x*4+1], dst[x*4+2] = v, v, v
			}
		}
		for y := 0; y < height; y++ {
			row, err := readRow(1, y)
			if err != nil {
				return nil, err
			}
			dst := out.Pix[y*out.Stride:]
			for x := 0; x < width; x++ {
				dst[x*4+3] = row[x*bpc]
			}
		}
	case 3: // RGB（可选 Alpha）
		for ch := 0; ch < useCh; ch++ {
			for y := 0; y < height; y++ {
				row, err := readRow(ch, y)
				if err != nil {
					return nil, err
				}
				dst := out.Pix[y*out.Stride:]
				for x := 0; x < width; x++ {
					dst[x*4+ch] = row[x*bpc]
				}
			}
		}
	case 4: // CMYK（可选 Alpha）；Photoshop CMYK 通道为反相存储（255=0% 油墨，0=100% 油墨）
		for ch := 0; ch < 3; ch++ {
			for y := 0; y < height; y++ {
				row, err := readRow(ch, y)
				if err != nil {
					return nil, err
				}
				dst := out.Pix[y*out.Stride:]
				for x := 0; x < width; x++ {
					dst[x*4+ch] = row[x*bpc]
				}
			}
		}
		// 第 4 通道 K：就地将反相 CMY 与反相 K 合成 RGB（R = C*K/255）
		for y := 0; y < height; y++ {
			row, err := readRow(3, y)
			if err != nil {
				return nil, err
			}
			dst := out.Pix[y*out.Stride:]
			for x := 0; x < width; x++ {
				k := uint32(row[x*bpc])
				dst[x*4] = uint8((uint32(dst[x*4]) * k) / 255)
				dst[x*4+1] = uint8((uint32(dst[x*4+1]) * k) / 255)
				dst[x*4+2] = uint8((uint32(dst[x*4+2]) * k) / 255)
			}
		}
		if hasAlpha {
			for y := 0; y < height; y++ {
				row, err := readRow(4, y)
				if err != nil {
					return nil, err
				}
				dst := out.Pix[y*out.Stride:]
				for x := 0; x < width; x++ {
					dst[x*4+3] = row[x*bpc]
				}
			}
		}
	}
	if !hasAlpha {
		// 无透明通道时包装为不透明 *image.RGBA 以编码更小的 8 位 RGB PNG
		return &image.RGBA{Pix: out.Pix, Stride: out.Stride, Rect: out.Rect}, nil
	}
	return out, nil
}

// decodePackBitsRow 解压单行 PackBits RLE 像素至 dst
func decodePackBitsRow(src, dst []byte) error {
	si, di := 0, 0
	for si < len(src) && di < len(dst) {
		n := int(int8(src[si]))
		si++
		switch {
		case n >= 0:
			count := n + 1
			if si+count > len(src) {
				return errors.New("packbits literal truncated")
			}
			if di+count > len(dst) {
				count = len(dst) - di
			}
			copy(dst[di:di+count], src[si:si+count])
			si += n + 1
			di += count
		case n != -128:
			count := 1 - n
			if si >= len(src) {
				return errors.New("packbits run truncated")
			}
			v := src[si]
			si++
			if di+count > len(dst) {
				count = len(dst) - di
			}
			for j := 0; j < count; j++ {
				dst[di+j] = v
			}
			di += count
		}
	}
	return nil
}

// psdResourcesHasMergedData 解析 8BIM 图像资源块，存在资源 1057 且 hasRealMergedData==0 时返回 false
func psdResourcesHasMergedData(res []byte) bool {
	for pos := 0; pos+12 <= len(res); {
		if !bytes.Equal(res[pos:pos+4], []byte("8BIM")) {
			break
		}
		id := binary.BigEndian.Uint16(res[pos+4 : pos+6])
		nameLen := int(res[pos+6])
		// Pascal 字符串含长度字节对齐至偶数
		nameTotal := (1 + nameLen + 1) &^ 1
		sizeOff := pos + 6 + nameTotal
		if sizeOff+4 > len(res) {
			break
		}
		dataLen := int(binary.BigEndian.Uint32(res[sizeOff : sizeOff+4]))
		dataStart := sizeOff + 4
		dataEnd := dataStart + dataLen
		if dataLen < 0 || dataEnd > len(res) {
			break
		}
		if id == 1057 && dataLen >= 5 {
			return res[dataStart+4] != 0
		}
		pos = dataStart + ((dataLen + 1) &^ 1)
	}
	return true
}

// psdHasMergedAlpha 检查 Layer Info 及 16/32 位附加块（Lr16/Lr32/Mtrn/Mt16/Mt32）以判断首个额外通道是否为合并图透明度
func psdHasMergedAlpha(version uint16, layerSection []byte) bool {
	hdr := int64(4)
	if version == 2 {
		hdr = 8
	}
	if int64(len(layerSection)) < hdr {
		return false
	}
	var infoLen int64
	if version == 1 {
		infoLen = int64(binary.BigEndian.Uint32(layerSection[:4]))
	} else {
		infoLen = int64(binary.BigEndian.Uint64(layerSection[:8]))
	}
	pos := hdr
	if infoLen >= 2 && pos+infoLen <= int64(len(layerSection)) {
		if int16(binary.BigEndian.Uint16(layerSection[pos:pos+2])) < 0 {
			return true
		}
	}
	if infoLen < 0 || pos+infoLen > int64(len(layerSection)) {
		return false
	}
	pos += infoLen
	// 跳过 Global Layer Mask Info（PSD/PSB 均为 4 字节长度）
	if pos+4 > int64(len(layerSection)) {
		return false
	}
	maskLen := int64(binary.BigEndian.Uint32(layerSection[pos : pos+4]))
	pos += 4 + maskLen
	// 扫描 Additional Layer Information 标记块（8BIM / 8B64）
	for pos+12 <= int64(len(layerSection)) {
		sig := string(layerSection[pos : pos+4])
		if sig != "8BIM" && sig != "8B64" {
			break
		}
		key := string(layerSection[pos+4 : pos+8])
		pos += 8
		var dataLen int64
		if version == 2 && isPSBLongTag(key) {
			if pos+8 > int64(len(layerSection)) {
				break
			}
			dataLen = int64(binary.BigEndian.Uint64(layerSection[pos : pos+8]))
			pos += 8
		} else {
			if pos+4 > int64(len(layerSection)) {
				break
			}
			dataLen = int64(binary.BigEndian.Uint32(layerSection[pos : pos+4]))
			pos += 4
		}
		if dataLen < 0 || pos+dataLen > int64(len(layerSection)) {
			break
		}
		if key == "Mtrn" || key == "Mt16" || key == "Mt32" {
			return true
		}
		if (key == "Lr16" || key == "Lr32") && dataLen >= 2 && int16(binary.BigEndian.Uint16(layerSection[pos:pos+2])) < 0 {
			return true
		}
		// 附加块按 4 字节（部分写手按 2 字节）对齐
		next := pos + ((dataLen + 3) &^ 3)
		if next+4 <= int64(len(layerSection)) && string(layerSection[next:next+4]) != "8BIM" && string(layerSection[next:next+4]) != "8B64" {
			alt := pos + ((dataLen + 1) &^ 1)
			if alt+4 <= int64(len(layerSection)) && (string(layerSection[alt:alt+4]) == "8BIM" || string(layerSection[alt:alt+4]) == "8B64") {
				next = alt
			}
		}
		pos = next
	}
	return false
}

// isPSBLongTag 返回 PSB（v2）中采用 8 字节长度字段的附加图层块键名
func isPSBLongTag(key string) bool {
	switch key {
	case "LMsk", "Lr16", "Lr32", "Layr", "Mt16", "Mt32", "Mtrn", "Alph", "FMsk",
		"lnk2", "FEid", "FXid", "PxSD", "pths", "extn", "cinf", "artd", "artb",
		"abdd", "PxSc", "Txt2", "Patt", "Pat2", "Pat3":
		return true
	}
	return false
}
