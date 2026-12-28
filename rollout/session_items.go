package rollout

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	"codex_go/compact"
	"codex_go/eventmap"
	"codex_go/retainedctx"
	"codex_go/session"
	"codex_go/utils"
)

func ItemFromSessionItem(item *session.Item) *Item {
	if item == nil {
		return nil
	}
	out := &Item{
		ID:             item.ID,
		Type:           item.Type,
		Role:           item.Role,
		Text:           item.Text,
		Name:           item.Name,
		CallID:         item.CallID,
		Data:           cloneAnyMap(item.Data),
		Raw:            append(json.RawMessage(nil), item.Raw...),
		ResponseID:     item.ResponseID,
		ResponseItemID: item.ResponseItemID,
		Metadata:       cloneAnyMap(item.Metadata),
	}
	if len(item.Content) > 0 {
		out.Content = make([]ContentPart, len(item.Content))
		for i := range item.Content {
			out.Content[i] = ContentPart{
				Type:     item.Content[i].Type,
				Text:     item.Content[i].Text,
				ImageURL: item.Content[i].ImageURL,
				FileID:   item.Content[i].FileID,
				AudioURL: item.Content[i].AudioURL,
				Detail:   cloneStringPtr(item.Content[i].Detail),
			}
		}
	}
	return out
}

func AppendSessionItems(recorder *Recorder, items []session.Item, now time.Time) error {
	if recorder == nil {
		return nil
	}
	for i := range items {
		if externalImportMarkerItem(&items[i]) {
			if err := appendExternalImportMarkerEvent(recorder, &items[i], itemTime(items[i].CreatedAt, now)); err != nil {
				return fmt.Errorf("append external import marker %d (%s): %w", i, items[i].ID, err)
			}
			continue
		}
		if recorder.IsPaginated() {
			if importedCompactionModelItem(&items[i]) {
				if err := appendImportedCompactionModelItemPaginated(recorder, &items[i], now); err != nil {
					return err
				}
				continue
			}
			var deferredModelResponse *Line
			// Additional-context tool outputs keep their ResponseItem shape and
			// provenance instead of being rewritten as DynamicToolCall items.
			if payload, metadata, ok := additionalContextToolOutputRolloutItem(&items[i]); ok {
				createdAt := itemTime(items[i].CreatedAt, now)
				line := Line{
					Type:         "response_item",
					Timestamp:    createdAt.UTC().Format(time.RFC3339Nano),
					Item:         payload,
					ItemMetadata: metadata,
					ItemID:       items[i].ID,
					TurnID:       sessionItemTurnID(&items[i], i),
				}
				if err := recorder.AppendLine(line); err != nil {
					return fmt.Errorf("append paginated additional-context item %d (%s): %w", i, items[i].ID, err)
				}
				continue
			}
			// Harness-authored configuration updates have no core TurnItem
			// variant; persist them as trusted response_item lines (Rust #43110).
			if payload, metadata, ok := configurationUpdateRolloutItem(&items[i]); ok {
				createdAt := itemTime(items[i].CreatedAt, now)
				line := Line{
					Type:         "response_item",
					Timestamp:    createdAt.UTC().Format(time.RFC3339Nano),
					Item:         payload,
					ItemMetadata: metadata,
					ItemID:       items[i].ID,
					TurnID:       sessionItemTurnID(&items[i], i),
				}
				if err := recorder.AppendLine(line); err != nil {
					return fmt.Errorf("append paginated response item %d (%s/%s): %w", i, items[i].Type, items[i].ID, err)
				}
				continue
			}
			// Additional tool definitions have no core TurnItem variant; persist
			// them as trusted response_item lines (Rust #50435).
			if payload, metadata, ok := additionalToolsRolloutItem(&items[i]); ok {
				createdAt := itemTime(items[i].CreatedAt, now)
				line := Line{
					Type:         "response_item",
					Timestamp:    createdAt.UTC().Format(time.RFC3339Nano),
					Item:         payload,
					ItemMetadata: metadata,
					ItemID:       items[i].ID,
					TurnID:       sessionItemTurnID(&items[i], i),
				}
				if err := recorder.AppendLine(line); err != nil {
					return fmt.Errorf("append paginated response item %d (%s/%s): %w", i, items[i].Type, items[i].ID, err)
				}
				continue
			}
			// Developer messages have no paginated TurnItem variant; keep the
			// ResponseItem role so side-chat checkpoints stay discoverable.
			if payload, metadata, ok := developerMessageRolloutItem(&items[i]); ok {
				createdAt := itemTime(items[i].CreatedAt, now)
				line := Line{
					Type:         "response_item",
					Timestamp:    createdAt.UTC().Format(time.RFC3339Nano),
					Item:         payload,
					ItemMetadata: metadata,
					ItemID:       items[i].ID,
					TurnID:       sessionItemTurnID(&items[i], i),
				}
				if err := recorder.AppendLine(line); err != nil {
					return fmt.Errorf("append paginated developer item %d (%s): %w", i, items[i].ID, err)
				}
				continue
			}
			// Rust persists every model-visible item as its own `response_item`
			// line and rebuilds ContextManager from those lines alone; TurnItems
			// are display-only `EventMsg` lines that replay ignores. Go keeps a
			// single item list, so the paginated writer emits both streams:
			// without the response item a Rust session (or a Go replay that
			// trusts the record) has no conversation to restore.
			if payload, ok := modelVisibleResponseItemRolloutPayload(&items[i]); ok {
				createdAt := itemTime(items[i].CreatedAt, now)
				line := Line{
					Type:         "response_item",
					Timestamp:    createdAt.UTC().Format(time.RFC3339Nano),
					Item:         payload,
					ItemMetadata: responseItemHarnessMetadata(&items[i]),
					ItemID:       items[i].ID,
					TurnID:       sessionItemTurnID(&items[i], i),
				}
				if (assistantMessageSessionItem(&items[i]) || reasoningSessionItem(&items[i])) && !responseOnlySessionItem(&items[i]) {
					// Rust records the display-facing AgentMessage or Reasoning
					// completion before committing the same item to model-visible
					// history.
					deferredModelResponse = &line
				} else if err := recorder.AppendLine(line); err != nil {
					return fmt.Errorf("append paginated response item %d (%s/%s): %w", i, items[i].Type, items[i].ID, err)
				}
			}
			if responseOnlySessionItem(&items[i]) {
				if deferredModelResponse != nil {
					if err := recorder.AppendLine(*deferredModelResponse); err != nil {
						return fmt.Errorf("append paginated response item %d (%s/%s): %w", i, items[i].Type, items[i].ID, err)
					}
				}
				continue
			}
			raw, turnID, err := CoreTurnItemJSONFromSessionItem(&items[i])
			if err != nil {
				return fmt.Errorf("encode paginated session item %d (%s/%s): %w", i, items[i].Type, items[i].ID, err)
			}
			if len(raw) == 0 {
				continue
			}
			completedAt := itemTime(items[i].CreatedAt, now)
			if value, ok := rolloutInt64FromAny(firstPresentAny(items[i].Metadata, items[i].Data, "completedAtMs", "completed_at_ms")); ok && value > 0 {
				completedAt = time.UnixMilli(value).UTC()
			}
			startedAt := completedAt
			if value, ok := rolloutInt64FromAny(firstPresentAny(items[i].Metadata, items[i].Data, "startedAtMs", "started_at_ms")); ok && value > 0 {
				startedAt = time.UnixMilli(value).UTC()
			}
			if coreTurnItemIsInProgress(raw) {
				if err := recorder.AppendItemStarted(raw, turnID, startedAt); err != nil {
					return fmt.Errorf("append paginated started item %d (%s/%s): %w", i, items[i].Type, items[i].ID, err)
				}
				continue
			}
			if err := recorder.AppendItemCompleted(raw, turnID, startedAt, completedAt); err != nil {
				return fmt.Errorf("append paginated completed item %d (%s/%s): %w", i, items[i].Type, items[i].ID, err)
			}
			if deferredModelResponse != nil {
				if err := recorder.AppendLine(*deferredModelResponse); err != nil {
					return fmt.Errorf("append paginated response item %d (%s/%s): %w", i, items[i].Type, items[i].ID, err)
				}
			}
			continue
		}
		item := ItemFromSessionItem(&items[i])
		if item == nil {
			continue
		}
		if externalImportMarkerItem(&items[i]) {
			createdAt := itemTime(items[i].CreatedAt, now)
			if err := appendExternalImportMarkerEvent(recorder, &items[i], createdAt); err != nil {
				return fmt.Errorf("append external import marker %d (%s): %w", i, items[i].ID, err)
			}
			continue
		}
		if importedCompactionModelItem(&items[i]) {
			createdAt := itemTime(items[i].CreatedAt, now)
			if err := appendImportedCompactionModelItemLegacy(recorder, &items[i], createdAt); err != nil {
				return err
			}
			continue
		}
		// Display-only TurnItems have no model-visible ResponseItem half. They
		// still need the legacy event mirror, but must never be written as a
		// response_item that would replay into the model context.
		if sessionItemDisplayOnly(&items[i]) {
			createdAt := itemTime(items[i].CreatedAt, now)
			if err := AppendSessionItemEvent(recorder, items[i], createdAt); err != nil {
				return fmt.Errorf("append legacy session item event %d (%s/%s): %w", i, items[i].Type, items[i].ID, err)
			}
			continue
		}
		createdAt := itemTime(items[i].CreatedAt, now)
		if err := AppendSessionItemEvent(recorder, items[i], createdAt); err != nil {
			return fmt.Errorf("append legacy session item event %d (%s/%s): %w", i, items[i].Type, items[i].ID, err)
		}
		line, err := LineFromItem(item, createdAt)
		if err != nil {
			return err
		}
		if err := recorder.AppendLine(*line); err != nil {
			return err
		}
	}
	return nil
}

// externalImportMarkerItem reports whether the item is the external import
// completion marker. Rust persists it as an AgentMessage event carrying the
// fixed placeholder text; the record-side representation is an
// external_session_import_marker item.
func externalImportMarkerItem(item *session.Item) bool {
	if item == nil {
		return false
	}
	if strings.TrimSpace(item.Text) != ExternalSessionImportedMarker {
		return false
	}
	itemType := strings.ToLower(strings.TrimSpace(item.Type))
	return itemType == "external_session_import_marker" || itemType == externalSessionImportedMarkerEventType
}

const externalSessionImportedMarkerEventType = "agent_message"

