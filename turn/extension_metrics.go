package turn

import "context"

// ExtensionMetrics mirrors Rust's codex-extension-api ExtensionMetrics
// (Rust #59295, #70565). A step context exposes this interface only while the
// session has an active metrics exporter; extensions receive nil otherwise.
type ExtensionMetrics interface {
	Counter(name string, inc int, tags map[string]string)
	Histogram(name string, value int, tags map[string]string)
	HistogramWithBounds(name string, value int, boundaries []float64, tags map[string]string)
}

type extensionMetricsKey struct{}

// WithExtensionMetrics attaches the step's session telemetry metrics surface
// to ctx. A nil metrics value leaves the step without extension metrics.
func WithExtensionMetrics(ctx context.Context, metrics ExtensionMetrics) context.Context {
	if ctx == nil || metrics == nil {
		return ctx
	}
	return context.WithValue(ctx, extensionMetricsKey{}, metrics)
}

// ExtensionMetricsFromContext returns the step's extension metrics, or nil when
// the session has no active metrics exporter.
func ExtensionMetricsFromContext(ctx context.Context) ExtensionMetrics {
	if ctx == nil {
		return nil
	}
	metrics, _ := ctx.Value(extensionMetricsKey{}).(ExtensionMetrics)
	return metrics
}
