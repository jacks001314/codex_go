package execserver

// Mirrors Rust #66615 (exec-server/src/file_handle.rs, server/file_system_handler.rs):
// an open reserves its handle ID before dispatch, so fs/close can cancel it, and
// an open that started before the close cannot install a handle afterwards.

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestClosedReservedHandleCannotInstallLikeRust(t *testing.T) {
	server := NewServer()
	path := filepath.Join(t.TempDir(), "cancelled.bin")
	if err := os.WriteFile(path, []byte("contents"), 0o600); err != nil {
		t.Fatalf("write source file: %v", err)
	}

	registration, err := server.reserveFileHandleOpen("cancelled")
	if err != nil {
		t.Fatalf("reserveFileHandleOpen() error = %v", err)
	}
	if slots := len(server.fileSlots); slots != 1 {
		t.Fatalf("reserved slots = %d, want the pending open counted", slots)
	}

	// fs/close lands while the open is still running: it frees the ID and
	// acknowledges the close without returning the opener's slot.
	if _, err := server.closeFile(&FSCloseParams{HandleID: "cancelled"}); err != nil {
		t.Fatalf("closeFile() error = %v", err)
	}
	if _, ok := server.handles["cancelled"]; ok {
		t.Fatal("closed reservation still occupies its handle ID")
	}
	if slots := len(server.fileSlots); slots != 1 {
		t.Fatalf("slots after close = %d, want the opener to keep its slot until I/O finishes", slots)
	}

	file, err := os.Open(path)
	if err != nil {
		t.Fatalf("open source file: %v", err)
	}
	err = registration.install(file)
	_ = file.Close()
	if err == nil || !strings.Contains(err.Error(), "was closed while opening") {
		t.Fatalf("install() error = %v, want the closed reservation rejected", err)
	}
	if _, ok := server.handles["cancelled"]; ok {
		t.Fatal("install() resurrected a closed handle")
	}
	if slots := len(server.fileSlots); slots != 0 {
		t.Fatalf("slots after the open finished = %d, want the slot returned", slots)
	}
}

func TestReservedHandleIsNotReadableLikeRust(t *testing.T) {
	server := NewServer()
	registration, err := server.reserveFileHandleOpen("pending")
	if err != nil {
		t.Fatalf("reserveFileHandleOpen() error = %v", err)
	}
	if _, err := server.acquireFileHandle("pending"); err == nil || !strings.Contains(err.Error(), "unknown file handle") {
		t.Fatalf("acquireFileHandle(pending) error = %v, want the reservation treated as unknown", err)
	}
	// A reservation that never installed returns its slot on abort.
	registration.abort()
	if slots := len(server.fileSlots); slots != 0 {
		t.Fatalf("slots after abort = %d, want none reserved", slots)
	}
}
