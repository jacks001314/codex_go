package cloudclient

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func newEnvironmentCatalogClient(t *testing.T, handler http.HandlerFunc) (*Client, *httptest.Server) {
	t.Helper()
	server := httptest.NewServer(handler)
	client, err := New(server.URL, Credentials{BearerToken: "token", AccountID: "account"})
	if err != nil {
		server.Close()
		t.Fatalf("New() error = %v", err)
	}
	client.httpClient = server.Client()
	return client, server
}

// Rust #61956: the saved environment catalog follows each scope's cursors,
// drops the default environment, and marks workspace-shared entries.
func TestSavedEnvironmentCatalogFollowsEachScopeCursorLikeRust(t *testing.T) {
	var requests []*http.Request
	responses := []string{
		`{"data":[{"id":"asenvcfg_base","name":"Default"}],"next_cursor":"a+b"}`,
		`{"data":[{"id":"asenvcfg_personal","name":"Personal Rust"},{"id":"","name":"Broken"}],"next_cursor":null}`,
		`{"data":[{"id":"ws~asenvcfg_saved","name":"Team Rust"},{"id":"ws~blank","name":"   "}],"next_cursor":null}`,
	}
	client, server := newEnvironmentCatalogClient(t, func(w http.ResponseWriter, r *http.Request) {
		requests = append(requests, r.Clone(context.Background()))
		if len(requests) > len(responses) {
			http.Error(w, "unexpected request", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(responses[len(requests)-1]))
	})
	defer server.Close()
	defer client.Close()

	environments, err := client.ListSavedEnvironments(context.Background())
	if err != nil {
		t.Fatalf("ListSavedEnvironments() error = %v", err)
	}
	want := []SavedEnvironment{
		{ID: "asenvcfg_personal", Name: "Personal Rust"},
		{ID: "ws~asenvcfg_saved", Name: "Team Rust", WorkspaceShared: true},
	}
	if len(environments) != len(want) {
		t.Fatalf("environments = %#v", environments)
	}
	for index, environment := range want {
		if environments[index] != environment {
			t.Fatalf("environments[%d] = %#v, want %#v", index, environments[index], environment)
		}
	}
	wantQueries := []string{
		"scope=user&limit=100&omitDraft=true&view=picker",
		"scope=user&limit=100&omitDraft=true&view=picker&cursor=a%2Bb",
		"scope=workspace&limit=100&omitDraft=true&view=picker",
	}
	if len(requests) != len(wantQueries) {
		t.Fatalf("requests = %d, want %d", len(requests), len(wantQueries))
	}
	for index, request := range requests {
		if request.URL.Path != "/v1/environment-configs" || request.URL.RawQuery != wantQueries[index] {
			t.Fatalf("request[%d] = %s?%s", index, request.URL.Path, request.URL.RawQuery)
		}
		if got := request.Header.Get("Authorization"); got != "Bearer token" {
			t.Fatalf("authorization = %q", got)
		}
		if got := request.Header.Get("chatgpt-account-id"); got != "account" {
			t.Fatalf("account header = %q", got)
		}
		if got := request.Header.Get("x-openai-product-sku"); got != "codex" {
			t.Fatalf("product sku = %q", got)
		}
	}
}

// Rust #61956: any failed, oversized, or malformed page fails the read
// instead of returning a partial catalog.
func TestSavedEnvironmentCatalogRejectsBadPagesLikeRust(t *testing.T) {
	cases := []struct {
		name    string
		handler http.HandlerFunc
	}{
		{
			name: "status",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				http.Error(w, "unavailable", http.StatusServiceUnavailable)
			},
		},
		{
			name: "malformed",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte("{"))
			},
		},
		{
			name: "oversized",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(`{"data":[{"id":"a","name":"` + strings.Repeat("x", environmentCatalogMaxBytes) + `"}]}`))
			},
		},
		{
			name: "repeated cursor",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(`{"data":[],"next_cursor":"same"}`))
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			client, server := newEnvironmentCatalogClient(t, tc.handler)
			defer server.Close()
			defer client.Close()
			environments, err := client.ListSavedEnvironments(context.Background())
			if !errors.Is(err, ErrEnvironmentCatalogUnavailable) || environments != nil {
				t.Fatalf("ListSavedEnvironments() = %#v, %v", environments, err)
			}
		})
	}
}

