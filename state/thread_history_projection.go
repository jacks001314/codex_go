package state

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"codex_go/realtime"
	"codex_go/rollout"
)

type ThreadHistoryProjectionState struct {
	NextRolloutByteOffset uint64
	NextRolloutOrdinal    uint64
}

const maxSQLiteInteger = uint64(1<<63 - 1)

type threadHistoryTurnChange struct {
	TurnID      string
	RootTurnID  *string
	Status      string
	Error       json.RawMessage
	StartedAt   *int64
	CompletedAt *int64
	DurationMS  *int64
}

type threadHistoryItemChange struct {
	TurnID        string
	ItemID        string
	ItemType      string
	ItemJSON      json.RawMessage
	StartedAtMS   *int64
	CompletedAtMS *int64
}

// threadHistoryRealtimeChange is one canonical realtime timeline item
// projected into thread_realtime_items (Rust RolloutItem::RealtimeItem).
type threadHistoryRealtimeChange struct {
	ItemID      string
	ItemType    string
	ItemJSON    json.RawMessage
	CreatedAtMS int64
}

type threadHistoryChanges struct {
	Turns    []threadHistoryTurnChange
	Items    []threadHistoryItemChange
	Realtime []threadHistoryRealtimeChange
}

type threadHistoryEvent struct {
	Type               string          `json:"type"`
	TurnID             string          `json:"turn_id"`
	TurnIDCamel        string          `json:"turnId"`
	RootTurnID         *string         `json:"root_turn_id"`
	RootTurnIDCamel    *string         `json:"rootTurnId"`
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
	Error              json.RawMessage `json:"error"`
	Item               json.RawMessage `json:"item"`
}

func LoadThreadHistoryProjectionState(ctx context.Context, db *sql.DB, threadID string) (*ThreadHistoryProjectionState, error) {
	if db == nil {
		return nil, errors.New("thread history database is nil")
	}
	var byteOffset, ordinal int64
	err := db.QueryRowContext(ctx, `
SELECT next_rollout_byte_offset, next_rollout_ordinal
FROM thread_history_projection_state
WHERE thread_id = ?`, threadID).Scan(&byteOffset, &ordinal)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read thread history projection: %w", err)
	}
	if byteOffset < 0 || ordinal < 0 {
		return nil, fmt.Errorf("thread history projection for %s has a negative checkpoint", threadID)
	}
	return &ThreadHistoryProjectionState{NextRolloutByteOffset: uint64(byteOffset), NextRolloutOrdinal: uint64(ordinal)}, nil
}

// MaterializeThreadHistory projects a newline-terminated rollout suffix and
// advances its byte/ordinal checkpoint atomically with the projected rows.
//
// This entry does not take the runtime's writer permit; callers that own a
// runtime must use StateRuntime.MaterializeThreadHistory so their write is
// admitted like every other thread-history writer (Rust #60006(b)).
func MaterializeThreadHistory(ctx context.Context, db *sql.DB, threadID string, rolloutPath string, initialOrdinal uint64, subagentHistoryStartOrdinal *uint64) error {
	return materializeThreadHistory(ctx, db, nil, nil, threadID, rolloutPath, func() (uint64, *uint64, error) {
		return initialOrdinal, subagentHistoryStartOrdinal, nil
	}, nil)
}

// MaterializeThreadHistory projects one rollout suffix under the runtime's
// single-writer admission.
func (r *StateRuntime) MaterializeThreadHistory(ctx context.Context, db *sql.DB, threadID string, rolloutPath string, initialOrdinal uint64, subagentHistoryStartOrdinal *uint64) error {
	ctx, cancel := r.historyAcquireContext(ctx)
	defer cancel()
	return materializeThreadHistory(ctx, db, r.acquireHistoryWriter, r.turnChangeSinkFor(threadID, rolloutPath), threadID, rolloutPath, func() (uint64, *uint64, error) {
		return initialOrdinal, subagentHistoryStartOrdinal, nil
	}, nil)
}

// MaterializeThreadHistoryDurableSuffix projects the durable suffix of a flushed
// rollout. When the saved projection already covers the plain rollout's length
// the call returns after one checkpoint read, so a flush with no new durable
// bytes neither opens the rollout nor reads its metadata (Rust #62085).
func MaterializeThreadHistoryDurableSuffix(ctx context.Context, db *sql.DB, threadID string, rolloutPath string, flushedLen *uint64) error {
	return materializeThreadHistory(ctx, db, nil, nil, threadID, rolloutPath, threadHistoryOrdinalsFromRollout(rolloutPath), flushedLen)
}

