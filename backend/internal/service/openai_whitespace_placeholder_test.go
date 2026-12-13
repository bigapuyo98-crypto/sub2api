package service

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// 上游可能在回复前推送一条只有一个空格的占位消息，接着发送保活帧和真实输出或失败事件。
func openAIWhitespacePlaceholderStream(tail ...string) string {
	return strings.Join(append([]string{
		"event: response.created",
		`data: {"type":"response.created","response":{"id":"resp_ws","created_at":1700000000},"sequence_number":0}`,
		"",
		"event: response.in_progress",
		`data: {"type":"response.in_progress","response":{"id":"resp_ws","created_at":1700000000},"sequence_number":1}`,
		"",
		"event: response.output_item.added",
		`data: {"type":"response.output_item.added","item":{"id":"msg_subfirst_1","type":"message","role":"assistant","content":[]},"output_index":0,"sequence_number":2}`,
		"",
		"event: response.content_part.added",
		`data: {"type":"response.content_part.added","item_id":"msg_subfirst_1","part":{"type":"output_text","text":""},"sequence_number":3}`,
		"",
		"event: response.output_text.delta",
		`data: {"type":"response.output_text.delta","item_id":"msg_subfirst_1","delta":" ","sequence_number":4}`,
		"",
		"event: response.output_text.done",
		`data: {"type":"response.output_text.done","item_id":"msg_subfirst_1","text":" ","sequence_number":5}`,
		"",
		"event: response.content_part.done",
		`data: {"type":"response.content_part.done","item_id":"msg_subfirst_1","part":{"type":"output_text","text":" "},"sequence_number":6}`,
		"",
		"event: response.output_item.done",
		`data: {"type":"response.output_item.done","item":{"id":"msg_subfirst_1","type":"message","role":"assistant","content":[{"type":"output_text","text":" "}]},"output_index":0,"sequence_number":7}`,
		"",
		": keepalive",
		"",
	}, tail...), "\n")
}

const openAIWhitespacePlaceholderFailed = `data: {"type":"response.failed","response":{"id":"resp_ws","status":"failed","output":[],"error":{"code":"upstream_error","message":"Upstream request failed"}},"sequence_number":0}`

func newOpenAIWhitespacePlaceholderPoolAccount() *Account {
	return &Account{
		ID:       1,
		Name:     "pool-apikey",
		Platform: PlatformOpenAI,
		Type:     AccountTypeAPIKey,
		Credentials: map[string]any{
			"pool_mode":                    true,
			"pool_mode_retry_count":        float64(6),
			"pool_mode_retry_status_codes": []any{float64(401), float64(403), float64(429), float64(502)},
		},
	}
}

func runOpenAIWhitespacePlaceholderStream(t *testing.T, passthrough bool, stream string) (*httptest.ResponseRecorder, *gin.Context, error) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	svc := &OpenAIGatewayService{cfg: &config.Config{Gateway: config.GatewayConfig{MaxLineSize: defaultMaxLineSize}}}
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"X-Request-Id": []string{"rid-whitespace-placeholder"}},
		Body:       io.NopCloser(strings.NewReader(stream)),
	}
	account := newOpenAIWhitespacePlaceholderPoolAccount()
	var err error
	if passthrough {
		_, err = svc.handleStreamingResponsePassthrough(c.Request.Context(), resp, c, account, time.Now(), "gpt-6.3-astra", "gpt-6.3-astra")
	} else {
		_, err = svc.handleStreamingResponse(c.Request.Context(), resp, c, account, time.Now(), "gpt-6.3-astra", "gpt-6.3-astra")
	}
	return rec, c, err
}

func TestOpenAIStreamWhitespacePlaceholderFailureRetriesOnPoolAccount(t *testing.T) {
	stream := openAIWhitespacePlaceholderStream(openAIWhitespacePlaceholderFailed, "")
	for _, passthrough := range []bool{false, true} {
		t.Run(map[bool]string{false: "native", true: "passthrough"}[passthrough], func(t *testing.T) {
			rec, c, err := runOpenAIWhitespacePlaceholderStream(t, passthrough, stream)

			var failoverErr *UpstreamFailoverError
			require.ErrorAs(t, err, &failoverErr)
			require.Equal(t, http.StatusBadGateway, failoverErr.StatusCode)
			require.True(t, failoverErr.RetryableOnSameAccount, "502 is in the pool retry list, so the placeholder failure must use same-account retry")
			require.Equal(t, -1, OpenAICompactKeepaliveAdjustedWrittenSize(c), "no semantic bytes may reach the client before a replayable failure")
			require.NotContains(t, rec.Body.String(), "msg_subfirst_1")
			require.NotContains(t, rec.Body.String(), "response.failed")
		})
	}
}