func appendExternalImportMarkerEvent(recorder *Recorder, item *session.Item, now time.Time) error {
	if recorder == nil || item == nil {
		return nil
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	payload := map[string]any{
		"type":    "agent_message",
		"message": ExternalSessionImportedMarker,
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	return recorder.AppendLine(Line{
		Type:      "event_msg",
		Timestamp: now.UTC().Format(time.RFC3339Nano),
		Payload:   raw,
	})
}

func importedCompactionModelItem(item *session.Item) bool {
	if item == nil || !session.ImportedCompactionMarker(item) {
		return false
	}
	return session.ModelVisibleHistoryItem(item)
}

func importedCompactionWindowNumber(item *session.Item) uint64 {
	if item == nil {
		return 0
	}
	for _, fields := range []map[string]any{item.Metadata, item.Data} {
		switch value := fields["externalImportWindowNumber"].(type) {
		case uint64:
			return value
		case int:
			if value > 0 {
				return uint64(value)
			}
		case int64:
			if value > 0 {
				return uint64(value)
			}
		case float64:
			if value > 0 {
				return uint64(value)
			}
		case json.Number:
			if parsed, err := value.Int64(); err == nil && parsed > 0 {
				return uint64(parsed)
			}
		}
	}
	return 0
}

func appendImportedCompactionModelItemPaginated(recorder *Recorder, item *session.Item, now time.Time) error {
	return appendImportedCompactionModelItem(recorder, item, now)
}

func appendImportedCompactionModelItemLegacy(recorder *Recorder, item *session.Item, createdAt time.Time) error {
	return appendImportedCompactionModelItem(recorder, item, createdAt)
}

func appendImportedCompactionModelItem(recorder *Recorder, item *session.Item, now time.Time) error {
	createdAt := itemTime(item.CreatedAt, now)
	itemForStore := ItemFromSessionItem(item)
	if itemForStore == nil {
		return fmt.Errorf("imported compaction summary %s is nil", item.ID)
	}
	line, ok := importedCompactionResponseLine(itemForStore, item, createdAt)
	if !ok {
		return fmt.Errorf("imported compaction summary %s has no response payload", item.ID)
	}
	if err := recorder.AppendLine(line); err != nil {
		return fmt.Errorf("append imported summary %s: %w", item.ID, err)
	}
	replacement := []Item{*itemForStore}
	window := importedCompactionWindowNumber(item)
	if window == 0 {
		window = 1
	}
	return recorder.AppendCompactedWithCheckpoint("", replacement, nil, nil, &window, "", nil, nil, createdAt)
}

// importedCompactionResponseLine constructs the persisted ResponseItemEnvelope
// for an imported summary. The summary's raw payload is already the canonical
// Responses message (including content_item_kinds/metadata passthrough), so it
// must be persisted verbatim instead of being re-rendered through the generic
// session-item path, which would stamp a turn_id/create_time and lose its
// positional metadata contract.
func importedCompactionResponseLine(stored *Item, source *session.Item, createdAt time.Time) (Line, bool) {
	if stored == nil || stored.Raw == nil {
		return Line{}, false
	}
	var object map[string]any
	if err := json.Unmarshal(stored.Raw, &object); err != nil || object == nil {
		return Line{}, false
	}
	if strings.TrimSpace(stringFromMap(object, "type")) != "message" || strings.TrimSpace(stringFromMap(object, "role")) != "user" {
		return Line{}, false
	}
	payload := append(json.RawMessage(nil), stored.Raw...)
	line := Line{
		Type:         "response_item",
		Timestamp:    createdAt.UTC().Format(time.RFC3339Nano),
		Item:         payload,
		ItemMetadata: responseItemHarnessMetadata(source),
		ItemID:       stored.ID,
		TurnID:       firstNonEmptyString(stringFromMap(stored.Metadata, "turnId"), stringFromMap(stored.Metadata, "turn_id"), stringFromMap(stored.Data, "turnId"), stringFromMap(stored.Data, "turn_id")),
	}
	if line.TurnID == "" && source != nil {
		line.TurnID = firstNonEmptyString(stringFromMap(source.Metadata, "turnId"), stringFromMap(source.Metadata, "turn_id"))
	}
	return line, true
}

func assistantMessageSessionItem(item *session.Item) bool {
	if item == nil {
		return false
	}
	role := strings.ToLower(strings.TrimSpace(item.Role))
	itemType := strings.ToLower(strings.TrimSpace(item.Type))
	return itemType == "agent_message" || itemType == "assistant_message" ||
		(role == "assistant" && (itemType == "" || itemType == "message"))
}

func reasoningSessionItem(item *session.Item) bool {
	return item != nil && strings.EqualFold(strings.TrimSpace(item.Type), "reasoning")
}

func responseOnlySessionItem(item *session.Item) bool {
	if item == nil || item.Metadata == nil {
		return false
	}
	value, _ := item.Metadata["responseOnly"].(bool)
	return value
}

func sessionItemDisplayOnly(item *session.Item) bool {
	if item == nil {
		return false
	}
	if value, _ := item.Metadata["displayOnly"].(bool); value {
		return true
	}
	value, _ := item.Data["displayOnly"].(bool)
	return value
}

// modelVisibleResponseItemRolloutPayload renders the Responses API payload of a
// session item that belongs to the model-visible conversation. Rust persists
// exactly the ResponseItem it appends to ContextManager
// (`record_conversation_items` -> `RolloutItem::ResponseItem`), so the writer
// derives the recorded payload from the same request builder that replays it.
// Display-only TurnItems (commandExecution, plan, mcpToolCall, ...) and items
// the request builder drops produce no response item.
func modelVisibleResponseItemRolloutPayload(item *session.Item) (json.RawMessage, bool) {
	if item == nil || !session.ModelVisibleHistoryItem(item) {
		return nil, false
	}
	payload := session.InputItemFromItem(item, nil)
	if payload == nil {
		return nil, false
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, false
	}
	if len(bytes.TrimSpace(raw)) == 0 || string(bytes.TrimSpace(raw)) == "null" {
		return nil, false
	}
	return raw, true
}

// responseItemHarnessMetadata returns the harness sidecar Rust persists beside a
// recorded response item (`RolloutLine.metadata`, a `CodexHarnessMetadata`).
// Go keeps the same JSON on the session item's Data, so a resumed rollout keeps
// the originating truncation budget, retention decision, and history sequence.
// Rust's `producer_bounded_tool_audio` is a transient field that is never
// serialized; it is dropped here for the same reason.
func responseItemHarnessMetadata(item *session.Item) json.RawMessage {
	if item == nil {
		return nil
	}
	var object map[string]any
	if item.Data != nil {
		if value, ok := item.Data["harness_metadata"]; ok && value != nil {
			var raw json.RawMessage
			switch typed := value.(type) {
			case json.RawMessage:
				raw = append(json.RawMessage(nil), typed...)
			case []byte:
				raw = append(json.RawMessage(nil), typed...)
			default:
				encoded, err := json.Marshal(typed)
				if err != nil {
					return nil
				}
				raw = encoded
			}
			if err := json.Unmarshal(raw, &object); err != nil {
				return nil
			}
		}
	}
	if object == nil {
		object = map[string]any{}
	}
	delete(object, "producer_bounded_tool_audio")
	// Rust serializes client_authored on every persisted response item's
	// harness sidecar. Keep the session store free of the legacy marker and
	// stamp it only at the rollout writer boundary.
	if _, exists := object["client_authored"]; !exists {
		object["client_authored"] = false
	}
	encoded, err := json.Marshal(object)
	if err != nil {
		return nil
	}
	return encoded
}

// AppendSessionItemEvent persists the legacy event mirror consumed by Rust's
// thread-history builder. Rust rollouts contain both response_item entries for
// model history and event_msg entries for Desktop/TUI history; response items
// alone are intentionally ignored for ordinary user and agent messages.
func AppendSessionItemEvent(recorder *Recorder, item session.Item, now time.Time) error {
	if recorder == nil || recorder.IsPaginated() {
		return nil
	}
	// Additional-context response items are model-visible but hidden from the
	// public thread transcript; never mirror them into user/agent events.
	if sessionItemHiddenFromThread(&item) {
		return nil
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	role := strings.ToLower(strings.TrimSpace(item.Role))
	itemType := strings.ToLower(strings.TrimSpace(item.Type))
	switch {
	case itemType == "user_message" || (role == "user" && (itemType == "" || itemType == "message")):
		payload := map[string]any{
			"type":    "user_message",
			"message": sessionItemEventText(item, "input_text"),
		}
		if clientID := firstNonEmptyString(
			stringFromMap(item.Data, "client_id"),
			stringFromMap(item.Data, "clientId"),
			stringFromMap(item.Metadata, "client_id"),
			stringFromMap(item.Metadata, "clientId"),
		); clientID != "" {
			payload["client_id"] = clientID
		}
		images, imageDetails, localImages, localImageDetails := sessionItemEventImages(item.Content)
		if len(images) > 0 {
			payload["images"] = images
		}
		if len(imageDetails) > 0 {
			payload["image_details"] = imageDetails
		}
		if len(localImages) > 0 {
			payload["local_images"] = localImages
		}
		if len(localImageDetails) > 0 {
			payload["local_image_details"] = localImageDetails
		}
		if textElements := firstPresentAny(item.Data, item.Metadata, "text_elements", "textElements"); textElements != nil {
			payload["text_elements"] = textElements
		}
		return appendSessionEventPayload(recorder, payload, now)
	case itemType == "agent_message" || itemType == "assistant_message" || (role == "assistant" && (itemType == "" || itemType == "message")):
		message := sessionItemEventText(item, "output_text")
		if strings.TrimSpace(message) == "" {
			return nil
		}
		payload := map[string]any{
			"type":    "agent_message",
			"message": message,
		}
		if phase := firstNonEmptyString(stringFromMap(item.Metadata, "phase"), stringFromMap(item.Data, "phase")); phase != "" {
			payload["phase"] = phase
		}
		if citation := firstPresentAny(item.Metadata, item.Data, "memory_citation", "memoryCitation"); citation != nil {
			payload["memory_citation"] = citation
		}
		return appendSessionEventPayload(recorder, payload, now)
	default:
		return nil
	}
}

func appendSessionEventPayload(recorder *Recorder, payload map[string]any, now time.Time) error {
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	return recorder.AppendLine(Line{Type: "event_msg", Timestamp: now.UTC().Format(time.RFC3339Nano), Payload: raw})
}

func sessionItemEventText(item session.Item, contentType string) string {
	if strings.TrimSpace(item.Text) != "" {
		return item.Text
	}
	parts := make([]string, 0, len(item.Content))
	for i := range item.Content {
		if strings.EqualFold(strings.TrimSpace(item.Content[i].Type), contentType) && strings.TrimSpace(item.Content[i].Text) != "" {
			parts = append(parts, item.Content[i].Text)
		}
	}
	return strings.Join(parts, "\n")
}

func sessionItemEventImages(content []session.ContentPart) (images []string, imageDetails []any, localImages []string, localImageDetails []any) {
	for i := range content {
		imageURL := strings.TrimSpace(content[i].ImageURL)
		if imageURL == "" {
			continue
		}
		detail := any(nil)
		if content[i].Detail != nil && strings.TrimSpace(*content[i].Detail) != "" {
			detail = strings.TrimSpace(*content[i].Detail)
		}
		switch strings.ToLower(strings.TrimSpace(content[i].Type)) {
		case "image", "input_image":
			images = append(images, imageURL)
			imageDetails = append(imageDetails, detail)
		case "localimage", "local_image":
			localImages = append(localImages, imageURL)
			localImageDetails = append(localImageDetails, detail)
		}
	}
	return images, imageDetails, localImages, localImageDetails
}

// EnsureRustCompatibleSessionHistory adds the legacy event stream required by
// Rust's Desktop thread-history builder when an older Go rollout contains only
// response_item entries. It is intentionally append-only and conservative:
// once any canonical message/item event exists, the rollout is left unchanged.
func EnsureRustCompatibleSessionHistory(path string, record *session.Record) (bool, error) {
	path = strings.TrimSpace(path)
	if path == "" || record == nil || len(record.Items) == 0 {
		return false, nil
	}
	lines, _, err := Load(path)
	if err != nil {
		return false, err
	}
	for i := range lines {
		if lines[i].Type != "event_msg" || len(lines[i].Payload) == 0 {
			continue
		}
		var payload rolloutEventPayload
		if json.Unmarshal(lines[i].Payload, &payload) != nil {
			continue
		}
		switch normalizeRolloutEventType(payload.Type) {
		case "user_message", "agent_message", "item_completed":
			return false, nil
		}
	}
	recorder, err := Resume(path)
	if err != nil {
		return false, err
	}
	defer recorder.Close()
	snapshots := make(map[string]session.TurnSnapshot, len(record.Metadata.RolloutTurns))
	for i := range record.Metadata.RolloutTurns {
		snapshots[record.Metadata.RolloutTurns[i].ID] = record.Metadata.RolloutTurns[i]
	}
	currentTurnID := ""
	currentCompletedAt := time.Time{}
	replayed := false
	for i := range record.Items {
		item := record.Items[i]
		if !sessionItemSupportsLegacyEvent(item) {
			continue
		}
		turnID := sessionItemTurnID(&item, i)
		createdAt := itemTime(item.CreatedAt, record.UpdatedAt)
		if turnID != currentTurnID {
			if currentTurnID != "" {
				if err := appendReplayedTurnTerminal(recorder, currentTurnID, snapshots[currentTurnID], currentCompletedAt); err != nil {
					return false, err
				}
			}
			currentTurnID = turnID
			if currentTurnID != "" {
				startedAt := createdAt
				rootTurnID := ""
				clientTurnID := ""
				if snapshot, ok := snapshots[currentTurnID]; ok {
					if snapshot.StartedAt != nil {
						startedAt = time.Unix(*snapshot.StartedAt, 0).UTC()
					}
					rootTurnID = strings.TrimSpace(snapshot.RootTurnID)
					clientTurnID = strings.TrimSpace(snapshot.ClientTurnID)
				}
				if err := recorder.AppendTurnStartedWithRootAndClientTurnID(rootTurnID, currentTurnID, clientTurnID, startedAt); err != nil {
					return false, err
				}
			}
		}
		if err := AppendSessionItemEvent(recorder, item, createdAt); err != nil {
			return false, err
		}
		currentCompletedAt = createdAt
		replayed = true
	}
	if currentTurnID != "" {
		if err := appendReplayedTurnTerminal(recorder, currentTurnID, snapshots[currentTurnID], currentCompletedAt); err != nil {
			return false, err
		}
	}
	return replayed, nil
}

func sessionItemSupportsLegacyEvent(item session.Item) bool {
	role := strings.ToLower(strings.TrimSpace(item.Role))
	itemType := strings.ToLower(strings.TrimSpace(item.Type))
	return itemType == "user_message" || itemType == "agent_message" || itemType == "assistant_message" || ((itemType == "" || itemType == "message") && (role == "user" || role == "assistant"))
}

func appendReplayedTurnTerminal(recorder *Recorder, turnID string, snapshot session.TurnSnapshot, fallback time.Time) error {
	status := strings.NewReplacer("_", "", "-", "", " ", "").Replace(strings.ToLower(strings.TrimSpace(snapshot.Status)))
	if status == "running" || status == "inprogress" {
		return nil
	}
	completedAt := fallback
	if snapshot.CompletedAt != nil {
		completedAt = time.Unix(*snapshot.CompletedAt, 0).UTC()
	}
	if completedAt.IsZero() {
		completedAt = time.Now().UTC()
	}
	durationMS := int64(0)
	if snapshot.DurationMS != nil {
		durationMS = *snapshot.DurationMS
	} else if snapshot.StartedAt != nil {
		durationMS = completedAt.Sub(time.Unix(*snapshot.StartedAt, 0).UTC()).Milliseconds()
		if durationMS < 0 {
			durationMS = 0
		}
	}
	switch status {
	case "interrupted", "aborted", "cancelled", "canceled":
		reason := "interrupted"
		var turnError *TurnAbortedError
		if message := strings.TrimSpace(snapshot.ErrorMessage); message != "" || snapshot.CodexErrorInfo != nil {
			if snapshot.CodexErrorInfo != nil {
				turnError = &TurnAbortedError{Message: message, CodexErrorInfo: snapshot.CodexErrorInfo}
			} else {
				// Older snapshots used the error message as the free-form abort
				// reason; keep that shape when no structured classification exists.
				reason = message
			}
		}
		return recorder.AppendTurnAbortedWithRootAndClientTurnIDAndError(snapshot.RootTurnID, turnID, snapshot.ClientTurnID, reason, turnError, completedAt, durationMS)
	case "failed", "error":
		if err := recorder.AppendTurnError(snapshot.ErrorMessage, completedAt); err != nil {
			return err
		}
	}
	return recorder.AppendTurnCompleteWithRootAndClientTurnID(snapshot.RootTurnID, turnID, snapshot.ClientTurnID, completedAt, durationMS)
}

func coreTurnItemIsInProgress(raw json.RawMessage) bool {
	var item struct {
		Status string `json:"status"`
	}
	if err := json.Unmarshal(raw, &item); err != nil {
		return false
	}
	status := strings.NewReplacer("_", "", "-", "", " ", "").Replace(strings.ToLower(strings.TrimSpace(item.Status)))
	return status == "inprogress"
}

// FirstSessionMeta reads the immutable session header used to resolve
// paginated rollout lineage. Later session_meta records are metadata updates.
func FirstSessionMeta(path string) (*SessionMeta, error) {
	// Rust #64651 reads only the selected rollout's header: the reader stops at
	// the first metadata record, so the rest of the history - including invalid
	// bytes written after a valid header - never has to parse.
	lineReader, err := OpenRolloutLineReader(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = lineReader.Close() }()
	for {
		raw, readErr := lineReader.ReadLine()
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				break
			}
			return nil, readErr
		}
		raw = bytes.TrimRight(raw, "\r\n")
		if len(bytes.TrimSpace(raw)) == 0 {
			continue
		}
		var line Line
		if err := unmarshalLine(raw, &line); err != nil {
			continue
		}
		if line.Type == "session_meta" {
			var payload struct {
				HistoryMode string `json:"history_mode"`
			}
			if len(line.Payload) > 0 && json.Unmarshal(line.Payload, &payload) == nil {
				if err := validateThreadHistoryMode(payload.HistoryMode); err != nil {
					return nil, &metadataReadError{Reason: "invalid_history_mode", Err: err}
				}
			}
		}
		if line.Meta != nil {
			meta := *line.Meta
			meta.HistoryBase = cloneHistoryPosition(line.Meta.HistoryBase)
			meta.SubagentHistoryStartOrdinal = cloneUint64Ptr(line.Meta.SubagentHistoryStartOrdinal)
			return &meta, nil
		}
		if line.Type == "item" || line.Type == "inter_agent_communication" {
			return nil, &metadataReadError{
				Reason: "response_before_metadata",
				Err:    fmt.Errorf("rollout at %s does not start with session metadata", path),
			}
		}
	}
	return nil, &metadataReadError{Reason: "missing_metadata", Err: errMissingSessionMeta(path)}
}

func RecordFromPath(path string, archived bool) (*session.Record, error) {
	lines, _, err := Load(path)
	if err != nil {
		return nil, err
	}
	if len(lines) == 0 {
		return nil, errEmptyRollout(path)
	}
	var firstMeta *SessionMeta
	var meta *SessionMeta
	for i := range lines {
		if lines[i].Meta != nil {
			if firstMeta == nil {
				firstMeta = lines[i].Meta
			}
			meta = lines[i].Meta
		}
	}
	if meta == nil {
		return nil, errMissingSessionMeta(path)
	}
	createdAt := parseMetaTimestamp(firstMeta.Timestamp)
	if createdAt.IsZero() {
		createdAt = parseMetaTimestamp(meta.Timestamp)
	}
	if createdAt.IsZero() {
		createdAt = time.Now().UTC()
	}
	reconstructed := reconstructRolloutHistory(lines, createdAt)
	items, rolloutTurns := reconstructed.Items, reconstructed.Turns
	// Rust #57553: a resumed thread uses the newest dynamic-tool catalog in its
	// rollout, including an explicit clear, instead of only the creation
	// metadata.
	dynamicTools := cloneRawMessages(meta.DynamicTools)
	if latest, ok := LatestDynamicTools(lines); ok {
		dynamicTools = cloneRawMessages(latest)
	}
	updatedAt := createdAt
	recencyAt := createdAt
	if info, statErr := os.Stat(path); statErr == nil {
		updatedAt = info.ModTime().UTC()
		recencyAt = updatedAt
	}
	if len(items) > 0 && !items[len(items)-1].CreatedAt.IsZero() {
		recencyAt = items[len(items)-1].CreatedAt
	}
	record := &session.Record{
		ID:                     session.ThreadID(meta.ID),
		SessionID:              firstNonEmptyString(meta.SessionID, meta.ID),
		ForkedFromID:           session.ThreadID(meta.ForkedFromID),
		AttachedThreadParentID: attachedThreadParentID(meta),
		ParentThreadID:         session.ThreadID(meta.ParentThreadID),
		Preview:                previewFromSessionItems(items),
		Archived:               archived,
		CreatedAt:              createdAt,
		UpdatedAt:              updatedAt,
		RecencyAt:              recencyAt,
		Metadata: session.Metadata{
			CWD:                        meta.CWD,
			Model:                      meta.Model,
			ModelProvider:              meta.ModelProvider,
			Source:                     meta.Source,
			ThreadSource:               meta.ThreadSource,
			Originator:                 meta.Originator,
			CreatorUserID:              meta.CreatorUserID,
			CreatorAccountID:           meta.CreatorAccountID,
			HistoryMode:                meta.HistoryMode,
			MemoryMode:                 meta.MemoryMode,
			BaseInstructions:           meta.BaseInstructions,
			BaseInstructionsProvenance: cloneBaseInstructionsProvenance(meta.BaseInstructionsProvenance),
			SessionPrefix:              meta.SessionPrefix,
			CLIVersion:                 meta.CLIVersion,
			AgentNickname:              meta.AgentNickname,
			AgentRole:                  meta.AgentRole,
			AgentPath:                  meta.AgentPath,
			DynamicTools:               dynamicTools,
			SelectedCapabilityRoots:    cloneRawMessages(meta.SelectedCapabilityRoots),
			MultiAgentVersion:          meta.MultiAgentVersion,
			ContextWindow:              append(json.RawMessage(nil), meta.ContextWindow...),
			Git:                        cloneStringMap(meta.Git),
			ShortEnvironmentIDs:        meta.ShortEnvironmentIDs,
			PreviousResponseID: firstNonEmptyString(
				stringFromMap(meta.Extra, "previous_response_id"),
				stringFromMap(meta.Extra, "previousResponseId"),
			),
			LastResponseID: firstNonEmptyString(
				stringFromMap(meta.Extra, "last_response_id"),
				stringFromMap(meta.Extra, "lastResponseId"),
			),
			Extra:        cloneAnyMap(meta.Extra),
			RolloutTurns: rolloutTurns,
		},
		Items:       items,
		FromRollout: true,
	}
	// Rust writes runtime roots as a top-level SessionMeta field (#43848);
	// older Go rollouts kept the same value in the nested extra object.
	if meta.RuntimeWorkspaceRoots != nil {
		record.Metadata.Extra = ensureExtraMap(record.Metadata.Extra)
		if _, exists := record.Metadata.Extra["runtime_workspace_roots"]; !exists {
			record.Metadata.Extra["runtime_workspace_roots"] = append([]string{}, (*meta.RuntimeWorkspaceRoots)...)
		}
	}
	if meta.HistoryBase != nil {
		record.HistoryBase = &session.HistoryPosition{
			ThreadID:            session.ThreadID(meta.HistoryBase.ThreadID),
			EndOrdinalExclusive: meta.HistoryBase.EndOrdinalExclusive,
			EndByteOffset:       meta.HistoryBase.EndByteOffset,
		}
	}
	applyRolloutContextMetadata(record, lines)
	applyRolloutTurnAttributionMetadata(record, lines)
	applyRolloutTokenUsageMetadata(record, lines)
	applyReconstructedRolloutWindow(record, reconstructed.Window)
	return record, nil
}

// applyReconstructedRolloutWindow restores the window lineage Rust's
// reconstruct_rollout derives from the surviving compaction or the initial
// SessionMeta.context_window. Persisted extras are rebuilt from scratch so a
// rolled-back checkpoint cannot leave stale identities behind.
func applyReconstructedRolloutWindow(record *session.Record, window reconstructedContextWindow) {
	if record == nil {
		return
	}
	extra := cloneAnyMap(record.Metadata.Extra)
	if window.HasWindow && extra == nil {
		extra = map[string]any{}
	}
	for _, key := range []string{
		"auto_compact_window_number",
		"auto_compact_context_window_id",
		"auto_compact_first_context_window_id",
		"auto_compact_previous_context_window_id",
	} {
		delete(extra, key)
	}
	if window.HasWindow && extra != nil {
		extra["auto_compact_window_number"] = window.Number
	}
	if window.FirstID != "" && extra != nil {
		extra["auto_compact_first_context_window_id"] = window.FirstID
	}
	if window.PreviousID != "" && extra != nil {
		extra["auto_compact_previous_context_window_id"] = window.PreviousID
	}
	if window.ID != "" && extra != nil {
		extra["auto_compact_context_window_id"] = window.ID
		record.Metadata.ContextWindow = json.RawMessage(`{"window_id":` + strconv.Quote(window.ID) + `}`)
	} else if window.Source == "compaction" || window.Source == "fallback" {
		// A surviving compaction or fallback count owns the current window. Do
		// not leave a stale SessionMeta initial identity for the runtime to reuse
		// when checkpoint identities were malformed or legacy/fallback suppression won.
		record.Metadata.ContextWindow = nil
	}
	if extra != nil {
		record.Metadata.Extra = extra
	}
}

// attachedThreadParentID mirrors Rust's
// `forked_from_id.filter(|_| attached_thread)`: the durable attachment edge is
// derived from the fork source and only exists for attached threads.
func attachedThreadParentID(meta *SessionMeta) session.ThreadID {
	if meta == nil || !meta.AttachedThread {
		return ""
	}
	return session.ThreadID(meta.ForkedFromID)
}

// applyRolloutTurnAttributionMetadata records the provenance of the newest
// surviving regular turn (Rust #51402 `551bd409eb`), which a cold recovery
// restores as the turn's start options. It is reconstructed from the surviving
// turns, so a rolled-back or late-completed turn does not contribute.
func applyRolloutTurnAttributionMetadata(record *session.Record, lines []Line) {
	if record == nil {
		return
	}
	record.Metadata.TurnAttribution = ReconstructTurnAttribution(lines)
}

func applyRolloutContextMetadata(record *session.Record, lines []Line) {
	if record == nil {
		return
	}
	// Rust reconstructs the context baseline from surviving replay segments
	// (#41424): a full world-state snapshot keeps a fork's inherited context
	// baseline alive even when the user message was removed, while partial
	// snapshots and snapshots superseded by compaction do not.
	baseline := ReconstructContextBaseline(lines)
	record.Metadata.TurnContext = baseline.TurnContext
	record.Metadata.WorldState = baseline.WorldState
	for i := range lines {
		if len(lines[i].TurnContext) > 0 {
			applyTurnContextMetadata(&record.Metadata, lines[i].TurnContext)
		}
	}
	if approvalPolicy, ok := LatestPersistedApprovalPolicy(lines); ok {
		record.Metadata.ApprovalPolicy = approvalPolicy
	}
}

// LatestPersistedApprovalPolicy returns the approval policy that a cold
// thread resume should restore. A settings event applied during a turn takes
// precedence over that turn's stale compacted context.
func LatestPersistedApprovalPolicy(lines []Line) (string, bool) {
	for index := len(lines) - 1; index >= 0; index-- {
		line := &lines[index]
		if policy, ok := approvalPolicyFromSettingsEvent(line.Payload); ok {
			return policy, true
		}
		if len(line.TurnContext) == 0 {
			continue
		}
		contextPolicy, contextOK := approvalPolicyFromTurnContext(line.TurnContext)
		if !contextOK {
			continue
		}
		turnID := turnIDFromTurnContext(line.TurnContext)
		if turnID != "" {
			if turnStart := latestTurnStartBefore(lines, index, turnID); turnStart >= 0 {
				for j := index - 1; j > turnStart; j-- {
					if policy, ok := approvalPolicyFromSettingsEvent(lines[j].Payload); ok {
						return policy, true
					}
				}
			}
		}
		return contextPolicy, true
	}
	return "", false
}

func approvalPolicyFromSettingsEvent(raw json.RawMessage) (string, bool) {
	if len(raw) == 0 {
		return "", false
	}
	var event struct {
		Type           string `json:"type"`
		ThreadSettings struct {
			ApprovalPolicy string `json:"approval_policy"`
		} `json:"thread_settings"`
	}
	if err := json.Unmarshal(raw, &event); err != nil || strings.TrimSpace(event.Type) != "thread_settings_applied" {
		return "", false
	}
	policy := strings.TrimSpace(event.ThreadSettings.ApprovalPolicy)
	return policy, policy != ""
}

// LastPersistedOwnedThreadCWD returns the working directory of the latest
// thread-owned settings snapshot whose owner matches the resolved thread, or ""
// when the resumed thread has no owned cwd (Rust #41567). Fork-copied snapshots
// owned by another thread are ignored so a forked session does not inherit a
// foreign cwd.
func LastPersistedOwnedThreadCWD(threadID string, lines []Line) string {
	threadID = strings.TrimSpace(threadID)
	fallback := ""
	for index := len(lines) - 1; index >= 0; index-- {
		owner, cwd, ok := threadSettingsOwnerAndCWD(lines[index].Payload)
		if !ok || cwd == "" {
			continue
		}
		if owner == "" && fallback == "" {
			// Legacy snapshot without an owner: readable for approval policy but
			// does not override the startup cwd (Rust #41567).
			continue
		}
		if owner == "" {
			continue
		}
		if owner == threadID {
			return cwd
		}
	}
	return ""
}

// ThreadSettingsSnapshot is a thread-owned settings snapshot restored on
// resume. RuntimeWorkspaceRoots is nil when the snapshot predates #43848 or
// intentionally omitted the field, and non-nil (possibly empty) when the
// snapshot recorded a selection.
type ThreadSettingsSnapshot struct {
	CWD                     string
	RuntimeWorkspaceRoots   *[]string
	ApprovalPolicy          string
	ApprovalsReviewer       string
	PermissionProfile       json.RawMessage
	ActivePermissionProfile json.RawMessage
	// GuardianRetention is the recorder policy the thread persisted (Rust
	// #62827). nil when the snapshot predates the field or used Fixed mode.
	GuardianRetention *retainedctx.GuardianRetentionPolicy
}

// LatestPersistedOwnedThreadSettings returns the newest settings snapshot
// explicitly owned by the resumed thread (Rust #43848). Snapshots copied from
// a forking thread or written without an owner are ignored so they cannot
// override the resumed thread's own cwd or workspace roots.
func LatestPersistedOwnedThreadSettings(threadID string, lines []Line) (ThreadSettingsSnapshot, bool) {
	threadID = strings.TrimSpace(threadID)
	if threadID == "" {
		return ThreadSettingsSnapshot{}, false
	}
	for index := len(lines) - 1; index >= 0; index-- {
		snapshot, ok := threadSettingsSnapshotFromEvent(lines[index].Payload)
		if !ok || snapshot.ThreadID != threadID {
			continue
		}
		return ThreadSettingsSnapshot{
			CWD:                     snapshot.CWD,
			RuntimeWorkspaceRoots:   snapshot.RuntimeWorkspaceRoots,
			ApprovalPolicy:          snapshot.ApprovalPolicy,
			ApprovalsReviewer:       snapshot.ApprovalsReviewer,
			PermissionProfile:       snapshot.PermissionProfile,
			ActivePermissionProfile: snapshot.ActivePermissionProfile,
			GuardianRetention:       snapshot.GuardianRetention.Clone(),
		}, true
	}
	return ThreadSettingsSnapshot{}, false
}

// LatestPersistedOwnedThreadSettingsApplied returns the newest full settings
// snapshot owned by threadID, including collaboration mode, so a resume can skip
// a checkpoint that would not change the persisted settings (Rust #56250).
func LatestPersistedOwnedThreadSettingsApplied(threadID string, lines []Line) (ThreadSettingsApplied, bool) {
	threadID = strings.TrimSpace(threadID)
	if threadID == "" {
		return ThreadSettingsApplied{}, false
	}
	for index := len(lines) - 1; index >= 0; index-- {
		snapshot, ok := threadSettingsSnapshotFromEvent(lines[index].Payload)
		if !ok || snapshot.ThreadID != threadID {
			continue
		}
		return ThreadSettingsApplied{
			Model:                      snapshot.Model,
			ModelProviderID:            snapshot.ModelProviderID,
			ApprovalPolicy:             snapshot.ApprovalPolicy,
			ApprovalsReviewer:          snapshot.ApprovalsReviewer,
			RequestedApprovalsReviewer: cloneStringPtr(snapshot.RequestedApprovalsReviewer),
			PermissionProfile:          snapshot.PermissionProfile,
			ActivePermissionProfile:    snapshot.ActivePermissionProfile,
			CWD:                        snapshot.CWD,
			ServiceTier:                cloneStringPtr(snapshot.ServiceTier),
			ReasoningEffort:            cloneStringPtr(snapshot.ReasoningEffort),
			ReasoningSummary:           cloneStringPtr(snapshot.ReasoningSummary),
			Personality:                cloneStringPtr(snapshot.Personality),
			CollaborationMode:          snapshot.CollaborationMode,
			RuntimeWorkspaceRoots:      snapshot.RuntimeWorkspaceRoots,
			DisabledPluginIDs:          snapshot.DisabledPluginIDs,
			GuardianRetention:          snapshot.GuardianRetention.Clone(),
		}, true
	}
	return ThreadSettingsApplied{}, false
}

// PersistedModelSettings holds the model selections restored on a cold resume
// (Rust #55923): the requested service tier, reasoning summary, and personality.
type PersistedModelSettings struct {
	ServiceTier      *string
	ReasoningSummary *string
	Personality      *string
}

// LatestPersistedModelSettings resolves the model selections a resume restores
// (Rust latest_persisted_model_settings, #55923). Only thread-owned settings
// snapshots are considered: an ownerless legacy snapshot is accepted while no
// foreign snapshot has been crossed, but a snapshot owned by another thread
// invalidates older ownerless entries. TurnContext entries never supply model
// settings because a running turn can record stale values.
func LatestPersistedModelSettings(threadID string, lines []Line) (PersistedModelSettings, bool) {
	threadID = strings.TrimSpace(threadID)
	if threadID == "" {
		return PersistedModelSettings{}, false
	}
	crossedForeignSnapshot := false
	for index := len(lines) - 1; index >= 0; index-- {
		snapshot, ok := threadSettingsSnapshotFromEvent(lines[index].Payload)
		if !ok {
			continue
		}
		switch {
		case snapshot.ThreadID == threadID:
			return persistedModelSettingsFromSnapshot(snapshot), true
		case snapshot.ThreadID != "":
			crossedForeignSnapshot = true
		case !crossedForeignSnapshot:
			return persistedModelSettingsFromSnapshot(snapshot), true
		}
	}
	return PersistedModelSettings{}, false
}

func persistedModelSettingsFromSnapshot(snapshot persistedThreadSettingsEvent) PersistedModelSettings {
	return PersistedModelSettings{
		ServiceTier:      cloneStringPtr(snapshot.ServiceTier),
		ReasoningSummary: cloneStringPtr(snapshot.ReasoningSummary),
		Personality:      cloneStringPtr(snapshot.Personality),
	}
}

// PersistedResumeSettings is the set of thread settings a cold resume or fork
// restores from rollout history (Rust PersistedResumeSettings, #57227).
// ActivePermissionProfile is a named profile selection; UnnamedPermissionProfile
// is the raw inferred base profile that is restored only when no named profile
// applies.
type PersistedResumeSettings struct {
	ApprovalPolicy string
	// ApprovalsReviewer is the requested reviewer when a snapshot recorded one;
	// older histories fall back to the effective reviewer (Rust #59272).
	ApprovalsReviewer          string
	RequestedApprovalsReviewer *string
	ActivePermissionProfile    json.RawMessage
	UnnamedPermissionProfile   json.RawMessage
}

// LatestPersistedResumeSettings resolves persisted settings for a resume or
// fork of threadID (Rust PersistedResumeSettings::from_history, #57227).
//
// A running turn can record stale permissions after the thread accepts a
// settings update, so a snapshot explicitly owned by threadID wins over a
// TurnContext. An ownerless (legacy) snapshot following that owner's checkpoint
// is treated as the thread's latest update; an ownerless snapshot that precedes
// a snapshot owned by another thread belongs to that other thread. Only an
// owned snapshot can supply the unnamed base profile: raw grants recorded
// without an identifiable owner may describe another thread or executor.
func LatestPersistedResumeSettings(threadID string, lines []Line) (PersistedResumeSettings, bool) {
	threadID = strings.TrimSpace(threadID)
	var latestLegacy *persistedThreadSettingsEvent
	for index := len(lines) - 1; index >= 0; index-- {
		snapshot, ok := threadSettingsSnapshotFromEvent(lines[index].Payload)
		if !ok {
			continue
		}
		switch {
		case snapshot.ThreadID == "":
			if latestLegacy == nil {
				copied := snapshot
				latestLegacy = &copied
			}
		case snapshot.ThreadID == threadID:
			chosen := snapshot
			if latestLegacy != nil {
				chosen = *latestLegacy
			}
			return persistedResumeSettingsFromSnapshot(chosen), true
		default:
			latestLegacy = nil
		}
	}
	return latestPersistedResumeSettingsWithoutOwner(lines)
}

func persistedResumeSettingsFromSnapshot(snapshot persistedThreadSettingsEvent) PersistedResumeSettings {
	reviewer := snapshot.RequestedApprovalsReviewer
	if reviewer == nil && strings.TrimSpace(snapshot.ApprovalsReviewer) != "" {
		effective := strings.TrimSpace(snapshot.ApprovalsReviewer)
		reviewer = &effective
	}
	settings := PersistedResumeSettings{
		ApprovalPolicy:             snapshot.ApprovalPolicy,
		ApprovalsReviewer:          strings.TrimSpace(snapshot.ApprovalsReviewer),
		RequestedApprovalsReviewer: cloneTrimmedStringPtr(reviewer),
		ActivePermissionProfile:    cloneRawJSON(snapshot.ActivePermissionProfile),
	}
	if reviewer != nil {
		settings.ApprovalsReviewer = strings.TrimSpace(*reviewer)
	}
	if settings.ActivePermissionProfile == nil {
		settings.UnnamedPermissionProfile = cloneRawJSON(snapshot.PermissionProfile)
	}
	return settings
}

// latestPersistedResumeSettingsWithoutOwner mirrors Rust's fallback when no
// settings snapshot identifies the resumed thread: the newest TurnContext, or
// else the newest ThreadSettingsApplied event of any owner. Turn contexts never
// supply an unnamed permission profile (Rust #53419/#57227).
func latestPersistedResumeSettingsWithoutOwner(lines []Line) (PersistedResumeSettings, bool) {
	for index := len(lines) - 1; index >= 0; index-- {
		if len(lines[index].TurnContext) > 0 {
			context := lines[index].TurnContext
			policy, _ := approvalPolicyFromTurnContext(context)
			reviewer := firstNonEmptyString(requestedApprovalsReviewerFromTurnContext(context), approvalsReviewerFromTurnContext(context))
			if reviewer == "" {
				reviewer = previousApprovalsReviewer(lines, index)
			}
			return PersistedResumeSettings{
				ApprovalPolicy:          policy,
				ApprovalsReviewer:       reviewer,
				ActivePermissionProfile: activePermissionProfileFromTurnContext(context),
			}, true
		}
		if snapshot, ok := threadSettingsSnapshotFromEvent(lines[index].Payload); ok {
			return PersistedResumeSettings{
				ApprovalPolicy:          snapshot.ApprovalPolicy,
				ApprovalsReviewer:       snapshot.ApprovalsReviewer,
				ActivePermissionProfile: cloneRawJSON(snapshot.ActivePermissionProfile),
			}, true
		}
	}
	return PersistedResumeSettings{}, false
}

func previousApprovalsReviewer(lines []Line, before int) string {
	for index := before - 1; index >= 0; index-- {
		if len(lines[index].TurnContext) > 0 {
			if reviewer := approvalsReviewerFromTurnContext(lines[index].TurnContext); reviewer != "" {
				return reviewer
			}
		}
		if snapshot, ok := threadSettingsSnapshotFromEvent(lines[index].Payload); ok {
			if snapshot.RequestedApprovalsReviewer != nil && strings.TrimSpace(*snapshot.RequestedApprovalsReviewer) != "" {
				return strings.TrimSpace(*snapshot.RequestedApprovalsReviewer)
			}
			if snapshot.ApprovalsReviewer != "" {
				return snapshot.ApprovalsReviewer
			}
		}
	}
	return ""
}

// requestedApprovalsReviewerFromTurnContext reads the explicit reviewer a turn
// captured before model requirements replaced it (Rust #59272).
func requestedApprovalsReviewerFromTurnContext(raw json.RawMessage) string {
	var values map[string]any
	if len(raw) == 0 || json.Unmarshal(raw, &values) != nil {
		return ""
	}
	for _, key := range []string{"requested_approvals_reviewer", "requestedApprovalsReviewer"} {
		if reviewer := strings.TrimSpace(stringFromAny(values[key])); reviewer != "" {
			return reviewer
		}
	}
	return ""
}

func approvalsReviewerFromTurnContext(raw json.RawMessage) string {
	var values map[string]any
	if len(raw) == 0 || json.Unmarshal(raw, &values) != nil {
		return ""
	}
	for _, key := range []string{"approvals_reviewer", "approvalsReviewer"} {
		if reviewer := strings.TrimSpace(stringFromAny(values[key])); reviewer != "" {
			return reviewer
		}
	}
	return ""
}

func activePermissionProfileFromTurnContext(raw json.RawMessage) json.RawMessage {
	var values map[string]any
	if len(raw) == 0 || json.Unmarshal(raw, &values) != nil {
		return nil
	}
	encoded, ok := rawMapValue(values, "active_permission_profile")
	if !ok {
		encoded, ok = rawMapValue(values, "activePermissionProfile")
	}
	if !ok {
		return nil
	}
	data, err := json.Marshal(encoded)
	if err != nil {
		return nil
	}
	return cloneRawJSON(data)
}

type persistedThreadSettingsEvent struct {
	Model                      string
	ModelProviderID            string
	ThreadID                   string
	CWD                        string
	RuntimeWorkspaceRoots      *[]string
	ApprovalPolicy             string
	ApprovalsReviewer          string
	RequestedApprovalsReviewer *string
	PermissionProfile          json.RawMessage
	ActivePermissionProfile    json.RawMessage
	ServiceTier                *string
	ReasoningEffort            *string
	ReasoningSummary           *string
	Personality                *string
	CollaborationMode          json.RawMessage
	GuardianRetention          *retainedctx.GuardianRetentionPolicy
	DisabledPluginIDs          *[]string
}

func threadSettingsSnapshotFromEvent(raw json.RawMessage) (persistedThreadSettingsEvent, bool) {
	var event struct {
		Type           string `json:"type"`
		ThreadID       string `json:"thread_id"`
		ThreadSettings struct {
			Model                      string                               `json:"model"`
			ModelProviderID            string                               `json:"model_provider_id"`
			ApprovalPolicy             string                               `json:"approval_policy"`
			ApprovalsReviewer          string                               `json:"approvals_reviewer"`
			RequestedApprovalsReviewer *string                              `json:"requested_approvals_reviewer"`
			PermissionProfile          json.RawMessage                      `json:"permission_profile"`
			ActivePermissionProfile    json.RawMessage                      `json:"active_permission_profile"`
			CWD                        string                               `json:"cwd"`
			ServiceTier                *string                              `json:"service_tier"`
			ReasoningEffort            *string                              `json:"reasoning_effort"`
			ReasoningSummary           *string                              `json:"reasoning_summary"`
			Personality                *string                              `json:"personality"`
			CollaborationMode          json.RawMessage                      `json:"collaboration_mode"`
			RuntimeWorkspaceRoots      *[]string                            `json:"runtime_workspace_roots"`
			GuardianRetention          *retainedctx.GuardianRetentionPolicy `json:"guardian_retention"`
			DisabledPluginIDs          *[]string                            `json:"disabled_plugin_ids"`
		} `json:"thread_settings"`
	}
	if len(raw) == 0 {
		return persistedThreadSettingsEvent{}, false
	}
	if err := json.Unmarshal(raw, &event); err != nil || strings.TrimSpace(event.Type) != "thread_settings_applied" {
		return persistedThreadSettingsEvent{}, false
	}
	var roots *[]string
	if event.ThreadSettings.RuntimeWorkspaceRoots != nil {
		copied := append([]string{}, (*event.ThreadSettings.RuntimeWorkspaceRoots)...)
		roots = &copied
	}
	var disabledPluginIDs *[]string
	if event.ThreadSettings.DisabledPluginIDs != nil {
		copied := append([]string{}, (*event.ThreadSettings.DisabledPluginIDs)...)
		disabledPluginIDs = &copied
	}
	return persistedThreadSettingsEvent{
		Model:                      strings.TrimSpace(event.ThreadSettings.Model),
		ModelProviderID:            strings.TrimSpace(event.ThreadSettings.ModelProviderID),
		ThreadID:                   strings.TrimSpace(event.ThreadID),
		CWD:                        strings.TrimSpace(event.ThreadSettings.CWD),
		RuntimeWorkspaceRoots:      roots,
		ApprovalPolicy:             strings.TrimSpace(event.ThreadSettings.ApprovalPolicy),
		ApprovalsReviewer:          strings.TrimSpace(event.ThreadSettings.ApprovalsReviewer),
		RequestedApprovalsReviewer: cloneTrimmedStringPtr(event.ThreadSettings.RequestedApprovalsReviewer),
		PermissionProfile:          cloneRawJSON(event.ThreadSettings.PermissionProfile),
		ActivePermissionProfile:    cloneRawJSON(event.ThreadSettings.ActivePermissionProfile),
		ServiceTier:                cloneTrimmedStringPtr(event.ThreadSettings.ServiceTier),
		ReasoningEffort:            cloneTrimmedStringPtr(event.ThreadSettings.ReasoningEffort),
		ReasoningSummary:           cloneTrimmedStringPtr(event.ThreadSettings.ReasoningSummary),
		Personality:                cloneTrimmedStringPtr(event.ThreadSettings.Personality),
		CollaborationMode:          cloneRawJSON(event.ThreadSettings.CollaborationMode),
		GuardianRetention:          event.ThreadSettings.GuardianRetention.Clone(),
		DisabledPluginIDs:          disabledPluginIDs,
	}, true
}

func threadSettingsOwnerAndCWD(raw json.RawMessage) (string, string, bool) {
	if len(raw) == 0 {
		return "", "", false
	}
	var event struct {
		Type           string `json:"type"`
		ThreadID       string `json:"thread_id"`
		ThreadSettings struct {
			CWD string `json:"cwd"`
		} `json:"thread_settings"`
	}
	if err := json.Unmarshal(raw, &event); err != nil || strings.TrimSpace(event.Type) != "thread_settings_applied" {
		return "", "", false
	}
	return strings.TrimSpace(event.ThreadID), strings.TrimSpace(event.ThreadSettings.CWD), true
}

// LatestPersistedCollaborationMode returns the collaboration mode to restore
// when resuming a thread (Rust #45519): the mode recorded on the latest
// thread-owned ThreadSettingsApplied snapshot, falling back to the last legacy
// TurnContext's collaboration mode. Snapshots owned by another thread (a
// fork-copied snapshot) are skipped. The result is nil when no mode was saved.
func LatestPersistedCollaborationMode(threadID string, lines []Line) json.RawMessage {
	threadID = strings.TrimSpace(threadID)
	for index := len(lines) - 1; index >= 0; index-- {
		owner, mode, ok := threadSettingsOwnerAndCollaborationMode(lines[index].Payload)
		if !ok || len(mode) == 0 {
			continue
		}
		if owner == "" || owner == threadID {
			return mode
		}
	}
	for index := len(lines) - 1; index >= 0; index-- {
		if mode := turnContextCollaborationMode(lines[index].TurnContext); len(mode) > 0 {
			return mode
		}
	}
	return nil
}

func threadSettingsOwnerAndCollaborationMode(raw json.RawMessage) (string, json.RawMessage, bool) {
	if len(raw) == 0 {
		return "", nil, false
	}
	var event struct {
		Type           string `json:"type"`
		ThreadID       string `json:"thread_id"`
		ThreadSettings struct {
			CollaborationMode json.RawMessage `json:"collaboration_mode"`
		} `json:"thread_settings"`
	}
	if err := json.Unmarshal(raw, &event); err != nil || strings.TrimSpace(event.Type) != "thread_settings_applied" {
		return "", nil, false
	}
	mode := event.ThreadSettings.CollaborationMode
	if len(mode) == 0 || string(mode) == "null" {
		return "", nil, false
	}
	return strings.TrimSpace(event.ThreadID), append(json.RawMessage(nil), mode...), true
}

// turnContextCollaborationMode reads the legacy TurnContext field written by
// older rollouts.
func turnContextCollaborationMode(raw json.RawMessage) json.RawMessage {
	if len(raw) == 0 {
		return nil
	}
	var values map[string]any
	if err := json.Unmarshal(raw, &values); err != nil {
		return nil
	}
	mode, ok := values["collaboration_mode"]
	if !ok || mode == nil {
		return nil
	}
	data, err := json.Marshal(mode)
	if err != nil || len(data) == 0 || string(data) == "null" {
		return nil
	}
	return data
}

func approvalPolicyFromTurnContext(raw json.RawMessage) (string, bool) {
	var values map[string]any
	if len(raw) == 0 || json.Unmarshal(raw, &values) != nil {
		return "", false
	}
	policy := strings.TrimSpace(stringFromAny(values["approval_policy"]))
	return policy, policy != ""
}

func turnIDFromTurnContext(raw json.RawMessage) string {
	var values map[string]any
	if len(raw) == 0 || json.Unmarshal(raw, &values) != nil {
		return ""
	}
	return firstNonEmptyString(stringFromAny(values["turn_id"]), stringFromAny(values["turnId"]))
}

func latestTurnStartBefore(lines []Line, before int, turnID string) int {
	for index := before - 1; index >= 0; index-- {
		if lines[index].Type != "event_msg" || len(lines[index].Payload) == 0 {
			continue
		}
		var event rolloutEventPayload
		if json.Unmarshal(lines[index].Payload, &event) != nil || normalizeRolloutEventType(event.Type) != "turn_started" {
			continue
		}
		if firstNonEmptyString(event.TurnID, event.TurnIDCamel) == turnID {
			return index
		}
	}
	return -1
}

func applyRolloutTokenUsageMetadata(record *session.Record, lines []Line) {
	if record == nil {
		return
	}
	activeTurnID := ""
	tokenUsageTurnID := ""
	var tokenUsageInfo map[string]any
	var latestTokenCountTotal map[string]any
	// Rust #65035: a compaction checkpoint can lead the replayed window, which
	// leaves the active turn without a TurnStarted event. In that case the
	// latest saved context of the turn that owns the count names the owner.
	segmentStartsAtCheckpoint := false
	segmentStarted := false
	segmentContextTurnID := ""
	for i := range lines {
		line := &lines[i]
		if line.ThreadRolledBack != nil {
			segmentStarted = false
			segmentStartsAtCheckpoint = false
			segmentContextTurnID = ""
			continue
		}
		// Rust records the checkpoint as the first item of the active turn; any
		// other leading item means the window did not cut off TurnStarted.
		if !segmentStarted {
			segmentStarted = true
			segmentStartsAtCheckpoint = line.Type == "compacted"
		}
		switch line.Type {
		case "compacted":
		case "turn_context":
			if segmentStartsAtCheckpoint {
				if turnID := turnIDFromTurnContext(line.TurnContext); turnID != "" {
					segmentContextTurnID = turnID
				}
			}
		case "event_msg":
			if len(line.Payload) == 0 {
				continue
			}
			var payload rolloutEventPayload
			if err := json.Unmarshal(line.Payload, &payload); err != nil {
				continue
			}
			switch normalizeRolloutEventType(payload.Type) {
			case "turn_started":
				activeTurnID = firstNonEmptyString(payload.TurnID, payload.TurnIDCamel)
				segmentStarted = false
				segmentStartsAtCheckpoint = false
				segmentContextTurnID = ""
			case "turn_complete", "turn_aborted":
				turnID := firstNonEmptyString(payload.TurnID, payload.TurnIDCamel)
				if turnID == "" || activeTurnID == "" || activeTurnID == turnID {
					activeTurnID = ""
				}
				segmentStarted = false
				segmentStartsAtCheckpoint = false
				segmentContextTurnID = ""
			case "token_count":
				if len(payload.Info) == 0 {
					continue
				}
				tokenUsageInfo = cloneAnyMap(payload.Info)
				if total, ok := payload.Info["total_token_usage"].(map[string]any); ok && len(total) > 0 {
					latestTokenCountTotal = cloneAnyMap(total)
				}
				tokenUsageTurnID = activeTurnID
				if tokenUsageTurnID == "" && segmentStartsAtCheckpoint {
					tokenUsageTurnID = segmentContextTurnID
				}
			}
		}
	}
	if len(tokenUsageInfo) == 0 {
		return
	}
	if record.Metadata.Extra == nil {
		record.Metadata.Extra = map[string]any{}
	}
	record.Metadata.Extra["token_usage_info"] = tokenUsageInfo
	// Rust's restored TokenUsageInfo carries the thread's cumulative total from
	// the newest token_count event. Persist it on the record extra too so a
	// resumed turn's recorder and compacted token recompute stay on the newest
	// total instead of reverting to the pre-compaction baseline.
	if len(latestTokenCountTotal) > 0 {
		totalCopy := cloneAnyMap(latestTokenCountTotal)
		record.Metadata.Extra["total_token_usage"] = totalCopy
		if info, ok := record.Metadata.Extra["token_usage_info"].(map[string]any); ok && info != nil {
			info["total_token_usage"] = cloneAnyMap(totalCopy)
			record.Metadata.Extra["token_usage_info"] = info
		}
	}
	if tokenUsageTurnID != "" {
		record.Metadata.Extra["token_usage_turn_id"] = tokenUsageTurnID
	}
}

func applyTurnContextMetadata(metadata *session.Metadata, raw json.RawMessage) {
	if metadata == nil || len(raw) == 0 {
		return
	}
	var values map[string]any
	if err := json.Unmarshal(raw, &values); err != nil {
		return
	}
	if cwd := stringFromAny(values["cwd"]); cwd != "" {
		metadata.CWD = cwd
	}
	if model := stringFromAny(values["model"]); model != "" {
		metadata.Model = model
	}
	if approval := stringFromAny(values["approval_policy"]); approval != "" {
		metadata.ApprovalPolicy = approval
	}
	if sandbox := stringFromAny(values["sandbox_policy"]); sandbox != "" {
		metadata.SandboxPolicy = sandbox
	}
	if effort := stringFromAny(values["effort"]); effort != "" {
		if metadata.Extra == nil {
			metadata.Extra = map[string]any{}
		}
		metadata.Extra["effort"] = effort
	}
	if personality := stringFromAny(values["personality"]); personality != "" {
		if metadata.Extra == nil {
			metadata.Extra = map[string]any{}
		}
		metadata.Extra["personality"] = personality
	}
	if multiAgentVersion := stringFromAny(values["multi_agent_version"]); multiAgentVersion != "" {
		metadata.MultiAgentVersion = multiAgentVersion
	}
	if rawContext, ok := rawMapValue(values, "permission_profile"); ok {
		if metadata.Extra == nil {
			metadata.Extra = map[string]any{}
		}
		metadata.Extra["permission_profile"] = rawContext
	}
	if rawContext, ok := rawMapValue(values, "network"); ok {
		if metadata.Extra == nil {
			metadata.Extra = map[string]any{}
		}
		metadata.Extra["network"] = rawContext
	}
}

func sessionItemsFromRolloutLines(lines []Line, fallback time.Time) ([]session.Item, []session.TurnSnapshot) {
	reconstructed := reconstructRolloutHistory(lines, fallback)
	return reconstructed.Items, reconstructed.Turns
}

// ReviewHistoryItems reconstructs the original review evidence from a rollout,
// ignoring compaction replacements while still applying later rollback
// markers. Guardian reviews need the tool and user evidence that compaction
// removed from the model-facing history; the model window itself is reconstructed
// by sessionItemsFromRolloutLines, which intentionally resets at each checkpoint.
func ReviewHistoryItems(lines []Line, fallback time.Time) []session.Item {
	if len(lines) == 0 {
		return nil
	}
	reviewLines := make([]Line, 0, len(lines))
	for i := range lines {
		if lines[i].Type == "compacted" {
			continue
		}
		reviewLines = append(reviewLines, lines[i])
	}
	items, _ := sessionItemsFromRolloutLines(reviewLines, fallback)
	return items
}

// CompactedGuardianHistory returns the review transcript stored on the newest
// compaction checkpoint (Rust #42065). Older rollouts omit the optional field.
func CompactedGuardianHistory(lines []Line, fallback time.Time) []session.Item {
	rolledBackAfterCheckpoint := false
	for index := len(lines) - 1; index >= 0; index-- {
		if lines[index].ThreadRolledBack != nil {
			// A rollback after the checkpoint may have removed the checkpoint's
			// turn. Without the live review state, fail closed instead of
			// restoring evidence the user already reverted.
			rolledBackAfterCheckpoint = true
			continue
		}
		if lines[index].Type != "compacted" {
			continue
		}
		event := compactedEventFromPayload(lines[index].Payload)
		if event == nil || len(event.GuardianHistory) == 0 {
			continue
		}
		if rolledBackAfterCheckpoint {
			return nil
		}
		var rawItems []json.RawMessage
		if err := json.Unmarshal(event.GuardianHistory, &rawItems); err != nil {
			continue
		}
		items := make([]session.Item, 0, len(rawItems))
		for itemIndex, raw := range rawItems {
			item, ok := ItemFromLine(&Line{Type: "item", Item: raw})
			if !ok {
				continue
			}
			items = append(items, SessionItemFromRolloutItem(item, fallback, itemIndex))
		}
		return items
	}
	return nil
}

type rolloutReplayBuilder struct {
	items                           []session.Item
	turns                           []session.TurnSnapshot
	current                         *rolloutReplayTurn
	fallback                        time.Time
	nextItemIndex                   int
	rolloutOrdinal                  uint64
	sawCompactionInReplay           bool
	rollbackRemovedBeforeCompaction int
	// rolledBackTurnIDs tracks explicitly identified turns removed by a
	// thread_rolled_back marker. Compaction resets the replay window, so a
	// rollback after a compaction replacement must still be able to remove a
	// pre-compaction turn from the ordered turn index.
	rolledBackTurnIDs map[string]bool
	HistoryBase       []session.Item
	HistorySuffix     []session.Item
}

type rolloutReplayTurn struct {
	snapshot         session.TurnSnapshot
	itemCount        int
	openedExplicitly bool
	sawCompaction    bool
	// hasGeneratedID marks a turn the rollout opened without an explicit ID.
	// A late abort for an unknown turn may only fall back to such a turn.
	hasGeneratedID bool
}

type rolloutEventPayload struct {
	Type               string          `json:"type"`
	TurnID             string          `json:"turn_id"`
	TurnIDCamel        string          `json:"turnId"`
	RootTurnID         *string         `json:"root_turn_id"`
	RootTurnIDCamel    *string         `json:"rootTurnId"`
	ClientTurnID       *string         `json:"client_turn_id"`
	ClientTurnIDCamel  *string         `json:"clientTurnId"`
	StartedAt          *int64          `json:"started_at"`
	StartedAtCamel     *int64          `json:"startedAt"`
	CompletedAt        *int64          `json:"completed_at"`
	CompletedAtCamel   *int64          `json:"completedAt"`
	DurationMS         *int64          `json:"duration_ms"`
	DurationMSCamel    *int64          `json:"durationMs"`
	StartedAtMS        *int64          `json:"started_at_ms"`
	StartedAtMSCamel   *int64          `json:"startedAtMs"`
	CompletedAtMS      *int64          `json:"completed_at_ms"`
	CompletedAtMSCamel *int64          `json:"completedAtMs"`
	Message            string          `json:"message"`
	LastAgentMessage   *string         `json:"last_agent_message"`
	Error              json.RawMessage `json:"error"`
	Item               json.RawMessage `json:"item"`
	Info               map[string]any  `json:"info"`
	ClientID           *string         `json:"client_id"`
	ClientIDCamel      *string         `json:"clientId"`
	Images             []string        `json:"images"`
	ImageDetails       []any           `json:"image_details"`
	ImageDetailsCamel  []any           `json:"imageDetails"`
	LocalImages        []string        `json:"local_images"`
	LocalImagesCamel   []string        `json:"localImages"`
	TextElements       json.RawMessage `json:"text_elements"`
	TextElementsCamel  json.RawMessage `json:"textElements"`
	// TurnAttribution is the regular-turn provenance Rust #51402 persists on the
	// `turn_started` event. Absent on older records and non-regular tasks.
	TurnAttribution      *TurnAttribution `json:"turn_attribution"`
	TurnAttributionCamel *TurnAttribution `json:"turnAttribution"`
}

func newRolloutReplayBuilder(fallback time.Time) *rolloutReplayBuilder {
	return &rolloutReplayBuilder{
		items:         []session.Item{},
		fallback:      fallback,
		nextItemIndex: 1,
	}
}

func (b *rolloutReplayBuilder) finish() ([]session.Item, []session.TurnSnapshot) {
	if b == nil {
		return nil, nil
	}
	b.finishCurrentTurn()
	return b.items, b.turns
}

func (b *rolloutReplayBuilder) resetForCompactedReplacement() {
	// Preserve the ordered turn index across compaction: a later revert is
	// allowed to target a turn that happened before the compaction checkpoint.
	// Only the model-visible item window is reset.
	b.finishCurrentTurn()
	b.items = []session.Item{}
	b.current = nil
	b.nextItemIndex = 1
	b.sawCompactionInReplay = true
}

func (b *rolloutReplayBuilder) rollback(numTurns int) {
	if numTurns <= 0 {
		return
	}
	removedForCompactedHistory := numTurns
	b.finishCurrentTurn()
	b.items = rollbackSessionItems(b.items, numTurns)
	// Keep the ordered turn index consistent with the instruction-boundary
	// history cut. Non-user segments do not consume a rollback turn; surviving
	// turns before the cut stay recorded and removed ones are marked so later
	// attribution reads cannot resurrect them.
	remainingItems := b.items
	if len(b.turns) > 0 {
		keptTurns := len(b.turns)
		for keptTurns > 0 && len(instructionBoundaryTurnIDs(remainingItems)) < keptTurns {
			keptTurns--
		}
		if keptTurns < len(b.turns) {
			for _, turn := range b.turns[keptTurns:] {
				if turn.ID != "" && !isSyntheticRolloutTurn(turn.ID) {
					if b.rolledBackTurnIDs == nil {
						b.rolledBackTurnIDs = map[string]bool{}
					}
					b.rolledBackTurnIDs[turn.ID] = true
				}
			}
			b.turns = append([]session.TurnSnapshot(nil), b.turns[:keptTurns]...)
		}
	}
	if b.sawCompactionInReplay && removedForCompactedHistory > 0 {
		// A compaction replacement cleared the visible window; the rollback
		// marker still names turns that happened before the checkpoint. Keep
		// those identities in the ordered index so latest-turn lookups do not
		// resurrect a removed turn.
		b.rollbackRemovedBeforeCompaction += removedForCompactedHistory
	}
}

func instructionBoundaryTurnIDs(items []session.Item) map[string]bool {
	ids := map[string]bool{}
	for i := range items {
		if !sessionItemCountsAsInstructionBoundary(&items[i]) {
			continue
		}
		if id := firstNonEmptyString(
			stringFromMap(items[i].Metadata, "turnId"),
			stringFromMap(items[i].Metadata, "turn_id"),
			stringFromMap(items[i].Data, "turnId"),
			stringFromMap(items[i].Data, "turn_id"),
		); id != "" && !isSyntheticRolloutTurn(id) {
			ids[id] = true
		}
	}
	return ids
}

func (b *rolloutReplayBuilder) markCompacted(lineIndex int) {
	turn := b.ensureTurn(lineIndex)
	turn.sawCompaction = true
}

// markImportedCompaction tags the response item immediately preceding an
// imported checkpoint so a cold replay keeps the model-history truncation
// marker even though the checkpoint itself does not replace scrollback.
func (b *rolloutReplayBuilder) markImportedCompaction(lineIndex int) {
	if b == nil {
		return
	}
	for i := len(b.items) - 1; i >= 0; i-- {
		item := &b.items[i]
		if !session.ModelVisibleHistoryItem(item) || !session.HasResponseItemPayload(item) {
			continue
		}
		if !strings.EqualFold(strings.TrimSpace(item.Role), "user") || strings.TrimSpace(item.Text) == "" {
			continue
		}
		if item.Metadata == nil {
			item.Metadata = map[string]any{}
		}
		if item.Data == nil {
			item.Data = map[string]any{}
		}
		item.Metadata["externalImportCompaction"] = true
		item.Metadata["hiddenFromThread"] = true
		item.Metadata["responseOnly"] = true
		item.Metadata["compaction_output"] = true
		item.Metadata["kind"] = "compaction_summary"
		item.Data["externalImportCompaction"] = true
		item.Data["hiddenFromThread"] = true
		item.Data["responseOnly"] = true
		item.Data["compaction_output"] = true
		item.Data["kind"] = "compaction_summary"
		// The imported transcript keeps the summary's visible turn beside the
		// hidden model response item. Rust stores that turn as a UserMessage
		// event projection, which never enters model history; mark the replayed
		// projection so Go's single-item record keeps the same split.
		if i > 0 {
			if display := &b.items[i-1]; !session.HasResponseItemPayload(display) &&
				rolloutItemIsMessage(display) &&
				strings.EqualFold(strings.TrimSpace(rolloutMessageRole(display)), "user") &&
				strings.TrimSpace(display.Text) == strings.TrimSpace(item.Text) {
				if display.Metadata == nil {
					display.Metadata = map[string]any{}
				}
				display.Metadata["displayOnly"] = true
				display.Metadata["kind"] = "compaction_summary"
				display.Metadata["compaction_output"] = true
				if display.Data == nil {
					display.Data = map[string]any{}
				}
				display.Data["displayOnly"] = true
				display.Data["kind"] = "compaction_summary"
			}
		}
		return
	}
}

func (b *rolloutReplayBuilder) handleEventLine(line *Line, lineIndex int) bool {
	if b == nil || line == nil || len(line.Payload) == 0 {
		return false
	}
	var payload rolloutEventPayload
	if err := json.Unmarshal(line.Payload, &payload); err != nil {
		return false
	}
	switch normalizeRolloutEventType(payload.Type) {
	case "turn_started":
		b.handleTurnStarted(payload, lineIndex)
		return true
	case "turn_complete":
		b.handleTurnComplete(payload)
		return true
	case "turn_aborted":
		b.handleTurnAborted(payload, lineIndex)
		return true
	case "error":
		b.handleTurnError(payload, lineIndex)
		return true
	case "item_completed":
		b.handleItemCompleted(payload, line, lineIndex)
		return true
	case "user_message":
		b.handleUserMessage(payload, line, lineIndex)
		return true
	case "agent_message":
		b.handleAgentMessage(payload, line, lineIndex)
		return true
	default:
		return false
	}
}

func (b *rolloutReplayBuilder) handleTurnStarted(payload rolloutEventPayload, lineIndex int) {
	b.finishCurrentTurn()
	explicitTurnID := firstNonEmptyString(payload.TurnID, payload.TurnIDCamel)
	turnID := firstNonEmptyString(explicitTurnID, fmt.Sprintf("rollout-%d", lineIndex))
	rootTurnID := ""
	switch {
	case payload.RootTurnID != nil:
		rootTurnID = strings.TrimSpace(*payload.RootTurnID)
	case payload.RootTurnIDCamel != nil:
		rootTurnID = strings.TrimSpace(*payload.RootTurnIDCamel)
	}
	b.current = &rolloutReplayTurn{
		snapshot: session.TurnSnapshot{
			ID:           turnID,
			Status:       "inProgress",
			RootTurnID:   rootTurnID,
			ClientTurnID: rolloutEventClientTurnID(payload),
			StartedAt:    firstNonNilInt64(payload.StartedAt, payload.StartedAtCamel),
		},
		openedExplicitly: true,
		hasGeneratedID:   explicitTurnID == "",
	}
}

func (b *rolloutReplayBuilder) handleTurnComplete(payload rolloutEventPayload) {
	turnID := firstNonEmptyString(payload.TurnID, payload.TurnIDCamel)
	if turnID == "" && b.current != nil {
		turnID = b.current.snapshot.ID
	}
	rootTurnID := rolloutEventRootTurnID(payload)
	errorMessage, codexErrorInfo, hasTerminalError, readable := rolloutEventError(payload.Error)
	if !readable {
		// Rust #46482: a known classification with an invalid payload makes the
		// saved record unreadable, so the completion is not applied.
		return
	}
	if b.current != nil && turnID != "" && b.current.snapshot.ID != turnID && strings.HasPrefix(b.current.snapshot.ID, "rollout-") {
		b.current.snapshot.ID = turnID
	}
	apply := func(snapshot *session.TurnSnapshot) {
		if snapshot == nil {
			return
		}
		if rootTurnID != "" {
			snapshot.RootTurnID = rootTurnID
		}
		if clientTurnID := rolloutEventClientTurnID(payload); clientTurnID != "" {
			snapshot.ClientTurnID = clientTurnID
		}
		if hasTerminalError {
			snapshot.Status = "failed"
			snapshot.ErrorMessage = errorMessage
			snapshot.CodexErrorInfo = codexErrorInfo
		} else if snapshot.Status == "" || snapshot.Status == "completed" || snapshot.Status == "inProgress" {
			snapshot.Status = "completed"
		}
		snapshot.CompletedAt = firstNonNilInt64(payload.CompletedAt, payload.CompletedAtCamel)
		snapshot.DurationMS = firstNonNilInt64(payload.DurationMS, payload.DurationMSCamel)
	}
	if b.current != nil && (turnID == "" || b.current.snapshot.ID == turnID) {
		apply(&b.current.snapshot)
		b.finishCurrentTurn()
		return
	}
	for i := range b.turns {
		if b.turns[i].ID == turnID {
			apply(&b.turns[i])
			return
		}
	}
	if b.current != nil {
		apply(&b.current.snapshot)
		b.finishCurrentTurn()
	}
}

func (b *rolloutReplayBuilder) handleTurnAborted(payload rolloutEventPayload, lineIndex int) {
	turnID := firstNonEmptyString(payload.TurnID, payload.TurnIDCamel)
	rootTurnID := rolloutEventRootTurnID(payload)
	errorMessage, codexErrorInfo, hasError, readable := rolloutEventError(payload.Error)
	if !readable {
		return
	}
	apply := func(snapshot *session.TurnSnapshot) {
		if snapshot == nil {
			return
		}
		if rootTurnID != "" {
			snapshot.RootTurnID = rootTurnID
		}
		if clientTurnID := rolloutEventClientTurnID(payload); clientTurnID != "" {
			snapshot.ClientTurnID = clientTurnID
		}
		snapshot.Status = "interrupted"
		if hasError {
			snapshot.ErrorMessage = errorMessage
			snapshot.CodexErrorInfo = codexErrorInfo
		} else {
			snapshot.ErrorMessage = ""
			snapshot.CodexErrorInfo = nil
		}
		snapshot.CompletedAt = firstNonNilInt64(payload.CompletedAt, payload.CompletedAtCamel)
		snapshot.DurationMS = firstNonNilInt64(payload.DurationMS, payload.DurationMSCamel)
	}
	if b.current != nil && turnID != "" && b.current.snapshot.ID == turnID {
		apply(&b.current.snapshot)
		b.finishCurrentTurn()
		return
	}
	if turnID != "" {
		for i := range b.turns {
			if b.turns[i].ID == turnID {
				apply(&b.turns[i])
				return
			}
		}
	}
	// Rust #60700: fall back to the active turn only when the abort has no ID or
	// the active turn was opened with a generated ID. A late abort for an
	// unrelated turn must not interrupt an explicitly identified turn.
	if b.current != nil && (turnID == "" || b.current.hasGeneratedID || isSyntheticRolloutTurn(b.current.snapshot.ID)) {
		if turnID != "" && isSyntheticRolloutTurn(b.current.snapshot.ID) {
			// Go synthesizes a turn when the rollout never opened one; the abort
			// is then the only line that names it.
			b.current.snapshot.ID = turnID
		}
		apply(&b.current.snapshot)
		b.finishCurrentTurn()
		return
	}
	if turnID != "" {
		// The abort names a turn this rollout never observed; leave the
		// explicitly identified active turn untouched.
		return
	}
	if turnID == "" && len(b.items) > 0 {
		turnID = sessionItemTurnID(&b.items[len(b.items)-1], len(b.items)-1)
	}
	if turnID == "" {
		turnID = fmt.Sprintf("rollout-%d", lineIndex)
	}
	for i := range b.turns {
		if b.turns[i].ID == turnID {
			apply(&b.turns[i])
			return
		}
	}
	snapshot := session.TurnSnapshot{ID: turnID}
	apply(&snapshot)
	b.turns = append(b.turns, snapshot)
}

// rolloutEventRootTurnID reads the optional causal root Rust #51415 persists on
// completion and abort events; older writers omit it.
func rolloutEventRootTurnID(payload rolloutEventPayload) string {
	switch {
	case payload.RootTurnID != nil:
		return strings.TrimSpace(*payload.RootTurnID)
	case payload.RootTurnIDCamel != nil:
		return strings.TrimSpace(*payload.RootTurnIDCamel)
	default:
		return ""
	}
}

// rolloutEventClientTurnID reads the caller-supplied ID Rust #65807 persists on
// each lifecycle event. Older records omit both spellings and stay empty.
func rolloutEventClientTurnID(payload rolloutEventPayload) string {
	switch {
	case payload.ClientTurnID != nil:
		return strings.TrimSpace(*payload.ClientTurnID)
	case payload.ClientTurnIDCamel != nil:
		return strings.TrimSpace(*payload.ClientTurnIDCamel)
	default:
		return ""
	}
}

func (b *rolloutReplayBuilder) handleTurnError(payload rolloutEventPayload, lineIndex int) {
	errorMessage, codexErrorInfo, _, readable := rolloutEventError(payload.Error)
	if !readable {
		return
	}
	message := firstNonEmptyString(payload.Message, errorMessage)
	turn := b.ensureTurn(lineIndex)
	turn.snapshot.Status = "failed"
	turn.snapshot.ErrorMessage = message
	turn.snapshot.CodexErrorInfo = codexErrorInfo
	turn.openedExplicitly = true
}

func rolloutEventError(raw json.RawMessage) (message string, codexErrorInfo any, present bool, readable bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return "", nil, false, true
	}
	present = true
	var text string
	if err := json.Unmarshal(trimmed, &text); err == nil {
		return text, nil, true, true
	}
	var value struct {
		Message             string `json:"message"`
		CodexErrorInfo      any    `json:"codex_error_info"`
		CodexErrorInfoCamel any    `json:"codexErrorInfo"`
	}
	if err := json.Unmarshal(trimmed, &value); err != nil {
		return "", nil, true, true
	}
	classification := value.CodexErrorInfo
	if classification == nil {
		classification = value.CodexErrorInfoCamel
	}
	normalized, readable := normalizeCodexErrorInfoClassification(classification)
	return value.Message, normalized, true, readable
}

