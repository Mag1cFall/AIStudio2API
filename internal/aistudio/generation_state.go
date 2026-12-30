package aistudio

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
)

// regenerations 是一个请求没有正文、函数调用与媒体时重新生成的次数上限，换到其他账户的也计入
const regenerations = 3

// GenerationState 是一个请求的各次生成共用的状态，重新生成与换号都按它判断能否再次发送
type GenerationState struct {
	regenerated  atomic.Int32
	unrepeatable atomic.Bool
	// guarded 表示声明的工具不能执行两次，stage 是最近一次发送到了哪一步
	guarded atomic.Bool
	stage   atomic.Int32
}

const (
	// stageUnsent 表示请求没有发出，或上游以 4xx 拒绝、没有开始执行
	stageUnsent int32 = iota
	// stageSent 表示请求已发出，上游没有回应
	stageSent
	// stageAnswered 表示上游已有回应
	stageAnswered
)

type generationStateKey struct{}

// ContextWithGenerationState 返回各次生成共用 state 的上下文，tools 是请求声明的工具
func ContextWithGenerationState(ctx context.Context, state *GenerationState, tools Tools) context.Context {
	state.guarded.Store(tools.Unrepeatable())
	return context.WithValue(ctx, generationStateKey{}, state)
}

// generationState 返回请求共用的生成状态，上下文没有时返回只用于本次生成的新状态
func generationState(ctx context.Context) *GenerationState {
	if state, ok := ctx.Value(generationStateKey{}).(*GenerationState); ok {
		return state
	}
	return &GenerationState{}
}

// claim 领取一次重新生成，返回这是第几次，次数已用完时返回 0；原请求与备用请求可以同时领取
func (state *GenerationState) claim() int32 {
	for {
		used := state.regenerated.Load()
		if used >= regenerations {
			return 0
		}
		if state.regenerated.CompareAndSwap(used, used+1) {
			return used + 1
		}
	}
}

// Exhausted 表示重新生成的次数已用完
func (state *GenerationState) Exhausted() bool {
	return state.regenerated.Load() >= regenerations
}

// Unrepeatable 表示再次发送请求会重复已经生效的操作：上游已调用 MCP 工具，或 agent 后台任务已开始输出
func Unrepeatable(ctx context.Context) bool {
	return generationState(ctx).unrepeatable.Load()
}

// Restart 记下新的一次发送还没有发出请求
func (state *GenerationState) Restart() {
	state.stage.Store(stageUnsent)
}

// resendable 表示以 err 失败的发送没有让声明的 MCP 工具执行，依据见 docs/protocol.md「MCP 请求的重发」；err 为 nil 表示上游正常结束
func (state *GenerationState) resendable(err error) bool {
	if err == nil || !state.guarded.Load() {
		return true
	}
	stage := state.stage.Load()
	return stage == stageUnsent || stage == stageSent && connectionLost(err)
}

// Resendable 表示请求以 err 失败后能否再次发送，重新生成、换号与恢复后的重放都以它为准
func Resendable(ctx context.Context, err error) bool {
	state := generationState(ctx)
	return !state.unrepeatable.Load() && state.resendable(err)
}

// UnresentError 是声明 MCP 服务器的请求失败后没有再次发送的错误
type UnresentError struct {
	Err error
}

func (e *UnresentError) Error() string {
	return fmt.Sprintf("%v；MCP 工具可能已经执行，没有自动重试", e.Err)
}

func (e *UnresentError) Unwrap() error {
	return e.Err
}

// NotResent 返回不再发送的请求的错误，声明 MCP 服务器时写明没有重试的原因
func NotResent(ctx context.Context, err error) error {
	var unresent *UnresentError
	if err == nil || !generationState(ctx).guarded.Load() || errors.As(err, &unresent) {
		return err
	}
	return &UnresentError{Err: err}
}
