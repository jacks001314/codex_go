package appserver

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
)

// rust #66359 (app-server/tests/suite/v2/fs/unique_directory.rs). The Go
// surface answers through the runtime router so the JSON-RPC code is part of the
// contract.

func uniqueDirectoryRouter(t *testing.T) *RuntimeRouter {
	t.Helper()
	return NewRuntimeRouter(RuntimeServices{FS: NewFSService()})
}

func createUniqueDirectoryResponse(t *testing.T, router *RuntimeRouter, params any) *CreateUniqueDirectoryResponse {
	t.Helper()
	response := router.Handle(requestWithParams(t, IntID(1), MethodFSCreateUniqueDirectory, params))
	if response.Error != nil {
		t.Fatalf("fs/createUniqueDirectory error = %+v", response.Error)
	}
	result, ok := response.Result.(*CreateUniqueDirectoryResponse)
	if !ok {
		t.Fatalf("fs/createUniqueDirectory result = %T", response.Result)
	}
	return result
}

func createUniqueDirectoryErrorCode(t *testing.T, router *RuntimeRouter, params any) int {
	t.Helper()
	response := router.Handle(requestWithParams(t, IntID(1), MethodFSCreateUniqueDirectory, params))
	if response.Error == nil {
		t.Fatalf("fs/createUniqueDirectory response = %+v, want an error", response)
	}
	requireUniqueDirectoryClaimNotAttempted(t, response)
	return response.Error.Code
}

// requireUniqueDirectoryClaimNotAttempted mirrors the Rust #69012 assertion:
// preparation failures carry `data.directoryClaimAttempted = false` so clients
// know a retry cannot create a second claimed directory.
func requireUniqueDirectoryClaimNotAttempted(t *testing.T, response *Response) {
	t.Helper()
	if response.Error == nil {
		t.Fatalf("fs/createUniqueDirectory response = %+v, want an error", response)
	}
	attempted, ok := response.Error.Data["directoryClaimAttempted"]
	if !ok || attempted != false {
		t.Fatalf("fs/createUniqueDirectory error data = %#v, want directoryClaimAttempted=false", response.Error.Data)
	}
}

// TestCreateUniqueDirectoryClaimsAndNumbersCollisionsLikeRust covers the Rust
// concurrent-claims case: the second request for the same preferred path gets
// the `-2` suffix and both claims carry their requested children.
func TestCreateUniqueDirectoryClaimsAndNumbersCollisionsLikeRust(t *testing.T) {
	root := filepath.Join(t.TempDir(), "runs")
	router := uniqueDirectoryRouter(t)
	params := func() CreateUniqueDirectoryParams {
		return CreateUniqueDirectoryParams{
			Path:                   filepath.Join(root, "group", "batch", "café notes"),
			ResolveSymlinksThrough: stringPtr(root),
			Subdirectories:         []string{"data", "logs"},
		}
	}

	first := createUniqueDirectoryResponse(t, router, params())
	second := createUniqueDirectoryResponse(t, router, params())
	parent := filepath.Join(root, "group", "batch")
	if first.Path != filepath.Join(parent, "café notes") || second.Path != filepath.Join(parent, "café notes-2") {
		t.Fatalf("claimed paths = %q / %q", first.Path, second.Path)
	}
	for _, claimed := range []*CreateUniqueDirectoryResponse{first, second} {
		if !claimed.SubdirectoriesCreated {
			t.Fatalf("claim %q did not create its children", claimed.Path)
		}
		for _, child := range []string{"data", "logs"} {
			if info, err := os.Lstat(filepath.Join(claimed.Path, child)); err != nil || !info.IsDir() {
				t.Fatalf("child %q missing for claim %q: %v", child, claimed.Path, err)
			}
		}
	}
}

