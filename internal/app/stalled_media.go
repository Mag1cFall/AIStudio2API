package app

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

// mediaStallFloor 是被取消的请求等响应头累计多久才视为附件没有被上游处理的下限，长思考模型之外带附件的请求约九成在这个时长内收到首个事件
const mediaStallFloor = 20 * time.Second

// attemptMedia 是一次尝试发往上游时引用的 Drive 文件，files 为内联附件上传成的文件 ID，userFiles 表示另引用了用户上传的文件
type attemptMedia struct {
	files     []string
	userFiles bool
	timing    *requestPreparationTiming
}

// mediaWaits 按文件 ID 累计被取消的请求等响应头的时长，文件收到响应头或到期后清除，mu 保护 waits
type mediaWaits struct {
	mu    sync.Mutex
	waits map[string]time.Duration
}

// add 为 files 各累计 waited，返回累计达到 limit 的文件并清除它们的累计
func (waits *mediaWaits) add(files []string, waited, limit time.Duration) []string {
	waits.mu.Lock()
	defer waits.mu.Unlock()
	if waits.waits == nil {
		waits.waits = make(map[string]time.Duration)
	}
	var reached []string
	for _, id := range files {
		if waits.waits[id] += waited; waits.waits[id] >= limit {
			delete(waits.waits, id)
			reached = append(reached, id)
		}
	}
	return reached
}

// clear 清除 files 的累计
func (waits *mediaWaits) clear(files []string) {
	waits.mu.Lock()
	defer waits.mu.Unlock()
	for _, id := range files {
		delete(waits.waits, id)
	}
}

// unansweredMediaError 是引用附件的请求没有收到响应头就超时的错误，note 说明附件可能没有被处理与用户能做的操作
type unansweredMediaError struct {
	err  error
	note string
}

func (e *unansweredMediaError) Error() string {
	return e.err.Error() + "；" + e.note
}

func (e *unansweredMediaError) Is(target error) bool {
	return errors.Is(e.err, target)
}

// unansweredMedia 返回尝试引用的 Drive 文件与已等响应头的时长，没有引用文件、没有发往上游或已收到响应头时第一个返回值为 nil
func (attempt *generateAttempt) unansweredMedia(now time.Time) (*attemptMedia, time.Duration) {
	media := attempt.media.Load()
	if media == nil {
		return nil, 0
	}
	waited, waiting := media.timing.awaitingHeader(now)
	if !waiting {
		return nil, 0
	}
	return media, waited
}

// mediaStallWait 返回该模型与通道被取消的请求等响应头累计多久使附件到期：近期首字等待的 p95，样本不足时为 mediaStallFloor
func (service *trackedService) mediaStallWait(modelID string, channel aistudio.Channel) time.Duration {
	p95, samples := service.requests.firstEvents.p95(modelID, string(channel), time.Now())
	if samples < firstEventMinSamples {
		return mediaStallFloor
	}
	return max(p95, mediaStallFloor)
}

// settleStalledMedia 处理没有收到响应头就结束的尝试引用的 Drive 文件：超时，或被取消的请求累计等满 mediaStallWait 时，使内联附件到期，下一次重新上传
// 超时时返回写给用户的说明，其余情况为空
func (service *trackedService) settleStalledMedia(requestCtx context.Context, requestID, modelID string, attempt *generateAttempt) string {
	media, waited := attempt.unansweredMedia(time.Now())
	if media == nil {
		return ""
	}
	var firstEvent *firstEventTimeoutError
	timedOut := errors.As(attempt.err, &firstEvent) || errors.Is(requestCtx.Err(), context.DeadlineExceeded)
	switch {
	case timedOut:
		service.expireMedia(requestCtx, requestID, attempt, media.files, waited)
	case requestCtx.Err() != nil:
		reached := service.mediaWaits.add(media.files, waited, service.mediaStallWait(modelID, attempt.lease.Channel()))
		service.expireMedia(requestCtx, requestID, attempt, reached, waited)
		return ""
	default:
		return ""
	}
	if media.userFiles {
		return "可能是请求引用的文件没有被上游处理，请重新上传该文件后再试"
	}
	return "可能是请求的附件没有被上游处理，再次发送时会重新上传"
}

// expireMedia 使尝试引用的内联附件 files 到期并记入请求日志，waited 为本次等响应头的时长
func (service *trackedService) expireMedia(ctx context.Context, requestID string, attempt *generateAttempt, files []string, waited time.Duration) {
	if len(files) == 0 {
		return
	}
	service.mediaWaits.clear(files)
	if err := service.pool.ExpireInlineMedia(context.WithoutCancel(ctx), attempt.lease.Account().ID, files); err != nil {
		service.requests.logRequestProgress(requestID, attempt.accountLabel, "WARN", "附件记录更新失败", "error", err)
		return
	}
	service.requests.logRequestProgress(requestID, attempt.accountLabel, "WARN", "上游一直没有响应引用附件的请求，下次重新上传附件", "waited", waited, "files", len(files))
}
