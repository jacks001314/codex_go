package execserver

import (
	"bytes"
	"context"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// captureHTTPDiagnostics routes the exec-server diagnostic log into a buffer for
// the duration of one test.
func captureHTTPDiagnostics(t *testing.T) *bytes.Buffer {
	t.Helper()
	buffer := &bytes.Buffer{}
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(buffer, &slog.HandlerOptions{Level: slog.LevelWarn})))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return buffer
}

// Rust #66300 `exec_server_http_request_honors_optional_timeout`: a short
// timeout still fails a delayed response, the failure is reported after the
// deadline elapsed, and the executor classifies it as a timeout (Rust's
// `http/request send failed` diagnostic with `error_is_timeout=true`).
func TestHTTPRequestShortTimeoutIsClassifiedAsTimeoutLikeRust(t *testing.T) {
	const requestTimeoutMS = 10
	const responseDelay = requestTimeoutMS * 10 * time.Millisecond
	logs := captureHTTPDiagnostics(t)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(responseDelay)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("too-late"))
	}))
	defer upstream.Close()

	timeout := uint64(requestTimeoutMS)
	startedAt := time.Now()
	_, err := doHTTPRequest(context.Background(), &HTTPRequestParams{
		Method:    http.MethodGet,
		URL:       upstream.URL,
		TimeoutMS: &timeout,
	})
	elapsed := time.Since(startedAt)
	if err == nil {
		t.Fatal("doHTTPRequest() error = nil")
	}
	if !strings.HasPrefix(err.Error(), "http/request failed: ") {
		t.Fatalf("unexpected timeout error: %v", err)
	}
	if minimum := requestTimeoutMS * time.Millisecond; elapsed < minimum {
		t.Fatalf("request failed in %v before the %v deadline: %v", elapsed, minimum, err)
	}
	output := logs.String()
	if !strings.Contains(output, "http/request send failed") {
		t.Fatalf("missing send failure diagnostic: %s", output)
	}
	if !strings.Contains(output, "error_is_timeout=true") {
		t.Fatalf("executor did not classify the request failure as a timeout: %s", output)
	}
	if !strings.Contains(output, "http_method=GET") {
		t.Fatalf("diagnostic lost the request method: %s", output)
	}
	if strings.Contains(output, upstream.URL) {
		t.Fatalf("diagnostic leaked the request URL: %s", output)
	}
}

// The connect classification is the second attribute Rust logs, and it is what
// tells an unreachable executor apart from a slow one in the same message.
func TestHTTPRequestConnectFailureIsClassifiedLikeRust(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	address := listener.Addr().String()
	if err := listener.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	logs := captureHTTPDiagnostics(t)
	_, err = doHTTPRequest(context.Background(), &HTTPRequestParams{
		Method: http.MethodGet,
		URL:    "http://" + address + "/",
	})
	if err == nil {
		t.Fatal("doHTTPRequest() error = nil")
	}
	output := logs.String()
	if !strings.Contains(output, "error_is_connect=true") {
		t.Fatalf("executor did not classify the request failure as a connect failure: %s", output)
	}
	if !strings.Contains(output, "error_is_timeout=false") {
		t.Fatalf("connect failure was reported as a timeout: %s", output)
	}
}
