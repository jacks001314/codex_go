package app

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"codex_go/appserver"
	"codex_go/appserverdaemon"
	"codex_go/cli"
	codextui "codex_go/tui"
	codextea "codex_go/tui/tea"
)

// Rust #65164: the hosted app-server is asked only for the originators the
// desktop lists, because its listings mix Cloud tasks with CLI sessions and
// GitHub code reviews. Any other connection keeps the unfiltered listing, which
// the local app-server requires (it rejects the field outright).
func TestHostedDiscoveryOriginatorsMatchDesktopAllowlistLikeRust(t *testing.T) {
	want := []string{"codex_cloud", "codex_work_cca"}

	if got := discoveryOriginatorsForEndpoint(nil); got != nil {
		t.Fatalf("nil endpoint originators = %#v, want nil", got)
	}
	if got := discoveryOriginatorsForEndpoint(appserverdaemon.NewWebSocketEndpoint("ws://127.0.0.1:8787", nil)); got != nil {
		t.Fatalf("remote endpoint originators = %#v, want nil", got)
	}
	if got := discoveryOriginatorsForEndpoint(appserverdaemon.NewCloudEndpoint()); !reflect.DeepEqual(got, want) {
		t.Fatalf("cloud endpoint originators = %#v, want %#v", got, want)
	}
	if got := discoveryOriginatorsForClient(nil); got != nil {
		t.Fatalf("nil client originators = %#v, want nil", got)
	}

	cloud := &remoteAppServerTUIClient{endpoint: appserverdaemon.NewCloudEndpoint()}
	got := discoveryOriginatorsForClient(cloud)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("cloud client originators = %#v, want %#v", got, want)
	}
	got[0] = "mutated"
	if again := discoveryOriginatorsForClient(cloud); again[0] != want[0] {
		t.Fatalf("originators alias the shared allowlist: %#v", again)
	}
}

// Rust #65164: discovery assigns the field rather than merging, so a caller's
// own originator filter never reaches the hosted backend.
func TestDiscoverThreadsStampsHostedAllowlistLikeRust(t *testing.T) {
	cloudClient, cloudTransport := newDiscoveryRecordingClient(t, appserverdaemon.NewCloudEndpoint())
	if _, err := cloudClient.discoverThreads(context.Background(), appserver.ThreadListParams{
		Originators: []string{"codex_vscode"},
	}); err != nil {
		t.Fatalf("discoverThreads(cloud) error = %v", err)
	}
	cloudParams := threadListParamsOnWire(t, cloudTransport, 0)
	want := []string{"codex_cloud", "codex_work_cca"}
	if !reflect.DeepEqual(cloudParams.Originators, want) {
		t.Fatalf("cloud originators = %#v, want %#v", cloudParams.Originators, want)
	}

	localClient, localTransport := newDiscoveryRecordingClient(t, appserverdaemon.NewWebSocketEndpoint("ws://127.0.0.1:8787", nil))
	if _, err := localClient.discoverThreads(context.Background(), appserver.ThreadListParams{}); err != nil {
		t.Fatalf("discoverThreads(remote) error = %v", err)
	}
	if params := threadListParamsOnWire(t, localTransport, 0); len(params.Originators) != 0 {
		t.Fatalf("remote originators = %#v, want none", params.Originators)
	}
	if raw := string(localTransport.observed()[0].Params); strings.Contains(raw, "originators") {
		t.Fatalf("remote thread/list params still carry originators: %s", raw)
	}
}

// Rust #65164 list_pinned_threads: the shared pinned section is discovered
// under the same hosted allowlist as the rest of the overview.
func TestHostedPinnedSectionRequestCarriesOriginatorsLikeRust(t *testing.T) {
	cloudClient, cloudTransport := newDiscoveryRecordingClient(t, appserverdaemon.NewCloudEndpoint())
	pinned := agentsOverviewPinRequestOnClient(context.Background(), cloudClient)
	var response appserver.ThreadListResponse
	limit := 50
	if code, err := pinned(string(appserver.MethodThreadList), appserver.ThreadListParams{
		Limit:     &limit,
		SectionID: appserver.OptionalString{Set: true},
	}, &response); code != 0 || err != nil {
		t.Fatalf("pinned request = (%d, %v), want success", code, err)
	}
	want := []string{"codex_cloud", "codex_work_cca"}
	if got := threadListParamsOnWire(t, cloudTransport, 0).Originators; !reflect.DeepEqual(got, want) {
		t.Fatalf("pinned originators = %#v, want %#v", got, want)
	}

	localClient, localTransport := newDiscoveryRecordingClient(t, appserverdaemon.NewWebSocketEndpoint("ws://127.0.0.1:8787", nil))
	pinned = agentsOverviewPinRequestOnClient(context.Background(), localClient)
	if code, err := pinned(string(appserver.MethodThreadList), appserver.ThreadListParams{
		Limit:     &limit,
		SectionID: appserver.OptionalString{Set: true},
	}, &response); code != 0 || err != nil {
		t.Fatalf("local pinned request = (%d, %v), want success", code, err)
	}
	if got := threadListParamsOnWire(t, localTransport, 0).Originators; len(got) != 0 {
		t.Fatalf("local pinned originators = %#v, want none", got)
	}
}

