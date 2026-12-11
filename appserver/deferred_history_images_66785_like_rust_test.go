package appserver

// Gate for Rust #66785: history lists can replace eligible inline images with
// references, and thread/images/read resolves one reference back to the inline
// url or result. Images stay inline by default, on full-item views, and when the
// SQLite filesystem type is unknown (NFS or an unreadable home).

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"strings"
	"testing"

	"codex_go/session"
	"codex_go/state"
)

func deferredImagePNGDataURL(t *testing.T, width int, height int) string {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, width, height))
	img.Set(0, 0, color.RGBA{R: 1, A: 255})
	var encoded bytes.Buffer
	if err := png.Encode(&encoded, img); err != nil {
		t.Fatalf("png.Encode() error = %v", err)
	}
	return "data:image/png;base64," + base64.StdEncoding.EncodeToString(encoded.Bytes())
}

// deferredImageUserItem stores a user message whose content the client sent as
// text, an uploaded file, and two inline uploads under client message id M1.
func deferredImageUserItem(t *testing.T) session.Item {
	t.Helper()
	return session.Item{
		ID:   "I1",
		Type: "message",
		Role: "user",
		Data: map[string]any{"clientId": "M1", "turn_id": "T1"},
		Content: []session.ContentPart{
			{Type: "input_text", Text: "hi"},
			{Type: "input_image", FileID: "file_1"},
			{Type: "image", ImageURL: deferredImagePNGDataURL(t, 3, 2)},
			{Type: "image", ImageURL: deferredImagePNGDataURL(t, 5, 7)},
		},
	}
}

func TestThreadItemsListDefersInlineImagesOnlyWhenEligibleLikeRust(t *testing.T) {
	item := BuildThreadItem(deferredImageUserItem(t))
	page := &ThreadItemsListResponse{Data: []ThreadItemEntry{{TurnID: "T1", Item: item}}}

	// The filesystem type is unknown without a state runtime, so Rust keeps
	// images inline.
	if got := (&Router{}).deferThreadItemsImages(&ThreadItemsListParams{ThreadID: "thread", DeferImages: true}, page); &got.Data[0].Item != &page.Data[0].Item {
		t.Fatalf("unknown filesystem deferred inline images")
	}

	// Omitting the flag keeps the usual inline response.
	probed := &Router{state: deferredImageStateRuntime(t)}
	inline := probed.deferThreadItemsImages(&ThreadItemsListParams{ThreadID: "thread"}, page)
	if len(inline.Data[0].Item.imageRefs) != 0 || inline.Data[0].Item.generatedImageRef != nil {
		t.Fatalf("list without deferImages deferred images: %#v", inline.Data[0].Item)
	}

	deferred := probed.deferThreadItemsImages(&ThreadItemsListParams{ThreadID: "thread", DeferImages: true}, page)
	if len(deferred.Data[0].Item.imageRefs) != 2 {
		t.Fatalf("deferred image refs = %#v, want the two inline uploads", deferred.Data[0].Item.imageRefs)
	}
	if _, ok := deferred.Data[0].Item.imageRefs[1]; ok {
		t.Fatalf("uploaded file reference was deferred: %#v", deferred.Data[0].Item.imageRefs)
	}
	if len(page.Data[0].Item.imageRefs) != 0 {
		t.Fatalf("deferral mutated the source item: %#v", page.Data[0].Item.imageRefs)
	}
}

func deferredImageStateRuntime(t *testing.T) *state.StateRuntime {
	t.Helper()
	config, err := state.NewSqliteConfig(t.TempDir())
	if err != nil {
		t.Fatalf("state.NewSqliteConfig() error = %v", err)
	}
	runtime, err := state.InitStateRuntime(context.Background(), config, "openai")
	if err != nil {
		t.Fatalf("state.InitStateRuntime() error = %v", err)
	}
	t.Cleanup(func() { _ = runtime.Close() })
	return runtime
}

