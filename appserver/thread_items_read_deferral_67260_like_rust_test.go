package appserver

// Gate for Rust #67260: thread/items/read accepts the same deferImages and
// deferOutput options as a turn-scoped item list, so a resuming client can read
// selected items without their inline image and command output payloads and
// fetch what it needs afterwards.

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"codex_go/session"
)

// threadItemsReadDeferralCommand is a completed command on turn T1 with saved
// output the read can defer.
func threadItemsReadDeferralCommand() session.Item {
	item := outputDeferralCommandItem("C1", CommandExecutionCompleted, int64(0), "command output")
	item.Data["turn_id"] = "T1"
	return item
}

// threadItemsReadDeferralRouter stores one thread whose first turn holds an
// inline-image user message and a completed command, so a read can defer both
// payload kinds. A state runtime is only attached when the test needs the
// filesystem probe that gates image deferral.
func threadItemsReadDeferralRouter(t *testing.T, withState bool) *Router {
	t.Helper()
	now := time.Now().UTC()
	record := &session.Record{
		ID:        "thread",
		SessionID: "thread",
		CreatedAt: now,
		UpdatedAt: now,
		RecencyAt: now,
		Metadata:  session.Metadata{CWD: t.TempDir(), Model: "gpt-5", ModelProvider: "openai"},
		Items: []session.Item{
			deferredImageUserItem(t),
			threadItemsReadDeferralCommand(),
		},
	}
	store := session.NewStore(t.TempDir())
	if err := store.Create(record); err != nil {
		t.Fatalf("Create() error = %v", err)
	}
	router := NewRouter(store)
	if withState {
		router.state = deferredImageStateRuntime(t)
	}
	return router
}

// TestThreadItemsReadDefersOutputLikeRust covers the by-id read accepting
// deferOutput: eligible command output is omitted and marked, while a read that
// omits the option still returns the saved payload.
func TestThreadItemsReadDefersOutputLikeRust(t *testing.T) {
	router := threadItemsReadDeferralRouter(t, false)

	full, err := router.threadItemsRead(&ThreadItemsReadParams{ThreadID: "thread", TurnID: "T1", ItemIDs: []string{"C1"}})
	if err != nil {
		t.Fatalf("thread/items/read error = %v", err)
	}
	if len(full.Data) != 1 || full.Data[0].OutputDeferred {
		t.Fatalf("read without deferOutput = %#v", full.Data)
	}
	if got := full.Data[0].Item.Data["aggregatedOutput"]; got != "command output" {
		t.Fatalf("read without deferOutput output = %#v", got)
	}

	deferred, err := router.threadItemsRead(&ThreadItemsReadParams{
		ThreadID: "thread", TurnID: "T1", ItemIDs: []string{"C1"},
		DeferOutput: &ThreadItemOutputDeferral{CommandExecution: true},
	})
	if err != nil {
		t.Fatalf("deferred thread/items/read error = %v", err)
	}
	if len(deferred.Data) != 1 || !deferred.Data[0].OutputDeferred {
		t.Fatalf("read with deferOutput = %#v", deferred.Data)
	}
	encoded, err := json.Marshal(&deferred.Data[0])
	if err != nil {
		t.Fatalf("Marshal(deferred entry) error = %v", err)
	}
	var wireMap map[string]any
	if err := json.Unmarshal(encoded, &wireMap); err != nil {
		t.Fatalf("Unmarshal(deferred entry) error = %v", err)
	}
	if deferredFlag, _ := wireMap["outputDeferred"].(bool); !deferredFlag {
		t.Fatalf("deferred entry wire form = %s", encoded)
	}
	if item, ok := wireMap["item"].(map[string]any); ok {
		if got, present := item["aggregatedOutput"]; present && got != nil {
			t.Fatalf("deferred entry still carried output: %s", encoded)
		}
	}
	stored, err := router.readThreadItemsPage(&ThreadItemsReadParams{ThreadID: "thread", TurnID: "T1", ItemIDs: []string{"C1"}})
	if err != nil {
		t.Fatalf("stored thread/items/read error = %v", err)
	}
	if got := stored.Data[0].Item.Data["aggregatedOutput"]; got != "command output" {
		t.Fatalf("stored history output mutated to %#v", got)
	}
	if _, err := deferred.Data[0].ResolveThreadItem(); err == nil {
		t.Fatal("ResolveThreadItem(deferred read entry) = nil error")
	}
}

