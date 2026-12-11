// Package libwebp 经 cgo 调用 libwebp 编解码 WebP 图片
package libwebp

/*
#cgo !linux LDFLAGS: -lwebp -lsharpyuv
#cgo linux LDFLAGS: -Wl,-Bstatic -lwebp -lsharpyuv -Wl,-Bdynamic -lm
#include <webp/encode.h>

#define WEBP_DECODER_ABI_VERSION 0x0209

typedef struct WebPBitstreamFeatures {
	int width;
	int height;
	int has_alpha;
	int has_animation;
	int format;
	uint32_t pad[5];
} WebPBitstreamFeatures;

WEBP_EXTERN int WebPGetFeaturesInternal(const uint8_t* data, size_t data_size, WebPBitstreamFeatures* features, int decoder_abi_version);
WEBP_EXTERN uint8_t* WebPDecodeRGBAInto(const uint8_t* data, size_t data_size, uint8_t* output_buffer, size_t output_buffer_size, int output_stride);

// encode 以默认预设与 quality 编码 RGBX 或 RGBA 像素，成功时 out 为 libwebp 分配的输出，失败时返回 0 并在 code 中给出 WebPEncodingError
static size_t encode(const uint8_t *pix, int width, int height, int stride, int alpha, float quality, uint8_t **out, int *code) {
	WebPConfig config;
	WebPPicture picture;
	WebPMemoryWriter writer;
	if (!WebPConfigPreset(&config, WEBP_PRESET_DEFAULT, quality) || !WebPPictureInit(&picture)) {
		*code = VP8_ENC_ERROR_INVALID_CONFIGURATION;
		return 0;
	}
	picture.width = width;
	picture.height = height;
	if (!(alpha ? WebPPictureImportRGBA(&picture, pix, stride) : WebPPictureImportRGBX(&picture, pix, stride))) {
		*code = picture.error_code;
		WebPPictureFree(&picture);
		return 0;
	}
	WebPMemoryWriterInit(&writer);
	picture.writer = WebPMemoryWrite;
	picture.custom_ptr = &writer;
	int ok = WebPEncode(&config, &picture);
	*code = picture.error_code;
	WebPPictureFree(&picture);
	if (!ok) {
		WebPMemoryWriterClear(&writer);
		return 0;
	}
	*out = writer.mem;
	return writer.size;
}

typedef struct {
	int status;
	int width;
	int height;
	int has_alpha;
	int has_animation;
	int format;
} webp_features_t;

static webp_features_t get_features(const uint8_t *data, size_t size) {
	WebPBitstreamFeatures features;
	webp_features_t out = {0};
	out.status = WebPGetFeaturesInternal(data, size, &features, WEBP_DECODER_ABI_VERSION);
	if (out.status != 0) {
		return out;
	}
	out.width = features.width;
	out.height = features.height;
	out.has_alpha = features.has_alpha;
	out.has_animation = features.has_animation;
	out.format = features.format;
	return out;
}

static int decode_rgba_into(const uint8_t *data, size_t size, uint8_t *dst, size_t dst_size, int stride) {
	return WebPDecodeRGBAInto(data, size, dst, dst_size, stride) != NULL ? 0 : 1;
}
*/
import "C"

import (
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"io"
	"unsafe"

	"github.com/Mag1cFall/AIStudio2API/internal/imagecodec"
)

func init() {
	image.RegisterFormat("webp", "RIFF????WEBP", Decode, DecodeConfig)
}

// IsWebP 报告 data 是否带有 RIFF....WEBP 文件头
func IsWebP(data []byte) bool {
	return len(data) >= 12 &&
		data[0] == 'R' && data[1] == 'I' && data[2] == 'F' && data[3] == 'F' &&
		data[8] == 'W' && data[9] == 'E' && data[10] == 'B' && data[11] == 'P'
}

// DecodeConfigBytes 从字节切片读取静帧 WebP 头部并返回宽高与色彩模型，拒绝动图与空图
// 色彩模型：带透明通道为 NRGBAModel，不透明为 RGBAModel
func DecodeConfigBytes(data []byte) (image.Config, error) {
	if len(data) < 12 {
		return image.Config{}, errors.New("libwebp: invalid format")
	}
	feat := C.get_features((*C.uint8_t)(unsafe.Pointer(unsafe.SliceData(data))), C.size_t(len(data)))
	if feat.status != 0 {
		return image.Config{}, fmt.Errorf("libwebp: invalid header (status %d)", int(feat.status))
	}
	if feat.has_animation != 0 || feat.width <= 0 || feat.height <= 0 {
		return image.Config{}, errors.New("libwebp: unsupported animated or empty webp")
	}
	model := color.RGBAModel
	if feat.has_alpha != 0 {
		model = color.NRGBAModel
	}
	return image.Config{ColorModel: model, Width: int(feat.width), Height: int(feat.height)}, nil
}

