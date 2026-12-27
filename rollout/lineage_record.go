package rollout

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"codex_go/session"
)

// ResolveHistoryPrefix reconstructs the model-visible history frozen by a
// paginated rollout reference. Byte offsets are coordinates in the
// uncompressed JSONL stream, matching Rust's HistoryPosition contract.
func ResolveHistoryPrefix(codexHome string, position HistoryPosition) ([]session.Item, []session.TurnSnapshot, error) {
	return resolveHistoryPrefix(codexHome, position, map[string]struct{}{})
}

// RecordFromPathResolved reads a rollout and recursively materializes its
// reference-backed inherited prefix for model context and Go store operations.
func RecordFromPathResolved(codexHome string, path string, archived bool) (*session.Record, error) {
	record, err := RecordFromPath(path, archived)
	if err != nil || record.HistoryBase == nil {
		return record, err
	}
	// A compaction checkpoint is a complete replacement for the model-visible
	// history. When it survives in the child's own rollout, do not prepend the
	// parent's inherited prefix again: the checkpoint must remain authoritative
	// after a cold resume. Folded compactions (legacy `message` only) still use
	// the inherited prefix because they did not persist a replacement history.
	if hasReplacement, err := recordHasCompactionReplacement(path); err != nil {
		return nil, err
	} else if hasReplacement {
		record.Items = append([]session.Item(nil), record.Items...)
		record.Metadata.RolloutTurns = append([]session.TurnSnapshot(nil), record.Metadata.RolloutTurns...)
		record.HistoryBase = nil
		record.InheritedItems = 0
		record.InheritedTurns = 0
		if record.Metadata.Extra != nil {
			delete(record.Metadata.Extra, "history_base")
			delete(record.Metadata.Extra, "last_inherited_turn_id")
		}
		return record, nil
	}
	visiting := map[string]struct{}{}
	if parsed, ok := ParseRolloutFileName(filepath.Base(path)); ok && strings.TrimSpace(parsed.RolloutID) != "" {
		visiting[strings.TrimSpace(parsed.RolloutID)] = struct{}{}
	} else {
		visiting[string(record.ID)] = struct{}{}
	}
	items, turns, err := resolveHistoryPrefix(codexHome, historyPositionFromSession(record.HistoryBase), visiting)
	if err != nil {
		return nil, fmt.Errorf("resolve history base for thread %s: %w", record.ID, err)
	}
	record.InheritedItems = len(items)
	record.InheritedTurns = len(turns)
	record.Items = append(items, record.Items...)
	record.Metadata.RolloutTurns = append(turns, record.Metadata.RolloutTurns...)
	if preview := previewFromSessionItems(record.Items); preview != "" {
		record.Preview = preview
	}
	if len(record.Items) > 0 {
		last := record.Items[len(record.Items)-1].CreatedAt
		if !last.IsZero() && last.After(record.RecencyAt) {
			record.RecencyAt = last
		}
	}
	return record, nil
}

// recordHasCompactionReplacement reports whether the child rollout has a
// surviving replacement-history checkpoint. A rolled-back checkpoint does not
// replace the inherited prefix; the same reverse segment replay used for cold
// resumes decides survival.
func recordHasCompactionReplacement(path string) (bool, error) {
	lines, _, err := Load(path)
	if err != nil {
		return false, err
	}
	fallback := time.Time{}
	for i := range lines {
		if lines[i].Meta != nil {
			fallback = parseMetaTimestamp(lines[i].Meta.Timestamp)
			break
		}
	}
	return reconstructRolloutHistory(lines, fallback).Checkpoint != nil, nil
}

func resolveHistoryPrefix(codexHome string, position HistoryPosition, visiting map[string]struct{}) ([]session.Item, []session.TurnSnapshot, error) {
	rolloutID := strings.TrimSpace(position.ThreadID)
	if rolloutID == "" {
		return nil, nil, errors.New("history position thread id is required")
	}
	if _, exists := visiting[rolloutID]; exists {
		return nil, nil, fmt.Errorf("cyclic history reference at rollout %s", rolloutID)
	}
	visiting[rolloutID] = struct{}{}
	defer delete(visiting, rolloutID)

	paths := make([]string, 0, 2)
	seen := map[string]struct{}{}
	add := func(path string) {
		if strings.TrimSpace(path) == "" || !managedRolloutLocation(codexHome, path) {
			return
		}
		if existing, ok := ExistingRolloutPath(path); ok {
			path = existing
		}
		key := filepath.Clean(path)
		if _, ok := seen[key]; ok {
			return
		}
		seen[key] = struct{}{}
		paths = append(paths, path)
	}
	if path, ok, err := FindRolloutPathByRolloutID(codexHome, rolloutID); err == nil && ok {
		add(path)
	}
	if copies, err := FindThreadRolloutCopies(codexHome, rolloutID); err == nil {
		for _, path := range copies {
			if parsed, parsedOK := ParseRolloutFileName(filepath.Base(path)); parsedOK && parsed.RolloutID == rolloutID {
				add(path)
			}
		}
	}
	if len(paths) == 0 {
		return nil, nil, fmt.Errorf("rollout thread not found: %s", rolloutID)
	}
	// Rust #58959/#58960: retry every managed copy of the rollout in recovery
	// order, keeping the preferred copy's error when none can be read.
	var firstErr error
	for _, path := range paths {
		items, turns, err := readHistoryPrefixFromRollout(codexHome, path, rolloutID, position, visiting)
		if err == nil {
			return items, turns, nil
		}
		if firstErr == nil {
			firstErr = err
		}
	}
	if firstErr == nil {
		firstErr = fmt.Errorf("rollout thread not found: %s", rolloutID)
	}
	return nil, nil, firstErr
}

