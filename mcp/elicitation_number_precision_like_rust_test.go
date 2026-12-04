package mcp

import (
	"encoding/json"
	"strings"
	"testing"
)

// TestMCPElicitationDecodePreservesExactIntegerBoundsLikeRust covers Rust
// #65600: converting form bounds and defaults through float64 rounds large
// integers, so a field whose minimum and maximum are 9007199254740993 would
// reject its own bound. The decoded elicitation keeps the exact tokens.
func TestMCPElicitationDecodePreservesExactIntegerBoundsLikeRust(t *testing.T) {
	const reference = "9007199254740993"
	params := json.RawMessage(`{"message":"Pick a reference","mode":"form","requestedSchema":{"type":"object","properties":{"reference":{"type":"integer","minimum":` + reference + `,"maximum":` + reference + `,"default":` + reference + `}}}}`)

	request := parseMCPElicitationRequest("docs", "openai/elicitation/create", json.RawMessage(`1`), params)
	encoded, err := json.Marshal(request.RequestedSchema)
	if err != nil {
		t.Fatalf("Marshal() error = %v", err)
	}
	for _, key := range []string{"minimum", "maximum", "default"} {
		if !strings.Contains(string(encoded), `"`+key+`":`+reference) {
			t.Fatalf("%s lost its exact value: %s", key, encoded)
		}
	}
	if strings.Contains(string(encoded), "9007199254740992") {
		t.Fatalf("schema rounded to the neighbouring float: %s", encoded)
	}

	properties, ok := request.RequestedSchema.(map[string]any)["properties"].(map[string]any)
	if !ok {
		t.Fatalf("properties = %#v", request.RequestedSchema)
	}
	field, ok := properties["reference"].(map[string]any)
	if !ok {
		t.Fatalf("reference = %#v", properties["reference"])
	}
	minimum, ok := field["minimum"].(json.Number)
	if !ok || minimum.String() != reference {
		t.Fatalf("minimum = %#v, want the exact integer token", field["minimum"])
	}
}

// TestMCPElicitationNumberSchemaKeepsExactBoundsLikeRust keeps the typed number
// schema on exact JSON numbers (Rust's serde_json::Number fields) so building
// or re-encoding a form cannot round its bounds.
func TestMCPElicitationNumberSchemaKeepsExactBoundsLikeRust(t *testing.T) {
	minimum := json.Number("9007199254740993")
	schema := McpElicitationPrimitiveSchema{
		Type:    "integer",
		Minimum: &minimum,
		Maximum: &minimum,
		Default: minimum,
	}
	encoded, err := json.Marshal(schema)
	if err != nil {
		t.Fatalf("Marshal() error = %v", err)
	}
	if want := `{"type":"integer","default":9007199254740993,"minimum":9007199254740993,"maximum":9007199254740993}`; string(encoded) != want {
		t.Fatalf("schema = %s, want %s", encoded, want)
	}

	decoded := McpElicitationPrimitiveSchema{}
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatalf("Unmarshal() error = %v", err)
	}
	if decoded.Minimum == nil || decoded.Maximum == nil || decoded.Minimum.String() != "9007199254740993" || decoded.Maximum.String() != "9007199254740993" {
		t.Fatalf("decoded bounds = %#v/%#v", decoded.Minimum, decoded.Maximum)
	}

	// A default read from the wire keeps its own token too, so the form shows
	// the exact integer it will submit back.
	fromWire := McpElicitationPrimitiveSchema{}
	wire := `{"type":"integer","minimum":9007199254740993,"maximum":9007199254740993,"default":1000000000000000129}`
	if err := json.Unmarshal([]byte(wire), &fromWire); err != nil {
		t.Fatalf("Unmarshal() error = %v", err)
	}
	if value, ok := fromWire.Default.(json.Number); !ok || value.String() != "1000000000000000129" {
		t.Fatalf("default = %#v, want the exact integer token", fromWire.Default)
	}
	if fromWire.Minimum == nil || fromWire.Minimum.String() != "9007199254740993" {
		t.Fatalf("wire minimum = %#v", fromWire.Minimum)
	}
}
