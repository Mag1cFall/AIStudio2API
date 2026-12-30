package aistudio

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"math"
	"net/http"
	"net/mail"
	"os"
	"os/user"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"
	"unsafe"

	"github.com/Mag1cFall/AIStudio2API/internal/camoufoxnative"
	appconfig "github.com/Mag1cFall/AIStudio2API/internal/config"
	"github.com/gofrs/flock"
	"golang.org/x/sync/singleflight"
)

const (
	accountConfigName = "account.json"
	StorageStateName  = "storage-state.json"
	runtimeStateName  = "runtime-state.json"
	catalogCacheName  = "catalog.json"
	globalCooldownKey = "*"
	externalLeasePoll = 100 * time.Millisecond
	runtimeLockPoll   = 25 * time.Millisecond
)

// AccountState 表示账户当前是否可调度
type AccountState string

const (
	// AccountReady 表示账户可以接收请求
	AccountReady AccountState = "ready"
	// AccountBusy 表示账户存在活动请求
	AccountBusy AccountState = "busy"
	// AccountCooldown 表示账户或模型处于冷却期
	AccountCooldown AccountState = "cooldown"
	// AccountAuthRequired 表示账户需要重新登录
	AccountAuthRequired AccountState = "auth_required"
	// AccountRestricted 表示 Google 拒绝该账户使用 AI Studio
	AccountRestricted AccountState = "restricted"
	// AccountUnavailable 表示账户初始化或运行失败
	AccountUnavailable AccountState = "unavailable"
	// AccountDisabled 表示账户已停用
	AccountDisabled AccountState = "disabled"
)

var (
	// ErrInvalidArgument 表示请求参数在发送前已确定无效
	ErrInvalidArgument = errors.New("AI Studio 请求参数无效")
	// ErrModelNotFound 表示实时目录中不存在请求模型
	ErrModelNotFound = errors.New("AI Studio 实时目录中没有请求模型")
	// ErrNoEligibleAccount 表示没有账户具备请求所需能力
	ErrNoEligibleAccount = errors.New("没有符合条件的 AI Studio 账户")
	// errNoAccounts 表示账户池中没有任何账户
	errNoAccounts = fmt.Errorf("%w：在管理页面账户页添加账户", ErrNoEligibleAccount)
	// ErrAccountNotFound 表示稳定账户 ID 不存在
	ErrAccountNotFound = errors.New("账户不存在")
	// ErrAccountExists 表示同一邮箱的账户目录已存在
	ErrAccountExists = errors.New("账户已存在")
	// ErrAccountLeased 表示账户当前存在进程内或跨进程租约
	ErrAccountLeased = errors.New("账户正在使用")
	// ErrAccountCoolingDown 表示租约账户在请求发出前进入冷却
	ErrAccountCoolingDown = errors.New("账户已进入冷却")
	// ErrResourceNotFound 表示资源没有创建账户映射
	ErrResourceNotFound = errors.New("资源账户映射不存在")
)

// modelMethodError 表示实时目录中有该模型，但它没有提供请求的方法，按 ErrModelNotFound 处理
type modelMethodError struct {
	Model  string
	Method string
}

func (e *modelMethodError) Error() string {
	return fmt.Sprintf("模型 %s 不支持 %s 方法，可调用 ListModels 查看各模型支持的方法", e.Model, e.Method)
}

// Is 让 modelMethodError 与 ErrModelNotFound 等价
func (e *modelMethodError) Is(target error) bool {
	return target == ErrModelNotFound
}

// AllCoolingError 表示请求的全部候选账户都在冷却且不会很快恢复
type AllCoolingError struct {
	ModelID string
	Until   time.Time
	Reason  string
}

func (e *AllCoolingError) Error() string {
	message := fmt.Sprintf("模型 %s 的可用账户均在冷却，最早恢复时间 %s", e.ModelID, e.Until.Local().Format(time.RFC3339))
	if e.Reason == "" {
		return message
	}
	parts := []string{message}
	if strings.HasPrefix(e.Reason, SearchLimitKind) {
		parts = append(parts, "每日搜索额度只限制带 Google 搜索的请求，关闭 GOOGLE_SEARCH 或改用不带 -search 的型号后仍可使用")
	}
	return strings.Join(append(parts, e.Reason), "；")
}

// RetryAt 返回最早恢复的时刻，最早恢复的是权限拒绝冷却且在一分钟之后时返回零值
func (e *AllCoolingError) RetryAt(now time.Time) time.Time {
	if e.accountRejection() && e.Until.Sub(now) > time.Minute {
		return time.Time{}
	}
	return e.Until
}

// HTTPStatus 返回额度耗尽对应的 429，最早恢复的是权限拒绝冷却时返回账户暂时不可用的 503，是地区不支持冷却时返回 403
func (e *AllCoolingError) HTTPStatus() int {
	switch {
	case e.accountRejection():
		return http.StatusServiceUnavailable
	case strings.HasPrefix(e.Reason, RegionRejectionKind):
		return http.StatusForbidden
	}
	return http.StatusTooManyRequests
}

// ErrorCode 返回 OpenAI 兼容的额度错误代码，最早恢复的是权限拒绝冷却时为账户暂时不可用，是地区不支持冷却时为空
func (e *AllCoolingError) ErrorCode() string {
	switch {
	case e.accountRejection():
		return "account_unavailable"
	case strings.HasPrefix(e.Reason, RegionRejectionKind):
		return ""
	}
	return "rate_limit_exceeded"
}

// accountRejection 判断最早恢复的冷却是否为上游 403、协议错误码 7 的权限拒绝冷却
func (e *AllCoolingError) accountRejection() bool {
	return strings.HasPrefix(e.Reason, AccountRejectionKind)
}

// AccountsNotReadyError 表示支持请求的账户都处于不可调度状态
type AccountsNotReadyError struct {
	Reasons []string
	// States 是各不可调度账户的状态，与 Reasons 一一对应，停用的账户为 AccountDisabled
	States []AccountState
}

func (e *AccountsNotReadyError) Error() string {
	return ErrNoEligibleAccount.Error() + "：" + strings.Join(e.Reasons, "；")
}

func (e *AccountsNotReadyError) Unwrap() error {
	return ErrNoEligibleAccount
}

// accountStateReason 返回不可调度账户的状态说明，账户记录了失败原因时附在其后
func accountStateReason(account *Account) string {
	var reason string
	switch {
	case !account.Config.Enabled:
		reason = fmt.Sprintf("%s 已停用", account.ID)
	case account.State == AccountAuthRequired:
		reason = fmt.Sprintf("%s 需要重新登录", account.ID)
	case account.State == AccountRestricted:
		reason = fmt.Sprintf("%s 服务受限", account.ID)
	case account.State == AccountUnavailable:
		reason = fmt.Sprintf("%s 不可用", account.ID)
	default:
		reason = fmt.Sprintf("%s 状态为 %s", account.ID, account.State)
	}
	if message := strings.TrimSpace(account.stateMessage); message != "" {
		reason = fmt.Sprintf("%s（原因：%s）", reason, message)
	}
	return reason
}

// MaxAccountNoteLength 是账户备注允许的最大 Unicode 字符数
const MaxAccountNoteLength = 120

// TruncateAccountNote 规范化账户备注：去掉首尾空白、折叠换行并在超过长度上限时按字符截断
func TruncateAccountNote(note string) string {
	cleaned := strings.Join(strings.FieldsFunc(strings.TrimSpace(note), func(r rune) bool {
		return r == '\r' || r == '\n'
	}), " ")
	if utf8.RuneCountInString(cleaned) <= MaxAccountNoteLength {
		return cleaned
	}
	return strings.TrimSpace(string([]rune(cleaned)[:MaxAccountNoteLength]))
}

// AccountConfig 表示账户目录中 account.json 的固定配置
// 约束：Label 为合法 Google 邮箱，AuthUser 取值 [0, 9]，Note 不超过 MaxAccountNoteLength 个字符
type AccountConfig struct {
	Label    string    `json:"label"`
	Note     string    `json:"note,omitempty"`
	Enabled  bool      `json:"enabled"`
	Proxy    string    `json:"proxy"`
	Locale   string    `json:"locale"`
	Timezone string    `json:"timezone"`
	AuthUser int       `json:"auth_user,omitempty"`
	AddedAt  time.Time `json:"added_at,omitzero"`
}

// ResourceBinding 记录上游资源的创建账户
type ResourceBinding struct {
	Kind      string                 `json:"kind,omitempty"`
	Name      string                 `json:"name,omitempty"`
	MIME      string                 `json:"mime,omitempty"`
	Size      int64                  `json:"size,omitempty"`
	Purpose   string                 `json:"purpose,omitempty"`
	CreatedAt time.Time              `json:"created_at"`
	Video     *VideoResourceMetadata `json:"video,omitempty"`
	// Alias 是客户端上传时指定的公开文件名
	Alias string `json:"alias,omitempty"`
	// SHA256 是文件内容的 SHA-256 摘要，Base64 编码
	SHA256 string `json:"sha256,omitempty"`
	// VideoDuration 是视频文件的时长
	VideoDuration time.Duration `json:"video_duration,omitempty"`
	// UsedAt 是内联附件最近一次被请求引用的时间
	UsedAt time.Time `json:"used_at,omitzero"`
	// DisplayName 是内联附件在请求中给出的文件名
	DisplayName string `json:"display_name,omitempty"`
	// ExpiresAt 是上传文件的到期时间，零值表示不过期
	ExpiresAt time.Time `json:"expires_at,omitzero"`
	// Shared 表示上传文件已设为知道链接的任何人可查看
	Shared bool `json:"shared,omitempty"`
}

// generatedVideoRetention 是生成视频与其任务自完成起的保留时长
const generatedVideoRetention = 48 * time.Hour

// bidiSessionRetention 是 Live 续接凭证绑定自最近一次发放起的保留时长
const bidiSessionRetention = 24 * time.Hour

// temporaryFileRetention 是请求创建的临时 Drive 文件自上传起的保留时长，请求结束时删除，进程在请求进行中退出时由到期回收删除
const temporaryFileRetention = 48 * time.Hour

// expiresAt 返回绑定的到期时间，零值表示不按时间到期：内联附件按最近一次引用，上传文件按上传时确定的时间，生成视频与任务按完成时间，Live 续接凭证按发放时间
func (binding ResourceBinding) expiresAt() time.Time {
	switch binding.Kind {
	case "inline-media":
		return binding.UsedAt.Add(inlineMediaIdle)
	case "drive-file":
		return binding.ExpiresAt
	case "video-file":
		return binding.CreatedAt.Add(generatedVideoRetention)
	case "video-operation":
		if binding.Video != nil && binding.Video.CompletedAt != 0 {
			return time.Unix(binding.Video.CompletedAt, 0).Add(generatedVideoRetention)
		}
		return binding.CreatedAt.Add(generatedVideoRetention)
	case "bidi-session":
		return binding.CreatedAt.Add(bidiSessionRetention)
	}
	return time.Time{}
}

// driveFile 表示绑定对应 Drive 中的一个文件
func (binding ResourceBinding) driveFile() bool {
	return binding.Kind == "inline-media" || binding.Kind == "drive-file" || binding.Kind == "video-file"
}

// VideoResourceMetadata 保存 OpenAI 视频对象的持久字段与可下载的结果文件
type VideoResourceMetadata struct {
	Model   string `json:"model"`
	Seconds string `json:"seconds"`
	Size    string `json:"size"`
	File    string `json:"file,omitempty"`
	// Prompt 是创建任务时的提示词
	Prompt string `json:"prompt,omitempty"`
	// CompletedAt 是结果视频登记时的 Unix 秒数
	CompletedAt int64 `json:"completed_at,omitempty"`
	// Shared 表示结果视频要设为知道链接的任何人可查看；有结果文件时该文件已分享
	Shared bool `json:"shared,omitempty"`
}

type accountRuntimeState struct {
	Cooldowns          map[string]CooldownState   `json:"cooldowns,omitempty"`
	Resources          map[string]ResourceBinding `json:"resources,omitempty"`
	ModelAccess        map[string]ModelAccess     `json:"model_access,omitempty"`
	BenefitTier        BenefitTier                `json:"benefit_tier,omitempty"`
	CatalogFingerprint string                     `json:"catalog_fingerprint,omitempty"`
	Proxy              string                     `json:"proxy,omitempty"`
	// Restricted 是 Google 拒绝该账户使用 AI Studio 的原因与官网跳转页
	Restricted string `json:"restricted,omitempty"`
	// Assistant 是账户的 Build 写代码助手应用与其中可续接的对话
	Assistant *assistantApplet `json:"assistant,omitempty"`
	// Drive 是账户最近一次页面载入或 Drive 上传得知的 Google Drive 授权状态
	Drive DriveAccess `json:"drive,omitempty"`
}

// DriveAccess 是账户的 Google Drive 授权状态，空串表示还没有得知
type DriveAccess string

const (
	// DriveGranted 表示页面载入时取得了 Drive access token 或附件已上传到 Drive
	DriveGranted DriveAccess = "granted"
	// DriveDenied 表示页面载入时 GenerateAccessToken 返回 401 或 Drive 因缺少授权拒绝上传
	DriveDenied DriveAccess = "denied"
)

// ModelAccessState 表示账户对单个模型的实测调用资格
type ModelAccessState string

const (
	// ModelAccessVerified 表示账户已成功调用模型
	ModelAccessVerified ModelAccessState = "verified"
)

// ModelAccess 保存账户模型资格的实测结果
type ModelAccess struct {
	State     ModelAccessState `json:"state"`
	CheckedAt time.Time        `json:"checked_at"`
	Reason    string           `json:"reason,omitempty"`
}

// Account 表示一个稳定目录对应的 AI Studio 账户
// 锁归属：storageMu 串行化 account.json 与 storage-state.json 读写
// runtimeMu 串行化 runtime-state.json 读写与 runtime.lock；boundProxy、persistenceLocked 为原子字段
// 其余调度与缓存字段由 AccountPool.mu 保护；跨进程 runtime.lock 在 runtimeMu 内且在 mu 外获取
// 锁序：lease.operation -> storageMu -> pool.fileBindMu -> runtimeMu -> pool.mu
type Account struct {
	ID                    string        `json:"id"`
	Directory             string        `json:"-"`
	ConfigPath            string        `json:"-"`
	StoragePath           string        `json:"-"`
	RuntimePath           string        `json:"-"`
	Config                AccountConfig `json:"config"`
	StorageState          StorageState  `json:"-"`
	Models                []Model       `json:"models,omitempty"`
	BenefitTier           BenefitTier   `json:"benefit_tier"`
	State                 AccountState  `json:"state"`
	AddedAt               time.Time     `json:"added_at,omitzero"`
	LastUsed              time.Time     `json:"last_used,omitempty"`
	runtime               accountRuntimeState
	runtimeData           []byte
	active                int
	exclusive             bool
	exclusiveWaiters      int
	authRefreshers        int
	openingWaiters        int
	leaseLock             *flock.Flock
	storageMu             sync.Mutex
	storageStatInfo       os.FileInfo
	runtimeMu             sync.Mutex
	persistenceLocked     atomic.Bool
	authGeneration        uint64
	authCheckedAt         time.Time
	modelAccessGeneration uint64
	// verifiedAt 是只推进了检查时间、尚未写回 runtime-state 的模型成功记录，按资格键索引，写回后删除已写入的项
	verifiedAt map[string]time.Time
	// verifiedGeneration 是 verifiedAt 记录时的模型资格目录版本
	verifiedGeneration uint64
	stateMessage       string
	// transition 是停用收尾、目录同步或账户保存的进度，refresh 是立即刷新的进度
	// 约束：账户状态取操作非空的 transition，否则取 refresh
	transition    accountProgress
	refresh       accountProgress
	catalogErr    error
	initializedAt time.Time
	buildModels   []Model
	cachedCatalog modelCatalog
	// cachedModelIDs 与 cachedMigrated 缓存按 ID 排序的模型列表，仅在 Models 切片指针或长度变化时重算，由 pool.mu 保护
	cachedModelsPtr *Model
	cachedModelsLen int
	cachedModelIDs  []string
	cachedMigrated  []string
	// loginExpiringAt 是提前续签被 Google 拒绝时的认证版本号加 1，零值表示没有被拒，由 pool.mu 保护
	loginExpiringAt uint64
	// cachedDeviceBound 缓存 DeviceBoundSession 判定，仅在认证代数或 Cookies/扩展切片变化时重算，由 pool.mu 保护
	cachedDeviceBoundValid bool
	cachedDeviceBound      bool
	cachedAuthGen          uint64
	cachedCookiesPtr       *StateCookie
	cachedCookiesLen       int
	cachedAuthExtPtr       *byte
	cachedAuthExtLen       int
	// catalogSyncedAt 是目录缓存最近一次同步的时刻，没有一致的缓存时为零值
	catalogSyncedAt time.Time
	// hiddenModels 是目录中官网隐藏模型 ID 到依据模型 ID 的映射，hiddenDiscovered 表示该目录同步时探测过官网隐藏模型
	hiddenModels     map[string]string
	hiddenDiscovered bool
	// defaultModel 是官网页面下发的默认对话模型开关 45863024 的短模型名
	defaultModel string
	boundProxy   atomic.Pointer[string]
	// assistantBusy 表示账户正在运行写代码助手生成
	assistantBusy bool
	// pendingProofs 是已选定该账户、还没有取完 proof 的生成租约数
	pendingProofs int
	// quotaDayStart 是 quotaDayRequests 对应的配额日起点
	quotaDayStart time.Time
	// quotaDayRequests 是账户在当前配额日内的请求数
	quotaDayRequests int64

	// cookieSaving 在后台写回 Cookie 期间非空，全部写完时关闭
	cookieSaving chan struct{}
	// nextCookieSave 是写回期间再次要求的写回，只保留最后一次
	nextCookieSave func() error
}

// AccountStatus 表示管理界面使用的脱敏账户状态
type AccountStatus struct {
	ID          string                   `json:"id"`
	Label       string                   `json:"label"`
	Note        string                   `json:"note,omitempty"`
	State       AccountState             `json:"state"`
	Enabled     bool                     `json:"enabled"`
	Proxy       string                   `json:"proxy"`
	Egress      string                   `json:"egress"`
	Locale      string                   `json:"locale"`
	Timezone    string                   `json:"timezone"`
	Models      []string                 `json:"models"`
	BenefitTier string                   `json:"benefit_tier"`
	Cooldowns   map[string]CooldownState `json:"-"`
	AddedAt     *time.Time               `json:"added_at,omitempty"`
	LastUsed    *time.Time               `json:"last_used,omitempty"`
	Message     string                   `json:"message,omitempty"`
	Directory   string                   `json:"-"`
	// Transition 是账户正在进行的后台操作，没有时为空
	Transition AccountTransition `json:"-"`
	// TransitionStep 是后台操作当前的步骤，操作没有分步时为空
	TransitionStep AccountStep `json:"-"`
	// TransitionIndex 与 TransitionTotal 是立即刷新当前步骤的序号与步数，其他操作为 0
	TransitionIndex int `json:"-"`
	TransitionTotal int `json:"-"`
	// TransitionSince 是进入当前操作或步骤的时刻
	TransitionSince time.Time `json:"-"`
	// ActiveRequests 是账户上进行中的请求数
	ActiveRequests int `json:"-"`
	// CatalogError 是已有目录的账户最近一次权益或目录读取失败的原因，下一次读取成功后为空
	CatalogError string `json:"-"`
	// CatalogSyncedAt 是目录缓存最近一次同步的时刻，没有一致的缓存时为零值
	CatalogSyncedAt time.Time `json:"-"`
	// HiddenDiscovered 表示账户目录同步时探测过官网隐藏模型，HiddenModels 是目录中的官网隐藏模型数
	HiddenDiscovered bool `json:"-"`
	HiddenModels     int  `json:"-"`
	// VerificationRequired 表示账户因上游要求验证而受限，可在官网验证页完成验证后恢复
	VerificationRequired bool `json:"verification_required,omitempty"`
	// DeviceBoundSession 表示账户会话带 __Secure-1PSIDRTS 且缺少本地续签材料，约 2 小时内失效
	DeviceBoundSession bool `json:"device_bound_session,omitempty"`
	// LoginExpiring 表示账户会话仍有效，但提前续签时 Google 拒绝了续签材料，会话到期后需要重新登录
	LoginExpiring bool `json:"-"`
	// MigratedModels 是账户目录中被迁移到任务接口（ListModels field 79 为后台任务与模型目标）的模型 ID
	MigratedModels []string `json:"-"`
	// CallableModels 是账户按选号的同一判定可以调用的模型 ID，只有 AdminStatus 填写
	CallableModels []string `json:"-"`
}

// AccountTransition 是账户正在进行的后台操作
type AccountTransition string

const (
	// AccountDraining 表示账户已停用，正在等待在途请求结束并关闭 Worker
	AccountDraining AccountTransition = "draining"
	// AccountSyncing 表示账户已启用、添加、导入或重新登录，正在载入页面同步模型目录
	AccountSyncing AccountTransition = "syncing"
	// AccountSaving 表示正在保存账户配置或登录状态
	AccountSaving AccountTransition = "saving"
	// AccountRefreshing 表示正在立即刷新账户
	AccountRefreshing AccountTransition = "refreshing"
)

// AccountStep 是后台操作当前的步骤
type AccountStep string

const (
	// AccountStepWaiting 表示操作正在等账户的在途请求结束
	AccountStepWaiting AccountStep = "waiting"
	// AccountStepCatalog 表示正在载入页面读取权益与模型目录
	AccountStepCatalog AccountStep = "catalog"
	// AccountStepVerifying 表示正在发一次生成请求核对验证状态
	AccountStepVerifying AccountStep = "verifying"
)

// accountProgress 是一次后台操作的当前步骤、步骤序号与进入该步骤的时刻，没有序号时 index 与 total 为 0
type accountProgress struct {
	operation    AccountTransition
	step         AccountStep
	index, total int
	since        time.Time
}

// AccountSelection 描述账户调度所需的能力或粘性条件
type AccountSelection struct {
	ModelID string
	// Models 是模型组按优先级排列的各成员选号配置；非空时逐成员判断可见性、账户/通道限定与冷却
	Models           []AccountSelection
	ModelAccessScope string
	// GoogleSearch 为 true 时额外检查账户级搜索额度冷却
	GoogleSearch      bool
	Method            string
	Capability        string
	AccountID         string
	ResourceID        string
	AllowedAccountIDs []string
	keyAllowed        []string
	// PreferredAccountID 是可用时先于其他账户选择的账户
	PreferredAccountID string
	// PreferredAccountIDs 是按优先级排序的偏好账户列表，非空时优先于 PreferredAccountID
	PreferredAccountIDs []string
	// PreferIdlePage 为 true 时偏好账户只在当前有空闲页面时优先生效，否则退回当前路由策略
	PreferIdlePage bool
	// PreferDrive 为 true 时组内依次先选已授权 Drive、状态未知、Drive 不可用的账户，组间路由顺序不变
	PreferDrive bool
	// RequireDrive 为 true 时未指定账户的选号跳过 Drive 不可用的账户，全部不可用或按资源选到的所属账户不可用时返回 ErrNoDriveAccount
	RequireDrive bool
	// CopyResourceID 是要从所属账户复制到选中账户的文件，非空时未指定账户的选号跳过 Drive 不可用的账户，文件所属账户除外
	CopyResourceID string
	// RequireInteractionDrive 为 true 时未指定账户的选号同样跳过 Drive 不可用的账户，只针对经 Interaction 接口发送 ModelID 的账户
	RequireInteractionDrive bool
	PlaygroundOnly          bool
	Channel                 Channel
	PreferredChannel        Channel
	// IgnoreQuotaCooldown 为 true 时套餐限额、每日限额与权限拒绝冷却中的账户照常参与选号，余量多的优先
	// 拒绝记录有效期内曾拒绝过不大于 RequestSize 的请求的账户除外
	IgnoreQuotaCooldown bool
	// RequestSize 是请求输入正文的字节数，0 表示未知
	RequestSize int64
	// QuotaHits 以账户 ID 为键记录本次请求撞限的账户，它们冷却期间等同于已经试过，不等其恢复；nil 表示没有记录
	QuotaHits    *sync.Map
	anyTier      bool
	anyState     bool
	accountModel *Model
}

// ModelAccessKey 返回关联真实目录模型的独立资格键
func ModelAccessKey(scope string, modelID string) string {
	scope = strings.TrimSpace(scope)
	modelID = strings.TrimPrefix(strings.TrimSpace(modelID), "models/")
	if scope == "" || modelID == "" {
		return modelID
	}
	return scope + ":" + modelID
}

// AccountCandidateGroups 表示 warm 与 standby 账户的实时可调度状态
type AccountCandidateGroups struct {
	WarmReady        []string
	WarmAvailable    []string
	WarmBusy         []string
	StandbyReady     []string
	StandbyBusy      []string
	EarliestCooldown CooldownState
	// Cooling 是支持请求、只因冷却接不了的账户与各自的冷却，不含本次请求撞限的账户
	Cooling  []AccountCooling
	Eligible bool
}

// AccountCooling 是一个账户对请求生效的冷却
type AccountCooling struct {
	AccountID string
	Cooldown  CooldownState
}

// AccountCandidateState 表示账户候选的模型资格状态
type AccountCandidateState struct {
	ModelAccess ModelAccessState
}

// AccountStore 从一个或多个账户文件或目录加载账户
type AccountStore struct {
	paths []string
	// failuresMu 保护 failures
	failuresMu sync.Mutex
	// failures 是最近一次 Load 中无法载入、尚未删除的账户目录
	failures []AccountLoadFailure
}

// AccountLoadFailure 是一个无法载入的账户目录与原因
type AccountLoadFailure struct {
	ID        string
	Directory string
	Err       error
}

// Failures 返回最近一次 Load 中无法载入、尚未删除的账户目录
func (s *AccountStore) Failures() []AccountLoadFailure {
	s.failuresMu.Lock()
	defer s.failuresMu.Unlock()
	return slices.Clone(s.failures)
}

// DeleteFailure 删除无法载入的账户目录 id，返回它是否是无法载入的账户目录
func (s *AccountStore) DeleteFailure(id string) (bool, error) {
	s.failuresMu.Lock()
	defer s.failuresMu.Unlock()
	index := slices.IndexFunc(s.failures, func(failure AccountLoadFailure) bool { return failure.ID == id })
	if index < 0 {
		return false, nil
	}
	if err := os.RemoveAll(s.failures[index].Directory); err != nil {
		return true, fmt.Errorf("删除账户目录: %w", err)
	}
	s.failures = slices.Delete(s.failures, index, index+1)
	return true, nil
}

// restrictedImportsName 是账户根目录中记下导入时被 Google 限制使用 AI Studio 的账户邮箱与原因的文件
const restrictedImportsName = "restricted-imports.json"

// RestrictedImports 返回账户根目录中记下的导入时被 Google 限制使用 AI Studio 的账户小写邮箱与原因，没有单一账户根目录时为空
func (s *AccountStore) RestrictedImports() (map[string]string, error) {
	records := make(map[string]string)
	if len(s.paths) != 1 {
		return records, nil
	}
	data, err := os.ReadFile(filepath.Join(s.paths[0], restrictedImportsName))
	if os.IsNotExist(err) {
		return records, nil
	}
	if err != nil {
		return nil, fmt.Errorf("读取 %s: %w", restrictedImportsName, err)
	}
	if err := json.Unmarshal(data, &records); err != nil {
		return nil, fmt.Errorf("解析 %s: %w", restrictedImportsName, err)
	}
	return records, nil
}

