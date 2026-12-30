package aistudio

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"time"
)

const (
	// interactionPollLimit 是取流重接用完后查询同一任务的次数上限，与官网前端相同
	interactionPollLimit = 20
	// interactionPollMaxFailures 是查询连续失败的次数上限，与官网前端相同
	interactionPollMaxFailures = 5
)

// interactionPoll 是取流重接用完后查询后台任务的 GetInteraction 请求
type interactionPoll struct {
	body    []byte
	proofAt int
}

// run 按官网的条件与退避查询任务直到终态，把 delivered 中没有交付过的正文、图片与引用，以及用量和结束事件交给 emit
// 查询失败、次数用完、任务没有正文或内容与已交付的不同时返回 interrupted，任务失败或被取消时返回其终态错误
func (p interactionPoll) run(ctx context.Context, c *Client, proofRequest GenerateRequest, delivered *interactionReplay, interrupted error, emit func(Event) error) error {
	decoder := newInteractionStreamDecoder("GetInteraction")
	failures := 0
	for polls := range interactionPollLimit {
		if polls > 0 {
			if err := waitInteractionBackoff(ctx, polls); err != nil {
				return err
			}
		}
		raw, err := p.get(ctx, c, proofRequest)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			var rpcErr *RPCError
			transient := interactionStreamDisconnected(err)
			if errors.As(err, &rpcErr) {
				transient = rpcErr.Code == 14 || rpcErr.Code == 4
			}
			if failures++; !transient || failures > interactionPollMaxFailures {
				return interrupted
			}
			continue
		}
		failures = 0
		interaction, err := rawArray(raw, "$", raw)
		if err != nil {
			return withMethod(err, decoder.method)
		}
		status, err := optionalIntField(interaction, 1, "$", raw)
		if err != nil {
			return withMethod(err, decoder.method)
		}
		switch status {
		case 3, 6:
			if err := decoder.decodePolledOutput(rawAt(interaction, 25), raw, delivered, emit); err != nil {
				if errors.Is(err, errInteractionReplayMismatch) {
					return interrupted
				}
				return err
			}
			return decoder.finish(interaction, "$", raw, emit)
		case 4, 5:
			return decoder.finish(interaction, "$", raw, emit)
		case 2:
			return interrupted
		}
	}
	return interrupted
}

// get 重签 WAA proof 并查询一次任务，返回 interaction 的 JSON
func (p interactionPoll) get(ctx context.Context, c *Client, proofRequest GenerateRequest) (json.RawMessage, error) {
	rpc := newRPCRequest("GetInteraction", proofRequest.AccountID, proofRequest.ID, bytes.Clone(p.body), false)
	rpc.ProofAt = p.proofAt
	c.applyBenefitTier(rpc.Method, proofRequest.AccountID, rpc.Header)
	response, err := c.protected.DoProtected(ctx, proofRequest, rpc)
	if err == nil {
		response, err = validateRPCResponse(rpc.Method, response)
	}
	if err != nil {
		return nil, fmt.Errorf("发送 AI Studio GetInteraction: %w", err)
	}
	raw, err := io.ReadAll(response.Body)
	response.finish(err)
	if closeErr := response.Body.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return nil, &StreamInterruptedError{Method: rpc.Method, Err: err}
	}
	return decodeJSONValue(raw)
}

// decodePolledOutput 解码 interaction field 26 中最后一个用户步骤之后的模型输出，与 delivered 的全部正文核对一致后，按顺序发出其中没有的正文、媒体与引用
// 步骤 field 2 为模型输出，其内容 field 1 为 [文字, 注解列表]，field 2 至 5 为媒体，与流中的增量同形；没有正文或与已交付的正文不同时返回 errInteractionReplayMismatch
func (d *interactionStreamDecoder) decodePolledOutput(raw json.RawMessage, evidence json.RawMessage, delivered *interactionReplay, emit func(Event) error) error {
	if isJSONNull(raw) {
		return errInteractionReplayMismatch
	}
	steps, err := rawArray(raw, "$[25]", evidence)
	if err != nil {
		return withMethod(err, d.method)
	}
	var contents []json.RawMessage
	for _, step := range steps {
		fields, err := rawArray(step, "$[25][]", evidence)
		if err != nil {
			return withMethod(err, d.method)
		}
		if !isJSONNull(rawAt(fields, 0)) {
			contents = nil
		}
		if output := rawAt(fields, 1); !isJSONNull(output) {
			wrapper, err := rawArray(output, "$[25][][1]", evidence)
			if err != nil {
				return withMethod(err, d.method)
			}
			if isJSONNull(rawAt(wrapper, 0)) {
				continue
			}
			items, err := rawArray(wrapper[0], "$[25][][1][0]", evidence)
			if err != nil {
				return withMethod(err, d.method)
			}
			contents = append(contents, items...)
		}
	}
	// pending 是还没有核对到的已交付正文
	pending, items := delivered.output()
	var events []Event
	fresh := func(event Event) error {
		if digest := interactionEventDigest(event); items[digest] > 0 {
			items[digest]--
			return nil
		}
		events = append(events, event)
		return nil
	}
	for _, content := range contents {
		fields, err := rawArray(content, "$[25][][1][0][]", evidence)
		if err != nil {
			return withMethod(err, d.method)
		}
		if value := rawAt(fields, 0); !isJSONNull(value) {
			text, err := rawArray(value, "$[25][][1][0][][0]", evidence)
			if err != nil {
				return withMethod(err, d.method)
			}
			decoded, err := optionalStringField(text, 0, "$[25][][1][0][][0]", evidence)
			if err != nil {
				return withMethod(err, d.method)
			}
			same := min(len(pending), len(decoded))
			if pending[:same] != decoded[:same] {
				return errInteractionReplayMismatch
			}
			pending = pending[same:]
			if decoded[same:] != "" {
				events = append(events, Event{Kind: EventText, Text: decoded[same:]})
			}
			if notes := rawAt(text, 1); !isJSONNull(notes) {
				if err := decodeInteractionAnnotations(d.method, slices.Concat([]byte("["), notes, []byte("]")), d.textLength, evidence, fresh); err != nil {
					return err
				}
			}
			d.textLength += len(decoded)
		}
		for index := 1; index <= 4; index++ {
			if value := rawAt(fields, index); !isJSONNull(value) {
				media, err := decodeInteractionMedia(d.method, value, index, evidence)
				if err != nil {
					return err
				}
				if err := fresh(Event{Kind: EventMedia, InlineData: media}); err != nil {
					return err
				}
			}
		}
	}
	if d.textLength == 0 || pending != "" {
		return errInteractionReplayMismatch
	}
	for _, event := range events {
		if err := emit(event); err != nil {
			return err
		}
	}
	return nil
}

// output 返回已交付的全部正文，以及媒体与引用各摘要的次数
func (r *interactionReplay) output() (string, map[string]int) {
	var text strings.Builder
	items := make(map[string]int)
	for _, key := range slices.SortedFunc(maps.Keys(r.delivered), func(a, b interactionReplayKey) int { return int(a.step - b.step) }) {
		if key.kind == EventText {
			text.WriteString(r.delivered[key].text.String())
		}
		for _, digest := range r.delivered[key].items {
			items[digest]++
		}
	}
	return text.String(), items
}

// waitInteractionBackoff 等待第 attempt 次重接或查询前的退避，ctx 结束时返回其错误
func waitInteractionBackoff(ctx context.Context, attempt int) error {
	timer := time.NewTimer(interactionStreamBackoff(attempt))
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
