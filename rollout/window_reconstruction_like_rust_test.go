package rollout

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"codex_go/compact"
	"codex_go/eventmap"
	"codex_go/protocol"
	"codex_go/session"
)

func wrTestUserItem(id, text string) Item {
	return Item{ID: id, Type: "message", Role: "user", Text: text}
}

func wrTestMessageRaw(t *testing.T, id, role string, content ...map[string]any) json.RawMessage {
	t.Helper()
	raw, err := json.Marshal(map[string]any{
		"id":      id,
		"type":    "message",
		"role":    role,
		"content": content,
	})
	if err != nil {
		t.Fatalf("marshal message raw = %v", err)
	}
	return raw
}

func wrTestCarryoverRealtimeLine(t *testing.T, receiptID, inputItemID, reason string) Line {
	t.Helper()
	observed := int64(42)
	raw, err := json.Marshal(map[string]any{
		"id":                  receiptID,
		"realtime_session_id": "voice",
		"type":                "session_input_saved",
		"reason":              reason,
		"source_event_ids":    []string{"speech"},
		"input_item_id":       inputItemID,
		"input":               "use the smaller logo",
		"observed_at_ms":      observed,
	})
	if err != nil {
		t.Fatalf("marshal realtime item = %v", err)
	}
	return Line{Type: "realtime_item", RealtimeItem: raw}
}

func TestRealtimeHangupCarryoverReplayAndRollbackLikeRust(t *testing.T) {
	turnA := Line{Type: "item", Item: wrTestMessageRaw(t, "a", "user", map[string]any{"type": "input_text", "text": "turn A"})}
	receipt := wrTestCarryoverRealtimeLine(t, "event_tail", "msg_tail", "session_end")
	repeated := receipt
	fallback := fixedTime()

	reconstructed := reconstructRolloutHistory([]Line{turnA, receipt, repeated}, fallback)
	if len(reconstructed.Items) != 2 {
		t.Fatalf("reconstructed items = %#v, want [turnA, tail]", reconstructed.Items)
	}
	if reconstructed.Items[0].Text != "turn A" {
		t.Fatalf("first item text = %q, want turn A", reconstructed.Items[0].Text)
	}
	tail := reconstructed.Items[1]
	if tail.ID != "msg_tail" || tail.Text != "use the smaller logo" || tail.Role != "user" {
		t.Fatalf("tail item = %#v, want msg_tail user carryover", tail)
	}
	var raw map[string]any
	if err := json.Unmarshal(tail.Raw, &raw); err != nil {
		t.Fatalf("tail.Raw decode = %v", err)
	}
	passthrough, _ := raw["internal_chat_message_metadata_passthrough"].(map[string]any)
	if passthrough == nil {
		t.Fatalf("tail passthrough = %#v, want metadata", raw)
	}
	if create, ok := passthrough["create_time"].(float64); !ok || create != 0.042 {
		t.Fatalf("tail create_time = %#v, want 0.042", passthrough["create_time"])
	}
	kinds, _ := passthrough["content_item_kinds"].([]any)
	if len(kinds) != 1 || kinds[0] != "user.text" {
		t.Fatalf("tail content_item_kinds = %#v, want [user.text]", passthrough["content_item_kinds"])
	}
	harness, ok := tail.Data["harness_metadata"].(json.RawMessage)
	if !ok || !strings.Contains(string(harness), `"realtime_session_end_input":true`) {
		t.Fatalf("tail harness metadata = %#v, want realtime_session_end_input", tail.Data["harness_metadata"])
	}
	if sessionItemCountsAsInstructionBoundary(&tail) {
		t.Fatal("realtime carryover counted as an instruction boundary")
	}

	rollbackA := reconstructRolloutHistory([]Line{turnA, receipt, repeated, {Type: "event_msg", ThreadRolledBack: &RollbackEvent{NumTurns: 1}}}, fallback)
	if len(rollbackA.Items) != 0 {
		t.Fatalf("rollback after receipt items = %#v, want empty", rollbackA.Items)
	}

	turnB := Line{Type: "item", Item: wrTestMessageRaw(t, "b", "user", map[string]any{"type": "input_text", "text": "turn B"})}
	rollbackB := reconstructRolloutHistory([]Line{
		turnA, receipt, repeated, turnB,
		{Type: "event_msg", ThreadRolledBack: &RollbackEvent{NumTurns: 1}},
	}, fallback)
	if len(rollbackB.Items) != 2 || rollbackB.Items[0].ID != "a" || rollbackB.Items[1].ID != "msg_tail" {
		t.Fatalf("turn B rollback items = %#v, want [a, msg_tail]", rollbackB.Items)
	}
}