// RecordRestrictedImport 在账户根目录记下导入时被 Google 限制使用 AI Studio 的账户邮箱与原因
func (s *AccountStore) RecordRestrictedImport(email string, reason string) error {
	if len(s.paths) != 1 {
		return nil
	}
	records, err := s.RestrictedImports()
	if err != nil {
		return err
	}
	records[strings.ToLower(strings.TrimSpace(email))] = reason
	data, err := json.MarshalIndent(records, "", "  ")
	if err != nil {
		return fmt.Errorf("编码 %s: %w", restrictedImportsName, err)
	}
	if err := os.MkdirAll(s.paths[0], 0o755); err != nil {
		return fmt.Errorf("创建账户根目录: %w", err)
	}
	return atomicWriteFile(filepath.Join(s.paths[0], restrictedImportsName), data, 0o600)
}

// AccountUsageEntry 表示单个账户在指定模型与通道上的最近使用时刻
type AccountUsageEntry struct {
	Account  string
	Model    string
	Channel  Channel
	LastUsed time.Time
}

// AccountUsageSeed 保存启动或换代时注入账户池的历史使用信息
type AccountUsageSeed struct {
	Entries          []AccountUsageEntry
	QuotaDayStart    time.Time
	QuotaDayRequests map[string]int64
}

// channelUseKey 是账户与通道组合的最近使用键
type channelUseKey struct {
	accountID string
	channel   Channel
}

// quotaResetLocation 是配额日重置使用的太平洋时区
var quotaResetLocation = mustLoadQuotaResetLocation()

func mustLoadQuotaResetLocation() *time.Location {
	location, err := time.LoadLocation(quotaResetTimezone)
	if err != nil {
		panic(err)
	}
	return location
}

// QuotaDayStart 返回 now 所在配额日（太平洋时间 00:00）的起始时刻
func QuotaDayStart(now time.Time) time.Time {
	local := now.In(quotaResetLocation)
	return time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, quotaResetLocation)
}

// AccountPool 按账户能力、通道与 perAccountConcurrency 并发槽位调度请求
// 锁归属：mu 保护调度表、账户运行态字段与 driveFull；fileBindMu 串行化跨账户文件名查重与绑定；
// shortQuotaObserver 使用原子指针，sessions 合并同账户并发会话检查
// 锁序：lease.operation -> account.storageMu -> fileBindMu -> account.runtimeMu -> mu
// 跨进程 runtime.lock 始终在 account.runtimeMu 内且在 mu 之外获取
type AccountPool struct {
	mu                    sync.Mutex
	accounts              []*Account
	byID                  map[string]*Account
	resources             map[string]string
	perAccountConcurrency int
	routingStrategy       string
	lastPickTime          time.Time
	lastUsed              map[string]map[channelUseKey]time.Time
	channels              []Channel
	modelChannels         map[string]Channel
	apiKeyAccounts        map[string][]string
	modelAccounts         map[string][]string
	accountOrder          map[string]int
	changed               chan struct{}
	// sessionCheck 以官网页面的方式打开 AI Studio 检查账户会话，为空时认证失败直接标记需要重新登录
	sessionCheck func(context.Context, *Account) error
	// generateContentAccounts 是被迁移到任务接口的模型改走 GenerateContent 的账户
	generateContentAccounts map[string]bool
	// buildChatAccounts 是专用于 -build 对话模型的账户，为空时不区分
	buildChatAccounts map[string]bool
	// sessions 合并同一账户并发的会话检查
	sessions singleflight.Group
	// fileBindMu 串行化文件绑定，使公开文件名的重名检查与绑定成为一步
	fileBindMu sync.Mutex
	// shortQuotaObserver 在账户收到不带详情的 429 时被调用，由运行时在后台刷新该账户的订阅状态
	shortQuotaObserver atomic.Pointer[func(string)]
	// driveFull 记录 Drive 存储空间已满的账户及其过期时间，由 mu 保护
	driveFull map[string]driveFullEntry
}

// SetShortQuotaObserver 设置账户收到不带详情的 429 时的回调，fn 为空时清除
func (p *AccountPool) SetShortQuotaObserver(fn func(string)) {
	if fn == nil {
		p.shortQuotaObserver.Store(nil)
		return
	}
	p.shortQuotaObserver.Store(&fn)
}

// AccountLease 表示账户的一个并发请求槽位或管理独占租约
// 锁归属：operation 保护 released、holds、releaseDeferred、afterRelease 与租约期持久化写回；
// proofPending、afterSend、assistantDone 与账户槽位计数由 pool.mu 保护；sessionOnce 保证单租约只做一次会话检查
// 锁序：operation -> account.storageMu -> pool.fileBindMu -> account.runtimeMu -> pool.mu
type AccountLease struct {
	pool                  *AccountPool
	account               *Account
	exclusive             bool
	authGeneration        uint64
	modelAccessGeneration uint64
	checkedAt             time.Time
	refreshRuntime        bool
	// channel 是租约本次使用的上游通道
	channel Channel
	// modelID 是模型组选号时实际选中的模型 ID
	modelID string
	// googleSearch 表示本次请求使用 Google Search，CoolingDown 检查时一并核对搜索额度冷却
	googleSearch bool
	// ignoreQuotaCooldown 表示租约在全部账户冷却时取自套餐限额或每日限额冷却中的账户，这两种冷却不阻止它发送
	ignoreQuotaCooldown bool
	// requestSize 是租约所服务请求的输入字节数
	requestSize int64
	// proofPending 表示生成租约还没有取完 proof，计入账户的 pendingProofs
	proofPending bool
	// afterSend 是受保护请求发完后在后台执行一次的函数
	afterSend func()
	// assistantDone 表示本租约的写代码助手生成已结束，账户已可接其他 -build 请求
	assistantDone bool
	operation     sync.Mutex
	released      bool
	// holds 是 Retain 尚未结束的次数，大于 0 时 Release 推迟到最后一次结束
	holds int
	// releaseDeferred 表示 Release 已被推迟
	releaseDeferred bool
	// afterRelease 是租约归还后在后台执行的函数
	afterRelease []func()
	err          error
	// sessionOnce 使同一租约内的认证失败只检查一次会话
	sessionOnce sync.Once
	// sessionErr 是本租约会话检查的结果
	sessionErr error
}

// AccountRuntimeLease 保证同一邮箱只有一个 WAA runtime
type AccountRuntimeLease struct {
	lock *flock.Flock
	once sync.Once
	err  error
}

// AccountPublishLease 保护新账户从稳定目录发布到运行时
type AccountPublishLease struct {
	account     *Account
	requestLock *flock.Flock
	runtimeLock *flock.Flock
	once        sync.Once
	err         error
}

// DefaultAccountConfig 返回新账户的最小配置，语言与时区由调用方按出口位置填写
func DefaultAccountConfig(label string) AccountConfig {
	return AccountConfig{
		Label:   strings.TrimSpace(label),
		Enabled: true,
	}
}

// NewAccountStore 创建账户目录存储，paths 支持根目录、单账户目录或 storage-state.json 路径
func NewAccountStore(paths ...string) *AccountStore {
	cleaned := make([]string, 0, len(paths))
	for _, value := range paths {
		value = strings.TrimSpace(value)
		if value != "" {
			cleaned = append(cleaned, value)
		}
	}
	return &AccountStore{paths: cleaned}
}

// Load 扫描账户目录并恢复冷却与资源粘性，无法载入的账户目录跳过并记入 Failures
func (s *AccountStore) Load() ([]*Account, error) {
	if len(s.paths) == 0 {
		return nil, fmt.Errorf("账户路径为空")
	}
	directories := make([]string, 0)
	for _, source := range s.paths {
		absolute, err := filepath.Abs(source)
		if err != nil {
			return nil, fmt.Errorf("解析账户路径 %q: %w", source, err)
		}
		info, err := os.Stat(absolute)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("读取账户路径 %q: %w", source, err)
		}
		if !info.IsDir() {
			if filepath.Base(absolute) != StorageStateName {
				return nil, fmt.Errorf("账户文件必须命名为 %s", StorageStateName)
			}
			directories = append(directories, filepath.Dir(absolute))
			continue
		}
		if fileExists(filepath.Join(absolute, StorageStateName)) || fileExists(filepath.Join(absolute, accountConfigName)) {
			directories = append(directories, absolute)
			continue
		}
		entries, err := os.ReadDir(absolute)
		if err != nil {
			return nil, fmt.Errorf("扫描账户目录 %q: %w", source, err)
		}
		for _, entry := range entries {
			if !entry.IsDir() {
				continue
			}
			if strings.HasPrefix(entry.Name(), ".account-") && strings.HasSuffix(entry.Name(), ".tmp") {
				continue
			}
			directory := filepath.Join(absolute, entry.Name())
			if fileExists(filepath.Join(directory, StorageStateName)) || fileExists(filepath.Join(directory, accountConfigName)) {
				directories = append(directories, directory)
			}
		}
	}
	sort.Strings(directories)

	type loaded struct {
		account *Account
		err     error
	}
	results := make([]loaded, len(directories))
	catalogs := newCatalogParses()
	var next atomic.Int64
	var group sync.WaitGroup
	for range min(len(directories), max(runtime.GOMAXPROCS(0), 8)) {
		group.Go(func() {
			for {
				index := int(next.Add(1)) - 1
				if index >= len(directories) {
					return
				}
				account, err := loadAccount(directories[index], catalogs)
				results[index] = loaded{account, err}
			}
		})
	}
	group.Wait()

	accounts := make([]*Account, 0, len(directories))
	ids := make(map[string]struct{}, len(directories))
	resources := make(map[string]string)
	var failures []AccountLoadFailure
	for index, directory := range directories {
		account, err := results[index].account, results[index].err
		if err != nil {
			failures = append(failures, AccountLoadFailure{ID: filepath.Base(directory), Directory: directory, Err: err})
			continue
		}
		if _, exists := ids[account.ID]; exists {
			return nil, fmt.Errorf("账户 ID 重复: %s", account.ID)
		}
		ids[account.ID] = struct{}{}
		for resourceID := range account.runtime.Resources {
			if owner, exists := resources[resourceID]; exists {
				return nil, fmt.Errorf("资源 %s 同时绑定账户 %s 和 %s", resourceID, owner, account.ID)
			}
			resources[resourceID] = account.ID
		}
		accounts = append(accounts, account)
	}
	s.failuresMu.Lock()
	s.failures = failures
	s.failuresMu.Unlock()
	return accounts, nil
}

// Create 创建并锁定以认证邮箱命名的账户目录
func (s *AccountStore) Create(accountConfig AccountConfig, state StorageState) (*Account, *AccountPublishLease, error) {
	if len(s.paths) != 1 {
		return nil, nil, fmt.Errorf("创建账户需要一个账户根目录")
	}
	if err := accountConfig.Validate(); err != nil {
		return nil, nil, err
	}
	if err := state.Validate(); err != nil {
		return nil, nil, err
	}
	root, err := filepath.Abs(s.paths[0])
	if err != nil {
		return nil, nil, fmt.Errorf("解析账户根目录: %w", err)
	}
	if err := os.MkdirAll(root, 0o755); err != nil {
		return nil, nil, fmt.Errorf("创建账户根目录: %w", err)
	}
	id, err := accountEmailID(accountConfig, state)
	if err != nil {
		return nil, nil, err
	}
	accountConfig.Label = id
	if accountConfig.AddedAt.IsZero() {
		accountConfig.AddedAt = time.Now().UTC()
	}
	directory := filepath.Join(root, id)
	if _, err := os.Stat(directory); err == nil {
		if !isStalePageCacheDirectory(directory) {
			return nil, nil, fmt.Errorf("%w: %s", ErrAccountExists, id)
		}
		if err := os.RemoveAll(directory); err != nil {
			return nil, nil, fmt.Errorf("删除账户目录: %w", err)
		}
	}
	temporary, err := os.MkdirTemp(root, ".account-*.tmp")
	if err != nil {
		return nil, nil, fmt.Errorf("创建临时账户目录: %w", err)
	}
	defer os.RemoveAll(temporary)
	if err := writeAccountConfig(filepath.Join(temporary, accountConfigName), accountConfig); err != nil {
		return nil, nil, err
	}
	if err := WriteStorageState(filepath.Join(temporary, StorageStateName), state); err != nil {
		return nil, nil, err
	}
	account, err := loadAccount(temporary, nil)
	if err != nil {
		return nil, nil, err
	}
	account.ID = id
	account.Directory = directory
	account.ConfigPath = filepath.Join(directory, accountConfigName)
	account.StoragePath = filepath.Join(directory, StorageStateName)
	account.RuntimePath = filepath.Join(directory, runtimeStateName)
	publishLease, err := acquireAccountPublishLease(account, false)
	if err != nil {
		return nil, nil, err
	}
	if err := os.Rename(temporary, directory); err != nil {
		return nil, nil, errors.Join(fmt.Errorf("保存账户目录: %w", err), publishLease.Release())
	}
	if err := validatePersistentAccountFiles(account); err != nil {
		return nil, nil, errors.Join(err, os.RemoveAll(directory), publishLease.Release())
	}
	if info, statErr := os.Stat(account.StoragePath); statErr == nil {
		account.storageStatInfo = info
	}
	return account, publishLease, nil
}

// isStalePageCacheDirectory 判断目录是否仅包含 SpiderMonkey 页面缓存或存储残留文件且不含账户数据与子目录
func isStalePageCacheDirectory(directory string) bool {
	entries, err := os.ReadDir(directory)
	if err != nil || len(entries) == 0 {
		return false
	}
	for _, entry := range entries {
		if entry.IsDir() || !isPageCacheArtifactName(entry.Name()) {
			return false
		}
	}
	return true
}

// isPageCacheArtifactName 判断文件名是否为 SpiderMonkey 页面缓存或存储文件及其原子写临时文件
func isPageCacheArtifactName(name string) bool {
	switch name {
	case pageCacheFile, pageStorageFile:
		return true
	}
	return strings.HasSuffix(name, ".tmp") && (strings.HasPrefix(name, "."+pageCacheFile+"-") || strings.HasPrefix(name, "."+pageStorageFile+"-"))
}

// Delete 删除账户目录；未持有持久化锁时先获取文件租约与 runtime 锁，账户在用时返回 ErrAccountLeased
func (s *AccountStore) Delete(account *Account) error {
	directory := account.Directory
	if _, err := os.Stat(directory); err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("读取账户目录: %w", err)
	}
	if account.persistenceLocked.Load() {
		if err := os.RemoveAll(directory); err != nil {
			return fmt.Errorf("删除账户目录: %w", err)
		}
		return nil
	}
	leaseLock, err := acquireAccountFileLease(account.StoragePath)
	if errors.Is(err, ErrAccountLeased) {
		return fmt.Errorf("%w: %s", ErrAccountLeased, account.ID)
	}
	if err != nil {
		return err
	}
	account.runtimeMu.Lock()
	runtimeLock, runtimeErr := lockRuntimeState(context.Background(), account)
	if runtimeErr != nil {
		account.runtimeMu.Unlock()
		if leaseLock != nil {
			_ = leaseLock.Unlock()
		}
		return runtimeErr
	}
	deleteErr := os.RemoveAll(directory)
	if runtimeLock != nil {
		deleteErr = errors.Join(deleteErr, runtimeLock.Unlock())
	}
	account.runtimeMu.Unlock()
	if leaseLock != nil {
		deleteErr = errors.Join(deleteErr, leaseLock.Unlock())
	}
	if deleteErr != nil {
		return fmt.Errorf("删除账户目录: %w", deleteErr)
	}
	return nil
}

// Validate 校验账户固定配置
func (c AccountConfig) Validate() error {
	if _, err := normalizeAccountEmail(c.Label); err != nil {
		return err
	}
	if strings.TrimSpace(c.Locale) == "" {
		return fmt.Errorf("账户 locale 不能为空")
	}
	if strings.TrimSpace(c.Timezone) == "" {
		return fmt.Errorf("账户 timezone 不能为空")
	}
	if c.AuthUser < 0 || c.AuthUser > 9 {
		return fmt.Errorf("账户 auth_user 无效: %d", c.AuthUser)
	}
	if utf8.RuneCountInString(strings.TrimSpace(c.Note)) > MaxAccountNoteLength {
		return fmt.Errorf("账户备注不能超过 %d 个字符", MaxAccountNoteLength)
	}
	if err := appconfig.ValidateProxy(c.Proxy); err != nil {
		return fmt.Errorf("账户 proxy 无效: %w", err)
	}
	return nil
}

// EffectiveProxy 返回账户固定代理、代理池绑定或全局代理
func (a *Account) EffectiveProxy(globalProxy string) string {
	if strings.TrimSpace(a.Config.Proxy) != "" {
		return strings.TrimSpace(a.Config.Proxy)
	}
	return a.PoolProxy(globalProxy)
}

// SetPoolProxy 设置账户加入账户池前使用的代理池绑定
func (a *Account) SetPoolProxy(proxy string) {
	if proxy = strings.TrimSpace(proxy); proxy != "" {
		a.boundProxy.Store(&proxy)
	}
}

// SavedPoolProxy 返回运行状态中保存的代理池绑定，没有时为空
func (a *Account) SavedPoolProxy() string {
	a.runtimeMu.Lock()
	defer a.runtimeMu.Unlock()
	return a.runtime.Proxy
}

// PoolProxy 返回账户的代理池绑定，未绑定时返回全局代理
func (a *Account) PoolProxy(globalProxy string) string {
	if bound := a.boundProxy.Load(); bound != nil {
		return *bound
	}
	return strings.TrimSpace(globalProxy)
}

// AcceptLanguage 返回账户 locale 对应的请求语言头，非英语账户按 Firefox 规则带 en-US 与 en 回退
func (a *Account) AcceptLanguage() string {
	locale := strings.TrimSpace(a.Config.Locale)
	if locale == "" {
		return ""
	}
	return camoufoxnative.AcceptLanguageHeader(locale)
}

// SupportsModel 判断账户实时目录是否包含模型
func (a *Account) SupportsModel(modelID string) bool {
	modelID = strings.TrimPrefix(strings.TrimSpace(modelID), "models/")
	if modelID == "" {
		return true
	}
	for _, model := range a.Models {
		if modelMatchesID(model, modelID) && modelAllowedByTier(model, a.BenefitTier) {
			return true
		}
	}
	return false
}

// SupportsMethod 判断账户模型是否声明目标方法
func (a *Account) SupportsMethod(modelID string, method string) bool {
	if strings.TrimSpace(method) == "" {
		return a.SupportsModel(modelID)
	}
	modelID = strings.TrimPrefix(strings.TrimSpace(modelID), "models/")
	for _, model := range a.Models {
		if !modelMatchesID(model, modelID) {
			continue
		}
		if !modelAllowedByTier(model, a.BenefitTier) {
			return false
		}
		for _, candidate := range model.Methods {
			if candidate == method {
				return true
			}
		}
	}
	return false
}

func accountSupportsSelection(account *Account, selection AccountSelection) bool {
	model := selection.accountModel
	if model == nil {
		modelID := strings.TrimPrefix(strings.TrimSpace(selection.ModelID), "models/")
		if modelID == "" {
			return true
		}
		for index := range account.Models {
			if modelMatchesID(account.Models[index], modelID) {
				model = &account.Models[index]
				break
			}
		}
	}
	return model != nil && (selection.anyTier || modelAllowedByTier(*model, account.BenefitTier)) &&
		(strings.TrimSpace(selection.Method) == "" || hasMethod(*model, selection.Method)) &&
		(strings.TrimSpace(selection.Capability) == "" || model.Capabilities[selection.Capability])
}

// CatalogModels 返回完整目录，每项带有启用账户可以调用的通道，本服务调用不了的模型标明原因且没有通道，按 callableFirst 排列
func (p *AccountPool) CatalogModels(models []Model) []Model {
	p.mu.Lock()
	defer p.mu.Unlock()
	catalog := make([]Model, len(models))
	for index, model := range models {
		model.Channels = nil
		if model.Unavailable = modelUnavailableReason(model); model.Unavailable == "" {
			model.Channels = p.modelChannelsLocked(model, false)
		}
		catalog[index] = model
	}
	return callableFirst(catalog)
}

// PublicModels 返回已启用通道可以提供的目录项，只因账户订阅权益不足而无法调用的模型同样列出且通道为空，本服务调用不了的模型不列出，按 callableFirst 排列
func (p *AccountPool) PublicModels(models []Model) []Model {
	p.mu.Lock()
	defer p.mu.Unlock()
	public := make([]Model, 0, len(models))
	for _, model := range models {
		if modelUnavailableReason(model) != "" {
			continue
		}
		model.Channels = p.modelChannelsLocked(model, false)
		if len(model.Channels) == 0 && len(p.modelChannelsLocked(model, true)) == 0 {
			continue
		}
		public = append(public, model)
	}
	return callableFirst(public)
}

// callableFirst 保持原顺序依次排列有通道的普通模型、agent、没有通道的普通模型与本服务调用不了的模型，没有方法的模型 Methods 为空切片而不是 nil，各出口输出 []
func callableFirst(models []Model) []Model {
	ordered := make([]Model, 0, len(models))
	var agents, restricted, unavailable []Model
	for _, model := range models {
		if model.Methods == nil {
			model.Methods = []string{}
		}
		switch {
		case model.Unavailable != "":
			unavailable = append(unavailable, model)
		case interactionRouting(model, GenerationDefaults{}, ChannelPlayground).IsAgent():
			agents = append(agents, model)
		case len(model.Channels) == 0:
			restricted = append(restricted, model)
		default:
			ordered = append(ordered, model)
		}
	}
	return append(append(append(ordered, agents...), restricted...), unavailable...)
}

// MissingModel 判断已载入的实时目录中没有该模型，请求会以 ErrModelNotFound 失败
func (p *AccountPool) MissingModel(modelID string) bool {
	trimmed := strings.TrimPrefix(strings.TrimSpace(modelID), "models/")
	if trimmed == "" {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.hasModelCatalogLocked() && !p.hasModelLocked(trimmed)
}

// CanonicalModelID 把实时目录中的模型别名换成上游接受的正式模型 ID
func (p *AccountPool) CanonicalModelID(modelID string) string {
	trimmed := strings.TrimPrefix(strings.TrimSpace(modelID), "models/")
	if trimmed == "" {
		return modelID
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	canonical := ""
	for _, account := range p.accounts {
		for _, model := range account.Models {
			if model.ID == trimmed {
				return modelID
			}
			if canonical == "" && modelMatchesID(model, trimmed) {
				canonical = model.ID
			}
		}
	}
	if canonical == "" {
		return modelID
	}
	return canonical
}

func modelMatchesID(model Model, modelID string) bool {
	if model.ID == modelID {
		return true
	}
	for _, alias := range model.CapabilityOptions["aliases"] {
		if alias == modelID {
			return true
		}
	}
	return false
}

// NewAccountPool 创建账户调度池，单账户并发槽位上限为 perAccountConcurrency（须 >= 1），默认策略为 round-robin
func NewAccountPool(accounts []*Account, perAccountConcurrency int) *AccountPool {
	p := &AccountPool{
		accounts: append([]*Account(nil), accounts...), byID: make(map[string]*Account, len(accounts)),
		resources: make(map[string]string), perAccountConcurrency: perAccountConcurrency, changed: make(chan struct{}),
		routingStrategy: "round-robin",
		lastUsed:        make(map[string]map[channelUseKey]time.Time),
	}
	for _, account := range p.accounts {
		if account.runtime.Cooldowns == nil {
			account.runtime.Cooldowns = make(map[string]CooldownState)
		}
		if account.runtime.Resources == nil {
			account.runtime.Resources = make(map[string]ResourceBinding)
		}
		if account.runtime.ModelAccess == nil {
			account.runtime.ModelAccess = make(map[string]ModelAccess)
		}
		p.byID[account.ID] = account
		for resourceID := range account.runtime.Resources {
			p.resources[resourceID] = account.ID
		}
	}
	return p
}

// Account 返回稳定 ID 对应的账户
func (p *AccountPool) Account(accountID string) (*Account, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	account := p.byID[strings.TrimSpace(accountID)]
	if account == nil {
		return nil, fmt.Errorf("%w: %s", ErrAccountNotFound, accountID)
	}
	return account, nil
}

// EffectiveProxy 在池锁内返回账户固定代理、代理池绑定或全局代理
func (p *AccountPool) EffectiveProxy(accountID string, globalProxy string) (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	account := p.byID[strings.TrimSpace(accountID)]
	if account == nil {
		return "", fmt.Errorf("%w: %s", ErrAccountNotFound, accountID)
	}
	return account.EffectiveProxy(globalProxy), nil
}

// isCurrentAccount 判断 account 是否仍为池中该 ID 当前有效的账户实例
func (p *AccountPool) isCurrentAccount(account *Account) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.byID[account.ID] == account
}

// Add 将新账户加入当前调度池
func (p *AccountPool) Add(account *Account) (resultErr error) {
	if account.ConfigPath != "" {
		if !account.persistenceLocked.Load() {
			leaseLock, err := acquireAccountFileLease(account.StoragePath)
			if errors.Is(err, ErrAccountLeased) {
				return fmt.Errorf("%w: %s", ErrAccountLeased, account.ID)
			}
			if err != nil {
				return err
			}
			defer func() {
				if leaseLock != nil {
					resultErr = errors.Join(resultErr, leaseLock.Unlock())
				}
			}()
			account.runtimeMu.Lock()
			defer account.runtimeMu.Unlock()
			runtimeLock, err := lockRuntimeState(context.Background(), account)
			if err != nil {
				return err
			}
			defer func() {
				if runtimeLock != nil {
					resultErr = errors.Join(resultErr, runtimeLock.Unlock())
				}
			}()
		}
		if err := validatePersistentAccountFiles(account); err != nil {
			return err
		}
		runtimeState, err := readRuntime(account.RuntimePath)
		if err != nil {
			return err
		}
		account.runtime = runtimeState
		account.BenefitTier = runtimeState.BenefitTier
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if _, exists := p.byID[account.ID]; exists {
		return fmt.Errorf("账户已存在: %s", account.ID)
	}
	if account.runtime.Cooldowns == nil {
		account.runtime.Cooldowns = make(map[string]CooldownState)
	}
	if account.runtime.Resources == nil {
		account.runtime.Resources = make(map[string]ResourceBinding)
	}
	if account.runtime.ModelAccess == nil {
		account.runtime.ModelAccess = make(map[string]ModelAccess)
	}
	for resourceID := range account.runtime.Resources {
		if owner, exists := p.resources[resourceID]; exists {
			return fmt.Errorf("资源 %s 已绑定账户 %s", resourceID, owner)
		}
	}
	p.accounts = append(p.accounts, account)
	p.byID[account.ID] = account
	for resourceID := range account.runtime.Resources {
		p.resources[resourceID] = account.ID
	}
	p.notifyLocked()
	return nil
}

// Remove 在账户空闲时删除持久目录并移出调度池
func (p *AccountPool) Remove(accountID string, deleteDirectory func(*Account) error) (*Account, error) {
	p.mu.Lock()
	accountID = strings.TrimSpace(accountID)
	account := p.byID[accountID]
	if account == nil {
		p.mu.Unlock()
		return nil, fmt.Errorf("%w: %s", ErrAccountNotFound, accountID)
	}
	if account.exclusive || account.exclusiveWaiters > 0 || account.active > 0 {
		p.mu.Unlock()
		return nil, fmt.Errorf("%w: %s", ErrAccountLeased, accountID)
	}
	account.exclusive = true
	p.notifyLocked()
	p.mu.Unlock()
	leaseLock, err := acquireAccountFileLease(account.StoragePath)
	if err != nil {
		p.mu.Lock()
		account.exclusive = false
		p.notifyLocked()
		p.mu.Unlock()
		if errors.Is(err, ErrAccountLeased) {
			return nil, fmt.Errorf("%w: %s", ErrAccountLeased, accountID)
		}
		return nil, err
	}
	account.runtimeMu.Lock()
	runtimeLock, err := lockRuntimeState(context.Background(), account)
	if err != nil {
		account.runtimeMu.Unlock()
		if leaseLock != nil {
			_ = leaseLock.Unlock()
		}
		p.mu.Lock()
		account.exclusive = false
		p.notifyLocked()
		p.mu.Unlock()
		return nil, err
	}
	account.persistenceLocked.Store(true)
	deleteErr := deleteDirectory(account)
	account.persistenceLocked.Store(false)
	var releaseErr error
	if runtimeLock != nil {
		releaseErr = runtimeLock.Unlock()
	}
	account.runtimeMu.Unlock()
	if leaseLock != nil {
		releaseErr = errors.Join(releaseErr, leaseLock.Unlock())
	}
	if deleteErr != nil {
		p.mu.Lock()
		account.exclusive = false
		p.notifyLocked()
		p.mu.Unlock()
		return nil, errors.Join(deleteErr, releaseErr)
	}
	p.mu.Lock()
	for resourceID, owner := range p.resources {
		if owner == accountID {
			delete(p.resources, resourceID)
		}
	}
	delete(p.byID, accountID)
	delete(p.driveFull, accountID)
	for index, candidate := range p.accounts {
		if candidate.ID == accountID {
			p.accounts = append(p.accounts[:index], p.accounts[index+1:]...)
			break
		}
	}
	p.notifyLocked()
	p.mu.Unlock()
	return account, releaseErr
}

// BeginExclusiveAccount 立即登记指定账户的独占等待者以阻挡后续新普通租约，返回完成独占获取的函数
// 调用方必须调用返回函数（或在不再等待时传已取消的 ctx 调用）以释放等待计数
func (p *AccountPool) BeginExclusiveAccount(accountID string) (func(context.Context) (*AccountLease, error), error) {
	accountID = strings.TrimSpace(accountID)
	p.mu.Lock()
	waitingAccount := p.byID[accountID]
	if waitingAccount == nil {
		p.mu.Unlock()
		return nil, fmt.Errorf("%w: %s", ErrAccountNotFound, accountID)
	}
	waitingAccount.exclusiveWaiters++
	p.notifyLocked()
	p.mu.Unlock()
	var releaseOnce sync.Once
	releaseWaiter := func() {
		releaseOnce.Do(func() {
			p.mu.Lock()
			waitingAccount.exclusiveWaiters--
			p.notifyLocked()
			p.mu.Unlock()
		})
	}
	return func(ctx context.Context) (*AccountLease, error) {
		defer releaseWaiter()
		return p.waitExclusiveAccount(ctx, accountID)
	}, nil
}

// AcquireAccount 为管理操作获取指定账户的独占租约，等待在途请求与认证刷新结束，不受调度状态与冷却限制
func (p *AccountPool) AcquireAccount(ctx context.Context, accountID string) (*AccountLease, error) {
	wait, err := p.BeginExclusiveAccount(accountID)
	if err != nil {
		return nil, err
	}
	return wait(ctx)
}

// waitExclusiveAccount 在已登记 exclusiveWaiters 的前提下等待在途请求与认证刷新结束并获取账户独占租约
func (p *AccountPool) waitExclusiveAccount(ctx context.Context, accountID string) (*AccountLease, error) {
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		p.mu.Lock()
		account := p.byID[accountID]
		if account == nil {
			p.mu.Unlock()
			return nil, fmt.Errorf("%w: %s", ErrAccountNotFound, accountID)
		}
		if !account.exclusive && account.authRefreshers == 0 && account.active == 0 {
			checkedAt := time.Now().UTC()
			leaseLock, err := acquireAccountFileLease(account.StoragePath)
			if err == nil {
				account.exclusive = true
				account.leaseLock = leaseLock
				p.mu.Unlock()
				lease := &AccountLease{
					pool: p, account: account, exclusive: true, authGeneration: account.authGeneration,
					modelAccessGeneration: account.modelAccessGeneration, checkedAt: checkedAt,
				}
				if err := p.refreshAccountRuntime(ctx, account); err != nil {
					releaseErr := lease.Release()
					if errors.Is(err, ErrAccountNotFound) {
						p.markStaleAccountUnavailable(account)
					}
					return nil, errors.Join(err, releaseErr)
				}
				p.mu.Lock()
				lease.modelAccessGeneration = account.modelAccessGeneration
				p.mu.Unlock()
				return lease, nil
			}
			if !errors.Is(err, ErrAccountLeased) {
				p.mu.Unlock()
				return nil, err
			}
		}
		changed := p.changed
		p.mu.Unlock()

		timer := time.NewTimer(externalLeasePoll)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-changed:
			timer.Stop()
		case <-timer.C:
		}
	}
}

