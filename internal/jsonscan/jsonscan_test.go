package jsonscan

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"math/rand/v2"
	"strings"
	"testing"
)

func TestAppendStringMatchesStdJSON(t *testing.T) {
	cases := []string{
		"",
		"hello",
		"0123456789abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789",
		`<script>&"'\</script>`,
		"line1\nline2\r\ttab\b\f\x00\x01\x08\x0c\x1f",
		"\u2028\u2029",
		"中文与表情😀混合长前缀0123456789abcdefghijklmnopqrstuvwxyz0123456789后缀",
		string([]byte{0xff, 0xfe, 'a', 0x80, 0xc3, 0x28}),
		strings.Repeat("abcdefghij", 10) + "<" + strings.Repeat("klmnopqrst", 10),
	}
	// 全 ASCII 控制字符与可打印字符逐一比对
	var allASCII [128]byte
	for i := range allASCII {
		allASCII[i] = byte(i)
	}
	cases = append(cases, string(allASCII[:]))

	for _, tc := range cases {
		want, err := json.Marshal(tc)
		if err != nil {
			t.Fatalf("json.Marshal(%q): %v", tc, err)
		}
		got := AppendString(nil, tc)
		if !bytes.Equal(got, want) {
			t.Fatalf("AppendString(%q)\ngot:  %s\nwant: %s", tc, got, want)
		}
	}
}

