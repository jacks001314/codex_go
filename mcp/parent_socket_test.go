package mcp

import "testing"

func TestParseLauncherParentBindingsLikeRust(t *testing.T) {
	env := func(values map[string]string) func(string) string {
		return func(key string) string { return values[key] }
	}
	binding := `{"plugin_id":"plugin-1","server_name":"docs","id":"bind-1","path":"/run/user/1/mcp.sock","pid":4242}`

	if bindings := parseLauncherParentBindings("windows", 4242, env(map[string]string{
		parentMCPSocketPIDEnv:     "4242",
		parentMCPSocketBindingEnv: binding,
	})); len(bindings.entries) != 0 {
		t.Fatalf("windows bindings = %#v, want none", bindings.entries)
	}
	if bindings := parseLauncherParentBindings("linux", 4243, env(map[string]string{
		parentMCPSocketPIDEnv:     "4242",
		parentMCPSocketBindingEnv: binding,
	})); len(bindings.entries) != 0 {
		t.Fatalf("foreign parent bindings = %#v, want none", bindings.entries)
	}
	bindings := parseLauncherParentBindings("linux", 4242, env(map[string]string{
		parentMCPSocketPIDEnv:     "4242",
		parentMCPSocketBindingEnv: binding,
	}))
	if len(bindings.entries) != 1 || bindings.entries[0].parentSocket != (parentSocket{Path: "/run/user/1/mcp.sock", PID: 4242}) {
		t.Fatalf("single binding = %#v", bindings.entries)
	}
	array := `[` + binding + `,{"plugin_id":"","server_name":"x","id":"y","path":"/tmp/x","pid":1}]`
	if bindings := parentMCPBindingsFromJSON([]byte(array)); len(bindings.entries) != 1 {
		t.Fatalf("array bindings = %#v, want the one complete entry", bindings.entries)
	}
	if bindings := parentMCPBindingsFromJSON([]byte(`not json`)); len(bindings.entries) != 0 {
		t.Fatalf("invalid bindings = %#v, want none", bindings.entries)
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
