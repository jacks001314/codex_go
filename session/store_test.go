package session

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestSearchMessageOccurrencesFiltersAssistantCommentary(t *testing.T) {
	store := NewStore(t.TempDir())
	now := time.Now().UTC()
	record := &Record{ID: "thread-search", CreatedAt: now, UpdatedAt: now, Items: []Item{
		{ID: "user", Type: "user_message", Role: "user", Text: "Needle user", Data: map[string]any{"turn_id": "turn-1"}},
		{ID: "commentary", Type: "assistant_message", Role: "assistant", Text: "Needle hidden", Data: map[string]any{"turn_id": "turn-1", "phase": "commentary"}},
		{ID: "final", Type: "assistant_message", Role: "assistant", Text: "Needle final", Data: map[string]any{"turn_id": "turn-1", "phase": "final_answer"}},
	}}
	if err := store.Save(record); err != nil {
		t.Fatal(err)
	}
	got, err := store.SearchMessageOccurrences(record.ID, "needle")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].ItemID != "user" || got[1].ItemID != "final" {
		t.Fatalf("occurrences = %#v", got)
	}
}

func TestStoreSectionMovePersistsOrdersAndFiltersBeforePagination(t *testing.T) {
	store := NewStore(t.TempDir())
	now := fixedTime()
	for i, id := range []ThreadID{"thread-1", "thread-2", "thread-3"} {
		at := now.Add(time.Duration(i) * time.Minute)
		if err := store.Save(&Record{ID: id, CreatedAt: at, UpdatedAt: at, RecencyAt: at}); err != nil {
			t.Fatalf("Save(%s) error = %v", id, err)
		}
	}
	pinnedID := PinnedThreadSectionID
	if _, err := store.MoveThreadToSection("thread-2", &pinnedID, nil); err != nil {
		t.Fatalf("section thread error = %v", err)
	}
	page, err := store.List(ListOptions{PageSize: 1, SectionSet: true, SectionID: &pinnedID})
	if err != nil {
		t.Fatalf("List(section) error = %v", err)
	}
	if got := ids(page.Records); !reflect.DeepEqual(got, []ThreadID{"thread-2"}) || page.NextCursor != "" {
		t.Fatalf("List(section) = %v cursor %q, want [thread-2] and no cursor", got, page.NextCursor)
	}
	loaded, err := store.Load("thread-2")
	if err != nil || loaded.Section == nil || loaded.Section.ID != pinnedID {
		t.Fatalf("Load(thread-2) = %#v, %v; want persisted section", loaded, err)
	}
	if _, err := store.MoveThreadToSection("thread-2", nil, nil); err != nil {
		t.Fatalf("clear section error = %v", err)
	}
	loaded, err = store.Load("thread-2")
	if err != nil || loaded.Section != nil {
		t.Fatalf("Load(thread-2) after clear = %#v, %v", loaded, err)
	}
	sections, next, err := store.ListSections("", 1)
	if err != nil || len(sections) != 1 || sections[0].ID != pinnedID || next != "" {
		t.Fatalf("ListSections() = %#v, %q, %v", sections, next, err)
	}
}

func TestStoreSectionMoveManualOrderAndRankCursor(t *testing.T) {
	store := NewStore(t.TempDir())
	now := fixedTime()
	for i, id := range []ThreadID{"thread-1", "thread-2", "thread-3"} {
		at := now.Add(time.Duration(i) * time.Minute)
		if err := store.Save(&Record{ID: id, CreatedAt: at, UpdatedAt: at, RecencyAt: at}); err != nil {
			t.Fatal(err)
		}
	}
	sectionID := PinnedThreadSectionID
	for _, id := range []ThreadID{"thread-1", "thread-2", "thread-3"} {
		if _, err := store.MoveThreadToSection(id, &sectionID, nil); err != nil {
			t.Fatalf("MoveThreadToSection(%s) error = %v", id, err)
		}
	}
	third, err := store.Load("thread-3")
	if err != nil || third.SectionEnteredAt == nil {
		t.Fatalf("Load(thread-3) = %#v, %v", third, err)
	}
	enteredAt := *third.SectionEnteredAt
	before := ThreadID("thread-2")
	moved, err := store.MoveThreadToSection("thread-3", &sectionID, &before)
	if err != nil {
		t.Fatal(err)
	}
	if moved.SectionPosition == nil || *moved.SectionPosition != 1_500_000 || moved.SectionEnteredAt == nil || !moved.SectionEnteredAt.Equal(enteredAt) {
		t.Fatalf("reordered thread = %#v", moved)
	}
	page, err := store.List(ListOptions{PageSize: 2, SectionSet: true, SectionID: &sectionID, SortKey: SortSectionPosition, SortDirection: SortAsc})
	if err != nil {
		t.Fatal(err)
	}
	if got := ids(page.Records); !reflect.DeepEqual(got, []ThreadID{"thread-1", "thread-3"}) || page.NextCursor != "1500000|thread-3" {
		t.Fatalf("first page = %v cursor %q", got, page.NextCursor)
	}
	next, err := store.List(ListOptions{Cursor: page.NextCursor, PageSize: 2, SectionSet: true, SectionID: &sectionID, SortKey: SortSectionPosition, SortDirection: SortAsc})
	if err != nil || !reflect.DeepEqual(ids(next.Records), []ThreadID{"thread-2"}) {
		t.Fatalf("next page = %#v, %v", next, err)
	}
}

func TestStoreSaveLoadRoundTrip(t *testing.T) {
	store := NewStore(t.TempDir())
	now := fixedTime()
	record := &Record{
		ID:        "thread-1",
		SessionID: "session-1",
		Title:     "Build session store",
		CreatedAt: now,
		UpdatedAt: now,
		RecencyAt: now,
		Metadata: Metadata{
			CWD:           "/repo",
			Model:         "gpt-5",
			ModelProvider: "openai",
			Source:        "cli",
		},
		Items: []Item{
			{ID: "item-1", Type: "user_message", Role: "user", Text: "hello", CreatedAt: now},
		},
	}

	if err := store.Save(record); err != nil {
		t.Fatalf("Save() error = %v", err)
	}
	got, err := store.Load("thread-1")
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if !reflect.DeepEqual(got, record) {
		t.Fatalf("Load() = %#v, want %#v", got, record)
	}
}

func TestStoreConcurrentAppendItemsPreservesEveryUpdate(t *testing.T) {
	store := NewStore(t.TempDir())
	if err := store.Save(&Record{ID: "thread-concurrent-append"}); err != nil {
		t.Fatalf("Save() error = %v", err)
	}

	const writers = 8
	const itemsPerWriter = 40
	var wait sync.WaitGroup
	for writer := range writers {
		wait.Add(1)
		go func() {
			defer wait.Done()
			for item := range itemsPerWriter {
				id := fmt.Sprintf("writer-%d-item-%d", writer, item)
				if _, err := store.AppendItem("thread-concurrent-append", Item{ID: id, Text: id}); err != nil {
					t.Errorf("AppendItem(%s) error = %v", id, err)
					return
				}
			}
		}()
	}
	wait.Wait()

	record, err := store.Read("thread-concurrent-append", true, true)
	if err != nil {
		t.Fatalf("Read() error = %v", err)
	}
	if got, want := len(record.Items), writers*itemsPerWriter; got != want {
		t.Fatalf("item count = %d, want %d", got, want)
	}
}

func TestStoreConcurrentInstancesPublishOnlyCompleteJSONSnapshots(t *testing.T) {
	directory := t.TempDir()
	store := NewStore(directory)
	reader := NewStore(directory)
	record := &Record{ID: "thread-atomic-save", Metadata: Metadata{Extra: map[string]any{}}}
	if err := store.Save(record); err != nil {
		t.Fatalf("initial Save() error = %v", err)
	}
	var writing atomic.Bool
	writing.Store(true)
	readErrors := make(chan error, 1)
	go func() {
		for writing.Load() {
			snapshot, readErr := reader.Load(record.ID)
			if readErr != nil {
				readErrors <- readErr
				return
			}
			if snapshot.ID != record.ID {
				readErrors <- fmt.Errorf("snapshot id = %q, want %q", snapshot.ID, record.ID)
				return
			}
		}
		readErrors <- nil
	}()
	for revision := range 250 {
		record.Title = strings.Repeat(fmt.Sprintf("revision-%d-", revision), 128)
		record.Metadata.Extra["revision"] = revision
		if err := store.Save(record); err != nil {
			writing.Store(false)
			t.Fatalf("Save(revision %d) error = %v", revision, err)
		}
	}
	writing.Store(false)
	if err := <-readErrors; err != nil {
		t.Fatalf("concurrent file snapshot was incomplete: %v", err)
	}
}

func TestStoreCreateRejectsExistingThread(t *testing.T) {
	store := NewStore(t.TempDir())
	record := &Record{ID: "thread-1", Title: "one"}
	if err := store.Create(record); err != nil {
		t.Fatalf("Create() error = %v", err)
	}
	if err := store.Create(record); !errors.Is(err, ErrConflict) {
		t.Fatalf("Create() error = %v, want ErrConflict", err)
	}
}