func TestStringEndMatchesStdJSON(t *testing.T) {
	cases := []struct {
		raw  string
		want int
		ok   bool
	}{
		{`""`, 1, true},
		{`"abc"`, 4, true},
		{`"a\"b"`, 5, true},
		{`"a\\"`, 4, true},
		{`"a\\\"b"`, 7, true},
		{`"中文\"测试"`, len(`"中文\"测试"`) - 1, true},
		{`"unterminated`, 0, false},
		{`"trailing\"`, 0, false},
		{`"trunc\`, 0, false},
		{`"trunc\u12`, 0, false},
		{"\"trunc\xe4\xb8", 0, false},
	}
	for _, tc := range cases {
		end, ok := StringEnd([]byte(tc.raw), 1)
		if ok != tc.ok || (ok && end != tc.want) {
			t.Fatalf("StringEnd(%q) = (%d,%v), want (%d,%v)", tc.raw, end, ok, tc.want, tc.ok)
		}
		if ok {
			var parsed string
			if err := json.Unmarshal([]byte(tc.raw[:end+1]), &parsed); err != nil {
				t.Fatalf("std json rejected %q: %v", tc.raw[:end+1], err)
			}
		}
	}
}

func TestSplitArrayMatchesStdJSON(t *testing.T) {
	valid := []string{
		`[]`,
		` [ ] `,
		`[1]`,
		`["models/gemini-2.5-flash",[[[[null,"a,b\"c[d]"]],"user"]],null,{"k":[1,2]}]`,
		`[true,false,null,-42,3.14,"中文\"\\"]`,
		strings.Repeat("[", 70) + "1" + strings.Repeat("]", 70),
		`[` + strings.Repeat("9", 300) + `,-` + strings.Repeat("8", 300) + `,1.` + strings.Repeat("5", 300) + `e+9999]`,
	}
	for _, raw := range valid {
		var want []json.RawMessage
		if err := json.Unmarshal([]byte(raw), &want); err != nil {
			t.Fatalf("std json failed on %q: %v", raw, err)
		}
		got, ok := SplitArray([]byte(raw))
		if !ok {
			t.Fatalf("SplitArray(%q) returned false", raw)
		}
		if len(got) != len(want) {
			t.Fatalf("SplitArray(%q) len=%d want %d", raw, len(got), len(want))
		}
		for i := range want {
			if !bytes.Equal(bytes.TrimSpace(got[i]), bytes.TrimSpace(want[i])) {
				t.Fatalf("SplitArray(%q)[%d] = %q want %q", raw, i, got[i], want[i])
			}
		}
	}

	invalid := []string{
		``, `null`, `{}`, `[1,2`, `[1,2] extra`, `[1,]`, `[,1]`, `[1,,2]`, `[{"a":1]`, `[}]`, `["unclosed]`,
		`["mid-trunc`, `["mid-trunc\`, `["mid-trunc\"`, `["mid-trunc\u12`, `["` + strings.Repeat("x", 100),
	}
	for _, raw := range invalid {
		if _, ok := SplitArray([]byte(raw)); ok {
			t.Fatalf("SplitArray(%q) unexpectedly succeeded", raw)
		}
	}
}

func TestFirstStringMatchesStdJSON(t *testing.T) {
	cases := []struct {
		raw  string
		want string
		ok   bool
	}{
		{`["models/gemini-2.5-flash",null]`, "models/gemini-2.5-flash", true},
		{` [ "a\"b\\c\n" , 1 ] `, "a\"b\\c\n", true},
		{`["\u4e2d\u6587"]`, "中文", true},
		{`[123]`, "", false},
		{`[null]`, "", false},
		{`[]`, "", false},
		{`{"a":"b"}`, "", false},
		{`["unterminated`, "", false},
		{`["unterminated\`, "", false},
		{`["unterminated\u12`, "", false},
	}
	for _, tc := range cases {
		got, ok := FirstString([]byte(tc.raw))
		if ok != tc.ok || got != tc.want {
			t.Fatalf("FirstString(%q) = (%q,%v), want (%q,%v)", tc.raw, got, ok, tc.want, tc.ok)
		}
		if ok {
			var arr []json.RawMessage
			if err := json.Unmarshal([]byte(tc.raw), &arr); err == nil && len(arr) > 0 {
				var std string
				if err := json.Unmarshal(arr[0], &std); err != nil || std != got {
					t.Fatalf("FirstString(%q) std=%q err=%v", tc.raw, std, err)
				}
			}
		}
	}
}

func TestValidArrayMatchesStdJSON(t *testing.T) {
	pad := strings.Repeat("A", 5000)
	cases := []string{
		`[]`,
		`["` + pad + `",123,-45,true,false,null,[[]]]`,
		`["` + pad + `","line\n\"quote\"\\中文😀",0]`,
		`["` + pad + `",1.5e2,{"k":"v"}]`,
		`["` + pad + `",]`,
		`["` + pad + `",01]`,
		`["` + pad + `",-]`,
		`["` + pad + `"` + "\x01" + `"]`,
		`["` + pad + string([]byte{0xff}) + `"]`,
		`["` + pad + `中文` + string([]byte{0xff, 0xfe, 0x80}) + `\"ok"]`,
		`["` + string([]byte{0xff}) + `"]`,
		`["` + pad + `",` + string([]byte{0xff}) + `]`,
		`["` + pad + `"] trailing`,
		`["` + pad + `",tru]`,
		`["` + pad + `",fals]`,
		`["` + pad + `",nul]`,
		`["` + pad + `","\u0041"]`,
		`["` + pad + `","\x"]`,
		`[` + strings.Repeat("[", 70) + `"` + pad + `"` + strings.Repeat("]", 70) + `]`,
		// 字符串中间被截断（含尾随反斜杠、转义引号、半截 \u 转义与半截 UTF-8）
		`["` + pad,
		`["` + pad + `\`,
		`["` + pad + `\"`,
		`["` + pad + `\u12`,
		`["` + pad + "\xe4\xb8",
		`["` + pad + `","second-trunc`,
		// 超长数字（合法与非法边界，含整数、负数、前导零、超长小数与科学计数法、数字后截断）
		`[` + strings.Repeat("9", 5000) + `]`,
		`[-` + strings.Repeat("7", 5000) + `]`,
		`[0` + strings.Repeat("1", 5000) + `]`,
		`[` + strings.Repeat("1", 2500) + `.` + strings.Repeat("2", 2500) + `e+99999]`,
		`[` + strings.Repeat("1", 5000) + `.]`,
		`[` + strings.Repeat("1", 5000) + `e]`,
		`[` + strings.Repeat("1", 5000) + `e+`,
		`[` + strings.Repeat("9", 5000),
		`["` + pad + `",` + strings.Repeat("9", 300) + `,-` + strings.Repeat("8", 300) + `,0` + strings.Repeat("0", 300) + `]`,
	}
	for _, raw := range cases {
		b := []byte(raw)
		if got, want := ValidArray(b), json.Valid(b); got != want {
			t.Fatalf("ValidArray mismatch len=%d: got=%v want=%v prefix=%q", len(b), got, want, raw[:min(len(raw), 40)])
		}
	}
}

func TestValidArrayHTMLCharsAndBoundariesMatchStdJSON(t *testing.T) {
	// 覆盖 < > & 及全部 0x00..0xff 字节出现在 >=4096 大数组字符串内（合法与非法均与 encoding/json 一致且必终止）
	for _, ch := range []string{"<", ">", "&", "<svg><path d=\"M0 0\"/>&amp;</svg>", "a<b>c&d"} {
		for _, totalLen := range []int{4095, 4096, 4097, 5050} {
			prefix := `["`
			suffix := ch + `"]`
			padLen := max(totalLen-len(prefix)-len(suffix), 0)
			raw := []byte(prefix + strings.Repeat("A", padLen) + suffix)
			if got, want := ValidArray(raw), json.Valid(raw); got != want {
				t.Fatalf("ch=%q len=%d: got=%v want=%v", ch, len(raw), got, want)
			}
		}
	}
	for bVal := 0; bVal < 256; bVal++ {
		raw := make([]byte, 0, 4120)
		raw = append(raw, `["`...)
		raw = append(raw, bytes.Repeat([]byte{'A'}, 4100)...)
		raw = append(raw, byte(bVal))
		raw = append(raw, `"]`...)
		if got, want := ValidArray(raw), json.Valid(raw); got != want {
			t.Fatalf("byte 0x%02x in large array string: got=%v want=%v", bVal, got, want)
		}
	}

	// 16/32 字节边界附近的引号、反斜杠、HTML 字符与多字节 UTF-8
	tokens := []string{`<`, `>`, `&`, `\"`, `\\`, `\\\"`, `\\\\`, `\n`, `\t`, `\u003c`, "中文", "😀", "\x00", "\x1f"}
	for _, offset := range []int{0, 14, 15, 16, 17, 30, 31, 32, 33, 62, 63, 64, 4090, 4094, 4095, 4096, 4097} {
		for _, tok := range tokens {
			tailPad := max(4100-offset, 16)
			raw := []byte(`["` + strings.Repeat("A", offset) + tok + strings.Repeat("B", tailPad) + `"]`)
			if got, want := ValidArray(raw), json.Valid(raw); got != want {
				t.Fatalf("offset=%d tok=%q len=%d: got=%v want=%v", offset, tok, len(raw), got, want)
			}
		}
	}
}

func TestScannersBoundaryParityWithStdJSON(t *testing.T) {
	// 同一组刁钻输入覆盖 StringEnd、SplitArrayAppend、ExtractLargeBase64Field、AppendString
	b64Raw := make([]byte, 96)
	for i := range b64Raw {
		b64Raw[i] = byte(i*13 + 5)
	}
	b64 := base64.StdEncoding.EncodeToString(b64Raw)

	trickyPayloads := []string{
		`<div class="x">&amp;</div>`,
		`a<b & c>d`,
		`quote\"and\\slash\\\"end\\`,
		`中文与😀混合<tag>&\n\t\r\"\\`,
		strings.Repeat("A", 15) + `\"` + strings.Repeat("B", 16) + `\\` + strings.Repeat("C", 31) + `<>&`,
		strings.Repeat("x", 32) + `\"` + strings.Repeat("y", 32) + `<>&` + "中😀",
	}
	for _, targetLen := range []int{4095, 4096, 4097} {
		for _, p := range trickyPayloads {
			// 构造合法 JSON 字符串（用 json.Marshal 做参考标准，同时测试字面 < > & 未转义的合法 JSON）
			var literal strings.Builder
			literal.WriteByte('"')
			literal.WriteString(p)
			if need := targetLen - literal.Len() - 4; need > 0 {
				literal.WriteString(strings.Repeat("Z", need))
			}
			literal.WriteByte('"')
			rawStr := []byte(literal.String())
			if !json.Valid(rawStr) {
				// 跳过本身含未转义引号的样本，仅测合法 JSON 字符串
				rawStr, _ = json.Marshal(p + strings.Repeat("Z", max(targetLen-len(p)-4, 0)))
			}

			// 1. StringEnd 对拍
			end, ok := StringEnd(rawStr, 1)
			if !ok || end != len(rawStr)-1 {
				t.Fatalf("StringEnd len=%d p=%q: got=(%d,%v) want=(%d,true)", len(rawStr), p, end, ok, len(rawStr)-1)
			}

			// 2. SplitArrayAppend 对拍
			arrRaw := []byte("[" + string(rawStr) + `,["<>&\"\\",123,null,true]]`)
			var stdArr []json.RawMessage
			if err := json.Unmarshal(arrRaw, &stdArr); err != nil {
				t.Fatalf("std Unmarshal arr: %v", err)
			}
			gotArr, ok := SplitArrayAppend(arrRaw, nil)
			if !ok || len(gotArr) != len(stdArr) {
				t.Fatalf("SplitArrayAppend len=%d: ok=%v got=%d want=%d", len(arrRaw), ok, len(gotArr), len(stdArr))
			}
			for i := range stdArr {
				if !bytes.Equal(bytes.TrimSpace(gotArr[i]), bytes.TrimSpace(stdArr[i])) {
					t.Fatalf("SplitArrayAppend[%d] mismatch", i)
				}
			}

			// 3. ExtractLargeBase64Field 对拍
			objRaw := []byte(`{"text":` + string(rawStr) + `,"html":"<a href=\"https://x?a=1&b=2\">中文😀</a>","data":"` + b64 + `"}`)
			stripped, blobs, ok := ExtractLargeBase64Field(objRaw, "data", 64, `"__m_`)
			if !ok || len(blobs) != 1 || string(blobs[0]) != b64 || !json.Valid(stripped) {
				t.Fatalf("ExtractLargeBase64Field len=%d: ok=%v blobs=%d valid=%v", len(objRaw), ok, len(blobs), json.Valid(stripped))
			}
			var stdObj, gotObj map[string]string
			if err := json.Unmarshal(objRaw, &stdObj); err != nil {
				t.Fatalf("std unmarshal obj: %v", err)
			}
			if err := json.Unmarshal(stripped, &gotObj); err != nil {
				t.Fatalf("unmarshal stripped: %v", err)
			}
			if gotObj["text"] != stdObj["text"] || gotObj["html"] != stdObj["html"] || gotObj["data"] != "__m_0__" {
				t.Fatalf("ExtractLargeBase64Field corrupted fields: got=%+v", gotObj)
			}

			// 4. AppendString 对拍
			wantEnc, err := json.Marshal(stdObj["text"])
			if err != nil {
				t.Fatal(err)
			}
			if gotEnc := AppendString(nil, stdObj["text"]); !bytes.Equal(gotEnc, wantEnc) {
				t.Fatalf("AppendString mismatch len=%d", len(stdObj["text"]))
			}
		}
	}

	// 引号与反斜杠恰好落在 16/32 字节边界的 StringEnd / SplitArrayAppend 对拍
	for _, boundary := range []int{15, 16, 17, 31, 32, 33, 63, 64} {
		for _, tail := range []string{`\"a"`, `\\"`, `\\\"b"`, `\\\\"`, `<>&"`} {
			raw := []byte(`["` + strings.Repeat("A", boundary) + tail + `]`)
			var stdArr []json.RawMessage
			stdErr := json.Unmarshal(raw, &stdArr)
			gotArr, ok := SplitArrayAppend(raw, nil)
			if (stdErr == nil) != ok {
				t.Fatalf("boundary=%d tail=%q: SplitArray ok=%v stdErr=%v", boundary, tail, ok, stdErr)
			}
			if ok && (len(gotArr) != 1 || !bytes.Equal(gotArr[0], stdArr[0])) {
				t.Fatalf("boundary=%d tail=%q: got=%q want=%q", boundary, tail, gotArr, stdArr)
			}
		}
	}
}

func TestExtractLargeBase64Field(t *testing.T) {
	raw := make([]byte, 200)
	for i := range raw {
		raw[i] = byte(i*17 + 3)
	}
	b64 := base64.StdEncoding.EncodeToString(raw)

	// 正常摘出并保持零拷贝切片与 JSON 有效
	body := []byte(`{"contents":[{"parts":[{"text":"hi \"data\":\"` + b64 + `\""},{"inlineData":{"mimeType":"image/png","data":"` + b64 + `"}}]}]}`)
	stripped, blobs, ok := ExtractLargeBase64Field(body, "data", 64, `"__m_`)
	if !ok || len(blobs) != 1 || string(blobs[0]) != b64 {
		t.Fatalf("unexpected extract: ok=%v len=%d", ok, len(blobs))
	}
	if !json.Valid(stripped) {
		t.Fatalf("stripped JSON invalid: %s", stripped)
	}
	// text 里的转义 "data":"..." 不得被误摘
	var parsed map[string]any
	if err := json.Unmarshal(stripped, &parsed); err != nil {
		t.Fatalf("unmarshal stripped: %v", err)
	}
	parts := parsed["contents"].([]any)[0].(map[string]any)["parts"].([]any)
	wantText := `hi "data":"` + b64 + `"`
	if got := parts[0].(map[string]any)["text"].(string); got != wantText {
		t.Fatalf("text corrupted: got=%q want=%q", got, wantText)
	}
	if got := parts[1].(map[string]any)["inlineData"].(map[string]any)["data"].(string); got != "__m_0__" {
		t.Fatalf("placeholder mismatch: got=%q", got)
	}

	// 占位符冲突回退 false
	collide := []byte(`{"text":"__m_0__","data":"` + b64 + `"}`)
	if _, _, ok := ExtractLargeBase64Field(collide, "data", 64, `"__m_`); ok {
		t.Fatal("expected false on marker collision")
	}

	// 字符串中间被截断时返回 false
	for _, truncated := range [][]byte{
		[]byte(`{"data":"` + b64[:100]),
		[]byte(`{"data":"` + b64 + `","tail":"unterminated`),
		[]byte(`{"data":"` + b64 + `","tail":"unterminated\`),
	} {
		if _, _, ok := ExtractLargeBase64Field(truncated, "data", 64, `"__m_`); ok {
			t.Fatalf("expected false on truncated JSON len=%d", len(truncated))
		}
	}
}

// TestStringMatchesStdJSON 随机拼接各类字符与转义，核对字符串解码与 encoding/json 相同
func TestStringMatchesStdJSON(t *testing.T) {
	pieces := []string{
		"a", "中文", "é", "😀", "\u2028", "\xff", "\xe4\xb8", "\xed\xa0\x80", "\x7f", "<&>",
		`\n`, `\b\f\r\t`, `\\`, `\"`, `\/`, `\u0000`, `\u4e2d`, `\ud83d\ude00`, `\ud83d`, `\ude00`, `\ud83dx`, `\ud83d\u0041`, `\ud83d\ud83d\ude00`,
	}
	random := rand.New(rand.NewPCG(1, 2))
	for range 20000 {
		raw := []byte{'"'}
		for range random.IntN(8) {
			raw = append(raw, pieces[random.IntN(len(pieces))]...)
		}
		raw = append(raw, '"')
		var want string
		if err := json.Unmarshal(raw, &want); err != nil {
			t.Fatalf("%q: %v", raw, err)
		}
		if got, ok := String(raw); !ok || got != want {
			t.Fatalf("String(%q) = %q，encoding/json 为 %q", raw, got, want)
		}
	}
}
