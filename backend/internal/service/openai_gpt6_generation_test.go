package service

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/apicompat"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestGPT6OrLaterGenerationCodexCapabilitiesAndBoundaries(t *testing.T) {
	t.Run("future GPT-6+ models advertise max, priority, reasoning, and image input", func(t *testing.T) {
		for _, model := range []string{"gpt-6.4-astra", "openai/GPT-6.4-Sol", "gpt-7-astra"} {
			levels := configuredCodexGPTReasoningLevels(model)
			efforts := make([]string, 0, len(levels))
			for _, lvl := range levels {
				efforts = append(efforts, lvl.Effort)
			}
			require.Contains(t, efforts, "max", model)
			require.True(t, configuredCodexSupportsPriorityServiceTier(model), model)
			require.True(t, isOpenAICodexReasoningGPTModel(model), model)
			require.True(t, isOpenAICodexImageInputModel(model), model)
		}
	})

	t.Run("dedicated media and invalid numeric families do not trigger GPT-6+ capabilities", func(t *testing.T) {
		for _, model := range []string{
			"gpt-6-image",
			"gpt-6-audio",
			"gpt-6-realtime",
			"gpt-6-tts",
			"gpt-6-transcribe",
			"gpt-6-embedding",
			"gpt-40",
			"gpt-60",
			"gpt-06",
		} {
			levels := configuredCodexGPTReasoningLevels(model)
			for _, lvl := range levels {
				require.NotEqual(t, "max", lvl.Effort, model)
			}
			require.False(t, configuredCodexSupportsPriorityServiceTier(model), model)
			require.False(t, isOpenAICodexReasoningGPTModel(model), model)
			require.False(t, isOpenAICodexImageInputModel(model), model)
		}
	})

	t.Run("future GPT-6.4 preserves reasoning.mode verbatim without stripping sampling params", func(t *testing.T) {
		body := []byte(`{"model":"gpt-6.4-astra","temperature":0.7,"reasoning":{"mode":"pro","effort":"max"}}`)
		out, changed, err := normalizeOpenAIResponsesReasoningMode(body, "gpt-6.4-astra")
		require.NoError(t, err)
		require.False(t, changed)
		require.Equal(t, "pro", gjson.GetBytes(out, "reasoning.mode").String())
		require.Equal(t, "max", gjson.GetBytes(out, "reasoning.effort").String())
		require.Equal(t, 0.7, gjson.GetBytes(out, "temperature").Float())
	})
}

func TestOpenAICompatModelNormalization_FutureGPT6Suffixes(t *testing.T) {
	t.Run("strips effort suffixes and populates OutputConfig.Effort for future GPT-6+", func(t *testing.T) {
		tests := []struct {
			name       string
			model      string
			wantModel  string
			wantEffort string
		}{
			{name: "gpt-6.4-astra-max", model: "gpt-6.4-astra-max", wantModel: "gpt-6.4-astra", wantEffort: "max"},
			{name: "provider prefixed gpt-6.4-sol-max", model: "openai/GPT-6.4-Sol-max", wantModel: "gpt-6.4-sol", wantEffort: "max"},
			{name: "gpt-6-astra-max", model: "gpt-6-astra-max", wantModel: "gpt-6-astra", wantEffort: "max"},
			{name: "gpt-7-astra-xhigh", model: "gpt-7-astra-xhigh", wantModel: "gpt-7-astra", wantEffort: "xhigh"},
		}

		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				require.Equal(t, tc.wantModel, NormalizeOpenAICompatRequestedModel(tc.model))
				req := &apicompat.AnthropicRequest{Model: tc.model}
				applyOpenAICompatModelNormalization(req)
				require.Equal(t, tc.wantModel, req.Model)
				require.NotNil(t, req.OutputConfig)
				require.Equal(t, tc.wantEffort, req.OutputConfig.Effort)
			})
		}
	})

	t.Run("preserves explicit OutputConfig.Effort and non-effort suffixes", func(t *testing.T) {
		req := &apicompat.AnthropicRequest{
			Model:        "gpt-6.4-astra-max",
			OutputConfig: &apicompat.AnthropicOutputConfig{Effort: "high"},
		}
		applyOpenAICompatModelNormalization(req)
		require.Equal(t, "gpt-6.4-astra", req.Model)
		require.Equal(t, "high", req.OutputConfig.Effort)

		require.Equal(t, "gpt-6.4-astra-preview", NormalizeOpenAICompatRequestedModel("gpt-6.4-astra-preview"))
		require.Equal(t, "gpt-6-image-max", NormalizeOpenAICompatRequestedModel("gpt-6-image-max"))
		require.Equal(t, "gpt-6.4-astra", NormalizeOpenAICompatRequestedModel("gpt-6.4-astra-openai-compact"))

		compactReq := &apicompat.AnthropicRequest{Model: "gpt-6.4-astra-openai-compact"}
		applyOpenAICompatModelNormalization(compactReq)
		require.Equal(t, "gpt-6.4-astra", compactReq.Model)
		require.Nil(t, compactReq.OutputConfig)

		compactWithEffort := &apicompat.AnthropicRequest{
			Model:        "gpt-6.4-astra-openai-compact",
			OutputConfig: &apicompat.AnthropicOutputConfig{Effort: "max"},
		}
		applyOpenAICompatModelNormalization(compactWithEffort)
		require.Equal(t, "gpt-6.4-astra", compactWithEffort.Model)
		require.Equal(t, "max", compactWithEffort.OutputConfig.Effort)
	})

	t.Run("normalizeOpenAIReasoningEffortForModel preserves max for 6.3+ and folds legacy 5.5", func(t *testing.T) {
		require.Equal(t, "max", normalizeOpenAIReasoningEffortForModel("max", "gpt-6.3-astra"))
		require.Equal(t, "max", normalizeOpenAIReasoningEffortForModel("max", "gpt-6.4-astra"))
		require.Equal(t, "max", normalizeOpenAIReasoningEffortForModel("max", "gpt-7-astra"))
		require.Equal(t, "xhigh", normalizeOpenAIReasoningEffortForModel("max", "gpt-5.5"))
	})
}

