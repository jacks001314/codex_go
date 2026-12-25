import pathlib
p = pathlib.Path("appserver/skill_discovery_bounds_like_rust_test.go")
text = p.read_text(encoding="utf-8")

old_hosted = """	hosted := SkillsListEntry{
		Name:           "review-agent:review-agent",
		Path:           LegacyAppPathString(canonicalPath),
		Scope:          "system",
		Enabled:        true,
		PluginID:       "review-agent@openai-curated-remote",
		RemotePluginID: reviewAgentHostedRemotePluginID,
	}"""
new_hosted = """	noImplicit := false
	hosted := SkillsListEntry{
		Name:           "review-agent:review-agent",
		Path:           LegacyAppPathString(canonicalPath),
		Scope:          "system",
		Enabled:        true,
		PluginID:       "review-agent@openai-curated-remote",
		RemotePluginID: reviewAgentHostedRemotePluginID,
		Policy:         &SkillPolicy{AllowImplicitInvocation: &noImplicit},
	}"""
assert old_hosted in text
text = text.replace(old_hosted, new_hosted)

old_sys = """	service := NewSkillsServiceWithOptions(&SkillsServiceOptions{
		RootSpecs:  []SkillsRoot{{Path: systemRoot, Scope: "system"}},
		FileSystem: access,
	})"""
new_sys = """	service := NewSkillsServiceWithOptions(&SkillsServiceOptions{
		RootSpecs: []SkillsRoot{{Path: systemRoot, Scope: "system", FileSystem: access}},
	})"""
assert old_sys in text
text = text.replace(old_sys, new_sys)

old_user = """	service := NewSkillsServiceWithOptions(&SkillsServiceOptions{
		RootSpecs:  []SkillsRoot{{Path: root, Scope: "user"}},
		FileSystem: access,
	})"""
new_user = """	service := NewSkillsServiceWithOptions(&SkillsServiceOptions{
		RootSpecs: []SkillsRoot{{Path: root, Scope: "user", FileSystem: access}},
	})"""
assert old_user in text
text = text.replace(old_user, new_user)

p.write_text(text, encoding="utf-8", newline="\n")
print("fixed")
