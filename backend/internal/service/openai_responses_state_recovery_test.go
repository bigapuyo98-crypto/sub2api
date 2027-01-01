package service

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

const crossResourceStateError = `{"error":{"code":null,"type":"invalid_request_error","message":"The requested item was created under a different Azure OpenAI resource. Use the same resource that created the item to access it."}}`
const maskedResourceStateError = `{"error":{"code":null,"type":"invalid_request_error","param":"","message":"OpenAI Responses bad request: The requested item was created under a different *** OpenAI resource. Use the same resource that created the item to access it. [trace_id=1570ba9a03970045783f90d21e7ef16f]"}}`
const encryptedReplayStateError = `{"error":{"code":null,"type":"invalid_request_error","message":"The encrypted content gAAA_fixture could not be verified. Reason: Encrypted content could not be decrypted or parsed."}}`
const missingReasoningPairError = `{"error":{"code":null,"type":"invalid_request_error","message":"AR GPT: Item 'msg_history' of type 'message' was provided without its required 'reasoning' item: 'rs_history'. [trace_id=fixture]"}}`
const stateRecoveryInput = `{"model":"gpt-5","stream":false,"store":true,"input":[{"type":"reasoning","id":"rs_history","encrypted_content":"fixture-cipher","summary":[{"type":"summary_text","text":"keep reasoning summary"}]},{"type":"message","id":"msg_history","role":"assistant","content":[{"type":"output_text","text":"keep answer","nonce":9007199254740993}]},{"type":"function_call","id":"fc_history","call_id":"call_shared","name":"lookup","arguments":"{\"n\":9007199254740993}"},{"type":"function_call_output","call_id":"call_shared","output":"keep tool result"},{"role":"user","content":"next question"}],"tools":[{"type":"function","name":"lookup","parameters":{"type":"object"}}]}`

func stateRecoveryResponse(status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func stateRecoverySuccess() *http.Response {
	return stateRecoveryResponse(http.StatusOK, `{"id":"resp_recovered","model":"gpt-5","output":[],"usage":{"input_tokens":7,"output_tokens":3}}`)
}

func newStateRecoveryForward(t *testing.T, passthrough bool, responses ...*http.Response) (*OpenAIGatewayService, *gin.Context, *Account, *httpUpstreamRecorder, *httptest.ResponseRecorder) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	upstream := &httpUpstreamRecorder{responses: responses}
	cfg := &config.Config{}
	cfg.Security.URLAllowlist.Enabled = false
	svc := &OpenAIGatewayService{cfg: cfg, httpUpstream: upstream}
	account := &Account{
		ID: 73, Name: "state-recovery-fixture", Platform: PlatformOpenAI,
		Type: AccountTypeAPIKey, Concurrency: 1,
		Credentials: map[string]any{"api_key": "fixture-only", "base_url": "https://example.com"},
		Extra:       map[string]any{"use_responses_api": true, "openai_passthrough": passthrough},
	}
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	SetOpenAIClientTransport(c, OpenAIClientTransportHTTP)
	return svc, c, account, upstream, recorder
}

func TestOpenAIGatewayService_StateRecoveryCrossResource(t *testing.T) {
	svc, c, account, upstream, recorder := newStateRecoveryForward(t, false,
		stateRecoveryResponse(http.StatusBadRequest, crossResourceStateError), stateRecoverySuccess())
	body := []byte(stateRecoveryInput)
	original := bytes.Clone(body)

	result, err := svc.Forward(context.Background(), c, account, body)

	require.NoError(t, err)
	require.NotNil(t, result)
	require.Len(t, upstream.bodies, 2)
	require.Equal(t, original, body, "recovery must not mutate the caller's canonical bytes")
	first, retry := upstream.bodies[0], upstream.bodies[1]
	require.Equal(t, "msg_history", gjson.GetBytes(first, "input.1.id").String())
	require.Equal(t, "fixture-cipher", gjson.GetBytes(first, "input.0.encrypted_content").String())
	for _, path := range []string{"input.0.id", "input.1.id", "input.2.id", "input.0.encrypted_content"} {
		require.False(t, gjson.GetBytes(retry, path).Exists(), path)
	}
	require.Equal(t, "keep reasoning summary", gjson.GetBytes(retry, "input.0.summary.0.text").String())
	require.Equal(t, "9007199254740993", gjson.GetBytes(retry, "input.1.content.0.nonce").Raw)
	require.Equal(t, "call_shared", gjson.GetBytes(retry, "input.2.call_id").String())
	require.Equal(t, `{"n":9007199254740993}`, gjson.GetBytes(retry, "input.2.arguments").String())
	require.Equal(t, "keep tool result", gjson.GetBytes(retry, "input.3.output").String())
	require.Equal(t, "lookup", gjson.GetBytes(retry, "tools.0.name").String())
	for _, req := range upstream.requests {
		require.Equal(t, "https://example.com/v1/responses", req.URL.String())
		require.Equal(t, "Bearer fixture-only", req.Header.Get("Authorization"))
	}
	require.Equal(t, http.StatusOK, recorder.Code)
	require.Equal(t, "resp_recovered", gjson.Get(recorder.Body.String(), "id").String())
	require.NotContains(t, recorder.Body.String(), "different Azure")
}

