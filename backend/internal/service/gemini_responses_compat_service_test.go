//go:build unit

package service

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestGeminiResponsesCompat_UpstreamResponseModel(t *testing.T) {
	for _, tc := range []struct {
		name, wantModel string
		stream, collect bool
	}{
		{name: "json", wantModel: "gemini-4-neon-preview"},
		{name: "collected_stream", wantModel: "gemini-4-neon-preview", collect: true},
		{name: "stream", wantModel: "gemini-4-neon-preview", stream: true},
		{name: "absent_model"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := `{"candidates":[{"content":{"parts":[{"text":"accepted answer"}]},"finishReason":"STOP"}]}`
			if tc.wantModel != "" {
				body = fmt.Sprintf(`{"modelVersion":%q,%s`, tc.wantModel, body[1:])
			}
			account := geminiSignalTestAccount()
			contentType := "application/json"
			if tc.collect {
				account.Type = AccountTypeOAuth
				account.Credentials["access_token"] = "test-token"
				account.Credentials["project_id"] = "test-project"
				body = `{"response":` + body + `}`
			}
			if tc.stream || tc.collect {
				contentType = "text/event-stream"
				body = "data: " + body + "\n\n"
			}
			svc := newGeminiSignalService(contentType, body)
			svc.tokenProvider = &GeminiTokenProvider{}
			c, rec := newGeminiNativeTestContext(t)
			c.Request.URL.Path = "/v1/responses"
			request := []byte(fmt.Sprintf(`{"model":"gemini-4-neon","input":"hi","stream":%t,"store":false}`, tc.stream))
			var result *ForwardResult
			var err error
			require.NotPanics(t, func() {
				result, err = svc.ForwardAsResponses(c.Request.Context(), c, account, request)
			})
			require.NoError(t, err)
			require.Equal(t, http.StatusOK, rec.Code)
			require.Contains(t, rec.Body.String(), "accepted answer")
			require.Equal(t, tc.wantModel, result.UpstreamResponseModel)
		})
	}
}

func TestGeminiResponsesCompat_LateModelMismatch(t *testing.T) {
	for _, store := range []bool{true, false} {
		t.Run(fmt.Sprintf("store=%t", store), func(t *testing.T) {
			body := "data: " + `{"modelVersion":"gemini-4-neon","candidates":[{"content":{"parts":[{"text":"accepted answer"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":3,"candidatesTokenCount":2}}` + "\n\n" +
				"data: " + `{"modelVersion":"gemini-4-carbon","candidates":[{"content":{"parts":[{"text":"rejected answer"}]}}]}` + "\n\n"
			svc, upstream, _ := newGeminiSingleCheckService(geminiSequenceUpstreamResponse{status: http.StatusOK, body: body})
			svc.cfg.Gateway.MaxSameAccountRetriesGemini = 3
			cache := &geminiResponsesStateMemoryCache{}
			svc.cache = cache
			c, rec := newGeminiNativeTestContext(t)
			c.Request.URL.Path = "/v1/responses"
			request := []byte(fmt.Sprintf(`{"model":"gemini-4-neon","input":"hi","stream":true,"store":%t}`, store))
			result, err := svc.ForwardAsResponses(context.Background(), c, geminiAgentRouterTestAccount(), request)

			require.NoError(t, err)
			require.Equal(t, http.StatusOK, rec.Code)
			require.Equal(t, 1, upstream.calls)
			require.Equal(t, 3, result.Usage.InputTokens)
			require.Equal(t, 2, result.Usage.OutputTokens)
			require.NotNil(t, result.FirstTokenMs)
			require.True(t, result.UpstreamResponseModelConflict)
			wire := rec.Body.String()
			require.Contains(t, wire, "accepted answer")
			for _, rejected := range []string{"rejected answer", "response.completed", "response.incomplete", "[DONE]"} {
				require.NotContains(t, wire, rejected)
			}
			require.Equal(t, 1, strings.Count(wire, "event: response.failed\n"), wire)
			var created, failed gjson.Result
			for _, frame := range strings.Split(wire, "\n\n") {
				name, data, ok := strings.Cut(frame, "\ndata: ")
				if !ok {
					continue
				}
				switch name {
				case "event: response.created":
					created = gjson.Parse(data)
				case "event: response.failed":
					failed = gjson.Parse(data)
				}
			}
			id := created.Get("response.id").String()
			require.NotEmpty(t, id)
			require.Equal(t, id, failed.Get("response.id").String())
			require.Equal(t, "response.failed", failed.Get("type").String())
			require.True(t, failed.Get("sequence_number").Exists())
			require.Greater(t, failed.Get("sequence_number").Int(), created.Get("sequence_number").Int())
			require.Equal(t, "response", failed.Get("response.object").String())
			require.Positive(t, failed.Get("response.created_at").Int())
			require.Equal(t, "gemini-4-neon", failed.Get("response.model").String())
			require.Equal(t, "failed", failed.Get("response.status").String())
			require.Equal(t, "[]", failed.Get("response.output").Raw)
			require.Equal(t, "response_model_mismatch", failed.Get("response.error.code").String())
			require.Contains(t, failed.Get("response.error.message").String(), "model mismatch")
			require.Zero(t, cache.setCalls)

			followup, followupRec := newGeminiNativeTestContext(t)
			followup.Request.URL.Path = "/v1/responses"
			_, err = svc.ForwardAsResponses(context.Background(), followup, geminiAgentRouterTestAccount(),
				[]byte(fmt.Sprintf(`{"model":"gemini-4-neon","input":"continue","previous_response_id":%q}`, id)))
			require.Error(t, err)
			require.Equal(t, "previous_response_not_found", gjson.Get(followupRec.Body.String(), "error.code").String())
			require.Equal(t, 1, upstream.calls)
			require.Zero(t, cache.setCalls)
		})
	}
}

