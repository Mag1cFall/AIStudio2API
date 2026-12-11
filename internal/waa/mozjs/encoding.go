package mozjs

/*
#include <stdbool.h>
#include <stddef.h>
#include <stdint.h>
size_t mz_encoding_name(const uint8_t* label, size_t label_len, uint8_t* out, size_t cap);
size_t mz_decode_text_bound(const uint8_t* name, size_t name_len, size_t input_len);
ptrdiff_t mz_decode_text(const uint8_t* name, size_t name_len, const uint8_t* input, size_t input_len, bool fatal, uint8_t* out, size_t cap);
*/
import "C"

import (
	"errors"
	"sync"
	"unsafe"
)

// ErrInvalidEncoding 表示编码名无效或解码遇到非法字节序列
var ErrInvalidEncoding = errors.New("mozjs: invalid text encoding or sequence")

var decodeTextBuffers sync.Pool

// EncodingName 按 WHATWG Encoding 标准经 libjsrust 内置 encoding_rs 将 label 规范为小写编码名
// 不支持的标签或 replacement 编码返回空串，可并发调用；依据见 aistudio/waa/waa.md「4. Firefox 宿主与键顺序 / 宿主对象行为」
func EncodingName(label string) string {
	var out [32]byte
	var ptr *C.uint8_t
	if len(label) > 0 {
		ptr = (*C.uint8_t)(unsafe.Pointer(unsafe.StringData(label)))
	}
	n := C.mz_encoding_name(ptr, C.size_t(len(label)), (*C.uint8_t)(unsafe.Pointer(&out[0])), C.size_t(len(out)))
	if n == 0 {
		return ""
	}
	return string(out[:n])
}

// DecodeText 经 libjsrust 内置 encoding_rs 按 WHATWG 编码 name 将 data 解码为 UTF-8 字符串
// 不剥离 BOM，fatal 为真时遇到非法字节序列返回 ErrInvalidEncoding，可并发调用
// 依据见 aistudio/waa/waa.md「7. 上游变化定位与引擎对照 / SpiderMonkey 构建与补丁」
func DecodeText(name string, data []byte, fatal bool) (string, error) {
	if len(name) == 0 {
		return "", ErrInvalidEncoding
	}
	namePtr := (*C.uint8_t)(unsafe.Pointer(unsafe.StringData(name)))
	if len(data) == 0 {
		if C.mz_decode_text(namePtr, C.size_t(len(name)), nil, 0, C.bool(fatal), nil, 0) < 0 {
			return "", ErrInvalidEncoding
		}
		return "", nil
	}
	bound := int(C.mz_decode_text_bound(namePtr, C.size_t(len(name)), C.size_t(len(data))))
	if bound <= 0 {
		return "", ErrInvalidEncoding
	}
	buffer, _ := decodeTextBuffers.Get().(*[]byte)
	if buffer == nil || cap(*buffer) < bound {
		created := make([]byte, bound)
		buffer = &created
	}
	defer decodeTextBuffers.Put(buffer)
	out := (*buffer)[:bound]
	inputPtr := (*C.uint8_t)(unsafe.Pointer(&data[0]))
	written := C.mz_decode_text(namePtr, C.size_t(len(name)), inputPtr, C.size_t(len(data)), C.bool(fatal), (*C.uint8_t)(unsafe.Pointer(&out[0])), C.size_t(len(out)))
	if written < 0 {
		return "", ErrInvalidEncoding
	}
	return string(out[:written]), nil
}
