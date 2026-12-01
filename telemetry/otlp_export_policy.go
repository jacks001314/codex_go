package telemetry

import (
	"context"

	"codex_go/network"
)

// runOTLPRawExport guards an OTLP transport that cannot inspect individual
// request destinations. Rust #65070 keeps this guard for gRPC and other raw
// SDK transports while OTLP HTTP exports enforce the policy per request through
// the policy round tripper. The policy is captured when the exporter is built,
// so an exporter bound to an earlier account is revoked after a switch instead
// of exporting under the new account.
func runOTLPRawExport[T any](ctx context.Context, policy network.NetworkPolicy, operation func(context.Context) T) (T, error) {
	var zero T
	if ctx == nil {
		ctx = context.Background()
	}
	if !policy.IsScoped() {
		return operation(ctx), nil
	}
	permit, err := policy.AcquireForUnsupportedSDK()
	if err != nil {
		return zero, err
	}
	defer permit.Release()
	return network.RunWithNetworkPermit(ctx, permit, operation)
}