func TestEnvironmentFilePreviewBoundsDownloadAndKeepsFailuresPrivateLikeRust(t *testing.T) {
	var requests []*http.Request
	responses := []struct {
		status int
		body   string
	}{
		{http.StatusOK, "data"},
		{http.StatusOK, "large"},
		{http.StatusForbidden, "private error"},
	}
	client, server := newEnvironmentCatalogClient(t, func(w http.ResponseWriter, r *http.Request) {
		requests = append(requests, r.Clone(context.Background()))
		index := len(requests) - 1
		if index >= len(responses) {
			http.Error(w, "unexpected", http.StatusInternalServerError)
			return
		}
		w.WriteHeader(responses[index].status)
		_, _ = w.Write([]byte(responses[index].body))
	})
	defer server.Close()
	defer client.Close()
	read := func() ([]byte, error) {
		return client.ReadEnvironmentFile(context.Background(), "vm/A", "file:///workspace", "file:///workspace/test%20%23%3F.md", 4)
	}
	if got, err := read(); err != nil || string(got) != "data" {
		t.Fatalf("first read = %q, %v", got, err)
	}
	if len(requests) != 1 {
		t.Fatalf("requests = %d", len(requests))
	}
	request := requests[0]
	if request.Method != http.MethodGet || request.URL.EscapedPath() != "/v1/environments/vm%2FA/file" {
		t.Fatalf("request path = %s %s", request.Method, request.URL.EscapedPath())
	}
	wantQuery := "root=file%3A%2F%2F%2Fworkspace&path=file%3A%2F%2F%2Fworkspace%2Ftest%2520%2523%253F.md"
	if request.URL.RawQuery != wantQuery {
		t.Fatalf("query = %q, want %q", request.URL.RawQuery, wantQuery)
	}
	if request.Header.Get("Authorization") != "Bearer token" || request.Header.Get("chatgpt-account-id") != "account" || request.Header.Get("x-openai-product-sku") != "codex" {
		t.Fatalf("headers = %#v", request.Header)
	}
	if _, err := read(); !errors.Is(err, ErrFilePreviewTooLarge) {
		t.Fatalf("oversized read error = %v", err)
	}
	if _, err := read(); !errors.Is(err, ErrFilePreviewUnavailable) {
		t.Fatalf("failed read error = %v", err)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return f(request)
}

func TestCloudRESTClientKeepsCatalogTimeoutAndFilePreviewBudgetLikeRust(t *testing.T) {
	client := newCloudRESTClient()
	if client.Timeout != environmentCatalogTimeout {
		t.Fatalf("catalog HTTP timeout = %v, want %v", client.Timeout, environmentCatalogTimeout)
	}
	var requestDeadline time.Time
	transport := roundTripFunc(func(request *http.Request) (*http.Response, error) {
		requestDeadline, _ = request.Context().Deadline()
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader("preview")),
			Header:     make(http.Header),
			Request:    request,
		}, nil
	})
	scoped := *client
	scoped.Transport = transport
	cloud := &Client{
		origin:      mustURL("https://chatgpt.example"),
		credentials: Credentials{BearerToken: "token", AccountID: "account"},
		httpClient:  &scoped,
	}
	raw, err := cloud.ReadEnvironmentFile(context.Background(), "vm_A", "file:///workspace", "file:///workspace/a.md", 64)
	if err != nil || string(raw) != "preview" {
		t.Fatalf("ReadEnvironmentFile() = %q, %v", raw, err)
	}
	if requestDeadline.IsZero() || time.Until(requestDeadline) < 20*time.Second {
		t.Fatalf("file preview deadline was truncated: %v", requestDeadline)
	}
	if client.Timeout != environmentCatalogTimeout {
		t.Fatalf("file preview mutated shared HTTP timeout: %v", client.Timeout)
	}
}

func mustURL(raw string) *url.URL {
	parsed, err := url.Parse(raw)
	if err != nil {
		panic(err)
	}
	return parsed
}
