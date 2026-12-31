package appserver

import (
	"encoding/json"
	"fmt"
	"strings"
	"unicode/utf8"
)

// Keep the same amount of command output and truncation marker as codex-apps
// so reconnecting does not change what the user sees (Rust #69534).
const (
	commandOutputCharLimit  = 20000
	truncatedOutputPrefix   = "[output truncated]\n"
	liveTurnItemIndexCutoff = 32
)

// completedAgentMessageRetention controls how much completed assistant content
// remains in a live turn snapshot. Mirrors Rust
// CompletedAgentMessageRetention.
type completedAgentMessageRetention int

const (
	completedAgentMessageKeepAll completedAgentMessageRetention = iota
	completedAgentMessageKeepLatestText
)

// liveItemRetention mirrors Rust ItemRetention.
type liveItemRetention struct {
	inProgressOnly bool
	completedAgent completedAgentMessageRetention
}

// liveThreadProjection tracks the current turn and its unfinished items for
// best-effort replay on reconnect. It is a direct port of Rust's
// LiveThreadProjection state machine.
type liveThreadProjection struct {
	currentTurn *liveTurn
	retention   liveItemRetention
}

// liveTurn mirrors Rust LiveTurn.
type liveTurn struct {
	threadID                string
	eventTurnID             string
	turn                    Turn
	itemIndex               *liveTurnItemIndex
	evictableAgentMessageID *string
	evictedAgentMessageIDs  map[string]struct{}
}

type liveTurnItemIndex struct {
	positions map[string]int
}

func newLiveTurnItemIndex() *liveTurnItemIndex {
	return &liveTurnItemIndex{}
}

func (idx *liveTurnItemIndex) push(items *[]ThreadItem, item ThreadItem) {
	if idx == nil || idx.positions == nil {
		*items = append(*items, item)
		return
	}
	if _, exists := idx.positions[item.ID]; !exists {
		idx.positions[item.ID] = len(*items)
	}
	*items = append(*items, item)
}

func (idx *liveTurnItemIndex) position(items []ThreadItem, id string) int {
	if idx == nil {
		return -1
	}
	if idx.positions == nil && len(items) >= liveTurnItemIndexCutoff {
		positions := make(map[string]int, len(items))
		for i := range items {
			if _, exists := positions[items[i].ID]; !exists {
				positions[items[i].ID] = i
			}
		}
		idx.positions = positions
	}
	return idx.lookup(items, id)
}

func (idx *liveTurnItemIndex) lookup(items []ThreadItem, id string) int {
	if idx == nil {
		return -1
	}
	if idx.positions != nil {
		if pos, ok := idx.positions[id]; ok {
			return pos
		}
		return -1
	}
	for i := range items {
		if items[i].ID == id {
			return i
		}
	}
	return -1
}

func (idx *liveTurnItemIndex) remove(items *[]ThreadItem, id string) {
	if idx == nil {
		return
	}
	before := len(*items)
	filtered := (*items)[:0]
	for i := range *items {
		if (*items)[i].ID != id {
			filtered = append(filtered, (*items)[i])
		}
	}
	*items = filtered
	if len(*items) != before {
		idx.positions = nil
	}
}

func liveAllItemsProjection() *liveThreadProjection {
	return &liveThreadProjection{
		retention: liveItemRetention{completedAgent: completedAgentMessageKeepAll},
	}
}

func liveInProgressItemsOnlyProjection() *liveThreadProjection {
	return &liveThreadProjection{
		retention: liveItemRetention{inProgressOnly: true},
	}
}

func (p *liveThreadProjection) setCompletedAgentMessageRetention(retention completedAgentMessageRetention) {
	if p == nil || p.retention.inProgressOnly {
		return
	}
	p.retention.completedAgent = retention
}

func (p *liveThreadProjection) reset() {
	if p == nil {
		return
	}
	p.currentTurn = nil
}

