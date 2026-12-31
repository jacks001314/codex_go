package execserver

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func newCheckedBinaryTestEnvironment(t *testing.T, readers ...EnvironmentConfigReader) (*Client, string, *Server) {
	t.Helper()
	executorIdentity, err := generateRemoteNoiseIdentity()
	if err != nil {
		t.Fatalf("generate executor identity: %v", err)
	}
	executorServer := NewServer()
	t.Cleanup(executorServer.shutdownSessions)
	reader := EnvironmentConfigReader(emptyTestConfigReader{})
	if len(readers) > 0 && readers[0] != nil {
		reader = readers[0]
	}
	executorServer.SetEnvironmentConfigReader(reader)
	dir := t.TempDir()
	var registry *httptest.Server
	relayDone := make(chan error, 1)
	relay := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, acceptErr := websocket.Accept(w, r, nil)
		if acceptErr != nil {
			relayDone <- acceptErr
			return
		}
		relayDone <- executorServer.serveNoiseRelayConnection(
			r.Context(), conn,
			RemoteEnvironmentConfig{
				BaseURL:       registry.URL,
				EnvironmentID: remoteRelayTestEnvironmentID,
				HTTPClient:    registry.Client(),
			},
			&remoteRegistrationResponse{
				EnvironmentID:          remoteRelayTestEnvironmentID,
				ExecutorRegistrationID: remoteRelayTestRegistrationID,
			},
			executorIdentity,
		)
	}))
	relayURL := "ws" + strings.TrimPrefix(relay.URL, "http")
	registry = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/cloud/environment/environment-1/connect":
			_ = json.NewEncoder(w).Encode(remoteConnectResponse{
				EnvironmentID:           remoteRelayTestEnvironmentID,
				URL:                     relayURL,
				SecurityProfile:         RemoteSecurityProfile,
				ExecutorRegistrationID:  remoteRelayTestRegistrationID,
				ExecutorPublicKey:       executorIdentity.PublicKey(),
				HarnessKeyAuthorization: "authorization-1",
			})
		case "/cloud/environment/environment-1/validate":
			_ = json.NewEncoder(w).Encode(remoteHarnessValidationResponse{Valid: true})
		default:
			http.NotFound(w, r)
		}
	}))
	provider, err := NewRegistryNoiseRendezvousConnectProvider(RemoteEnvironmentConfig{
		BaseURL: registry.URL, EnvironmentID: remoteRelayTestEnvironmentID, HTTPClient: registry.Client(),
	})
	if err != nil {
		t.Fatalf("new provider: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	client, err := DialNoiseRendezvousClient(ctx, provider, DialClientOptions{ClientName: "binary-file-test"})
	if err != nil {
		registry.Close()
		relay.Close()
		executorIdentity.Destroy()
		t.Fatalf("DialNoiseRendezvousClient error = %v", err)
	}
	t.Cleanup(func() {
		_ = client.Close()
		relay.CloseClientConnections()
		registry.CloseClientConnections()
		relay.Close()
		registry.Close()
		executorIdentity.Destroy()
	})
	return client, dir, executorServer
}

type emptyTestConfigReader struct{}

func (emptyTestConfigReader) ReadEnvironmentConfig(params *EnvironmentConfigReadParams, preferMXC *bool) (*EnvironmentConfigReadResponse, error) {
	return &EnvironmentConfigReadResponse{
		CodexHomeDir: params.CWD,
		Config:       EnvironmentConfigLayerStack{Layers: []EnvironmentConfigLayer{}},
		Requirements: EnvironmentConfigLayerStack{Layers: []EnvironmentConfigLayer{}},
	}, nil
}

type nonEmptyTestConfigReader struct{}

func (nonEmptyTestConfigReader) ReadEnvironmentConfig(params *EnvironmentConfigReadParams, preferMXC *bool) (*EnvironmentConfigReadResponse, error) {
	return &EnvironmentConfigReadResponse{
		CodexHomeDir: params.CWD,
		Config: EnvironmentConfigLayerStack{
			Layers: []EnvironmentConfigLayer{{Source: "test", BaseDir: params.CWD, TOML: "features = {}"}},
		},
		Requirements: EnvironmentConfigLayerStack{Layers: []EnvironmentConfigLayer{}},
	}, nil
}

func TestCheckedBinaryFileDownloadOverNoiseConnectionLikeRust(t *testing.T) {
	client, dir, _ := newCheckedBinaryTestEnvironment(t)
	if !client.CheckedBinaryFileRead() {
		t.Fatal("Noise initialize did not advertise checkedBinaryFileRead")
	}
	contents := make([]byte, 17*512*1024+3)
	for i := range contents {
		contents[i] = byte(i % 251)
	}
	path := filepath.Join(dir, "download.bin")
	if err := os.WriteFile(path, contents, 0o600); err != nil {
		t.Fatal(err)
	}
	sandbox := &FileSystemSandboxContext{
		Permissions:    json.RawMessage(`{"profile":"read-only"}`),
		CWD:            fileURIFromNativePath(dir),
		WorkspaceRoots: []string{fileURIFromNativePath(dir)},
		UserHomeDir:    fileURIFromNativePath(dir),
	}
	// Read-only permission profile is not needed for the unrestricted path;
	// the server still validates the provisional sandbox context.
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	file, err := client.FSReadFileStreamNegotiated(ctx, fileURIFromNativePath(path), sandbox)
	if err != nil {
		t.Fatalf("FSReadFileStreamNegotiated error = %v", err)
	}
	if file.Size != uint64(len(contents)) {
		t.Fatalf("size = %d, want %d", file.Size, len(contents))
	}
	var got []byte
	for {
		chunk, done, err := file.Stream.Next(ctx)
		if err != nil {
			t.Fatalf("Next error = %v", err)
		}
		got = append(got, chunk...)
		if done {
			break
		}
	}
	if !bytes.Equal(got, contents) {
		t.Fatalf("downloaded %d bytes, want %d", len(got), len(contents))
	}
}

func TestCheckedBinaryFileReadCheckConfigAndSameConnectionOpenLikeRust(t *testing.T) {
	client, dir, _ := newCheckedBinaryTestEnvironment(t, nonEmptyTestConfigReader{})
	contents := []byte("checked file contents")
	path := filepath.Join(dir, "checked.bin")
	if err := os.WriteFile(path, contents, 0o600); err != nil {
		t.Fatal(err)
	}
	sandbox := &FileSystemSandboxContext{
		Permissions:    json.RawMessage(`{"profile":"read-only"}`),
		CWD:            fileURIFromNativePath(dir),
		WorkspaceRoots: []string{fileURIFromNativePath(dir)},
		UserHomeDir:    fileURIFromNativePath(dir),
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	check := EnvironmentConfigReadParams{
		CWD:         fileURIFromNativePath(dir),
		ConfigPaths: [][]string{{"features"}},
	}
	checked, err := client.FSReadFileStreamChecked(ctx, fileURIFromNativePath(path), check, sandbox)
	if err != nil {
		t.Fatalf("FSReadFileStreamChecked error = %v", err)
	}
	if checked == nil || checked.Pending == nil {
		t.Fatalf("checked = %#v, want PendingFileRead for non-empty stub policy", checked)
	}
	if checked.Pending.Context.Path != fileURIFromNativePath(path) {
		t.Fatalf("pending context path = %q", checked.Pending.Context.Path)
	}
	pending := checked.Pending
	stream, err := pending.Open(ctx, sandbox)
	if err != nil {
		t.Fatalf("PendingFileRead.Open error = %v", err)
	}
	var got []byte
	for {
		chunk, done, err := stream.Stream.Next(ctx)
		if err != nil {
			t.Fatalf("Next error = %v", err)
		}
		got = append(got, chunk...)
		if done {
			break
		}
	}
	if !bytes.Equal(got, contents) {
		t.Fatalf("opened contents = %q, want %q", got, contents)
	}
	client.mu.Lock()
	oldConn := client.conn
	client.mu.Unlock()
	if oldConn == nil {
		t.Fatal("client lost connection unexpectedly")
	}
	_ = client.failTransport(oldConn, os.ErrClosed)
	// Reusing the same approval after the connection changed must fail.
	client.mu.Lock()
	client.checkedBinaryFileRead = true
	client.mu.Unlock()
	if _, err := pending.Open(ctx, sandbox); err == nil {
		t.Fatal("PendingFileRead.Open succeeded after connection replacement")
	}
}

var _ = sync.Mutex{}
