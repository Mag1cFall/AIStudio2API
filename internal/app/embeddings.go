package app

import (
	"context"
	"errors"
	"strings"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/api"
)

// Embed 调度 Build 通道账户执行 embedding，登记活动请求、访问日志与 WAA 恢复回调（见 docs/protocol.md「Embeddings」）
func (service *trackedService) Embed(ctx context.Context, request aistudio.EmbeddingRequest) (aistudio.EmbeddingResult, error) {
	request.Model = service.mappedModel(request.Model)
	api.SetAccessLogTarget(ctx, request.Model, "")
	api.StartAccessLog(ctx)
	request.Model = service.catalogModelID(ctx, request.Model)
	modelID := strings.TrimPrefix(strings.TrimSpace(request.Model), "models/")
	if err := service.modelUnavailable(request.Model); err != nil {
		api.SetAccessLogError(ctx, err)
		return aistudio.EmbeddingResult{}, err
	}
	requestCtx, cancel, err := service.dataRequestContext(ctx)
	if err != nil {
		api.SetAccessLogError(ctx, err)
		return aistudio.EmbeddingResult{}, err
	}
	defer cancel()
	service.requests.start(aistudio.GenerateRequest{ID: request.ID, Model: request.Model}, cancel)
	request.CandidateAccountIDs, err = service.embeddingCandidates(requestCtx, modelID)
	if err != nil {
		err = endedRequestError(requestCtx, err)
		api.SetAccessLogError(requestCtx, err)
		service.requests.finish(request.ID, finalRequestState(err))
		return aistudio.EmbeddingResult{}, err
	}
	workerGenerations := make(map[string]uint64)
	recoveredWorkers := make(map[string]struct{})
	request.ObserveAccountFailure = func(accountID string, cause error) {
		service.requests.logRequestProgress(request.ID, service.accountLabel(accountID), "WARN", "账号切换", attemptFields(modelID, cause)...)
	}
	request.RecoverWAARuntime = func(recoveryCtx context.Context, accountID string, cause error) (bool, error) {
		workerFailed := service.workers.WorkerFailed(accountID)
		workerReplaced := errors.Is(cause, errAccountWorkerReplaced)
		if recoveryCtx.Err() != nil || !needsWAARuntimeRecovery(cause, workerFailed, workerReplaced) {
			return false, nil
		}
		recovered, _, recoveryErr := service.recoverWorkerOnce(
			recoveryCtx, accountID, workerGenerations[accountID], recoveredWorkers,
			true, workerFailed || aistudio.DefinitiveWAARuntimeFailure(cause),
		)
		if recovered && recoveryErr == nil {
			service.requests.logRequestProgress(request.ID, service.accountLabel(accountID), "WARN", "WAA Worker 重建，重放当前请求", "model", modelID)
		}
		return recovered, recoveryErr
	}
	observed := aistudio.ContextWithAccountSelectionObserver(requestCtx, func(lease *aistudio.AccountLease) {
		account := lease.Account()
		workerGenerations[account.ID] = service.workers.WorkerGeneration(account.ID)
		api.SetAccessLogChannel(requestCtx, string(aistudio.ChannelBuild))
		api.SetAccessLogTarget(requestCtx, modelID, account.Config.Label)
		api.MarkAccessLogScheduled(requestCtx)
		service.requests.markRunning(request.ID, account.ID, account.Config.Label)
		service.requests.markChannel(request.ID, string(aistudio.ChannelBuild))
	})
	result, err := service.service.(aistudio.EmbeddingService).Embed(observed, request)
	err = endedRequestError(requestCtx, err)
	if err == nil {
		api.SetAccessLogGenerationResult(requestCtx, &aistudio.Usage{InputTokens: result.TokenCount, TotalTokens: result.TokenCount}, 0)
	}
	api.SetAccessLogError(requestCtx, err)
	service.requests.finish(request.ID, finalRequestState(err))
	return result, err
}

// embeddingCandidates 按已有 Worker 优先的顺序列出 Build 通道支持 embedding 模型的账户
func (service *trackedService) embeddingCandidates(ctx context.Context, modelID string) ([]string, error) {
	groups, err := service.pool.ClassifyCandidates(
		ctx, aistudio.AccountSelection{ModelID: modelID, Method: "embedContent"}, service.workers.WarmAccountIDs(),
	)
	if err != nil {
		return nil, err
	}
	standbyReady, readyBusyErr := service.workers.runtimeAvailable(groups.StandbyReady)
	standbyBusy, standbyBusyErr := service.workers.runtimeAvailable(groups.StandbyBusy)
	candidates := service.pool.OrderCandidates(append(append([]string(nil), groups.WarmReady...), groups.WarmAvailable...), modelID)
	candidates = append(candidates, service.pool.OrderCandidates(standbyReady, modelID)...)
	candidates = append(candidates, service.pool.OrderCandidates(groups.WarmBusy, modelID)...)
	candidates = append(candidates, service.pool.OrderCandidates(standbyBusy, modelID)...)
	if len(candidates) == 0 {
		if !groups.EarliestCooldown.Until.IsZero() {
			return nil, &aistudio.AllCoolingError{ModelID: modelID, Until: groups.EarliestCooldown.Until, Reason: groups.EarliestCooldown.Reason}
		}
		if busyErr := errors.Join(readyBusyErr, standbyBusyErr); busyErr != nil {
			return nil, busyErr
		}
		return nil, aistudio.ErrNoEligibleAccount
	}
	return candidates, nil
}

// Embed 持 manager.mu 读锁将 embedding 请求转发给当前生成服务
func (manager *runtimeManager) Embed(ctx context.Context, request aistudio.EmbeddingRequest) (aistudio.EmbeddingResult, error) {
	manager.mu.RLock()
	defer manager.mu.RUnlock()
	return manager.current.service.(aistudio.EmbeddingService).Embed(ctx, request)
}

// DoProtectedBuild 在认证失败后续签同一账户并重放 Build 代理请求
func (transport *authRetryProtectedTransport) DoProtectedBuild(
	ctx context.Context,
	selection aistudio.AccountSelection,
	page string,
	rpc aistudio.RPCRequest,
) (*aistudio.RPCResponse, error) {
	return transport.refresher.do(ctx, rpc.Method, func() (*aistudio.RPCResponse, error) {
		return transport.transport.(aistudio.BuildProtectedTransport).DoProtectedBuild(ctx, selection, page, rpc)
	})
}

var _ aistudio.EmbeddingService = (*trackedService)(nil)
var _ aistudio.EmbeddingService = (*runtimeManager)(nil)
var _ aistudio.BuildProtectedTransport = (*authRetryProtectedTransport)(nil)
