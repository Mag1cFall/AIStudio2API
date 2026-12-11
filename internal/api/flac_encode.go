package api

import (
	"crypto/md5"
	"encoding/binary"
	"fmt"
)

// FLAC 帧头 CRC-8（多项式 0x07）与帧尾 CRC-16（多项式 0x8005）查找表
var (
	flacCRC8Table  = buildFLACCRC8Table()
	flacCRC16Table = buildFLACCRC16Table()
)

func buildFLACCRC8Table() [256]byte {
	var table [256]byte
	for i := range 256 {
		crc := byte(i)
		for range 8 {
			if crc&0x80 != 0 {
				crc = (crc << 1) ^ 0x07
			} else {
				crc <<= 1
			}
		}
		table[i] = crc
	}
	return table
}

func buildFLACCRC16Table() [256]uint16 {
	var table [256]uint16
	for i := range 256 {
		crc := uint16(i) << 8
		for range 8 {
			if crc&0x8000 != 0 {
				crc = (crc << 1) ^ 0x8005
			} else {
				crc <<= 1
			}
		}
		table[i] = crc
	}
	return table
}

func flacCRC8(data []byte) byte {
	var crc byte
	for _, b := range data {
		crc = flacCRC8Table[crc^b]
	}
	return crc
}

func flacCRC16(data []byte) uint16 {
	var crc uint16
	for _, b := range data {
		crc = (crc << 8) ^ flacCRC16Table[byte(crc>>8)^b]
	}
	return crc
}

// appendFLACUTF8 按 RFC 9639 扩展 UTF-8 编码 31 位帧序号（1 至 6 字节）
func appendFLACUTF8(dst []byte, v uint32) []byte {
	switch {
	case v < 0x80:
		return append(dst, byte(v))
	case v < 0x800:
		return append(dst, byte(0xC0|(v>>6)), byte(0x80|(v&0x3F)))
	case v < 0x10000:
		return append(dst, byte(0xE0|(v>>12)), byte(0x80|((v>>6)&0x3F)), byte(0x80|(v&0x3F)))
	case v < 0x200000:
		return append(dst, byte(0xF0|(v>>18)), byte(0x80|((v>>12)&0x3F)), byte(0x80|((v>>6)&0x3F)), byte(0x80|(v&0x3F)))
	case v < 0x4000000:
		return append(dst, byte(0xF8|(v>>24)), byte(0x80|((v>>18)&0x3F)), byte(0x80|((v>>12)&0x3F)), byte(0x80|((v>>6)&0x3F)), byte(0x80|(v&0x3F)))
	default:
		return append(dst, byte(0xFC|(v>>30)), byte(0x80|((v>>24)&0x3F)), byte(0x80|((v>>18)&0x3F)), byte(0x80|((v>>12)&0x3F)), byte(0x80|((v>>6)&0x3F)), byte(0x80|(v&0x3F)))
	}
}

// flacSampleRateCode 返回 RFC 9639 帧头的 4 位采样率码
// 1..11 为内置采样率；12/13/14 表示帧头末尾附加 8 位 kHz、16 位 Hz 或 16 位 10 Hz 步长；0 表示无法编码
func flacSampleRateCode(rate int) byte {
	switch rate {
	case 88200:
		return 1
	case 176400:
		return 2
	case 192000:
		return 3
	case 8000:
		return 4
	case 16000:
		return 5
	case 22050:
		return 6
	case 24000:
		return 7
	case 32000:
		return 8
	case 44100:
		return 9
	case 48000:
		return 10
	case 96000:
		return 11
	}
	if rate%1000 == 0 && rate/1000 <= 255 {
		return 12
	}
	if rate <= 65535 {
		return 13
	}
	if rate%10 == 0 && rate/10 <= 65535 {
		return 14
	}
	return 0
}

// encodeFLACVerbatim 按 RFC 9639 以 4096 样本定长块和 Verbatim 子帧编码 16-bit FLAC
// STREAMINFO 写入总帧数与原始小端 PCM 的 MD5
func encodeFLACVerbatim(audio audioPCM) ([]byte, error) {
	const blockSize = 4096
	if audio.Channels < 1 || audio.Channels > 8 {
		return nil, fmt.Errorf("flac: unsupported channels %d", audio.Channels)
	}
	if audio.SampleRate < 1 || audio.SampleRate > 655350 {
		return nil, fmt.Errorf("flac: unsupported sample rate %d", audio.SampleRate)
	}
	rateCode := flacSampleRateCode(audio.SampleRate)
	if rateCode == 0 {
		return nil, fmt.Errorf("flac: unencodable sample rate %d", audio.SampleRate)
	}
	frames := len(audio.Data) / 2 / audio.Channels
	numBlocks := (frames + blockSize - 1) / blockSize
	out := make([]byte, 0, 42+frames*audio.Channels*2+numBlocks*(16+audio.Channels))

	// fLaC 魔数 + STREAMINFO 块头（0x80 标记末元数据块且类型为 0，长度 0x22 = 34 字节）
	out = append(out, 'f', 'L', 'a', 'C', 0x80, 0x00, 0x00, 0x22)
	var si [34]byte
	binary.BigEndian.PutUint16(si[0:2], blockSize)
	binary.BigEndian.PutUint16(si[2:4], blockSize)
	// STREAMINFO[10:18] 位布局：20 位采样率 | 3 位(声道数-1) | 5 位(位深-1，15=16-bit) | 36 位总帧数
	packed := uint64(audio.SampleRate)<<44 | uint64(audio.Channels-1)<<41 | uint64(15)<<36 | (uint64(frames) & ((1 << 36) - 1))
	binary.BigEndian.PutUint64(si[10:18], packed)
	sum := md5.Sum(audio.Data[:frames*audio.Channels*2])
	copy(si[18:34], sum[:])
	out = append(out, si[:]...)

	pcm := audio.Data
	frameIndex := uint32(0)
	for start := 0; start < frames; start += blockSize {
		count := min(blockSize, frames-start)
		frameStart := len(out)
		// 帧头：0xFFF8（同步码 + 定长块策略），bsCode 0x0C=4096、0x07=尾部 16 位(count-1)，通道码 (ch-1)<<4 | 16-bit 码 (4<<1)
		var bsCode byte
		if count == blockSize {
			bsCode = 0x0C
		} else {
			bsCode = 0x07
		}
		out = append(out, 0xFF, 0xF8, (bsCode<<4)|rateCode, byte((audio.Channels-1)<<4)|(4<<1))
		out = appendFLACUTF8(out, frameIndex)
		frameIndex++
		if bsCode == 0x07 {
			out = binary.BigEndian.AppendUint16(out, uint16(count-1))
		}
		switch rateCode {
		case 12:
			out = append(out, byte(audio.SampleRate/1000))
		case 13:
			out = binary.BigEndian.AppendUint16(out, uint16(audio.SampleRate))
		case 14:
			out = binary.BigEndian.AppendUint16(out, uint16(audio.SampleRate/10))
		}
		out = append(out, flacCRC8(out[frameStart:]))

		for ch := range audio.Channels {
			// Verbatim 子帧头：类型 1（<<1）且无浪费位，随后写入大端 16-bit 样本
			out = append(out, 0x02)
			off := (start*audio.Channels + ch) * 2
			step := audio.Channels * 2
			for range count {
				out = append(out, pcm[off+1], pcm[off])
				off += step
			}
		}
		out = binary.BigEndian.AppendUint16(out, flacCRC16(out[frameStart:]))
	}
	return out, nil
}
