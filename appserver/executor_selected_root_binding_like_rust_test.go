package appserver

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"codex_go/session"
	"codex_go/skillprovider"
	"codex_go/turn"
)

type selectedRootBindingFixture struct {
	name      string
	rootURI   string
	skillURI  string
	skillBody string
	resource  string
	readCalls int
	mu        sync.Mutex
}

func newSelectedRootBindingFixture(t *testing.T, name, rootURI, skillURI, skillName, description, resourceBody string) (*selectedRootBindingFixture, string) {
	t.Helper()
	body := "---\nname: " + skillName + "\ndescription: " + description + "\n---\n"
	fixture := &selectedRootBindingFixture{name: name, rootURI: rootURI, skillURI: skillURI, skillBody: body, resource: resourceBody}
	server := httptest.NewServer(http.HandlerFunc(fixture.serve))
	t.Cleanup(server.Close)
	return fixture, "ws" + strings.TrimPrefix(server.URL, "http")
}

func (f *selectedRootBindingFixture) serve(w http.ResponseWriter, r *http.Request) {
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{})
	if err != nil {
		return
	}
	defer conn.Close(websocket.StatusNormalClosure, "")
	for {
		_, data, err := conn.Read(context.Background())
		if err != nil {
			return
		}
		var request struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params map[string]any  `json:"params"`
		}
		if err := json.Unmarshal(data, &request); err != nil || len(request.ID) == 0 {
			continue
		}
		var result any
		var rpcErr string
		switch request.Method {
		case "initialize":
			result = map[string]any{
				"sessionId": f.name + "-session",
				"environmentInfo": map[string]any{
					"shell": map[string]any{"name": "bash", "path": "/bin/bash"},
					"cwd":   f.rootURI,
				},
			}
		case "initialized":
			result = map[string]any{}
		case "environment/info":
			result = map[string]any{
				"shell": map[string]any{"name": "bash", "path": "/bin/bash"},
				"cwd":   f.rootURI,
			}
		case "fs/walk":
			result = map[string]any{
				"entries":   []any{map[string]any{"path": f.skillURI, "kind": "file"}},
				"errors":    []any{},
				"truncated": false,
			}
		case "fs/getMetadata":
			result = map[string]any{"isFile": true, "isDirectory": false, "isSymlink": false}
		case "fs/readFile":
			f.mu.Lock()
			f.readCalls++
			f.mu.Unlock()
			body := f.skillBody
			if path, _ := request.Params["path"].(string); path != f.skillURI {
				body = f.resource
			}
			result = map[string]any{"dataBase64": base64.StdEncoding.EncodeToString([]byte(body))}
		default:
			rpcErr = "unsupported method " + request.Method
		}
		message := map[string]any{"jsonrpc": "2.0", "id": request.ID}
		if rpcErr != "" {
			message["error"] = map[string]any{"code": -32601, "message": rpcErr}
		} else {
			message["result"] = result
		}
		encoded, _ := json.Marshal(message)
		_ = conn.Write(context.Background(), websocket.MessageText, encoded)
	}
}

