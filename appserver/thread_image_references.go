package appserver

// Deferred history images (Rust #66785). A list response can replace eligible
// inline images with references so clients page through turn summaries without
// carrying image payloads, then fetch one image at a time with
// thread/images/read. Stored items keep their original inline form: projections
// copy the item and only mark the reference that the wire form should carry.

import (
	"fmt"
	"strings"

	"codex_go/utils"
)

// threadInlineImageBody mirrors Rust's image_body: only a non-empty base64
// image data URL is deferrable.
func threadInlineImageBody(url string) (string, bool) {
	payload, ok := utils.ParseBase64ImageDataURL(url)
	if !ok || payload == "" {
		return "", false
	}
	return payload, true
}

// threadGeneratedImageBody mirrors Rust's generated_body: a generated image is
// either an inline image data URL or a bare base64 payload.
func threadGeneratedImageBody(result string) (string, bool) {
	if strings.Contains(result, ":") {
		return threadInlineImageBody(result)
	}
	if result == "" {
		return "", false
	}
	return result, true
}

// threadUserInputSourceKey mirrors Rust's InputWithAttachmentIndex::source_key:
// the key combines the client message ID with the zero-based image position.
func threadUserInputSourceKey(clientID *string, attachmentIndex int) *string {
	if clientID == nil || *clientID == "" {
		return nil
	}
	key := fmt.Sprintf("%s:%d", *clientID, attachmentIndex)
	return &key
}

// threadImageRef builds one reference. Dimensions come from a bounded header
// decode and stay null when the payload has no readable header.
func threadImageRef(turnID string, itemID string, index int, encoded string, sourceKey *string) *ThreadImageRef {
	ref := &ThreadImageRef{
		TurnID:    turnID,
		ItemID:    itemID,
		Index:     uint32(index),
		SourceKey: sourceKey,
	}
	if width, height, ok := utils.EncodedInlineImageDimensions(encoded); ok {
		ref.Width = &width
		ref.Height = &height
	}
	return ref
}

// threadItemMayHaveInlineImage is Rust's may_have_inline_image: a cheap check
// that avoids decoding dimensions for items with nothing to defer.
func threadItemMayHaveInlineImage(item *ThreadItem) bool {
	if item == nil {
		return false
	}
	switch threadItemWireType(item) {
	case "userMessage":
		for _, entry := range threadItemUserInputContentInline(item) {
			if _, ok := threadInlineImageBody(stringFromMap(entry, "url")); ok {
				return true
			}
		}
		return false
	case "imageGeneration":
		// Checking a bare base64 payload can scan the whole result, so only the
		// presence of an inline result is checked here.
		return threadItemStringFromData(item.Data, "fileId", "file_id") == "" &&
			threadItemStringFromData(item.Data, "result") != ""
	default:
		return false
	}
}

// threadProjectItemImageRefs mirrors Rust's project_item: eligible inline images
// become list-only references and everything else stays as stored.
func threadProjectItemImageRefs(turnID string, item ThreadItem) ThreadItem {
	switch threadItemWireType(&item) {
	case "userMessage":
		content := threadItemUserInputContentInline(&item)
		clientID := threadItemStringPtrFromData(item.Data, "clientId", "client_id")
		refs := make(map[int]*ThreadImageRef)
		attachmentIndex := 0
		for index, entry := range content {
			entryType := stringFromMap(entry, "type")
			if entryType != "image" && entryType != "localImage" {
				continue
			}
			// File IDs, local paths and remote URLs keep their attachment slot
			// but stay inline.
			if entryType == "image" && stringFromMap(entry, "fileId") == "" {
				if payload, ok := threadInlineImageBody(stringFromMap(entry, "url")); ok {
					refs[index] = threadImageRef(turnID, item.ID, index, payload, threadUserInputSourceKey(clientID, attachmentIndex))
				}
			}
			attachmentIndex++
		}
		if len(refs) == 0 {
			return item
		}
		projected := item
		projected.imageRefs = refs
		return projected
	case "imageGeneration":
		if threadItemStringFromData(item.Data, "fileId", "file_id") != "" {
			return item
		}
		payload, ok := threadGeneratedImageBody(threadItemStringFromData(item.Data, "result"))
		if !ok {
			return item
		}
		projected := item
		projected.generatedImageRef = threadImageRef(turnID, item.ID, 0, payload, nil)
		return projected
	default:
		return item
	}
}

// threadItemsHaveInlineImages reports whether any entry on the page can be
// deferred, so a page without images serializes exactly as before.
func threadItemsHaveInlineImages(entries []ThreadItemEntry) bool {
	for i := range entries {
		if threadItemMayHaveInlineImage(&entries[i].Item) {
			return true
		}
	}
	return false
}

// threadProjectEntriesImageRefs projects a page of entries without touching
// the stored items.
func threadProjectEntriesImageRefs(entries []ThreadItemEntry) []ThreadItemEntry {
	projected := make([]ThreadItemEntry, 0, len(entries))
	for _, entry := range entries {
		entry.Item = threadProjectItemImageRefs(entry.TurnID, entry.Item)
		projected = append(projected, entry)
	}
	return projected
}

// threadProjectItemsPageImageRefs mirrors Rust's project_items.
func threadProjectItemsPageImageRefs(page *ThreadItemsListResponse) *ThreadItemsListResponse {
	if page == nil {
		return page
	}
	projected := *page
	projected.Data = threadProjectEntriesImageRefs(page.Data)
	return &projected
}

