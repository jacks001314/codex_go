package protocol

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestAgentMessageFormatDecodesUnknownLikeRust(t *testing.T) {
	for _, tc := range []struct {
		name string
		raw  string
		want AgentMessageFormat
	}{
		{"intelligent ui", `"intelligent_ui"`, AgentMessageFormatIntelligentUI},
		{"unknown", `"unknown"`, AgentMessageFormatUnknown},
		{"unrecognized", `"future_format"`, AgentMessageFormatUnknown},
	} {
		var format AgentMessageFormat
		if err := json.Unmarshal([]byte(tc.raw), &format); err != nil {
			t.Fatalf("%s: Unmarshal() error = %v", tc.name, err)
		}
		if format != tc.want {
			t.Fatalf("%s: format = %q, want %q", tc.name, format, tc.want)
		}
		encoded, err := json.Marshal(format)
		if err != nil {
			t.Fatalf("%s: Marshal() error = %v", tc.name, err)
		}
		wantJSON, err := json.Marshal(tc.want)
		if err != nil {
			t.Fatalf("%s: Marshal(want) error = %v", tc.name, err)
		}
		if string(encoded) != string(wantJSON) {
			t.Fatalf("%s: encoded = %s, want %s", tc.name, encoded, wantJSON)
		}
	}

	var optional *AgentMessageFormat
	if err := json.Unmarshal([]byte(`null`), &optional); err != nil || optional != nil {
		t.Fatalf("null format = %#v, %v", optional, err)
	}
}

func TestRenderedAgentMessageJSONShapeLikeRust(t *testing.T) {
	markdown := "# Hello"
	data, err := json.Marshal(RenderedAgentMessage{Markdown: &markdown})
	if err != nil {
		t.Fatalf("Marshal() error = %v", err)
	}
	if string(data) != `{"markdown":"# Hello"}` {
		t.Fatalf("rendered message = %s", data)
	}
	empty, err := json.Marshal(RenderedAgentMessage{})
	if err != nil {
		t.Fatalf("Marshal(empty) error = %v", err)
	}
	if string(empty) != `{}` {
		t.Fatalf("empty rendered message = %s", empty)
	}
}

func TestAgentMessageFormatStaysOutOfWireItemsLikeRust(t *testing.T) {
	format := AgentMessageFormatIntelligentUI
	markdown := "**hi**"
	item := AgentMessageItemWithPhase("msg-1", "hi", "final_answer")
	item.ContentFormat = &format
	item.Rendering = &RenderedAgentMessage{Markdown: &markdown}

	completed, err := json.Marshal(ItemCompleted(item))
	if err != nil {
		t.Fatalf("Marshal(item.completed) error = %v", err)
	}
	for _, forbidden := range []string{"content_format", "contentFormat", "rendering", "markdown"} {
		if strings.Contains(string(completed), forbidden) {
			t.Fatalf("completed item wire shape leaked %q: %s", forbidden, completed)
		}
	}

	event := AgentMessageDeltaWithFormat("msg-1", "hi", &format)
	if event.ContentFormat == nil || *event.ContentFormat != format {
		t.Fatalf("in-process delta format = %#v", event.ContentFormat)
	}
	delta, err := json.Marshal(event)
	if err != nil {
		t.Fatalf("Marshal(delta) error = %v", err)
	}
	for _, forbidden := range []string{"content_format", "contentFormat"} {
		if strings.Contains(string(delta), forbidden) {
			t.Fatalf("delta wire shape leaked %q: %s", forbidden, delta)
		}
	}

	decoded, err := json.Marshal(AgentMessageDelta("msg-1", "hi"))
	if err != nil {
		t.Fatalf("Marshal(delta) error = %v", err)
	}
	if string(decoded) != string(delta) {
		t.Fatalf("formatted delta wire shape = %s, want %s", delta, decoded)
	}
}

func TestAgentMessageSourceTextKeepsOriginalTextLikeRust(t *testing.T) {
	markdown := "rendered"
	item := AgentMessageItemWithPhase("msg-1", "<ui>hi</ui>", "")
	item.Rendering = &RenderedAgentMessage{Markdown: &markdown}
	if got := item.SourceText(); got != "<ui>hi</ui>" {
		t.Fatalf("SourceText() = %q, want original text", got)
	}
	if item.Rendering == nil || item.Rendering.Markdown == nil || *item.Rendering.Markdown != markdown {
		t.Fatalf("rendering = %#v", item.Rendering)
	}
}
