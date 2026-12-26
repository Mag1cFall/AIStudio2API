package aistudio

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"time"
)

// omniVideoPrefix 是由 Omni generateContent 视频输出完成的视频任务 ID 前缀
const omniVideoPrefix = "omni-"

// generatedVideoModel 返回经 generateContent 输出视频的模型
func (p *AccountPool) generatedVideoModel(modelID string) (Model, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, account := range p.accounts {
		for _, model := range account.Models {
			if modelMatchesID(model, modelID) && IsVideoModel(model) {
				return model, true
			}
		}
	}
	return Model{}, false
}

// generateOmniVideo 以 Omni 的 generateContent 视频输出完成长任务，绑定任务后立即返回，后台生成的 MP4 上传为账户 Drive 中的视频并绑定为结果
// 任务只选 Drive 可用的账户
func (s *PooledService) generateOmniVideo(ctx context.Context, request VideoRequest, model Model) (VideoOperation, error) {
	generate, err := omniVideoGenerateRequest(request, model)
	if err != nil {
		return VideoOperation{}, fmt.Errorf("%w: %v", ErrInvalidArgument, err)
	}
	options := s.requestOptions()
	share, err := shareFile(options, request.Share, options.FileSharingVideos)
	if err != nil {
		return VideoOperation{}, err
	}
	taskCtx, cancelTask, err := request.TaskContext()
	if err != nil {
		return VideoOperation{}, err
	}
	taskCtx = ContextWithSelectionScope(taskCtx, ctx)
	selection := AccountSelection{
		ModelID: model.ID, Method: "generateContent", AccountID: cmp.Or(strings.TrimSpace(request.AccountID), contextAccount(ctx)),
		ResourceID: videoImageResourceID(request), RequireDrive: true,
	}
	lease, owned, err := resolveAccountLease(ctx, s.pool, selection)
	var ownerCooling *AllCoolingError
	if selection.ResourceID != "" && selection.AccountID == "" && (errors.Is(err, ErrNoEligibleAccount) || errors.As(err, &ownerCooling)) {
		selection.ResourceID = ""
		lease, owned, err = resolveAccountLease(ctx, s.pool, selection)
	}
	if err != nil {
		cancelTask()
		return VideoOperation{}, err
	}
	operationID := omniVideoPrefix + strings.ToLower(rand.Text())
	video := generate.Config.VideoConfig
	binding, err := lease.BindVideoOperation(ctx, operationID, VideoResourceMetadata{
		Model:   request.Model,
		Seconds: strconv.FormatFloat(video.DurationSeconds, 'f', -1, 64),
		Size:    videoOutputSize(VideoRequest{AspectRatio: video.AspectRatio, Resolution: video.Resolution}),
		Prompt:  request.Prompt,
		Shared:  share,
	})
	generate.AccountID = lease.Account().ID
	if owned {
		err = errors.Join(err, lease.Release())
	}
	if err != nil {
		cancelTask()
		return VideoOperation{}, err
	}
	s.omniVideos.Store(operationID, nil)
	go func() {
		defer cancelTask()
		s.runOmniVideo(taskCtx, operationID, generate, selection.AccountID != "", share, request.Finished)
	}()
	operation := VideoOperation{ID: operationID}
	applyVideoOperationBinding(&operation, binding)
	return operation, nil
}

// omniVideoGenerateRequest 把视频长任务写为 Omni 的 generateContent 请求，模型目录列出的任务中没有所需任务时返回错误
func omniVideoGenerateRequest(request VideoRequest, model Model) (GenerateRequest, error) {
	if request.LastImage != nil {
		return GenerateRequest{}, fmt.Errorf("模型 %s 没有尾帧输入", model.ID)
	}
	request, err := fitVideoOptions(request, model)
	if err != nil {
		return GenerateRequest{}, err
	}
	images, task := request.ReferenceImages, "reference_to_video"
	if len(images) == 0 && request.StartImage != nil {
		images, task = []*VideoImage{request.StartImage}, "image_to_video"
	} else if len(images) == 0 {
		task = "text_to_video"
	}
	if tasks := model.CapabilityOptions["video_tasks"]; len(tasks) > 0 && !slices.Contains(tasks, task) {
		return GenerateRequest{}, fmt.Errorf("模型 %s 没有 %s 任务", model.ID, task)
	}
	parts := make([]Part, 0, len(images)+1)
	for _, image := range images {
		parts = append(parts, Part{InlineData: image.InlineData, File: image.File})
	}
	prompt := request.Prompt
	if negative := strings.TrimSpace(request.NegativePrompt); negative != "" {
		prompt += "\n\nNegative prompt: " + negative
	}
	if strings.TrimSpace(prompt) != "" {
		parts = append(parts, Part{Text: prompt})
	}
	// 文字生成视频与只有图片时与官网一样不带任务
	if task == "text_to_video" || strings.TrimSpace(prompt) == "" {
		task = ""
	}
	return GenerateRequest{
		Model:    model.ID,
		Contents: []Content{{Role: RoleUser, Parts: parts}},
		Config: GenerationConfig{
			VideoConfig: &VideoConfig{
				AspectRatio: request.AspectRatio, DurationSeconds: request.DurationSeconds,
				Resolution: request.Resolution, Task: task,
			},
			HideThinking: true,
		},
	}, nil
}

