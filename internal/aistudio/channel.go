package aistudio

import (
	"context"
	"maps"
	"slices"
	"sort"
	"strings"
	"time"

	appconfig "github.com/Mag1cFall/AIStudio2API/internal/config"
)

// Channel 表示生成请求的上游额度来源
type Channel string

const (
	// ChannelPlayground 表示官网 Playground 的 GenerateContent
	ChannelPlayground Channel = "playground"
	// ChannelBuild 表示官网 Build 应用代理的 Gemini API 调用
	ChannelBuild Channel = "build"
	// ChannelAssistant 表示官网 Build 写代码助手，只服务 -build 模型
	ChannelAssistant Channel = "assistant"
)

// ChannelCooldownScope 返回通道在作用域上的冷却键，Build 使用 build:<作用域>
func ChannelCooldownScope(channel Channel, scope string) string {
	scope = strings.TrimSpace(scope)
	if channel == ChannelBuild && scope != "" {
		return ModelAccessKey(string(ChannelBuild), scope)
	}
	return scope
}

// channelCandidate 表示一个账户与通道组合
type channelCandidate struct {
	index   int
	channel Channel
}

// SetUpstreamChannels 设置生成请求按顺序启用的上游通道
func (p *AccountPool) SetUpstreamChannels(channels []Channel) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.channels = append([]Channel(nil), channels...)
	p.notifyLocked()
}

// SetModelChannels 设置模型限定使用的上游通道，键为模型 ID
func (p *AccountPool) SetModelChannels(channels map[string]Channel) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.modelChannels = maps.Clone(channels)
	p.notifyLocked()
}

// SetModelAccounts 设置模型可用的账户 ID，手动绑定只能缩小符合权益的账户范围
func (p *AccountPool) SetModelAccounts(accounts map[string][]string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.modelAccounts = maps.Clone(accounts)
	p.notifyLocked()
}

