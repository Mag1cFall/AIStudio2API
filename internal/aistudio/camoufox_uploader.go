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

// beforeUpload 返回 Camoufox 页面冷启动时取得、仍在有效期内的 Drive access token，避免附件上传重复发 GenerateAccessToken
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
