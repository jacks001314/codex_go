package appserver

import (
	"encoding/json"

	"codex_go/utils"
)

// Experimental per-turn metadata records derived from verified local history
// (Rust #65571 `app-server-protocol/src/protocol/v2/turn_metadata.rs`). Search
// occurrences and result links can span multiple entries for the same item, so
// one web-search item may produce more than one record; the singular query is
// carried only on the item's first record. Rust keeps the extraction and cache
// that consume these records behind `cfg(test)`, so Go models the wire records
// only.

// ThreadTurnSearchLink is one result link carried by a web-search record.
type ThreadTurnSearchLink struct {
	URL string `json:"url"`
	// Title is null when the stored item recorded no title.
	Title *string `json:"title"`
}

// ThreadTurnMetadataWebSearch is one web-search record page.
type ThreadTurnMetadataWebSearch struct {
	// Query is the search action's singular query, carried only on the item's
	// first record.
	Query *string `json:"query"`
	// Queries always serialize, even when empty.
	Queries []string `json:"queries"`
	// ViewedURL is set on the record that reports a visited URL.
	ViewedURL *string `json:"viewedUrl"`
	// Links always serialize, even when empty.
	Links []ThreadTurnSearchLink `json:"links"`
}

// ThreadTurnMetadataRecord is one record of a turn's metadata page. Rust tags
// the enum with `type` in camelCase, so a web-search record carries
// `"type":"webSearch"` beside the flattened record fields.
type ThreadTurnMetadataRecord struct {
	Type string `json:"type"`
	ThreadTurnMetadataWebSearch
	// Steer is set on a `steer` record: one steering input of a user message.
	Steer *ThreadTurnMetadataSteer
	// SteerInlineImage is set on a `steerInlineImage` record.
	SteerInlineImage *ThreadTurnMetadataSteerInlineImage
	// Attachment is set on an `attachment` record.
	Attachment *ThreadTurnMetadataAttachment
	// GeneratedImage is set on a `generatedImage` record.
	GeneratedImage *ThreadTurnMetadataGeneratedImage
}

// ThreadTurnMetadataSteer records one steering input together with its original
// content index, so clients can address the input it came from (Rust #66597).
type ThreadTurnMetadataSteer struct {
	ContentIndex int
	// ClientID repeats the client's message ID, carried only at index zero.
	ClientID *string
	// Input is the original input entry, unchanged.
	Input any
}

// ThreadTurnMetadataSteerInlineImage marks a data-URL image input. The record
// carries no preview bytes: clients pass ImageRef's coordinates to
// thread/images/read, and older records without a reference require reading the
// original input at ContentIndex (Rust #69723).
type ThreadTurnMetadataSteerInlineImage struct {
	// ImageRef carries the public coordinates of the inline image, when the
	// task supplied eligible IDs and the item is not part of a summary.
	ImageRef *ThreadImageRef
	// Detail is the image detail the client supplied, when it supplied one.
	Detail       *string
	ContentIndex int
	// ClientID repeats the client's message ID, carried only at index zero.
	ClientID *string
}

// ThreadTurnMetadataAttachment records an image path supplied with the opening
// prompt.
type ThreadTurnMetadataAttachment struct {
	Path string
}

// ThreadTurnMetadataGeneratedImage records one image generation's status and
// lookup details. The record deliberately carries neither the inline pixels nor
// the revised prompt text, keeping only whether that prompt asks for a panorama
// (Rust #66631).
type ThreadTurnMetadataGeneratedImage struct {
	// ImageRef carries the public coordinates of an inline generated image; nil
	// for file-backed images and for summaries.
	ImageRef *ThreadImageRef
	// GenerationID is the image backend's identifier for this generation.
	GenerationID *string
	Status       string
	// FileID is set for a file-backed image and nil for an inline one.
	FileID *string
	// SavedPath is the path the image was written to, when one was saved.
	SavedPath *string
	// SavedPathURI is the environment-qualified form of SavedPath, always
	// serialized and null when the item recorded no URI.
	SavedPathURI *utils.EnvironmentPathURI
	// HasPanoramaPrompt is nil when the item recorded no revised prompt.
	HasPanoramaPrompt *bool
	// Failure is the item's structured generation failure, if any.
	Failure               any
	TransparentBackground *bool
}

// ThreadTurnMetadataWebSearchRecordType is the wire tag of a web-search record.
const ThreadTurnMetadataWebSearchRecordType = "webSearch"

