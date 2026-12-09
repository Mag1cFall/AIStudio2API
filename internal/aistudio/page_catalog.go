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

// PageCatalogProvider 返回账户会话页面载入时目录 RPC 的响应：reload 为 false 时取最近一次载入，账户没有载入过页面时先载入；reload 为 true 时重新载入页面
type PageCatalogProvider interface {
	PageCatalog(ctx context.Context, accountID string, reload bool) (camoufoxnative.PageCatalog, error)
}

// loadPageCatalog 以账户会话页面载入时的响应更新条款状态、权益与模型目录
func (c *Client) loadPageCatalog(ctx context.Context, accountID string, reload bool) (BenefitTier, []Model, error) {
	page, err := c.pages.PageCatalog(ctx, accountID, reload)
	if err != nil {
		return BenefitTierFree, nil, err
	}
	return c.ApplyPageCatalog(ctx, accountID, page)
}

// ApplyPageCatalog 以账户会话页面载入时的响应更新条款状态、权益与模型目录，账户尚未同意条款时按官网条款对话框发送 AcceptTerms，本进程同意过的账户不再发送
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
	catalog, err := parseModelCatalog(bytes.NewReader(page.Models))
	if err != nil {
		return BenefitTierFree, nil, err
	}
	if source := withInteractionModels(catalog.source, page.InteractionModels, page.InteractionBackground); source != nil {
		if catalog, err = parseModelCatalog(bytes.NewReader(source)); err != nil {
			return BenefitTierFree, nil, err
		}
	}
	catalog.bundle = page.Bundle
	c.setBenefitTier(accountID, tier)
	c.setModelCatalog(accountID, catalog)
	c.assistants.setBuildAgencyFlag(accountID, page.BuildAgency)
	return tier, cloneModels(catalog.models), nil
}

// withInteractionModels 按官网前端 _.oFb 的做法，为 ListModels 中没有 field 79、名称在 names 里的模型补上 kind 为 2 的 InteractionConfig，background 为其后台任务标志；没有模型被补上时返回 nil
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

// acceptTerms 按页面载入时的 GetLoggingContext 响应在账户尚未同意条款时发送 AcceptTerms，并记下账户已同意
func (c *Client) acceptTerms(ctx context.Context, accountID string, logging []byte) error {
	c.termsMu.Lock()
	_, accepted := c.termsAccepted[accountID]
	c.termsMu.Unlock()
	if accepted {
		return nil
	}
	body, err := acceptTermsBody(logging)
	if err != nil {
		return err
	}
	if body != nil {
		response, err := c.do(ctx, "AcceptTerms", accountID, "", body, false)
		if err != nil {
			return err
		}
		_, err = io.Copy(io.Discard, response.Body)
		response.Body.Close()
		if err != nil {
			return fmt.Errorf("读取 AcceptTerms: %w", err)
		}
	}
	c.termsMu.Lock()
	c.termsAccepted[accountID] = struct{}{}
	c.termsMu.Unlock()
	return nil
}