func TestDeferredHistoryImageWireShapeMatchesRustLikeRust(t *testing.T) {
	item := BuildThreadItem(deferredImageUserItem(t))
	projected := threadProjectItemImageRefs("T1", item)
	encoded, err := json.Marshal(&projected)
	if err != nil {
		t.Fatalf("Marshal(projected item) error = %v", err)
	}
	if strings.Contains(string(encoded), "data:image/png;base64,") {
		t.Fatalf("projected item still carries inline image data: %s", encoded)
	}
	var decoded struct {
		Content []map[string]any `json:"content"`
	}
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatalf("Unmarshal(projected item) error = %v", err)
	}
	if len(decoded.Content) != 4 {
		t.Fatalf("projected content = %#v", decoded.Content)
	}
	if decoded.Content[1]["fileId"] != "file_1" {
		t.Fatalf("file reference changed: %#v", decoded.Content[1])
	}
	for index, wantSourceKey := range map[int]string{2: "M1:1", 3: "M1:2"} {
		entry := decoded.Content[index]
		if entry["type"] != "image" {
			t.Fatalf("content[%d] type = %#v", index, entry["type"])
		}
		if _, ok := entry["url"]; ok {
			t.Fatalf("content[%d] kept its inline url: %#v", index, entry)
		}
		if value, ok := entry["detail"]; !ok || value != nil {
			t.Fatalf("content[%d] detail = %#v, want an explicit null like Rust", index, value)
		}
		ref, ok := entry["imageRef"].(map[string]any)
		if !ok {
			t.Fatalf("content[%d] imageRef = %#v", index, entry["imageRef"])
		}
		if ref["turnId"] != "T1" || ref["itemId"] != "I1" {
			t.Fatalf("content[%d] imageRef ids = %#v", index, ref)
		}
		if ref["index"] != float64(index) {
			t.Fatalf("content[%d] imageRef index = %#v", index, ref["index"])
		}
		if ref["sourceKey"] != wantSourceKey {
			t.Fatalf("content[%d] imageRef sourceKey = %#v, want %q", index, ref["sourceKey"], wantSourceKey)
		}
	}
	first := decoded.Content[2]["imageRef"].(map[string]any)
	if first["width"] != float64(3) || first["height"] != float64(2) {
		t.Fatalf("imageRef dimensions = %#v, want 3x2", first)
	}
	second := decoded.Content[3]["imageRef"].(map[string]any)
	if second["width"] != float64(5) || second["height"] != float64(7) {
		t.Fatalf("imageRef dimensions = %#v, want 5x7", second)
	}
}

func TestDeferredGeneratedImageWireShapeMatchesRustLikeRust(t *testing.T) {
	stored := session.Item{
		ID:     "G1",
		Type:   "imageGeneration",
		Status: "completed",
		Data: map[string]any{
			"turn_id": "T1",
			"status":  "completed",
			"result":  deferredImagePNGDataURL(t, 4, 6),
		},
	}
	item := BuildThreadItem(stored)
	if ref := item.generatedImageRef; ref != nil {
		t.Fatalf("unprojected item carries a reference: %#v", ref)
	}
	projected := threadProjectItemImageRefs("T1", item)
	if projected.generatedImageRef == nil {
		t.Fatalf("generated image was not deferred")
	}
	encoded, err := json.Marshal(&projected)
	if err != nil {
		t.Fatalf("Marshal(projected generation) error = %v", err)
	}
	if strings.Contains(string(encoded), "base64") || strings.Contains(string(encoded), `"result"`) {
		t.Fatalf("projected generation still carries its result: %s", encoded)
	}
	var decoded map[string]any
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatalf("Unmarshal(projected generation) error = %v", err)
	}
	ref, ok := decoded["imageRef"].(map[string]any)
	if !ok {
		t.Fatalf("projected generation imageRef = %#v", decoded["imageRef"])
	}
	if ref["index"] != float64(0) || ref["sourceKey"] != nil {
		t.Fatalf("generated imageRef = %#v, want index 0 and a null source key", ref)
	}
	if ref["width"] != float64(4) || ref["height"] != float64(6) {
		t.Fatalf("generated imageRef dimensions = %#v, want 4x6", ref)
	}

	// A file-backed generation has no inline payload to defer, and a stored item
	// with no inline result stays as it is.
	fileBacked := BuildThreadItem(session.Item{ID: "G2", Type: "imageGeneration", Data: map[string]any{"turn_id": "T1", "fileId": "file_9"}})
	if threadProjectItemImageRefs("T1", fileBacked).generatedImageRef != nil {
		t.Fatalf("file-backed generation was deferred")
	}
	empty := BuildThreadItem(session.Item{ID: "G3", Type: "imageGeneration", Data: map[string]any{"turn_id": "T1"}})
	if threadProjectItemImageRefs("T1", empty).generatedImageRef != nil {
		t.Fatalf("generation without a result was deferred")
	}
}