// TestCreateUniqueDirectoryFallsBackToUUIDLikeRust keeps the Rust case where
// every numbered suffix is taken: the claim then uses a UUID suffix and leaves
// the existing entries untouched.
func TestCreateUniqueDirectoryFallsBackToUUIDLikeRust(t *testing.T) {
	parent := t.TempDir()
	if err := os.WriteFile(filepath.Join(parent, "run"), []byte("existing file"), 0o600); err != nil {
		t.Fatalf("write existing file: %v", err)
	}
	for number := 2; number <= 100; number++ {
		if err := os.Mkdir(filepath.Join(parent, "run-"+itoa(number)), 0o755); err != nil {
			t.Fatalf("create colliding dir: %v", err)
		}
	}

	reply := createUniqueDirectoryResponse(t, uniqueDirectoryRouter(t), map[string]any{"path": filepath.Join(parent, "run")})
	uuidSuffix := regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
	suffix := strings.TrimPrefix(filepath.Base(reply.Path), "run-")
	if suffix == filepath.Base(reply.Path) || !uuidSuffix.MatchString(suffix) {
		t.Fatalf("claimed name = %q, want a UUID suffix", filepath.Base(reply.Path))
	}
	if !reply.SubdirectoriesCreated {
		t.Fatal("a claim without requested children reports success")
	}
	entries, err := os.ReadDir(reply.Path)
	if err != nil {
		t.Fatalf("read claimed directory: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("claimed directory = %#v, want empty", entries)
	}
	if data, err := os.ReadFile(filepath.Join(parent, "run")); err != nil || string(data) != "existing file" {
		t.Fatalf("existing file changed: %q, %v", data, err)
	}
}

// TestCreateUniqueDirectoryValidatesBeforeCreatingLikeRust asserts every
// rejected input answers -32600 (invalid request) and creates nothing.
func TestCreateUniqueDirectoryValidatesBeforeCreatingLikeRust(t *testing.T) {
	root := filepath.Join(t.TempDir(), "valid")
	router := uniqueDirectoryRouter(t)
	valid := func() CreateUniqueDirectoryParams {
		return CreateUniqueDirectoryParams{
			Path:                   filepath.Join(root, "group", "batch", "notes"),
			ResolveSymlinksThrough: stringPtr(root),
			Subdirectories:         []string{"data", "logs"},
		}
	}
	withField := func(field string, value any) map[string]any {
		params := valid()
		request := map[string]any{
			"path":                   params.Path,
			"resolveSymlinksThrough": *params.ResolveSymlinksThrough,
			"subdirectories":         params.Subdirectories,
		}
		request[field] = value
		return request
	}
	manyChildren := make([]string, 0, 17)
	for number := 0; number < 17; number++ {
		manyChildren = append(manyChildren, itoa(number))
	}
	cases := []struct {
		name   string
		params any
	}{
		{"relative path", withField("path", "relative")},
		{"parent traversal", withField("path", root+"/foo/../bar")},
		{"dot component", withField("path", root+"/foo/.")},
		{"path without a name", withField("path", root)},
		{"sibling of the prefix", withField("path", filepath.Join(filepath.Dir(root), "valid-neighbor", "child"))},
		{"backslash traversal", withField("path", filepath.Join(root, `..\escape`))},
		{"colon in name", withField("path", filepath.Join(root, "c:escape"))},
		{"embedded nul", withField("path", filepath.Join(root, "a\u0000b"))},
		{"over-long name", withField("path", filepath.Join(root, strings.Repeat("x", 219)))},
		{"relative prefix", withField("resolveSymlinksThrough", "relative")},
		{"prefix with traversal", withField("resolveSymlinksThrough", root+"/foo/..")},
		{"child parent traversal", withField("subdirectories", []string{"valid", ".."})},
		{"child with separator", withField("subdirectories", []string{"child/escape"})},
		{"child with backslash", withField("subdirectories", []string{`..\escape`})},
		{"child with colon", withField("subdirectories", []string{"c:escape"})},
		{"duplicate children", withField("subdirectories", []string{"a", "a"})},
		{"too many children", withField("subdirectories", manyChildren)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if code := createUniqueDirectoryErrorCode(t, router, tc.params); code != JSONRPCInvalidRequestErrorCode {
				t.Fatalf("error code = %d, want %d", code, JSONRPCInvalidRequestErrorCode)
			}
		})
	}
	if runtime.GOOS == "windows" {
		// Rust's validates_all_inputs_before_creating_ancestors adds the verbatim
		// spelling under cfg(windows); it must be rejected before any mkdir, and
		// device namespaces are not representable prefixes at all. Both cases
		// need a real component after the prefix so only the prefix rule can
		// reject them.
		windowsCases := []struct {
			name   string
			params any
		}{
			{"verbatim parent traversal", map[string]any{"path": `\\?\` + root + "/foo/../bar"}},
			{"device namespace", map[string]any{"path": `\\.\` + filepath.Base(root) + `\child`}},
		}
		for _, tc := range windowsCases {
			t.Run(tc.name, func(t *testing.T) {
				if code := createUniqueDirectoryErrorCode(t, router, tc.params); code != JSONRPCInvalidRequestErrorCode {
					t.Fatalf("error code = %d, want %d", code, JSONRPCInvalidRequestErrorCode)
				}
			})
		}
	}
	if _, err := os.Lstat(root); !os.IsNotExist(err) {
		t.Fatalf("rejected requests created %q: %v", root, err)
	}
	if _, err := os.Lstat(filepath.Join(filepath.Dir(root), "valid-neighbor")); !os.IsNotExist(err) {
		t.Fatalf("rejected request created the neighbour: %v", err)
	}
}

// TestCreateUniqueDirectoryTreatsTildeLiterallyLikeRust keeps `~` a plain name
// for both the claim and its children.
func TestCreateUniqueDirectoryTreatsTildeLiterallyLikeRust(t *testing.T) {
	parent := t.TempDir()
	reply := createUniqueDirectoryResponse(t, uniqueDirectoryRouter(t), CreateUniqueDirectoryParams{
		Path:                   filepath.Join(parent, "~"),
		ResolveSymlinksThrough: stringPtr(parent),
		Subdirectories:         []string{"~"},
	})
	if reply.Path != filepath.Join(parent, "~") || !reply.SubdirectoriesCreated {
		t.Fatalf("tilde claim = %+v", reply)
	}
	if info, err := os.Lstat(filepath.Join(parent, "~", "~")); err != nil || !info.IsDir() {
		t.Fatalf("tilde child missing: %v", err)
	}
}

// TestCreateUniqueDirectoryKeepsClaimOnChildCollisionLikeRust is the Rust
// unique_directory_tests case: a taken child name fails only that child.
func TestCreateUniqueDirectoryKeepsClaimOnChildCollisionLikeRust(t *testing.T) {
	parent := t.TempDir()
	busy := filepath.Join(parent, "busy")
	if err := os.WriteFile(busy, []byte("original"), 0o600); err != nil {
		t.Fatalf("write busy child fixture: %v", err)
	}

	// Rust calls create_children on an already claimed directory, so the claim
	// here is the existing temp directory.
	complete := createUniqueDirectoryChildren(parent, []string{"first", "busy", "last"})
	if complete {
		t.Fatal("a colliding child must report partial creation")
	}
	for _, child := range []string{"first", "last"} {
		if info, err := os.Lstat(filepath.Join(parent, child)); err != nil || !info.IsDir() {
			t.Fatalf("child %q missing after partial failure: %v", child, err)
		}
	}
	if data, err := os.ReadFile(busy); err != nil || string(data) != "original" {
		t.Fatalf("colliding child changed: %q, %v", data, err)
	}
}

func itoa(value int) string {
	if value == 0 {
		return "0"
	}
	digits := make([]byte, 0, 4)
	for value > 0 {
		digits = append([]byte{byte('0' + value%10)}, digits...)
		value /= 10
	}
	return string(digits)
}

// TestCreateUniqueDirectoryResolvesOnlyPermittedRedirectsLikeRust covers the
// Rust symlink-boundary case: only the explicitly named prefix may be
// redirected, and everything below it is claimed without following links.
func TestCreateUniqueDirectoryResolvesOnlyPermittedRedirectsLikeRust(t *testing.T) {
	home := t.TempDir()
	target := t.TempDir()
	outside := t.TempDir()
	root := filepath.Join(home, "alias")
	createDirectoryRedirectOrSkip(t, root, target)
	router := uniqueDirectoryRouter(t)
	params := func(prefix *string) CreateUniqueDirectoryParams {
		return CreateUniqueDirectoryParams{
			Path:                   filepath.Join(root, "group", "batch", "café notes"),
			ResolveSymlinksThrough: prefix,
			Subdirectories:         []string{"data", "logs"},
		}
	}

	// The Rust test only requires an error here, not a specific code: a redirect
	// planted in an ancestor is a filesystem failure, not invalid input.
	if response := router.Handle(requestWithParams(t, IntID(1), MethodFSCreateUniqueDirectory, params(nil))); response.Error == nil {
		t.Fatalf("a redirect without a permitted prefix was traversed: %+v", response.Result)
	} else {
		requireUniqueDirectoryClaimNotAttempted(t, response)
	}
	assertEmptyDirectory(t, target)

	group := filepath.Join(root, "group")
	createDirectoryRedirectOrSkip(t, group, outside)
	response := router.Handle(requestWithParams(t, IntID(1), MethodFSCreateUniqueDirectory, params(stringPtr(root))))
	if response.Error == nil {
		t.Fatalf("a redirect below the permitted prefix was traversed: %+v", response.Result)
	}
	requireUniqueDirectoryClaimNotAttempted(t, response)
	removeDirectoryRedirect(t, group)
	assertEmptyDirectory(t, outside)

	batch := filepath.Join(group, "batch")
	if err := os.MkdirAll(batch, 0o755); err != nil {
		t.Fatalf("create real ancestor: %v", err)
	}
	createDirectoryRedirectOrSkip(t, filepath.Join(batch, "café notes"), outside)
	reply := createUniqueDirectoryResponse(t, router, params(stringPtr(root)))
	resolvedTarget, err := filepath.EvalSymlinks(target)
	if err != nil {
		t.Fatalf("resolve target: %v", err)
	}
	want := filepath.Join(resolvedTarget, "group", "batch", "café notes-2")
	if reply.Path != want {
		t.Fatalf("claimed path = %q, want %q", reply.Path, want)
	}
	if !reply.SubdirectoriesCreated {
		t.Fatal("the shifted claim did not create its children")
	}
	assertEmptyDirectory(t, outside)
}

func createDirectoryRedirectOrSkip(t *testing.T, link string, target string) {
	t.Helper()
	if err := os.Symlink(target, link); err == nil {
		return
	}
	if runtime.GOOS == "windows" {
		output, err := exec.Command("cmd.exe", "/d", "/c", "mklink", "/J", link, target).CombinedOutput()
		if err == nil {
			return
		}
		t.Skipf("directory redirects unavailable: %v (%s)", err, output)
	}
	t.Skip("directory redirects unavailable")
}

func removeDirectoryRedirect(t *testing.T, link string) {
	t.Helper()
	if err := os.Remove(link); err != nil {
		t.Fatalf("remove redirect %q: %v", link, err)
	}
}

func assertEmptyDirectory(t *testing.T, path string) {
	t.Helper()
	entries, err := os.ReadDir(path)
	if err != nil {
		t.Fatalf("read %q: %v", path, err)
	}
	if len(entries) != 0 {
		t.Fatalf("%q = %#v, want empty", path, entries)
	}
}

// TestCreateUniqueDirectoryRejectsNonUTF8PathsLikeRust keeps the Rust
// rejects_non_utf8_redirect_before_claiming_a_directory guarantee: the resolved
// claim has to be representable in the response, so a path that is not valid
// UTF-8 is refused before anything is created. Invalid bytes cannot travel
// through JSON, so this drives the service directly.
func TestCreateUniqueDirectoryRejectsNonUTF8PathsLikeRust(t *testing.T) {
	parent := t.TempDir()
	path := filepath.Join(parent, "bad\xffbytes", "child")
	if _, err := createUniqueDirectory(&CreateUniqueDirectoryParams{Path: path}); !errors.Is(err, ErrJSONRPCInvalidRequest) {
		t.Fatalf("non-UTF-8 path error = %v, want an invalid request", err)
	}
	entries, err := os.ReadDir(parent)
	if err != nil || len(entries) != 0 {
		t.Fatalf("%q = %#v, %v; want nothing created", parent, entries, err)
	}
}

// TestCreateUniqueDirectoryAcceptsVerbatimDrivePathsLikeRust keeps Rust's
// Prefix::VerbatimDisk allowed: a verbatim claim must succeed instead of being
// reported as an unsupported prefix.
func TestCreateUniqueDirectoryAcceptsVerbatimDrivePathsLikeRust(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("verbatim drive paths are Windows-only")
	}
	root := t.TempDir()
	prefix := verbatimPathPrefix(root)
	reply := createUniqueDirectoryResponse(t, uniqueDirectoryRouter(t), CreateUniqueDirectoryParams{
		Path:                   prefix + "verbatim",
		ResolveSymlinksThrough: stringPtr(prefix),
	})
	if filepath.Base(reply.Path) != "verbatim" || !reply.SubdirectoriesCreated {
		t.Fatalf("verbatim claim = %+v", reply)
	}
	if info, err := os.Lstat(filepath.Join(root, "verbatim")); err != nil || !info.IsDir() {
		t.Fatalf("claim under %q missing: %v", root, err)
	}
}

// verbatimPathPrefix returns path in the \\?\ verbatim spelling Rust accepts
// as Prefix::VerbatimDisk.
func verbatimPathPrefix(path string) string {
	return `\\?\` + strings.TrimSuffix(path, `\`) + `\`
}

// TestCreateUniqueDirectoryTreatsDanglingCandidateJunctionAsCollisionLikeRust
// covers Rust #69012 on Windows: a junction at the candidate name is a
// collision even when its target is gone, while a junction in the parent path
// still blocks creation beneath it.
func TestCreateUniqueDirectoryTreatsDanglingCandidateJunctionAsCollisionLikeRust(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows junctions only")
	}
	parent := t.TempDir()
	missingTarget := filepath.Join(parent, "gone")
	candidate := filepath.Join(parent, "claim")
	output, err := exec.Command("cmd.exe", "/d", "/c", "mklink", "/J", candidate, missingTarget).CombinedOutput()
	if err != nil {
		t.Skipf("mklink /J unavailable: %v (%s)", err, strings.TrimSpace(string(output)))
	}
	router := uniqueDirectoryRouter(t)
	reply := createUniqueDirectoryResponse(t, router, CreateUniqueDirectoryParams{Path: candidate})
	if want := filepath.Join(parent, "claim-2"); reply.Path != want {
		t.Fatalf("claimed path = %q, want %q", reply.Path, want)
	}
	if _, err := os.Stat(filepath.Join(reply.Path, "gone")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("junction target unexpectedly created: %v", err)
	}

	junctionParent := filepath.Join(parent, "blocked")
	output, err = exec.Command("cmd.exe", "/d", "/c", "mklink", "/J", junctionParent, missingTarget).CombinedOutput()
	if err != nil {
		t.Skipf("mklink /J unavailable: %v (%s)", err, strings.TrimSpace(string(output)))
	}
	response := router.Handle(requestWithParams(t, IntID(1), MethodFSCreateUniqueDirectory, CreateUniqueDirectoryParams{
		Path: filepath.Join(junctionParent, "child"),
	}))
	if response.Error == nil {
		t.Fatalf("directory beneath a junction was created: %+v", response.Result)
	}
	requireUniqueDirectoryClaimNotAttempted(t, response)
}
