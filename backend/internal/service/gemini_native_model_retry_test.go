//go:build unit

package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func geminiAgentRouterTestAccount() *Account {
	account := geminiSameAccountRetryTestAccount()
	account.Credentials["base_url"] = "https://agentrouter.org"
	return account
}

type geminiModelRetryHTTPStub struct {
	*geminiSequenceUpstreamStub
	beforeDo func(*http.Request, int64)
	body     func(io.ReadCloser) io.ReadCloser
}

func (s *geminiModelRetryHTTPStub) Do(req *http.Request, proxy string, accountID int64, concurrency int) (*http.Response, error) {
	if s.beforeDo != nil {
		s.beforeDo(req, accountID)
	}
	resp, err := s.geminiSequenceUpstreamStub.Do(req, proxy, accountID, concurrency)
	if err == nil {
		resp.Header.Set("x-request-id", fmt.Sprintf("model-attempt-%d", s.calls))
		if strings.HasSuffix(req.URL.Path, ":streamGenerateContent") {
			resp.Header.Set("Content-Type", "text/event-stream")
		}
		if s.body != nil {
			resp.Body = s.body(resp.Body)
		}
	}
	return resp, err
}

type geminiModelRetryBody struct {
	io.ReadCloser
	onRead    func()
	onClose   func()
	readOnce  sync.Once
	closeOnce sync.Once
	closeErr  error
}

func (b *geminiModelRetryBody) Read(p []byte) (int, error) {
	b.readOnce.Do(func() {
		if b.onRead != nil {
			b.onRead()
		}
	})
	return b.ReadCloser.Read(p)
}

func (b *geminiModelRetryBody) Close() error {
	b.closeOnce.Do(func() {
		if b.onClose != nil {
			b.onClose()
		}
		b.closeErr = b.ReadCloser.Close()
	})
	return b.closeErr
}

func TestGeminiForwardNative_AgentRouterBuffersStreamUntilModelIsKnown(t *testing.T) {
	gin.SetMode(gin.TestMode)
	wrong := ": discarded keepalive\n\n" +
		`data: {"candidates":[{"content":{"parts":[{"text":"discarded answer"}]}}]}` + "\n\n" +
		`data: {"modelVersion":"3.1-flash-lite-05-2026"}` + "\n\n"
	correct := ": accepted keepalive\n\n" +
		`data: {"candidates":[{"content":{"parts":[{"text":"accepted answer"}]}}]}` + "\n\n" +
		`data: {"modelVersion":"gemini-4-neon"}` + "\n\n"
	svc, upstream, _ := newGeminiSingleCheckService(
		geminiSequenceUpstreamResponse{status: http.StatusOK, body: wrong},
		geminiSequenceUpstreamResponse{status: http.StatusOK, body: correct},
	)
	svc.cfg.Gateway.MaxSameAccountRetriesGemini = 2
	c, rec := newGeminiNativeTestContext(t)

	result, err := svc.ForwardNative(context.Background(), c, geminiAgentRouterTestAccount(),
		"gemini-4-neon", "streamGenerateContent", true, geminiSignalTestRequest())

	require.NoError(t, err)
	require.Equal(t, 2, upstream.calls)
	require.Equal(t, correct, rec.Body.String())
	require.Equal(t, "gemini-4-neon", result.UpstreamResponseModel)
	require.False(t, strings.Contains(rec.Body.String(), "discarded"))
}

func TestGeminiForwardNative_AgentRouterRetriesMismatchedResponseBeforeWriting(t *testing.T) {
	gin.SetMode(gin.TestMode)
	wrong := `{"modelVersion":"3.1-flash-lite-05-2026","candidates":[{"content":{"parts":[{"text":"wrong answer"}]}}]}`
	correct := `{"modelVersion":"gemini-4-neon","candidates":[{"content":{"parts":[{"text":"correct answer"}]}}]}`
	svc, upstream, _ := newGeminiSingleCheckService(
		geminiSequenceUpstreamResponse{status: http.StatusOK, body: wrong},
		geminiSequenceUpstreamResponse{status: http.StatusOK, body: correct},
	)
	svc.cfg.Gateway.MaxSameAccountRetriesGemini = 2
	c, rec := newGeminiNativeTestContext(t)

	result, err := svc.ForwardNative(context.Background(), c, geminiAgentRouterTestAccount(),
		"gemini-4-neon", "generateContent", false, geminiSignalTestRequest())

	require.NoError(t, err)
	require.Equal(t, 2, upstream.calls)
	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, correct, rec.Body.String())
	require.Equal(t, "gemini-4-neon", result.UpstreamResponseModel)
}