func TestRealtimeCarryoverIgnoresChunkAndLegacySpellingStillReplaysLikeRust(t *testing.T) {
	chunk := wrTestCarryoverRealtimeLine(t, "event_chunk", "msg_chunk", "chunk")
	if _, ok := realtimeCarryoverItem(&chunk); ok {
		t.Fatal("chunk receipt reconstructed as session-end carryover")
	}
	legacyRaw := json.RawMessage(`{"id":"old","realtime_session_id":"voice","type":"session_end_input_saved","source_event_ids":[],"input_item_id":"legacy-tail","input":"bye"}`)
	legacy := Line{Type: "realtime_item", Payload: legacyRaw}
	item, ok := realtimeCarryoverItem(&legacy)
	if !ok || item.ID != "legacy-tail" {
		t.Fatalf("legacy carryover = %#v ok=%v, want legacy-tail", item, ok)
	}
}

func TestInstructionBoundaryMatrixLikeRust(t *testing.T) {
	agentMessage := func(t *testing.T, payload string) json.RawMessage {
		t.Helper()
		var object map[string]any
		if err := json.Unmarshal([]byte(payload), &object); err != nil {
			t.Fatalf("decode payload = %v", err)
		}
		encoded, err := json.Marshal(object)
		if err != nil {
			t.Fatalf("encode payload = %v", err)
		}
		return encoded
	}
	interAgentText, _ := json.Marshal(map[string]any{
		"author": "/root", "recipient": "/root/worker", "other_recipients": []string{},
		"content": "continue", "trigger_turn": true,
	})
	tests := []struct {
		name string
		line Line
		want bool
	}{
		{"real user", Line{Type: "item", Item: wrTestMessageRaw(t, "u", "user", map[string]any{"type": "input_text", "text": "hi"})}, true},
		{"contextual user", Line{Type: "item", Item: wrTestMessageRaw(t, "c", "user", map[string]any{"type": "input_text", "text": "<environment_context>x</environment_context>"})}, false},
		{"summary user", Line{Type: "item", Item: wrTestMessageRaw(t, "s", "user", map[string]any{"type": "input_text", "text": compact.SummaryPrefix + "\nsummary"})}, false},
		{"agent message empty strings", Line{Type: "item", Item: agentMessage(t, `{"type":"agent_message","author":"","recipient":"","content":[]}`)}, true},
		{"agent message plain paths", Line{Type: "item", Item: agentMessage(t, `{"type":"agent_message","author":"/root/a","recipient":"/root/b","content":[{"type":"input_text","text":""}]}`)}, true},
		{"agent message empty encrypted", Line{Type: "item", Item: agentMessage(t, `{"type":"agent_message","author":"x","recipient":"y","content":[{"type":"encrypted_content","encrypted_content":""}]}`)}, true},
		{"agent message missing text", Line{Type: "item", Item: agentMessage(t, `{"type":"agent_message","author":"x","recipient":"y","content":[{"type":"input_text"}]}`)}, false},
		{"agent message missing encrypted", Line{Type: "item", Item: agentMessage(t, `{"type":"agent_message","author":"x","recipient":"y","content":[{"type":"encrypted_content"}]}`)}, false},
		{"agent message unknown content", Line{Type: "item", Item: agentMessage(t, `{"type":"agent_message","author":"x","recipient":"y","content":[{"type":"image"}]}`)}, false},
		{"agent message missing author", Line{Type: "item", Item: agentMessage(t, `{"type":"agent_message","recipient":"y","content":[]}`)}, false},
		{"assistant inter-agent", Line{Type: "item", Item: wrTestMessageRaw(t, "ia", "assistant", map[string]any{"type": "input_text", "text": string(interAgentText)})}, true},
		{"assistant inter-agent null other_recipients", Line{Type: "item", Item: wrTestMessageRaw(t, "ian", "assistant", map[string]any{"type": "input_text", "text": `{"author":"/root","recipient":"/root/worker","other_recipients":null,"content":"x","trigger_turn":false}`})}, false},
		{"legacy assistant text", Line{Type: "item", Item: wrTestMessageRaw(t, "la", "assistant", map[string]any{"type": "output_text", "text": "author: /root\nrecipient: /root/worker\nContent: continue"})}, false},
		{"normalized assistant agent_message field", Line{Type: "item", Item: agentMessage(t, `{"id":"a","type":"agent_message","role":"assistant","content":[{"type":"output_text","text":"reply"}]}`)}, false},
		{"event user message", Line{Type: "event_msg", Payload: json.RawMessage(`{"type":"user_message","message":"hi"}`)}, true},
		{"inter agent line", Line{Type: "inter_agent_communication", Payload: json.RawMessage(`{"author":"/root","recipient":"/root/worker","content":"x"}`)}, true},
		{"session end realtime", wrTestCarryoverRealtimeLine(t, "r", "tail", "session_end"), false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := rolloutLineCountsAsInstructionBoundary(&tc.line); got != tc.want {
				t.Fatalf("rolloutLineCountsAsInstructionBoundary(%s) = %v, want %v", tc.name, got, tc.want)
			}
			if tc.line.Type == "item" {
				item, ok := ItemFromLine(&tc.line)
				if !ok {
					t.Fatalf("ItemFromLine(%s) failed", tc.name)
				}
				sessionItem := SessionItemFromRolloutItem(item, fixedTime(), 0)
				if got := sessionItemCountsAsInstructionBoundary(&sessionItem); got != tc.want {
					t.Fatalf("sessionItemCountsAsInstructionBoundary(%s) = %v, want %v", tc.name, got, tc.want)
				}
			}
		})
	}
}