// readHistoryPrefixFromRollout reads one ancestor copy after validating that
// it belongs to the requested logical thread and lives in managed storage.
func readHistoryPrefixFromRollout(codexHome string, path string, rolloutID string, position HistoryPosition, visiting map[string]struct{}) ([]session.Item, []session.TurnSnapshot, error) {
	meta, err := FirstSessionMeta(path)
	if err != nil {
		return nil, nil, err
	}
	parsed, parsedOK := ParseRolloutFileName(filepath.Base(path))
	if parsedOK {
		// The filename owns both identifiers: ThreadID stays stable across a
		// same-thread revert, while RolloutID names the immutable physical file.
		if parsed.RolloutID != rolloutID {
			return nil, nil, fmt.Errorf("rollout %s is not immutable rollout %s", path, rolloutID)
		}
		if strings.TrimSpace(meta.ID) != strings.TrimSpace(parsed.ThreadID) {
			return nil, nil, fmt.Errorf("rollout %s belongs to thread %s, not %s", path, meta.ID, parsed.ThreadID)
		}
	} else if strings.TrimSpace(meta.ID) != rolloutID {
		return nil, nil, fmt.Errorf("rollout %s belongs to thread %s, not %s", path, meta.ID, rolloutID)
	}
	var items []session.Item
	var turns []session.TurnSnapshot
	if meta.HistoryBase != nil {
		items, turns, err = resolveHistoryPrefix(codexHome, *meta.HistoryBase, visiting)
		if err != nil {
			return nil, nil, err
		}
	}
	lines, err := readProjectionPrefixLines(path, position.EndByteOffset, position.EndOrdinalExclusive)
	if err != nil {
		return nil, nil, fmt.Errorf("read history prefix for thread %s: %w", rolloutID, err)
	}
	fallback := parseMetaTimestamp(meta.Timestamp)
	if fallback.IsZero() {
		fallback = time.Unix(0, 0).UTC()
	}
	localItems, localTurns := sessionItemsFromRolloutLines(lines, fallback)
	items = append(items, localItems...)
	turns = append(turns, localTurns...)
	return items, turns, nil
}

// managedRolloutLocation reports whether path resolves inside the Codex home's
// session trees, mirroring Rust's managed_rollout_path validation.
func managedRolloutLocation(codexHome string, path string) bool {
	home, err := filepath.Abs(strings.TrimSpace(codexHome))
	if err != nil || strings.TrimSpace(codexHome) == "" {
		return false
	}
	target, err := filepath.Abs(path)
	if err != nil {
		return false
	}
	for _, subdir := range []string{SessionsSubdir, ArchivedSessionsSubdir} {
		root := filepath.Join(home, subdir)
		relative, err := filepath.Rel(root, target)
		if err != nil {
			continue
		}
		if relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator)) && !filepath.IsAbs(relative) {
			return true
		}
	}
	return false
}

func readProjectionPrefixLines(path string, endByteOffset uint64, endOrdinalExclusive uint64) ([]Line, error) {
	if endByteOffset == 0 && endOrdinalExclusive == 0 {
		return nil, nil
	}
	data, fileEnd, err := readProjectionSuffix(path, 0, nil)
	if err != nil {
		return nil, err
	}
	if endByteOffset > fileEnd || endByteOffset > uint64(len(data)) {
		return nil, errors.New("history byte boundary exceeds durable rollout")
	}
	prefix := data[:int(endByteOffset)]
	if len(prefix) == 0 || prefix[len(prefix)-1] != '\n' {
		return nil, errors.New("history byte boundary is not a complete JSONL record")
	}
	steps, nextOffset, err := readProjectionStepsData(prefix, 0, 0, nil, nil)
	if err != nil {
		return nil, err
	}
	if nextOffset != endByteOffset {
		return nil, errors.New("history byte boundary contains an unrecognized rollout record")
	}
	nextOrdinal := uint64(0)
	lines := make([]Line, 0, len(steps))
	for _, step := range steps {
		switch step.Kind {
		case ProjectionSkippedOrdinalRange:
			nextOrdinal = step.EndOrdinalExclusive
		case ProjectionLine:
			if step.Line == nil || step.Ordinal == ^uint64(0) {
				return nil, errors.New("invalid rollout projection line")
			}
			lines = append(lines, *step.Line)
			nextOrdinal = step.Ordinal + 1
		}
	}
	if nextOrdinal != endOrdinalExclusive {
		return nil, fmt.Errorf("history ordinal boundary mismatch: got %d, want %d", nextOrdinal, endOrdinalExclusive)
	}
	return lines, nil
}

func findThreadPathIncludingArchived(codexHome string, threadID string) (string, error) {
	active, activeErr := FindThreadPath(codexHome, threadID, false)
	if activeErr == nil {
		return active, nil
	}
	archived, archivedErr := FindThreadPath(codexHome, threadID, true)
	if archivedErr == nil {
		return archived, nil
	}
	return "", fmt.Errorf("rollout thread not found: %s", threadID)
}

func historyPositionFromSession(position *session.HistoryPosition) HistoryPosition {
	if position == nil {
		return HistoryPosition{}
	}
	return HistoryPosition{
		ThreadID:            string(position.ThreadID),
		EndOrdinalExclusive: position.EndOrdinalExclusive,
		EndByteOffset:       position.EndByteOffset,
	}
}