// observe applies one canonical notification before it is sent to clients.
func (p *liveThreadProjection) observe(method NotificationMethod, params any) {
	if p == nil || params == nil {
		return
	}
	switch method {
	case NotificationTurnStarted:
		if n, ok := params.(*TurnStartedNotification); ok && n != nil {
			p.startTurn(n, n.Turn.ID)
		}
	case NotificationTurnCompleted:
		if n, ok := params.(*TurnCompletedNotification); ok && n != nil {
			if p.currentTurn != nil && p.currentTurn.eventTurnID == n.Turn.ID {
				p.reset()
			}
		}
	case NotificationItemStarted:
		if n, ok := params.(*ItemStartedNotification); ok && n != nil {
			p.upsertItemNotification(n.ThreadID, n.TurnID, n.Item, n.inProcessItem, false, n.StartedAtMS, 0)
		}
	case NotificationItemCompleted:
		if n, ok := params.(*ItemCompletedNotification); ok && n != nil {
			p.upsertItemNotification(n.ThreadID, n.TurnID, n.Item, n.inProcessItem, true, 0, n.CompletedAtMS)
		}
	case NotificationAgentMessageDelta:
		if n, ok := params.(*AgentMessageDeltaNotification); ok && n != nil {
			p.updateItem(n.TurnID, n.ItemID, func(item *ThreadItem) {
				if normalizedThreadItemType(item.Type) == "agentMessage" {
					item.Text += n.Delta
				}
			})
		}
	case NotificationPlanDelta:
		if n, ok := params.(*DeltaNotification); ok && n != nil {
			p.updateItem(n.TurnID, n.ItemID, func(item *ThreadItem) {
				if normalizedThreadItemType(item.Type) == "plan" {
					item.Text += n.Delta
				}
			})
		}
	case NotificationReasoningSummaryTextDelta:
		if n, ok := params.(*ReasoningSummaryTextDeltaNotification); ok && n != nil {
			p.updateItem(n.TurnID, n.ItemID, func(item *ThreadItem) {
				if normalizedThreadItemType(item.Type) == "reasoning" {
					appendLiveIndexedText(item, "summary", n.SummaryIndex, n.Delta)
				}
			})
		}
	case NotificationReasoningSummaryPartAdded:
		if n, ok := params.(*ReasoningSummaryPartAddedNotification); ok && n != nil {
			p.updateItem(n.TurnID, n.ItemID, func(item *ThreadItem) {
				if normalizedThreadItemType(item.Type) == "reasoning" {
					appendLiveIndexedText(item, "summary", n.SummaryIndex, "")
				}
			})
		}
	case NotificationReasoningTextDelta:
		if n, ok := params.(*ReasoningTextDeltaNotification); ok && n != nil {
			p.updateItem(n.TurnID, n.ItemID, func(item *ThreadItem) {
				if normalizedThreadItemType(item.Type) == "reasoning" {
					appendLiveIndexedText(item, "content", n.ContentIndex, n.Delta)
				}
			})
		}
	case NotificationCommandExecutionOutputDelta:
		if n, ok := params.(*CommandExecutionOutputDeltaNotification); ok && n != nil {
			p.updateItem(n.TurnID, n.ItemID, func(item *ThreadItem) {
				if normalizedThreadItemType(item.Type) == "commandExecution" {
					appendCappedCommandOutput(item, n.Delta)
				}
			})
		}
	case NotificationFileChangePatchUpdated:
		if n, ok := params.(*FileChangePatchUpdatedNotification); ok && n != nil {
			p.updateItem(n.TurnID, n.ItemID, func(item *ThreadItem) {
				if normalizedThreadItemType(item.Type) == "fileChange" {
					setThreadItemFileChanges(item, n.Changes)
				}
			})
		}
	default:
		if method != NotificationError {
			return
		}
		if n, ok := params.(*ErrorNotification); ok && n != nil && !n.WillRetry {
			if p.currentTurn != nil && p.currentTurn.eventTurnID == n.TurnID {
				p.currentTurn.turn.Status = TurnStatusFailed
				errCopy := n.Error
				p.currentTurn.turn.Error = &errCopy
			}
		}
	}
}

// startTurn preserves the announced ID in snapshots and the event ID in replay,
// matching Rust's delegate forwarding behavior.
func (p *liveThreadProjection) startTurn(notification *TurnStartedNotification, eventTurnID string) {
	if p == nil || notification == nil {
		return
	}
	p.currentTurn = newLiveTurn(notification, eventTurnID, !p.retention.inProgressOnly)
}

