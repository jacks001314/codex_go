package rollout

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestBoundedRolloutLinesCountDecodedBytesLikeRust(t *testing.T) {
	dir := t.TempDir()
	contents := "first\r\nsecond\r\nlast"
	plain := filepath.Join(dir, "rollout-2025-01-01T00-00-00-bounded.jsonl")
	if err := os.WriteFile(plain, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	compressed := plain + ".zst"
	writeCompressedTestRollout(t, plain, compressed)

	for _, path := range []string{plain, compressed} {
		lines, err := readBoundedRolloutLinesForTest(path, int64(len(contents)))
		if err != nil {
			t.Fatalf("exact limit %s: %v", path, err)
		}
		if got := strings.Join(lines, "|"); got != "first|second|last" {
			t.Fatalf("lines for %s = %q", path, got)
		}
		if _, err := readBoundedRolloutLinesForTest(path, int64(len(contents)-1)); !errors.Is(err, ErrRolloutTooLarge) {
			t.Fatalf("one byte short for %s error = %v, want ErrRolloutTooLarge", path, err)
		}
		assertPartialTrailingRecordIsDiscarded(t, path)
	}
}

func assertPartialTrailingRecordIsDiscarded(t *testing.T, path string) {
	t.Helper()
	reader, err := OpenBoundedRolloutLineReader(path, int64(len("first\r\nsecond\r\nlas")))
	if err != nil {
		t.Fatalf("OpenBoundedRolloutLineReader(%s) error = %v", path, err)
	}
	defer reader.Close()
	for _, want := range []string{"first\r\n", "second\r\n"} {
		raw, err := reader.ReadLine()
		if err != nil || string(raw) != want {
			t.Fatalf("ReadLine(%s) = %q/%v, want %q", path, raw, err, want)
		}
	}
	if raw, err := reader.ReadLine(); !errors.Is(err, ErrRolloutTooLarge) || len(raw) != 0 {
		t.Fatalf("truncated tail for %s = %q/%v, want ErrRolloutTooLarge", path, raw, err)
	}
}

func readBoundedRolloutLinesForTest(path string, maxBytes int64) ([]string, error) {
	reader, err := OpenBoundedRolloutLineReader(path, maxBytes)
	if err != nil {
		return nil, err
	}
	defer reader.Close()
	var lines []string
	for {
		raw, readErr := reader.ReadLine()
		if errors.Is(readErr, io.EOF) {
			return lines, nil
		}
		if readErr != nil {
			return nil, readErr
		}
		lines = append(lines, strings.TrimRight(string(raw), "\r\n"))
	}
}
