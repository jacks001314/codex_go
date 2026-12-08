package network

import (
	"context"
	"net"
	"testing"
)

// Rust #66295: an exact restriction written for IPv4, its IPv4-mapped form or
// its well-known NAT64 form restricts every spelling that dials that peer.
func TestProxyExactIPRestrictionsFollowNAT64SpellingsLikeRust(t *testing.T) {
	addresses := []string{"8.8.8.8", "::ffff:8.8.8.8", "64:ff9b::8.8.8.8"}
	for _, rule := range addresses {
		denyMatcher, err := CompileProxyDomainMatcher([]string{rule}, true)
		if err != nil {
			t.Fatalf("deny matcher %q error = %v", rule, err)
		}
		reviewMatcher, err := CompileProxyDomainMatcher([]string{rule}, false)
		if err != nil {
			t.Fatalf("review matcher %q error = %v", rule, err)
		}
		for _, address := range addresses {
			ip := net.ParseIP(address)
			if !denyMatcher.RestrictsIP(ip) {
				t.Fatalf("deny rule %q must restrict %q", rule, address)
			}
			if !reviewMatcher.RestrictsIP(ip) {
				t.Fatalf("review rule %q must restrict %q", rule, address)
			}
		}
		if denyMatcher.RestrictsIP(net.ParseIP("8.8.4.4")) {
			t.Fatalf("deny rule %q must not restrict 8.8.4.4", rule)
		}
	}
}

// Rust #66295: a wildcard still matches the NAT64 route itself and does not
// widen into the embedded IPv4 destination.
func TestProxyNAT64WildcardRestrictsTheTranslatedRouteLikeRust(t *testing.T) {
	denied, err := CompileProxyDomainMatcher([]string{"64:ff9b::*"}, true)
	if err != nil {
		t.Fatalf("CompileProxyDomainMatcher() error = %v", err)
	}
	if !denied.RestrictsIP(net.ParseIP("64:ff9b::8.8.8.8")) {
		t.Fatal("64:ff9b::* must restrict 64:ff9b::8.8.8.8")
	}
	if denied.RestrictsIP(net.ParseIP("8.8.8.8")) {
		t.Fatal("64:ff9b::* must not restrict 8.8.8.8")
	}
}

// Rust #66295: the well-known NAT64 prefix is classified by its embedded IPv4
// address, and the local-use prefix is never public.
func TestProxyNonPublicClassificationForNAT64LikeRust(t *testing.T) {
	for _, address := range []string{"64:ff9b::192.0.2.1", "64:ff9b:1::192.0.2.1", "64:ff9b::10.0.0.1"} {
		if !IsNonPublicProxyIP(net.ParseIP(address)) {
			t.Fatalf("%s must be classified non-public", address)
		}
	}
	if IsNonPublicProxyIP(net.ParseIP("64:ff9b::8.8.8.8")) {
		t.Fatal("64:ff9b::8.8.8.8 must stay public")
	}
}

// Rust #66295: an allowed hostname that resolves to a NAT64 form of a denied
// address is still blocked.
func TestResolvedNAT64AddressHonorsDenyRulesLikeRust(t *testing.T) {
	denyMatcher, err := CompileProxyDomainMatcher([]string{"8.8.8.8"}, true)
	if err != nil {
		t.Fatalf("deny matcher error = %v", err)
	}
	server := &ProxyServer{}
	server.policy.Store(&proxyRuntimePolicy{
		settings:    ProxySettings{Enabled: true, AllowLocalBinding: true},
		denyMatcher: denyMatcher,
	})
	if reason := server.resolvedAddressPolicyReason(context.Background(), ProxyProtocolSocks5TCP, "allowed.test", "443", net.ParseIP("64:ff9b::8.8.8.8")); reason != ProxyReasonDenied {
		t.Fatalf("reason = %q, want %q", reason, ProxyReasonDenied)
	}
	if reason := server.resolvedAddressPolicyReason(context.Background(), ProxyProtocolSocks5TCP, "allowed.test", "443", net.ParseIP("8.8.4.4")); reason != "" {
		t.Fatalf("reason = %q, want none", reason)
	}
}
