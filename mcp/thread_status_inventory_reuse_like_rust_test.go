package mcp

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

type recordingMCPStatusServer struct {
	initialize int64
	tools      int64
	resources  int64
	templates  int64
}

func newRecordingMCPStatusServer(t *testing.T) (*recordingMCPStatusServer, *httptest.Server) {
	t.Helper()
	counts := &recordingMCPStatusServer{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			ID     int64  `json:"id"`
			Method string `json:"method"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Errorf("Decode() error = %v", err)
			return
		}
		switch request.Method {
		case "initialize":
			atomic.AddInt64(&counts.initialize, 1)
			writeHTTPMCPResponse(t, w, request.ID, map[string]any{
				"protocolVersion": defaultMCPProtocol,
				"capabilities":    map[string]any{"tools": map[string]any{}, "resources": map[string]any{}},
				"serverInfo":      map[string]string{"name": "widget", "version": "test"},
			})
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		case "tools/list":
			atomic.AddInt64(&counts.tools, 1)
			writeHTTPMCPResponse(t, w, request.ID, map[string]any{
				"tools": []map[string]any{{"name": "open_widget"}},
			})
		case "resources/list":
			atomic.AddInt64(&counts.resources, 1)
			writeHTTPMCPResponse(t, w, request.ID, map[string]any{
				"resources": []map[string]any{{"uri": "ui://widget.html", "name": "widget"}},
			})
		case "resources/templates/list":
			atomic.AddInt64(&counts.templates, 1)
			writeHTTPMCPResponse(t, w, request.ID, map[string]any{
				"resourceTemplates": []map[string]any{{"uriTemplate": "ui://widgets/{id}", "name": "widget by ID"}},
			})
		default:
			writeHTTPMCPError(t, w, request.ID, -32601, "not found")
		}
	}))
	t.Cleanup(server.Close)
	return counts, server
}

func (c *recordingMCPStatusServer) snapshot() (initialize, tools, resources, templates int64) {
	return atomic.LoadInt64(&c.initialize), atomic.LoadInt64(&c.tools),
		atomic.LoadInt64(&c.resources), atomic.LoadInt64(&c.templates)
}

// TestPaginatedThreadStatusReusesFixedCredentialInventoryLikeRust mirrors Rust
// #61738/#69475: a thread-scoped status read answers from a connection whose
// static Authorization header keeps its credentials fixed, so it does not
// repeat initialize or tools/list for ToolsAndAuthOnly or Full detail. Full
// reads still list resources and templates on the reused connection every
// time, while lightweight reads skip those listings entirely.
func TestPaginatedThreadStatusReusesFixedCredentialInventoryLikeRust(t *testing.T) {
	counts, server := newRecordingMCPStatusServer(t)
	service := NewMCPService(&RuntimeConfig{Servers: map[string]ServerRegistration{
		"widget": {Config: ServerConfig{
			URL:         server.URL,
			Enabled:     true,
			HTTPHeaders: map[string]string{"Authorization": "Bearer fixed-test-token"},
		}},
	}})
	defer service.Close()

	threadID := "thread-fixed"
	lightweight := &MCPServerStatusDetail{Mode: MCPServerStatusDetailToolsAndAuthOnly}
	first, err := service.ListStatusChecked(&MCPListServerStatusParams{ThreadID: &threadID, Detail: lightweight})
	if err != nil || first == nil || len(first.Data) != 1 {
		t.Fatalf("first ListStatusChecked() response=%#v err=%v", first, err)
	}
	if _, tools, resources, templates := counts.snapshot(); tools != 1 || resources != 0 || templates != 0 {
		t.Fatalf("first read tools/resources/templates = %d/%d/%d, want 1/0/0", tools, resources, templates)
	}

	again, err := service.ListStatusChecked(&MCPListServerStatusParams{ThreadID: &threadID, Detail: lightweight})
	if err != nil || again == nil || len(again.Data) != 1 {
		t.Fatalf("second ListStatusChecked() response=%#v err=%v", again, err)
	}
	if len(again.Data[0].Tools) != 1 || again.Data[0].Tools[0].Name != "open_widget" {
		t.Fatalf("second tools = %#v, want the retained open_widget catalog", again.Data[0].Tools)
	}
	if initialize, tools, resources, templates := counts.snapshot(); initialize != 1 || tools != 1 || resources != 0 || templates != 0 {
		t.Fatalf("lightweight reuse initialize/tools/resources/templates = %d/%d/%d/%d, want 1/1/0/0",
			initialize, tools, resources, templates)
	}

	// A selected-server Full read reuses the live connection and retained tool
	// catalog too, listing resources and templates on that connection.
	selectedName := "widget"
	selectedFull, err := service.ListStatusChecked(&MCPListServerStatusParams{
		ThreadID:   &threadID,
		ServerName: &selectedName,
		Detail:     &MCPServerStatusDetail{Mode: MCPServerStatusDetailFull},
	})
	if err != nil || selectedFull == nil || len(selectedFull.Data) != 1 {
		t.Fatalf("selected full ListStatusChecked() response=%#v err=%v", selectedFull, err)
	}
	if initialize, tools, resources, templates := counts.snapshot(); initialize != 1 || tools != 1 || resources != 1 || templates != 1 {
		t.Fatalf("selected full reuse initialize/tools/resources/templates = %d/%d/%d/%d, want 1/1/1/1",
			initialize, tools, resources, templates)
	}
	if len(selectedFull.Data[0].Tools) != 1 || len(selectedFull.Data[0].Resources) != 1 || len(selectedFull.Data[0].ResourceTemplates) != 1 {
		t.Fatalf("selected full inventory = %#v, want retained tools with resources and templates", selectedFull.Data[0])
	}

	full, err := service.ListStatusChecked(&MCPListServerStatusParams{
		ThreadID: &threadID,
		Detail:   &MCPServerStatusDetail{Mode: MCPServerStatusDetailFull},
	})
	if err != nil || full == nil || len(full.Data) != 1 {
		t.Fatalf("full ListStatusChecked() response=%#v err=%v", full, err)
	}
	if initialize, tools, resources, templates := counts.snapshot(); initialize != 1 || tools != 1 || resources != 2 || templates != 2 {
		t.Fatalf("full reuse initialize/tools/resources/templates = %d/%d/%d/%d, want 1/1/2/2",
			initialize, tools, resources, templates)
	}
	if len(full.Data[0].Tools) != 1 || full.Data[0].Tools[0].Name != "open_widget" {
		t.Fatalf("full tools = %#v, want the retained open_widget catalog", full.Data[0].Tools)
	}
	if len(full.Data[0].Resources) != 1 || len(full.Data[0].ResourceTemplates) != 1 {
		t.Fatalf("full inventory = %#v / %#v, want one resource and one template",
			full.Data[0].Resources, full.Data[0].ResourceTemplates)
	}

	// The default detail is Full, so it reuses the connection and catalog again
	// while listing resources and templates afresh.
	defaultDetail, err := service.ListStatusChecked(&MCPListServerStatusParams{ThreadID: &threadID})
	if err != nil || defaultDetail == nil || len(defaultDetail.Data) != 1 {
		t.Fatalf("default ListStatusChecked() response=%#v err=%v", defaultDetail, err)
	}
	if len(defaultDetail.Data[0].Tools) != 1 || len(defaultDetail.Data[0].Resources) != 1 || len(defaultDetail.Data[0].ResourceTemplates) != 1 {
		t.Fatalf("default inventory = %#v, want retained tools with refreshed resources and templates", defaultDetail.Data[0])
	}
	if initialize, tools, resources, templates := counts.snapshot(); initialize != 1 || tools != 1 || resources != 3 || templates != 3 {
		t.Fatalf("default reuse initialize/tools/resources/templates = %d/%d/%d/%d, want 1/1/3/3",
			initialize, tools, resources, templates)
	}
}

// TestPaginatedThreadStatusRediscoversEnvironmentCredentialsLikeRust mirrors the
// other half of Rust #61738/#69475: a connection whose credential comes from the
// environment may change between reads, so both lightweight and Full paginated
// reads list its tools again instead of reusing the published catalog. Full
// reads also list resources and templates each time.
func TestPaginatedThreadStatusRediscoversEnvironmentCredentialsLikeRust(t *testing.T) {
	t.Setenv("CODEX_TEST_MCP_STATUS_TOKEN", "env-token")
	counts, server := newRecordingMCPStatusServer(t)
	service := NewMCPService(&RuntimeConfig{Servers: map[string]ServerRegistration{
		"widget": {Config: ServerConfig{
			URL:               server.URL,
			Enabled:           true,
			BearerTokenEnvVar: "CODEX_TEST_MCP_STATUS_TOKEN",
		}},
	}})
	defer service.Close()

	threadID := "thread-env"
	detail := &MCPServerStatusDetail{Mode: MCPServerStatusDetailToolsAndAuthOnly}
	for read := 1; read <= 2; read++ {
		response, err := service.ListStatusChecked(&MCPListServerStatusParams{ThreadID: &threadID, Detail: detail})
		if err != nil || response == nil || len(response.Data) != 1 {
			t.Fatalf("read %d ListStatusChecked() response=%#v err=%v", read, response, err)
		}
		if len(response.Data[0].Tools) != 1 {
			t.Fatalf("read %d tools = %#v, want open_widget", read, response.Data[0].Tools)
		}
		if _, tools, resources, templates := counts.snapshot(); tools != int64(read) || resources != 0 || templates != 0 {
			t.Fatalf("read %d tools/resources/templates = %d/%d/%d, want %d/0/0",
				read, tools, resources, templates, read)
		}
	}

	fullDetail := &MCPServerStatusDetail{Mode: MCPServerStatusDetailFull}
	for read := 1; read <= 2; read++ {
		response, err := service.ListStatusChecked(&MCPListServerStatusParams{ThreadID: &threadID, Detail: fullDetail})
		if err != nil || response == nil || len(response.Data) != 1 {
			t.Fatalf("full read %d ListStatusChecked() response=%#v err=%v", read, response, err)
		}
		if len(response.Data[0].Tools) != 1 || len(response.Data[0].Resources) != 1 || len(response.Data[0].ResourceTemplates) != 1 {
			t.Fatalf("full read %d inventory = %#v, want tools with resources and templates", read, response.Data[0])
		}
		if _, tools, resources, templates := counts.snapshot(); tools != int64(2+read) || resources != int64(read) || templates != int64(read) {
			t.Fatalf("full read %d tools/resources/templates = %d/%d/%d, want %d/%d/%d",
				read, tools, resources, templates, 2+read, read, read)
		}
	}
}
