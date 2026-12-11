package app

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/api"
)

// Transcribe 调度音频转录并记录用量，仅对转录生成阶段失败触发 WAA Worker 恢复（见 docs/protocol.md「Gemini Transcribe」）
func (service *trackedService) Transcribe(
	ctx context.Context,
	request aistudio.TranscriptionRequest,
) (aistudio.TranscriptionResult, error) {
	request.Model = service.mappedModel(request.Model)
	api.SetAccessLogTarget(ctx, request.Model, "")
	api.SetAccessLogGenerationConfig(ctx, request.Config)
	api.SetAccessLogNonStream(ctx)
	api.StartAccessLog(ctx)
	request.Model = service.catalogModelID(ctx, request.Model)
	requestCtx, cancel, err := service.dataRequestContext(ctx)
	if err == nil {
		if err = service.modelUnavailable(request.Model); err != nil {
			cancel()
		}
	}
	if err != nil {
		api.SetAccessLogError(ctx, err)
		service.requests.start(aistudio.GenerateRequest{ID: request.ID, Model: request.Model}, func() {})
		service.requests.finish(request.ID, "failed")
		return aistudio.TranscriptionResult{}, err
	}
	service.requests.start(aistudio.GenerateRequest{
		ID: request.ID, Model: request.Model, Config: request.Config,
	}, cancel)
	request.CandidateAccountIDs, err = service.transcriptionCandidates(requestCtx, request.Model)
	if err != nil {
		err = endedRequestError(requestCtx, err)
		api.SetAccessLogError(requestCtx, err)
		service.requests.finish(request.ID, finalRequestState(err))
		cancel()
		return aistudio.TranscriptionResult{}, err
	}
	workerGenerations := make(map[string]uint64)
	recoveredWorkers := make(map[string]struct{})
	request.ObserveAccountFailure = func(accountID string, cause error) {
		service.requests.logRequestProgress(request.ID, service.accountLabel(accountID), "WARN", "账号切换", attemptFields(strings.TrimPrefix(request.Model, "models/"), cause)...)
	}
	request.RecoverWAARuntime = func(recoveryCtx context.Context, accountID string, cause error) (bool, error) {
		if !aistudio.TranscriptionGenerationFailure(cause) {
			return false, nil
		}
		workerFailed := service.workers.WorkerFailed(accountID)
		workerReplaced := errors.Is(cause, errAccountWorkerReplaced)
		if recoveryCtx.Err() != nil || !needsWAARuntimeRecovery(cause, workerFailed, workerReplaced) {
			return false, nil
		}
		waaRuntimeFailed := aistudio.DefinitiveWAARuntimeFailure(cause)
		expectedGeneration := workerGenerations[accountID]
		recovered, currentGeneration, recoveryErr := service.recoverWorkerOnce(
			recoveryCtx, accountID, expectedGeneration, recoveredWorkers, true, workerFailed || waaRuntimeFailed,
		)
		if recoveryErr != nil {
			return false, recoveryErr
		}
		if !recovered {
			return false, nil
		}
		if !currentGeneration {
			return true, nil
		}
		label := service.accountLabel(accountID)
		modelID := strings.TrimPrefix(request.Model, "models/")
		if workerFailed || waaRuntimeFailed {
			service.requests.logRequestProgress(request.ID, label, "WARN", "WAA Worker 重建", "model", modelID)
		}
		service.requests.logRequestProgress(request.ID, label, "WARN", "WAA Worker 已更新，重放当前请求", "model", modelID)
		return true, nil
	}
	observed := aistudio.ContextWithAccountSelectionObserver(requestCtx, func(lease *aistudio.AccountLease) {
		account := lease.Account()
		workerGenerations[account.ID] = service.workers.WorkerGeneration(account.ID)
		api.SetAccessLogChannel(requestCtx, string(lease.Channel()))
		api.SetAccessLogTarget(requestCtx, request.Model, account.Config.Label)
		service.requests.markRunning(request.ID, account.ID, account.Config.Label)
	})
	result, err := service.service.(aistudio.TranscriptionService).Transcribe(observed, request)
	err = endedRequestError(requestCtx, err)
	api.SetAccessLogFirstEvent(requestCtx, result.FirstEvent, 0)
	api.SetAccessLogGenerationResult(
		requestCtx, &result.Usage, 0,
	)
	api.SetAccessLogTarget(requestCtx, result.ProviderModel, "")
	api.SetAccessLogFinishReason(requestCtx, result.FinishReason)
	api.SetAccessLogError(requestCtx, err)
	service.requests.finish(request.ID, finalRequestState(err))
	cancel()
	return result, err
}

// transcriptionCandidates 按已有 Worker 优先的顺序列出支持转录的账户，全部冷却时按排队上限等待恢复
func (service *trackedService) transcriptionCandidates(ctx context.Context, model string) ([]string, error) {
	modelID := strings.TrimPrefix(strings.TrimSpace(model), "models/")
	var cooled time.Duration
	for {
		groups, err := service.pool.ClassifyCandidates(
			ctx,
			aistudio.AccountSelection{
				ModelID: modelID, ModelAccessScope: modelID,
				Method: "generateContent", Capability: "transcription_output",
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
		candidates := service.pool.OrderCandidates(warmAvailable, modelID)
		candidates = append(candidates, service.pool.OrderCandidates(groups.StandbyReady, modelID)...)
		candidates = append(candidates, service.pool.OrderCandidates(groups.WarmBusy, modelID)...)
		candidates = append(candidates, service.pool.OrderCandidates(groups.StandbyBusy, modelID)...)
		if len(candidates) > 0 {
			return candidates, nil
		}
		if err := waitAllCooling(ctx, modelID, groups.EarliestCooldown, &cooled); err != nil {
			return nil, err
		}
	}
}

var _ aistudio.TranscriptionService = (*trackedService)(nil)