// AcquireFor 按模型、方法、账户或资源粘性获取账户并发槽位，无空闲槽位或冷却中时阻塞等待至可用或 ctx 取消
func (p *AccountPool) AcquireFor(ctx context.Context, selection AccountSelection) (*AccountLease, error) {
	selection = p.ScopedSelection(ctx, selection)
	if selection.ResourceID != "" {
		if err := p.refreshSelectionResource(ctx, selection); err != nil {
			return nil, err
		}
	}
	refreshedCandidates := false
	for {
		p.mu.Lock()
		if err := p.validateSelectionLocked(selection); err != nil {
			p.mu.Unlock()
			return nil, err
		}
		lease, earliest, waitable, err := p.tryAcquireLocked(selection, time.Now())
		if err != nil {
			p.mu.Unlock()
			return nil, err
		}
		if lease != nil {
			p.mu.Unlock()
			eligible, refreshErr := p.refreshAndValidateLease(ctx, lease, selection)
			if refreshErr != nil {
				releaseErr := lease.Release()
				if errors.Is(refreshErr, ErrAccountNotFound) {
					p.markStaleAccountUnavailable(lease.account)
					if selection.AccountID == "" && selection.ResourceID == "" {
						if releaseErr != nil {
							return nil, releaseErr
						}
						continue
					}
				}
				return nil, errors.Join(refreshErr, releaseErr)
			}
			if eligible {
				return lease, nil
			}
			if err := lease.Release(); err != nil {
				return nil, err
			}
			continue
		}
		if !refreshedCandidates && (!waitable || !earliest.IsZero()) {
			p.mu.Unlock()
			if err := p.refreshSelectionRuntimes(ctx, selection); err != nil {
				return nil, err
			}
			refreshedCandidates = true
			continue
		}
		if !waitable {
			err := p.noEligibleErrorLocked(selection)
			p.mu.Unlock()
			return nil, err
		}
		changed := p.changed
		p.mu.Unlock()

		if earliest.IsZero() {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-changed:
			}
			continue
		}
		delay := time.Until(earliest)
		if delay <= 0 {
			continue
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-changed:
			timer.Stop()
		case <-timer.C:
		}
	}
}

// resourceOwners 返回持有已绑定资源的账户
func (p *AccountPool) resourceOwners() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	var owners []string
	for _, owner := range p.resources {
		if !slices.Contains(owners, owner) {
			owners = append(owners, owner)
		}
	}
	return owners
}

// TryAcquireFor 非阻塞尝试获取账户并发槽位，返回的 bool 表示当前是否存在可等待的合格候选账户
func (p *AccountPool) TryAcquireFor(ctx context.Context, selection AccountSelection) (*AccountLease, bool, error) {
	selection = p.ScopedSelection(ctx, selection)
	if selection.ResourceID != "" {
		if err := p.refreshSelectionResource(ctx, selection); err != nil {
			return nil, false, err
		}
	}
	refreshedCandidates := false
	for {
		p.mu.Lock()
		if err := p.validateSelectionLocked(selection); err != nil {
			p.mu.Unlock()
			return nil, false, err
		}
		lease, earliest, waitable, err := p.tryAcquireLocked(selection, time.Now())
		p.mu.Unlock()
		if err != nil {
			return nil, waitable, err
		}
		if lease == nil && !refreshedCandidates && (!waitable || !earliest.IsZero()) {
			if err := p.refreshSelectionRuntimes(ctx, selection); err != nil {
				return nil, false, err
			}
			refreshedCandidates = true
			continue
		}
		if lease == nil {
			return lease, waitable, err
		}
		eligible, refreshErr := p.refreshAndValidateLease(ctx, lease, selection)
		if refreshErr != nil {
			releaseErr := lease.Release()
			if errors.Is(refreshErr, ErrAccountNotFound) {
				p.markStaleAccountUnavailable(lease.account)
				if selection.AccountID == "" && selection.ResourceID == "" {
					if releaseErr != nil {
						return nil, false, releaseErr
					}
					continue
				}
			}
			return nil, false, errors.Join(refreshErr, releaseErr)
		}
		if eligible {
			return lease, waitable, nil
		}
		if err := lease.Release(); err != nil {
			return nil, false, err
		}
	}
}

func (p *AccountPool) refreshAndValidateLease(
	ctx context.Context,
	lease *AccountLease,
	selection AccountSelection,
) (bool, error) {
	if lease.refreshRuntime {
		if err := p.refreshAccountRuntime(ctx, lease.account); err != nil {
			return false, err
		}
		lease.refreshRuntime = false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	account := lease.account
	if p.byID[account.ID] != account {
		return false, ErrNoEligibleAccount
	}
	lease.modelAccessGeneration = account.modelAccessGeneration
	if resourceID := strings.TrimSpace(selection.ResourceID); resourceID != "" {
		if owner, exists := p.resources[resourceID]; !exists || owner != account.ID {
			return false, ErrResourceNotFound
		}
	}
	if len(selection.Models) > 0 {
		var matched AccountSelection
		found := false
		for _, opt := range selectionOptions(selection) {
			if opt.ModelID == lease.modelID {
				matched = opt
				found = true
				break
			}
		}
		if !found || !p.modelAllowedForAccountLocked(account, matched) || !p.channelSupportsLocked(account, lease.Channel(), matched) {
			return false, nil
		}
		// 模型组下文件绑定只固定账户，不跳过该账户内的成员冷却判断
		if !selection.anyState {
			if _, active := selectionCooldown(account, lease.CooldownScope(selectionAccessScope(matched)), matched, time.Now()); active {
				return false, nil
			}
		}
		return true, nil
	}
	if selection.ModelID != "" && !p.channelSupportsLocked(account, lease.Channel(), selection) {
		return false, nil
	}
	if selection.ResourceID == "" && !selection.anyState {
		if _, active := selectionCooldown(account, lease.CooldownScope(selectionAccessScope(selection)), selection, time.Now()); active {
			return false, nil
		}
	}
	return true, nil
}

// NoEligibleError 返回列出候选账户不可调度原因的无账户错误
func (p *AccountPool) NoEligibleError(selection AccountSelection) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.noEligibleErrorLocked(selection)
}

func (p *AccountPool) noEligibleErrorLocked(selection AccountSelection) error {
	if len(p.accounts) == 0 {
		return errNoAccounts
	}
	var scope []string
	var bound bool
	if len(selection.Models) == 0 {
		selection.ModelID = strings.TrimPrefix(strings.TrimSpace(selection.ModelID), "models/")
		scope, bound = p.modelScopeLocked(selection.ModelID)
		if err := p.scopedModelAccessErrorLocked(selection, scope, bound); err != nil {
			return err
		}
	}
	var reasons []string
	var states []AccountState
	for _, account := range p.accounts {
		if account.Config.Enabled && account.State == AccountReady || bound && !slices.Contains(scope, account.ID) {
			continue
		}
		if (len(selection.Models) > 0 || selection.ModelID != "") && !p.accountSupportsAnyChannelLocked(account, selection) {
			continue
		}
		reasons = append(reasons, accountStateReason(account))
		state := account.State
		if !account.Config.Enabled {
			state = AccountDisabled
		}
		states = append(states, state)
	}
	if len(reasons) == 0 && bound {
		return fmt.Errorf("%w：模型 %s 绑定的账户都无法调用", ErrNoEligibleAccount, selection.ModelID)
	}
	if len(reasons) == 0 {
		return ErrNoEligibleAccount
	}
	return &AccountsNotReadyError{Reasons: reasons, States: states}
}

// scopedModelAccessErrorLocked 返回请求限定的账户（按请求指定、key 绑定或模型绑定）只因权益不足而无法调用模型时写明账户与所需权益的错误
func (p *AccountPool) scopedModelAccessErrorLocked(selection AccountSelection, scope []string, bound bool) error {
	pinned := strings.TrimSpace(selection.AccountID)
	if selection.ModelID == "" || pinned == "" && selection.AllowedAccountIDs == nil && !bound {
		return nil
	}
	anyTier := selection
	anyTier.anyTier = true
	var accounts []string
	var modes []int64
	for _, account := range p.accounts {
		if !account.Config.Enabled || pinned != "" && account.ID != pinned || bound && !slices.Contains(scope, account.ID) ||
			selection.AllowedAccountIDs != nil && !slices.Contains(selection.AllowedAccountIDs, account.ID) {
			continue
		}
		if p.accountSupportsAnyChannelLocked(account, selection) {
			return nil
		}
		if !p.accountSupportsAnyChannelLocked(account, anyTier) {
			continue
		}
		accounts = append(accounts, account.ID)
		for _, model := range account.Models {
			if modelMatchesID(model, selection.ModelID) {
				modes = unionInt64(modes, model.AccessModes)
			}
		}
	}
	if len(accounts) == 0 {
		return nil
	}
	return &ModelAccessError{Model: selection.ModelID, AccessModes: modes, Accounts: accounts}
}

func (p *AccountPool) markStaleAccountUnavailable(account *Account) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.byID[account.ID] == account {
		account.State = AccountUnavailable
		account.stateMessage = ErrAccountNotFound.Error()
		for resourceID, owner := range p.resources {
			if owner == account.ID {
				delete(p.resources, resourceID)
			}
		}
		clear(account.runtime.Resources)
		p.notifyLocked()
	}
}

func (p *AccountPool) validateSelectionLocked(selection AccountSelection) error {
	if len(selection.Models) > 0 {
		var firstErr error
		for _, opt := range selectionOptions(selection) {
			if opt.AccountID == "" && opt.ResourceID == "" {
				if scope, bound := p.modelScopeLocked(opt.ModelID); bound {
					opt.AllowedAccountIDs = narrowedAccounts(opt.AllowedAccountIDs, scope)
				}
			}
			err := p.validateSelectionLocked(opt)
			if err == nil {
				return nil
			}
			if firstErr == nil {
				firstErr = err
			}
		}
		return firstErr
	}
	modelID := strings.TrimPrefix(strings.TrimSpace(selection.ModelID), "models/")
	if modelID == "" {
		return nil
	}
	if !p.hasModelCatalogLocked() {
		return ErrNoEligibleAccount
	}
	if !p.hasModelLocked(modelID) {
		return fmt.Errorf("%w: %s", ErrModelNotFound, modelID)
	}
	if selection.Method != "" && !p.hasModelMethodLocked(modelID, selection.Method) {
		return &modelMethodError{Model: modelID, Method: selection.Method}
	}
	if selection.Capability != "" && !p.hasModelCapabilityLocked(modelID, selection.Capability) {
		return fmt.Errorf("%w: 模型 %s 不支持 %s", ErrModelNotFound, modelID, selection.Capability)
	}
	if limited, ok := p.modelChannels[modelID]; ok && limited != ChannelPlayground && selection.Method == "generateContent" &&
		(strings.TrimSpace(selection.ResourceID) != "" || selection.PlaygroundOnly) {
		return fmt.Errorf("%w: 模型 %s 限定使用 %s 通道，此请求含文件引用或只有 Playground 支持的参数，只能经 Playground 发送", ErrInvalidArgument, modelID, limited)
	}
	return p.modelAccessErrorLocked(selection)
}

// modelAccessErrorLocked 返回只因启用账户权益不足而无法调用模型时的错误
func (p *AccountPool) modelAccessErrorLocked(selection AccountSelection) error {
	if p.enabledAccountSupportsLocked(selection) {
		return nil
	}
	selection.anyTier = true
	if !p.enabledAccountSupportsLocked(selection) {
		return nil
	}
	modelID := strings.TrimPrefix(strings.TrimSpace(selection.ModelID), "models/")
	var modes []int64
	for _, account := range p.accounts {
		for _, model := range account.Models {
			if modelMatchesID(model, modelID) {
				modes = unionInt64(modes, model.AccessModes)
			}
		}
	}
	return &ModelAccessError{Model: modelID, AccessModes: modes}
}

func (p *AccountPool) enabledAccountSupportsLocked(selection AccountSelection) bool {
	for _, account := range p.accounts {
		if account.Config.Enabled && p.accountSupportsAnyChannelLocked(account, selection) {
			return true
		}
	}
	return false
}

// AcquireResource 获取创建资源的固定账户
func (p *AccountPool) AcquireResource(ctx context.Context, resourceID string) (*AccountLease, error) {
	return p.AcquireFor(ctx, AccountSelection{ResourceID: resourceID})
}

// Account 返回当前租约持有的账户
func (l *AccountLease) Account() *Account {
	return l.account
}

// GoogleSearch 返回本次租约选中的请求是否启用了 Google 搜索
func (l *AccountLease) GoogleSearch() bool {
	return l != nil && l.googleSearch
}

// ModelID 返回本次租约选中的模型 ID，未指定模型或租约为空时返回空
func (l *AccountLease) ModelID() string {
	if l == nil {
		return ""
	}
	return l.modelID
}

// BenefitTier 返回账户当前的权益档位
func (l *AccountLease) BenefitTier() BenefitTier {
	l.pool.mu.Lock()
	defer l.pool.mu.Unlock()
	return l.account.BenefitTier
}

// ModelAccessGeneration 返回租约开始时的模型资格目录版本号
func (l *AccountLease) ModelAccessGeneration() uint64 {
	return l.modelAccessGeneration
}

// CheckedAt 返回当前账户请求取得租约的时间
func (l *AccountLease) CheckedAt() time.Time {
	return l.checkedAt
}

// MarkAuthenticationValid 保存当前租约确认的认证成功状态
func (l *AccountLease) MarkAuthenticationValid() error {
	return l.markAuthenticationStateAt(false, "", l.CheckedAt())
}

// ConfirmAuthenticationFailure 在官网页面确认账户会话失效时保存 cause 对应的认证失败状态，会话有效时账户状态不变
func (l *AccountLease) ConfirmAuthenticationFailure(ctx context.Context, cause error) error {
	return l.confirmAuthenticationFailureAt(ctx, cause, l.CheckedAt())
}

// markAuthenticationValidAt 保存长连接中指定轮次的认证成功状态
func (l *AccountLease) markAuthenticationValidAt(checkedAt time.Time) error {
	return l.markAuthenticationStateAt(false, "", checkedAt)
}

// confirmAuthenticationFailureAt 在账户会话失效时保存长连接中指定轮次的认证失败状态，会话检查被转到 Google 受限页时把账户标为服务受限
func (l *AccountLease) confirmAuthenticationFailureAt(ctx context.Context, cause error, checkedAt time.Time) error {
	l.pool.mu.Lock()
	check := l.pool.sessionCheck
	l.pool.mu.Unlock()
	if check != nil && !errors.Is(cause, camoufoxnative.ErrAuthenticationRequired) {
		l.sessionOnce.Do(func() {
			_, l.sessionErr, _ = l.pool.sessions.Do(l.account.ID, func() (any, error) {
				err := check(ctx, l.account)
				if err != nil && !errors.Is(err, camoufoxnative.ErrAuthenticationRequired) {
					slog.Warn("账户会话检查失败", "account", l.account.ID, "error", err)
				}
				return nil, err
			})
		})
		if denial := RestrictionDenial(l.sessionErr); denial != nil {
			return l.pool.MarkRestricted(l.account.ID, denial)
		}
		if !errors.Is(l.sessionErr, camoufoxnative.ErrAuthenticationRequired) {
			return nil
		}
	}
	return l.markAuthenticationStateAt(true, cause.Error(), checkedAt)
}

// CoolingDown 返回租约账户当前是否处于全局或指定模型的冷却
func (l *AccountLease) CoolingDown(modelID string) bool {
	scope := l.CooldownScope(strings.TrimPrefix(strings.TrimSpace(modelID), "models/"))
	l.pool.mu.Lock()
	defer l.pool.mu.Unlock()
	account := l.pool.byID[l.account.ID]
	if account == nil {
		return false
	}
	_, active := selectionCooldown(account, scope, AccountSelection{IgnoreQuotaCooldown: l.ignoreQuotaCooldown, RequestSize: l.requestSize, GoogleSearch: l.googleSearch}, time.Now())
	return active
}

// AccountCooldownUntil 返回账户当前全局或指定模型冷却的结束时刻，未冷却时返回零值
func (p *AccountPool) AccountCooldownUntil(accountID string, modelID string) time.Time {
	p.mu.Lock()
	defer p.mu.Unlock()
	account := p.byID[strings.TrimSpace(accountID)]
	if account == nil {
		return time.Time{}
	}
	state, active := accountCooldown(account, strings.TrimPrefix(strings.TrimSpace(modelID), "models/"), time.Now())
	if !active {
		return time.Time{}
	}
	return state.Until
}

// markAuthenticationStateAt 写回指定顺序时间的账户认证状态
func (l *AccountLease) markAuthenticationStateAt(required bool, reason string, checkedAt time.Time) error {
	l.operation.Lock()
	authGeneration := l.authGeneration
	l.operation.Unlock()
	l.pool.mu.Lock()
	defer l.pool.mu.Unlock()
	if l.pool.byID[l.account.ID] != l.account || authGeneration != l.account.authGeneration ||
		checkedAt.Before(l.account.authCheckedAt) {
		return nil
	}
	l.account.authCheckedAt = checkedAt
	if !l.account.Config.Enabled {
		l.account.State = AccountDisabled
	} else if required {
		l.account.State = AccountAuthRequired
	} else if l.account.State == AccountAuthRequired {
		l.account.State = AccountReady
	}
	if required {
		l.account.stateMessage = strings.TrimSpace(reason)
	} else if l.account.State == AccountReady {
		l.account.stateMessage = ""
	}
	l.pool.notifyLocked()
	return nil
}

// ModelAccessGeneration 返回账户当前模型资格目录版本号
func (p *AccountPool) ModelAccessGeneration(accountID string) uint64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	account := p.byID[strings.TrimSpace(accountID)]
	if account == nil {
		return 0
	}
	return account.modelAccessGeneration
}

// SaveStorageState 在租约内原子写回认证状态
func (l *AccountLease) SaveStorageState(state StorageState) error {
	l.operation.Lock()
	defer l.operation.Unlock()
	if l.released {
		return fmt.Errorf("账户租约已释放")
	}
	l.account.storageMu.Lock()
	defer l.account.storageMu.Unlock()
	return l.commitStorageState(state)
}

// commitStorageState 原子写回认证状态并递增认证版本号，调用方持有 operation 与账户的 storageMu
func (l *AccountLease) commitStorageState(state StorageState) error {
	if err := WriteStorageState(l.account.StoragePath, state); err != nil {
		return err
	}
	info, _ := os.Stat(l.account.StoragePath)
	l.pool.mu.Lock()
	l.account.StorageState = state
	l.account.storageStatInfo = info
	l.account.authGeneration++
	l.authGeneration = l.account.authGeneration
	l.account.authCheckedAt = time.Time{}
	l.pool.mu.Unlock()
	return nil
}

// AuthGeneration 返回账户当前的认证版本号
func (l *AccountLease) AuthGeneration() uint64 {
	l.pool.mu.Lock()
	defer l.pool.mu.Unlock()
	return l.account.authGeneration
}

// StorageState 返回池内缓存的账户认证状态副本
func (l *AccountLease) StorageState() StorageState {
	l.pool.mu.Lock()
	defer l.pool.mu.Unlock()
	return l.account.StorageState
}

// CachedStorageState 在磁盘 storage-state.json 未变化时返回内存缓存，磁盘变化或尚未缓存时从磁盘重新加载，不等后台的 Cookie 写回
func (l *AccountLease) CachedStorageState() (StorageState, error) {
	l.operation.Lock()
	defer l.operation.Unlock()
	if l.released {
		return StorageState{}, fmt.Errorf("账户租约已释放")
	}
	return l.pool.cachedStorageState(l.account)
}

// WaitForAuthRefresh 等待其他正常请求释放，或等到 generation 之后已经提交的新认证；等待 Worker 启动占位的租约不算正常请求
func (l *AccountLease) WaitForAuthRefresh(ctx context.Context, generation uint64) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		l.pool.mu.Lock()
		ready := l.exclusive || generation != l.account.authGeneration || l.account.active <= l.account.authRefreshers+l.account.openingWaiters
		changed := l.pool.changed
		l.pool.mu.Unlock()
		if ready {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-changed:
		}
	}
}

// BeginOpeningWait 把租约标记为等待 Worker 启动占位，返回的函数在等待结束后撤销标记
func (l *AccountLease) BeginOpeningWait() func() {
	l.pool.mu.Lock()
	l.account.openingWaiters++
	l.pool.notifyLocked()
	l.pool.mu.Unlock()
	return func() {
		l.pool.mu.Lock()
		l.account.openingWaiters--
		l.pool.notifyLocked()
		l.pool.mu.Unlock()
	}
}

// RefreshStorageState 为 generation 下失效的认证提交一次新认证，generation 之后已有提交时直接复用；prepareCommit 在写入新认证前执行
func (l *AccountLease) RefreshStorageState(
	generation uint64,
	update func(*StorageState) error,
	prepareCommit func() error,
) error {
	return l.atGeneration(generation, func() error {
		state, err := LoadStorageState(l.account.StoragePath)
		if err != nil {
			return err
		}
		if err := update(&state); err != nil {
			return err
		}
		if err := prepareCommit(); err != nil {
			return err
		}
		return l.commitStorageState(state)
	})
}

// atGeneration 在认证版本号仍为 generation 时独占执行 apply，已有更新的版本时直接沿用
func (l *AccountLease) atGeneration(generation uint64, apply func() error) error {
	l.pool.WaitCookieSaves(l.account.ID)
	l.operation.Lock()
	defer l.operation.Unlock()
	if l.released {
		return fmt.Errorf("账户租约已释放")
	}
	l.account.storageMu.Lock()
	defer l.account.storageMu.Unlock()
	l.pool.mu.Lock()
	currentGeneration := l.account.authGeneration
	l.pool.mu.Unlock()
	if generation != currentGeneration {
		l.authGeneration = currentGeneration
		return nil
	}
	return apply()
}

// RecoverRuntime 在 generation 未变时执行 recover 并递增认证版本号，使同时等待恢复的同账户请求结束等待并复用恢复后的运行时
func (l *AccountLease) RecoverRuntime(generation uint64, recover func() error) error {
	return l.atGeneration(generation, func() error {
		if err := recover(); err != nil {
			return err
		}
		l.pool.mu.Lock()
		defer l.pool.mu.Unlock()
		l.account.authGeneration++
		l.authGeneration = l.account.authGeneration
		l.account.authCheckedAt = time.Time{}
		l.pool.notifyLocked()
		return nil
	})
}

