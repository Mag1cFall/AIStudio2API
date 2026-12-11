package aistudio

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"slices"
	"strings"
)

// assistantTrajectoryLimit 是账户运行状态保存的可续接 trajectory 数上限
const assistantTrajectoryLimit = 200

// assistantApplet 按 docs/build.md「对话与应用」记录账户的 Build 应用与可续接 trajectory
// 内存读写受 AccountPool.mu 保护，持久写回经 AccountPool.updateRuntime 事务锁同步
type assistantApplet struct {
	ID string `json:"id"`
	// Trajectories 是可续接的 trajectory，最近续接的排在末尾
	Trajectories []assistantTrajectory `json:"trajectories,omitempty"`
}

// assistantTrajectory 是应用中一段可续接的对话
type assistantTrajectory struct {
	// Tip 是请求所用 API key 与到最后一轮模型回复为止的对话摘要合成的续接位置
	Tip string `json:"tip"`
	// CallTip 是请求所用 API key 与到最后一轮模型回复为止、函数调用按服务生成的调用 ID 与名称计入的续接位置，不含调用或缺少 ID 时为空
	CallTip string `json:"call_tip,omitempty"`
	ID      string `json:"id"`
	// Cursor 是 StreamRunAgentTask 返回的最新游标，用于续接时的 field 8 与 field 13
	Cursor int64 `json:"cursor,omitempty"`
	// InteractionID 是 StreamRunAgentTask 返回的交互 ID，用于续接时的 field 13
	InteractionID string `json:"interaction_id,omitempty"`
	// Protocol 是创建或最近续接该 trajectory 所用的协议（agency 或 legacy）
	Protocol string `json:"protocol,omitempty"`
	// HistoryGroups 是开启 trajectory 时转录在自定义指令中的开头分组数
	HistoryGroups int `json:"history_groups,omitempty"`
	// Context 是 trajectory 中最近一个说明文件的系统提示词与函数声明摘要，trajectory 没有说明文件时为空
	Context string `json:"context,omitempty"`
}

// assistantTip 返回 API key 与对话摘要合成的续接位置，运行状态中不保存明文 key
func assistantTip(apiKey string, digest string) string {
	sum := sha256.Sum256([]byte(apiKey + "\x00" + digest))
	return hex.EncodeToString(sum[:])
}

// assistantTipLink 返回非模型结尾对话最后一组之前的模型轮分组，最后一组是模型轮或之前没有模型轮时为 -1
func assistantTipLink(links []turnLink) int {
	if len(links) < 2 || links[len(links)-1].model {
		return -1
	}
	return len(links) - 2
}

// assistantCallLinkDigest 计算在 previous 后接含函数调用的模型轮的备选摘要（仅计入非空调用 ID 与名称）
// 不含函数调用或存在缺少 ID 的调用时返回 false
func assistantCallLinkDigest(previous string, parts []Part) (string, bool) {
	calls := 0
	digest, ok := encodeTurnLinkDigest(previous, true, parts, func(call *FunctionCall) (any, bool) {
		if call.ID == "" {
			return nil, false
		}
		calls++
		return []any{call.ID, call.Name}, true
	})
	if !ok || calls == 0 {
		return "", false
	}
	return digest, true
}

// assistantNextTips 返回在 rawContents（分组 links）后接本轮回复 reply 后的精确与备选续接位置
// 末尾已为模型轮时合并进同一分组，与 turnLinks 口径一致
func assistantNextTips(apiKey string, rawContents []Content, links []turnLink, reply []Part) (string, string) {
	prevDigest := ""
	parts := reply
	if last := len(links) - 1; last >= 0 {
		if links[last].model {
			groupStart := 0
			if last > 0 {
				groupStart = links[last-1].end
				prevDigest = links[last-1].digest
			}
			combined := make([]Part, 0, len(reply))
			for _, content := range rawContents[groupStart:links[last].end] {
				combined = append(combined, content.Parts...)
			}
			parts = append(combined, reply...)
		} else {
			prevDigest = links[last].digest
		}
	}
	tip := assistantTip(apiKey, turnLinkDigest(prevDigest, true, parts))
	callTip := ""
	if digest, ok := assistantCallLinkDigest(prevDigest, parts); ok {
		callTip = assistantTip(apiKey, digest)
	}
	return tip, callTip
}

