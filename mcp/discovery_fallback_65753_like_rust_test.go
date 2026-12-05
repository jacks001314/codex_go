package mcp

import (
	"encoding/json"
	"errors"
	"testing"
)

func TestMCPDiscoveryResponseIDsMatchStringifiedNumbersLikeRust(t *testing.T) {
	tests := []struct {
		name    string
		body    string
		wantID  int64
		matches bool
		wantErr bool
	}{
		{name: "number", body: `{"jsonrpc":"2.0","id":7,"result":{}}`, wantID: 7, matches: true},
		{name: "stringified number", body: `{"jsonrpc":"2.0","id":"7","result":{}}`, wantID: 7, matches: true},
		{name: "different number", body: `{"jsonrpc":"2.0","id":"8","result":{}}`, wantID: 7},
		{name: "null", body: `{"jsonrpc":"2.0","id":null,"result":{}}`, wantID: 7},
		{name: "missing", body: `{"jsonrpc":"2.0","result":{}}`, wantID: 7},
		{name: "non decimal", body: `{"jsonrpc":"2.0","id":"7.0","result":{}}`, wantID: 7},
		{name: "whitespace", body: `{"jsonrpc":"2.0","id":" 7","result":{}}`, wantID: 7},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var httpResponse httpRPCResponse
			httpErr := json.Unmarshal([]byte(test.body), &httpResponse)
			if (httpErr != nil) != test.wantErr {
				t.Fatalf("HTTP Unmarshal() error = %v, wantErr %v", httpErr, test.wantErr)
			}
			if httpErr == nil && httpResponse.matchesID(test.wantID) != test.matches {
				t.Fatalf("HTTP matchesID(%d) = %v, want %v", test.wantID, httpResponse.matchesID(test.wantID), test.matches)
			}

			var stdioResponse stdioRPCResponse
			stdioErr := json.Unmarshal([]byte(test.body), &stdioResponse)
			if (stdioErr != nil) != test.wantErr {
				t.Fatalf("stdio Unmarshal() error = %v, wantErr %v", stdioErr, test.wantErr)
			}
			if stdioErr == nil && stdioResponse.matchesID(test.wantID) != test.matches {
				t.Fatalf("stdio matchesID(%d) = %v, want %v", test.wantID, stdioResponse.matchesID(test.wantID), test.matches)
			}
		})
	}
}

func TestMCPDiscoveryRPCErrorClassificationLikeRust(t *testing.T) {
	legacyData := json.RawMessage(`{"supported":["2025-06-18","2024-10-07"]}`)
	modernData := json.RawMessage(`{"supported":["2026-07-28","2025-06-18"]}`)
	tests := []struct {
		name         string
		rpc          *stdioRPCError
		wantFallback bool
		wantOffer    bool
	}{
		{name: "ordinary error", rpc: &stdioRPCError{Code: -32000, Message: "discovery rejected"}, wantFallback: true},
		{name: "method not found", rpc: &stdioRPCError{Code: mcpJSONRPCMethodNotFoundCode, Message: "method not found"}, wantFallback: true},
		{name: "header mismatch", rpc: &stdioRPCError{Code: mcpJSONRPCHeaderMismatchCode, Message: "header mismatch"}},
		{name: "missing capability", rpc: &stdioRPCError{Code: mcpJSONRPCMissingClientCapabilityCode, Message: "missing capability"}},
		{name: "legacy offer", rpc: &stdioRPCError{Code: mcpJSONRPCUnsupportedProtocolVersionCode, Message: "unsupported", Data: legacyData}, wantFallback: true},
		{name: "modern offer", rpc: &stdioRPCError{Code: mcpJSONRPCUnsupportedProtocolVersionCode, Message: "unsupported", Data: modernData}, wantOffer: true},
		{name: "empty offer", rpc: &stdioRPCError{Code: mcpJSONRPCUnsupportedProtocolVersionCode, Message: "unsupported", Data: json.RawMessage(`{"supported":[]}`)}},
		{name: "unknown offer", rpc: &stdioRPCError{Code: mcpJSONRPCUnsupportedProtocolVersionCode, Message: "unsupported", Data: json.RawMessage(`{"supported":["2099-01-01"]}`)}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			err := classifyMCPDiscoveryRPCError(test.rpc)
			if got := isMCPDiscoveryFallbackError(err); got != test.wantFallback {
				t.Fatalf("isMCPDiscoveryFallbackError() = %v, want %v (error %v)", got, test.wantFallback, err)
			}
			var offer *mcpModernVersionOfferError
			if got := errors.As(err, &offer); got != test.wantOffer {
				t.Fatalf("modern offer = %v, want %v (error %v)", got, test.wantOffer, err)
			}
			var remote *MCPRemoteError
			if !errors.As(err, &remote) || remote.Code != test.rpc.Code || remote.Message != test.rpc.Message {
				t.Fatalf("remote error = %#v, want code %d message %q", remote, test.rpc.Code, test.rpc.Message)
			}
		})
	}
}

func TestMCPDiscoveryVersionResultsRequireKnownLegacyOrModernLikeRust(t *testing.T) {
	tests := []struct {
		name         string
		versions     []string
		wantFallback bool
		wantErr      bool
	}{
		{name: "modern", versions: []string{modernMCPProtocol}},
		{name: "modern plus legacy", versions: []string{"2025-06-18", modernMCPProtocol}},
		{name: "known legacy", versions: []string{"2025-06-18", "2024-10-07"}, wantFallback: true, wantErr: true},
		{name: "empty", versions: []string{}, wantErr: true},
		{name: "unknown", versions: []string{"2099-01-01"}, wantErr: true},
		{name: "legacy plus unknown", versions: []string{"2025-06-18", "2099-01-01"}, wantErr: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			encoded, err := json.Marshal(map[string]any{"supportedVersions": test.versions})
			if err != nil {
				t.Fatal(err)
			}
			raw := json.RawMessage(encoded)
			err = validateMCPModernDiscovery(&raw)
			if (err != nil) != test.wantErr {
				t.Fatalf("validateMCPModernDiscovery() error = %v, wantErr %v", err, test.wantErr)
			}
			if got := isMCPDiscoveryFallbackError(err); got != test.wantFallback {
				t.Fatalf("fallback = %v, want %v (error %v)", got, test.wantFallback, err)
			}
		})
	}
}

func TestMCPLegacyFallbackErrorPreservesBothFailuresLikeRust(t *testing.T) {
	discovery := &MCPRemoteError{Method: "server/discover", Code: -32000, Message: "discovery rejected"}
	fallback := &MCPRemoteError{Method: "initialize", Code: -32603, Message: "initialize failed"}
	err := &mcpLegacyFallbackError{Discovery: discovery, Fallback: fallback}
	if !errors.Is(err, discovery) || !errors.Is(err, fallback) {
		t.Fatalf("fallback error does not preserve both causes: %v", err)
	}
}