// Rust #65164 task_mentions: the hosted mention request carries the allowlist
// (the hosted backend has no title filter, so it is the only listing).
func TestHostedTaskMentionSearchCarriesOriginatorsLikeRust(t *testing.T) {
	cloudClient, cloudTransport := newDiscoveryRecordingClient(t, appserverdaemon.NewCloudEndpoint())
	query := "release"
	runner := remoteTaskMentionSearchRunner(cloudClient, true)
	_, recentErr, _, _ := runner(context.Background(), appserver.ThreadListParams{}, appserver.ThreadListParams{SearchTerm: &query})
	if recentErr != nil {
		t.Fatalf("hosted mention runner error = %v", recentErr)
	}
	observed := cloudTransport.observed()
	if len(observed) != 1 {
		t.Fatalf("hosted mention requests = %d, want 1", len(observed))
	}
	want := []string{"codex_cloud", "codex_work_cca"}
	if got := threadListParamsOnWire(t, cloudTransport, 0).Originators; !reflect.DeepEqual(got, want) {
		t.Fatalf("hosted mention originators = %#v, want %#v", got, want)
	}

	localClient, localTransport := newDiscoveryRecordingClient(t, appserverdaemon.NewWebSocketEndpoint("ws://127.0.0.1:8787", nil))
	runner = remoteTaskMentionSearchRunner(localClient, false)
	if _, recentErr, _, filteredErr := runner(context.Background(), appserver.ThreadListParams{}, appserver.ThreadListParams{SearchTerm: &query}); recentErr != nil || filteredErr != nil {
		t.Fatalf("local mention runner errors = %v / %v", recentErr, filteredErr)
	}
	for index := range localTransport.observed() {
		if got := threadListParamsOnWire(t, localTransport, index).Originators; len(got) != 0 {
			t.Fatalf("local mention originators = %#v, want none", got)
		}
	}
}

// Rust #65164 cloud_picker_pages_send_desktop_originators: every resume picker
// page, including continuation pages, is discovered under the allowlist.
func TestHostedPickerPagesSendDesktopOriginatorsLikeRust(t *testing.T) {
	page := 0
	transport := newScriptedAppServerTransport(func(request scriptedAppServerRequest, reply func(map[string]any)) {
		if request.Method != string(appserver.MethodThreadList) {
			t.Errorf("unexpected method %q", request.Method)
			return
		}
		page++
		reply(rpcResult(request.ID, map[string]any{"data": []any{}, "nextCursor": fmt.Sprintf("cursor-%d", page)}))
	})
	cloudClient := &remoteAppServerTUIClient{transport: transport, endpoint: appserverdaemon.NewCloudEndpoint()}
	archived := false
	scope := codextea.SessionPickerScope{Archived: &archived, Limit: 20}

	cursor := ""
	for index := 0; index < 2; index++ {
		wantNext := fmt.Sprintf("cursor-%d", index+1)
		_, next, notice, err := sessionPickerItemPageOnClient(context.Background(), cloudClient, &cli.RootOptions{}, codextui.NewBackendID(), scope, cursor)
		if err != nil || notice != "" {
			t.Fatalf("page %d = (%q, %v), want no error or notice", index, notice, err)
		}
		if next != wantNext {
			t.Fatalf("page %d next cursor = %q, want %q", index, next, wantNext)
		}
		params := threadListParamsOnWire(t, transport, index)
		want := []string{"codex_cloud", "codex_work_cca"}
		if !reflect.DeepEqual(params.Originators, want) {
			t.Fatalf("page %d originators = %#v, want %#v", index, params.Originators, want)
		}
		if index == 0 && params.Cursor != nil {
			t.Fatalf("first page cursor = %q, want none", *params.Cursor)
		}
		if index == 1 && (params.Cursor == nil || *params.Cursor != "cursor-1") {
			t.Fatalf("continuation cursor = %#v, want %q", params.Cursor, "cursor-1")
		}
		cursor = next
	}

	localClient, localTransport := newDiscoveryRecordingClient(t, appserverdaemon.NewWebSocketEndpoint("ws://127.0.0.1:8787", nil))
	if _, _, _, err := sessionPickerItemPageOnClient(context.Background(), localClient, &cli.RootOptions{}, codextui.NewBackendID(), scope, ""); err != nil {
		t.Fatalf("local picker page error = %v", err)
	}
	if got := threadListParamsOnWire(t, localTransport, 0).Originators; len(got) != 0 {
		t.Fatalf("local picker originators = %#v, want none", got)
	}
}

// newDiscoveryRecordingClient returns a client that answers thread/list with an
// empty page and records the params it was asked for.
func newDiscoveryRecordingClient(t *testing.T, endpoint *appserverdaemon.RemoteAppServerEndpoint) (*remoteAppServerTUIClient, *scriptedAppServerTransport) {
	t.Helper()
	transport := newScriptedAppServerTransport(func(request scriptedAppServerRequest, reply func(map[string]any)) {
		if request.Method != string(appserver.MethodThreadList) {
			t.Errorf("unexpected method %q", request.Method)
			return
		}
		reply(rpcResult(request.ID, map[string]any{"data": []any{}, "nextCursor": nil}))
	})
	return &remoteAppServerTUIClient{transport: transport, endpoint: endpoint}, transport
}

// threadListParamsOnWire decodes the params of one recorded thread/list request.
func threadListParamsOnWire(t *testing.T, transport *scriptedAppServerTransport, index int) appserver.ThreadListParams {
	t.Helper()
	observed := transport.observed()
	if index >= len(observed) {
		t.Fatalf("recorded requests = %d, want index %d", len(observed), index)
	}
	var params appserver.ThreadListParams
	if err := json.Unmarshal(observed[index].Params, &params); err != nil {
		t.Fatalf("thread/list params = %s: %v", observed[index].Params, err)
	}
	return params
}