func newLiveTurn(notification *TurnStartedNotification, eventTurnID string, keepCompleted bool) *liveTurn {
	var turn Turn
	if keepCompleted {
		turn = snapshotLiveTurn(notification.Turn, TurnItemsFull)
	} else {
		turn = snapshotLiveTurn(notification.Turn, TurnItemsNotLoaded)
		for i := range notification.Turn.Items {
			if notification.Turn.Items[i].CompletedAtMS == nil {
				turn.Items = append(turn.Items, cloneThreadItem(notification.Turn.Items[i]))
			}
		}
	}
	return &liveTurn{
		threadID:               notification.ThreadID,
		eventTurnID:            eventTurnID,
		turn:                   turn,
		itemIndex:              newLiveTurnItemIndex(),
		evictedAgentMessageIDs: map[string]struct{}{},
	}
}

func (p *liveThreadProjection) currentTurnID() string {
	if p == nil || p.currentTurn == nil {
		return ""
	}
	return p.currentTurn.turn.ID
}

func (p *liveThreadProjection) currentTurnSnapshot(itemsView TurnItemsView) *Turn {
	if p == nil || p.currentTurn == nil {
		return nil
	}
	view := itemsView
	if p.retention.inProgressOnly {
		view = TurnItemsNotLoaded
	}
	snapshot := snapshotLiveTurn(p.currentTurn.turn, view)
	return &snapshot
}

func (p *liveThreadProjection) evictedAgentMessageIDs() map[string]struct{} {
	if p == nil || p.currentTurn == nil {
		return map[string]struct{}{}
	}
	out := make(map[string]struct{}, len(p.currentTurn.evictedAgentMessageIDs))
	for id := range p.currentTurn.evictedAgentMessageIDs {
		out[id] = struct{}{}
	}
	return out
}

func (p *liveThreadProjection) inProgressItems() []ItemStartedNotification {
	if p == nil || p.currentTurn == nil {
		return nil
	}
	out := make([]ItemStartedNotification, 0)
	for i := range p.currentTurn.turn.Items {
		item := p.currentTurn.turn.Items[i]
		if item.StartedAtMS == nil || item.CompletedAtMS != nil {
			continue
		}
		out = append(out, ItemStartedNotification{
			Item:          threadItemPayload(item),
			ThreadID:      p.currentTurn.threadID,
			TurnID:        p.currentTurn.eventTurnID,
			StartedAtMS:   *item.StartedAtMS,
			inProcessItem: cloneThreadItemPtr(&item),
		})
	}
	return out
}

func (p *liveThreadProjection) inProgressStartedAtMS(turnID string, itemID string) (int64, bool) {
	if p == nil || p.currentTurn == nil || p.currentTurn.eventTurnID != turnID {
		return 0, false
	}
	for i := range p.currentTurn.turn.Items {
		item := p.currentTurn.turn.Items[i]
		if item.ID == itemID && item.CompletedAtMS == nil && item.StartedAtMS != nil {
			return *item.StartedAtMS, true
		}
	}
	return 0, false
}

func (p *liveThreadProjection) hasInProgressItem(turnID string, itemID string) bool {
	_, ok := p.inProgressStartedAtMS(turnID, itemID)
	return ok
}

// releaseSavedMCPResults drops completed MCP results that the active turn can
// recover in full by ID (Rust LiveThreadProjection::release_saved_mcp_results).
func (p *liveThreadProjection) releaseSavedMCPResults(entries []ThreadItemEntry) {
	if p == nil || p.currentTurn == nil {
		return
	}
	for i := range entries {
		entry := entries[i]
		if entry.TurnID != p.currentTurn.turn.ID {
			continue
		}
		if normalizedThreadItemType(entry.Item.Type) != "mcpToolCall" || threadItemMCPStatus(&entry.Item) != "completed" {
			continue
		}
		saved := threadItemMCPResult(&entry.Item)
		if saved == nil {
			continue
		}
		for j := range p.currentTurn.turn.Items {
			item := &p.currentTurn.turn.Items[j]
			if normalizedThreadItemType(item.Type) != "mcpToolCall" || threadItemMCPStatus(item) != "completed" {
				continue
			}
			// Persisted item IDs are the call ID (Rust ThreadItem::McpToolCall.id),
			// while some live session items still carry a tool-call wrapper ID.
			// Match either the thread-item ID or the normalized call id.
			if !sameMCPItemID(item, &entry.Item) {
				continue
			}
			current := threadItemMCPResult(item)
			if mcpResultsEqual(current, saved) {
				setThreadItemMCPResult(item, nil)
				break
			}
		}
	}
}

