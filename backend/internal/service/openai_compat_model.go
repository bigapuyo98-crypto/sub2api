package service

import (
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/pkg/apicompat"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
)

func isOpenAIGPT6EffortSuffix(suffix string) bool {
	switch suffix {
	case "none", "minimal", "low", "medium", "high", "xhigh", "max":
		return true
	default:
		return false
	}
}

func splitGPT6CompatSuffix(model string) (base string, effort string, stripped bool) {
	if !openai.IsGPT6OrLaterGeneration(model) {
		return "", "", false
	}
	canonical := openai.CanonicalizeOpenAIModelAliasSpelling(model)
	if trimmedBase, ok := strings.CutSuffix(canonical, "-openai-compact"); ok && openai.IsGPT6OrLaterGeneration(trimmedBase) {
		return trimmedBase, "", true
	}
	if idx := strings.LastIndexByte(canonical, '-'); idx > 0 {
		trimmedBase := canonical[:idx]
		suffix := canonical[idx+1:]
		if isOpenAIGPT6EffortSuffix(suffix) && openai.IsGPT6OrLaterGeneration(trimmedBase) {
			return trimmedBase, suffix, true
		}
	}
	return "", "", false
}

func normalizeKnownGPT6CompatModel(model string) (string, bool) {
	if !openai.IsGPT6OrLaterGeneration(model) {
		return "", false
	}
	if base, _, stripped := splitGPT6CompatSuffix(model); stripped {
		return base, true
	}
	if openai.GPT63ModelID(model) != "" || openai.GPT62ModelID(model) != "" ||
		openai.IsGPT61TerraModelSpelling(model) || openai.IsGPT61SolModelSpelling(model) {
		return openai.CanonicalizeOpenAIModelAliasSpelling(model), true
	}
	return "", false
}

// extractOpenAICompatModelExplicitEffort 返回客户端在模型名后缀中显式指定的推理强度（如 gpt-6-astra-max、gpt-5.4-xhigh）。
func extractOpenAICompatModelExplicitEffort(model string) string {
	if _, effort, stripped := splitGPT6CompatSuffix(model); stripped && effort != "" {
		return effort
	}
	_, derivedEffort, ok := splitOpenAICompatReasoningModel(model)
	if ok {
		return openAIReasoningEffortToClaudeOutputEffort(derivedEffort)
	}
	return ""
}

func NormalizeOpenAICompatRequestedModel(model string) string {
	if normalized, ok := normalizeKnownGPT6CompatModel(model); ok {
		return normalized
	}
	trimmed := strings.TrimSpace(model)
	if trimmed == "" {
		return ""
	}

	normalized, _, ok := splitOpenAICompatReasoningModel(trimmed)
	if !ok || normalized == "" {
		return trimmed
	}
	return normalized
}

func applyOpenAICompatModelNormalization(req *apicompat.AnthropicRequest) {
	if req == nil {
		return
	}
	if baseModel, effort, stripped := splitGPT6CompatSuffix(req.Model); stripped {
		req.Model = baseModel
		if effort != "" {
			if req.OutputConfig == nil {
				req.OutputConfig = &apicompat.AnthropicOutputConfig{}
			}
			if strings.TrimSpace(req.OutputConfig.Effort) == "" {
				req.OutputConfig.Effort = effort
			}
		}
		return
	}

	originalModel := strings.TrimSpace(req.Model)
	if originalModel == "" {
		return
	}

	normalizedModel, derivedEffort, hasReasoningSuffix := splitOpenAICompatReasoningModel(originalModel)
	if hasReasoningSuffix && normalizedModel != "" {
		req.Model = normalizedModel
	}

	if req.OutputConfig != nil && strings.TrimSpace(req.OutputConfig.Effort) != "" {
		return
	}

	claudeEffort := openAIReasoningEffortToClaudeOutputEffort(derivedEffort)
	if claudeEffort == "" {
		return
	}

	if req.OutputConfig == nil {
		req.OutputConfig = &apicompat.AnthropicOutputConfig{}
	}
	req.OutputConfig.Effort = claudeEffort
}

func splitOpenAICompatReasoningModel(model string) (normalizedModel string, reasoningEffort string, ok bool) {
	trimmed := strings.TrimSpace(model)
	if trimmed == "" {
		return "", "", false
	}

	modelID := trimmed
	if strings.Contains(modelID, "/") {
		parts := strings.Split(modelID, "/")
		modelID = parts[len(parts)-1]
	}
	modelID = strings.TrimSpace(modelID)
	if !strings.HasPrefix(strings.ToLower(modelID), "gpt-") {
		return trimmed, "", false
	}

	parts := strings.FieldsFunc(strings.ToLower(modelID), func(r rune) bool {
		switch r {
		case '-', '_', ' ':
			return true
		default:
			return false
		}
	})
	if len(parts) == 0 {
		return trimmed, "", false
	}

	last := strings.NewReplacer("-", "", "_", "", " ", "").Replace(parts[len(parts)-1])
	switch last {
	case "none", "minimal":
	case "low", "medium", "high":
		reasoningEffort = last
	case "xhigh", "extrahigh":
		reasoningEffort = "xhigh"
	default:
		return trimmed, "", false
	}

	return normalizeCodexModel(modelID), reasoningEffort, true
}

func openAIReasoningEffortToClaudeOutputEffort(effort string) string {
	switch strings.TrimSpace(effort) {
	case "low", "medium", "high":
		return effort
	case "xhigh":
		return "max"
	default:
		return ""
	}
}

// 协议转换后按最终上游模型恢复客户端显式指定的 max，旧模型继续使用 xhigh。
func openAICompatAnthropicReasoningEffort(req *apicompat.AnthropicRequest, upstreamModel, convertedEffort string) string {
	if convertedEffort == "none" {
		return convertedEffort
	}
	if req == nil || req.OutputConfig == nil || strings.TrimSpace(req.OutputConfig.Effort) == "" {
		// Without a client preference the bridge sends medium. DeepSeek's scale
		// is low/high/max and has no medium, so send DeepSeek's default instead.
		if convertedEffort == "medium" && isDeepSeekCodexModel(upstreamModel) {
			return deepSeekDefaultReasoningEffort
		}
		return convertedEffort
	}
	if !strings.EqualFold(strings.TrimSpace(req.OutputConfig.Effort), "max") {
		return convertedEffort
	}
	if normalized := normalizeOpenAIReasoningEffortForModel(req.OutputConfig.Effort, upstreamModel); normalized != "" {
		return normalized
	}
	return convertedEffort
}
