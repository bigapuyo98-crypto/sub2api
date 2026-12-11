//go:build unit

package handler

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/model"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

const geminiUnsupportedClientHandlerMessage = "Google Vertex bad request: unsupported client for Antigravity channel: Pi Coding Agent requests are rejected upstream by Google; please use a supported client or switch to an official API channel"

func geminiUnsupportedClientHandlerBody(accountID int64) string {
	return fmt.Sprintf(`{"error":{"code":400,"message":%q,"status":"INVALID_ARGUMENT"}}`,
		fmt.Sprintf("%s [trace_id=ar-rejection-%d]", geminiUnsupportedClientHandlerMessage, accountID))
}

type geminiUnsupportedClientUpstream struct {
	service.HTTPUpstream
	t         *testing.T
	rejectIDs map[int64]bool
	busy503   map[int64]int
	hits      []int64
}

func (u *geminiUnsupportedClientUpstream) Do(req *http.Request, _ string, accountID int64, _ int) (*http.Response, error) {
	u.t.Helper()
	require.Equal(u.t, fmt.Sprintf("test-key-%d", accountID), req.Header.Get("x-goog-api-key"))
	u.hits = append(u.hits, accountID)
	header := http.Header{"Content-Type": []string{"application/json"}, "X-Request-Id": []string{fmt.Sprintf("ar-rejection-%d", accountID)}}
	status := http.StatusOK
	body := `{"modelVersion":"gemini-2.5-pro","candidates":[{"content":{"role":"model","parts":[{"text":"accepted answer"}]},"finishReason":"STOP"}]}`
	if u.rejectIDs[accountID] {
		status = http.StatusBadRequest
		body = geminiUnsupportedClientHandlerBody(accountID)
	} else if u.busy503[accountID] > 0 {
		u.busy503[accountID]--
		status = http.StatusServiceUnavailable
		body = `{"error":{"code":503,"message":"backend busy","status":"UNAVAILABLE"}}`
	} else if strings.HasSuffix(req.URL.Path, ":streamGenerateContent") {
		header.Set("Content-Type", "text/event-stream")
		body = "data: " + body + "\n\n"
	}
	return &http.Response{StatusCode: status, Header: header, Body: io.NopCloser(strings.NewReader(body))}, nil
}

func newGeminiUnsupportedClientEnv(t *testing.T, rejectIDs map[int64]bool, accountIDs ...int64) (*cachedBillingEnv, *geminiUnsupportedClientUpstream) {
	t.Helper()
	env := newCachedBillingEnv(t, 500, accountIDs...)
	for id, account := range env.accounts {
		account.Priority = int(id - 900)
		account.Credentials["base_url"] = "https://agentrouter.org"
		account.Credentials["api_key"] = fmt.Sprintf("test-key-%d", id)
	}
	upstream := &geminiUnsupportedClientUpstream{t: t, rejectIDs: rejectIDs}
	env.h.maxAccountSwitchesGemini = 3
	env.h.geminiCompatService = service.NewGeminiMessagesCompatService(&cachedBillingAccountRepo{accounts: env.accounts},
		nil, nil, nil, nil, nil, upstream, nil, &config.Config{})
	return env, upstream
}

var geminiUnsupportedClientHandlerEntrypoints = []struct {
	name  string
	serve func(*cachedBillingEnv, bool) *httptest.ResponseRecorder
}{
	{"native", func(env *cachedBillingEnv, stream bool) *httptest.ResponseRecorder {
		action := "generateContent"
		if stream {
			action = "streamGenerateContent"
		}
		return env.serve(http.MethodPost, "/v1beta/models/gemini-2.5-pro:"+action,
			`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`,
			gin.Params{{Key: "modelAction", Value: "/gemini-2.5-pro:" + action}}, env.h.GeminiV1BetaModels)
	}},
	{"messages", func(env *cachedBillingEnv, stream bool) *httptest.ResponseRecorder {
		return env.serve(http.MethodPost, "/v1/messages",
			fmt.Sprintf(`{"model":"gemini-2.5-pro","stream":%t,"max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`, stream),
			nil, env.h.Messages)
	}},
	{"chat_completions", func(env *cachedBillingEnv, stream bool) *httptest.ResponseRecorder {
		return env.serve(http.MethodPost, "/v1/chat/completions",
			fmt.Sprintf(`{"model":"gemini-2.5-pro","stream":%t,"messages":[{"role":"user","content":"hi"}]}`, stream),
			nil, env.h.ChatCompletions)
	}},
	{"responses", func(env *cachedBillingEnv, stream bool) *httptest.ResponseRecorder {
		return env.serve(http.MethodPost, "/v1/responses",
			fmt.Sprintf(`{"model":"gemini-2.5-pro","stream":%t,"input":"hi","store":false}`, stream),
			nil, env.h.Responses)
	}},
}

