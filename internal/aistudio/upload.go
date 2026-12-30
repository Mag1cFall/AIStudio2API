package aistudio

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/base64simd"
	"github.com/Mag1cFall/AIStudio2API/internal/camoufoxnative"
)

const driveAPIBase = "https://www.googleapis.com/drive/v3/files"

// driveUploadURL 是官网 gapi 上传 Drive 文件的地址，其后接页面的 API key
const driveUploadURL = "https://content.googleapis.com/upload/drive/v3/files?uploadType=multipart&key="

// driveDiscoveryURL 是 gapi 加载 Drive v3 时读取 discovery 文档的地址，%s 为页面的 API key
const driveDiscoveryURL = "https://clients6.google.com/discovery/v1/apis/drive/v3/rest?pp=0&fields=kind%%2Cname%%2Cversion%%2CrootUrl%%2CservicePath%%2Cresources%%2Cparameters%%2Cmethods%%2CbatchPath%%2Cid&key=%s&%%24unique=gc953"

// gapiBoundary 是官网 gapi 多部分上传的分隔串，依据见 docs/protocol.md「6. 函数、Google 工具、Drive 与媒体」
const gapiBoundary = "uhgzr7onafciig6fij3kisl4q"
const driveResumableUploadURL = "https://www.googleapis.com/upload/drive/v3/files?uploadType=resumable&fields=id"

// driveUploadChunkSize 是未知长度文件 resumable 分块上传的单块字节数（8 MiB，须为 256 KiB 的整数倍）
const driveUploadChunkSize = 8 << 20

// driveCleanupTimeout 是删除临时、孤儿或过期 Drive 文件及解除绑定时的单次超时
const driveCleanupTimeout = 5 * time.Second

// UploadRequest 描述一次 Drive 文件上传
// Size > 0 走 multipart/related，Size < 0 走 resumable 分块上传（MaxSize > 0 时限制上限），单位为字节
type UploadRequest struct {
	AccountID string
	// Alias 是客户端指定的公开文件名
	Alias   string
	Name    string
	MIME    string
	Purpose string
	Size    int64
	MaxSize int64
	Reader  io.Reader
	// RawBase64 是与 Reader 原始内容等价的已校验标准 Base64 切片，multipart 上传直接透传以省去解码再重编码
	RawBase64 []byte
	// ExpiresAfter 是文件自上传起的有效期，为 0 时不过期
	ExpiresAfter time.Duration
	// ResolveFields 在文件内容上传后返回最终的用途与有效期，非空时取代 Purpose 与 ExpiresAfter
	ResolveFields func(context.Context) (UploadFields, error)
	// Folder 是 GetAppFolder 返回的应用文件夹 ID，已知长度的上传放入该文件夹
	Folder string
	// Share 是请求是否把文件设为知道链接的任何人可查看，nil 时按设置
	Share *bool
}

// UploadFields 是上传请求中可以位于文件内容之后的字段
type UploadFields struct {
	Purpose      string
	ExpiresAfter time.Duration
	// Share 是请求是否分享文件，nil 时按设置
	Share *bool
}

// ErrFileSharingDisabled 表示请求要求分享文件而设置里没有允许分享
var ErrFileSharingDisabled = fmt.Errorf("%w: share links are off in Settings → Service → Share links", ErrInvalidArgument)

// DriveFileLink 返回 Drive 文件可嵌入播放与预览的链接
func DriveFileLink(fileID string) string {
	return "https://drive.google.com/file/d/" + url.PathEscape(fileID) + "/preview"
}

// shareFile 按请求的 share 与设置决定是否分享文件，share 为空时取 byDefault；设置不允许分享而请求要求分享时返回 ErrFileSharingDisabled
func shareFile(options RequestOptions, share *bool, byDefault bool) (bool, error) {
	if share == nil {
		return options.FileSharing && byDefault, nil
	}
	if *share && !options.FileSharing {
		return false, ErrFileSharingDisabled
	}
	return *share, nil
}

type uploadTooLargeError struct {
	limit int64
}

func (err *uploadTooLargeError) Error() string {
	return fmt.Sprintf("file exceeds %d bytes", err.limit)
}

func (err *uploadTooLargeError) HTTPStatus() int {
	return http.StatusRequestEntityTooLarge
}

func (err *uploadTooLargeError) ErrorCode() string {
	return "file_too_large"
}

// fileAliasExistsError 表示客户端指定的公开文件名已属于另一个文件
type fileAliasExistsError struct {
	alias string
}

func (err *fileAliasExistsError) Error() string {
	return err.alias + " already exists."
}

func (err *fileAliasExistsError) HTTPStatus() int {
	return http.StatusConflict
}

// uploadCountingReader 统计读出的字节数并计算 SHA-256 与 MP4 时长
type uploadCountingReader struct {
	reader   io.Reader
	count    int64
	digest   hash.Hash
	duration mp4Duration
}

func newUploadCountingReader(source io.Reader) *uploadCountingReader {
	return &uploadCountingReader{reader: source, digest: sha256.New()}
}

func (reader *uploadCountingReader) Read(target []byte) (int, error) {
	count, err := reader.reader.Read(target)
	reader.count += int64(count)
	reader.digest.Write(target[:count])
	_, _ = reader.duration.Write(target[:count])
	return count, err
}

// metadata 返回已读出内容的大小、摘要与视频时长
func (reader *uploadCountingReader) metadata(purpose string, alias string) FileMetadata {
	return FileMetadata{
		Size: reader.count, Purpose: purpose, Alias: alias,
		SHA256: base64.StdEncoding.EncodeToString(reader.digest.Sum(nil)), VideoDuration: reader.duration.duration,
	}
}

type boundedUploadReader struct {
	reader    io.Reader
	remaining int64
	limit     int64
}

func (reader *boundedUploadReader) Read(target []byte) (int, error) {
	if reader.remaining > 0 {
		if int64(len(target)) > reader.remaining {
			target = target[:int(reader.remaining)]
		}
		count, err := reader.reader.Read(target)
		reader.remaining -= int64(count)
		return count, err
	}
	var probe [1]byte
	count, err := reader.reader.Read(probe[:])
	if count > 0 {
		return 0, &uploadTooLargeError{limit: reader.limit}
	}
	return 0, err
}

// FileMetadata 表示已上传文件的持久元数据
type FileMetadata struct {
	ID        string
	Name      string
	MIME      string
	Purpose   string
	Size      int64
	CreatedAt time.Time
	// Alias 是客户端上传时指定的公开文件名
	Alias string
	// SHA256 是文件内容的 SHA-256 摘要，Base64 编码
	SHA256 string
	// VideoDuration 是 MP4 与 QuickTime 视频的时长
	VideoDuration time.Duration
	// ExpiresAt 是文件的到期时间，零值表示不过期
	ExpiresAt time.Time
	// Shared 表示文件已设为知道链接的任何人可查看，链接由 DriveFileLink 给出
	Shared bool
}

// MediaStream 表示需要调用方关闭的媒体响应流
type MediaStream struct {
	Body io.ReadCloser
	MIME string
	Name string
	Size int64
}

type releaseReadCloser struct {
	body    io.ReadCloser
	release func() error
	once    sync.Once
	err     error
}

type contextWithoutAccountLease struct {
	context.Context
}

func (ctx contextWithoutAccountLease) Value(key any) any {
	if _, ok := key.(accountLeaseContextKey); ok {
		return nil
	}
	return ctx.Context.Value(key)
}

type temporaryDriveCopy struct {
	id    string
	token string
	bound bool
}

// TemporaryFileCopies 保存一次请求创建的临时 Drive 文件
type TemporaryFileCopies struct {
	client  *Client
	lease   *AccountLease
	copies  []temporaryDriveCopy
	sources map[string]struct{}
	// release 释放本次请求对内联附件文件的引用
	release func()
	// reused 是本次请求复用的已上传内联附件文件
	reused []FileRef
	once   sync.Once
	err    error
}

// Count 返回本次请求创建的临时文件数
func (copies *TemporaryFileCopies) Count() int {
	return len(copies.copies)
}

// SourceAccountIDs 返回临时文件的来源账户
func (copies *TemporaryFileCopies) SourceAccountIDs() []string {
	result := make([]string, 0, len(copies.sources))
	for accountID := range copies.sources {
		result = append(result, accountID)
	}
	sort.Strings(result)
	return result
}

// Cleanup 在目标账户租约释放前删除全部临时 Drive 副本
func (copies *TemporaryFileCopies) Cleanup() error {
	return copies.cleanup(context.Background())
}

// cleanup 以 parent 为父 context 同时删除全部临时 Drive 副本，删除成功或文件已不存在的副本解除绑定，删除失败的保留绑定
func (copies *TemporaryFileCopies) cleanup(parent context.Context) error {
	copies.once.Do(func() {
		if copies.release != nil {
			copies.release()
		}
		var lazyToken string
		var lazyTokenErr error
		if slices.ContainsFunc(copies.copies, func(copy temporaryDriveCopy) bool { return copy.token == "" }) {
			account, authGen := copies.lease.Account(), copies.lease.AuthGeneration()
			lazyToken = copies.client.cachedDriveTokenFor(account.ID, account, authGen)
			if lazyToken == "" {
				var at time.Time
				if lazyToken, at = pageCachedDriveToken(account.ID); lazyToken != "" {
					copies.client.storeDriveTokenFor(account.ID, account, authGen, lazyToken, at)
				}
			}
			if lazyToken == "" {
				tokenCtx, cancel := context.WithTimeout(ContextWithAccountLease(parent, copies.lease), driveCleanupTimeout)
				lazyToken, lazyTokenErr = copies.client.fetchDriveTokenFor(tokenCtx, account.ID, account, authGen)
				cancel()
			}
		}
		errs := make([]error, len(copies.copies))
		boundDeleted := make([]string, len(copies.copies))
		sem := make(chan struct{}, min(len(copies.copies), inlineMediaUploadConcurrency))
		var group sync.WaitGroup
		for index, copy := range copies.copies {
			token := copy.token
			if token == "" {
				if lazyTokenErr != nil {
					errs[index] = lazyTokenErr
					continue
				}
				token = lazyToken
			}
			group.Go(func() {
				sem <- struct{}{}
				defer func() { <-sem }()
				cleanupCtx, cancel := context.WithTimeout(parent, driveCleanupTimeout)
				defer cancel()
				cleanupCtx = ContextWithAccountLease(cleanupCtx, copies.lease)
				deleteErr := copies.client.deleteDriveFile(
					cleanupCtx, copies.lease.Account().ID, token, copy.id,
				)
				if driveFileNotFound(deleteErr, "DriveDelete") {
					deleteErr = nil
				}
				if deleteErr == nil && copy.bound {
					boundDeleted[index] = copy.id
				}
				errs[index] = deleteErr
			})
		}
		group.Wait()
		var toUnbind []string
		for _, id := range boundDeleted {
			if id != "" {
				toUnbind = append(toUnbind, id)
			}
		}
		if len(toUnbind) > 0 {
			unbindCtx, cancel := context.WithTimeout(parent, driveCleanupTimeout)
			errs = append(errs, copies.lease.pool.unbindResourcesContext(unbindCtx, copies.lease.Account().ID, toUnbind))
			cancel()
		}
		slices.Reverse(errs)
		copies.err = errors.Join(errs...)
	})
	return copies.err
}

// InlineMediaFiles 返回 contents 中由内联附件上传成的 Drive 文件 ID（多处引用的只列一次），以及是否引用了其他 Drive 文件
func InlineMediaFiles(contents []Content) (inline []string, others bool) {
	for _, content := range contents {
		for _, part := range content.Parts {
			switch {
			case part.File == nil:
			case part.File.inlineMIME != "":
				if !slices.Contains(inline, part.File.ID) {
					inline = append(inline, part.File.ID)
				}
			default:
				others = true
			}
		}
	}
	return inline, others
}

type skippedInlineMediaKey struct{}

// ContextWithoutInlineMedia 返回不复用 ids 这些已上传内联附件的上下文，其中的附件重新上传
func ContextWithoutInlineMedia(ctx context.Context, ids []string) context.Context {
	return context.WithValue(ctx, skippedInlineMediaKey{}, ids)
}

func skippedInlineMedia(ctx context.Context) []string {
	ids, _ := ctx.Value(skippedInlineMediaKey{}).([]string)
	return ids
}

// ExpireInlineMedia 使账户中 ids 对应的内联附件立即到期，之后的请求重新上传相同附件，文件在没有进行中的请求引用后删除
func (p *AccountPool) ExpireInlineMedia(ctx context.Context, accountID string, ids []string) error {
	p.mu.Lock()
	account := p.byID[accountID]
	p.mu.Unlock()
	if account == nil {
		return nil
	}
	account.storageMu.Lock()
	defer account.storageMu.Unlock()
	_, err := p.updateRuntimeContext(ctx, accountID, func(_ *Account, runtimeState *accountRuntimeState) (bool, func(*Account), error) {
		changed := false
		for _, id := range ids {
			if binding, exists := runtimeState.Resources[id]; exists && binding.Kind == "inline-media" {
				binding.UsedAt = time.Time{}
				runtimeState.Resources[id] = binding
				changed = true
			}
		}
		return changed, nil, nil
	})
	return err
}

// ForgetMissingInlineMedia 在生成请求返回 404 时查询本次复用的内联附件文件，解除 Drive 中已不存在的文件的绑定，返回是否有复用的文件已不存在
func (copies *TemporaryFileCopies) ForgetMissingInlineMedia(ctx context.Context, cause error) (bool, error) {
	var rpcError *RPCError
	if len(copies.reused) == 0 || !errors.As(cause, &rpcError) ||
		!modelBoundRPCMethod(rpcError.Method) || rpcError.StatusCode != http.StatusNotFound {
		return false, nil
	}
	drive := copies.client.transport.(DriveFileChecker)
	accountID := copies.lease.Account().ID
	ctx = ContextWithAccountLease(ctx, copies.lease)
	token, err := copies.client.GenerateAccessToken(ctx, accountID)
	if err != nil {
		return false, err
	}
	forgot := false
	for _, file := range copies.reused {
		exists, err := drive.DriveFileExists(ctx, accountID, token, file.ID)
		if err != nil {
			return forgot, err
		}
		if exists {
			continue
		}
		if err := copies.lease.pool.unbindResourceContext(ctx, file.ID); err != nil && !errors.Is(err, ErrResourceNotFound) {
			return forgot, err
		}
		forgot = true
	}
	return forgot, nil
}

func (closer *releaseReadCloser) Read(target []byte) (int, error) {
	return closer.body.Read(target)
}

func (closer *releaseReadCloser) Close() error {
	closer.once.Do(func() {
		closer.err = closer.body.Close()
		closer.err = errors.Join(closer.err, closer.release())
	})
	return closer.err
}

type fileReferenceNotFoundError struct {
	fileID string
}

func (err *fileReferenceNotFoundError) Error() string {
	return fmt.Sprintf("文件引用不存在: %s", err.fileID)
}

func (err *fileReferenceNotFoundError) Unwrap() error {
	return ErrResourceNotFound
}

func (err *fileReferenceNotFoundError) HTTPStatus() int {
	return http.StatusNotFound
}

func (err *fileReferenceNotFoundError) ErrorCode() string {
	return "file_not_found"
}

// FileService 定义公开文件 API 依赖的能力
type FileService interface {
	UploadFile(context.Context, UploadRequest) (FileRef, error)
	FileMetadata(context.Context, string) (FileMetadata, error)
	ListFiles(context.Context) ([]FileMetadata, error)
	DownloadFile(context.Context, string) (MediaStream, error)
	DeleteFile(context.Context, string) error
}

// DriveTransport 负责使用账户固定出口访问 Google Drive
type DriveTransport interface {
	UploadDrive(context.Context, string, string, UploadRequest) (FileRef, error)
	DownloadDrive(context.Context, string, string, string) (MediaStream, error)
	DeleteDrive(context.Context, string, string, string) error
}

// DriveFileChecker 负责使用账户固定出口查询 Drive 文件是否存在
type DriveFileChecker interface {
	DriveFileExists(context.Context, string, string, string) (bool, error)
}

// driveUploadPrewarmer 在查令牌与文件夹的同时预拨 Drive 上传主机与 discovery 主机连接
type driveUploadPrewarmer interface {
	PrewarmDriveUpload(context.Context, string)
}

// driveDiscoveryStarter 在后台启动账户首次 Drive discovery
type driveDiscoveryStarter interface {
	StartDriveDiscoveryAsync(context.Context, *Account)
}

// prewarmDriveUpload 预拨账户 Drive 上传主机与 discovery 主机的连接
func (c *Client) prewarmDriveUpload(ctx context.Context, accountID string) {
	if prewarmer, ok := c.transport.(driveUploadPrewarmer); ok {
		prewarmer.PrewarmDriveUpload(ctx, accountID)
	} else if prewarmer, ok := c.static.(driveUploadPrewarmer); ok {
		prewarmer.PrewarmDriveUpload(ctx, accountID)
	}
}

// startDriveDiscoveryAsync 在后台启动账户首次 Drive discovery
func (c *Client) startDriveDiscoveryAsync(ctx context.Context, account *Account) {
	if starter, ok := c.transport.(driveDiscoveryStarter); ok {
		starter.StartDriveDiscoveryAsync(ctx, account)
	} else if starter, ok := c.static.(driveDiscoveryStarter); ok {
		starter.StartDriveDiscoveryAsync(ctx, account)
	}
}

// InlineMediaTiming 记录一次内联附件处理的分项耗时与命中数量
type InlineMediaTiming struct {
	TokenFolder time.Duration
	Upload      time.Duration
	Reused      int
	Uploaded    int
}

type inlineMediaTimingKey struct{}

// ContextWithInlineMediaTiming 返回注入内联附件分项耗时记录器的上下文
func ContextWithInlineMediaTiming(ctx context.Context, timing *InlineMediaTiming) context.Context {
	return context.WithValue(ctx, inlineMediaTimingKey{}, timing)
}

func inlineMediaTimingFrom(ctx context.Context) *InlineMediaTiming {
	timing, _ := ctx.Value(inlineMediaTimingKey{}).(*InlineMediaTiming)
	return timing
}

// driveLookupFlightTimeout 是账户级令牌、应用文件夹共享查询与后台 discovery 的单次超时上限
const driveLookupFlightTimeout = 30 * time.Second

// driveCacheMatchesAccount 判断缓存项属于 account 的认证代次 authGen，account 为 nil 时不比较
func driveCacheMatchesAccount(entry cachedDriveValue, account *Account, authGen uint64) bool {
	if account == nil {
		return true
	}
	return entry.account == account && entry.authGen == authGen
}

// cachedDriveValueFor 返回 table 中该账户仍有效的缓存值，ttl 大于 0 时超过它的项视为过期
func (c *Client) cachedDriveValueFor(table *map[string]cachedDriveValue, accountID string, account *Account, authGen uint64, ttl time.Duration) string {
	c.driveCacheMu.Lock()
	defer c.driveCacheMu.Unlock()
	entry, ok := (*table)[accountID]
	if !ok || entry.value == "" || !driveCacheMatchesAccount(entry, account, authGen) || (ttl > 0 && time.Since(entry.at) > ttl) {
		return ""
	}
	return entry.value
}

// storeDriveValueFor 按账户指针与认证代次写入 table，at 为零值时按当前时刻记，同一账户已有更新代次的项时不覆盖
func (c *Client) storeDriveValueFor(table *map[string]cachedDriveValue, accountID string, account *Account, authGen uint64, value string, at time.Time) {
	if value == "" {
		return
	}
	if at.IsZero() {
		at = time.Now()
	}
	entry := cachedDriveValue{value: value, account: account, authGen: authGen, at: at}
	c.driveCacheMu.Lock()
	if *table == nil {
		*table = make(map[string]cachedDriveValue)
	}
	if prev, ok := (*table)[accountID]; ok && account != nil && prev.account == account && prev.authGen > authGen {
		c.driveCacheMu.Unlock()
		return
	}
	(*table)[accountID] = entry
	c.driveCacheMu.Unlock()
}

