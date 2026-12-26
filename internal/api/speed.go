package api

// SpeedWarning 标识全程流式平均速度存在明显异常时的原因码，空字符串表示无需标黄警示
const (
	// SpeedWarningBuffered 表示全程流式输出集中在短窗口内爆发，原流式速率异常虚高
	SpeedWarningBuffered = "buffered"
	// SpeedWarningStalled 表示首字之后输出途中出现较长停顿
	SpeedWarningStalled = "stalled"
)

// SpeedNoteWholeRequest 表示该速度按上游有效整次请求耗时估算，不标黄，悬停时说明口径
const SpeedNoteWholeRequest = "whole_request"

const (
	speedShortWindowMS       = 500.0
	speedMinStreamChunks     = 3
	speedBufferedSpanRatio   = 0.35
	speedBufferedMultiplier  = 2.5
	speedBufferedMaxWindowMS = 5000.0
	speedBufferedHighTPS     = 400.0
	speedBufferedChunkTokens = 120.0
	speedStallHardMS         = 10000.0
	speedStallMinMS          = 5000.0
	speedStallSpanRatio      = 0.35
)

// RequestSpeedInput 是计算单次请求平均输出速度所需的耗时、块数与 token 字段，时长单位均为毫秒，AttemptStartMS 是收到请求到最后一次尝试开始的时长
type RequestSpeedInput struct {
	DurationMS        float64
	FirstEventMS      float64
	LastOutputMS      float64
	AttemptStartMS    float64
	ProofMS           float64
	AttemptCount      int
	ReasoningTokens   int64
	ReplyTokens       int64
	FirstOutputTokens int64
	OutputChunks      int
	ReasoningChunks   int
	MaxChunkGapMS     float64
	ToolCalls         int
	NonStream         bool
}

// RequestSpeedResult 是平均输出速度（tokens/s）与异常警示码或口径说明码；无法计算时 TokensPerSecond 为 0
type RequestSpeedResult struct {
	TokensPerSecond float64
	Warning         string
	Note            string
}

// ComputeRequestSpeed 计算请求平均输出速度
// 输出含非流式块（非流式请求、函数调用、不流式思考、首事件即全部输出或不足 3 块）时统一按上游整次耗时估算且不标黄
// 仅对全程流式且出现异常虚高攒发或中途长停顿的请求返回警示码
func ComputeRequestSpeed(in RequestSpeedInput) RequestSpeedResult {
	output := in.ReasoningTokens + in.ReplyTokens
	if output <= 0 || in.DurationMS <= 0 {
		return RequestSpeedResult{}
	}
	endMS := in.DurationMS
	if in.LastOutputMS > 0 && in.LastOutputMS <= in.DurationMS && (in.FirstEventMS <= 0 || in.LastOutputMS >= in.FirstEventMS) {
		endMS = in.LastOutputMS
	}
	upstreamMS := endMS
	if in.AttemptStartMS > 0 && in.AttemptStartMS < endMS {
		upstreamMS = endMS - in.AttemptStartMS
	}
	// 仅在无换号重试时扣除 ProofMS；多尝试请求的 ProofMS 跨尝试累计，已含在 AttemptStartMS 之前
	if in.AttemptCount == 0 && in.ProofMS > 0 && in.ProofMS < upstreamMS {
		upstreamMS -= in.ProofMS
	}
	if upstreamMS < 1 {
		upstreamMS = max(1.0, endMS)
	}
	effectiveTPS := float64(output) / (upstreamMS / 1000.0)

	streamMS := 0.0
	if in.FirstEventMS > 0 && endMS > in.FirstEventMS {
		streamMS = endMS - in.FirstEventMS
	}
	delta := output - in.FirstOutputTokens
	nonStreamThinking := in.ReasoningTokens > 0 && in.OutputChunks > 0 && in.ReasoningChunks < speedMinStreamChunks

	if in.NonStream || in.ToolCalls > 0 || nonStreamThinking ||
		in.FirstEventMS <= 0 || streamMS <= 0 || delta <= 0 ||
		(in.OutputChunks > 0 && in.OutputChunks < speedMinStreamChunks) {
		return RequestSpeedResult{TokensPerSecond: effectiveTPS, Note: SpeedNoteWholeRequest}
	}

	streamTPS := float64(delta) / (streamMS / 1000.0)
	if streamMS < speedShortWindowMS {
		if streamTPS > speedBufferedHighTPS {
			return RequestSpeedResult{TokensPerSecond: effectiveTPS, Warning: SpeedWarningBuffered}
		}
		return RequestSpeedResult{TokensPerSecond: effectiveTPS, Note: SpeedNoteWholeRequest}
	}

	bufferedWindow := streamMS < speedBufferedMaxWindowMS || streamTPS > speedBufferedHighTPS
	if bufferedWindow && streamMS < speedBufferedSpanRatio*upstreamMS && streamTPS > speedBufferedMultiplier*effectiveTPS {
		// 有逐块计数时，正常长预填后的平稳文本流每块约 20~60 token，不误判为攒发；大块或思考泄入时判为攒发
		chunkBurst := in.OutputChunks == 0 ||
			float64(delta)/float64(max(in.OutputChunks-1, 1)) > speedBufferedChunkTokens ||
			in.ReasoningTokens > 0
		if chunkBurst {
			return RequestSpeedResult{TokensPerSecond: effectiveTPS, Warning: SpeedWarningBuffered}
		}
	}

	if in.MaxChunkGapMS >= speedStallHardMS ||
		(in.MaxChunkGapMS >= speedStallMinMS && in.MaxChunkGapMS >= speedStallSpanRatio*streamMS) {
		return RequestSpeedResult{TokensPerSecond: streamTPS, Warning: SpeedWarningStalled}
	}
	return RequestSpeedResult{TokensPerSecond: streamTPS}
}