// DecodeConfig 最多读取前 64 KiB 头部以解析静帧 WebP 的宽高与色彩模型，拒绝动图与空图
func DecodeConfig(r io.Reader) (image.Config, error) {
	const headerLimit = 64 << 10
	data, err := io.ReadAll(io.LimitReader(r, headerLimit))
	if err != nil {
		return image.Config{}, err
	}
	return DecodeConfigBytes(data)
}

// maxDecodedImagePixels 限制单张静帧 WebP 解码像素上限（100 MP），与 internal/api/image_input.go 一致
const maxDecodedImagePixels = 100_000_000

// DecodeBytes 从字节切片解码静帧 WebP，拒绝动图、空图与超过 100 MP 的图片
// 带透明通道返回 *image.NRGBA，不透明经 WebPDecodeRGBAInto 返回全范围 *image.RGBA
func DecodeBytes(data []byte) (image.Image, error) {
	cfg, err := DecodeConfigBytes(data)
	if err != nil {
		return nil, err
	}
	if int64(cfg.Width)*int64(cfg.Height) > maxDecodedImagePixels {
		return nil, fmt.Errorf("libwebp: image dimensions %dx%d exceed %d pixel limit", cfg.Width, cfg.Height, maxDecodedImagePixels)
	}
	rect := image.Rect(0, 0, cfg.Width, cfg.Height)
	if cfg.ColorModel == color.NRGBAModel {
		img := image.NewNRGBA(rect)
		if C.decode_rgba_into((*C.uint8_t)(unsafe.Pointer(unsafe.SliceData(data))), C.size_t(len(data)), (*C.uint8_t)(unsafe.Pointer(unsafe.SliceData(img.Pix))), C.size_t(len(img.Pix)), C.int(img.Stride)) != 0 {
			return nil, errors.New("libwebp: decode failed")
		}
		return img, nil
	}
	img := image.NewRGBA(rect)
	if C.decode_rgba_into((*C.uint8_t)(unsafe.Pointer(unsafe.SliceData(data))), C.size_t(len(data)), (*C.uint8_t)(unsafe.Pointer(unsafe.SliceData(img.Pix))), C.size_t(len(img.Pix)), C.int(img.Stride)) != 0 {
		return nil, errors.New("libwebp: decode failed")
	}
	return img, nil
}

// Decode 读取全部数据并按 DecodeBytes 的规则解码静帧 WebP
func Decode(r io.Reader) (image.Image, error) {
	data, err := io.ReadAll(r)
	if err != nil {
		return nil, err
	}
	return DecodeBytes(data)
}

// Encode 以 libwebp 的默认预设与 quality（0 到 100）把 m 编码为有损 WebP 写入 w，不透明图片不带 alpha 平面
func Encode(w io.Writer, m image.Image, quality int) error {
	pix, stride, opaque := nrgbaPixels(m)
	bounds := m.Bounds()
	alpha := C.int(1)
	if opaque {
		alpha = 0
	}
	var out *C.uint8_t
	var code C.int
	size := C.encode((*C.uint8_t)(unsafe.Pointer(unsafe.SliceData(pix))), C.int(bounds.Dx()), C.int(bounds.Dy()), C.int(stride), alpha, C.float(quality), &out, &code)
	if size == 0 {
		return fmt.Errorf("libwebp: encoding error %d", int(code))
	}
	defer C.WebPFree(unsafe.Pointer(out))
	_, err := w.Write(unsafe.Slice((*byte)(unsafe.Pointer(out)), int(size)))
	return err
}

// nrgbaPixels 返回 m 的非预乘 RGBA 像素、行跨度与是否不透明，不透明的 RGBA 直接使用其像素，YCbCr 经 imagecodec.YCbCrToRGBA 转换
func nrgbaPixels(m image.Image) ([]byte, int, bool) {
	switch m := m.(type) {
	case *image.NRGBA:
		return m.Pix, m.Stride, m.Opaque()
	case *image.RGBA:
		if m.Opaque() {
			return m.Pix, m.Stride, true
		}
	case *image.YCbCr:
		converted := imagecodec.YCbCrToRGBA(m)
		return converted.Pix, converted.Stride, true
	}
	converted := image.NewNRGBA(m.Bounds())
	draw.Draw(converted, converted.Bounds(), m, m.Bounds().Min, draw.Src)
	return converted.Pix, converted.Stride, converted.Opaque()
}
