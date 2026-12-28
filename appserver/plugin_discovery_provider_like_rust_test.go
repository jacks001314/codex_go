package appserver

import (
	"testing"

	"codex_go/plugin"
)

func TestFilterPluginInstalledMarketplacesVisibilityAndConflictLikeRust(t *testing.T) {
	entries := []plugin.PluginMarketplaceEntry{
		{Name: plugin.OpenAICuratedMarketplaceName, Plugins: []plugin.PluginSummary{{ID: "calendar@openai-curated", Name: "calendar", Installed: true}, {ID: "docs@openai-curated", Name: "docs", Installed: true}}},
		{Name: plugin.RemoteGlobalMarketplaceName, Plugins: []plugin.PluginSummary{{ID: "calendar@openai-curated-remote", Name: "calendar", Installed: true}, {ID: "keep@openai-curated-remote", Name: "keep", Installed: true}}},
		{Name: plugin.RemoteCreatedByMeMarketplaceName, Plugins: []plugin.PluginSummary{{ID: "mine@created-by-me-remote", Name: "mine", Installed: true}}},
		{Name: plugin.RemoteWorkspaceMarketplaceName, Plugins: []plugin.PluginSummary{{ID: "workspace@workspace-directory", Name: "workspace", Installed: true}}},
		{Name: plugin.RemoteWorkspaceSharedWithMeMarketplace, Plugins: []plugin.PluginSummary{{ID: "shared@workspace-shared-with-me", Name: "shared", Installed: true}}},
		{Name: plugin.RemoteWorkspaceSharedWithMePrivate, Plugins: []plugin.PluginSummary{{ID: "private@workspace-shared-with-me-private", Name: "private", Installed: true}}},
		{Name: plugin.RemoteWorkspaceSharedWithMeUnlisted, Plugins: []plugin.PluginSummary{{ID: "unlisted@workspace-shared-with-me-unlisted", Name: "unlisted", Installed: true}}},
	}

	t.Run("remote active shadows curated conflict", func(t *testing.T) {
		got := filterPluginInstalledMarketplaces(entries, plugin.MarketplaceSources{Local: true, Remote: true}, pluginRequestSettings{remotePluginEnabled: true, pluginSharingEnabled: true, authMode: "chatgpt"})
		byName := map[string]plugin.PluginMarketplaceEntry{}
		for _, entry := range got {
			byName[entry.Name] = entry
		}
		if curated, ok := byName[plugin.OpenAICuratedMarketplaceName]; !ok || len(curated.Plugins) != 1 || curated.Plugins[0].Name != "docs" {
			t.Fatalf("local curated entry must retain only non-conflicting docs: %+v", curated)
		}
		for _, name := range []string{plugin.RemoteGlobalMarketplaceName, plugin.RemoteCreatedByMeMarketplaceName, plugin.RemoteWorkspaceMarketplaceName, plugin.RemoteWorkspaceSharedWithMeMarketplace, plugin.RemoteWorkspaceSharedWithMePrivate, plugin.RemoteWorkspaceSharedWithMeUnlisted} {
			if _, ok := byName[name]; !ok {
				t.Fatalf("visible marketplace %q missing from %+v", name, got)
			}
		}
		if got := byName[plugin.RemoteGlobalMarketplaceName].Plugins; len(got) != 2 || got[0].Name != "calendar" || got[1].Name != "keep" {
			t.Fatalf("remote global plugins = %+v", got)
		}
	})

	t.Run("local-only sources hide remote global and sharing when disabled", func(t *testing.T) {
		got := filterPluginInstalledMarketplaces(entries, plugin.MarketplaceSources{Local: true}, pluginRequestSettings{remotePluginEnabled: false, pluginSharingEnabled: false, authMode: "chatgpt"})
		byName := map[string]plugin.PluginMarketplaceEntry{}
		for _, entry := range got {
			byName[entry.Name] = entry
		}
		if _, ok := byName[plugin.RemoteGlobalMarketplaceName]; ok {
			t.Fatalf("remote global visible with local-only sources: %+v", got)
		}
		if curated, ok := byName[plugin.OpenAICuratedMarketplaceName]; !ok || len(curated.Plugins) != 2 {
			t.Fatalf("local curated entry must remain intact without a remote source conflict: %+v", curated)
		}
		if _, ok := byName[plugin.RemoteCreatedByMeMarketplaceName]; ok {
			t.Fatalf("created-by-me visible with remote_plugin disabled: %+v", got)
		}
		if _, ok := byName[plugin.RemoteWorkspaceSharedWithMeMarketplace]; ok {
			t.Fatalf("shared-with-me visible with plugin_sharing disabled: %+v", got)
		}
		if _, ok := byName[plugin.RemoteWorkspaceMarketplaceName]; !ok {
			t.Fatalf("workspace-directory must always be visible: %+v", got)
		}
		if _, ok := byName[plugin.RemoteWorkspaceSharedWithMePrivate]; ok {
			t.Fatalf("shared-with-me-private visible with plugin_sharing disabled: %+v", got)
		}
		if _, ok := byName[plugin.RemoteWorkspaceSharedWithMeUnlisted]; ok {
			t.Fatalf("shared-with-me-unlisted visible with plugin_sharing disabled: %+v", got)
		}
	})
}
