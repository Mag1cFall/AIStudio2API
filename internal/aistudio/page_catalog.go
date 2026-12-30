package aistudio

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/Mag1cFall/AIStudio2API/internal/camoufoxnative"
)

// PageCatalogProvider 返回账户会话页面载入时的目录 RPC 响应
// reload 为 false 时复用最近一次载入结果（未载入过时先载入），为 true 时重新载入页面
type PageCatalogProvider interface {
	PageCatalog(ctx context.Context, accountID string, reload bool) (camoufoxnative.PageCatalog, error)
}

func (c *Client) loadPageCatalog(ctx context.Context, accountID string, reload bool) (BenefitTier, []Model, error) {
	page, err := c.pages.PageCatalog(ctx, accountID, reload)
	if err != nil {
		return BenefitTierFree, nil, err
	}
	return c.ApplyPageCatalog(ctx, accountID, page)
}

// ApplyPageCatalog 以会话页面载入的目录响应更新条款状态、权益与模型目录
// 账户未同意条款时发送 AcceptTerms（进程内去重），条款协议见 docs/protocol.md「条款同意」
func (c *Client) ApplyPageCatalog(ctx context.Context, accountID string, page camoufoxnative.PageCatalog) (BenefitTier, []Model, error) {
	if page.Logging == nil || page.Tier == nil || page.Models == nil {
		return BenefitTierFree, nil, errors.New("会话页面载入没有取得 GetLoggingContext、GetAiStudioBenefitTier 与 ListModels 的响应")
	}
	if err := c.acceptTerms(ctx, accountID, page.Logging); err != nil {
		return BenefitTierFree, nil, err
	}
	tier, err := decodeBenefitTier(page.Tier)
	if err != nil {
		return BenefitTierFree, nil, err
	}
	raw, err := io.ReadAll(newSparseJSONReader(bytes.NewReader(page.Models)))
	if err != nil {
		return BenefitTierFree, nil, fmt.Errorf("读取 ListModels: %w", err)
	}
	if source := withInteractionModels(raw, page.InteractionModels, page.InteractionBackground); source != nil {
		raw = source
	}
	if (tier == BenefitTierPro || tier == BenefitTierUltra) && trialBenefit(page.Tier) {
		if source := withTrialAccess(raw); source != nil {
			raw = source
		}
	}
	catalog, err := parseModelCatalogBytes(raw, true)
	if err != nil {
		return BenefitTierFree, nil, err
	}
	catalog.bundle = page.Bundle
	catalog.defaultModel = strings.TrimPrefix(strings.TrimSpace(page.DefaultModel), "models/")
	c.setBenefitTier(accountID, tier)
	c.setModelCatalog(accountID, catalog)
	c.assistants.setBuildAgencyFlag(accountID, page.BuildAgency)
	return tier, catalog.models, nil
}

// withInteractionModels 为 ListModels 中缺 field 79（0-based 78）且在 names 内的模型补 InteractionConfig
// 补齐形态为 [null,null,background,2]（kind=2，background 为后台任务标志）；无改动时返回 nil
func withInteractionModels(listModels []byte, names []string, background bool) []byte {
	var root, rows []json.RawMessage
	if len(names) == 0 || json.Unmarshal(listModels, &root) != nil || len(root) == 0 || json.Unmarshal(root[0], &rows) != nil {
		return nil
	}
	config := json.RawMessage(fmt.Sprintf("[null,null,%t,2]", background))
	changed := false
	for index, raw := range rows {
		var row []json.RawMessage
		var name string
		if json.Unmarshal(raw, &row) != nil || len(row) == 0 || json.Unmarshal(row[0], &name) != nil ||
			!slices.ContainsFunc(names, func(listed string) bool { return strings.TrimSpace(listed) == name }) {
			continue
		}
		if len(row) > 78 && !isJSONNull(row[78]) {
			continue
		}
		for len(row) <= 78 {
			row = append(row, json.RawMessage("null"))
		}
		row[78] = config
		rows[index], _ = json.Marshal(row)
		changed = true
	}
	if !changed {
		return nil
	}
	root[0], _ = json.Marshal(rows)
	source, _ := json.Marshal(root)
	return source
}

// TermsProtectedTransport 写入 fresh proof 后经账户 WAA 运行时发送 AcceptTerms
type TermsProtectedTransport interface {
	DoProtectedTerms(ctx context.Context, binding string, rpc RPCRequest) (*RPCResponse, error)
}

// termsRPC 发送条款同意与官网随后的受保护请求并返回响应正文，proof 写入 1-based 的 field，摘要取 binding 的 SHA-256
func (c *Client) termsRPC(ctx context.Context, accountID string, method string, body []any, field int, binding string) ([]byte, error) {
	data, proofAt, err := marshalWAAArray(body, field)
	if err != nil {
		return nil, err
	}
	rpc := newRPCRequest(method, accountID, "", data, false)
	rpc.ProofAt = proofAt
	c.applyBenefitTier(rpc.Method, accountID, rpc.Header)
	response, err := c.protected.(TermsProtectedTransport).DoProtectedTerms(ctx, binding, rpc)
	if err == nil {
		response, err = validateRPCResponse(rpc.Method, response)
	}
	if err != nil {
		return nil, fmt.Errorf("发送 AI Studio %s: %w", rpc.Method, err)
	}
	defer response.Body.Close()
	raw, err := io.ReadAll(response.Body)
	if err != nil {
		return nil, fmt.Errorf("读取 %s: %w", rpc.Method, err)
	}
	return raw, nil
}

// acceptTerms 按 GetLoggingContext 响应在未同意条款时以带 proof 的 AcceptTerms 同意条款，并在 termsAccepted（受 termsMu 保护）中记下
func (c *Client) acceptTerms(ctx context.Context, accountID string, logging []byte) error {
	c.termsMu.Lock()
	_, accepted := c.termsAccepted[accountID]
	c.termsMu.Unlock()
	if accepted {
		return nil
	}
	request, binding, err := acceptTermsBody(logging)
	if err != nil {
		return err
	}
	if request != nil {
		if _, err := c.termsRPC(ctx, accountID, "AcceptTerms", request, 12, binding); err != nil {
			return err
		}
		lease, held := AccountLeaseFromContext(ctx)
		if worker := pageWorker(accountID); worker != nil && held {
			if page, ok := worker.current().(termsFollower); ok {
				extension := ""
				if issued, err := newPageLogging(issuedLoggingContext(logging)); err == nil {
					extension = issued.extension
				}
				release := lease.Retain()
				page.followTerms(request[8] == termsOnboardingSource, extension, func(ctx context.Context, method string, body []any, field int, binding string) ([]byte, error) {
					return c.termsRPC(ContextWithoutAuthRenewal(ContextWithAccountLease(ctx, lease)), accountID, method, body, field, binding)
				}, func() { _ = release() })
			}
		}
	}
	c.termsMu.Lock()
	c.termsAccepted[accountID] = struct{}{}
	c.termsMu.Unlock()
	return nil
}