// invalidateDriveValue 在 table 中该账户的缓存值等于 oldValue 时删除它，oldValue 为空时无条件删除
func (c *Client) invalidateDriveValue(table *map[string]cachedDriveValue, accountID, oldValue string) {
	c.driveCacheMu.Lock()
	if entry, ok := (*table)[accountID]; ok && (oldValue == "" || entry.value == oldValue) {
		delete(*table, accountID)
	}
	c.driveCacheMu.Unlock()
}

// doCancellableFlight 合并同键并发请求，run 不持有任何请求的租约，全部等待方取消时中止；timeout 大于 0 时附带超时
func doCancellableFlight[K comparable, V any](
	ctx context.Context,
	mu *sync.Mutex,
	table *map[K]*cancellableFlight[V],
	key K,
	account *Account,
	timeout time.Duration,
	run func(context.Context) (V, error),
) (V, error) {
	mu.Lock()
	if *table == nil {
		*table = make(map[K]*cancellableFlight[V])
	}
	flight := (*table)[key]
	if flight != nil {
		flight.waiters++
		mu.Unlock()
	} else {
		baseCtx := context.WithoutCancel(ctx)
		if account != nil {
			baseCtx = contextWithFlightAccount(baseCtx, account)
		}
		var flightCtx context.Context
		var cancel context.CancelFunc
		if timeout > 0 {
			flightCtx, cancel = context.WithTimeout(baseCtx, timeout)
		} else {
			flightCtx, cancel = context.WithCancel(baseCtx)
		}
		flight = &cancellableFlight[V]{waiters: 1, cancel: cancel, done: make(chan struct{})}
		(*table)[key] = flight
		mu.Unlock()
		go func() {
			defer func() {
				cancel()
				mu.Lock()
				if (*table)[key] == flight {
					delete(*table, key)
				}
				mu.Unlock()
				close(flight.done)
			}()
			flight.value, flight.err = run(flightCtx)
		}()
	}
	select {
	case <-flight.done:
		return flight.value, flight.err
	case <-ctx.Done():
		mu.Lock()
		flight.waiters--
		stop := flight.waiters == 0
		if stop && (*table)[key] == flight {
			delete(*table, key)
		}
		mu.Unlock()
		if stop {
			flight.cancel()
		}
		var zero V
		return zero, ctx.Err()
	}
}

// cachedDriveTokenFor 返回仍在 pageTokenLifetime 内的 Drive access token 缓存
func (c *Client) cachedDriveTokenFor(accountID string, account *Account, authGen uint64) string {
	return c.cachedDriveValueFor(&c.driveTokens, accountID, account, authGen, pageTokenLifetime)
}

func (c *Client) storeDriveTokenFor(accountID string, account *Account, authGen uint64, token string, at time.Time) {
	c.storeDriveValueFor(&c.driveTokens, accountID, account, authGen, token, at)
}

func (c *Client) invalidateDriveToken(accountID, oldToken string) {
	c.invalidateDriveValue(&c.driveTokens, accountID, oldToken)
}

// fetchDriveTokenFor 优先命中缓存，否则按账户合并并发查询 Drive access token 并回写缓存
func (c *Client) fetchDriveTokenFor(ctx context.Context, accountID string, account *Account, authGen uint64) (string, error) {
	if cached := c.cachedDriveTokenFor(accountID, account, authGen); cached != "" {
		return cached, nil
	}
	return doCancellableFlight(ctx, &c.driveCacheMu, &c.driveTokenFlights, accountID, account, driveLookupFlightTimeout, func(fetchCtx context.Context) (string, error) {
		if cached := c.cachedDriveTokenFor(accountID, account, authGen); cached != "" {
			return cached, nil
		}
		token, err := c.GenerateAccessToken(fetchCtx, accountID)
		if err != nil {
			return "", err
		}
		c.storeDriveTokenFor(accountID, account, authGen, token, time.Now())
		return token, nil
	})
}

// cachedAppFolderFor 返回无 TTL 过期的账户应用文件夹 ID 缓存
func (c *Client) cachedAppFolderFor(accountID string, account *Account, authGen uint64) string {
	return c.cachedDriveValueFor(&c.appFolders, accountID, account, authGen, 0)
}

func (c *Client) storeAppFolderFor(accountID string, account *Account, authGen uint64, folder string) {
	c.storeDriveValueFor(&c.appFolders, accountID, account, authGen, folder, time.Time{})
}

func (c *Client) invalidateAppFolder(accountID, oldFolder string) {
	c.invalidateDriveValue(&c.appFolders, accountID, oldFolder)
}

// fetchAppFolderFor 按账户指针与认证代次读取或申请账户应用文件夹 ID，onSent 在 GetAppFolder 发出后回调
func (c *Client) fetchAppFolderFor(ctx context.Context, accountID string, account *Account, authGen uint64, onSent func()) (string, error) {
	if cached := c.cachedAppFolderFor(accountID, account, authGen); cached != "" {
		return cached, nil
	}
	return doCancellableFlight(ctx, &c.driveCacheMu, &c.appFolderFlights, accountID, account, driveLookupFlightTimeout, func(fetchCtx context.Context) (string, error) {
		if cached := c.cachedAppFolderFor(accountID, account, authGen); cached != "" {
			return cached, nil
		}
		if onSent != nil {
			var once sync.Once
			fire := func() { once.Do(onSent) }
			fetchCtx = withRequestWroteHeaders(fetchCtx, fire)
			defer fire()
		}
		folder, err := c.appFolder(fetchCtx, accountID)
		if err != nil {
			return "", err
		}
		markAppFolderCalled(fetchCtx, accountID)
		c.storeAppFolderFor(accountID, account, authGen, folder)
		return folder, nil
	})
}

// doInlineUpload 合并同账户同一个待上传内联附件的并发上传，run 不持有任何请求的租约，全部等待方取消时中止
func (c *Client) doInlineUpload(ctx context.Context, accountID string, account *Account, key inlineMediaKey, run func(context.Context) (FileRef, error)) (FileRef, error) {
	return doCancellableFlight(ctx, &c.inlineUploadMu, &c.inlineUploads, inlineUploadFlightKey{accountID: accountID, key: key}, account, 0, run)
}

// driveUploadState 是同一批并发上传共享的账户令牌与应用文件夹，tokenFromCache 与 folderFromCache 表示取值在这批上传开始前就已存在
// 约束：token 与 folder 由 mu 保护，tokenFromCache 与 folderFromCache 创建后只读
type driveUploadState struct {
	mu              sync.Mutex
	token, folder   string
	tokenFromCache  bool
	folderFromCache bool
}

func (state *driveUploadState) current() (token, folder string) {
	state.mu.Lock()
	defer state.mu.Unlock()
	return state.token, state.folder
}

// resolve 返回这批上传当前使用的令牌与应用文件夹：共享取值，账户缓存中有取值时以缓存为准
func (state *driveUploadState) resolve(c *Client, accountID string, account *Account, authGen uint64) (token, folder string) {
	token, folder = state.current()
	if fresh := c.cachedDriveTokenFor(accountID, account, authGen); fresh != "" {
		token = fresh
	}
	if fresh := c.cachedAppFolderFor(accountID, account, authGen); fresh != "" {
		folder = fresh
	}
	return token, folder
}

// refreshForRetry 在 401（缓存令牌）或 404（缓存应用文件夹）时失效缓存并刷新，返回重试所需的令牌与文件夹
// 不满足重试条件时返回 retry=false，刷新失败时返回刷新错误
// 刷新后优先取账户缓存中的最新值，调用方须在重试前重置数据读取器
func (c *Client) refreshForRetry(ctx context.Context, accountID string, account *Account, authGen uint64, state *driveUploadState, uploadErr error, useToken, useFolder string) (token, folder string, retry bool, err error) {
	switch driveUploadHTTPStatus(uploadErr) {
	case http.StatusUnauthorized:
		if !state.tokenFromCache {
			return "", "", false, nil
		}
		c.invalidateDriveToken(accountID, useToken)
		refreshed, refreshErr := c.fetchDriveTokenFor(ctx, accountID, account, authGen)
		if refreshErr != nil {
			return "", "", false, refreshErr
		}
		state.mu.Lock()
		state.token = refreshed
		state.mu.Unlock()
		_, folder = state.resolve(c, accountID, account, authGen)
		return refreshed, folder, true, nil
	case http.StatusNotFound:
		if !state.folderFromCache {
			return "", "", false, nil
		}
		c.invalidateAppFolder(accountID, useFolder)
		refreshed, refreshErr := c.fetchAppFolderFor(ctx, accountID, account, authGen, nil)
		if refreshErr != nil {
			return "", "", false, refreshErr
		}
		state.mu.Lock()
		state.folder = refreshed
		state.mu.Unlock()
		token, _ = state.resolve(c, accountID, account, authGen)
		return token, refreshed, true, nil
	}
	return "", "", false, nil
}

// checkImage 由页面发出官网插入图片时的 CheckImage，响应与错误都不影响上传
func (c *Client) checkImage(ctx context.Context, accountID string, blob *Blob) {
	if !strings.HasPrefix(blob.MIME, "image/") {
		return
	}
	if rawB64 := blob.RawBase64(); len(rawB64) >= 4096 {
		mimeJSON, _ := json.Marshal(blob.MIME)
		prefix := make([]byte, 0, len(mimeJSON)+6)
		prefix = append(prefix, `[[`...)
		prefix = append(prefix, mimeJSON...)
		prefix = append(prefix, `,"`...)
		_, _ = c.readRPCParts(issuedByPage(ctx), "CheckImage", accountID, [][]byte{prefix, rawB64, []byte(`"]]`)})
		return
	}
	body, _ := json.Marshal([][]any{{blob.MIME, BlobBase64JSON{blob: blob}}})
	_, _ = c.readRPC(issuedByPage(ctx), "CheckImage", accountID, body)
}

// checkImageAsync 与内联图片的上传同时由页面发出官网插入图片时的 CheckImage，响应与错误都不影响上传；返回的函数取消尚未完成的检查，上传不等待检查
func (c *Client) checkImageAsync(ctx context.Context, accountID string, blob *Blob) context.CancelFunc {
	if !strings.HasPrefix(blob.MIME, "image/") {
		return func() {}
	}
	ctx, cancel := context.WithCancel(ctx)
	go c.checkImage(ctx, accountID, blob)
	return cancel
}

// GenerateAccessToken 获取网页账户授权的短期 bearer token
func (c *Client) GenerateAccessToken(ctx context.Context, accountID string) (string, error) {
	response, err := c.do(ctx, "GenerateAccessToken", accountID, "", []byte(`["users/me"]`), false)
	if err != nil {
		return "", err
	}
	defer response.Body.Close()
	return parseFirstString(response.Body, "GenerateAccessToken", "bearer token")
}

// appFolder 以官网对话附件上传前的 GetAppFolder 读取账户的应用文件夹 ID
func (c *Client) appFolder(ctx context.Context, accountID string) (string, error) {
	response, err := c.do(ctx, "GetAppFolder", accountID, "", []byte("[]"), false)
	if err != nil {
		return "", err
	}
	defer response.Body.Close()
	return parseFirstString(response.Body, "GetAppFolder", "应用文件夹 ID")
}

// parseFirstString 读取响应数组索引 0 的非空字符串，name 为错误中的字段名
func parseFirstString(source io.Reader, method string, name string) (string, error) {
	raw, err := io.ReadAll(newSparseJSONReader(source))
	if err != nil {
		return "", fmt.Errorf("读取 %s: %w", method, err)
	}
	root, err := rawArray(raw, "$", raw)
	if err != nil {
		return "", withMethod(err, method)
	}
	if len(root) == 0 || isJSONNull(root[0]) {
		return "", &ProtocolEvidenceError{Method: method, Path: "$[0]", Detail: "缺少 " + name, Raw: raw}
	}
	value, err := rawString(root[0], "$[0]", raw)
	if err != nil {
		return "", withMethod(err, method)
	}
	if strings.TrimSpace(value) == "" {
		return "", &ProtocolEvidenceError{Method: method, Path: "$[0]", Detail: name + " 为空", Raw: raw}
	}
	return value, nil
}

// uploadFile 上传文件并返回可用于 GenerateContent 的 Drive 引用与本次上传使用的 access token
func (c *Client) uploadFile(ctx context.Context, request UploadRequest) (FileRef, string, error) {
	if strings.TrimSpace(request.Name) == "" || strings.TrimSpace(request.MIME) == "" || request.Size == 0 || request.Reader == nil {
		return FileRef{}, "", fmt.Errorf("上传文件需要名称、MIME 和数据")
	}
	token, err := c.GenerateAccessToken(ctx, request.AccountID)
	if err != nil {
		return FileRef{}, "", err
	}
	if request.Size > 0 {
		if request.Folder, err = c.appFolder(ctx, request.AccountID); err != nil {
			return FileRef{}, "", err
		}
	}
	file, err := c.transport.(DriveTransport).UploadDrive(ctx, request.AccountID, token, request)
	return file, token, err
}

func (c *Client) deleteDriveFile(ctx context.Context, accountID string, token string, fileID string) error {
	return c.transport.(DriveTransport).DeleteDrive(ctx, accountID, token, fileID)
}

// DriveSharer 负责把 Drive 文件设为知道链接的任何人可查看
type DriveSharer interface {
	ShareDrive(ctx context.Context, accountID string, token string, fileID string) error
}

func (c *Client) shareDriveFile(ctx context.Context, accountID string, token string, fileID string) error {
	return c.transport.(DriveSharer).ShareDrive(ctx, accountID, token, fileID)
}

// UploadFile 获取账户并发槽位（按 perAccountConcurrency 分配）完成 Drive 上传并持久化资源绑定
// 未指定账户且未在上下文固定租约时按空闲槽位优先遍历候选账户，仅在尚未读取请求体且遇确定认证失效时换号重试
func (s *PooledService) UploadFile(ctx context.Context, request UploadRequest) (FileRef, error) {
	fields := UploadFields{Purpose: request.Purpose, ExpiresAfter: request.ExpiresAfter, Share: request.Share}
	resolved := request.ResolveFields == nil
	opts := s.requestOptions()
	selection := AccountSelection{AccountID: request.AccountID}
	_, pinned := AccountLeaseFromContext(ctx)
	automatic := request.AccountID == "" && !pinned
	source := request.Reader
	maxAttempts := 1
	var candidateAccountIDs []string
	if automatic {
		var err error
		if candidateAccountIDs, err = s.pool.fileUploadAccountIDs(ctx); err != nil {
			return FileRef{}, err
		}
		maxAttempts = len(candidateAccountIDs)
	}
	var file FileRef
	var uploadErr error
	for attempt := 0; attempt < maxAttempts; attempt++ {
		if automatic {
			selection.AccountID = candidateAccountIDs[attempt]
		}
		lease, owned, err := resolveAccountLease(ctx, s.pool, selection)
		if err != nil {
			if uploadErr != nil && errors.Is(err, ErrNoEligibleAccount) {
				return file, uploadErr
			}
			return FileRef{}, err
		}
		request.AccountID = lease.Account().ID
		attemptCtx := ContextWithAccountLease(ctx, lease)
		counter := newUploadCountingReader(source)
		request.Reader = counter
		var token string
		file, token, uploadErr = s.client.uploadFile(attemptCtx, request)
		if uploadErr == nil && !resolved {
			fields, uploadErr = request.ResolveFields(attemptCtx)
			resolved = uploadErr == nil
		}
		var share bool
		if uploadErr == nil {
			share, uploadErr = shareFile(opts, fields.Share, opts.FileSharingUploads)
		}
		if uploadErr == nil && share {
			uploadErr = s.client.shareDriveFile(attemptCtx, request.AccountID, token, file.ID)
		}
		if uploadErr == nil {
			metadata := counter.metadata(fields.Purpose, request.Alias)
			metadata.CreatedAt = time.Now().UTC()
			if fields.ExpiresAfter > 0 {
				metadata.ExpiresAt = metadata.CreatedAt.Add(fields.ExpiresAfter)
			}
			metadata.Shared = share
			uploadErr = lease.BindFileResource(attemptCtx, file, metadata)
		}
		if uploadErr != nil && file.ID != "" {
			cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(attemptCtx), driveCleanupTimeout)
			cleanupErr := s.client.deleteDriveFile(cleanupCtx, request.AccountID, token, file.ID)
			cancel()
			if cleanupErr != nil && !driveFileNotFound(cleanupErr, "DriveDelete") {
				slog.Warn("Drive 文件回收失败", "account", request.AccountID, "file", file.ID, "error", cleanupErr)
			}
		}
		authFailure := DefinitiveAuthenticationFailure(uploadErr)
		driveUnavailable := false
		switch {
		case driveAuthorizationMissing(uploadErr):
			s.pool.recordDriveAccess(lease.Account(), DriveDenied)
			driveUnavailable = true
		case driveStorageQuotaExceeded(uploadErr):
			s.pool.markDriveFull(lease.Account())
			driveUnavailable = true
		}
		stateErr := error(nil)
		if authFailure {
			stateErr = lease.ConfirmAuthenticationFailure(ctx, uploadErr)
		} else if uploadErr == nil {
			stateErr = errors.Join(
				lease.MarkAuthenticationValid(),
				s.pool.ClearCooldownIfGeneration(
					request.AccountID, "", lease.ModelAccessGeneration(), lease.CheckedAt(),
				),
			)
		}
		uploadErr = errors.Join(uploadErr, stateErr)
		releaseErr := error(nil)
		if owned {
			releaseErr = lease.Release()
			uploadErr = errors.Join(uploadErr, releaseErr)
		}
		if uploadErr == nil || !automatic || !authFailure && !errors.Is(uploadErr, ErrRenewalUnfinished) && !driveUnavailable || counter.count != 0 || stateErr != nil || releaseErr != nil {
			return file, uploadErr
		}
	}
	return file, uploadErr
}

// fileUploadAccountIDs 返回请求所属 API key 可用且 Drive 可用的上传候选账户，有空闲并发槽位的在前，同组内已授权 Drive 的在前
// 候选账户都没有可用的 Drive 时返回 ErrNoDriveAccount，没有候选账户时返回 ErrNoEligibleAccount
func (p *AccountPool) fileUploadAccountIDs(ctx context.Context) ([]string, error) {
	selection := p.ScopedSelection(ctx, AccountSelection{})
	selection.RequireDrive = true
	p.mu.Lock()
	defer p.mu.Unlock()
	available := make([]*Account, 0, len(p.accounts))
	busy := make([]*Account, 0, len(p.accounts))
	indices, err := p.selectionIndicesLocked(selection)
	if err != nil {
		return nil, err
	}
	for _, index := range indices {
		account := p.accounts[index]
		if !account.Config.Enabled || account.State != AccountReady {
			continue
		}
		if account.active < p.perAccountConcurrency {
			available = append(available, account)
			continue
		}
		busy = append(busy, account)
	}
	now := time.Now()
	ids := make([]string, 0, len(available)+len(busy))
	for _, group := range [][]*Account{available, busy} {
		slices.SortStableFunc(group, func(left, right *Account) int {
			return p.driveRankLocked(left, now) - p.driveRankLocked(right, now)
		})
		for _, account := range group {
			ids = append(ids, account.ID)
		}
	}
	if len(ids) == 0 {
		return nil, ErrNoEligibleAccount
	}
	return ids, nil
}

// FileMetadata 返回公开上传文件的持久元数据
func (s *PooledService) FileMetadata(ctx context.Context, fileID string) (FileMetadata, error) {
	return s.pool.FileMetadata(ctx, fileID)
}

