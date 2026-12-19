package appserver

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"time"

	"codex_go/config"
	execserverclient "codex_go/execserver"
	"codex_go/features"
	"codex_go/turn"
)

// runtimeCapabilityDiscoveryV2Cache owns the clients and bounded V2 inventory
// cache for one turn. A replacement turn gets a fresh cache so every model step
// observes the same inventory until the turn ends (Rust #53736).
type runtimeCapabilityDiscoveryV2Cache struct {
	cache *execserverclient.ExecutorCapabilityDiscoveryV2Cache

	mu      sync.Mutex
	clients map[string]*execserverclient.Client

	executorMCPMu        sync.Mutex
	executorMCPDiscovery map[string]executorMCPDiscoveryResult
	// executorMCPPending carries the discovery started during host MCP setup so
	// the runtime build joins it instead of starting a second read (Rust #65343).
	executorMCPPending *executorMCPDiscoveryRun

	// discoveryMu guards the last published discovery snapshots. Consumers
	// compare them across steps to detect recovery or replacement without an
	// explicit refresh (Rust #62679).
	discoveryMu     sync.Mutex
	lastDiscoveryV2 []execserverclient.ExecutorCapabilityDiscoveryV2Snapshot
}

func newRuntimeCapabilityDiscoveryV2Cache() *runtimeCapabilityDiscoveryV2Cache {
	return &runtimeCapabilityDiscoveryV2Cache{
		cache:   &execserverclient.ExecutorCapabilityDiscoveryV2Cache{},
		clients: map[string]*execserverclient.Client{},
	}
}

type executorCapabilityDiscoveryV2Target struct {
	service *runtimeCapabilityDiscoveryV2Cache
	record  EnvironmentRecord
}

func (t *executorCapabilityDiscoveryV2Target) CapabilityDiscoveryInstanceID() string {
	if t == nil {
		return ""
	}
	if instanceID := strings.TrimSpace(t.record.InstanceID); instanceID != "" {
		return instanceID
	}
	return strings.TrimSpace(t.record.EnvironmentID) + "\x00" + strings.TrimSpace(t.record.ExecServerURL)
}

func (t *executorCapabilityDiscoveryV2Target) CapabilityDiscoverySessionID(ctx context.Context) (string, error) {
	return t.service.executorSessionID(ctx, t.record)
}

func (s *runtimeCapabilityDiscoveryV2Cache) executorSessionID(ctx context.Context, record EnvironmentRecord) (string, error) {
	client, err := s.client(ctx, record)
	if err != nil {
		return "", err
	}
	return client.SessionID(), nil
}

func (t *executorCapabilityDiscoveryV2Target) DiscoverCapabilitiesV2(ctx context.Context, request *execserverclient.DiscoverV2CapabilitiesParams) (*execserverclient.DiscoverV2CapabilitiesResponse, error) {
	client, err := t.service.client(ctx, t.record)
	if err != nil {
		return nil, err
	}
	return client.DiscoverCapabilitiesV2(ctx, request)
}

func (s *runtimeCapabilityDiscoveryV2Cache) client(ctx context.Context, record EnvironmentRecord) (*execserverclient.Client, error) {
	if s == nil {
		return nil, errors.New("executor discovery V2 cache is nil")
	}
	key := environmentDiscoveryV2InstanceKey(record)
	s.mu.Lock()
	if client := s.clients[key]; client != nil {
		s.mu.Unlock()
		return client, nil
	}
	s.mu.Unlock()

	connectCtx, cancel := context.WithTimeout(ctx, environmentConnectDeadlineForRecord(&record))
	defer cancel()
	var client *execserverclient.Client
	var err error
	switch {
	case record.NoiseProvider != nil:
		options := provisionedNoiseDialOptions(&record, "codex-go-capability-discovery-v2")
		options.Provisioned = record.provisionedReady()
		client, err = execserverclient.DialNoiseRendezvousClient(connectCtx, record.NoiseProvider, options)
	case recordUsesStdioTransport(&record):
		client, err = execserverclient.DialClientWithOptions(connectCtx, "", execServerClientOptions(&record, "codex-go-capability-discovery-v2"))
	default:
		client, err = execserverclient.DialClientWithOptions(connectCtx, strings.TrimSpace(record.ExecServerURL), execServerClientOptions(&record, "codex-go-capability-discovery-v2"))
	}
	if err != nil {
		return nil, err
	}

	s.mu.Lock()
	if existing := s.clients[key]; existing != nil {
		s.mu.Unlock()
		_ = client.Close()
		return existing, nil
	}
	if s.clients == nil {
		s.clients = map[string]*execserverclient.Client{}
	}
	s.clients[key] = client
	s.mu.Unlock()
	return client, nil
}

const executorDiscoveryV2MetadataTimeoutMetric = "codex.executor_discovery_v2.metadata_timeout"

