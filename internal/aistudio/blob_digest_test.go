package aistudio

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/camoufoxnative"
)

func TestBindingDigestMatchesSpecSHA256(t *testing.T) {
	imgBytes := make([]byte, 70*1024+7)
	for i := range imgBytes {
		imgBytes[i] = byte(i*131 + 17)
	}
	b64Str := base64.StdEncoding.EncodeToString(imgBytes)
	rawB64 := []byte(b64Str)

	cases := []struct {
		name     string
		contents []Content
		expected string
	}{
		{
			name: "mixed_parts_normal_blob",
			contents: []Content{
				{Role: "user", Parts: []Part{{Text: "hello"}, {InlineData: NewBlob("image/png", imgBytes)}, {File: &FileRef{ID: "file_123"}}}},
				{Role: "model", Parts: []Part{{Text: "world <tag> & 日本語"}}},
			},
			expected: "hello " + b64Str + " file_123 world <tag> & 日本語",
		},
		{
			name: "mixed_parts_cached_raw_base64",
			contents: []Content{
				{Role: "user", Parts: []Part{{Text: "prefix"}, {InlineData: NewBlobWithBase64("image/png", imgBytes, rawB64)}, {Text: "suffix"}}},
			},
			expected: "prefix " + b64Str + " suffix",
		},
		{
			name: "empty_text_and_file_parts",
			contents: []Content{
				{Role: "user", Parts: []Part{{Text: ""}, {InlineData: NewBlob("audio/wav", nil)}, {File: &FileRef{ID: "f1"}}}},
			},
			expected: "  f1",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			wantSum := sha256.Sum256([]byte(tc.expected))
			want := hex.EncodeToString(wantSum[:])
			got, err := bindingDigest(tc.contents)
			if err != nil {
				t.Fatalf("bindingDigest: %v", err)
			}
			if got != want {
				t.Fatalf("bindingDigest mismatch:\ngot  %s\nwant %s", got, want)
			}
		})
	}
}