func (b *rolloutReplayBuilder) handleItemCompleted(payload rolloutEventPayload, line *Line, lineIndex int) {
	if len(payload.Item) == 0 {
		return
	}
	startedAtMS := firstNonNilInt64(payload.StartedAtMS, payload.StartedAtMSCamel)
	completedAtMS := firstNonNilInt64(payload.CompletedAtMS, payload.CompletedAtMSCamel)
	item, ok := sessionItemFromRolloutEventItem(payload.Item, line, lineIndex, completedAtMS)
	if !ok {
		return
	}
	if item.Data == nil {
		item.Data = map[string]any{}
	}
	if startedAtMS != nil {
		item.Data["startedAtMs"] = *startedAtMS
		item.Data["started_at_ms"] = *startedAtMS
	}
	if completedAtMS != nil {
		item.Data["completedAtMs"] = *completedAtMS
		item.Data["completed_at_ms"] = *completedAtMS
	}
	if item.Metadata == nil {
		item.Metadata = map[string]any{}
	}
	turnID := firstNonEmptyString(payload.TurnID, payload.TurnIDCamel)
	if turnID == "" && b.current != nil {
		turnID = b.current.snapshot.ID
	}
	if turnID != "" {
		item.Metadata["turnId"] = turnID
	}
	b.appendExistingItem(item)
}

