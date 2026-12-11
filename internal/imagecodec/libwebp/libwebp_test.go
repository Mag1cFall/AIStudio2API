package libwebp

import (
	"bytes"
	"encoding/binary"
	"image"
	"image/color"
	"strings"
	"testing"
)

func TestDecodeAndDecodeConfigOpaqueAndAlpha(t *testing.T) {
	// 不透明图编码再解码
	opaque := image.NewRGBA(image.Rect(0, 0, 128, 96))
	for y := 0; y < 96; y++ {
		for x := 0; x < 128; x++ {
			opaque.SetRGBA(x, y, color.RGBA{R: uint8(x * 2), G: uint8(y * 2), B: 120, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := Encode(&buf, opaque, 90); err != nil {
		t.Fatal(err)
	}
	cfg, fmtName, err := image.DecodeConfig(bytes.NewReader(buf.Bytes()))
	if err != nil || fmtName != "webp" || cfg.Width != 128 || cfg.Height != 96 || cfg.ColorModel != color.RGBAModel {
		t.Fatalf("DecodeConfig opaque: cfg=%+v fmt=%q err=%v", cfg, fmtName, err)
	}
	decoded, fmtName, err := image.Decode(bytes.NewReader(buf.Bytes()))
	if err != nil || fmtName != "webp" || decoded.Bounds() != opaque.Bounds() {
		t.Fatalf("Decode opaque: bounds=%v fmt=%q err=%v", decoded.Bounds(), fmtName, err)
	}
	rgba, ok := decoded.(*image.RGBA)
	if !ok {
		t.Fatalf("opaque decoded type=%T want *image.RGBA", decoded)
	}
	c := rgba.RGBAAt(64, 48)
	if c.A != 255 || int(c.R) < 120 || int(c.R) > 136 || int(c.G) < 88 || int(c.G) > 104 || int(c.B) < 112 || int(c.B) > 128 {
		t.Fatalf("opaque center pixel=%+v out of expected range", c)
	}

	// 带透明通道图编码再解码
	alphaImg := image.NewNRGBA(image.Rect(0, 0, 64, 64))
	for y := 0; y < 64; y++ {
		for x := 0; x < 64; x++ {
			alphaImg.SetNRGBA(x, y, color.NRGBA{R: 200, G: 80, B: 40, A: uint8(x * 4)})
		}
	}
	buf.Reset()
	if err := Encode(&buf, alphaImg, 90); err != nil {
		t.Fatal(err)
	}
	cfg, fmtName, err = image.DecodeConfig(bytes.NewReader(buf.Bytes()))
	if err != nil || fmtName != "webp" || cfg.Width != 64 || cfg.Height != 64 || cfg.ColorModel != color.NRGBAModel {
		t.Fatalf("DecodeConfig alpha: cfg=%+v fmt=%q err=%v", cfg, fmtName, err)
	}
	decoded, fmtName, err = image.Decode(bytes.NewReader(buf.Bytes()))
	if err != nil || fmtName != "webp" || decoded.Bounds() != alphaImg.Bounds() {
		t.Fatalf("Decode alpha: bounds=%v fmt=%q err=%v", decoded.Bounds(), fmtName, err)
	}
	nrgba, ok := decoded.(*image.NRGBA)
	if !ok {
		t.Fatalf("alpha decoded type=%T want *image.NRGBA", decoded)
	}
	if got := nrgba.NRGBAAt(32, 32).A; got < 120 || got > 136 {
		t.Fatalf("alpha center A=%d want ~128", got)
	}

	// 无效数据拒绝
	if _, err := Decode(bytes.NewReader([]byte("RIFF\x00\x00\x00\x00WEBPbad"))); err == nil {
		t.Fatal("expected error for invalid webp")
	}
	if _, err := DecodeBytes([]byte("RIFF\x00\x00\x00\x00WEBPbad")); err == nil {
		t.Fatal("expected error for invalid webp bytes")
	}
	if IsWebP([]byte("RIFF1234")) || !IsWebP([]byte("RIFF1234WEBP")) {
		t.Fatal("IsWebP header check mismatch")
	}

	// 奇数尺寸与直接字节切片解码、配置解析
	odd := image.NewRGBA(image.Rect(0, 0, 13, 17))
	for y := 0; y < 17; y++ {
		for x := 0; x < 13; x++ {
			odd.SetRGBA(x, y, color.RGBA{R: 180, G: 90, B: 45, A: 255})
		}
	}
	buf.Reset()
	if err := Encode(&buf, odd, 90); err != nil {
		t.Fatal(err)
	}
	rawOdd := buf.Bytes()
	if !IsWebP(rawOdd) {
		t.Fatal("encoded odd webp should match IsWebP")
	}
	cfgOdd, err := DecodeConfigBytes(rawOdd)
	if err != nil || cfgOdd.Width != 13 || cfgOdd.Height != 17 || cfgOdd.ColorModel != color.RGBAModel {
		t.Fatalf("DecodeConfigBytes odd: cfg=%+v err=%v", cfgOdd, err)
	}
	imgOdd, err := DecodeBytes(rawOdd)
	if err != nil || imgOdd.Bounds() != odd.Bounds() {
		t.Fatalf("DecodeBytes odd: bounds=%v err=%v", imgOdd.Bounds(), err)
	}
	if _, ok := imgOdd.(*image.RGBA); !ok {
		t.Fatalf("odd decoded type=%T want *image.RGBA", imgOdd)
	}
	if allocs := testing.AllocsPerRun(50, func() {
		if _, err := DecodeConfigBytes(rawOdd); err != nil {
			t.Fatal(err)
		}
	}); allocs != 0 {
		t.Fatalf("DecodeConfigBytes allocs=%.1f want 0", allocs)
	}
	if allocs := testing.AllocsPerRun(50, func() {
		if _, err := DecodeBytes(rawOdd); err != nil {
			t.Fatal(err)
		}
	}); allocs > 3 {
		t.Fatalf("DecodeBytes allocs=%.1f want <=3", allocs)
	}
}

func TestLossyOpaqueWebPFullRangeColorMatchesLibwebpRGB(t *testing.T) {
	cases := []struct {
		name string
		want color.RGBA
	}{
		{"white", color.RGBA{R: 255, G: 255, B: 255, A: 255}},
		{"black", color.RGBA{R: 0, G: 0, B: 0, A: 255}},
		{"red", color.RGBA{R: 255, G: 0, B: 0, A: 255}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			src := image.NewRGBA(image.Rect(0, 0, 32, 32))
			for y := 0; y < 32; y++ {
				for x := 0; x < 32; x++ {
					src.SetRGBA(x, y, tc.want)
				}
			}
			var buf bytes.Buffer
			if err := Encode(&buf, src, 95); err != nil {
				t.Fatal(err)
			}
			gotImg, err := DecodeBytes(buf.Bytes())
			if err != nil {
				t.Fatal(err)
			}
			// 核对全部像素未落入有限范围 YUV [16..235]（纯白/纯黑/纯红在有损编码容差 2 内）
			diff := func(a, b uint8) int {
				if a > b {
					return int(a - b)
				}
				return int(b - a)
			}
			for y := 0; y < 32; y++ {
				for x := 0; x < 32; x++ {
					r16, g16, b16, a16 := gotImg.At(x, y).RGBA()
					got := color.RGBA{R: uint8(r16 >> 8), G: uint8(g16 >> 8), B: uint8(b16 >> 8), A: uint8(a16 >> 8)}
					if diff(got.R, tc.want.R) > 2 || diff(got.G, tc.want.G) > 2 || diff(got.B, tc.want.B) > 2 || got.A != 255 {
						t.Fatalf("%s roundtrip pixel(%d,%d)=%+v want=%+v (tol=2)", tc.name, x, y, got, tc.want)
					}
				}
			}
		})
	}
}

func TestDecodeBytesRejectsOversizedPixelDimensions(t *testing.T) {
	// 构造最小合法 VP8X 静帧头声明 12000×10000（120 MP > 100 MP 上限）
	const w, h = 12000, 10000
	var hdr [30]byte
	copy(hdr[0:4], "RIFF")
	binary.LittleEndian.PutUint32(hdr[4:8], uint32(len(hdr)-8))
	copy(hdr[8:12], "WEBP")
	copy(hdr[12:16], "VP8X")
	binary.LittleEndian.PutUint32(hdr[16:20], 10) // VP8X payload size
	// flags=0（无动画无透明），宽-1 与高-1 各 24 位小端
	wm1 := uint32(w - 1)
	hm1 := uint32(h - 1)
	hdr[24], hdr[25], hdr[26] = byte(wm1), byte(wm1>>8), byte(wm1>>16)
	hdr[27], hdr[28], hdr[29] = byte(hm1), byte(hm1>>8), byte(hm1>>16)

	cfg, err := DecodeConfigBytes(hdr[:])
	if err != nil || cfg.Width != w || cfg.Height != h {
		t.Fatalf("DecodeConfigBytes oversized header: cfg=%+v err=%v", cfg, err)
	}
	if _, err := DecodeBytes(hdr[:]); err == nil || !strings.Contains(err.Error(), "pixel limit") {
		t.Fatalf("DecodeBytes oversized err=%v want pixel limit error", err)
	}
	if _, err := Decode(bytes.NewReader(hdr[:])); err == nil || !strings.Contains(err.Error(), "pixel limit") {
		t.Fatalf("Decode oversized err=%v want pixel limit error", err)
	}
}