func sameMCPItemID(live *ThreadItem, saved *ThreadItem) bool {
	if live == nil || saved == nil {
		return false
	}
	if strings.TrimSpace(live.ID) != "" && strings.TrimSpace(live.ID) == strings.TrimSpace(saved.ID) {
		return true
	}
	liveCallID := threadItemStringFromData(live.Data, "callId", "call_id")
	if strings.TrimSpace(liveCallID) == "" {
		liveCallID = strings.TrimSpace(live.CallID)
	}
	savedCallID := threadItemStringFromData(saved.Data, "callId", "call_id")
	if strings.TrimSpace(savedCallID) == "" {
		savedCallID = strings.TrimSpace(saved.CallID)
	}
	if liveCallID != "" && liveCallID == savedCallID {
		return true
	}
	return liveCallID != "" && liveCallID == strings.TrimSpace(saved.ID)
}

func (p *liveThreadProjection) upsertItemNotification(threadID string, turnID string, payload ThreadItemPayload, structured *ThreadItem, completed bool, startedAtMS int64, completedAtMS int64) {
	if p == nil || p.currentTurn == nil || p.currentTurn.eventTurnID != turnID {
		return
	}
	item := structuredThreadItem(payload, structured)
	if completed {
		if p.retention.inProgressOnly {
			p.currentTurn.itemIndex.remove(&p.currentTurn.turn.Items, item.ID)
			return
		}
		if completedAtMS != 0 {
			v := completedAtMS
			item.CompletedAtMS = &v
		} else if item.CompletedAtMS == nil {
			v := completedAtMS
			item.CompletedAtMS = &v
		}
		if startedAtMS == 0 && item.StartedAtMS == nil {
			if recorded := itemLifecycleMilli(payload, "startedAtMs"); recorded != 0 {
				v := recorded
				item.StartedAtMS = &v
			}
		}
	} else {
		if startedAtMS != 0 {
			v := startedAtMS
			item.StartedAtMS = &v
		}
		item.CompletedAtMS = nil
	}
	p.currentTurn.upsertItem(item, p.retention.completedAgent)
}
func (p *liveThreadProjection) updateItem(turnID string, itemID string, update func(*ThreadItem)) {
	if p == nil || p.currentTurn == nil || p.currentTurn.eventTurnID != turnID {
		return
	}
	idx := p.currentTurn.itemIndex.position(p.currentTurn.turn.Items, itemID)
	if idx < 0 {
		return
	}
	update(&p.currentTurn.turn.Items[idx])
}

