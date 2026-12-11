//go:build amd64

package base64simd

import (
	"unsafe"

	"golang.org/x/sys/cpu"
)

var hasAVX2 = cpu.X86.HasAVX2

//go:noescape
func encodeAVX2(dst, src *byte, n int) int

//go:noescape
func decodeAVX2(dst, src *byte, n int) int

//go:noescape
func validateAVX2(src *byte, n int) int

//go:noescape
func scanJSONSafeAVX2(src *byte, n int) int

func encodeSIMD(dst, src []byte) int {
	if !hasAVX2 || len(src) < 28 {
		return 0
	}
	return encodeAVX2(unsafe.SliceData(dst), unsafe.SliceData(src), len(src))
}

func decodeSIMD(dst, src []byte) int {
	if !hasAVX2 || len(src) < 40 {
		return 0
	}
	return decodeAVX2(unsafe.SliceData(dst), unsafe.SliceData(src), len(src))
}

func validateSIMD(src []byte) int {
	if !hasAVX2 || len(src) < 32 {
		return 0
	}
	return validateAVX2(unsafe.SliceData(src), len(src))
}

func scanJSONSafeSIMD(s string) int {
	if !hasAVX2 {
		return scanJSONSafeScalar(s)
	}
	return scanJSONSafeAVX2(unsafe.StringData(s), len(s))
}
