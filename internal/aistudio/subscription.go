package aistudio

import (
	"slices"
	"strings"
)

// subscriptionModeLocked 各账户返回的付费标记可能不一致，按模型和别名合并，
// 防止目录缺少标记的 Free 账户进入备用请求或模型组。各账户自己的限制仍单独检查。
func (p *AccountPool) subscriptionModeLocked(id string) int64 {
	if p.subscriptionModes == nil {
		p.subscriptionModes = make(map[string]int64)
		// 只有所有目录都没有明确订阅等级时，才按付费标记推断 Pro。
		fallback := make(map[string]bool)
		record := func(id string, mode int64, inferred bool) {
			if inferred {
				fallback[id] = true
				return
			}
			if mode == 3 || p.subscriptionModes[id] == 0 {
				p.subscriptionModes[id] = mode
			}
		}
		for _, account := range p.accounts {
			for _, catalog := range [][]Model{account.Models, account.buildModels} {
				for i := range catalog {
					model := &catalog[i]
					for _, mode := range modelAccessModes(*model) {
						if mode != 3 && mode != 4 {
							continue
						}
						inferred := len(model.AccessModes) == 0
						record(model.ID, mode, inferred)
						for _, alias := range model.CapabilityOptions["aliases"] {
							record(alias, mode, inferred)
						}
					}
				}
			}
		}
		for id := range fallback {
			if p.subscriptionModes[id] == 0 {
				p.subscriptionModes[id] = 3
			}
		}
	}
	return p.subscriptionModes[strings.TrimPrefix(strings.TrimSpace(id), "models/")]
}

func (p *AccountPool) subscriptionAllowedLocked(id string, tier BenefitTier) bool {
	mode := p.subscriptionModeLocked(id)
	return mode == 0 || tier == BenefitTierUltra || mode == 3 && tier == BenefitTierPro
}

// autoAccountIDsLocked 展示未手动绑定时的可选范围，保留通道与专用账户限制。
// 忙碌或临时冷却不改变名单，实际取号时仍检查这些状态。
func (p *AccountPool) autoAccountIDsLocked(model Model) []string {
	if p.subscriptionModeLocked(model.ID) == 0 {
		return nil
	}
	selection := modelSelection(model.ID, model.Methods, false)
	channels := p.selectionChannelsLocked(selection)
	scope, bound := p.buildScopeLocked(model.ID, nil, false)
	ids := make([]string, 0)
	for _, account := range p.accounts {
		if account.Config.Enabled && (!bound || slices.Contains(scope, account.ID)) &&
			p.accountSupportsChannelsLocked(account, channels, selection) {
			ids = append(ids, account.ID)
		}
	}
	return ids
}