func (live *liveTurn) upsertItem(item ThreadItem, retention completedAgentMessageRetention) {
	delete(live.evictedAgentMessageIDs, item.ID)
	existing := live.itemIndex.position(live.turn.Items, item.ID)
	if retention == completedAgentMessageKeepLatestText && item.CompletedAtMS != nil && normalizedThreadItemType(item.Type) == "agentMessage" {
		corrected := existing >= 0 && live.turn.Items[existing].CompletedAtMS != nil && normalizedThreadItemType(live.turn.Items[existing].Type) == "agentMessage"
		if corrected {
			if live.evictableAgentMessageID != nil && *live.evictableAgentMessageID == item.ID {
				live.evictableAgentMessageID = nil
			}
		} else {
			// Rust's if-let chain only clears and records the prior evictable
			// message when it still has text or an intelligent UI program.
			oldID := live.evictableAgentMessageID
			prevID := item.ID
			live.evictableAgentMessageID = &prevID
			if oldID != nil {
				oldIdx := live.itemIndex.position(live.turn.Items, *oldID)
				if oldIdx >= 0 {
					old := &live.turn.Items[oldIdx]
					if normalizedThreadItemType(old.Type) == "agentMessage" && (old.Text != "" || old.intelligentUI != nil) {
						old.Text = ""
						old.intelligentUI = nil
						live.evictedAgentMessageIDs[*oldID] = struct{}{}
					}
				}
			}
		}
	}
	if existing >= 0 {
		live.turn.Items[existing] = item
		return
	}
	live.itemIndex.push(&live.turn.Items, item)
}
func snapshotLiveTurn(turn Turn, itemsView TurnItemsView) Turn {
	out := Turn{
		ID:           turn.ID,
		ClientTurnID: cloneString(turn.ClientTurnID),
		RootTurnID:   cloneString(turn.RootTurnID),
		Items:        projectLiveTurnItems(turn.Items, itemsView),
		ItemsView:    itemsView,
		Status:       turn.Status,
		Error:        cloneTurnError(turn.Error),
		StartedAt:    cloneInt64(turn.StartedAt),
		CompletedAt:  cloneInt64(turn.CompletedAt),
		DurationMS:   cloneInt64(turn.DurationMS),
	}
	return out
}

func projectLiveTurnItems(items []ThreadItem, view TurnItemsView) []ThreadItem {
	switch view {
	case TurnItemsNotLoaded:
		return []ThreadItem{}
	case TurnItemsFull:
		out := make([]ThreadItem, len(items))
		for i := range items {
			out[i] = cloneThreadItem(items[i])
		}
		return out
	case TurnItemsSummary:
		// Mirrors Rust TurnItemsView::project_items: the opening delivered prompt
		// (or first user message), and the last agent message in the turn.
		opening := -1
		for i := range items {
			if normalizedThreadItemType(items[i].Type) == "contextCompaction" {
				continue
			}
			if threadItemIsDeliveredPrompt(items[i]) {
				opening = i
			}
			break
		}
		if opening < 0 {
			for i := range items {
				if threadItemIsUserMessage(items[i]) {
					opening = i
					break
				}
			}
		}
		finalAgent := -1
		for i := len(items) - 1; i >= 0; i-- {
			if normalizedThreadItemType(items[i].Type) == "agentMessage" {
				finalAgent = i
				break
			}
		}
		switch {
		case opening >= 0 && finalAgent >= 0 && opening != finalAgent:
			return []ThreadItem{cloneThreadItem(items[opening]), cloneThreadItem(items[finalAgent])}
		case opening >= 0:
			return []ThreadItem{cloneThreadItem(items[opening])}
		case finalAgent >= 0:
			return []ThreadItem{cloneThreadItem(items[finalAgent])}
		default:
			return []ThreadItem{}
		}
	default:
		return []ThreadItem{}
	}
}

func appendLiveIndexedText(item *ThreadItem, field string, index int, delta string) {
	if item == nil || index < 0 || index >= 1024 {
		return
	}
	if item.Data == nil {
		item.Data = map[string]any{}
	}
	var parts []string
	switch field {
	case "summary":
		parts = threadItemStringSliceFromData(item.Data, "summary")
	case "content":
		parts = threadItemStringSliceFromData(item.Data, "reasoningContent", "content")
	default:
		return
	}
	for len(parts) <= index {
		parts = append(parts, "")
	}
	parts[index] += delta
	if field == "summary" {
		item.Data["summary"] = parts
	} else {
		item.Data["reasoningContent"] = parts
		item.Data["content"] = parts
	}
}

func appendCappedCommandOutput(item *ThreadItem, delta string) {
	if item == nil || delta == "" {
		return
	}
	if item.Data == nil {
		item.Data = map[string]any{}
	}
	output := threadItemStringFromData(item.Data, "aggregatedOutput", "aggregated_output")
	start, excess := excessOutputBytes(delta)
	if excess {
		output = truncatedOutputPrefix + delta[start:]
	} else {
		truncated := strings.HasPrefix(output, truncatedOutputPrefix)
		output += delta
		prefixLen := 0
		if truncated {
			prefixLen = len(truncatedOutputPrefix)
		}
		if start2, excess2 := excessOutputBytes(output[prefixLen:]); excess2 {
			output = truncatedOutputPrefix + output[prefixLen+start2:]
		}
	}
	item.Data["aggregatedOutput"] = output
	item.Data["aggregated_output"] = output
}