// assistantMatchTips 返回对话最后一组之前的模型轮的精确续接位置、按调用 ID 的备选续接位置与之后新轮次的开头
func assistantMatchTips(apiKey string, contents []Content, links []turnLink) (string, string, int, bool) {
	index := assistantTipLink(links)
	if index < 0 {
		return "", "", 0, false
	}
	tip := assistantTip(apiKey, links[index].digest)
	callTip := ""
	if len(contents) >= links[index].end {
		groupStart := 0
		previous := ""
		if index > 0 {
			groupStart = links[index-1].end
			previous = links[index-1].digest
		}
		var parts []Part
		for _, content := range contents[groupStart:links[index].end] {
			parts = append(parts, content.Parts...)
		}
		if digest, ok := assistantCallLinkDigest(previous, parts); ok {
			callTip = assistantTip(apiKey, digest)
		}
	}
	return tip, callTip, links[index].end, true
}

// matchAssistantTrajectory 返回应用中续接位置匹配 tip 或 callTip 的 trajectory，优先精确匹配 tip
func matchAssistantTrajectory(applet *assistantApplet, tip string, callTip string) (assistantTrajectory, bool) {
	if applet == nil {
		return assistantTrajectory{}, false
	}
	if index := slices.IndexFunc(applet.Trajectories, func(trajectory assistantTrajectory) bool { return trajectory.Tip == tip }); index >= 0 {
		return applet.Trajectories[index], true
	}
	if callTip != "" {
		if index := slices.IndexFunc(applet.Trajectories, func(trajectory assistantTrajectory) bool {
			return trajectory.CallTip != "" && trajectory.CallTip == callTip
		}); index >= 0 {
			return applet.Trajectories[index], true
		}
	}
	return assistantTrajectory{}, false
}

// assistantAppletID 返回账户保存的应用 ID，没有时为空
func (l *AccountLease) assistantAppletID() string {
	l.pool.mu.Lock()
	defer l.pool.mu.Unlock()
	if applet := l.account.runtime.Assistant; applet != nil {
		return applet.ID
	}
	return ""
}

// findAssistantTrajectory 返回对话最后一组之前的模型轮在账户应用中可续接的 trajectory 与之后新轮次的开头，没有时返回 nil
func (l *AccountLease) findAssistantTrajectory(apiKey string, contents []Content, links []turnLink) (*assistantTrajectory, int) {
	tip, callTip, start, ok := assistantMatchTips(apiKey, contents, links)
	if !ok {
		return nil, 0
	}
	l.pool.mu.Lock()
	defer l.pool.mu.Unlock()
	trajectory, matched := matchAssistantTrajectory(l.account.runtime.Assistant, tip, callTip)
	if !matched {
		return nil, 0
	}
	return &trajectory, start
}

// setAssistantApplet 把新建的应用写入账户运行状态，替换之前的应用与其中的 trajectory
func (l *AccountLease) setAssistantApplet(applet string) error {
	_, err := l.pool.updateRuntime(l.account.ID, func(_ *Account, runtimeState *accountRuntimeState) (bool, func(*Account), error) {
		runtimeState.Assistant = &assistantApplet{ID: applet}
		return true, nil, nil
	})
	return err
}

// storeAssistantTrajectory 将 trajectory 新续接位置写入账户运行状态，替换同 ID/Tip/CallTip 的旧条目
// 超出 assistantTrajectoryLimit 时丢弃最早条目；账户当前应用已非 applet 时跳过写入
func (l *AccountLease) storeAssistantTrajectory(applet string, trajectory assistantTrajectory) error {
	_, err := l.pool.updateRuntime(l.account.ID, func(_ *Account, runtimeState *accountRuntimeState) (bool, func(*Account), error) {
		current := runtimeState.Assistant
		if current == nil || current.ID != applet {
			return false, nil, nil
		}
		kept := slices.DeleteFunc(current.Trajectories, func(item assistantTrajectory) bool {
			return item.ID == trajectory.ID || item.Tip == trajectory.Tip || trajectory.CallTip != "" && item.CallTip == trajectory.CallTip
		})
		kept = append(kept, trajectory)
		current.Trajectories = kept[max(0, len(kept)-assistantTrajectoryLimit):]
		return true, nil, nil
	})
	return err
}

