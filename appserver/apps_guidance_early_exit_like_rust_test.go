package appserver

import (
	"strings"
	"testing"

	"codex_go/apps"
	"codex_go/config"
	"codex_go/model"
)

type guidanceGateProvider struct {
	connectorCalls int
	listCalls      int
	connectors     []apps.AppAccessibleConnector
}

func (p *guidanceGateProvider) ListAccessibleApps(params *apps.AppAccessibleListParams) (*apps.AppAccessibleListResponse, error) {
	p.listCalls++
	return &apps.AppAccessibleListResponse{}, nil
}

func (p *guidanceGateProvider) ListAccessibleConnectors(params *apps.AppAccessibleListParams) ([]apps.AppAccessibleConnector, error) {
	p.connectorCalls++
	return append([]apps.AppAccessibleConnector(nil), p.connectors...), nil
}

// Rust #68023: the model and configuration gates run before any tool scan, and
// the scan stops as soon as one accessible connector is enabled.
func TestAppsGuidanceChecksGatesBeforeConnectorScanLikeRust(t *testing.T) {
	for _, tc := range []struct {
		name         string
		appsOn       bool
		include      bool
		modelOn      bool
		connectors   []apps.AppAccessibleConnector
		wantGuidance bool
		wantScan     bool
	}{
		{"model off", true, true, false, []apps.AppAccessibleConnector{{ID: "drive", Enabled: true}}, false, false},
		{"include off", true, false, true, []apps.AppAccessibleConnector{{ID: "drive", Enabled: true}}, false, false},
		{"apps off", false, true, true, []apps.AppAccessibleConnector{{ID: "drive", Enabled: true}}, false, false},
		{"connector disabled", true, true, true, []apps.AppAccessibleConnector{{ID: "drive", Enabled: false}}, false, true},
		{"connector enabled", true, true, true, []apps.AppAccessibleConnector{{ID: "drive", Enabled: true}}, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			router, id := pluginWorldStateTestRouter(t)
			t.Cleanup(func() { _ = router.Close() })
			provider := &guidanceGateProvider{connectors: tc.connectors}
			service := apps.NewAppService(nil)
			service.SetAccessibleProviderWithKey(provider, "test")
			router.services.Apps = service
			cfg := &config.Config{Values: map[string]any{
				"features":                  map[string]any{"apps": tc.appsOn, "catalog_apps_instructions": true},
				"include_apps_instructions": tc.include,
			}}
			wording := "catalog literal"
			info := &model.ModelInfo{IncludeAppsUsageInstructions: tc.modelOn, ModelMessages: &model.ModelMessages{Apps: &model.AppsMessages{UsageInstructions: &wording}}}
			item, err := router.appsGuidanceWorldStateInputItem(id, cfg, info)
			if err != nil {
				t.Fatal(err)
			}
			if tc.wantGuidance {
				if item == nil || !strings.Contains(permissionsInputItemText(t, item), "catalog literal") {
					t.Fatalf("item = %v", item)
				}
			} else if item != nil {
				t.Fatalf("item = %v", item)
			}
			wantConnectorCalls := 0
			if tc.wantScan {
				wantConnectorCalls = 1
			}
			if provider.connectorCalls != wantConnectorCalls || provider.listCalls != 0 {
				t.Fatalf("connectors=%d list=%d", provider.connectorCalls, provider.listCalls)
			}
		})
	}
}
