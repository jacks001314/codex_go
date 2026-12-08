//go:build windows

package mcp

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"testing"

	"golang.org/x/sys/windows"
)

// newLauncherPipeName returns a fresh local Codex pipe name (Rust
// `\\.\pipe\codex-mcp-{Uuid::new_v4()}`).
func newLauncherPipeName(t *testing.T) string {
	t.Helper()
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		t.Fatalf("rand.Read() error = %v", err)
	}
	raw[6] = (raw[6] & 0x0f) | 0x40
	raw[8] = (raw[8] & 0x3f) | 0x80
	encoded := hex.EncodeToString(raw[:])
	name := encoded[0:8] + "-" + encoded[8:12] + "-" + encoded[12:16] + "-" + encoded[16:20] + "-" + encoded[20:32]
	return parentMCPPipePrefix + name
}

// localLauncherBinding advertises this test process as the pipe host, the way a
// launcher publishes its own listener.
func localLauncherBinding(t *testing.T, path string) map[string]any {
	t.Helper()
	process, err := windows.GetCurrentProcess()
	if err != nil {
		t.Fatalf("GetCurrentProcess() error = %v", err)
	}
	ticks, err := processCreationTicks(process)
	if err != nil {
		t.Fatalf("processCreationTicks() error = %v", err)
	}
	return map[string]any{"path": path, "pid": os.Getpid(), "creation_time": fmt.Sprintf("%d", ticks)}
}

func launcherSocket(t *testing.T, binding map[string]any) *parentSocket {
	t.Helper()
	encoded, err := json.Marshal(map[string]any{
		"plugin_id": "plugin-1", "server_name": "docs", "id": "bind-1",
		"path": binding["path"], "pid": binding["pid"], "creation_time": binding["creation_time"],
	})
	if err != nil {
		t.Fatalf("Marshal() error = %v", err)
	}
	bindings := parentMCPBindingsFromJSON(encoded)
	if len(bindings.entries) != 1 {
		t.Fatalf("bindings = %#v, want one entry", bindings.entries)
	}
	return &bindings.entries[0].parentSocket
}

// Rust #66317: only the process that created us may advertise listeners, but it
// may name a different host PID.
func TestParentSocketLauncherMustBeTheImmediateParentLikeRust(t *testing.T) {
	parent, ok := inheritedParentPID()
	if !ok {
		t.Skip("test process has no inherited parent")
	}
	if !parentSocketIsLauncher(int(parent)) {
		t.Fatalf("parent %d was not accepted as launcher", parent)
	}
	if parentSocketIsLauncher(os.Getpid()) {
		t.Fatal("the process itself was accepted as launcher")
	}
	if parentSocketIsLauncher(0) {
		t.Fatal("pid 0 was accepted as launcher")
	}
}

// Rust #66317: only a local Codex pipe with a canonical v4 UUID may be opened.
func TestParentSocketRejectsRemoteAndNestedPipesLikeRust(t *testing.T) {
	id := newLauncherPipeName(t)[len(parentMCPPipePrefix):]
	socket := launcherSocket(t, localLauncherBinding(t, newLauncherPipeName(t)))
	for _, path := range []string{
		`\\server\pipe\codex-mcp-` + id,
		`\\?\pipe\codex-mcp-` + id,
		`\\.\pipe\codex-mcp-` + id + `\..\other`,
		`\\.\pipe\other-` + id,
		`\\.\pipe\codex-mcp-00000000-0000-0000-0000-000000000000`,
		`\\.\pipe\codex-mcp-` + id + "\x00",
	} {
		socket.Path = path
		if _, err := socket.connect(); !errors.Is(err, errInvalidParentMCPPipeAddress) {
			t.Fatalf("connect(%q) error = %v, want an invalid pipe address", path, err)
		}
	}
}

