package rollout

import (
	"encoding/json"
	"os"
	"reflect"
	"strings"
	"testing"
)

// Rust #66311 stores `inputImages[].path` as a LegacyAppPathString, so an item
// keeps the path spelling of the computer that produced it instead of being
// replayed as an AbsolutePathBuf. The absolute shape required a host-absolute,
// host-cleaned path, so a rollout written on Windows lost its whole
// image-generation item when it was migrated on a POSIX host (and the reverse).
func TestCanonicalizeRolloutPreservesInputImageSourcePathsLikeRust(t *testing.T) {
	paths := []string{
		`C:\art\reference.png`,
		`/art/reference.png`,
		`C:/art/./nested/../reference.png`,
	}
	digests := []string{"ab", "cd", "ef"}
	entries := make([]string, 0, len(paths))
	want := make([]map[string]any, 0, len(paths))
	for index, path := range paths {
		sha := strings.Repeat(digests[index], 32)
		encodedPath, err := json.Marshal(path)
		if err != nil {
			t.Fatalf("marshal path: %v", err)
		}
		encodedSHA, err := json.Marshal(sha)
		if err != nil {
			t.Fatalf("marshal sha256: %v", err)
		}
		entries = append(entries, `{"path":`+string(encodedPath)+`,"sha256":`+string(encodedSHA)+`}`)
		want = append(want, map[string]any{"path": path, "sha256": sha})
	}
	source := `{"timestamp":"2025-01-02T03:04:05.000Z","type":"session_meta","payload":{"id":"` + canonicalMigrationThreadID + `","timestamp":"2025-01-02T03:04:05.000Z","cwd":"C:/work","originator":"codex_cli_rs","cli_version":"0.9.0","source":"cli"}}
{"timestamp":"2025-01-02T03:04:06.000Z","type":"event_msg","payload":{"type":"image_generation_end","call_id":"i20","status":"completed","result":"r","input_images":[` + strings.Join(entries, ",") + `]}}
`
	home, path := writeCanonicalMigrationRawRollout(t, source)
	if _, err := CanonicalizeRolloutWithStats(home, path); err != nil {
		t.Fatalf("CanonicalizeRolloutWithStats: %v", err)
	}
	migrated, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	var item map[string]any
	for _, line := range strings.Split(string(migrated), "\n") {
		if !strings.Contains(line, `"kind":"image_gen.generation"`) {
			continue
		}
		var entry struct {
			Payload struct {
				Item map[string]any `json:"item"`
			} `json:"payload"`
		}
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			t.Fatalf("decode migrated item: %v", err)
		}
		item = entry.Payload.Item
	}
	if item == nil {
		t.Fatalf("image-generation item was dropped by the migration:\n%s", migrated)
	}
	if _, present := item["savedPath"]; present {
		t.Fatalf("savedPath = %v, want it absent", item["savedPath"])
	}
	encodedImages, err := json.Marshal(item["inputImages"])
	if err != nil {
		t.Fatalf("marshal inputImages: %v", err)
	}
	var got []map[string]any
	if err := json.Unmarshal(encodedImages, &got); err != nil {
		t.Fatalf("decode inputImages: %v", err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("inputImages = %v, want %v", got, want)
	}
}
