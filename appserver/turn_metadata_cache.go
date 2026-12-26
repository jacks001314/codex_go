package appserver

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"strings"
	"sync"

	"codex_go/state"
	"codex_go/utils"
)

// Stage committed turn facts privately until the completion transaction
// publishes their history position. Equal positions assume the same rollout
// prefix, including across restarts (Rust #66364 `app-server/src/turn_metadata`).
//
// The cache is written, not yet read: upstream landed the schema, writer and
// worker in #65571 and moved them into the production path in #66364, and no
// reader consumes the rows yet. Go mirrors the same shape so the reader can be
// added on top without moving code.

// turnMetadataCacheFile is the cache database inside the SQLite home.
const turnMetadataCacheFile = "turn_metadata_1.sqlite"

// turnMetadataCacheFormat is the storage format shared by compatible records;
// incompatible record semantics need a new tag (Rust #66597
// `turn_metadata_extractors::FORMAT`).
const turnMetadataCacheFormat = 4096

// Projected thread item tags the extraction supports.
const (
	turnMetadataItemUserMessage       = "userMessage"
	turnMetadataItemWebSearch         = "webSearch"
	turnMetadataItemImageGeneration   = "imageGeneration"
	turnMetadataItemReasoning         = "reasoning"
	turnMetadataItemAgentMessage      = "agentMessage"
	turnMetadataItemCommandExecution  = "commandExecution"
	turnMetadataItemContextCompaction = "contextCompaction"
	turnMetadataItemSleep             = "sleep"
)

// turnMetadataChannelCapacity bounds the committed-change queue. A full queue
// drops a change instead of blocking the history writer, and the worker then
// treats the byte gap as a broken stream.
const turnMetadataChannelCapacity = 32

// turnMetadataCacheSchema creates the private staging tables. A turn staged
// without a completion keeps position -1, which no read can match.
const turnMetadataCacheSchema = `
DROP TABLE IF EXISTS facts;
DROP TABLE IF EXISTS turns;
CREATE TABLE turns (
    id INTEGER PRIMARY KEY,
    rollout TEXT NOT NULL, turn_id TEXT NOT NULL,
    position INTEGER NOT NULL, final_agent_ordinal INTEGER,
    UNIQUE(rollout,turn_id)
);
CREATE INDEX private_turns ON turns(rollout) WHERE position<0;
CREATE TABLE facts (
    turn INTEGER NOT NULL REFERENCES turns(id) ON DELETE CASCADE,
    ordinal INTEGER NOT NULL, fact_index INTEGER NOT NULL, item_id TEXT,
    payload BLOB,
    PRIMARY KEY(turn,ordinal,fact_index)
);
CREATE INDEX unsupported ON facts(turn) WHERE payload IS NULL;
`

// TurnMetadataCache owns the cache database and the worker that fills it from
// committed thread history.
type TurnMetadataCache struct {
	sqlite state.SqliteConfig

	writerMu sync.Mutex
	db       *sql.DB
	// readerMu guards the read-only handle that `thread/metadata/list` and
	// summary pages reuse instead of reopening the cache per request.
	readerMu sync.Mutex
	reader   *sql.DB
	// closed stops the worker from reopening the cache after the router closes,
	// and done ends the worker itself.
	closed bool
	done   chan struct{}
}

// turnMetadataActiveTurn is the turn the worker is currently accumulating.
type turnMetadataActiveTurn struct {
	id string
	// start is the ordinal of the turn's in-progress change, and nextByte is
	// the rollout byte its last staged batch ended at.
	start    int64
	nextByte uint64
	count    int64
	// promptID is the item the history writer treats as the turn's opening prompt.
	// Completion must confirm that exact ID before publishing (Rust #67995).
	promptID *string
}

// turnMetadataItem is one projected item waiting to be extracted.
type turnMetadataItem struct {
	ordinal   uint64
	itemID    string
	inSummary bool
	payload   []byte
}

// turnMetadataContribution is one item's extracted facts, encoded as the JSON
// array the cache stores per fact, or JSON null for unsupported input.
type turnMetadataContribution struct {
	ordinal uint64
	itemID  string
	records string
}

