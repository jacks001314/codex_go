package mcp

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
)

// httpStartupRetryServer rejects the first `failures` initialize requests with
// `status`, then serves a healthy catalog, so a test can observe whether a
// transient startup rejection is retried on a later turn.
type httpStartupRetryServer struct {
	server *httptest.Server

	mu          sync.Mutex
	status      int
	failures    int
	initializes int
	lists       int
}

func newHTTPStartupRetryServer(t *testing.T, status int, failures int) *httpStartupRetryServer {
	t.Helper()
	ts := &httpStartupRetryServer{status: status, failures: failures}
	ts.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		var request struct {
			ID     int64  `json:"id"`
			Method string `json:"method"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Errorf("Decode() error = %v", err)
			return
		}
		switch request.Method {
		case "initialize":
			ts.mu.Lock()
			ts.initializes++
			failing := ts.failures > 0
			if failing {
				ts.failures--
			}
			status := ts.status
			ts.mu.Unlock()
			if failing {
				http.Error(w, "transient startup rejection", status)
				return
			}
			writeHTTPMCPResponse(t, w, request.ID, map[string]any{
				"protocolVersion": defaultMCPProtocol,
				"capabilities":    map[string]any{"tools": map[string]any{}},
				"serverInfo":      map[string]string{"name": "recovering", "version": "1"},
			})
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		case "tools/list":
			ts.mu.Lock()
			ts.lists++
			ts.mu.Unlock()
			writeHTTPMCPResponse(t, w, request.ID, map[string]any{"tools": []map[string]any{{
				"name":        "recovered_tool",
				"description": "comes back after the server recovers",
				"inputSchema": map[string]any{"type": "object"},
			}}})
		default:
			writeHTTPMCPResponse(t, w, request.ID, map[string]any{})
		}
	}))
	t.Cleanup(ts.server.Close)
	return ts
}

func (ts *httpStartupRetryServer) counts() (int, int) {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	return ts.initializes, ts.lists
}

func (ts *httpStartupRetryServer) setFailures(status int, failures int) {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	ts.status = status
	ts.failures = failures
}

func newHTTPStartupRetryService(t *testing.T, url string) *MCPService {
	t.Helper()
	return NewMCPService(&RuntimeConfig{Servers: map[string]ServerRegistration{
		"recovering": {Name: "recovering", Config: ServerConfig{URL: url, Enabled: true}},
	}})
}

func listStartupRetryStatus(t *testing.T, service *MCPService) MCPServerStatus {
	t.Helper()
	response, err := service.ListStatusChecked(&MCPListServerStatusParams{
		Detail: &MCPServerStatusDetail{Mode: MCPServerStatusDetailFull},
	})
	if err != nil {
		t.Fatalf("ListStatusChecked() error = %v", err)
	}
	for _, status := range response.Data {
		if status.effectiveName() == "recovering" {
			return status
		}
	}
	t.Fatalf("status for recovering missing from %#v", response.Data)
	return MCPServerStatus{}
}

// Rust #67948: a server whose startup was rejected with a transient HTTP status
// exposes its tools again on a later turn once it has recovered.
func TestHTTPStartupTransientRejectionRetriesOnLaterTurnLikeRust(t *testing.T) {
	server := newHTTPStartupRetryServer(t, http.StatusServiceUnavailable, 4)
	service := newHTTPStartupRetryService(t, server.server.URL)

	if status := listStartupRetryStatus(t, service); status.State != MCPServerFailed {
		t.Fatalf("first turn state = %s, want failed", status.State)
	}
	if !service.hasPendingTransientStartupFailure("recovering") {
		t.Fatal("transient rejection was not recorded for a later-turn retry")
	}
	status := listStartupRetryStatus(t, service)
	if status.State != MCPServerReady {
		t.Fatalf("second turn state = %s, want ready", status.State)
	}
	if len(status.Tools) != 1 || status.Tools[0].Name != "recovered_tool" {
		t.Fatalf("second turn tools = %#v", status.Tools)
	}
	if service.hasPendingTransientStartupFailure("recovering") {
		t.Fatal("a successful startup kept the transient rejection pending")
	}
}

// Rust #67948: a healthy server initializes once even though later turns read
// its status again.
func TestHTTPStartupHealthyServerInitializesOnceLikeRust(t *testing.T) {
	server := newHTTPStartupRetryServer(t, 0, 0)
	service := newHTTPStartupRetryService(t, server.server.URL)
	for turn := 1; turn <= 2; turn++ {
		if status := listStartupRetryStatus(t, service); status.State != MCPServerReady {
			t.Fatalf("turn %d state = %s, want ready", turn, status.State)
		}
	}
	initializes, _ := server.counts()
	if initializes != 1 {
		t.Fatalf("healthy server initialized %d times, want 1", initializes)
	}
}

// Rust #67948 only retries explicit transient HTTP rejections, so a permanent
// rejection never becomes a later-turn retry candidate.
func TestHTTPStartupPermanentRejectionIsNotARetryCandidateLikeRust(t *testing.T) {
	server := newHTTPStartupRetryServer(t, http.StatusNotFound, 100)
	service := newHTTPStartupRetryService(t, server.server.URL)
	if status := listStartupRetryStatus(t, service); status.State != MCPServerFailed {
		t.Fatalf("state = %s, want failed", status.State)
	}
	if service.hasPendingTransientStartupFailure("recovering") {
		t.Fatal("a permanent rejection was treated as a transient retry candidate")
	}
}

// Rust #67948: while a retried startup may still be using different
// credentials, the process-scoped catalog must not satisfy it.
func TestHTTPStartupRetrySkipsSharedCatalogLikeRust(t *testing.T) {
	server := newHTTPStartupRetryServer(t, 0, 0)
	publisher := newHTTPStartupRetryService(t, server.server.URL)
	if status := listStartupRetryStatus(t, publisher); status.State != MCPServerReady {
		t.Fatalf("publisher state = %s, want ready", status.State)
	}
	config := ServerConfig{URL: server.server.URL, Enabled: true, StartupReadiness: MCPStartupReadinessCatalog}
	retrying := newHTTPStartupRetryService(t, server.server.URL)
	failed := MCPServerStatus{Name: "recovering", State: MCPServerFailed}
	if _, ok := publisher.cachedCatalogStartupTools("recovering", &config, failed); !ok {
		t.Fatal("shared catalog did not satisfy a startup before any transient failure")
	}
	server.setFailures(http.StatusServiceUnavailable, 100)
	if status := listStartupRetryStatus(t, retrying); status.State != MCPServerFailed {
		t.Fatalf("retrying state = %s, want failed", status.State)
	}
	if _, ok := retrying.cachedCatalogStartupTools("recovering", &config, failed); ok {
		t.Fatal("a transiently rejected startup answered from the shared catalog")
	}
}

// Rust #67948: a local OAuth store that is disabled cannot change between
// reads, so host-supplied credentials count as fixed for status reuse.
func TestHTTPStartupDisabledOAuthStoreHasFixedCredentialsLikeRust(t *testing.T) {
	home := t.TempDir()
	config := ServerConfig{URL: "https://example.test/mcp", Enabled: true}
	for _, tc := range []struct {
		name string
		mode OAuthCredentialsStoreMode
		want bool
	}{
		{name: "enabled store resolves stored OAuth", mode: OAuthCredentialsStoreAuto, want: false},
		{name: "disabled store uses host credentials", mode: OAuthCredentialsStoreDisabled, want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			service := NewMCPService(&RuntimeConfig{CodexHome: home, OAuthCredentialsStoreMode: tc.mode})
			if got := service.mcpServerHasFixedCredentialsForConfig(&config); got != tc.want {
				t.Fatalf("hasFixedStatusCredentials = %v, want %v", got, tc.want)
			}
		})
	}
}