func TestOpenAIGatewayService_StateRecoveryMissingReasoningPair(t *testing.T) {
	for _, passthrough := range []bool{false, true} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("passthrough=%v/stream=%v", passthrough, stream), func(t *testing.T) {
				success := stateRecoverySuccess()
				if stream {
					success = stateRecoveryStreamSuccess()
				}
				svc, c, account, upstream, recorder := newStateRecoveryForward(t, passthrough,
					stateRecoveryResponse(http.StatusBadRequest, missingReasoningPairError), success)
				body, err := sjson.SetBytes([]byte(stateRecoveryInput), "store", false)
				require.NoError(t, err)
				body, err = sjson.SetBytes(body, "stream", stream)
				require.NoError(t, err)
				body, err = sjson.SetRawBytes(body, "input.4", []byte(`{"type":"message","id":"msg_later","role":"assistant","content":[{"type":"output_text","text":"keep later answer"}]}`))
				require.NoError(t, err)
				original := bytes.Clone(body)

				_, err = svc.Forward(context.Background(), c, account, body)

				require.NotEmpty(t, upstream.bodies)
				first := upstream.bodies[0]
				require.False(t, gjson.GetBytes(first, "input.0.id").Exists())
				require.Equal(t, "fixture-cipher", gjson.GetBytes(first, "input.0.encrypted_content").String())
				require.Equal(t, "msg_history", gjson.GetBytes(first, "input.1.id").String())
				require.Equal(t, "msg_later", gjson.GetBytes(first, "input.4.id").String())
				require.Equal(t, 2, len(upstream.bodies), "上游拒绝缺少配对项的历史时，应只重发一次可回放的请求")
				require.NoError(t, err)
				require.Equal(t, http.StatusOK, recorder.Code)
				require.Equal(t, original, body)
				want := first
				for _, path := range []string{"input.1.id", "input.2.id", "input.4.id"} {
					want, err = sjson.DeleteBytes(want, path)
					require.NoError(t, err)
				}
				require.JSONEq(t, string(want), string(upstream.bodies[1]), "剥离可重放的历史项 ID，保留推理密文和工具配对")
				require.Equal(t, "9007199254740993", gjson.GetBytes(upstream.bodies[1], "input.1.content.0.nonce").Raw)
			})
		}
	}
}

func TestOpenAIGatewayService_StateRecoveryMissingReasoningPairBoundaries(t *testing.T) {
	for _, passthrough := range []bool{false, true} {
		for _, tc := range []struct {
			name, path, patch, errorBody string
			status, attempts             int
		}{
			{"secondPairStops", "", "", missingReasoningPairError, 400, 2},
			{"noTargetID", "input.1.id", `"msg_other"`, missingReasoningPairError, 400, 1},
			{"targetNotInline", "input.1.content", `null`, missingReasoningPairError, 400, 1},
			{"previousResponse", "previous_response_id", `"resp_saved"`, missingReasoningPairError, 400, 1},
			{"conversation", "conversation", `{"id":"conv_saved"}`, missingReasoningPairError, 400, 1},
			{"itemReference", "input.5", `{"type":"item_reference","id":"msg_saved"}`, missingReasoningPairError, 400, 1},
			{"normalizedReasoningReference", "input.5", `{"type":"item_reference","id":"rs_saved"}`, missingReasoningPairError, 400, 1},
			{"compaction", "input.5", `{"type":"compaction","encrypted_content":"only-history"}`, missingReasoningPairError, 400, 1},
			{"compactionSummary", "input.5", `{"type":"compaction_summary","summary":"only-history"}`, missingReasoningPairError, 400, 1},
			{"ordinaryBadRequest", "", "", `{"error":{"type":"invalid_request_error","message":"Invalid parameter"}}`, 400, 1},
			{"nearMiss", "", "", strings.Replace(missingReasoningPairError, "its required 'reasoning' item", "a required 'reasoning' item", 1), 400, 1},
			{"upstreamFailure", "", "", missingReasoningPairError, 502, 1},
			{"oauth", "", "", missingReasoningPairError, 400, 1},
			{"compact", "", "", missingReasoningPairError, 400, 1},
		} {
			t.Run(fmt.Sprintf("%s/passthrough=%v", tc.name, passthrough), func(t *testing.T) {
				svc, c, account, upstream, _ := newStateRecoveryForward(t, passthrough,
					stateRecoveryResponse(tc.status, tc.errorBody),
					stateRecoveryResponse(tc.status, tc.errorBody), stateRecoverySuccess())
				body, err := sjson.SetBytes([]byte(stateRecoveryInput), "store", false)
				require.NoError(t, err)
				if tc.path != "" {
					body, err = sjson.SetRawBytes(body, tc.path, []byte(tc.patch))
					require.NoError(t, err)
				}
				switch tc.name {
				case "oauth":
					account.Type = AccountTypeOAuth
					account.Credentials = map[string]any{"access_token": "fixture-only", "chatgpt_account_id": "fixture-account"}
				case "compact":
					c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses/compact", nil)
				}

				_, err = svc.Forward(context.Background(), c, account, body)

				require.Error(t, err)
				require.Equal(t, tc.attempts, len(upstream.requests))
			})
		}
	}
}

func stateRecoveryStreamSuccess() *http.Response {
	resp := stateRecoveryResponse(http.StatusOK, "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_recovered\",\"model\":\"gpt-5\",\"status\":\"in_progress\"}}\n\nevent: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_recovered\",\"model\":\"gpt-5\",\"status\":\"completed\",\"output\":[],\"usage\":{\"input_tokens\":7,\"output_tokens\":3}}}\n\n")
	resp.Header.Set("Content-Type", "text/event-stream")
	return resp
}

