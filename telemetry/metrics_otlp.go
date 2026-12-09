package telemetry

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/klauspost/compress/zstd"
	collectormetricspb "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	metricspb "go.opentelemetry.io/proto/otlp/metrics/v1"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"
	"google.golang.org/protobuf/proto"

	"codex_go/network"
)

// otlpMetricsTemporality mirrors Rust #51220's otlp_metrics_temporality: only a
// configured OTLP exporter (HTTP or gRPC) honors the environment preference.
// The built-in Statsig route keeps Delta. `lowmemory` selects delta for the
// counters and histograms this client exports, matching the SDK's low-memory
// selector.
func otlpMetricsTemporality(configuredOTLP bool, preference string) int {
	if !configuredOTLP {
		return otlpTemporalityDelta
	}
	switch {
	case strings.EqualFold(preference, "cumulative"):
		return otlpTemporalityCumulative
	default:
		// `delta`, `lowmemory`, unset, empty, and unknown values all keep delta.
		return otlpTemporalityDelta
	}
}

// Rust parity: codex-rs/otel/src/metrics (client.rs + config.rs) and
// codex-rs/otel/src/otlp.rs. Metrics are exported over OTLP/HTTP with DELTA
// temporality, matching the Rust client's `with_temporality(Temporality::Delta)`
// reader. The payload is the protobuf JSON mapping or, for
// `Protocol::HttpBinary`, the protobuf encoding built from the OTLP proto
// definitions.

const (
	// OTLP aggregation temporality values (opentelemetry-proto).
	otlpTemporalityDelta      = 1
	otlpTemporalityCumulative = 2

	// MetricsTemporalityPreferenceEnv selects the temporality of configured OTLP
	// metrics exporters (Rust #51220). It accepts `delta`, `cumulative`, and
	// `lowmemory` case-insensitively; unset, empty, or unrecognized values keep
	// the delta default. The built-in Statsig exporter is unaffected.
	MetricsTemporalityPreferenceEnv = "OTEL_EXPORTER_OTLP_METRICS_TEMPORALITY_PREFERENCE"

	// MetricsExporterTimeoutEnv / MetricsExporterSignalTimeoutEnv mirror the OTLP
	// timeout environment variables Rust resolves per signal
	// (OTEL_EXPORTER_OTLP_TIMEOUT / OTEL_EXPORTER_OTLP_METRICS_TIMEOUT).
	MetricsExporterTimeoutEnv       = "OTEL_EXPORTER_OTLP_TIMEOUT"
	MetricsExporterSignalTimeoutEnv = "OTEL_EXPORTER_OTLP_METRICS_TIMEOUT"

	// DefaultMetricsExportTimeout mirrors opentelemetry-otlp's default.
	DefaultMetricsExportTimeout = 10 * time.Second

	// DefaultMetricsExportInterval mirrors the periodic reader's default.
	DefaultMetricsExportInterval = 60 * time.Second

	// MetricsTransportHTTP and MetricsTransportGRPC select the OTLP transport.
	MetricsTransportHTTP = "http"
	MetricsTransportGRPC = "grpc"

	// OTLP/HTTP payload compression. The built-in Statsig route defaults to
	// zstd while explicit environment configuration is honored for every HTTP
	// exporter (Rust #61911).
	OtlpCompressionNone = ""
	OtlpCompressionZstd = "zstd"
	OtlpCompressionGzip = "gzip"

	// MetricsExporterCompressionEnv / MetricsExporterSignalCompressionEnv and
	// the matching header variables mirror the OTLP environment configuration
	// Rust's exporter reads (OTEL_EXPORTER_OTLP_COMPRESSION and the per-signal
	// overrides).
	MetricsExporterCompressionEnv       = "OTEL_EXPORTER_OTLP_COMPRESSION"
	MetricsExporterSignalCompressionEnv = "OTEL_EXPORTER_OTLP_METRICS_COMPRESSION"
	MetricsExporterHeadersEnv           = "OTEL_EXPORTER_OTLP_HEADERS"
	MetricsExporterSignalHeadersEnv     = "OTEL_EXPORTER_OTLP_METRICS_HEADERS"

	// StatsigMetricsEndpoint and StatsigMetricsAPIKeyHeader mirror
	// codex-rs/otel/src/config.rs's built-in metrics route.
	StatsigMetricsEndpoint     = "https://ab.chatgpt.com/otlp/v1/metrics"
	StatsigMetricsAPIKeyHeader = "statsig-api-key"
	StatsigMetricsAPIKey       = "client-MkRuleRQBd6qakfnDYqJVR9JuXcY57Ljly3vi5JVUIO"
)