func sessionItemFromRolloutEventItem(raw json.RawMessage, line *Line, lineIndex int, completedAtMS *int64) (session.Item, bool) {
	var item Item
	if err := json.Unmarshal(raw, &item); err != nil {
		return session.Item{}, false
	}
	var rawData map[string]any
	_ = json.Unmarshal(raw, &rawData)
	rawType := strings.TrimSpace(stringFromMap(rawData, "type"))
	item.Raw = append(json.RawMessage(nil), raw...)
	item.Type = normalizeRolloutItemType(item.Type)
	if item.Type == "" || (item.Type == "message" && rawType != "UserMessage" && rawType != "userMessage" && rawType != "user_message") {
		return session.Item{}, false
	}
	if item.Data == nil {
		item.Data = map[string]any{}
	}
	if rawData != nil {
		for key, value := range rawData {
			if _, ok := item.Data[key]; !ok {
				item.Data[key] = value
			}
		}
	}
	createdAt := lineItemCreatedAt(line, time.Time{})
	if completedAtMS != nil && *completedAtMS > 0 {
		createdAt = time.UnixMilli(*completedAtMS).UTC()
	}
	sessionItem := SessionItemFromRolloutItem(&item, createdAt, lineIndex)
	if sessionItem.ID == "" {
		return session.Item{}, false
	}
	return sessionItem, true
}

