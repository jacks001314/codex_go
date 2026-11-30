package mcp

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

// connectorFilterTestServer exposes a catalog where the same server carries
// tools from two connectors plus one tool with no connector metadata, spelling
// the metadata both ways the Codex Apps server and plugins use.
func connectorFilterTestServer(t *testing.T, name string, tools []map[string]any) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		var request struct {
			ID     int64          `json:"id"`
			Method string         `json:"method"`
			Params map[string]any `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Errorf("Decode() error = %v", err)
			return
		}
		switch request.Method {
		case "initialize":
			writeHTTPMCPResponse(t, w, request.ID, map[string]any{
				"protocolVersion": defaultMCPProtocol,
				"capabilities":    map[string]any{"tools": map[string]any{}},
				"serverInfo":      map[string]string{"name": name, "version": "1"},
			})
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		case "tools/list":
			writeHTTPMCPResponse(t, w, request.ID, map[string]any{"tools": tools})
		default:
			writeHTTPMCPError(t, w, request.ID, -32601, "not found")
		}
	}))
	t.Cleanup(server.Close)
	return server
}

// TestMcpServerStatusListFiltersToolsByConnectorLikeRust mirrors Rust #64527: an
// optional connectorId keeps only tools whose `_meta.connector_id` or
// `_meta.connectorId` matches, every selected server still appears with its
// status (an empty tool map when nothing matches), an unknown id empties the
// tool maps without dropping servers, and the filter repeats for a thread-scoped
// request and on later pages.
func TestMcpServerStatusListFiltersToolsByConnectorLikeRust(t *testing.T) {
	apps := connectorFilterTestServer(t, "codex_apps", []map[string]any{
		{"name": "calendar_create", "inputSchema": map[string]any{"type": "object"}, "_meta": map[string]any{"connector_id": "connector_calendar"}},
		{"name": "drive_search", "inputSchema": map[string]any{"type": "object"}, "_meta": map[string]any{"connectorId": "connector_calendar"}},
		{"name": "mail_send", "inputSchema": map[string]any{"type": "object"}, "_meta": map[string]any{"connector_id": "connector_mail"}},
		{"name": "whoami", "inputSchema": map[string]any{"type": "object"}},
	})
	plain := connectorFilterTestServer(t, "notes", []map[string]any{
		{"name": "lookup", "inputSchema": map[string]any{"type": "object"}},
	})
	service := NewMCPService(&RuntimeConfig{Servers: map[string]ServerRegistration{
		"codex_apps": {Name: "codex_apps", ContributionOrder: 0, Config: ServerConfig{URL: apps.URL, Enabled: true}},
		"notes":      {Name: "notes", ContributionOrder: 1, Config: ServerConfig{URL: plain.URL, Enabled: true}},
	}})
	full := &MCPServerStatusDetail{Mode: MCPServerStatusDetailFull}
	threadID := "thread-1"

	toolNamesByServer := func(statuses []MCPServerStatus) map[string][]string {
		names := map[string][]string{}
		for _, status := range statuses {
			serverTools := make([]string, 0, len(status.Tools))
			for _, tool := range status.Tools {
				serverTools = append(serverTools, tool.Name)
			}
			names[status.Name] = serverTools
		}
		return names
	}

	for _, test := range []struct {
		name        string
		connectorID *string
		threadID    *string
		want        map[string][]string
	}{
		{
			name: "omitted filter returns every tool",
			want: map[string][]string{
				"codex_apps": {"calendar_create", "drive_search", "mail_send", "whoami"},
				"notes":      {"lookup"},
			},
		},
		{
			name:        "both metadata spellings match",
			connectorID: strPtrForEnvTest("connector_calendar"),
			want: map[string][]string{
				"codex_apps": {"calendar_create", "drive_search"},
				"notes":      {},
			},
		},
		{
			name:        "thread-scoped request filters the same way",
			connectorID: strPtrForEnvTest("connector_mail"),
			threadID:    &threadID,
			want: map[string][]string{
				"codex_apps": {"mail_send"},
				"notes":      {},
			},
		},
		{
			name:        "unknown connector keeps the servers",
			connectorID: strPtrForEnvTest("connector_missing"),
			want: map[string][]string{
				"codex_apps": {},
				"notes":      {},
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			response, err := service.ListStatusChecked(&MCPListServerStatusParams{
				Detail: full, ConnectorID: test.connectorID, ThreadID: test.threadID,
			})
			if err != nil {
				t.Fatalf("ListStatusChecked() error = %v", err)
			}
			if len(response.Data) != 2 {
				t.Fatalf("status entries = %d, want both servers", len(response.Data))
			}
			got := toolNamesByServer(response.Data)
			for server, want := range test.want {
				if len(got[server]) != len(want) {
					t.Fatalf("%s tools = %v, want %v", server, got[server], want)
				}
				for index, name := range want {
					if got[server][index] != name {
						t.Fatalf("%s tools = %v, want %v", server, got[server], want)
					}
				}
			}
		})
	}
}

// TestMcpServerStatusListConnectorFilterPagesLikeRust keeps the filter on every
// page: a connector that only has tools on the second server still yields that
// server's match while the first page reports an empty tool map.
func TestMcpServerStatusListConnectorFilterPagesLikeRust(t *testing.T) {
	apps := connectorFilterTestServer(t, "codex_apps", []map[string]any{
		{"name": "whoami", "inputSchema": map[string]any{"type": "object"}},
	})
	plain := connectorFilterTestServer(t, "notes", []map[string]any{
		{"name": "lookup", "inputSchema": map[string]any{"type": "object"}, "_meta": map[string]any{"connector_id": "connector_notes"}},
	})
	service := NewMCPService(&RuntimeConfig{Servers: map[string]ServerRegistration{
		"codex_apps": {Name: "codex_apps", ContributionOrder: 0, Config: ServerConfig{URL: apps.URL, Enabled: true}},
		"notes":      {Name: "notes", ContributionOrder: 1, Config: ServerConfig{URL: plain.URL, Enabled: true}},
	}})
	limit := uint32(1)
	connectorID := "connector_notes"
	first, err := service.ListStatusChecked(&MCPListServerStatusParams{
		Detail: &MCPServerStatusDetail{Mode: MCPServerStatusDetailFull}, Limit: &limit, ConnectorID: &connectorID,
	})
	if err != nil {
		t.Fatalf("ListStatusChecked(first page) error = %v", err)
	}
	if len(first.Data) != 1 || first.Data[0].Name != "codex_apps" || len(first.Data[0].Tools) != 0 {
		t.Fatalf("first page = %#v, want codex_apps with no matching tools", first.Data)
	}
	if first.NextCursor == nil {
		t.Fatal("first page did not report a cursor")
	}
	second, err := service.ListStatusChecked(&MCPListServerStatusParams{
		Detail: &MCPServerStatusDetail{Mode: MCPServerStatusDetailFull}, Limit: &limit,
		Cursor: first.NextCursor, ConnectorID: &connectorID,
	})
	if err != nil {
		t.Fatalf("ListStatusChecked(second page) error = %v", err)
	}
	if len(second.Data) != 1 || second.Data[0].Name != "notes" || len(second.Data[0].Tools) != 1 || second.Data[0].Tools[0].Name != "lookup" {
		t.Fatalf("second page = %#v, want notes with lookup", second.Data)
	}
}

// TestMcpServerStatusListConnectorIDWireShapeLikeRust pins the parameter name the
// Rust client sends (`connectorId`), including the omit-when-absent behavior.
func TestMcpServerStatusListConnectorIDWireShapeLikeRust(t *testing.T) {
	encoded, err := json.Marshal(MCPListServerStatusParams{ConnectorID: strPtrForEnvTest("connector_calendar")})
	if err != nil {
		t.Fatalf("Marshal() error = %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatalf("Unmarshal() error = %v", err)
	}
	if decoded["connectorId"] != "connector_calendar" {
		t.Fatalf("connectorId = %v, want connector_calendar (%s)", decoded["connectorId"], encoded)
	}
	empty, err := json.Marshal(MCPListServerStatusParams{})
	if err != nil {
		t.Fatalf("Marshal() error = %v", err)
	}
	if string(empty) != "{}" {
		t.Fatalf("params without a filter = %s, want {}", empty)
	}
}