// MaterializeThreadHistoryDurableSuffix projects one flushed rollout suffix
// under the runtime's single-writer admission.
func (r *StateRuntime) MaterializeThreadHistoryDurableSuffix(ctx context.Context, db *sql.DB, threadID string, rolloutPath string, flushedLen *uint64) error {
	ctx, cancel := r.historyAcquireContext(ctx)
	defer cancel()
	return materializeThreadHistory(ctx, db, r.acquireHistoryWriter, r.turnChangeSinkFor(threadID, rolloutPath), threadID, rolloutPath, threadHistoryOrdinalsFromRollout(rolloutPath), flushedLen)
}

// threadHistoryOrdinalsFromRollout mirrors Rust's in-materializer metadata read:
// the history base and subagent start ordinal come from the rollout header.
func threadHistoryOrdinalsFromRollout(rolloutPath string) func() (uint64, *uint64, error) {
	return func() (uint64, *uint64, error) {
		meta, err := rollout.FirstSessionMeta(rolloutPath)
		if err != nil {
			return 0, nil, fmt.Errorf("read rollout metadata %s: %w", rolloutPath, err)
		}
		initialOrdinal := uint64(0)
		if meta.HistoryBase != nil {
			initialOrdinal = meta.HistoryBase.EndOrdinalExclusive
		}
		return initialOrdinal, meta.SubagentHistoryStartOrdinal, nil
	}
}

// projectionCoversFlushedLength mirrors Rust #62085: a nonzero saved offset
// equal to the plain rollout's length leaves no durable bytes to project.
func projectionCoversFlushedLength(checkpoint *ThreadHistoryProjectionState, flushedLen *uint64) bool {
	return checkpoint != nil && checkpoint.NextRolloutByteOffset > 0 && flushedLen != nil && *flushedLen == checkpoint.NextRolloutByteOffset
}

func materializeThreadHistory(ctx context.Context, db *sql.DB, admit func(context.Context) (func(), error), sink *turnChangeSink, threadID string, rolloutPath string, loadOrdinals func() (uint64, *uint64, error), flushedLen *uint64) error {
	if ctx == nil {
		ctx = context.Background()
	}
	threadID = strings.TrimSpace(threadID)
	if db == nil {
		return errors.New("thread history database is nil")
	}
	if threadID == "" {
		return errors.New("thread id is required")
	}
	checkpoint, err := LoadThreadHistoryProjectionState(ctx, db, threadID)
	if err != nil {
		return err
	}
	// Rust #62085 checks the flushed length before the rollout header is read.
	if projectionCoversFlushedLength(checkpoint, flushedLen) {
		return nil
	}
	initialOrdinal, subagentHistoryStartOrdinal, err := loadOrdinals()
	if err != nil {
		return err
	}
	startOffset, expectedOrdinal := uint64(0), initialOrdinal
	if checkpoint != nil {
		startOffset = checkpoint.NextRolloutByteOffset
		expectedOrdinal = checkpoint.NextRolloutOrdinal
	}
	validate := func(line *rollout.Line) error {
		if subagentHistoryStartOrdinal != nil && line.Ordinal != nil && *line.Ordinal < *subagentHistoryStartOrdinal {
			return nil
		}
		_, err := projectThreadHistoryLine(line)
		return err
	}
	steps, nextOffset, err := readThreadHistoryProjectionSteps(ctx, rolloutPath, startOffset, expectedOrdinal, validate)
	if err != nil {
		// Rust #53947: a cancelled caller stops the rollout read and reports it
		// as an error, so a partial read is never committed as a checkpoint.
		if ctxErr := ctx.Err(); ctxErr != nil && errors.Is(err, rollout.ErrRolloutReadCancelled) {
			return fmt.Errorf("read thread history projection: %w", ctxErr)
		}
		return fmt.Errorf("read thread history projection: %w", err)
	}
	if len(steps) == 0 && startOffset == nextOffset {
		return nil
	}
	return applyThreadHistoryProjection(ctx, db, admit, sink, threadID, rolloutPath, startOffset, nextOffset, initialOrdinal, subagentHistoryStartOrdinal, steps)
}

