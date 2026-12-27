package state

import (
	"encoding/json"

	"codex_go/rollout"
)

// threadHistoryPromptItem reports whether one projected item opens its turn as
// the delivered prompt (Rust #67995 thread_history.rs): a user message always
// does, and a function-call output does when it carries a delegated, scheduled,
// or automation prompt envelope.
func threadHistoryPromptItem(itemType string, payload []byte) (isPrompt bool, isUserMessage bool) {
	switch itemType {
	case "userMessage":
		return true, true
	case "":
		// Legacy rows keep the typed payload only in JSON.
		var probe struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(payload, &probe) == nil && probe.Type == "userMessage" {
			return true, true
		}
	}
	if itemType != "functionCallOutput" && itemType != "function_call_output" && itemType != "" {
		return false, false
	}
	var value struct {
		Type         string          `json:"type"`
		Kind         json.RawMessage `json:"kind"`
		Namespace    string          `json:"namespace"`
		Name         string          `json:"name"`
		Output       json.RawMessage `json:"output"`
		IsSteer      bool            `json:"isSteer"`
		IsSteerSnake bool            `json:"is_steer"`
	}
	if json.Unmarshal(payload, &value) != nil {
		return false, false
	}
	if value.Type != "functionCallOutput" && value.Type != "function_call_output" {
		return false, false
	}
	// A delivery to an active turn is never the turn's opening prompt.
	if value.IsSteer || value.IsSteerSnake {
		return false, false
	}
	kind := ""
	if len(value.Kind) > 0 && string(value.Kind) != "null" {
		if json.Unmarshal(value.Kind, &kind) != nil {
			return false, false
		}
	}
	output := value.Output
	var text string
	if json.Unmarshal(output, &text) != nil {
		return false, false
	}
	return rollout.IsDeliveredPromptWithKind(kind, value.Namespace, value.Name, text), false
}

// threadHistoryContextCompactionItem reports whether a stored row is a context
// compaction marker, which is allowed to precede a delivered prompt.
func threadHistoryContextCompactionItem(itemType string, payload []byte) bool {
	if itemType == "contextCompaction" || itemType == "context_compaction" {
		return true
	}
	if itemType != "" {
		return false
	}
	var probe struct {
		Type string `json:"type"`
	}
	return json.Unmarshal(payload, &probe) == nil &&
		(probe.Type == "contextCompaction" || probe.Type == "context_compaction")
}