func wrTestSessionItem(t *testing.T, id, role string, content []map[string]any, metadata map[string]any) session.Item {
	t.Helper()
	item := session.Item{ID: id, Type: "message", Role: role, Metadata: metadata}
	raw := wrTestMessageRaw(t, id, role, content...)
	item.Raw = raw
	var decoded any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("decode raw = %v", err)
	}
	if item.Metadata == nil {
		item.Metadata = map[string]any{}
	}
	item.Metadata["rawResponseItem"] = decoded
	return item
}

func TestRollbackSessionItemsInstructionBoundaryTrimLikeRust(t *testing.T) {
	prefix := session.Item{ID: "prefix", Type: "agent_message", Role: "assistant", Text: "session prefix"}
	turn1 := wrTestSessionItem(t, "u1", "user", []map[string]any{{"type": "input_text", "text": "turn 1"}}, map[string]any{"turnId": "t1"})
	turn1Reply := wrTestSessionItem(t, "a1", "assistant", []map[string]any{{"type": "output_text", "text": "reply 1"}}, map[string]any{"turnId": "t1"})
	contextualDev := wrTestSessionItem(t, "d2", "developer", []map[string]any{{"type": "input_text", "text": "<skills_instructions>rolled back</skills_instructions>"}}, map[string]any{"turnId": "t2"})
	contextualUser := wrTestSessionItem(t, "c2", "user", []map[string]any{{"type": "input_text", "text": "<environment_context>rolled back</environment_context>"}}, map[string]any{"turnId": "t2"})
	turn2 := wrTestSessionItem(t, "u2", "user", []map[string]any{{"type": "input_text", "text": "turn 2"}}, map[string]any{"turnId": "t2"})
	turn2Reply := wrTestSessionItem(t, "a2", "assistant", []map[string]any{{"type": "output_text", "text": "reply 2"}}, map[string]any{"turnId": "t2"})

	got := rollbackSessionItems([]session.Item{prefix, turn1, turn1Reply, contextualDev, contextualUser, turn2, turn2Reply}, 1)
	if len(got) != 3 || got[0].ID != "prefix" || got[1].ID != "u1" || got[2].ID != "a1" {
		t.Fatalf("rollback items = %#v, want [prefix, u1, a1]", got)
	}
}