func TestThreadImagesReadResolvesDeferredImagesLikeRust(t *testing.T) {
	record := &session.Record{ID: "thread", Items: []session.Item{deferredImageUserItem(t)}}
	items, err := BuildItemsReadResponse(record, &ThreadItemsReadParams{ThreadID: "thread", TurnID: "T1", ItemIDs: []string{"I1"}})
	if err != nil {
		t.Fatalf("BuildItemsReadResponse() error = %v", err)
	}
	if len(items.Data) != 1 {
		t.Fatalf("thread/items/read data = %#v", items.Data)
	}

	key := "M1:1"
	image, err := threadImageReadFromEntries(&ThreadImageReadParams{ThreadID: "thread", TurnID: "T1", ItemID: "I1", Index: intPtr(2), SourceKey: &key}, items.Data)
	if err != nil {
		t.Fatalf("image read with source key error = %v", err)
	}
	encoded, err := json.Marshal(image)
	if err != nil {
		t.Fatalf("Marshal(image) error = %v", err)
	}
	if !strings.HasPrefix(string(encoded), `{"url":"data:image/png;base64,`) {
		t.Fatalf("upload image read = %s", encoded)
	}
	if _, err := threadImageReadFromEntries(&ThreadImageReadParams{ThreadID: "thread", TurnID: "T1", ItemID: "I1", Index: intPtr(2)}, items.Data); err != nil {
		t.Fatalf("image read without source key error = %v", err)
	}

	wrongKey := "M1:0"
	if _, err := threadImageReadFromEntries(&ThreadImageReadParams{ThreadID: "thread", TurnID: "T1", ItemID: "I1", Index: intPtr(2), SourceKey: &wrongKey}, items.Data); err == nil {
		t.Fatalf("image read accepted a mismatched source key")
	}
	if _, err := threadImageReadFromEntries(&ThreadImageReadParams{ThreadID: "thread", TurnID: "T1", ItemID: "I1", Index: intPtr(1)}, items.Data); err == nil {
		t.Fatalf("image read resolved an uploaded file reference")
	}
	if _, err := threadImageReadFromEntries(&ThreadImageReadParams{ThreadID: "thread", TurnID: "T1", ItemID: "I1", Index: intPtr(0)}, items.Data); err == nil {
		t.Fatalf("image read resolved a text entry")
	}
	if _, err := threadImageReadFromEntries(&ThreadImageReadParams{ThreadID: "thread", TurnID: "T1", ItemID: "I1", Index: intPtr(9)}, items.Data); err == nil {
		t.Fatalf("image read resolved an out-of-range index")
	}
	if _, err := threadImageReadFromEntries(&ThreadImageReadParams{ThreadID: "thread", TurnID: "T1", ItemID: "missing", Index: intPtr(2)}, items.Data); err == nil {
		t.Fatalf("image read resolved a missing item")
	}

	generated := &session.Record{ID: "thread", Items: []session.Item{{
		ID:   "G1",
		Type: "imageGeneration",
		Data: map[string]any{"turn_id": "T1", "status": "completed", "result": deferredImagePNGDataURL(t, 4, 6)},
	}}}
	generationItems, err := BuildItemsReadResponse(generated, &ThreadItemsReadParams{ThreadID: "thread", TurnID: "T1", ItemIDs: []string{"G1"}})
	if err != nil {
		t.Fatalf("BuildItemsReadResponse(generation) error = %v", err)
	}
	generationImage, err := threadImageReadFromEntries(&ThreadImageReadParams{ThreadID: "thread", TurnID: "T1", ItemID: "G1", Index: intPtr(0)}, generationItems.Data)
	if err != nil {
		t.Fatalf("generated image read error = %v", err)
	}
	encoded, err = json.Marshal(generationImage)
	if err != nil {
		t.Fatalf("Marshal(generated image) error = %v", err)
	}
	if !strings.HasPrefix(string(encoded), `{"result":"data:image/png;base64,`) {
		t.Fatalf("generated image read = %s", encoded)
	}
	if _, err := threadImageReadFromEntries(&ThreadImageReadParams{ThreadID: "thread", TurnID: "T1", ItemID: "G1", Index: intPtr(0), SourceKey: &key}, generationItems.Data); err == nil {
		t.Fatalf("generated image read accepted a source key")
	}
	if _, err := threadImageReadFromEntries(&ThreadImageReadParams{ThreadID: "thread", TurnID: "T1", ItemID: "G1", Index: intPtr(1)}, generationItems.Data); err == nil {
		t.Fatalf("generated image read accepted index 1")
	}
}

