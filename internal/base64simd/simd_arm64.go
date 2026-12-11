//go:build arm64

package base64simd

import "unsafe"

//go:noescape
func encodeNEON(dst, src *byte, n int) int

//go:noescape
func decodeNEON(dst, src *byte, n int) int

//go:noescape
func validateNEON(src *byte, n int) int

//go:noescape
func scanJSONSafeNEON(src *byte, n int) int

func encodeSIMD(dst, src []byte) int {
	if len(src) < 48 {
		return 0
	}
	return encodeNEON(unsafe.SliceData(dst), unsafe.SliceData(src), len(src))
}

func decodeSIMD(dst, src []byte) int {
	if len(src) < 64 {
		return 0
	}
	return decodeNEON(unsafe.SliceData(dst), unsafe.SliceData(src), len(src))
}

func validateSIMD(src []byte) int {
	if len(src) < 16 {
		return 0
	}
	return validateNEON(unsafe.SliceData(src), len(src))
}

func scanJSONSafeSIMD(s string) int {
	return scanJSONSafeNEON(unsafe.StringData(s), len(s))
}
