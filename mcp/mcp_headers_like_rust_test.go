package mcp

import (
	"strings"
	"testing"
)

func TestMCPHeaderValidationLikeRust(t *testing.T) {
	cases := []struct {
		name    string
		schema  map[string]any
		wantErr string
	}{
		{
			name:   "valid primitive chain",
			schema: map[string]any{"type": "object", "properties": map[string]any{"query": map[string]any{"type": "string", "x-mcp-header": "X-Query"}}},
		},
		{
			name:    "root annotation rejected",
			schema:  map[string]any{"type": "object", "x-mcp-header": "X-Root", "properties": map[string]any{"query": map[string]any{"type": "string"}}},
			wantErr: "schema root",
		},
		{
			name:    "off chain oneOf rejected",
			schema:  map[string]any{"type": "object", "properties": map[string]any{"query": map[string]any{"type": "string", "oneOf": []any{map[string]any{"x-mcp-header": "X-Bad"}}}}},
			wantErr: "properties",
		},
		{
			name:    "off chain items rejected",
			schema:  map[string]any{"type": "array", "items": map[string]any{"type": "object", "properties": map[string]any{"q": map[string]any{"type": "string", "x-mcp-header": "X-Item"}}}},
			wantErr: "properties",
		},
		{
			name:   "default value annotation ignored",
			schema: map[string]any{"type": "object", "properties": map[string]any{"q": map[string]any{"type": "string", "default": map[string]any{"x-mcp-header": "X-Default"}}}},
		},
		{
			name:    "non string header rejected",
			schema:  map[string]any{"type": "object", "properties": map[string]any{"q": map[string]any{"type": "string", "x-mcp-header": 42}}},
			wantErr: "must be a string",
		},
		{
			name:    "empty header rejected",
			schema:  map[string]any{"type": "object", "properties": map[string]any{"q": map[string]any{"type": "string", "x-mcp-header": ""}}},
			wantErr: "must not be empty",
		},
		{
			name:    "invalid token rejected",
			schema:  map[string]any{"type": "object", "properties": map[string]any{"q": map[string]any{"type": "string", "x-mcp-header": "X Query"}}},
			wantErr: "valid HTTP token",
		},
		{
			name: "case insensitive duplicate rejected",
			schema: map[string]any{"type": "object", "properties": map[string]any{
				"a": map[string]any{"type": "string", "x-mcp-header": "X-Dupe"},
				"b": map[string]any{"type": "integer", "x-mcp-header": "x-dupe"},
			}},
			wantErr: "duplicate",
		},
		{
			name:    "non primitive type rejected",
			schema:  map[string]any{"type": "object", "properties": map[string]any{"q": map[string]any{"type": "object", "x-mcp-header": "X-Obj"}}},
			wantErr: "primitive type",
		},
		{
			name:   "non object property ignored",
			schema: map[string]any{"type": "object", "properties": map[string]any{"q": "not-a-schema"}},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := mcpValidateParamHeaderAnnotations(tc.schema)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error = %v, want substring %q", err, tc.wantErr)
			}
		})
	}
}
