package config

import (
	"fmt"
	"path/filepath"
	"sort"
	"strings"
)

// MCPHelperEnvGrant is the resolved launch grant for one local MCP HTTP header
// helper (Rust #64672 McpHttpHeadersHelper::env_vars). DirectExec reports that
// the deciding entry declared the variable list, so the helper runs as an
// executable instead of through shell syntax. EnvVars may be empty after a
// revocation.
type MCPHelperEnvGrant struct {
	EnvVars    []string
	DirectExec bool
}

// httpHeadersHelperGrantKey is the per-server config key that grants a helper
// host environment variables.
const httpHeadersHelperGrantKey = "http_headers_helper_env_vars"

// acceptsHTTPHeadersHelperGrants mirrors Rust's accepts_helper_grants: only
// user or administrator configuration may grant host environment variables to a
// local helper.
func acceptsHTTPHeadersHelperGrants(source LayerSource) bool {
	switch source.Type {
	case LayerSourceUser, LayerSourceSystem, LayerSourceEnterpriseManaged,
		LayerSourceMDM, LayerSourceLegacyManagedConfigFromFile, LayerSourceLegacyManagedConfigFromMDM:
		return true
	default:
		return false
	}
}

// ValidateHTTPHeadersHelperEnvGrants checks every layer's `mcp_servers` table for
// `http_headers_helper_env_vars` requests (Rust #64672
// validate_http_headers_helper_grants). A nonempty list needs a user or
// administrator layer that also sets the server URL and an absolute helper path
// in the same entry; an empty list needs no authorization.
func ValidateHTTPHeadersHelperEnvGrants(layers []Layer) error {
	for _, layer := range layers {
		servers, ok := layer.Config.(map[string]any)["mcp_servers"].(map[string]any)
		if !ok {
			continue
		}
		names := make([]string, 0, len(servers))
		for name := range servers {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			entry, ok := servers[name].(map[string]any)
			if !ok {
				continue
			}
			raw, present := entry[httpHeadersHelperGrantKey]
			if !present || raw == nil {
				continue
			}
			granted, isList := raw.([]any)
			if isList && len(granted) == 0 {
				continue
			}
			fail := func(reason string) error {
				return fmt.Errorf("mcp_servers.%s.%s %s in %s", name, httpHeadersHelperGrantKey, reason, formatConfigLayerSource(layer.Name))
			}
			if !acceptsHTTPHeadersHelperGrants(layer.Name) {
				return fail("requires user or administrator config")
			}
			if !httpHeadersHelperEntryGrantable(entry) {
				return fail("requires a URL and an absolute helper path in the same entry")
			}
			if !isList || !validHTTPHeadersHelperEnvVarNames(granted) {
				return fail("must be a list of valid environment variable names")
			}
		}
	}
	return nil
}

// httpHeadersHelperEntryGrantable reports whether one entry carries both the
// server URL and an absolute helper executable path.
func httpHeadersHelperEntryGrantable(entry map[string]any) bool {
	url, _ := entry["url"].(string)
	if strings.TrimSpace(url) == "" {
		return false
	}
	helper, _ := entry["http_headers_helper"].(string)
	return strings.TrimSpace(helper) != "" && filepath.IsAbs(helper)
}

// validHTTPHeadersHelperEnvVarNames mirrors Rust's name check: every name is a
// nonempty string without `=` or NUL.
func validHTTPHeadersHelperEnvVarNames(names []any) bool {
	for _, raw := range names {
		name, ok := raw.(string)
		if !ok || name == "" || strings.ContainsAny(name, "=\x00") {
			return false
		}
	}
	return true
}

// HTTPHeadersHelperEnvGrants resolves the effective helper grants for every
// streamable HTTP server of this configuration (Rust #64672
// resolve_http_headers_helper_env). Only servers with a configured helper are
// reported; a server without a grant runs the helper through shell syntax.
//
// The highest-priority layer entry that sets the URL, the helper, or a variable
// list decides access. That entry must match the merged helper command, come
// from user or administrator configuration, and repeat the merged URL; an entry
// that overrides the URL or the list without repeating all three revokes the
// grant.
func (c *Config) HTTPHeadersHelperEnvGrants() map[string]MCPHelperEnvGrant {
	if c == nil {
		return nil
	}
	servers, _ := c.Values["mcp_servers"].(map[string]any)
	if len(servers) == 0 {
		return nil
	}
	grants := make(map[string]MCPHelperEnvGrant)
	for name, raw := range servers {
		entry, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		url, _ := entry["url"].(string)
		helper, _ := entry["http_headers_helper"].(string)
		if strings.TrimSpace(url) == "" || strings.TrimSpace(helper) == "" {
			continue
		}
		if grant, ok := resolveHTTPHeadersHelperEnvGrant(c.featureLayers, name, url, helper); ok {
			grants[name] = grant
		}
	}
	if len(grants) == 0 {
		return nil
	}
	return grants
}

// resolveHTTPHeadersHelperEnvGrant walks the layers from highest to lowest
// precedence and reports the grant the deciding entry produces.
func resolveHTTPHeadersHelperEnvGrant(layers []Layer, name string, url string, helper string) (MCPHelperEnvGrant, bool) {
	displaced := false
	for index := len(layers) - 1; index >= 0; index-- {
		servers, ok := layers[index].Config.(map[string]any)["mcp_servers"].(map[string]any)
		if !ok {
			continue
		}
		entry, ok := servers[name].(map[string]any)
		if !ok {
			continue
		}
		names, hasNames := entry[httpHeadersHelperGrantKey]
		hasNames = hasNames && names != nil
		helperValue, hasHelper := entry["http_headers_helper"]
		if !hasHelper || helperValue == nil {
			// A URL or grant override changes access but leaves the helper's
			// shell syntax intact.
			if urlValue, hasURL := entry["url"]; (hasURL && urlValue != nil) || hasNames {
				displaced = true
			}
			continue
		}
		command, _ := helperValue.(string)
		if command != helper {
			return MCPHelperEnvGrant{}, false
		}
		granted, isList := names.([]any)
		if !isList {
			return MCPHelperEnvGrant{}, false
		}
		entryURL, _ := entry["url"].(string)
		if displaced || !acceptsHTTPHeadersHelperGrants(layers[index].Name) || entryURL != url {
			return MCPHelperEnvGrant{EnvVars: []string{}, DirectExec: true}, true
		}
		return MCPHelperEnvGrant{EnvVars: httpHeadersHelperEnvVarNames(granted), DirectExec: true}, true
	}
	return MCPHelperEnvGrant{}, false
}

func httpHeadersHelperEnvVarNames(names []any) []string {
	out := make([]string, 0, len(names))
	for _, raw := range names {
		if name, ok := raw.(string); ok {
			out = append(out, name)
		}
	}
	return out
}
