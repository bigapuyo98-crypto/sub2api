//go:build unit

package service

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

const geminiUnsupportedClientTestBody = `{"error":{"code":400,"message":"Google Vertex bad request: unsupported client for Antigravity channel: Pi Coding Agent requests are rejected upstream by Google; please use a supported client or switch to an official API channel [trace_id=test-client-rejection]","status":"INVALID_ARGUMENT"}}`

func TestGeminiAgentRouterUnsupportedClient_BypassesAccountPolicies(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, entry := range geminiModelRetryEntrypoints {
		for _, stream := range []bool{false, true} {
			for _, policy := range []string{"none", "temp_unschedulable", "custom_400"} {
				t.Run(fmt.Sprintf("%s/stream=%t/policy=%s", entry.name, stream, policy), func(t *testing.T) {
					svc, sequence, repo := newGeminiSingleCheckService(geminiSequenceUpstreamResponse{
						status: http.StatusBadRequest, body: geminiUnsupportedClientTestBody,
					})
					svc.cfg.Gateway.MaxSameAccountRetriesGemini = 2
					svc.httpUpstream = &geminiModelRetryHTTPStub{geminiSequenceUpstreamStub: sequence}
					account := geminiAgentRouterTestAccount()
					switch policy {
					case "temp_unschedulable":
						account.Credentials["temp_unschedulable_enabled"] = true
						account.Credentials["temp_unschedulable_rules"] = []any{map[string]any{
							"error_code": float64(400), "keywords": []any{"unsupported client"},
							"duration_minutes": float64(30), "scope": TempUnschedScopeAccount,
						}}
					case "custom_400":
						account.Credentials["custom_error_codes_enabled"] = true
						account.Credentials["custom_error_codes"] = []any{float64(400)}
					}
					c, rec := newGeminiNativeTestContext(t)

					result, err := entry.forward(context.Background(), c, svc, account, "gemini-4-neon", stream)

					var failoverErr *UpstreamFailoverError
					require.ErrorAs(t, err, &failoverErr)
					require.Nil(t, result)
					require.Equal(t, GatewayFailureReason("gemini_ar_unsupported_client"), failoverErr.Reason)
					require.Equal(t, GatewayFailureStageInference, failoverErr.Stage)
					require.Equal(t, GatewayFailureScopeRequest, failoverErr.Scope)
					require.Equal(t, NextAccountRetry, failoverErr.NextAccountAction)
					require.True(t, failoverErr.RequestScopedTransient)
					require.False(t, failoverErr.RetryableOnSameAccount)
					require.Equal(t, http.StatusBadRequest, failoverErr.StatusCode)
					require.Equal(t, geminiUnsupportedClientTestBody, string(failoverErr.ResponseBody))
					require.Equal(t, "model-attempt-1", failoverErr.ResponseHeaders.Get("x-request-id"))
					require.Equal(t, 1, sequence.calls)
					require.False(t, c.Writer.Written())
					require.Zero(t, rec.Body.Len())
					require.Zero(t, repo.tempCalls)
					require.Zero(t, repo.setErrCalls)
					require.Empty(t, repo.modelRateLimitCalls)
					events := upstreamErrorEventsFromContext(t, c)
					require.Len(t, events, 1)
					require.Equal(t, string(failoverErr.Reason), events[0].Reason)
					require.Equal(t, "model-attempt-1", events[0].UpstreamRequestID)
					require.Contains(t, events[0].Message, "attempt=1")
					require.Empty(t, events[0].UpstreamResponseBody)
					require.Empty(t, events[0].Detail)
					require.NotContains(t, events[0].Message, "test-key")
				})
			}
		}
	}
}

func TestGeminiAgentRouterUnsupportedClient_RejectsUnrelatedResponses(t *testing.T) {
	for _, entry := range geminiModelRetryEntrypoints {
		for _, stream := range []bool{false, true} {
			for _, tc := range []struct {
				name string
				host string
				body string
			}{
				{"other_host", "generativelanguage.googleapis.com", geminiUnsupportedClientTestBody},
				{"lookalike_host", "agentrouter.org.example.com", geminiUnsupportedClientTestBody},
				{"ordinary_400", "agentrouter.org", `{"error":{"message":"Invalid request"}}`},
				{"missing_channel", "agentrouter.org", strings.ReplaceAll(geminiUnsupportedClientTestBody, "unsupported client for Antigravity channel", "invalid request")},
				{"missing_client", "agentrouter.org", strings.ReplaceAll(geminiUnsupportedClientTestBody, "Pi Coding Agent", "another client")},
				{"missing_rejection", "agentrouter.org", strings.ReplaceAll(geminiUnsupportedClientTestBody, "rejected upstream by Google", "unrecognized")},
				{"invalid_json", "agentrouter.org", geminiUnsupportedClientTestBody + " invalid"},
				{"outside_error_message", "agentrouter.org", strings.ReplaceAll(geminiUnsupportedClientTestBody, `"error":`, `"result":`)},
			} {
				t.Run(fmt.Sprintf("%s/stream=%t/%s", entry.name, stream, tc.name), func(t *testing.T) {
					svc, upstream, repo := newGeminiSingleCheckService(geminiSequenceUpstreamResponse{status: http.StatusBadRequest, body: tc.body})
					account := geminiAgentRouterTestAccount()
					account.Credentials["base_url"] = "https://" + tc.host
					c, rec := newGeminiNativeTestContext(t)

					_, err := entry.forward(context.Background(), c, svc, account, "gemini-4-neon", stream)

					var failoverErr *UpstreamFailoverError
					require.False(t, errors.As(err, &failoverErr), "普通400不得进入换号循环: %v", err)
					require.Equal(t, http.StatusBadRequest, rec.Code)
					require.Equal(t, 1, upstream.calls)
					require.Zero(t, repo.tempCalls)
					require.Zero(t, repo.setErrCalls)
				})
			}
		}
	}
}

