package appserver

import (
	"context"
	"strings"
	"testing"
	"time"

	"codex_go/plugin"
	"codex_go/telemetry"
)

// pluginTelemetrySink records only the plugin lifecycle events these tests
// assert on, so the router's analytics call sites need no other wiring.
type pluginTelemetrySink struct {
	installed   chan telemetry.CodexPluginEventRequest
	uninstalled chan telemetry.CodexPluginEventRequest
	failed      chan telemetry.CodexPluginInstallFailedEventRequest
}

func (s *pluginTelemetrySink) TrackCodexPluginInstalledEvent(_ context.Context, event telemetry.CodexPluginEventRequest) {
	s.installed <- event
}

func (s *pluginTelemetrySink) TrackCodexPluginUninstalledEvent(_ context.Context, event telemetry.CodexPluginEventRequest) {
	s.uninstalled <- event
}

func (s *pluginTelemetrySink) TrackCodexPluginEnabledEvent(context.Context, telemetry.CodexPluginEventRequest) {
}

func (s *pluginTelemetrySink) TrackCodexPluginDisabledEvent(context.Context, telemetry.CodexPluginEventRequest) {
}

func (s *pluginTelemetrySink) TrackCodexPluginInstallFailedEvent(_ context.Context, event telemetry.CodexPluginInstallFailedEventRequest) {
	s.failed <- event
}

func (s *pluginTelemetrySink) TrackCodexPluginMeasurementsEvent(context.Context, telemetry.CodexPluginMeasurementsInput) {
}

// TrackCodexTurnEvent satisfies the wider TurnEventSink the router stores.
func (s *pluginTelemetrySink) TrackCodexTurnEvent(context.Context, telemetry.CodexTurnEventRequest) {}

func (s *pluginTelemetrySink) nextEvent(t *testing.T, events chan telemetry.CodexPluginEventRequest) telemetry.CodexPluginEventRequest {
	t.Helper()
	select {
	case event := <-events:
		return event
	case <-time.After(time.Second):
		t.Fatal("no plugin event recorded")
		return telemetry.CodexPluginEventRequest{}
	}
}

func (s *pluginTelemetrySink) nextFailed(t *testing.T) telemetry.CodexPluginInstallFailedEventRequest {
	t.Helper()
	select {
	case event := <-s.failed:
		return event
	case <-time.After(time.Second):
		t.Fatal("no plugin install-failed event recorded")
		return telemetry.CodexPluginInstallFailedEventRequest{}
	}
}

// Rust #65330: a successful remote install reports the archive verification
// outcome in the installed event, flattened next to the plugin identity.
func TestPluginInstalledEventCarriesArchiveVerificationLikeRust(t *testing.T) {
	sink := &pluginTelemetrySink{installed: make(chan telemetry.CodexPluginEventRequest, 4), uninstalled: make(chan telemetry.CodexPluginEventRequest, 4), failed: make(chan telemetry.CodexPluginInstallFailedEventRequest, 4)}
	router := &RuntimeRouter{services: RuntimeServices{Analytics: sink}}
	detail := &plugin.PluginDetail{Summary: plugin.PluginSummary{
		ID:              "sample@debug",
		Name:            "sample",
		MarketplaceName: "debug",
		RemotePluginID:  "remote-sample",
	}}
	router.emitPluginStateAnalyticsEventWithTelemetry(
		nil,
		"connection-1",
		telemetry.CodexPluginInstalledEventType,
		detail,
		plugin.PluginInstallTelemetryInstalled(plugin.PluginArchiveVerified),
	)
	event := sink.nextEvent(t, sink.installed)
	if event.EventParams.ArchiveVerification == nil || *event.EventParams.ArchiveVerification != "verified" {
		t.Fatalf("archive_verification = %v, want verified", event.EventParams.ArchiveVerification)
	}
	if event.EventParams.PluginReleaseID != nil {
		t.Fatalf("plugin_release_id = %v, want omitted for a successful install", *event.EventParams.PluginReleaseID)
	}

	// A release without signing metadata reports not_required.
	router.emitPluginStateAnalyticsEventWithTelemetry(
		nil,
		"connection-1",
		telemetry.CodexPluginInstalledEventType,
		detail,
		plugin.PluginInstallTelemetryInstalled(plugin.PluginArchiveNotRequired),
	)
	event = sink.nextEvent(t, sink.installed)
	if event.EventParams.ArchiveVerification == nil || *event.EventParams.ArchiveVerification != "not_required" {
		t.Fatalf("archive_verification = %v, want not_required", event.EventParams.ArchiveVerification)
	}

	// Lifecycle events that never touched an archive leave the field out.
	router.emitPluginStateAnalyticsEvent(nil, "connection-1", telemetry.CodexPluginUninstalledEventType, detail)
	uninstalled := sink.nextEvent(t, sink.uninstalled)
	if uninstalled.EventParams.ArchiveVerification != nil || uninstalled.EventParams.PluginReleaseID != nil {
		t.Fatalf("uninstall event carried archive fields: %#v", uninstalled.EventParams)
	}
}

