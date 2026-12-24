import io
p = 'appserver/model_list_local_catalog_reconnect_70171_like_rust_test.go'
s = io.open(p, encoding='utf-8').read()
s = s.replace('''	configBody := "model_catalog_json = \\"" + strings.ReplaceAll(catalogPath, `\\`, `\\\\`) + "\\"\\n"
''', '''	configBody := "model_provider = \\"custom\\"\\n" +
		"model_catalog_json = \\"" + strings.ReplaceAll(catalogPath, `\\`, `\\\\`) + "\\"\\n" +
		"[model_providers.custom]\\nname = \\"Custom\\"\\nbase_url = \\"https://example.com/v1\\"\\n"
''')
io.open(p, 'w', encoding='utf-8', newline='\n').write(s)
print('ok')