func TestOpenAIGatewayService_StateRecoveryThirdRetry(t *testing.T) {
	for _, passthrough := range []bool{false, true} {
		for _, stream := range []bool{false, true} {
			for name, errorBody := range map[string]string{"resource": crossResourceStateError, "resourceMasked": maskedResourceStateError, "resourceAlias": strings.ReplaceAll(crossResourceStateError, "Azure", "Microsoft"), "encrypted": encryptedReplayStateError} {
				t.Run(fmt.Sprintf("%s/passthrough=%v/stream=%v", name, passthrough, stream), func(t *testing.T) {
					success := stateRecoverySuccess()
					if stream {
						success = stateRecoveryStreamSuccess()
					}
					responses := []*http.Response{}
					failedBodies := []*passthroughCloseTrackingReadCloser{}
					for range 3 {
						failed := stateRecoveryResponse(http.StatusBadRequest, errorBody)
						tracked := &passthroughCloseTrackingReadCloser{Reader: strings.NewReader(errorBody)}
						failed.Body = tracked
						failedBodies = append(failedBodies, tracked)
						responses = append(responses, failed)
					}
					responses = append(responses, success)
					svc, c, account, upstream, recorder := newStateRecoveryForward(t, passthrough, responses...)
					body, err := sjson.SetBytes([]byte(stateRecoveryInput), "stream", stream)
					require.NoError(t, err)
					result, err := svc.Forward(context.Background(), c, account, body)
					require.NoError(t, err)
					require.NotNil(t, result)
					require.Len(t, upstream.requests, 4, "initial request plus three retries")
					require.Equal(t, 7, result.Usage.InputTokens)
					require.Equal(t, 3, result.Usage.OutputTokens)
					for _, failed := range failedBodies {
						require.True(t, failed.closed)
					}
					for i, req := range upstream.requests {
						require.Equal(t, "https://example.com/v1/responses", req.URL.String())
						require.Equal(t, "Bearer fixture-only", req.Header.Get("Authorization"))
						require.Equal(t, int64(len(upstream.bodies[i])), req.ContentLength)
					}
					for _, retry := range upstream.bodies[1:] {
						require.False(t, gjson.GetBytes(retry, "input.1.id").Exists())
						require.False(t, gjson.GetBytes(retry, "input.0.encrypted_content").Exists())
						require.Equal(t, "call_shared", gjson.GetBytes(retry, "input.2.call_id").String())
						require.Equal(t, "keep tool result", gjson.GetBytes(retry, "input.3.output").String())
					}
					require.Contains(t, recorder.Body.String(), "resp_recovered")
					require.NotContains(t, recorder.Body.String(), "could not be verified")
					require.NotContains(t, recorder.Body.String(), "different Azure")
					require.NotContains(t, recorder.Body.String(), "different ***")
				})
			}
		}
	}
}

func TestOpenAIGatewayService_StateRecoveryExhaustion(t *testing.T) {
	for _, passthrough := range []bool{false, true} {
		t.Run(fmt.Sprint(passthrough), func(t *testing.T) {
			responses := []*http.Response{}
			for attempt := 1; attempt <= 4; attempt++ {
				body, err := sjson.Set(crossResourceStateError, "error.message", fmt.Sprintf("The requested item was created under a different Azure OpenAI resource. attempt-%d", attempt))
				require.NoError(t, err)
				responses = append(responses, stateRecoveryResponse(http.StatusBadRequest, body))
			}
			responses = append(responses, stateRecoverySuccess()) // Must never be consumed.
			svc, c, account, upstream, recorder := newStateRecoveryForward(t, passthrough, responses...)
			_, err := svc.Forward(context.Background(), c, account, []byte(stateRecoveryInput))
			require.Error(t, err)
			require.Len(t, upstream.requests, 4)
			require.Equal(t, http.StatusBadRequest, recorder.Code)
			require.Len(t, upstream.responses, 1, "the fifth success response must remain unused")
			if passthrough {
				// Preserve the gateway's existing error-disclosure boundary.
				require.JSONEq(t, `{"error":{"message":"Upstream request failed","type":"upstream_error"}}`, recorder.Body.String())
			} else {
				require.Contains(t, recorder.Body.String(), "attempt-4")
			}
			require.NotContains(t, recorder.Body.String(), "attempt-1")
			require.NotContains(t, recorder.Body.String(), "resp_recovered")
		})
	}
}

func TestOpenAIGatewayService_StateRecoveryPreservesOpaqueHistory(t *testing.T) {
	for _, passthrough := range []bool{false, true} {
		for name, patch := range map[string]struct {
			path  string
			value any
		}{
			"previous_response":   {"previous_response_id", "resp_previous"},
			"conversation_id":     {"conversation", "conv_previous"},
			"conversation_object": {"conversation", map[string]any{"id": "conv_previous"}},
			"item_reference":      {"input.5", map[string]any{"type": "item_reference", "id": "msg_stored"}},
			"compaction":          {"input.5", map[string]any{"type": "compaction", "id": "cmp_stored", "encrypted_content": "only-history"}},
		} {
			t.Run(fmt.Sprintf("%s/%v", name, passthrough), func(t *testing.T) {
				svc, c, account, upstream, _ := newStateRecoveryForward(t, passthrough,
					stateRecoveryResponse(http.StatusBadRequest, crossResourceStateError),
					stateRecoveryResponse(http.StatusBadRequest, crossResourceStateError),
					stateRecoveryResponse(http.StatusBadRequest, crossResourceStateError), stateRecoverySuccess())
				body, err := sjson.SetBytes([]byte(stateRecoveryInput), patch.path, patch.value)
				require.NoError(t, err)
				_, err = svc.Forward(context.Background(), c, account, body)
				require.NoError(t, err)
				require.Len(t, upstream.bodies, 4)
				for _, retry := range upstream.bodies[1:] {
					require.Equal(t, upstream.bodies[0], retry, "opaque history must not be silently removed")
				}
			})
		}
	}
}