// SetAccountOrder 设置 fill-first 依次使用的账户 ID
func (p *AccountPool) SetAccountOrder(accountIDs []string) {
	order := make(map[string]int, len(accountIDs))
	for rank, accountID := range accountIDs {
		order[accountID] = rank
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.accountOrder = order
	p.notifyLocked()
}

type apiKeyContextKey struct{}

// ContextWithAPIKey 返回带有请求所用 API key 的上下文，账户池只在该 key 绑定的账户中选号
func ContextWithAPIKey(ctx context.Context, key string) context.Context {
	return context.WithValue(ctx, apiKeyContextKey{}, key)
}

// APIKeyFromContext 返回请求上下文中所用的 API key，没有时为空
func APIKeyFromContext(ctx context.Context) string {
	key, _ := ctx.Value(apiKeyContextKey{}).(string)
	return key
}

type accountContextKey struct{}

// ContextWithAccount 返回带有请求指定账户的上下文，账户池只用该账户
func ContextWithAccount(ctx context.Context, accountID string) context.Context {
	return context.WithValue(ctx, accountContextKey{}, accountID)
}

// contextAccount 返回请求上下文中指定的账户 ID，没有指定时为空
func contextAccount(ctx context.Context) string {
	accountID, _ := ctx.Value(accountContextKey{}).(string)
	return accountID
}

type accountScopeContextKey struct{}

// ContextWithAccountScope 返回带有准入时账户范围快照的上下文，密钥热更新后在途请求不会超出该范围
func ContextWithAccountScope(ctx context.Context, accountIDs []string) context.Context {
	return context.WithValue(ctx, accountScopeContextKey{}, append([]string{}, accountIDs...))
}

// ContextWithSelectionScope 将 source 中的 API key、准入账户范围快照与指定账户复制到 ctx
// 供跨请求或后台操作沿用发起请求时的选号范围
func ContextWithSelectionScope(ctx, source context.Context) context.Context {
	if key, ok := source.Value(apiKeyContextKey{}).(string); ok {
		ctx = ContextWithAPIKey(ctx, key)
	}
	if scope, ok := source.Value(accountScopeContextKey{}).([]string); ok {
		ctx = ContextWithAccountScope(ctx, scope)
	}
	if accountID := contextAccount(source); accountID != "" {
		ctx = ContextWithAccount(ctx, accountID)
	}
	return ctx
}

// SetAPIKeyAccounts 设置各 API key 可用的账户 ID，未列出的 key 可用全部账户
func (p *AccountPool) SetAPIKeyAccounts(accounts map[string][]string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.apiKeyAccounts = maps.Clone(accounts)
	p.notifyLocked()
}

// SetGenerateContentAccounts 设置被迁移到任务接口的模型改走 GenerateContent 的账户
func (p *AccountPool) SetGenerateContentAccounts(accountIDs []string) {
	accounts := make(map[string]bool, len(accountIDs))
	for _, accountID := range accountIDs {
		accounts[accountID] = true
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.generateContentAccounts = accounts
}

// SetBuildChatAccounts 设置专用于 -build 对话模型的账户（-build 与其余模型自动选号互斥）
// 号池中不存在任何已配置的专用账户时不作区分
func (p *AccountPool) SetBuildChatAccounts(accountIDs []string) {
	accounts := make(map[string]bool, len(accountIDs))
	for _, accountID := range accountIDs {
		accounts[accountID] = true
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.buildChatAccounts = accounts
	p.notifyLocked()
}

// routeFor 返回 route 在租约账户上的实际选路
func (l *AccountLease) routeFor(route InteractionRouting) InteractionRouting {
	l.pool.mu.Lock()
	defer l.pool.mu.Unlock()
	return l.pool.routeForLocked(l.account.ID, route)
}

// routeForLocked 返回 route 在账户上的实际选路，账户配置为改走 GenerateContent 时将任务接口的模型目标切回 GenerateContent，调用方持有 p.mu
func (p *AccountPool) routeForLocked(accountID string, route InteractionRouting) InteractionRouting {
	if route.IsModel() && route.IsTask() && p.generateContentAccounts[accountID] {
		return ResolveInteractionRouting(0, false)
	}
	return route
}

// interactionRouteLocked 判断账户按自己的目录与发送方式设置经 Interaction 接口发送 modelID（图片保持内联），调用方持有 p.mu
func (p *AccountPool) interactionRouteLocked(account *Account, modelID string) bool {
	modelID = strings.TrimPrefix(strings.TrimSpace(modelID), "models/")
	for _, model := range account.Models {
		if modelMatchesID(model, modelID) {
			return p.routeForLocked(account.ID, interactionRouting(model, GenerationDefaults{}, ChannelPlayground)).IsInteraction()
		}
	}
	return false
}

// apiKeyAllowedLocked 返回请求 API key 准入快照与当前绑定交集后的账户范围，均未绑定时 bound 为 false，调用方持有 p.mu
func (p *AccountPool) apiKeyAllowedLocked(ctx context.Context) ([]string, bool) {
	var allowed []string
	if scope, bound := ctx.Value(accountScopeContextKey{}).([]string); bound {
		allowed = append([]string{}, scope...)
	}
	key, _ := ctx.Value(apiKeyContextKey{}).(string)
	if keyScope, keyBound := p.apiKeyAccounts[key]; keyBound {
		allowed = narrowedAccounts(allowed, keyScope)
	}
	return allowed, allowed != nil
}

// apiKeyScope 返回请求 API key 是否绑定了账户，以及允许的账户集合
func (p *AccountPool) apiKeyScope(ctx context.Context) (bool, map[string]struct{}) {
	p.mu.Lock()
	scope, bound := p.apiKeyAllowedLocked(ctx)
	p.mu.Unlock()
	if !bound {
		return false, nil
	}
	return true, accountSet(scope)
}

func accountSet(accountIDs []string) map[string]struct{} {
	allowed := make(map[string]struct{}, len(accountIDs))
	for _, accountID := range accountIDs {
		if accountID = strings.TrimSpace(accountID); accountID != "" {
			allowed[accountID] = struct{}{}
		}
	}
	return allowed
}

func accountAllowed(allowed map[string]struct{}, accountID string) bool {
	_, ok := allowed[accountID]
	return ok
}

// ScopedSelection 把请求指定的账户、所用 API key 与单模型绑定的账户并入选择，指定账户与绑定资源的选择不受模型绑定限制
// 模型组（Models 非空）只并入请求级 API key 限制，各成员的 MODEL_ACCOUNTS 与 build 专用账户限制在逐成员选号时分别判断
func (p *AccountPool) ScopedSelection(ctx context.Context, selection AccountSelection) AccountSelection {
	if selection.AccountID == "" {
		selection.AccountID = contextAccount(ctx)
	}
	p.mu.Lock()
	keyScope, keyBound := p.apiKeyAllowedLocked(ctx)
	var modelScope []string
	var modelBound bool
	if len(selection.Models) == 0 {
		modelScope, modelBound = p.modelScopeLocked(selection.ModelID)
	}
	p.mu.Unlock()
	if keyBound {
		selection.keyAllowed = keyScope
		selection.AllowedAccountIDs = narrowedAccounts(selection.AllowedAccountIDs, keyScope)
	}
	if modelBound && selection.AccountID == "" && selection.ResourceID == "" {
		selection.AllowedAccountIDs = narrowedAccounts(selection.AllowedAccountIDs, modelScope)
	}
	return selection
}

// modelScopeLocked 返回模型自动选号允许的账户 ID，调用方持有 p.mu
// 按 MODEL_ACCOUNTS 与号池现有 -build 专用账户综合筛选，均未限定时 bound 为 false
func (p *AccountPool) modelScopeLocked(modelID string) (scope []string, bound bool) {
	modelID = strings.TrimPrefix(strings.TrimSpace(modelID), "models/")
	scope, bound = p.modelAccounts[modelID]
	return p.buildScopeLocked(modelID, scope, bound)
}

// buildScopeLocked 保留 Build 专用账户隔离，供手动范围和自动名单共同使用。
func (p *AccountPool) buildScopeLocked(modelID string, scope []string, bound bool) ([]string, bool) {
	if modelID == "" || len(p.buildChatAccounts) == 0 || !slices.ContainsFunc(p.accounts, func(account *Account) bool { return p.buildChatAccounts[account.ID] }) {
		return scope, bound
	}
	if !bound {
		scope = make([]string, 0, len(p.accounts))
		for _, account := range p.accounts {
			scope = append(scope, account.ID)
		}
	}
	build := IsAssistantModelID(modelID)
	return slices.DeleteFunc(slices.Clone(scope), func(accountID string) bool { return p.buildChatAccounts[accountID] != build }), true
}

// narrowedAccounts 返回 allowed 中属于 scope 的账户，allowed 为 nil 时返回 scope 的非 nil 副本
func narrowedAccounts(allowed []string, scope []string) []string {
	if allowed == nil {
		return append([]string{}, scope...)
	}
	return slices.DeleteFunc(slices.Clone(allowed), func(id string) bool { return !slices.Contains(scope, id) })
}

// SetBuildCatalog 保存账户 Build 代理返回的 Gemini API 模型目录
func (p *AccountPool) SetBuildCatalog(accountID string, models []Model) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	account := p.byID[accountID]
	if account == nil {
		return ErrAccountNotFound
	}
	p.subscriptionModes = nil
	account.buildModels = cloneModels(models)
	p.notifyLocked()
	return nil
}

// BuildEnabled 返回 Build 通道是否启用
func (p *AccountPool) BuildEnabled() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.channelEnabledLocked(ChannelBuild)
}

// PlaygroundEnabled 返回 Playground 通道是否启用
func (p *AccountPool) PlaygroundEnabled() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.channelEnabledLocked(ChannelPlayground)
}

