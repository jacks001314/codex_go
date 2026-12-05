package appserver

import (
	"context"
	"encoding/json"
	"testing"

	"codex_go/remotecontrol"
	"codex_go/sandbox"
)

func addOutboundTestConnection(t *testing.T, server *RemoteControlTransportServer, remoteID remotecontrol.RemoteClientConnectionID, experimental bool, optedOut ...NotificationMethod) chan remotecontrol.RemoteClientOutgoingMessage {
	t.Helper()
	writer := make(chan remotecontrol.RemoteClientOutgoingMessage, 8)
	server.openConnection(remotecontrol.RemoteClientTransportEvent{
		Type:         remotecontrol.RemoteClientConnectionOpened,
		ConnectionID: remoteID,
		Writer:       writer,
	})
	methods := make([]string, 0, len(optedOut))
	for _, method := range optedOut {
		methods = append(methods, string(method))
	}
	connectionID := remoteControlConnectionIDString(remoteID)
	server.Router.rememberConnectionDeliveryPolicy(connectionID, &InitializeCapabilities{
		ExperimentalAPI:           experimental,
		OptOutNotificationMethods: methods,
	})
	server.markInitialized(remoteID)
	return writer
}

func outboundApprovalRequest() *ServerRequest {
	return &ServerRequest{
		JSONRPC: "2.0",
		ID:      StringID("approval-1"),
		Method:  ServerRequestCommandExecutionApproval,
		Params: &CommandExecutionRequestApprovalParams{
			ThreadID: "thread-1",
			TurnID:   "turn-1",
			ItemID:   "item-1",
			AdditionalPermissions: &sandbox.AdditionalPermissionProfile{
				ReadFileSystem: []string{"/tmp/allowed"},
			},
		},
	}
}

func readAdditionalPermissions(t *testing.T, writer <-chan remotecontrol.RemoteClientOutgoingMessage) json.RawMessage {
	t.Helper()
	payload := readRemoteControlTransportMessage(t, writer)
	var params map[string]json.RawMessage
	if err := json.Unmarshal(payload["params"], &params); err != nil {
		t.Fatalf("decode request params: %v", err)
	}
	return params["additionalPermissions"]
}

// Rust #65745 carries the selected recipient's experimental setting into the
// send step, so one shared approval request has a different wire view for
// stable and experimental clients in both targeted and broadcast delivery.
func TestOutboundApprovalFieldsFollowEachRecipientLikeRust(t *testing.T) {
	router := NewRuntimeRouter(RuntimeServices{})
	server := NewRemoteControlTransportServer(router, nil)
	stable := addOutboundTestConnection(t, server, 8, false)
	experimental := addOutboundTestConnection(t, server, 9, true)
	for _, remoteID := range []remotecontrol.RemoteClientConnectionID{8, 9} {
		router.openConnectionBroadcasts(remoteControlConnectionIDString(remoteID))
	}

	request := outboundApprovalRequest()
	server.sendServerRequestToConnection(context.Background(), remoteControlConnectionIDString(8), request)
	server.sendServerRequestToConnection(context.Background(), remoteControlConnectionIDString(9), request)
	if got := readAdditionalPermissions(t, stable); got != nil {
		t.Fatalf("stable targeted request exposed additionalPermissions: %s", got)
	}
	if got := readAdditionalPermissions(t, experimental); len(got) == 0 {
		t.Fatal("experimental targeted request omitted additionalPermissions")
	}

	server.broadcastServerRequest(context.Background(), request)
	if got := readAdditionalPermissions(t, stable); got != nil {
		t.Fatalf("stable broadcast request exposed additionalPermissions: %s", got)
	}
	if got := readAdditionalPermissions(t, experimental); len(got) == 0 {
		t.Fatal("experimental broadcast request omitted additionalPermissions")
	}
	if request.Params.(*CommandExecutionRequestApprovalParams).includeAdditionalPermissions {
		t.Fatal("per-recipient filtering mutated the broker-owned request")
	}
}