func TestOpenAIGatewayService_StateRecoveryDoesNotAffectOtherRequests(t *testing.T) {
	for _, passthrough := range []bool{false, true} {
		for _, tc := range []struct {
			name   string
			status int
			body   string
		}{
			{"ordinary400", 400, `{"error":{"message":"Invalid parameter"}}`},
			{"itemNotFound", 400, `{"error":{"message":"Item not found"}}`},
			{"resourceNearMiss", 400, `{"error":{"message":"The requested item was created under a different project. Check your OpenAI resource configuration."}}`},
			{"maskedUnauthorized", 401, maskedResourceStateError},
			{"maskedRateLimit", 429, maskedResourceStateError},
			{"nearMiss", 400, `{"error":{"message":"The encrypted content field must be a string"}}`},
			{"unauthorized", 401, encryptedReplayStateError},
			{"rateLimit", 429, encryptedReplayStateError},
			{"upstreamFailure", 502, encryptedReplayStateError},
		} {
			t.Run(fmt.Sprintf("%s/%v", tc.name, passthrough), func(t *testing.T) {
				svc, c, account, upstream, _ := newStateRecoveryForward(t, passthrough,
					stateRecoveryResponse(tc.status, tc.body), stateRecoverySuccess())
				_, err := svc.Forward(context.Background(), c, account, []byte(stateRecoveryInput))
				require.Error(t, err)
				require.Len(t, upstream.requests, 1)
			})
		}
		t.Run(fmt.Sprintf("normal/%v", passthrough), func(t *testing.T) {
			svc, c, account, upstream, _ := newStateRecoveryForward(t, passthrough, stateRecoverySuccess())
			_, err := svc.Forward(context.Background(), c, account, []byte(stateRecoveryInput))
			require.NoError(t, err)
			require.Len(t, upstream.bodies, 1)
			require.Equal(t, "msg_history", gjson.GetBytes(upstream.bodies[0], "input.1.id").String())
			require.Equal(t, "fixture-cipher", gjson.GetBytes(upstream.bodies[0], "input.0.encrypted_content").String())
		})
	}
}

type stateRecoveryCancelBody struct {
	io.Reader
	cancel context.CancelFunc
}

func (b *stateRecoveryCancelBody) Close() error {
	b.cancel()
	return nil
}

func TestOpenAIGatewayService_StateRecoveryCancellation(t *testing.T) {
	for _, passthrough := range []bool{false, true} {
		t.Run(fmt.Sprint(passthrough), func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			failed := stateRecoveryResponse(http.StatusBadRequest, crossResourceStateError)
			failed.Body = &stateRecoveryCancelBody{Reader: strings.NewReader(crossResourceStateError), cancel: cancel}
			svc, c, account, upstream, _ := newStateRecoveryForward(t, passthrough, failed, stateRecoverySuccess())
			_, err := svc.Forward(ctx, c, account, []byte(stateRecoveryInput))
			require.ErrorIs(t, err, context.Canceled)
			require.Len(t, upstream.requests, 1)
		})
	}
}

func TestOpenAIGatewayService_StateRecoveryNoProviderLatch(t *testing.T) {
	for _, passthrough := range []bool{false, true} {
		t.Run(fmt.Sprint(passthrough), func(t *testing.T) {
			svc, c, account, upstream, _ := newStateRecoveryForward(t, passthrough,
				stateRecoveryResponse(400, encryptedReplayStateError), stateRecoverySuccess(), stateRecoverySuccess())
			_, err := svc.Forward(context.Background(), c, account, []byte(stateRecoveryInput))
			require.NoError(t, err)
			next, _ := gin.CreateTestContext(httptest.NewRecorder())
			next.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
			SetOpenAIClientTransport(next, OpenAIClientTransportHTTP)
			_, err = svc.Forward(context.Background(), next, account, []byte(stateRecoveryInput))
			require.NoError(t, err)
			require.Len(t, upstream.bodies, 3)
			require.False(t, gjson.GetBytes(upstream.bodies[1], "input.0.encrypted_content").Exists())
			require.Equal(t, "fixture-cipher", gjson.GetBytes(upstream.bodies[2], "input.0.encrypted_content").String())
		})
	}
}

func TestOpenAIGatewayService_StateRecoveryErrorShapes(t *testing.T) {
	for _, passthrough := range []bool{false, true} {
		for name, errorBody := range map[string]string{
			"structured":      `{"error":{"code":"invalid_encrypted_content","message":"invalid encrypted reasoning"}}`,
			"signature":       `{"error":{"code":"thinking_signature_invalid","message":"The encrypted content could not be verified. Reason: Encrypted content could not be decrypted or parsed."}}`,
			"wrapped":         `{"error":{"code":null,"message":"{\"error\":{\"message\":\"The encrypted content could not be verified.\",\"code\":null}}"}}`,
			"caseInsensitive": `{"error":{"message":"THE ENCRYPTED CONTENT could not be VERIFIED."}}`,
		} {
			t.Run(fmt.Sprintf("%s/%v", name, passthrough), func(t *testing.T) {
				svc, c, account, upstream, _ := newStateRecoveryForward(t, passthrough,
					stateRecoveryResponse(400, errorBody), stateRecoveryResponse(400, errorBody),
					stateRecoveryResponse(400, errorBody), stateRecoverySuccess())
				_, err := svc.Forward(context.Background(), c, account, []byte(stateRecoveryInput))
				require.NoError(t, err)
				require.Len(t, upstream.requests, 4)
			})
		}
	}
}