func TestGeminiAgentRouterUnsupportedClientFailover_ChangesKeyOnce(t *testing.T) {
	for _, entry := range geminiUnsupportedClientHandlerEntrypoints {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%t", entry.name, stream), func(t *testing.T) {
				env, upstream := newGeminiUnsupportedClientEnv(t, map[int64]bool{900: true}, 900, 901)

				rec := entry.serve(env, stream)

				require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
				require.Equal(t, []int64{900, 901}, upstream.hits)
				require.Contains(t, rec.Body.String(), "accepted answer")
				require.NotContains(t, rec.Body.String(), "unsupported client")
			})
		}
	}
}

func TestGeminiAgentRouterUnsupportedClientFailover_503BackoffDoesNotRevisitRejectedKey(t *testing.T) {
	for _, entry := range geminiUnsupportedClientHandlerEntrypoints {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%t", entry.name, stream), func(t *testing.T) {
				env, upstream := newGeminiUnsupportedClientEnv(t, map[int64]bool{900: true}, 900, 901)
				upstream.busy503 = map[int64]int{901: 1}

				rec := entry.serve(env, stream)

				require.Equal(t, []int64{900, 901, 901}, upstream.hits)
				require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
				require.Contains(t, rec.Body.String(), "accepted answer")
				require.NotContains(t, rec.Body.String(), "unsupported client")
			})
		}
	}
}

func TestGeminiAgentRouterUnsupportedClientFailover_ExhaustionKeepsLast400(t *testing.T) {
	for _, entry := range geminiUnsupportedClientHandlerEntrypoints {
		for _, stream := range []bool{false, true} {
			for _, count := range []int{1, 2} {
				t.Run(fmt.Sprintf("%s/stream=%t/accounts=%d", entry.name, stream, count), func(t *testing.T) {
					ids := []int64{900, 901}[:count]
					env, upstream := newGeminiUnsupportedClientEnv(t, map[int64]bool{900: true, 901: true}, ids...)

					rec := entry.serve(env, stream)

					require.Equal(t, ids, upstream.hits)
					require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
					lastID := ids[count-1]
					require.Equal(t, fmt.Sprintf("ar-rejection-%d", lastID), rec.Header().Get("x-request-id"))
					require.Equal(t, gjson.Get(geminiUnsupportedClientHandlerBody(lastID), "error.message").String(), gjson.Get(rec.Body.String(), "error.message").String())
					if entry.name == "native" {
						require.Equal(t, geminiUnsupportedClientHandlerBody(lastID), rec.Body.String())
					} else {
						require.Equal(t, "upstream_error", gjson.Get(rec.Body.String(), "error.type").String())
					}
				})
			}
		}
	}
}

func TestGeminiAgentRouterUnsupportedClientFailover_UsesTotalSwitchBudget(t *testing.T) {
	for _, entry := range geminiUnsupportedClientHandlerEntrypoints {
		for _, switches := range []int{0, 1, 3} {
			t.Run(fmt.Sprintf("%s/switches=%d", entry.name, switches), func(t *testing.T) {
				env, upstream := newGeminiUnsupportedClientEnv(t, map[int64]bool{900: true, 901: true, 902: true, 903: true, 904: true}, 900, 901, 902, 903, 904)
				env.h.maxAccountSwitchesGemini = switches

				rec := entry.serve(env, false)

				require.Equal(t, []int64{900, 901, 902, 903}[:switches+1], upstream.hits)
				require.Equal(t, http.StatusBadRequest, rec.Code)
				require.Contains(t, rec.Body.String(), fmt.Sprintf("ar-rejection-%d", 900+switches))
			})
		}
	}
}

func TestGeminiAgentRouterUnsupportedClientFailover_BoundCacheDoesNotSwitch(t *testing.T) {
	env, upstream := newGeminiUnsupportedClientEnv(t, map[int64]bool{900: true}, 900, 901)
	env.accounts[900].Credentials[service.GeminiExplicitCacheUpstreamCredentialKey] = true
	env.seed(time.Now().Add(time.Hour))

	rec := env.generateWithCache()

	require.Equal(t, []int64{900}, upstream.hits)
	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Equal(t, geminiUnsupportedClientHandlerBody(900), rec.Body.String())
}

func TestGeminiAgentRouterUnsupportedClientFailover_PassthroughRuleStillWins(t *testing.T) {
	for _, entry := range geminiUnsupportedClientHandlerEntrypoints[:2] {
		t.Run(entry.name, func(t *testing.T) {
			env, _ := newGeminiUnsupportedClientEnv(t, map[int64]bool{900: true}, 900)
			status := http.StatusTeapot
			message := "configured AR error"
			rule := &model.ErrorPassthroughRule{
				ID: 1, Name: "AR client rejection", Enabled: true, Priority: 1,
				ErrorCodes: []int{400}, Keywords: []string{"unsupported client"}, MatchMode: model.MatchModeAny,
				Platforms: []string{model.PlatformGemini}, ResponseCode: &status, CustomMessage: &message,
			}
			env.h.errorPassthroughService = service.NewErrorPassthroughService(&errorPassthroughRepoStub{rules: []*model.ErrorPassthroughRule{rule}}, nil)

			rec := entry.serve(env, false)

			require.Equal(t, status, rec.Code)
			require.Equal(t, message, gjson.Get(rec.Body.String(), "error.message").String())
		})
	}
}