// Channel 返回租约本次使用的上游通道
func (l *AccountLease) Channel() Channel {
	if l == nil || l.channel == "" {
		return ChannelPlayground
	}
	return l.channel
}

// CooldownScope 返回租约通道在模型作用域上的冷却键
func (l *AccountLease) CooldownScope(scope string) string {
	return ChannelCooldownScope(l.Channel(), scope)
}

// channelEnabledLocked 判断通道是否启用（ChannelAssistant 恒启用），调用方持有 p.mu
func (p *AccountPool) channelEnabledLocked(channel Channel) bool {
	if channel == ChannelAssistant {
		return true
	}
	if len(p.channels) == 0 {
		return channel == ChannelPlayground
	}
	return slices.Contains(p.channels, channel)
}

// enabledChannelsLocked 返回当前启用的通道列表（未配置时默认仅 Playground），调用方持有 p.mu
func (p *AccountPool) enabledChannelsLocked() []Channel {
	if len(p.channels) == 0 {
		return []Channel{ChannelPlayground}
	}
	return p.channels
}

// generationChannelSelection 判断选择是否属于按通道调度的生成请求
func generationChannelSelection(selection AccountSelection) bool {
	return strings.TrimSpace(selection.ModelID) != "" && selection.Method == "generateContent" &&
		strings.TrimSpace(selection.ModelAccessScope) == "" && strings.TrimSpace(selection.ResourceID) == "" &&
		strings.TrimSpace(selection.Capability) == "" && !selection.PlaygroundOnly
}

// buildMethods 表示经 Build 代理调用、只服务 Playground 目录没有的模型的上游方法
var buildMethods = []string{"embedContent", "bidiGenerateContent", "bidiGenerateMusic", "countTokens"}

// buildMethodSelection 判断选择是否为 embedding、实时或计数方法，这类选择的 Build 组合只服务 Build 独有模型
func buildMethodSelection(selection AccountSelection) bool {
	return strings.TrimSpace(selection.ModelID) != "" && slices.Contains(buildMethods, selection.Method) &&
		strings.TrimSpace(selection.Capability) == "" && !selection.PlaygroundOnly
}

