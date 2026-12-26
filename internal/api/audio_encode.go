package api

import (
	"bytes"
	"cmp"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"math"
	"math/bits"
	"mime"
	"strconv"
	"strings"

	"github.com/thesyncim/gopus"
	"github.com/thesyncim/gopus/container/ogg"
	aacpcm "github.com/tphakala/go-aac/pcm"
	mp3 "github.com/tphakala/go-mp3"
	mp3pcm "github.com/tphakala/go-mp3/pcm"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/resample"
)

// audioPCM 表示 16-bit 小端交错 PCM 及其采样率与声道数
type audioPCM struct {
	Data       []byte
	SampleRate int
	Channels   int
}

// audioOutput 表示目标编码、采样率与码率，采样率为零时沿用源音频，码率为零时使用编码器默认值
type audioOutput struct {
	Format     string
	SampleRate int
	BitRate    int
}

// 音频输出采样率范围（Hz），0 表示沿用源音频采样率
const (
	minAudioSampleRate = 8000
	maxAudioSampleRate = 192000
)

func validateAudioFormat(sampleRate, bitRate int) error {
	if sampleRate < 0 || sampleRate > 0 && (sampleRate < minAudioSampleRate || sampleRate > maxAudioSampleRate) {
		return fmt.Errorf("sample_rate must be 0 or between %d and %d", minAudioSampleRate, maxAudioSampleRate)
	}
	if bitRate < 0 {
		return fmt.Errorf("bit_rate must not be negative")
	}
	return nil
}

// mp3SampleRates 为 MPEG-1 Layer III 编码器接受的输入采样率
var mp3SampleRates = []int{32000, 44100, 48000}

// mp3BitRates 为 MPEG-1 Layer III 支持的 CBR 码率（bps）
var mp3BitRates = []int{32000, 40000, 48000, 56000, 64000, 80000, 96000, 112000, 128000, 160000, 192000, 224000, 256000, 320000}

// aacSampleRates 为 AAC-LC 编码器接受的输入采样率
var aacSampleRates = []int{44100, 48000}

// opusSampleRates 为 Opus 编码器接受的输入采样率
var opusSampleRates = []int{8000, 12000, 16000, 24000, 48000}

// mediaPCM 解析上游 audio/l16、PCM16 WAV 或解码 MP3 音频
func mediaPCM(media aistudio.Blob) (audioPCM, error) {
	baseType, parameters, err := mime.ParseMediaType(media.MIME)
	if err != nil {
		return audioPCM{}, fmt.Errorf("AI Studio returned invalid audio MIME %q", media.MIME)
	}
	if baseType == "audio/mpeg" {
		data, info, err := mp3pcm.DecodeInterleaved(bytes.NewReader(media.Data))
		if err != nil {
			return audioPCM{}, fmt.Errorf("AI Studio returned undecodable MP3 audio: %w", err)
		}
		return audioPCM{Data: data, SampleRate: info.SampleRate, Channels: info.Channels}, nil
	}
	if baseType == "audio/wav" || baseType == "audio/x-wav" {
		if media, err = wavPCM(media); err != nil {
			return audioPCM{}, err
		}
		baseType, parameters, _ = mime.ParseMediaType(media.MIME)
	}
	if baseType != "audio/l16" {
		return audioPCM{}, fmt.Errorf("AI Studio returned %s, which is not PCM audio", media.MIME)
	}
	rate, err := strconv.Atoi(parameters["rate"])
	if err != nil || rate <= 0 {
		return audioPCM{}, fmt.Errorf("AI Studio audio MIME is missing a valid rate")
	}
	channels := 1
	if value := parameters["channels"]; value != "" {
		if channels, err = strconv.Atoi(value); err != nil || channels <= 0 {
			return audioPCM{}, fmt.Errorf("AI Studio audio MIME has invalid channels")
		}
	}
	return audioPCM{Data: media.Data, SampleRate: rate, Channels: channels}, nil
}