// BeginAuthRefresh 进入账户认证刷新阶段并阻止分配新的普通槽位，返回退出函数
// 租约已释放或账户处于管理独占时返回 false；依据见 docs/protocol.md「2. SAPISID、Chrome DBSC、Cookie 与账户状态」
func (l *AccountLease) BeginAuthRefresh() (func(), bool) {
	l.operation.Lock()
	defer l.operation.Unlock()
	l.pool.mu.Lock()
	if l.released {
		l.pool.mu.Unlock()
		return nil, false
	}
	if l.exclusive {
		l.pool.mu.Unlock()
		return func() {}, true
	}
	if l.account.exclusive {
		l.pool.mu.Unlock()
		return nil, false
	}
	l.account.authRefreshers++
	l.pool.notifyLocked()
	l.pool.mu.Unlock()
	return func() {
		l.pool.mu.Lock()
		l.account.authRefreshers--
		l.pool.notifyLocked()
		l.pool.mu.Unlock()
	}, true
}

// SaveConfig 在租约内原子写回账户固定配置
func (l *AccountLease) SaveConfig(value AccountConfig) error {
	l.operation.Lock()
	defer l.operation.Unlock()
	if l.released {
		return fmt.Errorf("账户租约已释放")
	}
	l.account.storageMu.Lock()
	defer l.account.storageMu.Unlock()
	if value.AddedAt.IsZero() {
		value.AddedAt = l.account.Config.AddedAt
	}
	if err := writeAccountConfig(l.account.ConfigPath, value); err != nil {
		return err
	}
	l.pool.mu.Lock()
	defer l.pool.mu.Unlock()
	l.pool.applyConfigLocked(l.account, value)
	return nil
}

func (p *AccountPool) applyConfigLocked(account *Account, value AccountConfig) {
	account.Config = value
	if !value.AddedAt.IsZero() {
		account.AddedAt = value.AddedAt
	}
	p.applyEnabledLocked(account)
}

// applyEnabledLocked 按启用状态调整账户状态
func (p *AccountPool) applyEnabledLocked(account *Account) {
	if !account.Config.Enabled {
		account.State = AccountDisabled
		account.stateMessage = ""
	} else if account.State == AccountDisabled {
		account.State = initialAccountState(account.Config, account.StorageState, account.runtime)
		account.stateMessage = account.runtime.Restricted
	}
	p.notifyLocked()
}

// updateAccountConfig 在账户存储锁内按 mutate 改写账户配置并写回磁盘，成功后在池锁内调用 applyLocked 更新内存中的配置
func (p *AccountPool) updateAccountConfig(accountID string, mutate func(*AccountConfig) error, applyLocked func(*Account)) (*Account, error) {
	accountID = strings.TrimSpace(accountID)
	p.mu.Lock()
	account := p.byID[accountID]
	p.mu.Unlock()
	if account == nil {
		return nil, fmt.Errorf("%w: %s", ErrAccountNotFound, accountID)
	}
	account.storageMu.Lock()
	defer account.storageMu.Unlock()
	p.mu.Lock()
	value := account.Config
	p.mu.Unlock()
	if err := mutate(&value); err != nil {
		return nil, err
	}
	if err := writeAccountConfig(account.ConfigPath, value); err != nil {
		return nil, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	applyLocked(account)
	return account, nil
}

// SetNote 写回账户备注并立即生效，不等待账户上的在途请求
func (p *AccountPool) SetNote(accountID string, note string) (*Account, error) {
	note = strings.TrimSpace(note)
	return p.updateAccountConfig(accountID, func(cfg *AccountConfig) error {
		cfg.Note = note
		return cfg.Validate()
	}, func(account *Account) {
		account.Config.Note = note
	})
}

// SetEnabled 写回账户启用状态并立即生效，不等待账户上的在途请求
func (p *AccountPool) SetEnabled(accountID string, enabled bool) (*Account, error) {
	return p.updateAccountConfig(accountID, func(cfg *AccountConfig) error {
		cfg.Enabled = enabled
		return nil
	}, func(account *Account) {
		account.Config.Enabled = enabled
		p.applyEnabledLocked(account)
	})
}

// SetTransition 记录停用收尾、目录同步或账户保存进行到的步骤，operation 为空表示结束
func (p *AccountPool) SetTransition(accountID string, operation AccountTransition, step AccountStep) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if account := p.byID[strings.TrimSpace(accountID)]; account != nil {
		p.setProgressLocked(&account.transition, accountProgress{operation: operation, step: step})
	}
}

// SetRefreshStep 记录立即刷新进入第 index 步 step，共 total 步，step 为空表示刷新结束
func (p *AccountPool) SetRefreshStep(accountID string, step AccountStep, index, total int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if account := p.byID[strings.TrimSpace(accountID)]; account != nil {
		next := accountProgress{step: step, index: index, total: total}
		if step != "" {
			next.operation = AccountRefreshing
		}
		p.setProgressLocked(&account.refresh, next)
	}
}

// setProgressLocked 在操作或步骤变化时记下新进度与进入时刻并通知账户池的订阅者
func (p *AccountPool) setProgressLocked(current *accountProgress, next accountProgress) {
	if current.operation == next.operation && current.step == next.step {
		return
	}
	next.since = time.Now()
	*current = next
	p.notifyLocked()
}

// ReloadStorageState 重新读取账户的认证状态
func (p *AccountPool) ReloadStorageState(accountID string) (StorageState, error) {
	state, _, err := p.ReloadStorageStateWithGeneration(accountID)
	return state, err
}

// ReloadStorageStateWithGeneration 重新读取账户认证状态并原子返回对应的认证版本号
func (p *AccountPool) ReloadStorageStateWithGeneration(accountID string) (StorageState, uint64, error) {
	account, err := p.Account(accountID)
	if err != nil {
		return StorageState{}, 0, err
	}
	p.WaitCookieSaves(account.ID)
	return p.reloadStorageStateWithGeneration(account)
}

// storageStatMatches 报告当前磁盘文件与已缓存元数据是否指向同一未变更文件（含 inode/FileIndex、大小与修改时间）
func storageStatMatches(cached, current os.FileInfo) bool {
	return cached != nil && current != nil &&
		os.SameFile(cached, current) &&
		current.Size() == cached.Size() &&
		current.ModTime().Equal(cached.ModTime())
}

// cachedStorageState 在磁盘 storage-state.json 未变化时返回内存状态，否则经存储锁重读磁盘并同步缓存
func (p *AccountPool) cachedStorageState(account *Account) (StorageState, error) {
	if account.StoragePath == "" {
		p.mu.Lock()
		state := account.StorageState
		p.mu.Unlock()
		return state, nil
	}
	if info, err := os.Stat(account.StoragePath); err == nil {
		p.mu.Lock()
		if storageStatMatches(account.storageStatInfo, info) {
			state := account.StorageState
			p.mu.Unlock()
			return state, nil
		}
		p.mu.Unlock()
	}
	return p.reloadStorageState(account)
}

// reloadStorageState 在账户存储锁内从磁盘读取认证状态并同步到池内缓存；磁盘文件仍与缓存一致时保留内存状态（避免丢弃节流期未落盘的 SIDCC）
func (p *AccountPool) reloadStorageState(account *Account) (StorageState, error) {
	state, _, err := p.reloadStorageStateWithGeneration(account)
	return state, err
}

// reloadStorageStateWithGeneration 在账户存储锁内按磁盘变更同步缓存并在同一次池锁内返回状态与认证版本号
func (p *AccountPool) reloadStorageStateWithGeneration(account *Account) (StorageState, uint64, error) {
	account.storageMu.Lock()
	defer account.storageMu.Unlock()
	info, statErr := os.Stat(account.StoragePath)
	if statErr == nil {
		p.mu.Lock()
		if storageStatMatches(account.storageStatInfo, info) {
			state := account.StorageState
			generation := account.authGeneration
			p.mu.Unlock()
			return state, generation, nil
		}
		p.mu.Unlock()
	}
	state, err := LoadStorageState(account.StoragePath)
	if err != nil {
		return StorageState{}, 0, err
	}
	if statErr != nil {
		info = nil
	}
	p.mu.Lock()
	account.StorageState = state
	account.storageStatInfo = info
	generation := account.authGeneration
	p.mu.Unlock()
	return state, generation, nil
}

// ReloadStorageState 在后台的 Cookie 写回完成后重新读取租约内的认证状态
func (l *AccountLease) ReloadStorageState() (StorageState, error) {
	l.pool.WaitCookieSaves(l.account.ID)
	l.operation.Lock()
	defer l.operation.Unlock()
	if l.released {
		return StorageState{}, fmt.Errorf("账户租约已释放")
	}
	return l.pool.reloadStorageState(l.account)
}

// ReplaceCookies 以固定指纹浏览器当前 Cookie 替换账户持久状态
// 仅轮换 Cookie 变化且距上次落盘不足 rotatingCookieWriteInterval（30s）时跳过写盘
// 租约认证代次落后，或磁盘仍有有效签名 Cookie 而新 Cookie 缺失时跳过覆写
// 依据见 docs/protocol.md「2. SAPISID、Chrome DBSC、Cookie 与账户状态」
func (l *AccountLease) ReplaceCookies(cookies []StateCookie) error {
	if len(cookies) == 0 {
		return nil
	}
	l.operation.Lock()
	defer l.operation.Unlock()
	if l.released {
		return fmt.Errorf("账户租约已释放")
	}
	return l.pool.replaceCookies(l.account, l.authGeneration, cookies)
}

// CookieSaveWait 是读取最新账户 Cookie 与关闭 Worker 前等后台写回完成的上限，长于文件被占用时的重试
// 约束：续签在持有 storageMu 时关闭旧 Worker，写回等的是同一把锁，因此等待必须有上限
const CookieSaveWait = 3 * time.Second

// SaveCookies 在后台把 read 读出的 Cookie 写回租约所属账户，规则见 AccountPool.SaveCookies，取得租约之后账户重新登录过时丢弃
func (l *AccountLease) SaveCookies(read func() (StorageState, error)) {
	l.operation.Lock()
	generation := l.authGeneration
	l.operation.Unlock()
	l.pool.SaveCookies(l.account.ID, generation, read)
}

// SaveCookies 在后台把 read 读出的 Cookie 写回账户，规则见 ReplaceCookiesForGeneration，失败时记日志
// 同一账户的写回依次进行，进行期间再次要求时写完后只再写最后一次；read 在轮到写回时才读，旧 Cookie 不会盖掉新的
func (p *AccountPool) SaveCookies(accountID string, generation uint64, read func() (StorageState, error)) {
	save := func() error {
		state, err := read()
		if err != nil {
			return err
		}
		return p.ReplaceCookiesForGeneration(accountID, generation, state.Cookies)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	account := p.byID[accountID]
	if account == nil {
		return
	}
	if account.cookieSaving != nil {
		account.nextCookieSave = save
		return
	}
	saving := make(chan struct{})
	account.cookieSaving = saving
	go func() {
		defer close(saving)
		for save != nil {
			if err := save(); err != nil {
				slog.Warn("页面 Cookie 写回失败", "account", accountID, "error", err)
			}
			p.mu.Lock()
			if save, account.nextCookieSave = account.nextCookieSave, nil; save == nil {
				account.cookieSaving = nil
			}
			p.mu.Unlock()
		}
	}()
}

// WaitCookieSaves 等账户正在后台进行的 Cookie 写回完成，最多 CookieSaveWait
func (p *AccountPool) WaitCookieSaves(accountID string) {
	p.mu.Lock()
	account := p.byID[accountID]
	if account == nil || account.cookieSaving == nil {
		p.mu.Unlock()
		return
	}
	saving := account.cookieSaving
	p.mu.Unlock()
	select {
	case <-saving:
	case <-time.After(CookieSaveWait):
	}
}

// ReplaceCookiesForGeneration 与租约的 ReplaceCookies 相同，用于在没有租约时写回浏览器中变化的 Cookie，认证版本号已不是 generation 时丢弃
func (p *AccountPool) ReplaceCookiesForGeneration(accountID string, generation uint64, cookies []StateCookie) error {
	p.mu.Lock()
	account := p.byID[accountID]
	p.mu.Unlock()
	if account == nil || len(cookies) == 0 {
		return nil
	}
	return p.replaceCookies(account, generation, cookies)
}

// replaceCookies 在 storageMu 内以 cookies 替换账户持久状态中的 Cookie，规则见 AccountLease.ReplaceCookies
// 先更新内存再写盘，写盘失败时之后的读取仍为新 Cookie
func (p *AccountPool) replaceCookies(account *Account, generation uint64, cookies []StateCookie) error {
	account.storageMu.Lock()
	defer account.storageMu.Unlock()
	p.mu.Lock()
	stale := p.byID[account.ID] != account || generation != account.authGeneration
	cachedState := account.StorageState
	cachedInfo := account.storageStatInfo
	p.mu.Unlock()
	if stale {
		return nil
	}
	info, statErr := os.Stat(account.StoragePath)
	var state StorageState
	loadedFromDisk := false
	if statErr == nil && len(cachedState.Cookies) > 0 && storageStatMatches(cachedInfo, info) {
		state = cachedState
	} else {
		var err error
		state, err = LoadStorageState(account.StoragePath)
		if err != nil {
			return err
		}
		loadedFromDisk = true
	}
	now := time.Now()
	if hasValidSigningCookies(state, now) && !hasValidSigningCookies(StorageState{Cookies: cookies}, now) {
		return nil
	}
	if !state.needsMarkDeviceBound() && onlyRotatingCookiesChanged(state.Cookies, cookies) {
		if statErr == nil && time.Since(info.ModTime()) < rotatingCookieWriteInterval {
			if loadedFromDisk {
				p.mu.Lock()
				if !storageStatMatches(account.storageStatInfo, info) {
					account.StorageState = state
					account.storageStatInfo = info
				}
				p.mu.Unlock()
			}
			return nil
		}
	}
	hadBound := state.HasBoundSessionCookie()
	state.Cookies = append([]StateCookie(nil), cookies...)
	if hadBound || state.HasBoundSessionCookie() {
		state.MarkDeviceBound()
	}
	p.mu.Lock()
	account.StorageState = state
	account.storageStatInfo = info
	p.mu.Unlock()
	if err := WriteStorageState(account.StoragePath, state); err != nil {
		return err
	}
	writtenInfo, _ := os.Stat(account.StoragePath)
	p.mu.Lock()
	account.storageStatInfo = writtenInfo
	p.mu.Unlock()
	return nil
}

// BindVideoOperation 保存视频任务账户与公开对象元数据
func (l *AccountLease) BindVideoOperation(
	ctx context.Context,
	resourceID string,
	metadata VideoResourceMetadata,
) (ResourceBinding, error) {
	l.operation.Lock()
	defer l.operation.Unlock()
	if l.released {
		return ResourceBinding{}, fmt.Errorf("账户租约已释放")
	}
	l.account.storageMu.Lock()
	defer l.account.storageMu.Unlock()
	return l.pool.bindVideoOperation(ctx, resourceID, l.account.ID, metadata)
}

// BindVideoResult 保存视频任务可下载的结果文件并绑定该文件
func (l *AccountLease) BindVideoResult(ctx context.Context, operationID string, fileID string) error {
	l.operation.Lock()
	defer l.operation.Unlock()
	if l.released {
		return fmt.Errorf("账户租约已释放")
	}
	l.account.storageMu.Lock()
	defer l.account.storageMu.Unlock()
	return l.pool.bindVideoResult(ctx, strings.TrimSpace(operationID), strings.TrimSpace(fileID), l.account.ID)
}

// VideoOperationBinding 返回当前账户持有的视频任务元数据
func (l *AccountLease) VideoOperationBinding(resourceID string) (ResourceBinding, error) {
	resourceID = strings.TrimSpace(resourceID)
	l.pool.mu.Lock()
	defer l.pool.mu.Unlock()
	if l.pool.byID[l.account.ID] != l.account || l.pool.resources[resourceID] != l.account.ID {
		return ResourceBinding{}, fmt.Errorf("%w: %s", ErrResourceNotFound, resourceID)
	}
	binding, exists := l.account.runtime.Resources[resourceID]
	if !exists || binding.Kind != "video-operation" || binding.Video == nil {
		return ResourceBinding{}, fmt.Errorf("%w: %s", ErrResourceNotFound, resourceID)
	}
	metadata := *binding.Video
	binding.Video = &metadata
	return binding, nil
}

// ReplaceResource 原子替换当前租约账户的单个资源绑定
func (l *AccountLease) ReplaceResource(previousResourceID string, resourceID string, kind string) error {
	l.operation.Lock()
	defer l.operation.Unlock()
	if l.released {
		return fmt.Errorf("账户租约已释放")
	}
	l.account.storageMu.Lock()
	defer l.account.storageMu.Unlock()
	return l.pool.replaceResource(previousResourceID, resourceID, l.account.ID, kind)
}

// MergeSetCookieHeaders 将响应 Cookie 合并到账户最新持久状态
func (p *AccountPool) MergeSetCookieHeaders(accountID string, headers []string, requestURL string, now time.Time) error {
	account, err := p.Account(accountID)
	if err != nil {
		return err
	}
	_, err = p.mergeCookiesFor(account, false, 0, []CookieBatch{{RequestURL: requestURL, Headers: headers}}, now)
	return err
}

// MergeSetCookieHeadersForGeneration 仅在账户认证版本号仍等于 expectedGeneration 时把响应 Cookie 合并到账户状态，返回是否已应用
func (p *AccountPool) MergeSetCookieHeadersForGeneration(accountID string, expectedGeneration uint64, headers []string, requestURL string, now time.Time) (bool, error) {
	return p.MergeCookieBatches(accountID, expectedGeneration, []CookieBatch{{RequestURL: requestURL, Headers: headers}}, now)
}

// MergeCookieBatches 与 MergeSetCookieHeadersForGeneration 相同，按顺序合并多个响应的 Cookie 并至多写一次盘
func (p *AccountPool) MergeCookieBatches(accountID string, expectedGeneration uint64, batches []CookieBatch, now time.Time) (bool, error) {
	account, err := p.Account(accountID)
	if err != nil {
		return false, err
	}
	return p.mergeCookiesFor(account, true, expectedGeneration, batches, now)
}

// mergeCookiesFor 在 storageMu 内按顺序合并响应 Set-Cookie 并按需落盘
// 仅轮换 SIDCC 类 Cookie 且距上次落盘不足 rotatingCookieWriteInterval（30s）时仅更新内存，磁盘未变时复用内存状态
// checkGeneration 为真且账户已替换或认证代次落后时跳过写回并返回 applied=false
func (p *AccountPool) mergeCookiesFor(account *Account, checkGeneration bool, expectedGeneration uint64, batches []CookieBatch, now time.Time) (bool, error) {
	account.storageMu.Lock()
	defer account.storageMu.Unlock()
	if checkGeneration {
		p.mu.Lock()
		stale := p.byID[account.ID] != account || account.authGeneration != expectedGeneration
		p.mu.Unlock()
		if stale {
			return false, nil
		}
	}
	info, statErr := os.Stat(account.StoragePath)
	var state StorageState
	var cachedInfo os.FileInfo
	p.mu.Lock()
	if statErr == nil && storageStatMatches(account.storageStatInfo, info) {
		state = account.StorageState
		cachedInfo = account.storageStatInfo
	}
	p.mu.Unlock()
	if cachedInfo == nil {
		loaded, err := LoadStorageState(account.StoragePath)
		if err != nil {
			return false, err
		}
		state = loaded
		if statErr == nil {
			cachedInfo = info
		}
	}
	before := state.Cookies
	hadBound := state.HasBoundSessionCookie()
	for _, batch := range batches {
		if err := state.MergeSetCookieHeaders(batch.Headers, batch.RequestURL, now); err != nil {
			return false, err
		}
	}
	markedBound := (hadBound || state.HasBoundSessionCookie()) && state.MarkDeviceBound()
	writeDisk := true
	if !markedBound && onlyRotatingCookiesChanged(before, state.Cookies) {
		if statErr == nil && time.Since(info.ModTime()) < rotatingCookieWriteInterval {
			writeDisk = false
		}
	}
	if writeDisk {
		if err := WriteStorageState(account.StoragePath, state); err != nil {
			return false, err
		}
		cachedInfo, _ = os.Stat(account.StoragePath)
	}
	p.mu.Lock()
	account.StorageState = state
	account.storageStatInfo = cachedInfo
	p.mu.Unlock()
	return true, nil
}

// StorageStateSnapshot 返回账户最新认证状态（磁盘变更时自动重载）与当前认证版本号，账户不存在时 ok 为 false
func (p *AccountPool) StorageStateSnapshot(accountID string) (StorageState, uint64, bool) {
	account, err := p.Account(accountID)
	if err != nil {
		return StorageState{}, 0, false
	}
	p.WaitCookieSaves(account.ID)
	_, _ = p.cachedStorageState(account)
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.byID[account.ID] != account {
		return StorageState{}, 0, false
	}
	return account.StorageState, account.authGeneration, true
}

// MarkDeviceBound 持久化账户的设备绑定会话标记并同步到池内缓存，已带 Chrome OAuth 材料或已标记时直接返回
func (p *AccountPool) MarkDeviceBound(accountID string) error {
	account, err := p.Account(accountID)
	if err != nil {
		return err
	}
	account.storageMu.Lock()
	defer account.storageMu.Unlock()
	info, statErr := os.Stat(account.StoragePath)
	var state StorageState
	var matched bool
	p.mu.Lock()
	if statErr == nil && storageStatMatches(account.storageStatInfo, info) {
		state = account.StorageState
		matched = true
	}
	p.mu.Unlock()
	if !matched {
		loaded, err := LoadStorageState(account.StoragePath)
		if err != nil {
			return err
		}
		state = loaded
	}
	if !state.MarkDeviceBound() {
		return nil
	}
	if err := WriteStorageState(account.StoragePath, state); err != nil {
		return err
	}
	writtenInfo, _ := os.Stat(account.StoragePath)
	p.mu.Lock()
	account.StorageState = state
	account.storageStatInfo = writtenInfo
	p.mu.Unlock()
	return nil
}

// MergeSetCookieHeaders 将响应 Cookie 合并到账户最新持久状态，租约认证版本号落后于最新认证刷新时跳过写回
func (l *AccountLease) MergeSetCookieHeaders(headers []string, requestURL string, now time.Time) error {
	_, err := l.MergeSetCookieHeadersChecked(headers, requestURL, now)
	return err
}

// MergeSetCookieHeadersChecked 将响应 Cookie 合并到账户最新持久状态并返回是否已应用，租约认证版本号落后时跳过并返回 false
func (l *AccountLease) MergeSetCookieHeadersChecked(headers []string, requestURL string, now time.Time) (bool, error) {
	l.operation.Lock()
	defer l.operation.Unlock()
	if l.released {
		return false, fmt.Errorf("账户租约已释放")
	}
	return l.pool.mergeCookiesFor(l.account, true, l.authGeneration, []CookieBatch{{RequestURL: requestURL, Headers: headers}}, now)
}

// Release 归还账户槽位并按需释放文件锁，存在未结束的 Retain 时推迟到最后一次释放生效
func (l *AccountLease) Release() error {
	l.operation.Lock()
	defer l.operation.Unlock()
	if l.holds > 0 {
		l.releaseDeferred = true
		return nil
	}
	l.releaseLocked()
	return l.err
}

// ProofDone 记录生成租约已取完 proof，账户不再为它排队取 proof
func (l *AccountLease) ProofDone() {
	l.pool.mu.Lock()
	l.finishProofLocked()
	l.pool.mu.Unlock()
}

// AfterSend 登记租约的受保护请求发完后在后台执行一次的 run，没有发出就归还时不执行
func (l *AccountLease) AfterSend(run func()) {
	l.pool.mu.Lock()
	l.afterSend = run
	l.pool.mu.Unlock()
}

// Sent 在租约的受保护请求发完时由运行时调用，在后台执行 AfterSend 登记的 run，只执行一次
func (l *AccountLease) Sent() {
	l.pool.mu.Lock()
	run := l.afterSend
	l.afterSend = nil
	l.pool.mu.Unlock()
	if run != nil {
		go run()
	}
}

// finishProofLocked 结束租约对账户 pendingProofs 的计数，调用方持有 pool.mu
func (l *AccountLease) finishProofLocked() {
	if l.proofPending {
		l.proofPending = false
		l.account.pendingProofs--
	}
}

// WithoutPendingProofs 返回 accountIDs 中没有生成租约在等待或生成 proof 的账户，保持原顺序
func (p *AccountPool) WithoutPendingProofs(accountIDs []string) []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	idle := make([]string, 0, len(accountIDs))
	for _, accountID := range accountIDs {
		if account := p.byID[accountID]; account == nil || account.pendingProofs == 0 {
			idle = append(idle, accountID)
		}
	}
	return idle
}

// Retain 让租约在返回的函数调用前保持占用，期间的 Release 推迟到该函数调用时生效
func (l *AccountLease) Retain() func() error {
	l.operation.Lock()
	l.holds++
	l.operation.Unlock()
	return func() error {
		l.operation.Lock()
		defer l.operation.Unlock()
		l.holds--
		if l.holds == 0 && l.releaseDeferred {
			l.releaseLocked()
		}
		return l.err
	}
}

// AfterRelease 在租约归还后于后台执行 run，租约已归还时立即在后台执行
func (l *AccountLease) AfterRelease(run func()) {
	l.operation.Lock()
	defer l.operation.Unlock()
	if l.released {
		go run()
		return
	}
	l.afterRelease = append(l.afterRelease, run)
}

// releaseLocked 归还租约占用的账户名额并在后台执行 afterRelease，调用方持有 operation，已归还时不重复归还
func (l *AccountLease) releaseLocked() {
	if l.released {
		return
	}
	l.released = true
	for _, run := range l.afterRelease {
		go run()
	}
	l.afterRelease = nil
	l.pool.mu.Lock()
	l.finishProofLocked()
	if l.exclusive {
		l.account.exclusive = false
	} else if l.account.active > 0 {
		l.account.active--
	}
	if l.channel == ChannelAssistant && !l.assistantDone {
		l.account.assistantBusy = false
	}
	if l.account.active == 0 && !l.account.exclusive && l.account.authRefreshers == 0 && l.account.leaseLock != nil {
		if err := l.account.leaseLock.Unlock(); err != nil {
			l.err = err
		}
		l.account.leaseLock = nil
	}
	l.pool.notifyLocked()
	l.pool.mu.Unlock()
}

