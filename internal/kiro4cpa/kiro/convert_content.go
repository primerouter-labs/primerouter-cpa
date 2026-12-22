package kiro

import (
	"encoding/json"
	"fmt"
	"strings"
)

func appendUserContent(msg *userInputMessage, raw json.RawMessage, answered map[string]bool, toolNames map[string]string, active map[string]bool) (string, error) {
	var texts []string
	for _, b := range blocks(raw) {
		switch b.Type {
		case "text":
			texts = append(texts, b.Text)
		case "image":
			if img, ok := toKiroImage(b.Source); ok {
				msg.Images = append(msg.Images, img)
			}
		case "tool_result":
			if b.ToolUseID == nil {
				continue
			}
			id := *b.ToolUseID
			if done, called := answered[id]; !called || done {
				continue // discard orphaned/duplicate images along with their result
			}
			content, err := toolResultContent(b.Content, &msg.Images, toolNames, active)
			if err != nil {
				return "", err
			}
			status := "success"
			if b.IsError {
				status = "error"
			}
			if msg.UserInputMessageContext == nil {
				msg.UserInputMessageContext = &inputContext{}
			}
			ctx := msg.UserInputMessageContext
			ctx.ToolResults = append(ctx.ToolResults, kiroToolResult{ToolUseID: historyToolID(id), Content: content, Status: status})
			answered[id] = true
		}
	}
	return strings.Join(texts, "\n"), nil
}

func toolResultContent(raw json.RawMessage, images *[]kiroImage, toolNames map[string]string, active map[string]bool) ([]toolResultBlock, error) {
	textBlock := func(text string) toolResultBlock {
		value, _ := json.Marshal(text)
		return toolResultBlock{"text": value}
	}
	var items []json.RawMessage
	if len(raw) == 0 || json.Unmarshal(raw, &items) != nil {
		var text string
		if len(raw) > 0 && json.Unmarshal(raw, &text) != nil {
			text = string(raw)
		}
		return []toolResultBlock{textBlock(text)}, nil
	}
	var result []toolResultBlock
	var texts []string
	flush := func() {
		if len(texts) > 0 {
			result = append(result, textBlock(strings.Join(texts, "\n")))
			texts = nil
		}
	}
	for _, item := range items {
		var block claudeBlock
		if json.Unmarshal(item, &block) != nil {
			continue
		}
		switch block.Type {
		case "text", "":
			texts = append(texts, block.Text)
		case "image":
			if img, ok := toKiroImage(block.Source); ok {
				*images = append(*images, img)
				texts = append(texts, fmt.Sprintf("[image #%d attached to this message]", len(*images)))
			}
		case "tool_reference":
			var ref toolResultBlock
			var name string
			if err := json.Unmarshal(item, &ref); err != nil || json.Unmarshal(ref["tool_name"], &name) != nil || strings.TrimSpace(name) == "" {
				return nil, fmt.Errorf("tool_reference requires a non-empty tool_name")
			}
			mapped := mapToolName(name, toolNames)
			if active != nil && !active[mapped] {
				return nil, fmt.Errorf("tool_reference %q has no matching tool definition", name)
			}
			ref["tool_name"], _ = json.Marshal(mapped)
			flush()
			result = append(result, ref)
		}
	}
	flush()
	if len(result) == 0 {
		result = append(result, textBlock(""))
	}
	return result, nil
}

func toKiroImage(src *struct {
	MediaType string `json:"media_type"`
	Data      string `json:"data"`
}) (kiroImage, bool) {
	if src == nil || src.Data == "" {
		return kiroImage{}, false
	}
	format, ok := map[string]string{
		"image/jpeg": "jpeg", "image/png": "png", "image/gif": "gif", "image/webp": "webp",
	}[src.MediaType]
	if !ok {
		return kiroImage{}, false
	}
	img := kiroImage{Format: format}
	img.Source.Bytes = src.Data
	return img, true
}