func TestWithOpenAIReasoningEffortPolicyForMessages_HonorsModelEffortSuffix(t *testing.T) {
	t.Run("model effort suffix retains ceiling and denies over-limit max", func(t *testing.T) {
		rawMessagesBody := []byte(`{"model":"gpt-6-astra-max","max_tokens":1024,"messages":[{"role":"user","content":"Hello"}]}`)
		ctx := WithOpenAIReasoningEffortPolicyForMessages(context.Background(), rawMessagesBody, "high", nil, ReasoningEffortOverLimitDeny)

		responsesBody := []byte(`{"model":"gpt-6-astra","reasoning":{"effort":"max"}}`)
		_, _, err := ApplyOpenAIReasoningEffortPolicyFromContext(ctx, responsesBody)
		require.Error(t, err)
		require.True(t, IsReasoningEffortPolicyDenied(err))
	})

	t.Run("future GPT-6.4 effort suffix retains ceiling and mappings", func(t *testing.T) {
		rawMessagesBody := []byte(`{"model":"gpt-6.4-astra-max","max_tokens":1024,"messages":[{"role":"user","content":"Hello"}]}`)
		mappings := []ReasoningEffortMapping{{From: "max", To: "high"}}
		ctx := WithOpenAIReasoningEffortPolicyForMessages(context.Background(), rawMessagesBody, "high", mappings, ReasoningEffortOverLimitDeny)

		responsesBody := []byte(`{"model":"gpt-6.4-astra","reasoning":{"effort":"max"}}`)
		updated, changed, err := ApplyOpenAIReasoningEffortPolicyFromContext(ctx, responsesBody)
		require.NoError(t, err)
		require.True(t, changed)
		require.Equal(t, "high", gjson.GetBytes(updated, "reasoning.effort").String())
	})

	t.Run("compact suffix without explicit effort still preserves ordinary bridge default", func(t *testing.T) {
		rawMessagesBody := []byte(`{"model":"gpt-6.4-astra-openai-compact","max_tokens":1024,"messages":[{"role":"user","content":"Hello"}]}`)
		ctx := WithOpenAIReasoningEffortPolicyForMessages(context.Background(), rawMessagesBody, "low", nil, ReasoningEffortOverLimitDeny)

		responsesBody := []byte(`{"model":"gpt-6.4-astra","reasoning":{"effort":"medium"}}`)
		updated, changed, err := ApplyOpenAIReasoningEffortPolicyFromContext(ctx, responsesBody)
		require.NoError(t, err)
		require.False(t, changed)
		require.Equal(t, "medium", gjson.GetBytes(updated, "reasoning.effort").String())
	})
}