// SetCatalog 替换账户的权益等级与实时模型目录
func (p *AccountPool) SetCatalog(accountID string, tier BenefitTier, models []Model) error {
	fingerprint, err := accountCatalogFingerprint(tier, models)
	if err != nil {
		return err
	}
	_, err = p.updateRuntime(accountID, func(account *Account, runtimeState *accountRuntimeState) (bool, func(*Account), error) {
		previousGeneration := account.modelAccessGeneration
		firstCatalog := account.initializedAt.IsZero()
		tierChanged := account.BenefitTier != tier
		catalogChanged := !firstCatalog && catalogEntriesChanged(account.Models, models)
		runtimeChanged := runtimeState.CatalogFingerprint != fingerprint || runtimeState.BenefitTier != tier
		persistedCatalogChanged := firstCatalog && runtimeState.CatalogFingerprint != fingerprint
		if tierChanged || persistedCatalogChanged {
			runtimeChanged = runtimeChanged || len(runtimeState.ModelAccess) > 0
			clear(runtimeState.ModelAccess)
		} else if !firstCatalog {
			for modelID := range runtimeState.ModelAccess {
				catalogModelID := modelAccessCatalogModelID(account.Models, models, modelID)
				if modelCatalogEntryChanged(account.Models, models, catalogModelID) && catalogChanged {
					delete(runtimeState.ModelAccess, modelID)
					runtimeChanged = true
				}
			}
		}
		if tierChanged {
			for scope, state := range runtimeState.Cooldowns {
				switch {
				case strings.HasPrefix(state.Reason, ShortLimitKind+": "):
					delete(runtimeState.Cooldowns, scope)
					runtimeChanged = true
				case state.Fallback != nil && strings.HasPrefix(state.Fallback.Reason, ShortLimitKind+": "):
					state.Fallback = nil
					runtimeState.Cooldowns[scope] = state
					runtimeChanged = true
				}
			}
		}
		runtimeState.BenefitTier = tier
		runtimeState.CatalogFingerprint = fingerprint
		if runtimeState.Restricted != "" && !verificationRestriction(runtimeState.Restricted) {
			runtimeState.Restricted = ""
			runtimeChanged = true
		}
		restricted := runtimeState.Restricted
		return runtimeChanged, func(account *Account) {
			if (firstCatalog || tierChanged || catalogChanged) && account.modelAccessGeneration == previousGeneration {
				account.modelAccessGeneration++
			}
			account.BenefitTier = tier
			if isSharedModelSlice(models) {
				account.Models = models
			} else {
				account.Models = cloneModels(models)
			}
			account.catalogErr = nil
			account.initializedAt = time.Now()
			switch {
			case restricted != "" && account.Config.Enabled:
				account.State, account.stateMessage = AccountRestricted, restricted
			case account.State == AccountUnavailable || account.State == AccountRestricted:
				account.State, account.stateMessage = AccountReady, ""
			}
		}, nil
	})
	return err
}

// ForgetModelAccessVerifiedIfGeneration 删除当前目录版本下过期的模型成功记录
func (p *AccountPool) ForgetModelAccessVerifiedIfGeneration(
	accountID string,
	modelID string,
	generation uint64,
	checkedAt time.Time,
) (bool, error) {
	modelID = strings.TrimPrefix(strings.TrimSpace(modelID), "models/")
	if modelID == "" {
		return false, fmt.Errorf("模型 ID 不能为空")
	}
	checkedAt = checkedAt.UTC()
	if checkedAt.IsZero() {
		return false, fmt.Errorf("模型资格检查时间不能为空")
	}
	forgotten := false
	_, err := p.updateRuntime(accountID, func(account *Account, runtimeState *accountRuntimeState) (bool, func(*Account), error) {
		if generation != account.modelAccessGeneration {
			return false, nil, nil
		}
		canonicalModelID := canonicalAccountModelID(account, modelID)
		current := runtimeState.ModelAccess[canonicalModelID]
		if !current.CheckedAt.Before(checkedAt) {
			return false, nil, nil
		}
		forgotten = current.State == ModelAccessVerified
		runtimeState.ModelAccess[canonicalModelID] = ModelAccess{CheckedAt: checkedAt}
		return true, nil, nil
	})
	return forgotten, err
}

// MarkModelAccessVerifiedIfGeneration 保存当前目录版本下的模型生成成功记录
func (p *AccountPool) MarkModelAccessVerifiedIfGeneration(
	accountID string,
	modelID string,
	generation uint64,
	checkedAt time.Time,
) (bool, error) {
	modelID = strings.TrimPrefix(strings.TrimSpace(modelID), "models/")
	if modelID == "" {
		return false, fmt.Errorf("模型 ID 不能为空")
	}
	checkedAt = checkedAt.UTC()
	if checkedAt.IsZero() {
		return false, fmt.Errorf("模型资格检查时间不能为空")
	}
	p.mu.Lock()
	account := p.byID[accountID]
	if account == nil {
		p.mu.Unlock()
		return false, fmt.Errorf("账户不存在: %s", accountID)
	}
	canonicalModelID := canonicalAccountModelID(account, modelID)
	current := account.runtime.ModelAccess[canonicalModelID]
	_, cooling := account.runtime.Cooldowns[canonicalModelID]
	_, globalCooling := account.runtime.Cooldowns[globalCooldownKey]
	if generation == account.modelAccessGeneration && current.State == ModelAccessVerified && !cooling && !globalCooling {
		account.deferVerified(generation, canonicalModelID, checkedAt)
		account.deferVerified(generation, globalCooldownKey, checkedAt)
		p.mu.Unlock()
		return false, nil
	}
	p.mu.Unlock()
	changed := false
	_, err := p.updateRuntime(accountID, func(account *Account, runtimeState *accountRuntimeState) (bool, func(*Account), error) {
		if generation != account.modelAccessGeneration {
			return false, nil, nil
		}
		canonicalModelID := canonicalAccountModelID(account, modelID)
		current := runtimeState.ModelAccess[canonicalModelID]
		runtimeChanged := false
		if !current.CheckedAt.After(checkedAt) {
			if current.CheckedAt.Before(checkedAt) || current.State != ModelAccessVerified {
				runtimeChanged = true
			}
			if _, exists := runtimeState.Cooldowns[canonicalModelID]; exists {
				runtimeChanged = true
			}
			changed = modelAccessState(account, canonicalModelID) != ModelAccessVerified
			runtimeState.ModelAccess[canonicalModelID] = ModelAccess{
				State: ModelAccessVerified, CheckedAt: checkedAt.UTC(),
			}
			delete(runtimeState.Cooldowns, canonicalModelID)
		}
		globalAccess := runtimeState.ModelAccess[globalCooldownKey]
		if !globalAccess.CheckedAt.After(checkedAt) {
			if globalAccess.CheckedAt.Before(checkedAt) {
				runtimeChanged = true
			}
			if _, exists := runtimeState.Cooldowns[globalCooldownKey]; exists {
				runtimeChanged = true
			}
			globalAccess.CheckedAt = checkedAt.UTC()
			runtimeState.ModelAccess[globalCooldownKey] = globalAccess
			delete(runtimeState.Cooldowns, globalCooldownKey)
		}
		return runtimeChanged, nil, nil
	})
	if err != nil {
		return false, err
	}
	return changed, nil
}

// deferVerified 在内存中推进已验证模型的成功检查时间，留到下一次写回 runtime-state 时一并写入
func (account *Account) deferVerified(generation uint64, key string, checkedAt time.Time) {
	if account.verifiedGeneration != generation {
		account.verifiedAt, account.verifiedGeneration = nil, generation
	}
	if account.verifiedAt == nil {
		account.verifiedAt = map[string]time.Time{}
	}
	if checkedAt.After(account.verifiedAt[key]) {
		account.verifiedAt[key] = checkedAt
	}
}

// applyVerified 把内存中较新的成功检查时间并入读出的运行状态，返回是否改变了检查时间以外的状态
func (account *Account) applyVerified(runtimeState *accountRuntimeState) bool {
	if account.verifiedGeneration != account.modelAccessGeneration {
		account.verifiedAt = nil
		return false
	}
	changed := false
	for key, checkedAt := range account.verifiedAt {
		access := runtimeState.ModelAccess[key]
		if access.CheckedAt.After(checkedAt) {
			continue
		}
		if _, exists := runtimeState.Cooldowns[key]; exists {
			delete(runtimeState.Cooldowns, key)
			changed = true
		}
		if key != globalCooldownKey && access.State != ModelAccessVerified {
			access.State = ModelAccessVerified
			changed = true
		}
		access.CheckedAt = checkedAt
		if runtimeState.ModelAccess == nil {
			runtimeState.ModelAccess = map[string]ModelAccess{}
		}
		runtimeState.ModelAccess[key] = access
	}
	return changed
}

// ResetModelAccess 清空账户的实测模型资格
func (p *AccountPool) ResetModelAccess(accountID string) error {
	_, err := p.updateRuntime(accountID, func(account *Account, runtimeState *accountRuntimeState) (bool, func(*Account), error) {
		if len(runtimeState.ModelAccess) == 0 {
			return false, func(account *Account) { account.modelAccessGeneration++ }, nil
		}
		clear(runtimeState.ModelAccess)
		return true, func(account *Account) { account.modelAccessGeneration++ }, nil
	})
	return err
}

// CandidateStates 返回候选账户的模型资格状态
func (p *AccountPool) CandidateStates(accountIDs []string, modelID string) map[string]AccountCandidateState {
	return p.CandidateStatesForScope(accountIDs, modelID, "")
}

// CandidateStatesForScope 返回指定资格范围的候选账户状态
func (p *AccountPool) CandidateStatesForScope(
	accountIDs []string,
	modelID string,
	modelAccessScope string,
) map[string]AccountCandidateState {
	result := make(map[string]AccountCandidateState, len(accountIDs))
	modelID = strings.TrimPrefix(strings.TrimSpace(modelID), "models/")
	modelAccessScope = strings.TrimSpace(modelAccessScope)
	if modelAccessScope == "" {
		modelAccessScope = modelID
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, accountID := range accountIDs {
		account := p.byID[accountID]
		if account == nil {
			continue
		}
		result[accountID] = AccountCandidateState{ModelAccess: modelAccessState(account, modelAccessScope)}
	}
	return result
}

// ByBenefitTier 把账户按权益从高到低稳定排序，同权益保持传入顺序
func (p *AccountPool) ByBenefitTier(accountIDs []string) []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	priority := func(accountID string) int {
		if account := p.byID[accountID]; account != nil {
			return benefitTierPriority(account.BenefitTier)
		}
		return -1
	}
	ordered := slices.Clone(accountIDs)
	slices.SortStableFunc(ordered, func(left, right string) int {
		return priority(right) - priority(left)
	})
	return ordered
}

// SeedUsage 把启动或换代时从请求账本读回的最近使用时间与当日请求数注入账户池
func (p *AccountPool) SeedUsage(seed AccountUsageSeed) {
	p.mu.Lock()
	defer p.mu.Unlock()
	byLabel := make(map[string]*Account, len(p.accounts))
	for _, account := range p.accounts {
		if label := strings.TrimSpace(account.Config.Label); label != "" {
			if _, exists := byLabel[label]; !exists {
				byLabel[label] = account
			}
		}
	}
	resolve := func(name string) *Account {
		name = strings.TrimSpace(name)
		if name == "" {
			return nil
		}
		if account := p.byID[name]; account != nil {
			return account
		}
		return byLabel[name]
	}
	for _, entry := range seed.Entries {
		account := resolve(entry.Account)
		if account == nil || entry.LastUsed.IsZero() {
			continue
		}
		at := entry.LastUsed.UTC()
		if at.After(account.LastUsed) {
			account.LastUsed = at
		}
		if at.After(p.lastPickTime) {
			p.lastPickTime = at
		}
		scope := strings.TrimPrefix(strings.TrimSpace(entry.Model), "models/")
		if scope == "" {
			continue
		}
		channel := Channel(strings.TrimSpace(string(entry.Channel)))
		if channel == "" {
			channel = ChannelPlayground
		}
		byPair := p.lastUsed[scope]
		if byPair == nil {
			byPair = make(map[channelUseKey]time.Time)
			p.lastUsed[scope] = byPair
		}
		key := channelUseKey{accountID: account.ID, channel: channel}
		if at.After(byPair[key]) {
			byPair[key] = at
		}
	}
	if !seed.QuotaDayStart.IsZero() && len(seed.QuotaDayRequests) > 0 {
		totals := make(map[string]int64, len(seed.QuotaDayRequests))
		for name, count := range seed.QuotaDayRequests {
			if count <= 0 {
				continue
			}
			if account := resolve(name); account != nil {
				totals[account.ID] += count
			}
		}
		for accountID, count := range totals {
			account := p.byID[accountID]
			if !account.quotaDayStart.Equal(seed.QuotaDayStart) {
				account.quotaDayStart = seed.QuotaDayStart
				account.quotaDayRequests = count
			} else if count > account.quotaDayRequests {
				account.quotaDayRequests = count
			}
		}
	}
}

// accountGenerateCoverage 返回账户目录中可调用 generateContent 的模型数，与逐个模型调用 SupportsMethod 的结果相同
func accountGenerateCoverage(account *Account) int {
	// verdict 记录按目录顺序第一个能决定结果的模型对其 ID 与别名的判定，1 为支持，-1 为不支持，没有记录表示还没有决定
	verdict := make(map[string]int8, len(account.Models))
	record := func(key string, result int8) {
		if _, decided := verdict[key]; !decided {
			verdict[key] = result
		}
	}
	for i := range account.Models {
		model := &account.Models[i]
		result := int8(-1)
		if modelAllowedByTier(*model, account.BenefitTier) {
			if !hasMethod(*model, "generateContent") {
				continue
			}
			result = 1
		}
		record(model.ID, result)
		for _, alias := range model.CapabilityOptions["aliases"] {
			record(alias, result)
		}
	}
	coverage := 0
	for i := range account.Models {
		if verdict[strings.TrimPrefix(strings.TrimSpace(account.Models[i].ID), "models/")] == 1 {
			coverage++
		}
	}
	return coverage
}