func (b *rolloutReplayBuilder) handleUserMessage(payload rolloutEventPayload, line *Line, lineIndex int) {
	if b.current != nil && !b.current.openedExplicitly && !(b.current.sawCompaction && b.current.itemCount == 0) {
		b.finishCurrentTurn()
	}
	turn := b.ensureTurn(lineIndex)
	item := session.Item{
		ID:        b.nextItemID(),
		Type:      "message",
		Role:      "user",
		Text:      payload.Message,
		CreatedAt: lineItemCreatedAt(line, b.fallback),
		Metadata:  map[string]any{"turnId": turn.snapshot.ID, "kind": "user_message"},
		Data:      map[string]any{},
		Content:   rolloutUserMessageContent(payload),
	}
	if clientID := firstNonNilString(payload.ClientID, payload.ClientIDCamel); clientID != "" {
		item.Data["clientId"] = clientID
		item.Data["client_id"] = clientID
	}
	if len(payload.TextElements) > 0 {
		item.Data["textElements"] = jsonRawToAny(payload.TextElements)
	}
	if len(payload.TextElementsCamel) > 0 {
		item.Data["textElements"] = jsonRawToAny(payload.TextElementsCamel)
	}
	if b.hasCanonicalEventMirror(item, "user_message") {
		return
	}
	b.appendGeneratedItem(item)
}

func (b *rolloutReplayBuilder) handleAgentMessage(payload rolloutEventPayload, line *Line, lineIndex int) {
	if strings.TrimSpace(payload.Message) == "" {
		return
	}
	turn := b.ensureTurn(lineIndex)
	item := session.Item{
		ID:        b.nextItemID(),
		Type:      "agent_message",
		Role:      "assistant",
		Text:      payload.Message,
		CreatedAt: lineItemCreatedAt(line, b.fallback),
		Metadata:  map[string]any{"turnId": turn.snapshot.ID, "kind": "agent_message"},
	}
	if payload.Message == ExternalSessionImportedMarker {
		// Rust persists the import completion placeholder as EventMsg::AgentMessage.
		// It is visible in the transcript but never part of model history, so the
		// rebuilt record item keeps the marker type and its display-only nature.
		item.Type = ExternalSessionImportedMarkerType
		item.Metadata["kind"] = "external_session_import_marker"
		item.Metadata["displayOnly"] = true
		b.appendGeneratedItem(item)
		return
	}
	if b.hasCanonicalEventMirror(item, "agent_message") {
		return
	}
	b.appendGeneratedItem(item)
}

func (b *rolloutReplayBuilder) ensureTurn(lineIndex int) *rolloutReplayTurn {
	if b.current == nil {
		b.current = &rolloutReplayTurn{
			snapshot: session.TurnSnapshot{
				ID:     fmt.Sprintf("rollout-%d", lineIndex),
				Status: "completed",
			},
		}
	}
	return b.current
}

func (b *rolloutReplayBuilder) finishCurrentTurn() {
	if b.current == nil {
		return
	}
	turn := b.current
	b.current = nil
	if turn.itemCount == 0 && !turn.openedExplicitly && !turn.sawCompaction {
		return
	}
	if turn.snapshot.Status == "" {
		turn.snapshot.Status = "completed"
	}
	b.turns = append(b.turns, turn.snapshot)
}

func (b *rolloutReplayBuilder) appendGeneratedItem(item session.Item) {
	item.CreatedAtOrdinal = b.rolloutOrdinal
	item.UpdatedAtOrdinal = b.rolloutOrdinal
	b.items = append(b.items, item)
	if b.current != nil {
		b.current.itemCount++
	}
}

func (b *rolloutReplayBuilder) appendExistingItem(item session.Item) {
	if item.Metadata == nil {
		item.Metadata = map[string]any{}
	}
	if firstNonEmptyString(stringFromMap(item.Metadata, "turnId"), stringFromMap(item.Metadata, "turn_id")) == "" {
		if id := firstNonEmptyString(stringFromMap(item.Data, "turnId"), stringFromMap(item.Data, "turn_id")); id != "" {
			item.Metadata["turnId"] = id
		}
	}
	if b.current != nil && firstNonEmptyString(stringFromMap(item.Metadata, "turnId"), stringFromMap(item.Metadata, "turn_id"), stringFromMap(item.Data, "turnId"), stringFromMap(item.Data, "turn_id")) == "" {
		item.Metadata["turnId"] = b.current.snapshot.ID
	}
	item.UpdatedAtOrdinal = b.rolloutOrdinal
	turnID := sessionItemTurnID(&item, len(b.items))
	// Rust records a message twice: the response_item that ContextManager
	// replays and the UserMessage/AgentMessage TurnItem that only feeds the
	// transcript. User input gets different ids on the two lines, so the twin is
	// matched by role and text within the turn.
	if index := b.rolloutMessageTwinIndex(&item, turnID); index >= 0 {
		existing := &b.items[index]
		if session.HasResponseItemPayload(existing) {
			mergeRolloutDisplayProjection(existing, &item)
			existing.UpdatedAtOrdinal = b.rolloutOrdinal
			return
		}
		// Rust writes AgentMessage before its response item; the recorded model
		// payload replaces the projection in place.
		if b.current != nil {
			replacedTurn := sessionItemTurnID(existing, index)
			if recorded := rolloutRecordedTurnID(&item); recorded != "" && isSyntheticRolloutTurn(replacedTurn) && b.current.snapshot.ID == replacedTurn {
				// The rollout never opened this turn; adopt the turn the
				// recorded item names instead of leaving the synthetic id.
				b.current.snapshot.ID = recorded
			}
		}
		item.Data = mergeRolloutItemMaps(item.Data, existing.Data)
		item.Metadata = mergeRolloutItemMaps(item.Metadata, existing.Metadata)
		item.CreatedAt = existing.CreatedAt
		item.CreatedAtOrdinal = existing.CreatedAtOrdinal
		b.items[index] = item
		return
	}
	for i := range b.items {
		if b.items[i].ID != item.ID || sessionItemTurnID(&b.items[i], i) != turnID {
			continue
		}
		// Rust writes one conversation item twice: a `response_item` line that
		// ContextManager replays and an `event_msg` TurnItem that only feeds the
		// transcript. Go's record is a single list, so the display projection
		// must never overwrite the recorded model payload.
		if mergeRolloutDisplayProjection(&b.items[i], &item) {
			b.items[i].UpdatedAtOrdinal = b.rolloutOrdinal
			return
		}
		item.CreatedAt = b.items[i].CreatedAt
		item.CreatedAtOrdinal = b.items[i].CreatedAtOrdinal
		if item.CreatedAtOrdinal == 0 {
			item.CreatedAtOrdinal = item.UpdatedAtOrdinal
		}
		b.items[i] = item
		return
	}
	if index := b.generatedEventMirrorIndex(item, turnID); index >= 0 {
		if b.current != nil {
			replacedTurn := sessionItemTurnID(&b.items[index], index)
			if isSyntheticRolloutTurn(replacedTurn) && b.current.snapshot.ID == replacedTurn {
				// The synthetic turn only existed to host the mirror; the
				// canonical item carries the real turn, so adopt it.
				b.current.snapshot.ID = turnID
			}
		}
		item.CreatedAt = b.items[index].CreatedAt
		item.CreatedAtOrdinal = b.items[index].CreatedAtOrdinal
		b.items[index] = item
		return
	}
	item.CreatedAtOrdinal = item.UpdatedAtOrdinal
	b.items = append(b.items, item)
	if b.current == nil {
		return
	}
	if sessionItemTurnID(&item, len(b.items)-1) == b.current.snapshot.ID {
		b.current.itemCount++
	}
}

// rolloutMessageTwinIndex finds the record item that carries the other rollout
// stream for the same message. Rust user input has a host-assigned id on the
// response item and a separate turn-item id, so role and text identify the twin.
func (b *rolloutReplayBuilder) rolloutMessageTwinIndex(item *session.Item, turnID string) int {
	if item == nil || !rolloutItemIsMessage(item) {
		return -1
	}
	incomingModel := session.HasResponseItemPayload(item)
	incomingSummary := sessionItemIsCompactionSummaryResponse(item)
	role := rolloutMessageRole(item)
	text := strings.TrimSpace(item.Text)
	for i := len(b.items) - 1; i >= 0; i-- {
		candidate := &b.items[i]
		if !rolloutItemIsMessage(candidate) {
			continue
		}
		if !rolloutTurnsMayPair(rolloutRecordedTurnID(candidate), rolloutRecordedTurnID(item)) {
			continue
		}
		if session.HasResponseItemPayload(candidate) == incomingModel {
			continue
		}
		if sessionItemIsCompactionSummaryResponse(candidate) != incomingSummary {
			continue
		}
		if rolloutMessageRole(candidate) != role || strings.TrimSpace(candidate.Text) != text {
			continue
		}
		if session.ImportedCompactionMarker(candidate) != session.ImportedCompactionMarker(item) {
			continue
		}
		if sessionItemIsCompactionOutputLike(candidate) != sessionItemIsCompactionOutputLike(item) {
			continue
		}
		if sessionItemIsCompactionSummaryResponse(candidate) != sessionItemIsCompactionSummaryResponse(item) {
			continue
		}
		return i
	}
	return -1
}