func TestStoreReadHonorsArchiveFlag(t *testing.T) {
	store := NewStore(t.TempDir())
	if err := store.Save(&Record{ID: "thread-1", Archived: true}); err != nil {
		t.Fatalf("Save() error = %v", err)
	}
	if _, err := store.Read("thread-1", false, true); !errors.Is(err, ErrThreadArchived) {
		t.Fatalf("Read() error = %v, want ErrThreadArchived", err)
	}
	got, err := store.Read("thread-1", true, false)
	if err != nil {
		t.Fatalf("Read(includeArchived) error = %v", err)
	}
	if !got.Archived {
		t.Fatalf("Read(includeArchived).Archived = false, want true")
	}
}

func TestStoreAppendPreservesSamplingCheckpoint(t *testing.T) {
	store := NewStore(t.TempDir())
	legacy := Item{ID: "legacy"}
	sampled := Item{ID: "sampled"}
	MergeItemHarnessMetadata(&sampled, map[string]any{
		"history_sequence":         3,
		"sampled_through_sequence": 2,
	})
	if err := store.Create(&Record{ID: "thread-sequences", Items: []Item{legacy, sampled}}); err != nil {
		t.Fatalf("Create() error = %v", err)
	}
	if _, err := store.AppendItems("thread-sequences", []Item{{ID: "pending"}}); err != nil {
		t.Fatalf("AppendItems() error = %v", err)
	}
	record, err := store.Load("thread-sequences")
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if got := ItemHistorySequence(&record.Items[0]); got != 4 {
		t.Fatalf("legacy history sequence = %d, want 4", got)
	}
	if got := ItemSampledThroughSequence(&record.Items[0]); got != 0 {
		t.Fatalf("legacy sampled checkpoint = %d, want absent", got)
	}
	if got := ItemHistorySequence(&record.Items[2]); got != 5 {
		t.Fatalf("appended history sequence = %d, want 5", got)
	}
	if got := ItemSampledThroughSequence(&record.Items[2]); got != 2 {
		t.Fatalf("appended sampled checkpoint = %d, want 2", got)
	}
	if _, err := store.AppendItem("thread-sequences", Item{ID: "next"}); err != nil {
		t.Fatalf("AppendItem() error = %v", err)
	}
	record, err = store.Load("thread-sequences")
	if err != nil {
		t.Fatalf("Load(after next) error = %v", err)
	}
	if got := ItemHistorySequence(&record.Items[3]); got != 6 {
		t.Fatalf("second appended history sequence = %d, want 6", got)
	}
	if got := ItemSampledThroughSequence(&record.Items[3]); got != 2 {
		t.Fatalf("second appended sampled checkpoint = %d, want 2", got)
	}
}

func TestStoreAppendItemsUpdatesRecencyAndPreview(t *testing.T) {
	store := NewStore(t.TempDir())
	now := fixedTime()
	if err := store.Save(&Record{ID: "thread-1", CreatedAt: now, UpdatedAt: now, RecencyAt: now}); err != nil {
		t.Fatalf("Save() error = %v", err)
	}
	later := now.Add(time.Minute)
	got, err := store.AppendItems("thread-1", []Item{
		{ID: "item-1", Type: "user_message", Text: "first", CreatedAt: now},
		{ID: "item-2", Type: "agent_message", Text: "second", CreatedAt: later},
	})
	if err != nil {
		t.Fatalf("AppendItems() error = %v", err)
	}
	if len(got.Items) != 2 {
		t.Fatalf("AppendItems() len = %d, want 2", len(got.Items))
	}
	if got.Preview != "first" {
		t.Fatalf("AppendItems() Preview = %q, want first", got.Preview)
	}
	if !got.RecencyAt.Equal(later) {
		t.Fatalf("AppendItems() RecencyAt = %s, want %s", got.RecencyAt, later)
	}
}

func TestStoreUpdateMetadataPatchesFields(t *testing.T) {
	store := NewStore(t.TempDir())
	if err := store.Save(&Record{ID: "thread-1"}); err != nil {
		t.Fatalf("Save() error = %v", err)
	}
	title := "New title"
	cwd := "/new"
	git := map[string]string{"branch": "main"}
	got, err := store.UpdateMetadata("thread-1", &MetadataPatch{
		Title: &title,
		CWD:   &cwd,
		Git:   git,
	}, true)
	if err != nil {
		t.Fatalf("UpdateMetadata() error = %v", err)
	}
	git["branch"] = "mutated"
	if got.Title != title || got.Metadata.CWD != cwd || got.Metadata.Git["branch"] != "main" {
		t.Fatalf("UpdateMetadata() = %#v", got)
	}
}

func TestStorePersistsActivePermissionProfileLikeRust(t *testing.T) {
	store := NewStore(t.TempDir())
	if err := store.Save(&Record{ID: "thread-1"}); err != nil {
		t.Fatalf("Save() error = %v", err)
	}
	profile := "workspace"
	if _, err := store.UpdateMetadata("thread-1", &MetadataPatch{ActivePermissionProfile: &profile}, true); err != nil {
		t.Fatalf("UpdateMetadata() error = %v", err)
	}
	loaded, err := store.Load("thread-1")
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if loaded == nil || loaded.Metadata.ActivePermissionProfile != "workspace" {
		t.Fatalf("persisted metadata = %#v", loaded)
	}
}

func TestStoreUpdateMetadataNoOpReturnsMaterializedThread(t *testing.T) {
	store := NewStore(t.TempDir())
	if err := store.Save(&Record{ID: "thread-1", Title: "original"}); err != nil {
		t.Fatalf("Save() error = %v", err)
	}
	got, err := store.UpdateMetadata("thread-1", &MetadataPatch{}, true)
	if err != nil {
		t.Fatalf("UpdateMetadata() error = %v", err)
	}
	if got == nil || got.ID != "thread-1" || got.Title != "original" {
		t.Fatalf("UpdateMetadata() no-op should still materialize the thread, got %#v", got)
	}
	got, err = store.UpdateMetadata("thread-1", nil, true)
	if err != nil || got == nil || got.ID != "thread-1" {
		t.Fatalf("UpdateMetadata(nil) = %#v, %v", got, err)
	}
}

func TestStoreArchiveUnarchiveAndList(t *testing.T) {
	store := NewStore(t.TempDir())
	now := fixedTime()
	records := []*Record{
		{ID: "thread-1", Title: "first", CreatedAt: now, UpdatedAt: now, RecencyAt: now},
		{ID: "thread-2", Title: "second", CreatedAt: now.Add(time.Minute), UpdatedAt: now.Add(time.Minute), RecencyAt: now.Add(time.Minute)},
	}
	for _, record := range records {
		if err := store.Save(record); err != nil {
			t.Fatalf("Save(%s) error = %v", record.ID, err)
		}
	}
	if err := store.Archive("thread-1"); err != nil {
		t.Fatalf("Archive() error = %v", err)
	}
	active, err := store.List(ListOptions{Archived: false})
	if err != nil {
		t.Fatalf("List(active) error = %v", err)
	}
	if got := ids(active.Records); !reflect.DeepEqual(got, []ThreadID{"thread-2"}) {
		t.Fatalf("List(active) = %v, want [thread-2]", got)
	}
	archived, err := store.List(ListOptions{Archived: true})
	if err != nil {
		t.Fatalf("List(archived) error = %v", err)
	}
	if got := ids(archived.Records); !reflect.DeepEqual(got, []ThreadID{"thread-1"}) {
		t.Fatalf("List(archived) = %v, want [thread-1]", got)
	}
	if _, err := store.Unarchive("thread-1"); err != nil {
		t.Fatalf("Unarchive() error = %v", err)
	}
	active, err = store.List(ListOptions{Archived: false})
	if err != nil {
		t.Fatalf("List(active after unarchive) error = %v", err)
	}
	if got := ids(active.Records); !reflect.DeepEqual(got, []ThreadID{"thread-2", "thread-1"}) {
		t.Fatalf("List(active after unarchive) = %v, want [thread-2 thread-1]", got)
	}
}