func TestConnectionServerRequestSinkFiltersApprovalFieldsLikeRust(t *testing.T) {
	router := NewRuntimeRouter(RuntimeServices{})
	router.rememberConnectionDeliveryPolicy("stable", &InitializeCapabilities{})
	router.rememberConnectionDeliveryPolicy("experimental", &InitializeCapabilities{ExperimentalAPI: true})
	request := outboundApprovalRequest()

	for _, testCase := range []struct {
		name         string
		connectionID string
		wantField    bool
	}{
		{name: "stable", connectionID: "stable", wantField: false},
		{name: "experimental", connectionID: "experimental", wantField: true},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			var got *ServerRequest
			sink := connectionServerRequestSink{
				connectionID: testCase.connectionID,
				router:       router,
				send:         func(request *ServerRequest) { got = request },
			}
			sink.SendServerRequest(request)
			encoded, err := json.Marshal(got)
			if err != nil {
				t.Fatalf("Marshal() error = %v", err)
			}
			var payload map[string]json.RawMessage
			if err := json.Unmarshal(encoded, &payload); err != nil {
				t.Fatalf("decode request: %v", err)
			}
			var params map[string]json.RawMessage
			if err := json.Unmarshal(payload["params"], &params); err != nil {
				t.Fatalf("decode params: %v", err)
			}
			_, present := params["additionalPermissions"]
			if present != testCase.wantField {
				t.Fatalf("additionalPermissions present = %v, want %v; payload=%s", present, testCase.wantField, encoded)
			}
		})
	}
}

// All recipients are selected before any writer runs. Opening the second
// client's broadcast latch after selection changes only the next broadcast.
func TestOutboundBroadcastRecipientSnapshotLikeRust(t *testing.T) {
	router := NewRuntimeRouter(RuntimeServices{})
	server := NewRemoteControlTransportServer(router, nil)
	_ = addOutboundTestConnection(t, server, 1, true)
	_ = addOutboundTestConnection(t, server, 2, true)
	router.openConnectionBroadcasts(remoteControlConnectionIDString(1))

	selected := server.selectRecipients(outboundBroadcast, "", NotificationDeprecationNotice)
	if len(selected) != 1 || selected[0].connection.connectionID != remoteControlConnectionIDString(1) {
		t.Fatalf("initial recipients = %#v, want only connection 1", selected)
	}
	router.openConnectionBroadcasts(remoteControlConnectionIDString(2))
	if len(selected) != 1 {
		t.Fatalf("captured recipients changed after selection: %#v", selected)
	}
	if next := server.selectRecipients(outboundBroadcast, "", NotificationDeprecationNotice); len(next) != 2 {
		t.Fatalf("next broadcast recipients = %d, want 2", len(next))
	}
}

// Notification opt-outs and experimental API gating happen during selection,
// before a full writer could disconnect an otherwise healthy client.
func TestOutboundNotificationSelectionFiltersBeforeSendLikeRust(t *testing.T) {
	router := NewRuntimeRouter(RuntimeServices{})
	server := NewRemoteControlTransportServer(router, nil)
	_ = addOutboundTestConnection(t, server, 3, false, NotificationConfigWarning)
	experimentalWriter := addOutboundTestConnection(t, server, 4, true)
	for _, remoteID := range []remotecontrol.RemoteClientConnectionID{3, 4} {
		router.openConnectionBroadcasts(remoteControlConnectionIDString(remoteID))
	}

	if got := server.selectRecipients(outboundTargeted, remoteControlConnectionIDString(3), NotificationConfigWarning); len(got) != 0 {
		t.Fatalf("opted-out targeted recipients = %#v", got)
	}
	if got := server.selectRecipients(outboundBroadcast, "", NotificationThreadRealtimeStarted); len(got) != 1 || got[0].connection.connectionID != remoteControlConnectionIDString(4) {
		t.Fatalf("experimental notification recipients = %#v", got)
	}
	server.broadcastNotification(context.Background(), NewNotification(NotificationThreadRealtimeStarted, &ThreadRealtimeStartedNotification{ThreadID: "thread-1"}))
	if message := readRemoteControlTransportMessage(t, experimentalWriter); string(message["method"]) != `"thread/realtime/started"` {
		t.Fatalf("experimental notification = %s", marshalRawMapForTest(message))
	}
}

func TestOutboundExperimentalNotificationCatalogMatchesSchemaLikeRust(t *testing.T) {
	for _, method := range notificationMethods(true) {
		got := experimentalNotificationMethod(NotificationMethod(method.Method))
		if got != method.Experimental {
			t.Fatalf("notification %q experimental selector = %v, schema = %v", method.Method, got, method.Experimental)
		}
	}
}