// BindFileResource 保存上传文件的账户绑定与公开元数据，metadata 提供大小、用途、公开文件名、摘要、视频时长、创建时间与到期时间，创建时间为零时取当前时间
func (l *AccountLease) BindFileResource(ctx context.Context, file FileRef, metadata FileMetadata) error {
	l.operation.Lock()
	defer l.operation.Unlock()
	if l.released {
		return fmt.Errorf("账户租约已释放")
	}
	l.account.storageMu.Lock()
	defer l.account.storageMu.Unlock()
	return l.pool.bindFileResource(ctx, file, l.account.ID, metadata)
}

func (p *AccountPool) bindFileResource(ctx context.Context, file FileRef, accountID string, metadata FileMetadata) error {
	p.fileBindMu.Lock()
	defer p.fileBindMu.Unlock()
	_, err := p.updateRuntimeContext(ctx, accountID, func(_ *Account, runtimeState *accountRuntimeState) (bool, func(*Account), error) {
		if owner, exists := p.resources[file.ID]; exists && owner != accountID {
			return false, nil, fmt.Errorf("资源 %s 已绑定账户 %s", file.ID, owner)
		}
		if metadata.Alias != "" {
			for resourceID, owner := range p.resources {
				if resourceID != file.ID && p.byID[owner].runtime.Resources[resourceID].Alias == metadata.Alias {
					return false, nil, &fileAliasExistsError{alias: metadata.Alias}
				}
			}
		}
		createdAt := metadata.CreatedAt
		if createdAt.IsZero() {
			createdAt = time.Now().UTC()
		}
		if existing, exists := runtimeState.Resources[file.ID]; exists && !existing.CreatedAt.IsZero() {
			createdAt = existing.CreatedAt
		}
		runtimeState.Resources[file.ID] = ResourceBinding{
			Kind: "drive-file", Name: file.Name, MIME: file.MIME, Size: metadata.Size, Purpose: metadata.Purpose, CreatedAt: createdAt,
			Alias: metadata.Alias, SHA256: metadata.SHA256, VideoDuration: metadata.VideoDuration, ExpiresAt: metadata.ExpiresAt,
			Shared: metadata.Shared,
		}
		return true, nil, nil
	})
	return err
}

