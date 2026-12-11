package api

import "testing"

func TestComputeRequestSpeed(t *testing.T) {
	t.Run("steady_stream_has_no_warning", func(t *testing.T) {
		got := ComputeRequestSpeed(RequestSpeedInput{
			DurationMS: 22000, FirstEventMS: 2500, LastOutputMS: 21900,
			ReplyTokens: 1600, FirstOutputTokens: 32, OutputChunks: 45, MaxChunkGapMS: 700,
		})
		if got.Warning != "" || got.Note != "" || got.TokensPerSecond <= 0 {
			t.Fatalf("got=%+v, want positive speed with empty warning and note", got)
		}
	})

	t.Run("long_stall_warns_stalled", func(t *testing.T) {
		got := ComputeRequestSpeed(RequestSpeedInput{
			DurationMS: 25000, FirstEventMS: 2500, LastOutputMS: 24900,
			ReasoningTokens: 1000, ReplyTokens: 1000, FirstOutputTokens: 100,
			OutputChunks: 40, ReasoningChunks: 10, MaxChunkGapMS: 11200,
		})
		if got.Warning != SpeedWarningStalled || got.TokensPerSecond <= 0 {
			t.Fatalf("got=%+v, want warning=%q with positive speed", got, SpeedWarningStalled)
		}
	})

	t.Run("buffered_stream_burst_warns_and_stays_below_burst_rate", func(t *testing.T) {
		in := RequestSpeedInput{
			DurationMS: 6000, FirstEventMS: 5600, LastOutputMS: 6000,
			ReplyTokens: 600, FirstOutputTokens: 100, OutputChunks: 6,
		}
		burstRate := float64(500) / 0.4
		got := ComputeRequestSpeed(in)
		if got.Warning != SpeedWarningBuffered || got.TokensPerSecond <= 0 || got.TokensPerSecond >= burstRate {
			t.Fatalf("got=%+v, want warning=%q with 0 < speed < %.1f", got, SpeedWarningBuffered, burstRate)
		}
	})

	t.Run("non_stream_blocks_estimate_without_warning", func(t *testing.T) {
		cases := []struct {
			name string
			in   RequestSpeedInput
		}{
			{
				name: "single_frame",
				in: RequestSpeedInput{
					DurationMS: 4500, FirstEventMS: 4500, LastOutputMS: 4500,
					ReplyTokens: 48, FirstOutputTokens: 48, OutputChunks: 1,
				},
			},
			{
				name: "tool_call",
				in: RequestSpeedInput{
					DurationMS: 5200, FirstEventMS: 4800, LastOutputMS: 5100,
					ReasoningTokens: 200, ReplyTokens: 30, FirstOutputTokens: 100,
					OutputChunks: 5, ReasoningChunks: 3, ToolCalls: 1,
				},
			},
			{
				name: "non_stream_request",
				in: RequestSpeedInput{
					DurationMS: 6800, FirstEventMS: 6200, LastOutputMS: 6700,
					ReasoningTokens: 1200, ReplyTokens: 200, FirstOutputTokens: 150,
					OutputChunks: 8, ReasoningChunks: 4, NonStream: true,
				},
			},
			{
				name: "non_stream_thinking_zero_chunks",
				in: RequestSpeedInput{
					DurationMS: 34800, FirstEventMS: 33700, LastOutputMS: 34800,
					ReasoningTokens: 2900, ReplyTokens: 100, FirstOutputTokens: 150,
					OutputChunks: 6, ReasoningChunks: 0,
				},
			},
			{
				name: "non_stream_thinking_few_chunks",
				in: RequestSpeedInput{
					DurationMS: 5979, FirstEventMS: 4811, LastOutputMS: 5947,
					ReasoningTokens: 430, ReplyTokens: 203, FirstOutputTokens: 149,
					OutputChunks: 10, ReasoningChunks: 1,
				},
			},
		}
		for _, tc := range cases {
			got := ComputeRequestSpeed(tc.in)
			if got.TokensPerSecond <= 0 || got.Warning != "" || got.Note != SpeedNoteWholeRequest {
				t.Fatalf("%s got=%+v, want positive speed with empty warning and note=%q", tc.name, got, SpeedNoteWholeRequest)
			}
		}
		empty := ComputeRequestSpeed(RequestSpeedInput{DurationMS: 4500})
		if empty.TokensPerSecond != 0 || empty.Warning != "" || empty.Note != "" {
			t.Fatalf("empty output got=%+v, want zero result", empty)
		}
	})
}
