package kiro

import (
	"slices"
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/kiro4cpa/models"
)

var claudeEffortOrder = []string{"low", "medium", "high", "xhigh", "max"}

// An absent or malformed optional schema must not discard the model list.
func schemaEfforts(schema any) []string {
	for _, key := range []string{"properties", "output_config", "properties", "effort", "enum"} {
		obj, _ := schema.(map[string]any)
		schema = obj[key]
	}
	values, _ := schema.([]any)
	var levels []string
	for _, value := range values {
		level, _ := value.(string)
		if slices.Contains(claudeEffortOrder, level) && !slices.Contains(levels, level) {
			levels = append(levels, level)
		}
	}
	return levels
}

// Prefer the closest supported level at or below the request. If the request
// is below every advertised level, use the lowest available one.
func supportedEffort(effort string, levels []string) string {
	target := slices.Index(claudeEffortOrder, effort)
	best := ""
	for rank, level := range claudeEffortOrder {
		if slices.Contains(levels, level) {
			best = level
		}
		if best != "" && rank >= target {
			break
		}
	}
	return best
}

func usesGPTReasoning(model string) bool {
	switch strings.ToLower(model) {
	case "gpt-5.6-sol", "gpt-5.6-terra", "gpt-5.6-luna":
		return true
	}
	return false
}

// Static capabilities follow kiro.rs v0.9.9 when no usable schema is available.
func supportsNativeReasoning(model string) bool {
	model = strings.ToLower(model)
	if usesGPTReasoning(model) || model == "grok-4.7" {
		return true
	}
	switch model {
	case "claude-opus-4.6", "claude-opus-4.7", "claude-opus-4.8", "claude-sonnet-4.6":
		return true
	}
	for _, family := range []string{"claude-fable-5", "claude-mythos-5", "claude-sonnet-5", "claude-opus-5", "claude-haiku-5", "claude-5"} {
		if model == family || strings.HasPrefix(model, family+".") || strings.HasPrefix(model, family+"-") {
			return true
		}
	}
	return false
}

func reasoningEffort(req claudeRequest, model string, levels []string) string {
	effort := ""
	if req.OutputConfig != nil {
		effort = strings.ToLower(strings.TrimSpace(req.OutputConfig.Effort))
	}
	if effort == "" {
		budget := defaultThinkingBudget
		if req.Thinking != nil && req.Thinking.BudgetTokens > 0 {
			budget = min(req.Thinking.BudgetTokens, models.MaxThinkingBudget)
		}
		switch {
		case budget <= 4000:
			effort = "low"
		case budget <= 16000:
			effort = "medium"
		default:
			effort = "high"
		}
	}
	switch effort {
	case "minimal":
		effort = "low"
	case "x-high", "x_high":
		effort = "xhigh"
	case "none":
		if !usesGPTReasoning(model) {
			effort = "high"
		}
	case "low", "medium", "high", "xhigh", "max":
	default:
		effort = "high"
	}
	if len(levels) > 0 {
		if selected := supportedEffort(effort, levels); selected != "" {
			return selected
		}
	}
	if effort == "xhigh" {
		switch strings.ToLower(model) {
		case "claude-opus-4.6", "claude-sonnet-4.6", "claude-opus-4.5", "claude-sonnet-4.5", "claude-haiku-4.5":
			effort = "high"
		}
	}
	if effort == "max" && strings.EqualFold(model, "grok-4.7") {
		effort = "xhigh"
	}
	return effort
}

func nativeReasoningFields(req claudeRequest, model string, suffixThinking bool, fields map[string]any) *additionalModelRequestFields {
	if req.Thinking != nil && req.Thinking.Type == "disabled" {
		return nil
	}
	if !thinkingEnabled(req, suffixThinking) && (req.OutputConfig == nil || strings.TrimSpace(req.OutputConfig.Effort) == "") {
		return nil
	}
	// Opus 4.6 accepts the native field only for explicitly adaptive requests.
	if strings.EqualFold(model, "claude-opus-4.6") && (req.Thinking == nil || req.Thinking.Type != "adaptive") {
		return nil
	}
	levels := catalogEfforts(fields, model)
	if len(levels) == 0 && !supportsNativeReasoning(model) {
		return nil
	}
	config := &reasoningConfig{Effort: reasoningEffort(req, model, levels)}
	if usesGPTReasoning(model) || strings.EqualFold(model, "grok-4.7") {
		return &additionalModelRequestFields{Reasoning: config}
	}
	return &additionalModelRequestFields{OutputConfig: config}
}
