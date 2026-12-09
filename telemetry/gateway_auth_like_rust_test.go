package telemetry

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"codex_go/model"
)

// gatewayTokenStub mirrors Rust's OTLP gateway test provider: it records each
// rejected credential and hands out the queued tokens in order.
type gatewayTokenStub struct {
	mu       sync.Mutex
	tokens   []string
	rejected []string
}

func (s *gatewayTokenStub) AccessToken(_ context.Context, rejected string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rejected = append(s.rejected, rejected)
	if len(s.tokens) == 0 {
		return "", errors.New("no usable saved login")
	}
	token := s.tokens[0]
	s.tokens = s.tokens[1:]
	return token, nil
}

func (s *gatewayTokenStub) rejections() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.rejected...)
}

// Mirrors Rust #66513's endpoint-binding coverage: the gateway credential may
// only travel to the one administrator-selected signal endpoint, and the
// transport keeps nothing but the batch framing from the SDK request.
func TestGatewayAuthBindsCredentialToSignalEndpointLikeRust(t *testing.T) {
	type recordedRequest struct {
		contentType   string
		contentEnc    string
		collectorKey  string
		credential    string
		authorization string
	}
	var recorded recordedRequest
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		recorded = recordedRequest{
			contentType:   request.Header.Get("Content-Type"),
			contentEnc:    request.Header.Get("Content-Encoding"),
			collectorKey:  request.Header.Get("X-Collector-Key"),
			credential:    request.Header.Get("X-Gateway-Token"),
			authorization: request.Header.Get("Authorization"),
		}
		writer.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	newTransport := func(session GatewayTokenProvider) *gatewayAuthTransport {
		return &gatewayAuthTransport{
			auth: &GatewayAuth{
				Endpoint: server.URL + "/v1/logs",
				Delivery: model.GatewayOAuthDelivery{Kind: "header", Name: "X-Gateway-Token", Scheme: "Bearer"},
				Session:  session,
			},
			next: http.DefaultTransport,
		}
	}

	t.Run("wrong destination", func(t *testing.T) {
		transport := newTransport(&gatewayTokenStub{tokens: []string{"token-1"}})
		request, err := http.NewRequest(http.MethodPost, server.URL+"/v1/metrics", nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := transport.RoundTrip(request); err == nil || !strings.Contains(err.Error(), "unexpected gateway OTLP destination") {
			t.Fatalf("RoundTrip() error = %v, want the destination rejection", err)
		}
	})

	t.Run("sdk collector credentials", func(t *testing.T) {
		for name, header := range map[string]string{
			"authorization":   "Authorization",
			"delivery header": "X-Gateway-Token",
		} {
			t.Run(name, func(t *testing.T) {
				transport := newTransport(&gatewayTokenStub{tokens: []string{"token-1"}})
				request, err := http.NewRequest(http.MethodPost, server.URL+"/v1/logs", strings.NewReader("{}"))
				if err != nil {
					t.Fatal(err)
				}
				request.Header.Set(header, "leaked")
				if _, err := transport.RoundTrip(request); err == nil || !strings.Contains(err.Error(), "unexpected gateway OTLP destination") {
					t.Fatalf("RoundTrip() error = %v, want the credential rejection", err)
				}
			})
		}
	})

	t.Run("host override", func(t *testing.T) {
		transport := newTransport(&gatewayTokenStub{tokens: []string{"token-1"}})
		request, err := http.NewRequest(http.MethodPost, server.URL+"/v1/logs", nil)
		if err != nil {
			t.Fatal(err)
		}
		request.Host = "collector.example"
		if _, err := transport.RoundTrip(request); err == nil || !strings.Contains(err.Error(), "unexpected gateway OTLP destination") {
			t.Fatalf("RoundTrip() error = %v, want the destination rejection", err)
		}
	})

	t.Run("cookie delivery", func(t *testing.T) {
		transport := &gatewayAuthTransport{
			auth: &GatewayAuth{
				Endpoint: server.URL + "/v1/logs",
				Delivery: model.GatewayOAuthDelivery{Kind: "cookie", Name: "gateway"},
				Session:  &gatewayTokenStub{tokens: []string{"token-1"}},
			},
			next: http.DefaultTransport,
		}
		request, err := http.NewRequest(http.MethodPost, server.URL+"/v1/logs", nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := transport.RoundTrip(request); err == nil || !strings.Contains(err.Error(), "requires OAuth header delivery") {
			t.Fatalf("RoundTrip() error = %v, want the header-delivery rejection", err)
		}
	})

	t.Run("encoded batch keeps only its framing", func(t *testing.T) {
		transport := newTransport(&gatewayTokenStub{tokens: []string{"token-1"}})
		request, err := http.NewRequest(http.MethodPost, server.URL+"/v1/logs", strings.NewReader("batch"))
		if err != nil {
			t.Fatal(err)
		}
		request.Header.Set("Content-Type", "application/x-protobuf")
		request.Header.Set("Content-Encoding", "gzip")
		request.Header.Set("X-Collector-Key", "collector-secret")
		response, err := transport.RoundTrip(request)
		if err != nil {
			t.Fatalf("RoundTrip() error = %v", err)
		}
		_ = response.Body.Close()
		if recorded.contentType != "application/x-protobuf" || recorded.contentEnc != "gzip" {
			t.Fatalf("batch framing = %q/%q, want the encoded batch headers", recorded.contentType, recorded.contentEnc)
		}
		if recorded.collectorKey != "" || recorded.authorization != "" {
			t.Fatalf("collector credentials survived: %#v", recorded)
		}
		if recorded.credential != "Bearer token-1" {
			t.Fatalf("gateway credential = %q, want the saved login", recorded.credential)
		}
	})
}

// Mirrors Rust #66513's replay coverage: a rejected credential is refreshed once
// and the identical log, metric, or trace batch is replayed with the new value,
// for both the default Authorization bearer and a custom gateway header.
func TestGatewayAuthReplaysIdenticalBatchesAfterUnauthorizedLikeRust(t *testing.T) {
	deliveries := []model.GatewayOAuthDelivery{
		{Kind: "header", Name: "Authorization", Scheme: "Bearer"},
		{Kind: "header", Name: "X-Gateway-Authorization", Scheme: "Gateway"},
	}
	for _, delivery := range deliveries {
		for _, signal := range []string{"logs", "metrics", "traces"} {
			t.Run(delivery.Name+"/"+signal, func(t *testing.T) {
				var mu sync.Mutex
				var credentials []string
				var bodies [][]byte
				server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
					body, _ := io.ReadAll(request.Body)
					mu.Lock()
					credentials = append(credentials, request.Header.Get(delivery.Name))
					bodies = append(bodies, body)
					attempt := len(credentials)
					mu.Unlock()
					if attempt == 1 {
						writer.WriteHeader(http.StatusUnauthorized)
						return
					}
					writer.WriteHeader(http.StatusOK)
				}))
				defer server.Close()

				endpoint := server.URL + "/v1/" + signal
				provider := &gatewayTokenStub{tokens: []string{"stale-token", "fresh-token"}}
				auth := &GatewayAuth{Endpoint: endpoint, Delivery: delivery, Session: provider}
				export := gatewayExporterForSignal(t, signal, endpoint, auth)
				if err := export(); err != nil {
					t.Fatalf("export error = %v", err)
				}
				mu.Lock()
				gotCredentials := append([]string(nil), credentials...)
				gotBodies := append([][]byte(nil), bodies...)
				mu.Unlock()
				if len(gotCredentials) != 2 {
					t.Fatalf("attempts = %d, want the rejected batch replayed once", len(gotCredentials))
				}
				scheme := delivery.HeaderScheme()
				if gotCredentials[0] != scheme+" stale-token" || gotCredentials[1] != scheme+" fresh-token" {
					t.Fatalf("credentials = %#v, want the refreshed value on the replay", gotCredentials)
				}
				if string(gotBodies[0]) != string(gotBodies[1]) {
					t.Fatal("the replay did not carry the identical encoded batch")
				}
				if rejected := provider.rejections(); len(rejected) != 2 || rejected[0] != "" || rejected[1] != "stale-token" {
					t.Fatalf("refreshed credentials = %#v, want only the rejected token refreshed", rejected)
				}
			})
		}
	}
}

