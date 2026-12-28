package appserver

import (
	"errors"
	"io/fs"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"

	"codex_go/config"
	"codex_go/model"
	"codex_go/rollout"
	"codex_go/session"
)

const (
	externalSessionImportedMarker     = rollout.ExternalSessionImportedMarker
	externalSessionImportedMarkerType = rollout.ExternalSessionImportedMarkerType
)

// isExternalAgentImportMarker reports whether the item is the import completion
// placeholder. Rust records it as an AgentMessage event with the fixed text;
// the Go record keeps a dedicated item type until persistence.
func isExternalAgentImportMarker(item *session.Item) bool {
	if item == nil || strings.TrimSpace(item.Text) != externalSessionImportedMarker {
		return false
	}
	itemType := strings.ToLower(strings.TrimSpace(item.Type))
	return itemType == externalSessionImportedMarkerType || itemType == "agent_message"
}

func hasExternalAgentDisplayOnlyMarker(item *session.Item) bool {
	if item == nil {
		return false
	}
	if item.Metadata != nil {
		if display, _ := item.Metadata["displayOnly"].(bool); display {
			return true
		}
	}
	if item.Data != nil {
		if display, _ := item.Data["displayOnly"].(bool); display {
			return true
		}
	}
	return false
}

func (r *RuntimeRouter) importExternalAgentSessions(params *config.ExternalAgentConfigImportParams) []config.ExternalAgentConfigImportTypeResult {
	if params == nil {
		return nil
	}

	selected, _ := config.ValidatePendingSessionImports(params.MigrationItems)
	if len(selected) == 0 {
		return nil
	}
	result := config.ExternalAgentConfigImportTypeResult{ItemType: config.MigrationSessions}
	completedImports := make([]config.ExternalSessionImportCompletion, 0, len(selected))
	for _, migration := range selected {
		success, failure, created := r.importExternalAgentSession(migration, params.Source, params.MigrationSource)
		if failure != nil {
			result.Failures = append(result.Failures, *failure)
			continue
		}
		if success != nil {
			result.Successes = append(result.Successes, *success)
		}
		if success != nil && created {
			completedImports = append(completedImports, config.ExternalSessionImportCompletion{
				SourcePath:       migration.Path,
				ImportedThreadID: externalAgentStringValue(success.Target),
				Title:            migration.Title,
			})
		}
	}
	if len(completedImports) > 0 && r.services.Config != nil {
		if err := config.RecordExternalSessionImports(r.services.Config.CodexHome(), completedImports); err != nil {
			result.Failures = append(result.Failures, config.ExternalAgentConfigImportItemTypeFailure{
				ItemType:     config.MigrationSessions,
				SubErrorType: externalAgentStringPointer("failed_to_update_session_ledger"),
				FailureStage: "session_ledger_update",
				Message:      err.Error(),
			})
		}
	}
	return []config.ExternalAgentConfigImportTypeResult{result}
}