// otlpAttribute is one OTLP key/value attribute.
type otlpAttribute struct {
	Key   string        `json:"key"`
	Value otlpAttrValue `json:"value"`
}

type otlpAttrValue struct {
	StringValue *string `json:"stringValue,omitempty"`
}

func otlpStringAttribute(key string, value string) otlpAttribute {
	text := value
	return otlpAttribute{Key: key, Value: otlpAttrValue{StringValue: &text}}
}

func otlpAttributes(tags []MetricTagValue) []otlpAttribute {
	if len(tags) == 0 {
		return nil
	}
	out := make([]otlpAttribute, 0, len(tags))
	for _, tag := range tags {
		out = append(out, otlpStringAttribute(tag.Key, tag.Value))
	}
	return out
}

type otlpNumberDataPoint struct {
	Attributes        []otlpAttribute `json:"attributes,omitempty"`
	StartTimeUnixNano string          `json:"startTimeUnixNano,omitempty"`
	TimeUnixNano      string          `json:"timeUnixNano,omitempty"`
	AsInt             *string         `json:"asInt,omitempty"`
	AsDouble          *float64        `json:"asDouble,omitempty"`
}

type otlpHistogramDataPoint struct {
	Attributes        []otlpAttribute `json:"attributes,omitempty"`
	StartTimeUnixNano string          `json:"startTimeUnixNano,omitempty"`
	TimeUnixNano      string          `json:"timeUnixNano,omitempty"`
	Count             string          `json:"count"`
	Sum               *float64        `json:"sum,omitempty"`
	BucketCounts      []string        `json:"bucketCounts,omitempty"`
	ExplicitBounds    []float64       `json:"explicitBounds,omitempty"`
}

type otlpSum struct {
	AggregationTemporality int                   `json:"aggregationTemporality,omitempty"`
	IsMonotonic            bool                  `json:"isMonotonic,omitempty"`
	DataPoints             []otlpNumberDataPoint `json:"dataPoints,omitempty"`
}

type otlpGauge struct {
	DataPoints []otlpNumberDataPoint `json:"dataPoints,omitempty"`
}

type otlpHistogram struct {
	AggregationTemporality int                      `json:"aggregationTemporality,omitempty"`
	DataPoints             []otlpHistogramDataPoint `json:"dataPoints,omitempty"`
}

type otlpMetric struct {
	Name        string         `json:"name"`
	Description string         `json:"description,omitempty"`
	Unit        string         `json:"unit,omitempty"`
	Sum         *otlpSum       `json:"sum,omitempty"`
	Gauge       *otlpGauge     `json:"gauge,omitempty"`
	Histogram   *otlpHistogram `json:"histogram,omitempty"`
}

type otlpScope struct {
	Name    string `json:"name,omitempty"`
	Version string `json:"version,omitempty"`
}

type otlpScopeMetrics struct {
	Scope   otlpScope    `json:"scope"`
	Metrics []otlpMetric `json:"metrics,omitempty"`
}

type otlpResource struct {
	Attributes []otlpAttribute `json:"attributes,omitempty"`
}

type otlpResourceMetrics struct {
	Resource     otlpResource       `json:"resource"`
	ScopeMetrics []otlpScopeMetrics `json:"scopeMetrics,omitempty"`
}

type otlpExportMetricsRequest struct {
	ResourceMetrics []otlpResourceMetrics `json:"resourceMetrics"`
}

// OTLPMetricsExporter posts encoded metric batches to one OTLP/HTTP endpoint.
type OTLPMetricsExporter struct {
	endpoint     string
	headers      map[string]string
	httpClient   HTTPDoer
	timeout      time.Duration
	requireHTTPS bool
	protocol     string
	headerHelper *otelHeadersHelper
	compression  string
}

