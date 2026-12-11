package service

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

const (
	geminiHeaderOverrideTestModel     = "gemini-2.5-flash"
	geminiHeaderOverrideTestKey       = "gemini-upstream-key"
	geminiHeaderOverrideTestUserAgent = "codex_exec/0.171.0"
	geminiHeaderOverrideTestResponse  = `{"candidates":[{"content":{"parts":[{"text":"hello"}],"role":"model"},"finishReason":"STOP"}]}`
)

func geminiHeaderOverrideTestAccount(enabled bool) *Account {
	return &Account{
		ID:       1,
		Platform: PlatformGemini,
		Type:     AccountTypeAPIKey,
		Credentials: map[string]any{
			"api_key":                    geminiHeaderOverrideTestKey,
			credKeyHeaderOverrideEnabled: enabled,
			credKeyHeaderOverrides: map[string]any{
				"User-Agent":     geminiHeaderOverrideTestUserAgent,
				"X-End-User":     "u-{{user_id}}",
				"x-goog-api-key": "blocked-attempt",
			},
		},
	}
}

func newGeminiHeaderOverrideTestService(body string) (*GeminiMessagesCompatService, *geminiCompatHTTPUpstreamStub) {
	upstream := &geminiCompatHTTPUpstreamStub{response: &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}}
	return &GeminiMessagesCompatService{httpUpstream: upstream, cfg: &config.Config{}}, upstream
}

func requireGeminiHeaderOverrideApplied(t *testing.T, req *http.Request) {
	t.Helper()
	require.NotNil(t, req)
	require.Equal(t, geminiHeaderOverrideTestKey, getHeaderRaw(req.Header, "x-goog-api-key"))
	require.Equal(t, geminiHeaderOverrideTestUserAgent, req.Header.Get("User-Agent"))
}

func TestGeminiHeaderOverride_ForwardNative(t *testing.T) {
	groupID := int64(5)
	ctx := WithHeaderOverrideRequestScope(context.Background(), 7, 31, &groupID)
	for _, tt := range []struct {
		name      string
		enabled   bool
		userAgent string
		endUser   string
	}{
		{"enabled", true, geminiHeaderOverrideTestUserAgent, "u-7"},
		{"disabled", false, "", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			svc, upstream := newGeminiHeaderOverrideTestService(geminiHeaderOverrideTestResponse)
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1beta/models/"+geminiHeaderOverrideTestModel+":generateContent", nil)
			body := []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`)

			_, err := svc.ForwardNative(ctx, c, geminiHeaderOverrideTestAccount(tt.enabled), geminiHeaderOverrideTestModel, "generateContent", false, body)
			require.NoError(t, err)
			require.NotNil(t, upstream.lastReq)
			h := upstream.lastReq.Header
			require.Equal(t, geminiHeaderOverrideTestKey, getHeaderRaw(h, "x-goog-api-key"))
			require.Equal(t, tt.userAgent, h.Get("User-Agent"))
			require.Equal(t, tt.endUser, getHeaderRaw(h, "x-end-user"))
		})
	}
}

func TestGeminiHeaderOverride_ForwardClaudeAndChatCompat(t *testing.T) {
	for _, tt := range []struct {
		name    string
		path    string
		forward func(*GeminiMessagesCompatService, context.Context, *gin.Context, *Account, []byte) (*ForwardResult, error)
	}{
		{"Forward", "/v1/messages", (*GeminiMessagesCompatService).Forward},
		{"ForwardAsChatCompletions", "/v1/chat/completions", (*GeminiMessagesCompatService).ForwardAsChatCompletions},
	} {
		t.Run(tt.name, func(t *testing.T) {
			svc, upstream := newGeminiHeaderOverrideTestService(geminiHeaderOverrideTestResponse)
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, tt.path, nil)
			body := []byte(`{"model":"` + geminiHeaderOverrideTestModel + `","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`)

			_, err := tt.forward(svc, c.Request.Context(), c, geminiHeaderOverrideTestAccount(true), body)
			require.NoError(t, err)
			requireGeminiHeaderOverrideApplied(t, upstream.lastReq)
		})
	}
}

func TestGeminiHeaderOverride_ForwardResponses(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(strconv.FormatBool(stream), func(t *testing.T) {
			responseBody := geminiHeaderOverrideTestResponse
			if stream {
				responseBody = "data: " + responseBody + "\n\n"
			}
			svc, upstream := newGeminiHeaderOverrideTestService(responseBody)
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			ctx := WithHeaderOverrideRequestScope(context.Background(), 7, 31, nil)
			c.Request = httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/responses", nil)
			body := []byte(`{"model":"` + geminiHeaderOverrideTestModel + `","input":"hi","store":false,"stream":` + strconv.FormatBool(stream) + `}`)

			_, err := svc.ForwardAsResponses(ctx, c, geminiHeaderOverrideTestAccount(true), body)

			require.NoError(t, err)
			requireGeminiHeaderOverrideApplied(t, upstream.lastReq)
			require.Equal(t, "u-7", getHeaderRaw(upstream.lastReq.Header, "x-end-user"))
		})
	}
}

func TestGeminiHeaderOverride_AuxiliaryEndpoints(t *testing.T) {
	ctx := context.Background()
	account := geminiHeaderOverrideTestAccount(true)
	accountTest := &AccountTestService{cfg: &config.Config{}}

	t.Run("forwardGeminiModelsGET", func(t *testing.T) {
		svc, upstream := newGeminiHeaderOverrideTestService(`{"models":[]}`)
		_, err := svc.forwardGeminiModelsGET(ctx, account, "/v1beta/models", url.Values{"pageSize": {"20"}})
		require.NoError(t, err)
		requireGeminiHeaderOverrideApplied(t, upstream.lastReq)
		require.Equal(t, "20", upstream.lastReq.URL.Query().Get("pageSize"))
	})

	t.Run("doUpstream", func(t *testing.T) {
		svc, upstream := newGeminiHeaderOverrideTestService(`{"name":"cachedContents/test"}`)
		cachedContent := &GeminiCachedContentService{compat: svc}
		_, err := cachedContent.doUpstream(ctx, account, http.MethodGet, "https://generativelanguage.googleapis.com/v1beta/cachedContents/test", nil, time.Second)
		require.NoError(t, err)
		requireGeminiHeaderOverrideApplied(t, upstream.lastReq)
	})

	t.Run("buildGeminiAPIKeyRequest", func(t *testing.T) {
		req, err := accountTest.buildGeminiAPIKeyRequest(ctx, account, geminiHeaderOverrideTestModel, []byte(`{}`))
		require.NoError(t, err)
		requireGeminiHeaderOverrideApplied(t, req)
	})

	t.Run("buildGeminiUpstreamModelsRequest", func(t *testing.T) {
		groupID := int64(5)
		scopedCtx := WithHeaderOverrideRequestScope(ctx, 7, 31, &groupID)
		req, err := accountTest.buildGeminiUpstreamModelsRequest(scopedCtx, account)
		require.NoError(t, err)
		requireGeminiHeaderOverrideApplied(t, req)
		require.Empty(t, getHeaderRaw(req.Header, "x-end-user"))
	})
}