func TestGeminiAgentRouterUnsupportedClient_CanceledDoesNotFailOver(t *testing.T) {
	for _, entry := range geminiModelRetryEntrypoints {
		t.Run(entry.name, func(t *testing.T) {
			svc, upstream, repo := newGeminiSingleCheckService(geminiSequenceUpstreamResponse{status: http.StatusBadRequest, body: geminiUnsupportedClientTestBody})
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			svc.httpUpstream = &geminiModelRetryHTTPStub{geminiSequenceUpstreamStub: upstream, beforeDo: func(*http.Request, int64) { cancel() }}
			c, rec := newGeminiNativeTestContext(t)

			_, err := entry.forward(ctx, c, svc, geminiAgentRouterTestAccount(), "gemini-4-neon", false)

			require.ErrorIs(t, err, context.Canceled)
			var failoverErr *UpstreamFailoverError
			require.False(t, errors.As(err, &failoverErr))
			require.Equal(t, 1, upstream.calls)
			require.False(t, c.Writer.Written())
			require.Zero(t, rec.Body.Len())
			require.Zero(t, repo.tempCalls)
			require.Zero(t, repo.setErrCalls)
		})
	}
}

func TestGeminiAgentRouterUnsupportedClient_CountTokensDoesNotFailOver(t *testing.T) {
	svc, upstream, _ := newGeminiSingleCheckService(geminiSequenceUpstreamResponse{status: http.StatusBadRequest, body: geminiUnsupportedClientTestBody})
	c, rec := newGeminiNativeTestContext(t)

	_, err := svc.ForwardNative(context.Background(), c, geminiAgentRouterTestAccount(), "gemini-4-neon", "countTokens", false, geminiSignalTestRequest())

	var failoverErr *UpstreamFailoverError
	require.False(t, errors.As(err, &failoverErr))
	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Equal(t, 1, upstream.calls)
	require.JSONEq(t, geminiUnsupportedClientTestBody, rec.Body.String())
}

func TestGeminiAgentRouterUnsupportedClient_CountTokensKeepsEstimateFallback(t *testing.T) {
	svc, upstream, _ := newGeminiSingleCheckService(geminiSequenceUpstreamResponse{status: http.StatusServiceUnavailable, body: `{"error":{"message":"backend busy"}}`})
	c, rec := newGeminiNativeTestContext(t)

	result, err := svc.ForwardNative(context.Background(), c, geminiAgentRouterTestAccount(), "gemini-4-neon", "countTokens", false, geminiSignalTestRequest())

	require.NoError(t, err)
	require.NotNil(t, result)
	require.Equal(t, http.StatusOK, rec.Code)
	require.Contains(t, rec.Body.String(), `"totalTokens":`)
	require.Equal(t, 1, upstream.calls)
}

func TestGeminiAgentRouterUnsupportedClient_SuccessMayQuoteRejection(t *testing.T) {
	message := "unsupported client for Antigravity channel: Pi Coding Agent requests are rejected upstream by Google"
	for _, entry := range geminiModelRetryEntrypoints {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%t", entry.name, stream), func(t *testing.T) {
				body := fmt.Sprintf(`{"modelVersion":"gemini-4-neon","candidates":[{"content":{"role":"model","parts":[{"text":%q}]},"finishReason":"STOP"}]}`, message)
				if stream {
					body = "data: " + body + "\n\n"
				}
				svc, upstream, _ := newGeminiSingleCheckService(geminiSequenceUpstreamResponse{status: http.StatusOK, body: body})
				c, rec := newGeminiNativeTestContext(t)

				_, err := entry.forward(context.Background(), c, svc, geminiAgentRouterTestAccount(), "gemini-4-neon", stream)

				require.NoError(t, err)
				require.Equal(t, http.StatusOK, rec.Code)
				require.Contains(t, rec.Body.String(), message)
				require.Equal(t, 1, upstream.calls)
			})
		}
	}
}

func TestGeminiAgentRouterUnsupportedClient_PreservesSignatureErrorHandling(t *testing.T) {
	for _, entry := range geminiModelRetryEntrypoints {
		t.Run(entry.name, func(t *testing.T) {
			svc, upstream, _ := newGeminiSingleCheckService(
				geminiSequenceUpstreamResponse{status: http.StatusBadRequest, body: `{"error":{"message":"Invalid thought signature"}}`},
				geminiSequenceUpstreamResponse{status: http.StatusOK, body: `{"modelVersion":"gemini-4-neon","candidates":[{"content":{"role":"model","parts":[{"text":"accepted answer"}]},"finishReason":"STOP"}]}`},
			)
			c, rec := newGeminiNativeTestContext(t)

			_, err := entry.forward(context.Background(), c, svc, geminiAgentRouterTestAccount(), "gemini-4-neon", false)

			var failoverErr *UpstreamFailoverError
			require.False(t, errors.As(err, &failoverErr))
			if entry.name == "messages" {
				require.NoError(t, err)
				require.Equal(t, 2, upstream.calls)
				require.Equal(t, http.StatusOK, rec.Code)
			} else {
				require.Error(t, err)
				require.Equal(t, 1, upstream.calls)
				require.Equal(t, http.StatusBadRequest, rec.Code)
			}
		})
	}
}