func TestStoreListFiltersSortsAndPages(t *testing.T) {
	store := NewStore(t.TempDir())
	now := fixedTime()
	// An existing directory lets the cwd filter exercise Rust's
	// paths_match_after_normalization (canonicalization) instead of the
	// direct-equality fallback used for missing paths.
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "nested"), 0o755); err != nil {
		t.Fatalf("MkdirAll(nested) error = %v", err)
	}
	fixtures := []*Record{
		{
			ID:        "thread-1",
			Title:     "alpha",
			Preview:   "first preview",
			CreatedAt: now,
			UpdatedAt: now,
			RecencyAt: now,
			Metadata:  Metadata{CWD: root, ModelProvider: "openai", Source: "cli"},
		},
		{
			ID:        "thread-2",
			Title:     "beta",
			Preview:   "target preview",
			CreatedAt: now.Add(time.Minute),
			UpdatedAt: now.Add(time.Minute),
			RecencyAt: now.Add(time.Minute),
			Metadata:  Metadata{CWD: "/repo", ModelProvider: "azure", Source: "app"},
		},
		{
			ID:        "thread-3",
			Title:     "gamma target",
			CreatedAt: now.Add(2 * time.Minute),
			UpdatedAt: now.Add(2 * time.Minute),
			RecencyAt: now.Add(2 * time.Minute),
			Metadata:  Metadata{CWD: "/else", ModelProvider: "openai", Source: "cli"},
		},
	}
	for _, record := range fixtures {
		if err := store.Save(record); err != nil {
			t.Fatalf("Save(%s) error = %v", record.ID, err)
		}
	}
	page, err := store.List(ListOptions{
		PageSize:      1,
		SortKey:       SortCreatedAt,
		SortDirection: SortAsc,
		Archived:      false,
		Search:        "target",
	})
	if err != nil {
		t.Fatalf("List() error = %v", err)
	}
	if got := ids(page.Records); !reflect.DeepEqual(got, []ThreadID{"thread-2"}) {
		t.Fatalf("List(page 1) = %v, want [thread-2]", got)
	}
	if page.NextCursor == "" {
		t.Fatalf("List(page 1) NextCursor = empty, want cursor")
	}
	next, err := store.List(ListOptions{
		Cursor:         page.NextCursor,
		SortKey:        SortCreatedAt,
		SortDirection:  SortAsc,
		Archived:       false,
		Search:         "target",
		IncludeHistory: true,
	})
	if err != nil {
		t.Fatalf("List(page 2) error = %v", err)
	}
	if got := ids(next.Records); !reflect.DeepEqual(got, []ThreadID{"thread-3"}) {
		t.Fatalf("List(page 2) = %v, want [thread-3]", got)
	}
	filtered, err := store.List(ListOptions{
		Archived:       false,
		ModelProviders: []string{"openai"},
		CWDs:           []string{root},
		Sources:        []string{"cli"},
	})
	if err != nil {
		t.Fatalf("List(filtered) error = %v", err)
	}
	if got := ids(filtered.Records); !reflect.DeepEqual(got, []ThreadID{"thread-1"}) {
		t.Fatalf("List(filtered) = %v, want [thread-1]", got)
	}
	normalizedCWD, err := store.List(ListOptions{
		Archived: false,
		CWDs:     []string{root + string(os.PathSeparator) + "nested" + string(os.PathSeparator) + ".."},
		Sources:  []string{"cli"},
	})
	if err != nil {
		t.Fatalf("List(normalized cwd) error = %v", err)
	}
	if got := ids(normalizedCWD.Records); !reflect.DeepEqual(got, []ThreadID{"thread-1"}) {
		t.Fatalf("List(normalized cwd) = %v, want [thread-1]", got)
	}
}

func TestStoreListTimeCursors(t *testing.T) {
	store := NewStore(t.TempDir())
	base := fixedTime()
	records := []*Record{
		{ID: "old", CreatedAt: base, UpdatedAt: base, RecencyAt: base},
		{ID: "watermark", CreatedAt: base.Add(time.Hour), UpdatedAt: base.Add(2 * time.Hour), RecencyAt: base.Add(2 * time.Hour)},
	}
	for _, record := range records {
		if err := store.Save(record); err != nil {
			t.Fatalf("Save(%s) error = %v", record.ID, err)
		}
	}
	page, err := store.List(ListOptions{PageSize: 1, SortKey: SortUpdatedAt, SortDirection: SortDesc})
	if err != nil {
		t.Fatalf("List(desc) error = %v", err)
	}
	if got := ids(page.Records); !reflect.DeepEqual(got, []ThreadID{"watermark"}) {
		t.Fatalf("List(desc) = %v, want [watermark]", got)
	}
	if want := listTimeCursor(base.Add(2*time.Hour)) + "|watermark"; page.NextCursor != want {
		t.Fatalf("NextCursor = %q", page.NextCursor)
	}
	if page.BackwardsCursor != listBackwardsCursor(base.Add(2*time.Hour), SortDesc) {
		t.Fatalf("BackwardsCursor = %q", page.BackwardsCursor)
	}
	newer := &Record{ID: "newer", CreatedAt: base.Add(3 * time.Hour), UpdatedAt: base.Add(3 * time.Hour), RecencyAt: base.Add(3 * time.Hour)}
	if err := store.Save(newer); err != nil {
		t.Fatalf("Save(newer) error = %v", err)
	}
	delta, err := store.List(ListOptions{Cursor: page.BackwardsCursor, SortKey: SortUpdatedAt, SortDirection: SortAsc})
	if err != nil {
		t.Fatalf("List(delta) error = %v", err)
	}
	if got := ids(delta.Records); !reflect.DeepEqual(got, []ThreadID{"watermark", "newer"}) {
		t.Fatalf("List(delta) = %v, want [watermark newer]", got)
	}
}

func TestStoreListRelationFilters(t *testing.T) {
	store := NewStore(t.TempDir())
	for _, record := range []*Record{
		{ID: "root"},
		{ID: "child-1", ParentThreadID: "root"},
		{ID: "child-2", ParentThreadID: "root"},
		{ID: "grandchild", ParentThreadID: "child-1"},
	} {
		if err := store.Save(record); err != nil {
			t.Fatalf("Save(%s) error = %v", record.ID, err)
		}
	}
	direct, err := store.List(ListOptions{Relation: &RelationFilter{DirectChildrenOf: "root"}})
	if err != nil {
		t.Fatalf("List(direct) error = %v", err)
	}
	if got := ids(direct.Records); !sameIDs(got, []ThreadID{"child-1", "child-2"}) {
		t.Fatalf("List(direct) = %v, want child-1 child-2", got)
	}
	descendants, err := store.List(ListOptions{Relation: &RelationFilter{DescendantsOf: "root"}})
	if err != nil {
		t.Fatalf("List(descendants) error = %v", err)
	}
	if got := ids(descendants.Records); !sameIDs(got, []ThreadID{"child-1", "child-2", "grandchild"}) {
		t.Fatalf("List(descendants) = %v, want child-1 child-2 grandchild", got)
	}
}

func TestStoreForkCopiesRequestedHistory(t *testing.T) {
	store := NewStore(t.TempDir())
	now := fixedTime()
	source := &Record{
		ID:        "source",
		SessionID: "session-1",
		Title:     "Source",
		CreatedAt: now,
		UpdatedAt: now,
		RecencyAt: now,
		Metadata:  Metadata{ModelProvider: "openai"},
		Items: []Item{
			{ID: "item-1", Type: "user_message", Text: "one", CreatedAt: now},
			{ID: "item-2", Type: "agent_message", Text: "two", CreatedAt: now},
			{ID: "item-3", Type: "user_message", Text: "three", CreatedAt: now},
		},
	}
	if err := store.Save(source); err != nil {
		t.Fatalf("Save() error = %v", err)
	}
	forked, err := store.Fork("source", ForkOptions{NewID: "fork", Mode: ForkLastN, LastN: 2, Now: now.Add(time.Hour)})
	if err != nil {
		t.Fatalf("Fork() error = %v", err)
	}
	if forked.ForkedFromID != "source" || forked.ParentThreadID != "" || forked.SessionID != "fork" {
		t.Fatalf("Fork() lineage = %#v", forked)
	}
	if forked.Title != "Source" {
		t.Fatalf("Fork() title = %q, want Source", forked.Title)
	}
	if got := itemIDs(forked.Items); !reflect.DeepEqual(got, []string{"item-2", "item-3"}) {
		t.Fatalf("Fork() items = %v, want item-2 item-3", got)
	}
	if forked.Metadata.Extra["forked_from_id"] != "source" || forked.Metadata.Extra["fork_mode"] != string(ForkLastN) || forked.Metadata.Extra["fork_item_count"] != 2 {
		t.Fatalf("Fork() snapshot metadata = %#v", forked.Metadata.Extra)
	}
	source.Items[1].Text = "mutated"
	reloaded, err := store.Load("fork")
	if err != nil {
		t.Fatalf("Load(fork) error = %v", err)
	}
	if reloaded.Items[0].Text != "two" {
		t.Fatalf("Fork() did not clone items")
	}
}

func TestStoreForkUsesExplicitSessionID(t *testing.T) {
	store := NewStore(t.TempDir())
	if err := store.Save(&Record{ID: "source", SessionID: "session-1"}); err != nil {
		t.Fatalf("Save() error = %v", err)
	}
	forked, err := store.Fork("source", ForkOptions{NewID: "fork", SessionID: "custom-session", Mode: ForkNone})
	if err != nil {
		t.Fatalf("Fork() error = %v", err)
	}
	if forked.SessionID != "custom-session" {
		t.Fatalf("Fork() SessionID = %q", forked.SessionID)
	}
}

