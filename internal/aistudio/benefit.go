package aistudio

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
)

// BenefitTier 表示 docs/protocol.md「账户权益」定义的 AI Studio 账户权益等级
type BenefitTier int64

const (
	// BenefitTierFree 表示账户没有 Google AI 订阅权益
	BenefitTierFree BenefitTier = 0
	// BenefitTierPro 表示 Google AI Pro 权益
	BenefitTierPro BenefitTier = 1
	// BenefitTierUltra 表示 Google AI Ultra 权益
	BenefitTierUltra BenefitTier = 2
	// BenefitTierPlus 表示 Google AI Plus 权益
	BenefitTierPlus BenefitTier = 3
)

// tieredRPCMethods 是按 docs/protocol.md「账户权益」需要注入 X-AIStudio-G1-Tier 的 MakerSuite RPC
var tieredRPCMethods = map[string]struct{}{
	"GenerateContent":          {},
	"CountTokens":              {},
	"ProxyUnaryCall":           {},
	"CodeAssistantOffline":     {},
	"CancelInteraction":        {},
	"CreateInteraction":        {},
	"CreateDecision":           {},
	"CreateInteractionStream":  {},
	"GetInteractionStream":     {},
	"StreamExtractVideoFrames": {},
}

// String 返回账户权益的稳定显示名称
func (tier BenefitTier) String() string {
	switch tier {
	case BenefitTierPro:
		return "Pro"
	case BenefitTierUltra:
		return "Ultra"
	case BenefitTierPlus:
		return "Plus"
	default:
		return "Free"
	}
}

// HeaderValue 返回账户权益在官网的标识：Plus 为 TIER0，Pro 为 TIER1，Ultra 为 TIER2，其余为空
func (tier BenefitTier) HeaderValue() string {
	switch tier {
	case BenefitTierPro:
		return "TIER1"
	case BenefitTierUltra:
		return "TIER2"
	case BenefitTierPlus:
		return "TIER0"
	default:
		return ""
	}
}

// RequestHeaderValue 返回 RPC 请求的 X-AIStudio-G1-Tier 值，官网只对 Pro 与 Ultra 账户发出该请求头
func (tier BenefitTier) RequestHeaderValue() string {
	if tier == BenefitTierPlus {
		return ""
	}
	return tier.HeaderValue()
}

func (c *Client) setBenefitTier(accountID string, tier BenefitTier) {
	c.tierMu.Lock()
	c.tiers[accountID] = tier
	c.tierMu.Unlock()
}

// DecodeBenefitTier 解码 GetAiStudioBenefitTier 响应（[]、[null]、[0] 均为 Free，超出 0..3 返回协议错误）
func DecodeBenefitTier(raw []byte) (BenefitTier, error) {
	return decodeBenefitTier(raw)
}

func decodeBenefitTier(raw []byte) (BenefitTier, error) {
	value, err := decodeJSONValue(raw)
	if err != nil {
		return BenefitTierFree, withMethod(err, "GetAiStudioBenefitTier")
	}
	root, err := rawArray(value, "$", value)
	if err != nil {
		return BenefitTierFree, withMethod(err, "GetAiStudioBenefitTier")
	}
	if len(root) == 0 || isJSONNull(root[0]) {
		return BenefitTierFree, nil
	}
	wire, err := rawInt64(root[0], "$[0]", raw)
	if err != nil {
		return BenefitTierFree, withMethod(err, "GetAiStudioBenefitTier")
	}
	tier := BenefitTier(wire)
	if tier < BenefitTierFree || tier > BenefitTierPlus {
		return BenefitTierFree, &ProtocolEvidenceError{
			Method: "GetAiStudioBenefitTier",
			Path:   "$[0]",
			Detail: fmt.Sprintf("未识别的账户权益枚举 %d", wire),
			Raw:    append([]byte(nil), raw...),
		}
	}
	return tier, nil
}

// trialBenefit 判断 GetAiStudioBenefitTier 响应 field 3 为否，权益为 Pro 或 Ultra 时即试用订阅；响应没有该字段时为付费订阅
func trialBenefit(raw []byte) bool {
	var root []json.RawMessage
	if json.Unmarshal(raw, &root) != nil || len(root) < 3 {
		return false
	}
	var paid any
	if json.Unmarshal(root[2], &paid) != nil {
		return false
	}
	return paid == false || paid == float64(0)
}

// withTrialAccess 为试用订阅账户从 ListModels 中只对付费订阅开放的模型（field 96 为真）的 field 83 去掉订阅访问方式 3 与 4，无改动时返回 nil
// 依据见 docs/protocol.md「账户权益」
func withTrialAccess(listModels []byte) []byte {
	var root, rows []json.RawMessage
	if json.Unmarshal(listModels, &root) != nil || len(root) == 0 || json.Unmarshal(root[0], &rows) != nil {
		return nil
	}
	changed := false
	for index, raw := range rows {
		var row []json.RawMessage
		if json.Unmarshal(raw, &row) != nil || len(row) <= 95 {
			continue
		}
		var paidOnly any
		if json.Unmarshal(row[95], &paidOnly) != nil || paidOnly != true && paidOnly != float64(1) {
			continue
		}
		var modes []int64
		if json.Unmarshal(row[82], &modes) != nil {
			continue
		}
		kept := slices.DeleteFunc(slices.Clone(modes), func(mode int64) bool { return mode == 3 || mode == 4 })
		if len(kept) == len(modes) {
			continue
		}
		row[82], _ = json.Marshal(kept)
		rows[index], _ = json.Marshal(row)
		changed = true
	}
	if !changed {
		return nil
	}
	root[0], _ = json.Marshal(rows)
	result, _ := json.Marshal(root)
	return result
}

