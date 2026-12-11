// Package base64simd 提供标准 Base64 与 JSON ASCII 安全扫描的 AVX2/NEON 向量实现，输出与标准库逐字节一致
package base64simd

import (
	"encoding/base64"
	"slices"
	"unsafe"
)

// EncodedLen 返回长度为 n 的字节编码为标准 Base64 后的字节数
func EncodedLen(n int) int {
	return base64.StdEncoding.EncodedLen(n)
}

// DecodedLen 返回长度为 n 的标准 Base64 解码后的最大字节数
func DecodedLen(n int) int {
	return base64.StdEncoding.DecodedLen(n)
}

// Encode 把 src 按标准 Base64 编码写入 dst，调用方保证 len(dst) >= EncodedLen(len(src))
func Encode(dst, src []byte) {
	if len(src) == 0 {
		return
	}
	consumed := encodeSIMD(dst, src)
	if consumed < len(src) {
		base64.StdEncoding.Encode(dst[consumed/3*4:], src[consumed:])
	}
}

// EncodeToString 返回 src 的标准 Base64 字符串
func EncodeToString(src []byte) string {
	if len(src) == 0 {
		return ""
	}
	buf := make([]byte, base64.StdEncoding.EncodedLen(len(src)))
	Encode(buf, src)
	return unsafe.String(unsafe.SliceData(buf), len(buf))
}

// AppendEncode 把 src 的标准 Base64 编码追加到 dst 末尾并返回新切片
func AppendEncode(dst, src []byte) []byte {
	if len(src) == 0 {
		return dst
	}
	need := base64.StdEncoding.EncodedLen(len(src))
	start := len(dst)
	dst = slices.Grow(dst, need)[:start+need]
	Encode(dst[start:], src)
	return dst
}

// Decode 把标准 Base64 字节 src 解码写入 dst，返回写入字节数；行为与 base64.StdEncoding.Decode 逐字节一致
func Decode(dst, src []byte) (int, error) {
	if len(src) == 0 {
		return 0, nil
	}
	consumed := decodeSIMD(dst, src)
	written := consumed / 4 * 3
	if consumed == len(src) {
		return written, nil
	}
	n, err := base64.StdEncoding.Decode(dst[written:], src[consumed:])
	if err != nil {
		if corrupt, ok := err.(base64.CorruptInputError); ok {
			return written + n, base64.CorruptInputError(int64(consumed) + int64(corrupt))
		}
		return written + n, err
	}
	return written + n, nil
}

// DecodeString 解码标准 Base64 字符串
func DecodeString(s string) ([]byte, error) {
	if len(s) == 0 {
		return []byte{}, nil
	}
	src := unsafe.Slice(unsafe.StringData(s), len(s))
	dst := make([]byte, base64.StdEncoding.DecodedLen(len(src)))
	n, err := Decode(dst, src)
	return dst[:n], err
}

// Validate 校验 src 是否为不含空白与转义的合法标准 Base64（长度须为 4 的倍数，末尾允许至多两个 = 且补位零位为 0）
func Validate(src []byte) bool {
	n := len(src)
	if n == 0 {
		return true
	}
	if n&3 != 0 {
		return false
	}
	bodyLen := n
	pad := 0
	if src[n-1] == '=' {
		pad = 1
		bodyLen--
		if src[n-2] == '=' {
			pad = 2
			bodyLen--
		}
	}
	// 对齐检查正文中的全部 32 字节块（或 NEON 16 字节块）
	checked := validateSIMD(src[:bodyLen])
	if checked < 0 {
		return false
	}
	for i := checked; i < bodyLen; i++ {
		if stdDecLUT[src[i]] == 0xff {
			return false
		}
	}
	if pad == 1 {
		v := stdDecLUT[src[n-2]]
		return v != 0xff && v&0x03 == 0
	}
	if pad == 2 {
		v := stdDecLUT[src[n-3]]
		return v != 0xff && v&0x0f == 0
	}
	return true
}

// ScanJSONSafeASCII 返回 s 中首个非 ASCII 或需 JSON 转义（<0x20、" \ < > &）字节的下标，全安全时返回 len(s)
// 长度达到 32 且首字节安全时走向量快路径，避免密集中文退化
func ScanJSONSafeASCII(s string) int {
	n := len(s)
	if n >= 32 && s[0] >= 0x20 && s[0] < 0x80 && s[0] != '"' && s[0] != '\\' && s[0] != '<' && s[0] != '>' && s[0] != '&' {
		return scanJSONSafeSIMD(s)
	}
	return scanJSONSafeScalar(s)
}

// ScanJSONSafeASCIIBytes 对字节切片执行与 ScanJSONSafeASCII 相同的扫描，无内存拷贝
func ScanJSONSafeASCIIBytes(b []byte) int {
	if len(b) == 0 {
		return 0
	}
	return ScanJSONSafeASCII(unsafe.String(unsafe.SliceData(b), len(b)))
}

func scanJSONSafeScalar(s string) int {
	for i := 0; i < len(s); i++ {
		b := s[i]
		if b < 0x20 || b >= 0x80 || b == '"' || b == '\\' || b == '<' || b == '>' || b == '&' {
			return i
		}
	}
	return len(s)
}

var stdDecLUT = func() [256]byte {
	var t [256]byte
	for i := range t {
		t[i] = 0xff
	}
	const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/"
	for i := 0; i < len(alphabet); i++ {
		t[alphabet[i]] = byte(i)
	}
	return t
}()