// ErrThreadHistoryNotFound reports a projection batch whose thread no longer
// exists: deletion removed the rollout before clearing its checkpoint, so a
// batch already read from that file must not recreate the history (Rust
// #63456 `ThreadNotFound`).
var ErrThreadHistoryNotFound = errors.New("thread not found")

// readThreadHistoryProjectionSteps mirrors Rust #53947's
// `read_projection_steps` (`read_projection_steps_sync(..., || stop.is_closed())`
// in thread-store/src/local/thread_history_materialization.rs): the read
// observes the lifetime of the calling task, so a cancelled turn stops
// projecting instead of finishing the read and advancing the checkpoint. The
// predicate is passed into the rollout reader, whose checks are the
// cancellation points (before opening, during decompression, and between
// history records).
// admitHistoryWrite takes the writer permit when the caller supplied one.
func admitHistoryWrite(ctx context.Context, admit func(context.Context) (func(), error)) (func(), error) {
	if admit == nil {
		return func() {}, nil
	}
	release, err := admit(ctx)
	if err != nil {
		return nil, err
	}
	if release == nil {
		release = func() {}
	}
	return release, nil
}

func readThreadHistoryProjectionSteps(ctx context.Context, rolloutPath string, startOffset uint64, expectedOrdinal uint64, validate func(*rollout.Line) error) ([]rollout.ProjectionStep, uint64, error) {
	return rollout.ReadProjectionStepsCancellable(rolloutPath, startOffset, expectedOrdinal, validate, func() bool {
		return ctx.Err() != nil
	})
}

