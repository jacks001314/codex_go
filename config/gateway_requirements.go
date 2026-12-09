package config

// Managed gateway accessors.
//
// Rust parity: ConfigRequirements::gateway_enrolled plus the required
// `model_providers.gateway` definition that codex-core/src/otel_init.rs
// resolve_gateway reads for `"gateway"` OTEL exports (#66513).

// GatewayEnrolled reports whether managed policy enrolled the inference
// gateway (Rust `gateway_enrolled`). Enrollment alone is not enough to resolve
// a provider; the layer must also carry the `[gateway]` definition.
func (r *ConfigRequirements) GatewayEnrolled() bool {
	return r != nil && r.gatewayEnrollment
}

// GatewayProviderDefinition returns the managed `model_providers.gateway`
// definition using config.toml field names, or nil when no layer requires it.
func (r *ConfigRequirements) GatewayProviderDefinition() map[string]any {
	if r == nil || !r.gatewayEnrollment {
		return nil
	}
	raw, ok := r.ModelProviders["gateway"]
	if !ok {
		return nil
	}
	if typed, ok := raw.(map[string]any); ok {
		return typed
	}
	return nil
}