// turnMetadataCompletion is a verified completion position: the turn's
// rollout-end ordinal and its final agent item's ordinal, when indexed.
type turnMetadataCompletion struct {
	end               int64
	finalAgentOrdinal *int64
}

// StartTurnMetadataCache starts the cache worker for an eligible local store and
// returns the cache. Like Rust's `TurnCache::start`, an ineligible store (no
// state database, or a SQLite home on NFS) leaves the worker unstarted.
func StartTurnMetadataCache(runtime *state.StateRuntime) *TurnMetadataCache {
	cache := &TurnMetadataCache{}
	if runtime == nil {
		return cache
	}
	cache.sqlite = runtime.SQLite()
	if !turnMetadataEnabled(runtime) {
		return cache
	}
	changes := make(chan state.TurnChange, turnMetadataChannelCapacity)
	// The subscriber runs under writer ordering after the commit, so it must
	// never block: a full queue drops the change and the worker sees the gap.
	if !runtime.SubscribeTurnChanges(func(change state.TurnChange) {
		select {
		case changes <- change:
		default:
		}
	}) {
		return cache
	}
	// The cache must not outlive the history it observes, so it closes with the
	// runtime that publishes the committed changes.
	runtime.AddCloseHook(cache.Close)
	done := make(chan struct{})
	cache.done = done
	go func() {
		active := map[string]*turnMetadataActiveTurn{}
		for {
			select {
			case <-done:
				return
			case change := <-changes:
				cache.apply(runtime, active, change)
			}
		}
	}()
	return cache
}

// turnMetadataEnabled reports whether optional metadata may be cached: the
// store has a state database and its SQLite home is not on NFS, where optional
// work must not compete with ordinary history.
func turnMetadataEnabled(runtime *state.StateRuntime) bool {
	if runtime == nil {
		return false
	}
	nfs, err := runtime.SQLite().IsNFS()
	return err == nil && !nfs
}

// writer opens the cache database on first use and initializes its schema when
// the stored format version differs.
func (c *TurnMetadataCache) writer(ctx context.Context) (*sql.DB, error) {
	if c == nil {
		return nil, errors.New("turn metadata cache is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	c.writerMu.Lock()
	defer c.writerMu.Unlock()
	if c.closed {
		return nil, errors.New("turn metadata cache is closed")
	}
	if c.db != nil {
		return c.db, nil
	}
	path := filepath.Join(c.sqlite.Home(), turnMetadataCacheFile)
	db, err := c.sqlite.OpenReadWrite(ctx, path)
	if err != nil {
		return nil, fmt.Errorf("open turn metadata cache: %w", err)
	}
	tx, err := state.BeginImmediateTx(ctx, db)
	if err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("begin turn metadata cache schema: %w", err)
	}
	initialized, err := turnMetadataCacheInitialized(ctx, tx)
	if err == nil && !initialized {
		_, err = tx.ExecContext(ctx, fmt.Sprintf("%s PRAGMA user_version=%d", turnMetadataCacheSchema, turnMetadataCacheFormat))
	}
	if err != nil {
		_ = tx.Rollback()
		_ = db.Close()
		return nil, fmt.Errorf("initialize turn metadata cache: %w", err)
	}
	if err := tx.Commit(); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("commit turn metadata cache schema: %w", err)
	}
	c.db = db
	return db, nil
}

func turnMetadataCacheInitialized(ctx context.Context, tx *state.ImmediateTx) (bool, error) {
	var version int64
	if err := tx.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&version); err != nil {
		return false, fmt.Errorf("read turn metadata cache format: %w", err)
	}
	return version == turnMetadataCacheFormat, nil
}

// Close releases the cache database. A worker that is still draining stops
// staging instead of reopening it.
func (c *TurnMetadataCache) Close() error {
	if c == nil {
		return nil
	}
	c.writerMu.Lock()
	defer c.writerMu.Unlock()
	if c.done != nil {
		close(c.done)
		c.done = nil
	}
	c.closed = true
	c.readerMu.Lock()
	reader := c.reader
	c.reader = nil
	c.readerMu.Unlock()
	if reader != nil {
		_ = reader.Close()
	}
	db := c.db
	c.db = nil
	if db == nil {
		return nil
	}
	return db.Close()
}

