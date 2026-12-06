package agentboard

import (
	"encoding/json"
	"errors"
	"sort"

	"codex_go/utils"
)

// guardianEvidenceTruncationMarker is the placeholder a fitted field carries
// (Rust delivery::MARKER).
const guardianEvidenceTruncationMarker = "…[truncated]…"

// guardianTruncatedNotification delivers one original that cannot fit the
// reviewer's budget on its own: the board post is replaced by a notification
// that says the body was truncated and where to retrieve it, and the original
// is fitted into the bytes the notification leaves over (Rust #65351
// truncated_notification).
func guardianTruncatedNotification(source guardianRoutedOriginal, messageID string, policy utils.TruncationPolicy) (GuardianEvidenceItem, error) {
	body := map[string]any{
		"id":         source.ID,
		"message_id": messageID,
		"message":    "",
		"truncated":  true,
	}
	notification := map[string]any{"sources": []any{body}}
	// Replace the empty JSON string, including its two quotes.
	budget := policy.ByteBudget() - (guardianSerializedJSONBytes(notification) - 2)
	if budget < 0 {
		return GuardianEvidenceItem{}, errors.New("board notification metadata exceeds the model's tool-output budget")
	}
	fitted, err := guardianFitRecord(source.Original, budget)
	if err != nil {
		return GuardianEvidenceItem{}, err
	}
	body["message"] = fitted
	payload, err := json.Marshal(notification)
	if err != nil {
		return GuardianEvidenceItem{}, err
	}
	return GuardianEvidenceItem{
		Name:      GuardianEvidenceContextName,
		Namespace: GuardianEvidenceNamespace,
		Text:      utils.TruncateText(string(payload), policy),
	}, nil
}

// guardianFitRecord shortens the text fields of an oversized response item so
// the record fits the budget. Fields are trimmed in descending order of their
// serialized JSON size, because JSON escaping can make a shorter field consume
// more of the budget than a longer one (Rust #65352 fit_record).
func guardianFitRecord(original json.RawMessage, budget int) (any, error) {
	var record any
	if err := json.Unmarshal(original, &record); err == nil {
		if object, ok := record.(map[string]any); ok && object["type"] == "response_item" {
			bytes := guardianSerializedJSONBytes(object)
			fields := guardianTextFields(object["payload"])
			sort.SliceStable(fields, func(left int, right int) bool {
				return fields[left].size > fields[right].size
			})
			// Trimming the largest field first keeps the smaller parts intact.
			for _, field := range fields {
				if bytes <= budget {
					break
				}
				if field.size <= len(guardianEvidenceTruncationMarker)+2 {
					continue
				}
				target := field.size - (bytes - budget)
				if minimum := len(guardianEvidenceTruncationMarker) + 2; target < minimum {
					target = minimum
				}
				fitted, err := guardianFitText(field.text(), target)
				if err != nil {
					return nil, err
				}
				field.set(fitted)
				bytes -= field.size - guardianSerializedJSONBytes(fitted)
			}
			if bytes <= budget {
				return record, nil
			}
		}
	}
	// Fall back to an excerpt if there is too little trimmable text to fit.
	return guardianFitText(string(original), budget)
}

// guardianTextField points at one string inside a decoded response item so the
// fitted value can be written back (Rust text_fields' &mut String references).
type guardianTextField struct {
	container map[string]any
	key       string
	// size is the field's serialized JSON size before any trimming.
	size int
}

func (f guardianTextField) text() string {
	text, _ := f.container[f.key].(string)
	return text
}

func (f guardianTextField) set(value string) {
	f.container[f.key] = value
}

// guardianTextFields returns the trimmable text of one response item payload:
// message content parts, function-call arguments, custom tool inputs, and tool
// outputs (Rust text_fields).
func guardianTextFields(payload any) []guardianTextField {
	object, ok := payload.(map[string]any)
	if !ok {
		return nil
	}
	field := ""
	switch object["type"] {
	case "message":
		field = "content"
	case "function_call":
		field = "arguments"
	case "custom_tool_call":
		field = "input"
	case "function_call_output", "custom_tool_call_output":
		field = "output"
	default:
		return nil
	}
	switch value := object[field].(type) {
	case string:
		return []guardianTextField{{container: object, key: field, size: guardianSerializedJSONBytes(value)}}
	case []any:
		fields := make([]guardianTextField, 0, len(value))
		for _, part := range value {
			partObject, ok := part.(map[string]any)
			if !ok {
				continue
			}
			if text, ok := partObject["text"].(string); ok {
				fields = append(fields, guardianTextField{container: partObject, key: "text", size: guardianSerializedJSONBytes(text)})
			}
		}
		return fields
	default:
		return nil
	}
}

// guardianFitText truncates text in the middle until its JSON-encoded body fits
// budget bytes, quotes excluded (Rust fit_text).
func guardianFitText(text string, budget int) (string, error) {
	available := budget - 2
	if available < 0 {
		return "", errors.New("no room for a JSON string")
	}
	limit := available
	if len(text) < limit {
		limit = len(text)
	}
	for {
		message := utils.TruncateMiddleWithMarker(text, limit, guardianEvidenceTruncationMarker)
		encoded := guardianSerializedJSONBytes(message) - 2
		if encoded <= available {
			return message, nil
		}
		if encoded == 0 {
			return message, nil
		}
		limit = limit * available / encoded
	}
}

// guardianSerializedJSONBytes is the encoded size of a value, which is what the
// evidence budget is spent on (Rust serialized_json_bytes). Values reaching it
// were decoded from JSON, so marshaling cannot fail.
func guardianSerializedJSONBytes(value any) int {
	encoded, err := json.Marshal(value)
	if err != nil {
		return 0
	}
	return len(encoded)
}