// gatewayExporterForSignal builds one exporter per signal with the gateway
// transport and returns an export of a small batch for that signal.
func gatewayExporterForSignal(t *testing.T, signal, endpoint string, auth *GatewayAuth) func() error {
	t.Helper()
	switch signal {
	case "logs":
		exporter := NewOTLPLogsExporter(OTLPLogsExporterOptions{
			Endpoint: endpoint,
			Protocol: OtelHTTPProtocolBinary,
			Timeout:  5 * time.Second,
			Gateway:  auth,
		})
		if exporter == nil {
			t.Fatal("logs exporter is disabled")
		}
		request := OTLPExportLogsRequest{ResourceLogs: []OTLPResourceLogs{{
			Resource: OTLPResource{Attributes: []MetricTagValue{{Key: "service.name", Value: "codex-app-server"}}},
			ScopeLogs: []OTLPScopeLogs{{
				Scope:      OTLPScope{Name: LogsScopeName},
				LogRecords: []OTLPLogRecord{{Body: "gateway batch"}},
			}},
		}}}
		return func() error { return exporter.Export(context.Background(), request) }
	case "metrics":
		exporter := NewOTLPMetricsExporter(OTLPMetricsExporterOptions{
			Endpoint: endpoint,
			Protocol: OtelHTTPProtocolBinary,
			Timeout:  5 * time.Second,
			Gateway:  auth,
		})
		if exporter == nil {
			t.Fatal("metrics exporter is disabled")
		}
		request := sampleMetricsRequest()
		return func() error { return exporter.Export(context.Background(), request) }
	default:
		exporter := NewOTLPTracesExporter(OTLPTracesExporterOptions{
			Endpoint: endpoint,
			Protocol: OtelHTTPProtocolBinary,
			Timeout:  5 * time.Second,
			Gateway:  auth,
		})
		if exporter == nil {
			t.Fatal("traces exporter is disabled")
		}
		request := OTLPExportTracesRequest{ResourceSpans: []OTLPResourceSpans{{
			Resource: OTLPResource{Attributes: []MetricTagValue{{Key: "service.name", Value: "codex-app-server"}}},
			ScopeSpans: []OTLPScopeSpans{{
				Scope: OTLPScope{Name: TracesScopeName},
				Spans: []OTLPSpan{{
					TraceID:           "00112233445566778899aabbccddeeff",
					SpanID:            "0011223344556677",
					Name:              "app_server.request",
					StartTimeUnixNano: "1700000000000000000",
					EndTimeUnixNano:   "1700000001000000000",
					StatusCode:        SpanStatusOK,
				}},
			}},
		}}}
		return func() error { return exporter.Export(context.Background(), request) }
	}
}