var geminiModelRetryEntrypoints = []struct {
	name    string
	forward func(context.Context, *gin.Context, *GeminiMessagesCompatService, *Account, string, bool) (*ForwardResult, error)
}{
	{"native", func(ctx context.Context, c *gin.Context, svc *GeminiMessagesCompatService, account *Account, model string, stream bool) (*ForwardResult, error) {
		action := "generateContent"
		if stream {
			action = "streamGenerateContent"
		}
		return svc.ForwardNative(ctx, c, account, model, action, stream, geminiSignalTestRequest())
	}},
	{"messages", func(ctx context.Context, c *gin.Context, svc *GeminiMessagesCompatService, account *Account, model string, stream bool) (*ForwardResult, error) {
		body := []byte(fmt.Sprintf(`{"model":%q,"stream":%t,"max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`, model, stream))
		return svc.Forward(ctx, c, account, body)
	}},
	{"chat_completions", func(ctx context.Context, c *gin.Context, svc *GeminiMessagesCompatService, account *Account, model string, stream bool) (*ForwardResult, error) {
		body := []byte(fmt.Sprintf(`{"model":%q,"stream":%t,"messages":[{"role":"user","content":"hi"}]}`, model, stream))
		return svc.ForwardAsChatCompletions(ctx, c, account, body)
	}},
	{"responses", func(ctx context.Context, c *gin.Context, svc *GeminiMessagesCompatService, account *Account, model string, stream bool) (*ForwardResult, error) {
		body := []byte(fmt.Sprintf(`{"model":%q,"stream":%t,"input":"hi","store":false}`, model, stream))
		return svc.ForwardAsResponses(ctx, c, account, body)
	}},
}

func TestGeminiAgentRouterModelRetry_AllEntrypoints(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, entry := range geminiModelRetryEntrypoints {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%t", entry.name, stream), func(t *testing.T) {
				wrong := `{"modelVersion":"3.1-flash-lite-05-2026","candidates":[{"content":{"parts":[{"text":"discarded answer"}]}}]}`
				correct := `{"modelVersion":"gemini-4-neon","candidates":[{"content":{"parts":[{"text":"accepted answer"}]},"finishReason":"STOP"}]}`
				if stream {
					wrong = ": discarded keepalive\n\n" + "data: " + wrong + "\n\n"
					correct = "data: " + correct + "\n\n"
				}
				svc, upstream, repo := newGeminiSingleCheckService(
					geminiSequenceUpstreamResponse{status: http.StatusOK, body: wrong},
					geminiSequenceUpstreamResponse{status: http.StatusOK, body: correct},
				)
				svc.cfg.Gateway.MaxSameAccountRetriesGemini = 2
				c, rec := newGeminiNativeTestContext(t)
				svc.httpUpstream = &geminiModelRetryHTTPStub{geminiSequenceUpstreamStub: upstream, beforeDo: func(req *http.Request, accountID int64) {
					require.Equal(t, int64(840), accountID)
					require.Equal(t, "agentrouter.org", req.URL.Hostname())
					require.False(t, c.Writer.Written(), "重试前不得提交响应头、注释或内容")
				}}

				result, err := entry.forward(context.Background(), c, svc, geminiAgentRouterTestAccount(), "gemini-4-neon", stream)

				require.NoError(t, err)
				require.Equal(t, 2, upstream.calls)
				require.Contains(t, rec.Body.String(), "accepted answer")
				require.NotContains(t, rec.Body.String(), "discarded")
				require.Equal(t, "gemini-4-neon", result.UpstreamResponseModel)
				require.Zero(t, repo.tempCalls)
				require.Zero(t, repo.setErrCalls)
				events := upstreamErrorEventsFromContext(t, c)
				require.Len(t, events, 1)
				require.Equal(t, "retry", events[0].Kind)
				require.Contains(t, events[0].Message, `requested "gemini-4-neon"`)
				require.Contains(t, events[0].Message, `received "3.1-flash-lite-05-2026"`)
				require.Contains(t, events[0].Message, "attempt=1")
				require.Equal(t, "model-attempt-1", events[0].UpstreamRequestID)
				require.Equal(t, int64(840), events[0].AccountID)
				require.Empty(t, events[0].UpstreamResponseBody)
			})
		}
	}
}