// MetricsExporter posts one encoded batch to the configured OTLP endpoint. It
// is implemented by the OTLP/HTTP and OTLP/gRPC transports.
type MetricsExporter interface {
	Export(ctx context.Context, request OTLPExportMetricsRequest) error
	Close() error
}

// Close releases the HTTP transport; the shared client owns nothing to close.
func (e *OTLPMetricsExporter) Close() error {
	return nil
}

// OTLPMetricsExporterOptions configures the transport. An empty Endpoint
// disables the exporter.
type OTLPMetricsExporterOptions struct {
	Endpoint   string
	Headers    map[string]string
	HTTPClient HTTPDoer
	Timeout    time.Duration
	// TLS mirrors Rust's OtelTlsConfig for the OTLP HTTP exporter. A nil value
	// uses the platform roots through the default transport.
	TLS *OTLPHTTPTLSConfig
	// Protocol selects the OTLP/HTTP payload encoding: OtelHTTPProtocolJSON
	// (the default) or OtelHTTPProtocolBinary.
	Protocol string
	// HeaderHelper refreshes collector credentials from a shared helper. Its
	// headers override the static ones, and a failed refresh suspends exports
	// (Rust #61028).
	HeaderHelper *otelHeadersHelper
	// Gateway binds the HTTP transport to one managed gateway signal endpoint. It
	// replaces collector credentials and cannot be combined with HeaderHelper
	// (Rust #66513).
	Gateway *GatewayAuth
	// Compression selects the OTLP/HTTP payload encoding (OtlpCompressionNone,
	// OtlpCompressionZstd, or OtlpCompressionGzip). An empty value leaves the
	// payload uncompressed, mirroring the exporter default.
	Compression string
}

// OTLPHTTPTLSConfig mirrors codex-otel's OtelTlsConfig for OTLP HTTP: the CA
// certificate replaces the built-in roots, and a client identity enables mTLS
// over HTTPS.
type OTLPHTTPTLSConfig struct {
	CACertificate     string
	ClientCertificate string
	ClientPrivateKey  string
}

// NewOTLPMetricsExporter builds the exporter, resolving the OTLP timeout from
// the environment like Rust's resolve_otlp_timeout.
func NewOTLPMetricsExporter(options OTLPMetricsExporterOptions) *OTLPMetricsExporter {
	endpoint := strings.TrimSpace(options.Endpoint)
	if endpoint == "" {
		return nil
	}
	timeout := options.Timeout
	if timeout <= 0 {
		timeout = resolveMetricsExportTimeout()
	}
	client := options.HTTPClient
	if options.Gateway != nil && options.HeaderHelper != nil {
		logMetricsExportFailure(fmt.Errorf("gateway OAuth cannot be combined with an OTLP headers helper"))
		return nil
	}
	var requireHTTPS bool
	if client == nil {
		var err error
		if options.Gateway != nil {
			client, requireHTTPS, err = buildGatewayOTLPHTTPClient(options.TLS, timeout, options.Gateway)
		} else {
			client, requireHTTPS, err = buildOTLPHTTPClientWithRedirects(options.TLS, timeout, options.HeaderHelper == nil)
		}
		if err != nil {
			// Rust fails provider initialization on a TLS configuration error;
			// the Go client has no error channel yet, so it reports the problem
			// and stays disabled rather than exporting without the requested TLS.
			logMetricsExportFailure(err)
			return nil
		}
	}
	return &OTLPMetricsExporter{
		endpoint:     endpoint,
		headers:      cloneMetricHeaderMap(options.Headers),
		httpClient:   client,
		timeout:      timeout,
		requireHTTPS: requireHTTPS,
		protocol:     options.Protocol,
		headerHelper: options.HeaderHelper,
		compression:  options.Compression,
	}
}

// otlpExportPolicy is the application policy every OTLP HTTP export client
// enforces. Rust #47408 makes managed OTLP HTTP exports cancellable: the export
// transport carries the application policy, so a revocation aborts them.
var otlpExportPolicy struct {
	mu     sync.RWMutex
	policy network.NetworkPolicy
}

func setOTLPExportPolicy(policy network.NetworkPolicy) {
	otlpExportPolicy.mu.Lock()
	defer otlpExportPolicy.mu.Unlock()
	otlpExportPolicy.policy = policy
}