// encodeAudio 把 PCM 重采样到目标或编码器支持的采样率后编码，返回编码数据与编码时的 PCM 参数
func encodeAudio(audio audioPCM, output audioOutput) ([]byte, audioPCM, error) {
	stream, err := newAudioStream(audio, output)
	if err != nil {
		return nil, audioPCM{}, err
	}
	data, err := stream.write(audio.Data, true)
	return data, audioPCM{SampleRate: stream.rate, Channels: audio.Channels}, err
}

// audioStream 边收边编码一段 PCM，各次 write 的输出拼接后与 encodeAudio 整段编码相同
type audioStream struct {
	// rate 是编码时的采样率，与源相同时 resampler 为 nil
	rate      int
	resampler *resample.Stream
	encode    audioEncoder
	// frame 是一个采样帧的字节数，rest 是上次写入末尾不足一帧的字节
	frame int
	rest  []byte
}

// audioEncoder 编码新到的 PCM 并返回已能确定的编码字节，last 为真时写出剩余部分；返回值在下次调用前有效
type audioEncoder func(pcm []byte, last bool) ([]byte, error)

// newAudioStream 返回把 audio 采样率与声道数的 PCM 编码为 output 的编码器，不读取 audio.Data
func newAudioStream(audio audioPCM, output audioOutput) (*audioStream, error) {
	if err := validateAudioFormat(output.SampleRate, output.BitRate); err != nil {
		return nil, err
	}
	if audio.Channels <= 0 {
		return nil, fmt.Errorf("audio channels %d must be positive", audio.Channels)
	}
	if audio.SampleRate <= 0 {
		return nil, fmt.Errorf("source audio sample_rate %d must be positive", audio.SampleRate)
	}
	rate := cmp.Or(output.SampleRate, audio.SampleRate)
	switch output.Format {
	case "mp3":
		rate = supportedSampleRate(rate, mp3SampleRates)
	case "aac":
		rate = supportedSampleRate(rate, aacSampleRates)
	case "opus":
		rate = supportedSampleRate(rate, opusSampleRates)
	}
	stream := &audioStream{rate: rate, frame: 2 * audio.Channels}
	if rate != audio.SampleRate {
		if audio.SampleRate < minAudioSampleRate || audio.SampleRate > maxAudioSampleRate {
			return nil, fmt.Errorf("source audio sample_rate %d must be between %d and %d", audio.SampleRate, minAudioSampleRate, maxAudioSampleRate)
		}
		stream.resampler = resample.NewStream(audio.Channels, audio.SampleRate, rate)
	}
	var err error
	switch output.Format {
	case "pcm":
		stream.encode = func(pcm []byte, _ bool) ([]byte, error) { return pcm, nil }
	case "mp3":
		stream.encode, err = mp3Encoder(rate, audio.Channels, output.BitRate)
	case "aac":
		stream.encode, err = aacEncoder(rate, audio.Channels, output.BitRate)
	case "opus":
		stream.encode, err = oggOpusEncoder(rate, audio.Channels, output.BitRate)
	case "flac":
		stream.encode = flacEncoder(rate, audio.Channels)
	case "alaw":
		stream.encode = func(pcm []byte, _ bool) ([]byte, error) { return encodeAlaw(pcm), nil }
	case "mulaw":
		stream.encode = func(pcm []byte, _ bool) ([]byte, error) { return encodeUlaw(pcm), nil }
	}
	return stream, err
}

// write 编码新到的 PCM，last 为真时写出剩余部分；返回值在下次调用前有效
func (stream *audioStream) write(pcm []byte, last bool) ([]byte, error) {
	if len(stream.rest) > 0 {
		pcm = append(stream.rest, pcm...)
	}
	whole := len(pcm) - len(pcm)%stream.frame
	stream.rest = bytes.Clone(pcm[whole:])
	pcm = pcm[:whole]
	if stream.resampler != nil {
		pcm = stream.resampler.Write(pcm, last)
	}
	return stream.encode(pcm, last)
}

