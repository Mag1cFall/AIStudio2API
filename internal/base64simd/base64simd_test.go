package base64simd

import (
	"bytes"
	"encoding/base64"
	"math/rand/v2"
	"strings"
	"testing"
)

func TestEncodeDecodeParity(t *testing.T) {
	rng := rand.New(rand.NewPCG(42, 99))
	sizes := []int{0, 1, 2, 3, 4, 23, 24, 25, 27, 28, 29, 31, 32, 47, 48, 49, 63, 64, 95, 96, 127, 128, 255, 256, 513, 4099, 65537}
	for _, n := range sizes {
		src := make([]byte, n)
		for i := range src {
			src[i] = byte(rng.Uint32())
		}
		wantEnc := base64.StdEncoding.EncodeToString(src)
		gotEnc := EncodeToString(src)
		if gotEnc != wantEnc {
			t.Fatalf("EncodeToString(len=%d) mismatch:\ngot =%q\nwant=%q", n, gotEnc[:min(len(gotEnc), 80)], wantEnc[:min(len(wantEnc), 80)])
		}
		if !Validate([]byte(gotEnc)) {
			t.Fatalf("Validate(len=%d) returned false on valid base64", n)
		}
		gotDec := make([]byte, DecodedLen(len(gotEnc)))
		written, err := Decode(gotDec, []byte(gotEnc))
		if err != nil {
			t.Fatalf("Decode(len=%d) err=%v", n, err)
		}
		if !bytes.Equal(gotDec[:written], src) {
			t.Fatalf("Decode(len=%d) payload mismatch", n)
		}
	}
}

func TestDecodeAndValidateAllByteValues(t *testing.T) {
	// 构造长度为 128 的合法 Base64，在偏移 0、31、32、63、95、127 注入全部 256 个字节值对照标准库
	base := bytes.Repeat([]byte("QUJD"), 32)
	positions := []int{0, 1, 15, 31, 32, 63, 64, 95, 124, 125, 126, 127}
	for _, pos := range positions {
		for b := 0; b < 256; b++ {
			buf := bytes.Clone(base)
			buf[pos] = byte(b)
			wantDst := make([]byte, base64.StdEncoding.DecodedLen(len(buf)))
			wantN, wantErr := base64.StdEncoding.Decode(wantDst, buf)

			gotDst := make([]byte, DecodedLen(len(buf)))
			gotN, gotErr := Decode(gotDst, buf)

			if (gotErr == nil) != (wantErr == nil) {
				t.Fatalf("pos=%d byte=0x%02x: gotErr=%v wantErr=%v", pos, b, gotErr, wantErr)
			}
			if gotErr != nil && gotErr.Error() != wantErr.Error() {
				t.Fatalf("pos=%d byte=0x%02x: err mismatch got=%v want=%v", pos, b, gotErr, wantErr)
			}
			if gotErr == nil && (gotN != wantN || !bytes.Equal(gotDst[:gotN], wantDst[:wantN])) {
				t.Fatalf("pos=%d byte=0x%02x: decoded bytes mismatch", pos, b)
			}

			// Validate 只允许严格标准 Base64（无空白、末尾合法填充）
			wantValid := wantErr == nil && b != '\r' && b != '\n'
			if gotValid := Validate(buf); gotValid != wantValid {
				// 唯一额外区别：非规范末位非零填充（如 "QUJ=" 与 "QU=="）Validate 也会严格拒绝
				if !(b == '=' && pos >= 126) {
					t.Fatalf("Validate(pos=%d byte=0x%02x)=%v want=%v (stdErr=%v)", pos, b, gotValid, wantValid, wantErr)
				}
			}
		}
	}
}

func TestDecodeWithNewlinesParity(t *testing.T) {
	raw := bytes.Repeat([]byte("hello world 1234567890"), 20)
	enc := base64.StdEncoding.EncodeToString(raw)
	withNL := enc[:40] + "\r\n" + enc[40:100] + "\n" + enc[100:]
	got := make([]byte, DecodedLen(len(withNL)))
	written, err := Decode(got, []byte(withNL))
	if err != nil {
		t.Fatalf("Decode with newlines failed: %v", err)
	}
	if !bytes.Equal(got[:written], raw) {
		t.Fatal("Decode with newlines mismatch")
	}
	if Validate([]byte(withNL)) {
		t.Fatal("Validate must reject newlines")
	}
}