func applyThreadHistoryProjection(ctx context.Context, db *sql.DB, admit func(context.Context) (func(), error), sink *turnChangeSink, threadID string, rolloutPath string, startOffset uint64, nextOffset uint64, initialOrdinal uint64, subagentHistoryStartOrdinal *uint64, steps []rollout.ProjectionStep) (err error) {
	if startOffset > maxSQLiteInteger || nextOffset > maxSQLiteInteger || initialOrdinal > maxSQLiteInteger {
		return errors.New("thread history projection checkpoint exceeds SQLite integer range")
	}
	for _, step := range steps {
		if step.Ordinal > maxSQLiteInteger || step.EndOrdinalExclusive > maxSQLiteInteger || step.StartByteOffset > maxSQLiteInteger || step.EndByteOffset > maxSQLiteInteger {
			return errors.New("thread history projection step exceeds SQLite integer range")
		}
	}
	// Rust #60006(b): the writer permit is taken before the snapshot, so a
	// projection never starts its write transaction while another one holds it.
	// Without that, several IMMEDIATE writers queue on SQLite's write lock and
	// every reader behind them pays for the queue.
	release, err := admitHistoryWrite(ctx, admit)
	if err != nil {
		return fmt.Errorf("admit thread history projection: %w", err)
	}
	defer release()
	// Writer admission retries a busy slot before any read snapshot is taken
	// (Rust #54369 `7ae8319917`).
	conn, err := BeginImmediate(ctx, db)
	if err != nil {
		return fmt.Errorf("begin thread history projection: %w", err)
	}
	defer conn.Close()
	defer func() {
		if err != nil {
			_, _ = conn.ExecContext(context.Background(), `ROLLBACK`)
		}
	}()

	expectedOffset, committedOrdinal := uint64(0), initialOrdinal
	var storedOffset, storedOrdinal int64
	queryErr := conn.QueryRowContext(ctx, `
SELECT next_rollout_byte_offset, next_rollout_ordinal
FROM thread_history_projection_state
WHERE thread_id = ?`, threadID).Scan(&storedOffset, &storedOrdinal)
	switch {
	case queryErr == nil:
		if storedOffset < 0 || storedOrdinal < 0 {
			return fmt.Errorf("thread history projection for %s has a negative checkpoint", threadID)
		}
		expectedOffset, committedOrdinal = uint64(storedOffset), uint64(storedOrdinal)
	case queryErr != sql.ErrNoRows:
		return fmt.Errorf("read transactional thread history projection: %w", queryErr)
	default:
		// Rust #63456: deletion unlinks the rollout before clearing the
		// checkpoint, so a missing checkpoint next to a missing rollout means a
		// batch read from the deleted file must not recreate its history.
		if strings.TrimSpace(rolloutPath) != "" {
			if _, exists := rollout.ExistingRolloutPath(rolloutPath); !exists {
				return fmt.Errorf("%w: %s", ErrThreadHistoryNotFound, threadID)
			}
		}
	}
	if expectedOffset < startOffset {
		return fmt.Errorf("thread history projection for %s is behind durable rollout", threadID)
	}
	// Another reader may have committed part of this batch. Rust #63456 replays
	// the covered prefix instead of failing, and a batch that is fully covered
	// commits nothing.
	replaying := expectedOffset > startOffset
	if replaying && expectedOffset >= nextOffset {
		if _, err := conn.ExecContext(context.Background(), `ROLLBACK`); err != nil {
			return fmt.Errorf("rollback covered thread history projection: %w", err)
		}
		return nil
	}
	nextOrdinal := committedOrdinal
	// Rust #66364: only a continuous, gap-free stream of decoded lines can be
	// published to the turn-metadata subscriber, so track the bytes this batch
	// verified in order and remember the ordinals that actually changed.
	verified := sink != nil
	verifiedEnd := expectedOffset
	var changed []TurnChangeOrdinal
	// Rust #66798 rotates the persisted-items revision only when this batch
	// actually changed items, so a turn-only update keeps the revision clients
	// already fetched item pages under.
	itemsChanged := false
	for _, step := range steps {
		switch step.Kind {
		case rollout.ProjectionSkippedOrdinalRange:
			if replaying && step.EndOrdinalExclusive <= committedOrdinal {
				continue
			}
			if step.Ordinal != nextOrdinal || step.EndOrdinalExclusive <= step.Ordinal {
				return fmt.Errorf("thread history projection for %s has an invalid skipped ordinal range", threadID)
			}
			nextOrdinal = step.EndOrdinalExclusive
			// A skipped line may belong to a later turn.
			verified = false
		case rollout.ProjectionLine:
			if replaying && step.EndByteOffset <= expectedOffset {
				continue
			}
			if step.Ordinal != nextOrdinal || step.Line == nil {
				return fmt.Errorf("thread history projection for %s expected ordinal %d, got %d", threadID, nextOrdinal, step.Ordinal)
			}
			changes := threadHistoryChanges{}
			verifiable := subagentHistoryStartOrdinal == nil || step.Ordinal >= *subagentHistoryStartOrdinal
			if verifiable {
				changes, err = projectThreadHistoryLine(step.Line)
				if err != nil {
					return err
				}
			}
			if err := applyThreadHistoryChanges(ctx, conn, threadID, step, changes); err != nil {
				return err
			}
			itemsChanged = itemsChanged || len(changes.Items) > 0
			// Inherited subagent history and a rollback marker describe history this
			// batch cannot vouch for (Rust `verifiable`).
			if verifiable && step.Line.ThreadRolledBack != nil {
				verifiable = false
			}
			if verified {
				verified = verifiable && verifiedEnd == step.StartByteOffset
			}
			verifiedEnd = step.EndByteOffset
			if verified && (len(changes.Turns) > 0 || len(changes.Items) > 0) {
				changed = append(changed, TurnChangeOrdinal{Ordinal: step.Ordinal, Turns: changes.Turns, Items: changes.Items})
			}
			if step.Ordinal == ^uint64(0) {
				return errors.New("rollout ordinal exceeds integer range")
			}
			nextOrdinal++
		default:
			return fmt.Errorf("unknown thread history projection step %q", step.Kind)
		}
	}
	// Rust #66798 keeps `items_revision` opaque and rotates it when this batch
	// changed items, or when the stored checkpoint did not describe the byte
	// offset this batch started from (an older writer advanced it alone). The
	// revision's byte offset always follows the new checkpoint so a reader can
	// tell a stale revision from a current one.
	if _, err := conn.ExecContext(ctx, `
INSERT INTO thread_history_projection_state (
    thread_id,
    next_rollout_byte_offset,
    next_rollout_ordinal,
    items_revision,
    items_revision_byte_offset
) VALUES (?1, ?2, ?3, hex(randomblob(16)), ?2)
ON CONFLICT(thread_id) DO UPDATE SET
    items_revision = CASE
        WHEN ?4 OR items_revision_byte_offset IS NOT next_rollout_byte_offset
        THEN excluded.items_revision
        ELSE items_revision
    END,
    items_revision_byte_offset = excluded.next_rollout_byte_offset,
    next_rollout_byte_offset = excluded.next_rollout_byte_offset,
    next_rollout_ordinal = excluded.next_rollout_ordinal`, threadID, sqliteInt(nextOffset), sqliteInt(nextOrdinal), boolToInt64(itemsChanged)); err != nil {
		return fmt.Errorf("advance thread history projection: %w", err)
	}
	if _, err := conn.ExecContext(ctx, `COMMIT`); err != nil {
		return fmt.Errorf("commit thread history projection: %w", err)
	}
	if sink != nil {
		if !verified || verifiedEnd != nextOffset {
			sink.stop()
		} else {
			sink.publish(TurnChange{
				Rollout:         threadID,
				StartByteOffset: expectedOffset,
				EndByteOffset:   nextOffset,
				Changes:         changed,
			})
		}
	}
	return nil
}

