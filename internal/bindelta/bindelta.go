// Package bindelta 应用在线更新的二进制差分补丁
package bindelta

import (
	"encoding/binary"
	"errors"
	"fmt"

	"github.com/klauspost/compress/zstd"
)

// Magic 标识采用 zstd 压缩三流（ctrl/diff/extra）的二进制差分补丁格式
const Magic = "AISBSD01"

// Apply 将 AISBSD01 差分补丁应用到 oldData，逐字节重建目标二进制
// 格式：40 字节头（"AISBSD01" + 小端 uint64 的 newSize/ctrlLen/diffLen/extraLen）后接三段 zstd 流
// ctrl 每条 24 字节（小端 int64：addLen/copyLen/seek）；add 阶段越界基准字节视为 0 且按字节模 256 累加
// 结束时要求 newPos、diffPos、extraPos 全部恰好耗尽
func Apply(oldData, patch []byte) ([]byte, error) {
	if len(patch) < 40 || string(patch[:8]) != Magic {
		return nil, errors.New("差分补丁头部无效")
	}
	newSize := binary.LittleEndian.Uint64(patch[8:16])
	ctrlLen := binary.LittleEndian.Uint64(patch[16:24])
	diffLen := binary.LittleEndian.Uint64(patch[24:32])
	extraLen := binary.LittleEndian.Uint64(patch[32:40])
	decoder, err := zstd.NewReader(nil, zstd.WithDecoderConcurrency(1))
	if err != nil {
		return nil, err
	}
	defer decoder.Close()

	off := uint64(40)
	ctrl, err := decoder.DecodeAll(patch[off:off+ctrlLen], nil)
	if err != nil {
		return nil, fmt.Errorf("解压差分控制流: %w", err)
	}
	off += ctrlLen
	diff, err := decoder.DecodeAll(patch[off:off+diffLen], nil)
	if err != nil {
		return nil, fmt.Errorf("解压差分差值流: %w", err)
	}
	off += diffLen
	extra, err := decoder.DecodeAll(patch[off:off+extraLen], nil)
	if err != nil {
		return nil, fmt.Errorf("解压差分增量流: %w", err)
	}
	if len(ctrl)%24 != 0 {
		return nil, errors.New("差分控制流长度无效")
	}

	out := make([]byte, int(newSize))
	oldPos, newPos, diffPos, extraPos := 0, 0, 0, 0
	for cursor := 0; cursor < len(ctrl); cursor += 24 {
		addLen := int(int64(binary.LittleEndian.Uint64(ctrl[cursor : cursor+8])))
		copyLen := int(int64(binary.LittleEndian.Uint64(ctrl[cursor+8 : cursor+16])))
		seek := int(int64(binary.LittleEndian.Uint64(ctrl[cursor+16 : cursor+24])))
		if addLen < 0 || copyLen < 0 || newPos+addLen > len(out) || diffPos+addLen > len(diff) {
			return nil, errors.New("差分补丁控制记录越界")
		}
		for i := 0; i < addLen; i++ {
			var base byte
			if idx := oldPos + i; idx >= 0 && idx < len(oldData) {
				base = oldData[idx]
			}
			out[newPos+i] = base + diff[diffPos+i]
		}
		oldPos += addLen
		newPos += addLen
		diffPos += addLen

		if newPos+copyLen > len(out) || extraPos+copyLen > len(extra) {
			return nil, errors.New("差分补丁增量记录越界")
		}
		copy(out[newPos:newPos+copyLen], extra[extraPos:extraPos+copyLen])
		newPos += copyLen
		extraPos += copyLen
		oldPos += seek
	}
	if newPos != len(out) || diffPos != len(diff) || extraPos != len(extra) {
		return nil, errors.New("差分补丁未完整覆盖目标文件")
	}
	return out, nil
}