// Rust #66317: data flows over the verified pipe, and the owner is rechecked
// before a stream is returned.
func TestParentSocketRechecksPipeOwnerLikeRust(t *testing.T) {
	path := newLauncherPipeName(t)
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		t.Fatalf("UTF16PtrFromString() error = %v", err)
	}
	listener, err := windows.CreateNamedPipe(
		name,
		windows.PIPE_ACCESS_DUPLEX,
		windows.PIPE_TYPE_BYTE|windows.PIPE_READMODE_BYTE|windows.PIPE_WAIT,
		1, 4096, 4096, 0, nil,
	)
	if err != nil {
		t.Fatalf("CreateNamedPipe() error = %v", err)
	}
	socket := launcherSocket(t, localLauncherBinding(t, path))
	client, err := socket.connect()
	if err != nil {
		_ = windows.CloseHandle(listener)
		t.Fatalf("connect() error = %v", err)
	}
	if err := windows.ConnectNamedPipe(listener, nil); err != nil && !errors.Is(err, windows.ERROR_PIPE_CONNECTED) {
		t.Fatalf("ConnectNamedPipe() error = %v", err)
	}
	if _, err := client.Write([]byte("mcp")); err != nil {
		t.Fatalf("Write() error = %v", err)
	}
	buffer := make([]byte, 3)
	var read uint32
	if err := windows.ReadFile(listener, buffer, &read, nil); err != nil {
		t.Fatalf("ReadFile() error = %v", err)
	}
	if string(buffer[:read]) != "mcp" {
		t.Fatalf("server read %q, want \"mcp\"", string(buffer[:read]))
	}
	_ = client.Close()
	_ = windows.CloseHandle(listener)

	// A listener that is not the advertised host is refused.
	replacement, err := windows.CreateNamedPipe(
		name,
		windows.PIPE_ACCESS_DUPLEX,
		windows.PIPE_TYPE_BYTE|windows.PIPE_READMODE_BYTE|windows.PIPE_WAIT,
		1, 4096, 4096, 0, nil,
	)
	if err != nil {
		t.Fatalf("replacement CreateNamedPipe() error = %v", err)
	}
	defer func() { _ = windows.CloseHandle(replacement) }()
	defer func() { _ = windows.DisconnectNamedPipe(replacement) }()
	socket.PID++
	if _, err := socket.connect(); !errors.Is(err, errMCPPipeOwnerMismatch) {
		t.Fatalf("mismatched owner error = %v", err)
	}
}

// Rust #66317: malformed endpoint fields keep the binding so the connection
// fails instead of falling back to stdio.
func TestParentSocketMalformedEndpointKeepsBindingLikeRust(t *testing.T) {
	base := localLauncherBinding(t, newLauncherPipeName(t))
	type mutation struct {
		field string
		value any
		drop  bool
	}
	mutations := []mutation{
		{field: "pid", drop: true},
		{field: "pid", value: nil},
		{field: "pid", value: "invalid"},
		{field: "pid", value: float64(1<<62) * 4},
		{field: "pid", value: 0},
		{field: "pid", value: -1},
		{field: "path", drop: true},
		{field: "path", value: nil},
		{field: "path", value: 42},
	}
	for _, mutation := range mutations {
		binding := map[string]any{"plugin_id": "plugin-1", "server_name": "docs", "id": "bind-1"}
		for key, value := range base {
			binding[key] = value
		}
		if mutation.drop {
			delete(binding, mutation.field)
		} else {
			binding[mutation.field] = mutation.value
		}
		encoded, err := json.Marshal(binding)
		if err != nil {
			t.Fatalf("Marshal() error = %v", err)
		}
		bindings := parentMCPBindingsFromJSON(encoded)
		if len(bindings.entries) != 1 {
			t.Fatalf("%s=%v bindings = %#v, want the binding kept", mutation.field, mutation.value, bindings.entries)
		}
		socket := &bindings.entries[0].parentSocket
		if _, err := socket.connect(); !errors.Is(err, errInvalidParentMCPPipeAddress) {
			t.Fatalf("%s=%v connect() error = %v, want an invalid pipe address", mutation.field, mutation.value, err)
		}
	}
}

// Rust #66317: a matching PID is not enough; the creation time must still match.
func TestParentSocketRequiresOriginalCreationTimeLikeRust(t *testing.T) {
	base := localLauncherBinding(t, newLauncherPipeName(t))
	ticks := base["creation_time"].(string)
	var parsed uint64
	if _, err := fmt.Sscanf(ticks, "%d", &parsed); err != nil {
		t.Fatalf("Sscanf(%q) error = %v", ticks, err)
	}
	for name, creationTime := range map[string]any{
		"missing": nil,
		"numeric": float64(parsed),
		"stale":   fmt.Sprintf("%d", parsed-1),
	} {
		binding := map[string]any{"plugin_id": "plugin-1", "server_name": "docs", "id": "bind-1"}
		for key, value := range base {
			binding[key] = value
		}
		if creationTime == nil {
			delete(binding, "creation_time")
		} else {
			binding["creation_time"] = creationTime
		}
		encoded, err := json.Marshal(binding)
		if err != nil {
			t.Fatalf("Marshal() error = %v", err)
		}
		bindings := parentMCPBindingsFromJSON(encoded)
		if len(bindings.entries) != 1 {
			t.Fatalf("%s bindings = %#v, want the binding kept", name, bindings.entries)
		}
		socket := &bindings.entries[0].parentSocket
		if socket.host.handle != 0 {
			t.Fatalf("%s verified a host it should not trust", name)
		}
		if _, err := socket.connect(); !errors.Is(err, errUnverifiedMCPLaunchHost) {
			t.Fatalf("%s connect() error = %v, want an unverified host", name, err)
		}
	}
}