// selectionChannelsLocked 返回选择可用的通道顺序（优先通道在前、限定通道只用该通道），调用方持有 p.mu
func (p *AccountPool) selectionChannelsLocked(selection AccountSelection) []Channel {
	if p.assistantSelectionLocked(selection) {
		return []Channel{ChannelAssistant}
	}
	if !generationChannelSelection(selection) {
		if buildMethodSelection(selection) && p.channelEnabledLocked(ChannelBuild) {
			if selection.Method == "embedContent" || selection.Channel == ChannelBuild {
				return []Channel{ChannelBuild}
			}
			return []Channel{ChannelPlayground, ChannelBuild}
		}
		return []Channel{ChannelPlayground}
	}
	limited, restricted := p.modelChannels[strings.TrimPrefix(strings.TrimSpace(selection.ModelID), "models/")]
	if selection.Channel != "" {
		if p.channelEnabledLocked(selection.Channel) && (!restricted || limited == selection.Channel) {
			return []Channel{selection.Channel}
		}
		return nil
	}
	channels := p.enabledChannelsLocked()
	if restricted {
		if slices.Contains(channels, limited) {
			return []Channel{limited}
		}
		return nil
	}
	if selection.PreferredChannel == "" || !slices.Contains(channels, selection.PreferredChannel) {
		return channels
	}
	ordered := []Channel{selection.PreferredChannel}
	for _, channel := range channels {
		if channel != selection.PreferredChannel {
			ordered = append(ordered, channel)
		}
	}
	return ordered
}

// preferredChannelOpenLocked 判断账户优先通道支持选择且未冷却，调用方持有 p.mu
func (p *AccountPool) preferredChannelOpenLocked(account *Account, selection AccountSelection, now time.Time) bool {
	preferred := selection.PreferredChannel
	if preferred == "" || !slices.Contains(p.selectionChannelsLocked(selection), preferred) ||
		!p.channelSupportsLocked(account, preferred, selection) {
		return false
	}
	_, cooling := selectionCooldown(account, ChannelCooldownScope(preferred, selectionAccessScope(selection)), selection, now)
	return !cooling
}

// channelSupportsLocked 判断账户的指定通道目录是否支持选择，调用方持有 p.mu
func (p *AccountPool) channelSupportsLocked(account *Account, channel Channel, selection AccountSelection) bool {
	if strings.TrimSpace(selection.ModelID) == "" {
		return channel == ChannelPlayground
	}
	if !selection.anyTier && !p.subscriptionAllowedLocked(selection.ModelID, account.BenefitTier) {
		return false
	}
	switch channel {
	case ChannelPlayground:
		if generationChannelSelection(selection) && !p.channelEnabledLocked(ChannelPlayground) {
			return false
		}
		return accountSupportsSelection(account, selection)
	case ChannelBuild:
		if buildMethodSelection(selection) {
			return p.channelEnabledLocked(ChannelBuild) && (p.buildSupportsMethodLocked(account, selection.ModelID, selection.Method) ||
				selection.Channel == ChannelBuild && buildCatalogHasMethod(account, selection.ModelID, selection.Method))
		}
		return generationChannelSelection(selection) && p.channelEnabledLocked(ChannelBuild) &&
			p.buildSupportsModelLocked(account, selection.ModelID, selection.anyTier)
	case ChannelAssistant:
		return accountSupportsSelection(account, selection)
	default:
		return false
	}
}

// selectionOptions 返回 selection 要评估的有序单模型选择；模型组逐项并入外层请求级限制，单模型直接返回自身
func selectionOptions(selection AccountSelection) []AccountSelection {
	if len(selection.Models) == 0 {
		return []AccountSelection{selection}
	}
	options := make([]AccountSelection, len(selection.Models))
	for i, opt := range selection.Models {
		options[i] = effectiveOption(selection, opt)
	}
	return options
}

// effectiveOption 把外层请求级约束并入模型组成员选择，保留成员自身的模型、通道与 Drive 策略
func effectiveOption(outer, opt AccountSelection) AccountSelection {
	opt.ModelID = strings.TrimPrefix(strings.TrimSpace(opt.ModelID), "models/")
	opt.Models = nil
	opt.ModelAccessScope = ""
	opt.AccountID = outer.AccountID
	opt.ResourceID = outer.ResourceID
	opt.AllowedAccountIDs = outer.AllowedAccountIDs
	opt.keyAllowed = outer.keyAllowed
	opt.Method = outer.Method
	opt.Capability = outer.Capability
	opt.RequestSize = outer.RequestSize
	opt.IgnoreQuotaCooldown = outer.IgnoreQuotaCooldown
	opt.anyTier = outer.anyTier
	opt.anyState = outer.anyState
	if outer.RequireDrive {
		opt.RequireDrive = true
	}
	opt.CopyResourceID = outer.CopyResourceID
	if outer.PlaygroundOnly {
		opt.PlaygroundOnly = true
		opt.PreferredChannel = ""
	}
	return opt
}

// modelAllowedForAccountLocked 判断 account 是否满足 opt 的 MODEL_ACCOUNTS 与 -build 专用账户限定，调用方持有 p.mu
func (p *AccountPool) modelAllowedForAccountLocked(account *Account, opt AccountSelection) bool {
	if opt.AccountID != "" || opt.ResourceID != "" || opt.ModelID == "" {
		return true
	}
	scope, bound := p.modelScopeLocked(opt.ModelID)
	return !bound || slices.Contains(scope, account.ID)
}