func excessOutputBytes(text string) (int, bool) {
	// Rust returns None when the UTF-8 byte length fits, then finds the
	// (COMMAND_OUTPUT_CHAR_LIMIT + 1)th Unicode scalar from the end. Exactly
	// 20,000 runes are kept even when they occupy more than 20,000 bytes.
	if len(text) <= commandOutputCharLimit {
		return 0, false
	}
	count := 0
	offset := len(text)
	for offset > 0 {
		_, size := utf8.DecodeLastRuneInString(text[:offset])
		if size == 0 {
			break
		}
		offset -= size
		count++
		if count == commandOutputCharLimit+1 {
			return offset + size, true
		}
	}
	return 0, false
}

func setThreadItemFileChanges(item *ThreadItem, changes []any) {
	if item == nil {
		return
	}
	if item.Data == nil {
		item.Data = map[string]any{}
	}
	item.Data["changes"] = changes
}

func setThreadItemMCPResult(item *ThreadItem, result any) {
	if item == nil || normalizedThreadItemType(item.Type) != "mcpToolCall" {
		return
	}
	if item.Data == nil {
		item.Data = map[string]any{}
	}
	if result == nil {
		// Rust clears only the MCP result field. Go may hold the same CallToolResult
		// at top level until canonical history conversion, so clear only those
		// result aliases that are present.
		for _, key := range []string{"result", "content", "structuredContent", "structured_content", "_meta", "meta"} {
			if _, ok := item.Data[key]; ok {
				delete(item.Data, key)
			}
		}
		return
	}
	item.Data["result"] = result
}

func mcpResultsEqual(a any, b any) bool {
	ab, errA := json.Marshal(a)
	bb, errB := json.Marshal(b)
	return errA == nil && errB == nil && string(ab) == string(bb)
}

// structuredThreadItem reconstructs the structured item for the live
// projection. Preferred input is the in-process ThreadItem stored alongside the
// payload; when callers construct notifications from maps (tests, legacy
// paths), decode the map back into the structured form so all fields the map
// carries are preserved and JSON can be read uniformly.
func structuredThreadItem(payload ThreadItemPayload, structured *ThreadItem) ThreadItem {
	if structured != nil {
		return cloneThreadItem(*structured)
	}
	if payload == nil {
		return ThreadItem{}
	}
	data, err := json.Marshal(map[string]any(payload))
	if err == nil {
		var item ThreadItem
		if err := json.Unmarshal(data, &item); err == nil {
			return item
		}
	}
	item := ThreadItem{ID: itemPayloadID(payload), Type: itemPayloadType(payload)}
	if id, ok := payload["id"].(string); ok {
		item.ID = id
	}
	return item
}

func normalizedThreadItemType(itemType string) string {
	return normalizeThreadItemType(itemType)
}

func cloneThreadItem(item ThreadItem) ThreadItem {
	clone := item
	clone.FileEnvironment = cloneThreadItemFileEnvironment(item.FileEnvironment)
	clone.Content = append([]ThreadItemContent(nil), item.Content...)
	for i := range clone.Content {
		if clone.Content[i].Detail != nil {
			detail := *clone.Content[i].Detail
			clone.Content[i].Detail = &detail
		}
	}
	clone.Data = cloneAnyMap(item.Data)
	if item.Output != nil {
		clone.Output = append(json.RawMessage(nil), item.Output...)
	}
	if item.Raw != nil {
		clone.Raw = append(json.RawMessage(nil), item.Raw...)
	}
	if item.Moderation != nil {
		encoded, err := json.Marshal(item.Moderation)
		if err == nil {
			var moderation any
			if json.Unmarshal(encoded, &moderation) == nil {
				clone.Moderation = moderation
			}
		}
	}
	clone.StartedAtMS = cloneInt64(item.StartedAtMS)
	clone.CompletedAtMS = cloneInt64(item.CompletedAtMS)
	clone.contentFormat = cloneAgentMessageFormat(item.contentFormat)
	clone.rendering = item.rendering.Clone()
	clone.intelligentUI = cloneIntelligentUI(item.intelligentUI)
	return clone
}

