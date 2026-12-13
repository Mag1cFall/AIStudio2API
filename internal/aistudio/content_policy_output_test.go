package aistudio

import (
	"errors"
	"io"
	"testing"
)

// TestHasVisibleOutput 验证只有非思考的实质可见内容才视为已有可见输出
func TestHasVisibleOutput(t *testing.T) {
	cases := []struct {
		name  string
		parts []Part
		want  bool
	}{
		{name: "空输出", parts: nil, want: false},
		{name: "仅空白文本", parts: []Part{{Text: " \n\t "}}, want: false},
		{name: "仅思考", parts: []Part{{Thought: true, Text: "reasoning"}}, want: false},
		{name: "仅思考签名", parts: []Part{{ThoughtSignature: "sig_1"}}, want: false},
		{name: "正文文本", parts: []Part{{Thought: true, Text: "plan"}, {Text: "已生成的正文"}}, want: true},
		{name: "内联媒体", parts: []Part{{InlineData: &Blob{MIME: "image/png", Data: []byte{1, 2, 3}}}}, want: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := hasVisibleOutput(Output{Parts: tc.parts}); got != tc.want {
				t.Fatalf("hasVisibleOutput() = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestSettleTrailingFinish_ContentPolicyWithVisibleOutput 验证已有实质可见输出时内容策略终态按 provider_<reason> 保留内容与用量
func TestSettleTrailingFinish_ContentPolicyWithVisibleOutput(t *testing.T) {
	t.Run("已有正文后内容策略截断保留内容与用量", func(t *testing.T) {
		out := Output{Parts: []Part{{Text: "已生成的正文"}}}
		finish := &Event{Kind: EventFinish, FinishReason: "prohibited_content", FinishMessage: "PROHIBITED_CONTENT"}
		roundUsage := &Usage{InputTokens: 100, OutputTokens: 682, TotalTokens: 782}

		gotFinish, gotUsage, trailing, gotErr := settleTrailingFinish(out, false, finish, nil, roundUsage, nil)
		if gotErr != nil {
			t.Fatalf("expected nil err, got %v", gotErr)
		}
		if gotFinish == nil || gotFinish.FinishReason != "provider_prohibited_content" {
			t.Fatalf("expected provider_prohibited_content, got %#v", gotFinish)
		}
		if gotFinish.FinishMessage != "PROHIBITED_CONTENT" {
			t.Fatalf("expected finish message preserved, got %q", gotFinish.FinishMessage)
		}
		if gotUsage != roundUsage {
			t.Fatalf("expected roundUsage fallback, got %#v", gotUsage)
		}
		var policy *ContentPolicyError
		if !errors.As(trailing, &policy) || policy.Reason != "prohibited_content" {
			t.Fatalf("expected ContentPolicyError trailing, got %#v", trailing)
		}
	})

	t.Run("已有正文后流中内容策略拦截转为协议终态", func(t *testing.T) {
		out := Output{Parts: []Part{{Text: "已生成的正文"}}}
		inErr := &ContentPolicyError{Reason: "other", Message: "blocked mid-stream"}
		u := &Usage{InputTokens: 50, OutputTokens: 20, TotalTokens: 70}

		gotFinish, gotUsage, trailing, gotErr := settleTrailingFinish(out, false, nil, u, nil, inErr)
		if gotErr != nil {
			t.Fatalf("expected nil err, got %v", gotErr)
		}
		if gotFinish == nil || gotFinish.FinishReason != "provider_other" || gotFinish.FinishMessage != "blocked mid-stream" {
			t.Fatalf("unexpected finish: %#v", gotFinish)
		}
		if gotUsage != u {
			t.Fatalf("unexpected usage: %#v", gotUsage)
		}
		if !errors.Is(trailing, inErr) {
			t.Fatalf("expected trailing=%v, got %v", inErr, trailing)
		}
	})

	t.Run("无实质可见输出时保持原样交由错误路径返回502", func(t *testing.T) {
		for _, out := range []Output{
			{},
			{Parts: []Part{{Text: "  \n "}}},
			{Parts: []Part{{Thought: true, Text: "only thinking"}}},
			{Parts: []Part{{ThoughtSignature: "sig_only"}}},
		} {
			finish := &Event{Kind: EventFinish, FinishReason: "prohibited_content", FinishMessage: "PROHIBITED_CONTENT"}
			gotFinish, _, trailing, gotErr := settleTrailingFinish(out, false, finish, nil, nil, nil)
			if trailing != nil || gotErr != nil || gotFinish.FinishReason != "prohibited_content" {
				t.Fatalf("expected untouched 0-output policy finish, got finish=%#v trailing=%v err=%v", gotFinish, trailing, gotErr)
			}
		}
	})

	t.Run("函数调用优先按stop正常结束", func(t *testing.T) {
		out := Output{Parts: []Part{
			{Text: "calling tool"},
			{FunctionCall: &FunctionCall{Name: "search"}},
		}}
		finish := &Event{Kind: EventFinish, FinishReason: "prohibited_content", FinishMessage: "PROHIBITED_CONTENT"}

		gotFinish, _, trailing, gotErr := settleTrailingFinish(out, false, finish, nil, nil, nil)
		if gotErr != nil || gotFinish.FinishReason != "stop" || trailing == nil {
			t.Fatalf("expected stop with trailing, got finish=%#v trailing=%v err=%v", gotFinish, trailing, gotErr)
		}
	})

	t.Run("回复工具续接轮与非策略网络错误保持原路径", func(t *testing.T) {
		out := Output{Parts: []Part{{Text: "已生成正文"}}}
		finish := &Event{Kind: EventFinish, FinishReason: "prohibited_content"}
		gotFinish, _, trailing, _ := settleTrailingFinish(out, true, finish, nil, nil, nil)
		if trailing != nil || gotFinish.FinishReason != "prohibited_content" {
			t.Fatalf("replyContinued should remain untouched: finish=%#v trailing=%v", gotFinish, trailing)
		}

		_, _, trailing, gotErr := settleTrailingFinish(out, false, nil, nil, nil, io.ErrUnexpectedEOF)
		if trailing != nil || !errors.Is(gotErr, io.ErrUnexpectedEOF) {
			t.Fatalf("non-policy error should remain untouched: trailing=%v err=%v", trailing, gotErr)
		}
	})
}
