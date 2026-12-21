package appserver

import (
	"runtime"
	"strings"
	"testing"

	"codex_go/utils"
)

// TestForeignSavedImageKeepsItsLocationInSharedHistoryLikeRust mirrors Rust
// #69103 thread_history_projection_tests::foreign_saved_image_keeps_its_location_in_shared_history:
// a saved path from the other platform's convention leaves savedPath (which
// older readers require to name a local file) and moves to savedPathDisplay
// unless a savedPathUri already identifies the file.
func TestForeignSavedImageKeepsItsLocationInSharedHistoryLikeRust(t *testing.T) {
	type savedCase struct{ path, uri string }
	var cases []savedCase
	if runtime.GOOS == "windows" {
		cases = []savedCase{{"/work/a.png", "env://build/work/a.png"}}
	} else {
		cases = []savedCase{
			{`C:\work\a.png`, "env://build/C:/work/a.png"},
			{"//server/share/a.png", "env://build//server/share/a.png"},
		}
	}
	for _, tc := range cases {
		for _, variant := range []struct {
			uri     string
			display any
		}{
			{tc.uri, nil},
			{"", tc.path},
		} {
			data := map[string]any{
				"id":        "image",
				"status":    "completed",
				"result":    "",
				"savedPath": tc.path,
			}
			if variant.uri != "" {
				data["savedPathUri"] = variant.uri
			}
			item := ThreadItem{Type: "imageGeneration", ID: "image", Status: "completed", Data: data}
			payload := marshalThreadItemObject(t, &item)
			if got, present := payload["savedPath"]; present && got != nil {
				t.Fatalf("%s/%q: savedPath = %#v, want unset", tc.path, variant.uri, got)
			}
			if payload["savedPathDisplay"] != variant.display {
				t.Fatalf("%s/%q: savedPathDisplay = %#v, want %#v", tc.path, variant.uri, payload["savedPathDisplay"], variant.display)
			}
			if variant.uri == "" {
				if payload["savedPathUri"] != nil {
					t.Fatalf("%s: savedPathUri = %#v, want null", tc.path, payload["savedPathUri"])
				}
			} else if payload["savedPathUri"] != variant.uri {
				t.Fatalf("%s: savedPathUri = %#v, want %q", tc.path, payload["savedPathUri"], variant.uri)
			}
		}
	}
}

// TestNativeSavedImageKeepsSavedPathLikeRust mirrors Rust ThreadItem::new: a
// saved path that names a file on this computer keeps the legacy savedPath
// field alongside its environment-qualified URI.
func TestNativeSavedImageKeepsSavedPathLikeRust(t *testing.T) {
	nativePath := "/work/a.png"
	if runtime.GOOS == "windows" {
		nativePath = `C:\work\a.png`
	}
	fileURI, err := utils.FromHostNativePath(nativePath)
	if err != nil {
		t.Fatalf("FromHostNativePath() error = %v", err)
	}
	link, err := utils.NewEnvironmentPathURI("build", fileURI)
	if err != nil {
		t.Fatalf("NewEnvironmentPathURI() error = %v", err)
	}
	uri := link.String()
	if !strings.HasPrefix(uri, "env://build") {
		t.Fatalf("unexpected link %q", uri)
	}
	item := ThreadItem{Type: "imageGeneration", ID: "image", Status: "completed", Data: map[string]any{
		"savedPath":    nativePath,
		"savedPathUri": uri,
	}}
	payload := marshalThreadItemObject(t, &item)
	if payload["savedPath"] != nativePath {
		t.Fatalf("savedPath = %#v, want %q", payload["savedPath"], nativePath)
	}
	if payload["savedPathUri"] != uri {
		t.Fatalf("savedPathUri = %#v, want %q", payload["savedPathUri"], uri)
	}
	if _, present := payload["savedPathDisplay"]; present {
		t.Fatalf("savedPathDisplay = %#v, want unset", payload["savedPathDisplay"])
	}
}

// TestViewedImageNeverSubstitutesADifferentNativeFilenameLikeRust mirrors Rust
// #69103 thread_history_tests::viewed_image_never_substitutes_a_different_native_filename:
// a viewed image stays visible even when no safe local link exists, and its
// label never invents a native filename the reader could open locally.
func TestViewedImageNeverSubstitutesADifferentNativeFilenameLikeRust(t *testing.T) {
	for _, tc := range []struct {
		owner string
		file  string
		want  string
		uri   any
	}{
		{"build", "file:///D:/repo/chart.png", `D:\repo\chart.png`, "env://build/D:/repo/chart.png"},
		{"build", "file:///D:/NUL.png", `[remote] D:\NUL.png`, nil},
		{"build", "file:///tmp/%FE/a.png", "file:///tmp/%FE/a.png", "env://build/tmp/%FE/a.png"},
		{"build", "file:///tmp/%EF%BF%BD/a.png", "/tmp/\uFFFD/a.png", "env://build/tmp/%EF%BF%BD/a.png"},
		{"Build_1", "file:///tmp/a.png", "[remote] /tmp/a.png", nil},
	} {
		item := ThreadItem{Type: "imageView", ID: "image", Data: map[string]any{
			"path":          tc.file,
			"environmentId": tc.owner,
		}}
		payload := marshalThreadItemObject(t, &item)
		if payload["path"] != tc.want {
			t.Fatalf("%s/%s: path = %#v, want %q", tc.owner, tc.file, payload["path"], tc.want)
		}
		got := payload["pathUri"]
		if tc.uri == nil {
			if got != nil {
				t.Fatalf("%s/%s: pathUri = %#v, want null", tc.owner, tc.file, got)
			}
			continue
		}
		if got != tc.uri {
			t.Fatalf("%s/%s: pathUri = %#v, want %q", tc.owner, tc.file, got, tc.uri)
		}
	}
}
