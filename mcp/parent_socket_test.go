package mcp

import "testing"

func TestParseLauncherParentBindingsLikeRust(t *testing.T) {
	env := func(values map[string]string) func(string) string {
		return func(key string) string { return values[key] }
	}
	binding := `{"plugin_id":"plugin-1","server_name":"docs","id":"bind-1","path":"/run/user/1/mcp.sock","pid":4242}`

	only4242 := func(pid int) bool { return pid == 4242 }
	// Rust #66317 drops the Unix-only platform exclusion: every platform now
	// decides through its launcher identity check.
	if bindings := parseLauncherParentBindings(only4242, env(map[string]string{
		parentMCPSocketPIDEnv:     "4242",
		parentMCPSocketBindingEnv: binding,
	})); len(bindings.entries) != 1 {
		t.Fatalf("launcher bindings = %#v, want one", bindings.entries)
	}
	if bindings := parseLauncherParentBindings(func(int) bool { return false }, env(map[string]string{
		parentMCPSocketPIDEnv:     "4242",
		parentMCPSocketBindingEnv: binding,
	})); len(bindings.entries) != 0 {
		t.Fatalf("foreign parent bindings = %#v, want none", bindings.entries)
	}
	bindings := parseLauncherParentBindings(only4242, env(map[string]string{
		parentMCPSocketPIDEnv:     "4242",
		parentMCPSocketBindingEnv: binding,
	}))
	if len(bindings.entries) != 1 {
		t.Fatalf("single binding = %#v", bindings.entries)
	}
	socket := bindings.entries[0].parentSocket
	if socket.Path != "/run/user/1/mcp.sock" || socket.PID != 4242 {
		t.Fatalf("single binding = %#v", socket)
	}
	array := `[` + binding + `,{"plugin_id":"","server_name":"x","id":"y","path":"/tmp/x","pid":1}]`
	if bindings := parentMCPBindingsFromJSON([]byte(array)); len(bindings.entries) != 1 {
		t.Fatalf("array bindings = %#v, want the one complete entry", bindings.entries)
	}
	if bindings := parentMCPBindingsFromJSON([]byte(`not json`)); len(bindings.entries) != 0 {
		t.Fatalf("invalid bindings = %#v, want none", bindings.entries)
	}
	// One undecodable element drops only itself (Rust filters each element).
	if bindings := parentMCPBindingsFromJSON([]byte(`[` + binding + `,42]`)); len(bindings.entries) != 1 {
		t.Fatalf("scalar element bindings = %#v, want the decodable entry", bindings.entries)
	}
}

func TestParentMCPBindingsMatchPluginRegistrationLikeRust(t *testing.T) {
	bindings := parentMCPBindings{entries: []parentMCPBinding{
		{PluginID: "plugin-1", ServerName: "docs", ID: "bind-1", parentSocket: parentSocket{Path: "/run/mcp.sock", PID: 10}},
	}}
	pluginRegistration := &ServerRegistration{Source: "plugin", PluginID: "plugin-1"}
	stdioConfig := func() *ServerConfig {
		return &ServerConfig{Command: "mcp-docs", Env: map[string]string{ParentMCPSocketBindingIDEnv: "bind-1"}}
	}

	socket := bindings.forRegistration(pluginRegistration, "docs", stdioConfig())
	if socket == nil || socket.Path != "/run/mcp.sock" {
		t.Fatalf("plugin binding = %#v, want /run/mcp.sock", socket)
	}

	config := stdioConfig()
	config.URL = "https://example.test/mcp"
	if socket := bindings.forRegistration(pluginRegistration, "docs", config); socket != nil {
		t.Fatalf("http binding = %#v, want none", socket)
	}
	config = stdioConfig()
	config.EnvironmentID = "remote-1"
	if socket := bindings.forRegistration(pluginRegistration, "docs", config); socket != nil {
		t.Fatalf("remote environment binding = %#v, want none", socket)
	}
	config = stdioConfig()
	delete(config.Env, ParentMCPSocketBindingIDEnv)
	if socket := bindings.forRegistration(pluginRegistration, "docs", config); socket != nil {
		t.Fatalf("missing binding id = %#v, want none", socket)
	}
	if socket := bindings.forRegistration(&ServerRegistration{Source: "config"}, "docs", stdioConfig()); socket != nil {
		t.Fatalf("config source binding = %#v, want none", socket)
	}
	if socket := bindings.forRegistration(pluginRegistration, "other", stdioConfig()); socket != nil {
		t.Fatalf("server name mismatch binding = %#v, want none", socket)
	}

	ambiguous := parentMCPBindings{entries: append(append([]parentMCPBinding(nil), bindings.entries...), parentMCPBinding{
		PluginID: "plugin-1", ServerName: "docs", ID: "bind-1", parentSocket: parentSocket{Path: "/run/other.sock", PID: 10},
	})}
	if socket := ambiguous.forRegistration(pluginRegistration, "docs", stdioConfig()); socket != nil {
		t.Fatalf("ambiguous binding = %#v, want none", socket)
	}
}