// Wire tags of the supplied-source records (Rust #66597
// `ThreadTurnMetadataRecord`).
const (
	ThreadTurnMetadataSteerRecordType            = "steer"
	ThreadTurnMetadataSteerInlineImageRecordType = "steerInlineImage"
	ThreadTurnMetadataAttachmentRecordType       = "attachment"
	ThreadTurnMetadataGeneratedImageRecordType   = "generatedImage"
)

// threadTurnMetadataWebSearchFields is the flattened wire body of a web-search
// record. Rust's `Vec` members serialize as arrays, so a Go nil slice is
// normalized to an empty array instead of null.
type threadTurnMetadataWebSearchFields struct {
	Query     *string                `json:"query"`
	Queries   []string               `json:"queries"`
	ViewedURL *string                `json:"viewedUrl"`
	Links     []ThreadTurnSearchLink `json:"links"`
}

func (w ThreadTurnMetadataWebSearch) wireFields() threadTurnMetadataWebSearchFields {
	queries := w.Queries
	if queries == nil {
		queries = []string{}
	}
	links := w.Links
	if links == nil {
		links = []ThreadTurnSearchLink{}
	}
	return threadTurnMetadataWebSearchFields{
		Query:     w.Query,
		Queries:   queries,
		ViewedURL: w.ViewedURL,
		Links:     links,
	}
}

// MarshalJSON keeps the record members Rust always emits.
func (w ThreadTurnMetadataWebSearch) MarshalJSON() ([]byte, error) {
	return json.Marshal(w.wireFields())
}

// threadTurnMetadataRecordWire keeps the flattened body beside the enum tag.
type threadTurnMetadataRecordWire struct {
	Type string `json:"type"`
	threadTurnMetadataWebSearchFields
}

// threadTurnMetadataSteerFields is the flattened wire body of a steer record.
type threadTurnMetadataSteerFields struct {
	Type         string  `json:"type"`
	ContentIndex int     `json:"contentIndex"`
	ClientID     *string `json:"clientId,omitempty"`
	Input        any     `json:"input"`
}

// threadTurnMetadataSteerImageFields is the wire body of a data-URL image steer.
type threadTurnMetadataSteerImageFields struct {
	Type         string          `json:"type"`
	ImageRef     *ThreadImageRef `json:"imageRef,omitempty"`
	Detail       *string         `json:"detail,omitempty"`
	ContentIndex int             `json:"contentIndex"`
	ClientID     *string         `json:"clientId,omitempty"`
}

// threadTurnMetadataAttachmentFields is the wire body of an attachment record.
type threadTurnMetadataAttachmentFields struct {
	Type string `json:"type"`
	Path string `json:"path"`
}

// threadTurnMetadataGeneratedImageFields is the wire body of a generated-image
// record. Every member serializes, so an absent detail is an explicit null.
type threadTurnMetadataGeneratedImageFields struct {
	Type                  string                    `json:"type"`
	ImageRef              *ThreadImageRef           `json:"imageRef,omitempty"`
	GenerationID          *string                   `json:"generationId"`
	Status                string                    `json:"status"`
	FileID                *string                   `json:"fileId"`
	SavedPath             *string                   `json:"savedPath"`
	SavedPathURI          *utils.EnvironmentPathURI `json:"savedPathUri"`
	HasPanoramaPrompt     *bool                     `json:"hasPanoramaPrompt"`
	Failure               any                       `json:"failure"`
	TransparentBackground *bool                     `json:"transparentBackground"`
}

// threadTurnMetadataTypeOnly is the wire body of an unrecognized tag: Rust's
// serde emits nothing else before failing, so only the tag survives.
type threadTurnMetadataTypeOnly struct {
	Type string `json:"type"`
}