// executorDiscoveryV2MetadataTimeout reports the phase and budget of a bounded
// discovery metadata timeout (Rust #69297): a lookup that expired while
// connecting or waiting on a shared probe reports connection_or_cache, while an
// environment/info RPC that timed out after it was sent reports rpc.
func executorDiscoveryV2MetadataTimeout(err error, parent context.Context) (string, time.Duration, bool) {
	if err == nil || (parent != nil && parent.Err() != nil) {
		return "", 0, false
	}
	var timedOut *execserverclient.EnvironmentInfoTimedOutError
	if errors.As(err, &timedOut) {
		return "connection_or_cache", timedOut.Timeout, true
	}
	var rpcTimedOut *execserverclient.RPCTimedOutError
	if errors.As(err, &rpcTimedOut) && rpcTimedOut.Method == execserverclient.MethodEnvironmentInfo {
		return "rpc", rpcTimedOut.Timeout, true
	}
	return "", 0, false
}

// executorDiscoveryClient resolves the executor client for one remote metadata
// lookup with one shared deadline covering connection setup, waiting for a
// shared in-flight probe, and the RPC (Rust #69297). Connection setup that
// expires before any probe is sent reports EnvironmentInfoTimedOutError so
// callers classify it as connection_or_cache; the deadline is returned so the
// metadata probe spends only the remaining budget.
func (r *RuntimeRouter) executorDiscoveryClient(ctx context.Context, cache *runtimeCapabilityDiscoveryV2Cache, record EnvironmentRecord) (*execserverclient.Client, time.Time, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	deadline := time.Now().Add(execserverclient.DiscoveryMetadataTimeout)
	connectCtx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	client, err := cache.client(connectCtx, record)
	if err != nil {
		if ctx.Err() != nil {
			return nil, deadline, ctx.Err()
		}
		if connectCtx.Err() != nil {
			return nil, deadline, &execserverclient.EnvironmentInfoTimedOutError{Timeout: execserverclient.DiscoveryMetadataTimeout}
		}
		return nil, deadline, err
	}
	return client, deadline, nil
}

// executorDiscoveryV2Support resolves the executor's environment/info metadata
// for discovery with one shared deadline covering connection setup, waiting for
// a shared in-flight probe, and the RPC (Rust #69297). Only the caller that
// sent a stalled RPC retires the connection.
func (r *RuntimeRouter) executorDiscoveryV2Support(ctx context.Context, cache *runtimeCapabilityDiscoveryV2Cache, record EnvironmentRecord) (bool, error) {
	client, deadline, err := r.executorDiscoveryClient(ctx, cache, record)
	if err != nil {
		return false, err
	}
	return client.SupportsCapabilityDiscoveryV2ForDiscoveryUntil(ctx, deadline, execserverclient.DiscoveryMetadataTimeout)
}

// recordExecutorDiscoveryV2MetadataTimeout counts one bounded discovery
// metadata timeout by phase (Rust #69297
// codex.executor_discovery_v2.metadata_timeout).
func (r *RuntimeRouter) recordExecutorDiscoveryV2MetadataTimeout(phase string) {
	if r == nil || r.services.TurnMetrics == nil {
		return
	}
	r.services.TurnMetrics.Counter(executorDiscoveryV2MetadataTimeoutMetric, 1, map[string]string{"phase": phase})
}

func environmentDiscoveryV2InstanceKey(record EnvironmentRecord) string {
	if instanceID := strings.TrimSpace(record.InstanceID); instanceID != "" {
		return instanceID
	}
	return strings.TrimSpace(record.EnvironmentID) + "\x00" + strings.TrimSpace(record.ExecServerURL)
}

