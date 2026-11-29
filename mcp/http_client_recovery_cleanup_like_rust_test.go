package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type recoveryCleanupTranscript struct {
	mu     sync.Mutex
	events []string
}

func (t *recoveryCleanupTranscript) add(event string) {
	t.mu.Lock()
	t.events = append(t.events, event)
	t.mu.Unlock()
}

func (t *recoveryCleanupTranscript) snapshot() []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return append([]string(nil), t.events...)
}

func TestHTTPMCPAbandonedInitializeSessionDeletedBeforeRetry(t *testing.T) {
	var initializeCount int
	transcript := &recoveryCleanupTranscript{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			sessionID := r.Header.Get(mcpHTTPSessionIDHeader)
			transcript.add("delete:" + sessionID)
			w.WriteHeader(http.StatusAccepted)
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
		transcript.add(request.Method)
		switch request.Method {
		case "initialize":
			initializeCount++
			if initializeCount == 1 {
				w.Header().Set(mcpHTTPSessionIDHeader, "abandoned-session")
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%d,"result":`, request.ID)
				return
			}
			w.Header().Set(mcpHTTPSessionIDHeader, "healthy-session")
			writeHTTPMCPResponse(t, w, request.ID, map[string]any{
				"protocolVersion": defaultMCPProtocol,
				"capabilities":    map[string]any{},
				"serverInfo":      map[string]string{"name": "helper", "version": "test"},
			})
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		case "tools/list":
			if got := r.Header.Get(mcpHTTPSessionIDHeader); got != "healthy-session" {
				t.Errorf("tools/list session = %q, want healthy-session", got)
			}
			writeHTTPMCPResponse(t, w, request.ID, map[string]any{"tools": []any{}})
		default:
			writeHTTPMCPError(t, w, request.ID, -32601, "not found")
		}
	}))
	defer server.Close()

	client := newMCPHTTPClient(&ServerConfig{URL: server.URL, Enabled: true})
	client.retrySleep = func(time.Duration) {}
	if err := client.Call("tools/list", map[string]any{}, &struct {
		Tools []MCPToolInfo `json:"tools"`
	}{}); err != nil {
		t.Fatalf("Call() error = %v", err)
	}
	got := strings.Join(transcript.snapshot(), ",")
	want := "initialize,delete:abandoned-session,initialize,notifications/initialized,tools/list"
	if got != want {
		t.Fatalf("request sequence = %q, want %q", got, want)
	}

	if err := client.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
	got = strings.Join(transcript.snapshot(), ",")
	if got != want+",delete:healthy-session" {
		t.Fatalf("request sequence after Close = %q", got)
	}
}

func TestHTTPMCPFailedInitializedNotificationDeletesSessionBeforeRetry(t *testing.T) {
	var initializeCount int
	transcript := &recoveryCleanupTranscript{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			transcript.add("delete:" + r.Header.Get(mcpHTTPSessionIDHeader))
			w.WriteHeader(http.StatusAccepted)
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
		transcript.add(request.Method)
		switch request.Method {
		case "initialize":
			initializeCount++
			sessionID := "session-1"
			if initializeCount == 2 {
				sessionID = "session-2"
			}
			w.Header().Set(mcpHTTPSessionIDHeader, sessionID)
			writeHTTPMCPResponse(t, w, request.ID, map[string]any{
				"protocolVersion": defaultMCPProtocol,
				"capabilities":    map[string]any{},
				"serverInfo":      map[string]string{"name": "helper", "version": "test"},
			})
		case "notifications/initialized":
			if initializeCount == 1 {
				http.Error(w, "temporary failure", http.StatusServiceUnavailable)
				return
			}
			w.WriteHeader(http.StatusAccepted)
		case "tools/list":
			writeHTTPMCPResponse(t, w, request.ID, map[string]any{"tools": []any{}})
		default:
			writeHTTPMCPError(t, w, request.ID, -32601, "not found")
		}
	}))
	defer server.Close()

	client := newMCPHTTPClient(&ServerConfig{URL: server.URL, Enabled: true})
	client.retrySleep = func(time.Duration) {}
	if err := client.Call("tools/list", map[string]any{}, &struct {
		Tools []MCPToolInfo `json:"tools"`
	}{}); err != nil {
		t.Fatalf("Call() error = %v", err)
	}
	got := strings.Join(transcript.snapshot(), ",")
	want := "initialize,notifications/initialized,delete:session-1,initialize,notifications/initialized,tools/list"
	if got != want {
		t.Fatalf("request sequence = %q, want %q", got, want)
	}
}

func TestHTTPMCPHandshakeCleanupContinuesAfterCallerDeadline(t *testing.T) {
	deleted := make(chan string, 1)
	var deleteCount atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			deleteCount.Add(1)
			deleted <- r.Header.Get(mcpHTTPSessionIDHeader)
			w.WriteHeader(http.StatusAccepted)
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
		if request.Method != "initialize" {
			writeHTTPMCPError(t, w, request.ID, -32601, "not found")
			return
		}
		w.Header().Set(mcpHTTPSessionIDHeader, "timed-out-session")
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%d,"result":`, request.ID)
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
		<-r.Context().Done()
	}))
	defer server.Close()

	client := newMCPHTTPClient(&ServerConfig{URL: server.URL, Enabled: true})
	client.retrySleep = func(time.Duration) {}
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	err := client.CallWithOptionsContext(ctx, nil, "tools/list", map[string]any{}, &struct {
		Tools []MCPToolInfo `json:"tools"`
	}{})
	if err == nil {
		t.Fatal("CallWithOptionsContext() error = nil, want caller deadline")
	}
	select {
	case sessionID := <-deleted:
		if sessionID != "timed-out-session" {
			t.Fatalf("deleted session = %q", sessionID)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("abandoned session DELETE did not finish after caller deadline")
	}
	if err := client.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
	if got := deleteCount.Load(); got != 1 {
		t.Fatalf("DELETE count = %d, want 1", got)
	}
}