// MarshalJSON emits the tagged record Rust serializes for the record's variant.
func (r ThreadTurnMetadataRecord) MarshalJSON() ([]byte, error) {
	switch r.Type {
	case ThreadTurnMetadataSteerRecordType:
		if r.Steer == nil {
			return json.Marshal(threadTurnMetadataTypeOnly{Type: r.Type})
		}
		return json.Marshal(threadTurnMetadataSteerFields{
			Type:         r.Type,
			ContentIndex: r.Steer.ContentIndex,
			ClientID:     r.Steer.ClientID,
			Input:        r.Steer.Input,
		})
	case ThreadTurnMetadataSteerInlineImageRecordType:
		if r.SteerInlineImage == nil {
			return json.Marshal(threadTurnMetadataTypeOnly{Type: r.Type})
		}
		return json.Marshal(threadTurnMetadataSteerImageFields{
			Type:         r.Type,
			ImageRef:     r.SteerInlineImage.ImageRef,
			Detail:       r.SteerInlineImage.Detail,
			ContentIndex: r.SteerInlineImage.ContentIndex,
			ClientID:     r.SteerInlineImage.ClientID,
		})
	case ThreadTurnMetadataAttachmentRecordType:
		if r.Attachment == nil {
			return json.Marshal(threadTurnMetadataTypeOnly{Type: r.Type})
		}
		return json.Marshal(threadTurnMetadataAttachmentFields{Type: r.Type, Path: r.Attachment.Path})
	case ThreadTurnMetadataGeneratedImageRecordType:
		if r.GeneratedImage == nil {
			return json.Marshal(threadTurnMetadataTypeOnly{Type: r.Type})
		}
		return json.Marshal(threadTurnMetadataGeneratedImageFields{
			Type:                  r.Type,
			ImageRef:              r.GeneratedImage.ImageRef,
			GenerationID:          r.GeneratedImage.GenerationID,
			Status:                r.GeneratedImage.Status,
			FileID:                r.GeneratedImage.FileID,
			SavedPath:             r.GeneratedImage.SavedPath,
			SavedPathURI:          r.GeneratedImage.SavedPathURI,
			HasPanoramaPrompt:     r.GeneratedImage.HasPanoramaPrompt,
			Failure:               r.GeneratedImage.Failure,
			TransparentBackground: r.GeneratedImage.TransparentBackground,
		})
	case ThreadTurnMetadataWebSearchRecordType:
		return json.Marshal(threadTurnMetadataRecordWire{
			Type:                              r.Type,
			threadTurnMetadataWebSearchFields: r.ThreadTurnMetadataWebSearch.wireFields(),
		})
	default:
		return json.Marshal(threadTurnMetadataTypeOnly{Type: r.Type})
	}
}

// UnmarshalJSON reads a stored record back by its `type` tag, so a page served
// from the cache serializes exactly like the record that was stored.
func (r *ThreadTurnMetadataRecord) UnmarshalJSON(data []byte) error {
	var tag threadTurnMetadataTypeOnly
	if err := json.Unmarshal(data, &tag); err != nil {
		return err
	}
	*r = ThreadTurnMetadataRecord{Type: tag.Type}
	switch tag.Type {
	case ThreadTurnMetadataSteerRecordType:
		var fields threadTurnMetadataSteerFields
		if err := json.Unmarshal(data, &fields); err != nil {
			return err
		}
		r.Steer = &ThreadTurnMetadataSteer{
			ContentIndex: fields.ContentIndex,
			ClientID:     fields.ClientID,
			Input:        fields.Input,
		}
	case ThreadTurnMetadataSteerInlineImageRecordType:
		var fields threadTurnMetadataSteerImageFields
		if err := json.Unmarshal(data, &fields); err != nil {
			return err
		}
		r.SteerInlineImage = &ThreadTurnMetadataSteerInlineImage{
			ImageRef:     fields.ImageRef,
			Detail:       fields.Detail,
			ContentIndex: fields.ContentIndex,
			ClientID:     fields.ClientID,
		}
	case ThreadTurnMetadataAttachmentRecordType:
		var fields threadTurnMetadataAttachmentFields
		if err := json.Unmarshal(data, &fields); err != nil {
			return err
		}
		r.Attachment = &ThreadTurnMetadataAttachment{Path: fields.Path}
	case ThreadTurnMetadataGeneratedImageRecordType:
		var fields threadTurnMetadataGeneratedImageFields
		if err := json.Unmarshal(data, &fields); err != nil {
			return err
		}
		r.GeneratedImage = &ThreadTurnMetadataGeneratedImage{
			ImageRef:              fields.ImageRef,
			GenerationID:          fields.GenerationID,
			Status:                fields.Status,
			FileID:                fields.FileID,
			SavedPath:             fields.SavedPath,
			SavedPathURI:          fields.SavedPathURI,
			HasPanoramaPrompt:     fields.HasPanoramaPrompt,
			Failure:               fields.Failure,
			TransparentBackground: fields.TransparentBackground,
		}
	case ThreadTurnMetadataWebSearchRecordType:
		var fields threadTurnMetadataWebSearchFields
		if err := json.Unmarshal(data, &fields); err != nil {
			return err
		}
		r.ThreadTurnMetadataWebSearch = ThreadTurnMetadataWebSearch{
			Query:     fields.Query,
			Queries:   fields.Queries,
			ViewedURL: fields.ViewedURL,
			Links:     fields.Links,
		}
	default:
		// Type-only records such as command, reasoning, and commentary retain
		// just their tag; unrecognized tags follow the same serde behavior.
	}
	return nil
}
