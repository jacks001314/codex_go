package config

import "fmt"

// validateLayerShellEnvironmentPolicy mirrors Rust
// validate_enabled_config_layers' shell_environment_policy check. It rejects
// mixed legacy/keyed filter representations and invalid filter entries before
// a layer is merged into an effective session configuration.
func validateLayerShellEnvironmentPolicy(layer Layer) error {
	values, ok := layer.Config.(map[string]any)
	if !ok {
		return nil
	}
	if err := ValidateShellEnvironmentPolicy(values["shell_environment_policy"]); err != nil {
		return fmt.Errorf("invalid shell environment policy in %s: %w", formatConfigLayerSource(layer.Name), err)
	}
	return nil
}

// validateEnabledConfigLayers mirrors Rust's validate_enabled_config_layers:
// each enabled layer is checked in precedence order before it can be merged.
func validateEnabledConfigLayers(layers []Layer) error {
	for _, layer := range layers {
		if layer.DisabledReason != nil {
			continue
		}
		if err := ValidateHTTPHeadersHelperEnvGrants([]Layer{layer}); err != nil {
			return err
		}
		if err := validateLayerShellEnvironmentPolicy(layer); err != nil {
			return err
		}
	}
	return nil
}