func TestOpenAIGatewayService_StateRecoveryExcludedPaths(t *testing.T) {
	for _, passthrough := range []bool{false, true} {
		for _, mode := range []string{"oauth", "compact"} {
			t.Run(fmt.Sprintf("%s/%v", mode, passthrough), func(t *testing.T) {
				svc, c, account, upstream, _ := newStateRecoveryForward(t, passthrough,
					stateRecoveryResponse(400, crossResourceStateError), stateRecoverySuccess())
				if mode == "oauth" {
					account.Type = AccountTypeOAuth
					account.Credentials = map[string]any{"access_token": "fixture-only", "chatgpt_account_id": "fixture-account"}
				} else {
					c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses/compact", nil)
				}
				_, err := svc.Forward(context.Background(), c, account, []byte(stateRecoveryInput))
				require.Error(t, err)
				require.Len(t, upstream.requests, 1)
			})
		}
	}
}

func TestOpenAIGatewayService_StateRecoveryBudgetSurvivesOtherRetries(t *testing.T) {
	for _, passthrough := range []bool{false, true} {
		t.Run(fmt.Sprint(passthrough), func(t *testing.T) {
			svc, c, account, upstream, _ := newStateRecoveryForward(t, passthrough,
				stateRecoveryResponse(400, crossResourceStateError),
				stateRecoveryResponse(400, `{"error":{"code":"unknown_parameter","param":"truncation","message":"Unknown parameter: truncation"}}`),
				stateRecoveryResponse(400, encryptedReplayStateError),
				stateRecoveryResponse(400, `{"error":{"code":"invalid_encrypted_content","message":"The encrypted content could not be verified."}}`),
				stateRecoveryResponse(400, crossResourceStateError), stateRecoverySuccess())
			body, err := sjson.SetBytes([]byte(stateRecoveryInput), "truncation", "auto")
			require.NoError(t, err)
			_, err = svc.Forward(context.Background(), c, account, body)
			require.Error(t, err)
			require.Len(t, upstream.bodies, 5, "one rejected-field retry must not reset the three state retries")
			for _, retry := range upstream.bodies[2:] {
				require.False(t, gjson.GetBytes(retry, "truncation").Exists())
				require.False(t, gjson.GetBytes(retry, "input.0.encrypted_content").Exists())
			}
		})
	}
}

const stateRecoveryEncryptedMessage = "The encrypted content gAAA_fixture could not be verified. Reason: Encrypted content could not be decrypted or parsed. [trace_id=fixture code=30000]"
const stateRecoveryMissingPairMessage = "Item 'msg_history' of type 'message' was provided without its required 'reasoning' item: 'rs_missing'."

func stateRecoverySSEBody(body string) *http.Response {
	resp := stateRecoveryResponse(http.StatusOK, body)
	resp.Header.Set("Content-Type", "text/event-stream")
	return resp
}

func stateRecoverySSEFailed(message string) string {
	return fmt.Sprintf("event: response.failed\ndata: {\"type\":\"response.failed\",\"response\":{\"id\":\"resp_fail_fixture\",\"status\":\"failed\",\"created_at\":1700000000,\"error\":{\"type\":\"invalid_request_error\",\"code\":\"30000\",\"message\":%q}}}\n\n", message)
}

func stateRecoveryStreamingInput(t *testing.T) []byte {
	t.Helper()
	body, err := sjson.SetBytes([]byte(stateRecoveryInput), "stream", true)
	require.NoError(t, err)
	return body
}

func requireStateRecoveryInlineReplay(t *testing.T, retry []byte) {
	t.Helper()
	for _, path := range []string{"input.0.id", "input.1.id", "input.2.id", "input.0.encrypted_content"} {
		require.False(t, gjson.GetBytes(retry, path).Exists(), path)
	}
	require.Equal(t, "keep reasoning summary", gjson.GetBytes(retry, "input.0.summary.0.text").String())
	require.Equal(t, "keep answer", gjson.GetBytes(retry, "input.1.content.0.text").String())
	require.Equal(t, "9007199254740993", gjson.GetBytes(retry, "input.1.content.0.nonce").Raw)
	require.Equal(t, "call_shared", gjson.GetBytes(retry, "input.2.call_id").String())
	require.Equal(t, `{"n":9007199254740993}`, gjson.GetBytes(retry, "input.2.arguments").String())
	require.Equal(t, "call_shared", gjson.GetBytes(retry, "input.3.call_id").String())
	require.Equal(t, "keep tool result", gjson.GetBytes(retry, "input.3.output").String())
	require.JSONEq(t, gjson.Get(stateRecoveryInput, "tools").Raw, gjson.GetBytes(retry, "tools").Raw)
}