func TestGeminiAgentRouterModelRetry_ExhaustionSharesAttemptBudget(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, entry := range geminiModelRetryEntrypoints {
		for _, stream := range []bool{false, true} {
			for _, retries := range []int{0, 1, 10} {
				t.Run(fmt.Sprintf("%s/stream=%t/retries=%d", entry.name, stream, retries), func(t *testing.T) {
					wrong := `{"modelVersion":"3.1-flash-lite-05-2026","candidates":[{"content":{"parts":[{"text":"discarded answer"}]}}]}`
					if stream {
						wrong = ": discarded keepalive\n\n" + "data: " + wrong + "\n\n"
					}
					svc, upstream, repo := newGeminiSingleCheckService(geminiSequenceUpstreamResponse{status: http.StatusOK, body: wrong})
					svc.cfg.Gateway.MaxSameAccountRetriesGemini = retries
					c, rec := newGeminiNativeTestContext(t)

					result, err := entry.forward(context.Background(), c, svc, geminiAgentRouterTestAccount(), "gemini-4-neon", stream)

					require.Error(t, err)
					require.Nil(t, result)
					require.Equal(t, min(retries+1, 3), upstream.calls)
					require.Equal(t, http.StatusBadGateway, rec.Code)
					require.NotContains(t, rec.Body.String(), "discarded")
					require.True(t, gjson.ValidBytes(rec.Body.Bytes()))
					require.Contains(t, gjson.GetBytes(rec.Body.Bytes(), "error.message").String(), "model mismatch")
					var failoverErr *UpstreamFailoverError
					require.False(t, errors.As(err, &failoverErr), "校验耗尽不应再进入 handler 的换号或封号循环")
					require.Zero(t, repo.tempCalls)
					require.Zero(t, repo.setErrCalls)
					events := upstreamErrorEventsFromContext(t, c)
					require.Len(t, events, upstream.calls)
					require.Equal(t, "retry_exhausted", events[len(events)-1].Kind)
					if entry.name == "native" {
						require.Equal(t, int64(http.StatusBadGateway), gjson.GetBytes(rec.Body.Bytes(), "error.code").Int())
						require.NotEmpty(t, gjson.GetBytes(rec.Body.Bytes(), "error.status").String())
					} else {
						require.Equal(t, "upstream_error", gjson.GetBytes(rec.Body.Bytes(), "error.type").String())
					}
					if entry.name == "responses" {
						require.Equal(t, "upstream_error", gjson.GetBytes(rec.Body.Bytes(), "error.code").String())
						require.True(t, IsResponseCommitted(c))
					}
				})
			}
		}
	}
}

