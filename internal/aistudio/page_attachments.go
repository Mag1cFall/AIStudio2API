package aistudio

import (
	"bytes"
	"context"
	"net/http"
	"sync"
	"time"
)

// pageUploader 是在上传附件前后发出官网页面伴随请求的账户页面
type pageUploader interface {
	// driveDenied 判断页面载入时申请 Drive access token 是否被拒，被拒时附件改走内联且不再申请令牌与文件夹
	driveDenied(ctx context.Context) bool
	// beforeUpload 记录官网插入文件的两次点击操作；未确认首次上传素材提示时记录确认框并发送 UpdateUserPreferences
	// rerun 为真且本页面点过 Run 时按 Rerun 处理、不记录插入操作
	// 返回页面载入时取得且在 pageTokenLifetime 内的 access token，无可用令牌时返回空串
	beforeUpload(ctx context.Context, rerun bool) string
	// inlined 在附件内联时经 count 为每个附件并发发出只含该文件内联数据的 CountTokens
	// rerun 为真且本页面点过 Run 时附件已在对话中，跳过发送
	inlined(ctx context.Context, rerun bool, files []inlineFile, count func(context.Context, []byte) ([]byte, error))
	// uploaded 在附件上传后经 drive.count 统计各附件 token
	// 并在页面发出带这些附件的 GenerateContent 后经 drive.read 读取非图片 Drive 文件的元数据与缩略图
	uploaded(ctx context.Context, files []FileRef, drive pageDrive)
}

// inlineFile 是内联发送的一个附件：name 为文件名，blob 为内联数据
type inlineFile struct {
	name string
	blob *Blob
}

// pageDrive 是页面附件伴随的请求：count 发送 CountTokens 正文并返回响应正文，read 读取 Drive 文件的元数据与缩略图
type pageDrive struct {
	count func(ctx context.Context, body []byte) ([]byte, error)
	read  func(ctx context.Context, fileID string)
}

type pageIssuedKey struct{}

// issuedByPage 标记 ctx 内的 MakerSuite RPC 由账户页面发出（用于附件伴随请求）
func issuedByPage(ctx context.Context) context.Context {
	return context.WithValue(ctx, pageIssuedKey{}, true)
}

// pageWorkers 按账户 ID 登记活跃的 *NativeWorker
var pageWorkers sync.Map

func pageWorker(accountID string) *NativeWorker {
	worker, ok := pageWorkers.Load(accountID)
	if !ok {
		return nil
	}
	return worker.(*NativeWorker)
}

// pageLoginState 返回账户请求所用的登录状态：账户有 WAA Worker 时为页面当前的 Cookie，与页面发出的生成请求一致，没有时为磁盘状态
func pageLoginState(ctx context.Context, account *Account) (StorageState, error) {
	if worker := pageWorker(account.ID); worker != nil {
		return worker.BrowserStorageState(ctx)
	}
	return LoadStorageState(account.StoragePath)
}

// pageTokenEntry 非阻塞读取页面启动时取得、仍在 pageTokenLifetime 内的 access token 及其取得时刻
func (runtime *goWAARuntime) pageTokenEntry() (string, time.Time) {
	select {
	case <-runtime.tokenReady:
		token := runtime.pageToken()
		if token == "" {
			return "", time.Time{}
		}
		return token, runtime.tokenAt
	default:
		return "", time.Time{}
	}
}

// driveAccessFast 非阻塞返回页面启动时的 GenerateAccessToken 表明的 Drive 授权状态：取得令牌为已授权，401 为未授权，未返回或其他结果为空串
func (runtime *goWAARuntime) driveAccessFast() DriveAccess {
	if runtime.tokenReady == nil {
		return ""
	}
	select {
	case <-runtime.tokenReady:
	default:
		return ""
	}
	switch {
	case runtime.accessToken != "":
		return DriveGranted
	case runtime.tokenStatus == http.StatusUnauthorized:
		return DriveDenied
	}
	return ""
}

// beforeUploadNonBlocking 非阻塞记录插入文件的界面操作，不等待启动请求返回
// GetUserPreferences 未就绪或空闲区间不足时跳过，将对应步数计入 skippedInserts
func (runtime *goWAARuntime) beforeUploadNonBlocking(ctx context.Context, rerun bool) {
	if rerun && runtime.pointer != nil && !runtime.pointer.Clicked().IsZero() {
		return
	}
	if runtime.preferencesReady == nil {
		return
	}
	select {
	case <-runtime.preferencesReady:
	default:
		runtime.skippedInserts.Add(2)
		return
	}
	dialog := !runtime.mediaAcknowledged.Load() && !acknowledgedMedia(runtime.preferences)
	menu, picker := insertPause(), insertPause()
	var reading time.Duration
	steps := 2
	if dialog {
		reading, steps = insertPause(), 3
	}
	finished := time.Now()
	opened := finished.Add(-menu - picker - reading)
	if opened.Before(runtime.elements.lastRecorded()) {
		runtime.skippedInserts.Add(int64(steps))
	} else {
		runtime.elements.insertClicked(opened)
		runtime.elements.insertClicked(opened.Add(menu))
		if dialog {
			runtime.mediaAcknowledged.Store(true)
			runtime.elements.disclaimer(opened.Add(menu+picker), finished)
			runtime.acknowledgeMedia(ctx, finished)
		}
	}
}

// markAppFolderCalled 按官网 shareReplay(1) 标记对应页面已发出过 GetAppFolder
// 目标页面优先取 ctx 中共享调用记录的页面，否则取当前主页面
func markAppFolderCalled(ctx context.Context, accountID string) {
	worker := pageWorker(accountID)
	if worker == nil {
		return
	}
	page, ok := flightPageFromContext(ctx)
	if !ok {
		page = worker.current()
	}
	if runtime, ok := page.(*goWAARuntime); ok {
		runtime.appFolderCalled.Store(true)
	}
}

// refreshAppFolderAsync 在本页面还没发过 GetAppFolder 时于后台发出一次，返回的文件夹 ID 交给 onFresh
func (runtime *goWAARuntime) refreshAppFolderAsync(ctx context.Context, onFresh func(string)) {
	if runtime.client == nil || runtime.session == nil || !runtime.appFolderCalled.CompareAndSwap(false, true) {
		return
	}
	apiKey := runtime.headers.Get("x-goog-api-key")
	visitID := runtime.headers.Get("x-aistudio-visit-id")
	if apiKey == "" {
		return
	}
	runtime.startBackground(ctx, func(bg context.Context) {
		body := runtime.sendPageRPCs(bg, apiKey, visitID, runtime.headers.Get("x-goog-ext-519733851-bin"), []pageRPC{{method: "GetAppFolder", body: "[]"}})[0]
		if len(body) == 0 {
			return
		}
		if fresh, err := parseFirstString(bytes.NewReader(body), "GetAppFolder", "应用文件夹 ID"); err == nil {
			onFresh(fresh)
		}
	})
}
