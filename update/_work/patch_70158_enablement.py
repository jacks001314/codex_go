import io
p = 'features/api.go'
s = io.open(p, encoding='utf-8').read()
old = '''	return []string{"api_key_model_discovery", "auth_elicitation", "background_paginated_rollout_migration", "memories", "mentions_v2", "remote_control", "remote_plugin", "tool_suggest"}'''
new = '''	return []string{"api_key_model_discovery", "auth_elicitation", "background_paginated_rollout_migration", "memories", "mentions_v2", "remote_control", "remote_plugin", "tool_suggest", "truncate_mcp_arguments"}'''
assert old in s
s = s.replace(old, new, 1)
io.open(p, 'w', encoding='utf-8', newline='\n').write(s)
print('ok')
