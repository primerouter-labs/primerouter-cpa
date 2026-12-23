package models

import (
	"strconv"
	"strings"
	"unicode"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

const (
	ProviderName = "kiro"

	DefaultInputTokenLimit  = int64(200000)
	DefaultOutputTokenLimit = int64(8192)

	// Kiro passes the budget through <max_thinking_length>; the cap matches kiro.rs.
	MaxThinkingBudget = 24576
)

// UpstreamModel is one entry of Kiro's ListAvailableModels response.
type UpstreamModel struct {
	ModelID             string       `json:"modelId"`
	ModelName           string       `json:"modelName,omitempty"`
	Description         string       `json:"description,omitempty"`
	RateMultiplier      *float64     `json:"rateMultiplier,omitempty"`
	RateUnit            string       `json:"rateUnit,omitempty"`
	TokenLimits         *TokenLimits `json:"tokenLimits,omitempty"`
	SupportedInputTypes []string     `json:"supportedInputTypes,omitempty"`
	SupportedEfforts    []string     `json:"supportedEfforts,omitempty"`
}

type TokenLimits struct {
	MaxInputTokens  int64 `json:"maxInputTokens,omitempty"`
	MaxOutputTokens int64 `json:"maxOutputTokens,omitempty"`
}

// FallbackModels is the default Kiro model catalog.
var FallbackModels = []UpstreamModel{
	{ModelID: "auto"},
	{ModelID: "claude-sonnet-4"},
	{ModelID: "claude-sonnet-4-20250514"},
	{ModelID: "claude-sonnet-4.5"},
	{ModelID: "claude-sonnet-4-5"},
	{ModelID: "claude-sonnet-4-5-20250929"},
	{ModelID: "claude-sonnet-4.6"},
	{ModelID: "claude-sonnet-4-6"},
	{ModelID: "claude-opus-4"},
	{ModelID: "claude-opus-4-20250514"},
	{ModelID: "claude-opus-4.5"},
	{ModelID: "claude-opus-4-5"},
	{ModelID: "claude-opus-4-5-20251101"},
	{ModelID: "claude-opus-4.6"},
	{ModelID: "claude-opus-4-6"},
	{ModelID: "claude-haiku-4.5"},
	{ModelID: "claude-haiku-4-5"},
	{ModelID: "claude-haiku-4-5-20251001"},
	{ModelID: "claude-3.7-sonnet"},
	{ModelID: "claude-3-7-sonnet"},
	{ModelID: "claude-3-7-sonnet-20250219"},
	{ModelID: "claude-3-5-sonnet-20241022"},
	{ModelID: "deepseek-3.2"},
	{ModelID: "minimax-m2.5"},
	{ModelID: "minimax-m2.1"},
	{ModelID: "glm-5"},
	{ModelID: "qwen3-coder-next"},
}

func GetDefaultModelInfos() []pluginapi.ModelInfo {
	return ToModelInfos(FallbackModels)
}

// GetDefaultRegistryModels returns Kiro models formatted for CLIProxyAPI ModelRegistry,
// including standard Claude model aliases that kiroModelID maps to Kiro backend IDs.
func GetDefaultRegistryModels() []*registry.ModelInfo {
	out := ToRegistryModels(FallbackModels)
	seen := make(map[string]struct{}, len(out))
	for _, m := range out {
		seen[m.ID] = struct{}{}
	}
	for _, cm := range registry.GetClaudeModels() {
		if cm == nil || strings.TrimSpace(cm.ID) == "" {
			continue
		}
		if _, exists := seen[cm.ID]; exists {
			continue
		}
		clone := *cm
		clone.Type = ProviderName
		clone.OwnedBy = ProviderName
		out = append(out, &clone)
		seen[cm.ID] = struct{}{}
	}
	return out
}

// ToRegistryModels converts Kiro upstream models to CLIProxyAPI registry ModelInfo slices.
func ToRegistryModels(upstream []UpstreamModel) []*registry.ModelInfo {
	infos := ToModelInfos(upstream)
	out := make([]*registry.ModelInfo, 0, len(infos))
	for _, info := range infos {
		var thinking *registry.ThinkingSupport
		if info.Thinking != nil {
			thinking = &registry.ThinkingSupport{
				Min:            info.Thinking.Min,
				Max:            info.Thinking.Max,
				ZeroAllowed:    info.Thinking.ZeroAllowed,
				DynamicAllowed: info.Thinking.DynamicAllowed,
				Levels:         append([]string(nil), info.Thinking.Levels...),
			}
		}
		out = append(out, &registry.ModelInfo{
			ID:                         info.ID,
			Object:                     info.Object,
			OwnedBy:                    ProviderName,
			Type:                       ProviderName,
			DisplayName:                info.DisplayName,
			Description:                info.Description,
			ContextLength:              int(info.ContextLength),
			MaxCompletionTokens:        int(info.MaxCompletionTokens),
			SupportedGenerationMethods: append([]string(nil), info.SupportedGenerationMethods...),
			Thinking:                   thinking,
			UserDefined:                info.UserDefined,
		})
	}
	return out
}

func ToModelInfos(upstream []UpstreamModel) []pluginapi.ModelInfo {
	out := make([]pluginapi.ModelInfo, 0, len(upstream))
	for _, m := range upstream {
		if id := strings.TrimSpace(m.ModelID); id != "" {
			out = append(out, modelInfo(id, m))
		}
	}
	return out
}

func modelInfo(id string, m UpstreamModel) pluginapi.ModelInfo {
	in, outLimit := DefaultInputTokenLimit, DefaultOutputTokenLimit
	if m.TokenLimits != nil {
		if m.TokenLimits.MaxInputTokens > 0 {
			in = m.TokenLimits.MaxInputTokens
		}
		if m.TokenLimits.MaxOutputTokens > 0 {
			outLimit = m.TokenLimits.MaxOutputTokens
		}
	}
	isClaude := strings.HasPrefix(id, "claude-")
	display := m.ModelName
	if display == "" {
		display = id
	}
	return pluginapi.ModelInfo{
		ID:                         id,
		Object:                     "model",
		OwnedBy:                    ProviderName,
		Type:                       ProviderName,
		Name:                       id,
		DisplayName:                display,
		Description:                m.descriptionWithRate(),
		InputTokenLimit:            in,
		OutputTokenLimit:           outLimit,
		ContextLength:              in,
		MaxCompletionTokens:        outLimit,
		SupportedGenerationMethods: []string{"generateContent", "chat"},
		SupportedInputModalities:   inputModalities(m.SupportedInputTypes),
		SupportedOutputModalities:  []string{"text"},
		Thinking:                   thinkingSupport(isClaude, m.SupportedEfforts),
		UserDefined:                true,
	}
}

func (m UpstreamModel) descriptionWithRate() string {
	if m.RateMultiplier == nil || *m.RateMultiplier < 0 {
		return m.Description
	}
	rate := strconv.FormatFloat(*m.RateMultiplier, 'g', -1, 64) + "×"
	if unit := RateUnit(m.RateUnit); unit != "" {
		rate += " " + unit
	}
	if m.Description == "" {
		return rate
	}
	return m.Description + " · " + rate
}

func RateUnit(unit string) string {
	unit = strings.TrimSpace(unit)
	if len(unit) > 64 || strings.IndexFunc(unit, unicode.IsControl) >= 0 {
		return ""
	}
	return unit
}

func inputModalities(supported []string) []string {
	out := []string{"text"}
	for _, t := range supported {
		if strings.EqualFold(t, "IMAGE") {
			return append(out, "image")
		}
	}
	return out
}

func thinkingSupport(enabled bool, levels []string) *pluginapi.ThinkingSupport {
	if !enabled {
		return nil
	}
	return &pluginapi.ThinkingSupport{
		Min:            1,
		Max:            MaxThinkingBudget,
		ZeroAllowed:    true,
		DynamicAllowed: true,
		Levels:         levels,
	}
}
