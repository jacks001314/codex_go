package rollout

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestLegacyBlankUserMessagesPreserveTextElementsLikeRust(t *testing.T) {
	elements := json.RawMessage(`[{"byte_range":{"start":0,"end":0},"placeholder":"selection"}]`)
	for _, message := range []string{"", " \t"} {
		payload := rolloutEventPayload{Message: message, TextElements: elements}
		content := rolloutUserMessageContent(payload)
		if len(content) != 1 || content[0].Type != "input_text" || content[0].Text != message {
			t.Fatalf("direct replay content for %q = %#v", message, content)
		}

		source, err := json.Marshal(map[string]any{
			"type": "user_message", "message": message, "text_elements": elements,
		})
		if err != nil {
			t.Fatal(err)
		}
		item := canonicalUserMessageItem(source, "item-1")
		encoded := string(item)
		if !strings.Contains(encoded, `"type":"text"`) || !strings.Contains(encoded, `"placeholder":"selection"`) {
			t.Fatalf("migrated content for %q = %s", message, encoded)
		}
	}
}