func TestRollbackSessionItemsPreservesRealtimeCarryoverAndSavedPrefixKindLikeRust(t *testing.T) {
	turn1 := wrTestSessionItem(t, "u1", "user", []map[string]any{{"type": "input_text", "text": "turn 1"}}, map[string]any{"turnId": "t1"})
	carryover := session.Item{
		ID: "tail", Type: "message", Role: "user", Text: "bye",
		Raw:  wrTestMessageRaw(t, "tail", "user", map[string]any{"type": "input_text", "text": "bye"}),
		Data: map[string]any{"harness_metadata": json.RawMessage(`{"realtime_session_end_input":true}`)},
	}
	turn2 := wrTestSessionItem(t, "u2", "user", []map[string]any{{"type": "input_text", "text": "turn 2"}}, map[string]any{"turnId": "t2"})
	got := rollbackSessionItems([]session.Item{turn1, carryover, turn2}, 1)
	if len(got) != 2 || got[0].ID != "u1" || got[1].ID != "tail" {
		t.Fatalf("rollback with carryover = %#v, want [u1, tail]", got)
	}

	savedPrefix := session.Item{
		ID: "saved-prefix", Type: "message", Role: "developer", Text: "Saved for this session\n- [touch]",
		Raw:      json.RawMessage(`{"id":"saved-prefix","type":"message","role":"developer","content":[{"type":"input_text","text":"Saved for this session\n- [touch]"}],"internal_chat_message_metadata_passthrough":{"content_item_kinds":["permissions.approved_command_prefix_saved"]}}`),
		Metadata: map[string]any{"turnId": "t2"},
	}
	got = rollbackSessionItems([]session.Item{turn1, savedPrefix, turn2}, 1)
	if len(got) != 1 || got[0].ID != "u1" {
		t.Fatalf("rollback with saved prefix kind = %#v, want [u1]", got)
	}
}

func TestRollbackSessionItemsTrimsMixedDeveloperAndFiltersFirstTurnInstructionsLikeRust(t *testing.T) {
	mixed := session.Item{
		ID: "mixed", Type: "message", Role: "developer",
		Raw: wrTestMessageRaw(t, "mixed", "developer",
			map[string]any{"type": "input_text", "text": "<permissions instructions>ctx</permissions instructions>"},
			map[string]any{"type": "input_text", "text": "<skills_instructions>ctx2</skills_instructions>"}),
		Metadata: map[string]any{"turnId": "t2"},
	}
	turn1 := wrTestSessionItem(t, "u1", "user", []map[string]any{{"type": "input_text", "text": "turn 1"}}, map[string]any{"turnId": "t1"})
	turn2 := wrTestSessionItem(t, "u2", "user", []map[string]any{{"type": "input_text", "text": "turn 2"}}, map[string]any{"turnId": "t2"})
	if got := rollbackSessionItems([]session.Item{turn1, mixed, turn2}, 1); len(got) != 1 || got[0].ID != "u1" {
		t.Fatalf("mixed bundle rollback = %#v, want [u1]", got)
	}

	developer := session.Item{
		ID: "first-dev", Type: "message", Role: "developer",
		Raw: wrTestMessageRaw(t, "first-dev", "developer",
			map[string]any{"type": "input_text", "text": "persistent developer instructions"},
			map[string]any{"type": "input_text", "text": "<model_switch>switched model instructions</model_switch>"},
			map[string]any{"type": "input_text", "text": "<persistent_mode>Follow up.</persistent_mode>"},
			map[string]any{"type": "input_text", "text": "persistent environment instructions"}),
		Metadata: map[string]any{"turnId": "t1"},
	}
	// Add content_item_kinds to the raw payload, mirroring Rust's annotated
	// developer bundle.
	var rawObject map[string]any
	if err := json.Unmarshal(developer.Raw, &rawObject); err != nil {
		t.Fatalf("decode developer raw = %v", err)
	}
	rawObject["internal_chat_message_metadata_passthrough"] = map[string]any{
		"content_item_kinds": []string{"generic.developer_instructions", "model_switch.instructions", "persistent_mode.instructions", "environments.instructions"},
	}
	developer.Raw, _ = json.Marshal(rawObject)
	firstTurn := wrTestSessionItem(t, "u1", "user", []map[string]any{{"type": "input_text", "text": "turn 1"}}, map[string]any{"turnId": "t1"})
	got := rollbackSessionItems([]session.Item{developer, firstTurn}, 1)
	if len(got) != 1 {
		t.Fatalf("filtered developer rollback = %#v, want one item", got)
	}
	var decoded struct {
		Content []struct {
			Text string `json:"text"`
		} `json:"content"`
		Passthrough struct {
			Kinds []string `json:"content_item_kinds"`
		} `json:"internal_chat_message_metadata_passthrough"`
	}
	if err := json.Unmarshal(got[0].Raw, &decoded); err != nil {
		t.Fatalf("decode filtered developer = %v", err)
	}
	if len(decoded.Content) != 2 || len(decoded.Passthrough.Kinds) != 2 || decoded.Passthrough.Kinds[0] != "generic.developer_instructions" || decoded.Passthrough.Kinds[1] != "environments.instructions" {
		t.Fatalf("filtered developer = %s, want persistent instructions with aligned kinds", got[0].Raw)
	}
}

