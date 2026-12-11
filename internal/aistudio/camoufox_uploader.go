package aistudio

import (
	"context"
	"time"
)

var _ pageUploader = camoufoxRuntime{}

// driveDenied 判断 Camoufox 页面冷启动时申请 Drive access token 是否返回 401 未授权
func (runtime camoufoxRuntime) driveDenied(context.Context) bool {
	_, _, denied := runtime.Worker.DriveAccessToken()
	return denied
}

// beforeUpload 返回冷启动取得的 Drive access token，超过 pageTokenLifetime 时返回空串
func (runtime camoufoxRuntime) beforeUpload(context.Context, bool) string {
	token, at, _ := runtime.Worker.DriveAccessToken()
	if time.Since(at) >= pageTokenLifetime {
		return ""
	}
	return token
}

func (runtime camoufoxRuntime) inlined(context.Context, bool, []inlineFile, func(context.Context, []byte) ([]byte, error)) {
}

func (runtime camoufoxRuntime) uploaded(context.Context, []FileRef, pageDrive) {}
