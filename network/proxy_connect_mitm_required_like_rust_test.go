package network

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"net/url"
	"strings"
	"testing"
	"time"
)

// Rust #66300 `http_connect_accept_blocks_hooked_host_in_full_mode_without_mitm_state`:
// a CONNECT to a host that requires MITM is blocked when no MITM material is
// available. The upstream stabilization also stopped the check from needing
// public DNS: the host is reserved, and local binding lets it be dialed
// without resolution.
func TestProxyServerBlocksConnectWhenMITMRequiredButUnavailableLikeRust(t *testing.T) {
	const reservedHost = "hook.example.invalid"
	settings := DefaultProxySettings()
	settings.Enabled = true
	settings.Mode = ProxyModeLimited
	settings.MITM = false
	settings.EnableSocks5 = false
	settings.ProxyURL = "http://127.0.0.1:0"
	settings.SetAllowedDomains([]string{reservedHost})
	settings.AllowLocalBinding = true
	prepared, err := StartProxyManagedNetwork(context.Background(), ProxyConfig{Network: settings}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer prepared.Close()
	proxyURL, err := url.Parse(prepared.Env["HTTP_PROXY"])
	if err != nil {
		t.Fatal(err)
	}
	conn, err := net.DialTimeout("tcp", proxyURL.Host, 3*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	target := reservedHost + ":8443"
	if _, err := fmt.Fprintf(conn, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", target, target); err != nil {
		t.Fatal(err)
	}
	reader := bufio.NewReader(conn)
	status, err := reader.ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(status, " 403 ") {
		t.Fatalf("CONNECT status = %q, want 403", status)
	}
	headers := map[string]string{}
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			t.Fatal(err)
		}
		if line == "\r\n" {
			break
		}
		name, value, ok := strings.Cut(strings.TrimRight(line, "\r\n"), ":")
		if !ok {
			continue
		}
		headers[strings.ToLower(strings.TrimSpace(name))] = strings.TrimSpace(value)
	}
	if got := headers["x-proxy-error"]; got != "blocked-by-mitm-required" {
		t.Fatalf("x-proxy-error = %q, want blocked-by-mitm-required (headers = %v)", got, headers)
	}
}