func TestGeminiAgentRouterModelRetry_PreservesMappingAliasesAndUnknownIdentity(t *testing.T) {
	gin.SetMode(gin.TestMode)
	tests := []struct {
		name     string
		sent     string
		actual   any
		mapped   string
		mismatch bool
	}{
		{name: "exact", sent: "gemini-4-neon", actual: "gemini-4-neon"},
		{name: "carbon runtime", sent: "gemini-4-carbon", actual: "google/gemini-4-carbon-ps"},
		{name: "neon runtime", sent: "gemini-4-neon", actual: "google/gemini-4-neon-es"},
		{name: "bare carbon runtime", sent: "gemini-4-carbon", actual: "gemini-4-carbon-ps"},
		{name: "bare neon runtime", sent: "gemini-4-neon", actual: "gemini-4-neon-es"},
		{name: "latest runtime mixed case", sent: "gemini-4-neon-latest", actual: "Google/Gemini-4-Neon-ES"},
		{name: "case and whitespace", sent: "gemini-4-neon", actual: " GEMINI-4-NEON "},
		{name: "latest alias", sent: "gemini-4-neon-latest", actual: "gemini-4-neon"},
		{name: "dated month", sent: "gemini-4-neon-latest", actual: "gemini-4-neon-05-2026"},
		{name: "dated preview", sent: "gemini-2.5-pro-preview", actual: "gemini-2.5-pro-preview-05-06"},
		{name: "dated ISO", sent: "gemini-4-neon", actual: "gemini-4-neon-2026-05-20"},
		{name: "mapping", sent: "gemini-4-neon", mapped: "gemini-3.1-flash-lite", actual: "gemini-3.1-flash-lite"},
		{name: "missing", sent: "gemini-4-neon"},
		{name: "empty", sent: "gemini-4-neon", actual: " "},
		{name: "non string", sent: "gemini-4-neon", actual: 42},
		{name: "carbon received neon", sent: "gemini-4-carbon", actual: "google/gemini-4-neon-es", mismatch: true},
		{name: "neon received carbon", sent: "gemini-4-neon", actual: "google/gemini-4-carbon-ps", mismatch: true},
		{name: "wrong carbon suffix", sent: "gemini-4-carbon", actual: "google/gemini-4-carbon-es", mismatch: true},
		{name: "wrong neon suffix", sent: "gemini-4-neon", actual: "gemini-4-neon-ps", mismatch: true},
		{name: "other provider", sent: "gemini-4-neon", actual: "other/gemini-4-neon-es", mismatch: true},
		{name: "extra runtime suffix", sent: "gemini-4-carbon", actual: "google/gemini-4-carbon-ps-extra", mismatch: true},
		{name: "different family", sent: "gemini-4-neon", actual: "3.1-flash-lite-05-2026", mismatch: true},
		{name: "different tier", sent: "gemini-2.5-flash", actual: "gemini-2.5-flash-lite", mismatch: true},
		{name: "different pinned date", sent: "gemini-4-neon-05-2026", actual: "gemini-4-neon-06-2026", mismatch: true},
		{name: "unrelated suffix", sent: "gemini-4-neon", actual: "gemini-4-neon-experimental", mismatch: true},
	}
	for _, tt := range tests {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%t", tt.name, stream), func(t *testing.T) {
				payload := map[string]any{"candidates": []any{map[string]any{"content": map[string]any{"parts": []any{map[string]any{"text": "accepted answer"}}}}}}
				if tt.actual != nil {
					payload["modelVersion"] = tt.actual
				}
				encoded, err := json.Marshal(payload)
				require.NoError(t, err)
				body := string(encoded)
				if stream {
					body = ": keepalive\n\n" + "data: " + body + "\n\n"
				}
				svc, upstream, _ := newGeminiSingleCheckService(geminiSequenceUpstreamResponse{status: http.StatusOK, body: body})
				c, rec := newGeminiNativeTestContext(t)
				account := geminiAgentRouterTestAccount()
				if tt.mapped != "" {
					account.Credentials["model_mapping"] = map[string]any{tt.sent: tt.mapped}
				}

				result, err := geminiModelRetryEntrypoints[0].forward(context.Background(), c, svc, account, tt.sent, stream)

				require.Equal(t, 1, upstream.calls)
				if tt.mismatch {
					require.Error(t, err)
					require.Equal(t, http.StatusBadGateway, rec.Code)
					require.NotContains(t, rec.Body.String(), "accepted answer")
					auditMismatch := upstreamModelMismatch(tt.sent, tt.actual.(string))
					require.NotNil(t, auditMismatch)
					require.True(t, *auditMismatch)
					return
				}
				require.NoError(t, err)
				require.Equal(t, body, rec.Body.String())
				actual, _ := tt.actual.(string)
				require.Equal(t, strings.TrimSpace(actual), result.UpstreamResponseModel)
				auditMismatch := upstreamModelMismatch(result.UpstreamModel, result.UpstreamResponseModel)
				if result.UpstreamResponseModel != "" {
					require.NotNil(t, auditMismatch)
					require.False(t, *auditMismatch, "已认可的 Gemini 别名不得在用量审计里误报不匹配")
				} else {
					require.Nil(t, auditMismatch)
				}
				if tt.mapped != "" {
					require.Equal(t, tt.mapped, result.UpstreamModel)
				}
			})
		}
	}
}

func TestGeminiAgentRouterModelRetry_MultilineMismatchBeforeOutput(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, entry := range geminiModelRetryEntrypoints {
		t.Run(entry.name, func(t *testing.T) {
			wrong := ": discarded keepalive\r\n\r\n" +
				"data: {\"modelVersion\":\r\ndata: \"3.1-flash-lite-05-2026\",\r\n" +
				`data: "candidates":[{"content":{"parts":[{"text":"discarded answer"}]}}]}` + "\r\n\r\n"
			correct := "data: " + `{"modelVersion":"gemini-4-neon","candidates":[{"content":{"parts":[{"text":"accepted answer"}]},"finishReason":"STOP"}]}` + "\n\n"
			svc, upstream, _ := newGeminiSingleCheckService(
				geminiSequenceUpstreamResponse{status: http.StatusOK, body: wrong},
				geminiSequenceUpstreamResponse{status: http.StatusOK, body: correct},
			)
			svc.cfg.Gateway.MaxSameAccountRetriesGemini = 2
			c, rec := newGeminiNativeTestContext(t)

			_, err := entry.forward(context.Background(), c, svc, geminiAgentRouterTestAccount(), "gemini-4-neon", true)

			require.NoError(t, err)
			require.Equal(t, 2, upstream.calls)
			require.Contains(t, rec.Body.String(), "accepted answer")
			require.NotContains(t, rec.Body.String(), "discarded")
			if entry.name == "native" {
				require.Equal(t, correct, rec.Body.String())
			}
		})
	}
}