func currentOTLPExportPolicy() network.NetworkPolicy {
	otlpExportPolicy.mu.RLock()
	defer otlpExportPolicy.mu.RUnlock()
	return otlpExportPolicy.policy
}

// buildOTLPHTTPClient mirrors codex-otel's build_http_client_inner for the OTLP
// HTTP exporter: the CA certificate disables the built-in roots, and a client
// certificate/private key pair is required together and forces HTTPS.
func buildOTLPHTTPClient(tlsOptions *OTLPHTTPTLSConfig, timeout time.Duration) (HTTPDoer, bool, error) {
	return buildOTLPHTTPClientWithRedirects(tlsOptions, timeout, true)
}

// buildOTLPHTTPClientWithRedirects builds the OTLP HTTP client, optionally
// refusing redirects (a credential helper must not re-send its headers to the
// redirect target).
func buildOTLPHTTPClientWithRedirects(tlsOptions *OTLPHTTPTLSConfig, timeout time.Duration, allowRedirects bool) (HTTPDoer, bool, error) {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	client := &http.Client{Transport: transport, Timeout: timeout}
	if !allowRedirects {
		client.CheckRedirect = func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}
	}
	policy := currentOTLPExportPolicy()
	if policy.IsManaged() {
		// Rust #65070: bind the exporter to the account active when it was
		// created. A provider that drains after an account switch keeps its
		// permits revoked instead of exporting under the new account's policy.
		policy = policy.ForCurrentAccount()
	}
	if policy.IsScoped() {
		client.Transport = &network.PolicyRoundTripper{Policy: policy, Next: client.Transport}
	}
	if tlsOptions == nil {
		return client, false, nil
	}
	tlsConfig := &tls.Config{}
	if tlsOptions.CACertificate != "" {
		pem, err := os.ReadFile(tlsOptions.CACertificate)
		if err != nil {
			return nil, false, fmt.Errorf("failed to read %s: %w", tlsOptions.CACertificate, err)
		}
		roots := x509.NewCertPool()
		if !roots.AppendCertsFromPEM(pem) {
			return nil, false, fmt.Errorf("failed to parse certificate %s", tlsOptions.CACertificate)
		}
		tlsConfig.RootCAs = roots
	}
	haveCertificate := tlsOptions.ClientCertificate != ""
	havePrivateKey := tlsOptions.ClientPrivateKey != ""
	if haveCertificate != havePrivateKey {
		return nil, false, fmt.Errorf("client_certificate and client_private_key must both be provided for mTLS")
	}
	if haveCertificate {
		certificatePEM, err := os.ReadFile(tlsOptions.ClientCertificate)
		if err != nil {
			return nil, false, fmt.Errorf("failed to read %s: %w", tlsOptions.ClientCertificate, err)
		}
		privateKeyPEM, err := os.ReadFile(tlsOptions.ClientPrivateKey)
		if err != nil {
			return nil, false, fmt.Errorf("failed to read %s: %w", tlsOptions.ClientPrivateKey, err)
		}
		identity, err := tls.X509KeyPair(certificatePEM, privateKeyPEM)
		if err != nil {
			return nil, false, fmt.Errorf("failed to parse client identity using %s and %s: %w", tlsOptions.ClientCertificate, tlsOptions.ClientPrivateKey, err)
		}
		tlsConfig.Certificates = []tls.Certificate{identity}
	}
	transport.TLSClientConfig = tlsConfig
	return client, haveCertificate, nil
}

