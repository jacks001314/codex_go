//go:build windows

package network

import "testing"

// Rust #67976: Windows must not expand DNS search suffixes for proxy targets,
// so every lookup name is absolute and carries exactly one trailing dot.
func TestProxyLookupNameIsAbsoluteOnWindowsLikeRust(t *testing.T) {
	for _, tc := range []struct {
		host string
		want string
	}{
		{host: "blocked", want: "blocked."},
		{host: "blocked.example.com", want: "blocked.example.com."},
		{host: "blocked.example.com.", want: "blocked.example.com."},
		{host: "blocked.example.com..", want: "blocked.example.com."},
		{host: " blocked.example.com ", want: "blocked.example.com."},
	} {
		if got := proxyLookupName(tc.host); got != tc.want {
			t.Fatalf("proxyLookupName(%q) = %q, want %q", tc.host, got, tc.want)
		}
	}
}
