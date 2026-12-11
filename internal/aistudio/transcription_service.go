package aistudio

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"strings"
	"time"
)

const DefaultTranscriptionModel = "gemini-transcribe-1"

var errTranscriptionStreamClosed = errors.New("AI Studio transcription stream closed before finish")

// transcriptionStageError 标注转录失败所处阶段（upload、generate、cleanup）以区分换号与冷却策略
type transcriptionStageError struct {
	stage string
	err   error
}

func (err *transcriptionStageError) Error() string {
	return err.err.Error()
}

func (err *transcriptionStageError) Unwrap() error {
	return err.err
}

// TranscriptionGenerationFailure 判断错误是否来自转录生成阶段
func TranscriptionGenerationFailure(err error) bool {
	var stageError *transcriptionStageError
	return errors.As(err, &stageError) && stageError.stage == "generate"
}

// TranscriptionRequest 表示一次音频上传与转录请求
// Size 单位为字节，超过 inlineMediaPreferDriveBytes 时优先选择具 Drive 能力的账户；Reader 须支持重定位到开头供换号重试
type TranscriptionRequest struct {
	ID                    string
	Model                 string
	Name                  string
	MIME                  string
	Size                  int64
	Reader                io.ReadSeeker
	Config                GenerationConfig
	CandidateAccountIDs   []string
	RecoverWAARuntime     func(context.Context, string, error) (bool, error)
	ObserveAccountFailure func(string, error)
	// Emit 不为空时按到达顺序接收每个正文事件，已交出正文的请求失败后不再换账户重试
	Emit func(Event) error
}

// TranscriptionResult 表示完整转录及其上游元数据
// FirstEvent 与 FirstContent 为自 Transcribe 启动起计的耗时，0 表示尚未到达
type TranscriptionResult struct {
	Text          string
	Segments      []TranscriptMetadata
	Usage         Usage
	FinishReason  string
	ProviderModel string
	FirstEvent    time.Duration
	FirstContent  time.Duration
}

// TranscriptionService 定义音频转录公开端点所需能力
type TranscriptionService interface {
	Transcribe(context.Context, TranscriptionRequest) (TranscriptionResult, error)
}

// Transcribe 在单次账户租约内完成音频上传（或受限内联回退）与转录生成
// 生成前失败且可换号时按阶段更新冷却并重试其他账户；通过 Emit 交出首个正文后不再换号重试
func (s *PooledService) Transcribe(ctx context.Context, request TranscriptionRequest) (TranscriptionResult, error) {
	modelID := strings.TrimPrefix(strings.TrimSpace(request.Model), "models/")
	if modelID == "" {
		modelID = DefaultTranscriptionModel
	}
	request.Model = modelID
	selection := AccountSelection{
		ModelID: modelID, ModelAccessScope: modelID, Method: "generateContent", Capability: "transcription_output",
		PreferDrive: request.Size > inlineMediaPreferDriveBytes,
	}
	_, pinned := AccountLeaseFromContext(ctx)
	maxAttempts := accountAttemptLimit(s.pool, pinned)
	attempted := make(map[string]struct{}, maxAttempts)
	var result TranscriptionResult
	var requestErr error
	startedAt := time.Now()
	recoveryAccountID := ""
	for attempt := 0; attempt < maxAttempts; attempt++ {
		selection.AllowedAccountIDs = remainingTranscriptionCandidates(request.CandidateAccountIDs, attempted)
		if request.CandidateAccountIDs != nil && len(selection.AllowedAccountIDs) == 0 {
			break
		}
		selection.AccountID = recoveryAccountID
		recoveryAccountID = ""
		lease, owned, err := acquireQueuedLease(ctx, s.pool, selection)
		if err != nil {
			if requestErr != nil && NoMoreEligibleAccounts(err) {
				break
			}
			return result, err
		}
		accountID := lease.Account().ID
		accessGeneration := lease.ModelAccessGeneration()
		checkedAt := lease.CheckedAt()
		attempted[accountID] = struct{}{}
		hasOther := owned && attempt+1 < maxAttempts && request.Size > inlineMediaPreferDriveBytes &&
			s.pool.HasOtherDriveEligibleAccount(ctx, selection, attempted)
		result, requestErr = s.transcribeWithLease(ContextWithInlineFallbackOtherAccounts(ctx, hasOther), lease, request, startedAt)
		var releaseErr error
		if owned {
			releaseErr = lease.Release()
		}
		if releaseErr != nil {
			return result, errors.Join(requestErr, releaseErr)
		}
		if requestErr == nil {
			if stateErr := lease.MarkAuthenticationValid(); stateErr != nil {
				return result, stateErr
			}
			if transcriptionVerifiesModelAccess(result) {
				go func() {
					if _, err := s.pool.MarkModelAccessVerifiedIfGeneration(
						accountID, modelID, accessGeneration, checkedAt,
					); err != nil {
						slog.Error("账户模型资格保存失败", "account", accountID, "model", modelID, "error", err)
					}
				}()
			}
			return result, nil
		}
		if !owned {
			return result, requestErr
		}
		if request.RecoverWAARuntime != nil {
			recovered, recoveryErr := request.RecoverWAARuntime(ctx, accountID, requestErr)
			if recoveryErr != nil {
				return result, errors.Join(requestErr, recoveryErr)
			}
			if recovered {
				delete(attempted, accountID)
				recoveryAccountID = accountID
				maxAttempts++
				continue
			}
		}
		if !transcriptionRetryableAccountError(ctx, requestErr) || request.Emit != nil && result.FirstContent != 0 {
			return result, requestErr
		}
		if request.ObserveAccountFailure != nil {
			request.ObserveAccountFailure(accountID, requestErr)
		}
		var stateErr error
		var driveRequired *InlineMediaDriveRequiredError
		if TranscriptionGenerationFailure(requestErr) {
			stateErr = s.markRetryableFailure(ctx, lease, modelID, requestErr)
		} else if errors.As(requestErr, &driveRequired) {
			// 无 Drive 授权或空间满且音频超出内联上限时只换账户，不冷却原账户
		} else if DefinitiveAuthenticationFailure(requestErr) {
			stateErr = lease.ConfirmAuthenticationFailure(ctx, requestErr)
		} else {
			stateErr = s.pool.MarkCooldownIfGeneration(
				accountID, "", accessGeneration, checkedAt,
				time.Now().Add(30*time.Second), requestErr.Error(),
			)
		}
		if stateErr != nil {
			return result, errors.Join(requestErr, stateErr)
		}
	}
	if requestErr != nil {
		return result, requestErr
	}
	return result, ErrNoEligibleAccount
}