func (r *RuntimeRouter) importExternalAgentSession(migration config.SessionMigration, source *string, migrationSource *string) (*config.ExternalAgentConfigImportItemTypeSuccess, *config.ExternalAgentConfigImportItemTypeFailure, bool) {
	path := strings.TrimSpace(migration.Path)
	fail := func(stage, subtype string, err error) (*config.ExternalAgentConfigImportItemTypeSuccess, *config.ExternalAgentConfigImportItemTypeFailure, bool) {
		message := "external agent session import failed"
		if err != nil {
			message = err.Error()
		}
		return nil, &config.ExternalAgentConfigImportItemTypeFailure{
			ItemType: config.MigrationSessions, FailureStage: stage, Message: message,
			SubErrorType: externalAgentStringPointer(subtype), Source: externalAgentStringPointer(path),
		}, false
	}
	if r == nil || r.services.ThreadRouter == nil || r.services.ThreadRouter.store == nil {
		return fail("session_persist", "session_store_unavailable", errors.New("thread store is unavailable"))
	}
	now := time.Now().UTC()
	if r.services.ThreadRouter.now != nil {
		now = r.services.ThreadRouter.now().UTC()
	}
	var record *session.Record
	var err error
	if migrationSource != nil && strings.EqualFold(strings.TrimSpace(*migrationSource), "cursor") {
		record, err = rollout.ExternalCursorSessionRecord(path, now)
	} else {
		record, err = rollout.ExternalAgentSessionRecord(path, now)
	}
	if err != nil {
		// Rust 50ef7395fa: append a stable std::io::ErrorKind-style category to
		// session import failure subtypes so I/O failures are distinguishable
		// from format errors.
		return fail("session_parse", sessionImportIOCategorySubtype("session_parse_failed", err), err)
	}
	canonicalPath, sourceHash, err := config.ExternalSessionContentSHA256(path)
	if err != nil {
		return fail("session_prepare", "session_source_state_failed", err)
	}
	codexHome := ""
	if r.services.Config != nil {
		codexHome = r.services.Config.CodexHome()
	}
	mapping, err := config.FindExternalSessionImport(codexHome, canonicalPath)
	if err != nil {
		return fail("session_prepare", "session_ledger_read_failed", err)
	}
	prepareExternalAgentImportedItems(record)
	if mapping.Ambiguous || (mapping.Found && mapping.SourceContentSHA256 == sourceHash) {
		return nil, nil, false
	}
	if mapping.Found {
		if r.appendExistingExternalAgentSession(canonicalPath, sourceHash, mapping, record) {
			target := mapping.ImportedThreadID
			return &config.ExternalAgentConfigImportItemTypeSuccess{
				ItemType: config.MigrationSessions, Source: externalAgentStringPointer(path), Target: &target,
				Title: migration.Title,
			}, nil, false
		}
		return nil, nil, false
	}
	record.ID = newThreadID()
	record.SessionID = string(record.ID)
	record.Title = strings.TrimSpace(externalAgentStringValue(migration.Title))
	if strings.TrimSpace(migration.CWD) != "" {
		record.Metadata.CWD = strings.TrimSpace(migration.CWD)
	}
	if source != nil && strings.TrimSpace(*source) != "" {
		record.Metadata.Source = strings.TrimSpace(*source)
	}
	if strings.TrimSpace(record.Metadata.Source) == "" {
		record.Metadata.Source = "external_agent_import"
	}
	if strings.TrimSpace(record.Metadata.ModelProvider) == "" {
		record.Metadata.ModelProvider = "openai"
	}
	r.applyExternalAgentImportDestination(record)
	appendExternalAgentImportMarker(record)
	if err := r.services.ThreadRouter.store.Create(record); err != nil {
		return fail("session_persist", "session_persist_failed", err)
	}
	if err := r.services.ThreadRouter.createThreadRollout(record, record.CreatedAt); err != nil {
		_ = r.services.ThreadRouter.store.Delete(record.ID)
		return fail("session_persist", "session_rollout_failed", err)
	}
	if err := r.refreshExternalAgentImportTokenCount(record.ID, now); err != nil {
		r.services.ThreadRouter.deleteThreadRollouts(record.ID)
		_ = r.services.ThreadRouter.store.Delete(record.ID)
		return fail("session_persist", "session_rollout_failed", err)
	}
	refreshExternalAgentImportWindow(record)
	if err := r.services.ThreadRouter.store.Save(record); err != nil {
		return fail("session_persist", "session_persist_failed", err)
	}
	target := string(record.ID)
	return &config.ExternalAgentConfigImportItemTypeSuccess{
		ItemType: config.MigrationSessions, Source: externalAgentStringPointer(path), Target: &target,
		Title: externalAgentStringPointer(record.Title),
	}, nil, true
}

