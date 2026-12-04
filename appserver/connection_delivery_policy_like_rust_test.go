package appserver

import (
	"os"
	"path/filepath"
	"testing"

	"codex_go/config"
)

// scopedDeliverySink records the notifications a single connection received,
// both broadcasts and targeted delivery (Rust #65738 test harness).
type scopedDeliverySink struct {
	notifications []*Notification
}

func (s *scopedDeliverySink) Notify(notification *Notification) {
	s.notifications = append(s.notifications, notification)
}

func (s *scopedDeliverySink) NotifyToConnection(connectionID string, notification *Notification) {
	s.Notify(notification)
}

func (s *scopedDeliverySink) methods() []NotificationMethod {
	methods := make([]NotificationMethod, 0, len(s.notifications))
	for _, notification := range s.notifications {
		if notification == nil {
			continue
		}
		methods = append(methods, notification.Method)
	}
	return methods
}

func (s *scopedDeliverySink) reset() {
	s.notifications = nil
}

func newDeliveryPolicyRouter(t *testing.T, connectionID string, record *scopedDeliverySink) *RuntimeRouter {
	t.Helper()
	router := NewRuntimeRouter(RuntimeServices{})
	router.SetNotificationSink(connectionNotificationSink{connectionID: connectionID, send: record.Notify})
	return router
}

// TestConnectionDeliveryPolicyWithholdsBroadcastsUntilOpenedLikeRust covers
// Rust #65738's JSON-RPC broadcast eligibility: publishing the delivery policy
// with initialize does not admit broadcasts, and only the host that published
// the policy opens them after registration.
func TestConnectionDeliveryPolicyWithholdsBroadcastsUntilOpenedLikeRust(t *testing.T) {
	const connectionID = "conn-jsonrpc"
	record := &scopedDeliverySink{}
	router := newDeliveryPolicyRouter(t, connectionID, record)

	response := router.Handle(&Request{
		JSONRPC:      "2.0",
		ID:           IntID(1),
		Method:       MethodInitialize,
		ConnectionID: connectionID,
		Params:       mustJSON(t, InitializeParams{ClientInfo: ClientInfo{Name: "codex-test", Version: "1.0.0"}}),
	})
	if response.Error != nil {
		t.Fatalf("initialize = %+v", response)
	}
	record.reset()

	router.notify(NotificationDeprecationNotice, &DeprecationNoticeNotification{Summary: "before-registration"})
	if methods := record.methods(); len(methods) != 0 {
		t.Fatalf("broadcasts before registration = %v, want none", methods)
	}

	router.openConnectionBroadcasts(connectionID)
	router.notify(NotificationDeprecationNotice, &DeprecationNoticeNotification{Summary: "after-registration"})
	if methods := record.methods(); len(methods) != 1 || methods[0] != NotificationDeprecationNotice {
		t.Fatalf("broadcasts after registration = %v", methods)
	}

	// A connection that never published a policy keeps the in-process behavior.
	other := &scopedDeliverySink{}
	offWire := newDeliveryPolicyRouter(t, "conn-off-wire", other)
	offWire.notify(NotificationDeprecationNotice, &DeprecationNoticeNotification{Summary: "in-process"})
	if methods := other.methods(); len(methods) != 1 {
		t.Fatalf("unpublished-policy broadcasts = %v", methods)
	}

	router.ConnectionClosed(connectionID)
	router.notify(NotificationDeprecationNotice, &DeprecationNoticeNotification{Summary: "closed"})
	if methods := record.methods(); len(methods) != 1 {
		t.Fatalf("broadcasts after close = %v", methods)
	}
}

// TestConnectionDeliveryPolicySharesTargetedStartupFiltersLikeRust covers the
// shared half of Rust #65738: the same policy that gates experimental methods
// and broadcasts also filters the targeted startup
// `remoteControl/status/changed` notification.
func TestConnectionDeliveryPolicySharesTargetedStartupFiltersLikeRust(t *testing.T) {
	const connectionID = "conn-opted-out"
	record := &scopedDeliverySink{}
	router := newDeliveryPolicyRouter(t, connectionID, record)
	response := router.Handle(&Request{
		JSONRPC:      "2.0",
		ID:           IntID(1),
		Method:       MethodInitialize,
		ConnectionID: connectionID,
		Params: mustJSON(t, InitializeParams{
			ClientInfo: ClientInfo{Name: "codex-test", Version: "1.0.0"},
			Capabilities: &InitializeCapabilities{
				ExperimentalAPI:           true,
				OptOutNotificationMethods: []string{string(NotificationRemoteControlStatusChanged)},
			},
		}),
	})
	if response.Error != nil {
		t.Fatalf("initialize = %+v", response)
	}
	if !router.connectionNotificationMethodOptedOut(connectionID, NotificationRemoteControlStatusChanged) {
		t.Fatal("exact-method opt-out was not published to the shared policy")
	}
	if enabled := router.connectionExperimentalAPI(connectionID); enabled == nil || !*enabled {
		t.Fatalf("experimental API = %v, want enabled", enabled)
	}
	if router.initializeRemoteControlStatusNotification() != nil {
		t.Fatal("targeted startup status was offered to an opting-out connection")
	}

	// The same policy still admits other broadcasts once opened.
	router.openConnectionBroadcasts(connectionID)
	router.notify(NotificationDeprecationNotice, &DeprecationNoticeNotification{Summary: "accepted"})
	if methods := record.methods(); len(methods) != 1 || methods[0] != NotificationDeprecationNotice {
		t.Fatalf("broadcasts = %v", methods)
	}

	stable := NewRuntimeRouter(RuntimeServices{})
	stable.rememberConnectionDeliveryPolicy("conn-stable", &InitializeCapabilities{})
	if !stable.connectionExperimentalAPIDisabled("conn-stable") {
		t.Fatal("a connection without experimentalApi must stay disabled")
	}
}

// TestConnectionDeliveryPolicyKeepsStartupWarningsTargetedLikeRust covers Rust
// finish_json_initialize: the startup config warnings are queued for the
// joining connection ahead of broadcast eligibility, so they are not a
// broadcast that the closed latch would drop.
func TestConnectionDeliveryPolicyKeepsStartupWarningsTargetedLikeRust(t *testing.T) {
	home := t.TempDir()
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte("network_proxy = { nested = \"private_value\" }\n"), 0o600); err != nil {
		t.Fatalf("write config.toml: %v", err)
	}
	const connectionID = "conn-startup-warnings"
	record := &scopedDeliverySink{}
	router := NewRuntimeRouter(RuntimeServices{Config: config.NewConfigService(home)})
	router.SetNotificationSink(connectionNotificationSink{connectionID: connectionID, send: record.Notify})
	router.SetDeferredGoalNotifications(true)

	request := &Request{
		JSONRPC:      "2.0",
		ID:           IntID(1),
		Method:       MethodInitialize,
		ConnectionID: connectionID,
		Params:       mustJSON(t, InitializeParams{ClientInfo: ClientInfo{Name: "codex-test", Version: "1.0.0"}}),
	}
	if response := router.Handle(request); response.Error != nil {
		t.Fatalf("initialize = %+v", response)
	}
	if methods := record.methods(); len(methods) != 0 {
		t.Fatalf("startup warnings were broadcast while broadcasts were closed: %v", methods)
	}
	deferred := router.FlushDeferredNotificationsForRequest(request)
	if len(deferred) != 1 || deferred[0].Method != NotificationConfigWarning {
		t.Fatalf("deferred startup notifications = %+v", deferred)
	}
}
