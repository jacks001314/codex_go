package turn

import (
	"context"

	"codex_go/tool"
)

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

// StepMetricsInvocationContextKey carries the issuing step's ExtensionMetrics
// through Code Mode's detached cells and nested tool invocations. Rust extensions
// capture Arc<dyn ExtensionMetrics> when the step tool plan is built, so a cell
// that outlives the original context still attributes its extension observations
// to the step that started it (#70850).
const StepMetricsInvocationContextKey = "step_extension_metrics"

// ExtensionMetricsForInvocation resolves metrics from the live step context
// first, then from the invocation value retained for detached Code Mode cells.
func ExtensionMetricsForInvocation(ctx context.Context, invocationContext map[string]any) ExtensionMetrics {
	if metrics := ExtensionMetricsFromContext(ctx); metrics != nil {
		return metrics
	}
	if invocationContext == nil {
		return nil
	}
	metrics, _ := invocationContext[StepMetricsInvocationContextKey].(ExtensionMetrics)
	return metrics
}

// CaptureStepMetrics retains the current step's extension metrics on a newly
// materialized invocation. The dispatcher calls it before any tool executes;
// Code Mode cells then clone this value into callbacks that run after the
// original sampling context has ended.
func CaptureStepMetrics(ctx context.Context, invocation *tool.Invocation) {
	if invocation == nil || ctx == nil {
		return
	}
	metrics := ExtensionMetricsFromContext(ctx)
	if metrics == nil {
		return
	}
	if invocation.Context == nil {
		invocation.Context = map[string]any{}
	}
	invocation.Context[StepMetricsInvocationContextKey] = metrics
}
