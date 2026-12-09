package appserver

// Mirrors Rust #66513's `pending_gateway`: an app server that starts before
// managed OAuth discovery completes rebuilds its exporters once the first
// Gateway bundle is applied, because that bundle can supply both the discovery
// and the `[otel]` exporter settings.

import (
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"codex_go/config"
	"codex_go/state"
)

const managedGatewayRequirementsTOML = `
[gateway]
base_url = "https://gateway.example/root"

[gateway.auth]
authorization_url = "https://login.example/authorize"
token_url = "https://login.example/token"
client_id = "codex"
`

// managedBundleSource is a managed-configuration loader whose bundle can change
// between reads, standing in for a configuration server that answers later.
type managedBundleSource struct {
	mu     sync.Mutex
	bundle *config.CloudConfigBundle
}

func (s *managedBundleSource) set(bundle *config.CloudConfigBundle) {
	s.mu.Lock()
	s.bundle = bundle
	s.mu.Unlock()
}

func (s *managedBundleSource) loader(server *config.ConfigServer) *config.CloudConfigLoader {
	loader := config.NewCloudConfigLoader(func() (*config.CloudConfigBundle, error) {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.bundle, nil
	})
	// The bundle stands in for one delivered by the required configuration
	// server, so it satisfies the applied-server check.
	if server != nil {
		loader = loader.WithConfigServer(server)
	}
	return loader
}

func managedGatewayRequirements(t *testing.T, home string) *config.ConfigRequirements {
	t.Helper()
	path := filepath.Join(home, "requirements.toml")
	if err := os.WriteFile(path, []byte(managedGatewayRequirementsTOML), 0o600); err != nil {
		t.Fatal(err)
	}
	requirements, err := config.LoadRequirementsFile(path)
	if err != nil {
		t.Fatalf("LoadRequirementsFile() error = %v", err)
	}
	if requirements == nil || !requirements.GatewayEnrolled() {
		t.Fatalf("requirements = %#v, want the managed gateway enrollment", requirements)
	}
	return requirements
}

func writeOtelConfig(t *testing.T, home string, contents string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
}

// managedGatewayOtelConfig selects the gateway log exporter, which cannot be
// built until the enrolled config server delivers its bundle.
const managedGatewayOtelConfig = "[otel]\nexporter = \"gateway\"\n"

// otlpMetricsOtelConfig keeps the provider non-nil without a gateway route.
const otlpMetricsOtelConfig = "[analytics]\nenabled = true\n\n" +
	"[otel.metrics_exporter.otlp-http]\nendpoint = \"http://127.0.0.1:1/v1/metrics\"\nprotocol = \"json\"\n"

func TestOtelReloaderRebuildsExportsAfterManagedGatewayBundleLikeRust(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CODEX_APP_SERVER_MANAGED_CONFIG_PATH", filepath.Join(home, "missing-managed.toml"))
	writeOtelConfig(t, home, managedGatewayOtelConfig)
	requirements := managedGatewayRequirements(t, home)
	source := &managedBundleSource{}
	service := config.NewConfigService(home)
	// Before discovery the managed loader carries no configuration server, so
	// the required one has not been applied yet (Rust's
	// `ensure_config_server_applied` error).
	loader := source.loader(nil)
	service.SetCloudConfigLoader(loader)
	router := NewRuntimeRouter(RuntimeServices{Config: service})
	metrics := state.NewTaskMetrics()
	options := &RuntimeRouterOptions{Requirements: requirements}

	router.configureOtelMetrics(home, options, metrics)
	initial := router.currentOtelProvider()
	if initial != nil {
		t.Fatal("initial OTEL provider = non-nil, want the gateway build to wait for the bundle")
	}

	source.set(&config.CloudConfigBundle{
		RequirementsTOML: config.CloudConfigRequirementsTOMLBundle{EnterpriseManaged: []config.CloudConfigFragment{
			{ID: "policy", Name: "policy", Contents: "additional_developer_instructions = 'Company requirements'"},
		}},
	})
	// Discovery completed: the loader now reports the required server.
	loader.WithConfigServer(requirements.ConfigServer)
	if _, err := service.Read(&config.ConfigReadParams{}); err != nil {
		t.Fatalf("Read() error = %v", err)
	}

	deadline := time.Now().Add(10 * time.Second)
	for router.currentOtelProvider() == initial {
		if time.Now().After(deadline) {
			t.Fatal("the managed gateway bundle did not rebuild the telemetry exporters")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if provider := router.currentOtelProvider(); provider.Logs() == nil {
		t.Fatal("rebuilt provider = no gateway log pipeline, want the enrolled gateway exporter")
	}
	_ = router.Close()
}

func TestOtelReloaderIgnoresManagedBundlesWithoutGatewayEnrollmentLikeRust(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CODEX_APP_SERVER_MANAGED_CONFIG_PATH", filepath.Join(home, "missing-managed.toml"))
	writeOtelConfig(t, home, otlpMetricsOtelConfig)
	source := &managedBundleSource{}
	service := config.NewConfigService(home)
	service.SetCloudConfigLoader(source.loader(nil))
	router := NewRuntimeRouter(RuntimeServices{Config: service})
	metrics := state.NewTaskMetrics()

	// No enrollment: a delivered bundle cannot complete Gateway discovery, so the
	// reloader must not rebuild exporters on its account.
	router.configureOtelMetrics(home, &RuntimeRouterOptions{}, metrics)
	initial := router.currentOtelProvider()
	if initial == nil {
		t.Fatal("initial OTEL provider = nil, want a provider")
	}

	source.set(&config.CloudConfigBundle{
		RequirementsTOML: config.CloudConfigRequirementsTOMLBundle{EnterpriseManaged: []config.CloudConfigFragment{
			{ID: "policy", Name: "policy", Contents: "additional_developer_instructions = 'Company requirements'"},
		}},
	})
	if _, err := service.Read(&config.ConfigReadParams{}); err != nil {
		t.Fatalf("Read() error = %v", err)
	}
	time.Sleep(200 * time.Millisecond)
	if provider := router.currentOtelProvider(); provider != initial {
		t.Fatal("a managed bundle without gateway enrollment rebuilt the telemetry exporters")
	}
	_ = router.Close()
}