// applyExternalAgentImportDestination mirrors Rust #61421: an imported session
// belongs to the destination provider and resolves its model instructions
// through the destination provider's originator catalog. A pinned model skips
// discovery, but the catalog is loaded offline-or-online only when nothing has
// been refreshed yet.
func (r *RuntimeRouter) applyExternalAgentImportDestination(record *session.Record) {
	if r == nil || record == nil || r.services.Config == nil {
		return
	}
	read, err := r.services.Config.Read(&config.ConfigReadParams{})
	if err != nil || read == nil {
		return
	}
	cfg := config.NewConfigFromRead(read)
	providerID := configuredModelProviderID(cfg)
	if providerID != "" {
		record.Metadata.ModelProvider = providerID
	}
	r.externalImportOriginatorMu.Lock()
	originator := strings.TrimSpace(r.externalImportOriginator)
	r.externalImportOriginatorMu.Unlock()
	if originator != "" {
		record.Metadata.Originator = originator
	}
	manager := r.modelsManagerForConfig(cfg)
	if manager == nil {
		return
	}
	manager = model.ModelsManagerForOriginator(manager, originator)
	manager.RawModelCatalog(model.RefreshOnlineIfUncached)
	modelID := firstNonEmpty(strings.TrimSpace(record.Metadata.Model), strings.TrimSpace(stringConfigValue(cfg, "model")))
	if modelID == "" {
		modelID = manager.GetDefaultModel("", false, model.RefreshInMemory)
	}
	info := manager.GetModelInfo(modelID, modelConfigForAppTurn(cfg))
	if slug := strings.TrimSpace(info.Slug); slug != "" {
		modelID = slug
	}
	record.Metadata.Model = modelID
	if strings.TrimSpace(record.Metadata.BaseInstructions) != "" {
		return
	}
	if text := strings.TrimSpace(info.ModelInstructions(appPersonalityForTurn(cfg, nil))); text != "" {
		record.Metadata.BaseInstructions = text
		record.Metadata.BaseInstructionsProvenance = &session.BaseInstructionsProvenance{Type: "model", Model: modelID}
	}
}

func (r *RuntimeRouter) appendExistingExternalAgentSession(sourcePath string, sourceHash string, mapping config.ExternalSessionImportMapping, source *session.Record) bool {
	if r == nil || source == nil || !mapping.Found || mapping.Ambiguous || strings.TrimSpace(mapping.ImportedThreadID) == "" {
		return false
	}
	r.externalSessionSyncMu.Lock()
	defer r.externalSessionSyncMu.Unlock()

	threadID := session.ThreadID(mapping.ImportedThreadID)
	if r.externalAgentTargetLoaded(threadID) {
		return false
	}
	target, err := r.services.ThreadRouter.store.Read(threadID, true, true)
	if err != nil || target == nil || target.ID != threadID || target.Archived ||
		strings.TrimSpace(target.Metadata.CWD) == "" || strings.TrimSpace(target.Metadata.ModelProvider) == "" {
		return false
	}
	if r.externalAgentTargetLoaded(threadID) {
		return false
	}
	if _, err := r.services.ThreadRouter.findThreadRolloutPath(threadID, false); err != nil {
		return false
	}
	suffix, ok := externalAgentAppendPlan(source.Items, target.Items)
	if !ok {
		return false
	}
	original := target
	path, err := r.services.ThreadRouter.findThreadRolloutPath(threadID, false)
	if err != nil || strings.TrimSpace(path) == "" {
		return false
	}
	rolloutBefore, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	if _, err := r.services.ThreadRouter.store.AppendItems(threadID, suffix); err != nil {
		return false
	}
	now := time.Now().UTC()
	if r.services.ThreadRouter.now != nil {
		now = r.services.ThreadRouter.now().UTC()
	}
	rollback := func() {
		_ = r.services.ThreadRouter.store.Save(original)
		_ = os.WriteFile(path, rolloutBefore, 0o600)
	}
	if err := r.services.ThreadRouter.appendThreadRollout(threadID, suffix, now); err != nil {
		rollback()
		return false
	}
	if err := r.refreshExternalAgentImportTokenCount(threadID, now); err != nil {
		rollback()
		return false
	}
	fresh, err := r.services.ThreadRouter.store.Read(threadID, true, true)
	if err != nil || fresh == nil {
		rollback()
		return false
	}
	refreshExternalAgentImportWindow(fresh)
	if err := r.services.ThreadRouter.store.Save(fresh); err != nil {
		rollback()
		return false
	}
	verified, err := r.services.ThreadRouter.store.Read(threadID, true, true)
	if err != nil || verified == nil || verified.Archived || !externalAgentTranscriptsMatch(source.Items, verified.Items) {
		rollback()
		return false
	}
	checkpointed, err := config.CheckpointExternalSessionImport(
		r.services.Config.CodexHome(), sourcePath, mapping.ImportedThreadID,
		mapping.SourceContentSHA256, sourceHash,
	)
	return err == nil && checkpointed
}