// accountOptionPickLocked 按顺序在 account 上寻找首个允许、受支持且（checkCooldown 为真时）未冷却的 (option, channel)
// supported 为真表示至少有一个允许且受支持的 (option, channel)；全部冷却时返回最早恢复的冷却状态；driveSkipped 为真表示至少一个成员因缺少 Drive 被跳过
func (p *AccountPool) accountOptionPickLocked(account *Account, selection AccountSelection, now time.Time, checkCooldown bool) (picked AccountSelection, channel Channel, earliest CooldownState, supported bool, driveSkipped bool) {
	isGroup := len(selection.Models) > 0
	for _, opt := range selectionOptions(selection) {
		if isGroup && !p.modelAllowedForAccountLocked(account, opt) {
			continue
		}
		if isGroup && !opt.anyState && opt.AccountID == "" && opt.ResourceID == "" &&
			p.needsDriveLocked(account, opt) && p.driveRankLocked(account, now) == driveRankUnavailable {
			driveSkipped = true
			continue
		}
		scope := selectionAccessScope(opt)
		for _, ch := range p.selectionChannelsLocked(opt) {
			if !p.channelSupportsLocked(account, ch, opt) {
				continue
			}
			supported = true
			if !checkCooldown {
				return opt, ch, CooldownState{}, true, driveSkipped
			}
			cooldown, active := selectionCooldown(account, ChannelCooldownScope(ch, scope), opt, now)
			if !active {
				return opt, ch, CooldownState{}, true, driveSkipped
			}
			if earliest.Until.IsZero() || cooldown.Until.Before(earliest.Until) {
				earliest = cooldown
			}
		}
	}
	return AccountSelection{}, "", earliest, supported, driveSkipped
}

// accountSupportsChannelsLocked 判断账户在 channels 中至少有一个通道支持选择，调用方持有 p.mu
func (p *AccountPool) accountSupportsChannelsLocked(account *Account, channels []Channel, selection AccountSelection) bool {
	for _, channel := range channels {
		if p.channelSupportsLocked(account, channel, selection) {
			return true
		}
	}
	return false
}

// accountSupportsAnyChannelLocked 判断账户至少有一个可用通道支持选择，调用方持有 p.mu
func (p *AccountPool) accountSupportsAnyChannelLocked(account *Account, selection AccountSelection) bool {
	_, _, _, supported, _ := p.accountOptionPickLocked(account, selection, time.Now(), false)
	return supported
}

// accountChannelCooldownLocked 返回账户全部支持通道均冷却时最早恢复的冷却，调用方持有 p.mu
func (p *AccountPool) accountChannelCooldownLocked(account *Account, selection AccountSelection, now time.Time) (CooldownState, bool) {
	_, ch, earliest, supported, _ := p.accountOptionPickLocked(account, selection, now, true)
	if !supported || ch != "" {
		return CooldownState{}, false
	}
	return earliest, !earliest.Until.IsZero()
}

// channelCandidatesLocked 按 indices 与通道顺序展开候选，调用方持有 p.mu
// round-robin 策略按作用域内 (账户, 通道) 最近使用时间最久者优先排序
func (p *AccountPool) channelCandidatesLocked(indices []int, selection AccountSelection) []channelCandidate {
	channels := p.selectionChannelsLocked(selection)
	candidates := make([]channelCandidate, 0, len(indices)*len(channels))
	for _, index := range indices {
		for _, channel := range channels {
			candidates = append(candidates, channelCandidate{index: index, channel: channel})
		}
	}
	if !p.roundRobinLocked() || len(indices) <= 1 && len(channels) <= 1 {
		return candidates
	}
	scope := selectionAccessScope(selection)
	byPair := p.lastUsed[scope]
	rank := func(channel Channel) int { return slices.Index(channels, channel) }
	sort.SliceStable(candidates, func(left, right int) bool {
		leftID := p.accounts[candidates[left].index].ID
		rightID := p.accounts[candidates[right].index].ID
		leftUsed := byPair[channelUseKey{accountID: leftID, channel: candidates[left].channel}]
		rightUsed := byPair[channelUseKey{accountID: rightID, channel: candidates[right].channel}]
		if diff := compareLastUsed(leftUsed, rightUsed); diff != 0 {
			return diff < 0
		}
		if leftID != rightID {
			return leftID < rightID
		}
		return rank(candidates[left].channel) < rank(candidates[right].channel)
	})
	if p.routingStrategy == appconfig.RoutingNeonAdaptive && len(selection.PlaygroundPenalty) > 0 {
		// 只重排 Playground 占用的位置，保留其他通道的顺序和同档账户的轮询顺序。
		playground := make([]channelCandidate, 0, len(indices))
		for _, c := range candidates {
			if c.channel == ChannelPlayground {
				playground = append(playground, c)
			}
		}
		sort.SliceStable(playground, func(i, j int) bool {
			return selection.PlaygroundPenalty[p.accounts[playground[i].index].ID] < selection.PlaygroundPenalty[p.accounts[playground[j].index].ID]
		})
		for i, c := range candidates {
			if c.channel == ChannelPlayground {
				candidates[i], playground = playground[0], playground[1:]
			}
		}
	}
	return candidates
}

