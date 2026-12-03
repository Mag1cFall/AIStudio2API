package aistudio

import (
	"bytes"
	"context"
	"sync"
	"time"
)

// pageUploader 是在服务上传附件前后发出官网页面伴随请求的账户页面
type pageUploader interface {
	// driveDenied 判断页面载入时申请 Drive access token 被拒，这样的页面插入附件时不再申请令牌与应用文件夹，附件内联
	driveDenied(ctx context.Context) bool
	// beforeUpload 像官网插入文件一样记录两次点击插入按钮，账户尚未确认首次上传素材提示时记录确认框并发送 UpdateUserPreferences，rerun 为真且本页面点过 Run 时页面按 Rerun 运行、不插入文件；返回页面载入时取得、仍在有效期内的 access token，没有时为空
	beforeUpload(ctx context.Context, rerun bool) string
	// inlined 在附件内联时像官网输入框显示附件一样经 count 为每个附件发出只含该文件内联数据的 CountTokens，rerun 为真且本页面点过 Run 时附件已在对话中、不发
	inlined(ctx context.Context, rerun bool, files []inlineFile, count func(context.Context, []byte) ([]byte, error))
	// uploaded 在服务上传完附件后像官网输入框显示附件一样经 drive.count 统计各附件的 token，并在页面发出带这些附件的 GenerateContent 后经 drive.read 像对话中的附件一样读取文件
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

// pageIssuedKey 是上下文中标记 MakerSuite RPC 由账户页面发出的键
type pageIssuedKey struct{}

// issuedByPage 返回其中的 MakerSuite RPC 像官网页面自己发出的附件伴随请求一样由账户页面发出的上下文
func issuedByPage(ctx context.Context) context.Context {
	return context.WithValue(ctx, pageIssuedKey{}, true)
}

// pageWorkers 是各账户的 WAA Worker，键为账户 ID
var pageWorkers sync.Map

// pageWorker 返回账户的 WAA Worker，没有时为 nil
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

// driveDeniedFast 非阻塞判断页面启动时的 GenerateAccessToken 是否明确拒绝了 Drive 授权，known 为 false 表示尚未返回
func (runtime *goWAARuntime) driveDeniedFast() (denied bool, known bool) {
	select {
	case <-runtime.tokenReady:
		return runtime.accessToken == "", true
	default:
		return false, false
	}
}

// beforeUploadNonBlocking 不等页面启动请求返回，记录官网插入文件的界面操作
// GetUserPreferences 尚未返回时这组操作不做，步数计入下一次取 proof 的跳过步数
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

// markAppFolderCalled 记下共享查询发出 GetAppFolder 的页面已按官网 shareReplay(1) 发出过 GetAppFolder，该页面为 ctx 中发起请求所在的页面，没有时为当前主页面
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
