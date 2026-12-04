package appserver

import (
	"testing"

	"codex_go/auth"
)

// TestInitializeFiltersTargetedAccountUpdateWhileRegistrationPendingLikeRust
// covers Rust #65730: the initialize handshake publishes the connection's
// notification opt-outs before registration starts, so a targeted
// `account/updated` emitted while broadcasts are still closed is dropped for a
// connection that opted out and delivered for one that did not.
func TestInitializeFiltersTargetedAccountUpdateWhileRegistrationPendingLikeRust(t *testing.T) {
	const connectionID = "conn-registration-pending"
	optedOut := &scopedDeliverySink{}
	router := newDeliveryPolicyRouter(t, connectionID, optedOut)
	response := router.Handle(&Request{
		JSONRPC:      "2.0",
		ID:           IntID(1),
		Method:       MethodInitialize,
		ConnectionID: connectionID,
		Params: mustJSON(t, InitializeParams{
			ClientInfo: ClientInfo{Name: "codex-test", Version: "1.0.0"},
			Capabilities: &InitializeCapabilities{
				OptOutNotificationMethods: []string{string(NotificationAccountUpdated)},
			},
		}),
	})
	if response.Error != nil {
		t.Fatalf("initialize = %+v", response)
	}
	if router.connectionBroadcastsOpen(connectionID) {
		t.Fatal("broadcasts opened before registration finished")
	}

	router.notifyToConnection(connectionID, NotificationAccountUpdated, &auth.AccountUpdatedNotification{})
	if methods := optedOut.methods(); len(methods) != 0 {
		t.Fatalf("registration-time account update = %v, want none for an opting-out connection", methods)
	}
	// The same window still delivers a method the connection did not opt out of,
	// so the drop above comes from the filter rather than the closed latch.
	router.notifyToConnection(connectionID, NotificationDeprecationNotice, &DeprecationNoticeNotification{Summary: "registration"})
	if methods := optedOut.methods(); len(methods) != 1 || methods[0] != NotificationDeprecationNotice {
		t.Fatalf("targeted delivery while pending = %v", methods)
	}

	const optedInID = "conn-registration-pending-in"
	delivered := &scopedDeliverySink{}
	optedIn := newDeliveryPolicyRouter(t, optedInID, delivered)
	if response := optedIn.Handle(&Request{
		JSONRPC:      "2.0",
		ID:           IntID(1),
		Method:       MethodInitialize,
		ConnectionID: optedInID,
		Params:       mustJSON(t, InitializeParams{ClientInfo: ClientInfo{Name: "codex-test", Version: "1.0.0"}}),
	}); response.Error != nil {
		t.Fatalf("initialize = %+v", response)
	}
	optedIn.notifyToConnection(optedInID, NotificationAccountUpdated, &auth.AccountUpdatedNotification{})
	if methods := delivered.methods(); len(methods) != 1 || methods[0] != NotificationAccountUpdated {
		t.Fatalf("registration-time account update = %v, want the targeted update", methods)
	}
}

// TestInitializeRejectedHandshakeStaysRetryableLikeRust covers Rust #65730's
// retry case: a rejected handshake leaves the connection unusable neither for a
// follow-up initialize nor for the filters that handshake publishes.
func TestInitializeRejectedHandshakeStaysRetryableLikeRust(t *testing.T) {
	const connectionID = "conn-rejected-handshake"
	record := &scopedDeliverySink{}
	router := newDeliveryPolicyRouter(t, connectionID, record)

	rejected := router.Handle(&Request{
		JSONRPC:      "2.0",
		ID:           IntID(1),
		Method:       MethodInitialize,
		ConnectionID: connectionID,
		Params:       mustJSON(t, InitializeParams{ClientInfo: ClientInfo{Name: "bad\rname", Version: "1.0.0"}}),
	})
	if rejected.Error == nil {
		t.Fatal("initialize with an invalid client name = nil error")
	}
	if _, ok := router.connectionClientInfo(connectionID); ok {
		t.Fatal("a rejected handshake registered the connection")
	}

	retried := router.Handle(&Request{
		JSONRPC:      "2.0",
		ID:           IntID(2),
		Method:       MethodInitialize,
		ConnectionID: connectionID,
		Params: mustJSON(t, InitializeParams{
			ClientInfo: ClientInfo{Name: "codex-test", Version: "1.0.0"},
			Capabilities: &InitializeCapabilities{
				ExperimentalAPI:           true,
				OptOutNotificationMethods: []string{string(NotificationAccountUpdated)},
			},
		}),
	})
	if retried.Error != nil {
		t.Fatalf("retried initialize = %+v", retried)
	}
	if !router.connectionNotificationMethodOptedOut(connectionID, NotificationAccountUpdated) {
		t.Fatal("the retried handshake did not publish its opt-outs")
	}
	if enabled := router.connectionExperimentalAPI(connectionID); enabled == nil || !*enabled {
		t.Fatalf("the retried handshake did not publish experimentalApi: %v", enabled)
	}
}

// TestInitializeKeepsTheFirstNotificationFilterLikeRust covers Rust #65730's
// duplicate-handshake case: the second initialize is refused and cannot replace
// the filter set the first handshake published.
func TestInitializeKeepsTheFirstNotificationFilterLikeRust(t *testing.T) {
	const connectionID = "conn-duplicate-initialize"
	record := &scopedDeliverySink{}
	router := newDeliveryPolicyRouter(t, connectionID, record)

	first := router.Handle(&Request{
		JSONRPC:      "2.0",
		ID:           IntID(1),
		Method:       MethodInitialize,
		ConnectionID: connectionID,
		Params: mustJSON(t, InitializeParams{
			ClientInfo: ClientInfo{Name: "codex-test", Version: "1.0.0"},
			Capabilities: &InitializeCapabilities{
				ExperimentalAPI:           true,
				OptOutNotificationMethods: []string{string(NotificationAccountUpdated)},
			},
		}),
	})
	if first.Error != nil {
		t.Fatalf("initialize = %+v", first)
	}

	duplicate := router.Handle(&Request{
		JSONRPC:      "2.0",
		ID:           IntID(2),
		Method:       MethodInitialize,
		ConnectionID: connectionID,
		Params:       mustJSON(t, InitializeParams{ClientInfo: ClientInfo{Name: "other", Version: "1"}}),
	})
	if duplicate.Error == nil || duplicate.Error.Message != "Already initialized" {
		t.Fatalf("duplicate initialize = %+v, want Already initialized", duplicate)
	}
	if !router.connectionNotificationMethodOptedOut(connectionID, NotificationAccountUpdated) {
		t.Fatal("the duplicate handshake replaced the original opt-outs")
	}
	if enabled := router.connectionExperimentalAPI(connectionID); enabled == nil || !*enabled {
		t.Fatalf("the duplicate handshake replaced the original experimentalApi: %v", enabled)
	}
}
