package appserver

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"codex_go/config"
	"codex_go/plugin"
)

const reviewAgentHostedRemotePluginID = "plugins_6b0f3db8fa94819183ad2c18318fcd06"

func writeReviewAgentSkillDir(t *testing.T, dir string, description string, implicit *bool) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("MkdirAll(%s) error = %v", dir, err)
	}
	body := "---\nname: review-agent\ndescription: " + description + "\n---\n\n# Review\n"
	if err := os.WriteFile(filepath.Join(dir, SkillFilename), []byte(body), 0o600); err != nil {
		t.Fatalf("WriteFile(SKILL.md) error = %v", err)
	}
	if implicit == nil {
		return
	}
	agents := filepath.Join(dir, "agents")
	if err := os.MkdirAll(agents, 0o755); err != nil {
		t.Fatalf("MkdirAll(%s) error = %v", agents, err)
	}
	policy := "policy:\n  allow_implicit_invocation: false\n"
	if *implicit {
		policy = "policy:\n  allow_implicit_invocation: true\n"
	}
	if err := os.WriteFile(filepath.Join(agents, "openai.yaml"), []byte(policy), 0o600); err != nil {
		t.Fatalf("WriteFile(openai.yaml) error = %v", err)
	}
}

// reviewAgentDedupRouter builds a router whose bundled review-agent lives in a
// temporary system root and whose curated hosted copy is an installed
// openai-curated-remote plugin. A non-empty remotePluginID enables the hosted
// plugin with that remote identity.
func reviewAgentDedupRouter(t *testing.T, home string, cwd string, systemRoot string, pluginRoot string, configText string, remotePluginID string) *RuntimeRouter {
	t.Helper()
	configPath := config.ConfigPath(home)
	if configText == "" {
		if err := os.Remove(configPath); err != nil && !os.IsNotExist(err) {
			t.Fatalf("Remove(config.toml) error = %v", err)
		}
	} else if err := os.WriteFile(configPath, []byte(configText), 0o600); err != nil {
		t.Fatalf("WriteFile(config.toml) error = %v", err)
	}
	configService := config.NewConfigService(home)
	skills := NewSkillsServiceWithOptions(&SkillsServiceOptions{
		RootSpecs: []SkillsRoot{{Path: systemRoot, Scope: "system"}},
		Config:    configService,
	})
	plugins := plugin.NewPluginService()
	if remotePluginID != "" {
		// The curated remote marketplace is only routable on a ChatGPT-backed
		// runtime route.
		plugins.SetRuntimeRoute("chatgpt", "")
		plugins.AddPlugin(plugin.PluginDetail{
			MarketplaceRoot: pluginRoot,
			Summary: plugin.PluginSummary{
				Name:            "review-agent",
				MarketplaceName: "openai-curated-remote",
				RemotePluginID:  remotePluginID,
				Installed:       true,
				Enabled:         true,
				HasSkills:       true,
			},
		})
	}
	return NewRuntimeRouter(RuntimeServices{DefaultCWD: cwd, Skills: skills, Plugins: plugins, Config: configService})
}

func reviewAgentSkillStates(t *testing.T, router *RuntimeRouter) map[string]bool {
	t.Helper()
	result := router.Handle(requestWithParams(t, IntID(1), MethodSkillsList, SkillsListParams{}))
	if result.Error != nil {
		t.Fatalf("skills/list error = %+v", result.Error)
	}
	response, ok := result.Result.(*SkillsListResponse)
	if !ok {
		t.Fatalf("skills/list result = %#v", result.Result)
	}
	states := map[string]bool{}
	for _, data := range response.Data {
		for _, skill := range data.Skills {
			if skill.Name == "review-agent" || strings.HasSuffix(skill.Name, "review-agent") {
				states[skill.Name] = skill.Enabled
			}
		}
	}
	return states
}