// TestStorePreparedForkCarriesLastInheritedTurnLikeRust mirrors Rust #65111: a
// prepared fork resolves the boundary turn while preparing history and forwards
// it to child creation, so the store never has to resolve it twice.
func TestStorePreparedForkCarriesLastInheritedTurnLikeRust(t *testing.T) {
	store := NewStore(t.TempDir())
	now := fixedTime()
	source := &Record{
		ID:        "source",
		SessionID: "session-1",
		CreatedAt: now,
		UpdatedAt: now,
		RecencyAt: now,
		Metadata: Metadata{RolloutTurns: []TurnSnapshot{
			{ID: "turn-1", Status: "completed"},
			{ID: "turn-2", Status: "completed"},
		}},
		Items: []Item{
			{ID: "item-1", Type: "user_message", Role: "user", Text: "one", CreatedAt: now, Metadata: map[string]any{"turnId": "turn-1"}},
			{ID: "item-2", Type: "agent_message", Role: "assistant", Text: "two", CreatedAt: now, Metadata: map[string]any{"turnId": "turn-2"}},
		},
	}
	if err := store.Save(source); err != nil {
		t.Fatalf("Save() error = %v", err)
	}

	prepared, err := store.PrepareFork(source, PrepareForkParams{
		Boundary: ForkBoundary{Kind: ForkBoundaryThroughTurn, TurnID: "turn-1"},
	})
	if err != nil {
		t.Fatalf("PrepareFork(through turn-1) error = %v", err)
	}
	if prepared.LastInheritedTurnID != "turn-1" {
		t.Fatalf("prepared LastInheritedTurnID = %q, want turn-1", prepared.LastInheritedTurnID)
	}
	child, err := store.FinalizePreparedFork(source, prepared, ForkOptions{NewID: "child", Mode: ForkAll, Now: now.Add(time.Hour)})
	if err != nil {
		t.Fatalf("FinalizePreparedFork() error = %v", err)
	}
	if got := child.Metadata.Extra["last_inherited_turn_id"]; got != "turn-1" {
		t.Fatalf("child last_inherited_turn_id = %#v, want turn-1", got)
	}
	reloaded, err := store.Load("child")
	if err != nil {
		t.Fatalf("Load(child) error = %v", err)
	}
	if got := reloaded.Metadata.Extra["last_inherited_turn_id"]; got != "turn-1" {
		t.Fatalf("persisted last_inherited_turn_id = %#v, want turn-1", got)
	}

	before, err := store.PrepareFork(source, PrepareForkParams{
		Boundary: ForkBoundary{Kind: ForkBoundaryBeforeTurn, TurnID: "turn-2"},
	})
	if err != nil {
		t.Fatalf("PrepareFork(before turn-2) error = %v", err)
	}
	if before.LastInheritedTurnID != "turn-1" {
		t.Fatalf("before-turn boundary = %q, want turn-1", before.LastInheritedTurnID)
	}
	latest, err := store.PrepareFork(source, PrepareForkParams{})
	if err != nil {
		t.Fatalf("PrepareFork(latest) error = %v", err)
	}
	if latest.LastInheritedTurnID != "turn-2" {
		t.Fatalf("latest boundary = %q, want turn-2", latest.LastInheritedTurnID)
	}
}

func TestStoreForkRecordDoesNotRequirePersistedSource(t *testing.T) {
	store := NewStore(t.TempDir())
	source := &Record{
		ID:        "source",
		SessionID: "session-1",
		Items: []Item{
			{ID: "item-1", Type: "message", Role: "user", Text: "hello"},
		},
	}
	forked, err := store.ForkRecord(source, ForkOptions{NewID: "fork", Mode: ForkAll})
	if err != nil {
		t.Fatalf("ForkRecord() error = %v", err)
	}
	if forked.ForkedFromID != "source" || forked.ParentThreadID != "" {
		t.Fatalf("ForkRecord() lineage = %#v", forked)
	}
	if _, err := store.Load("source"); !errors.Is(err, ErrThreadNotFound) {
		t.Fatalf("Load(source) error = %v, want ErrThreadNotFound", err)
	}
	if _, err := store.Load("fork"); err != nil {
		t.Fatalf("Load(fork) error = %v", err)
	}
}

func TestStoreReadMetadataStopsBeforeLargeHistory(t *testing.T) {
	store := NewStore(t.TempDir())
	path, err := store.Path("metadata-only")
	if err != nil {
		t.Fatal(err)
	}
	body := `{"id":"metadata-only","session_id":"root-session","archived":false,"created_at":"2026-12-02T00:00:00Z","updated_at":"2026-12-02T00:00:00Z","recency_at":"2026-12-02T00:00:00Z","metadata":{"history_mode":"paginated","instructions":"keep policy"},"items":[{malformed-history]}`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	record, err := store.ReadMetadata("metadata-only", true)
	if err != nil {
		t.Fatalf("ReadMetadata() error = %v", err)
	}
	if record.SessionID != "root-session" || record.Metadata.Instructions != "keep policy" || record.Metadata.HistoryMode != "paginated" {
		t.Fatalf("ReadMetadata() = %#v", record)
	}
	if _, err := store.Read("metadata-only", true, true); err == nil {
		t.Fatal("Read() accepted malformed history; metadata test did not exercise the bounded path")
	}
}

func TestStoreForkEphemeralDoesNotPersist(t *testing.T) {
	store := NewStore(t.TempDir())
	if err := store.Save(&Record{
		ID:    "source",
		Items: []Item{{ID: "item-1", Type: "user_message", Text: "hello"}},
	}); err != nil {
		t.Fatalf("Save() error = %v", err)
	}
	forked, err := store.Fork("source", ForkOptions{NewID: "fork", Mode: ForkAll, Ephemeral: true})
	if err != nil {
		t.Fatalf("Fork() error = %v", err)
	}
	if forked.Metadata.Extra["ephemeral"] != true {
		t.Fatalf("Fork() metadata = %#v", forked.Metadata.Extra)
	}
	if _, err := store.Load("fork"); !errors.Is(err, ErrThreadNotFound) {
		t.Fatalf("Load(ephemeral fork) error = %v, want ErrThreadNotFound", err)
	}
}

func TestStoreForkNoneAndAll(t *testing.T) {
	store := NewStore(t.TempDir())
	if err := store.Save(&Record{
		ID:    "source",
		Items: []Item{{ID: "item-1"}, {ID: "item-2"}},
	}); err != nil {
		t.Fatalf("Save() error = %v", err)
	}
	none, err := store.Fork("source", ForkOptions{NewID: "none", Mode: ForkNone})
	if err != nil {
		t.Fatalf("Fork(none) error = %v", err)
	}
	if len(none.Items) != 0 {
		t.Fatalf("Fork(none) len = %d, want 0", len(none.Items))
	}
	all, err := store.Fork("source", ForkOptions{NewID: "all", Mode: ForkAll})
	if err != nil {
		t.Fatalf("Fork(all) error = %v", err)
	}
	if got := itemIDs(all.Items); !reflect.DeepEqual(got, []string{"item-1", "item-2"}) {
		t.Fatalf("Fork(all) = %v, want item-1 item-2", got)
	}
}

