package kiro

import (
	"encoding/json"
	"strings"
)

// CPA translates requests to Claude before invoking the executor. Preserve the
// original OpenAI client's output policy independently of upstream prompting.
func (c *convertedRequest) applyClientReasoning(sourceFormat string, originalRequest []byte, stream bool) {
	if sourceFormat != "openai" && sourceFormat != "openai-response" {
		return
	}
	var client struct {
		ReasoningEffort string `json:"reasoning_effort"`
		Reasoning       struct {
			Effort string `json:"effort"`
		} `json:"reasoning"`
		Thinking struct {
			Type string `json:"type"`
		} `json:"thinking"`
	}
	if json.Unmarshal(originalRequest, &client) != nil {
		return // without the original request we cannot infer consent from its format
	}
	effort := client.ReasoningEffort
	if sourceFormat == "openai-response" {
		effort = client.Reasoning.Effort
	}
	if strings.EqualFold(strings.TrimSpace(effort), "none") || client.Thinking.Type == "disabled" {
		c.Thinking = false
		return
	}
	c.NativeStreamThinking = stream
}
