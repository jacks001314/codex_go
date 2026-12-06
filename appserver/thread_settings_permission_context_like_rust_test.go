package appserver

import (
	"encoding/json"
	"testing"
)

func TestThreadSettingsPermissionContextTracksReselectedProfileLikeRust(t *testing.T) {
	decode := func(network bool) Settings {
		t.Helper()
		payload := map[string]any{
			"activePermissionProfile": map[string]any{"id": "work", "extends": nil},
			"sandboxPolicy": map[string]any{
				"type":          "readOnly",
				"networkAccess": network,
			},
		}
		encoded, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		var settings Settings
		if err := json.Unmarshal(encoded, &settings); err != nil {
			t.Fatal(err)
		}
		return settings
	}

	allowed := decode(true)
	restricted := decode(false)
	if allowed.ActivePermissionProfile == nil || restricted.ActivePermissionProfile == nil ||
		*allowed.ActivePermissionProfile != *restricted.ActivePermissionProfile {
		t.Fatalf("profile ids = %#v / %#v", allowed.ActivePermissionProfile, restricted.ActivePermissionProfile)
	}
	if allowed.PermissionContextFingerprint() == restricted.PermissionContextFingerprint() {
		t.Fatal("permission fingerprint ignored changed network access")
	}
}
