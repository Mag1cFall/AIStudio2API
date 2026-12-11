package camoufoxnative

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

const (
	functionResultInputSelector  = "ms-chat-turn:last-of-type ms-function-call-chunk input"
	functionResultSubmitSelector = "ms-chat-turn:last-of-type ms-function-call-chunk button.ms-button-primary"
)

// FunctionCallMarker 是 GenerateContent 响应流中函数调用 Part 的开头：十个空字段后为带函数名的 functionCall
var FunctionCallMarker = []byte(`[null,null,null,null,null,null,null,null,null,null,["`)

var ErrFunctionTabUnavailable = errors.New("没有最后一轮是本请求回应的函数调用的标签页")

// functionTab 查找可续接 contents 函数结果的空闲标签页（输入框无未发内容，且 contents 恰在其后追加 model+user 两轮）
// 调用方须持有 worker.mu
func (worker *Worker) functionTab(contents []json.RawMessage) *chatTab {
	for _, tab := range worker.chats {
		if !tab.busy && !tab.unsent && tab.contents != nil && nextChatAction(tab.contents, contents) == chatContinue {
			return tab
		}
	}
	return nil
}

// ContinuesFunctionCallContents 判断已归一化的轮次指纹列表 contents 是否可作为某空闲标签页上一轮函数调用的响应直接提交
func (worker *Worker) ContinuesFunctionCallContents(contents []json.RawMessage) bool {
	if len(contents) == 0 {
		return false
	}
	worker.mu.Lock()
	defer worker.mu.Unlock()
	return worker.functionTab(contents) != nil
}

// ContinuesFunctionCall 判断请求体 body 是否可作为某空闲标签页上一轮函数调用的响应直接提交
func (worker *Worker) ContinuesFunctionCall(body []byte) bool {
	contents, err := generateContents(body)
	if err != nil {
		return false
	}
	return worker.ContinuesFunctionCallContents(contents)
}

func (worker *Worker) acquireFunctionChat(contents []json.RawMessage) (*chatTab, error) {
	worker.mu.Lock()
	defer worker.mu.Unlock()
	tab := worker.functionTab(contents)
	if tab == nil {
		return nil, ErrFunctionTabUnavailable
	}
	stopIdlePrepare(tab)
	stopExtraTabTimer(tab)
	tab.busy = true
	tab.awaitingFunctionUntil = time.Time{}
	worker.useTab(tab.contextID)
	return tab, nil
}

func (worker *Worker) submitResult(ctx, input context.Context, tab *chatTab, turn GenerateTurn, requestID string, step func(GenerateStep)) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	step(StepPasteResult)
	if err := worker.click(input, tab.contextID, functionResultInputSelector, "", "官网函数响应输入框", pointerMoveDuration); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	worker.mu.Lock()
	tab.unsent = true
	worker.mu.Unlock()
	if err := pasteText(input, worker.client, tab.contextID, turn.Result, false); err != nil {
		return fmt.Errorf("粘贴函数结果: %w", err)
	}
	if err := worker.arm(ctx, tab, turn, requestID); err != nil {
		return err
	}
	step(StepClickSubmit)
	return worker.clickArmed(ctx, tab, requestID, functionResultSubmitSelector, "官网函数响应提交按钮", pointerMoveDuration)
}
