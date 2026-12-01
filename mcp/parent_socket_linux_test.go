//go:build linux

package mcp

import (
	"io"
	"net"
	"os"
	"path/filepath"
	"testing"
)

func TestParentSocketConnectValidatesAndAuthenticatesLikeRust(t *testing.T) {
	if socket := (&parentSocket{Path: "relative.sock", PID: os.Getpid()}); func() bool {
		conn, err := socket.connect()
		if conn != nil {
			_ = conn.Close()
		}
		return err != nil
	}() == false {
		t.Fatal("relative socket path connected")
	}

	inner := t.TempDir() // MkdirTemp creates a user-owned 0700 directory
	public := filepath.Join(inner, "public")
	if err := os.Mkdir(public, 0o755); err != nil {
		t.Fatal(err)
	}
	listenerPath := filepath.Join(public, "mcp.sock")
	listener, err := net.Listen("unix", listenerPath)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	if conn, err := (&parentSocket{Path: listenerPath, PID: os.Getpid()}).connect(); err == nil {
		_ = conn.Close()
		t.Fatal("socket in a mode-0755 directory connected")
	}

	secure := t.TempDir()
	securePath := filepath.Join(secure, "mcp.sock")
	secureListener, err := net.Listen("unix", securePath)
	if err != nil {
		t.Fatal(err)
	}
	defer secureListener.Close()
	go func() {
		conn, err := secureListener.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		buffer := make([]byte, 5)
		if _, err := io.ReadFull(conn, buffer); err != nil {
			return
		}
		_, _ = conn.Write([]byte("pong\n"))
	}()
	conn, err := (&parentSocket{Path: securePath, PID: os.Getpid()}).connect()
	if err != nil {
		t.Fatalf("connect() error = %v", err)
	}
	defer conn.Close()
	if _, err := conn.Write([]byte("ping\n")); err != nil {
		t.Fatal(err)
	}
	response := make([]byte, 5)
	if _, err := io.ReadFull(conn, response); err != nil || string(response) != "pong\n" {
		t.Fatalf("round trip = %q, %v", response, err)
	}

	if conn, err := (&parentSocket{Path: securePath, PID: os.Getpid() + 1}).connect(); err == nil {
		_ = conn.Close()
		t.Fatal("socket with a foreign PID connected")
	}
}