// PreferWarmPool 按权益分层轮选初始热账户，优先热账户较少的权益层
// 同层按模型覆盖度降序，round-robin 次按当日请求数与最久未用优先，fill-first 按 ACCOUNT_ORDER 排序
func (p *AccountPool) PreferWarmPool(accountIDs []string, warm []string) []string {
	type warmCandidate struct {
		id               string
		coverage         int
		quotaDayRequests int64
		lastUsed         time.Time
	}
	today := QuotaDayStart(time.Now())
	p.mu.Lock()
	roundRobin := p.routingStrategy == "round-robin"
	warmByPriority := make(map[int]int)
	for _, accountID := range warm {
		if account := p.byID[accountID]; account != nil {
			warmByPriority[benefitTierPriority(account.BenefitTier)]++
		}
	}
	groups := make(map[int][]warmCandidate)
	for _, accountID := range accountIDs {
		account := p.byID[accountID]
		if account == nil {
			continue
		}
		coverage := accountGenerateCoverage(account)
		requests := int64(0)
		if account.quotaDayStart.Equal(today) {
			requests = account.quotaDayRequests
		}
		priority := benefitTierPriority(account.BenefitTier)
		groups[priority] = append(groups[priority], warmCandidate{
			id:               accountID,
			coverage:         coverage,
			quotaDayRequests: requests,
			lastUsed:         account.LastUsed,
		})
	}
	p.mu.Unlock()
	priorities := make([]int, 0, len(groups))
	for priority, candidates := range groups {
		priorities = append(priorities, priority)
		sort.SliceStable(candidates, func(left int, right int) bool {
			if candidates[left].coverage != candidates[right].coverage {
				return candidates[left].coverage > candidates[right].coverage
			}
			if !roundRobin {
				return false
			}
			if candidates[left].quotaDayRequests != candidates[right].quotaDayRequests {
				return candidates[left].quotaDayRequests < candidates[right].quotaDayRequests
			}
			if diff := compareLastUsed(candidates[left].lastUsed, candidates[right].lastUsed); diff != 0 {
				return diff < 0
			}
			return candidates[left].id < candidates[right].id
		})
		groups[priority] = candidates
	}
	sort.Slice(priorities, func(left, right int) bool {
		leftP, rightP := priorities[left], priorities[right]
		if warmByPriority[leftP] != warmByPriority[rightP] {
			return warmByPriority[leftP] < warmByPriority[rightP]
		}
		if roundRobin {
			leftTop, rightTop := groups[leftP][0], groups[rightP][0]
			if leftTop.quotaDayRequests != rightTop.quotaDayRequests {
				return leftTop.quotaDayRequests < rightTop.quotaDayRequests
			}
			if diff := compareLastUsed(leftTop.lastUsed, rightTop.lastUsed); diff != 0 {
				return diff < 0
			}
		}
		return leftP < rightP
	})
	result := make([]string, 0, len(accountIDs))
	for len(result) < len(accountIDs) {
		added := false
		for _, priority := range priorities {
			candidates := groups[priority]
			if len(candidates) == 0 {
				continue
			}
			result = append(result, candidates[0].id)
			groups[priority] = candidates[1:]
			added = true
		}
		if !added {
			break
		}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.routingStrategy != "round-robin" {
		sort.SliceStable(result, func(left int, right int) bool {
			return p.accountRankLocked(result[left]) < p.accountRankLocked(result[right])
		})
	}
	return result
}

// MarkCooldownIfGeneration 保存当前目录版本下的作用域冷却，同范围已有更晚恢复的冷却时保留它
func (p *AccountPool) MarkCooldownIfGeneration(
	accountID string,
	modelAccessScope string,
	generation uint64,
	checkedAt time.Time,
	until time.Time,
	reason string,
) error {
	if !until.After(time.Now()) {
		return fmt.Errorf("冷却期限必须在未来")
	}
	_, _, err := p.MarkQuotaCooldownIfGeneration(accountID, modelAccessScope, generation, checkedAt, QuotaCooldown{Until: until, Reason: reason})
	return err
}

// MarkQuotaCooldownIfGeneration 保存当前目录版本下 checkedAt 时刻的额度冷却，返回生效恢复时刻与是否变化
// 规则：递增冷却基于同范围上次冷却计算；同范围已有更晚恢复或相差不足 1 分钟的套餐限额冷却时保留原冷却
// 套餐或每日限额冷却期间收到其他额度失败时仅写入 Fallback 以冷却回退选号；已存检查时间不早于 checkedAt 时不改变冷却，返回同范围仍有效的恢复时刻
func (p *AccountPool) MarkQuotaCooldownIfGeneration(
	accountID string,
	modelAccessScope string,
	generation uint64,
	checkedAt time.Time,
	cooldown QuotaCooldown,
) (time.Time, bool, error) {
	checkedAt = checkedAt.UTC()
	if checkedAt.IsZero() {
		return time.Time{}, false, fmt.Errorf("冷却检查时间不能为空")
	}
	modelAccessScope = strings.TrimSpace(modelAccessScope)
	if modelAccessScope == "" {
		modelAccessScope = globalCooldownKey
	}
	var until time.Time
	changed := false
	applied := false
	_, err := p.updateRuntime(accountID, func(account *Account, runtimeState *accountRuntimeState) (bool, func(*Account), error) {
		if generation != account.modelAccessGeneration {
			return false, nil, nil
		}
		modelAccessScope = canonicalAccountModelID(account, modelAccessScope)
		currentAccess := runtimeState.ModelAccess[modelAccessScope]
		now := time.Now()
		previous, exists := runtimeState.Cooldowns[modelAccessScope]
		// layered 表示回退选号在套餐限额或每日限额冷却期间收到其他额度失败，按 previous.Fallback 计算回退选号的冷却
		layered := exists && previous.Active(now) && RequestQuotaCooldown(previous.Reason) && !RequestQuotaCooldown(cooldown.Reason)
		base, baseExists := previous, exists
		if layered {
			base, baseExists = CooldownState{}, previous.Fallback != nil
			if baseExists {
				base = *previous.Fallback
			}
		}
		if !currentAccess.CheckedAt.Before(checkedAt) {
			if baseExists && base.Active(now) {
				until = base.Until
			}
			return false, nil, nil
		}
		next := CooldownState{Until: cooldown.Until.UTC(), Reason: cooldown.Reason}
		switch {
		case cooldown.Escalate && strings.HasPrefix(cooldown.Reason, AccountRejectionKind) && !(baseExists && strings.HasPrefix(base.Reason, AccountRejectionKind)):
			next = CooldownState{Until: now.UTC(), Reason: cooldown.Reason}
		case cooldown.Escalate:
			next = planLimitCooldown(base, baseExists, now, cooldown.Reason)
		}
		if baseExists && base.Active(now) && (!next.Until.After(base.Until) || samePlanWindow(base, next)) {
			next = base
		}
		if RequestQuotaCooldown(cooldown.Reason) {
			next = next.withRejection(previous, cooldown.RequestSize, now)
		}
		until = next.Until
		if layered && next.Until.Before(previous.Until) {
			changed = !baseExists || !next.Until.Equal(base.Until)
			fallback := next
			previous.Fallback = &fallback
			next = previous
		} else {
			if previous.Fallback != nil && previous.Fallback.Active(now) {
				next.Fallback = previous.Fallback
			}
			changed = !exists || !next.Until.Equal(previous.Until)
		}
		currentAccess.CheckedAt = checkedAt
		runtimeState.ModelAccess[modelAccessScope] = currentAccess
		runtimeState.Cooldowns[modelAccessScope] = next
		applied = true
		return true, nil, nil
	})
	if err == nil && applied && cooldown.ShouldRefreshBenefitTier() {
		if observer := p.shortQuotaObserver.Load(); observer != nil && *observer != nil {
			(*observer)(accountID)
		}
	}
	return until, changed, err
}

// ClearCooldownIfGeneration 清除当前目录版本下的作用域冷却
func (p *AccountPool) ClearCooldownIfGeneration(
	accountID string,
	modelAccessScope string,
	generation uint64,
	checkedAt time.Time,
) error {
	return p.clearCooldownIfGeneration(accountID, modelAccessScope, generation, checkedAt, false)
}

// ClearPageCooldownIfGeneration 在账户页面载入成功后清除当前目录版本下的全局冷却，上游额度冷却保留到恢复时间
func (p *AccountPool) ClearPageCooldownIfGeneration(accountID string, generation uint64, checkedAt time.Time) error {
	return p.clearCooldownIfGeneration(accountID, "", generation, checkedAt, true)
}

func (p *AccountPool) clearCooldownIfGeneration(
	accountID string,
	modelAccessScope string,
	generation uint64,
	checkedAt time.Time,
	keepQuota bool,
) error {
	checkedAt = checkedAt.UTC()
	if checkedAt.IsZero() {
		return fmt.Errorf("冷却检查时间不能为空")
	}
	modelAccessScope = strings.TrimSpace(modelAccessScope)
	if modelAccessScope == "" {
		modelAccessScope = globalCooldownKey
	}
	_, err := p.updateRuntime(accountID, func(account *Account, runtimeState *accountRuntimeState) (bool, func(*Account), error) {
		if generation != account.modelAccessGeneration {
			return false, nil, nil
		}
		modelAccessScope = canonicalAccountModelID(account, modelAccessScope)
		if keepQuota && quotaCooldownReason(runtimeState.Cooldowns[modelAccessScope].Reason) {
			return false, nil, nil
		}
		currentAccess := runtimeState.ModelAccess[modelAccessScope]
		changed := false
		if !currentAccess.CheckedAt.After(checkedAt) {
			_, cooling := runtimeState.Cooldowns[modelAccessScope]
			if currentAccess.CheckedAt.Before(checkedAt) || cooling {
				changed = true
				currentAccess.CheckedAt = checkedAt
				runtimeState.ModelAccess[modelAccessScope] = currentAccess
				delete(runtimeState.Cooldowns, modelAccessScope)
			}
		}
		if modelAccessScope != globalCooldownKey {
			globalAccess := runtimeState.ModelAccess[globalCooldownKey]
			if !globalAccess.CheckedAt.After(checkedAt) {
				_, cooling := runtimeState.Cooldowns[globalCooldownKey]
				if globalAccess.CheckedAt.Before(checkedAt) || cooling {
					changed = true
					globalAccess.CheckedAt = checkedAt
					runtimeState.ModelAccess[globalCooldownKey] = globalAccess
					delete(runtimeState.Cooldowns, globalCooldownKey)
				}
			}
		}
		return changed, nil, nil
	})
	return err
}

// ClearCooldown 清除账户在作用域上的冷却，作用域为全局 *、模型 ID 或 build:<模型 ID>
func (p *AccountPool) ClearCooldown(accountID string, scope string) error {
	_, err := p.updateRuntime(accountID, func(_ *Account, runtimeState *accountRuntimeState) (bool, func(*Account), error) {
		if _, exists := runtimeState.Cooldowns[scope]; !exists {
			return false, nil, nil
		}
		delete(runtimeState.Cooldowns, scope)
		return true, nil, nil
	})
	return err
}

// BindResourceKind 将带类型的资源 ID 固定到创建账户
func (p *AccountPool) BindResourceKind(resourceID string, accountID string, kind string) error {
	resourceID = strings.TrimSpace(resourceID)
	if resourceID == "" {
		return fmt.Errorf("资源 ID 不能为空")
	}
	_, err := p.updateRuntime(accountID, func(_ *Account, runtimeState *accountRuntimeState) (bool, func(*Account), error) {
		if owner, exists := p.resources[resourceID]; exists && owner != accountID {
			return false, nil, fmt.Errorf("资源 %s 已绑定账户 %s", resourceID, owner)
		}
		if _, exists := runtimeState.Resources[resourceID]; exists {
			return false, nil, nil
		}
		runtimeState.Resources[resourceID] = ResourceBinding{Kind: strings.TrimSpace(kind), CreatedAt: time.Now().UTC()}
		return true, nil, nil
	})
	return err
}

func (p *AccountPool) bindVideoOperation(
	ctx context.Context,
	resourceID string,
	accountID string,
	metadata VideoResourceMetadata,
) (ResourceBinding, error) {
	resourceID = strings.TrimSpace(resourceID)
	metadata.Model = strings.TrimSpace(metadata.Model)
	metadata.Seconds = strings.TrimSpace(metadata.Seconds)
	metadata.Size = strings.TrimSpace(metadata.Size)
	if resourceID == "" || metadata.Model == "" || metadata.Seconds == "" || metadata.Size == "" {
		return ResourceBinding{}, fmt.Errorf("视频任务元数据不完整")
	}
	var bound ResourceBinding
	_, err := p.updateRuntimeContext(ctx, accountID, func(_ *Account, runtimeState *accountRuntimeState) (bool, func(*Account), error) {
		if owner, exists := p.resources[resourceID]; exists && owner != accountID {
			return false, nil, fmt.Errorf("资源 %s 已绑定账户 %s", resourceID, owner)
		}
		if existing, exists := runtimeState.Resources[resourceID]; exists {
			if existing.Kind != "video-operation" || existing.Video == nil {
				return false, nil, fmt.Errorf("资源 %s 不是视频任务", resourceID)
			}
			bound = existing
			return false, nil, nil
		}
		bound = ResourceBinding{
			Kind: "video-operation", CreatedAt: time.Now().UTC(), Video: &metadata,
		}
		runtimeState.Resources[resourceID] = bound
		return true, nil, nil
	})
	if err != nil {
		return ResourceBinding{}, err
	}
	return bound, nil
}

func (p *AccountPool) bindVideoResult(ctx context.Context, operationID string, fileID string, accountID string) error {
	_, err := p.updateRuntimeContext(ctx, accountID, func(_ *Account, runtimeState *accountRuntimeState) (bool, func(*Account), error) {
		if owner, exists := p.resources[fileID]; exists && owner != accountID {
			return false, nil, fmt.Errorf("资源 %s 已绑定账户 %s", fileID, owner)
		}
		operation, exists := runtimeState.Resources[operationID]
		if !exists || operation.Kind != "video-operation" || operation.Video == nil {
			return false, nil, fmt.Errorf("%w: %s", ErrResourceNotFound, operationID)
		}
		metadata := *operation.Video
		metadata.File = fileID
		metadata.CompletedAt = time.Now().Unix()
		operation.Video = &metadata
		runtimeState.Resources[operationID] = operation
		if _, exists := runtimeState.Resources[fileID]; !exists {
			runtimeState.Resources[fileID] = ResourceBinding{Kind: "video-file", CreatedAt: time.Now().UTC()}
		}
		return true, nil, nil
	})
	return err
}

func (p *AccountPool) replaceResource(previousResourceID string, resourceID string, accountID string, kind string) error {
	previousResourceID = strings.TrimSpace(previousResourceID)
	resourceID = strings.TrimSpace(resourceID)
	kind = strings.TrimSpace(kind)
	_, err := p.updateRuntime(accountID, func(_ *Account, runtimeState *accountRuntimeState) (bool, func(*Account), error) {
		for _, candidate := range []string{previousResourceID, resourceID} {
			if candidate == "" {
				continue
			}
			if owner, exists := p.resources[candidate]; exists && owner != accountID {
				return false, nil, fmt.Errorf("资源 %s 已绑定账户 %s", candidate, owner)
			}
		}
		changed := false
		if previousResourceID != "" && previousResourceID != resourceID {
			if _, exists := runtimeState.Resources[previousResourceID]; exists {
				delete(runtimeState.Resources, previousResourceID)
				changed = true
			}
		}
		binding, exists := runtimeState.Resources[resourceID]
		if !exists {
			runtimeState.Resources[resourceID] = ResourceBinding{Kind: kind, CreatedAt: time.Now().UTC()}
			return true, nil, nil
		}
		if binding.Kind == "" && kind != "" {
			binding.Kind = kind
			runtimeState.Resources[resourceID] = binding
			changed = true
		}
		return changed, nil, nil
	})
	return err
}

func (p *AccountPool) unbindResourceContext(ctx context.Context, resourceID string) error {
	p.mu.Lock()
	accountID, exists := p.resources[resourceID]
	p.mu.Unlock()
	if !exists {
		if err := p.refreshResource(ctx, resourceID); err != nil {
			return err
		}
		p.mu.Lock()
		accountID, exists = p.resources[resourceID]
		p.mu.Unlock()
	}
	if !exists {
		return ErrResourceNotFound
	}
	_, err := p.updateRuntimeContext(ctx, accountID, func(_ *Account, runtimeState *accountRuntimeState) (bool, func(*Account), error) {
		if _, exists := runtimeState.Resources[resourceID]; !exists {
			return false, nil, ErrResourceNotFound
		}
		delete(runtimeState.Resources, resourceID)
		return true, nil, nil
	})
	return err
}

// unbindResourcesContext 在单次运行状态事务中批量解除同一账户下的多个资源绑定
func (p *AccountPool) unbindResourcesContext(ctx context.Context, accountID string, resourceIDs []string) error {
	_, err := p.updateRuntimeContext(ctx, accountID, func(_ *Account, runtimeState *accountRuntimeState) (bool, func(*Account), error) {
		changed := false
		for _, resourceID := range resourceIDs {
			if _, exists := runtimeState.Resources[resourceID]; exists {
				delete(runtimeState.Resources, resourceID)
				changed = true
			}
		}
		return changed, nil, nil
	})
	return err
}

// MarkAuthRequired 将账户标记为需要重新登录
func (p *AccountPool) MarkAuthRequired(accountID string, reason string) error {
	return p.setAccountState(accountID, AccountAuthRequired, reason)
}

// verificationDenial 是上游要求验证账户时的服务受限原因，官网页面与目录读取照常成功，只有生成请求返回它
var verificationDenial = (&camoufoxnative.AccessDenial{Err: camoufoxnative.ErrAccountVerification, URL: camoufoxnative.AccountVerificationURL}).Error()

func verificationRestriction(reason string) bool {
	return reason == verificationDenial
}

// VerificationRequired 判断账户是否因上游要求验证而受限
func (p *AccountPool) VerificationRequired(accountID string) bool {
	return p.verificationRestricted(accountID)
}

func (p *AccountPool) verificationRestricted(accountID string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	account := p.byID[accountID]
	return account != nil && verificationRestriction(account.runtime.Restricted)
}

// clearRestriction 解除账户的服务受限并删除 runtime-state.json 中的记录
func (p *AccountPool) clearRestriction(accountID string) error {
	_, err := p.updateRuntime(accountID, func(_ *Account, runtimeState *accountRuntimeState) (bool, func(*Account), error) {
		if runtimeState.Restricted == "" {
			return false, nil, nil
		}
		runtimeState.Restricted = ""
		return true, func(account *Account) {
			if account.State == AccountRestricted {
				account.State, account.stateMessage = AccountReady, ""
			}
		}, nil
	})
	return err
}

// ClearAccountState 清除账户服务受限、全局冷却与需重登标记并清理 runtime-state.json 对应记录
// 各模型冷却保留，已启用账户恢复为 AccountReady
func (p *AccountPool) ClearAccountState(accountID string) error {
	_, err := p.updateRuntime(accountID, func(_ *Account, runtimeState *accountRuntimeState) (bool, func(*Account), error) {
		_, cooling := runtimeState.Cooldowns[globalCooldownKey]
		changed := runtimeState.Restricted != "" || cooling
		runtimeState.Restricted = ""
		delete(runtimeState.Cooldowns, globalCooldownKey)
		return changed, func(account *Account) {
			if account.Config.Enabled {
				account.State, account.stateMessage = AccountReady, ""
				account.authCheckedAt = time.Now().UTC()
			}
		}, nil
	})
	return err
}

// MarkRestricted 将账户标为服务受限并持久化到 runtime-state.json，之后不再为该账户载入页面
// 普通受限在目录同步成功后恢复，上游要求验证的受限仅在刷新核对生成通过后恢复
func (p *AccountPool) MarkRestricted(accountID string, denial *camoufoxnative.AccessDenial) error {
	reason := denial.Error()
	_, err := p.updateRuntime(accountID, func(_ *Account, runtimeState *accountRuntimeState) (bool, func(*Account), error) {
		changed := runtimeState.Restricted != reason
		runtimeState.Restricted = reason
		return changed, func(account *Account) {
			if account.Config.Enabled {
				account.State = AccountRestricted
			}
			account.stateMessage = reason
		}, nil
	})
	return err
}

// RestrictionDenial 返回错误中 Google 拒绝该账户本身使用 AI Studio 的原因，出口地区不受支持与其他错误返回 nil
func RestrictionDenial(err error) *camoufoxnative.AccessDenial {
	var denial *camoufoxnative.AccessDenial
	if !errors.As(err, &denial) || errors.Is(denial, camoufoxnative.ErrRegionNotSupported) {
		return nil
	}
	return denial
}

// recordCatalogFailure 记录账户最近一次权益或目录读取失败的原因
func (p *AccountPool) recordCatalogFailure(accountID string, err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if account := p.byID[accountID]; account != nil {
		account.catalogErr = err
		p.notifyLocked()
	}
}

// MarkReady 将账户恢复为可调度状态
func (p *AccountPool) MarkReady(accountID string) error {
	return p.setAccountState(accountID, AccountReady, "")
}

// Status 返回账户池的脱敏状态
func (p *AccountPool) Status() []AccountStatus {
	return p.status("", false)
}

// AdminStatus 返回账户池的脱敏状态，每个账户带有按选号的同一判定可以调用的模型，供管理端显示
func (p *AccountPool) AdminStatus() []AccountStatus {
	return p.status("", true)
}

// AdminAccountStatus 返回单个账户的脱敏状态，带有按选号的同一判定可以调用的模型，供管理端单账户接口使用
func (p *AccountPool) AdminAccountStatus(accountID string) (AccountStatus, bool) {
	statuses := p.status(accountID, true)
	if len(statuses) == 0 {
		return AccountStatus{}, false
	}
	return statuses[0], true
}

// sortedModelIDsLocked 返回账户模型与已迁移模型的只读共享有序 ID 切片，底层切片未变时复用缓存；调用方不得修改返回切片
func (account *Account) sortedModelIDsLocked() ([]string, []string) {
	ptr := unsafe.SliceData(account.Models)
	n := len(account.Models)
	if account.cachedModelIDs == nil || account.cachedModelsPtr != ptr || account.cachedModelsLen != n {
		models := make([]string, 0, n)
		var migrated []string
		for i := range account.Models {
			m := &account.Models[i]
			models = append(models, m.ID)
			if m.Capabilities["interaction_model"] && m.Capabilities["interaction_task"] {
				migrated = append(migrated, m.ID)
			}
		}
		slices.Sort(models)
		slices.Sort(migrated)
		account.cachedModelsPtr = ptr
		account.cachedModelsLen = n
		account.cachedModelIDs = models
		account.cachedMigrated = migrated
	}
	return account.cachedModelIDs, account.cachedMigrated
}

// deviceBoundLocked 返回账户是否处于设备绑定会话，认证代数与凭据切片未变时复用缓存；调用方须持有 pool.mu
func (account *Account) deviceBoundLocked() bool {
	cookiesPtr := unsafe.SliceData(account.StorageState.Cookies)
	cookiesLen := len(account.StorageState.Cookies)
	ext := account.StorageState.extra[authExtensionKey]
	extPtr := unsafe.SliceData(ext)
	extLen := len(ext)
	if !account.cachedDeviceBoundValid ||
		account.cachedAuthGen != account.authGeneration ||
		account.cachedCookiesPtr != cookiesPtr ||
		account.cachedCookiesLen != cookiesLen ||
		account.cachedAuthExtPtr != extPtr ||
		account.cachedAuthExtLen != extLen {
		account.cachedDeviceBound = account.StorageState.DeviceBoundSession()
		account.cachedAuthGen = account.authGeneration
		account.cachedCookiesPtr = cookiesPtr
		account.cachedCookiesLen = cookiesLen
		account.cachedAuthExtPtr = extPtr
		account.cachedAuthExtLen = extLen
		account.cachedDeviceBoundValid = true
	}
	return account.cachedDeviceBound
}

// status 返回账户池的脱敏状态，filterID 非空时只返回该账户，withCallable 为 true 时填写目标账户的 CallableModels
func (p *AccountPool) status(filterID string, withCallable bool) []AccountStatus {
	p.mu.Lock()
	defer p.mu.Unlock()
	targets := p.accounts
	if filterID != "" {
		account := p.byID[filterID]
		if account == nil {
			return nil
		}
		targets = []*Account{account}
	}
	now := time.Now()
	var callable map[string][]string
	if withCallable {
		callable = p.callableModelsLocked(targets)
	}
	statuses := make([]AccountStatus, 0, len(targets))
	for _, account := range targets {
		state := account.State
		_, active := accountCooldown(account, "", now)
		if !account.Config.Enabled {
			state = AccountDisabled
		} else if state == AccountReady && (account.exclusive || account.exclusiveWaiters > 0 || account.authRefreshers > 0 || account.active > 0) {
			state = AccountBusy
		} else if state == AccountReady && active {
			state = AccountCooldown
		}
		models, migrated := account.sortedModelIDsLocked()
		tier := account.BenefitTier.String()
		message := account.stateMessage
		if account.runtime.CatalogFingerprint == "" {
			tier = "Unknown"
		}
		catalogError := ""
		switch {
		case account.catalogErr == nil:
		case account.runtime.CatalogFingerprint != "" && !errors.Is(account.catalogErr, camoufoxnative.ErrRegionNotSupported):
			catalogError = account.catalogErr.Error()
		case message == "":
			message = account.catalogErr.Error()
		}
		progress := account.transition
		if progress.operation == "" {
			progress = account.refresh
		}
		status := AccountStatus{
			ID:          account.ID,
			Label:       account.Config.Label,
			Note:        account.Config.Note,
			State:       state,
			Enabled:     account.Config.Enabled,
			Proxy:       account.Config.Proxy,
			Egress:      account.EffectiveProxy(""),
			Locale:      account.Config.Locale,
			Timezone:    account.Config.Timezone,
			Models:      models,
			BenefitTier: tier,
			Cooldowns:   cloneCooldowns(account.runtime.Cooldowns),
			Message:     message,
			Directory:   account.Directory,

			Transition:           progress.operation,
			TransitionStep:       progress.step,
			TransitionIndex:      progress.index,
			TransitionTotal:      progress.total,
			TransitionSince:      progress.since,
			CatalogError:         catalogError,
			ActiveRequests:       account.active,
			CatalogSyncedAt:      account.catalogSyncedAt,
			HiddenDiscovered:     account.hiddenDiscovered,
			HiddenModels:         len(account.hiddenModels),
			VerificationRequired: state == AccountRestricted && verificationRestriction(account.runtime.Restricted),
			DeviceBoundSession:   account.deviceBoundLocked(),
			LoginExpiring:        account.loginExpiringAt == account.authGeneration+1,
			MigratedModels:       migrated,
			CallableModels:       callable[account.ID],
		}
		if !account.AddedAt.IsZero() {
			status.AddedAt = timePointer(account.AddedAt)
		}
		if !account.LastUsed.IsZero() {
			status.LastUsed = timePointer(account.LastUsed)
		}
		statuses = append(statuses, status)
	}
	return statuses
}

// PeekCandidates 按内存中的账户状态分类已收窄账户范围的选择的候选账户，不区分有无 Worker、不读取磁盘，选择无效时没有候选
func (p *AccountPool) PeekCandidates(selection AccountSelection) AccountCandidateGroups {
	selection.ModelID = strings.TrimPrefix(strings.TrimSpace(selection.ModelID), "models/")
	p.mu.Lock()
	defer p.mu.Unlock()
	groups, err := p.classifyCandidatesLocked(selection, nil)
	if err != nil {
		return AccountCandidateGroups{}
	}
	return groups
}

// ClassifyCandidates 按 warm 集合分类目标请求的候选账户
func (p *AccountPool) ClassifyCandidates(
	ctx context.Context,
	selection AccountSelection,
	warmAccountIDs []string,
) (AccountCandidateGroups, error) {
	selection = p.ScopedSelection(ctx, selection)
	selection.ModelID = strings.TrimPrefix(strings.TrimSpace(selection.ModelID), "models/")
	if selection.ResourceID != "" {
		if err := p.refreshSelectionResource(ctx, selection); err != nil {
			return AccountCandidateGroups{}, err
		}
	}
	for attempt := 0; attempt < 2; attempt++ {
		p.mu.Lock()
		groups, err := p.classifyCandidatesLocked(selection, warmAccountIDs)
		p.mu.Unlock()
		if err != nil {
			return AccountCandidateGroups{}, err
		}
		available := len(groups.WarmReady)+len(groups.WarmAvailable)+len(groups.WarmBusy)+
			len(groups.StandbyReady)+len(groups.StandbyBusy) > 0
		if attempt == 0 && (!groups.Eligible || !available && !groups.EarliestCooldown.Until.IsZero()) {
			if err := p.refreshSelectionRuntimes(ctx, selection); err != nil {
				return AccountCandidateGroups{}, err
			}
			continue
		}
		return groups, nil
	}
	return AccountCandidateGroups{}, ErrNoEligibleAccount
}

func (p *AccountPool) classifyCandidatesLocked(
	selection AccountSelection,
	warmAccountIDs []string,
) (AccountCandidateGroups, error) {
	if len(p.accounts) == 0 {
		return AccountCandidateGroups{}, errNoAccounts
	}
	modelID := selection.ModelID
	if len(selection.Models) > 0 {
		if err := p.validateSelectionLocked(selection); err != nil {
			return AccountCandidateGroups{}, err
		}
	} else if modelID != "" {
		if !p.hasModelCatalogLocked() {
			return AccountCandidateGroups{}, ErrNoEligibleAccount
		}
		if !p.hasModelLocked(modelID) {
			return AccountCandidateGroups{}, fmt.Errorf("%w: %s", ErrModelNotFound, modelID)
		}
		if selection.Method != "" && !p.hasModelMethodLocked(modelID, selection.Method) {
			return AccountCandidateGroups{}, &modelMethodError{Model: modelID, Method: selection.Method}
		}
		if err := p.modelAccessErrorLocked(selection); err != nil {
			return AccountCandidateGroups{}, err
		}
	}
	indices, err := p.selectionIndicesLocked(selection)
	if err != nil {
		return AccountCandidateGroups{}, err
	}
	warm := make(map[string]struct{}, len(warmAccountIDs))
	for _, accountID := range warmAccountIDs {
		if accountID = strings.TrimSpace(accountID); accountID != "" {
			warm[accountID] = struct{}{}
		}
	}
	now := time.Now()
	groups := AccountCandidateGroups{}
	for _, index := range indices {
		account := p.accounts[index]
		if !account.Config.Enabled || account.State != AccountReady {
			continue
		}
		if (len(selection.Models) > 0 || modelID != "") && !p.accountSupportsAnyChannelLocked(account, selection) {
			continue
		}
		groups.Eligible = true
		if cooldown, active := p.accountChannelCooldownLocked(account, selection, now); active {
			if selection.QuotaHits != nil {
				if _, hit := selection.QuotaHits.Load(account.ID); hit {
					continue
				}
			}
			if groups.EarliestCooldown.Until.IsZero() || cooldown.Until.Before(groups.EarliestCooldown.Until) {
				groups.EarliestCooldown = cooldown
			}
			groups.Cooling = append(groups.Cooling, AccountCooling{AccountID: account.ID, Cooldown: cooldown})
			continue
		}
		_, isWarm := warm[account.ID]
		assistantBusy := p.assistantBusyLocked(account, selection)
		switch {
		case isWarm && !assistantBusy && !account.exclusive && account.exclusiveWaiters == 0 && account.authRefreshers == 0 && account.active == 0:
			groups.WarmReady = append(groups.WarmReady, account.ID)
		case isWarm && !assistantBusy && !account.exclusive && account.exclusiveWaiters == 0 && account.authRefreshers == 0 && account.active < p.perAccountConcurrency:
			groups.WarmAvailable = append(groups.WarmAvailable, account.ID)
		case isWarm:
			groups.WarmBusy = append(groups.WarmBusy, account.ID)
		case assistantBusy || account.exclusive || account.exclusiveWaiters > 0 || account.authRefreshers > 0 || account.active > 0:
			groups.StandbyBusy = append(groups.StandbyBusy, account.ID)
		default:
			groups.StandbyReady = append(groups.StandbyReady, account.ID)
		}
	}
	return groups, nil
}

func (p *AccountPool) tryAcquireLocked(selection AccountSelection, now time.Time) (*AccountLease, time.Time, bool, error) {
	indices, err := p.selectionIndicesLocked(selection)
	if err != nil {
		return nil, time.Time{}, false, err
	}
	if len(selection.Models) > 0 {
		return p.tryAcquireGroupLocked(indices, selection, now)
	}
	waitable := false
	var earliest time.Time
	candidates := p.channelCandidatesLocked(indices, selection)
	if selection.IgnoreQuotaCooldown {
		sort.SliceStable(candidates, func(left, right int) bool {
			return p.quotaHeadroomLocked(candidates[left], selection, now) > p.quotaHeadroomLocked(candidates[right], selection, now)
		})
	}
	if selection.PreferDrive {
		sort.SliceStable(candidates, func(left, right int) bool {
			return p.driveRankLocked(p.accounts[candidates[left].index], now) < p.driveRankLocked(p.accounts[candidates[right].index], now)
		})
	}
	if len(selection.PreferredAccountIDs) > 0 || selection.PreferredAccountID != "" {
		sort.SliceStable(candidates, func(left, right int) bool {
			return preferredRankLocked(p.accounts[candidates[left].index], selection) < preferredRankLocked(p.accounts[candidates[right].index], selection)
		})
	}
	for _, candidate := range candidates {
		account := p.accounts[candidate.index]
		if !selection.anyState && (!account.Config.Enabled || account.State != AccountReady) {
			continue
		}
		if selection.ModelID != "" && !p.channelSupportsLocked(account, candidate.channel, selection) {
			continue
		}
		waitable = true
		if account.exclusive || account.exclusiveWaiters > 0 || account.authRefreshers > 0 || account.active >= p.perAccountConcurrency ||
			candidate.channel == ChannelAssistant && account.assistantBusy {
			continue
		}
		if selection.ResourceID == "" && !selection.anyState {
			if cooldown, active := selectionCooldown(account, ChannelCooldownScope(candidate.channel, selectionAccessScope(selection)), selection, now); active {
				if earliest.IsZero() || cooldown.Until.Before(earliest) {
					earliest = cooldown.Until
				}
				continue
			}
		}
		if candidate.channel != selection.PreferredChannel && p.preferredChannelOpenLocked(account, selection, now) {
			continue
		}
		lease, err := p.checkoutLeaseLocked(account, selection, candidate.channel, now, &earliest)
		if err != nil {
			return nil, time.Time{}, false, err
		}
		if lease != nil {
			return lease, time.Time{}, true, nil
		}
	}
	return nil, earliest, waitable, nil
}

// tryAcquireGroupLocked 对模型组按账户顺序逐个调用 accountOptionPickLocked 选择首个可用且受支持的 (member, channel)
// 文件绑定只固定账户，不跳过该账户内的成员冷却判断；确定候选后按成员自身的 Drive、额度余量与账户偏好排序，租约冲突时继续尝试后续候选
func (p *AccountPool) tryAcquireGroupLocked(indices []int, selection AccountSelection, now time.Time) (*AccountLease, time.Time, bool, error) {
	waitable := false
	var earliest time.Time
	withoutDrive := 0
	ordered := slices.Clone(indices)
	if p.routingStrategy == "round-robin" && len(ordered) > 1 {
		sort.SliceStable(ordered, func(left, right int) bool {
			leftAcc := p.accounts[ordered[left]]
			rightAcc := p.accounts[ordered[right]]
			if diff := compareLastUsed(leftAcc.LastUsed, rightAcc.LastUsed); diff != 0 {
				return diff < 0
			}
			return leftAcc.ID < rightAcc.ID
		})
	}
	type pickedCandidate struct {
		index   int
		account *Account
		opt     AccountSelection
		channel Channel
	}
	var eligible []pickedCandidate
	for _, index := range ordered {
		account := p.accounts[index]
		if !selection.anyState && (!account.Config.Enabled || account.State != AccountReady) {
			continue
		}
		pickedOpt, ch, cd, supported, driveSkipped := p.accountOptionPickLocked(account, selection, now, !selection.anyState)
		if !supported {
			if driveSkipped {
				withoutDrive++
			}
			continue
		}
		waitable = true
		if ch == "" {
			if earliest.IsZero() || cd.Until.Before(earliest) {
				earliest = cd.Until
			}
			continue
		}
		if account.exclusive || account.exclusiveWaiters > 0 || account.authRefreshers > 0 || account.active >= p.perAccountConcurrency ||
			ch == ChannelAssistant && account.assistantBusy {
			continue
		}
		eligible = append(eligible, pickedCandidate{index: index, account: account, opt: pickedOpt, channel: ch})
	}
	if len(eligible) == 0 {
		if !waitable && withoutDrive > 0 {
			return nil, time.Time{}, false, ErrNoDriveAccount
		}
		return nil, earliest, waitable, nil
	}
	if len(eligible) > 1 {
		sort.SliceStable(eligible, func(left, right int) bool {
			l, r := eligible[left], eligible[right]
			if l.opt.IgnoreQuotaCooldown && r.opt.IgnoreQuotaCooldown {
				lh := p.quotaHeadroomLocked(channelCandidate{index: l.index, channel: l.channel}, l.opt, now)
				rh := p.quotaHeadroomLocked(channelCandidate{index: r.index, channel: r.channel}, r.opt, now)
				if lh != rh {
					return lh > rh
				}
			}
			if l.opt.PreferDrive && r.opt.PreferDrive {
				ld, rd := p.driveRankLocked(l.account, now), p.driveRankLocked(r.account, now)
				if ld != rd {
					return ld < rd
				}
			}
			return preferredRankLocked(l.account, l.opt) < preferredRankLocked(r.account, r.opt)
		})
	}
	for _, cand := range eligible {
		lease, err := p.checkoutLeaseLocked(cand.account, cand.opt, cand.channel, now, &earliest)
		if err != nil {
			return nil, time.Time{}, false, err
		}
		if lease != nil {
			return lease, time.Time{}, true, nil
		}
	}
	return nil, earliest, waitable, nil
}

// preferredRankLocked 返回账户在 selection 偏好账户中的次序，不在其中或 PreferIdlePage 时没有空闲页面的账户排在偏好账户之后，selection 没有偏好账户时排在最后
func preferredRankLocked(account *Account, selection AccountSelection) int {
	preferred := selection.PreferredAccountIDs
	if len(preferred) == 0 && selection.PreferredAccountID != "" {
		preferred = []string{selection.PreferredAccountID}
	}
	if len(preferred) == 0 {
		return math.MaxInt
	}
	index := slices.Index(preferred, account.ID)
	if index < 0 || selection.PreferIdlePage && !accountHasIdlePageLocked(account) {
		return len(preferred)
	}
	return index
}

// checkoutLeaseLocked 占用账户并发槽位与文件租约并返回 AccountLease，外部占用冲突时更新 earliest 并返回 nil
func (p *AccountPool) checkoutLeaseLocked(account *Account, opt AccountSelection, ch Channel, now time.Time, earliest *time.Time) (*AccountLease, error) {
	refreshRuntime := false
	if account.active == 0 {
		leaseLock, err := acquireAccountFileLease(account.StoragePath)
		if errors.Is(err, ErrAccountLeased) {
			pollAt := now.Add(externalLeasePoll)
			if earliest.IsZero() || pollAt.Before(*earliest) {
				*earliest = pollAt
			}
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		account.leaseLock = leaseLock
		refreshRuntime = leaseLock != nil
	}
	account.active++
	proofPending := opt.Method == "generateContent"
	if proofPending {
		account.pendingProofs++
	}
	if ch == ChannelAssistant {
		account.assistantBusy = true
	}
	usedAt := now
	if !usedAt.After(p.lastPickTime) {
		usedAt = p.lastPickTime.Add(time.Nanosecond)
	}
	p.lastPickTime = usedAt
	account.LastUsed = usedAt
	p.recordSelectionUseLocked(opt, account, ch, usedAt)
	return &AccountLease{
		pool: p, account: account, authGeneration: account.authGeneration,
		modelAccessGeneration: account.modelAccessGeneration, refreshRuntime: refreshRuntime, checkedAt: now.UTC(),
		channel: ch, modelID: opt.ModelID, googleSearch: opt.GoogleSearch,
		ignoreQuotaCooldown: opt.IgnoreQuotaCooldown, requestSize: opt.RequestSize,
		proofPending: proofPending,
	}, nil
}

// accountHasIdlePageLocked 非阻塞判断账户是否有空闲页面，无常驻 Worker 时按 active==0 判定；调用方须持有 pool.mu
func accountHasIdlePageLocked(account *Account) bool {
	if worker := pageWorker(account.ID); worker != nil {
		return worker.HasIdlePage(account.active)
	}
	return account.active == 0
}

// WithIdlePage 返回 accountIDs 中有空闲页面的账户，保持原顺序，没有登记页面的账户视为有空闲页面
// opening 为 true 时没有空闲页面的账户只在正在新开页面期间排除
func (p *AccountPool) WithIdlePage(accountIDs []string, opening bool) []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	idle := make([]string, 0, len(accountIDs))
	for _, accountID := range accountIDs {
		account, worker := p.byID[accountID], pageWorker(accountID)
		if account == nil || worker == nil || worker.HasIdlePage(account.active) || opening && !worker.OpeningPage() {
			idle = append(idle, accountID)
		}
	}
	return idle
}

// HasPreferredIdlePage 判断 selection 的偏好账户中是否有任一账户位于 candidates 内且当前有空闲页面
func (p *AccountPool) HasPreferredIdlePage(selection AccountSelection, candidates []string) bool {
	preferred := selection.PreferredAccountIDs
	if len(preferred) == 0 && selection.PreferredAccountID != "" {
		preferred = []string{selection.PreferredAccountID}
	}
	if len(preferred) == 0 || len(candidates) == 0 {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, accountID := range preferred {
		if !slices.Contains(candidates, accountID) {
			continue
		}
		if account := p.byID[accountID]; account != nil && accountHasIdlePageLocked(account) {
			return true
		}
	}
	return false
}

func (p *AccountPool) hasModelLocked(modelID string) bool {
	for _, account := range p.accounts {
		for _, model := range account.Models {
			if modelMatchesID(model, modelID) {
				return true
			}
		}
	}
	return p.hasBuildModelLocked(modelID, "")
}

func (p *AccountPool) hasModelCatalogLocked() bool {
	for _, account := range p.accounts {
		if len(account.Models) > 0 {
			return true
		}
	}
	return false
}

func (p *AccountPool) hasModelMethodLocked(modelID string, method string) bool {
	for _, account := range p.accounts {
		for _, model := range account.Models {
			if modelMatchesID(model, modelID) && hasMethod(model, method) {
				return true
			}
		}
	}
	return p.hasBuildModelLocked(modelID, method)
}

func (p *AccountPool) hasModelCapabilityLocked(modelID string, capability string) bool {
	for _, account := range p.accounts {
		for _, model := range account.Models {
			if modelMatchesID(model, modelID) && model.Capabilities[capability] {
				return true
			}
		}
	}
	return false
}

// BootstrapModels 返回账户实时目录中的页面初始化候选对话模型，按官网默认模型开关、目录首个可用对话模型排序
func (p *AccountPool) BootstrapModels(accountID string) ([]string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	account := p.byID[strings.TrimSpace(accountID)]
	if account == nil {
		return nil, fmt.Errorf("账户不存在: %s", accountID)
	}
	models := accountBootstrapModels(account)
	if len(models) == 0 {
		return nil, fmt.Errorf("账户 %s 的实时目录没有可用 WAA 初始化模型", account.ID)
	}
	return models, nil
}

// VerificationModel 从账户实时目录选用官网默认模型开关的模型，不合格时取目录首个可用对话模型用于验证状态核对
func (p *AccountPool) VerificationModel(accountID string) (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	account := p.byID[strings.TrimSpace(accountID)]
	if account == nil {
		return "", fmt.Errorf("账户不存在: %s", accountID)
	}
	if account.defaultModel != "" {
		for _, model := range account.Models {
			if modelMatchesID(model, account.defaultModel) && verificationModelEligible(account, model) {
				return model.ID, nil
			}
		}
	}
	for _, model := range account.Models {
		if verificationModelEligible(account, model) {
			return model.ID, nil
		}
	}
	return "", fmt.Errorf("账户 %s 的实时目录没有可用于验证核对的对话模型", account.ID)
}

func verificationModelEligible(account *Account, model Model) bool {
	if model.Hidden || !hasMethod(model, "generateContent") || !modelAllowedByTier(model, account.BenefitTier) ||
		!model.Capabilities["chat_model"] || model.Capabilities["assistant_route"] {
		return false
	}
	for _, excluded := range []string{"image_route", "video_route", "speech_route", "music_route", "transcription_output"} {
		if model.Capabilities[excluded] {
			return false
		}
	}
	return !interactionRouting(model, GenerationDefaults{}, ChannelPlayground).IsAgent()
}

func accountBootstrapModels(account *Account) []string {
	models := make([]string, 0, len(account.Models))
	seen := make(map[string]struct{}, len(account.Models))
	appendModel := func(modelID string) {
		if modelID == "" {
			return
		}
		if _, exists := seen[modelID]; exists || !waaBootstrapModelEligible(account, modelID) {
			return
		}
		seen[modelID] = struct{}{}
		models = append(models, modelID)
	}
	appendModel(account.defaultModel)
	for _, model := range account.Models {
		appendModel(model.ID)
	}
	return models
}

func waaBootstrapModelEligible(account *Account, modelID string) bool {
	for _, model := range account.Models {
		if !modelMatchesID(model, modelID) || !hasMethod(model, "generateContent") ||
			!modelAllowedByTier(model, account.BenefitTier) || !model.Capabilities["chat_model"] || model.Capabilities["assistant_route"] {
			continue
		}
		return true
	}
	return false
}

// needsDriveLocked 判断 selection 在 account 上生成时要写入 Drive，调用方持有 p.mu
func (p *AccountPool) needsDriveLocked(account *Account, selection AccountSelection) bool {
	return selection.RequireDrive || selection.CopyResourceID != "" && p.resources[selection.CopyResourceID] != account.ID ||
		selection.RequireInteractionDrive && p.interactionRouteLocked(account, selection.ModelID)
}

func (p *AccountPool) selectionIndicesLocked(selection AccountSelection) ([]int, error) {
	var allowed map[string]struct{}
	if selection.AllowedAccountIDs != nil {
		allowed = make(map[string]struct{}, len(selection.AllowedAccountIDs))
		for _, accountID := range selection.AllowedAccountIDs {
			if accountID = strings.TrimSpace(accountID); accountID != "" {
				allowed[accountID] = struct{}{}
			}
		}
	}
	accountID := strings.TrimSpace(selection.AccountID)
	if selection.ResourceID != "" {
		owner, exists := p.resources[selection.ResourceID]
		if !exists || selection.keyAllowed != nil && !slices.Contains(selection.keyAllowed, owner) {
			return nil, ErrResourceNotFound
		}
		if accountID != "" && accountID != owner {
			return nil, resourceOwnerError(selection.ResourceID, owner, accountID)
		}
		if account := p.byID[owner]; accountID == "" && selection.RequireDrive && account != nil && p.driveRankLocked(account, time.Now()) == driveRankUnavailable {
			return nil, ErrNoDriveAccount
		}
		accountID = owner
	}
	if accountID != "" {
		for index, account := range p.accounts {
			if account.ID == accountID {
				if allowed != nil {
					if _, exists := allowed[accountID]; !exists {
						return nil, fmt.Errorf("%w：账户 %s 不在本次请求可用的账户中", ErrNoEligibleAccount, accountID)
					}
				}
				return []int{index}, nil
			}
		}
		return nil, fmt.Errorf("%w：账户 %s 不存在", ErrNoEligibleAccount, accountID)
	}
	indices := make([]int, 0, len(p.accounts))
	now := time.Now()
	withoutDrive := 0
	for index, account := range p.accounts {
		if allowed != nil {
			if _, exists := allowed[account.ID]; !exists {
				continue
			}
		}
		if len(selection.Models) == 0 && p.needsDriveLocked(account, selection) && p.driveRankLocked(account, now) == driveRankUnavailable {
			withoutDrive++
			continue
		}
		indices = append(indices, index)
	}
	if len(indices) == 0 && withoutDrive > 0 {
		return nil, ErrNoDriveAccount
	}
	if p.routingStrategy == "round-robin" {
		scope := selectionAccessScope(selection)
		channels := p.selectionChannelsLocked(selection)
		sort.Slice(indices, func(left, right int) bool {
			leftAccount, rightAccount := p.accounts[indices[left]], p.accounts[indices[right]]
			if diff := compareLastUsed(p.accountLastUsedLocked(scope, leftAccount.ID, channels), p.accountLastUsedLocked(scope, rightAccount.ID, channels)); diff != 0 {
				return diff < 0
			}
			return leftAccount.ID < rightAccount.ID
		})
		return indices, nil
	}
	sort.Slice(indices, func(left, right int) bool {
		return p.accounts[indices[left]].ID < p.accounts[indices[right]].ID
	})
	sort.SliceStable(indices, func(left, right int) bool {
		return p.accountRankLocked(p.accounts[indices[left]].ID) < p.accountRankLocked(p.accounts[indices[right]].ID)
	})
	return indices, nil
}

// recordSelectionUseLocked 更新账户在作用域与通道上的最近使用时刻及当前配额日请求数
func (p *AccountPool) recordSelectionUseLocked(selection AccountSelection, account *Account, channel Channel, usedAt time.Time) {
	scope := selectionAccessScope(selection)
	byPair := p.lastUsed[scope]
	if byPair == nil {
		byPair = make(map[channelUseKey]time.Time)
		p.lastUsed[scope] = byPair
	}
	byPair[channelUseKey{accountID: account.ID, channel: channel}] = usedAt
	if selection.ModelID != "" || selection.Method != "" {
		today := QuotaDayStart(usedAt)
		if !account.quotaDayStart.Equal(today) {
			account.quotaDayStart = today
			account.quotaDayRequests = 0
		}
		account.quotaDayRequests++
	}
}

// accountLastUsedLocked 返回账户在作用域可选通道中最早的最近使用时刻，读不到记录时返回零值
func (p *AccountPool) accountLastUsedLocked(scope string, accountID string, channels []Channel) time.Time {
	byPair := p.lastUsed[scope]
	if len(byPair) == 0 {
		return time.Time{}
	}
	if len(channels) == 0 {
		return byPair[channelUseKey{accountID: accountID, channel: ChannelPlayground}]
	}
	earliest := byPair[channelUseKey{accountID: accountID, channel: channels[0]}]
	for _, channel := range channels[1:] {
		if at := byPair[channelUseKey{accountID: accountID, channel: channel}]; compareLastUsed(at, earliest) < 0 {
			earliest = at
		}
	}
	return earliest
}

// compareLastUsed 比较两个最近使用时刻，零值表示未用过并排在最前
func compareLastUsed(left, right time.Time) int {
	switch {
	case left.IsZero() && right.IsZero():
		return 0
	case left.IsZero():
		return -1
	case right.IsZero():
		return 1
	default:
		return left.Compare(right)
	}
}

// accountRankLocked 返回账户在 ACCOUNT_ORDER 中的位置，未列出的账户排在最后
func (p *AccountPool) accountRankLocked(accountID string) int {
	if rank, listed := p.accountOrder[accountID]; listed {
		return rank
	}
	return math.MaxInt
}

// SetRoutingStrategy 设置账户轮询或优先填满策略
func (p *AccountPool) SetRoutingStrategy(strategy string) {
	p.mu.Lock()
	p.routingStrategy = strategy
	p.mu.Unlock()
}

// RoutingStrategy 返回当前账户调度策略（round-robin 或 fill-first）
func (p *AccountPool) RoutingStrategy() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.routingStrategy
}

// SetSessionCheck 设置认证失败后确认账户会话是否失效的检查
func (p *AccountPool) SetSessionCheck(check func(context.Context, *Account) error) {
	p.mu.Lock()
	p.sessionCheck = check
	p.mu.Unlock()
}

// SetPerAccountConcurrency 设置单账户并发槽位上限（须 >= 1）并唤醒等待中的请求
func (p *AccountPool) SetPerAccountConcurrency(limit int) {
	p.mu.Lock()
	p.perAccountConcurrency = limit
	p.notifyLocked()
	p.mu.Unlock()
}

// OrderCandidates 按当前策略排列候选账户而不推进轮询位置
func (p *AccountPool) OrderCandidates(accountIDs []string, modelAccessScope string) []string {
	if len(accountIDs) == 0 {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	indices, _ := p.selectionIndicesLocked(AccountSelection{AllowedAccountIDs: accountIDs, ModelAccessScope: modelAccessScope})
	ordered := make([]string, 0, len(indices))
	for _, index := range indices {
		ordered = append(ordered, p.accounts[index].ID)
	}
	return ordered
}

// RoundRobinStandbyNext 判断 round-robin 下在本次取用首个热账户后，standbyID 是否会排在剩余热账户之前或并列最前
func (p *AccountPool) RoundRobinStandbyNext(selection AccountSelection, warmAvailable []string, standbyID string) bool {
	if standbyID == "" || len(warmAvailable) == 0 {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.routingStrategy != "round-robin" {
		return false
	}
	if len(warmAvailable) == 1 {
		return true
	}
	scope := selectionAccessScope(selection)
	channels := p.selectionChannelsLocked(selection)
	standbyAt := p.accountLastUsedLocked(scope, standbyID, channels)
	nextWarmAt := p.accountLastUsedLocked(scope, warmAvailable[1], channels)
	return compareLastUsed(standbyAt, nextWarmAt) <= 0
}

func (p *AccountPool) setAccountState(accountID string, state AccountState, reason string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	account := p.byID[accountID]
	if account == nil {
		return fmt.Errorf("账户不存在: %s", accountID)
	}
	if !account.Config.Enabled {
		account.State = AccountDisabled
	} else {
		account.State = state
	}
	account.stateMessage = strings.TrimSpace(reason)
	if state == AccountReady || state == AccountAuthRequired {
		account.authCheckedAt = time.Now().UTC()
	}
	p.notifyLocked()
	return nil
}

// EnabledAccounts 返回所有已启用账户的 ID
func (p *AccountPool) EnabledAccounts() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	ids := make([]string, 0, len(p.accounts))
	for _, account := range p.accounts {
		if account.Config.Enabled {
			ids = append(ids, account.ID)
		}
	}
	return ids
}

// UnusableAccounts 返回 accountIDs 中停用、需要重新登录或服务受限的账户，保持原顺序
func (p *AccountPool) UnusableAccounts(accountIDs []string) []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	var unusable []string
	for _, accountID := range accountIDs {
		account := p.byID[accountID]
		if account != nil && (!account.Config.Enabled || account.State == AccountAuthRequired || account.State == AccountRestricted) {
			unusable = append(unusable, accountID)
		}
	}
	return unusable
}

// MarkLoginExpiring 标记账户当前认证的续签材料已被 Google 拒绝，写入新认证后标记失效
func (p *AccountPool) MarkLoginExpiring(accountID string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if account := p.byID[accountID]; account != nil {
		account.loginExpiringAt = account.authGeneration + 1
		p.notifyLocked()
	}
}

// InteractionModel 判断是否有账户按自己的目录与发送方式设置经 Interaction 接口发送该模型或 agent（图片保持内联）
func (p *AccountPool) InteractionModel(modelID string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.ContainsFunc(p.accounts, func(account *Account) bool { return p.interactionRouteLocked(account, modelID) })
}

// SlotBusy 表示账户此刻没有空闲的普通槽位，取槽位的操作要等在途请求结束；账户不存在时为 false
func (p *AccountPool) SlotBusy(accountID string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	account := p.byID[strings.TrimSpace(accountID)]
	return account != nil && (account.exclusive || account.exclusiveWaiters > 0 || account.authRefreshers > 0 || account.active >= p.perAccountConcurrency)
}

// Activity 返回账户是否存在活动租约或独占操作及最近使用时间
func (p *AccountPool) Activity(accountID string) (bool, time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	account := p.byID[accountID]
	if account == nil {
		return false, time.Time{}
	}
	return account.exclusive || account.exclusiveWaiters > 0 || account.authRefreshers > 0 || account.active > 0, account.LastUsed
}

// Changed 返回账户池下一次租约或状态变化时关闭的通道
func (p *AccountPool) Changed() <-chan struct{} {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.changed
}

func (p *AccountPool) notifyLocked() {
	close(p.changed)
	p.changed = make(chan struct{})
}

// loadAccount 载入账户目录，catalogs 不为 nil 时保存本次载入已解析的目录缓存，内容与权益等级相同的账户共用一次解析
func loadAccount(directory string, catalogs *catalogParses) (*Account, error) {
	directory, err := filepath.Abs(directory)
	if err != nil {
		return nil, fmt.Errorf("解析账户目录: %w", err)
	}
	id := filepath.Base(directory)
	configPath := filepath.Join(directory, accountConfigName)
	storagePath := filepath.Join(directory, StorageStateName)
	accountConfig, err := readAccountConfig(configPath)
	if err != nil {
		return nil, fmt.Errorf("账户 %s: %w", id, err)
	}
	storageStatInfo, _ := os.Stat(storagePath)
	state, err := LoadStorageState(storagePath)
	if err != nil {
		return nil, fmt.Errorf("账户 %s: %w", id, err)
	}
	runtimePath := filepath.Join(directory, runtimeStateName)
	runtimeState, err := readRuntime(runtimePath)
	if err != nil {
		return nil, fmt.Errorf("账户 %s: %w", id, err)
	}
	catalog, cache := readCatalogCache(filepath.Join(directory, catalogCacheName), runtimeState, catalogs)
	addedAt := accountConfig.AddedAt
	if addedAt.IsZero() {
		addedAt = accountAddedAtFallback(directory, configPath)
	}
	return &Account{
		ID:               id,
		Directory:        directory,
		ConfigPath:       configPath,
		StoragePath:      storagePath,
		RuntimePath:      runtimePath,
		Config:           accountConfig,
		StorageState:     state,
		storageStatInfo:  storageStatInfo,
		Models:           catalog.models,
		BenefitTier:      runtimeState.BenefitTier,
		State:            initialAccountState(accountConfig, state, runtimeState),
		AddedAt:          addedAt,
		stateMessage:     runtimeState.Restricted,
		runtime:          runtimeState,
		buildModels:      cache.BuildModels,
		cachedCatalog:    catalog,
		catalogSyncedAt:  cache.SyncedAt,
		hiddenModels:     cache.HiddenModels,
		hiddenDiscovered: cache.HiddenDiscovered,
		defaultModel:     strings.TrimPrefix(strings.TrimSpace(cache.DefaultModel), "models/"),
	}, nil
}

// accountCatalogCache 是 catalog.json 保存的账户最近一次同步的 ListModels 响应与 Build 模型目录
type accountCatalogCache struct {
	ListModels  json.RawMessage `json:"list_models"`
	BuildModels []Model         `json:"build_models,omitempty"`
	// SyncedAt 是最近一次成功同步目录的时刻
	SyncedAt time.Time `json:"synced_at"`
	// HiddenModels 是目录中官网隐藏模型 ID 到依据模型 ID 的映射，HiddenDiscovered 表示同步时探测过官网隐藏模型
	HiddenModels     map[string]string `json:"hidden_models,omitempty"`
	HiddenDiscovered bool              `json:"hidden_discovered,omitempty"`
	// DefaultModel 是页面默认模型开关 45863024 的短模型名
	DefaultModel string `json:"default_model,omitempty"`
}

// catalogCacheKey 是目录缓存的权益等级与 ListModels 响应原文的摘要
type catalogCacheKey struct {
	tier BenefitTier
	sum  [sha256.Size]byte
}

// catalogCacheParse 是一份目录缓存的解析结果与目录指纹，once 保证同一键在一次载入中只解析一次
type catalogCacheParse struct {
	once        sync.Once
	catalog     modelCatalog
	fingerprint string
	ok          bool
}

// catalogParses 是一次载入中各账户共用的目录缓存解析结果
type catalogParses struct {
	mu      sync.Mutex
	entries map[catalogCacheKey]*catalogCacheParse
}

func newCatalogParses() *catalogParses {
	return &catalogParses{entries: make(map[catalogCacheKey]*catalogCacheParse)}
}

// parse 返回键对应的解析结果，同一键并发调用时只有一个调用解析 listModels
func (c *catalogParses) parse(key catalogCacheKey, listModels json.RawMessage) *catalogCacheParse {
	c.mu.Lock()
	parsed := c.entries[key]
	if parsed == nil {
		parsed = &catalogCacheParse{}
		c.entries[key] = parsed
	}
	c.mu.Unlock()
	parsed.once.Do(func() {
		raw, err := io.ReadAll(newSparseJSONReader(bytes.NewReader(listModels)))
		if err != nil {
			return
		}
		catalog, err := parseModelCatalogBytes(raw, false)
		if err != nil {
			return
		}
		fingerprint, err := accountCatalogFingerprint(key.tier, catalog.models)
		if err != nil {
			return
		}
		parsed.catalog, parsed.fingerprint, parsed.ok = catalog, fingerprint, true
	})
	return parsed
}

// readCatalogCache 读取 catalog.json 并并入隐藏模型，无法读取或与 runtime-state 目录指纹不一致时返回零值
// catalogs 非 nil 时按权益等级与原文摘要去重，使同内容目录在单次载入中只解析一次
func readCatalogCache(filePath string, runtimeState accountRuntimeState, catalogs *catalogParses) (modelCatalog, accountCatalogCache) {
	data, err := os.ReadFile(filePath)
	if err != nil {
		return modelCatalog{}, accountCatalogCache{}
	}
	var cache accountCatalogCache
	if err := json.Unmarshal(data, &cache); err != nil || len(cache.ListModels) == 0 {
		return modelCatalog{}, accountCatalogCache{}
	}
	if catalogs == nil {
		catalogs = newCatalogParses()
	}
	parsed := catalogs.parse(catalogCacheKey{tier: runtimeState.BenefitTier, sum: sha256.Sum256(cache.ListModels)}, cache.ListModels)
	if !parsed.ok || parsed.fingerprint != runtimeState.CatalogFingerprint {
		return modelCatalog{}, accountCatalogCache{}
	}
	return parsed.catalog.withHidden(cache.HiddenModels), cache
}

// takeCachedCatalogs 取出各账户载入时从 catalog.json 恢复的 ListModels 目录
func (p *AccountPool) takeCachedCatalogs() map[string]modelCatalog {
	p.mu.Lock()
	defer p.mu.Unlock()
	catalogs := make(map[string]modelCatalog)
	for _, account := range p.accounts {
		if len(account.cachedCatalog.models) > 0 {
			catalogs[account.ID] = account.cachedCatalog
			account.cachedCatalog = modelCatalog{}
		}
	}
	return catalogs
}

// SetHiddenModels 记下账户目录中的官网隐藏模型与本次同步是否探测过官网隐藏模型，随下一次 SaveCatalogCache 写入
func (p *AccountPool) SetHiddenModels(accountID string, hidden map[string]string, discovered bool) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	account := p.byID[strings.TrimSpace(accountID)]
	if account == nil {
		return ErrAccountNotFound
	}
	account.hiddenModels, account.hiddenDiscovered = hidden, discovered
	return nil
}