func TestRollbackSessionItemsKeepsNoBoundaryHistoryLikeRust(t *testing.T) {
	assistant := wrTestSessionItem(t, "a", "assistant", []map[string]any{{"type": "output_text", "text": "prefix"}}, nil)
	got := rollbackSessionItems([]session.Item{assistant}, 1)
	if len(got) != 1 || got[0].ID != "a" {
		t.Fatalf("rollback without boundaries = %#v, want prefix preserved", got)
	}
}

func TestCompactedCheckpointWindowAndSidecarValidationLikeRust(t *testing.T) {
	initialID := protocol.NewContextWindowID().String()
	firstID := protocol.NewContextWindowID().String()
	previousID := protocol.NewContextWindowID().String()
	currentID := protocol.NewContextWindowID().String()

	meta := Line{Meta: &SessionMeta{ContextWindow: json.RawMessage(`{"window_id":"` + initialID + `"}`)}}
	compacted := func(payload string) Line {
		return Line{Type: "compacted", Payload: json.RawMessage(payload)}
	}

	initial := reconstructRolloutHistory([]Line{meta}, fixedTime())
	if !initial.Window.HasWindow || initial.Window.Number != 0 || initial.Window.ID != initialID || initial.Window.FirstID != initialID || initial.Window.Source != "session_meta" {
		t.Fatalf("initial window = %+v, want session_meta %s", initial.Window, initialID)
	}

	newestPreferred := reconstructRolloutHistory([]Line{
		meta,
		compacted(`{"message":"one","replacement_history":[],"window_number":1,"first_window_id":"` + firstID + `","window_id":"` + firstID + `","resume_metadata":{}}`),
		{Type: "item", Item: wrTestMessageRaw(t, "u2", "user", map[string]any{"type": "input_text", "text": "turn 2"})},
		compacted(`{"message":"two","replacement_history":[],"window_number":2,"first_window_id":"` + firstID + `","previous_window_id":"` + previousID + `","window_id":"` + currentID + `","resume_metadata":{}}`),
	}, fixedTime())
	if newestPreferred.Window.Number != 2 || newestPreferred.Window.ID != currentID || newestPreferred.Checkpoint == nil || newestPreferred.Checkpoint.LineIndex != 3 {
		t.Fatalf("newest preferred window=%+v checkpoint=%+v", newestPreferred.Window, newestPreferred.Checkpoint)
	}

	legacy := reconstructRolloutHistory([]Line{
		meta,
		compacted(`{"message":"legacy summary"}`),
	}, fixedTime())
	if legacy.Window.Number != 1 || legacy.Window.ID != "" || legacy.Window.HasWindow != true || legacy.Window.Source != "fallback" {
		t.Fatalf("legacy fallback window = %+v, want fallback count 1 without stale initial id", legacy.Window)
	}
	record := &session.Record{Metadata: session.Metadata{ContextWindow: json.RawMessage(`{"window_id":"` + initialID + `"}`), Extra: map[string]any{"auto_compact_context_window_id": initialID}}}
	applyReconstructedRolloutWindow(record, legacy.Window)
	if len(record.Metadata.ContextWindow) != 0 || record.Metadata.Extra["auto_compact_context_window_id"] != nil {
		t.Fatalf("fallback window kept stale context window: %+v %#v", record.Metadata.ContextWindow, record.Metadata.Extra)
	}

	paginatedLines := []Line{{Meta: &SessionMeta{HistoryMode: "paginated"}}, compacted(`{"message":"p","replacement_history":[],"window_number":1}`)}
	if fields, _, ok := selectInputCompaction(paginatedLines, "paginated"); !ok || fields == nil || fields.WindowNumber == nil || *fields.WindowNumber != 1 {
		t.Fatalf("paginated compaction selection = %#v ok=%v, want window 1", fields, ok)
	}
	nonPaginated := []Line{{Meta: &SessionMeta{HistoryMode: "legacy"}}, compacted(`{"message":"p","replacement_history":[],"window_number":1}`)}
	if _, _, ok := selectInputCompaction(nonPaginated, "legacy"); ok {
		t.Fatal("non-paginated compaction without resume_metadata was selected")
	}

	for _, invalid := range []string{
		`{"message":"bad","replacement_history":[{"id":"a","type":"message","role":"user","content":[{"type":"input_text","text":"a"}]}],"replacement_history_metadata":[],"window_number":1}`,
		`{"message":"bad","replacement_history":[{"id":"a","type":"message","role":"user","content":[{"type":"input_text","text":"a"}]}],"replacement_history_metadata":[{},{}],"window_number":1}`,
		`{"message":"bad","replacement_history":{},"window_number":1,"resume_metadata":{}}`,
		`{"message":"bad","replacement_history":[],"window_number":"1","resume_metadata":{}}`,
	} {
		fields := decodeCompactedPayloadFields(json.RawMessage(invalid))
		if fields.Present {
			t.Fatalf("decodeCompactedPayloadFields(%s).Present = true, want false", invalid)
		}
	}

	sidecarPayload := json.RawMessage(`{"message":"m","window_number":1,"resume_metadata":{},"replacement_history":[{"id":"one","type":"message","role":"user","content":[{"type":"input_text","text":"a"}]},{"id":"two","type":"message","role":"user","content":[{"type":"input_text","text":"b"}]}],"replacement_history_metadata":[{}, {"client_authored":true}]}`)
	items, ok := compactedPayloadReplacementHistory(sidecarPayload)
	if !ok || len(items) != 2 {
		t.Fatalf("sidecar history = %#v ok=%v", items, ok)
	}
	if raw, ok := items[0].Data["harness_metadata"].(json.RawMessage); !ok || string(raw) != `{}` {
		t.Fatalf("default sidecar entry = %#v, want bound {}", items[0].Data["harness_metadata"])
	}
	if raw, ok := items[1].Data["harness_metadata"].(json.RawMessage); !ok || string(raw) != `{"client_authored":true}` {
		t.Fatalf("explicit sidecar entry = %#v, want client_authored true", items[1].Data["harness_metadata"])
	}
}