// Export posts one encoded batch.
func (e *OTLPMetricsExporter) Export(ctx context.Context, request OTLPExportMetricsRequest) error {
	if e == nil {
		return nil
	}
	if len(request.ResourceMetrics) == 0 {
		return nil
	}
	var payload []byte
	contentType := "application/json"
	if e.protocol == OtelHTTPProtocolBinary {
		encoded, err := request.protoRequest()
		if err != nil {
			return err
		}
		payload, err = proto.Marshal(encoded)
		if err != nil {
			return err
		}
		contentType = "application/x-protobuf"
	} else {
		var err error
		payload, err = request.MarshalJSON()
		if err != nil {
			return err
		}
	}
	if ctx == nil {
		ctx = context.Background()
	}
	contentEncoding := OtlpCompressionNone
	if e.compression == OtlpCompressionZstd || e.compression == OtlpCompressionGzip {
		compressed, err := compressMetricsPayload(payload, e.compression)
		if err != nil {
			return err
		}
		payload = compressed
		contentEncoding = e.compression
	}
	if e.requireHTTPS && !strings.HasPrefix(e.endpoint, "https://") {
		return fmt.Errorf("OTLP metrics endpoint %q must use HTTPS for mTLS", e.endpoint)
	}
	requestCtx, cancel := context.WithTimeout(ctx, e.timeout)
	defer cancel()
	httpRequest, err := http.NewRequestWithContext(requestCtx, http.MethodPost, e.endpoint, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	httpRequest.Header.Set("Content-Type", contentType)
	if contentEncoding != OtlpCompressionNone {
		httpRequest.Header.Set("Content-Encoding", contentEncoding)
	}
	headers := e.headers
	if e.headerHelper != nil {
		refreshed, err := e.headerHelper.headersForExport(requestCtx)
		if err != nil {
			return err
		}
		headers = mergeExportHeaders(e.headers, refreshed)
	}
	for key, value := range headers {
		httpRequest.Header.Set(key, value)
	}
	response, err := e.httpClient.Do(httpRequest)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return fmt.Errorf("OTLP metrics export returned HTTP %d", response.StatusCode)
	}
	return nil
}

// OTLPExportMetricsRequest is one encoded export batch.
type OTLPExportMetricsRequest struct {
	ResourceMetrics []OTLPResourceMetrics
}

// compressMetricsPayload encodes one OTLP/HTTP batch with the requested
// compression, mirroring opentelemetry-otlp's gzip and zstd encoders.
func compressMetricsPayload(payload []byte, compression string) ([]byte, error) {
	switch compression {
	case OtlpCompressionZstd:
		encoder, err := zstd.NewWriter(nil)
		if err != nil {
			return nil, err
		}
		defer encoder.Close()
		return encoder.EncodeAll(payload, nil), nil
	case OtlpCompressionGzip:
		var buffer bytes.Buffer
		writer := gzip.NewWriter(&buffer)
		if _, err := writer.Write(payload); err != nil {
			_ = writer.Close()
			return nil, err
		}
		if err := writer.Close(); err != nil {
			return nil, err
		}
		return buffer.Bytes(), nil
	default:
		return payload, nil
	}
}

// normalizeOTLPCompression maps an OTLP compression environment value onto the
// supported encodings; `none`, empty, and unrecognized values leave the payload
// uncompressed like the SDK's parser.
func normalizeOTLPCompression(value string) string {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case OtlpCompressionZstd:
		return OtlpCompressionZstd
	case OtlpCompressionGzip:
		return OtlpCompressionGzip
	default:
		return OtlpCompressionNone
	}
}

// resolveOTLPHTTPCompression mirrors Rust #61911: explicit OTLP compression or
// header configuration is left to the operator, otherwise the built-in Statsig
// route defaults to Zstandard and a configured exporter stays uncompressed.
func resolveOTLPHTTPCompression(statsig bool) string {
	for _, key := range []string{MetricsExporterSignalCompressionEnv, MetricsExporterCompressionEnv} {
		if value, ok := os.LookupEnv(key); ok {
			return normalizeOTLPCompression(value)
		}
	}
	if !statsig {
		return OtlpCompressionNone
	}
	for _, key := range []string{MetricsExporterSignalHeadersEnv, MetricsExporterHeadersEnv} {
		if _, ok := os.LookupEnv(key); ok {
			return OtlpCompressionNone
		}
	}
	return OtlpCompressionZstd
}

// OTLPResourceMetrics groups the resource, scope, and metrics of one batch.
type OTLPResourceMetrics struct {
	Resource     OTLPResource
	ScopeMetrics []OTLPScopeMetrics
}

type OTLPResource struct {
	Attributes []MetricTagValue
}

type OTLPScopeMetrics struct {
	Scope   OTLPScope
	Metrics []OTLPMetric
}

type OTLPScope struct {
	Name    string
	Version string
}

// OTLPMetric is one exported instrument.
type OTLPMetric struct {
	Name        string
	Description string
	Unit        string
	Sum         []OTLPNumberDataPoint
	Gauge       []OTLPNumberDataPoint
	Histogram   []OTLPHistogramDataPoint
	Monotonic   bool
	Temporality int
}

