package appserver

import (
	"encoding/json"
	"errors"
	"strings"

	codexctx "codex_go/context"
	"codex_go/session"
)

// Rust parity: codex-rs/ext/guardian-v3/src/evidence.rs::review_original and
// selected (#69017, #69232). Guardian's topic channels route evidence of user
// intent only: accepted user messages, verified answers and manual approvals.
// Assistant messages, tool calls and tool results describe agent activity and
// never establish user authorization.

// guardianReviewOriginal selects one stored root-history record for the
// Guardian v3 board. It returns the record to route and whether it is evidence;
// an error means the record cannot be classified safely and stops the intake.
func guardianReviewOriginal(item session.Item) (session.Item, bool, error) {
	metadata := harnessMetadataFromSessionItem(&item)
	if metadata != nil {
		if metadata.InheritedUserMessage {
			return item, false, errors.New("inherited evidence is unsupported")
		}
		if metadata.CompactionOutput {
			return item, false, nil
		}
	}
	payload := guardianEvidencePayload(&item)
	kind, role := guardianEvidenceItemKindAndRole(&item, payload)
	if kind != "message" {
		return item, false, nil
	}
	switch strings.ToLower(strings.TrimSpace(role)) {
	case "user":
		if metadata != nil && metadata.UserInputOrder != nil {
			return guardianEvidenceWithoutUserImages(item, payload)
		}
		// Generated context can use the user wire role. Only explicit producer
		// attribution permits skipping it; unknown user evidence stops capture.
		if guardianEvidenceGeneratedUserContext(&item, payload) {
			return item, false, nil
		}
		return item, false, errors.New("user evidence has no host acceptance or context provenance")
	case "developer":
		if guardianEvidenceManualApproval(&item, payload) {
			return item, true, nil
		}
	}
	return item, false, nil
}

// guardianEvidencePayload decodes the response item payload the record stores.
func guardianEvidencePayload(item *session.Item) map[string]any {
	if item == nil {
		return nil
	}
	if len(item.Raw) > 0 {
		var raw any
		if err := json.Unmarshal(item.Raw, &raw); err == nil {
			if object, ok := raw.(map[string]any); ok {
				return object
			}
		}
	}
	if len(item.Data) > 0 {
		return item.Data
	}
	return nil
}

// guardianEvidenceItemKindAndRole reads the response item type and wire role,
// falling back to the record's own fields for items without a payload.
func guardianEvidenceItemKindAndRole(item *session.Item, payload map[string]any) (string, string) {
	kind := strings.TrimSpace(stringFromMap(payload, "type"))
	if kind == "" && item != nil {
		kind = strings.TrimSpace(item.Type)
	}
	role := strings.TrimSpace(stringFromMap(payload, "role"))
	if role == "" && item != nil {
		role = strings.TrimSpace(item.Role)
	}
	return kind, role
}

// guardianEvidenceGeneratedUserContext reports whether a user-role message is
// host-rendered context rather than user intent. Its positional content kinds
// must be complete and none of them may be user-authored or unknown.
func guardianEvidenceGeneratedUserContext(item *session.Item, payload map[string]any) bool {
	contentCount, kinds := guardianEvidenceContentAndKinds(item, payload)
	if contentCount == 0 || len(kinds) != contentCount {
		return false
	}
	for _, kind := range kinds {
		if kind == "" || kind == "unknown" || strings.HasPrefix(kind, "user.") {
			return false
		}
	}
	return true
}

// guardianEvidenceManualApproval reports whether a developer-role message is
// the host's manual approval fragment rather than ordinary developer text.
func guardianEvidenceManualApproval(item *session.Item, payload map[string]any) bool {
	contentCount, kinds := guardianEvidenceContentAndKinds(item, payload)
	if contentCount == 0 || len(kinds) != contentCount {
		return false
	}
	for _, kind := range kinds {
		if kind != codexctx.GuardianApprovedActionKind {
			return false
		}
	}
	return true
}