// FileMetadata 返回 runtime-state 中的公开文件元数据，受 API key 账户范围限制时范围外文件返回 ErrResourceNotFound
func (p *AccountPool) FileMetadata(ctx context.Context, fileID string) (FileMetadata, error) {
	fileID = strings.TrimSpace(fileID)
	if fileID == "" {
		return FileMetadata{}, fmt.Errorf("%w: 文件 ID 为空", ErrResourceNotFound)
	}
	bound, allowed := p.apiKeyScope(ctx)
	if err := p.refreshScopedResource(ctx, fileID, bound, allowed); err != nil {
		return FileMetadata{}, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	accountID, exists := p.resources[fileID]
	if !exists || bound && !accountAllowed(allowed, accountID) {
		return FileMetadata{}, fmt.Errorf("%w: %s", ErrResourceNotFound, fileID)
	}
	binding, exists := p.byID[accountID].runtime.Resources[fileID]
	if !exists || binding.Kind != "drive-file" || binding.Name == "" || binding.MIME == "" || binding.Size <= 0 || binding.Purpose == "" {
		return FileMetadata{}, fmt.Errorf("%w: %s", ErrResourceNotFound, fileID)
	}
	return binding.fileMetadata(fileID), nil
}

func (binding ResourceBinding) fileMetadata(fileID string) FileMetadata {
	return FileMetadata{
		ID: fileID, Name: binding.Name, MIME: binding.MIME, Purpose: binding.Purpose, Size: binding.Size, CreatedAt: binding.CreatedAt,
		Alias: binding.Alias, SHA256: binding.SHA256, VideoDuration: binding.VideoDuration, ExpiresAt: binding.ExpiresAt,
		Shared: binding.Shared,
	}
}

// ListFiles 返回全部公开上传文件的持久元数据
func (s *PooledService) ListFiles(ctx context.Context) ([]FileMetadata, error) {
	return s.pool.ListFiles(ctx)
}

// refreshRuntimes 刷新账户的 runtime-state，bound 为 true 时只刷新 allowed 中的账户，账户目录已删除的账户标记为不可用
func (p *AccountPool) refreshRuntimes(ctx context.Context, bound bool, allowed map[string]struct{}) error {
	p.mu.Lock()
	accounts := make([]*Account, 0, len(p.accounts))
	for _, account := range p.accounts {
		if !bound || accountAllowed(allowed, account.ID) {
			accounts = append(accounts, account)
		}
	}
	p.mu.Unlock()
	var failures []error
	for _, result := range p.refreshAccountRuntimes(ctx, accounts) {
		if errors.Is(result.err, ErrAccountNotFound) {
			p.markStaleAccountUnavailable(result.account)
		} else if result.err != nil {
			failures = append(failures, result.err)
		}
	}
	return errors.Join(failures...)
}

// ListFiles 刷新可见账户 runtime-state 后返回当前 API key 可见的公开上传文件，按创建时间从新到旧排列
func (p *AccountPool) ListFiles(ctx context.Context) ([]FileMetadata, error) {
	bound, allowed := p.apiKeyScope(ctx)
	if err := p.refreshRuntimes(ctx, bound, allowed); err != nil {
		return nil, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	files := []FileMetadata{}
	for fileID, accountID := range p.resources {
		if bound && !accountAllowed(allowed, accountID) {
			continue
		}
		binding := p.byID[accountID].runtime.Resources[fileID]
		if binding.Kind != "drive-file" || binding.Name == "" || binding.MIME == "" || binding.Size <= 0 || binding.Purpose == "" {
			continue
		}
		files = append(files, binding.fileMetadata(fileID))
	}
	sort.Slice(files, func(i, j int) bool {
		if !files[i].CreatedAt.Equal(files[j].CreatedAt) {
			return files[i].CreatedAt.After(files[j].CreatedAt)
		}
		return files[i].ID < files[j].ID
	})
	return files, nil
}

// DownloadFile 通过资源所属账户下载 Drive 文件，调用方须关闭返回的 MediaStream.Body 以释放租约
func (s *PooledService) DownloadFile(ctx context.Context, fileID string) (MediaStream, error) {
	lease, owned, err := resolveAccountLease(ctx, s.pool, AccountSelection{ResourceID: strings.TrimSpace(fileID)})
	if err != nil {
		return MediaStream{}, err
	}
	accountID := lease.Account().ID
	token, downloadErr := s.client.GenerateAccessToken(ContextWithAccountLease(ctx, lease), accountID)
	var media MediaStream
	if downloadErr == nil {
		media, downloadErr = s.client.transport.(DriveTransport).DownloadDrive(ContextWithAccountLease(ctx, lease), accountID, token, fileID)
	}
	if DefinitiveAuthenticationFailure(downloadErr) {
		downloadErr = errors.Join(downloadErr, lease.ConfirmAuthenticationFailure(ctx, downloadErr))
	} else if downloadErr == nil {
		downloadErr = errors.Join(
			lease.MarkAuthenticationValid(),
			s.pool.ClearCooldownIfGeneration(
				accountID, "", lease.ModelAccessGeneration(), lease.CheckedAt(),
			),
		)
	}
	if downloadErr == nil && owned {
		media.Body = &releaseReadCloser{body: media.Body, release: lease.Release}
	} else if owned {
		downloadErr = errors.Join(downloadErr, lease.Release())
	}
	if driveFileNotFound(downloadErr, "DriveDownload") {
		unbindErr := s.pool.unbindResourceContext(ctx, fileID)
		if errors.Is(unbindErr, ErrResourceNotFound) {
			unbindErr = nil
		}
		downloadErr = errors.Join(&fileReferenceNotFoundError{fileID: fileID}, unbindErr)
	}
	return media, downloadErr
}

// DeleteFile 使用资源创建账户删除 Drive 文件和持久绑定
func (s *PooledService) DeleteFile(ctx context.Context, fileID string) error {
	fileID = strings.TrimSpace(fileID)
	if _, err := s.pool.FileMetadata(ctx, fileID); err != nil {
		return err
	}
	return s.deleteDriveResource(ctx, fileID)
}

// deleteDriveResource 使用资源创建账户删除已绑定的 Drive 文件并解除绑定，上游文件已不存在时解除绑定并返回文件引用不存在
func (s *PooledService) deleteDriveResource(ctx context.Context, fileID string) error {
	lease, owned, err := resolveAccountLease(ctx, s.pool, AccountSelection{ResourceID: fileID})
	if err != nil {
		return err
	}
	accountID := lease.Account().ID
	attemptCtx := ContextWithAccountLease(ctx, lease)
	token, deleteErr := s.client.GenerateAccessToken(attemptCtx, accountID)
	if deleteErr == nil {
		deleteErr = s.client.deleteDriveFile(attemptCtx, accountID, token, fileID)
	}
	stateErr := error(nil)
	if DefinitiveAuthenticationFailure(deleteErr) {
		stateErr = lease.ConfirmAuthenticationFailure(ctx, deleteErr)
	} else if deleteErr == nil {
		stateErr = errors.Join(
			lease.MarkAuthenticationValid(),
			s.pool.ClearCooldownIfGeneration(
				accountID, "", lease.ModelAccessGeneration(), lease.CheckedAt(),
			),
		)
	}
	missing := driveFileNotFound(deleteErr, "DriveDelete")
	unbindErr := error(nil)
	if deleteErr == nil || missing {
		unbindErr = s.pool.unbindResourceContext(ctx, fileID)
		if errors.Is(unbindErr, ErrResourceNotFound) {
			unbindErr = nil
		}
	}
	if missing {
		deleteErr = &fileReferenceNotFoundError{fileID: fileID}
	}
	deleteErr = errors.Join(deleteErr, stateErr, unbindErr)
	if owned {
		deleteErr = errors.Join(deleteErr, lease.Release())
	}
	return deleteErr
}

func driveFileNotFound(err error, method string) bool {
	var rpcError *RPCError
	return errors.As(err, &rpcError) && rpcError.Method == method && rpcError.StatusCode == http.StatusNotFound
}

// uploadFailureSummary 汇总一次内联附件上传批次的逐项失败，区分满额、缺 Drive 授权与其他错误，并保留首个确定认证失效
type uploadFailureSummary struct {
	quota       int
	authMissing int
	other       int
	authErr     error
}

// add 记录一条失败；callerCanceled 为 false 时跳过同批 cancelUploads 引发的 context.Canceled
func (s *uploadFailureSummary) add(cause error, callerCanceled bool) {
	if cause == nil {
		return
	}
	if s.authErr == nil && DefinitiveAuthenticationFailure(cause) {
		s.authErr = cause
	}
	switch {
	case driveStorageQuotaExceeded(cause):
		s.quota++
	case driveAuthorizationMissing(cause):
		s.authMissing++
	case errors.Is(cause, context.Canceled) && !callerCanceled:
	default:
		s.other++
	}
}

func (s uploadFailureSummary) allAuthMissing() bool {
	return s.authMissing > 0 && s.quota == 0 && s.other == 0
}

func (s uploadFailureSummary) allQuotaExceeded() bool {
	return s.quota > 0 && s.authMissing == 0 && s.other == 0
}

// allErrorsMatch 判断 err 非空且展开合并错误后的每个非空子错误都满足 match
func allErrorsMatch(err error, match func(error) bool) bool {
	if err == nil {
		return false
	}
	for cur := err; cur != nil; cur = errors.Unwrap(cur) {
		if joined, ok := cur.(interface{ Unwrap() []error }); ok {
			matched := false
			for _, sub := range joined.Unwrap() {
				if sub == nil {
					continue
				}
				if !allErrorsMatch(sub, match) {
					return false
				}
				matched = true
			}
			return matched
		}
	}
	return match(err)
}

// driveAuthorizationMissing 判断错误（及合并错误的全部子错误）均因账户仅缺少 Google Drive 授权被拒绝
func driveAuthorizationMissing(err error) bool {
	return allErrorsMatch(err, func(item error) bool {
		var rpcError *RPCError
		return errors.As(item, &rpcError) && (rpcError.Method == "GenerateAccessToken" || rpcError.Method == "GetAppFolder") &&
			rpcError.StatusCode == http.StatusUnauthorized && rpcError.Code == 16 &&
			strings.Contains(strings.ToLower(rpcError.Message), "unauthorized_client")
	})
}

// driveStorageQuotaExceeded 判断错误（及合并错误的全部子错误）均因 Drive 账户存储空间已满被拒绝，包括续传的初始化与分块上传
func driveStorageQuotaExceeded(err error) bool {
	return allErrorsMatch(err, func(item error) bool {
		var rpcError *RPCError
		return errors.As(item, &rpcError) && slices.Contains([]string{"DriveUpload", "DriveUploadInit", "DriveUploadChunk"}, rpcError.Method) &&
			rpcError.StatusCode == http.StatusForbidden && strings.Contains(rpcError.Message, `"storageQuotaExceeded"`)
	})
}

// pageCachedDriveToken 读取账户当前常驻 WAA 页面中仍在有效期的 Drive access token
func pageCachedDriveToken(accountID string) (string, time.Time) {
	if worker := pageWorker(accountID); worker != nil {
		if page, ok := worker.current().(*goWAARuntime); ok {
			return page.pageTokenEntry()
		}
	}
	return "", time.Time{}
}

// CopyFileReferencesToLease 将跨账户文件引用复制到目标账户并返回改写后的内容
// 来源账户按 ID 升序逐一获取一次租约以避免跨账户死锁，不同文件最多 inlineMediaUploadConcurrency 并发复制
func (s *PooledService) CopyFileReferencesToLease(
	ctx context.Context,
	target *AccountLease,
	contents []Content,
) ([]Content, *TemporaryFileCopies, error) {
	rewritten := cloneContentsForFileCopies(contents)
	copies := &TemporaryFileCopies{
		client: s.client, lease: target, sources: make(map[string]struct{}),
	}
	targetID := target.Account().ID
	type partIndex struct {
		content int
		part    int
	}
	type copyJob struct {
		fileID   string
		owner    string
		metadata FileMetadata
		parts    []partIndex
	}
	jobIndex := make(map[string]int)
	ownerFirstFile := make(map[string]string)
	jobs := make([]copyJob, 0)
	for contentIndex := range rewritten {
		for partIndexVal := range rewritten[contentIndex].Parts {
			part := &rewritten[contentIndex].Parts[partIndexVal]
			if part.File == nil {
				continue
			}
			fileID := strings.TrimSpace(part.File.ID)
			if existing, ok := jobIndex[fileID]; ok {
				jobs[existing].parts = append(jobs[existing].parts, partIndex{content: contentIndex, part: partIndexVal})
				continue
			}
			owner, metadata, err := s.pool.fileReferenceMetadata(ctx, fileID, targetID)
			if err != nil {
				return nil, nil, errors.Join(err, copies.Cleanup())
			}
			if owner == targetID {
				continue
			}
			copies.sources[owner] = struct{}{}
			if _, ok := ownerFirstFile[owner]; !ok {
				ownerFirstFile[owner] = fileID
			}
			jobIndex[fileID] = len(jobs)
			jobs = append(jobs, copyJob{
				fileID:   fileID,
				owner:    owner,
				metadata: metadata,
				parts:    []partIndex{{content: contentIndex, part: partIndexVal}},
			})
		}
	}
	if len(jobs) == 0 {
		return rewritten, copies, nil
	}

	sourceOwners := make([]string, 0, len(copies.sources))
	for owner := range copies.sources {
		sourceOwners = append(sourceOwners, owner)
	}
	sort.Strings(sourceOwners)
	type sourceState struct {
		lease          *AccountLease
		account        *Account
		authGen        uint64
		tokenMu        sync.Mutex
		token          string
		tokenFromCache bool
		authFailed     bool
		succeeded      bool
	}
	sources := make(map[string]*sourceState, len(sourceOwners))
	releaseSources := func() error {
		var releaseErr error
		for _, owner := range sourceOwners {
			if st := sources[owner]; st != nil && st.lease != nil {
				releaseErr = errors.Join(releaseErr, st.lease.Release())
				st.lease = nil
			}
		}
		return releaseErr
	}
	sourceBaseCtx := contextWithoutAccountLease{Context: ctx}
	for _, owner := range sourceOwners {
		lease, err := s.pool.AcquireFor(sourceBaseCtx, AccountSelection{ResourceID: ownerFirstFile[owner]})
		if err != nil {
			return nil, nil, errors.Join(err, releaseSources(), copies.Cleanup())
		}
		sources[owner] = &sourceState{
			lease:   lease,
			account: lease.Account(),
			authGen: lease.AuthGeneration(),
		}
	}

	targetCtx := ContextWithAccountLease(ctx, target)
	targetAccount := target.Account()
	targetAuthGen := target.AuthGeneration()
	s.client.prewarmDriveUpload(targetCtx, targetID)
	startDiscovery := func() { s.client.startDriveDiscoveryAsync(targetCtx, targetAccount) }

	targetToken := s.client.cachedDriveTokenFor(targetID, targetAccount, targetAuthGen)
	if targetToken == "" {
		if tok, at := pageCachedDriveToken(targetID); tok != "" {
			s.client.storeDriveTokenFor(targetID, targetAccount, targetAuthGen, tok, at)
			targetToken = tok
		}
	}
	targetTokenFromCache := targetToken != ""
	targetFolder := s.client.cachedAppFolderFor(targetID, targetAccount, targetAuthGen)
	targetFolderFromCache := targetFolder != ""
	if targetFolderFromCache {
		startDiscovery()
	}

	lookupCtx, cancelLookup := context.WithCancel(ctx)
	var lookupErrMu sync.Mutex
	var targetLookupErr error
	var sourceLookupErr error
	var lookupWG sync.WaitGroup
	recordTargetLookupErr := func(err error) {
		lookupErrMu.Lock()
		if targetLookupErr == nil || errors.Is(targetLookupErr, context.Canceled) && ctx.Err() == nil ||
			!DefinitiveAuthenticationFailure(targetLookupErr) && DefinitiveAuthenticationFailure(err) {
			targetLookupErr = err
		}
		lookupErrMu.Unlock()
	}
	if targetToken == "" {
		lookupWG.Go(func() {
			tok, err := s.client.fetchDriveTokenFor(ContextWithAccountLease(lookupCtx, target), targetID, targetAccount, targetAuthGen)
			if err != nil {
				recordTargetLookupErr(err)
				cancelLookup()
				return
			}
			targetToken = tok
		})
	}
	if targetFolder == "" {
		lookupWG.Go(func() {
			folder, err := s.client.fetchAppFolderFor(ContextWithAccountLease(lookupCtx, target), targetID, targetAccount, targetAuthGen, startDiscovery)
			if err != nil {
				recordTargetLookupErr(err)
				cancelLookup()
				return
			}
			targetFolder = folder
		})
	}
	for _, owner := range sourceOwners {
		st := sources[owner]
		tok := s.client.cachedDriveTokenFor(owner, st.account, st.authGen)
		if tok == "" {
			if pageTok, at := pageCachedDriveToken(owner); pageTok != "" {
				s.client.storeDriveTokenFor(owner, st.account, st.authGen, pageTok, at)
				tok = pageTok
			}
		}
		if tok != "" {
			st.token = tok
			st.tokenFromCache = true
			continue
		}
		lookupWG.Go(func() {
			srcCtx := ContextWithAccountLease(lookupCtx, st.lease)
			fetched, err := s.client.fetchDriveTokenFor(srcCtx, owner, st.account, st.authGen)
			if err != nil {
				if DefinitiveAuthenticationFailure(err) {
					s.client.InvalidateDriveCache(owner)
					err = errors.Join(err, st.lease.ConfirmAuthenticationFailure(ctx, err))
				}
				lookupErrMu.Lock()
				if sourceLookupErr == nil || errors.Is(sourceLookupErr, context.Canceled) && ctx.Err() == nil {
					sourceLookupErr = err
				}
				lookupErrMu.Unlock()
				cancelLookup()
				return
			}
			st.token = fetched
		})
	}
	lookupWG.Wait()
	cancelLookup()

	if sourceLookupErr != nil && errors.Is(targetLookupErr, context.Canceled) && ctx.Err() == nil {
		targetLookupErr = nil
	}
	if targetLookupErr != nil {
		if DefinitiveAuthenticationFailure(targetLookupErr) {
			s.client.InvalidateDriveCache(targetID)
			targetLookupErr = errors.Join(targetLookupErr, target.ConfirmAuthenticationFailure(targetCtx, targetLookupErr))
		}
		return nil, nil, errors.Join(targetLookupErr, releaseSources(), copies.Cleanup())
	}
	if sourceLookupErr != nil {
		return nil, nil, errors.Join(sourceLookupErr, releaseSources(), copies.Cleanup())
	}

	state := &driveUploadState{token: targetToken, folder: targetFolder, tokenFromCache: targetTokenFromCache, folderFromCache: targetFolderFromCache}
	drive := s.client.transport.(DriveTransport)

	type copyResult struct {
		index    int
		file     FileRef
		token    string
		err      error
		targetOp bool
	}
	copyCtx, cancelCopies := context.WithCancel(ctx)
	results := make([]copyResult, len(jobs))
	resultCh := make(chan copyResult, len(jobs))
	sem := make(chan struct{}, min(len(jobs), inlineMediaUploadConcurrency))

	openSource := func(opCtx context.Context, st *sourceState, fileID string) (MediaStream, error) {
		st.tokenMu.Lock()
		tok := st.token
		fromCache := st.tokenFromCache
		st.tokenMu.Unlock()
		if fresh := s.client.cachedDriveTokenFor(st.account.ID, st.account, st.authGen); fresh != "" {
			tok = fresh
		}
		srcCtx := ContextWithAccountLease(opCtx, st.lease)
		media, err := drive.DownloadDrive(srcCtx, st.account.ID, tok, fileID)
		if err != nil && fromCache {
			var rpcErr *RPCError
			if errors.As(err, &rpcErr) && rpcErr.Method == "DriveDownload" && rpcErr.StatusCode == http.StatusUnauthorized {
				s.client.invalidateDriveToken(st.account.ID, tok)
				refreshed, refreshErr := s.client.fetchDriveTokenFor(srcCtx, st.account.ID, st.account, st.authGen)
				if refreshErr != nil {
					err = refreshErr
				} else if refreshed != "" {
					st.tokenMu.Lock()
					st.token = refreshed
					st.tokenMu.Unlock()
					media, err = drive.DownloadDrive(srcCtx, st.account.ID, refreshed, fileID)
				}
			}
		}
		if err != nil {
			if driveFileNotFound(err, "DriveDownload") {
				unbindErr := s.pool.unbindResourceContext(ctx, fileID)
				if errors.Is(unbindErr, ErrResourceNotFound) {
					unbindErr = nil
				}
				return MediaStream{}, errors.Join(&fileReferenceNotFoundError{fileID: fileID}, unbindErr)
			}
			if DefinitiveAuthenticationFailure(err) {
				s.client.InvalidateDriveCache(st.account.ID)
				st.tokenMu.Lock()
				already := st.authFailed
				st.authFailed = true
				st.tokenMu.Unlock()
				if !already {
					err = errors.Join(err, st.lease.ConfirmAuthenticationFailure(ctx, err))
				}
			}
			return MediaStream{}, err
		}
		st.tokenMu.Lock()
		st.succeeded = true
		st.tokenMu.Unlock()
		return media, nil
	}

	for index, job := range jobs {
		go func(index int, job copyJob) {
			select {
			case sem <- struct{}{}:
			case <-copyCtx.Done():
				resultCh <- copyResult{index: index, err: copyCtx.Err()}
				return
			}
			defer func() { <-sem }()
			st := sources[job.owner]
			media, err := openSource(copyCtx, st, job.fileID)
			if err != nil {
				resultCh <- copyResult{index: index, err: err}
				return
			}
			targetOpCtx := ContextWithAccountLease(copyCtx, target)
			useToken, useFolder := state.resolve(s.client, targetID, targetAccount, targetAuthGen)
			req := UploadRequest{
				AccountID: targetID,
				Name:      job.metadata.Name,
				MIME:      job.metadata.MIME,
				Size:      job.metadata.Size,
				Reader:    media.Body,
				Folder:    useFolder,
			}
			copied, uploadErr := drive.UploadDrive(targetOpCtx, targetID, useToken, req)
			closeErr := media.Body.Close()
			usedToken := useToken
			if uploadErr != nil {
				retryToken, retryFolder, retry, refreshErr := s.client.refreshForRetry(targetOpCtx, targetID, targetAccount, targetAuthGen, state, uploadErr, useToken, useFolder)
				switch {
				case refreshErr != nil:
					uploadErr = refreshErr
				case retry:
					retryMedia, retryErr := openSource(copyCtx, st, job.fileID)
					if retryErr != nil {
						resultCh <- copyResult{index: index, err: retryErr}
						return
					}
					req.Reader, req.Folder, usedToken = retryMedia.Body, retryFolder, retryToken
					copied, uploadErr = drive.UploadDrive(targetOpCtx, targetID, retryToken, req)
					closeErr = retryMedia.Body.Close()
				}
			}
			resultCh <- copyResult{index: index, file: copied, token: usedToken, err: errors.Join(uploadErr, closeErr), targetOp: true}
		}(index, job)
	}
	cause := -1
	for range jobs {
		res := <-resultCh
		results[res.index] = res
		if res.err != nil {
			if cause < 0 {
				cause = res.index
			}
			cancelCopies()
		}
	}
	cancelCopies()

	var sourceStateErr error
	for _, owner := range sourceOwners {
		st := sources[owner]
		if st.succeeded && !st.authFailed {
			sourceStateErr = errors.Join(
				sourceStateErr,
				st.lease.MarkAuthenticationValid(),
				s.pool.ClearCooldownIfGeneration(owner, "", st.lease.ModelAccessGeneration(), st.lease.CheckedAt()),
			)
		}
	}
	sourceStateErr = errors.Join(sourceStateErr, releaseSources())

	var firstErr error
	var targetAuthErr error
	for index, res := range results {
		copyIdx := -1
		if res.file.ID != "" {
			copyIdx = len(copies.copies)
			copies.copies = append(copies.copies, temporaryDriveCopy{id: res.file.ID, token: res.token})
		}
		if res.err != nil {
			if firstErr == nil {
				firstErr = res.err
			}
			if res.targetOp && targetAuthErr == nil && DefinitiveAuthenticationFailure(res.err) {
				targetAuthErr = res.err
			}
			continue
		}
		if firstErr != nil {
			continue
		}
		job := jobs[index]
		createdAt := time.Now().UTC()
		if bindErr := target.BindFileResource(targetCtx, res.file, FileMetadata{
			Size: job.metadata.Size, Purpose: job.metadata.Purpose, CreatedAt: createdAt, ExpiresAt: createdAt.Add(temporaryFileRetention),
		}); bindErr != nil {
			firstErr = bindErr
			if targetAuthErr == nil && DefinitiveAuthenticationFailure(bindErr) {
				targetAuthErr = bindErr
			}
			continue
		}
		if copyIdx >= 0 {
			copies.copies[copyIdx].bound = true
		}
		for _, pos := range job.parts {
			part := &rewritten[pos.content].Parts[pos.part]
			relocatedFile := FileRef{ID: res.file.ID, Name: part.File.Name, MIME: part.File.MIME}
			if strings.TrimSpace(relocatedFile.Name) == "" {
				relocatedFile.Name = job.metadata.Name
			}
			if strings.TrimSpace(relocatedFile.MIME) == "" {
				relocatedFile.MIME = job.metadata.MIME
			}
			part.File = &relocatedFile
		}
	}
	if cause >= 0 {
		firstErr = results[cause].err
	}
	if firstErr != nil {
		if targetAuthErr != nil {
			s.client.InvalidateDriveCache(targetID)
			if firstErr != targetAuthErr {
				firstErr = errors.Join(firstErr, targetAuthErr)
			}
			firstErr = errors.Join(firstErr, target.ConfirmAuthenticationFailure(targetCtx, targetAuthErr))
		}
		return nil, nil, errors.Join(firstErr, sourceStateErr, copies.Cleanup())
	}
	if stateErr := errors.Join(
		sourceStateErr,
		target.MarkAuthenticationValid(),
		s.pool.ClearCooldownIfGeneration(targetID, "", target.ModelAccessGeneration(), target.CheckedAt()),
	); stateErr != nil {
		return nil, nil, errors.Join(stateErr, copies.Cleanup())
	}
	return rewritten, copies, nil
}

// inlineMediaIdle 是内联附件的 Drive 文件闲置后被删除的时长
const inlineMediaIdle = time.Hour

// inlineAsyncDriveImageMaxBytes 是 Drive 可用且未命中缓存时，单张图片首轮内联并后台上传 Drive 的原始字节上限
const inlineAsyncDriveImageMaxBytes int64 = 6 << 20

// inlineAsyncDriveOtherMaxBytes 是 Drive 可用且未命中缓存时，单个非图片附件首轮内联并后台上传 Drive 的原始字节上限
const inlineAsyncDriveOtherMaxBytes int64 = 4 << 20

// inlineAsyncDriveTotalMaxBytes 是单次请求未命中缓存附件走首轮内联并后台上传 Drive 的总原始字节上限
const inlineAsyncDriveTotalMaxBytes int64 = 6 << 20

// inlineAsyncUploadTimeout 是首轮内联后后台异步上传 Drive 的单次超时上限
const inlineAsyncUploadTimeout = 2 * time.Minute

// inlineMediaPreferDriveBytes 是选号时组内先选已授权 Drive 账户的原始媒体总量门槛
const inlineMediaPreferDriveBytes int64 = 8 << 20

// maxInlineMediaFallbackBytes 是 Drive 不可用的账户内联发送附件的原始媒体上限（测到能成功的最大值，非上游硬上限）
const maxInlineMediaFallbackBytes int64 = 200 << 20

// ErrNoDriveAccount 表示请求的附件只能经 Google Drive 发送，而可选的账户都没有可用的 Drive
var ErrNoDriveAccount = fmt.Errorf("%w：没有可用 Google Drive 的账户", ErrNoEligibleAccount)

// InlineMediaDriveRequiredError 表示附件无法内联发送（超过上限或上游不接受该类型内联）
// 且当前账户无法使用 Google Drive（无授权或空间已满）
type InlineMediaDriveRequiredError struct {
	SizeBytes     int64
	InlineLimit   int64
	QuotaExceeded bool
	// DriveOnlyMIME 是所选模型只能从 Drive 读取的附件类型，为空表示原因是大小超过上限
	DriveOnlyMIME string
}

func (e *InlineMediaDriveRequiredError) Error() string {
	reason := "account lacks Google Drive authorization"
	if e.QuotaExceeded {
		reason = "account Google Drive storage quota is full"
	}
	if e.DriveOnlyMIME != "" {
		return fmt.Sprintf("this model can only read %s attachments from Google Drive, and %s", e.DriveOnlyMIME, reason)
	}
	if e.SizeBytes > 0 {
		return fmt.Sprintf("attachment size %s exceeds inline limit %s and %s", formatInlineBytes(e.SizeBytes), formatInlineBytes(e.InlineLimit), reason)
	}
	return fmt.Sprintf("attachment exceeds inline limit %s and %s", formatInlineBytes(e.InlineLimit), reason)
}

func (e *InlineMediaDriveRequiredError) HTTPStatus() int {
	if e.DriveOnlyMIME != "" {
		return http.StatusBadRequest
	}
	return http.StatusRequestEntityTooLarge
}

func (e *InlineMediaDriveRequiredError) ErrorCode() string {
	if e.DriveOnlyMIME != "" {
		return "invalid_request"
	}
	return "file_too_large"
}

func formatInlineBytes(n int64) string {
	if n >= 1<<20 {
		if n%(1<<20) == 0 {
			return fmt.Sprintf("%d MiB", n>>20)
		}
		return fmt.Sprintf("%.2f MiB", float64(n)/(1<<20))
	}
	if n >= 1<<10 && n%(1<<10) == 0 {
		return fmt.Sprintf("%d KiB", n>>10)
	}
	return fmt.Sprintf("%d bytes", n)
}

// AsyncUploadGate 协调首轮内联的后台 Drive 上传时机：主请求收到首事件后再启动，避免与首轮 GenerateContent 争抢上行带宽
type AsyncUploadGate struct {
	done    chan struct{}
	once    sync.Once
	aborted atomic.Bool
}

// NewAsyncUploadGate 返回初始阻塞的后台上传门控
func NewAsyncUploadGate() *AsyncUploadGate {
	return &AsyncUploadGate{done: make(chan struct{})}
}

// Release 放行等待中的后台上传
func (g *AsyncUploadGate) Release() {
	g.once.Do(func() { close(g.done) })
}

// Abort 在尚未 Release 时取消等待中的后台上传，避免失败或放弃的尝试白传 Drive
func (g *AsyncUploadGate) Abort() {
	g.once.Do(func() {
		g.aborted.Store(true)
		close(g.done)
	})
}

func (g *AsyncUploadGate) wait() bool {
	if g == nil {
		return true
	}
	<-g.done
	return !g.aborted.Load()
}

type asyncUploadGateKey struct{}

// ContextWithAsyncUploadGate 把后台上传门控挂到请求上下文，供首轮内联的后台 Drive 上传等待主请求发出并收到首事件
func ContextWithAsyncUploadGate(ctx context.Context, gate *AsyncUploadGate) context.Context {
	return context.WithValue(ctx, asyncUploadGateKey{}, gate)
}

func asyncUploadGateFrom(ctx context.Context) *AsyncUploadGate {
	gate, _ := ctx.Value(asyncUploadGateKey{}).(*AsyncUploadGate)
	return gate
}

// driveQuotaFullTTL 是 Drive 存储空间已满的账户不再尝试上传的时长
const driveQuotaFullTTL = 15 * time.Minute

type driveFullEntry struct {
	account *Account
	until   time.Time
}

// markDriveFull 记下账户 Drive 存储空间已满，driveQuotaFullTTL 内该账户的附件直接内联
func (p *AccountPool) markDriveFull(account *Account) {
	if account == nil {
		return
	}
	p.mu.Lock()
	if p.driveFull == nil {
		p.driveFull = make(map[string]driveFullEntry)
	}
	p.driveFull[account.ID] = driveFullEntry{account: account, until: time.Now().Add(driveQuotaFullTTL)}
	p.mu.Unlock()
}

// DriveFull 表示有账户因 Drive 存储空间已满而不能上传附件
func (p *AccountPool) DriveFull() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	for _, entry := range p.driveFull {
		if now.Before(entry.until) {
			return true
		}
	}
	return false
}

// recordDriveUpload 记下账户实测上传 Drive 成功：授权状态记为已授权，并清除空间已满的记录
func (p *AccountPool) recordDriveUpload(account *Account) {
	if account == nil {
		return
	}
	p.mu.Lock()
	if entry, ok := p.driveFull[account.ID]; ok && entry.account == account {
		delete(p.driveFull, account.ID)
	}
	p.mu.Unlock()
	p.recordDriveAccess(account, DriveGranted)
}

// recordDriveAccess 记下账户的 Drive 授权状态并写入 runtime-state.json，状态不变时不落盘
func (p *AccountPool) recordDriveAccess(account *Account, access DriveAccess) {
	if account == nil || access == "" {
		return
	}
	p.mu.Lock()
	same := p.byID[account.ID] != account || account.runtime.Drive == access
	p.mu.Unlock()
	if same {
		return
	}
	if _, err := p.updateRuntime(account.ID, func(_ *Account, runtimeState *accountRuntimeState) (bool, func(*Account), error) {
		changed := runtimeState.Drive != access
		runtimeState.Drive = access
		return changed, nil, nil
	}); err != nil {
		slog.Warn("账户 Drive 授权状态保存失败", "account", account.ID, "error", err)
	}
}

// ObservePageDriveAccess 在后台等账户页面载入时的 GenerateAccessToken 返回，把得知的 Drive 授权状态记入账户运行态
func (p *AccountPool) ObservePageDriveAccess(accountID string, worker *NativeWorker) {
	p.mu.Lock()
	account := p.byID[accountID]
	p.mu.Unlock()
	if account == nil || worker == nil {
		return
	}
	go func() {
		p.recordDriveAccess(account, worker.pageDriveAccess())
	}()
}

// pageDriveAccess 等当前页面载入时的 GenerateAccessToken 返回，返回它表明的 Drive 授权状态，请求失败时为空串
func (worker *NativeWorker) pageDriveAccess() DriveAccess {
	if page, ok := worker.current().(*goWAARuntime); ok && page.tokenReady != nil {
		<-page.tokenReady
	}
	return accountPageDrive(worker.accountID)
}

// driveRank 是 PreferDrive 选号时账户的先后：已授权 Drive、状态未知、Drive 不可用
const (
	driveRankGranted = iota
	driveRankUnknown
	driveRankUnavailable
)

func (p *AccountPool) driveRankLocked(account *Account, now time.Time) int {
	if unavailable, _ := p.driveUnavailableLocked(account.ID, account, now); unavailable {
		return driveRankUnavailable
	}
	if account.runtime.Drive == DriveGranted || accountPageDrive(account.ID) == DriveGranted {
		return driveRankGranted
	}
	return driveRankUnknown
}

// driveUnavailableLocked 判断账户此刻不能经 Drive 发送附件，第二个返回值表示原因是存储空间已满
// 依据依次为空间已满的记录、常驻页面载入时的令牌结果与 runtime-state.json 中的授权状态
func (p *AccountPool) driveUnavailableLocked(accountID string, account *Account, now time.Time) (bool, bool) {
	if entry, ok := p.driveFull[accountID]; ok {
		if (account == nil || entry.account == account) && now.Before(entry.until) {
			return true, true
		}
		delete(p.driveFull, accountID)
	}
	switch accountPageDrive(accountID) {
	case DriveDenied:
		return true, false
	case DriveGranted:
		return false, false
	}
	if account == nil {
		account = p.byID[accountID]
	}
	return account != nil && account.runtime.Drive == DriveDenied, false
}

func (p *AccountPool) driveUnavailableState(accountID string, account *Account, now time.Time) (bool, bool) {
	p.mu.Lock()
	unavailable, quota := p.driveUnavailableLocked(accountID, account, now)
	p.mu.Unlock()
	return unavailable, quota
}

// inlineMediaTotal 返回请求中经 Drive 或内联发送的附件原始字节总数，keepImages 为真时不计 Interactions 可内联的图片
// driveOnly 是 keepImages 为真时首个只能经 Drive 引用的附件的 MIME
func inlineMediaTotal(contents []Content, keepImages bool) (total int64, driveOnly string) {
	for i := range contents {
		for j := range contents[i].Parts {
			blob := contents[i].Parts[j].InlineData
			if blob == nil || keepImages && interactionInline(contents[i].Role, blob.MIME) {
				continue
			}
			total += int64(blob.Size())
			if _, _, _, ok := interactionMediaType(blob.MIME); keepImages && !ok {
				driveOnly = cmp.Or(driveOnly, blob.MIME)
			}
		}
	}
	return total, driveOnly
}

// RequestPrefersDrive 判断请求的附件总量超过 inlineMediaPreferDriveBytes，选号时组内先选已授权 Drive 的账户
func RequestPrefersDrive(contents []Content, keepImages bool) bool {
	total, _ := inlineMediaTotal(contents, keepImages)
	return total > inlineMediaPreferDriveBytes
}

// RequestDriveRequirement 返回请求的附件只能经 Drive 发送时的报错：附件总量超过内联上限，或 keepImages 为真时含上游不接受内联的类型；可以内联时返回 nil
func RequestDriveRequirement(contents []Content, keepImages bool) *InlineMediaDriveRequiredError {
	return driveRequirement(inlineMediaTotal(contents, keepImages))
}

// driveRequirement 返回 total 字节附件在 Drive 不可用的账户上不能内联时的报错，driveOnly 是只能经 Drive 引用的附件的 MIME；可以内联时返回 nil
func driveRequirement(total int64, driveOnly string) *InlineMediaDriveRequiredError {
	if driveOnly == "" && total <= maxInlineMediaFallbackBytes {
		return nil
	}
	return &InlineMediaDriveRequiredError{SizeBytes: total, InlineLimit: maxInlineMediaFallbackBytes, DriveOnlyMIME: driveOnly}
}

// RequestNeedsSyncDriveUpload 判断请求携带的内联附件在新账户上是否需要同步上传到 Drive
// 可走首轮内联加后台上传的小附件（单图 ≤6 MiB、非图片 ≤4 MiB、整批 ≤6 MiB 且非 keepImages 非图片）换号无同步上传等待，返回 false
func RequestNeedsSyncDriveUpload(contents []Content, keepImages bool) bool {
	var seen map[inlineMediaKey]struct{}
	var total int64
	for i := range contents {
		for j := range contents[i].Parts {
			part := contents[i].Parts[j]
			blob := part.InlineData
			if blob == nil || keepImages && interactionInline(contents[i].Role, blob.MIME) {
				continue
			}
			if keepImages {
				return true
			}
			if seen == nil {
				seen = make(map[inlineMediaKey]struct{})
			}
			key := inlineMediaKeyOf(part)
			if _, ok := seen[key]; ok {
				continue
			}
			seen[key] = struct{}{}
			size := int64(blob.Size())
			limit := inlineAsyncDriveOtherMaxBytes
			if strings.HasPrefix(strings.ToLower(blob.MIME), "image/") {
				limit = inlineAsyncDriveImageMaxBytes
			}
			if size > limit {
				return true
			}
			total += size
			if total > inlineAsyncDriveTotalMaxBytes {
				return true
			}
		}
	}
	return false
}

// accountPageDrive 非阻塞读取账户常驻页面载入时 GenerateAccessToken 表明的 Drive 授权状态，没有页面或未返回时为空串
func accountPageDrive(accountID string) DriveAccess {
	worker := pageWorker(accountID)
	if worker == nil {
		return ""
	}
	switch page := worker.current().(type) {
	case *goWAARuntime:
		return page.driveAccessFast()
	case camoufoxRuntime:
		token, _, denied := page.Worker.DriveAccessToken()
		switch {
		case token != "":
			return DriveGranted
		case denied:
			return DriveDenied
		}
	}
	return ""
}

// readBoundedInlineMedia 按上限读取待回退内联发送的媒体数据，超限时立即停读并返回 tooLarge=true
func readBoundedInlineMedia(reader io.ReadSeeker, knownSize int64, limit int64) ([]byte, bool, error) {
	if knownSize > limit {
		return nil, true, nil
	}
	if _, err := reader.Seek(0, io.SeekStart); err != nil {
		return nil, false, err
	}
	var buf bytes.Buffer
	if knownSize > 0 {
		buf.Grow(int(knownSize) + 1)
	}
	if _, err := buf.ReadFrom(io.LimitReader(reader, limit+1)); err != nil {
		return nil, false, err
	}
	if int64(buf.Len()) > limit {
		return nil, true, nil
	}
	return buf.Bytes(), false, nil
}

// inlineMediaKey 以 MIME、内容的 SHA-256 摘要与请求给出的文件名标识一个内联附件
type inlineMediaKey struct {
	mime   string
	sha256 string
	name   string
}

func inlineMediaKeyOf(part Part) inlineMediaKey {
	digest := part.InlineData.SHA256()
	return inlineMediaKey{mime: part.InlineData.MIME, sha256: base64.StdEncoding.EncodeToString(digest[:]), name: part.DisplayName}
}

// InlineMediaAccounts 按命中未过期内联附件的总字节数降序（次按附件数降序）返回候选账户列表；allowed 非空时只考虑其中的账户
func (p *AccountPool) InlineMediaAccounts(contents []Content, allowed []string) []string {
	keys := make(map[inlineMediaKey]int64)
	for _, content := range contents {
		for _, part := range content.Parts {
			if part.InlineData != nil {
				key := inlineMediaKeyOf(part)
				if _, seen := keys[key]; !seen {
					keys[key] = int64(part.InlineData.Size())
				}
			}
		}
	}
	if len(keys) == 0 {
		return nil
	}
	var allowedSet map[string]struct{}
	if len(allowed) > 0 {
		allowedSet = make(map[string]struct{}, len(allowed))
		for _, accountID := range allowed {
			allowedSet[accountID] = struct{}{}
		}
	}
	type candidate struct {
		id    string
		bytes int64
		hits  int
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now().UTC()
	matched := make([]candidate, 0, len(p.accounts))
	for _, account := range p.accounts {
		if !account.Config.Enabled || account.State != AccountReady {
			continue
		}
		if allowedSet != nil {
			if _, ok := allowedSet[account.ID]; !ok {
				continue
			}
		}
		var hitBytes int64
		hits := 0
		var seen map[inlineMediaKey]struct{}
		for _, binding := range account.runtime.Resources {
			if binding.Kind != "inline-media" || !binding.expiresAt().After(now) {
				continue
			}
			key := inlineMediaKey{mime: binding.MIME, sha256: binding.SHA256, name: binding.DisplayName}
			size, want := keys[key]
			if !want {
				continue
			}
			if seen == nil {
				seen = make(map[inlineMediaKey]struct{}, len(keys))
			}
			if _, dup := seen[key]; dup {
				continue
			}
			seen[key] = struct{}{}
			hitBytes += size
			hits++
		}
		if hits > 0 {
			matched = append(matched, candidate{id: account.ID, bytes: hitBytes, hits: hits})
		}
	}
	if len(matched) == 0 {
		return nil
	}
	sort.SliceStable(matched, func(left, right int) bool {
		if matched[left].bytes != matched[right].bytes {
			return matched[left].bytes > matched[right].bytes
		}
		return matched[left].hits > matched[right].hits
	})
	result := make([]string, len(matched))
	for index, item := range matched {
		result[index] = item.id
	}
	return result
}

// claimInlineMedia 在当前账户已上传且未到期、ctx 没有排除的内联附件中查找 keys 并刷新命中项的使用时间，返回命中的文件与已到期待删除的附件
func (l *AccountLease) claimInlineMedia(ctx context.Context, keys []inlineMediaKey, busy func(string) bool) (map[inlineMediaKey]FileRef, []string, error) {
	l.operation.Lock()
	defer l.operation.Unlock()
	if l.released {
		return nil, nil, fmt.Errorf("账户租约已释放")
	}
	l.account.storageMu.Lock()
	defer l.account.storageMu.Unlock()
	wanted := make(map[inlineMediaKey]bool, len(keys))
	for _, key := range keys {
		wanted[key] = true
	}
	skipped := skippedInlineMedia(ctx)
	var found map[inlineMediaKey]FileRef
	var expired []string
	_, err := l.pool.updateRuntimeContext(ctx, l.account.ID, func(_ *Account, runtimeState *accountRuntimeState) (bool, func(*Account), error) {
		found, expired = make(map[inlineMediaKey]FileRef, len(keys)), nil
		now := time.Now().UTC()
		for id, binding := range runtimeState.Resources {
			if binding.Kind != "inline-media" {
				continue
			}
			key := inlineMediaKey{mime: binding.MIME, sha256: binding.SHA256, name: binding.DisplayName}
			if !binding.expiresAt().After(now) {
				if !busy(id) {
					expired = append(expired, id)
				}
			} else if _, claimed := found[key]; wanted[key] && !claimed && !slices.Contains(skipped, id) {
				found[key] = FileRef{ID: id, Name: binding.Name, MIME: binding.MIME}
				binding.UsedAt = now
				runtimeState.Resources[id] = binding
			}
		}
		return len(found) > 0, nil, nil
	})
	if err != nil {
		return nil, nil, err
	}
	return found, expired, nil
}

// claimExpiredResources 解除当前账户已到期的非 Drive 资源的绑定，返回已到期待删除的 Drive 文件，进行中的请求引用的内联附件除外
func (l *AccountLease) claimExpiredResources(ctx context.Context, busy func(string) bool) ([]string, error) {
	l.operation.Lock()
	defer l.operation.Unlock()
	if l.released {
		return nil, fmt.Errorf("账户租约已释放")
	}
	l.account.storageMu.Lock()
	defer l.account.storageMu.Unlock()
	var expired []string
	_, err := l.pool.updateRuntimeContext(ctx, l.account.ID, func(_ *Account, runtimeState *accountRuntimeState) (bool, func(*Account), error) {
		expired = nil
		changed := false
		now := time.Now().UTC()
		for id, binding := range runtimeState.Resources {
			at := binding.expiresAt()
			if at.IsZero() || at.After(now) || binding.Kind == "inline-media" && busy(id) {
				continue
			}
			if binding.driveFile() {
				expired = append(expired, id)
			} else {
				delete(runtimeState.Resources, id)
				changed = true
			}
		}
		return changed, nil, nil
	})
	return expired, err
}

// ReclaimExpiredResources 删除各账户已到期的资源，没有空闲槽位的账户跳过本轮
func (s *PooledService) ReclaimExpiredResources(ctx context.Context) error {
	var reclaimErr error
	for _, accountID := range s.pool.resourceOwners() {
		reclaimErr = errors.Join(reclaimErr, s.reclaimExpiredResources(ctx, accountID))
	}
	return reclaimErr
}

// reclaimExpiredResources 解除账户中到期的非 Drive 资源的绑定，删除到期的 Drive 文件后解除其绑定，删除失败的文件保留绑定留待下一轮
func (s *PooledService) reclaimExpiredResources(ctx context.Context, accountID string) error {
	lease, _, _ := s.pool.TryAcquireFor(ctx, AccountSelection{AccountID: accountID})
	if lease == nil {
		return nil
	}
	leaseCtx := ContextWithAccountLease(ctx, lease)
	expired, err := lease.claimExpiredResources(leaseCtx, s.inlineMediaBusy)
	if err != nil || len(expired) == 0 {
		return errors.Join(err, lease.Release())
	}
	token, err := s.client.GenerateAccessToken(leaseCtx, accountID)
	if err != nil {
		return errors.Join(err, lease.Release())
	}
	copies := &TemporaryFileCopies{client: s.client, lease: lease}
	for _, id := range expired {
		copies.copies = append(copies.copies, temporaryDriveCopy{id: id, token: token, bound: true})
	}
	return errors.Join(copies.cleanup(leaseCtx), lease.Release())
}

type inlineMediaBinding struct {
	file FileRef
	key  inlineMediaKey
	size int64
}

// bindInlineMediaBatchAccount 在单次运行状态事务中把一批已上传内联附件批量记录到账户资源，已存在同账户绑定时幂等跳过，account 已不是池中当前实例时返回 ErrAccountNotFound
func (p *AccountPool) bindInlineMediaBatchAccount(ctx context.Context, account *Account, items []inlineMediaBinding) error {
	account.storageMu.Lock()
	defer account.storageMu.Unlock()
	accountID := account.ID
	_, err := p.updateRuntimeContext(ctx, accountID, func(current *Account, runtimeState *accountRuntimeState) (bool, func(*Account), error) {
		if current != account {
			return false, nil, fmt.Errorf("%w: %s", ErrAccountNotFound, accountID)
		}
		now := time.Now().UTC()
		changed := false
		for _, item := range items {
			if owner, exists := p.resources[item.file.ID]; exists && owner != accountID {
				return false, nil, fmt.Errorf("资源 %s 已绑定账户 %s", item.file.ID, owner)
			}
			if existing, exists := runtimeState.Resources[item.file.ID]; exists && existing.Kind == "inline-media" {
				continue
			}
			runtimeState.Resources[item.file.ID] = ResourceBinding{
				Kind: "inline-media", Name: item.file.Name, MIME: item.file.MIME, Size: item.size, SHA256: item.key.sha256, CreatedAt: now, UsedAt: now, DisplayName: item.key.name,
			}
			changed = true
		}
		return changed, nil, nil
	})
	return err
}

// inlineMediaUploadConcurrency 是单次请求并发上传 Drive 附件的上限，对齐官网多图现场峰值并发
const inlineMediaUploadConcurrency = 12

// driveUploadHTTPStatus 返回 DriveUpload 错误的 HTTP 状态码，非 DriveUpload 错误时返回 0
func driveUploadHTTPStatus(err error) int {
	var rpcError *RPCError
	if errors.As(err, &rpcError) && rpcError.Method == "DriveUpload" {
		return rpcError.StatusCode
	}
	return 0
}

// useInlineMedia 记录进行中的请求引用了 ids，返回释放这些引用的函数
func (s *PooledService) useInlineMedia(ids []string) func() {
	s.inlineMediaMu.Lock()
	if s.inlineMediaUses == nil {
		s.inlineMediaUses = make(map[string]int)
	}
	for _, id := range ids {
		s.inlineMediaUses[id]++
	}
	s.inlineMediaMu.Unlock()
	return func() {
		s.inlineMediaMu.Lock()
		defer s.inlineMediaMu.Unlock()
		for _, id := range ids {
			if s.inlineMediaUses[id]--; s.inlineMediaUses[id] <= 0 {
				delete(s.inlineMediaUses, id)
			}
		}
	}
}

// inlineMediaBusy 表示本进程进行中的请求是否引用内联附件 id
func (s *PooledService) inlineMediaBusy(id string) bool {
	s.inlineMediaMu.Lock()
	defer s.inlineMediaMu.Unlock()
	return s.inlineMediaUses[id] > 0
}

type inlineMediaUploadJob struct {
	key  inlineMediaKey
	name string
	blob *Blob
}

// canAsyncInlineDriveUpload 判断一批未命中缓存的附件是否适合首轮内联发出并后台上传到 Drive
func canAsyncInlineDriveUpload(pending []inlineMediaUploadJob, pendingBytes int64) bool {
	if len(pending) == 0 || pendingBytes > inlineAsyncDriveTotalMaxBytes {
		return false
	}
	for _, job := range pending {
		limit := inlineAsyncDriveOtherMaxBytes
		if strings.HasPrefix(strings.ToLower(job.blob.MIME), "image/") {
			limit = inlineAsyncDriveImageMaxBytes
		}
		if int64(job.blob.Size()) > limit {
			return false
		}
	}
	return true
}

// lookupBoundInlineMedia 检查账户资源缓存中是否已存在未到期且不在 skipped 中的同内容内联附件绑定
func (p *AccountPool) lookupBoundInlineMedia(account *Account, key inlineMediaKey, skipped []string) (FileRef, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if current := p.byID[account.ID]; current != account {
		return FileRef{}, false
	}
	now := time.Now().UTC()
	for id, binding := range account.runtime.Resources {
		if binding.Kind != "inline-media" || !binding.expiresAt().After(now) || slices.Contains(skipped, id) {
			continue
		}
		if binding.MIME == key.mime && binding.SHA256 == key.sha256 && binding.DisplayName == key.name {
			return FileRef{ID: id, Name: binding.Name, MIME: binding.MIME}, true
		}
	}
	return FileRef{}, false
}

// uploadAndBindInlineMedia 并发上传 pending 到 targetAccount 的 Drive（同账户同内容在途去重）并批量写入绑定
// background 为真时在上传前按官网先后发出页面 CheckImage RPC；取消或绑定失败时回收已上传的孤儿文件
// 一个附件失败时取消其余上传，driveRequired 为真（pending 不能全部内联）且失败原因是空间已满时其余附件继续上传
func (s *PooledService) uploadAndBindInlineMedia(
	opCtx context.Context,
	targetID string,
	targetAccount *Account,
	targetAuthGen uint64,
	state *driveUploadState,
	pending []inlineMediaUploadJob,
	summary *uploadFailureSummary,
	background bool,
	driveRequired bool,
) (map[inlineMediaKey]FileRef, []string, int, error) {
	type uploadResult struct {
		index int
		file  FileRef
		err   error
	}
	drive := s.client.transport.(DriveTransport)
	uploadCtx, cancelUploads := context.WithCancel(opCtx)
	resultChannel := make(chan uploadResult, len(pending))
	sem := make(chan struct{}, min(len(pending), inlineMediaUploadConcurrency))
	for index, job := range pending {
		go func(index int, job inlineMediaUploadJob) {
			select {
			case sem <- struct{}{}:
			case <-uploadCtx.Done():
				resultChannel <- uploadResult{index: index, err: uploadCtx.Err()}
				return
			}
			defer func() { <-sem }()
			file, err := s.client.doInlineUpload(uploadCtx, targetID, targetAccount, job.key, func(flightCtx context.Context) (FileRef, error) {
				if existing, ok := s.pool.lookupBoundInlineMedia(targetAccount, job.key, skippedInlineMedia(opCtx)); ok {
					return existing, nil
				}
				if background {
					s.client.checkImage(flightCtx, targetID, job.blob)
				} else {
					cancelCheck := s.client.checkImageAsync(flightCtx, targetID, job.blob)
					defer cancelCheck()
				}
				useToken, useFolder := state.resolve(s.client, targetID, targetAccount, targetAuthGen)
				rawB64 := job.blob.RawBase64()
				req := UploadRequest{
					AccountID: targetID,
					Name:      job.name,
					MIME:      job.blob.MIME,
					Size:      int64(job.blob.Size()),
					Reader:    job.blob.NewReader(),
					RawBase64: rawB64,
					Folder:    useFolder,
				}
				uploaded, err := drive.UploadDrive(flightCtx, targetID, useToken, req)
				usedToken := useToken
				if err != nil {
					retryToken, retryFolder, retry, refreshErr := s.client.refreshForRetry(flightCtx, targetID, targetAccount, targetAuthGen, state, err, useToken, useFolder)
					if refreshErr != nil {
						return FileRef{}, refreshErr
					}
					if retry {
						req.Reader, req.Folder, usedToken = job.blob.NewReader(), retryFolder, retryToken
						uploaded, err = drive.UploadDrive(flightCtx, targetID, retryToken, req)
					}
				}
				if err != nil {
					return FileRef{}, err
				}
				cleanupOrphan := func() {
					if uploaded.ID == "" {
						return
					}
					cleanupCtx, cancel := context.WithTimeout(contextWithFlightAccount(context.WithoutCancel(flightCtx), targetAccount), driveCleanupTimeout)
					defer cancel()
					if delErr := s.client.deleteDriveFile(cleanupCtx, targetID, usedToken, uploaded.ID); delErr != nil && !driveFileNotFound(delErr, "DriveDelete") {
						slog.Warn("回收未绑定内联附件失败", "account", targetID, "file", uploaded.ID, "error", delErr)
					}
				}
				if flightCtx.Err() != nil {
					cleanupOrphan()
					return FileRef{}, flightCtx.Err()
				}
				return uploaded, nil
			})
			resultChannel <- uploadResult{index: index, file: file, err: err}
		}(index, job)
	}
	results := make([]uploadResult, len(pending))
	for range pending {
		result := <-resultChannel
		results[result.index] = result
		if result.err != nil && !(driveRequired && driveStorageQuotaExceeded(result.err)) {
			cancelUploads()
		}
	}
	cancelUploads()
	var failures GroupedErrors
	var canceledErr error
	callerCanceled := opCtx.Err() != nil
	bindings := make([]inlineMediaBinding, 0, len(pending))
	boundIndices := make([]int, 0, len(pending))
	for index, result := range results {
		if result.err != nil {
			summary.add(result.err, callerCanceled)
			if !callerCanceled && errors.Is(result.err, context.Canceled) {
				if canceledErr == nil {
					canceledErr = result.err
				}
				continue
			}
			failures.Add("", result.err)
			continue
		}
		job := pending[index]
		bindings = append(bindings, inlineMediaBinding{file: result.file, key: job.key, size: int64(job.blob.Size())})
		boundIndices = append(boundIndices, index)
	}
	uploadedFiles := make(map[inlineMediaKey]FileRef, len(boundIndices))
	boundIDs := make([]string, 0, len(boundIndices))
	uploadedCount := 0
	if len(bindings) > 0 {
		if bindErr := s.pool.bindInlineMediaBatchAccount(context.WithoutCancel(opCtx), targetAccount, bindings); bindErr != nil {
			orphanToken, _ := state.resolve(s.client, targetID, targetAccount, targetAuthGen)
			var orphanWG sync.WaitGroup
			orphanSem := make(chan struct{}, min(len(bindings), inlineMediaUploadConcurrency))
			for _, item := range bindings {
				if item.file.ID == "" {
					continue
				}
				orphanWG.Go(func() {
					orphanSem <- struct{}{}
					defer func() { <-orphanSem }()
					cleanupCtx, cancel := context.WithTimeout(contextWithFlightAccount(context.WithoutCancel(opCtx), targetAccount), driveCleanupTimeout)
					defer cancel()
					if delErr := s.client.deleteDriveFile(cleanupCtx, targetID, orphanToken, item.file.ID); delErr != nil && !driveFileNotFound(delErr, "DriveDelete") {
						slog.Warn("回收未绑定内联附件失败", "account", targetID, "file", item.file.ID, "error", delErr)
					}
				})
			}
			orphanWG.Wait()
			failures.Add("", bindErr)
			summary.add(bindErr, callerCanceled)
		} else {
			for _, index := range boundIndices {
				job := pending[index]
				file := results[index].file
				uploadedFiles[job.key] = file
				boundIDs = append(boundIDs, file.ID)
				uploadedCount++
			}
			s.pool.recordDriveUpload(targetAccount)
		}
	}
	if len(failures) == 0 && canceledErr != nil {
		failures.Add("", canceledErr)
	}
	return uploadedFiles, boundIDs, uploadedCount, failures.Join(nil)
}

// startBackgroundInlineMediaUpload 等待 gate 放行后，在不持有请求租约的后台协程中上传小附件并登记缓存
// 按官网顺序执行 GetAppFolder/GenerateAccessToken -> CheckImage -> Drive discovery/上传
// 缓存未命中时的前两步经页面 SendPageRPC 发出，整轮受 inlineAsyncUploadTimeout 约束
func (s *PooledService) startBackgroundInlineMediaUpload(
	gate *AsyncUploadGate,
	targetAccount *Account,
	targetAuthGen uint64,
	pageToken string,
	pageTokenAt time.Time,
	pending []inlineMediaUploadJob,
	skipped []string,
) {
	if _, ok := s.client.transport.(DriveTransport); !ok || len(pending) == 0 {
		return
	}
	jobs := slices.Clone(pending)
	targetID := targetAccount.ID
	s.asyncInlineUploads.Add(1)
	go func() {
		defer s.asyncInlineUploads.Done()
		if !gate.wait() || !s.pool.isCurrentAccount(targetAccount) {
			return
		}
		bgCtx, cancel := context.WithTimeout(contextWithFlightAccount(ContextWithoutInlineMedia(context.Background(), skipped), targetAccount), inlineAsyncUploadTimeout)
		defer cancel()
		token := pageToken
		if token != "" {
			s.client.storeDriveTokenFor(targetID, targetAccount, targetAuthGen, token, pageTokenAt)
		} else {
			token = s.client.cachedDriveTokenFor(targetID, targetAccount, targetAuthGen)
		}
		tokenFromCache := token != ""
		folder := s.client.cachedAppFolderFor(targetID, targetAccount, targetAuthGen)
		folderFromCache := folder != ""
		s.client.prewarmDriveUpload(bgCtx, targetID)
		var err, folderErr error
		if folder == "" || token == "" {
			lookupCtx, cancelLookup := context.WithCancel(bgCtx)
			var lookup sync.WaitGroup
			if folder == "" {
				lookup.Go(func() {
					folder, folderErr = s.client.fetchAppFolderFor(lookupCtx, targetID, targetAccount, targetAuthGen, nil)
					if folderErr != nil {
						cancelLookup()
					}
				})
			}
			if token == "" {
				token, err = s.client.fetchDriveTokenFor(lookupCtx, targetID, targetAccount, targetAuthGen)
				if err != nil {
					cancelLookup()
				}
			}
			lookup.Wait()
			cancelLookup()
			if err != nil || folderErr != nil {
				joined := errors.Join(err, folderErr)
				var lookupSummary uploadFailureSummary
				lookupSummary.add(err, bgCtx.Err() != nil)
				lookupSummary.add(folderErr, bgCtx.Err() != nil)
				if lookupSummary.allAuthMissing() {
					s.pool.recordDriveAccess(targetAccount, DriveDenied)
				} else if DefinitiveAuthenticationFailure(joined) {
					s.client.InvalidateDriveCache(targetID)
				}
				slog.Debug("内联附件处理失败", "account", targetID, "background", true, "error", joined)
				return
			}
		}
		state := &driveUploadState{token: token, folder: folder, tokenFromCache: tokenFromCache, folderFromCache: folderFromCache}
		var summary uploadFailureSummary
		_, _, _, uploadErr := s.uploadAndBindInlineMedia(bgCtx, targetID, targetAccount, targetAuthGen, state, jobs, &summary, true, false)
		if uploadErr != nil {
			if summary.allAuthMissing() {
				s.pool.recordDriveAccess(targetAccount, DriveDenied)
			} else if summary.allQuotaExceeded() {
				s.pool.markDriveFull(targetAccount)
			} else if summary.authErr != nil {
				s.client.InvalidateDriveCache(targetID)
			}
			slog.Debug("内联附件处理失败", "account", targetID, "background", true, "error", uploadErr)
		}
	}()
}

// UploadInlineMediaToLease 把内联附件改写为目标账户 Drive 文件的引用
// keepImages 为真时 CreateInteractionStream 可内联的图片保持内联
// 同一账户已上传过的相同内容直接引用；闲置超过 inlineMediaIdle 的旧文件在本次请求结束时删除
// 未命中缓存且满足小附件阈值时首轮保持内联发出并在后台上传登记缓存，后续轮次命中缓存引用 Drive
// Drive 存储空间已满或缺少授权时附件保持内联，超过上限或 keepImages 为真且含上游不接受内联的类型时返回 InlineMediaDriveRequiredError
func (s *PooledService) UploadInlineMediaToLease(
	ctx context.Context,
	target *AccountLease,
	contents []Content,
	temporary *TemporaryFileCopies,
	keepImages bool,
) ([]Content, *TemporaryFileCopies, error) {
	if target.Channel() == ChannelBuild || target.Channel() == ChannelAssistant {
		// Build 代理的 Gemini API 请求直接携带 inlineData，写代码助手在发送时把内联数据上传为附件引用
		return contents, temporary, nil
	}
	if temporary == nil {
		temporary = &TemporaryFileCopies{
			client: s.client, lease: target, sources: make(map[string]struct{}),
		}
	}
	rewritten := cloneContentsForFileCopies(contents)
	targetID := target.Account().ID
	targetCtx := ContextWithAccountLease(ctx, target)
	type partIndex struct {
		content int
		part    int
	}
	parts := make(map[inlineMediaKey][]partIndex)
	jobs := make([]inlineMediaUploadJob, 0)
	mediaIndex := 0
	for contentIndex := range rewritten {
		for index := range rewritten[contentIndex].Parts {
			part := &rewritten[contentIndex].Parts[index]
			if part.InlineData == nil || keepImages && interactionInline(rewritten[contentIndex].Role, part.InlineData.MIME) {
				continue
			}
			if part.InlineData.MIME == "" || part.InlineData.Empty() {
				return nil, nil, errors.Join(fmt.Errorf("%w: inline data 缺少 MIME 或数据", ErrInvalidArgument), temporary.Cleanup())
			}
			mediaIndex++
			key := inlineMediaKeyOf(*part)
			if _, seen := parts[key]; !seen {
				jobs = append(jobs, inlineMediaUploadJob{key: key, name: cmp.Or(key.name, fmt.Sprintf("inline-media-%d", mediaIndex)), blob: part.InlineData})
			}
			parts[key] = append(parts[key], partIndex{content: contentIndex, part: index})
		}
	}
	keys := make([]inlineMediaKey, len(jobs))
	for index, job := range jobs {
		keys[index] = job.key
	}
	files, expired, err := target.claimInlineMedia(targetCtx, keys, s.inlineMediaBusy)
	if err != nil {
		return nil, nil, errors.Join(err, temporary.Cleanup())
	}
	used := make([]string, 0, len(jobs))
	for _, file := range files {
		used = append(used, file.ID)
		temporary.reused = append(temporary.reused, file)
	}
	pending := slices.DeleteFunc(slices.Clone(jobs), func(job inlineMediaUploadJob) bool {
		_, claimed := files[job.key]
		return claimed
	})
	timing := inlineMediaTimingFrom(ctx)
	if timing != nil {
		timing.Reused = len(files)
	}
	replaceUploaded := func() {
		for key, indexes := range parts {
			file, uploaded := files[key]
			if !uploaded {
				continue
			}
			for _, index := range indexes {
				part := &rewritten[index.content].Parts[index.part]
				inlineFile := file
				if part.InlineData != nil {
					inlineFile.inlineSHA256 = part.InlineData.SHA256()
					inlineFile.inlineMIME = part.InlineData.MIME
				}
				part.InlineData = nil
				part.File = &inlineFile
			}
		}
	}
	if len(pending) == 0 {
		for _, id := range expired {
			temporary.copies = append(temporary.copies, temporaryDriveCopy{id: id, bound: true})
		}
		if worker := pageWorker(targetID); worker != nil {
			worker.ensurePage(targetCtx)
		}
		temporary.release = s.useInlineMedia(used)
		replaceUploaded()
		return rewritten, temporary, nil
	}
	// remaining 返回还没有 Drive 文件的附件的总字节数，以及它们不能内联时的报错
	remaining := func() (total int64, required *InlineMediaDriveRequiredError) {
		driveOnly := ""
		for _, job := range pending {
			if _, uploaded := files[job.key]; uploaded {
				continue
			}
			total += int64(job.blob.Size())
			if _, _, _, ok := interactionMediaType(job.blob.MIME); keepImages && !ok {
				driveOnly = cmp.Or(driveOnly, job.blob.MIME)
			}
		}
		return total, driveRequirement(total, driveOnly)
	}
	pendingBytes, driveRequired := remaining()
	allowInlineFallback := driveRequired == nil
	driveRequiredErr := func(quotaExceeded bool) error {
		driveRequired.QuotaExceeded = quotaExceeded
		return driveRequired
	}
	var token, folder string
	var tokenAt time.Time
	var folderErr error
	last := len(rewritten) - 1
	staged := slices.DeleteFunc(slices.Clone(pending), func(job inlineMediaUploadJob) bool {
		return rewritten[last].Role != RoleUser || !slices.ContainsFunc(parts[job.key], func(index partIndex) bool { return index.content == last })
	})
	runs, _ := s.client.protected.(PageRunsProtectedTransport)
	rerun := runs != nil && runs.RanBefore(targetID, contents)
	worker := pageWorker(targetID)
	var uploader pageUploader
	var pageRuntime *goWAARuntime
	deferredPage := false
	if worker != nil {
		if tab, ok := worker.tryUsePage(targetCtx); ok {
			page := worker.tabPage(tab)
			uploader, _ = page.(pageUploader)
			pageRuntime, _ = page.(*goWAARuntime)
		} else {
			deferredPage = true
		}
	}
	// imagesCounted 表示图片附件的内联 CountTokens 已在插入时发出
	imagesCounted := false
	// makeInlineFiles 返回还没有 Drive 文件、要内联统计的附件，images 为真时只取图片，imagesCounted 后不再含图片
	makeInlineFiles := func(images bool) []inlineFile {
		inline := make([]inlineFile, 0, len(staged))
		for _, job := range staged {
			image := strings.HasPrefix(strings.ToLower(job.blob.MIME), "image/")
			if _, uploaded := files[job.key]; uploaded || images && !image || !images && image && imagesCounted {
				continue
			}
			inline = append(inline, inlineFile{name: job.name, blob: job.blob})
		}
		return inline
	}
	countTokens := func(ctx context.Context, body []byte) ([]byte, error) {
		return s.client.readRPC(issuedByPage(ctx), "CountTokens", targetID, body)
	}
	countTokensParts := func(ctx context.Context, bodyParts [][]byte) ([]byte, error) {
		return s.client.readRPCParts(issuedByPage(ctx), "CountTokens", targetID, bodyParts)
	}
	// inlineOnPage 在附件内联时由页面发出 inlined 的伴随 CountTokens：已占用页面时立即发，账户页面全忙时在租约取得页面后发
	inlineOnPage := func() {
		switch {
		case pageRuntime != nil:
			pageRuntime.inlinedWith(targetCtx, rerun, makeInlineFiles(false), countTokens, countTokensParts)
		case uploader != nil:
			uploader.inlined(targetCtx, rerun, makeInlineFiles(false), countTokens)
		case deferredPage && len(staged) > 0:
			inline := makeInlineFiles(false)
			worker.deferOnPage(targetCtx, target, func(pageCtx context.Context, page workerRuntime) {
				if rt, ok := page.(*goWAARuntime); ok {
					rt.beforeUploadNonBlocking(pageCtx, rerun)
					rt.inlinedWith(pageCtx, rerun, inline, countTokens, countTokensParts)
				} else if up, ok := page.(pageUploader); ok {
					up.beforeUpload(pageCtx, rerun)
					up.inlined(pageCtx, rerun, inline, countTokens)
				}
			})
		}
	}
	switch {
	case uploader != nil && pageRuntime == nil:
		if len(staged) > 0 {
			token = uploader.beforeUpload(targetCtx, rerun)
		}
		if uploader.driveDenied(targetCtx) {
			if !allowInlineFallback {
				return nil, nil, errors.Join(driveRequiredErr(false), temporary.Cleanup())
			}
			temporary.release = s.useInlineMedia(used)
			replaceUploaded()
			inlineOnPage()
			return rewritten, temporary, nil
		}
	case pageRuntime != nil:
		if len(staged) > 0 {
			pageRuntime.beforeUploadNonBlocking(targetCtx, rerun)
		}
		access := pageRuntime.driveAccessFast()
		if access == "" {
			if current, ok := worker.current().(*goWAARuntime); ok {
				access = current.driveAccessFast()
			}
		}
		if access == DriveDenied {
			if !allowInlineFallback {
				return nil, nil, errors.Join(driveRequiredErr(false), temporary.Cleanup())
			}
			temporary.release = s.useInlineMedia(used)
			replaceUploaded()
			inlineOnPage()
			return rewritten, temporary, nil
		}
		token, tokenAt = pageRuntime.pageTokenEntry()
		if token == "" {
			if current, ok := worker.current().(*goWAARuntime); ok {
				token, tokenAt = current.pageTokenEntry()
			}
		}
	case deferredPage:
		if current, ok := worker.current().(*goWAARuntime); ok {
			if current.driveAccessFast() == DriveDenied {
				if !allowInlineFallback {
					return nil, nil, errors.Join(driveRequiredErr(false), temporary.Cleanup())
				}
				temporary.release = s.useInlineMedia(used)
				replaceUploaded()
				inlineOnPage()
				return rewritten, temporary, nil
			}
			token, tokenAt = current.pageTokenEntry()
		}
	}
	targetAccount := target.Account()
	targetAuthGen := target.AuthGeneration()
	if unavailable, quotaExceeded := s.pool.driveUnavailableState(targetID, targetAccount, time.Now()); unavailable {
		if !allowInlineFallback {
			return nil, nil, errors.Join(driveRequiredErr(quotaExceeded), temporary.Cleanup())
		}
		for _, id := range expired {
			temporary.copies = append(temporary.copies, temporaryDriveCopy{id: id, bound: true})
		}
		temporary.release = s.useInlineMedia(used)
		replaceUploaded()
		inlineOnPage()
		return rewritten, temporary, nil
	}
	if !keepImages && canAsyncInlineDriveUpload(pending, pendingBytes) {
		for _, id := range expired {
			temporary.copies = append(temporary.copies, temporaryDriveCopy{id: id, bound: true})
		}
		temporary.release = s.useInlineMedia(used)
		replaceUploaded()
		inlineOnPage()
		s.startBackgroundInlineMediaUpload(asyncUploadGateFrom(ctx), targetAccount, targetAuthGen, token, tokenAt, pending, skippedInlineMedia(ctx))
		return rewritten, temporary, nil
	}
	// stagedImages 是本轮先上传 Drive 的图片，立即取得与延后取得的页面都按它在主请求收到首事件后发出只含内联数据的 CountTokens，不与 Drive 上传和 GenerateContent 争抢上行
	stagedImages := makeInlineFiles(true)
	if pageRuntime != nil && len(stagedImages) > 0 {
		pageRuntime.inlinedAfter(targetCtx, rerun, stagedImages, countTokens, countTokensParts, asyncUploadGateFrom(ctx))
		imagesCounted = true
	}
	if token != "" {
		s.client.storeDriveTokenFor(targetID, targetAccount, targetAuthGen, token, tokenAt)
	} else {
		token = s.client.cachedDriveTokenFor(targetID, targetAccount, targetAuthGen)
	}
	tokenFromCache := token != ""
	folder = s.client.cachedAppFolderFor(targetID, targetAccount, targetAuthGen)
	folderFromCache := folder != ""
	s.client.prewarmDriveUpload(targetCtx, targetID)
	lookupStart := time.Now()
	startDiscovery := func() { s.client.startDriveDiscoveryAsync(targetCtx, targetAccount) }
	if folderFromCache {
		if pageRuntime != nil {
			pageRuntime.refreshAppFolderAsync(targetCtx, func(fresh string) {
				s.client.storeAppFolderFor(targetID, targetAccount, targetAuthGen, fresh)
			})
		}
		startDiscovery()
	}
	if folder == "" || token == "" {
		lookupCtx, cancelLookup := context.WithCancel(targetCtx)
		var lookup sync.WaitGroup
		if folder == "" {
			lookup.Go(func() {
				folder, folderErr = s.client.fetchAppFolderFor(lookupCtx, targetID, targetAccount, targetAuthGen, startDiscovery)
				if folderErr != nil {
					cancelLookup()
				}
			})
		}
		if token == "" {
			token, err = s.client.fetchDriveTokenFor(lookupCtx, targetID, targetAccount, targetAuthGen)
			if err != nil {
				cancelLookup()
			}
		}
		lookup.Wait()
		cancelLookup()
		if timing != nil {
			timing.TokenFolder = time.Since(lookupStart)
		}
		var lookupSummary uploadFailureSummary
		callerCanceled := targetCtx.Err() != nil
		lookupSummary.add(err, callerCanceled)
		lookupSummary.add(folderErr, callerCanceled)
		if lookupSummary.allAuthMissing() {
			s.pool.recordDriveAccess(targetAccount, DriveDenied)
			if allowInlineFallback {
				temporary.release = s.useInlineMedia(used)
				replaceUploaded()
				if token == "" {
					inlineOnPage()
				}
				return rewritten, temporary, nil
			}
			temporary.release = s.useInlineMedia(used)
			return nil, nil, errors.Join(driveRequiredErr(false), temporary.Cleanup())
		}
		isInternalCancel := func(cause error) bool {
			return errors.Is(cause, context.Canceled) && !callerCanceled
		}
		if err != nil && isInternalCancel(err) && folderErr != nil {
			err = nil
		}
		if folderErr != nil && isInternalCancel(folderErr) && err != nil {
			folderErr = nil
		}
		if err != nil {
			if folderErr != nil {
				err = errors.Join(err, folderErr)
			}
			temporary.release = s.useInlineMedia(used)
			if DefinitiveAuthenticationFailure(err) {
				s.client.InvalidateDriveCache(targetID)
				err = errors.Join(err, target.ConfirmAuthenticationFailure(targetCtx, err))
			}
			return nil, nil, errors.Join(err, temporary.Cleanup())
		}
	} else if timing != nil {
		timing.TokenFolder = time.Since(lookupStart)
	}
	uploadErr := folderErr
	var summary uploadFailureSummary
	summary.add(folderErr, targetCtx.Err() != nil)
	state := &driveUploadState{token: token, folder: folder, tokenFromCache: tokenFromCache, folderFromCache: folderFromCache}
	uploadStart := time.Now()
	uploadedCount := 0
	if len(pending) > 0 && folderErr == nil {
		var uploadedFiles map[inlineMediaKey]FileRef
		var boundIDs []string
		uploadedFiles, boundIDs, uploadedCount, uploadErr = s.uploadAndBindInlineMedia(targetCtx, targetID, targetAccount, targetAuthGen, state, pending, &summary, false, !allowInlineFallback)
		for key, file := range uploadedFiles {
			files[key] = file
		}
		used = append(used, boundIDs...)
		_, driveRequired = remaining()
		allowInlineFallback = driveRequired == nil
	}
	if timing != nil {
		timing.Upload = time.Since(uploadStart)
		timing.Uploaded = uploadedCount
	}
	finalToken, _ := state.resolve(s.client, targetID, targetAccount, targetAuthGen)
	for _, id := range expired {
		temporary.copies = append(temporary.copies, temporaryDriveCopy{id: id, token: finalToken, bound: true})
	}
	temporary.release = s.useInlineMedia(used)
	if summary.allAuthMissing() {
		s.pool.recordDriveAccess(targetAccount, DriveDenied)
		if allowInlineFallback {
			replaceUploaded()
			inlineOnPage()
			return rewritten, temporary, nil
		}
		return nil, nil, errors.Join(driveRequiredErr(false), temporary.Cleanup())
	}
	if summary.allQuotaExceeded() {
		s.pool.markDriveFull(targetAccount)
		if allowInlineFallback {
			replaceUploaded()
			inlineOnPage()
			return rewritten, temporary, nil
		}
		return nil, nil, errors.Join(driveRequiredErr(true), temporary.Cleanup())
	}
	if uploadErr != nil {
		if summary.authErr != nil {
			s.client.InvalidateDriveCache(targetID)
			uploadErr = errors.Join(uploadErr, target.ConfirmAuthenticationFailure(targetCtx, summary.authErr))
		}
		return nil, nil, errors.Join(uploadErr, temporary.Cleanup())
	}
	replaceUploaded()
	var stagedRefs []FileRef
	if len(staged) > 0 {
		stagedRefs = make([]FileRef, 0, len(staged))
		for _, job := range staged {
			if file, ok := files[job.key]; ok {
				stagedRefs = append(stagedRefs, file)
			}
		}
	}
	// driveCounted 返回上传后仍按 Drive 文件统计的附件；SpiderMonkey 页面的图片已在插入时按内联数据统计，只登记供回答占位曝光
	driveCounted := func(page any, refs []FileRef) []FileRef {
		rt, _ := page.(*goWAARuntime)
		counted := make([]FileRef, 0, len(refs))
		for _, file := range refs {
			if rt != nil && strings.HasPrefix(strings.ToLower(file.MIME), "image/") {
				rt.elements.recordImageFile(file.ID)
				continue
			}
			counted = append(counted, file)
		}
		return counted
	}
	if uploader != nil && len(staged) > 0 {
		if reader, ok := s.client.transport.(DriveFileReader); ok {
			uploader.uploaded(targetCtx, driveCounted(uploader, stagedRefs), pageDrive{
				count: countTokens,
				read: func(ctx context.Context, fileID string) {
					reader.ReadDriveFile(ctx, targetID, finalToken, fileID)
				},
			})
		}
	} else if deferredPage && (len(staged) > 0 || folderFromCache) {
		reader, hasReader := s.client.transport.(DriveFileReader)
		worker.deferOnPage(targetCtx, target, func(pageCtx context.Context, page workerRuntime) {
			if rt, ok := page.(*goWAARuntime); ok {
				if len(staged) > 0 {
					rt.beforeUploadNonBlocking(pageCtx, rerun)
				}
				if folderFromCache {
					rt.refreshAppFolderAsync(pageCtx, func(fresh string) {
						s.client.storeAppFolderFor(targetID, targetAccount, targetAuthGen, fresh)
					})
				}
				rt.inlinedAfter(pageCtx, rerun, stagedImages, countTokens, countTokensParts, asyncUploadGateFrom(ctx))
				if len(stagedRefs) > 0 && hasReader {
					rt.uploaded(pageCtx, driveCounted(rt, stagedRefs), pageDrive{
						count: countTokens,
						read: func(ctx context.Context, fileID string) {
							reader.ReadDriveFile(ctx, targetID, finalToken, fileID)
						},
					})
				}
			} else if up, ok := page.(pageUploader); ok {
				if len(staged) > 0 {
					up.beforeUpload(pageCtx, rerun)
				}
				if len(stagedRefs) > 0 && hasReader {
					up.uploaded(pageCtx, stagedRefs, pageDrive{
						count: countTokens,
						read: func(ctx context.Context, fileID string) {
							reader.ReadDriveFile(ctx, targetID, finalToken, fileID)
						},
					})
				}
			}
		})
	}
	if len(pending) > 0 {
		stateErr := errors.Join(
			target.MarkAuthenticationValid(),
			s.pool.ClearCooldownIfGeneration(targetID, "", target.ModelAccessGeneration(), target.CheckedAt()),
		)
		if stateErr != nil {
			return nil, nil, errors.Join(stateErr, temporary.Cleanup())
		}
	}
	return rewritten, temporary, nil
}

func cloneContentsForFileCopies(contents []Content) []Content {
	cloned := make([]Content, len(contents))
	for index, content := range contents {
		cloned[index] = content
		cloned[index].Parts = append([]Part(nil), content.Parts...)
	}
	return cloned
}

func (p *AccountPool) fileReferenceMetadata(ctx context.Context, fileID, targetID string) (string, FileMetadata, error) {
	bound, allowed := p.apiKeyScope(ctx)
	if err := p.refreshScopedResource(ctx, fileID, bound, allowed); err != nil {
		if errors.Is(err, ErrResourceNotFound) {
			return "", FileMetadata{}, &fileReferenceNotFoundError{fileID: fileID}
		}
		return "", FileMetadata{}, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	owner, exists := p.resources[fileID]
	if !exists || bound && !accountAllowed(allowed, owner) {
		return "", FileMetadata{}, &fileReferenceNotFoundError{fileID: fileID}
	}
	binding, exists := p.byID[owner].runtime.Resources[fileID]
	if exists && owner == targetID && binding.Kind == "video-file" {
		return owner, FileMetadata{}, nil
	}
	if !exists || binding.Kind != "drive-file" ||
		binding.Name == "" || binding.MIME == "" || binding.Size <= 0 || binding.Purpose == "" {
		return "", FileMetadata{}, &fileReferenceNotFoundError{fileID: fileID}
	}
	return owner, FileMetadata{
		ID: fileID, Name: binding.Name, MIME: binding.MIME, Purpose: binding.Purpose,
		Size: binding.Size, CreatedAt: binding.CreatedAt, ExpiresAt: binding.ExpiresAt,
	}, nil
}

// UploadDrive 通过账户固定出口上传 Drive 文件：Size < 0 走 resumable 分块，其余走 gapi multipart
// 上下文已带 flightAccount 时免取租约直发，否则经 resolveAccountLease 取得并发槽位
func (t *MakerSuiteHTTPTransport) UploadDrive(ctx context.Context, accountID string, token string, request UploadRequest) (_ FileRef, err error) {
	var account *Account
	if flightAccount, ok := flightAccountFromContext(ctx); ok && flightAccount.ID == accountID && t.pool.isCurrentAccount(flightAccount) {
		account = flightAccount
	} else {
		lease, owned, err := resolveAccountLease(ctx, t.pool, AccountSelection{AccountID: accountID})
		if err != nil {
			return FileRef{}, err
		}
		if owned {
			defer func() { err = errors.Join(err, lease.Release()) }()
		}
		account = lease.Account()
	}
	client, err := t.clientForAccount(account)
	if err != nil {
		return FileRef{}, err
	}
	if request.Size < 0 {
		return uploadDriveResumable(ctx, client, token, request)
	}
	headers, apiKey, err := t.gapiHeaders(ctx, account)
	if err != nil {
		return FileRef{}, err
	}
	discoverySent := t.startDriveDiscovery(ctx, account, client, headers, apiKey)
	headers.Set("Authorization", "Bearer "+token)
	uploadCtx := ctx
	if discoverySent != nil {
		if _, isBrowser := client.Transport.(*browserRoundTripper); isBrowser {
			uploadCtx = withBeforeActualRequest(ctx, func(waitCtx context.Context) {
				select {
				case <-discoverySent:
				case <-waitCtx.Done():
				}
			})
		} else {
			select {
			case <-discoverySent:
			case <-ctx.Done():
				return FileRef{}, ctx.Err()
			}
		}
	}
	return uploadDriveMultipart(uploadCtx, client, driveUploadURL+url.QueryEscape(apiKey), headers, request)
}

// clientDetails 按 JS encodeURIComponent 编码 gapi X-ClientDetails（appVersion、platform 与 User-Agent）
func clientDetails(appVersion, platform, userAgent string) string {
	return "appVersion=" + uriComponent(appVersion) + "&platform=" + uriComponent(platform) + "&userAgent=" + uriComponent(userAgent)
}

// cachedGapiFingerprint 返回账户指纹中的 appVersion 与 platform，按账户实例与指纹输入缓存
func (t *MakerSuiteHTTPTransport) cachedGapiFingerprint(account *Account) (gapiFingerprint, error) {
	key := account.StoragePath + "\x00" + account.Config.Locale + "\x00" + account.Config.Timezone
	t.gapiFpMu.Lock()
	if cached, ok := t.gapiFp[account.ID]; ok && cached.account == account && cached.key == key {
		t.gapiFpMu.Unlock()
		return cached.fp, nil
	}
	t.gapiFpMu.Unlock()
	fingerprint, err := camoufoxnative.AccountFingerprint(camoufoxnative.Options{StorageStatePath: account.StoragePath, Locale: account.Config.Locale, Timezone: account.Config.Timezone})
	if err != nil {
		return gapiFingerprint{}, err
	}
	appVersion, _ := fingerprint["navigator.appVersion"].(string)
	platform, _ := fingerprint["navigator.platform"].(string)
	entry := gapiFingerprint{appVersion: appVersion, platform: platform}
	t.gapiFpMu.Lock()
	if t.gapiFp == nil {
		t.gapiFp = make(map[string]cachedGapiFingerprint)
	}
	t.gapiFp[account.ID] = cachedGapiFingerprint{account: account, key: key, fp: entry}
	t.gapiFpMu.Unlock()
	return entry, nil
}

// gapiHeaders 构造官网 gapi 请求公共头并返回页面 API key，依据见 docs/protocol.md「6. 函数、Google 工具、Drive 与媒体」
// X-ClientDetails 取自账户固定指纹的 appVersion、platform 与 User-Agent
func (t *MakerSuiteHTTPTransport) gapiHeaders(ctx context.Context, account *Account) (http.Header, string, error) {
	public, err := t.headers.ProtocolHeaders(ctx, account.ID)
	if err != nil {
		return nil, "", fmt.Errorf("读取账户动态公共头: %w", err)
	}
	fp, err := t.cachedGapiFingerprint(account)
	if err != nil {
		return nil, "", fmt.Errorf("读取账户指纹: %w", err)
	}
	userAgent := public.Get("User-Agent")
	headers := http.Header{}
	headers.Set("User-Agent", userAgent)
	headers.Set("Accept", "*/*")
	if language := account.AcceptLanguage(); language != "" {
		headers.Set("Accept-Language", language)
	}
	headers.Set("Accept-Encoding", "gzip, deflate, br, zstd")
	headers.Set("Referer", aiStudioOrigin+"/")
	headers.Set("X-JavaScript-User-Agent", "google-api-javascript-client/1.1.0")
	headers.Set("X-Requested-With", "XMLHttpRequest")
	headers.Set("X-Goog-Encode-Response-If-Executable", "base64")
	headers.Set("X-ClientDetails", clientDetails(fp.appVersion, fp.platform, userAgent))
	headers.Set("Origin", aiStudioOrigin)
	headers.Set("Sec-Fetch-Dest", "empty")
	headers.Set("Sec-Fetch-Mode", "cors")
	return headers, public.Get("X-Goog-Api-Key"), nil
}

// uriComponent 按 JavaScript encodeURIComponent 编码
func uriComponent(value string) string {
	return strings.NewReplacer("+", "%20", "%21", "!", "%27", "'", "%28", "(", "%29", ")", "%2A", "*").Replace(url.QueryEscape(value))
}

// StartDriveDiscoveryAsync 在后台启动账户首次 Drive discovery，不等它发出
func (t *MakerSuiteHTTPTransport) StartDriveDiscoveryAsync(ctx context.Context, account *Account) {
	if account == nil || !t.pool.isCurrentAccount(account) {
		return
	}
	t.driveMu.Lock()
	if t.driveDiscovered[account.ID] == account || t.driveStarting[account.ID] != nil {
		t.driveMu.Unlock()
		return
	}
	t.driveMu.Unlock()
	go func() {
		bgCtx, cancel := context.WithTimeout(contextWithFlightAccount(context.WithoutCancel(ctx), account), driveLookupFlightTimeout)
		defer cancel()
		client, err := t.clientForAccount(account)
		if err != nil {
			return
		}
		headers, apiKey, err := t.gapiHeaders(bgCtx, account)
		if err != nil {
			return
		}
		t.startDriveDiscovery(bgCtx, account, client, headers, apiKey)
	}()
}

// startDriveDiscovery 在账户首次 gapi 上传前后台读取 Drive v3 discovery 文档，已读过时返回 nil
// 返回通道在 GET 请求头写出后关闭；同账户并发去重，不随调用方取消，超时上限为 driveLookupFlightTimeout
func (t *MakerSuiteHTTPTransport) startDriveDiscovery(ctx context.Context, account *Account, client *http.Client, gapi http.Header, apiKey string) <-chan struct{} {
	t.driveMu.Lock()
	if t.driveDiscovered[account.ID] == account {
		t.driveMu.Unlock()
		return nil
	}
	if starting, inflight := t.driveStarting[account.ID]; inflight {
		t.driveMu.Unlock()
		return starting
	}
	if t.driveStarting == nil {
		t.driveStarting = make(map[string]chan struct{})
	}
	starting := make(chan struct{})
	t.driveStarting[account.ID] = starting
	t.driveMu.Unlock()

	headers := gapi.Clone()
	go func() {
		discCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), driveLookupFlightTimeout)
		defer cancel()
		var once sync.Once
		signalSent := func() { once.Do(func() { close(starting) }) }
		defer func() {
			signalSent()
			t.driveMu.Lock()
			if t.driveStarting[account.ID] == starting {
				delete(t.driveStarting, account.ID)
			}
			t.driveMu.Unlock()
		}()
		if _, isBrowser := client.Transport.(*browserRoundTripper); isBrowser {
			discCtx = withRequestWroteHeaders(discCtx, signalSent)
		} else {
			discCtx = httptrace.WithClientTrace(discCtx, &httptrace.ClientTrace{WroteHeaders: signalSent})
		}
		request, err := t.prepareDriveDiscovery(discCtx, account, headers, apiKey)
		if err != nil {
			slog.Warn("准备 Drive discovery 请求失败", "account", account.ID, "error", err)
			return
		}
		if err := sendDriveDiscovery(client, request); err != nil {
			slog.Warn("后台读取 Drive discovery 失败", "account", account.ID, "error", err)
			return
		}
		t.driveMu.Lock()
		if t.driveDiscovered == nil {
			t.driveDiscovered = make(map[string]*Account)
		}
		if t.pool.isCurrentAccount(account) {
			t.driveDiscovered[account.ID] = account
		}
		t.driveMu.Unlock()
	}()
	return starting
}

// prepareDriveDiscovery 构造页面 gapi 读取 Drive v3 discovery 文档的 HTTP 请求
func (t *MakerSuiteHTTPTransport) prepareDriveDiscovery(ctx context.Context, account *Account, gapi http.Header, apiKey string) (*http.Request, error) {
	address := fmt.Sprintf(driveDiscoveryURL, url.QueryEscape(apiKey))
	state, err := pageLoginState(ctx, account)
	if err != nil {
		return nil, fmt.Errorf("读取账户登录状态: %w", err)
	}
	authorization, err := t.signer.Authorization(state)
	if err != nil {
		return nil, err
	}
	cookie, err := state.CookieHeader(address, t.now())
	if err != nil {
		return nil, err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return nil, err
	}
	request.Header = gapi.Clone()
	request.Header.Set("X-Goog-AuthUser", strconv.Itoa(account.Config.AuthUser))
	request.Header.Set("Authorization", authorization)
	request.Header.Set("Cookie", cookie)
	request.Header.Set("Sec-Fetch-Site", "same-site")
	return request, nil
}

// sendDriveDiscovery 发送并校验 Drive v3 discovery 文档请求
func sendDriveDiscovery(client *http.Client, request *http.Request) error {
	response, err := sendHTTP(client, request)
	if err != nil {
		return fmt.Errorf("读取 Drive discovery: %w", err)
	}
	body, readErr := io.ReadAll(response.Body)
	closeErr := response.Body.Close()
	if readErr != nil || closeErr != nil {
		return errors.Join(readErr, closeErr)
	}
	if response.StatusCode != http.StatusOK {
		return driveUploadRPCError("DriveDiscovery", response.StatusCode, body)
	}
	return nil
}

// getDriveDiscovery 以页面 gapi 的请求形状、页面的登录凭据读取 Drive v3 discovery 文档
func (t *MakerSuiteHTTPTransport) getDriveDiscovery(ctx context.Context, account *Account, client *http.Client, gapi http.Header, apiKey string) error {
	request, err := t.prepareDriveDiscovery(ctx, account, gapi, apiKey)
	if err != nil {
		return err
	}
	return sendDriveDiscovery(client, request)
}

// DriveFileReader 负责像官网对话中显示附件一样读取 Drive 文件
type DriveFileReader interface {
	ReadDriveFile(ctx context.Context, accountID, token, fileID string)
}

// driveFileURL 是页面 gapi 读取对话附件的 ID、类型、名称与缩略图地址的 Drive v3 files.get 地址，参数依次为文件 ID 与 API key
const driveFileURL = "https://content.googleapis.com/drive/v3/files/%s?supportsAllDrives=true&fields=id%%2C%%20mimeType%%2C%%20name%%2C%%20thumbnailLink&key=%s&%%24unique=gc719"

// ReadDriveFile 经 gapi 读取 Drive discovery、文件元数据与去掉尺寸后缀的缩略图，失败仅记录告警日志
func (t *MakerSuiteHTTPTransport) ReadDriveFile(ctx context.Context, accountID, token, fileID string) {
	if err := t.getDriveFile(ctx, accountID, token, fileID); err != nil {
		slog.Warn("读取对话附件失败", "account", accountID, "error", err)
	}
}

// getDriveFile 像页面显示附件一样不占用账户读取一次对话附件的 discovery 文档、元数据与缩略图
func (t *MakerSuiteHTTPTransport) getDriveFile(ctx context.Context, accountID, token, fileID string) error {
	account, err := t.pool.Account(accountID)
	if err != nil {
		return err
	}
	client, err := t.clientForAccount(account)
	if err != nil {
		return err
	}
	headers, apiKey, err := t.gapiHeaders(ctx, account)
	if err != nil {
		return err
	}
	if err := t.getDriveDiscovery(ctx, account, client, headers, apiKey); err != nil {
		return err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf(driveFileURL, url.PathEscape(fileID), url.QueryEscape(apiKey)), nil)
	if err != nil {
		return err
	}
	request.Header = headers.Clone()
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("Sec-Fetch-Storage-Access", "none")
	request.Header.Set("Sec-Fetch-Site", "cross-site")
	response, err := sendHTTP(client, request)
	if err != nil {
		return fmt.Errorf("读取 Drive 文件: %w", err)
	}
	body, readErr := io.ReadAll(response.Body)
	if err := errors.Join(readErr, response.Body.Close()); err != nil {
		return err
	}
	if response.StatusCode != http.StatusOK {
		return driveUploadRPCError("DriveGet", response.StatusCode, body)
	}
	var file struct {
		Thumbnail string `json:"thumbnailLink"`
	}
	if json.Unmarshal(body, &file) != nil || file.Thumbnail == "" {
		return nil
	}
	thumbnail, _, _ := strings.Cut(file.Thumbnail, "=")
	image, err := http.NewRequestWithContext(ctx, http.MethodGet, thumbnail, nil)
	if err != nil {
		return err
	}
	image.Header.Set("User-Agent", headers.Get("User-Agent"))
	image.Header.Set("Accept", "image/avif,image/jxl,image/webp,image/png,image/svg+xml,image/*;q=0.8,*/*;q=0.5")
	image.Header.Set("Accept-Language", headers.Get("Accept-Language"))
	image.Header.Set("Accept-Encoding", "gzip, deflate, br, zstd")
	image.Header.Set("Referer", aiStudioOrigin+"/")
	image.Header.Set("Sec-Fetch-Storage-Access", "none")
	image.Header.Set("Sec-Fetch-Dest", "image")
	image.Header.Set("Sec-Fetch-Mode", "no-cors")
	image.Header.Set("Sec-Fetch-Site", "cross-site")
	image.Header.Set("Priority", "u=5, i")
	response, err = sendHTTP(client, image)
	if err != nil {
		return fmt.Errorf("载入附件缩略图: %w", err)
	}
	_, readErr = io.Copy(io.Discard, response.Body)
	return errors.Join(readErr, response.Body.Close())
}

// uploadDriveMultipart 按官网 gapi multipart/related 格式上传（元数据 JSON + Base64 正文）
// 依据见 docs/protocol.md「6. 函数、Google 工具、Drive 与媒体」
func uploadDriveMultipart(ctx context.Context, client *http.Client, address string, headers http.Header, request UploadRequest) (FileRef, error) {
	metadata, err := scriptJSON(struct {
		Name    string   `json:"name"`
		Parents []string `json:"parents"`
	}{request.Name, []string{request.Folder}})
	if err != nil {
		return FileRef{}, err
	}
	prefix := "\r\n\r\n--" + gapiBoundary + "\r\nContent-Type: application/json; charset=UTF-8\r\n\r\n\r\n" + metadata +
		"\r\n\r\n\r\n--" + gapiBoundary + "\r\nContent-Type: " + request.MIME + "\r\nContent-Transfer-Encoding: base64\r\n\r\n\r\n"
	suffix := "\r\n--" + gapiBoundary + "--"
	expectedB64Len := base64.StdEncoding.EncodedLen(int(request.Size))
	var body io.Reader
	var pipeReader *io.PipeReader
	if len(request.RawBase64) > 0 && len(request.RawBase64) == expectedB64Len {
		body = io.MultiReader(strings.NewReader(prefix), bytes.NewReader(request.RawBase64), strings.NewReader(suffix))
	} else {
		var writer *io.PipeWriter
		pipeReader, writer = io.Pipe()
		go func() {
			buffered := bufio.NewWriterSize(writer, 64<<10)
			var rawBuf [24 * 1024]byte
			var encBuf [32 * 1024]byte
			var carry [3]byte
			carryLen := 0
			var err error
			for {
				n, readErr := request.Reader.Read(rawBuf[carryLen:])
				total := carryLen + n
				if total >= 3 {
					aligned := total - (total % 3)
					encLen := base64.StdEncoding.EncodedLen(aligned)
					base64simd.Encode(encBuf[:encLen], rawBuf[:aligned])
					if _, err = buffered.Write(encBuf[:encLen]); err != nil {
						break
					}
					carryLen = copy(carry[:], rawBuf[aligned:total])
					copy(rawBuf[:carryLen], carry[:carryLen])
				} else {
					carryLen = total
				}
				if readErr != nil {
					if readErr != io.EOF {
						err = readErr
					} else if carryLen > 0 {
						encLen := base64.StdEncoding.EncodedLen(carryLen)
						base64simd.Encode(encBuf[:encLen], rawBuf[:carryLen])
						_, err = buffered.Write(encBuf[:encLen])
					}
					break
				}
			}
			if err == nil {
				err = buffered.Flush()
			}
			writer.CloseWithError(err)
		}()
		body = struct {
			io.Reader
			io.Closer
		}{io.MultiReader(strings.NewReader(prefix), pipeReader, strings.NewReader(suffix)), pipeReader}
	}
	httpRequest, err := http.NewRequestWithContext(ctx, http.MethodPost, address, body)
	if err != nil {
		if pipeReader != nil {
			_ = pipeReader.Close()
		}
		return FileRef{}, err
	}
	httpRequest.ContentLength = int64(len(prefix)) + int64(expectedB64Len) + int64(len(suffix))
	httpRequest.Header = headers.Clone()
	httpRequest.Header.Set("Content-Type", `multipart/related; boundary="`+gapiBoundary+`"`)
	httpRequest.Header.Set("Sec-Fetch-Storage-Access", "none")
	httpRequest.Header.Set("Sec-Fetch-Site", "cross-site")
	response, err := sendHTTP(client, httpRequest)
	if err != nil {
		return FileRef{}, fmt.Errorf("上传 Drive 文件: %w", err)
	}
	return parseDriveUploadResponse(response, request)
}

func uploadDriveResumable(ctx context.Context, client *http.Client, token string, request UploadRequest) (FileRef, error) {
	metadata, err := json.Marshal(map[string]string{"mimeType": request.MIME, "name": request.Name})
	if err != nil {
		return FileRef{}, err
	}
	initRequest, err := http.NewRequestWithContext(ctx, http.MethodPost, driveResumableUploadURL, bytes.NewReader(metadata))
	if err != nil {
		return FileRef{}, err
	}
	initRequest.Header.Set("Authorization", "Bearer "+token)
	initRequest.Header.Set("Content-Type", "application/json; charset=UTF-8")
	initRequest.Header.Set("X-Upload-Content-Type", request.MIME)
	initResponse, err := sendHTTP(client, initRequest)
	if err != nil {
		return FileRef{}, fmt.Errorf("创建 Drive 上传会话: %w", err)
	}
	initBody, readErr := io.ReadAll(initResponse.Body)
	closeErr := initResponse.Body.Close()
	if readErr != nil || closeErr != nil {
		return FileRef{}, errors.Join(readErr, closeErr)
	}
	if initResponse.StatusCode < 200 || initResponse.StatusCode >= 300 {
		return FileRef{}, driveUploadRPCError("DriveUploadInit", initResponse.StatusCode, initBody)
	}
	sessionURL := strings.TrimSpace(initResponse.Header.Get("Location"))
	if sessionURL == "" {
		return FileRef{}, fmt.Errorf("Drive 上传会话缺少 Location")
	}
	source := request.Reader
	if request.MaxSize > 0 {
		source = &boundedUploadReader{reader: source, remaining: request.MaxSize, limit: request.MaxSize}
	}
	buffer := make([]byte, driveUploadChunkSize+1)
	buffered := 0
	offset := int64(0)
	for {
		count, readErr := io.ReadFull(source, buffer[buffered:])
		buffered += count
		switch {
		case readErr == nil:
			if err := putDriveUploadChunk(ctx, client, token, sessionURL, request.MIME, buffer[:driveUploadChunkSize], offset, -1); err != nil {
				return FileRef{}, err
			}
			offset += driveUploadChunkSize
			buffer[0] = buffer[driveUploadChunkSize]
			buffered = 1
		case errors.Is(readErr, io.EOF), errors.Is(readErr, io.ErrUnexpectedEOF):
			total := offset + int64(buffered)
			response, err := sendDriveUploadChunk(ctx, client, token, sessionURL, request.MIME, buffer[:buffered], offset, total)
			if err != nil {
				return FileRef{}, err
			}
			return parseDriveUploadResponse(response, request)
		default:
			return FileRef{}, readErr
		}
	}
}

func putDriveUploadChunk(
	ctx context.Context,
	client *http.Client,
	token string,
	sessionURL string,
	mimeType string,
	data []byte,
	offset int64,
	total int64,
) error {
	response, err := sendDriveUploadChunk(ctx, client, token, sessionURL, mimeType, data, offset, total)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	responseBody, err := io.ReadAll(response.Body)
	if err != nil {
		return err
	}
	if response.StatusCode != http.StatusPermanentRedirect {
		return driveUploadRPCError("DriveUploadChunk", response.StatusCode, responseBody)
	}
	return nil
}

func sendDriveUploadChunk(
	ctx context.Context,
	client *http.Client,
	token string,
	sessionURL string,
	mimeType string,
	data []byte,
	offset int64,
	total int64,
) (*http.Response, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodPut, sessionURL, bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	request.ContentLength = int64(len(data))
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("Content-Type", mimeType)
	end := offset + int64(len(data)) - 1
	totalValue := "*"
	if total >= 0 {
		totalValue = fmt.Sprintf("%d", total)
	}
	request.Header.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%s", offset, end, totalValue))
	response, err := sendHTTP(client, request)
	if err != nil {
		return nil, fmt.Errorf("上传 Drive 文件块: %w", err)
	}
	return response, nil
}

func parseDriveUploadResponse(response *http.Response, request UploadRequest) (FileRef, error) {
	defer response.Body.Close()
	responseBody, err := io.ReadAll(response.Body)
	if err != nil {
		return FileRef{}, err
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return FileRef{}, driveUploadRPCError("DriveUpload", response.StatusCode, responseBody)
	}
	var result struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(responseBody, &result); err != nil {
		return FileRef{}, fmt.Errorf("解析 Drive 上传响应: %w", err)
	}
	if strings.TrimSpace(result.ID) == "" {
		return FileRef{}, fmt.Errorf("Drive 上传响应缺少文件 ID")
	}
	return FileRef{ID: result.ID, Name: request.Name, MIME: request.MIME}, nil
}

func driveUploadRPCError(method string, status int, body []byte) error {
	message := strings.TrimSpace(string(body))
	if message == "" {
		message = http.StatusText(status)
	}
	return &RPCError{Method: method, StatusCode: status, Message: message}
}

// DownloadDrive 通过账户固定出口下载 Drive 文件，未传入租约时由返回的 MediaStream.Body.Close 释放槽位
func (t *MakerSuiteHTTPTransport) DownloadDrive(ctx context.Context, accountID string, token string, fileID string) (MediaStream, error) {
	lease, owned, err := resolveAccountLease(ctx, t.pool, AccountSelection{AccountID: accountID})
	if err != nil {
		return MediaStream{}, err
	}
	release := func(operationErr error) error {
		if !owned {
			return operationErr
		}
		return errors.Join(operationErr, lease.Release())
	}
	endpoint := driveAPIBase + "/" + url.PathEscape(fileID) + "?alt=media"
	httpRequest, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return MediaStream{}, release(err)
	}
	httpRequest.Header.Set("Authorization", "Bearer "+token)
	client, err := t.clientForAccount(lease.Account())
	if err != nil {
		return MediaStream{}, release(err)
	}
	response, err := sendHTTP(client, httpRequest)
	if err != nil {
		return MediaStream{}, release(fmt.Errorf("下载 Drive 文件: %w", err))
	}
	if response.StatusCode != http.StatusOK {
		data, readErr := io.ReadAll(response.Body)
		closeErr := response.Body.Close()
		if readErr != nil || closeErr != nil {
			return MediaStream{}, release(errors.Join(readErr, closeErr))
		}
		return MediaStream{}, release(driveUploadRPCError("DriveDownload", response.StatusCode, data))
	}
	body := io.ReadCloser(response.Body)
	if owned {
		body = &releaseReadCloser{body: response.Body, release: lease.Release}
	}
	return MediaStream{
		Body: body, MIME: response.Header.Get("Content-Type"),
		Name: driveFilename(response.Header.Get("Content-Disposition")), Size: response.ContentLength,
	}, nil
}

