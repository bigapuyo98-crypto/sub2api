//go:build unit

package service

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestGeminiReasoningEffortReadsOnlyExplicitLevel(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
		want string
	}{
		{"minimal", `{"generationConfig":{"thinkingConfig":{"thinkingLevel":"MINIMAL"}}}`, "minimal"},
		{"low", `{"generationConfig":{"thinkingConfig":{"thinkingLevel":"LOW"}}}`, "low"},
		{"medium", `{"generationConfig":{"thinkingConfig":{"thinkingLevel":"MEDIUM"}}}`, "medium"},
		{"carbon_high", `{"generationConfig":{"thinkingConfig":{"thinkingLevel":"HIGH"}}}`, "high"},
		{"uppercase", `{"generationConfig":{"thinkingConfig":{"thinkingLevel":"XHIGH"}}}`, "xhigh"},
		{"lowercase", `{"generationConfig":{"thinkingConfig":{"thinkingLevel":"xhigh"}}}`, "xhigh"},
		{"snake_case", `{"generation_config":{"thinking_config":{"thinking_level":" xHiGh "}}}`, "xhigh"},
		{"snake_case_nested", `{"generationConfig":{"thinking_config":{"thinking_level":"XHIGH"}}}`, "xhigh"},
		{"snake_case_level", `{"generationConfig":{"thinkingConfig":{"thinking_level":"XHIGH"}}}`, "xhigh"},
		{"camel_case_config_wins", `{"generationConfig":{},"generation_config":{"thinking_config":{"thinking_level":"XHIGH"}}}`, ""},
		{"camel_case_thinking_wins", `{"generationConfig":{"thinkingConfig":{},"thinking_config":{"thinking_level":"XHIGH"}}}`, ""},
		{"camel_case_level_wins", `{"generationConfig":{"thinkingConfig":{"thinkingLevel":"LOW","thinking_level":"XHIGH"}}}`, "low"},
		{"unknown", `{"generationConfig":{"thinkingConfig":{"thinkingLevel":"MAX"}}}`, ""},
		{"unspecified", `{"generationConfig":{"thinkingConfig":{"thinkingLevel":"THINKING_LEVEL_UNSPECIFIED"}}}`, ""},
		{"budget_only", `{"generationConfig":{"thinkingConfig":{"thinkingBudget":24576}}}`, ""},
		{"empty", `{"generationConfig":{"thinkingConfig":{"thinkingLevel":"   "}}}`, ""},
		{"omitted", `{}`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := extractGeminiReasoningEffortFromBody([]byte(tc.body))
			if tc.want == "" {
				require.Nil(t, got)
				return
			}
			require.NotNil(t, got)
			require.Equal(t, tc.want, *got)
		})
	}
}
