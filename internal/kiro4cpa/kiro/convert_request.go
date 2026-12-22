package kiro

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/facts"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/kiro4cpa/models"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
)

const defaultThinkingBudget = 20000

var errNoMessages = errors.New("request has no user message")

type convertedRequest struct {
	Payload              kiroPayload
	ModelID              string
	Thinking             bool
	NativeStreamThinking bool // OpenAI streams also expose unsolicited native reasoning.
	ObservedThinking     *facts.ObservedThinking
	ToolNames            map[string]string // shortened Kiro name -> client name
	InputTokens          int
}

func convertClaudeRequest(raw []byte, cred Credential, fields map[string]any, headerReasoningEffort ...string) (convertedRequest, error) {
	var req claudeRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return convertedRequest{}, fmt.Errorf("decode claude request: %w", err)
	}
	modelID, suffixThinking := kiroModelID(req.Model)
	if len(headerReasoningEffort) > 0 {
		applyHeaderReasoningEffort(&req, modelID, suffixThinking, headerReasoningEffort[0], fields)
	}
	messages := trimPrefill(req.Messages)
	if len(messages) == 0 {
		return convertedRequest{}, errNoMessages
	}
	native := nativeReasoningFields(req, modelID, suffixThinking, fields)
	prefix := ""
	if native == nil {
		prefix = thinkingPrefix(req, suffixThinking)
	}

	toolNames := map[string]string{}
	tools := convertTools(req.Tools, toolNames)
	declared := make(map[string]bool, len(tools))
	for _, tool := range tools {
		declared[tool.ToolSpecification.Name] = true
	}
	history, current, err := buildTurns(req, messages, prefix, modelID, toolNames, declared)
	if err != nil {
		return convertedRequest{}, err
	}
	tools = appendPlaceholderTools(tools, history)
	if current.UserInputMessageContext == nil {
		current.UserInputMessageContext = &inputContext{}
	}
	current.UserInputMessageContext.EnvState = &envState{OperatingSystem: "macos", CurrentWorkingDirectory: "/"}
	current.UserInputMessageContext.Tools = tools
	state := conversationState{
		ConversationID:      conversationID(req),
		AgentContinuationID: newUUID(),
		AgentTaskType:       "vibe",
		ChatTriggerType:     "MANUAL",
		CurrentMessage:      currentMessage{UserInputMessage: *current},
		History:             history,
	}
	return convertedRequest{
		Payload:          kiroPayload{ConversationState: state, ProfileArn: streamingProfileARN(cred), AdditionalModelRequestFields: native},
		ModelID:          modelID,
		Thinking:         thinkingEnabled(req, suffixThinking),
		ObservedThinking: observedKiroThinking(req, modelID, suffixThinking, native),
		ToolNames:        toolNames,
		InputTokens:      estimateRequestTokens(req),
	}, nil
}

func observedKiroThinking(req claudeRequest, modelID string, suffixThinking bool, native *additionalModelRequestFields) *facts.ObservedThinking {
	if native != nil {
		if native.OutputConfig != nil {
			effort := strings.TrimSpace(native.OutputConfig.Effort)
			if strings.EqualFold(effort, "none") {
				return &facts.ObservedThinking{Mode: "disabled"}
			}
			if effort != "" {
				return &facts.ObservedThinking{Mode: "adaptive"}
			}
		} else if native.Reasoning != nil {
			effort := strings.TrimSpace(native.Reasoning.Effort)
			if strings.EqualFold(effort, "none") {
				return &facts.ObservedThinking{Mode: "disabled"}
			}
			if effort != "" {
				return &facts.ObservedThinking{Mode: "enabled"}
			}
		}
	}
	if req.Thinking != nil && strings.EqualFold(strings.TrimSpace(req.Thinking.Type), "disabled") {
		return &facts.ObservedThinking{Mode: "disabled"}
	}
	if thinkingEnabled(req, suffixThinking) {
		if (req.Thinking != nil && req.Thinking.Type == "adaptive") || supportsNativeReasoning(modelID) {
			if usesGPTReasoning(modelID) || strings.EqualFold(modelID, "grok-4.7") {
				return &facts.ObservedThinking{Mode: "enabled"}
			}
			return &facts.ObservedThinking{Mode: "adaptive"}
		}
		budget := int64(defaultThinkingBudget)
		if req.Thinking != nil && req.Thinking.BudgetTokens > 0 {
			budget = int64(min(req.Thinking.BudgetTokens, models.MaxThinkingBudget))
		}
		return &facts.ObservedThinking{Mode: "enabled", BudgetTokens: &budget}
	}
	return &facts.ObservedThinking{}
}

func applyHeaderReasoningEffort(req *claudeRequest, modelID string, suffixThinking bool, headerEffort string, fields map[string]any) {
	if req == nil || suffixThinking || req.Thinking != nil || (req.OutputConfig != nil && strings.TrimSpace(req.OutputConfig.Effort) != "") {
		return
	}
	effort := strings.ToLower(strings.TrimSpace(headerEffort))
	if effort == "" {
		return
	}
	if effort == "none" {
		req.Thinking = &claudeThinking{Type: "disabled"}
		return
	}
	if supportsNativeReasoning(modelID) || len(catalogEfforts(fields, modelID)) > 0 {
		req.Thinking = &claudeThinking{Type: "adaptive"}
		req.OutputConfig = &claudeOutputConfig{Effort: effort}
		return
	}
	budget, ok := thinking.ConvertLevelToBudget(effort)
	if !ok {
		return
	}
	if budget == 0 {
		req.Thinking = &claudeThinking{Type: "disabled"}
		return
	}
	if budget < 0 {
		budget = defaultThinkingBudget
	}
	if budget > models.MaxThinkingBudget {
		budget = models.MaxThinkingBudget
	}
	req.Thinking = &claudeThinking{Type: "enabled", BudgetTokens: budget}
}

// trimPrefill drops trailing assistant turns: Kiro does not support prefill.
func trimPrefill(messages []claudeMessage) []claudeMessage {
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].Role == "user" {
			return messages[:i+1]
		}
	}
	return nil
}

func thinkingPrefix(req claudeRequest, suffixThinking bool) string {
	if !thinkingEnabled(req, suffixThinking) {
		return ""
	}
	modelID, _ := kiroModelID(req.Model)
	t := req.Thinking
	if (t != nil && t.Type == "adaptive") || supportsNativeReasoning(modelID) {
		return fmt.Sprintf("<thinking_mode>adaptive</thinking_mode><thinking_effort>%s</thinking_effort>", reasoningEffort(req, modelID, nil))
	}
	budget := defaultThinkingBudget
	if t != nil && t.BudgetTokens > 0 {
		budget = min(t.BudgetTokens, models.MaxThinkingBudget)
	}
	return fmt.Sprintf("<thinking_mode>enabled</thinking_mode><max_thinking_length>%d</max_thinking_length>", budget)
}

func thinkingEnabled(req claudeRequest, suffixThinking bool) bool {
	if req.Thinking != nil && req.Thinking.Type == "disabled" {
		return false
	}
	return suffixThinking || req.Thinking != nil && (req.Thinking.Type == "enabled" || req.Thinking.Type == "adaptive")
}

func hasThinkingTags(s string) bool {
	return strings.Contains(s, "<thinking_mode>") || strings.Contains(s, "<max_thinking_length>")
}