// executorCapabilityDiscoveryV2ForStep acquires inert V2 inventories for the
// selected remote environments without loading their plugins or skills into the
// model. Unsupported executors keep their existing behavior.
func (r *RuntimeRouter) executorCapabilityDiscoveryV2ForStep(ctx context.Context, threadID string, params *turn.TurnStartParams, cfg *config.Config, sandboxContexts map[string]*execserverclient.FileSystemSandboxContext, cache *runtimeCapabilityDiscoveryV2Cache) *[]execserverclient.ExecutorCapabilityDiscoveryV2Snapshot {
	if r == nil || cfg == nil || cache == nil ||
		!features.Enabled(cfg.FeatureSettings(), "executor_capability_discovery_v2") ||
		r.services.Environment == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	selections := []map[string]any(nil)
	if params != nil {
		selections = params.Environments
	}
	if len(selections) == 0 {
		selections = r.threadEnvironmentSelections(threadID)
	}

	remoteEnvironmentCount := 0
	for _, selection := range selections {
		environmentID := selectionEnvironmentID(selection)
		if environmentID == "" || environmentID == execserverclient.LocalEnvironmentID {
			continue
		}
		if _, ok := r.environmentRecordForSelection(selection); ok {
			remoteEnvironmentCount++
		}
	}
	cache.cache.EnsureCapacity(remoteEnvironmentCount)

	snapshots := []execserverclient.ExecutorCapabilityDiscoveryV2Snapshot{}
	skippedIncompatibleExecutor := false
	for _, selection := range selections {
		state, stateErr := environmentConfigStateFromAnyMap(selection)
		if stateErr == nil && (state.Kind == EnvironmentConfigPending || state.Kind == EnvironmentConfigFailed) {
			continue
		}
		environmentID := selectionEnvironmentID(selection)
		if environmentID == "" || environmentID == execserverclient.LocalEnvironmentID {
			continue
		}
		record, ok := r.environmentRecordForSelection(selection)
		if !ok || record == nil {
			continue
		}
		cwd := environmentSelectionCWD(selection)
		if cwd == "" && record.CWD != nil {
			cwd = strings.TrimSpace(*record.CWD)
		}
		if !strings.HasPrefix(cwd, "file://") {
			continue
		}
		target := &executorCapabilityDiscoveryV2Target{service: cache, record: *record}
		supported, supportErr := r.executorDiscoveryV2Support(ctx, cache, *record)
		if supportErr != nil {
			// Rust #69297: report connection or cache-wait timeouts separately
			// from stalled environment/info RPCs.
			if phase, timeout, ok := executorDiscoveryV2MetadataTimeout(supportErr, ctx); ok {
				r.recordExecutorDiscoveryV2MetadataTimeout(phase)
				slog.Warn("executor discovery V2 metadata lookup timed out",
					"environment_id", environmentID,
					"phase", phase,
					"timeout_ms", timeout.Milliseconds())
			}
			snapshots = append(snapshots, executorCapabilityDiscoveryV2Failure(environmentID))
			continue
		}
		if !supported {
			skippedIncompatibleExecutor = true
			continue
		}
		request := &execserverclient.DiscoverV2CapabilitiesParams{
			CWD:     cwd,
			Sandbox: sandboxContexts[environmentID],
		}
		response, discoverErr := cache.cache.Discover(ctx, environmentID, target, request)
		if discoverErr != nil {
			snapshots = append(snapshots, executorCapabilityDiscoveryV2Failure(environmentID))
			continue
		}
		snapshots = append(snapshots, execserverclient.ExecutorCapabilityDiscoveryV2Snapshot{
			EnvironmentID: environmentID,
			Response:      response,
		})
	}
	if len(snapshots) == 0 && skippedIncompatibleExecutor {
		// Rust #62679: dropping the stored inventory refreshes MCP when the
		// thread previously had one.
		if cache.clearDiscoverySnapshots() && r.mcpRuntimes != nil {
			r.mcpRuntimes.invalidateThread(strings.TrimSpace(threadID))
		}
		// Rust #57192: an executor that only advertises the old V2 contract
		// must keep V1 discovery (and its selected roots/skills) active.
		return nil
	}
	// Rust #62679 replaces the recovered-discovery flag with snapshot
	// comparison, so recovered plugins and MCP capabilities become available
	// without an explicit refresh.
	if cache.recordDiscoverySnapshots(snapshots) && r.mcpRuntimes != nil {
		r.mcpRuntimes.invalidateThread(strings.TrimSpace(threadID))
	}
	return &snapshots
}

// recordDiscoverySnapshots stores this step's snapshots and reports whether
// the thread's discovery identity changed (Rust
// `Session::executor_capability_discovery_for_step_v2`). The slice keeps the
// cached response pointers so a cache hit compares equal and a reload,
// recovery, or error transition compares different.
func (s *runtimeCapabilityDiscoveryV2Cache) recordDiscoverySnapshots(snapshots []execserverclient.ExecutorCapabilityDiscoveryV2Snapshot) bool {
	if s == nil {
		return false
	}
	s.discoveryMu.Lock()
	defer s.discoveryMu.Unlock()
	previous := s.lastDiscoveryV2
	s.lastDiscoveryV2 = append([]execserverclient.ExecutorCapabilityDiscoveryV2Snapshot{}, snapshots...)
	if previous == nil {
		return len(snapshots) > 0
	}
	if len(previous) != len(snapshots) {
		return true
	}
	for index := range previous {
		if !execserverclient.ExecutorCapabilityDiscoveryV2SnapshotSameDiscovery(previous[index], snapshots[index]) {
			return true
		}
	}
	return false
}

// clearDiscoverySnapshots forgets the thread's published inventory and reports
// whether one was stored.
func (s *runtimeCapabilityDiscoveryV2Cache) clearDiscoverySnapshots() bool {
	if s == nil {
		return false
	}
	s.discoveryMu.Lock()
	defer s.discoveryMu.Unlock()
	had := s.lastDiscoveryV2 != nil
	s.lastDiscoveryV2 = nil
	return had
}

func executorCapabilityDiscoveryV2Failure(environmentID string) execserverclient.ExecutorCapabilityDiscoveryV2Snapshot {
	return execserverclient.ExecutorCapabilityDiscoveryV2Snapshot{
		EnvironmentID: environmentID,
		Err:           "executor discovery V2 failed",
	}
}
