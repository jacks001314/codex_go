package protocol

import (
	"encoding/json"
	"strings"
)

// AgentMessageFormat mirrors Rust `codex_protocol::items::AgentMessageFormat`
// (Rust #69525): a format that needs processing before clients can display the
// model's text.
type AgentMessageFormat string

const (
	// AgentMessageFormatIntelligentUI marks assistant text carrying the
	// intelligent UI control markup.
	AgentMessageFormatIntelligentUI AgentMessageFormat = "intelligent_ui"
	// AgentMessageFormatUnknown is Rust's `#[serde(other)]` catch-all: any
	// value this build does not recognize decodes to Unknown instead of
	// failing the decode.
	AgentMessageFormatUnknown AgentMessageFormat = "unknown"
)

// UnmarshalJSON decodes a format string. Unrecognized strings become
// AgentMessageFormatUnknown, matching Rust's serde(other) variant.
func (f *AgentMessageFormat) UnmarshalJSON(data []byte) error {
	if f == nil {
		return nil
	}
	var raw string
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	switch AgentMessageFormat(strings.TrimSpace(raw)) {
	case AgentMessageFormatIntelligentUI:
		*f = AgentMessageFormatIntelligentUI
	case AgentMessageFormatUnknown:
		*f = AgentMessageFormatUnknown
	default:
		*f = AgentMessageFormatUnknown
	}
	return nil
}

// RenderedAgentMessage mirrors Rust `codex_protocol::items::RenderedAgentMessage`
// (Rust #69525): display outputs stored alongside the original assistant
// message. Either output can succeed independently, and neither is part of the
// model input.
type RenderedAgentMessage struct {
	// Markdown is a renderer's Markdown fallback so search, copy, and
	// text-only clients can use it without decoding the renderer's payload.
	Markdown *string `json:"markdown,omitempty"`
}

// Clone returns a deep copy of the rendered message.
func (m *RenderedAgentMessage) Clone() *RenderedAgentMessage {
	if m == nil {
		return nil
	}
	clone := *m
	if m.Markdown != nil {
		markdown := *m.Markdown
		clone.Markdown = &markdown
	}
	return &clone
}

// IntelligentUI mirrors Rust's v2 `IntelligentUi` marker (Rust #69534): the
// decoded display program of an assistant message whose format is
// intelligent_ui. It is an in-process marker only, so the wire item never
// carries it.
type IntelligentUI struct{}

// AgentMessageDeltaExtension mirrors Rust's v2 `AgentMessageDeltaExtension`
// (Rust #69534): encoded changes to an assistant message sent alongside the
// plain text delta. Public builds carry no encoded fields, so the value stays
// empty and `delta_encoded` is skipped on the wire.
type AgentMessageDeltaExtension struct{}

// CloneAgentMessageFormat copies an in-process renderer format label.
func CloneAgentMessageFormat(format *AgentMessageFormat) *AgentMessageFormat {
	if format == nil {
		return nil
	}
	clone := *format
	return &clone
}

// SourceText returns the original assistant text, including any control
// markup a renderer processes for display (Rust #69525
// `AgentMessageItem::source_text`). Text stays the source text even when
// Rendering carries a Markdown display fallback.
func (item ThreadItem) SourceText() string {
	return item.Text
}

// AgentMessageDeltaWithFormat builds an item delta event that also carries the
// renderer format of the assistant message. The format stays in-process: the
// exec JSON event shape is unchanged (Rust #69525
// `AgentMessageContentDeltaEvent.content_format`).
func AgentMessageDeltaWithFormat(itemID string, text string, format *AgentMessageFormat) ThreadEvent {
	event := AgentMessageDelta(itemID, text)
	if format != nil {
		value := *format
		event.ContentFormat = &value
	}
	return event
}