func TestStoreForkLastTurnID(t *testing.T) {
	store := NewStore(t.TempDir())
	if err := store.Save(&Record{
		ID: "source",
		Metadata: Metadata{RolloutTurns: []TurnSnapshot{
			{ID: "turn-1", Status: "completed"},
			{ID: "turn-2", Status: "completed"},
			{ID: "turn-3", Status: "inProgress"},
		}},
		Items: []Item{
			{ID: "item-1", Metadata: map[string]any{"turnId": "turn-1"}},
			{ID: "item-2", Metadata: map[string]any{"turnId": "turn-1"}},
			{ID: "item-3", Metadata: map[string]any{"turnId": "turn-2"}},
			{ID: "item-4", Metadata: map[string]any{"turnId": "turn-2"}},
			{ID: "item-5", Metadata: map[string]any{"turnId": "turn-3"}},
		},
	}); err != nil {
		t.Fatalf("Save() error = %v", err)
	}
	forked, err := store.Fork("source", ForkOptions{NewID: "fork", Mode: ForkAll, LastTurnID: "turn-2"})
	if err != nil {
		t.Fatalf("Fork(last turn) error = %v", err)
	}
	if got := itemIDs(forked.Items); !reflect.DeepEqual(got, []string{"item-1", "item-2", "item-3", "item-4"}) {
		t.Fatalf("Fork(last turn) items = %v", got)
	}
	if got := forked.Metadata.RolloutTurns; len(got) != 2 || got[0].Status != "completed" || got[1].Status != "completed" {
		t.Fatalf("Fork(last turn) rollout turns = %#v", got)
	}
	lastN, err := store.Fork("source", ForkOptions{NewID: "last-n", Mode: ForkLastN, LastN: 2, LastTurnID: "turn-2"})
	if err != nil {
		t.Fatalf("Fork(last turn,last n) error = %v", err)
	}
	if got := itemIDs(lastN.Items); !reflect.DeepEqual(got, []string{"item-3", "item-4"}) {
		t.Fatalf("Fork(last turn,last n) items = %v", got)
	}
	if got := lastN.Metadata.RolloutTurns; len(got) != 1 || got[0].Status != "completed" {
		t.Fatalf("Fork(last turn,last n) rollout turns = %#v", got)
	}
	if _, err := store.Fork("source", ForkOptions{NewID: "missing", Mode: ForkAll, LastTurnID: "turn-missing"}); !errors.Is(err, ErrInvalidThreadID) || !strings.Contains(err.Error(), "lastTurnId 'turn-missing' was not found in the source thread") {
		t.Fatalf("Fork(missing last turn) error = %v, want ErrInvalidThreadID", err)
	}
	if _, err := store.Fork("source", ForkOptions{NewID: "in-progress", Mode: ForkAll, LastTurnID: "turn-3"}); !errors.Is(err, ErrInvalidThreadID) || !strings.Contains(err.Error(), "lastTurnId 'turn-3' identifies an in-progress turn") {
		t.Fatalf("Fork(in-progress last turn) error = %v, want ErrInvalidThreadID", err)
	}
	if err := store.Save(&Record{ID: "legacy", Items: []Item{{ID: "legacy-item"}}}); err != nil {
		t.Fatalf("Save(legacy) error = %v", err)
	}
	if _, err := store.Fork("legacy", ForkOptions{NewID: "legacy-fork", Mode: ForkAll, LastTurnID: "turn-1"}); !errors.Is(err, ErrInvalidThreadID) || !strings.Contains(err.Error(), "lastTurnId 'turn-1' is not a persisted canonical turn in the source thread") {
		t.Fatalf("Fork(synthetic last turn) error = %v, want ErrInvalidThreadID", err)
	}
}

// TestStoreForkPreservesMultiAgentVersionAcrossCutoffLikeRust covers Rust
// #43540/#43545: a fork cutoff that trims turns must not lose the source's
// multi-agent runtime version. Go persists the version on the thread record, so
// cloning the record metadata preserves it regardless of the cutoff.
func TestStoreForkPreservesMultiAgentVersionAcrossCutoffLikeRust(t *testing.T) {
	store := NewStore(t.TempDir())
	if err := store.Save(&Record{
		ID: "source",
		Metadata: Metadata{
			CWD:               t.TempDir(),
			MultiAgentVersion: "v2",
			RolloutTurns: []TurnSnapshot{
				{ID: "turn-1", Status: "completed"},
				{ID: "turn-2", Status: "completed"},
			},
		},
		Items: []Item{
			{ID: "item-1", Metadata: map[string]any{"turnId": "turn-1"}},
			{ID: "item-2", Metadata: map[string]any{"turnId": "turn-2"}},
		},
	}); err != nil {
		t.Fatalf("Save() error = %v", err)
	}
	forked, err := store.Fork("source", ForkOptions{NewID: "fork-cutoff", Mode: ForkAll, LastTurnID: "turn-1"})
	if err != nil {
		t.Fatalf("Fork() error = %v", err)
	}
	if forked.Metadata.MultiAgentVersion != "v2" {
		t.Fatalf("forked multi-agent version = %q, want v2", forked.Metadata.MultiAgentVersion)
	}
	if got := itemIDs(forked.Items); !reflect.DeepEqual(got, []string{"item-1"}) {
		t.Fatalf("forked items = %v", got)
	}
}

func TestStorePrepareForkBoundaries(t *testing.T) {
	store := NewStore(t.TempDir())
	source := &Record{
		ID: "source",
		Metadata: Metadata{RolloutTurns: []TurnSnapshot{
			{ID: "turn-1", Status: "completed"},
			{ID: "turn-2", Status: "completed"},
			{ID: "turn-3", Status: "inProgress"},
		}},
		Items: []Item{
			{ID: "u1", Metadata: map[string]any{"turnId": "turn-1"}},
			{ID: "a1", Metadata: map[string]any{"turnId": "turn-1"}},
			{ID: "u2", Metadata: map[string]any{"turnId": "turn-2"}},
			{ID: "a2", Metadata: map[string]any{"turnId": "turn-2"}},
			{ID: "u3", Metadata: map[string]any{"turnId": "turn-3"}},
		},
	}

	tests := []struct {
		name     string
		boundary ForkBoundary
		want     []string
	}{
		{name: "latest", boundary: ForkBoundary{Kind: ForkBoundaryLatest}, want: []string{"u1", "a1", "u2", "a2", "u3"}},
		{name: "through", boundary: ForkBoundary{Kind: ForkBoundaryThroughTurn, TurnID: "turn-2"}, want: []string{"u1", "a1", "u2", "a2"}},
		{name: "before", boundary: ForkBoundary{Kind: ForkBoundaryBeforeTurn, TurnID: "turn-2"}, want: []string{"u1", "a1"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			prepared, err := store.PrepareFork(source, PrepareForkParams{Mode: ForkAll, Boundary: tc.boundary})
			if err != nil {
				t.Fatalf("PrepareFork() error = %v", err)
			}
			if prepared.SourceID != source.ID || !reflect.DeepEqual(itemIDs(prepared.Items), tc.want) {
				t.Fatalf("PrepareFork() = source:%s items:%v", prepared.SourceID, itemIDs(prepared.Items))
			}
			if len(prepared.Items) > 0 {
				prepared.Items[0].ID = "mutated"
				if source.Items[0].ID != "u1" {
					t.Fatalf("PrepareFork() mutated source: %#v", source.Items[0])
				}
			}
		})
	}

	if _, err := store.PrepareFork(source, PrepareForkParams{Boundary: ForkBoundary{Kind: ForkBoundaryThroughTurn, TurnID: "turn-3"}}); !errors.Is(err, ErrInvalidThreadID) || !strings.Contains(err.Error(), "in-progress turn") {
		t.Fatalf("PrepareFork(in progress) error = %v", err)
	}
	if _, err := store.PrepareFork(source, PrepareForkParams{Boundary: ForkBoundary{Kind: "invalid"}}); !errors.Is(err, ErrInvalidThreadID) || !strings.Contains(err.Error(), "unknown fork boundary") {
		t.Fatalf("PrepareFork(invalid boundary) error = %v", err)
	}
	duplicate := &Record{
		ID: "duplicate",
		Metadata: Metadata{RolloutTurns: []TurnSnapshot{
			{ID: "turn-reused", Status: "completed"},
			{ID: "turn-reused", Status: "inProgress"},
		}},
		Items: []Item{
			{ID: "old", Metadata: map[string]any{"turnId": "turn-reused"}},
			{ID: "new", Metadata: map[string]any{"turnId": "turn-reused"}},
		},
	}
	if _, err := store.PrepareFork(duplicate, PrepareForkParams{Boundary: ForkBoundary{Kind: ForkBoundaryThroughTurn, TurnID: "turn-reused"}}); !errors.Is(err, ErrInvalidThreadID) || !strings.Contains(err.Error(), "in-progress turn") {
		t.Fatalf("PrepareFork(reused active turn) error = %v", err)
	}
	terminalOnly := &Record{
		ID:       "terminal-only",
		Metadata: Metadata{RolloutTurns: []TurnSnapshot{{ID: "review-turn", Status: "completed"}}},
	}
	if _, err := store.PrepareFork(terminalOnly, PrepareForkParams{Boundary: ForkBoundary{Kind: ForkBoundaryBeforeTurn, TurnID: "review-turn"}}); !errors.Is(err, ErrInvalidThreadID) || !strings.Contains(err.Error(), "turn review-turn does not have a persisted start boundary") {
		t.Fatalf("PrepareFork(terminal-only before turn) error = %v", err)
	}
}