// SetDefaultModel 记下账户页面下发的默认对话模型开关 45863024 的值，随下一次 SaveCatalogCache 写入
func (p *AccountPool) SetDefaultModel(accountID string, modelID string) {
	modelID = strings.TrimPrefix(strings.TrimSpace(modelID), "models/")
	if modelID == "" {
		return
	}
	p.mu.Lock()
	if account := p.byID[strings.TrimSpace(accountID)]; account != nil {
		account.defaultModel = modelID
	}
	p.mu.Unlock()
}

// SaveCatalogCache 把账户的 ListModels 响应、官网隐藏模型、当前 Build 模型目录与同步时刻写入账户目录的 catalog.json
func (p *AccountPool) SaveCatalogCache(accountID string, source json.RawMessage) error {
	p.mu.Lock()
	account := p.byID[strings.TrimSpace(accountID)]
	if account == nil {
		p.mu.Unlock()
		return ErrAccountNotFound
	}
	syncedAt := time.Now().UTC()
	account.catalogSyncedAt = syncedAt
	if account.Directory == "" {
		p.mu.Unlock()
		return nil
	}
	filePath := filepath.Join(account.Directory, catalogCacheName)
	buildModels := account.buildModels
	hiddenModels := account.hiddenModels
	hiddenDiscovered := account.hiddenDiscovered
	defaultModel := account.defaultModel
	p.mu.Unlock()
	if len(source) == 0 {
		existing, err := os.ReadFile(filePath)
		if err != nil {
			return nil
		}
		var disk accountCatalogCache
		if json.Unmarshal(existing, &disk) != nil || len(disk.ListModels) == 0 {
			return nil
		}
		source = disk.ListModels
	}
	data, err := json.Marshal(accountCatalogCache{
		ListModels: source, BuildModels: buildModels, SyncedAt: syncedAt,
		HiddenModels: hiddenModels, HiddenDiscovered: hiddenDiscovered,
		DefaultModel: defaultModel,
	})
	if err != nil {
		return fmt.Errorf("编码 %s: %w", catalogCacheName, err)
	}
	return atomicWriteExistingDirFile(filePath, data, 0o600)
}

// cachedBenefitTiers 返回已载入模型目录的账户的权益等级
func (p *AccountPool) cachedBenefitTiers() map[string]BenefitTier {
	p.mu.Lock()
	defer p.mu.Unlock()
	tiers := make(map[string]BenefitTier)
	for _, account := range p.accounts {
		if len(account.Models) > 0 {
			tiers[account.ID] = account.BenefitTier
		}
	}
	return tiers
}

// hasValidSigningCookies 判断 storage state 在 now 时刻是否包含全部有效的 AI Studio 签名 Cookie
func hasValidSigningCookies(state StorageState, now time.Time) bool {
	for _, item := range signatureCookies {
		if _, ok := state.CookieValue(item.name, aiStudioOrigin+"/", now); !ok {
			return false
		}
	}
	return true
}

func initialAccountState(accountConfig AccountConfig, state StorageState, runtimeState accountRuntimeState) AccountState {
	if !accountConfig.Enabled {
		return AccountDisabled
	}
	if runtimeState.Restricted != "" {
		return AccountRestricted
	}
	if !hasValidSigningCookies(state, time.Now()) {
		return AccountAuthRequired
	}
	return AccountReady
}

func readAccountConfig(filePath string) (AccountConfig, error) {
	file, err := os.Open(filePath)
	if err != nil {
		return AccountConfig{}, fmt.Errorf("读取 %s: %w", accountConfigName, err)
	}
	defer file.Close()
	decoder := json.NewDecoder(file)
	decoder.DisallowUnknownFields()
	var value AccountConfig
	if err := decoder.Decode(&value); err != nil {
		return AccountConfig{}, fmt.Errorf("解析 %s: %w", accountConfigName, err)
	}
	if err := ensureJSONEnd(decoder); err != nil {
		return AccountConfig{}, fmt.Errorf("解析 %s: %w", accountConfigName, err)
	}
	value.Timezone = NormalizeTimezone(value.Timezone)
	if err := value.Validate(); err != nil {
		return AccountConfig{}, err
	}
	if strings.EqualFold(value.Timezone, "local") || !validIANATimezone(value.Timezone) {
		slog.Warn("配置项取值无效，按默认值启动", "account", value.Label, "key", "timezone", "value", value.Timezone, "default", "UTC")
		value.Timezone = "UTC"
	}
	return value, nil
}

func validIANATimezone(zone string) bool {
	_, err := time.LoadLocation(zone)
	return err == nil
}

// NormalizeTimezone 去掉时区名两端的空白与其中的 Unicode 格式字符，如零宽空格、BOM 与方向标记
func NormalizeTimezone(value string) string {
	return strings.TrimSpace(strings.Map(func(r rune) rune {
		if unicode.Is(unicode.Cf, r) {
			return -1
		}
		return r
	}, value))
}

func writeAccountConfig(filePath string, value AccountConfig) error {
	if err := value.Validate(); err != nil {
		return err
	}
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return fmt.Errorf("编码 %s: %w", accountConfigName, err)
	}
	return atomicWriteFile(filePath, append(data, '\n'), 0o600)
}

func readRuntime(filePath string) (accountRuntimeState, error) {
	data, err := readRuntimeData(filePath)
	if err != nil {
		return accountRuntimeState{}, err
	}
	return decodeRuntime(data)
}