// rolloutRecordedTurnID reads the turn a rollout line recorded. Unlike
// sessionItemTurnID it never synthesizes one from the item index, so two items
// that never named a turn are still recognized as the same conversation turn.
func rolloutRecordedTurnID(item *session.Item) string {
	if item == nil {
		return ""
	}
	for _, key := range []string{"turnId", "turn_id"} {
		if value, ok := item.Metadata[key].(string); ok && strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
		if value, ok := item.Data[key].(string); ok && strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

// rolloutTurnsMayPair relaxes the turn match for the two rollout streams: a
// response item written before turn_started (or inside a fork prefix) carries
// no turn id, and the replay builder synthesizes one for turns the rollout never
// opened.
func rolloutTurnsMayPair(left string, right string) bool {
	if left == right {
		return true
	}
	if left == "" || right == "" {
		return true
	}
	return isSyntheticRolloutTurn(left) || isSyntheticRolloutTurn(right)
}

func rolloutItemIsMessage(item *session.Item) bool {
	if item == nil {
		return false
	}
	switch normalizeRolloutItemType(item.Type) {
	case "message", "agent_message", "assistant_message", "user_message":
		return true
	}
	return false
}

// rolloutMessageRole resolves the message role for both streams: record items
// carry it explicitly, while Rust TurnItems encode it in the type.
func sessionItemIsCompactionOutputLike(item *session.Item) bool {
	if item == nil {
		return false
	}
	if flag, _ := item.Metadata["compaction_output"].(bool); flag {
		return true
	}
	if flag, _ := item.Data["compaction_output"].(bool); flag {
		return true
	}
	return strings.EqualFold(strings.TrimSpace(stringFromMap(item.Metadata, "kind")), "compaction_summary") && session.HasResponseItemPayload(item)
}

// sessionItemIsCompactionSummaryResponse reports whether a model-visible
// response item is a compaction summary (Rust ResponseItemEnvelope with
// compaction_output / content_item_kinds == ["compaction.summary"]). External
// import stores that summary beside a visible display message with the same
// role and text; the two must never collapse into one rollout twin.
func sessionItemIsCompactionSummaryResponse(item *session.Item) bool {
	if item == nil || !session.HasResponseItemPayload(item) {
		return false
	}
	for _, kind := range sessionItemContentItemKinds(item) {
		if strings.TrimSpace(kind) == "compaction.summary" {
			return true
		}
	}
	if metadata := session.ItemHarnessMetadata(item); metadata != nil {
		if flag, _ := metadata["compaction_output"].(bool); flag {
			return true
		}
	}
	if flag, _ := item.Metadata["compaction_output"].(bool); flag {
		return true
	}
	if flag, _ := item.Data["compaction_output"].(bool); flag {
		return true
	}
	return false
}

func rolloutMessageRole(item *session.Item) string {
	if item == nil {
		return ""
	}
	if role := strings.ToLower(strings.TrimSpace(item.Role)); role != "" {
		return role
	}
	switch normalizeRolloutItemType(item.Type) {
	case "agent_message", "assistant_message":
		return "assistant"
	case "user_message", "message":
		return "user"
	}
	return ""
}

// mergeRolloutDisplayProjection folds a TurnItem display projection into the
// recorded model payload for the same item. Rust keeps the two streams apart
// (`RolloutItem::ResponseItem` is replayed by ContextManager, `EventMsg`
// TurnItems only drive the transcript); Go's record is one list, so the
// projection may add display fields but must never replace the model payload.
func mergeRolloutDisplayProjection(existing *session.Item, incoming *session.Item) bool {
	if existing == nil || incoming == nil || len(incoming.Raw) == 0 {
		return false
	}
	if !session.HasResponseItemPayload(existing) || session.HasResponseItemPayload(incoming) {
		return false
	}
	// Keep the recorded model payload (raw item, ids, text) and only adopt the
	// display fields the TurnItem projection adds: attachment references,
	// aggregated output, lifecycle metadata.
	existing.Data = mergeRolloutItemMaps(existing.Data, incoming.Data)
	existing.Metadata = mergeRolloutItemMaps(existing.Metadata, incoming.Metadata)
	return true
}

// mergeRolloutItemMaps returns base with the keys only extra defines. Values the
// recorded model payload set always win.
func mergeRolloutItemMaps(base map[string]any, extra map[string]any) map[string]any {
	if len(extra) == 0 {
		return base
	}
	merged := cloneAnyMap(base)
	if merged == nil {
		merged = map[string]any{}
	}
	for key, value := range extra {
		if _, ok := merged[key]; ok {
			continue
		}
		merged[key] = value
	}
	return merged
}

func (b *rolloutReplayBuilder) hasCanonicalEventMirror(item session.Item, kind string) bool {
	turnID := sessionItemTurnID(&item, len(b.items))
	for i := len(b.items) - 1; i >= 0; i-- {
		candidate := &b.items[i]
		// Only a recorded `response_item` can absorb the compatibility event.
		// The event half of the same message is a TurnItem projection, which is
		// not model-visible: Rust replays response items through ContextManager
		// and TurnItems only through the transcript.
		if !session.HasResponseItemPayload(candidate) {
			continue
		}
		// Go-written legacy rollouts emit the event mirror before its canonical
		// response item without a turn_started event, so the mirror carries a
		// synthetic "rollout-N" turn while the canonical carries the real turn.
		// Relax the turn match for synthetic mirrors so the canonical wins.
		if !isSyntheticRolloutTurn(turnID) && sessionItemTurnID(candidate, i) != turnID {
			continue
		}
		if rolloutItemsMirror(candidate, &item, kind) {
			return true
		}
	}
	return false
}

func (b *rolloutReplayBuilder) generatedEventMirrorIndex(item session.Item, turnID string) int {
	kind := ""
	switch item.Role {
	case "user":
		kind = "user_message"
	case "assistant":
		kind = "agent_message"
	default:
		return -1
	}
	for i := len(b.items) - 1; i >= 0; i-- {
		candidate := &b.items[i]
		if session.HasResponseItemPayload(candidate) {
			continue
		}
		candidateTurn := sessionItemTurnID(candidate, i)
		// Same synthetic-turn relaxation as hasCanonicalEventMirror: a mirror
		// hosted under a synthetic "rollout-N" turn is replaced by the canonical
		// response item regardless of the canonical's real turn.
		if !isSyntheticRolloutTurn(candidateTurn) && candidateTurn != turnID {
			continue
		}
		if sessionItemIsCompactionSummaryResponse(candidate) != sessionItemIsCompactionSummaryResponse(&item) {
			continue
		}
		if rolloutItemsMirror(candidate, &item, kind) {
			return i
		}
	}
	return -1
}

func rolloutItemsMirror(left *session.Item, right *session.Item, kind string) bool {
	if left == nil || right == nil || !rolloutItemIsMessage(left) || !rolloutItemIsMessage(right) {
		return false
	}
	// Rust never builds a transcript item from the `response_item` half of a
	// message, so that half carries neither Metadata "kind" nor the TurnItem
	// vocabulary. Resolve the event kind from role so the two halves still
	// identify the same message.
	if rolloutMessageKind(left) != kind || rolloutMessageKind(right) != kind {
		return false
	}
	return strings.TrimSpace(left.Role) == strings.TrimSpace(right.Role) &&
		strings.TrimSpace(left.Text) == strings.TrimSpace(right.Text)
}

// rolloutMessageKind resolves the compatibility-event kind of a message item.
// TurnItem projections record it in Metadata["kind"]; the response_item half of
// a message only records type and role.
func rolloutMessageKind(item *session.Item) string {
	if item == nil {
		return ""
	}
	if kind := strings.TrimSpace(stringFromMap(item.Metadata, "kind")); kind != "" {
		return kind
	}
	switch rolloutMessageRole(item) {
	case "user":
		return "user_message"
	case "assistant":
		return "agent_message"
	}
	return ""
}

// isSyntheticRolloutTurn reports whether a turn id was synthesized by the
// replay builder (ensureTurn) because the rollout had no turn_started event.
func isSyntheticRolloutTurn(turnID string) bool {
	return strings.HasPrefix(strings.TrimSpace(turnID), "rollout-")
}

func (b *rolloutReplayBuilder) nextItemID() string {
	id := fmt.Sprintf("item-%d", b.nextItemIndex)
	b.nextItemIndex++
	return id
}

func normalizeRolloutEventType(value string) string {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "task_started", "turn_started", "turnstarted":
		return "turn_started"
	case "task_complete", "turn_complete", "turncomplete":
		return "turn_complete"
	case "turn_aborted", "turnaborted":
		return "turn_aborted"
	case "error":
		return "error"
	case "item_completed", "itemcompleted":
		return "item_completed"
	case "token_count", "tokencount":
		return "token_count"
	case "user_message", "usermessage":
		return "user_message"
	case "agent_message", "agentmessage":
		return "agent_message"
	default:
		return strings.ToLower(strings.TrimSpace(value))
	}
}

func rolloutUserMessageContent(payload rolloutEventPayload) []session.ContentPart {
	content := []session.ContentPart{}
	textElements := payload.TextElements
	if !rolloutTextElementsPresent(textElements) {
		textElements = payload.TextElementsCamel
	}
	if strings.TrimSpace(payload.Message) != "" || rolloutTextElementsPresent(textElements) {
		content = append(content, session.ContentPart{Type: "input_text", Text: payload.Message})
	}
	imageDetails := payload.ImageDetails
	if len(imageDetails) == 0 {
		imageDetails = payload.ImageDetailsCamel
	}
	for i, image := range payload.Images {
		if strings.TrimSpace(image) == "" {
			continue
		}
		content = append(content, session.ContentPart{Type: "input_image", ImageURL: strings.TrimSpace(image), Detail: stringPtrFromAnyAt(imageDetails, i)})
	}
	return content
}

// rolloutTextElementsPresent reports whether a legacy payload carries at least
// one text element. Blank prose with an element must remain a text content item.
func rolloutTextElementsPresent(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return false
	}
	var elements []json.RawMessage
	if err := json.Unmarshal(trimmed, &elements); err == nil {
		return len(elements) > 0
	}
	return true
}

func firstNonNilInt64(values ...*int64) *int64 {
	for _, value := range values {
		if value == nil {
			continue
		}
		cloned := *value
		return &cloned
	}
	return nil
}

func firstNonNilString(values ...*string) string {
	for _, value := range values {
		if value == nil || strings.TrimSpace(*value) == "" {
			continue
		}
		return strings.TrimSpace(*value)
	}
	return ""
}

func jsonRawToAny(raw json.RawMessage) any {
	if len(raw) == 0 {
		return nil
	}
	var value any
	if err := json.Unmarshal(raw, &value); err != nil {
		return nil
	}
	return value
}

func stringPtrFromAnyAt(values []any, index int) *string {
	if index < 0 || index >= len(values) {
		return nil
	}
	value := stringFromAny(values[index])
	if strings.TrimSpace(value) == "" {
		return nil
	}
	value = strings.TrimSpace(value)
	return &value
}

// rollbackSessionItems mirrors Rust ContextManager::drop_last_n_user_turns.
// Rollbacks cut the model-visible history at instruction-turn boundaries rather
// than grouping items by synthetic turn IDs: contextual developer/user updates
// immediately above the cut are trimmed, while session-prefix items before the
// first instruction turn survive and session-end realtime inputs remain saved
// context instead of consuming a rollback turn.
func rollbackSessionItems(items []session.Item, numTurns int) []session.Item {
	if numTurns <= 0 || len(items) == 0 {
		return append([]session.Item(nil), items...)
	}
	positions := make([]int, 0, 4)
	for i := range items {
		if sessionItemCountsAsInstructionBoundary(&items[i]) {
			positions = append(positions, i)
		}
	}
	if len(positions) == 0 {
		return append([]session.Item(nil), items...)
	}
	firstInstructionTurn := positions[0]
	cut := firstInstructionTurn
	if numTurns < len(positions) {
		cut = positions[len(positions)-numTurns]
	}
	cut = trimPreTurnContextUpdates(items, firstInstructionTurn, cut)
	out := append([]session.Item(nil), items[:cut]...)
	if cut == firstInstructionTurn {
		if firstTurnID := firstNonEmptyString(
			stringFromMap(items[firstInstructionTurn].Metadata, "turnId"),
			stringFromMap(items[firstInstructionTurn].Metadata, "turn_id"),
			stringFromMap(items[firstInstructionTurn].Data, "turnId"),
			stringFromMap(items[firstInstructionTurn].Data, "turn_id"),
		); firstTurnID != "" {
			out = filterRolledBackDeveloperInstructions(out, firstTurnID)
		}
	}
	return out
}

func trimPreTurnContextUpdates(items []session.Item, firstInstructionTurn, cut int) int {
	for cut > firstInstructionTurn {
		previous := &items[cut-1]
		if sessionItemRealtimeSessionEndInput(previous) {
			break
		}
		response := sessionItemResponsePayload(previous)
		if response == nil {
			break
		}
		role := strings.ToLower(strings.TrimSpace(response.role))
		switch role {
		case "developer":
			kinds := sessionItemContentItemKinds(previous)
			contextual := eventmap.ContextualDevFragments(response.content, kinds)
			contextualCount := 0
			for _, matched := range contextual {
				if matched {
					contextualCount++
				}
			}
			if contextualCount == 0 {
				return cut
			}
			cut--
		case "user":
			if !eventmap.IsContextualUserMessageContent(response.content) {
				return cut
			}
			cut--
		default:
			return cut
		}
	}
	return cut
}

func filterRolledBackDeveloperInstructions(items []session.Item, firstTurnID string) []session.Item {
	retained := make([]session.Item, 0, len(items))
	for i := range items {
		item := items[i]
		turnID := firstNonEmptyString(
			stringFromMap(item.Metadata, "turnId"),
			stringFromMap(item.Metadata, "turn_id"),
			stringFromMap(item.Data, "turnId"),
			stringFromMap(item.Data, "turn_id"),
		)
		response := sessionItemResponsePayload(&item)
		if turnID != firstTurnID || response == nil || strings.ToLower(strings.TrimSpace(response.role)) != "developer" {
			retained = append(retained, item)
			continue
		}
		if filterModelSwitchAndPersistentModeContent(&item, response) {
			retained = append(retained, item)
		}
	}
	return retained
}

func filterModelSwitchAndPersistentModeContent(item *session.Item, response *parsedSessionMessage) bool {
	if item == nil || response == nil {
		return false
	}
	kinds := sessionItemContentItemKinds(item)
	kept := make([]session.ContentPart, 0, len(response.content))
	keptEventContent := 0
	keptKinds := make([]string, 0, len(response.content))
	for index, part := range response.content {
		remove := part.Kind == eventmap.ContentInputText && isModelSwitchOrPersistentModeText(part.Text)
		if !remove {
			keptEventContent++
			if index < len(kinds) {
				keptKinds = append(keptKinds, kinds[index])
			}
		}
	}
	if keptEventContent == len(response.content) {
		return true
	}
	if keptEventContent == 0 {
		return false
	}
	// Rewrite the raw payload with the surviving fragments, keeping positional
	// content_item_kinds aligned with the removed fragments.
	for _, part := range response.content {
		if part.Kind != eventmap.ContentInputText || !isModelSwitchOrPersistentModeText(part.Text) {
			kept = append(kept, session.ContentPart{Type: string(part.Kind), Text: part.Text})
		}
	}
	rawParts := make([]map[string]any, 0, len(kept))
	for _, part := range kept {
		rawParts = append(rawParts, map[string]any{"type": part.Type, "text": part.Text})
	}
	object := map[string]any{}
	if len(item.Raw) > 0 {
		if json.Unmarshal(item.Raw, &object) != nil || object == nil {
			return true
		}
	} else {
		object["id"] = item.ID
		object["type"] = "message"
		object["role"] = "developer"
	}
	object["content"] = rawParts
	if len(keptKinds) > 0 {
		passthrough, _ := object["internal_chat_message_metadata_passthrough"].(map[string]any)
		if passthrough == nil {
			passthrough = map[string]any{}
		}
		passthrough["content_item_kinds"] = keptKinds
		object["internal_chat_message_metadata_passthrough"] = passthrough
	}
	encoded, err := json.Marshal(object)
	if err != nil {
		return true
	}
	item.Raw = encoded
	item.Content = kept
	item.Text = ""
	for _, part := range kept {
		if part.Type == "input_text" {
			item.Text = part.Text
			break
		}
	}
	if metadata := cloneAnyMap(item.Metadata); metadata != nil {
		metadata["rawResponseItem"] = jsonRawToAny(encoded)
		item.Metadata = metadata
	}
	return true
}

func isModelSwitchOrPersistentModeText(text string) bool {
	trimmed := strings.TrimSpace(text)
	return (strings.HasPrefix(trimmed, "<model_switch>") && strings.HasSuffix(trimmed, "</model_switch>")) ||
		(strings.HasPrefix(trimmed, "<persistent_mode>") && strings.HasSuffix(trimmed, "</persistent_mode>"))
}

type parsedSessionMessage struct {
	role    string
	content []eventmap.ContentItem
}

func sessionItemHarnessRealtimeSessionEndInput(item *session.Item) bool {
	if item == nil {
		return false
	}
	for _, metadata := range []map[string]any{item.Data, item.Metadata} {
		if metadata == nil {
			continue
		}
		value, ok := metadata["harness_metadata"]
		if !ok || value == nil {
			continue
		}
		if raw, ok := sessionItemHarnessMetadataRaw(value); ok && lineItemHarnessRealtimeSessionEndInput(raw) {
			return true
		}
	}
	if len(item.Raw) > 0 {
		var object map[string]any
		if json.Unmarshal(item.Raw, &object) == nil && object != nil {
			for _, container := range []map[string]any{
				object,
				mapValue(object, "metadata"),
				mapValue(object, "harness_metadata"),
				mapValue(object, "internal_chat_message_metadata_passthrough"),
			} {
				if container == nil {
					continue
				}
				if value, ok := container["realtime_session_end_input"].(bool); ok && value {
					return true
				}
			}
		}
	}
	return false
}

func sessionItemHarnessMetadataRaw(value any) (json.RawMessage, bool) {
	switch typed := value.(type) {
	case json.RawMessage:
		if rawJSONNull(typed) {
			return nil, false
		}
		return typed, true
	case []byte:
		if len(bytes.TrimSpace(typed)) == 0 {
			return nil, false
		}
		return json.RawMessage(typed), true
	case string:
		if strings.TrimSpace(typed) == "" {
			return nil, false
		}
		return json.RawMessage(typed), true
	default:
		encoded, err := json.Marshal(typed)
		if err != nil || rawJSONNull(encoded) {
			return nil, false
		}
		return encoded, true
	}
}

func sessionItemRealtimeSessionEndInput(item *session.Item) bool {
	return sessionItemHarnessRealtimeSessionEndInput(item)
}

func sessionItemResponsePayload(item *session.Item) *parsedSessionMessage {
	if item == nil {
		return nil
	}
	if len(item.Raw) > 0 {
		var object map[string]any
		if json.Unmarshal(item.Raw, &object) == nil && object != nil && !legacyRolloutItemWrapper(object) {
			rawMessage, ok := parsedSessionMessageFromObject(object)
			if !ok {
				return nil
			}
			return rawMessage
		}
	}
	// No model-visible raw payload: fall back to the session item shape only
	// for message-like items.
	normalized := normalizeRolloutItemType(item.Type)
	if normalized != "message" && normalized != "agent_message" && normalized != "assistant_message" && normalized != "user_message" {
		return nil
	}
	role := strings.ToLower(strings.TrimSpace(item.Role))
	if role == "" {
		role = rolloutMessageRole(item)
	}
	if normalized == "agent_message" || normalized == "assistant_message" {
		if item.Role == "" {
			role = "assistant"
		}
	}
	parts := make([]eventmap.ContentItem, 0, len(item.Content))
	for _, part := range item.Content {
		parts = append(parts, eventmap.ContentItem{Kind: eventmap.ContentKind(strings.ToLower(strings.TrimSpace(part.Type))), Text: part.Text})
	}
	if len(parts) == 0 && strings.TrimSpace(item.Text) != "" {
		parts = append(parts, eventmap.ContentItem{Kind: eventmap.ContentInputText, Text: item.Text})
	}
	return &parsedSessionMessage{role: role, content: parts}
}