func TestGeminiAgentRouterModelRetry_MultilineCRPreservesAcceptedWire(t *testing.T) {
	gin.SetMode(gin.TestMode)
	wrong := "data: {\"modelVersion\":\rdata: \"3.1-flash-lite-05-2026\"}\r\r"
	correct := "data: {\"modelVersion\":\rdata: \"gemini-4-neon\"}\r\r" +
		`data: {"candidates":[{"content":{"parts":[{"text":"accepted answer"}]}}]}` + "\r\r"
	svc, upstream, _ := newGeminiSingleCheckService(
		geminiSequenceUpstreamResponse{status: http.StatusOK, body: wrong},
		geminiSequenceUpstreamResponse{status: http.StatusOK, body: correct},
	)
	svc.cfg.Gateway.MaxSameAccountRetriesGemini = 2
	c, rec := newGeminiNativeTestContext(t)

	_, err := geminiModelRetryEntrypoints[0].forward(context.Background(), c, svc, geminiAgentRouterTestAccount(), "gemini-4-neon", true)

	require.NoError(t, err)
	require.Equal(t, 2, upstream.calls)
	require.Equal(t, correct, rec.Body.String())
}

func TestGeminiAgentRouterModelRetry_VerifiedRetryStreamOutlivesIdentityWindow(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, entry := range geminiModelRetryEntrypoints {
		t.Run(entry.name, func(t *testing.T) {
			wrong := `{"modelVersion":"3.1-flash-lite-05-2026"}`
			accepted := "data: " + `{"modelVersion":"gemini-4-neon","candidates":[{"content":{"parts":[{"text":"accepted answer"}]}}]}` + "\n\n"
			tail := "data: " + `{"candidates":[{"content":{"parts":[{"text":" delayed tail"}]},"finishReason":"STOP"}]}` + "\n\n"
			svc, upstream, _ := newGeminiSingleCheckService(geminiSequenceUpstreamResponse{status: http.StatusOK, body: wrong})
			svc.cfg.Gateway.StreamDataIntervalTimeout = 1
			svc.cfg.Gateway.MaxSameAccountRetriesGemini = 2
			var retryCtx context.Context
			svc.httpUpstream = &geminiModelRetryHTTPStub{
				geminiSequenceUpstreamStub: upstream,
				beforeDo: func(req *http.Request, _ int64) {
					if upstream.calls == 1 {
						retryCtx = req.Context()
					}
				},
				body: func(original io.ReadCloser) io.ReadCloser {
					if upstream.calls == 1 {
						return original
					}
					_ = original.Close()
					reader, writer := io.Pipe()
					go func() {
						defer writer.Close()
						if _, err := io.WriteString(writer, accepted); err != nil {
							return
						}
						timer := time.NewTimer(1200 * time.Millisecond)
						defer timer.Stop()
						select {
						case <-timer.C:
							_, _ = io.WriteString(writer, tail)
						case <-retryCtx.Done():
							_ = writer.CloseWithError(retryCtx.Err())
						}
					}()
					return reader
				},
			}
			c, rec := newGeminiNativeTestContext(t)

			_, err := entry.forward(context.Background(), c, svc, geminiAgentRouterTestAccount(), "gemini-4-neon", true)

			require.NoError(t, err)
			require.Equal(t, 2, upstream.calls)
			require.Contains(t, rec.Body.String(), "delayed tail")
			require.NotNil(t, retryCtx)
			require.ErrorIs(t, retryCtx.Err(), context.Canceled, "响应体关闭后须释放子 context")
		})
	}
}

func TestGeminiAgentRouterModelRetry_FirstHeaderWaitDoesNotUseIdentityWindow(t *testing.T) {
	gin.SetMode(gin.TestMode)
	svc, upstream, _ := newGeminiSingleCheckService(geminiSequenceUpstreamResponse{status: http.StatusOK, body: `{"modelVersion":"gemini-4-neon"}`})
	svc.cfg.Gateway.StreamDataIntervalTimeout = 1
	svc.httpUpstream = &geminiModelRetryHTTPStub{geminiSequenceUpstreamStub: upstream, beforeDo: func(*http.Request, int64) {
		time.Sleep(1200 * time.Millisecond)
	}}
	c, rec := newGeminiNativeTestContext(t)

	_, err := geminiModelRetryEntrypoints[0].forward(context.Background(), c, svc, geminiAgentRouterTestAccount(), "gemini-4-neon", false)

	require.NoError(t, err)
	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, 1, upstream.calls)
}

