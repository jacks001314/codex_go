package appserver

import (
	"net/http"
	"testing"

	"codex_go/model"
)

// TestResponsesStreamRetryKeepsTypedOverloadLikeRust mirrors Rust #65572's
// overload branch: the long first WebSocket retry notice reports the typed
// `serverOverloaded` info instead of a generic stream disconnect, and a plain
// retry keeps the disconnect status.
func TestResponsesStreamRetryKeepsTypedOverloadLikeRust(t *testing.T) {
	sink := NewNotificationBuffer()
	router := NewRuntimeRouter(RuntimeServices{})
	router.SetNotificationSink(sink)
	state := newResponsesStreamNotificationState(false, "turn-overload")
	status := uint16(http.StatusServiceUnavailable)

	router.notifyResponsesStreamEvent("thread-overload", "turn-overload", &model.ResponsesStreamEvent{
		Kind:                  model.ResponsesStreamEventRetrying,
		RetryAttempt:          1,
		RetryMax:              5,
		RetryError:            "server overloaded",
		RetryHTTPStatus:       &status,
		RetryServerOverloaded: true,
	}, state)

	notifications := sink.List()
	if len(notifications) != 1 || notifications[0].Method != NotificationError {
		t.Fatalf("notifications = %#v, want one error notification", notifications)
	}
	payload, ok := notifications[0].Params.(*ErrorNotification)
	if !ok || !payload.WillRetry {
		t.Fatalf("payload = %#v", notifications[0].Params)
	}
	if got, isString := payload.Error.CodexErrorInfo.(string); !isString || got != "serverOverloaded" {
		t.Fatalf("codexErrorInfo = %#v, want the typed overload", payload.Error.CodexErrorInfo)
	}
	if payload.Error.Message != "Reconnecting... 1/5" || payload.Error.AdditionalDetails == nil || *payload.Error.AdditionalDetails != "server overloaded" {
		t.Fatalf("turn error = %#v", payload.Error)
	}
}