func TestOpenAIGatewayService_StateRecoverySSEPreOutput(t *testing.T) {
	for _, passthrough := range []bool{false, true} {
		for _, tc := range []struct {
			name, sse string
		}{
			{"responseFailed", stateRecoverySSEFailed(stateRecoveryEncryptedMessage)},
			{"bareError", fmt.Sprintf("event: error\ndata: {\"type\":\"error\",\"code\":\"30000\",\"message\":%q}\n\n", "[hub-] "+stateRecoveryEncryptedMessage)},
			{"metadataThenFailed", "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_fail_metadata\",\"model\":\"gpt-5.4-mini\"}}\n\nevent: response.in_progress\ndata: {\"type\":\"response.in_progress\",\"response\":{\"id\":\"resp_fail_metadata\",\"model\":\"gpt-5.4-mini\"}}\n\n" + stateRecoverySSEFailed(stateRecoveryEncryptedMessage)},
			{"decryptOnly", stateRecoverySSEFailed("Encrypted content could not be decrypted or parsed.")},
			{"crossResource", stateRecoverySSEFailed(gjson.Get(crossResourceStateError, "error.message").String())},
		} {
			t.Run(fmt.Sprintf("%s/passthrough=%v", tc.name, passthrough), func(t *testing.T) {
				failed := stateRecoverySSEBody(tc.sse)
				tracked := &passthroughCloseTrackingReadCloser{Reader: failed.Body}
				failed.Body = tracked
				svc, c, account, upstream, recorder := newStateRecoveryForward(t, passthrough, failed, stateRecoveryStreamSuccess())
				result, err := svc.Forward(context.Background(), c, account, stateRecoveryStreamingInput(t))

				require.Len(t, upstream.requests, 2)
				require.True(t, tracked.closed)
				require.NoError(t, err)
				requireStateRecoveryInlineReplay(t, upstream.bodies[1])
				require.Equal(t, http.StatusOK, recorder.Code)
				out := recorder.Body.String()
				require.Contains(t, out, "resp_recovered")
				require.Equal(t, 1, strings.Count(out, "event: response.created"))
				for _, leaked := range []string{"resp_fail_", "response.in_progress", "response.failed", "code=30000", "[hub-]", "could not be verified", "could not be decrypted", "different Azure"} {
					require.NotContains(t, out, leaked)
				}
				require.Equal(t, "gpt-5", result.UpstreamResponseModel)
				require.False(t, result.UpstreamResponseModelConflict, "失败尝试的元数据不能参与成功响应的计费模型选择")
				require.Equal(t, 7, result.Usage.InputTokens)
				require.Equal(t, 3, result.Usage.OutputTokens)
			})
		}
	}
}

func TestOpenAIGatewayService_StateRecoverySSEMissingReasoningPair(t *testing.T) {
	for _, passthrough := range []bool{false, true} {
		for _, tc := range []struct {
			name     string
			failures int
		}{
			{"recoverOnce", 1},
			{"secondPairStops", 2},
		} {
			t.Run(fmt.Sprintf("%s/passthrough=%v", tc.name, passthrough), func(t *testing.T) {
				responses := make([]*http.Response, 0, tc.failures+1)
				for range tc.failures {
					responses = append(responses, stateRecoverySSEBody(stateRecoverySSEFailed(stateRecoveryMissingPairMessage)))
				}
				responses = append(responses, stateRecoveryStreamSuccess())
				svc, c, account, upstream, recorder := newStateRecoveryForward(t, passthrough, responses...)
				body, err := sjson.SetBytes(stateRecoveryStreamingInput(t), "store", false)
				require.NoError(t, err)
				_, err = svc.Forward(context.Background(), c, account, body)

				require.Len(t, upstream.requests, 2)
				for _, path := range []string{"input.0.id", "input.1.id", "input.2.id"} {
					require.False(t, gjson.GetBytes(upstream.bodies[1], path).Exists(), path)
				}
				require.Equal(t, "fixture-cipher", gjson.GetBytes(upstream.bodies[1], "input.0.encrypted_content").String())
				if tc.failures == 1 {
					require.NoError(t, err)
					require.Contains(t, recorder.Body.String(), "resp_recovered")
					require.NotContains(t, recorder.Body.String(), stateRecoveryMissingPairMessage)
				} else {
					require.Error(t, err)
					require.Len(t, upstream.responses, 1)
					require.Contains(t, recorder.Body.String(), "event: response.failed")
					require.Contains(t, recorder.Body.String(), stateRecoveryMissingPairMessage)
					require.NotContains(t, recorder.Body.String(), "resp_recovered")
				}
			})
		}
	}
}