type OTLPNumberDataPoint struct {
	Attributes        []MetricTagValue
	StartTimeUnixNano string
	TimeUnixNano      string
	AsInt             *int64
	AsDouble          *float64
}

type OTLPHistogramDataPoint struct {
	Attributes        []MetricTagValue
	StartTimeUnixNano string
	TimeUnixNano      string
	Count             int64
	Sum               *float64
	BucketCounts      []int64
	ExplicitBounds    []float64
}

// MarshalJSON encodes the request into the OTLP JSON shape (int64 fields are
// strings, as the protobuf JSON mapping requires).
func (r OTLPExportMetricsRequest) MarshalJSON() ([]byte, error) {
	resourceMetrics := make([]otlpResourceMetrics, 0, len(r.ResourceMetrics))
	for _, resource := range r.ResourceMetrics {
		encodedResource := otlpResource{Attributes: otlpAttributes(resource.Resource.Attributes)}
		scopeMetrics := make([]otlpScopeMetrics, 0, len(resource.ScopeMetrics))
		for _, scoped := range resource.ScopeMetrics {
			metrics := make([]otlpMetric, 0, len(scoped.Metrics))
			for _, metric := range scoped.Metrics {
				encoded, err := metric.otlpJSON()
				if err != nil {
					return nil, err
				}
				metrics = append(metrics, encoded)
			}
			scopeMetrics = append(scopeMetrics, otlpScopeMetrics{
				Scope:   otlpScope{Name: scoped.Scope.Name, Version: scoped.Scope.Version},
				Metrics: metrics,
			})
		}
		resourceMetrics = append(resourceMetrics, otlpResourceMetrics{
			Resource:     encodedResource,
			ScopeMetrics: scopeMetrics,
		})
	}
	return json.Marshal(struct {
		ResourceMetrics []otlpResourceMetrics `json:"resourceMetrics"`
	}{ResourceMetrics: resourceMetrics})
}

func (m OTLPMetric) otlpJSON() (otlpMetric, error) {
	switch {
	case m.Sum != nil && m.Histogram == nil && m.Gauge == nil:
		dataPoints, err := otlpNumberDataPoints(m.Sum)
		if err != nil {
			return otlpMetric{}, err
		}
		temporality := m.Temporality
		if temporality == 0 {
			temporality = otlpTemporalityDelta
		}
		return otlpMetric{
			Name:        m.Name,
			Description: m.Description,
			Unit:        m.Unit,
			Sum:         &otlpSum{AggregationTemporality: temporality, IsMonotonic: m.Monotonic, DataPoints: dataPoints},
		}, nil
	case m.Gauge != nil && m.Sum == nil && m.Histogram == nil:
		dataPoints, err := otlpNumberDataPoints(m.Gauge)
		if err != nil {
			return otlpMetric{}, err
		}
		return otlpMetric{Name: m.Name, Description: m.Description, Unit: m.Unit, Gauge: &otlpGauge{DataPoints: dataPoints}}, nil
	case m.Histogram != nil && m.Sum == nil && m.Gauge == nil:
		temporality := m.Temporality
		if temporality == 0 {
			temporality = otlpTemporalityDelta
		}
		dataPoints := make([]otlpHistogramDataPoint, 0, len(m.Histogram))
		for _, dataPoint := range m.Histogram {
			bucketCounts := make([]string, 0, len(dataPoint.BucketCounts))
			for _, count := range dataPoint.BucketCounts {
				bucketCounts = append(bucketCounts, strconv.FormatInt(count, 10))
			}
			dataPoints = append(dataPoints, otlpHistogramDataPoint{
				Attributes:        otlpAttributes(dataPoint.Attributes),
				StartTimeUnixNano: dataPoint.StartTimeUnixNano,
				TimeUnixNano:      dataPoint.TimeUnixNano,
				Count:             strconv.FormatInt(dataPoint.Count, 10),
				Sum:               dataPoint.Sum,
				BucketCounts:      bucketCounts,
				ExplicitBounds:    dataPoint.ExplicitBounds,
			})
		}
		return otlpMetric{
			Name:        m.Name,
			Description: m.Description,
			Unit:        m.Unit,
			Histogram:   &otlpHistogram{AggregationTemporality: temporality, DataPoints: dataPoints},
		}, nil
	default:
		return otlpMetric{}, fmt.Errorf("OTLP metric %q must carry exactly one instrument", m.Name)
	}
}

