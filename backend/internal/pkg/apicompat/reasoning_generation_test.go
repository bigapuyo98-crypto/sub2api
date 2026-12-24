package apicompat

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

// GPT-5 and every later generation are reasoning-only: forwarding temperature or
// top_p makes the Responses API reject the request with "Unsupported parameter".
// The check is keyed on the generation number so a new family (gpt-6-astra and
// whatever follows) does not silently fall into the sampling branch.
func TestIsReasoningModelCoversLaterGenerations(t *testing.T) {
	for _, tc := range []struct {
		model string
		want  bool
	}{
		{"gpt-6-astra", true},
		{"gpt-6", true},
		{"gpt-7-whatever", true},
		{"gpt-6-sol", true},
		{"gpt-5.5", true},
		{"gpt-5.2", true},
		{"gpt-5", true},
		{"GPT-6-Astra", true},
		{"  gpt-6-astra  ", true},
		{"gpt-4o", false},
		{"gpt-4.1", false},
		{"gpt-image-1", false},
		{"gpt-audio", false},
		{"claude-opus-4-6", false},
		{"gemini-3.1-pro", false},
		{"", false},
	} {
		if got := isReasoningModel(tc.model); got != tc.want {
			t.Errorf("isReasoningModel(%q) = %v, want %v", tc.model, got, tc.want)
		}
	}
}

func TestOpenAIModelGeneration(t *testing.T) {
	for _, tc := range []struct {
		model     string
		wantMajor int
		wantOK    bool
	}{
		{"gpt-6-astra", 6, true},
		{"gpt-5.5", 5, true},
		{"gpt-4o", 4, true},
		{"gpt-10-future", 10, true},
		{"gpt-image-1", 0, false},
		{"claude-opus-4-6", 0, false},
		{"", 0, false},
	} {
		major, ok := openAIModelGeneration(tc.model)
		if major != tc.wantMajor || ok != tc.wantOK {
			t.Errorf("openAIModelGeneration(%q) = (%d, %v), want (%d, %v)",
				tc.model, major, ok, tc.wantMajor, tc.wantOK)
		}
	}
}

func TestAnthropicToResponses_TemperatureStrippedForGPT6Astra(t *testing.T) {
	temp := 0.7
	req := &AnthropicRequest{
		Model:       "gpt-6-astra",
		MaxTokens:   1024,
		Messages:    []AnthropicMessage{{Role: "user", Content: json.RawMessage(`"Hello"`)}},
		Temperature: &temp,
		TopP:        &temp,
	}

	resp, err := AnthropicToResponses(req)
	require.NoError(t, err)
	require.Nil(t, resp.Temperature, "gpt-6-astra is reasoning-only: temperature must be stripped")
	require.Nil(t, resp.TopP, "gpt-6-astra is reasoning-only: top_p must be stripped")
}

func TestAnthropicToResponses_PreservesMaxForGPT6OrLater(t *testing.T) {
	tests := []struct {
		name       string
		model      string
		thinking   *AnthropicThinking
		effort     string
		wantEffort string
	}{
		{name: "gpt-6-astra preserves max", model: "gpt-6-astra", effort: "max", wantEffort: "max"},
		{name: "gpt-6.3-astra preserves max", model: "gpt-6.3-astra", effort: "max", wantEffort: "max"},
		{name: "gpt-6.4-astra preserves max", model: "gpt-6.4-astra", effort: "max", wantEffort: "max"},
		{name: "gpt-7-sol preserves max", model: "openai/GPT-7-Sol", effort: "max", wantEffort: "max"},
		{name: "legacy gpt-5.5 maps max to xhigh", model: "gpt-5.5", effort: "max", wantEffort: "xhigh"},
		{name: "dedicated media gpt-6-image maps max to xhigh", model: "gpt-6-image", effort: "max", wantEffort: "xhigh"},
		{name: "disabled thinking still wins over max", model: "gpt-6.4-astra", thinking: &AnthropicThinking{Type: "disabled"}, effort: "max", wantEffort: "none"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req := &AnthropicRequest{
				Model:        tc.model,
				MaxTokens:    1024,
				Messages:     []AnthropicMessage{{Role: "user", Content: json.RawMessage(`"Hello"`)}},
				Thinking:     tc.thinking,
				OutputConfig: &AnthropicOutputConfig{Effort: tc.effort},
			}
			resp, err := AnthropicToResponses(req)
			require.NoError(t, err)
			require.NotNil(t, resp.Reasoning)
			require.Equal(t, tc.wantEffort, resp.Reasoning.Effort)
		})
	}
}