// eachFrame 把 pending 与新到的 pcm 依次按 size 字节交给 encode，不足一帧的留在 pending，last 为真时也交出
func eachFrame(pending *[]byte, pcm []byte, size int, last bool, encode func([]byte) error) error {
	if len(*pending) > 0 {
		pcm = append(*pending, pcm...)
	}
	for len(pcm) >= size || last && len(pcm) > 0 {
		count := min(size, len(pcm))
		if err := encode(pcm[:count]); err != nil {
			return err
		}
		pcm = pcm[count:]
	}
	*pending = bytes.Clone(pcm)
	return nil
}

// supportedSampleRate 返回升序 rates 中不低于目标的最小采样率，超出上限时返回最高采样率
func supportedSampleRate(rate int, rates []int) int {
	for _, value := range rates {
		if value >= rate {
			return value
		}
	}
	return rates[len(rates)-1]
}

const mp3DefaultBitRate = 192000

// mp3Encoder 以最接近目标码率的 CBR 码率编码 MPEG-1 Layer III，码率为零时使用 mp3DefaultBitRate
func mp3Encoder(rate, channels, bitRate int) (audioEncoder, error) {
	if bitRate == 0 {
		bitRate = mp3DefaultBitRate
	}
	nearest := mp3BitRates[0]
	for _, value := range mp3BitRates {
		if math.Abs(float64(value-bitRate)) < math.Abs(float64(nearest-bitRate)) {
			nearest = value
		}
	}
	encoder, err := mp3.NewEncoder(mp3.EncoderConfig{SampleRate: rate, Channels: channels, Bitrate: nearest})
	if err != nil {
		return nil, err
	}
	buffers := make([][]float32, channels)
	planar := make([][]float32, channels)
	for channel := range buffers {
		buffers[channel] = make([]float32, mp3.FrameSize)
	}
	var pending []byte
	return func(pcm []byte, last bool) ([]byte, error) {
		var output []byte
		err := eachFrame(&pending, pcm, mp3.FrameSize*2*channels, last, func(frame []byte) (err error) {
			count := len(frame) / 2 / channels
			for channel := range planar {
				planar[channel] = buffers[channel][:count]
				for index := range count {
					planar[channel][index] = float32(int16(binary.LittleEndian.Uint16(frame[(index*channels+channel)*2:]))) / 32768
				}
			}
			output, err = encoder.EncodeFrame(output, planar)
			return err
		})
		if err != nil || !last {
			return output, err
		}
		return encoder.EncodeFrame(output, nil)
	}, nil
}

// aacEncoder 编码 ADTS 封装的 AAC-LC，码率为零时使用编码器默认值
func aacEncoder(rate, channels, bitRate int) (audioEncoder, error) {
	var output bytes.Buffer
	encoder, err := aacpcm.NewEncoder(&output, aacpcm.Config{SampleRate: rate, BitDepth: 16, Channels: channels, Bitrate: bitRate})
	if err != nil {
		return nil, err
	}
	return func(pcm []byte, last bool) ([]byte, error) {
		output.Reset()
		_, err := encoder.Write(pcm)
		if err == nil && last {
			err = encoder.Close()
		}
		return output.Bytes(), err
	}, nil
}

