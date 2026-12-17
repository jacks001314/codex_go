package mcp

import (
	"strings"
	"sync"
	"time"
)

// ProtocolDiscoveryMetrics mirrors Rust codex_otel observations recorded when
// an MCP client discovers the server protocol (Rust #38634): a counter and
// duration tagged with the configured mode ("legacy" or "auto") and the
// classified outcome ("modern", "legacy", or "failure").
type ProtocolDiscoveryMetrics struct {
	Mode       string
	Outcome    string
	DurationMS int64
	// ProtocolFlagEnabled and Transport are captured from the session policy
	// and configured transport before server overrides or local stdio
	// discovery (Rust #68038). ServerKind is set for Codex Apps servers, which
	// keep their existing tags without the two session tags.
	ProtocolFlagEnabled string
	Transport           string
	ServerKind          string
}

// ProtocolDiscoveryTags carries the session-level tags recorded with MCP
// protocol discovery. Nil tags leave the metric untagged, like a hand-built
// client without a server configuration.
type ProtocolDiscoveryTags struct {
	ProtocolFlagEnabled string
	Transport           string
	CodexApps           bool
}

type protocolDiscoveryMetricsObserverFunc func(ProtocolDiscoveryMetrics)

var protocolDiscoveryMetrics struct {
	sync.Mutex
	observer protocolDiscoveryMetricsObserverFunc
}

// SetProtocolDiscoveryMetricsObserver installs the observer used to record
// MCP protocol discovery metrics. A nil observer disables recording. Go has
// no codex_otel global, so callers (tests or telemetry wiring) supply the sink.
func SetProtocolDiscoveryMetricsObserver(observer func(ProtocolDiscoveryMetrics)) {
	protocolDiscoveryMetrics.Lock()
	defer protocolDiscoveryMetrics.Unlock()
	protocolDiscoveryMetrics.observer = observer
}

func recordProtocolDiscoveryMetrics(mode string, outcome string, duration time.Duration, tags *ProtocolDiscoveryTags) {
	protocolDiscoveryMetrics.Lock()
	observer := protocolDiscoveryMetrics.observer
	protocolDiscoveryMetrics.Unlock()
	if observer == nil {
		return
	}
	metrics := ProtocolDiscoveryMetrics{
		Mode:       mode,
		Outcome:    outcome,
		DurationMS: duration.Milliseconds(),
	}
	if tags != nil {
		if tags.CodexApps {
			metrics.ServerKind = "openai_codex_apps"
		} else {
			metrics.ProtocolFlagEnabled = tags.ProtocolFlagEnabled
			metrics.Transport = tags.Transport
		}
	}
	observer(metrics)
}

// protocolDiscoveryTags mirrors Rust discovery_tags: the session default
// protocol decides protocol_flag_enabled, and the configured transport is the
// declared HTTP/stdio transport before launcher or discovery overrides.
func protocolDiscoveryTags(defaultMode MCPProtocolMode, name string, config *ServerConfig) *ProtocolDiscoveryTags {
	enabled := "false"
	if defaultMode == MCPProtocol20260728 {
		enabled = "true"
	}
	transport := "stdio"
	if config != nil && strings.TrimSpace(config.URL) != "" {
		transport = "http"
	}
	return &ProtocolDiscoveryTags{
		ProtocolFlagEnabled: enabled,
		Transport:           transport,
		CodexApps:           IsCodexAppsMCPServerName(name),
	}
}

func mcpProtocolDiscoveryModeLabel(mode MCPProtocolMode) string {
	if mode.usesModernMCPLifecycle() {
		return "auto"
	}
	return "legacy"
}