// DeleteDrive 通过当前账户固定出口删除 Drive 文件
func (t *MakerSuiteHTTPTransport) DeleteDrive(ctx context.Context, accountID string, token string, fileID string) (err error) {
	var account *Account
	if flightAccount, ok := flightAccountFromContext(ctx); ok && flightAccount.ID == accountID && t.pool.isCurrentAccount(flightAccount) {
		account = flightAccount
	} else {
		lease, owned, err := resolveAccountLease(ctx, t.pool, AccountSelection{AccountID: accountID})
		if err != nil {
			return err
		}
		if owned {
			defer func() { err = errors.Join(err, lease.Release()) }()
		}
		account = lease.Account()
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodDelete, driveAPIBase+"/"+url.PathEscape(fileID), nil)
	if err != nil {
		return err
	}
	request.Header.Set("Authorization", "Bearer "+token)
	client, err := t.clientForAccount(account)
	if err != nil {
		return err
	}
	response, err := sendHTTP(client, request)
	if err != nil {
		return fmt.Errorf("删除 Drive 文件: %w", err)
	}
	defer response.Body.Close()
	responseBody, err := io.ReadAll(response.Body)
	if err != nil {
		return err
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return driveUploadRPCError("DriveDelete", response.StatusCode, responseBody)
	}
	return nil
}