// oggOpusEncoder 以 20 ms 帧编码 Ogg Opus
// granule 按 RFC 7845 折算为 48 kHz 采样数，pre-skip 取编码器前瞻，末页 granule 截去末尾补零静音
func oggOpusEncoder(rate, channels, bitRate int) (audioEncoder, error) {
	encoder, err := gopus.NewEncoder(gopus.EncoderConfig{SampleRate: rate, Channels: channels, Application: gopus.ApplicationAudio})
	if err != nil {
		return nil, err
	}
	if bitRate > 0 {
		if err := encoder.SetBitrate(bitRate); err != nil {
			return nil, err
		}
	}
	scale := 48000 / rate
	preSkip := encoder.Lookahead() * scale
	// output 起初只有两个文件头页，随第一次输出写出
	var output bytes.Buffer
	writer, err := ogg.NewWriterWithConfig(&output, ogg.WriterConfig{
		SampleRate: uint32(rate), Channels: uint8(channels), PreSkip: uint16(preSkip), StreamCount: 1, CoupledCount: uint8(channels - 1),
	})
	if err != nil {
		return nil, err
	}
	frameSize := rate / 50
	frame := make([]int16, frameSize*channels)
	packet := make([]byte, 4000)
	var pending []byte
	opened, samples, granule := false, 0, 0
	// encodeFrame 编码 pcm 与其后补齐一帧的静音，duration 为计入 granule 的 48 kHz 采样数
	encodeFrame := func(pcm []byte, duration int) error {
		clear(frame)
		for index := range len(pcm) / 2 {
			frame[index] = int16(binary.LittleEndian.Uint16(pcm[index*2:]))
		}
		count, err := encoder.EncodeInt16(frame, packet)
		if err != nil {
			return err
		}
		granule += duration
		return writer.WritePacket(packet[:count], duration)
	}
	return func(pcm []byte, last bool) ([]byte, error) {
		if opened {
			output.Reset()
		}
		opened = true
		samples += len(pcm) / 2 / channels
		err := eachFrame(&pending, pcm, len(frame)*2, false, func(data []byte) error { return encodeFrame(data, frameSize*scale) })
		if err != nil || !last {
			return output.Bytes(), err
		}
		for end := preSkip + samples*scale; granule < end; pending = nil {
			if err := encodeFrame(pending, min(frameSize*scale, end-granule)); err != nil {
				return nil, err
			}
		}
		err = writer.Close()
		return output.Bytes(), err
	}, nil
}

// flacEncoder 收齐整段后编码 FLAC，文件头含总采样数与 PCM 摘要
func flacEncoder(rate, channels int) audioEncoder {
	var audio []byte
	return func(pcm []byte, last bool) ([]byte, error) {
		if !last {
			audio = append(audio, pcm...)
			return nil, nil
		}
		if len(audio) > 0 {
			pcm = append(audio, pcm...)
		}
		return encodeFLACVerbatim(audioPCM{Data: pcm, SampleRate: rate, Channels: channels})
	}
}

// speechEncoder 把上游逐块到达的音频转为 format，各次输出拼接后与收齐后经 encodeSpeechResponse 转换相同
type speechEncoder struct {
	format string
	// contentType 是输出的 MIME，首次有输出时已确定
	contentType string
	// mime 是首块的 MIME，stream 为 nil 时原样输出
	mime   string
	stream *audioStream
	// whole 表示须收齐才能转换，此前的音频在 audio 中
	whole bool
	audio []byte
	// carry 是上次 Base64 输出后余下的不足 12 个字节
	carry []byte
}

// streams 判断格式能否边收边输出：WAV 与 FLAC 的文件头含整段长度
func (encoder *speechEncoder) streams() bool {
	return encoder.format != "wav" && encoder.format != "flac"
}

// write 收入一块上游音频并返回已能确定的输出，返回值在下次调用前有效
func (encoder *speechEncoder) write(media aistudio.Blob) ([]byte, error) {
	if lower := strings.ToLower(media.MIME); strings.HasPrefix(lower, "audio/wav") || strings.HasPrefix(lower, "audio/x-wav") {
		var err error
		if media, err = wavPCM(media); err != nil {
			return nil, err
		}
	}
	data := media.Bytes()
	if len(data) == 0 {
		return nil, nil
	}
	if encoder.mime == "" {
		encoder.mime = media.MIME
		baseType, _, err := mime.ParseMediaType(media.MIME)
		if err != nil {
			return nil, fmt.Errorf("AI Studio returned invalid audio MIME %q", media.MIME)
		}
		switch {
		case encoder.format == "pcm" && baseType != "audio/mpeg":
			encoder.contentType = media.MIME
		case encoder.format == "mp3" && baseType == "audio/mpeg":
			encoder.contentType = baseType
		case encoder.format == "wav" || baseType == "audio/mpeg":
			encoder.whole = true
		default:
			encoder.contentType = audioContentTypes[encoder.format]
			source, err := mediaPCM(aistudio.Blob{MIME: media.MIME})
			if err == nil {
				encoder.stream, err = newAudioStream(source, audioOutput{Format: encoder.format})
			}
			if err != nil {
				return nil, err
			}
		}
	}
	switch {
	case encoder.mime != media.MIME:
		return nil, fmt.Errorf("AI Studio returned multiple audio formats")
	case encoder.whole:
		encoder.audio = append(encoder.audio, data...)
		return nil, nil
	case encoder.stream == nil:
		return data, nil
	}
	return encoder.stream.write(data, false)
}