func transcriptionVerifiesModelAccess(result TranscriptionResult) bool {
	return strings.TrimSpace(result.Text) != "" || len(result.Segments) > 0
}

// transcribeWithLease 在已持有租约上优先上传至 Drive 并绑定临时文件，Drive 不可用时在字节上限内回退内联
// 函数返回时脱离请求取消上下文清理临时 Drive 文件（超时 driveCleanupTimeout）
func (s *PooledService) transcribeWithLease(
	ctx context.Context,
	lease *AccountLease,
	request TranscriptionRequest,
	startedAt time.Time,
) (result TranscriptionResult, resultErr error) {
	accountID := lease.Account().ID
	attemptCtx := ContextWithAccountLease(ctx, lease)
	fallbackInline := func(reason any, quotaExceeded bool) (Part, error) {
		limit := inlineFallbackLimit(ctx)
		data, tooLarge, readErr := readBoundedInlineMedia(request.Reader, request.Size, limit)
		if readErr != nil {
			return Part{}, readErr
		}
		if tooLarge {
			return Part{}, &transcriptionStageError{
				stage: "upload",
				err: &InlineMediaDriveRequiredError{
					SizeBytes:     request.Size,
					InlineLimit:   limit,
					QuotaExceeded: quotaExceeded,
				},
			}
		}
		slog.Info("内联附件处理完成", "account", accountID, "attachments", 1, "bytes", fmt.Sprintf("%d B", len(data)), "uploaded", 0, "reason", reason)
		return Part{InlineData: &Blob{MIME: request.MIME, Data: data}, DisplayName: request.Name}, nil
	}
	var inputPart Part
	if unavailable, quotaExceeded := s.pool.driveUnavailableState(accountID, lease.Account(), time.Now()); unavailable {
		reason := "drive_denied_cached"
		if quotaExceeded {
			reason = "drive_quota_exceeded_cached"
		}
		var err error
		if inputPart, err = fallbackInline(reason, quotaExceeded); err != nil {
			return TranscriptionResult{}, err
		}
	} else {
		if _, err := request.Reader.Seek(0, io.SeekStart); err != nil {
			return TranscriptionResult{}, fmt.Errorf("重置转录文件: %w", err)
		}
		file, token, err := s.client.uploadFile(attemptCtx, UploadRequest{
			AccountID: accountID,
			Name:      request.Name,
			MIME:      request.MIME,
			Size:      request.Size,
			Reader:    request.Reader,
		})
		if err != nil {
			quotaExceeded := false
			if driveAuthorizationMissing(err) {
				s.pool.markDriveUnavailable(lease.Account(), driveAuthUnavailableTTL, false)
			} else if driveStorageQuotaExceeded(err) {
				quotaExceeded = true
				s.pool.markDriveUnavailable(lease.Account(), driveQuotaUnavailableTTL, true)
			} else {
				return TranscriptionResult{}, &transcriptionStageError{stage: "upload", err: err}
			}
			if inputPart, err = fallbackInline(err, quotaExceeded); err != nil {
				return TranscriptionResult{}, err
			}
		} else {
			s.pool.clearDriveUnavailable(lease.Account())
			bound := false
			defer func() {
				cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(attemptCtx), driveCleanupTimeout)
				cleanupErr := s.client.deleteDriveFile(cleanupCtx, accountID, token, file.ID)
				if driveFileNotFound(cleanupErr, "DriveDelete") {
					cleanupErr = nil
				}
				if cleanupErr == nil && bound {
					if unbindErr := s.pool.unbindResourceContext(cleanupCtx, file.ID); !errors.Is(unbindErr, ErrResourceNotFound) {
						cleanupErr = unbindErr
					}
				}
				cancel()
				if cleanupErr == nil {
					return
				}
				cleanupErr = &transcriptionStageError{stage: "cleanup", err: fmt.Errorf("清理转录临时文件: %w", cleanupErr)}
				if resultErr != nil {
					slog.Warn("转录临时文件回收失败", "account", accountID, "file", file.ID, "error", cleanupErr)
					return
				}
				resultErr = cleanupErr
			}()
			createdAt := time.Now().UTC()
			if err := lease.BindFileResource(attemptCtx, file, FileMetadata{Size: request.Size, CreatedAt: createdAt, ExpiresAt: createdAt.Add(temporaryFileRetention)}); err != nil {
				return TranscriptionResult{}, &transcriptionStageError{stage: "upload", err: err}
			}
			bound = true
			inputPart = Part{File: &file}
		}
	}
	events, err := s.client.Generate(attemptCtx, GenerateRequest{
		ID:        request.ID,
		Model:     request.Model,
		Contents:  []Content{{Role: RoleUser, Parts: []Part{inputPart}}},
		Config:    request.Config,
		AccountID: accountID,
	})
	if err != nil {
		return TranscriptionResult{}, &transcriptionStageError{stage: "generate", err: err}
	}
	result, err = collectTranscription(ctx, events, startedAt, request.Emit)
	if err != nil {
		return result, &transcriptionStageError{stage: "generate", err: err}
	}
	return result, nil
}

