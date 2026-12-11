package aistudio

import (
	"bytes"
	"encoding/json"

	"github.com/Mag1cFall/AIStudio2API/internal/base64simd"
)

// decodeInlineMedia 解码 [mime, base64] 形态的内联媒体；无 JSON 转义时跳过解转义直接解码
func decodeInlineMedia(raw json.RawMessage, path string, evidence json.RawMessage) (Blob, error) {
	var fields [4]json.RawMessage
	values, err := splitArray(raw, path, evidence, fields[:0])
	if err != nil {
		return Blob{}, withMethod(err, "GenerateContent")
	}
	if len(values) < 2 {
		return Blob{}, &ProtocolEvidenceError{Method: "GenerateContent", Path: path, Detail: "inline media 字段不足", Raw: cloneEvidence(raw, evidence)}
	}
	mime, err := rawString(values[0], path+"[0]", raw)
	if err != nil {
		return Blob{}, withMethod(err, "GenerateContent")
	}
	b64Raw := bytes.TrimSpace(values[1])
	var src []byte
	if len(b64Raw) >= 2 && b64Raw[0] == '"' && b64Raw[len(b64Raw)-1] == '"' {
		inner := b64Raw[1 : len(b64Raw)-1]
		if base64simd.ScanJSONSafeASCIIBytes(inner) == len(inner) {
			src = inner
		}
	}
	if src == nil {
		encoded, err := rawString(values[1], path+"[1]", raw)
		if err != nil {
			return Blob{}, withMethod(err, "GenerateContent")
		}
		src = []byte(encoded)
	}
	dst := make([]byte, base64simd.DecodedLen(len(src)))
	n, err := base64simd.Decode(dst, src)
	if err != nil {
		return Blob{}, &ProtocolEvidenceError{Method: "GenerateContent", Path: path + "[1]", Detail: "inline media 不是有效 Base64", Raw: cloneEvidence(raw, evidence)}
	}
	return Blob{MIME: mime, Data: dst[:n]}, nil
}