func TestReviewAgentPrefersLoadableHostedSkillAndPreservesOptOutsLikeRust(t *testing.T) {
	home := t.TempDir()
	cwd := t.TempDir()
	systemRoot := filepath.Join(home, "skills", ".system")
	bundledDir := filepath.Join(systemRoot, "review-agent")
	writeReviewAgentSkillDir(t, bundledDir, "bundled", boolPtrAppserver(false))
	bundledPath := canonicalSkillPathForIdentity(filepath.Join(bundledDir, SkillFilename))

	pluginRoot := t.TempDir()
	hostedDir := filepath.Join(pluginRoot, "skills", "review-agent")
	writeReviewAgentSkillDir(t, hostedDir, "hosted", boolPtrAppserver(false))

	// Without a hosted copy the bundled system skill is the only review-agent.
	bundledOnly := map[string]bool{"review-agent": true}
	if got := reviewAgentSkillStates(t, reviewAgentDedupRouter(t, home, cwd, systemRoot, pluginRoot, "", "")); !reflect.DeepEqual(got, bundledOnly) {
		t.Fatalf("bundled review-agent states = %#v, want %#v", got, bundledOnly)
	}

	// A hosted copy with another remote identity is ignored.
	if got := reviewAgentSkillStates(t, reviewAgentDedupRouter(t, home, cwd, systemRoot, pluginRoot, "", "plugins_other")); !reflect.DeepEqual(got, bundledOnly) {
		t.Fatalf("impersonator review-agent states = %#v, want %#v", got, bundledOnly)
	}

	// The validated hosted copy replaces the bundled one.
	hostedOnly := map[string]bool{"review-agent:review-agent": true}
	if got := reviewAgentSkillStates(t, reviewAgentDedupRouter(t, home, cwd, systemRoot, pluginRoot, "", reviewAgentHostedRemotePluginID)); !reflect.DeepEqual(got, hostedOnly) {
		t.Fatalf("hosted review-agent states = %#v, want %#v", got, hostedOnly)
	}

	// A local opt-out of the bundled skill keeps it disabled and omits the hosted copy.
	disabledBundled := map[string]bool{"review-agent": false}
	for name, configText := range map[string]string{
		"path": "[[skills.config]]\npath = " + strconvQuoteTOML(bundledPath) + "\nenabled = false\n",
		"name": "[[skills.config]]\nname = \"review-agent\"\nenabled = false\n",
	} {
		got := reviewAgentSkillStates(t, reviewAgentDedupRouter(t, home, cwd, systemRoot, pluginRoot, configText, reviewAgentHostedRemotePluginID))
		if !reflect.DeepEqual(got, disabledBundled) {
			t.Fatalf("bundled %s opt-out states = %#v, want %#v", name, got, disabledBundled)
		}
	}

	// Disabling the hosted skill keeps the replacement disabled instead of restoring the bundled skill.
	disabledHosted := reviewAgentDedupRouter(t, home, cwd, systemRoot, pluginRoot, "[[skills.config]]\nname = \"review-agent:review-agent\"\nenabled = false\n", reviewAgentHostedRemotePluginID)
	if got := reviewAgentSkillStates(t, disabledHosted); !reflect.DeepEqual(got, map[string]bool{"review-agent:review-agent": false}) {
		t.Fatalf("disabled hosted states = %#v", got)
	}

	// A same-named skill from another marketplace is left untouched.
	if err := os.Remove(config.ConfigPath(home)); err != nil && !os.IsNotExist(err) {
		t.Fatalf("Remove(config.toml) error = %v", err)
	}
	otherConfigService := config.NewConfigService(home)
	otherSkills := NewSkillsServiceWithOptions(&SkillsServiceOptions{
		RootSpecs: []SkillsRoot{{Path: systemRoot, Scope: "system"}},
		Config:    otherConfigService,
	})
	otherPlugins := plugin.NewPluginService()
	otherPlugins.AddPlugin(plugin.PluginDetail{
		MarketplaceRoot: pluginRoot,
		Summary: plugin.PluginSummary{
			Name:            "review-agent",
			MarketplaceName: "another-marketplace",
			Installed:       true,
			Enabled:         true,
			HasSkills:       true,
		},
	})
	otherMarketplace := NewRuntimeRouter(RuntimeServices{DefaultCWD: cwd, Skills: otherSkills, Plugins: otherPlugins, Config: otherConfigService})
	if got := reviewAgentSkillStates(t, otherMarketplace); len(got) != 2 || !got["review-agent"] || !got["review-agent:review-agent"] {
		t.Fatalf("other marketplace states = %#v, want both skills", got)
	}

	// A hosted copy that broadens implicit invocation falls back to the bundled skill.
	otherRoot := t.TempDir()
	writeReviewAgentSkillDir(t, filepath.Join(otherRoot, "skills", "review-agent"), "hosted implicit", nil)
	if got := reviewAgentSkillStates(t, reviewAgentDedupRouter(t, home, cwd, systemRoot, otherRoot, "", reviewAgentHostedRemotePluginID)); !reflect.DeepEqual(got, bundledOnly) {
		t.Fatalf("implicit hosted review-agent states = %#v, want %#v", got, bundledOnly)
	}

	// An invalid hosted copy falls back to the bundled skill.
	brokenRoot := t.TempDir()
	brokenDir := filepath.Join(brokenRoot, "skills", "review-agent")
	if err := os.MkdirAll(brokenDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(brokenDir, SkillFilename), []byte("invalid skill"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := reviewAgentSkillStates(t, reviewAgentDedupRouter(t, home, cwd, systemRoot, brokenRoot, "", reviewAgentHostedRemotePluginID)); !reflect.DeepEqual(got, bundledOnly) {
		t.Fatalf("invalid hosted review-agent states = %#v, want %#v", got, bundledOnly)
	}
}

// strconvQuoteTOML renders a Windows or POSIX path as a TOML basic string.
func strconvQuoteTOML(value string) string {
	value = strings.ReplaceAll(value, "\\", "\\\\")
	value = strings.ReplaceAll(value, "\"", "\\\"")
	return "\"" + value + "\""
}
