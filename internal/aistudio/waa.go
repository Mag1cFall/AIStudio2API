package aistudio

import (
	"context"
	"crypto/sha256"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// ProtectedRequest 表示需要 WAA 保护的 AI Studio 请求
// Proof 非空时直接写入并发送；ProofAt 为 Body 中 proof 占位 null 的起始字节偏移
// BodyParts 非空时按分段零拷贝发送，ProofPart 指定 proof 占位段下标
type ProtectedRequest struct {
	URL        string
	Headers    http.Header
	Body       []byte
	BodyParts  [][]byte
	ProofAt    int
	ProofPart  int
	Prompt     string
	PagePrompt string
	Proof      string
	// Digest 是直接作为 proof 摘要的 binding，为空时取 Prompt 的 SHA-256
	Digest string
	// Meta 是预解析的 GenerateContent 轻量元数据，为空时按需从 Body 解析
	Meta *GenerateBodyMeta
}

// proofDigest 返回 proof 绑定摘要，优先取 Digest，为空时取 Prompt 的十六进制 SHA-256
func proofDigest(request ProtectedRequest) string {
	if request.Digest != "" {
		return request.Digest
	}
	return fmt.Sprintf("%x", sha256.Sum256([]byte(request.Prompt)))
}

// bodyMeta 返回 GenerateContent 请求的轻量元数据：已预填直接返回，仅传 Body 时单遍解析
func (request ProtectedRequest) bodyMeta() *GenerateBodyMeta {
	if request.Meta != nil {
		return request.Meta
	}
	if strings.HasSuffix(request.URL, "/GenerateContent") && len(request.Body) > 0 {
		return parseGenerateBodyMeta(request.Body)
	}
	return nil
}

// followUp 是受保护请求发出 Delay 后以相同请求头发出的伴随请求，响应被丢弃
type followUp struct {
	URL   string
	Body  []byte
	Delay time.Duration
}

type followUpKey struct{}

// withFollowUp 返回携带伴随请求的上下文，SpiderMonkey runtime 发出受保护请求时同时安排它
func withFollowUp(ctx context.Context, item followUp) context.Context {
	return context.WithValue(ctx, followUpKey{}, item)
}

func followUpFrom(ctx context.Context) (followUp, bool) {
	item, ok := ctx.Value(followUpKey{}).(followUp)
	return item, ok
}

// PreparedProtectedRequest 表示已取得 proof 的受保护请求
// Body 为原正文，BodyParts 非空时按分段零拷贝发送，发送时在 ProofAt 或 ProofPart 处写入 Proof
// PagePrompt 为页面输入框中的提示词；由页面界面运行的请求 Proof 为空
type PreparedProtectedRequest struct {
	Body       []byte
	BodyParts  [][]byte
	ProofAt    int
	ProofPart  int
	Headers    http.Header
	Proof      string
	PagePrompt string
}

// Payload 返回写入 proof 后的完整正文
func (prepared PreparedProtectedRequest) Payload() []byte {
	if len(prepared.BodyParts) > 0 {
		return newProtectedBodyFromRequest(ProtectedRequest{BodyParts: prepared.BodyParts, ProofPart: prepared.ProofPart, Proof: prepared.Proof}).Bytes()
	}
	return newProtectedBody(prepared.Body, prepared.ProofAt, prepared.Proof).Bytes()
}

// WorkerPhase 表示账户 runtime 当前阶段
type WorkerPhase string

const (
	// WorkerReady 表示 runtime 可以接受请求
	WorkerReady WorkerPhase = "ready"
	// WorkerBusy 表示 runtime 正在处理受保护请求
	WorkerBusy WorkerPhase = "busy"
	// WorkerClosing 表示 runtime 正在关闭
	WorkerClosing WorkerPhase = "closing"
	// WorkerClosed 表示 runtime 已关闭
	WorkerClosed WorkerPhase = "closed"
	// WorkerFailed 表示 runtime 已失效
	WorkerFailed WorkerPhase = "failed"
)

// WorkerState 表示账户 runtime 的可观察状态
type WorkerState struct {
	AccountID string
	Phase     WorkerPhase
	PID       int
	RuntimeID string
	PageURL   string
}