func projectThreadHistoryLine(line *rollout.Line) (threadHistoryChanges, error) {
	changes := threadHistoryChanges{}
	if line != nil && line.Type == "realtime_item" {
		return projectThreadHistoryRealtimeLine(line)
	}
	// The reader canonicalizes a persisted `response_item` line to `item`, which
	// is also the in-memory name of a model history item.
	if line != nil && (line.Type == "item" || line.Type == "response_item") {
		return projectThreadHistoryResponseItemLine(line)
	}
	if line == nil || line.Type != "event_msg" || len(line.Payload) == 0 {
		return changes, nil
	}
	var event threadHistoryEvent
	if err := json.Unmarshal(line.Payload, &event); err != nil {
		return changes, err
	}
	turnID := firstHistoryString(event.TurnID, event.TurnIDCamel)
	rootTurnID := firstHistoryStringPtr(event.RootTurnID, event.RootTurnIDCamel)
	switch normalizeThreadHistoryEventType(event.Type) {
	case "turn_started":
		if turnID == "" {
			return changes, errors.New("turn_started event is missing turn_id")
		}
		changes.Turns = append(changes.Turns, threadHistoryTurnChange{TurnID: turnID, RootTurnID: rootTurnID, Status: "inProgress", StartedAt: firstHistoryInt64(event.StartedAt, event.StartedAtCamel)})
	case "turn_complete":
		if turnID == "" {
			return changes, errors.New("turn_complete event is missing turn_id")
		}
		status := "completed"
		if rawJSONPresent(event.Error) {
			status = "failed"
		}
		changes.Turns = append(changes.Turns, threadHistoryTurnChange{
			TurnID: turnID, RootTurnID: rootTurnID, Status: status, Error: cloneRawJSON(event.Error),
			StartedAt: firstHistoryInt64(event.StartedAt, event.StartedAtCamel), CompletedAt: firstHistoryInt64(event.CompletedAt, event.CompletedAtCamel), DurationMS: firstHistoryInt64(event.DurationMS, event.DurationMSCamel),
		})
	case "turn_aborted":
		if turnID == "" {
			return changes, nil
		}
		changes.Turns = append(changes.Turns, threadHistoryTurnChange{
			TurnID: turnID, RootTurnID: rootTurnID, Status: "interrupted", Error: cloneRawJSON(event.Error), StartedAt: firstHistoryInt64(event.StartedAt, event.StartedAtCamel), CompletedAt: firstHistoryInt64(event.CompletedAt, event.CompletedAtCamel), DurationMS: firstHistoryInt64(event.DurationMS, event.DurationMSCamel),
		})
	case "item_completed":
		if turnID == "" || !rawJSONPresent(event.Item) {
			return changes, errors.New("item_completed event is missing turn_id or item")
		}
		itemJSON, itemID, itemType, err := canonicalThreadItem(event.Item)
		if err != nil {
			return changes, err
		}
		startedAtMS := firstHistoryInt64(event.StartedAtMS, event.StartedAtMSCamel)
		if startedAtMS == nil {
			createdAt, err := time.Parse(time.RFC3339Nano, line.Timestamp)
			if err != nil {
				return changes, err
			}
			fallback := createdAt.UnixMilli()
			startedAtMS = &fallback
		}
		completedAtMS := firstHistoryInt64(event.CompletedAtMS, event.CompletedAtMSCamel)
		if completedAtMS != nil && *completedAtMS == 0 {
			completedAtMS = nil
		}
		changes.Items = append(changes.Items, threadHistoryItemChange{TurnID: turnID, ItemID: itemID, ItemType: itemType, ItemJSON: itemJSON, StartedAtMS: startedAtMS, CompletedAtMS: completedAtMS})
	}
	return changes, nil
}

