package appserver

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"codex_go/config"
	"codex_go/features"
	"codex_go/sandbox"
	"codex_go/session"
	"codex_go/tool"
	"codex_go/turn"
)

func TestTruthfulEnvironmentFeatureRegistryAndLegacyFieldsLikeRust(t *testing.T) {
	found := false
	for _, spec := range featuresRegistryForTest() {
		if spec.Key == "truthful_environment_status" {
			found = true
			if string(spec.Stage) != "under development" || spec.DefaultEnabled {
				t.Fatalf("truthful_environment_status spec = %+v, want under development and default off", spec)
			}
		}
	}
	if !found {
		t.Fatal("truthful_environment_status missing from feature registry")
	}
	home := t.TempDir()
	if err := os.WriteFile(config.ConfigPath(home), []byte("[features]\ntruthful_environment_status = true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(home)
	if err != nil {
		t.Fatalf("config.Load() error = %v", err)
	}
	if !cfg.FeatureSettings()["truthful_environment_status"] {
		t.Fatal("truthful_environment_status was not accepted by feature settings")
	}
}

func featuresRegistryForTest() []features.Spec { return features.Registry }

func TestTruthfulEnvironmentWorldStateModesLikeRust(t *testing.T) {
	manager := NewEnvironmentManager(EnvironmentShellInfo{Name: "sh", Path: "/bin/sh"}, "/host")
	if _, err := manager.Add(&EnvironmentAddParams{EnvironmentID: "ready", ExecServerURL: "ws://127.0.0.1:1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := manager.Add(&EnvironmentAddParams{EnvironmentID: "starting", ExecServerURL: "ws://127.0.0.1:2"}); err != nil {
		t.Fatal(err)
	}
	router := NewRuntimeRouter(RuntimeServices{Environment: manager})
	defer router.Close()
	params := &turn.TurnStartParams{Environments: []map[string]any{
		{"environmentId": "ready", "cwd": "/ready"},
		{"environmentId": "starting", "cwd": "/starting", "config": environmentConfigStateToAny(EnvironmentConfigState{Kind: EnvironmentConfigPending})},
	}}
	inline := router.environmentWorldStateSectionForTurnWithMode(context.Background(), params, nil, "", "", false, false, true, sandbox.FileSystemContextFull, nil, environmentStatusModeInline)
	onUse := router.environmentWorldStateSectionForTurnWithMode(context.Background(), params, nil, "", "", false, false, true, sandbox.FileSystemContextFull, nil, environmentStatusModeOnUse)
	if inline.Environments["starting"].Status != environmentStatusStarting {
		t.Fatalf("inline status = %+v, want starting", inline.Environments["starting"])
	}
	starting := onUse.Environments["starting"]
	if starting.Status != environmentStatusAvailable || starting.Error != "" || starting.Shell != "" || starting.CWD != "/starting" {
		t.Fatalf("on-use unresolved projection = %+v, want cwd only with available/no error/no shell", starting)
	}
	if onUse.Environments["ready"].Shell != "" || onUse.Environments["ready"].Status != environmentStatusAvailable {
		t.Fatalf("on-use ready projection = %+v, want no live shell/status", onUse.Environments["ready"])
	}
	rendered := onUse.renderFullWithMode(environmentWorldStateRemovals{}, "", environmentStatusModeOnUse)
	if strings.Contains(rendered, "<status>") || strings.Contains(rendered, "<error>") || strings.Contains(rendered, "<shell>") {
		t.Fatalf("on-use full render leaked live readiness: %q", rendered)
	}
	// Status/error flapping is ignored in OnUse; a newly discovered shell still diffs.
	previous := environmentWorldStateSection{Environments: map[string]environmentWorldStateEnvironment{
		"ready": {CWD: "/ready", Status: environmentStatusAvailable, Shell: ""},
	}}
	current := environmentWorldStateSection{Environments: map[string]environmentWorldStateEnvironment{
		"ready": {CWD: "/ready", Status: environmentStatusOffline, Error: "boom", Shell: "zsh"},
	}}
	if _, fragment := current.renderDiffWithMode(previous, true, nil, environmentStatusModeOnUse); fragment == "" || !strings.Contains(fragment, "<shell>zsh</shell>") {
		t.Fatalf("on-use shell discovery fragment = %q, want new shell", fragment)
	}
	previous.Environments["ready"] = current.Environments["ready"]
	ready := current.Environments["ready"]
	ready.Status = environmentStatusAvailable
	ready.Error = ""
	current.Environments["ready"] = ready
	if _, fragment := current.renderDiffWithMode(previous, true, nil, environmentStatusModeOnUse); fragment != "" {
		t.Fatalf("on-use status flap produced fragment %q, want empty", fragment)
	}
	if _, fragment := current.renderDiffWithMode(previous, true, nil, environmentStatusModeInline); fragment == "" {
		t.Fatal("inline status flap must still produce a fragment")
	}
	// legacy_single in OnUse follows the primary designation, not status.
	if !isLegacySingleEnvironmentWithMode(map[string]environmentWorldStateEnvironment{"local": {Status: environmentStatusStarting, IsPrimary: true}}, environmentStatusModeOnUse) {
		t.Fatal("on-use legacy_single must follow primary designation")
	}
	if isLegacySingleEnvironmentWithMode(map[string]environmentWorldStateEnvironment{"local": {Status: environmentStatusStarting, IsPrimary: true}}, environmentStatusModeInline) {
		t.Fatal("inline legacy_single must require available status")
	}
}

func TestTruthfulEnvironmentToolErrorsAndWaitDescriptionLikeRust(t *testing.T) {
	longReason := strings.Repeat("界", 100) // 300 UTF-8 bytes
	failed := &tool.UnifiedExecEnvironmentCheck{
		SelectedEnvironmentIDs: []string{"starting", "broken"},
		ReadyEnvironmentIDs:    []string{},
		TruthfulStatus:         true,
		EnvironmentFailures:    map[string]string{"broken": longReason},
	}
	starting := &tool.UnifiedExecEnvironmentCheck{SelectedEnvironmentIDs: []string{"starting"}, ReadyEnvironmentIDs: []string{}, TruthfulStatus: true}
	if got := resolveToolEnvironmentIDForTest(starting, "starting"); got != "Environment `starting` is starting." {
		t.Fatalf("starting error = %q", got)
	}
	failedErr := resolveToolEnvironmentIDForTest(failed, "broken")
	wantPrefix := "Environment `broken` failed to start: "
	if !strings.HasPrefix(failedErr, wantPrefix) {
		t.Fatalf("failed error = %q", failedErr)
	}
	reason := strings.TrimPrefix(failedErr, wantPrefix)
	if len(reason) > 256 || len(reason) == 0 || len([]byte(reason))%3 == 0 && len(reason) != 255 {
		t.Fatalf("bounded reason bytes = %d (%q)", len(reason), reason)
	}
	inline := &tool.UnifiedExecEnvironmentCheck{SelectedEnvironmentIDs: []string{"broken"}, ReadyEnvironmentIDs: []string{}}
	if got := resolveToolEnvironmentIDForTest(inline, "broken"); got != "Selected environment `broken` is unavailable." {
		t.Fatalf("inline error = %q", got)
	}
	if got := tool.TruthfulWaitForEnvironmentToolDescription; !strings.HasPrefix(got, "Wait for a selected execution environment to finish starting.") || !strings.Contains(got, "If startup fails, continue without that environment.") {
		t.Fatalf("truthful wait description = %q", got)
	}
	if got := tool.TruthfulWaitForEnvironmentIDDescription; got != "The exact environment ID from the lookup or tool result that reported startup." {
		t.Fatalf("truthful wait id description = %q", got)
	}
	handler := tool.NewWaitForEnvironmentHandlerWithMode(nil, []string{"starting"}, nil, true)
	spec := handler.Spec()
	if spec.Description != tool.TruthfulWaitForEnvironmentToolDescription {
		t.Fatalf("on-use wait spec description = %q", spec.Description)
	}
	inlineHandler := tool.NewWaitForEnvironmentHandler(nil, []string{"starting"}, nil)
	if inlineHandler.Spec().Description != tool.DefaultWaitForEnvironmentToolDescription {
		t.Fatalf("inline wait spec description = %q", inlineHandler.Spec().Description)
	}
}

func resolveToolEnvironmentIDForTest(check *tool.UnifiedExecEnvironmentCheck, id string) string {
	_, _, err := tool.ResolveToolEnvironmentFileSystem(check, nil, id, "/")
	if err == nil {
		return ""
	}
	return err.Error()
}

func TestTruthfulEnvironmentsInstructionsLikeRust(t *testing.T) {
	onUseWait := environmentsInstructionsText(environmentStatusModeOnUse, true)
	for _, want := range []string{
		"<environments_instructions>\n## Execution environments\n",
		"A listed environment may still be starting or become unavailable between turns.",
		"If a tool reports that an environment is starting and you need it, use `wait_for_environment`. A startup failure affects the whole environment. Report the cause if it blocks the task. Neither retrying commands nor waiting again restarts a failed environment.",
		"Wait only when the current task needs that environment. Continue using tools that are already available for unrelated work.",
	} {
		if !strings.Contains(onUseWait, want) {
			t.Fatalf("on-use wait guidance missing %q: %q", want, onUseWait)
		}
	}
	onUseNoWait := environmentsInstructionsText(environmentStatusModeOnUse, false)
	if !strings.Contains(onUseNoWait, "A listed environment may be offline.") || strings.Contains(onUseNoWait, "wait_for_environment") || strings.Contains(onUseNoWait, "Wait only when") {
		t.Fatalf("on-use no-wait guidance = %q", onUseNoWait)
	}
	if !strings.HasSuffix(onUseWait, "</environments_instructions>") {
		t.Fatal("missing close tag")
	}
}

func TestTruthfulEnvironmentInstructionsFeatureOffDoesNotEmit(t *testing.T) {
	store := session.NewStore(filepath.Join(t.TempDir(), "sessions"))
	now := time.Now().UTC()
	record := &session.Record{ID: "truthful-thread", SessionID: "truthful-thread", CreatedAt: now, UpdatedAt: now, RecencyAt: now, Metadata: session.Metadata{CWD: "/work"}}
	if err := store.Create(record); err != nil {
		t.Fatal(err)
	}
	router := NewRuntimeRouter(RuntimeServices{ThreadRouter: NewRouter(store), Config: config.NewConfigService(t.TempDir())})
	defer router.Close()
	if item, err := router.environmentsInstructionsWorldStateInputItem("truthful-thread", &config.Config{Values: map[string]any{}}, true, false); err != nil || item != nil {
		t.Fatalf("feature-off instructions = %#v, %v; want nil", item, err)
	}
	cfg := &config.Config{Values: map[string]any{"features": map[string]any{"truthful_environment_status": true}}}
	item, err := router.environmentsInstructionsWorldStateInputItem("truthful-thread", cfg, true, false)
	if err != nil || item == nil {
		t.Fatalf("feature-on instructions = %#v, %v", item, err)
	}
	raw, _ := json.Marshal(item)
	var decoded struct {
		Content []struct {
			Text string `json:"text"`
		} `json:"content"`
	}
	_ = json.Unmarshal(raw, &decoded)
	text := ""
	if len(decoded.Content) > 0 {
		text = decoded.Content[0].Text
	}
	if !strings.Contains(text, "<environments_instructions>") || !strings.Contains(text, "A listed environment may still be starting") {
		t.Fatalf("feature-on instruction item = %s", raw)
	}
	if again, err := router.environmentsInstructionsWorldStateInputItem("truthful-thread", cfg, true, false); err != nil || again != nil {
		t.Fatalf("persisted guidance repeated = %#v, %v", again, err)
	}
	loaded, _ := store.Load("truthful-thread")
	state, _ := session.DecodeWorldState(loaded.Metadata.WorldState)
	if string(state.EnvironmentsInstructions) != "true" {
		t.Fatalf("persisted environments_instructions = %s, want true", state.EnvironmentsInstructions)
	}
}