func TestMarshalWAAArrayMatchesStdJSONEncoder(t *testing.T) {
	payload := make([]byte, 5000)
	for i := range payload {
		payload[i] = byte(i*37 + 5)
	}
	rawB64 := []byte(base64.StdEncoding.EncodeToString(payload))
	special := "ascii <script>&\"\\ \n\r\t \x00\x1f \u2028\u2029 中文😀 " + string([]byte{0xff, 0xfe}) + " long-safe-ascii-segment-0123456789abcdefghijklmnopqrstuvwxyz0123456789"
	value := []any{
		"models/gemini-2.5-pro",
		[]any{
			[]any{
				[]any{
					[]any{nil, special},
					[]any{nil, nil, []any{"image/png", BlobBase64JSON{blob: NewBlob("image/png", payload)}}},
					[]any{nil, nil, []any{"image/jpeg", BlobBase64JSON{blob: NewBlobWithBase64("image/jpeg", payload, rawB64)}}},
					[]any{nil, nil, []any{"image/webp", BlobBase64JSON{blob: NewLazyBlob("image/webp", rawB64)}}},
					[]any{nil, nil, []any{"application/octet-stream", payload}},
				},
				"user",
			},
		},
		nil,
		[]any{true, false, int(0), int64(-42), float64(0.75), nil},
		nil,
	}

	var wantBuf bytes.Buffer
	enc := json.NewEncoder(&wantBuf)
	if err := enc.Encode(value); err != nil {
		t.Fatalf("std json.Encoder: %v", err)
	}
	want := bytes.TrimSuffix(wantBuf.Bytes(), []byte("\n"))

	got, proofAt, err := marshalWAAArray(value, 5)
	if err != nil {
		t.Fatalf("marshalWAAArray: %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("marshalWAAArray mismatch:\ngot  len=%d\nwant len=%d", len(got), len(want))
	}
	if proofAt <= 0 || !bytes.HasPrefix(got[proofAt:], []byte("null")) {
		t.Fatalf("invalid proofAt=%d", proofAt)
	}

	// 验证零拷贝分段写出 + proof 替换与单块字节完全一致
	parts, proofPart, err := marshalWAAArrayParts(value, 5)
	if err != nil {
		t.Fatalf("marshalWAAArrayParts: %v", err)
	}
	pbSingle := newProtectedBody(got, proofAt, "proof-token-xyz")
	pbParts := newProtectedBodyFromRequest(ProtectedRequest{BodyParts: parts, ProofPart: proofPart, Proof: "proof-token-xyz"})
	if pbParts.Len() != pbSingle.Len() || !bytes.Equal(pbParts.Bytes(), pbSingle.Bytes()) {
		t.Fatalf("protectedBody parts mismatch: len=%d want=%d", pbParts.Len(), pbSingle.Len())
	}
	// 验证 NewLazyBlob 的 SHA256 与原始字节一致，且 Bytes 按需解码正确
	lazy := NewLazyBlob("image/png", rawB64)
	if lazy.Size() != len(payload) || lazy.Empty() {
		t.Fatalf("lazy size=%d want %d", lazy.Size(), len(payload))
	}
	if lazy.SHA256() != sha256.Sum256(payload) {
		t.Fatal("lazy SHA256 mismatch")
	}
	if !bytes.Equal(lazy.Bytes(), payload) {
		t.Fatal("lazy Bytes mismatch")
	}
}

func TestParseGenerateBodyMeta(t *testing.T) {
	img := make([]byte, 2048)
	for i := range img {
		img[i] = byte(i)
	}
	body, _, err := marshalWAAArray([]any{
		"models/gemini-2.5-pro",
		[]any{
			[]any{[]any{[]any{nil, "first user prompt"}}, "user"},
			[]any{[]any{[]any{nil, "model reply line1\nline2"}}, "model"},
			[]any{
				[]any{
					[]any{nil, "describe this image"},
					[]any{nil, nil, []any{"image/png", BlobBase64JSON{blob: NewBlob("image/png", img)}}},
					[]any{nil, nil, nil, nil, nil, []any{"drive_file_1"}},
				},
				"user",
			},
		},
		nil,
		[]any{nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, []any{nil, nil, nil, int64(2)}},
		nil,
		[]any{[]any{[]any{nil, "system text"}}, "user"},
		[]any{[]any{[]any{"fn"}}},
	}, 5)
	if err != nil {
		t.Fatalf("marshalWAAArray: %v", err)
	}
	meta := parseGenerateBodyMeta(body)
	if meta == nil {
		t.Fatal("parseGenerateBodyMeta returned nil")
	}
	if meta.Model != "models/gemini-2.5-pro" {
		t.Fatalf("model: got %q want models/gemini-2.5-pro", meta.Model)
	}
	if want, ok := camoufoxnative.GeneratePrompt(body); !ok || meta.LastUserPrompt != want {
		t.Fatalf("prompt: got %q want (%q,%v)", meta.LastUserPrompt, want, ok)
	}
	if want := camoufoxnative.GenerateAttachments(body); meta.LastUserAttachments != want {
		t.Fatalf("attachments: got %d want %d", meta.LastUserAttachments, want)
	}
	if want := camoufoxnative.GenerateFiles(body); !reflect.DeepEqual(meta.LastUserFileIDs, want) {
		t.Fatalf("files: got %v want %v", meta.LastUserFileIDs, want)
	}
	if len(meta.Contents) != 3 {
		t.Fatalf("contents len: got %d want 3", len(meta.Contents))
	}
	if meta.ThinkingLevel != 2 {
		t.Fatalf("thinkingLevel: got %d want 2", meta.ThinkingLevel)
	}
	if meta.LastUserInlineImgs != 1 {
		t.Fatalf("inlineImgs: got %d want 1", meta.LastUserInlineImgs)
	}
	if meta.SubmitRounds != 1 {
		t.Fatalf("submitRounds: got %d want 1", meta.SubmitRounds)
	}
	if meta.HasFunctionResult || meta.FunctionResult != "" {
		t.Fatalf("functionResult: got (%q,%v) want (\"\",false)", meta.FunctionResult, meta.HasFunctionResult)
	}
}

func TestInlineMediaFallbackBound(t *testing.T) {
	for _, tc := range []struct {
		pending   int64
		driveOnly string
		want      bool
	}{
		{8<<20 + 1, "", true},
		{maxInlineMediaFallbackBytes, "", true},
		{maxInlineMediaFallbackBytes + 1, "", false},
		{1, "application/zip", false},
	} {
		if got := driveRequirement(tc.pending, tc.driveOnly) == nil; got != tc.want {
			t.Fatalf("driveRequirement(%d,%q)==nil is %v want %v", tc.pending, tc.driveOnly, got, tc.want)
		}
	}
	payload := bytes.Repeat([]byte("a"), 16)
	data, tooLarge, err := readBoundedInlineMedia(bytes.NewReader(payload), int64(len(payload)), 16)
	if err != nil || tooLarge || !bytes.Equal(data, payload) {
		t.Fatalf("exact limit: got (%d,%v,%v)", len(data), tooLarge, err)
	}
	// knownSize 超限时直接拦截不读
	data, tooLarge, err = readBoundedInlineMedia(bytes.NewReader(payload), 17, 16)
	if err != nil || !tooLarge || data != nil {
		t.Fatalf("knownSize exceed: got (%v,%v,%v)", data, tooLarge, err)
	}
	// knownSize 未知（-1）时最多读 limit+1 字节即停止
	over := strings.NewReader(strings.Repeat("b", 1024))
	data, tooLarge, err = readBoundedInlineMedia(over, -1, 16)
	if err != nil || !tooLarge || data != nil {
		t.Fatalf("unknown size exceed: got (%v,%v,%v)", data, tooLarge, err)
	}
	if read := 1024 - over.Len(); read > 17 {
		t.Fatalf("read %d bytes, expected bounded <= 17", read)
	}
	// 超限返回 413 InlineMediaDriveRequiredError：写明真实原因、允许换号且不触发认证失效
	driveErr := &InlineMediaDriveRequiredError{SizeBytes: 250 << 20, InlineLimit: 200 << 20}
	if driveErr.HTTPStatus() != http.StatusRequestEntityTooLarge || driveErr.ErrorCode() != "file_too_large" {
		t.Fatalf("status=%d code=%q", driveErr.HTTPStatus(), driveErr.ErrorCode())
	}
	if msg := driveErr.Error(); !strings.Contains(msg, "250 MiB") || !strings.Contains(msg, "200 MiB") || !strings.Contains(msg, "Google Drive authorization") {
		t.Fatalf("unexpected error message: %q", msg)
	}
	wrapped := &transcriptionStageError{stage: "upload", err: driveErr}
	if !transcriptionRetryableAccountError(context.Background(), wrapped) {
		t.Fatal("InlineMediaDriveRequiredError should be retryable across accounts")
	}
	if DefinitiveAuthenticationFailure(wrapped) {
		t.Fatal("InlineMediaDriveRequiredError must not be DefinitiveAuthenticationFailure")
	}
	// 验证助手历史里的延迟解码大图片不会被误删
	lazyImg := NewLazyBlob("image/png", []byte(base64.StdEncoding.EncodeToString(payload)))
	kept, dropped := dropUnsupportedAssistantMedia([]Content{{Role: RoleAssistant, Parts: []Part{{InlineData: lazyImg}}}}, true)
	if dropped != nil || len(kept) != 1 || len(kept[0].Parts) != 1 || kept[0].Parts[0].InlineData != lazyImg {
		t.Fatalf("lazy image in assistant history was unexpectedly dropped: kept=%d dropped=%v", len(kept), dropped)
	}
	// 验证单次预分配的 marshalInlineCountBody 与 json.Marshal 逐字节相同
	for _, blob := range []*Blob{lazyImg, NewBlob("image/png", payload)} {
		got := marshalInlineCountBody("models/gemini-flash-latest", inlineFile{name: `a"b.png`, blob: blob})
		want, err := json.Marshal([]any{"models/gemini-flash-latest", nil, []any{"models/gemini-flash-latest", []any{[]any{[]any{[]any{nil, nil, []any{blob.MIME, base64.StdEncoding.EncodeToString(payload), nil, nil, nil, `a"b.png`}}}, "user"}}}})
		if err != nil {
			t.Fatalf("marshal want: %v", err)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("marshalInlineCountBody mismatch:\ngot:  %s\nwant: %s", got, want)
		}
	}
	// 验证大附件 marshalInlineCountParts 分段拼装与 json.Marshal 逐字节相同
	bigPayload := bytes.Repeat([]byte("0123456789abcdef"), 400) // 6400 B -> >8500 B base64
	bigLazy := NewLazyBlob("image/png", []byte(base64.StdEncoding.EncodeToString(bigPayload)))
	parts := marshalInlineCountParts("models/gemini-flash-latest", inlineFile{name: `a"b.png`, blob: bigLazy})
	if len(parts) != 3 {
		t.Fatalf("marshalInlineCountParts len=%d want 3", len(parts))
	}
	joined := bytes.Join(parts, nil)
	wantBig := marshalInlineCountBody("models/gemini-flash-latest", inlineFile{name: `a"b.png`, blob: bigLazy})
	if !bytes.Equal(joined, wantBig) {
		t.Fatalf("marshalInlineCountParts mismatch len=%d want=%d", len(joined), len(wantBig))
	}
}

type asyncDriveStubTransport struct {
	mu          sync.Mutex
	uploads     atomic.Int32
	checkImages atomic.Int32
	order       []string
	deletes     []string
	gate        chan struct{}
	authErr     error
	uploadErr   error
	uploadHook  func(req UploadRequest)
}

func (t *asyncDriveStubTransport) record(step string) {
	t.mu.Lock()
	t.order = append(t.order, step)
	t.mu.Unlock()
}

func (t *asyncDriveStubTransport) Do(_ context.Context, rpc RPCRequest) (*RPCResponse, error) {
	t.record(rpc.Method)
	header := http.Header{"Content-Type": {JSONProtobufContentType}}
	switch rpc.Method {
	case "GenerateAccessToken":
		if t.authErr != nil {
			return nil, t.authErr
		}
		return &RPCResponse{StatusCode: http.StatusOK, Header: header, Body: io.NopCloser(strings.NewReader(`["tok-async"]`))}, nil
	case "GetAppFolder":
		if t.authErr != nil {
			return nil, t.authErr
		}
		return &RPCResponse{StatusCode: http.StatusOK, Header: header, Body: io.NopCloser(strings.NewReader(`["folder-async"]`))}, nil
	case "CheckImage":
		t.checkImages.Add(1)
		return &RPCResponse{StatusCode: http.StatusOK, Header: header, Body: io.NopCloser(strings.NewReader(`[1]`))}, nil
	default:
		return &RPCResponse{StatusCode: http.StatusOK, Header: header, Body: io.NopCloser(strings.NewReader(`[1]`))}, nil
	}
}

func (t *asyncDriveStubTransport) UploadDrive(ctx context.Context, _ string, _ string, req UploadRequest) (FileRef, error) {
	t.record("UploadDrive")
	if t.uploadHook != nil {
		t.uploadHook(req)
	}
	if t.gate != nil {
		select {
		case <-t.gate:
		case <-ctx.Done():
			return FileRef{}, ctx.Err()
		}
	}
	n := t.uploads.Add(1)
	if t.uploadErr != nil {
		return FileRef{}, t.uploadErr
	}
	_, _ = io.Copy(io.Discard, req.Reader)
	return FileRef{ID: fmt.Sprintf("drv-async-%d", n), Name: req.Name, MIME: req.MIME}, nil
}

func (t *asyncDriveStubTransport) DownloadDrive(context.Context, string, string, string) (MediaStream, error) {
	return MediaStream{}, nil
}

func (t *asyncDriveStubTransport) DeleteDrive(_ context.Context, _, _, fileID string) error {
	t.mu.Lock()
	t.deletes = append(t.deletes, fileID)
	t.mu.Unlock()
	return nil
}

func TestInlineMediaAsyncDriveUploadAndSecondTurnReuse(t *testing.T) {
	gate := make(chan struct{})
	tr := &asyncDriveStubTransport{gate: gate}
	acct := &Account{ID: "async@example.com", Config: AccountConfig{Label: "async", Enabled: true}, State: AccountReady}
	pool := NewAccountPool([]*Account{acct}, 2)
	svc := NewPooledService(pool, NewClient(ClientOptions{Transport: tr}))

	lease, err := pool.AcquireAccount(context.Background(), acct.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Release()

	raw := bytes.Repeat([]byte("PNGDATA!"), 1024) // 8 KiB < 3 MiB
	rawB64 := []byte(base64.StdEncoding.EncodeToString(raw))
	blob1 := NewLazyBlob("image/png", rawB64)
	turn1 := []Content{{Role: RoleUser, Parts: []Part{{Text: "describe"}, {InlineData: blob1, DisplayName: "pic.png"}}}}

	var timing1 InlineMediaTiming
	t0 := time.Now()
	rew1, copies1, err := svc.UploadInlineMediaToLease(ContextWithInlineMediaTiming(context.Background(), &timing1), lease, turn1, nil, false)
	elapsed := time.Since(t0)
	if err != nil {
		t.Fatalf("turn1 err=%v", err)
	}
	if elapsed > 100*time.Millisecond {
		t.Fatalf("turn1 blocked for %v while UploadDrive gate was closed", elapsed)
	}
	if rew1[0].Parts[1].InlineData == nil || rew1[0].Parts[1].File != nil {
		t.Fatalf("turn1 should remain inline, got %+v", rew1[0].Parts[1])
	}
	if timing1.Reused != 0 || timing1.Uploaded != 0 {
		t.Fatalf("turn1 timing=%+v want Reused=0 Uploaded=0", timing1)
	}
	// 主路径并发读取 RawBase64/SHA256 与后台 Bytes() 须在 -race 下无数据竞争
	var readWG sync.WaitGroup
	readWG.Go(func() {
		for range 32 {
			_ = blob1.RawBase64()
			_ = blob1.Size()
			_ = blob1.SHA256()
		}
	})
	close(gate)
	svc.waitAsyncInlineUploads()
	readWG.Wait()
	_ = copies1.Cleanup()
	if tr.uploads.Load() != 1 {
		t.Fatalf("expected 1 background upload, got %d", tr.uploads.Load())
	}
	if tr.checkImages.Load() != 1 {
		t.Fatalf("background upload should issue 1 CheckImage RPC, got %d calls", tr.checkImages.Load())
	}
	// 核实后台上传严格按 GetAppFolder/GenerateAccessToken -> CheckImage -> UploadDrive 先后发出
	tr.mu.Lock()
	order := slices.Clone(tr.order)
	tr.mu.Unlock()
	checkIdx := slices.Index(order, "CheckImage")
	uploadIdx := slices.Index(order, "UploadDrive")
	folderIdx := slices.Index(order, "GetAppFolder")
	if folderIdx < 0 || checkIdx < 0 || uploadIdx < 0 || !(folderIdx < checkIdx && checkIdx < uploadIdx) {
		t.Fatalf("unexpected background RPC order: %v", order)
	}

	// 第二轮对话携带同一附件：命中 Drive 缓存直接改写为 FileRef，且 WAA binding 摘要切换为 file ID
	d1, err := bindingDigest(rew1)
	if err != nil {
		t.Fatal(err)
	}
	turn2 := []Content{
		{Role: RoleUser, Parts: []Part{{Text: "describe"}, {InlineData: NewLazyBlob("image/png", rawB64), DisplayName: "pic.png"}}},
		{Role: RoleAssistant, Parts: []Part{{Text: "Red"}}},
		{Role: RoleUser, Parts: []Part{{Text: "again"}}},
	}
	var timing2 InlineMediaTiming
	rew2, copies2, err := svc.UploadInlineMediaToLease(ContextWithInlineMediaTiming(context.Background(), &timing2), lease, turn2, nil, false)
	if err != nil {
		t.Fatalf("turn2 err=%v", err)
	}
	defer copies2.Cleanup()
	if timing2.Reused != 1 || timing2.Uploaded != 0 {
		t.Fatalf("turn2 timing=%+v want Reused=1 Uploaded=0", timing2)
	}
	if rew2[0].Parts[1].InlineData != nil || rew2[0].Parts[1].File == nil || rew2[0].Parts[1].File.ID != "drv-async-1" {
		t.Fatalf("turn2 should reuse Drive file drv-async-1, got %+v", rew2[0].Parts[1])
	}
	d2, err := bindingDigest([]Content{{Role: RoleUser, Parts: rew2[0].Parts}})
	if err != nil {
		t.Fatal(err)
	}
	wantD2Sum := sha256.Sum256([]byte("describe drv-async-1"))
	if d2 != hex.EncodeToString(wantD2Sum[:]) || d2 == d1 {
		t.Fatalf("turn2 WAA binding digest=%s want=%s (turn1=%s)", d2, hex.EncodeToString(wantD2Sum[:]), d1)
	}
	// 首轮内联写入 modelTurnHistory 的思考签名与 turnToken，次轮附件切为 Drive FileRef 后必须仍能命中恢复
	turns := newModelTurnHistory()
	_, _, tip1 := turns.restore("key-1", rew1)
	turns.store("key-1", tip1, modelTurn{
		parts:     []Part{{Text: "Red"}, {ThoughtSignature: "sig-turn1"}},
		turnToken: "v1_turn1_token",
	})
	restored2, token2, _ := turns.restore("key-1", rew2)
	if token2 != "v1_turn1_token" || len(restored2) != 3 || len(restored2[1].Parts) != 2 || restored2[1].Parts[1].ThoughtSignature != "sig-turn1" {
		t.Fatalf("modelTurnHistory missed across inline->FileRef transition: token=%q restored=%+v", token2, restored2)
	}
}

func TestInlineMediaAsyncDriveUploadDedupAndFailureSafe(t *testing.T) {
	gate := make(chan struct{})
	tr := &asyncDriveStubTransport{gate: gate}
	acct := &Account{ID: "dedup@example.com", Config: AccountConfig{Label: "dedup", Enabled: true}, State: AccountReady}
	pool := NewAccountPool([]*Account{acct}, 2)
	svc := NewPooledService(pool, NewClient(ClientOptions{Transport: tr}))

	lease1, err := pool.AcquireFor(context.Background(), AccountSelection{AccountID: acct.ID})
	if err != nil {
		t.Fatal(err)
	}
	defer lease1.Release()
	lease2, err := pool.AcquireFor(context.Background(), AccountSelection{AccountID: acct.ID})
	if err != nil {
		t.Fatal(err)
	}
	defer lease2.Release()

	same := []Content{{Role: RoleUser, Parts: []Part{{InlineData: NewBlob("image/png", []byte("same-small-img")), DisplayName: "dup.png"}}}}
	_, c1, err := svc.UploadInlineMediaToLease(context.Background(), lease1, same, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	_, c2, err := svc.UploadInlineMediaToLease(context.Background(), lease2, same, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(25 * time.Millisecond)
	close(gate)
	svc.waitAsyncInlineUploads()
	_ = c1.Cleanup()
	_ = c2.Cleanup()
	if got := tr.uploads.Load(); got != 1 {
		t.Fatalf("concurrent async uploads for identical file=%d want 1", got)
	}

	// 后台上传失败不影响首轮请求，且下一轮照常内联发送
	failTr := &asyncDriveStubTransport{uploadErr: errors.New("temporary drive 503")}
	failAcct := &Account{ID: "fail@example.com", Config: AccountConfig{Label: "fail", Enabled: true}, State: AccountReady}
	failPool := NewAccountPool([]*Account{failAcct}, 1)
	failSvc := NewPooledService(failPool, NewClient(ClientOptions{Transport: failTr}))
	failLease, err := failPool.AcquireAccount(context.Background(), failAcct.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer failLease.Release()
	rewA, cA, err := failSvc.UploadInlineMediaToLease(context.Background(), failLease, same, nil, false)
	if err != nil || rewA[0].Parts[0].InlineData == nil {
		t.Fatalf("first turn failed despite async upload: err=%v part=%+v", err, rewA)
	}
	failSvc.waitAsyncInlineUploads()
	_ = cA.Cleanup()
	rewB, cB, err := failSvc.UploadInlineMediaToLease(context.Background(), failLease, same, nil, false)
	if err != nil || rewB[0].Parts[0].InlineData == nil {
		t.Fatalf("second turn after failed background upload should remain inline: err=%v", err)
	}
	failSvc.waitAsyncInlineUploads()
	_ = cB.Cleanup()
}

func TestInlineMediaAsyncUploadGateDefersAndAborts(t *testing.T) {
	tr := &asyncDriveStubTransport{}
	acct := &Account{ID: "gate@example.com", Config: AccountConfig{Label: "gate", Enabled: true}, State: AccountReady}
	pool := NewAccountPool([]*Account{acct}, 1)
	svc := NewPooledService(pool, NewClient(ClientOptions{Transport: tr}))
	lease, err := pool.AcquireAccount(context.Background(), acct.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Release()

	// 1. 门控未放行前不发起后台上传与 CheckImage；放行后按官网顺序发 CheckImage 再上传
	g1 := NewAsyncUploadGate()
	img1 := []Content{{Role: RoleUser, Parts: []Part{{InlineData: NewBlob("image/png", []byte("gate-img-1")), DisplayName: "g1.png"}}}}
	_, c1, err := svc.UploadInlineMediaToLease(ContextWithAsyncUploadGate(context.Background(), g1), lease, img1, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(35 * time.Millisecond)
	if got := tr.uploads.Load(); got != 0 {
		t.Fatalf("upload started before gate release: %d", got)
	}
	if got := tr.checkImages.Load(); got != 0 {
		t.Fatalf("CheckImage started before gate release: %d", got)
	}
	g1.Release()
	// 模拟 runAttempt 返回时的 defer Abort()：已 Release 后再调 Abort 不得取消已放行的后台上传
	g1.Abort()
	svc.waitAsyncInlineUploads()
	_ = c1.Cleanup()
	if got := tr.uploads.Load(); got != 1 {
		t.Fatalf("upload count after gate release+abort=%d want 1", got)
	}
	if got := tr.checkImages.Load(); got != 1 {
		t.Fatalf("background upload called CheckImage %d times want 1", got)
	}

	// 2. 主请求在首事件前失败时 Abort 取消未开始的后台上传，不泄漏也不白传 Drive 与 CheckImage
	g2 := NewAsyncUploadGate()
	img2 := []Content{{Role: RoleUser, Parts: []Part{{InlineData: NewBlob("image/png", []byte("gate-img-2")), DisplayName: "g2.png"}}}}
	_, c2, err := svc.UploadInlineMediaToLease(ContextWithAsyncUploadGate(context.Background(), g2), lease, img2, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	g2.Abort()
	svc.waitAsyncInlineUploads()
	_ = c2.Cleanup()
	if got := tr.uploads.Load(); got != 1 || tr.checkImages.Load() != 1 {
		t.Fatalf("aborted gate still ran background calls: uploads=%d checkImages=%d want 1/1", got, tr.checkImages.Load())
	}
}

// TestInteractionAttachmentWithoutDrive 验证账户没有 Drive 或空间已满时，Interaction 请求的 PDF 保持内联发送，上游不接受内联的压缩包返回写明类型与 Drive 原因的 400，两者都不影响账户状态
func TestInteractionAttachmentWithoutDrive(t *testing.T) {
	cases := []struct {
		name              string
		transport         *asyncDriveStubTransport
		wantQuotaExceeded bool
		wantMsgPart       string
	}{
		{
			name: "auth_missing",
			transport: &asyncDriveStubTransport{
				authErr: &RPCError{Method: "GenerateAccessToken", StatusCode: http.StatusUnauthorized, Code: 16, Message: "unauthorized_client"},
			},
			wantQuotaExceeded: false,
			wantMsgPart:       "Google Drive authorization",
		},
		{
			name: "storage_quota_exceeded",
			transport: &asyncDriveStubTransport{
				uploadErr: &RPCError{
					Method:     "DriveUpload",
					StatusCode: http.StatusForbidden,
					Message:    `{"error":{"errors":[{"domain":"usageLimits","reason":"storageQuotaExceeded","message":"The user's Drive storage quota has been exceeded."}],"code":403,"message":"The user's Drive storage quota has been exceeded."}}`,
				},
			},
			wantQuotaExceeded: true,
			wantMsgPart:       "Google Drive storage quota is full",
		},
	}
	pdf := []Content{{Role: RoleUser, Parts: []Part{{InlineData: NewBlob("application/pdf", bytes.Repeat([]byte("%PDF"), 256*1024)), DisplayName: "doc.pdf"}}}}
	contents := []Content{{Role: RoleUser, Parts: []Part{{InlineData: NewBlob("application/zip", []byte("PK")), DisplayName: "doc.zip"}}}}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			acct := &Account{ID: "nodrive-" + tc.name + "@example.com", Config: AccountConfig{Label: tc.name, Enabled: true}, State: AccountReady}
			pool := NewAccountPool([]*Account{acct}, 1)
			svc := NewPooledService(pool, NewClient(ClientOptions{Transport: tc.transport}))
			lease, err := pool.AcquireAccount(context.Background(), acct.ID)
			if err != nil {
				t.Fatal(err)
			}
			defer lease.Release()

			inlined, inlineCopies, err := svc.UploadInlineMediaToLease(context.Background(), lease, pdf, nil, true)
			if err != nil || inlined[0].Parts[0].InlineData == nil || inlined[0].Parts[0].File != nil {
				t.Fatalf("pdf must stay inline: err=%v contents=%+v", err, inlined)
			}
			_ = inlineCopies.Cleanup()
			rewritten, copies, err := svc.UploadInlineMediaToLease(context.Background(), lease, contents, nil, true)
			if rewritten != nil || copies != nil {
				t.Fatalf("want nil rewritten/copies, got rewritten=%v copies=%v", rewritten, copies)
			}
			var driveErr *InlineMediaDriveRequiredError
			if !errors.As(err, &driveErr) {
				t.Fatalf("want InlineMediaDriveRequiredError, got %T %v", err, err)
			}
			if driveErr.DriveOnlyMIME != "application/zip" || driveErr.QuotaExceeded != tc.wantQuotaExceeded || driveErr.HTTPStatus() != http.StatusBadRequest || driveErr.ErrorCode() != "invalid_request" {
				t.Fatalf("unexpected driveErr: %+v status=%d code=%q", driveErr, driveErr.HTTPStatus(), driveErr.ErrorCode())
			}
			if msg := driveErr.Error(); strings.Contains(msg, "exceeds inline limit") || !strings.Contains(msg, "application/zip") || !strings.Contains(msg, tc.wantMsgPart) {
				t.Fatalf("unexpected error message: %q", msg)
			}
			// 确认不会把账户当成登录失效或被拒而冷却
			if DefinitiveAuthenticationFailure(err) {
				t.Fatalf("must not trigger DefinitiveAuthenticationFailure: %v", err)
			}
			if _, ok := QuotaCooldownForError(err, time.Now()); ok {
				t.Fatalf("must not trigger QuotaCooldownForError: %v", err)
			}
			if _, ok := AccountRejectionCooldown(err); ok {
				t.Fatalf("must not trigger AccountRejectionCooldown: %v", err)
			}
			if _, ok := RegionRejectionCooldown(err); ok {
				t.Fatalf("must not trigger RegionRejectionCooldown: %v", err)
			}
			if RestrictionDenial(err) != nil {
				t.Fatalf("must not trigger RestrictionDenial: %v", err)
			}
			gotAcct, acctErr := pool.Account(acct.ID)
			if acctErr != nil || gotAcct.State != AccountReady {
				t.Fatalf("account state=%v err=%v want AccountReady", gotAcct.State, acctErr)
			}
			if unavail, quota := pool.driveUnavailableState(acct.ID, acct, time.Now()); !unavail || quota != tc.wantQuotaExceeded {
				t.Fatalf("driveUnavailableState=(%v,%v) want (true,%v)", unavail, quota, tc.wantQuotaExceeded)
			}
		})
	}
}

func TestBlobNewReaderParityAndNoFullDecode(t *testing.T) {
	for _, size := range []int{0, 1, 2, 3, 4, 17, 24*1024 - 1, 24 * 1024, 24*1024 + 1, 65537, 131072} {
		raw := make([]byte, size)
		for i := range raw {
			raw[i] = byte((i*31 + 7) & 0xff)
		}
		b64 := []byte(base64.StdEncoding.EncodeToString(raw))
		blob := NewLazyBlob("image/png", b64)
		for _, readSize := range []int{7, 4096, 65536} {
			r := blob.NewReader()
			var got []byte
			buf := make([]byte, readSize)
			for {
				n, err := r.Read(buf)
				if n > 0 {
					got = append(got, buf[:n]...)
				}
				if err == io.EOF {
					break
				}
				if err != nil {
					t.Fatalf("size=%d readSize=%d err=%v", size, readSize, err)
				}
			}
			if !bytes.Equal(got, raw) {
				t.Fatalf("size=%d readSize=%d mismatch: got=%d want=%d", size, readSize, len(got), len(raw))
			}
		}
		if blob.lazy.decoded != nil {
			t.Fatalf("size=%d NewReader should not materialize full lazy.decoded slice", size)
		}
	}
}

type captureMultipartRT struct {
	body          []byte
	contentLength int64
}

func (c *captureMultipartRT) RoundTrip(req *http.Request) (*http.Response, error) {
	c.contentLength = req.ContentLength
	data, err := io.ReadAll(req.Body)
	if err != nil {
		return nil, err
	}
	c.body = data
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": {"application/json"}},
		Body:       io.NopCloser(strings.NewReader(`{"id":"drv-1","name":"a.png","mimeType":"image/png"}`)),
	}, nil
}

func TestUploadDriveMultipartRawBase64Parity(t *testing.T) {
	for _, size := range []int{0, 1, 2, 3, 19, 24*1024 - 1, 24*1024 + 5, 100001} {
		raw := make([]byte, size)
		for i := range raw {
			raw[i] = byte((i*73 + 11) & 0xff)
		}
		b64 := []byte(base64.StdEncoding.EncodeToString(raw))
		rtReader := &captureMultipartRT{}
		rtRaw := &captureMultipartRT{}
		baseReq := UploadRequest{Name: "a.png", MIME: "image/png", Folder: "fld-1", Size: int64(size)}

		req1 := baseReq
		req1.Reader = bytes.NewReader(raw)
		if _, err := uploadDriveMultipart(context.Background(), &http.Client{Transport: rtReader}, "https://example.invalid/upload", http.Header{}, req1); err != nil {
			t.Fatalf("size=%d reader upload: %v", size, err)
		}
		req2 := baseReq
		req2.Reader = bytes.NewReader(nil)
		req2.RawBase64 = b64
		if _, err := uploadDriveMultipart(context.Background(), &http.Client{Transport: rtRaw}, "https://example.invalid/upload", http.Header{}, req2); err != nil {
			t.Fatalf("size=%d rawBase64 upload: %v", size, err)
		}
		if rtReader.contentLength != rtRaw.contentLength || int64(len(rtRaw.body)) != rtRaw.contentLength {
			t.Fatalf("size=%d contentLength reader=%d raw=%d actual=%d", size, rtReader.contentLength, rtRaw.contentLength, len(rtRaw.body))
		}
		if !bytes.Equal(rtReader.body, rtRaw.body) {
			t.Fatalf("size=%d multipart body differs between Reader SIMD and RawBase64 passthrough", size)
		}
		if !bytes.Contains(rtRaw.body, b64) {
			t.Fatalf("size=%d multipart body missing expected base64 payload", size)
		}
	}
}

func TestInlineMediaPreferDriveRoundRobin(t *testing.T) {
	none := &Account{ID: "nodrive@example.com", Config: AccountConfig{Label: "nd", Enabled: true}, State: AccountReady, runtime: accountRuntimeState{Drive: DriveDenied}}
	first := &Account{ID: "drive-a@example.com", Config: AccountConfig{Label: "da", Enabled: true}, State: AccountReady, runtime: accountRuntimeState{Drive: DriveGranted}}
	second := &Account{ID: "drive-b@example.com", Config: AccountConfig{Label: "db", Enabled: true}, State: AccountReady, runtime: accountRuntimeState{Drive: DriveGranted}}
	pool := NewAccountPool([]*Account{none, first, second}, 1)
	pool.SetRoutingStrategy("round-robin")
	contents := []Content{{Role: RoleUser, Parts: []Part{{InlineData: NewBlob("application/pdf", bytes.Repeat([]byte{1}, 9<<20))}}}}
	sel := AccountSelection{Method: "generateContent", PreferDrive: RequestPrefersDrive(contents, false)}
	var picked []string
	for range 4 {
		lease, err := pool.AcquireFor(context.Background(), sel)
		if err != nil {
			t.Fatal(err)
		}
		picked = append(picked, lease.Account().ID)
		_ = lease.Release()
	}
	if want := []string{first.ID, second.ID, first.ID, second.ID}; !slices.Equal(picked, want) {
		t.Fatalf("PreferDrive round-robin picked=%v want=%v", picked, want)
	}
}

func TestInlineMediaDriveAccountSelection(t *testing.T) {
	no1 := &Account{ID: "nodrive1@example.com", Config: AccountConfig{Label: "nd1", Enabled: true}, State: AccountReady, runtime: accountRuntimeState{Drive: DriveDenied}}
	no2 := &Account{ID: "nodrive2@example.com", Config: AccountConfig{Label: "nd2", Enabled: true}, State: AccountReady, runtime: accountRuntimeState{Drive: DriveDenied}}
	dr1 := &Account{ID: "drive1@example.com", Config: AccountConfig{Label: "d1", Enabled: true}, State: AccountReady, runtime: accountRuntimeState{Drive: DriveGranted}}
	dr2 := &Account{ID: "drive2@example.com", Config: AccountConfig{Label: "d2", Enabled: true}, State: AccountReady}
	pool := NewAccountPool([]*Account{no1, no2, dr1, dr2}, 1)
	pool.SetRoutingStrategy("round-robin")

	// PreferDrive 先选已授权的 dr1；dr1 不可调度时选状态未知的 dr2，再之后才是没有 Drive 的账户
	sel := AccountSelection{Method: "generateContent", PreferDrive: true}
	pick := func() []string {
		var picked []string
		for range 3 {
			lease, err := pool.AcquireFor(context.Background(), sel)
			if err != nil {
				t.Fatal(err)
			}
			picked = append(picked, lease.Account().ID)
			_ = lease.Release()
		}
		return picked
	}
	if picked, want := pick(), []string{dr1.ID, dr1.ID, dr1.ID}; !slices.Equal(picked, want) {
		t.Fatalf("PreferDrive picked=%v want=%v", picked, want)
	}
	pool.mu.Lock()
	dr1.State = AccountAuthRequired
	pool.mu.Unlock()
	if picked, want := pick(), []string{dr2.ID, dr2.ID, dr2.ID}; !slices.Equal(picked, want) {
		t.Fatalf("PreferDrive without dr1 picked=%v want=%v", picked, want)
	}

	// Drive 账户都不可调度时 PreferDrive 照常选没有 Drive 的账户，由它内联发送
	pool.mu.Lock()
	dr2.runtime.Cooldowns = map[string]CooldownState{globalCooldownKey: {Until: time.Now().Add(time.Hour), Reason: "cooldown"}}
	pool.mu.Unlock()
	fallback, err := pool.AcquireFor(context.Background(), sel)
	if err != nil {
		t.Fatalf("PreferDrive fallback failed: %v", err)
	}
	if fallback.Account().ID != no1.ID && fallback.Account().ID != no2.ID {
		t.Fatalf("expected fallback to no-drive account, got %s", fallback.Account().ID)
	}
	_ = fallback.Release()

	// RequireDrive 跳过没有 Drive 的账户；空间已满在有效期内同样跳过，重导的新账户指针不继承
	pool.mu.Lock()
	dr2.runtime.Cooldowns = nil
	pool.mu.Unlock()
	required := AccountSelection{Method: "generateContent", RequireDrive: true}
	lease, err := pool.AcquireFor(context.Background(), required)
	if err != nil || lease.Account().ID != dr2.ID {
		t.Fatalf("RequireDrive picked=%v err=%v want %s", lease, err, dr2.ID)
	}
	_ = lease.Release()
	pool.markDriveFull(dr2)
	pool.mu.Lock()
	dr1.runtime.Drive = DriveDenied
	pool.mu.Unlock()
	if _, err := pool.AcquireFor(context.Background(), required); !errors.Is(err, ErrNoDriveAccount) || !errors.Is(err, ErrNoEligibleAccount) {
		t.Fatalf("RequireDrive with only no-drive accounts err=%v want ErrNoDriveAccount", err)
	}
	reimported := &Account{ID: dr2.ID, Config: dr2.Config, State: AccountReady}
	if unavail, _ := pool.driveUnavailableState(reimported.ID, reimported, time.Now()); unavail {
		t.Fatal("reimported *Account pointer should not inherit the quota-full mark")
	}
}

func TestGenerateBodyMetaPromptSpacesAndSkipsThought(t *testing.T) {
	req := GenerateRequest{
		Model: "gemini-flash-latest",
		Contents: []Content{
			{Role: RoleUser, Parts: []Part{{Text: "first question"}}},
			{Role: RoleAssistant, Parts: []Part{
				{Text: "hidden reasoning", Thought: true},
				{Text: "visible "},
				{Text: "answer"},
			}},
			{Role: RoleUser, Parts: []Part{
				{Text: "block\x00one"},
				{Text: "\x00"},
				{InlineData: NewBlob("image/png", []byte("png"))},
				{Text: "block two"},
			}},
		},
	}
	body, _, _, _, built, err := encodeGenerateContentPrepared(req, GenerationDefaults{}, RequestContext{})
	if err != nil {
		t.Fatal(err)
	}
	parsed := parseGenerateBodyMeta(body)
	wantPrompt, wantOK := camoufoxnative.GeneratePrompt(body)
	if !wantOK || wantPrompt != "blockone block two" {
		t.Fatalf("GeneratePrompt=(%q, %v) want=(%q, true)", wantPrompt, wantOK, "blockone block two")
	}
	for name, meta := range map[string]*GenerateBodyMeta{"build": built, "parse": parsed} {
		if !meta.HasLastUserPrompt || meta.LastUserPrompt != wantPrompt {
			t.Fatalf("%s LastUserPrompt=(%q, %v) want=(%q, true)", name, meta.LastUserPrompt, meta.HasLastUserPrompt, wantPrompt)
		}
		if len(meta.Turns) != 3 {
			t.Fatalf("%s Turns len=%d want 3", name, len(meta.Turns))
		}
		if meta.Turns[1].text != "visible answer" {
			t.Fatalf("%s model turn text=%q want %q (must skip thought part)", name, meta.Turns[1].text, "visible answer")
		}
		if meta.Turns[2].text != "block\x00one\x00block two" {
			t.Fatalf("%s user turn text=%q want %q (Turns.text joins without spaces)", name, meta.Turns[2].text, "block\x00one\x00block two")
		}
	}
}

func TestGenerateBodyMetaParityAllPartShapes(t *testing.T) {
	cases := []struct {
		name              string
		req               GenerateRequest
		defaults          GenerationDefaults
		wantAttachments   int
		wantInlineImgs    int
		wantFileIDs       []string
		wantHasFnResult   bool
		wantFnResult      string
		wantThinkingLevel int64
	}{
		{
			name: "function_result_turn",
			req: GenerateRequest{
				Model:  "gemini-2.5-pro",
				System: []string{"you are a tool helper"},
				Tools: Tools{Functions: []FunctionDeclaration{{
					Name:        "get_weather",
					Description: "query weather",
					Parameters:  json.RawMessage(`{"type":"object","properties":{"city":{"type":"string"}}}`),
				}}},
				Contents: []Content{
					{Role: RoleUser, Parts: []Part{{Text: "weather in Tokyo?"}}},
					{Role: RoleAssistant, Parts: []Part{{FunctionCall: &FunctionCall{
						ID:        "call_1",
						Name:      "get_weather",
						Arguments: json.RawMessage(`{"city":"Tokyo"}`),
					}}}},
					{Role: RoleUser, Parts: []Part{{FunctionResult: &FunctionResult{
						ID:      "call_1",
						Name:    "get_weather",
						Content: json.RawMessage(`{"temp":22,"unit":"C"}`),
					}}}},
				},
			},
			wantHasFnResult: true,
			wantFnResult:    `{"temp":22,"unit":"C"}`,
		},
		{
			name: "file_ref_turn",
			req: GenerateRequest{
				Model: "gemini-2.5-flash",
				Contents: []Content{
					{Role: RoleUser, Parts: []Part{{Text: "turn one"}}},
					{Role: RoleAssistant, Parts: []Part{{Text: "reply one"}}},
					{Role: RoleUser, Parts: []Part{
						{Text: "summarize these files"},
						{File: &FileRef{ID: "drive_file_alpha", Name: "a.pdf", MIME: "application/pdf"}},
						{File: &FileRef{ID: "drive_file_beta", Name: "b.png", MIME: "image/png"}},
					}},
				},
			},
			wantAttachments: 2,
			wantFileIDs:     []string{"drive_file_alpha", "drive_file_beta"},
		},
		{
			name: "external_media_and_mixed_parts",
			req: GenerateRequest{
				Model: "gemini-2.5-pro",
				Contents: []Content{
					{Role: RoleUser, Parts: []Part{
						{Text: "compare video and image"},
						{ExternalMedia: &ExternalMedia{MIME: "video/mp4", URL: "https://www.youtube.com/watch?v=dQw4w9WgXcQ"}, DisplayName: "clip.mp4"},
						{InlineData: NewBlob("image/png", []byte("small-png")), DisplayName: "thumb.png"},
						{InlineData: NewBlob("image/jpeg", bytes.Repeat([]byte("JPGDATA!"), 1024)), DisplayName: "large.jpg"},
						{File: &FileRef{ID: "drive_file_gamma", MIME: "audio/wav"}},
					}},
				},
			},
			wantAttachments: 4,
			wantInlineImgs:  2,
			wantFileIDs:     []string{"drive_file_gamma"},
		},
		{
			name: "extra_high_thinking_level",
			req: GenerateRequest{
				Model: "gemini-3-pro",
				Config: GenerationConfig{
					ReasoningEffort: "xhigh",
				},
				Contents: []Content{
					{Role: RoleUser, Parts: []Part{{Text: "think deeply"}}},
				},
			},
			defaults: GenerationDefaults{
				ThinkingLevel:        true,
				ThinkingLevels:       []int64{1, 2, 3, 4, 5},
				DefaultThinkingLevel: 3,
			},
			wantThinkingLevel: 5,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body, proofAt, parts, proofPart, built, err := encodeGenerateContentPrepared(tc.req, tc.defaults, RequestContext{})
			if err != nil {
				t.Fatalf("encodeGenerateContentPrepared: %v", err)
			}
			fullBody, _ := materializeProtectedBody(ProtectedRequest{Body: body, BodyParts: parts, ProofAt: proofAt, ProofPart: proofPart})
			parsed := parseGenerateBodyMeta(fullBody)
			if parsed == nil {
				t.Fatal("parseGenerateBodyMeta returned nil")
			}
			if !reflect.DeepEqual(built, parsed) {
				t.Fatalf("buildGenerateBodyMeta != parseGenerateBodyMeta:\nbuilt:  %#v\nparsed: %#v", built, parsed)
			}
			if built.ThinkingLevel != tc.wantThinkingLevel {
				t.Fatalf("thinkingLevel=%d want %d", built.ThinkingLevel, tc.wantThinkingLevel)
			}
			if built.LastUserAttachments != tc.wantAttachments || built.LastUserInlineImgs != tc.wantInlineImgs {
				t.Fatalf("attachments/imgs=(%d,%d) want (%d,%d)", built.LastUserAttachments, built.LastUserInlineImgs, tc.wantAttachments, tc.wantInlineImgs)
			}
			if !slices.Equal(built.LastUserFileIDs, tc.wantFileIDs) {
				t.Fatalf("fileIDs=%v want %v", built.LastUserFileIDs, tc.wantFileIDs)
			}
			if built.HasFunctionResult != tc.wantHasFnResult || built.FunctionResult != tc.wantFnResult {
				t.Fatalf("functionResult=(%v,%q) want (%v,%q)", built.HasFunctionResult, built.FunctionResult, tc.wantHasFnResult, tc.wantFnResult)
			}
			if gotAttach := camoufoxnative.GenerateAttachments(fullBody); gotAttach != built.LastUserAttachments {
				t.Fatalf("GenerateAttachments=%d != meta=%d", gotAttach, built.LastUserAttachments)
			}
			if gotFiles := camoufoxnative.GenerateFiles(fullBody); !slices.Equal(gotFiles, built.LastUserFileIDs) {
				t.Fatalf("GenerateFiles=%v != meta=%v", gotFiles, built.LastUserFileIDs)
			}
		})
	}
}

func TestInlineToDriveFileRefNormalizedFingerprintContinuesAndReruns(t *testing.T) {
	for _, size := range []int{512, 16 * 1024} {
		raw := bytes.Repeat([]byte("IMGDATA!"), size/8)
		blob := NewBlob("image/png", raw)
		fileRef := &FileRef{
			ID:           "drv-bg-file-1",
			Name:         "pic.png",
			MIME:         "image/png",
			inlineSHA256: blob.SHA256(),
			inlineMIME:   "image/png",
		}
		turn1Req := GenerateRequest{
			Model: "gemini-2.5-flash",
			Contents: []Content{{
				Role: RoleUser,
				Parts: []Part{
					{Text: "what color?"},
					{InlineData: blob, DisplayName: "pic.png"},
				},
			}},
		}
		_, _, _, _, meta1, err := encodeGenerateContentPrepared(turn1Req, GenerationDefaults{}, RequestContext{})
		if err != nil {
			t.Fatal(err)
		}
		// 1. 次轮把首轮附件换成带 inlineMIME 的 Drive FileRef：前缀必须匹配，StartsNewChat 返回 false
		turn2Req := GenerateRequest{
			Model: "gemini-2.5-flash",
			Contents: []Content{
				{Role: RoleUser, Parts: []Part{{Text: "what color?"}, {File: fileRef}}},
				{Role: RoleAssistant, Parts: []Part{{Text: "Red"}}},
				{Role: RoleUser, Parts: []Part{{Text: "confirm?"}}},
			},
		}
		_, _, _, _, meta2, err := encodeGenerateContentPrepared(turn2Req, GenerationDefaults{}, RequestContext{})
		if err != nil {
			t.Fatal(err)
		}
		if camoufoxnative.StartsNewChat(meta1.Contents, meta2.Contents) {
			t.Fatalf("size=%d inline->FileRef turn2 misclassified as new chat:\nt1=%s\nt2[0]=%s", size, meta1.Contents[0], meta2.Contents[0])
		}
		// 2. 重试第一轮（已换成带 inlineMIME 的 FileRef）：单轮指纹逐字节相同，保持 Rerun
		retryReq := GenerateRequest{
			Model:    "gemini-2.5-flash",
			Contents: []Content{{Role: RoleUser, Parts: []Part{{Text: "what color?"}, {File: fileRef}}}},
		}
		_, _, _, _, metaRetry, err := encodeGenerateContentPrepared(retryReq, GenerationDefaults{}, RequestContext{})
		if err != nil {
			t.Fatal(err)
		}
		if len(meta1.Contents) != 1 || len(metaRetry.Contents) != 1 || !bytes.Equal(meta1.Contents[0], metaRetry.Contents[0]) {
			t.Fatalf("size=%d retry turn1 fingerprint differs:\nt1=%s\nretry=%s", size, meta1.Contents[0], metaRetry.Contents[0])
		}
	}
}

func TestCountTokensBodyExcludesHashPlaceholder(t *testing.T) {
	bigImg := bytes.Repeat([]byte("ABCD"), 2048) // 8 KiB > 4 KiB
	wantB64 := base64.StdEncoding.EncodeToString(bigImg)
	req := GenerateRequest{
		Model: "gemini-2.5-pro",
		Contents: []Content{
			{Role: RoleUser, Parts: []Part{{Text: "draw and call tool"}}},
			{Role: RoleAssistant, Parts: []Part{
				{InlineData: NewBlob("image/png", bigImg)},
				{FunctionCall: &FunctionCall{ID: "c1", Name: "check", Arguments: json.RawMessage(`{"x":1}`)}},
			}},
			{Role: RoleUser, Parts: []Part{
				{FunctionResult: &FunctionResult{ID: "c1", Name: "check", Content: json.RawMessage(`{"ok":true}`)}},
			}},
		},
	}
	body, proofAt, parts, proofPart, meta, err := encodeGenerateContentPrepared(req, GenerationDefaults{}, RequestContext{})
	if err != nil {
		t.Fatal(err)
	}
	pr := ProtectedRequest{Body: body, BodyParts: parts, ProofAt: proofAt, ProofPart: proofPart, Meta: meta}
	ctBody, _, ok := countTokensBody(pr)
	if !ok {
		t.Fatal("expected countTokensBody ok=true for function result turn")
	}
	if !json.Valid(ctBody) {
		t.Fatalf("countTokensBody produced invalid JSON: %s", ctBody)
	}
	if bytes.Contains(ctBody, []byte("#sha256:")) {
		t.Fatalf("countTokensBody leaked internal #sha256 placeholder: %s", ctBody)
	}
	if !bytes.Contains(ctBody, []byte(wantB64)) {
		t.Fatal("countTokensBody missing real base64 image payload from previous model turn")
	}
}

// TestLargeAttachmentAndFunctionResultBody 核对请求同时带大附件与含大段 Base64 的函数结果时，发往上游的正文是合法 JSON，两份数据各保持原值
func TestLargeAttachmentAndFunctionResultBody(t *testing.T) {
	picture := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte("PNG<&>data"), 9000))
	result := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte("tool image"), 9000))
	body, proofAt, parts, proofPart, _, err := encodeGenerateContentPrepared(GenerateRequest{
		Model: "gemini-flash-latest",
		Contents: []Content{
			{Role: RoleUser, Parts: []Part{{Text: "check"}, {InlineData: NewLazyBlob("image/png", []byte(picture))}}},
			{Role: RoleAssistant, Parts: []Part{{FunctionCall: &FunctionCall{ID: "c1", Name: "fetch_img", Arguments: json.RawMessage(`{}`)}}}},
			{Role: RoleUser, Parts: []Part{{FunctionResult: &FunctionResult{ID: "c1", Name: "fetch_img", Content: json.RawMessage(`{"data":"` + result + `"}`)}}}},
		},
	}, GenerationDefaults{}, RequestContext{})
	if err != nil {
		t.Fatal(err)
	}
	full, _ := materializeProtectedBody(ProtectedRequest{Body: body, BodyParts: parts, ProofAt: proofAt, ProofPart: proofPart})
	var wire any
	if err := json.Unmarshal(full, &wire); err != nil {
		t.Fatalf("正文不是合法 JSON：%v", err)
	}
	found := map[string]int{}
	var walk func(value any)
	walk = func(value any) {
		switch value := value.(type) {
		case string:
			found[value]++
		case []any:
			for _, item := range value {
				walk(item)
			}
		}
	}
	walk(wire)
	if found[picture] != 1 || found[result] != 1 {
		t.Fatalf("附件出现 %d 次、函数结果出现 %d 次，应各 1 次", found[picture], found[result])
	}
}