// close 返回剩余的输出，一块音频都没有收到时返回错误
func (encoder *speechEncoder) close() (data []byte, err error) {
	switch {
	case encoder.mime == "":
		return nil, fmt.Errorf("AI Studio did not return audio")
	case encoder.whole:
		data, encoder.contentType, err = encodeSpeechResponse(aistudio.Blob{MIME: encoder.mime, Data: encoder.audio}, encoder.format)
	case encoder.stream != nil:
		data, err = encoder.stream.write(nil, true)
	}
	return data, err
}

// writeBase64 与 write 相同，输出以 Base64 返回，每次为 12 字节的整数倍：可以直接拼接后解码，PCM 也可以逐次解码为完整的 16 位采样
func (encoder *speechEncoder) writeBase64(media aistudio.Blob) (string, error) {
	data, err := encoder.write(media)
	data = append(encoder.carry, data...)
	whole := len(data) - len(data)%12
	encoder.carry = bytes.Clone(data[whole:])
	return base64.StdEncoding.EncodeToString(data[:whole]), err
}

// closeBase64 以 Base64 返回剩余的输出
func (encoder *speechEncoder) closeBase64() (string, error) {
	data, err := encoder.close()
	return base64.StdEncoding.EncodeToString(append(encoder.carry, data...)), err
}

// audioContentTypes 为 OpenAI Speech 中需要转码的 response_format 对应的 Content-Type
var audioContentTypes = map[string]string{"mp3": "audio/mpeg", "opus": "audio/opus", "aac": "audio/aac", "flac": "audio/flac"}

// encodeAlaw 按 ITU-T G.711 A-law 把 16-bit 小端 PCM 编码为每样本 1 字节
func encodeAlaw(pcm []byte) []byte {
	out := make([]byte, len(pcm)>>1)
	for i := 0; i+1 < len(pcm); i += 2 {
		frame := int16(binary.LittleEndian.Uint16(pcm[i:]))
		sign := ((^frame) >> 8) & 0x80
		if sign == 0 {
			frame = ^frame
		}
		compressed := frame >> 4
		if compressed > 15 {
			seg := int16(12 - bits.LeadingZeros16(uint16(compressed)))
			compressed >>= seg - 1
			compressed -= 16
			compressed += seg << 4
		}
		out[i>>1] = uint8((sign | compressed) ^ 0x0055)
	}
	return out
}

// encodeUlaw 按 ITU-T G.711 μ-law 把 16-bit 小端 PCM 编码为每样本 1 字节
func encodeUlaw(pcm []byte) []byte {
	const (
		ulawBias = 33
		ulawClip = 0x1FFF
	)
	out := make([]byte, len(pcm)>>1)
	for i := 0; i+1 < len(pcm); i += 2 {
		frame := int16(binary.LittleEndian.Uint16(pcm[i:]))
		sign := ((^frame) >> 8) & 0x80
		if sign == 0 {
			frame = ^frame
		}
		frame = (frame >> 2) + ulawBias
		if frame > ulawClip {
			frame = ulawClip
		}
		seg := int16(16 - bits.LeadingZeros16(uint16(frame>>5)))
		lowNibble := 0x000F - ((frame >> seg) & 0x000F)
		out[i>>1] = uint8(sign | ((8 - seg) << 4) | lowNibble)
	}
	return out
}