// guardianEvidenceContentAndKinds reads the content count and positional
// content item kinds from the payload, falling back to the record fields for
// items stored without a raw response payload.
func guardianEvidenceContentAndKinds(item *session.Item, payload map[string]any) (int, []string) {
	contentCount := 0
	if content, ok := payload["content"].([]any); ok {
		contentCount = len(content)
	}
	if contentCount == 0 && item != nil {
		contentCount = len(item.Content)
	}
	metadata, _ := payload["internal_chat_message_metadata_passthrough"].(map[string]any)
	if metadata == nil && item != nil {
		for _, values := range []map[string]any{item.Data, item.Metadata} {
			if candidate, ok := values["internal_chat_message_metadata_passthrough"].(map[string]any); ok {
				metadata = candidate
				break
			}
		}
	}
	var kinds []string
	switch values := metadata["content_item_kinds"].(type) {
	case []any:
		kinds = make([]string, 0, len(values))
		for _, value := range values {
			kind, _ := value.(string)
			kinds = append(kinds, strings.TrimSpace(kind))
		}
	case []string:
		kinds = append([]string(nil), values...)
	}
	return contentCount, kinds
}

// guardianEvidenceWithoutUserImages strips ordinary user image attachments and
// their harness labels before the board budgets or serializes the record
// (Rust evidence.rs::without_image_attachments).
func guardianEvidenceWithoutUserImages(item session.Item, payload map[string]any) (session.Item, bool, error) {
	if payload == nil {
		trimmed, keep := guardianItemWithoutUserImages(item)
		return trimmed, keep, nil
	}
	retained, keep := guardianEvidencePayloadWithoutUserImages(payload)
	if !keep {
		return item, false, nil
	}
	if len(item.Raw) > 0 {
		encoded, err := json.Marshal(retained)
		if err != nil {
			return item, false, err
		}
		item.Raw = encoded
	}
	return item, true, nil
}

// guardianEvidencePayloadWithoutUserImages removes image content parts from a
// decoded payload, keeping captions and their surrounding text.
func guardianEvidencePayloadWithoutUserImages(payload map[string]any) (map[string]any, bool) {
	content, _ := payload["content"].([]any)
	hasImage := false
	for _, entry := range content {
		if guardianEvidenceContentPartIsImage(entry) {
			hasImage = true
			break
		}
	}
	if !hasImage {
		return payload, true
	}
	retained := make([]any, 0, len(content))
	for index := 0; index < len(content); index++ {
		if guardianEvidenceContentPartIsImage(content[index]) {
			continue
		}
		if guardianEvidenceImageOpenLabel(content[index]) &&
			index+2 < len(content) &&
			guardianEvidenceContentPartIsImage(content[index+1]) &&
			guardianEvidenceImageCloseLabel(content[index+2]) {
			index += 2
			continue
		}
		retained = append(retained, content[index])
	}
	hasContent := false
	for _, entry := range retained {
		part, _ := entry.(map[string]any)
		switch strings.ToLower(strings.TrimSpace(stringFromMap(part, "type"))) {
		case "input_text", "output_text", "text":
			if strings.TrimSpace(stringFromMap(part, "text")) != "" {
				hasContent = true
			}
		case "input_image", "image":
		default:
			hasContent = true
		}
	}
	if !hasContent {
		return payload, false
	}
	payload["content"] = retained
	return payload, true
}

func guardianEvidenceContentPartIsImage(entry any) bool {
	part, _ := entry.(map[string]any)
	switch strings.ToLower(strings.TrimSpace(stringFromMap(part, "type"))) {
	case "input_image", "image":
		return true
	}
	return false
}

func guardianEvidenceImageOpenLabel(entry any) bool {
	part, _ := entry.(map[string]any)
	if strings.ToLower(strings.TrimSpace(stringFromMap(part, "type"))) != "input_text" {
		return false
	}
	text := strings.TrimSpace(stringFromMap(part, "text"))
	return text == "<image>" || (strings.HasPrefix(text, "<image name=") && strings.HasSuffix(text, ">"))
}

func guardianEvidenceImageCloseLabel(entry any) bool {
	part, _ := entry.(map[string]any)
	return strings.ToLower(strings.TrimSpace(stringFromMap(part, "type"))) == "input_text" &&
		strings.TrimSpace(stringFromMap(part, "text")) == "</image>"
}