type stubPageGeneratorOnlyBytes struct {
	workerRuntime
	seenBody []byte
}

func (s *stubPageGeneratorOnlyBytes) Generate(context.Context, camoufoxnative.GenerateTurn) (*camoufoxnative.ProtectedResponse, error) {
	return nil, nil
}
func (s *stubPageGeneratorOnlyBytes) ContinuesFunctionCall(body []byte) bool {
	s.seenBody = body
	return len(body) > 0 && json.Valid(body)
}

type stubPageGeneratorContents struct {
	workerRuntime
	seenContents []json.RawMessage
}

func (s *stubPageGeneratorContents) Generate(context.Context, camoufoxnative.GenerateTurn) (*camoufoxnative.ProtectedResponse, error) {
	return nil, nil
}
func (s *stubPageGeneratorContents) ContinuesFunctionCall([]byte) bool { return false }
func (s *stubPageGeneratorContents) ContinuesFunctionCallContents(contents []json.RawMessage) bool {
	s.seenContents = contents
	return len(contents) == 3
}

func TestNativeWorkerGeneratorContinuesFunctionCallWithBodyParts(t *testing.T) {
	bigImg := bytes.Repeat([]byte("E"), 8192)
	bigLazy := NewLazyBlob("image/png", []byte(base64.StdEncoding.EncodeToString(bigImg)))
	req := GenerateRequest{
		Model: "gemini-2.5-pro",
		Contents: []Content{
			{Role: RoleUser, Parts: []Part{{Text: "analyze"}, {InlineData: bigLazy}}},
			{Role: RoleAssistant, Parts: []Part{{FunctionCall: &FunctionCall{ID: "c1", Name: "lookup", Arguments: json.RawMessage(`{"k":"v"}`)}}}},
			{Role: RoleUser, Parts: []Part{{FunctionResult: &FunctionResult{ID: "c1", Name: "lookup", Content: json.RawMessage(`{"ans":42}`)}}}},
		},
	}
	body, proofAt, parts, proofPart, meta, err := encodeGenerateContentPrepared(req, GenerationDefaults{}, RequestContext{})
	if err != nil {
		t.Fatal(err)
	}
	if len(body) != 0 || len(parts) == 0 {
		t.Fatalf("expected BodyParts-only output for >4KiB lazy blob, got body=%d parts=%d", len(body), len(parts))
	}
	pr := ProtectedRequest{
		URL:       makerSuiteRPCURL + "GenerateContent",
		Body:      body,
		BodyParts: parts,
		ProofAt:   proofAt,
		ProofPart: proofPart,
		Meta:      meta,
	}

	// 1. 实现 functionContentsContinuer（如 Camoufox Worker）：直接接收归一化指纹切片，无需拼整包
	rtContents := &stubPageGeneratorContents{}
	w1 := &NativeWorker{runtime: rtContents}
	if _, ok := w1.generator(context.Background(), pr); !ok || len(rtContents.seenContents) != 3 {
		t.Fatalf("generator with functionContentsContinuer failed: ok=%v len=%d", ok, len(rtContents.seenContents))
	}

	// 2. 仅实现旧 functionContinuer([]byte)：应拼齐 BodyParts 而非传入 nil
	rtBytes := &stubPageGeneratorOnlyBytes{}
	w2 := &NativeWorker{runtime: rtBytes}
	if _, ok := w2.generator(context.Background(), pr); !ok || len(rtBytes.seenBody) == 0 {
		t.Fatalf("generator with legacy functionContinuer failed: ok=%v bodyLen=%d", ok, len(rtBytes.seenBody))
	}
}

