//go:build !amd64 && !arm64

package base64simd

func encodeSIMD(dst, src []byte) int { return 0 }
func decodeSIMD(dst, src []byte) int { return 0 }
func validateSIMD(src []byte) int    { return 0 }
func scanJSONSafeSIMD(s string) int  { return scanJSONSafeScalar(s) }