func (c *Client) applyBenefitTier(method string, accountID string, header http.Header) {
	if _, ok := tieredRPCMethods[method]; !ok {
		return
	}
	c.tierMu.RLock()
	tier := c.tiers[strings.TrimSpace(accountID)]
	c.tierMu.RUnlock()
	if value := tier.RequestHeaderValue(); value != "" {
		header.Set("X-AIStudio-G1-Tier", value)
	}
}

// ModelAccessError 表示模型只对启用账户都不具备的权益开放
type ModelAccessError struct {
	Model       string
	AccessModes []int64
	// Accounts 是请求限定的账户（按请求指定、key 绑定或模型绑定），为空时指全部启用账户
	Accounts []string
}

func (e *ModelAccessError) Error() string {
	names := make([]string, 0, len(e.AccessModes))
	for _, mode := range e.AccessModes {
		switch mode {
		case 1:
			names = append(names, "付费 API key")
		case 3:
			names = append(names, "Google AI Pro 或 Ultra 订阅")
		case 4:
			names = append(names, "Google AI Ultra 订阅")
		default:
			names = append(names, fmt.Sprintf("访问方式 %d", mode))
		}
	}
	if len(e.Accounts) > 0 {
		accounts := strings.Join(e.Accounts, "；")
		if len(names) == 1 {
			return fmt.Sprintf("模型 %s 需要 %s，本次请求可用的账户 %s 都不具备", e.Model, names[0], accounts)
		}
		return fmt.Sprintf("模型 %s 需要以下任一权益，本次请求可用的账户 %s 都不具备：%s", e.Model, accounts, strings.Join(names, "；"))
	}
	if len(names) == 1 {
		return fmt.Sprintf("模型 %s 需要 %s，启用的账户都不具备", e.Model, names[0])
	}
	return fmt.Sprintf("模型 %s 需要以下任一权益，启用的账户都不具备：%s", e.Model, strings.Join(names, "；"))
}

// HTTPStatus 返回权益不足对应的状态码
func (e *ModelAccessError) HTTPStatus() int {
	return http.StatusForbidden
}

// ErrorCode 返回 OpenAI 兼容的错误代码
func (e *ModelAccessError) ErrorCode() string {
	return "account_required"
}

// NoMoreEligibleAccounts 判断取号错误是剩余候选都不具备调用资格：没有可用账户或剩余候选权益不足
func NoMoreEligibleAccounts(err error) bool {
	var access *ModelAccessError
	return errors.Is(err, ErrNoEligibleAccount) || errors.As(err, &access)
}

const (
	// modelUnavailablePaidKey 表示模型只对付费 API key 开放，任何账户的订阅权益都调用不了
	modelUnavailablePaidKey = "paid_api_key"
	// modelUnavailableNoMethods 表示上游没有为模型提供任何方法
	modelUnavailableNoMethods = "no_methods"
)

// modelUnavailableReason 返回本服务调用不了模型的原因，调用得了时为空
// access_modes 非空且取值都是 1 的模型只能用付费 API key 调用，官方 API key 不作为上游凭据；含其他取值的模型不判断
func modelUnavailableReason(model Model) string {
	switch {
	case len(model.AccessModes) > 0 && !slices.ContainsFunc(model.AccessModes, func(mode int64) bool { return mode != 1 }):
		return modelUnavailablePaidKey
	case len(model.Methods) == 0:
		return modelUnavailableNoMethods
	}
	return ""
}

// modelAccessModes 优先保留上游的限制，包括仅 Ultra 和仅付费 API key。
// 部分目录只标 paid，隐藏的 Neon 还可能没有任何标记，此时最低要求 Pro。
func modelAccessModes(model Model) []int64 {
	if len(model.AccessModes) == 0 && (model.Paid || assistantBaseModelID(model.ID) == "gemini-4-neon") {
		return []int64{3}
	}
	return model.AccessModes
}

// modelAllowedByTier 按 docs/protocol.md「账户权益」校验账户权益是否满足模型 AccessModes（3=Pro/Ultra，4=Ultra）
func modelAllowedByTier(model Model, tier BenefitTier) bool {
	modes := modelAccessModes(model)
	if len(modes) == 0 {
		return true
	}
	for _, mode := range modes {
		switch mode {
		case 3:
			if tier == BenefitTierPro || tier == BenefitTierUltra {
				return true
			}
		case 4:
			if tier == BenefitTierUltra {
				return true
			}
		}
	}
	return false
}
