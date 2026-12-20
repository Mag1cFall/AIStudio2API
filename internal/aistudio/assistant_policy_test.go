package aistudio

import (
	"encoding/json"
	"net/http"
	"testing"
)

func TestDecodeAssistantFailureContentPolicy(t *testing.T) {
	cases := []struct {
		name       string
		raw        string
		wantStatus int
		wantCode   int
	}{
		{
			name:       "sensitive_words_no_detail",
			raw:        `["The prompt could not be submitted. The prompt contains sensitive words that violate our policies.", null]`,
			wantStatus: http.StatusBadRequest,
			wantCode:   3,
		},
		{
			name:       "output_blocked_with_detail",
			raw:        `["The model output could not be generated. Please adjust your prompt and try again.", ["PROHIBITED_CONTENT", null, null, false, false, "PROHIBITED_CONTENT", null]]`,
			wantStatus: http.StatusBadRequest,
			wantCode:   3,
		},
		{
			name:       "safety_reason_code_only",
			raw:        `["Generation halted.", [null, null, null, false, false, "SAFETY", null]]`,
			wantStatus: http.StatusBadRequest,
			wantCode:   3,
		},
		{
			name:       "quota_exceeded_remains_429",
			raw:        `["Quota exceeded. Please try again later.", null]`,
			wantStatus: http.StatusTooManyRequests,
			wantCode:   8,
		},
		{
			name:       "generic_internal_error_remains_502",
			raw:        `["Internal error encountered.", null]`,
			wantStatus: http.StatusBadGateway,
			wantCode:   0,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rpcErr, _, err := decodeAssistantFailure(assistantStreamMethod, json.RawMessage(tc.raw), "step[5]", nil)
			if err != nil {
				t.Fatalf("decodeAssistantFailure returned unexpected error: %v", err)
			}
			if rpcErr.StatusCode != tc.wantStatus || rpcErr.Code != tc.wantCode {
				t.Fatalf("got status=%d code=%d, want status=%d code=%d (msg=%q)", rpcErr.StatusCode, rpcErr.Code, tc.wantStatus, tc.wantCode, rpcErr.Message)
			}
			if tc.wantStatus == http.StatusBadRequest && regenerable(t.Context(), rpcErr, nil, false) {
				t.Fatalf("400 content policy error must not trigger regeneration")
			}
		})
	}
}
