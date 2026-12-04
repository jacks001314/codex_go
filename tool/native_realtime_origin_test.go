package tool

import (
	"reflect"
	"testing"
)

// Rust #65370 keeps the attribution in memory only. An invocation never travels
// as JSON (it carries non-serializable callbacks), and the origin field is
// excluded as well so a future move into a wire struct cannot leak the media
// call id into model or connector requests.
func TestInvocationNativeRealtimeOriginStaysOutOfSerialization(t *testing.T) {
	field, ok := reflect.TypeOf(Invocation{}).FieldByName("NativeRealtimeOrigin")
	if !ok {
		t.Fatal("Invocation.NativeRealtimeOrigin is missing")
	}
	if tag := field.Tag.Get("json"); tag != "-" {
		t.Fatalf("NativeRealtimeOrigin json tag = %q, want %q", tag, "-")
	}
}
