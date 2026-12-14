package mcp

import "testing"

// Rust #68023: guidance scans Codex Apps tools for a connector id without
// building connector display metadata.
func TestAccessibleConnectorStateLikeRust(t *testing.T) {
	drive := MCPToolInfo{Meta: map[string]any{"_codex_apps": map[string]any{"connectorId": "drive"}}}
	if id, enabled, ok := AccessibleConnectorState(CodexAppsServerName, &drive); !ok || id != "drive" || !enabled {
		t.Fatalf("drive = %q %t %t", id, enabled, ok)
	}

	disabled := MCPToolInfo{Meta: map[string]any{"_codex_apps": map[string]any{"connector_id": "drive", "isEnabled": false}}}
	if id, enabled, ok := AccessibleConnectorState(CodexAppsServerName, &disabled); !ok || id != "drive" || enabled {
		t.Fatalf("disabled = %q %t %t", id, enabled, ok)
	}

	annotations := MCPToolInfo{Annotations: map[string]any{"_codex_apps": map[string]any{"connector_id": "calendar"}}}
	if id, enabled, ok := AccessibleConnectorState(CodexAppsServerName, &annotations); !ok || id != "calendar" || !enabled {
		t.Fatalf("annotations = %q %t %t", id, enabled, ok)
	}

	synthetic := MCPToolInfo{Meta: map[string]any{"_codex_apps": map[string]any{"connector_id": "synthetic", "synthetic_link": true}}}
	if _, _, ok := AccessibleConnectorState(CodexAppsServerName, &synthetic); ok {
		t.Fatal("synthetic link tools must not name an accessible connector")
	}

	otherServer := MCPToolInfo{Meta: map[string]any{"_codex_apps": map[string]any{"connector_id": "drive"}}}
	if _, _, ok := AccessibleConnectorState("other", &otherServer); ok {
		t.Fatal("non Codex Apps servers must be ignored")
	}

	noID := MCPToolInfo{Meta: map[string]any{"_codex_apps": map[string]any{}}}
	if _, _, ok := AccessibleConnectorState(CodexAppsServerName, &noID); ok {
		t.Fatal("tools without a connector id must be ignored")
	}
	if _, _, ok := AccessibleConnectorState(CodexAppsServerName, nil); ok {
		t.Fatal("nil tools must be ignored")
	}
}