func parsedSessionMessageFromObject(object map[string]any) (*parsedSessionMessage, bool) {
	rawType := strings.ToLower(strings.TrimSpace(stringFromAny(object["type"])))
	if rawType == "agent_message" || rawType == "agentmessage" {
		// A true ResponseItem::AgentMessage is an instruction boundary. A Go
		// assistant message normalized to agent_message carries role=assistant
		// or Message shape instead and is handled below.
		encoded, err := json.Marshal(object)
		if err != nil || !isRolloutAgentMessageItem(encoded) {
			return nil, false
		}
		return &parsedSessionMessage{role: "agent_message"}, true
	}
	if rawType != "message" {
		return nil, false
	}
	role := strings.ToLower(strings.TrimSpace(stringFromAny(object["role"])))
	rawContent, exists := object["content"]
	if !exists || rawContent == nil {
		return nil, false
	}
	encoded, err := json.Marshal(rawContent)
	if err != nil {
		return nil, false
	}
	content, ok := rawRolloutContentItems(encoded)
	if !ok {
		return nil, false
	}
	return &parsedSessionMessage{role: role, content: content}, true
}

func sessionItemContentItemKinds(item *session.Item) []string {
	if item == nil {
		return nil
	}
	if len(item.Raw) > 0 {
		var object map[string]any
		if json.Unmarshal(item.Raw, &object) == nil {
			if passthrough := mapValue(object, "internal_chat_message_metadata_passthrough"); passthrough != nil {
				if kinds := rolloutStringSlice(passthrough["content_item_kinds"]); kinds != nil {
					return kinds
				}
				if kinds := rolloutStringSlice(passthrough["contentItemKinds"]); kinds != nil {
					return kinds
				}
			}
		}
	}
	if len(item.Content) > 0 {
		kinds := make([]string, 0, len(item.Content))
		for _, part := range item.Content {
			kinds = append(kinds, part.Type)
		}
		if len(kinds) > 0 {
			return kinds
		}
	}
	return nil
}

func rolloutStringSlice(value any) []string {
	switch typed := value.(type) {
	case []string:
		return append([]string(nil), typed...)
	case []any:
		out := make([]string, 0, len(typed))
		for _, entry := range typed {
			text, ok := entry.(string)
			if !ok {
				return nil
			}
			out = append(out, text)
		}
		return out
	default:
		return nil
	}
}

func sessionItemCountsAsInstructionBoundary(item *session.Item) bool {
	if item == nil || sessionItemHarnessRealtimeSessionEndInput(item) {
		return false
	}
	if len(item.Raw) > 0 {
		var object map[string]any
		if json.Unmarshal(item.Raw, &object) == nil && object != nil && !legacyRolloutItemWrapper(object) {
			rawType := strings.ToLower(strings.TrimSpace(stringFromAny(object["type"])))
			if rawType == "agent_message" || rawType == "agentmessage" {
				if role := strings.ToLower(strings.TrimSpace(stringFromAny(object["role"]))); role == "assistant" {
					encoded, err := json.Marshal(object["content"])
					if err != nil {
						return false
					}
					content, ok := rawRolloutContentItems(encoded)
					return ok && isInterAgentInstructionContent(content)
				}
				encoded, err := json.Marshal(object)
				if err != nil {
					return false
				}
				return isRolloutAgentMessageItem(encoded)
			}
			if rawType == "message" {
				role := strings.ToLower(strings.TrimSpace(stringFromAny(object["role"])))
				if role != "user" && role != "assistant" {
					return false
				}
				rawContent, exists := object["content"]
				if !exists || rawContent == nil {
					return false
				}
				encoded, err := json.Marshal(rawContent)
				if err != nil {
					return false
				}
				content, ok := rawRolloutContentItems(encoded)
				if !ok {
					return false
				}
				if eventmap.IsContextualUserMessageContent(content) {
					return false
				}
				if role == "assistant" {
					return isInterAgentInstructionContent(content)
				}
				for _, part := range content {
					if part.Kind == eventmap.ContentInputText && strings.HasPrefix(part.Text, compact.SummaryPrefix+"\n") {
						return false
					}
				}
				return true
			}
			return false
		}
	}
	normalized := normalizeRolloutItemType(item.Type)
	if normalized == "agent_message" {
		// In the session item view, ordinary assistant messages are normalized
		// to agent_message. Without a recorded raw ResponseItem payload they are
		// transcript projections, not instruction boundaries.
		return false
	}
	if normalized != "message" && normalized != "user_message" && normalized != "assistant_message" {
		return false
	}
	role := strings.ToLower(strings.TrimSpace(item.Role))
	if role == "" {
		role = rolloutMessageRole(item)
	}
	if role != "user" && role != "assistant" {
		return false
	}
	content := make([]eventmap.ContentItem, 0, len(item.Content))
	for _, part := range item.Content {
		content = append(content, eventmap.ContentItem{Kind: eventmap.ContentKind(strings.ToLower(strings.TrimSpace(part.Type))), Text: part.Text})
	}
	if len(content) == 0 && strings.TrimSpace(item.Text) != "" {
		content = append(content, eventmap.ContentItem{Kind: eventmap.ContentInputText, Text: item.Text})
	}
	if eventmap.IsContextualUserMessageContent(content) {
		return false
	}
	if role == "assistant" {
		return isInterAgentInstructionContent(content)
	}
	for _, part := range content {
		if part.Kind == eventmap.ContentInputText && strings.HasPrefix(part.Text, compact.SummaryPrefix+"\n") {
			return false
		}
	}
	return true
}

func sessionItemTurnID(item *session.Item, index int) string {
	if item != nil {
		if value, ok := item.Metadata["turnId"].(string); ok && strings.TrimSpace(value) != "" {
			return value
		}
		if value, ok := item.Metadata["turn_id"].(string); ok && strings.TrimSpace(value) != "" {
			return value
		}
		if value, ok := item.Data["turnId"].(string); ok && strings.TrimSpace(value) != "" {
			return value
		}
		if value, ok := item.Data["turn_id"].(string); ok && strings.TrimSpace(value) != "" {
			return value
		}
	}
	return fmt.Sprintf("turn-%d", index+1)
}

func SessionItemFromRolloutItem(item *Item, createdAt time.Time, index int) session.Item {
	if item == nil {
		return session.Item{}
	}
	if rawCreateTime, ok := responseItemCreateTimeFromRaw(item.Raw); ok {
		createdAt = rawCreateTime
	}
	itemType := normalizeRolloutItemType(item.Type)
	role := item.Role
	if itemType == "message" && role == "assistant" {
		itemType = "agent_message"
	}
	if itemType == "message" && role == "" {
		role = "user"
	}
	text := firstNonEmptyString(item.Text, textFromRolloutContent(item.Content))
	if itemType == "reasoning" && text == "" {
		text = stringsFromAny(item.Data["summary"])
	}
	metadata := cloneAnyMap(item.Metadata)
	if metadata == nil {
		metadata = map[string]any{}
	}
	if len(item.Raw) > 0 {
		var raw any
		if err := json.Unmarshal(item.Raw, &raw); err == nil {
			metadata["rawResponseItem"] = raw
		}
	}
	// Legacy or synthetic session items without a stored response payload
	// still need the summary classification visible to replay consumers.
	if metadata["kind"] == nil {
		if kind := firstNonEmptyString(stringFromMap(item.Data, "kind"), stringFromMap(item.Metadata, "kind")); kind != "" {
			metadata["kind"] = kind
		}
	}
	if turnID := firstNonEmptyString(stringFromMap(item.Metadata, "turnId"), stringFromMap(item.Metadata, "turn_id"), stringFromMap(item.Data, "turnId"), stringFromMap(item.Data, "turn_id")); turnID != "" {
		metadata["turnId"] = turnID
	}
	sessionItem := session.Item{
		ID:             firstNonEmptyString(item.ID, fallbackItemID(index)),
		Type:           firstNonEmptyString(itemType, "raw_response_item"),
		Role:           role,
		Text:           text,
		Name:           item.Name,
		CallID:         item.CallID,
		Content:        sessionContentPartsFromRollout(item.Content),
		Data:           cloneAnyMap(item.Data),
		Raw:            append(json.RawMessage(nil), item.Raw...),
		CreatedAt:      createdAt,
		ResponseID:     item.ResponseID,
		ResponseItemID: item.ResponseItemID,
		Metadata:       metadata,
	}
	if sessionItem.Role == "user" && strings.HasPrefix(strings.TrimSpace(sessionItem.Text), "<turn_aborted>") {
		sessionItem.Metadata["kind"] = "turn_aborted"
	}
	normalizeComplexSessionItemFromRollout(&sessionItem, item)
	return sessionItem
}

func responseItemCreateTimeFromRaw(raw json.RawMessage) (time.Time, bool) {
	if len(raw) == 0 {
		return time.Time{}, false
	}
	var object map[string]any
	if json.Unmarshal(raw, &object) != nil {
		return time.Time{}, false
	}
	metadata, _ := object["internal_chat_message_metadata_passthrough"].(map[string]any)
	createTime := responseItemMetadataCreateTime(metadata)
	return createTime, !createTime.IsZero()
}

func normalizeComplexSessionItemFromRollout(out *session.Item, item *Item) {
	if out == nil || item == nil {
		return
	}
	if out.Data == nil {
		out.Data = map[string]any{}
	}
	raw := map[string]any{}
	if len(item.Raw) > 0 {
		_ = json.Unmarshal(item.Raw, &raw)
	}
	for key, value := range raw {
		if _, ok := out.Data[key]; !ok {
			out.Data[key] = value
		}
	}
	itemType := normalizeRolloutItemType(firstNonEmptyString(out.Type, stringFromMap(raw, "type")))
	if itemType != "" {
		out.Type = itemType
	}
	switch itemType {
	case "mcpToolCall", "mcp_tool_call":
		markRolloutMCPItem(out, raw)
	case "dynamicToolCall", "dynamic_tool_call":
		markRolloutDynamicItem(out, raw)
	case "fileChange", "file_change":
		markRolloutFileChangeItem(out, raw)
	case "commandExecution", "command_execution":
		markRolloutCommandItem(out, raw)
	case "function_call", "custom_tool_call", "tool_search_call":
		normalizeRolloutToolCall(out, raw)
	case "function_call_output", "custom_tool_call_output", "tool_search_output", "tool_output":
		normalizeRolloutToolOutput(out, raw)
	}
}

func normalizeRolloutToolCall(out *session.Item, raw map[string]any) {
	name := firstNonEmptyString(out.Name, stringFromMap(out.Data, "name"), stringFromMap(raw, "name"))
	if name != "" {
		out.Name = name
		out.Data["name"] = name
	}
	if out.CallID == "" {
		out.CallID = firstNonEmptyString(stringFromMap(out.Data, "call_id"), stringFromMap(out.Data, "callId"), stringFromMap(raw, "call_id"), stringFromMap(raw, "callId"), out.ID)
	}
	if strings.TrimSpace(out.Text) == "" {
		out.Text = rolloutResponseValueText(firstAny(raw, "arguments", "input", "rawArguments", "raw_arguments"))
	}
	if rawType := normalizeRolloutItemType(stringFromMap(raw, "type")); rawType == "mcpToolCall" || rawType == "mcp_tool_call" {
		markRolloutMCPItem(out, raw)
		return
	}
	if rawType := normalizeRolloutItemType(stringFromMap(raw, "type")); rawType == "dynamicToolCall" || rawType == "dynamic_tool_call" {
		markRolloutDynamicItem(out, raw)
		return
	}
	if rawType := normalizeRolloutItemType(stringFromMap(raw, "type")); rawType == "fileChange" || rawType == "file_change" {
		markRolloutFileChangeItem(out, raw)
		return
	}
	if name == "apply_patch" || strings.HasSuffix(name, ".apply_patch") {
		out.Data["fileChange"] = true
		if changes := rolloutChangesFromAny(firstPresentAny(raw, out.Data, "changes", "fileChanges", "file_changes")); len(changes) > 0 {
			out.Data["changes"] = changes
		}
		return
	}
	if server, tool := splitRolloutToolName(name); server != "" && tool != "" && !rolloutLooksLikeShellTool(name) {
		out.Data["mcpToolCall"] = true
		out.Data["server"] = firstNonEmptyString(stringFromMap(out.Data, "server"), server)
		out.Data["tool"] = firstNonEmptyString(stringFromMap(out.Data, "tool"), tool)
	}
}

func normalizeRolloutToolOutput(out *session.Item, raw map[string]any) {
	// A standalone named function-call output has no call_id: its id is the
	// TurnItem/ResponseItem identity, never a tool-call pairing key. Only
	// legacy paired outputs (no name, no call_id) fall back to their id.
	if strings.TrimSpace(out.Name) == "" {
		out.Name = firstNonEmptyString(stringFromMap(raw, "name"), stringFromMap(out.Data, "name"))
	}
	if out.CallID == "" {
		out.CallID = firstNonEmptyString(stringFromMap(out.Data, "call_id"), stringFromMap(out.Data, "callId"), stringFromMap(raw, "call_id"), stringFromMap(raw, "callId"))
		if out.CallID == "" && strings.TrimSpace(out.Name) == "" {
			out.CallID = firstNonEmptyString(out.ID, stringFromMap(raw, "id"))
		}
	}
	if out.Data == nil {
		out.Data = map[string]any{}
	}
	if name := strings.TrimSpace(out.Name); name != "" {
		out.Name = name
		if _, exists := out.Data["name"]; !exists {
			out.Data["name"] = name
		}
	}
	copyFirstRolloutValue(out.Data, raw, "namespace", "namespace")
	if value, exists := raw["kind"]; exists {
		if _, present := out.Data["kind"]; !present {
			out.Data["kind"] = value
		}
	}
	if value, exists := raw["is_steer"]; exists {
		if _, present := out.Data["is_steer"]; !present {
			out.Data["is_steer"] = value
		}
	}
	if value, exists := raw["isSteer"]; exists {
		if _, present := out.Data["isSteer"]; !present {
			out.Data["isSteer"] = value
		}
	}
	if strings.TrimSpace(out.Text) == "" {
		out.Text = rolloutResponseValueText(firstAny(raw, "output", "body"))
	}
	if output, exists := raw["output"]; exists {
		if _, present := out.Data["output"]; !present {
			out.Data["output"] = output
		}
	}
	if rolloutBoolFromAny(firstPresentAny(raw, out.Data, "mcpToolCall", "mcp_tool_call")) {
		markRolloutMCPItem(out, raw)
		return
	}
	if rolloutBoolFromAny(firstPresentAny(raw, out.Data, "dynamicToolCall", "dynamic_tool_call")) {
		markRolloutDynamicItem(out, raw)
		return
	}
	if rolloutBoolFromAny(firstPresentAny(raw, out.Data, "fileChange", "file_change")) || out.Name == "apply_patch" {
		markRolloutFileChangeItem(out, raw)
		return
	}
	if result := mapFromAny(firstPresentAny(raw, out.Data, "result")); result != nil {
		if rolloutBoolFromAny(result["isError"]) || rolloutBoolFromAny(result["is_error"]) {
			out.Data["success"] = false
		}
		if _, ok := out.Data["content"]; !ok {
			if content, exists := result["content"]; exists {
				out.Data["content"] = content
			}
		}
		if _, ok := out.Data["structuredContent"]; !ok {
			if content, exists := result["structuredContent"]; exists {
				out.Data["structuredContent"] = content
			}
		}
		if _, ok := out.Data["_meta"]; !ok {
			if meta, exists := result["_meta"]; exists {
				out.Data["_meta"] = meta
			}
		}
	}
}

func rolloutResponseValueText(value any) string {
	switch typed := value.(type) {
	case nil:
		return ""
	case string:
		return typed
	case []ContentPart:
		return textFromRolloutContent(typed)
	case []any:
		parts := make([]string, 0, len(typed))
		for _, entry := range typed {
			if text := rolloutResponseValueText(entry); strings.TrimSpace(text) != "" {
				parts = append(parts, text)
			}
		}
		return strings.Join(parts, "\n")
	case map[string]any:
		for _, key := range []string{"body", "text", "content", "output"} {
			if text := rolloutResponseValueText(typed[key]); strings.TrimSpace(text) != "" {
				return text
			}
		}
		encoded, err := json.Marshal(typed)
		if err != nil {
			return ""
		}
		return string(encoded)
	default:
		encoded, err := json.Marshal(typed)
		if err != nil {
			return ""
		}
		return string(encoded)
	}
}

func markRolloutMCPItem(out *session.Item, raw map[string]any) {
	out.Type = firstNonEmptyString(out.Type, "function_call")
	out.Data["mcpToolCall"] = true
	copyFirstRolloutValue(out.Data, raw, "server", "server")
	copyFirstRolloutValue(out.Data, raw, "tool", "tool")
	copyFirstRolloutValue(out.Data, raw, "environmentId", "environmentId", "environment_id")
	copyFirstRolloutValue(out.Data, raw, "arguments", "arguments")
	copyFirstRolloutValue(out.Data, raw, "appContext", "appContext", "app_context")
	copyFirstRolloutValue(out.Data, raw, "mcpAppResourceUri", "mcpAppResourceUri", "mcp_app_resource_uri")
	copyFirstRolloutValue(out.Data, raw, "mcpAppUi", "mcpAppUi", "mcp_app_ui")
	copyFirstRolloutValue(out.Data, raw, "pluginId", "pluginId", "plugin_id")
	copyFirstRolloutValue(out.Data, raw, "result", "result")
	copyFirstRolloutValue(out.Data, raw, "error", "error")
	copyFirstRolloutValue(out.Data, raw, "durationMs", "durationMs", "duration_ms")
	if out.Name == "" {
		if server := stringFromMap(out.Data, "server"); server != "" {
			if tool := stringFromMap(out.Data, "tool"); tool != "" {
				out.Name = server + "." + tool
			}
		}
	}
	if _, ok := out.Data["success"]; !ok {
		switch strings.TrimSpace(stringFromMap(out.Data, "status")) {
		case "failed":
			out.Data["success"] = false
		case "completed":
			out.Data["success"] = true
		}
	}
}

func markRolloutDynamicItem(out *session.Item, raw map[string]any) {
	out.Data["dynamicToolCall"] = true
	copyFirstRolloutValue(out.Data, raw, "namespace", "namespace")
	copyFirstRolloutValue(out.Data, raw, "tool", "tool")
	copyFirstRolloutValue(out.Data, raw, "arguments", "arguments")
	copyFirstRolloutValue(out.Data, raw, "contentItems", "contentItems", "content_items")
	copyFirstRolloutValue(out.Data, raw, "success", "success")
	copyFirstRolloutValue(out.Data, raw, "error", "error")
	copyFirstRolloutValue(out.Data, raw, "durationMs", "durationMs", "duration_ms")
	if out.Name == "" {
		out.Name = joinRolloutNamespaceTool(stringFromMap(out.Data, "namespace"), stringFromMap(out.Data, "tool"))
	}
}

func markRolloutFileChangeItem(out *session.Item, raw map[string]any) {
	out.Data["fileChange"] = true
	copyFirstRolloutValue(out.Data, raw, "status", "status")
	copyFirstRolloutValue(out.Data, raw, "environmentCwd", "environment_cwd", "environmentCwd")
	if changes := rolloutChangesFromAny(firstPresentAny(raw, out.Data, "changes", "fileChanges", "file_changes")); len(changes) > 0 {
		out.Data["changes"] = changes
	}
	if out.Name == "" {
		out.Name = "apply_patch"
	}
}