// TestThreadItemsReadDefersImagesLikeRust covers the by-id read accepting
// deferImages: the selected items keep their stored order, inline uploads become
// references, and a reference resolves through thread/images/read.
func TestThreadItemsReadDefersImagesLikeRust(t *testing.T) {
	router := threadItemsReadDeferralRouter(t, false)
	items, err := router.threadItemsRead(&ThreadItemsReadParams{ThreadID: "thread", TurnID: "T1", ItemIDs: []string{"I1", "C1"}})
	if err != nil {
		t.Fatalf("thread/items/read error = %v", err)
	}
	if len(items.Data) != 2 || items.Data[0].Item.ID != "I1" || items.Data[1].Item.ID != "C1" {
		t.Fatalf("selected items = %#v, want stored order", items.Data)
	}

	params := &ThreadItemsReadParams{ThreadID: "thread", TurnID: "T1", ItemIDs: []string{"I1", "C1"}, DeferImages: true}
	// Without a state runtime the filesystem type is unknown, so Rust keeps the
	// images inline.
	if kept := router.deferThreadItemsReadImages(params, items); &kept.Data[0].Item != &items.Data[0].Item {
		t.Fatalf("unknown filesystem deferred inline images")
	}

	probed := threadItemsReadDeferralRouter(t, true)
	projected := probed.deferThreadItemsReadImages(params, items)
	if len(projected.Data[0].Item.imageRefs) != 2 {
		t.Fatalf("deferred image refs = %#v, want the two inline uploads", projected.Data[0].Item.imageRefs)
	}
	encoded, err := json.Marshal(&projected.Data[0])
	if err != nil {
		t.Fatalf("Marshal(deferred entry) error = %v", err)
	}
	if strings.Contains(string(encoded), "data:image/png;base64,") {
		t.Fatalf("deferred entry still carries inline image data: %s", encoded)
	}
	if len(items.Data[0].Item.imageRefs) != 0 {
		t.Fatalf("deferral mutated the source page: %#v", items.Data[0].Item.imageRefs)
	}

	// The reference resolves against a fresh, undeferred read of the same item,
	// which is what thread/images/read does server-side.
	ref := projected.Data[0].Item.imageRefs[2]
	if ref == nil {
		t.Fatalf("third content entry has no image ref: %#v", projected.Data[0].Item.imageRefs)
	}
	fresh, err := probed.threadItemsRead(&ThreadItemsReadParams{ThreadID: "thread", TurnID: "T1", ItemIDs: []string{"I1"}})
	if err != nil {
		t.Fatalf("fresh thread/items/read error = %v", err)
	}
	index := int(ref.Index)
	image, err := threadImageReadFromEntries(&ThreadImageReadParams{
		ThreadID: "thread", TurnID: "T1", ItemID: "I1", Index: &index, SourceKey: ref.SourceKey,
	}, fresh.Data)
	if err != nil {
		t.Fatalf("thread/images/read through a deferred ref error = %v", err)
	}
	if image.URL == nil || !strings.HasPrefix(*image.URL, "data:image/png;base64,") {
		t.Fatalf("resolved image = %#v, want the original inline upload", image)
	}
}

// TestThreadItemsReadDefersImagesAndOutputTogetherLikeRust checks the combined
// request: one read returns image references and deferred command output for the
// same selected items.
func TestThreadItemsReadDefersImagesAndOutputTogetherLikeRust(t *testing.T) {
	router := threadItemsReadDeferralRouter(t, true)
	params := &ThreadItemsReadParams{
		ThreadID: "thread", TurnID: "T1", ItemIDs: []string{"I1", "C1"},
		DeferImages: true,
		DeferOutput: &ThreadItemOutputDeferral{CommandExecution: true},
	}
	page, err := router.threadItemsRead(params)
	if err != nil {
		t.Fatalf("thread/items/read error = %v", err)
	}
	page = router.deferThreadItemsReadImages(params, page)
	if len(page.Data) != 2 {
		t.Fatalf("combined read data = %#v", page.Data)
	}
	if len(page.Data[0].Item.imageRefs) != 2 || page.Data[0].OutputDeferred {
		t.Fatalf("user message entry = %#v, want image refs and no output deferral", page.Data[0])
	}
	if !page.Data[1].OutputDeferred {
		t.Fatalf("command entry = %#v, want deferred output", page.Data[1])
	}
	encoded, err := json.Marshal(page)
	if err != nil {
		t.Fatalf("Marshal(page) error = %v", err)
	}
	if strings.Contains(string(encoded), "data:image/png;base64,") || strings.Contains(string(encoded), "command output") {
		t.Fatalf("combined read still carried deferred payloads: %s", encoded)
	}
}
