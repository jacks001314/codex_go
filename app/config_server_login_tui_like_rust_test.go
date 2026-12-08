package app

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"

	"codex_go/auth"
	"codex_go/cli"
	"codex_go/config"
)

// Rust #57175: an interactive launch that requires a customer-hosted
// configuration server signs in before the TUI initializes, so the first
// thread bootstrap sees the managed bundle.
func TestInteractiveStartupSignsIntoRequiredConfigServerLikeRust(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CODEX_HOME", home)
	t.Setenv("GCODE_HOME", "")
	requirements := `
[config_server]
base_url = "https://config.example.com/settings"

[config_server.oauth]
authorization_url = "https://config.example.com/authorize"
token_url = "https://config.example.com/token"
client_id = "company-client"
`
	if err := os.WriteFile(filepath.Join(home, "requirements.toml"), []byte(requirements), 0o600); err != nil {
		t.Fatalf("write requirements.toml: %v", err)
	}

	buffer := &bytes.Buffer{}
	var (
		called       bool
		gotHome      string
		gotServerURL string
	)
	restore := interactiveStartupConfigServerLogin
	interactiveStartupConfigServerLogin = func(ctx context.Context, codexHome string, reqs *config.ConfigRequirements, selectMethod func(bool) ConfigServerLoginMethod) error {
		called = true
		gotHome = codexHome
		if reqs != nil && reqs.ConfigServer != nil {
			gotServerURL = reqs.ConfigServer.BaseURL
		}
		method := selectMethod(false)
		if method.DeviceCode {
			t.Error("startup must not request a device-code prompt")
		}
		if method.OnURL != nil {
			method.OnURL("https://config.example.com/authorize?login=1")
		}
		return nil
	}
	defer func() { interactiveStartupConfigServerLogin = restore }()

	if err := ensureInteractiveStartupConfigServerLogin(context.Background(), &cli.RootOptions{}, buffer); err != nil {
		t.Fatalf("ensureInteractiveStartupConfigServerLogin: %v", err)
	}
	if !called {
		t.Fatal("a required config server must trigger sign-in before the TUI starts")
	}
	if gotHome != home {
		t.Fatalf("codex home = %q, want %q", gotHome, home)
	}
	if gotServerURL != "https://config.example.com/settings" {
		t.Fatalf("config server = %q", gotServerURL)
	}
	if printed := buffer.String(); !bytes.Contains([]byte(printed), []byte("https://config.example.com/authorize?login=1")) {
		t.Fatalf("sign-in URL was not printed to stderr: %q", printed)
	}
}

func TestInteractiveStartupSkipsLoginWithoutRequiredServerLikeRust(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CODEX_HOME", home)
	t.Setenv("GCODE_HOME", "")

	called := false
	restore := interactiveStartupConfigServerLogin
	interactiveStartupConfigServerLogin = func(context.Context, string, *config.ConfigRequirements, func(bool) ConfigServerLoginMethod) error {
		called = true
		return nil
	}
	defer func() { interactiveStartupConfigServerLogin = restore }()

	if err := ensureInteractiveStartupConfigServerLogin(context.Background(), &cli.RootOptions{}, &bytes.Buffer{}); err != nil {
		t.Fatalf("ensureInteractiveStartupConfigServerLogin: %v", err)
	}
	if called {
		t.Fatal("a launch without a required config server must not sign in")
	}
}

// Rust #66372: startup prints a verification URL and code when the config server
// offers device authorization and this terminal cannot reach a browser.
func TestStartupConfigServerLoginMethodLikeRust(t *testing.T) {
	previous := gatewayTerminalOverSSH
	defer func() { gatewayTerminalOverSSH = previous }()
	gatewayTerminalOverSSH = func() bool { return true }

	var shown bytes.Buffer
	method := startupConfigServerLoginMethod(&shown)(true)
	if !method.DeviceCode {
		t.Fatalf("method = %#v, want the device-code sign-in", method)
	}
	if method.OnURL != nil {
		t.Error("a device sign-in must not open a browser authorization")
	}
	if method.BrowserFallback == nil {
		t.Fatal("startup device sign-in must fall back to the browser handoff")
	}
	method.Present(auth.GatewayDeviceCodePrompt{
		VerificationURL: "https://sso.example/activate",
		UserCode:        "ABCD-1234",
	})
	want := "To sign in to the config server, open https://sso.example/activate and enter code ABCD-1234.\n"
	if shown.String() != want {
		t.Fatalf("prompt = %q, want %q", shown.String(), want)
	}

	// A config server without a device endpoint keeps the browser handoff.
	var handoff bytes.Buffer
	browser := startupConfigServerLoginMethod(&handoff)(false)
	if browser.DeviceCode || browser.OnURL == nil {
		t.Fatalf("method = %#v, want the browser sign-in", browser)
	}
}

// Rust #66372 config_server_sign_in_message: the startup sign-in guidance names
// the URL the fallback opens.
func TestConfigServerSignInMessageLikeRust(t *testing.T) {
	if got, want := configServerSignInURLMessage("https://login.example/authorize"), "To sign in to the config server, open https://login.example/authorize"; got != want {
		t.Fatalf("configServerSignInURLMessage() = %q, want %q", got, want)
	}
}
