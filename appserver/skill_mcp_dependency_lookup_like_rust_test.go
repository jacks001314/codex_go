package appserver

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"codex_go/config"
	"codex_go/mcp"
	"codex_go/turn"
)

// writeSkillWithToolDependencyForTest writes a skill whose metadata declares the
// given `tools` entries verbatim.
func writeSkillWithToolDependencyForTest(t *testing.T, root string, name string, tools string) string {
	t.Helper()
	skillDir := filepath.Join(root, name)
	if err := os.MkdirAll(filepath.Join(skillDir, SkillMetadataDir), 0o755); err != nil {
		t.Fatalf("MkdirAll() error = %v", err)
	}
	skillPath := filepath.Join(skillDir, SkillFilename)
	if err := os.WriteFile(skillPath, []byte("---\nname: "+name+"\ndescription: dependency test\n---\nbody\n"), 0o600); err != nil {
		t.Fatalf("WriteFile(skill) error = %v", err)
	}
	metadata := "dependencies:\n  tools:\n" + tools
	if err := os.WriteFile(filepath.Join(skillDir, SkillMetadataDir, SkillMetadataFilename), []byte(metadata), 0o600); err != nil {
		t.Fatalf("WriteFile(metadata) error = %v", err)
	}
	return skillPath
}

// TestRuntimeSkillsHaveMCPDependenciesLikeRust covers Rust #66550's
// `mcp_dependencies` predicate: only the case-insensitive `mcp` type counts, so a
// skill whose dependencies are all non-MCP never reaches the session MCP server
// lookup.
func TestRuntimeSkillsHaveMCPDependenciesLikeRust(t *testing.T) {
	for _, testCase := range []struct {
		name    string
		skill   mcp.RuntimeSkillMetadata
		wantHas bool
	}{
		{name: "no dependencies"},
		{name: "package dependency only", skill: mcp.RuntimeSkillMetadata{Dependencies: []mcp.RuntimeDependency{{Type: "npm", Value: "eslint"}}}},
		{name: "mcp lowercase", skill: mcp.RuntimeSkillMetadata{Dependencies: []mcp.RuntimeDependency{{Type: "mcp", Value: "docs"}}}, wantHas: true},
		{name: "mcp uppercase", skill: mcp.RuntimeSkillMetadata{Dependencies: []mcp.RuntimeDependency{{Type: "MCP", Value: "docs"}}}, wantHas: true},
		{
			name: "mixed types",
			skill: mcp.RuntimeSkillMetadata{Dependencies: []mcp.RuntimeDependency{
				{Type: "npm", Value: "eslint"},
				{Type: "Mcp", Value: "docs"},
			}},
			wantHas: true,
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			skills := []mcp.RuntimeSkillMetadata{{Name: "plain"}}
			if testCase.skill.Dependencies != nil {
				testCase.skill.Name = "subject"
				skills = append(skills, testCase.skill)
			}
			if got := runtimeSkillsHaveMCPDependencies(skills); got != testCase.wantHas {
				t.Fatalf("runtimeSkillsHaveMCPDependencies() = %v, want %v", got, testCase.wantHas)
			}
		})
	}
}

// TestSkillWithoutMCPDependencySkipsServerLookupLikeRust covers Rust #66550 at
// the router level: mentioning a skill that only depends on non-MCP tools never
// prompts for MCP installs, while an MCP dependency still does.
func TestSkillWithoutMCPDependencySkipsServerLookupLikeRust(t *testing.T) {
	skillsRoot := t.TempDir()
	packageSkillPath := writeSkillWithToolDependencyForTest(t, skillsRoot, "package-skill", "    - type: npm\n      value: eslint\n")
	mcpSkillPath := writeSkillWithToolDependencyForTest(t, skillsRoot, "mcp-skill", "    - type: mcp\n      value: docs\n      transport: streamable_http\n      url: https://docs.example.test/mcp\n")
	router := NewRuntimeRouter(RuntimeServices{Skills: NewSkillsService([]string{skillsRoot})})
	requestCount := 0
	router.SetServerRequestSink(ServerRequestSinkFunc(func(request *ServerRequest) {
		if request.Method != ServerRequestToolUserInput {
			return
		}
		requestCount++
		response := &ToolRequestUserInputResponse{Answers: map[string]ToolRequestUserInputAnswer{
			skillMCPDependencyPromptID: {Answers: []string{"Continue anyway"}},
		}}
		if _, err := router.requireServerRequests().Resolve(OK(request.ID, response)); err != nil {
			t.Errorf("Resolve() error = %v", err)
		}
	}))
	cfg := &config.Config{Values: map[string]any{}}
	params := &turn.TurnStartParams{
		CWD:        t.TempDir(),
		Originator: "codex_cli_rs",
		Input:      []turn.TurnUserInput{{Type: "skill", Name: "package-skill", Path: packageSkillPath}},
	}
	if _, _, _, err := router.instructionsWithSkillsContextForTurn(context.Background(), "thread-package", "turn-package", cfg, params, ""); err != nil {
		t.Fatalf("package-skill instructions error = %v", err)
	}
	if requestCount != 0 {
		t.Fatalf("non-MCP skill prompted %d times, want 0", requestCount)
	}

	params.Input = []turn.TurnUserInput{{Type: "skill", Name: "mcp-skill", Path: mcpSkillPath}}
	if _, _, _, err := router.instructionsWithSkillsContextForTurn(context.Background(), "thread-mcp", "turn-mcp", cfg, params, ""); err != nil {
		t.Fatalf("mcp-skill instructions error = %v", err)
	}
	if requestCount != 1 {
		t.Fatalf("MCP skill prompt count = %d, want 1", requestCount)
	}
}