func TestStorePaginatedForkPersistsReferenceBackedHistory(t *testing.T) {
	root := t.TempDir()
	store := NewStore(root)
	source := &Record{
		ID: "source",
		Metadata: Metadata{
			HistoryMode:  "paginated",
			RolloutTurns: []TurnSnapshot{{ID: "turn-1", Status: "completed"}},
		},
		Items: []Item{{ID: "item-1", Type: "user_message", Text: "before", Metadata: map[string]any{"turnId": "turn-1"}}},
	}
	if err := store.Create(source); err != nil {
		t.Fatalf("Create(source) error = %v", err)
	}
	forked, err := store.Fork("source", ForkOptions{NewID: "fork", Mode: ForkAll})
	if err != nil {
		t.Fatalf("Fork() error = %v", err)
	}
	if forked.HistoryBase == nil || forked.HistoryBase.ThreadID != "source" || forked.HistoryBase.ItemEnd != 1 || forked.HistoryBase.TurnEnd != 1 {
		t.Fatalf("fork history base = %#v", forked.HistoryBase)
	}
	physical, err := store.Load("fork")
	if err != nil {
		t.Fatalf("Load(fork) error = %v", err)
	}
	if len(physical.Items) != 0 || len(physical.Metadata.RolloutTurns) != 0 {
		t.Fatalf("physical fork copied inherited history: items=%#v turns=%#v", physical.Items, physical.Metadata.RolloutTurns)
	}
	if _, err := store.AppendItems("fork", []Item{{ID: "item-2", Type: "agent_message", Text: "after", Metadata: map[string]any{"turnId": "turn-2"}}}); err != nil {
		t.Fatalf("AppendItems(fork) error = %v", err)
	}
	reopened := NewStore(root)
	materialized, err := reopened.Read("fork", true, true)
	if err != nil {
		t.Fatalf("Read(fork) after reopen error = %v", err)
	}
	if got := itemIDs(materialized.Items); !reflect.DeepEqual(got, []string{"item-1", "item-2"}) {
		t.Fatalf("materialized fork items = %v", got)
	}
	physical, err = reopened.Load("fork")
	if err != nil {
		t.Fatalf("Load(fork) after append error = %v", err)
	}
	if got := itemIDs(physical.Items); !reflect.DeepEqual(got, []string{"item-2"}) {
		t.Fatalf("physical fork delta items = %v", got)
	}
}

func TestStorePaginatedForkPersistsSyntheticSnapshotsAsLocalDelta(t *testing.T) {
	store := NewStore(t.TempDir())
	source := &Record{
		ID:       "source",
		Metadata: Metadata{HistoryMode: "paginated"},
		Items: []Item{
			{ID: "item-1", Metadata: map[string]any{"turnId": "turn-1"}},
			{ID: "item-2", Metadata: map[string]any{"turnId": "turn-2"}},
		},
	}
	if err := store.Create(source); err != nil {
		t.Fatalf("Create(source) error = %v", err)
	}
	forked, err := store.Fork("source", ForkOptions{NewID: "fork", Mode: ForkAll})
	if err != nil {
		t.Fatalf("Fork() error = %v", err)
	}
	if forked.HistoryBase == nil || forked.HistoryBase.ItemEnd != 2 || forked.HistoryBase.TurnEnd != 0 {
		t.Fatalf("fork history base = %#v", forked.HistoryBase)
	}
	physical, err := store.Load("fork")
	if err != nil {
		t.Fatalf("Load(fork) error = %v", err)
	}
	if len(physical.Items) != 0 || len(physical.Metadata.RolloutTurns) != 2 {
		t.Fatalf("physical fork items/turns = %#v/%#v", physical.Items, physical.Metadata.RolloutTurns)
	}
	materialized, err := store.Read("fork", true, true)
	if err != nil {
		t.Fatalf("Read(fork) error = %v", err)
	}
	if got := itemIDs(materialized.Items); !reflect.DeepEqual(got, []string{"item-1", "item-2"}) {
		t.Fatalf("materialized fork items = %v", got)
	}
	if len(materialized.Metadata.RolloutTurns) != 2 {
		t.Fatalf("materialized fork turns = %#v", materialized.Metadata.RolloutTurns)
	}
}

func TestStorePaginatedForkFreezesBoundaryAndProtectsSourceDeletion(t *testing.T) {
	store := NewStore(t.TempDir())
	source := &Record{
		ID: "source",
		Metadata: Metadata{
			HistoryMode: "paginated",
			RolloutTurns: []TurnSnapshot{
				{ID: "turn-1", Status: "completed"},
				{ID: "turn-2", Status: "completed"},
			},
		},
		Items: []Item{
			{ID: "item-1", Metadata: map[string]any{"turnId": "turn-1"}},
			{ID: "item-2", Metadata: map[string]any{"turnId": "turn-2"}},
		},
	}
	if err := store.Create(source); err != nil {
		t.Fatalf("Create(source) error = %v", err)
	}
	if _, err := store.Fork("source", ForkOptions{NewID: "fork", LastTurnID: "turn-1"}); err != nil {
		t.Fatalf("Fork() error = %v", err)
	}
	if _, err := store.AppendItem("source", Item{ID: "item-3", Metadata: map[string]any{"turnId": "turn-3"}}); err != nil {
		t.Fatalf("AppendItem(source) error = %v", err)
	}
	forked, err := store.Read("fork", true, true)
	if err != nil {
		t.Fatalf("Read(fork) error = %v", err)
	}
	if got := itemIDs(forked.Items); !reflect.DeepEqual(got, []string{"item-1"}) {
		t.Fatalf("fork boundary moved with source: %v", got)
	}
	if err := store.Delete("source"); !errors.Is(err, ErrInvalidThreadID) || !strings.Contains(err.Error(), "forked history still references") {
		t.Fatalf("Delete(referenced source) error = %v", err)
	}
	if err := store.Delete("fork"); err != nil {
		t.Fatalf("Delete(fork) error = %v", err)
	}
	if err := store.Delete("source"); err != nil {
		t.Fatalf("Delete(source) after child error = %v", err)
	}
}

func TestStoreRevertTruncatesPaginatedHistoryBeforeTurn(t *testing.T) {
	store := NewStore(t.TempDir())
	record := &Record{
		ID: "thread",
		Metadata: Metadata{
			HistoryMode:  "paginated",
			RolloutTurns: []TurnSnapshot{{ID: "turn-1", Status: "completed"}, {ID: "turn-2", Status: "completed"}},
		},
		Items: []Item{
			{ID: "item-1", Type: "user_message", Text: "first", Metadata: map[string]any{"turnId": "turn-1"}},
			{ID: "item-2", Type: "agent_message", Text: "first reply", Metadata: map[string]any{"turnId": "turn-1"}},
			{ID: "item-3", Type: "user_message", Text: "second", Metadata: map[string]any{"turnId": "turn-2"}},
			{ID: "item-4", Type: "agent_message", Text: "second reply", Metadata: map[string]any{"turnId": "turn-2"}},
		},
	}
	if err := store.Create(record); err != nil {
		t.Fatalf("Create() error = %v", err)
	}
	reverted, err := store.Revert("thread", "turn-2")
	if err != nil {
		t.Fatalf("Revert() error = %v", err)
	}
	if got := itemIDs(reverted.Items); !reflect.DeepEqual(got, []string{"item-1", "item-2"}) {
		t.Fatalf("reverted items = %v", got)
	}
	if len(reverted.Metadata.RolloutTurns) != 1 || reverted.Metadata.RolloutTurns[0].ID != "turn-1" {
		t.Fatalf("reverted turns = %#v", reverted.Metadata.RolloutTurns)
	}
	if reverted.HistoryBase != nil {
		t.Fatalf("reverted history base = %#v, want nil", reverted.HistoryBase)
	}
	if _, err := store.Revert("thread", "missing-turn"); !errors.Is(err, ErrInvalidThreadID) {
		t.Fatalf("Revert(missing turn) error = %v", err)
	}
	legacy := &Record{ID: "legacy", Metadata: Metadata{HistoryMode: "legacy"}, Items: []Item{{ID: "i", Metadata: map[string]any{"turnId": "t"}}}}
	if err := store.Create(legacy); err != nil {
		t.Fatalf("Create(legacy) error = %v", err)
	}
	if _, err := store.Revert("legacy", "t"); !errors.Is(err, ErrInvalidThreadID) {
		t.Fatalf("Revert(legacy) error = %v", err)
	}
}

// TestStoreRevertPreservesMultiAgentVersionLikeRust covers Rust #43000: a
// paginated revert replaces the durable history, so the resolved multi-agent
// version must survive reloads instead of being dropped with the turn context
// that first selected it. Go persists the version on the thread record and
// Revert only truncates items/turns, so repeated reverts keep it.
func TestStoreRevertPreservesMultiAgentVersionLikeRust(t *testing.T) {
	for _, version := range []string{"v1", "v2", "disabled"} {
		t.Run(version, func(t *testing.T) {
			store := NewStore(t.TempDir())
			if err := store.Create(&Record{
				ID: ThreadID("thread-" + version),
				Metadata: Metadata{
					HistoryMode:       "paginated",
					MultiAgentVersion: version,
					RolloutTurns: []TurnSnapshot{
						{ID: "turn-1", Status: "completed"},
						{ID: "turn-2", Status: "completed"},
						{ID: "turn-3", Status: "completed"},
					},
				},
				Items: []Item{
					{ID: "item-1", Metadata: map[string]any{"turnId": "turn-1"}},
					{ID: "item-2", Metadata: map[string]any{"turnId": "turn-2"}},
					{ID: "item-3", Metadata: map[string]any{"turnId": "turn-3"}},
				},
			}); err != nil {
				t.Fatalf("Create() error = %v", err)
			}
			for _, beforeTurnID := range []string{"turn-3", "turn-2"} {
				reverted, err := store.Revert(ThreadID("thread-"+version), beforeTurnID)
				if err != nil {
					t.Fatalf("Revert(%s) error = %v", beforeTurnID, err)
				}
				if reverted.Metadata.MultiAgentVersion != version {
					t.Fatalf("multi-agent version after revert %s = %q, want %q", beforeTurnID, reverted.Metadata.MultiAgentVersion, version)
				}
			}
			reloaded, err := store.Read(ThreadID("thread-"+version), false, false)
			if err != nil {
				t.Fatalf("Read() error = %v", err)
			}
			if reloaded.Metadata.MultiAgentVersion != version {
				t.Fatalf("persisted multi-agent version = %q, want %q", reloaded.Metadata.MultiAgentVersion, version)
			}
		})
	}
}