// projectThreadHistoryRealtimeLine validates and canonicalizes one
// `realtime_item` rollout record.
func projectThreadHistoryRealtimeLine(line *rollout.Line) (threadHistoryChanges, error) {
	changes := threadHistoryChanges{}
	payload := line.RealtimeItem
	if len(payload) == 0 {
		payload = line.Payload
	}
	if len(payload) == 0 {
		return changes, errors.New("realtime_item record is missing its payload")
	}
	var item realtime.RealtimeItem
	if err := item.UnmarshalRolloutJSON(payload); err != nil {
		return changes, fmt.Errorf("decode realtime_item record: %w", err)
	}
	normalized, err := item.MarshalRolloutJSON()
	if err != nil {
		return changes, fmt.Errorf("encode realtime_item record %s: %w", item.ID, err)
	}
	createdAt, err := time.Parse(time.RFC3339Nano, line.Timestamp)
	if err != nil {
		return changes, fmt.Errorf("realtime_item record %s has an invalid timestamp: %w", item.ID, err)
	}
	var tagged struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(normalized, &tagged); err != nil {
		return changes, fmt.Errorf("read realtime_item record %s type: %w", item.ID, err)
	}
	changes.Realtime = append(changes.Realtime, threadHistoryRealtimeChange{
		ItemID:      item.ID,
		ItemType:    tagged.Type,
		ItemJSON:    normalized,
		CreatedAtMS: createdAt.UnixMilli(),
	})
	return changes, nil
}

// projectThreadHistoryResponseItemLine projects the realtime receipt a persisted
// model message carries (Rust #62251: RolloutItem::realtime_item also reads
// response items). The message keeps the only copy of the text; the receipt row
// shares the message's rollout ordinal so realtime history keeps rollout order.
func projectThreadHistoryResponseItemLine(line *rollout.Line) (threadHistoryChanges, error) {
	changes := threadHistoryChanges{}
	payload := line.Item
	if len(payload) == 0 {
		payload = line.Payload
	}
	if len(payload) == 0 {
		return changes, nil
	}
	item, ok := realtime.RealtimeItemFromResponseItem(payload, line.ItemMetadata)
	if !ok {
		return changes, nil
	}
	normalized, err := item.MarshalRolloutJSON()
	if err != nil {
		return changes, fmt.Errorf("encode projected realtime receipt %s: %w", item.ID, err)
	}
	createdAt, err := time.Parse(time.RFC3339Nano, line.Timestamp)
	if err != nil {
		return changes, fmt.Errorf("response item receipt %s has an invalid timestamp: %w", item.ID, err)
	}
	var tagged struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(normalized, &tagged); err != nil {
		return changes, fmt.Errorf("read projected realtime receipt %s type: %w", item.ID, err)
	}
	changes.Realtime = append(changes.Realtime, threadHistoryRealtimeChange{
		ItemID:      item.ID,
		ItemType:    tagged.Type,
		ItemJSON:    normalized,
		CreatedAtMS: createdAt.UnixMilli(),
	})
	return changes, nil
}

