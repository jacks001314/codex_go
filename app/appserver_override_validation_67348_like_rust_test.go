package app

// Gate for Rust #67348: the early app-server startup modes validate the
// launch's explicit `-c` overrides and report a failure as a structured
// configLoad error instead of skipping the check. Rust's companion exemption
// for replayed saved feature toggles needs no Go code because unknown
// `features.*` keys are already accepted here, which the first test pins.

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"
)

// TestAppServerSavedFeatureToggleOverrideIsAcceptedLikeRust pins the property
// Rust #67348 protects: a launcher that replays a saved toggle Codex no longer
// recognizes must not break app-server startup.
func TestAppServerSavedFeatureToggleOverrideIsAcceptedLikeRust(t *testing.T) {
	t.Setenv("CODEX_HOME", t.TempDir())
	var stdout, stderr bytes.Buffer
	if err := Run(context.Background(), []string{
		"-c", "features.retired_launcher_toggle=true",
		"app-server",
		"--print-startup-config",
	}, strings.NewReader(""), &stdout, &stderr); err != nil {
		t.Fatalf("saved toggle replay failed app-server startup: %v (%s)", err, stderr.String())
	}
	if !strings.Contains(stdout.String(), "appServerVersion") {
		t.Fatalf("startup report = %s, want the configuration report", stdout.String())
	}
}

// TestAppServerPrintStartupConfigReportsConfigLoadLikeRust covers the startup
// report: a malformed override becomes a configLoad error object on stdout.
func TestAppServerPrintStartupConfigReportsConfigLoadLikeRust(t *testing.T) {
	t.Setenv("CODEX_HOME", t.TempDir())
	var stdout, stderr bytes.Buffer
	err := Run(context.Background(), []string{
		"-c", "features.missing_equals",
		"app-server",
		"--print-startup-config",
	}, strings.NewReader(""), &stdout, &stderr)
	if err == nil {
		t.Fatal("startup report accepted a malformed override")
	}
	if strings.Contains(stdout.String(), "appServerVersion") {
		t.Fatalf("startup report = %s, want the error envelope instead", stdout.String())
	}

	var payload struct {
		Error struct {
			Code    int            `json:"code"`
			Message string         `json:"message"`
			Data    map[string]any `json:"data"`
		} `json:"error"`
	}
	if jsonErr := json.Unmarshal(bytes.TrimSpace(stdout.Bytes()), &payload); jsonErr != nil {
		t.Fatalf("startup report is not JSON: %v (%s)", jsonErr, stdout.String())
	}
	if payload.Error.Code != -32600 {
		t.Fatalf("error code = %d, want the invalid-request code", payload.Error.Code)
	}
	if !strings.Contains(payload.Error.Message, "failed to load configuration") {
		t.Fatalf("error message = %q, want the configuration prefix", payload.Error.Message)
	}
	if payload.Error.Data["reason"] != "configLoad" {
		t.Fatalf("error data = %#v, want reason configLoad", payload.Error.Data)
	}
	if detail, _ := payload.Error.Data["detail"].(string); strings.TrimSpace(detail) == "" {
		t.Fatalf("error data = %#v, want the override detail", payload.Error.Data)
	}
}

// TestAppServerStartupOAuthReportsConfigLoadWithRequestIDLikeRust covers the
// OAuth pipe: every request is answered with the configLoad failure and keeps
// its request id.
func TestAppServerStartupOAuthReportsConfigLoadWithRequestIDLikeRust(t *testing.T) {
	t.Setenv("CODEX_HOME", t.TempDir())
	request := `{"id":42,"method":"account/gatewayOAuth/cancel","params":{}}` + "\n"
	var stdout, stderr bytes.Buffer
	if err := Run(context.Background(), []string{
		"-c", "features.missing_equals",
		"app-server",
		"--startup-oauth",
	}, strings.NewReader(request), &stdout, &stderr); err != nil {
		t.Fatalf("startup OAuth pipe: %v (%s)", err, stderr.String())
	}

	lines := strings.Split(strings.TrimSpace(stdout.String()), "\n")
	if len(lines) != 1 {
		t.Fatalf("replies = %d, want one per request: %s", len(lines), stdout.String())
	}
	var reply struct {
		ID    json.RawMessage `json:"id"`
		Error *struct {
			Code    int            `json:"code"`
			Message string         `json:"message"`
			Data    map[string]any `json:"data"`
		} `json:"error"`
	}
	if err := json.Unmarshal([]byte(lines[0]), &reply); err != nil {
		t.Fatalf("reply is not JSON: %v (%s)", err, lines[0])
	}
	if string(reply.ID) != "42" {
		t.Fatalf("reply id = %s, want the request id preserved", reply.ID)
	}
	if reply.Error == nil {
		t.Fatalf("reply = %s, want the configLoad error", lines[0])
	}
	if reply.Error.Code != -32600 || reply.Error.Data["reason"] != "configLoad" {
		t.Fatalf("reply error = %#v, want the configLoad failure", reply.Error)
	}
}