// dropAssistantTrajectory 从账户运行状态删除续接位置 tip，该 trajectory 不再续接
func (l *AccountLease) dropAssistantTrajectory(tip string) error {
	_, err := l.pool.updateRuntime(l.account.ID, func(_ *Account, runtimeState *accountRuntimeState) (bool, func(*Account), error) {
		current := runtimeState.Assistant
		if current == nil {
			return false, nil, nil
		}
		count := len(current.Trajectories)
		current.Trajectories = slices.DeleteFunc(current.Trajectories, func(item assistantTrajectory) bool { return item.Tip == tip })
		return len(current.Trajectories) != count, nil, nil
	})
	return err
}

// finishAssistantGeneration 持 l.pool.mu 清除 assistantBusy 并唤醒等待者，允许账户接新 -build 请求
// 租约本身保留至回复后的伴随请求结束再释放
func (l *AccountLease) finishAssistantGeneration() {
	l.pool.mu.Lock()
	defer l.pool.mu.Unlock()
	if l.channel != ChannelAssistant || l.assistantDone {
		return
	}
	l.assistantDone = true
	l.account.assistantBusy = false
	l.pool.notifyLocked()
}

// assistantTrajectoryAccountFor 返回对话可续接的 trajectory 所在的账户（支持精确摘要与调用 ID 备选匹配），没有时为空
func (p *AccountPool) assistantTrajectoryAccountFor(apiKey string, contents []Content, links []turnLink) string {
	tip, callTip, _, ok := assistantMatchTips(apiKey, contents, links)
	if !ok {
		return ""
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, account := range p.accounts {
		if _, matched := matchAssistantTrajectory(account.runtime.Assistant, tip, callTip); matched {
			return account.ID
		}
	}
	return ""
}

// AssistantService 是可以查询写代码助手对话所在账户的生成服务
type AssistantService interface {
	AssistantAccount(context.Context, GenerateRequest) string
}

// assistantSystemFirstTurn 返回把原始系统指令 system 作为首条 user 轮拼到以 assistant 开头对话前面的候选形态；不适用时返回 false
func assistantSystemFirstTurn(system []string, contents []Content) ([]Content, bool) {
	if len(contents) == 0 || contents[0].Role != RoleAssistant {
		return nil, false
	}
	text := SystemText(system)
	if strings.TrimSpace(text) == "" {
		return nil, false
	}
	return append([]Content{{Role: RoleUser, Parts: []Part{{Text: text}}}}, contents...), true
}

// resolveAssistantSystemTurn 在以 assistant 开头且带系统指令的对话直接续接失败时，
// 若把原始系统指令作为首条 user 轮能匹配已保存 trajectory 则切换为该形态，否则保留显式 System
func (l *AccountLease) resolveAssistantSystemTurn(apiKey string, system []string, contents []Content) ([]string, []Content) {
	alt, ok := assistantSystemFirstTurn(system, contents)
	if !ok {
		return system, contents
	}
	if trajectory, _ := l.findAssistantTrajectory(apiKey, contents, turnLinks(contents)); trajectory != nil {
		return system, contents
	}
	if trajectory, _ := l.findAssistantTrajectory(apiKey, alt, turnLinks(alt)); trajectory != nil {
		return nil, alt
	}
	return system, contents
}

// AssistantAccount 返回 -build 请求的对话可续接的 trajectory 所在账户，没有时返回空
func (s *PooledService) AssistantAccount(ctx context.Context, request GenerateRequest) string {
	apiKey, _ := ctx.Value(apiKeyContextKey{}).(string)
	system, contents := s.generateTurns(request)
	if account := s.pool.assistantTrajectoryAccountFor(apiKey, contents, turnLinks(contents)); account != "" {
		return account
	}
	if alt, ok := assistantSystemFirstTurn(system, contents); ok {
		return s.pool.assistantTrajectoryAccountFor(apiKey, alt, turnLinks(alt))
	}
	return ""
}