func TestOpenAIGatewayService_StateRecoverySSEExhaustionAndBoundaries(t *testing.T) {
	for _, passthrough := range []bool{false, true} {
		t.Run(fmt.Sprintf("passthrough=%v", passthrough), func(t *testing.T) {
			t.Run("exhaustion", func(t *testing.T) {
				responses := make([]*http.Response, 0, 5)
				for attempt := 1; attempt <= 4; attempt++ {
					message := fmt.Sprintf("%s attempt-%d", stateRecoveryEncryptedMessage, attempt)
					responses = append(responses, stateRecoverySSEBody(stateRecoverySSEFailed(message)))
				}
				responses = append(responses, stateRecoveryStreamSuccess())
				svc, c, account, upstream, recorder := newStateRecoveryForward(t, passthrough, responses...)
				_, err := svc.Forward(context.Background(), c, account, stateRecoveryStreamingInput(t))

				require.Error(t, err)
				require.Len(t, upstream.requests, 4)
				require.Len(t, upstream.responses, 1)
				out := recorder.Body.String()
				require.Contains(t, out, "event: response.failed")
				require.Contains(t, out, "attempt-4")
				require.NotContains(t, out, "attempt-1")
				require.NotContains(t, out, "resp_recovered")
			})
			t.Run("nonTargetSSE", func(t *testing.T) {
				failed := stateRecoverySSEFailed("Invalid parameter: temperature")
				svc, c, account, upstream, recorder := newStateRecoveryForward(t, passthrough, stateRecoverySSEBody(failed), stateRecoveryStreamSuccess())
				_, err := svc.Forward(context.Background(), c, account, stateRecoveryStreamingInput(t))

				require.Error(t, err)
				require.Len(t, upstream.requests, 1)
				require.Equal(t, failed, recorder.Body.String())
			})
			t.Run("postOutputNoRetry", func(t *testing.T) {
				delta := "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"partial\"}\n\n"
				failed := stateRecoverySSEBody(delta + stateRecoverySSEFailed(stateRecoveryEncryptedMessage))
				svc, c, account, upstream, recorder := newStateRecoveryForward(t, passthrough, failed, stateRecoveryStreamSuccess())
				_, err := svc.Forward(context.Background(), c, account, stateRecoveryStreamingInput(t))

				require.Error(t, err)
				require.Len(t, upstream.requests, 1)
				require.Contains(t, recorder.Body.String(), `"delta":"partial"`)
				require.Contains(t, recorder.Body.String(), stateRecoveryEncryptedMessage)
				require.NotContains(t, recorder.Body.String(), "resp_recovered")
			})
			t.Run("cancellation", func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				failed := stateRecoverySSEBody(stateRecoverySSEFailed(stateRecoveryEncryptedMessage))
				failed.Body = &stateRecoveryCancelBody{Reader: failed.Body, cancel: cancel}
				svc, c, account, upstream, recorder := newStateRecoveryForward(t, passthrough, failed, stateRecoveryStreamSuccess())
				_, err := svc.Forward(ctx, c, account, stateRecoveryStreamingInput(t))

				require.ErrorIs(t, err, context.Canceled)
				require.Len(t, upstream.requests, 1)
				require.Empty(t, recorder.Body.String())
			})
		})
	}
}

func TestOpenAIGatewayService_StateRecoverySSEToJSONAndNonStreamFailed(t *testing.T) {
	for _, passthrough := range []bool{false, true} {
		for _, tc := range []struct {
			name   string
			failed *http.Response
		}{
			{"sseToJSON", stateRecoverySSEBody(stateRecoverySSEFailed(stateRecoveryEncryptedMessage))},
			{"failedJSON", stateRecoveryResponse(http.StatusOK, `{"id":"resp_json_fail","object":"response","status":"failed","output":[],"error":{"code":"30000","message":"The encrypted content gAAA could not be verified. Reason: Encrypted content could not be decrypted or parsed."}}`)},
		} {
			t.Run(fmt.Sprintf("%s/passthrough=%v", tc.name, passthrough), func(t *testing.T) {
				svc, c, account, upstream, recorder := newStateRecoveryForward(t, passthrough, tc.failed, stateRecoverySuccess())
				result, err := svc.Forward(context.Background(), c, account, []byte(stateRecoveryInput))

				require.Len(t, upstream.requests, 2)
				require.NoError(t, err)
				requireStateRecoveryInlineReplay(t, upstream.bodies[1])
				require.Equal(t, http.StatusOK, recorder.Code)
				require.Contains(t, recorder.Header().Get("Content-Type"), "application/json")
				require.Equal(t, "resp_recovered", gjson.Get(recorder.Body.String(), "id").String())
				require.NotContains(t, recorder.Body.String(), "could not be verified")
				require.Equal(t, 7, result.Usage.InputTokens)
				require.Equal(t, 3, result.Usage.OutputTokens)
			})
		}
	}
}

func TestOpenAIGatewayService_StateRecoverySSELineageExplicitSession(t *testing.T) {
	testStateRecoveryLineageExplicitSession(t, stateRecoverySSEBody(stateRecoverySSEFailed(stateRecoveryEncryptedMessage)))
}

func TestOpenAIGatewayService_StateRecoveryHTTP400LineageExplicitSession(t *testing.T) {
	testStateRecoveryLineageExplicitSession(t, stateRecoveryResponse(http.StatusBadRequest, encryptedReplayStateError))
}

func testStateRecoveryLineageExplicitSession(t *testing.T, failed *http.Response) {
	t.Helper()
	svc, c, account, upstream, recorder := newStateRecoveryForward(t, false, failed, stateRecoveryStreamSuccess(), stateRecoveryStreamSuccess())
	body, err := sjson.SetBytes(stateRecoveryStreamingInput(t), "prompt_cache_key", "kettu-workflow-session-1")
	require.NoError(t, err)
	_, err = svc.Forward(context.Background(), c, account, body)

	require.Len(t, upstream.requests, 2)
	require.NoError(t, err)
	require.Contains(t, recorder.Body.String(), "resp_recovered")
	require.Equal(t, "fixture-cipher", gjson.GetBytes(upstream.bodies[0], "input.0.encrypted_content").String())
	requireStateRecoveryInlineReplay(t, upstream.bodies[1])

	nextRecorder := httptest.NewRecorder()
	next, _ := gin.CreateTestContext(nextRecorder)
	next.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	SetOpenAIClientTransport(next, OpenAIClientTransportHTTP)
	nextBody := []byte(`{"model":"gpt-5","stream":true,"store":true,"prompt_cache_key":"kettu-workflow-session-1","input":[{"type":"reasoning","id":"rs_history","encrypted_content":"fixture-cipher","summary":[{"type":"summary_text","text":"old summary"}]},{"type":"reasoning","id":"rs_fresh","encrypted_content":"fresh-valid-cipher","summary":[{"type":"summary_text","text":"fresh summary"}]},{"role":"user","content":"new question"}]}`)
	_, err = svc.Forward(context.Background(), next, account, nextBody)

	require.NoError(t, err)
	require.Len(t, upstream.requests, 3)
	require.Contains(t, nextRecorder.Body.String(), "resp_recovered")
	require.False(t, gjson.GetBytes(upstream.bodies[2], "input.0.encrypted_content").Exists())
	require.Equal(t, "old summary", gjson.GetBytes(upstream.bodies[2], "input.0.summary.0.text").String())
	require.Equal(t, "fresh-valid-cipher", gjson.GetBytes(upstream.bodies[2], "input.1.encrypted_content").String())
}

