package kiro

import (
	"encoding/json"
	"strings"
)

// responseState keeps completion and usage semantics identical for both paths.
type responseState struct {
	usage                *TokenUsage
	rawMeteringEvents    []json.RawMessage
	rawMetadataEvent     json.RawMessage
	rawContextUsageEvent json.RawMessage
	stopReason           string
	nativeStop           string
	contextFull          bool
	streamErr            *StreamError
}

func (s *responseState) observe(ev Event) {
	switch {
	case ev.Metadata != nil:
		if ev.Metadata.TokenUsage != nil {
			s.usage = ev.Metadata.TokenUsage
			if len(ev.RawPayload) > 0 {
				s.rawMetadataEvent = ev.RawPayload
			}
		}
		if reason := strings.TrimSpace(ev.Metadata.StopReason); reason != "" {
			s.nativeStop = strings.ToUpper(reason)
			if s.nativeStop == "CONTENT_FILTERED" {
				s.stopReason = "refusal"
			}
		}
	case ev.Metering != nil:
		if len(ev.RawPayload) > 0 {
			s.rawMeteringEvents = append(s.rawMeteringEvents, ev.RawPayload)
		}
	case ev.ContextUsage != nil:
		s.contextFull = s.contextFull || ev.ContextUsage.ContextUsagePercentage >= 100
		if len(ev.RawPayload) > 0 {
			s.rawContextUsageEvent = ev.RawPayload
		}
	case ev.Err != nil:
		if ev.Err.Code == "ContentLengthExceededException" {
			if s.stopReason != "refusal" {
				s.stopReason = "max_tokens"
			}
		} else if s.streamErr == nil {
			s.streamErr = ev.Err
		}
	}
}

type kiroRawUsage struct {
	MeteringEvent     json.RawMessage   `json:"meteringEvent,omitempty"`
	MeteringEvents    []json.RawMessage `json:"meteringEvents,omitempty"`
	MetadataEvent     json.RawMessage   `json:"metadataEvent,omitempty"`
	ContextUsageEvent json.RawMessage   `json:"contextUsageEvent,omitempty"`
}

func (s *responseState) rawUsageJSON() json.RawMessage {
	if len(s.rawMeteringEvents) == 0 && len(s.rawMetadataEvent) == 0 {
		return nil
	}
	payload := kiroRawUsage{
		MetadataEvent:     s.rawMetadataEvent,
		ContextUsageEvent: s.rawContextUsageEvent,
	}
	if len(s.rawMeteringEvents) == 1 {
		payload.MeteringEvent = s.rawMeteringEvents[0]
	} else if len(s.rawMeteringEvents) > 1 {
		payload.MeteringEvents = s.rawMeteringEvents
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil
	}
	return json.RawMessage(raw)
}

func (s *responseState) completionReason(hasTools bool) string {
	if s.stopReason != "" {
		return s.stopReason
	}
	switch s.nativeStop {
	case "MAX_TOKENS", "MODEL_CONTEXT_WINDOW_EXCEEDED", "STOP_SEQUENCE":
		return strings.ToLower(s.nativeStop)
	case "":
		if s.contextFull {
			return "model_context_window_exceeded"
		}
	}
	if hasTools {
		return "tool_use"
	}
	return "end_turn"
}

func toolStreamError(message string) *StreamError {
	// Never include raw arguments: they can contain client secrets or file data.
	return &StreamError{Kind: "error", Code: "InvalidToolUse", Message: message}
}
