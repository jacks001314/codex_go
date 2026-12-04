package appserver

import (
	"context"
	"path/filepath"
	"testing"

	"codex_go/config"
	"codex_go/plugin"
	"codex_go/session"
	"codex_go/tool"
	"codex_go/turn"
)

// TestExecClientOmitsPluginInstallToolsLikeRust covers Rust #65651: exec
// cancels every elicitation, so `list_available_plugins_to_install` and
// `request_plugin_install` stay out of an exec turn's tool set while a client
// that can answer a confirmation keeps both.
func TestExecClientOmitsPluginInstallToolsLikeRust(t *testing.T) {
	plugins := plugin.NewPluginService()
	plugins.AddPlugin(plugin.PluginDetail{Summary: plugin.PluginSummary{
		ID:              "keep@market",
		Name:            "keep",
		DisplayName:     "Keep",
		MarketplaceName: "market",
		InstallPolicy:   plugin.InstallAllowed,
	}})
	home := t.TempDir()
	cwd := t.TempDir()
	router := NewRuntimeRouter(RuntimeServices{
		ThreadRouter: NewRouter(session.NewStore(filepath.Join(home, "sessions"))),
		Config:       config.NewConfigService(home),
		Turns:        turn.NewTurnService(),
		Plugins:      plugins,
		DefaultCWD:   cwd,
	})

	cases := []struct {
		name       string
		clientName string
		want       bool
	}{
		{name: "exec", clientName: "codex_exec"},
		{name: "interactive", clientName: "codex-tui", want: true},
	}
	for index, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			connectionID := "install-" + testCase.name
			initialize := requestWithParams(t, IntID(int64(index*10+1)), MethodInitialize, InitializeParams{
				ClientInfo:   ClientInfo{Name: testCase.clientName, Version: "0.0.0"},
				Capabilities: &InitializeCapabilities{ExperimentalAPI: true},
			})
			initialize.ConnectionID = connectionID
			if response := router.Handle(initialize); response.Error != nil {
				t.Fatalf("initialize error = %+v", response.Error)
			}
			threadID := "thread-install-" + testCase.name
			turnID := "turn-install-" + testCase.name
			if err := router.threads.RegisterTurn(threadID, turnID, nil, 0, &turn.TurnStartParams{ThreadID: threadID}); err != nil {
				t.Fatalf("RegisterTurn() error = %v", err)
			}
			router.updateActiveRuntimeTurnAnalytics(threadID, turnID, connectionID, nil)

			registry, err := router.toolRouterForTurnContext(context.Background(), cwd, &turn.TurnStartParams{ThreadID: threadID, CWD: cwd}, turnID)
			if err != nil {
				t.Fatalf("toolRouterForTurnContext() error = %v", err)
			}
			if _, ok := registry.Registry().Lookup(tool.PlainName(tool.RequestPluginInstallToolName)); ok != testCase.want {
				t.Fatalf("request_plugin_install registered = %t, want %t", ok, testCase.want)
			}
			// Recommendation candidates only expose the install request tool, so
			// the listing tool stays out of the set for either client.
			if _, ok := registry.Registry().Lookup(tool.PlainName(tool.ListAvailablePluginsToInstallToolName)); ok {
				t.Fatal("list_available_plugins_to_install registered, want recommendation-context tool set")
			}
		})
	}
}
