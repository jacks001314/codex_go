package config

import (
	"fmt"
)

// WithSessionMCPServers returns a copy of the configuration whose highest
// precedence enabled session-flags layer replaces the mcp_servers section.
// Every older session layer drops its own mcp_servers override while unrelated
// settings are retained. Passing an empty table clears the session override so
// inherited servers become effective again (Rust #67991
// ConfigLayerStack::with_session_mcp_servers).
func (c *Config) WithSessionMCPServers(servers map[string]any) (*Config, error) {
	if c == nil {
		return nil, fmt.Errorf("configuration is nil")
	}
	if servers == nil {
		servers = map[string]any{}
	}

	layers := cloneLayers(c.featureLayers)
	sessionIndex := -1
	for index := range layers {
		layer := &layers[index]
		if layer.Name.Type != LayerSourceSessionFlags || layer.DisabledReason != nil {
			continue
		}
		if _, ok := layer.Config.(map[string]any); !ok {
			return nil, fmt.Errorf("session config must be a table")
		}
		sessionIndex = index
	}
	if sessionIndex < 0 {
		sessionSource := LayerSource{Type: LayerSourceSessionFlags}
		layerConfig := map[string]any{"mcp_servers": cloneConfigValue(servers)}
		layer := Layer{
			Name:    sessionSource,
			Config:  layerConfig,
			Version: configVersion(layerConfig),
		}
		insert := 0
		for insert < len(layers) && layers[insert].Name.Precedence() <= sessionSource.Precedence() {
			insert++
		}
		layers = append(layers, Layer{})
		copy(layers[insert+1:], layers[insert:])
		layers[insert] = layer
	} else {
		for index := range layers {
			layer := &layers[index]
			if layer.Name.Type != LayerSourceSessionFlags || layer.DisabledReason != nil {
				continue
			}
			values := cloneMap(layer.Config.(map[string]any))
			if index == sessionIndex {
				delete(values, "mcpServers")
				values["mcp_servers"] = cloneConfigValue(servers)
				layer.Config = values
				layer.Version = configVersion(values)
				continue
			}
			if _, hasSection := values["mcp_servers"]; !hasSection {
				if _, hasAlias := values["mcpServers"]; !hasAlias {
					continue
				}
			}
			delete(values, "mcp_servers")
			delete(values, "mcpServers")
			layer.Config = values
			layer.Version = configVersion(values)
		}
	}

	enabledLayers := make([]Layer, 0, len(layers))
	for _, layer := range layers {
		if layer.DisabledReason == nil {
			enabledLayers = append(enabledLayers, layer)
		}
	}
	// Editing an existing session layer must enforce the same helper grants and
	// shell-environment filter validation as inserting one.
	if err := validateEnabledConfigLayers(enabledLayers); err != nil {
		return nil, err
	}

	values := cloneMap(c.Values)
	mcpValues, hasMCPValues := effectiveMCPServersFromLayers(layers)
	if hasMCPValues {
		values["mcp_servers"] = mcpValues
		delete(values, "mcpServers")
	} else {
		delete(values, "mcp_servers")
		delete(values, "mcpServers")
	}
	updated := *c
	updated.Values = values
	updated.Requirements = CloneConfigRequirements(c.Requirements)
	updated.featureLayers = layers
	return &updated, nil
}

func effectiveMCPServersFromLayers(layers []Layer) (map[string]any, bool) {
	effective := map[string]any{}
	present := false
	for _, layer := range layers {
		if layer.DisabledReason != nil {
			continue
		}
		layerValues, ok := layer.Config.(map[string]any)
		if !ok {
			continue
		}
		section, hasSection := layerValues["mcp_servers"]
		if !hasSection {
			section, hasSection = layerValues["mcpServers"]
		}
		if !hasSection {
			continue
		}
		present = true
		if servers, ok := section.(map[string]any); ok {
			mergeConfigMaps(effective, map[string]any{"mcp_servers": servers})
		}
	}
	servers, _ := effective["mcp_servers"].(map[string]any)
	if servers == nil {
		return map[string]any{}, present
	}
	return servers, present
}
