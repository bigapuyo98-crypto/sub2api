package service

import (
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/pkg/apicompat"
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
	})

	t.Run("normalizeOpenAIReasoningEffortForModel preserves max for 6.3+ and folds legacy 5.5", func(t *testing.T) {
		require.Equal(t, "max", normalizeOpenAIReasoningEffortForModel("max", "gpt-6.3-astra"))
		require.Equal(t, "max", normalizeOpenAIReasoningEffortForModel("max", "gpt-6.4-astra"))
		require.Equal(t, "max", normalizeOpenAIReasoningEffortForModel("max", "gpt-7-astra"))
		require.Equal(t, "xhigh", normalizeOpenAIReasoningEffortForModel("max", "gpt-5.5"))
	})
}