// cachePath is the cache database inside the SQLite home, or empty when the
// runtime has no home to open it from.
func (c *TurnMetadataCache) cachePath() string {
	if c == nil {
		return ""
	}
	home := strings.TrimSpace(c.sqlite.Home())
	if home == "" {
		return ""
	}
	return filepath.Join(home, turnMetadataCacheFile)
}

// delete drops every staged or published row for a deleted thread.
func (c *TurnMetadataCache) delete(ctx context.Context, rollout string) error {
	db, err := c.writer(ctx)
	if err != nil {
		return err
	}
	if _, err := state.ExecWrite(ctx, db, `DELETE FROM turns WHERE rollout = ?`, rollout); err != nil {
		return fmt.Errorf("delete cached turn metadata: %w", err)
	}
	return nil
}

// save stages a turn's facts. The first batch supersedes any abandoned private
// turn in the rollout; a later batch publishes the remaining items only when the
// private row still belongs to this turn, so a discarded prefix can never be
// published alone.
func (c *TurnMetadataCache) save(ctx context.Context, rollout string, turn *turnMetadataActiveTurn, items []turnMetadataItem, completion *turnMetadataCompletion) error {
	if c == nil || turn == nil {
		return errors.New("turn metadata cache requires an active turn")
	}
	firstBatch := turn.count == int64(len(items))
	contributions := extractTurnMetadataItems(items, turn.id)
	position := int64(-1)
	var answer any
	if completion != nil {
		position = completion.end
		if completion.finalAgentOrdinal != nil {
			answer = *completion.finalAgentOrdinal
		}
	}
	db, err := c.writer(ctx)
	if err != nil {
		return err
	}
	tx, err := state.BeginImmediateTx(ctx, db)
	if err != nil {
		return fmt.Errorf("begin cached turn metadata: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	var row int64
	if firstBatch {
		if _, err := tx.ExecContext(ctx, `DELETE FROM turns WHERE rollout = ? AND turn_id <> ? AND position < 0`, rollout, turn.id); err != nil {
			return fmt.Errorf("discard abandoned cached turn: %w", err)
		}
		err = tx.QueryRowContext(ctx,
			`INSERT INTO turns (rollout, turn_id, position, final_agent_ordinal) VALUES (?, ?, ?, ?) RETURNING id`,
			rollout, turn.id, position, answer).Scan(&row)
	} else {
		err = tx.QueryRowContext(ctx,
			`UPDATE turns SET position = ?, final_agent_ordinal = ? WHERE rollout = ? AND turn_id = ? AND position < 0 RETURNING id`,
			position, answer, rollout, turn.id).Scan(&row)
	}
	if err != nil {
		return fmt.Errorf("stage cached turn metadata: %w", err)
	}
	for _, contribution := range contributions {
		if contribution.records == "[]" {
			continue
		}
		// json_each('null') emits one null payload, which marks unsupported input.
		if _, err := tx.ExecContext(ctx, `
INSERT INTO facts (turn, ordinal, item_id, fact_index, payload)
SELECT ?, ?, ?, COALESCE(key, 0), CAST(value AS BLOB) FROM json_each(?)`,
			row, int64(contribution.ordinal), contribution.itemID, contribution.records); err != nil {
			return fmt.Errorf("stage cached turn facts: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit cached turn metadata: %w", err)
	}
	return nil
}

// apply consumes one committed change. Only a turn whose batches arrived
// without a byte gap, and whose completion still matches indexed history, can
// publish its metadata.
func (c *TurnMetadataCache) apply(runtime *state.StateRuntime, active map[string]*turnMetadataActiveTurn, change state.TurnChange) {
	ctx := context.Background()
	if change.Deleted {
		delete(active, change.Rollout)
		_ = c.delete(ctx, change.Rollout)
		return
	}
	// A full queue or another writer can skip a replacement without changing the
	// stored item count, so a byte gap always abandons the active turn.
	current := active[change.Rollout]
	delete(active, change.Rollout)
	if current != nil && current.nextByte != change.StartByteOffset {
		current = nil
	}
	var items []turnMetadataItem
	for _, at := range change.Changes {
		for _, turn := range at.Turns {
			if turn.Status == string(TurnStatusInProgress) {
				if current == nil || current.id != turn.TurnID {
					items = nil
					current = &turnMetadataActiveTurn{id: turn.TurnID, start: int64(at.Ordinal)}
				}
				continue
			}
			var done *turnMetadataActiveTurn
			if current != nil && current.id == turn.TurnID {
				done, current = current, nil
			}
			if done == nil {
				continue
			}
			batch := items
			items = nil
			if turn.Status != string(TurnStatusCompleted) {
				continue
			}
			end, finalAgentOrdinal, found, err := runtime.CompletedTurnMetadata(ctx, change.Rollout, done.id, done.start, int64(at.Ordinal), done.count, done.promptID)
			if err != nil || !found {
				continue
			}
			_ = c.save(ctx, change.Rollout, done, batch, &turnMetadataCompletion{end: end, finalAgentOrdinal: finalAgentOrdinal})
		}
		for _, item := range at.Items {
			if current == nil || current.id != item.TurnID {
				continue
			}
			current.count++
			// Only the history writer knows whether a first tool output delivered a prompt,
			// so the first item is a candidate either way and completion confirms the ID.
			inSummary := current.promptID == nil &&
				(item.ItemType == turnMetadataItemUserMessage ||
					(current.count == 1 && turnMetadataItemIsFunctionCallOutput(item.ItemJSON)))
			if inSummary {
				itemID := item.ItemID
				current.promptID = &itemID
			}
			items = append(items, turnMetadataItem{
				ordinal:   at.Ordinal,
				itemID:    item.ItemID,
				inSummary: inSummary,
				payload:   item.ItemJSON,
			})
		}
	}
	if current == nil {
		return
	}
	if len(items) > 0 {
		if err := c.save(ctx, change.Rollout, current, items, nil); err != nil {
			return
		}
	}
	current.nextByte = change.EndByteOffset
	active[change.Rollout] = current
}

// turnMetadataMaxRepeatedIDBytes bounds the IDs an inline image reference
// repeats in every record (Rust #69723 `MAX_REPEATED_ID_BYTES`).
const turnMetadataMaxRepeatedIDBytes = 256

// extractTurnMetadataItems derives each item's ordered facts, mirroring Rust
// `extract_item_metadata`: the cache stores the item ID on every fact, so the
// repeated ID size is bounded without capping the number of facts. Inline
// image records carry the public coordinates of their image without its
// pixels (Rust #69723).
func extractTurnMetadataItems(items []turnMetadataItem, turnID string) []turnMetadataContribution {
	if len(items) == 0 {
		return nil
	}
	out := make([]turnMetadataContribution, 0, len(items))
	for _, item := range items {
		if item.inSummary && turnMetadataItemIsFunctionCallOutput(item.payload) {
			// Rust #67995: an output that delivered the prompt is not a tool receipt,
			// so it contributes no facts of its own.
			continue
		}
		itemID := item.itemID
		if embedded := turnMetadataItemID(item.payload); embedded != "" {
			itemID = embedded
		}
		records := "null"
		facts, supported := extractTurnMetadataFacts(item.payload, item.inSummary)
		if supported && (len(facts) <= 1 || len(itemID) <= turnMetadataMaxRepeatedIDBytes) {
			if !item.inSummary {
				attachTurnMetadataImageRefs(turnID, itemID, item.payload, facts)
			}
			encoded, err := json.Marshal(facts)
			if err == nil {
				records = string(encoded)
			}
		}
		out = append(out, turnMetadataContribution{ordinal: item.ordinal, itemID: itemID, records: records})
	}
	return out
}

// attachTurnMetadataImageRefs fills each inline image record's imageRef, mirroring
// Rust #69723 `extract_item_metadata`. An oversized turn, item, or client ID
// repeats on every record, so such records keep imageRef unset while the image
// records themselves are preserved.
func attachTurnMetadataImageRefs(turnID string, itemID string, payload []byte, facts []ThreadTurnMetadataRecord) {
	if len(turnID) > turnMetadataMaxRepeatedIDBytes || len(itemID) > turnMetadataMaxRepeatedIDBytes {
		return
	}
	var item map[string]any
	if json.Unmarshal(payload, &item) != nil {
		return
	}
	if clientID := turnMetadataOptionalClientID(item); clientID != nil && len(*clientID) > turnMetadataMaxRepeatedIDBytes {
		return
	}
	for _, reference := range turnMetadataImageRefs(turnID, itemID, item) {
		if int(reference.Index) >= len(facts) {
			continue
		}
		record := &facts[reference.Index]
		switch {
		case record.SteerInlineImage != nil:
			ref := reference
			record.SteerInlineImage.ImageRef = &ref
		case record.GeneratedImage != nil:
			ref := reference
			record.GeneratedImage.ImageRef = &ref
		}
	}
}

// turnMetadataItemIsFunctionCallOutput reports whether a projected payload is a
// standalone function-call output.
func turnMetadataItemIsFunctionCallOutput(payload []byte) bool {
	var probe struct {
		Type string `json:"type"`
	}
	if json.Unmarshal(payload, &probe) != nil {
		return false
	}
	return probe.Type == "functionCallOutput" || probe.Type == "function_call_output"
}

// turnMetadataItemID reads the canonical item's own id.
func turnMetadataItemID(payload []byte) string {
	var item map[string]any
	if err := json.Unmarshal(payload, &item); err != nil {
		return ""
	}
	return turnMetadataString(item, "id")
}

// extractTurnMetadataFacts derives one item's records, or reports that the item
// is unsupported and leaves its turn unavailable. Rust
// `turn_metadata_extractors::extract`.
func extractTurnMetadataFacts(payload []byte, inSummary bool) ([]ThreadTurnMetadataRecord, bool) {
	var item map[string]any
	if err := json.Unmarshal(payload, &item); err != nil {
		return nil, false
	}
	if turnMetadataString(item, "id") == "" {
		return nil, false
	}
	clientID := turnMetadataOptionalClientID(item)
	switch turnMetadataString(item, "type") {
	case turnMetadataItemUserMessage:
		content, _ := item["content"].([]any)
		return collectTurnMetadataSuppliedInputs(content, clientID, inSummary)
	case turnMetadataItemWebSearch:
		return collectTurnMetadataWebSearch(item), true
	case turnMetadataItemImageGeneration:
		return []ThreadTurnMetadataRecord{collectTurnMetadataGeneratedImage(item)}, true
	case turnMetadataItemReasoning:
		// Rust checks every summary section and ignores raw content. An
		// all-empty summary contributes no facts; a non-empty summary becomes a
		// single `reasoning` record.
		entries := turnMetadataAnySlice(item["summary"])
		for _, entry := range entries {
			text, ok := entry.(string)
			if !ok {
				return nil, false
			}
			if text != "" {
				return []ThreadTurnMetadataRecord{{Type: "reasoning"}}, true
			}
		}
		return []ThreadTurnMetadataRecord{}, true
	case turnMetadataItemAgentMessage:
		phase, _ := item["phase"].(string)
		if phase != "commentary" {
			return nil, false
		}
		for _, key := range []string{"moderation", "delivery", "questions", "memoryCitation"} {
			if value, present := item[key]; present && value != nil {
				return nil, false
			}
		}
		text, _ := item["text"].(string)
		for _, line := range strings.Split(text, "\n") {
			trimmedLeft := strings.TrimLeft(line, " \t\r\f\v")
			if strings.HasPrefix(trimmedLeft, "::") ||
				(strings.Contains(line, "::") && strings.ContainsAny(line, "{[")) ||
				strings.Contains(text, "\ue200") || strings.Contains(text, "†L") ||
				strings.Contains(text, ":codex-file-citation") {
				return nil, false
			}
		}
		if strings.TrimSpace(text) == "" {
			return []ThreadTurnMetadataRecord{}, true
		}
		return []ThreadTurnMetadataRecord{{Type: "commentary"}}, true
	case turnMetadataItemCommandExecution:
		// The real extractor receives `ThreadItemPayload::CommandExecution`, so
		// required serde fields must deserialize before the activity rules run.
		// Projected history can contain older or foreign payloads; those must
		// leave the turn unavailable rather than be summarized as a command.
		if _, ok := item["command"].(string); !ok {
			return nil, false
		}
		if _, ok := item["cwd"].(string); !ok {
			return nil, false
		}
		status, _ := item["status"].(string)
		if status != "inProgress" && status != "completed" && status != "failed" && status != "declined" {
			return nil, false
		}
		rawActions, ok := item["commandActions"].([]any)
		if !ok {
			return nil, false
		}
		actions := turnMetadataAnySlice(rawActions)
		for _, rawAction := range actions {
			action, _ := rawAction.(map[string]any)
			if action == nil {
				return nil, false
			}
			kind, _ := action["type"].(string)
			path, pathOK := action["path"].(string)
			name, _ := action["name"].(string)
			switch kind {
			case "read":
				if _, ok := action["command"].(string); !ok {
					return nil, false
				}
				if _, ok := action["name"].(string); !ok {
					return nil, false
				}
				if _, ok := action["path"].(string); !ok {
					return nil, false
				}
				if turnMetadataSkillPath(path) || turnMetadataSkillPath(name) {
					return nil, false
				}
			case "search", "listFiles":
				if _, ok := action["command"].(string); !ok {
					return nil, false
				}
				if pathOK && turnMetadataSkillPath(path) {
					return nil, false
				}
			case "unknown":
				if _, ok := action["command"].(string); !ok {
					return nil, false
				}
			default:
				return nil, false
			}
		}
		return []ThreadTurnMetadataRecord{{Type: "command"}}, true
	case turnMetadataItemSleep:
		return []ThreadTurnMetadataRecord{}, true
	default:
		return nil, false
	}
}

// collectTurnMetadataSuppliedInputs records the sources a user message supplied.
// The opening prompt contributes its local image paths as attachments; a steer
// contributes one record per input, keeping the original content index so a
// client can fetch a data-URL image's preview bytes from the input itself
// (Rust #66597 `turn_metadata_extractors/attachments.rs`). Audio inputs are
// unsupported, which leaves the whole turn unavailable.
func collectTurnMetadataSuppliedInputs(content []any, clientID *string, inSummary bool) ([]ThreadTurnMetadataRecord, bool) {
	records := []ThreadTurnMetadataRecord{}
	// takeClientID keeps the client message ID on the first emitted record only.
	takeClientID := func() *string {
		taken := clientID
		clientID = nil
		return taken
	}
	for index, entry := range content {
		if int64(index) > math.MaxUint32 {
			return nil, false
		}
		input := turnMetadataObject(entry)
		inputType := turnMetadataString(input, "type")
		if inputType == "audio" || inputType == "localAudio" {
			return nil, false
		}
		if inSummary {
			if inputType != "localImage" {
				continue
			}
			records = append(records, ThreadTurnMetadataRecord{
				Type:       ThreadTurnMetadataAttachmentRecordType,
				Attachment: &ThreadTurnMetadataAttachment{Path: turnMetadataString(input, "path")},
			})
			continue
		}
		if inputType == "image" && turnMetadataInlineDataURL(input) {
			records = append(records, ThreadTurnMetadataRecord{
				Type: ThreadTurnMetadataSteerInlineImageRecordType,
				SteerInlineImage: &ThreadTurnMetadataSteerInlineImage{
					ContentIndex: index,
					ClientID:     takeClientID(),
					Detail:       turnMetadataStringPtr(input["detail"]),
				},
			})
			continue
		}
		records = append(records, ThreadTurnMetadataRecord{
			Type:  ThreadTurnMetadataSteerRecordType,
			Steer: &ThreadTurnMetadataSteer{ContentIndex: index, ClientID: takeClientID(), Input: turnMetadataSteerInput(input)},
		})
	}
	return records, true
}

// turnMetadataInlineDataURL reports whether an image input carries its bytes
// inline as a data URL rather than referencing a stored path.
func turnMetadataInlineDataURL(input map[string]any) bool {
	url := turnMetadataString(input, "url")
	return len(url) >= len("data:") && strings.EqualFold(url[:len("data:")], "data:")
}

// turnMetadataImageRefs returns the public coordinates of every inline image
// an item carries, mirroring Rust #69723 `metadata_refs`: the opening prompt
// already travels in the summary, and other images need the same coordinates as
// an item read without retaining their pixels.
func turnMetadataImageRefs(turnID string, itemID string, item map[string]any) []ThreadImageRef {
	switch turnMetadataString(item, "type") {
	case turnMetadataItemUserMessage:
		clientID := turnMetadataOptionalClientID(item)
		content, _ := item["content"].([]any)
		refs := []ThreadImageRef{}
		attachmentIndex := 0
		for index, entry := range content {
			input := turnMetadataObject(entry)
			inputType := turnMetadataString(input, "type")
			if inputType != "image" && inputType != "localImage" {
				continue
			}
			// File IDs, local paths and remote URLs keep their attachment slot
			// but yield no reference.
			if inputType == "image" && turnMetadataString(input, "fileId") == "" {
				if payload, ok := threadInlineImageBody(turnMetadataString(input, "url")); ok {
					refs = append(refs, *threadImageRef(turnID, itemID, index, payload, threadUserInputSourceKey(clientID, attachmentIndex)))
				}
			}
			attachmentIndex++
		}
		return refs
	case turnMetadataItemImageGeneration:
		if turnMetadataString(item, "fileId") != "" {
			return nil
		}
		payload, ok := threadGeneratedImageBody(turnMetadataString(item, "result"))
		if !ok {
			return nil
		}
		return []ThreadImageRef{*threadImageRef(turnID, itemID, 0, payload, nil)}
	default:
		return nil
	}
}

// turnMetadataSteerInput returns the original input entry. Rust deserializes it
// into `UserInput` and re-serializes it, which always emits the text input's
// `text_elements` collection, so an input stored without it is completed here.
func turnMetadataSteerInput(input map[string]any) map[string]any {
	if turnMetadataString(input, "type") != "text" {
		return input
	}
	if _, ok := input["text_elements"]; ok {
		return input
	}
	completed := make(map[string]any, len(input)+1)
	for key, value := range input {
		completed[key] = value
	}
	completed["text_elements"] = []any{}
	return completed
}

// collectTurnMetadataGeneratedImage keeps one image generation's display and
// lookup facts while leaving the inline pixels and the revised prompt text on
// the original item (Rust #66631 `turn_metadata_extractors/images.rs`).
func collectTurnMetadataGeneratedImage(item map[string]any) ThreadTurnMetadataRecord {
	image := &ThreadTurnMetadataGeneratedImage{
		Status:                turnMetadataString(item, "status"),
		FileID:                turnMetadataStringPtr(item["fileId"]),
		SavedPath:             turnMetadataStringPtr(item["savedPath"]),
		GenerationID:          turnMetadataStringPtrFromKeys(item, "generationId", "generation_id"),
		SavedPathURI:          utils.EnvironmentPathURIFromWire(turnMetadataString(item, "savedPathUri")),
		Failure:               item["failure"],
		TransparentBackground: turnMetadataBoolPtr(item["transparentBackground"]),
	}
	if prompt, ok := item["revisedPrompt"].(string); ok {
		lowered := strings.ToLower(prompt)
		panorama := strings.Contains(lowered, "360") ||
			strings.Contains(lowered, "equirectangular") ||
			strings.Contains(lowered, "panorama")
		image.HasPanoramaPrompt = &panorama
	}
	return ThreadTurnMetadataRecord{
		Type:           ThreadTurnMetadataGeneratedImageRecordType,
		GeneratedImage: image,
	}
}

// turnMetadataStringPtr keeps a stored string, or nil when the field is absent.
func turnMetadataStringPtr(value any) *string {
	text, ok := value.(string)
	if !ok {
		return nil
	}
	return &text
}

// turnMetadataStringPtrFromKeys reads the first non-empty string among keys.
func turnMetadataStringPtrFromKeys(values map[string]any, keys ...string) *string {
	for _, key := range keys {
		if text := turnMetadataString(values, key); text != "" {
			return &text
		}
	}
	return nil
}

// turnMetadataBoolPtr keeps a stored boolean, or nil when the field is absent.
func turnMetadataBoolPtr(value any) *bool {
	flag, ok := value.(bool)
	if !ok {
		return nil
	}
	return &flag
}

// collectTurnMetadataWebSearch emits each query and link separately in provider
// order. Rust `turn_metadata_extractors/web_search.rs`.
func collectTurnMetadataWebSearch(item map[string]any) []ThreadTurnMetadataRecord {
	records := []ThreadTurnMetadataRecord{}
	emit := func(query *string, queries []string, viewedURL *string, links []ThreadTurnSearchLink) {
		records = append(records, ThreadTurnMetadataRecord{
			Type: ThreadTurnMetadataWebSearchRecordType,
			ThreadTurnMetadataWebSearch: ThreadTurnMetadataWebSearch{
				Query:     query,
				Queries:   queries,
				ViewedURL: viewedURL,
				Links:     links,
			},
		})
	}
	action := turnMetadataObject(item["action"])
	query := turnMetadataString(item, "query")
	switch turnMetadataString(action, "type") {
	case "search":
		queries := turnMetadataStringSlice(action["queries"])
		first := []string{}
		if len(queries) > 0 {
			first = []string{queries[0]}
		}
		var singular *string
		if value, ok := action["query"].(string); ok {
			singular = &value
		}
		emit(singular, first, nil, nil)
		if len(queries) > 1 {
			for _, entry := range queries[1:] {
				emit(nil, []string{entry}, nil, nil)
			}
		}
	case "openPage", "findInPage":
		var viewedURL *string
		if url, ok := action["url"].(string); ok {
			viewedURL = &url
		}
		emit(nil, []string{}, viewedURL, nil)
	default:
		// An absent or unrecognized action still reports the singular query.
		emit(nil, []string{query}, nil, nil)
	}
	results, _ := item["results"].([]any)
	for _, raw := range results {
		result := turnMetadataObject(raw)
		url := turnMetadataString(result, "url")
		if url == "" {
			continue
		}
		link := ThreadTurnSearchLink{URL: url}
		if title, ok := result["title"].(string); ok {
			link.Title = &title
		}
		emit(nil, []string{}, nil, []ThreadTurnSearchLink{link})
	}
	return records
}

func turnMetadataObject(value any) map[string]any {
	object, _ := value.(map[string]any)
	return object
}

// turnMetadataOptionalClientID reads the client message ID a user message
// carries, or nil when the item has none. Rust #66597 surfaces it on the first
// supplied-source record only.
func turnMetadataOptionalClientID(item map[string]any) *string {
	clientID := turnMetadataString(item, "clientId")
	if clientID == "" {
		clientID = turnMetadataString(item, "client_id")
	}
	if clientID == "" {
		return nil
	}
	return &clientID
}

func turnMetadataString(values map[string]any, key string) string {
	if values == nil {
		return ""
	}
	text, _ := values[key].(string)
	return text
}

func turnMetadataStringSlice(value any) []string {
	entries, _ := value.([]any)
	out := make([]string, 0, len(entries))
	for _, entry := range entries {
		text, _ := entry.(string)
		out = append(out, text)
	}
	return out
}

func turnMetadataAnySlice(value any) []any {
	if value == nil {
		return nil
	}
	if slice, ok := value.([]any); ok {
		return slice
	}
	return nil
}

func turnMetadataSkillPath(path string) bool {
	parts := strings.FieldsFunc(strings.TrimSpace(path), func(r rune) bool { return r == '/' || r == '\\' })
	hasRoot, hasSkill := false, false
	for _, part := range parts {
		lower := strings.ToLower(part)
		if lower == ".codex" || lower == ".agents" || lower == "plugins" {
			hasRoot = true
		}
		if lower == "skills" || lower == "skill.md" {
			hasSkill = true
		}
	}
	return hasRoot && hasSkill
}
