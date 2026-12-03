package app

import (
	"context"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/api"
)

// observedRequest 在追踪与访问日志上下文内执行单次非流式数据请求
func observedRequest[T any](service *trackedService, ctx context.Context, model string, call func(context.Context) (T, error)) (T, error) {
	requestCtx, cancel, err := service.observedDataRequestContext(ctx, model)
	if err != nil {
		var zero T
		return zero, err
	}
	defer cancel()
	result, requestErr := call(requestCtx)
	requestErr = endedRequestError(requestCtx, requestErr)
	api.SetAccessLogError(requestCtx, requestErr)
	return result, requestErr
}

// UploadFile 上传文件并记录实际账户
func (service *trackedService) UploadFile(ctx context.Context, request aistudio.UploadRequest) (aistudio.FileRef, error) {
	return observedRequest(service, ctx, "", func(reqCtx context.Context) (aistudio.FileRef, error) {
		return service.service.(aistudio.FileService).UploadFile(reqCtx, request)
	})
}

// FileMetadata 返回上传文件的持久元数据
func (service *trackedService) FileMetadata(ctx context.Context, fileID string) (aistudio.FileMetadata, error) {
	return observedRequest(service, ctx, "", func(reqCtx context.Context) (aistudio.FileMetadata, error) {
		return service.service.(aistudio.FileService).FileMetadata(reqCtx, fileID)
	})
}

// ListFiles 列出上传文件
func (service *trackedService) ListFiles(ctx context.Context) ([]aistudio.FileMetadata, error) {
	return observedRequest(service, ctx, "", func(reqCtx context.Context) ([]aistudio.FileMetadata, error) {
		return service.service.(aistudio.FileService).ListFiles(reqCtx)
	})
}

// DeleteFile 删除上传文件并记录结果
func (service *trackedService) DeleteFile(ctx context.Context, fileID string) error {
	_, err := observedRequest(service, ctx, "", func(reqCtx context.Context) (struct{}, error) {
		return struct{}{}, service.service.(aistudio.FileService).DeleteFile(reqCtx, fileID)
	})
	return err
}

// VideoFrameTokens 统计视频文件按视频设置抽帧后的 token 数并记录实际账户
func (service *trackedService) VideoFrameTokens(ctx context.Context, request aistudio.VideoFramesRequest) (int64, error) {
	return observedRequest(service, ctx, "", func(reqCtx context.Context) (int64, error) {
		return service.service.(aistudio.VideoFrameService).VideoFrameTokens(reqCtx, request)
	})
}