func (r *RuntimeRouter) externalAgentTargetLoaded(threadID session.ThreadID) bool {
	if r == nil || strings.TrimSpace(string(threadID)) == "" {
		return false
	}
	if r.threads != nil && r.threads.LiveThread(threadID) != nil {
		return true
	}
	for _, loaded := range r.requireThreadStatus().LoadedThreadIDs() {
		if loaded == string(threadID) {
			return true
		}
	}
	return false
}

type externalAgentModelItem struct {
	item       session.Item
	index      int
	role       string
	text       string
	checkpoint bool
	window     uint64
}

func externalAgentAppendPlan(source []session.Item, target []session.Item) ([]session.Item, bool) {
	sourceItems, sourceOK := externalAgentSourceModelItems(source)
	targetItems, targetOK := externalAgentTargetModelItems(target)
	if !sourceOK || !targetOK || len(targetItems) >= len(sourceItems) {
		return nil, false
	}
	if !externalAgentMatchingPrefix(sourceItems, targetItems) {
		return nil, false
	}
	start := sourceItems[len(targetItems)].index
	if start < 0 || start >= len(source) {
		return nil, false
	}
	suffix := make([]session.Item, 0, len(source)-start)
	for _, item := range source[start:] {
		if isExternalAgentImportMarker(&item) {
			continue
		}
		suffix = append(suffix, item)
	}
	return suffix, len(suffix) > 0
}

func externalAgentTranscriptsMatch(source []session.Item, target []session.Item) bool {
	sourceItems, sourceOK := externalAgentSourceModelItems(source)
	targetItems, targetOK := externalAgentTargetModelItems(target)
	return sourceOK && targetOK && len(sourceItems) == len(targetItems) && externalAgentMatchingPrefix(sourceItems, targetItems)
}

func externalAgentMatchingPrefix(sourceItems []externalAgentModelItem, targetItems []externalAgentModelItem) bool {
	if len(targetItems) > len(sourceItems) {
		return false
	}
	for i := range targetItems {
		source := sourceItems[i]
		target := targetItems[i]
		if target.role != source.role || target.text != source.text {
			return false
		}
		if target.checkpoint {
			if !source.checkpoint || target.window != source.window {
				return false
			}
			// A checkpoint attached to a mismatched response item is refused; a
			// matching checkpoint has already passed the role/text identity check.
			continue
		}
		if !source.checkpoint && hasExternalImportCompactionMarker(target.item) {
			return false
		}
		// An older importer wrote the same summary as a plain message without a
		// checkpoint. Rust accepts that only at a source position that has a
		// verified checkpoint; `target.checkpoint` was already true above.
		if source.checkpoint && !target.checkpoint {
			continue
		}
	}
	return true
}