func TestAppendCompactedAlignedSidecarLikeRust(t *testing.T) {
	now := fixedTime()
	for _, tc := range []struct {
		name             string
		replacement      []Item
		wantHistoryKey   bool
		wantMetadataKey  bool
		wantMetadataLen  int
		wantDefaultEntry bool
	}{
		{
			name: "partial metadata fills defaults",
			replacement: []Item{
				{ID: "a", Type: "message", Role: "user", Text: "a", Data: map[string]any{"harness_metadata": map[string]any{"client_authored": true}}},
				{ID: "b", Type: "message", Role: "user", Text: "b"},
			},
			wantHistoryKey: true, wantMetadataKey: true, wantMetadataLen: 2, wantDefaultEntry: true,
		},
		{
			name: "no metadata omits sidecar",
			replacement: []Item{
				{ID: "a", Type: "message", Role: "user", Text: "a"},
			},
			wantHistoryKey: true,
		},
		{
			name:           "empty non-nil replacement stays present",
			replacement:    []Item{},
			wantHistoryKey: true,
		},
		{
			name:        "nil replacement omits history",
			replacement: nil,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			recorder, err := NewRecorder(&CreateParams{CodexHome: t.TempDir(), ThreadID: "thread-sidecar", Now: now})
			if err != nil {
				t.Fatalf("NewRecorder() error = %v", err)
			}
			window := uint64(1)
			resume := &CompactionResumeMetadata{}
			if err := recorder.AppendCompactedWithCheckpoint("summary", tc.replacement, nil, resume, &window, "", nil, nil, now.Add(time.Second)); err != nil {
				t.Fatalf("AppendCompactedWithCheckpoint() error = %v", err)
			}
			path := recorder.Path()
			if err := recorder.Close(); err != nil {
				t.Fatalf("Close() error = %v", err)
			}
			lines, parseErrors, err := Load(path)
			if err != nil || parseErrors != 0 {
				t.Fatalf("Load() lines/errors/err = %d/%d/%v", len(lines), parseErrors, err)
			}
			var payload map[string]json.RawMessage
			for i := range lines {
				if lines[i].Type == "compacted" {
					if err := json.Unmarshal(lines[i].Payload, &payload); err != nil {
						t.Fatalf("unmarshal payload = %v", err)
					}
				}
			}
			_, hasHistory := payload["replacement_history"]
			rawMetadata, hasMetadata := payload["replacement_history_metadata"]
			if hasHistory != tc.wantHistoryKey || hasMetadata != tc.wantMetadataKey {
				t.Fatalf("payload keys history=%v metadata=%v, want history=%v metadata=%v (%s)", hasHistory, hasMetadata, tc.wantHistoryKey, tc.wantMetadataKey, strings.TrimSpace(string(mustMarshalRaw(t, payload))))
			}
			if tc.wantMetadataKey {
				var entries []json.RawMessage
				if err := json.Unmarshal(rawMetadata, &entries); err != nil || len(entries) != tc.wantMetadataLen {
					t.Fatalf("sidecar entries = %s err=%v, want len %d", rawMetadata, err, tc.wantMetadataLen)
				}
				if tc.wantDefaultEntry && strings.TrimSpace(string(entries[1])) != `{"client_authored":false}` {
					t.Fatalf("default sidecar entry = %s, want client_authored:false", entries[1])
				}
			}
			if tc.wantHistoryKey {
				restored, ok := compactedPayloadReplacementHistory(json.RawMessage(mustMarshalRaw(t, payload)))
				if !ok || len(restored) != len(tc.replacement) {
					t.Fatalf("round-trip replacement = %#v ok=%v, want len %d", restored, ok, len(tc.replacement))
				}
				if tc.wantDefaultEntry {
					if raw, ok := restored[1].Data["harness_metadata"].(json.RawMessage); !ok || strings.TrimSpace(string(raw)) != `{"client_authored":false}` {
						t.Fatalf("round-trip default harness metadata = %#v", restored[1].Data["harness_metadata"])
					}
				}
			}
		})
	}
}