func TestGeminiResponsesCompat_LateModelMismatchAfterCustomToolKeepsSequence(t *testing.T) {
	body := "data: " + `{"modelVersion":"gemini-4-neon","candidates":[{"content":{"parts":[{"functionCall":{"name":"apply_patch","args":{"input":"abc"}}}]}}],"usageMetadata":{"promptTokenCount":3,"candidatesTokenCount":2}}` + "\n\n" +
		"data: " + `{"modelVersion":"gemini-4-carbon","candidates":[{"content":{"parts":[{"text":"rejected answer"}]}}]}` + "\n\n"
	svc, upstream, _ := newGeminiSingleCheckService(geminiSequenceUpstreamResponse{status: http.StatusOK, body: body})
	svc.cfg.Gateway.MaxSameAccountRetriesGemini = 3
	cache := &geminiResponsesStateMemoryCache{}
	svc.cache = cache
	c, rec := newGeminiNativeTestContext(t)
	c.Request.URL.Path = "/v1/responses"
	request := []byte(`{"model":"gemini-4-neon","input":"hi","stream":true,"store":true,"tools":[{"type":"custom","name":"apply_patch","description":"patch"}]}`)

	result, err := svc.ForwardAsResponses(c.Request.Context(), c, geminiAgentRouterTestAccount(), request)

	require.NoError(t, err)
	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, 1, upstream.calls)
	require.Equal(t, 3, result.Usage.InputTokens)
	require.Equal(t, 2, result.Usage.OutputTokens)
	require.Zero(t, cache.setCalls)
	var eventTypes []string
	var sequences []int64
	for _, frame := range strings.Split(strings.TrimSpace(rec.Body.String()), "\n\n") {
		name, data, ok := strings.Cut(frame, "\ndata: ")
		require.True(t, ok, "SSE 帧缺少 data：%s", frame)
		event := gjson.Parse(data)
		eventType := event.Get("type").String()
		require.Equal(t, "event: "+eventType, name)
		require.True(t, event.Get("sequence_number").Exists())
		eventTypes = append(eventTypes, eventType)
		sequences = append(sequences, event.Get("sequence_number").Int())
		if eventType == "response.output_item.added" {
			require.Equal(t, "custom_tool_call", event.Get("item.type").String())
		}
	}
	require.Equal(t, []string{"response.created", "response.output_item.added", "response.failed"}, eventTypes)
	require.Equal(t, []int64{0, 1, 2}, sequences)
}

func TestGeminiResponsesCompat_LateModelMismatchKeepsStreamUnfinished(t *testing.T) {
	const terminalChunk = "data: " + `{"candidates":[{"content":{"parts":[{"text":"accepted"}]},"finishReason":"STOP"}]}` + "\n\n"
	upstream := &http.Response{
		StatusCode: http.StatusOK,
		Body: &tnErrReader{
			data: []byte(terminalChunk),
			err:  &geminiResponseModelMismatchError{sentModel: "gemini-4-neon", responseModel: "gemini-4-carbon"},
		},
	}
	svc := newGeminiSignalService("text/event-stream", "")
	c, rec := newGeminiNativeTestContext(t)
	result, err := svc.handleOpenAIStreamingResponseFromGemini(c.Request.Context(), c, upstream,
		time.Now(), "gemini-4-neon", false, geminiOpenAIForwardOptions{protocol: geminiOpenAIProtocolResponses})

	require.NoError(t, err)
	require.False(t, result.finished)
	require.Contains(t, rec.Body.String(), "event: response.failed\n")
	require.NotContains(t, rec.Body.String(), "event: response.completed\n")
}