func externalAgentSourceModelItems(items []session.Item) ([]externalAgentModelItem, bool) {
	out := make([]externalAgentModelItem, 0, len(items))
	pendingDisplay := -1
	for index := range items {
		item := items[index]
		if isExternalAgentImportMarker(&item) {
			continue
		}
		if isExternalAgentDisplaySummary(&item) {
			pendingDisplay = index
			continue
		}
		if hasExternalAgentDisplayOnlyMarker(&item) {
			continue
		}
		role := strings.ToLower(strings.TrimSpace(item.Role))
		if role == "" {
			switch strings.TrimSpace(item.Type) {
			case "message", "user_message":
				role = "user"
			case "agent_message", "assistant_message":
				role = "assistant"
			}
		}
		if (role != "user" && role != "assistant") || strings.TrimSpace(item.Text) == "" {
			return nil, false
		}
		checkpoint := session.ImportedCompactionMarker(&item)
		entry := externalAgentModelItem{item: item, index: index, role: role, text: item.Text}
		if checkpoint {
			entry.checkpoint = true
			entry.window = externalAgentImportWindowNumber(&item)
			if pendingDisplay >= 0 {
				entry.index = pendingDisplay
			}
		}
		pendingDisplay = -1
		out = append(out, entry)
	}
	return out, true
}

func externalAgentTargetModelItems(items []session.Item) ([]externalAgentModelItem, bool) {
	out := make([]externalAgentModelItem, 0, len(items))
	for index := range items {
		item := items[index]
		if isExternalAgentImportMarker(&item) {
			continue
		}
		if isExternalAgentDisplaySummary(&item) {
			continue
		}
		if hasExternalAgentDisplayOnlyMarker(&item) {
			continue
		}
		role := strings.ToLower(strings.TrimSpace(item.Role))
		if role == "" {
			switch strings.TrimSpace(item.Type) {
			case "message", "user_message":
				role = "user"
			case "agent_message", "assistant_message":
				role = "assistant"
			}
		}
		if (role != "user" && role != "assistant") || strings.TrimSpace(item.Text) == "" {
			return nil, false
		}
		checkpoint := session.ImportedCompactionMarker(&item)
		entry := externalAgentModelItem{item: item, index: index, role: role, text: item.Text}
		if checkpoint {
			entry.checkpoint = true
			entry.window = externalAgentImportWindowNumber(&item)
		}
		out = append(out, entry)
	}
	return out, true
}

func isExternalAgentDisplaySummary(item *session.Item) bool {
	if item == nil {
		return false
	}
	display := false
	if item.Metadata != nil {
		display, _ = item.Metadata["displayOnly"].(bool)
	}
	return display && strings.EqualFold(strings.TrimSpace(item.Role), "user") && strings.TrimSpace(item.Text) != ""
}

func externalAgentImportWindowNumber(item *session.Item) uint64 {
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
		}
	}
	return 0
}

func hasExternalImportCompactionMarker(item session.Item) bool {
	if item.Metadata != nil {
		if flag, ok := item.Metadata["externalImportCompaction"].(bool); ok && flag {
			return true
		}
	}
	if item.Data != nil {
		if flag, ok := item.Data["externalImportCompaction"].(bool); ok && flag {
			return true
		}
	}
	return false
}

func (r *RuntimeRouter) refreshExternalAgentImportTokenCount(threadID session.ThreadID, now time.Time) error {
	path, err := r.services.ThreadRouter.findThreadRolloutPath(threadID, false)
	if err != nil || strings.TrimSpace(path) == "" {
		return err
	}
	lines, _, err := rollout.Load(path)
	if err != nil {
		return err
	}
	info := rollout.ExternalAgentImportTokenCount(lines)
	recorder, err := rollout.Resume(path)
	if err != nil {
		return err
	}
	r.services.ThreadRouter.configureThreadHistoryRecorder(recorder, threadID)
	defer recorder.Close()
	return recorder.AppendTokenCount(info, nil, now)
}

func refreshExternalAgentImportWindow(record *session.Record) {
	if record == nil {
		return
	}
	window := uint64(0)
	for i := range record.Items {
		if !session.ImportedCompactionMarker(&record.Items[i]) {
			continue
		}
		if value := externalAgentImportWindowNumber(&record.Items[i]); value > window {
			window = value
		}
	}
	if window == 0 {
		return
	}
	if record.Metadata.Extra == nil {
		record.Metadata.Extra = map[string]any{}
	}
	record.Metadata.Extra["auto_compact_window_number"] = window
}