func cloneThreadItemPtr(item *ThreadItem) *ThreadItem {
	if item == nil {
		return nil
	}
	clone := cloneThreadItem(*item)
	return &clone
}

func cloneTurnError(err *TurnError) *TurnError {
	if err == nil {
		return nil
	}
	clone := *err
	if err.AdditionalDetails != nil {
		v := *err.AdditionalDetails
		clone.AdditionalDetails = &v
	}
	if err.Misalignment != nil {
		m := *err.Misalignment
		if m.ErrorType != nil {
			v := *m.ErrorType
			m.ErrorType = &v
		}
		if m.DetailedExplanation != nil {
			v := *m.DetailedExplanation
			m.DetailedExplanation = &v
		}
		if m.Steer != nil {
			v := *m.Steer
			m.Steer = &v
		}
		if m.ReviewTarget != nil {
			v := *m.ReviewTarget
			m.ReviewTarget = &v
		}
		clone.Misalignment = &m
	}
	return &clone
}

func itemStartedWithStructured(item ThreadItem, threadID string, turnID string, startedAtMS int64) *ItemStartedNotification {
	payload := threadItemStartedPayload(item)
	payload["startedAtMs"] = nullableMilliseconds(startedAtMS)
	payload["completedAtMs"] = nil
	structured := cloneThreadItem(item)
	// Rust event_mapping::ItemStarted clears content_format on a formatted
	// start while preserving the payload's intelligent_ui field (None for public
	// builds; no rendered update is exposed before the provider supplies it).
	if normalizedThreadItemType(structured.Type) == "agentMessage" && structured.contentFormat != nil {
		structured.Text = ""
		structured.Content = nil
		structured.contentFormat = nil
		structured.rendering = nil
	}
	structured.StartedAtMS = nil
	structured.CompletedAtMS = nil
	if startedAtMS != 0 {
		v := startedAtMS
		structured.StartedAtMS = &v
	}
	return &ItemStartedNotification{
		Item:          payload,
		ThreadID:      threadID,
		TurnID:        turnID,
		StartedAtMS:   startedAtMS,
		inProcessItem: &structured,
	}
}

func itemCompletedWithStructured(item ThreadItem, threadID string, turnID string, startedAtMS int64, completedAtMS int64) *ItemCompletedNotification {
	payload := threadItemPayload(item)
	return &ItemCompletedNotification{
		Item:          payload,
		ThreadID:      threadID,
		TurnID:        turnID,
		CompletedAtMS: completedAtMS,
		inProcessItem: cloneThreadItemPtr(&item),
	}
}

// restoreEvictedPayloads mirrors Rust restore_evicted_payloads: restore
// completed MCP results first, then evicted assistant text and intelligent UI
// from prepared history or authoritative persisted history.
func (r *RuntimeRouter) restoreEvictedPayloads(threadID string, turn *Turn, evicted map[string]struct{}, stored []Turn) error {
	if turn == nil {
		return nil
	}
	if err := r.restoreEvictedMCPResults(threadID, turn); err != nil {
		return err
	}
	return r.restoreEvictedAgentContent(threadID, turn, evicted, stored)
}