func TestStoreQueueSubmissionCRUD(t *testing.T) {
	store := NewStore(t.TempDir())
	record := &Record{ID: "thread", Metadata: Metadata{HistoryMode: "legacy"}}
	if err := store.Create(record); err != nil {
		t.Fatalf("Create() error = %v", err)
	}
	first, err := store.EnqueueSubmission("thread", QueuedSubmission{Input: []any{map[string]any{"type": "text", "text": "first"}}, ClientUserMessageID: "client-1"})
	if err != nil {
		t.Fatalf("EnqueueSubmission() error = %v", err)
	}
	if first.ID == "" {
		t.Fatal("enqueued submission id is empty")
	}
	if _, err := store.EnqueueSubmission("thread", QueuedSubmission{Input: []any{map[string]any{"type": "text", "text": "second"}}, ClientUserMessageID: "client-2"}); err != nil {
		t.Fatalf("EnqueueSubmission(second) error = %v", err)
	}
	page, next, err := store.ListQueueSubmissions("thread", "", 1)
	if err != nil {
		t.Fatalf("ListQueueSubmissions() error = %v", err)
	}
	if len(page) != 1 || next == "" {
		t.Fatalf("first page = %#v next=%q", page, next)
	}
	page2, _, err := store.ListQueueSubmissions("thread", next, 1)
	if err != nil {
		t.Fatalf("ListQueueSubmissions(page 2) error = %v", err)
	}
	if len(page2) != 1 || page2[0].ID == page[0].ID {
		t.Fatalf("second page = %#v", page2)
	}
	if err := store.ReorderQueueSubmissions("thread", []string{page2[0].ID, page[0].ID}); err != nil {
		t.Fatalf("ReorderQueueSubmissions() error = %v", err)
	}
	all, _, _ := store.ListQueueSubmissions("thread", "", 10)
	if all[0].ID != page2[0].ID {
		t.Fatalf("reordered first = %q, want %q", all[0].ID, page2[0].ID)
	}
	if _, err := store.UpdateQueueSubmission("thread", page[0].ID, []any{map[string]any{"type": "text", "text": "updated"}}); err != nil {
		t.Fatalf("UpdateQueueSubmission() error = %v", err)
	}
	if deleted, err := store.DeleteQueueSubmission("thread", page[0].ID); err != nil || !deleted {
		t.Fatalf("DeleteQueueSubmission() = %v, %v", deleted, err)
	}
	remaining, _, _ := store.ListQueueSubmissions("thread", "", 10)
	if len(remaining) != 1 {
		t.Fatalf("remaining submissions = %d, want 1", len(remaining))
	}
	dequeued, err := store.DequeueFirstSubmission("thread")
	if err != nil || dequeued == nil || dequeued.ID != page2[0].ID {
		t.Fatalf("DequeueFirstSubmission() = %#v, %v", dequeued, err)
	}
	if empty, _ := store.DequeueFirstSubmission("thread"); empty != nil {
		t.Fatalf("empty queue dequeue = %#v", empty)
	}
}