func TestOpenAIGatewayService_OAuthPassthrough_CompactFallbackToGPT63EnforcesPersistentCeiling(t *testing.T) {
	gin.SetMode(gin.TestMode)

	newTestAccount := func() *Account {
		return &Account{
			ID:          44,
			Name:        "openai-oauth-compact-gpt63-ceiling",
			Platform:    PlatformOpenAI,
			Type:        AccountTypeOAuth,
			Concurrency: 1,
			Credentials: map[string]any{
				"access_token":       "oauth-token",
				"chatgpt_account_id": "chatgpt-acc",
			},
			Extra:       map[string]any{"openai_passthrough": true},
			Status:      StatusActive,
			Schedulable: true,
		}
	}

	t.Run("downgrades persistent effort and updates forward result when falling back to gpt-6.3-astra", func(t *testing.T) {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(nil))
		c.Request.Header.Set("User-Agent", "codex_cli_rs/0.177.3")
		c.Request.Header.Set("Content-Type", "application/json")
		MarkOpenAINativeCompactionV2(c)

		failedSSE := "event: response.failed\n" +
			`data: {"type":"response.failed","response":{"id":"resp_fail","model":"gpt-6-astra","status":"failed","error":{"code":"model_not_found","message":"model not found"}}}` + "\n\n"
		succeededSSE := "event: response.completed\n" +
			`data: {"type":"response.completed","response":{"id":"resp_ok","model":"gpt-6.3-astra","status":"completed","output":[],"usage":{"input_tokens":8,"output_tokens":3}}}` + "\n\n"
		upstream := &httpUpstreamRecorder{responses: []*http.Response{
			{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}, "x-request-id": []string{"rid_fail"}},
				Body:       io.NopCloser(strings.NewReader(failedSSE)),
			},
			{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}, "x-request-id": []string{"rid_ok"}},
				Body:       io.NopCloser(strings.NewReader(succeededSSE)),
			},
		}}

		svc := &OpenAIGatewayService{
			cfg:          &config.Config{Gateway: config.GatewayConfig{OpenAICompactModel: "gpt-6.3-astra"}},
			httpUpstream: upstream,
		}
		ctx := WithOpenAIReasoningEffortPolicy(context.Background(), "high", nil, ReasoningEffortOverLimitDowngrade)
		body := []byte(`{"model":"gpt-6-astra","stream":true,"instructions":"compact","reasoning":{"effort":"disabled"},"input":[{"type":"compaction_trigger"}]}`)

		result, err := svc.Forward(ctx, c, newTestAccount(), body)
		require.NoError(t, err)
		require.NotNil(t, result)
		require.Len(t, upstream.bodies, 2)
		require.Equal(t, "gpt-6.3-astra", gjson.GetBytes(upstream.bodies[1], "model").String())
		require.Equal(t, "high", gjson.GetBytes(upstream.bodies[1], "reasoning.effort").String())
		require.NotNil(t, result.ReasoningEffort)
		require.Equal(t, "high", *result.ReasoningEffort)
	})

	t.Run("denies persistent effort before retrying when over_limit is deny", func(t *testing.T) {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(nil))
		c.Request.Header.Set("User-Agent", "codex_cli_rs/0.177.3")
		c.Request.Header.Set("Content-Type", "application/json")
		MarkOpenAINativeCompactionV2(c)

		upstream := &httpUpstreamRecorder{responses: []*http.Response{
			{
				StatusCode: http.StatusBadRequest,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"error":{"code":"model_not_found","message":"model not found"}}`)),
			},
		}}

		svc := &OpenAIGatewayService{
			cfg:          &config.Config{Gateway: config.GatewayConfig{OpenAICompactModel: "gpt-6.3-astra"}},
			httpUpstream: upstream,
		}
		ctx := WithOpenAIReasoningEffortPolicy(context.Background(), "high", nil, ReasoningEffortOverLimitDeny)
		body := []byte(`{"model":"gpt-6-astra","stream":true,"instructions":"compact","reasoning":{"effort":"disabled"},"input":[{"type":"compaction_trigger"}]}`)

		result, err := svc.Forward(ctx, c, newTestAccount(), body)
		require.Nil(t, result)
		require.Error(t, err)
		require.True(t, IsReasoningEffortPolicyDenied(err))
		require.Len(t, upstream.bodies, 1)
		require.Equal(t, http.StatusForbidden, rec.Code)
	})

	t.Run("denies persistent effort on SSE fallback without leaking text/event-stream header", func(t *testing.T) {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(nil))
		c.Request.Header.Set("User-Agent", "codex_cli_rs/0.177.3")
		c.Request.Header.Set("Content-Type", "application/json")
		MarkOpenAINativeCompactionV2(c)

		failedSSE := "event: response.failed\n" +
			`data: {"type":"response.failed","response":{"id":"resp_fail","model":"gpt-6-astra","status":"failed","error":{"code":"model_not_found","message":"model not found"}}}` + "\n\n"
		upstream := &httpUpstreamRecorder{responses: []*http.Response{
			{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}, "x-request-id": []string{"rid_fail"}},
				Body:       io.NopCloser(strings.NewReader(failedSSE)),
			},
		}}

		svc := &OpenAIGatewayService{
			cfg:          &config.Config{Gateway: config.GatewayConfig{OpenAICompactModel: "gpt-6.3-astra"}},
			httpUpstream: upstream,
		}
		ctx := WithOpenAIReasoningEffortPolicy(context.Background(), "high", nil, ReasoningEffortOverLimitDeny)
		body := []byte(`{"model":"gpt-6-astra","stream":true,"instructions":"compact","reasoning":{"effort":"disabled"},"input":[{"type":"compaction_trigger"}]}`)

		result, err := svc.Forward(ctx, c, newTestAccount(), body)
		require.Nil(t, result)
		require.Error(t, err)
		require.True(t, IsReasoningEffortPolicyDenied(err))
		require.Len(t, upstream.bodies, 1)
		require.Equal(t, http.StatusForbidden, rec.Code)
		require.Contains(t, rec.Header().Get("Content-Type"), "application/json")
		require.NotContains(t, rec.Header().Get("Content-Type"), "text/event-stream")
	})
}