func TestGeminiAgentRouterModelRetry_LateMultilineMismatchStops(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, entry := range geminiModelRetryEntrypoints {
		t.Run(entry.name, func(t *testing.T) {
			correct := "data: " + `{"modelVersion":"gemini-4-neon","candidates":[{"content":{"parts":[{"text":"accepted answer"}]}}]}` + "\n\n"
			wrong := "data: {\"modelVersion\":\ndata: \"3.1-flash-lite-05-2026\",\n" +
				`data: "candidates":[{"content":{"parts":[{"text":"discarded answer"}]}}]}` + "\n\n"
			tail := "data: " + `{"candidates":[{"content":{"parts":[{"text":"discarded tail"}]}}]}` + "\n\n"
			svc, upstream, _ := newGeminiSingleCheckService(geminiSequenceUpstreamResponse{status: http.StatusOK, body: correct + wrong + tail})
			svc.cfg.Gateway.MaxSameAccountRetriesGemini = 10
			c, rec := newGeminiNativeTestContext(t)

			_, err := entry.forward(context.Background(), c, svc, geminiAgentRouterTestAccount(), "gemini-4-neon", true)

			require.NoError(t, err)
			require.Equal(t, 1, upstream.calls)
			require.Contains(t, rec.Body.String(), "accepted answer")
			require.Contains(t, rec.Body.String(), "model mismatch")
			require.NotContains(t, rec.Body.String(), "discarded")
			require.NotContains(t, rec.Body.String(), "[DONE]")
			require.NotContains(t, rec.Body.String(), "message_stop")
		})
	}
}

type geminiModelRetryHeaderWaitStub struct {
	*geminiSequenceUpstreamStub
}

func (s *geminiModelRetryHeaderWaitStub) Do(req *http.Request, proxy string, accountID int64, concurrency int) (*http.Response, error) {
	if s.calls == 0 {
		return s.geminiSequenceUpstreamStub.Do(req, proxy, accountID, concurrency)
	}
	s.calls++
	<-req.Context().Done()
	return nil, req.Context().Err()
}

func TestGeminiAgentRouterModelRetry_SharedWindowBoundsRetryHeaders(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, entry := range geminiModelRetryEntrypoints {
		t.Run(entry.name, func(t *testing.T) {
			wrong := `{"modelVersion":"3.1-flash-lite-05-2026"}`
			svc, upstream, _ := newGeminiSingleCheckService(geminiSequenceUpstreamResponse{status: http.StatusOK, body: wrong})
			svc.cfg.Gateway.StreamDataIntervalTimeout = 1
			svc.cfg.Gateway.MaxSameAccountRetriesGemini = 10
			svc.httpUpstream = &geminiModelRetryHeaderWaitStub{geminiSequenceUpstreamStub: upstream}
			c, rec := newGeminiNativeTestContext(t)
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			started := time.Now()

			_, err := entry.forward(ctx, c, svc, geminiAgentRouterTestAccount(), "gemini-4-neon", false)

			require.Error(t, err)
			require.Less(t, time.Since(started), 2*time.Second)
			require.Equal(t, 2, upstream.calls)
			require.Equal(t, http.StatusBadGateway, rec.Code)
			require.Contains(t, rec.Body.String(), "identity timeout")
			if entry.name == "responses" {
				require.Equal(t, "upstream_error", gjson.GetBytes(rec.Body.Bytes(), "error.code").String())
				require.True(t, IsResponseCommitted(c))
			}
			var failoverErr *UpstreamFailoverError
			require.False(t, errors.As(err, &failoverErr))
		})
	}
}

