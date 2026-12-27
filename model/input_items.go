package model

import "strings"

func UserMessageInputItem(text string) any {
	return MessageInputItem("user", text)
}

// UserMessageInputItemWithID builds a user message while keeping its
// Responses item id (Rust #57538/#70194). An empty id behaves like
// UserMessageInputItem.
func UserMessageInputItemWithID(text string, id string) any {
	item := MessageInputItem("user", text)
	if item == nil || strings.TrimSpace(id) == "" {
		return item
	}
	item.(map[string]any)["id"] = strings.TrimSpace(id)
	return item
}

func DeveloperMessageInputItem(text string) any {
	return MessageInputItem("developer", text)
}

func MessageInputItem(role string, text string) any {
	text = strings.TrimSpace(text)
	role = strings.TrimSpace(role)
	if text == "" || role == "" {
		return nil
	}
	return map[string]any{
		"type": "message",
		"role": role,
		"content": []map[string]any{{
			"type": "input_text",
			"text": text,
		}},
	}
}