func otlpNumberDataPoints(dataPoints []OTLPNumberDataPoint) ([]otlpNumberDataPoint, error) {
	out := make([]otlpNumberDataPoint, 0, len(dataPoints))
	for _, dataPoint := range dataPoints {
		encoded := otlpNumberDataPoint{
			Attributes:        otlpAttributes(dataPoint.Attributes),
			StartTimeUnixNano: dataPoint.StartTimeUnixNano,
			TimeUnixNano:      dataPoint.TimeUnixNano,
			AsDouble:          dataPoint.AsDouble,
		}
		if dataPoint.AsInt != nil {
			text := strconv.FormatInt(*dataPoint.AsInt, 10)
			encoded.AsInt = &text
		}
		out = append(out, encoded)
	}
	return out, nil
}

// protoRequest converts the internal batch into the OTLP protobuf message used
// by the OTLP/HTTP binary transport. The payload is built from the authoritative
// OTLP proto definitions instead of a hand-encoded layout, so the field numbers
// and types match what a collector expects.
func (r OTLPExportMetricsRequest) protoRequest() (*collectormetricspb.ExportMetricsServiceRequest, error) {
	request := &collectormetricspb.ExportMetricsServiceRequest{}
	for _, resource := range r.ResourceMetrics {
		scopeMetrics := make([]*metricspb.ScopeMetrics, 0, len(resource.ScopeMetrics))
		for _, scoped := range resource.ScopeMetrics {
			metrics := make([]*metricspb.Metric, 0, len(scoped.Metrics))
			for _, metric := range scoped.Metrics {
				encoded, err := metric.protoMetric()
				if err != nil {
					return nil, err
				}
				metrics = append(metrics, encoded)
			}
			scopeMetrics = append(scopeMetrics, &metricspb.ScopeMetrics{
				Scope:   &commonpb.InstrumentationScope{Name: scoped.Scope.Name, Version: scoped.Scope.Version},
				Metrics: metrics,
			})
		}
		request.ResourceMetrics = append(request.ResourceMetrics, &metricspb.ResourceMetrics{
			Resource:     &resourcepb.Resource{Attributes: protoAttributes(resource.Resource.Attributes)},
			ScopeMetrics: scopeMetrics,
		})
	}
	return request, nil
}

func (m OTLPMetric) protoMetric() (*metricspb.Metric, error) {
	metric := &metricspb.Metric{Name: m.Name, Description: m.Description, Unit: m.Unit}
	switch {
	case m.Sum != nil && m.Histogram == nil && m.Gauge == nil:
		dataPoints, err := protoNumberDataPoints(m.Sum)
		if err != nil {
			return nil, err
		}
		metric.Data = &metricspb.Metric_Sum{Sum: &metricspb.Sum{
			DataPoints:             dataPoints,
			AggregationTemporality: protoTemporality(m.Temporality),
			IsMonotonic:            m.Monotonic,
		}}
	case m.Gauge != nil && m.Sum == nil && m.Histogram == nil:
		dataPoints, err := protoNumberDataPoints(m.Gauge)
		if err != nil {
			return nil, err
		}
		metric.Data = &metricspb.Metric_Gauge{Gauge: &metricspb.Gauge{DataPoints: dataPoints}}
	case m.Histogram != nil && m.Sum == nil && m.Gauge == nil:
		dataPoints := make([]*metricspb.HistogramDataPoint, 0, len(m.Histogram))
		for _, dataPoint := range m.Histogram {
			startTime, err := parseUnixNano(dataPoint.StartTimeUnixNano)
			if err != nil {
				return nil, fmt.Errorf("OTLP metric %q start time: %w", m.Name, err)
			}
			timeNano, err := parseUnixNano(dataPoint.TimeUnixNano)
			if err != nil {
				return nil, fmt.Errorf("OTLP metric %q time: %w", m.Name, err)
			}
			bucketCounts := make([]uint64, 0, len(dataPoint.BucketCounts))
			for _, count := range dataPoint.BucketCounts {
				if count < 0 {
					return nil, fmt.Errorf("OTLP metric %q has a negative bucket count", m.Name)
				}
				bucketCounts = append(bucketCounts, uint64(count))
			}
			dataPoints = append(dataPoints, &metricspb.HistogramDataPoint{
				Attributes:        protoAttributes(dataPoint.Attributes),
				StartTimeUnixNano: startTime,
				TimeUnixNano:      timeNano,
				Count:             uint64(dataPoint.Count),
				Sum:               dataPoint.Sum,
				BucketCounts:      bucketCounts,
				ExplicitBounds:    dataPoint.ExplicitBounds,
			})
		}
		metric.Data = &metricspb.Metric_Histogram{Histogram: &metricspb.Histogram{
			DataPoints:             dataPoints,
			AggregationTemporality: protoTemporality(m.Temporality),
		}}
	default:
		return nil, fmt.Errorf("OTLP metric %q must carry exactly one instrument", m.Name)
	}
	return metric, nil
}