func TestGeminiAgentRouterModelRetry_SharedWindowBoundsBackoff(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, entry := range geminiModelRetryEntrypoints {
		t.Run(entry.name, func(t *testing.T) {
			svc, upstream, _ := newGeminiSingleCheckService(
				geminiSequenceUpstreamResponse{status: http.StatusOK, body: `{"modelVersion":"3.1-flash-lite-05-2026"}`},
				geminiSequenceUpstreamResponse{status: http.StatusServiceUnavailable, body: geminiRetryTest503Body},
			)
			svc.cfg.Gateway.StreamDataIntervalTimeout = 1
			svc.cfg.Gateway.MaxSameAccountRetriesGemini = 10
			c, rec := newGeminiNativeTestContext(t)
			started := time.Now()

			_, err := entry.forward(context.Background(), c, svc, geminiAgentRouterTestAccount(), "gemini-4-neon", false)

			require.Error(t, err)
			require.Less(t, time.Since(started), 2*time.Second)
			require.Equal(t, 2, upstream.calls)
			require.Equal(t, http.StatusBadGateway, rec.Code)
			require.Contains(t, rec.Body.String(), "identity timeout")
			if entry.name == "responses" {
				require.Equal(t, "upstream_error", gjson.GetBytes(rec.Body.Bytes(), "error.code").String())
				require.True(t, IsResponseCommitted(c))
			}
		})
	}
}

func TestGeminiAgentRouterModelRetry_LateMismatchStopsWithoutReplay(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, entry := range geminiModelRetryEntrypoints {
		t.Run(entry.name, func(t *testing.T) {
			body := "data: " + `{"modelVersion":"gemini-4-neon","candidates":[{"content":{"parts":[{"text":"accepted answer"}]}}],"usageMetadata":{"promptTokenCount":3,"candidatesTokenCount":2}}` + "\n\n" +
				"data: " + `{"modelVersion":"3.1-flash-lite-05-2026","candidates":[{"content":{"parts":[{"text":"discarded answer"}]}}]}` + "\n\n" +
				"data: " + `{"candidates":[{"content":{"parts":[{"text":"discarded tail"}]}}]}` + "\n\n"
			svc, upstream, _ := newGeminiSingleCheckService(geminiSequenceUpstreamResponse{status: http.StatusOK, body: body})
			svc.cfg.Gateway.MaxSameAccountRetriesGemini = 10
			c, rec := newGeminiNativeTestContext(t)

			result, err := entry.forward(context.Background(), c, svc, geminiAgentRouterTestAccount(), "gemini-4-neon", true)

			require.NoError(t, err, "交付后的失败通过协议错误帧终止，并保留已交付用量")
			require.Equal(t, 1, upstream.calls)
			require.Contains(t, rec.Body.String(), "accepted answer")
			require.NotContains(t, rec.Body.String(), "discarded")
			require.NotContains(t, rec.Body.String(), "[DONE]")
			require.NotContains(t, rec.Body.String(), "message_stop")
			require.Contains(t, rec.Body.String(), "model mismatch")
			require.Equal(t, 3, result.Usage.InputTokens)
			require.Equal(t, 2, result.Usage.OutputTokens)
			require.True(t, result.UpstreamResponseModelConflict)
			streamErrors := GetOpsStreamErrors(c)
			require.Len(t, streamErrors, 1)
			require.Equal(t, http.StatusBadGateway, streamErrors[0].IntendedStatus)
			if entry.name == "messages" {
				require.Contains(t, rec.Body.String(), `"type":"api_error"`)
			} else if entry.name == "chat_completions" {
				require.Contains(t, rec.Body.String(), `"type":"upstream_error"`)
			} else if entry.name == "responses" {
				require.Contains(t, rec.Body.String(), "event: response.failed\n")
			} else {
				require.Contains(t, rec.Body.String(), `"code":502`)
			}
		})
	}
}

func TestGeminiAgentRouterModelRetry_UnknownStreamHasBoundedBuffer(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, entry := range geminiModelRetryEntrypoints {
		t.Run(entry.name, func(t *testing.T) {
			body := strings.Repeat(": private keepalive\n\n", 20)
			svc, upstream, _ := newGeminiSingleCheckService(geminiSequenceUpstreamResponse{status: http.StatusOK, body: body})
			svc.cfg.Gateway.UpstreamResponseReadMaxBytes = 128
			svc.cfg.Gateway.MaxSameAccountRetriesGemini = 10
			c, rec := newGeminiNativeTestContext(t)

			_, err := entry.forward(context.Background(), c, svc, geminiAgentRouterTestAccount(), "gemini-4-neon", true)

			require.Error(t, err)
			require.Equal(t, 1, upstream.calls)
			require.Equal(t, http.StatusBadGateway, rec.Code)
			require.NotContains(t, rec.Body.String(), "private keepalive")
			require.Contains(t, rec.Body.String(), "128-byte stream buffer limit")
		})
	}
}