func TestHTTPMCPAbandonedSessionDeleteIsCoordinated(t *testing.T) {
	deleteStarted := make(chan struct{})
	deleteRelease := make(chan struct{})
	var deleteOnce sync.Once
	var deleteCount atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodDelete {
			http.Error(w, "unexpected method", http.StatusMethodNotAllowed)
			return
		}
		deleteCount.Add(1)
		deleteOnce.Do(func() { close(deleteStarted) })
		<-deleteRelease
		w.WriteHeader(http.StatusAccepted)
	}))
	defer server.Close()

	client := newMCPHTTPClient(&ServerConfig{URL: server.URL, Enabled: true})
	client.trackHandshakeSession("shared-session")
	errs := make(chan error, 2)
	go func() {
		errs <- client.cleanupAbandonedHandshakeSession(context.Background(), "shared-session")
	}()
	go func() {
		errs <- client.cleanupAbandonedHandshakeSession(context.Background(), "shared-session")
	}()
	select {
	case <-deleteStarted:
	case <-time.After(time.Second):
		t.Fatal("DELETE did not start")
	}
	close(deleteRelease)
	for range 2 {
		if err := <-errs; err != nil {
			t.Fatalf("cleanup error = %v", err)
		}
	}
	if got := deleteCount.Load(); got != 1 {
		t.Fatalf("DELETE count = %d, want 1", got)
	}
}