func applyThreadHistoryChanges(ctx context.Context, conn *sql.Conn, threadID string, step rollout.ProjectionStep, changes threadHistoryChanges) error {
	ordinal, startOffset, endOffset := sqliteInt(step.Ordinal), sqliteInt(step.StartByteOffset), sqliteInt(step.EndByteOffset)
	for _, turn := range changes.Turns {
		var terminalOrdinal, terminalOffset any
		if turn.Status != "inProgress" {
			terminalOrdinal, terminalOffset = ordinal, endOffset
		}
		var errorJSON any
		if rawJSONPresent(turn.Error) {
			errorJSON = string(turn.Error)
		}
		if _, err := conn.ExecContext(ctx, `
INSERT INTO thread_turns (
    thread_id, turn_id, root_turn_id, rollout_ordinal, rollout_byte_offset, rollout_end_ordinal,
    rollout_end_byte_offset, status, error_json, started_at, completed_at, duration_ms
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(thread_id, turn_id) DO UPDATE SET
    root_turn_id = COALESCE(thread_turns.root_turn_id, excluded.root_turn_id),
    rollout_end_ordinal = excluded.rollout_end_ordinal,
    rollout_end_byte_offset = excluded.rollout_end_byte_offset,
    status = excluded.status,
    error_json = excluded.error_json,
    started_at = COALESCE(excluded.started_at, thread_turns.started_at),
    completed_at = excluded.completed_at,
    duration_ms = excluded.duration_ms
WHERE thread_turns.rollout_end_ordinal IS NULL
  AND thread_turns.status = 'inProgress'`, threadID, turn.TurnID, nullableStringPtr(turn.RootTurnID), ordinal, startOffset, terminalOrdinal, terminalOffset, turn.Status, errorJSON, nullableInt64(turn.StartedAt), nullableInt64(turn.CompletedAt), nullableInt64(turn.DurationMS)); err != nil {
			return fmt.Errorf("project thread turn: %w", err)
		}
		if err := refreshThreadSummaryIDs(ctx, conn, threadID, turn.TurnID, ordinal); err != nil {
			return err
		}
	}
	for _, item := range changes.Items {
		if item.StartedAtMS == nil {
			return fmt.Errorf("thread history projection for %s is missing an item creation timestamp", threadID)
		}
		if _, err := conn.ExecContext(ctx, `
INSERT INTO thread_items (
    thread_id, turn_id, item_id, rollout_ordinal, updated_at_ordinal,
    created_at_ms, started_at_ms, completed_at_ms, item_type, item_json
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(thread_id, turn_id, item_id) DO UPDATE SET
    updated_at_ordinal = excluded.updated_at_ordinal,
    started_at_ms = COALESCE(thread_items.started_at_ms, excluded.started_at_ms),
    completed_at_ms = COALESCE(thread_items.completed_at_ms, excluded.completed_at_ms),
    item_type = excluded.item_type,
    item_json = excluded.item_json`, threadID, item.TurnID, item.ItemID, ordinal, ordinal, *item.StartedAtMS, nullableInt64(item.StartedAtMS), nullableInt64(item.CompletedAtMS), item.ItemType, string(item.ItemJSON)); err != nil {
			return fmt.Errorf("project thread item: %w", err)
		}
		// Rust #67995: a delegated or scheduled turn opens with the tool output
		// that delivered its prompt, and only a leading compaction may precede it.
		if isPrompt, isUserMessage := threadHistoryPromptItem(item.ItemType, item.ItemJSON); isPrompt {
			query := `
UPDATE thread_turns SET first_user_item_id = COALESCE(first_user_item_id, ?)
WHERE thread_id = ? AND turn_id = ? AND rollout_end_ordinal IS NULL AND status = 'inProgress'`
			args := []any{item.ItemID, threadID, item.TurnID}
			if !isUserMessage {
				query += `
  AND NOT EXISTS (
    SELECT 1 FROM thread_items
    WHERE thread_id = ? AND turn_id = ? AND rollout_ordinal < ?
      AND NOT (item_type IN ('contextCompaction', 'context_compaction')
               OR (item_type = '' AND json_extract(item_json, '$.type') IN ('contextCompaction', 'context_compaction')))
  )`
				args = append(args, threadID, item.TurnID, ordinal)
			}
			if _, err := conn.ExecContext(ctx, query, args...); err != nil {
				return fmt.Errorf("update first user item: %w", err)
			}
		}
		switch item.ItemType {
		case "agentMessage":
			var value map[string]any
			_ = json.Unmarshal(item.ItemJSON, &value)
			if phase, _ := value["phase"].(string); phase == "final_answer" {
				if _, err := conn.ExecContext(ctx, `
UPDATE thread_turns SET final_agent_item_id = ?
WHERE thread_id = ? AND turn_id = ? AND rollout_end_ordinal IS NULL AND status = 'inProgress'`, item.ItemID, threadID, item.TurnID); err != nil {
					return fmt.Errorf("update final agent item: %w", err)
				}
			}
		}
	}
	for _, item := range changes.Realtime {
		if strings.TrimSpace(item.ItemID) == "" || strings.TrimSpace(item.ItemType) == "" {
			return fmt.Errorf("thread history projection for %s has an incomplete realtime item", threadID)
		}
		if _, err := conn.ExecContext(ctx, `
INSERT INTO thread_realtime_items (
    thread_id, item_id, rollout_ordinal, created_at_ms, item_type, item_json
) VALUES (?, ?, ?, ?, ?, ?)
ON CONFLICT(thread_id, item_id) DO NOTHING`, threadID, item.ItemID, ordinal, item.CreatedAtMS, item.ItemType, string(item.ItemJSON)); err != nil {
			return fmt.Errorf("project thread realtime item: %w", err)
		}
	}
	return nil
}