func TestStorePaginatedHistoryNeedsNoSidecarStateDatabase(t *testing.T) {
	root := t.TempDir()
	store := NewStore(root)
	source := &Record{
		ID: "source-json-state",
		Metadata: Metadata{
			HistoryMode:  "paginated",
			RolloutTurns: []TurnSnapshot{{ID: "turn-1", Status: "completed"}},
		},
		Items: []Item{{ID: "item-1", Text: "source", CreatedAtOrdinal: 1, Metadata: map[string]any{"turnId": "turn-1"}}},
	}
	if err := store.Create(source); err != nil {
		t.Fatalf("Create(source) error = %v", err)
	}
	if _, err := store.Fork(source.ID, ForkOptions{NewID: "fork-json-state", Mode: ForkAll}); err != nil {
		t.Fatalf("Fork() error = %v", err)
	}
	if _, err := store.AppendItem("fork-json-state", Item{ID: "item-2", Text: "child", CreatedAtOrdinal: 2, Metadata: map[string]any{"turnId": "turn-2"}}); err != nil {
		t.Fatalf("AppendItem(fork) error = %v", err)
	}
	page, err := store.ListItems("fork-json-state", ListItemsOptions{PageSize: 1, SortDirection: SortAsc})
	if err != nil || len(page.Items) != 1 || page.Items[0].ID != "item-1" || page.NextCursor == "" {
		t.Fatalf("ListItems(first page) = %#v, err=%v", page, err)
	}
	next, err := store.ListItems("fork-json-state", ListItemsOptions{PageSize: 1, SortDirection: SortAsc, Cursor: page.NextCursor})
	if err != nil || len(next.Items) != 1 || next.Items[0].ID != "item-2" {
		t.Fatalf("ListItems(second page) = %#v, err=%v", next, err)
	}
	if err := store.Delete(source.ID); !errors.Is(err, ErrInvalidThreadID) {
		t.Fatalf("Delete(referenced source) error = %v", err)
	}
	if err := store.Delete("fork-json-state"); err != nil {
		t.Fatalf("Delete(fork) error = %v", err)
	}
	if err := store.Delete(source.ID); err != nil {
		t.Fatalf("Delete(source) error = %v", err)
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatalf("ReadDir(root) error = %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("sidecar state artifacts remain after deletion: %#v", entries)
	}
}

func TestStoreForkBeforeTurnIDPreservesSourceAndKeepsPrefixLikeRust(t *testing.T) {
	store := NewStore(t.TempDir())
	source := &Record{ID: "source", Metadata: Metadata{RolloutTurns: []TurnSnapshot{{ID: "turn-1", Status: "completed"}, {ID: "turn-2", Status: "completed"}}}, Items: []Item{
		{ID: "u1", Metadata: map[string]any{"turnId": "turn-1"}},
		{ID: "a1", Metadata: map[string]any{"turnId": "turn-1"}},
		{ID: "u2", Metadata: map[string]any{"turnId": "turn-2"}},
		{ID: "a2", Metadata: map[string]any{"turnId": "turn-2"}},
	}}
	if err := store.Save(source); err != nil {
		t.Fatalf("Save() error = %v", err)
	}
	forked, err := store.Fork("source", ForkOptions{NewID: "fork", Mode: ForkAll, BeforeTurnID: "turn-2"})
	if err != nil {
		t.Fatalf("Fork(before turn) error = %v", err)
	}
	if got := itemIDs(forked.Items); !reflect.DeepEqual(got, []string{"u1", "a1"}) {
		t.Fatalf("fork items = %v", got)
	}
	loaded, err := store.Read("source", true, true)
	if err != nil {
		t.Fatalf("Read(source) = %v", err)
	}
	if got := itemIDs(loaded.Items); !reflect.DeepEqual(got, []string{"u1", "a1", "u2", "a2"}) {
		t.Fatalf("source mutated = %v", got)
	}
	if _, err := store.Fork("source", ForkOptions{NewID: "missing", BeforeTurnID: "turn-missing"}); !errors.Is(err, ErrInvalidThreadID) || !strings.Contains(err.Error(), "beforeTurnId 'turn-missing' was not found") {
		t.Fatalf("missing error = %v", err)
	}
	if err := store.Save(&Record{ID: "legacy-before", Items: []Item{{ID: "legacy-item"}}}); err != nil {
		t.Fatalf("Save(legacy-before) error = %v", err)
	}
	if _, err := store.Fork("legacy-before", ForkOptions{NewID: "legacy-before-fork", BeforeTurnID: "turn-1"}); !errors.Is(err, ErrInvalidThreadID) || !strings.Contains(err.Error(), "beforeTurnId 'turn-1' is not a persisted canonical turn in the source thread") {
		t.Fatalf("synthetic before turn error = %v, want ErrInvalidThreadID", err)
	}
	if _, err := store.Fork("source", ForkOptions{NewID: "both", LastTurnID: "turn-1", BeforeTurnID: "turn-2"}); !errors.Is(err, ErrInvalidThreadID) || !strings.Contains(err.Error(), "cannot be combined") {
		t.Fatalf("mutual exclusion error = %v", err)
	}
}

func TestStoreForkClonesStructuredItemFields(t *testing.T) {
	store := NewStore(t.TempDir())
	detail := "high"
	if err := store.Save(&Record{
		ID: "source",
		Items: []Item{{
			ID:      "item-1",
			Type:    "message",
			Content: []ContentPart{{Type: "input_text", Text: "hello", Detail: &detail}},
			Data:    map[string]any{"text": "hello"},
			Raw:     json.RawMessage(`{"type":"message"}`),
		}},
	}); err != nil {
		t.Fatalf("Save() error = %v", err)
	}
	forked, err := store.Fork("source", ForkOptions{NewID: "fork", Mode: ForkAll})
	if err != nil {
		t.Fatalf("Fork() error = %v", err)
	}
	forked.Items[0].Content[0].Text = "mutated"
	forked.Items[0].Data["text"] = "mutated"
	forked.Items[0].Raw[0] = '['
	source, err := store.Read("source", true, true)
	if err != nil {
		t.Fatalf("Read(source) error = %v", err)
	}
	if source.Items[0].Content[0].Text != "hello" || source.Items[0].Data["text"] != "hello" || string(source.Items[0].Raw[:1]) != "{" {
		t.Fatalf("source item was mutated: %#v", source.Items[0])
	}
}

func TestStoreForkClonesMetadataRawFields(t *testing.T) {
	store := NewStore(t.TempDir())
	if err := store.Save(&Record{
		ID: "source",
		Metadata: Metadata{
			DynamicTools:            []json.RawMessage{json.RawMessage(`{"name":"demo"}`)},
			SelectedCapabilityRoots: []json.RawMessage{json.RawMessage(`{"id":"cap-root"}`)},
			ContextWindow:           json.RawMessage(`{"window_id":"window-1"}`),
			TurnContext:             json.RawMessage(`{"turn_id":"turn-1"}`),
			WorldState:              json.RawMessage(`{"full":true}`),
		},
	}); err != nil {
		t.Fatalf("Save() error = %v", err)
	}
	forked, err := store.Fork("source", ForkOptions{NewID: "fork", Mode: ForkAll})
	if err != nil {
		t.Fatalf("Fork() error = %v", err)
	}
	forked.Metadata.DynamicTools[0][0] = '['
	forked.Metadata.SelectedCapabilityRoots[0][0] = '['
	forked.Metadata.ContextWindow[0] = '['
	forked.Metadata.TurnContext[0] = '['
	forked.Metadata.WorldState[0] = '['

	source, err := store.Read("source", true, true)
	if err != nil {
		t.Fatalf("Read(source) error = %v", err)
	}
	if string(source.Metadata.DynamicTools[0][:1]) != "{" || string(source.Metadata.SelectedCapabilityRoots[0][:1]) != "{" || string(source.Metadata.ContextWindow[:1]) != "{" || string(source.Metadata.TurnContext[:1]) != "{" || string(source.Metadata.WorldState[:1]) != "{" {
		t.Fatalf("source metadata raw fields were mutated: %#v", source.Metadata)
	}
}

func TestStoreDeleteRemovesThread(t *testing.T) {
	dir := t.TempDir()
	store := NewStore(dir)
	if err := store.Save(&Record{ID: "thread-1"}); err != nil {
		t.Fatalf("Save() error = %v", err)
	}
	if err := store.Delete("thread-1"); err != nil {
		t.Fatalf("Delete() error = %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "thread-1.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stat deleted file error = %v, want not exist", err)
	}
	if err := store.Delete("thread-1"); !errors.Is(err, ErrThreadNotFound) {
		t.Fatalf("Delete(missing) error = %v, want ErrThreadNotFound", err)
	}
}

func TestStoreRejectsPathTraversalIDs(t *testing.T) {
	store := NewStore(t.TempDir())
	for _, id := range []ThreadID{"", "../x", "..", "a/b", `a\b`, "a:b"} {
		if err := store.Save(&Record{ID: id}); !errors.Is(err, ErrInvalidThreadID) {
			t.Fatalf("Save(%q) error = %v, want ErrInvalidThreadID", id, err)
		}
	}
}

func fixedTime() time.Time {
	return time.Date(2026, 6, 29, 1, 2, 3, 0, time.UTC)
}

func ids(records []Record) []ThreadID {
	out := make([]ThreadID, len(records))
	for i := range records {
		out[i] = records[i].ID
	}
	return out
}

func itemIDs(items []Item) []string {
	out := make([]string, len(items))
	for i := range items {
		out[i] = items[i].ID
	}
	return out
}

func sameIDs(left []ThreadID, right []ThreadID) bool {
	if len(left) != len(right) {
		return false
	}
	seen := make(map[ThreadID]int, len(left))
	for _, id := range left {
		seen[id]++
	}
	for _, id := range right {
		if seen[id] == 0 {
			return false
		}
		seen[id]--
	}
	return true
}

func TestStoreCustomSectionsAppearanceLifecycle(t *testing.T) {
	root := t.TempDir()
	store := NewStore(root)
	icon := "work"
	color := "#ff0000"
	section, err := store.CreateSection("Work", &ThreadSectionAppearance{Icon: &icon, Color: &color})
	if err != nil {
		t.Fatalf("CreateSection() error = %v", err)
	}
	if section.Appearance == nil || section.Appearance.Icon == nil || *section.Appearance.Icon != icon || *section.Appearance.Color != color {
		t.Fatalf("created appearance = %#v", section.Appearance)
	}
	sections, _, err := store.ListSections("", 10)
	if err != nil || len(sections) != 2 || sections[1].ID != section.ID {
		t.Fatalf("ListSections() = %#v, %v; want pinned + custom", sections, err)
	}
	// Persistence across restart (new Store instance on same root).
	reopened := NewStore(root)
	sections, _, err = reopened.ListSections("", 10)
	if err != nil || len(sections) != 2 || sections[1].Appearance == nil || *sections[1].Appearance.Icon != icon {
		t.Fatalf("reopened ListSections() = %#v, %v", sections, err)
	}
	// Update replaces appearance when set.
	newColor := "#00ff00"
	updated, err := reopened.UpdateSection(section.ID, "Work v2", &ThreadSectionAppearance{Color: &newColor}, true)
	if err != nil {
		t.Fatalf("UpdateSection() error = %v", err)
	}
	if updated.Name != "Work v2" || updated.Appearance == nil || updated.Appearance.Icon != nil || *updated.Appearance.Color != newColor {
		t.Fatalf("updated = %#v", updated)
	}
	// Omitted appearance is preserved.
	kept, err := reopened.UpdateSection(section.ID, "Work v3", nil, false)
	if err != nil {
		t.Fatalf("UpdateSection(omit) error = %v", err)
	}
	if kept.Appearance == nil || *kept.Appearance.Color != newColor {
		t.Fatalf("omitted appearance should be preserved: %#v", kept.Appearance)
	}
	// Null clears appearance.
	cleared, err := reopened.UpdateSection(section.ID, "Work v4", nil, true)
	if err != nil {
		t.Fatalf("UpdateSection(clear) error = %v", err)
	}
	if cleared.Appearance != nil {
		t.Fatalf("null appearance should clear: %#v", cleared.Appearance)
	}
	// 64-byte limit enforced.
	long := strings.Repeat("x", 65)
	if _, err := reopened.CreateSection("Bad", &ThreadSectionAppearance{Icon: &long}); err == nil {
		t.Fatal("expected 64-byte icon rejection")
	}
	if _, err := reopened.UpdateSection(section.ID, "Bad", &ThreadSectionAppearance{Color: &long}, true); err == nil {
		t.Fatal("expected 64-byte color rejection")
	}
	// Delete removes the section.
	if err := reopened.DeleteSection(section.ID); err != nil {
		t.Fatalf("DeleteSection() error = %v", err)
	}
	if err := reopened.DeleteSection(section.ID); !errors.Is(err, ErrThreadSectionMissing) {
		t.Fatalf("second DeleteSection() = %v, want ErrThreadSectionMissing", err)
	}
	if err := reopened.DeleteSection(PinnedThreadSectionID); err == nil {
		t.Fatal("expected pinned section delete rejection")
	}
}

func TestCloneMetadataDeepCopiesDaybreakEnabled(t *testing.T) {
	enabled := true
	original := Metadata{DaybreakEnabled: &enabled}
	cloned := cloneMetadata(original)
	*cloned.DaybreakEnabled = false
	if original.DaybreakEnabled == nil || !*original.DaybreakEnabled {
		t.Fatalf("original DaybreakEnabled = %#v, want true", original.DaybreakEnabled)
	}
}

func TestListRecordsSearchIgnoresUserRipgrepConfigLikeRust(t *testing.T) {
	config := t.TempDir() + string(filepath.Separator) + "ripgreprc"
	if err := os.WriteFile(config, []byte("--max-filesize=1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("RIPGREP_CONFIG_PATH", config)
	records := []Record{{
		ID: "thread-search", Title: "Unrelated title",
		Items: []Item{{Type: "message", Role: "user", Text: "needle survives user ripgrep settings"}},
	}}
	page, err := ListRecords(records, ListOptions{Search: "needle", PageSize: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Records) != 1 || page.Records[0].ID != "thread-search" {
		t.Fatalf("native search records = %#v", page.Records)
	}
}