func TestSelectedCapabilityRootBindsSkillCacheAndResourceReadToCapturedExecutorLikeRust(t *testing.T) {
	const (
		environmentID = "remote"
		rootURI       = "file:///remote/skills"
		skillAURI     = "file:///remote/skills/alpha/SKILL.md"
		skillBURI     = "file:///remote/skills/beta/SKILL.md"
		threadID      = "thread-selected-root-binding"
	)
	_, urlA := newSelectedRootBindingFixture(t, "a", rootURI, skillAURI, "alpha-skill", "From executor A.", "A resource")
	fixtureB, urlB := newSelectedRootBindingFixture(t, "b", rootURI, skillBURI, "beta-skill", "From executor B.", "B resource")

	manager := NewEnvironmentManager(EnvironmentShellInfo{Name: "bash", Path: "/bin/bash"}, rootURI)
	if _, err := manager.Add(&EnvironmentAddParams{EnvironmentID: environmentID, ExecServerURL: urlA}); err != nil {
		t.Fatal(err)
	}
	if err := manager.SetInfo(environmentID, EnvironmentShellInfo{Name: "bash", Path: "/bin/bash"}, rootURI); err != nil {
		t.Fatal(err)
	}
	store := session.NewStore(t.TempDir())
	now := time.Now().UTC()
	if err := store.Create(&session.Record{ID: session.ThreadID(threadID), SessionID: threadID, CreatedAt: now, UpdatedAt: now, RecencyAt: now}); err != nil {
		t.Fatal(err)
	}
	router := NewRuntimeRouter(RuntimeServices{Environment: manager, ThreadRouter: NewRouter(store)})
	root := SelectedCapabilityRoot{ID: "skill-root", Location: CapabilityRootLocation{Type: CapabilityRootLocationEnvironment, EnvironmentID: environmentID, Path: rootURI}}
	rawRoot, err := json.Marshal(root)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.MutateRecord(session.ThreadID(threadID), func(record *session.Record) (bool, error) {
		record.Metadata.SelectedCapabilityRoots = []json.RawMessage{rawRoot}
		return true, nil
	}); err != nil {
		t.Fatal(err)
	}
	selectionA := router.captureEnvironmentExecutorInstances([]map[string]any{{"environmentId": environmentID, "cwd": rootURI}})
	paramsA := &turn.TurnStartParams{ThreadID: threadID, Environments: selectionA}
	if err := router.persistThreadEnvironmentSelections(threadID, selectionA); err != nil {
		t.Fatal(err)
	}
	snapshotA := newRuntimeStepCapabilitySnapshot(router, threadID, paramsA)
	entriesA, warnings, err := router.selectedCapabilitySkillEntriesForRuntimeSnapshotWithSandbox(context.Background(), threadID, snapshotA, snapshotA.executorSandboxContexts())
	if err != nil || len(warnings) != 0 || len(entriesA) != 1 || entriesA[0].Name != "alpha-skill" {
		t.Fatalf("captured executor catalog = entries %#v warnings %#v err %v", entriesA, warnings, err)
	}
	if entriesA[0].ExecutorInstanceID == "" {
		t.Fatal("captured skill entry has no executor instance binding")
	}

	// Re-register the same environment ID after the first step captured A.
	if _, err := manager.Add(&EnvironmentAddParams{EnvironmentID: environmentID, ExecServerURL: urlB}); err != nil {
		t.Fatal(err)
	}
	if err := manager.SetInfo(environmentID, EnvironmentShellInfo{Name: "bash", Path: "/bin/bash"}, rootURI); err != nil {
		t.Fatal(err)
	}
	selectionB := router.captureEnvironmentExecutorInstances([]map[string]any{{"environmentId": environmentID, "cwd": rootURI}})
	paramsB := &turn.TurnStartParams{ThreadID: threadID, Environments: selectionB}
	snapshotB := newRuntimeStepCapabilitySnapshot(router, threadID, paramsB)
	entriesB, warnings, err := router.selectedCapabilitySkillEntriesForRuntimeSnapshotWithSandbox(context.Background(), threadID, snapshotB, snapshotB.executorSandboxContexts())
	if err != nil || len(warnings) != 0 || len(entriesB) != 1 || entriesB[0].Name != "beta-skill" {
		t.Fatalf("replacement executor catalog = entries %#v warnings %#v err %v", entriesB, warnings, err)
	}

	// The old captured snapshot must keep reading A even after B is registered.
	oldRead, err := router.readExecutorSkillProviderResourceWithSnapshot(context.Background(), threadID, snapshotA, selectedRootReadRequest(entriesA[0]), snapshotA.executorSandboxContexts())
	if err != nil || oldRead.Contents != "A resource" {
		t.Fatalf("captured resource read = %#v, %v; want executor A resource", oldRead, err)
	}
	newRead, err := router.readExecutorSkillProviderResourceWithSnapshot(context.Background(), threadID, snapshotB, selectedRootReadRequest(entriesB[0]), snapshotB.executorSandboxContexts())
	if err != nil || newRead.Contents != "B resource" {
		t.Fatalf("replacement resource read = %#v, %v; want executor B resource", newRead, err)
	}
	fixtureB.mu.Lock()
	readsB := fixtureB.readCalls
	fixtureB.mu.Unlock()
	if readsB == 0 {
		t.Fatal("replacement executor was never read")
	}

	// An explicit binding to a missing generation must not fall back to B.
	missing := []map[string]any{{"environmentId": environmentID, "cwd": rootURI, runtimeEnvironmentExecutorInstanceKey: "missing-generation"}}
	if record, ok := router.environmentRecordForSelection(missing[0]); ok || record != nil {
		t.Fatalf("missing captured executor resolved to %#v", record)
	}
}

func selectedRootReadRequest(entry SkillsListEntry) skillprovider.ReadRequest {
	resource := strings.TrimSuffix(entry.ResourceID, "/") + "/references/guide.md"
	return skillprovider.ReadRequest{
		Authority: skillprovider.Authority{Kind: skillprovider.SourceExecutor, ID: entry.AuthorityID},
		PackageID: entry.PackageID,
		Resource:  resource,
	}
}