func refreshThreadSummaryIDs(ctx context.Context, conn *sql.Conn, threadID string, turnID string, ordinal int64) error {
	_, err := conn.ExecContext(ctx, `
UPDATE thread_turns
SET
    first_user_item_id = COALESCE(first_user_item_id, (
        SELECT item_id FROM thread_items
        WHERE thread_id = ? AND turn_id = ?
          AND (item_type = 'userMessage' OR (item_type = '' AND json_extract(item_json, '$.type') = 'userMessage'))
        ORDER BY rollout_ordinal LIMIT 1
    )),
    final_agent_item_id = COALESCE((
        SELECT item_id FROM thread_items
        WHERE thread_id = ? AND turn_id = ?
          AND (item_type = 'agentMessage' OR (item_type = '' AND json_extract(item_json, '$.type') = 'agentMessage'))
          AND json_extract(item_json, '$.phase') = 'final_answer'
        ORDER BY rollout_ordinal DESC LIMIT 1
    ), CASE WHEN status IN ('completed', 'interrupted', 'failed') THEN (
        SELECT item_id FROM thread_items
        WHERE thread_id = ? AND turn_id = ?
          AND (item_type = 'agentMessage' OR (item_type = '' AND json_extract(item_json, '$.type') = 'agentMessage'))
          AND json_extract(item_json, '$.phase') IS NULL
        ORDER BY rollout_ordinal DESC LIMIT 1
    ) END, final_agent_item_id)
WHERE thread_id = ? AND turn_id = ? AND (rollout_end_ordinal = ? OR status = 'inProgress')`, threadID, turnID, threadID, turnID, threadID, turnID, threadID, turnID, ordinal)
	if err != nil {
		return fmt.Errorf("refresh thread summary items: %w", err)
	}
	return nil
}

func canonicalThreadItem(raw json.RawMessage) (json.RawMessage, string, string, error) {
	return rollout.PublicThreadItemJSONFromCore(raw)
}

func normalizeThreadItemType(kind string) string {
	compact := strings.NewReplacer("_", "", "-", "", " ", "").Replace(strings.ToLower(strings.TrimSpace(kind)))
	switch compact {
	case "usermessage":
		return "userMessage"
	case "agentmessage", "assistantmessage":
		return "agentMessage"
	case "commandexecution":
		return "commandExecution"
	case "filechange":
		return "fileChange"
	case "mcptoolcall":
		return "mcpToolCall"
	case "dynamictoolcall":
		return "dynamicToolCall"
	case "collabagenttoolcall":
		return "collabAgentToolCall"
	case "subagentactivity":
		return "subAgentActivity"
	case "hookprompt":
		return "hookPrompt"
	case "plan":
		return "plan"
	case "reasoning":
		return "reasoning"
	default:
		if strings.TrimSpace(kind) != "" {
			return kind
		}
		return ""
	}
}

func normalizeThreadHistoryEventType(kind string) string {
	compact := strings.NewReplacer("_", "", "-", "", " ", "").Replace(strings.ToLower(strings.TrimSpace(kind)))
	switch compact {
	case "taskstarted", "turnstarted":
		return "turn_started"
	case "taskcomplete", "turncomplete":
		return "turn_complete"
	case "turnaborted":
		return "turn_aborted"
	case "itemcompleted":
		return "item_completed"
	default:
		return ""
	}
}

func firstHistoryString(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

func firstHistoryStringPtr(values ...*string) *string {
	for _, value := range values {
		if value == nil {
			continue
		}
		if trimmed := strings.TrimSpace(*value); trimmed != "" {
			copy := trimmed
			return &copy
		}
	}
	return nil
}

func nullableStringPtr(value *string) any {
	if value == nil {
		return nil
	}
	trimmed := strings.TrimSpace(*value)
	if trimmed == "" {
		return nil
	}
	return trimmed
}

func firstHistoryInt64(values ...*int64) *int64 {
	for _, value := range values {
		if value != nil {
			copy := *value
			return &copy
		}
	}
	return nil
}

func nullableInt64(value *int64) any {
	if value == nil {
		return nil
	}
	return *value
}
func sqliteInt(value uint64) int64 { return int64(value) }
func cloneRawJSON(value json.RawMessage) json.RawMessage {
	return append(json.RawMessage(nil), value...)
}
func rawJSONPresent(value json.RawMessage) bool {
	trimmed := bytes.TrimSpace(value)
	return len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null"))
}