func TestThreadImagesReadParamsRequireContentIndexLikeRust(t *testing.T) {
	base := ThreadImageReadParams{ThreadID: "thread", TurnID: "T1", ItemID: "I1", Index: intPtr(0)}
	if err := base.Validate(); err != nil {
		t.Fatalf("Validate() error = %v", err)
	}
	for name, params := range map[string]ThreadImageReadParams{
		"missing threadId": {TurnID: "T1", ItemID: "I1", Index: intPtr(0)},
		"missing turnId":   {ThreadID: "thread", ItemID: "I1", Index: intPtr(0)},
		"missing itemId":   {ThreadID: "thread", TurnID: "T1", Index: intPtr(0)},
		"missing index":    {ThreadID: "thread", TurnID: "T1", ItemID: "I1"},
		"negative index":   {ThreadID: "thread", TurnID: "T1", ItemID: "I1", Index: intPtr(-1)},
	} {
		if err := params.Validate(); err == nil {
			t.Fatalf("%s validated", name)
		}
	}
}

func TestDeferredHistoryImageFieldsRequireExperimentalLikeRust(t *testing.T) {
	for raw, want := range map[string]string{
		`{"threadId":"thread","deferImages":true}`:                                         "thread/items/list.deferImages",
		`{"threadId":"thread","deferImages":false}`:                                        "",
		`{"threadId":"thread"}`:                                                            "",
		`{"threadId":"thread","deferImages":true,"limit":1}`:                               "thread/items/list.deferImages",
		`{"threadId":"thread","deferOutput":{"commandExecution":true},"deferImages":true}`: "thread/items/list.deferOutput.commandExecution",
	} {
		request := &Request{Method: MethodThreadItemsList, Params: json.RawMessage(raw)}
		if got := experimentalAPIFieldReasonForRequest(request); got != want {
			t.Fatalf("items list reason for %s = %q, want %q", raw, got, want)
		}
	}
	for raw, want := range map[string]string{
		`{"threadId":"thread","deferImages":true}`:                        "thread/turns/list.deferImages",
		`{"threadId":"thread","deferImages":false,"itemsView":"summary"}`: "",
		`{"threadId":"thread","itemsView":"summary"}`:                     "",
	} {
		request := &Request{Method: MethodThreadTurnsList, Params: json.RawMessage(raw)}
		if got := experimentalAPIFieldReasonForRequest(request); got != want {
			t.Fatalf("turns list reason for %s = %q, want %q", raw, got, want)
		}
	}
	if !experimentalAPIMethod(MethodThreadImagesRead) {
		t.Fatalf("thread/images/read is not gated as experimental")
	}
}

func TestThreadTurnsListDefersSummaryItemsOnlyLikeRust(t *testing.T) {
	turn := Turn{ID: "T1", Status: TurnStatusCompleted, ItemsView: TurnItemsSummary, Items: []ThreadItem{BuildThreadItem(deferredImageUserItem(t))}}
	page := &TurnsPage{Data: []Turn{turn}}
	router := &Router{state: deferredImageStateRuntime(t)}

	full := router.deferThreadTurnsImages(&ThreadTurnsListParams{ThreadID: "thread", DeferImages: true, ItemsView: TurnItemsFull}, page)
	if len(full.Data[0].Items[0].imageRefs) != 0 {
		t.Fatalf("full item view deferred images: %#v", full.Data[0].Items[0].imageRefs)
	}
	summary := router.deferThreadTurnsImages(&ThreadTurnsListParams{ThreadID: "thread", DeferImages: true, ItemsView: TurnItemsSummary}, page)
	if len(summary.Data[0].Items[0].imageRefs) != 2 {
		t.Fatalf("summary turn refs = %#v, want two deferred uploads", summary.Data[0].Items[0].imageRefs)
	}
	if len(page.Data[0].Items[0].imageRefs) != 0 {
		t.Fatalf("turn deferral mutated the source page")
	}
}