// runOmniVideo 在后台生成 Omni 视频并保存结果，失败时记录错误供轮询返回，结束后以生成用量与错误调用 finished；pinned 表示请求指定了账户，share 表示结果视频设为知道链接的任何人可查看
func (s *PooledService) runOmniVideo(ctx context.Context, operationID string, generate GenerateRequest, pinned bool, share bool, finished func(*Usage, error)) {
	usage, err := s.saveOmniVideo(ctx, operationID, generate, pinned, share)
	if err != nil {
		slog.Warn("Omni 视频任务失败", "operation", operationID, "error", err)
		s.omniVideos.Store(operationID, err)
	} else {
		s.omniVideos.Delete(operationID)
	}
	if finished != nil {
		finished(usage, err)
	}
}

// saveOmniVideo 生成 Omni 视频并把 MP4 上传到任务所在账户的 Drive，share 时设为知道链接的任何人可查看，绑定为任务结果，返回最后一次生成的用量；请求没有指定账户时，生成账户在冷却或上游返回可换号的错误时换另一个可用账户重新生成
func (s *PooledService) saveOmniVideo(ctx context.Context, operationID string, generate GenerateRequest, pinned bool, share bool) (*Usage, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	parts := generate.Contents[0].Parts
	var video *Blob
	var usage *Usage
	var err error
	for attempt := 1; ; attempt++ {
		generate.Contents = []Content{{Role: RoleUser, Parts: slices.Clone(parts)}}
		video, usage, err = s.renderOmniVideo(ctx, operationID, generate)
		if err == nil || pinned || !retryableAccountError(err) || attempt >= accountAttemptLimit(s.pool, false) {
			break
		}
		selection := AccountSelection{ModelID: generate.Model, Method: "generateContent", RequireDrive: true}
		if groups, classifyErr := s.pool.ClassifyCandidates(ctx, selection, nil); classifyErr != nil || len(groups.StandbyReady)+len(groups.StandbyBusy) == 0 {
			break
		}
		lease, owned, selectErr := resolveAccountLease(ctx, s.pool, selection)
		if selectErr != nil {
			break
		}
		generate.AccountID = lease.Account().ID
		if owned {
			if releaseErr := lease.Release(); releaseErr != nil {
				return usage, releaseErr
			}
		}
	}
	if err != nil {
		return usage, err
	}
	lease, owned, err := resolveAccountLease(ctx, s.pool, AccountSelection{ResourceID: operationID})
	if err != nil {
		return usage, err
	}
	name, err := videoResultName(lease.Account(), time.Now())
	if err == nil {
		var file FileRef
		var token string
		leaseCtx := ContextWithAccountLease(ctx, lease)
		file, token, err = s.client.uploadFile(leaseCtx, UploadRequest{
			AccountID: lease.Account().ID, Name: name, MIME: "video/mp4",
			Size: int64(len(video.Data)), Reader: bytes.NewReader(video.Data),
		})
		if err == nil && share {
			if err = s.client.shareDriveFile(leaseCtx, lease.Account().ID, token, file.ID); err != nil {
				err = errors.Join(err, s.client.deleteDriveFile(context.WithoutCancel(leaseCtx), lease.Account().ID, token, file.ID))
			}
		}
		if err == nil {
			err = lease.BindVideoResult(ctx, operationID, file.ID)
		}
	}
	if owned {
		err = errors.Join(err, lease.Release())
	}
	return usage, err
}

// renderOmniVideo 把图片输入上传为生成账户的 Drive 文件后在该账户上生成 Omni 视频，返回视频数据与上游用量，结束时删除上传的图片
func (s *PooledService) renderOmniVideo(ctx context.Context, operationID string, generate GenerateRequest) (*Blob, *Usage, error) {
	parts := generate.Contents[0].Parts
	for index, part := range parts {
		var image *Blob
		switch {
		case part.InlineData != nil:
			image = part.InlineData
		case part.File != nil && s.pool.resourceAccountID(part.File.ID) != generate.AccountID:
			var err error
			if image, err = s.downloadFileBlob(ctx, part.File.ID); err != nil {
				return nil, nil, err
			}
		default:
			continue
		}
		share := false
		file, err := s.UploadFile(ctx, UploadRequest{
			AccountID: generate.AccountID, Purpose: "assistants", Name: fmt.Sprintf("%s-image-%d", operationID, index),
			MIME: image.MIME, Size: int64(len(image.Data)), Reader: bytes.NewReader(image.Data), ExpiresAfter: temporaryFileRetention,
			Share: &share,
		})
		if err != nil {
			return nil, nil, err
		}
		defer func() {
			cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), driveCleanupTimeout)
			defer cancel()
			if err := s.DeleteFile(cleanupCtx, file.ID); err != nil {
				slog.Warn("Omni 视频输入图片删除失败", "operation", operationID, "file", file.ID, "error", err)
			}
		}()
		parts[index] = Part{File: &file}
	}
	events, err := s.Generate(ctx, generate)
	if err != nil {
		return nil, nil, err
	}
	var video *Blob
	var usage *Usage
	finish := ""
	for event := range events {
		if event.Usage != nil {
			usage = event.Usage
		}
		switch {
		case event.Err != nil:
			return nil, usage, event.Err
		case event.Kind == EventMedia && event.InlineData != nil && strings.HasPrefix(event.InlineData.MIME, "video/"):
			video = event.InlineData
		case event.FinishReason != "":
			finish = strings.TrimSpace(event.FinishReason + " " + event.FinishMessage)
		}
	}
	if video == nil {
		return nil, usage, fmt.Errorf("模型 %s 没有返回视频：%s", generate.Model, finish)
	}
	return video, usage, nil
}