// ShareDrive 通过账户固定出口以 Drive API 为文件添加“知道链接的任何人可查看”的权限
func (t *MakerSuiteHTTPTransport) ShareDrive(ctx context.Context, accountID string, token string, fileID string) (err error) {
	lease, owned, err := resolveAccountLease(ctx, t.pool, AccountSelection{AccountID: accountID})
	if err != nil {
		return err
	}
	if owned {
		defer func() { err = errors.Join(err, lease.Release()) }()
	}
	body := strings.NewReader(`{"role":"reader","type":"anyone"}`)
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, driveAPIBase+"/"+url.PathEscape(fileID)+"/permissions", body)
	if err != nil {
		return err
	}
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("Content-Type", "application/json")
	client, err := t.clientForAccount(lease.Account())
	if err != nil {
		return err
	}
	response, err := sendHTTP(client, request)
	if err != nil {
		return fmt.Errorf("分享 Drive 文件: %w", err)
	}
	defer response.Body.Close()
	responseBody, err := io.ReadAll(response.Body)
	if err != nil {
		return err
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return driveUploadRPCError("DriveShare", response.StatusCode, responseBody)
	}
	return nil
}

// DriveFileExists 通过当前账户固定出口按官网视频页的元数据请求查询 Drive 文件是否存在
func (t *MakerSuiteHTTPTransport) DriveFileExists(ctx context.Context, accountID string, token string, fileID string) (_ bool, err error) {
	lease, owned, err := resolveAccountLease(ctx, t.pool, AccountSelection{AccountID: accountID})
	if err != nil {
		return false, err
	}
	if owned {
		defer func() { err = errors.Join(err, lease.Release()) }()
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, driveAPIBase+"/"+url.PathEscape(fileID), nil)
	if err != nil {
		return false, err
	}
	request.Header.Set("Authorization", "Bearer "+token)
	client, err := t.clientForAccount(lease.Account())
	if err != nil {
		return false, err
	}
	response, err := sendHTTP(client, request)
	if err != nil {
		return false, fmt.Errorf("查询 Drive 文件: %w", err)
	}
	defer response.Body.Close()
	responseBody, err := io.ReadAll(response.Body)
	if err != nil {
		return false, err
	}
	switch {
	case response.StatusCode == http.StatusNotFound:
		return false, nil
	case response.StatusCode < 200 || response.StatusCode >= 300:
		return false, driveUploadRPCError("DriveGet", response.StatusCode, responseBody)
	}
	return true, nil
}