func TestOpenAIStreamWhitespacePlaceholderStaysPrivateUntilRealOutput(t *testing.T) {
	stream := openAIWhitespacePlaceholderStream(
		"event: response.output_item.added",
		`data: {"type":"response.output_item.added","item":{"id":"msg_real","type":"message","role":"assistant","content":[]},"output_index":1,"sequence_number":8}`,
		"",
		"event: response.output_text.delta",
		`data: {"type":"response.output_text.delta","item_id":"msg_real","delta":"ok","sequence_number":9}`,
		"",
		"event: response.completed",
		`data: {"type":"response.completed","response":{"id":"resp_ws","created_at":1700000000,"status":"completed","output":[{"id":"msg_real","type":"message","content":[{"type":"output_text","text":"ok"}]}],"usage":{"input_tokens":3,"output_tokens":1,"total_tokens":4}},"sequence_number":10}`,
		"",
	)
	for _, passthrough := range []bool{false, true} {
		t.Run(map[bool]string{false: "native", true: "passthrough"}[passthrough], func(t *testing.T) {
			rec, _, err := runOpenAIWhitespacePlaceholderStream(t, passthrough, stream)

			require.NoError(t, err)
			// 按顺序核对全部数据帧，防止占位丢失或重复，忽略保活注释。
			require.Equal(t, collectSSEDataPayloads(t, stream), collectSSEDataPayloads(t, rec.Body.String()))
		})
	}
}

// 只有空白占位就 completed 的流按空回复处理：不把空白当成功交给客户端。
func TestOpenAIStreamWhitespaceOnlyCompletedIsEmptyTurn(t *testing.T) {
	stream := openAIWhitespacePlaceholderStream(
		`data: {"type":"response.completed","response":{"id":"resp_ws","status":"completed","output":[{"id":"msg_subfirst_1","type":"message","content":[{"type":"output_text","text":" "}]}],"usage":{"input_tokens":3,"output_tokens":1,"total_tokens":4}},"sequence_number":8}`,
		"",
	)
	for _, passthrough := range []bool{false, true} {
		t.Run(map[bool]string{false: "native", true: "passthrough"}[passthrough], func(t *testing.T) {
			rec, c, err := runOpenAIWhitespacePlaceholderStream(t, passthrough, stream)

			var failoverErr *UpstreamFailoverError
			require.ErrorAs(t, err, &failoverErr)
			require.Equal(t, http.StatusBadGateway, failoverErr.StatusCode)
			require.False(t, failoverErr.RetryableOnSameAccount)
			require.Zero(t, rec.Body.Len())
			rawEvents, ok := c.Get(OpsUpstreamErrorsKey)
			require.True(t, ok)
			events, ok := rawEvents.([]*OpsUpstreamErrorEvent)
			require.True(t, ok)
			require.NotEmpty(t, events)
			require.Equal(t, openAIResponsesEmptyCompletedMessage, events[len(events)-1].Message)
		})
	}
}

func TestOpenAIStreamFailureAfterRealOutputStaysOnStream(t *testing.T) {
	stream := strings.Join([]string{
		"event: response.created",
		`data: {"type":"response.created","response":{"id":"resp_ws"},"sequence_number":0}`,
		"",
		"event: response.output_text.delta",
		`data: {"type":"response.output_text.delta","item_id":"msg_real","delta":"partial","sequence_number":1}`,
		"",
		openAIWhitespacePlaceholderFailed,
		"",
	}, "\n")
	for _, passthrough := range []bool{false, true} {
		t.Run(map[bool]string{false: "native", true: "passthrough"}[passthrough], func(t *testing.T) {
			rec, c, err := runOpenAIWhitespacePlaceholderStream(t, passthrough, stream)

			require.Error(t, err)
			var failoverErr *UpstreamFailoverError
			require.NotErrorAs(t, err, &failoverErr, "replay after real output would duplicate content")
			require.Contains(t, rec.Body.String(), `"delta":"partial"`)
			require.Contains(t, rec.Body.String(), "response.failed")
			rawEvents, ok := c.Get(OpsUpstreamErrorsKey)
			require.True(t, ok)
			events, ok := rawEvents.([]*OpsUpstreamErrorEvent)
			require.True(t, ok)
			require.NotEmpty(t, events)
			require.Equal(t, openAIStreamFailedAfterOutputKind, events[len(events)-1].Kind)
		})
	}
}