// AssistantModel 判断模型是否为经 Build 写代码助手生成的 -build 模型
func (p *AccountPool) AssistantModel(modelID string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.assistantModelLocked(modelID)
}

// assistantModelLocked 判断模型是否带 assistant_route 能力，调用方持有 p.mu
func (p *AccountPool) assistantModelLocked(modelID string) bool {
	return p.modelCapabilityLocked(modelID, "assistant_route")
}

// assistantSelectionLocked 判断选择是否为经写代码助手发送的 -build 模型生成，调用方持有 p.mu
func (p *AccountPool) assistantSelectionLocked(selection AccountSelection) bool {
	return selection.Method == "generateContent" && p.assistantModelLocked(selection.ModelID)
}

// assistantBusyLocked 判断账户是否正在运行另一轮 -build 生成（同账户串行），调用方持有 p.mu
func (p *AccountPool) assistantBusyLocked(account *Account, selection AccountSelection) bool {
	return account.assistantBusy && p.assistantSelectionLocked(selection)
}

// modelCapabilityLocked 返回目录中首个同 ID 模型的能力标记，调用方持有 p.mu
func (p *AccountPool) modelCapabilityLocked(modelID string, capability string) bool {
	modelID = strings.TrimPrefix(strings.TrimSpace(modelID), "models/")
	if modelID == "" {
		return false
	}
	for _, account := range p.accounts {
		for _, model := range account.Models {
			if model.ID == modelID {
				return model.Capabilities[capability]
			}
		}
	}
	return false
}

// buildSupportsModelLocked 判断账户 Build 目录可经生成调用模型，anyTier 为 true 时忽略权益，调用方持有 p.mu
func (p *AccountPool) buildSupportsModelLocked(account *Account, modelID string, anyTier bool) bool {
	modelID = strings.TrimPrefix(strings.TrimSpace(modelID), "models/")
	found := false
	for _, model := range account.buildModels {
		if model.ID == modelID && hasMethod(model, "generateContent") {
			found = true
			break
		}
	}
	if !found {
		return false
	}
	for _, model := range account.Models {
		if modelMatchesID(model, modelID) {
			return !buildExcludedPlaygroundModel(model) && (anyTier || modelAllowedByTier(model, account.BenefitTier))
		}
	}
	for _, candidate := range p.accounts {
		for _, model := range candidate.Models {
			if modelMatchesID(model, modelID) {
				return !buildExcludedPlaygroundModel(model) && (anyTier || modelAllowedByTier(model, account.BenefitTier))
			}
		}
	}
	return !buildRequiresSpecialTool(modelID)
}

// buildExcludedPlaygroundModel 判断 Playground 目录模型是否经 Build 未接入的 Interaction 接口发送或输出转写
func buildExcludedPlaygroundModel(model Model) bool {
	return interactionRouting(model, GenerationDefaults{}, ChannelPlayground).IsInteraction() || model.Capabilities["transcription_output"]
}

// buildRequiresSpecialTool 判断 Build 独有模型是否只能配合 Computer Use 等专用工具调用
func buildRequiresSpecialTool(modelID string) bool {
	return strings.Contains(modelID, "computer-use")
}

// buildCatalogHasMethod 判断账户 Build 目录的模型提供方法
func buildCatalogHasMethod(account *Account, modelID string, method string) bool {
	modelID = strings.TrimPrefix(strings.TrimSpace(modelID), "models/")
	return slices.ContainsFunc(account.buildModels, func(model Model) bool { return model.ID == modelID && hasMethod(model, method) })
}

// buildSupportsMethodLocked 判断账户 Build 目录可经指定方法调用 Playground 缺失的模型，调用方持有 p.mu
func (p *AccountPool) buildSupportsMethodLocked(account *Account, modelID string, method string) bool {
	modelID = strings.TrimPrefix(strings.TrimSpace(modelID), "models/")
	if p.hasPlaygroundModelLocked(modelID) {
		return false
	}
	for _, model := range account.buildModels {
		if model.ID == modelID && hasMethod(model, method) {
			return true
		}
	}
	return false
}

// buildPublicMethods 返回 Build 独有 embedding 与实时模型在公开目录中可调用的方法
func buildPublicMethods(model Model) []string {
	var methods []string
	for _, method := range model.Methods {
		if !slices.Contains(buildMethods, method) {
			continue
		}
		if method == "embedContent" {
			methods = append(methods, "batchEmbedContents")
		}
		methods = append(methods, method)
	}
	return methods
}

