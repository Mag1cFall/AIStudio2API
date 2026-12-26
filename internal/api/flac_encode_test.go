package api

import (
	"bytes"
	"crypto/md5"
	"encoding/binary"
	"testing"
)

// refFLACCRC8 按 FLAC 帧头标准逐位计算 CRC-8（多项式 0x07、初值 0x00、无反转、无终异或）
func refFLACCRC8(data []byte) byte {
	var crc byte
	for _, b := range data {
		crc ^= b
		for range 8 {
			if crc&0x80 != 0 {
				crc = (crc << 1) ^ 0x07
			} else {
				crc <<= 1
			}
		}
	}
	return crc
}

// refFLACCRC16 按 FLAC 帧尾标准逐位计算 CRC-16（多项式 0x8005、初值 0x0000、无反转、无终异或）
func refFLACCRC16(data []byte) uint16 {
	var crc uint16
	for _, b := range data {
		crc ^= uint16(b) << 8
		for range 8 {
			if crc&0x8000 != 0 {
				crc = (crc << 1) ^ 0x8005
			} else {
				crc <<= 1
			}
		}
	}
	return crc
}

// TestFLACCRCStandardVectors 用标准检查值验证 flacCRC8（0x07）与 flacCRC16（0x8005）
func TestFLACCRCStandardVectors(t *testing.T) {
	check := []byte("123456789")
	if got := flacCRC8(check); got != 0xF4 {
		t.Fatalf("flacCRC8(%q) = 0x%02X, want 0xF4", check, got)
	}
	if got := refFLACCRC8(check); got != 0xF4 {
		t.Fatalf("refFLACCRC8(%q) = 0x%02X, want 0xF4", check, got)
	}
	if got := flacCRC16(check); got != 0xFEE8 {
		t.Fatalf("flacCRC16(%q) = 0x%04X, want 0xFEE8", check, got)
	}
	if got := refFLACCRC16(check); got != 0xFEE8 {
		t.Fatalf("refFLACCRC16(%q) = 0x%04X, want 0xFEE8", check, got)
	}
	if got := flacCRC8(nil); got != 0 {
		t.Fatalf("flacCRC8(nil) = 0x%02X, want 0x00", got)
	}
	if got := flacCRC16(nil); got != 0 {
		t.Fatalf("flacCRC16(nil) = 0x%04X, want 0x0000", got)
	}
}

func TestEncodeFLACVerbatimFormatAndLosslessPCM(t *testing.T) {
	cases := []struct {
		name       string
		sampleRate int
		channels   int
		frames     int
	}{
		{"mono_24k_short", 24000, 1, 100},
		{"mono_24k_exact_block", 24000, 1, 4096},
		{"stereo_44100_multi", 44100, 2, 10000},
		{"mono_48000_odd", 48000, 1, 4097},
		{"stereo_11025_custom_rate", 11025, 2, 5000},
		{"mono_16000_empty", 16000, 1, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pcm := make([]byte, tc.frames*tc.channels*2)
			for i := 0; i < tc.frames*tc.channels; i++ {
				sample := int16((i*31337 ^ (i >> 3)) & 0xffff)
				binary.LittleEndian.PutUint16(pcm[i*2:], uint16(sample))
			}
			got, err := encodeFLACVerbatim(audioPCM{Data: pcm, SampleRate: tc.sampleRate, Channels: tc.channels})
			if err != nil {
				t.Fatalf("encodeFLAC failed: %v", err)
			}
			if len(got) < 42 || string(got[:4]) != "fLaC" {
				t.Fatalf("invalid FLAC magic: len=%d", len(got))
			}
			if got[4] != 0x80 || got[5] != 0 || got[6] != 0 || got[7] != 0x22 {
				t.Fatalf("unexpected STREAMINFO header: %x", got[4:8])
			}
			packed := binary.BigEndian.Uint64(got[18:26])
			gotRate := int(packed >> 44)
			gotCh := int((packed>>41)&0x7) + 1
			gotBps := int((packed>>36)&0x1f) + 1
			gotFrames := int(packed & ((1 << 36) - 1))
			if gotRate != tc.sampleRate || gotCh != tc.channels || gotBps != 16 || gotFrames != tc.frames {
				t.Fatalf("streaminfo mismatch: rate=%d ch=%d bps=%d frames=%d", gotRate, gotCh, gotBps, gotFrames)
			}
			wantMD5 := md5.Sum(pcm)
			if !bytes.Equal(got[26:42], wantMD5[:]) {
				t.Fatalf("md5 mismatch: got %x want %x", got[26:42], wantMD5)
			}
			// 逐帧校验 sync、CRC-8、CRC-16 并还原全部 16-bit 交错 PCM
			var decoded []byte
			pos := 42
			frameIndex := 0
			for pos < len(got) {
				frameStart := pos
				if pos+6 > len(got) || got[pos] != 0xFF || got[pos+1] != 0xF8 {
					t.Fatalf("bad frame sync at %d: %x", pos, got[pos:min(pos+2, len(got))])
				}
				bsCode := got[pos+2] >> 4
				srCode := got[pos+2] & 0x0F
				pos += 4
				// 跳过 UTF-8 帧号
				b0 := got[pos]
				pos++
				switch {
				case b0 < 0x80:
				case b0 < 0xE0:
					pos += 1
				case b0 < 0xF0:
					pos += 2
				case b0 < 0xF8:
					pos += 3
				case b0 < 0xFC:
					pos += 4
				default:
					pos += 5
				}
				count := 4096
				if bsCode == 0x07 {
					count = int(binary.BigEndian.Uint16(got[pos:pos+2])) + 1
					pos += 2
				}
				switch srCode {
				case 12:
					pos += 1
				case 13, 14:
					pos += 2
				}
				wantCRC8 := refFLACCRC8(got[frameStart:pos])
				if got[pos] != wantCRC8 {
					t.Fatalf("frame %d crc8 mismatch: got %02x want %02x", frameIndex, got[pos], wantCRC8)
				}
				pos++
				chData := make([][]byte, tc.channels)
				for ch := range tc.channels {
					if got[pos] != 0x02 {
						t.Fatalf("frame %d ch %d unexpected subframe header %02x", frameIndex, ch, got[pos])
					}
					pos++
					chData[ch] = got[pos : pos+count*2]
					pos += count * 2
				}
				wantCRC16 := refFLACCRC16(got[frameStart:pos])
				gotCRC16 := binary.BigEndian.Uint16(got[pos : pos+2])
				if gotCRC16 != wantCRC16 {
					t.Fatalf("frame %d crc16 mismatch: got %04x want %04x", frameIndex, gotCRC16, wantCRC16)
				}
				pos += 2
				for s := range count {
					for ch := range tc.channels {
						// 大端转回小端 16-bit PCM
						decoded = append(decoded, chData[ch][s*2+1], chData[ch][s*2])
					}
				}
				frameIndex++
			}
			if !bytes.Equal(decoded, pcm) {
				t.Fatalf("decoded PCM mismatch: got %d bytes want %d bytes", len(decoded), len(pcm))
			}
		})
	}
}