func TestHTTPMCPShutdownWinsRecoveryHandshakeLikeRust(t *testing.T) {
	initializedStarted := make(chan struct{})
	initializedRelease := make(chan struct{})
	callErr := make(chan error, 1)
	closeErr := make(chan error, 1)
	transcript := &recoveryCleanupTranscript{}
	var initializedOnce sync.Once
	var initializeCount atomic.Int64
	var toolsListCount atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			transcript.add("delete:" + r.Header.Get(mcpHTTPSessionIDHeader))
			w.WriteHeader(http.StatusAccepted)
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
		transcript.add(request.Method)
		switch request.Method {
		case "initialize":
			sessionID := "original-session"
			if initializeCount.Add(1) == 2 {
				sessionID = "recovered-session"
			}
			w.Header().Set(mcpHTTPSessionIDHeader, sessionID)
			writeHTTPMCPResponse(t, w, request.ID, map[string]any{
				"protocolVersion": defaultMCPProtocol,
				"capabilities":    map[string]any{},
				"serverInfo":      map[string]string{"name": "helper", "version": "test"},
			})
		case "notifications/initialized":
			if initializeCount.Load() == 2 {
				initializedOnce.Do(func() { close(initializedStarted) })
				<-initializedRelease
			}
			w.WriteHeader(http.StatusAccepted)
		case "tools/list":
			if toolsListCount.Add(1) == 2 {
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte("session expired"))
				return
			}
			writeHTTPMCPResponse(t, w, request.ID, map[string]any{"tools": []any{}})
		default:
			writeHTTPMCPError(t, w, request.ID, -32601, "not found")
		}
	}))
	defer server.Close()

	client := newMCPHTTPClient(&ServerConfig{URL: server.URL, Enabled: true})
	if err := client.Call("tools/list", map[string]any{}, &struct {
		Tools []MCPToolInfo `json:"tools"`
	}{}); err != nil {
		t.Fatalf("initial Call() error = %v", err)
	}
	go func() {
		callErr <- client.Call("tools/list", map[string]any{}, &struct {
			Tools []MCPToolInfo `json:"tools"`
		}{})
	}()
	select {
	case <-initializedStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("notifications/initialized did not start")
	}
	go func() {
		closeErr <- client.Close()
	}()
	deadline := time.Now().Add(3 * time.Second)
	for !client.closeRequested.Load() && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if !client.closeRequested.Load() {
		t.Fatal("Close() did not publish shutdown request")
	}
	select {
	case err := <-closeErr:
		t.Fatalf("Close() returned during blocked handshake: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	close(initializedRelease)

	select {
	case err := <-callErr:
		if err == nil || !strings.Contains(err.Error(), "shut down") {
			t.Fatalf("Call() error = %v, want shut down", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Call() did not return after shutdown")
	}
	select {
	case err := <-closeErr:
		if err != nil {
			t.Fatalf("Close() error = %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Close() did not return")
	}

	got := strings.Join(transcript.snapshot(), ",")
	want := "initialize,notifications/initialized,tools/list,tools/list,initialize,notifications/initialized,delete:recovered-session"
	if got != want {
		t.Fatalf("request sequence = %q, want %q", got, want)
	}
	if err := client.Call("tools/list", map[string]any{}, nil); !errors.Is(err, errHTTPMCPClientShutDown) {
		t.Fatalf("Call() after Close error = %v, want %v", err, errHTTPMCPClientShutDown)
	}
	if after := strings.Join(transcript.snapshot(), ","); after != want {
		t.Fatalf("request sequence after closed Call = %q, want unchanged %q", after, want)
	}
}

func TestHTTPMCPHandshakeCleanupRefreshesRejectedOAuthLikeRust(t *testing.T) {
	var deleteAuth []string
	var refreshCount atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/.well-known/oauth-authorization-server/mcp":
			writeJSON(t, w, map[string]any{
				"authorization_endpoint": "http://" + r.Host + "/authorize",
				"token_endpoint":         "http://" + r.Host + "/token",
			})
		case r.Method == http.MethodPost && r.URL.Path == "/token":
			refreshCount.Add(1)
			if err := r.ParseForm(); err != nil {
				t.Errorf("ParseForm() error = %v", err)
				return
			}
			if got := r.Form.Get("refresh_token"); got != "refresh-old" {
				t.Errorf("refresh_token = %q, want refresh-old", got)
			}
			writeJSON(t, w, map[string]any{
				"access_token":  "oauth-new",
				"refresh_token": "refresh-new",
				"token_type":    "Bearer",
				"expires_in":    3600,
			})
		case r.Method == http.MethodDelete && r.URL.Path == "/mcp":
			deleteAuth = append(deleteAuth, r.Header.Get("Authorization"))
			if len(deleteAuth) == 1 {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.WriteHeader(http.StatusAccepted)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	home := t.TempDir()
	endpoint := server.URL + "/mcp"
	expiresAt := time.Now().Add(time.Hour).UnixMilli()
	if err := NewOAuthStoreWithMode(home, OAuthCredentialsStoreFile).Save(&OAuthTokenSet{
		ServerName:      "docs",
		ServerURL:       endpoint,
		ClientID:        "client-1",
		AccessToken:     "oauth-old",
		RefreshToken:    "refresh-old",
		ExpiresAtMillis: &expiresAt,
	}); err != nil {
		t.Fatalf("Save() error = %v", err)
	}
	client := newMCPHTTPClient(&ServerConfig{
		URL:                       endpoint,
		OAuthClientID:             "client-1",
		OAuthServerName:           "docs",
		CodexHome:                 home,
		OAuthCredentialsStoreMode: OAuthCredentialsStoreFile,
		Enabled:                   true,
	})
	client.trackHandshakeSession("abandoned-session")
	if err := client.cleanupAbandonedHandshakeSession(context.Background(), "abandoned-session"); err != nil {
		t.Fatalf("cleanupAbandonedHandshakeSession() error = %v", err)
	}
	if got := strings.Join(deleteAuth, ","); got != "Bearer oauth-old,Bearer oauth-new" {
		t.Fatalf("DELETE Authorization sequence = %q", got)
	}
	if got := refreshCount.Load(); got != 1 {
		t.Fatalf("OAuth refresh count = %d, want 1", got)
	}
}