// readRuntimeData 读取 runtime-state.json 的内容，文件不存在时返回 nil
func readRuntimeData(filePath string) ([]byte, error) {
	data, err := os.ReadFile(filePath)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("读取 %s: %w", runtimeStateName, err)
	}
	return data, nil
}

// decodeRuntime 解析 runtime-state.json 的内容，nil 为空运行态
func decodeRuntime(data []byte) (accountRuntimeState, error) {
	value := accountRuntimeState{
		Cooldowns:   make(map[string]CooldownState),
		Resources:   make(map[string]ResourceBinding),
		ModelAccess: make(map[string]ModelAccess),
	}
	if data == nil {
		return value, nil
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&value); err != nil {
		return accountRuntimeState{}, fmt.Errorf("解析 %s: %w", runtimeStateName, err)
	}
	if err := ensureJSONEnd(decoder); err != nil {
		return accountRuntimeState{}, fmt.Errorf("解析 %s: %w", runtimeStateName, err)
	}
	return value, nil
}

// writeRuntime 原子写入 runtime-state.json 并返回写入的内容，路径为空时不写
func writeRuntime(filePath string, value accountRuntimeState) ([]byte, error) {
	if filePath == "" {
		return nil, nil
	}
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("编码 %s: %w", runtimeStateName, err)
	}
	data = append(data, '\n')
	return data, atomicWriteFile(filePath, data, 0o600)
}

type runtimeStateMutation func(*Account, *accountRuntimeState) (bool, func(*Account), error)

func (p *AccountPool) updateRuntime(accountID string, mutate runtimeStateMutation) (changed bool, resultErr error) {
	return p.updateRuntimeContext(context.Background(), accountID, mutate)
}

// updateRuntimeContext 按 runtimeMu -> runtime.lock -> mu 顺序执行运行态读改写事务
// 仅在 mutate 报告变化或合并了内存 verifiedAt 时落盘，并同步回池内缓存与资源索引
func (p *AccountPool) updateRuntimeContext(
	ctx context.Context,
	accountID string,
	mutate runtimeStateMutation,
) (changed bool, resultErr error) {
	p.mu.Lock()
	account := p.byID[strings.TrimSpace(accountID)]
	p.mu.Unlock()
	if account == nil {
		return false, fmt.Errorf("账户不存在: %s", accountID)
	}

	account.runtimeMu.Lock()
	defer account.runtimeMu.Unlock()
	p.mu.Lock()
	currentAccount := p.byID[account.ID]
	p.mu.Unlock()
	if currentAccount != account {
		return false, fmt.Errorf("账户不存在: %s", account.ID)
	}
	runtimeLock, err := lockRuntimeState(ctx, account)
	if err != nil {
		return false, err
	}
	defer func() {
		if runtimeLock != nil {
			resultErr = errors.Join(resultErr, runtimeLock.Unlock())
		}
	}()
	if err := validatePersistentAccountFiles(account); err != nil {
		if errors.Is(err, ErrAccountNotFound) {
			p.markStaleAccountUnavailable(account)
		}
		return false, err
	}

	current := cloneRuntime(account.runtime)
	var data []byte
	if account.RuntimePath == "" {
		current.BenefitTier = account.BenefitTier
	} else {
		if data, err = readRuntimeData(account.RuntimePath); err != nil {
			return false, err
		}
		if current, err = decodeRuntime(data); err != nil {
			return false, err
		}
	}
	p.mu.Lock()
	if p.byID[account.ID] != account {
		p.mu.Unlock()
		return false, fmt.Errorf("账户不存在: %s", account.ID)
	}
	verified := account.applyVerified(&current)
	applied := maps.Clone(account.verifiedAt)
	refreshed, err := p.syncAccountRuntimeLocked(account, current)
	if err != nil {
		p.mu.Unlock()
		return false, err
	}
	working := cloneRuntime(current)
	changed, apply, err := mutate(account, &working)
	p.mu.Unlock()
	if err != nil {
		return false, err
	}
	if changed || verified {
		if data, err = writeRuntime(account.RuntimePath, working); err != nil {
			return false, err
		}
		p.mu.Lock()
		for key, checkedAt := range applied {
			if !account.verifiedAt[key].After(checkedAt) {
				delete(account.verifiedAt, key)
			}
		}
		p.mu.Unlock()
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	if p.byID[account.ID] != account {
		return false, fmt.Errorf("账户不存在: %s", account.ID)
	}
	synced, err := p.syncAccountRuntimeLocked(account, working)
	if err != nil {
		return false, err
	}
	account.runtimeData = data
	if apply != nil {
		apply(account)
	}
	if changed || refreshed || synced || apply != nil {
		p.notifyLocked()
	}
	return changed, nil
}

func (p *AccountPool) syncAccountRuntimeLocked(account *Account, runtimeState accountRuntimeState) (bool, error) {
	for resourceID := range runtimeState.Resources {
		if owner, exists := p.resources[resourceID]; exists && owner != account.ID {
			return false, fmt.Errorf("资源 %s 已绑定账户 %s", resourceID, owner)
		}
	}
	changed := account.BenefitTier != runtimeState.BenefitTier || !reflect.DeepEqual(account.runtime, runtimeState)
	if !changed {
		for resourceID := range runtimeState.Resources {
			if p.resources[resourceID] != account.ID {
				changed = true
				break
			}
		}
	}
	if !changed {
		for resourceID, owner := range p.resources {
			if owner == account.ID {
				if _, exists := runtimeState.Resources[resourceID]; !exists {
					changed = true
					break
				}
			}
		}
	}
	if !changed {
		return false, nil
	}
	for resourceID, owner := range p.resources {
		if owner == account.ID {
			delete(p.resources, resourceID)
		}
	}
	catalogChanged := account.runtime.BenefitTier != runtimeState.BenefitTier ||
		account.runtime.CatalogFingerprint != runtimeState.CatalogFingerprint
	if account.runtime.Restricted != runtimeState.Restricted && account.Config.Enabled {
		if runtimeState.Restricted != "" {
			account.State, account.stateMessage = AccountRestricted, runtimeState.Restricted
		} else if account.State == AccountRestricted {
			account.State, account.stateMessage = AccountReady, ""
		}
	}
	account.runtime = cloneRuntime(runtimeState)
	account.BenefitTier = runtimeState.BenefitTier
	for resourceID := range runtimeState.Resources {
		p.resources[resourceID] = account.ID
	}
	if catalogChanged {
		account.modelAccessGeneration++
	}
	return true, nil
}

func lockRuntimeState(ctx context.Context, account *Account) (*flock.Flock, error) {
	if account.RuntimePath == "" {
		return nil, nil
	}
	leaseDirectory := filepath.Join(filepath.Dir(account.Directory), ".leases")
	if err := os.MkdirAll(leaseDirectory, 0o700); err != nil {
		return nil, fmt.Errorf("创建账户状态锁目录: %w", err)
	}
	lock := flock.New(filepath.Join(leaseDirectory, filepath.Base(account.Directory)+".runtime.lock"))
	_, err := lock.TryLockContext(ctx, runtimeLockPoll)
	if err != nil {
		return nil, fmt.Errorf("锁定账户运行状态: %w", err)
	}
	return lock, nil
}

func validatePersistentAccountFiles(account *Account) error {
	if account.ConfigPath == "" {
		return nil
	}
	for _, filePath := range []string{account.ConfigPath, account.StoragePath} {
		info, err := os.Stat(filePath)
		if err != nil {
			if os.IsNotExist(err) {
				return fmt.Errorf("%w: %s", ErrAccountNotFound, account.ID)
			}
			return fmt.Errorf("读取账户持久文件: %w", err)
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("%w: %s", ErrAccountNotFound, account.ID)
		}
	}
	return nil
}

func (p *AccountPool) refreshAccountRuntime(ctx context.Context, account *Account) (resultErr error) {
	account.runtimeMu.Lock()
	defer account.runtimeMu.Unlock()
	p.mu.Lock()
	currentAccount := p.byID[account.ID]
	p.mu.Unlock()
	if currentAccount != account {
		return fmt.Errorf("%w: %s", ErrAccountNotFound, account.ID)
	}
	runtimeLock, err := lockRuntimeState(ctx, account)
	if err != nil {
		return err
	}
	defer func() {
		if runtimeLock != nil {
			resultErr = errors.Join(resultErr, runtimeLock.Unlock())
		}
	}()
	if err := validatePersistentAccountFiles(account); err != nil {
		return err
	}
	var current accountRuntimeState
	var data []byte
	if account.RuntimePath == "" {
		current = cloneRuntime(account.runtime)
		current.BenefitTier = account.BenefitTier
	} else {
		if data, err = readRuntimeData(account.RuntimePath); err != nil {
			return err
		}
		if account.runtimeData != nil && bytes.Equal(data, account.runtimeData) {
			return nil
		}
		if current, err = decodeRuntime(data); err != nil {
			return err
		}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.byID[account.ID] != account {
		return fmt.Errorf("%w: %s", ErrAccountNotFound, account.ID)
	}
	changed, err := p.syncAccountRuntimeLocked(account, current)
	if err == nil {
		account.runtimeData = data
	}
	if changed {
		p.notifyLocked()
	}
	return err
}

// GroupedErrors 按原因文字归并错误：原因相同的只保留一条并记下因它失败的账户，按原因首次出现的顺序排列
type GroupedErrors []groupedError

type groupedError struct {
	accountIDs []string
	err        error
}

// Add 记录 accountID 因 err 失败，accountID 为空时只记录原因
func (groups *GroupedErrors) Add(accountID string, err error) {
	index := slices.IndexFunc(*groups, func(group groupedError) bool { return group.err.Error() == err.Error() })
	if index < 0 {
		*groups = append(*groups, groupedError{err: err})
		index = len(*groups) - 1
	}
	if accountID != "" {
		(*groups)[index].accountIDs = append((*groups)[index].accountIDs, accountID)
	}
}

// AccountError 以“账户 <ID>: <原因>”写明失败的账户，供 GroupedErrors.Join 使用
func AccountError(accountIDs string, err error) error {
	return fmt.Errorf("账户 %s: %w", accountIDs, err)
}

// Join 合并为一个错误，每种原因一条，记有账户的原因由 wrap 写明因它失败的全部账户
func (groups GroupedErrors) Join(wrap func(accountIDs string, err error) error) error {
	errs := make([]error, 0, len(groups))
	for _, group := range groups {
		if len(group.accountIDs) == 0 {
			errs = append(errs, group.err)
			continue
		}
		errs = append(errs, wrap(strings.Join(group.accountIDs, ", "), group.err))
	}
	return errors.Join(errs...)
}

type accountRuntimeRefreshResult struct {
	account *Account
	err     error
}

func (p *AccountPool) refreshAccountRuntimes(ctx context.Context, accounts []*Account) []accountRuntimeRefreshResult {
	results := make([]accountRuntimeRefreshResult, len(accounts))
	var refreshes sync.WaitGroup
	for index, account := range accounts {
		refreshes.Add(1)
		go func(index int, account *Account) {
			defer refreshes.Done()
			results[index] = accountRuntimeRefreshResult{account: account, err: p.refreshAccountRuntime(ctx, account)}
		}(index, account)
	}
	refreshes.Wait()
	return results
}

func (p *AccountPool) refreshResource(ctx context.Context, resourceID string) error {
	return p.refreshScopedResource(ctx, resourceID, false, nil)
}

func (p *AccountPool) refreshSelectionResource(ctx context.Context, selection AccountSelection) error {
	if selection.keyAllowed == nil {
		return p.refreshResource(ctx, selection.ResourceID)
	}
	return p.refreshScopedResource(ctx, selection.ResourceID, true, accountSet(selection.keyAllowed))
}

func (p *AccountPool) refreshScopedResource(ctx context.Context, resourceID string, bound bool, allowed map[string]struct{}) error {
	resourceID = strings.TrimSpace(resourceID)
	p.mu.Lock()
	ownerID, exists := p.resources[resourceID]
	owner := p.byID[ownerID]
	p.mu.Unlock()
	if exists {
		if bound && !accountAllowed(allowed, ownerID) {
			return fmt.Errorf("%w: %s", ErrResourceNotFound, resourceID)
		}
		if owner != nil {
			if err := p.refreshAccountRuntime(ctx, owner); err != nil {
				if errors.Is(err, ErrAccountNotFound) {
					p.markStaleAccountUnavailable(owner)
					return fmt.Errorf("%w: %s", ErrResourceNotFound, resourceID)
				}
				return err
			}
			return nil
		}
	}
	refreshErr := p.refreshRuntimes(ctx, bound, allowed)
	p.mu.Lock()
	ownerID, found := p.resources[resourceID]
	p.mu.Unlock()
	if found && (!bound || accountAllowed(allowed, ownerID)) {
		return nil
	}
	return refreshErr
}

func (p *AccountPool) refreshSelectionRuntimes(ctx context.Context, selection AccountSelection) error {
	allowed := make(map[string]struct{}, len(selection.AllowedAccountIDs))
	for _, accountID := range selection.AllowedAccountIDs {
		if accountID = strings.TrimSpace(accountID); accountID != "" {
			allowed[accountID] = struct{}{}
		}
	}
	requestedAccountID := strings.TrimSpace(selection.AccountID)
	modelID := strings.TrimPrefix(strings.TrimSpace(selection.ModelID), "models/")
	p.mu.Lock()
	accounts := make([]*Account, 0, len(p.accounts))
	for _, account := range p.accounts {
		if !account.Config.Enabled || account.State != AccountReady {
			continue
		}
		if requestedAccountID != "" && account.ID != requestedAccountID {
			continue
		}
		if selection.AllowedAccountIDs != nil {
			if _, exists := allowed[account.ID]; !exists {
				continue
			}
		}
		if modelID != "" {
			supported := false
			for _, model := range account.Models {
				if modelMatchesID(model, modelID) &&
					(strings.TrimSpace(selection.Method) == "" || hasMethod(model, selection.Method)) {
					supported = true
					break
				}
			}
			if !supported {
				continue
			}
		}
		accounts = append(accounts, account)
	}
	p.mu.Unlock()
	var failures []error
	for _, result := range p.refreshAccountRuntimes(ctx, accounts) {
		if result.err == nil {
			continue
		}
		if errors.Is(result.err, ErrAccountNotFound) {
			p.markStaleAccountUnavailable(result.account)
			continue
		}
		failures = append(failures, result.err)
	}
	return errors.Join(failures...)
}

func cloneRuntime(value accountRuntimeState) accountRuntimeState {
	result := accountRuntimeState{
		Cooldowns:          make(map[string]CooldownState, len(value.Cooldowns)),
		Resources:          make(map[string]ResourceBinding, len(value.Resources)),
		ModelAccess:        make(map[string]ModelAccess, len(value.ModelAccess)),
		BenefitTier:        value.BenefitTier,
		CatalogFingerprint: value.CatalogFingerprint,
		Proxy:              value.Proxy,
		Restricted:         value.Restricted,
		Drive:              value.Drive,
	}
	if value.Assistant != nil {
		applet := *value.Assistant
		applet.Trajectories = slices.Clone(applet.Trajectories)
		result.Assistant = &applet
	}
	for key, cooldown := range value.Cooldowns {
		result.Cooldowns[key] = cooldown
	}
	for key, binding := range value.Resources {
		if binding.Video != nil {
			metadata := *binding.Video
			binding.Video = &metadata
		}
		result.Resources[key] = binding
	}
	for key, access := range value.ModelAccess {
		result.ModelAccess[key] = access
	}
	return result
}

// accountCatalogFingerprint 返回权益等级与 ListModels 目录的指纹，官网隐藏模型不计入
func accountCatalogFingerprint(tier BenefitTier, models []Model) (string, error) {
	catalog := slices.DeleteFunc(cloneModels(models), func(model Model) bool { return model.Hidden })
	sort.Slice(catalog, func(left int, right int) bool {
		return catalog[left].ID < catalog[right].ID
	})
	data, err := json.Marshal(struct {
		Tier   BenefitTier `json:"tier"`
		Models []Model     `json:"models"`
	}{Tier: tier, Models: catalog})
	if err != nil {
		return "", fmt.Errorf("编码账户模型目录指纹: %w", err)
	}
	return fmt.Sprintf("%x", sha256.Sum256(data)), nil
}

// quotaHeadroomLocked 返回回退选号的额度余量（有效拒绝记录的最小字节数，无记录为 MaxInt64），调用方须持有 mu
func (p *AccountPool) quotaHeadroomLocked(candidate channelCandidate, selection AccountSelection, now time.Time) int64 {
	account := p.accounts[candidate.index]
	cooldown, exists := account.runtime.Cooldowns[ChannelCooldownScope(candidate.channel, selectionAccessScope(selection))]
	if !exists || !cooldown.Active(now) || !now.Before(cooldown.RejectedUntil) {
		return math.MaxInt64
	}
	return cooldown.RejectedSize
}

// selectionCooldown 返回账户在全局或 scope 上对 selection 生效的冷却
// GoogleSearch 为真时同时检查账户级搜索额度冷却键
// IgnoreQuotaCooldown 为真时忽略权限拒绝、套餐限额与每日限额冷却，仅保留非权限拒绝 Fallback 与大小匹配的有效拒绝记录
// 拒绝过同样大小请求的账户取冷却恢复时刻，递增冷却的恢复时刻是估计值，取它与 RejectedUntil 的较早者；与 Fallback 并存时取较晚结束者
func selectionCooldown(account *Account, scope string, selection AccountSelection, now time.Time) (CooldownState, bool) {
	var selected CooldownState
	keys := []string{globalCooldownKey, scope}
	if selection.GoogleSearch {
		keys = append(keys, SearchCooldownScope)
	}
	for _, key := range keys {
		if key == "" {
			continue
		}
		cooldown, exists := account.runtime.Cooldowns[key]
		if !exists || !cooldown.Active(now) || selection.IgnoreQuotaCooldown && strings.HasPrefix(cooldown.Reason, AccountRejectionKind) {
			continue
		}
		if selection.IgnoreQuotaCooldown && RequestQuotaCooldown(cooldown.Reason) {
			blocking := CooldownState{}
			if cooldown.rejects(selection.RequestSize, now) {
				blocking = cooldown
				if cooldown.Level > 0 && cooldown.RejectedUntil.Before(cooldown.Until) {
					blocking.Until = cooldown.RejectedUntil
				}
			}
			if fallback := cooldown.Fallback; fallback != nil && fallback.Active(now) && !strings.HasPrefix(fallback.Reason, AccountRejectionKind) && fallback.Until.After(blocking.Until) {
				blocking = *fallback
			}
			if blocking.Until.IsZero() {
				continue
			}
			cooldown = blocking
		}
		if selected.Until.IsZero() || cooldown.Until.After(selected.Until) {
			selected = cooldown
		}
	}
	return selected, !selected.Until.IsZero()
}

func accountCooldown(account *Account, modelID string, now time.Time) (CooldownState, bool) {
	return selectionCooldown(account, modelID, AccountSelection{}, now)
}

func selectionAccessScope(selection AccountSelection) string {
	if scope := strings.TrimSpace(selection.ModelAccessScope); scope != "" {
		return scope
	}
	return strings.TrimPrefix(strings.TrimSpace(selection.ModelID), "models/")
}

func acquireAccountFileLease(storagePath string) (*flock.Flock, error) {
	if storagePath == "" {
		return nil, nil
	}
	accountDirectory := filepath.Dir(storagePath)
	leaseDirectory := filepath.Join(filepath.Dir(accountDirectory), ".leases")
	if err := os.MkdirAll(leaseDirectory, 0o700); err != nil {
		return nil, fmt.Errorf("创建账户租约目录: %w", err)
	}
	leaseLock := flock.New(filepath.Join(leaseDirectory, filepath.Base(accountDirectory)+".lock"))
	locked, err := leaseLock.TryLock()
	if err != nil {
		return nil, fmt.Errorf("锁定账户租约: %w", err)
	}
	if !locked {
		return nil, ErrAccountLeased
	}
	return leaseLock, nil
}

func acquireAccountPublishLease(account *Account, validate bool) (*AccountPublishLease, error) {
	requestLock, err := acquireAccountFileLease(account.StoragePath)
	if errors.Is(err, ErrAccountLeased) {
		return nil, fmt.Errorf("%w: %s", ErrAccountLeased, account.ID)
	}
	if err != nil {
		return nil, err
	}
	account.runtimeMu.Lock()
	runtimeLock, err := lockRuntimeState(context.Background(), account)
	if err != nil {
		account.runtimeMu.Unlock()
		if requestLock != nil {
			_ = requestLock.Unlock()
		}
		return nil, err
	}
	if validate {
		if err := validatePersistentAccountFiles(account); err != nil {
			if runtimeLock != nil {
				_ = runtimeLock.Unlock()
			}
			account.runtimeMu.Unlock()
			if requestLock != nil {
				_ = requestLock.Unlock()
			}
			return nil, err
		}
	}
	account.persistenceLocked.Store(true)
	return &AccountPublishLease{account: account, requestLock: requestLock, runtimeLock: runtimeLock}, nil
}

// BindProxy 在发布窗口内把代理池绑定写入新账户的运行状态
func (lease *AccountPublishLease) BindProxy(proxy string) error {
	lease.account.runtime.Proxy = proxy
	_, err := writeRuntime(lease.account.RuntimePath, lease.account.runtime)
	return err
}

// Release 结束新账户运行时发布窗口
func (lease *AccountPublishLease) Release() error {
	lease.once.Do(func() {
		lease.account.persistenceLocked.Store(false)
		if lease.runtimeLock != nil {
			lease.err = lease.runtimeLock.Unlock()
		}
		lease.account.runtimeMu.Unlock()
		if lease.requestLock != nil {
			lease.err = errors.Join(lease.err, lease.requestLock.Unlock())
		}
	})
	return lease.err
}

// AcquireAccountRuntimeLease 为账户获取跨进程非阻塞 WAA runtime 文件锁，已被占用时返回 ErrAccountLeased
func AcquireAccountRuntimeLease(accountID string) (*AccountRuntimeLease, error) {
	accountID, err := normalizeAccountEmail(accountID)
	if err != nil {
		return nil, err
	}
	cacheRoot, err := userCacheRoot()
	if err != nil {
		return nil, fmt.Errorf("读取用户缓存目录: %w", err)
	}
	directory := filepath.Join(cacheRoot, "AIStudio2API", "runtime-leases")
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return nil, fmt.Errorf("创建 WAA runtime 租约目录: %w", err)
	}
	lock := flock.New(filepath.Join(directory, accountID+".lock"))
	locked, err := lock.TryLock()
	if err != nil {
		return nil, fmt.Errorf("锁定账户 WAA runtime: %w", err)
	}
	if !locked {
		return nil, fmt.Errorf("%w: %s 已由另一个 AIStudio2API runtime 使用", ErrAccountLeased, accountID)
	}
	return &AccountRuntimeLease{lock: lock}, nil
}

// userCacheRoot 返回当前用户的缓存目录，目录环境变量缺失时按系统账户主目录推导同一位置
func userCacheRoot() (string, error) {
	if directory, err := os.UserCacheDir(); err == nil {
		return directory, nil
	}
	current, err := user.Current()
	if err != nil {
		return "", err
	}
	if !filepath.IsAbs(current.HomeDir) {
		return "", fmt.Errorf("当前用户主目录无效: %q", current.HomeDir)
	}
	switch runtime.GOOS {
	case "windows":
		return filepath.Join(current.HomeDir, "AppData", "Local"), nil
	case "darwin", "ios":
		return filepath.Join(current.HomeDir, "Library", "Caches"), nil
	default:
		return filepath.Join(current.HomeDir, ".cache"), nil
	}
}

// Release 释放账户 WAA runtime 锁
func (lease *AccountRuntimeLease) Release() error {
	lease.once.Do(func() {
		lease.err = lease.lock.Unlock()
	})
	return lease.err
}

func ensureJSONEnd(decoder *json.Decoder) error {
	var trailing any
	err := decoder.Decode(&trailing)
	if errors.Is(err, io.EOF) {
		return nil
	}
	if err == nil {
		return fmt.Errorf("文件包含多个 JSON 值")
	}
	return err
}

func accountEmailID(accountConfig AccountConfig, state StorageState) (string, error) {
	candidate := accountConfig.Label
	if extension, exists, err := state.AuthExtension(); err != nil {
		return "", err
	} else if exists && strings.TrimSpace(extension.Source.Email) != "" {
		candidate = extension.Source.Email
	}
	return normalizeAccountEmail(candidate)
}

func normalizeAccountEmail(candidate string) (string, error) {
	candidate = strings.TrimSpace(candidate)
	address, err := mail.ParseAddress(candidate)
	if err != nil || !strings.EqualFold(address.Address, candidate) {
		return "", fmt.Errorf("账户必须填写 Google 邮箱")
	}
	id := strings.ToLower(address.Address)
	if strings.ContainsAny(id, `<>:"/\|?*`) {
		return "", fmt.Errorf("账户邮箱不能用作目录名: %s", id)
	}
	return id, nil
}

func canonicalAccountModelID(account *Account, modelID string) string {
	for _, model := range account.Models {
		if modelMatchesID(model, modelID) {
			return model.ID
		}
	}
	return modelID
}

func modelAccessState(account *Account, modelID string) ModelAccessState {
	return account.runtime.ModelAccess[canonicalAccountModelID(account, modelID)].State
}

func modelCatalogEntryChanged(current []Model, next []Model, modelID string) bool {
	currentModel, currentFound := findCatalogModel(current, modelID)
	nextModel, nextFound := findCatalogModel(next, modelID)
	return currentFound != nextFound || !reflect.DeepEqual(currentModel, nextModel)
}

func modelAccessCatalogModelID(current []Model, next []Model, modelAccessScope string) string {
	if _, found := findCatalogModel(current, modelAccessScope); found {
		return modelAccessScope
	}
	if _, found := findCatalogModel(next, modelAccessScope); found {
		return modelAccessScope
	}
	separator := strings.LastIndex(modelAccessScope, ":")
	if separator < 0 || separator+1 >= len(modelAccessScope) {
		return modelAccessScope
	}
	modelID := modelAccessScope[separator+1:]
	if _, found := findCatalogModel(current, modelID); found {
		return modelID
	}
	if _, found := findCatalogModel(next, modelID); found {
		return modelID
	}
	return modelAccessScope
}

func catalogEntriesChanged(current []Model, next []Model) bool {
	for _, model := range current {
		if modelCatalogEntryChanged(current, next, model.ID) {
			return true
		}
	}
	for _, model := range next {
		if modelCatalogEntryChanged(current, next, model.ID) {
			return true
		}
	}
	return false
}

func findCatalogModel(models []Model, modelID string) (Model, bool) {
	for _, model := range models {
		if modelMatchesID(model, modelID) {
			return model, true
		}
	}
	return Model{}, false
}

func benefitTierPriority(tier BenefitTier) int {
	switch tier {
	case BenefitTierFree:
		return 0
	case BenefitTierPlus:
		return 1
	case BenefitTierPro:
		return 2
	case BenefitTierUltra:
		return 3
	default:
		return 4
	}
}

func cloneCooldowns(cooldowns map[string]CooldownState) map[string]CooldownState {
	if len(cooldowns) == 0 {
		return nil
	}
	return maps.Clone(cooldowns)
}

func fileExists(filePath string) bool {
	info, err := os.Stat(filePath)
	return err == nil && !info.IsDir()
}

func timePointer(value time.Time) *time.Time {
	copy := value
	return &copy
}
