package mcp

import "testing"

// TestLocalHTTPHeadersHelperRequiresLocalRuntimeLikeRust mirrors Rust #65119:
// a locally configured http_headers_helper may only run when the host retains a
// local runtime, even if the host exposes only remote executors for the thread.
// HTTP servers without a helper still use the ambient client.
func TestLocalHTTPHeadersHelperRequiresLocalRuntimeLikeRust(t *testing.T) {
	newRuntime := func(helper string, localRuntime *bool) *RuntimeConfig {
		return &RuntimeConfig{
			Servers: map[string]ServerRegistration{
				"http": {
					Name: "http",
					Config: ServerConfig{
						URL:               "http://127.0.0.1:1",
						HTTPHeadersHelper: helper,
						Enabled:           true,
					},
				},
			},
			LocalRuntimeAvailable: localRuntime,
		}
	}
	noLocalRuntime := false
	localRuntime := true
	const wantRejection = "HTTP headers helper for MCP server `http` requires a local runtime"

	tests := []struct {
		name    string
		helper  string
		local   *bool
		wantErr string
	}{
		{name: "helper without a local runtime", helper: "echo {} ", local: &noLocalRuntime, wantErr: wantRejection},
		{name: "helper with a local runtime", helper: "echo {}", local: &localRuntime},
		{name: "plain HTTP without a helper and without a local runtime", local: &noLocalRuntime},
		{name: "plain HTTP without a helper and with a local runtime", local: &localRuntime},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			service := NewMCPService(newRuntime(testCase.helper, testCase.local))
			config, ok := service.serverConfig("http")
			if !ok {
				t.Fatal("server config missing")
			}
			err := ValidateServerAuth("http", &config)
			if testCase.wantErr == "" {
				if err != nil {
					t.Fatalf("ValidateServerAuth() error = %v", err)
				}
				return
			}
			if err == nil || err.Error() != testCase.wantErr {
				t.Fatalf("ValidateServerAuth() error = %v, want %q", err, testCase.wantErr)
			}
		})
	}
}
