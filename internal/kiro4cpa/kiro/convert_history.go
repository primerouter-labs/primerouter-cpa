package kiro

import (
	"encoding/json"
	"errors"
	"strings"
)

// Consecutive messages of the same role form one turn. Each result can only
// answer a call from the immediately preceding assistant turn.
func buildTurns(req claudeRequest, messages []claudeMessage, prefix, modelID string, toolNames map[string]string, declared map[string]bool) ([]historyEntry, *userInputMessage, error) {
	var history []historyEntry
	if lead := leadingInstructions(req.systemText(), prefix); lead != "" {
		history = append(history,
			historyEntry{UserInputMessage: &userInputMessage{Content: lead, ModelID: modelID, Origin: "AI_EDITOR"}},
			historyEntry{AssistantResponseMessage: &assistantMessage{Content: "I will follow these instructions."}},
		)
	}
	var previous *assistantMessage
	for len(messages) > 0 {
		role := messages[0].Role
		n := 1
		for n < len(messages) && messages[n].Role == role {
			n++
		}
		run := messages[:n]
		messages = messages[n:]
		switch role {
		case "assistant":
			previous = mergeAssistants(run, toolNames)
			history = append(history, historyEntry{AssistantResponseMessage: previous})
		case "user":
			var active map[string]bool // historical references may outlive their schema
			if len(messages) == 0 {
				active = declared
			}
			user, err := mergeUsers(run, modelID, previous, toolNames, active)
			if err != nil {
				return nil, nil, err
			}
			if len(messages) == 0 {
				return history, user, nil
			}
			history = append(history, historyEntry{UserInputMessage: user})
			previous = nil
		default:
			return nil, nil, errors.New("messages must have user or assistant roles")
		}
	}
	return nil, nil, errNoMessages
}

func leadingInstructions(system, prefix string) string {
	if system == "" {
		return prefix
	}
	if prefix != "" && !hasThinkingTags(system) {
		return prefix + "\n" + system
	}
	return system
}

func mergeUsers(messages []claudeMessage, modelID string, previous *assistantMessage, toolNames map[string]string, active map[string]bool) (*userInputMessage, error) {
	var texts []string
	msg := &userInputMessage{ModelID: modelID, Origin: "AI_EDITOR"}
	answered := make(map[string]bool)
	if previous != nil {
		for _, use := range previous.ToolUses {
			answered[use.ToolUseID] = false
		}
	}
	for _, m := range messages {
		text, err := appendUserContent(msg, m.Content, answered, toolNames, active)
		if err != nil {
			return nil, err
		}
		if text != "" {
			texts = append(texts, text)
		}
	}
	if previous != nil {
		keep := previous.ToolUses[:0]
		wireIDs := make(map[string]bool)
		for _, use := range previous.ToolUses {
			if answered[use.ToolUseID] {
				delete(answered, use.ToolUseID)
				use.ToolUseID = historyToolID(use.ToolUseID)
				if wireIDs[use.ToolUseID] {
					return nil, errors.New("ambiguous tool IDs after mapping")
				}
				wireIDs[use.ToolUseID] = true
				keep = append(keep, use)
			}
		}
		previous.ToolUses = keep
	}
	msg.Content = strings.Join(texts, "\n")
	return msg, nil
}

func mergeAssistants(messages []claudeMessage, toolNames map[string]string) *assistantMessage {
	var parts []string
	var uses []kiroToolUse
	for _, m := range messages {
		a := convertAssistant(m, toolNames)
		if strings.TrimSpace(a.Content) != "" {
			parts = append(parts, a.Content)
		}
		uses = append(uses, a.ToolUses...)
	}
	// Keep content present but empty: GPT can echo a space placeholder before tool calls.
	return &assistantMessage{Content: strings.Join(parts, "\n\n"), ToolUses: uses, ReasoningContent: selectHistoryReasoning(messages)}
}

// Reasoning never becomes answer text; the merged turn carries its union separately.
func convertAssistant(m claudeMessage, toolNames map[string]string) assistantMessage {
	var text strings.Builder
	var uses []kiroToolUse
	for _, b := range blocks(m.Content) {
		switch b.Type {
		case "text":
			text.WriteString(b.Text)
		case "tool_use":
			if b.ID == nil || b.Name == "" {
				continue
			}
			input := b.Input
			if len(input) == 0 || string(input) == "null" {
				input = json.RawMessage(`{}`)
			}
			// Match the next user turn by its original ID before rewriting the wire ID.
			uses = append(uses, kiroToolUse{ToolUseID: *b.ID, Name: mapToolName(b.Name, toolNames), Input: input})
		}
	}
	return assistantMessage{Content: text.String(), ToolUses: uses, ReasoningContent: selectHistoryReasoning([]claudeMessage{m})}
}