func mustMarshalRaw(t *testing.T, value any) []byte {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("json.Marshal() error = %v", err)
	}
	return data
}

func TestCompactedValidationRejectsMalformedSidecarLikeRust(t *testing.T) {
	if fields := decodeCompactedPayloadFields(json.RawMessage(`{"message":"bad","replacement_history":[],"replacement_history_metadata":null,"window_number":1,"resume_metadata":{}}`)); !fields.Present {
		t.Fatal("null replacement_history_metadata must be treated as absent, not invalid")
	}
	if fields := decodeCompactedPayloadFields(json.RawMessage(`{"message":"bad","replacement_history":null,"window_number":1,"resume_metadata":{}}`)); !fields.Present || fields.HasReplacement {
		t.Fatalf("null replacement_history fields = %+v, want present without replacement", fields)
	}
	if _, ok := compactedPayloadReplacementHistory(json.RawMessage(`{"message":"bad","replacement_history":[],"replacement_history_metadata":null,"window_number":1}`)); !ok {
		t.Fatal("empty replacement with null sidecar must remain a valid empty history")
	}
	if _, ok := compactedPayloadReplacementHistory(json.RawMessage(`{"message":"bad","window_number":1,"replacement_history_metadata":[]}`)); ok {
		t.Fatal("metadata without replacement_history was accepted")
	}
	if _, ok := compactedPayloadReplacementHistory(json.RawMessage(`{"message":"bad","replacement_history":[],"replacement_history_metadata":[null],"window_number":1}`)); ok {
		t.Fatal("null sidecar entry was accepted")
	}
}