func markRolloutCommandItem(out *session.Item, raw map[string]any) {
	copyFirstRolloutValue(out.Data, raw, "command", "command")
	copyFirstRolloutValue(out.Data, raw, "cwd", "cwd")
	copyFirstRolloutValue(out.Data, raw, "processId", "processId", "process_id")
	copyFirstRolloutValue(out.Data, raw, "source", "source")
	copyFirstRolloutValue(out.Data, raw, "status", "status")
	copyFirstRolloutValue(out.Data, raw, "commandActions", "commandActions", "command_actions")
	copyFirstRolloutValue(out.Data, raw, "aggregatedOutput", "aggregatedOutput", "aggregated_output")
	copyFirstRolloutValue(out.Data, raw, "exitCode", "exitCode", "exit_code")
	copyFirstRolloutValue(out.Data, raw, "durationMs", "durationMs", "duration_ms")
	if command := rolloutCommandStringFromAny(firstPresentAny(raw, out.Data, "command")); command != "" {
		out.Data["command"] = command
	}
	if cwd := rolloutPathStringFromAny(firstPresentAny(raw, out.Data, "cwd")); cwd != "" {
		out.Data["cwd"] = cwd
	}
	if durationMS, ok := rolloutDurationMSFromAny(firstPresentAny(raw, out.Data, "duration")); ok {
		out.Data["durationMs"] = durationMS
		out.Data["duration_ms"] = durationMS
	}
	if durationMS, ok := rolloutInt64FromAny(firstPresentAny(raw, out.Data, "durationMs", "duration_ms")); ok {
		out.Data["durationMs"] = durationMS
		out.Data["duration_ms"] = durationMS
	}
	if _, ok := out.Data["commandActions"]; !ok {
		if actions := rolloutCommandActionsFromAny(firstPresentAny(raw, out.Data, "parsed_cmd", "parsedCmd"), rolloutPathStringFromAny(firstPresentAny(raw, out.Data, "cwd"))); len(actions) > 0 {
			out.Data["commandActions"] = actions
			out.Data["command_actions"] = actions
		}
	}
	if output := rawStringFromMap(out.Data, "aggregatedOutput"); strings.TrimSpace(output) != "" && out.Text == "" {
		out.Text = output
	}
}

func normalizeRolloutItemType(value string) string {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "usermessage", "user_message":
		return "message"
	case "agentmessage", "agent_message":
		return "agent_message"
	case "hookprompt", "hook_prompt":
		return "hookPrompt"
	case "plan":
		return "plan"
	case "reasoning":
		return "reasoning"
	case "commandexecution", "command_execution":
		return "commandExecution"
	case "dynamictoolcall", "dynamic_tool_call":
		return "dynamicToolCall"
	case "collabagenttoolcall", "collab_agent_tool_call":
		return "collabAgentToolCall"
	case "subagentactivity", "sub_agent_activity":
		return "subAgentActivity"
	case "websearch", "web_search":
		return "webSearch"
	case "imageview", "image_view":
		return "imageView"
	case "sleep":
		return "sleep"
	case "imagegeneration", "image_generation":
		return "imageGeneration"
	case "filechange", "file_change":
		return "fileChange"
	case "mcptoolcall", "mcp_tool_call":
		return "mcpToolCall"
	case "contextcompaction", "context_compaction":
		return "contextCompaction"
	case "functioncalloutput", "function_call_output":
		return "function_call_output"
	case "enteredreviewmode", "entered_review_mode":
		return "enteredReviewMode"
	case "exitedreviewmode", "exited_review_mode":
		return "exitedReviewMode"
	default:
		return strings.TrimSpace(value)
	}
}

func rolloutCommandStringFromAny(value any) string {
	switch typed := value.(type) {
	case string:
		return strings.TrimSpace(typed)
	case []string:
		return rolloutShellJoin(typed)
	case []any:
		args := make([]string, 0, len(typed))
		for _, entry := range typed {
			text, ok := entry.(string)
			if !ok {
				return ""
			}
			args = append(args, text)
		}
		return rolloutShellJoin(args)
	default:
		return ""
	}
}

func rolloutShellJoin(args []string) string {
	if len(args) == 0 {
		return ""
	}
	quoted := make([]string, 0, len(args))
	for _, arg := range args {
		quoted = append(quoted, rolloutShellQuote(arg))
	}
	return strings.Join(quoted, " ")
}

func rolloutShellQuote(value string) string {
	if value == "" {
		return "''"
	}
	if !strings.ContainsAny(value, " \t\r\n'\"\\$`!&|;<>(){}[]*?") {
		return value
	}
	return "'" + strings.ReplaceAll(value, "'", "'\\''") + "'"
}

func rolloutPathStringFromAny(value any) string {
	switch typed := value.(type) {
	case string:
		return strings.TrimSpace(typed)
	case map[string]any:
		for _, key := range []string{"path", "abs", "value", "uri"} {
			if text := stringFromMap(typed, key); text != "" {
				return text
			}
		}
	default:
		if mapped := mapFromAny(value); mapped != nil {
			return rolloutPathStringFromAny(mapped)
		}
	}
	return ""
}

func rolloutDurationMSFromAny(value any) (int64, bool) {
	switch typed := value.(type) {
	case string:
		if parsed, err := time.ParseDuration(strings.TrimSpace(typed)); err == nil {
			return parsed.Milliseconds(), true
		}
		return rolloutInt64FromAny(typed)
	case map[string]any:
		secs, _ := rolloutInt64FromAny(firstPresentAny(typed, nil, "secs", "seconds"))
		nanos, _ := rolloutInt64FromAny(firstPresentAny(typed, nil, "nanos", "nanoseconds"))
		if secs != 0 || nanos != 0 {
			return secs*1000 + nanos/int64(time.Millisecond), true
		}
		return rolloutInt64FromAny(firstPresentAny(typed, nil, "millis", "milliseconds", "ms"))
	default:
		return rolloutInt64FromAny(value)
	}
}

func rolloutInt64FromAny(value any) (int64, bool) {
	switch typed := value.(type) {
	case int:
		return int64(typed), true
	case int64:
		return typed, true
	case int32:
		return int64(typed), true
	case uint:
		return int64(typed), true
	case uint64:
		if typed > uint64(^uint64(0)>>1) {
			return 0, false
		}
		return int64(typed), true
	case float64:
		return int64(typed), true
	case json.Number:
		value, err := typed.Int64()
		return value, err == nil
	case string:
		parsed, err := strconv.ParseInt(strings.TrimSpace(typed), 10, 64)
		return parsed, err == nil
	default:
		return 0, false
	}
}

func rolloutCommandActionsFromAny(value any, cwd string) []map[string]any {
	switch typed := value.(type) {
	case []map[string]any:
		out := make([]map[string]any, 0, len(typed))
		for _, action := range typed {
			normalized := rolloutCommandActionFromMap(action, cwd)
			if len(normalized) > 0 {
				out = append(out, normalized)
			}
		}
		return out
	case []any:
		out := make([]map[string]any, 0, len(typed))
		for _, entry := range typed {
			action := rolloutCommandActionFromMap(mapFromAny(entry), cwd)
			if len(action) > 0 {
				out = append(out, action)
			}
		}
		return out
	default:
		if mapped := mapFromAny(value); mapped != nil {
			action := rolloutCommandActionFromMap(mapped, cwd)
			if len(action) > 0 {
				return []map[string]any{action}
			}
		}
		return nil
	}
}

func rolloutCommandActionFromMap(value map[string]any, cwd string) map[string]any {
	if value == nil {
		return nil
	}
	actionType := strings.ToLower(strings.TrimSpace(stringFromMap(value, "type")))
	command := firstNonEmptyString(stringFromMap(value, "command"), stringFromMap(value, "cmd"))
	switch actionType {
	case "read":
		out := map[string]any{"type": "read", "command": command}
		if name := stringFromMap(value, "name"); name != "" {
			out["name"] = name
		}
		if path := rolloutPathStringFromAny(value["path"]); path != "" {
			if resolved, err := utils.ResolveExecutorPath(cwd, path); err == nil {
				out["path"] = resolved.Value
			} else {
				out["path"] = path
			}
		}
		return out
	case "listfiles", "list_files":
		out := map[string]any{"type": "listFiles", "command": command}
		if path := rolloutPathStringFromAny(value["path"]); path != "" {
			out["path"] = path
		}
		return out
	case "search":
		out := map[string]any{"type": "search", "command": command}
		if query := stringFromMap(value, "query"); query != "" {
			out["query"] = query
		}
		if path := rolloutPathStringFromAny(value["path"]); path != "" {
			out["path"] = path
		}
		return out
	case "unknown":
		return map[string]any{"type": "unknown", "command": command}
	default:
		if command == "" {
			return nil
		}
		return map[string]any{"type": "unknown", "command": command}
	}
}

func cloneStringPtr(value *string) *string {
	if value == nil {
		return nil
	}
	cloned := *value
	return &cloned
}

func itemTime(createdAt time.Time, fallback time.Time) time.Time {
	if !createdAt.IsZero() {
		return createdAt.UTC()
	}
	if !fallback.IsZero() {
		return fallback.UTC()
	}
	return time.Now().UTC()
}

func parseMetaTimestamp(value string) time.Time {
	if parsed, err := time.Parse(time.RFC3339Nano, value); err == nil {
		return parsed.UTC()
	}
	if parsed, err := time.Parse(time.RFC3339, value); err == nil {
		return parsed.UTC()
	}
	return time.Time{}
}

func lineItemCreatedAt(line *Line, fallback time.Time) time.Time {
	if line != nil {
		if parsed, err := time.Parse(time.RFC3339Nano, line.Timestamp); err == nil {
			return parsed.UTC()
		}
	}
	if !fallback.IsZero() {
		return fallback.UTC()
	}
	return time.Now().UTC()
}

func sessionContentPartsFromRollout(content []ContentPart) []session.ContentPart {
	if len(content) == 0 {
		return nil
	}
	out := make([]session.ContentPart, 0, len(content))
	for i := range content {
		out = append(out, session.ContentPart{
			Type:     content[i].Type,
			Text:     content[i].Text,
			ImageURL: content[i].ImageURL,
			FileID:   content[i].FileID,
			AudioURL: content[i].AudioURL,
			Detail:   cloneStringPtr(content[i].Detail),
		})
	}
	return out
}

func textFromRolloutContent(content []ContentPart) string {
	parts := make([]string, 0, len(content))
	for i := range content {
		if content[i].Text != "" {
			parts = append(parts, content[i].Text)
		}
	}
	return strings.Join(parts, "\n")
}

func previewFromSessionItems(items []session.Item) string {
	for i := range items {
		// Rust #63603 preview_from_rollout_items: only real user input counts, so
		// an AGENTS.md instruction block never becomes the thread preview.
		if preview, ok := session.UserMessagePreview(&items[i]); ok {
			return preview
		}
	}
	for i := range items {
		// Rust #50462: a recognized delegated tool output supplies the preview so
		// a delegated thread stays discoverable before any user follow-up.
		if preview, ok := session.DelegatedItemPreview(&items[i]); ok {
			return preview
		}
		if session.IsContextualUserMessage(&items[i]) {
			continue
		}
		if strings.TrimSpace(items[i].Text) != "" {
			return strings.TrimSpace(items[i].Text)
		}
	}
	return ""
}

func stringsFromAny(value any) string {
	switch typed := value.(type) {
	case []string:
		return strings.Join(typed, "\n")
	case []any:
		parts := make([]string, 0, len(typed))
		for _, entry := range typed {
			if text, ok := entry.(string); ok {
				parts = append(parts, text)
			}
		}
		return strings.Join(parts, "\n")
	default:
		return ""
	}
}

func stringFromMap(values map[string]any, key string) string {
	if values == nil {
		return ""
	}
	value, ok := values[key]
	if !ok {
		return ""
	}
	if text, ok := value.(string); ok {
		return strings.TrimSpace(text)
	}
	return ""
}

func rawStringFromMap(values map[string]any, key string) string {
	if values == nil {
		return ""
	}
	value, ok := values[key]
	if !ok {
		return ""
	}
	if text, ok := value.(string); ok {
		return text
	}
	return ""
}

func stringFromAny(value any) string {
	if text, ok := value.(string); ok {
		return strings.TrimSpace(text)
	}
	return ""
}

func rawMapValue(values map[string]any, key string) (map[string]any, bool) {
	if values == nil {
		return nil, false
	}
	raw, ok := values[key]
	if !ok {
		return nil, false
	}
	value, ok := raw.(map[string]any)
	return value, ok
}

func firstPresentAny(primary map[string]any, fallback map[string]any, keys ...string) any {
	for _, key := range keys {
		if primary != nil {
			if value, ok := primary[key]; ok {
				return value
			}
		}
		if fallback != nil {
			if value, ok := fallback[key]; ok {
				return value
			}
		}
	}
	return nil
}

func copyFirstRolloutValue(target map[string]any, source map[string]any, targetKey string, sourceKeys ...string) {
	if target == nil {
		return
	}
	if _, ok := target[targetKey]; ok {
		return
	}
	for _, key := range sourceKeys {
		if source != nil {
			if value, ok := source[key]; ok {
				target[targetKey] = value
				return
			}
		}
		if value, ok := target[key]; ok {
			target[targetKey] = value
			return
		}
	}
}

func mapFromAny(value any) map[string]any {
	switch typed := value.(type) {
	case map[string]any:
		return typed
	default:
		data, err := json.Marshal(typed)
		if err != nil {
			return nil
		}
		var decoded map[string]any
		if err := json.Unmarshal(data, &decoded); err != nil {
			return nil
		}
		return decoded
	}
}

func rolloutBoolFromAny(value any) bool {
	switch typed := value.(type) {
	case bool:
		return typed
	case string:
		return strings.EqualFold(strings.TrimSpace(typed), "true")
	default:
		return false
	}
}

func rolloutLooksLikeShellTool(name string) bool {
	switch strings.TrimSpace(name) {
	case "shell", "exec_command", "apply_patch":
		return true
	default:
		return false
	}
}

func splitRolloutToolName(name string) (string, string) {
	name = strings.TrimSpace(name)
	index := strings.Index(name, ".")
	if index <= 0 || index+1 >= len(name) {
		return "", ""
	}
	return name[:index], name[index+1:]
}

func joinRolloutNamespaceTool(namespace string, tool string) string {
	namespace = strings.TrimSpace(namespace)
	tool = strings.TrimSpace(tool)
	if namespace == "" {
		return tool
	}
	if tool == "" {
		return namespace
	}
	return namespace + "." + tool
}

func rolloutChangesFromAny(value any) []map[string]any {
	switch typed := value.(type) {
	case nil:
		return nil
	case []map[string]any:
		return append([]map[string]any(nil), typed...)
	case []any:
		changes := make([]map[string]any, 0, len(typed))
		for _, entry := range typed {
			change := rolloutChangeFromAny(entry)
			if len(change) > 0 {
				changes = append(changes, change)
			}
		}
		return changes
	case map[string]any:
		changes := make([]map[string]any, 0, len(typed))
		for path, rawChange := range typed {
			change := rolloutChangeFromAny(rawChange)
			if stringFromMap(change, "path") == "" {
				change["path"] = path
			}
			if len(change) > 0 {
				changes = append(changes, change)
			}
		}
		return changes
	default:
		data, err := json.Marshal(typed)
		if err != nil {
			return nil
		}
		var array []map[string]any
		if err := json.Unmarshal(data, &array); err == nil {
			return rolloutChangesFromAny(array)
		}
		var object map[string]any
		if err := json.Unmarshal(data, &object); err == nil {
			return rolloutChangesFromAny(object)
		}
		return nil
	}
}

func rolloutChangeFromAny(value any) map[string]any {
	change := mapFromAny(value)
	if change == nil {
		return nil
	}
	out := cloneAnyMap(change)
	if _, ok := out["path"]; !ok {
		if path := firstNonEmptyString(stringFromMap(change, "filePath"), stringFromMap(change, "file_path"), stringFromMap(change, "file")); path != "" {
			out["path"] = path
		}
	}
	if _, ok := out["kind"]; !ok {
		out["kind"] = rolloutPatchKindFromChange(change)
	} else if kind := mapFromAny(out["kind"]); kind != nil {
		out["kind"] = normalizeRolloutPatchKind(kind)
	} else if kind := stringFromAny(out["kind"]); kind != "" {
		out["kind"] = normalizeRolloutPatchKind(map[string]any{"type": kind})
	}
	if _, ok := out["diff"]; !ok {
		if diff := firstNonBlankRawString(rawStringFromMap(change, "unified_diff"), rawStringFromMap(change, "unifiedDiff"), rawStringFromMap(change, "content")); diff != "" {
			out["diff"] = diff
		}
	}
	return out
}

func rolloutPatchKindFromChange(change map[string]any) map[string]any {
	if change == nil {
		return map[string]any{"type": "update"}
	}
	if kind := stringFromMap(change, "type"); kind != "" {
		return normalizeRolloutPatchKind(map[string]any{
			"type":      kind,
			"move_path": firstNonEmptyString(stringFromMap(change, "move_path"), stringFromMap(change, "movePath")),
		})
	}
	if _, ok := change["Add"]; ok {
		return map[string]any{"type": "add"}
	}
	if _, ok := change["add"]; ok {
		return map[string]any{"type": "add"}
	}
	if _, ok := change["Delete"]; ok {
		return map[string]any{"type": "delete"}
	}
	if _, ok := change["delete"]; ok {
		return map[string]any{"type": "delete"}
	}
	return normalizeRolloutPatchKind(map[string]any{
		"type":      "update",
		"move_path": firstNonEmptyString(stringFromMap(change, "move_path"), stringFromMap(change, "movePath")),
	})
}

func normalizeRolloutPatchKind(kind map[string]any) map[string]any {
	kindType := strings.TrimSpace(stringFromMap(kind, "type"))
	switch kindType {
	case "add", "delete":
		return map[string]any{"type": kindType}
	default:
		out := map[string]any{"type": "update"}
		if movePath := firstNonEmptyString(stringFromMap(kind, "move_path"), stringFromMap(kind, "movePath")); movePath != "" {
			out["move_path"] = movePath
		}
		return out
	}
}

func firstNonEmptyString(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

func firstNonBlankRawString(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

func fallbackItemID(index int) string {
	return fmt.Sprintf("rollout-item-%d", index+1)
}

func errEmptyRollout(path string) error {
	return fmt.Errorf("rollout is empty: %s", path)
}

func errMissingSessionMeta(path string) error {
	return fmt.Errorf("rollout session metadata not found: %s", path)
}

// metadataReadError carries Rust's bounded metadata scan reason while
// preserving the underlying error for callers that need the details.
type metadataReadError struct {
	Reason string
	Err    error
}

func (e *metadataReadError) Error() string {
	if e == nil || e.Err == nil {
		return "rollout session metadata could not be read"
	}
	return e.Err.Error()
}

func (e *metadataReadError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// metadataReadReason returns Rust's bounded diagnostic reason; errors without a
// classified metadata failure are I/O errors.
func metadataReadReason(err error) string {
	var metadataErr *metadataReadError
	if errors.As(err, &metadataErr) && strings.TrimSpace(metadataErr.Reason) != "" {
		return metadataErr.Reason
	}
	return "io"
}

func validateThreadHistoryMode(mode string) error {
	switch mode {
	case "", "legacy", "paginated":
		return nil
	default:
		return fmt.Errorf("invalid session metadata history_mode %q: expected `legacy` or `paginated`", mode)
	}
}

// AppendRealtimeItems persists canonical realtime timeline items as
// `realtime_item` rollout records, preserving the caller's event order
// (Rust RolloutItem::RealtimeItem, #41924).
func AppendRealtimeItems(recorder *Recorder, items []json.RawMessage, now time.Time) error {
	if recorder == nil {
		return nil
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	timestamp := now.UTC().Format(time.RFC3339Nano)
	for i, payload := range items {
		if len(payload) == 0 {
			continue
		}
		line := Line{
			Type:      "realtime_item",
			Timestamp: timestamp,
			Payload:   append(json.RawMessage(nil), payload...),
		}
		if err := recorder.AppendLine(line); err != nil {
			return fmt.Errorf("append realtime item %d: %w", i, err)
		}
	}
	return nil
}
