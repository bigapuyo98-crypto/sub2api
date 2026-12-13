//go:build unit

package handler

import (
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func whitespacePoolUpstream(failures int) *astraProCapturedUpstream {
	const failure = `data: {"type":"response.created","response":{"id":"resp_placeholder"}}

data: {"type":"response.output_item.added","item":{"type":"message","id":"msg_subfirst_1","role":"assistant","content":[]}}

data: {"type":"response.content_part.added","part":{"type":"output_text","text":""}}

data: {"type":"response.output_text.delta","item_id":"msg_subfirst_1","delta":" "}

data: {"type":"response.output_text.done","text":" "}

data: {"type":"response.content_part.done","part":{"type":"output_text","text":" "}}

data: {"type":"response.output_item.done","item":{"type":"message","id":"msg_subfirst_1","content":[{"type":"output_text","text":" "}]}}

: keepalive

data: {"type":"response.failed","response":{"id":"resp_placeholder","status":"failed","output":[],"error":{"code":"upstream_error","message":"Upstream request failed"}}}

`
	var answers []*http.Response
	for range failures {
		answers = append(answers, preContentSSEResponse(io.NopCloser(strings.NewReader(failure))))
	}
	// 连续失败七次时，第八个成功响应必须留在上游，不能多重试一次。
	success := preContentSSEResponse(io.NopCloser(strings.NewReader(openAIPassthroughKeepaliveSuccessSSE)))
	return newAstraProCapturedUpstream(append(answers, success)...)
}

func TestResponsesWhitespacePoolBudget(t *testing.T) {
	for _, tc := range []struct {
		name        string
		passthrough bool
		failures    int
		status      int
	}{
		{"native_last_retry", false, 6, http.StatusOK},
		{"passthrough_last_retry", true, 6, http.StatusOK},
		{"native_exhausted", false, 7, http.StatusBadGateway},
		{"passthrough_exhausted", true, 7, http.StatusBadGateway},
	} {
		t.Run(tc.name, func(t *testing.T) {
			accounts := solToolsTestAccounts(true)
			account := &accounts[0]
			delete(account.Credentials, "model_mapping")
			account.Credentials["pool_mode"] = true
			account.Credentials["pool_mode_retry_count"] = 6
			account.Credentials["pool_mode_retry_status_codes"] = []any{float64(502)}
			account.Extra["openai_passthrough"] = tc.passthrough
			upstream := whitespacePoolUpstream(tc.failures)
			h, _ := newSolToolsFailoverHandler(t, accounts, upstream)
			c, rec := newAstraProFailoverContext(t, `{"model":"gpt-6.3-astra","stream":true,"input":"hello"}`)
			h.Responses(c)

			_, ids, _ := upstream.snapshot()
			require.Equal(t, []int64{1, 1, 1, 1, 1, 1, 1}, ids)
			require.Equal(t, tc.status, rec.Code)
			body := rec.Body.String()
			require.NotContains(t, body, "msg_subfirst_1")
			require.NotContains(t, body, "resp_placeholder")
			require.NotContains(t, body, "response.failed")
			require.Equal(t, tc.status == http.StatusOK, strings.Contains(body, "resp_passthrough_ok"))
		})
	}
}