func (r *RuntimeRouter) restoreEvictedMCPResults(threadID string, turn *Turn) error {
	missing := map[string]int{}
	for i := range turn.Items {
		item := &turn.Items[i]
		if normalizedThreadItemType(item.Type) != "mcpToolCall" || threadItemMCPStatus(item) != "completed" {
			continue
		}
		if threadItemMCPResult(item) == nil {
			missing[item.ID] = i
		}
	}
	if len(missing) == 0 {
		return nil
	}
	ids := make([]string, 0, len(missing))
	for id := range missing {
		ids = append(ids, id)
	}
	for _, chunk := range chunkStrings(ids, MaxThreadItemsReadIDs) {
		page, err := r.readThreadItemsPageForLiveRestore(threadID, turn.ID, chunk)
		if err != nil {
			return err
		}
		for i := range page.Data {
			entry := page.Data[i]
			if normalizedThreadItemType(entry.Item.Type) != "mcpToolCall" || threadItemMCPStatus(&entry.Item) != "completed" {
				continue
			}
			result := threadItemMCPResult(&entry.Item)
			if result == nil {
				continue
			}
			if idx, ok := missing[entry.Item.ID]; ok {
				setThreadItemMCPResult(&turn.Items[idx], result)
				delete(missing, entry.Item.ID)
			}
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("saved history is missing completed MCP results for turn %s", turn.ID)
	}
	return nil
}

func (r *RuntimeRouter) restoreEvictedAgentContent(threadID string, turn *Turn, evicted map[string]struct{}, stored []Turn) error {
	if len(evicted) == 0 {
		return nil
	}
	missing := map[string]int{}
	for i := range turn.Items {
		item := &turn.Items[i]
		if normalizedThreadItemType(item.Type) != "agentMessage" {
			continue
		}
		if _, ok := evicted[item.ID]; ok {
			missing[item.ID] = i
		}
	}
	if len(missing) == 0 {
		return nil
	}
	for i := range stored {
		if stored[i].ID != turn.ID {
			continue
		}
		for j := range stored[i].Items {
			fillEvictedAgentContent(&turn.Items, missing, stored[i].Items[j])
			if len(missing) == 0 {
				return nil
			}
		}
	}
	ids := make([]string, 0, len(missing))
	for id := range missing {
		ids = append(ids, id)
	}
	for _, chunk := range chunkStrings(ids, MaxThreadItemsReadIDs) {
		page, err := r.readThreadItemsPageForLiveRestore(threadID, turn.ID, chunk)
		if err != nil {
			return err
		}
		for i := range page.Data {
			fillEvictedAgentContent(&turn.Items, missing, page.Data[i].Item)
			if len(missing) == 0 {
				return nil
			}
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("saved history is missing completed assistant items for turn %s", turn.ID)
	}
	return nil
}

func fillEvictedAgentContent(items *[]ThreadItem, missing map[string]int, candidate ThreadItem) {
	if normalizedThreadItemType(candidate.Type) != "agentMessage" {
		return
	}
	if candidate.Text == "" && candidate.intelligentUI == nil {
		return
	}
	idx, ok := missing[candidate.ID]
	if !ok {
		return
	}
	(*items)[idx].Text = candidate.Text
	(*items)[idx].intelligentUI = cloneIntelligentUI(candidate.intelligentUI)
	delete(missing, candidate.ID)
}

func chunkStrings(values []string, size int) [][]string {
	if size <= 0 {
		size = MaxThreadItemsReadIDs
	}
	chunks := make([][]string, 0, (len(values)+size-1)/size)
	for len(values) > 0 {
		n := size
		if len(values) < n {
			n = len(values)
		}
		chunks = append(chunks, values[:n])
		values = values[n:]
	}
	return chunks
}

func (r *RuntimeRouter) readThreadItemsPageForLiveRestore(threadID string, turnID string, ids []string) (*ThreadItemsReadResponse, error) {
	if r == nil {
		return nil, fmt.Errorf("runtime router is nil")
	}
	if r.services.ThreadRouter != nil && r.services.ThreadRouter.store != nil {
		return r.services.ThreadRouter.readThreadItemsPage(&ThreadItemsReadParams{
			ThreadID: threadID,
			TurnID:   turnID,
			ItemIDs:  ids,
		})
	}
	return nil, fmt.Errorf("thread store is not configured")
}

// observeError applies a non-retry turn error to the current projection.
// Rust's live projection observes canonical ServerNotification::Error before
// delivery filters, and the error can terminate the active turn without
// reaching a subscribed client.
func (p *liveThreadProjection) observeError(threadID string, turnID string, err *TurnError, willRetry bool) {
	if p == nil || p.currentTurn == nil || willRetry || err == nil {
		return
	}
	if p.currentTurn.eventTurnID != turnID {
		return
	}
	p.currentTurn.turn.Status = TurnStatusFailed
	copy := *err
	p.currentTurn.turn.Error = &copy
}