func TestStripOpenAIResponsesInlineState_CustomToolCallAndEmptyReasoning(t *testing.T) {
	body := []byte(`{"model":"gpt-5","input":[{"type":"reasoning","id":"rs_only","encrypted_content":"cipher"},{"type":"custom_tool_call","id":"ctc_1","call_id":"call_c","name":"shell","input":"echo hi"}]}`)
	rewritten, changed, err := stripOpenAIResponsesInlineState(body)
	require.NoError(t, err)
	require.True(t, changed)
	require.Equal(t, int64(1), gjson.GetBytes(rewritten, "input.#").Int(), "剥离后仅剩 type 的 reasoning 项应移除")
	require.Equal(t, "custom_tool_call", gjson.GetBytes(rewritten, "input.0.type").String())
	require.False(t, gjson.GetBytes(rewritten, "input.0.id").Exists())
	require.Equal(t, "call_c", gjson.GetBytes(rewritten, "input.0.call_id").String())
	require.Equal(t, "echo hi", gjson.GetBytes(rewritten, "input.0.input").String())
}

const unclassifiedInvalidRequestError = `{"error":{"code":"invalid_request_unclassified","message":"Invalid request. Please check your input parameters. [trace_id=fixture code=30000]","type":"invalid_request_error"}}`

func TestOpenAIGatewayService_StateRecoveryUnclassifiedInvalidRequestEncryptedContent(t *testing.T) {
	svc, c, account, upstream, recorder := newStateRecoveryForward(t, false,
		stateRecoveryResponse(http.StatusBadRequest, unclassifiedInvalidRequestError),
		stateRecoverySuccess(), stateRecoverySuccess())
	body, err := sjson.SetBytes([]byte(stateRecoveryInput), "prompt_cache_key", "unclassified-invalid-request-session")
	require.NoError(t, err)

	result, err := svc.Forward(context.Background(), c, account, body)

	require.NoError(t, err)
	require.NotNil(t, result)
	require.Len(t, upstream.bodies, 2)
	require.Equal(t, "fixture-cipher", gjson.GetBytes(upstream.bodies[0], "input.0.encrypted_content").String())
	require.False(t, gjson.GetBytes(upstream.bodies[1], "input.0.encrypted_content").Exists())
	require.Equal(t, "keep reasoning summary", gjson.GetBytes(upstream.bodies[1], "input.0.summary.0.text").String())
	require.Equal(t, "keep answer", gjson.GetBytes(upstream.bodies[1], "input.1.content.0.text").String())
	require.Equal(t, http.StatusOK, recorder.Code)

	next, _ := gin.CreateTestContext(httptest.NewRecorder())
	next.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	SetOpenAIClientTransport(next, OpenAIClientTransportHTTP)
	_, err = svc.Forward(context.Background(), next, account, body)
	require.NoError(t, err)
	require.Len(t, upstream.bodies, 3, "next turn should strip the rejected ciphertext before its first upstream request")
	require.False(t, gjson.GetBytes(upstream.bodies[2], "input.0.encrypted_content").Exists())
}

func TestOpenAIGatewayService_StateRecoveryUnclassifiedInvalidRequestBoundaries(t *testing.T) {
	const noEncryptedInput = `{"model":"gpt-5","stream":false,"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hello"}]}]}`
	for _, tc := range []struct {
		name        string
		errorBodies []string
		body        string
		wantBodies  int
	}{
		{"without encrypted content", []string{unclassifiedInvalidRequestError}, noEncryptedInput, 1},
		{"other error code", []string{`{"error":{"code":"invalid_request_error","message":"Invalid request. Please check your input parameters. [trace_id=fixture code=30000]","type":"invalid_request_error"}}`}, stateRecoveryInput, 1},
		{"specific message", []string{`{"error":{"code":"invalid_request_unclassified","message":"Invalid request. Unsupported parameter: foo","type":"invalid_request_error"}}`}, stateRecoveryInput, 1},
		{"retry once only", []string{unclassifiedInvalidRequestError, unclassifiedInvalidRequestError}, stateRecoveryInput, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			responses := make([]*http.Response, 0, len(tc.errorBodies))
			for _, errorBody := range tc.errorBodies {
				responses = append(responses, stateRecoveryResponse(http.StatusBadRequest, errorBody))
			}
			svc, c, account, upstream, _ := newStateRecoveryForward(t, false, responses...)
			_, _ = svc.Forward(context.Background(), c, account, []byte(tc.body))
			require.Len(t, upstream.bodies, tc.wantBodies)
		})
	}
}