// buildOnlyModelsLocked 返回启用账户 Build 目录中 Playground 缺失的可服务模型，调用方持有 p.mu
func (p *AccountPool) buildOnlyModelsLocked() []Model {
	if !p.channelEnabledLocked(ChannelBuild) {
		return nil
	}
	var models []Model
	seen := make(map[string]struct{})
	for _, account := range p.accounts {
		if !account.Config.Enabled {
			continue
		}
		for _, model := range account.buildModels {
			if _, exists := seen[model.ID]; exists || p.hasPlaygroundModelLocked(model.ID) {
				continue
			}
			listed := cloneModel(model)
			if !hasMethod(model, "generateContent") {
				listed.Methods = buildPublicMethods(model)
			} else if !p.buildSupportsModelLocked(account, model.ID, false) {
				continue
			}
			if len(listed.Methods) == 0 {
				continue
			}
			seen[model.ID] = struct{}{}
			models = append(models, listed)
		}
	}
	return models
}

// hasPlaygroundModelLocked 判断任意账户的 Playground 目录是否含 modelID，调用方持有 p.mu
func (p *AccountPool) hasPlaygroundModelLocked(modelID string) bool {
	for _, account := range p.accounts {
		for _, model := range account.Models {
			if modelMatchesID(model, modelID) {
				return true
			}
		}
	}
	return false
}

// BidiMethod 返回模型的实时方法：Build 目录以 bidiGenerateMusic 提供的模型为实时音乐，其余为 bidiGenerateContent
func (p *AccountPool) BidiMethod(modelID string) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.hasBuildModelLocked(strings.TrimPrefix(strings.TrimSpace(modelID), "models/"), "bidiGenerateMusic") {
		return "bidiGenerateMusic"
	}
	return "bidiGenerateContent"
}

// AccountListsModel 判断账户目录中有该模型 ID 的条目，别名不算
func (p *AccountPool) AccountListsModel(accountID string, modelID string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	account := p.byID[strings.TrimSpace(accountID)]
	return account != nil && slices.ContainsFunc(account.Models, func(model Model) bool { return model.ID == modelID })
}

// AccountsListingModel 返回目录中有该模型 ID 条目的账户 ID，别名不算
func (p *AccountPool) AccountsListingModel(modelID string) []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	var accountIDs []string
	for _, account := range p.accounts {
		if slices.ContainsFunc(account.Models, func(model Model) bool { return model.ID == modelID }) {
			accountIDs = append(accountIDs, account.ID)
		}
	}
	return accountIDs
}

// ModelHasCapability 判断任一账户目录中的模型具备目录能力
func (p *AccountPool) ModelHasCapability(modelID string, capability string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.hasModelCapabilityLocked(strings.TrimPrefix(strings.TrimSpace(modelID), "models/"), capability)
}

// OutputContinuationRounds 返回请求按自动续写需要的轮数，不需要续写时为 1
// 每轮累加 continuationStep 个输出 token，0 时按官网的 32768
func (p *AccountPool) OutputContinuationRounds(modelID string, maxOutputTokens *int64, continuationStep int64) int {
	modelID = strings.TrimPrefix(strings.TrimSpace(modelID), "models/")
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, account := range p.accounts {
		for _, model := range account.Models {
			if modelMatchesID(model, modelID) && model.Capabilities["output_continuation"] && model.OutputTokenLimit > 0 {
				step := officialContinuationStep
				if continuationStep > 0 {
					step = continuationStep
				}
				total := max(model.InputTokenLimit, model.OutputTokenLimit)
				if requested := positiveSetting(maxOutputTokens); requested != nil {
					total = min(*requested, total)
				}
				return max(1, int((total+step-1)/step))
			}
		}
	}
	return 1
}

// hasBuildModelLocked 判断启用 Build 通道下是否存在可服务的 Build 模型，调用方持有 p.mu
func (p *AccountPool) hasBuildModelLocked(modelID string, method string) bool {
	if !p.channelEnabledLocked(ChannelBuild) {
		return false
	}
	for _, account := range p.accounts {
		for _, model := range account.buildModels {
			if model.ID != modelID || method != "" && !hasMethod(model, method) {
				continue
			}
			if hasMethod(model, "generateContent") && p.buildSupportsModelLocked(account, modelID, false) {
				return true
			}
			for _, served := range buildMethods {
				if (method == "" || method == served) && p.buildSupportsMethodLocked(account, modelID, served) {
					return true
				}
			}
		}
	}
	return false
}

// modelSelection 返回目录按模型方法发起的选择：有 generateContent 的按生成，其余按 Build 代理方法，anyTier 为 true 时不检查账户权益
func modelSelection(modelID string, methods []string, anyTier bool) AccountSelection {
	selection := AccountSelection{ModelID: modelID, anyTier: anyTier}
	if slices.Contains(methods, "generateContent") {
		selection.Method = "generateContent"
	} else if index := slices.IndexFunc(buildMethods, func(method string) bool { return slices.Contains(methods, method) }); index >= 0 {
		selection.Method = buildMethods[index]
	}
	return selection
}

