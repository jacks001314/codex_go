//go:build windows

package network

import (
	"context"
	"net"
	"strings"
)

// proxyLookupName makes a proxy target absolute before Windows resolves it
// (Rust #67976 system_dns::lookup_name). The proxy checks policy against the
// name the client asked for, so a DNS search suffix must not rewrite an allowed
// short name into a different host afterwards. Exactly one trailing dot keeps
// multi-label names absolute and leaves an already-absolute name unchanged.
func proxyLookupName(host string) string {
	return strings.TrimRight(strings.TrimSpace(host), ".") + "."
}

// proxyLookupIPAddr resolves a proxy target host through the Windows system
// resolver. Go already uses the native resolver on Windows, so lookups never
// bind a UDP port of their own; forcing an absolute name is the part of the
// system-resolver behavior the proxy depends on (Rust #67976).
//
// It stays a package-level indirection so tests can script the DNS layer
// (mirrors Rust #51650's injectable lookup).
var proxyLookupIPAddr = func(ctx context.Context, host string) ([]net.IPAddr, error) {
	return net.DefaultResolver.LookupIPAddr(ctx, proxyLookupName(host))
}