func TestContextualDevFragmentsUsesSavedPrefixKindLikeRust(t *testing.T) {
	matched := eventmap.ContextualDevFragments(
		[]eventmap.ContentItem{{Kind: eventmap.ContentInputText, Text: "Saved for this session"}},
		[]string{eventmap.SavedPrefixKind},
	)
	if len(matched) != 1 || !matched[0] {
		t.Fatalf("ContextualDevFragments(saved prefix kind) = %#v, want [true]", matched)
	}
	contextual, nonContextual := eventmap.ContextualDevMessageContentWithKinds(
		[]eventmap.ContentItem{
			{Kind: eventmap.ContentInputText, Text: "<permissions instructions>ctx</permissions instructions>"},
			{Kind: eventmap.ContentInputText, Text: "persistent instructions"},
		},
		nil,
	)
	if !contextual || !nonContextual {
		t.Fatalf("mixed bundle classification = contextual:%v nonContextual:%v, want true/true", contextual, nonContextual)
	}
}

func TestLegacyCompactionRebuildsHistoryAndClearsCurrentInitialContextLikeRust(t *testing.T) {
	user := Line{Type: "item", Item: wrTestMessageRaw(t, "u1", "user", map[string]any{"type": "input_text", "text": "before compact"})}
	assistant := Line{Type: "item", Item: wrTestMessageRaw(t, "a1", "assistant", map[string]any{"type": "output_text", "text": "assistant reply"})}
	compacted := Line{Type: "compacted", Payload: json.RawMessage(`{"message":"legacy summary"}`)}
	lines := []Line{user, assistant, compacted}
	reconstructed := reconstructRolloutHistory(lines, fixedTime())
	if len(reconstructed.Items) != 2 {
		t.Fatalf("legacy compaction items = %#v, want user + summary", reconstructed.Items)
	}
	if reconstructed.Items[0].ID != "u1" || reconstructed.Items[0].Text != "before compact" {
		t.Fatalf("retained user = %#v", reconstructed.Items[0])
	}
	summary := reconstructed.Items[1]
	if firstNonEmptyString(stringFromMap(summary.Metadata, "kind"), stringFromMap(summary.Data, "kind")) != "compaction_summary" ||
		!strings.HasPrefix(summary.Text, compact.SummaryPrefix+"\n") || !strings.Contains(summary.Text, "legacy summary") {
		t.Fatalf("summary item = %#v", summary)
	}
	if sessionItemCountsAsInstructionBoundary(&summary) {
		t.Fatal("legacy compaction summary counted as an instruction boundary")
	}
	summaryData := summary.Data["internal_chat_message_metadata_passthrough"]
	if summaryData == nil {
		t.Fatalf("summary missing content metadata: %#v", summary.Data)
	}
}
