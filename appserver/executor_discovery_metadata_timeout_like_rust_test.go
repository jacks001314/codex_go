package appserver

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"codex_go/config"
	execserverclient "codex_go/execserver"
	"codex_go/turn"

	"github.com/coder/websocket"
)

func discoveryMetadataTestParams() *turn.TurnStartParams {
	return &turn.TurnStartParams{
		Environments: []map[string]any{{
			"environmentId": "remote",
			"cwd":           "file:///workspace",
			"config":        environmentConfigStateToAny(EnvironmentConfigState{Kind: EnvironmentConfigReady, Config: &EnvironmentConfig{}}),
		}},
	}
}

func discoveryMetadataTestConfig() *config.Config {
	return &config.Config{Values: map[string]any{
		"features": map[string]any{"executor_capability_discovery_v2": true},
	}}
}

// Rust #69297 mcp_metadata_times_out_while_host_discovery_is_pending: an
// unanswered WebSocket handshake during executor discovery V2 must expire on
// the shared 10-second discovery deadline instead of the much longer connect
// timeout, and the timeout is reported as connection_or_cache.
func TestExecutorDiscoveryV2MetadataTimeoutBeforeProbeClassifiedLikeRust(t *testing.T) {
	previous := execserverclient.DiscoveryMetadataTimeout
	execserverclient.DiscoveryMetadataTimeout = 40 * time.Millisecond
	t.Cleanup(func() { execserverclient.DiscoveryMetadataTimeout = previous })

	// Accept the TCP connection but never complete the WebSocket handshake.
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, request *http.Request) {
		<-request.Context().Done()
	}))
	t.Cleanup(server.Close)
	serverURL := "ws" + strings.TrimPrefix(server.URL, "http")

	connectTimeoutMS := uint64(300_000)
	metrics := &executorDiscoveryMetricRecorder{}
	router := NewRuntimeRouter(RuntimeServices{
		Config:      config.NewConfigService(t.TempDir()),
		TurnMetrics: metrics,
	})
	t.Cleanup(func() { _ = router.Close() })
	if _, err := router.requireEnvironment().Add(&EnvironmentAddParams{
		EnvironmentID:    "remote",
		ExecServerURL:    serverURL,
		ConnectTimeoutMS: &connectTimeoutMS,
	}); err != nil {
		t.Fatal(err)
	}

	startedAt := time.Now()
	snapshots := router.executorCapabilityDiscoveryV2ForStep(
		context.Background(),
		"thread-discovery-timeout",
		discoveryMetadataTestParams(),
		discoveryMetadataTestConfig(),
		nil,
		newRuntimeCapabilityDiscoveryV2Cache(),
	)
	if snapshots == nil || len(*snapshots) != 1 || (*snapshots)[0].Err == "" {
		t.Fatalf("snapshots = %#v, want one failed discovery snapshot", snapshots)
	}
	if elapsed := time.Since(startedAt); elapsed > 2*time.Second {
		t.Fatalf("discovery metadata wait = %v, want the shared discovery deadline", elapsed)
	}
	assertDiscoveryMetadataTimeoutMetric(t, metrics, "connection_or_cache")
}

// Rust #69297: a stalled environment/info RPC during executor discovery V2 is
// reported as an rpc timeout and retires only the connection it probed so the
// client reconnects.
func TestExecutorDiscoveryV2MetadataRPCTimeoutRetiresConnectionLikeRust(t *testing.T) {
	previous := execserverclient.DiscoveryMetadataTimeout
	execserverclient.DiscoveryMetadataTimeout = 50 * time.Millisecond
	t.Cleanup(func() { execserverclient.DiscoveryMetadataTimeout = previous })

	var connections atomic.Int64
	reconnected := make(chan struct{}, 1)
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if connections.Add(1) > 1 {
			select {
			case reconnected <- struct{}{}:
			default:
			}
		}
		conn, err := websocket.Accept(writer, request, nil)
		if err != nil {
			return
		}
		defer conn.Close(websocket.StatusNormalClosure, "")
		for {
			_, data, err := conn.Read(context.Background())
			if err != nil {
				return
			}
			var call struct {
				ID     json.RawMessage `json:"id"`
				Method string          `json:"method"`
			}
			if json.Unmarshal(data, &call) != nil || len(call.ID) == 0 {
				continue
			}
			if call.Method != "initialize" {
				// Stall environment/info (and anything after it).
				continue
			}
			response, _ := json.Marshal(map[string]any{
				"id":     json.RawMessage(call.ID),
				"result": map[string]any{"sessionId": "stalled-executor"},
			})
			if err := conn.Write(context.Background(), websocket.MessageText, response); err != nil {
				return
			}
		}
	}))
	t.Cleanup(server.Close)
	serverURL := "ws" + strings.TrimPrefix(server.URL, "http")

	metrics := &executorDiscoveryMetricRecorder{}
	router := NewRuntimeRouter(RuntimeServices{
		Config:      config.NewConfigService(t.TempDir()),
		TurnMetrics: metrics,
	})
	t.Cleanup(func() { _ = router.Close() })
	if _, err := router.requireEnvironment().Add(&EnvironmentAddParams{
		EnvironmentID: "remote",
		ExecServerURL: serverURL,
	}); err != nil {
		t.Fatal(err)
	}

	snapshots := router.executorCapabilityDiscoveryV2ForStep(
		context.Background(),
		"thread-discovery-rpc-timeout",
		discoveryMetadataTestParams(),
		discoveryMetadataTestConfig(),
		nil,
		newRuntimeCapabilityDiscoveryV2Cache(),
	)
	if snapshots == nil || len(*snapshots) != 1 || (*snapshots)[0].Err == "" {
		t.Fatalf("snapshots = %#v, want one failed discovery snapshot", snapshots)
	}
	assertDiscoveryMetadataTimeoutMetric(t, metrics, "rpc")
	select {
	case <-reconnected:
	case <-time.After(2 * time.Second):
		t.Fatal("the stalled environment/info connection was not retired for recovery")
	}
}

func assertDiscoveryMetadataTimeoutMetric(t *testing.T, metrics *executorDiscoveryMetricRecorder, wantPhase string) {
	t.Helper()
	for _, sample := range metrics.snapshot() {
		if sample.name == executorDiscoveryV2MetadataTimeoutMetric && sample.tags["phase"] == wantPhase {
			return
		}
	}
	t.Fatalf("metrics = %#v, want %s phase %q", metrics.snapshot(), executorDiscoveryV2MetadataTimeoutMetric, wantPhase)
}