// threadTurnsHaveInlineImages reports whether any summary turn item can be
// deferred.
func threadTurnsHaveInlineImages(turns []Turn) bool {
	for i := range turns {
		for j := range turns[i].Items {
			if threadItemMayHaveInlineImage(&turns[i].Items[j]) {
				return true
			}
		}
	}
	return false
}

// threadProjectTurnsPageImageRefs mirrors Rust's project_summaries.
func threadProjectTurnsPageImageRefs(page *TurnsPage) *TurnsPage {
	if page == nil {
		return page
	}
	projected := *page
	projected.Data = make([]Turn, 0, len(page.Data))
	for _, turn := range page.Data {
		items := make([]ThreadItem, 0, len(turn.Items))
		for _, item := range turn.Items {
			items = append(items, threadProjectItemImageRefs(turn.ID, item))
		}
		turn.Items = items
		projected.Data = append(projected.Data, turn)
	}
	return &projected
}

// canDeferThreadImages mirrors Rust's can_defer_images: every deferred read
// reloads the containing SQLite item, so images stay inline on NFS and whenever
// the filesystem type cannot be determined.
func (r *Router) canDeferThreadImages() bool {
	if r == nil || r.state == nil {
		return false
	}
	nfs, err := r.state.SQLite().IsNFS()
	return err == nil && !nfs
}

// deferThreadItemsImages replaces inline images on an opted-in item page
// (Rust #66785 thread/items/list).
func (r *Router) deferThreadItemsImages(params *ThreadItemsListParams, page *ThreadItemsListResponse) *ThreadItemsListResponse {
	if params == nil || !params.DeferImages || page == nil {
		return page
	}
	if !threadItemsHaveInlineImages(page.Data) || !r.canDeferThreadImages() {
		return page
	}
	return threadProjectItemsPageImageRefs(page)
}

// deferThreadItemsReadImages replaces inline images on an opted-in
// thread/items/read page (Rust #67260), matching the deferred form the same
// items take on a turn-scoped list.
func (r *Router) deferThreadItemsReadImages(params *ThreadItemsReadParams, page *ThreadItemsReadResponse) *ThreadItemsReadResponse {
	if params == nil || !params.DeferImages || page == nil {
		return page
	}
	if !threadItemsHaveInlineImages(page.Data) || !r.canDeferThreadImages() {
		return page
	}
	projected := *page
	projected.Data = threadProjectEntriesImageRefs(page.Data)
	return &projected
}

// deferThreadTurnsImages replaces inline images on an opted-in summary turn
// page. Full-item views keep their inline images (Rust #66785
// thread/turns/list).
func (r *Router) deferThreadTurnsImages(params *ThreadTurnsListParams, page *TurnsPage) *TurnsPage {
	if params == nil || !params.DeferImages || page == nil {
		return page
	}
	itemsView := params.ItemsView
	if itemsView == "" {
		itemsView = TurnItemsSummary
	}
	if itemsView != TurnItemsSummary {
		return page
	}
	if !threadTurnsHaveInlineImages(page.Data) || !r.canDeferThreadImages() {
		return page
	}
	return threadProjectTurnsPageImageRefs(page)
}

// threadImageReadFromEntries resolves a read against a freshly read items page:
// the requested item must exist under the requested turn, and its image must
// still be inline and match the requested index and source key.
func threadImageReadFromEntries(params *ThreadImageReadParams, entries []ThreadItemEntry) (*ThreadImageReadResponse, error) {
	for i := range entries {
		entry := entries[i]
		if entry.TurnID != params.TurnID || entry.Item.ID != params.ItemID {
			continue
		}
		image, ok := threadReadImage(entry.Item, *params.Index, params.SourceKey)
		if !ok {
			break
		}
		return image, nil
	}
	return nil, jsonRPCInvalidRequest("image is unavailable")
}

// threadReadImage mirrors Rust's read_image: index counts every content entry,
// and a supplied source key must identify the stored message's image.
func threadReadImage(item ThreadItem, index int, sourceKey *string) (*ThreadImageReadResponse, bool) {
	switch threadItemWireType(&item) {
	case "userMessage":
		content := threadItemUserInputContentInline(&item)
		if index < 0 || index >= len(content) {
			return nil, false
		}
		attachmentIndex := 0
		for position, entry := range content {
			entryType := stringFromMap(entry, "type")
			isImage := entryType == "image" || entryType == "localImage"
			if position == index {
				if entryType != "image" || stringFromMap(entry, "fileId") != "" {
					return nil, false
				}
				clientID := threadItemStringPtrFromData(item.Data, "clientId", "client_id")
				expected := threadUserInputSourceKey(clientID, attachmentIndex)
				if sourceKey != nil && (expected == nil || *sourceKey != *expected) {
					return nil, false
				}
				url := stringFromMap(entry, "url")
				if _, ok := threadInlineImageBody(url); !ok {
					return nil, false
				}
				return &ThreadImageReadResponse{URL: &url}, true
			}
			if isImage {
				attachmentIndex++
			}
		}
		return nil, false
	case "imageGeneration":
		if index != 0 || sourceKey != nil {
			return nil, false
		}
		if threadItemStringFromData(item.Data, "fileId", "file_id") != "" {
			return nil, false
		}
		result := threadItemStringFromData(item.Data, "result")
		if _, ok := threadGeneratedImageBody(result); !ok {
			return nil, false
		}
		return &ThreadImageReadResponse{Result: &result}, true
	default:
		return nil, false
	}
}