// preferredSelectionMethod 返回 current 与 methods 中按 modelSelection 优先级更高的路由方法
func preferredSelectionMethod(current string, methods []string) string {
	if current == "generateContent" || slices.Contains(methods, "generateContent") {
		return "generateContent"
	}
	for _, method := range buildMethods {
		if current == method || slices.Contains(methods, method) {
			return method
		}
	}
	return current
}

// callableModelsLocked 返回 targets 中各账户按选号规则可调用的模型 ID（已排序），调用方持有 p.mu
// 忽略账户启用、状态与冷却；与选号共用模型绑定、通道规则及已启用的 Build 目录
func (p *AccountPool) callableModelsLocked(targets []*Account) map[string][]string {
	buildEnabled := p.channelEnabledLocked(ChannelBuild)
	methodHint := 0
	if len(p.accounts) > 0 {
		methodHint = len(p.accounts[0].Models)
	}
	methodByID := make(map[string]string, methodHint)
	for _, account := range p.accounts {
		for i := range account.Models {
			m := &account.Models[i]
			methodByID[m.ID] = preferredSelectionMethod(methodByID[m.ID], m.Methods)
		}
		if buildEnabled {
			for i := range account.buildModels {
				m := &account.buildModels[i]
				methodByID[m.ID] = preferredSelectionMethod(methodByID[m.ID], m.Methods)
			}
		}
	}
	type route struct {
		selection AccountSelection
		channels  []Channel
	}
	routes := make(map[string]route, len(methodByID))
	routeFor := func(id string) route {
		if cached, ok := routes[id]; ok {
			return cached
		}
		selection := AccountSelection{ModelID: id, Method: methodByID[id]}
		resolved := route{selection: selection, channels: p.selectionChannelsLocked(selection)}
		routes[id] = resolved
		return resolved
	}
	callable := make(map[string][]string, len(targets))
	for _, account := range targets {
		ids := make([]string, 0, len(account.Models))
		var added map[string]struct{}
		if buildEnabled && len(account.buildModels) > 0 {
			added = make(map[string]struct{}, len(account.Models)+len(account.buildModels))
		}
		for index := range account.Models {
			model := &account.Models[index]
			if scope, bound := p.modelScopeLocked(model.ID); modelUnavailableReason(*model) != "" || bound && !slices.Contains(scope, account.ID) {
				continue
			}
			resolved := routeFor(model.ID)
			resolved.selection.accountModel = model
			if p.accountSupportsChannelsLocked(account, resolved.channels, resolved.selection) {
				ids = append(ids, model.ID)
				if added != nil {
					added[model.ID] = struct{}{}
				}
			}
		}
		if added != nil {
			for i := range account.buildModels {
				model := &account.buildModels[i]
				if _, ok := added[model.ID]; ok || modelUnavailableReason(*model) != "" {
					continue
				}
				if scope, bound := p.modelScopeLocked(model.ID); bound && !slices.Contains(scope, account.ID) {
					continue
				}
				resolved := routeFor(model.ID)
				if slices.Contains(resolved.channels, ChannelBuild) && p.channelSupportsLocked(account, ChannelBuild, resolved.selection) {
					ids = append(ids, model.ID)
					added[model.ID] = struct{}{}
				}
			}
		}
		slices.Sort(ids)
		callable[account.ID] = ids
	}
	return callable
}

// modelChannelsLocked 返回至少一个启用账户可调用模型的通道，anyTier 为 true 时忽略权益，调用方持有 p.mu
func (p *AccountPool) modelChannelsLocked(model Model, anyTier bool) []string {
	selection := modelSelection(model.ID, model.Methods, anyTier)
	var channels []string
	for _, channel := range p.selectionChannelsLocked(selection) {
		for _, account := range p.accounts {
			if account.Config.Enabled && p.channelSupportsLocked(account, channel, selection) {
				channels = append(channels, string(channel))
				break
			}
		}
	}
	return channels
}

// AccountChannelAvailable 返回账户是否还有支持选择且未冷却的通道
func (p *AccountPool) AccountChannelAvailable(accountID string, selection AccountSelection) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	account := p.byID[accountID]
	if account == nil || !account.Config.Enabled || !p.accountSupportsAnyChannelLocked(account, selection) {
		return false
	}
	_, cooling := p.accountChannelCooldownLocked(account, selection, time.Now())
	return !cooling
}

// AccountsMissingBuildCatalog 返回启用、可同步且尚未缓存 Build 模型目录的账户 ID
func (p *AccountPool) AccountsMissingBuildCatalog() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	var ids []string
	for _, account := range p.accounts {
		if !account.Config.Enabled || len(account.buildModels) > 0 {
			continue
		}
		if account.State == AccountReady || account.State == AccountBusy || account.State == AccountCooldown {
			ids = append(ids, account.ID)
		}
	}
	return ids
}