func TestDecodeAndValidateHighBitAndUTF8Wraparound(t *testing.T) {
	all80_64 := bytes.Repeat([]byte{0x80}, 64)
	all80_128 := bytes.Repeat([]byte{0x80}, 128)
	allFF_64 := bytes.Repeat([]byte{0xff}, 64)
	allFF_128 := bytes.Repeat([]byte{0xff}, 128)
	seqHigh64 := make([]byte, 64)
	for i := range seqHigh64 {
		seqHigh64[i] = byte(0x80 + (i % 0x80))
	}
	seqHigh128 := make([]byte, 128)
	for i := range seqHigh128 {
		seqHigh128[i] = byte(0x80 + i)
	}
	// 纯 UTF-8 中文（每字 3 字节均 >= 0x80），长度取 4 的倍数且覆盖 64/128+ 字节
	zh64 := []byte(strings.Repeat("中文测试", 5) + "汉字") // 66 字节，补齐到 64 / 128
	zh64 = []byte(strings.Repeat("中文字测试啦", 4))[:64]   // 切到 64 字节（全 >= 0x80）
	zh128 := []byte(strings.Repeat("中文测验", 12))      // 144 字节（36 字 × 4，全 >= 0x80，且为 4 的倍数）
	zhExact64 := append([]byte(strings.Repeat("中文测试", 5)), 0xe4, 0xb8, 0xad, 0x80)
	zhExact128 := append([]byte(strings.Repeat("中文测试", 10)), 0xe4, 0xb8, 0xad, 0xe6, 0x96, 0x87, 0x80, 0x80)

	cases := []struct {
		name string
		in   []byte
	}{
		{"all_0x80_64", all80_64},
		{"all_0x80_128", all80_128},
		{"all_0xff_64", allFF_64},
		{"all_0xff_128", allFF_128},
		{"seq_high_64", seqHigh64},
		{"seq_high_128", seqHigh128},
		{"utf8_zh_64", zh64},
		{"utf8_zh_144", zh128},
		{"utf8_zh_exact_64", zhExact64},
		{"utf8_zh_exact_128", zhExact128},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			wantDst := make([]byte, base64.StdEncoding.DecodedLen(len(tc.in)))
			wantN, wantErr := base64.StdEncoding.Decode(wantDst, tc.in)
			if wantErr == nil {
				t.Fatalf("expected stdlib base64 to reject %s", tc.name)
			}
			gotDst := make([]byte, DecodedLen(len(tc.in)))
			gotN, gotErr := Decode(gotDst, tc.in)
			if gotErr == nil {
				t.Fatalf("Decode accepted invalid %s (gotN=%d, wantErr=%v)", tc.name, gotN, wantErr)
			}
			if gotErr.Error() != wantErr.Error() || gotN != wantN {
				t.Fatalf("Decode(%s) mismatch: got=(%d, %v) want=(%d, %v)", tc.name, gotN, gotErr, wantN, wantErr)
			}
			if Validate(tc.in) {
				t.Fatalf("Validate accepted invalid %s", tc.name)
			}
		})
	}
}

func TestScanJSONSafeASCIIParity(t *testing.T) {
	cases := []string{
		"",
		"short",
		strings.Repeat("a", 100),
		strings.Repeat("a", 31) + `"`,
		strings.Repeat("a", 32) + `\`,
		strings.Repeat("a", 63) + `<`,
		strings.Repeat("a", 64) + `>`,
		strings.Repeat("a", 65) + `&`,
		strings.Repeat("a", 40) + "\x00tail",
		strings.Repeat("a", 40) + "\x1ftail",
		strings.Repeat("a", 40) + "\x7ftail",
		strings.Repeat("a", 40) + "中文",
		"中文开头" + strings.Repeat("a", 64),
		strings.Repeat("中文测试", 16),
		strings.Repeat(`"`, 64),
		strings.Repeat("\x80", 64),
	}
	for _, s := range cases {
		if got, want := ScanJSONSafeASCII(s), scanJSONSafeScalar(s); got != want {
			t.Fatalf("ScanJSONSafeASCII(%q)=%d want=%d", s[:min(len(s), 40)], got, want)
		}
	}
}

func BenchmarkBase64Encode30MiB(b *testing.B) {
	src := make([]byte, 30<<20)
	for i := range src {
		src[i] = byte(i*131 + 17)
	}
	dst := make([]byte, base64.StdEncoding.EncodedLen(len(src)))
	b.Run("Stdlib", func(b *testing.B) {
		b.SetBytes(int64(len(src)))
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			base64.StdEncoding.Encode(dst, src)
		}
	})
	b.Run("SIMD", func(b *testing.B) {
		b.SetBytes(int64(len(src)))
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			Encode(dst, src)
		}
	})
}

func BenchmarkBase64Decode30MiB(b *testing.B) {
	raw := make([]byte, 30<<20)
	for i := range raw {
		raw[i] = byte(i*131 + 17)
	}
	enc := make([]byte, base64.StdEncoding.EncodedLen(len(raw)))
	Encode(enc, raw)
	dst := make([]byte, DecodedLen(len(enc)))
	b.Run("Stdlib", func(b *testing.B) {
		b.SetBytes(int64(len(enc)))
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			if _, err := base64.StdEncoding.Decode(dst, enc); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("SIMD", func(b *testing.B) {
		b.SetBytes(int64(len(enc)))
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			if _, err := Decode(dst, enc); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("ValidateSIMD", func(b *testing.B) {
		b.SetBytes(int64(len(enc)))
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			if !Validate(enc) {
				b.Fatal("invalid")
			}
		}
	})
}