func prepareExternalAgentImportedItems(record *session.Record) {
	if record == nil {
		return
	}
	turn := 0
	for index := range record.Items {
		item := &record.Items[index]
		hidden := false
		if item.Metadata != nil {
			hidden, _ = item.Metadata["hiddenFromThread"].(bool)
		}
		// The model half of an imported summary shares its visible turn.
		if !hidden && (strings.EqualFold(strings.TrimSpace(item.Role), "user") || turn == 0) {
			turn++
		}
		if turn == 0 {
			turn = 1
		}
		turnID := "external-import-turn-" + strconv.Itoa(turn)
		if item.Metadata == nil {
			item.Metadata = map[string]any{}
		}
		item.Metadata["turn_id"] = turnID
		item.Metadata["turnId"] = turnID
	}
}

func appendExternalAgentImportMarker(record *session.Record) {
	if record == nil || len(record.Items) == 0 {
		return
	}
	last := record.Items[len(record.Items)-1]
	metadata := map[string]any{}
	for key, value := range last.Metadata {
		if key == "turn_id" || key == "turnId" {
			metadata[key] = value
		}
	}
	metadata["kind"] = "external_session_import_marker"
	metadata["displayOnly"] = true
	record.Items = append(record.Items, session.Item{
		ID:        "external-import-marker",
		Type:      externalSessionImportedMarkerType,
		Role:      "assistant",
		Text:      externalSessionImportedMarker,
		CreatedAt: last.CreatedAt,
		Metadata:  metadata,
	})
}

func externalAgentStringPointer(value string) *string {
	value = strings.TrimSpace(value)
	if value == "" {
		return nil
	}
	return &value
}

func externalAgentStringValue(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

// sessionImportIOCategorySubtype mirrors Rust 50ef7395fa: when the error is an
// I/O error it appends a stable category derived from the underlying error kind
// (not_found, permission_denied, invalid_data, ...), otherwise it keeps the
// base subtype unchanged.
func sessionImportIOCategorySubtype(base string, err error) string {
	kind := sessionImportIOErrorKind(err)
	if kind == "" {
		return base
	}
	return base + "_" + kind
}

func sessionImportIOErrorKind(err error) string {
	if err == nil {
		return ""
	}
	var pathErr *fs.PathError
	var linkErr *os.LinkError
	var syscallErr *os.SyscallError
	var underlying error
	switch {
	case errors.As(err, &pathErr):
		underlying = pathErr.Err
	case errors.As(err, &linkErr):
		underlying = linkErr.Err
	case errors.As(err, &syscallErr):
		underlying = syscallErr.Err
	default:
		return ""
	}
	if errors.Is(underlying, fs.ErrNotExist) {
		return "not_found"
	}
	if errors.Is(underlying, fs.ErrPermission) {
		return "permission_denied"
	}
	if errors.Is(underlying, fs.ErrExist) {
		return "already_exists"
	}
	if errors.Is(underlying, fs.ErrInvalid) {
		return "invalid_input"
	}
	if errors.Is(underlying, syscall.EISDIR) {
		return "is_a_directory"
	}
	if errors.Is(underlying, syscall.ENOTDIR) {
		return "not_a_directory"
	}
	if errors.Is(underlying, syscall.ETIMEDOUT) {
		return "timed_out"
	}
	if errors.Is(underlying, syscall.ENOSPC) {
		return "storage_full"
	}
	if errors.Is(underlying, syscall.EDQUOT) {
		return "quota_exceeded"
	}
	if errors.Is(underlying, syscall.EFBIG) {
		return "file_too_large"
	}
	if errors.Is(underlying, syscall.EROFS) {
		return "read_only_filesystem"
	}
	return "other"
}