// Rust #65330: a verification failure reports its own error type with the
// bounded failure code as the sub-error type, so it can be told apart from the
// other bundle errors.
func TestPluginInstallFailedEventClassifiesArchiveVerificationLikeRust(t *testing.T) {
	sink := &pluginTelemetrySink{installed: make(chan telemetry.CodexPluginEventRequest, 4), uninstalled: make(chan telemetry.CodexPluginEventRequest, 4), failed: make(chan telemetry.CodexPluginInstallFailedEventRequest, 4)}
	router := &RuntimeRouter{services: RuntimeServices{Analytics: sink}}
	params := &plugin.PluginInstallParams{PluginName: "sample", RemoteMarketplaceName: "debug"}
	_, _, err := plugin.VerifyPluginArchive([]byte("archive"), plugin.PluginArchiveSigning{Malformed: true}, nil)
	if err == nil {
		t.Fatal("malformed signing metadata verified")
	}
	router.emitPluginInstallFailedAnalyticsEvent(nil, "connection-1", params, err)

	event := sink.nextFailed(t)
	if event.EventParams.ErrorType != plugin.RemoteBundleArchiveVerificationErrorType {
		t.Fatalf("error_type = %q, want %q", event.EventParams.ErrorType, plugin.RemoteBundleArchiveVerificationErrorType)
	}
	if event.EventParams.SubErrorType == nil || *event.EventParams.SubErrorType != plugin.PluginArchiveMalformedMetadataCode {
		t.Fatalf("sub_error_type = %v, want %q", event.EventParams.SubErrorType, plugin.PluginArchiveMalformedMetadataCode)
	}

	// A signature mismatch keeps its own bounded code.
	if _, sub, _ := plugin.PluginInstallTelemetryArchiveFailed("digest_mismatch", ""); sub != "digest_mismatch" {
		t.Fatalf("sub error = %q, want digest_mismatch", sub)
	}

	// Non-verification failures keep the store categories and no sub type.
	router.emitPluginInstallFailedAnalyticsEvent(nil, "connection-1", params, plugin.ErrInvalidPluginRequest)
	storeEvent := sink.nextFailed(t)
	if storeEvent.EventParams.ErrorType != "store_invalid" {
		t.Fatalf("store error_type = %q, want store_invalid", storeEvent.EventParams.ErrorType)
	}
	if storeEvent.EventParams.SubErrorType != nil {
		t.Fatalf("store sub_error_type = %v, want omitted", *storeEvent.EventParams.SubErrorType)
	}
}

// The catalog plugin id wins over the requested id for bundle events, which is
// Rust's `PluginInstallTelemetry::remote_plugin_id`.
func TestRemotePluginIDForTelemetryLikeRust(t *testing.T) {
	if got := plugin.RemotePluginIDForTelemetry("requested", "catalog"); got != "catalog" {
		t.Fatalf("remote id = %q, want catalog", got)
	}
	if got := plugin.RemotePluginIDForTelemetry("requested", "  "); got != "requested" {
		t.Fatalf("remote id = %q, want the requested fallback", got)
	}
	if !strings.Contains(plugin.RemoteBundleArchiveVerificationErrorType, "archive_verification") {
		t.Fatalf("error type = %q", plugin.RemoteBundleArchiveVerificationErrorType)
	}
}
