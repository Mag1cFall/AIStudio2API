package aistudio

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"time"
)

// bidiDisclaimer 描述 UserPreferences 中一类首次使用确认的 0 基数组下标（field N-1）与 field mask 名称
type bidiDisclaimer struct {
	index int
	mask  string
}

// bidiDisclaimers 是官网 Live 与 Robotics 首次运行时确认对话框写入的偏好字段
var bidiDisclaimers = map[BidiMode]bidiDisclaimer{
	BidiModeLive:     {index: 2, mask: "live_api_disclaimer_ack"},
	BidiModeRobotics: {index: 3, mask: "robotics_model_disclaimer_ack"},
}

// EnsureDisclaimerAcknowledged 检查账户是否已确认该模式的首次使用提示
// 未确认时按官网确认对话框发送 UpdateUserPreferences；结果按账户与模式缓存在 c.disclaimers（受 c.termsMu 保护）
func (c *Client) EnsureDisclaimerAcknowledged(ctx context.Context, accountID string, mode BidiMode) error {
	disclaimer, ok := bidiDisclaimers[mode]
	if !ok {
		return nil
	}
	key := accountID + " " + disclaimer.mask
	c.termsMu.Lock()
	_, acknowledged := c.disclaimers[key]
	c.termsMu.Unlock()
	if acknowledged {
		return nil
	}
	raw, err := c.readRPC(ctx, "GetUserPreferences", accountID, []byte("[]"))
	if err != nil {
		return err
	}
	value, err := decodeJSONValue(raw)
	if err != nil {
		return withMethod(err, "GetUserPreferences")
	}
	root, err := rawArray(value, "$", value)
	if err != nil {
		return withMethod(err, "GetUserPreferences")
	}
	if isJSONNull(rawAt(root, disclaimer.index)) {
		body, _ := json.Marshal(disclaimerBody(disclaimer, time.Now()))
		if _, err := c.readRPC(ctx, "UpdateUserPreferences", accountID, body); err != nil {
			return err
		}
	}
	c.termsMu.Lock()
	c.disclaimers[key] = struct{}{}
	c.termsMu.Unlock()
	return nil
}

// disclaimerBody 返回官网确认对话框的 UpdateUserPreferences 请求：偏好字段为确认时刻的毫秒精度 Timestamp，field mask 只含该字段
func disclaimerBody(disclaimer bidiDisclaimer, now time.Time) []any {
	preferences := make([]any, disclaimer.index+1)
	preferences[disclaimer.index] = []any{[]any{now.Unix(), int64(now.Nanosecond()) / int64(time.Millisecond) * int64(time.Millisecond)}}
	return []any{preferences, []any{[]any{disclaimer.mask}}}
}

func (c *Client) readRPC(ctx context.Context, method string, accountID string, body []byte) ([]byte, error) {
	response, err := c.do(ctx, method, accountID, "", body, false)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	raw, err := io.ReadAll(response.Body)
	if err != nil {
		return nil, fmt.Errorf("读取 %s: %w", method, err)
	}
	return raw, nil
}

// readRPCParts 以零拷贝分段正文发送普通 MakerSuite RPC 并读取完整响应正文
func (c *Client) readRPCParts(ctx context.Context, method string, accountID string, parts [][]byte) ([]byte, error) {
	rpc := newRPCRequest(method, accountID, "", nil, false)
	rpc.BodyParts = parts
	response, err := c.send(ctx, rpc)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	raw, err := io.ReadAll(response.Body)
	if err != nil {
		return nil, fmt.Errorf("读取 %s: %w", method, err)
	}
	return raw, nil
}