func driveFilename(disposition string) string {
	_, parameters, err := mime.ParseMediaType(disposition)
	if err != nil {
		return ""
	}
	return parameters["filename"]
}

// ResourceIDForContents 校验全部文件引用并返回首个资源供生成账户选择
func (pool *AccountPool) ResourceIDForContents(ctx context.Context, contents []Content) (string, error) {
	bound, allowed := pool.apiKeyScope(ctx)
	for _, content := range contents {
		for _, part := range content.Parts {
			if part.File == nil {
				continue
			}
			id := strings.TrimSpace(part.File.ID)
			if id == "" {
				return "", fmt.Errorf("%w: 文件引用缺少 ID", ErrInvalidArgument)
			}
			if err := pool.refreshScopedResource(ctx, id, bound, allowed); err != nil {
				if errors.Is(err, ErrResourceNotFound) {
					return "", &fileReferenceNotFoundError{fileID: id}
				}
				return "", err
			}
		}
	}
	resourceID := ""
	pool.mu.Lock()
	defer pool.mu.Unlock()
	for _, content := range contents {
		for _, part := range content.Parts {
			if part.File == nil {
				continue
			}
			id := strings.TrimSpace(part.File.ID)
			accountID, exists := pool.resources[id]
			if !exists || bound && !accountAllowed(allowed, accountID) {
				return "", &fileReferenceNotFoundError{fileID: id}
			}
			account := pool.byID[accountID]
			binding, bound := account.runtime.Resources[id]
			if !bound || binding.Kind != "drive-file" && binding.Kind != "video-file" && binding.Kind != "inline-media" {
				return "", fmt.Errorf("%w: 资源 %s 不能作为文件引用", ErrInvalidArgument, id)
			}
			if resourceID == "" {
				resourceID = id
			}
		}
	}
	return resourceID, nil
}