type quotaPageUploaderStub struct {
	workerRuntime
	inlinedCalls  atomic.Int32
	uploadedCalls atomic.Int32
}

func (u *quotaPageUploaderStub) beforeUpload(context.Context, bool) string { return "" }
func (u *quotaPageUploaderStub) driveDenied(context.Context) bool          { return false }
func (u *quotaPageUploaderStub) uploaded(_ context.Context, _ []FileRef, _ pageDrive) {
	u.uploadedCalls.Add(1)
}
func (u *quotaPageUploaderStub) inlined(_ context.Context, _ bool, files []inlineFile, _ func(context.Context, []byte) ([]byte, error)) {
	if len(files) > 0 {
		u.inlinedCalls.Add(1)
	}
}

func TestUploadInlineMediaCachedQuotaExceededSkipsUploadAndCallsInlineOnPage(t *testing.T) {
	quotaErr := &RPCError{
		Method:     "DriveUpload",
		StatusCode: http.StatusForbidden,
		Message:    `{"error":{"errors":[{"domain":"usageLimits","reason":"storageQuotaExceeded","message":"The user's Drive storage quota has been exceeded."}],"code":403}}`,
	}
	tr := &asyncDriveStubTransport{uploadErr: quotaErr}
	acct := &Account{ID: "quotacache@example.com", Config: AccountConfig{Label: "qc", Enabled: true}, State: AccountReady}
	pool := NewAccountPool([]*Account{acct}, 1)
	svc := NewPooledService(pool, NewClient(ClientOptions{Transport: tr}))
	up := &quotaPageUploaderStub{}
	worker := &NativeWorker{accountID: acct.ID, runtime: up}
	pageWorkers.Store(acct.ID, worker)
	defer pageWorkers.CompareAndDelete(acct.ID, worker)

	lease, err := pool.AcquireAccount(context.Background(), acct.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Release()

	// 1. 首次 >6 MiB 同步上传撞满配额：回落内联，应调 inlined 而非用空列表调 uploaded
	big7m := make([]byte, (7<<20)+16)
	big7m[0] = 0x89
	rew1, c1, err := svc.UploadInlineMediaToLease(ContextWithAccountLease(context.Background(), lease), lease, []Content{{
		Role: RoleUser, Parts: []Part{{InlineData: NewBlob("image/png", big7m), DisplayName: "big1.png"}},
	}}, nil, false)
	if err != nil || rew1[0].Parts[0].InlineData == nil {
		t.Fatalf("first quota-exceeded fallback failed: err=%v part=%+v", err, rew1)
	}
	_ = c1.Cleanup()
	if up.inlinedCalls.Load() != 1 || up.uploadedCalls.Load() != 0 {
		t.Fatalf("first quota fallback page hooks: inlined=%d uploaded=%d want 1/0", up.inlinedCalls.Load(), up.uploadedCalls.Load())
	}
	uploadsAfterFirst := tr.uploads.Load()

	// 2. 已缓存满配额后：小附件 (1 MiB) 不起后台上传，大附件 (7 MiB) 不再重传，两者均直接内联且调 inlined
	small1m := make([]byte, 1<<20)
	small1m[0] = 0x89
	rew2, c2, err := svc.UploadInlineMediaToLease(ContextWithAccountLease(context.Background(), lease), lease, []Content{{
		Role: RoleUser, Parts: []Part{{InlineData: NewBlob("image/png", small1m), DisplayName: "small.png"}},
	}}, nil, false)
	if err != nil || rew2[0].Parts[0].InlineData == nil {
		t.Fatalf("cached quota small fallback failed: err=%v", err)
	}
	svc.waitAsyncInlineUploads()
	_ = c2.Cleanup()

	big7m2 := make([]byte, (7<<20)+32)
	big7m2[0] = 0x8a
	rew3, c3, err := svc.UploadInlineMediaToLease(ContextWithAccountLease(context.Background(), lease), lease, []Content{{
		Role: RoleUser, Parts: []Part{{InlineData: NewBlob("image/png", big7m2), DisplayName: "big2.png"}},
	}}, nil, false)
	if err != nil || rew3[0].Parts[0].InlineData == nil {
		t.Fatalf("cached quota large fallback failed: err=%v", err)
	}
	_ = c3.Cleanup()

	if tr.uploads.Load() != uploadsAfterFirst {
		t.Fatalf("cached quota-exceeded account still issued %d extra Drive uploads", tr.uploads.Load()-uploadsAfterFirst)
	}
	if up.inlinedCalls.Load() != 3 || up.uploadedCalls.Load() != 0 {
		t.Fatalf("cached quota page hooks: inlined=%d uploaded=%d want 3/0", up.inlinedCalls.Load(), up.uploadedCalls.Load())
	}

	// 3. 已缓存满配额的 Interaction 请求：PDF 直接内联，上游不接受内联的压缩包返回 400 QuotaExceeded，都不发上传
	rew4, c4, err := svc.UploadInlineMediaToLease(ContextWithAccountLease(context.Background(), lease), lease, []Content{{
		Role: RoleUser, Parts: []Part{{InlineData: NewBlob("application/pdf", []byte("%PDF-1.4 sample")), DisplayName: "doc.pdf"}},
	}}, nil, true)
	if err != nil || rew4[0].Parts[0].InlineData == nil {
		t.Fatalf("cached quota interaction pdf fallback failed: err=%v", err)
	}
	_ = c4.Cleanup()
	_, _, err = svc.UploadInlineMediaToLease(ContextWithAccountLease(context.Background(), lease), lease, []Content{{
		Role: RoleUser, Parts: []Part{{InlineData: NewBlob("application/zip", []byte("PK")), DisplayName: "doc.zip"}},
	}}, nil, true)
	var driveErr *InlineMediaDriveRequiredError
	if !errors.As(err, &driveErr) || !driveErr.QuotaExceeded || driveErr.DriveOnlyMIME != "application/zip" || driveErr.HTTPStatus() != http.StatusBadRequest {
		t.Fatalf("cached quota interaction zip err=%v want QuotaExceeded+DriveOnlyMIME 400", err)
	}
	if tr.uploads.Load() != uploadsAfterFirst {
		t.Fatalf("cached quota interaction attachments still uploaded to Drive")
	}
	if !pool.DriveFull() {
		t.Fatal("DriveFull must report the account whose Drive storage is full")
	}
}

// waitAsyncInlineUploads 等待所有进行中的后台内联附件上传退出
func (s *PooledService) waitAsyncInlineUploads() {
	s.asyncInlineUploads.Wait()
}
