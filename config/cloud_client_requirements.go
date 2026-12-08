package config

import (
	"errors"
	"reflect"
)

// cloudManagedExecutionRequirementsMessage is Rust cloud_backend auth.rs's
// rejection for managed requirements a Cloud connection cannot enforce.
const cloudManagedExecutionRequirementsMessage = "Cloud cannot enforce managed execution requirements"

// CloudClientRequirements mirrors Rust cloud_backend::client_requirements: the
// managed requirements a Cloud connection tolerates. A CLI-selected Cloud
// thread runs on the server's task policy, so workspace-scoped policy (hooks,
// apps, exec rules, auto review, Guardian policy, and every feature toggle
// except the hook ones) is dropped before device policy is checked.
func CloudClientRequirements(requirements *ConfigRequirements) (*ConfigRequirements, error) {
	scoped := ConfigRequirements{}
	if requirements != nil {
		scoped = *requirements
	}
	// Rust takes the feature table out before the device check so the hook
	// toggles cannot fail it, then re-attaches the compared entries below.
	features, runtimeAuthMode := scoped.FeatureRequirements, scoped.RuntimeAuthMode
	scoped.FeatureRequirements = nil
	scoped.RuntimeAuthMode = nil
	scoped.Hooks = nil
	scoped.Apps = nil
	scoped.Rules = nil
	scoped.AutoReview = nil
	scoped.GuardianPolicyConfig = nil
	device, err := CloudDeviceClientRequirements(&scoped)
	if err != nil {
		return nil, err
	}
	// Hooks run on the executor. Other features can configure the client's
	// credential store or HTTP transport, so they stay in the compared client
	// requirements instead of being dropped.
	device.FeatureRequirements = cloudFeaturesWithoutHooks(features)
	device.RuntimeAuthMode = runtimeAuthMode
	return device, nil
}

// CloudDeviceClientRequirements mirrors Rust device_client_requirements:
// sandbox, web search, computer use and Windows settings are supported for
// local execution, and login selection is validated against the credential
// separately. Every other remaining requirement is unenforceable.
func CloudDeviceClientRequirements(requirements *ConfigRequirements) (*ConfigRequirements, error) {
	scoped := ConfigRequirements{}
	if requirements != nil {
		scoped = *requirements
	}
	scoped.AllowedSandboxModes = nil
	scoped.AllowedWebSearchModes = nil
	scoped.ComputerUse = nil
	scoped.AllowedWindowsSandboxImplementations = nil
	scoped.AllowMXC = nil
	scoped.RequireMXC = nil

	remaining := scoped
	remaining.AllowedLoginMethods = nil
	remaining.AllowedChatGPTWorkspaces = nil
	remaining.CliAuthCredentialsStore = nil
	// Command network settings are compared across reloads; client traffic needs
	// its own permit.
	remaining.Network = nil
	remaining.Permissions = cloudPermissionsWithoutNetwork(remaining.Permissions)
	remaining.networkRequirementLayerValues = nil
	remaining.gatewayEnrollment = false
	remaining.gatewayExplicitAllowedProviders = false
	remaining.gatewayImplicitProviderPin = false
	if !reflect.DeepEqual(remaining, ConfigRequirements{}) {
		return nil, errors.New(cloudManagedExecutionRequirementsMessage)
	}
	return &scoped, nil
}

// cloudFeaturesWithoutHooks drops the feature entries that switch executor-side
// hooks on (Rust removes "hooks" and "codex_hooks").
func cloudFeaturesWithoutHooks(features map[string]bool) map[string]bool {
	if features == nil {
		return nil
	}
	out := make(map[string]bool, len(features))
	for name, enabled := range features {
		switch name {
		case "hooks", "codex_hooks":
			continue
		}
		out[name] = enabled
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// cloudPermissionsWithoutNetwork copies the managed permissions catalog without
// its network declaration (Rust PermissionsRequirementsToml::take_network).
func cloudPermissionsWithoutNetwork(permissions map[string]any) map[string]any {
	if len(permissions) == 0 {
		return permissions
	}
	out := make(map[string]any, len(permissions))
	for key, value := range permissions {
		if key == "network" {
			continue
		}
		out[key] = value
	}
	if len(out) == 0 {
		return nil
	}
	return out
}
