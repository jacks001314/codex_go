package protocol

import (
	"encoding/json"
	"errors"
	"testing"
)

func TestRequestCountryRejectsMalformedValues(t *testing.T) {
	for _, malformed := range []string{"", "D", "USA", "D1", "T2", "T ", "T1X", "DÉ", "D E", "DE\nX"} {
		if _, err := ParseRequestCountry(malformed); !errors.Is(err, ErrInvalidRequestCountry) {
			t.Fatalf("ParseRequestCountry(%q) error = %v, want invalid", malformed, err)
		}
	}
}

func TestRequestCountryNormalizesAndSerializes(t *testing.T) {
	country, err := ParseRequestCountry(" de ")
	if err != nil {
		t.Fatalf("ParseRequestCountry(de) error = %v", err)
	}
	if code, ok := country.KnownCountry(); !ok || code != "DE" {
		t.Fatalf("KnownCountry() = %q, %v", code, ok)
	}
	data, err := json.Marshal(country)
	if err != nil {
		t.Fatalf("Marshal() error = %v", err)
	}
	if string(data) != `"DE"` {
		t.Fatalf("Marshal() = %s", data)
	}

	unknown, err := ParseRequestCountry("xX")
	if err != nil {
		t.Fatalf("ParseRequestCountry(xX) error = %v", err)
	}
	if unknown.IsOmitted() {
		t.Fatal("explicit unknown country must not be omitted")
	}
	data, err = json.Marshal(unknown)
	if err != nil {
		t.Fatalf("Marshal(unknown) error = %v", err)
	}
	if string(data) != "null" {
		t.Fatalf("Marshal(unknown) = %s, want null", data)
	}

	var omitted RequestCountry
	if !omitted.IsOmitted() {
		t.Fatal("zero value must be omitted")
	}
}

func TestRequestCountryAcceptsCloudflareTorMarkerLikeRust(t *testing.T) {
	for _, input := range []string{"T1", "t1", " t1 "} {
		country, err := ParseRequestCountry(input)
		if err != nil {
			t.Fatalf("ParseRequestCountry(%q) error = %v", input, err)
		}
		code, ok := country.KnownCountry()
		if !ok || code != "T1" {
			t.Fatalf("KnownCountry() = %q, %v; want T1, true", code, ok)
		}
		if country.IsOmitted() {
			t.Fatalf("ParseRequestCountry(%q) must not be omitted", input)
		}
		data, err := json.Marshal(country)
		if err != nil {
			t.Fatalf("Marshal() error = %v", err)
		}
		if string(data) != `"T1"` {
			t.Fatalf("Marshal() = %s, want \"T1\"", data)
		}
	}
	var roundTrip RequestCountry
	if err := json.Unmarshal([]byte(`"t1"`), &roundTrip); err != nil {
		t.Fatalf("Unmarshal(t1) error = %v", err)
	}
	if code, ok := roundTrip.KnownCountry(); !ok || code != "T1" {
		t.Fatalf("Unmarshal KnownCountry() = %q, %v; want T1, true", code, ok)
	}
}