func protoNumberDataPoints(dataPoints []OTLPNumberDataPoint) ([]*metricspb.NumberDataPoint, error) {
	out := make([]*metricspb.NumberDataPoint, 0, len(dataPoints))
	for _, dataPoint := range dataPoints {
		startTime, err := parseUnixNano(dataPoint.StartTimeUnixNano)
		if err != nil {
			return nil, err
		}
		timeNano, err := parseUnixNano(dataPoint.TimeUnixNano)
		if err != nil {
			return nil, err
		}
		point := &metricspb.NumberDataPoint{
			Attributes:        protoAttributes(dataPoint.Attributes),
			StartTimeUnixNano: startTime,
			TimeUnixNano:      timeNano,
		}
		switch {
		case dataPoint.AsInt != nil:
			point.Value = &metricspb.NumberDataPoint_AsInt{AsInt: *dataPoint.AsInt}
		case dataPoint.AsDouble != nil:
			point.Value = &metricspb.NumberDataPoint_AsDouble{AsDouble: *dataPoint.AsDouble}
		}
		out = append(out, point)
	}
	return out, nil
}

func protoAttributes(tags []MetricTagValue) []*commonpb.KeyValue {
	if len(tags) == 0 {
		return nil
	}
	out := make([]*commonpb.KeyValue, 0, len(tags))
	for _, tag := range tags {
		out = append(out, &commonpb.KeyValue{
			Key:   tag.Key,
			Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: tag.Value}},
		})
	}
	return out
}

func protoTemporality(temporality int) metricspb.AggregationTemporality {
	if temporality == 0 || temporality == otlpTemporalityDelta {
		return metricspb.AggregationTemporality_AGGREGATION_TEMPORALITY_DELTA
	}
	return metricspb.AggregationTemporality(temporality)
}

func parseUnixNano(value string) (uint64, error) {
	if value == "" {
		return 0, nil
	}
	return strconv.ParseUint(value, 10, 64)
}

// resolveMetricsExportTimeout mirrors otlp::resolve_otlp_timeout for the
// metrics signal.
func resolveMetricsExportTimeout() time.Duration {
	if timeout, ok := readMetricsTimeoutEnv(MetricsExporterSignalTimeoutEnv); ok {
		return timeout
	}
	if timeout, ok := readMetricsTimeoutEnv(MetricsExporterTimeoutEnv); ok {
		return timeout
	}
	return DefaultMetricsExportTimeout
}

func readMetricsTimeoutEnv(name string) (time.Duration, bool) {
	value := strings.TrimSpace(os.Getenv(name))
	if value == "" {
		return 0, false
	}
	milliseconds, err := strconv.ParseInt(value, 10, 64)
	if err != nil || milliseconds < 0 {
		return 0, false
	}
	return time.Duration(milliseconds) * time.Millisecond, true
}

func cloneMetricHeaderMap(headers map[string]string) map[string]string {
	if len(headers) == 0 {
		return nil
	}
	cloned := make(map[string]string, len(headers))
	for key, value := range headers {
		cloned[key] = value
	}
	return cloned
}

// logMetricsExportFailure records a dropped batch (the OTLP SDK drops a payload
// whose export fails rather than blocking the recorder).
func logMetricsExportFailure(err error) {
	if err == nil {
		return
	}
	slog.Warn("failed to export OTEL metrics", "error", err)
}
