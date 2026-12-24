import io
p = 'appserver/model_list_local_catalog_reconnect_70171_like_rust_test.go'
s = io.open(p, encoding='utf-8').read()
s = s.replace('''	configBody := "model_provider = \\"amazon-bedrock\\"\\n" +
		"model_catalog_json = \\"" + strings.ReplaceAll(catalogPath, `\\`, `\\\\`) + "\\"\\n"
	if err := os.WriteFile(config.ConfigPath(home), []byte(configBody), 0o600); err != nil {
		t.Fatalf("write config.toml: %v", err)
	}
''', '''	configBody := "model_catalog_json = \\"" + strings.ReplaceAll(catalogPath, `\\`, `\\\\`) + "\\"\\n"
	if err := os.WriteFile(config.ConfigPath(home), []byte(configBody), 0o600); err != nil {
		t.Fatalf("write config.toml: %v", err)
	}
	if err := os.WriteFile(filepath.Join(home, "auth.json"), []byte(`{"OPENAI_API_KEY":"sk-test"}`), 0o600); err != nil {
		t.Fatalf("write auth.json: %v", err)
	}
''')
io.open(p, 'w', encoding='utf-8', newline='\n').write(s)
print('ok')
