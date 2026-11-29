package plugin

// EnvironmentPluginConfig is one executor installation's activation setting.
// A nil Enabled value inherits the executor default.
type EnvironmentPluginConfig struct {
	Enabled *bool
}

// EnvironmentPluginsConfig contains installation settings supplied by one
// executor. Naming a plugin lists that installation; a default alone does not.
type EnvironmentPluginsConfig struct {
	Default          *PluginsDefaultConfig
	Plugins          map[string]EnvironmentPluginConfig
	InvalidPluginIDs map[string]bool
}

// PluginEnablement distinguishes an installation-local opt-out from a
// thread-wide denial shared by every installation.
type PluginEnablement uint8

const (
	PluginEnabled PluginEnablement = iota
	PluginDisabledForInstallation
	PluginDisabledForThread
)

// PluginCatalogConfig resolves which thread or executor listed each plugin.
// AllowedPluginIDs is nil when marketplace policy is unrestricted.
type PluginCatalogConfig struct {
	ThreadPluginIDs   map[string]bool
	ExecutorPluginIDs map[string]map[string]bool
	Executors         map[string]EnvironmentPluginsConfig
	AllowedPluginIDs  map[string]bool
}

// NewPluginCatalogConfig combines thread-wide plugin entries with executor
// installation entries. A thread entry owns the plugin ID across environments;
// executor entries add only the installations not named by the thread.
func NewPluginCatalogConfig(thread PluginsConfigToml, executors map[string]EnvironmentPluginsConfig, allowedPluginIDs map[string]bool) PluginCatalogConfig {
	config := PluginCatalogConfig{
		ThreadPluginIDs:   map[string]bool{},
		ExecutorPluginIDs: map[string]map[string]bool{},
		Executors:         cloneEnvironmentPluginConfigs(executors),
	}
	if allowedPluginIDs != nil {
		config.AllowedPluginIDs = make(map[string]bool, len(allowedPluginIDs))
		for id, allowed := range allowedPluginIDs {
			config.AllowedPluginIDs[id] = allowed
		}
	}
	for id := range thread.Plugins {
		config.ThreadPluginIDs[id] = true
	}
	for environmentID, settings := range executors {
		for id := range settings.Plugins {
			if config.ThreadPluginIDs[id] {
				continue
			}
			if config.ExecutorPluginIDs[id] == nil {
				config.ExecutorPluginIDs[id] = map[string]bool{}
			}
			config.ExecutorPluginIDs[id][environmentID] = true
		}
	}
	return config
}

// Includes reports whether policy and configuration list this installation.
func (c PluginCatalogConfig) Includes(environmentID string, pluginID string) bool {
	if c.AllowedPluginIDs != nil && !c.AllowedPluginIDs[pluginID] {
		return false
	}
	if c.ThreadPluginIDs[pluginID] {
		return true
	}
	return c.ExecutorPluginIDs[pluginID][environmentID]
}

// Enablement applies thread precedence, then installation policy. An explicit
// thread enable overrides an executor opt-out, but cannot revive invalid input.
func (c PluginCatalogConfig) Enablement(environmentID string, pluginID string, thread PluginsConfigToml) PluginEnablement {
	return c.InstallationEnablement(environmentID, pluginID, thread, c.Includes(environmentID, pluginID))
}

// InstallationEnablement applies activation settings after the merged catalog
// has decided whether the logical plugin is available. Cloud membership can
// supply that decision without repeating a local ID in each executor config.
func (c PluginCatalogConfig) InstallationEnablement(environmentID string, pluginID string, thread PluginsConfigToml, allowedByCatalog bool) PluginEnablement {
	threadEnabled, explicit := thread.ExplicitEnabled(pluginID)
	if !explicit && thread.Default != nil {
		threadEnabled, explicit = thread.Default.Enabled, true
	}
	if explicit && !threadEnabled {
		return PluginDisabledForThread
	}
	settings, hasSettings := c.Executors[environmentID]
	if settings.InvalidPluginIDs[pluginID] {
		return PluginDisabledForInstallation
	}
	if !allowedByCatalog {
		return PluginDisabledForInstallation
	}
	if explicit && threadEnabled {
		return PluginEnabled
	}
	if hasSettings {
		if installation, ok := settings.Plugins[pluginID]; ok && installation.Enabled != nil {
			if !*installation.Enabled {
				return PluginDisabledForInstallation
			}
			return PluginEnabled
		}
		if settings.Default != nil && !settings.Default.Enabled {
			return PluginDisabledForInstallation
		}
	}
	return PluginEnabled
}

// Clone returns an independent catalog configuration snapshot.
func (c PluginCatalogConfig) Clone() PluginCatalogConfig {
	return NewPluginCatalogConfig(
		PluginsConfigToml{Plugins: pluginConfigsFromIDs(c.ThreadPluginIDs)},
		c.Executors,
		c.AllowedPluginIDs,
	)
}

func cloneEnvironmentPluginConfigs(configs map[string]EnvironmentPluginsConfig) map[string]EnvironmentPluginsConfig {
	if configs == nil {
		return nil
	}
	out := make(map[string]EnvironmentPluginsConfig, len(configs))
	for environmentID, config := range configs {
		cloned := EnvironmentPluginsConfig{}
		if config.Default != nil {
			value := *config.Default
			cloned.Default = &value
		}
		if config.Plugins != nil {
			cloned.Plugins = make(map[string]EnvironmentPluginConfig, len(config.Plugins))
			for id, installation := range config.Plugins {
				if installation.Enabled != nil {
					value := *installation.Enabled
					installation.Enabled = &value
				}
				cloned.Plugins[id] = installation
			}
		}
		if config.InvalidPluginIDs != nil {
			cloned.InvalidPluginIDs = make(map[string]bool, len(config.InvalidPluginIDs))
			for id, invalid := range config.InvalidPluginIDs {
				cloned.InvalidPluginIDs[id] = invalid
			}
		}
		out[environmentID] = cloned
	}
	return out
}

func pluginConfigsFromIDs(ids map[string]bool) map[string]PluginConfig {
	if len(ids) == 0 {
		return nil
	}
	out := make(map[string]PluginConfig, len(ids))
	for id := range ids {
		out[id] = PluginConfig{}
	}
	return out
}