func TestGeminiAgentRouterModelRetry_CancellationInterruptsIdentityRead(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, entry := range geminiModelRetryEntrypoints {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%t", entry.name, stream), func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				reader, writer := io.Pipe()
				defer writer.Close()
				started := make(chan struct{})
				svc, upstream, _ := newGeminiSingleCheckService(geminiSequenceUpstreamResponse{status: http.StatusOK})
				svc.cfg.Gateway.MaxSameAccountRetriesGemini = 10
				svc.httpUpstream = &geminiModelRetryHTTPStub{geminiSequenceUpstreamStub: upstream, body: func(original io.ReadCloser) io.ReadCloser {
					_ = original.Close()
					return &geminiModelRetryBody{ReadCloser: reader, onRead: func() { close(started) }}
				}}
				c, rec := newGeminiNativeTestContext(t)
				done := make(chan error, 1)
				go func() {
					_, err := entry.forward(ctx, c, svc, geminiAgentRouterTestAccount(), "gemini-4-neon", stream)
					done <- err
				}()
				select {
				case <-started:
				case <-time.After(3 * time.Second):
					t.Fatal("未进入身份预读")
				}
				cancel()
				select {
				case err := <-done:
					require.ErrorIs(t, err, context.Canceled)
				case <-time.After(3 * time.Second):
					t.Fatal("取消未解除阻塞的响应体读取")
				}
				require.Equal(t, 1, upstream.calls)
				require.Zero(t, rec.Body.Len())
			})
		}
	}
}

func TestGeminiAgentRouterModelRetry_IdentityReadTimesOut(t *testing.T) {
	gin.SetMode(gin.TestMode)
	reader, writer := io.Pipe()
	defer writer.Close()
	svc, upstream, _ := newGeminiSingleCheckService(geminiSequenceUpstreamResponse{status: http.StatusOK})
	svc.cfg.Gateway.StreamDataIntervalTimeout = 1
	svc.httpUpstream = &geminiModelRetryHTTPStub{geminiSequenceUpstreamStub: upstream, body: func(original io.ReadCloser) io.ReadCloser {
		_ = original.Close()
		return reader
	}}
	c, rec := newGeminiNativeTestContext(t)
	started := time.Now()

	_, err := geminiModelRetryEntrypoints[0].forward(context.Background(), c, svc, geminiAgentRouterTestAccount(), "gemini-4-neon", true)

	require.Error(t, err)
	require.Less(t, time.Since(started), 3*time.Second)
	require.Equal(t, 1, upstream.calls)
	require.Equal(t, http.StatusBadGateway, rec.Code)
	require.Contains(t, rec.Body.String(), "identity timeout")
}

func TestGeminiAgentRouterModelRetry_DoesNotCheckOtherHostsOrCountTokens(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, baseURL := range []string{"https://generativelanguage.googleapis.com", "https://agentrouter.org.evil.example", "https://agentrouter.org"} {
		t.Run(baseURL, func(t *testing.T) {
			body := `{"modelVersion":"3.1-flash-lite-05-2026","totalTokens":12,"candidates":[{"content":{"parts":[{"text":"upstream answer"}]}}]}`
			svc, upstream, _ := newGeminiSingleCheckService(geminiSequenceUpstreamResponse{status: http.StatusOK, body: body})
			account := geminiAgentRouterTestAccount()
			account.Credentials["base_url"] = baseURL
			c, rec := newGeminiNativeTestContext(t)
			action := "generateContent"
			if baseURL == "https://agentrouter.org" {
				action = "countTokens"
			}

			_, err := svc.ForwardNative(context.Background(), c, account, "gemini-4-neon", action, false, geminiSignalTestRequest())

			require.NoError(t, err)
			require.Equal(t, 1, upstream.calls)
			require.Equal(t, body, rec.Body.String())
		})
	}
}

func TestGeminiAgentRouterModelRetry_HTTPFailuresConsumeSharedBudget(t *testing.T) {
	gin.SetMode(gin.TestMode)
	wrong := `{"modelVersion":"3.1-flash-lite-05-2026"}`
	svc, upstream, _ := newGeminiSingleCheckService(
		geminiSequenceUpstreamResponse{status: http.StatusServiceUnavailable, body: geminiRetryTest503Body},
		geminiSequenceUpstreamResponse{status: http.StatusOK, body: wrong},
	)
	svc.cfg.Gateway.MaxSameAccountRetriesGemini = 2
	c, rec := newGeminiNativeTestContext(t)

	_, err := geminiModelRetryEntrypoints[0].forward(context.Background(), c, svc, geminiAgentRouterTestAccount(), "gemini-4-neon", false)

	require.Error(t, err)
	require.Equal(t, 3, upstream.calls)
	require.Equal(t, http.StatusBadGateway, rec.Code)
}