func encodeFilePart(file *FileRef) ([]any, error) {
	if file.ID == "" {
		return nil, fmt.Errorf("文件引用缺少 ID")
	}
	wire := make([]any, 6)
	wire[5] = []any{file.ID}
	return wire, nil
}

// scriptJSON 按页面脚本 JSON.stringify 的形式编码，保留 HTML 字符原样、不带结尾换行
func scriptJSON(value any) (string, error) {
	var buffer strings.Builder
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return "", err
	}
	return strings.TrimSuffix(buffer.String(), "\n"), nil
}

// withFileMIME 返回为没有写 MIME 的文件引用补上上传时 MIME 的 contents
// 补写的引用是副本：显式缓存与续接历史的 FileRef 由多个请求共用
func (pool *AccountPool) withFileMIME(ctx context.Context, contents []Content) []Content {
	missing := func(part Part) bool { return part.File != nil && part.File.MIME == "" }
	contents = slices.Clone(contents)
	for index := range contents {
		if !slices.ContainsFunc(contents[index].Parts, missing) {
			continue
		}
		parts := slices.Clone(contents[index].Parts)
		for number, part := range parts {
			if !missing(part) {
				continue
			}
			if _, metadata, err := pool.fileReferenceMetadata(ctx, strings.TrimSpace(part.File.ID), ""); err == nil {
				file := *part.File
				file.MIME = metadata.MIME
				parts[number].File = &file
			}
		}
		contents[index].Parts = parts
	}
	return contents
}
