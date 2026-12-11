package app

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/api"
)

// OpenBidi 调度候选账户建立实时会话，挂载 WAA 恢复回调并将生命周期绑定到当前生成服务
// 协议帧与建连约定见 docs/protocol.md「Live 与 Robotics WebSocket」
func (service *trackedService) OpenBidi(ctx context.Context, request aistudio.BidiRequest) (*aistudio.BidiSession, error) {
	request.Model = service.mappedModel(request.Model)
	api.SetAccessLogTarget(ctx, request.Model, "")
	request.Model = service.catalogModelID(ctx, request.Model)
	if err := service.modelUnavailable(request.Model); err != nil {
		api.SetAccessLogError(ctx, err)
		return nil, err
	}
	requestCtx, cancel, err := service.bidiRequestContext(ctx)
	if err != nil {
		api.SetAccessLogError(ctx, err)
		return nil, err
	}
	if request.AccountID == "" && len(request.AllowedAccountIDs) == 0 {
		request.AllowedAccountIDs, err = service.bidiCandidates(requestCtx, request.Model, request.ModelAccessScope)
		if err != nil {
			err = endedRequestError(requestCtx, err)
			api.SetAccessLogError(ctx, err)
			cancel()
			return nil, err
		}
	}
	workerGenerations := make(map[string]uint64)
	recoveredWorkers := make(map[string]struct{})
	request.ObserveWAARuntime = func(accountID string, generation uint64) {
		workerGenerations[accountID] = generation
	}
	request.ObserveModelAccessChange = service.publishModelAccess
	request.ObserveAccountFailure = func(accountID string, cause error) {
		service.requests.log(service.accountLabel(accountID), "WARN", "账号切换", attemptFields(strings.TrimPrefix(request.Model, "models/"), cause)...)
	}
	request.RecoverWAARuntime = func(recoveryCtx context.Context, accountID string, cause error) (bool, error) {
		workerFailed := service.workers.WorkerFailed(accountID)
		waaRuntimeFailed := aistudio.DefinitiveWAARuntimeFailure(cause)
		workerReplaced := errors.Is(cause, errAccountWorkerReplaced)
		if recoveryCtx.Err() != nil || !needsWAARuntimeRecovery(cause, workerFailed, workerReplaced) {
			return false, nil
		}
		expectedGeneration := workerGenerations[accountID]
		recovered, _, recoveryErr := service.recoverWorkerOnce(
			recoveryCtx, accountID, expectedGeneration, recoveredWorkers,
			true, workerFailed || waaRuntimeFailed,
		)
		return recovered, recoveryErr
	}
	requestCtx = aistudio.ContextWithAccountSelectionObserver(requestCtx, func(lease *aistudio.AccountLease) {
		account := lease.Account()
		workerGenerations[account.ID] = service.workers.WorkerGeneration(account.ID)
		api.SetAccessLogTarget(ctx, request.Model, account.Config.Label)
	})
	session, err := service.service.(aistudio.BidiService).OpenBidi(requestCtx, request)
	if err != nil {
		err = endedRequestError(requestCtx, err)
		api.SetAccessLogError(ctx, err)
		cancel()
		return nil, err
	}
	api.SetAccessLogChannel(ctx, string(session.Channel()))
	return session, nil
}

// WorkerGeneration 返回当前 preparer 对应账户的 Worker 代次，供 aistudio 按可选接口记录观测代次
func (preparer *accountWorkerPreparer) WorkerGeneration() uint64 {
	return preparer.account.generation.Load()
}

// bidiCandidates 按已有 Worker 与实测资格优先的顺序列出支持实时会话的账户，全部冷却时按排队上限等待恢复
func (service *trackedService) bidiCandidates(ctx context.Context, model string, modelAccessScope string) ([]string, error) {
	modelID := strings.TrimPrefix(strings.TrimSpace(model), "models/")
	var cooled time.Duration
	for {
		groups, err := service.pool.ClassifyCandidates(
			ctx,
			aistudio.AccountSelection{
				ModelID: modelID, ModelAccessScope: modelAccessScope, Method: service.pool.BidiMethod(modelID),
			},
			service.workers.WarmAccountIDs(),
		)
		if err != nil {
			return nil, err
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		warmAvailable := append(append([]string(nil), groups.WarmReady...), groups.WarmAvailable...)
		candidates := service.preferBidiAccounts(warmAvailable, modelID, modelAccessScope)
		candidates = append(candidates, service.preferBidiAccounts(groups.StandbyReady, modelID, modelAccessScope)...)
		candidates = append(candidates, service.preferBidiAccounts(groups.WarmBusy, modelID, modelAccessScope)...)
		candidates = append(candidates, service.preferBidiAccounts(groups.StandbyBusy, modelID, modelAccessScope)...)
		if len(candidates) > 0 {
			return candidates, nil
		}
		if err := waitAllCooling(ctx, modelID, groups.EarliestCooldown, &cooled); err != nil {
			return nil, err
		}
	}
}

// preferBidiAccounts 在实测资格分组内按账户策略排列候选
func (service *trackedService) preferBidiAccounts(accountIDs []string, modelID string, modelAccessScope string) []string {
	scope := modelAccessScope
	if scope == "" {
		scope = modelID
	}
	candidates := service.pool.OrderCandidates(accountIDs, scope)
	if modelAccessScope == "" {
		return candidates
	}
	states := service.pool.CandidateStatesForScope(candidates, modelID, modelAccessScope)
	verified := make([]string, 0, len(candidates))
	unverified := make([]string, 0, len(candidates))
	for _, accountID := range candidates {
		if states[accountID].ModelAccess == aistudio.ModelAccessVerified {
			verified = append(verified, accountID)
			continue
		}
		unverified = append(unverified, accountID)
	}
	return append(verified, unverified...)
}

// bidiRequestContext 在 lifecycleMu 下校验生成服务运行态，并将实时会话 ctx 绑定到 service.dataContext
// 生成服务停止取消 dataContext 时联动取消会话；调用方须在失败或结束时执行返回的取消函数以注销监听
func (service *trackedService) bidiRequestContext(ctx context.Context) (context.Context, context.CancelFunc, error) {
	service.lifecycleMu.Lock()
	if service.state.Load() != serviceRunning || service.dataContext == nil {
		service.lifecycleMu.Unlock()
		return nil, nil, service.stoppedError()
	}
	requestCtx, cancel := context.WithCancel(aistudio.ContextWithServiceRun(ctx, service.dataContext))
	stopData := context.AfterFunc(service.dataContext, cancel)
	context.AfterFunc(requestCtx, func() {
		stopData()
	})
	service.lifecycleMu.Unlock()
	return requestCtx, func() {
		stopData()
		cancel()
	}, nil
}