// collectTranscription 收集转录事件，emit 不为空时逐个交出正文事件
func collectTranscription(ctx context.Context, events <-chan Event, startedAt time.Time, emit func(Event) error) (result TranscriptionResult, resultErr error) {
	var text strings.Builder
	defer func() {
		result.Text = text.String()
	}()
	finished := false
	var spacing TranscriptSpacing
	for {
		select {
		case event, ok := <-events:
			if !ok {
				if finished {
					return result, nil
				}
				return result, errTranscriptionStreamClosed
			}
			if result.FirstEvent == 0 {
				result.FirstEvent = time.Since(startedAt)
			}
			if event.ProviderModel != "" {
				result.ProviderModel = event.ProviderModel
			}
			switch event.Kind {
			case EventText:
				if event.Text != "" && result.FirstContent == 0 {
					result.FirstContent = time.Since(startedAt)
				}
				sep := spacing.Separator(event.Text, event.Transcript != nil)
				text.WriteString(sep)
				text.WriteString(event.Text)
				if event.Transcript != nil {
					result.Segments = append(result.Segments, *event.Transcript)
				}
				if emit != nil {
					emitted := event
					if sep != "" {
						emitted.Text = sep + emitted.Text
					}
					if err := emit(emitted); err != nil {
						return result, err
					}
				}
			case EventUsage:
				result.Usage = *event.Usage
			case EventFinish:
				result.FinishReason = event.FinishReason
				finished = true
			case EventError:
				return result, event.Err
			}
		case <-ctx.Done():
			return result, ctx.Err()
		}
	}
}

func remainingTranscriptionCandidates(candidates []string, attempted map[string]struct{}) []string {
	if candidates == nil {
		return nil
	}
	result := make([]string, 0, len(candidates))
	for _, accountID := range candidates {
		if _, exists := attempted[accountID]; exists {
			continue
		}
		result = append(result, accountID)
	}
	return result
}

// transcriptionRetryableAccountError 判断转录错误是否允许切换账户重试；调用取消与 cleanup 阶段错误不换号
func transcriptionRetryableAccountError(ctx context.Context, err error) bool {
	if ctx.Err() != nil || errors.Is(err, context.Canceled) {
		return false
	}
	var stageError *transcriptionStageError
	if errors.As(err, &stageError) && stageError.stage == "cleanup" {
		return false
	}
	if errors.Is(err, errTranscriptionStreamClosed) || errors.Is(err, errMissingFinishFrame) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var driveRequired *InlineMediaDriveRequiredError
	if errors.As(err, &driveRequired) {
		return true
	}
	if retryableAccountError(err) || DefinitiveWAARuntimeFailure(err) {
		return true
	}
	var networkError net.Error
	return errors.As(err, &networkError)
}

var _ TranscriptionService = (*PooledService)(nil)
