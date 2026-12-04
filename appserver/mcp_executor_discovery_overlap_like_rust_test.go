package appserver

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"codex_go/config"
	"codex_go/session"
	"codex_go/turn"

	"github.com/coder/websocket"
)

// Rust #65343: an MCP refresh used to wait for host setup before reading the
// remote executor's MCP configuration, so a capability cache miss ran the two
// remote reads back to back. The read now starts during host setup, keeps its
// timeout gated on host completion, and is joined before the runtime projects
// the discovered servers.
func TestExecutorMCPDiscoveryOverlapsHostMCPSetupLikeRust(t *testing.T) {
	discoverArrived := make(chan struct{})
	configArrived := make(chan struct{})
	var discoverOnce, configOnce sync.Once
	var serialized atomic.Bool
	waitFor := func(signal <-chan struct{}) bool {
		select {
		case <-signal:
			return true
		case <-time.After(2 * time.Second):
			return false
		}
	}

	// A real executor answers requests concurrently, so a held reply must not stop
	// the connection from delivering the next call; an inline reply here would fake
	// the serialization this test rules out.
	var writeMu sync.Mutex
	writeCall := func(conn *websocket.Conn, id json.RawMessage, result map[string]any) {
		response, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "result": result})
		if err != nil {
			return
		}
		writeMu.Lock()
		defer writeMu.Unlock()
		_ = conn.Write(context.Background(), websocket.MessageText, response)
	}
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		conn, err := websocket.Accept(writer, request, nil)
		if err != nil {
			return
		}
		defer conn.Close(websocket.StatusNormalClosure, "")
		for {
			_, data, readErr := conn.Read(context.Background())
			if readErr != nil {
				return
			}
			var call struct {
				ID     json.RawMessage `json:"id"`
				Method string          `json:"method"`
			}
			if json.Unmarshal(data, &call) != nil || len(call.ID) == 0 {
				continue
			}
			var payload map[string]any
			switch call.Method {
			case "initialize":
				payload = map[string]any{"jsonrpc": "2.0", "id": call.ID, "result": map[string]any{
					"sessionId": "overlap-executor",
					"environmentInfo": map[string]any{
						"shell":           map[string]any{"name": "bash", "path": "/bin/bash"},
						"executorVersion": "0.164.0",
						"capabilities":    map[string]any{"capabilityDiscoveryV2": true, "environmentConfigRead": true},
					},
				}}
			case "capabilities/discoverV2":
				discoverOnce.Do(func() { close(discoverArrived) })
				// Host setup must not finish before the executor read is in flight.
				go func() {
					if !waitFor(configArrived) {
						serialized.Store(true)
					}
					writeCall(conn, call.ID, map[string]any{"plugins": []any{}, "skills": []any{}, "warnings": []any{}})
				}()
				continue
			case "environmentConfig/read":
				configOnce.Do(func() { close(configArrived) })
				go func() {
					if !waitFor(discoverArrived) {
						serialized.Store(true)
					}
					writeCall(conn, call.ID, map[string]any{
						"codexHomeDir": "/executor",
						"hostname":     "overlap-host",
						"config": map[string]any{
							"layers": []any{map[string]any{"toml": `
[mcp_servers.overlap]
url = "http://overlap.invalid/mcp"
enabled = false
`}},
							"cloudInsertionIndex": 0,
						},
						"requirements": map[string]any{"layers": []any{}, "cloudInsertionIndex": 0},
					})
				}()
				continue
			default:
				payload = map[string]any{"jsonrpc": "2.0", "id": call.ID, "result": map[string]any{}}
			}
			response, marshalErr := json.Marshal(payload)
			if marshalErr != nil {
				return
			}
			writeMu.Lock()
			writeErr := conn.Write(context.Background(), websocket.MessageText, response)
			writeMu.Unlock()
			if writeErr != nil {
				return
			}
		}
	}))
	t.Cleanup(server.Close)
	serverURL := "ws" + strings.TrimPrefix(server.URL, "http")

	home := t.TempDir()
	if err := os.WriteFile(config.ConfigPath(home), []byte("[features]\nexecutor_capability_discovery_v2 = true\n"), 0o600); err != nil {
		t.Fatalf("WriteFile(config) error = %v", err)
	}
	store := session.NewStore(t.TempDir())
	now := time.Now().UTC()
	threadID := "thread-executor-mcp-overlap"
	if err := store.Create(&session.Record{
		ID: session.ThreadID(threadID), SessionID: threadID,
		CreatedAt: now, UpdatedAt: now, RecencyAt: now,
		Metadata: session.Metadata{CWD: t.TempDir()},
	}); err != nil {
		t.Fatal(err)
	}
	manager := NewEnvironmentManager(EnvironmentShellInfo{Name: "sh", Path: "/bin/sh"}, "/workspace")
	if _, err := manager.Add(&EnvironmentAddParams{EnvironmentID: "remote", ExecServerURL: serverURL}); err != nil {
		t.Fatal(err)
	}
	cwd := t.TempDir()
	router := NewRuntimeRouter(RuntimeServices{
		Config:       config.NewConfigService(home),
		Environment:  manager,
		ThreadRouter: NewRouter(store),
		DefaultCWD:   cwd,
	})
	t.Cleanup(func() { _ = router.Close() })

	params := &turn.TurnStartParams{
		ThreadID: threadID,
		Model:    defaultModelForAppTurn(),
		Environments: []map[string]any{{
			"environmentId": "remote",
			"cwd":           "file:///repo",
			"config":        environmentConfigStateToAny(EnvironmentConfigState{Kind: EnvironmentConfigReady, Config: &EnvironmentConfig{}}),
		}},
	}
	// The runtime resolves this turn's environment selections from the active turn,
	// so register the params before the tool router and the MCP runtime run.
	if err := router.threads.RegisterTurn(threadID, "turn-overlap", nil, time.Now().UnixMilli(), params); err != nil {
		t.Fatalf("RegisterTurn() error = %v", err)
	}
	if _, err := router.toolRouterForTurn(cwd, params, "turn-overlap"); err != nil {
		t.Fatalf("toolRouterForTurn() error = %v", err)
	}
	if _, managed := router.managedMCPServiceForThread(threadID, nil); !managed {
		t.Fatal("thread MCP runtime is not managed")
	}
	if serialized.Load() {
		t.Fatal("the executor MCP read and host MCP setup ran back to back")
	}

	cache := router.threads.capabilityDiscoveryV2Cache(threadID)
	cache.executorMCPMu.Lock()
	found := false
	for _, result := range cache.executorMCPDiscovery {
		for _, discovered := range result.servers {
			if discovered.name == "overlap" {
				found = true
			}
		}
	}
	cache.executorMCPMu.Unlock()
	if !found {
		t.Fatal("the discovered executor MCP server is missing before the runtime projection")
	}
}
