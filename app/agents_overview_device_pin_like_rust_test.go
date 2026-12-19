package app

import (
	"testing"

	"codex_go/appserverdaemon"
)

func TestAgentsOverviewDevicePinStoreRequiresCloudAndIdentity(t *testing.T) {
	if _, ok := agentsOverviewDevicePinStore(appserverdaemon.NewWebSocketEndpoint("ws://example.test", nil)); ok {
		t.Fatal("non-Cloud endpoint enabled device pin store")
	}
}