func TestOpenAIStreamWhitespaceOnlyTextIsNotClientOutput(t *testing.T) {
	for _, tt := range []struct {
		payload string
		want    bool
	}{
		{`{"type":"response.output_text.delta","delta":" "}`, false},
		{`{"type":"response.output_text.delta","delta":"\n\t "}`, false},
		{`{"type":"response.output_text.done","text":" "}`, false},
		{`{"type":"response.content_part.done","part":{"type":"output_text","text":" "}}`, false},
		{`{"type":"response.output_item.done","item":{"type":"message","content":[{"type":"output_text","text":" "}]}}`, false},
		{`{"type":"response.output_text.delta","delta":" ok"}`, true},
		{`{"type":"response.output_item.done","item":{"type":"message","content":[{"type":"output_text","text":"ok"}]}}`, true},
		// 工具参数里的空白属于协议内容，不按占位处理。
		{`{"type":"response.function_call_arguments.delta","delta":" "}`, true},
		{`{"type":"response.function_call_arguments.done","arguments":" "}`, true},
		{`{"type":"response.custom_tool_call_input.delta","delta":" "}`, true},
		{`{"type":"response.custom_tool_call_input.done","input":" "}`, true},
	} {
		eventType := gjson.Get(tt.payload, "type").String()
		require.Equal(t, tt.want, openAIStreamDataStartsClientOutput(tt.payload, eventType), tt.payload)
		require.Equal(t, tt.want, openAIStreamDataStartsVisibleOutput(tt.payload, eventType), tt.payload)
	}
}

// 结构事件是否提交客户端输出：只有空白的文本不提交，工具参数与未知类型照旧提交。
func TestOpenAIStreamStructuralEventClientOutputBoundary(t *testing.T) {
	for _, tt := range []struct {
		payload string
		want    bool
	}{
		{`{"type":"response.output_item.added","item":{"type":"message","content":[{"type":"output_text","text":" "}]}}`, false},
		{`{"type":"response.output_item.added","item":{"type":"reasoning","summary":[{"type":"summary_text","text":" "}]}}`, false},
		{`{"type":"response.output_item.added","item":{"type":"reasoning","summary":[{"type":"summary_text","text":"think"}]}}`, true},
		{`{"type":"response.output_item.added","item":{"type":"reasoning"}}`, false},
		{`{"type":"response.output_item.added","item":{"type":"reasoning","encrypted_content":"e"}}`, true},
		{`{"type":"response.output_item.added","item":{"type":"function_call","arguments":""}}`, false},
		{`{"type":"response.output_item.added","item":{"type":"function_call","arguments":" "}}`, true},
		{`{"type":"response.output_item.added","item":{"type":"custom_tool_call","input":""}}`, false},
		{`{"type":"response.output_item.added","item":{"type":"custom_tool_call","input":"x"}}`, true},
		{`{"type":"response.output_item.added","item":{"type":"compaction","encrypted_content":""}}`, false},
		{`{"type":"response.output_item.added","item":{"type":"compaction","encrypted_content":"e"}}`, true},
		{`{"type":"response.output_item.added","item":{"type":"web_search_call"}}`, true},
		{`{"type":"response.output_item.added","item":"x"}`, true},
		{`{"type":"response.output_item.done","item":{"type":"function_call","arguments":""}}`, true},
		{`{"type":"response.content_part.added","part":{"type":"refusal","refusal":" "}}`, false},
		{`{"type":"response.content_part.added","part":{"type":"refusal","refusal":"no"}}`, true},
		{`{"type":"response.content_part.added","part":{"type":"input_audio"}}`, true},
		{`{"type":"response.content_part.added","part":"x"}`, true},
		{`{"type":"response.reasoning_summary_part.added","part":{"type":"summary_text","text":" "}}`, false},
		{`{"type":"response.reasoning_summary_part.added","part":{"type":"summary_text","text":"think"}}`, true},
		{`{"type":"response.refusal.done","refusal":" "}`, false},
		{`{"type":"response.created","response":{}}`, false},
	} {
		eventType := gjson.Get(tt.payload, "type").String()
		require.Equal(t, tt.want, openAIStreamDataStartsClientOutput(tt.payload, eventType), tt.payload)
	}
}
